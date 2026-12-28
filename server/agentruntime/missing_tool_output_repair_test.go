package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestLive400RepairsCallAbandonedBeforeDispatch(t *testing.T) {
	t.Parallel()
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	failure := errors.New("failed to persist reasoning")
	call := llm.ToolCall{ID: "abandoned", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"pwd"}`)}
	client := &fakeClient{
		errors: []error{nil, &llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown}},
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseCommentary), Content: textutil.Value("checking")},
			ToolCalls: []llm.ToolCall{call},
			Reasoning: []llm.ReasoningEntry{{Role: textutil.Value("reasoning"), Text: "progress"}},
			Usage:     llm.Usage{WindowTokens: 200000},
		}, finalTextResponse("repaired")},
	}
	probe := &recoveryReplayProbe{}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: probe}), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			if event.Kind == EventAssistantMessage && len(event.Message.ToolCalls) > 0 {
				gate.FailNext(failure)
			}
		},
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "inspect"); !errors.Is(err, failure) {
		t.Fatalf("expected failure after committing the assistant call, got %v", err)
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatalf("resume after abandoned call: %v", err)
	}
	if probe.calls.Load() != 0 || len(client.calls) != 3 ||
		!repairRequestHasToolCall(client.calls[1].Items, string(call.ID)) ||
		repairRequestHasToolOutput(client.calls[1].Items, string(call.ID)) ||
		!repairRequestHasToolOutput(client.calls[2].Items, string(call.ID)) {
		t.Fatalf("expected repair on retry without executing abandoned call: tool calls=%d requests=%d", probe.calls.Load(), len(client.calls))
	}
}

func TestMissingToolOutputRepairAppendsSyntheticOutputAndRetries(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeClient{
		errors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown, Message: "tool call without output"}},
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal), Content: textutil.Value("repaired")},
			Usage:     llm.Usage{InputTokens: textutil.Value(10), OutputTokens: textutil.Value(2), WindowTokens: 100, ContextUsage: &llm.ContextUsage{Tokens: 10, MeasurementPoint: llm.ContextMeasurementInput}},
		}},
	}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, eng, llm.ToolCall{ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`)})

	message, err := eng.SubmitUserMessage(context.Background(), "continue")
	if err != nil {
		t.Fatalf("submit user message: %v", err)
	}
	if content, ok := textutil.OptionalExact(message.Content); !ok || content != "repaired" {
		t.Fatalf("assistant content = %q present=%t, want repaired", content, ok)
	}
	if len(client.calls) != 2 {
		t.Fatalf("model calls = %d, want initial 400 plus repaired retry", len(client.calls))
	}
	if !repairRequestHasToolCall(client.calls[0].Items, "missing") ||
		!repairRequestHasToolCall(client.calls[1].Items, "missing") ||
		!repairRequestHasToolOutput(client.calls[1].Items, "missing") {
		t.Fatalf("repair must append an output without removing the original call")
	}

	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded repair records: %v", err)
	}
	var completion *storedToolCompletion
	var warning *storedLocalEntry
	for _, record := range window.Records {
		switch payload := mustSessionEventPayload(record).(type) {
		case session.ToolCompletionRecord:
			got, err := storedToolCompletionFromSessionRecord(payload)
			if err != nil {
				t.Fatalf("restore completion: %v", err)
			}
			if got.CallID == "missing" {
				completion = &got
			}
		case session.LocalEntryRecord:
			got, err := storedLocalEntryFromSessionRecord(payload)
			if err != nil {
				t.Fatalf("restore local entry: %v", err)
			}
			if got.Role == string(transcript.EntryRoleDeveloperErrorFeedback) {
				warning = &got
			}
		}
	}
	if completion == nil || !completion.IsError {
		t.Fatalf("missing synthetic error completion: %+v", completion)
	}
	assertSyntheticFailureOutput(t, completion.Output, string(completion.Name), missingToolOutputInterruptedMessage)
	if warning == nil ||
		warning.ToolOutputRepair == nil ||
		warning.ToolOutputRepair.Kind != transcript.ToolOutputRepairLiveProviderRejection ||
		warning.ToolOutputRepair.Count != 1 ||
		warning.Text != "" {
		t.Fatalf("operator repair warning facts = %+v", warning)
	}
}

