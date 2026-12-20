package runtimeview

import (
	"strings"
	"testing"

	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/shared/sessioncontract"
)

func runtimeStepIDPointer(raw string) *string {
	normalized := strings.TrimSpace(raw)
	if normalized == "" {
		panic("runtime test Step identity must not be empty")
	}
	return &normalized
}

func newRuntimeViewSession(t *testing.T, persistence *sessiontest.Persistence, containerDir, containerName, workspaceRoot string) *session.Store {
	t.Helper()
	store, err := session.Create(containerDir, containerName, workspaceRoot, sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	return store
}

func newRuntimeViewParentAgentChild(t *testing.T, containerDir, containerName, workspaceRoot string) (*session.Store, string) {
	t.Helper()
	persistence := sessiontest.NewMemoryPersistence(session.EventLogVersionV2)
	parent := newRuntimeViewSession(t, persistence, containerDir, containerName, workspaceRoot)
	child, err := session.NewLazy(containerDir, containerName, workspaceRoot, sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatalf("create lazy child: %v", err)
	}
	if err := session.InitializeCreationContext(child, parent, session.SessionCreationSourceParentAgent, session.ChildContextOptions{}); err != nil {
		t.Fatalf("initialize child provenance: %v", err)
	}
	return child, parent.Meta().SessionID
}
