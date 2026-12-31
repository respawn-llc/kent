package transport

import (
	"bytes"
	"context"
	"core/internal/testharness/idfixture"
	"database/sql"
	"errors"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/testsetup"
	"core/server/core"
	"core/server/metadata"
	"core/server/metadata/sqlitegen"
	"core/server/workflowstore"
	worktree "core/server/worktreeservice"
	"core/shared/apicontract"
	remoteclient "core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/serverapi"
	"core/shared/workflowcontract"
	"core/shared/worktreecontract"

	"github.com/google/uuid"
	"golang.org/x/net/websocket"
	"google.golang.org/protobuf/proto"
)

type taskCreateConflictService struct {
	apicontract.WorkflowService
}

func (s *taskCreateConflictService) CreateWorkflowTask(context.Context, *taskpb.CreateRequest) (*taskpb.CreateSuccess, error) {
	return nil, workflowstore.TaskCreateConflictError{Reason: workflowstore.TaskCreateConflictSerialization}
}

type taskStartResolutionFailureService struct {
	apicontract.WorkflowService
	failure error
}

type taskStartGitFailureRunner struct {
	delegate   *testsetup.GitEmulator
	branchName string
	addOutput  []byte
	addFailed  bool
}

func (r *taskStartGitFailureRunner) Output(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if len(args) >= 4 && slices.Equal(args[:4], []string{"worktree", "add", "-b", r.branchName}) {
		r.addFailed = true
		return nil, errors.New(string(r.addOutput))
	}
	return r.delegate.Output(ctx, dir, args...)
}

func (r *taskStartGitFailureRunner) Run(ctx context.Context, dir string, args ...string) ([]byte, int, error) {
	if r.addFailed && slices.Equal(args, []string{
		"rev-parse", "--verify", "--quiet", "refs/heads/" + r.branchName + "^{object}",
	}) {
		return []byte("branch exists"), 0, nil
	}
	return r.delegate.Run(ctx, dir, args...)
}

type taskMoveValidationService struct {
	apicontract.WorkflowService
	failure error
}

func (s *taskMoveValidationService) PreviewWorkflowTaskMove(context.Context, *taskpb.MovePreviewRequest) (*taskpb.MovePreviewSuccess, error) {
	return nil, s.failure
}

func (s *taskMoveValidationService) MoveWorkflowTask(context.Context, *taskpb.MoveRequest) (*taskpb.MoveSuccess, error) {
	return nil, s.failure
}

func TestTaskMoveValidationRoundTrip(t *testing.T) {
	for _, test := range []struct {
		name    string
		failure error
		field   string
	}{
		{"unlinked destination", workflowstore.ErrManualMoveDestinationUnlinked, "target_node_id"},
		{"executable destination", workflowstore.ErrManualMoveDestinationExecutable, "target_node_id"},
		{"in-progress source", workflowstore.ErrManualMoveSourceInProgress, "task_id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			app, _ := newGatewayTestCore(t, true, true)
			defer func() { _ = app.Close() }()
			gateway, err := NewGateway(&gatewayCloseDependencies{
				GatewayDependencies: app,
				workflow:            &taskMoveValidationService{WorkflowService: app.WorkflowClient(), failure: test.failure},
			}, gatewayTestIdentity())
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(gateway.Handler())
			defer server.Close()
			conn := dialGateway(t, server)
			defer func() { _ = conn.Close() }()
			handshakeGateway(t, conn)
			taskID, nodeID := uuid.NewString(), uuid.NewString()
			service := taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskLifecycleService")
			var preview taskpb.MovePreviewResult
			callGatewayDescriptor(t, conn, "preview", service.Methods().ByName("PreviewMove"), &taskpb.MovePreviewRequest{TaskId: taskID, TargetNodeId: nodeID}, &preview)
			if preview.GetError().GetInvalidRequest().GetField() != test.field {
				t.Fatalf("preview=%v", &preview)
			}
			var move taskpb.MoveResult
			callGatewayDescriptor(t, conn, "move", service.Methods().ByName("Move"), &taskpb.MoveRequest{TaskId: taskID, TargetNodeId: nodeID}, &move)
			if move.GetError().GetInvalidRequest().GetField() != test.field {
				t.Fatalf("move=%v", &move)
			}
		})
	}
}

