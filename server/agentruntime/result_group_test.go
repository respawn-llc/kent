package runtime

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"sync"
	"testing"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/toolspec"
)

type callbackPersistenceObserver struct {
	delegate   session.PersistenceObserver
	reconciler session.EventLogReconciliationObserver

	mu       sync.Mutex
	callback func()
}

func newCallbackPersistenceObserver(
	delegate session.PersistenceObserver,
) *callbackPersistenceObserver {
	reconciler, _ := delegate.(session.EventLogReconciliationObserver)
	return &callbackPersistenceObserver{
		delegate:   delegate,
		reconciler: reconciler,
	}
}

func (o *callbackPersistenceObserver) Arm(callback func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.callback != nil {
		panic("callback persistence observer is already armed")
	}
	o.callback = callback
}

func (o *callbackPersistenceObserver) ObservePersistedStore(
	ctx context.Context,
	snapshot session.PersistedStoreSnapshot,
) (session.CommitReceipt, error) {
	receipt, err := o.delegate.ObservePersistedStore(ctx, snapshot)
	if err != nil {
		return receipt, err
	}
	o.mu.Lock()
	callback := o.callback
	o.callback = nil
	o.mu.Unlock()
	if callback != nil {
		callback()
	}
	return receipt, nil
}

func (o *callbackPersistenceObserver) ObserveEventLogReconciliation(
	ctx context.Context,
	reconciliation session.PersistedEventLogReconciliation,
) error {
	if o.reconciler == nil {
		return nil
	}
	return o.reconciler.ObserveEventLogReconciliation(ctx, reconciliation)
}

func prepareSimpleResultGroupCall(
	t *testing.T,
	engine *Engine,
	stepID string,
	callID string,
) {
	t.Helper()
	stepID = runtimeTestStepID(stepID)
	call, err := normalizeToolCallForTranscriptChecked(llm.ToolCall{
		ID:    runtimeids.ToolCallID(callID),
		Name:  string(toolspec.ToolExecCommand),
		Input: []byte(`{"cmd":"true"}`),
	}, engine.transcriptWorkingDir(), nil)
	if err != nil {
		t.Fatalf("normalize result group call %s: %v", callID, err)
	}
	if err := seedMessages(engine, &stepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}); err != nil {
		t.Fatalf("persist result group call %s: %v", callID, err)
	}
	recordResultGroupTestCallStart(t, engine, stepID, call)
}

func recordResultGroupTestCallStart(t *testing.T, engine *Engine, stepID string, call llm.ToolCall) {
	t.Helper()
	if _, err := engine.transcriptRuntimeState().RecordLiveToolStart(stepID, call); err != nil {
		t.Fatalf("record live result group call %s: %v", call.ID, err)
	}
}

func reportAndFlushSingleResult(t *testing.T, engine *Engine, stepID string, call llm.ToolCall, result tools.Result) error {
	t.Helper()
	collector, err := newResultGroupCollector([]resultGroupCallIdentity{resultGroupIdentityFromToolCall(call)})
	if err != nil {
		t.Fatalf("new result group for %s: %v", call.ID, err)
	}
	return reportAndFlushResult(engine, stepID, collector, resultGroupUnit{result: result})
}

func reportAndFlushSimpleResultGroup(
	engine *Engine,
	stepID string,
	collector *resultGroupCollector,
	callID string,
) error {
	return reportAndFlushResult(engine, runtimeTestStepID(stepID), collector, testResultGroupUnit(callID))
}

func reportAndFlushResult(engine *Engine, stepID string, collector *resultGroupCollector, unit resultGroupUnit) error {
	var outcome *resultGroupReportOutcome
	return engine.steer(stepID, steerResultGroupReportIntent(
		collector,
		unit.result.CallID,
		unit,
		&outcome,
	), steering.ResultGroupFlush[*outputReducer](collector),
	)
}

func testResultGroupCollector(t *testing.T, callIDs ...string) *resultGroupCollector {
	t.Helper()
	roster := make([]resultGroupCallIdentity, len(callIDs))
	for index, callID := range callIDs {
		roster[index] = resultGroupCallIdentity{
			CallID:     runtimeids.ToolCallID(callID),
			Name:       toolspec.ToolExecCommand,
			OutputKind: session.ToolOutputKindFunction,
		}
	}
	collector, err := newResultGroupCollector(roster)
	if err != nil {
		t.Fatalf("new result group collector: %v", err)
	}
	return collector
}

