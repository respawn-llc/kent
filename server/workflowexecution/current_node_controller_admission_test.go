package workflowexecution

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

func TestCurrentNodeControllerStartsAutomaticSelfLoopBeforePriorWorkerReturns(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	task := queue.tasks[0]
	reference := task.reference(t, 0)
	ctx := context.Background()
	definition, record, err := task.store.GetDefinition(ctx, task.task.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	request := workflowstore.NewWorkflowGraphSaveRequest(definition, record.Version)
	groupID := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	request.TransitionGroups = append(request.TransitionGroups, workflowstore.TransitionGroupRecord{
		ID: groupID, WorkflowID: record.ID, SourceNodeID: reference.NodeID, TransitionID: "repeat", DisplayName: "Repeat",
	})
	request.Edges = append(request.Edges, workflowstore.EdgeRecord{
		ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: record.ID, TransitionGroupID: groupID,
		Key: "repeat", TargetNodeID: reference.NodeID, AssigneeSelection: workflow.AssigneeSelectionConfigured,
		ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession,
		PromptTemplate: "Repeat the work.",
	})
	saved, err := task.store.SaveWorkflowGraph(ctx, request)
	if err != nil || !saved.Saved {
		t.Fatalf("save self-loop: %v, %v", saved.ValidationResults[workflow.ValidationContextDraft].Errors, err)
	}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &selfLoopScriptRunner{
		recordingScriptRunner: recordingScriptRunner{authority: authority},
		firstCompleted:        make(chan error, 1),
		secondLaunched:        make(chan struct{}),
		releaseFirstLaunch:    make(chan struct{}),
	}
	controller := newCurrentNodeControllerForTest(t, queue.store(), runner, authority, 1)
	t.Cleanup(func() {
		close(runner.releaseFirstLaunch)
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(ctx); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{{CurrentNode: reference, NodeKind: workflow.NodeKindScript}})
	select {
	case err := <-runner.firstCompleted:
		if err != nil {
			t.Fatalf("complete self-loop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first Script did not complete")
	}
	select {
	case <-runner.secondLaunched:
	case <-time.After(3 * time.Second):
		t.Fatal("committed self-loop did not launch a fresh Script")
	}
}

type selfLoopScriptRunner struct {
	recordingScriptRunner
	starts             atomic.Int32
	firstCompleted     chan error
	secondLaunched     chan struct{}
	releaseFirstLaunch chan struct{}
}

func (*selfLoopScriptRunner) UsesScriptPublication(workflow.CurrentNodeReference) bool { return true }

func (r *selfLoopScriptRunner) PrepareScriptPublication(
	ctx context.Context, reference workflow.CurrentNodeReference, controller workflowruntime.Controller,
) (CurrentNodeScriptPublication, error) {
	request := sessionruntime.DetachedScriptExecutionRequest{
		Workflow: sessionruntime.WorkflowExecutionRef{
			ProjectID: "project-test", WorkflowID: currentNodeControllerTestWorkflowID, CurrentNode: reference,
		},
		Command: sessionruntime.ScriptCommand{Path: "/usr/bin/true"},
	}
	var afterLaunch func()
	if r.starts.Add(1) == 1 {
		afterLaunch = func() { <-r.releaseFirstLaunch }
		request.Finalize = func(ctx context.Context, scope sessionruntime.ExecutionScope, _ sessionruntime.ScriptResult, err error) error {
			if err == nil {
				var result workflowruntime.CompletionResult
				result, err = controller.CompleteScriptCurrentNode(ctx, workflowruntime.ScriptCompletionRequest{ScopeID: scope.ID(), TransitionID: "repeat"})
				if err == nil {
					err = result.Continuation.Continue(ctx, nil)
				}
			}
			r.firstCompleted <- err
			return err
		}
	} else {
		afterLaunch = func() { close(r.secondLaunched) }
	}
	detached, err := r.authority.PrepareDetachedScriptExecution(ctx, request)
	if err != nil {
		return nil, err
	}
	return selfLoopScriptPublication{DetachedScriptExecution: detached, afterLaunch: afterLaunch}, nil
}

type selfLoopScriptPublication struct {
	*sessionruntime.DetachedScriptExecution
	afterLaunch func()
}

func (p selfLoopScriptPublication) Publish(ctx context.Context, admit func() error) (sessionruntime.ExecutionHandle, func(), error) {
	handle, launch, err := p.DetachedScriptExecution.Publish(ctx, admit)
	if err != nil {
		return nil, nil, err
	}
	return handle, func() { launch(); p.afterLaunch() }, nil
}

func TestCurrentNodeControllerAdmitsScriptBeforeDetachedPublication(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	queue := newControllerQueueFixture(t, 1)
	reference := queue.tasks[0].reference(t, 0)
	outputPath := t.TempDir() + "/started"
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
	var controller *CurrentNodeController
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &controlledScriptRunner{
		authority:   authority,
		command:     sessionruntime.ScriptCommand{Path: shellPath, Args: []string{"-c", `printf started > "$1"; trap 'exit 0' TERM; while :; do sleep 1; done`, "sh", outputPath}},
		entered:     make(chan struct{}),
		startRunner: make(chan struct{}),
		registered:  make(chan struct{}),
		returnStart: make(chan struct{}),
		handles:     make(chan sessionruntime.ExecutionHandle, 1),
	}
	controller = newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	started := make(chan error, 1)
	go func() {
		queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{{CurrentNode: reference, NodeKind: workflow.NodeKindScript}})
		started <- nil
	}()
	<-runner.entered
	if store.admitCount() != 0 {
		t.Fatalf("admitted current nodes before publication = %d, want 0", store.admitCount())
	}
	close(runner.startRunner)
	<-runner.registered
	if _, err := os.Stat(outputPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("script started before publication validation: stat error = %v", err)
	}
	if store.admitCount() != 0 {
		t.Fatalf("admitted current nodes before publication validation = %d, want 0", store.admitCount())
	}
	close(runner.returnStart)
	handle := <-runner.handles
	if store.admitCount() != 1 {
		t.Fatalf("admitted current nodes after publication validation = %d, want 1", store.admitCount())
	}
	if err := <-started; err != nil {
		t.Fatalf("start current node: %v", err)
	}
	workflowRef, workflowScoped := handle.Scope().Workflow()
	if !workflowScoped || !workflowRef.CurrentNode.Equal(reference) {
		t.Fatalf("published Workflow metadata = %+v, want Current Node %v", workflowRef, reference)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		_, err := os.Stat(outputPath)
		return err == nil
	}, "script did not start after controller released lease")
	if err := handle.Stop(context.Background()); err != nil {
		t.Fatalf("stop Script: %v", err)
	}
	if hasLiveCurrentNode(authority, reference) {
		t.Fatal("script execution remained live after retirement")
	}
}

func TestCurrentNodeControllerCloseDoesNotCancelStartedDurableAdmission(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	queue := newControllerQueueFixture(t, 1)
	reference := queue.tasks[0].reference(t, 0)
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue,
		admitStarted: make(chan struct{}),
		admitRelease: make(chan struct{}),
	}
	var controller *CurrentNodeController
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &recordingScriptRunner{
		authority: authority,
		command:   sessionruntime.ScriptCommand{Path: shellPath, Args: []string{"-c", "exit 0"}},
		started:   make(chan workflow.CurrentNodeReference, 1),
	}
	controller = newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	started := make(chan error, 1)
	go func() {
		queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{{CurrentNode: reference, NodeKind: workflow.NodeKindScript}})
		started <- nil
	}()
	<-store.admitStarted
	closed := make(chan error, 1)
	go func() { closed <- controller.Close() }()
	close(store.admitRelease)
	if err := <-started; err != nil && !errors.Is(err, sessionruntime.ErrExecutionNoLongerLive) {
		t.Fatalf("start Current Node during close: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("close controller: %v", err)
	}
	store.mu.Lock()
	sawCancellation := store.admitSawCancellation
	store.mu.Unlock()
	if sawCancellation || store.admitCount() != 1 {
		t.Fatalf("started admission = canceled:%t commits:%d, want false/1", sawCancellation, store.admitCount())
	}
	if err := authority.Close(context.Background()); err != nil {
		t.Fatalf("close authority: %v", err)
	}
}

