package workflowstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	"core/server/workflowscript"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/workflowcontract"
)

type WorkflowGraphSaveRequest struct {
	WorkflowID                          runtimeids.WorkflowID
	ExpectedVersion                     int64
	Metadata                            *WorkflowGraphSaveMetadata
	Confirmed                           bool
	ExpectedRemovedNodeGroupCount       int64
	ExpectedRemovedNodeCount            int64
	ExpectedRemovedTransitionGroupCount int64
	ExpectedRemovedEdgeCount            int64
	ExpectedNodeTaskReferenceCount      int64
	ExpectedEdgeTaskReferenceCount      int64
	NodeGroups                          []workflow.NodeGroup
	Nodes                               []NodeRecord
	TransitionGroups                    []workflow.TransitionGroup
	Edges                               []workflow.Edge
}

type WorkflowGraphSaveMetadata struct {
	Name                  string
	Description           string
	ExecutionTargetPolicy *workflow.ExecutionTargetPolicy
}

type WorkflowGraphSaveImpact struct {
	RemovedNodeGroupCount       int64
	RemovedNodeCount            int64
	RemovedTransitionGroupCount int64
	RemovedEdgeCount            int64
	RemovedEntities             []WorkflowGraphEntityReference
	NodeTaskReferenceCount      int64
	EdgeTaskReferenceCount      int64
}

const (
	WorkflowGraphEntityTypeEdge            = workflowcontract.WorkflowGraphEntityTypeEdge
	WorkflowGraphEntityTypeNode            = workflowcontract.WorkflowGraphEntityTypeNode
	WorkflowGraphEntityTypeNodeGroup       = workflowcontract.WorkflowGraphEntityTypeNodeGroup
	WorkflowGraphEntityTypeTransitionGroup = workflowcontract.WorkflowGraphEntityTypeTransitionGroup
)

type WorkflowGraphEntityReference = workflowcontract.WorkflowGraphEntityReference

type WorkflowGraphSaveBlocker struct {
	CandidateError   error
	FileReference    *FileReferenceConflict
	Code             string
	Message          string
	Count            int64
	AffectedEntities []WorkflowGraphEntityReference
}

type FileReferenceConflict struct {
	Reason                  FileReferenceReason
	Transition, Destination *workflow.ModelKey
	TaskID                  workflow.TaskID
	SessionID               *string
	NodeID                  *workflow.NodeID
	Branch                  *workflow.BranchKey
	Parameter               *string
}
type FileReferenceReason string

const (
	FileFanoutIdentity     FileReferenceReason = "fanout_identity"
	FileBranchIdentity     FileReferenceReason = "branch_identity"
	FileUnknownFanout      FileReferenceReason = "unknown_fanout"
	FileSavedSession       FileReferenceReason = "saved_session"
	FileMissingJoinValue   FileReferenceReason = "missing_join_value"
	FileParameterCollision FileReferenceReason = "parameter_collision"
)

type WorkflowGraphSaveResult struct {
	Saved                bool
	Changed              bool
	CanSave              bool
	ConfirmationRequired bool
	Version              int64
	Impact               WorkflowGraphSaveImpact
	EditPolicyImpact     WorkflowGraphEditPolicyImpact
	Blockers             []WorkflowGraphSaveBlocker
	Definition           workflow.Definition
	Record               WorkflowRecord
	ValidationResults    map[workflow.ValidationContext]workflow.ValidationResult
}

type workflowGraphSavePlan struct {
	WorkflowGraphSaveResult
	Prepared     preparedWorkflowGraphSave
	current      preparedWorkflowGraphSave
	Metadata     *WorkflowGraphSaveMetadata
	GraphChanged bool
	Structural   workflowGraphSaveStructuralDescriptor
}

func (s *Store) PreviewWorkflowGraphSave(ctx context.Context, req WorkflowGraphSaveRequest) (WorkflowGraphSaveResult, error) {
	plan, err := s.prepareWorkflowGraphSave(ctx, req)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	return plan.workflowGraphSaveResult(false), nil
}

