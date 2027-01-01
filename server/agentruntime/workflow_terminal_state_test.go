package runtime

import (
	"core/internal/testharness/idfixture"

	"testing"

	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
)

func TestWorkflowSessionStateRequiresValidTaskAndWorkflowIdentity(t *testing.T) {
	validWorkflowID := runtimeids.NewWorkflowID()
	for _, testCase := range []struct {
		name       string
		taskID     runtimeids.TaskID
		nodeID     workflow.NodeID
		workflowID runtimeids.WorkflowID
		wantState  bool
	}{
		{name: "missing task", workflowID: validWorkflowID},
		{name: "blank task", taskID: runtimeids.TaskID{}, workflowID: validWorkflowID},
		{name: "missing node", taskID: idfixture.TaskID("task-1"), workflowID: validWorkflowID},
		{name: "missing workflow", taskID: idfixture.TaskID("task-1"), nodeID: "node-1"},
		{name: "valid identity", taskID: idfixture.TaskID("task-1"), nodeID: "node-1", workflowID: validWorkflowID, wantState: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			execution := &workflowruntime.CurrentNodeExecutionConfig{
				PromptContract: workflowruntime.PromptContract{
					Instructions: workflowruntime.TaskInstructions{
						CurrentNode: workflow.CurrentNodeReference{TaskID: testCase.taskID, NodeID: testCase.nodeID},
						WorkflowID:  testCase.workflowID,
					},
				},
				ScopeID: runtimeids.NewExecutionScopeID(),
			}
			engine := &Engine{
				currentNodeExecution: newCurrentNodeExecutionState(),
			}
			engine.currentNodeExecution.config = execution

			state, err := engine.WorkflowSessionState()
			if testCase.wantState && err != nil {
				t.Fatalf("WorkflowSessionState() error = %v", err)
			}
			if !testCase.wantState && err == nil {
				t.Fatal("WorkflowSessionState() error = nil for invalid active identity")
			}
			if (state != nil) != testCase.wantState {
				t.Fatalf("WorkflowSessionState() = %+v, want state present = %v", state, testCase.wantState)
			}
			if state != nil && !state.CurrentNode.Equal(execution.Instructions.CurrentNode) {
				t.Fatalf("WorkflowSessionState Current Node = %+v, want %+v", state.CurrentNode, execution.Instructions.CurrentNode)
			}
		})
	}
}
