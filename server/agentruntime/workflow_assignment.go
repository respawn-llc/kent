package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"core/prompts"
	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/toolspec"
)

type WorkflowAssignment struct {
	ContextMode    workflow.ContextMode
	CompletionMode workflowruntime.CompletionMode
	Prompt         workflowruntime.PromptContract
}

type WorkflowAssignmentSnapshot struct {
	message  *llm.Message
	thinking workflow.ThinkingMutation
}

// PersistedWorkflowAssignmentContext supplies the runtime-owned context needed
// to seed a fresh dormant Session before its first workflow assignment.
type PersistedWorkflowAssignmentContext struct {
	Workdir                       string
	GlobalConfigDir               string
	Model                         string
	ThinkingLevel                 string
	ThinkingMutation              workflow.ThinkingMutation
	ProjectWorkspaceContextReader ProjectWorkspaceContextReader
	SkillPolicy                   config.SkillPolicy
	SubagentCatalog               config.App
	EnabledTools                  []toolspec.ID
}

type WorkflowAssignmentSteer struct {
	deferred eiq.Deferred[session.CommitReceipt]
}

func PersistedWorkflowAssignmentIdentity(store *session.Store) (*string, error) {
	assignment, err := store.ActiveWorkflowAssignmentProjection()
	if err != nil {
		return nil, err
	}
	if assignment == nil ||
		assignment.MessageType == nil ||
		*assignment.MessageType != session.MessageTypeWorkflowMode ||
		assignment.SourcePath == nil {
		return nil, nil
	}
	identity := strings.TrimSpace(*assignment.SourcePath)
	if identity == "" {
		return nil, nil
	}
	return &identity, nil
}

func (e *Engine) ActiveWorkflowAssignmentIdentity(ctx context.Context) (*string, error) {
	return await(ctx, e, eiq.AssignmentIdentity[runtimeReducer](struct{}{}))
}

func (r runtimeReducer) AssignmentIdentity(_ context.Context, _ struct{}) (*string, error) {
	e := r.engine
	return e.transcriptRuntimeState().metaContextSource().workflowAssignmentIdentity(), nil
}

func completedWorkflowAssignmentSteer(receipt session.CommitReceipt, err error) WorkflowAssignmentSteer {
	result := eiq.NewPromise[session.CommitReceipt]()
	result.Complete(receipt, err)
	return WorkflowAssignmentSteer{deferred: result.Deferred()}
}

func (s WorkflowAssignmentSteer) Wait(ctx context.Context) (session.CommitReceipt, error) {
	if s.deferred.Done() == nil {
		return session.CommitReceipt{}, errors.New("workflow assignment steer is uninitialized")
	}
	receipt, err := s.deferred.Await(ctx)
	if err == nil && !receipt.Committed {
		err = errors.New("workflow assignment message was not committed")
	}
	return receipt, err
}

func (e *Engine) SteerWorkflowAssignment(assignment WorkflowAssignment) (WorkflowAssignmentSteer, error) {
	snapshot, err := NewWorkflowAssignmentSnapshot(assignment)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	return e.SteerWorkflowAssignmentSnapshot(snapshot)
}

func NewWorkflowAssignmentSnapshot(assignment WorkflowAssignment) (WorkflowAssignmentSnapshot, error) {
	message, err := buildWorkflowAssignmentMessage(assignment)
	if err != nil {
		return WorkflowAssignmentSnapshot{}, err
	}
	return WorkflowAssignmentSnapshot{message: &message}, nil
}

func (e *Engine) SteerWorkflowAssignmentSnapshot(snapshot WorkflowAssignmentSnapshot) (WorkflowAssignmentSteer, error) {
	if err := validateWorkflowAssignmentSnapshot(snapshot); err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	return e.steerWorkflowAssignmentSnapshot(snapshot)
}

type workflowAssignmentPromptSelection struct {
	kind   prompts.WorkflowTaskPromptKind
	inject bool
}

func (e *Engine) SteerWorkflowAssignmentResume(
	ctx context.Context,
	assignment WorkflowAssignment,
) (WorkflowAssignmentSteer, error) {
	if e == nil || e.closed.Load() {
		return WorkflowAssignmentSteer{}, ErrEngineClosed
	}
	deferred, _ := sendIntent(e, eiq.ResumeAssignment[runtimeReducer](assignment))
	return WorkflowAssignmentSteer{deferred: deferred}, nil
}

