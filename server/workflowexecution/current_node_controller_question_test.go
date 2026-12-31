package workflowexecution

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"core/server/sessionruntime"
	askquestion "core/server/tools"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/runtimeids"

	"github.com/google/uuid"
)

type failingResolutionPromptFeed struct {
	err error
}

func (failingResolutionPromptFeed) PromptPendingScope(
	sessionruntime.ExecutionScope,
	askquestion.AskQuestionRequest,
	time.Time,
) error {
	return nil
}

func (f failingResolutionPromptFeed) PromptResolvedScope(
	sessionruntime.ExecutionScope,
	string,
) error {
	return f.err
}

func newManualMoveQuestionController(
	t *testing.T,
	authority *sessionruntime.Authority,
) (*CurrentNodeController, *currentNodeControllerStore, workflowstore.ManualMovePreparation, workflow.TaskID) {
	t.Helper()
	fixture := newControllerTaskFixture(t, 1)
	prepared, _ := prepareManualMoveToTerminal(t, fixture.store, fixture.task.ID, fixture.task.WorkflowID)
	store := &currentNodeControllerStore{Store: fixture.store}
	controller := newCurrentNodeControllerForTest(t, store, &countingCurrentNodeRunner{}, authority, 1)
	t.Cleanup(func() {
		if err := controller.Close(); err != nil {
			t.Errorf("close Manual Move controller: %v", err)
		}
	})
	return controller, store, prepared, fixture.task.ID
}

func TestCurrentNodeControllerTaskInterruptClosesWaitingQuestionAndRunningScope(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	fixture := newCurrentNodeQuestionFixture(t)
	question := currentNodeReferenceForControllerTest(t, "task-running-and-question", "node-question")
	running := currentNodeReferenceForControllerTest(t, "task-running-and-question", "node-running")
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-running-and-question",
		StepID:     uuid.NewString(),
		Question:   "Keep waiting?",
	}
	pending := fixture.startPendingPrompt(t, question, request)
	fixture.waitForPendingPrompt(t, question.TaskID, string(request.ToolCallID))
	t.Cleanup(func() {
		pending.handle.RequestStop()
		_ = pending.handle.Wait(context.Background())
	})

	runningHandle := startLiveTestWorkflowScript(t, fixture.authority, running, sessionruntime.DetachedScriptExecutionRequest{
		Command: sessionruntime.ScriptCommand{
			Path: shellPath,
			Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 1; done"},
		},
	})
	waitForRunningCurrentNode(t, fixture.authority, running)

	if err := fixture.controller.Interrupt(context.Background(), InterruptSelector{TaskID: running.TaskID}); err != nil {
		t.Fatalf("Task Interrupt: %v", err)
	}
	if _, live := fixture.authority.ExecutionByScope(runningHandle.Scope().ID()); live {
		t.Fatal("Task Interrupt left the actively executing Script live")
	}
	if _, live := fixture.authority.ExecutionByScope(pending.handle.Scope().ID()); live {
		t.Fatal("Task Interrupt left the waiting Question live")
	}
	select {
	case result := <-pending.result:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("waiting Question result = %v, want context cancellation", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Task Interrupt did not cancel the waiting Question")
	}
	if err := fixture.controller.EnsureTaskQuiescent(running.TaskID); err != nil {
		t.Fatalf("quiescence after Task Interrupt: %v", err)
	}
	if _, interrupted := fixture.store.interruption(question); !interrupted {
		t.Fatal("Task Interrupt did not persist interruption for the waiting Question")
	}
	if _, interrupted := fixture.store.interruption(running); !interrupted {
		t.Fatal("Task Interrupt did not persist interruption for the running Script")
	}
}

