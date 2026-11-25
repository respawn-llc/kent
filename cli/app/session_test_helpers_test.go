package app

import (
	"testing"

	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/sessioncontract"
)

func createAuthoritativeTestSession(t *testing.T, root string, workspaceContainerName string, workspaceRoot string) (*session.Store, *sessiontest.Persistence) {
	t.Helper()
	return createTestSessionWithPersistence(t, root, workspaceContainerName, workspaceRoot, sessiontest.NewPersistence())
}

func createTestSessionWithPersistence(t *testing.T, root, workspaceContainerName, workspaceRoot string, persistence *sessiontest.Persistence) (*session.Store, *sessiontest.Persistence) {
	t.Helper()
	store, err := session.Create(root, workspaceContainerName, workspaceRoot, sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatalf("create authoritative session: %v", err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("persist authoritative session: %v", err)
	}
	return store, persistence
}