func testResultGroupUnit(callID string) resultGroupUnit {
	return resultGroupUnit{
		result: tools.Result{
			CallID: runtimeids.ToolCallID(callID),
			Name:   toolspec.ToolExecCommand,
			Output: []byte(`{"ok":true}`),
		},
	}
}

func countHydratedToolRows(rows []TranscriptCommittedRowFact, callID string) int {
	count := 0
	for _, row := range rows {
		if row.Kind == TranscriptCommittedRowFactTool &&
			row.Tool != nil &&
			row.Tool.ToolCallID == runtimeids.ToolCallID(callID) {
			count++
		}
	}
	return count
}

func TestResultGroupCollectorEarlierEmptySlotBlocksReadyLaterResult(t *testing.T) {
	collector := testResultGroupCollector(t, "first", "second")
	if _, err := collector.report("second", testResultGroupUnit("second")); err != nil {
		t.Fatalf("report second result: %v", err)
	}

	if ready := collector.readyPrefix(); len(ready) != 0 {
		t.Fatalf("ready prefix = %+v, want empty", ready)
	}
}

func TestResultGroupCollectorReleasesContiguousReadyPrefix(t *testing.T) {
	collector := testResultGroupCollector(t, "first", "second", "third")
	if _, err := collector.report("first", testResultGroupUnit("first")); err != nil {
		t.Fatalf("report first result: %v", err)
	}
	if _, err := collector.report("second", testResultGroupUnit("second")); err != nil {
		t.Fatalf("report second result: %v", err)
	}

	ready := collector.readyPrefix()
	if len(ready) != 2 ||
		ready[0].result.CallID != "first" ||
		ready[1].result.CallID != "second" {
		t.Fatalf("ready prefix = %+v, want first and second", ready)
	}
}

func TestResultGroupCollectorCursorAdvanceStartsNextPrefix(t *testing.T) {
	collector := testResultGroupCollector(t, "first", "second", "third")
	for _, callID := range []string{"first", "second", "third"} {
		if _, err := collector.report(runtimeids.ToolCallID(callID), testResultGroupUnit(callID)); err != nil {
			t.Fatalf("report %s result: %v", callID, err)
		}
	}
	if err := collector.advanceReadyPrefix(2); err != nil {
		t.Fatalf("advance ready prefix: %v", err)
	}

	ready := collector.readyPrefix()
	if len(ready) != 1 || ready[0].result.CallID != "third" {
		t.Fatalf("ready prefix after advance = %+v, want third", ready)
	}
}

func TestResultGroupCollectorRejectsDuplicateReport(t *testing.T) {
	collector := testResultGroupCollector(t, "first")
	if _, err := collector.report("first", testResultGroupUnit("first")); err != nil {
		t.Fatalf("report first result: %v", err)
	}

	if _, err := collector.report("first", testResultGroupUnit("first")); err == nil {
		t.Fatal("duplicate report succeeded")
	}
}

func TestResultGroupCollectorRejectsEmptySlotAtClose(t *testing.T) {
	collector := testResultGroupCollector(t, "first", "second")
	if _, err := collector.report("first", testResultGroupUnit("first")); err != nil {
		t.Fatalf("report first result: %v", err)
	}

	if err := collector.requireCompleteForClose(); err == nil {
		t.Fatal("close accepted an empty result slot")
	}
}

func TestResultGroupCollectorFatalAbortKeepsFirstCauseAndIgnoresReports(t *testing.T) {
	collector := testResultGroupCollector(t, "first")
	firstCause := errors.New("first durability failure")
	secondCause := errors.New("second durability failure")
	collector.abort(resultGroupFatal{Committed: false, Cause: firstCause})
	collector.abort(resultGroupFatal{Committed: true, Cause: secondCause})

	outcome, err := collector.report("first", testResultGroupUnit("first"))
	if err != nil {
		t.Fatalf("report after abort: %v", err)
	}
	if outcome == nil || *outcome != resultGroupReportIgnoredAfterAbort {
		t.Fatalf("report outcome = %v, want ignored after abort", outcome)
	}
	fatal := collector.fatalSnapshot()
	if fatal == nil || fatal.Committed || !errors.Is(fatal.Cause, firstCause) {
		t.Fatalf("collector fatal = %+v, want first uncommitted cause", fatal)
	}
	if ready := collector.readyPrefix(); len(ready) != 0 {
		t.Fatalf("aborted collector ready prefix = %+v, want empty", ready)
	}
}

