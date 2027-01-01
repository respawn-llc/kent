package runprompt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/agentruntime"
	"core/server/launch"
	"core/server/metadata"
	"core/server/operation"
	"core/server/runtimecontrol"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/shared/apicontract"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type promptHistoryStore interface {
	RecordPromptHistoryEntry(ctx context.Context, entry metadata.PromptHistoryEntry) error
}

type LiveRunObserver interface {
	ObserveLiveRun(
		context.Context,
		runtimeids.SessionID,
		*runtime.LiveRunWaitHandle,
	) (runtimecontrol.LiveRunObservation, error)
}

type HeadlessBootstrap struct {
	Operations           *operation.OperationOwner
	Metadata             *metadata.Store
	SessionLaunch        *sessionlaunch.Service
	ResolveSessionLaunch func(context.Context, string) (*sessionlaunch.Service, error)
	PromptHistory        promptHistoryStore
	RuntimeAuthority     *sessionruntime.Authority
	LiveRunObserver      LiveRunObserver
	// ManagedWorktreeBaseDir is the server-owned managed Worktree namespace.
	ManagedWorktreeBaseDir string
}

func NewInProcessRunPromptClient(boot HeadlessBootstrap) apicontract.RunPromptService {
	return &inProcessRunPromptService{launcher: newHeadlessPromptLauncher(boot)}
}

func newHeadlessPromptLauncher(boot HeadlessBootstrap) *headlessPromptLauncher {
	launcher := &headlessPromptLauncher{boot: boot}
	launcher.steering = runtimecontrol.NewService(boot.RuntimeAuthority, boot.Metadata).WithPromptHistoryStore(boot.PromptHistory)
	return launcher
}

type headlessPromptLauncher struct {
	boot     HeadlessBootstrap
	steering *runtimecontrol.Service
}

func (l *headlessPromptLauncher) prepareHeadlessPrompt(ctx context.Context, req serverapi.RunPromptRequest, progress serverapi.RunPromptProgressSink) (runCompletion, error) {
	if l.boot.SessionLaunch == nil {
		return nil, errors.New("headless session launch service is required")
	}
	selectedSessionID, openingExisting := req.Intent.SessionID()
	if openingExisting {
		return l.prepareContinuation(ctx, req, progress, selectedSessionID)
	}
	launchReq := sessionlaunch.PlanRequest{
		Mode:            launch.ModeHeadless,
		Intent:          req.Intent,
		CallerSessionID: req.CallerSessionID,
		Overrides:       req.Overrides,
	}
	result, err := l.boot.SessionLaunch.PlanLaunchSession(ctx, launchReq)
	if err != nil {
		return nil, err
	}
	plan := result.Plan
	agentSteer, err := l.steering.AgentSteerForCaller(ctx, req.CallerSessionID, req.Prompt)
	if err != nil {
		return nil, err
	}
	runtimePlan, err := l.prepareRuntime(ctx, plan, progress, agentSteer)
	if err != nil {
		return nil, err
	}
	var sessionStarted *runpromptpb.SessionStarted
	if req.Intent.Kind() == serverapi.SessionLaunchIntentCreateNew {
		sessionStarted = &runpromptpb.SessionStarted{SessionId: runtimePlan.sessionID, ShortId: protoapi.SessionShortIDToProto(result.Identity.ShortID)}
	}
	return &headlessPromptRuntime{
		identity:          result.Identity,
		plan:              runtimePlan,
		warnings:          result.Warnings,
		selectionWarnings: result.RunSelectionWarnings,
		progress:          progress,
		sessionStarted:    sessionStarted,
		liveRunObserver:   l.boot.LiveRunObserver,
		ctx:               ctx, prompt: req.Prompt, history: l.boot.PromptHistory,
	}, nil
}

