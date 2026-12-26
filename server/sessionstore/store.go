package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"core/shared/config"
	"core/shared/invariant"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"

	"github.com/google/uuid"
)

var ErrSessionNotFound = sessioncontract.ErrSessionNotFound

var ErrGoalAgentOverwriteBlocked = errors.New("agent goal set cannot overwrite an active or paused goal")

type GoalAgentOverwriteBlockedError struct {
	Goal GoalState
}

func (e GoalAgentOverwriteBlockedError) Error() string {
	return ErrGoalAgentOverwriteBlocked.Error()
}

func (e GoalAgentOverwriteBlockedError) Unwrap() error {
	return ErrGoalAgentOverwriteBlocked
}

type InvalidSessionCategoryError struct {
	SessionID string
	Category  sessioncontract.SessionCategory
	Err       error
}

func (e InvalidSessionCategoryError) Error() string {
	return fmt.Sprintf("session %q has invalid category %q: %v", e.SessionID, e.Category, e.Err)
}

func (e InvalidSessionCategoryError) Unwrap() error {
	return e.Err
}

type Store struct {
	mu                       sync.Mutex
	mutationMu               sync.Mutex
	contextFactsMu           sync.Mutex
	sessionDir               string
	eventsFP                 string
	meta                     Meta
	shortID                  *runtimeids.SessionShortID
	contextFacts             SessionContextFacts
	initialContextFacts      SessionContextFacts
	persistence              storePersistence
	terminalPersistenceError *IndeterminatePersistenceError
	options                  storeOptions
	materializedEventLog     *materializedRecordLog
	eventLogCreationVersion  *int
	eventLogMaterialization  *eventLogMaterializationSnapshot
}

func eventLogVersionPointer(version int) *int {
	return &version
}

type storePersistence uint8

const (
	storeLazy        storePersistence = iota
	storeInitialized                  // The record store exists; its first metadata write can still be retried.
	storeCommitted
)

// SessionDescriptor identifies an existing Session, optionally pinned to its
// location at launch planning time.
type SessionDescriptor struct {
	sessionID   runtimeids.SessionID
	expectedDir *string
}

func (d SessionDescriptor) Validate() error {
	if d.sessionID.IsZero() {
		return errors.New("session descriptor is required")
	}
	return nil
}

func NewOpenSessionDescriptor(sessionID runtimeids.SessionID) (SessionDescriptor, error) {
	if sessionID.IsZero() {
		return SessionDescriptor{}, errors.New("session id is required")
	}
	return SessionDescriptor{sessionID: sessionID}, nil
}

// NewScopedOpenSessionDescriptor pins an open to the Session's persisted path at planning time.
func NewScopedOpenSessionDescriptor(sessionID runtimeids.SessionID, sessionDir string) (SessionDescriptor, error) {
	if sessionID.IsZero() {
		return SessionDescriptor{}, errors.New("session id is required")
	}
	if !filepath.IsAbs(sessionDir) || filepath.Clean(sessionDir) != sessionDir || filepath.Base(sessionDir) != sessionID.String() {
		return SessionDescriptor{}, errors.New("expected Session directory must be an absolute clean path for the Session ID")
	}
	return SessionDescriptor{sessionID: sessionID, expectedDir: &sessionDir}, nil
}

func (d SessionDescriptor) SessionID() runtimeids.SessionID {
	if err := d.Validate(); err != nil {
		panic(err.Error())
	}
	return d.sessionID
}

func MaterializeSessionDescriptor(persistenceRoot string, descriptor SessionDescriptor, options ...StoreOption) (*Store, error) {
	if err := descriptor.Validate(); err != nil {
		return nil, err
	}
	opts := normalizeStoreOptions(options...)
	return resolveAndOpenPersistedSession(opts, func() (PersistedSessionRecord, error) {
		record, err := resolvePersistedSessionRecord(persistenceRoot, descriptor.sessionID.String(), opts)
		if err != nil || descriptor.expectedDir == nil {
			return record, err
		}
		if record.SessionDir != *descriptor.expectedDir {
			return PersistedSessionRecord{}, fmt.Errorf("%w: Session %q moved after launch planning", ErrSessionNotFound, descriptor.sessionID)
		}
		if _, err := ResolveScopedSessionDir(filepath.Dir(record.SessionDir), descriptor.sessionID.String()); err != nil {
			return PersistedSessionRecord{}, err
		}
		return record, nil
	})
}

func Create(workspaceContainerDir, workspaceContainerName, workspaceRoot string, category sessioncontract.SessionCategory, options ...StoreOption) (*Store, error) {
	s, err := NewLazy(workspaceContainerDir, workspaceContainerName, workspaceRoot, category, options...)
	if err != nil {
		return nil, err
	}
	receipt, err := s.updateMetadata(func(*Meta) (metadataEdit, error) { return persistMetadata, nil })
	if err != nil {
		if s.persistence == storeInitialized && !receipt.Committed && errors.Is(err, ErrMutationDefinitelyUncommitted) {
			return nil, errors.Join(err, s.RemoveDurable())
		}
		return nil, err
	}
	record, err := ResolvePersistedSessionRecord(context.Background(), s.options.resolver, s.meta.SessionID)
	if err != nil {
		return nil, err
	}
	s.shortID = textutil.Pointer(record.ShortID)
	return s, nil
}

