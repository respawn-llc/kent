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
	"core/server/runtimecontrol"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/server/sessionstore"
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
	) (*promptpb.LiveWatchSuccess, error)
}

type HeadlessBootstrap struct {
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
	result, err := l.continueSession(ctx, req, progress, steer, nil)
	return result.observation, err
}

type continuationResult struct {
	observation runCompletion
	queueItemID string
	identity    runtimeids.SessionIdentity
	started     bool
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
	result, err := l.continueSession(ctx, serverapi.RunPromptRequest{
		Intent: serverapi.OpenExistingSessionLaunchIntent(steer.Identity.ID), CallerSessionID: req.CallerSessionId,
	}, nil, steer, &queueID)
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

func (l *headlessPromptLauncher) continueSession(ctx context.Context, req serverapi.RunPromptRequest, progress serverapi.RunPromptProgressSink, steer runtimecontrol.PreparedLiveSteer, queueID *runtimeids.QueueItemID) (continuationResult, error) {
	id := steer.Identity.ID
	for {
		var preparedResource *runtimeids.SessionResourceRef
		var steerAdmission *sessionruntime.SteerContinuation
		var workflowExecution sessionruntime.WorkflowSessionExecution
		if queueID != nil {
			caller := sessionruntime.HumanLiveSteer
			if steer.AgentSteer != nil {
				caller = sessionruntime.AgentLiveSteer
			}
			var err error
			steerAdmission, err = l.boot.RuntimeAuthority.PrepareSteerContinuation(ctx, id, caller)
			if err != nil {
				return continuationResult{}, err
			}
			workflowExecution = steerAdmission.WorkflowExecution()
		}
		execution := workflowExecution.Handle
		if execution == nil {
			execution, _ = l.boot.RuntimeAuthority.SessionExecution(id)
		}
		if execution != nil {
			ref, ok := execution.Scope().Resource()
			if !ok {
				return continuationResult{}, errors.New("Agent execution resource is required")
			}
			preparedResource = &ref
		}
		launchReq := sessionlaunch.PlanRequest{
			Mode: launch.ModeHeadless, Intent: req.Intent,
			CallerSessionID: req.CallerSessionID, Overrides: req.Overrides,
		}
		if preparedResource != nil {
			var descriptor session.SessionDescriptor
			var err error
			if queueID == nil {
				var active sessionlaunch.ActiveRunPreparation
				active, err = l.boot.SessionLaunch.PrepareActiveRun(ctx, id, req.CallerSessionID, req.Overrides.ThinkingLevel)
				descriptor, steer.Identity = active.Descriptor, active.Identity
			} else {
				var record session.PersistedSessionRecord
				record, err = session.ResolvePersistedSessionRecord(ctx, l.boot.Metadata, id.String())
				if err == nil {
					descriptor, err = session.NewScopedOpenSessionDescriptor(id, record.SessionDir)
				}
			}
			if err != nil {
				return continuationResult{}, err
			}
			prepared, changed, err := l.prepareActiveContinuation(ctx, descriptor, *preparedResource, steer, progress, ignoredActiveRunSettings(req.Overrides), queueID, steerAdmission)
			if err != nil {
				return continuationResult{}, err
			}
			if changed {
				continue
			}
			prepared.started = workflowExecution.Resumed
			return prepared, nil
		}
		launchService := l.boot.SessionLaunch
		if queueID != nil {
			var err error
			launchService, err = l.boot.ResolveSessionLaunch(ctx, id.String())
			if err != nil {
				return continuationResult{}, err
			}
		}
		if strings.TrimSpace(launchReq.Overrides.ThinkingLevel) != "" {
			var err error
			launchReq, err = launchService.SaveRunSelection(ctx, launchReq)
			if err != nil {
				return continuationResult{}, err
			}
		}
		result, err := launchService.PlanLaunchSession(ctx, launchReq)
		if err != nil {
			return continuationResult{}, err
		}
		steer.Identity = result.Identity
		prepared, changed, err := l.prepareContinuationRuntime(ctx, result.Plan, progress, steer.AgentSteer, steerAdmission)
		if changed || err != nil {
			if err != nil {
				return continuationResult{}, err
			}
			continue
		}
		run := &headlessPromptRuntime{
			identity: result.Identity, plan: prepared, warnings: result.Warnings,
			selectionWarnings: result.RunSelectionWarnings, progress: progress,
			liveRunObserver: l.boot.LiveRunObserver,
			ctx:             ctx, prompt: req.Prompt, history: l.boot.PromptHistory,
		}
		if queueID == nil {
			return continuationResult{observation: run}, nil
		}
		run.prompt = steer.Text
		item, err := run.acceptInitialSteer(ctx, *queueID)
		return continuationResult{identity: result.Identity, queueItemID: item.ID, started: true}, err
	}
}

func (l *headlessPromptLauncher) prepareActiveContinuation(ctx context.Context, descriptor session.SessionDescriptor, resource runtimeids.SessionResourceRef, steer runtimecontrol.PreparedLiveSteer, progress serverapi.RunPromptProgressSink, ignored []runpromptpb.IgnoredRunSetting, queueID *runtimeids.QueueItemID, steerAdmission *sessionruntime.SteerContinuation) (continuationResult, bool, error) {
	result := continuationResult{identity: steer.Identity}
	var prepared *runObservation
	if queueID == nil {
		prepared = &runObservation{identity: steer.Identity, ctx: ctx, observer: l.boot.LiveRunObserver, response: runResponse(steer.Identity)}
		result.observation = prepared
	}
	_, changed, err := l.boot.RuntimeAuthority.ContinueAgentExecution(ctx, sessionruntime.ActiveContinuation{
		Descriptor: descriptor, Resource: resource, Steer: steerAdmission,
		Join: func(joinCtx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
			var stopProgress func()
			var itemID string
			if queueID != nil {
				itemID = queueID.String()
			} else {
				var err error
				stopProgress, err = l.boot.RuntimeAuthority.ObserveRuntimeEvents(resource, func(event runtime.Event) { PublishRunPromptProgress(progress, event) })
				if err != nil {
					return err
				}
				itemID = runtimeids.NewQueueItemID().String()
			}
			admit := accept
			if progress != nil {
				admit = func(commit func() (bool, error)) (bool, error) {
					return accept(func() (bool, error) {
						accepted, err := commit()
						if accepted {
							progress.PublishRunPromptProgress(&runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_ActiveSteerAccepted{ActiveSteerAccepted: &runpromptpb.ActiveSteerAccepted{IgnoredSettings: ignored}}})
						}
						return accepted, err
					})
				}
			}
			item, observer, accepted, err := l.steering.SubmitLiveSteer(joinCtx, itemID, steer, engine, admit)
			if accepted {
				result.queueItemID = item.ID
				if prepared != nil {
					prepared.stopProgress = stopProgress
					prepared.handle = observer
					prepared.response.SessionName = engine.SessionName()
				}
			} else if stopProgress != nil {
				stopProgress()
			}
			return err
		},
	})
	if err != nil || changed {
		return continuationResult{}, changed, err
	}
	return result, false, nil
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
	prompt     string
	steer      *runtime.AgentSteer
	acceptance *initialSteerAcceptance
}

