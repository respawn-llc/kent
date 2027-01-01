package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"core/shared/fileinstall"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

// CreationPlan grants artifact creation for a new or committed unstarted
// identity. Opening an ordinary persisted Session never grants this capability.
type CreationPlan struct {
	snapshot     PersistedStoreSnapshot
	clone        *cloneCreation
	creationName *CreationNameCandidate
}

func (p CreationPlan) validate() error {
	if p.snapshot.Meta.SessionID == "" {
		return errors.New("Session creation plan is required")
	}
	return nil
}

type CreationTarget struct {
	SessionID     runtimeids.SessionID
	ContainerDir  string
	ContainerName string
	WorkspaceRoot string
	Category      sessioncontract.SessionCategory
}

type cloneCreation struct {
	source   SessionDescriptor
	thinking ForkThinking
}

// ResumeCreation reconstructs an unstarted Session's creation capability from
// its committed facts. Missing files alone never authorize recreating history.
// An existing event log returns no plan and remains owned by ordinary opening.
func ResumeCreation(record PersistedSessionRecord, source *PersistedSessionRecord, thinking ForkThinking) (*CreationPlan, error) {
	if record.Meta == nil {
		return nil, errResolverRecordMissingMetadata
	}
	meta := record.Meta
	if err := validatePersistedSessionRecord(meta.SessionID, record); err != nil {
		return nil, err
	}
	if meta.LastSequence != 0 || meta.ConversationEstablished || meta.ModelRequestCount != 0 {
		return nil, errors.New("cannot recreate an established Session")
	}
	if _, err := os.Lstat(filepath.Join(record.SessionDir, eventsFile)); err == nil {
		return nil, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	id, err := runtimeids.ParseSessionID(meta.SessionID)
	if err != nil {
		return nil, err
	}
	if meta.Category == nil {
		return nil, errors.New("Session creation requires a category")
	}
	if _, err := sessioncontract.ParseSessionCategory(string(*meta.Category)); err != nil {
		return nil, err
	}
	plan := CreationPlan{
		snapshot: PersistedStoreSnapshot{
			SessionDir: record.SessionDir, Meta: cloneMeta(*meta), ContextFacts: record.ContextFacts.Clone(),
		},
	}
	if meta.PreviousSessionID != nil {
		if source == nil {
			return nil, errors.New("clone source record is required")
		}
		plan.clone, err = prepareCloneSource(id, *meta.PreviousSessionID, *source, thinking)
		if err != nil {
			return nil, err
		}
	}
	return &plan, nil
}

// PrepareClone captures source identity and metadata without opening history.
// Startup acquires the source Store for the existing bounded replay.
func PrepareClone(target CreationTarget, source PersistedSessionRecord, name *string, thinking ForkThinking, options ...StoreOption) (CreationPlan, error) {
	if source.Meta == nil {
		return CreationPlan{}, errResolverRecordMissingMetadata
	}
	sourceID, err := runtimeids.ParseSessionID(source.Meta.SessionID)
	if err != nil {
		return CreationPlan{}, err
	}
	clone, err := prepareCloneSource(target.SessionID, sourceID, source, thinking)
	if err != nil {
		return CreationPlan{}, err
	}
	plan, err := PrepareCreation(CreationRequest{
		Target: target, Source: CreationContextSourceFromMeta(*source.Meta),
		SourceKind:     SessionCreationSourcePreviousSession,
		ContextOptions: ChildContextOptions{},
	}, options...)
	if err != nil {
		return CreationPlan{}, err
	}
	plan.snapshot.Meta.ParentAgentSessionID = textutil.Pointer(source.Meta.ParentAgentSessionID)
	plan.snapshot.Meta.Name, err = sessioncontract.NormalizeSessionName(name)
	if err != nil {
		return CreationPlan{}, err
	}
	plan.snapshot.Meta.ChatSettings = &ChatSettingsOverrides{Thinking: textutil.Value(thinking.Desired)}
	if thinking.PreserveNativeUpdates {
		plan.snapshot.Meta.OriginalThinkingEffort = textutil.Pointer(source.Meta.OriginalThinkingEffort)
	}
	plan.clone = clone
	return plan, nil
}

func prepareCloneSource(childID, sourceID runtimeids.SessionID, source PersistedSessionRecord, thinking ForkThinking) (*cloneCreation, error) {
	if childID == sourceID {
		return nil, errors.New("clone source and child identities must differ")
	}
	if err := ValidateOriginalThinkingEffort(&thinking.Desired); err != nil {
		return nil, err
	}
	if err := validatePersistedSessionRecord(sourceID.String(), source); err != nil {
		return nil, err
	}
	descriptor, err := NewScopedOpenSessionDescriptor(sourceID, source.SessionDir)
	if err != nil {
		return nil, err
	}
	return &cloneCreation{source: descriptor, thinking: thinking}, nil
}

type CreationRequest struct {
	Target         CreationTarget
	Source         CreationContextSource
	SourceKind     SessionCreationSourceKind
	ContextOptions ChildContextOptions
	InitialChat    *ChatDraftState
}

// PrepareCreation initializes identity and inherited facts without publishing
// metadata or touching the filesystem.
func PrepareCreation(request CreationRequest, options ...StoreOption) (CreationPlan, error) {
	store, err := request.Target.newStore(options...)
	if err != nil {
		return CreationPlan{}, err
	}
	if request.InitialChat != nil {
		if request.SourceKind != SessionCreationSourceIndependent && request.SourceKind != SessionCreationSourceNavigationOnly {
			return CreationPlan{}, errors.New("initial Chat settings require independent or navigation-only creation")
		}
		if err := InitializeChatDraft(store, *request.InitialChat); err != nil {
			return CreationPlan{}, err
		}
	}
	if err := InitializeCreationContext(store, request.Source, request.SourceKind, request.ContextOptions); err != nil {
		return CreationPlan{}, err
	}
	return CreationPlan{
		snapshot: PersistedStoreSnapshot{
			SessionDir:   store.Dir(),
			Meta:         store.Meta(),
			ContextFacts: store.initialContextFacts.Clone(),
		},
	}, nil
}

func (p CreationPlan) SourceDescriptor() *SessionDescriptor {
	if p.clone == nil {
		return nil
	}
	source := p.clone.source
	return &source
}

func (p CreationPlan) Snapshot() PersistedStoreSnapshot {
	return PersistedStoreSnapshot{
		SessionDir:   p.snapshot.SessionDir,
		Meta:         cloneMeta(p.snapshot.Meta),
		ContextFacts: p.snapshot.ContextFacts.Clone(),
	}
}

func (p CreationPlan) WithAutomaticNameAgentRole(agentRole string) (CreationPlan, error) {
	if err := p.validate(); err != nil {
		return CreationPlan{}, err
	}
	role := strings.TrimSpace(agentRole)
	if role == "" {
		return CreationPlan{}, errors.New("Session creation name Agent role cannot be blank")
	}
	p.creationName = &CreationNameCandidate{AgentRole: role}
	return p, nil
}

// MaterializeCreation publishes an ordinary newly planned Session through its
// existing metadata owner before installing the same committed artifacts.
func MaterializeCreation(ctx context.Context, plan CreationPlan, options ...StoreOption) (*Store, error) {
	if plan.clone != nil {
		return nil, errors.New("clone materialization requires its owning source event log")
	}
	if err := publishCreationMetadata(ctx, plan, options...); err != nil {
		return nil, err
	}
	return MaterializeCommittedCreation(ctx, plan, options...)
}

func publishCreationMetadata(ctx context.Context, plan CreationPlan, options ...StoreOption) error {
	if err := plan.validate(); err != nil {
		return err
	}
	opts := normalizeStoreOptions(options...)
	if opts.observer == nil {
		return errPersistenceObserverRequired
	}
	if _, err := ResolvePersistedSessionRecord(ctx, opts.resolver, plan.snapshot.Meta.SessionID); !errors.Is(err, ErrSessionNotFound) {
		if err == nil {
			return errors.New("new Session identity already exists")
		}
		return err
	}
	publication := PersistedStorePublication{Snapshot: plan.Snapshot()}
	if plan.creationName != nil {
		candidate := *plan.creationName
		publication.CreationName = &candidate
	}
	if _, err := opts.observer.ObservePersistedStore(ctx, publication); err != nil {
		return err
	}
	return nil
}

// WithLaunchMetadata completes prompt-facing metadata while it is still private.
func (p CreationPlan) WithLaunchMetadata(name *string, continuation ContinuationContext) (CreationPlan, error) {
	if err := p.validate(); err != nil {
		return CreationPlan{}, err
	}
	normalized, err := NormalizeContinuationContext(continuation)
	if err != nil {
		return CreationPlan{}, err
	}
	p.snapshot = p.Snapshot()
	if name != nil {
		if strings.TrimSpace(*name) == "" {
			return CreationPlan{}, errors.New("Session name cannot be blank")
		}
		p.snapshot.Meta.Name = textutil.Value(strings.TrimSpace(*name))
	}
	p.snapshot.Meta.Continuation = normalized
	return p, nil
}

func (p CreationPlan) WithListingMetadata(name *string, firstPromptPreview string) (CreationPlan, error) {
	if err := p.validate(); err != nil {
		return CreationPlan{}, err
	}
	p.snapshot = p.Snapshot()
	normalized, err := sessioncontract.NormalizeSessionName(name)
	if err != nil {
		return CreationPlan{}, err
	}
	p.snapshot.Meta.Name = normalized
	p.snapshot.Meta.FirstPromptPreview = normalizeFirstPromptPreview(firstPromptPreview)
	return p, nil
}

func (p CreationPlan) WithWorktreeReminder(reminder *WorktreeReminderState) (CreationPlan, error) {
	if err := p.validate(); err != nil {
		return CreationPlan{}, err
	}
	p.snapshot = p.Snapshot()
	p.snapshot.Meta.WorktreeReminder = CloneWorktreeReminderState(reminder)
	if err := normalizeMetaWorktreeReminder(&p.snapshot.Meta); err != nil {
		return CreationPlan{}, err
	}
	return p, nil
}

// MaterializeCommittedCreation installs fresh artifacts only after metadata has
// committed. Repeated calls open the current authoritative record, never replay
// the plan's old metadata over an established Session.
func MaterializeCommittedCreation(ctx context.Context, plan CreationPlan, options ...StoreOption) (*Store, error) {
	if plan.clone != nil {
		return nil, errors.New("clone materialization requires its owning source event log")
	}
	return materializeCommittedCreation(ctx, plan, nil, options...)
}

func MaterializeClone(ctx context.Context, plan CreationPlan, source MaterializedEventLog, options ...StoreOption) (*Store, error) {
	if err := validateCloneSource(plan, source); err != nil {
		return nil, err
	}
	if err := publishCreationMetadata(ctx, plan, options...); err != nil {
		return nil, err
	}
	return MaterializeCommittedClone(ctx, plan, source, options...)
}

func MaterializeCommittedClone(ctx context.Context, plan CreationPlan, source MaterializedEventLog, options ...StoreOption) (*Store, error) {
	if err := validateCloneSource(plan, source); err != nil {
		return nil, err
	}
	return materializeCommittedCreation(ctx, plan, &source, options...)
}

func validateCloneSource(plan CreationPlan, source MaterializedEventLog) error {
	if plan.clone == nil {
		return errors.New("clone materialization requires a clone creation plan")
	}
	parent, err := materializedForkParent(source)
	if err != nil {
		return err
	}
	if parent.Meta().SessionID != plan.clone.source.SessionID().String() {
		return errors.New("clone source does not match the planned Session")
	}
	return validatePersistedSessionDir(*plan.clone.source.expectedDir, parent.Dir())
}

func materializeCommittedCreation(ctx context.Context, plan CreationPlan, source *MaterializedEventLog, options ...StoreOption) (*Store, error) {
	if err := plan.validate(); err != nil {
		return nil, err
	}
	opts := normalizeStoreOptions(options...)
	record, err := ResolvePersistedSessionRecord(ctx, opts.resolver, plan.snapshot.Meta.SessionID)
	if err != nil {
		return nil, err
	}
	if err := validatePersistedSessionDir(plan.snapshot.SessionDir, record.SessionDir); err != nil {
		return nil, err
	}
	// SQLite stores milliseconds; an in-memory plan can retain finer precision.
	if record.Meta.CreatedAt.UnixMilli() != plan.snapshot.Meta.CreatedAt.UnixMilli() {
		return nil, errors.New("committed Session identity does not match creation plan")
	}
	if err := opts.records.InstallCreation(ctx, RecordCreation{plan: plan, record: record, source: source, opts: opts}); err != nil {
		return nil, err
	}
	opts.webpRecovery = nil
	return Open(record.SessionDir, func(out *storeOptions) { *out = opts })
}

func (fileRecordStorage) InstallCreation(ctx context.Context, creation RecordCreation) (resultErr error) {
	plan, record, source, opts := creation.plan, creation.record, creation.source, creation.opts
	eventsPath := filepath.Join(record.SessionDir, eventsFile)
	_, err := os.Lstat(eventsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) && (record.Meta.LastSequence != 0 || record.Meta.ConversationEstablished) {
		return errors.New("established Session event log is missing")
	}
	if err := os.MkdirAll(record.SessionDir, 0o755); err != nil {
		return err
	}
	lock, lockPath, err := acquireEventLogPersistenceLock(record.SessionDir)
	if err != nil {
		return err
	}
	defer joinEventLogPersistenceLockRelease(&resultErr, lock, lockPath)
	// Refresh under the existing artifact lock: a different materializer may
	// have finished and appended records while this invocation was waiting.
	record, err = ResolvePersistedSessionRecord(ctx, opts.resolver, plan.snapshot.Meta.SessionID)
	if err != nil {
		return err
	}
	if err := validatePersistedSessionDir(plan.snapshot.SessionDir, record.SessionDir); err != nil {
		return err
	}
	if info, err := os.Lstat(eventsPath); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("Session event log must be a regular file")
		}
		if info.Size() == 0 {
			return errors.New("created Session event log is empty")
		}
		log, err := openCommittedEventLog(eventsPath, currentEventLogPersistedSnapshot, record.Meta.LastSequence)
		if err != nil {
			return err
		}
		if log.boundaryIncomplete || log.lastSequence != record.Meta.LastSequence {
			return errors.New("created Session event log does not match committed metadata")
		}
		if source != nil && record.Meta.LastSequence == 0 && info.Size() > log.lastCompleteOffset {
			return errors.New("clone metadata was not committed; discard the incomplete clone before trying again")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if record.Meta.LastSequence != 0 || record.Meta.ConversationEstablished {
		return errors.New("established Session event log is missing")
	}
	stagingDir, err := os.MkdirTemp(record.SessionDir, ".creation-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(stagingDir)) }()
	stagedPath := filepath.Join(stagingDir, eventsFile)
	version := EventLogVersionV2
	if plan.clone != nil {
		version = source.version()
	}
	log, err := createCurrentEventLogVersion(stagedPath, version)
	if err != nil {
		return err
	}
	var cloneSnapshot *PersistedStoreSnapshot
	if plan.clone != nil {
		if opts.observer == nil {
			return errPersistenceObserverRequired
		}
		staged := cloneMeta(*record.Meta)
		replay, err := prepareSessionReplay(*source, nil, record.SessionDir)
		if err != nil {
			return err
		}
		if err := replay.recoverWebPs(record.SessionDir, opts.webpRecovery); err != nil {
			return errors.Join(err, replay.close())
		}
		derived, err := streamReplay(replay, version, func(records []EventRecord) (recordAppendOutcome, error) {
			inputs, err := replayRecordInputs(records)
			if err != nil {
				return recordAppendOutcome{}, err
			}
			projected, err := buildAppendRecords(inputs, version, log.lastSequence, storeTimestamp(opts))
			if err != nil {
				return recordAppendOutcome{}, err
			}
			if err := advanceAppendedRecordMetadata(&staged, projected); err != nil {
				return recordAppendOutcome{}, err
			}
			end, err := log.appendRecords(projected)
			return recordAppendOutcome{records: projected, endByteCursor: &end}, err
		}, plan.clone.thinking.PreserveNativeUpdates)
		if err := errors.Join(err, replay.close()); err != nil {
			return err
		}
		staged.LastSequence = log.lastSequence
		staged.HeadlessActive = derived.headlessActive
		cloneSnapshot = &PersistedStoreSnapshot{SessionDir: record.SessionDir, Meta: staged, ContextFacts: record.ContextFacts}
	}
	// Link installs the completed file atomically without replacing anything
	// another writer may have created. The staging link is then disposable.
	if err := fileinstall.Publish(stagedPath, eventsPath, fileinstall.Create); err != nil {
		return fmt.Errorf("publish created Session event log: %w", err)
	}
	if cloneSnapshot != nil {
		_, err := opts.observer.ObservePersistedStore(ctx, PersistedStorePublication{Snapshot: *cloneSnapshot})
		return err
	}
	return nil
}