func (s *Store) prepareWorkflowGraphSave(ctx context.Context, req WorkflowGraphSaveRequest) (workflowGraphSavePlan, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return workflowGraphSavePlan{}, fmt.Errorf("begin workflow graph save preparation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	plan, err := s.planWorkflowGraphSave(ctx, s.queries.WithTx(tx), req)
	if err != nil {
		return workflowGraphSavePlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return workflowGraphSavePlan{}, fmt.Errorf("commit workflow graph save preparation: %w", err)
	}
	return plan, nil
}

func (s *Store) planWorkflowGraphSave(ctx context.Context, q *sqlitegen.Queries, req WorkflowGraphSaveRequest) (workflowGraphSavePlan, error) {
	workflowID := req.WorkflowID
	current, err := q.GetWorkflow(ctx, workflowID)
	if err != nil {
		return workflowGraphSavePlan{}, err
	}
	var plan workflowGraphSavePlan
	plan.Version = current.Version
	if current.Version != req.ExpectedVersion {
		plan.Blockers = workflowGraphSaveVersionChangedBlockers(current.Version)
		return plan, nil
	}
	var issues []workflow.ValidationError
	for _, n := range req.Nodes {
		settings := workflow.AuthoredNodeSettings{Assignee: textutil.OptionalExactString(n.SubagentRole), ScriptPath: textutil.OptionalExactString(n.ScriptPath), CompletionMode: textutil.OptionalExactString(n.CompletionMode), HasJoinInputs: len(n.JoinInputProviders) > 0}
		issues = append(issues, settings.Validate(workflow.NodeIdentity{WorkflowID: req.WorkflowID, ID: n.ID, Key: n.Key}, n.Kind)...)
	}
	if len(issues) > 0 {
		plan.Record = workflowRecordFromGetWorkflow(current)
		plan.rejectCandidate(issues)
		return plan, nil
	}
	currentGraph, err := currentWorkflowGraphSavePrepared(ctx, q, workflowID)
	if err != nil {
		return workflowGraphSavePlan{}, err
	}
	plan, err = s.planGraph(ctx, q, req, workflowRecordFromGetWorkflow(current), currentGraph, workflow.ValidationOptions{RoleResolver: s.roleResolver}, nil)
	if err == nil && !plan.Changed {
		plan.Blockers = nil
	}
	return plan, err
}

func (plan *workflowGraphSavePlan) rejectCandidate(issues []workflow.ValidationError) {
	plan.ValidationResults = map[workflow.ValidationContext]workflow.ValidationResult{workflow.ValidationContextDraft: {Context: workflow.ValidationContextDraft, Errors: issues}}
	plan.Blockers = []WorkflowGraphSaveBlocker{draftValidationBlocker(issues)}
}
func draftValidationBlocker(issues []workflow.ValidationError) WorkflowGraphSaveBlocker {
	return WorkflowGraphSaveBlocker{Code: "validation_failed", Message: "Workflow graph has blocking validation errors.", Count: int64(len(issues)), AffectedEntities: workflowGraphEntityReferencesFromValidationErrors(issues)}
}

func (s *Store) planGraph(ctx context.Context, q *sqlitegen.Queries, req WorkflowGraphSaveRequest, record WorkflowRecord, currentGraph preparedWorkflowGraphSave, opts workflow.ValidationOptions, root *string) (workflowGraphSavePlan, error) {
	var plan workflowGraphSavePlan
	plan.Version = record.Version
	workflowID := req.WorkflowID
	if err := validateWorkflowGraphSaveIdentities(req); err != nil {
		return workflowGraphSavePlan{}, err
	}
	metadata, metadataChanged, err := prepareWorkflowGraphSaveMetadata(record.Name, record.Description, record.ExecutionTargetPolicy, req.Metadata)
	if err != nil {
		return workflowGraphSavePlan{}, err
	}
	displayName := record.Name
	if metadata != nil {
		displayName = metadata.Name
	}
	executionTargetPolicy := record.ExecutionTargetPolicy
	if metadata != nil && metadata.ExecutionTargetPolicy != nil {
		executionTargetPolicy = *metadata.ExecutionTargetPolicy
	}
	prepared, def, err := prepareWorkflowGraphSave(workflowID, displayName, executionTargetPolicy, req)
	if err != nil {
		return workflowGraphSavePlan{}, err
	}
	if err := validateWorkflowGraphAdditionIdentityOwnership(currentGraph, prepared); err != nil {
		return workflowGraphSavePlan{}, err
	}
	graphChanged := !workflowGraphSavePreparedEqual(currentGraph, prepared)
	plan.Prepared = prepared
	plan.current = currentGraph
	if metadataChanged {
		plan.Metadata = metadata
	}
	plan.GraphChanged = graphChanged
	plan.Changed = graphChanged || metadataChanged
	plan.Definition = def
	plan.Record = record
	if plan.Changed {
		plan.Structural = describeWorkflowGraphSave(currentGraph, prepared)
		if err := plan.evaluateImpact(ctx, q, req); err != nil {
			return workflowGraphSavePlan{}, err
		}
		if err := plan.loadActivity(ctx, q, workflowID); err != nil {
			return workflowGraphSavePlan{}, err
		}
	}
	plan.ValidationResults = workflowscript.EvaluateDefinition(def, []workflow.ValidationContext{
		workflow.ValidationContextDraft,
		workflow.ValidationContextExecution,
	}, opts, root)
	validation := plan.ValidationResults[workflow.ValidationContextDraft]
	blockingValidationErrors := validation.BlockingErrors()
	if len(blockingValidationErrors) > 0 {
		plan.Blockers = append(plan.Blockers, draftValidationBlocker(blockingValidationErrors))
	}
	return plan, nil
}

func (s *Store) SaveWorkflowGraph(ctx context.Context, req WorkflowGraphSaveRequest) (WorkflowGraphSaveResult, error) {
	workflowID := req.WorkflowID
	lease, err := s.graphSaves.Acquire(ctx, workflowID)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	defer lease.Release()
	plan, err := s.prepareWorkflowGraphSave(ctx, req)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if len(plan.Blockers) > 0 {
		return plan.workflowGraphSaveResult(false), nil
	}
	if !plan.Changed {
		return plan.workflowGraphSaveResult(true), nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deferWorkflowGraphForeignKeys(ctx, tx); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	q := s.queries.WithTx(tx)
	if err := lockWorkflow(ctx, q, req.WorkflowID); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	current, err := q.GetWorkflow(ctx, workflowID)
	if err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if current.Version != plan.Version {
		plan.Version = current.Version
		plan.Blockers = workflowGraphSaveVersionChangedBlockers(current.Version)
		return plan.workflowGraphSaveResult(false), nil
	}
	if err := plan.recheckImpact(ctx, q, req); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if len(plan.Blockers) > 0 {
		return plan.workflowGraphSaveResult(false), nil
	}
	if err := plan.writeRows(ctx, q); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	version := plan.Version + 1
	if err := s.writeWorkflowRecord(ctx, q, plan, version); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkflowGraphSaveResult{}, err
	}
	return plan.saved(version), nil
}
func lockWorkflow(ctx context.Context, q *sqlitegen.Queries, workflowID runtimeids.WorkflowID) error {
	locked, err := q.AcquireWorkflowGraphSaveWriteLock(ctx, workflowID)
	if err != nil {
		return err
	}
	if locked != 1 {
		return sql.ErrNoRows
	}

	return nil
}
func (plan *workflowGraphSavePlan) recheckImpact(ctx context.Context, q *sqlitegen.Queries, req WorkflowGraphSaveRequest) error {
	// A successful save reports the prepared impact. A blocked commit reports
	// the current references so the operator can inspect the conflict.
	recheck := *plan
	if err := recheck.evaluateImpact(ctx, q, req); err != nil {
		return err
	}
	if len(recheck.Blockers) > 0 {
		*plan = recheck
		return plan.loadActivity(ctx, q, req.WorkflowID)
	}
	return nil
}
func (plan workflowGraphSavePlan) writeRows(ctx context.Context, q *sqlitegen.Queries) error {
	if !plan.GraphChanged {
		return nil
	}
	return applyWorkflowGraphSave(ctx, q, plan.Record.ID, plan.current, plan.Prepared, plan.Structural.Removed)
}
func (plan workflowGraphSavePlan) saved(version int64) WorkflowGraphSaveResult {
	plan.Version = version
	plan.Record.Version = version
	if m := plan.Metadata; m != nil {
		plan.Record.Name = m.Name
		plan.Record.Description = m.Description
		plan.Record.ExecutionTargetPolicy = *m.ExecutionTargetPolicy
	}
	return plan.workflowGraphSaveResult(true)
}

func (s *Store) writeWorkflowRecord(ctx context.Context, q *sqlitegen.Queries, plan workflowGraphSavePlan, version int64) error {
	r := plan.saved(version).Record
	n, err := q.UpdateWorkflowMetadata(ctx, sqlitegen.UpdateWorkflowMetadataParams{ID: r.ID, Version: version, Name: r.Name, Description: r.Description, ExecutionTargetPolicy: string(r.ExecutionTargetPolicy.Mode), ExecutionTargetCustomRef: workflowCustomRefForQuery(r.ExecutionTargetPolicy.CustomRef), UpdatedAtUnixMs: s.now().UnixMilli()})
	return expectAffectedRowCount(n, err, "update workflow")
}
func deferWorkflowGraphForeignKeys(ctx context.Context, tx *sql.Tx) error {
	// sqlc does not generate PRAGMA adapters. This fixed transaction setting is
	// the approved narrow exception to generated SQL; graph queries remain sqlc-owned.
	_, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys = ON;")
	return err
}

func (p workflowGraphSavePlan) workflowGraphSaveResult(saved bool) WorkflowGraphSaveResult {
	p.Saved = saved
	p.CanSave = len(p.Blockers) == 0
	p.ConfirmationRequired = workflowGraphSaveHasBlocker(p.Blockers, "confirmation_required")
	return p.WorkflowGraphSaveResult
}

type preparedWorkflowGraphSave struct {
	nodeGroups       []workflow.NodeGroup
	nodes            []NodeRecord
	transitionGroups []workflow.TransitionGroup
	edges            []workflow.Edge
}

type removedWorkflowGraphRows struct {
	nodeGroups       []string
	nodes            []workflow.NodeID
	transitionGroups []workflow.TransitionGroupID
	edges            []workflow.EdgeID
}

// workflowGraphSaveStructuralDescriptor is derived from one immutable graph
// snapshot. Dynamic Task and Current Node references are intentionally absent:
// they are evaluated again immediately before a save commits.
type workflowGraphSaveStructuralDescriptor struct {
	Removed    removedWorkflowGraphRows
	EditPolicy workflowGraphEditPolicyStructuralDescriptor
}

func prepareWorkflowGraphSaveMetadata(currentName string, currentDescription string, currentPolicy workflow.ExecutionTargetPolicy, metadata *WorkflowGraphSaveMetadata) (*WorkflowGraphSaveMetadata, bool, error) {
	if metadata == nil {
		return nil, false, nil
	}
	policy := currentPolicy
	if metadata.ExecutionTargetPolicy != nil {
		policy = normalizeWorkflowExecutionTargetPolicy(*metadata.ExecutionTargetPolicy)
	}
	prepared := WorkflowGraphSaveMetadata{Name: strings.TrimSpace(metadata.Name), Description: strings.TrimSpace(metadata.Description), ExecutionTargetPolicy: &policy}
	if metadata.ExecutionTargetPolicy == nil {
		// Inherited policy comes from SQLite rather than the accepted request.
		if policy.Mode != workflowcontract.ExecutionTargetModeCustomRef && policy.CustomRef != nil {
			return nil, false, errors.New("execution target custom ref is only valid for custom_ref policy")
		}
		if policy.Mode == workflowcontract.ExecutionTargetModeCustomRef && policy.CustomRef != nil && strings.TrimSpace(*policy.CustomRef) == "" {
			return nil, false, errors.New("execution target custom ref must be non-blank when present")
		}
		if policy.Mode != workflowcontract.ExecutionTargetModeNone &&
			policy.Mode != workflowcontract.ExecutionTargetModeHead &&
			policy.Mode != workflowcontract.ExecutionTargetModeDefaultBranch &&
			policy.Mode != workflowcontract.ExecutionTargetModeCustomRef &&
			policy.Mode != workflowcontract.ExecutionTargetModeAskOnFirstExecution {
			return nil, false, errors.New("execution target policy mode is invalid")
		}
	}
	changed := prepared.Name != currentName || prepared.Description != currentDescription || !workflowExecutionTargetPoliciesEqual(*prepared.ExecutionTargetPolicy, currentPolicy)
	return &prepared, changed, nil
}

func workflowExecutionTargetPoliciesEqual(a workflow.ExecutionTargetPolicy, b workflow.ExecutionTargetPolicy) bool {
	if a.Mode != b.Mode {
		return false
	}
	if a.CustomRef == nil || b.CustomRef == nil {
		return a.CustomRef == nil && b.CustomRef == nil
	}
	return *a.CustomRef == *b.CustomRef
}

func prepareWorkflowGraphSave(workflowID runtimeids.WorkflowID, displayName string, executionTargetPolicy workflow.ExecutionTargetPolicy, req WorkflowGraphSaveRequest) (preparedWorkflowGraphSave, workflow.Definition, error) {
	prepared := preparedWorkflowGraphSave{
		nodeGroups:       append([]workflow.NodeGroup(nil), req.NodeGroups...),
		nodes:            append([]NodeRecord(nil), req.Nodes...),
		transitionGroups: append([]workflow.TransitionGroup(nil), req.TransitionGroups...),
		edges:            append([]workflow.Edge(nil), req.Edges...),
	}
	for i, group := range prepared.nodeGroups {
		group.ID = strings.TrimSpace(group.ID)
		group.Key = workflow.ModelKey(strings.TrimSpace(string(group.Key)))
		group.DisplayName = normalizeNodeGroupName(group.DisplayName)
		group.SortOrder = int64(i * 100)
		prepared.nodeGroups[i] = group
	}

	for i, node := range prepared.nodes {
		if node.GroupID != nil {
			trimmed := strings.TrimSpace(*node.GroupID)
			node.GroupID = &trimmed
		}
		node.CompletionMode = nodeCompletionMode(node)
		prepared.nodes[i] = node
	}
	for i, edge := range prepared.edges {
		edge.ContextSource = workflow.CanonicalContextSource(edge.ContextSource)
		for parameterIndex := range edge.Parameters {
			edge.Parameters[parameterIndex] = edge.Parameters[parameterIndex].Canonical()
		}
		prepared.edges[i] = edge
	}
	def, err := workflowDefinitionFromPreparedGraph(prepared, workflowID, displayName, executionTargetPolicy)
	if err != nil {
		return preparedWorkflowGraphSave{}, workflow.Definition{}, err
	}
	return prepared, def, nil
}

func validateWorkflowGraphAdditionIdentityOwnership(current preparedWorkflowGraphSave, next preparedWorkflowGraphSave) error {
	currentTypes := make(map[string]map[workflowcontract.WorkflowGraphEntityType]bool)
	indexCurrent := func(entityType workflowcontract.WorkflowGraphEntityType, ids []string) {
		for _, id := range ids {
			if currentTypes[id] == nil {
				currentTypes[id] = make(map[workflowcontract.WorkflowGraphEntityType]bool)
			}
			currentTypes[id][entityType] = true
		}
	}
	indexCurrent(WorkflowGraphEntityTypeNodeGroup, workflowGraphRecordIDs(current.nodeGroups, func(group workflow.NodeGroup) string { return group.ID }))
	indexCurrent(WorkflowGraphEntityTypeNode, workflowGraphRecordIDs(current.nodes, func(node NodeRecord) string { return string(node.ID) }))
	indexCurrent(WorkflowGraphEntityTypeTransitionGroup, workflowGraphRecordIDs(current.transitionGroups, func(group workflow.TransitionGroup) string { return string(group.ID) }))
	indexCurrent(WorkflowGraphEntityTypeEdge, workflowGraphRecordIDs(current.edges, func(edge workflow.Edge) string { return string(edge.ID) }))

	collections := []struct {
		name       string
		entityType workflowcontract.WorkflowGraphEntityType
		ids        []string
	}{
		{"graph.node_groups", WorkflowGraphEntityTypeNodeGroup, workflowGraphRecordIDs(next.nodeGroups, func(group workflow.NodeGroup) string { return group.ID })},
		{"graph.nodes", WorkflowGraphEntityTypeNode, workflowGraphRecordIDs(next.nodes, func(node NodeRecord) string { return string(node.ID) })},
		{"graph.transition_groups", WorkflowGraphEntityTypeTransitionGroup, workflowGraphRecordIDs(next.transitionGroups, func(group workflow.TransitionGroup) string { return string(group.ID) })},
		{"graph.edges", WorkflowGraphEntityTypeEdge, workflowGraphRecordIDs(next.edges, func(edge workflow.Edge) string { return string(edge.ID) })},
	}
	for _, collection := range collections {
		for index, id := range collection.ids {
			if currentTypes[id][collection.entityType] || len(currentTypes[id]) == 0 {
				continue
			}
			return WorkflowGraphIdentityOwnershipError{
				Field:    fmt.Sprintf("%s[%d].id", collection.name, index),
				Identity: id,
			}
		}
	}
	return nil
}

func workflowGraphRecordIDs[T any](entities []T, id func(T) string) []string {
	ids := make([]string, 0, len(entities))
	for _, entity := range entities {
		ids = append(ids, id(entity))
	}
	return ids
}

func workflowGraphSaveBlockers(req WorkflowGraphSaveRequest, impact WorkflowGraphSaveImpact, nodes, edges []WorkflowGraphEntityReference) []WorkflowGraphSaveBlocker {
	blockers := []WorkflowGraphSaveBlocker{}
	if impact.NodeTaskReferenceCount > 0 {
		blockers = append(blockers, WorkflowGraphSaveBlocker{
			Code:             "node_task_references",
			Message:          "Removed workflow nodes are referenced by current task state.",
			Count:            impact.NodeTaskReferenceCount,
			AffectedEntities: nodes,
		})
	}
	if impact.EdgeTaskReferenceCount > 0 {
		blockers = append(blockers, WorkflowGraphSaveBlocker{
			Code:             "edge_task_references",
			Message:          "Removed workflow edges are referenced by existing tasks.",
			Count:            impact.EdgeTaskReferenceCount,
			AffectedEntities: edges,
		})
	}
	removedCount := impact.RemovedNodeCount + impact.RemovedTransitionGroupCount + impact.RemovedEdgeCount
	if removedCount > 0 && !req.Confirmed {
		blockers = append(blockers, WorkflowGraphSaveBlocker{
			Code:             "confirmation_required",
			Message:          "Workflow graph save removes graph rows. Confirm with the current impact before saving.",
			Count:            removedCount,
			AffectedEntities: workflowGraphSaveConfirmationEntities(impact.RemovedEntities),
		})
	}
	if removedCount > 0 && req.Confirmed && !workflowGraphSaveConfirmationMatches(req, impact) {
		blockers = append(blockers, WorkflowGraphSaveBlocker{
			Code:             "impact_changed",
			Message:          "Workflow graph changed while trying to save the new graph! Inspect the new topology and retry as needed.",
			Count:            1,
			AffectedEntities: canonicalWorkflowGraphEntityReferences(impact.RemovedEntities),
		})
	}
	return blockers
}

func workflowGraphSaveVersionChangedBlockers(version int64) []WorkflowGraphSaveBlocker {
	return []WorkflowGraphSaveBlocker{{
		Code:             "version_changed",
		Message:          "Workflow graph changed while trying to save the new graph! Inspect the new topology and retry as needed.",
		Count:            version,
		AffectedEntities: []WorkflowGraphEntityReference{},
	}}
}

func workflowGraphSaveConfirmationMatches(req WorkflowGraphSaveRequest, impact WorkflowGraphSaveImpact) bool {
	return req.Confirmed &&
		req.ExpectedRemovedNodeGroupCount == impact.RemovedNodeGroupCount &&
		req.ExpectedRemovedNodeCount == impact.RemovedNodeCount &&
		req.ExpectedRemovedTransitionGroupCount == impact.RemovedTransitionGroupCount &&
		req.ExpectedRemovedEdgeCount == impact.RemovedEdgeCount &&
		req.ExpectedNodeTaskReferenceCount == impact.NodeTaskReferenceCount &&
		req.ExpectedEdgeTaskReferenceCount == impact.EdgeTaskReferenceCount
}

func workflowGraphSaveHasBlocker(blockers []WorkflowGraphSaveBlocker, code string) bool {
	for _, blocker := range blockers {
		if blocker.Code == code {
			return true
		}
	}
	return false
}

func workflowGraphSaveConfirmationEntities(removed []WorkflowGraphEntityReference) []WorkflowGraphEntityReference {
	entities := make([]WorkflowGraphEntityReference, 0, len(removed))
	for _, entity := range removed {
		if entity.EntityType != WorkflowGraphEntityTypeNodeGroup {
			entities = append(entities, entity)
		}
	}
	return canonicalWorkflowGraphEntityReferences(entities)
}

func canonicalWorkflowGraphEntityReferences(references []WorkflowGraphEntityReference) []WorkflowGraphEntityReference {
	out := append([]WorkflowGraphEntityReference(nil), references...)
	slices.SortFunc(out, workflowcontract.CompareWorkflowGraphEntityReferences)
	return slices.CompactFunc(out, func(left WorkflowGraphEntityReference, right WorkflowGraphEntityReference) bool {
		return workflowcontract.CompareWorkflowGraphEntityReferences(left, right) == 0
	})
}

func workflowGraphEntityReferencesFromValidationErrors(errors []workflow.ValidationError) []WorkflowGraphEntityReference {
	entities := make([]WorkflowGraphEntityReference, 0, len(errors))
	for _, validationError := range errors {
		if validationError.NodeID != nil {
			entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeNode, EntityID: string(*validationError.NodeID)})
		}
		if validationError.TransitionGroupID != nil {
			entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeTransitionGroup, EntityID: string(*validationError.TransitionGroupID)})
		}
		if validationError.EdgeID != nil {
			entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeEdge, EntityID: string(*validationError.EdgeID)})
		}
		if validationError.ProviderEdgeID != nil {
			entities = append(entities, WorkflowGraphEntityReference{EntityType: WorkflowGraphEntityTypeEdge, EntityID: string(*validationError.ProviderEdgeID)})
		}
		entities = append(entities, validationError.RelatedEntities...)
	}
	return canonicalWorkflowGraphEntityReferences(entities)
}