type initialSteerAcceptance struct {
	id     runtimeids.QueueItemID
	result chan runtime.QueuedUserMessage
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

func (p *headlessRuntimePlan) CloseWithFailure(failed bool) error {
	if p == nil || p.handle == nil {
		return nil
	}
	var stopErr error
	if failed {
		stopErr = p.handle.Stop(context.Background())
	}
	return errors.Join(stopErr, p.handle.Close(context.Background()))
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

func (l *headlessPromptLauncher) prepareContinuationRuntime(ctx context.Context, plan launch.SessionPlan, progress serverapi.RunPromptProgressSink, agentSteer *runtime.AgentSteer, steerAdmission *sessionruntime.SteerContinuation) (*headlessRuntimePlan, bool, error) {
	prepared, err := l.runtimeLaunchRequest(plan, progress, agentSteer)
	if err != nil {
		return nil, false, err
	}
	handle, changed, err := l.boot.RuntimeAuthority.ContinueAgentExecution(ctx, sessionruntime.IdleContinuation{Request: prepared.request, Steer: steerAdmission})
	if err != nil || changed {
		return nil, changed, err
	}
	prepared.plan.handle = handle
	return prepared.plan, false, nil
}

func (l *headlessPromptLauncher) runtimeLaunchRequest(plan launch.SessionPlan, progress serverapi.RunPromptProgressSink, agentSteer *runtime.AgentSteer) (*preparedRuntimeLaunch, error) {
	if l.boot.RuntimeAuthority == nil {
		return nil, errors.New("headless run prompt requires a session runtime authority")
	}
	sessionID := plan.Descriptor.SessionID()
	options, err := sessionruntime.SessionRuntimeOptions(plan, l.boot.ManagedWorktreeBaseDir, launch.ModeHeadless)
	if err != nil {
		return nil, err
	}
	options.OnLoggingFailure = func(message string) {
		if progress != nil {
			progress.PublishRunPromptProgress(&runpromptpb.ProgressEvent{
				Payload: &runpromptpb.ProgressEvent_RunLoggingFailed{RunLoggingFailed: runPromptFailure(message)},
			})
		}
	}
	options.OnEvent = func(evt runtime.Event) {
		PublishRunPromptProgress(progress, evt)
	}
	runtimePlan, err := sessionruntime.NewAgentRuntimePlan(options)
	if err != nil {
		return nil, err
	}
	prepared := &headlessRuntimePlan{
		sessionID:  sessionID.String(),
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
			select {
			case submission = <-prepared.submission:
			case <-runCtx.Done():
				return context.Cause(runCtx)
			}
			return bridge.WithEngine(runCtx, func(engineCtx context.Context, engine *runtime.Engine) error {
				if accepted := submission.acceptance; accepted != nil {
					return engine.RunInitialSteer(engineCtx, accepted.id, submission.prompt, submission.steer, func(item runtime.QueuedUserMessage) {
						accepted.result <- item
					})
				}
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
					if submission.steer != nil {
						_, err := engine.SubmitAgentSteerWithHooks(engineCtx, *submission.steer, onActive, nil)
						return err
					}
					_, err := engine.SubmitUserMessageWithHooks(engineCtx, submission.prompt, onActive, nil)
					return err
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

func (r *headlessPromptRuntime) Complete(timeout time.Duration) (response *runpromptpb.Success, err error) {
	defer func() {
		if err == nil && response != nil && response.GetQuestion() != nil {
			return
		}
		err = errors.Join(err, r.plan.CloseWithFailure(err != nil))
	}()
	if err := r.recordHistory(); err != nil {
		return nil, err
	}
	ctx, cancel := observationContext(r.ctx, timeout)
	defer cancel()
	return r.submitUserMessage(ctx)
}

func (r *headlessPromptRuntime) recordHistory() error {
	if r.history == nil {
		return nil
	}
	return r.history.RecordPromptHistoryEntry(r.ctx, metadata.PromptHistoryEntry{
		SessionID: r.plan.sessionID, Text: r.plan.PromptHistoryText(r.prompt),
	})
}

func (r *headlessPromptRuntime) acceptInitialSteer(ctx context.Context, id runtimeids.QueueItemID) (runtime.QueuedUserMessage, error) {
	if err := r.recordHistory(); err != nil {
		return runtime.QueuedUserMessage{}, errors.Join(err, r.plan.CloseWithFailure(true))
	}
	acceptance := &initialSteerAcceptance{id: id, result: make(chan runtime.QueuedUserMessage, 1)}
	select {
	case r.plan.submission <- headlessPromptSubmission{prompt: r.prompt, steer: r.plan.agentSteer, acceptance: acceptance}:
	case <-r.plan.handle.Done():
	case <-ctx.Done():
		return runtime.QueuedUserMessage{}, errors.Join(context.Cause(ctx), r.plan.CloseWithFailure(true))
	}
	select {
	case item := <-acceptance.result:
		return item, nil
	case <-r.plan.handle.Done():
		select {
		case item := <-acceptance.result:
			return item, nil
		default:
		}
		if err := r.plan.handle.Wait(ctx); err != nil {
			return runtime.QueuedUserMessage{}, err
		}
		return runtime.QueuedUserMessage{}, errors.New("initial Steer execution ended before input acceptance")
	case <-ctx.Done():
		return runtime.QueuedUserMessage{}, context.Cause(ctx)
	}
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
		return response, context.Cause(ctx)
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
	observation := &runObservation{identity: r.identity, handle: active.observerHandle, observer: r.liveRunObserver, response: response}
	response, err = observation.observe(ctx)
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
