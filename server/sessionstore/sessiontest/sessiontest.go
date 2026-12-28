// Package sessiontest provides test-only session fixtures and inspection
// helpers. Production code must never materialize the full event log into
// memory (histories can reach gigabytes); these helpers exist so tests can
// assert against complete histories and optional continuation roles without
// reintroducing production support for either behavior. The repo-wide
// architecture guard fails if any production package imports this package.
package sessiontest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"

	"core/internal/testharness/recordstore"
)

// WriteEventLogHeaderFixture replaces a test session's event artifact with a
// self-describing header fixture.
func WriteEventLogHeaderFixture(
	t testing.TB,
	store *session.Store,
	header session.EventLogHeader,
) {
	t.Helper()
	if store == nil {
		t.Fatal("session store is required")
	}
	encoded, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal event log header fixture: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(store.Dir(), "events.jsonl"),
		append(encoded, '\n'),
		0o600,
	); err != nil {
		t.Fatalf("write event log header fixture: %v", err)
	}
}

// WriteUnsupportedEventLogVersion replaces a test session's event artifact
// with a newer self-describing header.
func WriteUnsupportedEventLogVersion(
	t testing.TB,
	store *session.Store,
	version int,
) {
	t.Helper()
	if version <= session.EventLogVersionV1 {
		t.Fatalf(
			"unsupported event log fixture version = %d, want > %d",
			version,
			session.EventLogVersionV1,
		)
	}
	WriteEventLogHeaderFixture(t, store, session.EventLogHeader{
		Contract: session.EventLogContract,
		Version:  version,
	})
}

type Persistence struct {
	observeMu       sync.Mutex
	records         *recordstore.Store[session.PersistedSessionRecord]
	recordStorage   session.RecordStorage
	contextWriteErr error
}

var sessionShortIDs atomic.Int64

func NewPersistence() *Persistence {
	return newPersistence(session.FileRecordStorage())
}

func NewMemoryPersistence(version int) *Persistence {
	return newPersistence(NewMemoryRecordStorage(version))
}

func newPersistence(storage session.RecordStorage) *Persistence {
	return &Persistence{records: recordstore.New(clonePersistedSessionRecord), recordStorage: storage}
}

func (p *Persistence) Options() []session.StoreOption {
	return []session.StoreOption{
		session.WithPersistenceObserver(p),
		session.WithPersistedSessionResolver(p),
		session.WithAppendStateResolver(p.resolveAppendState),
		session.WithSessionContextFactWriter(p),
		session.WithRecordStorage(p.recordStorage),
	}
}

func (p *Persistence) OpenRecordSnapshot(location session.RecordLocation) (session.RecordSnapshot, error) {
	return p.recordStorage.OpenSnapshot(location)
}

func (p *Persistence) ObservePersistedStore(_ context.Context, snapshot session.PersistedStoreSnapshot) (session.CommitReceipt, error) {
	p.observeMu.Lock()
	defer p.observeMu.Unlock()
	contextFacts := snapshot.ContextFacts.Clone()
	var shortID *runtimeids.SessionShortID
	if existing, ok := p.records.Get(snapshot.Meta.SessionID); ok {
		contextFacts = existing.ContextFacts.Clone()
		shortID = existing.ShortID
	} else {
		id, err := runtimeids.NewSessionShortID(sessionShortIDs.Add(1))
		if err != nil {
			panic(err)
		}
		shortID = &id
	}
	p.records.Put(snapshot.Meta.SessionID, session.PersistedSessionRecord{
		SessionDir:   snapshot.SessionDir,
		ShortID:      shortID,
		Meta:         cloneMeta(&snapshot.Meta),
		ContextFacts: contextFacts,
	})
	return session.CommitReceipt{Committed: true}, nil
}

func (p *Persistence) WriteSessionContextFacts(
	_ context.Context,
	sessionID string,
	facts session.SessionContextFacts,
) error {
	if p.contextWriteErr != nil {
		return p.contextWriteErr
	}
	record, ok := p.records.Get(sessionID)
	if !ok {
		return session.ErrSessionNotFound
	}
	record.ContextFacts.CompletedCompactionCount = facts.Clone().CompletedCompactionCount
	record.ContextFacts.ManualCompactEligible = facts.Clone().ManualCompactEligible
	p.records.Put(sessionID, record)
	return nil
}

func (p *Persistence) WriteManualCompactEligibility(
	_ context.Context,
	sessionID string,
	eligible bool,
) error {
	if p.contextWriteErr != nil {
		return p.contextWriteErr
	}
	record, ok := p.records.Get(sessionID)
	if !ok {
		return session.ErrSessionNotFound
	}
	record.ContextFacts.ManualCompactEligible = &eligible
	p.records.Put(sessionID, record)
	return nil
}

func (p *Persistence) WriteAgentActivity(_ context.Context, sessionID string, completedAt time.Time) (time.Time, error) {
	if p.contextWriteErr != nil {
		return time.Time{}, p.contextWriteErr
	}
	record, ok := p.records.Get(sessionID)
	if !ok {
		return time.Time{}, session.ErrSessionNotFound
	}
	if previous := record.ContextFacts.LastAgentActivityAt; previous != nil && previous.After(completedAt) {
		completedAt = *previous
	}
	record.ContextFacts.LastAgentActivityAt = &completedAt
	p.records.Put(sessionID, record)
	return completedAt, nil
}