// Slice position owns order. Only authored fields participate in change detection;
// input bindings and output requirements are derived from the graph.
func workflowGraphSavePreparedEqual(left, right preparedWorkflowGraphSave) bool {
	return slices.EqualFunc(left.nodeGroups, right.nodeGroups, func(a, b workflow.NodeGroup) bool {
		return a.ID == b.ID && a.WorkflowID == b.WorkflowID && a.Key == b.Key &&
			textutil.EqualOptional(normalizeNodeGroupName(a.DisplayName), normalizeNodeGroupName(b.DisplayName))
	}) && slices.EqualFunc(left.nodes, right.nodes, func(a, b NodeRecord) bool {
		return a.ID == b.ID && a.WorkflowID == b.WorkflowID && a.Key == b.Key && a.Kind == b.Kind &&
			strings.TrimSpace(a.DisplayName) == strings.TrimSpace(b.DisplayName) &&
			textutil.EqualOptional(a.GroupID, b.GroupID) &&
			strings.TrimSpace(a.SubagentRole) == strings.TrimSpace(b.SubagentRole) &&
			nodeCompletionMode(a) == nodeCompletionMode(b) &&
			strings.TrimSpace(a.ScriptPath) == strings.TrimSpace(b.ScriptPath) &&
			slices.Equal(a.JoinInputProviders, b.JoinInputProviders)
	}) && slices.EqualFunc(left.transitionGroups, right.transitionGroups, func(a, b workflow.TransitionGroup) bool {
		return a.ID == b.ID && a.WorkflowID == b.WorkflowID && a.SourceNodeID == b.SourceNodeID &&
			strings.TrimSpace(string(a.TransitionID)) == strings.TrimSpace(string(b.TransitionID)) &&
			strings.TrimSpace(a.DisplayName) == strings.TrimSpace(b.DisplayName) &&
			strings.TrimSpace(a.Description) == strings.TrimSpace(b.Description)
	}) && slices.EqualFunc(left.edges, right.edges, func(a, b workflow.Edge) bool {
		return a.ID == b.ID && a.WorkflowID == b.WorkflowID && a.Key == b.Key &&
			a.TransitionGroupID == b.TransitionGroupID && a.TargetNodeID == b.TargetNodeID &&
			workflow.CanonicalAssigneeSelection(a.AssigneeSelection) == workflow.CanonicalAssigneeSelection(b.AssigneeSelection) &&
			workflow.CanonicalThinkingSelection(a.ThinkingSelection) == workflow.CanonicalThinkingSelection(b.ThinkingSelection) &&
			a.RequiresApproval == b.RequiresApproval && a.ContextMode == b.ContextMode &&
			workflow.CanonicalContextSource(a.ContextSource) == workflow.CanonicalContextSource(b.ContextSource) &&
			a.PromptTemplate == b.PromptTemplate &&
			slices.Equal(a.Parameters, b.Parameters)
	})
}

