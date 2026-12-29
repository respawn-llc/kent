package runtime

import (
	"context"
	"core/shared/runtimeids"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/modelcontract"
)

func TestCommittedLocalEntrySteeringSerializesPersistProjectEmitOrder(t *testing.T) {
	t.Parallel()
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	var (
		mu     sync.Mutex
		events []Event
	)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(evt Event) {
			mu.Lock()
			events = append(events, evt)
			mu.Unlock()
		},
	})
	firstEntered, releaseFirst := gate.BlockNext()

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- eng.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "first", NoticeID: "first"})
	}()
	select {
	case <-firstEntered:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for first append to enter persistence")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- eng.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "second", NoticeID: "second"})
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("second append completed before first append released: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	releaseFirst()
	if err := <-firstDone; err != nil {
		t.Fatalf("first append: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second append: %v", err)
	}

	snapshot := eng.ChatSnapshot()
	if len(snapshot.Entries) != 2 || snapshot.Entries[0].Text != "first" || snapshot.Entries[1].Text != "second" {
		t.Fatalf("committed chat order = %+v, want first then second", snapshot.Entries)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("event count = %d, want 2 events=%+v", len(events), events)
	}
	if events[0].LocalEntry == nil || events[0].LocalEntry.Text != "first" || events[1].LocalEntry == nil || events[1].LocalEntry.Text != "second" {
		t.Fatalf("event order = %+v, want first then second", events)
	}
}

func TestCacheWarningObservationSerializesPersistProjectEmitOrder(t *testing.T) {
	t.Parallel()
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	var (
		mu     sync.Mutex
		events []Event
	)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(evt Event) {
			mu.Lock()
			events = append(events, evt)
			mu.Unlock()
		},
	})
	stepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindRuntimeMaintenance)
	defer restoreStep()

	cachePersistEntered, releaseCachePersist := gate.BlockNext()
	defer releaseCachePersist()

	cacheDone := make(chan error, 1)
	go func() {
		cacheDone <- eng.observeProviderResponse(steeringProvenance{exactStep: textutil.Value(typedTestStepID(t, stepID))}, llm.Request{Model: "gpt-6-sol", ReasoningEffort: "high"}, modelcontract.ProviderOperationPurposeGeneration, preparedCacheRequestObservation{
			request: session.CacheRequestObservationRecord{
				DigestVersion: session.CacheDigestV1,
				CacheKey:      textutil.Value("session-1/cache-key"),
				Scope:         textutil.Value(session.CacheScopeConversation),
				ChunkCount:    1,
				TerminalHash:  "0000000000000000000000000000000000000000000000000000000000000000",
			},
			exactWarning: &transcript.CacheWarning{
				Scope:  transcript.CacheWarningScopeConversation,
				Reason: transcript.CacheWarningReasonNonPostfix,
			},
			previousCachedInputTokens: textutil.Value(10),
		}, modelcontract.ProviderUsageEvidence{}, llm.Usage{CachedInputTokens: textutil.Value(0)})
	}()
	select {
	case <-cachePersistEntered:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for cache warning observation to enter persistence")
	}

	appendDone := make(chan error, 1)
	go func() {
		appendDone <- eng.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "feedback", NoticeID: "notice"})
	}()
	select {
	case err := <-appendDone:
		t.Fatalf("committed feedback append completed before cache warning observation released: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	releaseCachePersist()
	if err := <-cacheDone; err != nil {
		t.Fatalf("cache warning observation: %v", err)
	}
	if err := <-appendDone; err != nil {
		t.Fatalf("append feedback: %v", err)
	}

	snapshot := eng.ChatSnapshot()
	if len(snapshot.Entries) != 2 || snapshot.Entries[0].Role != cacheWarningTranscriptRole || snapshot.Entries[1].Text != "feedback" {
		t.Fatalf("committed chat order = %+v, want cache warning then feedback", snapshot.Entries)
	}
	persisted, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if len(persisted) < 3 {
		t.Fatalf("persisted event count = %d, want at least 3 events=%+v", len(persisted), persisted)
	}
	persistedKinds := make([]string, 0, len(persisted))
	for _, event := range persisted {
		persistedKinds = append(persistedKinds, event.Kind)
	}
	if len(persistedKinds) < 3 ||
		persistedKinds[0] != sessionEventCacheWarning ||
		persistedKinds[1] != sessionEventCacheResponseObserved ||
		persistedKinds[2] != "local_entry" {
		t.Fatalf("persisted event order = %v; want cache_warning, cache_response_observed, local_entry", persistedKinds)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("event count = %d, want 2 events=%+v", len(events), events)
	}
	if events[0].Kind != EventCacheWarning || events[1].LocalEntry == nil || events[1].LocalEntry.Text != "feedback" {
		t.Fatalf("live event order = %+v, want cache warning then feedback", events)
	}
}

func TestCacheWarningPublishesBeforeCommittedAssistant(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	events := make([]Event, 0, 4)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	stepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	if err := eng.observeProviderResponse(steeringProvenance{exactStep: textutil.Value(typedTestStepID(t, stepID))}, llm.Request{Model: "gpt-6-sol", ReasoningEffort: "high"}, modelcontract.ProviderOperationPurposeGeneration, preparedCacheRequestObservation{
		request: session.CacheRequestObservationRecord{
			DigestVersion: session.CacheDigestV1,
			CacheKey:      textutil.Value("session-1/cache-key"),
			Scope:         textutil.Value(session.CacheScopeConversation),
			ChunkCount:    1,
			TerminalHash:  "0000000000000000000000000000000000000000000000000000000000000000",
		},
		exactWarning: &transcript.CacheWarning{
			Scope:  transcript.CacheWarningScopeConversation,
			Reason: transcript.CacheWarningReasonNonPostfix,
		},
		previousCachedInputTokens: textutil.Value(10),
	}, modelcontract.ProviderUsageEvidence{}, llm.Usage{CachedInputTokens: textutil.Value(0)}); err != nil {
		t.Fatalf("observe cache warning: %v", err)
	}

	assistant := steering.AssistantResponse{
		Content: textutil.Value("checking service"),
		Phase:   textutil.Value(llm.MessagePhaseCommentary),
		ToolCalls: []llm.ToolCall{
			{ID: "call-1", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"status"}`)},
			{ID: "call-2", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"ps"}`)},
		},
	}
	if err := eng.steer(stepID, steering.AssistantCommit[*outputReducer](assistant, &steeringAssistantCommitResult{})); err != nil {
		t.Fatalf("commit assistant: %v", err)
	}
	committed := committedTranscriptEventsWithEntries(events)
	if len(committed) != 2 {
		t.Fatalf("events = %+v, want cache warning then assistant message committed events", events)
	}
	cacheWarning := committed[0]
	if cacheWarning.Kind != EventCacheWarning {
		t.Fatalf("first event = %+v, want cache warning", cacheWarning)
	}
	cacheEntries := TranscriptCommittedRowFactsFromEvent(cacheWarning)
	if len(cacheEntries) != 1 {
		t.Fatalf("cache warning entries = %+v, want one row", cacheEntries)
	}
	assistantEvent := committed[1]
	if assistantEvent.Kind != EventAssistantMessage {
		t.Fatalf("second event = %+v, want assistant message", assistantEvent)
	}
}