func TestLiveOverloadDoesNotTriggerMissingToolOutputRepair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		overload := &llm.ProviderAPIError{StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeProviderOverload}
		client := &fakeClient{errors: []error{overload, overload, overload, overload, overload, overload, overload}}
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
		seedDanglingToolCall(t, engine, llm.ToolCall{ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`)})

		_, err := engine.SubmitUserMessage(t.Context(), "continue")
		if !llm.IsLongRetryError(err) || len(client.calls) != 7 {
			t.Fatalf("generation error=%v model calls=%d, want final overload at retry-window cutoff", err, len(client.calls))
		}
	})
}

func TestNormalGenerationLive400RepairsCustomCallAndRetriesOnce(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeClient{
		errors: []error{
			&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown},
		},
		responses: []llm.Response{finalTextResponse("repaired")},
	}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	customInput := "custom input"
	call := llm.ToolCall{
		ID:          "normal-live-custom",
		Name:        "custom_tool",
		Custom:      true,
		CustomInput: &customInput,
	}
	originalStepID := seedDanglingToolCall(t, eng, call)
	if _, err := eng.SubmitUserMessage(context.Background(), "repair now"); err != nil {
		t.Fatalf("normal generation after interruption: %v", err)
	}
	if len(client.calls) != 2 {
		t.Fatalf("normal generation calls = %d, want one repaired retry pair", len(client.calls))
	}
	firstRepairAttempt := client.calls[0]
	retry := client.calls[1]
	firstMetadata := firstRepairAttempt
	firstMetadata.Items = nil
	retryMetadata := retry
	retryMetadata.Items = nil
	if !reflect.DeepEqual(firstMetadata, retryMetadata) {
		t.Fatalf(
			"normal generation retry changed provider operation identity: first=%+v retry=%+v",
			firstMetadata,
			retryMetadata,
		)
	}
	if !repairRequestHasToolCall(firstRepairAttempt.Items, string(call.ID)) ||
		repairRequestHasToolOutput(firstRepairAttempt.Items, string(call.ID)) {
		t.Fatal("normal generation first repair attempt did not retain the dangling custom call")
	}
	if !repairRequestHasToolCall(retry.Items, string(call.ID)) ||
		!repairRequestHasToolOutputType(retry.Items, string(call.ID), llm.ResponseItemTypeCustomToolOutput) {
		t.Fatal("normal generation retry did not rebuild with the original custom call and custom output")
	}
	stepID, outputKind, completion := repairCompletionTypedFacts(t, store, string(call.ID))
	if stepID == nil || *stepID != originalStepID {
		t.Fatalf("normal generation repair step = %v, want original %q", stepID, originalStepID)
	}
	if outputKind != session.ToolOutputKindCustom {
		t.Fatalf("normal generation output kind = %q, want custom", outputKind)
	}
	assertSyntheticFailureOutput(t, completion.Output, string(completion.Name), missingToolOutputInterruptedMessage)
	if !completion.IsError {
		t.Fatalf("normal generation live disposition = error:%t output:%s", completion.IsError, completion.Output)
	}
	if warnings := typedLiveRepairWarnings(t, store); len(warnings) != 1 {
		t.Fatalf("normal generation typed repair warnings = %d, want one", len(warnings))
	}
}

func TestMissingToolOutputRepairRetryPreservesQueuedSteeringBoundary(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)

	queued := false
	queueDone := make(chan error, 1)
	var eng *Engine
	client := &hookClient{
		errors:   []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown}},
		response: finalTextResponse("result"),
		beforeReturn: func() error {
			if queued {
				return nil
			}
			queued = true
			go func() {
				_, err := eng.QueueUserMessage(t.Context(), "queued steering")
				queueDone <- err
			}()
			return nil
		},
	}
	eng = mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, eng, llm.ToolCall{ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`)})

	if _, err := eng.SubmitUserMessage(context.Background(), "continue"); err != nil {
		t.Fatalf("submit user message: %v", err)
	}
	select {
	case err := <-queueDone:
		if err != nil {
			t.Fatalf("queue steering at protected Step boundary: %v", err)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out queueing steering at protected Step boundary")
	}
	if len(client.calls) != 2 {
		t.Fatalf("model calls = %d, want initial 400 plus repaired retry", len(client.calls))
	}
	countUserItems := func(items []llm.ResponseItem) int {
		count := 0
		for _, item := range items {
			if item.Type == llm.ResponseItemTypeMessage && item.Role != nil && *item.Role == llm.RoleUser {
				count++
			}
		}
		return count
	}
	if got, want := countUserItems(client.calls[1].Items), countUserItems(client.calls[0].Items); got != want {
		t.Fatalf("retry user-message count = %d, want protected repair retry to retain %d", got, want)
	}
}

