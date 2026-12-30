package runtime

import (
	"context"
	"core/internal/testharness/idfixture"

	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"core/prompts"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"

	"github.com/google/uuid"
)

func TestWorkflowPostCompletionCompactionDefersGenerationContextUntilNextRequest(t *testing.T) {
	t.Parallel()
	scopeID := runtimeids.NewExecutionScopeID()
	currentNode := mustTestCurrentNodeReference(t, "task", "node", nil)
	client := &fakeCompactionClient{
		compactionResponses: []llm.CompactionResponse{
			remoteCompactionReplacement(1_000, 100, 200_000),
		},
	}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				CompletionMode: workflowruntime.CompletionModeTool,
				Instructions:   workflowruntime.TaskInstructions{CurrentNode: currentNode},
			},
			ScopeID:    scopeID,
			Controller: &externallyCompletedWorkflowController{},
		},
		Config{Decision: testCompactionDecision(), Model: "gpt-6-sol"},
	)
	workflowIdentity := workflowruntime.CurrentNodePromptIdentity(currentNode)
	if err := seedActiveMessages(t, engine, steeringMessageEventDefault, llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeWorkflowMode),
		SourcePath:  textutil.Value(workflowIdentity),
		Content:     textutil.Value("previous assignment"),
	}); err != nil {
		t.Fatalf("persist previous workflow assignment: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("workflow carryover")}); err != nil {
		t.Fatalf("persist workflow carryover prompt: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventDefault, llm.Message{
		Role:    llm.RoleAssistant,
		Phase:   textutil.Value(llm.MessagePhaseFinal),
		Content: textutil.Value("completed terminal output"),
	}); err != nil {
		t.Fatalf("persist terminal output: %v", err)
	}

	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindCompaction)
	_, receipt, err := engine.compactNow(
		context.Background(),
		stepID,
		compactionModeWorkflowPostCompletion,
		compactionInstructionsInput{},
		llm.RetryOrdinary,
	)
	restoreStep()
	if err != nil || !receipt.Committed {
		t.Fatalf("workflow post-completion compaction: receipt=%+v error=%v", receipt, err)
	}
	if len(client.compactionCalls) != 1 {
		t.Fatalf("compaction calls = %d, want one", len(client.compactionCalls))
	}
	if engine.ContextUsage().UsedTokens <= 0 {
		t.Fatal("saved workflow summary was omitted from context usage")
	}
	foundTerminalOutput := false
	for _, item := range client.compactionCalls[0].Items {
		if item.Type != llm.ResponseItemTypeMessage ||
			item.Role == nil ||
			*item.Role != llm.RoleAssistant ||
			item.Phase == nil ||
			*item.Phase != llm.MessagePhaseFinal {
			continue
		}
		foundTerminalOutput = true
	}
	if !foundTerminalOutput {
		t.Fatalf("compaction input omitted durable terminal assistant output: %+v", client.compactionCalls[0].Items)
	}

	workflowModes := 0
	compactionReminders := 0
	for _, item := range engine.transcriptRuntimeState().SnapshotItems() {
		if item.Type != llm.ResponseItemTypeMessage || item.MessageType == nil {
			continue
		}
		switch *item.MessageType {
		case llm.MessageTypeWorkflowMode:
			workflowModes++
		case llm.MessageTypeCompactionSoonReminder:
			compactionReminders++
		}
	}
	if workflowModes != 0 || compactionReminders != 0 {
		t.Fatalf("dormant replacement retained workflow assignment meta: workflow_modes=%d reminders=%d", workflowModes, compactionReminders)
	}
	if _, err := engine.buildRequest(context.Background(), nil, true); err == nil {
		t.Fatal("an unfinished workflow generation reached request assembly")
	}

	window, err := mustMaterializeTestEventLog(t, engine.store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read replacement record: %v", err)
	}
	var checkpoint *llm.ResponseItem
	foundSummary := false
	for _, record := range window.Records {
		replacement, ok := mustSessionEventPayload(record).(session.HistoryReplacementRecord)
		if !ok || replacement.CompactedOutput == nil {
			continue
		}
		summary := replacement.CompactedOutput
		foundSummary = true
		if len(summary.Summary) != 1 {
			t.Fatal("native compaction must preserve one checkpoint")
		}
		item := llmResponseItemFromSessionHistory(summary.Summary[0])
		checkpoint = &item
	}
	if !foundSummary {
		t.Fatalf("workflow post-completion summary was not persisted: %+v", window.Records)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	target := mustNewTestEngine(t, mustOpenFileTestSession(t, engine.store.Dir()), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6.1-sol", ThinkingLevel: "medium"})
	if err := target.ensureMetaContextForRequest(context.Background(), runtimeTestStepID("target")); err != nil {
		t.Fatal(err)
	}
	request := buildActiveTurnRequestForTest(t, target, nil, true)
	if request.Model != "gpt-6.1-sol" {
		t.Fatalf("target model = %q", request.Model)
	}
	assertCompactionReplacementOrder(t, compactionReplacementItems(t, target), false)
	if target.CompactionCount() != 1 || len(client.compactionCalls) != 1 {
		t.Fatal("target hydration repeated compaction")
	}
	var hydratedCheckpoint *llm.ResponseItem
	for _, item := range request.Items {
		if item.Type == llm.ResponseItemTypeCompaction {
			hydratedCheckpoint = &item
		}
	}
	if checkpoint == nil || !reflect.DeepEqual(checkpoint, hydratedCheckpoint) {
		t.Fatal("target hydration changed the provider checkpoint")
	}
	page, err := target.TranscriptNewestSegmentPage()
	if err != nil {
		t.Fatal(err)
	}
	summaries := 0
	for _, entry := range page.Snapshot.Entries {
		if entry.MessageType == llm.MessageTypeCompactionSummary {
			summaries++
		}
	}
	if summaries != 1 {
		t.Fatalf("visible summaries = %d, want one", summaries)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, target.store.Dir()), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6.1-sol", ThinkingLevel: "medium"})
	if err := reopened.ensureMetaContextForRequest(context.Background(), runtimeTestStepID("resume")); err != nil {
		t.Fatal(err)
	}
	resumedRequest := buildActiveTurnRequestForTest(t, reopened, nil, true)
	assertCompactionRequestItemsEqual(t, request.Items, resumedRequest.Items)
}

func TestWorkflowPostCompletionCompactionRestoresBoundaryAndLazyContinuationConsumesIt(t *testing.T) {
	t.Parallel()
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	fixture := newCommittedRemoteCompactionFixture(t, gate, nil)
	fixture.client.compactionResponses = []llm.CompactionResponse{
		remoteCompactionReplacement(1_000, 100, 200_000),
	}
	if err := fixture.engine.Close(); err != nil {
		t.Fatalf("close source engine before configuring Thinking history: %v", err)
	}
	update := llm.PrepareResponsesInputItems([]llm.ResponseItem{{
		Type: llm.ResponseItemTypeConfigurationUpdate, ConfigurationEffort: textutil.Value("high"),
	}})[0]
	log := mustMaterializeTestEventLog(t, fixture.store)
	if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, session.ConfigurationUpdateRecord{
		Item: sessionProviderHistoryItemFromLLM(update),
	}); err != nil {
		t.Fatalf("persist native Thinking update: %v", err)
	}
	fixture.engine = mustNewTestEngine(t, fixture.store, fixture.client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	commitNotice := func(id string) {
		receipt, err := fixture.engine.steerRuntimeWithCommitReceipt(
			steering.BackgroundNotice[*outputReducer](BackgroundShellEvent{
				Type: BackgroundShellEventCompleted, ID: id, ActivityID: uuid.New(),
			}),
		)
		if err != nil || !receipt.Committed {
			t.Fatalf("commit passive Background Notice: receipt=%+v error=%v", receipt, err)
		}
	}
	commitNotice("before")
	fixture.client.onCompact = func() { commitNotice("during") }

	var receipt session.CommitReceipt
	var stepID string
	err := withActiveTestRun(t, fixture.engine, ActiveKindCompaction, func(_ context.Context, activeStepID string) error {
		stepID = activeStepID

		var compactErr error
		_, receipt, compactErr = fixture.engine.compactNow(
			context.Background(),
			stepID,
			compactionModeWorkflowPostCompletion,
			compactionInstructionsInput{},
			llm.RetryOrdinary,
		)
		return compactErr
	})
	if err != nil || !receipt.Committed {
		t.Fatalf("workflow post-completion compaction: receipt=%+v error=%v", receipt, err)
	}
	if !fixture.engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("committed post-completion replacement did not expose a boundary")
	}
	commitNotice("after")
	if !fixture.engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("passive Background Notice consumed the live post-completion boundary")
	}
	if err := steerInActiveTestRun(t, fixture.engine, steering.CacheRequest[*outputReducer](session.CacheRequestObservationRecord{
		DigestVersion: session.CacheDigestV1,
		CacheKey:      textutil.Value(fixture.engine.SessionID()), Scope: textutil.Value(session.CacheScopeConversation),
		ChunkCount: 1, TerminalHash: strings.Repeat("a", 64),
	})); err != nil {
		t.Fatal(err)
	}

	if err := fixture.engine.Close(); err != nil {
		t.Fatalf("close source engine: %v", err)
	}
	reopenedStore := mustOpenFileTestSession(t, fixture.store.Dir())
	clone, err := session.CloneSession(mustMaterializeTestEventLog(t, reopenedStore), new("workflow clone"),
		sessioncontract.SessionCategoryMain, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: false})
	if err != nil {
		t.Fatalf("clone pending workflow handoff: %v", err)
	}
	var clonedThinkingUpdates int
	if err := mustMaterializeTestEventLog(t, clone).WalkRecords(func(record session.EventRecord) error {
		payload, err := record.Payload()
		if err != nil {
			return err
		}
		if _, ok := payload.(session.ConfigurationUpdateRecord); ok {
			clonedThinkingUpdates++
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect cloned Thinking history: %v", err)
	}
	if clonedThinkingUpdates != 0 {
		t.Fatalf("cloned native Thinking updates = %d, want none", clonedThinkingUpdates)
	}
	reopened := mustNewTestEngine(t, reopenedStore, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if !reopened.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("passive Background Notice consumed the restored post-completion boundary")
	}
	if !reopened.compaction.ApplyWorkflowPostCompletionActivity(workflowPostCompletionDurableActivity) ||
		reopened.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("restored boundary did not have one successful consumption")
	}
	checkNotices := func(t *testing.T, engine *Engine) {
		t.Helper()
		resumedRequest := buildActiveTurnRequestForTest(t, engine, nil, true)
		var backgroundNotices []string
		preparedSummaries := 0
		for _, item := range resumedRequest.Items {
			if item.Type == llm.ResponseItemTypeMessage && item.MessageType != nil &&
				*item.MessageType == llm.MessageTypeBackgroundNotice {
				backgroundNotices = append(backgroundNotices, *item.Name)
			}
			if item.Type == llm.ResponseItemTypeCompaction ||
				item.Type == llm.ResponseItemTypeMessage && item.MessageType != nil &&
					*item.MessageType == llm.MessageTypeCompactionSummary {
				preparedSummaries++
			}
		}
		if !reflect.DeepEqual(backgroundNotices, []string{"during", "after"}) || preparedSummaries != 1 {
			t.Fatalf(
				"request has background notices=%v and prepared summaries=%d, want both in order and one summary",
				backgroundNotices,
				preparedSummaries,
			)
		}
	}
	checkNotices(t, reopened)
	t.Run("cloned generation", func(t *testing.T) {
		checkNotices(t, mustNewTestEngine(t, clone, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"}))
	})

	stepID = runtimeTestStepID("ordinary-replacement")
	stepID, restoreStep := holdActiveTestRun(t, reopened, ActiveKindUserTurn)
	receipt, err = replaceTestPreparedHistory(reopened, stepID, "local", compactionModeManual, preparedCompactionHistory{items: llm.ItemsFromMessages([]llm.Message{{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeCompactionSummary),
		Content:     textutil.Value("ordinary replacement"),
	}})})
	restoreStep()
	if err != nil || !receipt.Committed {
		t.Fatalf("ordinary replacement after restored boundary: receipt=%+v error=%v", receipt, err)
	}
	if reopened.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("ordinary replacement restored a stale post-completion boundary")
	}

}

