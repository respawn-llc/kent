package workflowfile

import (
	"errors"
	"strings"
	"testing"

	"core/server/workflow"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type draftFixture struct {
	Definition
	base     *Document
	retained workflow.KeyPairs
}

func openDraft(t *testing.T, input string) draftFixture {
	t.Helper()
	base, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	edited, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	return draftFixture{edited.Definition, base, originalKeys(t, base.Definition)}
}

func originalKeys(t *testing.T, d Definition) workflow.KeyPairs {
	t.Helper()
	keys := d.GraphKeys()
	match, err := workflow.MatchAppliedGraphKeys(keys, keys, workflow.KeyPairs{})
	if err != nil {
		t.Fatal(err)
	}
	return match.Retained
}

func (d draftFixture) Render(edit Edit) ([]byte, *SavedEdit, error) {
	raw, _, saved, err := d.render(edit)
	return raw, saved, err
}

func (d draftFixture) render(edit Edit) ([]byte, *Document, *SavedEdit, error) {
	edit.Retained = d.retained
	return d.base.Render(d.Definition, edit, nil)
}

func TestRenderSharedParameterEdits(t *testing.T) {
	ref := BranchRef{"finish", "next"}
	for _, tc := range []struct {
		name, parameters string
		edit             func([]Parameter) Edit
		keys             [2]*string
	}{
		{
			"aliased key edited through description",
			"[{key: two, description: &key ''}, {key: *key}]",
			func(rows []Parameter) Edit {
				rows[0].Description = "Team handoff"
				return Edit{}
			},
			[2]*string{new("two"), new("Team handoff")},
		},
		{
			"valid key moves ahead of retained invalid key through a shared list",
			"&rows [null, {key: null}, {key: one}]}, other: {to: done, parameters: *rows",
			func(rows []Parameter) Edit {
				rows[0], rows[1] = rows[1], rows[0]
				return Edit{ParameterLists: []ParameterListEdit{{branchKey(ref), map[int]int{0: 1, 1: 0}}}}
			},
			[2]*string{new("one"), nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(sample, "[{key: two}, {key: one}]", tc.parameters, 1)
			edited := openDraft(t, input)
			edits := tc.edit(edited.Transitions["finish"].Branches["next"].Parameters)
			edited.Revision++
			_, saved, _, err := edited.render(edits)
			if err != nil {
				t.Fatal(err)
			}
			for key, branch := range saved.Transitions["finish"].Branches {
				if len(branch.Parameters) != len(tc.keys) {
					t.Fatalf("branch %s Parameters: %v", key, branch.Parameters)
				}
				for i, parameter := range branch.Parameters {
					if got, want := optional(parameter.Key), optional(tc.keys[i]); got != want {
						t.Errorf("branch %s Parameter %d: got key %v, want %v", key, i, got, want)
					}
				}
			}
		})
	}
}

func TestNoOpWithHexRevision(t *testing.T) {
	input := strings.Replace(sample, "revision: 4", "revision: 0x3", 1)
	base, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	live, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	next := live.Definition
	next.Revision = 4
	raw, saved, _, err := base.Render(next, Edit{Retained: originalKeys(t, base.Definition)}, live)
	if err != nil || string(raw) != input || saved.Revision != 3 {
		t.Fatal(string(raw), err)
	}
}

func TestNewDocumentHasNoRenameAuthority(t *testing.T) {
	d, err := Decode([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	_, created, err := d.Definition.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := created.Nodes["work"]; !ok {
		t.Fatal("new document lost authored Node key")
	}
}

func TestRenderRenamedDocument(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "transitions:", "transitions:\n  a: {x-origin: first}\n  b: {x-origin: second}", 1))
	d.Transitions["c"] = d.Transitions["b"]
	d.Transitions["b"] = d.Transitions["a"]
	delete(d.Transitions, "a")
	d.retained.Transitions["a"], d.retained.Transitions["b"] = "b", "c"
	raw, _, err := d.Render(Edit{})
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Transitions map[string]struct {
			Origin string `yaml:"x-origin"`
		} `yaml:"transitions"`
	}
	if err := yaml.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if _, present := saved.Transitions["a"]; present || saved.Transitions["b"].Origin != "first" || saved.Transitions["c"].Origin != "second" {
		t.Fatal(string(raw))
	}
}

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

