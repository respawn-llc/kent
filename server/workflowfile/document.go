// Package workflowfile owns Kent's authored Workflow document.
package workflowfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"core/server/workflow"
	"core/shared/runtimeids"
	"core/shared/workflowkey"
	"go.yaml.in/yaml/v3"
)

type Key string

func (k Key) MarshalYAML() (any, error) {
	if k == "" {
		return nil, nil
	}
	return string(k), nil
}

const SchemaVersion = 1
const defaultContextMode = workflow.ContextModeNewSession
const defaultParameterPurpose = workflow.ParameterPurposeOrdinary

type yamlFields map[string]yaml.Node

func target(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}
func effectiveFields(n *yaml.Node) (yamlFields, error) {
	n = target(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil, errors.New("expected a YAML mapping")
	}
	var fields yamlFields
	err := n.Decode(&fields)
	return fields, err
}
func (f yamlFields) get(key string) *yaml.Node {
	n, ok := f[key]
	if !ok {
		return nil
	}
	return target(&n)
}
func (f yamlFields) positive(key string) (int64, error) {
	n := f.get(key)
	var v int64
	if n == nil || n.ShortTag() != "!!int" || n.Decode(&v) != nil || v <= 0 {
		return 0, fmt.Errorf("expected positive integer %s", key)
	}
	return v, nil
}

type Keyed[V any] map[Key]V

func (m *Keyed[V]) UnmarshalYAML(n *yaml.Node) error {
	if err := checkKeyTags(n, map[*yaml.Node]bool{}); err != nil {
		return err
	}
	fields, err := effectiveFields(n)
	if err != nil {
		return err
	}
	items := make(Keyed[V], len(fields))
	for name := range fields {
		var key Key
		if err := key.UnmarshalText([]byte(name)); err != nil {
			return err
		}
		node := fields.get(name)
		if node.Kind != yaml.MappingNode {
			return fmt.Errorf("expected a mapping for %q", name)
		}
		var item V
		if err := node.Decode(&item); err != nil {
			return err
		}
		items[key] = item
	}
	*m = items
	return nil
}

func checkKeyTags(n *yaml.Node, seen map[*yaml.Node]bool) error {
	n = target(n)
	if seen[n] {
		return nil
	}
	seen[n] = true
	switch n.Kind {
	case yaml.SequenceNode:
		for _, part := range n.Content {
			if err := checkKeyTags(part, seen); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		names := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k := target(n.Content[i])
			if isMergeKey(n.Content[i]) {
				if err := checkKeyTags(n.Content[i+1], seen); err != nil {
					return err
				}
			} else if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return fmt.Errorf("expected a string key at line %d", k.Line)
			} else if names[k.Value] {
				return fmt.Errorf("duplicate key %q at line %d", k.Value, n.Content[i].Line)
			} else {
				names[k.Value] = true
			}
		}
	}
	return nil
}

func (k *Key) UnmarshalText(text []byte) error {
	s := string(text)
	if !workflowkey.Valid(s) || s != strings.TrimSpace(s) {
		return fmt.Errorf("invalid workflow key %q", s)
	}
	*k = Key(s)
	return nil
}

type Definition struct {
	SchemaVersion         int                   `yaml:"schema_version"`
	Revision              int64                 `yaml:"revision"`
	ID                    runtimeids.WorkflowID `yaml:"id"`
	Name                  string                `yaml:"name"`
	Description           string                `yaml:"description"`
	ExecutionTargetPolicy *ExecutionTarget      `yaml:"execution_target_policy"`
	Groups                Keyed[Group]          `yaml:"groups"`
	Nodes                 Keyed[Node]           `yaml:"nodes"`
	Transitions           Keyed[Transition]     `yaml:"transitions"`
}

type ExecutionTarget struct {
	Mode      workflow.ExecutionTargetMode `yaml:"mode"`
	CustomRef *string                      `yaml:"custom_ref"`
}

