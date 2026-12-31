package core

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
)

func TestLiveSteerStartsIdleSession(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	app, store, _ := newRunThinkingSession(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		select {
		case <-release:
			modelstub.WriteCompletedResponseStream(w, "done", 1, 1)
		case <-r.Context().Done():
		}
	})
	defer close(release)
	sessionID := store.Meta().SessionID
	queueID := runtimeids.NewQueueItemID().String()
	const text = "distinctive idle steering input"
	receipt, err := app.RuntimeLiveControlClient().LiveSteer(ctx, &runtimepb.LiveSteerRequest{
		SessionId: requestfixture.Selector(t, sessionID), QueueItemId: queueID, Text: text,
	})
	if err != nil {
		t.Fatalf("accept idle steer before provider outcome: %v", err)
	}
	if receipt.GetQueueItemId() != queueID {
		t.Fatalf("accepted Queue Item = %s, want %s", receipt.GetQueueItemId(), queueID)
	}
	if receipt.GetSession().GetSessionId() != sessionID || receipt.GetDisposition() != runtimepb.LiveSteerDisposition_LIVE_STEER_DISPOSITION_STARTED {
		t.Fatalf("idle-start receipt = %v", receipt)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("accepted run did not reach provider")
	}
	requireCommittedSteer(t, app, sessionID, text, queueID)
}

func requireCommittedSteer(t *testing.T, app *Core, sessionID, text, queueID string) {
	t.Helper()
	view, err := session.ResolvePersistedSessionView(t.Context(), app.MetadataStore(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	records, err := view.ReadNewestSegmentBackward(nil)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, record := range records.Records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatal(err)
		}
		message, ok := payload.(session.MessageRecord)
		if !ok || message.Role != session.MessageRoleUser || message.Content == nil || *message.Content != text {
			continue
		}
		count++
		if len(message.QueueItemIDs) != 1 || message.QueueItemIDs[0] != queueID {
			t.Fatalf("committed input provenance = %v, want [%s]", message.QueueItemIDs, queueID)
		}
	}
	if count != 1 {
		t.Fatalf("committed user messages = %d, want 1", count)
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
	if err != nil || receipt.GetQueueItemId() != queueID || receipt.GetDisposition() != runtimepb.LiveSteerDisposition_LIVE_STEER_DISPOSITION_STEERED {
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

func TestHumanLiveSteerResumesWorkflowAfterClientLeaves(t *testing.T) {
	delivered := testsetup.NewStartBarrier()
	first := scriptedllm.Step{Response: llm.Response{Assistant: llm.Message{
		Role: llm.RoleAssistant, Content: textutil.Value("Continuing the assigned work."),
		Phase: textutil.Value(llm.MessagePhaseCommentary),
	}}}
	second := scriptedllm.FinalAnswer(`{"commentary":"completed"}`)
	second.BeforeResponse = delivered.ArriveAndWait
	f := newTaskRecoveryFixtureWithResumeSteps(t, first, second)
	defer delivered.Unblock()
	node := f.interrupt(t)
	if node.SessionID == nil {
		t.Fatal("interrupted node lost its Session")
	}
	id := *node.SessionID
	publication := testsetup.NewStartBarrier()
	f.beforePublication.Store(publication)
	defer publication.Unblock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queueID := runtimeids.NewQueueItemID().String()
	const text = "continue this exact Current Node"
	submit := testsetup.Start(func() (*runtimepb.LiveSteerSuccess, error) {
		return f.app.RuntimeLiveControlClient().LiveSteer(ctx, &runtimepb.LiveSteerRequest{
			SessionId: requestfixture.Selector(t, id.String()), QueueItemId: queueID, Text: text,
		})
	})
	waitRecoveryModel(t, publication, f.store, f.task.ID)
	cancel()
	select {
	case result := <-submit:
		if result.Value != nil || !errors.Is(result.Err, context.Canceled) {
			t.Fatalf("canceled receipt wait = %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("client did not stop waiting for its receipt")
	}
	publication.Unblock()
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	handle, live := f.app.runtimeAuthority.SessionExecution(id)
	if !live {
		t.Fatal("Workflow did not publish the selected Session execution")
	}
	scope, scoped := handle.Scope().Workflow()
	if !scoped || !scope.CurrentNode.Equal(node.Reference) {
		t.Fatalf("resumed Current Node = %+v, want %+v", scope, node.Reference)
	}
	f.second.Unblock()
	waitRecoveryModel(t, delivered, f.store, f.task.ID)
	requireCommittedSteer(t, f.app, id.String(), text, queueID)
}

func TestAgentLiveSteerRequiresWorkflowTaskResume(t *testing.T) {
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
	var rejected *serverapi.WorkflowSteerResumeRequired
	if receipt != nil || !errors.As(err, &rejected) || rejected.TaskID != f.task.ID {
		t.Fatalf("agent steer = %v, %v; want Resume required for %s", receipt, err, f.task.ID)
	}
	if _, live := f.app.runtimeAuthority.SessionExecution(*node.SessionID); live {
		t.Fatal("agent steer restarted the interrupted Current Node")
	}
}
