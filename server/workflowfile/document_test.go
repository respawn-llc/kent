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
	if d.Nodes["joined"].JoinInputProviders[0].Provider != (BranchRef{"finish", "next"}) || *d.Nodes["work"].Assignee != "absent_role" || d.Transitions["finish"].Branches["next"].Parameters[1].Key != "one" {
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
	for _, retained := range []string{"branch note", "assignee note", "thinking note", "nested", "language"} {
		if !strings.Contains(string(data), retained) {
			t.Errorf("lost %s:\n%s", retained, data)
		}
	}
	for _, omitted := range []string{"assignee_selection:", "thinking_selection:", "begin:"} {
		if strings.Contains(string(data), omitted) {
			t.Errorf("retained %s:\n%s", omitted, data)
		}
	}
	again, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	b := again.Transitions["launch"].Branches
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
	if b["x-choice"] != "default" || b["assignee_selection"] != nil {
		t.Fatal(b)
	}
}

func TestDefaultOverridesMerge(t *testing.T) {
	input := strings.Replace(sample, "to: work", "<<: {assignee_selection: previous_node, extension: keep}, to: work", 1)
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
	if err != nil || again.Transitions["begin"].Branches["next"].AssigneeSelection != SelectionDefault || !strings.Contains(string(data), "extension: keep") {
		t.Fatalf("%s: %v", data, err)
	}
}

func TestOrderedParametersRetainEarlierAliasValue(t *testing.T) {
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
