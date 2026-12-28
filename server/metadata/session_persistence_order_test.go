package metadata

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"core/server/sessionstore"
	"core/shared/invariant"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

func TestSessionCreationRequiresProjectWhenWorkspaceIsShared(t *testing.T) {
	for _, debug := range []bool{false, true} {
		name := "production"
		if debug {
			name = "debug"
		}
		t.Run(name, func(t *testing.T) {
			store, cfg, binding := newMetadataTestStore(t)
			other, err := store.CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Project", "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.AttachWorkspaceToProject(t.Context(), other.ProjectID, cfg.WorkspaceRoot); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KENT_INVARIANT_MODE", "")
			debugValue := "0"
			if debug {
				debugValue = "1"
			}
			t.Setenv("KENT_DEBUG", debugValue)
			defer func() {
				recovered := recover()
				if debug {
					diagnostic, ok := recovered.(invariant.Diagnostic)
					if !ok || diagnostic.Scope != invariant.ScopeSessionPersistence {
						t.Fatalf("panic=%v, want Session persistence invariant", recovered)
					}
				} else if recovered != nil {
					t.Fatalf("production panic: %v", recovered)
				}
			}()
			_, err = session.Create(filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions"), "sessions", cfg.WorkspaceRoot, sessioncontract.SessionCategoryMain, store.AuthoritativeSessionStoreOptions()...)
			if debug {
				t.Fatal("missing debug panic")
			}
			if !errors.Is(err, session.ErrMutationDefinitelyUncommitted) || !errors.Is(err, serverapi.ErrWorkspaceBindingAmbiguous) {
				t.Fatalf("unscoped Session creation: %v", err)
			}
		})
	}
}

type blockingOrderedSessionObserver struct {
	store     *Store
	mu        sync.Mutex
	blockNext bool
	blocked   chan struct{}
	release   chan struct{}
	persisted chan *string
}

type fixedPersistedSessionResolver struct {
	record session.PersistedSessionRecord
}

func persistedMetaFromMetadata(metadata session.Meta) session.Meta {
	return session.Meta{
		SessionID:                       metadata.SessionID,
		Category:                        metadata.Category,
		Name:                            metadata.Name,
		FirstPromptPreview:              metadata.FirstPromptPreview,
		InputDraft:                      metadata.InputDraft,
		ProtectedInputDraft:             metadata.ProtectedInputDraft,
		PreviousSessionID:               metadata.PreviousSessionID,
		ParentAgentSessionID:            metadata.ParentAgentSessionID,
		WorkspaceRoot:                   metadata.WorkspaceRoot,
		WorkspaceContainer:              metadata.WorkspaceContainer,
		Continuation:                    metadata.Continuation,
		CreatedAt:                       metadata.CreatedAt,
		UpdatedAt:                       metadata.UpdatedAt,
		ModelRequestCount:               metadata.ModelRequestCount,
		HeadlessActive:                  metadata.HeadlessActive,
		GeneratedRecoveredWarningIssued: metadata.GeneratedRecoveredWarningIssued,
		WorktreeReminder:                metadata.WorktreeReminder,
		UsageState:                      metadata.UsageState,
		Goal:                            metadata.Goal,
		Locked:                          metadata.Locked,
	}
}

func eventLogRevision(t *testing.T, store *session.Store) int64 {
	t.Helper()
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	return mustEventLogRevision(eventLog)
}

func (r fixedPersistedSessionResolver) ResolvePersistedSession(context.Context, string) (session.PersistedSessionRecord, error) {
	return r.record, nil
}

func newBlockingOrderedSessionObserver(store *Store) *blockingOrderedSessionObserver {
	return &blockingOrderedSessionObserver{
		store:     store,
		blocked:   make(chan struct{}),
		release:   make(chan struct{}),
		persisted: make(chan *string, 3),
	}
}

func (o *blockingOrderedSessionObserver) Arm() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.blockNext = true
}

