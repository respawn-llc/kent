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
	Disposition  GoalCommandDisposition
	Cleared      bool
	Availability *session.GoalAvailability
}

type CurrentGoalOperation interface {
	currentGoalOperation()
	GoalActor() session.GoalActor
}

func (result GoalCommandResult) Accepted() bool {
	return result.Disposition == GoalCommandNoop || result.Disposition == GoalCommandApplied
}

func (result GoalCommandResult) currentGoal() *session.GoalState {
	if result.Cleared {
		return nil
	}
	return &result.GoalState
}

type CurrentGoalSet struct {
	Objective string
	Actor     session.GoalActor
}

func (CurrentGoalSet) currentGoalOperation()           {}
func (op CurrentGoalSet) GoalActor() session.GoalActor { return op.Actor }

type CurrentGoalStatus struct {
	Status session.GoalStatus
	Actor  session.GoalActor
}

func (CurrentGoalStatus) currentGoalOperation()           {}
func (op CurrentGoalStatus) GoalActor() session.GoalActor { return op.Actor }

type CurrentGoalClear struct{ Actor session.GoalActor }

func (CurrentGoalClear) currentGoalOperation()           {}
func (op CurrentGoalClear) GoalActor() session.GoalActor { return op.Actor }

type GoalLoopPolicy uint8

const (
	goalLoopPassive GoalLoopPolicy = iota + 1
	GoalPreserveRuntime
	GoalStartOrContinue
)

func ApplyDormantGoal(store *session.Store, operation CurrentGoalOperation) (GoalCommandResult, error) {
	result, kind, err := persistGoal(store, operation, nil, goalLoopPassive)
	if err != nil || result.Disposition != GoalCommandApplied {
		return result, err
	}
	_, err = SteerPersistedGoalNotice(store, kind, result.currentGoal())
	return result, err
}

func persistGoal(store *session.Store, operation CurrentGoalOperation, live *Engine, policy GoalLoopPolicy) (GoalCommandResult, GoalNoticeKind, error) {
	if store == nil {
		return GoalCommandResult{}, 0, errors.New("session store is required")
	}
	availability, err := store.GoalAvailability()
	if err != nil {
		return GoalCommandResult{}, 0, err
	}
	result := GoalCommandResult{Availability: &availability}
	var receipt session.CommitReceipt
	var kind GoalNoticeKind
	switch op := operation.(type) {
	case CurrentGoalSet:
		kind = GoalNoticeSet
		result.GoalState, receipt, err = store.SetGoal(op.Objective, op.Actor)
	case CurrentGoalStatus:
		if current := store.Meta().Goal; current != nil && current.Status == op.Status {
			if live == nil || op.Status != session.GoalStatusActive || live.GoalLoopContinuationEnforced() || live.CurrentNodeExecutionConfigured() {
				result.GoalState, result.Disposition = *current, GoalCommandNoop
				return result, GoalNoticeStatus, nil
			}
		}
		if op.Status == session.GoalStatusActive && policy != goalLoopPassive {
			if err := live.RequireGoalLoopStartAllowed(); err != nil {
				return GoalCommandResult{}, GoalNoticeStatus, err
			}
		}
		kind = GoalNoticeStatus
		result.GoalState, receipt, err = store.SetGoalStatus(op.Status)
	case CurrentGoalClear:
		kind = GoalNoticeClear
		result.GoalState, receipt, err = store.ClearGoal()
		result.Cleared = receipt.Committed
	default:
		return GoalCommandResult{}, 0, errors.New("invalid goal mutation")
	}
	if receipt.Committed {
		result.Disposition = GoalCommandApplied
	}
	return result, kind, err
}

func (e *Engine) Goal() *session.GoalState {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.Meta().Goal
}

func (e *Engine) GoalAvailability() (session.GoalAvailability, error) {
	if e == nil || e.store == nil {
		return 0, errors.New("runtime session store is required")
	}
	return e.store.GoalAvailability()
}

