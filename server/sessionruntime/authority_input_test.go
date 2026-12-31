package sessionruntime

import (
	"context"
	"core/internal/testharness/idfixture"

	"errors"
	"sync"
	"testing"
	"time"

	"core/server/agentruntime"
	"core/server/llm"
	"core/server/workflow"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/textutil"
)

type preparedWorkflowSession struct {
	node   *workflow.CurrentNode
	live   ExecutionHandle
	ensure func(context.Context, runtimeids.SessionID) (ExecutionHandle, error)
	admit  func(context.Context, func(context.Context) error) error
}

func TestTurnReturnsIndependentCancellation(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	openLifecycleRuntime(t, fixture.authority, id, &plan)
	canceled := false
	err := fixture.authority.RunCurrentTurn(t.Context(), mustOpenSessionDescriptor(t, id),
		func(commit func() (bool, error)) (bool, error) { return commit() },
		func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error {
			if canceled {
				return errors.New("replayed canceled input")
			}
			canceled = true
			return context.Canceled
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestInputStoppedBeforeCommitStartsFreshExecution(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	openLifecycleRuntime(t, fixture.authority, id, &plan)
	var stopped, committed ExecutionHandle
	err := fixture.authority.RunCurrentTurn(t.Context(), mustOpenSessionDescriptor(t, id),
		func(commit func() (bool, error)) (bool, error) {
			if stopped == nil {
				stopped, _ = fixture.authority.SessionExecution(id)
				stopped.RequestStop()
			}
			return commit()
		}, func(_ context.Context, _ *runtime.Engine, accept runtime.CommandAcceptance) error {
			_, err := accept(func() (bool, error) {
				committed, _ = fixture.authority.SessionExecution(id)
				return true, nil
			})
			return err
		})
	if err != nil || committed == nil || committed.Scope().ID() == stopped.Scope().ID() {
		t.Fatalf("input committed to stopped execution or failed: %v", err)
	}
}

func (s preparedWorkflowSession) ResolveSessionWorkflow(context.Context, runtimeids.SessionID) (*workflow.CurrentNodeReference, error) {
	if s.node == nil {
		return nil, nil
	}
	return &s.node.Reference, nil
}

func (s preparedWorkflowSession) AdmitOrdinarySteer(ctx context.Context, _ runtimeids.SessionID, admit func(context.Context) error) error {
	if s.admit != nil {
		return s.admit(ctx, admit)
	}
	if s.node != nil {
		return serverapi.ErrWorkflowSteerScopeClosed
	}
	return admit(ctx)
}

func TestContinuationDeadlineWhileTurnIsLocked(t *testing.T) {
	f := newSessionRuntimeFixture(t)
	a := f.authority
	id := lifecycleSessionID(t, f)
	plan := authorityTestRuntimePlan(t, f, &sessionRuntimeTestLLMClient{})
	openLifecycleRuntime(t, a, id, &plan)
	a.mu.Lock()
	resource := a.resources[id]
	a.mu.Unlock()
	resource.turnMu.Lock()
	defer resource.turnMu.Unlock()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{admit: func(ctx context.Context, admit func(context.Context) error) error {
		err := admit(ctx)
		cancel(context.DeadlineExceeded)
		return err
	}})
	done := make(chan error, 1)
	go func() {
		_, _, err := a.AcceptContinuation(ctx, ContinuationInput{Session: id, Idle: true, Resource: &resource.ref,
			Message: continuationTestMessage("expired input"),
		})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("continuation waiting for turn = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("continuation waited for turn release after deadline")
	}
}

func TestOrdinaryContinuationYieldsWorkflowCutoverDuringSessionContention(t *testing.T) {
	for _, lockName := range []string{"session", "turn"} {
		t.Run(lockName, func(t *testing.T) {
			f := newSessionRuntimeFixture(t)
			a := f.authority
			id := lifecycleSessionID(t, f)
			plan := authorityTestRuntimePlan(t, f, &sessionRuntimeTestLLMClient{})
			openLifecycleRuntime(t, a, id, &plan)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			lane := make(chan struct{}, 1)
			lane <- struct{}{}
			selected := false
			attempted := make(chan struct{}, 1)
			a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{admit: func(ctx context.Context, admit func(context.Context) error) error {
				select {
				case <-lane:
				case <-ctx.Done():
					return context.Cause(ctx)
				}
				defer func() { lane <- struct{}{} }()
				if selected {
					return serverapi.ErrWorkflowSteerScopeClosed
				}
				select {
				case attempted <- struct{}{}:
				default:
				}
				return admit(ctx)
			}})
			var release func()
			resource, err := a.PrepareIdleContinuation(ctx, id, AgentExecutionRequest{Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{}})
			if err != nil || resource == nil {
				t.Fatalf("prepare idle candidate: %v, %v", resource, err)
			}
			if lockName == "session" {
				release, err = a.admitSession(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				a.mu.Lock()
				prepared := a.resources[id]
				a.mu.Unlock()
				prepared.turnMu.Lock()
				release = prepared.turnMu.Unlock
			}
			continuation := make(chan error, 1)
			go func() {
				_, _, err := a.AcceptContinuation(ctx, ContinuationInput{Session: id, Idle: true, Resource: resource,
					Message: continuationTestMessage("stale ordinary input"),
				})
				continuation <- err
			}()
			select {
			case <-attempted:
			case <-ctx.Done():
				t.Fatal("continuation did not attempt admission")
			}
			release = sync.OnceFunc(release)
			defer release()
			select {
			case <-lane:
			case <-ctx.Done():
				t.Fatal("Workflow cutover waited for Session admission")
			}
			selected = true
			lane <- struct{}{}
			release()
			select {
			case err := <-continuation:
				if !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
					t.Fatalf("ordinary send after cutover: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("stale continuation did not reject")
			}
		})
	}
}

func (s preparedWorkflowSession) EnsureSessionExecution(ctx context.Context, id runtimeids.SessionID) (WorkflowSessionExecution, error) {
	handle, err := s.ensure(ctx, id)
	return WorkflowSessionExecution{Handle: handle}, err
}

func (s preparedWorkflowSession) SelectWorkflowSteer(context.Context, runtimeids.SessionID) (*WorkflowSteerSelection, error) {
	if s.node == nil {
		return nil, nil
	}
	return &WorkflowSteerSelection{Reference: s.node.Reference, Live: s.live}, nil
}

func (s preparedWorkflowSession) EnsureSelectedSessionExecution(ctx context.Context, id runtimeids.SessionID, _ workflow.CurrentNodeReference) (WorkflowSessionExecution, error) {
	return s.EnsureSessionExecution(ctx, id)
}

func TestAgentInputResolvesOwnershipAgainAfterPreparedExecutionRetires(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	id := lifecycleSessionID(t, fixture)
	client := &sessionRuntimeTestLLMClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}}}
	plan := authorityTestRuntimePlan(t, fixture, client)
	openLifecycleRuntime(t, fixture.authority, id, &plan)
	reference := workflowExecutionRefForTest(t, idfixture.TaskID("prepared-task"), "prepared-node", nil)
	descriptor := mustOpenSessionDescriptor(t, id)
	request := AgentExecutionRequest{
		Descriptor: descriptor, Resource: CurrentAgentResource{},
		Workflow: &WorkflowAgentExecution{Reference: reference},
		Runner:   func(context.Context, ExecutionScope, AgentRuntimeBridge) error { return nil },
	}
	retired, err := fixture.authority.StartAgentExecution(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err := retired.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	prepared := retired
	var replacement ExecutionHandle
	request.Runner = func(ctx context.Context, _ ExecutionScope, _ AgentRuntimeBridge) error {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	fixture.authority.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{
		node: &workflow.CurrentNode{Reference: reference.CurrentNode},
		ensure: func(ctx context.Context, selected runtimeids.SessionID) (ExecutionHandle, error) {
			if selected != id {
				t.Fatalf("resolved Session = %s, want %s", selected, id)
			}
			if prepared != nil {
				result := prepared
				prepared = nil
				return result, nil
			}
			var err error
			replacement, err = fixture.authority.StartAgentExecution(ctx, request)
			return replacement, err
		},
	})
	inputID := runtimeids.NewQueueItemID().String()
	admitted, err := fixture.authority.SubmitAgentInput(t.Context(), descriptor, runtimeinput.PendingWorkLaneSteer, runtime.QueuedUserInput{
		ID: inputID, ExecutionText: "continue", CanonicalPresentation: "continue",
	}, func(commit func() (bool, error)) (bool, error) { return commit() })
	if err != nil || admitted.ID != inputID {
		t.Fatalf("input admission = %+v, %v", admitted, err)
	}
	current, active := fixture.authority.SessionExecution(id)
	if !active || replacement == nil || current.Scope().ID() != replacement.Scope().ID() {
		t.Fatal("input did not join the freshly resolved Workflow execution")
	}
	owner, scoped := current.Scope().Workflow()
	if !scoped || !owner.CurrentNode.Equal(reference.CurrentNode) || current.Scope().ID() == retired.Scope().ID() {
		t.Fatal("input used the retired scope or an ordinary execution")
	}
}

func TestWorkflowSteerDoesNotFollowSuccessorInSameSession(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	a := fixture.authority
	id := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	resource := openLifecycleRuntime(t, a, id, &plan)
	taskID := idfixture.TaskID("steer-task")
	original := workflowExecutionRefForTest(t, taskID, "original-node", nil)
	successor := workflowExecutionRefForTest(t, taskID, "successor-node", nil)
	descriptor := mustOpenSessionDescriptor(t, id)
	start := func(reference WorkflowExecutionRef) ExecutionHandle {
		t.Helper()
		handle, err := a.StartAgentExecution(t.Context(), AgentExecutionRequest{
			Descriptor: descriptor, Resource: CurrentAgentResource{},
			Workflow: &WorkflowAgentExecution{Reference: reference},
			Runner: func(ctx context.Context, _ ExecutionScope, _ AgentRuntimeBridge) error {
				<-ctx.Done()
				return context.Cause(ctx)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = handle.Stop(context.Background()) })
		return handle
	}
	first := start(original)
	a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{node: &workflow.CurrentNode{Reference: original.CurrentNode}, live: first})
	selection, err := a.SelectWorkflowSteer(t.Context(), id)
	if err != nil || selection == nil {
		t.Fatalf("select Workflow Execution: %v, %v", selection, err)
	}
	prepared, err := a.PrepareSelectedWorkflowSteer(t.Context(), id, AgentLiveSteer, *selection)
	if err != nil || prepared == nil || prepared.WorkflowExecution().Handle != first {
		t.Fatalf("selected original Workflow execution: %v", err)
	}
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := start(successor)
	nextResource, _ := next.Scope().Resource()
	if nextResource != resource {
		t.Fatal("successor did not reuse the original Runtime")
	}
	handle, changed, err := a.AcceptContinuation(t.Context(), ContinuationInput{Session: id, Workflow: prepared, Resource: &resource,
		Message: continuationTestMessage("stale input"),
	})
	if handle != nil || changed || !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
		t.Fatalf("closed-scope steer = %v, %t, %v", handle, changed, err)
	}
}

func TestOrdinarySteerRejectsNewWorkflowBindingBeforePublication(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	a := fixture.authority
	id := lifecycleSessionID(t, fixture)
	plan := authorityTestRuntimePlan(t, fixture, &sessionRuntimeTestLLMClient{})
	openLifecycleRuntime(t, a, id, &plan)
	a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{})
	target, err := a.SelectWorkflowSteer(t.Context(), id)
	if target != nil || err != nil {
		t.Fatalf("ordinary candidate selection = %v, %v", target, err)
	}
	reference := workflowExecutionRefForTest(t, idfixture.TaskID("steer-task"), "successor", nil).CurrentNode
	a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{
		node: &workflow.CurrentNode{Reference: reference, Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingAdmitted}},
	})
	resource, err := a.PrepareIdleContinuation(t.Context(), id, AgentExecutionRequest{
		Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
	})
	if err != nil || resource == nil {
		t.Fatalf("prepare idle candidate: %v, %v", resource, err)
	}
	handle, changed, err := a.AcceptContinuation(t.Context(), ContinuationInput{Session: id, Idle: true, Resource: resource,
		Message: continuationTestMessage("stale ordinary input")})
	if handle != nil || changed || !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
		t.Fatalf("ordinary admission after Workflow binding = %v, %t, %v", handle, changed, err)
	}
	if _, live := a.SessionExecution(id); live {
		t.Fatal("ordinary execution started in the bound Workflow Session")
	}
}
