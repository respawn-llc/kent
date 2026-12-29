package workflowstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/mutationlane"
	"core/server/workflow"
	"core/shared/invariant"
	"core/shared/jsoncontract"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
	"github.com/google/uuid"
)

type Store struct {
	metadata            *metadata.Store
	db                  *sql.DB
	queries             *sqlitegen.Queries
	priorValuesContract jsoncontract.Internal
	roleResolver        workflow.RoleResolver
	now                 func() time.Time
	graphSaves          *mutationlane.MutationLaneRegistry[runtimeids.WorkflowID]
	eventMu             sync.RWMutex
	eventSink           WorkflowEventPublisher
	invariantPolicy     invariant.Policy
}

type Option func(*Store)

func WithRoleResolver(resolver workflow.RoleResolver) Option {
	return func(s *Store) {
		s.roleResolver = resolver
	}
}

func (s *Store) TargetAgentCatalog() workflow.TargetAgentCatalog {
	if s == nil {
		return nil
	}
	return s.roleResolver
}

func WithNow(now func() time.Time) Option {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

func WithDebug(debug bool) Option {
	return func(s *Store) {
		mode := invariant.ModeDiagnostic
		if debug {
			mode = invariant.ModePanic
		}
		s.invariantPolicy = invariant.NewPolicy(
			invariant.WithMode(mode),
			invariant.WithSink(workflowInvariantSlogSink{}),
		)
	}
}

func New(metadataStore *metadata.Store, opts ...Option) (*Store, error) {
	if metadataStore == nil || metadataStore.DB() == nil || metadataStore.Queries() == nil {
		return nil, errors.New("metadata store is required")
	}
	priorValues, err := jsoncontract.NewPreparer(false).Internal(
		"Workflow Store current-node prior values",
		workflow.MaterializedPriorValues{},
	)
	if err != nil {
		return nil, err
	}
	store := &Store{
		metadata:            metadataStore,
		db:                  metadataStore.DB(),
		queries:             metadataStore.Queries(),
		priorValuesContract: priorValues,
		now:                 func() time.Time { return time.Now().UTC() },
		graphSaves:          mutationlane.NewMutationLaneRegistry[runtimeids.WorkflowID](),
		eventSink:           noopWorkflowEventPublisher{},
		invariantPolicy:     invariant.NewPolicy(invariant.WithSink(workflowInvariantSlogSink{})),
	}
	for _, opt := range opts {
		opt(store)
	}
	return store, nil
}

func (s *Store) ListWorkflowTaskIDs(ctx context.Context, workflowID runtimeids.WorkflowID) ([]workflow.TaskID, error) {
	rows, err := s.queries.ListWorkflowTaskIDs(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	taskIDs := make([]workflow.TaskID, 0, len(rows))
	for _, row := range rows {
		taskID := workflow.TaskID(strings.TrimSpace(row))
		if taskID == "" {
			return nil, errors.New("workflow task id is blank")
		}
		taskIDs = append(taskIDs, taskID)
	}
	return taskIDs, nil
}

type WorkflowRecord struct {
	ID                    runtimeids.WorkflowID
	Name                  string
	Description           string
	Version               int64
	ExecutionTargetPolicy workflow.ExecutionTargetPolicy
	ProjectLink           *WorkflowListProjectLink
}

type WorkflowListProjectLink struct {
	ID         string
	Default    bool
	SourcePath *string
}

type NodeRecord struct {
	ID                 workflow.NodeID
	WorkflowID         runtimeids.WorkflowID
	Key                workflow.ModelKey
	Kind               workflow.NodeKind
	DisplayName        string
	GroupID            *string
	SubagentRole       string
	CompletionMode     string
	ScriptPath         string
	JoinInputProviders []workflow.JoinInputProvider
}

func nodeRecord(node workflow.Node) NodeRecord {
	identity := node.Identity()
	var groupID *string
	if id, ok := workflow.NodeGroupID(node); ok {
		groupID = &id
	}
	return NodeRecord{
		ID: identity.ID, WorkflowID: identity.WorkflowID, Key: identity.Key,
		Kind: node.Kind(), DisplayName: identity.DisplayName, GroupID: groupID,
		SubagentRole:       workflow.NodeSubagentRole(node),
		CompletionMode:     workflow.NodeCompletionMode(node),
		ScriptPath:         workflow.NodeScriptPath(node).String(),
		JoinInputProviders: workflow.NodeJoinInputProviders(node),
	}
}

func workflowNodeFromRecord(node NodeRecord) (workflow.Node, error) {
	scriptPath, _ := workflow.PresentScriptPath(node.ScriptPath)
	return workflow.NewNode(
		workflow.NodeIdentity{
			WorkflowID:  node.WorkflowID,
			ID:          node.ID,
			Key:         node.Key,
			DisplayName: node.DisplayName,
			GroupID:     node.GroupID,
		},
		node.Kind,
		workflow.NodeFields{
			SubagentRole:       node.SubagentRole,
			CompletionMode:     node.CompletionMode,
			JoinInputProviders: node.JoinInputProviders,
			ScriptPath:         scriptPath,
		},
	)
}

type WorkflowEventPublisher interface {
	PublishWorkflowEvent(context.Context, workflowcontract.Event) error
}

type noopWorkflowEventPublisher struct{}

func (noopWorkflowEventPublisher) PublishWorkflowEvent(context.Context, workflowcontract.Event) error {
	return nil
}

type ProjectWorkflowLinkRecord struct {
	ID         string
	ProjectID  string
	WorkflowID runtimeids.WorkflowID
	IsDefault  bool
}

type ProjectWorkflowUnlinkResult struct {
	LinkID     string
	ProjectID  string
	WorkflowID runtimeids.WorkflowID
	Unlinked   bool
	Blockers   []ProjectWorkflowUnlinkBlocker
}

type ProjectWorkflowUnlinkBlocker struct {
	Code    string
	Message string
	Count   int
	Tasks   []ProjectWorkflowUnlinkTaskReference
}

type ProjectWorkflowUnlinkTaskReference struct {
	TaskID  workflow.TaskID
	ShortID string
	Title   string
}

type TaskRecord struct {
	ID                              workflow.TaskID
	ProjectID                       string
	WorkflowID                      runtimeids.WorkflowID
	LinkID                          string
	ShortID                         string
	Title                           string
	Body                            string
	SourceURL                       string
	PRURL                           *string
	SourceWorkspaceID               string
	ManagedWorktreeID               *string
	PendingInitialManagedBranchName *string
	ExecutionTarget                 *ExecutionTargetSnapshot
	Version                         int64
}

// CurrentNodeStartContext is the live execution contract derived from one
// Current Node and the latest Workflow definition. It deliberately has no
// historical execution identity or frozen execution snapshot.
type CurrentNodeStartContext struct {
	Task                      TaskRecord
	Workflow                  WorkflowRecord
	Node                      NodeRecord
	CurrentNode               workflow.CurrentNode
	EnteringEdge              workflow.Edge
	SourceNodeKind            workflow.NodeKind
	ContextMode               workflow.ContextMode
	SourceSessionID           *runtimeids.SessionID
	PromptSessionID           *runtimeids.SessionID
	PriorSessionIDs           map[workflow.ModelKey]*runtimeids.SessionID
	IsFanoutBranch            bool
	AcceptedTransitionPath    AcceptedTransitionPath
	TransitionOptions         []workflow.CompletionTransition
	CompletionSchemaMayChange func(context.Context) (bool, error)
	TransitionPrompt          string
	ParameterValues           map[string]string
	ExecutionRoot             *ExecutionRoot
}

type AcceptedTransitionPath struct {
	SourceNodeDisplayName string
	TargetNodeDisplayName string
}

type CommentRecord struct {
	ID        string
	TaskID    workflow.TaskID
	Body      string
	Author    string
	AuthorID  string
	CreatedAt int64
	UpdatedAt int64
}

type CreateWorkflowRequest struct {
	Name        string
	Description string
}

type CreateAndLinkWorkflowRequest struct {
	Name          string
	Description   string
	ProjectID     string
	DefaultPolicy WorkflowLinkDefaultPolicy
}

type WorkflowLinkDefaultPolicy string

const (
	WorkflowLinkDefaultNever            WorkflowLinkDefaultPolicy = "never"
	WorkflowLinkDefaultAlways           WorkflowLinkDefaultPolicy = "always"
	WorkflowLinkDefaultIfProjectHasNone WorkflowLinkDefaultPolicy = "if_project_has_none"
)

type ListWorkflowsRequest struct {
	Offset     int
	Limit      int
	Query      string
	ProjectID  *string
	WorkflowID *runtimeids.WorkflowID
}

type ListWorkflowsResult struct {
	Workflows  []WorkflowRecord
	ProjectID  *string
	NextOffset *int
}

func (s *Store) CreateWorkflow(ctx context.Context, req CreateWorkflowRequest) (WorkflowRecord, error) {
	name := strings.TrimSpace(req.Name)
	now := s.now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowRecord{}, fmt.Errorf("begin workflow create tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	record, err := insertWorkflow(ctx, q, now, CreateWorkflowRequest{Name: name, Description: req.Description})
	if err != nil {
		return WorkflowRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkflowRecord{}, fmt.Errorf("commit workflow create tx: %w", err)
	}
	return record, nil
}

func (s *Store) CreateAndLinkWorkflow(ctx context.Context, req CreateAndLinkWorkflowRequest) (WorkflowRecord, ProjectWorkflowLinkRecord, error) {
	now := s.now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkflowRecord{}, ProjectWorkflowLinkRecord{}, fmt.Errorf("begin workflow create-and-link tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	record, err := insertWorkflow(ctx, q, now, CreateWorkflowRequest{Name: req.Name, Description: req.Description})
	if err != nil {
		return WorkflowRecord{}, ProjectWorkflowLinkRecord{}, err
	}
	link, err := s.linkWorkflowInTx(ctx, q, now, strings.TrimSpace(req.ProjectID), record.ID, req.DefaultPolicy)
	if err != nil {
		return WorkflowRecord{}, ProjectWorkflowLinkRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkflowRecord{}, ProjectWorkflowLinkRecord{}, fmt.Errorf("commit workflow create-and-link tx: %w", err)
	}
	return record, link, nil
}

func insertWorkflow(ctx context.Context, q *sqlitegen.Queries, now int64, req CreateWorkflowRequest) (WorkflowRecord, error) {
	name := strings.TrimSpace(req.Name)
	description := strings.TrimSpace(req.Description)
	workflowID := runtimeids.NewWorkflowID()
	policy := workflow.DefaultExecutionTargetPolicy()
	if inserted, err := q.InsertWorkflow(ctx, sqlitegen.InsertWorkflowParams{
		ID:                    workflowID,
		Name:                  name,
		Description:           description,
		Version:               1,
		ExecutionTargetPolicy: string(policy.Mode),
		CreatedAtUnixMs:       now,
		UpdatedAtUnixMs:       now,
	}); err != nil {
		return WorkflowRecord{}, fmt.Errorf("insert workflow: %w", err)
	} else if inserted != 1 {
		return WorkflowRecord{}, fmt.Errorf("workflow ID %s already exists", workflowID)
	}
	for order, node := range workflow.StarterNodes() {
		id, err := runtimeids.GraphEntityIDBlob(runtimeids.NewGraphEntityID())
		if err != nil {
			return WorkflowRecord{}, err
		}
		if err := q.InsertWorkflowNode(ctx, sqlitegen.InsertWorkflowNodeParams{ID: id, WorkflowID: workflowID, NodeKey: string(node.Key), Kind: string(node.Kind), DisplayName: node.Name, SortOrder: int64(order) * 1000}); err != nil {
			return WorkflowRecord{}, fmt.Errorf("insert %s node: %w", node.Key, err)
		}
	}
	return WorkflowRecord{ID: workflowID, Name: name, Description: description, Version: 1, ExecutionTargetPolicy: policy}, nil
}

func (s *Store) UpdateWorkflowInfo(ctx context.Context, workflowID runtimeids.WorkflowID, name string, description string) error {
	name = strings.TrimSpace(name)
	updated, err := s.queries.UpdateWorkflowInfo(ctx, sqlitegen.UpdateWorkflowInfoParams{ID: workflowID, Name: name, Description: strings.TrimSpace(description), UpdatedAtUnixMs: s.now().UnixMilli()})
	if err != nil {
		return fmt.Errorf("update workflow info: %w", err)
	}
	if updated == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) ListWorkflows(ctx context.Context, req ListWorkflowsRequest) (ListWorkflowsResult, error) {
	projectID := req.ProjectID
	workflowID := req.WorkflowID
	query := sqliteLowerASCII(strings.TrimSpace(req.Query))
	rows, err := s.queries.ListWorkflowRecordsPage(ctx, sqlitegen.ListWorkflowRecordsPageParams{
		PageLimit:   int64(req.Limit + 1),
		PageOffset:  int64(req.Offset),
		ProjectID:   metadata.NullableString(projectID),
		WorkflowID:  workflowID,
		SearchQuery: query,
	})
	if err != nil {
		return ListWorkflowsResult{}, err
	}
	var nextOffset *int
	if len(rows) > req.Limit {
		rows = rows[:req.Limit]
		nextOffset = new(req.Offset + len(rows))
	}
	out := make([]WorkflowRecord, 0, len(rows))
	for _, row := range rows {
		record := workflowRecordFromGetWorkflow(sqlitegen.Workflow{
			ID:                       row.ID,
			Name:                     row.Name,
			Description:              row.Description,
			Version:                  row.Version,
			ExecutionTargetPolicy:    row.ExecutionTargetPolicy,
			ExecutionTargetCustomRef: row.ExecutionTargetCustomRef,
		})
		if row.ProjectLinkDefault.Valid {
			path := metadata.OptionalString(row.SourcePath)
			if path != nil && row.SourceRoot.Valid {
				path = new(filepath.Join(row.SourceRoot.String, *path))
			}
			record.ProjectLink = &WorkflowListProjectLink{ID: row.ProjectLinkID.String, Default: row.ProjectLinkDefault.Int64 != 0, SourcePath: path}
		}
		out = append(out, record)
	}
	var responseProjectID *string
	if projectID != nil {
		value := *projectID
		responseProjectID = &value
	}
	return ListWorkflowsResult{Workflows: out, ProjectID: responseProjectID, NextOffset: nextOffset}, nil
}

func nodeCompletionMode(node NodeRecord) string {
	mode := strings.TrimSpace(node.CompletionMode)
	if node.Kind != workflow.NodeKindAgent {
		return ""
	}
	return mode
}

func executableNodeKind(kind workflow.NodeKind) bool {
	switch kind {
	case workflow.NodeKindAgent, workflow.NodeKindScript:
		return true
	default:
		return false
	}
}

func (s *Store) SetWorkflowEventPublisher(publisher WorkflowEventPublisher) {
	if s == nil {
		return
	}
	s.eventMu.Lock()
	if publisher == nil {
		publisher = noopWorkflowEventPublisher{}
	}
	s.eventSink = publisher
	s.eventMu.Unlock()
}

func (s *Store) PublishWorkflowEvent(ctx context.Context, event workflowcontract.Event) error {
	if event.OccurredAtUnixMs == 0 {
		event.OccurredAtUnixMs = s.now().UnixMilli()
	}
	if event.ProjectID != nil {
		event.ProjectID = new(*event.ProjectID)
	}
	if event.WorkflowID != nil {
		event.WorkflowID = new(*event.WorkflowID)
	}
	event.RelatedIDs = append([]string(nil), event.RelatedIDs...)
	s.eventMu.RLock()
	sink := s.eventSink
	s.eventMu.RUnlock()
	return sink.PublishWorkflowEvent(ctx, event)
}

func (s *Store) GetDefinition(ctx context.Context, workflowID runtimeids.WorkflowID) (workflow.Definition, WorkflowRecord, error) {
	if s == nil {
		return workflow.Definition{}, WorkflowRecord{}, errors.New("workflow store is required")
	}
	return GetDefinitionWithQueries(ctx, s.queries, workflowID)
}

// GetDefinitionWithQueries reads and decodes a Workflow definition through the
// supplied generated queries so callers can keep definition reads inside one
// transaction-owned query snapshot.
func GetDefinitionWithQueries(ctx context.Context, q *sqlitegen.Queries, workflowID runtimeids.WorkflowID) (workflow.Definition, WorkflowRecord, error) {
	if q == nil {
		return workflow.Definition{}, WorkflowRecord{}, errors.New("workflow queries are required")
	}
	return workflowDefinitionFromQueries(ctx, q, workflowID)
}

func workflowDefinitionFromQueries(ctx context.Context, q *sqlitegen.Queries, workflowID runtimeids.WorkflowID) (workflow.Definition, WorkflowRecord, error) {
	row, err := q.GetWorkflow(ctx, workflowID)
	if err != nil {
		return workflow.Definition{}, WorkflowRecord{}, err
	}
	record := workflowRecordFromGetWorkflow(row)
	prepared, err := currentWorkflowGraphSavePrepared(ctx, q, workflowID)
	if err != nil {
		return workflow.Definition{}, WorkflowRecord{}, err
	}
	definition, err := workflowDefinitionFromPreparedGraph(
		prepared,
		workflowID,
		row.Name,
		record.ExecutionTargetPolicy,
	)
	if err != nil {
		return workflow.Definition{}, WorkflowRecord{}, err
	}
	return definition, record, nil
}

func workflowRecordFromGetWorkflow(row sqlitegen.Workflow) WorkflowRecord {
	return WorkflowRecord{
		ID:          row.ID,
		Name:        row.Name,
		Description: row.Description,
		Version:     row.Version,
		ExecutionTargetPolicy: workflow.ExecutionTargetPolicy{
			Mode:      workflowcontract.ExecutionTargetMode(row.ExecutionTargetPolicy),
			CustomRef: metadata.OptionalString(row.ExecutionTargetCustomRef),
		}.Canonical(),
	}
}

func sqliteLowerASCII(value string) string {
	bytes := []byte(value)
	for index, current := range bytes {
		if current >= 'A' && current <= 'Z' {
			bytes[index] = current + ('a' - 'A')
		}
	}
	return string(bytes)
}

func prefixedID(prefix string) string {
	return prefix + "-" + uuid.NewString()
}

func nullableString(value string) sql.NullString {
	trimmed := strings.TrimSpace(value)
	return sql.NullString{String: trimmed, Valid: trimmed != ""}
}

func marshalJSONArray[T any](value []T) (string, error) {
	if value == nil {
		value = []T{}
	}
	return workflow.MarshalString(value)
}
