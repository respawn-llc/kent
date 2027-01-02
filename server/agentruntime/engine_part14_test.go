package runtime

import (
	"context"
	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	triggerhandofftool "core/server/tools"
	brand "core/shared/config"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sync/semaphore"
)

func TestForkedSessionAfterTriggerHandoffDoesNotRequeuePendingHandoff(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)

	eng := mustNewHandoffTestEngine(t, store, &fakeClient{}, Config{})
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("seed")}); err != nil {
		t.Fatalf("append seed message: %v", err)
	}
	handoffCall := llm.ToolCall{
		ID:    "call_handoff_fork_restore",
		Name:  string(toolspec.ToolTriggerHandoff),
		Input: mustJSON(map[string]any{"future_agent_message": "resume after fork"}),
	}
	handoffStepID, finishHandoff := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	if err := seedMessages(eng, &handoffStepID, steeringMessageEventDefault, llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("handing off"), Phase: textutil.Value(llm.MessagePhaseCommentary), ToolCalls: []llm.ToolCall{handoffCall}}); err != nil {
		t.Fatalf("append assistant tool call: %v", err)
	}
	resultOutput := mustJSON(triggerhandofftool.TriggerHandoffResultPayload{
		Summary:                 "Handoff scheduled. Context will be compacted before the next model turn and future-agent guidance was saved.",
		FutureAgentMessageAdded: true,
	})
	recordResultGroupTestCallStart(t, eng, handoffStepID, handoffCall)
	if err := reportAndFlushSingleResult(t, eng, handoffStepID, handoffCall, tools.Result{CallID: handoffCall.ID, Name: toolspec.ToolTriggerHandoff, Output: resultOutput}); err != nil {
		t.Fatalf("persist tool completion: %v", err)
	}
	finishHandoff()
	if err := seedActiveMessages(t, eng, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("edit anchor")}); err != nil {
		t.Fatalf("append second user message: %v", err)
	}

	forkedStore, _, err := session.ForkAtUserMessage(mustMaterializeTestEventLog(t, store), userMessageSeqAt(t, store, 2), "Parent -> edit", sessioncontract.SessionCategoryMain, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true})
	if err != nil {
		t.Fatalf("fork session: %v", err)
	}
	forked := mustNewHandoffTestEngine(t, forkedStore, &fakeClient{}, Config{})
	if forked.compaction.RequestSnapshot() != nil {
		t.Fatal("fork resumed an unfinished handoff")
	}
}

func TestManualCompactionPreservesSelectedUserMessage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	store := mustCreateFileTestSession(t)

	client := &fakeCompactionClient{
		compactionResponses: []llm.CompactionResponse{
			{
				OutputItems: []llm.ResponseItem{llm.ResponseItem{
					Type:             llm.ResponseItemTypeCompaction,
					ID:               textutil.Value("cmp_1"),
					EncryptedContent: textutil.Value("enc_1"),
				}},
				Usage: llm.Usage{InputTokens: textutil.Value(1000), OutputTokens: textutil.Value(100), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 1000, MeasurementPoint: llm.ContextMeasurementInput}},
			},
		},
	}

	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{Model: "gpt-6-sol", Decision: testCompactionDecision()})
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value("older summary")}); err != nil {
		t.Fatalf("append compaction summary: %v", err)
	}
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("please keep tests green")}); err != nil {
		t.Fatalf("append user message: %v", err)
	}

	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	pending := eng.generationContextSnapshot().(pendingGenerationContext)
	if !slices.Equal(pending.replacement.Output.preservedMessages(), []string{"please keep tests green"}) {
		t.Fatal("expected original selected user message in saved output")
	}
	buildActiveTurnRequestForTest(t, eng, nil, true)

	messages := eng.transcriptState.SnapshotMessages()
	if len(messages) == 0 {
		t.Fatal("expected messages after manual compaction")
	}
	carryoverIndex := -1
	var carryover llm.Message
	for i, message := range messages {
		if message.MessageType == nil {
			continue
		}
		switch *message.MessageType {
		case llm.MessageTypeCompactionPreservedUserMessage:
			carryoverIndex = i
			carryover = message
		}
	}
	if carryoverIndex < 0 {
		t.Fatalf("expected compaction-preserved user message in history, got %+v", messages)
	}
	if carryover.Role != llm.RoleDeveloper {
		t.Fatalf("expected developer carryover message, got role=%q", carryover.Role)
	}
	if carryover.MessageType == nil || *carryover.MessageType != llm.MessageTypeCompactionPreservedUserMessage {
		t.Fatalf("expected compaction-preserved user message type, got %v", carryover.MessageType)
	}
	if !strings.Contains(messageContent(carryover), "please keep tests green") {
		t.Fatalf("expected carryover to include last visible user message, got %q", messageContent(carryover))
	}
	if strings.Contains(messageContent(carryover), "older summary") {
		t.Fatalf("did not expect prior compaction summary in carryover, got %q", messageContent(carryover))
	}
}

