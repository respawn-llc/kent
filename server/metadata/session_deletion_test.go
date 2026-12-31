package metadata

import (
	"core/internal/testharness/idfixture"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/sessionstore"
	"core/shared/runtimeids"
)

func TestDeleteSessionUsesCurrentRetentionAuthorityAndPreservesHistory(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*testing.T, *sessionDeletionFixture)
		outcome sessionDeletionExpectedOutcome
		verify  func(*testing.T, *sessionDeletionFixture)
	}{
		{
			name: "serial Current Node",
			setup: func(t *testing.T, fixture *sessionDeletionFixture) {
				insertTaskCurrentNode(t, fixture.store.db, idfixture.TaskID("task-1"), "node-agent", nil)
				fixture.bindCurrentNodeSession(t, nil)
			},
			outcome: sessionDeletionBlocked,
		},
		{
			name: "branch Current Node",
			setup: func(t *testing.T, fixture *sessionDeletionFixture) {
				insertTaskActiveFanout(t, fixture.store.db, idfixture.TaskID("task-1"))
				insertTaskActiveFanoutBranch(t, fixture.store.db, idfixture.TaskID("task-1"), "implementation")
				branch := currentSchemaBranch("implementation")
				insertTaskCurrentNode(t, fixture.store.db, idfixture.TaskID("task-1"), "node-agent", branch)
				fixture.bindCurrentNodeSession(t, branch)
			},
			outcome: sessionDeletionBlocked,
		},
		{name: "pending Approval source", setup: func(t *testing.T, fixture *sessionDeletionFixture) {
			fixture.insertPendingApproval(t, sql.NullString{String: fixture.targetSessionID, Valid: true})
		}, outcome: sessionDeletionBlocked},
		{
			name: "dormant association",
			setup: func(t *testing.T, fixture *sessionDeletionFixture) {
				insertTaskCurrentNode(t, fixture.store.db, idfixture.TaskID("task-1"), "node-start", nil)
				fixture.bindSessionToTask(t, fixture.targetSessionID)
				fixture.insertAssociation(t, fixture.targetSessionID, "node-agent", fixture.now)
			},
			verify: func(t *testing.T, fixture *sessionDeletionFixture) {
				_, err := fixture.store.queries.GetLatestSerialTaskSessionAssociationForNode(
					t.Context(),
					sqlitegen.GetLatestSerialTaskSessionAssociationForNodeParams{
						TaskID: new(idfixture.TaskID("task-1")),
						NodeID: workflowGraphSeedID(t, fixture.store.db, "node-agent").([]byte),
					},
				)
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("latest association after deletion = %v, want no match", err)
				}
			},
			outcome: sessionDeletionSucceeded,
		},
		{
			name: "terminal Task and historical provenance",
			setup: func(t *testing.T, fixture *sessionDeletionFixture) {
				insertTaskCurrentNode(t, fixture.store.db, idfixture.TaskID("task-1"), "node-done", nil)
				fixture.bindCurrentNodeSession(t, nil)
				fixture.bindSessionToTask(t, fixture.targetSessionID)
				fixture.bindSessionToTask(t, fixture.survivingSessionID)
				fixture.insertAssociation(t, fixture.targetSessionID, "node-agent", fixture.now)
				fixture.insertAssociation(t, fixture.survivingSessionID, "node-agent", fixture.now+1)
				execSeed(t, fixture.store.db, "Session prompt history", `INSERT INTO session_prompt_history_entries (
    session_id, text, created_at_unix_ms
) VALUES (?, 'prompt', ?)`, fixture.targetSessionID, fixture.now)
				execSeed(t, fixture.store.db, "surviving Session lineage", `UPDATE sessions
SET previous_session_id = ?, parent_agent_session_id = ?
WHERE id = ?`, fixture.targetSessionID, fixture.targetSessionID, fixture.survivingSessionID)
				execSeed(t, fixture.store.db, "Worktree origin", `INSERT INTO worktrees (
    id, workspace_id, canonical_root_path, managed, created_branch,
    origin_session_id, git_metadata_json, created_at_unix_ms, updated_at_unix_ms
) VALUES ('worktree-1', ?, ?, 1, 1, ?, '{}', ?, ?)`,
					fixture.workspaceID,
					filepath.Join(t.TempDir(), "worktree"),
					fixture.targetSessionID,
					fixture.now,
					fixture.now,
				)
			},
			verify: func(t *testing.T, fixture *sessionDeletionFixture) {
				var currentSession sql.NullString
				if err := fixture.store.db.QueryRow(`SELECT session_id
FROM task_current_nodes
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'`).Scan(&currentSession); err != nil {
					t.Fatalf("read surviving Current Node: %v", err)
				}
				if currentSession.Valid {
					t.Fatalf("terminal Current Node Session = %v, want null", currentSession)
				}
				assertMetadataRowCount(t, fixture.store.db, "tasks", "id", idfixture.TaskID("task-1"), 1)
				assertMetadataRowCount(t, fixture.store.db, "session_prompt_history_entries", "session_id", fixture.targetSessionID, 0)
				assertMetadataRowCount(t, fixture.store.db, "session_workflow_node_associations", "session_id", fixture.targetSessionID, 0)
				assertMetadataRowCount(t, fixture.store.db, "session_workflow_node_associations", "session_id", fixture.survivingSessionID, 1)

				var previousSessionID, parentAgentSessionID, originSessionID string
				if err := fixture.store.db.QueryRow(`SELECT previous_session_id, parent_agent_session_id
FROM sessions
WHERE id = ?`, fixture.survivingSessionID).Scan(&previousSessionID, &parentAgentSessionID); err != nil {
					t.Fatalf("read surviving lineage: %v", err)
				}
				if err := fixture.store.db.QueryRow(`SELECT origin_session_id
FROM worktrees
WHERE id = 'worktree-1'`).Scan(&originSessionID); err != nil {
					t.Fatalf("read surviving Worktree origin: %v", err)
				}
				if previousSessionID != fixture.targetSessionID ||
					parentAgentSessionID != fixture.targetSessionID ||
					originSessionID != fixture.targetSessionID {
					t.Fatalf(
						"surviving provenance = %q/%q/%q, want %q",
						previousSessionID,
						parentAgentSessionID,
						originSessionID,
						fixture.targetSessionID,
					)
				}
			},
			outcome: sessionDeletionSucceeded,
		},
		{
			name: "missing Session",
			setup: func(t *testing.T, fixture *sessionDeletionFixture) {
				fixture.targetSessionID = runtimeids.NewSessionID().String()
			},
			outcome: sessionDeletionMissing,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSessionDeletionFixture(t)
			test.setup(t, fixture)

			err := fixture.store.DeleteSession(t.Context(), fixture.targetSessionID)
			switch test.outcome {
			case sessionDeletionMissing:
				if !errors.Is(err, session.ErrSessionNotFound) {
					t.Fatalf("DeleteSession error = %v, want Session not found", err)
				}
				return
			case sessionDeletionBlocked:
				var inUse *SessionInUseError
				if !errors.As(err, &inUse) || inUse.SessionID != fixture.targetSessionID {
					t.Fatalf("DeleteSession error = %v, want SessionInUseError for %q", err, fixture.targetSessionID)
				}
				assertMetadataRowCount(t, fixture.store.db, "sessions", "id", fixture.targetSessionID, 1)
				return
			case sessionDeletionSucceeded:
			default:
				t.Fatalf("unsupported expected Session deletion outcome %d", test.outcome)
			}
			if err != nil {
				t.Fatalf("DeleteSession: %v", err)
			}
			assertMetadataRowCount(t, fixture.store.db, "sessions", "id", fixture.targetSessionID, 0)
			if test.verify != nil {
				test.verify(t, fixture)
			}
		})
	}
}