func NewLazy(workspaceContainerDir, workspaceContainerName, workspaceRoot string, category sessioncontract.SessionCategory, options ...StoreOption) (*Store, error) {
	return CreationTarget{
		SessionID: runtimeids.NewSessionID(), ContainerDir: workspaceContainerDir, ContainerName: workspaceContainerName,
		WorkspaceRoot: workspaceRoot, Category: category,
	}.newStore(options...)
}

func (target CreationTarget) newStore(options ...StoreOption) (*Store, error) {
	if target.SessionID.IsZero() {
		return nil, errors.New("new session id must be a canonical UUIDv4")
	}
	storeOpts := normalizeStoreOptions(options...)
	validatedCategory, err := sessioncontract.ParseSessionCategory(string(target.Category))
	if err != nil {
		return nil, err
	}
	sid := target.SessionID.String()
	sessionDir := filepath.Join(target.ContainerDir, sid)
	now := storeTimestamp(storeOpts)
	return &Store{
		sessionDir: sessionDir,
		eventsFP:   filepath.Join(sessionDir, eventsFile),
		options:    storeOpts,
		meta: Meta{
			ImageStorageLayout:            textutil.Value(ImageStorageExternalWebP),
			SessionID:                     sid,
			Category:                      sessionCategoryPointer(validatedCategory),
			WorkspaceRoot:                 target.WorkspaceRoot,
			WorkspaceContainer:            target.ContainerName,
			CreatedAt:                     now,
			UpdatedAt:                     now,
			ActiveWorkflowAssignmentState: &ActiveWorkflowAssignmentState{},
		},
		contextFacts:            independentSessionContextFacts(),
		initialContextFacts:     independentSessionContextFacts(),
		persistence:             storeLazy,
		eventLogCreationVersion: eventLogVersionPointer(EventLogVersionV2),
	}, nil
}

func Open(sessionDir string, options ...StoreOption) (*Store, error) {
	storeOpts := normalizeStoreOptions(options...)
	return resolveAndOpenPersistedSession(storeOpts, func() (PersistedSessionRecord, error) {
		return resolvePersistedSessionRecordForDir(sessionDir, storeOpts)
	})
}

func OpenByID(persistenceRoot, sessionID string, options ...StoreOption) (*Store, error) {
	storeOpts := normalizeStoreOptions(options...)
	return resolveAndOpenPersistedSession(storeOpts, func() (PersistedSessionRecord, error) {
		return resolvePersistedSessionRecord(persistenceRoot, sessionID, storeOpts)
	})
}

func resolveAndOpenPersistedSession(storeOpts storeOptions, resolve func() (PersistedSessionRecord, error)) (*Store, error) {
	record, err := resolve()
	if err != nil {
		return nil, err
	}
	return openPersistedSession(record, storeOpts)
}

// OpenResolved opens an authoritative persisted-session record without
// resolving the session identity a second time.
func OpenResolved(record PersistedSessionRecord, options ...StoreOption) (*Store, error) {
	if record.Meta == nil {
		return nil, errResolverRecordMissingMetadata
	}
	if err := validatePersistedSessionRecord(record.Meta.SessionID, record); err != nil {
		return nil, err
	}
	return openPersistedSession(record, normalizeStoreOptions(options...))
}

func openPersistedSession(
	record PersistedSessionRecord,
	storeOpts storeOptions,
) (_ *Store, resultErr error) {
	s := &Store{
		sessionDir:              record.SessionDir,
		eventsFP:                filepath.Join(record.SessionDir, eventsFile),
		persistence:             storeCommitted,
		options:                 storeOpts,
		eventLogCreationVersion: eventLogVersionPointer(EventLogVersionV2),
	}
	if record.Meta == nil {
		return nil, ErrPersistedSessionResolverRequired
	}
	s.meta = cloneMeta(*record.Meta)
	s.shortID = textutil.Pointer(record.ShortID)
	s.contextFacts = normalizeSessionContextFacts(record.ContextFacts)
	s.initialContextFacts = s.contextFacts.Clone()
	if err := normalizeMetaContinuation(&s.meta); err != nil {
		return nil, fmt.Errorf("validate session continuation: %w", err)
	}
	if err := normalizeMetaChatSettings(&s.meta); err != nil {
		return nil, fmt.Errorf("validate session Chat settings: %w", err)
	}
	if s.meta.ActiveWorkflowAssignment != nil {
		assignment, err := normalizeMessageRecord(*s.meta.ActiveWorkflowAssignment)
		if err != nil {
			return nil, fmt.Errorf("validate active workflow assignment: %w", err)
		}
		s.meta.ActiveWorkflowAssignment = &assignment
	}
	if err := normalizeMetaWorktreeReminder(&s.meta); err != nil {
		return nil, fmt.Errorf("validate session worktree context: %w", err)
	}
	if err := normalizeMetaSessionRebindReminder(&s.meta); err != nil {
		return nil, fmt.Errorf("validate session rebind reminder: %w", err)
	}
	if err := validateMetaCategory(&s.meta); err != nil {
		return nil, err
	}
	release, err := storeOpts.records.LockMutation(recordLocationFor(record))
	if err != nil {
		return nil, err
	}
	defer joinRecordMutationRelease(&resultErr, release)

	return s, nil
}

func resolvePersistedSessionRecord(persistenceRoot, sessionID string, storeOpts storeOptions) (PersistedSessionRecord, error) {
	root := strings.TrimSpace(persistenceRoot)
	if root == "" {
		return PersistedSessionRecord{}, errors.New("persistence root is required")
	}
	return ResolvePersistedSessionRecord(context.Background(), storeOpts.resolver, sessionID)
}