func TestWorkflowPostCompletionCompactionKeepsCommittedReceiptAfterFinalizationDiagnostic(t *testing.T) {
	t.Parallel()
	diagnostic := errors.New("workflow post-completion finalization diagnostic")
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	fixture := newCommittedRemoteCompactionFixture(t, gate, nil)
	if err := fixture.store.AdoptOriginalThinkingEffort("medium"); err != nil {
		t.Fatal(err)
	}
	gate.FailAfterCommitWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		return snapshot.Meta.LastSequence >= 2 && snapshot.Meta.UsageState == nil
	}, diagnostic)

	receipt, compactErr := fixture.engine.CompactContextForWorkflowPostCompletion(context.Background())
	if !receipt.Committed || !errors.Is(compactErr, diagnostic) {
		t.Fatalf(
			"workflow post-completion result = receipt:%+v diagnostic:%v",
			receipt,
			compactErr,
		)
	}
	if !fixture.engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("committed replacement lost its post-completion boundary after diagnostic")
	}
	if fixture.store.Meta().OriginalThinkingEffort != nil {
		t.Fatal("committed replacement retained the baseline after a finalization diagnostic")
	}
	if fixture.store.Meta().Locked != nil {
		t.Fatal("committed replacement retained the contract after a finalization diagnostic")
	}
	if reopened := mustOpenFileTestSession(t, fixture.store.Dir()); reopened.Meta().OriginalThinkingEffort != nil {
		t.Fatal("reopen restored the old baseline after a committed replacement")
	}
	if len(fixture.client.compactionCalls) != 1 {
		t.Fatalf("compaction calls = %d, want one", len(fixture.client.compactionCalls))
	}
}

