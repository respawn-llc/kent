package workflowsvc

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"core/internal/testharness/workflowfixture"
	"core/server/workflow"
	"core/server/workflowstore"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNormalizeTaskObservationErrorClassifiesClosedEventStream(t *testing.T) {
	err := normalizeTaskObservationError(io.EOF)
	if !errors.Is(err, serverapi.ErrStreamFailed) {
		t.Fatalf("normalized error = %v, want stream failure", err)
	}
	if errors.Is(err, io.EOF) {
		t.Fatalf("normalized error = %v, must not remain raw EOF", err)
	}
}

func TestObserveWorkflowTaskPendingApprovalReadFailureHasStableClassification(t *testing.T) {
	_, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	service.readModels = ReadModels{
		Definitions: observationDefinitionStub{},
		TaskDetail: observationTaskDetailStub{detail: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{
				Id: "task-1", ProjectId: binding.ProjectID, WorkflowId: runtimeids.NewWorkflowID().String(),
			},
			Status: &taskpb.TaskStatus{Kind: taskpb.TaskStatusKind_TASK_STATUS_KIND_WAITING_APPROVAL},
		}},
	}
	request := &taskpb.ObserveRequest{
		TaskId: "task-1", ProjectId: binding.ProjectID,
		Mode:           taskpb.ObservationMode_OBSERVATION_MODE_WAIT,
		ApprovalPolicy: taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_REPORT,
	}
	canceledContext, cancel := context.WithCancel(t.Context())
	cancel()
	response, ready, err := service.observeWorkflowTask(canceledContext, request)
	if response != nil || ready || !errors.Is(err, context.Canceled) || errors.Is(err, serverapi.ErrWorkflowTaskApprovalReadFailed) {
		t.Fatalf("canceled observation = %+v, ready=%v, err=%v; want request cancellation", response, ready, err)
	}
	if err := metadataStore.DB().Close(); err != nil {
		t.Fatalf("close workflow database: %v", err)
	}

	response, ready, err = service.observeWorkflowTask(t.Context(), request)
	if response != nil || ready || !errors.Is(err, serverapi.ErrWorkflowTaskApprovalReadFailed) {
		t.Fatalf("observation = %+v, ready=%v, err=%v; want classified Approval read failure", response, ready, err)
	}
	if err.Error() != serverapi.ErrWorkflowTaskApprovalReadFailed.Error() {
		t.Fatalf("observation error = %q; want stable classification without database details", err)
	}
}

type observationTaskDetailStub struct {
	detail *taskpb.TaskDetail
	nodes  []workflow.CurrentNode
}

func (s observationTaskDetailStub) GetTask(context.Context, string) (*taskpb.TaskDetail, error) {
	return s.detail, nil
}

func (s observationTaskDetailStub) GetTaskByProjectShortID(context.Context, string, string) (*taskpb.TaskDetail, error) {
	return s.detail, nil
}

func (s observationTaskDetailStub) GetTaskByShortID(context.Context, string) (*taskpb.TaskDetail, error) {
	return s.detail, nil
}

func (s observationTaskDetailStub) ListCurrentNodes(context.Context, string) ([]workflow.CurrentNode, error) {
	return s.nodes, nil
}

type observationDefinitionStub struct {
	definition *pb.WorkflowDefinition
}

func (s observationDefinitionStub) GetDefinition(context.Context, runtimeids.WorkflowID) (*pb.WorkflowDefinition, error) {
	if s.definition != nil {
		return s.definition, nil
	}
	return &pb.WorkflowDefinition{}, nil
}

type observationAttentionStub struct {
	items []*taskpb.AttentionItem
	err   error
}

func (observationAttentionStub) List(context.Context, *taskpb.AttentionListRequest) (*taskpb.AttentionListSuccess, error) {
	return &taskpb.AttentionListSuccess{}, nil
}

func (s observationAttentionStub) ListTask(context.Context, *taskpb.TaskAttentionListRequest) (*taskpb.TaskAttentionListSuccess, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &taskpb.TaskAttentionListSuccess{Items: s.items}, nil
}

