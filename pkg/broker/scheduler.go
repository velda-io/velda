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
	"log"
	"strings"
	"sync"

	"github.com/emirpasic/gods/sets/treeset"
	"github.com/simonfxr/pubsub"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	configproto "velda.io/velda/pkg/proto/config"
)

type SchedulerSet struct {
	AllowCreateNewPool bool
	mu                 sync.Mutex
	agents             map[string]*Scheduler
	ctx                context.Context
	poolStatusBus      *pubsub.Bus
}

func NewSchedulerSet(ctx context.Context) *SchedulerSet {
	return &SchedulerSet{
		agents:             make(map[string]*Scheduler),
		ctx:                ctx,
		AllowCreateNewPool: true,
		poolStatusBus:      pubsub.NewBus(),
	}
}

func (s *SchedulerSet) GetPool(pool string) (*Scheduler, error) {
	return s.getOrCreatePool(pool, s.AllowCreateNewPool)
}

func (s *SchedulerSet) GetOrCreatePool(pool string) (*Scheduler, error) {
	return s.getOrCreatePool(pool, true)
}

func (s *SchedulerSet) getOrCreatePool(pool string, createAllowed bool) (*Scheduler, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.agents[pool]
	if !ok {
		if createAllowed {
			p = newScheduler(s.ctx)
			if !strings.Contains(pool, ":") {
				p.SetPoolManager(NewAutoScaledPool(pool, AutoScaledPoolConfig{
					Context: s.ctx,
					OnAllocationStatusChange: func(poolName string, status PoolAllocationStatus) {
						s.PublishPoolAllocationStatus(poolName, status)
					},
				}))
			}
			s.agents[pool] = p
		} else {
			return nil, status.Errorf(codes.NotFound, "pool not found: %s", pool)
		}
	}
	return p, nil
}

func (s *SchedulerSet) GetPools() map[string]*configproto.PoolMetadata {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]*configproto.PoolMetadata, len(s.agents))
	for k, v := range s.agents {
		// Skip all labeled subpools.
		if !strings.Contains(k, ":") {
			result[k] = v.PoolManager.Metadata.Load()
		}
	}
	return result
}

func (s *SchedulerSet) GetPoolAllocationStatuses() map[string]PoolAllocationStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]PoolAllocationStatus, len(s.agents))
	for k, v := range s.agents {
		if strings.Contains(k, ":") || v.PoolManager == nil {
			continue
		}
		result[k] = v.PoolManager.GetAllocationStatus()
	}
	return result
}

func (s *SchedulerSet) GetPoolAllocationStatus(pool string) (PoolAllocationStatus, error) {
	p, err := s.GetPool(pool)
	if err != nil {
		return PoolAllocationStatus{}, err
	}
	if p.PoolManager == nil {
		return PoolAllocationStatus{}, nil
	}
	return p.PoolManager.GetAllocationStatus(), nil
}

func (s *SchedulerSet) SubscribePoolAllocationStatus(pool string, statusChan chan PoolAllocationStatus) *pubsub.Subscription {
	topic := fmt.Sprintf("pool:%s", pool)
	return s.poolStatusBus.SubscribeChan(topic, statusChan, pubsub.CloseOnUnsubscribe)
}

func (s *SchedulerSet) UnsubscribePoolAllocationStatus(sub *pubsub.Subscription) {
	if sub == nil {
		return
	}
	s.poolStatusBus.Unsubscribe(sub)
}

func (s *SchedulerSet) PublishPoolAllocationStatus(pool string, status PoolAllocationStatus) {
	topic := fmt.Sprintf("pool:%s", pool)
	s.poolStatusBus.Publish(topic, status)
}

// CordonAgent takes the agent out of scheduling: no new session is assigned to
// it once this returns. Sessions already assigned to the agent are not affected.
// The agent stays cordoned when it reconnects, until UncordonAgent is called.
func (s *SchedulerSet) CordonAgent(ctx context.Context, pool string, agentId string) error {
	poolManager, err := s.lookupPoolManager(pool)
	if err != nil {
		return err
	}
	return poolManager.setCordoned(ctx, agentId, true)
}

