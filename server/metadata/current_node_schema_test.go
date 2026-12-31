package metadata

import (
	"core/internal/testharness/idfixture"
	"database/sql"
	"testing"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

func TestTaskCurrentNodeSchemaRejectsSecondSerialNode(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)
	assertTaskCurrentNodeConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_UNIQUE, idfixture.TaskID("task-1"), "node-agent", nil)
}

func TestTaskCurrentNodeSchemaRejectsFanoutWhileSerialCurrentNodeExists(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)
	assertSQLiteConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_TRIGGER, `INSERT INTO task_active_fanouts (task_id) VALUES (X'7afaa346b4bf42bf9dc21e9ae8098874')`)
}

func TestTaskCurrentNodeSchemaRejectsSerialNodeWhileFanoutExists(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	insertTaskActiveFanout(t, store.db, idfixture.TaskID("task-1"))
	assertTaskCurrentNodeConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_TRIGGER, idfixture.TaskID("task-1"), "node-start", nil)
}

func TestTaskCurrentNodeSchemaRejectsParallelNodeWithoutExpectedBranch(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	insertTaskActiveFanout(t, store.db, idfixture.TaskID("task-1"))
	assertTaskCurrentNodeConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY, idfixture.TaskID("task-1"), "node-agent", currentSchemaBranch("implementation"))
}

func TestTaskCurrentNodeSchemaRejectsSecondParallelNodeInOneBranch(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	branch := currentSchemaBranch("implementation")
	insertTaskActiveFanout(t, store.db, idfixture.TaskID("task-1"))
	insertTaskActiveFanoutBranch(t, store.db, idfixture.TaskID("task-1"), *branch)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", branch)
	assertTaskCurrentNodeConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_UNIQUE, idfixture.TaskID("task-1"), "node-agent", branch)
}

func TestTaskCurrentNodeSchemaRejectsSecondSerialApprovalForOneSource(t *testing.T) {
	t.Parallel()
	store, now := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)
	insertTaskPendingApproval(t, store.db, "approval-1", idfixture.TaskID("task-1"), "node-start", nil, now)
	assertTaskPendingApprovalConstraint(t, store.db, "approval-2", idfixture.TaskID("task-1"), "node-start", nil, now)
}

func TestTaskCurrentNodeSchemaRejectsSecondParallelApprovalForOneSource(t *testing.T) {
	t.Parallel()
	store, now := newTaskCurrentSchemaFixture(t)
	branch := currentSchemaBranch("implementation")
	insertTaskActiveFanout(t, store.db, idfixture.TaskID("task-1"))
	insertTaskActiveFanoutBranch(t, store.db, idfixture.TaskID("task-1"), *branch)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", branch)
	insertTaskPendingApproval(t, store.db, "approval-1", idfixture.TaskID("task-1"), "node-start", branch, now)
	assertTaskPendingApprovalConstraint(t, store.db, "approval-2", idfixture.TaskID("task-1"), "node-start", branch, now)
}

func TestTaskCurrentNodeSchemaRejectsDeletingPendingApprovalSource(t *testing.T) {
	t.Parallel()
	store, now := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)
	insertTaskPendingApproval(t, store.db, "approval-1", idfixture.TaskID("task-1"), "node-start", nil, now)
	assertSQLiteConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_TRIGGER, `DELETE FROM task_current_nodes
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'
  AND node_id = ?
  AND transition_branch_key IS NULL`, workflowGraphSeedID(t, store.db, "node-start"))
}

func TestTaskCurrentNodeSchemaRejectsFlattenedPriorValueUpdate(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)
	assertSQLiteConstraint(
		t,
		store.db,
		sqlite3.SQLITE_CONSTRAINT_TRIGGER,
		`UPDATE task_current_nodes
SET prior_node_values_json = '{"shared":{"value":"ambiguous"}}'
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'`,
	)
}

func TestTaskPendingApprovalSchemaRejectsTransitionAtDifferentSource(t *testing.T) {
	t.Parallel()
	store, now := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)
	insertTaskPendingApproval(t, store.db, "approval-1", idfixture.TaskID("task-1"), "node-start", nil, now)
	assertSQLiteConstraint(
		t,
		store.db,
		sqlite3.SQLITE_CONSTRAINT_TRIGGER,
		`UPDATE task_pending_approvals SET transition_group_id = ? WHERE id = 'approval-1'`,
		workflowGraphSeedID(t, store.db, "group-done"),
	)
}