func (r runtimeReducer) ResumeAssignment(operationCtx context.Context, assignment WorkflowAssignment) (session.CommitReceipt, error) {
	e := r.engine
	currentIdentity := workflowAssignmentIdentityFromItems(e.transcriptRuntimeState().metaContextSource().joined())
	kind, inject, err := selectWorkflowTaskPrompt(
		currentIdentity,
		assignment.Prompt.Identity,
		workflowTaskPromptTriggerResumeDelivery,
	)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	return e.steerWorkflowAssignmentSelection(operationCtx, assignment, workflowAssignmentPromptSelection{
		kind:   kind,
		inject: inject,
	})
}

func (e *Engine) steerWorkflowAssignmentSelection(
	ctx context.Context,
	assignment WorkflowAssignment,
	selection workflowAssignmentPromptSelection,
) (session.CommitReceipt, error) {
	if err := context.Cause(ctx); err != nil {
		return session.CommitReceipt{}, err
	}
	if !selection.inject {
		return session.CommitReceipt{Committed: true}, nil
	}
	message, err := buildWorkflowAssignmentMessageForKind(assignment, selection.kind)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	return e.steerPreparedWorkflowMessage(message)
}

func (e *Engine) steerWorkflowAssignmentMessage(message llm.Message) (session.CommitReceipt, error) {
	return e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), steering.MetaContext[*outputReducer](contextPayload(message)))
}

func (e *Engine) steerPreparedWorkflowMessage(message llm.Message) (session.CommitReceipt, error) {
	if latestActiveMetaContextMatches(e.transcriptRuntimeState().metaContextSource().joined(), message) {
		return session.CommitReceipt{Committed: true}, nil
	}
	return e.steerWorkflowAssignmentMessage(message)
}

func (e *Engine) steerWorkflowAssignmentSnapshot(snapshot WorkflowAssignmentSnapshot) (WorkflowAssignmentSteer, error) {
	if e == nil || e.closed.Load() {
		return WorkflowAssignmentSteer{}, ErrEngineClosed
	}
	deferred, _ := sendIntent(e, eiq.RestoreAssignment[runtimeReducer](snapshot))
	return WorkflowAssignmentSteer{deferred: deferred}, nil
}

func (r runtimeReducer) RestoreAssignment(ctx context.Context, snapshot WorkflowAssignmentSnapshot) (session.CommitReceipt, error) {
	e := r.engine
	switch snapshot.thinking.Kind() {
	case workflow.ThinkingMutationSet:
		if err := e.setThinkingValue(string(snapshot.thinking.Value())); err != nil {
			return session.CommitReceipt{}, err
		}
	case workflow.ThinkingMutationClear:
		if err := e.clearThinkingValue(ctx); err != nil {
			return session.CommitReceipt{}, err
		}
	}
	return e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), steering.MetaContext[*outputReducer](contextPayload(snapshot.restorationMessage())))
}

func CapturePersistedWorkflowAssignment(
	store *session.Store,
) (WorkflowAssignmentSnapshot, bool, error) {
	if store == nil {
		return WorkflowAssignmentSnapshot{}, false, errors.New("session store is required")
	}
	activeAssignment, err := store.ActiveWorkflowAssignmentProjection()
	if err != nil {
		return WorkflowAssignmentSnapshot{}, false, err
	}
	snapshot := WorkflowAssignmentSnapshot{}
	if activeAssignment != nil {
		message, err := llmMessageFromSessionRecord(*activeAssignment)
		if err != nil {
			return WorkflowAssignmentSnapshot{}, false, err
		}
		snapshot.message = &message
	}
	if err := validateWorkflowAssignmentSnapshot(snapshot); err != nil {
		return WorkflowAssignmentSnapshot{}, false, err
	}
	return snapshot, true, nil
}

func (s WorkflowAssignmentSnapshot) WithThinkingMutation(mutation workflow.ThinkingMutation) WorkflowAssignmentSnapshot {
	s.thinking = mutation
	return s
}

func SteerPersistedWorkflowAssignmentSnapshot(
	store *session.Store,
	snapshot WorkflowAssignmentSnapshot,
) (WorkflowAssignmentSteer, error) {
	if store == nil {
		return WorkflowAssignmentSteer{}, errors.New("session store is required")
	}
	if err := validateWorkflowAssignmentSnapshot(snapshot); err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	engine, err := newPersistedSteeringEngine(store)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	return completePersistedWorkflowAssignment(engine, snapshot.restorationMessage()), nil
}

func validateWorkflowAssignmentSnapshot(snapshot WorkflowAssignmentSnapshot) error {
	if snapshot.thinking.Kind() == workflow.ThinkingMutationSet {
		if err := snapshot.thinking.Value().Validate(); err != nil {
			return err
		}
	}
	if snapshot.message != nil &&
		(snapshot.message.MessageType == nil || *snapshot.message.MessageType != llm.MessageTypeWorkflowMode) {
		return errors.New("workflow assignment snapshot is required")
	}
	return nil
}