func TestCurrentNodeAdmissionCommitCertainty(t *testing.T) {
	observerErr := errors.New("observer unavailable")
	if err := classifyCurrentNodeAdmission(session.CommitReceipt{Committed: true}, observerErr); err != nil {
		t.Fatalf("committed admission observer error = %v, want publication to continue", err)
	}
	definite := session.DefinitelyUncommittedMutation(errors.New("write rejected"))
	if err := classifyCurrentNodeAdmission(session.CommitReceipt{}, definite); !errors.Is(err, session.ErrMutationDefinitelyUncommitted) {
		t.Fatalf("definitely-uncommitted admission = %v", err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("indeterminate admission did not fail fast")
		}
	}()
	_ = classifyCurrentNodeAdmission(session.CommitReceipt{}, errors.New("commit result unavailable"))
}

func TestAutomaticCurrentNodeStartFailureIsProcessFatalWhenInterruptionCannotPersist(t *testing.T) {
	reference := currentNodeReferenceForControllerTest(t, "task-automatic-fatal", "node-successor")
	startFailure := errors.New("automatic successor assignment failed")
	interruptionFailure := errors.New("current node interruption persistence failed")
	controller := &CurrentNodeController{
		store:     &currentNodeControllerStore{interruptionErr: interruptionFailure},
		mutations: NewTaskMutationCoordinator(),
	}

	defer func() {
		recovered := recover()
		fatal, ok := recovered.(*CurrentNodeAutomaticInterruptionPersistencePanic)
		if !ok {
			t.Fatalf("recovered panic = %#v, want automatic interruption persistence panic", recovered)
		}
		if fatal.Operation != "ready_start" ||
			!fatal.Reference.Equal(reference) ||
			fatal.ExpectedScheduling != workflow.CurrentNodeSchedulingReady ||
			!errors.Is(fatal.OriginalFailure, startFailure) ||
			!errors.Is(fatal.InterruptionFailure, interruptionFailure) {
			t.Fatalf("fatal panic = %+v, want exact automatic successor failure", fatal)
		}
		var processFatal interface{ ProcessFatalPanic() } = fatal
		processFatal.ProcessFatalPanic()
	}()

	controller.handleAdmissionFailure(currentNodeQueuedStart{
		reference: reference,
		policy:    currentNodeAdmissionAutomaticAgent,
	}, false, startFailure)
}

