package workflowstore

import (
	"slices"

	"core/server/workflow"
)

func NewWorkflowGraphSaveRequest(definition workflow.Definition, expectedVersion int64) WorkflowGraphSaveRequest {
	request := WorkflowGraphSaveRequest{
		WorkflowID:      definition.ID,
		ExpectedVersion: expectedVersion,
	}
	for index, group := range definition.NodeGroups {
		group.WorkflowID = definition.ID
		group.SortOrder = int64(index * 100)
		request.NodeGroups = append(request.NodeGroups, group)
	}
	for _, node := range definition.Nodes {
		record := nodeRecord(node)
		record.WorkflowID = definition.ID
		request.Nodes = append(request.Nodes, record)
	}
	for _, group := range definition.TransitionGroups {
		group.WorkflowID = definition.ID
		request.TransitionGroups = append(request.TransitionGroups, group)
	}
	for _, edge := range definition.Edges {
		edge.WorkflowID = definition.ID
		edge.Parameters = slices.Clone(edge.Parameters)
		edge.InputBindings = slices.Clone(edge.InputBindings)
		edge.OutputRequirements = slices.Clone(edge.OutputRequirements)
		request.Edges = append(request.Edges, edge)
	}
	return request
}
