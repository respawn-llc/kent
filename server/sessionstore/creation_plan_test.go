package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

type blockedCloneClock struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (o *blockedCloneClock) now() time.Time {
	o.once.Do(func() {
		close(o.entered)
		<-o.release
	})
	return time.Now().UTC()
}

func TestCreationRequiresIdentityAndCategory(t *testing.T) {
	for _, target := range []CreationTarget{
		{Category: testSessionCategory},
		{SessionID: runtimeids.NewSessionID(), Category: sessioncontract.SessionCategory("invalid")},
	} {
		if _, err := PrepareCreation(CreationRequest{Target: target}); err == nil {
			t.Fatalf("accepted invalid creation target: %+v", target)
		}
	}
}

func TestCommittedCloneReplaysThroughTheOwningSourceStore(t *testing.T) {
	parent := newSessionTestStoreAt(t, t.TempDir())
	parentLog := mustMaterializeSessionTestEventLog(t, parent)
	inputs := make([]EventRecordAppendInput, forkReplayFlushEventCount+1)
	for index := range inputs {
		inputs[index] = EventRecordAppendInput{Payload: userMessagePayload(t, "before clone")}
	}
	if _, _, err := parentLog.BorrowTranscriptWriter().AppendRecordBatchAtomic(inputs); err != nil {
		t.Fatal(err)
	}
	parentMeta := parent.Meta()
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: filepath.Dir(parent.Dir()), ContainerName: "workspace",
		WorkspaceRoot: parentMeta.WorkspaceRoot, Category: testSessionCategory,
	}
	plan, err := PrepareClone(target, PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &parentMeta}, new("child"), ForkThinking{Desired: "medium", PreserveNativeUpdates: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	foreign := newSessionTestStoreAt(t, t.TempDir())
	if _, err := MaterializeCommittedClone(t.Context(), plan, mustMaterializeSessionTestEventLog(t, foreign), WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)); err == nil {
		t.Fatal("clone accepted another Session's source capability")
	}
	clock := &blockedCloneClock{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(clock.release) })
	t.Cleanup(release)
	cloned := make(chan error, 1)
	go func() {
		_, err := MaterializeCommittedClone(t.Context(), plan, parentLog,
			WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence), WithClock(clock.now))
		cloned <- err
	}()
	select {
	case <-clock.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("clone did not start replay")
	}
	appending := make(chan struct{})
	appended := make(chan error, 1)
	payload := userMessagePayload(t, "after clone")
	go func() {
		close(appending)
		_, _, err := parentLog.BorrowTranscriptWriter().AppendRecord(nil, payload)
		appended <- err
	}()
	<-appending
	select {
	case err := <-appended:
		t.Fatalf("source append crossed the ongoing clone replay: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := <-cloned; err != nil {
		t.Fatal(err)
	}
	if err := <-appended; err != nil {
		t.Fatal(err)
	}
	child, err := ResolvePersistedSessionRecord(t.Context(), sessionTestPersistence, target.SessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	if child.Meta.LastSequence != parentMeta.LastSequence || parent.Meta().LastSequence != parentMeta.LastSequence+1 {
		t.Fatalf("replay boundary: child=%d parent=%d original=%d", child.Meta.LastSequence, parent.Meta().LastSequence, parentMeta.LastSequence)
	}
}

func TestResumeCreationPreservesCommittedCloneAndSource(t *testing.T) {
	parent := newSessionTestStoreAt(t, t.TempDir())
	parentLog := mustMaterializeSessionTestEventLog(t, parent)
	if _, _, err := parentLog.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "retained source context")); err != nil {
		t.Fatal(err)
	}
	parentMeta := parent.Meta()
	id := runtimeids.NewSessionID()
	target := CreationTarget{
		SessionID: id, ContainerDir: filepath.Dir(parent.Dir()), ContainerName: parentMeta.WorkspaceContainer,
		WorkspaceRoot: parentMeta.WorkspaceRoot, Category: testSessionCategory,
	}
	thinking := ForkThinking{Desired: "medium", PreserveNativeUpdates: true}
	plan, err := PrepareClone(target, PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &parentMeta}, new("retained clone"), thinking)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	record, err := ResolvePersistedSessionRecord(t.Context(), sessionTestPersistence, id.String())
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := ResumeCreation(record, &PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &parentMeta}, thinking)
	if err != nil {
		t.Fatal(err)
	}
	if recovered == nil {
		t.Fatal("missing unstarted Session was not recovered")
	}
	options := []StoreOption{WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)}
	for range 2 {
		child, err := MaterializeCommittedClone(t.Context(), *recovered, parentLog, options...)
		if err != nil {
			t.Fatal(err)
		}
		meta := child.Meta()
		if meta.SessionID != id.String() || !meta.CreatedAt.Equal(record.Meta.CreatedAt) ||
			meta.LastSequence != parentMeta.LastSequence || meta.PreviousSessionID == nil ||
			meta.PreviousSessionID.String() != parentMeta.SessionID {
			t.Fatalf("creation recovery lost committed identity or inherited context: %+v", meta)
		}
	}
	if parent.Meta().LastSequence != parentMeta.LastSequence {
		t.Fatal("creation recovery changed the source conversation")
	}
}

