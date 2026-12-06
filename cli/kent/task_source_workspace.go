package main

import (
	"context"

	"core/shared/apicontract"
	projectpb "core/shared/protoapi/gen/kent/api/project"
)

func lookupCLIProjectWorkspacePath(ctx context.Context, remote apicontract.ProjectViewService, projectID, absPath string) (*projectpb.ProjectBinding, error) {
	ctx, cancel := context.WithTimeout(ctx, workflowCommandTimeout)
	defer cancel()
	resp, err := remote.ResolveProjectPath(ctx, &projectpb.ResolvePathRequest{ProjectId: &projectID, Path: absPath})
	if err != nil {
		return nil, err
	}
	return resp.GetBinding(), nil
}
