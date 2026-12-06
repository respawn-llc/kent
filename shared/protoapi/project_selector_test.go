package protoapi

import (
	"errors"
	"testing"

	"core/shared/serverapi"
)

func TestProjectSelectorReturnsKeyLookupErrorsWithoutSelectingAPath(t *testing.T) {
	for _, lookupErr := range []error{errors.New("metadata unavailable"), serverapi.ErrProjectNotFound} {
		t.Run(lookupErr.Error(), func(t *testing.T) {
			const workspaceProject = "workspace-project"
			selectWorkspace := func() (string, error) { return workspaceProject, nil }
			id, err := ResolveProjectSelector("CHECKOUT",
				func() bool { return true },
				selectWorkspace,
				func() (string, error) { return "", lookupErr },
				selectWorkspace,
				func() (*string, error) { id := workspaceProject; return &id, nil },
			)
			if id != "" || !errors.Is(err, lookupErr) {
				t.Fatalf("resolved to %q with error %v, want %v", id, err, lookupErr)
			}
		})
	}
}
