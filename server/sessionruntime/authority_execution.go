package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"core/server/agentruntime"
	"core/server/tools"
	"core/shared/runtimeids"
)

type ExecutionHandle interface {
	Scope() ExecutionScope
	Done() <-chan struct{}
	RequestStop() bool
	Stop(context.Context) error
	Wait(context.Context) error
	Close(context.Context) error
}

type executionPhase uint8

const (
	executionPhaseQueued executionPhase = iota + 1
	executionPhaseRunning
	executionPhaseFinalizing
)

type executionAdmission uint8

const (
	executionProvisional executionAdmission = iota + 1
	executionAccepted
)

type ExecutionPromptSnapshot struct {
	Scope     ExecutionScope
	Request   tools.AskQuestionRequest
	CreatedAt time.Time
}

type ExecutionPromptFeed interface {
	PromptPendingScope(ExecutionScope, tools.AskQuestionRequest, time.Time) error
	PromptResolvedScope(ExecutionScope, string) error
}

type execution struct {
	authority *Authority
	exactMu   sync.Mutex
	resource  *agentResource
	scope     ExecutionScope
	script    *TaskScriptExecutionTarget
	workflow  *runtime.CurrentNodeExecutionBinding
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}

	// Published by closing done.
	runErr  error
	stopErr error
	prompts executionPromptStore

	phase     executionPhase
	admission executionAdmission

	protocolViolations int64
	onRetire           func()
}

func (e *execution) Scope() ExecutionScope { return e.scope }

func (e *execution) Done() <-chan struct{} { return e.done }

func (e *execution) Stop(ctx context.Context) error {
	e.RequestStop()
	if err := e.awaitDone(ctx); err != nil {
		return err
	}
	return e.stopErr
}

func (e *execution) RequestStop() bool {
	select {
	case <-e.done:
		return false
	default:
		e.cancel()
		return true
	}
}

func (e *execution) Wait(ctx context.Context) error {
	if err := e.awaitDone(ctx); err != nil {
		return err
	}
	return e.runErr
}

func (e *execution) Close(ctx context.Context) error {
	return e.awaitDone(ctx)
}

