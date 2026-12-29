package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"core/shared/apicontract"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/worktreecontract"
)

type SetupSubscription = apicontract.WorktreeSetupSubscription

type setupEventBroker struct {
	mu          sync.Mutex
	subscribers map[worktreecontract.SetupOperationID]map[*setupSubscription]struct{}
}

type setupSubscription struct {
	broker *setupEventBroker
	id     worktreecontract.SetupOperationID
	events chan *worktreepb.SetupEvent
}

func newSetupEventBroker() *setupEventBroker {
	return &setupEventBroker{
		subscribers: make(map[worktreecontract.SetupOperationID]map[*setupSubscription]struct{}),
	}
}

func (b *setupEventBroker) Subscribe(req *worktreepb.SetupSubscribeRequest) (SetupSubscription, error) {
	if b == nil {
		return nil, errors.New("worktree setup broker is required")
	}
	id, err := worktreecontract.SetupOperationIDFromProto(req.SetupOperationId)
	if err != nil {
		return nil, err
	}
	sub := &setupSubscription{
		broker: b,
		id:     id,
		events: make(chan *worktreepb.SetupEvent, 16),
	}
	b.mu.Lock()
	if b.subscribers[id] == nil {
		b.subscribers[id] = make(map[*setupSubscription]struct{})
	}
	b.subscribers[id][sub] = struct{}{}
	b.mu.Unlock()
	return sub, nil
}

func (b *setupEventBroker) Publish(evt *worktreepb.SetupEvent) {
	if b == nil {
		return
	}
	id, err := worktreecontract.SetupOperationIDFromProto(evt.SetupOperationId)
	if err != nil {
		panic(fmt.Sprintf("publish invalid worktree setup operation identity: %v", err))
	}
	terminal := setupEventTerminal(evt)
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subscribers[id] {
		select {
		case sub.events <- evt:
			if !terminal {
				continue
			}
		default:
		}
		b.closeLocked(sub)
	}
}

func setupEventTerminal(evt *worktreepb.SetupEvent) bool {
	switch evt.GetPhase().(type) {
	case *worktreepb.SetupEvent_Completed,
		*worktreepb.SetupEvent_NotRequired,
		*worktreepb.SetupEvent_Failed:
		return true
	default:
		return false
	}
}

func (s *setupSubscription) Next(ctx context.Context) (*worktreepb.SetupEvent, error) {
	if s == nil {
		return nil, io.EOF
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case evt, ok := <-s.events:
		if !ok {
			return nil, io.EOF
		}
		return evt, nil
	}
}

func (s *setupSubscription) Close() error {
	if s == nil {
		return nil
	}
	s.broker.mu.Lock()
	s.broker.closeLocked(s)
	s.broker.mu.Unlock()
	return nil
}

func (b *setupEventBroker) closeLocked(sub *setupSubscription) {
	subscribers := b.subscribers[sub.id]
	if _, active := subscribers[sub]; !active {
		return
	}
	delete(subscribers, sub)
	close(sub.events)
	if len(subscribers) == 0 {
		delete(b.subscribers, sub.id)
	}
}

func (s *Service) SubscribeWorktreeSetup(_ context.Context, req *worktreepb.SetupSubscribeRequest) (SetupSubscription, error) {
	if s == nil || s.setupBroker == nil {
		return nil, errors.New("worktree setup broker is required")
	}
	return s.setupBroker.Subscribe(req)
}
