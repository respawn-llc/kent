package workflowsvc

import (
	"context"
	"strings"

	"core/server/chatcontext"
	"core/server/metadata"
	"core/server/workflow"
	"core/server/workflowconfig"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

// ApplyWorkflowFile observes the selected file once. A GUI edit supplies its
// rename information only for the exact bytes it installed.
func (s *Service) ApplyWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver, saved *workflowfile.SavedEdit, confirmation *workflowstore.WorkflowGraphSaveImpact) (workflowstore.FileApplyResult, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (workflowstore.FileApplyResult, error) {
		return s.applyWorkflowFile(owned, path, workspaceID, settings, saved, confirmation)
	})
}

func (s *Service) applyWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver, saved *workflowfile.SavedEdit, confirmation *workflowstore.WorkflowGraphSaveImpact) (workflowstore.FileApplyResult, error) {
	f, err := s.readSelectedWorkflowFile(ctx, path, workspaceID)
	if err != nil {
		return workflowstore.FileApplyResult{}, err
	}
	return s.applySelectedWorkflowFile(ctx, f, settings, saved, confirmation, nil)
}

func (s *Service) AttachWorkflowFile(ctx context.Context, projectID, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver) (workflowstore.FileApplyResult, error) {
	projectID = strings.TrimSpace(projectID)
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (workflowstore.FileApplyResult, error) {
		return s.attachWorkflowFile(owned, projectID, path, workspaceID, nil, settings)
	})
}

func (s *Service) attachWorkflowFile(ctx context.Context, projectID, path string, workspaceID *string, expected *runtimeids.WorkflowID, settings chatcontext.FixedRootWorkspaceResolver) (workflowstore.FileApplyResult, error) {
	f, err := s.readSelectedWorkflowFile(ctx, path, workspaceID)
	if err != nil {
		return workflowstore.FileApplyResult{}, err
	}
	if expected != nil {
		f.requireWorkflowID(*expected)
	}
	return s.applySelectedWorkflowFile(ctx, f, settings, nil, nil, &projectID)
}

func (f *WorkflowFileSelection) requireWorkflowID(id runtimeids.WorkflowID) {
	if f.Document != nil && f.Document.ID != id {
		f.Source.Outcome = workflowstore.FileSourceIdentityConflict
		f.Source.Diagnostic = metadata.WorkflowSourceConflict{Reason: metadata.SourceUUIDChanged, ID: id, Path: f.Source.Path, Claims: []runtimeids.WorkflowID{f.Document.ID}}
	}
}

func (s *Service) LocateWorkflowFile(ctx context.Context, id runtimeids.WorkflowID, path string, workspaceID *string) (workflowstore.FileSourceStatus, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (workflowstore.FileSourceStatus, error) {
		f, err := s.readSelectedWorkflowFile(owned, path, workspaceID)
		f.requireWorkflowID(id)
		if err != nil || f.Source.Diagnostic != nil {
			return f.Source, err
		}
		return s.store.LocateWorkflowFile(owned, f.applyRequest())
	})
}

func (s *Service) applySelectedWorkflowFile(ctx context.Context, f WorkflowFileSelection, settings chatcontext.FixedRootWorkspaceResolver, saved *workflowfile.SavedEdit, confirmation *workflowstore.WorkflowGraphSaveImpact, project *string) (workflowstore.FileApplyResult, error) {
	if f.Source.Diagnostic != nil {
		return workflowstore.FileApplyResult{Outcome: workflowstore.FileSourceError, Source: &f.Source}, nil
	}
	req := f.applyRequest()
	req.Confirmation, req.SavedEdit = confirmation, saved
	req.AttachProject = project
	req.ReadRoles = workflowFileRoleLoader(settings)
	id := req.Definition.ID
	result, err := runWorkflowGraphMutation(ctx, s, id, func(ctx context.Context) (workflowstore.FileApplyResult, error) {
		return s.store.ApplyWorkflowFile(ctx, req)
	})
	if result.Source == nil {
		result.Source = &f.Source
	}
	if result.Outcome == workflowstore.FileApplied {
		s.publishLinkedWorkflowEvent(ctx, id, workflowcontract.EventResourceWorkflow, workflowcontract.EventActionGraphSaved, id.String())
	}
	if link := result.Link; link != nil {
		s.publishProjectWorkflowEvent(ctx, link.ProjectID, id, workflowcontract.EventResourceWorkflowLink, workflowcontract.EventActionLinked, link.ID)
	}
	return result, err
}

func workflowFileRoleLoader(settings chatcontext.FixedRootWorkspaceResolver) func(*string) (workflow.RoleResolver, error) {
	return func(root *string) (workflow.RoleResolver, error) {
		app, err := settings.ReadSettings(root)
		if err != nil {
			return nil, err
		}
		return workflowconfig.Catalog{App: app}, nil
	}
}
