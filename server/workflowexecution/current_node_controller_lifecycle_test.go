package workflowexecution

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func TestEnsureTaskQuiescentRejectsPublishedExactExecution(t *testing.T) {
	t.Run("Agent", func(t *testing.T) {
		fixture := newCurrentNodeQuestionFixture(t)
		reference := currentNodeReferenceForControllerTest(t, "task-live-agent", "node-agent")
		handle, _, _ := fixture.startAgentExecution(
			t,
			reference,
			func(ctx context.Context, _ sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
				<-ctx.Done()
				return context.Cause(ctx)
			},
		)
		t.Cleanup(func() {
			handle.RequestStop()
			if err := handle.Close(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("close live Agent execution: %v", err)
			}
		})
		waitForRunningCurrentNode(t, fixture.authority, reference)

		if err := fixture.controller.EnsureTaskQuiescent(reference.TaskID); !errors.Is(err, ErrTaskExecutionNotQuiescent) {
			t.Fatalf("EnsureTaskQuiescent error = %v, want %v", err, ErrTaskExecutionNotQuiescent)
		}
	})

	t.Run("Script", func(t *testing.T) {
		shellPath, err := exec.LookPath("sh")
		if err != nil {
			t.Skipf("sh executable unavailable: %v", err)
		}
		fixture := newCurrentNodeQuestionFixture(t)
		reference := currentNodeReferenceForControllerTest(t, "task-live-script", "node-script")
		handle := startLiveTestWorkflowScript(t, fixture.controller, fixture.authority, reference, sessionruntime.DetachedScriptExecutionRequest{
			Command: sessionruntime.ScriptCommand{
				Path: shellPath,
				Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 1; done"},
			},
		})
		t.Cleanup(func() {
			handle.RequestStop()
			if err := handle.Close(context.Background()); err != nil {
				t.Errorf("close live Script execution: %v", err)
			}
		})
		waitForRunningCurrentNode(t, fixture.authority, reference)

		if err := fixture.controller.EnsureTaskQuiescent(reference.TaskID); !errors.Is(err, ErrTaskExecutionNotQuiescent) {
			t.Fatalf("EnsureTaskQuiescent error = %v, want %v", err, ErrTaskExecutionNotQuiescent)
		}
	})

	t.Run("finalizing Script", func(t *testing.T) {
		shellPath, err := exec.LookPath("sh")
		if err != nil {
			t.Skipf("sh executable unavailable: %v", err)
		}
		fixture := newCurrentNodeQuestionFixture(t)
		reference := currentNodeReferenceForControllerTest(t, "task-finalizing-script", "node-script")
		finalizeEntered := make(chan struct{})
		releaseFinalize := make(chan struct{})
		handle := startLiveTestWorkflowScript(t, fixture.controller, fixture.authority, reference, sessionruntime.DetachedScriptExecutionRequest{
			Command: sessionruntime.ScriptCommand{Path: shellPath, Args: []string{"-c", "exit 0"}},
			Finalize: func(context.Context, sessionruntime.ExecutionScope, sessionruntime.ScriptResult, error) error {
				close(finalizeEntered)
				<-releaseFinalize
				return nil
			},
		})
		t.Cleanup(func() {
			close(releaseFinalize)
			if err := handle.Close(context.Background()); err != nil {
				t.Errorf("close finalizing Script execution: %v", err)
			}
		})
		select {
		case <-finalizeEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("Script execution did not enter finalization")
		}

		if err := fixture.controller.EnsureTaskQuiescent(reference.TaskID); !errors.Is(err, ErrTaskExecutionNotQuiescent) {
			t.Fatalf("EnsureTaskQuiescent error = %v, want %v", err, ErrTaskExecutionNotQuiescent)
		}
	})
}

