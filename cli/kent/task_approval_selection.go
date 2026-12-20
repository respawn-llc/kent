package main

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"buf.build/go/protovalidate"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/serverapi"
)

func writeWorkflowTaskApprovalSelectionError(stderr io.Writer, err error) bool {
	var selection *serverapi.WorkflowTaskApprovalSelectionError
	if !errors.As(err, &selection) {
		return false
	}
	details := selection.Details
	switch details.GetReason() {
	case taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_PENDING:
		fmt.Fprintln(stderr, "task has no pending Workflow Transition Approval")
	case taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_MATCH:
		fmt.Fprintf(stderr, "no pending Workflow Transition Approval matches%s\n", workflowTaskApprovalSelector(details))
		writeWorkflowTaskApprovalCandidates(stderr, details.Candidates)
	case taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_AMBIGUOUS:
		fmt.Fprintf(stderr, "multiple pending Workflow Transition Approvals match%s; select one with --transition and/or --from\n", workflowTaskApprovalSelector(details))
		writeWorkflowTaskApprovalCandidates(stderr, details.Candidates)
	case taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_LONGER_PENDING:
		fmt.Fprintln(stderr, "selected Workflow Transition Approval is no longer pending")
	default:
		return false
	}
	return true
}

func writeWorkflowTaskApprovalSelectorValidationError(stderr io.Writer, err error) bool {
	var validation *protovalidate.ValidationError
	if !errors.As(err, &validation) {
		return false
	}
	for _, violation := range validation.Violations {
		if violation.Proto.GetField() == nil {
			continue
		}
		for _, element := range violation.Proto.GetField().GetElements() {
			switch element.GetFieldName() {
			case "transition_key":
				fmt.Fprintln(stderr, "--transition must be a valid Workflow key")
				return true
			case "source_node_key":
				fmt.Fprintln(stderr, "--from must be a valid Workflow key")
				return true
			}
		}
	}
	return false
}

func workflowTaskApprovalSelector(details *taskpb.ApprovalSelectionDetails) string {
	flags := workflowTaskApprovalSelectorFlags(details.TransitionKey, details.SourceNodeKey)
	if len(flags) == 0 {
		return ""
	}
	return " for " + strings.Join(flags, " ")
}

func workflowTaskApprovalSelectorFlags(transitionKey, sourceNodeKey *string) []string {
	flags := make([]string, 0, 2)
	if transitionKey != nil {
		flags = append(flags, "--transition "+*transitionKey)
	}
	if sourceNodeKey != nil {
		flags = append(flags, "--from "+*sourceNodeKey)
	}
	return flags
}

func writeWorkflowTaskApprovalCandidates(
	stderr io.Writer,
	candidates []*taskpb.ApprovalSelectionCandidate,
) {
	selectors := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		flags := workflowTaskApprovalSelectorFlags(candidate.TransitionKey, candidate.SourceNodeKey)
		if len(flags) != 0 {
			selectors = append(selectors, strings.Join(flags, " "))
		}
	}
	sort.Strings(selectors)
	for _, selector := range selectors {
		fmt.Fprintf(stderr, "  %s\n", selector)
	}
}
