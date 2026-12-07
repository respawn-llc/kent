package core

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/authmanager"
	"core/server/llm"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/tools"
	"core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/textutil"
	"google.golang.org/protobuf/proto"
)

func TestSessionCatalogPendingPromptTransitions(t *testing.T) {
	for _, test := range []struct {
		name           string
		firstApproval  bool
		secondApproval bool
	}{
		{name: "question_then_approval", secondApproval: true},
		{name: "approval_then_question", firstApproval: true},
		{name: "two_questions"},
		{name: "two_approvals", firstApproval: true, secondApproval: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			exerciseSessionCatalogPromptTransitions(t, test.firstApproval, test.secondApproval, false)
		})
	}
}

// A fixed creation time is supplied only at the production prompt-feed
// boundary: the Authority's AwaitPromptResolution sets time.Now itself.
// This covers the catalog/LiveWatch projection of the tie, not answering it.
func TestSessionCatalogPendingPromptCreationTimeTie(t *testing.T) {
	t.Run("earlier_id_is_approval", func(t *testing.T) {
		exerciseSessionCatalogPromptTransitions(t, false, true, true)
	})
	t.Run("earlier_id_is_question", func(t *testing.T) {
		exerciseSessionCatalogPromptTransitions(t, true, false, true)
	})
}

