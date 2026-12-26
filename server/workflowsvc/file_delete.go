package workflowsvc

import (
	"context"
	"errors"
	"fmt"
	"os"

	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowfile"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

type ProjectWorkflowFileDeletePreview struct {
	Impact   workflowstore.LinkedWorkflowDeleteImpact
	Blockers []workflowstore.LinkedWorkflowDeleteBlocker
	Source   *WorkflowFileDeleteSource
}

type ProjectWorkflowFileDeleteRequest struct {
	Confirmed          ProjectWorkflowFileDeletePreview
	ReplacementDefault *string
}

type ProjectWorkflowFileDeleteResult struct {
	ProjectWorkflowFileDeletePreview
	Deleted bool
	File    *WorkflowFileDeleteCompletion
}

type WorkflowFileDeleteSourceKind = pb.FileDeleteSourceKind

const (
	WorkflowFileDeleteVerified    = pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_VERIFIED
	WorkflowFileDeleteMissing     = pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_MISSING
	WorkflowFileDeleteReplacement = pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_REPLACEMENT
	WorkflowFileDeleteUnverified  = pb.FileDeleteSourceKind_FILE_DELETE_SOURCE_KIND_UNVERIFIED
)

type WorkflowFileDeleteSource struct {
	Kind       WorkflowFileDeleteSourceKind
	Diagnostic error
}

const (
	WorkflowFileDeleted         = pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_DELETED
	WorkflowFileAlreadyGone     = pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_ALREADY_GONE
	WorkflowFileReplacementKept = pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REPLACEMENT_KEPT
	WorkflowFileRemovalFailed   = pb.FileDeleteOutcome_FILE_DELETE_OUTCOME_REMOVAL_FAILED
)

type WorkflowFileDeleteCompletion struct {
	Outcome    pb.FileDeleteOutcome
	Diagnostic error
}

func (s *Service) PreviewProjectWorkflowFileDelete(ctx context.Context, linkID string, mode workflowstore.LinkedWorkflowDeleteMode) (ProjectWorkflowFileDeletePreview, error) {
	impact, err := s.store.PreviewLinkedWorkflowDelete(ctx, linkID, mode)
	if err != nil {
		return ProjectWorkflowFileDeletePreview{}, err
	}
	preview := ProjectWorkflowFileDeletePreview{Impact: impact, Blockers: impact.Blockers(nil)}
	if mode == workflowstore.DeleteWorkflowTasksAndFile {
		source, _, err := s.inspectWorkflowFileForDeletion(ctx, impact)
		preview.Source = &source
		return preview, err
	}
	return preview, nil
}

func (s *Service) DeleteProjectWorkflowFile(ctx context.Context, req ProjectWorkflowFileDeleteRequest) (ProjectWorkflowFileDeleteResult, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(ctx context.Context) (ProjectWorkflowFileDeleteResult, error) {
		return s.deleteProjectWorkflowFile(ctx, req)
	})
}

func (s *Service) deleteProjectWorkflowFile(ctx context.Context, req ProjectWorkflowFileDeleteRequest) (result ProjectWorkflowFileDeleteResult, err error) {
	confirmed := req.Confirmed.Impact
	ids, err := s.store.ListLinkedWorkflowTaskIDs(ctx, confirmed.LinkID)
	if err != nil {
		return result, err
	}
	tasks := make([]workflow.TaskID, len(ids))
	for i, id := range ids {
		tasks[i] = workflow.TaskID(id)
	}
	err = s.taskMutations.RunMany(ctx, tasks, func(ctx context.Context) error {
		preview, err := s.PreviewProjectWorkflowFileDelete(ctx, confirmed.LinkID, confirmed.Mode)
		if err != nil {
			return err
		}
		preview.Blockers = preview.Impact.Blockers(req.ReplacementDefault)
		if !confirmed.Matches(preview.Impact) {
			preview.Blockers = append(preview.Blockers, workflowstore.LinkedWorkflowDeleteBlocker{Kind: workflowstore.LinkedWorkflowDeleteImpactChanged, Count: 1})
		}
		if preview.Source != nil && preview.Source.Kind != WorkflowFileDeleteMissing && (req.Confirmed.Source == nil || req.Confirmed.Source.Kind != preview.Source.Kind) {
			preview.Blockers = append(preview.Blockers, workflowstore.LinkedWorkflowDeleteBlocker{Kind: workflowstore.LinkedWorkflowDeleteSourceChanged, Count: 1})
		}
		for _, task := range tasks {
			if err := s.currentNodeExecution.EnsureTaskQuiescent(task); err != nil {
				if !errors.Is(err, workflowexecution.ErrTaskExecutionNotQuiescent) {
					return err
				}
				preview.Blockers = append(preview.Blockers, workflowstore.LinkedWorkflowDeleteBlocker{Kind: workflowstore.LinkedWorkflowDeleteTaskBusy, Count: 1})
				break
			}
		}
		result.ProjectWorkflowFileDeletePreview = preview
		if len(preview.Blockers) > 0 {
			return nil
		}
		deleted, err := s.store.DeleteLinkedWorkflowTasks(ctx, preview.Impact, ids, req.ReplacementDefault)
		if err != nil {
			return err
		}
		result.Impact, result.Blockers, result.Deleted = deleted.Impact, deleted.Blockers, deleted.Deleted
		if deleted.Deleted {
			s.finalizeTaskAttentionResolution(deleted.TaskAttentionResolution)
			for _, taskID := range ids {
				s.publishProjectWorkflowEvent(ctx, confirmed.ProjectID, confirmed.WorkflowID, workflowcontract.EventResourceTask, workflowcontract.EventActionDeleted, taskID)
			}
			if preview.Source != nil {
				result.File = new(s.removeSelectedWorkflowFile(ctx, deleted.Impact, preview.Source.Kind))
				s.publishProjectWorkflowEvent(ctx, confirmed.ProjectID, confirmed.WorkflowID, workflowcontract.EventResourceWorkflowLink, workflowcontract.EventActionUnlinked, confirmed.LinkID)
			}
		}
		return nil
	})
	return result, err
}

