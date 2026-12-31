package sqlitegen

import (
	"core/internal/testharness/idfixture"
	"testing"
)

func TestListWorkflowTaskStatusProjectionByTasksUsesLiveQuestionAndApprovalPrecedence(t *testing.T) {
	db := openSQLiteFixture(t)
	t.Cleanup(func() { _ = db.Close() })
	createCurrentNodeStatusFixture(t, db)
	if _, err := db.Exec(`
CREATE TABLE workflow_task_status_records (
	task_id BLOB PRIMARY KEY,
	is_done INTEGER NOT NULL,
	kind TEXT NOT NULL,
	primary_status_rank INTEGER NOT NULL,
	node_ids_json TEXT NOT NULL,
	attention_types_json TEXT NOT NULL
);
INSERT INTO workflow_task_status_records
	(task_id, is_done, kind, primary_status_rank, node_ids_json, attention_types_json)
VALUES
	(X'a4c3ed04a95a4da18a9d235c83d868be', 1, 'running', 5, '[]', '[]'),
	(X'1f5087db919c4d5c923c7f507d3fcce8', 0, 'active', 8, '[]', '[]'),
	(X'f7181b97f5014b4b89b1e4d6942c1cca', 0, 'active', 8, '[]', '[]'),
	(X'c1cba56445ea4c66a31b7d073b16810d', 0, 'active', 8, '[]', '[]'),
	(X'2dfc1d30c74e4cce90e1556ee68943ac', 0, 'waiting_approval', 3, '[]', '["approval"]'),
	(X'c071cf5f5ed648848c70155b6f05f755', 0, 'active', 8, '[]', '[]'),
	(X'd36be64942484e06ac18f38ea1119dfe', 0, 'active', 8, '[]', '[]'),
	(X'8aa2b33ff77f4bc59fb897c45516d9e2', 0, 'running', 5, '[]', '[]'),
	(X'd306f429c28a4ed8893e62803b8a90b2', 0, 'queued', 6, '[]', '[]'),
	(X'bf983097d6d14a92a368a3008716815d', 0, 'waiting_question', 2, '[]', '["question"]'),
	(X'0631a5b568114ec4a1527c7301b997da', 0, 'active', 8, '[]', '[]');
INSERT INTO workflow_nodes (id, kind) VALUES ('agent', 'agent'), ('script', 'script');
INSERT INTO task_current_nodes (task_id, node_id, scheduling_state)
SELECT task_id, 'agent', 'admitted'
FROM workflow_task_status_records
WHERE task_id IN (X'a4c3ed04a95a4da18a9d235c83d868be', X'1f5087db919c4d5c923c7f507d3fcce8', X'f7181b97f5014b4b89b1e4d6942c1cca', X'c1cba56445ea4c66a31b7d073b16810d', X'2dfc1d30c74e4cce90e1556ee68943ac', X'c071cf5f5ed648848c70155b6f05f755', X'd36be64942484e06ac18f38ea1119dfe');
INSERT INTO task_current_nodes (task_id, node_id, scheduling_state)
VALUES (X'0631a5b568114ec4a1527c7301b997da', 'script', 'admitted');
CREATE VIEW task_records AS SELECT
	task_id AS id, 'project' AS project_id, 'link' AS project_workflow_link_id,
	x'0123456789ab4def8123456789abcdef' AS workflow_id, 1 AS workflow_revision_seen,
	1 AS task_seq, task_id AS short_id, task_id AS title, '' AS body, '' AS source_url,
	NULL AS pr_url, NULL AS source_workspace_id, NULL AS managed_worktree_id,
	NULL AS pending_initial_managed_branch_name, NULL AS execution_target_mode,
	NULL AS execution_target_requested_ref, NULL AS execution_target_resolved_ref,
	NULL AS execution_target_commit_oid, NULL AS execution_target_provenance,
	1 AS created_at_unix_ms, 1 AS updated_at_unix_ms, '{}' AS metadata_json
FROM workflow_task_status_records;
CREATE TABLE task_pending_approvals (id TEXT PRIMARY KEY, source_task_id BLOB NOT NULL);
INSERT INTO task_pending_approvals VALUES
	('first', X'2dfc1d30c74e4cce90e1556ee68943ac'), ('second', X'2dfc1d30c74e4cce90e1556ee68943ac'),
	('third', X'f7181b97f5014b4b89b1e4d6942c1cca'), ('unrelated', X'd9298a10d1b04358b7dc4bd85dac641b');
`); err != nil {
		t.Fatalf("create status projection fixture: %v", err)
	}

	rows, err := New(db).ListWorkflowTaskStatusProjectionByTasks(t.Context(), ListWorkflowTaskStatusProjectionByTasksParams{
		TaskIdsJson: `["c071cf5f-5ed6-4884-8c70-155b6f05f755","2dfc1d30-c74e-4cce-90e1-556ee68943ac","f7181b97-f501-4b4b-89b1-e4d6942c1cca","c1cba564-45ea-4c66-a31b-7d073b16810d","a4c3ed04-a95a-4da1-8a9d-235c83d868be","d36be649-4248-4e06-ac18-f38ea1119dfe","1f5087db-919c-4d5c-923c-7f507d3fcce8","0631a5b5-6811-4ec4-a152-7c7301b997da","bf983097-d6d1-4a92-a368-a3008716815d","d306f429-c28a-4ed8-893e-62803b8a90b2","8aa2b33f-f77f-4bc5-9fb8-97c45516d9e2"]`,
		LiveTaskStatesJson: `[
				{"task_id":"2dfc1d30-c74e-4cce-90e1-556ee68943ac","has_running":true},
				{"task_id":"f7181b97-f501-4b4b-89b1-e4d6942c1cca","has_waiting_approval":true},
				{"task_id":"c1cba564-45ea-4c66-a31b-7d073b16810d","has_waiting_approval":true,"waiting_question":true},
				{"task_id":"a4c3ed04-a95a-4da1-8a9d-235c83d868be","has_waiting_approval":true,"waiting_question":true},
				{"task_id":"1f5087db-919c-4d5c-923c-7f507d3fcce8","waiting_question":true},
				{"task_id":"d36be649-4248-4e06-ac18-f38ea1119dfe","has_queued":true},
				{"task_id":"c071cf5f-5ed6-4884-8c70-155b6f05f755","has_running":true}
			]`,
	})
	if err != nil {
		t.Fatalf("ListWorkflowTaskStatusProjectionByTasks: %v", err)
	}
	if len(rows) != 11 {
		t.Fatalf("status projection rows = %d, want 11: %+v", len(rows), rows)
	}
	if rows[0].TaskRecord.ID != idfixture.TaskID("running") || rows[0].PendingCount != 0 ||
		rows[1].PendingCount != 2 || rows[2].PendingCount != 1 {
		t.Fatalf("unexpected projection order or approval counts: %+v", rows[:3])
	}
	byTask := make(map[string]ListWorkflowTaskStatusProjectionByTasksRow, len(rows))
	for _, row := range rows {
		byTask[row.TaskRecord.ID.String()] = row
	}
	for taskID, want := range map[string]struct {
		kind      string
		attention string
	}{
		"done":             {kind: "done", attention: "[]"},
		"question":         {kind: "waiting_question", attention: `["question"]`},
		"approval-live":    {kind: "waiting_approval", attention: `["approval"]`},
		"both-live":        {kind: "waiting_question", attention: `["approval","question"]`},
		"approval-durable": {kind: "waiting_approval", attention: `["approval"]`},
		"running":          {kind: "running", attention: "[]"},
		"queued":           {kind: "queued", attention: "[]"},
		"saved-script":     {kind: "interrupted", attention: "[]"},
		"stale-running":    {kind: "active", attention: "[]"},
		"stale-queued":     {kind: "active", attention: "[]"},
		"stale-question":   {kind: "active", attention: `[]`},
	} {
		row, ok := byTask[idfixture.TaskID(taskID).String()]
		if !ok {
			t.Fatalf("status projection omitted task %q", taskID)
		}
		if row.Kind != want.kind || row.AttentionTypesJson != want.attention {
			t.Errorf("status projection %q = kind=%q attention=%q, want %+v", taskID, row.Kind, row.AttentionTypesJson, want)
		}
	}
}
