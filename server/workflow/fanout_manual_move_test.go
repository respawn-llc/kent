package workflow_test

import (
	"fmt"
	"testing"

	"core/server/workflow"
)

func TestFrozenFanoutRequiresOneArrivalPathPerBranch(t *testing.T) {
	def := fanoutWorkflow(t)
	keys := []workflow.TransitionBranchKey{"split_b", "split_a"}
	resolution, ok := workflow.ResolveFanoutJoin(def, keys)
	if !ok || resolution.BranchJoinEdges["split_a"].Key != "join_a" || resolution.BranchJoinEdges["split_b"].Key != "join_b" {
		t.Fatalf("frozen branches resolved to %v", resolution)
	}
	if _, ok := workflow.ResolveFanoutJoin(def, []workflow.TransitionBranchKey{" split_a ", "split_b"}); ok {
		t.Fatal("accepted a different frozen branch identity")
	}

	// Each decision reconverges before the next one. All paths share the
	// same final edge, but a frozen branch cannot identify a unique route.
	source := workflow.NodeID("node_impl_a")
	for i := range 32 {
		key := fmt.Sprintf("step_%d", i)
		target := workflow.NodeID(key)
		def.Nodes = append(def.Nodes, testAgentNode(def.ID, target, workflow.ModelKey(key), key, workflow.NodeFields{SubagentRole: "coder"}))
		for _, choice := range []string{"left", "right"} {
			id := workflow.TransitionGroupID(key + "_" + choice)
			def.TransitionGroups = append(def.TransitionGroups, workflow.TransitionGroup{WorkflowID: def.ID, ID: id, SourceNodeID: source, TransitionID: workflow.TransitionID(id)})
			def.Edges = append(def.Edges, workflow.Edge{WorkflowID: def.ID, ID: workflow.EdgeID(id), Key: workflow.ModelKey(id), TransitionGroupID: id, TargetNodeID: target})
		}
		source = target
	}
	for i := range def.TransitionGroups {
		if def.TransitionGroups[i].ID == "group_impl_a_join" {
			def.TransitionGroups[i].SourceNodeID = source
		}
	}
	if _, ok := workflow.ResolveFanoutJoin(def, keys); ok {
		t.Fatal("accepted ambiguous arrival")
	}
	scope := workflow.ResolvePromptSessionNodeScope(def, source, "node_join", nil)
	if scope.BranchKey == nil || *scope.BranchKey != "split_a" {
		t.Fatalf("branch membership lost after reconvergence: %+v", scope)
	}
}

func TestSerialTransitionRequiresFanoutSiblings(t *testing.T) {
	def := fanoutWorkflow(t)
	def.Nodes = append(def.Nodes,
		testAgentNode(def.ID, "node_impl_a_detail", "impl_a_detail", "Implement A Detail", workflow.NodeFields{SubagentRole: "coder"}),
		testAgentNode(def.ID, "node_impl_b_detail", "impl_b_detail", "Implement B Detail", workflow.NodeFields{SubagentRole: "coder"}),
	)
	def.TransitionGroups = append(def.TransitionGroups,
		workflow.TransitionGroup{WorkflowID: def.ID, ID: "group_impl_a_detail", SourceNodeID: "node_impl_a", TransitionID: "detail", DisplayName: "Detail"},
		workflow.TransitionGroup{WorkflowID: def.ID, ID: "group_impl_b_detail", SourceNodeID: "node_impl_b", TransitionID: "detail", DisplayName: "Detail"},
	)
	for index := range def.TransitionGroups {
		switch def.TransitionGroups[index].ID {
		case "group_impl_a_join":
			def.TransitionGroups[index].SourceNodeID = "node_impl_a_detail"
		case "group_impl_b_join":
			def.TransitionGroups[index].SourceNodeID = "node_impl_b_detail"
		}
	}
	def.Edges = append(def.Edges,
		workflow.Edge{WorkflowID: def.ID, ID: "edge_impl_a_detail", Key: "detail_a", TransitionGroupID: "group_impl_a_detail", TargetNodeID: "node_impl_a_detail", ContextMode: workflow.ContextModeNewSession},
		workflow.Edge{WorkflowID: def.ID, ID: "edge_impl_b_detail", Key: "detail_b", TransitionGroupID: "group_impl_b_detail", TargetNodeID: "node_impl_b_detail", ContextMode: workflow.ContextModeNewSession},
	)

	tests := []struct {
		name     string
		groupID  workflow.TransitionGroupID
		requires bool
	}{
		{name: "normal serial transition", groupID: "group_start", requires: false},
		{name: "fanout transition", groupID: "group_split", requires: false},
		{name: "serial transition in branch A", groupID: "group_impl_a_detail", requires: true},
		{name: "serial transition in branch B", groupID: "group_impl_b_detail", requires: true},
		{name: "transition after join", groupID: "group_join_done", requires: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workflow.SerialTransitionRequiresFanoutSiblings(def, tt.groupID); got != tt.requires {
				t.Fatalf("SerialTransitionRequiresFanoutSiblings(%q) = %t, want %t", tt.groupID, got, tt.requires)
			}
		})
	}
}