func TestWorkflowPostCompletionCompactionPreCommitFailureDoesNotCreateBoundary(t *testing.T) {
	t.Parallel()
	fixture := newCommittedRemoteCompactionFixture(t, runtimeTestSessionPersistence, &session.LockedContract{Model: "gpt-6-sol"})
	if err := fixture.store.AdoptOriginalThinkingEffort("medium"); err != nil {
		t.Fatal(err)
	}
	blocker := mustBlockTestEventLogAppends(t, fixture.store)
	t.Cleanup(func() {
		if err := blocker.Restore(); err != nil {
			t.Errorf("restore event-log appends: %v", err)
		}
	})

	receipt, compactErr := fixture.engine.CompactContextForWorkflowPostCompletion(context.Background())
	if receipt.Committed || compactErr == nil {
		t.Fatalf("pre-commit workflow post-completion result = receipt:%+v diagnostic:%v", receipt, compactErr)
	}
	if fixture.engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("failed workflow replacement created a post-completion boundary")
	}
	if effort := fixture.store.Meta().OriginalThinkingEffort; effort == nil || *effort != "medium" {
		t.Fatal("uncommitted replacement changed the original Thinking baseline")
	}
	if fixture.store.Meta().Locked == nil {
		t.Fatal("uncommitted replacement cleared the contract")
	}
}

func TestWorkflowAssignmentApplicationPreservesPostCompletionBoundary(t *testing.T) {
	t.Parallel()
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	mode := session.CompactionModeWorkflowPostCompletion
	if err := engine.compaction.SetHistoryReplacementMode(mode); err != nil {
		t.Fatalf("set post-completion replacement mode: %v", err)
	}
	message, err := buildWorkflowAssignmentMessage(workflowAssignmentForCompactionTest())
	if err != nil {
		t.Fatalf("build workflow assignment: %v", err)
	}
	receipt, err := engine.steerRuntimeWithCommitReceipt(steering.MetaContext[*outputReducer](contextPayload(message)))
	if err != nil || !receipt.Committed {
		t.Fatalf("workflow assignment application: %+v error=%v", receipt, err)
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("workflow assignment steering consumed the post-completion boundary")
	}
}

func TestWorkflowResumeRestoresAssignmentAfterActualWorkflowCompaction(t *testing.T) {
	t.Parallel()
	currentNode := mustTestCurrentNodeReference(t, "task", "node", nil)
	workflowIdentity := workflowruntime.CurrentNodePromptIdentity(currentNode)
	client := &fakeCompactionClient{
		compactionResponses: []llm.CompactionResponse{
			remoteCompactionReplacement(1_000, 100, 200_000),
		},
		responses: []llm.Response{commentaryResponse(
			"",
			llm.ToolCall{
				ID:    "complete",
				Name:  string(toolspec.ToolCompleteNode),
				Input: mustJSON(map[string]any{"transition": "done", "summary": "done"}),
			},
		)},
	}
	config := testWorkflowConfig(&externallyCompletedWorkflowController{}, "tool")
	config.TaskPromptDelivery = workflowruntime.TaskPromptDeliveryResume
	config.Instructions.CurrentNode = currentNode
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		config,
		Config{Model: "gpt-6-sol"},
	)
	if err := seedActiveMessages(t, engine, steeringMessageEventDefault, llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeWorkflowMode),
		SourcePath:  textutil.Value(workflowIdentity),
		Content:     textutil.Value("assignment"),
	}); err != nil {
		t.Fatalf("persist assignment: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("carryover")}); err != nil {
		t.Fatalf("persist carryover: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventDefault, llm.Message{
		Role:    llm.RoleAssistant,
		Phase:   textutil.Value(llm.MessagePhaseFinal),
		Content: textutil.Value("interrupted"),
	}); err != nil {
		t.Fatalf("persist terminal output: %v", err)
	}

	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindCompaction)
	_, receipt, err := engine.compactNow(
		context.Background(),
		stepID,
		compactionModeWorkflowPostCompletion,
		compactionInstructionsInput{},
		llm.RetryOrdinary,
	)
	restoreStep()
	if err != nil || !receipt.Committed {
		t.Fatalf("actual workflow compaction: receipt=%+v error=%v", receipt, err)
	}
	if assignment, err := engine.store.ActiveWorkflowAssignmentProjection(); err != nil {
		t.Fatalf("load assignment after compaction: %v", err)
	} else if assignment != nil {
		t.Fatalf("assignment after post-completion compaction = %+v, want absent", assignment)
	}

	if _, err := engine.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("Resume after actual compaction: %v", err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("model calls after actual compaction = %d, want one", len(client.calls))
	}
	assignments := workflowPromptMessages(requestMessages(client.calls[0]))
	if len(assignments) != 1 || assignments[0].SourcePath == nil ||
		*assignments[0].SourcePath != workflowIdentity {
		t.Fatalf("restored assignments after actual compaction = %+v, want one exact assignment", assignments)
	}
}

func workflowAssignmentForCompactionTest() workflowruntime.PromptContract {
	reference := workflow.CurrentNodeReference{
		TaskID: idfixture.TaskID("task-assignment-receipt"),
		NodeID: "node-assignment-receipt",
	}
	return workflowruntime.PromptContract{
		CompletionMode: workflowruntime.CompletionModeTool,
		Instructions: workflowruntime.TaskInstructions{
			ContextMode:      string(workflow.ContextModeNewSession),
			CurrentNode:      reference,
			WorkflowID:       runtimeids.NewWorkflowID(),
			TransitionPrompt: "Perform the assigned workflow step.",
		},
	}
}