func testCompactionDecision() *CompactionDecision {
	return &CompactionDecision{
		Target:  llm.DecisionTarget{Limits: llm.DecisionLimits{ModelWindow: 32000}, Threshold: 0.65},
		Permits: semaphore.NewWeighted(8),
	}
}

func TestManualLocalCompactionRebuildsCanonicalContextOrder(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	globalDir := filepath.Join(home, agentsGlobalDirName)
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatalf("mkdir global agents dir: %v", err)
	}
	globalPath := filepath.Join(globalDir, agentsFileName)
	if err := os.WriteFile(globalPath, []byte("global instructions"), 0o644); err != nil {
		t.Fatalf("write global AGENTS.md: %v", err)
	}

	workspace := t.TempDir()
	workspacePath := filepath.Join(workspace, agentsFileName)
	if err := os.WriteFile(workspacePath, []byte("workspace instructions"), 0o644); err != nil {
		t.Fatalf("write workspace AGENTS.md: %v", err)
	}
	writeTestSkill(t, filepath.Join(workspace, brand.ConfigDirName, "skills", "workspace-skill"), "workspace-skill", "from workspace")

	store := mustCreateNamedFileTestSession(t, "ws", workspace)
	client := &fakeCompactionClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("condensed summary")},
		Usage:     llm.Usage{InputTokens: textutil.Value(1000), OutputTokens: textutil.Value(100), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 1000, MeasurementPoint: llm.ContextMeasurementInput}},
	}}}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{Decision: testCompactionDecision(), Model: "gpt-6-sol", CompactionMode: "local", GlobalConfigDir: globalDir})
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("please keep tests green")}); err != nil {
		t.Fatalf("append user message: %v", err)
	}

	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	buildActiveTurnRequestForTest(t, eng, nil, true)

	messages := eng.transcriptState.SnapshotMessages()
	if len(messages) < 6 {
		t.Fatalf("expected canonical post-compaction messages, got %+v", messages)
	}
	if messages[0].MessageType == nil || *messages[0].MessageType != llm.MessageTypeSkills {
		t.Fatalf("expected skills stable context first, got %+v", messages[0])
	}
	if messages[1].MessageType == nil || *messages[1].MessageType != llm.MessageTypeAgentsMD || messages[1].SourcePath == nil || *messages[1].SourcePath != globalPath {
		t.Fatalf("expected global AGENTS after skills, got %+v", messages[1])
	}
	if messages[2].MessageType == nil || *messages[2].MessageType != llm.MessageTypeAgentsMD || messages[2].SourcePath == nil || *messages[2].SourcePath != workspacePath {
		t.Fatalf("expected workspace AGENTS after global AGENTS, got %+v", messages[2])
	}
	if messages[3].MessageType == nil || *messages[3].MessageType != llm.MessageTypeCompactionSummary {
		t.Fatalf("expected compaction summary after stable context, got %+v", messages[3])
	}
	if messages[4].MessageType == nil || *messages[4].MessageType != llm.MessageTypeEnvironment {
		t.Fatalf("expected environment after compaction output, got %+v", messages[4])
	}
	if messages[5].MessageType == nil || *messages[5].MessageType != llm.MessageTypeCompactionPreservedUserMessage || !strings.Contains(messageContent(messages[5]), "please keep tests green") {
		t.Fatalf("expected compaction-preserved user message after environment, got %+v", messages[5])
	}
}

