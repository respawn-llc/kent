package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/prompts"
	"core/server/agentruntime/internal/eiq"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/llmerrors"
	"core/shared/runtimeids"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

const goalObjectivePreviewMaxRunes = 120
const goalLoopBusyRetryDelay = 50 * time.Millisecond

var ErrGoalRequiresAskQuestion = errors.New("active goal requires ask_question tool visibility; start with ask_question available or pause/clear the goal")
var ErrGoalRequiresWorkflowExecution = errors.New("goal cannot start ordinary execution while its workflow activation is retained; resume the workflow task first")
var errGoalLoopInactive = errors.New("goal loop inactive")
var ErrAgentGoalStepInactive = errors.New("agent goal command originating step is no longer active")

type GoalCommandDisposition uint8

const (
	GoalCommandApplied GoalCommandDisposition = iota + 1
	GoalCommandNoop
)

type GoalCommandResult struct {
	session.GoalState
	Disposition     GoalCommandDisposition
	Cleared         bool
	Availability    *session.GoalAvailability
	MetadataReceipt session.CommitReceipt
	NoticeReceipt   session.CommitReceipt
}

type CurrentGoalOperation interface{ currentGoalOperation() }

func (result GoalCommandResult) Accepted() bool {
	return result.Disposition == GoalCommandNoop ||
		result.MetadataReceipt.Committed ||
		result.NoticeReceipt.Committed
}

type CurrentGoalSet struct {
	Objective string
	Actor     session.GoalActor
}

func (CurrentGoalSet) currentGoalOperation() {}

type CurrentGoalStatus struct {
	Status session.GoalStatus
	Actor  session.GoalActor
}

func (CurrentGoalStatus) currentGoalOperation() {}

type CurrentGoalClear struct{ Actor session.GoalActor }

func (CurrentGoalClear) currentGoalOperation() {}

func goalCommandResult(
	disposition GoalCommandDisposition,
	goal session.GoalState,
	cleared bool,
	metadataReceipt session.CommitReceipt,
	noticeReceipt session.CommitReceipt,
) GoalCommandResult {
	return GoalCommandResult{
		GoalState:       goal,
		Disposition:     disposition,
		Cleared:         cleared,
		MetadataReceipt: metadataReceipt,
		NoticeReceipt:   noticeReceipt,
	}
}

func (e *Engine) Goal() *session.GoalState {
	if e == nil || e.store == nil {
		return nil
	}
	return cloneRuntimeGoal(e.store.Meta().Goal)
}

func (e *Engine) GoalAvailability() (session.GoalAvailability, error) {
	if e == nil || e.store == nil {
		return 0, errors.New("runtime session store is required")
	}
	return e.store.GoalAvailability()
}

func (e *Engine) GoalMutationAvailability() *session.GoalAvailability {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.GoalMutationAvailability()
}

func (e *Engine) GoalLoopRunning() bool {
	return e != nil && e.goalLoopState().Running()
}

func (e *Engine) WaitForGoalLoop(ctx context.Context) error {
	if e == nil {
		return nil
	}
	return e.goalLoopState().Wait(ctx)
}

func (e *Engine) GoalLoopContinuationEnforced() bool {
	if e == nil {
		return false
	}
	return e.goalLoopState().ContinuationEnforced() && e.goalActive()
}

func (e *Engine) SetGoal(ctx context.Context, objective string, actor session.GoalActor) (GoalCommandResult, error) {
	return e.publishGoalMutation(e.setGoalRuntime(objective, actor, false))
}

func (e *Engine) SetGoalAndStartLoop(ctx context.Context, objective string, actor session.GoalActor) (GoalCommandResult, error) {
	return e.publishGoalMutation(e.setGoalRuntime(objective, actor, true))
}

func (e *Engine) setGoalRuntime(objective string, actor session.GoalActor, startLoop bool) (GoalCommandResult, error) {
	return e.mutateGoal(func() (GoalCommandResult, error) {
		if startLoop {
			if err := e.RequireGoalLoopStartAllowed(); err != nil {
				return GoalCommandResult{}, err
			}
		}
		return e.setGoalRaw(objective, actor, startLoop)
	})
}

func (e *Engine) mutateGoal(apply func() (GoalCommandResult, error)) (GoalCommandResult, error) {
	if e == nil {
		return GoalCommandResult{}, ErrEngineClosed
	}
	e.goalMutationMu.Lock()
	defer e.goalMutationMu.Unlock()
	if e.closed.Load() {
		return GoalCommandResult{}, ErrEngineClosed
	}
	return apply()
}

