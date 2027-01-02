package registry

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"core/server/agentruntime"
	"core/server/attentionnotify"
	"core/server/metadata"
	"core/server/runtimeactivity"
	"core/server/runtimeview"
	"core/server/sessionruntime"
	askquestion "core/server/tools"
	shelltool "core/server/tools/shell"
	"core/shared/clientui"
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
)

type RuntimeRegistry struct {
	metadata                   *metadata.Store
	authorityMu                sync.Mutex
	authorityBySession         sync.Map
	authorityChanged           chan struct{}
	sleepObserverMu            sync.Mutex
	sleepObserver              func(active bool)
	blockingActivitySessions   map[*authorityRuntimeEntry]struct{}
	attentionBroker            *attentionnotify.Broker
	attentionNavigation        func(context.Context, string) (*sessionlaunchpb.SessionNavigationBinding, error)
	workflowEventPublisher     func(context.Context, workflowcontract.Event) error
	sessionGroupPublisher      func(context.Context, string, workflowcontract.SessionGroupEntry) error
	executionTargetResolver    func(context.Context, string) (*worktreepb.SessionExecutionTarget, error)
	backgroundProcessSnapshots func() []shelltool.Snapshot
}

type authorityRuntimeEntry struct {
	ref          runtimeids.SessionResourceRef
	engine       *runtime.Engine
	sessionFeed  *sessionFeedSequencer
	mainView     atomic.Pointer[runtimepb.MainView]
	catalogRoute atomic.Pointer[metadata.SessionCatalogRouting]
	observe      sessionruntime.AgentResourceObserver

	// Publication serializes feed transitions and prompt mutations. Snapshot
	// readers can observe the current phase during a slow publication.
	publicationMu sync.Mutex
	phase         atomic.Uint32
	pending       atomic.Pointer[pendingPrompts]
	batch         *pendingQuestionBatch
}

const (
	authorityRuntimeEntryInitializing uint32 = iota
	authorityRuntimeEntryReady
	authorityRuntimeEntryDraining
	authorityRuntimeEntryRetired
)

func NewRuntimeRegistry(store *metadata.Store) *RuntimeRegistry {
	return &RuntimeRegistry{
		metadata:                 store,
		authorityChanged:         make(chan struct{}),
		blockingActivitySessions: make(map[*authorityRuntimeEntry]struct{}),
	}
}

func (r *RuntimeRegistry) ResourceReady(
	ctx context.Context,
	resource sessionruntime.AgentResourceDescriptor,
	engine *runtime.Engine,
	observe sessionruntime.AgentResourceObserver,
) error {
	if r == nil {
		return errors.New("runtime registry is required")
	}
	ref := resource.Ref
	if err := ref.Validate(); err != nil {
		return err
	}
	if engine == nil {
		return errors.New("authority runtime engine is required")
	}
	if observe == nil {
		return errors.New("authority runtime observation registration is required")
	}
	sessionID := ref.SessionID().String()
	entry := &authorityRuntimeEntry{
		ref:         ref,
		engine:      engine,
		sessionFeed: new(sessionFeedSequencer),
		observe:     observe,
	}
	r.authorityMu.Lock()
	if existing := r.authorityEntryBySession(sessionID); existing != nil {
		r.authorityMu.Unlock()
		return fmt.Errorf(
			"authority runtime resource %s generation %d cannot replace registered generation %d",
			sessionID,
			ref.Generation(),
			existing.ref.Generation(),
		)
	}
	r.authorityBySession.Store(sessionID, entry)
	r.authorityMu.Unlock()
	if err := r.loadSessionCatalogRoute(ctx, entry); err != nil {
		return errors.Join(fmt.Errorf("initialize catalog routing for session %s: %w", sessionID, err), r.retireEntry(ctx, entry))
	}
	if err := r.publishCurrentRuntimeActivity(entry); err != nil {
		return errors.Join(fmt.Errorf("initialize authority runtime feed for session %s: %w", sessionID, err), r.retireEntry(ctx, entry))
	}
	if entry.phase.CompareAndSwap(authorityRuntimeEntryInitializing, authorityRuntimeEntryReady) {
		r.authorityMu.Lock()
		r.signalAuthorityChangeLocked()
		r.authorityMu.Unlock()
	}
	return nil
}

