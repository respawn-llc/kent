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
	var retargetErr *serverapi.SessionRetargetError
	if !errors.As(err, &retargetErr) {
		return err
	}
	projects, lookupErr := loadProjectList(ctx, remote)
	presented := serverapi.PresentSessionRetargetFailure(brand.Command, err, func(id string) string {
		for _, project := range projects {
			if project.ProjectID == id {
				return project.ProjectKey
			}
		}
		return "<project>"
	})
	if lookupErr != nil {
		return errors.Join(presented, fmt.Errorf("load Project keys: %w", lookupErr))
	}
	return presented
}