func resolvePersistedSessionMetaForDir(sessionDir string, storeOpts storeOptions) (*Meta, error) {
	record, err := resolvePersistedSessionRecordForDir(sessionDir, storeOpts)
	if err != nil {
		return nil, err
	}
	return record.Meta, nil
}

func resolvePersistedSessionRecordForDir(sessionDir string, storeOpts storeOptions) (PersistedSessionRecord, error) {
	if storeOpts.resolver == nil {
		return PersistedSessionRecord{}, ErrPersistedSessionResolverRequired
	}
	cleanDir := filepath.Clean(sessionDir)
	sessionID := filepath.Base(cleanDir)
	record, err := storeOpts.resolver.ResolvePersistedSession(context.Background(), sessionID)
	if err != nil {
		return PersistedSessionRecord{}, err
	}
	if err := validatePersistedSessionRecord(sessionID, record); err != nil {
		return PersistedSessionRecord{}, err
	}
	if err := validatePersistedSessionDir(cleanDir, record.SessionDir); err != nil {
		return PersistedSessionRecord{}, fmt.Errorf(
			"session %q scoped dir %q does not match authoritative dir %q: %w",
			sessionID,
			cleanDir,
			record.SessionDir,
			errResolverRecordSessionDirMismatch,
		)
	}
	return record, nil
}

func validatePersistedSessionRecord(sessionID string, record PersistedSessionRecord) error {
	id := strings.TrimSpace(sessionID)
	if strings.TrimSpace(record.SessionDir) == "" {
		return fmt.Errorf("session %q: %w", id, errResolverRecordMissingSessionDir)
	}
	if !filepath.IsAbs(record.SessionDir) || filepath.Clean(record.SessionDir) != record.SessionDir {
		return fmt.Errorf("session %q: %w", id, errResolverRecordRelativeSessionDir)
	}
	if record.Meta == nil {
		return fmt.Errorf("session %q: %w", id, errResolverRecordMissingMetadata)
	}
	if strings.TrimSpace(record.Meta.SessionID) == "" {
		return fmt.Errorf("session %q: %w", id, errResolverRecordMissingSessionID)
	}
	if _, err := runtimeids.ParseSessionID(record.Meta.SessionID); err != nil {
		return fmt.Errorf("persisted Session identity: %w", err)
	}
	if record.Meta.SessionID != id {
		return fmt.Errorf(
			"requested session %q resolved metadata for session %q: %w",
			id,
			record.Meta.SessionID,
			errResolverRecordSessionIDMismatch,
		)
	}
	if layout := record.Meta.ImageStorageLayout; layout != nil && *layout != ImageStorageExternalWebP {
		return fmt.Errorf("session %q: unsupported image storage layout %q", id, *layout)
	}
	return nil
}

func (s *Store) Dir() string {
	if s == nil {
		panic("session store dir: store is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionDir
}

type ArtifactRelocationTarget struct {
	SessionDir         string
	WorkspaceRoot      string
	WorkspaceContainer string
	UpdatedAt          time.Time
	RebindReminder     *SessionRebindReminder
	WorktreeReminder   *WorktreeReminderState
}

func (s *Store) RunArtifactRelocation(target ArtifactRelocationTarget, relocate func() error) error {
	if s == nil {
		return errors.New("session store is required")
	}
	if relocate == nil {
		return errors.New("session artifact relocation callback is required")
	}
	target.SessionDir = filepath.Clean(strings.TrimSpace(target.SessionDir))
	target.WorkspaceRoot = strings.TrimSpace(target.WorkspaceRoot)
	target.WorkspaceContainer = strings.TrimSpace(target.WorkspaceContainer)
	if target.SessionDir == "." || !filepath.IsAbs(target.SessionDir) {
		return errors.New("session relocation target dir must be absolute")
	}
	if target.WorkspaceRoot == "" {
		return errors.New("session relocation workspace root is required")
	}
	if target.WorkspaceContainer == "" {
		return errors.New("session relocation workspace container is required")
	}
	if target.UpdatedAt.IsZero() {
		return errors.New("session relocation updated time is required")
	}
	target.UpdatedAt = target.UpdatedAt.UTC()
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminalPersistenceError != nil {
		return s.terminalPersistenceError
	}
	sessionID := strings.TrimSpace(s.meta.SessionID)
	if sessionID == "" {
		return errors.New("session id is required")
	}
	if filepath.Base(target.SessionDir) != sessionID {
		return fmt.Errorf("session relocation target %q does not end with session id %q", target.SessionDir, sessionID)
	}
	if err := relocate(); err != nil {
		return err
	}
	s.sessionDir = target.SessionDir
	s.eventsFP = filepath.Join(target.SessionDir, eventsFile)
	if s.materializedEventLog != nil {
		s.materializedEventLog.snapshot = s.materializedEventLog.snapshot.Relocated(target.SessionDir)
	}
	s.meta.WorkspaceRoot = target.WorkspaceRoot
	s.meta.WorkspaceContainer = target.WorkspaceContainer
	s.meta.WorktreeReminder = CloneWorktreeReminderState(target.WorktreeReminder)
	if target.RebindReminder != nil {
		s.meta.RebindReminder = CloneSessionRebindReminder(target.RebindReminder)
	}
	s.meta.UpdatedAt = target.UpdatedAt
	return nil
}

// RemoveDurable deletes this session's on-disk artifacts after a failed
// creation flow and returns the store to a non-durable state.
func (s *Store) RemoveDurable() error {
	if s == nil {
		return errors.New("session store is required")
	}
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminalPersistenceError != nil {
		return s.terminalPersistenceError
	}
	if strings.TrimSpace(s.sessionDir) == "" {
		return errors.New("session dir is required")
	}
	if filepath.Base(s.sessionDir) != strings.TrimSpace(s.meta.SessionID) {
		return fmt.Errorf("session dir %q does not match session id %q", s.sessionDir, s.meta.SessionID)
	}
	if err := os.RemoveAll(s.sessionDir); err != nil {
		return fmt.Errorf("remove session dir: %w", err)
	}
	s.persistence = storeLazy
	s.materializedEventLog = nil
	s.eventLogMaterialization = nil
	return nil
}

func (s *Store) Identity() runtimeids.SessionIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := runtimeids.ParseSessionID(s.meta.SessionID)
	if err != nil {
		panic(err)
	}
	return runtimeids.SessionIdentity{ID: id, ShortID: textutil.Pointer(s.shortID)}
}

func (s *Store) Meta() Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneMeta(s.meta)
}

