package workflowscript

import (
	"core/shared/runtimeids"
	"fmt"

	"core/server/workflow"
)

type CurrentNodeIdentity struct {
	TaskID              runtimeids.TaskID             `json:"task_id"`
	NodeID              workflow.NodeID               `json:"node_id"`
	TransitionBranchKey *workflow.TransitionBranchKey `json:"transition_branch_key,omitempty"`
}

func IdentityForCurrentNode(reference workflow.CurrentNodeReference) (CurrentNodeIdentity, error) {
	if err := reference.Validate(); err != nil {
		return CurrentNodeIdentity{}, fmt.Errorf("workflow script current node: %w", err)
	}
	identity := CurrentNodeIdentity{
		TaskID: reference.TaskID,
		NodeID: reference.NodeID,
	}
	if branchKey, branchScoped := reference.TransitionBranchKey(); branchScoped {
		identity.TransitionBranchKey = &branchKey
	}
	return identity, nil
}
