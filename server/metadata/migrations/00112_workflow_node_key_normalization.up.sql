-- +goose Up

-- The Workflow-scoped Node-key unique constraint aborts this migration if trimming creates a collision.
UPDATE workflow_nodes
SET node_key = kent_migration_workflow_key_canonical_v1(node_key)
WHERE node_key != kent_migration_workflow_key_canonical_v1(node_key);

UPDATE workflow_edges
SET context_source_node_key = kent_migration_workflow_key_canonical_v1(context_source_node_key)
WHERE context_source_kind = 'selected_node'
  AND context_source_node_key != kent_migration_workflow_key_canonical_v1(context_source_node_key);
