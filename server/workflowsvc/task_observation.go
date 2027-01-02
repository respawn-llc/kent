package workflowsvc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"core/server/workflow"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *Service) ObserveWorkflowTask(ctx context.Context, req *taskpb.ObserveRequest) (*taskpb.ObserveSuccess, error) {
	taskID, err := runtimeids.TaskIDFromProto(req.TaskId)
	if err != nil {
		return nil, err
	}
	eventTaskID := taskID.String()
	sub := s.events.Subscribe()
	defer func() { _ = sub.Close() }()

	for {
		response, ready, err := s.observeWorkflowTask(ctx, taskID, req)
		if err != nil || ready {
			return response, err
		}
		for {
			event, err := sub.Next(ctx)
			if err != nil {
				return nil, normalizeTaskObservationError(err)
			}
			if event.ProjectId != nil && *event.ProjectId == req.ProjectId &&
				event.Resource == pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_TASK &&
				(event.PrimaryEntityId == eventTaskID || slices.Contains(event.RelatedIds, eventTaskID)) {
				break
			}
		}
	}
}

func normalizeTaskObservationError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return serverapi.ErrWorkflowTaskNotFound
	}
	if errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: task observation event stream closed: %v", serverapi.ErrStreamFailed, err)
	}
	return serverapi.NormalizeStreamError(err)
}

func (s *Service) observeWorkflowTask(ctx context.Context, taskID runtimeids.TaskID, req *taskpb.ObserveRequest) (*taskpb.ObserveSuccess, bool, error) {
	detail, err := s.readModels.TaskDetail.GetTask(ctx, taskID)
	if err != nil {
		return nil, false, normalizeTaskObservationError(err)
	}
	if detail.Summary.ProjectId != req.ProjectId {
		return nil, false, errors.New("workflow task does not belong to project")
	}
	response := &taskpb.ObserveSuccess{TaskId: detail.Summary.Id, TaskShortId: detail.Summary.ShortId}
	if detail.Status.Kind == taskpb.TaskStatusKind_TASK_STATUS_KIND_DONE {
		response.Outcomes = []*taskpb.ObserveOutcome{{Outcome: &taskpb.ObserveOutcome_Done{Done: &emptypb.Empty{}}}}
		return response, true, nil
	}

	workflowID, err := runtimeids.WorkflowIDFromProto(detail.Summary.WorkflowId)
	if err != nil {
		return nil, false, err
	}
	definition, err := s.readModels.Definitions.GetDefinition(ctx, workflowID)
	if err != nil {
		return nil, false, err
	}
	nodeKeys := make(map[string]string, len(definition.Nodes))
	nodes := make(map[string]*pb.WorkflowNode, len(definition.Nodes))
	for _, node := range definition.Nodes {
		nodeKeys[node.Id] = node.Key
		nodes[node.Id] = node
	}
	currentNodes, err := s.readModels.TaskDetail.ListCurrentNodes(ctx, taskID)
	if err != nil {
		return nil, false, normalizeTaskObservationError(err)
	}
	for _, currentNode := range currentNodes {
		if currentNode.Scheduling == nil || currentNode.Scheduling.Interruption == nil {
			continue
		}
		outcome, err := taskCurrentNodeFailure(currentNode, nodes, nodeKeys)
		if err != nil {
			return nil, false, err
		}
		failure := outcome.GetExecutionError()
		if failure == nil {
			failure = outcome.GetInterrupted()
		}
		if failure != nil && failure.SessionId != nil {
			identity, err := s.metadata.SessionIdentity(ctx, *currentNode.SessionID)
			if err != nil {
				return nil, false, err
			}
			failure.ShortId = protoapi.SessionShortIDToProto(identity.ShortID)
		}
		if req.Mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH ||
			outcome.GetExecutionError() != nil ||
			outcome.GetInterrupted() != nil {
			response.Outcomes = append(response.Outcomes, outcome)
		}
	}

	includeQuestions := req.Mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH
	includeApprovals := req.ApprovalPolicy == taskpb.ApprovalObservationPolicy_APPROVAL_OBSERVATION_POLICY_REPORT
	if includeQuestions || includeApprovals {
		var approvals []workflow.PendingApproval
		if includeApprovals {
			approvals, err = s.store.ListPendingApprovals(ctx, taskID)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, false, normalizeTaskObservationError(err)
				}
				slog.ErrorContext(ctx, "pending workflow approvals read failed", "task_id", req.TaskId, "error", err)
				return nil, false, serverapi.ErrStreamFailed
			}
		}
		attention, err := s.readModels.Attention.ListTaskForObservation(
			ctx, taskID, approvals, includeQuestions,
		)
		if err != nil {
			return nil, false, normalizeTaskObservationError(err)
		}
		for _, item := range attention {
			switch item.GetDetail().(type) {
			case *taskpb.AttentionItem_Question:
				outcome, kind, err := taskQuestion(item, nodeKeys)
				if err != nil {
					return nil, false, err
				}
				if slices.Contains(req.ExcludedPromptKinds, kind) {
					continue
				}
				response.Outcomes = append(response.Outcomes, outcome)
			case *taskpb.AttentionItem_Approval:
				response.Outcomes = append(response.Outcomes, &taskpb.ObserveOutcome{
					Outcome: &taskpb.ObserveOutcome_WorkflowTransitionApproval{
						WorkflowTransitionApproval: &taskpb.ObserveWorkflowTransitionApproval{
							ApprovalSnapshot: item.GetApproval().GetApprovalSnapshot(),
						},
					},
				})
			}
		}
	}
	return response, len(response.Outcomes) > 0, nil
}