func (r *RuntimeRegistry) ResourceDraining(ctx context.Context, resource sessionruntime.AgentResourceDescriptor) error {
	if r == nil {
		return nil
	}
	ref := resource.Ref
	if err := ref.Validate(); err != nil {
		return err
	}
	entry := r.authorityEntryByRef(ref)
	if entry == nil {
		return nil
	}
	entry.publicationMu.Lock()
	if entry.phase.Load() >= authorityRuntimeEntryDraining {
		entry.publicationMu.Unlock()
		return nil
	}
	previous := sessionCatalogGroup(entry)
	entry.phase.Store(authorityRuntimeEntryDraining)
	entry.mainView.Store(nil)
	pending := entry.prompts()
	entry.pending.Store(nil)
	r.resolveQuestionBatchAttention(entry)
	entry.batch = nil
	current := sessionCatalogGroup(entry)
	entry.publicationMu.Unlock()
	r.publishSessionCatalogChange(ctx, entry, previous, current)

	sessionID := ref.SessionID().String()
	for _, snapshot := range pending {
		r.publishPromptResolution(entry, sessionID, snapshot)
	}
	activityErr := r.publishCurrentRuntimeActivity(entry)
	return errors.Join(activityErr, r.retireEntry(ctx, entry))
}

func (r *RuntimeRegistry) retireEntry(ctx context.Context, entry *authorityRuntimeEntry) error {
	entry.publicationMu.Lock()
	previous := sessionCatalogGroup(entry)
	entry.phase.Store(authorityRuntimeEntryRetired)
	entry.mainView.Store(nil)
	sessionID := entry.ref.SessionID().String()
	err := entry.sessionFeed.Close(sessionID)
	r.updateAggregateRuntimeActivityState(entry, false)
	r.authorityMu.Lock()
	if r.authorityBySession.CompareAndDelete(sessionID, entry) {
		r.signalAuthorityChangeLocked()
	}
	r.authorityMu.Unlock()
	current := sessionCatalogGroup(entry)
	entry.publicationMu.Unlock()
	r.publishSessionCatalogChange(ctx, entry, previous, current)
	return err
}

func (r *RuntimeRegistry) authorityEntryBySession(sessionID string) *authorityRuntimeEntry {
	if r == nil {
		return nil
	}
	value, ok := r.authorityBySession.Load(strings.TrimSpace(sessionID))
	if !ok {
		return nil
	}
	entry, ok := value.(*authorityRuntimeEntry)
	if !ok {
		panic("authority Runtime index contains an invalid entry")
	}
	return entry
}

func (r *RuntimeRegistry) authorityEntryAndChange(sessionID string) (*authorityRuntimeEntry, <-chan struct{}) {
	r.authorityMu.Lock()
	defer r.authorityMu.Unlock()
	if r.authorityChanged == nil {
		r.authorityChanged = make(chan struct{})
	}
	return r.authorityEntryBySession(sessionID), r.authorityChanged
}

func (r *RuntimeRegistry) signalAuthorityChangeLocked() {
	if r.authorityChanged != nil {
		close(r.authorityChanged)
	}
	r.authorityChanged = make(chan struct{})
}

func (r *RuntimeRegistry) authorityEntryByRef(ref runtimeids.SessionResourceRef) *authorityRuntimeEntry {
	entry := r.authorityEntryBySession(ref.SessionID().String())
	if entry != nil && entry.ref != ref {
		return nil
	}
	return entry
}

func (e *authorityRuntimeEntry) ready() bool {
	return e.phase.Load() == authorityRuntimeEntryReady
}

func (r *RuntimeRegistry) WithExecutionTargetResolver(resolver func(context.Context, string) (*worktreepb.SessionExecutionTarget, error)) *RuntimeRegistry {
	if r == nil {
		return nil
	}
	r.executionTargetResolver = resolver
	return r
}

func (r *RuntimeRegistry) WithBackgroundProcessSnapshots(source func() []shelltool.Snapshot) *RuntimeRegistry {
	if r == nil {
		return nil
	}
	r.backgroundProcessSnapshots = source
	return r
}

func (r *RuntimeRegistry) WithTranscriptContractViolationPanic(enabled bool) *RuntimeRegistry {
	if r == nil {
		return nil
	}
	transcriptContractViolationsPanic = enabled
	return r
}