func TestHandoffCompactionPlacesAtomicHeadlessContextBeforeFutureMessage(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeCompactionClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("condensed summary")},
		Usage:     llm.Usage{InputTokens: textutil.Value(1000), OutputTokens: textutil.Value(100), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 1000, MeasurementPoint: llm.ContextMeasurementInput}},
	}}}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{Decision: testCompactionDecision(), Model: "gpt-6-sol", CompactionMode: "local", HeadlessMode: true})
	if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "survive handoff compaction", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := store.SetHeadlessActive(true); err != nil {
		t.Fatalf("mark headless active: %v", err)
	}
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("continue")}); err != nil {
		t.Fatalf("append user message: %v", err)
	}
	eng.compaction.QueueRequest("", "resume with tests")

	if err := withActiveTestRun(t, eng, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		_, err := eng.applyPendingHandoffIfNeeded(context.Background(), stepID)
		return err
	}); err != nil {
		t.Fatalf("apply pending handoff: %v", err)
	}
	buildActiveTurnRequestForTest(t, eng, nil, true)

	messages := eng.transcriptState.SnapshotMessages()
	futureIdx := -1
	headlessIdx := -1
	goalIdx := -1
	goalCount := 0
	for idx, message := range messages {
		if message.MessageType == nil {
			continue
		}
		switch *message.MessageType {
		case llm.MessageTypeHandoffFutureMessage:
			futureIdx = idx
		case llm.MessageTypeHeadlessMode:
			headlessIdx = idx
		case llm.MessageTypeActiveGoalContinuation:
			goalIdx = idx
			goalCount++
			if messageContent(message) != prompts.RenderActiveGoalContinuationPrompt("survive handoff compaction") {
				t.Fatalf("active-goal continuation content = %q", messageContent(message))
			}
		}
	}
	if futureIdx < 0 {
		t.Fatalf("expected future-agent message after handoff compaction, got %+v", messages)
	}
	if headlessIdx < 0 {
		t.Fatalf("expected headless enter reinjection after handoff compaction, got %+v", messages)
	}
	if goalIdx < 0 || goalCount != 1 {
		t.Fatalf("expected one active-goal continuation after handoff compaction, count=%d messages=%+v", goalCount, messages)
	}
	if !(headlessIdx < goalIdx && goalIdx < futureIdx) {
		t.Fatalf("expected headless then active goal then future-agent carryover, headless=%d goal=%d future=%d messages=%+v", headlessIdx, goalIdx, futureIdx, messages)
	}
}

func TestManualLocalCompactionOmitsCarryoverWithoutNewUserMessageSincePreviousCompaction(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)

	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("condensed summary")},
			Usage:     llm.Usage{InputTokens: textutil.Value(1000), OutputTokens: textutil.Value(100), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 1000, MeasurementPoint: llm.ContextMeasurementInput}},
		}},
	}

	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{Model: "gpt-6-sol", CompactionMode: "local"})
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("older user message")}); err != nil {
		t.Fatalf("append user message: %v", err)
	}
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value("previous compaction summary")}); err != nil {
		t.Fatalf("append previous compaction summary: %v", err)
	}

	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)

	buildActiveTurnRequestForTest(t, eng, nil, true)
	for _, message := range eng.transcriptState.SnapshotMessages() {
		if message.MessageType != nil && *message.MessageType == llm.MessageTypeCompactionPreservedUserMessage {
			t.Fatalf("did not expect compaction-preserved user message message when no user message followed prior compaction, got %+v", eng.transcriptState.SnapshotMessages())
		}
	}
}

func TestReopenedManualCompactionKeepsOrderedSelectedMessages(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)

	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("condensed summary")},
			Usage:     llm.Usage{InputTokens: textutil.Value(1000), OutputTokens: textutil.Value(100), WindowTokens: 200000, ContextUsage: &llm.ContextUsage{Tokens: 1000, MeasurementPoint: llm.ContextMeasurementInput}},
		}},
	}

	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{Decision: testCompactionDecision(), Model: "gpt-6-sol", CompactionMode: "local"})
	if _, err := eng.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "survive process reopen", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if err := eng.drainRuntimeOperations(t.Context()); err != nil {
		t.Fatalf("drain goal setup: %v", err)
	}
	want := []string{"  please keep tests green\n", "also keep fixtures small\n\n---\n\nincluding this separator"}
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: &want[0]}, llm.Message{Role: llm.RoleUser, Content: &want[1]}); err != nil {
		t.Fatalf("append user message: %v", err)
	}
	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	if err := eng.Close(); err != nil {
		t.Fatalf("close original engine: %v", err)
	}

	reopenedStore, err := runtimeTestSessionPersistence.Open(store.Dir())
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	restored := mustNewExecTestEngine(t, reopenedStore, &fakeClient{}, Config{Decision: testCompactionDecision(), CompactionMode: "local"})
	request := buildActiveTurnRequestForTest(t, restored, nil, true)
	assertReminderPage(t, mustEngineNewestSegmentPage(t, restored), providerReminderBody(t, request), len(want))
	assertProviderPreservedInstructions(t, request, strings.TrimSpace(prompts.CompactionPreservedInstructions), want)
	assertSingleActiveGoalContinuation(t, request.Items, "survive process reopen")
}

