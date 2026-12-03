package workflowfile

import (
	"core/server/workflow"
	"go.yaml.in/yaml/v3"
)

// In the typed tree, null marks a known but omitted field. Absence means the
// schema does not own the key. Only Render interprets these markers.
func omitField(n *yaml.Node, field string) {
	*value(n, field) = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
}

func (d Definition) MarshalYAML() (any, error) {
	type fields Definition
	if d.ExecutionTargetPolicy == nil {
		d.ExecutionTargetPolicy = &ExecutionTarget{}
	}
	var n yaml.Node
	if err := n.Encode(fields(d)); err != nil {
		return nil, err
	}
	if d.Description == "" {
		omitField(&n, "description")
	}
	if len(d.Groups) == 0 {
		omitField(&n, "groups")
	}
	return &n, nil
}
func (p ExecutionTarget) MarshalYAML() (any, error) {
	type fields ExecutionTarget
	v := p.Effective()
	var tree yaml.Node
	if err := tree.Encode(fields(v)); err != nil {
		return nil, err
	}
	if v.Mode == workflow.DefaultExecutionTargetPolicy().Mode {
		omitField(&tree, "mode")
	}
	tree.Tag = omitEmptyMapping
	return &tree, nil
}

const omitEmptyMapping = "!omit-empty"
const retainAuthoredNull = "!retain-authored-null"

func omitted(n *yaml.Node) bool {
	return n.ShortTag() == "!!null" || n.Tag == retainAuthoredNull
}

func (n Node) MarshalYAML() (any, error) {
	type fields Node
	var tree yaml.Node
	if err := tree.Encode(fields(n)); err != nil {
		return nil, err
	}
	if len(n.JoinInputProviders) == 0 {
		omitField(&tree, "join_inputs")
	}
	return &tree, nil
}
func (b Branch) MarshalYAML() (any, error) {
	type fields Branch
	b = b.Effective()
	var n yaml.Node
	if err := n.Encode(fields(b)); err != nil {
		return nil, err
	}
	if b.AssigneeSelection == SelectionDefault {
		omitField(&n, "assignee_selection")
	}
	if b.ThinkingSelection == SelectionDefault {
		omitField(&n, "thinking_selection")
	}
	if b.ContextMode == defaultContextMode {
		omitField(&n, "context_mode")
	}
	if !b.RequiresApproval {
		omitField(&n, "requires_approval")
	}
	if len(b.Parameters) == 0 {
		omitField(&n, "parameters")
	} else {
		for i, p := range b.Parameters {
			item := value(&n, "parameters").Content[i]
			if p.Key == nil {
				value(item, "key").Tag = retainAuthoredNull
			}
			if p.Purpose == defaultParameterPurpose {
				omitField(item, "purpose")
			}
			if p.Description == "" {
				omitField(item, "description")
			}
		}
	}
	return &n, nil
}
