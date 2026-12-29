package workflowstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"core/server/metadata/sqlitegen"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/shared/workflowcontract"
)

type CurrentNodeCompletionPlan struct {
	taskExecutionPlan
}

type PendingApprovalPlan struct {
	taskExecutionPlan
	handoff CompletionHandoff
}

func (s *Store) PlanCurrentNodeCompletion(ctx context.Context, request CurrentNodeCompletionRequest) (plan CurrentNodeCompletionPlan, resultErr error) {
	defer func() {
		reportWorkflowInvariantError(s.invariantPolicy, resultErr)
		if resultErr != nil {
			resultErr = session.DefinitelyUncommittedMutation(resultErr)
		}
	}()
	req, err := prepareCurrentNodeCompletionRequest(request)
	if err != nil {
		return plan, err
	}
	task, err := s.queries.GetTask(ctx, string(req.Source.TaskID))
	if err != nil {
		return plan, err
	}
	definition, record, err := s.GetDefinition(ctx, task.WorkflowID)
	if err != nil {
		return plan, err
	}
	if err := s.preflightInitialExecution(definition); err != nil {
		return plan, err
	}
	source, err := currentNodeDefinitionNode(definition, req.Source.NodeID)
	if err != nil {
		return plan, err
	}
	if !executableNodeKind(source.Kind()) {
		return plan, errors.New("current node is not executable")
	}
	current, err := s.currentNodeForReference(ctx, s.queries, req.Source)
	if err != nil {
		return plan, err
	}
	if pending, err := currentNodeHasPendingApproval(ctx, s.queries, current.Reference); err != nil {
		return plan, err
	} else if pending {
		return plan, ErrCurrentNodePendingApproval
	}
	group, targets, err := currentNodeCompletionTransition(definition, source, req.TransitionID)
	if err != nil {
		return plan, err
	}
	execution, result, err := s.planTransition(ctx, task, record, definition, source, current, group, targets, req.OutputValues, req.Commentary, nil)
	if err != nil {
		return plan, err
	}
	for _, input := range execution.contexts {
		result.AutomaticIntents = append(result.AutomaticIntents, CurrentNodeAutomaticIntent{
			CurrentNode: input.CurrentNode.Reference, NodeKind: input.Node.Kind,
		})
	}
	execution.completion = &result
	return CurrentNodeCompletionPlan{taskExecutionPlan: execution}, nil
}

func (s *Store) planTransition(
	ctx context.Context, task sqlitegen.TaskRecord, record WorkflowRecord, definition workflow.Definition,
	source workflow.Node, current workflow.CurrentNode, group workflow.TransitionGroup,
	targets []currentNodeCompletionTarget, values map[string]string, commentary string, approved *workflow.PendingApproval,
) (taskExecutionPlan, CurrentNodeCompletionResult, error) {
	var plan taskExecutionPlan
	var result CurrentNodeCompletionResult
	var joinWiring workflow.DerivedWiring
	for _, target := range targets {
		if source.Kind() == workflow.NodeKindJoin || target.Node.Kind() == workflow.NodeKindJoin {
			joinWiring = workflow.DeriveWiring(definition)
			break
		}
	}
	issues, err := s.currentNodeCompletionOutputIssues(ctx, joinWiring, definition, group, source, targets, current, values)
	if err != nil {
		return plan, result, err
	}
	if len(issues) != 0 {
		return plan, result, CompletionValidationError{Issues: issues}
	}
	var materialized transitionMaterialization
	var arrival *sqlitegen.UpdateTaskActiveFanoutBranchArrivalParams
	var before []sqlitegen.TaskActiveFanoutBranch
	if len(targets) == 1 && targets[0].Node.Kind() == workflow.NodeKindJoin {
		before, err = s.queries.ListTaskActiveFanoutBranches(ctx, string(current.Reference.TaskID))
		if err != nil {
			return plan, result, err
		}
		arrival = &sqlitegen.UpdateTaskActiveFanoutBranchArrivalParams{}
		materialized, err = s.planCurrentNodeJoinArrival(ctx, definition, joinWiring, current, targets[0].Edge, values, arrival, before)
	} else {
		materialized, err = s.planTransitionTargets(ctx, definition, source, current, group, targets, values, commentary, approved)
	}
	if err != nil {
		return plan, result, err
	}
	result.PendingApproval = materialized.pendingApproval
	result.Handoff, err = completionHandoff(definition, group, source, targets, materialized.targets)
	if err != nil {
		return plan, result, err
	}
	sources := []workflow.CurrentNode{current}
	if approved == nil {
		result.SessionReuseClassification, err = classifyCompletedSessionReuse(ctx, s.queries, definition, current, completionTargetEdges(targets))
		if err != nil {
			return plan, result, err
		}
		plan, err = s.planTaskExecution(ctx, task, record.Version, definition, sources, materialized.targets, nil)
	} else {
		plan, err = s.materializeTaskExecutionPlan(ctx, task, record, definition, sources, materialized.targets, nil)
	}
	if err != nil {
		return plan, result, err
	}
	plan.approval = approved
	plan.joinArrival = arrival
	plan.joinBefore = before
	plan.legacyFallbacks = materialized.legacyFallbacks
	return plan, result, nil
}

