package protoapi

import (
	"errors"
	"os"
	"strings"

	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"

	"github.com/google/uuid"
)

func IsProjectKey(selector string) bool {
	return Validate(&projectpb.ResolveKeyRequest{ProjectKey: selector}) == nil
}

// ResolveProjectSelector gives Project identity precedence over a bare path.
// After a missing key, an existing path uses the command's normal Workspace lookup.
func ResolveProjectSelector(
	selector string,
	pathExists func() bool,
	resolveID, resolveKey, resolvePath func() (string, error),
) (string, error) {
	if id, err := uuid.Parse(selector); err == nil && id.String() == selector {
		return resolveID()
	}
	if IsProjectKey(selector) {
		id, err := resolveKey()
		var missingKey serverapi.ProjectKeyNotFoundError
		if !errors.As(err, &missingKey) || !pathExists() {
			return id, err
		}
		pathID, pathErr := resolvePath()
		if errors.Is(pathErr, serverapi.ErrWorkspaceNotRegistered) {
			return id, err
		}
		return pathID, pathErr
	}
	if selector == "." || selector == ".." || strings.ContainsRune(selector, '/') ||
		strings.ContainsRune(selector, os.PathSeparator) || pathExists() {
		return resolvePath()
	}
	return resolveID()
}
