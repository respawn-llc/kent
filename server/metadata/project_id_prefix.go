package metadata

import (
	"context"
	"fmt"

	"core/shared/serverapi"
)

// ResolveProjectIDPrefix queries a prefix validated by the caller.
func (s *Store) ResolveProjectIDPrefix(ctx context.Context, prefix string) (string, error) {
	matches, err := s.queries.FindProjectIDsByPrefix(ctx, prefix+"*")
	if err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w: %q", serverapi.ErrProjectNotFound, prefix)
	case 1:
		return matches[0], nil
	default:
		return "", serverapi.ProjectIDPrefixAmbiguousError{Prefix: prefix}
	}
}
