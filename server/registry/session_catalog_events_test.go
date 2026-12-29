package registry

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	"core/server/sessionstore"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/workflowcontract"
)

func TestSessionCatalogBacklogRetainsDistinctSessions(t *testing.T) {
	root := t.TempDir()
	meta := testsetup.OpenStore(t, root)
	newSession := func() (runtimeids.SessionID, string) {
		t.Helper()
		workspace := t.TempDir()
		binding := testsetup.ProjectForWorkspace(t, meta, workspace)
		store, err := session.Create(filepath.Join(root, "projects", binding.ProjectID, "sessions"), "sessions",
			workspace, sessioncontract.SessionCategoryMain, meta.AuthoritativeSessionStoreOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		return store.Identity().ID, binding.ProjectID
	}
	busy, first := newSession()
	quiet, second := newSession()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	seen := make(map[string]int)
	r := NewRuntimeRegistry(meta).WithWorkflowEventPublisher(func(_ context.Context, event workflowcontract.Event) error {
		seen[event.PrimaryEntityID]++
		if len(seen) == 2 || seen[first] > 1 {
			cancel()
		}
		return nil
	})
	// Queue a burst before starting the worker so there is no scheduling
	// race between accumulating changes and draining them.
	r.catalogMu.Lock()
	for range 1024 {
		r.enqueueSessionCatalogChange(busy)
	}
	r.enqueueSessionCatalogChange(quiet)
	r.catalogMu.Unlock()
	if err := r.RunSessionCatalogUpdates(ctx); err != nil {
		t.Fatal(err)
	}
	if seen[first] != 1 || seen[second] != 1 {
		t.Fatalf("wanted one invalidation per Project, got %v", seen)
	}
}