func (o *blockingOrderedSessionObserver) ObservePersistedStore(ctx context.Context, snapshot session.PersistedStoreSnapshot) (session.CommitReceipt, error) {
	o.mu.Lock()
	block := o.blockNext
	o.blockNext = false
	o.mu.Unlock()
	if block {
		close(o.blocked)
		select {
		case <-o.release:
		case <-ctx.Done():
			return session.CommitReceipt{}, session.DefinitelyUncommittedMutation(ctx.Err())
		}
	}
	if err := o.store.ImportSessionSnapshot(ctx, snapshot); err != nil {
		return session.CommitReceipt{}, err
	}
	o.persisted <- snapshot.Meta.Name
	return session.CommitReceipt{Committed: true}, nil
}

func TestSessionPersistenceRejectsMissingAuthoritativeExecutionTarget(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		root      *string
		container *string
		want      error
	}{
		{
			name:      "workspace root",
			container: metadataStringPointer("workspace"),
			want:      errSessionWorkspaceRootRequired,
		},
		{
			name: "derived workspace container",
			root: metadataStringPointer("/tmp/workspace"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			metadataStore, cfg, binding := newMetadataTestStore(t)
			sessionStore := createMetadataTestSession(t, metadataStore, cfg, binding)
			if _, err := metadataStore.db.ExecContext(
				t.Context(),
				"UPDATE sessions SET workspace_id = NULL, detached_workspace_root = ?, detached_workspace_container = ? WHERE id = ?",
				test.root,
				test.container,
				sessionStore.Meta().SessionID,
			); err != nil {
				t.Fatalf("clear authoritative execution target: %v", err)
			}

			snapshot := session.PersistedStoreSnapshot{
				SessionDir: sessionStore.Dir(),
				Meta:       persistedMetaFromMetadata(sessionStore.Meta()),
			}
			snapshot.Meta.Name = metadataStringPointer("imported")
			err := metadataStore.ImportSessionSnapshot(t.Context(), snapshot)
			if !errors.Is(err, test.want) {
				t.Fatalf("ImportSessionSnapshot error = %v, want %v", err, test.want)
			}

			record, err := metadataStore.ResolvePersistedSession(t.Context(), sessionStore.Meta().SessionID)
			if err != nil {
				t.Fatalf("ResolvePersistedSession: %v", err)
			}
			if test.want == nil {
				if record.Meta.Name == nil || *record.Meta.Name != *snapshot.Meta.Name || record.Meta.WorkspaceContainer != filepath.Base(*test.root) {
					t.Fatalf("imported name/container = %v/%q, want %q/%q", record.Meta.Name, record.Meta.WorkspaceContainer, *snapshot.Meta.Name, filepath.Base(*test.root))
				}
			} else if record.Meta.Name != nil && *record.Meta.Name == *snapshot.Meta.Name {
				t.Fatalf("rejected snapshot name persisted: %v", record.Meta.Name)
			}
		})
	}
}

func TestReadOnlyOpenDoesNotRepublishResolvedSnapshot(t *testing.T) {
	t.Parallel()
	metadataStore, cfg, binding := newMetadataTestStore(t)
	sessionStore := createMetadataTestSession(t, metadataStore, cfg, binding)
	staleMeta := persistedMetaFromMetadata(sessionStore.Meta())
	if err := sessionStore.SetName(metadataStringPointer("authoritative name")); err != nil {
		t.Fatalf("SetName: %v", err)
	}

	options := append(
		metadataStore.AuthoritativeSessionStoreOptions(),
		session.WithPersistedSessionResolver(fixedPersistedSessionResolver{record: session.PersistedSessionRecord{
			SessionDir: sessionStore.Dir(),
			Meta:       &staleMeta,
		}}),
	)
	if _, err := session.Open(sessionStore.Dir(), options...); err != nil {
		t.Fatalf("session.Open: %v", err)
	}

	record, err := metadataStore.ResolvePersistedSession(t.Context(), sessionStore.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolvePersistedSession: %v", err)
	}
	if record.Meta.Name == nil || *record.Meta.Name != "authoritative name" {
		t.Fatalf("persisted name = %v, want authoritative name", record.Meta.Name)
	}
}