func applyWorkflowGraphSave(ctx context.Context, q *sqlitegen.Queries, workflowID runtimeids.WorkflowID, current preparedWorkflowGraphSave, prepared preparedWorkflowGraphSave, removed removedWorkflowGraphRows) error {
	if err := stageWorkflowGraphSaveKeyChanges(ctx, q, current); err != nil {
		return err
	}
	for _, edgeID := range removed.edges {
		id, err := runtimeids.GraphEntityIDBlob(string(edgeID))
		if err != nil {
			return err
		}
		if deleted, err := q.DeleteWorkflowEdge(ctx, id); err != nil {
			return fmt.Errorf("delete removed workflow edge: %w", err)
		} else if deleted != 1 {
			return sql.ErrNoRows
		}
	}
	for _, groupID := range removed.transitionGroups {
		id, err := runtimeids.GraphEntityIDBlob(string(groupID))
		if err != nil {
			return err
		}
		if deleted, err := q.DeleteWorkflowTransitionGroupByID(ctx, id); err != nil {
			return fmt.Errorf("delete removed workflow transition group: %w", err)
		} else if deleted != 1 {
			return sql.ErrNoRows
		}
	}
	for _, nodeID := range removed.nodes {
		id, err := runtimeids.GraphEntityIDBlob(string(nodeID))
		if err != nil {
			return err
		}
		if deleted, err := q.DeleteWorkflowNode(ctx, id); err != nil {
			return fmt.Errorf("delete removed workflow node: %w", err)
		} else if deleted != 1 {
			return sql.ErrNoRows
		}
	}
	for _, groupID := range removed.nodeGroups {
		id, err := runtimeids.GraphEntityIDBlob(groupID)
		if err != nil {
			return err
		}
		if deleted, err := q.DeleteWorkflowNodeGroup(ctx, sqlitegen.DeleteWorkflowNodeGroupParams{ID: id, WorkflowID: workflowID}); err != nil {
			return fmt.Errorf("delete removed workflow node group: %w", err)
		} else if deleted != 1 {
			return sql.ErrNoRows
		}
	}
	for _, group := range prepared.nodeGroups {
		if err := upsertWorkflowNodeGroup(ctx, q, group, "save workflow node group"); err != nil {
			return err
		}
	}
	for index, node := range prepared.nodes {
		if err := upsertWorkflowNode(ctx, q, node, int64(index*100), "save workflow node"); err != nil {
			return err
		}
	}
	for index, group := range prepared.transitionGroups {
		if err := upsertWorkflowTransitionGroup(ctx, q, group, int64(index*100), "save workflow transition group"); err != nil {
			return err
		}
	}
	for index, edge := range prepared.edges {
		if err := upsertWorkflowEdge(ctx, q, edge, int64(index*100), "save workflow edge"); err != nil {
			return err
		}
	}
	return nil
}