func (r *RuntimeRegistry) ActiveRuntimeActivitySnapshots(context.Context) ([]runtimeactivity.ActiveSessionSnapshot, error) {
	if r == nil {
		return []runtimeactivity.ActiveSessionSnapshot{}, nil
	}
	snapshots := make([]runtimeactivity.ActiveSessionSnapshot, 0)
	r.authorityBySession.Range(func(_, value any) bool {
		entry, ok := value.(*authorityRuntimeEntry)
		if !ok {
			panic("Runtime Main View index contains an invalid entry")
		}
		view := entry.mainView.Load()
		if view == nil || !protoapi.RuntimeActivityActiveForControl(view.Activity) {
			return true
		}
		snapshots = append(snapshots, runtimeactivity.ActiveSessionSnapshot{
			SessionID: entry.ref.SessionID().String(),
			Activity:  cloneRuntimeActivity(view.Activity),
		})
		return true
	})
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].SessionID < snapshots[j].SessionID
	})
	return snapshots, nil
}

func (r *RuntimeRegistry) RuntimeReadModelFeedSnapshot(_ context.Context, sessionID string) (*runtimepb.ReadModelUpdate, error) {
	return r.authorityEntryBySession(sessionID).feedSnapshot(sessionID)
}

func (entry *authorityRuntimeEntry) feedSnapshot(sessionID string) (*runtimepb.ReadModelUpdate, error) {
	snapshot := runtimeactivity.ResolverSnapshot{Registry: entry.registrySnapshot()}
	if snapshot.Registry.Registered {
		engine := entry.engine
		snapshot.Active = runtimeactivity.ActiveStepFromProvider(engine)
		snapshot.LiveRunActive = engine.HasActiveLiveRunGroup()
		snapshot.Reviewer = engine.ReviewerActivity()
		snapshot.PromptWait = len(entry.prompts()) > 0
	}
	return runtimeactivity.BuildFeedSnapshot(runtimeactivity.NextReadModelVersion(sessionID), snapshot)
}

func (r *RuntimeRegistry) RuntimeActivityRegistrySnapshot(sessionID string) runtimeactivity.RegistrySnapshot {
	return r.authorityEntryBySession(sessionID).registrySnapshot()
}

func (authorityEntry *authorityRuntimeEntry) registrySnapshot() runtimeactivity.RegistrySnapshot {
	if authorityEntry != nil {
		lifecycle := authorityEntry.phase.Load()
		switch lifecycle {
		case authorityRuntimeEntryInitializing, authorityRuntimeEntryReady:
			return runtimeactivity.RegistrySnapshot{
				Registered:     true,
				QueueAccepting: true,
			}
		case authorityRuntimeEntryDraining:
			return runtimeactivity.RegistrySnapshot{
				Registered: true,
				Draining:   true,
			}
		case authorityRuntimeEntryRetired:
			return runtimeactivity.RegistrySnapshot{}
		default:
			panic(fmt.Sprintf("authority runtime resource for session %q has unknown registry lifecycle %d", authorityEntry.ref.SessionID(), lifecycle))
		}
	}
	return runtimeactivity.RegistrySnapshot{}
}

func (r *RuntimeRegistry) publishCurrentRuntimeActivity(entry *authorityRuntimeEntry) error {
	update, err := entry.feedSnapshot(entry.ref.SessionID().String())
	if err != nil {
		return err
	}
	r.publishActivity(entry, update)
	return nil
}

func (r *RuntimeRegistry) PublishRuntimeEventToAll(evt runtime.Event) error {
	if r == nil {
		return nil
	}
	authorityEntries := make([]*authorityRuntimeEntry, 0)
	r.authorityBySession.Range(func(_, value any) bool {
		entry, ok := value.(*authorityRuntimeEntry)
		if !ok {
			panic("authority Runtime index contains an invalid entry")
		}
		authorityEntries = append(authorityEntries, entry)
		return true
	})
	for _, entry := range authorityEntries {
		if err := r.publishRuntimeEvent(entry, evt); err != nil {
			return err
		}
	}
	return nil
}

func (r *RuntimeRegistry) PublishAuthorityRuntimeEvent(ref runtimeids.SessionResourceRef, evt runtime.Event) error {
	if r == nil {
		return nil
	}
	entry := r.authorityEntryByRef(ref)
	if entry == nil {
		return nil
	}
	return r.publishRuntimeEvent(entry, evt)
}

