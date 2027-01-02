package workflowsvc

import (
	"context"
	"core/internal/testharness/idfixture"
	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/scriptedllm"
	"core/server/authservice"
	"core/server/launch"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/config"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestCompleteWorkflowTaskUsesTheSameHandoffForGatedAndUngatedSuccess(t *testing.T) {
	handoff := workflowstore.CompletionHandoff{
		SourceNodeDisplayName:  "Scope Review",
		DestinationDisplayName: "Implementation",
	}
	for _, test := range []struct {
		name  string
		gated bool
	}{
		{name: "gated", gated: true},
		{name: "ungated"},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := currentNodeCompletionReference(t, "task-"+test.name, "node-agent")
			result := workflowstore.CurrentNodeCompletionResult{Handoff: handoff}
			if test.gated {
				result.PendingApproval = &workflow.PendingApproval{
					ID:     workflow.NewApprovalID(),
					Source: source,
				}
			} else {
				result.Mutation.Removed = []workflow.CurrentNodeReference{source}
			}
			execution := &currentNodeCompletionExecutionStub{sessionResult: result}
			service := currentNodeCompletionService(execution)
			sessionID := runtimeids.NewSessionID()

			response, err := service.CompleteWorkflowTask(context.Background(), &taskpb.CompleteRequest{
				ActorKind:      taskpb.CompleteActorKind_COMPLETE_ACTOR_KIND_AGENT,
				AgentSessionId: proto.String(sessionID.String()),
				StepId:         proto.String(currentNodeCompletionStepID(t).String()),
				TransitionId:   proto.String("done"),
			})
			if err != nil {
				t.Fatalf("CompleteWorkflowTask: %v", err)
			}
			completion := response.GetAgentCompletion()
			if completion == nil {
				t.Fatalf("agent completion response = %+v", response)
			}
			if completion.TaskId != source.TaskID.String() {
				t.Fatalf("task id = %q, want %q", completion.TaskId, source.TaskID)
			}
			if completion.Handoff == nil ||
				completion.Handoff.SourceNodeDisplayName != handoff.SourceNodeDisplayName ||
				completion.Handoff.DestinationDisplayName != handoff.DestinationDisplayName {
				t.Fatalf("handoff = %+v, want %+v", completion.Handoff, handoff)
			}
			encoded, err := protojson.Marshal(completion)
			if err != nil {
				t.Fatalf("marshal agent completion response: %v", err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatalf("decode agent completion response: %v", err)
			}
			if _, exists := fields["pendingApprovalId"]; exists {
				t.Fatalf("agent completion response exposed an Approval ID: %s", encoded)
			}
			if execution.sessionID != sessionID {
				t.Fatalf("completion dispatch = %+v, want live Session completion", execution)
			}
		})
	}
}

func TestCompleteWorkflowTaskReturnsResultDespitePostCommitDiagnostic(t *testing.T) {
	source := currentNodeCompletionReference(t, "task-accepted-diagnostic", "node-agent")
	publicationErr := errors.New("completion event publication failed")
	execution := &currentNodeCompletionExecutionStub{
		sessionResult: workflowstore.CurrentNodeCompletionResult{
			PendingApproval: &workflow.PendingApproval{
				ID:     workflow.NewApprovalID(),
				Source: source,
			},
		},
		sessionDiagnostic: publicationErr,
	}
	response, err := currentNodeCompletionService(execution).CompleteWorkflowTask(
		context.Background(), &taskpb.CompleteRequest{
			ActorKind:      taskpb.CompleteActorKind_COMPLETE_ACTOR_KIND_AGENT,
			AgentSessionId: proto.String(runtimeids.NewSessionID().String()),
			StepId:         proto.String(currentNodeCompletionStepID(t).String()),
			TransitionId:   proto.String("done"),
		},
	)
	if err != nil {
		t.Fatalf("CompleteWorkflowTask: %v", err)
	}
	if response.GetAgentCompletion() == nil || response.GetAgentCompletion().TaskId != source.TaskID.String() {
		t.Fatalf("accepted completion response = %+v, want Task %s", response, source.TaskID)
	}
}

