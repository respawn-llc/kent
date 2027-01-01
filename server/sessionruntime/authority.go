package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/leases"
	"core/server/llm"
	"core/server/runlog"
	"core/server/runtimewire"
	"core/server/sessionstore"
	shelltool "core/server/tools/shell"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/invariant"
	"core/shared/runtimeids"
)

var ErrAuthorityClosed = errors.New("session runtime authority is closed")
var ErrExecutionNoLongerLive = errors.New("exact execution scope is no longer live")
var ErrAgentRuntimePlanRequired = errors.New("agent runtime plan is required")

type AuthorityOptions struct {
	Leases                        *leases.Owner
	AdmitNano                     llm.NanoAdmission
	SubmitSessionNaming           func(runtimeids.SessionID, string, runtime.SessionNamingInput)
	ConnectionRotation            *launch.ConnectionRotation
	ConnectionResolver            *authservice.ConnectionResolver
	OpenRunLog                    runlog.OpenSink
	WorkspaceMembership           runtimewire.WorkspaceMembership
	ProjectWorkspaceContextReader runtime.ProjectWorkspaceContextReader
	Debug                         bool
	Background                    *shelltool.Manager
	StoreOptions                  []session.StoreOption
	EventFeed                     AgentResourceEventFeed
	ResourceLifecycle             AgentResourceLifecycle
	StepLifecycle                 runtime.StepLifecycle
	PromptFeed                    ExecutionPromptFeed
}

func (a *Authority) Leases() *leases.Owner { return a.options.Leases }

func (a *Authority) ClaimResource(ctx context.Context, persisted session.PersistedSessionResolver, id runtimeids.SessionID, name string, options leases.Options) (leases.Result, error) {
	release, err := a.admitSession(ctx, id)
	if err != nil {
		return leases.Result{}, err
	}
	defer release()
	record, err := persisted.ResolvePersistedSession(ctx, id.String())
	if err != nil {
		return leases.Result{}, err
	}
	return a.options.Leases.Claim(runtimeids.SessionIdentity{ID: id, ShortID: record.ShortID}, name, options), nil
}

type Authority struct {
	mu                sync.Mutex
	closed            bool
	lifecycleCtx      context.Context
	lifecycleCancel   context.CancelFunc
	lifecycleWG       sync.WaitGroup
	nextResource      runtimeids.ResourceGeneration
	byScope           map[runtimeids.ExecutionScopeID]*execution
	resources         map[runtimeids.SessionID]*agentResource
	gates             map[runtimeids.SessionID]*sessionAdmissionGate
	workflowSessions  WorkflowSessionExecutionOwner
	options           AuthorityOptions
	invariantPolicy   invariant.Policy
	workflowTaskReads atomic.Pointer[TaskExecutions]
}

// WorkflowSessionExecutionOwner resolves durable Current Node ownership before
// input admission. A nil handle means the Session is not a Current Node.
type WorkflowSessionExecutionOwner interface {
	ResolveSessionWorkflow(context.Context, runtimeids.SessionID) (*workflow.CurrentNodeReference, error)
	EnsureSessionExecution(context.Context, runtimeids.SessionID) (WorkflowSessionExecution, error)
	SelectWorkflowSteer(context.Context, runtimeids.SessionID) (*WorkflowSteerSelection, error)
	EnsureSelectedSessionExecution(context.Context, runtimeids.SessionID, workflow.CurrentNodeReference) (WorkflowSessionExecution, error)
	AdmitOrdinarySteer(context.Context, runtimeids.SessionID, func(context.Context) error) error
}

type WorkflowSessionExecution struct {
	Handle  ExecutionHandle
	Resumed bool
}

func (a *Authority) SetWorkflowSessionExecutionOwner(owner WorkflowSessionExecutionOwner) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.workflowSessions = owner
}

func NewAuthority(options AuthorityOptions) *Authority {
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	options.StoreOptions = slices.Clone(options.StoreOptions)
	authority := &Authority{
		byScope:         make(map[runtimeids.ExecutionScopeID]*execution),
		resources:       make(map[runtimeids.SessionID]*agentResource),
		gates:           make(map[runtimeids.SessionID]*sessionAdmissionGate),
		lifecycleCtx:    lifecycleCtx,
		lifecycleCancel: lifecycleCancel,
		options:         options,
		invariantPolicy: invariant.OperationalPolicy(options.Debug),
	}
	if authority.options.Background != nil {
		authority.options.Background.SetEventHandler(authority.routeBackgroundEvent)
	}
	authority.workflowTaskReads.Store(&TaskExecutions{})
	return authority
}

func (a *Authority) launchLifecycleTask(task func(context.Context)) bool {
	if task == nil {
		return false
	}
	_, err := a.AcceptLifecycleTask(func(ctx context.Context) error {
		task(ctx)
		return nil
	})
	return err == nil
}