func (s *Service) inspectWorkflowFileForDeletion(ctx context.Context, impact workflowstore.LinkedWorkflowDeleteImpact) (WorkflowFileDeleteSource, bool, error) {
	if impact.SourcePath == nil {
		return WorkflowFileDeleteSource{Kind: WorkflowFileDeleteMissing}, false, nil
	}
	path := *impact.SourcePath
	file, err := s.readSelectedWorkflowFile(ctx, path, nil)
	if err != nil {
		return WorkflowFileDeleteSource{}, false, err
	}
	if file.Source.Outcome == workflowstore.FileSourceMissing {
		return WorkflowFileDeleteSource{Kind: WorkflowFileDeleteMissing}, false, nil
	}
	var id runtimeids.WorkflowID
	if file.Document != nil {
		id = file.Document.ID
	} else if file.Base != nil {
		headerID, err := workflowfile.DecodeIdentity(file.Base.Bytes)
		if err == nil {
			id = headerID
		}
	}
	if !id.IsZero() && id != impact.WorkflowID {
		return WorkflowFileDeleteSource{Kind: WorkflowFileDeleteReplacement}, false, nil
	}
	if file.Source.Path != path {
		return WorkflowFileDeleteSource{Kind: WorkflowFileDeleteUnverified, Diagnostic: fmt.Errorf("Workflow source path %q now resolves to %q", path, file.Source.Path)}, false, nil
	}
	if id == impact.WorkflowID {
		return WorkflowFileDeleteSource{Kind: WorkflowFileDeleteVerified}, true, nil
	}
	return WorkflowFileDeleteSource{Kind: WorkflowFileDeleteUnverified, Diagnostic: file.Source.Diagnostic}, file.regular, nil
}

func (s *Service) removeSelectedWorkflowFile(ctx context.Context, impact workflowstore.LinkedWorkflowDeleteImpact, confirmed WorkflowFileDeleteSourceKind) WorkflowFileDeleteCompletion {
	switch confirmed {
	case WorkflowFileDeleteMissing:
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileAlreadyGone}
	case WorkflowFileDeleteReplacement:
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileReplacementKept}
	}
	source, removable, err := s.inspectWorkflowFileForDeletion(ctx, impact)
	if err != nil {
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileRemovalFailed, Diagnostic: err}
	}
	switch source.Kind {
	case WorkflowFileDeleteMissing:
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileAlreadyGone}
	case WorkflowFileDeleteReplacement:
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileReplacementKept}
	}
	if !removable || source.Kind == WorkflowFileDeleteUnverified && confirmed != WorkflowFileDeleteUnverified {
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileRemovalFailed, Diagnostic: source.Diagnostic}
	}
	err = os.Remove(*impact.SourcePath)
	if errors.Is(err, os.ErrNotExist) {
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileAlreadyGone}
	}
	if err != nil {
		return WorkflowFileDeleteCompletion{Outcome: WorkflowFileRemovalFailed, Diagnostic: err}
	}
	return WorkflowFileDeleteCompletion{Outcome: WorkflowFileDeleted}
}