func (l *headlessPromptLauncher) prepareContinuation(ctx context.Context, req serverapi.RunPromptRequest, progress serverapi.RunPromptProgressSink, id runtimeids.SessionID) (runCompletion, error) {
	if l.boot.RuntimeAuthority == nil {
		return nil, errors.New("headless run prompt requires a session runtime authority")
	}
	steer, err := l.steering.PrepareSessionSteer(ctx, runtimeids.SessionIdentity{ID: id}, req.CallerSessionID, req.Prompt)
	if err != nil {
		return nil, err
	}
	launchReq := sessionlaunch.PlanRequest{
		Mode: launch.ModeHeadless, Intent: req.Intent, CallerSessionID: req.CallerSessionID, Overrides: req.Overrides,
	}
	result, err := l.continueSession(ctx, steer, sessionContinuation{
		itemID:      runtimeids.NewQueueItemID(),
		headlessRun: true,
		prepare: func(ctx context.Context, selection continuationSelection) (sessionlaunch.PlanResult, error) {
			if selection.active {
				identity, err := l.boot.SessionLaunch.PrepareActiveRun(ctx, id, req.CallerSessionID, req.Overrides.ThinkingLevel)
				return sessionlaunch.PlanResult{Identity: identity}, err
			}
			prepared := launchReq
			if strings.TrimSpace(prepared.Overrides.ThinkingLevel) != "" {
				var err error
				prepared, err = l.boot.SessionLaunch.SaveRunSelection(ctx, prepared)
				if err != nil {
					return sessionlaunch.PlanResult{}, err
				}
			}
			return l.boot.SessionLaunch.PlanLaunchSession(ctx, prepared)
		},
		observe: &continuationObservation{
			progress: progress, ignored: ignoredActiveRunSettings(req.Overrides), timeout: req.Timeout,
		},
	})
	if err != nil {
		return nil, err
	}
	return result.observation, nil
}

type continuationResult struct {
	observation *runObservation
	queueItemID string
	identity    runtimeids.SessionIdentity
	started     bool
}

type sessionContinuation struct {
	headlessRun bool
	itemID      runtimeids.QueueItemID
	prepare     func(context.Context, continuationSelection) (sessionlaunch.PlanResult, error)
	observe     *continuationObservation
}

type continuationSelection struct {
	active   bool
	workflow *sessionruntime.WorkflowSteerSelection
}

type continuationObservation struct {
	progress serverapi.RunPromptProgressSink
	ignored  []runpromptpb.IgnoredRunSetting
	timeout  time.Duration
}

func LiveSteer(ctx context.Context, boot HeadlessBootstrap, req *runtimepb.LiveSteerRequest) (response *runtimepb.LiveSteerSuccess, err error) {
	l := newHeadlessPromptLauncher(boot)
	steer, err := l.steering.PrepareLiveSteer(ctx, req.SessionId, req.CallerSessionId, req.Text)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = serverapi.WithSessionTarget(serverapi.ProjectedSessionTarget{Identity: steer.Identity}, err)
	}()
	queueID, err := runtimeids.ParseQueueItemID(req.QueueItemId)
	if err != nil {
		return nil, err
	}
	id := steer.Identity.ID
	result, err := l.continueSession(ctx, steer, sessionContinuation{
		itemID: queueID,
		prepare: func(ctx context.Context, selection continuationSelection) (sessionlaunch.PlanResult, error) {
			if selection.active || selection.workflow != nil {
				return sessionlaunch.PlanResult{Identity: steer.Identity}, nil
			}
			service, err := boot.ResolveSessionLaunch(ctx, id.String())
			if err != nil {
				return sessionlaunch.PlanResult{}, err
			}
			return service.PlanLaunchSession(ctx, sessionlaunch.PlanRequest{
				Mode: launch.ModeHeadless, Intent: serverapi.OpenExistingSessionLaunchIntent(id), CallerSessionID: req.CallerSessionId,
			})
		},
	})
	if err != nil {
		return nil, err
	}
	disposition := runtimepb.LiveSteerDisposition_LIVE_STEER_DISPOSITION_STEERED
	if result.started {
		disposition = runtimepb.LiveSteerDisposition_LIVE_STEER_DISPOSITION_STARTED
	}
	return &runtimepb.LiveSteerSuccess{
		QueueItemId: result.queueItemID,
		Session:     protoapi.SessionIdentityToProto(result.identity),
		Disposition: disposition,
	}, nil
}