type transitionMaterialization struct {
	targets         []workflow.CurrentNode
	pendingApproval *workflow.PendingApproval
	legacyFallbacks []legacyContinuationSourceFallbackDetail
}

func (s *Store) planTransitionTargets(
	ctx context.Context, definition workflow.Definition, source workflow.Node, current workflow.CurrentNode,
	group workflow.TransitionGroup, targets []currentNodeCompletionTarget, values map[string]string,
	commentary string, approved *workflow.PendingApproval,
) (transitionMaterialization, error) {
	var result transitionMaterialization
	if len(targets) > 1 && current.Reference.IsBranchScoped() {
		return result, errors.New("nested fan-out current node completion is not supported")
	}
	wiring := workflow.DeriveWiringWithCatalog(definition, s.roleResolver)
	created := make([]workflow.CurrentNode, 0, len(targets))
	requiresApproval := false
	for i, target := range targets {
		key := currentNodeReferenceBranchKey(current.Reference)
		if approved != nil {
			key = currentNodeReferenceBranchKey(approved.Branches[i].Target.Reference)
		} else if len(targets) > 1 {
			branch := workflow.TransitionBranchKey(strings.TrimSpace(string(target.Edge.Key)))
			if branch == "" {
				return result, errors.New("fan-out transition branch key is required")
			}
			key = &branch
		}
		materialized, err := s.materializeCompletionTargetCurrentNode(ctx, definition, wiring, source, group, target, current, values, commentary, key)
		if err != nil {
			return result, err
		}
		if approved == nil && materialized.LegacyFallback != nil {
			checkLegacyContinuationSourceBeforeMutation(s.invariantPolicy, *materialized.LegacyFallback)
			result.legacyFallbacks = append(result.legacyFallbacks, *materialized.LegacyFallback)
		}
		created = append(created, materialized.CurrentNode)
		requiresApproval = requiresApproval || target.Edge.RequiresApproval
	}
	if approved == nil && requiresApproval {
		branches := make([]workflow.PendingApprovalBranch, len(targets))
		for i, target := range targets {
			branches[i] = target.approvalBranch(created[i].Reference, len(targets))
		}
		approval, err := newPendingApprovalWithBranches(current, group, workflow.NodeDisplayLabel(source), commentary, values, branches, s.now().UTC())
		if err != nil {
			return result, err
		}
		result.pendingApproval = &approval
	} else {
		result.targets = created
	}
	return result, nil
}

func completionHandoff(definition workflow.Definition, group workflow.TransitionGroup, source workflow.Node,
	targets []currentNodeCompletionTarget, created []workflow.CurrentNode,
) (CompletionHandoff, error) {
	destination := workflow.DisplayLabel(group.DisplayName, string(group.TransitionID))
	if len(targets) == 1 {
		target := targets[0].Node
		if target.Kind() == workflow.NodeKindJoin && len(created) == 1 {
			source = target
			var err error
			target, err = currentNodeDefinitionNode(definition, created[0].Reference.NodeID)
			if err != nil {
				return CompletionHandoff{}, err
			}
		}
		destination = workflow.NodeDisplayLabel(target)
	}
	return CompletionHandoff{SourceNodeDisplayName: workflow.NodeDisplayLabel(source), DestinationDisplayName: destination}, nil
}