func TestCurrentNodeControllerTaskInterruptClosesDurablyInterruptedWaitingQuestion(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-interrupted-question", "node-question")
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-interrupted-question",
		StepID:     uuid.NewString(),
		Question:   "Keep waiting?",
	}
	pending := fixture.startPendingPrompt(t, reference, request)
	fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))
	t.Cleanup(func() {
		pending.handle.RequestStop()
		_ = pending.handle.Wait(context.Background())
	})
	fixture.store.currentNodes = []workflow.CurrentNode{{
		Reference: reference,
		SessionID: &pending.sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{
			State: workflow.CurrentNodeSchedulingInterrupted,
		},
	}}

	if err := fixture.controller.Interrupt(
		context.Background(),
		InterruptSelector{TaskID: reference.TaskID},
	); err != nil {
		t.Fatalf("Interrupt durably interrupted waiting Question: %v", err)
	}
	if _, live := fixture.authority.ExecutionByScope(pending.handle.Scope().ID()); live {
		t.Fatal("Interrupt left the waiting Question live")
	}
	select {
	case result := <-pending.result:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("waiting Question result = %v, want context cancellation", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Interrupt did not cancel the waiting Question")
	}
	if err := fixture.controller.EnsureTaskQuiescent(reference.TaskID); err != nil {
		t.Fatalf("quiescence after waiting Question interrupt: %v", err)
	}
}

func TestCurrentNodeControllerTaskInterruptClosesDurablyInterruptedPendingApproval(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-interrupted-approval", "node-approval")
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-interrupted-approval",
		StepID:     uuid.NewString(),
		Question:   "Approve?",
		Approval:   true,
	}
	pending := fixture.startPendingPrompt(t, reference, request)
	fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))
	t.Cleanup(func() {
		pending.handle.RequestStop()
		_ = pending.handle.Wait(context.Background())
	})
	fixture.store.currentNodes = []workflow.CurrentNode{{
		Reference: reference,
		SessionID: &pending.sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{
			State: workflow.CurrentNodeSchedulingInterrupted,
		},
	}}

	if err := fixture.controller.Interrupt(
		context.Background(),
		InterruptSelector{TaskID: reference.TaskID},
	); err != nil {
		t.Fatalf("Interrupt durably interrupted pending Approval: %v", err)
	}
	if _, live := fixture.authority.ExecutionByScope(pending.handle.Scope().ID()); live {
		t.Fatal("Interrupt left the pending Approval live")
	}
	select {
	case result := <-pending.result:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("pending Approval result = %v, want context cancellation", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Interrupt did not cancel the pending Approval")
	}
	if err := fixture.controller.EnsureTaskQuiescent(reference.TaskID); err != nil {
		t.Fatalf("quiescence after pending Approval interrupt: %v", err)
	}
}

