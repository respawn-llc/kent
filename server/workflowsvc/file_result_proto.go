package workflowsvc

import (
	"fmt"
	"maps"
	"slices"

	"core/server/metadata"
	"core/server/workflow"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func fileDiagnostic(err error) *string {
	if err == nil {
		return nil
	}
	return new(err.Error())
}

func WorkflowFileSourceResponse(v *workflowstore.FileSourceStatus) *pb.FileSourceStatus {
	if v == nil {
		return nil
	}
	return &pb.FileSourceStatus{Path: v.Path, Outcome: fileSourceOutcomes[v.Outcome], Revision: v.Revision,
		AppliedRevision: v.AppliedRevision, Diagnostic: fileDiagnostic(v.Diagnostic)}
}

var fileSourceOutcomes = map[workflowstore.FileSourceOutcome]pb.FileSourceOutcome{
	workflowstore.FileSourceRead:             pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_READ,
	workflowstore.FileSourceUnapplied:        pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNAPPLIED,
	workflowstore.FileSourceMatching:         pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MATCHING,
	workflowstore.FileSourceAvailable:        pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_AVAILABLE,
	workflowstore.FileSourceIneligible:       pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_INELIGIBLE,
	workflowstore.FileSourceMissing:          pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MISSING,
	workflowstore.FileSourceUnreadable:       pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNREADABLE,
	workflowstore.FileSourceMalformed:        pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_MALFORMED,
	workflowstore.FileSourceUnsupported:      pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_UNSUPPORTED,
	workflowstore.FileSourceIdentityConflict: pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT,
}

func fileValidation(id *runtimeids.WorkflowID, results map[workflow.ValidationContext]workflow.ValidationResult) ([]*pb.ModeValidationResult, error) {
	return workflowValidationResults(id, slices.Sorted(maps.Keys(results)), results)
}

func WorkflowFileOpenResponse(v WorkflowFileOpenResult) (*pb.FileOpenResponse, error) {
	out := &pb.FileOpenResponse{Selection: &pb.FileSelection{Path: v.Source.Path, WorkspaceId: v.WorkspaceID},
		Source: WorkflowFileSourceResponse(&v.Source), ValidationRoot: v.ValidationRoot, CandidateDiagnostic: fileDiagnostic(v.CandidateError)}
	if v.Document == nil {
		return out, nil
	}
	draft, err := fileDraft(v.Document.Definition)
	if err != nil {
		return nil, err
	}
	out.Edit = &pb.FileDraftEdit{Base: fileBase(*v.Base), Draft: draft}
	out.ValidationResults, err = fileValidation(&v.Document.ID, v.ValidationResults)
	return out, err
}

var fileApplyOutcomes = map[workflowstore.ApplyOutcome]pb.FileApplyOutcome{
	workflowstore.FileApplied:        pb.FileApplyOutcome_FILE_APPLY_OUTCOME_APPLIED,
	workflowstore.FileAttached:       pb.FileApplyOutcome_FILE_APPLY_OUTCOME_ATTACHED,
	workflowstore.FileAlreadyApplied: pb.FileApplyOutcome_FILE_APPLY_OUTCOME_ALREADY_APPLIED,
	workflowstore.FileIneligible:     pb.FileApplyOutcome_FILE_APPLY_OUTCOME_INELIGIBLE,
	workflowstore.FileBlocked:        pb.FileApplyOutcome_FILE_APPLY_OUTCOME_BLOCKED,
	workflowstore.FileSourceError:    pb.FileApplyOutcome_FILE_APPLY_OUTCOME_SOURCE_ERROR,
}

var fileReferenceReasons = map[workflowstore.FileReferenceReason]pb.FileReferenceReason{
	workflowstore.FileFanoutIdentity:     pb.FileReferenceReason_FILE_REFERENCE_REASON_FANOUT_IDENTITY,
	workflowstore.FileBranchIdentity:     pb.FileReferenceReason_FILE_REFERENCE_REASON_BRANCH_IDENTITY,
	workflowstore.FileUnknownFanout:      pb.FileReferenceReason_FILE_REFERENCE_REASON_UNKNOWN_FANOUT,
	workflowstore.FileSavedSession:       pb.FileReferenceReason_FILE_REFERENCE_REASON_SAVED_SESSION,
	workflowstore.FileMissingJoinValue:   pb.FileReferenceReason_FILE_REFERENCE_REASON_MISSING_JOIN_VALUE,
	workflowstore.FileParameterCollision: pb.FileReferenceReason_FILE_REFERENCE_REASON_PARAMETER_COLLISION,
}

func WorkflowFileApplyResponse(v workflowstore.FileApplyResult) (*pb.FileApplyResponse, error) {
	result, err := fileApplyResult(v)
	return &pb.FileApplyResponse{Apply: result, Source: WorkflowFileSourceResponse(v.Source)}, err
}

func fileApplyResult(v workflowstore.FileApplyResult) (*pb.FileApplyResult, error) {
	out := &pb.FileApplyResult{Outcome: fileApplyOutcomes[v.Outcome], ConfirmationRequired: v.Graph.ConfirmationRequired}
	if v.Link != nil {
		out.Link = projectWorkflowLink(*v.Link)
	}
	if v.Outcome != workflowstore.FileApplied && v.Outcome != workflowstore.FileBlocked {
		return out, nil
	}
	var err error
	out.Impact, err = workflowGraphSaveImpact(v.Graph)
	if err != nil {
		return nil, err
	}
	var graphBlockers []workflowstore.WorkflowGraphSaveBlocker
	for _, b := range v.Graph.Blockers {
		switch {
		case b.CandidateError != nil:
			out.CandidateDiagnostics = append(out.CandidateDiagnostics, b.CandidateError.Error())
		case b.FileReference != nil:
			r := b.FileReference
			ref := &pb.FileApplyResult_ReferenceConflict{Reason: fileReferenceReasons[r.Reason], TaskId: string(r.TaskID), SessionId: r.SessionID,
				NodeId: (*string)(r.NodeID), Parameter: r.Parameter,
				Transition: (*string)(r.Transition), Destination: (*string)(r.Destination)}
			if r.Branch != nil {
				ref.Branch = fileBranchKey(string(r.Branch.Transition), string(r.Branch.Branch))
			}
			out.ReferenceConflicts = append(out.ReferenceConflicts, ref)
		default:
			graphBlockers = append(graphBlockers, b)
		}
	}
	out.GraphBlockers, err = workflowGraphSaveBlockers(graphBlockers)
	if err != nil {
		return nil, err
	}
	out.ValidationResults, err = fileValidation(nil, v.Graph.ValidationResults)
	return out, err
}

func WorkflowFileSaveResponse(v WorkflowFileSaveResult) (*pb.FileSaveResponse, error) {
	out := &pb.FileSaveResponse{Outcome: v.Outcome, Source: WorkflowFileSourceResponse(v.Source),
		ApplyDiagnostic: fileDiagnostic(v.ApplyError), CandidateDiagnostic: fileDiagnostic(v.CandidateError)}
	var id *runtimeids.WorkflowID
	if s := v.Saved; s != nil {
		id = &s.ID
		out.Saved = &pb.FileSaveResponse_Saved{Path: s.Path, WorkflowId: s.ID.String(), Revision: s.Revision, Base: fileBase(s.Base), Changed: s.Changed}
	}
	var err error
	if v.Apply != nil {
		out.Apply, err = fileApplyResult(*v.Apply)
		if err != nil {
			return nil, err
		}
	}
	out.ValidationResults, err = fileValidation(id, v.ValidationResults)
	return out, err
}

func WorkflowFilePageInput(v *pb.FilePageRequest) (offset, limit int) {
	return int(v.GetOffset()), int(v.GetLimit())
}

func ProjectWorkflowFilesInput(v *pb.ProjectFilesRequest) (projectID string, offset, limit int) {
	offset, limit = WorkflowFilePageInput(v.GetPage())
	return v.GetProjectId(), offset, limit
}

func DiscoverWorkflowFilesInput(v *pb.FileDiscoveryRequest) (scope *WorkflowDiscoveryWorkspace, offset, limit int) {
	offset, limit = WorkflowFilePageInput(v.GetPage())
	if w := v.GetWorkspace(); w != nil {
		scope = &WorkflowDiscoveryWorkspace{ProjectID: w.ProjectId, WorkspaceID: w.WorkspaceId}
	}
	return scope, offset, limit
}

func fileCatalog[T any](v WorkflowFilePage[T], entry func(T) *pb.FileCatalogEntry) (*pb.FileCatalogResponse, error) {
	out := &pb.FileCatalogResponse{Entries: fileList(v.Entries, entry)}
	if v.NextOffset != nil {
		offset := uint32(*v.NextOffset)
		if int(offset) != *v.NextOffset {
			return nil, fmt.Errorf("Workflow file page offset out of range: %d", *v.NextOffset)
		}
		out.NextOffset = &offset
	}
	return out, nil
}

func RecentWorkflowFilesResponse(v WorkflowFilePage[metadata.RecentWorkflowFile]) (*pb.FileCatalogResponse, error) {
	return fileCatalog(v, func(e metadata.RecentWorkflowFile) *pb.FileCatalogEntry {
		return &pb.FileCatalogEntry{Path: &e.Path, Name: e.Name}
	})
}

func DiscoveredWorkflowFilesResponse(v WorkflowFilePage[DiscoveredWorkflowFile]) (*pb.FileCatalogResponse, error) {
	return fileCatalog(v, func(e DiscoveredWorkflowFile) *pb.FileCatalogEntry {
		return &pb.FileCatalogEntry{Path: &e.Path, Filename: &e.Filename}
	})
}

func ProjectWorkflowFilesResponse(projectID string, v WorkflowFilePage[workflowstore.ProjectWorkflowFile]) (*pb.FileCatalogResponse, error) {
	return fileCatalog(v, func(e workflowstore.ProjectWorkflowFile) *pb.FileCatalogEntry {
		return &pb.FileCatalogEntry{Path: e.Path, Name: &e.Name, Link: &pb.ProjectWorkflowLink{Id: e.LinkID, ProjectId: projectID, WorkflowId: e.WorkflowID.String(), Default: e.IsDefault}}
	})
}