func (l *headlessPromptLauncher) continueSession(ctx context.Context, steer runtimecontrol.PreparedLiveSteer, request sessionContinuation) (_ continuationResult, err error) {
	id := steer.Identity.ID
	authority := l.boot.RuntimeAuthority
	selection, err := authority.SelectWorkflowSteer(ctx, id)
	if err != nil {
		return continuationResult{}, err
	}
	caller := sessionruntime.HumanLiveSteer
	if steer.AgentSteer != nil {
		caller = sessionruntime.AgentLiveSteer
	}
	admissionCtx := ctx
	var cancel context.CancelFunc
	startDeadline := func() {
		if request.observe != nil && cancel == nil && request.observe.timeout > 0 {
			admissionCtx, cancel = context.WithTimeoutCause(ctx, request.observe.timeout, errContinuationTimeout)
		}
	}
	defer func() {
		if err != nil && cancel != nil {
			cancel()
		}
	}()
	for {
		if err := context.Cause(admissionCtx); err != nil {
			return continuationResult{}, err
		}
		execution, published := authority.SessionExecution(id)
		active := published
		if selection != nil {
			execution, active = selection.Live, selection.Live != nil
		} else if active {
			if _, scoped := execution.Scope().Workflow(); scoped {
				return continuationResult{}, serverapi.ErrWorkflowSteerScopeClosed
			}
		}
		plan, err := request.prepare(ctx, continuationSelection{active: active, workflow: selection})
		if err != nil {
			return continuationResult{}, err
		}
		identity := plan.Identity
		var target *sessionruntime.WorkflowSteerTarget
		if selection != nil {
			// An interrupted Node can still have a published execution. Its
			// retirement wait shares the active continuation's deadline.
			if published {
				startDeadline()
			}
			target, err = authority.PrepareSelectedWorkflowSteer(admissionCtx, id, caller, *selection)
			if err != nil {
				return continuationResult{}, err
			}
		}
		if target != nil {
			execution, active = target.WorkflowExecution().Handle, true
		}
		candidate := sessionruntime.ContinuationInput{Session: id, Workflow: target, Agent: steer.AgentSteer,
			Message: runtime.QueuedUserInput{ID: request.itemID.String(), ExecutionText: steer.Text, CanonicalPresentation: steer.Text},
		}
		var progress serverapi.RunPromptProgressSink
		if request.observe != nil {
			capture := runtime.NewQueuedInputCapture()
			candidate.Capture = capture
			progress = request.observe.progress
			if progress != nil {
				candidate.Observe = func(evt runtime.Event) {
					if !capture.Settled() {
						PublishRunPromptProgress(progress, evt)
					}
				}
			}
		}
		if active {
			resource, ok := execution.Scope().Resource()
			if !ok {
				return continuationResult{}, errors.New("Agent execution resource is required")
			}
			candidate.Resource = &resource
		} else {
			runtimePlan, err := l.agentRuntimePlan(plan.Plan, nil, progress)
			if err != nil {
				return continuationResult{}, err
			}
			resource, err := authority.PrepareIdleContinuation(ctx, id, sessionruntime.AgentExecutionRequest{
				Descriptor: plan.Plan.Descriptor, Runtime: &runtimePlan, Resource: sessionruntime.ReplaceAgentResource{},
			})
			if err != nil {
				return continuationResult{}, err
			}
			candidate.Resource, candidate.Idle = resource, true
			candidate.HeadlessRun = request.headlessRun
			if resource != nil {
				if err := steer.RecordHistory(ctx); err != nil {
					return continuationResult{}, err
				}
			}
		}
		if candidate.Resource != nil {
			startDeadline()
		}
		accepted, changed, err := authority.AcceptContinuation(admissionCtx, candidate)
		if changed || err != nil {
			if accepted != nil && accepted.StopProgress != nil {
				accepted.StopProgress()
			}
			if err != nil {
				return continuationResult{}, err
			}
			if selection != nil {
				// Revalidate the pinned Node through Resume after cancellation.
				selection.Live = nil
			}
			continue
		}
		if active && progress != nil {
			progress.PublishRunPromptProgress(&runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_ActiveSteerAccepted{ActiveSteerAccepted: &runpromptpb.ActiveSteerAccepted{IgnoredSettings: request.observe.ignored}}})
		}
		result := continuationResult{identity: identity, queueItemID: accepted.Item.ID, started: accepted.Started}
		if request.observe != nil {
			response := runResponse(identity)
			response.SessionName = accepted.SessionName
			if !active {
				response.Warnings, response.SelectionWarnings = plan.Warnings, plan.RunSelectionWarnings
			}
			result.observation = &runObservation{
				identity: identity, waitContext: admissionCtx, cancel: cancel, observer: l.boot.LiveRunObserver,
				response: response, capture: accepted.Capture,
				execution: accepted.ExecutionHandle, stopProgress: accepted.StopProgress, launched: candidate.Idle,
			}
		}
		if active {
			// Pause only the Run budget. The parent still bounds observation.
			historyStart := time.Now()
			steer.RecordAcceptedHistory(ctx, accepted.ReportPromptHistoryPersistError)
			if observation := result.observation; observation != nil && observation.cancel != nil {
				deadline, _ := observation.waitContext.Deadline()
				observation.cancel()
				observation.waitContext, observation.cancel = context.WithTimeout(ctx, deadline.Sub(historyStart))
			}
		}
		return result, nil
	}
}