func TestLiveMissingToolOutputRepairWaitsForOutputSteeringBoundary(t *testing.T) {
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, engine, llm.ToolCall{
		ID: "serialized-repair", Name: "exec_command", Input: json.RawMessage(`{}`),
	})
	stepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()

	type repairOutcome struct {
		count int
		err   error
	}
	started := make(chan struct{})
	done := make(chan repairOutcome, 1)
	go func() {
		close(started)
		count, err := engine.repairMissingToolOutputsByAppending(
			textutil.Value(stepID),
			missingToolOutputRepairLiveProvider400,
		)
		done <- repairOutcome{count: count, err: err}
	}()
	<-started
	select {
	case outcome := <-done:
		if outcome.err != nil || outcome.count != 1 {
			t.Fatalf("serialized live repair = %+v, want count one", outcome)
		}
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("serialized live repair did not finish")
	}
}

func TestMissingToolOutputRepairLeavesUnrelated400Unrepaired(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeClient{
		errors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown, Message: "malformed request"}},
	}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})

	if _, err := eng.SubmitUserMessage(context.Background(), "continue"); err == nil {
		t.Fatal("expected unrelated provider 400 to surface")
	}
	if len(client.calls) != 1 {
		t.Fatalf("model calls = %d, want no repair retry", len(client.calls))
	}
}

