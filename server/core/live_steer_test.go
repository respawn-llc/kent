package core

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/sessionruntime"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func TestLiveSteerRequiresActiveRun(t *testing.T) {
	app, store, _ := newRunThinkingSession(t, nil)
	sessionID := store.Meta().SessionID
	receipt, err := app.RuntimeLiveControlClient().LiveSteer(t.Context(), &runtimepb.LiveSteerRequest{
		SessionId: requestfixture.Selector(t, sessionID), QueueItemId: runtimeids.NewQueueItemID().String(), Text: "idle input",
	})
	if receipt != nil || !errors.Is(err, serverapi.ErrRuntimeNoActiveRun) {
		t.Fatalf("idle steer = %v, %v", receipt, err)
	}
}

func TestRunContinuationValidationPrecedesWorkflowReactivation(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	node := f.interrupt(t)
	id := *node.SessionID
	before, err := f.app.MetadataStore().ResolvePersistedSession(t.Context(), id.String())
	if err != nil {
		t.Fatal(err)
	}
	otherWorkspace := t.TempDir()
	other := testsetup.ProjectForWorkspace(t, f.app.MetadataStore(), otherWorkspace)
	for _, tc := range []struct {
		project, workspace, thinking string
	}{
		{project: other.ProjectID, workspace: otherWorkspace},
		{project: f.binding.ProjectID, workspace: f.binding.CanonicalRoot, thinking: "unsupported"},
	} {
		run, err := f.app.RunPromptClientForProjectWorkspace(t.Context(), tc.project, tc.workspace)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		result, err := run.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
			Intent: serverapi.OpenExistingSessionLaunchIntent(id), Prompt: "reject before reactivation",
			Overrides: serverapi.RunPromptOverrides{ThinkingLevel: tc.thinking},
		}), nil)
		cancel()
		if result != nil || err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("invalid continuation = %+v, %v", result, err)
		}
		if _, live := f.app.runtimeAuthority.SessionExecution(id); live {
			t.Fatal("validation failure restarted the Workflow execution")
		}
	}
	after, err := f.app.MetadataStore().ResolvePersistedSession(t.Context(), id.String())
	if err != nil || !reflect.DeepEqual(before.Meta.ChatSettings, after.Meta.ChatSettings) {
		t.Fatalf("validation failure changed settings: %v", err)
	}
	if current := f.waitInterrupted(t); !current.Reference.Equal(node.Reference) {
		t.Fatalf("validation failure moved the Current Node: %+v", current)
	}
}

func TestRunContinuationRetainsShortIDAfterWorkflowReactivation(t *testing.T) {
	f := newTaskRecoveryFixtureWithResumeSteps(t, scriptedllm.FinalAnswer(`{"transition":"done","commentary":"completed"}`))
	node := f.interrupt(t)
	id := *node.SessionID
	record, err := f.app.MetadataStore().ResolvePersistedSession(t.Context(), id.String())
	if err != nil || record.ShortID == nil {
		t.Fatalf("resolve numbered Session: %+v, %v", record, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := f.continueInterruptedRun(t, ctx, id)
	if err != nil || result.GetFinalAnswer() == "" || result.GetSessionId() != id.String() || result.GetShortId() != record.ShortID.Int64() {
		t.Fatalf("continued Session = %v, %v; want %s with Short ID %s", result, err, id, record.ShortID)
	}
}

func (f *taskRecoveryFixture) continueInterruptedRun(t *testing.T, ctx context.Context, id runtimeids.SessionID) (*runpromptpb.Success, error) {
	run, err := f.app.RunPromptClientForProjectWorkspace(ctx, f.binding.ProjectID, f.binding.CanonicalRoot)
	if err != nil {
		return nil, err
	}
	return run.RunPrompt(ctx, requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
		Intent: serverapi.OpenExistingSessionLaunchIntent(id), Prompt: "resume the interrupted Workflow Session",
	}), serverapi.RunPromptProgressFunc(func(event *runpromptpb.ProgressEvent) {
		if event.GetActiveSteerAccepted() != nil {
			f.second.Unblock()
		}
	}))
}

func TestAgentLiveSteerInterruptedAfterSelection(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	nodes, err := f.store.ListCurrentNodes(t.Context(), f.task.ID)
	if err != nil || len(nodes) != 1 || nodes[0].SessionID == nil {
		t.Fatalf("running Current Node = %+v, %v", nodes, err)
	}
	id := *nodes[0].SessionID
	a := f.app.runtimeAuthority
	caller := createCoreSettingsSession(t, f.app, f.app.Config(), f.binding.ProjectID).Meta().SessionID
	queueID := runtimeids.NewQueueItemID().String()
	receipt, err := f.app.RuntimeLiveControlClient().LiveSteer(t.Context(), &runtimepb.LiveSteerRequest{
		SessionId: requestfixture.Selector(t, id.String()), QueueItemId: queueID,
		CallerSessionId: &caller, Text: "agent steer while the Current Node is active",
	})
	if err != nil || receipt.GetQueueItemId() != queueID {
		t.Fatalf("active Workflow steer = %v, %v", receipt, err)
	}
	selected, err := a.SelectWorkflowSteer(t.Context(), id)
	if err != nil || selected == nil {
		t.Fatalf("classify active Workflow execution: %v, %v", selected, err)
	}
	prepared, err := a.PrepareSelectedWorkflowSteer(t.Context(), id, sessionruntime.AgentLiveSteer, *selected)
	if err != nil || prepared == nil || prepared.WorkflowExecution().Handle == nil {
		t.Fatalf("select active Workflow execution: %v", err)
	}
	f.interrupt(t)
	handle, changed, err := a.AcceptContinuation(t.Context(), sessionruntime.ContinuationInput{Session: id, Workflow: prepared,
		Message: runtime.QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "stale input"},
	})
	var rejected *serverapi.WorkflowSteerResumeRequired
	if handle != nil || changed || !errors.As(err, &rejected) || rejected.TaskID != f.task.ID {
		t.Fatalf("agent admission after interrupt = %v, %t, %v", handle, changed, err)
	}
	if _, live := a.SessionExecution(id); live {
		t.Fatal("agent steer reactivated interrupted work")
	}
}

func TestAgentLiveSteerRequiresActiveWorkflowExecution(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	caller := createCoreSettingsSession(t, f.app, f.app.Config(), f.binding.ProjectID).Meta().SessionID
	f.interruptAndDelete(t)
	node := f.waitInterrupted(t)
	if node.SessionID == nil {
		t.Fatal("interrupted node lost its Session")
	}
	receipt, err := f.app.RuntimeLiveControlClient().LiveSteer(t.Context(), &runtimepb.LiveSteerRequest{
		SessionId: requestfixture.Selector(t, node.SessionID.String()), QueueItemId: runtimeids.NewQueueItemID().String(),
		CallerSessionId: &caller, Text: "agent follow-up",
	})
	if receipt != nil || !errors.Is(err, serverapi.ErrRuntimeNoActiveRun) {
		t.Fatalf("interrupted Workflow steer = %v, %v", receipt, err)
	}
	if _, live := f.app.runtimeAuthority.SessionExecution(*node.SessionID); live {
		t.Fatal("agent steer restarted the interrupted Current Node")
	}
}