func TestWorkflowPostCompletionBoundarySurvivesFailedWorkflowRequest(t *testing.T) {
	t.Parallel()
	requestErr := &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderContract}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{errors: []error{requestErr}},
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				CompletionMode: workflowruntime.CompletionModeTool,
				Instructions: workflowruntime.TaskInstructions{
					CurrentNode: mustTestCurrentNodeReference(t, "task", "node", nil),
				},
			},
			ScopeID:    runtimeids.NewExecutionScopeID(),
			Controller: &externallyCompletedWorkflowController{},
		},
		Config{Model: "gpt-6-sol"},
	)
	commitWorkflowPostCompletionTestSummary(t, engine)

	if _, err := engine.SubmitWorkflowTurn(context.Background()); !errors.Is(err, requestErr) {
		t.Fatalf("failed workflow request error = %v, want %v", err, requestErr)
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("failed workflow request consumed the post-completion boundary")
	}
}

func TestPendingCompactionRetainsDormantGoalNoticeAcrossPreparation(t *testing.T) {
	t.Parallel()
	goalNotices := func(engine *Engine) []TranscriptCommittedRowFact {
		var notices []TranscriptCommittedRowFact
		page := mustEngineNewestSegmentPage(t, engine)
		for {
			for _, fact := range TranscriptCommittedRowFactsFromSnapshot(page.Snapshot) {
				if fact.Notice != nil && fact.Notice.MessageType == llm.MessageTypeGoal {
					notices = append(notices, fact)
				}
			}
			if !page.HasMoreAbove {
				return notices
			}
			page = mustEngineSegmentPage(t, engine, page.OlderCursor)
		}
	}
	store := mustCreateFileTestSession(t)
	client := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{
		remoteCompactionReplacement(1_000, 100, 200_000),
	}}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if receipt, err := engine.CompactContextForWorkflowPostCompletion(t.Context()); err != nil || !receipt.Committed {
		t.Fatalf("save completed compaction: %+v, %v", receipt, err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	dormant := mustOpenFileTestSession(t, store.Dir())
	if receipt, err := SteerPersistedGoalNotice(dormant, GoalNoticeClear, nil); err != nil || !receipt.Committed {
		t.Fatalf("clear dormant Goal: %+v, %v", receipt, err)
	}
	var deliveredGoalNotices int
	target := mustNewTestEngine(t, dormant, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", OnEvent: func(event Event) {
			for _, fact := range TranscriptCommittedRowFactsFromEvent(event) {
				if fact.Notice != nil && fact.Notice.MessageType == llm.MessageTypeGoal {
					deliveredGoalNotices++
				}
			}
		},
	})
	before := goalNotices(target)
	if len(before) != 1 {
		t.Fatalf("dormant Goal notices = %d, want one", len(before))
	}
	if !target.WorkflowContinuationCompactionRequired() {
		t.Fatal("dormant Goal mutation did not consume the prior CAC boundary")
	}
	if _, err := PrepareInspectionRequest(t.Context(), target, false); err == nil {
		t.Fatal("inspection prepared dormant compacted output")
	}
	request := buildActiveTurnRequestForTest(t, target, nil, false)
	if deliveredGoalNotices != 0 {
		t.Error("generation preparation redelivered an already-visible Goal notice")
	}
	if got := goalNotices(target); !reflect.DeepEqual(got, before) {
		t.Errorf("generation preparation changed the original Goal transcript row: got=%+v want=%+v", got, before)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if !reopened.WorkflowContinuationCompactionRequired() {
		t.Error("reopening prepared generation resurrected a consumed CAC boundary")
	}
	if got := goalNotices(reopened); !reflect.DeepEqual(got, before) {
		t.Errorf("reopening changed the original Goal transcript row: got=%+v want=%+v", got, before)
	}
	resumedRequest, err := PrepareInspectionRequest(t.Context(), reopened, false)
	if err != nil {
		t.Fatal(err)
	}
	assertCompactionRequestItemsEqual(t, request.Items, resumedRequest.Items)
}

func assertCompactionRequestItemsEqual(t *testing.T, original, resumed []llm.ResponseItem) {
	t.Helper()
	if len(original) != len(resumed) {
		t.Fatalf("request item counts changed across reopen: %d/%d", len(original), len(resumed))
	}
	for index, item := range original {
		restored := resumed[index]
		var originalRaw, restoredRaw any
		for _, raw := range []struct {
			data   json.RawMessage
			target *any
		}{{item.Raw, &originalRaw}, {restored.Raw, &restoredRaw}} {
			if len(raw.data) > 0 {
				if err := json.Unmarshal(raw.data, raw.target); err != nil {
					t.Fatalf("decode request item %d: %v", index, err)
				}
			}
		}
		if !reflect.DeepEqual(originalRaw, restoredRaw) {
			t.Fatalf("reopen changed provider payload for item %d (%s)", index, item.Type)
		}
		item.Raw, restored.Raw = nil, nil
		if !reflect.DeepEqual(item, restored) {
			t.Fatalf("reopen changed typed request item %d (%s)", index, item.Type)
		}
	}
}

func TestWorkflowContinuationPreservesBoundaryAcrossFailedCACAttempt(t *testing.T) {
	t.Parallel()
	requestErr := &llm.ProviderAPIError{
		Code: llm.UnifiedErrorCodeProviderContract,
	}
	client := &fakeClient{
		errors: []error{requestErr},
		responses: []llm.Response{
			finalTextResponse(`{"commentary":"retry succeeded"}`),
		},
	}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				Contract: workflowruntime.CompletionContract{
					Transitions: []workflow.CompletionTransition{{ID: "done"}},
				},
				CompletionMode: workflowruntime.CompletionModeUnstructuredOutput,
				Instructions: workflowruntime.TaskInstructions{
					CurrentNode: mustTestCurrentNodeReference(t, "task", "node", nil),
				},
			},
			ScopeID:    runtimeids.NewExecutionScopeID(),
			Controller: &externallyCompletedWorkflowController{},
		},
		Config{Model: "gpt-6-sol"},
	)
	commitWorkflowPostCompletionTestSummary(t, engine)
	headlessType := llm.MessageTypeHeadlessMode
	if err := seedActiveMessages(t, engine, steeringMessageEventDefault, llm.Message{Role: llm.RoleDeveloper, MessageType: &headlessType}); err != nil {
		t.Fatalf("steer canonical meta context: %v", err)
	}

	if _, err := engine.SubmitWorkflowContinuationTurn(context.Background()); !errors.Is(err, requestErr) {
		t.Fatalf("first CAC attempt error = %v, want %v", err, requestErr)
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("failed CAC attempt consumed the committed boundary")
	}
	if _, err := engine.SubmitWorkflowContinuationTurn(context.Background()); err != nil {
		t.Fatalf("retry CAC attempt: %v", err)
	}
	if engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("successful CAC retry did not consume the committed boundary")
	}
	if len(client.calls) != 2 {
		t.Fatalf("CAC model calls = %d, want failed attempt plus retry", len(client.calls))
	}
}