func TestRequiredToolChoiceRepairsDanglingOutputAndRebuildsRequest(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeClient{
		errors: []error{
			&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown},
			&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(401), Code: llm.UnifiedErrorCodeAuthentication},
		},
	}
	eng := mustNewWorkflowTestEngine(
		t,
		store,
		client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				CompletionMode: workflowruntime.CompletionModeTool,
			},
			ScopeID: runtimeids.NewExecutionScopeID(),
		},
		Config{},
	)
	seedDanglingToolCall(t, eng, llm.ToolCall{ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`)})

	if _, err := eng.SubmitUserMessage(context.Background(), "continue"); !llm.HasHTTPStatus(err, 401) {
		t.Fatalf("submit error = %v, want unrepaired HTTP 401 after repaired retry", err)
	}
	if len(client.calls) != 2 {
		t.Fatalf("model calls = %d, want initial 400 plus repaired retry", len(client.calls))
	}
	for index, call := range client.calls {
		if call.ToolChoiceMode != llm.ToolChoiceModeRequired {
			t.Fatalf("model call %d tool choice = %q, want required", index, call.ToolChoiceMode)
		}
	}
	if !repairRequestHasToolOutput(client.calls[1].Items, "missing") {
		t.Fatal("required-tool retry omitted the synthetic output")
	}
}

func repairCompletionRecord(
	t *testing.T,
	store *session.Store,
	callID string,
) (session.EventRecord, storedToolCompletion) {
	t.Helper()
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded repair records: %v", err)
	}
	for _, record := range window.Records {
		completion, ok := mustSessionEventPayload(record).(session.ToolCompletionRecord)
		if !ok {
			continue
		}
		stored, err := storedToolCompletionFromSessionRecord(completion)
		if err != nil {
			t.Fatalf("restore completion: %v", err)
		}
		if stored.CallID == runtimeids.ToolCallID(callID) {
			return record, stored
		}
	}
	t.Fatalf("missing synthetic completion for call %q", callID)
	return session.EventRecord{}, storedToolCompletion{}
}

func seedDanglingToolCall(t *testing.T, engine *Engine, call llm.ToolCall) string {
	t.Helper()
	var originalStepID string
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		originalStepID = stepID
		return seedMessages(engine, &stepID, steeringMessageEventDefault, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}})
	}); err != nil {
		t.Fatalf("append dangling tool call: %v", err)
	}
	return originalStepID
}

func TestRepairMissingToolOutputsPersistSyntheticErrorPresentation(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, eng, llm.ToolCall{
		ID: "missing", Name: "exec_command", Input: json.RawMessage(`{"cmd":"true"}`),
	})
	stepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	if _, err := eng.repairMissingToolOutputsByAppending(textutil.Value(stepID), missingToolOutputRepairLiveProvider400); err != nil {
		t.Fatalf("repair: %v", err)
	}
	_, completion := repairCompletionRecord(t, store, "missing")
	if completion.Presentation == nil || !completion.Presentation.IsShell || completion.Presentation.Command == "" {
		t.Fatalf("synthetic completion presentation = %+v, want typed shell presentation", completion.Presentation)
	}
}

func TestCompactionRequestedDuringToolExecutionSeesCompletedOutput(t *testing.T) {
	t.Parallel()
	tool := blockingTool{name: toolspec.ToolExecCommand, started: make(chan struct{}), release: make(chan struct{})}
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant},
			ToolCalls: []llm.ToolCall{{ID: "running", Name: string(tool.name), Input: json.RawMessage(`{"command":"pwd"}`)}},
		}, finalTextResponse("done")},
		compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(100, 10, 200000)},
	}
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client,
		newTestToolRegistry(t, tools.HandlerRegistration{ID: tool.name, Handler: tool}), Config{Model: "gpt-6-sol"})
	done := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "run")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("turn ended before tool execution: %v", err)
	case <-tool.started:
	}
	err := requestManualCompaction(engine, t.Context(), "")
	close(tool.release)
	if turnErr := <-done; turnErr != nil || err != nil {
		t.Fatalf("turn: %v, compaction: %v", turnErr, err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 1 || !repairRequestHasToolOutput(client.compactionCalls[0].Items, "running") {
		t.Fatalf("expected the first compaction request to contain the tool output, requests=%d", len(client.compactionCalls))
	}
}

func TestCompactionMissingToolOutputRepairAppendsAndRetries(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeCompactionClient{
		compactionErrors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown}, nil},
		compactionResponses: []llm.CompactionResponse{{
			Usage: llm.Usage{WindowTokens: 100},
		}},
	}
	eng := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, eng, llm.ToolCall{ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`)})
	err := withActiveTestRun(t, eng, ActiveKindCompaction, func(ctx context.Context, stepID string) error {
		dispatchFactory, factoryErr := eng.activeDispatchRequestFactory(stepID, nil)
		if factoryErr != nil {
			return factoryErr
		}
		_, _, compactErr := eng.compactRemote(ctx, stepID, eng.transcriptRuntimeState().SnapshotItems(), "", dispatchFactory, modelRequestSingleAttempt)
		return compactErr
	})
	if err != nil {
		t.Fatalf("compact with repair retry: %v", err)
	}
	if len(client.compactionCalls) != 2 {
		t.Fatalf("compaction calls = %d, want initial 400 plus repaired retry", len(client.compactionCalls))
	}
	if !repairRequestHasToolCall(client.compactionCalls[1].Items, "missing") ||
		!repairRequestHasToolOutput(client.compactionCalls[1].Items, "missing") {
		t.Fatal("repaired compaction retry did not preserve the call with its synthetic output")
	}
	_, completion := repairCompletionRecord(t, store, "missing")
	assertSyntheticFailureOutput(t, completion.Output, string(completion.Name), missingToolOutputInterruptedMessage)
}

