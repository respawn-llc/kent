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

const SchemaVersion = 1

type Keyed[V any] map[Key]V

func (m *Keyed[V]) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return errors.New("expected a keyed workflow mapping")
	}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.ShortTag() == "!!merge" {
			continue
		}
		if v.Kind == yaml.AliasNode {
			v = v.Alias
		}
		if k.ShortTag() != "!!str" || v.Kind != yaml.MappingNode {
			return fmt.Errorf("expected a keyed mapping at line %d", k.Line)
		}
	}
	return n.Decode((*map[Key]V)(m))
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
	Parameters        []workflow.Parameter `yaml:"parameters"`
}
type ContextSource struct {
	Kind    workflow.ContextSourceKind `yaml:"kind"`
	NodeKey *Key                       `yaml:"node_key"`
}

func (b *Branch) UnmarshalYAML(n *yaml.Node) error {
	type fields Branch
	if err := n.Decode((*fields)(b)); err != nil {
		return err
	}
	if n.Kind != yaml.MappingNode {
		return errors.New("expected a branch mapping")
	}
	*b = b.Effective()
	for k, v := range n.Content {
		if k%2 == 0 && v.Value == "prompt" && n.Content[k+1].ShortTag() == "!!null" {
			return errors.New("null prompt: expected an inline text prompt")
		}
	}
	return nil
}

// Effective applies v1 defaults equally to decoded and programmatically
// authored branches without modifying the caller's ordered Parameters.
func (b Branch) Effective() Branch {
	if b.ContextMode == "" {
		b.ContextMode = workflow.ContextModeNewSession
	}
	b.Parameters = slices.Clone(b.Parameters)
	for i, p := range b.Parameters {
		if p.Purpose == "" {
			b.Parameters[i].Purpose = workflow.ParameterPurposeOrdinary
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
	var fields map[string]yaml.Node
	if err := n.Decode(&fields); err != nil {
		return err
	}
	text, ok := fields["text"]
	_, path := fields["path"]
	_, discriminator := fields["type"]
	if !ok || text.Kind != yaml.ScalarNode || text.ShortTag() != "!!str" || path || discriminator {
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
	var header struct {
		Version *int `yaml:"schema_version"`
	}
	if err := d.tree.Decode(&header); err != nil {
		return nil, err
	}
	if header.Version == nil || *header.Version < 1 {
		return nil, errors.New("expected a positive schema version")
	}
	if v := value(d.tree.Content[0], "schema_version"); v == nil || v.ShortTag() != "!!int" {
		return nil, errors.New("expected an integer schema version")
	}
	version := *header.Version
	if version > current {
		return nil, UnsupportedVersion{version}
	}
	for version < current {
		step := steps[version]
		if step == nil {
			return nil, UnsupportedVersion{version}
		}
		root := d.tree.Content[0]
		if err := step(root); err != nil {
			return nil, err
		}
		version++
		if err := value(root, "schema_version").Encode(version); err != nil {
			return nil, err
		}
	}
	if err := d.tree.Decode(&d.Definition); err != nil {
		return nil, err
	}
	if v := value(d.tree.Content[0], "revision"); v == nil || v.ShortTag() != "!!int" || d.Revision < 1 || d.ID.IsZero() {
		return nil, errors.New("expected a workflow UUID and positive revision")
	}
	return &d, nil
}