func TestWorkflowPostCompletionBoundarySurvivesLocalDiagnosticUntilGoalNotice(t *testing.T) {
	t.Parallel()
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	mode := session.CompactionModeWorkflowPostCompletion
	if err := engine.compaction.SetHistoryReplacementMode(mode); err != nil {
		t.Fatalf("set post-completion replacement mode: %v", err)
	}

	if err := steerInActiveTestRun(t, engine, steering.OperatorFeedback[*outputReducer]("internal compaction repair", nil)); err != nil {
		t.Fatalf("persist local diagnostic: %v", err)
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("local diagnostic steering consumed the post-completion boundary")
	}
	receipt, err := engine.steerRuntimeWithCommitReceipt(steering.GoalNoticeAndStatus[*outputReducer](GoalNoticeClear, GoalStatusUpdate{Cleared: true}))
	if err != nil || !receipt.Committed || engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatalf("goal notice should consume the boundary: receipt=%+v err=%v", receipt, err)
	}
}

func TestHistoryReplacementModeRejectsEmptyPresentValue(t *testing.T) {
	t.Parallel()
	state := &compactionRuntimeState{}
	empty := session.CompactionMode("")
	if err := state.SetHistoryReplacementMode(empty); err == nil {
		t.Fatal("empty present history replacement mode was accepted")
	}

}

func TestWorkflowPostCompletionActivityPolicyPreservesMetaAndConsumesActivity(t *testing.T) {
	t.Parallel()
	preservedMessageTypes := []llm.MessageType{
		llm.MessageTypeAgentsMD,
		llm.MessageTypeSkills,
		llm.MessageTypeSubagents,
		llm.MessageTypeWorkspaces,
		llm.MessageTypeEnvironment,
		llm.MessageTypeHeadlessMode,
		llm.MessageTypeHeadlessModeExit,
		llm.MessageTypeActiveGoalContinuation,
		llm.MessageTypeBackgroundNotice,
		llm.MessageTypeWorkflowMode,
		llm.MessageTypeWorktreeMode,
		llm.MessageTypeWorktreeModeExit,
		llm.MessageTypeCompactionSoonReminder,
	}
	for _, messageType := range preservedMessageTypes {
		t.Run(string(messageType), func(t *testing.T) {
			state := &compactionRuntimeState{}
			mode := session.CompactionModeWorkflowPostCompletion
			if err := state.SetHistoryReplacementMode(mode); err != nil {
				t.Fatalf("set replacement mode: %v", err)
			}
			message := llm.Message{
				Role:        llm.RoleDeveloper,
				MessageType: &messageType,
				SourcePath:  textutil.Value("workflow-test"),
			}
			if activity := workflowPostCompletionMessageActivity(message); activity != workflowPostCompletionNoActivity {
				t.Fatalf("meta message activity = %d, want no activity", activity)
			}
			state.ApplyWorkflowPostCompletionActivity(workflowPostCompletionNoActivity)
			if !state.WorkflowPostCompletionBoundary() {
				t.Fatal("meta message consumed the boundary")
			}
		})
	}

	state := &compactionRuntimeState{}
	mode := session.CompactionModeWorkflowPostCompletion
	if err := state.SetHistoryReplacementMode(mode); err != nil {
		t.Fatalf("set replacement mode: %v", err)
	}
	if activity := workflowPostCompletionMessageActivity(llm.Message{Role: llm.RoleUser}); activity != workflowPostCompletionDurableActivity {
		t.Fatalf("ordinary message activity = %d, want durable activity", activity)
	}
	if !state.ApplyWorkflowPostCompletionActivity(workflowPostCompletionDurableActivity) ||
		state.WorkflowPostCompletionBoundary() {
		t.Fatal("ordinary activity did not consume the boundary exactly once")
	}
}

func TestWorkflowPostCompletionCompactionUsesLocalGenerateClient(t *testing.T) {
	t.Parallel()
	client := &fakeClient{
		caps: llm.ProviderCapabilities{
			ProviderID:               "local",
			SupportsResponsesAPI:     true,
			SupportsResponsesCompact: false,
		},
		responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("local workflow summary"),
			},
		}},
	}
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		tools.NewRegistry(),
		Config{Decision: testCompactionDecision(), Model: "gpt-6-sol", CompactionMode: "local"},
	)
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("local workflow carryover")}); err != nil {
		t.Fatalf("persist local workflow carryover prompt: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventDefault, llm.Message{
		Role:    llm.RoleAssistant,
		Phase:   textutil.Value(llm.MessagePhaseFinal),
		Content: textutil.Value("completed terminal output"),
	}); err != nil {
		t.Fatalf("persist terminal output: %v", err)
	}

	receipt, compactErr := engine.CompactContextForWorkflowPostCompletion(context.Background())
	if !receipt.Committed || compactErr != nil {
		t.Fatalf("local workflow post-completion result = receipt:%+v diagnostic:%v", receipt, compactErr)
	}
	if len(client.calls) != 1 {
		t.Fatalf("local Generate calls = %d, want one", len(client.calls))
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("local workflow compaction did not commit its post-completion boundary")
	}
	if err := engine.ensureMetaContextForRequest(context.Background(), runtimeTestStepID("target")); err != nil {
		t.Fatal(err)
	}
	buildActiveTurnRequestForTest(t, engine, nil, true)
	assertCompactionReplacementOrder(t, compactionReplacementItems(t, engine), false)
}