func (s *Store) PromptFacingMetadataSnapshot() PromptFacingMetadataSnapshot {
	meta := s.Meta()
	if meta.ChatSettings != nil {
		meta.ChatSettings.Thinking = nil
	}
	return PromptFacingMetadataSnapshot{
		ConnectionID:                  meta.ConnectionID,
		Name:                          meta.Name,
		FirstPromptPreview:            meta.FirstPromptPreview,
		Continuation:                  cloneContinuationContext(meta.Continuation),
		ChatSettings:                  cloneChatSettingsOverrides(meta.ChatSettings),
		Locked:                        cloneLockedContract(meta.Locked),
		WorkflowSnapshot:              cloneWorkflowSnapshot(meta.WorkflowSnapshot),
		ActiveWorkflowAssignment:      cloneMessageRecord(meta.ActiveWorkflowAssignment),
		ActiveWorkflowAssignmentState: cloneActiveWorkflowAssignmentState(meta.ActiveWorkflowAssignmentState),
	}
}

func (s *Store) RestorePromptFacingMetadata(snapshot PromptFacingMetadataSnapshot) error {
	return s.mutateAndPersist(func(meta *Meta) error {
		meta.Name = textutil.Pointer(snapshot.Name)
		meta.ConnectionID = textutil.Pointer(snapshot.ConnectionID)
		meta.FirstPromptPreview = snapshot.FirstPromptPreview
		meta.Continuation = cloneContinuationContext(snapshot.Continuation)
		settings := cloneChatSettingsOverrides(snapshot.ChatSettings)
		if meta.ChatSettings != nil && meta.ChatSettings.Thinking != nil {
			if settings == nil {
				settings = &ChatSettingsOverrides{}
			}
			settings.Thinking = meta.ChatSettings.Thinking
		}
		meta.ChatSettings = settings
		meta.Locked = cloneLockedContract(snapshot.Locked)
		meta.WorkflowSnapshot = cloneWorkflowSnapshot(snapshot.WorkflowSnapshot)
		meta.ActiveWorkflowAssignment = cloneMessageRecord(snapshot.ActiveWorkflowAssignment)
		meta.ActiveWorkflowAssignmentState = cloneActiveWorkflowAssignmentState(snapshot.ActiveWorkflowAssignmentState)
		meta.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func (s *Store) mutateAndPersist(mutator func(*Meta) error) error {
	_, err := s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		if err := s.requireMetadataPersistenceLocked(); err != nil {
			return metadataUnchanged, err
		}
		return persistMetadata, mutator(next)
	})
	return err
}

type metadataEdit uint8

const (
	metadataUnchanged metadataEdit = iota
	publishLazyMetadata
	persistMetadata
)

func (s *Store) updateMetadata(edit func(*Meta) (metadataEdit, error)) (CommitReceipt, error) {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	next := cloneMeta(s.meta)
	action, err := edit(&next)
	if err != nil || action == metadataUnchanged {
		s.mu.Unlock()
		return CommitReceipt{}, err
	}
	if action == publishLazyMetadata && s.persistence == storeLazy {
		s.meta = next
		s.mu.Unlock()
		return CommitReceipt{}, nil
	}
	if err := s.requireMetadataPersistenceLocked(); err != nil {
		s.mu.Unlock()
		return CommitReceipt{}, err
	}
	return s.commitMetadataLocked(next, nil)
}

// The writer owns mutationMu through publication. Release mu during persistence
// so readers can still use the last committed metadata and log snapshot.
func (s *Store) commitMetadataLocked(next Meta, publishLog func()) (CommitReceipt, error) {
	if err := s.ensurePersistedLocked(); err != nil {
		s.mu.Unlock()
		return CommitReceipt{}, DefinitelyUncommittedMutation(err)
	}
	// Inputs to an edit and the observer can both retain nested pointers.
	next = cloneMeta(next)
	snapshot := PersistedStoreSnapshot{SessionDir: s.sessionDir, Meta: cloneMeta(next), ContextFacts: s.initialContextFacts.Clone()}
	s.mu.Unlock()
	receipt, err := s.options.observer.ObservePersistedStore(context.Background(), snapshot)
	if !receipt.Committed {
		if err == nil {
			err = errors.New("metadata persistence returned without committing")
		}
		if !errors.Is(err, ErrMutationDefinitelyUncommitted) {
			s.mu.Lock()
			if s.terminalPersistenceError == nil {
				s.terminalPersistenceError = &IndeterminatePersistenceError{Cause: err}
			}
			err = s.terminalPersistenceError
			s.mu.Unlock()
			invariant.NewPolicy().Check(false, invariant.FailureDiagnostic(invariant.ScopeSessionPersistence, "commit_metadata_snapshot", err))
		}
		return receipt, err
	}
	s.mu.Lock()
	if publishLog != nil {
		publishLog()
	}
	s.meta = next
	s.persistence = storeCommitted
	s.mu.Unlock()
	return receipt, err
}

func (s *Store) mutateLockedContractWithCommitStatus(mutator func(*LockedContract)) (LockedContractMutationResult, error) {
	if mutator == nil {
		return LockedContractMutationResult{}, nil
	}
	var previous, updated *LockedContract
	receipt, err := s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		if next.Locked == nil {
			return metadataUnchanged, nil
		}
		if err := s.requireMetadataPersistenceLocked(); err != nil {
			return metadataUnchanged, err
		}
		previous = cloneLockedContract(next.Locked)
		mutator(next.Locked)
		next.UpdatedAt = time.Now().UTC()
		updated = cloneLockedContract(next.Locked)
		return persistMetadata, nil
	})
	if receipt.Committed {
		previous = updated
	}
	return LockedContractMutationResult{CommitReceipt: receipt, Locked: previous}, err
}

