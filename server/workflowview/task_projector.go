package workflowview

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type taskStatusInput struct {
	TaskID             runtimeids.TaskID
	Kind               string
	NodeIDsJSON        string
	AttentionTypesJSON string
}

func decodeStatus(input taskStatusInput) (*taskpb.TaskStatus, error) {
	kind, err := protoapi.TaskStatusKind.Encode(input.Kind)
	if err != nil {
		return nil, fmt.Errorf("workflow task status record for task %q has invalid kind %q", input.TaskID, input.Kind)
	}
	nodeIDs, err := workflowTaskStatusIDs(input.TaskID, "node_ids_json", input.NodeIDsJSON)
	if err != nil {
		return nil, err
	}
	attentionTypes, err := workflowTaskStatusAttentionTypes(input.TaskID, input.AttentionTypesJSON)
	if err != nil {
		return nil, err
	}
	return &taskpb.TaskStatus{
		Kind:           kind,
		NodeIds:        nodeIDs,
		AttentionTypes: attentionTypes,
	}, nil
}

func Comment(comment workflowstore.CommentRecord) (*taskpb.Comment, error) {
	author, err := protoapi.TaskCommentAuthor.Encode(comment.Author)
	if err != nil {
		return nil, err
	}
	var authorID *string
	if comment.AuthorID != "" {
		authorID = &comment.AuthorID
	}
	return &taskpb.Comment{
		Id: comment.ID, Body: comment.Body, Author: author, AuthorId: authorID,
		CreatedAt: timestamppb.New(time.UnixMilli(comment.CreatedAt)),
		UpdatedAt: timestamppb.New(time.UnixMilli(comment.UpdatedAt)),
	}, nil
}

func ProjectCurrentNodes(ctx context.Context, store *metadata.Store, nodes []workflow.CurrentNode) ([]*taskpb.AttentionCurrentNode, error) {
	ids := make([]runtimeids.SessionID, 0, len(nodes))
	for _, node := range nodes {
		if node.SessionID != nil {
			ids = append(ids, *node.SessionID)
		}
	}
	identities, err := store.SessionIdentities(ctx, ids)
	if err != nil {
		return nil, err
	}
	projected := make([]*taskpb.AttentionCurrentNode, 0, len(nodes))
	for _, currentNode := range nodes {
		node := workflowCurrentNode(currentNode)
		if currentNode.SessionID != nil {
			node.ShortId = protoapi.SessionShortIDToProto(identities[*currentNode.SessionID].ShortID)
		}
		projected = append(projected, node)
	}
	return projected, nil
}

func workflowCurrentNode(currentNode workflow.CurrentNode) *taskpb.AttentionCurrentNode {
	projected := workflowCurrentNodeReference(currentNode.Reference)
	if currentNode.SessionID != nil {
		value := currentNode.SessionID.String()
		projected.SessionId = &value
	}
	if currentNode.AgentExecutionSelection != nil {
		assignee := currentNode.AgentExecutionSelection.Assignee
		projected.EffectiveAssignee = &assignee
		if currentNode.AgentExecutionSelection.Thinking != nil {
			thinking := string(*currentNode.AgentExecutionSelection.Thinking)
			projected.EffectiveThinking = &thinking
		}
	}
	return projected
}

func workflowCurrentNodeReference(reference workflow.CurrentNodeReference) *taskpb.AttentionCurrentNode {
	projected := &taskpb.AttentionCurrentNode{NodeId: string(reference.NodeID)}
	if value, present := reference.TransitionBranchKey(); present {
		branch := string(value)
		projected.TransitionBranchKey = &branch
	}
	return projected
}