func TestCurrentNodeControllerArbitratesPendingApproval(t *testing.T) {
	for _, test := range []struct {
		name, id                  string
		manualMove, approvalFirst bool
	}{
		{"Task Interrupt/Approval first", "task-approval-first", false, true},
		{"Task Interrupt/operation first", "task-operation-first", false, false},
		{"Manual Move/Approval first", "move-approval-first", true, true},
		{"Manual Move/operation first", "move-operation-first", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			feed := &currentNodeApprovalFeed{resolutionStarted: make(chan string, 1), resolutionRelease: make(chan struct{})}
			t.Cleanup(feed.release)
			fixture := newCurrentNodeQuestionFixtureWithPromptFeed(t, feed)
			taskID := workflow.TaskID(test.id)
			moveController := fixture.controller
			var movePreparation workflowstore.ManualMovePreparation
			if test.manualMove {
				moveController, _, movePreparation, taskID = newManualMoveQuestionController(t, fixture.authority)
			}
			reference := currentNodeReferenceForControllerTest(t, string(taskID), "node-approval")
			request := askquestion.AskQuestionRequest{
				ToolCallID: runtimeids.ToolCallID("approval-" + test.id), StepID: uuid.NewString(), Question: "Allow access?", Approval: true,
				ApprovalOptions: []askquestion.AskQuestionApprovalOption{{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce}},
			}
			stepID, err := runtimeids.ParseStepID(request.StepID)
			if err != nil {
				t.Fatalf("ParseStepID: %v", err)
			}
			pending := fixture.startPendingPrompt(t, reference, request)
			fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))
			t.Cleanup(func() { _ = pending.handle.Stop(context.Background()) })

			var sibling sessionruntime.ExecutionHandle
			if !test.manualMove && test.approvalFirst {
				shellPath, lookupErr := exec.LookPath("sh")
				if lookupErr != nil {
					t.Skipf("sh executable unavailable: %v", lookupErr)
				}
				siblingReference := currentNodeReferenceForControllerTest(t, test.id, "node-running-sibling")
				sibling = startLiveTestWorkflowScript(t, fixture.authority, siblingReference, sessionruntime.DetachedScriptExecutionRequest{
					Command: sessionruntime.ScriptCommand{Path: shellPath, Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 1; done"}},
				})
				waitForRunningCurrentNode(t, fixture.authority, siblingReference)
				t.Cleanup(func() { _ = sibling.Stop(context.Background()) })
			}

			answerDone := make(chan currentNodeApprovalAnswerResult, 1)
			submitAnswer := func() {
				results, answerErr := fixture.authority.ResolvePromptBatch(context.Background(), pending.sessionID, stepID, []sessionruntime.PromptAnswerCommand{{
					ToolCallID: runtimeids.ToolCallID(request.ToolCallID),
					Payload:    sessionruntime.PromptApprovalAnswerCommand{Answer: askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce}},
				}})
				answerDone <- currentNodeApprovalAnswerResult{results: results, err: answerErr}
			}
			operationDone := make(chan error, 1)
			operation := func() error {
				if test.manualMove {
					_, err := moveController.ManualMove(context.Background(), movePreparation, nil)
					return err
				}
				return fixture.controller.Interrupt(context.Background(), InterruptSelector{TaskID: reference.TaskID})
			}

			if test.approvalFirst {
				go submitAnswer()
				feed.waitForResolution(t, string(request.ToolCallID))
				go func() { operationDone <- operation() }()
				select {
				case err := <-operationDone:
					t.Fatalf("operation completed before Approval finalization: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
			} else {
				go func() { operationDone <- operation() }()
				feed.waitForResolution(t, string(request.ToolCallID))
				go submitAnswer()
				select {
				case answer := <-answerDone:
					t.Fatalf("Approval completed before operation finalization: %+v", answer)
				case <-time.After(100 * time.Millisecond):
				}
			}
			feed.release()

			var consumer currentNodePromptResult
			select {
			case consumer = <-pending.result:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Approval consumer")
			}
			if test.approvalFirst {
				approval, ok := consumer.resolution.(askquestion.AskQuestionApproval)
				if consumer.err != nil || !ok || approval.Decision != askquestion.AskQuestionApprovalDecisionAllowOnce || approval.Commentary != nil {
					t.Fatalf("Approval consumer result = (%+v, %v), want Allow once", consumer.resolution, consumer.err)
				}
			} else if !errors.Is(consumer.err, context.Canceled) || consumer.resolution != nil {
				t.Fatalf("operation-first Approval consumer = (%+v, %v), want cancellation", consumer.resolution, consumer.err)
			}

			var answer currentNodeApprovalAnswerResult
			select {
			case answer = <-answerDone:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for Approval answer")
			}
			wantOutcome := sessionruntime.PromptAnswerOutcomeSkipped
			if test.approvalFirst {
				wantOutcome = sessionruntime.PromptAnswerOutcomeResolved
			}
			if answer.err != nil || len(answer.results) != 1 || answer.results[0].ToolCallID != runtimeids.ToolCallID(request.ToolCallID) || answer.results[0].Outcome != wantOutcome {
				t.Fatalf("Approval answer = (%+v, %v), want %s", answer.results, answer.err, wantOutcome)
			}
			select {
			case operationErr := <-operationDone:
				if operationErr != nil {
					t.Fatalf("workflow operation: %v", operationErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for workflow operation")
			}
			if sibling != nil {
				if _, live := fixture.authority.ExecutionByScope(sibling.Scope().ID()); live {
					t.Fatal("Task Interrupt left the running sibling live")
				}
			}
			if count := feed.resolved.Load(); count != 1 {
				t.Fatalf("Approval resolution publications = %d, want 1", count)
			}
		})
	}
}

type currentNodeApprovalAnswerResult struct {
	results []sessionruntime.PromptAnswerResult
	err     error
}

type currentNodeApprovalFeed struct {
	resolutionStarted chan string
	resolutionRelease chan struct{}
	releaseOnce       sync.Once
	resolved          atomic.Int32
}

func (*currentNodeApprovalFeed) PromptPendingScope(sessionruntime.ExecutionScope, askquestion.AskQuestionRequest, time.Time) error {
	return nil
}

func (f *currentNodeApprovalFeed) PromptResolvedScope(_ sessionruntime.ExecutionScope, toolCallID string) error {
	f.resolutionStarted <- toolCallID
	<-f.resolutionRelease
	f.resolved.Add(1)
	return nil
}

func (f *currentNodeApprovalFeed) waitForResolution(t *testing.T, toolCallID string) {
	t.Helper()
	select {
	case got := <-f.resolutionStarted:
		if got != toolCallID {
			t.Fatalf("resolved Tool Call ID = %q, want %q", got, toolCallID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Approval resolution publication")
	}
}

func (f *currentNodeApprovalFeed) release() {
	f.releaseOnce.Do(func() { close(f.resolutionRelease) })
}

func TestCurrentNodeControllerManualMoveCancelsWaitingQuestionAndStopsSibling(t *testing.T) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh executable unavailable: %v", err)
	}
	fixture := newCurrentNodeQuestionFixture(t)
	controller, manualStore, prepared, taskID := newManualMoveQuestionController(t, fixture.authority)
	question := currentNodeReferenceForControllerTest(t, string(taskID), "node-question")
	running := currentNodeReferenceForControllerTest(t, string(taskID), "node-running")
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-manual-move-question",
		StepID:     uuid.NewString(),
		Question:   "Keep waiting?",
	}
	pending := fixture.startPendingPrompt(t, question, request)
	fixture.waitForPendingPrompt(t, question.TaskID, string(request.ToolCallID))
	t.Cleanup(func() {
		pending.handle.RequestStop()
		_ = pending.handle.Wait(context.Background())
	})
	runningHandle := startLiveTestWorkflowScript(t, fixture.authority, running, sessionruntime.DetachedScriptExecutionRequest{
		Command: sessionruntime.ScriptCommand{
			Path: shellPath,
			Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 1; done"},
		},
	})
	waitForRunningCurrentNode(t, fixture.authority, running)

	if _, err := controller.ManualMove(context.Background(), prepared, nil); err != nil {
		t.Fatalf("ManualMove: %v", err)
	}
	if _, live := fixture.authority.ExecutionByScope(runningHandle.Scope().ID()); live {
		t.Fatal("manual move left the running sibling live")
	}
	if _, live := fixture.authority.ExecutionByScope(pending.handle.Scope().ID()); live {
		t.Fatal("manual move left the waiting Question live")
	}
	select {
	case result := <-pending.result:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("waiting Question result = %v, want context cancellation", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manual move did not cancel the waiting Question")
	}
	if _, interrupted := manualStore.interruption(running); !interrupted {
		t.Fatal("manual move did not persist the sibling interruption")
	}
	if _, interrupted := manualStore.interruption(question); !interrupted {
		t.Fatal("manual move did not persist the waiting Question interruption")
	}
}

func TestCurrentNodeControllerManualMoveCleansUpAfterQuestionResolutionPublicationFailure(t *testing.T) {
	publicationFailure := errors.New("publish Question resolution")
	fixture := newCurrentNodeQuestionFixtureWithPromptFeed(
		t,
		failingResolutionPromptFeed{err: publicationFailure},
	)
	controller, manualStore, prepared, taskID := newManualMoveQuestionController(t, fixture.authority)
	reference := currentNodeReferenceForControllerTest(
		t,
		string(taskID),
		"node-question",
	)
	request := askquestion.AskQuestionRequest{
		ToolCallID: "ask-manual-move-publication-failure",
		StepID:     uuid.NewString(),
		Question:   "Keep waiting?",
	}
	pending := fixture.startPendingPrompt(t, reference, request)
	fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))
	t.Cleanup(func() {
		pending.handle.RequestStop()
		_ = pending.handle.Wait(context.Background())
	})

	_, err := controller.ManualMove(context.Background(), prepared, nil)
	if !errors.Is(err, publicationFailure) {
		t.Fatalf("ManualMove error = %v, want publication failure", err)
	}
	if _, live := fixture.authority.ExecutionByScope(pending.handle.Scope().ID()); live {
		t.Fatal("manual move publication failure left the waiting Question live")
	}
	select {
	case result := <-pending.result:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("waiting Question result = %v, want context cancellation", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manual move publication failure did not cancel the waiting Question")
	}
	if _, interrupted := manualStore.interruption(reference); !interrupted {
		t.Fatal("manual move publication failure did not persist interruption")
	}
	if _, err := controller.ManualMove(context.Background(), prepared, nil); err != nil {
		t.Fatalf("second Manual Move remained fenced: %v", err)
	}
}

