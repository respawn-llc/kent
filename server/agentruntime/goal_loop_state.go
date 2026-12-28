package runtime

import (
	"context"
	"sync"
)

type goalLoopState struct {
	mu               sync.Mutex
	lifecycle        goalLoopLifecycleState
	pending          *goalLaunch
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
	s.cancelPendingLocked()
	if s.lifecycle.IsRunning() {
		s.lifecycle = goalLoopLifecycleStopping
	}
	s.mu.Unlock()
}

func (s *goalLoopState) CancelPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelPendingLocked()
}

func (s *goalLoopState) cancelPendingLocked() {
	if s.pending == nil {
		return
	}
	s.pending = nil
	if !s.lifecycle.IsRunning() {
		s.signalIdleLocked()
	}
}

// A user Step can request continuation while a stopped runner unwinds.
// An explicit start makes that request independent of Step publication.
func (s *goalLoopState) Admit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requestLocked(goalLaunch{timing: goalLaunchAfterPublication})
	return s.continuationEnforcedLocked()
}

func (s *goalLoopState) requestLocked(request goalLaunch) {
	if s.interruptPending {
		s.interruptPending = false
		if s.lifecycle.IsRunning() {
			s.lifecycle = goalLoopLifecycleStopping
		}
	}
	if s.lifecycle != goalLoopLifecycleRunning && (s.pending == nil || request.timing == goalLaunchReady) {
		s.pending = &request
	}
}

func (s *goalLoopState) PublishAdmission(accepted bool) *goalLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil || s.pending.timing != goalLaunchAfterPublication {
		return nil
	}
	if !accepted {
		s.cancelPendingLocked()
		return nil
	}
	s.pending.timing = goalLaunchReady
	return s.launchReadyLocked()
}

func (s *goalLoopState) Start(firstTurnAlreadyPrompted bool) *goalLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requestLocked(goalLaunch{timing: goalLaunchReady, firstTurnAlreadyPrompted: firstTurnAlreadyPrompted})
	return s.launchReadyLocked()
}

func (s *goalLoopState) Finish() *goalLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interruptPending = false
	s.lifecycle = goalLoopLifecycleIdle
	return s.launchReadyLocked()
}

func (s *goalLoopState) launchReadyLocked() *goalLaunch {
	if s.lifecycle.IsRunning() {
		return nil
	}
	if s.pending == nil {
		s.signalIdleLocked()
		return nil
	}
	if s.pending.timing != goalLaunchReady {
		return nil
	}
	launch := s.pending
	s.pending = nil
	s.lifecycle = goalLoopLifecycleRunning
	return launch
}

func (s *goalLoopState) signalIdleLocked() {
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
	for s.lifecycle.IsRunning() || s.pending != nil {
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
	return s.pending != nil || s.lifecycle == goalLoopLifecycleRunning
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
