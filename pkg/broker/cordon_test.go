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
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"velda.io/velda/pkg/proto"
	"velda.io/velda/pkg/rbac"
)

type cordonTestStream struct {
	proto.BrokerService_AgentUpdateServer
	ctx  context.Context
	recv chan *proto.AgentUpdateRequest
	// Sessions sent to the agent.
	started chan string
}

func (s *cordonTestStream) Context() context.Context { return s.ctx }

// Send starts the sessions successfully, like an agent daemon.
func (s *cordonTestStream) Send(resp *proto.AgentUpdateResponse) error {
	if req := resp.SessionRequest; req != nil {
		s.started <- req.SessionId
		go func() {
			s.recv <- &proto.AgentUpdateRequest{SessionInitResponse: &proto.SessionInitResponse{
				SessionId: req.SessionId, Success: true,
			}}
		}()
	}
	return nil
}
func (s *cordonTestStream) Recv() (*proto.AgentUpdateRequest, error) {
	select {
	case req := <-s.recv:
		return req, nil
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

type cordonTestDelegate struct{ agentDelegate }

func (cordonTestDelegate) RevokeAccessToAgent(context.Context, *Agent, *Session) error { return nil }
func (cordonTestDelegate) GrantAccessToAgent(context.Context, *Agent, *Session) (rbac.User, error) {
	return nil, nil
}

type cordonTest struct {
	t         *testing.T
	ctx       context.Context
	set       *SchedulerSet
	scheduler *Scheduler
	// Slots of the agents to connect.
	slots int32
}

func newCordonTest(t *testing.T) *cordonTest {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	set := NewSchedulerSet(ctx)
	scheduler, err := set.GetOrCreatePool("pool")
	require.NoError(t, err)
	return &cordonTest{t: t, ctx: ctx, set: set, scheduler: scheduler}
}

// connect runs an agent, and returns a function to disconnect it.
func (c *cordonTest) connect(name string) (*cordonTestStream, func()) {
	ctx, cancel := context.WithCancel(c.ctx)
	stream := &cordonTestStream{ctx: ctx, recv: make(chan *proto.AgentUpdateRequest), started: make(chan string, 100)}
	agent := newAgent(
		&proto.AgentUpdateRequest{AgentIdentity: &proto.AgentIdentity{AgentId: name, Pool: "pool"}, Slots: c.slots},
		&peer.Peer{Addr: &net.TCPAddr{}}, c.scheduler, cordonTestDelegate{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(c.t, agent.Run(stream, c.ctx))
	}()
	require.Eventually(c.t, func() bool {
		status := c.workerStatus(name)
		return status == WorkerStatusIdle || status == WorkerStatusRunning || status == WorkerStatusCordoned
	}, time.Second, time.Millisecond)
	disconnect := func() {
		cancel()
		<-done
	}
	c.t.Cleanup(disconnect)
	return stream, disconnect
}

func (c *cordonTest) workerStatus(name string) WorkerStatusCode {
	pool := c.scheduler.PoolManager
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.workerStatus[name]
}

func (c *cordonTest) queueSession(id string) *Session {
	session := NewSession(&proto.SessionRequest{SessionId: id}, c.scheduler, nil)
	c.scheduler.AddSession(session)
	return session
}

// start hands the assigned agent the session, like the session's schedule loop.
func (c *cordonTest) start(session *Session) *Agent {
	select {
	case agent := <-session.agentChan:
		agent.sessionReq <- SessionRequest{session: session, ctx: c.ctx, accept: true, holdResourceOnly: true}
		// The agent confirms that the slot is held.
		select {
		case <-session.agentResponse:
		case <-time.After(time.Second):
			c.t.Errorf("session %s not held", session.id)
		}
		return agent
	case <-time.After(time.Second):
		c.t.Errorf("session %s not assigned", session.id)
		return nil
	}
}

// blockScheduler stalls the scheduler, so that requests to it stay in flight
// until the returned function is called.
func (c *cordonTest) blockScheduler() func() {
	blocker := &Agent{id: "blocker", cancelConfirm: make(chan struct{})}
	c.scheduler.AddAgent(blocker)
	c.scheduler.RemoveAgent(blocker)
	// Wait for the scheduler to take the removal, after which it blocks on the confirmation.
	require.Eventually(c.t, func() bool { return len(c.scheduler.agentOps) == 0 }, time.Second, time.Millisecond)
	return func() {
		<-blocker.cancelConfirm
		// Wait for the requests queued behind it.
		require.Eventually(c.t, func() bool { return len(c.scheduler.agentOps) == 0 }, time.Second, time.Millisecond)
		// Give the agent time to handle the confirmation.
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *cordonTest) assertNotAssigned(session *Session) {
	select {
	case a := <-session.agentChan:
		c.t.Fatalf("session %s assigned to cordoned agent %s", session.id, a.id)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestCordonIdleAgent(t *testing.T) {
	c := newCordonTest(t)
	backend := &FakeBackend{clock: time.Now}
	c.scheduler.PoolManager.UpdateConfig(&AutoScaledPoolConfig{
		Context: c.ctx, Backend: backend, MinIdle: 1, MaxIdle: 1, MaxSize: 3,
		IdleDecay: time.Hour, SyncLoopInterval: time.Hour,
	})
	require.Eventually(t, func() bool { return backend.NumWorkers() == 1 }, time.Second, time.Millisecond)
	name := backend.Worker(0).Name
	c.connect(name)

	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", name))
	assert.Equal(t, WorkerStatusCordoned, c.workerStatus(name))
	assert.Equal(t, 2, backend.NumWorkers(), "a replacement is started")
	session := c.queueSession("session")
	c.assertNotAssigned(session)

	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", name))
	assert.Equal(t, WorkerStatusIdle, c.workerStatus(name))
	c.start(session)
}

func TestCordonBusyAgent(t *testing.T) {
	c := newCordonTest(t)
	stream, _ := c.connect("agent")
	first := c.queueSession("first")
	c.start(first)

	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	// Completion of the running session doesn't bring the agent back.
	stream.recv <- &proto.AgentUpdateRequest{SessionCompletion: &proto.SessionCompletion{SessionId: "first"}}
	second := c.queueSession("second")
	c.assertNotAssigned(second)
	assert.Equal(t, WorkerStatusCordoned, c.workerStatus("agent"))

	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))
	c.start(second)
}

// The state survives a restart of the agent, and can change while it's away.
func TestCordonAgentReconnect(t *testing.T) {
	c := newCordonTest(t)
	_, disconnect := c.connect("agent")
	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	disconnect()
	_, disconnect = c.connect("agent")
	assert.Equal(t, WorkerStatusCordoned, c.workerStatus("agent"))
	session := c.queueSession("session")
	c.assertNotAssigned(session)

	disconnect()
	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))
	c.connect("agent")
	c.start(session)
}

// The scheduler may hand out an agent before it leaves the scheduler.
func TestCordonRejectsAssignedSession(t *testing.T) {
	c := newCordonTest(t)
	c.connect("agent")
	session := c.queueSession("session")
	agent := <-session.agentChan

	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	agent.sessionReq <- SessionRequest{session: session, ctx: c.ctx, accept: true}
	select {
	case resp := <-session.agentResponse:
		assert.ErrorIs(t, resp.Error, errAgentCordoned)
	case <-time.After(time.Second):
		t.Fatal("no response from the agent")
	}
	assert.Equal(t, WorkerStatusCordoned, c.workerStatus("agent"))
}

// The cordon is dropped once the backend no longer has the worker.
func TestCordonRemovedWithWorker(t *testing.T) {
	c := newCordonTest(t)
	pool := c.scheduler.PoolManager
	backend := &FakeBackend{clock: time.Now}
	pool.UpdateConfig(&AutoScaledPoolConfig{
		Context: c.ctx, Backend: backend, MinIdle: 1, MaxIdle: 1, MaxSize: 1,
		IdleDecay: time.Hour, SyncLoopInterval: time.Hour,
	})
	require.Eventually(t, func() bool { return backend.NumWorkers() == 1 }, time.Second, time.Millisecond)
	name := backend.Worker(0).Name
	_, disconnect := c.connect(name)
	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", name))
	disconnect()

	// A worker is only removed after being absent from consecutive listings.
	sync := func() {
		for i := 0; i < 3; i++ {
			require.NoError(t, pool.Reconnect(c.ctx))
		}
	}
	sync()
	assert.True(t, pool.IsCordoned(name), "kept while the backend has the worker")

	require.NoError(t, backend.RequestDelete(c.ctx, name))
	sync()
	assert.False(t, pool.IsCordoned(name))
}

// A gang shard already holding its slot starts while the removal of a cordoned
// agent is in flight.
func TestCordonWithGangShardStarting(t *testing.T) {
	c := newCordonTest(t)
	c.slots = 2
	stream, _ := c.connect("agent")
	shard := c.queueSession("shard")
	agent := c.start(shard)
	require.Eventually(t, func() bool { return c.workerStatus("agent") == WorkerStatusRunning }, time.Second, time.Millisecond)

	unblock := c.blockScheduler()
	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	agent.sessionReq <- SessionRequest{session: shard, ctx: c.ctx, accept: true, reserved: true}
	<-stream.started
	unblock()

	session := c.queueSession("next")
	c.assertNotAssigned(session)
	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))
	c.start(session)
}