func (s observationAttentionStub) ListTaskForObservation(
	_ context.Context,
	_ string,
	_ []workflow.PendingApproval,
	includeQuestions bool,
) ([]*taskpb.AttentionItem, error) {
	if s.err != nil {
		return nil, s.err
	}
	if !includeQuestions {
		return nil, nil
	}
	var items []*taskpb.AttentionItem
	for _, item := range s.items {
		if _, ok := item.GetDetail().(*taskpb.AttentionItem_Question); ok {
			items = append(items, item)
		}
	}
	return items, nil
}

type observationProjectionSignal struct {
	WorkflowAttentionReadModel
	emptyProjection chan struct{}
}

func (s observationProjectionSignal) ListTaskForObservation(
	ctx context.Context,
	taskID string,
	approvals []workflow.PendingApproval,
	includeQuestions bool,
) ([]*taskpb.AttentionItem, error) {
	items, err := s.WorkflowAttentionReadModel.ListTaskForObservation(
		ctx, taskID, approvals, includeQuestions,
	)
	if err == nil && len(items) == 0 {
		select {
		case s.emptyProjection <- struct{}{}:
		default:
		}
	}
	return items, err
}

func assertObservedWorkflowTransitionApproval(t *testing.T, response *taskpb.ObserveSuccess) {
	t.Helper()
	if len(response.Outcomes) != 1 {
		t.Fatalf("outcomes = %+v, want one pending Approval", response.Outcomes)
	}
	snapshot := response.Outcomes[0].GetWorkflowTransitionApproval().GetApprovalSnapshot()
	if snapshot == nil ||
		snapshot.GetSourceNodeDisplayName() != "Plan" ||
		snapshot.GetSourceNodeKey() != "plan" ||
		snapshot.GetTransitionKey() != "next" ||
		snapshot.GetChoiceAvailability() != taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_AVAILABLE ||
		len(snapshot.Targets) != 1 ||
		snapshot.Targets[0].GetDisplayName() != "Implement" ||
		snapshot.Targets[0].GetKey() != "implement" ||
		len(snapshot.OutputValues) != 1 ||
		snapshot.OutputValues[0].GetName() != "prior_summary" ||
		snapshot.OutputValues[0].GetValue() != "ready" {
		t.Fatalf("approval snapshot = %+v", snapshot)
	}
}

