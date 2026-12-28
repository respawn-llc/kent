package workflowattention

import (
	"context"
	"errors"
	"fmt"
	"strings"

	askquestion "core/server/tools"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/clientui"
)

type QuestionAwaiter interface {
	AwaitPromptResolution(context.Context, string, askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error)
}

type ApprovalQuestionAttentionRegistry interface {
	MarkTaskApprovalQuestionCleared(target clientui.AttentionNotificationTarget, askID string)
}

// TaskQuestionContext contains durable Task facts plus the exact Current Node
// that owns a volatile prompt. It contains no persisted execution identity.
type TaskQuestionContext struct {
	Task        workflowstore.TaskRecord
	CurrentNode workflow.CurrentNodeReference
	SessionID   string
}

func (c TaskQuestionContext) validate() error {
	if strings.TrimSpace(string(c.Task.ID)) == "" {
		return errors.New("workflow task id is required")
	}
	if err := c.CurrentNode.Validate(); err != nil {
		return fmt.Errorf("workflow question current node: %w", err)
	}
	if c.CurrentNode.TaskID != c.Task.ID {
		return errors.New("workflow question current node does not belong to task")
	}
	if strings.TrimSpace(c.SessionID) == "" {
		return errors.New("workflow question session id is required")
	}
	return nil
}

type TaskQuestionRequest struct {
	Context  TaskQuestionContext
	Question askquestion.AskQuestionRequest
}

func HandleTaskQuestion(ctx context.Context, awaiter QuestionAwaiter, req TaskQuestionRequest) (askquestion.AskQuestionResolution, error) {
	if err := req.Context.validate(); err != nil {
		return nil, err
	}
	if awaiter == nil {
		return nil, errors.New("workflow question awaiter is required")
	}
	askReq := req.Question
	if askReq.Origin != askquestion.AskQuestionOriginModelTool || askReq.QuestionBatch == nil {
		return nil, fmt.Errorf("workflow task question missing batch metadata: operation=ask_question task_id=%s node_id=%s step_id=%s call_id=%s approval=%t", req.Context.Task.ID, req.Context.CurrentNode.NodeID, askReq.StepID, askReq.ToolCallID, askReq.Approval)
	}
	askReq.AttentionTarget = taskQuestionAttentionTarget(req.Context, append([]string(nil), askReq.QuestionBatch.BatchToolCallIDs...))
	return awaiter.AwaitPromptResolution(ctx, req.Context.SessionID, askReq)
}

func HandleTaskApprovalQuestion(ctx context.Context, awaiter QuestionAwaiter, attention ApprovalQuestionAttentionRegistry, req TaskQuestionRequest) (askquestion.AskQuestionResolution, error) {
	if err := req.Context.validate(); err != nil {
		return nil, err
	}
	if awaiter == nil {
		return nil, errors.New("workflow approval question awaiter is required")
	}
	askReq := req.Question
	if !askReq.Approval {
		return nil, fmt.Errorf("workflow task approval question requires approval prompt: task_id=%s node_id=%s tool_call_id=%s", req.Context.Task.ID, req.Context.CurrentNode.NodeID, askReq.ToolCallID)
	}
	target := TaskApprovalQuestionAttentionTarget(req.Context, string(askReq.ToolCallID))
	askReq.AttentionTarget = target
	resolution, askErr := awaiter.AwaitPromptResolution(ctx, req.Context.SessionID, askReq)
	if attention != nil {
		attention.MarkTaskApprovalQuestionCleared(*target, string(askReq.ToolCallID))
	}
	return resolution, askErr
}

func TaskApprovalQuestionAttentionTarget(context TaskQuestionContext, askID string) *clientui.AttentionNotificationTarget {
	return taskQuestionAttentionTarget(context, []string{strings.TrimSpace(askID)})
}

func taskQuestionAttentionTarget(context TaskQuestionContext, askIDs []string) *clientui.AttentionNotificationTarget {
	task := context.Task
	target := workflowTaskTarget(task.ProjectID, task.WorkflowID, context.CurrentNode, task.ShortID, task.Title, new(strings.TrimSpace(context.SessionID)),
		clientui.AttentionNotificationTaskDetailFocus{Kind: clientui.AttentionNotificationFocusQuestion, AskIDs: askIDs})
	return &target
}