// A session completes while another assignment is unanswered, adding the agent
// to the scheduler again before it's cordoned.
func TestCordonWithAssignmentPending(t *testing.T) {
	c := newCordonTest(t)
	c.slots = 3
	stream, _ := c.connect("agent")
	c.start(c.queueSession("first"))
	pending := c.queueSession("pending")
	agent := <-pending.agentChan
	stream.recv <- &proto.AgentUpdateRequest{SessionCompletion: &proto.SessionCompletion{SessionId: "first"}}
	require.Eventually(t, func() bool { return c.workerStatus("agent") == WorkerStatusIdle }, time.Second, time.Millisecond)

	unblock := c.blockScheduler()
	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	agent.sessionReq <- SessionRequest{session: pending, ctx: c.ctx, accept: true}
	assert.ErrorIs(t, (<-pending.agentResponse).Error, errAgentCordoned)
	unblock()

	session := c.queueSession("next")
	c.assertNotAssigned(session)
	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))
	c.start(session)
}

// Rejected sessions are queued again, for both regular and gang sessions.
func TestCordonReschedulesSession(t *testing.T) {
	for name, gang := range map[string]*GangCoordinator{"regular": nil, "gang": NewGangCoordinator(1)} {
		t.Run(name, func(t *testing.T) {
			c := newCordonTest(t)
			first, _ := c.connect("agent-0")
			second, _ := c.connect("agent-1")
			for i := 0; i < 50; i++ {
				id := fmt.Sprintf("session-%d", i)
				session := NewSession(&proto.SessionRequest{SessionId: id, Workload: &proto.Workload{}}, c.scheduler, nil)
				if gang != nil {
					gang = NewGangCoordinator(1)
					session.SetGang(gang)
					// Gang sessions are shards of a batch task.
					session.Request.TaskId = "task"
				}
				done := make(chan error, 1)
				go func() {
					_, err := session.Schedule(c.ctx)
					done <- err
				}()
				require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent-0"))
				require.NoError(t, <-done)
				// Complete the session on whichever agent got it, to free it up.
				var agent *cordonTestStream
				select {
				case <-first.started:
					agent = first
				case <-second.started:
					agent = second
				case <-c.ctx.Done():
					t.Fatalf("%s not sent to any agent", id)
				}
				agent.recv <- &proto.AgentUpdateRequest{SessionCompletion: &proto.SessionCompletion{SessionId: id}}
				require.Eventually(t, func() bool {
					return c.workerStatus("agent-0") != WorkerStatusRunning && c.workerStatus("agent-1") != WorkerStatusRunning
				}, time.Second, 100*time.Microsecond)
				require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent-0"))
			}
		})
	}
}

