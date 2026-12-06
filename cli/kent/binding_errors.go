package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"core/shared/apicontract"
	"core/shared/clientui"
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

type attachProjectUnavailableError struct {
	message string
	cause   error
}

func (e attachProjectUnavailableError) Error() string { return e.message }
func (e attachProjectUnavailableError) Unwrap() error { return e.cause }

func formatAttachWorkspaceCommandError(ctx context.Context, remote apicontract.ProjectViewService, err error) error {
	if unavailable, ok := serverapi.AsProjectUnavailable(err); ok {
		project := "Project"
		key, keyErr := loadProjectKey(ctx, remote, unavailable.ProjectID)
		if keyErr != nil {
			slog.Debug("could not load Project key for attach diagnostic", "cause", err, "lookup_error", keyErr)
		} else {
			project = fmt.Sprintf("Project %q", key)
		}
		var message string
		switch unavailable.Availability {
		case clientui.ProjectAvailabilityMissing:
			message = fmt.Sprintf("%s root %q is missing. Rebind affected sessions from their new workspace roots.", project, unavailable.RootPath)
		case clientui.ProjectAvailabilityInaccessible:
			message = fmt.Sprintf("%s root %q is inaccessible. Restore access or rebind affected sessions from another workspace root.", project, unavailable.RootPath)
		default:
			message = fmt.Sprintf("%s root %q is unavailable.", project, unavailable.RootPath)
		}
		return attachProjectUnavailableError{message: message, cause: err}
	}
	return err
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
