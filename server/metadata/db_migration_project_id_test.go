package metadata

import (
	"os"
	"path/filepath"
	"testing"

	"core/shared/runtimeids"
)

func TestProjectUUIDMigrationPreservesSessionAndWorkspace(t *testing.T) {
	db, err := openDatabaseAtVersionForTest(t, 109)
	if err != nil {
		t.Fatal(err)
	}
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	oldID := "project-" + id
	root, workspace := t.TempDir(), t.TempDir()
	session := runtimeids.NewSessionID().String()
	path := filepath.Join("projects", oldID, "sessions", session)
	if err := os.MkdirAll(filepath.Join(root, path), 0o700); err != nil {
		t.Fatal(err)
	}
	eventPath := filepath.Join(root, path, "events.jsonl")
	if err := os.WriteFile(eventPath, []byte("historical session content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms) VALUES (?, 'Project', 1000, 1000)`, oldID)
	execSeed(t, db, "workspace", `INSERT INTO workspaces (id, project_id, canonical_root_path, created_at_unix_ms, updated_at_unix_ms) VALUES ('workspace', ?, ?, 1000, 1000)`, oldID, workspace)
	execSeed(t, db, "default workspace", `UPDATE projects SET primary_workspace_id = 'workspace' WHERE id = ?`, oldID)
	execSeed(t, db, "workflow", `INSERT INTO workflows (id, name, created_at_unix_ms, updated_at_unix_ms) VALUES (X'BBBBBBBBBBBB4BBB8BBBBBBBBBBBBBBB', 'Workflow', 1000, 1000)`)
	execSeed(t, db, "workflow link", `INSERT INTO project_workflow_links (id, project_id, workflow_id, created_at_unix_ms, updated_at_unix_ms) VALUES ('link', ?, X'BBBBBBBBBBBB4BBB8BBBBBBBBBBBBBBB', 1000, 1000)`, oldID)
	execSeed(t, db, "default workflow", `UPDATE projects SET default_project_workflow_link_id = 'link' WHERE id = ?`, oldID)
	execSeed(t, db, "label", `INSERT INTO project_labels (id, project_id, name, ordinal, created_at_unix_ms, updated_at_unix_ms) VALUES ('label', ?, 'Label', 1, 1000, 1000)`, oldID)
	execSeed(t, db, "session", `INSERT INTO sessions (id, project_id, workspace_id, artifact_relpath, created_at_unix_ms, updated_at_unix_ms) VALUES (?, ?, 'workspace', ?, 1000, 1000)`, session, oldID, path)
	store := migrateMetadataTestStore(t, root, db)
	project, err := store.GetProjectHomeSummary(t.Context(), id)
	if err != nil || project.ProjectID != id || project.DefaultWorkflowID == nil || project.PrimaryWorkspace.WorkspaceID != "workspace" {
		t.Fatalf("migrated project = %+v, %v", project, err)
	}
	record, err := store.ResolvePersistedSession(t.Context(), session)
	if err != nil || record.SessionDir != filepath.Join(root, path) {
		t.Fatalf("migrated session = %+v, %v", record, err)
	}
	content, err := os.ReadFile(eventPath)
	if err != nil || string(content) != "historical session content\n" {
		t.Fatalf("session content = %q, %v", content, err)
	}
	sessions, err := store.ListProjectSessionIDs(t.Context(), id)
	if err != nil || len(sessions) != 1 || sessions[0] != session {
		t.Fatalf("migrated project sessions = %v, %v", sessions, err)
	}
}