func commitWorkflowPostCompletionTestSummary(t *testing.T, engine *Engine) {
	t.Helper()
	err := withActiveTestRun(t, engine, ActiveKindCompaction, func(_ context.Context, stepID string) error {
		output := compactionOutput{
			summary: llm.ItemsFromMessages([]llm.Message{{
				Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary),
				Content: textutil.Value("completed assignment"),
			}}),
		}
		_, err := engine.replaceCompactedHistory(stepID, string(session.CompactionEngineLocal), compactionModeWorkflowPostCompletion, output)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowCompactionContextRetryPreservesSummaryAndTargetContext(t *testing.T) {
	t.Parallel()
	observerErr := errors.New("target context persistence failed")
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6.1-sol", ThinkingLevel: "medium"})
	commitWorkflowPostCompletionTestSummary(t, engine)
	gate.FailNext(observerErr)
	err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(ctx context.Context, stepID string) error {
		_, err := engine.buildActiveTurnDispatchRequest(ctx, stepID, nil, true)
		return err
	})
	if !errors.Is(err, observerErr) {
		t.Fatalf("context preparation error = %v, want %v", err, observerErr)
	}
	request := buildActiveTurnRequestForTest(t, engine, nil, true)
	environments, summaries := 0, 0
	for _, item := range request.Items {
		if item.MessageType == nil {
			continue
		}
		switch *item.MessageType {
		case llm.MessageTypeEnvironment:
			environments++
		case llm.MessageTypeCompactionSummary:
			summaries++
		}
	}
	if environments != 1 || summaries != 1 || engine.CompactionCount() != 1 {
		t.Fatalf("retry duplicated context: environments=%d summaries=%d compactions=%d", environments, summaries, engine.CompactionCount())
	}
}

func TestRemoteCompactionRefreshesWorkflowTaskAwareness(t *testing.T) {
	t.Parallel()
	scopeID := runtimeids.NewExecutionScopeID()
	branchKey := workflow.TransitionBranchKey("implementation")
	source := &workflowTaskAwarenessProbe{awareness: workflowruntime.TaskAwareness{
		CommentCount:               3,
		UnsatisfiedDependencyCount: 2,
	}}
	client := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{
		remoteCompactionReplacement(1_000, 100, 200_000),
	}}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				CompletionMode: workflowruntime.CompletionModeTool,
				Instructions:   workflowruntime.TaskInstructions{CurrentNode: mustTestCurrentNodeReference(t, "task", "node", &branchKey)},
			},
			ScopeID:             scopeID,
			Controller:          &externallyCompletedWorkflowController{},
			TaskAwarenessSource: source,
		},
		Config{Model: "gpt-6-sol"},
	)
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeWorkflowMode),
		SourcePath:  textutil.Value("stale-workflow"),
		Content:     textutil.Value("stale"),
	}); err != nil {
		t.Fatalf("persist stale workflow context: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}

	compactionStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	if _, _, err := engine.compactNow(context.Background(), compactionStepID, compactionModeManual, compactionInstructionsInput{}, llm.RetryOrdinary); err != nil {
		t.Fatalf("compact workflow context: %v", err)
	}
	restoreStep()
	buildActiveTurnRequestForTest(t, engine, nil, true)
	expectedIdentity := workflowruntime.CurrentNodePromptIdentity(
		mustTestCurrentNodeReference(t, "task", "node", &branchKey),
	)
	workflowModes := 0
	for _, item := range engine.transcriptRuntimeState().SnapshotItems() {
		if item.Type == llm.ResponseItemTypeMessage &&
			item.MessageType != nil &&
			*item.MessageType == llm.MessageTypeWorkflowMode {
			if item.SourcePath == nil || *item.SourcePath != expectedIdentity {
				t.Fatalf("workflow replacement source identity = %+v, want Current Node identity %q", item, expectedIdentity)
			}
			workflowModes++
		}
	}
	if source.calls.Load() != 1 || workflowModes != 1 || len(client.compactionCalls) != 1 {
		t.Fatalf(
			"workflow replacement counter-calls/mode-items/remote-calls = %d/%d/%d, want one/one/one",
			source.calls.Load(),
			workflowModes,
			len(client.compactionCalls),
		)
	}
}

func TestWorkflowRequestAfterCompactionUsesOneCurrentAssignmentPrompt(t *testing.T) {
	initial, reassignment, continuing := prompts.WorkflowTaskInstructionsPrompt,
		prompts.WorkflowTaskReassignmentPrompt, prompts.WorkflowTaskCompactionReminderPrompt
	prompts.WorkflowTaskInstructionsPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskReassignmentPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskCompactionReminderPrompt = "{{.TransitionPrompt}}"
	t.Cleanup(func() {
		prompts.WorkflowTaskInstructionsPrompt, prompts.WorkflowTaskReassignmentPrompt,
			prompts.WorkflowTaskCompactionReminderPrompt = initial, reassignment, continuing
	})
	tests := []struct {
		name                string
		existingCurrentNode bool
		existingBranchKey   *workflow.TransitionBranchKey
		compact             func(context.Context, *Engine) error
	}{
		{
			name:                "same assignment reminder",
			existingCurrentNode: true,
			compact: func(ctx context.Context, engine *Engine) error {
				return requestManualCompaction(engine, ctx, "")
			},
		},
		{
			name: "compact and continue reassignment",
			compact: func(ctx context.Context, engine *Engine) error {
				return engine.CompactContextForWorkflowContinuation(ctx)
			},
		},
		{
			name: "parallel same-node branch reassignment after compaction",
			existingBranchKey: func() *workflow.TransitionBranchKey {
				key := workflow.TransitionBranchKey("implementation")
				return &key
			}(),
			compact: func(ctx context.Context, engine *Engine) error {
				return engine.CompactContextForWorkflowContinuation(ctx)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scopeID := runtimeids.NewExecutionScopeID()
			currentBranchKey := workflow.TransitionBranchKey("review")
			controller := &fakeWorkflowController{}
			var completedCompactions, summaries int
			client := &fakeCompactionClient{
				compactionResponses: []llm.CompactionResponse{
					remoteCompactionReplacement(1_000, 100, 200_000),
				},
				responses: []llm.Response{
					commentaryResponse("", llm.ToolCall{
						ID:   "complete",
						Name: string(toolspec.ToolCompleteNode),
						Input: mustJSON(map[string]any{
							"transition": "done",
							"summary":    "done",
						}),
					}),
				},
			}
			engine := mustNewWorkflowTestEngine(
				t,
				mustCreateFileTestSession(t),
				client,
				&workflowruntime.CurrentNodeExecutionConfig{
					PromptContract: workflowruntime.PromptContract{
						Contract: workflowruntime.CompletionContract{
							Transitions: []workflow.CompletionTransition{{
								ID:         "done",
								Parameters: []workflow.Parameter{{Key: "summary"}},
							}},
						},
						CompletionMode: workflowruntime.CompletionModeTool,
						Instructions: workflowruntime.TaskInstructions{
							CurrentNode: mustTestCurrentNodeReference(t, "task", "node", &currentBranchKey),
							TaskShortID: "KENT-42", TransitionPrompt: "Continue the current assignment.",
						},
					},
					ScopeID:    scopeID,
					Controller: controller,
				},
				Config{Model: "gpt-6-sol", OnEvent: func(event Event) {
					if event.Kind == EventCompactionCompleted {
						completedCompactions++
					}
					for _, fact := range TranscriptCommittedRowFactsFromEvent(event) {
						if fact.Notice != nil && fact.Notice.MessageType == llm.MessageTypeCompactionSummary {
							summaries++
						}
					}
				}},
			)
			currentNodeIdentity := workflowruntime.CurrentNodePromptIdentity(
				mustTestCurrentNodeReference(t, "task", "node", &currentBranchKey),
			)
			existingIdentity := "previous-task/previous-node"
			if test.existingCurrentNode {
				existingIdentity = currentNodeIdentity
			}
			if test.existingBranchKey != nil {
				existingIdentity = workflowruntime.CurrentNodePromptIdentity(
					mustTestCurrentNodeReference(t, "task", "node", test.existingBranchKey),
				)
			}
			if err := seedActiveMessages(t, engine, steeringMessageEventNone, []llm.Message{
				{
					Role:        llm.RoleDeveloper,
					MessageType: textutil.Value(llm.MessageTypeWorkflowMode),
					SourcePath:  textutil.Value(existingIdentity),
					Content:     textutil.Value("existing workflow instructions"),
				},
				{Role: llm.RoleUser, Content: textutil.Value("input")},
			}...); err != nil {
				t.Fatalf("persist compaction input: %v", err)
			}

			if test.existingCurrentNode {
				if err := engine.steerWorkflowModeIfNeeded(t.Context(), "assignment"); err != nil {
					t.Fatal(err)
				}
			}
			completeManualEligibilityAgentStep(t, engine)
			if err := test.compact(context.Background(), engine); err != nil {
				t.Fatalf("compact workflow context: %v", err)
			}
			waitEngineLifecycleTasks(t, engine)
			if summaries != 1 {
				t.Fatalf("completed compaction displayed %d summaries, want one before the next request", summaries)
			}
			// A completed compaction must not repeat its lifecycle effects when
			// the next assignment prepares its request.
			controller.protocolBudgetResetErr = errors.New("compaction finalization is unavailable")
			if _, err := engine.SubmitWorkflowTurn(context.Background()); err != nil {
				t.Fatalf("submit workflow turn: %v", err)
			}
			if len(client.calls) != 1 {
				t.Fatalf("post-compaction model calls = %d, want one", len(client.calls))
			}
			if completedCompactions != 1 || engine.CompactionCount() != 1 ||
				len(client.compactionCalls) != 1 || summaries != 1 {
				t.Fatalf("generation preparation repeated or omitted compaction: completions=%d count=%d requests=%d summaries=%d",
					completedCompactions, engine.CompactionCount(), len(client.compactionCalls), summaries)
			}

			workflowModes := 0
			for _, item := range client.calls[0].Items {
				if item.Type != llm.ResponseItemTypeMessage ||
					item.MessageType == nil ||
					*item.MessageType != llm.MessageTypeWorkflowMode {
					continue
				}
				if item.SourcePath == nil || *item.SourcePath != currentNodeIdentity {
					t.Fatalf("workflow request mode item = %+v, want source identity %q", item, currentNodeIdentity)
				}
				workflowModes++
				want := "KENT-42"
				if test.existingCurrentNode {
					want = "Continue the current assignment."
				}
				if item.Content == nil || *item.Content != want {
					t.Fatalf("compacted assignment content = %v, want domain value %q", item.Content, want)
				}
			}
			if workflowModes != 1 {
				t.Fatalf("post-compaction workflow-mode-items = %d, want one", workflowModes)
			}
		})
	}
}

func TestWorkflowResumeDoesNotTreatDormantManualSummaryAsInProgressAssignment(t *testing.T) {
	initial, reassignment, continuing := prompts.WorkflowTaskInstructionsPrompt,
		prompts.WorkflowTaskReassignmentPrompt, prompts.WorkflowTaskCompactionReminderPrompt
	prompts.WorkflowTaskInstructionsPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskReassignmentPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskCompactionReminderPrompt = "{{.TransitionPrompt}}"
	t.Cleanup(func() {
		prompts.WorkflowTaskInstructionsPrompt, prompts.WorkflowTaskReassignmentPrompt,
			prompts.WorkflowTaskCompactionReminderPrompt = initial, reassignment, continuing
	})
	store := mustCreateFileTestSession(t)
	source := mustNewTestEngine(t, store, &fakeCompactionClient{
		compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(1_000, 100, 200_000)},
	}, tools.NewRegistry(), Config{Model: "gpt-6-sol", CompactionMode: "native"})
	if err := seedActiveMessages(t, source, steeringMessageEventDefault, []llm.Message{
		{Role: llm.RoleDeveloper, MessageType: new(llm.MessageTypeWorkflowMode),
			SourcePath: new("completed-source-assignment"), Content: new("completed source")},
		{Role: llm.RoleUser, Content: new("source input")},
		{Role: llm.RoleAssistant, Phase: new(llm.MessagePhaseFinal), Content: new("source completed")},
	}...); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, source)
	if err := requestManualCompaction(source, t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	waitEngineLifecycleTasks(t, source)
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	reference := mustTestCurrentNodeReference(t, "task", "target", nil)
	instructions := workflowruntime.TaskInstructions{
		CurrentNode: reference, TaskShortID: "KENT-42", TransitionPrompt: "Perform the target task.",
	}
	client := &fakeClient{responses: []llm.Response{commentaryResponse("", llm.ToolCall{
		ID: "complete", Name: string(toolspec.ToolCompleteNode),
		Input: mustJSON(map[string]any{"transition": "done"}),
	})}}
	target := mustNewWorkflowTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				Instructions:   instructions,
				CompletionMode: workflowruntime.CompletionModeTool,
				Contract:       workflowruntime.CompletionContract{Transitions: []workflow.CompletionTransition{{ID: "done"}}},
			},
			ScopeID: runtimeids.NewExecutionScopeID(), TaskPromptDelivery: workflowruntime.TaskPromptDeliveryResume,
			Controller: &fakeWorkflowController{}}, Config{Model: "gpt-6-sol", CompactionMode: "native"})
	if _, err := target.SubmitWorkflowContinuationTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	assignments := workflowPromptMessages(requestMessages(client.calls[0]))
	if len(assignments) != 1 || assignments[0].SourcePath == nil ||
		*assignments[0].SourcePath != workflowruntime.CurrentNodePromptIdentity(reference) {
		t.Fatalf("target assignments = %+v, want one exact target", assignments)
	}
	if assignments[0].Content == nil || *assignments[0].Content != instructions.TaskShortID {
		content, _ := textutil.OptionalValue(assignments[0].Content)
		t.Fatalf("target received continuing-template value %q, want fresh-assignment task identity %q",
			content, instructions.TaskShortID)
	}
}

