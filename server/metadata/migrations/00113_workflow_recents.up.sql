-- +goose Up
CREATE TABLE workflow_recents (
    path TEXT PRIMARY KEY CHECK (length(path) > 0),
    name TEXT CHECK (name IS NULL OR length(name) > 0),
    opened_order INTEGER NOT NULL UNIQUE
) WITHOUT ROWID;