func TestTaskCurrentNodeSchemaAllowsSerialParallelAggregateReplacement(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", nil)

	toParallel, err := store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin serial-to-parallel transaction: %v", err)
	}
	defer func() { _ = toParallel.Rollback() }()
	if _, err := toParallel.Exec(`DELETE FROM task_current_nodes
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'
  AND transition_branch_key IS NULL`); err != nil {
		t.Fatalf("remove serial current node: %v", err)
	}
	insertTaskActiveFanout(t, toParallel, idfixture.TaskID("task-1"))
	insertTaskActiveFanoutBranch(t, toParallel, idfixture.TaskID("task-1"), "implementation")
	insertTaskCurrentNode(t, toParallel, idfixture.TaskID("task-1"), "node-agent", currentSchemaBranch("implementation"))
	if err := toParallel.Commit(); err != nil {
		t.Fatalf("commit serial-to-parallel transaction: %v", err)
	}

	toSerial, err := store.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin parallel-to-serial transaction: %v", err)
	}
	defer func() { _ = toSerial.Rollback() }()
	if _, err := toSerial.Exec(`DELETE FROM task_current_nodes
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'
  AND transition_branch_key = 'implementation'`); err != nil {
		t.Fatalf("remove parallel current node: %v", err)
	}
	if _, err := toSerial.Exec(`DELETE FROM task_active_fanouts WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'`); err != nil {
		t.Fatalf("remove active fanout: %v", err)
	}
	insertTaskCurrentNode(t, toSerial, idfixture.TaskID("task-1"), "node-start", nil)
	if err := toSerial.Commit(); err != nil {
		t.Fatalf("commit parallel-to-serial transaction: %v", err)
	}
}

func TestTaskCurrentNodeSchemaRejectsSerialUpdateWhileFanoutExists(t *testing.T) {
	t.Parallel()
	store, _ := newTaskCurrentSchemaFixture(t)
	branch := currentSchemaBranch("implementation")
	insertTaskActiveFanout(t, store.db, idfixture.TaskID("task-1"))
	insertTaskActiveFanoutBranch(t, store.db, idfixture.TaskID("task-1"), *branch)
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-1"), "node-start", branch)
	assertSQLiteConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_TRIGGER, `UPDATE task_current_nodes
SET transition_branch_key = NULL
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'
  AND node_id = ?
  AND transition_branch_key = 'implementation'`, workflowGraphSeedID(t, store.db, "node-start"))
}

func TestTaskCurrentNodeSchemaRejectsNodeOutsideTaskWorkflow(t *testing.T) {
	t.Parallel()
	store, _, binding := newMetadataTestStore(t)
	now := time.Now().UTC().UnixMilli()
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	seedWorkflowGraphForProject(t, store.db, binding.ProjectID, now, "2")
	seedWorkflowTask(t, store, binding.ProjectID, "BLD-1")
	assertTaskCurrentNodeConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_TRIGGER, idfixture.TaskID("task-1"), "node-start-2", nil)
}

func TestTaskCurrentNodeSchemaRejectsFanoutUpdateIntoSerialTask(t *testing.T) {
	t.Parallel()
	store, _, binding := newMetadataTestStore(t)
	now := time.Now().UTC().UnixMilli()
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	seedWorkflowGraphForProject(t, store.db, binding.ProjectID, now, "2")
	seedWorkflowTask(t, store, binding.ProjectID, "BLD-1")
	seedWorkflowTaskWithID(t, store, "task-2", "link-2", 2, "BLD-2", "placement-start-2", "node-start-2")

	insertTaskActiveFanout(t, store.db, idfixture.TaskID("task-1"))
	insertTaskCurrentNode(t, store.db, idfixture.TaskID("task-2"), "node-start-2", nil)
	assertSQLiteConstraint(t, store.db, sqlite3.SQLITE_CONSTRAINT_TRIGGER, `UPDATE task_active_fanouts
SET task_id = X'78686d2704d446908bb73f4941aa661a'
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'`)
}

func TestTaskCurrentNodeSchemaUsesNaturalReferencesAndLeanFanoutStorage(t *testing.T) {
	t.Parallel()
	store := openInMemoryMetadataTestStore(t, t.TempDir())

	for _, table := range []string{
		"task_current_nodes",
		"task_active_fanouts",
		"task_active_fanout_branches",
	} {
		if columnExists(t, store.db, table, "id") {
			t.Fatalf("%s.id should not exist; the relation has a natural identity", table)
		}
	}
	assertExactTableColumns(t, store.db, "task_active_fanouts", map[string]struct{}{
		"task_id": {},
	})
	assertExactTableColumns(t, store.db, "task_active_fanout_branches", map[string]struct{}{
		"task_id":               {},
		"transition_branch_key": {},
		"arrival_state":         {},
		"arrival_values_json":   {},
	})
}

