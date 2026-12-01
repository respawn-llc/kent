package workflowfile

import (
	"core/server/workflow"
	"crypto/sha256"
	"maps"
	"slices"
	"strconv"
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
	origins := nodeOrigins{}
	var original Definition
	if len(d.tree.Content) > 0 {
		if err := d.tree.Decode(&original); err != nil {
			return nil, nil, err
		}
		source = origins.clone(d.tree.Content[0])
	}
	pairs := r.domainPairs()
	match, err := workflow.BindGraphKeys(original.GraphKeys(), d.Definition.GraphKeys(), pairs, false)
	if err != nil {
		return nil, nil, err
	}
	p := match.Retained
	ts := value(&next, "transitions")
	merger := documentMerger{origins: origins, collections: map[*yaml.Node]map[workflow.ModelKey]workflow.ModelKey{
		value(&next, "groups"): p.Groups, value(&next, "nodes"): p.Nodes, ts: p.Transitions,
	}}
	if ts != nil {
		for i := 1; i < len(ts.Content); i += 2 {
			merger.collections[value(ts.Content[i], "branches")] = map[workflow.ModelKey]workflow.ModelKey{}
		}
	}
	for a, b := range p.Branches {
		branches := value(value(ts, string(b.Transition)), "branches")
		merger.collections[branches][a.Branch] = b.Branch
	}
	root := merger.merge(source, &next, "")
	if merger.err != nil {
		return nil, nil, merger.err
	}
	bindings := aliasBindings{origins: origins, used: map[string]bool{}, active: map[*yaml.Node]string{}}
	bindings.repair(root)
	wrapper := d.tree
	wrapper.Kind = yaml.DocumentNode
	wrapper.Content = []*yaml.Node{root}
	data, err := yaml.Marshal(&wrapper)
	if err != nil {
		return nil, nil, err
	}
	return data, &SavedEdit{hash: sha256.Sum256(data), pairs: pairs}, nil
}

type aliasBindings struct {
	origins nodeOrigins
	used    map[string]bool
	active  map[*yaml.Node]string
}

func (b *aliasBindings) repair(n *yaml.Node) {
	if n.Kind == yaml.AliasNode {
		source := n.Alias
		if name, ok := b.active[source]; ok {
			n.Value = name
			return
		}
		materialized := b.origins.clone(source)
		retainUseComments(materialized, n)
		*n = *materialized
		b.origins[n] = source
	}
	if n.Anchor != "" {
		base := n.Anchor
		for i := 2; b.used[n.Anchor]; i++ {
			n.Anchor = base + "_" + strconv.Itoa(i)
		}
		b.used[n.Anchor] = true
		if original := b.origins[n]; original != nil && sameYAMLValue(n, original) {
			b.active[original] = n.Anchor
		}
	}
	for _, child := range n.Content {
		b.repair(child)
	}
}

func retainUseComments(n, use *yaml.Node) {
	n.HeadComment = strings.TrimSpace(strings.Join([]string{n.HeadComment, use.HeadComment, use.LineComment}, "\n"))
	n.FootComment = strings.TrimSpace(n.FootComment + "\n" + use.FootComment)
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

type nodeOrigins map[*yaml.Node]*yaml.Node

func (o nodeOrigins) record(dest, src *yaml.Node) {
	if src.Anchor != "" {
		if origin := o[src]; origin != nil {
			o[dest] = origin
		} else {
			o[dest] = src
		}
	}
}
func (o nodeOrigins) clone(n *yaml.Node) *yaml.Node {
	c := *n
	o.record(&c, n)
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, v := range n.Content {
		c.Content[i] = o.clone(v)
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

func (m *documentMerger) normalizeMerge(src *yaml.Node, affected func(string) bool) error {
	if src.Kind != yaml.MappingNode || value(src, "<<") == nil {
		return nil
	}
	effective, err := effectiveFields(src)
	if err != nil {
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
			src.Content = append(src.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, m.origins.clone(&v))
		}
		break
	}
	return nil
}

type documentMerger struct {
	origins     nodeOrigins
	err         error
	collections map[*yaml.Node]map[workflow.ModelKey]workflow.ModelKey
}

func (m *documentMerger) merge(src, next *yaml.Node, field string) *yaml.Node {
	if src == nil {
		src = &yaml.Node{}
	}
	if src.Kind == yaml.AliasNode {
		target := m.merge(m.origins.clone(src.Alias), next, field)
		if sameYAMLValue(src.Alias, target) {
			return src
		}
		target.Anchor = ""
		retainUseComments(target, src)
		return target
	}
	if next.Kind == yaml.MappingNode {
		addresses, keyed := m.collections[next]
		if err := m.normalizeMerge(src, func(name string) bool {
			if keyed {
				dest, ok := addresses[workflow.ModelKey(name)]
				return !ok || string(dest) != name
			}
			b := value(next, name)
			return b != nil && b.ShortTag() == "!!null"
		}); err != nil {
			m.err = err
			return next
		}
		out := *src
		m.origins.record(&out, src)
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
				if keyed && k.ShortTag() != "!!merge" {
					dest, ok := addresses[workflow.ModelKey(k.Value)]
					if !ok {
						continue
					}
					k = m.origins.clone(k)
					k.Value = string(dest)
				}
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
		var inherited yamlFields
		if value(src, "<<") != nil {
			var err error
			inherited, err = effectiveFields(src)
			if err != nil {
				m.err = err
				return next
			}
		}
		for i := 0; i < len(next.Content); i += 2 {
			k, v := next.Content[i], next.Content[i+1]
			if !used[k.Value] && v.ShortTag() != "!!null" {
				if original, ok := inherited[k.Value]; ok {
					merged := m.merge(m.origins.clone(&original), v, k.Value)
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
	m.origins.record(&out, src)
	out.Line, out.Column = src.Line, src.Column
	out.HeadComment, out.LineComment, out.FootComment = src.HeadComment, src.LineComment, src.FootComment
	out.Anchor = src.Anchor
	if next.Kind == yaml.SequenceNode {
		id := "key"
		if field == "join_inputs" {
			id = "input_name"
		}
		index := func(seq *yaml.Node) map[string]*yaml.Node {
			items := map[string]*yaml.Node{}
			if seq != nil {
				for _, item := range seq.Content {
					fields, err := effectiveFields(item)
					if err != nil {
						m.err = err
						break
					}
					if k := fields.get(id); k != nil {
						items[k.Value] = item
					}
				}
			}
			return items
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
