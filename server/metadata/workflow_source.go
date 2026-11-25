package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"core/server/metadata/sqlitegen"
	"core/shared/runtimeids"
)

type WorkflowLocation struct {
	WorkspaceID *string
	Path        string
}
type WorkflowSourceResolution struct {
	Applied        *sqlitegen.Workflow
	Location       WorkflowLocation
	ValidationRoot *string
	AppliedHash    []byte
}
type WorkflowSourceConflict struct {
	ID   runtimeids.WorkflowID
	Path string
}

// PreserveWorkflowPaths runs in the detach/delete transaction before its
// Workspace rows disappear. The stored spelling is sufficient even offline.
func PreserveWorkflowPaths(ctx context.Context, q *sqlitegen.Queries, projectID string, workspace *string) error {
	var scope sql.NullString
	if workspace != nil {
		scope = sql.NullString{String: *workspace, Valid: true}
	}
	rows, err := q.AnchoredWorkflowPaths(ctx, sqlitegen.AnchoredWorkflowPathsParams{ProjectID: projectID, WorkspaceID: scope})
	if err != nil {
		return err
	}
	for _, s := range rows {
		if err := q.SetWorkflowAbsoluteSource(ctx, sqlitegen.SetWorkflowAbsoluteSourceParams{WorkflowID: s.WorkflowID, Path: filepath.Join(s.CanonicalRootPath, s.Path)}); err != nil {
			return err
		}
	}
	return nil
}

func (e WorkflowSourceConflict) Error() string {
	return fmt.Sprintf("workflow %s and file %q do not identify a single shared source", e.ID, e.Path)
}

func (s *Store) ResolveWorkflowSource(ctx context.Context, id runtimeids.WorkflowID, resolvedPath string, selectedWorkspace *string) (WorkflowSourceResolution, error) {
	return ResolveWorkflowSource(ctx, s.queries, id, resolvedPath, selectedWorkspace)
}

// ResolveWorkflowSource accepts the already resolved physical path, allowing
// publication to repeat both ownership checks without touching the filesystem.
func ResolveWorkflowSource(ctx context.Context, q *sqlitegen.Queries, id runtimeids.WorkflowID, path string, selectedWorkspace *string) (result WorkflowSourceResolution, err error) {
	roots, err := ancestorPaths(path)
	if err != nil {
		return result, err
	}
	type suffix struct {
		Root string `json:"root"`
		Path string `json:"path"`
	}
	locations := make([]suffix, 0, len(roots))
	for _, root := range roots {
		p, err := filepath.Rel(root, path)
		if err != nil {
			return result, err
		}
		locations = append(locations, suffix{root, p})
	}
	encoded, err := json.Marshal(locations)
	if err != nil {
		return result, err
	}
	matches, err := q.WorkflowSourcesAtPath(ctx, sqlitegen.WorkflowSourcesAtPathParams{Path: path, LocationsJson: string(encoded)})
	if err != nil {
		return result, err
	}
	if len(matches) > 1 || len(matches) == 1 && matches[0].WorkflowID != id {
		return result, WorkflowSourceConflict{id, path}
	}
	if len(matches) == 0 {
		_, err := q.GetWorkflowSource(ctx, id)
		switch {
		case err == nil:
			return result, WorkflowSourceConflict{id, path}
		case !errors.Is(err, sql.ErrNoRows):
			return result, err
		}
	}
	var anchor *sqlitegen.Workspace
	if selectedWorkspace != nil {
		w, err := q.GetWorkspaceByID(ctx, *selectedWorkspace)
		if err != nil {
			return result, err
		}
		result.ValidationRoot = &w.CanonicalRootPath
		if len(matches) == 0 {
			anchor, err = containingProjectWorkspace(ctx, q, w.ProjectID, roots)
			if err != nil {
				return result, err
			}
		}
	} else {
		raw, err := json.Marshal(roots)
		if err != nil {
			return result, err
		}
		ws, err := q.NearestWorkflowWorkspaces(ctx, string(raw))
		if err != nil {
			return result, err
		}
		if len(ws) > 0 {
			result.ValidationRoot = &ws[0].CanonicalRootPath
		}
		if len(ws) == 1 {
			anchor = &ws[0]
		}
	}
	result.Location.Path = path
	record, e := q.GetWorkflow(ctx, id)
	if e == nil {
		result.Applied = &record
	} else if !errors.Is(e, sql.ErrNoRows) {
		return result, e
	}
	if len(matches) == 1 {
		m := matches[0]
		result.Location.Path = m.Path
		result.AppliedHash = m.AppliedHash
		if m.WorkspaceID.Valid {
			result.Location.WorkspaceID = &m.WorkspaceID.String
		}
	} else if anchor != nil {
		result.Location.WorkspaceID = &anchor.ID
		result.Location.Path, err = filepath.Rel(anchor.CanonicalRootPath, path)
	}
	return result, err
}
