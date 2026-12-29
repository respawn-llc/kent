package workflowstore

import (
	"context"
	"database/sql"
	"errors"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
)

type transitionContractContextResolutionMode uint8

const (
	transitionContractContextResolutionRequired transitionContractContextResolutionMode = iota
	transitionContractContextResolutionDeferred
)

func (s *Store) planTransitionParameterContract(
	ctx context.Context,
	q *sqlitegen.Queries,
	definition workflow.Definition,
	edge workflow.Edge,
	source workflow.Node,
	target workflow.Node,
	currentSource *workflow.CurrentNode,
	transitionBranchKey *workflow.TransitionBranchKey,
	manualMoveContext bool,
	requireExecutionDescriptions bool,
	contextResolutionMode transitionContractContextResolutionMode,
) (workflow.TransitionParameterContract, error) {
	edgeCount := 0
	for _, candidate := range definition.Edges {
		if candidate.TransitionGroupID == edge.TransitionGroupID {
			edgeCount++
		}
	}
	request := workflow.NewTransitionParameterContractRequest(edge, source, target, edgeCount > 1, s.roleResolver)
	request.RequireExecutionDescriptions = requireExecutionDescriptions
	if !request.NeedsSessionSelection() {
		return workflow.PlanTransitionParameterContract(request)
	}
	if currentSource == nil {
		return workflow.TransitionParameterContract{}, nil
	}
	var retainedSelection *workflow.AgentExecutionSelection
	if contextResolutionMode == transitionContractContextResolutionDeferred &&
		currentSource.SessionID == nil && source.Kind() == workflow.NodeKindAgent &&
		transitionBranchKey == nil &&
		workflow.CanonicalContextSource(edge.ContextSource).Kind == workflow.ContextSourceImmediateSource {
		if currentSource.AgentExecutionSelection == nil {
			return workflow.TransitionParameterContract{}, errors.New("planned Agent source has no execution selection")
		}
		// This outgoing contract belongs to the Agent being planned. Its future
		// continuation reuses that Agent's materialized role, not a database row
		// that the enclosing cutover has not published yet.
		retainedSelection = currentSource.AgentExecutionSelection
	} else {
		contextResolution, err := resolveTransitionContext(
			ctx,
			q,
			definition,
			edge,
			currentSource.Reference.TaskID,
			currentSource,
			transitionBranchKey,
			source,
			target,
			manualMoveContext,
		)
		if err != nil {
			if contextResolutionMode != transitionContractContextResolutionDeferred ||
				(!errors.Is(err, sql.ErrNoRows) && !errors.Is(err, ErrManualMoveTransitionNotUsable)) {
				return workflow.TransitionParameterContract{}, err
			}
			contextResolution = transitionContextResolution{
				TargetSession: workflow.CreateTargetSessionIntent(),
				ActiveSource:  incomingTransitionActiveSource(currentSource),
			}
		}
		sessionID := contextResolution.targetSessionID()

		if sessionID != nil {
			policy, err := workflow.ResolveAssigneeSessionPolicy(workflow.AssigneeSessionPolicyRequest{
				ContextMode:           edge.ContextMode,
				ContextSource:         edge.ContextSource,
				TargetSessionResolved: true,
				FanoutBranch:          transitionBranchKey != nil,
			})
			if err != nil {
				return workflow.TransitionParameterContract{}, err
			}
			if policy == workflow.AssigneeSessionPolicyPreserve {
				selection, err := s.resolveRetainedSessionSelection(ctx, *sessionID)
				if err != nil {
					if contextResolutionMode != transitionContractContextResolutionDeferred || !errors.Is(err, sql.ErrNoRows) {
						return workflow.TransitionParameterContract{}, err
					}
				} else {
					retainedSelection = selection
				}
			}
		}
	}
	request.RetainedSession = retainedSelection
	return workflow.PlanTransitionParameterContract(request)
}
