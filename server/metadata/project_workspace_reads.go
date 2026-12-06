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

type workspacePathLookup uint8

const (
	lookupProjectWorkspace workspacePathLookup = iota
	lookupAnyWorkspace
	lookupProjectWorktree
	lookupAnyWorktree
	checkOtherWorkspace
)

func workspacePathLookupOrder(selection workspacePathSelection) ([]workspacePathLookup, error) {
	switch selection {
	case workspaceOnly:
		return []workspacePathLookup{lookupAnyWorkspace}, nil
	case workspaceOrWorktree:
		return []workspacePathLookup{lookupAnyWorkspace, lookupAnyWorktree}, nil
	}
	if scoped, ok := selection.(scopedWorkspacePath); ok {
		switch scoped.mode {
		case projectWorkspaceOnly:
			return []workspacePathLookup{lookupProjectWorkspace}, nil
		case projectWorkspaceOrWorktree:
			return []workspacePathLookup{lookupProjectWorkspace, lookupProjectWorktree, checkOtherWorkspace}, nil
		case preferProjectWorkspace:
			return []workspacePathLookup{lookupProjectWorkspace, lookupAnyWorkspace, lookupAnyWorktree}, nil
		}
	}
	return nil, errors.New("invalid Workspace path selection")
}

func (s *Store) resolveWorkspaceBindingPath(ctx context.Context, workspaceRoot string, selection workspacePathSelection) (ProjectWorkspacePathResolution, error) {
	if s == nil || s.queries == nil {
		return ProjectWorkspacePathResolution{}, errors.New("metadata store is required")
	}
	identities, identityErr := workspacePathIdentities(workspaceRoot)
	if len(identities) == 0 {
		return ProjectWorkspacePathResolution{}, identityErr
	}
	order, err := workspacePathLookupOrder(selection)
	if err != nil {
		return ProjectWorkspacePathResolution{}, err
	}
	root := identities[0]
	foreign := ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathOtherProject, CanonicalRoot: root}
	for _, lookup := range order {
		switch lookup {
		case lookupProjectWorkspace:
			binding, err := s.lookupProjectWorkspaceForIdentities(ctx, selection.(scopedWorkspacePath).projectID, identities)
			if err == nil {
				return attachedWorkspacePath(binding), nil
			}
			if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
				return ProjectWorkspacePathResolution{}, err
			}
		case lookupAnyWorkspace, checkOtherWorkspace:
			binding, err := lookupWorkspaceBindingForIdentities(ctx, s.queries, identities)
			if lookup == checkOtherWorkspace && (err == nil || errors.Is(err, serverapi.ErrWorkspaceBindingAmbiguous)) {
				return foreign, nil
			}
			if err == nil {
				return attachedWorkspacePath(binding), nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return ProjectWorkspacePathResolution{}, err
			}
		case lookupProjectWorktree, lookupAnyWorktree:
			if identityErr != nil {
				continue
			}
			worktree, err := s.resolveWorktreeRoot(ctx, root)
			if err != nil {
				return ProjectWorkspacePathResolution{}, err
			}
			if worktree.Kind == ProjectWorkspacePathWorktree {
				if lookup == lookupProjectWorktree && worktree.Binding.ProjectID != selection.(scopedWorkspacePath).projectID {
					return foreign, nil
				}
				return worktree, nil
			}
		}
	}
	if identityErr != nil {
		return ProjectWorkspacePathResolution{}, identityErr
	}
	return ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathUnregistered, CanonicalRoot: root}, nil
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
