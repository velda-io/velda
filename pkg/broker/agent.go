// Copyright 2025 Velda Inc
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package broker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"time"

	"google.golang.org/grpc/peer"

	"velda.io/velda/pkg/proto"
	"velda.io/velda/pkg/rbac"
)

type agentDelegate interface {
	GrantAccessToAgent(context.Context, *Agent, *Session) (rbac.User, error)
	RevokeAccessToAgent(context.Context, *Agent, *Session) error
	UpdateTaskResult(context.Context, *Session, *proto.BatchTaskResult) error
}

var ErrorFailedToStartSession = errors.New("Failed to start session, check agent logs")

// errAgentCordoned rejects an assignment, for the session to be scheduled again.
var errAgentCordoned = errors.New("agent is cordoned")

type SessionRequest struct {
	session          *Session
	ctx              context.Context
	accept           bool
	holdResourceOnly bool
	// Starts a session already holding a slot, e.g. a gang shard. Not sent by the scheduler.
	reserved bool
}

type AgentStatusResponse struct {
	Id        string
	Pool      string
	Host      net.IP
	Sessions  map[SessionKey]*proto.SessionRequest
	Receiving bool
}

type AgentStatusRequest struct {
	response chan *AgentStatusResponse
	ctx      context.Context
	// Soft shutdown request: Stop the agent if nothing is running.
	shutdown bool
	target   string
	// The cordon state changed: apply it, and close the channel once done.
	cordonApplied chan struct{}
}

type Agent struct {
	id         string
	Pool       string
	Host       net.IP
	PeerInfo   *peer.Peer
	delegate   agentDelegate
	scheduler  *Scheduler
	slots      int
	mySessions map[SessionKey]*Session
	statusChan chan AgentStatusRequest
	killChan   chan *proto.KillSessionAgentRequest

	receiving bool
	stopping  bool

	sessionReq    chan SessionRequest
	cancelConfirm chan struct{}
}

func (a *Agent) ID() string {
	return a.id
}

func newAgent(initialReq *proto.AgentUpdateRequest, peerInfo *peer.Peer, scheduler *Scheduler, delegate agentDelegate) *Agent {
	addr, ok := peerInfo.Addr.(*net.TCPAddr)
	if !ok {
		log.Printf("Failed to get TCP address from %v", peerInfo.Addr)
		panic("Failed to get TCP address")
	}
	identity := initialReq.AgentIdentity
	hostIP := addr.IP
	if identity.GetIpAddress() != "" {
		if ip := net.ParseIP(identity.GetIpAddress()); ip != nil {
			hostIP = ip
		} else {
			log.Printf("Agent %s reported invalid ip_address %q, falling back to peer IP %s", identity.GetAgentId(), identity.GetIpAddress(), addr.IP)
		}
	}
	concurrency := initialReq.Slots
	if concurrency <= 0 {
		concurrency = 1
	}
	return &Agent{
		id:            identity.AgentId,
		Pool:          identity.Pool,
		Host:          hostIP,
		PeerInfo:      peerInfo,
		sessionReq:    make(chan SessionRequest, concurrency),
		slots:         int(concurrency),
		scheduler:     scheduler,
		delegate:      delegate,
		cancelConfirm: make(chan struct{}, concurrency+1),
		mySessions:    make(map[SessionKey]*Session),
		statusChan:    make(chan AgentStatusRequest, 1),
		killChan:      make(chan *proto.KillSessionAgentRequest, 1),
	}
}

