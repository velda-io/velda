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
	"log"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"velda.io/velda"
	"velda.io/velda/pkg/db"
	"velda.io/velda/pkg/proto"
	"velda.io/velda/pkg/rbac"
)

const (
	ActionRequestSession = rbac.Action("instance.request_session")
	ActionAgentUpdate    = rbac.Action("server.agent_update")
	ActionListSessions   = rbac.Action("instance.list_sessions")
	ActionKillSession    = rbac.Action("instance.kill_session")
	ActionUpdateSession  = rbac.Action("instance.update_session")
)

type TaskDb interface {
	CreateTask(ctx context.Context, session *proto.SessionRequest) (string, int, error)
	UpdateTaskFinalResult(ctx context.Context, taskId string, result *db.BatchTaskResult) error
}

type AuthHelper interface {
	UpdateServerInfo(context.Context, *proto.ServerInfo) error
	GrantAccessToAgent(context.Context, *Agent, *Session) (rbac.User, error)
	// Used when session reconnects.
	ReGrantAccessToAgent(context.Context, *Agent, *Session) (rbac.User, error)
	RevokeAccessToAgent(ctx context.Context, agent *Agent, session *Session) error
	GrantAccessToClient(context.Context, *Session, *proto.ExecutionStatus) error
}

type StorageManager interface {
	CheckAlive(ctx context.Context, instanceId int64) error
	CreateSnapshot(ctx context.Context, instanceId int64, snapshotName string) error
	DeleteSnapshot(ctx context.Context, instanceId int64, snapshotName string) error
}

type server struct {
	proto.UnimplementedBrokerServiceServer
	AuthHelper
	permissions rbac.Permissions
	ctx         context.Context
	scheduler   *SchedulerSet
	sessions    *SessionDatabase
	taskTracker *TaskTracker

	db      TaskDb
	storage StorageManager
}

func NewBrokerServer(schedulerSet *SchedulerSet, sessions *SessionDatabase, permission rbac.Permissions, taskTracker *TaskTracker, authHelper AuthHelper, db TaskDb, storage StorageManager) *server {
	return &server{
		AuthHelper:  authHelper,
		scheduler:   schedulerSet,
		sessions:    sessions,
		ctx:         schedulerSet.ctx,
		permissions: permission,
		taskTracker: taskTracker,
		db:          db,
		storage:     storage,
	}
}

func (s *server) AgentUpdate(stream proto.BrokerService_AgentUpdateServer) error {
	if err := s.permissions.Check(stream.Context(), ActionAgentUpdate, "servers/self"); err != nil {
		return err
	}

	req, err := stream.Recv()
	identity := req.AgentIdentity
	if err != nil {
		return err
	}
	peerInfo, ok := peer.FromContext(stream.Context())
	if !ok {
		return fmt.Errorf("peer info not found")
	}
	scheduler, err := s.scheduler.GetPool(identity.Pool)
	if err != nil {
		return err
	}
	agent := newAgent(req, peerInfo, scheduler, s)
	for _, session := range req.CurrentExecutions {
		request := session.Request
		key := SessionKey{
			InstanceId: request.InstanceId,
			SessionId:  request.SessionId,
		}
		update := func(sess *Session) error {
			agent.mySessions[key] = sess
			agent.handleSessionInitResponse(stream.Context(), session.Response)
			if sess.user == nil {
				user, err := s.ReGrantAccessToAgent(stream.Context(), agent, sess)
				if err != nil {
					// TODO: should session be killed?
					log.Printf("Failed to regrant access for sess %v: %v", sess.Key(), err)
				}
				sess.user = user
			}
			sess.Reconnect(agent)
			if request.TaskId != "" {
				err := s.taskTracker.ReconnectTask(stream.Context(), sess)
				if err != nil {
					log.Printf("Failed to reconnect task %s: %v", request.TaskId, err)
					// We should terminate the task? Also need to validate the previous leaser identity.
					// For now, let's just ignore it.
				}
			}
			return nil
		}
		session, err := s.sessions.RegisterSession(request, scheduler, update)
		if err != nil {
			log.Printf("Failed to register session %s: %v", request.SessionId, err)
			continue
		}
		log.Printf("Agent %s: Reconnected session %s", agent.id, session.Key())
	}
	serverInfo := &proto.ServerInfo{
		Version: velda.GetVersion(),
	}
	if err := s.UpdateServerInfo(s.ctx, serverInfo); err != nil {
		return err
	}
	if err := stream.Send(&proto.AgentUpdateResponse{ServerInfo: serverInfo}); err != nil {
		return err
	}
	return agent.Run(stream, s.ctx)
}

