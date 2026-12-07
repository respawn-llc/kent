package projectview

import (
	"fmt"
	"math"
	"time"

	"core/server/metadata"
	"core/server/registry"
	"core/shared/clientui"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"
	"core/shared/textutil"

	"google.golang.org/protobuf/types/known/timestamppb"
)

func projectSummaryToGenerated(summary clientui.ProjectSummary) (*projectpb.ProjectSummary, error) {
	availability, err := protoapi.ProjectAvailabilityToProto(summary.Availability)
	if err != nil {
		return nil, err
	}
	sessionCount, err := nonNegativeInt32(summary.SessionCount, "project session count")
	if err != nil {
		return nil, err
	}
	return &projectpb.ProjectSummary{
		ProjectId:    summary.ProjectID,
		ProjectKey:   summary.ProjectKey,
		DisplayName:  summary.DisplayName,
		RootPath:     summary.RootPath,
		Availability: availability,
		SessionCount: sessionCount,
		UpdatedAt:    timestamppb.New(summary.UpdatedAt),
	}, nil
}

func projectHomeSummaryToGenerated(summary serverapi.ProjectHomeSummary) (*projectpb.ProjectHomeSummary, error) {
	availability, err := protoapi.ProjectAvailabilityToProto(clientui.ProjectAvailability(summary.PrimaryWorkspace.Availability))
	if err != nil {
		return nil, err
	}
	taskCount, err := nonNegativeInt32(summary.TaskCount, "project task count")
	if err != nil {
		return nil, err
	}
	attentionCount, err := nonNegativeInt32(summary.AttentionCount, "project attention count")
	if err != nil {
		return nil, err
	}
	workflowCount, err := nonNegativeInt32(summary.WorkflowCount, "project workflow count")
	if err != nil {
		return nil, err
	}
	project := &projectpb.ProjectHomeSummary{
		ProjectId:   summary.ProjectID,
		ProjectKey:  summary.ProjectKey,
		DisplayName: summary.DisplayName,
		PrimaryWorkspace: &projectpb.ProjectHomeWorkspaceSummary{
			WorkspaceId:  summary.PrimaryWorkspace.WorkspaceID,
			DisplayName:  summary.PrimaryWorkspace.DisplayName,
			RootPath:     summary.PrimaryWorkspace.RootPath,
			Availability: availability,
			IsPrimary:    summary.PrimaryWorkspace.IsPrimary,
			UpdatedAt:    timestamppb.New(time.UnixMilli(summary.PrimaryWorkspace.UpdatedAtUnixMs)),
		},
		DefaultWorkflowValid: summary.DefaultWorkflowValid,
		UpdatedAt:            timestamppb.New(time.UnixMilli(summary.UpdatedAtUnixMs)),
		TaskCount:            taskCount,
		AttentionCount:       attentionCount,
		WorkflowCount:        workflowCount,
	}
	if summary.DefaultWorkflowID != nil {
		workflowID := summary.DefaultWorkflowID.String()
		workflowName := summary.DefaultWorkflowName
		project.DefaultWorkflowId = &workflowID
		project.DefaultWorkflowName = &workflowName
	}
	return project, nil
}

func BindingToProto(binding metadata.Binding) (*projectpb.ProjectBinding, error) {
	availability, err := protoapi.ProjectAvailabilityToProto(clientui.ProjectAvailability(binding.WorkspaceStatus))
	if err != nil {
		return nil, err
	}
	return &projectpb.ProjectBinding{
		ProjectId:       binding.ProjectID,
		ProjectKey:      binding.ProjectKey,
		ProjectName:     binding.ProjectName,
		WorkspaceId:     binding.WorkspaceID,
		CanonicalRoot:   binding.CanonicalRoot,
		WorkspaceName:   binding.WorkspaceName,
		WorkspaceStatus: availability,
	}, nil
}

