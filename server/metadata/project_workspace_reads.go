package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"core/shared/config"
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
)

type ProjectWorkspacePathResolution struct {
	Kind          ProjectWorkspacePathKind
	CanonicalRoot string
	Binding       Binding
}

func (s *Store) ResolveProjectWorkspacePath(
	ctx context.Context,
	projectID string,
	workspaceRoot string,
) (ProjectWorkspacePathResolution, error) {
	projectID = strings.TrimSpace(projectID)
	binding, err := s.ResolveProjectWorkspaceSelector(
		ctx,
		projectID,
		serverapi.NewProjectWorkspaceSelectorForRoot(workspaceRoot),
	)
	if err == nil {
		return ProjectWorkspacePathResolution{
			Kind:          ProjectWorkspacePathWorkspace,
			CanonicalRoot: binding.CanonicalRoot,
			Binding:       binding,
		}, nil
	}
	if !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		return ProjectWorkspacePathResolution{}, err
	}

	canonicalRoot, err := config.CanonicalWorkspaceRoot(workspaceRoot)
	if err != nil {
		return ProjectWorkspacePathResolution{}, err
	}
	resolution, err := s.resolveWorktreeRoot(ctx, canonicalRoot)
	if err != nil {
		return ProjectWorkspacePathResolution{}, err
	}
	if resolution.Kind == ProjectWorkspacePathWorktree && resolution.Binding.ProjectID == projectID {
		return resolution, nil
	}
	if resolution.Kind == ProjectWorkspacePathUnregistered {
		bindings, err := s.queries.ListWorkspaceBindingsByCanonicalRoot(ctx, canonicalRoot)
		if err != nil {
			return ProjectWorkspacePathResolution{}, err
		}
		if len(bindings) == 0 {
			return resolution, nil
		}
	}
	return ProjectWorkspacePathResolution{CanonicalRoot: canonicalRoot}, fmt.Errorf("%w: path %q is not bound to project %q", serverapi.ErrWorkspaceNotRegistered, canonicalRoot, projectID)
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
	project, err := s.GetProjectEditMetadata(ctx, projectID)
	if err != nil {
		return ProjectWorkspaceCatalogRow{}, err
	}
	if root := selector.WorkspaceRootValue(); root != nil {
		row, err := lookupProjectWorkspaceBindingRow(ctx, s.queries, project.ProjectID, filepath.Clean(*root))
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
	if row.ProjectID != project.ProjectID {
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