func stageWorkflowGraphSaveKeyChanges(ctx context.Context, q *sqlitegen.Queries, current preparedWorkflowGraphSave) error {
	// Free scoped keys for swaps without touching graph links or ordered collections.
	for _, group := range current.nodeGroups {
		id, err := runtimeids.GraphEntityIDBlob(group.ID)
		if err != nil {
			return err
		}
		updated, err := q.UpdateWorkflowNodeGroupKey(ctx, sqlitegen.UpdateWorkflowNodeGroupKeyParams{ID: id, GroupKey: uuid.NewString()})
		if err := expectAffectedRowCount(updated, err, "stage workflow node group key"); err != nil {
			return err
		}
	}
	for _, node := range current.nodes {
		id, err := runtimeids.GraphEntityIDBlob(string(node.ID))
		if err != nil {
			return err
		}
		updated, err := q.UpdateWorkflowNodeKey(ctx, sqlitegen.UpdateWorkflowNodeKeyParams{ID: id, NodeKey: uuid.NewString()})
		if err := expectAffectedRowCount(updated, err, "stage workflow node key"); err != nil {
			return err
		}
	}
	for _, group := range current.transitionGroups {
		id, err := runtimeids.GraphEntityIDBlob(string(group.ID))
		if err != nil {
			return err
		}
		updated, err := q.UpdateWorkflowTransitionGroupKey(ctx, sqlitegen.UpdateWorkflowTransitionGroupKeyParams{ID: id, TransitionID: uuid.NewString()})
		if err := expectAffectedRowCount(updated, err, "stage workflow transition group id"); err != nil {
			return err
		}
	}
	for _, edge := range current.edges {
		id, err := runtimeids.GraphEntityIDBlob(string(edge.ID))
		if err != nil {
			return err
		}
		updated, err := q.UpdateWorkflowEdgeKey(ctx, sqlitegen.UpdateWorkflowEdgeKeyParams{ID: id, EdgeKey: uuid.NewString()})
		if err := expectAffectedRowCount(updated, err, "stage workflow edge key"); err != nil {
			return err
		}
	}
	return nil
}

