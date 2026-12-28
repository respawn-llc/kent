-- +goose Up
CREATE TABLE task_worktree_setup_successes (
    worktree_id TEXT PRIMARY KEY NOT NULL REFERENCES worktrees(id) ON DELETE CASCADE
);
