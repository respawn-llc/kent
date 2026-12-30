package session

import (
	"context"
	"sync"
	"testing"
	"time"
)

type blockingAfterPersistenceObserver struct {
	downstream PersistenceObserver
	mu         sync.Mutex
	blockNext  bool
	blocked    chan struct{}
	release    chan struct{}
}

func newBlockingAfterPersistenceObserver(
	downstream PersistenceObserver,
) *blockingAfterPersistenceObserver {
	return &blockingAfterPersistenceObserver{
		downstream: downstream,
		blocked:    make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (o *blockingAfterPersistenceObserver) Arm() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.blockNext = true
}

func (o *blockingAfterPersistenceObserver) ObservePersistedStore(
	ctx context.Context,
	publication PersistedStorePublication,
) (CommitReceipt, error) {
	receipt, err := o.downstream.ObservePersistedStore(ctx, publication)
	if err != nil {
		return receipt, err
	}
	o.mu.Lock()
	block := o.blockNext
	o.blockNext = false
	o.mu.Unlock()
	if !block {
		return receipt, nil
	}
	close(o.blocked)
	select {
	case <-o.release:
		return receipt, nil
	case <-ctx.Done():
		return receipt, ctx.Err()
	}
}

func (o *blockingAfterPersistenceObserver) ObserveEventLogReconciliation(
	ctx context.Context,
	reconciliation PersistedEventLogReconciliation,
) error {
	downstream, ok := o.downstream.(EventLogReconciliationObserver)
	if !ok {
		return errEventLogReconcilerRequired
	}
	return downstream.ObserveEventLogReconciliation(ctx, reconciliation)
}

func TestTranscriptWriterReleaseWaitsForActiveAppend(t *testing.T) {
	persistence := &testSessionMetadata{records: map[string]PersistedSessionRecord{}}
	observer := newBlockingAfterPersistenceObserver(persistence)
	store, err := Create(t.TempDir(), "workspace-x", "/tmp/work", testSessionCategory,
		WithPersistenceObserver(observer), WithPersistedSessionResolver(persistence))
	if err != nil {
		t.Fatal(err)
	}
	writer := mustMaterializeSessionTestEventLog(t, store).BorrowTranscriptWriter()
	appendRecord := writer.AppendRecord
	observer.Arm()
	appended := make(chan error, 1)
	go func() {
		_, _, err := appendRecord(nil, sessionTestMessage(MessageRoleUser, "input"))
		appended <- err
	}()
	select {
	case <-observer.blocked:
	case err := <-appended:
		t.Fatalf("append returned before persistence: %v", err)
	case <-time.After(2 * time.Second):
		close(observer.release)
		t.Fatal("append did not reach persistence")
	}
	released := make(chan struct{})
	go func() {
		writer.Release()
		close(released)
	}()
	select {
	case <-released:
		t.Error("writer released during active append")
	case <-time.After(100 * time.Millisecond):
	}
	close(observer.release)
	if err := <-appended; err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("writer release blocked after append")
	}
}

func TestConcurrentOpenCannotRecoverActiveAppendTransaction(t *testing.T) {
	persistence := &testSessionMetadata{records: map[string]PersistedSessionRecord{}}
	observer := newBlockingAfterPersistenceObserver(persistence)
	root := t.TempDir()
	store, err := Create(
		root,
		"workspace-x",
		"/tmp/work",
		testSessionCategory,
		WithPersistenceObserver(observer),
		WithPersistedSessionResolver(persistence),
	)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	log := mustMaterializeSessionTestEventLog(t, store)

	type appendOutcome struct {
		record EventRecord
		err    error
	}
	observer.Arm()
	appendDone := make(chan appendOutcome, 1)
	go func() {
		record, _, err := log.BorrowTranscriptWriter().AppendRecord(
			sessionTestStringPointer("step-1"),
			sessionTestMessage(MessageRoleAssistant, "first"),
		)
		appendDone <- appendOutcome{record: record, err: err}
	}()
	select {
	case <-observer.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("append did not reach metadata persistence")
	}

	type openOutcome struct {
		store *Store
		err   error
	}
	openDone := make(chan openOutcome, 1)
	go func() {
		opened, err := OpenByID(root, store.Meta().SessionID,
			WithPersistenceObserver(observer),
			WithPersistedSessionResolver(persistence),
		)
		openDone <- openOutcome{store: opened, err: err}
	}()

	var (
		openedEarly bool
		opened      openOutcome
	)
	select {
	case opened = <-openDone:
		openedEarly = true
	case <-time.After(100 * time.Millisecond):
	}
	close(observer.release)

	appended := <-appendDone
	if !openedEarly {
		select {
		case opened = <-openDone:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent open did not resume after append commit")
		}
	}
	if openedEarly {
		t.Fatal("concurrent open recovered an append transaction that was still active")
	}
	if appended.err != nil {
		t.Fatalf("first append: %v", appended.err)
	}
	if appended.record.Seq() != 1 {
		t.Fatalf("first append sequence = %d, want 1", appended.record.Seq())
	}
	if opened.err != nil {
		t.Fatalf("concurrent open: %v", opened.err)
	}
	if got := opened.store.Meta().LastSequence; got != 1 {
		t.Fatalf("concurrently opened metadata sequence = %d, want 1", got)
	}
	recovered, err := collectEvents(opened.store)
	if err != nil {
		t.Fatalf("collect recovered events: %v", err)
	}
	if len(recovered) != 1 || recovered[0].CommittedAtUnixMs() == nil ||
		recovered[0].CommittedAtUnixMs().UnixMs() != appended.record.CommittedAtUnixMs().UnixMs() {
		t.Fatalf("recovered committed time = %+v, want %d", recovered, appended.record.CommittedAtUnixMs().UnixMs())
	}

	second, _, err := log.BorrowTranscriptWriter().AppendRecord(
		sessionTestStringPointer("step-2"),
		sessionTestMessage(MessageRoleAssistant, "second"),
	)
	if err != nil {
		t.Fatalf("append after concurrent open: %v", err)
	}
	if second.Seq() != 2 {
		t.Fatalf("second append sequence = %d, want 2", second.Seq())
	}
}
