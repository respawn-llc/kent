package clientui

import "core/shared/runtimeids"

type AttentionNotificationFocusKind string

const (
	AttentionNotificationFocusQuestion               AttentionNotificationFocusKind = "question"
	AttentionNotificationFocusApproval               AttentionNotificationFocusKind = "approval"
	AttentionNotificationFocusInterruptedCurrentNode AttentionNotificationFocusKind = "interrupted_current_node"
)

type AttentionNotificationTarget struct {
	ProjectID            string                                `json:"project_id,omitempty"`
	WorkflowID           *runtimeids.WorkflowID                `json:"workflow_id,omitempty"`
	TaskID               string                                `json:"task_id,omitempty"`
	TaskShortID          string                                `json:"task_short_id,omitempty"`
	TaskTitle            string                                `json:"task_title,omitempty"`
	SessionID            string                                `json:"session_id,omitempty"`
	CurrentNodeID        *string                               `json:"current_node_id,omitempty"`
	CurrentNodeBranchKey *string                               `json:"current_node_branch_key,omitempty"`
	Focus                *AttentionNotificationTaskDetailFocus `json:"focus,omitempty"`
}

type AttentionNotificationTaskDetailFocus struct {
	Kind       AttentionNotificationFocusKind `json:"kind"`
	AskIDs     []string                       `json:"ask_ids,omitempty"`
	ApprovalID string                         `json:"approval_id,omitempty"`
}