func TestCurrentNodeControllerRunnerFailuresInterruptAdmittedCurrentNode(t *testing.T) {
	for name, cause := range map[string]error{
		"ordinary failure":         errors.New("provider unavailable"),
		"execution no longer live": sessionruntime.ErrExecutionNoLongerLive,
	} {
		t.Run(name, func(t *testing.T) {
			queue := newControllerQueueFixture(t, 1)
			reference := queue.tasks[0].reference(t, 0)
			store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
			attention := &currentNodeAttentionRecorder{}
			authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
			controller := newCurrentNodeControllerWithAttentionForTest(t, store, failingCurrentNodeRunner{cause: cause}, authority, 1, attention)
			t.Cleanup(func() {
				if err := controller.Close(); err != nil {
					t.Errorf("close controller: %v", err)
				}
				if err := authority.Close(context.Background()); err != nil {
					t.Errorf("close authority: %v", err)
				}
			})

			if err := queue.approve(context.Background(), controller, reference.TaskID); err != nil {
				t.Fatalf("queue current node start: %v", err)
			}
			var interruption currentNodeInterruptionRecord
			testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
				var interrupted bool
				interruption, interrupted = store.interruption(reference)
				return interrupted
			}, "runner failure did not interrupt the admitted current node")
			if interruption.reason != "workflow_runtime_start_failed" {
				t.Fatalf("interruption reason = %q, want workflow_runtime_start_failed", interruption.reason)
			}
			if calls := store.interruptionCount(reference); calls != 1 {
				t.Fatalf("runner failure interruption writes = %d, want 1", calls)
			}
			testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
				return attention.pendingCount() == 1
			}, "runner failure did not publish interrupted Current Node attention")
		})
	}
}

func TestAutomaticSuccessorsStartAccordingToTheirOwnAssignment(t *testing.T) {
	queue := newControllerQueueFixture(t, 3)
	task := queue.tasks[0]
	failed, diagnosed := task.reference(t, 0), task.reference(t, 1)
	lost := errors.New("assignment lost")
	warning := errors.New("assignment committed with diagnostic")
	deliveryBlocked, releaseDelivery := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDelivery) }) }
	store := queue.store()
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		switch {
		case ref.Equal(failed):
			close(deliveryBlocked)
			<-releaseDelivery
			return false, lost
		case ref.Equal(diagnosed):
			return true, warning
		default:
			return true, nil
		}
	}}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 3)
	t.Cleanup(func() {
		release()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-deliveryBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("failing successor did not reach assignment delivery")
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 2
	}, "both committed successors should launch while the failed assignment is blocked")
	release()
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = source.Wait(waitCtx)
	if !errors.Is(err, lost) || !errors.Is(err, warning) {
		t.Fatalf("assignment diagnostics: %v", err)
	}
	for i := range task.branches {
		ref := task.reference(t, i)
		if _, interrupted := store.interruption(ref); interrupted != ref.Equal(failed) {
			t.Fatalf("branch %v interrupted=%v", ref, interrupted)
		}
	}
}

