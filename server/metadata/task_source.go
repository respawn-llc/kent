package metadata

import (
	"context"
	"database/sql"
	"errors"

	"core/server/metadata/sqlitegen"
	"core/shared/runtimeids"
)

type TaskSourceIdentity struct {
	TaskID    runtimeids.TaskID
	ShortID   string
	ProjectID string
}

func (s *Store) FindTaskByProjectSourceURL(ctx context.Context, projectID, sourceURL string) (*TaskSourceIdentity, error) {
	row, err := s.queries.FindTaskByProjectSourceURL(ctx, sqlitegen.FindTaskByProjectSourceURLParams{ProjectID: projectID, SourceUrl: sourceURL})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &TaskSourceIdentity{TaskID: row.ID, ShortID: row.ShortID, ProjectID: row.ProjectID}, nil
}
