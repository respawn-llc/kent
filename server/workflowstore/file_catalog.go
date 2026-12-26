package workflowstore

import (
	"context"
	"path/filepath"

	"core/server/metadata/sqlitegen"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

type ProjectWorkflowFile struct {
	LinkID     string
	WorkflowID runtimeids.WorkflowID
	IsDefault  bool
	Name       string
	Path       *string
}

func (s *Store) ListProjectWorkflowFiles(ctx context.Context, projectID string, window serverapi.OffsetWindow) ([]ProjectWorkflowFile, error) {
	rows, err := s.queries.ListProjectWorkflowFiles(ctx, sqlitegen.ListProjectWorkflowFilesParams{
		ProjectID: projectID, OffsetRows: int64(window.Offset), LimitRows: int64(window.Limit) + 1,
	})
	if err != nil {
		return nil, err
	}
	files := make([]ProjectWorkflowFile, 0, len(rows))
	for _, row := range rows {
		f := ProjectWorkflowFile{LinkID: row.LinkID, WorkflowID: row.WorkflowID, IsDefault: row.IsDefault != 0, Name: row.Name}
		if row.Path.Valid {
			path := row.Path.String
			if row.CanonicalRootPath.Valid {
				path = filepath.Join(row.CanonicalRootPath.String, path)
			}
			f.Path = &path
		}
		files = append(files, f)
	}
	return files, nil
}