func TestResumeCreationRejectsEstablishedSession(t *testing.T) {
	store := newSessionTestStoreAt(t, t.TempDir())
	base := store.Meta()
	for _, test := range []struct {
		name string
		set  func(*Meta)
	}{
		{"events", func(meta *Meta) { meta.LastSequence = 1 }},
		{"conversation", func(meta *Meta) { meta.ConversationEstablished = true }},
		{"model request", func(meta *Meta) { meta.ModelRequestCount = 1 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta := cloneMeta(base)
			test.set(&meta)
			if _, err := ResumeCreation(PersistedSessionRecord{SessionDir: store.Dir(), Meta: &meta}, nil, ForkThinking{}); err == nil {
				t.Fatal("established Session granted permission to recreate history")
			}
		})
	}
}

func TestCommittedCreationPreservesExistingConversation(t *testing.T) {
	container := t.TempDir()
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: container, ContainerName: "workspace",
		WorkspaceRoot: container, Category: testSessionCategory,
	}
	plan, err := PrepareCreation(CreationRequest{Target: target})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := plan.Snapshot()
	if _, err := os.Stat(snapshot.SessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preparation created artifacts: %v", err)
	}
	options := []StoreOption{
		WithPersistenceObserver(sessionTestPersistence),
		WithPersistedSessionResolver(sessionTestPersistence),
	}
	if _, err := MaterializeCommittedCreation(t.Context(), plan, options...); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("uncommitted creation = %v", err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: snapshot},
	); err != nil {
		t.Fatal(err)
	}
	store, err := MaterializeCommittedCreation(t.Context(), plan, options...)
	if err != nil {
		t.Fatal(err)
	}
	log := mustMaterializeSessionTestEventLog(t, store)
	if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "retain this conversation")); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(store.Dir(), eventsFile))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := MaterializeCommittedCreation(t.Context(), plan, options...)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(store.Dir(), eventsFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || reopened.Meta().LastSequence != store.Meta().LastSequence {
		t.Fatal("repeated materialization changed committed conversation")
	}
}

