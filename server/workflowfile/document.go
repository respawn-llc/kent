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
	"core/shared/workflowcontract"
	"core/shared/workflowkey"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type Key string

const SchemaVersion = 1
const defaultContextMode = workflow.ContextModeNewSession
const defaultParameterPurpose = workflow.ParameterPurposeOrdinary

type Keyed[V any] map[Key]V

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
	Mode      workflowcontract.ExecutionTargetMode `yaml:"mode"`
	CustomRef *string                              `yaml:"custom_ref"`
}

func (p *ExecutionTarget) Effective() workflow.ExecutionTargetPolicy {
	if p == nil {
		return workflow.DefaultExecutionTargetPolicy()
	}
	v := workflow.ExecutionTargetPolicy{Mode: p.Mode, CustomRef: p.CustomRef}.Canonical()
	if v.Mode.ValidPolicyMode() && v.Mode != workflowcontract.ExecutionTargetModeCustomRef {
		v.CustomRef = nil
	}
	return v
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
	Transition Key `yaml:"transition,omitempty"`
	Branch     Key `yaml:"branch,omitempty"`
}
type JoinProvider struct {
	InputName string    `yaml:"input_name"`
	Provider  BranchRef `yaml:"provider"`
}
type Transition struct {
	Source      Key           `yaml:"from,omitempty"`
	Name        *string       `yaml:"name"`
	Description *string       `yaml:"description"`
	Branches    Keyed[Branch] `yaml:"branches"`
}

type Branch struct {
	Target            Key                  `yaml:"to,omitempty"`
	AssigneeSelection Selection            `yaml:"assignee_selection,omitempty"`
	ThinkingSelection Selection            `yaml:"thinking_selection,omitempty"`
	ContextMode       workflow.ContextMode `yaml:"context_mode"`
	ContextSource     *ContextSource       `yaml:"context_source"`
	RequiresApproval  bool                 `yaml:"requires_approval"`
	Prompt            *InlinePrompt        `yaml:"-"`
	Parameters        []Parameter          `yaml:"parameters"`
}

type InlinePrompt struct {
	Text string `yaml:"text"`
}

type branchFields Branch

// A raw prompt keeps an omitted field distinct from explicit YAML null.
type branchYAML[P any] struct {
	branchFields `yaml:",inline"`
	Prompt       P `yaml:"prompt,omitempty"`
}

func (b Branch) MarshalYAML() (any, error) {
	return branchYAML[*InlinePrompt]{branchFields(b), b.Prompt}, nil
}

type decodedBranch branchYAML[yaml.Node]

func (b *Branch) UnmarshalYAML(node *yaml.Node) error {
	var raw decodedBranch
	if err := node.Decode(&raw); err != nil {
		return err
	}
	*b = Branch(raw.branchFields)
	var err error
	b.Prompt, err = raw.inlinePrompt()
	return err
}

type Parameter struct {
	Key         *string                   `yaml:"key,omitempty"`
	Description string                    `yaml:"description"`
	Purpose     workflow.ParameterPurpose `yaml:"purpose"`
}
type ContextSource struct {
	Kind    workflow.ContextSourceKind `yaml:"kind"`
	NodeKey *Key                       `yaml:"node_key"`
}

// Effective applies v1 defaults equally to decoded and programmatically
// authored branches without modifying the caller's ordered Parameters.
func (b Branch) Effective() Branch {
	if b.AssigneeSelection == "" {
		b.AssigneeSelection = SelectionDefault
	}
	if b.ThinkingSelection == "" {
		b.ThinkingSelection = SelectionDefault
	}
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

type Selection string

const (
	SelectionDefault      Selection = "default"
	SelectionPreviousNode Selection = "previous_node"
)

func (s Selection) Assignee() workflow.AssigneeSelection {
	if s == SelectionDefault {
		return workflow.AssigneeSelectionConfigured
	}
	return workflow.AssigneeSelection(s)
}
func (s Selection) Thinking() workflow.ThinkingSelection {
	if s == SelectionDefault {
		return workflow.ThinkingSelectionConfigured
	}
	return workflow.ThinkingSelection(s)
}

func (b decodedBranch) inlinePrompt() (*InlinePrompt, error) {
	if b.Prompt.IsZero() {
		return nil, nil
	}
	var p struct {
		Text *string   `yaml:"text"`
		Path yaml.Node `yaml:"path"`
		Type yaml.Node `yaml:"type"`
	}
	if err := b.Prompt.Decode(&p); err != nil {
		return nil, err
	}
	if p.Text == nil || !p.Path.IsZero() || !p.Type.IsZero() {
		return nil, fmt.Errorf("line %d: expected inline text without path or type", b.Prompt.Line)
	}
	return &InlinePrompt{Text: *p.Text}, nil
}

type Document struct {
	Definition
	source []byte
	tree   *yaml.Node
}

func (d *Document) Matches(data []byte) bool { return d != nil && bytes.Equal(d.source, data) }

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
	return new(Header).Decode(data)
}

type Header struct {
	ID       *runtimeids.WorkflowID `yaml:"id"`
	Revision *int64                 `yaml:"revision"`
	Version  *int                   `yaml:"-"`
}

// Decode retains the first document's readable identity on a body or stream error.
func (header *Header) Decode(data []byte) (*Document, error) {
	tree := new(yaml.Node)
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(tree); err != nil {
		return nil, err
	}
	raw := struct {
		*Header `yaml:",inline"`
		Version yaml.Node `yaml:"schema_version"`
	}{Header: header}
	headerErr := tree.Decode(&raw)
	var version *int
	if err := raw.Version.Decode(&version); err != nil {
		return nil, err
	}
	header.Version = version
	if version != nil && *version != SchemaVersion {
		return nil, UnsupportedVersion{*version}
	}
	if headerErr != nil {
		return nil, headerErr
	}
	if version == nil {
		return nil, errors.New("expected a Workflow schema version")
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("expected one workflow document")
	}
	d := Document{tree: tree}
	if err := tree.Decode(&d.Definition); err != nil {
		return nil, err
	}
	if d.ID.IsZero() || d.Revision <= 0 {
		return nil, errors.New("expected a workflow UUID and positive revision")
	}
	for _, t := range d.Transitions {
		for key, b := range t.Branches {
			t.Branches[key] = b.Effective()
		}
	}
	d.source = bytes.Clone(data)
	return &d, nil
}
