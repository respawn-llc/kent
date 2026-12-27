package workflowsvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"core/server/metadata"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/workflowcontract"
	"google.golang.org/protobuf/proto"
)

func matchesFileDeleteSource(source, confirmed *pb.FileDeletePreviewResponse_Source) bool {
	return source.GetKind() == confirmed.GetKind() && bytes.Equal(source.GetFingerprint(), confirmed.GetFingerprint())
}

var fileDeleteModes = [...]pb.FileDeleteMode{
	workflowstore.DeleteWorkflowTasksOnly:    pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_ONLY,
	workflowstore.DeleteWorkflowTasksAndFile: pb.FileDeleteMode_FILE_DELETE_MODE_TASKS_AND_FILE,
}
var fileDeleteBlockers = [...]pb.FileDeleteBlockerKind{
	workflowstore.LinkedWorkflowDeleteImpactChanged:    pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_IMPACT_CHANGED,
	workflowstore.LinkedWorkflowDeleteCurrentNodes:     pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_CURRENT_NODES,
	workflowstore.LinkedWorkflowDeletePendingApprovals: pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_PENDING_APPROVALS,
	workflowstore.LinkedWorkflowDeleteDefaultRequired:  pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_DEFAULT_REQUIRED,
}

func workflowFileDeleteMode(mode pb.FileDeleteMode) (workflowstore.LinkedWorkflowDeleteMode, error) {
	index := slices.Index(fileDeleteModes[:], mode)
	if index <= 0 {
		return 0, fmt.Errorf("invalid Workflow file deletion mode: %v", mode)
	}
	return workflowstore.LinkedWorkflowDeleteMode(index), nil
}

func fileDeleteImpact(i workflowstore.LinkedWorkflowDeleteImpact) *pb.FileDeleteImpact {
	return &pb.FileDeleteImpact{
		Mode: fileDeleteModes[i.Mode], LinkId: i.LinkID, ProjectId: i.ProjectID, WorkflowId: i.WorkflowID.String(), AppliedRevision: i.Version,
		TaskCount: i.TaskCount, CurrentNodeCount: i.CurrentNodeCount, PendingApprovalCount: i.PendingApprovalCount,
		OtherProjectCount: i.OtherProjectCount, DefaultReplacementCount: i.DefaultReplacementCount, SourcePath: metadata.OptionalString(i.Path),
	}
}

func projectFileDeleteBlockers(blockers []workflowstore.LinkedWorkflowDeleteBlocker) []*pb.FileDeletePreviewResponse_Blocker {
	return fileList(blockers, func(b workflowstore.LinkedWorkflowDeleteBlocker) *pb.FileDeletePreviewResponse_Blocker {
		return &pb.FileDeletePreviewResponse_Blocker{Kind: fileDeleteBlockers[b.Kind], Count: b.Count}
	})
}

func (s *Service) PreviewProjectWorkflowFileDelete(ctx context.Context, req *pb.FileDeletePreviewRequest) (*pb.FileDeletePreviewResponse, error) {
	mode, err := workflowFileDeleteMode(req.Mode)
	if err != nil {
		return nil, err
	}
	impact, err := s.store.PreviewLinkedWorkflowDelete(ctx, req.LinkId, mode)
	if err != nil {
		return nil, err
	}
	return &pb.FileDeletePreviewResponse{Impact: fileDeleteImpact(impact), Blockers: projectFileDeleteBlockers(impact.Blockers(nil)), Source: inspectWorkflowFileForDeletion(impact)}, nil
}

func (s *Service) DeleteProjectWorkflowFile(ctx context.Context, req *pb.FileDeleteRequest) (*pb.FileDeleteResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(ctx context.Context) (*pb.FileDeleteResponse, error) {
		return s.deleteProjectWorkflowFile(ctx, req)
	})
}

