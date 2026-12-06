package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"core/shared/serverapi"
)

type ProjectEditMetadata struct {
	ProjectID   string
	DisplayName string
	ProjectKey  string
}

type ProjectWorkspacePathKind uint8

const (
	ProjectWorkspacePathUnregistered ProjectWorkspacePathKind = iota + 1
	ProjectWorkspacePathWorkspace
	ProjectWorkspacePathWorktree
	ProjectWorkspacePathOtherProject
)

type ProjectWorkspacePathResolution struct {
	Kind          ProjectWorkspacePathKind
	CanonicalRoot string
	Binding       Binding
}

func attachedWorkspacePath(binding Binding) ProjectWorkspacePathResolution {
	return ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathWorkspace, CanonicalRoot: binding.CanonicalRoot, Binding: binding}
}

func (s *Store) ResolveProjectWorkspacePath(
	ctx context.Context,
	projectID string,
	workspaceRoot string,
) (ProjectWorkspacePathResolution, error) {
	return s.resolveProjectWorkspacePath(ctx, projectID, workspaceRoot, projectWorkspaceOrWorktree)
}

func (s *Store) ResolveWorkspacePathPreferringProject(ctx context.Context, projectID, workspaceRoot string) (ProjectWorkspacePathResolution, error) {
	return s.resolveProjectWorkspacePath(ctx, projectID, workspaceRoot, preferProjectWorkspace)
}

func (s *Store) resolveProjectWorkspacePath(
	ctx context.Context,
	projectID string,
	workspaceRoot string,
	mode scopedWorkspacePathMode,
) (ProjectWorkspacePathResolution, error) {
	projectID = strings.TrimSpace(projectID)
	if err := s.requireProject(ctx, projectID); err != nil {
		return ProjectWorkspacePathResolution{}, err
	}
	return s.resolveWorkspaceBindingPath(ctx, workspaceRoot, scopedWorkspacePath{projectID: projectID, mode: mode})
}

type workspacePathSelection interface{ workspacePathSelection() }

type unscopedWorkspacePath uint8

const (
	workspaceOnly unscopedWorkspacePath = iota
	workspaceOrWorktree
)

func (unscopedWorkspacePath) workspacePathSelection() {}

type scopedWorkspacePathMode uint8

const (
	projectWorkspaceOnly scopedWorkspacePathMode = iota
	projectWorkspaceOrWorktree
	preferProjectWorkspace
)

type scopedWorkspacePath struct {
	projectID string
	mode      scopedWorkspacePathMode
}

func (scopedWorkspacePath) workspacePathSelection() {}

func (s *Store) resolveWorkspaceBindingPath(ctx context.Context, workspaceRoot string, selection workspacePathSelection) (ProjectWorkspacePathResolution, error) {
	if s == nil || s.queries == nil {
		return ProjectWorkspacePathResolution{}, errors.New("metadata store is required")
	}
	identities, identityErr := workspacePathIdentities(workspaceRoot)
	if len(identities) == 0 {
		return ProjectWorkspacePathResolution{}, identityErr
	}
	scoped, hasProject := selection.(scopedWorkspacePath)
	if hasProject {
		binding, err := s.lookupProjectWorkspaceForIdentities(ctx, scoped.projectID, identities)
		if err == nil {
			return attachedWorkspacePath(binding), nil
		}
		if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
			return ProjectWorkspacePathResolution{}, err
		}
	}
	resolution := ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathUnregistered, CanonicalRoot: identities[0]}
	if hasProject && scoped.mode == projectWorkspaceOrWorktree && identityErr == nil {
		worktree, err := s.resolveWorktreeRoot(ctx, resolution.CanonicalRoot)
		if err != nil {
			return ProjectWorkspacePathResolution{}, err
		}
		if worktree.Kind == ProjectWorkspacePathWorktree {
			if worktree.Binding.ProjectID == scoped.projectID {
				return worktree, nil
			}
			resolution.Kind = ProjectWorkspacePathOtherProject
		}
	}
	if !hasProject || (scoped.mode != projectWorkspaceOnly && resolution.Kind == ProjectWorkspacePathUnregistered) {
		binding, err := lookupWorkspaceBindingForIdentities(ctx, s.queries, identities)
		_, ambiguous := serverapi.AsWorkspaceBindingAmbiguous(err)
		strict := hasProject && scoped.mode == projectWorkspaceOrWorktree
		switch {
		case err == nil && !strict:
			return attachedWorkspacePath(binding), nil
		case err == nil || (ambiguous && strict):
			resolution.Kind = ProjectWorkspacePathOtherProject
		case !errors.Is(err, sql.ErrNoRows):
			return ProjectWorkspacePathResolution{}, err
		}
	}
	if identityErr == nil && (selection == workspaceOrWorktree || (hasProject && scoped.mode == preferProjectWorkspace)) {
		return s.resolveWorktreeRoot(ctx, resolution.CanonicalRoot)
	}
	if resolution.Kind == ProjectWorkspacePathUnregistered && identityErr != nil {
		return ProjectWorkspacePathResolution{}, identityErr
	}
	return resolution, nil
}