func TestHistoryReplacementSerializesAgainstCommittedLocalEntryAppend(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	replacementEventEntered := make(chan struct{})
	releaseReplacementEvent := make(chan struct{})
	var replacementOnce sync.Once
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model: "gpt-6-sol",
		OnEvent: func(evt Event) {
			if evt.Kind == EventLocalEntryAdded && evt.LocalEntry != nil && evt.LocalEntry.Text == "summary" {
				replacementOnce.Do(func() { close(replacementEventEntered) })
				<-releaseReplacementEvent
			}
		},
	})
	stepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindCompaction)
	defer restoreStep()
	releaseReplacement := sync.OnceFunc(func() { close(releaseReplacementEvent) })
	defer releaseReplacement()

	replaceDone := make(chan error, 1)
	go func() {
		_, err := replaceTestPreparedHistory(eng, stepID, "local", compactionModeManual, preparedCompactionHistory{items: llm.ItemsFromMessages([]llm.Message{{
			Role:        llm.RoleDeveloper,
			MessageType: textutil.Value(llm.MessageTypeCompactionSummary),
			Content:     textutil.Value("summary"),
		}})})
		replaceDone <- err
	}()
	select {
	case <-replacementEventEntered:
	case <-time.After(runtimeTestSynchronizationTimeout):
		t.Fatal("timed out waiting for replacement projection event")
	}

	appendDone := make(chan error, 1)
	go func() {
		appendDone <- eng.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "feedback", NoticeID: "notice"})
	}()
	select {
	case err := <-appendDone:
		t.Fatalf("committed feedback append completed before history replacement finished emitting: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	releaseReplacement()
	if err := <-replaceDone; err != nil {
		t.Fatalf("replace history: %v", err)
	}
	if err := <-appendDone; err != nil {
		t.Fatalf("append feedback: %v", err)
	}
	snapshot := eng.ChatSnapshot()
	if len(snapshot.Entries) != 2 || snapshot.Entries[0].Text != "summary" || snapshot.Entries[1].Text != "feedback" {
		t.Fatalf("expected replacement summary then feedback after serialized append, got %+v", snapshot.Entries)
	}
}

func TestResultGroupPublishesOneCommittedToolResult(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	events := make([]Event, 0, 16)
	eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	stepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	call := llm.ToolCall{ID: "call-1", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"pwd"}`)}
	if err := seedMessages(eng, &stepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}); err != nil {
		t.Fatalf("append assistant message: %v", err)
	}
	recordResultGroupTestCallStart(t, eng, stepID, call)
	result := tools.Result{CallID: call.ID, Name: toolspec.ToolExecCommand, Output: json.RawMessage(`{"output":"/tmp","exit_code":0,"truncated":false}`)}
	result.Summary = textutil.Value("original")
	result.CondensedText = textutil.Value("condensed")
	result.PresentationDelta = &transcript.ToolResultPresentationDelta{ShellExitCode: textutil.Value(0)}

	start := len(events)
	if err := reportAndFlushSingleResult(t, eng, stepID, call, result); err != nil {
		t.Fatalf("persist tool result group: %v", err)
	}
	if got := events[start:]; len(got) != 1 || got[0].Kind != EventToolCallCompleted || !got[0].CommittedTranscriptChanged {
		t.Fatalf("result group events = %+v, want one committed tool completion", got)
	}
	*result.Summary = "handler"
	*events[start].ToolResult.CondensedText = "subscriber"
	*events[start].ToolResult.Presentation.ShellExitCode = 1
	stored, ok := eng.transcriptRuntimeState().ToolCompletionSnapshot(call.ID)
	if !ok || *stored.Summary != "original" || *stored.CondensedText != "condensed" || *stored.Presentation.ShellExitCode != 0 {
		t.Fatalf("committed result changed after delivery: %+v", stored)
	}
}

func TestVisibleToolMessageMutationPublishesCommittedEventBeforeLocalEntry(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	events := make([]Event, 0, 4)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	activeStepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	toolMessage := llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("orphan-call")),
		Name:       textutil.Value(string(toolspec.ToolExecCommand)),
		Content:    textutil.Value(string(mustJSON(map[string]any{"output": "done", "exit_code": 0, "truncated": false}))),
	}
	if err := seedMessages(eng, &activeStepID, steeringMessageEventDefault, toolMessage); err != nil {
		t.Fatalf("append visible tool message: %v", err)
	}
	if err := seedStepLocal(eng, activeStepID, storedLocalEntry{Role: "system", Text: "local note"}); err != nil {
		t.Fatalf("append local entry: %v", err)
	}

	if len(events) != 2 {
		t.Fatalf("event count = %d, want 2 events=%+v", len(events), events)
	}
	if events[0].Kind != EventConversationUpdated {
		t.Fatalf("first event kind = %s, want %s; events=%+v", events[0].Kind, EventConversationUpdated, events)
	}
	if entries := TranscriptCommittedRowFactsFromEvent(events[0]); len(entries) != 1 || entries[0].Tool == nil || entries[0].Tool.IsError {
		t.Fatalf("first event entries = %+v, want one tool result", entries)
	}
	if events[1].Kind != EventLocalEntryAdded {
		t.Fatalf("second event kind = %s, want %s; events=%+v", events[1].Kind, EventLocalEntryAdded, events)
	}
}

func TestFinalAnswerToolCallMaterializationPublishesToolCallRowsBeforeLocalEntry(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	events := make([]Event, 0, 8)
	eng := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	stepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()
	executor := defaultStepExecutor{
		engine: eng,
	}

	local, err := prepareExecutorToolCalls(eng, []llm.ToolCall{{
		ID:    "call-1",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"cmd":"pwd"}`),
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := orderAcceptedCalls(local, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = executor.materializeFinalAnswerToolCalls(context.Background(), stepID, accepted)
	if err != nil {
		t.Fatalf("materialize final-answer tool calls: %v", err)
	}
	if err := seedStepLocal(eng, stepID, storedLocalEntry{Role: "reasoning", Text: "local note"}); err != nil {
		t.Fatalf("append local entry: %v", err)
	}
	var published []Event
	for _, event := range events {
		if event.CommittedTranscriptChanged && event.Kind != EventToolCallStarted {
			published = append(published, event)
		}
	}
	if len(published) != 3 || published[0].Kind != EventAssistantMessage ||
		len(published[0].Message.ToolCalls) != 1 || published[0].Message.ToolCalls[0].ID != "call-1" ||
		published[1].Kind != EventToolCallCompleted || published[1].ToolResult == nil ||
		published[1].ToolResult.CallID != "call-1" || published[2].Kind != EventLocalEntryAdded {
		t.Fatalf("expected tool call, completion, then local entry: %+v", published)
	}
}

func TestStepLoopPublishesCommentaryAssistantWithToolCallsBeforeReasoningAndToolResults(t *testing.T) {
	t.Parallel()
	toolCalls := []llm.ToolCall{
		{ID: "call-1", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"pwd"}`)},
		{ID: "call-2", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"pwd"}`)},
		{ID: "call-3", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"command":"pwd"}`)},
	}
	client := &fakeClient{responses: []llm.Response{
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("commentary before tools"), Phase: textutil.Value(llm.MessagePhaseCommentary)},
			ToolCalls: toolCalls,
			Reasoning: []llm.ReasoningEntry{
				{Role: textutil.Value("reasoning"), Text: "local note"},
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		},
	}}
	events := make([]Event, 0, 16)
	eng := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}}), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	activeStepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	if _, err := eng.runStepLoop(context.Background(), activeStepID); err != nil {
		t.Fatalf("run step loop: %v", err)
	}

	committed := committedTranscriptEventsWithEntries(events)
	if len(committed) < 6 {
		t.Fatalf("committed events = %+v, want assistant, reasoning, tool rows, and final assistant", committed)
	}
	assistant := committed[0]
	if assistant.Kind != EventAssistantMessage {
		t.Fatalf("first committed event kind = %s, want %s; events=%+v", assistant.Kind, EventAssistantMessage, committed)
	}
	reasoning := committed[1]
	if len(assistant.Message.ToolCalls) != len(toolCalls) {
		t.Fatalf("assistant tool calls = %+v", assistant.Message.ToolCalls)
	}
	for index, call := range toolCalls {
		if assistant.Message.ToolCalls[index].ID != call.ID || committed[index+2].Kind != EventToolCallCompleted {
			t.Fatalf("expected ordered calls and completions after reasoning: %+v", committed)
		}
	}
	if reasoning.Kind != EventLocalEntryAdded || reasoning.LocalEntry == nil || reasoning.LocalEntry.Role != "reasoning" {
		t.Fatalf("second committed event = %+v, want reasoning local entry after assistant/tool-call rows; events=%+v", reasoning, committed)
	}
}

func TestStepLoopPersistsReasoningProgressAsDetailOnly(t *testing.T) {
	t.Parallel()
	client := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Phase:   textutil.Value(llm.MessagePhaseFinal),
			Content: textutil.Value("done"),
		},
		Reasoning: []llm.ReasoningEntry{{
			Role: textutil.Value("reasoning"),
			Text: "**Reviewing test flow for mode transitions**",
		}},
		Usage: llm.Usage{WindowTokens: 200000},
	}}}
	events := make([]Event, 0, 8)
	eng := mustNewTestEngine(t, mustCreateFileTestSession(t), client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID:      toolspec.ToolExecCommand,
		Handler: fakeTool{name: toolspec.ToolExecCommand},
	}), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	activeStepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	if _, err := eng.runStepLoop(context.Background(), activeStepID); err != nil {
		t.Fatalf("run step loop: %v", err)
	}

	for _, evt := range committedTranscriptEventsWithEntries(events) {
		if evt.Kind != EventLocalEntryAdded || evt.LocalEntry == nil || evt.LocalEntry.Role != "reasoning" {
			continue
		}
		facts := TranscriptCommittedRowFactsFromEvent(evt)
		if len(facts) != 1 ||
			facts[0].Visibility != transcript.EntryVisibilityDetail ||
			facts[0].Integrity != transcript.RowIntegrityValid {
			t.Fatalf("reasoning progress facts = %+v, want one valid detail-only row", facts)
		}
		rows := mustNewestTranscriptFacts(t, eng)
		for _, row := range rows {
			if row.Kind == TranscriptCommittedRowFactReasoningTrace && row.ReasoningTrace != nil {
				if row.Visibility != transcript.EntryVisibilityDetail ||
					row.Integrity != transcript.RowIntegrityValid {
					t.Fatalf("hydrated reasoning row = %+v, want valid detail-only row", row)
				}
				return
			}
		}
		t.Fatalf("hydration rows = %+v, want persisted reasoning row", rows)
	}
	t.Fatal("reasoning progress was not committed")
}

func TestTranscriptHydrationSurvivesCommittedMessageWithoutProviderItems(t *testing.T) {
	t.Parallel()
	const (
		beforeStepID = "11111111-1111-4111-8111-111111111111"
		emptyStepID  = "22222222-2222-4222-8222-222222222222"
		afterStepID  = "33333333-3333-4333-8333-333333333333"
	)
	store := mustCreateFileTestSession(t)
	if _, _, err := appendTestEvent(t, store, beforeStepID, llm.Message{
		Role:    llm.RoleUser,
		Content: textutil.Value("before"),
	}); err != nil {
		t.Fatalf("append message before provider-empty assistant: %v", err)
	}
	if _, _, err := appendTestEvent(t, store, emptyStepID, llm.Message{
		Role:  llm.RoleAssistant,
		Phase: textutil.Value(llm.MessagePhaseFinal),
	}); err != nil {
		t.Fatalf("append provider-empty assistant message: %v", err)
	}
	if _, _, err := appendTestEvent(t, store, afterStepID, llm.Message{
		Role:    llm.RoleUser,
		Content: textutil.Value("after"),
	}); err != nil {
		t.Fatalf("append message after provider-empty assistant: %v", err)
	}

	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-5"})
	rows := mustNewestTranscriptFacts(t, eng)
	if len(rows) != 2 {
		t.Fatalf("hydrated rows = %+v, want only messages surrounding provider-empty assistant", rows)
	}
	if rows[0].StepID == nil ||
		*rows[0].StepID != beforeStepID ||
		rows[0].User == nil ||
		rows[0].User.Text != "before" {
		t.Fatalf("hydrated row before provider-empty assistant = %+v", rows[0])
	}
	if rows[1].StepID == nil ||
		*rows[1].StepID != afterStepID ||
		rows[1].User == nil ||
		rows[1].User.Text != "after" {
		t.Fatalf("hydrated row after provider-empty assistant = %+v", rows[1])
	}
}

func TestHistoryReplacementPublishesCompactionPreservedUserMessageBeforeLocalEntry(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	events := make([]Event, 0, 4)
	eng := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(evt Event) { events = append(events, evt) },
	})
	compactionStepID, restoreStep := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer restoreStep()

	carryover := llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionPreservedUserMessage), Content: textutil.Value("keep the active requirement")}
	receipt, err := replaceTestPreparedHistory(eng, compactionStepID, "local", compactionModeManual, preparedCompactionHistory{items: llm.ItemsFromMessages([]llm.Message{
		{Role: llm.RoleUser, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value("summary")},
		carryover,
	})})
	if err != nil || !receipt.Committed {
		t.Fatalf("replace history receipt=%+v error=%v", receipt, err)
	}
	if err := seedStepLocal(eng, compactionStepID, storedLocalEntry{Role: "compaction_summary", Text: "summary"}); err != nil {
		t.Fatalf("append local entry: %v", err)
	}

	if len(events) != 4 {
		t.Fatalf("event count = %d, want 4 events=%+v", len(events), events)
	}
	if events[0].LocalEntry == nil || events[0].LocalEntry.Role != string(transcript.EntryRoleCompactionSummary) ||
		events[1].LocalEntry == nil || events[1].LocalEntry.Role != string(transcript.EntryRoleCompactionPreservedUserMessage) {
		t.Fatalf("expected summary then preserved user message: %+v", events)
	}
	if events[2].Kind != EventConversationUpdated || events[2].CommittedTranscriptChanged {
		t.Fatalf("third event = %+v, want replacement conversation update", events[2])
	}
	if events[3].Kind != EventLocalEntryAdded {
		t.Fatalf("fourth event kind = %s, want %s; events=%+v", events[3].Kind, EventLocalEntryAdded, events)
	}
}
