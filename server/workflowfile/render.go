package workflowfile

import (
	"fmt"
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

func renamed(m map[Key]Key, k Key) Key {
	if v, ok := m[k]; ok {
		return v
	}
	return k
}

func renameMap(old, next *yaml.Node, m map[Key]Key) error {
	used := map[Key]bool{}
	for from, to := range m {
		if value(old, string(from)) == nil || value(next, string(to)) == nil || used[to] {
			return fmt.Errorf("invalid workflow rename %q to %q", from, to)
		}
		used[to] = true
	}
	if old != nil {
		for i := 0; i < len(old.Content); i += 2 {
			k := old.Content[i]
			if used[Key(k.Value)] {
				if _, moving := m[Key(k.Value)]; !moving {
					return fmt.Errorf("rename overlaps %q", k.Value)
				}
			}
			k.Value = string(renamed(m, Key(k.Value)))
		}
	}
	return nil
}

func (r Renames) apply(old, next *yaml.Node) error {
	branches := map[Key]map[Key]Key{}
	for a, b := range r.Branches {
		if renamed(r.Transitions, a.Transition) != b.Transition {
			return fmt.Errorf("branch rename changes owner: %v to %v", a, b)
		}
		if branches[a.Transition] == nil {
			branches[a.Transition] = map[Key]Key{}
		}
		branches[a.Transition][a.Branch] = b.Branch
	}
	for t, m := range branches {
		a := value(value(old, "transitions"), string(t))
		b := value(value(next, "transitions"), string(renamed(r.Transitions, t)))
		if err := renameMap(value(a, "branches"), value(b, "branches"), m); err != nil {
			return err
		}
	}
	for name, m := range map[string]map[Key]Key{"nodes": r.Nodes, "groups": r.Groups, "transitions": r.Transitions} {
		if err := renameMap(value(old, name), value(next, name), m); err != nil {
			return err
		}
	}
	return nil
}

// Render compares the two typed trees to identify authored fields. A key in
// the source tree alone is an extension and is retained without decoding it.
func (d Document) Render(r Renames) ([]byte, error) {
	d.SchemaVersion = SchemaVersion
	var next, old yaml.Node
	if err := next.Encode(d.Definition); err != nil {
		return nil, err
	}
	source := &yaml.Node{Kind: yaml.MappingNode}
	if len(d.tree.Content) > 0 {
		var original Definition
		if err := d.tree.Decode(&original); err != nil {
			return nil, err
		}
		if err := old.Encode(original); err != nil {
			return nil, err
		}
		source = cloneNode(d.tree.Content[0])
		for _, n := range []*yaml.Node{source, &old} {
			if err := r.apply(n, &next); err != nil {
				return nil, err
			}
		}
	}
	return yaml.Marshal(merge(source, &old, &next, ""))
}

func cloneNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, v := range n.Content {
		c.Content[i] = cloneNode(v)
	}
	return &c
}

func omit(key string, v *yaml.Node) bool {
	if v.ShortTag() == "!!null" {
		return true
	}
	switch key {
	case "requires_approval":
		return v.ShortTag() == "!!bool" && v.Value == "false"
	case "assignee_selection", "thinking_selection":
		return v.Kind == yaml.ScalarNode && v.Value == "default"
	case "context_mode", "description", "purpose":
		return v.Kind == yaml.ScalarNode && (v.Value == "" || key == "purpose" && v.Value == "ordinary" || key == "context_mode" && v.Value == "new_session")
	case "parameters", "join_inputs", "groups":
		return v.Kind != yaml.ScalarNode && len(v.Content) == 0
	}
	return false
}

func comments(n *yaml.Node) string {
	lines := []string{n.HeadComment, n.LineComment, n.FootComment}
	for _, c := range n.Content {
		lines = append(lines, comments(c))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func merge(src, old, next *yaml.Node, field string) *yaml.Node {
	if src == nil {
		src = &yaml.Node{}
	}
	if next.Kind == yaml.MappingNode {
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
				a, b := value(old, k.Value), value(next, k.Value)
				used[k.Value] = true
				switch {
				case b != nil && !omit(k.Value, b):
					appendPair(k, merge(v, a, b, k.Value))
				case a == nil && b == nil:
					appendPair(k, v)
				case b != nil:
					pending = strings.TrimSpace(strings.Join([]string{pending, comments(k), comments(v)}, "\n"))
				}
			}
		}
		for i := 0; i < len(next.Content); i += 2 {
			k, v := next.Content[i], next.Content[i+1]
			if !used[k.Value] && !omit(k.Value, v) {
				appendPair(k, merge(nil, nil, v, k.Value))
			}
		}
		out.FootComment = strings.TrimSpace(pending + "\n" + out.FootComment)
		return &out
	}
	out := *next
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
		source, previous := index(src), index(old)
		for i, item := range next.Content {
			k := value(item, id)
			if k != nil {
				out.Content[i] = merge(source[k.Value], previous[k.Value], item, "")
			}
		}
	}
	return &out
}