func (s *Store) EnsureDurable() error {
	if s == nil {
		return errors.New("session store is required")
	}
	return s.mutateAndPersist(func(*Meta) error { return nil })
}

type NameMutationResult struct {
	CommitReceipt
	Changed bool
}

func (s *Store) SetName(name *string) error {
	_, err := s.MutateName(name)
	return err
}

func (s *Store) MutateName(name *string) (NameMutationResult, error) {
	return s.mutateName(name, false)
}

func (s *Store) MutateNameIfUnnamed(name string) (NameMutationResult, error) {
	return s.mutateName(&name, true)
}

func (s *Store) mutateName(name *string, onlyUnnamed bool) (NameMutationResult, error) {
	normalized, err := sessioncontract.NormalizeSessionName(name)
	if err != nil {
		return NameMutationResult{}, err
	}
	receipt, err := s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		if onlyUnnamed && next.Name != nil || textutil.EqualOptional(next.Name, normalized) {
			return metadataUnchanged, nil
		}
		next.Name = normalized
		next.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return NameMutationResult{CommitReceipt: receipt, Changed: receipt.Committed}, err
}

func (s *Store) SetListingMetadata(name *string, firstPromptPreview string) error {
	normalized, err := sessioncontract.NormalizeSessionName(name)
	if err != nil {
		return err
	}
	return s.mutateAndPersist(func(meta *Meta) error {
		meta.Name = normalized
		meta.FirstPromptPreview = normalizeFirstPromptPreview(firstPromptPreview)
		meta.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func (s *Store) SetWorkspaceRoot(workspaceRoot string) error {
	trimmedWorkspaceRoot := strings.TrimSpace(workspaceRoot)
	if trimmedWorkspaceRoot == "" {
		return errors.New("workspace root is required")
	}
	return s.mutateAndPersist(func(meta *Meta) error {
		meta.WorkspaceRoot = trimmedWorkspaceRoot
		meta.UpdatedAt = time.Now().UTC()
		return nil
	})
}

type ProtectedInputDraftUpdate struct {
	Text *string
}

func (s *Store) SetInputDraft(inputDraft string, protectedUpdate *ProtectedInputDraftUpdate) error {
	_, err := s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		protected := next.ProtectedInputDraft
		if protectedUpdate != nil {
			protected = protectedUpdate.Text
		}
		if next.InputDraft == inputDraft && textutil.EqualOptional(protected, next.ProtectedInputDraft) && s.persistence != storeInitialized {
			return metadataUnchanged, nil
		}
		if err := s.requireMetadataPersistenceLocked(); err != nil {
			return metadataUnchanged, err
		}
		next.InputDraft = inputDraft
		next.ProtectedInputDraft = textutil.Pointer(protected)
		next.UpdatedAt = time.Now().UTC()
		if inputDraft == "" && protected == nil {
			return publishLazyMetadata, nil
		}
		return persistMetadata, nil
	})
	return err
}

func (s *Store) SetHeadlessActive(active bool) error {
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.HeadlessActive == active && s.persistence != storeInitialized {
			return metadataUnchanged, nil
		}

		meta.HeadlessActive = active
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func (s *Store) PromoteSubagentToMain() (bool, error) {
	receipt, err := s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		if next.Category == nil || *next.Category == sessioncontract.SessionCategoryMain {
			return metadataUnchanged, nil
		}
		if *next.Category != sessioncontract.SessionCategorySubagent {
			category := *next.Category
			_, err := sessioncontract.ParseSessionCategory(string(category))
			if err == nil {
				panic(fmt.Sprintf("unsupported session category %q passed category validation", category))
			}
			return metadataUnchanged, InvalidSessionCategoryError{SessionID: next.SessionID, Category: category, Err: err}
		}
		next.Category = textutil.Value(sessioncontract.SessionCategoryMain)
		next.UpdatedAt = storeTimestamp(s.options)
		return persistMetadata, nil
	})
	return receipt.Committed, err
}

