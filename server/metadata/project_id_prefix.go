package metadata

import (
	"context"
	"fmt"

	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func (s *Store) ResolveProjectIDPrefix(ctx context.Context, prefix string) (string, error) {
	if !runtimeids.IsShortProjectID(prefix) {
		return "", serverapi.ErrInvalidProjectIDPrefix
	}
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
		return "", fmt.Errorf("%w: %q", serverapi.ErrProjectIDPrefixAmbiguous, prefix)
	}
}
