package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func resolveProjectID(ctx context.Context, remote apicontract.ProjectViewService, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	if !protoapi.IsShortProjectID(selector) {
		return selector, nil
	}
	return resolveProjectIDPrefix(ctx, remote, selector)
}

func resolveProjectIDPrefix(ctx context.Context, remote apicontract.ProjectViewService, selector string) (string, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	response, err := remote.ResolveProjectIDPrefix(rpcCtx, &projectpb.ResolveIDPrefixRequest{Prefix: selector})
	if errors.Is(err, serverapi.ErrProjectIDPrefixAmbiguous) {
		return "", presentProjectIDPrefixAmbiguity(selector)
	}
	if err != nil {
		return "", err
	}
	return response.ProjectId, nil
}

func presentProjectIDPrefixAmbiguity(prefix string) error {
	return fmt.Errorf("project ID %q matches multiple projects; use a longer ID from `kent project list --json`", prefix)
}

func projectListID(id string, projects []clientui.ProjectSummary) string {
	if !slices.ContainsFunc(projects, func(project clientui.ProjectSummary) bool { return project.ProjectID == id }) {
		return id
	}
	for length := runtimeids.MinimumProjectIDPrefixLength; length < len(id); length++ {
		prefix := id[:length]
		if !slices.ContainsFunc(projects, func(other clientui.ProjectSummary) bool {
			return other.ProjectID != id && strings.HasPrefix(other.ProjectID, prefix)
		}) {
			return prefix
		}
	}
	return id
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
			names = append(names, fmt.Sprintf("%q (%s)", project.DisplayName, projectListID(project.ProjectID, projects)))
		}
	}
	if len(names) == 0 {
		names = append(names, "run `kent project list` to see the current projects")
	}
	return fmt.Errorf("multiple projects use %q: %s. %s", ambiguous.CanonicalRoot, strings.Join(names, ", "), selectionHint)
}

const rerunWithProject = "Rerun this command with --project <id> to select the target project"
