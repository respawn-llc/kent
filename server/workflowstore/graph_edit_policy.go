package workflowstore

import (
	"context"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

type WorkflowGraphEditPolicyImpact struct {
	ActiveCurrentNodeCount               int64
	PendingApprovalCount                 int64
	StartNodeChangeCount                 int64
	LastTerminalChangeCount              int64
	TaskReferencedNodeKindChangeCount    int64
	TaskReferencedNodeKindChangeRefCount int64
	HistoryReinterpretingEdgeChangeCount int64
	HistoryReinterpretingEdgeRefCount    int64
}

type workflowGraphEditPolicyStructuralDescriptor struct {
	StartNodeChanges    []workflow.NodeID
	LastTerminalChanges []workflow.NodeID
	NodeKindChanges     []workflow.NodeID
	HistoryEdgeChanges  []workflow.EdgeID
}

func describeWorkflowGraphSave(current, next preparedWorkflowGraphSave) workflowGraphSaveStructuralDescriptor {
	var changes workflowGraphSaveStructuralDescriptor
	removed := &changes.Removed
	nextGroups := make(map[string]bool, len(next.nodeGroups))
	for _, group := range next.nodeGroups {
		nextGroups[group.ID] = true
	}
	for _, group := range current.nodeGroups {
		if !nextGroups[group.ID] {
			removed.nodeGroups = append(removed.nodeGroups, group.ID)
		}
	}
	nextTransitions := make(map[workflow.TransitionGroupID]bool, len(next.transitionGroups))
	for _, group := range next.transitionGroups {
		nextTransitions[group.ID] = true
	}
	for _, group := range current.transitionGroups {
		if !nextTransitions[group.ID] {
			removed.transitionGroups = append(removed.transitionGroups, group.ID)
		}
	}
	nextNodes := map[workflow.NodeID]NodeRecord{}
	nextTerminalCount := int64(0)
	for _, node := range next.nodes {
		nextNodes[node.ID] = node
		if node.Kind == workflow.NodeKindTerminal {
			nextTerminalCount++
		}
	}
	descriptor := &changes.EditPolicy
	currentTerminalIDs := []workflow.NodeID{}
	for _, currentNode := range current.nodes {
		nextNode, exists := nextNodes[currentNode.ID]
		if !exists {
			removed.nodes = append(removed.nodes, currentNode.ID)
		}
		if currentNode.Kind == workflow.NodeKindStart && (!exists || nextNode.Kind != workflow.NodeKindStart) {
			descriptor.StartNodeChanges = append(descriptor.StartNodeChanges, currentNode.ID)
		}
		if currentNode.Kind == workflow.NodeKindTerminal {
			currentTerminalIDs = append(currentTerminalIDs, currentNode.ID)
		}
		if exists && currentNode.Kind != nextNode.Kind {
			descriptor.NodeKindChanges = append(descriptor.NodeKindChanges, currentNode.ID)
		}
	}
	if len(currentTerminalIDs) > 0 && nextTerminalCount == 0 {
		descriptor.LastTerminalChanges = append(descriptor.LastTerminalChanges, currentTerminalIDs...)
	}
	nextEdges := workflowGraphEdgesByID(next.edges)
	for _, currentEdge := range current.edges {
		nextEdge, exists := nextEdges[currentEdge.ID]
		if !exists {
			removed.edges = append(removed.edges, currentEdge.ID)
			continue
		}
		if workflowEdgeHistoryReinterpretingChange(currentEdge, nextEdge) {
			descriptor.HistoryEdgeChanges = append(descriptor.HistoryEdgeChanges, currentEdge.ID)
		}
	}
	return changes
}

func (plan *workflowGraphSavePlan) evaluateImpact(ctx context.Context, q *sqlitegen.Queries, req WorkflowGraphSaveRequest) error {
	removed, edits := plan.Structural.Removed, plan.Structural.EditPolicy
	nodes, err := graphTaskReferences(ctx, removed.nodes, WorkflowGraphEntityTypeNode, q.CountTaskNodeReferences)
	if err != nil {
		return err
	}
	edges, err := graphTaskReferences(ctx, removed.edges, WorkflowGraphEntityTypeEdge, q.CountTaskEdgeReferences)
	if err != nil {
		return err
	}
	kinds, err := graphTaskReferences(ctx, edits.NodeKindChanges, WorkflowGraphEntityTypeNode, q.CountTaskNodeReferences)
	if err != nil {
		return err
	}
	routes, err := graphTaskReferences(ctx, edits.HistoryEdgeChanges, WorkflowGraphEntityTypeEdge, q.CountTaskEdgeReferences)
	if err != nil {
		return err
	}
	plan.Impact = workflowGraphSaveRemovedImpact(removed)
	plan.Impact.NodeTaskReferenceCount = nodes.count
	plan.Impact.EdgeTaskReferenceCount = edges.count
	plan.EditPolicyImpact = WorkflowGraphEditPolicyImpact{
		StartNodeChangeCount:                 int64(len(edits.StartNodeChanges)),
		LastTerminalChangeCount:              int64(len(edits.LastTerminalChanges)),
		TaskReferencedNodeKindChangeCount:    int64(len(kinds.entities)),
		TaskReferencedNodeKindChangeRefCount: kinds.count,
		HistoryReinterpretingEdgeChangeCount: int64(len(routes.entities)),
		HistoryReinterpretingEdgeRefCount:    routes.count,
	}
	plan.Blockers = workflowGraphSaveBlockers(req, plan.Impact, nodes.entities, edges.entities)
	plan.Blockers = append(plan.Blockers, workflowGraphEditPolicyBlockers(plan.EditPolicyImpact,
		workflowGraphNodeEntityReferences(edits.StartNodeChanges),
		workflowGraphNodeEntityReferences(edits.LastTerminalChanges),
		kinds.entities, routes.entities)...)
	return nil
}

func (plan *workflowGraphSavePlan) loadActivity(ctx context.Context, q *sqlitegen.Queries, workflowID runtimeids.WorkflowID) error {
	active, err := q.GetWorkflowGraphActiveWorkPolicyImpact(ctx, workflowID)
	if err != nil {
		return err
	}
	plan.EditPolicyImpact.ActiveCurrentNodeCount = active.ActiveCurrentNodeCount
	plan.EditPolicyImpact.PendingApprovalCount = active.PendingApprovalCount
	return nil
}

type graphReferences struct {
	count    int64
	entities []WorkflowGraphEntityReference
}

func graphTaskReferences[ID ~string](ctx context.Context, ids []ID, kind workflowcontract.WorkflowGraphEntityType, count func(context.Context, []byte) (int64, error)) (graphReferences, error) {
	var refs graphReferences
	for _, id := range ids {
		blob, err := runtimeids.GraphEntityIDBlob(string(id))
		if err != nil {
			return graphReferences{}, err
		}
		n, err := count(ctx, blob)
		if err != nil {
			return graphReferences{}, err
		}
		if n > 0 {
			refs.count += n
			refs.entities = append(refs.entities, WorkflowGraphEntityReference{EntityType: kind, EntityID: string(id)})
		}
	}
	refs.entities = canonicalWorkflowGraphEntityReferences(refs.entities)
	return refs, nil
}

func workflowGraphSaveRemovedImpact(removed removedWorkflowGraphRows) WorkflowGraphSaveImpact {
	entities := make([]WorkflowGraphEntityReference, 0, len(removed.nodeGroups)+len(removed.nodes)+len(removed.transitionGroups)+len(removed.edges))
	for _, id := range removed.nodeGroups {
		entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeNodeGroup, EntityID: id})
	}
	for _, id := range removed.nodes {
		entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeNode, EntityID: string(id)})
	}
	for _, id := range removed.transitionGroups {
		entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeTransitionGroup, EntityID: string(id)})
	}
	for _, id := range removed.edges {
		entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeEdge, EntityID: string(id)})
	}
	return WorkflowGraphSaveImpact{
		GraphImpactCounts: GraphImpactCounts{
			RemovedNodeGroupCount:       int64(len(removed.nodeGroups)),
			RemovedNodeCount:            int64(len(removed.nodes)),
			RemovedTransitionGroupCount: int64(len(removed.transitionGroups)),
			RemovedEdgeCount:            int64(len(removed.edges)),
		},
		RemovedEntities: canonicalWorkflowGraphEntityReferences(entities),
	}
}

