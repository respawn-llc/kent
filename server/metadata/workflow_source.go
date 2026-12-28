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

func (l WorkflowLocation) Save(ctx context.Context, q *sqlitegen.Queries, id runtimeids.WorkflowID, hash []byte) error {
	return q.PutWorkflowSource(ctx, sqlitegen.PutWorkflowSourceParams{WorkflowID: id, WorkspaceID: NullableString(l.WorkspaceID), Path: l.Path, AppliedHash: hash})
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
	return ResolveWorkflowSource(ctx, s.queries, id, resolvedPath, selectedWorkspace, nil, PrepareWorkflowSource)
}

type WorkflowSourcePhase uint8

const (
	PrepareWorkflowSource WorkflowSourcePhase = iota
	PublishWorkflowSource
	LocateWorkflowSource
)

func workflowSourcesAtPath(ctx context.Context, q *sqlitegen.Queries, path string) ([]sqlitegen.WorkflowSource, []string, error) {
	roots, err := ancestorPaths(path)
	if err != nil {
		return nil, nil, err
	}
	locations, relative := make(map[string]string, len(roots)), "."
	for _, root := range roots {
		locations[root] = relative
		relative = filepath.Join(filepath.Base(root), relative)
	}
	encoded, err := json.Marshal(locations)
	if err != nil {
		return nil, nil, err
	}
	matches, err := q.WorkflowSourcesAtPath(ctx, sqlitegen.WorkflowSourcesAtPathParams{
		Path: path, LocationsJson: string(encoded),
	})
	return matches, roots, err
}

func checkWorkflowSourceClaims(id runtimeids.WorkflowID, path string, claims []runtimeids.WorkflowID) error {
	if len(claims) > 1 {
		return WorkflowSourceConflict{ID: id, Path: path, Claims: claims, Reason: SourceMultipleClaims}
	}
	if len(claims) == 1 && claims[0] != id {
		return WorkflowSourceConflict{ID: id, Path: path, Claims: claims, Reason: SourceUUIDChanged}
	}
	return nil
}

// CheckWorkflowSourceReservation compares persisted coordinates using the
// caller's filesystem comparison. Release each bounded read before doing I/O.
func (s *Store) CheckWorkflowSourceReservation(ctx context.Context, id runtimeids.WorkflowID, path string, sameDestination func(string) (bool, error)) error {
	const pageSize = 128
	args := sqlitegen.WorkflowSourceLocationPageParams{PageSize: pageSize}
	var claims []runtimeids.WorkflowID
	for {
		page, err := s.queries.WorkflowSourceLocationPage(ctx, args)
		if err != nil {
			return err
		}
		for _, candidate := range page {
			candidatePath := candidate.Path
			if candidate.CanonicalRootPath.Valid {
				candidatePath = filepath.Join(candidate.CanonicalRootPath.String, candidatePath)
			}
			same, err := sameDestination(candidatePath)
			if err != nil {
				return err
			}
			if same {
				claims = append(claims, candidate.WorkflowID)
				if len(claims) == 2 {
					return checkWorkflowSourceClaims(id, path, claims)
				}
			}
		}
		if len(page) < pageSize {
			return checkWorkflowSourceClaims(id, path, claims)
		}
		args.AfterID = &page[len(page)-1].WorkflowID
	}
}

// ResolveWorkflowSource accepts the already resolved physical path, allowing
// publication to repeat both ownership checks without touching the filesystem.
func ResolveWorkflowSource(ctx context.Context, q *sqlitegen.Queries, id runtimeids.WorkflowID, path string, selectedWorkspace, project *string, phase WorkflowSourcePhase) (result WorkflowSourceResolution, err error) {
	matches, roots, err := workflowSourcesAtPath(ctx, q, path)
	if err != nil {
		return result, err
	}
	var claims []runtimeids.WorkflowID
	for _, m := range matches {
		claims = append(claims, m.WorkflowID)
	}
	if err := checkWorkflowSourceClaims(id, path, claims); err != nil {
		return result, err
	}
	if len(matches) == 0 {
		known, err := q.GetWorkflowSource(ctx, id)
		switch {
		case err == nil:
			if phase == LocateWorkflowSource {
				result.AppliedHash, result.Relocated = known.AppliedHash, true
				break
			}
			p, err := absoluteWorkflowSourcePath(ctx, q, known)
			if err != nil {
				return result, err
			}
			return result, WorkflowSourceConflict{ID: id, Path: path, KnownPath: &p, Reason: SourceUUIDAtOtherPath}
		case !errors.Is(err, sql.ErrNoRows):
			return result, err
		}
	}
	var anchor *sqlitegen.Workspace
	if phase == PrepareWorkflowSource || len(matches) == 0 {
		result.ValidationRoot, anchor, err = workflowContext(ctx, q, roots, selectedWorkspace, project, len(matches) == 0)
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

func (s *Store) WorkflowSourcePath(ctx context.Context, id runtimeids.WorkflowID) (string, error) {
	source, err := s.queries.GetWorkflowSource(ctx, id)
	if err != nil {
		return "", err
	}
	return absoluteWorkflowSourcePath(ctx, s.queries, source)
}

func absoluteWorkflowSourcePath(ctx context.Context, q *sqlitegen.Queries, source sqlitegen.WorkflowSource) (string, error) {
	if !source.WorkspaceID.Valid {
		return source.Path, nil
	}
	w, err := q.GetWorkspaceByID(ctx, source.WorkspaceID.String)
	if err != nil {
		return "", err
	}
	return filepath.Join(w.CanonicalRootPath, source.Path), nil
}

func (s *Store) WorkflowSourcePathClaimed(ctx context.Context, path string) (bool, error) {
	matches, _, err := workflowSourcesAtPath(ctx, s.queries, path)
	return len(matches) != 0, err
}

func (s *Store) WorkflowValidationRoot(ctx context.Context, path string, selectedWorkspace *string) (*string, error) {
	roots, err := ancestorPaths(path)
	if err != nil {
		return nil, err
	}
	root, _, err := workflowContext(ctx, s.queries, roots, selectedWorkspace, nil, false)
	return root, err
}
func workflowContext(ctx context.Context, q *sqlitegen.Queries, roots []string, selectedWorkspace, project *string, needAnchor bool) (*string, *sqlitegen.Workspace, error) {
	if selectedWorkspace != nil {
		w, err := q.GetWorkspaceByID(ctx, *selectedWorkspace)
		if err != nil {
			return nil, nil, err
		}
		if needAnchor {
			if project == nil {
				project = &w.ProjectID
			}
			anchor, err := containingProjectWorkspace(ctx, q, *project, roots)
			return &w.CanonicalRootPath, anchor, err
		}
		return &w.CanonicalRootPath, nil, nil
	}
	if needAnchor && project != nil {
		anchor, err := containingProjectWorkspace(ctx, q, *project, roots)
		return nil, anchor, err
	}
	raw, err := json.Marshal(roots)
	if err != nil {
		return nil, nil, err
	}
	ws, err := q.NearestWorkflowWorkspaces(ctx, string(raw))
	if err != nil {
		return nil, nil, err
	}
	if needAnchor && len(ws) == 1 {
		return &ws[0].CanonicalRootPath, &ws[0], nil
	}
	if len(ws) > 0 {
		return &ws[0].CanonicalRootPath, nil, nil
	}
	return nil, nil, nil
}