// Uncordon may happen while the removal from the scheduler is still in flight.
func TestCordonAgentRepeatedly(t *testing.T) {
	c := newCordonTest(t)
	stream, _ := c.connect("agent")
	for i := 0; i < 200; i++ {
		session := c.queueSession("session")
		// Assigned either before the cordon or after the uncordon. Like a real
		// session, it takes the agent as soon as it's handed out.
		started := make(chan struct{})
		go func() {
			defer close(started)
			c.start(session)
		}()
		require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
		require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))
		<-started
		stream.recv <- &proto.AgentUpdateRequest{SessionCompletion: &proto.SessionCompletion{SessionId: "session"}}
		require.Eventually(t, func() bool {
			return c.workerStatus("agent") == WorkerStatusIdle
		}, time.Second, 100*time.Microsecond)
	}
}

func TestCordonAgentErrors(t *testing.T) {
	c := newCordonTest(t)
	code := func(err error) codes.Code { return status.Code(err) }

	assert.Equal(t, codes.NotFound, code(c.set.CordonAgent(c.ctx, "other", "agent")))
	assert.Equal(t, codes.NotFound, code(c.set.UncordonAgent(c.ctx, "other", "agent")))
	assert.NotContains(t, c.set.GetPools(), "other", "cordon must not create pools")
	assert.Equal(t, codes.NotFound, code(c.set.CordonAgent(c.ctx, "pool", "agent")))
	assert.Equal(t, codes.NotFound, code(c.set.UncordonAgent(c.ctx, "pool", "agent")))

	c.connect("agent")
	// Both operations are idempotent.
	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))
	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	require.NoError(t, c.set.CordonAgent(c.ctx, "pool", "agent"))
	require.NoError(t, c.set.UncordonAgent(c.ctx, "pool", "agent"))

	c.connect("deleting")
	pool := c.scheduler.PoolManager
	pool.mu.Lock()
	pool.setWorkerStatusLocked("deleting", WorkerStatusDeleting, 0)
	pool.mu.Unlock()
	assert.Equal(t, codes.FailedPrecondition, code(c.set.CordonAgent(c.ctx, "pool", "deleting")))
}
