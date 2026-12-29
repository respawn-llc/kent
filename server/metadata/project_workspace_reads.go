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

func (s *Store) ResolveProjectWorkspacePath(
	ctx context.Context,
	projectID string,
	workspaceRoot string,
) (ProjectWorkspacePathResolution, error) {
	projectID = strings.TrimSpace(projectID)
	return s.resolveWorkspaceBindingPath(ctx, workspaceRoot,
		s.projectWorkspaceLookup(projectID), s.worktreePathLookup(&projectID), s.lookupOtherWorkspace)
}

func (s *Store) ResolveWorkspacePathPreferringProject(ctx context.Context, projectID, workspaceRoot string) (ProjectWorkspacePathResolution, error) {
	return s.resolveWorkspaceBindingPath(ctx, workspaceRoot,
		s.projectWorkspaceLookup(strings.TrimSpace(projectID)), s.lookupAnyWorkspace, s.worktreePathLookup(nil))
}

type workspacePathLookup func(context.Context, []string, *string) (*ProjectWorkspacePathResolution, error)

func (s *Store) resolveWorkspaceBindingPath(ctx context.Context, workspaceRoot string, lookups ...workspacePathLookup) (ProjectWorkspacePathResolution, error) {
	if s == nil || s.queries == nil {
		return ProjectWorkspacePathResolution{}, errors.New("metadata store is required")
	}
	identities, identityErr := workspacePathIdentities(workspaceRoot)
	var worktreeRoot *string
	if identityErr == nil {
		worktreeRoot = &identities[0]
	}
	for _, lookup := range lookups {
		result, err := lookup(ctx, identities, worktreeRoot)
		if err != nil {
			return ProjectWorkspacePathResolution{}, err
		}
		if result != nil {
			return *result, nil
		}
	}
	if identityErr != nil {
		return ProjectWorkspacePathResolution{}, identityErr
	}
	return ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathUnregistered, CanonicalRoot: identities[0]}, nil
}

func (s *Store) projectWorkspaceLookup(projectID string) workspacePathLookup {
	return func(ctx context.Context, identities []string, _ *string) (*ProjectWorkspacePathResolution, error) {
		if err := s.requireProject(ctx, projectID); err != nil {
			return nil, err
		}
		return workspacePathResult(s.lookupProjectWorkspaceForIdentities(ctx, projectID, identities))
	}
}

func workspacePathResult(binding Binding, err error) (*ProjectWorkspacePathResolution, error) {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathWorkspace, CanonicalRoot: binding.CanonicalRoot, Binding: binding}, nil
}

func (s *Store) lookupAnyWorkspace(ctx context.Context, identities []string, _ *string) (*ProjectWorkspacePathResolution, error) {
	return workspacePathResult(lookupWorkspaceBindingForIdentities(ctx, s.queries, identities))
}

func (s *Store) lookupOtherWorkspace(ctx context.Context, identities []string, _ *string) (*ProjectWorkspacePathResolution, error) {
	_, err := lookupWorkspaceBindingForIdentities(ctx, s.queries, identities)
	if err == nil || errors.Is(err, serverapi.ErrWorkspaceBindingAmbiguous) {
		return otherProjectPath(identities[0]), nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return nil, err
}

func otherProjectPath(root string) *ProjectWorkspacePathResolution {
	return &ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathOtherProject, CanonicalRoot: root}
}

func (s *Store) worktreePathLookup(projectID *string) workspacePathLookup {
	return func(ctx context.Context, _ []string, root *string) (*ProjectWorkspacePathResolution, error) {
		if root == nil {
			return nil, nil
		}
		worktree, err := s.GetWorktreeRecordByCanonicalRoot(ctx, *root)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		binding, err := s.LookupWorkspaceBindingByID(ctx, worktree.WorkspaceID)
		if err != nil {
			return nil, fmt.Errorf("resolve Worktree owner: %w", err)
		}
		if projectID != nil && binding.ProjectID != *projectID {
			return otherProjectPath(*root), nil
		}
		return &ProjectWorkspacePathResolution{Kind: ProjectWorkspacePathWorktree, CanonicalRoot: *root, Binding: binding}, nil
	}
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