func (p *Persistence) ObserveEventLogReconciliation(_ context.Context, reconciliation session.PersistedEventLogReconciliation) error {
	record, ok := p.records.Get(reconciliation.SessionID)
	if !ok {
		return session.ErrSessionNotFound
	}
	invalidateUsageState, err := reconciliation.UsageState.InvalidatesUsageState()
	if err != nil {
		return err
	}
	meta := cloneMeta(record.Meta)
	if meta.LastSequence != reconciliation.ObservedLastSequence {
		return session.EventLogReconciliationConflictError{
			SessionID:            reconciliation.SessionID,
			ObservedLastSequence: reconciliation.ObservedLastSequence,
			CurrentLastSequence:  meta.LastSequence,
		}
	}
	meta.LastSequence = reconciliation.LastSequence
	meta.ConversationEstablished = reconciliation.ConversationEstablished
	meta.UpdatedAt = reconciliation.UpdatedAt
	if invalidateUsageState {
		meta.UsageState = nil
	}
	record.Meta = meta
	p.records.Put(reconciliation.SessionID, record)
	return nil
}

func (p *Persistence) ResolvePersistedSession(_ context.Context, sessionID string) (session.PersistedSessionRecord, error) {
	record, ok := p.records.Get(sessionID)
	if !ok {
		return session.PersistedSessionRecord{}, session.ErrSessionNotFound
	}
	return record, nil
}

func (p *Persistence) resolveAppendState(ctx context.Context, sessionID string) (session.AppendState, error) {
	record, err := p.ResolvePersistedSession(ctx, sessionID)
	if err != nil {
		return session.AppendState{}, err
	}
	return session.AppendState{SessionDir: record.SessionDir, LastSequence: record.Meta.LastSequence}, nil
}

func (*Persistence) ChatSettingsTaskIdentityForSession(
	context.Context,
	string,
) (*serverapi.ChatSettingsTaskIdentity, error) {
	return nil, nil
}

func (*Persistence) SessionHasWorkflowTask(context.Context, string) (bool, error) {
	return false, nil
}

func clonePersistedSessionRecord(record session.PersistedSessionRecord) session.PersistedSessionRecord {
	record.ShortID = textutil.Pointer(record.ShortID)
	record.Meta = cloneMeta(record.Meta)
	record.ContextFacts = record.ContextFacts.Clone()
	return record
}

func cloneMeta(meta *session.Meta) *session.Meta {
	if meta == nil {
		return nil
	}
	cloned := *meta
	return &cloned
}

func (p *Persistence) Open(dir string, options ...session.StoreOption) (*session.Store, error) {
	return session.Open(dir, append(p.Options(), options...)...)
}

// CollectRecords streams the store's materialized event log and accumulates
// every typed record. Test-only.
func CollectRecords(store *session.Store) ([]session.EventRecord, error) {
	if store == nil {
		return nil, nil
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		return nil, err
	}
	records := make([]session.EventRecord, 0)
	if err := eventLog.WalkRecords(func(record session.EventRecord) error {
		records = append(records, record)
		return nil
	}); err != nil {
		return nil, err
	}
	return records, nil
}

// AgentRole constructs a present continuation agent-role fixture. Test-only.
func AgentRole(value string) *string {
	return &value
}

func CompleteChatSettingsState(t testing.TB, agent, supervisor, thinking string, fast, questions, autoCompaction bool) session.ChatSettingsState {
	state, err := session.ChatSettingsStateFromCompleteSettings(agent, session.ChatSettings{Supervisor: supervisor, Thinking: thinking, Fast: fast, Questions: questions, AutoCompaction: autoCompaction})
	if err != nil {
		t.Fatalf("build Chat settings: %v", err)
	}
	return state
}

func CommitChatSettingsTestState(t testing.TB, store *session.Store, update func(*session.ChatSettingsOverrides)) {
	state, err := session.ChatSettingsStateFromMeta(store.Meta())
	if err != nil {
		t.Fatalf("read Chat settings: %v", err)
	}
	settings, err := session.ResolveEffectiveChatSettings(nil, state.Settings, session.ChatSettings{Supervisor: "off", Thinking: "medium", Fast: false, Questions: true, AutoCompaction: true})
	if err != nil {
		t.Fatalf("complete Chat settings: %v", err)
	}
	state.Settings = CompleteChatSettingsState(t, state.AgentSelector(), settings.Supervisor, settings.Thinking, settings.Fast, settings.Questions, settings.AutoCompaction).Settings
	update(state.Settings)
	if _, err := store.CommitChatSettingsState(state); err != nil {
		t.Fatalf("commit Chat settings: %v", err)
	}
}

// Snapshot mirrors the durable session state a test commonly asserts against:
// metadata, the full event history, and conversation freshness.
type Snapshot struct {
	Meta                  session.Meta
	Records               []session.EventRecord
	ConversationFreshness session.ConversationFreshness
}
