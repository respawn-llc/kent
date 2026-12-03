package runtimeactivity

import (
	"fmt"

	"core/server/agentruntime"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
)

func ActiveStepFromRuntimeSnapshot(snapshot *runtime.RunSnapshot) *ActiveStepSnapshot {
	if snapshot == nil {
		return nil
	}
	return &ActiveStepSnapshot{
		StepID:     snapshot.StepID,
		ActiveKind: MustClientActiveKindFromRuntime(snapshot.ActiveKind),
		Reason:     MustClientActiveStepReason(snapshot.ProviderOverloadReason),
	}
}

type ActiveStepSnapshotProvider interface {
	ActiveStepSnapshot() *runtime.RunSnapshot
}

type ActiveSessionSnapshot struct {
	SessionID string
	Activity  *runtimepb.Activity
}

func ActiveStepFromProvider(provider ActiveStepSnapshotProvider) *ActiveStepSnapshot {
	if provider == nil {
		return nil
	}
	return ActiveStepFromRuntimeSnapshot(provider.ActiveStepSnapshot())
}

func ClientActiveKindFromRuntime(kind runtime.ActiveKind) (runtimepb.ActivityActiveKind, error) {
	switch kind {
	case runtime.ActiveKindUserTurn:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN, nil
	case runtime.ActiveKindGoalLoop:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_GOAL_LOOP, nil
	case runtime.ActiveKindWorkflowTurn:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_WORKFLOW_TURN, nil
	case runtime.ActiveKindCompaction:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_COMPACTION, nil
	case runtime.ActiveKindUserShell:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_SHELL, nil
	case runtime.ActiveKindBackground:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_BACKGROUND, nil
	case runtime.ActiveKindRuntimeMaintenance:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_RUNTIME_MAINTENANCE, nil
	default:
		return runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_UNSPECIFIED, fmt.Errorf("unmapped runtime active kind %q", kind)
	}
}

func MustClientActiveKindFromRuntime(kind runtime.ActiveKind) runtimepb.ActivityActiveKind {
	mapped, err := ClientActiveKindFromRuntime(kind)
	if err != nil {
		panic(err)
	}
	return mapped
}

func MustClientActiveStepReason(reason *runtime.ActiveStepReason) *runtimepb.ActiveStepReason {
	if reason == nil {
		return nil
	}
	switch *reason {
	case runtime.ActiveStepReasonModelProviderOverloadPolling:
		mapped := runtimepb.ActiveStepReason_RUNTIME_ACTIVE_STEP_REASON_MODEL_PROVIDER_OVERLOAD_POLLING
		return &mapped
	default:
		panic(fmt.Sprintf("unmapped runtime active step reason %d", *reason))
	}
}