func TestReopenedCompactionUsesSavedReminderIntroduction(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	engine := mustNewExecTestEngine(t, store, &fakeClient{}, Config{Model: "gpt-6-sol"})
	introduction := "  Introduction used by the original compaction.\n\nKeep this exact formatting."
	instructions := []string{"  keep tests green\n", "keep fixtures small"}
	err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		_, err := engine.replaceCompactedHistory(stepID, string(session.CompactionEngineLocal), compactionModeManual, compactionOutput{
			summary: llm.ItemsFromMessages([]llm.Message{{
				Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value("summary"),
			}}),
			preservedInstructions: &session.CompactionPreservedInstructions{Introduction: introduction, Messages: []session.PreservedInstruction{{Text: instructions[0]}, {Text: instructions[1]}}},
		})
		return err
	})
	if err != nil {
		t.Fatalf("save a compaction using its original introduction: %v", err)
	}
	if err := engine.Close(); err != nil {
		t.Fatalf("close engine before preparing the generation: %v", err)
	}
	decision := testCompactionDecision()
	setDecisionTestTarget(decision)
	var attempted bool
	decision.Request = func(context.Context, llm.DecisionBatch, func([]byte) error) (llm.DecisionResult, error) {
		attempted = true
		return llm.DecisionResult{}, llm.ErrInvalidRequest
	}
	client := &fakeCompactionClient{responses: []llm.Response{finalOutputItemResponse("second summary")}}
	reopened := mustNewExecTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, Config{
		Model: "gpt-6-sol", CompactionMode: "local", Decision: decision,
	})
	request := buildActiveTurnRequestForTest(t, reopened, nil, true)
	assertProviderPreservedInstructions(t, request, introduction, instructions)
	assertReminderPage(t, mustEngineNewestSegmentPage(t, reopened), providerReminderBody(t, request), len(instructions))

	if err := seedMessages(reopened, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("new candidate")}); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, reopened)
	scheduleManualCompactionAndWait(t, reopened)
	if !attempted {
		t.Fatal("expected the next selection to reach the Decision provider")
	}
	request = buildActiveTurnRequestForTest(t, reopened, nil, true)
	assertProviderPreservedInstructions(t, request, introduction, instructions)
	assertReminderPage(t, mustEngineNewestSegmentPage(t, reopened), providerReminderBody(t, request), len(instructions))
}

func assertReminderPage(t *testing.T, page TranscriptSegmentPage, body string, count int) {
	t.Helper()
	want := PreservedInstructions{Count: count, Body: body}
	var reminders []PreservedInstructions
	for _, row := range TranscriptCommittedRowFactsFromSnapshot(page.Snapshot) {
		if row.Notice != nil && row.Notice.Reason == transcript.NoticeReasonPreservedInstructions {
			reminders = append(reminders, *row.Notice.PreservedInstructions)
		}
	}
	if len(reminders) != 1 || reminders[0] != want {
		t.Fatalf("reminders = %+v, want exactly %+v", reminders, want)
	}
}

func assertProviderPreservedInstructions(t *testing.T, request llm.Request, introduction string, instructions []string) {
	t.Helper()
	body := providerReminderBody(t, request)
	if !strings.HasPrefix(body, introduction+"\n\n") {
		t.Fatalf("provider reminder did not use the saved introduction: %q", body)
	}
	for _, instruction := range instructions {
		if !strings.Contains(body, instruction) {
			t.Fatalf("provider reminder lost original instruction %q", instruction)
		}
	}
}

func providerReminderBody(t *testing.T, request llm.Request) string {
	t.Helper()
	var body string
	carryoverMessages := 0
	for _, item := range request.Items {
		if item.Type != llm.ResponseItemTypeMessage || item.Role == nil {
			continue
		}
		if *item.Role == llm.RoleUser && item.MessageType == nil {
			t.Fatalf("reopened provider request contains a synthetic user message: %+v", item)
		}
		if item.MessageType == nil || *item.MessageType != llm.MessageTypeCompactionPreservedUserMessage {
			continue
		}
		carryoverMessages++
		if *item.Role != llm.RoleDeveloper || item.Content == nil {
			t.Fatalf("preserved instructions must reach the provider as a developer message: %+v", item)
		}
		body = *item.Content
	}
	if carryoverMessages != 1 {
		t.Fatalf("provider reminder count = %d, want 1", carryoverMessages)
	}
	return body
}
