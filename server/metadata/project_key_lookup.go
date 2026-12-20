package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"core/shared/serverapi"
)

// ResolveProjectKey looks up a canonical key validated by the caller.
func (s *Store) ResolveProjectKey(ctx context.Context, key string) (string, error) {
	id, err := s.queries.GetProjectIDByKey(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", serverapi.ProjectKeyNotFoundError{ProjectKey: key}
	}
	if err != nil {
		return "", fmt.Errorf("resolve project key: %w", err)
	}
	return id, nil
}
