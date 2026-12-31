package clientui

import (
	"time"

	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	"core/shared/runtimeids"
)

type AttentionNotificationEventType string

const (
	AttentionNotificationEventPending              AttentionNotificationEventType = "pending"
	AttentionNotificationEventResolved             AttentionNotificationEventType = "resolved"
	AttentionNotificationEventSessionNamingFailure AttentionNotificationEventType = "session_naming_failure"
	AttentionNotificationEventSessionTurnEnd       AttentionNotificationEventType = "session_turn_end"
)

type AttentionNotificationKind string

const (
	AttentionNotificationKindQuestion               AttentionNotificationKind = "question"
	AttentionNotificationKindSessionQuestionBatch   AttentionNotificationKind = "session_question_batch"
	AttentionNotificationKindApproval               AttentionNotificationKind = "approval"
	AttentionNotificationKindWorkflowApproval       AttentionNotificationKind = "workflow_approval"
	AttentionNotificationKindInterruptedCurrentNode AttentionNotificationKind = "interrupted_current_node"
)

type AttentionNotificationTargetKind string

const (
	AttentionNotificationTargetWorkflowTask  AttentionNotificationTargetKind = "workflow_task"
	AttentionNotificationTargetSessionPrompt AttentionNotificationTargetKind = "session_prompt"
)

type AttentionNotificationFocusKind string

const (
	AttentionNotificationFocusQuestion               AttentionNotificationFocusKind = "question"
	AttentionNotificationFocusApproval               AttentionNotificationFocusKind = "approval"
	AttentionNotificationFocusInterruptedCurrentNode AttentionNotificationFocusKind = "interrupted_current_node"
)

type AttentionNotificationEvent struct {
	SessionTurnEnd       *attentionpb.SessionTurnEnd       `json:"session_turn_end,omitempty"`
	SessionNamingFailure *attentionpb.SessionNamingFailure `json:"session_naming_failure,omitempty"`
	Sequence             uint64                            `json:"sequence"`
	Type                 AttentionNotificationEventType    `json:"type"`
	Pending              *AttentionNotification            `json:"pending,omitempty"`
	ID                   *AttentionNotificationID          `json:"id,omitempty"`
	OccurredAt           *time.Time                        `json:"occurred_at,omitempty"`
}

type AttentionNotificationID struct {
	Kind AttentionNotificationKind `json:"kind"`
	UUID string                    `json:"uuid"`
}

type AttentionNotification struct {
	ID                     AttentionNotificationID                           `json:"id"`
	OccurredAt             time.Time                                         `json:"occurred_at"`
	Revision               uint64                                            `json:"revision"`
	Question               *AttentionNotificationQuestionState               `json:"question,omitempty"`
	Approval               *AttentionNotificationApprovalState               `json:"approval,omitempty"`
	WorkflowApproval       *AttentionNotificationWorkflowApprovalState       `json:"workflow_approval,omitempty"`
	InterruptedCurrentNode *AttentionNotificationInterruptedCurrentNodeState `json:"interrupted_current_node,omitempty"`
	Target                 AttentionNotificationTarget                       `json:"target"`
}

type AttentionNotificationQuestionState struct {
	Preview         string `json:"preview,omitempty"`
	DisplayCount    int    `json:"display_count"`
	AccessFileCount *int   `json:"access_file_count,omitempty"`
}

type AttentionNotificationApprovalState struct {
	Message       *string            `json:"message,omitempty"`
	AccessTargets []FileAccessTarget `json:"access_targets,omitempty"`
}

type AttentionNotificationWorkflowApprovalState struct {
	SourceNodeName  string   `json:"source_node_name"`
	TargetNodeNames []string `json:"target_node_names,omitempty"`
}

type AttentionNotificationInterruptedCurrentNodeState struct {
	Message    string `json:"message,omitempty"`
	Reason     string `json:"reason,omitempty"`
	DetailJSON string `json:"detail_json,omitempty"`
}

type AttentionNotificationTarget struct {
	Kind                 AttentionNotificationTargetKind       `json:"kind"`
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