func (s *taskStartResolutionFailureService) StartWorkflowTask(context.Context, *taskpb.StartRequest) (*taskpb.StartSuccess, error) {
	return nil, s.failure
}

func TestTaskCreateSerializationConflictRoundTrip(t *testing.T) {
	app, _ := newGatewayTestCore(t, true, true)
	defer func() { _ = app.Close() }()
	gateway, err := NewGateway(&gatewayCloseDependencies{
		GatewayDependencies: app,
		workflow:            &taskCreateConflictService{WorkflowService: app.WorkflowClient()},
	}, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gateway.Handler())
	defer server.Close()
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	result, err := remote.CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: app.ProjectID(), Title: "Concurrent creation",
	})
	var conflict *remoteclient.TaskCreateError
	if result != nil || !errors.As(err, &conflict) {
		t.Fatalf("Create = %v, %T %v; want typed conflict", result, err, err)
	}
	if conflict.Failure.GetCreateConflict().GetReason() != taskpb.CreateConflictReason_CREATE_CONFLICT_REASON_SERIALIZATION {
		t.Fatalf("Create lost serialization conflict detail: %v", conflict.Failure)
	}
}

func TestTaskStartDefaultBranchResolutionFailureRoundTrip(t *testing.T) {
	app, _ := newGatewayTestCore(t, true, true)
	defer func() { _ = app.Close() }()
	diagnostic := "local remote HEAD inspection failed"
	gateway, err := NewGateway(&gatewayCloseDependencies{
		GatewayDependencies: app,
		workflow: &taskStartResolutionFailureService{
			WorkflowService: app.WorkflowClient(),
			failure: &serverapi.WorkflowExecutionTargetResolutionError{
				Target: serverapi.WorkflowExecutionTargetResolutionDefaultBranch{},
				Code:   workflowcontract.ExecutionTargetUnavailableCauseGitFailure, Diagnostic: &diagnostic,
			},
		},
	}, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gateway.Handler())
	defer server.Close()
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()

	response, err := remote.StartWorkflowTask(t.Context(), &taskpb.StartRequest{
		TaskId:           uuid.NewString(),
		SetupOperationId: worktreecontract.NewSetupOperationID().String(),
		ExecutionTarget: &taskpb.ExecutionTargetSelection{
			Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_DEFAULT_BRANCH,
		},
	})
	var resolutionErr *serverapi.WorkflowExecutionTargetResolutionError
	if response != nil || !errors.As(err, &resolutionErr) {
		t.Fatalf("StartWorkflowTask round trip = %+v, %T %v; want typed resolution failure", response, err, err)
	}
	_, isDefaultBranch := resolutionErr.Target.(serverapi.WorkflowExecutionTargetResolutionDefaultBranch)
	if !isDefaultBranch ||
		resolutionErr.Code != workflowcontract.ExecutionTargetUnavailableCauseGitFailure ||
		resolutionErr.Diagnostic == nil || *resolutionErr.Diagnostic != diagnostic {
		t.Fatalf("StartWorkflowTask round trip = %+v, %T %+v; want default-branch Git failure with diagnostic", response, err, resolutionErr)
	}
}

