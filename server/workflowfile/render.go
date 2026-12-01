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
			if target(n.Content[i]).Value == key {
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
	merger := documentMerger{origins: origins, policy: value(&next, "execution_target_policy"), collections: map[*yaml.Node]map[workflow.ModelKey]workflow.ModelKey{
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

type sourceEntry struct{ key, val *yaml.Node }

// Let yaml.v3 choose entries using its merge rules, while keeping the
// original key and value occurrences (including anchor identity).
func effectiveEntries(src *yaml.Node) (map[string]sourceEntry, error) {
	var entries []sourceEntry
	views := map[*yaml.Node]*yaml.Node{}
	var view func(*yaml.Node) *yaml.Node
	view = func(n *yaml.Node) *yaml.Node {
		if v := views[n]; v != nil {
			return v
		}
		v := *n
		views[n] = &v
		switch n.Kind {
		case yaml.AliasNode:
			v.Alias = view(n.Alias)
		case yaml.SequenceNode:
			v.Content = nil
			for _, c := range n.Content {
				v.Content = append(v.Content, view(c))
			}
		case yaml.MappingNode:
			v.Content = nil
			for i := 0; i < len(n.Content); i += 2 {
				k, val := n.Content[i], n.Content[i+1]
				v.Content = append(v.Content, k)
				if target(k).ShortTag() == "!!merge" {
					v.Content = append(v.Content, view(val))
					continue
				}
				v.Content = append(v.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(len(entries))})
				entries = append(entries, sourceEntry{k, val})
			}
		}
		return &v
	}
	var winners map[string]int
	if err := view(src).Decode(&winners); err != nil {
		return nil, err
	}
	out := make(map[string]sourceEntry, len(winners))
	for k, i := range winners {
		out[k] = entries[i]
	}
	return out, nil
}
func (m *documentMerger) normalizeMerge(src *yaml.Node, affected func(string, *yaml.Node) bool) error {
	if src.Kind != yaml.MappingNode || value(src, "<<") == nil {
		return nil
	}
	effective, err := effectiveEntries(src)
	if err != nil {
		return err
	}
	for name, entry := range effective {
		if !affected(name, entry.val) {
			continue
		}
		for i := 0; i < len(src.Content); i += 2 {
			k := target(src.Content[i])
			if k.ShortTag() != "!!merge" {
				delete(effective, k.Value)
			}
		}
		var kept []*yaml.Node
		for i := 0; i < len(src.Content); i += 2 {
			k, v := src.Content[i], src.Content[i+1]
			if target(k).ShortTag() == "!!merge" {
				src.HeadComment = strings.TrimSpace(src.HeadComment + "\n" + comments(k) + "\n" + comments(v))
				for _, name := range slices.Sorted(maps.Keys(effective)) {
					entry := effective[name]
					kept = append(kept, m.origins.clone(entry.key), m.origins.clone(entry.val))
				}
				continue
			}
			kept = append(kept, k, v)
		}
		src.Content = kept
		break
	}
	return nil
}

type documentMerger struct {
	policy      *yaml.Node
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
		if err := m.normalizeMerge(src, func(name string, original *yaml.Node) bool {
			if keyed {
				dest, ok := addresses[workflow.ModelKey(name)]
				return !ok || string(dest) != name
			}
			b := value(next, name)
			if b != nil && b == m.policy && b.Kind == yaml.MappingNode {
				for i := 1; i < len(b.Content); i += 2 {
					if b.Content[i].ShortTag() != "!!null" {
						return false
					}
				}
				fields, err := effectiveFields(original)
				if err != nil {
					m.err = err
					return false
				}
				for k := range fields {
					if value(b, k) == nil {
						return false
					}
				}
				return true
			}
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
			if value(next, target(k).Value) == m.policy && m.policy != nil && v.Kind == yaml.MappingNode && len(v.Content) == 0 {
				pending = strings.TrimSpace(pending + "\n" + comments(k) + "\n" + comments(v))
				return
			}
			if pending != "" {
				k.HeadComment = strings.TrimSpace(pending + "\n" + k.HeadComment)
				pending = ""
			}
			out.Content = append(out.Content, k, v)
		}
		if src.Kind == yaml.MappingNode {
			for i := 0; i < len(src.Content); i += 2 {
				k, v := src.Content[i], src.Content[i+1]
				name := target(k).Value
				if keyed && target(k).ShortTag() != "!!merge" {
					dest, ok := addresses[workflow.ModelKey(name)]
					if !ok {
						continue
					}
					if name != string(dest) {
						k = m.origins.clone(k)
						k.Kind = yaml.ScalarNode
						k.Tag = "!!str"
						k.Alias = nil
						k.Value = string(dest)
						name = k.Value
					}
				}
				b := value(next, name)
				used[name] = true
				switch {
				case b != nil && b.ShortTag() != "!!null":
					appendPair(k, m.merge(v, b, name))
				case b == nil:
					appendPair(k, v)
				case b != nil:
					pending = strings.TrimSpace(strings.Join([]string{pending, comments(k), comments(v)}, "\n"))
				}
			}
		}
		var inherited map[string]sourceEntry
		if value(src, "<<") != nil {
			var err error
			inherited, err = effectiveEntries(src)
			if err != nil {
				m.err = err
				return next
			}
		}
		for i := 0; i < len(next.Content); i += 2 {
			k, v := next.Content[i], next.Content[i+1]
			if !used[k.Value] && v.ShortTag() != "!!null" {
				if original, ok := inherited[k.Value]; ok {
					merged := m.merge(m.origins.clone(original.val), v, k.Value)
					if !sameYAMLValue(original.val, merged) {
						appendPair(m.origins.clone(original.key), merged)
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
