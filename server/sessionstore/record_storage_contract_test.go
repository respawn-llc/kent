package session_test

import (
	"errors"
	"testing"

	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/sessioncontract"
)

func eachRecordStorage(t *testing.T, run func(*testing.T, *sessiontest.Persistence)) {
	t.Helper()
	t.Run("file", func(t *testing.T) {
		run(t, sessiontest.NewPersistence())
	})
	t.Run("memory", func(t *testing.T) {
		run(t, sessiontest.NewMemoryPersistence(session.EventLogVersionV2))
	})
}

func createRecordStorageSession(t *testing.T, persistence *sessiontest.Persistence, options ...session.StoreOption) (*session.Store, session.MaterializedEventLog) {
	t.Helper()
	root := t.TempDir()
	store, err := session.Create(root, "workspace", root, sessioncontract.SessionCategoryMain, append(persistence.Options(), options...)...)
	if err != nil {
		t.Fatal(err)
	}
	log, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	return store, log
}

func recordStorageMessage(role session.MessageRole, content string) session.MessageRecord {
	return session.MessageRecord{Role: role, Content: &content}
}

func TestAppendTypedBatchPersistsFirstPromptPreview(t *testing.T) {
	eachRecordStorage(t, func(t *testing.T, persistence *sessiontest.Persistence) {
		store, log := createRecordStorageSession(t, persistence)
		stepID := "s1"
		if _, receipt, err := log.BorrowTranscriptWriter().AppendRecordsAtomic(&stepID, []session.EventRecordPayload{
			recordStorageMessage(session.MessageRoleAssistant, "hello"),
			recordStorageMessage(session.MessageRoleUser, "Atomic preview source\nmore"),
		}); err != nil {
			t.Fatalf("append typed batch: %v", err)
		} else if !receipt.Committed {
			t.Fatal("append typed batch returned an uncommitted receipt")
		}
		if got := store.Meta().FirstPromptPreview; got != "Atomic preview source" {
			t.Fatalf("preview = %q, want %q", got, "Atomic preview source")
		}
	})
}