func TestRenameJoinProviderTransition(t *testing.T) {
	input := strings.Replace(sample, "input_name: summary", "input_name: summary, x-note: keep", 1)
	input = strings.Replace(input, "join_inputs: [", "join_inputs: [{input_name: first, provider: {transition: begin, branch: check}}, ", 1)
	d := openDraft(t, input)
	d.Transitions["complete"] = d.Transitions["finish"]
	delete(d.Transitions, "finish")
	branches := d.Transitions["complete"].Branches
	branches["approved"] = branches["next"]
	delete(branches, "next")
	params := branches["approved"].Parameters
	params[0], params[1] = params[1], params[0]
	d.Nodes["review"] = d.Nodes["joined"]
	delete(d.Nodes, "joined")
	rows := d.Nodes["review"].JoinInputProviders
	rows[1].Provider = BranchRef{"complete", "approved"}
	rows[0], rows[1] = rows[1], rows[0]
	positions := map[int]int{0: 1, 1: 0}
	d.retained.Nodes["joined"] = "review"
	d.retained.Transitions["finish"] = "complete"
	d.retained.Branches[branchKey(BranchRef{"finish", "next"})] = branchKey(BranchRef{"complete", "approved"})
	raw, _, err := d.Render(Edit{
		JoinLists:      []JoinListEdit{{"joined", positions}},
		ParameterLists: []ParameterListEdit{{branchKey(BranchRef{"finish", "next"}), positions}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	root, err := yaml.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	note, err := root.Pipe(yaml.Lookup("nodes", "review", "join_inputs", "0", "x-note"))
	gotRows := got.Nodes["review"].JoinInputProviders
	gotParams := got.Transitions["complete"].Branches["approved"].Parameters
	if err != nil || yaml.GetValue(note) != "keep" ||
		len(gotRows) != 2 || gotRows[0].InputName != "summary" || gotRows[0].Provider != (BranchRef{"complete", "approved"}) || gotRows[1].InputName != "first" ||
		len(gotParams) != 2 || optional(gotParams[0].Key) != "one" || optional(gotParams[1].Key) != "two" ||
		got.Transitions["begin"].Branches["next"].Target != "work" {
		t.Fatal(string(raw), err)
	}
}

func TestSharedJoinProviderEdit(t *testing.T) {
	input := strings.NewReplacer("join_inputs: [", "join_inputs: &inputs [", "  done:", "  second: {kind: join, join_inputs: *inputs}\n  done:").Replace(sample)
	for _, node := range []Key{"joined", "second"} {
		d := openDraft(t, input)
		d.Nodes[node].JoinInputProviders[0].Provider.Transition = "begin"
		raw, _, err := d.Render(Edit{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range []Key{"joined", "second"} {
			if provider := got.Nodes[node].JoinInputProviders[0].Provider; provider.Transition != "begin" {
				t.Fatalf("%s reopened with %v", node, provider)
			}
		}
	}
}

func TestJoinProviderPositionsAfterNull(t *testing.T) {
	input := strings.Replace(sample, "join_inputs: [", "join_inputs: [null, {input_name: first, provider: {transition: begin, branch: check}}, ", 1)
	d := openDraft(t, input)
	if rows := d.Nodes["joined"].JoinInputProviders; len(rows) != 2 || rows[1].InputName != "summary" {
		t.Fatal(rows)
	}
	d.Nodes["joined"].JoinInputProviders[1].Provider.Transition = "complete"
	raw, _, err := d.Render(Edit{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if rows := got.Nodes["joined"].JoinInputProviders; rows[0].Provider.Transition != "begin" || rows[1].Provider.Transition != "complete" {
		t.Fatal(rows)
	}
}

func TestRenderInheritedGraphEdits(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "nodes:", "nodes:\n  <<: {work: {kind: agent}}", 1))
	d.Revision++
	d.Nodes["other"] = d.Nodes["work"]
	delete(d.Nodes, "work")
	d.retained.Nodes["work"] = "other"
	if _, _, err := d.Render(Edit{}); err == nil {
		t.Error("rename exposed an inherited Node at the original key")
	}
	d = openDraft(t, `schema_version: 1
revision: 4
id: 73fa76c6-86a9-42fa-8408-24be6f5fd07b
<<: {transitions: {finish: {branches: {next: {to: done}}}}}
`)
	d.Revision++
	d.Transitions["finish"].Branches["extra"] = Branch{Target: "done"}
	if _, _, err := d.Render(Edit{}); err == nil {
		t.Error("accepted missing branch addition")
	}
}

func TestInheritedBranchSwap(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "transitions:\n  begin:", "transitions:\n  <<:\n    begin:", 1))
	b := d.Transitions["begin"].Branches
	b["check"], b["next"] = b["next"], b["check"]
	a, z := branchKey(BranchRef{"begin", "check"}), branchKey(BranchRef{"begin", "next"})
	d.retained.Branches[a], d.retained.Branches[z] = z, a
	if _, _, err := d.Render(Edit{}); err == nil {
		t.Error("accepted skipped branch rename")
	}
}

func TestDecodeGraph(t *testing.T) {
	if _, err := Decode([]byte(strings.Replace(sample, "to: work", "to: work, prompt: {text: 42}", 1))); err != nil {
		t.Fatal(err)
	}
	missing, err := Decode([]byte(strings.NewReplacer("from: start, ", "", "to: work", "", "transition: finish, branch: next", "").Replace(sample)))
	if err != nil {
		t.Fatal(err)
	}
	if missing.Transitions["begin"].Source != "" {
		t.Fatal(missing)
	}
	draft, err := Decode([]byte(strings.Replace(sample, "{key: two}, {key: one}", "{description: absent}, {key: '', description: blank}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	params := draft.Transitions["finish"].Branches["next"].Parameters
	if params[0].Key != nil || params[1].Key == nil || *params[1].Key != "" {
		t.Fatal("omitted and empty keys must be distinct")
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

func TestSchemaVersions(t *testing.T) {
	var conversion *yaml.TypeError
	if _, err := Decode([]byte("schema_version: [1]\n")); !errors.As(err, &conversion) {
		t.Fatalf("expected YAML conversion error, got %v", err)
	}
	for _, trailing := range []string{"", "\n---\n{}", "\n---\nnodes: ["} {
		var newer UnsupportedVersion
		if _, err := Decode([]byte("<<: {schema_version: 2, revision: bad}\nnodes: null" + trailing)); !errors.As(err, &newer) || newer.Version != 2 {
			t.Fatal(err)
		}
	}
	if _, err := Decode([]byte(sample + "\n---\n{}")); err == nil {
		t.Fatal("accepted a supported Workflow followed by another document")
	}
}

func TestSharedPrompt(t *testing.T) {
	input := strings.Replace(sample, "to: work}, check: {to: check", "to: work, prompt: &p {text: initial, extension: keep}}, check: {to: check, prompt: *p", 1)
	d := openDraft(t, input)
	const exact = "  hello\nworld  \n"
	check := d.Transitions["begin"].Branches["check"]
	check.Prompt = &InlinePrompt{Text: exact}
	d.Transitions["begin"].Branches["check"] = check
	raw, _, err := d.Render(Edit{})
	if err != nil {
		t.Fatal(err)
	}
	reopened := openDraft(t, string(raw))
	for _, b := range reopened.Transitions["begin"].Branches {
		if b.Prompt == nil || b.Prompt.Text != exact {
			t.Fatal(string(raw))
		}
	}
	root, err := yaml.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	ext, err := root.Pipe(yaml.Lookup("transitions", "begin", "branches", "next", "prompt", "extension"))
	if err != nil || yaml.GetValue(ext) != "keep" {
		t.Fatal(string(raw), err)
	}
	delete(reopened.Transitions["begin"].Branches, "next")
	delete(reopened.retained.Branches, branchKey(BranchRef{"begin", "next"}))
	if _, _, err := reopened.Render(Edit{}); err == nil {
		t.Fatal("surviving alias lost its definition")
	}
}

func TestSharedTransitionParameters(t *testing.T) {
	input := strings.Replace(sample, "finish: {", "finish: &shared {", 1) + "  alias: *shared\n"
	d := openDraft(t, input)
	ref := BranchRef{"alias", "next"}
	params := d.Transitions["alias"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	raw, _, err := d.Render(Edit{ParameterLists: []ParameterListEdit{{branchKey(ref), map[int]int{0: 1, 1: 0}}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []Key{"finish", "alias"} {
		rows := got.Transitions[key].Branches["next"].Parameters
		if len(rows) != 2 || *rows[0].Key != "one" || *rows[1].Key != "two" {
			t.Fatal(string(raw))
		}
	}
}

func TestClearInheritedFields(t *testing.T) {
	input := strings.NewReplacer("group: team", "<<: {group: team}", "{key: two}", "{<<: {key: two}, key: override}").Replace(sample)
	d := openDraft(t, input)
	work := d.Nodes["work"]
	work.Group = nil
	d.Nodes["work"] = work
	if _, _, err := d.Render(Edit{}); err == nil {
		t.Error("accepted an inherited group after clear")
	}
	d = openDraft(t, input)
	ref := BranchRef{"finish", "next"}
	d.Transitions["finish"].Branches["next"].Parameters[0].Key = nil
	if _, _, err := d.Render(Edit{ParameterLists: []ParameterListEdit{{branchKey(ref), map[int]int{0: 0, 1: 1}}}}); err == nil {
		t.Error("accepted an inherited Parameter key after clear")
	}

	d = openDraft(t, strings.Replace(sample, "kind: script, script_path:", "kind: script, name: null, script_path:", 1))
	work = d.Nodes["work"]
	work.Group = nil
	d.Nodes["work"] = work
	raw, saved, _, err := d.render(Edit{})
	if err != nil || saved.Nodes["work"].Group != nil {
		t.Fatal(string(raw), err)
	}
	root, err := yaml.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	name, err := root.Pipe(yaml.Lookup("nodes", "check", "name"))
	if err != nil || name == nil || !name.IsTaggedNull() {
		t.Fatal("unchanged authored null was lost", err)
	}
}

func TestFirstParameterFromNull(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "[{key: two}, {key: one}]", "null", 1))
	ref := BranchRef{"finish", "next"}
	branch := d.Transitions["finish"].Branches["next"]
	branch.Parameters = []Parameter{{Key: new("summary"), Description: "Report"}}
	d.Transitions["finish"].Branches["next"] = branch
	raw, _, err := d.Render(Edit{ParameterLists: []ParameterListEdit{{Original: branchKey(ref)}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := got.Transitions["finish"].Branches["next"].Parameters
	if len(rows) != 1 || *rows[0].Key != "summary" || rows[0].Description != "Report" {
		t.Fatal(string(raw))
	}
}

func TestSharedParameterListMovesOnce(t *testing.T) {
	input := strings.Replace(sample, "parameters: [{key: two}, {key: one}]", "parameters: &rows [{key: two}, {key: one}]}, other: {parameters: *rows", 1)
	d := openDraft(t, input)
	var moves []ParameterListEdit
	for _, key := range []Key{"next", "other"} {
		ref := BranchRef{"finish", key}
		rows := d.Transitions["finish"].Branches[key].Parameters
		rows[0], rows[1] = rows[1], rows[0]
		moves = append(moves, ParameterListEdit{branchKey(ref), map[int]int{0: 1, 1: 0}})
	}
	if _, _, err := d.Render(Edit{ParameterLists: moves}); err == nil {
		t.Fatal("replayed positions on the same shared sequence")
	}
}

func TestParameterPositionsAfterNull(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "{key: two}", "null, {key: two, x-note: keep}", 1))
	ref := BranchRef{"finish", "next"}
	params := d.Transitions["finish"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	raw, _, err := d.Render(Edit{ParameterLists: []ParameterListEdit{{branchKey(ref), map[int]int{0: 1, 1: 0}}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	rows := got.Transitions["finish"].Branches["next"].Parameters
	if *rows[0].Key != "one" || *rows[1].Key != "two" {
		t.Fatal(rows)
	}
}

func TestSharedMappingAdditions(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "  start: {kind: start}", "  start: &node {kind: start}\n  copy: *node", 1))
	for _, key := range []Key{"start", "copy"} {
		node := d.Nodes[key]
		node.Name = new(string(key))
		d.Nodes[key] = node
	}
	if _, _, err := d.Render(Edit{}); err == nil {
		t.Fatal("accepted different names for one shared mapping")
	}
}

func TestSharedMappingClearAndAssign(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "  start: {kind: start}", "  start: &node {kind: start, name: initial}\n  copy: *node", 1))
	start, copyNode := d.Nodes["start"], d.Nodes["copy"]
	start.Name, copyNode.Name = nil, new("changed")
	d.Nodes["start"], d.Nodes["copy"] = start, copyNode
	if _, _, err := d.Render(Edit{}); err == nil {
		t.Fatal("accepted a clear and assignment to one shared field")
	}
}

func TestSharedScalarAcrossFieldTypes(t *testing.T) {
	d := openDraft(t, strings.Replace(sample, "group: team", "name: &value team, group: *value", 1))
	node := d.Nodes["work"]
	node.Name, node.Group = new("other"), new(Key("other"))
	d.Nodes["work"] = node
	raw, _, err := d.Render(Edit{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if work := got.Nodes["work"]; *work.Name != "other" || *work.Group != "other" {
		t.Fatal(work)
	}
}

func TestSharedParameterDescription(t *testing.T) {
	input := strings.Replace(sample, "{key: two}, {key: one}", "{key: two, description: &desc original}, {key: one, description: *desc}", 1)
	d := openDraft(t, input)
	ref := BranchRef{"finish", "next"}
	edit := Edit{ParameterLists: []ParameterListEdit{{branchKey(ref), map[int]int{0: 0, 1: 1}}}}
	rows := d.Transitions["finish"].Branches["next"].Parameters
	rows[0].Description, rows[1].Description = "first", "second"
	if _, _, err := d.Render(edit); err == nil {
		t.Fatal("accepted conflicting descriptions for one shared value")
	}
	for _, description := range []string{"original", "second"} {
		d := openDraft(t, input)
		rows := d.Transitions["finish"].Branches["next"].Parameters
		rows[0].Description, rows[1].Description = description, "second"
		raw, _, err := d.Render(edit)
		if err != nil {
			t.Fatal(err)
		}
		reopened, err := Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		got := reopened.Transitions["finish"].Branches["next"].Parameters
		if got[0].Description != "second" || got[1].Description != "second" {
			t.Fatal(got)
		}
	}
}

func TestOrderedParameters(t *testing.T) {
	input := strings.Replace(sample, "{key: two}, {key: one}", "null, {key: null, x: first}, {x: second}, {key: '', x: third}", 1)
	d := openDraft(t, input)
	ref := BranchRef{"finish", "next"}
	params := d.Transitions["finish"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	raw, _, err := d.Render(Edit{ParameterLists: []ParameterListEdit{{branchKey(ref), map[int]int{0: 1, 1: 0, 2: 2}}}})
	if err != nil {
		t.Fatal(err)
	}
	root, err := yaml.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	list, err := root.Pipe(yaml.Lookup("transitions", "finish", "branches", "next", "parameters"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := list.Elements()
	if err != nil || len(rows) != 4 || !rows[0].IsTaggedNull() || rows[1].Field("key") != nil ||
		rows[2].Field("key") == nil || !rows[2].Field("key").Value.IsTaggedNull() ||
		rows[3].Field("key") == nil || rows[3].Field("key").Value.IsTaggedNull() || yaml.GetValue(rows[3].Field("key").Value) != "" {
		t.Fatal(string(raw), err)
	}
	for i, want := range []string{"second", "first", "third"} {
		field := rows[i+1].Field("x")
		if field == nil || yaml.GetValue(field.Value) != want {
			t.Fatal(string(raw))
		}
	}
}

func TestPromptStructure(t *testing.T) {
	for _, p := range []string{"flat", "[]", "{}", "{text: null}", "{text: []}", "{text: content, type: text}", "{text: content, type: null}", "{path: external}", "{text: content, path: external}", "{text: content, path: null}", "null"} {
		if _, err := Decode([]byte(strings.Replace(sample, "to: work", "to: work, prompt: "+p, 1))); err == nil {
			t.Errorf("accepted %s", p)
		}
	}
	d, err := Decode([]byte(strings.Replace(sample, "to: work", `to: work, assignee_selection: default, thinking_selection: default, prompt: {text: " value\n ", extension: 2}`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	b := d.Transitions["begin"].Branches
	if prompt := b["next"].Prompt; prompt == nil || prompt.Text != " value\n " || b["next"].AssigneeSelection != b["check"].AssigneeSelection || b["next"].ThinkingSelection != b["check"].ThinkingSelection {
		t.Fatal(b)
	}
	d, err = Decode([]byte(strings.Replace(sample, "to: work", `to: work, prompt: {text: ''}`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	b = d.Transitions["begin"].Branches
	if prompt := b["next"].Prompt; prompt == nil || prompt.Text != "" || b["check"].Prompt != nil {
		t.Fatal("omitted prompt and present empty text must be distinct")
	}
}
