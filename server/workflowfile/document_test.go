package workflowfile

import (
	"crypto/sha256"
	"errors"
	"sigs.k8s.io/kustomize/kyaml/yaml"
	"strings"
	"testing"
)

func TestNewDocumentHasNoRenameAuthority(t *testing.T) {
	d, err := Decode([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	raw, edit, err := (Document{Definition: d.Definition}).Render(Renames{Nodes: map[Key]Key{"previous": "work"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(edit.PairsFor(sha256.Sum256(raw)).Nodes) != 0 {
		t.Fatal("new document transferred an existing Node identity")
	}
}

func TestRenderRenamedDocument(t *testing.T) {
	d, err := Decode([]byte(strings.Replace(sample, "transitions:", "transitions:\n  a: {x-origin: first}\n  b: {x-origin: second}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	d.Transitions["c"] = d.Transitions["b"]
	d.Transitions["b"] = d.Transitions["a"]
	delete(d.Transitions, "a")
	raw, _, err := d.Render(Renames{Transitions: map[Key]Key{"a": "b", "b": "c"}})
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
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	d.Transitions["complete"] = d.Transitions["finish"]
	delete(d.Transitions, "finish")
	d.Nodes["review"] = d.Nodes["joined"]
	delete(d.Nodes, "joined")
	d.Nodes["review"].JoinInputProviders[0].Provider.Transition = "complete"
	raw, _, err := d.Render(Renames{
		Nodes:       map[Key]Key{"joined": "review"},
		Transitions: map[Key]Key{"finish": "complete"},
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
	if err != nil || yaml.GetValue(note) != "keep" || got.Nodes["review"].JoinInputProviders[0].Provider != (BranchRef{"complete", "next"}) {
		t.Fatal(string(raw), err)
	}
}

func TestSharedJoinProviderEdit(t *testing.T) {
	input := strings.NewReplacer("join_inputs: [", "join_inputs: &inputs [", "  done:", "  second: {kind: join, join_inputs: *inputs}\n  done:").Replace(sample)
	for _, node := range []Key{"joined", "second"} {
		d, err := Decode([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		d.Nodes[node].JoinInputProviders[0].Provider.Transition = "begin"
		raw, _, err := d.Render(Renames{})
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
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if rows := d.Nodes["joined"].JoinInputProviders; len(rows) != 2 || rows[1].InputName != "summary" {
		t.Fatal(rows)
	}
	d.Nodes["joined"].JoinInputProviders[1].Provider.Transition = "complete"
	raw, _, err := d.Render(Renames{})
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
	d, err := Decode([]byte(strings.Replace(sample, "nodes:", "nodes:\n  <<: {work: {kind: agent}}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	d.Revision++
	d.Nodes["other"] = d.Nodes["work"]
	delete(d.Nodes, "work")
	if _, _, err := d.Render(Renames{Nodes: map[Key]Key{"work": "other"}}); err == nil {
		t.Error("rename exposed an inherited Node at the original key")
	}
	d, err = Decode([]byte(`schema_version: 1
revision: 4
id: 73fa76c6-86a9-42fa-8408-24be6f5fd07b
<<: {transitions: {finish: {branches: {next: {to: done}}}}}
`))
	if err != nil {
		t.Fatal(err)
	}
	d.Revision++
	d.Transitions["finish"].Branches["extra"] = Branch{Target: "done"}
	if _, _, err := d.Render(Renames{}); err == nil {
		t.Error("accepted missing branch addition")
	}
}

func TestInheritedBranchSwap(t *testing.T) {
	d, err := Decode([]byte(strings.Replace(sample, "transitions:\n  begin:", "transitions:\n  <<:\n    begin:", 1)))
	if err != nil {
		t.Fatal(err)
	}
	b := d.Transitions["begin"].Branches
	b["check"], b["next"] = b["next"], b["check"]
	a, z := BranchRef{"begin", "check"}, BranchRef{"begin", "next"}
	if _, _, err := d.Render(Renames{Branches: map[BranchRef]BranchRef{a: z, z: a}}); err == nil {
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
	var newer UnsupportedVersion
	if _, err := Decode([]byte("<<: {schema_version: 2, revision: bad}\nnodes: null")); !errors.As(err, &newer) || newer.Version != 2 {
		t.Fatal(err)
	}
}

func TestSharedPrompt(t *testing.T) {
	input := strings.Replace(sample, "to: work}, check: {to: check", "to: work, prompt: &p {text: initial, extension: keep}}, check: {to: check, prompt: *p", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	const exact = "  hello\nworld  \n"
	check := d.Transitions["begin"].Branches["check"]
	if err := check.Prompt.Encode(map[string]string{"text": exact}); err != nil {
		t.Fatal(err)
	}
	d.Transitions["begin"].Branches["check"] = check
	raw, _, err := d.Render(Renames{})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range reopened.Transitions["begin"].Branches {
		var ext struct {
			Extension string `yaml:"extension"`
		}
		if text, err := b.PromptText(); err != nil || text != exact || b.Prompt.Decode(&ext) != nil || ext.Extension != "keep" {
			t.Fatal(string(raw), err)
		}
	}
	delete(reopened.Transitions["begin"].Branches, "next")
	if _, _, err := reopened.Render(Renames{}); err == nil {
		t.Fatal("surviving alias lost its definition")
	}
}

func TestSharedTransitionParameters(t *testing.T) {
	input := strings.Replace(sample, "finish: {", "finish: &shared {", 1) + "  alias: *shared\n"
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	ref := BranchRef{"alias", "next"}
	params := d.Transitions["alias"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	raw, _, err := d.Render(Renames{ParameterLists: []ParameterListEdit{{ref, ref, map[int]int{0: 1, 1: 0}}}})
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
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	work := d.Nodes["work"]
	work.Group = nil
	d.Nodes["work"] = work
	if _, _, err := d.Render(Renames{}); err == nil {
		t.Error("accepted an inherited group after clear")
	}
	work.Group = new(Key("team"))
	d.Nodes["work"] = work
	ref := BranchRef{"finish", "next"}
	d.Transitions["finish"].Branches["next"].Parameters[0].Key = nil
	if _, _, err := d.Render(Renames{ParameterLists: []ParameterListEdit{{ref, ref, map[int]int{0: 0, 1: 1}}}}); err == nil {
		t.Error("accepted an inherited Parameter key after clear")
	}

	d, err = Decode([]byte(strings.Replace(sample, "kind: script, script_path:", "kind: script, name: null, script_path:", 1)))
	if err != nil {
		t.Fatal(err)
	}
	work = d.Nodes["work"]
	work.Group = nil
	d.Nodes["work"] = work
	candidate, err := d.Prepare(d.Definition, Renames{})
	if err != nil {
		t.Fatal(err)
	}
	raw, saved, _, err := candidate.Finalize(d.ID, d.Revision, nil)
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
	d, err := Decode([]byte(strings.Replace(sample, "[{key: two}, {key: one}]", "null", 1)))
	if err != nil {
		t.Fatal(err)
	}
	ref := BranchRef{"finish", "next"}
	branch := d.Transitions["finish"].Branches["next"]
	branch.Parameters = []Parameter{{Key: new("summary"), Description: "Report"}}
	d.Transitions["finish"].Branches["next"] = branch
	raw, _, err := d.Render(Renames{ParameterLists: []ParameterListEdit{{Original: ref, Edited: ref}}})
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
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	var moves []ParameterListEdit
	for _, key := range []Key{"next", "other"} {
		ref := BranchRef{"finish", key}
		rows := d.Transitions["finish"].Branches[key].Parameters
		rows[0], rows[1] = rows[1], rows[0]
		moves = append(moves, ParameterListEdit{ref, ref, map[int]int{0: 1, 1: 0}})
	}
	if _, _, err := d.Render(Renames{ParameterLists: moves}); err == nil {
		t.Fatal("replayed positions on the same shared sequence")
	}
}

func TestParameterPositionsAfterNull(t *testing.T) {
	d, err := Decode([]byte(strings.Replace(sample, "{key: two}", "null, {key: two, x-note: keep}", 1)))
	if err != nil {
		t.Fatal(err)
	}
	ref := BranchRef{"finish", "next"}
	params := d.Transitions["finish"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	raw, _, err := d.Render(Renames{ParameterLists: []ParameterListEdit{{ref, ref, map[int]int{0: 1, 1: 0}}}})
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

func TestSharedParameterDescription(t *testing.T) {
	input := strings.Replace(sample, "{key: two}, {key: one}", "{key: two, description: &desc original}, {key: one, description: *desc}", 1)
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	ref := BranchRef{"finish", "next"}
	edit := Renames{ParameterLists: []ParameterListEdit{{ref, ref, map[int]int{0: 0, 1: 1}}}}
	rows := d.Transitions["finish"].Branches["next"].Parameters
	rows[0].Description, rows[1].Description = "first", "second"
	if _, _, err := d.Render(edit); err == nil {
		t.Fatal("accepted conflicting descriptions for one shared value")
	}
	for _, description := range []string{"original", "second"} {
		d, err := Decode([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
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
	d, err := Decode([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	ref := BranchRef{"finish", "next"}
	params := d.Transitions["finish"].Branches["next"].Parameters
	params[0], params[1] = params[1], params[0]
	raw, evidence, err := d.Render(Renames{ParameterLists: []ParameterListEdit{{ref, ref, map[int]int{0: 1, 1: 0, 2: 2}}}})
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
	if err != nil || len(rows) != 4 || !rows[0].IsTaggedNull() || rows[1].Field("key") != nil || !rows[2].Field("key").Value.IsTaggedNull() || rows[3].Field("key").Value.IsTaggedNull() || yaml.GetValue(rows[1].Field("x").Value) != "second" || yaml.GetValue(rows[2].Field("x").Value) != "first" {
		t.Fatal(string(raw), err)
	}
	for i := range params {
		if !evidence.PreservedInvalidKey(branchKey(ref), i) {
			t.Fatalf("missing invalid key evidence for Parameter %d", i)
		}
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
	if text, err := b["next"].PromptText(); err != nil || text != " value\n " || b["next"].AssigneeSelection != b["check"].AssigneeSelection || b["next"].ThinkingSelection != b["check"].ThinkingSelection {
		t.Fatal(b)
	}
}