func TestCompleteWorkflowTaskForceDoesNotRecloseTaskInterruptedApproval(t *testing.T) {
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	started := startWorkflowServiceTask(t, ctx, service, task.Summary.Id)
	source := workflowServiceCurrentNodeReference(t, idfixture.ParseTaskID(task.Summary.Id), started.CurrentNodes[0])

	feed := &approvalCompletionFeed{pending: make(chan struct{}, 1), resolutionStarted: make(chan struct{}, 2), resolutionRelease: make(chan struct{})}
	t.Cleanup(feed.release)
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		ConnectionResolver: authservice.NewConnectionResolver(metadataStore.PersistenceRoot(), nil, nil, config.Loaders{}),
		StoreOptions:       metadataStore.AuthoritativeSessionStoreOptions(),
		PromptFeed:         feed,
	})
	controller, err := workflowexecution.NewCurrentNodeController(
		service.store,
		pendingAgentControllerRunner{
			prepare: workflowServiceTestManualMoveAssignments(t, metadataStore),
		},
		authority,
		service.taskMutations,
		workflowexecution.CurrentNodeControllerConfig{AgentConcurrency: 1},
	)
	if err != nil {
		t.Fatalf("NewCurrentNodeController: %v", err)
	}
	execution := &approvalCompletionExecution{manualMoveExecutionStub: newManualMoveExecutionStub(service), controller: controller}
	service.currentNodeExecution = execution
	t.Cleanup(func() {
		if err := errors.Join(controller.Close(), authority.Close(context.Background())); err != nil {
			t.Errorf("close Approval execution: %v", err)
		}
	})

	sessionID := createPersistedWorkflowServiceSession(t, metadataStore, binding)
	descriptor, err := session.NewOpenSessionDescriptor(sessionID)
	if err != nil {
		t.Fatalf("NewOpenSessionDescriptor: %v", err)
	}
	appCfg, err := config.Load(binding.CanonicalRoot, binding.CanonicalRoot, config.LoadOptions{})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	settings := appCfg.Settings
	settings = testsetup.WriteProviderSettings(t, metadataStore.PersistenceRoot(), settings)
	settings.Model = "gpt-6-sol"
	settings.ModelContextWindow = 200_000
	settings.Reviewer.Frequency = "off"
	plan := sessionfixture.WorkspacePlan(t, binding.CanonicalRoot, binding.ProjectID, scriptedllm.NewClient(scriptedllm.Script{}), launch.RuntimeSettings{
		ActiveSettings: settings, QuestionsEnabled: true, AutoCompactionEnabled: true,
	})
	stepID := *currentNodeCompletionStepID(t)
	request := tools.AskQuestionRequest{
		ToolCallID: "force-complete-pending-approval", StepID: stepID.String(), Question: "Allow access?", Approval: true,
		ApprovalOptions: []tools.AskQuestionApprovalOption{{Decision: tools.AskQuestionApprovalDecisionAllowOnce}},
	}
	promptDone := make(chan approvalCompletionAsync[tools.AskQuestionResolution], 1)
	handle, err := authority.StartAgentExecution(ctx, sessionruntime.AgentExecutionRequest{
		Descriptor: descriptor,
		Runtime:    &plan,
		Workflow: &sessionruntime.WorkflowAgentExecution{
			Reference: sessionruntime.WorkflowExecutionRef{ProjectID: binding.ProjectID, WorkflowID: workflowID, CurrentNode: source},
			Config: &workflowruntime.CurrentNodeExecutionConfig{
				PromptContract: workflowruntime.PromptContract{
					Contract:       workflowruntime.CompletionContract{Transitions: []workflow.CompletionTransition{{ID: "next"}}},
					CompletionMode: workflowruntime.CompletionModeTool,
					Instructions:   workflowruntime.TaskInstructions{CurrentNode: source},
				},
				Controller: controller,
			},
		},
		Resource: sessionruntime.OpenAgentResource{},
		Runner: func(runCtx context.Context, scope sessionruntime.ExecutionScope, _ sessionruntime.AgentRuntimeBridge) error {
			resolution, awaitErr := authority.AwaitPromptResolution(runCtx, scope.ID(), request)
			promptDone <- approvalCompletionAsync[tools.AskQuestionResolution]{value: resolution, err: awaitErr}
			return awaitErr
		},
	})
	if err != nil {
		t.Fatalf("StartAgentExecution: %v", err)
	}
	t.Cleanup(func() { _ = handle.Stop(context.Background()) })
	select {
	case <-feed.pending:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pending Approval")
	}

	completionDone := make(chan approvalCompletionAsync[*taskpb.CompleteSuccess], 1)
	go func() {
		response, completeErr := service.CompleteWorkflowTask(ctx, &taskpb.CompleteRequest{
			ActorKind: taskpb.CompleteActorKind_COMPLETE_ACTOR_KIND_USER, Force: true, TaskId: proto.String(task.Summary.Id), TransitionId: proto.String("next"),
			OutputValues: []*taskpb.NamedValue{{Name: "prior_summary", Value: "planned"}},
		})
		completionDone <- approvalCompletionAsync[*taskpb.CompleteSuccess]{value: response, err: completeErr}
	}()
	select {
	case <-feed.resolutionStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Task Interrupt Approval closure")
	}

	commentary := "This stale Approval must not be accepted."
	answerDone := make(chan approvalCompletionAsync[[]sessionruntime.PromptAnswerResult], 1)
	go func() {
		results, resolveErr := authority.ResolvePromptBatch(context.Background(), sessionID, stepID, []sessionruntime.PromptAnswerCommand{{
			ToolCallID: runtimeids.ToolCallID(request.ToolCallID),
			Payload: tools.AskQuestionApproval{
				Decision: tools.AskQuestionApprovalDecisionAllowOnce, Commentary: &commentary,
			},
		}})
		answerDone <- approvalCompletionAsync[[]sessionruntime.PromptAnswerResult]{value: results, err: resolveErr}
	}()
	select {
	case answer := <-answerDone:
		t.Fatalf("stale Approval completed before Task Interrupt closure: %+v", answer)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case result := <-completionDone:
		t.Fatalf("forced completion returned before Task Interrupt closure: %+v", result)
	default:
	}
	feed.release()

	var prompt approvalCompletionAsync[tools.AskQuestionResolution]
	select {
	case prompt = <-promptDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Task-Interrupted Approval")
	}
	if !errors.Is(prompt.err, context.Canceled) || prompt.value != nil {
		t.Fatalf("Task Interrupt Approval = (%+v, %v), want cancellation without commentary", prompt.value, prompt.err)
	}
	var answer approvalCompletionAsync[[]sessionruntime.PromptAnswerResult]
	select {
	case answer = <-answerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for stale Approval answer")
	}
	if answer.err != nil || len(answer.value) != 1 || answer.value[0].Outcome != sessionruntime.PromptAnswerOutcomeSkipped {
		t.Fatalf("stale Approval answer = (%+v, %v), want Skipped", answer.value, answer.err)
	}
	var completion approvalCompletionAsync[*taskpb.CompleteSuccess]
	select {
	case completion = <-completionDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for forced completion")
	}
	if completion.err != nil {
		t.Fatalf("CompleteWorkflowTask: %v", completion.err)
	}
	if completion.value.GetForcedMove() == nil || completion.value.GetForcedMove().TaskId != task.Summary.Id || completion.value.GetForcedMove().TargetNodeId == "" || completion.value.GetForcedMove().Outcome.GetApplied() == nil || completion.value.GetForcedMove().Outcome.GetApplied() == nil || len(completion.value.GetForcedMove().Outcome.GetApplied().CurrentNodes) != 1 {
		t.Fatalf("forced completion response = %+v, want applied move", completion.value.GetForcedMove())
	}
	if execution.manualMoveSelections != 1 {
		t.Fatalf("Manual Move selections = %d, want 1", execution.manualMoveSelections)
	}
	select {
	case <-feed.resolutionStarted:
		t.Fatal("Manual Move republished the Task-Interrupted Approval resolution")
	case <-time.After(50 * time.Millisecond):
	}
}

