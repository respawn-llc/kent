package workflow

import (
	"core/shared/config"
	"strings"
)

type StarterNode struct {
	Key  ModelKey
	Kind NodeKind
	Name string
}

func StarterNodes() [2]StarterNode {
	return [2]StarterNode{{"backlog", NodeKindStart, "Backlog"}, {"done", NodeKindTerminal, "Done"}}
}

// AuthoredNodeSettings retains field presence until a candidate has been
// checked against its Node kind. NewNode projects only applicable fields.
type AuthoredNodeSettings struct {
	Assignee, CompletionMode, ScriptPath *string
	HasJoinInputs                        bool
}

const CodeInapplicableNodeField ValidationErrorCode = "workflow.validation.inapplicable_node_field"

func (s AuthoredNodeSettings) Validate(id NodeIdentity, kind NodeKind) []ValidationError {
	var issues []ValidationError
	add := func(code ValidationErrorCode, field, message string) {
		v := ValidationError{Code: code, FieldName: field, Message: message, NodeID: &id.ID, NodeKey: &id.Key, NodeKind: &kind, WorkflowID: &id.WorkflowID, BlocksContext: true}
		if field == "completion_mode" {
			v.CompletionMode = s.CompletionMode
		}
		issues = append(issues, v)
	}
	if s.ScriptPath != nil && kind != NodeKindScript {
		add(CodeInapplicableNodeField, "script_path", "script path requires a Script Node")
	}
	if s.HasJoinInputs && kind != NodeKindJoin {
		add(CodeInapplicableNodeField, "join_inputs", "Join inputs require a Join Node")
	}
	if s.Assignee != nil && kind != NodeKindAgent {
		add(CodeInapplicableNodeField, "subagent_role", "assignee requires an Agent Node")
	}
	if s.CompletionMode != nil {
		if kind != NodeKindAgent {
			add(CodeNonAgentCompletionMode, "completion_mode", "completion mode overrides require an Agent Node")
		} else if !config.WorkflowCompletionMode(strings.TrimSpace(*s.CompletionMode)).Valid() {
			add(CodeUnsupportedCompletionMode, "completion_mode", "unsupported completion mode")
		}
	}
	return issues
}
