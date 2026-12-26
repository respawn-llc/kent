package workflowfile

import (
	"core/server/workflow"
	"crypto/sha256"
	"fmt"
	"maps"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type Renames struct {
	Nodes, Groups, Transitions map[Key]Key
	Branches                   map[BranchRef]BranchRef
	ParameterLists             []ParameterListEdit
	JoinInputs                 []JoinInputEdits
	Fields                     []FieldEdit
}

// Keep caller order across Nodes that share a provider through an alias.
type JoinInputEdits struct {
	Original Key
	Changes  []JoinInputEdit
}

type JoinInputEdit struct {
	Position int
	FieldEdit
}

// FieldEdit addresses an existing containing entry after the graph renames.
// Edit retained collections by child field or tracked row. Nil removes the occurrence.
type FieldEdit struct {
	Parent []string
	Field  string
	Value  any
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
	ref := func(b BranchRef) workflow.BranchKey {
		return workflow.BranchKey{Transition: workflow.ModelKey(b.Transition), Branch: workflow.ModelKey(b.Branch)}
	}
	out := workflow.KeyPairs{Nodes: keys(r.Nodes), Groups: keys(r.Groups), Transitions: keys(r.Transitions), Branches: map[workflow.BranchKey]workflow.BranchKey{}}
	for a, b := range r.Branches {
		out.Branches[ref(a)] = ref(b)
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

// Typed decoding skips null rows, shifting all subsequent editor positions.
func indexedRows(list *yaml.RNode, count int) ([]*yaml.RNode, error) {
	items, err := list.Elements()
	if err != nil {
		return nil, err
	}
	if len(items) != count {
		return nil, fmt.Errorf("cannot match %d authored entries to %d decoded rows", len(items), count)
	}
	return items, nil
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

func (change FieldEdit) apply(root *yaml.RNode) error {
	parent, err := entry(root, change.Parent...)
	if err != nil {
		return err
	}
	if change.Value != nil {
		current, err := effectiveField(parent, change.Field)
		if err != nil {
			return err
		}
		if current != nil && current.YNode().Kind != yaml.ScalarNode {
			return fmt.Errorf("edit individual fields or rows of %q to preserve extensions", change.Field)
		}
	}
	return setField(parent, change.Field, change.Value)
}

func (d Document) Render(edit Renames) ([]byte, *SavedEdit, error) {
	return d.render(edit, false)
}

func (d Document) RenderDraft(edit Renames) ([]byte, *SavedEdit, error) {
	return d.render(edit, true)
}

func (d Document) render(edit Renames, trackInvalidKeys bool) ([]byte, *SavedEdit, error) {
	d.SchemaVersion = SchemaVersion
	var saved *SavedEdit
	var raw []byte
	var err error
	var original Definition
	var match workflow.KeyMatch
	if d.source == nil {
		raw, err = yaml.Marshal(d.Definition)
	} else {
		var tree yaml.Node
		if err = yaml.Unmarshal(d.source, &tree); err != nil {
			return nil, nil, err
		}
		if err = tree.Decode(&original); err != nil {
			return nil, nil, err
		}
		saved = &SavedEdit{pairs: edit.domainPairs()}
		match, err = workflow.BindGraphKeys(original.GraphKeys(), d.GraphKeys(), saved.pairs, false)
		if err != nil {
			return nil, nil, err
		}
		root := yaml.NewRNode(&tree)
		var prior map[workflow.BranchKey]map[*yaml.Node]invalidKeyForm
		if trackInvalidKeys {
			prior, err = originalInvalidKeys(root, original, match.Retained.Branches)
			if err != nil {
				return nil, nil, err
			}
		}
		if original.Revision != d.Revision {
			if err = setField(root, "revision", d.Revision); err != nil {
				return nil, nil, err
			}
		}
		if original.ID != d.ID {
			if err = setField(root, "id", d.ID.String()); err != nil {
				return nil, nil, err
			}
		}
		if err = editGraph(root, original, d.Definition, match); err != nil {
			return nil, nil, err
		}
		writes := parameterWrites{lists: map[*yaml.Node]bool{}, values: map[*yaml.Node]string{}}
		for _, rows := range edit.ParameterLists {
			a, b := rows.Original, rows.Edited
			oldKey := workflow.BranchKey{Transition: workflow.ModelKey(a.Transition), Branch: workflow.ModelKey(a.Branch)}
			dest, ok := match.Retained.Branches[oldKey]
			if !ok || Key(dest.Branch) != b.Branch || Key(dest.Transition) != b.Transition {
				return nil, nil, fmt.Errorf("invalid Parameter list correspondence for %v", a)
			}
			parent, err := entry(root, "transitions", string(b.Transition), "branches", string(b.Branch))
			if err != nil {
				return nil, nil, err
			}
			if err := rows.move(parent, original.Transitions[a.Transition].Branches[a.Branch].Parameters, d.Transitions[b.Transition].Branches[b.Branch].Parameters, writes); err != nil {
				return nil, nil, err
			}
		}
		for _, group := range edit.JoinInputs {
			from := group.Original
			to, ok := match.Retained.Nodes[workflow.ModelKey(from)]
			if !ok {
				return nil, nil, fmt.Errorf("missing retained Join %q", from)
			}
			list, err := entry(root, "nodes", string(to), "join_inputs")
			if err != nil {
				return nil, nil, err
			}
			rows, err := indexedRows(list, len(original.Nodes[from].JoinInputProviders))
			if err != nil {
				return nil, nil, err
			}
			for _, change := range group.Changes {
				if change.Position < 0 || change.Position >= len(rows) {
					return nil, nil, fmt.Errorf("invalid Join %q input position %d", from, change.Position)
				}
				if err := change.apply(resolved(rows[change.Position])); err != nil {
					return nil, nil, err
				}
			}
		}
		for _, change := range edit.Fields {
			if err := change.apply(root); err != nil {
				return nil, nil, err
			}
		}
		if trackInvalidKeys {
			saved.invalidKeys, err = preservedInvalidKeys(root, prior, match.Retained.Branches)
			if err != nil {
				return nil, nil, err
			}
		}
		raw, err = yaml.Marshal(&tree)
	}
	if err != nil {
		return nil, nil, err
	}
	check, err := Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	if check.Revision != d.Revision || check.ID != d.ID {
		return nil, nil, fmt.Errorf("Workflow identity or revision edit was not applied")
	}
	if !sameKeys(d.Nodes, check.Nodes) || !sameKeys(d.Groups, check.Groups) || !sameKeys(d.Transitions, check.Transitions) {
		return nil, nil, fmt.Errorf("saved Workflow has different Node, Group or Transition keys")
	}
	// An edit through a shared Transition can also change its other uses.
	for from, to := range match.Retained.Transitions {
		want := d.Transitions[Key(to)].Branches
		if !sameKeys(original.Transitions[Key(from)].Branches, want) && !sameKeys(want, check.Transitions[Key(to)].Branches) {
			return nil, nil, fmt.Errorf("saved Transition %q has different branch keys", to)
		}
	}
	if saved != nil {
		saved.hash = sha256.Sum256(raw)
	}
	return raw, saved, nil
}

func sameKeys[V any](a, b Keyed[V]) bool {
	return maps.EqualFunc(a, b, func(V, V) bool { return true })
}

// Positions have no write order. All edits of a shared scalar must agree.
type parameterWrites struct {
	lists  map[*yaml.Node]bool
	values map[*yaml.Node]string
}

func (writes parameterWrites) set(row *yaml.RNode, field, value string) error {
	if f := row.Field(field); f != nil {
		target := resolved(f.Value).YNode()
		if prior, ok := writes.values[target]; ok {
			if prior != value {
				return fmt.Errorf("conflicting edits to shared Parameter %q", field)
			}
			return nil
		}
	}
	if err := setField(row, field, value); err != nil {
		return err
	}
	target, err := entry(row, field)
	if err != nil {
		return err
	}
	writes.values[target.YNode()] = value
	return nil
}

func (edit ParameterListEdit) move(parent *yaml.RNode, old, next []Parameter, writes parameterWrites) error {
	field, err := parent.Pipe(yaml.LookupCreate(yaml.SequenceNode, "parameters"))
	if err != nil {
		return err
	}
	list := resolved(field)
	if writes.lists[list.YNode()] {
		return fmt.Errorf("repeated edit of shared Parameter list at %v", edit.Edited)
	}
	writes.lists[list.YNode()] = true
	if list.IsTaggedNull() && len(old) == 0 && len(edit.Positions) == 0 {
		return setField(parent, "parameters", next)
	}
	items, err := indexedRows(list, len(old))
	if err != nil {
		return err
	}
	ordered := make([]*yaml.Node, len(next))
	for i, j := range edit.Positions {
		if i < 0 || i >= len(old) || j < 0 || j >= len(next) || ordered[j] != nil {
			return fmt.Errorf("invalid Parameter move %d to %d", i, j)
		}
		row := resolved(items[i])
		a, b := old[i], next[j]
		if (a.Key == nil) != (b.Key == nil) || a.Key != nil && *a.Key != *b.Key {
			if b.Key == nil {
				if err := setField(row, "key", nil); err != nil {
					return err
				}
			} else if err := writes.set(row, "key", *b.Key); err != nil {
				return err
			}
		}
		if a.Description != b.Description {
			if err := writes.set(row, "description", b.Description); err != nil {
				return err
			}
		}
		if a.Purpose != b.Purpose && !(a.Purpose == "" && b.Purpose == defaultParameterPurpose) {
			if err := writes.set(row, "purpose", string(b.Purpose)); err != nil {
				return err
			}
		}
		ordered[j] = items[i].YNode()
	}
	for j, p := range next {
		if ordered[j] == nil {
			ordered[j] = new(yaml.Node)
			if err := ordered[j].Encode(p); err != nil {
				return err
			}
		}
	}
	list.YNode().Content = ordered
	return nil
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
		next.Anchor = target.YNode().Anchor
		target.SetYNode(&next)
		return nil
	}
	return parent.PipeE(yaml.SetField(key, yaml.NewRNode(&next)))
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