type approvalCompletionAsync[T any] struct {
	value T
	err   error
}

type approvalCompletionExecution struct {
	*manualMoveExecutionStub
	controller           *workflowexecution.CurrentNodeController
	manualMoveSelections int
}

func (e *approvalCompletionExecution) Interrupt(ctx context.Context, selector workflowexecution.InterruptSelector) error {
	return e.controller.Interrupt(ctx, selector)
}

func (e *approvalCompletionExecution) ManualMove(
	ctx context.Context,
	prepared workflowstore.ManualMovePreparation,
	prepareTarget func(context.Context) (*workflowstore.ExecutionTargetCandidate, error),
) (workflowstore.ManualMoveResult, error) {
	e.manualMoveSelections++
	return e.controller.ManualMove(ctx, prepared, prepareTarget)
}

type approvalCompletionFeed struct {
	pending, resolutionStarted chan struct{}
	resolutionRelease          chan struct{}
	releaseOnce                sync.Once
}

func (f *approvalCompletionFeed) PromptPendingScope(sessionruntime.ExecutionScope, tools.AskQuestionRequest, time.Time) error {
	f.pending <- struct{}{}
	return nil
}

func (f *approvalCompletionFeed) PromptResolvedScope(sessionruntime.ExecutionScope, string) error {
	f.resolutionStarted <- struct{}{}
	<-f.resolutionRelease
	return nil
}