func (p *ExecutionTarget) Effective() workflow.ExecutionTargetPolicy {
	if p == nil {
		return workflow.DefaultExecutionTargetPolicy()
	}
	v := workflow.ExecutionTargetPolicy{Mode: p.Mode, CustomRef: p.CustomRef}.Canonical()
	if v.Mode.ValidPolicyMode() && v.Mode != workflow.ExecutionTargetModeCustomRef {
		v.CustomRef = nil
	}
	return v
}
func (p *ExecutionTarget) UnmarshalYAML(n *yaml.Node) error {
	type fields ExecutionTarget
	if err := n.Decode((*fields)(p)); err != nil {
		return err
	}
	*p = ExecutionTarget(p.Effective())
	return nil
}

type Group struct {
	Name *string `yaml:"name"`
}
type Node struct {
	Kind               workflow.NodeKind `yaml:"kind"`
	Name               *string           `yaml:"name"`
	Group              *Key              `yaml:"group"`
	Assignee           *string           `yaml:"subagent_role"`
	CompletionMode     *string           `yaml:"completion_mode"`
	ScriptPath         *string           `yaml:"script_path"`
	JoinInputProviders []JoinProvider    `yaml:"join_inputs"`
}

func (f yamlFields) checkList(name string) error {
	n := f.get(name)
	if n == nil {
		return nil
	}
	if n.Kind != yaml.SequenceNode {
		return fmt.Errorf("expected a %s sequence", name)
	}
	for _, item := range n.Content {
		if target(item).Kind != yaml.MappingNode {
			return fmt.Errorf("expected a mapping in %s at line %d", name, item.Line)
		}
	}
	return nil
}
func (v *Node) UnmarshalYAML(n *yaml.Node) error {
	f, err := effectiveFields(n)
	if err != nil {
		return err
	}
	if err := f.checkList("join_inputs"); err != nil {
		return err
	}
	type fields Node
	return n.Decode((*fields)(v))
}

type BranchRef struct {
	Transition Key `yaml:"transition"`
	Branch     Key `yaml:"branch"`
}
type JoinProvider struct {
	InputName string    `yaml:"input_name"`
	Provider  BranchRef `yaml:"provider"`
}
type Transition struct {
	Source      Key           `yaml:"from"`
	Name        *string       `yaml:"name"`
	Description *string       `yaml:"description"`
	Branches    Keyed[Branch] `yaml:"branches"`
}

func (t *Transition) UnmarshalYAML(n *yaml.Node) error {
	type fields Transition
	if err := n.Decode((*fields)(t)); err != nil {
		return err
	}
	if t.Branches == nil {
		return errors.New("transition requires a branches mapping")
	}
	return nil
}

type Branch struct {
	Target            Key                  `yaml:"to"`
	AssigneeSelection Selection            `yaml:"assignee_selection"`
	ThinkingSelection Selection            `yaml:"thinking_selection"`
	ContextMode       workflow.ContextMode `yaml:"context_mode"`
	ContextSource     *ContextSource       `yaml:"context_source"`
	RequiresApproval  bool                 `yaml:"requires_approval"`
	Prompt            *Prompt              `yaml:"prompt"`
	Parameters        []Parameter          `yaml:"parameters"`
}
type Parameter struct {
	Key         *string                   `yaml:"key"`
	Description string                    `yaml:"description"`
	Purpose     workflow.ParameterPurpose `yaml:"purpose"`
}
type ContextSource struct {
	Kind    workflow.ContextSourceKind `yaml:"kind"`
	NodeKey *Key                       `yaml:"node_key"`
}

func (b *Branch) UnmarshalYAML(n *yaml.Node) error {
	fieldsMap, err := effectiveFields(n)
	if err != nil {
		return err
	}
	if p := fieldsMap.get("prompt"); p != nil && p.Kind != yaml.MappingNode {
		return errors.New("expected an inline text prompt")
	}
	if err := fieldsMap.checkList("parameters"); err != nil {
		return err
	}
	type fields Branch
	if err := n.Decode((*fields)(b)); err != nil {
		return err
	}
	*b = b.Effective()
	return nil
}

// Effective applies v1 defaults equally to decoded and programmatically
// authored branches without modifying the caller's ordered Parameters.
func (b Branch) Effective() Branch {
	if b.ContextMode == "" {
		b.ContextMode = defaultContextMode
	}
	b.Parameters = slices.Clone(b.Parameters)
	for i, p := range b.Parameters {
		if p.Purpose == "" {
			b.Parameters[i].Purpose = defaultParameterPurpose
		}
	}
	return b
}

