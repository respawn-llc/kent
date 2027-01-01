package workflowfile

import (
	"bytes"
	"fmt"
	"maps"
	"slices"

	"core/server/workflow"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type Edit struct {
	Retained       workflow.KeyPairs
	ParameterLists []ParameterListEdit
	JoinLists      []JoinListEdit
}

type JoinListEdit = ListEdit[workflow.ModelKey]
type ParameterListEdit = ListEdit[workflow.BranchKey]

// Positions maps retained original row positions to edited positions.
type ListEdit[K comparable] struct {
	Original  K
	Positions map[int]int
}

func (d Definition) GraphKeys() (out workflow.GraphKeys) {
	for k := range d.Nodes {
		out.Nodes = append(out.Nodes, workflow.ModelKey(k))
	}
	for k := range d.Groups {
		out.Groups = append(out.Groups, workflow.ModelKey(k))
	}
	for k, t := range d.Transitions {
		out.Transitions = append(out.Transitions, workflow.ModelKey(k))
		for b := range t.Branches {
			out.Branches = append(out.Branches, workflow.BranchKey{Transition: workflow.ModelKey(k), Branch: workflow.ModelKey(b)})
		}
	}
	return
}
func changedKeys(retained workflow.KeyPairs) workflow.KeyPairs {
	keys := func(in map[workflow.ModelKey]workflow.ModelKey) map[workflow.ModelKey]workflow.ModelKey {
		out := make(map[workflow.ModelKey]workflow.ModelKey)
		for from, to := range in {
			if from != to {
				out[from] = to
			}
		}
		return out
	}
	out := workflow.KeyPairs{Nodes: keys(retained.Nodes), Groups: keys(retained.Groups), Transitions: keys(retained.Transitions), Branches: make(map[workflow.BranchKey]workflow.BranchKey)}
	for from, to := range retained.Branches {
		// A retained Branch follows a renamed Transition without its own rename.
		if from.Branch != to.Branch {
			out.Branches[from] = to
		}
	}
	return out
}

type SavedEdit struct {
	pairs workflow.KeyPairs
}

func (e *SavedEdit) Pairs() workflow.KeyPairs {
	if e == nil {
		return workflow.KeyPairs{}
	}
	return e.pairs
}

func resolved(n *yaml.RNode) *yaml.RNode {
	if n != nil && n.YNode().Kind == yaml.AliasNode {
		return yaml.NewRNode(n.YNode().Alias)
	}
	return n
}

func (d Definition) Encode() ([]byte, *Document, error) {
	d.SchemaVersion = SchemaVersion
	raw, err := yaml.Marshal(d)
	if err != nil {
		return nil, nil, err
	}
	doc, err := Decode(raw)
	return raw, doc, err
}

// Render consumes the opened tree. Live and opened can share the same document.
func (d *Document) Render(next Definition, edit Edit, live *Document) ([]byte, *Document, *SavedEdit, error) {
	var normalized []byte
	var err error
	if live != nil {
		normalized, err = yaml.Marshal(live.tree)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	tree := d.tree
	d.tree = nil
	if tree == nil {
		return nil, nil, nil, fmt.Errorf("expected an unedited Workflow document")
	}
	original := d.Definition
	match, err := workflow.MatchDraftGraphKeys(original.GraphKeys(), next.GraphKeys(), edit.Retained)
	if err != nil {
		return nil, nil, nil, err
	}
	root := yaml.NewRNode(tree)
	if err := editValues(root, original, next, match.Retained, edit); err != nil {
		return nil, nil, nil, err
	}
	if err := editGraph(root, original, next, match); err != nil {
		return nil, nil, nil, err
	}
	raw, check, err := finalize(tree, original, next, live, normalized)
	if err != nil {
		return nil, nil, nil, err
	}
	if !sameKeys(next.Nodes, check.Nodes) || !sameKeys(next.Groups, check.Groups) || !sameKeys(next.Transitions, check.Transitions) {
		return nil, nil, nil, fmt.Errorf("saved Workflow has different Node, Group or Transition keys")
	}
	// An edit through a shared Transition can also change its other uses.
	for from, to := range match.Retained.Transitions {
		want := next.Transitions[Key(to)].Branches
		if !sameKeys(original.Transitions[Key(from)].Branches, want) && !sameKeys(want, check.Transitions[Key(to)].Branches) {
			return nil, nil, nil, fmt.Errorf("saved Transition %q has different branch keys", to)
		}
	}
	return raw, check, &SavedEdit{pairs: changedKeys(match.Retained)}, nil
}

// finalize installs the requested header unless the prepared graph is
// YAML-equivalent to live at its current revision.
func finalize(tree *yaml.Node, old, next Definition, live *Document, normalized []byte) ([]byte, *Document, error) {
	root := yaml.NewRNode(tree)
	if next.ID != old.ID {
		if err := setField(root, "id", next.ID); err != nil {
			return nil, nil, err
		}
	}
	writeRevision := func(at int64) ([]byte, error) {
		if at != old.Revision {
			if err := setField(root, "revision", at); err != nil {
				return nil, err
			}
			old.Revision = at
		}
		return yaml.Marshal(tree)
	}
	if live != nil {
		raw, err := writeRevision(live.Revision)
		if err != nil {
			return nil, nil, err
		}
		if bytes.Equal(normalized, raw) {
			return bytes.Clone(live.source), live, nil
		}
	}
	raw, err := writeRevision(next.Revision)
	if err != nil {
		return nil, nil, err
	}
	check, err := Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	if check.Revision != next.Revision || check.ID != next.ID {
		return nil, nil, fmt.Errorf("Workflow identity or revision edit was not applied")
	}
	return raw, check, nil
}

func sameKeys[V any](a, b Keyed[V]) bool {
	return maps.EqualFunc(a, b, func(V, V) bool { return true })
}

func effectiveField(parent *yaml.RNode, key string) (*yaml.RNode, error) {
	if field := parent.Field(key); field != nil {
		return resolved(field.Value), nil
	}
	var fields map[string]yaml.Node
	if err := parent.YNode().Decode(&fields); err != nil {
		return nil, err
	}
	value, ok := fields[key]
	if !ok {
		return nil, nil
	}
	return resolved(yaml.NewRNode(&value)), nil
}

func setField(parent *yaml.RNode, key string, v any) error {
	if v == nil {
		if err := parent.PipeE(yaml.Clear(key)); err != nil {
			return err
		}
		// Clearing a direct override can expose an inherited value.
		field, err := effectiveField(parent, key)
		if err != nil {
			return err
		}
		if field != nil {
			return fmt.Errorf("cannot clear inherited field %q", key)
		}
		return nil
	}
	var next yaml.Node
	if err := next.Encode(v); err != nil {
		return err
	}
	target := graphEntry(parent, key)
	if !target.IsNil() && next.ShortTag() == "!!str" && target.YNode().Kind == yaml.ScalarNode {
		target.YNode().SetString(next.Value)
		return nil
	}
	return replaceField(parent, key, target, yaml.NewRNode(&next))
}

func replaceField(parent *yaml.RNode, key string, target, replacement *yaml.RNode) error {
	if target.IsNil() {
		return parent.PipeE(yaml.SetField(key, replacement))
	}
	replacement.YNode().Anchor = target.YNode().Anchor
	target.SetYNode(replacement.YNode())
	return nil
}

type fieldEdit struct {
	key       string
	old, next any
}

func optional[T any](value *T) any {
	if value != nil {
		return *value
	}
	return nil
}

func keyValue(key Key) any {
	if key == "" {
		return nil
	}
	return key
}

type fieldTarget struct {
	value   *yaml.Node
	mapping *yaml.Node
	key     string
}

type valueEdits struct {
	values         map[fieldTarget]any
	editedSequence map[*yaml.Node]struct{}
	apply          []func() error
	err            error
}

func (w *valueEdits) claim(target fieldTarget, f fieldEdit) bool {
	prior, ok := w.values[target]
	if !ok {
		w.values[target] = f.next
		return true
	}
	before, err := yaml.Marshal(prior)
	if err != nil {
		w.err = err
		return false
	}
	after, err := yaml.Marshal(f.next)
	if err != nil {
		w.err = err
	} else if !bytes.Equal(before, after) {
		w.err = fmt.Errorf("conflicting edits to shared YAML field %q", f.key)
	}
	return false
}

func (w *valueEdits) fields(parent *yaml.RNode, fields ...fieldEdit) {
	for _, f := range fields {
		if w.err != nil || f.old == f.next {
			continue
		}
		if parent.IsNil() {
			w.err = fmt.Errorf("missing containing mapping for %q", f.key)
			return
		}
		if !w.claim(fieldTarget{mapping: parent.YNode(), key: f.key}, f) {
			continue
		}
		if field := parent.Field(f.key); field != nil && f.next != nil {
			if !w.claim(fieldTarget{value: resolved(field.Value).YNode()}, f) {
				continue
			}
		}
		w.apply = append(w.apply, func() error { return setField(parent, f.key, f.next) })
	}
}

func graphEntry(parent *yaml.RNode, path ...string) *yaml.RNode {
	for _, part := range path {
		field := parent.Field(part)
		if field == nil {
			return nil
		}
		parent = resolved(field.Value)
	}
	return parent
}

func branchEntry(root *yaml.RNode, key workflow.BranchKey) *yaml.RNode {
	return graphEntry(root, "transitions", string(key.Transition), "branches", string(key.Branch))
}

func branchKey(ref BranchRef) workflow.BranchKey {
	return workflow.BranchKey{Transition: workflow.ModelKey(ref.Transition), Branch: workflow.ModelKey(ref.Branch)}
}

func editValues(root *yaml.RNode, old, next Definition, kept workflow.KeyPairs, edit Edit) error {
	w := &valueEdits{values: map[fieldTarget]any{}, editedSequence: map[*yaml.Node]struct{}{}}
	w.fields(root, fieldEdit{"name", old.Name, next.Name}, fieldEdit{"description", old.Description, next.Description})
	editObject(w, root, "execution_target_policy", old.ExecutionTargetPolicy, next.ExecutionTargetPolicy, func(a, b ExecutionTarget) []fieldEdit {
		return []fieldEdit{{"mode", a.Mode, b.Mode}, {"custom_ref", optional(a.CustomRef), optional(b.CustomRef)}}
	})
	joins, err := rowPositions(edit.JoinLists, kept.Nodes)
	if err != nil {
		return err
	}
	params, err := rowPositions(edit.ParameterLists, kept.Branches)
	if err != nil {
		return err
	}
	for from, to := range kept.Groups {
		w.fields(graphEntry(root, "groups", string(from)), fieldEdit{"name", optional(old.Groups[Key(from)].Name), optional(next.Groups[Key(to)].Name)})
	}
	for from, to := range kept.Nodes {
		a, b := old.Nodes[Key(from)], next.Nodes[Key(to)]
		parent := graphEntry(root, "nodes", string(from))
		w.fields(parent, fieldEdit{"kind", a.Kind, b.Kind}, fieldEdit{"name", optional(a.Name), optional(b.Name)}, fieldEdit{"group", optional(a.Group), optional(b.Group)},
			fieldEdit{"subagent_role", optional(a.Assignee), optional(b.Assignee)}, fieldEdit{"completion_mode", optional(a.CompletionMode), optional(b.CompletionMode)}, fieldEdit{"script_path", optional(a.ScriptPath), optional(b.ScriptPath)})
		if err := editRows(w, parent, graphEntry(parent, "join_inputs"), "join_inputs", a.JoinInputProviders, b.JoinInputProviders, joins[from], func(row *yaml.RNode, a, b JoinProvider) {
			w.fields(row, fieldEdit{"input_name", a.InputName, b.InputName})
			if provider := graphEntry(row, "provider"); !yaml.IsMissingOrNull(provider) {
				w.fields(provider, fieldEdit{"transition", keyValue(a.Provider.Transition), keyValue(b.Provider.Transition)}, fieldEdit{"branch", keyValue(a.Provider.Branch), keyValue(b.Provider.Branch)})
			} else {
				w.fields(row, fieldEdit{"provider", a.Provider, b.Provider})
			}
		}); err != nil {
			return err
		}
	}
	for from, to := range kept.Transitions {
		a, b := old.Transitions[Key(from)], next.Transitions[Key(to)]
		w.fields(graphEntry(root, "transitions", string(from)), fieldEdit{"from", keyValue(a.Source), keyValue(b.Source)},
			fieldEdit{"name", optional(a.Name), optional(b.Name)}, fieldEdit{"description", optional(a.Description), optional(b.Description)})
	}
	for from, to := range kept.Branches {
		if err := editBranch(w, branchEntry(root, from), old.Transitions[Key(from.Transition)].Branches[Key(from.Branch)],
			next.Transitions[Key(to.Transition)].Branches[Key(to.Branch)], params[from]); err != nil {
			return err
		}
	}
	if w.err != nil {
		return w.err
	}
	for _, apply := range w.apply {
		if err := apply(); err != nil {
			return err
		}
	}
	return nil
}

func editObject[T comparable](w *valueEdits, parent *yaml.RNode, key string, a, b *T, fields func(T, T) []fieldEdit) {
	if a != nil && b != nil {
		w.fields(graphEntry(parent, key), fields(*a, *b)...)
	} else {
		w.fields(parent, fieldEdit{key, optional(a), optional(b)})
	}
}

func editBranch(w *valueEdits, parent *yaml.RNode, a, b Branch, positions map[int]int) error {
	a, b = a.Effective(), b.Effective()
	w.fields(parent, fieldEdit{"to", keyValue(a.Target), keyValue(b.Target)}, fieldEdit{"assignee_selection", a.AssigneeSelection, b.AssigneeSelection},
		fieldEdit{"thinking_selection", a.ThinkingSelection, b.ThinkingSelection}, fieldEdit{"context_mode", a.ContextMode, b.ContextMode}, fieldEdit{"requires_approval", a.RequiresApproval, b.RequiresApproval})
	editObject(w, parent, "context_source", a.ContextSource, b.ContextSource, func(a, b ContextSource) []fieldEdit {
		return []fieldEdit{{"kind", a.Kind, b.Kind}, {"node_key", optional(a.NodeKey), optional(b.NodeKey)}}
	})
	editObject(w, parent, "prompt", a.Prompt, b.Prompt, func(a, b InlinePrompt) []fieldEdit {
		return []fieldEdit{{"text", a.Text, b.Text}}
	})
	return editRows(w, parent, graphEntry(parent, "parameters"), "parameters", a.Parameters, b.Parameters, positions, func(row *yaml.RNode, a, b Parameter) {
		w.fields(row, fieldEdit{"key", optional(a.Key), optional(b.Key)}, fieldEdit{"description", a.Description, b.Description}, fieldEdit{"purpose", a.Purpose, b.Purpose})
	})
}

func rowPositions[K comparable](edits []ListEdit[K], kept map[K]K) (map[K]map[int]int, error) {
	out := make(map[K]map[int]int, len(edits))
	for _, edit := range edits {
		from, positions := edit.Original, edit.Positions
		if _, ok := kept[from]; !ok || out[from] != nil {
			return nil, fmt.Errorf("invalid row correspondence for %v", from)
		}
		if positions == nil {
			positions = map[int]int{}
		}
		out[from] = positions
	}
	return out, nil
}

func editRows[T any](w *valueEdits, parent, list *yaml.RNode, key string, old, next []T, positions map[int]int, edit func(*yaml.RNode, T, T)) error {
	var rows, items []*yaml.RNode
	if !yaml.IsMissingOrNull(list) {
		var err error
		rows, err = list.Elements()
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !resolved(row).IsTaggedNull() {
				items = append(items, row)
			}
		}
	}
	if positions == nil && len(old) == len(next) {
		for i := range old {
			var row *yaml.RNode
			if i < len(items) {
				row = resolved(items[i])
			}
			edit(row, old[i], next[i])
		}
		return w.err
	}
	if positions == nil && len(old) > 0 {
		return fmt.Errorf("changed %s row count requires correspondence", key)
	}
	if len(items) != len(old) {
		return fmt.Errorf("cannot match authored %s to decoded rows", key)
	}
	ordered := make([]*yaml.Node, len(next))
	for i, j := range positions {
		if i < 0 || i >= len(old) || j < 0 || j >= len(next) || ordered[j] != nil {
			return fmt.Errorf("invalid %s row move %d to %d", key, i, j)
		}
		ordered[j] = items[i].YNode()
		edit(resolved(items[i]), old[i], next[j])
	}
	if slices.EqualFunc(items, ordered, func(row *yaml.RNode, node *yaml.Node) bool { return row.YNode() == node }) {
		return nil
	}
	for j, item := range next {
		if ordered[j] == nil {
			ordered[j] = new(yaml.Node)
			if err := ordered[j].Encode(item); err != nil {
				return err
			}
		}
	}
	for i, row := range rows {
		if resolved(row).IsTaggedNull() {
			ordered = slices.Insert(ordered, min(i, len(ordered)), row.YNode())
		}
	}
	sequence := yaml.NewListRNode()
	if err := sequence.PipeE(yaml.Append(ordered...)); err != nil {
		return err
	}
	if parent.IsNil() {
		return fmt.Errorf("missing containing mapping for %q", key)
	}
	node := list.YNode()
	if _, edited := w.editedSequence[node]; edited {
		return fmt.Errorf("repeated edit of shared %s sequence", key)
	}
	if node != nil {
		w.editedSequence[node] = struct{}{}
	}
	w.apply = append(w.apply, func() error { return replaceField(parent, key, list, sequence) })
	return nil
}

func editGraph(root *yaml.RNode, old, next Definition, match workflow.KeyMatch) error {
	var changes []func() error
	var additions []func() error
	collection := func(parent *yaml.RNode, name string, keys []workflow.ModelKey, kept map[workflow.ModelKey]workflow.ModelKey, added []workflow.ModelKey, entry func(Key) any) error {
		var fields *yaml.RNode
		if f := parent.Field(name); f != nil {
			fields = resolved(f.Value)
		}
		for _, key := range keys {
			dest, keep := kept[key]
			if keep && dest == key {
				continue
			}
			if fields == nil {
				return fmt.Errorf("cannot edit inherited %s", name)
			}
			field := fields.Field(string(key))
			if field == nil {
				return fmt.Errorf("cannot change inherited %s entry %q", name, key)
			}
			if !keep {
				if err := fields.PipeE(yaml.Clear(string(key))); err != nil {
					return err
				}
			} else {
				changes = append(changes, func() error { return field.Key.PipeE(yaml.Set(yaml.NewStringRNode(string(dest)))) })
			}
		}
		for _, key := range added {
			additions = append(additions, func() error {
				if fields == nil {
					var err error
					fields, err = parent.Pipe(yaml.LookupCreate(yaml.MappingNode, name))
					if err != nil {
						return err
					}
				}
				return setField(fields, string(key), entry(Key(key)))
			})
		}
		return nil
	}
	keys, p, a := old.GraphKeys(), match.Retained, match.Added
	for from, to := range p.Transitions {
		var before, added []workflow.ModelKey
		kept := map[workflow.ModelKey]workflow.ModelKey{}
		for k := range old.Transitions[Key(from)].Branches {
			b := workflow.BranchKey{Transition: from, Branch: workflow.ModelKey(k)}
			if dest, ok := p.Branches[b]; ok {
				kept[b.Branch] = dest.Branch
				if dest.Branch == b.Branch {
					continue
				}
			}
			before = append(before, b.Branch)
		}
		for _, b := range a.Branches {
			if b.Transition == to {
				added = append(added, b.Branch)
			}
		}
		if len(before)+len(added) == 0 {
			continue
		}
		parent := graphEntry(root, "transitions", string(from))
		if parent.IsNil() {
			return fmt.Errorf("cannot edit inherited branches of Transition %q", from)
		}
		if err := collection(parent, "branches", before, kept, added, func(k Key) any { return next.Transitions[Key(to)].Branches[k] }); err != nil {
			return err
		}
	}
	if err := collection(root, "groups", keys.Groups, p.Groups, a.Groups, func(k Key) any { return next.Groups[k] }); err != nil {
		return err
	}
	if err := collection(root, "nodes", keys.Nodes, p.Nodes, a.Nodes, func(k Key) any { return next.Nodes[k] }); err != nil {
		return err
	}
	if err := collection(root, "transitions", keys.Transitions, p.Transitions, a.Transitions, func(k Key) any { return next.Transitions[k] }); err != nil {
		return err
	}
	for _, change := range append(changes, additions...) {
		if err := change(); err != nil {
			return err
		}
	}
	return nil
}