func (f *approvalCompletionFeed) release() {
	f.releaseOnce.Do(func() { close(f.resolutionRelease) })
}

func TestCompleteWorkflowTaskForceReturnsDependencyConfirmationManualMoveOutcome(t *testing.T) {
	ctx, service, binding := newWorkflowServiceTestContext(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	blocker := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	blocked := createDefaultWorkflowServiceTask(t, ctx, service, binding.ProjectID)
	execution := newManualMoveExecutionStub(service)
	service.currentNodeExecution = execution
	startWorkflowServiceTask(t, ctx, service, blocked.Summary.Id)
	execution.calls = nil
	if _, err := service.AddWorkflowTaskDependency(ctx, &taskpb.DependencyAddRequest{
		BlockerTaskId: blocker.Summary.Id,
		BlockedTaskId: blocked.Summary.Id,
	}); err != nil {
		t.Fatalf("AddWorkflowTaskDependency: %v", err)
	}

	response, err := service.CompleteWorkflowTask(ctx, &taskpb.CompleteRequest{
		ActorKind:    taskpb.CompleteActorKind_COMPLETE_ACTOR_KIND_USER,
		Force:        true,
		TaskId:       proto.String(blocked.Summary.Id),
		TransitionId: proto.String("next"),
		OutputValues: []*taskpb.NamedValue{{Name: "prior_summary", Value: "planned"}},
	})
	if err != nil {
		t.Fatalf("CompleteWorkflowTask: %v", err)
	}
	if response.GetForcedMove() == nil ||
		response.GetForcedMove().TaskId != blocked.Summary.Id ||
		response.GetForcedMove().TargetNodeId == "" ||
		response.GetForcedMove().Outcome.GetDependencyConfirmationRequired() == nil ||
		response.GetForcedMove().Outcome.GetDependencyConfirmationRequired().UnsatisfiedDependencyCount != 1 {
		t.Fatalf("forced completion response = %+v", response)
	}
	if !reflect.DeepEqual(execution.calls, []string{"interrupt"}) {
		t.Fatalf("forced completion operations = %v, want Interrupt before dependency outcome", execution.calls)
	}
}

func TestCompleteWorkflowTaskMapsMissingLiveSourceFailure(t *testing.T) {
	sessionID := runtimeids.NewSessionID()
	execution := &currentNodeCompletionExecutionStub{sessionErr: sessionruntime.ErrExecutionNoLongerLive}
	_, err := currentNodeCompletionService(execution).CompleteWorkflowTask(context.Background(), &taskpb.CompleteRequest{
		ActorKind:      taskpb.CompleteActorKind_COMPLETE_ACTOR_KIND_AGENT,
		AgentSessionId: proto.String(sessionID.String()),
		StepId:         proto.String(currentNodeCompletionStepID(t).String()),
		TransitionId:   proto.String("done"),
	})
	if !errors.Is(err, serverapi.ErrWorkflowTaskCompleteTargetNotFound) {
		t.Fatalf("live completion error = %v, want target-not-found", err)
	}
}

func currentNodeCompletionService(execution *currentNodeCompletionExecutionStub) *Service {
	return &Service{
		readModels:           ReadModels{TaskDetail: currentNodeCompletionUnavailableTaskDetail{}},
		currentNodeExecution: execution,
	}
}

func currentNodeCompletionStepID(t *testing.T) *runtimeids.StepID {
	t.Helper()
	value, err := runtimeids.ParseStepID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatalf("parse Step ID: %v", err)
	}
	return &value
}

