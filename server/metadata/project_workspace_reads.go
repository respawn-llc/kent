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

	resolution, err := s.resolveWorkspacePath(ctx, workspaceRoot)
	if err != nil {
		if ambiguous, ok := serverapi.AsWorkspaceBindingAmbiguous(err); ok {
			return ProjectWorkspacePathResolution{CanonicalRoot: ambiguous.CanonicalRoot}, err
		}
		return ProjectWorkspacePathResolution{}, err
	}
	if resolution.Kind == ProjectWorkspacePathUnregistered {
		return resolution, nil
	}
	if strings.TrimSpace(resolution.Binding.ProjectID) != projectID {
		return ProjectWorkspacePathResolution{CanonicalRoot: resolution.CanonicalRoot}, fmt.Errorf(
			"%w: workspace %q is not bound to project %q",
			serverapi.ErrWorkspaceNotRegistered,
			resolution.Binding.CanonicalRoot,
			projectID,
		)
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
	var binding Binding
	var err error
	if root := selector.WorkspaceRootValue(); root != nil {
		project, projectErr := s.GetProjectEditMetadata(ctx, projectID)
		if projectErr != nil {
			return ProjectWorkspaceCatalogRow{}, projectErr
		}
		binding, err = s.lookupProjectWorkspaceBindingByRoot(ctx, project.ProjectID, filepath.Clean(*root))
	} else {
		binding, err = s.ResolveProjectWorkspaceSelector(ctx, projectID, selector)
	}
	if err != nil {
		return ProjectWorkspaceCatalogRow{}, err
	}
	return s.projectWorkspaceCatalogRow(ctx, binding)
}

func (s *Store) projectWorkspaceCatalogRow(ctx context.Context, binding Binding) (ProjectWorkspaceCatalogRow, error) {
	defaultWorkspaceID, err := s.queries.GetProjectPrimaryWorkspaceID(ctx, binding.ProjectID)
	if err != nil {
		return ProjectWorkspaceCatalogRow{}, fmt.Errorf("get Project default Workspace: %w", err)
	}
	return ProjectWorkspaceCatalogRow{
		WorkspaceID:   binding.WorkspaceID,
		DisplayName:   displayNameForPath(binding.CanonicalRoot),
		CanonicalRoot: binding.CanonicalRoot,
		IsDefault:     binding.WorkspaceID == defaultWorkspaceID,
	}, nil
}
