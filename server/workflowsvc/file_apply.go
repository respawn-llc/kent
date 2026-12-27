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
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

type workflowFileApplyOptions struct {
	project      *string
	confirmation *workflowstore.WorkflowGraphSaveImpact
	saved        *workflowfile.SavedEdit
}

func (s *Service) ApplyWorkflowFile(ctx context.Context, req *pb.FileApplyRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileApplyResponse, error) {
	return s.applyWorkflowFile(ctx, req.Selection, settings, workflowFileApplyOptions{confirmation: workflowFileConfirmation(req.Confirmation)})
}

func (s *Service) AttachWorkflowFile(ctx context.Context, req *pb.FileAttachRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileApplyResponse, error) {
	return s.applyWorkflowFile(ctx, req.Selection, settings, workflowFileApplyOptions{project: new(strings.TrimSpace(req.ProjectId))})
}

func (s *Service) applyWorkflowFile(ctx context.Context, selection *pb.FileSelection, settings chatcontext.FixedRootWorkspaceResolver, opts workflowFileApplyOptions) (*pb.FileApplyResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileApplyResponse, error) {
		path, workspace, err := s.workflowFilePath(owned, selection.Path, selection.WorkspaceId, opts.project)
		if err != nil {
			return nil, err
		}
		return workflowFileApplyResponse(s.applySelectedWorkflowFile(owned, readWorkflowFileAt(path, workspace, nil), settings, opts, nil))
	})
}

func (f *WorkflowFileSelection) requireWorkflowID(id runtimeids.WorkflowID) {
	if f.id != nil && *f.id != id {
		f.Source.Outcome = workflowstore.FileSourceIdentityConflict
		f.Source.Diagnostic = metadata.WorkflowSourceConflict{Reason: metadata.SourceUUIDChanged, ID: id, Path: f.Source.Path, Claims: []runtimeids.WorkflowID{*f.id}}
	}
}

func (s *Service) LocateWorkflowFile(ctx context.Context, req *pb.FileLocateRequest) (*pb.FileSourceStatus, error) {
	id, err := runtimeids.WorkflowIDFromProto(req.WorkflowId)
	if err != nil {
		return nil, err
	}
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileSourceStatus, error) {
		f, err := s.readSelectedWorkflowFile(owned, req.Selection.Path, req.Selection.WorkspaceId)
		f.requireWorkflowID(id)
		if err != nil || f.Source.Diagnostic != nil {
			return workflowFileSource(&f.Source), err
		}
		status, err := s.store.LocateWorkflowFile(owned, f.applyRequest())
		return workflowFileSource(&status), err
	})
}

func (s *Service) applySelectedWorkflowFile(ctx context.Context, f WorkflowFileSelection, settings chatcontext.FixedRootWorkspaceResolver, opts workflowFileApplyOptions, apply workflowstore.FileApply) (workflowstore.FileApplyResult, error) {
	if f.Source.Diagnostic != nil {
		return workflowstore.FileApplyResult{Outcome: workflowstore.FileSourceError, Source: &f.Source}, nil
	}
	req := f.applyRequest()
	req.Confirmation, req.SavedEdit, req.AttachProject = opts.confirmation, opts.saved, opts.project
	req.ReadRoles = workflowFileRoleLoader(settings)
	id := req.Definition.ID
	var result workflowstore.FileApplyResult
	var err error
	if apply == nil {
		result, err = runWorkflowGraphMutation(ctx, s, id, func(ctx context.Context) (workflowstore.FileApplyResult, error) {
			return s.store.ApplyWorkflowFile(ctx, req)
		})
	} else {
		result, err = apply(req)
	}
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