func (s *Service) deleteProjectWorkflowFile(ctx context.Context, req *pb.FileDeleteRequest) (*pb.FileDeleteResponse, error) {
	confirmed := req.ConfirmedImpact
	mode, err := workflowFileDeleteMode(confirmed.GetMode())
	if err != nil {
		return nil, err
	}
	ids, err := s.store.ListLinkedWorkflowTaskIDs(ctx, confirmed.LinkId)
	if err != nil {
		return nil, err
	}
	tasks := make([]workflow.TaskID, len(ids))
	for i, id := range ids {
		tasks[i] = workflow.TaskID(id)
	}
	result := &pb.FileDeleteResponse{}
	err = s.taskMutations.RunMany(ctx, tasks, func(ctx context.Context) error {
		impact, err := s.store.PreviewLinkedWorkflowDelete(ctx, confirmed.LinkId, mode)
		if err != nil {
			return err
		}
		blockers := projectFileDeleteBlockers(impact.Blockers(req.ReplacementDefault))
		projected := fileDeleteImpact(impact)
		if !proto.Equal(confirmed, projected) {
			blockers = append(blockers, &pb.FileDeletePreviewResponse_Blocker{Kind: pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_IMPACT_CHANGED, Count: 1})
		}
		source := inspectWorkflowFileForDeletion(impact)
		if source != nil && source.Kind != pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING && !matchesFileDeleteSource(source, req.ConfirmedSource) {
			blockers = append(blockers, &pb.FileDeletePreviewResponse_Blocker{Kind: pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_SOURCE_CHANGED, Count: 1})
		}
		for _, task := range tasks {
			if err := s.currentNodeExecution.EnsureTaskQuiescent(task); err != nil {
				if !errors.Is(err, workflowexecution.ErrTaskExecutionNotQuiescent) {
					return err
				}
				blockers = append(blockers, &pb.FileDeletePreviewResponse_Blocker{Kind: pb.FileDeleteBlockerKind_FILE_DELETE_BLOCKER_KIND_TASK_BUSY, Count: 1})
				break
			}
		}
		result.Preview = &pb.FileDeletePreviewResponse{Impact: projected, Blockers: blockers, Source: source}
		if len(blockers) > 0 {
			return nil
		}
		deleted, err := s.store.DeleteLinkedWorkflowTasks(ctx, impact, ids, req.ReplacementDefault)
		if err != nil {
			return err
		}
		result.Preview.Impact, result.Preview.Blockers, result.Deleted = fileDeleteImpact(deleted.Impact), projectFileDeleteBlockers(deleted.Blockers), deleted.Deleted
		if deleted.Deleted {
			s.finalizeTaskAttentionResolution(deleted.TaskAttentionResolution)
			for _, taskID := range ids {
				s.publishProjectWorkflowEvent(ctx, impact.ProjectID, impact.WorkflowID, workflowcontract.EventResourceTask, workflowcontract.EventActionDeleted, taskID)
			}
			if source != nil {
				result.File = removeSelectedWorkflowFile(deleted.Impact, source)
				s.publishProjectWorkflowEvent(ctx, impact.ProjectID, impact.WorkflowID, workflowcontract.EventResourceWorkflowLink, workflowcontract.EventActionUnlinked, impact.LinkID)
			}
		}
		return nil
	})
	return result, err
}

func inspectWorkflowFileForDeletion(impact workflowstore.LinkedWorkflowDeleteImpact) *pb.FileDeletePreviewResponse_Source {
	if impact.Mode != workflowstore.DeleteWorkflowTasksAndFile {
		return nil
	}
	if !impact.Path.Valid {
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING}
	}
	path := impact.Path.String
	file := readWorkflowFileAt(path, nil, nil)
	switch {
	case file.Source.Outcome == workflowstore.FileSourceMissing:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING}
	case file.id != nil && *file.id != impact.WorkflowID:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_REPLACEMENT}
	case file.Source.Path != path:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED, Diagnostic: new(fmt.Sprintf("Workflow source path %q now resolves to %q", path, file.Source.Path))}
	case file.id != nil:
		return &pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_VERIFIED}
	}
	source := pb.FileDeletePreviewResponse_Source{Kind: pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED, Diagnostic: fileDiagnostic(file.Source.Diagnostic)}
	if file.Base != nil {
		source.Fingerprint = file.Base.Fingerprint
	}
	return &source
}

func removeSelectedWorkflowFile(impact workflowstore.LinkedWorkflowDeleteImpact, confirmed *pb.FileDeletePreviewResponse_Source) *pb.FileDeleteResponse_Completion {
	source := confirmed
	if confirmed.Kind == pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_VERIFIED || confirmed.Kind == pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED {
		source = inspectWorkflowFileForDeletion(impact)
	}
	switch source.Kind {
	case pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING:
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_ALREADY_GONE}
	case pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_REPLACEMENT:
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REPLACEMENT_KEPT}
	}
	if !matchesFileDeleteSource(source, confirmed) {
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED, Diagnostic: new("Workflow file changed before removal")}
	}
	if source.Kind == pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED && source.Fingerprint == nil {
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED, Diagnostic: source.Diagnostic}
	}
	err := os.Remove(impact.Path.String)
	if errors.Is(err, os.ErrNotExist) {
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_ALREADY_GONE}
	}
	if err != nil {
		return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED, Diagnostic: fileDiagnostic(err)}
	}
	return &pb.FileDeleteResponse_Completion{Outcome: pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_DELETED}
}
