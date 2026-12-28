-- +goose Up
CREATE INDEX workflow_sources_candidate_idx ON workflow_sources(workspace_id, path COLLATE kent_path_candidate_v1);
CREATE INDEX workspaces_root_candidate_idx ON workspaces(canonical_root_path COLLATE kent_path_candidate_v1);