func TestCompactionCheckpointContractErrorReturnsExactRepairedInput(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	checkpointErr := &llm.CompactionCheckpointContractError{
		Reason:           llm.CompactionCheckpointReasonZero,
		CompactionCount:  0,
		OutputCount:      0,
		OutputTypeCounts: map[llm.ResponseItemType]int{},
	}
	client := &fakeCompactionClient{
		compactionErrors: []error{
			&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown},
			&llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(502),
				Code:       llm.UnifiedErrorCodeProviderContract,
				Err:        checkpointErr,
			},
		},
	}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, eng, llm.ToolCall{ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`)})
	request := llm.CompactionRequest{
		Model:          "gpt-6-sol",
		ToolChoiceMode: llm.ToolChoiceModeAutomatic,
		Items:          eng.transcriptRuntimeState().SnapshotItems(), ReasoningEffort: "high",
	}
	var sentInput []llm.ResponseItem
	err := withActiveTestRun(t, eng, ActiveKindCompaction, func(ctx context.Context, stepID string) error {
		dispatchFactory, factoryErr := eng.activeDispatchRequestFactory(stepID, llm.CodexRequestKindCompaction.Optional())
		if factoryErr != nil {
			return factoryErr
		}
		var compactErr error
		_, sentInput, compactErr = eng.compactRemote(ctx, stepID, request.Items, "", dispatchFactory, modelRequestRetriesAllowed)
		return compactErr
	})
	if !errors.Is(err, checkpointErr) {
		t.Fatalf("compaction error = %v, want checkpoint contract error", err)
	}
	if len(client.compactionCalls) != 2 {
		t.Fatalf("compaction calls = %d, want initial missing-output retry plus malformed terminal result", len(client.compactionCalls))
	}
	if !reflect.DeepEqual(sentInput, client.compactionCalls[1].Items) {
		t.Fatalf("returned sent input differs from malformed attempt\nreturned=%#v\nsent=%#v", sentInput, client.compactionCalls[1].Items)
	}
	if !repairRequestHasToolOutput(sentInput, "missing") {
		t.Fatal("returned malformed-attempt input omitted synthetic tool output")
	}
}

func TestMalformedRemoteCompactionFallbackUsesMissingToolRepairedInput(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("local summary")},
		}},
		compactionErrors: []error{
			&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown, Message: "tool call without output"},
			malformedCompactionProviderError(),
		},
	}
	eng := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:          "gpt-6-sol",
		CompactionMode: "native",
	})
	seedDanglingToolCall(t, eng, llm.ToolCall{
		ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`),
	})

	completeManualEligibilityAgentStep(t, eng)
	if err := requestManualCompaction(eng, context.Background(), ""); err != nil {
		t.Fatalf("compact context: %v", err)
	}
	waitEngineLifecycleTasks(t, eng)
	if len(client.compactionCalls) != 2 || len(client.calls) != 1 {
		t.Fatalf("remote/local compaction calls = %d/%d, want two/one", len(client.compactionCalls), len(client.calls))
	}
	if !repairRequestHasToolOutput(client.compactionCalls[1].Items, "missing") {
		t.Fatal("malformed remote attempt omitted synthetic tool output")
	}
	if !repairRequestHasToolOutput(client.calls[0].Items, "missing") {
		t.Fatal("local fallback did not receive the exact missing-tool-repaired input")
	}
}

func TestGenerationMissingToolOutputRebuildKeepsIdentityAndAllocatesFreshState(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeClient{
		errors: []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown}, nil},
		responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Phase:   textutil.Value(llm.MessagePhaseFinal),
				Content: textutil.Value("repaired"),
			},
		}},
	}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	seedDanglingToolCall(t, engine, llm.ToolCall{
		ID: "missing", Name: "exec_command", Input: json.RawMessage(`{}`),
	})

	err := engine.stepLifecycle.Run(
		context.Background(),
		exclusiveStepOptions{ActiveKind: ActiveKindUserTurn},
		func(ctx context.Context, stepID string) error {
			_, generateErr := engine.generateWithMissingToolOutputRepair(ctx,
				stepID,
				func() (llm.Request, error) {
					return engine.stepFlow.buildActiveTurnRequestAtBoundary(ctx, stepID, stepLoopOptions{}, new(bool))
				}, llm.StreamCallbacks{}, nil)
			return generateErr
		},
	)
	if err != nil {
		t.Fatalf("generation missing-output repair: %v", err)
	}
	if len(client.calls) != 2 {
		t.Fatalf("generation calls = %d, want initial 400 plus repaired rebuild", len(client.calls))
	}
	first := client.calls[0].CodexDispatch
	second := client.calls[1].CodexDispatch
	if first == nil || second == nil || first == second {
		t.Fatalf("generation retry dispatch states = %p/%p, want distinct non-nil states", first, second)
	}
}