// Stop can hold the Session resource while interrupting the active Step.
// Notify the Session only after releasing both the Goal and Step locks.
func (e *Engine) publishGoalMutation(result GoalCommandResult, err error) (GoalCommandResult, error) {
	if result.Accepted() {
		e.runtimeWriteAccepted()
	}
	return result, err
}

func (e *Engine) ValidateGoalSet(objective string, actor session.GoalActor) error {
	if e == nil || e.store == nil {
		return fmt.Errorf("runtime engine is required")
	}
	return e.store.ValidateGoalSet(objective, actor)
}

func (e *Engine) setGoalRaw(objective string, actor session.GoalActor, startLoop bool) (GoalCommandResult, error) {
	if e == nil || e.store == nil {
		return GoalCommandResult{}, fmt.Errorf("runtime engine is required")
	}
	objective = strings.TrimSpace(objective)
	availability, err := e.GoalAvailability()
	if err != nil {
		return GoalCommandResult{}, err
	}
	goal, metadataReceipt, err := e.store.SetGoal(objective, actor)
	result := goalCommandResult(GoalCommandApplied, goal, false, metadataReceipt, session.CommitReceipt{})
	result.Availability = &availability
	if !metadataReceipt.Committed {
		return result, err
	}
	metadataErr := err
	noticeAccepted, noticeErr := e.enqueueGoalNotice(
		GoalNoticeSet,
		goalStatusUpdateFromState(goal, &availability),
	)
	if !startLoop {
		return result, errors.Join(metadataErr, noticeErr)
	}
	return result, errors.Join(metadataErr, noticeErr, e.startGoalLoop(noticeAccepted))
}

func (e *Engine) SetGoalStatus(ctx context.Context, status session.GoalStatus, actor session.GoalActor) (GoalCommandResult, error) {
	return e.publishGoalMutation(e.setGoalStatusRuntime(status, actor, true, false))
}

func (e *Engine) SetGoalStatusWithoutGoalLoopStart(ctx context.Context, status session.GoalStatus, actor session.GoalActor) (GoalCommandResult, error) {
	return e.publishGoalMutation(e.setGoalStatusRuntime(status, actor, false, false))
}

func (e *Engine) SetGoalStatusAndStartLoop(ctx context.Context, status session.GoalStatus, actor session.GoalActor) (GoalCommandResult, error) {
	return e.publishGoalMutation(e.setGoalStatusRuntime(status, actor, true, true))
}

func (e *Engine) setGoalStatusRuntime(status session.GoalStatus, actor session.GoalActor, requireGoalLoopStart bool, startLoop bool) (GoalCommandResult, error) {
	return e.mutateGoal(func() (GoalCommandResult, error) {
		return e.setGoalStatusRaw(status, actor, requireGoalLoopStart, startLoop)
	})
}

func (e *Engine) setGoalStatusRaw(status session.GoalStatus, actor session.GoalActor, requireGoalLoopStart bool, startLoop bool) (GoalCommandResult, error) {
	if e == nil || e.store == nil {
		return GoalCommandResult{}, fmt.Errorf("runtime engine is required")
	}
	availability, err := e.GoalAvailability()
	if err != nil {
		return GoalCommandResult{}, err
	}
	if current := e.Goal(); current != nil && current.Status == status {
		if status != session.GoalStatusActive || e.GoalLoopContinuationEnforced() || e.CurrentNodeExecutionConfigured() {
			result := goalCommandResult(GoalCommandNoop, *current, false, session.CommitReceipt{}, session.CommitReceipt{})
			result.Availability = &availability
			return result, nil
		}
	}
	if status == session.GoalStatusActive && requireGoalLoopStart {
		if err := e.RequireGoalLoopStartAllowed(); err != nil {
			return GoalCommandResult{}, err
		}
	}
	goal, transitioned, metadataReceipt, err := e.store.SetGoalStatus(status, actor)
	disposition := GoalCommandApplied
	if err == nil && !transitioned {
		disposition = GoalCommandNoop
	}
	result := goalCommandResult(disposition, goal, false, metadataReceipt, session.CommitReceipt{})
	result.Availability = &availability
	if err != nil || !transitioned || !metadataReceipt.Committed {
		return result, err
	}
	noticeAccepted, noticeErr := e.enqueueGoalNotice(
		GoalNoticeStatus,
		goalStatusUpdateFromState(goal, &availability),
	)
	if !startLoop || status != session.GoalStatusActive {
		return result, noticeErr
	}
	return result, errors.Join(noticeErr, e.startGoalLoop(noticeAccepted))
}