func TestEventUseDoesNotPromoteUncommittedLogState(t *testing.T) {
	t.Parallel()
	metadataStore, cfg, binding := newMetadataTestStore(t)
	sessionStore := createMetadataTestSession(t, metadataStore, cfg, binding)
	if err := sessionStore.SetListingMetadata(metadataStringPointer("authoritative name"), "authoritative preview"); err != nil {
		t.Fatalf("SetListingMetadata: %v", err)
	}
	staleMeta := persistedMetaFromMetadata(sessionStore.Meta())
	staleRevision := eventLogRevision(t, sessionStore)
	appendMetadataMessage(t, sessionStore, "step-1", session.MessageRoleUser, "authoritative event")
	if err := metadataStore.ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{
		SessionDir: sessionStore.Dir(),
		Meta:       staleMeta,
	}); err != nil {
		t.Fatalf("restore stale event-log metadata: %v", err)
	}
	reopened, err := session.Open(sessionStore.Dir(), metadataStore.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("session.Open: %v", err)
	}
	record, err := metadataStore.ResolvePersistedSession(t.Context(), sessionStore.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolvePersistedSession before event use: %v", err)
	}
	if record.Meta.LastSequence != staleRevision {
		t.Fatalf("metadata-only open reconciled last sequence = %d, want stale %d", record.Meta.LastSequence, staleRevision)
	}
	eventLog, err := reopened.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	if _, err := eventLog.ReadRecentRecords(1); err != nil {
		t.Fatalf("read materialized event log: %v", err)
	}

	record, err = metadataStore.ResolvePersistedSession(t.Context(), sessionStore.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolvePersistedSession: %v", err)
	}
	if record.Meta.Name == nil || *record.Meta.Name != "authoritative name" || record.Meta.FirstPromptPreview != "authoritative preview" {
		t.Fatalf("persisted listing metadata = %+v, want authoritative values", record.Meta)
	}
	if mustEventLogRevision(eventLog) != staleRevision || record.Meta.LastSequence != staleRevision {
		t.Fatalf("uncommitted file content advanced the database boundary to %d", record.Meta.LastSequence)
	}
}

func TestEventUseDoesNotApplyUncommittedHistoryReplacement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
	}{
		{name: "uncommitted compaction preserves usage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadataStore, cfg, binding := newMetadataTestStore(t)
			sessionStore := createMetadataTestSession(t, metadataStore, cfg, binding)
			usage := &session.UsageState{
				InputTokens:       textutil.Value(190_000),
				WindowTokens:      200_000,
				CachedInputTokens: textutil.Value(190_000), ReportedContextTokens: textutil.Value(190_000),
			}
			if receipt, err := sessionStore.SetUsageState(usage); err != nil || !receipt.Committed {
				t.Fatalf("SetUsageState receipt=%+v error=%v", receipt, err)
			}
			staleMeta := persistedMetaFromMetadata(sessionStore.Meta())

			eventLog, err := sessionStore.MaterializeEventLog()
			if err != nil {
				t.Fatalf("materialize event log: %v", err)
			}
			staleRevision := mustEventLogRevision(eventLog)
			_, receipt, err := eventLog.BorrowTranscriptWriter().AppendRecord(
				metadataStringPointer("step-compact"),
				session.HistoryReplacementRecord{
					Engine: "local",
					Mode:   session.CompactionModeManual,
				},
			)
			if err != nil || !receipt.Committed {
				t.Fatalf("append history replacement: receipt=%+v error=%v", receipt, err)
			}
			if err := metadataStore.ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{
				SessionDir: sessionStore.Dir(),
				Meta:       staleMeta,
			}); err != nil {
				t.Fatalf("restore stale metadata snapshot: %v", err)
			}

			reopened, err := session.Open(sessionStore.Dir(), metadataStore.AuthoritativeSessionStoreOptions()...)
			if err != nil {
				t.Fatalf("session.Open: %v", err)
			}
			reopenedEventLog, err := reopened.MaterializeEventLog()
			if err != nil {
				t.Fatalf("materialize reopened event log: %v", err)
			}
			if _, err := reopenedEventLog.ReadRecentRecords(1); err != nil {
				t.Fatalf("read materialized event log: %v", err)
			}
			if got := mustEventLogRevision(reopenedEventLog); got != staleRevision {
				t.Fatalf("committed last sequence = %d, want %d", got, staleRevision)
			}
			if gotUsage := reopened.Meta().UsageState; gotUsage == nil || !textutil.EqualOptional(gotUsage.InputTokens, usage.InputTokens) {
				t.Fatalf("uncommitted compaction changed usage: %+v", gotUsage)
			}
			record, err := metadataStore.ResolvePersistedSession(t.Context(), sessionStore.Meta().SessionID)
			if err != nil {
				t.Fatalf("ResolvePersistedSession: %v", err)
			}
			if record.Meta.UsageState == nil || !textutil.EqualOptional(record.Meta.UsageState.InputTokens, usage.InputTokens) {
				t.Fatalf("uncommitted compaction changed persisted usage: %+v", record.Meta.UsageState)
			}
		})
	}
}

