package main

import (
	"fmt"
	"io"

	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
)

func taskStartSession(applied *taskpb.StartApplied) *taskpb.AttentionCurrentNode {
	var session *taskpb.AttentionCurrentNode
	for _, node := range applied.CurrentNodes {
		if node.SessionId != nil {
			if session != nil {
				return nil
			}
			session = node
		}
	}
	return session
}

func writeTaskStartResult(stdout io.Writer, task *taskpb.TaskDetail, applied *taskpb.StartApplied) error {
	if session := taskStartSession(applied); session != nil {
		identity := protoapi.SessionIdentityFromProto(*session.SessionId, session.ShortId)
		_, err := fmt.Fprintf(stdout, "Started task %s in session %s using workflow %q (%s).\n", taskDisplayID(task), identity.String(), task.Workflow.DisplayName, task.Workflow.WorkflowId)
		return err
	}
	_, err := fmt.Fprintf(stdout, "Started task %s using workflow %q (%s).\n", taskDisplayID(task), task.Workflow.DisplayName, task.Workflow.WorkflowId)
	return err
}

func writeTaskResumeResult(stdout io.Writer, task *taskpb.TaskDetail, resp *taskpb.ResumeApplied) error {
	fmt.Fprintf(stdout, "Resumed task %s.\n", taskDisplayID(task))
	for _, currentNode := range resp.CurrentNodes {
		if currentNode.SessionId == nil {
			fmt.Fprintf(stdout, "Resumed node %s.\n", currentNode.NodeId)
			continue
		}
		identity := protoapi.SessionIdentityFromProto(*currentNode.SessionId, currentNode.ShortId)
		if _, err := fmt.Fprintf(stdout, "Resumed node %s in session %s.\n", currentNode.NodeId, identity.String()); err != nil {
			return err
		}
	}
	return nil
}

func writeTaskLifecycleResult(stdout io.Writer, action, displayRef string) {
	fmt.Fprintf(stdout, "%s %s.\n", action, displayRef)
}

func taskDisplayID(task *taskpb.TaskDetail) string {
	return taskSummaryDisplayID(task.Summary)
}

func taskSummaryDisplayID(summary *taskpb.TaskSummary) string {
	return summary.ShortId
}