func (e *Engine) GoalLoopRunning() bool {
	return e != nil && e.goalLoop.Running()
}

func (e *Engine) WaitForGoalLoop(ctx context.Context) error {
	if e == nil {
		return nil
	}
	return e.goalLoop.Wait(ctx)
}

func (e *Engine) GoalLoopContinuationEnforced() bool {
	if e == nil {
		return false
	}
	return e.goalLoop.ContinuationEnforced() && e.goalActive()
}

func (e *Engine) ApplyGoal(_ context.Context, operation CurrentGoalOperation, policy GoalLoopPolicy) (GoalCommandResult, error) {
	if policy != GoalPreserveRuntime && policy != GoalStartOrContinue {
		return GoalCommandResult{}, errors.New("invalid Goal execution policy")
	}
	return e.publishGoalMutation(e.applyGoal(operation, policy))
}

func (e *Engine) applyGoal(operation CurrentGoalOperation, policy GoalLoopPolicy) (GoalCommandResult, error) {
	if e == nil {
		return GoalCommandResult{}, ErrEngineClosed
	}
	e.goalMutationMu.Lock()
	defer e.goalMutationMu.Unlock()
	if e.closed.Load() {
		return GoalCommandResult{}, ErrEngineClosed
	}
	if _, set := operation.(CurrentGoalSet); set && policy == GoalStartOrContinue {
		if err := e.RequireGoalLoopStartAllowed(); err != nil {
			return GoalCommandResult{}, err
		}
	}
	result, kind, err := persistGoal(e.store, operation, e, policy)
	if result.Disposition != GoalCommandApplied || (err != nil && kind != GoalNoticeSet) {
		return result, err
	}
	update := GoalStatusUpdate{State: result.currentGoal()}
	accepted, noticeErr := e.enqueueGoalNotice(kind, update)
	if policy == GoalStartOrContinue && !result.Cleared && result.Status == session.GoalStatusActive {
		return result, errors.Join(err, noticeErr, e.startGoalLoop(accepted))
	}
	return result, errors.Join(err, noticeErr)
}

// Stop can hold the Session resource while interrupting the active Step.
// Notify the Session only after releasing both the Goal and Step locks.
func (e *Engine) publishGoalMutation(result GoalCommandResult, err error) (GoalCommandResult, error) {
	if result.Accepted() {
		e.runtimeWriteAccepted()
	}
	return result, err
}

func (e *Engine) ApplyGoalForStep(expectedStep runtimeids.StepID, operation CurrentGoalOperation) (GoalCommandResult, error) {
	if e == nil {
		return GoalCommandResult{}, ErrEngineClosed
	}
	var result GoalCommandResult
	err := e.stepLifecycle.withGoalStep(expectedStep, func() error {
		var err error
		policy := GoalStartOrContinue
		if e.currentNodeExecutionActive() {
			policy = goalLoopPassive
		}
		result, err = e.applyGoal(operation, policy)
		return err
	})
	return e.publishGoalMutation(result, err)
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
			message, err := goalNoticeMessage(kind, update.State)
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
	if !e.WorkflowCompleted() {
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
	if _, err := e.GoalAvailability(); err != nil {
		reportErr(err)
		return
	}
	completed, receipt, err := e.store.CompleteGoalIfActive(goal.ID)
	if err != nil {
		reportErr(err)
		return
	}
	if !receipt.Committed {
		return
	}
	if _, err := e.enqueueGoalNotice(GoalNoticeStatus, GoalStatusUpdate{State: &completed}); err != nil {
		reportErr(err)
	}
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
	if !e.goalLoop.Start() {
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
	if e.goalLoop.Finish(e.goalActive()) {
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
			return e.steerOrderedClose(sessionSteeringProvenance(), intent)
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
	return e.goalLoop.CanContinue() && e.goalActive()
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