func TestWorkflowHandoffRequestDeliversOneAssignmentAndWorktreeContext(t *testing.T) {
	initial, reassignment, continuing := prompts.WorkflowTaskInstructionsPrompt,
		prompts.WorkflowTaskReassignmentPrompt, prompts.WorkflowTaskCompactionReminderPrompt
	prompts.WorkflowTaskInstructionsPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskReassignmentPrompt = "{{.TaskShortId}}"
	prompts.WorkflowTaskCompactionReminderPrompt = "{{.TransitionPrompt}}"
	t.Cleanup(func() {
		prompts.WorkflowTaskInstructionsPrompt, prompts.WorkflowTaskReassignmentPrompt,
			prompts.WorkflowTaskCompactionReminderPrompt = initial, reassignment, continuing
	})
	store := mustCreateFileTestSession(t)
	target := mustSetWorktreeReminderState(t, store, testWorktreeReminderState(
		session.WorktreeReminderModeEnter, "feature/workflow-handoff",
		"/tmp/workflow-handoff", "/tmp/workspace", "/tmp/workflow-handoff",
	))
	reference := mustTestCurrentNodeReference(t, "task", "node", nil)
	client := &fakeCompactionClient{responses: []llm.Response{
		finalOutputItemResponse("handoff summary"),
		commentaryResponse("", llm.ToolCall{
			ID: "complete", Name: string(toolspec.ToolCompleteNode),
			Input: mustJSON(map[string]any{"transition": "done"}),
		}),
	}}
	engine := mustNewWorkflowTestEngine(t, store, client, &workflowruntime.CurrentNodeExecutionConfig{
		PromptContract: workflowruntime.PromptContract{
			CompletionMode: workflowruntime.CompletionModeTool,
			Contract: workflowruntime.CompletionContract{
				Transitions: []workflow.CompletionTransition{{ID: "done"}},
			},
			Instructions: workflowruntime.TaskInstructions{
				CurrentNode: reference, TaskShortID: "KENT-42", TransitionPrompt: "Continue the active assignment.",
			},
		},
		ScopeID:    runtimeids.NewExecutionScopeID(),
		Controller: &fakeWorkflowController{},
	}, Config{Model: "gpt-6-sol", CompactionMode: "local"})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: new("seed")}); err != nil {
		t.Fatal(err)
	}
	engine.compaction.QueueRequest("preserve the active workflow", "continue")
	if _, err := engine.SubmitWorkflowTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 2 {
		t.Fatalf("provider calls = %d, want handoff summary and workflow continuation", len(client.calls))
	}
	messages := requestMessages(client.calls[1])
	assignments := workflowPromptMessages(messages)
	if len(assignments) != 1 || assignments[0].SourcePath == nil ||
		*assignments[0].SourcePath != workflowruntime.CurrentNodePromptIdentity(reference) {
		t.Fatalf("handoff request assignment = %+v, want one exact active assignment", assignments)
	}
	if assignments[0].Content == nil || *assignments[0].Content != "Continue the active assignment." {
		t.Fatalf("handoff assignment content = %v, want continuing domain value", assignments[0].Content)
	}
	if count := worktreeReminderMessageCount(messages); count != 1 {
		t.Fatalf("handoff request worktree contexts = %d, want one", count)
	}
	assertLatestWorktreeContext(t, messages, target)
}