type Selection uint8

const (
	SelectionDefault Selection = iota
	SelectionPreviousNode
)

func (s Selection) MarshalText() ([]byte, error) {
	switch s {
	case SelectionDefault:
		return []byte("default"), nil
	case SelectionPreviousNode:
		return []byte("previous_node"), nil
	default:
		return nil, fmt.Errorf("unknown selection %d", s)
	}
}
func (s Selection) Assignee() workflow.AssigneeSelection {
	if s == SelectionPreviousNode {
		return workflow.AssigneeSelectionPreviousNode
	}
	return workflow.AssigneeSelectionConfigured
}
func (s Selection) Thinking() workflow.ThinkingSelection {
	if s == SelectionPreviousNode {
		return workflow.ThinkingSelectionPreviousNode
	}
	return workflow.ThinkingSelectionConfigured
}

func (s *Selection) UnmarshalText(b []byte) error {
	switch string(b) {
	case "default":
		*s = SelectionDefault
	case "previous_node":
		*s = SelectionPreviousNode
	default:
		return fmt.Errorf("unknown selection %q", b)
	}
	return nil
}

type Prompt struct {
	Text string `yaml:"text"`
}

func (p *Prompt) UnmarshalYAML(n *yaml.Node) error {
	fields, err := effectiveFields(n)
	if err != nil {
		return err
	}
	text := fields.get("text")
	_, path := fields["path"]
	_, discriminator := fields["type"]
	if text == nil || text.Kind != yaml.ScalarNode || text.ShortTag() != "!!str" || path || discriminator {
		return errors.New("expected an inline text prompt")
	}
	p.Text = text.Value
	return nil
}

type Document struct {
	Definition
	tree yaml.Node
}
type UnsupportedVersion struct{ Version int }

// DecodeError identifies a readable source that cannot be opened as a
// Workflow. UnsupportedVersion is available through errors.As.
type DecodeError struct {
	Path  string
	Cause error
}

func (e DecodeError) Error() string { return fmt.Sprintf("%s: %v", e.Path, e.Cause) }
func (e DecodeError) Unwrap() error { return e.Cause }

func (e UnsupportedVersion) Error() string {
	return fmt.Sprintf("unsupported workflow schema version %d", e.Version)
}

func Decode(data []byte) (*Document, error) {
	return decode(data, SchemaVersion, nil)
}

type upgrade func(*yaml.Node) error

func decode(data []byte, current int, steps map[int]upgrade) (*Document, error) {
	var d Document
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&d.tree); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected one workflow document")
	}
	root := d.tree.Content[0]
	fields, err := effectiveFields(root)
	if err != nil {
		return nil, err
	}
	v, err := fields.positive("schema_version")
	if err != nil {
		return nil, err
	}
	version := int(v)
	if version > current {
		return nil, UnsupportedVersion{version}
	}
	for version < current {
		step := steps[version]
		if step == nil {
			return nil, UnsupportedVersion{version}
		}
		if err := step(root); err != nil {
			return nil, err
		}
		version++
		node := value(root, "schema_version")
		if node == nil {
			node = &yaml.Node{}
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "schema_version"}, node)
		}
		if err := node.Encode(version); err != nil {
			return nil, err
		}
		fields, err = effectiveFields(root)
		if err != nil {
			return nil, err
		}
	}
	if _, err := fields.positive("revision"); err != nil {
		return nil, err
	}
	if n := fields.get("nodes"); n == nil || n.Kind != yaml.MappingNode {
		return nil, errors.New("expected a nodes mapping")
	}
	for _, key := range []string{"groups", "transitions"} {
		if n := fields.get(key); n != nil && n.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("expected a %s mapping", key)
		}
	}
	if err := d.tree.Decode(&d.Definition); err != nil {
		return nil, err
	}
	if d.ID.IsZero() {
		return nil, errors.New("expected a workflow UUID and positive revision")
	}
	return &d, nil
}
