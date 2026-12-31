package attentionnotify

import (
	"core/shared/clientui"
	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

func WorkflowTaskTarget(target clientui.AttentionNotificationTarget, shortID *runtimeids.SessionShortID) *taskpb.AttentionNotificationTarget {
	focus := &taskpb.AttentionNotificationTaskFocus{}
	switch target.Focus.Kind {
	case clientui.AttentionNotificationFocusQuestion:
		focus.Focus = &taskpb.AttentionNotificationTaskFocus_Question{Question: &taskpb.QuestionFocus{AskIds: target.Focus.AskIDs}}
	case clientui.AttentionNotificationFocusApproval:
		focus.Focus = &taskpb.AttentionNotificationTaskFocus_Approval{Approval: &taskpb.ApprovalFocus{ApprovalId: target.Focus.ApprovalID}}
	case clientui.AttentionNotificationFocusInterruptedCurrentNode:
		focus.Focus = &taskpb.AttentionNotificationTaskFocus_InterruptedCurrentNode{InterruptedCurrentNode: &taskpb.InterruptedCurrentNodeFocus{}}
	}
	return &taskpb.AttentionNotificationTarget{
		Target: &taskpb.AttentionNotificationTarget_WorkflowTask{WorkflowTask: &taskpb.WorkflowTaskAttentionTarget{
			ProjectId: textutil.OptionalExactString(target.ProjectID), WorkflowId: target.WorkflowID.String(),
			TaskId: target.TaskID, TaskShortId: textutil.OptionalExactString(target.TaskShortID),
			TaskTitle: textutil.OptionalExactString(target.TaskTitle), SessionId: textutil.OptionalExactString(target.SessionID),
			SessionShortId: protoapi.SessionShortIDToProto(shortID),
			CurrentNodeId:  target.CurrentNodeID, CurrentNodeBranchKey: target.CurrentNodeBranchKey, Focus: focus,
		}},
	}
}