type sessionDeletionExpectedOutcome uint8

const (
	sessionDeletionSucceeded sessionDeletionExpectedOutcome = iota + 1
	sessionDeletionBlocked
	sessionDeletionMissing
)

type sessionDeletionFixture struct {
	store              *Store
	workspaceID        string
	targetSessionID    string
	survivingSessionID string
	now                int64
}

func newSessionDeletionFixture(t *testing.T) *sessionDeletionFixture {
	t.Helper()
	store, _, binding := newMetadataTestStore(t)
	now := time.Now().UTC().UnixMilli()
	seedWorkflowGraph(t, store.db, binding.ProjectID, now)
	seedWorkflowTask(t, store, binding.ProjectID, "BLD-1")
	targetSessionID := runtimeids.NewSessionID().String()
	survivingSessionID := runtimeids.NewSessionID().String()
	insertSessionDeletionRecord(t, store, binding, targetSessionID, now)
	insertSessionDeletionRecord(t, store, binding, survivingSessionID, now+1)
	return &sessionDeletionFixture{
		store:              store,
		workspaceID:        binding.WorkspaceID,
		targetSessionID:    targetSessionID,
		survivingSessionID: survivingSessionID,
		now:                now,
	}
}

func insertSessionDeletionRecord(t *testing.T, store *Store, binding Binding, sessionID string, now int64) {
	t.Helper()
	execSeed(t, store.db, "Session", `INSERT INTO sessions (
    id, project_id, workspace_id, artifact_relpath, created_at_unix_ms, updated_at_unix_ms, metadata_json
) VALUES (?, ?, ?, ?, ?, ?, '{}')`,
		sessionID,
		binding.ProjectID,
		binding.WorkspaceID,
		filepath.ToSlash(filepath.Join("projects", binding.ProjectID, "sessions", sessionID)),
		now,
		now,
	)
}