func workflowEdgeHistoryReinterpretingChange(current workflow.Edge, next workflow.Edge) bool {
	return current.TransitionGroupID != next.TransitionGroupID ||
		current.TargetNodeID != next.TargetNodeID
}

func workflowGraphEdgesByID(edges []workflow.Edge) map[workflow.EdgeID]workflow.Edge {
	out := make(map[workflow.EdgeID]workflow.Edge, len(edges))
	for _, edge := range edges {
		out[edge.ID] = edge
	}
	return out
}

func workflowGraphEditPolicyBlockers(
	impact WorkflowGraphEditPolicyImpact,
	startNodeChanges []WorkflowGraphEntityReference,
	lastTerminalChanges []WorkflowGraphEntityReference,
	nodeKindChanges []WorkflowGraphEntityReference,
	historyEdgeChanges []WorkflowGraphEntityReference,
) []WorkflowGraphSaveBlocker {
	blockers := []WorkflowGraphSaveBlocker{}
	if impact.StartNodeChangeCount > 0 {
		blockers = append(blockers, WorkflowGraphSaveBlocker{Code: "start_node_changed", Message: "The workflow start node cannot be removed, replaced, or changed to another kind.", Count: impact.StartNodeChangeCount, AffectedEntities: startNodeChanges})
	}
	if impact.LastTerminalChangeCount > 0 {
		blockers = append(blockers, WorkflowGraphSaveBlocker{Code: "last_terminal_changed", Message: "Workflow graph changes must leave at least one terminal node.", Count: impact.LastTerminalChangeCount, AffectedEntities: lastTerminalChanges})
	}
	if impact.TaskReferencedNodeKindChangeCount > 0 {
		blockers = append(blockers, WorkflowGraphSaveBlocker{Code: "task_referenced_node_kind_changed", Message: "Workflow node kind changes are blocked for nodes referenced by existing tasks.", Count: impact.TaskReferencedNodeKindChangeRefCount, AffectedEntities: nodeKindChanges})
	}
	if impact.HistoryReinterpretingEdgeChangeCount > 0 {
		blockers = append(blockers, WorkflowGraphSaveBlocker{Code: "task_referenced_edge_group_changed", Message: "Transition branch routing changes are blocked for branches referenced by existing tasks.", Count: impact.HistoryReinterpretingEdgeRefCount, AffectedEntities: historyEdgeChanges})
	}
	return blockers
}

func workflowGraphNodeEntityReferences(nodeIDs []workflow.NodeID) []WorkflowGraphEntityReference {
	entities := make([]WorkflowGraphEntityReference, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		entities = append(entities, WorkflowGraphEntityReference{
			EntityType: WorkflowGraphEntityTypeNode,
			EntityID:   string(nodeID),
		})
	}
	return canonicalWorkflowGraphEntityReferences(entities)
}
