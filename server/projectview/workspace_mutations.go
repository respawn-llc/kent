package projectview

import (
	"context"
	"errors"
	"strings"

	"core/server/operation"
	"core/server/sessionruntime"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"
)

func (s *Service) SetDefaultWorkspace(ctx context.Context, req *projectpb.SetDefaultWorkspaceRequest) (*projectpb.SetDefaultWorkspaceSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.SetDefaultWorkspaceSuccess, error) {
		return s.setDefaultWorkspace(scope.Context(), req)
	})
}

func (s *Service) setDefaultWorkspace(ctx context.Context, req *projectpb.SetDefaultWorkspaceRequest) (*projectpb.SetDefaultWorkspaceSuccess, error) {
	selector := projectWorkspaceSelectorFromGenerated(req.Workspace)
	binding, err := s.metadata.ResolveProjectWorkspaceSelector(ctx, req.ProjectId, selector)
	if err != nil {
		return nil, err
	}
	project, err := s.metadata.SetProjectDefaultWorkspaceAndGetSummary(ctx, req.ProjectId, binding.WorkspaceID)
	if err != nil {
		return nil, wrapWorkspaceMutationError(req.ProjectId, binding.WorkspaceID, err)
	}
	generated, err := projectHomeSummaryToGenerated(project)
	if err != nil {
		return nil, err
	}
	return &projectpb.SetDefaultWorkspaceSuccess{Project: generated}, nil
}

func (s *Service) UnlinkWorkspaceFromProject(ctx context.Context, req *projectpb.UnlinkWorkspaceRequest) (*projectpb.UnlinkWorkspaceSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.UnlinkWorkspaceSuccess, error) {
		return s.unlinkWorkspaceFromProject(scope.Context(), req)
	})
}

func (s *Service) unlinkWorkspaceFromProject(ctx context.Context, req *projectpb.UnlinkWorkspaceRequest) (*projectpb.UnlinkWorkspaceSuccess, error) {
	selector := projectWorkspaceSelectorFromGenerated(req.Workspace)
	workspaceID := selector.WorkspaceIDValue()
	if workspaceID == nil {
		binding, err := s.metadata.ResolveProjectWorkspaceSelector(ctx, req.ProjectId, selector)
		if err != nil {
			return nil, err
		}
		workspaceID = &binding.WorkspaceID
	}
	runtimeBlocker := func(ctx context.Context, sessionIDs []string) ([]serverapi.ProjectWorkspaceUnlinkBlocker, func(), error) {
		ids, err := sessionruntime.ParseSessionIDs(sessionIDs)
		if err != nil {
			return nil, nil, err
		}
		return withRuntimeBlockers(ctx, ids, s.workspaceActiveSessionBlockers, s.blockSessionStarts)
	}
	blockers, err := s.metadata.UnlinkProjectWorkspaceWithRuntimeBlockers(ctx, req.ProjectId, *workspaceID, nil, runtimeBlocker)
	if err != nil {
		return nil, wrapWorkspaceMutationError(req.ProjectId, *workspaceID, err)
	}
	resp := &projectpb.UnlinkWorkspaceSuccess{
		ProjectId:   strings.TrimSpace(req.ProjectId),
		WorkspaceId: *workspaceID,
		Blockers:    make([]*projectpb.WorkspaceUnlinkBlocker, 0, len(blockers)),
	}
	for _, blocker := range blockers {
		generated := &projectpb.WorkspaceUnlinkBlocker{Code: blocker.Code}
		if blocker.Count > 0 {
			count, conversionErr := nonNegativeInt32(blocker.Count, "workspace unlink blocker count")
			if conversionErr != nil {
				return nil, conversionErr
			}
			generated.Count = &count
		}
		resp.Blockers = append(resp.Blockers, generated)
	}
	return resp, nil
}

func wrapWorkspaceMutationError(projectID string, workspaceID string, err error) error {
	if err == nil {
		return nil
	}
	var conflict *serverapi.WorkspaceDetachConflictError
	if errors.As(err, &conflict) {
		return err
	}
	var mutation *serverapi.WorkspaceMutationError
	if errors.As(err, &mutation) {
		return err
	}
	return &serverapi.WorkspaceMutationError{
		ProjectID:   strings.TrimSpace(projectID),
		WorkspaceID: strings.TrimSpace(workspaceID),
		Cause:       err,
	}
}
