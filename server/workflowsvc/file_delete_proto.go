package workflowsvc

import (
	"fmt"
	"slices"

	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

var fileDeleteModes = [...]pb.FileDeleteMode{
	workflowstore.DeleteWorkflowTasksOnly:    pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY,
	workflowstore.DeleteWorkflowTasksAndFile: pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE,
}
var fileDeleteBlockers = [...]pb.FileDeleteBlockerKind{
	workflowstore.LinkedWorkflowDeleteImpactChanged:    pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_IMPACT_CHANGED,
	workflowstore.LinkedWorkflowDeleteCurrentNodes:     pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_CURRENT_NODES,
	workflowstore.LinkedWorkflowDeletePendingApprovals: pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_PENDING_APPROVALS,
	workflowstore.LinkedWorkflowDeleteTaskBusy:         pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_TASK_BUSY,
	workflowstore.LinkedWorkflowDeleteDefaultRequired:  pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_DEFAULT_REQUIRED,
	workflowstore.LinkedWorkflowDeleteSourceChanged:    pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_SOURCE_CHANGED,
}

func workflowFileDeleteMode(mode pb.FileDeleteMode) (workflowstore.LinkedWorkflowDeleteMode, error) {
	index := slices.Index(fileDeleteModes[:], mode)
	if index <= 0 {
		return 0, fmt.Errorf("invalid Workflow file deletion mode: %v", mode)
	}
	return workflowstore.LinkedWorkflowDeleteMode(index), nil
}

func WorkflowFileDeletePreviewInput(v *pb.FileDeletePreviewRequest) (string, workflowstore.LinkedWorkflowDeleteMode, error) {
	mode, err := workflowFileDeleteMode(v.GetMode())
	return v.GetLinkId(), mode, err
}

func WorkflowFileDeletePreviewResponse(v ProjectWorkflowFileDeletePreview) *pb.FileDeletePreviewResponse {
	i := v.Impact
	out := &pb.FileDeletePreviewResponse{Impact: &pb.FileDeleteImpact{
		Mode: fileDeleteModes[i.Mode], LinkId: i.LinkID, ProjectId: i.ProjectID, WorkflowId: i.WorkflowID.String(), AppliedRevision: i.Version,
		TaskCount: i.TaskCount, CurrentNodeCount: i.CurrentNodeCount, PendingApprovalCount: i.PendingApprovalCount,
		OtherProjectCount: i.OtherProjectCount, DefaultReplacementCount: i.DefaultReplacementCount, SourcePath: i.SourcePath,
	}, Blockers: fileList(v.Blockers, func(b workflowstore.LinkedWorkflowDeleteBlocker) *pb.FileDeletePreviewResponse_Blocker {
		return &pb.FileDeletePreviewResponse_Blocker{Kind: fileDeleteBlockers[b.Kind], Count: b.Count}
	})}
	if v.Source != nil {
		out.Source = &pb.FileDeletePreviewResponse_Source{Kind: v.Source.Kind, Diagnostic: fileDiagnostic(v.Source.Diagnostic)}
	}
	return out
}

func WorkflowFileDeleteInput(v *pb.FileDeleteRequest) (ProjectWorkflowFileDeleteRequest, error) {
	i := v.GetConfirmedImpact()
	mode, err := workflowFileDeleteMode(i.GetMode())
	if err != nil {
		return ProjectWorkflowFileDeleteRequest{}, err
	}
	id, err := runtimeids.WorkflowIDFromProto(i.WorkflowId)
	if err != nil {
		return ProjectWorkflowFileDeleteRequest{}, err
	}
	out := ProjectWorkflowFileDeleteRequest{ReplacementDefault: v.ReplacementDefault, Confirmed: ProjectWorkflowFileDeletePreview{
		Impact: workflowstore.LinkedWorkflowDeleteImpact{
			Mode: mode, LinkID: i.LinkId, ProjectID: i.ProjectId, WorkflowID: id, Version: i.AppliedRevision,
			TaskCount: i.TaskCount, CurrentNodeCount: i.CurrentNodeCount, PendingApprovalCount: i.PendingApprovalCount,
			OtherProjectCount: i.OtherProjectCount, DefaultReplacementCount: i.DefaultReplacementCount, SourcePath: i.SourcePath,
		},
	}}
	if kind := v.ConfirmedSourceKind; kind != nil {
		switch *kind {
		case WorkflowFileDeleteVerified, WorkflowFileDeleteMissing, WorkflowFileDeleteReplacement, WorkflowFileDeleteUnverified:
			out.Confirmed.Source = &WorkflowFileDeleteSource{Kind: *kind}
		default:
			return ProjectWorkflowFileDeleteRequest{}, fmt.Errorf("invalid confirmed Workflow file identity: %v", *kind)
		}
	}
	return out, nil
}

func WorkflowFileDeleteResponse(v ProjectWorkflowFileDeleteResult) *pb.FileDeleteResponse {
	out := &pb.FileDeleteResponse{Preview: WorkflowFileDeletePreviewResponse(v.ProjectWorkflowFileDeletePreview), Deleted: v.Deleted}
	if v.File != nil {
		out.File = &pb.FileDeleteResponse_Completion{Outcome: v.File.Outcome, Diagnostic: fileDiagnostic(v.File.Diagnostic)}
	}
	return out
}