func (e *execution) awaitDone(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-e.done:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (e *execution) finish(runErr error, stopErr error) {
	releaseAdmission, workErr := e.awaitModelWorkAndLockAdmission()
	if workErr != nil {
		if runErr == nil {
			runErr = workErr
		} else {
			runErr = errors.Join(runErr, workErr)
		}
	}
	if e.resource != nil && (runErr != nil || context.Cause(e.ctx) != nil) {
		e.resource.mu.Lock()
		accepted := e.admission == executionAccepted
		e.resource.mu.Unlock()
		if accepted {
			e.authority.Leases().Interrupt(e.resource.ref.SessionID())
		}
	}
	cleanupErr := e.cleanup()
	if releaseAdmission != nil {
		releaseAdmission()
	}
	e.retire()
	authority := e.authority
	executionErr := runErr
	if cleanupErr != nil {
		executionErr = errors.Join(executionErr, cleanupErr)
	}
	abort, abortErr := runtimeAbortFromError(executionErr)
	if abortErr != nil {
		executionErr = errors.Join(executionErr, abortErr)
	}
	var closeErr error
	if e.resource != nil {
		if e.resource.logger != nil {
			if executionErr != nil {
				e.resource.logger.Logf("runtime.execution.exit scope_id=%s error=%q", e.scope.ID(), executionErr.Error())
			} else {
				e.resource.logger.Logf("runtime.execution.exit scope_id=%s ok", e.scope.ID())
			}
		}
		e.resource.releasePin()
		if abort {
			closeErr = authority.retireExactResource(context.Background(), e.resource, runtime.QueuedUserMessageFailureClosing, executionErr)
		}
	}
	finalErr := executionErr
	if closeErr != nil {
		finalErr = errors.Join(finalErr, closeErr)
	}
	e.runErr = finalErr
	e.stopErr = errors.Join(stopErr, cleanupErr, closeErr, abortErr)
	if e.onRetire != nil {
		e.onRetire()
	}
	close(e.done)
}

type runtimeAbortDisposition interface {
	RuntimeAbortDisposition() (committed bool, cause error)
}

func runtimeAbortDispositionFromError(err error) (runtimeAbortDisposition, bool) {
	var abort runtimeAbortDisposition
	if !errors.As(err, &abort) {
		return nil, false
	}
	return abort, true
}

// IsRuntimeAbort reports whether err carries the Runtime-abort disposition used
// by the Session Runtime owner to retire a failed Engine.
func IsRuntimeAbort(err error) bool {
	_, ok := runtimeAbortDispositionFromError(err)
	return ok
}

func runtimeAbortFromError(err error) (bool, error) {
	abort, ok := runtimeAbortDispositionFromError(err)
	if !ok {
		return false, nil
	}
	_, cause := abort.RuntimeAbortDisposition()
	if cause == nil || !errors.Is(err, cause) {
		return true, fmt.Errorf(
			"runtime abort disposition %T must expose its exact cause through the error chain",
			abort,
		)
	}
	return true, nil
}

func (e *execution) retire() {
	e.exactMu.Lock()
	defer e.exactMu.Unlock()
	e.authority.mu.Lock()
	defer e.authority.mu.Unlock()
	if e.authority.byScope[e.scope.ID()] == e {
		delete(e.authority.byScope, e.scope.ID())
	}
}

// The Script finalizer needs the exact scope until completion commits.
func (e *execution) beginWorkflowFinalization() error {
	e.exactMu.Lock()
	defer e.exactMu.Unlock()
	e.authority.mu.Lock()
	if e.authority.byScope[e.scope.ID()] != e {
		e.authority.mu.Unlock()
		return nil
	}
	if e.phase != executionPhaseRunning {
		e.authority.mu.Unlock()
		return e.authority.invariant(
			"begin Script execution finalization",
			fmt.Errorf("scope=%s phase=%d", e.scope.ID(), e.phase),
		)
	}
	if e.scope.Kind() != ExecutionScopeScript {
		e.authority.mu.Unlock()
		return e.authority.invariant(
			"begin Script execution finalization",
			fmt.Errorf("scope=%s kind=%d", e.scope.ID(), e.scope.Kind()),
		)
	}
	e.phase = executionPhaseFinalizing
	e.authority.mu.Unlock()
	return nil
}

func (e *execution) hasScheduledModelWork() bool {
	return e.resource.engine.HasScheduledQueuedUserWork() || e.resource.engine.GoalLoopRunning()
}

func (e *execution) awaitModelWorkAndLockAdmission() (release func(), workErr error) {
	if e.resource == nil {
		return nil, nil
	}
	// Admission and removal share the resource's turn lock. A callback that joins
	// this execution may start more model work as the prior worker ends.
	e.resource.turnMu.Lock()
	engine := e.resource.engine
	for e.hasScheduledModelWork() {
		waitCtx := e.ctx
		if context.Cause(e.ctx) != nil {
			// Scheduled model work uses the runtime lifecycle, so stop its
			// continuations before joining the canceled execution.
			engine.CancelScheduledModelWork()
			_, interruptErr := engine.TryInterruptActiveRun()
			workErr = errors.Join(workErr, interruptErr)
			waitCtx = context.WithoutCancel(e.ctx)
		}
		e.resource.turnMu.Unlock()
		waitErr := engine.WaitForScheduledQueuedUserWork(waitCtx)
		if waitErr == nil {
			waitErr = engine.WaitForGoalLoop(waitCtx)
		}
		workErr = errors.Join(workErr, waitErr)
		e.resource.turnMu.Lock()
		if waitErr != nil && context.Cause(e.ctx) == nil {
			break
		}
	}
	return e.resource.turnMu.Unlock, workErr
}

func (e *execution) cleanup() error {
	promptErr := e.prompts.Close(context.Canceled)
	var bindingErr error
	if e.workflow != nil {
		bindingErr = e.workflow.Close()
		e.workflow = nil
	}
	if e.resource == nil {
		return errors.Join(promptErr, bindingErr)
	}
	// Interrupt can wake a Question or Approval waiter before it finishes
	// canceling the execution. Keep that execution current through the claim.
	e.exactMu.Lock()
	defer e.exactMu.Unlock()
	resource := e.resource
	pending, pendingErr := resource.engine.PendingWorkSnapshot()
	resource.mu.Lock()
	defer resource.mu.Unlock()
	if resource.current != e {
		return errors.Join(
			promptErr, bindingErr,
			fmt.Errorf(
				"agent execution scope %s is not current for resource %s generation %d",
				e.scope.ID(),
				resource.ref.SessionID(),
				resource.ref.Generation(),
			),
		)
	}
	cleanupErr := errors.Join(promptErr, bindingErr, pendingErr)
	if resource.askBroker != nil {
		resource.askBroker.SetLifecycleAskHandler(nil)
	}
	if resource.localTools != nil {
		cleanupErr = errors.Join(cleanupErr, resource.localTools.BindExecutionCorrelation(nil))
	}
	resource.removeExecutionEventObservers(e.scope.ID())
	resource.current = nil
	resource.updateIdleLocked(len(pending.Items) != 0)
	resource.signalLocked()
	return cleanupErr
}

type executionPromptResultKind uint8

const (
	executionPromptResolved executionPromptResultKind = iota + 1
	executionPromptDeclined
	executionPromptFailed
)

type executionPromptResult struct {
	kind       executionPromptResultKind
	resolution tools.AskQuestionResolution
	err        error
}

func resolvedExecutionPromptResult(resolution tools.AskQuestionResolution) executionPromptResult {
	return executionPromptResult{kind: executionPromptResolved, resolution: resolution}
}

func declinedExecutionPromptResult(err error) executionPromptResult {
	return executionPromptResult{kind: executionPromptDeclined, err: err}
}

func failedExecutionPromptResult(err error) executionPromptResult {
	return executionPromptResult{kind: executionPromptFailed, err: err}
}

type executionPromptEntry struct {
	snapshot        ExecutionPromptSnapshot
	response        chan executionPromptResult
	publicationDone chan struct{}
	pendingErr      error
	approval        *approvalPromptLifecycle
}

type executionPromptClosure struct {
	err       error
	questions []*executionPromptEntry
	approvals []*executionPromptEntry
}

type PromptBatchInvariantError struct {
	ToolCallID string
	Detail     string
}

func (e PromptBatchInvariantError) Error() string {
	return fmt.Sprintf("prepared question batch for tool call %q is invalid: %s", e.ToolCallID, e.Detail)
}

type executionPromptStore struct {
	authority *Authority
	// mu is the sole synchronization for pending prompts. Prompt lifecycle
	// mutations must not acquire Authority.mu because status snapshots hold it
	// while reading live execution state.
	mu              sync.RWMutex
	scope           ExecutionScope
	feed            ExecutionPromptFeed
	closed          bool
	pending         map[string]*executionPromptEntry
	promptFollowUps map[promptFollowUpKey]*promptFollowUpSubscription
}

func newExecutionPromptStore(authority *Authority, scope ExecutionScope, feed ExecutionPromptFeed) executionPromptStore {
	return executionPromptStore{
		authority: authority,
		scope:     scope,
		feed:      feed,
		pending:   make(map[string]*executionPromptEntry),
	}
}

func (s *executionPromptStore) Await(ctx context.Context, req tools.AskQuestionRequest) (response tools.AskQuestionResolution, returnErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	toolCallID := strings.TrimSpace(string(req.ToolCallID))
	snapshot := ExecutionPromptSnapshot{
		Scope:     s.scope,
		Request:   req.Clone(),
		CreatedAt: time.Now().UTC(),
	}
	entry := &executionPromptEntry{
		snapshot:        snapshot,
		response:        make(chan executionPromptResult, 1),
		publicationDone: make(chan struct{}),
	}
	if req.Approval {
		entry.response = make(chan executionPromptResult)
		entry.approval = newApprovalPromptLifecycle()
	}
	if s.authority == nil {
		return nil, errors.New("session runtime authority is required")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	if _, exists := s.pending[toolCallID]; exists {
		s.mu.Unlock()
		return nil, fmt.Errorf("prompt %q is already pending", toolCallID)
	}
	s.pending[toolCallID] = entry
	s.mu.Unlock()
	if err := s.publishPending(snapshot); err != nil {
		entry.pendingErr = err
		s.mu.Lock()
		s.removePromptEntryLocked(toolCallID, entry)
		s.mu.Unlock()
		close(entry.publicationDone)
		return nil, err
	}
	close(entry.publicationDone)
	s.mu.Lock()
	s.observePromptFollowUpsLocked(req.StepID, toolCallID)
	s.mu.Unlock()
	if entry.approval != nil {
		return s.awaitApproval(ctx, entry)
	}
	defer func() {
		s.mu.Lock()
		removed := s.removePromptEntryLocked(toolCallID, entry)
		s.mu.Unlock()
		if removed {
			if err := s.publishResolved(snapshot); err != nil && returnErr == nil {
				returnErr = err
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case result := <-entry.response:
		return result.resolution, result.err
	}
}

func (s *executionPromptStore) Close(err error) error {
	if err == nil {
		err = context.Canceled
	}
	if s.authority == nil {
		return nil
	}
	s.mu.Lock()
	closure := s.closeLocked(err)
	s.mu.Unlock()
	publicationErr := s.publishClosure(closure)
	s.releaseClosure(closure)
	return errors.Join(publicationErr, s.closeApprovals(closure, false))
}

func (s *executionPromptStore) closeLocked(err error) executionPromptClosure {
	if err == nil {
		err = context.Canceled
	}
	if !s.closed {
		s.closed = true
		s.closePromptFollowUpsLocked()
	}
	closure := executionPromptClosure{
		err:       err,
		questions: make([]*executionPromptEntry, 0, len(s.pending)),
		approvals: make([]*executionPromptEntry, 0, len(s.pending)),
	}
	for requestID, entry := range s.pending {
		if entry.approval != nil {
			closure.approvals = append(closure.approvals, entry)
			continue
		}
		closure.questions = append(closure.questions, entry)
		delete(s.pending, requestID)
	}
	return closure
}

func (s *executionPromptStore) publishClosure(closure executionPromptClosure) error {
	var publicationErr error
	for _, entry := range closure.questions {
		<-entry.publicationDone
		if entry.pendingErr != nil {
			publicationErr = errors.Join(publicationErr, entry.pendingErr)
			continue
		}
		publicationErr = errors.Join(publicationErr, s.publishResolved(entry.snapshot))
	}
	return publicationErr
}

func (s *executionPromptStore) releaseClosure(closure executionPromptClosure) {
	for _, entry := range closure.questions {
		entry.response <- failedExecutionPromptResult(closure.err)
	}
}

func (s *executionPromptStore) closeApprovals(
	closure executionPromptClosure,
	waitForClaim bool,
) error {
	var closeErr error
	for _, entry := range closure.approvals {
		closeErr = errors.Join(closeErr, s.closeApproval(entry, closure.err, waitForClaim))
	}
	return closeErr
}

func (s *executionPromptStore) hasPending() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.pending) != 0
}

func (s *executionPromptStore) hasPendingID(requestID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, exists := s.pending[requestID]
	return exists
}

func (s *executionPromptStore) tryPendingReferences() (PendingPromptReferences, bool, error) {
	if !s.mu.TryRLock() {
		return nil, false, nil
	}
	defer s.mu.RUnlock()
	references := make(PendingPromptReferences, len(s.pending))
	for requestID, entry := range s.pending {
		if entry == nil {
			return nil, true, errors.New("pending prompt store contains a nil entry")
		}
		reference := PendingPromptReference{StepID: entry.snapshot.Request.StepID}
		if entry.snapshot.Request.Approval {
			reference.Kind = PendingPromptKindSessionApproval
		} else {
			reference.Kind = PendingPromptKindQuestion
		}
		references[runtimeids.ToolCallID(requestID)] = reference
	}
	return references, true, nil
}

func (s *executionPromptStore) publishPending(snapshot ExecutionPromptSnapshot) error {
	if s.feed == nil {
		return nil
	}
	return s.feed.PromptPendingScope(snapshot.Scope, snapshot.Request.Clone(), snapshot.CreatedAt)
}

func (s *executionPromptStore) publishResolved(snapshot ExecutionPromptSnapshot) error {
	if s.feed == nil {
		return nil
	}
	return s.feed.PromptResolvedScope(snapshot.Scope, string(snapshot.Request.ToolCallID))
}

func (a *Authority) AwaitPromptResolution(
	ctx context.Context,
	scopeID runtimeids.ExecutionScopeID,
	req tools.AskQuestionRequest,
) (tools.AskQuestionResolution, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if _, err := runtimeids.ParseStepID(req.StepID); err != nil {
		return nil, fmt.Errorf("pending prompt step identity: %w", err)
	}
	a.mu.Lock()
	execution := a.byScope[scopeID]
	a.mu.Unlock()
	if execution == nil || execution.scope.Kind() != ExecutionScopeAgent {
		return nil, fmt.Errorf("execution scope %s is unavailable", scopeID)
	}
	return execution.prompts.Await(ctx, req)
}

func (a *Authority) sessionExecution(sessionID runtimeids.SessionID) *execution {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	resource := a.resources[sessionID]
	a.mu.Unlock()
	if resource == nil {
		return nil
	}
	resource.mu.Lock()
	execution := resource.current
	resource.mu.Unlock()
	return execution
}

func cloneExecutionPromptSnapshot(snapshot ExecutionPromptSnapshot) ExecutionPromptSnapshot {
	snapshot.Request = snapshot.Request.Clone()
	return snapshot
}