func (r *RuntimeRegistry) publishRuntimeEvent(entry *authorityRuntimeEntry, evt runtime.Event) error {
	if evt.PreparedQuestionBatch != nil || evt.Kind == runtime.EventQuestionCandidateFinished {
		entry.publicationMu.Lock()
		changed := false
		var err error
		if entry.ready() {
			if batch := evt.PreparedQuestionBatch; batch != nil {
				if evt.StepID == nil {
					err = fmt.Errorf("prepared Question batch has no Step")
				} else {
					err = entry.prepareBatch(*evt.StepID, batch)
					changed = err == nil
				}
			} else if evt.StepID == nil || evt.FinishedQuestionCandidate == nil {
				err = fmt.Errorf("finished Question candidate has no Step or tool call identity")
			} else {
				changed = entry.finishCandidate(*evt.StepID, string(*evt.FinishedQuestionCandidate))
			}
		}
		if changed {
			r.publishQuestionBatchPending(entry, *evt.StepID)
			r.finishQuestionBatchIfIdle(entry)
		}
		entry.publicationMu.Unlock()
		if err != nil {
			return err
		}
	}
	if evt.Kind == runtime.EventRunStateChanged && evt.StepID != nil && evt.RunState != nil {
		switch evt.RunState.Status {
		case runtime.RunStatusCompleted, runtime.RunStatusInterrupted, runtime.RunStatusFailed:
			r.finishStepQuestionBatch(entry, *evt.StepID)
		}
	}
	if evt.Kind == runtime.EventRuntimeActivityChanged {
		return r.publishCurrentRuntimeActivity(entry)
	}
	if !transcriptEventRequiresVisibleSubscriber(evt) || entry.sessionFeed.HasSubscribers() {
		projection := runtimeview.PrepareTranscriptEvent(evt)
		identities, err := r.metadata.SessionIdentities(context.Background(), projection.ReferencedSessions())
		if err != nil {
			return err
		}
		messages, err := projection.Messages(identities)
		if err != nil {
			contractErr := entry.sessionFeed.CloseContractViolation(fmt.Errorf("project runtime transcript event: %w", err))
			return contractErr
		}
		entry.sessionFeed.Publish(messages)
	}
	if evt.Kind == runtime.EventLiveRunFinished {
		return r.publishTurnEndAttention(entry, evt.LiveRunResult)
	}
	if runtimeEventShouldPublishSessionStatus(evt) {
		return r.publishTranscriptAndMainView(entry, func() ([]*transcriptpb.Event, error) {
			status, err := runtimeview.TranscriptSessionStatusFromRuntime(entry.engine)
			if err != nil {
				return nil, err
			}
			return []*transcriptpb.Event{{Payload: &transcriptpb.Event_SessionStatus{SessionStatus: status}}}, nil
		})
	}
	return nil
}

func (r *RuntimeRegistry) finishStepQuestionBatch(entry *authorityRuntimeEntry, stepID string) {
	entry.publicationMu.Lock()
	defer entry.publicationMu.Unlock()
	batch := entry.batch
	if batch == nil || batch.stepID != stepID {
		return
	}
	if batch.notificationID != nil {
		r.resolveQuestionBatchAttention(entry)
	}
	if len(batch.unmaterialized) > 0 {
		clear(batch.unmaterialized)
		entry.storePrompts(slices.Clone(entry.prompts()))
		r.publishQuestionBatchPending(entry, stepID)
	}
	r.finishQuestionBatchIfIdle(entry)
}

func (r *RuntimeRegistry) publishQuestionBatchPending(entry *authorityRuntimeEntry, stepID string) {
	id := entry.ref.SessionID().String()
	for _, pending := range entry.prompts() {
		if pending.Request.StepID == stepID {
			publishPendingPrompt(entry.sessionFeed, id, pending, pendingPromptEventPending)
		}
	}
}

func (r *RuntimeRegistry) PublishSessionIdentity(sessionID string) error {
	if r == nil {
		return nil
	}
	id := strings.TrimSpace(sessionID)
	entry := r.authorityEntryBySession(id)
	if entry == nil {
		return nil
	}
	return r.publishTranscriptAndMainView(entry, func() ([]*transcriptpb.Event, error) {
		identity, err := r.sessionIdentity(entry, id)
		if err != nil {
			return nil, err
		}
		return []*transcriptpb.Event{{Payload: &transcriptpb.Event_SessionIdentity{SessionIdentity: identity}}}, nil
	})
}

