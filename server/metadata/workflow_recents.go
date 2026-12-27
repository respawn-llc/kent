package metadata

import (
	"context"

	"core/server/metadata/sqlitegen"
	"core/shared/serverapi"
)

type RecentWorkflowFile = sqlitegen.RecentWorkflowFilesRow

func (s *Store) RememberWorkflowFile(ctx context.Context, path string, name *string) error {
	return s.queries.RememberWorkflowFile(ctx, sqlitegen.RememberWorkflowFileParams{Path: path, Name: NullableString(name)})
}

func (s *Store) RecentWorkflowFiles(ctx context.Context, window serverapi.OffsetWindow) ([]RecentWorkflowFile, error) {
	return s.queries.RecentWorkflowFiles(ctx, sqlitegen.RecentWorkflowFilesParams{OffsetRows: int64(window.Offset), LimitRows: int64(window.Limit) + 1})
}

func (s *Store) RemoveRecentWorkflowFile(ctx context.Context, path string) error {
	return s.queries.RemoveRecentWorkflowFile(ctx, path)
}
