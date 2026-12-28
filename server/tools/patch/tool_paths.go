package patch

import (
	"fmt"

	"core/server/tools"
	"core/shared/config"
)

func (t *Tool) resolvePath(path string, mustExist bool, accessCall *tools.FileAccessCall) (string, error) {
	real, err := t.resolvePathTarget(path, mustExist)
	if err != nil {
		return "", err
	}
	outcome := accessCall.Authorize(path, real)
	if !outcome.IsAllowed() {
		return "", fileAccessFailure(outcome)
	}
	return real, nil
}

func (t *Tool) resolvePathTarget(path string, mustExist bool) (string, error) {
	candidate, err := t.fileAccess.LexicalPath(path)
	if err != nil {
		return "", err
	}
	resolve := config.ResolveExistingAncestorRealPath
	if mustExist {
		resolve = config.ResolveExistingPathRealPath
	}
	real, err := resolve(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	return real, nil
}
