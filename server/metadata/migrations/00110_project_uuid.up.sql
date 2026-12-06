-- +goose Up

PRAGMA defer_foreign_keys = ON;

-- These two guards span both sides of the rewrite. The other guards
-- can stay enabled by updating the owning records in dependency order.
DROP TRIGGER projects_primary_workspace_update;
DROP TRIGGER workspaces_session_project_update;

UPDATE project_workflow_links SET project_id = substr(project_id, 9)
WHERE length(project_id) = 44 AND substr(project_id, 1, 8) = 'project-';

UPDATE project_labels SET project_id = substr(project_id, 9)
WHERE length(project_id) = 44 AND substr(project_id, 1, 8) = 'project-';

UPDATE projects SET id = substr(id, 9)
WHERE length(id) = 44 AND substr(id, 1, 8) = 'project-';

UPDATE workspaces SET project_id = substr(project_id, 9)
WHERE length(project_id) = 44 AND substr(project_id, 1, 8) = 'project-';

UPDATE sessions SET project_id = substr(project_id, 9)
WHERE length(project_id) = 44 AND substr(project_id, 1, 8) = 'project-';

-- +goose StatementBegin
CREATE TRIGGER projects_primary_workspace_update
BEFORE UPDATE OF id, primary_workspace_id ON projects
FOR EACH ROW
WHEN NEW.primary_workspace_id != ''
 AND NOT EXISTS (
    SELECT 1
    FROM workspaces w
    WHERE w.id = NEW.primary_workspace_id
      AND w.project_id = NEW.id
 )
BEGIN
    SELECT RAISE(ABORT, 'primary workspace must belong to project');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER workspaces_session_project_update
BEFORE UPDATE OF id, project_id ON workspaces
FOR EACH ROW
WHEN EXISTS (
    SELECT 1
    FROM sessions s
    WHERE s.workspace_id = OLD.id
      AND (
          OLD.id != NEW.id
          OR s.project_id != NEW.project_id
      )
)
BEGIN
    SELECT RAISE(ABORT, 'session workspace must belong to project');
END;
-- +goose StatementEnd