func TestCompactionMissingOutputAfterCollapsePanics(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeCompactionClient{
		compactionErrors: []error{
			&llm.ProviderAPIError{
				ProviderID:   "openai",
				StatusCode:   textutil.Value(400),
				Code:         llm.UnifiedErrorCodeContextLengthOverflow,
				ProviderCode: "context_length_exceeded",
			},
			&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown},
		},
	}
	eng := mustNewExecTestEngine(t, store, client, Config{Model: "gpt-6-sol"})
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
		ID:    "call-shell",
		Name:  "exec_command",
		Input: json.RawMessage(`{}`),
	}}}); err != nil {
		t.Fatalf("append shell tool call: %v", err)
	}
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call-shell")),
		Name:       textutil.Value("exec_command"),
		Content:    textutil.Value(`{"output":"` + strings.Repeat("x", 120_000) + `"}`),
	}); err != nil {
		t.Fatalf("append shell tool output: %v", err)
	}
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
		ID:    "call-missing",
		Name:  "exec_command",
		Input: json.RawMessage(`{}`),
	}}}); err != nil {
		t.Fatalf("append dangling tool call: %v", err)
	}
	request := llm.CompactionRequest{
		Model:          "gpt-6-sol",
		SessionID:      textutil.Value(store.Meta().SessionID),
		ToolChoiceMode: llm.ToolChoiceModeAutomatic,
		Items:          eng.transcriptRuntimeState().SnapshotItems(), ReasoningEffort: "high",
	}

	defer func() {
		if recovered := recover(); recovered == nil {
			t.Fatal("expected a missing-output provider error after collapse to violate the invariant")
		}
	}()
	_ = withActiveTestRun(t, eng, ActiveKindCompaction, func(ctx context.Context, stepID string) error {
		dispatchFactory, err := eng.activeDispatchRequestFactory(stepID, llm.CodexRequestKindCompaction.Optional())
		if err != nil {
			return err
		}
		_, _, compactErr := eng.compactRemote(ctx, stepID, request.Items, "", dispatchFactory, modelRequestRetriesAllowed)
		return compactErr
	})
}

func repairRequestHasToolCall(items []llm.ResponseItem, callID string) bool {
	for _, item := range items {
		if !isToolCallItem(item.Type) {
			continue
		}
		if got, ok := textutil.FirstOptionalTrimmed(item.CallID, item.ID); ok && got == callID {
			return true
		}
	}
	return false
}

func repairRequestHasToolOutput(items []llm.ResponseItem, callID string) bool {
	for _, item := range items {
		if !isToolOutputItem(item.Type) {
			continue
		}
		if got, ok := textutil.OptionalTrimmed(item.CallID); ok && got == callID {
			return true
		}
	}
	return false
}

func repairRequestHasToolOutputType(
	items []llm.ResponseItem,
	callID string,
	outputType llm.ResponseItemType,
) bool {
	for _, item := range items {
		if item.Type != outputType {
			continue
		}
		if got, ok := textutil.OptionalTrimmed(item.CallID); ok && got == callID {
			return true
		}
	}
	return false
}

func repairCompletionTypedFacts(
	t *testing.T,
	store *session.Store,
	callID string,
) (*string, session.ToolOutputKind, storedToolCompletion) {
	t.Helper()
	record, completion := repairCompletionRecord(t, store, callID)
	payload, ok := mustSessionEventPayload(record).(session.ToolCompletionRecord)
	if !ok {
		t.Fatalf("repair record for call %q has payload %T", callID, mustSessionEventPayload(record))
	}
	return record.StepID(), payload.OutputKind, completion
}

func typedLiveRepairWarnings(
	t *testing.T,
	store *session.Store,
) []storedLocalEntry {
	t.Helper()
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(32)
	if err != nil {
		t.Fatalf("read bounded live-repair warnings: %v", err)
	}
	var warnings []storedLocalEntry
	for _, record := range window.Records {
		entry, ok := mustSessionEventPayload(record).(session.LocalEntryRecord)
		if !ok {
			continue
		}
		stored, err := storedLocalEntryFromSessionRecord(entry)
		if err != nil {
			t.Fatalf("restore live-repair warning: %v", err)
		}
		if stored.Visibility == transcript.EntryVisibilityOngoing &&
			stored.Role == string(transcript.EntryRoleDeveloperErrorFeedback) {
			warnings = append(warnings, stored)
		}
	}
	return warnings
}