func (a *Agent) Run(
	stream proto.BrokerService_AgentUpdateServer,
	serverContext context.Context) error {
	reqChan := make(chan *proto.AgentUpdateRequest)
	errChan := make(chan error, 1)
	resChan := make(chan func(), 1)
	resetSessionChan := make(chan SessionKey, 1)
	var lastMessageTime time.Time
	go func() {
		for {
			req, err := stream.Recv()
			if err != nil {
				errChan <- err
				return
			}
			lastMessageTime = time.Now()
			reqChan <- req
		}
	}()
	// Run session acceptance in a separate goroutine to avoid blocking the scheduler loop
	go func() {
		for {
			if f, ok := <-resChan; ok {
				f()
			} else {
				return
			}
		}
	}()
	defer close(resChan)

	poolManager := a.scheduler.PoolManager
	poolManager.NotifyAgentAvailable(a.id, len(a.mySessions) > 0, a.statusChan, a.slots-len(a.mySessions))
	defer poolManager.MarkLost(a.id)
	if len(a.mySessions) == 0 {
		a.register()
	}

	var finalErr error
	stop := func(err error) {
		if !a.stopping {
			finalErr = err
			if a.receiving {
				a.scheduler.RemoveAgent(a)
			}
			for _, session := range a.mySessions {
				session.MarkStale(lastMessageTime)
			}
			a.stopping = true
		}
	}
	// Shut-down requested by autoscaler.
	shutdownRequested := false
	// RemoveAgent was sent to the scheduler, and is not confirmed yet.
	removing := false
	remove := func() {
		if !removing {
			removing = true
			a.scheduler.RemoveAgent(a)
		}
	}
	// applyCordon applies the cordon state kept by the pool. The scheduler may
	// still hand out this agent before processing the removal, in which case the
	// session is rejected.
	applyCordon := func() {
		if poolManager.IsCordoned(a.id) {
			// A cordoned agent is kept, even if it was about to be shut down.
			shutdownRequested = false
			if a.receiving {
				remove()
			}
			poolManager.MarkCordoned(a.id)
			return
		}
		// If still receiving, the removal or the pending session will register it again.
		if !a.receiving && len(a.mySessions) < a.slots {
			a.register()
		}
		poolManager.MarkUncordoned(a.id, len(a.mySessions) > 0, a.slots-len(a.mySessions))
	}

	for !a.stopping || a.receiving {
		select {
		case <-stream.Context().Done():
			stop(nil)
		case resp := <-reqChan:
			if err := a.handleSessionUpdate(stream.Context(), resp); err != nil {
				stop(err)
			}
		case <-serverContext.Done():
			stop(nil)

		case <-a.cancelConfirm:
			// The scheduler no longer has the agent. This may arrive after an
			// assignment, if the agent was added again while that was pending.
			a.receiving = false
			removing = false
			if shutdownRequested {
				poolManager.MarkDeleting(a.id)
				continue
			}
			// Register again, in case it was uncordoned while the removal was in flight.
			if !a.stopping && len(a.mySessions) < a.slots {
				a.register()
			}
		case req := <-a.statusChan:
			if req.cordonApplied != nil {
				if !a.stopping {
					applyCordon()
				}
				close(req.cordonApplied)
				continue
			}
			if req.shutdown {
				if poolManager.IsCordoned(a.id) {
					// Requested before the cordon took effect.
					continue
				} else if len(a.mySessions) > 0 {
					// Cancel the shutdown as there are still sessions running.
					poolManager.MarkBusy(a.id, a.slots-len(a.mySessions))
				} else {
					if a.receiving {
						shutdownRequested = true
						remove()
					} else {
						// Instruct the worker to be killed.
						//  Will let the stream termination handler to complete.
						poolManager.MarkDeleting(a.id)
					}
				}
				continue
			}
			sessions := make(map[SessionKey]*proto.SessionRequest, len(a.mySessions))
			for k, v := range a.mySessions {
				sessions[k] = v.Request
			}
			go func(sessions map[SessionKey]*proto.SessionRequest) {
				select {
				case req.response <- &AgentStatusResponse{
					Id:        a.id,
					Pool:      a.Pool,
					Host:      a.Host,
					Sessions:  sessions,
					Receiving: a.receiving,
				}:
				case <-req.ctx.Done():
				}
			}(sessions)
		case err := <-errChan:
			if errors.Is(err, io.EOF) {
				err = nil
			}
			stop(err)
		case kill := <-a.killChan:
			resChan <- func() {
				response := &proto.AgentUpdateResponse{
					KillSessionRequest: kill,
				}
				if err := stream.Send(response); err != nil {
					log.Printf("Failed to send kill request for session %s to agent %s: %v", kill.SessionId, a.id, err)
					stop(err)
				}
			}
		case reqData := <-a.sessionReq:
			// An assignment from the scheduler means it no longer has the agent.
			// A reserved session doesn't come from it.
			if !reqData.reserved {
				a.receiving = false
				removing = false
			}
			if a.stopping {
				if reqData.accept {
					req := reqData.session
					req.agentResponse <- AgentSessionResponse{
						Error: errors.New("agent is stopping"),
					}
				}
				continue
			}
			// An existing session, e.g. a gang shard holding its slot, is not a new assignment.
			if reqData.accept && poolManager.IsCordoned(a.id) {
				if _, ok := a.mySessions[reqData.session.Key()]; !ok {
					reqData.session.agentResponse <- AgentSessionResponse{Error: errAgentCordoned}
					continue
				}
			}
			if shutdownRequested {
				if reqData.accept {
					// Cancel the shutdown as new request is received.
					shutdownRequested = false
					log.Printf("Agent %s received a new session request, canceling shutdown", a.id)
				} else {
					poolManager.MarkDeleting(a.id)
					continue
				}
			}

			if !reqData.accept {
				a.register()
				continue
			}
			req := reqData.session

			_, isExistingSession := a.mySessions[req.Key()]
			a.mySessions[req.Key()] = req
			if !reqData.reserved && a.slots > len(a.mySessions) {
				a.register()
			}

			if !isExistingSession {
				poolManager.MarkBusy(a.id, a.slots-len(a.mySessions))
			}
			if reqData.holdResourceOnly {
				log.Printf("Holding resources for session %s on agent %s", req, a.id)
				req.agentResponse <- AgentSessionResponse{}
				continue
			}
			log.Printf("Sending session %s to agent %s", req, a.id)
			resChan <- func() {
				var err error
				response := &proto.AgentUpdateResponse{}
				user, err := a.delegate.GrantAccessToAgent(reqData.ctx, a, req)
				if err != nil {
					log.Printf("Failed to grant access for session %s to agent %s: %v", req.Request.SessionId, a.id, err)
					req.agentResponse <- AgentSessionResponse{
						Error: err,
					}
					// Mark current agent as idle
					resetSessionChan <- req.Key()
					return
				}
				req.user = user
				response.SessionRequest = req.Request
				if err := stream.Send(response); err != nil {
					log.Printf("Failed to send session request %s to agent %s: %v", req.Request.SessionId, a.id, err)
					a.delegate.RevokeAccessToAgent(stream.Context(), a, req)
					delete(a.mySessions, req.Key())
					// If this error happens, the stream will likely be broken. Not registering back.
					req.agentResponse <- AgentSessionResponse{
						Error: err,
					}
				}
			}
		case key := <-resetSessionChan:
			delete(a.mySessions, key)
			a.register()
			a.scheduler.PoolManager.MarkIdle(a.id, a.slots-len(a.mySessions))
		}
	}

	return finalErr
}