func TestTaskStartPreservesGitCheckoutDiagnostic(t *testing.T) {
	const branchName = "feature/task-start-git-cause"
	const injectedDiagnosticTail = "git-lfs filter-process: git-lfs: command not found \xff"
	const diagnosticTail = "git-lfs filter-process: git-lfs: command not found \uFFFD"
	injectedDiagnostic := append(bytes.Repeat([]byte{'x'}, 16<<20), []byte(injectedDiagnosticTail)...)
	runner := &taskStartGitFailureRunner{
		delegate:   testsetup.NewGitEmulator(),
		branchName: branchName,
		addOutput:  injectedDiagnostic,
	}
	app, _ := newGatewayTestCoreWithGitInspectorFactory(
		t,
		true,
		true,
		testsetup.OpenMemoryRecordStore,
		false,
		func(workspace string) *worktree.GitInspector {
			runner.delegate.RegisterRepository(t, workspace)
			return worktree.NewGitInspector(runner)
		},
	)
	defer func() { _ = app.Close() }()
	settings := app.Config().Settings
	settings.Subagents["coder"] = config.SubagentRole{
		AgentCallable:    true,
		WorkflowSubagent: true,
		Sources: map[string]config.Origin{
			"agent_callable":    {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "agent_callable"}},
			"workflow_subagent": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "workflow_subagent"}},
		},
	}
	server := newGatewayHTTPTestServer(t, app)
	defer server.Close()
	task := createGatewaySearchableTask(t, app)
	remote, err := remoteclient.DialRemote(
		t.Context(),
		remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)),
	)
	if err != nil {
		t.Fatalf("DialRemote: %v", err)
	}
	defer func() { _ = remote.Close() }()

	setupOperationID := worktreecontract.NewSetupOperationID()
	setupSubscription, err := remote.SubscribeWorktreeSetup(t.Context(), &worktreepb.SetupSubscribeRequest{
		SetupOperationId: setupOperationID.String(),
	})
	if err != nil {
		t.Fatalf("SubscribeWorktreeSetup: %v", err)
	}
	defer func() { _ = setupSubscription.Close() }()

	result, err := remote.StartWorkflowTask(t.Context(), &taskpb.StartRequest{
		TaskId:           task.Id,
		SetupOperationId: setupOperationID.String(),
		ExecutionTarget: &taskpb.ExecutionTargetSelection{
			Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD,
		},
		BranchName: proto.String(branchName),
	})
	var branchErr *serverapi.WorkflowTaskInitialBranchError
	if result != nil ||
		!errors.As(err, &branchErr) ||
		branchErr.Reason != serverapi.WorkflowTaskInitialBranchErrorReasonLocalCollision ||
		branchErr.BranchName != branchName {
		t.Fatalf("StartWorkflowTask = %+v, %T %v; want local collision for %q", result, err, err, branchName)
	}
	cause := errors.Unwrap(branchErr)
	if cause == nil {
		t.Fatal("StartWorkflowTask lost the Git diagnostic cause")
	}
	projectedDiagnostic := cause.Error()
	if !utf8.ValidString(projectedDiagnostic) ||
		!strings.Contains(projectedDiagnostic, diagnosticTail) {
		t.Fatalf(
			"StartWorkflowTask diagnostic is valid=%t, gitDiagnosticPresent=%t",
			utf8.ValidString(projectedDiagnostic),
			strings.Contains(projectedDiagnostic, diagnosticTail),
		)
	}

	setupEvent, err := setupSubscription.Next(t.Context())
	if err != nil {
		t.Fatalf("read Task Start setup event: %v", err)
	}
	setupDiagnostic := setupEvent.GetFailed().GetDiagnostic()
	if !utf8.ValidString(setupDiagnostic) ||
		!strings.Contains(setupDiagnostic, diagnosticTail) ||
		utf8.RuneCountInString(setupDiagnostic) > serverapi.WorkflowTaskInitialBranchDiagnosticMaxRunes {
		t.Fatalf(
			"Task Start setup diagnostic is valid=%t, gitDiagnosticPresent=%t, runeCount=%d",
			utf8.ValidString(setupDiagnostic),
			strings.Contains(setupDiagnostic, diagnosticTail),
			utf8.RuneCountInString(setupDiagnostic),
		)
	}

	detail, err := remote.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: proto.String(task.Id)})
	if err != nil {
		t.Fatalf("GetWorkflowTask after failed Start: %v", err)
	}
	if detail.GetTask().GetStatus().GetKind() != taskpb.TaskStatusKind_TASK_STATUS_KIND_BACKLOG ||
		detail.GetTask().GetExecutionTarget() != nil {
		t.Fatalf("Task after failed Start = %+v; want Backlog without locked Execution Target", detail.GetTask())
	}
}