func (s *Store) CommitCurrentNodeCompletion(ctx context.Context, prepared CurrentNodeCompletionPlan, sessions []PlannedCurrentNodeSession) (CurrentNodeCompletionOutcome, error) {
	if prepared.completion == nil {
		return CurrentNodeCompletionOutcome{}, session.DefinitelyUncommittedMutation(errors.New("current node completion plan is required"))
	}
	mutation, _, err := s.commitTaskExecution(ctx, prepared.taskExecutionPlan, sessions, taskExecutionComplete)
	if err != nil {
		return CurrentNodeCompletionOutcome{}, err
	}
	result := *prepared.completion
	result.Mutation = mutation
	outcome := CurrentNodeCompletionOutcome{CommitReceipt: session.CommitReceipt{Committed: true}, CurrentNodeCompletionResult: result}
	if len(mutation.Removed) != 0 {
		event := workflowcontract.Event{
			ProjectID: &prepared.task.ProjectID, WorkflowID: &prepared.task.WorkflowID,
			Resource: workflowcontract.EventResourceTask, Action: workflowcontract.EventActionCompleted,
			PrimaryEntityID: prepared.task.ID,
		}
		if err := s.PublishWorkflowEvent(ctx, event); err != nil {
			outcome.PostCommitDiagnostic = fmt.Errorf("publish current node task event: %w", err)
		}
	}
	return outcome, nil
}

func (s *Store) PlanPendingApproval(ctx context.Context, id workflow.ApprovalID) (prepared PendingApprovalPlan, resultErr error) {
	facts, err := pendingApprovalByID(ctx, s.queries, id)
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	defer func() {
		var validation CompletionValidationError
		var unavailable workflow.RetainedTargetUnavailableError
		if errors.As(resultErr, &validation) || errors.As(resultErr, &unavailable) || errors.Is(resultErr, sql.ErrNoRows) {
			resultErr = fmt.Errorf("%w: %w", &TaskContextSelectionRequiredError{TaskID: facts.Source.TaskID}, resultErr)
		}
	}()
	if err := s.requireTaskContextSelectionResolved(ctx, s.queries, facts.Source.TaskID); err != nil {
		return PendingApprovalPlan{}, err
	}
	task, err := s.queries.GetTask(ctx, string(facts.Source.TaskID))
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	definition, record, err := workflowDefinitionFromQueries(ctx, s.queries, task.WorkflowID)
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	approval, selected, err := newPendingApprovalResolver(definition).resolve(facts)
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	if !approval.ChoiceAvailable() {
		return PendingApprovalPlan{}, &TaskContextSelectionRequiredError{TaskID: approval.Source.TaskID}
	}
	current, err := s.currentNodeForReference(ctx, s.queries, approval.Source)
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	source, err := currentNodeDefinitionNode(definition, current.Reference.NodeID)
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	if len(selected) == 0 {
		return PendingApprovalPlan{}, errors.New("pending approval has no target branches")
	}
	if len(selected) == 1 {
		if err := validatePendingApprovalSequentialTarget(approval.Source, approval.Branches[0].Target.Reference); err != nil {
			return PendingApprovalPlan{}, err
		}
	} else if err := validatePendingApprovalFanoutTargets(approval.Source, approval.Branches); err != nil {
		return PendingApprovalPlan{}, err
	}
	plan, result, err := s.planTransition(ctx, task, record, definition, source, current, *approval.Transition.Group, selected, approval.OutputValues, approval.Commentary, &approval)
	if err != nil {
		return PendingApprovalPlan{}, err
	}
	return PendingApprovalPlan{taskExecutionPlan: plan, handoff: result.Handoff}, nil
}

func (s *Store) CommitPendingApproval(ctx context.Context, prepared PendingApprovalPlan, sessions []PlannedCurrentNodeSession) (PendingApprovalApplyResult, error) {
	if prepared.approval == nil {
		return PendingApprovalApplyResult{}, errors.New("pending approval plan is required")
	}
	mutation, attention, err := s.commitTaskExecution(ctx, prepared.taskExecutionPlan, sessions, taskExecutionApprove)
	if err != nil {
		return PendingApprovalApplyResult{}, err
	}
	return PendingApprovalApplyResult{
		Mutation: mutation, ResolvedApproval: *prepared.approval,
		Handoff: prepared.handoff, TaskAttentionResolution: attention,
	}, nil
}
