package main

import (
	"context"

	"core/shared/apicontract"
	projectpb "core/shared/protoapi/gen/kent/api/project"
)

func lookupCLIProjectWorkspacePath(ctx context.Context, remote apicontract.ProjectViewService, projectID, absPath string) (*projectpb.ProjectWorkspaceCatalogSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	resp, err := remote.GetProjectWorkspace(ctx, &projectpb.GetProjectWorkspaceRequest{
		ProjectId: projectID,
		Selector:  &projectpb.GetProjectWorkspaceRequest_WorkspacePath{WorkspacePath: absPath},
	})
	if err != nil {
		return nil, err
	}
	return resp.GetWorkspace(), nil
}
