package workflowsvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	"core/server/metadata"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

func matchesFileDeleteSource(source, confirmed *pb.FileDeletePreviewResponse_Source) bool {
	return source.GetKind() == confirmed.GetKind() && bytes.Equal(source.GetFingerprint(), confirmed.GetFingerprint())
}

func deleteIncludesFile(mode pb.FileDeleteMode) (bool, error) {
	switch mode {
	case pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY:
		return false, nil
	case pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE:
		return true, nil
	default:
		return false, fmt.Errorf("invalid Workflow file deletion mode: %v", mode)
	}
}

func fileDeleteImpact(i workflowstore.LinkedWorkflowDeleteImpact) *pb.FileDeleteImpact {
	mode := pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY
	if i.DeleteFile {
		mode = pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE
	}
	return &pb.FileDeleteImpact{
		Mode: mode, LinkId: i.LinkID, ProjectId: i.ProjectID, WorkflowId: i.WorkflowID.String(), AppliedRevision: i.Version,
		TaskCount: i.TaskCount, CurrentNodeCount: i.CurrentNodeCount, PendingApprovalCount: i.PendingApprovalCount,
		OtherProjectCount: i.OtherProjectCount, DefaultReplacementCount: i.DefaultReplacementCount, SourcePath: metadata.OptionalString(i.Path),
	}
}

func fileDeleteBlockers(b workflowstore.LinkedWorkflowDeleteBlockers, taskBusy, sourceChanged bool) *pb.FileDeletePreviewResponse_Blockers {
	return &pb.FileDeletePreviewResponse_Blockers{
		ImpactChanged: b.ImpactChanged, CurrentNodes: b.CurrentNodes, PendingApprovals: b.PendingApprovals,
		DefaultRequired: b.DefaultRequired, TaskBusy: taskBusy, SourceChanged: sourceChanged,
	}
}

func (s *Service) PreviewProjectWorkflowFileDelete(ctx context.Context, req *pb.FileDeletePreviewRequest) (*pb.FileDeletePreviewResponse, error) {
	deleteFile, err := deleteIncludesFile(req.Mode)
	if err != nil {
		return nil, err
	}
	impact, err := s.store.PreviewLinkedWorkflowDelete(ctx, req.LinkId, deleteFile)
	if err != nil {
		return nil, err
	}
	source, _ := inspectWorkflowFileForDeletion(impact)
	return &pb.FileDeletePreviewResponse{Impact: fileDeleteImpact(impact), Blockers: fileDeleteBlockers(impact.Blockers(nil), false, false), Source: source}, nil
}

func (s *Service) DeleteProjectWorkflowFile(ctx context.Context, req *pb.FileDeleteRequest) (*pb.FileDeleteResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(ctx context.Context) (*pb.FileDeleteResponse, error) {
		return s.deleteProjectWorkflowFile(ctx, req)
	})
}

