package sqlitegen

import "testing"

func TestListWorkflowTaskStatusProjectionByTasksUsesLiveQuestionAndApprovalPrecedence(t *testing.T) {
	db := openSQLiteFixture(t)
	t.Cleanup(func() { _ = db.Close() })
	createCurrentNodeStatusFixture(t, db)
	if _, err := db.Exec(`
CREATE TABLE workflow_task_status_records (
	task_id TEXT PRIMARY KEY,
	is_done INTEGER NOT NULL,
	kind TEXT NOT NULL,
	primary_status_rank INTEGER NOT NULL,
	node_ids_json TEXT NOT NULL,
	attention_types_json TEXT NOT NULL
);
INSERT INTO workflow_task_status_records
	(task_id, is_done, kind, primary_status_rank, node_ids_json, attention_types_json)
VALUES
	('done', 1, 'running', 5, '[]', '[]'),
	('question', 0, 'active', 8, '[]', '[]'),
	('approval-live', 0, 'active', 8, '[]', '[]'),
	('both-live', 0, 'active', 8, '[]', '[]'),
	('approval-durable', 0, 'waiting_approval', 3, '[]', '["approval"]'),
	('running', 0, 'active', 8, '[]', '[]'),
	('queued', 0, 'active', 8, '[]', '[]'),
	('stale-running', 0, 'running', 5, '[]', '[]'),
	('stale-queued', 0, 'queued', 6, '[]', '[]'),
	('stale-question', 0, 'waiting_question', 2, '[]', '["question"]'),
	('saved-script', 0, 'active', 8, '[]', '[]');
INSERT INTO workflow_nodes (id, kind) VALUES ('agent', 'agent'), ('script', 'script');
INSERT INTO task_current_nodes (task_id, node_id, scheduling_state)
SELECT task_id, 'agent', 'admitted'
FROM workflow_task_status_records
WHERE task_id IN ('done', 'question', 'approval-live', 'both-live', 'approval-durable', 'running', 'queued');
INSERT INTO task_current_nodes (task_id, node_id, scheduling_state)
VALUES ('saved-script', 'script', 'admitted');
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
CREATE TABLE task_pending_approvals (id TEXT PRIMARY KEY, source_task_id TEXT NOT NULL);
INSERT INTO task_pending_approvals VALUES
	('first', 'approval-durable'), ('second', 'approval-durable'),
	(char(9, 8195), 'approval-live'), ('unrelated', 'other');
`); err != nil {
		t.Fatalf("create status projection fixture: %v", err)
	}

	rows, err := New(db).ListWorkflowTaskStatusProjectionByTasks(t.Context(), ListWorkflowTaskStatusProjectionByTasksParams{
		TaskIdsJson: `["running","approval-durable","approval-live","both-live","done","queued","question","saved-script","stale-question","stale-queued","stale-running"]`,
		LiveTaskStatesJson: `[
				{"task_id":"approval-durable","has_running":true},
				{"task_id":"approval-live","has_waiting_approval":true},
				{"task_id":"both-live","has_waiting_approval":true,"waiting_question":true},
				{"task_id":"done","has_waiting_approval":true,"waiting_question":true},
				{"task_id":"question","waiting_question":true},
				{"task_id":"queued","has_queued":true},
				{"task_id":"running","has_running":true}
			]`,
	})
	if err != nil {
		t.Fatalf("ListWorkflowTaskStatusProjectionByTasks: %v", err)
	}
	if len(rows) != 11 {
		t.Fatalf("status projection rows = %d, want 11: %+v", len(rows), rows)
	}
	if rows[0].TaskRecord.ID != "running" || rows[0].PendingCount != 0 ||
		rows[1].PendingCount != 2 || rows[1].ValidCount != 2 ||
		rows[2].PendingCount != 1 || rows[2].ValidCount != 0 {
		t.Fatalf("unexpected projection order or approval counts: %+v", rows[:3])
	}
	byTask := make(map[string]ListWorkflowTaskStatusProjectionByTasksRow, len(rows))
	for _, row := range rows {
		byTask[row.TaskRecord.ID] = row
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
		row, ok := byTask[taskID]
		if !ok {
			t.Fatalf("status projection omitted task %q", taskID)
		}
		if row.Kind != want.kind || row.AttentionTypesJson != want.attention {
			t.Errorf("status projection %q = kind=%q attention=%q, want %+v", taskID, row.Kind, row.AttentionTypesJson, want)
		}
	}
}
