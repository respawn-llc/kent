package runtime

import (
	"context"
	"sync"
)

type goalLoopState struct {
	mu               sync.Mutex
	lifecycle        goalLoopLifecycleState
	interruptPending bool
	changed          chan struct{}
}

func newGoalLoopState() *goalLoopState {
	return &goalLoopState{changed: make(chan struct{})}
}

func (s *goalLoopState) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.interruptPending = false
	switch s.lifecycle {
	case goalLoopLifecycleAdmitted:
		s.releaseLocked()
	case goalLoopLifecycleRunning, goalLoopLifecycleRestartPending:
		s.lifecycle = goalLoopLifecycleStopping
	}
	s.mu.Unlock()
}

// The user Step owns publication. Until it succeeds, the Goal can keep the
// Run open but cannot execute a model request.
func (s *goalLoopState) Admit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifecycle == goalLoopLifecycleIdle && !s.interruptPending {
		s.lifecycle = goalLoopLifecycleAdmitted
	}
	return s.continuationEnforcedLocked()
}

func (s *goalLoopState) PublishAdmission(accepted bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifecycle != goalLoopLifecycleAdmitted {
		return false
	}
	if !accepted {
		s.releaseLocked()
		return false
	}
	s.lifecycle = goalLoopLifecycleRunning
	return true
}

func (s *goalLoopState) Start() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.interruptPending {
		s.interruptPending = false
		switch s.lifecycle {
		case goalLoopLifecycleRunning, goalLoopLifecycleStopping, goalLoopLifecycleRestartPending:
			s.lifecycle = goalLoopLifecycleRestartPending
			return false
		}
	}
	switch s.lifecycle {
	case goalLoopLifecycleAdmitted, goalLoopLifecycleRunning, goalLoopLifecycleRestartPending:
		return false
	case goalLoopLifecycleStopping:
		s.lifecycle = goalLoopLifecycleRestartPending
		return false
	}
	s.lifecycle = goalLoopLifecycleRunning
	return true
}

func (s *goalLoopState) Finish(active bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interruptPending = false
	if s.lifecycle == goalLoopLifecycleRestartPending && active {
		s.lifecycle = goalLoopLifecycleRunning
		return true
	}
	s.releaseLocked()
	return false
}

func (s *goalLoopState) releaseLocked() {
	s.lifecycle = goalLoopLifecycleIdle
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *goalLoopState) CanContinue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lifecycle == goalLoopLifecycleRunning
}

func (s *goalLoopState) Running() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lifecycle.IsRunning()
}

func (s *goalLoopState) Wait(ctx context.Context) error {
	s.mu.Lock()
	for s.lifecycle != goalLoopLifecycleIdle {
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
		s.mu.Lock()
	}
	s.mu.Unlock()
	return nil
}

func (s *goalLoopState) ContinuationEnforced() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.continuationEnforcedLocked()
}

func (s *goalLoopState) continuationEnforcedLocked() bool {
	if s.interruptPending {
		return false
	}
	return s.lifecycle == goalLoopLifecycleAdmitted || s.lifecycle == goalLoopLifecycleRunning || s.lifecycle == goalLoopLifecycleRestartPending
}

func (s *goalLoopState) MarkInterruptPending() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.interruptPending = true
	s.mu.Unlock()
}

func (s *goalLoopState) ClearInterruptPending() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.interruptPending = false
	s.mu.Unlock()
}

func (s *goalLoopState) CommitInterrupt() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.interruptPending = false
	if s.lifecycle == goalLoopLifecycleRunning {
		s.lifecycle = goalLoopLifecycleStopping
	}
	s.mu.Unlock()
}
