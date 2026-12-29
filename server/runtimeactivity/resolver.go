package runtimeactivity

import (
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"fmt"
)

type RegistrySnapshot struct {
	Registered     bool
	QueueAccepting bool
	Draining       bool
	Closing        bool
	Starting       bool
}

type ActiveStepSnapshot struct {
	StepID                string
	ActiveKind            runtimepb.ActivityActiveKind
	OwningAgentTurnStepID *string
}

type ResolverSnapshot struct {
	Registry      RegistrySnapshot
	Active        *ActiveStepSnapshot
	Reviewer      runtimepb.ReviewerActivity
	LiveRunActive bool
	PromptWait    bool
}

func ResolveRuntimeActivity(snapshot ResolverSnapshot) (*runtimepb.Activity, error) {
	return resolveRuntimeFeedActivity(snapshot)
}

func resolveRuntimeFeedActivity(snapshot ResolverSnapshot) (*runtimepb.Activity, error) {
	activity := &runtimepb.Activity{Reviewer: snapshot.Reviewer}
	if activity.Reviewer == runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_UNSPECIFIED {
		activity.Reviewer = runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE
	}
	if !snapshot.Registry.Registered {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
	} else if snapshot.Registry.Closing {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_CLOSING
	} else if snapshot.Registry.Draining {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_DRAINING
	} else if snapshot.Active != nil {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING
		if snapshot.PromptWait {
			activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT
		}
		stepID, err := runtimeids.ParseStepID(snapshot.Active.StepID)
		if err != nil {
			return &runtimepb.Activity{}, fmt.Errorf("parse runtime active step id: %w", err)
		}
		activity.ActiveStep = &runtimepb.ActiveStep{
			StepId:                stepID.String(),
			ActiveKind:            snapshot.Active.ActiveKind,
			OwningAgentTurnStepId: snapshot.Active.OwningAgentTurnStepID,
		}
		activity.QueueAccepting = snapshot.Registry.QueueAccepting
	} else if snapshot.LiveRunActive {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_DRAINING
	} else if snapshot.Registry.Starting {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_STARTING
	} else {
		activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE
		activity.QueueAccepting = snapshot.Registry.QueueAccepting
	}
	return activity, nil
}
