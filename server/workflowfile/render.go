package workflowfile

import (
	"core/server/workflow"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Renames struct {
	Nodes, Groups, Transitions map[Key]Key
	Branches                   map[BranchRef]BranchRef
	ParameterLists             []ParameterListEdit
}

// Positions maps retained original row positions to edited positions.
type ParameterListEdit struct {
	Original, Edited BranchRef
	Positions        map[int]int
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
	merger.tracked = map[*yaml.Node]map[int]int{}
	for _, edit := range r.ParameterLists {
		a, b := edit.Original, edit.Edited
		oldKey := workflow.BranchKey{Transition: workflow.ModelKey(a.Transition), Branch: workflow.ModelKey(a.Branch)}
		newKey, ok := p.Branches[oldKey]
		if !ok || string(newKey.Transition) != string(b.Transition) || string(newKey.Branch) != string(b.Branch) {
			return nil, nil, fmt.Errorf("unmatched Parameter list %v -> %v", a, b)
		}
		list := value(value(value(value(ts, string(b.Transition)), "branches"), string(b.Branch)), "parameters")
		if _, exists := merger.tracked[list]; exists {
			return nil, nil, fmt.Errorf("repeated Parameter list %v", b)
		}
		positions := map[int]int{}
		for from, to := range edit.Positions {
			_, repeated := positions[to]
			if repeated || from < 0 || from >= len(original.Transitions[a.Transition].Branches[a.Branch].Parameters) || to < 0 || to >= len(d.Transitions[b.Transition].Branches[b.Branch].Parameters) {
				return nil, nil, fmt.Errorf("invalid Parameter positions %d -> %d", from, to)
			}
			positions[to] = from
		}
		merger.tracked[list] = positions
	}
	root := merger.merge(source, &next, "")
	if merger.err != nil {
		return nil, nil, merger.err
	}
	bindings := aliasBindings{origins: origins, used: map[string]bool{}, active: map[*yaml.Node]string{}}
	bindings.repair(root, false)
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

func (b *aliasBindings) repair(n *yaml.Node, key bool) {
	if n.Kind == yaml.AliasNode {
		source := n.Alias
		if name, ok := b.active[source]; ok {
			n.Value = name
			return
		}
		materialized := b.origins.clone(source)
		retainUseComments(materialized, n)
		*n = *materialized
		if key && isMergeKey(n) {
			n.Tag = "!!str"
		}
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
	for i, child := range n.Content {
		b.repair(child, n.Kind == yaml.MappingNode && i%2 == 0)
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

func isMergeKey(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Value == "<<" && n.ShortTag() == "!!merge"
}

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
				if isMergeKey(k) {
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
		if i < 0 || i >= len(entries) {
			return nil, fmt.Errorf("invalid YAML entry reference %d for %q", i, k)
		}
		out[k] = entries[i]
	}
	return out, nil
}

type documentMerger struct {
	tracked     map[*yaml.Node]map[int]int
	origins     nodeOrigins
	err         error
	collections map[*yaml.Node]map[workflow.ModelKey]workflow.ModelKey
}

func (m *documentMerger) text(n *yaml.Node) string {
	var s string
	if err := n.Decode(&s); err != nil {
		m.err = err
	}
	return s
}

func (m *documentMerger) merge(src, next *yaml.Node, field string) *yaml.Node {
	if src == nil {
		src = &yaml.Node{}
	}
	if src.Kind == yaml.AliasNode {
		target := m.merge(m.origins.clone(src.Alias), next, field)
		if target == nil {
			return nil
		}
		if sameYAMLValue(src.Alias, target) {
			return src
		}
		target.Anchor = ""
		retainUseComments(target, src)
		return target
	}
	if next.Kind == yaml.MappingNode {
		addresses, keyed := m.collections[next]
		out := *src
		m.origins.record(&out, src)
		out.Kind = next.Kind
		out.Tag = "!!map"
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
		type result struct {
			sourceEntry
			dropped bool
			changed bool
		}
		var inherited map[string]sourceEntry
		merges := yaml.Node{Kind: yaml.MappingNode}
		for i := 0; i < len(src.Content); i += 2 {
			if isMergeKey(src.Content[i]) {
				merges.Content = append(merges.Content, src.Content[i:i+2]...)
			}
		}
		if len(merges.Content) > 0 {
			var err error
			inherited, err = effectiveEntries(&merges)
			if err != nil {
				m.err = err
				return next
			}
		}
		reconcile := func(name string, k, v *yaml.Node) result {
			changed := false
			if keyed {
				dest, ok := addresses[workflow.ModelKey(name)]
				if !ok {
					return result{sourceEntry{k, v}, true, true}
				}
				if name != string(dest) {
					k = m.origins.clone(k)
					k.Kind = yaml.ScalarNode
					k.Tag = "!!str"
					k.Alias = nil
					k.Value = string(dest)
					name = k.Value
					changed = true
				}
			}
			b := value(next, name)
			used[name] = true
			switch {
			case b != nil && b.Tag == retainAuthoredNull && target(v).ShortTag() == "!!null":
				return result{sourceEntry{k, v}, false, changed}
			case b != nil && !omitted(b):
				child := m.merge(v, b, name)
				if child != nil {
					return result{sourceEntry{k, child}, false, changed || !sameYAMLValue(child, v)}
				}
			case b == nil:
				return result{sourceEntry{k, v}, false, changed}
			}
			return result{sourceEntry{k, v}, true, true}
		}
		emit := func(r result) {
			if r.dropped {
				pending = strings.TrimSpace(pending + "\n" + comments(r.key) + "\n" + comments(r.val))
				return
			}
			appendPair(r.key, r.val)
		}
		flatten := false
		direct := make([]result, len(src.Content)/2)
		for i := 0; i < len(src.Content); i += 2 {
			if !isMergeKey(src.Content[i]) {
				name := m.text(src.Content[i])
				r := reconcile(name, src.Content[i], src.Content[i+1])
				direct[i/2] = r
				if _, shadowed := inherited[name]; shadowed && (r.dropped || r.key != src.Content[i]) {
					flatten = true
				}
				delete(inherited, name)
			}
		}
		var inheritedResults []result
		for _, name := range slices.Sorted(maps.Keys(inherited)) {
			e := inherited[name]
			key := m.origins.clone(e.key)
			r := reconcile(name, key, m.origins.clone(e.val))
			flatten = flatten || r.dropped || key != r.key
			inheritedResults = append(inheritedResults, r)
		}
		survives := false
		for _, r := range inheritedResults {
			survives = survives || !r.dropped
		}
		for i := 0; i < len(src.Content); i += 2 {
			k, v := src.Content[i], src.Content[i+1]
			if !isMergeKey(k) {
				r := direct[i/2]
				emit(r)
				survives = survives || !r.dropped
				continue
			}
			if flatten {
				pending = strings.TrimSpace(pending + "\n" + comments(k) + "\n" + comments(v))
				for _, r := range inheritedResults {
					emit(r)
				}
				inheritedResults = nil
			} else {
				appendPair(k, v)
			}
		}
		for _, r := range inheritedResults {
			if flatten || r.changed {
				emit(r)
			}
		}
		for i := 0; i < len(next.Content); i += 2 {
			k, v := next.Content[i], next.Content[i+1]
			if !used[k.Value] && !omitted(v) {
				if child := m.merge(nil, v, k.Value); child != nil {
					appendPair(k, child)
					survives = true
				}
			}
		}
		out.FootComment = strings.TrimSpace(pending + "\n" + out.FootComment)
		if next.Tag == omitEmptyMapping && !survives {
			return nil
		}
		return &out
	}
	out := *next
	m.origins.record(&out, src)
	out.Line, out.Column = src.Line, src.Column
	out.HeadComment, out.LineComment, out.FootComment = src.HeadComment, src.LineComment, src.FootComment
	out.Anchor = src.Anchor
	if next.Kind == yaml.SequenceNode {
		if positions, tracked := m.tracked[next]; tracked {
			for i, item := range next.Content {
				var original *yaml.Node
				if pos, ok := positions[i]; ok {
					original = src.Content[pos]
				}
				out.Content[i] = m.merge(original, item, "")
			}
			return &out
		}
		id := "key"
		if field == "join_inputs" {
			id = "input_name"
		}
		type listKey struct {
			value   string
			present bool
		}
		identity := func(n *yaml.Node) listKey {
			if n == nil || omitted(n) {
				return listKey{}
			}
			return listKey{m.text(n), true}
		}
		index := func(seq *yaml.Node) map[listKey][]*yaml.Node {
			items := map[listKey][]*yaml.Node{}
			if seq != nil {
				for _, item := range seq.Content {
					fields, err := effectiveFields(item)
					if err != nil {
						m.err = err
						break
					}
					k := identity(fields.get(id))
					items[k] = append(items[k], item)
				}
			}
			return items
		}
		source := index(src)
		for i, item := range next.Content {
			k := identity(value(item, id))
			var original *yaml.Node
			if queue := source[k]; len(queue) > 0 {
				original = queue[0]
				source[k] = queue[1:]
			}
			out.Content[i] = m.merge(original, item, "")
		}
	}
	return &out
}