func (s WorkflowAssignmentSnapshot) restorationMessage() llm.Message {
	if s.message != nil {
		return *s.message
	}
	return llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeWorkflowModeExit),
		Content: textutil.Value(
			"The preceding Workflow assignment was discarded. There is no current executable Workflow Node until a later assignment arrives.",
		),
	}
}

func SteerPersistedWorkflowAssignment(
	ctx context.Context,
	store *session.Store,
	assignment WorkflowAssignment,
	deliveryContext PersistedWorkflowAssignmentContext,
) (WorkflowAssignmentSteer, error) {
	kind, err := workflowAssignmentPromptKind(assignment.ContextMode)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	return steerPersistedWorkflowAssignment(ctx, store, assignment, deliveryContext, kind, true)
}

func SteerPersistedWorkflowAssignmentForResume(
	ctx context.Context,
	store *session.Store,
	assignment WorkflowAssignment,
	deliveryContext PersistedWorkflowAssignmentContext,
) (WorkflowAssignmentSteer, error) {
	if store == nil {
		return WorkflowAssignmentSteer{}, errors.New("session store is required")
	}
	currentIdentity, err := PersistedWorkflowAssignmentIdentity(store)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	kind, inject, err := selectWorkflowTaskPrompt(
		currentIdentity,
		assignment.Prompt.Identity,
		workflowTaskPromptTriggerResumeDelivery,
	)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	return steerPersistedWorkflowAssignment(ctx, store, assignment, deliveryContext, kind, inject)
}

func steerPersistedWorkflowAssignment(
	ctx context.Context,
	store *session.Store,
	assignment WorkflowAssignment,
	deliveryContext PersistedWorkflowAssignmentContext,
	kind prompts.WorkflowTaskPromptKind,
	inject bool,
) (WorkflowAssignmentSteer, error) {
	if store == nil {
		return WorkflowAssignmentSteer{}, errors.New("session store is required")
	}
	engine, err := newPersistedSteeringEngine(store)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	switch deliveryContext.ThinkingMutation.Kind() {
	case workflow.ThinkingMutationSet:
		if err := deliveryContext.ThinkingMutation.Value().Validate(); err != nil {
			return WorkflowAssignmentSteer{}, err
		}
		if err := store.SetThinkingOverride(textutil.Value(string(deliveryContext.ThinkingMutation.Value()))); err != nil {
			return WorkflowAssignmentSteer{}, err
		}
	case workflow.ThinkingMutationClear:
		if err := store.SetThinkingOverride(nil); err != nil {
			return WorkflowAssignmentSteer{}, err
		}
	}
	recent, err := engine.eventLog.ReadRecentRecords(1)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	// Dormant admission must call this before appending any other event. A
	// pre-existing record is the durable witness that base meta context has
	// already been seeded; unrelated callback writes would invalidate that
	// freshness test.
	if len(recent.Records) == 0 {
		projectWorkspaces, err := loadProjectWorkspacesContext(
			ctx,
			deliveryContext.ProjectWorkspaceContextReader,
			engine.store.Meta().SessionID,
		)
		if err != nil {
			return WorkflowAssignmentSteer{}, err
		}
		builder := newActiveMetaContextBuilder(
			engine.store,
			deliveryContext.Workdir,
			deliveryContext.Model,
			deliveryContext.ThinkingLevel,
			deliveryContext.GlobalConfigDir,
			deliveryContext.SkillPolicy,
			time.Now(),
		).withSubagents(deliveryContext.SubagentCatalog, deliveryContext.EnabledTools)
		if err := engine.steerDormantBaseMetaContext(
			builder,
			config.SubagentInvocationContextWorkflow,
			&projectWorkspaces,
		); err != nil {
			return WorkflowAssignmentSteer{}, err
		}
	}
	if !inject {
		return completedWorkflowAssignmentSteer(session.CommitReceipt{Committed: true}, nil), nil
	}
	message, err := buildWorkflowAssignmentMessageForKind(assignment, kind)
	if err != nil {
		return WorkflowAssignmentSteer{}, err
	}
	return completePersistedWorkflowAssignment(engine, message), nil
}

func completePersistedWorkflowAssignment(
	engine *Engine,
	message llm.Message,
) WorkflowAssignmentSteer {
	receipt, err := engine.steerDormantWithCommitReceipt(steering.MetaContext[*outputReducer](contextPayload(message)))
	return completedWorkflowAssignmentSteer(receipt, err)
}
