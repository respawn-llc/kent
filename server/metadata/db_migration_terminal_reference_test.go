package metadata

import (
	"core/internal/testharness/idfixture"
	"core/shared/runtimeids"
	"testing"
	"time"

	"core/server/metadata/sqlitegen"
)

func TestTerminalReferenceCleanupPreservesUnfinishedReferencesAndValues(t *testing.T) {
	root := t.TempDir()
	db, err := openDatabaseAtVersionForTest(t, 90)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms, metadata_json)
VALUES ('project-terminal', 'Project', ?, ?, '{}')`, now, now)
	seedWorkflowGraph(t, db, "project-terminal", now)
	seedSessionCommandAuthorityLegacyWorkflowSession(t, db, "project-terminal", "workspace-terminal", "session-terminal", now)
	for i, fixture := range []struct {
		task, node, edge string
	}{
		{"task-6d469652-af94-44c7-ae6b-847040598f31", "node-done", "edge-done-1"},
		{"task-b0902cf7-d8e7-4c1a-bc16-49a89969c269", "node-agent", "edge-start-1"},
	} {
		execSeed(t, db, "task", workflowSeedTaskSQL, fixture.task, "link-1", i+1, fixture.task, now, now)
		execSeed(t, db, "current node", `INSERT INTO task_current_nodes
(task_id, node_id, entered_by_edge_id, current_input_values_json, prior_node_values_json)
VALUES (?, ?, ?, '{"result":"kept"}', '{"transition_parameters":{"done":{"result":"kept"}}}')`,
			fixture.task, workflowGraphSeedID(t, db, fixture.node), workflowGraphSeedID(t, db, fixture.edge))
	}
	execSeed(t, db, "retained Session owner", `UPDATE sessions SET task_id = 'task-6d469652-af94-44c7-ae6b-847040598f31' WHERE id = 'session-terminal'`)
	execSeed(t, db, "retained Session association", `INSERT INTO session_workflow_node_associations
(session_id, node_id, associated_at_unix_ms) VALUES ('session-terminal', ?, ?)`,
		workflowGraphSeedID(t, db, "node-agent"), now)
	execSeed(t, db, "retained comment", `INSERT INTO task_comments
(id, task_id, body, author_kind, author_id, created_at_unix_ms, updated_at_unix_ms)
VALUES ('comment-terminal', 'task-6d469652-af94-44c7-ae6b-847040598f31', 'retained comment', 'user', 'operator', ?, ?)`, now, now)
	execSeed(t, db, "pending approval", `INSERT INTO task_pending_approvals
(id, source_task_id, source_node_id, workflow_version, transition_snapshot_json, materialized_values_json, created_at_unix_ms)
VALUES ('approval-terminal', 'task-b0902cf7-d8e7-4c1a-bc16-49a89969c269', ?, 1, json_object('id', ?, 'source_node_id', ?), '{}', ?)`,
		workflowGraphSeedID(t, db, "node-agent"), workflowGraphSeedID(t, db, "group-done"), workflowGraphSeedID(t, db, "node-agent"), now)
	execSeed(t, db, "pending terminal target", `INSERT INTO task_pending_approval_branches
(approval_id, transition_branch_key, target_snapshot_json, effective_edge_configuration_json, context_source_resolution_json)
VALUES ('approval-terminal', 'done', json_object('entered_by_edge_id', ?, 'node_id', ?,
'prior_values', json('{"transition_parameters":{}}')), json_object('id', ?, 'transition_group_id', ?, 'target_node_id', ?), '{}')`,
		workflowGraphSeedID(t, db, "edge-done-1"), workflowGraphSeedID(t, db, "node-done"),
		workflowGraphSeedID(t, db, "edge-done-1"), workflowGraphSeedID(t, db, "group-done"), workflowGraphSeedID(t, db, "node-done"))
	var pendingBefore string
	const pendingContentQuery = `SELECT materialized_values_json FROM task_pending_approvals`
	if err := db.QueryRow(pendingContentQuery).Scan(&pendingBefore); err != nil {
		t.Fatal(err)
	}
	store := migrateMetadataTestStore(t, root, db)
	var pendingAfter string
	if err := store.db.QueryRow(pendingContentQuery).Scan(&pendingAfter); err != nil {
		t.Fatal(err)
	}
	if pendingAfter != pendingBefore {
		t.Fatalf("pending target changed: %s -> %s", pendingBefore, pendingAfter)
	}
	queries := sqlitegen.New(store.db)
	branches, err := queries.ListPendingApprovalPresentationBranches(t.Context(), `["approval-terminal"]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(branches) != 1 || !branches[0].TargetKey.Valid || branches[0].TargetKey.String != "done" || branches[0].TransitionBranchKey != "done" {
		t.Fatalf("approval did not resolve its current terminal target: %+v", branches)
	}
	var title, body, comment string
	var sessionOwner runtimeids.TaskID
	if err := store.db.QueryRow(`SELECT title, body FROM tasks WHERE id = X'6d469652af9444c7ae6b847040598f31'`).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT body FROM task_comments WHERE id = 'comment-terminal'`).Scan(&comment); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT task_id FROM sessions
JOIN session_workflow_node_associations ON session_id = sessions.id WHERE sessions.id = 'session-terminal'`).Scan(&sessionOwner); err != nil {
		t.Fatal(err)
	}
	if title != "Task" || body != "Body" || comment != "retained comment" || sessionOwner.String() != "6d469652-af94-44c7-ae6b-847040598f31" {
		t.Fatalf("completed content changed: %q %q %q %q", title, body, comment, sessionOwner)
	}
	for _, task := range []string{"task-done", "task-active"} {
		var edge []byte
		var input, prior string
		if err := store.db.QueryRow(`SELECT entered_by_edge_id, current_input_values_json, prior_node_values_json
FROM task_current_nodes WHERE task_id = ?`, idfixture.TaskID(task)).Scan(&edge, &input, &prior); err != nil {
			t.Fatal(err)
		}
		if (edge != nil) != (task == "task-active") {
			t.Fatalf("%s incoming reference = %v", task, edge)
		}
		if input != `{"result":"kept"}` || prior != `{"transition_parameters":{"done":{"result":"kept"}}}` {
			t.Fatalf("%s lost stored values: %s / %s", task, input, prior)
		}
	}
	// Neither the completed Task nor the Approval makes the terminal Branch
	// a current Task anchor. Removing it leaves the Approval pending.
	if count, err := queries.CountTaskEdgeReferences(t.Context(), branches[0].EdgeID); err != nil || count != 0 {
		t.Fatalf("terminal branch references = %d: %v", count, err)
	}
	execSeed(t, store.db, "remove selected Transition", `DELETE FROM workflow_transition_groups WHERE id = ?`, workflowGraphSeedID(t, store.db, "group-done"))
	if _, err := queries.GetTaskPendingApproval(t.Context(), "approval-terminal"); err != nil {
		t.Fatalf("approval must remain pending after removing the selected Transition: %v", err)
	}
}
