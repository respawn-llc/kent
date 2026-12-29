-- +goose Up
CREATE TABLE workflow_sources (
    workflow_id BLOB PRIMARY KEY REFERENCES workflows(id) ON DELETE CASCADE,
    workspace_id TEXT REFERENCES workspaces(id),
    path TEXT NOT NULL CHECK (length(path) > 0),
    applied_hash BLOB NOT NULL CHECK (typeof(applied_hash) = 'blob' AND length(applied_hash) = 32)
) WITHOUT ROWID;
CREATE INDEX workflow_sources_location_idx ON workflow_sources(workspace_id, path);
CREATE INDEX workspaces_root_idx ON workspaces(canonical_root_path);
