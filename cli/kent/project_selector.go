package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"core/shared/apicontract"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func resolveProjectID(ctx context.Context, remote apicontract.ProjectViewService, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	if id, err := runtimeids.ParseCanonicalUUIDv4(selector, "Project ID"); err == nil {
		return id.String(), nil
	}
	if !protoapi.IsProjectKey(selector) {
		return "", fmt.Errorf("invalid Project selector %q; use a Project key from `kent project list` or a full UUID", selector)
	}
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	response, err := remote.ResolveProjectKey(rpcCtx, &projectpb.ResolveKeyRequest{ProjectKey: selector})
	if errors.Is(err, serverapi.ErrProjectNotFound) {
		return "", fmt.Errorf("Project key %q was not found; run `kent project list` to see available keys: %w", selector, err)
	}
	if err != nil {
		return "", err
	}
	return response.ProjectId, nil
}

func loadProjectKey(ctx context.Context, remote apicontract.ProjectViewService, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	project, err := remote.GetProjectEdit(ctx, &projectpb.ProjectEditGetRequest{ProjectId: id})
	if err != nil {
		return "", err
	}
	return project.ProjectKey, nil
}

func projectKeyForGuidance(ctx context.Context, remote apicontract.ProjectViewService, id string, stderr io.Writer) string {
	key, err := loadProjectKey(ctx, remote, id)
	if err != nil {
		fmt.Fprintf(stderr, "Could not load the Project key: %v\n", err)
		return "<project>"
	}
	return key
}

func presentWorkspaceAmbiguity(ctx context.Context, remote apicontract.ProjectViewService, err error, selectionHint string) error {
	ambiguous, ok := serverapi.AsWorkspaceBindingAmbiguous(err)
	if !ok {
		return err
	}
	projects, lookupErr := loadProjectList(ctx, remote)
	if lookupErr != nil {
		return fmt.Errorf("multiple projects use %q. %s. Could not load project names: %w", ambiguous.CanonicalRoot, selectionHint, lookupErr)
	}
	var names []string
	for _, project := range projects {
		if slices.Contains(ambiguous.ProjectIDs, project.ProjectID) {
			names = append(names, fmt.Sprintf("%q (%s)", project.DisplayName, project.ProjectKey))
		}
	}
	if len(names) == 0 {
		names = append(names, "run `kent project list` to see the current projects")
	}
	return fmt.Errorf("multiple projects use %q: %s. %s", ambiguous.CanonicalRoot, strings.Join(names, ", "), selectionHint)
}

const rerunWithProject = "Rerun this command with --project <project> to select the target Project"
