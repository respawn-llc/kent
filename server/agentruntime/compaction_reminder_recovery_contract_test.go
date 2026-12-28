package runtime

import (
	"context"
	"errors"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

func TestCompactionSoonReminderRemainsSingleShotAcrossAdmissionToggle(t *testing.T) {
	t.Parallel()
	gate := sessiontest.NewPersistenceGate(runtimeTestSessionPersistence)
	store := mustCreateFileTestSessionAt(t, t.TempDir(), session.WithPersistenceObserver(gate))
	var events []Event
	engine := newReminderRecoveryEngine(t, store, &fakeClient{}, func(event Event) {
		events = append(events, event)
	})
	seedReminderUsage(t, engine)

	engine.SetAutoCompactionEnabled(t.Context(), false)
	if err := engine.maybeAppendCompactionReminder("disabled"); err != nil {
		t.Fatalf("append disabled reminder: %v", err)
	}
	engine.SetAutoCompactionEnabled(t.Context(), true)
	sequence := store.Meta().LastSequence
	sawAppend := false
	gate.FailWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		if snapshot.Meta.LastSequence != sequence+1 {
			return false
		}
		if sawAppend {
			return true
		}
		sawAppend = true
		return false
	}, errors.New("reminder attempted a second metadata commit"))
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return engine.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("append enabled reminder: %v", err)
	}
	if err := engine.maybeAppendCompactionReminder("duplicate"); err != nil {
		t.Fatalf("append duplicate reminder: %v", err)
	}

	if reminders := typedReminderEvents(events); reminders != 1 {
		t.Fatalf("typed reminder events = %d, want one; events=%+v", reminders, events)
	}
	if reminders := boundedReminderRecords(t, store); reminders != 1 {
		t.Fatalf("bounded reminder records = %d, want one", reminders)
	}
}

func TestReopenPreservesCompactionSoonReminderAdmission(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	engine := newReminderRecoveryEngine(t, store, &fakeClient{}, nil)
	seedReminderUsage(t, engine)
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return engine.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("append reminder: %v", err)
	}

	reopenedStore := mustOpenFileTestSession(t, store.Dir())
	reopened := newReminderRecoveryEngine(t, reopenedStore, &fakeClient{}, nil)
	seedReminderUsage(t, reopened)
	if err := withActiveTestRun(t, reopened, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return reopened.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("append reopened reminder: %v", err)
	}
	if reminders := boundedReminderRecords(t, reopenedStore); reminders != 1 {
		t.Fatalf("reopened bounded reminder records = %d, want one", reminders)
	}
}

func TestForkBeforeReminderDoesNotInheritReminderAdmission(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	engine := newReminderRecoveryEngine(t, store, &fakeClient{}, nil)
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist fork anchor: %v", err)
	}
	anchor := boundedLatestUserSequence(t, store)
	seedReminderUsage(t, engine)
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return engine.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("append parent reminder: %v", err)
	}

	forkedStore, _, err := session.ForkAtUserMessage(
		mustMaterializeTestEventLog(t, store),
		anchor,
		"fork",
		sessioncontract.SessionCategoryMain, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true})

	if err != nil {
		t.Fatalf("fork before reminder: %v", err)
	}
	if reminders := boundedReminderRecords(t, forkedStore); reminders != 0 {
		t.Fatalf("fork before reminder inherited %d reminder records", reminders)
	}
	forked := newReminderRecoveryEngine(t, forkedStore, &fakeClient{}, nil)
	seedReminderUsage(t, forked)
	if err := withActiveTestRun(t, forked, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return forked.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("append reminder in fork: %v", err)
	}
	if reminders := boundedReminderRecords(t, forkedStore); reminders != 1 {
		t.Fatalf("forked reminder records = %d, want one fresh reminder", reminders)
	}
}

func TestForkAfterReminderPreservesReminderAdmission(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	engine := newReminderRecoveryEngine(t, store, &fakeClient{}, nil)
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("before")}); err != nil {
		t.Fatalf("persist seed: %v", err)
	}
	seedReminderUsage(t, engine)
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return engine.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("append reminder: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("after")}); err != nil {
		t.Fatalf("persist fork anchor: %v", err)
	}

	forkedStore, _, err := session.ForkAtUserMessage(
		mustMaterializeTestEventLog(t, store),
		boundedLatestUserSequence(t, store),
		"fork",
		sessioncontract.SessionCategoryMain, session.ForkThinking{Desired: "medium", PreserveNativeUpdates: true})

	if err != nil {
		t.Fatalf("fork after reminder: %v", err)
	}
	forked := newReminderRecoveryEngine(t, forkedStore, &fakeClient{}, nil)
	seedReminderUsage(t, forked)
	if err := withActiveTestRun(t, forked, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		return forked.maybeAppendCompactionReminder(stepID)
	}); err != nil {
		t.Fatalf("check reminder in fork: %v", err)
	}
	if reminders := boundedReminderRecords(t, forkedStore); reminders != 1 {
		t.Fatalf("forked bounded reminder records = %d, want one", reminders)
	}
}

func newReminderRecoveryEngine(t *testing.T, store *session.Store, client llm.Client, onEvent func(Event)) *Engine {
	t.Helper()
	return mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model:                 "gpt-6-sol",
		ContextWindowTokens:   2_000,
		AutoCompactTokenLimit: 1_000,
		CompactionMode:        "local",
		OnEvent:               onEvent,
	})
}

func seedReminderUsage(t *testing.T, engine *Engine) {
	t.Helper()
	engine.setLastUsage(llm.Usage{InputTokens: textutil.Value(890), WindowTokens: 2_000, ContextUsage: &llm.ContextUsage{Tokens: 890, MeasurementPoint: llm.ContextMeasurementInput}})
}

func typedReminderEvents(events []Event) int {
	count := 0
	for _, event := range events {
		if event.Kind == EventConversationUpdated &&
			event.Message.MessageType != nil &&
			*event.Message.MessageType == llm.MessageTypeCompactionSoonReminder {
			count++
		}
	}
	return count
}

func boundedReminderRecords(t *testing.T, store *session.Store) int {
	t.Helper()
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded reminder records: %v", err)
	}
	count := 0
	for _, record := range window.Records {
		message, ok := mustSessionEventPayload(record).(session.MessageRecord)
		if ok && message.MessageType != nil && *message.MessageType == session.MessageTypeCompactionSoonReminder {
			count++
		}
	}
	return count
}

func boundedLatestUserSequence(t *testing.T, store *session.Store) int64 {
	t.Helper()
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded fork records: %v", err)
	}
	for index := len(window.Records) - 1; index >= 0; index-- {
		record := window.Records[index]
		message, ok := mustSessionEventPayload(record).(session.MessageRecord)
		if ok && message.Role == session.MessageRoleUser {
			return record.Seq()
		}
	}
	t.Fatal("bounded fork records contain no user message")
	return 0
}
