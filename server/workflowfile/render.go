package workflowfile

import (
	"core/server/workflow"
	"crypto/sha256"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Renames struct {
	Nodes, Groups, Transitions map[Key]Key
	Branches                   map[BranchRef]BranchRef
}

func value(n *yaml.Node, key string) *yaml.Node {
	if n != nil && n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
	}
	return nil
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
func expandAlias(n *yaml.Node) {
	if n != nil && n.Kind == yaml.AliasNode {
		copy := cloneNode(n.Alias)
		copy.Anchor = ""
		copy.HeadComment = strings.TrimSpace(copy.HeadComment + "\n" + n.HeadComment)
		*n = *copy
	}
}
func readdress(tree *yaml.Node, match workflow.KeyMatch) error {
	p := match.Retained
	retain := func(n *yaml.Node, lookup func(workflow.ModelKey) (workflow.ModelKey, bool)) error {
		if n == nil {
			return nil
		}
		expandAlias(n)
		if err := normalizeMerge(n, func(name string) bool {
			key := workflow.ModelKey(name)
			dest, ok := lookup(key)
			return !ok || dest != key
		}); err != nil {
			return err
		}
		kept := n.Content[:0]
		for i := 0; i < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.ShortTag() == "!!merge" {
				kept = append(kept, k, v)
				continue
			}
			if name, ok := lookup(workflow.ModelKey(k.Value)); ok {
				k.Value = string(name)
				kept = append(kept, k, v)
			}
		}
		n.Content = kept
		return nil
	}
	ts := value(tree, "transitions")
	if ts != nil {
		expandAlias(ts)
		changed := map[workflow.ModelKey]bool{}
		for a, b := range p.Branches {
			if a != b {
				changed[a.Transition] = true
			}
		}
		for _, a := range match.Removed.Branches {
			changed[a.Transition] = true
		}
		if err := normalizeMerge(ts, func(key string) bool { return changed[workflow.ModelKey(key)] }); err != nil {
			return err
		}
		for i := 0; i < len(ts.Content); i += 2 {
			parent := workflow.ModelKey(ts.Content[i].Value)
			if !changed[parent] {
				continue
			}
			expandAlias(ts.Content[i+1])
			if err := normalizeMerge(ts.Content[i+1], func(k string) bool { return k == "branches" }); err != nil {
				return err
			}
			if err := retain(value(ts.Content[i+1], "branches"), func(k workflow.ModelKey) (workflow.ModelKey, bool) {
				b, ok := p.Branches[workflow.BranchKey{Transition: parent, Branch: k}]
				return b.Branch, ok
			}); err != nil {
				return err
			}
		}
	}
	for name, m := range map[string]map[workflow.ModelKey]workflow.ModelKey{"transitions": p.Transitions, "groups": p.Groups, "nodes": p.Nodes} {
		if err := retain(value(tree, name), func(k workflow.ModelKey) (workflow.ModelKey, bool) { v, ok := m[k]; return v, ok }); err != nil {
			return err
		}
	}
	return nil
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
func (d Document) Render(r Renames) ([]byte, *SavedEdit, error) {
	d.SchemaVersion = SchemaVersion
	var next yaml.Node
	if err := next.Encode(d.Definition); err != nil {
		return nil, nil, err
	}
	source := &yaml.Node{Kind: yaml.MappingNode}
	var original Definition
	if len(d.tree.Content) > 0 {
		if err := d.tree.Decode(&original); err != nil {
			return nil, nil, err
		}
		source = cloneNode(d.tree.Content[0])
	}
	pairs := r.domainPairs()
	match, err := workflow.BindGraphKeys(original.GraphKeys(), d.Definition.GraphKeys(), pairs, false)
	if err != nil {
		return nil, nil, err
	}
	if err := readdress(source, match); err != nil {
		return nil, nil, err
	}
	var merger documentMerger
	root := merger.merge(source, &next, "")
	if merger.err != nil {
		return nil, nil, merger.err
	}
	restoreAliasOrder(root, map[string]*yaml.Node{})
	data, err := yaml.Marshal(root)
	if err != nil {
		return nil, nil, err
	}
	return data, &SavedEdit{hash: sha256.Sum256(data), pairs: pairs}, nil
}

func restoreAliasOrder(n *yaml.Node, anchors map[string]*yaml.Node) {
	if n.Kind == yaml.AliasNode {
		if target := anchors[n.Value]; target != nil && target.Line == n.Alias.Line && target.Column == n.Alias.Column && sameYAMLValue(target, n.Alias) {
			return
		}
		materialized := cloneNode(n.Alias)
		materialized.Anchor = ""
		materialized.HeadComment = strings.TrimSpace(materialized.HeadComment + "\n" + n.HeadComment)
		if n.LineComment != "" {
			materialized.LineComment = n.LineComment
		}
		*n = *materialized
	}
	if n.Anchor != "" {
		anchors[n.Anchor] = n
	}
	for _, child := range n.Content {
		restoreAliasOrder(child, anchors)
	}
}

func sameYAMLValue(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || a.ShortTag() != b.ShortTag() || a.Value != b.Value || a.Alias != b.Alias || len(a.Content) != len(b.Content) {
		return false
	}
	for i, c := range a.Content {
		if !sameYAMLValue(c, b.Content[i]) {
			return false
		}
	}
	return true
}

func cloneNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, v := range n.Content {
		c.Content[i] = cloneNode(v)
	}
	return &c
}

