package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func CanonicalWorkspaceRoot(workspaceRoot string) (string, error) {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve workspace root: %w", err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("canonicalize workspace root: %w", err)
		}
		canonicalRoot = absRoot
	}
	return filepath.Clean(canonicalRoot), nil
}