func (r *RuntimeRegistry) PublishSessionStatus(sessionID string) error {
	if r == nil {
		return nil
	}
	entry := r.authorityEntryBySession(sessionID)
	if entry == nil {
		return nil
	}
	return r.publishTranscriptAndMainView(entry, func() ([]*transcriptpb.Event, error) {
		status, err := r.sessionStatus(entry)
		if err != nil {
			return nil, err
		}
		return []*transcriptpb.Event{{Payload: &transcriptpb.Event_SessionStatus{SessionStatus: status}}}, nil
	})
}

func (r *RuntimeRegistry) PublishSessionSettingFeedback(
	sessionID string,
	feedback *transcriptpb.SessionSettingFeedback,
) error {
	if r == nil {
		return nil
	}
	if err := protoapi.Validate(feedback); err != nil {
		return err
	}
	id := strings.TrimSpace(sessionID)
	entry := r.authorityEntryBySession(id)
	if entry == nil {
		return nil
	}
	return r.publishTranscriptAndMainView(entry, func() ([]*transcriptpb.Event, error) {
		feedbackEvent := &transcriptpb.Event{Payload: &transcriptpb.Event_SessionSettingFeedback{SessionSettingFeedback: feedback}}
		if _, renamed := feedback.Value.(*transcriptpb.SessionSettingFeedback_SessionName); renamed {
			identity, err := r.sessionIdentity(entry, id)
			if err != nil {
				return nil, err
			}
			return []*transcriptpb.Event{
				{Payload: &transcriptpb.Event_SessionIdentity{SessionIdentity: identity}},
				feedbackEvent,
			}, nil
		}
		status, err := r.sessionStatus(entry)
		if err != nil {
			return nil, err
		}
		return []*transcriptpb.Event{
			{Payload: &transcriptpb.Event_SessionStatus{SessionStatus: status}},
			feedbackEvent,
		}, nil
	})
}

func (r *RuntimeRegistry) sessionIdentity(
	entry *authorityRuntimeEntry,
	sessionID string,
) (*transcriptpb.SessionIdentity, error) {
	identity, err := runtimeview.TranscriptSessionIdentityFromRuntime(entry.engine)
	if err != nil {
		return nil, err
	}
	target, err := r.resolveSessionExecutionTarget(context.Background(), sessionID)
	if err != nil {
		return nil, err
	}
	identity.ExecutionTarget = target
	return identity, nil
}

func (r *RuntimeRegistry) sessionStatus(entry *authorityRuntimeEntry) (*transcriptpb.SessionStatus, error) {
	return runtimeview.TranscriptSessionStatusFromRuntime(entry.engine)
}

func (r *RuntimeRegistry) resolveSessionExecutionTarget(ctx context.Context, sessionID string) (*worktreepb.SessionExecutionTarget, error) {
	if r == nil || r.executionTargetResolver == nil {
		return nil, nil
	}
	target, err := r.executionTargetResolver(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return nil, fmt.Errorf("resolve execution target for session %q: %w", strings.TrimSpace(sessionID), err)
	}
	if target == nil {
		return nil, nil
	}
	normalized := clientui.NormalizeSessionExecutionTarget(target)
	if clientui.SessionExecutionTargetIsZero(normalized) {
		return nil, fmt.Errorf("resolve execution target for session %q returned an empty target", strings.TrimSpace(sessionID))
	}
	return normalized, nil
}

func runtimeEventShouldPublishSessionStatus(evt runtime.Event) bool {
	return evt.ContextUsage != nil || evt.GoalStatus != nil || evt.Compaction != nil || evt.Kind == runtime.EventAssistantMessage
}

func transcriptEventRequiresVisibleSubscriber(evt runtime.Event) bool {
	return evt.Kind == runtime.EventAssistantDelta || evt.Kind == runtime.EventAssistantDeltaReset
}

func (r *RuntimeRegistry) PublishRuntimeReadModelUpdate(sessionID string, update *runtimepb.ReadModelUpdate) {
	entry := r.authorityEntryBySession(sessionID)
	if entry == nil {
		return
	}
	r.publishActivity(entry, update)
}

