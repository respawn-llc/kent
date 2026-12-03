package workflowfile

import (
	"errors"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const sample = `schema_version: 1
revision: 4
id: 73fa76c6-86a9-42fa-8408-24be6f5fd07b
name: Example
nodes:
  start: {kind: start}
  work: {kind: agent, group: team, subagent_role: absent_role}
  check: {kind: script, script_path: absent.sh}
  joined: {kind: join, join_inputs: [{input_name: summary, provider: {transition: finish, branch: next}}]}
  done: {kind: terminal}
groups: {team: {name: Team}}
execution_target_policy: {mode: custom_ref, custom_ref: refs/heads/example}
transitions:
  begin: {from: start, branches: {next: {to: work}, check: {to: check}}}
  finish: {from: work, branches: {next: {to: done, parameters: [{key: two}, {key: one}]}}}
`

func TestDecodeGraph(t *testing.T) {
	missing, err := Decode([]byte(strings.NewReplacer("from: start, ", "", "to: work", "", "transition: finish, branch: next", "").Replace(sample)))
	if err != nil {
		t.Fatal(err)
	}
	saved, _, err := missing.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(saved); err != nil {
		t.Fatal(err, string(saved))
	}
	draft, err := Decode([]byte(strings.Replace(sample, "{key: two}, {key: one}", "{description: absent}, {key: '', description: blank}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	params := draft.Transitions["finish"].Branches["next"].Parameters
	if params[0].Key != nil || params[1].Key == nil || *params[1].Key != "" {
		t.Fatal("omitted and empty keys must be distinct")
	}
	for _, test := range []struct{ before, after string }{
		{"next: {to: work}, check:", `&branch_name review: {to: work}, *branch_name:`},
		{"parameters: [{key: two}, {key: one}]", "<<: {parameters: null}"},
		{"parameters: [{key: two}, {key: one}]", "x-list: &items [{key: one}, null], parameters: *items"},
		{"join_inputs: [{input_name: summary, provider: {transition: finish, branch: next}}]", "join_inputs: [null]"},
	} {
		if _, err := Decode([]byte(strings.Replace(sample, test.before, test.after, 1))); err == nil {
			t.Fatal(test.after)
		}
	}
	for _, c := range []struct {
		extra string
		valid bool
	}{
		{"groups: null", false}, {"transitions: null", false}, {"transitions: {<<: {finish: null}}", false},
		{"groups: {true: {}}", false}, {"groups: {<<: {true: {}}}", false}, {`groups: {<<: {"true": {}}}`, true},
		{"groups: {<<: {team: null}, team: {}}", true},
	} {
		_, err := Decode([]byte("schema_version: 1\nrevision: 1\nid: 73fa76c6-86a9-42fa-8408-24be6f5fd07b\nnodes: {}\n" + c.extra))
		if (err == nil) != c.valid {
			t.Fatal(c, err)
		}
	}
	for _, tr := range []string{"{from: start}", "{from: start, branches: null}", "{from: start, branches: {}}"} {
		_, err := Decode([]byte(strings.Replace(sample, "{from: start, branches: {next: {to: work}, check: {to: check}}}", tr, 1)))
		if (err == nil) != (tr == "{from: start, branches: {}}") {
			t.Fatalf("branches: %s, %v", tr, err)
		}
	}
	d, err := Decode([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if d.Transitions["begin"].Branches["next"].Target != "work" || d.Transitions["finish"].Branches["next"].Target != "done" {
		t.Fatal(d.Transitions)
	}
	if d.Nodes["joined"].JoinInputProviders[0].Provider != (BranchRef{"finish", "next"}) || *d.Nodes["work"].Assignee != "absent_role" || *d.Transitions["finish"].Branches["next"].Parameters[1].Key != "one" {
		t.Fatal(d.Definition)
	}
}

func TestRenderRenamedDocument(t *testing.T) {
	const branch = `branches:
      next: # branch note
        to: work
        extra: {nested: 3}
        assignee_selection: default # assignee note
        thinking_selection: default # thinking note
        prompt: {text: " leading\ntrailing  ", language: plain}`
	input := strings.Replace(sample, "{from: start, branches: {next: {to: work}, check: {to: check}}}", "\n    from: start\n    "+branch, 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	move := Renames{Transitions: map[Key]Key{"begin": "launch"}, Branches: map[BranchRef]BranchRef{{"begin", "next"}: {"launch", "work"}}}
	tr := d.Transitions["begin"]
	delete(d.Transitions, "begin")
	tr.Branches["work"] = tr.Branches["next"]
	delete(tr.Branches, "next")
	d.Transitions["launch"] = tr
	data, _, err := d.Render(move)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	b := again.Transitions["launch"].Branches
	trs := value(again.tree.Content[0], "transitions")
	branches := value(value(trs, "launch"), "branches")
	row := value(branches, "work")
	if value(trs, "begin") != nil || value(row, "assignee_selection") != nil || value(row, "thinking_selection") != nil || value(value(row, "extra"), "nested") == nil || value(value(row, "prompt"), "language") == nil {
		t.Fatal(string(data))
	}
	for _, note := range []string{"branch note", "assignee note", "thinking note"} {
		if !strings.Contains(comments(branches), note) {
			t.Fatal(string(data))
		}
	}
	if len(b) != 1 || b["work"].Prompt.Text != " leading\ntrailing  " {
		t.Fatal(b)
	}
}

func TestRenameInheritedBranchKeepsItsExtension(t *testing.T) {
	input := strings.Replace(sample, "branches: {next: {to: work}, check: {to: check}}", "branches: {<<: {next: {to: work, x-owner: Review}}, check: {to: check}}", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	b := d.Transitions["begin"].Branches
	b["verify"] = b["next"]
	delete(b, "next")
	raw, _, err := d.Render(Renames{Branches: map[BranchRef]BranchRef{{"begin", "next"}: {"begin", "verify"}}})
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	branches := value(value(value(root.Content[0], "transitions"), "begin"), "branches")
	extension := value(value(branches, "verify"), "x-owner")
	if extension == nil || extension.Value != "Review" || value(branches, "next") != nil {
		t.Fatalf("%s", raw)
	}
}

func TestRenderInheritedNodesAndAliasedParameter(t *testing.T) {
	overlay := strings.Replace(sample, "nodes:\n", "nodes:\n  <<: {work: {kind: agent, x-owner: inherited}}\n", 1)
	overlay = strings.Replace(overlay, "work: {kind: agent, group:", "work: {kind: agent, x-owner: direct, group:", 1)
	direct, err := Decode([]byte(overlay))
	if err != nil {
		t.Fatal(err)
	}
	direct.Nodes["verify"] = direct.Nodes["work"]
	delete(direct.Nodes, "work")
	saved, _, err := direct.Render(Renames{Nodes: map[Key]Key{"work": "verify"}})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Decode(saved)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := reopened.Nodes["work"]; present || value(value(value(reopened.tree.Content[0], "nodes"), "verify"), "x-owner").Value != "direct" {
		t.Fatal(string(saved))
	}
	input := strings.Replace(sample, "nodes:\n", "<<:\n  nodes:\n", 1)
	a, b, _ := strings.Cut(input, "  start:")
	nodes, rest, _ := strings.Cut("  start:"+b, "groups:")
	input = a + "  " + strings.ReplaceAll(strings.TrimSpace(nodes), "\n  ", "\n    ") + "\ngroups:" + rest
	input = strings.Replace(input, "  start:", "    start:", 1)
	input = strings.Replace(input, "work: {kind: agent", "work: {x-owner: team, kind: agent", 1)
	input = strings.Replace(input, "transitions:", "x-param: &p {key: two, x-hint: keep}\ntransitions:", 1)
	input = strings.Replace(input, "[{key: two}, {key: one}]", "[*p, {key: one}]", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	d.Nodes["verify"] = d.Nodes["work"]
	delete(d.Nodes, "work")
	raw, _, err := d.Render(Renames{Nodes: map[Key]Key{"work": "verify"}})
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	fields, err := effectiveFields(root.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	graph, err := effectiveFields(fields.get("nodes"))
	if err != nil {
		t.Fatal(err)
	}
	if graph.get("work") != nil || value(graph.get("verify"), "x-owner") == nil {
		t.Fatalf("%s", raw)
	}
	list := value(value(value(value(value(root.Content[0], "transitions"), "finish"), "branches"), "next"), "parameters")
	if value(target(list.Content[0]), "x-hint") == nil {
		t.Fatalf("%s", raw)
	}
}

func TestRenderAliasOfOmittedDefault(t *testing.T) {
	input := strings.Replace(sample, "to: work", "to: work, assignee_selection: &choice default, x-choice: *choice", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	data, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err = yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	tr := root["transitions"].(map[string]any)["begin"].(map[string]any)
	b := tr["branches"].(map[string]any)["next"].(map[string]any)
	if _, present := b["assignee_selection"]; b["x-choice"] != "default" || present {
		t.Fatal(b)
	}
}

func TestRenderAliasedKeysAndInheritedAnchor(t *testing.T) {
	unknown, err := Decode([]byte(strings.Replace(sample, "team: {name: Team}", "team: {name: Team}, removed: {x-key: &merge !!merge '<<'}", 1) + "*merge: 99999\n"))
	if err != nil {
		t.Fatal(err)
	}
	delete(unknown.Groups, "removed")
	rawUnknown, _, err := unknown.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	unknownAgain, err := Decode(rawUnknown)
	if err != nil {
		t.Fatal(err)
	}
	if field := value(unknownAgain.tree.Content[0], "<<"); field == nil || field.Value != "99999" {
		t.Fatal(string(rawUnknown))
	}
	input := strings.Replace(sample, "name: Example", "x-field: &field name\n*field: Example\nx-key: &node_key work", 1)
	input = strings.Replace(input, "  work: {kind: agent", "  *node_key: {x-note: keep, kind: agent", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	d.Name = "Edited"
	d.Nodes["verify"] = d.Nodes["work"]
	delete(d.Nodes, "work")
	raw, _, err := d.Render(Renames{Nodes: map[Key]Key{"work": "verify"}})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Decode(raw)
	if err != nil || reopened.Name != "Edited" || len(reopened.Nodes) != len(d.Nodes) {
		t.Fatal(err, string(raw))
	}
	extension := value(value(value(reopened.tree.Content[0], "nodes"), "verify"), "x-note")
	if extension == nil || extension.Value != "keep" {
		t.Fatal(string(raw))
	}
}

func TestInheritedCollectionKeepsAnchorBinding(t *testing.T) {
	input := `schema_version: 1
revision: 1
id: 73fa76c6-86a9-42fa-8408-24be6f5fd07b
name: Example
<<: {description: "", nodes: &graph {start: {kind: start}}}
x-graph: *graph
`
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	var tree yaml.Node
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	root := tree.Content[0]
	if value(root, "x-graph").Alias != value(root, "nodes") {
		t.Fatal(string(raw))
	}
}

func TestBranchAliasOverridesInheritedKey(t *testing.T) {
	input := strings.Replace(sample, "branches: {next: {to: work}, check: {to: check}}", "branches: {<<: {&branch_name review: {to: check}}, *branch_name: {to: work}}", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	d, err = Decode(raw)
	if err != nil || len(d.Transitions["begin"].Branches) != 1 || d.Transitions["begin"].Branches["review"].Target != "work" {
		t.Fatal(string(raw), err)
	}
}

func TestDefaultPolicyOmissionPreservesExtensions(t *testing.T) {
	for _, declaration := range []string{"execution_target_policy: *empty", "<<: {execution_target_policy: *empty}", "execution_target_policy: {mode: custom_ref, custom_ref: ref, x-owner: team}"} {
		input := strings.Replace(sample, "execution_target_policy: {mode: custom_ref, custom_ref: refs/heads/example}", "x-empty: &empty {}\n"+declaration+" # policy comment", 1)
		d, err := Decode([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(declaration, "x-owner") {
			d.ExecutionTargetPolicy = nil
		}
		raw, _, err := d.Render(Renames{})
		if err != nil {
			t.Fatal(err)
		}
		again, err := Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		fields, err := effectiveFields(again.tree.Content[0])
		p := fields.get("execution_target_policy")
		if err != nil || !strings.Contains(comments(&again.tree), "policy comment") || (p != nil) != strings.Contains(declaration, "x-owner") || (p != nil && (value(p, "x-owner") == nil || len(p.Content) != 2)) {
			t.Fatal(string(raw), err)
		}
	}
	for _, mode := range []string{"", "mode: ask_on_first_execution, "} {
		for _, extension := range []string{"", ", x-owner: team"} {
			input := strings.Replace(sample, "{mode: custom_ref, custom_ref: refs/heads/example}", "{"+mode+"custom_ref: stray"+extension+"} # policy note", 1)
			d, err := Decode([]byte(input))
			if err != nil {
				t.Fatal(err)
			}
			raw, _, err := d.Render(Renames{})
			if err != nil {
				t.Fatal(err)
			}
			again, err := Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			p := again.ExecutionTargetPolicy.Effective()
			policy := value(again.tree.Content[0], "execution_target_policy")
			if p.Mode != "ask_on_first_execution" || p.CustomRef != nil || (policy == nil) != (extension == "") || value(policy, "mode") != nil || value(policy, "custom_ref") != nil || !strings.Contains(comments(&again.tree), "policy note") {
				t.Fatal(string(raw))
			}
			if extension != "" && value(policy, "x-owner") == nil {
				t.Fatal(string(raw))
			}
		}
	}
}

func TestSurvivingAliasesShareOriginalValue(t *testing.T) {
	input := strings.Replace(sample, "groups: {team: {name: Team}}", "groups: {team: {name: Team}, old: {x: &shared {label: kept, parent: *shared}}}\nx-a: *shared\nx-b: *shared", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	delete(d.Groups, "old")
	raw, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	var tree yaml.Node
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	a, b := value(tree.Content[0], "x-a"), value(tree.Content[0], "x-b")
	if b.Alias != a || value(a, "parent").Alias != a {
		t.Fatal("surviving aliases lost their shared target")
	}
}

func TestEditAliasedParameterKeepsDocumentAndUseComments(t *testing.T) {
	input := "# detached header\n\n" + strings.Replace(sample, "transitions:", "x-param: &p {key: two, description: original, x-label: kept}\ntransitions:", 1)
	input = strings.Replace(input, "{from: work, branches: {next: {to: done, parameters: [{key: two}, {key: one}]}}}", "\n    from: work\n    branches:\n      next:\n        to: done\n        parameters:\n          - *p # use note\n          - {key: one}", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	d.Transitions["finish"].Branches["next"].Parameters[0].Description = "edited"
	raw, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	list := value(value(value(value(value(root.Content[0], "transitions"), "finish"), "branches"), "next"), "parameters")
	item := list.Content[0]
	if !strings.Contains(comments(&root), "detached header") || !strings.Contains(comments(item), "use note") || value(item, "x-label") == nil || value(item, "description").Value != "edited" || value(value(root.Content[0], "x-param"), "description").Value != "original" {
		t.Fatalf("%s", raw)
	}
}

func TestDefaultOverridesMerge(t *testing.T) {
	for _, direct := range []string{"", "assignee_selection: default, "} {
		input := strings.Replace(sample, "to: work", "<<: {assignee_selection: previous_node, extension: keep}, "+direct+"to: work", 1)
		d, err := Decode([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		b := d.Transitions["begin"].Branches["next"]
		b.AssigneeSelection = SelectionDefault
		d.Transitions["begin"].Branches["next"] = b
		data, _, err := d.Render(Renames{})
		if err != nil {
			t.Fatal(err)
		}
		again, err := Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		row := value(value(value(value(again.tree.Content[0], "transitions"), "begin"), "branches"), "next")
		if ext := value(row, "extension"); again.Transitions["begin"].Branches["next"].AssigneeSelection != SelectionDefault || ext == nil || ext.Value != "keep" {
			t.Fatalf("%s: %v", data, err)
		}
	}
}

func TestOrderedParametersRetainEarlierAliasValue(t *testing.T) {
	binary, err := Decode([]byte(strings.Replace(strings.Replace(sample, "name: Example", "!!binary bmFtZQ==: Example", 1), "{key: two}", "{key: !!binary dHdv, x-row: original}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	binary.Name = "Changed"
	rawBinary, _, err := binary.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(rawBinary)
	if err != nil {
		t.Fatal(err)
	}
	item := value(value(value(value(value(decoded.tree.Content[0], "transitions"), "finish"), "branches"), "next"), "parameters").Content[0]
	if ext := value(item, "x-row"); decoded.Name != "Changed" || ext == nil || ext.Value != "original" {
		t.Fatal(string(rawBinary))
	}
	draft, err := Decode([]byte(strings.Replace(sample, "{key: two}, {key: one}", "{description: keyless, x-id: absent}, # keyless note\n {key: '', description: empty, x-id: present}, {key: null, description: explicit, x-id: nullable}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	draft.Name = "Edited"
	dataDraft, _, err := draft.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := Decode(dataDraft)
	if err != nil {
		t.Fatal(err)
	}
	listDraft := value(value(value(value(value(again.tree.Content[0], "transitions"), "finish"), "branches"), "next"), "parameters")
	row := listDraft.Content[0]
	nullable := listDraft.Content[2]
	if key := value(nullable, "key"); key == nil || key.ShortTag() != "!!null" || value(nullable, "x-id").Value != "nullable" {
		t.Fatal(string(dataDraft))
	}
	if value(row, "key") != nil || value(row, "description").Value != "keyless" || value(row, "x-id") == nil || value(row, "x-id").Value != "absent" || !strings.Contains(comments(row), "keyless note") || value(listDraft.Content[1], "x-id").Value != "present" {
		t.Fatal(string(dataDraft))
	}
	for _, editKind := range []string{"unchanged", "rename", "clear"} {
		edited := editKind != "unchanged"
		input := strings.Replace(sample, "[{key: two}, {key: one}]", "[{key: summary, description: retained, x-id: first}, # first note\n {key: summary, x-id: second} # second note\n]", 1)
		d, err := Decode([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		params := d.Transitions["finish"].Branches["next"].Parameters
		edit := Renames{}
		if edited {
			params[0].Key = new("title")
			if editKind == "clear" {
				params[0].Key = nil
			}
			params[0], params[1] = params[1], params[0]
			branch := BranchRef{"finish", "next"}
			edit.ParameterLists = []ParameterListEdit{{branch, branch, map[int]int{0: 1, 1: 0}}}
		}
		raw, _, err := d.Render(edit)
		if err != nil {
			t.Fatal(err)
		}
		again, err := Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		list := value(value(value(value(value(again.tree.Content[0], "transitions"), "finish"), "branches"), "next"), "parameters")
		for i, item := range list.Content {
			id := []string{"first", "second"}[i]
			if edited {
				id = []string{"second", "first"}[i]
			}
			key := value(item, "key")
			if (params[i].Key == nil) != (key == nil) || (key != nil && key.Value != *params[i].Key) || (id == "first" && value(item, "description").Value != "retained") || value(item, "x-id").Value != id || !strings.Contains(comments(item), id+" note") {
				t.Fatal(string(raw))
			}
		}
	}
	input := strings.Replace(sample, "[{key: two}, {key: one}]", "[{key: two, description: &label Review}, {key: one, x-help: *label}]", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	params := d.Transitions["finish"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	data, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		t.Fatal(err)
	}
	list := value(value(value(value(value(root.Content[0], "transitions"), "finish"), "branches"), "next"), "parameters")
	var help string
	if err := value(list.Content[0], "x-help").Decode(&help); err != nil || help != "Review" || value(list.Content[0], "key").Value != "one" {
		t.Fatal(help, err)
	}
}

func TestSchemaVersions(t *testing.T) {
	var newer UnsupportedVersion
	if _, err := Decode([]byte("<<: {schema_version: 2, revision: bad}\nnodes: null")); !errors.As(err, &newer) || newer.Version != 2 {
		t.Fatal(err)
	}
	for _, header := range []string{`<<: {schema_version: "2", revision: 4}`, `<<: {schema_version: 1, revision: "4"}`} {
		_, err := Decode([]byte(strings.Replace(sample, "schema_version: 1\nrevision: 4", header, 1)))
		if err == nil || errors.As(err, &newer) {
			t.Fatal(header, err)
		}
	}
	for _, header := range []string{"<<: {schema_version: 1, revision: 4}", "<<: {schema_version: 2, revision: bad}\nschema_version: 1\nrevision: 4"} {
		if _, err := Decode([]byte(strings.Replace(sample, "schema_version: 1\nrevision: 4", header, 1))); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{"nodes: null", "nodes: []", "<<: {nodes: null}"} {
		if _, err := Decode([]byte("schema_version: 1\nrevision: 4\nid: 73fa76c6-86a9-42fa-8408-24be6f5fd07b\n" + body)); err == nil {
			t.Fatal(body)
		}
	}
	for _, p := range []string{"<<: {prompt: null}", `prompt: {text: &v 3}`, `prompt: {x: &v 3, text: *v}`} {
		if _, err := Decode([]byte(strings.Replace(sample, "to: work", "to: work, "+p, 1))); err == nil {
			t.Fatal(p)
		}
	}
	dAlias, errAlias := Decode([]byte(strings.Replace(sample, "to: work", `to: work, prompt: {x: &v " exact\n ", text: *v}`, 1)))
	if errAlias != nil || dAlias.Transitions["begin"].Branches["next"].Prompt.Text != " exact\n " {
		t.Fatal(errAlias)
	}
	_, err := Decode([]byte(strings.Replace(sample, "schema_version: 1", "schema_version: 2", 1)))
	var unsupported UnsupportedVersion
	if !errors.As(err, &unsupported) {
		t.Fatal(err)
	}
	d, err := decode([]byte(sample), 2, map[int]upgrade{1: func(root *yaml.Node) error { return nil }})
	if err != nil || d.SchemaVersion != 2 || d.Revision != 4 {
		t.Fatal(d, err)
	}
}

func TestPromptStructure(t *testing.T) {
	for _, p := range []string{"flat", "{type: text, text: content}", "{path: external}", "{text: content, path: external}", "null"} {
		if _, err := Decode([]byte(strings.Replace(sample, "to: work", "to: work, prompt: "+p, 1))); err == nil {
			t.Errorf("accepted %s", p)
		}
	}
	d, err := Decode([]byte(strings.Replace(sample, "to: work", `to: work, assignee_selection: default, thinking_selection: default, prompt: {text: " value\n ", extension: 2}`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	b := d.Transitions["begin"].Branches
	if b["next"].Prompt.Text != " value\n " || b["next"].AssigneeSelection != b["check"].AssigneeSelection || b["next"].ThinkingSelection != b["check"].ThinkingSelection {
		t.Fatal(b)
	}
}
