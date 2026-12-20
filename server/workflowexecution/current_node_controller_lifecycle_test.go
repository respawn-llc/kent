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
		Reference: reference,
		SessionID: &sessionID,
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
	return CurrentNodePreparation{Session: &workflowstore.PlannedCurrentNodeSession{CurrentNode: input.CurrentNode.Reference, SessionID: r.sessionID}}, nil
}

func (retainedSessionReactivationPublicationRunner) PrepareScriptPublication(
	context.Context,
	workflow.CurrentNodeReference,
	workflowruntime.Controller,
) (CurrentNodeScriptPublication, error) {
	return nil, nil
}

func (r retainedSessionReactivationPublicationRunner) StartAgentCurrentNode(
	ctx context.Context,
	reference workflow.CurrentNodeReference,
	_ workflowruntime.TaskPromptDelivery,
	_ CurrentNodeAssignmentSteer,
	onRetire func(),
	controller workflowruntime.Controller,
) (sessionruntime.ExecutionHandle, error) {
	descriptor, err := session.NewOpenSessionDescriptor(r.sessionID)
	if err != nil {
		return nil, err
	}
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

func TestEnsureSessionExecutionJoinsConcurrentExplicitAdmission(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	reference := queue.tasks[0].reference(t, 0)
	store := queue.store()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	admissionFailure := errors.New("blocked current node setup released")
	runner := &blockingCurrentNodeRunner{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		cause:   admissionFailure,
	}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(runner.release) }) }
	t.Cleanup(func() {
		release()
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	if err := queue.approve(context.Background(), controller, reference.TaskID); err != nil {
		t.Fatalf("approve retained Session admission: %v", err)
	}
	select {
	case <-runner.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("explicit Resume admission did not begin")
	}
	nodes, err := store.Store.ListCurrentNodes(context.Background(), reference.TaskID)
	if err != nil || len(nodes) != 1 || nodes[0].SessionID == nil {
		t.Fatalf("committed target Session: %+v, %v", nodes, err)
	}
	finished := make(chan error, 1)
	go func() {
		_, err := controller.EnsureSessionExecution(context.Background(), *nodes[0].SessionID)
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
	if reactivated != handle {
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
				t.Fatalf("save completion graph: %+v, %v", saved.ValidationErrors, err)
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
	steerer := &recordingCurrentNodeAssignmentSteerer{}
	store.assignment = steerer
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
	if got := steerer.references(); len(got) != 1 || !got[0].Equal(target) {
		t.Fatalf("steered assignments = %+v, want %v", got, target)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return len(runner.promptDeliveries()) == 1
	}, "approval target did not reach runner")
	if deliveries := runner.promptDeliveries(); len(deliveries) != 1 ||
		deliveries[0] != workflowruntime.TaskPromptDeliveryAssignment {
		t.Fatalf("fresh target prompt deliveries = %+v, want Assignment", deliveries)
	}
}

type pendingApprovalLookupBarrierStore struct {
	*currentNodeControllerStore
	mu           sync.Mutex
	initialReads int
	ready        chan struct{}
	release      chan struct{}
	releaseOnce  sync.Once
}

func (s *pendingApprovalLookupBarrierStore) PendingApproval(
	ctx context.Context,
	id workflow.ApprovalID,
) (workflow.PendingApproval, error) {
	approval, err := s.currentNodeControllerStore.PendingApproval(ctx, id)
	s.mu.Lock()
	wait := s.initialReads < 2
	if wait {
		s.initialReads++
	}
	s.mu.Unlock()
	if wait {
		s.ready <- struct{}{}
		select {
		case <-s.release:
		case <-ctx.Done():
			return workflow.PendingApproval{}, context.Cause(ctx)
		}
	}
	return approval, err
}

func TestCurrentNodeControllerReportsConcurrentResolvedApprovalAsNoLongerPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queue := newControllerQueueFixture(t, 1)
	target := queue.tasks[0].reference(t, 0)
	store := &pendingApprovalLookupBarrierStore{
		currentNodeControllerStore: queue.store(),
		ready:                      make(chan struct{}, 2),
		release:                    make(chan struct{}),
	}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller, err := NewCurrentNodeController(
		store,
		currentNodeTestPublicationRunner{
			runner: &countingCurrentNodeRunner{}, authority: authority, store: store.currentNodeControllerStore,
		},
		authority,
		queue.tasks[0].mutations,
		CurrentNodeControllerConfig{AgentConcurrency: 1},
	)
	if err != nil {
		t.Fatalf("NewCurrentNodeController: %v", err)
	}
	release := func() {
		store.releaseOnce.Do(func() { close(store.release) })
	}
	t.Cleanup(func() {
		release()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})

	source, err := queue.seed(ctx, controller, target.TaskID, true)
	if err != nil {
		t.Fatalf("seed gated Task: %v", err)
	}
	plan, err := queue.tasks[0].store.PlanCurrentNodeCompletion(ctx, workflowstore.CurrentNodeCompletionRequest{
		Source: source, TransitionID: "split",
	})
	if err != nil {
		t.Fatalf("PlanCurrentNodeCompletion: %v", err)
	}
	completed, err := queue.tasks[0].store.CommitCurrentNodeCompletion(ctx, plan, nil)
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("CommitCurrentNodeCompletion = %+v, err = %v; want pending Approval", completed, err)
	}

	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := controller.ApplyPendingApproval(ctx, completed.PendingApproval.ID)
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-store.ready:
		case <-time.After(2 * time.Second):
			t.Fatal("both approval requests did not read the selected gate")
		}
	}
	release()

	applied := 0
	noLongerPending := 0
	for range 2 {
		select {
		case err := <-results:
			switch {
			case err == nil:
				applied++
			case errors.Is(err, workflowstore.ErrPendingApprovalNotFound):
				noLongerPending++
			default:
				t.Fatalf("ApplyPendingApproval error = %v, want applied or no-longer-pending", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("approval requests did not finish")
		}
	}
	if applied != 1 || noLongerPending != 1 {
		t.Fatalf("approval outcomes = applied %d, no-longer-pending %d; want one of each", applied, noLongerPending)
	}
}

type taskExecutionScopeBarrierStore struct {
	*currentNodeControllerStore
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (s *taskExecutionScopeBarrierStore) TaskExecutionScope(
	ctx context.Context,
	taskID workflow.TaskID,
) (workflowstore.TaskExecutionScope, error) {
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return s.currentNodeControllerStore.Store.TaskExecutionScope(ctx, taskID)
	case <-ctx.Done():
		return workflowstore.TaskExecutionScope{}, context.Cause(ctx)
	}
}

func TestCurrentNodeControllerReportsApprovalGoneWhenTaskDeletesBeforeScopeLookup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	queue := newControllerQueueFixture(t, 1)
	target := queue.tasks[0].reference(t, 0)
	store := &taskExecutionScopeBarrierStore{
		currentNodeControllerStore: queue.store(),
		entered:                    make(chan struct{}, 1),
		release:                    make(chan struct{}),
	}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	controller, err := NewCurrentNodeController(
		store,
		currentNodeTestPublicationRunner{
			runner: &countingCurrentNodeRunner{}, authority: authority, store: store.currentNodeControllerStore,
		},
		authority,
		queue.tasks[0].mutations,
		CurrentNodeControllerConfig{AgentConcurrency: 1},
	)
	if err != nil {
		t.Fatalf("NewCurrentNodeController: %v", err)
	}
	release := func() {
		store.releaseOnce.Do(func() { close(store.release) })
	}
	t.Cleanup(func() {
		release()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})

	source, err := queue.seed(ctx, controller, target.TaskID, true)
	if err != nil {
		t.Fatalf("seed gated Task: %v", err)
	}
	plan, err := queue.tasks[0].store.PlanCurrentNodeCompletion(ctx, workflowstore.CurrentNodeCompletionRequest{
		Source: source, TransitionID: "split",
	})
	if err != nil {
		t.Fatalf("PlanCurrentNodeCompletion: %v", err)
	}
	completed, err := queue.tasks[0].store.CommitCurrentNodeCompletion(ctx, plan, nil)
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("CommitCurrentNodeCompletion = %+v, err = %v; want pending Approval", completed, err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := controller.ApplyPendingApproval(ctx, completed.PendingApproval.ID)
		result <- err
	}()
	select {
	case <-store.entered:
	case <-ctx.Done():
		t.Fatalf("approval did not reach execution-scope lookup: %v", context.Cause(ctx))
	}

	if _, err := queue.tasks[0].store.DeleteTask(ctx, target.TaskID); err != nil {
		t.Fatalf("DeleteTask while approval is selected: %v", err)
	}
	release()
	select {
	case err := <-result:
		if !errors.Is(err, workflowstore.ErrPendingApprovalNotFound) {
			t.Fatalf("ApplyPendingApproval error = %v, want %v", err, workflowstore.ErrPendingApprovalNotFound)
		}
	case <-ctx.Done():
		t.Fatalf("approval did not finish after Task deletion: %v", context.Cause(ctx))
	}
}

func TestCurrentNodeControllerDoesNotMakeUnassignedApprovalTargetResumable(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	target := queue.tasks[0].reference(t, 0)
	store := queue.store()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	cause := errors.New("assignment append failed")
	store.assignment = &recordingCurrentNodeAssignmentSteerer{err: cause}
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
