package testsetup

import (
	"database/sql"
	"path/filepath"
	"testing"

	"core/internal/testharness/databaseseed"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
)

func OpenStore(t testing.TB, persistenceRoot string) *metadata.Store {
	t.Helper()
	return openStoreDatabase(t, persistenceRoot, databaseseed.OpenCurrentMetadataDatabase(t), session.FileRecordStorage())
}

func StoreOpener(t testing.TB, persistenceRoot string) func() *metadata.Store {
	t.Helper()
	return storeOpener(t, persistenceRoot, session.FileRecordStorage())
}

func OpenMemoryRecordStore(t testing.TB, persistenceRoot string) *metadata.Store {
	t.Helper()
	return openStoreDatabase(t, persistenceRoot, databaseseed.OpenCurrentMetadataDatabase(t), sessiontest.NewMemoryRecordStorage(session.EventLogVersionV2))
}

func MemoryRecordStoreOpener(t testing.TB, persistenceRoot string) func() *metadata.Store {
	t.Helper()
	return storeOpener(t, persistenceRoot, sessiontest.NewMemoryRecordStorage(session.EventLogVersionV2))
}

func storeOpener(t testing.TB, persistenceRoot string, records session.RecordStorage) func() *metadata.Store {
	t.Helper()
	open := databaseseed.CurrentMetadataDatabaseOpener(t)
	return func() *metadata.Store {
		return openStoreDatabase(t, persistenceRoot, open(), records)
	}
}

func openStoreDatabase(t testing.TB, persistenceRoot string, db *sql.DB, records session.RecordStorage) *metadata.Store {
	t.Helper()
	store, err := metadata.NewStore(persistenceRoot, db, records)
	if err != nil {
		_ = db.Close()
		t.Fatalf("metadata.NewStore: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close metadata store: %v", err)
		}
	})
	return store
}

func OpenSessionProjectWorkspaceContextReader(t testing.TB, sessionStore *session.Store) *metadata.Store {
	t.Helper()
	store := OpenStore(t, filepath.Dir(sessionStore.Dir()))
	ImportSessionProjectWorkspaceContext(t, store, sessionStore)
	return store
}

func ImportSessionProjectWorkspaceContext(
	t testing.TB,
	store *metadata.Store,
	sessionStore *session.Store,
) {
	t.Helper()
	if _, err := store.RegisterWorkspaceBinding(t.Context(), sessionStore.Meta().WorkspaceRoot); err != nil {
		t.Fatalf("register Session Project Workspace: %v", err)
	}
	if err := store.ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{
		SessionDir:   sessionStore.Dir(),
		Meta:         sessionStore.Meta(),
		ContextFacts: sessionStore.ContextFacts(),
	}); err != nil {
		t.Fatalf("import Session Project Workspace context: %v", err)
	}
}
