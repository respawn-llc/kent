package runtime

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
)

type reviewerRuntimeState struct {
	mu         sync.Mutex
	client     *observedModelClient
	factory    func() (*observedModelClient, error)
	active     *runtimeids.StepID
	phase      runtimepb.ReviewerActivity
	connection *connectionBundle
}

func (s *reviewerRuntimeState) clientForConnection(bundle *connectionBundle, factory func() (llm.Client, error)) (*observedModelClient, error) {
	s.mu.Lock()
	if s.connection == bundle {
		client := s.client
		s.mu.Unlock()
		return client, nil
	}
	s.mu.Unlock()
	client, err := factory()
	if err != nil {
		return nil, err
	}
	observed := newObservedModelClient(client)
	s.mu.Lock()
	previous := s.client
	s.client, s.connection = observed, bundle
	s.mu.Unlock()
	if err := previous.Close(); err != nil {
		return nil, err
	}
	return observed, nil
}

func newReviewerRuntimeState(client llm.Client, factory func() (llm.Client, error)) *reviewerRuntimeState {
	var observedFactory func() (*observedModelClient, error)
	if factory != nil {
		observedFactory = func() (*observedModelClient, error) {
			client, err := factory()
			if err != nil {
				return nil, err
			}
			return newObservedModelClient(client), nil
		}
	}
	return &reviewerRuntimeState{
		client:  newObservedModelClient(client),
		factory: observedFactory,
		phase:   runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
	}
}

func (s *reviewerRuntimeState) Reserve(stepID string) bool {
	if s == nil {
		return false
	}
	normalized := strings.TrimSpace(stepID)
	if normalized == "" {
		panic("reviewer active step id is required")
	}
	active, err := runtimeids.ParseStepID(normalized)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil {
		return false
	}
	s.active = &active
	s.phase = runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE
	return true
}

func (s *reviewerRuntimeState) Start(stepID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil ||
		s.active.String() != strings.TrimSpace(stepID) ||
		s.phase != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE {
		return false
	}
	s.phase = runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INVOKING
	return true
}

func (s *reviewerRuntimeState) Clear(stepID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != nil && s.active.String() == strings.TrimSpace(stepID) {
		s.active = nil
		s.phase = runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE
		return true
	}
	return false
}

func (s *reviewerRuntimeState) Active() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active != nil
}

func (s *reviewerRuntimeState) Activity() runtimepb.ReviewerActivity {
	if s == nil {
		return runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase
}

func (e *Engine) ReviewerActive() bool {
	return e != nil && e.reviewerRuntimeState().Active()
}

func (e *Engine) ReviewerActivity() runtimepb.ReviewerActivity {
	if e == nil {
		return runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE
	}
	if e.liveRun.supervisorTriggered() {
		return runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_ADDRESSING_FEEDBACK
	}
	return e.reviewerRuntimeState().Activity()
}

func (e *Engine) startReviewerActivity(stepID string) (bool, error) {
	if e == nil || e.closed.Load() {
		return false, ErrEngineClosed
	}
	var started bool
	err := e.steerOrdered(sessionSteeringProvenance(), steering.ReviewerStart[*outputReducer](stepID, &started))
	return started, err
}

func (e *outputReducer) ReviewerStart(stepID string, started *bool) error {
	if !e.reviewerRuntimeState().Start(stepID) {
		return nil
	}
	if err := e.RuntimeActivityChanged(); err != nil {
		e.reviewerRuntimeState().Clear(stepID)
		return err
	}
	*started = true
	return nil
}

func (e *Engine) reserveReviewerActivity(stepID string) bool {
	if e == nil || e.closed.Load() {
		return false
	}
	e.outputMutationMu.Lock()
	defer e.outputMutationMu.Unlock()
	return e.reviewerRuntimeState().Reserve(stepID)
}

func (e *Engine) releaseReviewerActivity(stepID string) {
	if e == nil {
		return
	}
	e.outputMutationMu.Lock()
	defer e.outputMutationMu.Unlock()
	e.reviewerRuntimeState().Clear(stepID)
}

func (e *Engine) completeReviewerActivity(stepID string) error {
	if e == nil {
		return nil
	}
	return e.steerOrdered(sessionSteeringProvenance(), steering.ReviewerComplete[*outputReducer](stepID))
}

func (e *outputReducer) ReviewerComplete(stepID string) error {
	if !e.reviewerRuntimeState().Clear(stepID) {
		return nil
	}
	return e.RuntimeActivityChanged()
}

func (s *reviewerRuntimeState) Client() *observedModelClient {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

func (s *reviewerRuntimeState) EnsureClient() error {
	if s == nil {
		return errors.New("reviewer state is not configured")
	}
	s.mu.Lock()
	if s.client != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if s.factory == nil {
		return errors.New("reviewer client is not configured")
	}
	client, err := s.factory()
	if err != nil {
		return fmt.Errorf("configure reviewer client: %w", err)
	}
	s.mu.Lock()
	if s.client == nil {
		s.client = client
		client = nil
	}
	s.mu.Unlock()
	return client.Close()
}