func TestLazyCreationCannotTruncateExistingIdentity(t *testing.T) {
	store := newSessionTestStoreAt(t, t.TempDir())
	log := mustMaterializeSessionTestEventLog(t, store)
	if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "established")); err != nil {
		t.Fatal(err)
	}
	meta := store.Meta()
	id, err := runtimeids.ParseSessionID(meta.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := CreationTarget{
		SessionID: id, ContainerDir: filepath.Dir(store.Dir()), ContainerName: meta.WorkspaceContainer,
		WorkspaceRoot: meta.WorkspaceRoot, Category: testSessionCategory,
	}.newStore(WithPersistenceObserver(sessionTestPersistence))
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(store.Dir(), eventsFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := duplicate.EnsureDurable(); err == nil {
		t.Fatal("duplicate creation accepted an established identity")
	}
	after, err := os.ReadFile(filepath.Join(store.Dir(), eventsFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("duplicate creation changed established history")
	}
}

func TestCommittedClonePreservesSourceContextAndDoesNotReplayTwice(t *testing.T) {
	parent := newSessionTestStoreAt(t, t.TempDir())
	if err := parent.SetContinuationContext(ContinuationContext{AgentRole: textutil.Value("researcher")}); err != nil {
		t.Fatal(err)
	}
	parentLog := mustMaterializeSessionTestEventLog(t, parent)
	inputs := make([]EventRecordAppendInput, forkReplayFlushEventCount+1)
	for index := range inputs {
		inputs[index] = EventRecordAppendInput{Payload: userMessagePayload(t, "cloned history")}
	}
	if _, _, err := parentLog.BorrowTranscriptWriter().AppendRecordBatchAtomic(inputs); err != nil {
		t.Fatal(err)
	}
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: filepath.Dir(parent.Dir()), ContainerName: "workspace",
		WorkspaceRoot: parent.Meta().WorkspaceRoot, Category: testSessionCategory,
	}
	parentMeta := parent.Meta()
	plan, err := PrepareClone(target, PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &parentMeta}, new("child"), ForkThinking{Desired: "medium", PreserveNativeUpdates: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	options := []StoreOption{WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)}
	for range 2 {
		child, err := MaterializeCommittedClone(t.Context(), plan, parentLog, options...)
		if err != nil {
			t.Fatal(err)
		}
		meta := child.Meta()
		if meta.LastSequence != parent.Meta().LastSequence ||
			meta.PreviousSessionID == nil || meta.PreviousSessionID.String() != parent.Meta().SessionID ||
			meta.Continuation != nil || meta.Locked != nil || meta.WorkflowSnapshot != nil || meta.ConnectionID != nil {
			t.Fatalf("clone lost context or duplicated history: %+v", meta)
		}
		if _, err := child.MaterializeEventLog(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCommittedCreationRejectsDamagedEstablishedArtifacts(t *testing.T) {
	for _, damage := range []string{"missing", "malformed", "symlink", "incomplete"} {
		t.Run(damage, func(t *testing.T) {
			container := t.TempDir()
			target := CreationTarget{
				SessionID: runtimeids.NewSessionID(), ContainerDir: container, ContainerName: "workspace",
				WorkspaceRoot: container, Category: testSessionCategory,
			}
			plan, err := PrepareCreation(CreationRequest{Target: target})
			if err != nil {
				t.Fatal(err)
			}
			options := []StoreOption{WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)}
			store, err := MaterializeCreation(t.Context(), plan, options...)
			if err != nil {
				t.Fatal(err)
			}
			log := mustMaterializeSessionTestEventLog(t, store)
			if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "preserve")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(store.Dir(), eventsFile)
			switch damage {
			case "missing":
				err = os.Rename(path, path+".retained")
			case "malformed":
				err = os.WriteFile(path, []byte("invalid\n"), 0o644)
			case "symlink":
				if err = os.Rename(path, path+".retained"); err == nil {
					err = os.Symlink(path+".retained", path)
				}
			case "incomplete":
				var fp *os.File
				fp, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				if err == nil {
					_, err = fp.WriteString("{")
					err = errors.Join(err, fp.Close())
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			before, beforeErr := os.ReadFile(path)
			_, materializeErr := MaterializeCommittedCreation(t.Context(), plan, options...)
			if damage == "incomplete" {
				if materializeErr != nil {
					t.Fatalf("uncommitted suffix blocked committed history: %v", materializeErr)
				}
			} else if materializeErr == nil {
				t.Fatal("damaged established artifact was accepted")
			}
			after, afterErr := os.ReadFile(path)
			if string(before) != string(after) || errors.Is(beforeErr, os.ErrNotExist) != errors.Is(afterErr, os.ErrNotExist) {
				t.Fatal("failed materialization changed the damaged artifact")
			}
		})
	}
}

type failedCloneObserver struct{}

func (failedCloneObserver) ObservePersistedStore(context.Context, PersistedStorePublication) (CommitReceipt, error) {
	return CommitReceipt{}, DefinitelyUncommittedMutation(os.ErrPermission)
}

func (failedCloneObserver) ObserveEventLogReconciliation(ctx context.Context, reconciliation PersistedEventLogReconciliation) error {
	return sessionTestPersistence.ObserveEventLogReconciliation(ctx, reconciliation)
}

func TestCommittedCloneDoesNotHideFailedMetadataPublication(t *testing.T) {
	parent := newSessionTestStoreAt(t, t.TempDir())
	log := mustMaterializeSessionTestEventLog(t, parent)
	if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "source")); err != nil {
		t.Fatal(err)
	}
	meta := parent.Meta()
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: filepath.Dir(parent.Dir()), ContainerName: meta.WorkspaceContainer,
		WorkspaceRoot: meta.WorkspaceRoot, Category: testSessionCategory,
	}
	plan, err := PrepareClone(target, PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &meta}, new("clone"), ForkThinking{Desired: "medium", PreserveNativeUpdates: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := MaterializeCommittedClone(t.Context(), plan, log, WithPersistenceObserver(failedCloneObserver{}), WithPersistedSessionResolver(sessionTestPersistence)); err == nil {
		t.Fatal("clone hid publication failure")
	}
	if _, err := os.Stat(filepath.Join(plan.Snapshot().SessionDir, eventsFile)); err != nil {
		t.Fatalf("clone failed before artifact publication: %v", err)
	}
	if _, err := MaterializeCommittedClone(t.Context(), plan, log, WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)); err == nil {
		t.Fatal("retry accepted clone without its committed derived metadata")
	}
}

func TestResumeCommittedCloneOpensSourceInItsPersistedContainer(t *testing.T) {
	root := t.TempDir()
	projectID := "550e8400-e29b-41d4-a716-446655440000"
	parent := newSessionTestStoreAt(t, filepath.Join(root, "projects", "project-"+projectID, "sessions"))
	log := mustMaterializeSessionTestEventLog(t, parent)
	if _, _, err := log.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "source")); err != nil {
		t.Fatal(err)
	}
	meta := parent.Meta()
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: filepath.Join(root, "projects", projectID, "sessions"), ContainerName: meta.WorkspaceContainer,
		WorkspaceRoot: meta.WorkspaceRoot, Category: testSessionCategory,
	}
	thinking := ForkThinking{Desired: "medium", PreserveNativeUpdates: true}
	plan, err := PrepareClone(target, PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &meta}, nil, thinking)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	record, err := ResolvePersistedSessionRecord(t.Context(), sessionTestPersistence, target.SessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := ResumeCreation(record, &PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &meta}, thinking)
	if err != nil || resumed == nil || resumed.SourceDescriptor() == nil {
		t.Fatalf("ResumeCreation = %v, %v", resumed, err)
	}
	source, err := MaterializeSessionDescriptor(root, *resumed.SourceDescriptor(), sessionTestPersistence.options()...)
	if err != nil {
		t.Fatal(err)
	}
	reopened := mustMaterializeSessionTestEventLog(t, source)
	clone, err := MaterializeCommittedClone(t.Context(), *resumed, reopened, sessionTestPersistence.options()...)
	if err != nil {
		t.Fatal(err)
	}
	if clone.Dir() != record.SessionDir || clone.Meta().LastSequence != meta.LastSequence {
		t.Fatalf("clone = (%q, %d), want (%q, %d)", clone.Dir(), clone.Meta().LastSequence, record.SessionDir, meta.LastSequence)
	}
}