func ignoredActiveRunSettings(overrides serverapi.RunPromptOverrides) []runpromptpb.IgnoredRunSetting {
	var ignored []runpromptpb.IgnoredRunSetting
	if overrides.AgentRole != nil {
		ignored = append(ignored, runpromptpb.IgnoredRunSetting_IGNORED_RUN_SETTING_AGENT)
	}
	if strings.TrimSpace(overrides.Model) != "" {
		ignored = append(ignored, runpromptpb.IgnoredRunSetting_IGNORED_RUN_SETTING_MODEL)
	}
	if strings.TrimSpace(overrides.Tools) != "" {
		ignored = append(ignored, runpromptpb.IgnoredRunSetting_IGNORED_RUN_SETTING_TOOLS)
	}
	if strings.TrimSpace(overrides.Theme) != "" {
		ignored = append(ignored, runpromptpb.IgnoredRunSetting_IGNORED_RUN_SETTING_THEME)
	}
	if overrides.ModelTimeoutSeconds > 0 {
		ignored = append(ignored, runpromptpb.IgnoredRunSetting_IGNORED_RUN_SETTING_MODEL_TIMEOUT)
	}
	return ignored
}

type headlessRuntimePlan struct {
	handle     sessionruntime.ExecutionHandle
	sessionID  string
	submission chan headlessPromptSubmission
	activeRun  chan activeRunCapture
	onActive   func()
	agentSteer *runtime.AgentSteer
}

type headlessPromptSubmission struct {
	prompt string
	steer  *runtime.AgentSteer
}

type activeRunCapture struct {
	observerHandle *runtime.LiveRunWaitHandle
	sessionName    *string
	err            error
}

func (p *headlessRuntimePlan) PromptHistoryText(fallback string) string {
	if p != nil && p.agentSteer != nil && p.agentSteer.Message().Content != nil {
		return *p.agentSteer.Message().Content
	}
	return fallback
}

func (l *headlessPromptLauncher) prepareRuntime(ctx context.Context, plan launch.SessionPlan, progress serverapi.RunPromptProgressSink, agentSteer *runtime.AgentSteer) (*headlessRuntimePlan, error) {
	prepared, err := l.runtimeLaunchRequest(plan, progress, agentSteer)
	if err != nil {
		return nil, err
	}
	handle, err := l.boot.RuntimeAuthority.StartAgentExecution(ctx, prepared.request)
	if err != nil {
		return nil, err
	}
	prepared.plan.handle = handle
	return prepared.plan, nil
}

type preparedRuntimeLaunch struct {
	request sessionruntime.AgentExecutionRequest
	plan    *headlessRuntimePlan
}

