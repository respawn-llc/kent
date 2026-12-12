package metadata

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"core/shared/serverapi"
)

func TestPromptHistoryRecordsAndListsByInsertionSequence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, cfg, binding := newMetadataTestStore(t)
	sessionID := createMetadataTestSession(t, store, cfg, binding).Meta().SessionID
	now := time.UnixMilli(123).UTC()

	err := store.RecordPromptHistoryEntry(ctx, PromptHistoryEntry{
		SessionID: sessionID,
		Text:      "first",
		CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("record first: %v", err)
	}
	err = store.RecordPromptHistoryEntry(ctx, PromptHistoryEntry{
		SessionID: sessionID,
		Text:      "second",
		CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("record second: %v", err)
	}
	history, err := store.ReadPromptHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("read prompt history: %v", err)
	}
	if !reflect.DeepEqual(history, []string{"first", "second"}) {
		t.Fatalf("history = %+v", history)
	}
}

func TestPromptHistoryReadsNewestRecordedTailWithoutPruningPersistence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, cfg, binding := newMetadataTestStore(t)
	sessionID := createMetadataTestSession(t, store, cfg, binding).Meta().SessionID
	entryCount := serverapi.SessionPromptHistoryMaxEntries + 2
	entries := make([]PromptHistoryEntry, 0, entryCount)

	for index := range entryCount {
		entry := PromptHistoryEntry{
			SessionID: sessionID,
			Text:      fmt.Sprintf("prompt-%03d", index),
			CreatedAt: time.UnixMilli(int64(entryCount - index)).UTC(),
		}
		entries = append(entries, entry)
		if err := store.RecordPromptHistoryEntry(ctx, entry); err != nil {
			t.Fatalf("record prompt %d: %v", index, err)
		}
	}

	history, err := store.ReadPromptHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("read prompt history: %v", err)
	}
	if got, want := len(history), serverapi.SessionPromptHistoryMaxEntries; got != want {
		t.Fatalf("history length = %d, want %d", got, want)
	}
	for retainedIndex, text := range history {
		recordingIndex := retainedIndex + entryCount - serverapi.SessionPromptHistoryMaxEntries
		if want := entries[recordingIndex].Text; text != want {
			t.Fatalf("history[%d] = %q, want %q", retainedIndex, text, want)
		}
	}

	var persistedCount int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM session_prompt_history_entries WHERE session_id = ?`, sessionID).Scan(&persistedCount); err != nil {
		t.Fatalf("count persisted prompts: %v", err)
	}
	if persistedCount != entryCount {
		t.Fatalf("persisted count = %d, want %d", persistedCount, entryCount)
	}

	if err := store.RecordPromptHistoryEntry(ctx, entries[0]); err != nil {
		t.Fatalf("repeat omitted oldest prompt: %v", err)
	}
	history, err = store.ReadPromptHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("read history after repeat: %v", err)
	}
	want := make([]string, 0, serverapi.SessionPromptHistoryMaxEntries)
	for _, entry := range entries[entryCount-serverapi.SessionPromptHistoryMaxEntries+1:] {
		want = append(want, entry.Text)
	}
	want = append(want, entries[0].Text)
	if !reflect.DeepEqual(history, want) {
		t.Fatalf("history after repeat = %q, want %q", history, want)
	}
}

func TestPromptHistoryRepeatedExplicitInvocationAppendsDistinctRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, cfg, binding := newMetadataTestStore(t)
	sessionID := createMetadataTestSession(t, store, cfg, binding).Meta().SessionID
	entry := PromptHistoryEntry{
		SessionID: sessionID,
		Text:      "/status",
	}

	if err := store.RecordPromptHistoryEntry(ctx, entry); err != nil {
		t.Fatalf("record initial: %v", err)
	}
	if err := store.RecordPromptHistoryEntry(ctx, entry); err != nil {
		t.Fatalf("record repeated invocation: %v", err)
	}
	history, err := store.ReadPromptHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("read repeated invocations: %v", err)
	}
	if !reflect.DeepEqual(history, []string{entry.Text, entry.Text}) {
		t.Fatalf("history = %q, want two identical invocations", history)
	}
}

func TestPromptHistoryPersistsExactTextAndSessionScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, cfg, binding, reopen := newReopenableMetadataTestStore(t)
	sessionID := createMetadataTestSession(t, store, cfg, binding).Meta().SessionID
	otherSessionID := createMetadataTestSession(t, store, cfg, binding).Meta().SessionID
	text := " \tqueued text\r\n  café 👋\n "
	createdAt := time.UnixMilli(123).UTC()

	err := store.RecordPromptHistoryEntry(ctx, PromptHistoryEntry{
		SessionID: sessionID,
		Text:      text,
		CreatedAt: createdAt,
	})
	if err != nil {
		t.Fatalf("record queued: %v", err)
	}
	if err := store.RecordPromptHistoryEntry(ctx, PromptHistoryEntry{
		SessionID: otherSessionID,
		Text:      "other session",
	}); err != nil {
		t.Fatalf("record other session: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	store = reopen()

	history, err := store.ReadPromptHistory(ctx, sessionID)
	if err != nil {
		t.Fatalf("read prompt history: %v", err)
	}
	if !reflect.DeepEqual(history, []string{text}) {
		t.Fatalf("history = %+v", history)
	}
	otherHistory, err := store.ReadPromptHistory(ctx, otherSessionID)
	if err != nil {
		t.Fatalf("read other session history: %v", err)
	}
	if !reflect.DeepEqual(otherHistory, []string{"other session"}) {
		t.Fatalf("other session history = %q", otherHistory)
	}
	var persistedCreatedAt int64
	if err := store.db.QueryRowContext(ctx, `SELECT created_at_unix_ms FROM session_prompt_history_entries WHERE session_id = ?`, sessionID).Scan(&persistedCreatedAt); err != nil {
		t.Fatalf("read persisted timestamp: %v", err)
	}
	if persistedCreatedAt != createdAt.UnixMilli() {
		t.Fatalf("persisted timestamp = %d, want %d", persistedCreatedAt, createdAt.UnixMilli())
	}
}
