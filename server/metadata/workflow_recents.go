package metadata

import (
	"context"
	"database/sql"

	"core/server/metadata/sqlitegen"
	"core/shared/serverapi"
)

type RecentWorkflowFile struct {
	Path string
	Name *string
}

func (s *Store) RememberWorkflowFile(ctx context.Context, path string, name *string) error {
	var display sql.NullString
	if name != nil {
		display = sql.NullString{String: *name, Valid: true}
	}
	return s.queries.RememberWorkflowFile(ctx, sqlitegen.RememberWorkflowFileParams{Path: path, Name: display})
}

func (s *Store) RecentWorkflowFiles(ctx context.Context, window serverapi.OffsetWindow) ([]RecentWorkflowFile, error) {
	rows, err := s.queries.RecentWorkflowFiles(ctx, sqlitegen.RecentWorkflowFilesParams{OffsetRows: int64(window.Offset), LimitRows: int64(window.Limit) + 1})
	if err != nil {
		return nil, err
	}
	files := make([]RecentWorkflowFile, 0, len(rows))
	for _, row := range rows {
		file := RecentWorkflowFile{Path: row.Path}
		if row.Name.Valid {
			file.Name = &row.Name.String
		}
		files = append(files, file)
	}
	return files, nil
}

func (s *Store) RemoveRecentWorkflowFile(ctx context.Context, path string) error {
	return s.queries.RemoveRecentWorkflowFile(ctx, path)
}
