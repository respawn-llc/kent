package main

import (
	"context"

	"core/shared/apicontract"
	projectpb "core/shared/protoapi/gen/kent/api/project"
)

func lookupCLIProjectWorkspacePath(ctx context.Context, remote apicontract.ProjectViewService, projectID, absPath string) (*projectpb.ProjectBinding, error) {
	ctx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	resolved, err := remote.ResolveProjectPath(ctx, &projectpb.ResolvePathRequest{
		Path: absPath, ProjectSelection: &projectpb.ResolvePathRequest_ProjectId{ProjectId: projectID},
	})
	return resolved.GetBinding(), err
}