func TestStaleEventViewDoesNotEraseNewerCommittedUsage(t *testing.T) {
	t.Parallel()
	metadataStore, cfg, binding := newMetadataTestStore(t)
	sessionStore := createMetadataTestSession(t, metadataStore, cfg, binding)
	oldUsage := &session.UsageState{
		InputTokens:       textutil.Value(190_000),
		WindowTokens:      200_000,
		CachedInputTokens: textutil.Value(190_000), ReportedContextTokens: textutil.Value(190_000),
	}
	if receipt, err := sessionStore.SetUsageState(oldUsage); err != nil || !receipt.Committed {
		t.Fatalf("SetUsageState receipt=%+v error=%v", receipt, err)
	}
	staleMeta := persistedMetaFromMetadata(sessionStore.Meta())
	eventLog, err := sessionStore.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	staleRevision := mustEventLogRevision(eventLog)
	if _, receipt, err := eventLog.BorrowTranscriptWriter().AppendHistoryReplacement(
		metadataStringPointer("step-compact"),
		session.HistoryReplacementRecord{
			Engine: "local",
			Mode:   session.CompactionModeManual,
		},
	); err != nil || !receipt.Committed {
		t.Fatalf("append history replacement: receipt=%+v error=%v", receipt, err)
	}
	compactedUsage := &session.UsageState{InputTokens: textutil.Value(2_000), WindowTokens: oldUsage.WindowTokens, ReportedContextTokens: textutil.Value(2_000)}
	if receipt, err := sessionStore.SetUsageState(compactedUsage); err != nil || !receipt.Committed {
		t.Fatalf("persist newer usage: receipt=%+v error=%v", receipt, err)
	}
	options := append(metadataStore.AuthoritativeSessionStoreOptions(), session.WithPersistedSessionResolver(fixedPersistedSessionResolver{record: session.PersistedSessionRecord{
		SessionDir: sessionStore.Dir(),
		Meta:       &staleMeta,
	}}))
	reconciledStore, err := session.Open(sessionStore.Dir(), options...)
	if err != nil {
		t.Fatalf("session.Open: %v", err)
	}
	eventLog, err = reconciledStore.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	if _, err := eventLog.ReadRecentRecords(1); err != nil {
		t.Fatalf("read materialized event log: %v", err)
	}
	record, err := metadataStore.ResolvePersistedSession(t.Context(), sessionStore.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolvePersistedSession: %v", err)
	}
	if record.Meta.UsageState == nil || !textutil.EqualOptional(record.Meta.UsageState.InputTokens, compactedUsage.InputTokens) {
		t.Fatalf("stale reconciliation erased newer compacted usage: %+v", record.Meta.UsageState)
	}
	if mustEventLogRevision(eventLog) != staleRevision || record.Meta.LastSequence != staleRevision+1 {
		t.Fatalf("stale view changed committed sequence: view=%d database=%d", mustEventLogRevision(eventLog), record.Meta.LastSequence)
	}
	reopened, err := session.Open(sessionStore.Dir(), metadataStore.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("reopen authoritative session: %v", err)
	}
	if usage := reopened.Meta().UsageState; usage == nil || !textutil.EqualOptional(usage.InputTokens, compactedUsage.InputTokens) {
		t.Fatalf("authoritative reopen usage = %+v, want %+v", usage, compactedUsage)
	}
}

