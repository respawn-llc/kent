package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"core/shared/apicontract"
	brand "core/shared/config"
	"core/shared/serverapi"
)

func formatBindingCommandWorkspaceLabel(path string) string {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		trimmedPath = "."
	}
	absolutePath, err := filepath.Abs(trimmedPath)
	if err != nil {
		return trimmedPath
	}
	return absolutePath
}

func formatProjectLookupCommandError(path string, err error) error {
	if !errors.Is(err, errWorkspaceNotRegistered) {
		return err
	}
	return fmt.Errorf("%w: %s is not attached to a project", errWorkspaceNotRegistered, formatBindingCommandWorkspaceLabel(path))
}

func formatSessionRetargetCommandError(ctx context.Context, remote apicontract.ProjectViewService, err error) error {
	var lookupErr error
	presented := serverapi.PresentSessionRetargetFailure(brand.Command, err, func(id string) string {
		key, err := loadProjectKey(ctx, remote, id)
		if err != nil {
			lookupErr = fmt.Errorf("load Project key for %s: %w", id, err)
			return id
		}
		return key
	})
	if lookupErr != nil {
		return errors.Join(presented, lookupErr)
	}
	return presented
}