func TestObserveWorkflowTaskWaitReturnsCurrentWorkFailuresWhenAttentionUnavailable(t *testing.T) {
	_, _, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	sessionID := createPersistedWorkflowServiceSession(t, metadataStore, binding)
	record, err := metadataStore.ResolvePersistedSession(t.Context(), sessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	taskID := "task-1"
	projectID := "project-1"
	workflowID := runtimeids.NewWorkflowID()
	currentNode, err := workflow.NewCurrentNodeReference(workflow.TaskID(taskID), "node-1", nil)
	if err != nil {
		t.Fatalf("current node reference: %v", err)
	}
	errorNode, err := workflow.NewCurrentNodeReference(workflow.TaskID(taskID), "node-2", nil)
	if err != nil {
		t.Fatalf("execution error node reference: %v", err)
	}
	service := &Service{metadata: metadataStore, readModels: ReadModels{
		Definitions: observationDefinitionStub{},
		TaskDetail: observationTaskDetailStub{
			detail: &taskpb.TaskDetail{Summary: &taskpb.TaskSummary{
				Id: taskID, ProjectId: projectID, WorkflowId: workflowID.String(), ShortId: "T-1",
			}, Status: &taskpb.TaskStatus{Kind: taskpb.TaskStatusKind_TASK_STATUS_KIND_INTERRUPTED, NativeState: taskpb.TaskNativeState_TASK_NATIVE_STATE_INTERRUPTED}},
			nodes: []workflow.CurrentNode{
				{
					Reference: currentNode,
					SessionID: &sessionID,
					Scheduling: &workflow.CurrentNodeScheduling{
						State: workflow.CurrentNodeSchedulingInterrupted,
						Interruption: &workflow.CurrentNodeInterruption{
							Reason: workflow.CurrentNodeInterruptionReasonUserInterrupt,
							Detail: workflow.NewCurrentNodeInterruptionDetail("user_interrupt", nil),
						},
					},
				},
				{
					Reference: errorNode,
					Scheduling: &workflow.CurrentNodeScheduling{
						State: workflow.CurrentNodeSchedulingInterrupted,
						Interruption: &workflow.CurrentNodeInterruption{
							Reason: workflow.CurrentNodeInterruptionReason("script_failed"),
							Detail: workflow.NewCurrentNodeInterruptionDetail("script_failed", nil),
						},
					},
				},
			},
		},
		Attention: observationAttentionStub{err: errors.New("prompt source unavailable")},
	}}
	service.events = newWorkflowProjectEventBroker()
	response, err := service.ObserveWorkflowTask(t.Context(), &taskpb.ObserveRequest{
		TaskId: taskID, ProjectId: projectID, Mode: taskpb.ObservationMode_OBSERVATION_MODE_WAIT,
	})
	if err != nil {
		t.Fatalf("observe workflow task: %v", err)
	}
	if len(response.Outcomes) != 2 {
		t.Fatalf("response = %+v; want interruption and execution error", response)
	}
	if response.Outcomes[0].GetInterrupted() == nil || response.Outcomes[1].GetExecutionError() == nil {
		t.Fatalf("outcomes = %v, want interruption followed by execution error", response.Outcomes)
	}
	failure := response.Outcomes[0].GetInterrupted()
	if failure.GetSessionId() != sessionID.String() || record.ShortID == nil ||
		failure.ShortId == nil || *failure.ShortId != record.ShortID.Int64() {
		t.Fatalf("observed Session identity = %v, want %s/%v", failure, sessionID, record.ShortID)
	}
}

func TestObserveWorkflowTaskWatchReturnsAttentionFailure(t *testing.T) {
	_, service, _ := newWorkflowServiceTestContext(t)
	taskID := "task-1"
	projectID := "project-1"
	promptErr := errors.New("prompt source unavailable")
	service.readModels = ReadModels{
		Definitions: observationDefinitionStub{},
		TaskDetail: observationTaskDetailStub{detail: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{
				Id: taskID, ProjectId: projectID, WorkflowId: runtimeids.NewWorkflowID().String(),
			},
			Status: &taskpb.TaskStatus{Kind: taskpb.TaskStatusKind_TASK_STATUS_KIND_WAITING_QUESTION},
		}},
		Attention: observationAttentionStub{err: promptErr},
	}
	service.events = newWorkflowProjectEventBroker()

	response, err := service.ObserveWorkflowTask(t.Context(), &taskpb.ObserveRequest{
		TaskId: taskID, ProjectId: projectID, Mode: taskpb.ObservationMode_OBSERVATION_MODE_WATCH,
	})
	if response != nil || !errors.Is(err, promptErr) {
		t.Fatalf("observe = %+v, err=%v; want attention source failure", response, err)
	}
}

func TestTaskCurrentNodeFailureUsesDefinitionIdentityAndDiagnostic(t *testing.T) {
	sessionID := runtimeids.NewSessionID()
	currentNode, err := workflow.NewCurrentNodeReference("task-1", "node-script", nil)
	if err != nil {
		t.Fatalf("current node reference: %v", err)
	}
	node := workflow.CurrentNode{
		Reference: currentNode,
		SessionID: &sessionID,
		Scheduling: &workflow.CurrentNodeScheduling{
			State: workflow.CurrentNodeSchedulingInterrupted,
			Interruption: &workflow.CurrentNodeInterruption{
				Reason: workflow.CurrentNodeInterruptionReason("script_failed"),
				Detail: workflow.NewCurrentNodeInterruptionDetail("script_failed", errors.New("script stopped")),
			},
		},
	}
	scriptPath := "scripts/check.sh"
	outcome, err := taskCurrentNodeFailure(
		node,
		map[string]*pb.WorkflowNode{"node-script": {Id: "node-script", Key: "check", ScriptPath: &scriptPath}},
		map[string]string{"node-script": "check"},
	)
	if err != nil {
		t.Fatalf("task current node failure: %v", err)
	}
	detail := outcome.GetExecutionError()
	if detail == nil || detail.SessionId != nil ||
		detail.ScriptPath == nil || *detail.ScriptPath != scriptPath ||
		detail.NodeKey == nil || *detail.NodeKey != "check" ||
		detail.Failure == nil || detail.Failure.Diagnostic == nil || *detail.Failure.Diagnostic != "script stopped" {
		t.Fatalf("outcome = %+v", outcome)
	}
}