func (l *headlessPromptLauncher) agentRuntimePlan(plan launch.SessionPlan, progress, loggingProgress serverapi.RunPromptProgressSink) (sessionruntime.AgentRuntimePlan, error) {
	if l.boot.RuntimeAuthority == nil {
		return sessionruntime.AgentRuntimePlan{}, errors.New("headless run prompt requires a session runtime authority")
	}
	options, err := sessionruntime.SessionRuntimeOptions(plan, l.boot.ManagedWorktreeBaseDir, launch.ModeHeadless)
	if err != nil {
		return sessionruntime.AgentRuntimePlan{}, err
	}
	options.OnLoggingFailure = func(message string) {
		if loggingProgress != nil {
			loggingProgress.PublishRunPromptProgress(&runpromptpb.ProgressEvent{
				Payload: &runpromptpb.ProgressEvent_RunLoggingFailed{RunLoggingFailed: runPromptFailure(message)},
			})

		}
	}
	options.OnEvent = func(evt runtime.Event) {
		PublishRunPromptProgress(progress, evt)
	}
	return sessionruntime.NewAgentRuntimePlan(options)
}

func (l *headlessPromptLauncher) runtimeLaunchRequest(plan launch.SessionPlan, progress serverapi.RunPromptProgressSink, agentSteer *runtime.AgentSteer) (*preparedRuntimeLaunch, error) {
	runtimePlan, err := l.agentRuntimePlan(plan, progress, progress)
	if err != nil {
		return nil, err
	}
	prepared := &headlessRuntimePlan{
		sessionID:  plan.Descriptor.SessionID().String(),
		submission: make(chan headlessPromptSubmission),
		activeRun:  make(chan activeRunCapture, 1),
		agentSteer: agentSteer,
	}
	request := sessionruntime.AgentExecutionRequest{
		Descriptor: plan.Descriptor,
		Runtime:    &runtimePlan,
		Resource:   sessionruntime.ReplaceAgentResource{},
		Runner: func(runCtx context.Context, _ sessionruntime.ExecutionScope, bridge sessionruntime.AgentRuntimeBridge) error {
			var submission headlessPromptSubmission
			var submitted bool
			select {
			case submission, submitted = <-prepared.submission:
				if !submitted {
					return nil
				}
			case <-runCtx.Done():
				return context.Cause(runCtx)
			}
			return bridge.WithEngine(runCtx, func(engineCtx context.Context, engine *runtime.Engine) error {
				var waitHandle *runtime.LiveRunWaitHandle
				var waitStartErr error
				submit := func() error {
					onActive := func() {
						waitHandle, waitStartErr = engine.CaptureActiveRunResult()
						prepared.activeRun <- activeRunCapture{
							observerHandle: waitHandle,
							sessionName:    engine.SessionName(),
							err:            waitStartErr,
						}
						if waitStartErr == nil && prepared.onActive != nil {
							prepared.onActive()
						}
					}
					return engine.SubmitHeadlessPrompt(engineCtx, submission.prompt, submission.steer, onActive)
				}
				submitErr := submit()
				if waitHandle != nil {
					_, waitErr := waitHandle.Wait(engineCtx)
					if waitErr != nil && submitErr == nil && !errors.Is(waitErr, runtime.ErrLiveRunNoFinalAnswer) {
						submitErr = waitErr
					}
				} else if waitStartErr != nil && submitErr == nil {
					submitErr = waitStartErr
				}
				return submitErr
			})
		},
	}
	return &preparedRuntimeLaunch{request: request, plan: prepared}, nil
}

type headlessPromptRuntime struct {
	identity          runtimeids.SessionIdentity
	plan              *headlessRuntimePlan
	warnings          []string
	selectionWarnings []runpromptpb.RunSelectionWarning
	progress          serverapi.RunPromptProgressSink
	sessionStarted    *runpromptpb.SessionStarted
	liveRunObserver   LiveRunObserver
	ctx               context.Context
	prompt            string
	history           promptHistoryStore
}

// Before handoff, let the unused runner finish without interrupting the Session.
func (p *headlessRuntimePlan) abandonSubmission() error {
	close(p.submission)
	return p.handle.Wait(context.Background())
}

