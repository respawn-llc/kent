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
	ctx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	keys := make(map[string]string)
	var lookupErrors []error
	presented := serverapi.PresentSessionRetargetFailure(brand.Command, err, func(id string) string {
		if key, ok := keys[id]; ok {
			return key
		}
		key, err := loadProjectKey(ctx, remote, id)
		if err != nil {
			lookupErrors = append(lookupErrors, fmt.Errorf("load Project key for %s: %w", id, err))
			key = id
		}
		keys[id] = key
		return key
	})
	if len(lookupErrors) > 0 {
		return errors.Join(append([]error{presented}, lookupErrors...)...)
	}
	return presented
}
