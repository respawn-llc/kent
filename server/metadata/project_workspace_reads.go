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
	return s.resolveProjectWorkspacePath(ctx, projectID, workspaceRoot, false)
}

func (s *Store) ResolveWorkspacePathPreferringProject(ctx context.Context, projectID, workspaceRoot string) (ProjectWorkspacePathResolution, error) {
	return s.resolveProjectWorkspacePath(ctx, projectID, workspaceRoot, true)
}

func (s *Store) resolveProjectWorkspacePath(
	ctx context.Context,
	projectID string,
	workspaceRoot string,
	preferProject bool,
) (ProjectWorkspacePathResolution, error) {
	projectID = strings.TrimSpace(projectID)
	if err := s.requireProject(ctx, projectID); err != nil {
		return ProjectWorkspacePathResolution{}, err
	}
	identities, binding, err := s.resolveProjectWorkspaceRoot(ctx, projectID, workspaceRoot)
	if err == nil {
		return attachedWorkspacePath(binding), nil
	}
	if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		return ProjectWorkspacePathResolution{}, err
	}

	canonicalRoot := identities[0]
	resolution, err := s.resolveWorktreeRoot(ctx, canonicalRoot)
	if err != nil {
		return ProjectWorkspacePathResolution{}, err
	}
	if !preferProject && resolution.Kind == ProjectWorkspacePathWorktree && resolution.Binding.ProjectID == projectID {
		return resolution, nil
	}
	foreign := resolution.Kind == ProjectWorkspacePathWorktree
	if preferProject || !foreign {
		for _, root := range identities {
			rows, err := s.queries.ListWorkspaceBindingsByCanonicalRoot(ctx, root)
			if err != nil {
				return ProjectWorkspacePathResolution{}, err
			}
			if len(rows) == 0 {
				continue
			}
			if preferProject {
				binding, err := bindingFromCanonicalRootRows(root, rows)
				if err != nil {
					return ProjectWorkspacePathResolution{}, err
				}
				return attachedWorkspacePath(binding), nil
			}
			foreign = true
			break
		}
	}
	if !preferProject && foreign {
		return ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathOtherProject, CanonicalRoot: canonicalRoot}, nil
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