func TestObserveWorkflowTaskRetainsCompletedQuestionProjection(t *testing.T) {
	ctx, service, _ := newWorkflowServiceTestContext(t)
	sessionID := runtimeids.NewSessionID()
	stepID, err := runtimeids.ParseStepID("55555555-5555-4555-8555-555555555555")
	if err != nil {
		t.Fatalf("ParseStepID: %v", err)
	}
	shortID := int64(42)
	createdAt := time.UnixMilli(42).UTC()
	prompts := []*promptpb.ObservationQuestion{
		{Question: &promptpb.ObservationQuestion_Approval{Approval: &promptpb.Approval{
			SessionId: sessionID.String(), ShortId: &shortID, StepId: stepID.String(), ToolCallId: "access-1",
			CreatedAt: timestamppb.New(createdAt),
			AccessTargets: []*promptpb.FileAccessTarget{
				{RequestedPath: "/alias/a", ResolvedPath: "/real/file"},
				{RequestedPath: "/alias/b", ResolvedPath: "/real/file"},
			},
			Options: []*promptpb.ApprovalOption{
				{Decision: promptpb.ApprovalDecision_APPROVAL_DECISION_DENY},
				{Decision: promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE},
			},
			Batch: &promptpb.QuestionBatch{ToolCallIds: []string{"access-1", "ask-1"}, UnmaterializedCount: 1},
		}}},
		{Question: &promptpb.ObservationQuestion_Ask{Ask: &promptpb.Question{
			SessionId: sessionID.String(), ShortId: &shortID, StepId: stepID.String(), ToolCallId: "ask-1",
			Question: "Continue?", Suggestions: []string{"Continue", "Stop"},
			CreatedAt: timestamppb.New(createdAt.Add(time.Second)),
			Batch:     &promptpb.QuestionBatch{ToolCallIds: []string{"access-1", "ask-1"}, UnmaterializedCount: 1},
		}}},
	}
	items := make([]*taskpb.AttentionItem, 0, len(prompts))
	expected := make([]*promptpb.ObservationQuestion, 0, len(prompts))
	for i, prompt := range prompts {
		expected = append(expected, proto.Clone(prompt).(*promptpb.ObservationQuestion))
		items = append(items, &taskpb.AttentionItem{
			Detail: &taskpb.AttentionItem_Question{Question: &taskpb.QuestionAttention{
				CurrentNode: &taskpb.AttentionCurrentNode{NodeId: "node-1"},
				Question:    prompt,
			}},
			OccurredAt: timestamppb.New(createdAt.Add(time.Duration(len(prompts)-i) * time.Second)),
		})
	}
	items = append(items,
		&taskpb.AttentionItem{Detail: &taskpb.AttentionItem_Approval{Approval: &taskpb.ApprovalAttention{
			ApprovalId: "transition-1",
		}}},
		&taskpb.AttentionItem{Detail: &taskpb.AttentionItem_InterruptedCurrentNode{InterruptedCurrentNode: &taskpb.InterruptedAttention{
			CurrentNode: &taskpb.AttentionCurrentNode{NodeId: "node-2"},
		}}},
	)
	service.readModels = ReadModels{
		Definitions: observationDefinitionStub{definition: &pb.WorkflowDefinition{
			Nodes: []*pb.WorkflowNode{{Id: "node-1", Key: "implement"}},
		}},
		TaskDetail: observationTaskDetailStub{detail: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{
				Id: "task-1", ProjectId: "project-1", WorkflowId: runtimeids.NewWorkflowID().String(), ShortId: "T-1",
			},
			Status: &taskpb.TaskStatus{Kind: taskpb.TaskStatusKind_TASK_STATUS_KIND_WAITING_QUESTION},
		}},
		Attention: observationAttentionStub{items: items},
	}
	// Only the completed attention result is available; no live prompt source is needed.
	service.events = newWorkflowProjectEventBroker()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	response, err := service.ObserveWorkflowTask(ctx, &taskpb.ObserveRequest{
		TaskId: "task-1", ProjectId: "project-1", Mode: taskpb.ObservationMode_OBSERVATION_MODE_WATCH,
	})
	if err != nil || len(response.Outcomes) != len(prompts) {
		t.Fatalf("observe = %+v, err=%v", response, err)
	}
	for i, outcome := range response.Outcomes {
		question := outcome.GetQuestion()
		if question == nil || !proto.Equal(question.Question, expected[i]) ||
			question.GetSessionId() != sessionID.String() || question.ShortId == nil || *question.ShortId != shortID ||
			question.NodeKey == nil || *question.NodeKey != "implement" {
			t.Fatalf("observed question %d = %+v, want canonical prompt %+v", i, question, expected[i])
		}
	}
}