type currentNodeCompletionUnavailableTaskDetail struct{}

func (currentNodeCompletionUnavailableTaskDetail) GetTask(context.Context, runtimeids.TaskID) (*taskpb.TaskDetail, error) {
	return &taskpb.TaskDetail{}, errors.New("task detail unavailable")
}

func (currentNodeCompletionUnavailableTaskDetail) GetTaskByProjectShortID(context.Context, string, string) (*taskpb.TaskDetail, error) {
	return &taskpb.TaskDetail{}, errors.New("task detail unavailable")
}

func (currentNodeCompletionUnavailableTaskDetail) ListCurrentNodes(context.Context, runtimeids.TaskID) ([]workflow.CurrentNode, error) {
	return nil, errors.New("current nodes unavailable")
}

func (currentNodeCompletionUnavailableTaskDetail) GetTaskByShortID(context.Context, string) (*taskpb.TaskDetail, error) {
	return &taskpb.TaskDetail{}, errors.New("task detail unavailable")
}

func currentNodeCompletionReference(t *testing.T, taskID, nodeID string) workflow.CurrentNodeReference {
	t.Helper()
	reference, err := workflow.NewCurrentNodeReference(idfixture.TaskID(taskID), workflow.NodeID(nodeID), nil)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference: %v", err)
	}
	return reference
}

type currentNodeCompletionExecutionStub struct {
	store                 *workflowstore.Store
	promoted              []workflow.CurrentNode
	promotionHandled      bool
	promotionErr          error
	resumePreflight       workflowexecution.TaskResumePreflight
	sessionID             runtimeids.SessionID
	sessionResult         workflowstore.CurrentNodeCompletionResult
	sessionDiagnostic     error
	sessionErr            error
	manualMoveAssignments func(context.Context, []workflowstore.CurrentNodeStartContext) ([]workflowstore.PlannedCurrentNodeSession, error)
}

func (s *currentNodeCompletionExecutionStub) RunTaskResume(ctx context.Context, _ runtimeids.TaskID, operation func(context.Context) error) error {
	return operation(ctx)
}

func (s *currentNodeCompletionExecutionStub) PromoteConcurrencyQueuedTask(
	context.Context,
	runtimeids.TaskID,
) ([]workflow.CurrentNode, bool, error) {
	return append([]workflow.CurrentNode(nil), s.promoted...), s.promotionHandled, s.promotionErr
}

