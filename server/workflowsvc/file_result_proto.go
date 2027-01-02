package workflowsvc

import (
	"cmp"
	"errors"
	"maps"
	"slices"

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

func fileCandidateDiagnostic(err error) *pb.FileCandidateDiagnostic {
	if err == nil {
		return nil
	}
	var issue workflowstore.FileGraphIssue
	if errors.As(err, &issue) {
		return &pb.FileCandidateDiagnostic{Issue: &pb.FileCandidateDiagnostic_Graph{Graph: &pb.FileGraphIssue{
			Reason: fileGraphIssueReasons[issue.Reason],
			Node:   (*string)(issue.Node), Transition: (*string)(issue.Transition), ReferencedKey: (*string)(issue.ReferencedKey),
			Input: issue.Input, InvalidKind: (*string)(issue.Kind), Branch: branchRef(issue.Branch), Provider: branchRef(issue.Provider),
		}}}
	}
	var invalid workflowstore.FileAuthoredNodeIssues
	if errors.As(err, &invalid) {
		authored := &pb.FileAuthoredNodeIssues{}
		for _, issue := range invalid {
			authored.Issues = append(authored.Issues, &pb.FileAuthoredNodeIssues_Issue{
				Node: string(*issue.NodeKey), FieldName: issue.FieldName, Code: fileAuthoredNodeIssueCodes[issue.Code],
				NodeKind: (*string)(issue.NodeKind), CompletionMode: issue.CompletionMode,
			})
		}
		return &pb.FileCandidateDiagnostic{Issue: &pb.FileCandidateDiagnostic_AuthoredNodes{AuthoredNodes: authored}}
	}
	return &pb.FileCandidateDiagnostic{Issue: &pb.FileCandidateDiagnostic_Diagnostic{Diagnostic: err.Error()}}
}

var fileGraphIssueReasons = map[workflowstore.FileGraphReason]pb.FileGraphIssueReason{
	workflowstore.FileUnknownGroup:        pb.FileGraphIssueReason_FILE_GRAPH_ISSUE_REASON_UNKNOWN_GROUP,
	workflowstore.FileUnknownJoinProvider: pb.FileGraphIssueReason_FILE_GRAPH_ISSUE_REASON_UNKNOWN_JOIN_PROVIDER,
	workflowstore.FileUnknownSource:       pb.FileGraphIssueReason_FILE_GRAPH_ISSUE_REASON_UNKNOWN_SOURCE,
	workflowstore.FileUnknownTarget:       pb.FileGraphIssueReason_FILE_GRAPH_ISSUE_REASON_UNKNOWN_TARGET,
	workflowstore.FileInvalidNodeKind:     pb.FileGraphIssueReason_FILE_GRAPH_ISSUE_REASON_INVALID_NODE_KIND,
}

var fileAuthoredNodeIssueCodes = map[workflow.ValidationErrorCode]pb.FileAuthoredNodeIssueCode{
	workflow.CodeInapplicableNodeField:     pb.FileAuthoredNodeIssueCode_FILE_AUTHORED_NODE_ISSUE_CODE_INAPPLICABLE_FIELD,
	workflow.CodeNonAgentCompletionMode:    pb.FileAuthoredNodeIssueCode_FILE_AUTHORED_NODE_ISSUE_CODE_NON_AGENT_COMPLETION_MODE,
	workflow.CodeUnsupportedCompletionMode: pb.FileAuthoredNodeIssueCode_FILE_AUTHORED_NODE_ISSUE_CODE_UNSUPPORTED_COMPLETION_MODE,
}

func branchRef(key *workflow.BranchKey) *pb.FileBranchKey {
	if key == nil {
		return nil
	}
	return fileBranchKey(string(key.Transition), string(key.Branch))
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
}

var fileReferenceReasons = map[workflowstore.FileReferenceReason]pb.FileReferenceReason{
	workflowstore.FileFanoutIdentity:     pb.FileReferenceReason_FILE_REFERENCE_REASON_FANOUT_IDENTITY,
	workflowstore.FileBranchIdentity:     pb.FileReferenceReason_FILE_REFERENCE_REASON_BRANCH_IDENTITY,
	workflowstore.FileUnknownFanout:      pb.FileReferenceReason_FILE_REFERENCE_REASON_UNKNOWN_FANOUT,
	workflowstore.FileSavedSession:       pb.FileReferenceReason_FILE_REFERENCE_REASON_SAVED_SESSION,
	workflowstore.FileMissingJoinValue:   pb.FileReferenceReason_FILE_REFERENCE_REASON_MISSING_JOIN_VALUE,
	workflowstore.FileParameterCollision: pb.FileReferenceReason_FILE_REFERENCE_REASON_PARAMETER_COLLISION,
}

func (f WorkflowFileSelection) applyResponse(v workflowstore.FileApplyResult, err error) (*pb.FileApplyResponse, error) {
	out := &pb.FileApplyResponse{Source: f.Source}
	if err = f.observeRevision(v.Source, err); err != nil {
		return out, err
	}
	if f.Source.Diagnostic != nil {
		out.Apply = &pb.FileApplyResult{Outcome: pb.FileApplyOutcome_FILE_APPLY_OUTCOME_SOURCE_ERROR}
		return out, nil
	}
	out.Apply, err = fileApplyResult(v)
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
			out.CandidateDiagnostics = append(out.CandidateDiagnostics, fileCandidateDiagnostic(b.CandidateError))
		case b.FileReference != nil:
			r := b.FileReference
			ref := &pb.FileApplyResult_ReferenceConflict{Reason: fileReferenceReasons[r.Reason], TaskId: r.TaskID.String(), SessionId: r.SessionID,
				NodeId: (*string)(r.NodeID), Parameter: r.Parameter,
				Transition: (*string)(r.Transition), Destination: (*string)(r.Destination)}
			ref.Branch = branchRef(r.Branch)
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