// UncordonAgent makes a cordoned agent schedulable again. It is a no-op if the
// agent is not cordoned.
func (s *SchedulerSet) UncordonAgent(ctx context.Context, pool string, agentId string) error {
	poolManager, err := s.lookupPoolManager(pool)
	if err != nil {
		return err
	}
	return poolManager.setCordoned(ctx, agentId, false)
}

// lookupPoolManager finds the manager of an existing pool, without creating one.
func (s *SchedulerSet) lookupPoolManager(pool string) (*AutoScaledPool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.agents[pool]
	if !ok || p.PoolManager == nil {
		return nil, status.Errorf(codes.NotFound, "pool not found: %s", pool)
	}
	return p.PoolManager, nil
}

type Scheduler struct {
	PoolManager *AutoScaledPool
	agents      map[string]*Agent
	sessions    treeset.Set
	ctx         context.Context

	// A single channel, so that an agent's removal and re-addition are applied in order.
	agentOps chan agentOp
	// sessions are stored as an abstract type so implementations can be replaced
	addSession    chan SessionLike
	removeSession chan SessionLike
}

type agentOp struct {
	agent *Agent
	add   bool
}

// SessionLike is the minimal interface a session must implement to be
// scheduled. Extracted here so the scheduler can operate on different
// implementations.
type SessionLike interface {
	ID() string
	Priority() int64
	AgentChan() chan *Agent
	CancelConfirmChan() chan struct{}
}

func sessionComparator(ap, bp interface{}) int {
	a, b := ap.(SessionLike), bp.(SessionLike)
	if a.Priority() < b.Priority() {
		return -1
	}
	if a.Priority() > b.Priority() {
		return 1
	}
	if a.ID() < b.ID() {
		return -1
	}
	if a.ID() > b.ID() {
		return 1
	}
	return 0
}

func newScheduler(ctx context.Context) *Scheduler {
	s := &Scheduler{
		agents:        make(map[string]*Agent),
		sessions:      *treeset.NewWith(sessionComparator),
		ctx:           ctx,
		agentOps:      make(chan agentOp, 1),
		addSession:    make(chan SessionLike, 1),
		removeSession: make(chan SessionLike, 1),
	}
	go s.Run()
	return s
}

func (s *Scheduler) SetPoolManager(pm *AutoScaledPool) {
	s.PoolManager = pm
}

func (p *Scheduler) Run() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Recovered in Scheduler.Run: %v", r)
		}
	}()
	shuttingDown := false
	for {
		if shuttingDown && len(p.agents) == 0 {
			return
		}
		if !shuttingDown && len(p.agents) > 0 && p.sessions.Size() > 0 {
			var a *Agent
			for _, v := range p.agents {
				a = v
				break
			}
			var s SessionLike
			it := p.sessions.Iterator()
			if it.First() {
				s = it.Value().(SessionLike)
			} else {
				panic(fmt.Errorf("session set is not empty (size %d) but iterator is empty", p.sessions.Size()))
			}
			p.sessions.Remove(s)
			delete(p.agents, a.id)
			s.AgentChan() <- a
		}

		cancelled := p.ctx.Done()
		if shuttingDown {
			cancelled = nil
		}
		select {
		case op := <-p.agentOps:
			a := op.agent
			if op.add {
				p.agents[a.id] = a
				continue
			}
			if _, ok := p.agents[a.id]; !ok {
				continue
			}
			delete(p.agents, a.id)
			a.cancelConfirm <- struct{}{}
		case s := <-p.addSession:
			p.sessions.Add(s)
		case s := <-p.removeSession:
			if !p.sessions.Contains(s) {
				continue
			}
			p.sessions.Remove(s)
			s.CancelConfirmChan() <- struct{}{}
		case <-cancelled:
			shuttingDown = true
		}
	}
}

func (p *Scheduler) AddAgent(a *Agent) {
	p.agentOps <- agentOp{agent: a, add: true}
}

func (p *Scheduler) RemoveAgent(a *Agent) {
	p.agentOps <- agentOp{agent: a}
}

func (p *Scheduler) AddSession(s SessionLike) {
	p.addSession <- s
}

func (p *Scheduler) RemoveSession(s SessionLike) {
	p.removeSession <- s
}