func (s *currentNodeCompletionExecutionStub) PreflightTaskResume(
	_ context.Context,
	taskID runtimeids.TaskID,
) (workflowexecution.TaskResumePreflight, error) {
	if s.resumePreflight.Outcome == "" {
		return workflowexecution.TaskResumePreflight{}, errors.New("unexpected task resume preflight")
	}
	preflight := s.resumePreflight
	preflight.CurrentNodes = append([]workflow.CurrentNode(nil), preflight.CurrentNodes...)
	for index := range preflight.CurrentNodes {
		preflight.CurrentNodes[index].Reference.TaskID = taskID
	}
	return preflight, nil
}

func (s *currentNodeCompletionExecutionStub) StartTask(
	ctx context.Context,
	taskID runtimeids.TaskID,
	candidate *workflowstore.ExecutionTargetCandidate,
) (workflowstore.StartTaskResult, error) {
	if s.store == nil {
		return workflowstore.StartTaskResult{}, errors.New("workflow store is required")
	}
	plan, err := s.store.PlanTaskStart(ctx, taskID, candidate)
	if err != nil {
		return workflowstore.StartTaskResult{}, err
	}
	sessions, err := s.manualMoveAssignments(ctx, plan.StartContexts())
	if err != nil {
		return workflowstore.StartTaskResult{}, err
	}
	return s.store.CommitTaskStart(ctx, plan, sessions)
}

func (s *currentNodeCompletionExecutionStub) ResumeTask(context.Context, runtimeids.TaskID, *workflowstore.ExecutionTargetCandidate) (workflowexecution.TaskResumeResult, error) {
	return workflowexecution.TaskResumeResult{}, errors.New("unexpected task resume")
}

func (s *currentNodeCompletionExecutionStub) ApplyPendingApproval(ctx context.Context, approvalID workflow.ApprovalID) (workflowstore.PendingApprovalApplyResult, error) {
	if s.store == nil {
		return workflowstore.PendingApprovalApplyResult{}, errors.New("workflow store is required")
	}
	plan, err := s.store.PlanPendingApproval(ctx, approvalID)
	if err != nil {
		return workflowstore.PendingApprovalApplyResult{}, err
	}
	sessions, err := s.manualMoveAssignments(ctx, plan.StartContexts())
	if err != nil {
		return workflowstore.PendingApprovalApplyResult{}, err
	}
	return s.store.CommitPendingApproval(ctx, plan, sessions)
}

func (s *currentNodeCompletionExecutionStub) Interrupt(context.Context, workflowexecution.InterruptSelector) error {
	return nil
}

func (*currentNodeCompletionExecutionStub) StartTaskOperation(ctx context.Context, operation func(context.Context) error) (<-chan error, error) {
	done := make(chan error, 1)
	go func() {
		done <- operation(context.WithoutCancel(ctx))
	}()
	return done, nil
}

func (s *currentNodeCompletionExecutionStub) ManualMove(
	context.Context,
	workflowstore.ManualMovePreparation,
	func(context.Context) (*workflowstore.ExecutionTargetCandidate, error),
) (workflowstore.ManualMoveResult, error) {
	return workflowstore.ManualMoveResult{}, errors.New("Manual Move requires a real Current Node controller")
}

func (*currentNodeCompletionExecutionStub) EnsureTaskQuiescent(runtimeids.TaskID) error {
	return nil
}

func (s *currentNodeCompletionExecutionStub) CompleteSessionCurrentNode(
	_ context.Context,
	sessionID runtimeids.SessionID,
	_ runtimeids.StepID,
	_ string,
	_ map[string]string,
	_ string,
) (workflowruntime.CompletionResult, error) {
	s.sessionID = sessionID
	if s.sessionErr != nil {
		return workflowruntime.CompletionResult{}, s.sessionErr
	}
	return workflowruntime.CompletionResult{
		CommittedResult: s.sessionResult,
		Diagnostic:      s.sessionDiagnostic,
	}, nil
}
