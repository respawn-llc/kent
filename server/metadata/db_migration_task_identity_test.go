package metadata

import (
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestTaskIdentityMigrationPreservesLinkedTasks(t *testing.T) {
	db, err := openDatabaseAtVersionForTest(t, 114)
	if err != nil {
		t.Fatal(err)
	}
	blocker, blocked := uuid.New(), uuid.New()
	oldBlocker, oldBlocked := "task-"+blocker.String(), "task-"+blocked.String()
	const project = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	workflow := workflowTestID(t, "1")
	node := uuid.New()
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms) VALUES (?, 'Project', 1000, 1000)`, project)
	execSeed(t, db, "workflow", `INSERT INTO workflows (id, name, created_at_unix_ms, updated_at_unix_ms) VALUES (?, 'Workflow', 1000, 1000)`, workflow)
	execSeed(t, db, "workflow link", `INSERT INTO project_workflow_links (id, project_id, workflow_id, created_at_unix_ms, updated_at_unix_ms) VALUES ('link', ?, ?, 1000, 1000)`, project, workflow)
	execSeed(t, db, "workspace", `INSERT INTO workspaces (id, project_id, canonical_root_path, created_at_unix_ms, updated_at_unix_ms) VALUES ('workspace', ?, ?, 1000, 1000)`, project, t.TempDir())
	execSeed(t, db, "blocker", workflowSeedTaskSQL, oldBlocker, "link", 1, "TASK-1", 1000, 1000)
	execSeed(t, db, "blocked", workflowSeedTaskSQL, oldBlocked, "link", 2, "TASK-2", 1000, 1000)
	execSeed(t, db, "execution target", `UPDATE tasks SET source_workspace_id = 'workspace', execution_target_mode = 'none', execution_target_provenance = 'resolved' WHERE id = ?`, oldBlocker)
	execSeed(t, db, "dependency", `INSERT INTO task_dependencies (blocker_task_id, blocked_task_id) VALUES (?, ?)`, oldBlocker, oldBlocked)
	execSeed(t, db, "session", `INSERT INTO sessions (id, project_id, task_id, artifact_relpath, created_at_unix_ms, updated_at_unix_ms) VALUES ('session', ?, ?, 'sessions/retained', 1000, 1000)`, project, oldBlocker)
	execSeed(t, db, "unowned session", `INSERT INTO sessions (id, project_id, artifact_relpath, created_at_unix_ms, updated_at_unix_ms) VALUES ('unowned', ?, 'sessions/unowned', 1000, 1000)`, project)
	execSeed(t, db, "agent", `INSERT INTO workflow_nodes (id, workflow_id, node_key, kind, display_name, subagent_role, completion_mode) VALUES (?, ?, 'agent', 'agent', 'Agent', 'default', 'tool')`, node[:], workflow)
	execSeed(t, db, "current node", `INSERT INTO task_current_nodes (task_id, node_id, session_id, current_input_values_json) VALUES (?, ?, 'session', '{"summary":"retained"}')`, oldBlocker, node[:])
	execSeed(t, db, "association", `INSERT INTO session_workflow_node_associations (session_id, node_id, associated_at_unix_ms) VALUES ('session', ?, 1000)`, node[:])
	execSeed(t, db, "prompt history", `INSERT INTO session_prompt_history_entries (session_id, text, created_at_unix_ms) VALUES ('session', 'Retained prompt', 1000)`)
	execSeed(t, db, "label", `INSERT INTO project_labels (id, project_id, name, ordinal, created_at_unix_ms, updated_at_unix_ms) VALUES ('label', ?, 'Label', 1, 1000, 1000)`, project)
	execSeed(t, db, "label assignment", `INSERT INTO task_label_assignments (task_id, label_id) VALUES (?, 'label')`, oldBlocker)
	execSeed(t, db, "comment", `INSERT INTO task_comments (id, task_id, body, author_kind, author_id, created_at_unix_ms, updated_at_unix_ms) VALUES ('comment', ?, 'Searchable comment', 'agent', 'author', 1000, 1000)`, oldBlocker)
	transition := uuid.New()
	execSeed(t, db, "transition", `INSERT INTO workflow_transition_groups (id, source_node_id, transition_id) VALUES (?, ?, 'next')`, transition[:], node[:])
	edge := uuid.New()
	execSeed(t, db, "approval edge", `INSERT INTO workflow_edges (id, transition_group_id, edge_key, target_node_id, context_mode, requires_approval) VALUES (?, ?, 'next', ?, 'new_session', 1)`, edge[:], transition[:], node[:])
	execSeed(t, db, "approval", `INSERT INTO task_pending_approvals (id, source_task_id, source_node_id, source_session_id, transition_group_id, materialized_values_json, created_at_unix_ms) VALUES ('approval', ?, ?, 'session', ?, '{"summary":"retained"}', 1000)`, oldBlocker, node[:], transition[:])
	execSeed(t, db, "fan-out", `INSERT INTO task_active_fanouts (task_id) VALUES (?)`, oldBlocked)
	execSeed(t, db, "fan-out branch", `INSERT INTO task_active_fanout_branches (task_id, transition_branch_key, arrival_state) VALUES (?, 'branch', 'pending')`, oldBlocked)
	execSeed(t, db, "branch position", `INSERT INTO task_current_nodes (task_id, node_id, transition_branch_key) VALUES (?, ?, 'branch')`, oldBlocked, node[:])
	beforeSearch := optionalNodeLabelMigrationRows(t, db, `SELECT rowid FROM task_search_fts WHERE task_search_fts MATCH 'searchable'`)

	if err := runMigrations(db); err != nil {
		t.Fatal(err)
	}
	var shortID, title, body, input, artifact string
	if err := db.QueryRowContext(t.Context(), `
		SELECT task.short_id, task.title, task.body, position.current_input_values_json, session.artifact_relpath
		FROM tasks task
		JOIN task_current_nodes position ON position.task_id = task.id
		JOIN sessions session ON session.task_id = task.id AND session.id = position.session_id
		JOIN session_workflow_node_associations association ON association.session_id = session.id AND association.node_id = position.node_id
		JOIN session_prompt_history_entries history ON history.session_id = session.id AND history.text = 'Retained prompt'
		JOIN task_dependencies dependency ON dependency.blocker_task_id = task.id
		JOIN tasks blocked ON blocked.id = dependency.blocked_task_id
		JOIN task_label_assignments assignment ON assignment.task_id = task.id AND assignment.label_id = 'label'
		JOIN task_comments comment ON comment.task_id = task.id AND comment.id = 'comment'
		    AND comment.author_kind = 'agent' AND comment.author_id = 'author'
		JOIN task_active_fanouts fanout ON fanout.task_id = blocked.id
		JOIN task_active_fanout_branches branch ON branch.task_id = fanout.task_id AND branch.arrival_state = 'pending'
		JOIN task_current_nodes branch_position ON branch_position.task_id = branch.task_id AND branch_position.transition_branch_key = branch.transition_branch_key
		JOIN task_pending_approvals approval ON approval.source_task_id = task.id AND approval.source_node_id = position.node_id
		    AND approval.source_session_id = session.id AND approval.materialized_values_json = '{"summary":"retained"}'
		WHERE task.id = ? AND blocked.id = ? AND blocked.short_id = 'TASK-2' AND position.node_id = ?
		    AND task.source_workspace_id = 'workspace' AND task.execution_target_mode = 'none'
		    AND approval.transition_group_id = ?
	`, blocker[:], blocked[:], node[:], transition[:]).Scan(&shortID, &title, &body, &input, &artifact); err != nil {
		t.Fatalf("linked Task UUIDs did not survive upgrade: %v", err)
	}
	if shortID != "TASK-1" || title != "Task" || body != "Body" || input != `{"summary":"retained"}` || artifact != "sessions/retained" {
		t.Fatalf("linked Task content changed: %q %q %q %q %q", shortID, title, body, input, artifact)
	}
	afterSearch := optionalNodeLabelMigrationRows(t, db, `
		SELECT task_search_fts.rowid FROM task_search_fts
		JOIN task_search_documents document ON document.document_id = task_search_fts.rowid
		WHERE task_search_fts MATCH 'searchable' AND document.comment_id = 'comment' AND document.task_id IS NULL`)
	if len(beforeSearch) != 1 || !reflect.DeepEqual(beforeSearch, afterSearch) {
		t.Fatalf("search document changed: %v -> %v", beforeSearch, afterSearch)
	}
	if rows := optionalNodeLabelMigrationRows(t, db, `SELECT id FROM sessions WHERE task_id IS NULL`); !reflect.DeepEqual(rows, [][]any{{"unowned"}}) {
		t.Fatalf("unowned Session changed: %v", rows)
	}
	if violations := optionalNodeLabelMigrationRows(t, db, `PRAGMA foreign_key_check`); len(violations) != 0 {
		t.Fatalf("foreign-key violations: %v", violations)
	}
}

func TestTaskIdentityMigrationFailurePreservesOriginalTask(t *testing.T) {
	db, err := openDatabaseAtVersionForTest(t, 114)
	if err != nil {
		t.Fatal(err)
	}
	workflow := workflowTestID(t, "1")
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms) VALUES ('project', 'Project', 1000, 1000)`)
	execSeed(t, db, "workflow", `INSERT INTO workflows (id, name, created_at_unix_ms, updated_at_unix_ms) VALUES (?, 'Workflow', 1000, 1000)`, workflow)
	execSeed(t, db, "workflow link", `INSERT INTO project_workflow_links (id, project_id, workflow_id, created_at_unix_ms, updated_at_unix_ms) VALUES ('link', 'project', ?, 1000, 1000)`, workflow)
	execSeed(t, db, "invalid historical Task", workflowSeedTaskSQL, "task-malformed", "link", 1, "TASK-1", 1000, 1000)
	before := optionalNodeLabelMigrationRows(t, db, `SELECT * FROM tasks`)
	if err := runMigrations(db); err == nil || !strings.Contains(err.Error(), "task_id must be a UUIDv4") {
		t.Fatalf("migration error = %v, want UUID validation failure", err)
	}
	if after := optionalNodeLabelMigrationRows(t, db, `SELECT * FROM tasks`); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed migration changed original data: %v -> %v", before, after)
	}
	var version int64
	if err := db.QueryRow(`SELECT max(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&version); err != nil || version != 114 {
		t.Fatalf("failed migration advanced version: %d, %v", version, err)
	}
}