func TestWorkflowBinaryTaskUnicodeBodyCreateReadEditRoundTrip(t *testing.T) {
	app, server := newGatewayTestServer(t)
	defer server.Close()
	defer func() { _ = app.Close() }()
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()

	_, err = app.WorkflowClient().CreateAndLinkWorkflowToProject(t.Context(), &pb.CreateAndLinkProjectRequest{
		Name:          "Unicode preview Workflow",
		ProjectId:     app.ProjectID(),
		DefaultPolicy: pb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_IF_PROJECT_HAS_NONE.Enum(),
	})
	if err != nil {
		t.Fatalf("CreateAndLinkWorkflowToProject: %v", err)
	}

	body := "a" + strings.Repeat("я", 60)
	created, err := remote.CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: app.ProjectID(),
		Title:     "Unicode body preview",
		Body:      proto.String(body),
	})
	if err != nil {
		t.Fatalf("CreateWorkflowTask: %v", err)
	}
	taskID := created.GetTask().GetId()
	if got := created.GetTask().GetBodyPreview(); got != body {
		t.Fatalf("created Task preview = %q, want %q", got, body)
	}

	initialDetail, err := remote.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: proto.String(taskID)})
	if err != nil {
		t.Fatalf("GetWorkflowTask after create: %v", err)
	}
	if initialDetail.GetTask().GetBody() != body ||
		initialDetail.GetTask().GetSummary().GetId() != taskID ||
		initialDetail.GetTask().GetSummary().GetBodyPreview() != body {
		t.Fatalf("created Task detail = %+v, want ID %q and full body %q", initialDetail.GetTask(), taskID, body)
	}

	updatedBody := "😀" + strings.Repeat("я", 96)
	updatedPreview := "😀" + strings.Repeat("я", 95)
	updated, err := remote.UpdateWorkflowTask(t.Context(), &taskpb.UpdateRequest{
		TaskId: taskID,
		Body:   proto.String(updatedBody),
	})
	if err != nil {
		t.Fatalf("UpdateWorkflowTask: %v", err)
	}
	if updated.GetTask().GetId() != taskID || updated.GetTask().GetBodyPreview() != updatedPreview {
		t.Fatalf("updated Task summary = %+v, want ID %q and preview %q", updated.GetTask(), taskID, updatedPreview)
	}

	updatedDetail, err := remote.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: proto.String(taskID)})
	if err != nil {
		t.Fatalf("GetWorkflowTask after update: %v", err)
	}
	if updatedDetail.GetTask().GetBody() != updatedBody ||
		updatedDetail.GetTask().GetSummary().GetId() != taskID ||
		updatedDetail.GetTask().GetSummary().GetBodyPreview() != updatedPreview {
		t.Fatalf("updated Task detail = %+v, want ID %q and full body %q", updatedDetail.GetTask(), taskID, updatedBody)
	}
}