func TestWorkflowCompactionResetsProtocolViolationBudget(t *testing.T) {
	t.Parallel()
	scopeID := runtimeids.NewExecutionScopeID()
	controller := &workflowProtocolBudgetController{}
	client := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{
		remoteCompactionReplacement(1_000, 100, 200_000),
	}}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateFileTestSession(t),
		client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				CompletionMode: workflowruntime.CompletionModeTool,
			},
			ScopeID:                      scopeID,
			MaxInvalidCompletionAttempts: 3,
			Controller:                   controller,
		},
		Config{Model: "gpt-6-sol"},
	)
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}
	for want := int64(1); want <= 2; want++ {
		violation, err := engine.recordWorkflowProtocolViolation(
			context.Background(),
			"invalid completion",
		)
		if err != nil || violation.Count != want {
			t.Fatalf("pre-compaction violation = %+v error=%v, want count %d", violation, err, want)
		}
	}

	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	_, receipt, err := engine.compactNow(
		context.Background(),
		stepID,
		compactionModeManual,
		compactionInstructionsInput{},
		llm.RetryOrdinary,
	)
	restoreStep()
	if err != nil || !receipt.Committed {
		t.Fatalf("compact workflow context: receipt=%+v error=%v", receipt, err)
	}
	if controller.resetScope != scopeID {
		t.Fatalf("workflow protocol budget reset scope = %v, want %s", controller.resetScope, scopeID)
	}

	violation, err := engine.recordWorkflowProtocolViolation(
		context.Background(),
		"invalid completion",
	)
	if err != nil || violation.Count != 1 {
		t.Fatalf("post-compaction violation = %+v error=%v, want count one", violation, err)
	}
}

type workflowTaskAwarenessProbe struct {
	awareness workflowruntime.TaskAwareness
	calls     atomic.Int32
}

func (p *workflowTaskAwarenessProbe) TaskAwareness(context.Context, runtimeids.TaskID) (workflowruntime.TaskAwareness, error) {
	p.calls.Add(1)
	return p.awareness, nil
}

type workflowProtocolBudgetController struct {
	externallyCompletedWorkflowController
	violationCount atomic.Int64
	resetScope     runtimeids.ExecutionScopeID
}

func (c *workflowProtocolBudgetController) RecordProtocolViolation(
	context.Context,
	workflowruntime.ViolationRequest,
) (workflowruntime.ViolationResult, error) {
	return workflowruntime.ViolationResult{Count: c.violationCount.Add(1)}, nil
}

func (c *workflowProtocolBudgetController) ResetProtocolViolationBudget(scopeID runtimeids.ExecutionScopeID) error {
	c.resetScope = scopeID
	c.violationCount.Store(0)
	return nil
}