func TestAutomaticSuccessorsStartDuringSiblingInterruptionNotifications(t *testing.T) {
	queue := newControllerQueueFixture(t, 3)
	task := queue.tasks[0]
	failed, duringEvent := task.reference(t, 0), task.reference(t, 1)
	assignmentErr := errors.New("assignment failed")
	eventErr := errors.New("Task event delivery failed")
	eventStarted, attentionStarted := make(chan struct{}), make(chan struct{})
	eventRelease := make(chan error, 1)
	attentionRelease := make(chan struct{})
	var eventOnce, attentionOnce sync.Once
	releaseEvent := func(err error) { eventOnce.Do(func() { eventRelease <- err }) }
	releaseAttention := func() { attentionOnce.Do(func() { close(attentionRelease) }) }
	store := queue.store()
	task.store.SetWorkflowEventPublisher(interruptionEventPublisher(func() error {
		close(eventStarted)
		return <-eventRelease
	}))
	attention := &interruptionAttentionPublisher{
		publish: func(context.Context) {
			close(attentionStarted)
			<-attentionRelease
		},
	}
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		switch {
		case ref.Equal(failed):
			return false, assignmentErr
		case ref.Equal(duringEvent):
			select {
			case <-eventStarted:
			case <-attentionRelease:
			}
		default:
			select {
			case <-attentionStarted:
			case <-attentionRelease:
			}
		}
		return true, nil
	}}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	controller := newCurrentNodeControllerWithAttentionForTest(t, store, runner, authority, 3, attention)
	t.Cleanup(func() {
		releaseEvent(nil)
		releaseAttention()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 1
	}, "sibling did not start during blocked Task event publication")
	nodes, err := task.store.ListCurrentNodes(t.Context(), failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	failedIndex := slices.IndexFunc(nodes, func(node workflow.CurrentNode) bool {
		return node.Reference.Equal(failed)
	})
	if failedIndex < 0 || nodes[failedIndex].Scheduling == nil ||
		nodes[failedIndex].Scheduling.State != workflow.CurrentNodeSchedulingInterrupted {
		t.Fatal("failed branch was not durably interrupted before notification")
	}
	releaseEvent(eventErr)
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 2
	}, "sibling did not start during blocked attention publication")
	releaseAttention()
	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := source.Wait(waitCtx); !errors.Is(err, assignmentErr) || !errors.Is(err, eventErr) {
		t.Fatalf("completion diagnostics = %v, want assignment and Task event errors", err)
	}
}

type interruptionEventPublisher func() error

func (p interruptionEventPublisher) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
	if event.Action == workflowcontract.EventActionInterrupted {
		return p()
	}
	return nil
}

type interruptionAttentionPublisher struct {
	currentNodeAttentionRecorder
	publish func(context.Context)
}

func (p *interruptionAttentionPublisher) PublishPendingInterruptedCurrentNode(ctx context.Context, _ workflow.CurrentNodeReference) {
	p.publish(ctx)
}

func TestFailedAutomaticLaunchWakesCapacityQueuedSiblingBeforeNotification(t *testing.T) {
	queue := newControllerQueueFixture(t, 2)
	task := queue.tasks[0]
	failed, sibling := task.reference(t, 0), task.reference(t, 1)
	launchStarted, notificationStarted := make(chan struct{}), make(chan struct{})
	launchRelease, notificationRelease := make(chan struct{}), make(chan struct{})
	var launchOnce, notificationOnce sync.Once
	releaseLaunch := func() { launchOnce.Do(func() { close(launchRelease) }) }
	releaseNotification := func() { notificationOnce.Do(func() { close(notificationRelease) }) }
	store := queue.store()
	store.assignment = &currentNodeAssignmentRecorder{outcome: func(ref workflow.CurrentNodeReference) (bool, error) {
		if ref.Equal(sibling) {
			select {
			case <-launchStarted:
			case <-launchRelease:
			}
		}
		return true, nil
	}}
	task.store.SetWorkflowEventPublisher(interruptionEventPublisher(func() error {
		close(notificationStarted)
		<-notificationRelease
		return nil
	}))
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &failedAutomaticLaunchRunner{
		failed: failed, launchStarted: launchStarted, launchRelease: launchRelease,
	}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	t.Cleanup(func() {
		releaseLaunch()
		releaseNotification()
		_ = controller.Close()
		_ = authority.Close(context.Background())
	})
	source, err := queue.startAutomaticCompletion(controller, failed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := source.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		observation, err := controller.ObserveWorkflowTaskExecutions(nil)
		queued := observation.ConcurrencyQueued[failed.TaskID]
		return err == nil && len(queued) == 1 && queued[0].Equal(sibling)
	}, "sibling did not queue behind the occupied Agent capacity")
	releaseLaunch()
	select {
	case <-notificationStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("failed launch did not reach interruption notification")
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return runner.starts() == 1
	}, "capacity-queued sibling did not start during blocked interruption notification")
}