func TestObserveWorkflowTaskWatchReturnsPendingApprovalAtInitialProjection(t *testing.T) {
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	requireWorkflowServiceEdgeApproval(t, ctx, service, workflowID, "next")
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createWorkflowServiceTask(t, ctx, service, &taskpb.CreateRequest{
		ProjectId: binding.ProjectID, WorkflowId: proto.String(workflowID.String()), Title: "Observe pending Approval", LabelIds: []string{},
	})
	started := startWorkflowServiceTask(t, ctx, service, task.Task.Id)
	source := workflowServiceCurrentNodeReference(t, workflow.TaskID(task.Task.Id), started.CurrentNodes[0])
	completed, err := workflowfixture.CompleteCurrentNode(t, ctx, metadataStore, service.store, workflowstore.CurrentNodeCompletionRequest{
		Source: source, TransitionID: "next", OutputValues: map[string]string{"prior_summary": "ready"},
	})
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("CompleteCurrentNode = %+v, err = %v; want pending Approval", completed, err)
	}

	observeContext, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	response, err := service.ObserveWorkflowTask(observeContext, &taskpb.ObserveRequest{
		TaskId: task.Task.Id, ProjectId: binding.ProjectID,
		Mode:           taskpb.ObservationMode_OBSERVATION_MODE_WATCH,
		ApprovalPolicy: taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_REPORT,
	})
	if err != nil {
		t.Fatalf("ObserveWorkflowTask: %v", err)
	}
	assertObservedWorkflowTransitionApproval(t, response)
}

func TestObserveWorkflowTaskWatchReturnsApprovalAfterCompletionEvent(t *testing.T) {
	ctx, service, binding, metadataStore := newWorkflowServiceTestContextWithMetadata(t)
	workflowID := createWorkflowServiceChainedWorkflow(t, ctx, service)
	requireWorkflowServiceEdgeApproval(t, ctx, service, workflowID, "next")
	linkDefaultWorkflowServiceProject(t, ctx, service, binding.ProjectID, workflowID)
	task := createWorkflowServiceTask(t, ctx, service, &taskpb.CreateRequest{
		ProjectId: binding.ProjectID, WorkflowId: proto.String(workflowID.String()), Title: "Observe arriving Approval", LabelIds: []string{},
	})
	started := startWorkflowServiceTask(t, ctx, service, task.Task.Id)
	source := workflowServiceCurrentNodeReference(t, workflow.TaskID(task.Task.Id), started.CurrentNodes[0])
	emptyProjection := make(chan struct{}, 1)
	service.readModels.Attention = observationProjectionSignal{
		WorkflowAttentionReadModel: service.readModels.Attention,
		emptyProjection:            emptyProjection,
	}
	observeContext, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	type observationResult struct {
		response *taskpb.ObserveSuccess
		err      error
	}
	result := make(chan observationResult, 1)
	go func() {
		response, err := service.ObserveWorkflowTask(observeContext, &taskpb.ObserveRequest{
			TaskId: task.Task.Id, ProjectId: binding.ProjectID,
			Mode:           taskpb.ObservationMode_OBSERVATION_MODE_WATCH,
			ApprovalPolicy: taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_REPORT,
		})
		result <- observationResult{response: response, err: err}
	}()
	select {
	case <-emptyProjection:
	case <-observeContext.Done():
		t.Fatalf("watch did not reach its initial empty projection: %v", observeContext.Err())
	}

	completed, err := workflowfixture.CompleteCurrentNode(t, ctx, metadataStore, service.store, workflowstore.CurrentNodeCompletionRequest{
		Source: source, TransitionID: "next", OutputValues: map[string]string{"prior_summary": "ready"},
	})
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("CompleteCurrentNode = %+v, err = %v; want pending Approval", completed, err)
	}
	select {
	case observed := <-result:
		if observed.err != nil {
			t.Fatalf("ObserveWorkflowTask: %v", observed.err)
		}
		assertObservedWorkflowTransitionApproval(t, observed.response)
	case <-observeContext.Done():
		t.Fatalf("watch did not observe the committed Approval: %v", observeContext.Err())
	}
}