func (r *RuntimeRegistry) publishActivity(entry *authorityRuntimeEntry, update *runtimepb.ReadModelUpdate) {
	entry.publicationMu.Lock()
	previous := sessionCatalogGroup(entry)
	defer func() {
		current := sessionCatalogGroup(entry)
		entry.publicationMu.Unlock()
		r.publishSessionCatalogChange(context.Background(), entry, previous, current)
	}()
	if entry.phase.Load() == authorityRuntimeEntryRetired {
		return
	}
	current := entry.mainView.Load()
	if current != nil &&
		(protoapi.ReadModelVersionsEqual(current.Version, update.Version) || protoapi.ReadModelVersionNewerThan(current.Version, update.Version)) {
		return
	}
	publicationErr := r.publishRuntimeMainViewLocked(entry, update.Version, update.Activity)
	if publicationErr != nil {
		log.Printf("publish Runtime Main View for Session %q: %v", entry.ref.SessionID(), publicationErr)
	}
	entry.sessionFeed.PublishRuntimeReadModel(update)
	r.updateAggregateRuntimeActivityState(entry, protoapi.RuntimeActivityActiveForControl(update.Activity))
}

func (r *RuntimeRegistry) PublishWorktreeTransitionOutcome(sessionID string, outcome clientui.WorktreeTransitionOutcome) {
	if r == nil {
		return
	}
	if err := outcome.ValidateSourceDiagnostic(); err != nil {
		panic(fmt.Sprintf("publish invalid worktree transition outcome for session %q: %v", strings.TrimSpace(sessionID), err))
	}
	entry := r.authorityEntryBySession(sessionID)
	if entry == nil {
		return
	}
	transcriptOutcome := &transcriptpb.WorktreeTransitionOutcome{
		OperationId: outcome.OperationID.String(),
	}
	switch outcome.Transition {
	case clientui.WorktreeTransitionEnter:
		transcriptOutcome.Transition = transcriptpb.WorktreeTransitionKind_WORKTREE_TRANSITION_KIND_ENTER
	case clientui.WorktreeTransitionLeave:
		transcriptOutcome.Transition = transcriptpb.WorktreeTransitionKind_WORKTREE_TRANSITION_KIND_LEAVE
	case clientui.WorktreeTransitionDelete:
		transcriptOutcome.Transition = transcriptpb.WorktreeTransitionKind_WORKTREE_TRANSITION_KIND_DELETE
	}
	switch outcome.State {
	case clientui.WorktreeTransitionCompleted:
		transcriptOutcome.State = transcriptpb.WorktreeTransitionState_WORKTREE_TRANSITION_STATE_COMPLETED
	case clientui.WorktreeTransitionFailed:
		transcriptOutcome.State = transcriptpb.WorktreeTransitionState_WORKTREE_TRANSITION_STATE_FAILED
	}
	if outcome.Failure != nil {
		if outcome.Failure.SelectorError != nil {
			transcriptOutcome.FailureDetail = &transcriptpb.WorktreeTransitionOutcome_SelectorError{SelectorError: outcome.Failure.SelectorError}
		} else {
			transcriptOutcome.FailureDetail = &transcriptpb.WorktreeTransitionOutcome_Failure{Failure: &transcriptpb.Diagnostic{
				Code:   "worktree_transition_failed",
				Detail: outcome.Failure.Diagnostic,
			}}
		}
		if outcome.Failure.DeletePrecondition != nil {
			native := outcome.Failure.DeletePrecondition
			dirtyState := &worktreepb.DirtyState{UnknownCause: native.UnknownCause}
			switch native.Kind {
			case clientui.WorktreeDirtyStateClean:
				dirtyState.Kind = worktreepb.DirtyStateKind_DIRTY_STATE_CLEAN
			case clientui.WorktreeDirtyStateDirty:
				dirtyState.Kind = worktreepb.DirtyStateKind_DIRTY_STATE_DIRTY
			case clientui.WorktreeDirtyStateUnknown:
				dirtyState.Kind = worktreepb.DirtyStateKind_DIRTY_STATE_UNKNOWN
			}
			if native.DirtyFileCount != nil {
				count, err := protoapi.Int32(*native.DirtyFileCount, "dirty file count")
				if err != nil {
					if closeErr := entry.sessionFeed.CloseContractViolation(err); closeErr != nil {
						log.Printf("publish Worktree transition for Session %q: %v", sessionID, closeErr)
					}
					return
				}
				dirtyState.DirtyFileCount = &count
			}
			transcriptOutcome.DeletePrecondition = &worktreepb.DeletePreconditionDetails{DirtyState: dirtyState}
		}
	}
	entry.sessionFeed.Publish([]*transcriptpb.Event{{Payload: &transcriptpb.Event_WorktreeTransitionOutcome{WorktreeTransitionOutcome: transcriptOutcome}}})
}