type failedAutomaticLaunchRunner struct {
	countingCurrentNodeRunner
	failed        workflow.CurrentNodeReference
	launchStarted chan<- struct{}
	launchRelease <-chan struct{}
}

func (r *failedAutomaticLaunchRunner) PrepareCurrentNode(ctx context.Context, reference workflow.CurrentNodeReference, delivery workflowruntime.TaskPromptDelivery) error {
	if reference.Equal(r.failed) {
		close(r.launchStarted)
		<-r.launchRelease
		return errors.New("Agent launch failed")
	}
	return r.countingCurrentNodeRunner.PrepareCurrentNode(ctx, reference, delivery)
}

func TestCurrentNodeControllerExecutionLossAfterCommittedAssignmentInterruptsReadyCurrentNode(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	reference := queue.tasks[0].reference(t, 0)
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
	attention := &currentNodeAttentionRecorder{}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &countingCurrentNodeRunner{}
	store.assignment = &currentNodeAssignmentRecorder{
		outcome: func(workflow.CurrentNodeReference) (bool, error) {
			return false, sessionruntime.ErrExecutionNoLongerLive
		},
	}
	controller := newCurrentNodeControllerWithConfigForTest(t, store, runner, authority, NewTaskMutationCoordinator(), CurrentNodeControllerConfig{
		AgentConcurrency: 1,
		Attention:        attention,
	})
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	if err := queue.approve(context.Background(), controller, reference.TaskID); !errors.Is(err, sessionruntime.ErrExecutionNoLongerLive) {
		t.Fatalf("approval assignment error = %v, want exact execution loss", err)
	}
	var interruption currentNodeInterruptionRecord
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		var interrupted bool
		interruption, interrupted = store.interruption(reference)
		return interrupted
	}, "pre-admission execution loss did not interrupt the ready current node")
	if admitted := store.admitCount(); admitted != 0 {
		t.Fatalf("admitted current nodes = %d, want 0", admitted)
	}
	if deliveries := runner.promptDeliveries(); len(deliveries) != 0 {
		t.Fatalf("runner prompt deliveries = %+v, want none", deliveries)
	}
	if interruption.reason != reasonCurrentNodeRuntimeStartFailed {
		t.Fatalf("interruption reason = %q, want %q", interruption.reason, reasonCurrentNodeRuntimeStartFailed)
	}
	if interruption.detail.Code != string(reasonCurrentNodeRuntimeStartFailed) ||
		interruption.detail.Diagnostic() == nil {
		t.Fatalf("interruption detail = %+v, want runtime-start diagnostic", interruption.detail)
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return attention.pendingCount() == 1
	}, "pre-admission execution loss did not publish interrupted Current Node attention")
}