func normalizeNodeGroupName(name *string) *string {
	if name == nil {
		return nil
	}
	return new(strings.TrimSpace(*name))
}

func upsertWorkflowNodeGroup(ctx context.Context, q *sqlitegen.Queries, group workflow.NodeGroup, op string) error {
	id, err := runtimeids.GraphEntityIDBlob(group.ID)
	if err != nil {
		return err
	}
	updated, err := q.UpsertWorkflowNodeGroup(ctx, sqlitegen.UpsertWorkflowNodeGroupParams{
		ID:          id,
		WorkflowID:  group.WorkflowID,
		GroupKey:    string(group.Key),
		DisplayName: metadata.NullableString(group.DisplayName),
		SortOrder:   group.SortOrder,
	})
	return expectAffectedRowCount(updated, err, op)
}

func upsertWorkflowNode(ctx context.Context, q *sqlitegen.Queries, node NodeRecord, sortOrder int64, op string) error {
	id, err := runtimeids.GraphEntityIDBlob(string(node.ID))
	if err != nil {
		return err
	}
	groupID, err := nullableGraphIdentityArgument(node.GroupID)
	if err != nil {
		return err
	}
	updated, err := q.UpsertWorkflowNode(ctx, sqlitegen.UpsertWorkflowNodeParams{
		ID:             id,
		WorkflowID:     node.WorkflowID,
		NodeKey:        string(node.Key),
		Kind:           string(node.Kind),
		DisplayName:    strings.TrimSpace(node.DisplayName),
		SubagentRole:   strings.TrimSpace(node.SubagentRole),
		CompletionMode: nodeCompletionMode(node),
		ScriptPath:     nullableString(node.ScriptPath),
		GroupID:        groupID,
		SortOrder:      sortOrder,
	})
	if err != nil {
		return fmt.Errorf("%s %q: %w", op, node.ID, err)
	}
	if err := expectAffectedRowCount(updated, err, op); err != nil {
		return err
	}
	if err := q.DeleteWorkflowJoinProviders(ctx, id); err != nil {
		return err
	}
	for index, provider := range node.JoinInputProviders {
		edgeID, err := runtimeids.GraphEntityIDBlob(string(provider.ProviderEdgeID))
		if err != nil {
			return err
		}
		if err := q.InsertWorkflowJoinProvider(ctx, sqlitegen.InsertWorkflowJoinProviderParams{
			NodeID: id, SortOrder: int64(index), InputName: provider.InputName, ProviderEdgeID: edgeID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func upsertWorkflowTransitionGroup(ctx context.Context, q *sqlitegen.Queries, group workflow.TransitionGroup, sortOrder int64, op string) error {
	id, err := runtimeids.GraphEntityIDBlob(string(group.ID))
	if err != nil {
		return err
	}
	sourceNodeID, err := runtimeids.GraphEntityIDBlob(string(group.SourceNodeID))
	if err != nil {
		return err
	}
	updated, err := q.UpsertWorkflowTransitionGroup(ctx, sqlitegen.UpsertWorkflowTransitionGroupParams{
		ID:           id,
		SourceNodeID: sourceNodeID,
		TransitionID: strings.TrimSpace(string(group.TransitionID)),
		DisplayName:  strings.TrimSpace(group.DisplayName),
		Description:  strings.TrimSpace(group.Description),
		SortOrder:    sortOrder,
		WorkflowID:   group.WorkflowID,
	})
	return expectAffectedRowCount(updated, err, op)
}

func upsertWorkflowEdge(ctx context.Context, q *sqlitegen.Queries, edge workflow.Edge, sortOrder int64, op string) error {
	id, err := runtimeids.GraphEntityIDBlob(string(edge.ID))
	if err != nil {
		return err
	}
	groupID, err := runtimeids.GraphEntityIDBlob(string(edge.TransitionGroupID))
	if err != nil {
		return err
	}
	targetNodeID, err := runtimeids.GraphEntityIDBlob(string(edge.TargetNodeID))
	if err != nil {
		return err
	}
	contextSource := workflow.CanonicalContextSource(edge.ContextSource)
	requiresApproval := int64(0)
	if edge.RequiresApproval {
		requiresApproval = 1
	}
	assigneeSelection := workflow.DefaultAssigneeSelection(edge.AssigneeSelection)
	thinkingSelection := workflow.DefaultThinkingSelection(edge.ThinkingSelection)
	updated, err := q.UpsertWorkflowEdge(ctx, sqlitegen.UpsertWorkflowEdgeParams{
		ID:                   id,
		TransitionGroupID:    groupID,
		EdgeKey:              string(edge.Key),
		TargetNodeID:         targetNodeID,
		AssigneeSelection:    string(assigneeSelection),
		ThinkingSelection:    string(thinkingSelection),
		RequiresApproval:     requiresApproval,
		ContextMode:          string(edge.ContextMode),
		ContextSourceKind:    string(contextSource.Kind),
		ContextSourceNodeKey: string(contextSource.NodeKey),
		PromptTemplate:       edge.PromptTemplate,
		SortOrder:            sortOrder,
		WorkflowID:           edge.WorkflowID,
	})
	if err := expectAffectedRowCount(updated, err, op); err != nil {
		return err
	}
	if err := q.DeleteWorkflowParameters(ctx, id); err != nil {
		return err
	}
	for index, parameter := range edge.Parameters {
		parameter = parameter.Canonical()
		if err := q.InsertWorkflowParameter(ctx, sqlitegen.InsertWorkflowParameterParams{
			EdgeID: id, SortOrder: int64(index), ParameterKey: parameter.Key,
			Description: parameter.Description, Purpose: string(parameter.Purpose),
		}); err != nil {
			return err
		}
	}
	if err := q.DeleteWorkflowInputBindings(ctx, id); err != nil {
		return err
	}
	for index, binding := range edge.InputBindings {
		if err := q.InsertWorkflowInputBinding(ctx, sqlitegen.InsertWorkflowInputBindingParams{
			EdgeID: id, SortOrder: int64(index), Name: binding.Name,
			Source: string(binding.Source), Field: binding.Field,
		}); err != nil {
			return err
		}
	}
	if err := q.DeleteWorkflowOutputRequirements(ctx, id); err != nil {
		return err
	}
	for index, requirement := range edge.OutputRequirements {
		if err := q.InsertWorkflowOutputRequirement(ctx, sqlitegen.InsertWorkflowOutputRequirementParams{
			EdgeID: id, SortOrder: int64(index), FieldName: requirement.FieldName,
		}); err != nil {
			return err
		}
	}
	return nil
}

func expectAffectedRowCount(count int64, err error, op string) error {
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if count != 1 {
		return fmt.Errorf("%s: %w", op, sql.ErrNoRows)
	}
	return nil
}