// register adds the agent to the scheduler to receive a session, unless cordoned.
func (a *Agent) register() {
	if a.scheduler.PoolManager.IsCordoned(a.id) {
		return
	}
	a.receiving = true
	a.scheduler.AddAgent(a)
}

func (a *Agent) RequestKill(ctx context.Context, instanceId int64, sessionId string, force bool) error {
	key := SessionKey{
		InstanceId: instanceId,
		SessionId:  sessionId,
	}
	_, ok := a.mySessions[key]
	if !ok {
		return fmt.Errorf("session %s not found on agent %s", key, a.id)
	}
	a.killChan <- &proto.KillSessionAgentRequest{
		InstanceId: instanceId,
		SessionId:  sessionId,
		Force:      force,
	}
	return nil
}

func (a *Agent) handleSessionUpdate(ctx context.Context, resp *proto.AgentUpdateRequest) error {
	// TODO: Handle multi-error.
	if resp.SessionInitResponse != nil {
		if err := a.handleSessionInitResponse(ctx, resp.SessionInitResponse); err != nil {
			return err
		}
	}
	if resp.SessionCompletion != nil {
		if err := a.handleSessionCompletion(ctx, resp.SessionCompletion); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) handleSessionInitResponse(ctx context.Context, resp *proto.SessionInitResponse) error {
	sessionKey := SessionKey{
		InstanceId: resp.InstanceId,
		SessionId:  resp.SessionId,
	}
	session, ok := a.mySessions[sessionKey]
	if !ok {
		log.Printf("Session %s not found", sessionKey)
		// TODO: Cancel the session on the agent
	} else if !resp.Success {
		log.Printf("Failed to start session %s", sessionKey)
		delete(a.mySessions, sessionKey)
		session.agentResponse <- AgentSessionResponse{
			Error: fmt.Errorf("%w: %s", ErrorFailedToStartSession, a.id),
		}
		session.Complete(proto.SessionExecutionFinalState_SESSION_EXECUTION_FINAL_STATE_STARTUP_FAILURE)
		a.delegate.RevokeAccessToAgent(ctx, a, session)
		a.register()
		a.scheduler.PoolManager.MarkIdle(a.id, a.slots-len(a.mySessions))
		return nil
	} else {
		conn := &proto.ExecutionStatus_SshConnection{
			Host:    a.Host.String(),
			Port:    resp.Port,
			HostKey: resp.HostKey,
		}
		executionStatus := &proto.ExecutionStatus{
			SessionId:     resp.SessionId,
			Status:        proto.ExecutionStatus_STATUS_RUNNING,
			SshConnection: conn,
		}
		session.agentResponse <- AgentSessionResponse{
			Error:           nil,
			ExecutionStatus: executionStatus,
		}
	}
	return nil
}

func (a *Agent) handleSessionCompletion(ctx context.Context, resp *proto.SessionCompletion) error {
	sessionKey := SessionKey{
		InstanceId: resp.InstanceId,
		SessionId:  resp.SessionId,
	}
	session, ok := a.mySessions[sessionKey]
	if !ok {
		log.Printf("Session %s not found", sessionKey)
		return nil
	}
	ctx = rbac.ContextWithUser(ctx, session.user)
	err := a.delegate.RevokeAccessToAgent(ctx, a, session)
	if err != nil {
		return fmt.Errorf("failed to revoke access to agent %s for session %s: %w", a.id, sessionKey, err)
	}
	if resp.Checkpointed {
		delete(a.mySessions, sessionKey)
		session.Checkpointed()
		a.register()
		a.scheduler.PoolManager.MarkIdle(a.id, 1)
	} else {
		delete(a.mySessions, sessionKey)
		// Remove session from the broker db.
		if resp.BatchTaskResult != nil {
			if err := a.delegate.UpdateTaskResult(ctx, session, resp.BatchTaskResult); err != nil {
				// TODO: How to handle this?
				log.Printf("Failed to update task result for session %s %v", sessionKey, err)
			}
		}
		session.Complete(proto.SessionExecutionFinalState_SESSION_EXECUTION_FINAL_STATE_COMPLETE)
		a.register()
		a.scheduler.PoolManager.MarkIdle(a.id, a.slots-len(a.mySessions))
	}
	return nil
}