func TestCurrentNodeControllerExplicitAdmissionStartsParallelBranchesIndependently(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	queue := newControllerQueueFixture(t, 2)
	first := queue.tasks[0].reference(t, 0)
	second := queue.tasks[0].reference(t, 1)
	store := queue.store()
	var controller *CurrentNodeController
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &parallelExplicitRunner{
		authority:      authority,
		shellPath:      shellPath,
		blocked:        first,
		blockedEntered: make(chan struct{}),
		releaseBlocked: make(chan struct{}),
		siblingStarted: make(chan workflow.CurrentNodeReference, 1),
	}
	var releaseOnce sync.Once
	releaseBlocked := func() {
		releaseOnce.Do(func() {
			close(runner.releaseBlocked)
		})
	}
	attention := &currentNodeAttentionRecorder{}
	controller = newCurrentNodeControllerWithAttentionForTest(t, store, runner, authority, 1, attention)
	t.Cleanup(func() {
		releaseBlocked()
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	if err := queue.approve(context.Background(), controller, queue.tasks[0].task.ID); err != nil {
		t.Fatalf("approve parallel branches: %v", err)
	}
	select {
	case <-runner.blockedEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("first resumed branch did not begin setup")
	}
	select {
	case started := <-runner.siblingStarted:
		if !started.Equal(second) {
			t.Fatalf("independent resumed branch = %v, want %v", started, second)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked first branch prevented sibling admission")
	}
	releaseBlocked()
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		_, interrupted := store.interruption(first)
		return interrupted
	}, "failed resumed branch was not durably interrupted")
}

func TestCurrentNodeControllerSteersUnclassifiedAutomaticAgentBeforeStartingIt(t *testing.T) {
	queue := newControllerQueueFixture(t, 1)
	reference := queue.tasks[0].reference(t, 0)
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	runner := &admissionCompletionRunner{
		authority: authority,
		command:   sessionruntime.ScriptCommand{Path: shellPath, Args: []string{"-c", "exit 0"}},
		completed: make(chan admissionCompletion, 1),
	}
	assignments := &currentNodeAssignmentRecorder{}
	store.assignment = assignments
	controller, err := NewCurrentNodeController(
		store,
		currentNodeTestPublicationRunner{runner: runner, authority: authority, store: store},
		authority,
		NewTaskMutationCoordinator(),
		CurrentNodeControllerConfig{
			AgentConcurrency: 1,
		},
	)
	if err != nil {
		t.Fatalf("new current node controller: %v", err)
	}
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{{
		CurrentNode: reference,
		NodeKind:    workflow.NodeKindAgent,
	}})

	// Preparation is observed before the short-lived Script is published.
	// Wait for its natural completion before cleanup can attempt to stop it.
	completion := <-runner.completed
	if completion.err != nil {
		t.Fatalf("publish automatic Agent fixture: %v", completion.err)
	}
	if err := completion.handle.Wait(context.Background()); err != nil {
		t.Fatalf("wait for automatic Agent fixture: %v", err)
	}
	if starts := runner.starts(); starts != 1 {
		t.Fatalf("automatic Agent starts = %d, want 1", starts)
	}
	if got := assignments.references(); len(got) != 1 || !got[0].Equal(reference) {
		t.Fatalf("steered assignments = %+v, want %v", got, reference)
	}
	if deliveries := runner.promptDeliveries(); len(deliveries) != 1 ||
		deliveries[0] != workflowruntime.TaskPromptDeliveryResume {
		t.Fatalf("automatic target prompt deliveries = %+v, want Resume after assignment", deliveries)
	}
}

type admissionCompletionRunner struct {
	countingCurrentNodeRunner
	authority *sessionruntime.Authority
	command   sessionruntime.ScriptCommand
	completed chan admissionCompletion
}

type admissionCompletion struct {
	handle sessionruntime.ExecutionHandle
	err    error
}

func (r *admissionCompletionRunner) PublishCurrentNode(
	_ context.Context,
	_ workflow.CurrentNodeReference,
	_ workflowruntime.TaskPromptDelivery,
	start workflowExecutionStart,
	_ workflowruntime.Controller,
) error {
	handle, err := startTestWorkflowScript(r.authority, start, sessionruntime.DetachedScriptExecutionRequest{Command: r.command})
	r.completed <- admissionCompletion{handle: handle, err: err}
	return err
}

