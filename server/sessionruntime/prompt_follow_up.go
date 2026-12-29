package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type promptFollowUpKey struct {
	stepID     runtimeids.StepID
	toolCallID runtimeids.ToolCallID
}

type promptFollowUpSubscription struct {
	store      *executionPromptStore
	key        promptFollowUpKey
	successors []string
	events     chan *promptpb.FollowUpEvent
}

func (a *Authority) SubscribePromptFollowUp(
	_ context.Context,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	toolCallID runtimeids.ToolCallID,
) (serverapi.PromptFollowUpSubscription, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	execution := a.sessionExecution(sessionID)
	if execution == nil {
		return nil, serverapi.ErrPromptNotFound
	}
	return execution.prompts.subscribePromptFollowUp(stepID, toolCallID)
}

func (s *executionPromptStore) subscribePromptFollowUp(
	stepID runtimeids.StepID,
	toolCallID runtimeids.ToolCallID,
) (serverapi.PromptFollowUpSubscription, error) {
	if s == nil || s.authority == nil {
		return nil, errors.New("session runtime authority is required")
	}
	resource, ok := s.scope.Resource()
	if !ok {
		return nil, errors.New("prompt follow-up requires an agent Session scope")
	}
	key := promptFollowUpKey{stepID, toolCallID}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, serverapi.ErrPromptNotFound
	}
	if s.promptFollowUps[key] != nil {
		return nil, fmt.Errorf(
			"prompt follow-up subscription is already active for session %s step %s prompt %s",
			resource.SessionID(),
			key.stepID,
			key.toolCallID,
		)
	}
	entry := s.pending[string(toolCallID)]
	if entry == nil || entry.snapshot.Request.StepID != key.stepID.String() {
		return nil, serverapi.ErrPromptNotFound
	}
	if s.promptFollowUps == nil {
		s.promptFollowUps = make(map[promptFollowUpKey]*promptFollowUpSubscription)
	}
	subscription := &promptFollowUpSubscription{store: s, key: key, events: make(chan *promptpb.FollowUpEvent, 1)}
	s.promptFollowUps[key] = subscription
	return subscription, nil
}

func (s *executionPromptStore) resolvePromptFollowUpLocked(
	stepID runtimeids.StepID,
	toolCallID runtimeids.ToolCallID,
	successors []string,
) {
	key := promptFollowUpKey{stepID, toolCallID}
	state := s.promptFollowUps[key]
	if state == nil {
		return
	}
	state.successors = successors
	if len(state.successors) == 0 {
		s.emitPromptFollowUpLocked(key, promptpb.FollowUpKind_FOLLOW_UP_KIND_NO_PREPARED_SUCCESSOR)
		return
	}
	for _, successorID := range state.successors {
		if _, pending := s.pending[successorID]; pending {
			s.emitPromptFollowUpLocked(key, promptpb.FollowUpKind_FOLLOW_UP_KIND_SUCCESSOR_READY)
			return
		}
	}
}

func (s *executionPromptStore) observePromptFollowUpsLocked(rawStepID string, successorID string) {
	stepID, err := runtimeids.ParseStepID(rawStepID)
	if err != nil {
		return
	}
	for key, state := range s.promptFollowUps {
		if key.stepID == stepID && slices.Contains(state.successors, successorID) {
			s.emitPromptFollowUpLocked(key, promptpb.FollowUpKind_FOLLOW_UP_KIND_SUCCESSOR_READY)
		}
	}
}

func (s *executionPromptStore) closePromptFollowUpsLocked() {
	for key := range s.promptFollowUps {
		s.emitPromptFollowUpLocked(key, promptpb.FollowUpKind_FOLLOW_UP_KIND_EXECUTION_CLOSED)
	}
}

func (s *executionPromptStore) emitPromptFollowUpLocked(
	key promptFollowUpKey,
	kind promptpb.FollowUpKind,
) {
	state := s.promptFollowUps[key]
	if state == nil {
		return
	}
	delete(s.promptFollowUps, key)
	state.events <- &promptpb.FollowUpEvent{Kind: kind}
	close(state.events)
}

func (s *promptFollowUpSubscription) Next(ctx context.Context) (*promptpb.FollowUpEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case event, ok := <-s.events:
		if !ok {
			return nil, io.EOF
		}
		return event, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (s *promptFollowUpSubscription) Close() error {
	if s == nil {
		return nil
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if s.store.promptFollowUps[s.key] == s {
		delete(s.store.promptFollowUps, s.key)
		close(s.events)
	}
	return nil
}