func (e *Engine) ApplyGoalForStep(expectedStep runtimeids.StepID, operation CurrentGoalOperation) (GoalCommandResult, error) {
	if e == nil {
		return GoalCommandResult{}, ErrEngineClosed
	}
	var result GoalCommandResult
	applied, err := e.stepLifecycle.WithActiveStep(func(stepID string) error {
		stepID = strings.TrimSpace(stepID)
		if stepID == "" {
			return errors.New("active Step identity is required")
		}
		if stepID != expectedStep.String() {
			return ErrAgentGoalStepInactive
		}
		var err error
		startLoop := !e.currentNodeExecutionActive()
		switch operation := operation.(type) {
		case CurrentGoalSet:
			result, err = e.setGoalRuntime(operation.Objective, operation.Actor, startLoop)
		case CurrentGoalStatus:
			result, err = e.setGoalStatusRuntime(operation.Status, operation.Actor, startLoop, startLoop)
		case CurrentGoalClear:
			result, err = e.clearGoalRuntime(operation.Actor)
		default:
			return errors.New("invalid goal mutation")
		}
		return err
	})
	if err == nil && !applied {
		err = ErrAgentGoalStepInactive
	}
	return e.publishGoalMutation(result, err)
}

func (e *Engine) ClearGoal(ctx context.Context, actor session.GoalActor) (GoalCommandResult, error) {
	return e.publishGoalMutation(e.clearGoalRuntime(actor))
}

func (e *Engine) clearGoalRuntime(actor session.GoalActor) (GoalCommandResult, error) {
	return e.mutateGoal(func() (GoalCommandResult, error) {
		return e.clearGoalRaw(actor)
	})
}

func (e *Engine) clearGoalRaw(actor session.GoalActor) (GoalCommandResult, error) {
	if e == nil || e.store == nil {
		return GoalCommandResult{}, fmt.Errorf("runtime engine is required")
	}
	availability, err := e.GoalAvailability()
	if err != nil {
		return GoalCommandResult{}, err
	}
	goal, metadataReceipt, err := e.store.ClearGoal(actor)
	result := goalCommandResult(GoalCommandApplied, goal, true, metadataReceipt, session.CommitReceipt{})
	result.Availability = &availability
	if !metadataReceipt.Committed || err != nil {
		return result, err
	}
	_, noticeErr := e.enqueueGoalNotice(GoalNoticeClear, goalStatusClearUpdate(&availability))
	return result, noticeErr
}

// Goal metadata is committed before admission here. Only model-visible feedback
// waits for the Engine Intent Queue's next Step Boundary.
func (e *Engine) enqueueGoalNotice(
	kind GoalNoticeKind,
	update GoalStatusUpdate,
) (bool, error) {
	_, accepted := sendIntent(e, eiq.GoalNotice[runtimeReducer](goalNotice{kind, update}))
	if !accepted {
		return false, ErrEngineClosed
	}
	return true, nil
}

type goalNotice struct {
	kind   GoalNoticeKind
	update GoalStatusUpdate
}

func (r runtimeReducer) GoalNotice(ctx context.Context, n goalNotice) (struct{}, error) {
	e := r.engine
	kind, update := n.kind, n.update
	if kind == GoalNoticeSet {
		e.outputMutationMu.Lock()
		e.captureSessionNamingRaw(update.State.Objective)
		e.outputMutationMu.Unlock()
	}
	var err error
	if _, fresh := e.generationContextSnapshot().(freshGenerationContext); fresh && kind == GoalNoticeSet && !e.workflowPromptActive() {
		err = e.initializeFreshMetaContext(ctx, func(result metaContextBuildResult) (session.CommitReceipt, error) {
			message, err := goalNoticeMessage(kind, &update.State)
			if err != nil {
				return session.CommitReceipt{}, err
			}
			result.ActiveGoalContinuation = []llm.Message{message}
			result.sessionMode = metaContextSessionModeGoal
			receipt, contextErr := e.steerSessionMetaContextBuildResult(result)
			if !receipt.Committed {
				return receipt, contextErr
			}
			return receipt, errors.Join(contextErr, e.steerOrdered(sessionSteeringProvenance(), steering.GoalStatusUpdated[*outputReducer](update)))
		})
	} else {
		err = e.steerOrdered(sessionSteeringProvenance(), steering.GoalNoticeAndStatus[*outputReducer](kind, update))
	}
	if err != nil {
		e.surfaceRunErrorRaw(err)
	}
	return struct{}{}, err
}

