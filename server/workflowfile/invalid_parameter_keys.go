package workflowfile

import (
	"core/server/workflow"

	"sigs.k8s.io/kustomize/kyaml/yaml"
)

type invalidKeyForm uint8

const (
	missingKey invalidKeyForm = iota
	nullKey
	emptyKey
)

func parameterRows(root *yaml.RNode, b workflow.BranchKey) ([]*yaml.Node, error) {
	for _, part := range []string{"transitions", string(b.Transition), "branches", string(b.Branch), "parameters"} {
		var err error
		root, err = effectiveField(root, part)
		if err != nil || root == nil || root.IsTaggedNull() {
			return nil, err
		}
	}
	return root.YNode().Content, nil
}

func keyForm(row *yaml.Node) (invalidKeyForm, bool, error) {
	key, err := effectiveField(resolved(yaml.NewRNode(row)), "key")
	switch {
	case err != nil:
		return missingKey, false, err
	case key == nil:
		return missingKey, true, nil
	case key.IsTaggedNull():
		return nullKey, true, nil
	default:
		return emptyKey, key.YNode().ShortTag() == "!!str" && key.YNode().Value == "", nil
	}
}

func originalInvalidKeys(root *yaml.RNode, original Definition, kept map[workflow.BranchKey]workflow.BranchKey) (map[workflow.BranchKey]map[*yaml.Node]invalidKeyForm, error) {
	prior := map[workflow.BranchKey]map[*yaml.Node]invalidKeyForm{}
	for from := range kept {
		rows, err := parameterRows(root, from)
		if err != nil {
			return nil, err
		}
		// Null rows are elided by typed decoding, so they cannot give
		// evidence for an individual decoded Parameter position.
		if len(rows) != len(original.Transitions[Key(from.Transition)].Branches[Key(from.Branch)].Parameters) {
			continue
		}
		for _, row := range rows {
			form, invalid, err := keyForm(row)
			if err != nil {
				return nil, err
			}
			if invalid {
				if prior[from] == nil {
					prior[from] = map[*yaml.Node]invalidKeyForm{}
				}
				prior[from][row] = form
			}
		}
	}
	return prior, nil
}

func preservedInvalidKeys(root *yaml.RNode, prior map[workflow.BranchKey]map[*yaml.Node]invalidKeyForm, kept map[workflow.BranchKey]workflow.BranchKey) (map[workflow.BranchKey]map[int]bool, error) {
	preserved := map[workflow.BranchKey]map[int]bool{}
	for from, originalRows := range prior {
		to := kept[from]
		rows, err := parameterRows(root, to)
		if err != nil {
			return nil, err
		}
		for i, row := range rows {
			if resolved(yaml.NewRNode(row)).IsTaggedNull() {
				break
			}
			if old, ok := originalRows[row]; ok {
				form, invalid, err := keyForm(row)
				if err != nil {
					return nil, err
				}
				if invalid && form == old {
					if preserved[to] == nil {
						preserved[to] = map[int]bool{}
					}
					preserved[to][i] = true
				}
			}
		}
	}
	return preserved, nil
}
