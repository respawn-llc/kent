package workflowattention

import (
	"errors"
	"fmt"
	"strings"

	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/clientui"
	"core/shared/runtimeids"
)

type ApprovalQuestionAttentionRegistry interface {
	MarkTaskApprovalQuestionCleared(target clientui.AttentionNotificationTarget, askID string)
}

func TaskQuestionTarget(task workflowstore.TaskRecord, node workflow.CurrentNodeReference, sessionID runtimeids.SessionID, req tools.AskQuestionRequest) (*clientui.AttentionNotificationTarget, error) {
	if strings.TrimSpace(string(task.ID)) == "" {
		return nil, errors.New("workflow task id is required")
	}
	if err := node.Validate(); err != nil {
		return nil, fmt.Errorf("workflow question current node: %w", err)
	}
	if node.TaskID != task.ID {
		return nil, errors.New("workflow question current node does not belong to task")
	}
	if sessionID.IsZero() {
		return nil, errors.New("workflow question session id is required")
	}
	var ids []string
	switch {
	case req.Approval:
		ids = []string{strings.TrimSpace(string(req.ToolCallID))}
	case req.Origin == tools.AskQuestionOriginModelTool && req.QuestionBatch != nil:
		ids = req.QuestionBatch.ToolCallIDs()
	default:
		return nil, fmt.Errorf("workflow task question missing batch metadata: task_id=%s node_id=%s step_id=%s call_id=%s", task.ID, node.NodeID, req.StepID, req.ToolCallID)
	}
	target := workflowTaskTarget(task.ProjectID, task.WorkflowID, node, task.ShortID, task.Title, new(sessionID.String()),
		clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusQuestion, AskIDs: ids})
	return &target, nil
}
