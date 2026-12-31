package testsetup

import (
	"fmt"
	"testing"

	"core/internal/testharness/idfixture"
	"core/shared/runtimeids"
)

// WorkflowID deterministically derives a canonical Workflow ID from a test label.
func WorkflowID(t testing.TB, label string) runtimeids.WorkflowID {
	t.Helper()
	return WorkflowIDValue(label)
}

func WorkflowIDValue(label string) runtimeids.WorkflowID {
	id, err := runtimeids.ParseWorkflowID(idfixture.UUID(label))
	if err != nil {
		panic(fmt.Sprintf("parse deterministic workflow ID: %v", err))
	}
	return id
}
