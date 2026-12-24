package runtime

import (
	"encoding/json"
	"testing"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestResultGroupToolCompletionLocatorsMatchLiveDeliveryAndReopen(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	events := make([]Event, 0, 16)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	calls := []llm.ToolCall{
		{ID: "call-1", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{}`)},
		{ID: "call-2", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{}`)},
	}
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}); err != nil {
		t.Fatalf("append assistant tool calls: %v", err)
	}
	for _, call := range calls {
		recordResultGroupTestCallStart(t, engine, activeStepID, call)
	}
	collector := testResultGroupCollector(t, "call-1", "call-2")
	results := []tools.Result{
		{CallID: "call-2", Name: toolspec.ToolExecCommand, Output: json.RawMessage(`{"output":"two"}`)},
		{CallID: "call-1", Name: toolspec.ToolExecCommand, Output: json.RawMessage(`{"output":"one"}`)},
	}
	before := len(events)
	for _, result := range results {
		var outcome *resultGroupReportOutcome
		if err := engine.steer(activeStepID, steerResultGroupReportIntent(collector, result.CallID, resultGroupUnit{result: result}, &outcome)); err != nil {
			t.Fatalf("report result %s: %v", result.CallID, err)
		}
	}
	if err := engine.steer(activeStepID, steering.ResultGroupFlush[*outputReducer](collector)); err != nil {
		t.Fatalf("flush tool results: %v", err)
	}
	liveLocators := make(map[string]transcript.CommittedRowLocator, len(results))
	liveToolRows := make(map[string]int, len(results))
	for _, event := range events[before:] {
		for _, fact := range TranscriptCommittedRowFactsFromEvent(event) {
			if fact.Tool != nil {
				callID := string(fact.Tool.ToolCallID)
				liveToolRows[callID]++
				liveLocators[callID] = fact.Locator
			}
		}
	}
	for _, result := range results {
		if got, want := liveToolRows[string(result.CallID)], 1; got != want {
			t.Fatalf("live tool row count for %s = %d, want %d", result.CallID, got, want)
		}
	}

	page := mustEngineNewestSegmentPage(t, engine)
	pageFacts := TranscriptCommittedRowFactsFromSnapshot(page.Snapshot)
	assertToolFactsFollowLocatorOrder(t, pageFacts, "page")
	hydrationFacts := mustNewestTranscriptFacts(t, engine)
	assertToolFactsFollowLocatorOrder(t, hydrationFacts, "hydration")
	for _, callID := range []string{"call-1", "call-2"} {
		pageFact := findToolFact(t, pageFacts, callID)
		liveLocator, ok := liveLocators[callID]
		if !ok {
			t.Fatalf("live locator for %s is absent", callID)
		}
		if pageFact.Locator != liveLocator {
			t.Fatalf("tool %s page locator = %+v, live locator = %+v", callID, pageFact.Locator, liveLocator)
		}
	}

	restoreStep()
	if err := engine.Close(); err != nil {
		t.Fatalf("close engine: %v", err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	reopenedFacts := TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, reopened).Snapshot)
	assertToolFactsFollowLocatorOrder(t, reopenedFacts, "reopened page")
	assertToolFactsFollowLocatorOrder(t, mustNewestTranscriptFacts(t, reopened), "reopened hydration")
	for _, callID := range []string{"call-1", "call-2"} {
		if got := findToolFact(t, reopenedFacts, callID).Locator; got != liveLocators[callID] {
			t.Fatalf("reopened tool %s locator = %+v, live locator = %+v", callID, got, liveLocators[callID])
		}
	}
}

func TestQuestionAnswererSurvivesV1HydrationAndTranscriptPages(t *testing.T) {
	t.Parallel()
	answerer, err := runtimeids.ParseSessionID("bf18c402-c6d0-4f32-8e0d-01e34cbfc273")
	if err != nil {
		t.Fatal(err)
	}
	store := mustCreateFileTestSession(t)
	var events []Event
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	const callID = "call-question"
	call := llm.ToolCall{
		ID:    callID,
		Name:  string(toolspec.ToolAskQuestion),
		Input: json.RawMessage(`{"question":"Choose","suggestions":["option"]}`),
	}
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}); err != nil {
		t.Fatalf("append Question tool call: %v", err)
	}
	recordResultGroupTestCallStart(t, engine, activeStepID, call)
	result := tools.Result{
		CallID:              callID,
		Name:                toolspec.ToolAskQuestion,
		Output:              json.RawMessage(`"Agent answered"`),
		AnsweredBySessionID: &answerer,
	}
	before := len(events)
	if err := reportAndFlushSingleResult(t, engine, activeStepID, call, result); err != nil {
		t.Fatalf("persist Question completion: %v", err)
	}
	var liveFacts []TranscriptCommittedRowFact
	for _, event := range events[before:] {
		liveFacts = append(liveFacts, TranscriptCommittedRowFactsFromEvent(event)...)
	}
	assertQuestionAnswererToolFact(t, findToolFact(t, liveFacts, callID), answerer)

	assertQuestionAnswererToolFact(
		t,
		findToolFact(t, TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, engine).Snapshot), callID),
		answerer,
	)
	assertQuestionAnswererToolFact(
		t,
		findToolFact(t, mustNewestTranscriptFacts(t, engine), callID),
		answerer,
	)

	restoreStep()
	if err := engine.Close(); err != nil {
		t.Fatalf("close engine: %v", err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	assertQuestionAnswererToolFact(
		t,
		findToolFact(t, TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, reopened).Snapshot), callID),
		answerer,
	)
	assertQuestionAnswererToolFact(
		t,
		findToolFact(t, mustNewestTranscriptFacts(t, reopened), callID),
		answerer,
	)
}

func assertQuestionAnswererToolFact(
	t *testing.T,
	fact TranscriptCommittedRowFact,
	answerer runtimeids.SessionID,
) {
	t.Helper()
	if fact.Tool == nil ||
		fact.Tool.AnsweredBySessionID == nil ||
		*fact.Tool.AnsweredBySessionID != answerer ||
		fact.Tool.QuestionAnswer != nil {
		t.Fatalf("Question ToolRow fact = %#v, want answerer %s and no structured answer", fact.Tool, answerer)
	}
}

func assertToolFactsFollowLocatorOrder(t *testing.T, facts []TranscriptCommittedRowFact, source string) {
	t.Helper()
	var previous *TranscriptCommittedRowFact
	for index := range facts {
		if facts[index].Tool == nil {
			continue
		}
		if previous != nil && facts[index].Locator.EventSequence < previous.Locator.EventSequence {
			t.Fatalf("%s tool facts regress by locator: previous=%+v current=%+v", source, previous.Locator, facts[index].Locator)
		}
		previous = &facts[index]
	}
}

func findToolFact(t *testing.T, facts []TranscriptCommittedRowFact, callID string) TranscriptCommittedRowFact {
	t.Helper()
	for _, fact := range facts {
		if fact.Tool != nil && fact.Tool.ToolCallID == runtimeids.ToolCallID(callID) {
			return fact
		}
	}
	t.Fatalf("tool fact %s is absent: %+v", callID, facts)
	return TranscriptCommittedRowFact{}
}