func TestCurrentNodeControllerAnswersOnlyDurablyBoundExactPromptScope(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-question", "node-question")
	request := askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(uuid.NewString()),
		StepID:     uuid.NewString(),
		Question:   "Proceed?",
	}
	pending := fixture.startPendingPrompt(t, reference, request)
	fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))

	outcome, err := fixture.answerPromptBatch(
		context.Background(),
		pending,
		request.StepID,
		"different-ask-id",
		currentNodeQuestionAnswer("yes"),
	)
	if err != nil || outcome != sessionruntime.PromptAnswerOutcomeSkipped {
		t.Fatalf("unknown prompt batch = (%q, %v), want skipped", outcome, err)
	}
	outcome, err = fixture.answerPromptBatch(
		context.Background(),
		pending,
		request.StepID,
		string(request.ToolCallID),
		currentNodeQuestionAnswer("yes"),
	)
	if err != nil || outcome != sessionruntime.PromptAnswerOutcomeResolved {
		t.Fatalf("exact prompt batch = (%q, %v), want resolved", outcome, err)
	}
	select {
	case result := <-pending.result:
		if result.err != nil || result.resolution == nil {
			t.Fatalf("prompt result = %+v, want exact successful answer", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prompt response")
	}
	if err := pending.handle.Wait(context.Background()); err != nil {
		t.Fatalf("wait prompt execution: %v", err)
	}
	if calls := fixture.store.bindingCalls(); len(calls) != 0 {
		t.Fatalf("batch answer consulted Workflow durable bindings: %+v", calls)
	}
}

func TestCurrentNodeControllerReleasesTaskMutationLaneAfterAcceptingAnswer(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-question-permit", "node-question")
	firstID := uuid.NewString()
	secondID := uuid.NewString()
	stepID := uuid.NewString()
	first := askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(firstID),
		StepID:     stepID,
		Origin:     askquestion.AskQuestionOriginModelTool,
		Question:   "First?",
		QuestionBatch: &askquestion.AskQuestionBatchMetadata{
			Origin:           askquestion.AskQuestionOriginModelTool,
			StepID:           stepID,
			ToolCallID:       runtimeids.ToolCallID(firstID),
			BatchToolCallIDs: []string{firstID, secondID},
			CandidateOrdinal: 0,
		},
	}
	second := first
	second.ToolCallID = runtimeids.ToolCallID(secondID)
	second.Question = "Second?"
	second.QuestionBatch = &askquestion.AskQuestionBatchMetadata{
		Origin:           first.QuestionBatch.Origin,
		StepID:           stepID,
		ToolCallID:       runtimeids.ToolCallID(secondID),
		BatchToolCallIDs: []string{firstID, secondID},
		CandidateOrdinal: 1,
	}
	firstResult := make(chan currentNodePromptResult, 1)
	secondResult := make(chan currentNodePromptResult, 1)
	allowSuccessor := make(chan struct{}, 1)
	t.Cleanup(func() {
		select {
		case allowSuccessor <- struct{}{}:
		default:
		}
	})
	handle, sessionID := fixture.startQuestionExecution(t, reference, func(ctx context.Context, scope sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
		resolution, err := fixture.authority.AwaitPromptResolution(ctx, scope.ID(), first)
		firstResult <- currentNodePromptResult{resolution: resolution, err: err}
		if err != nil {
			return err
		}
		<-allowSuccessor
		resolution, err = fixture.authority.AwaitPromptResolution(ctx, scope.ID(), second)
		secondResult <- currentNodePromptResult{resolution: resolution, err: err}
		return err
	})
	fixture.waitForPendingPrompt(t, reference.TaskID, firstID)
	independentReference := currentNodeReferenceForControllerTest(t, "task-question-independent", "node-question")
	independentRequest := askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(uuid.NewString()),
		StepID:     uuid.NewString(),
		Question:   "Independent?",
	}
	independent := fixture.startPendingPrompt(t, independentReference, independentRequest)
	fixture.waitForPendingPrompt(t, independentReference.TaskID, string(independentRequest.ToolCallID))

	answerDone := make(chan error, 1)
	go func() {
		_, err := fixture.answerPromptBatch(
			context.Background(),
			currentNodePendingPrompt{sessionID: sessionID},
			stepID,
			firstID,
			currentNodeQuestionAnswer("one"),
		)
		answerDone <- err
	}()
	select {
	case result := <-firstResult:
		if result.err != nil || result.resolution == nil {
			t.Fatalf("first prompt result = %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for accepted first answer")
	}

	independentDone := make(chan error, 1)
	go func() {
		_, err := fixture.answerPromptBatch(
			context.Background(),
			independent,
			independentRequest.StepID,
			string(independentRequest.ToolCallID),
			currentNodeQuestionAnswer("independent"),
		)
		independentDone <- err
	}()
	select {
	case err := <-independentDone:
		if err != nil {
			t.Fatalf("independent AnswerWorkflowQuestion: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("accepted answer blocked an independent workflow question while waiting for its successor")
	}
	select {
	case result := <-independent.result:
		if result.err != nil || result.resolution == nil {
			t.Fatalf("independent prompt result = %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for independent prompt response")
	}
	if err := independent.handle.Wait(context.Background()); err != nil {
		t.Fatalf("wait independent prompt execution: %v", err)
	}
	select {
	case err := <-answerDone:
		if err != nil {
			t.Fatalf("first prompt batch: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prompt batch waited for prepared successor")
	}

	allowSuccessor <- struct{}{}
	fixture.waitForPendingPrompt(t, reference.TaskID, secondID)
	outcome, err := fixture.answerPromptBatch(
		context.Background(),
		currentNodePendingPrompt{sessionID: sessionID},
		stepID,
		secondID,
		currentNodeQuestionAnswer("two"),
	)
	if err != nil || outcome != sessionruntime.PromptAnswerOutcomeResolved {
		t.Fatalf("second prompt batch = (%q, %v), want resolved", outcome, err)
	}
	select {
	case result := <-secondResult:
		if result.err != nil || result.resolution == nil {
			t.Fatalf("second prompt result = %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second prompt response")
	}
	if err := handle.Wait(context.Background()); err != nil {
		t.Fatalf("wait prompt execution: %v", err)
	}
}

func TestCurrentNodeControllerMalformedPreparedBatchResolvesAwaiterWithInvariantError(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-question-invalid-batch", "node-question")
	request := askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(uuid.NewString()),
		StepID:     uuid.NewString(),
		Origin:     askquestion.AskQuestionOriginModelTool,
		Question:   "Proceed?",
		QuestionBatch: &askquestion.AskQuestionBatchMetadata{
			Origin:           askquestion.AskQuestionOriginModelTool,
			StepID:           uuid.NewString(),
			ToolCallID:       runtimeids.ToolCallID(uuid.NewString()),
			BatchToolCallIDs: []string{uuid.NewString()},
			CandidateOrdinal: 0,
		},
	}
	pending := fixture.startPendingPrompt(t, reference, request)
	fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))

	_, err := fixture.answerPromptBatch(
		context.Background(),
		pending,
		request.StepID,
		string(request.ToolCallID),
		currentNodeQuestionAnswer("yes"),
	)
	var invariantErr sessionruntime.PromptBatchInvariantError
	if !errors.As(err, &invariantErr) {
		t.Fatalf("AnswerWorkflowQuestion error = %v, want PromptBatchInvariantError", err)
	}
	select {
	case result := <-pending.result:
		t.Fatalf("malformed batch mutated pending prompt: %+v", result)
	default:
	}
	if count := fixture.pendingPromptCount(reference.TaskID, string(request.ToolCallID)); count != 1 {
		t.Fatalf("malformed batch retained %d pending prompts, want 1", count)
	}
	if err := pending.handle.Stop(context.Background()); err != nil {
		t.Fatalf("stop pending prompt: %v", err)
	}
	select {
	case result := <-pending.result:
		if !errors.Is(result.err, context.Canceled) {
			t.Fatalf("stopped prompt result error = %v, want cancellation", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stopped prompt")
	}
}

func TestCurrentNodeControllerRejectsOwnershipMismatchWithoutPromptDelivery(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	reference := currentNodeReferenceForControllerTest(t, "task-question-mismatch", "node-question")
	request := askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(uuid.NewString()),
		StepID:     uuid.NewString(),
		Question:   "Proceed?",
	}
	pending := fixture.startPendingPrompt(t, reference, request)
	fixture.waitForPendingPrompt(t, reference.TaskID, string(request.ToolCallID))
	fixture.store.setBindingError(workflowstore.ErrSessionNotCurrentWorkflowNode)

	outcome, err := fixture.answerPromptBatch(
		context.Background(),
		pending,
		request.StepID,
		string(request.ToolCallID),
		currentNodeQuestionAnswer("yes"),
	)
	if err != nil || outcome != sessionruntime.PromptAnswerOutcomeResolved {
		t.Fatalf("prompt batch = (%q, %v), want resolved", outcome, err)
	}
	select {
	case result := <-pending.result:
		if result.err != nil || result.resolution == nil {
			t.Fatalf("prompt result = %+v, want exact successful answer", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for prompt response")
	}
	if err := pending.handle.Wait(context.Background()); err != nil {
		t.Fatalf("wait prompt execution: %v", err)
	}
	if calls := fixture.store.bindingCalls(); len(calls) != 0 {
		t.Fatalf("batch answer consulted Workflow durable bindings: %+v", calls)
	}
}

func TestCurrentNodeControllerRejectsAmbiguousPromptScope(t *testing.T) {
	fixture := newCurrentNodeQuestionFixture(t)
	taskID := workflow.TaskID("task-question-ambiguous")
	request := askquestion.AskQuestionRequest{
		ToolCallID: runtimeids.ToolCallID(uuid.NewString()),
		StepID:     uuid.NewString(),
		Question:   "Proceed?",
	}
	first := fixture.startPendingPrompt(t, currentNodeReferenceForControllerTest(t, string(taskID), "node-question-a"), request)
	fixture.waitForPendingPrompt(t, taskID, string(request.ToolCallID))
	second := fixture.startPendingPrompt(t, currentNodeReferenceForControllerTest(t, string(taskID), "node-question-b"), request)
	fixture.waitForAmbiguousPendingPrompt(t, taskID, string(request.ToolCallID))

	if count := fixture.pendingPromptCount(taskID, string(request.ToolCallID)); count != 2 {
		t.Fatalf("matching pending prompts = %d, want 2 exact executions", count)
	}
	if calls := fixture.store.bindingCalls(); len(calls) != 0 {
		t.Fatalf("ambiguous prompt checked durable bindings = %+v, want none", calls)
	}
	for _, pending := range []currentNodePendingPrompt{first, second} {
		select {
		case result := <-pending.result:
			t.Fatalf("ambiguous prompt delivered response %+v", result)
		default:
		}
		if err := pending.handle.Stop(context.Background()); err != nil {
			t.Fatalf("stop ambiguous prompt execution: %v", err)
		}
		select {
		case result := <-pending.result:
			if !errors.Is(result.err, context.Canceled) {
				t.Fatalf("ambiguous prompt result error = %v, want cancellation", result.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for canceled ambiguous prompt")
		}
	}
}