func TestResumePreflightLeavesLiveTaskAdmissionUntouched(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-resume-live", "node-implementation")
	release := make(chan struct{})
	handle, sessionID := fixture.startQuestionExecution(
		t,
		reference,
		func(context.Context, sessionruntime.ExecutionScope, sessionruntime.AgentRuntimeBridge) error {
			<-release
			return nil
		},
	)
	t.Cleanup(func() {
		close(release)
		if err := handle.Close(context.Background()); err != nil {
			t.Errorf("close live execution: %v", err)
		}
	})
	fixture.store.currentNodes = []workflow.CurrentNode{{
		Reference:  reference,
		SessionID:  &sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingAdmitted},
	}}
	preflight, err := fixture.controller.PreflightTaskResume(context.Background(), reference.TaskID)
	if err != nil {
		t.Fatalf("PreflightTaskResume: %v", err)
	}
	if preflight.Outcome != TaskResumePreflightNoOp {
		t.Fatalf("resume preflight = %+v, want no-op for live task", preflight)
	}
	if fixture.store.currentNodes[0].Scheduling.State != workflow.CurrentNodeSchedulingAdmitted {
		t.Fatalf("live task node = %+v, want unchanged admission", fixture.store.currentNodes[0])
	}
}

func TestResumeTaskPreservesMatchingActiveSessionExecution(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-resume-active-session", "node-implementation")
	release := make(chan struct{})
	handle, sessionID := fixture.startQuestionExecution(
		t,
		reference,
		func(context.Context, sessionruntime.ExecutionScope, sessionruntime.AgentRuntimeBridge) error {
			<-release
			return nil
		},
	)
	t.Cleanup(func() {
		close(release)
		if err := handle.Close(context.Background()); err != nil {
			t.Errorf("close active retained Session execution: %v", err)
		}
	})
	fixture.store.interrupted = []workflow.CurrentNode{{
		Reference:  reference,
		SessionID:  &sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingInterrupted},
	}}

	resumed, err := fixture.controller.ResumeTask(context.Background(), reference.TaskID, nil)
	if err != nil {
		t.Fatalf("resume matching live execution: %v", err)
	}
	if resumed.Outcome != TaskResumeNoOp {
		t.Fatalf("resume outcome = %s, want no-op", resumed.Outcome)
	}
	if current, live := fixture.authority.SessionExecution(sessionID); !live || current.Scope().ID() != handle.Scope().ID() {
		t.Fatal("Resume replaced the matching live execution")
	}
}

type retainedSessionReactivationPublicationRunner struct {
	authority *sessionruntime.Authority
	sessionID runtimeids.SessionID
}

func (r retainedSessionReactivationPublicationRunner) PrepareCurrentNode(_ context.Context, input workflowstore.CurrentNodeStartContext, _ workflowruntime.TaskPromptDelivery) (CurrentNodePreparation, error) {
	reference := input.CurrentNode.Reference
	descriptor, err := session.NewOpenSessionDescriptor(r.sessionID)
	if err != nil {
		return CurrentNodePreparation{}, err
	}
	start := func(ctx context.Context, _ workflowruntime.TaskPromptDelivery, onRetire func(), controller workflowruntime.Controller) (sessionruntime.ExecutionHandle, error) {
		return r.authority.StartAgentExecution(ctx, sessionruntime.AgentExecutionRequest{
			Descriptor: descriptor,
			Workflow: &sessionruntime.WorkflowAgentExecution{
				Reference: sessionruntime.WorkflowExecutionRef{
					ProjectID:   "project-test",
					WorkflowID:  currentNodeControllerTestWorkflowID,
					CurrentNode: reference,
				},
				Config: &workflowruntime.CurrentNodeExecutionConfig{
					Contract:       workflowruntime.CompletionContract{Transitions: []workflowruntime.CompletionTransition{{ID: "next"}}},
					CompletionMode: workflowruntime.CompletionModeTool,
					Controller:     controller,
					Instructions: workflowruntime.TaskInstructions{
						WorkflowID:  currentNodeControllerTestWorkflowID,
						CurrentNode: reference,
					},
				},
				OnRetire: onRetire,
			},
			Resource: sessionruntime.CurrentAgentResource{},
			Runner: func(ctx context.Context, _ sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
				<-ctx.Done()
				return context.Cause(ctx)
			},
		})
	}
	planned := &workflowstore.PlannedCurrentNodeSession{CurrentNode: reference, SessionID: r.sessionID}
	return NewAgentPreparation(planned, func(context.Context) (AgentStart, error) { return start, nil }), nil
}