func projectMutationBindingToGenerated(binding metadata.Binding) (*projectpb.ProjectMutationBinding, error) {
	availability, err := protoapi.ProjectAvailabilityToProto(clientui.ProjectAvailability(binding.WorkspaceStatus))
	if err != nil {
		return nil, err
	}
	return &projectpb.ProjectMutationBinding{
		ProjectId:       binding.ProjectID,
		ProjectKey:      binding.ProjectKey,
		ProjectName:     binding.ProjectName,
		WorkspaceId:     binding.WorkspaceID,
		WorkspaceName:   binding.WorkspaceName,
		WorkspaceStatus: availability,
	}, nil
}

func projectWorkspaceCatalogRowToGenerated(workspace metadata.ProjectWorkspaceCatalogRow) *projectpb.ProjectWorkspaceCatalogSummary {
	return &projectpb.ProjectWorkspaceCatalogSummary{
		WorkspaceId: workspace.WorkspaceID,
		DisplayName: workspace.DisplayName,
		RootPath:    workspace.CanonicalRoot,
		IsDefault:   workspace.IsDefault,
	}
}

func projectWorkspaceSelectorFromGenerated(selector *projectpb.ProjectWorkspaceSelector) serverapi.ProjectWorkspaceSelector {
	if value, selected := selector.Selector.(*projectpb.ProjectWorkspaceSelector_WorkspaceId); selected {
		return serverapi.NewProjectWorkspaceSelectorForID(value.WorkspaceId)
	}
	return serverapi.NewProjectWorkspaceSelectorForRoot(selector.Selector.(*projectpb.ProjectWorkspaceSelector_WorkspaceRoot).WorkspaceRoot)
}

func projectWorkspaceGetSelectorFromGenerated(request *projectpb.GetProjectWorkspaceRequest) serverapi.ProjectWorkspaceSelector {
	if value, selected := request.Selector.(*projectpb.GetProjectWorkspaceRequest_WorkspaceId); selected {
		return serverapi.NewProjectWorkspaceSelectorForID(value.WorkspaceId)
	}
	return serverapi.NewProjectWorkspaceSelectorForRoot(request.Selector.(*projectpb.GetProjectWorkspaceRequest_WorkspaceRoot).WorkspaceRoot)
}

func sessionPageToGenerated(page metadata.SessionPage, runtime *registry.RuntimeRegistry) (*projectpb.SessionPageSuccess, error) {
	category, err := protoapi.SessionCategoryToProto(page.Category)
	if err != nil {
		return nil, err
	}
	success := &projectpb.SessionPageSuccess{
		ProjectId: page.ProjectID,
		Category:  category,
		Sessions:  make([]*projectpb.SessionSummary, 0, len(page.Sessions)),
	}
	for _, summary := range page.Sessions {
		summaryCategory, err := protoapi.SessionCategoryToProto(summary.Category)
		if err != nil {
			return nil, err
		}
		session := &projectpb.SessionSummary{
			SessionId: summary.SessionID.String(),
			ShortId:   protoapi.SessionShortIDToProto(summary.ShortID),
			Category:  summaryCategory,
			Name:      textutil.Pointer(summary.Name),
			FirstPromptPreview: textutil.Pointer(
				summary.FirstPromptPreview,
			),
			UpdatedAt: timestamppb.New(summary.UpdatedAt),
			Status:    runtime.SessionCatalogStatus(summary.SessionID),
		}
		success.Sessions = append(success.Sessions, session)
	}
	if page.NextOffset != nil {
		nextOffset, err := nonNegativeInt32(*page.NextOffset, "session next offset")
		if err != nil {
			return nil, err
		}
		success.NextOffset = &nextOffset
	}
	return success, nil
}

func nonNegativeInt32(value int, field string) (int32, error) {
	if value < 0 || value > math.MaxInt32 {
		return 0, fmt.Errorf("%s %d is outside int32 range", field, value)
	}
	return int32(value), nil
}