func workflowTaskStatusIDs(taskID runtimeids.TaskID, field string, encoded string) ([]string, error) {
	var values []string
	if err := json.Unmarshal([]byte(encoded), &values); err != nil {
		return nil, fmt.Errorf("workflow task status record for task %q has malformed %s: %w", taskID, field, err)
	}
	for index, value := range values {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("workflow task status record for task %q has blank %s[%d]", taskID, field, index)
		}
		if index > 0 && values[index-1] >= value {
			return nil, fmt.Errorf("workflow task status record for task %q has non-deterministic %s", taskID, field)
		}
	}
	return values, nil
}

func workflowTaskStatusAttentionTypes(taskID runtimeids.TaskID, encoded string) ([]taskpb.TaskAttentionKind, error) {
	var values []string
	if err := json.Unmarshal([]byte(encoded), &values); err != nil {
		return nil, fmt.Errorf("workflow task status record for task %q has malformed attention_types_json: %w", taskID, err)
	}
	out := make([]taskpb.TaskAttentionKind, 0, len(values))
	for index, value := range values {
		kind, err := protoapi.TaskAttentionKind.Encode(value)
		if err != nil {
			return nil, fmt.Errorf("workflow task status record for task %q has unknown attention_types_json[%d] %q", taskID, index, value)
		}
		if index > 0 && values[index-1] >= value {
			return nil, fmt.Errorf("workflow task status record for task %q has non-deterministic attention_types_json", taskID)
		}
		out = append(out, kind)
	}
	return out, nil
}

func taskSummary(task sqlitegen.TaskRecord, status *taskpb.TaskStatus) *taskpb.TaskSummary {
	return &taskpb.TaskSummary{
		Id:                task.ID.String(),
		ProjectId:         task.ProjectID,
		WorkflowId:        task.WorkflowID.String(),
		ShortId:           task.ShortID,
		Title:             task.Title,
		BodyPreview:       proto.String(bodyPreview(task.Body)),
		SourceWorkspaceId: metadata.OptionalString(task.SourceWorkspaceID),
		CreatedAt:         timestamppb.New(time.UnixMilli(task.CreatedAtUnixMs)),
		UpdatedAt:         timestamppb.New(time.UnixMilli(task.UpdatedAtUnixMs)),
		Done:              taskDone(status),
		ActiveNodeIds:     append([]string(nil), status.NodeIds...),
	}
}

func taskDone(status *taskpb.TaskStatus) bool {
	return status.Kind == taskpb.TaskStatusKind_TASK_STATUS_KIND_DONE
}

func taskActions(
	executionReady bool,
	status *taskpb.TaskStatus,
	currentNodes []workflow.CurrentNode,
	live []sessionruntime.TaskExecution,
	concurrencyQueued []workflow.CurrentNodeReference,
	canDelete bool,
) *taskpb.TaskActions {
	done := taskDone(status)
	hasLiveExecution := len(live) != 0
	hasInterruptibleExecution := false
	for _, execution := range live {
		hasInterruptibleExecution = hasInterruptibleExecution || !execution.Queued
	}
	hasResumableInterruptedNode := slices.ContainsFunc(currentNodes, func(node workflow.CurrentNode) bool {
		return node.Scheduling != nil &&
			node.Scheduling.State == workflow.CurrentNodeSchedulingInterrupted &&
			!slices.ContainsFunc(live, func(execution sessionruntime.TaskExecution) bool {
				return execution.Ref.CurrentNode.Equal(node.Reference)
			})
	})
	actions := &taskpb.TaskActions{
		CanStart:     executionReady && !done && !hasLiveExecution && status.Kind == taskpb.TaskStatusKind_TASK_STATUS_KIND_BACKLOG,
		CanInterrupt: !done && hasInterruptibleExecution,
		CanResume: !done &&
			(hasResumableInterruptedNode || len(concurrencyQueued) != 0 ||
				(!hasLiveExecution &&
					(status.Kind == taskpb.TaskStatusKind_TASK_STATUS_KIND_INTERRUPTED ||
						status.Kind == taskpb.TaskStatusKind_TASK_STATUS_KIND_ACTIVE))),
		CanDelete: canDelete,
	}
	return actions
}