func TestTaskDeleteBranchCleanupRoundTrip(t *testing.T) {
	for _, mode := range []string{"unmerged", "merged", "no worktree"} {
		t.Run(mode, func(t *testing.T) {
			app, _ := newFileGatewayTestCore(t, true, true)
			server := newGatewayHTTPTestServer(t, app)
			task := createGatewaySearchableTask(t, app)
			store := app.MetadataStore()
			workspace, err := store.ResolveProjectSourceWorkspace(t.Context(), app.ProjectID())
			if err != nil {
				t.Fatal(err)
			}
			var created *worktreepb.CreateSuccess
			if mode != "no worktree" {
				initGatewayGitWorkspace(t, workspace.CanonicalRootPath)
				created, err = app.WorktreeClient().CreateWorktree(t.Context(), &worktreepb.CreateRequest{
					SetupOperationId: uuid.NewString(),
					Scope: &worktreepb.ManagementScope{Scope: &worktreepb.ManagementScope_Workspace{
						Workspace: &worktreepb.WorkspaceManagementTarget{Target: &projectpb.SelectedProjectWorkspace{
							ProjectId: app.ProjectID(), WorkspaceId: workspace.ID,
						}},
					}},
					Spec: &worktreepb.CreateSpec{BaseRef: proto.String("HEAD"), CreateBranch: true, BranchName: proto.String(task.ShortId)},
				})
				if err != nil {
					t.Fatal(err)
				}
				facts := created.Worktree.Topology.GetRegistered().Kent
				updated, err := store.Queries().BindInitialTaskManagedWorktree(t.Context(), sqlitegen.BindInitialTaskManagedWorktreeParams{
					TaskID: idfixture.ParseTaskID(task.Id), ManagedWorktreeID: sql.NullString{String: facts.WorktreeId, Valid: true},
					UpdatedAtUnixMs: time.Now().UnixMilli(),
				})
				if err != nil || updated != 1 {
					t.Fatalf("bind: %d, %v", updated, err)
				}
				if mode == "unmerged" {
					runGatewayGit(t, facts.CanonicalRoot, "commit", "--allow-empty", "-m", "unmerged task work")
				}
			}
			remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = remote.Close() })
			result, err := remote.DeleteWorkflowTask(t.Context(), &taskpb.DeleteRequest{TaskId: task.Id})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := remote.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: proto.String(task.Id)}); !errors.Is(err, serverapi.ErrWorkflowTaskNotFound) {
				t.Fatalf("deleted Task lookup: %v", err)
			}
			if mode == "no worktree" {
				if result.BranchCleanup != nil {
					t.Fatalf("unexpected cleanup: %v", result)
				}
				return
			}
			facts := created.Worktree.Topology.GetRegistered().Kent
			if _, err := os.Stat(facts.CanonicalRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worktree remains: %v", err)
			}
			if _, err := store.GetWorktreeRecordByID(t.Context(), facts.WorktreeId); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("worktree record remains: %v", err)
			}
			want := worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_DELETED
			if mode == "unmerged" {
				want = worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED
				runGatewayGit(t, workspace.CanonicalRootPath, "show-ref", "--verify", "refs/heads/"+task.ShortId)
				if result.BranchCleanup.GetDiagnostic() == "" {
					t.Fatal("retained cleanup lost Git diagnostic")
				}
			}
			if result.BranchCleanup.GetKind() != want || result.BranchCleanup.GetBranchName() != task.ShortId {
				t.Fatalf("cleanup: %v, want %v for %s", result, want, task.ShortId)
			}
		})
	}
}

func TestTaskDeleteBlockedWorktreeRoundTrip(t *testing.T) {
	app, server := newGatewayTestServer(t)
	first := createGatewaySearchableTask(t, app)
	second, err := app.WorkflowClient().CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: app.ProjectID(), Title: "Other Task managing the same Worktree",
	})
	if err != nil {
		t.Fatal(err)
	}
	store := app.MetadataStore()
	workspace, err := store.ResolveProjectSourceWorkspace(t.Context(), app.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	worktreeID := uuid.NewString()
	if err := store.UpsertWorktreeRecord(t.Context(), metadata.WorktreeRecord{
		ID: worktreeID, WorkspaceID: workspace.ID, CanonicalRoot: t.TempDir(), Managed: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, taskID := range []string{first.Id, second.Task.Id} {
		updated, err := store.Queries().BindInitialTaskManagedWorktree(t.Context(), sqlitegen.BindInitialTaskManagedWorktreeParams{
			TaskID: idfixture.ParseTaskID(taskID), ManagedWorktreeID: sql.NullString{String: worktreeID, Valid: true},
			UpdatedAtUnixMs: time.Now().UnixMilli(),
		})
		if err != nil || updated != 1 {
			t.Fatalf("bind managed Worktree: rows=%d error=%v", updated, err)
		}
	}
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	_, err = remote.DeleteWorkflowTask(t.Context(), &taskpb.DeleteRequest{TaskId: first.Id})
	var blocked *worktreecontract.BlockedError
	if !errors.Is(err, worktreecontract.ErrWorktreeBlocked) || !errors.As(err, &blocked) || blocked.Details == nil {
		t.Fatalf("Task deletion lost the Worktree blocker: %T %v", err, err)
	}
	for _, expected := range []*taskpb.TaskSummary{first, second.Task} {
		retained, err := remote.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: proto.String(expected.Id)})
		if err != nil || retained.GetTask().GetSummary().GetTitle() != expected.Title {
			t.Fatalf("blocked deletion changed Task %q: %v, %v", expected.Id, retained, err)
		}
	}
}

