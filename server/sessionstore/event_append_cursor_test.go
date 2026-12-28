package session

import (
	"os"
	"testing"
)

func TestReleasedTranscriptWriterRevokesCopies(t *testing.T) {
	log := mustMaterializeSessionTestEventLog(t, newSessionTestStore(t))
	writer := log.BorrowTranscriptWriter()
	retained := writer
	writer.Release()
	message := sessionTestMessage(MessageRoleUser, "input")
	if _, receipt, err := retained.AppendRecord(nil, message); err == nil || receipt.Committed {
		t.Fatalf("released writer append: receipt=%v, err=%v", receipt, err)
	}
	next := log.BorrowTranscriptWriter()
	defer next.Release()
	if _, receipt, err := next.AppendRecord(nil, message); err != nil || !receipt.Committed {
		t.Fatalf("new writer append: receipt=%v, err=%v", receipt, err)
	}
}

func TestAppendEventWithEndByteCursorRetainsPositionWhenObserverFailsAfterCommit(t *testing.T) {
	observer := &recordingPersistenceObserver{}
	store, err := Create(
		t.TempDir(),
		"workspace",
		t.TempDir(),
		testSessionCategory,
		WithPersistenceObserver(observer),
		WithPersistedSessionResolver(observer),
		WithAppendStateResolver(observer.resolveAppendState),
	)
	if err != nil {
		t.Fatalf("create observed store: %v", err)
	}
	eventLog := mustMaterializeSessionTestEventLog(t, store)
	observer.err = os.ErrPermission
	appended, err := eventLog.BorrowTranscriptWriter().AppendRecordWithEndByteCursor(
		stringPointer("step-1"),
		sessionTestMessage(MessageRoleUser, "committed despite observer failure"),
	)
	if err == nil {
		t.Fatal("positioned append did not surface observer failure")
	}
	if !appended.Committed || appended.EndByteCursor == nil || *appended.EndByteCursor <= 0 {
		t.Fatalf("positioned append = %#v, want committed event with retained cursor", appended)
	}
	window, readErr := eventLog.ReadSegmentBackward(*appended.EndByteCursor, nil)
	if readErr != nil {
		t.Fatalf("read committed event after observer failure: %v", readErr)
	}
	if len(window.Records) != 1 || window.Records[0].Seq() != appended.Record.Seq() {
		t.Fatalf("records after observer failure = %#v, want committed event %d", window.Records, appended.Record.Seq())
	}
	observer.err = nil
	if _, _, err := eventLog.BorrowTranscriptWriter().AppendRecord(
		stringPointer("step-2"),
		sessionTestMessage(MessageRoleUser, "later mutation"),
	); err != nil {
		t.Fatalf("append after committed observer failure: %v", err)
	}
}
