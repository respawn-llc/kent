package workflowsvc

import (
	"cmp"
	"errors"
	"maps"
	"slices"

	"core/server/metadata"
	"core/server/workflow"
	"core/server/workflowstore"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
)

func fileDiagnostic(err error) *string {
	if err == nil {
		return nil
	}
	return new(err.Error())
}

func workflowFileSource(v *workflowstore.FileSourceStatus) *pb.FileSourceStatus {
	if v == nil {
		return nil
	}
	out := &pb.FileSourceStatus{Path: v.Path, Outcome: fileSourceOutcomes[v.Outcome], Revision: v.Revision,
		AppliedRevision: v.AppliedRevision, Diagnostic: fileDiagnostic(v.Diagnostic)}
	var conflict metadata.WorkflowSourceConflict
	if errors.As(v.Diagnostic, &conflict) {
		out.Conflict = new(fileSourceConflicts[conflict.Reason])
	}
	return out
}

var fileSourceConflicts = map[metadata.SourceConflictReason]pb.FileSourceStatus_Conflict{
	metadata.SourceUUIDChanged:     pb.FileSourceStatus_CONFLICT_CHANGED_UUID,
	metadata.SourceUUIDAtOtherPath: pb.FileSourceStatus_CONFLICT_UUID_AT_OTHER_PATH,
	metadata.SourceMultipleClaims:  pb.FileSourceStatus_CONFLICT_MULTIPLE_CLAIMS,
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

func fileValidation(def workflow.Definition, results map[workflow.ValidationContext]workflow.ValidationResult) ([]*pb.FileValidationResult, error) {
	contexts := slices.Sorted(maps.Keys(results))
	modes, err := workflowValidationResults(def.ID, contexts, results)
	if err != nil || len(modes) == 0 {
		return nil, err
	}
	locations := map[string]*pb.FileValidationLocation{}
	for _, group := range def.NodeGroups {
		locations[group.ID] = &pb.FileValidationLocation{Group: new(string(group.Key))}
	}
	for _, node := range def.Nodes {
		locations[string(workflow.NodeIDOf(node))] = &pb.FileValidationLocation{Node: new(string(workflow.NodeKey(node)))}
	}
	for _, transition := range def.TransitionGroups {
		locations[string(transition.ID)] = &pb.FileValidationLocation{Transition: new(string(transition.TransitionID))}
	}
	for _, branch := range def.Edges {
		locations[string(branch.ID)] = &pb.FileValidationLocation{
			Transition: locations[string(branch.TransitionGroupID)].Transition, Branch: new(string(branch.Key)),
		}
	}
	out := make([]*pb.FileValidationResult, len(modes))
	for i, mode := range modes {
		out[i] = &pb.FileValidationResult{Mode: mode.Mode, Valid: mode.Result.Valid}
		for j, issue := range mode.Result.Errors {
			entry := &pb.FileValidationResult_Issue{Diagnostic: issue,
				Location: cmp.Or(locations[issue.GetEdgeId()], locations[issue.GetNodeId()], locations[issue.GetTransitionGroupId()])}
			if at := results[contexts[i]].Errors[j].ParameterIndex; at != nil {
				entry.ParameterIndex = new(uint32(*at))
			}
			for _, id := range issue.RelatedIds {
				if location := locations[id]; location != nil {
					entry.Related = append(entry.Related, location)
				}
			}
			issue.NodeId, issue.EdgeId, issue.TransitionGroupId, issue.RelatedIds = nil, nil, nil, nil
			if issue.Details != nil {
				entry.Provider = locations[issue.Details.GetProviderEdgeId()]
				issue.Details.ProviderEdgeId = nil
			}
			out[i].Errors = append(out[i].Errors, entry)
		}
	}
	return out, nil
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

func workflowFileApplyResponse(v workflowstore.FileApplyResult, err error) (*pb.FileApplyResponse, error) {
	out := &pb.FileApplyResponse{Source: workflowFileSource(v.Source)}
	if err == nil {
		out.Apply, err = fileApplyResult(v)
	}
	return out, err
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
	out.ValidationResults, err = fileValidation(v.Graph.Definition, v.Graph.ValidationResults)
	return out, err
}
