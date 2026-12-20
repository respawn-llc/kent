package registry

import (
	"testing"

	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/sessioncontract"
)

func newRegistryTestSession(t *testing.T, containerDir, containerName, workspaceRoot string) *session.Store {
	t.Helper()
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	store, err := session.Create(containerDir, containerName, workspaceRoot, sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return store
}