func (fixture *sessionDeletionFixture) bindCurrentNodeSession(t *testing.T, branch *string) {
	t.Helper()
	_, err := fixture.store.db.Exec(`UPDATE task_current_nodes
SET session_id = ?
WHERE task_id = X'7afaa346b4bf42bf9dc21e9ae8098874'
  AND (
      (transition_branch_key IS NULL AND ? IS NULL)
      OR transition_branch_key = ?
  )`,
		fixture.targetSessionID,
		nullableCurrentNodeSchemaBranch(branch),
		nullableCurrentNodeSchemaBranch(branch),
	)
	if err != nil {
		t.Fatalf("bind Current Node Session: %v", err)
	}
}

func (fixture *sessionDeletionFixture) bindSessionToTask(t *testing.T, sessionID string) {
	t.Helper()
	if _, err := fixture.store.db.Exec(`UPDATE sessions SET task_id = X'7afaa346b4bf42bf9dc21e9ae8098874' WHERE id = ?`, sessionID); err != nil {
		t.Fatalf("bind Session %s to Task: %v", sessionID, err)
	}
}

func (fixture *sessionDeletionFixture) insertAssociation(t *testing.T, sessionID, nodeID string, associatedAt int64) {
	t.Helper()
	execSeed(t, fixture.store.db, "Session association", `INSERT INTO session_workflow_node_associations (
    session_id, node_id, transition_branch_key, associated_at_unix_ms
) VALUES (?, ?, NULL, ?)`, sessionID, workflowGraphSeedID(t, fixture.store.db, nodeID), associatedAt)
}

func (fixture *sessionDeletionFixture) insertPendingApproval(
	t *testing.T,
	sourceSessionID sql.NullString,
) {
	t.Helper()
	insertTaskCurrentNode(t, fixture.store.db, idfixture.TaskID("task-1"), "node-agent", nil)
	execSeed(t, fixture.store.db, "pending Approval", `INSERT INTO task_pending_approvals (
    id, source_task_id, source_node_id, source_transition_branch_key, source_session_id,
    transition_group_id, materialized_values_json, created_at_unix_ms
) VALUES ('approval-1', X'7afaa346b4bf42bf9dc21e9ae8098874', ?, NULL, ?, ?, '{}', ?)`,
		workflowGraphSeedID(t, fixture.store.db, "node-agent"),
		sourceSessionID,
		workflowGraphSeedID(t, fixture.store.db, "group-done"),
		fixture.now,
	)
}

func assertMetadataRowCount(t *testing.T, db *sql.DB, table, column string, value any, want int) {
	t.Helper()
	query := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s = ?", table, column)
	var got int
	if err := db.QueryRow(query, value).Scan(&got); err != nil {
		t.Fatalf("count %s rows: %v", table, err)
	}
	if got != want {
		t.Fatalf("%s rows for %q = %d, want %d", table, value, got, want)
	}
}
