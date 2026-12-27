package sessionruntime

import (
	"context"
	"errors"
	"testing"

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
	ensure func(context.Context, runtimeids.SessionID) (ExecutionHandle, error)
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

func (s preparedWorkflowSession) ResolveSessionWorkflow(context.Context, runtimeids.SessionID) (*workflow.CurrentNode, error) {
	return s.node, nil
}

func (s preparedWorkflowSession) AdmitOrdinarySteer(ctx context.Context, _ runtimeids.SessionID, admit func(context.Context) error) error {
	if s.node != nil {
		return serverapi.ErrWorkflowSteerScopeClosed
	}
	return admit(ctx)
}

func (s preparedWorkflowSession) EnsureSessionExecution(ctx context.Context, id runtimeids.SessionID) (WorkflowSessionExecution, error) {
	handle, err := s.ensure(ctx, id)
	return WorkflowSessionExecution{Handle: handle}, err
}

func (s preparedWorkflowSession) SessionWorkflowNeedsResume(context.Context, runtimeids.SessionID, workflow.CurrentNodeReference) (bool, error) {
	return false, nil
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
	reference := workflowExecutionRefForTest(t, "prepared-task", "prepared-node", nil)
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
	original := workflowExecutionRefForTest(t, "steer-task", "original-node", nil)
	successor := workflowExecutionRefForTest(t, "steer-task", "successor-node", nil)
	// Durable selection already advanced while the original execution still owns its Session.
	a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{})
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
	prepared, err := a.PrepareWorkflowSteer(t.Context(), id, AgentLiveSteer)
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
	handle, changed, err := a.ContinueAgentExecution(t.Context(), WorkflowContinuation{
		Target: prepared,
		Join: func(context.Context, *runtime.Engine, runtime.CommandAcceptance) error {
			t.Fatal("steer reached the successor")
			return nil
		},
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
	target, err := a.PrepareWorkflowSteer(t.Context(), id, AgentLiveSteer)
	if target != nil || err != nil {
		t.Fatalf("ordinary candidate selection = %v, %v", target, err)
	}
	reference := workflowExecutionRefForTest(t, "steer-task", "successor", nil).CurrentNode
	a.SetWorkflowSessionExecutionOwner(preparedWorkflowSession{
		node: &workflow.CurrentNode{Reference: reference, Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingAdmitted}},
	})
	handle, changed, err := a.ContinueAgentExecution(t.Context(), IdleSteerContinuation{IdleContinuation: IdleContinuation{
		Request: AgentExecutionRequest{
			Descriptor: mustOpenSessionDescriptor(t, id), Resource: CurrentAgentResource{},
			Runner: func(ctx context.Context, _ ExecutionScope, _ AgentRuntimeBridge) error {
				<-ctx.Done()
				return context.Cause(ctx)
			},
		},
	}, Accept: func(context.Context, ExecutionHandle) error {
		t.Fatal("ordinary execution accepted input after Workflow took ownership")
		return nil
	}})
	if handle != nil || changed || !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
		t.Fatalf("ordinary admission after Workflow binding = %v, %t, %v", handle, changed, err)
	}
	if _, live := a.SessionExecution(id); live {
		t.Fatal("ordinary execution started in the bound Workflow Session")
	}
}