func TestCurrentNodeControllerBoundsExplicitAdmissionSetupWithoutBlockingSiblings(t *testing.T) {
	const branchCount = explicitAdmissionConcurrency + 2
	queue := newControllerQueueFixture(t, branchCount)
	store := queue.store()
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &boundedExplicitAdmissionRunner{
		entered: make(chan workflow.CurrentNodeReference, branchCount),
		release: make(chan struct{}),
	}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() {
			close(runner.release)
		})
	}
	t.Cleanup(func() {
		releaseAll()
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	if err := queue.approve(context.Background(), controller, queue.tasks[0].task.ID); err != nil {
		t.Fatalf("approve parallel branches: %v", err)
	}
	for index := 0; index < explicitAdmissionConcurrency; index++ {
		select {
		case <-runner.entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("explicit admission %d did not begin", index+1)
		}
	}
	runner.release <- struct{}{}
	select {
	case <-runner.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("releasing explicit admission capacity did not admit a queued sibling")
	}
	releaseAll()
}

func TestCurrentNodeControllerReservesAutomaticCapacityBeforeLaunchingAdmission(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	queue := newControllerQueueFixture(t, 1, 1)
	first := queue.tasks[0].reference(t, 0)
	second := queue.tasks[1].reference(t, 0)
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
	var controller *CurrentNodeController
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &firstAdmissionBlockingScriptRunner{
		authority: authority,
		shellPath: shellPath,
		entered:   make(chan workflow.CurrentNodeReference, 2),
		release:   make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseRunner := func() {
		releaseOnce.Do(func() {
			close(runner.release)
		})
	}
	defer releaseRunner()
	controller = newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{
		{CurrentNode: first, NodeKind: workflow.NodeKindAgent},
		{CurrentNode: second, NodeKind: workflow.NodeKindAgent},
	})
	select {
	case entered := <-runner.entered:
		first = entered
	case <-time.After(3 * time.Second):
		t.Fatal("first automatic admission did not begin")
	}
	for _, reference := range []workflow.CurrentNodeReference{first, second} {
		if err := controller.EnsureTaskQuiescent(reference.TaskID); !errors.Is(err, ErrTaskExecutionNotQuiescent) {
			t.Fatalf("Task %s quiescence = %v, want busy during automatic admission", reference.TaskID, err)
		}
		if err := controller.Interrupt(context.Background(), InterruptSelector{TaskID: reference.TaskID}); !errors.Is(err, ErrNoInterruptibleExecution) {
			t.Fatalf("Task %s Interrupt = %v, want no live execution during automatic admission", reference.TaskID, err)
		}
	}
	select {
	case entered := <-runner.entered:
		t.Fatalf("automatic admission %v began without available capacity", entered)
	case <-time.After(100 * time.Millisecond):
	}

	releaseRunner()
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return hasLiveCurrentNode(authority, first)
	}, "first automatic current node did not become live")
	firstHandle, ok := authority.ExecutionByScope(singleLiveScope(t, authority, first))
	if !ok {
		t.Fatal("first automatic current node has no exact execution")
	}
	if err := firstHandle.Stop(context.Background()); err != nil {
		t.Fatalf("stop first automatic current node: %v", err)
	}
	select {
	case entered := <-runner.entered:
		if !entered.Equal(second) {
			t.Fatalf("second automatic admission = %v, want %v", entered, second)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued automatic admission did not begin after capacity released")
	}
}

