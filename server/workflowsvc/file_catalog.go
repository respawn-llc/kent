package workflowsvc

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"core/server/metadata"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/serverapi"
)

type WorkflowFilePage[T any] struct {
	Entries    []T
	NextOffset *int
}

func workflowFileWindow(offset, limit int) (serverapi.OffsetWindow, error) {
	if offset < 0 || limit <= 0 || limit > serverapi.OffsetPaginationMaxLimit || offset > math.MaxInt-limit {
		return serverapi.OffsetWindow{}, errors.New("invalid Workflow file page")
	}
	return serverapi.OffsetWindow{Offset: offset, Limit: limit}, nil
}

func workflowFilePage[T any](window serverapi.OffsetWindow, entries []T) WorkflowFilePage[T] {
	rows, next := serverapi.TrimOffsetLookahead(window, entries)
	return WorkflowFilePage[T]{Entries: rows, NextOffset: next}
}

func (s *Service) ListRecentWorkflowFiles(ctx context.Context, offset, limit int) (WorkflowFilePage[metadata.RecentWorkflowFile], error) {
	window, err := workflowFileWindow(offset, limit)
	if err != nil {
		return WorkflowFilePage[metadata.RecentWorkflowFile]{}, err
	}
	rows, err := s.metadata.RecentWorkflowFiles(ctx, window)
	return workflowFilePage(window, rows), err
}

func (s *Service) ListProjectWorkflowFiles(ctx context.Context, projectID string, offset, limit int) (WorkflowFilePage[workflowstore.ProjectWorkflowFile], error) {
	window, err := workflowFileWindow(offset, limit)
	if err != nil {
		return WorkflowFilePage[workflowstore.ProjectWorkflowFile]{}, err
	}
	rows, err := s.store.ListProjectWorkflowFiles(ctx, strings.TrimSpace(projectID), window)
	return workflowFilePage(window, rows), err
}

type WorkflowDiscoveryWorkspace struct {
	ProjectID   string
	WorkspaceID string
}

type DiscoveredWorkflowFile struct {
	Filename string
	Path     string
}

func (s *Service) globalWorkflowDirectory() string {
	return workflowfile.GlobalDirectory(s.metadata.PersistenceRoot())
}

func workspaceWorkflowDirectory(root string) string {
	return filepath.Join(root, ".kent", "workflows")
}

func (s *Service) DiscoverWorkflowFiles(ctx context.Context, scope *WorkflowDiscoveryWorkspace, offset, limit int) (WorkflowFilePage[DiscoveredWorkflowFile], error) {
	window, err := workflowFileWindow(offset, limit)
	var result WorkflowFilePage[DiscoveredWorkflowFile]
	if err != nil {
		return result, err
	}
	dir := s.globalWorkflowDirectory()
	if scope != nil {
		w, err := s.metadata.GetProjectWorkspaceCatalogRow(ctx, scope.ProjectID, serverapi.NewProjectWorkspaceSelectorForID(scope.WorkspaceID))
		if err != nil {
			return result, err
		}
		dir = workspaceWorkflowDirectory(w.CanonicalRoot)
	}
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	defer f.Close()
	found := make([]DiscoveredWorkflowFile, 0, limit+1)
	for remaining := offset; len(found) <= limit; {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		entries, err := f.ReadDir(1)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return result, err
		}
		entry := entries[0]
		name := entry.Name()
		if entry.IsDir() || !utf8.ValidString(name) || filepath.Ext(name) != ".kwf" {
			continue
		}
		if remaining > 0 {
			remaining--
			continue
		}
		found = append(found, DiscoveredWorkflowFile{Filename: name, Path: filepath.Join(dir, name)})
	}
	return workflowFilePage(window, found), nil
}

func (s *Service) RemoveRecentWorkflowFile(ctx context.Context, path string) error {
	_, err := observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (struct{}, error) {
		return struct{}{}, s.metadata.RemoveRecentWorkflowFile(owned, path)
	})
	return err
}

func (s *Service) rememberWorkflowFile(ctx context.Context, path, name string) {
	var display *string
	if strings.TrimSpace(name) != "" {
		display = &name
	}
	if err := s.metadata.RememberWorkflowFile(ctx, path, display); err != nil {
		slog.Warn("remember Workflow file", "path", path, "error", err)
	}
}