func TestTranscriptAppendWithAlreadyHydratedSession(t *testing.T) {
	t.Parallel()
	metadataStore, cfg, binding := newMetadataTestStore(t)
	created := createMetadataTestSession(t, metadataStore, cfg, binding)
	staleLog, err := created.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	record, err := metadataStore.ResolvePersistedSession(t.Context(), created.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := session.OpenResolved(record, append(metadataStore.AuthoritativeSessionStoreOptions(), session.WithPersistedSessionResolver(nil))...)
	if err != nil {
		t.Fatal(err)
	}
	log, err := opened.MaterializeEventLog()
	if err != nil {
		t.Fatal(err)
	}
	writer := log.BorrowTranscriptWriter()
	defer writer.Release()
	appended, receipt, err := writer.AppendRecord(nil, session.MessageRecord{
		Role:    session.MessageRoleUser,
		Content: metadataStringPointer("input"),
	})
	if err != nil || !receipt.Committed {
		t.Fatalf("append to hydrated Session: receipt=%+v error=%v", receipt, err)
	}
	staleWriter := staleLog.BorrowTranscriptWriter()
	defer staleWriter.Release()
	if _, receipt, err := staleWriter.AppendRecord(nil, session.MessageRecord{
		Role:    session.MessageRoleUser,
		Content: metadataStringPointer("stale input"),
	}); err == nil || receipt.Committed {
		t.Fatalf("append through stale Session: receipt=%+v error=%v", receipt, err)
	}
	reopened, err := session.Open(created.Dir(), metadataStore.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.Meta().LastSequence; got != appended.Seq() {
		t.Fatalf("reopened Session sequence = %d, want %d", got, appended.Seq())
	}
}

func TestConcurrentSessionPersistencePublishesSnapshotsInMutationOrder(t *testing.T) {
	t.Parallel()
	metadataStore, cfg, binding := newMetadataTestStore(t)
	observer := newBlockingOrderedSessionObserver(metadataStore)
	sessionStore, err := session.Create(
		filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions"),
		binding.WorkspaceName,
		cfg.WorkspaceRoot,
		sessioncontract.SessionCategoryMain,
		session.WithPersistenceObserver(observer),
		session.WithPersistedSessionResolver(metadataStore),
	)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	<-observer.persisted

	observer.Arm()
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- sessionStore.SetName(metadataStringPointer("first update"))
	}()
	select {
	case <-observer.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("first persistence did not reach the observer")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- sessionStore.SetName(metadataStringPointer("second update"))
	}()
	close(observer.release)

	if err := <-firstDone; err != nil {
		t.Fatalf("first SetName: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second SetName: %v", err)
	}
	persistedNames := make([]*string, 0, 2)
	for len(persistedNames) < 2 {
		select {
		case name := <-observer.persisted:
			persistedNames = append(persistedNames, name)
		case <-time.After(2 * time.Second):
			t.Fatal("persistence observations did not complete")
		}
	}
	if persistedNames[0] == nil || *persistedNames[0] != "first update" ||
		persistedNames[1] == nil || *persistedNames[1] != "second update" {
		t.Fatalf("persisted names = %v, want mutation order", persistedNames)
	}

	reopened, err := session.OpenByID(
		cfg.PersistenceRoot,
		sessionStore.Meta().SessionID,
		metadataStore.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.OpenByID: %v", err)
	}
	if reopened.Meta().Name == nil || *reopened.Meta().Name != "second update" {
		t.Fatalf("reopened name = %v, want latest mutation", reopened.Meta().Name)
	}
}
