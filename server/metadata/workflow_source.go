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
	Relocated      bool
}
type SourceConflictReason string

const (
	SourceUUIDChanged     SourceConflictReason = "changed_uuid"
	SourceUUIDAtOtherPath SourceConflictReason = "uuid_at_other_path"
	SourceMultipleClaims  SourceConflictReason = "multiple_claims"
)

type WorkflowSourceConflict struct {
	Reason    SourceConflictReason
	Claims    []runtimeids.WorkflowID
	KnownPath *string
	ID        runtimeids.WorkflowID
	Path      string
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
	return ResolveWorkflowSource(ctx, s.queries, id, resolvedPath, selectedWorkspace, PrepareWorkflowSource)
}

type WorkflowSourcePhase uint8

const (
	PrepareWorkflowSource WorkflowSourcePhase = iota
	PublishWorkflowSource
	LocateWorkflowSource
)

// ResolveWorkflowSource accepts the already resolved physical path, allowing
// publication to repeat both ownership checks without touching the filesystem.
func ResolveWorkflowSource(ctx context.Context, q *sqlitegen.Queries, id runtimeids.WorkflowID, path string, selectedWorkspace *string, phase WorkflowSourcePhase) (result WorkflowSourceResolution, err error) {
	roots, err := ancestorPaths(path)
	if err != nil {
		return result, err
	}
	matches, err := workflowSourcesAtPath(ctx, q, path, roots)
	if err != nil {
		return result, err
	}
	if len(matches) > 1 || len(matches) == 1 && matches[0].WorkflowID != id {
		conflict := WorkflowSourceConflict{ID: id, Path: path, Reason: SourceUUIDChanged}
		if len(matches) > 1 {
			conflict.Reason = SourceMultipleClaims
		}
		for _, m := range matches {
			conflict.Claims = append(conflict.Claims, m.WorkflowID)
		}
		return result, conflict
	}
	if len(matches) == 0 {
		known, err := q.GetWorkflowSource(ctx, id)
		switch {
		case err == nil:
			if phase == LocateWorkflowSource {
				result.AppliedHash, result.Relocated = known.AppliedHash, true
				break
			}
			p := known.Path
			if known.WorkspaceID.Valid {
				w, err := q.GetWorkspaceByID(ctx, known.WorkspaceID.String)
				if err != nil {
					return result, err
				}
				p = filepath.Join(w.CanonicalRootPath, p)
			}
			return result, WorkflowSourceConflict{ID: id, Path: path, KnownPath: &p, Reason: SourceUUIDAtOtherPath}
		case !errors.Is(err, sql.ErrNoRows):
			return result, err
		}
	}
	var anchor *sqlitegen.Workspace
	if phase == PrepareWorkflowSource || len(matches) == 0 {
		result.ValidationRoot, anchor, err = workflowContext(ctx, q, roots, selectedWorkspace, len(matches) == 0)
		if err != nil {
			return result, err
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

func (s *Store) WorkflowSourcePathClaimed(ctx context.Context, path string) (bool, error) {
	roots, err := ancestorPaths(path)
	if err != nil {
		return false, err
	}
	matches, err := workflowSourcesAtPath(ctx, s.queries, path, roots)
	return len(matches) != 0, err
}

func workflowSourcesAtPath(ctx context.Context, q *sqlitegen.Queries, path string, roots []string) ([]sqlitegen.WorkflowSource, error) {
	type suffix struct {
		Root string `json:"root"`
		Path string `json:"path"`
	}
	locations := make([]suffix, 0, len(roots))
	for _, root := range roots {
		p, err := filepath.Rel(root, path)
		if err != nil {
			return nil, err
		}
		locations = append(locations, suffix{root, p})
	}
	encoded, err := json.Marshal(locations)
	if err != nil {
		return nil, err
	}
	return q.WorkflowSourcesAtPath(ctx, sqlitegen.WorkflowSourcesAtPathParams{Path: path, LocationsJson: string(encoded)})
}

func (s *Store) WorkflowValidationRoot(ctx context.Context, path string, selectedWorkspace *string) (*string, error) {
	roots, err := ancestorPaths(path)
	if err != nil {
		return nil, err
	}
	root, _, err := workflowContext(ctx, s.queries, roots, selectedWorkspace, false)
	return root, err
}
func workflowContext(ctx context.Context, q *sqlitegen.Queries, roots []string, selectedWorkspace *string, needAnchor bool) (*string, *sqlitegen.Workspace, error) {
	if selectedWorkspace != nil {
		w, err := q.GetWorkspaceByID(ctx, *selectedWorkspace)
		if err != nil {
			return nil, nil, err
		}
		if needAnchor {
			anchor, err := containingProjectWorkspace(ctx, q, w.ProjectID, roots)
			return &w.CanonicalRootPath, anchor, err
		}
		return &w.CanonicalRootPath, nil, nil
	} else {
		raw, err := json.Marshal(roots)
		if err != nil {
			return nil, nil, err
		}
		ws, err := q.NearestWorkflowWorkspaces(ctx, string(raw))
		if err != nil {
			return nil, nil, err
		}
		if len(ws) == 1 {
			return &ws[0].CanonicalRootPath, &ws[0], nil
		}
		if len(ws) > 0 {
			return &ws[0].CanonicalRootPath, nil, nil
		}
	}
	return nil, nil, nil
}