func sessionCategoryPointer(category sessioncontract.SessionCategory) *sessioncontract.SessionCategory {
	return &category
}

func validateMetaCategory(meta *Meta) error {
	if meta == nil || meta.Category == nil {
		return nil
	}
	raw := string(*meta.Category)
	category, err := sessioncontract.ParseSessionCategory(raw)
	if err != nil {
		return InvalidSessionCategoryError{SessionID: meta.SessionID, Category: *meta.Category, Err: err}
	}
	meta.Category = sessionCategoryPointer(category)
	return nil
}

func (s *Store) SetCompactionSoonReminderIssued(issued bool) error {
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.CompactionSoonReminderIssued == issued && s.persistence != storeInitialized {
			return metadataUnchanged, nil
		}

		meta.CompactionSoonReminderIssued = issued
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func (s *Store) SetWorktreeReminderState(state *WorktreeReminderState) error {
	var nextState *WorktreeReminderState
	if state != nil {
		normalized, err := NormalizeWorktreeReminderState(*state)
		if err != nil {
			return err
		}
		nextState = &normalized
	}
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.WorktreeReminder != nil && nextState != nil && WorktreeReminderTargetEqual(*meta.WorktreeReminder, *nextState) {
			nextState.ContextID = cloneUUID(meta.WorktreeReminder.ContextID)
		} else if nextState != nil && nextState.ContextID == nil {
			contextID := uuid.New()
			nextState.ContextID = &contextID
		}
		statesEqual := meta.WorktreeReminder == nil && nextState == nil
		if meta.WorktreeReminder != nil && nextState != nil {
			statesEqual = WorktreeReminderStateEqual(*meta.WorktreeReminder, *nextState)
		}
		if statesEqual && s.persistence != storeInitialized {
			return metadataUnchanged, nil
		}

		meta.WorktreeReminder = CloneWorktreeReminderState(nextState)
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func normalizeMetaWorktreeReminder(meta *Meta) error {
	if meta == nil || meta.WorktreeReminder == nil {
		return nil
	}
	normalized, err := NormalizeWorktreeReminderState(*meta.WorktreeReminder)
	if err != nil {
		return err
	}
	meta.WorktreeReminder = &normalized
	return nil
}

func (s *Store) SetSessionRebindReminder(reminder *SessionRebindReminder) error {
	var next *SessionRebindReminder
	if reminder != nil {
		normalized, err := NormalizeSessionRebindReminder(*reminder)
		if err != nil {
			return err
		}
		next = &normalized
	}
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		statesEqual := meta.RebindReminder == nil && next == nil
		if meta.RebindReminder != nil && next != nil {
			statesEqual = SessionRebindReminderEqual(*meta.RebindReminder, *next)
		}
		if statesEqual && s.persistence != storeInitialized {
			return metadataUnchanged, nil
		}

		meta.RebindReminder = CloneSessionRebindReminder(next)
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func normalizeMetaSessionRebindReminder(meta *Meta) error {
	if meta == nil || meta.RebindReminder == nil {
		return nil
	}
	normalized, err := NormalizeSessionRebindReminder(*meta.RebindReminder)
	if err != nil {
		return err
	}
	meta.RebindReminder = &normalized
	return nil
}

func (s *Store) SetGoal(objective string, actor GoalActor) (GoalState, CommitReceipt, error) {
	return s.changeGoal(func(next *Meta) (GoalState, bool, error) {
		goal, err := prepareActiveGoalState(GoalState{Objective: objective}, actor, next.Goal, storeTimestamp(s.options))
		next.Goal = cloneGoalState(&goal)
		return goal, true, err
	})
}

func (s *Store) ValidateGoalSet(objective string, actor GoalActor) error {
	s.mutationMu.Lock()
	defer s.mutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := prepareActiveGoalState(
		GoalState{Objective: objective},
		actor,
		s.meta.Goal,
		storeTimestamp(s.options),
	)
	return err
}

func (s *Store) SetGoalStatus(status GoalStatus, actor GoalActor) (GoalState, bool, CommitReceipt, error) {
	return s.transitionGoalStatus(status, actor, nil)
}

func (s *Store) CompleteGoalIfActive(expectedID string, actor GoalActor) (GoalState, bool, CommitReceipt, error) {
	return s.transitionGoalStatus(GoalStatusComplete, actor, func(current GoalState) bool {
		return current.ID == expectedID && current.Status == GoalStatusActive
	})
}

func (s *Store) transitionGoalStatus(
	status GoalStatus,
	actor GoalActor,
	allow func(GoalState) bool,
) (GoalState, bool, CommitReceipt, error) {
	goal, receipt, err := s.changeGoal(func(next *Meta) (GoalState, bool, error) {
		goal, transitioned, err := prepareGoalStatusState(next.Goal, status, actor, allow, storeTimestamp(s.options))
		if transitioned {
			next.Goal = cloneGoalState(&goal)
		}
		return goal, transitioned, err
	})
	return goal, receipt.Committed, receipt, err
}

func (s *Store) ClearGoal(actor GoalActor) (GoalState, CommitReceipt, error) {
	return s.changeGoal(func(next *Meta) (GoalState, bool, error) {
		goal, err := prepareGoalClearState(next.Goal, actor)
		next.Goal = nil
		return goal, true, err
	})
}

func (s *Store) changeGoal(change func(*Meta) (GoalState, bool, error)) (GoalState, CommitReceipt, error) {
	var goal GoalState
	receipt, err := s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		result, changed, err := change(next)
		goal = result
		if changed && err == nil {
			if err := s.requireMetadataPersistenceLocked(); err != nil {
				return metadataUnchanged, DefinitelyUncommittedMutation(err)
			}
			next.UpdatedAt = storeTimestamp(s.options)
		}
		if !changed {
			return metadataUnchanged, err
		}
		return persistMetadata, err
	})
	if err != nil && !receipt.Committed {
		return GoalState{}, receipt, err
	}
	return goal, receipt, err
}

func prepareActiveGoalState(
	goal GoalState,
	actor GoalActor,
	current *GoalState,
	now time.Time,
) (GoalState, error) {
	goal.Objective = strings.TrimSpace(goal.Objective)
	goal.ID = strings.TrimSpace(goal.ID)
	if goal.ID == "" {
		goal.ID = uuid.NewString()
	}
	goal.Status = GoalStatusActive
	normalizedActor := normalizeGoalActor(actor)
	current = cloneGoalState(current)
	if normalizedActor == GoalActorAgent && current != nil && current.Status != GoalStatusComplete {
		return GoalState{}, GoalAgentOverwriteBlockedError{Goal: *current}
	}
	if goal.CreatedAt.IsZero() {
		goal.CreatedAt = now
	}
	if goal.UpdatedAt.IsZero() {
		goal.UpdatedAt = goal.CreatedAt
	}
	goal.CreatedAt = goal.CreatedAt.UTC().Round(0)
	goal.UpdatedAt = goal.UpdatedAt.UTC().Round(0)
	return goal, nil
}

func prepareGoalStatusState(
	current *GoalState,
	status GoalStatus,
	actor GoalActor,
	allow func(GoalState) bool,
	now time.Time,
) (GoalState, bool, error) {
	normalizedStatus, err := normalizeGoalStatus(status)
	if err != nil {
		return GoalState{}, false, err
	}
	current = cloneGoalState(current)
	if current == nil {
		if allow != nil {
			return GoalState{}, false, nil
		}
		return GoalState{}, false, errors.New("goal is not set")
	}
	if allow != nil && !allow(*current) {
		return GoalState{}, false, nil
	}
	current.Status = normalizedStatus
	current.UpdatedAt = now.UTC().Round(0)
	return *current, true, nil
}

func prepareGoalClearState(current *GoalState, actor GoalActor) (GoalState, error) {
	current = cloneGoalState(current)
	if current == nil {
		return GoalState{}, errors.New("goal is not set")
	}
	return *current, nil
}

func storeTimestamp(options storeOptions) time.Time {
	now := time.Now().UTC()
	if options.now != nil {
		now = options.now()
	}
	return now.UTC().Round(0)
}

func (s *Store) SetUsageState(state *UsageState) (CommitReceipt, error) {
	normalized := normalizeUsageState(state)
	receipt, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if usageStatesEqual(meta.UsageState, normalized) && s.persistence != storeInitialized {
			return metadataUnchanged, nil
		}

		meta.UsageState = normalized
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	if err == nil {
		receipt.Committed = true
	}
	return receipt, err
}

func (s *Store) SetConnectionID(id config.ConnectionID) error {
	if _, err := config.ParseConnectionID(string(id)); err != nil {
		return err
	}
	return s.mutateAndPersist(func(meta *Meta) error {
		meta.ConnectionID = &id
		return nil
	})
}

func (s *Store) SetContinuationContext(ctx ContinuationContext) error {
	normalized, err := NormalizeContinuationContext(ctx)
	if err != nil {
		return err
	}
	_, err = s.updateMetadata(func(next *Meta) (metadataEdit, error) {
		next.Continuation = normalized
		next.UpdatedAt = time.Now().UTC()
		return publishLazyMetadata, nil
	})
	return err
}

func (s *Store) MarkGeneratedRecoveredWarningIssued() error {
	return s.mutateAndPersist(func(meta *Meta) error {
		meta.GeneratedRecoveredWarningIssued = true
		meta.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func (s *Store) MarkModelDispatchLocked(contract LockedContract) error {
	return s.mutateAndPersist(func(meta *Meta) error {
		meta.ModelRequestCount++
		if meta.Locked == nil {
			contract.EnabledTools = append([]string(nil), contract.EnabledTools...)
			contract.HasEnabledTools = true
			contract.LockedAt = time.Now().UTC()
			meta.Locked = &contract
		}
		meta.UpdatedAt = time.Now().UTC()
		return nil
	})
}

func (s *Store) BackfillLockedProviderContract(contract LockedProviderCapabilities) error {
	if strings.TrimSpace(contract.ProviderID) == "" {
		return nil
	}
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.Locked == nil || strings.TrimSpace(meta.Locked.ProviderContract.ProviderID) != "" {
			return metadataUnchanged, nil
		}

		meta.Locked.ProviderContract = contract
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func (s *Store) BackfillLockedSystemPrompt(systemPrompt string) error {
	trimmed := strings.TrimSpace(systemPrompt)
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.Locked == nil || meta.Locked.HasSystemPrompt {
			return metadataUnchanged, nil
		}

		meta.Locked.SystemPrompt = trimmed
		meta.Locked.HasSystemPrompt = true
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func (s *Store) BackfillLockedReviewerPrompt(reviewerPrompt string) error {
	trimmed := strings.TrimSpace(reviewerPrompt)
	_, err := s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.Locked == nil || meta.Locked.HasReviewerPrompt {
			return metadataUnchanged, nil
		}

		meta.Locked.ReviewerPrompt = trimmed
		meta.Locked.HasReviewerPrompt = true
		meta.UpdatedAt = time.Now().UTC()
		return persistMetadata, nil
	})
	return err
}

func (s *Store) RefreshLockedMainPromptSnapshot(snapshot LockedMainPromptSnapshot) (LockedContractMutationResult, error) {
	return s.mutateLockedContractWithCommitStatus(func(locked *LockedContract) {
		snapshot.SystemPrompt = strings.TrimSpace(snapshot.SystemPrompt)
		snapshot.ToolPreambles = textutil.Pointer(snapshot.ToolPreambles)
		*locked = locked.WithMainPromptSnapshot(snapshot)
	})
}

func (s *Store) RefreshLockedReviewerPromptSnapshot(snapshot LockedReviewerPromptSnapshot) (LockedContractMutationResult, error) {
	return s.mutateLockedContractWithCommitStatus(func(locked *LockedContract) {
		snapshot.ReviewerPrompt = strings.TrimSpace(snapshot.ReviewerPrompt)
		*locked = locked.WithReviewerPromptSnapshot(snapshot)
	})
}

func (s *Store) BackfillLockedRequestShape(fields LockedRequestShapeBackfill) (LockedContractMutationResult, error) {
	return s.mutateLockedContractWithCommitStatus(func(locked *LockedContract) {
		fields.WebSearchMode = strings.TrimSpace(fields.WebSearchMode)
		*locked = locked.WithRequestShape(fields)
	})
}

func (s *Store) ensurePersistedLocked() error {
	if s.persistence != storeLazy {
		return nil
	}
	if err := os.MkdirAll(s.sessionDir, 0o755); err != nil {
		return fmt.Errorf("create session dir: %w", err)
	}
	if err := s.options.records.Initialize(s.recordLocationLocked()); err != nil {
		return err
	}
	s.persistence = storeInitialized
	return nil
}

func (s *Store) requireMetadataPersistenceLocked() error {
	if s.terminalPersistenceError != nil {
		return s.terminalPersistenceError
	}
	if s.options.observer == nil {
		return errPersistenceObserverRequired
	}
	return nil
}

func normalizeUsageState(state *UsageState) *UsageState {
	if state == nil {
		return nil
	}
	normalized := *state
	normalized.InputTokens = textutil.Pointer(state.InputTokens)
	normalized.OutputTokens = textutil.Pointer(state.OutputTokens)
	normalized.CachedInputTokens = textutil.Pointer(state.CachedInputTokens)
	normalized.ReportedContextTokens = textutil.Pointer(state.ReportedContextTokens)
	if normalized.InputTokens != nil && *normalized.InputTokens < 0 {
		*normalized.InputTokens = 0
	}
	if normalized.OutputTokens != nil && *normalized.OutputTokens < 0 {
		*normalized.OutputTokens = 0
	}
	if normalized.WindowTokens < 0 {
		normalized.WindowTokens = 0
	}
	if normalized.CachedInputTokens != nil && *normalized.CachedInputTokens < 0 {
		*normalized.CachedInputTokens = 0
	}
	if normalized.CachedInputTokens != nil && normalized.InputTokens != nil && *normalized.CachedInputTokens > *normalized.InputTokens {
		*normalized.CachedInputTokens = *normalized.InputTokens
	}
	if normalized.EstimatedProviderTokens < 0 {
		normalized.EstimatedProviderTokens = 0
	}
	if normalized.TotalInputTokens < 0 {
		normalized.TotalInputTokens = 0
	}
	if normalized.TotalCachedInputTokens < 0 {
		normalized.TotalCachedInputTokens = 0
	}
	if normalized.TotalCachedInputTokens > normalized.TotalInputTokens {
		normalized.TotalCachedInputTokens = normalized.TotalInputTokens
	}
	if normalized.InputTokens == nil && normalized.OutputTokens == nil && normalized.WindowTokens == 0 && normalized.CachedInputTokens == nil && normalized.ReportedContextTokens == nil && normalized.EstimatedProviderTokens == 0 && normalized.TotalInputTokens == 0 && normalized.TotalCachedInputTokens == 0 {
		return nil
	}
	return &normalized
}

func usageStatesEqual(left, right *UsageState) bool {
	left = normalizeUsageState(left)
	right = normalizeUsageState(right)
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return textutil.EqualOptional(left.InputTokens, right.InputTokens) &&
		textutil.EqualOptional(left.OutputTokens, right.OutputTokens) &&
		textutil.EqualOptional(left.CachedInputTokens, right.CachedInputTokens) &&
		textutil.EqualOptional(left.ReportedContextTokens, right.ReportedContextTokens) &&
		left.WindowTokens == right.WindowTokens &&
		left.EstimatedProviderTokens == right.EstimatedProviderTokens &&
		left.TotalInputTokens == right.TotalInputTokens &&
		left.TotalCachedInputTokens == right.TotalCachedInputTokens
}