func TestRejectedModelInputDoesNotPublishRecordsOrOriginalThinking(t *testing.T) {
	eachRecordStorage(t, func(t *testing.T, persistence *sessiontest.Persistence) {
		gate := sessiontest.NewPersistenceGate(persistence)
		store, log := createRecordStorageSession(t, persistence, session.WithPersistenceObserver(gate))
		cause := errors.New("metadata commit rejected")
		gate.FailNext(cause)
		thinking := "medium"
		input := recordStorageMessage(session.MessageRoleUser, "establish conversation")
		if result, err := log.BorrowTranscriptWriter().AppendModelInputRecords(nil, []session.EventRecordPayload{input}, &thinking); !errors.Is(err, cause) || result.Committed {
			t.Fatalf("rejected model input: receipt=%+v err=%v", result.CommitReceipt, err)
		}
		if got := store.Meta().OriginalThinkingEffort; got != nil {
			t.Fatalf("original thinking after rejection = %v, want absent", got)
		}
		if window, err := log.ReadRecentRecords(1); err != nil || len(window.Records) != 0 {
			t.Fatalf("records after rejection = %+v, err=%v", window, err)
		}
		if result, err := log.BorrowTranscriptWriter().AppendModelInputRecords(nil, []session.EventRecordPayload{input}, &thinking); err != nil || !result.Committed {
			t.Fatalf("committed model input: receipt=%+v err=%v", result.CommitReceipt, err)
		}
		opened, err := persistence.Open(store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		if got := opened.Meta().OriginalThinkingEffort; got == nil || *got != thinking {
			t.Fatalf("original thinking after commit = %v, want %s", got, thinking)
		}
		if err := log.ValidateOwner(opened); err == nil {
			t.Fatal("a second handle to the same Session must not own the first handle's capability")
		}
		openedLog, err := opened.MaterializeEventLog()
		if err != nil {
			t.Fatal(err)
		}
		if window, err := openedLog.ReadRecentRecords(1); err != nil || len(window.Records) != 1 || window.Records[0].Seq() != 1 {
			t.Fatalf("reopened committed input = %+v, err=%v", window, err)
		}
	})
}

func TestAppendEventWithEndByteCursorReturnsReadableCommittedPosition(t *testing.T) {
	eachRecordStorage(t, func(t *testing.T, persistence *sessiontest.Persistence) {
		store, log := createRecordStorageSession(t, persistence)
		empty, err := log.ReadSegmentForward(0, nil)
		if err != nil || len(empty.Records) != 0 || empty.StartOffset != empty.EndOffset || !empty.ReachedStart || !empty.ReachedEnd {
			t.Fatalf("header-only forward window: %+v, %v", empty, err)
		}
		stepID := "step-1"
		appended, err := log.BorrowTranscriptWriter().AppendRecordWithEndByteCursor(&stepID, recordStorageMessage(session.MessageRoleUser, "located"))
		if err != nil {
			t.Fatalf("append positioned event: %v", err)
		}
		if !appended.Committed {
			t.Fatal("positioned event was not committed")
		}
		if appended.Record.Seq() <= 0 || appended.EndByteCursor == nil || *appended.EndByteCursor <= 0 {
			t.Fatalf("positioned append = %#v, want positive sequence and end-byte cursor", appended)
		}
		window, err := log.ReadSegmentBackward(*appended.EndByteCursor, nil)
		if err != nil {
			t.Fatalf("read through positioned cursor: %v", err)
		}
		if len(window.Records) != 1 || window.Records[0].Seq() != appended.Record.Seq() {
			t.Fatalf("records at positioned cursor = %#v, want appended event sequence %d", window.Records, appended.Record.Seq())
		}
		if window.EndOffset != *appended.EndByteCursor {
			t.Fatalf("read end offset = %d, want append cursor %d", window.EndOffset, *appended.EndByteCursor)
		}

		// A cursor is portable between independently constructed handles.
		opened, err := persistence.Open(store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		reader, err := opened.MaterializeEventLog()
		if err != nil {
			t.Fatal(err)
		}
		tail, err := reader.ReadSegmentForward(*appended.EndByteCursor, nil)
		if err != nil || !tail.ReachedEnd || len(tail.Records) != 0 || tail.StartOffset != *appended.EndByteCursor {
			t.Fatalf("forward window from committed cursor: window=%+v err=%v", tail, err)
		}
		next, err := log.BorrowTranscriptWriter().AppendRecordWithEndByteCursor(&stepID, recordStorageMessage(session.MessageRoleAssistant, "next"))
		if err != nil || !next.Committed || next.EndByteCursor == nil {
			t.Fatalf("append second positioned event: %+v, %v", next, err)
		}
		end := *next.EndByteCursor
		firstEnd := *appended.EndByteCursor
		matchAll := func(session.EventRecord) bool { return true }
		forward, err := log.ReadSegmentForward(0, matchAll)
		if err != nil || len(forward.Records) != 1 || forward.Records[0].Seq() != appended.Record.Seq() ||
			forward.StartOffset != empty.StartOffset || forward.EndOffset != firstEnd || !forward.ReachedStart || forward.ReachedEnd {
			t.Fatalf("forward excludes the next match: %+v, %v", forward, err)
		}
		backward, err := log.ReadSegmentBackward(end+1, matchAll)
		if err != nil || len(backward.Records) != 1 || backward.Records[0].Seq() != next.Record.Seq() ||
			backward.StartOffset != firstEnd || backward.EndOffset != end || backward.ReachedStart || !backward.ReachedEnd {
			t.Fatalf("backward clamps to end and includes the match: %+v, %v", backward, err)
		}
		for _, count := range []int{0, 1, 2, 3} {
			recent, err := log.ReadRecentRecords(count)
			wantStart := empty.StartOffset
			if count == 1 {
				wantStart = firstEnd
			}
			if err != nil || len(recent.Records) != min(count, 2) || recent.StartOffset != wantStart ||
				recent.EndOffset != end || recent.ReachedStart != (count != 1) || !recent.ReachedEnd {
				t.Fatalf("recent %d: %+v, %v", count, recent, err)
			}
			for i, record := range recent.Records {
				if want := next.Record.Seq() - int64(len(recent.Records)-1-i); record.Seq() != want {
					t.Fatalf("recent %d record %d has sequence %d, want %d", count, i, record.Seq(), want)
				}
			}
		}
		for _, invalid := range []int64{empty.StartOffset - 1, firstEnd - 1} {
			if _, err := log.ReadSegmentBackward(invalid, nil); err == nil {
				t.Fatalf("invalid backward cursor %d succeeded", invalid)
			}
			if _, err := log.ReadSegmentForward(invalid, nil); err == nil {
				t.Fatalf("invalid forward cursor %d succeeded", invalid)
			}
		}
	})
}

func TestCompactionReplacementPersistsFreshContractBoundary(t *testing.T) {
	eachRecordStorage(t, func(t *testing.T, persistence *sessiontest.Persistence) {
		store, log := createRecordStorageSession(t, persistence)
		toolPreambles := true
		if err := store.MarkModelDispatchLocked(session.LockedContract{
			Model: "gpt-6-sol", SystemPrompt: "prompt", HasSystemPrompt: true,
			ReviewerPrompt: "reviewer", HasReviewerPrompt: true,
			EnabledTools: []string{"shell"}, HasEnabledTools: true,
			WebSearchMode: "native", ToolPreambles: &toolPreambles,
		}); err != nil {
			t.Fatal(err)
		}
		if _, receipt, err := log.BorrowTranscriptWriter().AppendHistoryReplacement(nil, session.HistoryReplacementRecord{
			Engine: "local", Mode: session.CompactionModeManual,
		}); err != nil || !receipt.Committed {
			t.Fatalf("commit compaction replacement: receipt=%+v error=%v", receipt, err)
		}
		if locked := store.Meta().Locked; locked != nil {
			t.Fatalf("in-memory locked contract = %+v, want absent", locked)
		}
		opened, err := persistence.Open(store.Dir())
		if err != nil {
			t.Fatal(err)
		}
		if locked := opened.Meta().Locked; locked != nil {
			t.Fatalf("persisted locked contract = %+v, want absent", locked)
		}
	})
}
