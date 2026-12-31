package workflow_test

import (
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/workflow"
	"core/shared/runtimeids"
)

func TestCompletionSchemaSessionOwnership(t *testing.T) {
	taskID := runtimeids.NewTaskID()
	id := testsetup.WorkflowID(t, "ownership")
	ref, err := workflow.NewCurrentNodeReference(taskID, "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	current := workflow.CurrentNode{Reference: ref, AgentExecutionSelection: &workflow.AgentExecutionSelection{Assignee: "coder"}}
	coder := workflow.TargetAgentRole{Identity: "coder", ExplicitAgentCallable: true, Thinking: workflow.ThinkingCapability{ReasoningCapable: true, Finite: true, Levels: []string{"low", "high"}}}
	writer := workflow.TargetAgentRole{Identity: "writer", ExplicitAgentCallable: true}
	catalog := selectorCatalog{explicit: []workflow.TargetAgentRole{coder, writer}, configured: map[string]workflow.TargetAgentRole{"coder": coder, "writer": writer}}
	assignee := workflow.Parameter{Key: "role", Purpose: workflow.ParameterPurposeTargetAssignee}
	thinking := workflow.Parameter{Key: "thinking", Purpose: workflow.ParameterPurposeTargetThinking}
	for _, tc := range []struct {
		name    string
		changes bool
	}{
		{"retained target no longer needs assignee", true},
		{"selected source retains thinking levels", true},
		{"fanout copies have independent snapshots", false},
		{"previous target aliases current Session", true},
		{"previous target owns another Session", false},
		{"fixed thinking role ignores unrelated Agents", false},
		{"compacted other Session changes retained thinking", true},
		{"independent Sessions with identical roles", false},
		{"earlier allocation survives compaction in a loop", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := workflow.Definition{ID: id, Nodes: []workflow.Node{
				testAgentNode(id, "a", "a", "A", workflow.NodeFields{SubagentRole: "coder"}),
				testAgentNode(id, "b", "b", "B", workflow.NodeFields{SubagentRole: "writer"}),
				testAgentNode(id, "c", "c", "C", workflow.NodeFields{SubagentRole: "writer"}),
			}, TransitionGroups: []workflow.TransitionGroup{
				{ID: "out", SourceNodeID: "a", TransitionID: "go"},
				{ID: "back", SourceNodeID: "b", TransitionID: "next"},
			}, Edges: []workflow.Edge{
				{ID: "ab", TransitionGroupID: "out", TargetNodeID: "b", ContextMode: workflow.ContextModeContinueSession},
				{ID: "bc", TransitionGroupID: "back", TargetNodeID: "c", ContextMode: workflow.ContextModeContinueSession},
			}}
			out, back := &def.Edges[0], &def.Edges[1]
			var retained []workflow.CompletionSession
			assignment := current
			switch tc.name {
			case "earlier allocation survives compaction in a loop":
				out.ContextMode = workflow.ContextModeNewSession
				out.TargetNodeID = "c"
				def.Nodes[2] = testAgentNode(id, "c", "c", "C", workflow.NodeFields{SubagentRole: "coder"})
				def.Nodes = append(def.Nodes, testAgentNode(id, "p", "p", "P", workflow.NodeFields{SubagentRole: "writer"}), testAgentNode(id, "d", "d", "D", workflow.NodeFields{SubagentRole: "writer"}))
				back.TargetNodeID = "p"
				back.ContextSource.Kind = workflow.ContextSourcePreviousTargetOrNew
				back.ThinkingSelection = workflow.ThinkingSelectionPreviousNode
				back.Parameters = []workflow.Parameter{thinking}
				def.TransitionGroups = append(def.TransitionGroups,
					workflow.TransitionGroup{ID: "save", SourceNodeID: "c", TransitionID: "save"},
					workflow.TransitionGroup{ID: "again", SourceNodeID: "p", TransitionID: "again"},
					workflow.TransitionGroup{ID: "compact", SourceNodeID: "c", TransitionID: "compact"},
					workflow.TransitionGroup{ID: "return", SourceNodeID: "d", TransitionID: "return"})
				def.Edges = append(def.Edges,
					workflow.Edge{ID: "cp", TransitionGroupID: "save", TargetNodeID: "p", ContextMode: workflow.ContextModeContinueSession},
					workflow.Edge{ID: "pc", TransitionGroupID: "again", TargetNodeID: "c", ContextMode: workflow.ContextModeNewSession},
					workflow.Edge{ID: "cd", TransitionGroupID: "compact", TargetNodeID: "d", ContextMode: workflow.ContextModeCompactAndContinueSession},
					workflow.Edge{ID: "db", TransitionGroupID: "return", TargetNodeID: "b", ContextMode: workflow.ContextModeContinueSession, ContextSource: workflow.ContextSource{Kind: workflow.ContextSourceSelectedNode, NodeKey: "a"}})
			case "fixed thinking role ignores unrelated Agents", "compacted other Session changes retained thinking", "independent Sessions with identical roles":
				out.ContextMode = workflow.ContextModeNewSession
				out.TargetNodeID = "c"
				out.Parameters = []workflow.Parameter{{Key: "thinking", Description: "Effort", Purpose: workflow.ParameterPurposeOrdinary}}
				def.Nodes[2] = testAgentNode(id, "c", "c", "C", workflow.NodeFields{SubagentRole: "coder"})
				back.ContextSource.Kind = workflow.ContextSourcePreviousTarget
				back.ThinkingSelection = workflow.ThinkingSelectionPreviousNode
				back.Parameters = []workflow.Parameter{{Key: "thinking", Description: "Effort", Purpose: workflow.ParameterPurposeTargetThinking}}
				source := workflow.NodeID("c")
				if tc.name == "independent Sessions with identical roles" {
					def.Nodes = append(def.Nodes, testAgentNode(id, "p", "p", "P", workflow.NodeFields{SubagentRole: "coder"}))
					def.TransitionGroups = append(def.TransitionGroups, workflow.TransitionGroup{ID: "fresh", SourceNodeID: "c", TransitionID: "fresh"})
					def.Edges = append(def.Edges, workflow.Edge{ID: "cp", TransitionGroupID: "fresh", TargetNodeID: "p", ContextMode: workflow.ContextModeNewSession})
					source = "p"
				}
				if tc.changes || source == "p" {
					from := source
					source = "d"
					def.Nodes = append(def.Nodes, testAgentNode(id, "d", "d", "D", workflow.NodeFields{SubagentRole: "writer"}))
					def.TransitionGroups = append(def.TransitionGroups, workflow.TransitionGroup{ID: "compact", SourceNodeID: from, TransitionID: "compact"})
					def.Edges = append(def.Edges, workflow.Edge{ID: "cd", TransitionGroupID: "compact", TargetNodeID: "d", ContextMode: workflow.ContextModeCompactAndContinueSession})
				}
				def.TransitionGroups = append(def.TransitionGroups, workflow.TransitionGroup{ID: "return", SourceNodeID: source, TransitionID: "return"})
				def.Edges = append(def.Edges, workflow.Edge{ID: "cb", TransitionGroupID: "return", TargetNodeID: "b", ContextMode: workflow.ContextModeContinueSession, ContextSource: workflow.ContextSource{Kind: workflow.ContextSourceSelectedNode, NodeKey: "a"}})
			case "previous target aliases current Session", "previous target owns another Session":
				out.ContextSource.Kind = workflow.ContextSourcePreviousTarget
				back.Parameters = []workflow.Parameter{{Key: "summary", Purpose: workflow.ParameterPurposeOrdinary}}
				target, err := workflow.NewCurrentNodeReference(taskID, "b", nil)
				if err != nil {
					t.Fatal(err)
				}
				sessionID := runtimeids.NewSessionID()
				assignment.SessionID = &sessionID
				retained = []workflow.CompletionSession{{SessionReuseAssociation: workflow.SessionReuseAssociation{CurrentNode: target, SessionID: sessionID}, Selection: &workflow.AgentExecutionSelection{Assignee: "writer"}}}
				if tc.name == "previous target owns another Session" {
					retained[0].SessionID = runtimeids.NewSessionID()
				}
			case "retained target no longer needs assignee":
				out.ContextSource.Kind = workflow.ContextSourcePreviousTargetOrNew
				out.AssigneeSelection = workflow.AssigneeSelectionPreviousNode
				out.Parameters = []workflow.Parameter{assignee}
				back.TargetNodeID = "a"
				back.ContextSource.Kind = workflow.ContextSourcePreviousTarget
			case "selected source retains thinking levels":
				back.ContextSource = workflow.ContextSource{Kind: workflow.ContextSourceSelectedNode, NodeKey: "a"}
				back.ThinkingSelection = workflow.ThinkingSelectionPreviousNode
				back.Parameters = []workflow.Parameter{thinking}
			default:
				back.Parameters = []workflow.Parameter{{Key: "summary", Purpose: workflow.ParameterPurposeOrdinary}}
				def.Edges = append(def.Edges, workflow.Edge{ID: "ac", TransitionGroupID: "out", TargetNodeID: "c", ContextMode: workflow.ContextModeContinueSession})
			}
			got, err := workflow.CompletionSchemaMayChange(def, assignment, []workflow.CompletionTransition{{ID: "go", Parameters: out.Parameters}}, catalog, retained)
			if err != nil || got != tc.changes {
				t.Fatalf("changes = %v, %v; want %v", got, err, tc.changes)
			}
		})
	}
}