func (a *Authority) AcceptLifecycleTask(task func(context.Context) error) (<-chan error, error) {
	if a == nil {
		return nil, errors.New("session runtime authority is required")
	}
	if task == nil {
		return nil, errors.New("lifecycle task is required")
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, ErrAuthorityClosed
	}
	a.lifecycleWG.Add(1)
	ctx := a.lifecycleCtx
	a.mu.Unlock()
	result := make(chan error, 1)
	go a.runLifecycleTask(ctx, task, result)
	return result, nil
}

func (a *Authority) runLifecycleTask(ctx context.Context, task func(context.Context) error, result chan<- error) {
	defer a.lifecycleWG.Done()
	result <- task(ctx)
	close(result)
}

func (a *Authority) ExecutionByCurrentNode(
	projectID string,
	workflowID runtimeids.WorkflowID,
	currentNode workflow.CurrentNodeReference,
) (ExecutionHandle, bool) {
	if a == nil || strings.TrimSpace(projectID) == "" || workflowID.IsZero() {
		return nil, false
	}
	if err := currentNode.Validate(); err != nil {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	execution := a.workflowExecutionByCurrentNodeLocked(WorkflowExecutionRef{
		ProjectID: projectID, WorkflowID: workflowID, CurrentNode: currentNode,
	})
	if execution == nil {
		return nil, false
	}
	return execution, true
}

// HasLiveWorkflowTaskExecution checks the live execution authority for a
// safety-critical Task mutation precondition. Read projections must use the
// stale-tolerant snapshot APIs instead.
func (a *Authority) HasLiveWorkflowTaskExecution(taskID runtimeids.TaskID) (bool, error) {
	if a == nil {
		return false, errors.New("session runtime authority is required")
	}
	if taskID.IsZero() {
		return false, errors.New("workflow task id is required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.workflowTaskExecutionsLocked(taskID)) != 0, nil
}

func (a *Authority) workflowTaskExecutionsLocked(taskID runtimeids.TaskID) []*execution {
	executions := make([]*execution, 0)
	for _, execution := range a.byScope {
		ref, workflowScoped := execution.scope.Workflow()
		if workflowScoped && ref.CurrentNode.TaskID == taskID {
			executions = append(executions, execution)
		}
	}
	return executions
}

// A finalizing Script still owns its exact completion scope. Its Current
// Node is already free for a successor, including a loop to the same Node.
func (e *execution) liveWorkflow() (WorkflowExecutionRef, bool) {
	ref, ok := e.scope.Workflow()
	return ref, ok && e.phase != executionPhaseFinalizing
}

func (a *Authority) workflowExecutionByCurrentNodeLocked(ref WorkflowExecutionRef) *execution {
	for _, item := range a.byScope {
		current, live := item.liveWorkflow()
		if live && current.ProjectID == ref.ProjectID && current.WorkflowID == ref.WorkflowID && current.CurrentNode.Equal(ref.CurrentNode) {
			return item
		}
	}
	return nil
}

func (a *Authority) ExecutionByScope(id runtimeids.ExecutionScopeID) (ExecutionHandle, bool) {
	if a == nil || id.IsZero() {
		return nil, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	execution, ok := a.byScope[id]
	if !ok {
		return nil, false
	}
	return execution, true
}

// WorkflowRetirement returns the completion signal of a canceled execution
// that still owns its scope. Active siblings do not delay Resume.
func (a *Authority) WorkflowRetirement(taskID runtimeids.TaskID, selected *workflow.CurrentNodeReference) <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, execution := range a.workflowTaskExecutionsLocked(taskID) {
		scope, _ := execution.scope.Workflow()
		if execution.ctx.Err() != nil && (selected == nil || scope.CurrentNode.Equal(*selected)) {
			return execution.Done()
		}
	}
	return nil
}

func lockExactExecutions(executions []*execution) {
	sort.Slice(executions, func(i, j int) bool {
		return executions[i].scope.ID().String() < executions[j].scope.ID().String()
	})
	for _, execution := range executions {
		execution.exactMu.Lock()
	}
}

func unlockExactExecutions(executions []*execution) {
	for index := len(executions) - 1; index >= 0; index-- {
		executions[index].exactMu.Unlock()
	}
}

// WithExactExecution holds the selected scope through the operation while
// leaving the Authority available for unrelated work and observation.
func (a *Authority) WithExactExecution(handle ExecutionHandle, operation func() error) error {
	if a == nil {
		return errors.New("session runtime authority is required")
	}
	if operation == nil {
		return errors.New("exact execution operation is required")
	}
	exact, ok := handle.(*execution)
	if !ok || exact == nil || exact.authority != a {
		return errors.New("execution handle does not belong to this authority")
	}
	exact.exactMu.Lock()
	defer exact.exactMu.Unlock()
	a.mu.Lock()
	live := a.byScope[exact.scope.ID()] == exact
	a.mu.Unlock()
	if !live {
		return ErrExecutionNoLongerLive
	}
	return operation()
}

func (a *Authority) CompleteWorkflowExecution(
	ctx context.Context,
	handle ExecutionHandle,
	stepID *runtimeids.StepID,
	operation func() (workflowruntime.CompletionResult, error),
) (workflowruntime.CompletionResult, error) {
	var result workflowruntime.CompletionResult
	err := a.WithExactExecution(handle, func() error {
		exact := handle.(*execution)
		if stepID == nil {
			if exact.scope.Kind() != ExecutionScopeScript || exact.phase != executionPhaseFinalizing {
				return ErrExecutionNoLongerLive
			}
			var err error
			result, err = operation()
			return err
		}
		if exact.scope.Kind() != ExecutionScopeAgent ||
			exact.phase != executionPhaseRunning ||
			exact.resource == nil {
			return ErrExecutionNoLongerLive
		}
		return exact.resource.withEngine(
			ctx,
			func(_ context.Context, engine *runtime.Engine) error {
				var completionErr error
				result, completionErr = engine.ApplyWorkflowAgentCompletion(exact.scope.ID(), *stepID, operation)
				return completionErr
			},
		)
	})
	return result, err
}

func (a *Authority) SessionExecution(sessionID runtimeids.SessionID) (ExecutionHandle, bool) {
	if a == nil || sessionID.IsZero() {
		return nil, false
	}
	a.mu.Lock()
	resource := a.resources[sessionID]
	a.mu.Unlock()
	if resource == nil {
		return nil, false
	}
	return resource.currentExecution()
}

func (a *Authority) ValidateLiveWorkflowAgentExecution(
	handle ExecutionHandle,
	sessionID runtimeids.SessionID,
	currentNode workflow.CurrentNodeReference,
) (ExecutionHandle, error) {
	if handle == nil {
		return nil, errors.New("workflow execution is absent")
	}
	if err := validateWorkflowAgentScope(handle.Scope(), sessionID, currentNode); err != nil {
		return nil, err
	}
	live, exists := a.SessionExecution(sessionID)
	if !exists || live.Scope().ID() != handle.Scope().ID() {
		return nil, ErrExecutionNoLongerLive
	}
	return live, nil
}

func (a *Authority) LiveWorkflowAgentExecution(
	sessionID runtimeids.SessionID,
	currentNode workflow.CurrentNodeReference,
) (ExecutionHandle, error) {
	handle, live := a.SessionExecution(sessionID)
	if !live {
		return nil, ErrSessionWorkflowActivationActive
	}
	if err := validateWorkflowAgentScope(handle.Scope(), sessionID, currentNode); err != nil {
		return nil, err
	}
	return handle, nil
}

func validateWorkflowAgentScope(scope ExecutionScope, sessionID runtimeids.SessionID, currentNode workflow.CurrentNodeReference) error {
	if scope.Kind() != ExecutionScopeAgent {
		return fmt.Errorf(
			"workflow Session %s started non-Agent execution scope %s",
			sessionID,
			scope.ID(),
		)
	}
	resource, hasResource := scope.Resource()
	workflowRef, workflowScoped := scope.Workflow()
	if !hasResource ||
		resource.SessionID() != sessionID ||
		!workflowScoped ||
		!workflowRef.CurrentNode.Equal(currentNode) {
		return fmt.Errorf(
			"workflow Session %s started mismatched execution scope %s",
			sessionID,
			scope.ID(),
		)
	}
	return nil
}

func (a *Authority) StopWorkflowExecutions(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	var executions []*execution
	for _, running := range a.byScope {
		if _, live := running.liveWorkflow(); live {
			executions = append(executions, running)
		}
	}
	a.mu.Unlock()
	for _, running := range executions {
		running.RequestStop()
	}
	var stopErrs []error
	for _, running := range executions {
		if err := running.Stop(ctx); err != nil {
			stopErrs = append(stopErrs, fmt.Errorf("stop workflow execution scope %s: %w", running.Scope().ID(), err))
		}
	}
	return errors.Join(stopErrs...)
}

func (a *Authority) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	a.closed = true
	if a.options.Leases != nil {
		defer a.options.Leases.Close()
	}
	lifecycleCancel := a.lifecycleCancel
	executions := make([]ExecutionHandle, 0, len(a.byScope))
	for _, running := range a.byScope {
		executions = append(executions, running)
	}
	resources := make([]*agentResource, 0, len(a.resources))
	for _, resource := range a.resources {
		resources = append(resources, resource)
	}
	a.mu.Unlock()
	if lifecycleCancel != nil {
		lifecycleCancel()
	}

	var closeErrs []error
	for _, running := range executions {
		if err := running.Stop(ctx); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("stop execution scope %s: %w", running.Scope().ID(), err))
		}
	}
	for _, running := range executions {
		if err := running.Close(ctx); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf("join execution scope %s: %w", running.Scope().ID(), err))
		}
	}
	a.lifecycleWG.Wait()
	for _, resource := range resources {
		if err := resource.closeResource(ctx); err != nil {
			closeErrs = append(closeErrs, fmt.Errorf(
				"close agent resource %s generation %d: %w",
				resource.ref.SessionID(),
				resource.ref.Generation(),
				err,
			))
		}
	}
	return errors.Join(closeErrs...)
}