func comments(n *yaml.Node) string {
	lines := []string{n.HeadComment, n.LineComment, n.FootComment}
	for _, c := range n.Content {
		lines = append(lines, comments(c))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func normalizeMerge(src *yaml.Node, affected func(string) bool) error {
	if src.Kind != yaml.MappingNode || value(src, "<<") == nil {
		return nil
	}
	var effective map[string]yaml.Node
	if err := src.Decode(&effective); err != nil {
		return err
	}
	for name := range effective {
		if !affected(name) {
			continue
		}
		kept := src.Content[:0]
		for i := 0; i < len(src.Content); i += 2 {
			k, v := src.Content[i], src.Content[i+1]
			if k.ShortTag() == "!!merge" {
				src.HeadComment = strings.TrimSpace(src.HeadComment + "\n" + comments(k) + "\n" + comments(v))
				continue
			}
			delete(effective, k.Value)
			kept = append(kept, k, v)
		}
		src.Content = kept
		for _, k := range slices.Sorted(maps.Keys(effective)) {
			v := effective[k]
			src.Content = append(src.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, cloneNode(&v))
		}
		break
	}
	return nil
}

type documentMerger struct{ err error }

func (m *documentMerger) merge(src, next *yaml.Node, field string) *yaml.Node {
	if src == nil {
		src = &yaml.Node{}
	}
	if src.Kind == yaml.AliasNode {
		target := m.merge(cloneNode(src.Alias), next, field)
		if sameYAMLValue(src.Alias, target) {
			return src
		}
		target.Anchor = ""
		return target
	}
	if next.Kind == yaml.MappingNode {
		if err := normalizeMerge(src, func(name string) bool { b := value(next, name); return b != nil && b.ShortTag() == "!!null" }); err != nil {
			m.err = err
			return next
		}
		out := *src
		out.Kind = next.Kind
		out.Tag = next.Tag
		out.Content = nil
		used := map[string]bool{}
		pending := ""
		appendPair := func(k, v *yaml.Node) {
			if pending != "" {
				k.HeadComment = strings.TrimSpace(pending + "\n" + k.HeadComment)
				pending = ""
			}
			out.Content = append(out.Content, k, v)
		}
		if src.Kind == yaml.MappingNode {
			for i := 0; i < len(src.Content); i += 2 {
				k, v := src.Content[i], src.Content[i+1]
				b := value(next, k.Value)
				used[k.Value] = true
				switch {
				case b != nil && b.ShortTag() != "!!null":
					appendPair(k, m.merge(v, b, k.Value))
				case b == nil:
					appendPair(k, v)
				case b != nil:
					pending = strings.TrimSpace(strings.Join([]string{pending, comments(k), comments(v)}, "\n"))
				}
			}
		}
		var inherited map[string]yaml.Node
		if value(src, "<<") != nil {
			if err := src.Decode(&inherited); err != nil {
				m.err = err
				return next
			}
		}
		for i := 0; i < len(next.Content); i += 2 {
			k, v := next.Content[i], next.Content[i+1]
			if !used[k.Value] && v.ShortTag() != "!!null" {
				if original, ok := inherited[k.Value]; ok {
					merged := m.merge(cloneNode(&original), v, k.Value)
					if !sameYAMLValue(&original, merged) {
						appendPair(k, merged)
					}
					continue
				}
				appendPair(k, m.merge(nil, v, k.Value))
			}
		}
		out.FootComment = strings.TrimSpace(pending + "\n" + out.FootComment)
		return &out
	}
	out := *next
	out.Line, out.Column = src.Line, src.Column
	out.HeadComment, out.LineComment, out.FootComment = src.HeadComment, src.LineComment, src.FootComment
	out.Anchor = src.Anchor
	if next.Kind == yaml.SequenceNode {
		id := "key"
		if field == "join_inputs" {
			id = "input_name"
		}
		index := func(seq *yaml.Node) map[string]*yaml.Node {
			m := map[string]*yaml.Node{}
			if seq != nil {
				for _, item := range seq.Content {
					if k := value(item, id); k != nil {
						m[k.Value] = item
					}
				}
			}
			return m
		}
		source := index(src)
		for i, item := range next.Content {
			k := value(item, id)
			if k != nil {
				out.Content[i] = m.merge(source[k.Value], item, "")
			}
		}
	}
	return &out
}