func taskQuestion(
	item *taskpb.AttentionItem,
	keys map[string]string,
) (*taskpb.ObserveOutcome, promptpb.ObservationPromptKind, error) {
	detail := item.GetQuestion()
	question := detail.GetQuestion()
	var kind promptpb.ObservationPromptKind
	switch question.GetQuestion().(type) {
	case *promptpb.ObservationQuestion_Ask:
		kind = promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_QUESTION
	case *promptpb.ObservationQuestion_Approval:
		kind = promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_APPROVAL
	default:
		return nil, promptpb.ObservationPromptKind_OBSERVATION_PROMPT_KIND_UNSPECIFIED, errors.New("task attention has no Question or Approval")
	}
	return &taskpb.ObserveOutcome{
		Outcome: &taskpb.ObserveOutcome_Question{Question: &taskpb.ObserveQuestion{
			NodeKey:  nodeKey(detail.CurrentNode, keys),
			Question: question,
		}},
	}, kind, nil
}

func taskCurrentNodeFailure(
	currentNode workflow.CurrentNode,
	nodes map[string]*pb.WorkflowNode,
	keys map[string]string,
) (*taskpb.ObserveOutcome, error) {
	interruption := currentNode.Scheduling.Interruption
	if interruption == nil {
		return nil, errors.New("current node interruption is required")
	}
	reason := strings.TrimSpace(string(interruption.Reason))
	if reason == "" {
		return nil, errors.New("task interruption reason is required")
	}
	failure := &promptpb.LiveWatchFailure{Reason: strings.TrimSpace(interruption.Detail.Code)}
	if failure.Reason == "" {
		failure.Reason = reason
	}
	failure.Diagnostic = interruption.Detail.Diagnostic()
	var sessionID *string
	if currentNode.SessionID != nil {
		value := currentNode.SessionID.String()
		sessionID = &value
	}
	var scriptPath *string
	if node, ok := nodes[string(currentNode.Reference.NodeID)]; ok && node.ScriptPath != nil {
		value := *node.ScriptPath
		if strings.TrimSpace(value) != "" {
			scriptPath = &value
			sessionID = nil
		}
	}
	detail := &taskpb.ObserveFailure{
		SessionId:  sessionID,
		ScriptPath: scriptPath,
		NodeKey:    nodeKey(&taskpb.AttentionCurrentNode{NodeId: string(currentNode.Reference.NodeID)}, keys),
		Failure:    failure,
	}
	if interruption.Reason == workflow.CurrentNodeInterruptionReasonUserInterrupt ||
		interruption.Reason == workflow.CurrentNodeInterruptionReasonRuntimeCanceled {
		return &taskpb.ObserveOutcome{Outcome: &taskpb.ObserveOutcome_Interrupted{Interrupted: detail}}, nil
	}
	return &taskpb.ObserveOutcome{Outcome: &taskpb.ObserveOutcome_ExecutionError{ExecutionError: detail}}, nil
}

func nodeKey(node *taskpb.AttentionCurrentNode, keys map[string]string) *string {
	if node == nil {
		return nil
	}
	key := strings.TrimSpace(keys[node.NodeId])
	if key == "" {
		return nil
	}
	return &key
}