func (e *Engine) cascadeCompleteActiveGoalOnWorkflowCompletion(stepID string) {
	if e == nil || e.store == nil {
		return
	}
	if !e.WorkflowTerminalState().Completed {
		return
	}
	e.goalMutationMu.Lock()
	defer e.goalMutationMu.Unlock()
	goal := e.Goal()
	if goal == nil || goal.Status != session.GoalStatusActive {
		return
	}
	reportErr := func(err error) {
		_ = e.steer(stepID, steering.OperatorFeedback[*outputReducer]("Failed to auto-complete active goal on workflow completion: "+err.Error(), nil))
	}
	availability, err := e.GoalAvailability()
	if err != nil {
		reportErr(err)
		return
	}
	completed, transitioned, _, err := e.store.CompleteGoalIfActive(goal.ID, session.GoalActorSystem)
	if err != nil {
		reportErr(err)
		return
	}
	if !transitioned {
		return
	}
	if _, err := e.enqueueGoalNotice(GoalNoticeStatus, goalStatusUpdateFromState(completed, &availability)); err != nil {
		reportErr(err)
	}
}

func goalStatusUpdateFromState(goal session.GoalState, availability *session.GoalAvailability) GoalStatusUpdate {
	return GoalStatusUpdate{State: goal}
}

func goalStatusClearUpdate(availability *session.GoalAvailability) GoalStatusUpdate {
	return GoalStatusUpdate{Cleared: true}
}

func (e *Engine) StartGoalLoop() error {
	return e.startGoalLoop(true)
}

func (e *Engine) startGoalLoop(firstTurnAlreadyPrompted bool) error {
	if e == nil {
		return nil
	}
	if !e.goalActive() {
		return nil
	}
	if e.currentNodeExecutionActive() {
		return nil
	}
	if err := e.RequireGoalLoopStartAllowed(); err != nil {
		return err
	}
	if !e.goalLoopState().Start() {
		return nil
	}

	e.launchGoalLoopTask(firstTurnAlreadyPrompted)
	return nil
}

func (e *Engine) launchGoalLoopTask(firstTurnAlreadyPrompted bool) {
	launched := e.launchLifecycleTask(func(ctx context.Context) *resultGroupFatal {
		defer e.finishGoalLoop()
		return e.runGoalLoop(ctx, firstTurnAlreadyPrompted)
	})
	if !launched {
		e.finishGoalLoop()
	}
}

func (e *Engine) finishGoalLoop() {
	if e.goalLoopState().Finish(e.goalActive()) {
		e.launchGoalLoopTask(true)
		return
	}
	e.liveRun.finishGoalLoop()
}

func (e *Engine) runGoalLoop(ctx context.Context, firstTurnAlreadyPrompted bool) *resultGroupFatal {
	appendNudge := !firstTurnAlreadyPrompted
	for {
		if !e.shouldContinueGoalLoop(ctx) {
			return nil
		}
		if _, err := e.runGoalTurn(ctx, appendNudge); err != nil {
			if errors.Is(err, ErrAgentBusy) {
				if !e.waitBeforeGoalLoopBusyRetry(ctx) {
					return nil
				}
				continue
			}
			if fatal, abort := resultGroupFatalFromError(err); abort {
				return fatal
			}
			e.surfaceRunError(err)
			return nil
		}
		appendNudge = true
	}
}

func (e *Engine) runGoalTurn(ctx context.Context, appendNudge bool) (assistant llm.Message, err error) {
	err = e.stepLifecycle.Run(ctx, exclusiveStepOptions{EmitRunState: true, ActiveKind: ActiveKindGoalLoop}, func(stepCtx context.Context, stepID string) error {
		if !e.shouldContinueGoalLoop(stepCtx) {
			if cause := context.Cause(stepCtx); cause != nil {
				return cause
			}
			return errGoalLoopInactive
		}
		if err := e.ensureMetaContextForRequest(stepCtx, stepID); err != nil {
			return err
		}
		goal, active := e.goalContinuation().activeGoal()
		if !active {
			if cause := context.Cause(stepCtx); cause != nil {
				return cause
			}
			return errGoalLoopInactive
		}
		if appendNudge {
			if err := e.steer(stepID, steering.GoalNudge[*outputReducer](goal)); err != nil {
				return err
			}
		}
		msg, runErr := e.runStepLoop(stepCtx, stepID)
		assistant = msg
		return runErr
	})
	if errors.Is(err, errGoalLoopInactive) {
		return llm.Message{}, nil
	}
	return assistant, err
}

