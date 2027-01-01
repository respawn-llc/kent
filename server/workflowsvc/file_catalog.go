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

	"core/server/metadata"
	"core/server/workflowfile"
	"core/server/workflowview"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/serverapi"
	"core/shared/textutil"
)

func workflowFileWindow(req *pb.FilePageRequest) (serverapi.OffsetWindow, error) {
	offset, limit := int(req.GetOffset()), int(req.GetLimit())
	if offset < 0 || limit <= 0 || limit > serverapi.OffsetPaginationMaxLimit || offset > math.MaxInt-limit {
		return serverapi.OffsetWindow{}, errors.New("invalid Workflow file page")
	}
	return serverapi.OffsetWindow{Offset: offset, Limit: limit}, nil
}

func workflowFilePage(window serverapi.OffsetWindow, entries []*pb.FileCatalogEntry) (*pb.FileCatalogResponse, error) {
	rows, next := serverapi.TrimOffsetLookahead(window, entries)
	out := &pb.FileCatalogResponse{Entries: rows}
	if next != nil {
		out.NextOffset = new(int64(*next))
	}
	return out, nil
}

func (s *Service) ListRecentWorkflowFiles(ctx context.Context, req *pb.FilePageRequest) (*pb.FileCatalogResponse, error) {
	window, err := workflowFileWindow(req)
	if err != nil {
		return nil, err
	}
	rows, err := s.metadata.RecentWorkflowFiles(ctx, window)
	if err != nil {
		return nil, err
	}
	return workflowFilePage(window, fileList(rows, func(e metadata.RecentWorkflowFile) *pb.FileCatalogEntry {
		return &pb.FileCatalogEntry{Path: &e.Path, Name: metadata.OptionalString(e.Name)}
	}))
}

func (s *Service) ListProjectWorkflowFiles(ctx context.Context, req *pb.ListRequest) (*pb.ProjectFileCatalog, error) {
	if req.GetProjectId() == "" {
		return nil, errors.New("a Project is required")
	}
	rows, err := s.listWorkflowRecords(ctx, req)
	if err != nil {
		return nil, err
	}
	out := &pb.ProjectFileCatalog{}
	if rows.NextOffset != nil {
		out.NextOffset = new(int64(*rows.NextOffset))
	}
	for _, row := range rows.Workflows {
		record, err := workflowview.ProjectRecord(row)
		if err != nil {
			return nil, err
		}
		out.Entries = append(out.Entries, &pb.ProjectFileCatalog_Entry{Workflow: record, LinkId: row.ProjectLink.ID, SourcePath: row.ProjectLink.SourcePath})
	}
	return out, nil
}

func (s *Service) workflowDirectory(ctx context.Context, project, workspace *string) (string, error) {
	if project == nil {
		return workflowfile.GlobalDirectory(s.metadata.PersistenceRoot()), nil
	}
	_, root, err := s.projectWorkflowWorkspace(ctx, *project, workspace)
	return filepath.Join(root, ".kent", "workflows"), err
}

func (s *Service) DiscoverWorkflowFiles(ctx context.Context, req *pb.FileDiscoveryRequest) (*pb.FileCatalogResponse, error) {
	window, err := workflowFileWindow(req.Page)
	if err != nil {
		return nil, err
	}
	var project, workspace *string
	if scope := req.Workspace; scope != nil {
		project, workspace = &scope.ProjectId, &scope.WorkspaceId
	}
	dir, err := s.workflowDirectory(ctx, project, workspace)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return &pb.FileCatalogResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	found := make([]*pb.FileCatalogEntry, 0, window.Limit+1)
	for remaining := window.Offset; len(found) <= window.Limit; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := f.ReadDir(1)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		entry := entries[0]
		name := entry.Name()
		if entry.IsDir() || !workflowfile.IsNativePath(name) {
			continue
		}
		if remaining > 0 {
			remaining--
			continue
		}
		found = append(found, &pb.FileCatalogEntry{Filename: &name, Path: new(filepath.Join(dir, name))})
	}
	return workflowFilePage(window, found)
}

func (s *Service) RemoveRecentWorkflowFile(ctx context.Context, path string) error {
	_, err := observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (struct{}, error) {
		return struct{}{}, s.metadata.RemoveRecentWorkflowFile(owned, path)
	})
	return err
}

func (s *Service) rememberWorkflowFile(ctx context.Context, path, name string) {
	if err := s.metadata.RememberWorkflowFile(ctx, path, textutil.OptionalExactString(name)); err != nil {
		slog.Warn("remember Workflow file", "path", path, "error", err)
	}
}
