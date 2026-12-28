package workflowstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/shared/runtimeids"
)

type TaskSessionAssociationRequest struct {
	SessionID    runtimeids.SessionID
	CurrentNode  workflow.CurrentNodeReference
	AssociatedAt time.Time
}

type TaskSessionAssociation struct {
	SessionID    runtimeids.SessionID
	CurrentNode  workflow.CurrentNodeReference
	AssociatedAt time.Time
}

// ErrSessionNotCurrentWorkflowNode means that a retained Task-owned Session is
// not the Session of a currently executable workflow node. It is an ordinary
// retained-session state, not a data-integrity failure.
var ErrSessionNotCurrentWorkflowNode = errors.New("session is not bound to a current workflow node")

func (s *Store) AssociateTaskSession(ctx context.Context, req TaskSessionAssociationRequest) (TaskSessionAssociation, error) {
	normalized, err := normalizeTaskSessionAssociationRequest(req)
	if err != nil {
		return TaskSessionAssociation{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TaskSessionAssociation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := bindSessionToTask(ctx, q, normalized); err != nil {
		return TaskSessionAssociation{}, err
	}
	if err := upsertTaskSessionAssociation(ctx, q, normalized); err != nil {
		return TaskSessionAssociation{}, err
	}
	if err := tx.Commit(); err != nil {
		return TaskSessionAssociation{}, err
	}
	return taskSessionAssociationFromRequest(normalized), nil
}

func bindSessionToTask(ctx context.Context, q *sqlitegen.Queries, req TaskSessionAssociationRequest) error {
	bound, err := q.BindSessionToTask(ctx, sqlitegen.BindSessionToTaskParams{
		TaskID:    sql.NullString{String: string(req.CurrentNode.TaskID), Valid: true},
		SessionID: req.SessionID.String(),
	})
	if err != nil {
		return err
	}
	if bound != 1 {
		return errors.New("session cannot be bound to task")
	}
	return nil
}

func upsertTaskSessionAssociation(ctx context.Context, q *sqlitegen.Queries, req TaskSessionAssociationRequest) error {
	nodeID, err := runtimeids.GraphEntityIDBlob(string(req.CurrentNode.NodeID))
	if err != nil {
		return err
	}
	if branchKey, branchScoped := req.CurrentNode.TransitionBranchKey(); branchScoped {
		return q.UpsertBranchSessionWorkflowNodeAssociation(ctx, sqlitegen.UpsertBranchSessionWorkflowNodeAssociationParams{
			SessionID:           req.SessionID.String(),
			NodeID:              nodeID,
			TransitionBranchKey: sql.NullString{String: string(branchKey), Valid: true},
			AssociatedAtUnixMs:  req.AssociatedAt.UnixMilli(),
		})
	}
	return q.UpsertSerialSessionWorkflowNodeAssociation(ctx, sqlitegen.UpsertSerialSessionWorkflowNodeAssociationParams{
		SessionID:          req.SessionID.String(),
		NodeID:             nodeID,
		AssociatedAtUnixMs: req.AssociatedAt.UnixMilli(),
	})
}

func taskSessionAssociationFromRequest(req TaskSessionAssociationRequest) TaskSessionAssociation {
	return TaskSessionAssociation{
		SessionID:    req.SessionID,
		CurrentNode:  req.CurrentNode,
		AssociatedAt: req.AssociatedAt,
	}
}

func (s *Store) CountTaskSessions(ctx context.Context, taskID workflow.TaskID) (int64, error) {
	if strings.TrimSpace(string(taskID)) == "" {
		return 0, errors.New("task id is required")
	}
	return s.queries.CountTaskSessions(ctx, sql.NullString{String: string(taskID), Valid: true})
}

func (s *Store) TaskIDForSession(ctx context.Context, sessionID runtimeids.SessionID) (*workflow.TaskID, error) {
	if sessionID.IsZero() {
		return nil, errors.New("session id is required")
	}
	if _, err := s.metadata.ResolvePersistedSession(ctx, sessionID.String()); err != nil {
		return nil, fmt.Errorf("resolve persisted Session %q: %w", sessionID, err)
	}
	return s.taskIDForSessionOwnership(ctx, sessionID)
}

func (s *Store) taskIDForSessionOwnership(ctx context.Context, sessionID runtimeids.SessionID) (*workflow.TaskID, error) {
	rawTaskID, err := s.metadata.WorkflowTaskIDForSession(ctx, sessionID.String())
	if err != nil {
		return nil, err
	}
	if rawTaskID == nil {
		return nil, nil
	}
	taskID := workflow.TaskID(*rawTaskID)
	return &taskID, nil
}

func (s *Store) LatestTaskSessionForNode(ctx context.Context, currentNode workflow.CurrentNodeReference) (TaskSessionAssociation, error) {
	return latestTaskSessionForNode(ctx, s.queries, currentNode)
}

// loadSessionReuseAssociations resolves bounded retained provenance through
// the same transaction-bound query owner as Current Node completion.
func loadSessionReuseAssociations(
	ctx context.Context,
	q *sqlitegen.Queries,
	references []workflow.CurrentNodeReference,
) ([]workflow.SessionReuseAssociation, error) {
	associations := make([]workflow.SessionReuseAssociation, 0, len(references))
	lookupCtx := sqlitegen.WithExpectedNoRows(ctx)
	for _, reference := range references {
		association, err := latestTaskSessionForNode(lookupCtx, q, reference)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		associations = append(associations, workflow.SessionReuseAssociation{
			SessionID:   association.SessionID,
			CurrentNode: association.CurrentNode,
		})
	}
	return associations, nil
}

// ResolveCurrentSessionStartContext resolves prompt state only from direct
// Session ownership, the matching Current Node, and the latest definition.
// Discarded execution history is not an input.
func (s *Store) ResolveCurrentSessionStartContext(ctx context.Context, sessionID runtimeids.SessionID) (CurrentNodeStartContext, error) {
	currentNode, err := s.ResolveCurrentSessionNode(ctx, sessionID)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	if currentNode == nil {
		return CurrentNodeStartContext{}, ErrSessionNotCurrentWorkflowNode
	}
	return s.resolveCurrentNodeStartContext(ctx, *currentNode)
}

func (s *Store) ResolveCurrentSessionNode(ctx context.Context, sessionID runtimeids.SessionID) (*workflow.CurrentNode, error) {
	if sessionID.IsZero() {
		return nil, errors.New("session id is required")
	}
	taskID, err := s.taskIDForSessionOwnership(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if taskID == nil {
		return nil, nil
	}
	currentNodes, err := s.ListCurrentNodes(ctx, *taskID)
	if err != nil {
		return nil, err
	}
	var currentNode *workflow.CurrentNode
	for i := range currentNodes {
		if currentNodes[i].SessionID == nil || *currentNodes[i].SessionID != sessionID {
			continue
		}
		if currentNode != nil {
			return nil, fmt.Errorf("session %q is bound to multiple current nodes for task %q", sessionID, *taskID)
		}
		currentNode = &currentNodes[i]
	}
	if currentNode == nil {
		return nil, nil
	}
	association, err := s.LatestTaskSessionForNode(ctx, currentNode.Reference)
	if err != nil {
		return nil, fmt.Errorf("resolve current session node association: %w", err)
	}
	if association.SessionID != sessionID {
		return nil, fmt.Errorf("current node %v is associated with session %q, want %q", currentNode.Reference, association.SessionID, sessionID)
	}
	return currentNode, nil
}

// ValidateCurrentNodeSessionBinding proves that a volatile exact workflow
// scope still belongs to the Task-owned Session and its exact Current Node.
// It intentionally reads no Run history or execution snapshot.
func (s *Store) ValidateCurrentNodeSessionBinding(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	reference workflow.CurrentNodeReference,
) error {
	if sessionID.IsZero() {
		return errors.New("session id is required")
	}
	if err := reference.Validate(); err != nil {
		return err
	}
	taskID, err := s.taskIDForSessionOwnership(ctx, sessionID)
	if err != nil {
		return err
	}
	if taskID == nil || *taskID != reference.TaskID {
		return ErrSessionNotCurrentWorkflowNode
	}
	currentNode, err := s.currentNodeForReference(ctx, s.queries, reference)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionNotCurrentWorkflowNode
	}
	if err != nil {
		return err
	}
	if currentNode.SessionID == nil || *currentNode.SessionID != sessionID {
		return ErrSessionNotCurrentWorkflowNode
	}
	association, err := s.LatestTaskSessionForNode(ctx, reference)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionNotCurrentWorkflowNode
	}
	if err != nil {
		return err
	}
	if association.SessionID != sessionID || !association.CurrentNode.Equal(reference) {
		return ErrSessionNotCurrentWorkflowNode
	}
	return nil
}

// ResolveCurrentNodeStartContext prepares an admitted executable Current Node
// from its own materialized values and the latest definition. It never
// reconstructs discarded execution history.
func (s *Store) ResolveCurrentNodeStartContext(ctx context.Context, reference workflow.CurrentNodeReference) (CurrentNodeStartContext, error) {
	if err := reference.Validate(); err != nil {
		return CurrentNodeStartContext{}, err
	}
	currentNode, err := s.currentNodeForReference(ctx, s.queries, reference)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	return s.resolveCurrentNodeStartContext(ctx, currentNode)
}

func (s *Store) resolveCurrentNodeStartContext(ctx context.Context, currentNode workflow.CurrentNode) (CurrentNodeStartContext, error) {
	taskRow, err := s.queries.GetTask(ctx, string(currentNode.Reference.TaskID))
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	task, err := taskRecordFromTask(taskRow)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	definition, workflowRecord, err := s.GetDefinition(ctx, task.WorkflowID)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	var executionRoot *ExecutionRoot
	if task.ExecutionTarget != nil {
		root, err := executionRootForTask(ctx, s.queries, taskRow)
		if err != nil {
			return CurrentNodeStartContext{}, err
		}
		executionRoot = &root
	}
	return s.resolveMaterializedCurrentNodeStartContext(
		ctx,
		s.queries,
		task,
		workflowRecord,
		definition,
		currentNode,
		executionRoot,
	)
}

func (s *Store) resolveMaterializedCurrentNodeStartContext(
	ctx context.Context,
	q *sqlitegen.Queries,
	task TaskRecord,
	workflowRecord WorkflowRecord,
	definition workflow.Definition,
	currentNode workflow.CurrentNode,
	executionRoot *ExecutionRoot,
) (CurrentNodeStartContext, error) {
	node, err := currentNodeDefinitionNode(definition, currentNode.Reference.NodeID)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	if !executableNodeKind(node.Kind()) {
		return CurrentNodeStartContext{}, fmt.Errorf("current node %v is not executable", currentNode.Reference)
	}
	enteringEdge, err := currentNodeDefinitionEnteringEdge(definition, currentNode)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	transitionOptions, err := s.currentNodeTransitionOptions(ctx, q, definition, currentNode, node)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	checkSchema := func(ctx context.Context) (bool, error) {
		generation := currentNode
		policy := workflow.AssigneeSessionPolicyRequest{ContextMode: enteringEdge.ContextMode, ContextSource: enteringEdge.ContextSource, TargetSessionResolved: currentNode.SessionID != nil, FanoutBranch: currentNode.Reference.IsBranchScoped()}
		if policy.CopiesSourceSession() {
			generation.SessionID = nil
		}
		associations, err := loadSessionReuseAssociations(ctx, s.queries, workflow.CompletionSessionReferences(definition, generation))
		if err != nil {
			return false, err
		}
		var retained []workflow.CompletionSession
		for _, association := range associations {
			if association.CurrentNode.Equal(generation.Reference) {
				continue
			}
			entry := workflow.CompletionSession{SessionReuseAssociation: association}
			if generation.SessionID == nil || association.SessionID != *generation.SessionID {
				entry.Selection, err = s.resolveRetainedSessionSelection(ctx, association.SessionID)
				if errors.Is(err, session.ErrSessionNotFound) {
					continue
				}
				if err != nil {
					return false, err
				}
			}
			retained = append(retained, entry)
		}
		return workflow.CompletionSchemaMayChange(definition, generation, transitionOptions, s.roleResolver, retained)
	}
	values := cloneCurrentNodeOutputValues(currentNode.CurrentInputValues)
	if _, ok := values[workflow.RuntimePromptParameterCommentary]; !ok {
		values[workflow.RuntimePromptParameterCommentary] = ""
	}
	effectiveContextMode := enteringEdge.ContextMode
	var sourceSessionID *runtimeids.SessionID
	if enteringEdge.ContextMode != workflow.ContextModeNewSession {
		if currentNode.SessionID == nil {
			if workflow.CanonicalContextSource(enteringEdge.ContextSource).Kind == workflow.ContextSourcePreviousTargetOrNew {
				effectiveContextMode = workflow.ContextModeNewSession
			} else {
				return CurrentNodeStartContext{}, fmt.Errorf("continuation current node %v has no retained session", currentNode.Reference)
			}
		} else {
			value := *currentNode.SessionID
			sourceSessionID = &value
		}
	}
	sourceNode, err := currentNodeDefinitionNode(definition, transitionGroupSourceNodeID(definition, enteringEdge.TransitionGroupID))
	if err != nil {
		return CurrentNodeStartContext{}, fmt.Errorf("resolve entering source node for current node %v: %w", currentNode.Reference, err)
	}
	promptReferences, promptReferencesErr := workflow.ExtractPromptTemplateReferences(enteringEdge.PromptTemplate)
	var promptSessionID *runtimeids.SessionID
	if promptReferencesErr == nil && promptReferences.SessionID && sourceNode.Kind() == workflow.NodeKindAgent {
		var currentBranch *workflow.TransitionBranchKey
		if branchKey, branchScoped := currentNode.Reference.TransitionBranchKey(); branchScoped {
			currentBranch = &branchKey
		}
		scope := workflow.ResolvePromptSessionNodeScope(definition, workflow.NodeIDOf(sourceNode), currentNode.Reference.NodeID, currentBranch)
		if !scope.Ambiguous {
			sourceReference, err := workflow.NewCurrentNodeReference(task.ID, workflow.NodeIDOf(sourceNode), scope.BranchKey)
			if err != nil {
				return CurrentNodeStartContext{}, fmt.Errorf("resolve prompt source node reference for current node %v: %w", currentNode.Reference, err)
			}
			promptSessionID, err = latestPromptSessionForNode(ctx, q, sourceReference)
			if err != nil {
				return CurrentNodeStartContext{}, fmt.Errorf("resolve prompt source Session for current node %v: %w", currentNode.Reference, err)
			}
		}
	}
	priorSessionIDs := map[workflow.ModelKey]*runtimeids.SessionID{}
	if promptReferencesErr == nil {
		for _, prior := range promptReferences.PriorParams {
			if strings.TrimSpace(prior.ParameterKey) != workflow.RuntimePromptParameterSessionID {
				continue
			}
			transitionKey := workflow.ModelKey(strings.TrimSpace(string(prior.TransitionKey)))
			priorSessionIDs[transitionKey] = nil
			var currentBranch *workflow.TransitionBranchKey
			if branchKey, branchScoped := currentNode.Reference.TransitionBranchKey(); branchScoped {
				currentBranch = &branchKey
			}
			resolution := workflow.ResolvePromptSessionReference(
				definition,
				transitionKey,
				workflow.NodeIDOf(sourceNode),
				currentNode.Reference.NodeID,
				currentBranch,
			)
			if len(resolution.Guaranteed) != 1 || resolution.BranchScopeAmbiguous {
				continue
			}
			priorSourceNode, err := currentNodeDefinitionNode(definition, resolution.SourceNodeID)
			if err != nil {
				return CurrentNodeStartContext{}, fmt.Errorf("resolve prior prompt source node for current node %v: %w", currentNode.Reference, err)
			}
			if priorSourceNode.Kind() != workflow.NodeKindAgent {
				continue
			}
			priorSourceReference, err := workflow.NewCurrentNodeReference(task.ID, workflow.NodeIDOf(priorSourceNode), resolution.BranchKey)
			if err != nil {
				return CurrentNodeStartContext{}, fmt.Errorf("resolve prior prompt source node reference for current node %v: %w", currentNode.Reference, err)
			}
			priorSessionIDs[transitionKey], err = latestPromptSessionForNode(ctx, q, priorSourceReference)
			if err != nil {
				return CurrentNodeStartContext{}, fmt.Errorf("resolve prior prompt source Session for current node %v: %w", currentNode.Reference, err)
			}
		}
	}
	nodeRecord, err := nodeRecordFromCurrentDefinition(node)
	if err != nil {
		return CurrentNodeStartContext{}, err
	}
	return CurrentNodeStartContext{
		Task:            task,
		Workflow:        workflowRecord,
		Node:            nodeRecord,
		CurrentNode:     currentNode,
		EnteringEdge:    enteringEdge,
		SourceNodeKind:  sourceNode.Kind(),
		ContextMode:     effectiveContextMode,
		SourceSessionID: sourceSessionID,
		PromptSessionID: promptSessionID,
		PriorSessionIDs: priorSessionIDs,
		IsFanoutBranch:  currentNode.Reference.IsBranchScoped(),
		AcceptedTransitionPath: AcceptedTransitionPath{
			SourceNodeDisplayName: workflow.NodeDisplayLabel(sourceNode),
			TargetNodeDisplayName: workflow.NodeDisplayLabel(node),
		},
		TransitionOptions:         transitionOptions,
		CompletionSchemaMayChange: checkSchema,
		TransitionPrompt:          strings.TrimSpace(enteringEdge.PromptTemplate),
		ParameterValues:           values,
		ExecutionRoot:             executionRoot,
	}, nil
}

func transitionGroupSourceNodeID(definition workflow.Definition, groupID workflow.TransitionGroupID) workflow.NodeID {
	for _, group := range definition.TransitionGroups {
		if group.ID == groupID {
			return group.SourceNodeID
		}
	}
	return ""
}

func (s *Store) currentNodeTransitionOptions(
	ctx context.Context,
	q *sqlitegen.Queries,
	definition workflow.Definition,
	currentSource workflow.CurrentNode,
	source workflow.Node,
) ([]workflow.CompletionTransition, error) {
	options := make([]workflow.CompletionTransition, 0)
	for _, group := range definition.TransitionGroups {
		if group.SourceNodeID != workflow.NodeIDOf(source) {
			continue
		}
		transitionID := strings.TrimSpace(string(group.TransitionID))
		if transitionID == "" {
			return nil, fmt.Errorf("workflow %q has a blank transition id for current node %q", definition.ID, workflow.NodeIDOf(source))
		}
		parameters, err := s.currentNodeTransitionParameters(ctx, q, definition, group, currentSource, source)
		if err != nil {
			return nil, err
		}
		options = append(options, workflow.CompletionTransition{
			ID:          transitionID,
			DisplayName: strings.TrimSpace(group.DisplayName),
			Description: strings.TrimSpace(group.Description),
			Parameters:  parameters,
		})
	}
	return options, nil
}

func (s *Store) currentNodeTransitionParameters(
	ctx context.Context,
	q *sqlitegen.Queries,
	definition workflow.Definition,
	group workflow.TransitionGroup,
	currentSource workflow.CurrentNode,
	source workflow.Node,
) ([]workflow.Parameter, error) {
	if source.Kind() == workflow.NodeKindJoin {
		wiring := workflow.DeriveWiring(definition)
		return parametersFromOutputFields(wiring.JoinOutputFieldsForNode(group.SourceNodeID)), nil
	}
	var parameters []workflow.Parameter
	for _, edge := range definition.Edges {
		if edge.TransitionGroupID == group.ID {
			target, err := currentNodeDefinitionNode(definition, edge.TargetNodeID)
			if err != nil {
				return nil, err
			}
			planned, err := s.planTransitionParameterContract(
				ctx,
				q,
				definition,
				edge,
				source,
				target,
				&currentSource,
				currentNodeReferenceBranchKey(currentSource.Reference),
				false,
				true,
				transitionContractContextResolutionDeferred,
			)
			if err != nil {
				return nil, err
			}
			for _, parameter := range planned.Parameters {
				if _, exists := parameterByKey(parameters, parameter.Key); !exists {
					parameters = append(parameters, parameter)
				}
			}
		}
	}
	return parameters, nil
}

func parametersFromOutputFields(fields []workflow.OutputField) []workflow.Parameter {
	out := make([]workflow.Parameter, 0, len(fields))
	for _, field := range fields {
		out = append(out, workflow.Parameter{Key: field.Name, Description: field.Description, Purpose: workflow.ParameterPurposeOrdinary})
	}
	return out
}

func parameterByKey(parameters []workflow.Parameter, key string) (workflow.Parameter, bool) {
	for _, parameter := range parameters {
		if parameter.Key == key {
			return parameter, true
		}
	}
	return workflow.Parameter{}, false
}

func nodeRecordFromCurrentDefinition(node workflow.Node) (NodeRecord, error) {
	workflowID := workflow.NodeWorkflowID(node)
	if workflowID == nil || workflowID.IsZero() {
		return NodeRecord{}, errors.New("current definition node workflow id is required")
	}
	scriptPath := ""
	if path := workflow.NodeScriptPath(node); path.IsPresent() {
		scriptPath = path.String()
	}
	var groupIDPointer *string
	if groupID, present := workflow.NodeGroupID(node); present {
		groupIDPointer = &groupID
	}
	return NodeRecord{
		ID:                 workflow.NodeIDOf(node),
		WorkflowID:         *workflowID,
		Key:                workflow.NodeKey(node),
		Kind:               node.Kind(),
		DisplayName:        workflow.NodeDisplayLabel(node),
		GroupID:            groupIDPointer,
		SubagentRole:       workflow.NodeSubagentRole(node),
		CompletionMode:     workflow.NodeCompletionMode(node),
		ScriptPath:         scriptPath,
		JoinInputProviders: workflow.NodeJoinInputProviders(node),
	}, nil
}

func latestTaskSessionForNode(ctx context.Context, q *sqlitegen.Queries, currentNode workflow.CurrentNodeReference) (TaskSessionAssociation, error) {
	if err := currentNode.Validate(); err != nil {
		return TaskSessionAssociation{}, err
	}
	nodeID, err := runtimeids.GraphEntityIDBlob(string(currentNode.NodeID))
	if err != nil {
		return TaskSessionAssociation{}, err
	}
	var sessionIDRaw string
	var associatedAtUnixMs int64
	if branchKey, branchScoped := currentNode.TransitionBranchKey(); branchScoped {
		row, err := q.GetLatestBranchTaskSessionAssociationForNode(ctx, sqlitegen.GetLatestBranchTaskSessionAssociationForNodeParams{
			TaskID:              sql.NullString{String: string(currentNode.TaskID), Valid: true},
			NodeID:              nodeID,
			TransitionBranchKey: sql.NullString{String: string(branchKey), Valid: true},
		})
		if err != nil {
			return TaskSessionAssociation{}, err
		}
		sessionIDRaw = row.SessionID
		associatedAtUnixMs = row.AssociatedAtUnixMs
	} else {
		row, err := q.GetLatestSerialTaskSessionAssociationForNode(ctx, sqlitegen.GetLatestSerialTaskSessionAssociationForNodeParams{
			TaskID: sql.NullString{String: string(currentNode.TaskID), Valid: true},
			NodeID: nodeID,
		})
		if err != nil {
			return TaskSessionAssociation{}, err
		}
		sessionIDRaw = row.SessionID
		associatedAtUnixMs = row.AssociatedAtUnixMs
	}
	sessionID, err := runtimeids.ParseSessionID(sessionIDRaw)
	if err != nil {
		return TaskSessionAssociation{}, fmt.Errorf("decode associated session id: %w", err)
	}
	return TaskSessionAssociation{
		SessionID:    sessionID,
		CurrentNode:  currentNode,
		AssociatedAt: time.UnixMilli(associatedAtUnixMs).UTC(),
	}, nil
}

func latestPromptSessionForNode(
	ctx context.Context,
	q *sqlitegen.Queries,
	currentNode workflow.CurrentNodeReference,
) (*runtimeids.SessionID, error) {
	association, err := latestTaskSessionForNode(ctx, q, currentNode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &association.SessionID, nil
}

func currentTaskSessionForNode(
	ctx context.Context,
	q *sqlitegen.Queries,
	currentNode workflow.CurrentNodeReference,
) (TaskSessionAssociation, error) {
	return latestTaskSessionForNode(ctx, q, currentNode)
}

func normalizeTaskSessionAssociationRequest(req TaskSessionAssociationRequest) (TaskSessionAssociationRequest, error) {
	if req.SessionID.IsZero() {
		return TaskSessionAssociationRequest{}, errors.New("session id is required")
	}
	if err := req.CurrentNode.Validate(); err != nil {
		return TaskSessionAssociationRequest{}, err
	}
	if req.AssociatedAt.IsZero() || req.AssociatedAt.UnixMilli() <= 0 {
		return TaskSessionAssociationRequest{}, errors.New("association time is required")
	}
	req.AssociatedAt = req.AssociatedAt.UTC().Truncate(time.Millisecond)
	return req, nil
}
