-- +goose Up
DROP INDEX workflow_sources_location_idx;
CREATE INDEX workflow_sources_location_idx ON workflow_sources(workspace_id, path COLLATE kent_workflow_path_v1);
CREATE INDEX workspaces_workflow_root_idx ON workspaces(canonical_root_path COLLATE kent_workflow_path_v1);