func TestResultGroupCollectorRejectsReportAfterClose(t *testing.T) {
	collector := testResultGroupCollector(t, "first")
	if _, err := collector.report("first", testResultGroupUnit("first")); err != nil {
		t.Fatalf("report first result: %v", err)
	}
	if err := collector.advanceReadyPrefix(1); err != nil {
		t.Fatalf("advance ready prefix: %v", err)
	}
	if err := collector.close(); err != nil {
		t.Fatalf("close collector: %v", err)
	}

	if _, err := collector.report("first", testResultGroupUnit("first")); err == nil {
		t.Fatal("report after close succeeded")
	}
}

func TestResultGroupFlushCommitsOutOfOrderReadyResultsInRosterOrder(t *testing.T) {
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	var events []Event
	engine := mustNewTestEngine(
		t,
		store,
		&fakeClient{},
		tools.NewRegistry(),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	calls := []llm.ToolCall{
		{ID: "first", Name: string(toolspec.ToolExecCommand), Input: []byte(`{"cmd":"one"}`)},
		{ID: "second", Name: string(toolspec.ToolExecCommand), Input: []byte(`{"cmd":"two"}`)},
	}
	normalized := make([]llm.ToolCall, len(calls))
	for index, call := range calls {
		normalizedCall, normalizeErr := normalizeToolCallForTranscriptChecked(
			call,
			engine.transcriptWorkingDir(),
			nil,
		)
		if normalizeErr != nil {
			t.Fatalf("normalize result group call %s: %v", call.ID, normalizeErr)
		}
		normalized[index] = normalizedCall
	}
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: normalized}); err != nil {
		t.Fatalf("persist result group calls: %v", err)
	}
	for _, call := range normalized {
		if _, err := engine.transcriptRuntimeState().RecordLiveToolStart(activeStepID, call); err != nil {
			t.Fatalf("record live tool %s: %v", call.ID, err)
		}
	}
	collector, err := newResultGroupCollector([]resultGroupCallIdentity{
		{CallID: "first", Name: toolspec.ToolExecCommand, OutputKind: session.ToolOutputKindFunction},
		{CallID: "second", Name: toolspec.ToolExecCommand, OutputKind: session.ToolOutputKindFunction},
	})
	if err != nil {
		t.Fatalf("new result group collector: %v", err)
	}
	sequenceBefore := store.Meta().LastSequence
	gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		return snapshot.Meta.LastSequence != sequenceBefore+4
	}, errors.New("ready prefix must commit all four records together"))
	var secondOutcome *resultGroupReportOutcome
	if err := engine.steer(activeStepID, steerResultGroupReportIntent(
		collector,
		"second",
		resultGroupUnit{result: tools.Result{
			CallID: "second",
			Name:   toolspec.ToolExecCommand,
			Output: []byte(`{"second":true}`),
		}},
		&secondOutcome,
	), steering.ResultGroupFlush[*outputReducer](collector),
	); err != nil {
		t.Fatalf("report later result: %v", err)
	}
	if store.Meta().LastSequence != sequenceBefore || collector.cursor != 0 {
		t.Fatalf(
			"blocked prefix sequence=%d before=%d cursor=%d",
			store.Meta().LastSequence,
			sequenceBefore,
			collector.cursor,
		)
	}
	var firstOutcome *resultGroupReportOutcome
	if err := engine.steer(activeStepID, steerResultGroupReportIntent(
		collector,
		"first",
		resultGroupUnit{result: tools.Result{
			CallID: "first",
			Name:   toolspec.ToolExecCommand,
			Output: []byte(`{"first":true}`),
		}},
		&firstOutcome,
	), steering.ResultGroupFlush[*outputReducer](collector),
	); err != nil {
		t.Fatalf("report first result and flush prefix: %v", err)
	}
	if store.Meta().LastSequence != sequenceBefore+4 ||
		collector.cursor != 2 {
		t.Fatalf(
			"committed prefix sequence=%d cursor=%d, want sequence %d and cursor 2",
			store.Meta().LastSequence,
			collector.cursor,
			sequenceBefore+4,
		)
	}
	var completed []string
	for _, event := range events {
		if event.Kind == EventToolCallCompleted && event.ToolResult != nil {
			completed = append(completed, string(event.ToolResult.CallID))
		}
	}
	if len(completed) != 2 || completed[0] != "first" || completed[1] != "second" {
		t.Fatalf("completion event order = %v, want first then second", completed)
	}
}
