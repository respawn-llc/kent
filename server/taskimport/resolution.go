package taskimport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"core/server/metadata"
	worktree "core/server/worktreeservice"
	"core/shared/protoapi"
	taskimportpb "core/shared/protoapi/gen/kent/api/task_import"
	"core/shared/serverapi"
)

func resolveRepository(ctx context.Context, store *metadata.Store, git *worktree.GitInspector, request *taskimportpb.Request, projectID string) (repository, error) {
	if request.Repository != nil {
		return parseRepository(*request.Repository)
	}
	candidates, err := git.GitHubRepositories(ctx, request.Cwd)
	if err != nil {
		return repository{}, err
	}
	if len(candidates) == 0 {
		// Membership stays Project-specific even when a Workspace has several links.
		if _, err := store.FindContainingProjectWorkspace(ctx, projectID, request.Cwd); err != nil {
			return repository{}, err
		}
		project, err := store.GetProjectHomeSummary(ctx, projectID)
		if err != nil {
			return repository{}, err
		}
		candidates, err = git.GitHubRepositories(ctx, project.PrimaryWorkspace.RootPath)
		if err != nil {
			return repository{}, err
		}
	}
	if len(candidates) != 1 {
		code := taskimportpb.FailureCode_FAILURE_CODE_AMBIGUOUS
		if len(candidates) == 0 {
			code = taskimportpb.FailureCode_FAILURE_CODE_UNAVAILABLE
		}
		return repository{}, &serverapi.TaskImportError{Detail: &taskimportpb.Failure{
			Code: code, Phase: taskimportpb.FailurePhase_FAILURE_PHASE_RESOLUTION,
			Diagnostic: fmt.Sprintf("found %d GitHub repositories; supply --repo owner/repo or an issue URL", len(candidates)),
		}}
	}
	return parseRepository(candidates[0].Owner + "/" + candidates[0].Name)
}

func projectAtWorkspacePath(ctx context.Context, store *metadata.Store, path string) (*string, error) {
	_, binding, err := store.ResolveWorkspacePath(ctx, path)
	if err != nil {
		return nil, err
	}
	if binding == nil {
		return nil, nil
	}
	return &binding.ProjectID, nil
}

func projectAtAncestor(ctx context.Context, store *metadata.Store, path string) (string, error) {
	for {
		id, err := projectAtWorkspacePath(ctx, store, path)
		if err != nil {
			return "", err
		}
		if id != nil {
			return *id, nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", serverapi.ErrWorkspaceNotRegistered
		}
		path = parent
	}
}

func selectorPath(cwd, selector string) (string, bool) {
	_, statErr := os.Stat(filepath.Join(cwd, selector))
	if filepath.IsAbs(selector) || selector == "." || selector == ".." || filepath.Dir(selector) != "." || statErr == nil {
		if !filepath.IsAbs(selector) {
			selector = filepath.Join(cwd, selector)
		}
		return filepath.Clean(selector), true
	}
	return selector, false
}

func resolveDestination(ctx context.Context, store *metadata.Store, request *taskimportpb.Request) (string, error) {
	if !filepath.IsAbs(request.Cwd) {
		return "", invalidReference("import cwd must be absolute")
	}
	if request.Project != nil {
		value := strings.TrimSpace(*request.Project)
		path := value
		if !filepath.IsAbs(path) {
			path = filepath.Join(request.Cwd, path)
		}
		path = filepath.Clean(path)
		return protoapi.ResolveProjectSelector(value,
			func() bool {
				_, err := os.Stat(path)
				return err == nil
			},
			func() (string, error) {
				project, err := store.GetProjectHomeSummary(ctx, value)
				return project.ProjectID, err
			},
			func() (string, error) { return store.ResolveProjectKey(ctx, value) },
			func() (string, error) { return projectAtAncestor(ctx, store, path) },
			func() (*string, error) { return projectAtWorkspacePath(ctx, store, path) },
		)
	}
	return projectAtAncestor(ctx, store, request.Cwd)
}

func resolveSourceWorkspace(ctx context.Context, store *metadata.Store, request *taskimportpb.Request, projectID string) (*string, error) {
	if request.SourceWorkspace == nil {
		return nil, nil
	}
	selector := serverapi.NewProjectWorkspaceSelectorForID(*request.SourceWorkspace)
	if path, isPath := selectorPath(request.Cwd, *request.SourceWorkspace); isPath {
		resolution, err := store.ResolveProjectWorkspacePath(ctx, projectID, path)
		if err != nil {
			return nil, err
		}
		switch resolution.Kind {
		case metadata.ProjectWorkspacePathUnregistered, metadata.ProjectWorkspacePathOtherProject:
			return nil, serverapi.ErrWorkspaceNotRegistered
		case metadata.ProjectWorkspacePathWorkspace, metadata.ProjectWorkspacePathWorktree:
			id := resolution.Binding.WorkspaceID
			return &id, nil
		default:
			return nil, fmt.Errorf("invalid Project Workspace path resolution kind %d", resolution.Kind)
		}
	}
	binding, err := store.ResolveProjectWorkspaceSelector(ctx, projectID, selector)
	if err != nil {
		return nil, err
	}
	return &binding.WorkspaceID, nil
}