func (e *Engine) waitBeforeGoalLoopBusyRetry(ctx context.Context) bool {
	timer := time.NewTimer(goalLoopBusyRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (e *Engine) surfaceRunError(err error) {
	e.surfaceRunErrorWith(
		err,
		func(intent steeringIntent) error {
			return e.steerRuntime(intent)
		},
	)
}

func (e *Engine) surfaceRunErrorForStep(stepID string, err error) {
	e.surfaceRunErrorWith(
		err,
		func(intent steeringIntent) error {
			return e.steer(stepID, intent)
		},
	)
}

func (e *Engine) surfaceRunErrorRaw(err error) {
	e.surfaceRunErrorWith(
		err,
		func(intent steeringIntent) error {
			return e.steerOrdered(sessionSteeringProvenance(), intent)
		},
	)
}

func (e *Engine) surfaceRunErrorWith(
	err error,
	steer func(steeringIntent) error,
) {
	if _, fatal := resultGroupFatalFromError(err); fatal {
		return
	}
	if err == nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, errPendingOperationalWorkRemoved) ||
		errors.Is(err, ErrAgentBusy) ||
		errors.Is(err, errGoalLoopInactive) ||
		errors.Is(err, ErrEngineClosed) {
		return
	}
	message, feedback := runtimeErrorFeedback(err)
	appendErr := steer(feedback)
	if appendErr != nil {
		if message == "" {
			message = err.Error()
		}
		_ = steer(steering.OperatorFeedback[*outputReducer]("Failed to persist run error: "+appendErr.Error(), nil))
	}
	_ = steer(steering.StreamingErrorUpdated[*outputReducer](&message))
}

func runtimeAbortFeedbackMessage(fatal *resultGroupFatal) string {
	if fatal == nil {
		return ""
	}
	message := strings.TrimSpace(llm.UserFacingError(fatal.Cause))
	if message == "" && fatal.Cause != nil {
		message = fatal.Cause.Error()
	}
	if message == "" {
		message = fatal.Error()
	}
	return message
}

func (e *Engine) steerRuntimeErrorFeedback(err error) (string, error) {
	if err == nil {
		return "", errors.New("runtime error feedback requires an error")
	}
	message, feedback := runtimeErrorFeedback(err)
	return message, e.steerRuntime(feedback)
}

func runtimeErrorFeedback(err error) (string, steeringIntent) {
	message, detail, failure := runtimeProviderFailure(err)
	if failure.Unavailable != nil || failure.Refusal != nil {
		return message, steering.ProviderFailure[*outputReducer](detail, failure)
	}
	return message, steering.OperatorFeedback[*outputReducer](message, nil)
}

func providerRefusalDetail(err error, reason llmerrors.ProviderRefusalReason) string {
	var incompatible *llm.RetainedContextCompatibilityError
	if errors.As(err, &incompatible) {
		return incompatible.Error()
	}
	var provider *llmerrors.ProviderAPIError
	if reason == llmerrors.OpenCodeAccessDenied && errors.As(err, &provider) {
		return provider.Message
	}
	return ""
}

func runtimeProviderFailure(err error) (message, detail string, failure transcript.ProviderFailure) {
	var unavailable *llmerrors.ConnectionsUnavailableError
	if errors.As(err, &unavailable) {
		notice := &transcript.ConnectionsUnavailableNotice{Members: unavailable.Members}
		for _, cause := range unavailable.Causes {
			if refusal := llmerrors.ProviderRefusalFromError(cause); refusal != nil {
				notice.ProviderRefusals = append(notice.ProviderRefusals, *refusal)
			} else {
				notice.Diagnostics = append(notice.Diagnostics, cause.Error())
			}
		}
		return err.Error(), "", transcript.ProviderFailure{Unavailable: notice}
	}
	if refusal := llmerrors.ProviderRefusalFromError(err); refusal != nil {
		return err.Error(), providerRefusalDetail(err, refusal.Reason), transcript.ProviderFailure{Refusal: refusal}
	}
	message = strings.TrimSpace(llm.UserFacingError(err))
	if message == "" {
		message = err.Error()
	}
	return message, message, transcript.ProviderFailure{}
}

func (e *Engine) shouldContinueGoalLoop(ctx context.Context) bool {
	if e == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	return e.goalLoopState().CanContinue() && e.goalActive()
}

func (e *Engine) shouldHoldLiveRunForGoalLoopContinuation(snapshot *RunSnapshot) bool {
	if snapshot.Status != RunStatusCompleted {
		return false
	}
	return (snapshot.ActiveKind == ActiveKindGoalLoop || snapshot.ActiveKind == ActiveKindUserTurn) && e.GoalLoopContinuationEnforced()
}

func (e *Engine) goalActive() bool {
	if e == nil || e.store == nil {
		return false
	}
	goal := e.store.Meta().Goal
	return goal != nil && goal.Status == session.GoalStatusActive
}

func (e *Engine) goalLoopState() *goalLoopState {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.goalLoop == nil {
		e.goalLoop = newGoalLoopState()
	}
	return e.goalLoop
}

func (e *Engine) RequireGoalLoopStartAllowed() error {
	state := e.currentNodeExecution
	state.mu.RLock()
	retained := state.config != nil && state.owner == nil
	state.mu.RUnlock()
	if retained {
		return ErrGoalRequiresWorkflowExecution
	}
	return e.requireGoalAskQuestion()
}

func (e *Engine) requireGoalAskQuestion() error {
	shape, err := e.lockedRequestShape()
	if err != nil {
		return err
	}
	for _, id := range shape.EnabledTools {
		if id == toolspec.ToolAskQuestion {
			return nil
		}
	}
	return ErrGoalRequiresAskQuestion
}

func (e *Engine) requireAskQuestionWhenGoalActive() error {
	goal := e.Goal()
	if goal == nil || goal.Status != session.GoalStatusActive {
		return nil
	}
	return e.requireGoalAskQuestion()
}

func goalSetCompactText(objective string) string {
	return "Goal set: " + strconvQuoteForGoalPreview(objective)
}

func goalStatusPrompt(goal session.GoalState) string {
	switch goal.Status {
	case session.GoalStatusPaused:
		return prompts.GoalPausePrompt
	case session.GoalStatusActive:
		return prompts.RenderGoalResumePrompt(goal.Objective)
	case session.GoalStatusComplete:
		return prompts.GoalCompletePrompt
	default:
		return ""
	}
}

func goalStatusCompactText(goal session.GoalState) string {
	switch goal.Status {
	case session.GoalStatusPaused:
		return "Goal paused"
	case session.GoalStatusActive:
		return "Goal resumed: " + strconvQuoteForGoalPreview(goal.Objective)
	case session.GoalStatusComplete:
		return "Goal complete. Cooked for " + formatGoalDuration(goal.UpdatedAt.Sub(goal.CreatedAt))
	default:
		return "Goal updated"
	}
}

func formatGoalDuration(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	totalSeconds := int64(duration / time.Second)
	hours := totalSeconds / int64(time.Hour/time.Second)
	minutes := totalSeconds % int64(time.Hour/time.Second) / int64(time.Minute/time.Second)
	seconds := totalSeconds % int64(time.Minute/time.Second)
	var out strings.Builder
	if hours > 0 {
		out.WriteString(fmt.Sprintf("%dh", hours))
	}
	if minutes > 0 {
		out.WriteString(fmt.Sprintf("%dm", minutes))
	}
	if seconds > 0 || out.Len() == 0 {
		out.WriteString(fmt.Sprintf("%ds", seconds))
	}
	return out.String()
}

func strconvQuoteForGoalPreview(objective string) string {
	preview := strings.Join(strings.Fields(strings.TrimSpace(objective)), " ")
	runes := []rune(preview)
	if len(runes) > goalObjectivePreviewMaxRunes {
		preview = string(runes[:goalObjectivePreviewMaxRunes]) + "..."
	}
	return fmt.Sprintf("%q", preview)
}

func cloneRuntimeGoal(goal *session.GoalState) *session.GoalState {
	if goal == nil {
		return nil
	}
	copyGoal := *goal
	return &copyGoal
}
