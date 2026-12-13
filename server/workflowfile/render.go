package workflowfile

import (
	"core/server/workflow"
	"crypto/sha256"
	"fmt"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type Renames struct {
	Nodes, Groups, Transitions map[Key]Key
	Branches                   map[BranchRef]BranchRef
	ParameterLists             []ParameterListEdit
	Fields                     []FieldEdit
}

// FieldEdit addresses an existing containing entry after the graph renames.
// A nil value removes the occurrence, not the shared value behind it.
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
	hash  [sha256.Size]byte
	pairs workflow.KeyPairs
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
	d.SchemaVersion = SchemaVersion
	pairs := edit.domainPairs()
	var raw []byte
	var err error
	if d.source == nil {
		raw, err = yaml.Marshal(d.Definition)
	} else {
		var tree yaml.Node
		if err = yaml.Unmarshal(d.source, &tree); err != nil {
			return nil, nil, err
		}
		var original Definition
		if err = tree.Decode(&original); err != nil {
			return nil, nil, err
		}
		match, err := workflow.BindGraphKeys(original.GraphKeys(), d.GraphKeys(), pairs, false)
		if err != nil {
			return nil, nil, err
		}
		root := yaml.NewRNode(&tree)
		if original.Revision != d.Revision {
			if err = setField(root, "revision", d.Revision); err != nil {
				return nil, nil, err
			}
		}
		if err = editGraph(root, original, d.Definition, match); err != nil {
			return nil, nil, err
		}
		seen := map[BranchRef]bool{}
		for _, rows := range edit.ParameterLists {
			a, b := rows.Original, rows.Edited
			oldKey := workflow.BranchKey{Transition: workflow.ModelKey(a.Transition), Branch: workflow.ModelKey(a.Branch)}
			dest, ok := match.Retained.Branches[oldKey]
			if !ok || seen[a] || Key(dest.Branch) != b.Branch || Key(dest.Transition) != b.Transition {
				return nil, nil, fmt.Errorf("invalid Parameter list correspondence for %v", a)
			}
			seen[a] = true
			parent, err := root.Pipe(yaml.Lookup("transitions", string(b.Transition), "branches", string(b.Branch)))
			if err != nil {
				return nil, nil, err
			}
			if parent == nil {
				return nil, nil, fmt.Errorf("missing branch %v", b)
			}
			if err := rows.move(resolved(parent), original.Transitions[a.Transition].Branches[a.Branch].Parameters, d.Transitions[b.Transition].Branches[b.Branch].Parameters); err != nil {
				return nil, nil, err
			}
		}
		for _, change := range edit.Fields {
			parent := root
			for _, part := range change.Parent {
				parent, err = parent.Pipe(yaml.Get(part))
				if err != nil {
					return nil, nil, err
				}
				if parent == nil {
					return nil, nil, fmt.Errorf("missing entry %q", part)
				}
				parent = resolved(parent)
			}
			if err = setField(parent, change.Field, change.Value); err != nil {
				return nil, nil, err
			}
		}
		raw, err = yaml.Marshal(&tree)
		if err != nil {
			return nil, nil, err
		}
	}
	if err != nil {
		return nil, nil, err
	}
	check, err := Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	if check.Revision != d.Revision {
		return nil, nil, fmt.Errorf("revision edit was not applied")
	}
	return raw, &SavedEdit{hash: sha256.Sum256(raw), pairs: pairs}, nil
}

func (edit ParameterListEdit) move(parent *yaml.RNode, old, next []Parameter) error {
	f := parent.Field("parameters")
	var items []*yaml.RNode
	var list *yaml.RNode
	if f != nil {
		list = resolved(f.Value)
		var err error
		items, err = list.Elements()
		if err != nil {
			return err
		}
	}
	ordered := make([]*yaml.Node, len(next))
	for i, j := range edit.Positions {
		if i < 0 || i >= len(items) || i >= len(old) || j < 0 || j >= len(next) || ordered[j] != nil {
			return fmt.Errorf("invalid Parameter move %d to %d", i, j)
		}
		row := resolved(items[i])
		a, b := old[i], next[j]
		if (a.Key == nil) != (b.Key == nil) || a.Key != nil && *a.Key != *b.Key {
			if b.Key == nil {
				if err := row.PipeE(yaml.Clear("key")); err != nil {
					return err
				}
			} else if err := setField(row, "key", *b.Key); err != nil {
				return err
			}
		}
		if a.Description != b.Description {
			if err := setField(row, "description", b.Description); err != nil {
				return err
			}
		}
		if a.Purpose != b.Purpose && !(a.Purpose == "" && b.Purpose == defaultParameterPurpose) {
			if err := setField(row, "purpose", b.Purpose); err != nil {
				return err
			}
		}
		ordered[j] = items[i].YNode()
	}
	if list == nil {
		return setField(parent, "parameters", next)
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

func setField(parent *yaml.RNode, key string, v any) error {
	if v == nil {
		return parent.PipeE(yaml.Clear(key))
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
		tr := root.Field("transitions")
		if tr == nil || resolved(tr.Value).Field(string(from)) == nil {
			continue
		}
		parent := resolved(resolved(tr.Value).Field(string(from)).Value)
		var before, added []workflow.ModelKey
		kept := map[workflow.ModelKey]workflow.ModelKey{}
		for k := range old.Transitions[Key(from)].Branches {
			b := workflow.BranchKey{Transition: from, Branch: workflow.ModelKey(k)}
			before = append(before, b.Branch)
			if dest, ok := p.Branches[b]; ok {
				kept[b.Branch] = dest.Branch
			}
		}
		for _, b := range a.Branches {
			if b.Transition == to {
				added = append(added, b.Branch)
			}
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