func (r *RuntimeRegistry) SubscribeSessionTranscript(ctx context.Context, req *transcriptpb.SubscribeRequest) (serverapi.TranscriptSubscription, error) {
	if r == nil {
		return nil, fmt.Errorf("runtime registry is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID, err := r.metadata.ResolveSessionTarget(ctx, req.SessionId)
	if err != nil {
		return nil, err
	}
	id := sessionID.String()
	for {
		authorityEntry, authorityChanged := r.authorityEntryAndChange(id)
		if authorityEntry != nil {
			subscription, err := r.subscribeAuthorityTranscript(ctx, id, authorityEntry)
			if err == nil || !errors.Is(err, serverapi.ErrStreamUnavailable) {
				return subscription, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-authorityChanged:
		}
	}
}

func (r *RuntimeRegistry) subscribeAuthorityTranscript(ctx context.Context, id string, entry *authorityRuntimeEntry) (serverapi.TranscriptSubscription, error) {
	if !entry.ready() {
		return nil, fmt.Errorf("authority runtime subscription is not ready: %w", serverapi.ErrStreamUnavailable)
	}
	observation, err := entry.observe()
	if errors.Is(err, serverapi.ErrRuntimeUnavailable) {
		return nil, serverapi.ErrStreamUnavailable
	}
	if err != nil {
		return nil, err
	}
	release := func() {
		if err := observation.Close(); err != nil {
			log.Printf("stop watching Session %q: %v", id, err)
		}
	}
	var sub *transcriptSubscription
	err = entry.engine.WithTranscriptHydrationSnapshot(func(snapshot runtime.TranscriptHydrationSnapshot) error {
		tailPage, pageErr := entry.engine.TranscriptNewestSegmentPage()
		if pageErr != nil {
			return fmt.Errorf("read transcript hydration tail segment: %w", pageErr)
		}
		var subscribeErr error
		sub, subscribeErr = entry.sessionFeed.Subscribe(func() (*transcriptpb.Hydration, error) {
			return r.composeTranscriptHydration(ctx, id, entry, snapshot, tailPage)
		})
		return subscribeErr
	})
	if err != nil {
		release()
		if !entry.ready() {
			return nil, fmt.Errorf("authority runtime subscription became unavailable: %w", serverapi.ErrStreamUnavailable)
		}
		return nil, err
	}
	sub.bindObservation(ctx, release)
	return sub, nil
}

func (r *RuntimeRegistry) PromptPendingScope(scope sessionruntime.ExecutionScope, req askquestion.AskQuestionRequest, createdAt time.Time) error {
	if r == nil {
		return nil
	}
	resource, ok := scope.Resource()
	if !ok {
		panic(fmt.Sprintf("workflow prompt scope %s has no session resource", scope.ID()))
	}
	entry := r.authorityEntryByRef(resource)
	if entry == nil {
		return fmt.Errorf(
			"publish pending prompt %q for session %s generation %d: %w",
			req.ToolCallID,
			resource.SessionID(),
			resource.Generation(),
			serverapi.ErrStreamUnavailable,
		)
	}
	var snapshot runtimeview.PendingPromptSnapshot
	var wakeErr error
	entry.publicationMu.Lock()
	projected := false
	if entry.ready() {
		snapshot, projected = r.projectPendingPrompt(entry, scope.ID(), req, createdAt)
	}
	if projected {
		wakeErr = r.publishTaskQuestionWaitingForScope(scope, snapshot)
	}
	entry.publicationMu.Unlock()
	if !projected {
		return fmt.Errorf(
			"publish pending prompt %q for session %s generation %d: %w",
			req.ToolCallID,
			resource.SessionID(),
			resource.Generation(),
			serverapi.ErrStreamUnavailable,
		)
	}
	if wakeErr != nil {
		return errors.Join(wakeErr, r.PromptResolvedScope(scope, string(req.ToolCallID)))
	}
	r.publishPromptActivity(entry)
	return nil
}

func (r *RuntimeRegistry) projectPendingPrompt(entry *authorityRuntimeEntry, scopeID runtimeids.ExecutionScopeID, req askquestion.AskQuestionRequest, createdAt time.Time) (runtimeview.PendingPromptSnapshot, bool) {
	snapshot, projected, firstBatchQuestion := entry.beginPrompt(scopeID, req, createdAt)
	if projected {
		id := entry.ref.SessionID().String()
		if req.QuestionBatch != nil {
			r.publishQuestionBatchPending(entry, req.StepID)
		} else {
			publishPendingPrompt(entry.sessionFeed, id, snapshot, pendingPromptEventPending)
		}
		r.publishPromptAttention(entry, snapshot, firstBatchQuestion)
	}
	return snapshot, projected
}

func (r *RuntimeRegistry) PromptResolvedScope(scope sessionruntime.ExecutionScope, requestID string) error {
	if r == nil {
		return nil
	}
	resource, ok := scope.Resource()
	if !ok {
		panic(fmt.Sprintf("workflow prompt scope %s has no session resource", scope.ID()))
	}
	id := resource.SessionID().String()
	var snapshot runtimeview.PendingPromptSnapshot
	entry := r.authorityEntryByRef(resource)
	if entry == nil {
		return nil
	}
	entry.publicationMu.Lock()
	resolved := false
	if entry.ready() {
		snapshot, resolved = r.projectResolvedPrompt(entry, scope.ID(), requestID)
	}
	entry.publicationMu.Unlock()
	if resolved {
		r.publishPromptActivity(entry)
		return r.publishTaskQuestionCleared(id, snapshot)
	}
	return nil
}

func (r *RuntimeRegistry) projectResolvedPrompt(entry *authorityRuntimeEntry, scopeID runtimeids.ExecutionScopeID, requestID string) (runtimeview.PendingPromptSnapshot, bool) {
	snapshot, resolved := entry.completePrompt(scopeID, requestID)
	if resolved {
		r.publishResolvedPrompt(entry, entry.ref.SessionID().String(), snapshot)
		r.finishQuestionBatchIfIdle(entry)
	}
	return snapshot, resolved
}

func (r *RuntimeRegistry) publishResolvedPrompt(entry *authorityRuntimeEntry, sessionID string, snapshot runtimeview.PendingPromptSnapshot) {
	publishPendingPrompt(entry.sessionFeed, sessionID, snapshot, pendingPromptEventResolved)
	r.publishAttentionResolved(sessionID, snapshot)
}

func (r *RuntimeRegistry) publishPromptActivity(entry *authorityRuntimeEntry) {
	if err := r.publishCurrentRuntimeActivity(entry); err != nil {
		log.Printf("publish prompt activity for Session %q: %v", entry.ref.SessionID(), err)
	}
}

func (r *RuntimeRegistry) publishPromptResolution(entry *authorityRuntimeEntry, sessionID string, snapshot runtimeview.PendingPromptSnapshot) {
	if r == nil || entry == nil {
		return
	}
	r.publishResolvedPrompt(entry, sessionID, snapshot)
	if err := r.publishTaskQuestionCleared(sessionID, snapshot); err != nil {
		logAttentionNotificationOperationFailure(
			"publish workflow prompt resolution event",
			sessionID,
			string(snapshot.Request.ToolCallID),
			err,
		)
	}
}

func (r *RuntimeRegistry) ListPendingPrompts(sessionID string) []runtimeview.PendingPromptSnapshot {
	return r.authorityEntryBySession(sessionID).prompts().clone()
}

func (r *RuntimeRegistry) SetSleepObserver(observer func(active bool)) {
	if r == nil {
		return
	}
	r.sleepObserverMu.Lock()
	r.sleepObserver = observer
	r.sleepObserverMu.Unlock()
}

func (r *RuntimeRegistry) updateAggregateRuntimeActivityState(entry *authorityRuntimeEntry, activeForControl bool) {
	r.sleepObserverMu.Lock()
	defer r.sleepObserverMu.Unlock()
	wasActive := len(r.blockingActivitySessions) > 0
	if activeForControl {
		r.blockingActivitySessions[entry] = struct{}{}
	} else {
		delete(r.blockingActivitySessions, entry)
	}
	active := len(r.blockingActivitySessions) > 0
	if wasActive != active && r.sleepObserver != nil {
		r.sleepObserver(active)
	}
}
