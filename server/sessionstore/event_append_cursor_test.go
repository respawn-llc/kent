package session

import (
	"os"
	"testing"
)

func TestAppendEventWithEndByteCursorRetainsPositionWhenObserverFailsAfterCommit(t *testing.T) {
	observer := &recordingPersistenceObserver{}
	store, err := Create(
		t.TempDir(),
		"workspace",
		t.TempDir(),
		testSessionCategory,
		WithPersistenceObserver(observer),
		WithPersistedSessionResolver(observer),
	)
	if err != nil {
		t.Fatalf("create observed store: %v", err)
	}
	eventLog := mustMaterializeSessionTestEventLog(t, store)
	observer.err = os.ErrPermission
	appended, err := eventLog.AppendRecordWithEndByteCursor(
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
	if _, _, err := eventLog.AppendRecord(
		stringPointer("step-2"),
		sessionTestMessage(MessageRoleUser, "later mutation"),
	); err != nil {
		t.Fatalf("append after committed observer failure: %v", err)
	}
}
