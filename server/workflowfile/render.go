package workflowfile

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"

	"core/server/workflow"
	"core/shared/runtimeids"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type Renames struct {
	Nodes, Groups, Transitions map[Key]Key
	Branches                   map[BranchRef]BranchRef
	ParameterLists             []ParameterListEdit
	JoinLists                  []JoinListEdit
}

type JoinListEdit struct {
	Original, Edited Key
	Positions        map[int]int
}

// Positions maps retained original row positions to edited positions.
type ParameterListEdit struct {
	Original, Edited BranchRef
	Positions        map[int]int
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
func (r Renames) domainPairs() workflow.KeyPairs {
	keys := func(in map[Key]Key) map[workflow.ModelKey]workflow.ModelKey {
		out := map[workflow.ModelKey]workflow.ModelKey{}
		for a, b := range in {
			out[workflow.ModelKey(a)] = workflow.ModelKey(b)
		}
		return out
	}
	out := workflow.KeyPairs{Nodes: keys(r.Nodes), Groups: keys(r.Groups), Transitions: keys(r.Transitions), Branches: map[workflow.BranchKey]workflow.BranchKey{}}
	for a, b := range r.Branches {
		out.Branches[branchKey(a)] = branchKey(b)
	}
	return out
}

type SavedEdit struct {
	hash        [sha256.Size]byte
	pairs       workflow.KeyPairs
	invalidKeys map[workflow.BranchKey]map[int]bool
}

func (e *SavedEdit) PreservedInvalidKey(branch workflow.BranchKey, index int) bool {
	return e != nil && e.invalidKeys[branch][index]
}

func (e *SavedEdit) PairsFor(hash [sha256.Size]byte) workflow.KeyPairs {
	if e == nil || e.hash != hash {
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

func (d Document) Render(edit Renames) ([]byte, *SavedEdit, error) {
	prepared, err := d.Prepare(d.Definition, edit)
	if err != nil {
		return nil, nil, err
	}
	raw, _, saved, err := prepared.Finalize(d.ID, d.Revision, nil)
	return raw, saved, err
}

type Prepared struct {
	tree  *yaml.Node
	saved *SavedEdit
}

func (d Document) Prepare(next Definition, edit Renames) (*Prepared, error) {
	next.SchemaVersion = SchemaVersion
	tree := d.tree
	if tree == nil {
		tree = new(yaml.Node)
		return &Prepared{tree: tree}, tree.Encode(next)
	}
	var old Definition
	if err := tree.Decode(&old); err != nil {
		return nil, err
	}
	saved := &SavedEdit{pairs: edit.domainPairs()}
	match, err := workflow.BindGraphKeys(old.GraphKeys(), next.GraphKeys(), saved.pairs, false)
	if err != nil {
		return nil, err
	}
	root := yaml.NewRNode(tree)
	saved.invalidKeys = make(map[workflow.BranchKey]map[int]bool)
	if err := editValues(root, old, next, match.Retained, edit, saved); err != nil {
		return nil, err
	}
	if err := editGraph(root, old, next, match); err != nil {
		return nil, err
	}
	var check Definition
	if err := tree.Decode(&check); err != nil {
		return nil, err
	}
	if !sameKeys(next.Nodes, check.Nodes) || !sameKeys(next.Groups, check.Groups) || !sameKeys(next.Transitions, check.Transitions) {
		return nil, fmt.Errorf("saved Workflow has different Node, Group or Transition keys")
	}
	// An edit through a shared Transition can also change its other uses.
	for from, to := range match.Retained.Transitions {
		want := next.Transitions[Key(to)].Branches
		if !sameKeys(old.Transitions[Key(from)].Branches, want) && !sameKeys(want, check.Transitions[Key(to)].Branches) {
			return nil, fmt.Errorf("saved Transition %q has different branch keys", to)
		}
	}
	return &Prepared{tree: tree, saved: saved}, nil
}

// Finalize installs the requested header unless the prepared graph is
// YAML-equivalent to live at its current revision.
func (p *Prepared) Finalize(id runtimeids.WorkflowID, revision int64, live *Document) ([]byte, *Document, *SavedEdit, error) {
	root := yaml.NewRNode(p.tree)
	writeHeader := func(at int64) ([]byte, error) {
		if err := setField(root, "id", id); err != nil {
			return nil, err
		}
		if err := setField(root, "revision", at); err != nil {
			return nil, err
		}
		return yaml.Marshal(p.tree)
	}
	if live != nil {
		normalized, err := yaml.Marshal(live.tree)
		if err != nil {
			return nil, nil, nil, err
		}
		raw, err := writeHeader(live.Revision)
		if err != nil {
			return nil, nil, nil, err
		}
		if bytes.Equal(normalized, raw) {
			return bytes.Clone(live.source), live, p.savedFor(live.source), nil
		}
	}
	raw, err := writeHeader(revision)
	if err != nil {
		return nil, nil, nil, err
	}
	check, err := Decode(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	if check.Revision != revision || check.ID != id {
		return nil, nil, nil, fmt.Errorf("Workflow identity or revision edit was not applied")
	}
	return raw, check, p.savedFor(raw), nil
}

func (p *Prepared) savedFor(raw []byte) *SavedEdit {
	if p.saved == nil {
		return nil
	}
	saved := *p.saved
	saved.hash = sha256.Sum256(raw)
	return &saved
}

func sameKeys[V any](a, b Keyed[V]) bool {
	return maps.EqualFunc(a, b, func(V, V) bool { return true })
}

func entry(parent *yaml.RNode, path ...string) (*yaml.RNode, error) {
	for _, part := range path {
		child, err := parent.Pipe(yaml.Get(part))
		if err != nil {
			return nil, err
		}
		if child == nil {
			return nil, fmt.Errorf("missing entry %q", part)
		}
		parent = resolved(child)
	}
	return parent, nil
}

func effectiveField(parent *yaml.RNode, key string) (*yaml.RNode, error) {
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
	if f := parent.Field(key); f != nil {
		target := resolved(f.Value)
		if next.ShortTag() == "!!str" && target.YNode().Kind == yaml.ScalarNode {
			target.YNode().SetString(next.Value)
			return nil
		}
		next.Anchor = target.YNode().Anchor
		target.SetYNode(&next)
		return nil
	}
	return parent.PipeE(yaml.SetField(key, yaml.NewRNode(&next)))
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

type valueEdits struct {
	values map[*yaml.Node]any
	lists  map[*yaml.Node]bool
	apply  []func() error
	err    error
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
		if field := parent.Field(f.key); field != nil && f.next != nil {
			target := resolved(field.Value).YNode()
			if prior, ok := w.values[target]; ok && prior != f.next {
				w.err = fmt.Errorf("conflicting edits to shared YAML field %q", f.key)
				return
			}
			w.values[target] = f.next
		}
		w.apply = append(w.apply, func() error { return setField(parent, f.key, f.next) })
	}
}

func graphEntry(parent *yaml.RNode, path ...string) *yaml.RNode {
	for _, part := range path {
		if parent.IsNil() || parent.Field(part) == nil {
			return nil
		}
		parent = resolved(parent.Field(part).Value)
	}
	return parent
}

func branchEntry(root *yaml.RNode, key workflow.BranchKey) *yaml.RNode {
	return graphEntry(root, "transitions", string(key.Transition), "branches", string(key.Branch))
}

func branchKey(ref BranchRef) workflow.BranchKey {
	return workflow.BranchKey{Transition: workflow.ModelKey(ref.Transition), Branch: workflow.ModelKey(ref.Branch)}
}

func editValues(root *yaml.RNode, old, next Definition, kept workflow.KeyPairs, edit Renames, saved *SavedEdit) error {
	w := &valueEdits{values: map[*yaml.Node]any{}, lists: map[*yaml.Node]bool{}}
	w.fields(root, fieldEdit{"name", old.Name, next.Name}, fieldEdit{"description", old.Description, next.Description})
	editObject(w, root, "execution_target_policy", old.ExecutionTargetPolicy, next.ExecutionTargetPolicy, func(a, b ExecutionTarget) []fieldEdit {
		return []fieldEdit{{"mode", a.Mode, b.Mode}, {"custom_ref", optional(a.CustomRef), optional(b.CustomRef)}}
	})
	joins, err := rowPositions(edit.JoinLists, kept.Nodes, func(e JoinListEdit) (workflow.ModelKey, workflow.ModelKey, map[int]int) {
		return workflow.ModelKey(e.Original), workflow.ModelKey(e.Edited), e.Positions
	})
	if err != nil {
		return err
	}
	params, err := rowPositions(edit.ParameterLists, kept.Branches, func(e ParameterListEdit) (workflow.BranchKey, workflow.BranchKey, map[int]int) {
		return branchKey(e.Original), branchKey(e.Edited), e.Positions
	})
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
		if err := editRows(w, parent, "join_inputs", a.JoinInputProviders, b.JoinInputProviders, joins[from], func(row *yaml.RNode, _ int, a, b JoinProvider) {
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
		saved.invalidKeys[to] = map[int]bool{}
		if err := editBranch(w, branchEntry(root, from), old.Transitions[Key(from.Transition)].Branches[Key(from.Branch)],
			next.Transitions[Key(to.Transition)].Branches[Key(to.Branch)], params[from], saved.invalidKeys[to]); err != nil {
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

func editBranch(w *valueEdits, parent *yaml.RNode, a, b Branch, positions map[int]int, preserved map[int]bool) error {
	a, b = a.Effective(), b.Effective()
	w.fields(parent, fieldEdit{"to", keyValue(a.Target), keyValue(b.Target)}, fieldEdit{"assignee_selection", a.AssigneeSelection, b.AssigneeSelection},
		fieldEdit{"thinking_selection", a.ThinkingSelection, b.ThinkingSelection}, fieldEdit{"context_mode", a.ContextMode, b.ContextMode}, fieldEdit{"requires_approval", a.RequiresApproval, b.RequiresApproval})
	editObject(w, parent, "context_source", a.ContextSource, b.ContextSource, func(a, b ContextSource) []fieldEdit {
		return []fieldEdit{{"kind", a.Kind, b.Kind}, {"node_key", optional(a.NodeKey), optional(b.NodeKey)}}
	})
	x, err := a.PromptText()
	if err != nil {
		return err
	}
	y, err := b.PromptText()
	if err != nil {
		return err
	}
	switch {
	case a.Prompt.IsZero() && !b.Prompt.IsZero():
		w.fields(parent, fieldEdit{"prompt", nil, struct {
			Text string `yaml:"text"`
		}{y}})
	case !a.Prompt.IsZero() && b.Prompt.IsZero():
		w.fields(parent, fieldEdit{"prompt", &a.Prompt, nil})
	case !a.Prompt.IsZero():
		w.fields(graphEntry(parent, "prompt"), fieldEdit{"text", x, y})
	}
	return editRows(w, parent, "parameters", a.Parameters, b.Parameters, positions, func(row *yaml.RNode, j int, a, b Parameter) {
		// Retaining the row and skipping its key write keeps even omitted and explicit null forms.
		if (a.Key == nil || *a.Key == "") && optional(a.Key) == optional(b.Key) {
			preserved[j] = true
		}
		w.fields(row, fieldEdit{"key", optional(a.Key), optional(b.Key)}, fieldEdit{"description", a.Description, b.Description}, fieldEdit{"purpose", a.Purpose, b.Purpose})
	})
}

func rowPositions[E any, K comparable](edits []E, kept map[K]K, correspondence func(E) (K, K, map[int]int)) (map[K]map[int]int, error) {
	out := make(map[K]map[int]int, len(edits))
	for _, edit := range edits {
		from, to, positions := correspondence(edit)
		if dest, ok := kept[from]; !ok || dest != to || out[from] != nil {
			return nil, fmt.Errorf("invalid row correspondence from %v to %v", from, to)
		}
		if positions == nil {
			positions = map[int]int{}
		}
		out[from] = positions
	}
	return out, nil
}

func editRows[T any](w *valueEdits, parent *yaml.RNode, key string, old, next []T, positions map[int]int, edit func(*yaml.RNode, int, T, T)) error {
	list := graphEntry(parent, key)
	var rows, items []*yaml.RNode
	var nulls []int
	if !yaml.IsMissingOrNull(list) {
		var err error
		rows, err = list.Elements()
		if err != nil {
			return err
		}
		for i, row := range rows {
			if resolved(row).IsTaggedNull() {
				nulls = append(nulls, i)
			} else {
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
			edit(row, i, old[i], next[i])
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
		edit(resolved(items[i]), j, old[i], next[j])
	}
	if slices.EqualFunc(items, ordered, func(row *yaml.RNode, node *yaml.Node) bool { return row.YNode() == node }) {
		return nil
	}
	for j, row := range ordered {
		if row == nil {
			ordered[j] = new(yaml.Node)
			if err := ordered[j].Encode(next[j]); err != nil {
				return err
			}
		}
	}
	for _, index := range nulls {
		ordered = slices.Insert(ordered, min(index, len(ordered)), rows[index].YNode())
	}
	sequence := yaml.NewListRNode()
	if err := sequence.PipeE(yaml.Append(ordered...)); err != nil {
		return err
	}
	if list.IsNil() {
		if parent.IsNil() {
			return fmt.Errorf("missing containing mapping for %q", key)
		}
		w.apply = append(w.apply, func() error { return parent.PipeE(yaml.SetField(key, sequence)) })
		return nil
	}
	if w.lists[list.YNode()] {
		return fmt.Errorf("repeated edit of shared %s sequence", key)
	}
	w.lists[list.YNode()] = true
	w.apply = append(w.apply, func() error {
		sequence.YNode().Anchor = list.YNode().Anchor
		list.SetYNode(sequence.YNode())
		return nil
	})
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
		parent, err := entry(root, "transitions", string(from))
		if err != nil {
			return err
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
