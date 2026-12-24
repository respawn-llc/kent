package metadata

import (
	"bytes"
	"reflect"
	"testing"
)

func TestWorkflowNodeKeyMigrationTrimsSavedKeysAndContextSources(t *testing.T) {
	db, err := openDatabaseAtVersionForTest(t, 111)
	if err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms) VALUES ('node-key-project', 'Project', 1000, 1000)`)
	seedWorkflowGraph(t, db, "node-key-project", 1000)
	nodeID := workflowGraphSeedID(t, db, "node-agent")
	edgeID := workflowGraphSeedID(t, db, "edge-done-1")
	padded := "\u00a0agent\t"
	execSeed(t, db, "padded Node key", `UPDATE workflow_nodes SET node_key = ? WHERE id = ?`, padded, nodeID)
	execSeed(t, db, "padded Context Source", `
UPDATE workflow_edges
SET context_source_kind = 'selected_node', context_source_node_key = ?
WHERE id = ?`, padded, edgeID)
	var beforeID []byte
	if err := db.QueryRow(`SELECT id FROM workflow_nodes WHERE id = ?`, nodeID).Scan(&beforeID); err != nil {
		t.Fatal(err)
	}

	provider, err := newMetadataMigrationProvider(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(t.Context(), 112); err != nil {
		t.Fatalf("normalize saved Node keys: %v", err)
	}

	var nodeKey, contextSource string
	if err := db.QueryRow(`SELECT node_key FROM workflow_nodes WHERE id = ?`, nodeID).Scan(&nodeKey); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT context_source_node_key FROM workflow_edges WHERE id = ?`, edgeID).Scan(&contextSource); err != nil {
		t.Fatal(err)
	}
	if nodeKey != "agent" || contextSource != "agent" {
		t.Fatalf("normalized Node key and Context Source = %q, %q; want agent, agent", nodeKey, contextSource)
	}
	var afterID []byte
	if err := db.QueryRow(`SELECT id FROM workflow_nodes WHERE id = ?`, nodeID).Scan(&afterID); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeID, afterID) {
		t.Fatalf("Node identity changed: %x -> %x", beforeID, afterID)
	}
	if violations := optionalNodeLabelMigrationRows(t, db, `PRAGMA foreign_key_check`); len(violations) != 0 {
		t.Fatalf("foreign-key violations: %v", violations)
	}
}

func TestWorkflowNodeKeyMigrationRejectsCollisionsWithoutChangingData(t *testing.T) {
	db, err := openDatabaseAtVersionForTest(t, 111)
	if err != nil {
		t.Fatal(err)
	}
	execSeed(t, db, "project", `INSERT INTO projects (id, display_name, created_at_unix_ms, updated_at_unix_ms) VALUES ('node-key-collision-project', 'Project', 1000, 1000)`)
	seedWorkflowGraph(t, db, "node-key-collision-project", 1000)
	execSeed(t, db, "padded duplicate Node key", `
UPDATE workflow_nodes
SET node_key = ' done '
WHERE id = ?`, workflowGraphSeedID(t, db, "node-agent"))
	before := optionalNodeLabelMigrationRows(t, db, `SELECT id, workflow_id, node_key FROM workflow_nodes ORDER BY rowid`)

	if err := runMigrations(db); err == nil {
		t.Fatal("Node key normalization collision migrated successfully")
	}
	if after := optionalNodeLabelMigrationRows(t, db, `SELECT id, workflow_id, node_key FROM workflow_nodes ORDER BY rowid`); !reflect.DeepEqual(before, after) {
		t.Fatalf("failed migration changed Node keys: %v -> %v", before, after)
	}
	var version int64
	if err := db.QueryRow(`SELECT max(version_id) FROM goose_db_version WHERE is_applied = 1`).Scan(&version); err != nil || version != 111 {
		t.Fatalf("failed migration changed the applied version: %d, %v", version, err)
	}
}