func exerciseSessionCatalogPromptTransitions(t *testing.T, firstApproval, secondApproval, sameCreationTime bool) {
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.Frequency = "off"
	cfg := testsetup.ProgrammaticConfig(t, settings)
	meta := testsetup.OpenStore(t, cfg.PersistenceRoot)
	binding, err := meta.RegisterWorkspaceBinding(t.Context(), cfg.WorkspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	control, err := meta.RegisterWorkspaceBinding(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if control.ProjectID == binding.ProjectID {
		t.Fatal("control subscription is not scoped to another Project")
	}
	emitStream, streamed, releaseProvider := make(chan struct{}), make(chan struct{}), make(chan struct{})
	emit := sync.OnceFunc(func() { close(emitStream) })
	release := sync.OnceFunc(func() { close(releaseProvider) })
	reasoningSource := &llm.ReasoningSourceCoordinate{
		OutputIndex: textutil.Value(int64(0)), PartIndex: textutil.Value(int64(0)),
	}
	model := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{{
		BeforeResponse: func(ctx context.Context) error {
			select {
			case <-emitStream:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		StreamDeltas: []llm.AssistantDelta{{
			Text: "Done", Phase: llm.MessagePhaseFinal, OutputIndex: textutil.Value(int64(1)),
		}},
		ReasoningDeltas: []llm.ReasoningSummaryDelta{{
			SourceCoordinate: reasoningSource, Role: "reasoning", Text: "Plan",
			CurrentStatus: &llm.ReasoningStatus{Text: "Planning"},
		}},
		AfterResponse: func(ctx context.Context) error {
			close(streamed)
			select {
			case <-releaseProvider:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Response: llm.Response{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("Done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Reasoning: []llm.ReasoningEntry{{Role: textutil.Value("reasoning"), Text: "Plan", SourceCoordinate: reasoningSource}},
			Usage:     llm.Usage{WindowTokens: 200000},
		},
	}}})
	app := newCoreTestAppWithOptions(t, cfg, auth.EmptyState(), Options{
		MetadataStore: meta,
		RuntimeClientFactory: runtimewire.RuntimeClientFactoryFunc(func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return model, nil
		}),
	})
	defer emit()
	defer release()
	store := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
	if err := store.SetName(textutil.Value("Prompt transitions")); err != nil {
		t.Fatal(err)
	}
	neighbor := createCoreSettingsSession(t, app, cfg, binding.ProjectID)
	if err := neighbor.SetName(textutil.Value("Unrelated Session")); err != nil {
		t.Fatal(err)
	}
	id := store.Identity().ID
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err = app.SessionRuntimeClient().ActivateSessionRuntime(ctx, serverapi.SessionRuntimeActivateRequest{
		SessionID: id,
		SessionRuntimePreparationOptions: serverapi.SessionRuntimePreparationOptions{
			ActiveSettings: cfg.Settings, Source: cfg.Source,
			QuestionsEnabled: textutil.Value(true), AutoCompactionEnabled: textutil.Value(false),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	subscribe := func(projectID string) apicontract.WorkflowEventSubscription {
		t.Helper()
		sub, err := app.WorkflowClient().SubscribeWorkflowProject(ctx, &workflowpb.ProjectSubscribeRequest{ProjectId: &projectID})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Close() })
		return sub
	}
	catalog, otherCatalog := subscribe(binding.ProjectID), subscribe(control.ProjectID)
	// The transcript is a separate verification observer: prove the provider's
	// callbacks crossed the real runtime event path, not just the script gate.
	transcript, err := app.SessionTranscriptClient().SubscribeSessionTranscript(ctx, &transcriptpb.SubscribeRequest{
		SessionId: requestfixture.Selector(t, id.String()),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer transcript.Close()

	input, err := protoapi.UserTurnInputToProto(runtimeinput.Text("Continue"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.RuntimeControlClient().SubmitUserTurn(ctx, &runtimepb.SubmitUserTurnRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: id.String(), Input: input,
	}); err != nil {
		t.Fatal(err)
	}
	if err := model.WaitUntilActive(ctx); err != nil {
		t.Fatal(err)
	}
	authority := app.bundles.Runtime.runtimeAuthority
	registry := app.bundles.Runtime.runtimeRegistry
	handle, live := authority.SessionExecution(id)
	if !live {
		t.Fatal("provider entry did not have an exact live execution")
	}
	activity, err := registry.RuntimeReadModelFeedSnapshot(ctx, id.String())
	if err != nil || activity.GetActivity().GetActiveStep() == nil {
		t.Fatal("provider entry did not have an active Step")
	}
	step, err := runtimeids.ParseStepID(activity.GetActivity().GetActiveStep().GetStepId())
	if err != nil {
		t.Fatal(err)
	}

	// The provider remains held as the actual execution phase. Each request
	// enters its exact execution's prompt store and is resolved by the ordinary
	// Authority answer command except in the deterministic feed tie scenario.
	createdAt := time.Now().UTC()
	register := func(toolCallID string, approval bool) <-chan error {
		t.Helper()
		request := tools.AskQuestionRequest{StepID: step.String(), ToolCallID: toolCallID, Question: "Continue?"}
		if approval {
			request.Approval = true
			request.ApprovalOptions = []tools.AskQuestionApprovalOption{{Decision: tools.AskQuestionApprovalDecisionDeny}}
		}
		done := make(chan error, 1)
		if sameCreationTime {
			if err := registry.PromptPendingScope(handle.Scope(), request, createdAt); err != nil {
				t.Fatal(err)
			}
			done <- nil
			return done
		}
		go func() {
			_, err := authority.AwaitPromptResolution(ctx, handle.Scope().ID(), request)
			done <- err
		}()
		return done
	}
	resolve := func(toolCallID string, approval bool, done <-chan error) {
		t.Helper()
		if sameCreationTime {
			if err := registry.PromptResolvedScope(handle.Scope(), toolCallID); err != nil {
				t.Fatal(err)
			}
			return
		}
		var payload sessionruntime.PromptAnswerPayload = sessionruntime.PromptQuestionAnswerCommand{
			Answer: tools.AskQuestionAnswer{Freeform: textutil.Value("Continue")},
		}
		if approval {
			payload = sessionruntime.PromptApprovalAnswerCommand{
				Answer: tools.AskQuestionApproval{Decision: tools.AskQuestionApprovalDecisionDeny},
			}
		}
		results, err := authority.ResolvePromptBatch(ctx, id, step, []sessionruntime.PromptAnswerCommand{{
			ToolCallID: clientui.ToolCallID(toolCallID), Payload: payload,
		}})
		if err != nil || len(results) != 1 || results[0].Outcome != sessionruntime.PromptAnswerOutcomeResolved {
			t.Fatalf("resolve %s: results=%+v err=%v", toolCallID, results, err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	waitPrompts := func(count int) {
		t.Helper()
		want := runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT
		if count == 0 {
			want = runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING
		}
		deadline, _ := ctx.Deadline()
		testsetup.RequireUntil(t, deadline, time.Millisecond, func() bool {
			activity, available := registry.RuntimeMainViewSnapshot(id.String())
			return available && activity.GetActivity().GetState() == want && len(registry.ListPendingPrompts(id.String())) == count
		}, "waiting for %d prompts with Activity=%v", count, want)
	}
	checkPending := func(toolCallID string, approval bool) {
		t.Helper()
		watch, err := app.RuntimeLiveControlClient().LiveWatch(ctx, &promptpb.LiveWatchRequest{
			SessionId: requestfixture.Selector(t, id.String()),
		})
		if err != nil {
			t.Fatal(err)
		}
		question := watch.GetOutcome().GetQuestion()
		want := projectpb.SessionStatus_SESSION_STATUS_WAITING_FOR_QUESTION
		if approval {
			want = projectpb.SessionStatus_SESSION_STATUS_WAITING_FOR_APPROVAL
			if question.GetApproval().GetToolCallId() != toolCallID {
				t.Fatalf("LiveWatch picked %v, want Approval %s", question, toolCallID)
			}
		} else if question.GetAsk().GetToolCallId() != toolCallID {
			t.Fatalf("LiveWatch picked %v, want Question %s", question, toolCallID)
		}
		requireCatalogSessionStatus(t, app, binding.ProjectID, id.String(), projectpb.SessionCategory_SESSION_CATEGORY_MAIN, want)
	}
	readCatalogUpdate := func(nextCtx context.Context, sub apicontract.WorkflowEventSubscription, projectID string) bool {
		t.Helper()
		for {
			event, err := sub.Next(nextCtx)
			if errors.Is(err, context.DeadlineExceeded) {
				return false
			}
			if err != nil {
				t.Fatal(err)
			}
			if event.Resource != workflowpb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG {
				continue
			}
			if event.Action != workflowpb.ProjectEventAction_WORKFLOW_PROJECT_EVENT_ACTION_UPDATED ||
				event.GetProjectId() != projectID || event.PrimaryEntityId != projectID {
				t.Errorf("unexpected catalog event: %v", event)
			}
			return true
		}
	}
	nextCatalogUpdate := func() {
		t.Helper()
		nextCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if !readCatalogUpdate(nextCtx, catalog, binding.ProjectID) {
			t.Errorf("no catalog update for Project %s", binding.ProjectID)
		}
	}
	drainSetupUpdates := func() {
		t.Helper()
		nextCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		for readCatalogUpdate(nextCtx, catalog, binding.ProjectID) {
			// Multiple invalidations of the previous transition are permitted.
		}
	}
	page := func() *projectpb.SessionPageSuccess {
		t.Helper()
		result, err := app.ProjectViewClient().ListSessionPage(ctx, &projectpb.SessionPageRequest{
			ProjectId: binding.ProjectID, Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Sessions) != 2 {
			t.Fatalf("catalog has %d rows, want active and unrelated Session", len(result.Sessions))
		}
		return result
	}
	checkStatusOnlyChange := func(before *projectpb.SessionPageSuccess) {
		t.Helper()
		after := page()
		// Compare whole pages while disregarding only the affected Session's
		// new Status: order, timestamps, membership and neighbor must be stable.
		for _, row := range before.Sessions {
			if row.SessionId == id.String() {
				for _, next := range after.Sessions {
					if next.SessionId == row.SessionId {
						row.Status = next.Status
						break
					}
				}
			}
		}
		if !proto.Equal(before, after) {
			t.Errorf("status transition changed catalog data beyond affected Status: before=%v after=%v", before, after)
		}
	}

	// Establish a transition before the first pending prompt. The second
	// request has a lexicographically earlier ID; chronological ordering wins
	// except in the tie scenario.
	waitPrompts(0)
	nextCatalogUpdate()
	requireCatalogSessionStatus(t, app, binding.ProjectID, id.String(), projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_WORKING)
	drainSetupUpdates()
	// While the same Step is held, emit actual assistant and reasoning
	// callbacks via the scripted provider. No catalog change may result.
	emit()
	select {
	case <-streamed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var sawAssistantDelta, sawReasoningDelta bool
	for !sawAssistantDelta || !sawReasoningDelta {
		message, err := transcript.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sawAssistantDelta = sawAssistantDelta || message.GetEvent().GetAssistantDelta() != nil
		sawReasoningDelta = sawReasoningDelta || message.GetEvent().GetReasoningTraceUpdate() != nil
	}
	waitPrompts(0)
	requireCatalogSessionStatus(t, app, binding.ProjectID, id.String(), projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_WORKING)
	streamCtx, cancelStream := context.WithTimeout(ctx, 150*time.Millisecond)
	if readCatalogUpdate(streamCtx, catalog, binding.ProjectID) {
		t.Error("unchanged assistant/reasoning stream invalidated Session catalog")
	}
	cancelStream()
	// The following real prompt transition must deliver an update on the
	// very same subscription, so a silent producer cannot satisfy this check.
	first := register("z-first", firstApproval)
	waitPrompts(1)
	nextCatalogUpdate()
	checkPending("z-first", firstApproval)
	drainSetupUpdates()
	second := register("a-second", secondApproval)
	waitPrompts(2)
	if sameCreationTime {
		nextCatalogUpdate()
		checkPending("a-second", secondApproval)
		drainSetupUpdates()
		before := page()
		resolve("a-second", secondApproval, second)
		waitPrompts(1)
		nextCatalogUpdate()
		checkPending("z-first", firstApproval)
		checkStatusOnlyChange(before)
		drainSetupUpdates()
		resolve("z-first", firstApproval, first)
	} else {
		checkPending("z-first", firstApproval)
		drainSetupUpdates()
		before := page()
		resolve("z-first", firstApproval, first)
		waitPrompts(1)
		if firstApproval != secondApproval {
			nextCatalogUpdate()
		}
		checkPending("a-second", secondApproval)
		checkStatusOnlyChange(before)
		drainSetupUpdates()
		resolve("a-second", secondApproval, second)
	}
	waitPrompts(0)
	nextCatalogUpdate()
	requireCatalogSessionStatus(t, app, binding.ProjectID, id.String(), projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_WORKING)
	otherCtx, cancelOther := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancelOther()
	if readCatalogUpdate(otherCtx, otherCatalog, control.ProjectID) {
		t.Error("catalog status change leaked to control Project")
	}
	release()
	if _, err := handle.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}