func (retainedSessionReactivationPublicationRunner) PrepareScriptPublication(
	context.Context,
	workflow.CurrentNodeReference,
	workflowruntime.Controller,
) (CurrentNodeScriptPublication, error) {
	return nil, nil
}

func TestWorkflowSteerAdmissionDuringApprovalCutover(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	task := queue.tasks[0]
	reference := task.reference(t, 0)
	store := queue.store()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	assignment := testsetup.NewStartBarrier()
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(workflow.CurrentNodeReference) (bool, error) {
		err := assignment.ArriveAndWait(t.Context())
		return err == nil, err
	}}
	admissionFailure := errors.New("blocked current node setup released")
	runner := &blockingCurrentNodeRunner{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		cause:   admissionFailure,
	}
	mutations := NewTaskMutationCoordinator()
	controller := newCurrentNodeControllerWithConfigForTest(t, store, runner, authority, mutations, CurrentNodeControllerConfig{AgentConcurrency: 1})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(runner.release) }) }
	t.Cleanup(func() {
		assignment.Unblock()
		release()
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	def, record, err := store.GetDefinition(ctx, task.task.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	graph := workflowstore.NewWorkflowGraphSaveRequest(def, record.Version)
	for i := range graph.Edges {
		if graph.Edges[i].TargetNodeID == reference.NodeID {
			graph.Edges[i].ContextMode = workflow.ContextModeContinueSession
		}
	}
	if saved, err := store.SaveWorkflowGraph(ctx, graph); err != nil || !saved.Saved {
		t.Fatalf("save retained Session transition: %+v, %v", saved, err)
	}
	approval, err := queue.pendingApproval(ctx, controller, reference.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	source, err := store.ListCurrentNodes(ctx, reference.TaskID)
	if err != nil || len(source) != 1 || source[0].SessionID == nil {
		t.Fatalf("pending Approval source: %+v, %v", source, err)
	}
	id := *source[0].SessionID

	acceptance := testsetup.NewStartBarrier()
	defer acceptance.Unblock()
	ordinary := testsetup.Start(func() (struct{}, error) {
		return struct{}{}, controller.AdmitOrdinarySteer(ctx, id, acceptance.ArriveAndWait)
	})
	select {
	case <-acceptance.Entered():
	case <-ctx.Done():
		t.Fatal("pending Approval source did not admit ordinary conversation")
	}
	competing, stopCompeting := context.WithCancel(ctx)
	stopCompeting()
	if err := mutations.Run(competing, reference.TaskID, func(context.Context) error {
		return errors.New("Task mutation entered during ordinary acceptance")
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("competing Task mutation during ordinary acceptance: %v", err)
	}
	acceptance.Unblock()
	if result := <-ordinary; result.Err != nil {
		t.Fatalf("ordinary conversation at pending Approval: %v", result.Err)
	}

	approved := testsetup.Start(func() (workflowstore.PendingApprovalApplyResult, error) {
		return controller.ApplyPendingApproval(ctx, approval.ID)
	})
	select {
	case <-assignment.Entered():
	case <-ctx.Done():
		t.Fatal("Approval assignment did not begin")
	}
	nodes, err := store.Store.ListCurrentNodes(ctx, reference.TaskID)
	if err != nil || len(nodes) != 1 || nodes[0].SessionID == nil || *nodes[0].SessionID != id || !nodes[0].Reference.Equal(reference) {
		t.Fatalf("committed target Session: %+v, %v", nodes, err)
	}
	resumed, err := controller.ResumeTask(ctx, reference.TaskID, nil)
	if err != nil || resumed.Outcome != TaskResumeNoOp {
		t.Fatalf("Resume during Approval assignment = %+v, %v", resumed, err)
	}
	if err := controller.AdmitOrdinarySteer(ctx, id, func(context.Context) error {
		t.Fatal("ordinary Steer reached the committed Approval target")
		return nil
	}); !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
		t.Fatalf("ordinary admission after Approval = %v", err)
	}
	assignment.Unblock()
	select {
	case result := <-approved:
		if result.Err != nil {
			t.Fatalf("approve retained Session admission: %v", result.Err)
		}
	case <-ctx.Done():
		t.Fatal("Approval did not complete")
	}
	select {
	case <-runner.entered:
	case <-ctx.Done():
		t.Fatal("explicit admission did not begin")
	}
	if err := controller.EnsureTaskQuiescent(reference.TaskID); !errors.Is(err, ErrTaskExecutionNotQuiescent) {
		t.Fatalf("Task quiescence before scope publication = %v, want busy", err)
	}
	if err := controller.Interrupt(context.Background(), InterruptSelector{TaskID: reference.TaskID}); !errors.Is(err, ErrNoInterruptibleExecution) {
		t.Fatalf("Task Interrupt before scope publication = %v, want no live execution", err)
	}
	finished := make(chan error, 1)
	go func() {
		_, err := controller.EnsureSessionExecution(ctx, id)
		finished <- err
	}()
	release()
	select {
	case err := <-finished:
		if !errors.Is(err, admissionFailure) {
			t.Fatalf("EnsureSessionExecution error = %v, want admission failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("selected Session did not finish joining admission")
	}
}

func TestEnsureSessionExecutionReturnsAlreadyPublishedWorkflowExecution(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(
		t,
		"task-reactivate-published-resume",
		"node-reactivate-published-resume",
	)
	release := make(chan struct{})
	handle, sessionID := fixture.startQuestionExecution(
		t,
		reference,
		func(context.Context, sessionruntime.ExecutionScope, sessionruntime.AgentRuntimeBridge) error {
			<-release
			return nil
		},
	)
	t.Cleanup(func() {
		close(release)
		if err := handle.Close(context.Background()); err != nil {
			t.Errorf("close published Workflow execution: %v", err)
		}
	})
	taskID := reference.TaskID
	fixture.store.mu.Lock()
	fixture.store.sessionTaskID = &taskID
	fixture.store.sessionAssociation = &workflowstore.TaskSessionAssociation{
		SessionID:   sessionID,
		CurrentNode: reference,
	}
	fixture.store.currentNodes = []workflow.CurrentNode{{
		Reference:  reference,
		SessionID:  &sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingAdmitted},
	}}
	fixture.store.mu.Unlock()

	reactivated, err := fixture.controller.EnsureSessionExecution(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("EnsureSessionExecution: %v", err)
	}
	if reactivated.Handle != handle || reactivated.Resumed {
		t.Fatalf("reactivated execution = %v, want already-published handle %v", reactivated, handle)
	}
	workflowRef, workflowScoped := handle.Scope().Workflow()
	if !workflowScoped || !workflowRef.CurrentNode.Equal(reference) {
		t.Fatalf("published execution scope = %+v, want Workflow Current Node %v", handle.Scope(), reference)
	}
}

func TestEnsureSessionExecutionRejectsLiveExecutionForAnotherCurrentNode(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	expected := currentNodeReferenceForControllerTest(t, "task-binding-mismatch", "expected")
	other := currentNodeReferenceForControllerTest(t, string(expected.TaskID), "other")
	handle, sessionID := fixture.startQuestionExecution(t, other,
		func(ctx context.Context, _ sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
			<-ctx.Done()
			return context.Cause(ctx)
		})
	t.Cleanup(func() {
		handle.RequestStop()
		if err := handle.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	fixture.store.mu.Lock()
	fixture.store.sessionTaskID = &expected.TaskID
	fixture.store.sessionAssociation = &workflowstore.TaskSessionAssociation{
		SessionID: sessionID, CurrentNode: expected,
	}
	fixture.store.currentNodes = []workflow.CurrentNode{{
		Reference: expected, SessionID: &sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{State: workflow.CurrentNodeSchedulingAdmitted},
	}}
	fixture.store.mu.Unlock()
	if _, err := fixture.controller.EnsureSessionExecution(t.Context(), sessionID); err == nil {
		t.Fatal("accepted a live execution owned by a different Current Node")
	}
	if _, err := fixture.controller.ResumeTask(t.Context(), expected.TaskID, nil); err == nil {
		t.Fatal("Resume accepted a live execution owned by a different Current Node")
	}
	current, live := fixture.authority.SessionExecution(sessionID)
	if !live || current.Scope().ID() != handle.Scope().ID() {
		t.Fatal("ownership rejection stopped or replaced the live execution")
	}
	owner, _ := current.Scope().Workflow()
	if !owner.CurrentNode.Equal(other) {
		t.Fatal("ownership rejection relabeled the live execution")
	}
}

func TestObserveWorkflowTaskExecutionsIgnoresLatchedWorkerFailure(t *testing.T) {
	cause := errors.New("automatic assignment failed")
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller := &CurrentNodeController{
		authority: authority,
		workerErr: cause,
	}
	t.Cleanup(func() {
		_ = authority.Close(context.Background())
	})
	taskID := workflow.TaskID("task-status-read")

	observation, err := controller.ObserveWorkflowTaskExecutions([]workflow.TaskID{taskID})
	if err != nil {
		t.Fatalf("ObserveWorkflowTaskExecutions: %v", err)
	}
	if !observation.Quiescence[taskID] {
		t.Fatalf("task quiescence = %+v, want quiescent observation", observation.Quiescence)
	}
}

func TestCurrentNodeControllerAgentCompletionRequiresMatchingActiveProvenance(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(workflowruntime.AgentCompletionProvenance) workflowruntime.AgentCompletionProvenance
		wantOK bool
	}{
		{name: "matching", mutate: func(value workflowruntime.AgentCompletionProvenance) workflowruntime.AgentCompletionProvenance {
			return value
		}, wantOK: true},
		{name: "stale scope", mutate: func(value workflowruntime.AgentCompletionProvenance) workflowruntime.AgentCompletionProvenance {
			value.ScopeID = runtimeids.NewExecutionScopeID()
			return value
		}},
		{name: "stale step", mutate: func(value workflowruntime.AgentCompletionProvenance) workflowruntime.AgentCompletionProvenance {
			value.StepID = mustAgentCompletionStepID(t, "22222222-2222-4222-8222-222222222222")
			return value
		}},
		{name: "duplicate", mutate: func(value workflowruntime.AgentCompletionProvenance) workflowruntime.AgentCompletionProvenance {
			return value
		}, wantOK: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCurrentNodeQuestionFixture(t)
			task := controllerTaskFixtureInStore(t, fixture.metadata, fixture.cfg.WorkspaceRoot, 1)
			def, record, err := task.store.GetDefinition(t.Context(), task.task.WorkflowID)
			if err != nil {
				t.Fatal(err)
			}
			graph := workflowstore.NewWorkflowGraphSaveRequest(def, record.Version)
			for index := range graph.TransitionGroups {
				if graph.TransitionGroups[index].SourceNodeID == task.branches[0] {
					graph.TransitionGroups[index].TransitionID = "next"
				}
			}
			if saved, err := task.store.SaveWorkflowGraph(t.Context(), graph); err != nil || !saved.Saved {
				t.Fatalf("save completion graph: %+v, %v", saved.ValidationResults[workflow.ValidationContextDraft].Errors, err)
			}
			current := task.moveBranches(t, task.branchPlan(t))[0]
			source := current.Reference
			fixture.store.Store = task.store
			fixture.store.queueFixture = &controllerQueueFixture{tasks: []controllerTaskFixture{task}}
			if _, err := session.MaterializeCommittedCreation(t.Context(), task.creations[*current.SessionID], fixture.metadata.AuthoritativeSessionStoreOptions()...); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			start := make(chan struct{})
			completionResult := make(chan error, 1)
			var releaseOnce sync.Once
			var generateOnce sync.Once
			var (
				scopeID   runtimeids.ExecutionScopeID
				sessionID runtimeids.SessionID
				bridge    sessionruntime.AgentRuntimeBridge
			)
			client := callbackCurrentNodeLLMClient{generate: func(context.Context, llm.Request) (llm.Response, error) {
				firstGenerate := false
				generateOnce.Do(func() { firstGenerate = true })
				if !firstGenerate {
					return llm.Response{}, context.Canceled
				}
				var active *runtime.RunSnapshot
				if err := bridge.WithEngine(context.Background(), func(_ context.Context, engine *runtime.Engine) error {
					active = engine.ActiveRun()
					return nil
				}); err != nil {
					releaseOnce.Do(func() { close(release) })
					return llm.Response{}, err
				}
				if active == nil {
					releaseOnce.Do(func() { close(release) })
					return llm.Response{}, errors.New("Agent completion test has no active Run")
				}
				provenance := test.mutate(workflowruntime.AgentCompletionProvenance{
					ScopeID: scopeID,
					StepID:  mustAgentCompletionStepID(t, active.StepID),
				})
				_, err := fixture.controller.CompleteAgentCurrentNode(context.Background(), workflowruntime.AgentCompletionRequest{
					Provenance:   provenance,
					SessionID:    sessionID,
					TransitionID: "next",
				})
				if test.name == "duplicate" && err == nil {
					_, err = fixture.controller.CompleteAgentCurrentNode(context.Background(), workflowruntime.AgentCompletionRequest{
						Provenance:   provenance,
						SessionID:    sessionID,
						TransitionID: "next",
					})
					if err == nil {
						err = errors.New("duplicate Agent completion unexpectedly succeeded")
					}
				}
				select {
				case completionResult <- err:
				default:
				}
				releaseOnce.Do(func() { close(release) })
				if err != nil && test.name != "duplicate" {
					return llm.Response{}, context.Canceled
				}
				return llm.Response{}, nil
			}}
			handle, assignedSessionID, _ := fixture.startAgentExecutionForSession(
				t,
				source,
				*current.SessionID,
				client,
				func(ctx context.Context, scope sessionruntime.ExecutionScope, runtimeBridge sessionruntime.AgentRuntimeBridge) error {
					<-start
					scopeID = scope.ID()
					bridge = runtimeBridge
					err := bridge.WithEngine(ctx, func(ctx context.Context, engine *runtime.Engine) error {
						_, submitErr := engine.SubmitWorkflowTurn(ctx)
						return submitErr
					})
					<-release
					return err
				},
			)
			sessionID = assignedSessionID
			close(start)
			err = func() error {
				waitErr := handle.Wait(context.Background())
				return waitErr
			}()
			completionErr := <-completionResult
			if test.wantOK {
				if err != nil {
					t.Fatalf("matching Agent completion: %v", err)
				}
				if test.name == "duplicate" && completionErr == nil {
					t.Fatal("duplicate Agent completion unexpectedly succeeded")
				}
				if calls := fixture.store.completionCount(); calls != 1 {
					t.Fatalf("completion calls = %d, want 1", calls)
				}
				return
			}
			if completionErr == nil {
				t.Fatal("stale Agent completion unexpectedly succeeded")
			}
			if calls := fixture.store.completionCount(); calls != 0 {
				t.Fatalf("completion calls = %d, want 0", calls)
			}
		})
	}
}

func mustAgentCompletionStepID(t *testing.T, raw string) runtimeids.StepID {
	t.Helper()
	value, err := runtimeids.ParseStepID(raw)
	if err != nil {
		t.Fatalf("parse Step ID: %v", err)
	}
	return value
}

func TestCurrentNodeControllerRejectsProtocolViolationsAfterScopeRetires(t *testing.T) {
	sessionID := runtimeids.NewSessionID()
	store := &currentNodeControllerStore{}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller := newCurrentNodeControllerForTest(t, store, &countingCurrentNodeRunner{}, authority, 1)
	t.Cleanup(func() {
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	request := workflowruntime.ViolationRequest{
		ScopeID:   runtimeids.NewExecutionScopeID(),
		SessionID: &sessionID,
		Kind:      workflowruntime.ViolationKindInvalidCompletion,
		MaxCount:  2,
	}

	if _, err := controller.RecordProtocolViolation(context.Background(), request); !errors.Is(err, sessionruntime.ErrExecutionNoLongerLive) {
		t.Fatalf("record retired-scope protocol violation error = %v, want %v", err, sessionruntime.ErrExecutionNoLongerLive)
	}
	if err := controller.ResetProtocolViolationBudget(context.Background(), workflowruntime.ViolationResetRequest{
		ScopeID:   request.ScopeID,
		SessionID: &sessionID,
	}); !errors.Is(err, sessionruntime.ErrExecutionNoLongerLive) {
		t.Fatalf("reset retired-scope protocol violation error = %v, want %v", err, sessionruntime.ErrExecutionNoLongerLive)
	}
}

func TestCurrentNodeControllerSteersApprovalTargetBeforeStartingIt(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	target := queue.tasks[0].reference(t, 0)
	store := queue.store()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	assignments := &currentNodeAssignmentRecorder{}
	store.assignment = assignments
	controller := newCurrentNodeControllerWithConfigForTest(t, store, runner, authority, NewTaskMutationCoordinator(), CurrentNodeControllerConfig{
		AgentConcurrency: 1,
	})
	t.Cleanup(func() {
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})

	if err := queue.approve(context.Background(), controller, target.TaskID); err != nil {
		t.Fatalf("ApplyPendingApproval: %v", err)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return len(runner.promptDeliveries()) == 1
	}, "approval target did not reach runner")
	if got := assignments.references(); len(got) != 1 || !got[0].Equal(target) {
		t.Fatalf("steered assignments = %+v, want %v", got, target)
	}
	if deliveries := runner.promptDeliveries(); len(deliveries) != 1 ||
		deliveries[0] != workflowruntime.TaskPromptDeliveryAssignment {
		t.Fatalf("fresh target prompt deliveries = %+v, want Assignment", deliveries)
	}
}

func TestCurrentNodeControllerDoesNotMakeUnassignedApprovalTargetResumable(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	target := queue.tasks[0].reference(t, 0)
	store := queue.store()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	cause := errors.New("assignment append failed")
	store.assignment = &currentNodeAssignmentRecorder{prepareErr: cause}
	controller := newCurrentNodeControllerWithConfigForTest(t, store, runner, authority, NewTaskMutationCoordinator(), CurrentNodeControllerConfig{
		AgentConcurrency: 1,
	})
	t.Cleanup(func() {
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})

	if err := queue.approve(context.Background(), controller, target.TaskID); !errors.Is(err, cause) {
		t.Fatalf("ApplyPendingApproval error = %v, want %v", err, cause)
	}
	time.Sleep(50 * time.Millisecond)
	if starts := runner.starts(); starts != 0 {
		t.Fatalf("runner starts = %d, want none after steering failure", starts)
	}
	if interruption, interrupted := store.interruption(target); interrupted {
		t.Fatalf("unassigned approval target was made resumable: %+v", interruption)
	}
	approvals, err := store.Store.ListPendingApprovals(context.Background(), target.TaskID)
	if err != nil || len(approvals) != 1 {
		t.Fatalf("preparation failure lost the pending Approval: %+v, %v", approvals, err)
	}
	nodes, err := store.Store.ListCurrentNodes(context.Background(), target.TaskID)
	if err != nil || len(nodes) != 1 || nodes[0].Reference.Equal(target) {
		t.Fatalf("preparation failure changed the source placement: %+v, %v", nodes, err)
	}
}