func TestCurrentNodeControllerPromotesConcurrencyQueuedTaskToExplicitAdmission(t *testing.T) {
	queue := newControllerQueueFixture(t, 1, 1)
	first := queue.tasks[0].reference(t, 0)
	queued := queue.tasks[1].reference(t, 0)
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &boundedExplicitAdmissionRunner{
		entered: make(chan workflow.CurrentNodeReference, 2),
		release: make(chan struct{}),
	}
	controller := newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() {
			close(runner.release)
		})
	}
	t.Cleanup(func() {
		releaseAll()
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{
		{CurrentNode: first, NodeKind: workflow.NodeKindAgent},
		{CurrentNode: queued, NodeKind: workflow.NodeKindAgent},
	})
	select {
	case entered := <-runner.entered:
		if !entered.Equal(first) {
			t.Fatalf("first automatic admission = %v, want %v", entered, first)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first automatic admission did not begin")
	}
	select {
	case entered := <-runner.entered:
		t.Fatalf("automatic admission %v exceeded Agent capacity", entered)
	case <-time.After(100 * time.Millisecond):
	}

	observation, err := controller.ObserveWorkflowTaskExecutions([]workflow.TaskID{queued.TaskID})
	if err != nil {
		t.Fatalf("ObserveWorkflowTaskExecutions: %v", err)
	}
	if references := observation.ConcurrencyQueued[queued.TaskID]; len(references) != 1 ||
		!references[0].Equal(queued) {
		t.Fatalf("concurrency-queued Current Nodes = %+v, want %v", references, queued)
	}
	promoted, handled, err := controller.PromoteConcurrencyQueuedTask(
		context.Background(),
		queued.TaskID,
	)
	if err != nil {
		t.Fatalf("PromoteConcurrencyQueuedTask: %v", err)
	}
	if !handled || len(promoted) != 1 || !promoted[0].Reference.Equal(queued) {
		t.Fatalf("promoted Current Nodes = %+v handled=%v, want %v", promoted, handled, queued)
	}
	select {
	case entered := <-runner.entered:
		if !entered.Equal(queued) {
			t.Fatalf("explicit promoted admission = %v, want %v", entered, queued)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("promoted Current Node did not bypass Agent concurrency")
	}
}

func TestCurrentNodeControllerStartsScriptsWhileAgentCapacityIsSaturated(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	queue := newControllerQueueFixture(t, 1, 1, 1, 1)
	agent := queue.tasks[0].reference(t, 0)
	queuedAgent := queue.tasks[1].reference(t, 0)
	firstScript := queue.tasks[2].reference(t, 0)
	secondScript := queue.tasks[3].reference(t, 0)
	store := &currentNodeControllerStore{Store: queue.tasks[0].store, queueFixture: queue}
	var controller *CurrentNodeController
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &recordingScriptRunner{
		authority: authority,
		command: sessionruntime.ScriptCommand{
			Path: shellPath,
			Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 1; done"},
		},
		started: make(chan workflow.CurrentNodeReference, 4),
		scripts: map[workflow.CurrentNodeReference]struct{}{
			firstScript:  {},
			secondScript: {},
		},
	}
	controller = newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})

	queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{{
		CurrentNode: agent,
		NodeKind:    workflow.NodeKindAgent,
	}})
	select {
	case started := <-runner.started:
		if !started.Equal(agent) {
			t.Fatalf("first automatic start = %v, want %v", started, agent)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first automatic Agent Node did not start")
	}
	waitForRunningCurrentNode(t, authority, agent)

	queue.automaticIntents(controller, []CurrentNodeAutomaticIntent{
		{CurrentNode: queuedAgent, NodeKind: workflow.NodeKindAgent},
		{CurrentNode: firstScript, NodeKind: workflow.NodeKindScript},
		{CurrentNode: secondScript, NodeKind: workflow.NodeKindScript},
	})
	seenScripts := map[workflow.CurrentNodeReference]bool{}
	for len(seenScripts) < 2 {
		select {
		case started := <-runner.started:
			switch {
			case started.Equal(firstScript), started.Equal(secondScript):
				seenScripts[started] = true
			case started.Equal(queuedAgent):
				t.Fatalf("queued automatic Agent Node started before the occupying Agent was released")
			default:
				t.Fatalf("unexpected automatic start %v", started)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Scripts did not start concurrently while Agent capacity was saturated: %v", seenScripts)
		}
	}
	testsetup.RequireUntil(t, time.Now().Add(3*time.Second), 10*time.Millisecond, func() bool {
		return hasLiveCurrentNode(authority, firstScript) && hasLiveCurrentNode(authority, secondScript)
	}, "both Script Nodes did not become live before Agent release")

	agentHandle, ok := authority.ExecutionByScope(singleLiveScope(t, authority, agent))
	if !ok {
		t.Fatal("occupying Agent has no exact execution")
	}
	if err := agentHandle.Stop(context.Background()); err != nil {
		t.Fatalf("stop occupying Agent: %v", err)
	}
	select {
	case started := <-runner.started:
		if !started.Equal(queuedAgent) {
			t.Fatalf("queued Agent start = %v, want %v", started, queuedAgent)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued Agent did not start after occupying Agent released")
	}
}

func TestCurrentNodeControllerCloseBroadcastsScriptStopsBeforeJoining(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	const scriptCount = 3
	grace := 250 * time.Millisecond
	script := `trap '' TERM; while :; do sleep 1; done`
	queue := newControllerQueueFixture(t, 1, 1, 1)
	store := queue.store()
	var controller *CurrentNodeController
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{})
	runner := &recordingScriptRunner{
		authority: authority,
		command: sessionruntime.ScriptCommand{
			Path:              shellPath,
			Args:              []string{"-c", script},
			CancellationGrace: &grace,
		},
		started: make(chan workflow.CurrentNodeReference, scriptCount),
	}
	controller = newCurrentNodeControllerForTest(t, store, runner, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close controller: %v", err)
		}
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close authority: %v", err)
		}
	})
	references := make([]workflow.CurrentNodeReference, 0, scriptCount)
	intents := make([]CurrentNodeAutomaticIntent, 0, scriptCount)
	for index := 0; index < scriptCount; index++ {
		reference := queue.tasks[index].reference(t, 0)
		references = append(references, reference)
		intents = append(intents, CurrentNodeAutomaticIntent{
			CurrentNode: reference,
			NodeKind:    workflow.NodeKindScript,
		})
	}
	queue.automaticIntents(controller, intents)
	started := make(map[workflow.CurrentNodeReference]struct{}, scriptCount)
	for len(started) < scriptCount {
		select {
		case reference := <-runner.started:
			started[reference] = struct{}{}
			if len(started) == scriptCount {
				break
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Scripts did not start: %+v", started)
		}
	}
	for _, reference := range references {
		waitForRunningCurrentNode(t, authority, reference)
	}

	closeStarted := time.Now()
	if err := controller.Close(); err != nil {
		t.Fatalf("controller Close: %v", err)
	}
	if elapsed := time.Since(closeStarted); elapsed >= 2*grace {
		t.Fatalf("controller Close took %s for %d Script grace windows, want overlapping shutdown", elapsed, scriptCount)
	}
}