type currentNodeSchemaSQLExecutor interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

const insertTaskCurrentNodeSQL = `INSERT INTO task_current_nodes (
    task_id,
    node_id,
    transition_branch_key,
    current_input_values_json,
    prior_node_values_json
) VALUES (?, ?, ?, '{}', '{"transition_parameters":{}}')`

const insertTaskPendingApprovalSQL = `INSERT INTO task_pending_approvals (
    id,
    source_task_id,
    source_node_id,
    source_transition_branch_key,
    transition_group_id,
    materialized_values_json,
    created_at_unix_ms
) VALUES (?, ?, ?, ?, (SELECT id FROM workflow_transition_groups WHERE source_node_id = ? LIMIT 1), '{}', ?)`

func newTaskCurrentSchemaFixture(t *testing.T) (*Store, int64) {
	t.Helper()
	store, _, binding := newMetadataTestStore(t)
	now := time.Now().UTC().UnixMilli()
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	seedWorkflowTask(t, store, binding.ProjectID, "BLD-1")
	return store, now
}

func currentSchemaBranch(value string) *string {
	return &value
}

func insertTaskCurrentNode(t *testing.T, executor currentNodeSchemaSQLExecutor, taskID any, nodeID string, branch *string) {
	t.Helper()
	if _, err := executor.Exec(insertTaskCurrentNodeSQL, taskCurrentNodeArgs(t, executor, taskID, nodeID, branch)...); err != nil {
		t.Fatalf("insert current node %s/%s: %v", taskID, nodeID, err)
	}
}

func assertTaskCurrentNodeConstraint(t *testing.T, db *sql.DB, wantCode int, taskID any, nodeID string, branch *string) {
	t.Helper()
	assertSQLiteConstraint(t, db, wantCode, insertTaskCurrentNodeSQL, taskCurrentNodeArgs(t, db, taskID, nodeID, branch)...)
}

func taskCurrentNodeArgs(t *testing.T, db workflowGraphSeedQueryer, taskID any, nodeID string, branch *string) []any {
	t.Helper()
	return []any{taskID, workflowGraphSeedID(t, db, nodeID), nullableCurrentNodeSchemaBranch(branch)}
}

func insertTaskActiveFanout(t *testing.T, executor currentNodeSchemaSQLExecutor, taskID any) {
	t.Helper()
	if _, err := executor.Exec(`INSERT INTO task_active_fanouts (task_id) VALUES (?)`, taskID); err != nil {
		t.Fatalf("insert active fanout for %s: %v", taskID, err)
	}
}

func insertTaskActiveFanoutBranch(t *testing.T, executor currentNodeSchemaSQLExecutor, taskID any, branch string) {
	t.Helper()
	if _, err := executor.Exec(`INSERT INTO task_active_fanout_branches (
    task_id,
    transition_branch_key,
    arrival_state
) VALUES (?, ?, 'pending')`, taskID, branch); err != nil {
		t.Fatalf("insert active fanout branch %s/%s: %v", taskID, branch, err)
	}
}

func insertTaskPendingApproval(t *testing.T, executor currentNodeSchemaSQLExecutor, approvalID string, taskID any, nodeID string, branch *string, now int64) {
	t.Helper()
	if _, err := executor.Exec(insertTaskPendingApprovalSQL, taskPendingApprovalArgs(t, executor, approvalID, taskID, nodeID, branch, now)...); err != nil {
		t.Fatalf("insert pending approval %s: %v", approvalID, err)
	}
}

func assertTaskPendingApprovalConstraint(t *testing.T, db *sql.DB, approvalID string, taskID any, nodeID string, branch *string, now int64) {
	t.Helper()
	assertSQLiteConstraint(t, db, sqlite3.SQLITE_CONSTRAINT_UNIQUE, insertTaskPendingApprovalSQL, taskPendingApprovalArgs(t, db, approvalID, taskID, nodeID, branch, now)...)
}

func taskPendingApprovalArgs(t *testing.T, db workflowGraphSeedQueryer, approvalID string, taskID any, nodeID string, branch *string, now int64) []any {
	t.Helper()
	node := workflowGraphSeedID(t, db, nodeID)
	return []any{approvalID, taskID, node, nullableCurrentNodeSchemaBranch(branch), node, now}
}

func nullableCurrentNodeSchemaBranch(branch *string) any {
	if branch != nil {
		return *branch
	}
	return nil
}