func (s *Service) deleteProjectWorkflowFile(ctx context.Context, req *pb.FileDeleteRequest) (*pb.FileDeleteResponse, error) {
	confirmed := req.ConfirmedImpact
	deleteFile, err := deleteIncludesFile(confirmed.GetMode())
	if err != nil {
		return nil, err
	}
	id, err := runtimeids.WorkflowIDFromProto(confirmed.WorkflowId)
	if err != nil {
		return nil, err
	}
	expected := workflowstore.LinkedWorkflowDeleteImpact{
		LinkID: confirmed.LinkId, ProjectID: confirmed.ProjectId, WorkflowID: id, Version: confirmed.AppliedRevision,
		TaskCount: confirmed.TaskCount, CurrentNodeCount: confirmed.CurrentNodeCount, PendingApprovalCount: confirmed.PendingApprovalCount,
		DeleteFile: deleteFile, Path: metadata.NullableString(confirmed.SourcePath),
		OtherProjectCount: confirmed.OtherProjectCount, DefaultReplacementCount: confirmed.DefaultReplacementCount,
	}
	ids, err := s.store.ListLinkedWorkflowTaskIDs(ctx, confirmed.GetLinkId())
	if err != nil {
		return nil, err
	}
	tasks := fileList(ids, func(id string) workflow.TaskID { return workflow.TaskID(id) })
	result := &pb.FileDeleteResponse{}
	err = s.taskMutations.RunMany(ctx, tasks, func(ctx context.Context) error {
		impact, err := s.store.PreviewLinkedWorkflowDelete(ctx, confirmed.GetLinkId(), deleteFile)
		if err != nil {
			return err
		}
		projected := fileDeleteImpact(impact)
		blockers := impact.Blockers(req.ReplacementDefault)
		blockers.ImpactChanged = expected != impact
		source, _ := inspectWorkflowFileForDeletion(impact)
		sourceChanged := source != nil && source.Kind != pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING && !matchesFileDeleteSource(source, req.ConfirmedSource)
		taskBusy := false
		for _, task := range tasks {
			if err := s.currentNodeExecution.EnsureTaskQuiescent(task); err != nil {
				if !errors.Is(err, workflowexecution.ErrTaskExecutionNotQuiescent) {
					return err
				}
				taskBusy = true
				break
			}
		}
		result.Preview = &pb.FileDeletePreviewResponse{Impact: projected, Blockers: fileDeleteBlockers(blockers, taskBusy, sourceChanged), Source: source}
		if blockers.Blocked() || taskBusy || sourceChanged {
			return nil
		}
		deleted, err := s.store.DeleteLinkedWorkflowTasks(ctx, impact, ids, req.ReplacementDefault)
		if err != nil {
			return err
		}
		if deleted.Blockers.Blocked() {
			result.Preview.Impact = fileDeleteImpact(deleted.Impact)
			result.Preview.Blockers = fileDeleteBlockers(deleted.Blockers, false, false)
			return nil
		}
		result.Deleted = true
		s.finalizeTaskAttentionResolution(deleted.TaskAttentionResolution)
		for _, taskID := range ids {
			s.publishProjectWorkflowEvent(ctx, impact.ProjectID, impact.WorkflowID, workflowcontract.EventResourceTask, workflowcontract.EventActionDeleted, taskID)
		}
		if source != nil {
			result.File = removeSelectedWorkflowFile(impact, source)
			s.publishProjectWorkflowEvent(ctx, impact.ProjectID, impact.WorkflowID, workflowcontract.EventResourceWorkflowLink, workflowcontract.EventActionUnlinked, impact.LinkID)
		}
		return nil
	})
	return result, err
}

func inspectWorkflowFileForDeletion(impact workflowstore.LinkedWorkflowDeleteImpact) (source *pb.FileDeletePreviewResponse_Source, removable bool) {
	if !impact.DeleteFile {
		return nil, false
	}
	if !impact.Path.Valid {
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING}, false
	}
	path := impact.Path.String
	file := readWorkflowFileAt(path, nil, nil)
	switch {
	case file.Source.Outcome == pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MISSING:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING}, false
	case file.id != nil && *file.id != impact.WorkflowID:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_REPLACEMENT}, false
	case file.Source.Path != path:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED, Diagnostic: new(fmt.Sprintf("Workflow source path %q now resolves to %q", path, file.Source.Path))}, false
	case file.id != nil:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_VERIFIED}, true
	}
	return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED,
		Diagnostic: file.Source.Diagnostic, Fingerprint: file.Base.GetFingerprint()}, file.permissions != nil
}

func removeSelectedWorkflowFile(impact workflowstore.LinkedWorkflowDeleteImpact, confirmed *pb.FileDeletePreviewResponse_Source) *pb.FileDeleteResponse_Completion {
	source, removable := confirmed, false
	if confirmed.Kind == pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_VERIFIED || confirmed.Kind == pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED {
		source, removable = inspectWorkflowFileForDeletion(impact)
	}
	switch source.Kind {
	case pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING:
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_ALREADY_GONE}
	case pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_REPLACEMENT:
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REPLACEMENT_KEPT}
	}
	failure := &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED, Diagnostic: source.Diagnostic}
	if !matchesFileDeleteSource(source, confirmed) {
		failure.Diagnostic = new("Workflow file changed before removal")
		return failure
	}
	if !removable {
		return failure
	}
	switch err := os.Remove(impact.Path.String); {
	case err == nil:
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_DELETED}
	case errors.Is(err, os.ErrNotExist):
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_ALREADY_GONE}
	default:
		failure.Diagnostic = fileDiagnostic(err)
		return failure
	}
}