type workflowCoreGate struct {
	*core.Core
	failure error
}

func TestWorkflowBinaryMissingCustomRefDraftRoundTrip(t *testing.T) {
	app, server := newGatewayTestServer(t)
	defer server.Close()
	defer func() { _ = app.Close() }()
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	created, err := remote.CreateWorkflow(t.Context(), &pb.CreateRequest{Name: "Custom ref Draft"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := remote.GetWorkflow(t.Context(), &pb.GetRequest{WorkflowId: created.Workflow.Id})
	if err != nil {
		t.Fatal(err)
	}
	graph := protoapi.WorkflowGraphDraftFromDefinition(current.Definition)
	metadata := &pb.GraphMetadata{
		Name:                  created.Workflow.Name,
		ExecutionTargetPolicy: &pb.ExecutionTargetConfiguration{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF},
	}
	preview, err := remote.PreviewWorkflowGraphSave(t.Context(), &pb.GraphSavePreviewRequest{
		WorkflowId: created.Workflow.Id, ExpectedVersion: created.Workflow.Version, Metadata: metadata, Graph: graph,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.CanSave {
		t.Fatalf("missing-ref Draft cannot be saved: %v", preview)
	}
	requireMissingCustomRefDiagnostic(t, preview.ValidationResults)
	saved, err := remote.SaveWorkflowGraph(t.Context(), &pb.GraphSaveRequest{
		WorkflowId: created.Workflow.Id, ExpectedVersion: created.Workflow.Version, Metadata: metadata, Graph: graph,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Saved || saved.Definition == nil {
		t.Fatalf("Draft save = %v", saved)
	}
	requireMissingCustomRefDiagnostic(t, saved.ValidationResults)
	reopened, err := remote.GetWorkflow(t.Context(), &pb.GetRequest{WorkflowId: created.Workflow.Id})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := remote.ListWorkflows(t.Context(), &pb.ListRequest{WorkflowId: &created.Workflow.Id})
	if err != nil || len(listed.GetWorkflows()) != 1 {
		t.Fatalf("List Draft = %v, %v", listed, err)
	}
	for _, record := range []*pb.WorkflowRecord{saved.Definition.Workflow, reopened.Definition.Workflow, listed.Workflows[0]} {
		if record.ExecutionTargetPolicy.Mode != pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF || record.ExecutionTargetPolicy.CustomRef != nil {
			t.Fatalf("missing-ref policy changed: %v", record.ExecutionTargetPolicy)
		}
	}
}

func requireMissingCustomRefDiagnostic(t *testing.T, results []*pb.ModeValidationResult) {
	t.Helper()
	for _, result := range results {
		for _, diagnostic := range result.Result.Errors {
			if diagnostic.Code == pb.ValidationErrorCode_VALIDATION_ERROR_CODE_EXECUTION_TARGET_CUSTOM_REF_REQUIRED {
				return
			}
		}
	}
	t.Fatalf("missing custom-ref diagnostic: %v", results)
}

func TestWorkflowTaskListReportsExcludedLabelIdentity(t *testing.T) {
	app, server := newGatewayTestServer(t)
	defer server.Close()
	defer func() { _ = app.Close() }()
	createGatewaySearchableTask(t, app)
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	other := testsetup.ProjectForWorkspace(t, app.MetadataStore(), t.TempDir())
	foreign, err := remote.CreateWorkflowProjectLabel(t.Context(), &pb.ProjectLabelCreateRequest{ProjectId: other.ProjectID, Name: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	const missing = "00000000-0000-4000-8000-000000000001"
	for id, want := range map[string]proto.Message{
		missing:          &taskpb.LabelNotFoundDetails{ProjectId: app.ProjectID(), LabelId: missing},
		foreign.Label.Id: &taskpb.WrongProjectDetails{ProjectId: app.ProjectID(), LabelId: foreign.Label.Id},
	} {
		_, err := remote.ListWorkflowTasks(t.Context(), &taskpb.ListRequest{
			ProjectId: proto.String(app.ProjectID()),
			LabelFilter: &taskpb.LabelFilter{Filter: &taskpb.LabelFilter_Named{Named: &taskpb.NamedLabelFilter{
				Mode: taskpb.NamedLabelFilterMode_NAMED_LABEL_FILTER_MODE_ANY, ExcludedLabelIds: []string{id},
			}}},
		})
		var failure *remoteclient.WorkflowLabelError
		if !errors.As(err, &failure) || !proto.Equal(failure.Detail, want) {
			t.Fatalf("excluded label %s: got %+v (%v), want %v", id, failure, err, want)
		}
	}
}

func TestWorkflowBinaryLabelsInteroperateWithTaskDetails(t *testing.T) {
	app, server := newGatewayTestServer(t)
	defer server.Close()
	defer func() { _ = app.Close() }()
	task := createGatewaySearchableTask(t, app)
	remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	created, err := remote.CreateWorkflowProjectLabel(t.Context(), &pb.ProjectLabelCreateRequest{ProjectId: app.ProjectID(), Name: "Priority"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = remote.CreateWorkflowProjectLabel(t.Context(), &pb.ProjectLabelCreateRequest{ProjectId: app.ProjectID(), Name: "priority"})
	var failure *remoteclient.WorkflowLabelError
	if !errors.As(err, &failure) {
		t.Fatalf("duplicate label failure = %v", err)
	}
	if detail, ok := failure.Detail.(*pb.LabelNameConflictDetails); !ok || detail.ProjectId != app.ProjectID() {
		t.Fatalf("duplicate label detail = %v", failure.Detail)
	}
	updated, err := remote.UpdateWorkflowTaskLabels(t.Context(), &taskpb.LabelsUpdateRequest{
		TaskId: task.Id, AddLabelIds: []string{created.Label.Id},
	})
	if err != nil {
		t.Fatal(err)
	}
	assignment, err := remote.GetWorkflowTaskLabels(t.Context(), &taskpb.LabelsGetRequest{TaskId: task.Id})
	if err != nil {
		t.Fatal(err)
	}
	detail, err := remote.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: proto.String(task.Id)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(updated.Assignment.LabelIds, []string{created.Label.Id}) ||
		!slices.Equal(assignment.Assignment.LabelIds, updated.Assignment.LabelIds) ||
		!slices.Equal(detail.Task.LabelIds, updated.Assignment.LabelIds) {
		t.Fatalf("label assignments disagree: %v, %v, %v", updated, assignment, detail.Task.LabelIds)
	}
	normalized, err := remote.CreateWorkflowProjectLabel(t.Context(), &pb.ProjectLabelCreateRequest{
		ProjectId: app.ProjectID(), Name: " " + strings.Repeat("e\u0301", 64) + " ",
	})
	if err != nil || normalized.GetLabel().GetName() != strings.Repeat("é", 64) {
		t.Fatalf("normalized label at limit = %v, %v", normalized, err)
	}
	renamed, err := remote.RenameWorkflowProjectLabel(t.Context(), &pb.ProjectLabelRenameRequest{
		ProjectId: app.ProjectID(), LabelId: normalized.Label.Id, Name: " " + strings.Repeat("a\u0301", 64) + " ",
	})
	if err != nil || renamed.GetLabel().GetName() != strings.Repeat("á", 64) {
		t.Fatalf("renamed normalized label at limit = %v, %v", renamed, err)
	}
}

func TestWorkflowBinaryRejectsWrongEncodingAndMalformedPayloadWithoutClosingConnection(t *testing.T) {
	app, server := newGatewayTestServer(t)
	defer server.Close()
	defer func() { _ = app.Close() }()
	conn := dialGateway(t, server)
	defer func() { _ = conn.Close() }()
	handshakeGateway(t, conn)
	if err := websocket.Message.Send(conn, "unsupported application frame"); err != nil {
		t.Fatal(err)
	}
	var rejected []byte
	if err := websocket.Message.Receive(conn, &rejected); err != nil {
		t.Fatal(err)
	}
	failure, err := protoapi.DecodeEnvelope(rejected)
	if err != nil {
		t.Fatal(err)
	}
	if failure.GetTransportFailure().GetCode() != sharedpb.TransportFailureCode_TRANSPORT_FAILURE_CODE_MALFORMED_ENVELOPE || failure.GetTransportFailure().Correlation != nil {
		t.Fatalf("text rejection = %v", failure)
	}
	method := pb.File_kent_api_workflow_definition_workflow_definition_proto.Services().ByName("WorkflowDefinitionService").Methods().ByName("List")
	envelope := callGatewayDescriptorPayload(t, conn, "malformed-workflow", method, []byte{0xff})
	if envelope.GetTransportFailure().GetCode() != sharedpb.TransportFailureCode_TRANSPORT_FAILURE_CODE_INVALID_PAYLOAD {
		t.Fatalf("malformed payload = %v", envelope)
	}
	var valid pb.ListResult
	callGatewayDescriptor(t, conn, "valid-workflow-list", method, &pb.ListRequest{}, &valid)
	if valid.GetSuccess() == nil {
		t.Fatalf("valid call after rejected payloads = %v", &valid)
	}
}

func (gate *workflowCoreGate) ActiveCore() (GatewayDependencies, error) { return nil, gate.failure }

func TestWorkflowBinaryAuthenticationAndReadiness(t *testing.T) {
	for _, test := range []struct {
		name      string
		readiness error
		want      error
	}{
		{name: "onboarding required", readiness: serverapi.OnboardingRequired(), want: serverapi.ErrServerNotReadyOnboardingRequired},
		{
			name: "activation failed",
			readiness: &serverapi.ServerNotReadyError{
				Details: &serverpb.ServerNotReadyDetails{Reason: serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ACTIVATION_FAILED},
				Cause:   errors.New("activation failed"),
			},
			want: serverapi.ErrServerNotReadyActivationFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app, _ := newGatewayTestCore(t, true, false)
			defer func() { _ = app.Close() }()
			gateway, err := NewStartupGateway(&workflowCoreGate{Core: app, failure: test.readiness}, gatewayTestIdentity())
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(gateway.Handler())
			defer server.Close()
			remote, err := remoteclient.DialRemote(t.Context(), remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = remote.Close() }()
			_, err = remote.CreateWorkflow(t.Context(), &pb.CreateRequest{Name: "Gated"})
			if !errors.Is(err, test.want) {
				t.Fatalf("Create failure = %v, want %v", err, test.want)
			}
			_, err = remote.UpdateWorkflowTaskLabels(t.Context(), &taskpb.LabelsUpdateRequest{TaskId: idfixture.UUID("task-1")})
			if !errors.Is(err, test.want) {
				t.Fatalf("Task label update failure = %v, want %v", err, test.want)
			}
			list, err := remote.ListWorkflows(t.Context(), &pb.ListRequest{})
			if !errors.Is(err, test.want) || list != nil {
				t.Fatalf("List failure = %v, want %v", err, test.want)
			}
		})
	}
}
