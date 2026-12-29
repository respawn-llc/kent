package app

import (
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
)

type uiPendingInterrupt struct {
	sessionID runtimeids.SessionID
	stepID    *runtimeids.StepID
}

func (m *uiModel) isBusy() bool {
	if m == nil {
		return false
	}
	switch m.runtimeActivityProjection.GetState() {
	case runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING, runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT:
		return true
	default:
		return false
	}
}

func (m *uiModel) runtimeControlStep() *runtimepb.ActiveStep {
	if m == nil || !protoapi.RuntimeActivityActiveForControl(m.runtimeActivityProjection) {
		return nil
	}
	return m.runtimeActivityProjection.GetActiveStep()
}

func (m *uiModel) runtimeActivityBlocksInput() bool {
	if m == nil {
		return false
	}
	if m.runtimeActivityProjection.GetState() == runtimepb.ActivityState_RUNTIME_ACTIVITY_DRAINING {
		return false
	}
	return protoapi.RuntimeActivityActiveForControl(m.runtimeActivityProjection)
}

func (m *uiModel) applyRuntimeActivityProjection(activity *runtimepb.Activity) error {
	if m == nil {
		return nil
	}
	m.runtimeActivityProjection = activity
	m.reconcileMissingPromptRecoveryScope()
	if !protoapi.RuntimeActivityActiveForControl(activity) {
		m.activity = uiActivityIdle
		return nil
	}
	if activity.State == runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT {
		m.activity = uiActivityQuestion
	} else {
		m.activity = uiActivityRunning
	}
	return nil
}

func (m *uiModel) isCompacting() bool {
	if m == nil ||
		m.runtimeActivityProjection.GetState() != runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING {
		return false
	}
	switch m.runtimeActivityProjection.ActiveStep.ActiveKind {
	case runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_COMPACTION:
		return true
	default:
		return false
	}
}

func (m *uiModel) isReviewerActive() bool {
	if m == nil {
		return false
	}
	switch m.runtimeActivityProjection.GetReviewer() {
	case runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INVOKING, runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_ADDRESSING_FEEDBACK:
		return true
	default:
		return false
	}
}

func (m *uiModel) hasPendingInterrupt() bool {
	return m != nil && m.pendingInterrupt != nil
}

func (m *uiModel) blocksRuntimeInput() bool {
	return m != nil && (m.finalAnswerOperation != nil || m.isBusy() || m.runtimeActivityBlocksInput())
}