func (s *Store) GetProjectEditMetadata(
	ctx context.Context,
	projectID string,
) (ProjectEditMetadata, error) {
	if s == nil || s.queries == nil {
		return ProjectEditMetadata{}, errors.New("metadata store is required")
	}
	projectID = strings.TrimSpace(projectID)
	row, err := s.queries.GetProjectEditMetadata(ctx, projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ProjectEditMetadata{}, fmt.Errorf("%w: %q", serverapi.ErrProjectNotFound, projectID)
		}
		return ProjectEditMetadata{}, fmt.Errorf("get Project edit metadata: %w", err)
	}
	return ProjectEditMetadata{
		ProjectID:   row.ID,
		DisplayName: row.DisplayName,
		ProjectKey:  row.ProjectKey,
	}, nil
}

func (s *Store) GetProjectWorkspaceCatalogRow(
	ctx context.Context,
	projectID string,
	selector serverapi.ProjectWorkspaceSelector,
) (ProjectWorkspaceCatalogRow, error) {
	projectID = strings.TrimSpace(projectID)
	if err := s.requireProject(ctx, projectID); err != nil {
		return ProjectWorkspaceCatalogRow{}, err
	}
	if root := selector.WorkspaceRootValue(); root != nil {
		row, err := lookupProjectWorkspaceBindingRow(ctx, s.queries, projectID, filepath.Clean(*root))
		if errors.Is(err, sql.ErrNoRows) {
			return ProjectWorkspaceCatalogRow{}, serverapi.ErrWorkspaceNotRegistered
		}
		if err != nil {
			return ProjectWorkspaceCatalogRow{}, err
		}
		return s.projectWorkspaceCatalogRow(ctx, row.ProjectID, row.WorkspaceID, row.WorkspaceRoot)
	}
	row, err := s.lookupWorkspaceBindingRowByID(ctx, *selector.WorkspaceIDValue())
	if err != nil {
		return ProjectWorkspaceCatalogRow{}, err
	}
	if row.ProjectID != projectID {
		return ProjectWorkspaceCatalogRow{}, serverapi.ErrWorkspaceNotRegistered
	}
	return s.projectWorkspaceCatalogRow(ctx, row.ProjectID, row.WorkspaceID, row.WorkspaceRoot)
}

func (s *Store) projectWorkspaceCatalogRow(ctx context.Context, projectID, workspaceID, root string) (ProjectWorkspaceCatalogRow, error) {
	defaultWorkspaceID, err := s.queries.GetProjectPrimaryWorkspaceID(ctx, projectID)
	if err != nil {
		return ProjectWorkspaceCatalogRow{}, fmt.Errorf("get Project default Workspace: %w", err)
	}
	return ProjectWorkspaceCatalogRow{
		WorkspaceID:   workspaceID,
		DisplayName:   displayNameForPath(root),
		CanonicalRoot: root,
		IsDefault:     workspaceID == defaultWorkspaceID,
	}, nil
}