func (r *headlessPromptRuntime) Complete(timeout time.Duration) (response *runpromptpb.Success, err error) {
	if err := r.recordHistory(); err != nil {
		return nil, errors.Join(err, r.plan.abandonSubmission())
	}
	ctx, cancel := observationContext(r.ctx, timeout)
	defer cancel()
	response, err = r.submitUserMessage(ctx)
	if err != nil && errors.Is(context.Cause(ctx), errContinuationTimeout) {
		err = errors.Join(err, r.plan.handle.Stop(context.Background()))
	}
	return response, err
}

func (r *headlessPromptRuntime) recordHistory() error {
	if r.history == nil {
		return nil
	}
	return r.history.RecordPromptHistoryEntry(r.ctx, metadata.PromptHistoryEntry{
		SessionID: r.plan.sessionID, Text: r.plan.PromptHistoryText(r.prompt),
	})
}

func (r *headlessPromptRuntime) submitUserMessage(ctx context.Context) (*runpromptpb.Success, error) {
	if r.plan == nil || r.plan.handle == nil {
		return &runpromptpb.Success{}, errors.Join(serverapi.ErrRuntimeUnavailable, errors.New("headless runtime is unavailable"))
	}
	response := runResponse(r.identity)
	response.Warnings = append([]string(nil), r.warnings...)
	response.SelectionWarnings = append([]runpromptpb.RunSelectionWarning(nil), r.selectionWarnings...)
	r.plan.onActive = r.publishSessionStarted
	var (
		active    activeRunCapture
		hasActive bool
		err       error
	)
	select {
	case r.plan.submission <- headlessPromptSubmission{
		prompt: r.prompt,
		steer:  r.plan.agentSteer,
	}:
	case <-r.plan.handle.Done():
		active, hasActive, err = r.completedBeforeActivation(ctx)
		if err != nil {
			return response, err
		}
	case <-ctx.Done():
		return response, errors.Join(context.Cause(ctx), r.plan.abandonSubmission())
	}
	if !hasActive {
		select {
		case active = <-r.plan.activeRun:
			hasActive = true
		case <-r.plan.handle.Done():
			active, hasActive, err = r.completedBeforeActivation(ctx)
			if err != nil {
				return response, err
			}
		case <-ctx.Done():
			return response, context.Cause(ctx)
		}
	}
	response.SessionName = active.sessionName
	if active.err != nil {
		return response, active.err
	}
	observation := &runObservation{identity: r.identity, observer: r.liveRunObserver, response: response}
	response, err = observation.observe(ctx, active.observerHandle)
	if err == nil && response.GetQuestion() == nil {
		err = r.plan.handle.Wait(ctx)
	}
	return response, err
}

func (r *headlessPromptRuntime) completedBeforeActivation(ctx context.Context) (activeRunCapture, bool, error) {
	select {
	case active := <-r.plan.activeRun:
		return active, true, nil
	default:
	}
	if err := r.plan.handle.Wait(ctx); err != nil {
		return activeRunCapture{}, false, err
	}
	return activeRunCapture{}, false, runtime.ErrNoActiveLiveRun
}

func liveWatchFailureError(failure *promptpb.LiveWatchFailure) error {
	if failure == nil {
		return errors.New("live run failed")
	}
	reason := strings.TrimSpace(failure.Reason)
	if failure.Diagnostic != nil && strings.TrimSpace(*failure.Diagnostic) != "" {
		return fmt.Errorf("%s: %s", reason, strings.TrimSpace(*failure.Diagnostic))
	}
	if reason == "" {
		return errors.New("live run failed")
	}
	return errors.New(reason)
}

func (r *headlessPromptRuntime) publishSessionStarted() {
	if r == nil || r.progress == nil || r.sessionStarted == nil {
		return
	}
	started := r.sessionStarted
	r.sessionStarted = nil
	r.progress.PublishRunPromptProgress(&runpromptpb.ProgressEvent{
		Payload: &runpromptpb.ProgressEvent_SessionStarted{SessionStarted: started},
	})

}