func (s *server) RequestSession(ctx context.Context, req *proto.SessionRequest) (*proto.ExecutionStatus, error) {
	instanceIdStr := fmt.Sprintf("instances/%d", req.InstanceId)
	if err := s.permissions.Check(ctx, ActionRequestSession, instanceIdStr); err != nil {
		return nil, err
	}

	if err := s.storage.CheckAlive(context.Background(), req.InstanceId); err != nil {
		log.Printf("storage checkalive failed for instance %d: %v", req.InstanceId, err)
	}

	var scheduler *Scheduler
	if req.Pool != "" {
		var err error
		scheduler, err = s.scheduler.GetPool(req.Pool)
		if err != nil {
			return nil, err
		}
	}
	user := rbac.UserFromContext(ctx)
	sessionUser, ok := user.(rbac.SessionUser)
	inBatch := ok && sessionUser.TaskId() != ""
	// Create snapshot if needed for top-level jobs
	if !inBatch && (len(req.WritableDirs) > 0 || req.SnapshotName != "") {
		// Check if "/" is in writable dirs
		hasRoot := false
		for _, dir := range req.WritableDirs {
			if dir == "/" {
				hasRoot = true
				break
			}
		}
		// Create snapshot if "/" is not in writable dirs
		if !hasRoot && s.storage != nil && req.SnapshotName == "" {
			snapshotName := req.TaskId
			if snapshotName == "" {
				snapshotName = fmt.Sprintf("snapshot-%s", uuid.NewString())
			}
			if err := s.storage.CreateSnapshot(ctx, req.InstanceId, snapshotName); err != nil {
				log.Printf("Failed to create snapshot %s for instance %d: %v", snapshotName, req.InstanceId, err)
				// Continue even if snapshot creation fails
			} else {
				req.SnapshotName = snapshotName
				log.Printf("Created snapshot %s for instance %d", snapshotName, req.InstanceId)
			}
		}
	}
	if req.Workload != nil {
		if req.Pool == "" {
			return nil, status.Error(codes.InvalidArgument, "pool is required for workload execution")
		}
		// Save writable_dirs and snapshot_name to workload for root task
		req.Workload.WritableDirs = req.WritableDirs
		req.Workload.SnapshotName = req.SnapshotName
		req.Workload.ServiceName = req.ServiceName
		if strings.Contains(req.TaskId, "/") {
			return nil, status.Error(codes.InvalidArgument, "task_id cannot contain '/'")
		}
		// Assign & fixup task ID
		if inBatch {
			if req.TaskId == "" {
				req.TaskId = "task"
			}
			req.TaskId = fmt.Sprintf("%s/%s", sessionUser.TaskId(), req.TaskId)
		} else {
			// Always assign a new ID for top-level tasks.
			req.TaskId = uuid.NewString()
		}

		req.Labels = append(req.Labels,
			fmt.Sprintf("pool=%s", req.Pool),
			fmt.Sprintf("priority=%d", req.Priority),
		)
		if inBatch {
			req.Labels = append(req.Labels, fmt.Sprintf("parent_id=%s", sessionUser.TaskId()))
		} else {
			req.Labels = append(req.Labels, "job")
		}
		req.Labels = append(req.Labels, s.permissions.SearchKeys(ctx)...)
		if req.Workload.TotalShards > 0 {
			req.Workload.ShardIndex = -1
		}

		taskid, _, err := s.db.CreateTask(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("failed to create task: %v", err)
		}
		return &proto.ExecutionStatus{
			SessionId: req.SessionId,
			Status:    proto.ExecutionStatus_STATUS_QUEUEING,
			TaskId:    taskid,
		}, nil
	}
	session, err := s.sessions.AddSession(req, scheduler)
	if err != nil && !errors.Is(err, AlreadyExistsError) {
		return nil, err
	}
	session.user = rbac.UserFromContext(ctx)

	resp, err := session.Schedule(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.GrantAccessToClient(ctx, session, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *server) ListSessions(ctx context.Context, req *proto.ListSessionsRequest) (*proto.ListSessionsResponse, error) {
	if err := s.permissions.Check(ctx, ActionListSessions, fmt.Sprintf("instances/%d", req.InstanceId)); err != nil {
		return nil, err
	}

	var sessions []*Session
	var err error
	if req.ServiceName != "" {
		sessions, err = s.sessions.ListSessionForService(req.InstanceId, req.ServiceName)
	} else {
		sessions, err = s.sessions.ListSessions(req.InstanceId)
	}
	if err != nil {
		return nil, err
	}
	resp := &proto.ListSessionsResponse{
		Sessions: make([]*proto.Session, 0, len(sessions)),
	}
	for _, session := range sessions {
		sessionProto := &proto.Session{
			Status:      session.Status().GetStatus(),
			SessionId:   session.Request.SessionId,
			Pool:        session.Request.Pool,
			InstanceId:  session.Request.InstanceId,
			User:        session.Request.User,
			ServiceName: session.Request.ServiceName,
			Labels:      session.Request.Labels,
			Tags:        session.GetTags(),
		}
		if session.status.SshConnection != nil {
			sessionProto.InternalIpAddress = session.status.SshConnection.Host
		}
		resp.Sessions = append(resp.Sessions, sessionProto)
	}
	return resp, nil
}

func (s *server) KillSession(ctx context.Context, req *proto.KillSessionRequest) (*emptypb.Empty, error) {
	if err := s.permissions.Check(ctx, ActionKillSession, fmt.Sprintf("instances/%d", req.InstanceId)); err != nil {
		return nil, err
	}

	var sessions []*Session
	if req.ServiceName != "" {
		var err error
		sessions, err = s.sessions.ListSessionForService(req.InstanceId, req.ServiceName)
		if err != nil {
			return nil, fmt.Errorf("failed to list sessions for service %s: %v", req.ServiceName, err)
		}
		if len(sessions) == 0 {
			return nil, fmt.Errorf("no sessions found for service %s", req.ServiceName)
		}
	} else {
		session, err := s.sessions.GetSession(req.InstanceId, req.SessionId)
		if err != nil {
			return nil, fmt.Errorf("failed to get session: %v", err)
		}
		if session == nil {
			return nil, fmt.Errorf("session %s not found", req.SessionId)
		}
		sessions = []*Session{session}
	}
	log.Printf("Killing %d session for instance %d with service name %s", len(sessions), req.InstanceId, req.ServiceName)
	for _, session := range sessions {
		if err := session.Kill(ctx, req.Force); err != nil {
			return nil, fmt.Errorf("failed to kill session: %v", err)
		}
	}
	return &emptypb.Empty{}, nil
}

func (s *server) SetTag(ctx context.Context, req *proto.SetTagRequest) (*proto.SetTagResponse, error) {
	if err := s.permissions.Check(ctx, ActionUpdateSession, fmt.Sprintf("instances/%d", req.InstanceId)); err != nil {
		return nil, err
	}

	session, err := s.sessions.GetSession(req.InstanceId, req.SessionId)
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %v", err)
	}
	if session == nil {
		return nil, fmt.Errorf("session %s not found", req.SessionId)
	}
	session.SetTags(req.Tags)

	return &proto.SetTagResponse{}, nil
}

func (s *server) UpdateTaskResult(ctx context.Context, session *Session, result *proto.BatchTaskResult) error {
	return s.db.UpdateTaskFinalResult(ctx, session.Request.TaskId, &db.BatchTaskResult{
		Payload:   result,
		StartTime: session.startTime,
	})
}