func TestCompletionSchemaAcrossReplanning(t *testing.T) {
	taskID := runtimeids.NewTaskID()
	id := testsetup.WorkflowID(t, "replanning")
	plan := testAgentNode(id, "plan", "plan", "Plan", workflow.NodeFields{SubagentRole: "coder"})
	implement := testAgentNode(id, "implement", "implement", "Implement", workflow.NodeFields{SubagentRole: "coder"})
	planField := workflow.Parameter{Key: "plan_file", Description: "Path to plan", Purpose: workflow.ParameterPurposeOrdinary}
	summary := workflow.Parameter{Key: "summary", Description: "Implementation summary", Purpose: workflow.ParameterPurposeOrdinary}
	for _, tc := range []struct {
		name       string
		from       workflow.NodeID
		returnMode workflow.ContextMode
		output     workflow.Parameter
		changes    bool
	}{
		{"planning ends at compaction", "plan", workflow.ContextModeContinueSession, summary, false},
		{"return changes schema", "implement", workflow.ContextModeContinueSession, summary, true},
		{"both directions compact", "implement", workflow.ContextModeCompactAndContinueSession, summary, false},
		{"single transition IDs omitted", "implement", workflow.ContextModeContinueSession, planField, false},
		{"field description changes prefix", "implement", workflow.ContextModeContinueSession, workflow.Parameter{Key: planField.Key, Description: "Revised path", Purpose: workflow.ParameterPurposeOrdinary}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := workflow.NewCurrentNodeReference(taskID, tc.from, nil)
			if err != nil {
				t.Fatal(err)
			}
			def := workflow.Definition{ID: id, Nodes: []workflow.Node{plan, implement},
				TransitionGroups: []workflow.TransitionGroup{
					{ID: "forward", SourceNodeID: "plan", TransitionID: "implement"},
					{ID: "back", SourceNodeID: "implement", TransitionID: "replan"},
				},
				Edges: []workflow.Edge{
					{ID: "to_implementation", TransitionGroupID: "forward", TargetNodeID: "implement", ContextMode: workflow.ContextModeCompactAndContinueSession, Parameters: []workflow.Parameter{planField}},
					{ID: "to_plan", TransitionGroupID: "back", TargetNodeID: "plan", ContextMode: tc.returnMode, Parameters: []workflow.Parameter{tc.output}},
				},
			}
			current := workflow.CompletionTransition{ID: "replan", Parameters: []workflow.Parameter{tc.output}}
			if tc.from == "plan" {
				current = workflow.CompletionTransition{ID: "implement", Parameters: []workflow.Parameter{planField}}
			}
			changes, err := workflow.CompletionSchemaMayChange(def, workflow.CurrentNode{Reference: ref}, []workflow.CompletionTransition{current}, nil, nil)
			if err != nil || changes != tc.changes {
				t.Fatalf("schema changes = %v, %v; want %v", changes, err, tc.changes)
			}
		})
	}
}
