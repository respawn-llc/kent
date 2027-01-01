package main

import (
	"errors"
	"testing"

	"core/shared/serverapi"
)

func TestClassifyWorkflowTaskSelectorPreservesPersistentTaskIDs(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		kind  workflowTaskSelectorKind
		value string
	}{
		{
			name:  "canonical persistent task id",
			raw:   "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			kind:  workflowTaskSelectorTaskID,
			value: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		},
		{
			name:  "ordinary short id",
			raw:   "KENT-432",
			kind:  workflowTaskSelectorShortID,
			value: "KENT-432",
		},
		{
			name:  "lowercase Short ID",
			raw:   "task-1",
			kind:  workflowTaskSelectorShortID,
			value: "TASK-1",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := classifyWorkflowTaskSelector(test.raw)
			if err != nil {
				t.Fatalf("classify selector: %v", err)
			}
			if got.kind != test.kind || got.value != test.value {
				t.Fatalf("selector = %+v, want kind=%d value=%q", got, test.kind, test.value)
			}
		})
	}
}

func TestClassifyWorkflowTaskSelectorRejectsInvalidFullIDs(t *testing.T) {
	for _, raw := range []string{" \t", "task-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"} {
		if _, err := classifyWorkflowTaskSelector(raw); err == nil {
			t.Fatalf("selector %q unexpectedly accepted", raw)
		}
	}
}

func TestWorkflowTaskNotFoundErrorPreservesMessageAndTypedIdentity(t *testing.T) {
	err := workflowTaskNotFoundError{errors.New("not found")}
	if !errors.Is(err, serverapi.ErrWorkflowTaskNotFound) {
		t.Fatalf("error is not classified as workflow-task-not-found: %v", err)
	}
}