func TestCloneRejectsMatchingSessionIDFromAnotherDirectory(t *testing.T) {
	parent := newSessionTestStore(t)
	meta := parent.Meta()
	parentID, err := runtimeids.ParseSessionID(meta.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	otherPersistence := &testSessionMetadata{records: make(map[string]PersistedSessionRecord)}
	other, err := CreationTarget{
		SessionID: parentID, ContainerDir: t.TempDir(), ContainerName: meta.WorkspaceContainer,
		WorkspaceRoot: meta.WorkspaceRoot, Category: testSessionCategory,
	}.newStore(otherPersistence.options()...)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.EnsureDurable(); err != nil {
		t.Fatal(err)
	}
	otherLog := mustMaterializeSessionTestEventLog(t, other)
	if _, _, err := otherLog.BorrowTranscriptWriter().AppendRecord(nil, userMessagePayload(t, "different artifact")); err != nil {
		t.Fatal(err)
	}
	childID := runtimeids.NewSessionID()
	target := CreationTarget{
		SessionID: childID, ContainerDir: t.TempDir(), ContainerName: meta.WorkspaceContainer,
		WorkspaceRoot: meta.WorkspaceRoot, Category: testSessionCategory,
	}
	options := sessionTestPersistence.options()
	plan, err := PrepareClone(target, PersistedSessionRecord{SessionDir: parent.Dir(), Meta: &meta}, nil, ForkThinking{Desired: "medium"}, options...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MaterializeClone(t.Context(), plan, otherLog, options...); !errors.Is(err, errResolverRecordSessionDirMismatch) {
		t.Fatalf("clone from different artifact with matching ID: %v", err)
	}
	if _, err := ResolvePersistedSessionRecord(t.Context(), sessionTestPersistence, childID.String()); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("rejected clone published a child Session: %v", err)
	}
}

func TestConcurrentCommittedCreationUsesOneArtifact(t *testing.T) {
	container := t.TempDir()
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: container, ContainerName: "workspace",
		WorkspaceRoot: container, Category: testSessionCategory,
	}
	plan, err := PrepareCreation(CreationRequest{Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			if _, err := MaterializeCommittedCreation(t.Context(), plan, WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
}

func TestCommittedCreationDoesNotAdoptIncompleteEmptyFile(t *testing.T) {
	container := t.TempDir()
	target := CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: container, ContainerName: "workspace",
		WorkspaceRoot: container, Category: testSessionCategory,
	}
	plan, err := PrepareCreation(CreationRequest{Target: target})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionTestPersistence.ObservePersistedStore(
		t.Context(), PersistedStorePublication{Snapshot: plan.Snapshot()},
	); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(plan.Snapshot().SessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(plan.Snapshot().SessionDir, eventsFile)
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MaterializeCommittedCreation(t.Context(), plan, WithPersistenceObserver(sessionTestPersistence), WithPersistedSessionResolver(sessionTestPersistence)); err == nil {
		t.Fatal("creation adopted an incomplete empty artifact")
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 {
		t.Fatalf("creation changed incomplete artifact: %+v, %v", info, err)
	}
}
