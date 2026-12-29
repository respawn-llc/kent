package runtimewire

import (
	"context"
	"fmt"

	"core/server/agentruntime"
	"core/server/runtimeactivity"
	"core/shared/invariant"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
)

type RuntimeReadModelPublisher interface {
	PublishRuntimeReadModelUpdate(sessionID string, update *runtimepb.ReadModelUpdate)
	RuntimeActivityRegistrySnapshot(sessionID string) runtimeactivity.RegistrySnapshot
	RuntimeReadModelFeedSnapshot(ctx context.Context, sessionID string) (*runtimepb.ReadModelUpdate, error)
}

func NewStepLifecycle(publisher RuntimeReadModelPublisher) runtime.StepLifecycle {
	if publisher == nil {
		return nil
	}
	policy := invariant.NewPolicy()
	return func(sessionID string, run runtime.RunSnapshot) error {
		return publishStepLifecycle(publisher, policy, sessionID, run)
	}
}

func publishStepLifecycle(publisher RuntimeReadModelPublisher, policy invariant.Policy, sessionID string, run runtime.RunSnapshot) error {
	snapshot, err := publisher.RuntimeReadModelFeedSnapshot(context.Background(), sessionID)
	if err == nil {
		if snapshot.Activity.State == runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
			snapshot.Activity = &runtimepb.Activity{
				State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
				Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
				QueueAccepting: true,
			}
		}
		publisher.PublishRuntimeReadModelUpdate(sessionID, snapshot)
		return nil
	}
	cause := "step_ended"
	if run.Status == runtime.RunStatusRunning {
		cause = "step_began"
	}
	policy.Check(false, invariant.ReadModelPublicationDiagnostic(invariant.ReadModelPublicationDiagnosticInput{
		Operation:        "runtime_step_lifecycle",
		SessionID:        sessionID,
		PublicationCause: cause,
		ResolverInputs:   fmt.Sprintf("%+v", run),
		OwnerSnapshots:   fmt.Sprintf("%+v", publisher.RuntimeActivityRegistrySnapshot(sessionID)),
		ProviderError:    err.Error(),
	}))
	if run.Status == runtime.RunStatusRunning {
		return nil
	}
	recovery, err := publisher.RuntimeReadModelFeedSnapshot(context.Background(), sessionID)
	if err != nil {
		return err
	}
	publisher.PublishRuntimeReadModelUpdate(sessionID, recovery)
	return nil
}
