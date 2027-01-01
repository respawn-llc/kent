package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/internal/testharness/workflowfixture"
	"core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimewire"
	"core/server/transport"
	"core/server/workflow"
	"core/server/workflowconfig"
	"core/server/workflowstore"
	"core/shared/client"
	"core/shared/config"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/protocol"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/workflowcontract"
	"core/shared/worktreecontract"
)

type taskRecoveryFixture struct {
	app               *Core
	store             *workflowstore.Store
	binding           metadata.Binding
	task              workflowstore.TaskRecord
	original          metadata.WorktreeRecord
	first, second     *testsetup.StartBarrier
	client            *scriptedllm.Client
	moveTarget        workflow.NodeID
	stoppedTarget     chan *string
	beforePublication atomic.Pointer[testsetup.StartBarrier]
}

func newTaskRecoveryFixture(t *testing.T) *taskRecoveryFixture {
	return newTaskRecoveryFixtureWithResumeSteps(
		t,
		scriptedllm.FinalAnswer(`{"commentary":"completed"}`),
	)
}

func newTaskRecoveryFixtureWithResumeSteps(
	t *testing.T,
	resumeSteps ...scriptedllm.Step,
) *taskRecoveryFixture {
	return newTaskRecoveryFixtureWithRetirementGate(t, nil, resumeSteps...)
}

func newTaskRecoveryFixtureWithRetirementGate(t *testing.T, retirement *testsetup.StartBarrier, resumeSteps ...scriptedllm.Step) *taskRecoveryFixture {
	t.Helper()
	if len(resumeSteps) == 0 {
		t.Fatal("task recovery fixture requires at least one resumed response")
	}
	ctx := context.Background()
	workspace := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	testsetup.InitializeGitRepository(t, workspace)
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace})
	if err != nil {
		t.Fatal(err)
	}
	resolved.Config.Settings.Model = "gpt-6-sol"
	resolved.Config.Settings.Reviewer.Frequency = "off"
	resolved.Config.Settings.Workflow.CompletionMode = config.WorkflowCompletionModeStructuredOutput
	metadataStore := testsetup.OpenStore(t, resolved.Config.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, resolved.Config.WorkspaceRoot)

	first, second := testsetup.NewStartBarrier(), testsetup.NewStartBarrier()
	f := &taskRecoveryFixture{first: first, second: second, stoppedTarget: make(chan *string, 1)}
	t.Cleanup(first.Unblock)
	t.Cleanup(second.Unblock)
	firstStep := scriptedllm.FinalAnswer(`{"transition":"done","commentary":"completed"}`)
	firstStep.BeforeResponse = func(ctx context.Context) error {
		waitErr := first.ArriveAndWait(ctx)
		if waitErr != nil && retirement != nil {
			if err := retirement.ArriveAndWait(t.Context()); err != nil {
				return errors.Join(waitErr, err)
			}
		}
		target, err := f.store.GetTaskExecutionTargetContext(context.Background(), f.task.ID)
		if err != nil {
			return errors.Join(waitErr, err)
		}
		f.stoppedTarget <- target.Task.ManagedWorktreeID
		return waitErr
	}
	resumeSteps = append([]scriptedllm.Step(nil), resumeSteps...)
	firstResumeBeforeResponse := resumeSteps[0].BeforeResponse
	resumeSteps[0].BeforeResponse = func(ctx context.Context) error {
		if err := second.ArriveAndWait(ctx); err != nil {
			return err
		}
		if firstResumeBeforeResponse != nil {
			return firstResumeBeforeResponse(ctx)
		}
		return nil
	}
	steps := append([]scriptedllm.Step{firstStep}, resumeSteps...)
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: steps})
	app := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(),

		Options{MetadataStore: metadataStore, RuntimeClientFactory: func(ctx context.Context, req runtimewire.RuntimeClientRequest) (llm.Client, error) {
			if gate := f.beforePublication.Load(); gate != nil && req.Purpose == runtimewire.RuntimeClientPurposeWorkflow {
				if err := gate.ArriveAndWait(ctx); err != nil {
					return nil, err
				}
			}
			return client, nil
		}})
	if err := app.MetadataStore().SetProjectKey(ctx, binding.ProjectID, "REC"); err != nil {
		t.Fatal(err)
	}
	store, err := workflowstore.New(app.MetadataStore(), workflowstore.WithRoleResolver(workflowconfig.Catalog{App: resolved.Config}))
	if err != nil {
		t.Fatal(err)
	}
	taskID := createCoreInitialBranchTask(t, store, binding.ProjectID)
	target, err := store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	f.task, f.store, f.app, f.binding, f.client = target.Task, store, app, binding, client
	definition, _, err := store.GetDefinition(ctx, target.Task.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	var agent *workflow.NodeID
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindAgent {
			id := workflow.NodeIDOf(node)
			agent = &id
		}
	}
	if agent == nil {
		t.Fatal("recovery fixture has no Agent Node")
	}
	f.moveTarget = addCoreRecoveryMoveTarget(t, store, taskID, *agent)
	_, err = app.WorkflowClient().StartWorkflowTask(ctx, &taskpb.StartRequest{
		TaskId: taskID.String(), SetupOperationId: worktreecontract.NewSetupOperationID().String(),
		ExecutionTarget: &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitRecoveryModel(t, first, store, taskID)
	target, err = store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil || target.Task.ManagedWorktreeID == nil {
		t.Fatalf("initial managed target: %+v, %v", target, err)
	}
	original, err := app.MetadataStore().GetWorktreeRecordByID(ctx, *target.Task.ManagedWorktreeID)
	if err != nil {
		t.Fatal(err)
	}
	f.task, f.original = target.Task, original
	return f
}

func TestWorkflowResumeWaitsForInterruptedExecutionToRetire(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sessionOnly bool
		continueRun bool
	}{
		{name: "task"},
		{name: "session", sessionOnly: true},
		{name: "run continuation", sessionOnly: true, continueRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retirement := testsetup.NewStartBarrier()
			f := newTaskRecoveryFixtureWithRetirementGate(t, retirement, scriptedllm.FinalAnswer(`{"transition":"done","commentary":"completed"}`))
			defer retirement.Unblock()
			gateway, err := transport.NewGateway(f.app, protocol.ServerIdentity{ProtocolVersion: protocol.Version, ServerID: "workflow-resume-test", PID: os.Getpid()})
			if err != nil {
				t.Fatal(err)
			}
			defer gateway.Close()
			endpoint := httptest.NewServer(gateway.Handler())
			defer endpoint.Close()
			remote, err := client.DialRemote(t.Context(), client.WebSocketTarget("ws"+endpoint.URL[len("http"):]))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = remote.Close() }()
			nodes, err := f.store.ListCurrentNodes(t.Context(), f.task.ID)
			if err != nil || len(nodes) != 1 || nodes[0].SessionID == nil {
				t.Fatalf("running Current Node: %+v, %v", nodes, err)
			}
			id := *nodes[0].SessionID
			old, live := f.app.runtimeAuthority.SessionExecution(id)
			if !live {
				t.Fatal("initial execution is absent")
			}
			req := &taskpb.InterruptRequest{TaskId: f.task.ID.String()}
			if tc.sessionOnly {
				req.SessionId = requestfixture.Selector(t, id.String())
			}
			finished := make(chan error, 1)
			go func() {
				_, err := f.app.WorkflowClient().InterruptWorkflowTask(t.Context(), req)
				finished <- err
			}()
			f.waitInterrupted(t)
			select {
			case <-retirement.Entered():
			case <-time.After(10 * time.Second):
				t.Fatal("execution did not reach retirement barrier")
			}
			resumed := make(chan error, 1)
			go func() {
				if tc.continueRun {
					response, err := f.continueInterruptedRun(t, t.Context(), id)
					if err == nil && response.GetFinalAnswer() == "" {
						err = fmt.Errorf("expected continued Run outcome, got %+v", response)
					}
					resumed <- err
					return
				}
				response, err := remote.ResumeWorkflowTask(t.Context(), &taskpb.ResumeRequest{
					TaskId: f.task.ID.String(), SetupOperationId: worktreecontract.NewSetupOperationID().String(),
				})
				if err == nil && response.GetApplied() == nil {
					err = fmt.Errorf("expected applied Resume, got %+v", response)
				}
				resumed <- err
			}()
			select {
			case err := <-resumed:
				t.Fatalf("Resume returned before retirement: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if current, _ := f.app.runtimeAuthority.SessionExecution(id); current != old {
				t.Fatal("Resume replaced the stopping execution")
			}
			retirement.Unblock()
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-resumed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Resume blocked after retirement")
			}
			waitRecoveryModel(t, f.second, f.store, f.task.ID)
		})
	}
}

func (f *taskRecoveryFixture) interruptAndDelete(t *testing.T) {
	t.Helper()
	f.interrupt(t)
	// Simulate the external checkout loss this recovery fixture exercises.
	// Kent-managed deletion has separate live-Runtime safety checks.
	testsetup.RunGit(t, f.binding.CanonicalRoot, "worktree", "remove", f.original.CanonicalRoot)
}

func (f *taskRecoveryFixture) interrupt(t *testing.T) workflow.CurrentNode {
	t.Helper()
	if _, err := f.app.WorkflowClient().InterruptWorkflowTask(t.Context(), &taskpb.InterruptRequest{
		TaskId: f.task.ID.String(), Reason: textutil.Value("user_interrupt"),
	}); err != nil {
		t.Fatal(err)
	}
	return f.waitInterrupted(t)
}

func (f *taskRecoveryFixture) resume(t *testing.T, selection *taskpb.ExecutionTargetSelection, branch *string) *taskpb.ResumeSuccess {
	t.Helper()
	response, err := f.app.WorkflowClient().ResumeWorkflowTask(context.Background(), &taskpb.ResumeRequest{
		TaskId: f.task.ID.String(), SetupOperationId: worktreecontract.NewSetupOperationID().String(),
		ExecutionTarget: selection, BranchName: branch,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func (f *taskRecoveryFixture) resumeSetupFailure(t *testing.T, selection *taskpb.ExecutionTargetSelection, branch *string) *worktreepb.SetupRetainedDetails {
	t.Helper()
	response, err := f.app.WorkflowClient().ResumeWorkflowTask(context.Background(), &taskpb.ResumeRequest{
		TaskId: f.task.ID.String(), SetupOperationId: worktreecontract.NewSetupOperationID().String(),
		ExecutionTarget: selection, BranchName: branch,
	})
	var retained *worktreecontract.SetupRetainedError
	if !errors.As(err, &retained) || response.GetApplied() != nil {
		t.Fatalf("Resume setup failure lost its typed diagnostics: %+v, %v", response, err)
	}
	if retained.Details == nil || retained.Details.Worktree == nil ||
		retained.Details.Worktree.Kent == nil || retained.Details.Worktree.Git == nil {
		t.Fatalf("Resume setup failure omitted retained Worktree facts: %+v", retained.Details)
	}
	return retained.Details
}

func (f *taskRecoveryFixture) setup(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "setup.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(f.binding.CanonicalRoot, ".kent")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(fmt.Sprintf("[worktrees]\nsetup_script = %q\n", path)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *taskRecoveryFixture) assertEvidence(t *testing.T) workflowstore.TaskExecutionTargetContext {
	t.Helper()
	target, err := f.store.GetTaskExecutionTargetContext(context.Background(), f.task.ID)
	if err != nil || target.Task.Title != f.task.Title || target.Task.Body != f.task.Body {
		t.Fatalf("Task evidence changed: %+v, %v", target, err)
	}
	if count, err := f.store.CountTaskSessions(context.Background(), f.task.ID); err != nil || count < 1 {
		t.Fatalf("source Session evidence lost: %d, %v", count, err)
	}
	return target
}

func TestWorkflowMissingTargetRestoresRetainedBranch(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	content := []byte("retained committed Task content")
	if err := os.WriteFile(filepath.Join(f.original.CanonicalRoot, "retained.txt"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	testsetup.RunGit(t, f.original.CanonicalRoot, "add", "retained.txt")
	testsetup.RunGit(t, f.original.CanonicalRoot, "commit", "-m", "retained Task work")
	f.interruptAndDelete(t)
	if result := f.resume(t, nil, nil); result.GetApplied() == nil {
		t.Fatalf("Resume was not accepted: %+v", result)
	}
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	target := f.assertEvidence(t)
	if target.Task.ManagedWorktreeID == nil || *target.Task.ManagedWorktreeID != f.original.ID {
		t.Fatalf("restoration replaced the original binding: %+v", target.Task)
	}
	actual, err := os.ReadFile(filepath.Join(f.original.CanonicalRoot, "retained.txt"))
	if err != nil || string(actual) != string(content) {
		t.Fatalf("restoration lost committed content: %q, %v", actual, err)
	}
}

func TestWorkflowRestoredOriginalCanResumeAfterSetupFailure(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	f.interruptAndDelete(t)
	attempts := filepath.Join(t.TempDir(), "attempts")
	f.setup(t, fmt.Sprintf("printf x >> %q\nexit 1\n", attempts))
	f.resumeSetupFailure(t, nil, nil)
	f.waitInterrupted(t)
	if len(f.client.Requests()) != 1 {
		t.Fatal("restoration setup failure started Agent work")
	}
	if _, err := os.Stat(f.original.CanonicalRoot); err != nil {
		t.Fatalf("restoration did not retain the original checkout: %v", err)
	}
	f.resume(t, nil, nil)
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	data, err := os.ReadFile(attempts)
	if err != nil || len(data) != 1 {
		t.Fatalf("later Resume reran original restoration setup: %q, %v", data, err)
	}
	target := f.assertEvidence(t)
	if target.Task.ManagedWorktreeID == nil || *target.Task.ManagedWorktreeID != f.original.ID {
		t.Fatal("restored original target lost its binding")
	}
}

func TestWorkflowRestoredOriginalAcceptsSessionMessageAfterSetupFailure(t *testing.T) {
	firstResumeStep := scriptedllm.Step{Response: llm.Response{Assistant: llm.Message{
		Role: llm.RoleAssistant, Content: textutil.Value("Continuing the assigned work."),
		Phase: textutil.Value(llm.MessagePhaseCommentary),
	}}}
	messageRequest := testsetup.NewStartBarrier()
	completionStep := scriptedllm.FinalAnswer(`{"commentary":"completed"}`)
	completionStep.BeforeResponse = messageRequest.ArriveAndWait
	f := newTaskRecoveryFixtureWithResumeSteps(t, firstResumeStep, completionStep)
	t.Cleanup(messageRequest.Unblock)
	initialNodes, err := f.store.ListCurrentNodes(context.Background(), f.task.ID)
	if err != nil || len(initialNodes) != 1 || initialNodes[0].SessionID == nil {
		t.Fatalf("initial Current Node Session: %+v, %v", initialNodes, err)
	}
	originalSessionID := *initialNodes[0].SessionID
	f.interruptAndDelete(t)
	attempts := filepath.Join(t.TempDir(), "attempts")
	f.setup(t, fmt.Sprintf("printf x >> %q\nexit 1\n", attempts))
	f.resumeSetupFailure(t, nil, nil)
	node := f.waitInterrupted(t)
	if node.SessionID == nil {
		t.Fatal("restoration failure lost the retained Session")
	}
	if node.Reference.TaskID != f.task.ID || *node.SessionID != originalSessionID {
		t.Fatalf("setup failure changed Task or Session identity: %+v", node)
	}
	retained := f.assertEvidence(t)
	if retained.Task.ManagedWorktreeID == nil || *retained.Task.ManagedWorktreeID != f.original.ID {
		t.Fatalf("setup failure changed the original Worktree binding: %+v", retained.Task.ManagedWorktreeID)
	}
	const message = "Continue on the restored original checkout"
	submitted := testsetup.Start(func() (*chatpb.InputMutationSuccess, error) {
		return f.app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{
			QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(node.SessionID.String()),
			Activation: &chatpb.Activation{Input: &chatpb.Activation_Text{Text: message}},
		})
	})
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	select {
	case outcome := <-submitted:
		if outcome.Err != nil {
			t.Fatal(outcome.Err)
		}
		if outcome.Value.GetAccepted() == nil || outcome.Value.GetAccepted().GetQueueItem().GetId() == "" {
			t.Fatalf("Session submission = %+v, want accepted input", outcome.Value)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Session submission did not finish")
	}
	f.second.Unblock()
	waitRecoveryModel(t, messageRequest, f.store, f.task.ID)
	requests := f.client.Requests()
	if len(requests) < 3 {
		t.Fatalf("model request count = %d, want resumed execution to continue", len(requests))
	}
	delivered := false
	for _, request := range requests[1:] {
		if request.SessionID == nil || *request.SessionID != originalSessionID.String() {
			t.Fatalf("message was delivered in a different Session: %+v", request.SessionID)
		}
		for _, item := range request.Items {
			if item.Role != nil && *item.Role == llm.RoleUser && item.Content != nil && *item.Content == message {
				delivered = true
			}
		}
	}
	if !delivered {
		t.Fatal("retained Session message was not delivered to resumed execution")
	}
	if data, err := os.ReadFile(attempts); err != nil || len(data) != 1 {
		t.Fatalf("message reran original restoration setup: %q, %v", data, err)
	}
	after := f.assertEvidence(t)
	if after.Task.ID != f.task.ID {
		t.Fatalf("message changed Task identity: %s, want %s", after.Task.ID, f.task.ID)
	}
	if after.Task.ManagedWorktreeID == nil || *after.Task.ManagedWorktreeID != f.original.ID {
		t.Fatalf("message changed the original Worktree binding: %+v", after.Task.ManagedWorktreeID)
	}
	messageRequest.Unblock()
}

func TestWorkflowUnavailableTargetReplacementUsesSourceWorkspace(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	marker := f.makeOriginalUnavailable(t)
	if result := f.resume(t, nil, nil); result.GetSelectionRequired() == nil || result.GetSelectionRequired().GetOriginalTargetUnavailable() == nil {
		t.Fatalf("unsafe original target did not request selection: %+v", result)
	}
	result := f.resume(t, &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_NONE}, nil)
	if result.GetApplied() == nil {
		t.Fatalf("explicit replacement was not accepted: %+v", result)
	}
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	target := f.assertEvidence(t)
	if target.Task.ManagedWorktreeID != nil || target.Task.ExecutionTarget.Mode != workflowcontract.ExecutionTargetModeNone {
		t.Fatalf("Task did not switch to source Workspace: %+v", target.Task)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("replacement changed original operator files: %v", err)
	}
}

func (f *taskRecoveryFixture) makeOriginalUnavailable(t *testing.T) string {
	t.Helper()
	f.interruptAndDelete(t)
	if err := os.MkdirAll(f.original.CanonicalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.original.CanonicalRoot, "operator.txt")
	if err := os.WriteFile(marker, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestWorkflowUnavailableTargetReplacementCreatesFreshBranch(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	marker := f.makeOriginalUnavailable(t)
	ref := strings.TrimSpace(testsetup.RunGit(t, f.binding.CanonicalRoot, "symbolic-ref", "HEAD"))
	selection := &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF, CustomRef: &ref}
	_, err := f.app.WorkflowClient().ResumeWorkflowTask(context.Background(), &taskpb.ResumeRequest{
		TaskId: f.task.ID.String(), SetupOperationId: worktreecontract.NewSetupOperationID().String(), ExecutionTarget: selection,
	})
	var collision *serverapi.WorkflowTaskInitialBranchError
	if !errors.As(err, &collision) || collision.Reason != serverapi.WorkflowTaskInitialBranchErrorReasonLocalCollision {
		t.Fatalf("retained branch name was not protected: %v", err)
	}
	branch := "fresh-task-target"
	f.resume(t, selection, &branch)
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	target := f.assertEvidence(t)
	if target.Task.ManagedWorktreeID == nil || *target.Task.ManagedWorktreeID == f.original.ID {
		t.Fatalf("replacement did not create a fresh binding: %+v", target.Task)
	}
	record, err := f.app.MetadataStore().GetWorktreeRecordByID(context.Background(), *target.Task.ManagedWorktreeID)
	if err != nil || record.CanonicalRoot == f.original.CanonicalRoot {
		t.Fatalf("replacement reused the occupied original location: %+v, %v", record, err)
	}
	if actual := strings.TrimSpace(testsetup.RunGit(t, record.CanonicalRoot, "branch", "--show-current")); actual != branch {
		t.Fatalf("replacement branch = %q, want %q", actual, branch)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("replacement changed original operator files: %v", err)
	}
}

func TestWorkflowMoveReplacementStopsWorkBeforeSetup(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	testsetup.RunGit(t, f.binding.CanonicalRoot, "worktree", "remove", "--force", f.original.CanonicalRoot)
	if err := os.MkdirAll(f.original.CanonicalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	f.setup(t, "exit 1\n")
	ref, branch := "no-such-ref", "move-replacement"
	request := &taskpb.MoveRequest{
		TaskId: f.task.ID.String(), TargetNodeId: string(f.moveTarget), BranchName: &branch,
		ExecutionTarget: &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF, CustomRef: &ref},
	}
	if _, err := f.app.WorkflowClient().MoveWorkflowTask(context.Background(), request); err == nil {
		t.Fatal("invalid ref was accepted")
	}
	select {
	case <-f.stoppedTarget:
		t.Fatal("invalid selection stopped existing work")
	default:
	}
	request.ExecutionTarget = &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD}
	response, err := f.app.WorkflowClient().MoveWorkflowTask(context.Background(), request)
	var retained *worktreecontract.SetupRetainedError
	if !errors.As(err, &retained) || response.GetApplied() != nil {
		t.Fatalf("failed replacement Move result: %+v, %v", response, err)
	}
	select {
	case target := <-f.stoppedTarget:
		if target == nil || *target != f.original.ID {
			t.Fatal("replacement changed target before stopping original work")
		}
	default:
		t.Fatal("replacement setup ran before stopping original work")
	}
	target := f.assertEvidence(t)
	if target.Task.ManagedWorktreeID == nil || *target.Task.ManagedWorktreeID != f.original.ID {
		t.Fatal("failed candidate replaced the authoritative target")
	}
	if len(f.client.Requests()) != 1 {
		t.Fatal("failed replacement started destination work")
	}
}

func TestWorkflowFailedCustomRefReplacementRequiresFreshAttempt(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	f.makeOriginalUnavailable(t)
	script := f.setup(t, "git checkout -b setup-created-branch\nprintf preserved > setup-output\nexit 1\n")
	ref := strings.TrimSpace(testsetup.RunGit(t, f.binding.CanonicalRoot, "symbolic-ref", "HEAD"))
	selection := &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_CUSTOM_REF, CustomRef: &ref}
	branch := "failed-custom-base"
	recovery := f.resumeSetupFailure(t, selection, &branch)
	if recovery.RecoveryDisposition != worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT {
		t.Fatal("failed candidate recovery did not require original-target replacement")
	}
	after := f.assertEvidence(t)
	if after.Task.ManagedWorktreeID == nil || *after.Task.ManagedWorktreeID != f.original.ID || len(f.client.Requests()) != 1 {
		t.Fatal("failed candidate was adopted or executed")
	}
	failedRoot := recovery.Worktree.Git.CanonicalRoot
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBranch := "fresh-custom-base"
	f.resume(t, selection, &newBranch)
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	after = f.assertEvidence(t)
	if after.Task.ManagedWorktreeID == nil || *after.Task.ManagedWorktreeID == recovery.Worktree.Kent.WorktreeId {
		t.Fatal("fresh attempt adopted the failed candidate")
	}
	if data, err := os.ReadFile(filepath.Join(failedRoot, "setup-output")); err != nil || string(data) != "preserved" {
		t.Fatalf("fresh attempt changed failed candidate files: %q, %v", data, err)
	}
	if branch := strings.TrimSpace(testsetup.RunGit(t, failedRoot, "branch", "--show-current")); branch != "setup-created-branch" {
		t.Fatalf("fresh attempt changed the failed candidate's checkout: %s", branch)
	}
}

func TestWorkflowMoveFromDoneRetainsFailedCandidateWithoutAdoption(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	f.first.Unblock()
	testsetup.RequireUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool {
		nodes, err := f.store.ListCurrentNodes(context.Background(), f.task.ID)
		live, liveErr := f.app.runtimeAuthority.HasLiveWorkflowTaskExecution(f.task.ID)
		return err == nil && liveErr == nil && !live && len(nodes) == 1 && nodes[0].Scheduling == nil
	}, "source Task did not reach Done")
	testsetup.RunGit(t, f.binding.CanonicalRoot, "worktree", "remove", "--force", f.original.CanonicalRoot)
	if err := os.MkdirAll(f.original.CanonicalRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	script := f.setup(t, "printf preserved > setup-output\nexit 1\n")
	branch := "done-failed-target"
	request := &taskpb.MoveRequest{
		TaskId: f.task.ID.String(), TargetNodeId: string(f.moveTarget), BranchName: &branch,
		ExecutionTarget: &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD},
	}
	result, err := f.app.WorkflowClient().MoveWorkflowTask(context.Background(), request)
	var retained *worktreecontract.SetupRetainedError
	if !errors.As(err, &retained) || result.GetApplied() != nil ||
		retained.Details.RecoveryDisposition != worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT {
		t.Fatalf("Done Move failed candidate: %+v, %v", result, err)
	}
	nodes, err := f.store.ListCurrentNodes(context.Background(), f.task.ID)
	if err != nil || len(nodes) != 1 || nodes[0].Scheduling != nil {
		t.Fatalf("failed replacement changed Done: %+v, %v", nodes, err)
	}
	failedID := retained.Details.Worktree.Kent.WorktreeId
	if target := f.assertEvidence(t); target.Task.ManagedWorktreeID != nil && *target.Task.ManagedWorktreeID == failedID {
		t.Fatal("failed replacement became the Task target")
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	branch = "done-fresh-target"
	result, err = f.app.WorkflowClient().MoveWorkflowTask(context.Background(), request)
	if err != nil || result.GetApplied() == nil {
		t.Fatalf("fresh Done Move attempt failed: %+v, %v", result, err)
	}
	waitRecoveryModel(t, f.second, f.store, f.task.ID)
	if _, err := f.app.MetadataStore().GetWorktreeRecordByID(context.Background(), failedID); err != nil {
		t.Fatalf("fresh attempt lost failed candidate: %v", err)
	}
}

func TestWorkflowMoveClientCancellationDoesNotCancelReplacementSetup(t *testing.T) {
	f := newTaskRecoveryFixture(t)
	f.makeOriginalUnavailable(t)
	logs := testsetup.CaptureSlogRecords(t)
	attempts := filepath.Join(t.TempDir(), "attempts")
	release := filepath.Join(t.TempDir(), "release")
	f.setup(t, fmt.Sprintf("printf x >> %q\nwhile [ ! -f %q ]; do sleep 0.01; done\nexit 1\n", attempts, release))
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("release"), 0o600) })
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	branch := "canceled-client-target"
	result := testsetup.Start(func() (*taskpb.MoveSuccess, error) {
		return f.app.WorkflowClient().MoveWorkflowTask(caller, &taskpb.MoveRequest{
			TaskId: f.task.ID.String(), TargetNodeId: string(f.moveTarget), BranchName: &branch,
			ExecutionTarget: &taskpb.ExecutionTargetSelection{Mode: pb.ExecutionTargetMode_WORKFLOW_EXECUTION_TARGET_MODE_HEAD},
		})
	})
	testsetup.RequireUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool {
		data, err := os.ReadFile(attempts)
		return err == nil && len(data) == 1
	}, "replacement setup did not start")
	cancel()
	select {
	case outcome := <-result:
		if !errors.Is(outcome.Err, context.Canceled) || outcome.Value != nil {
			t.Fatalf("canceled Move observer = %+v, %v", outcome.Value, outcome.Err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled Move observer did not detach from accepted setup")
	}
	if err := os.WriteFile(release, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
	testsetup.RequireUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool {
		for _, record := range logs.Records() {
			diagnostic, ok := record.Fields["error"].(error)
			var retained *worktreecontract.SetupRetainedError
			if ok && errors.As(diagnostic, &retained) {
				return retained.Details.RecoveryDisposition == worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_FRESH_REPLACEMENT
			}
		}
		return false
	}, "accepted setup failure did not retain its diagnostic after observer cancellation")
	if target := f.assertEvidence(t); target.Task.ManagedWorktreeID == nil || *target.Task.ManagedWorktreeID != f.original.ID {
		t.Fatal("failed candidate was adopted after client cancellation")
	}
}

func addCoreRecoveryMoveTarget(t *testing.T, store *workflowstore.Store, taskID runtimeids.TaskID, source workflow.NodeID) workflow.NodeID {
	t.Helper()
	ctx := context.Background()
	targetContext, err := store.GetTaskExecutionTargetContext(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	workflowID := targetContext.Task.WorkflowID
	target := workflow.NodeID(runtimeids.NewGraphEntityID())
	incoming := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	outgoing := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
	workflowfixture.SaveStoreGraph(t, ctx, store, workflowID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		var terminal *workflow.NodeID
		for _, node := range definition.Nodes {
			if node.Kind() == workflow.NodeKindTerminal {
				id := workflow.NodeIDOf(node)
				terminal = &id
			}
		}
		if terminal == nil {
			t.Fatal("fixture has no Done Node")
		}
		request.Nodes = append(request.Nodes, workflowstore.NodeRecord{
			ID: target, WorkflowID: workflowID, Key: "move_target", Kind: workflow.NodeKindAgent,
			DisplayName: "Move target", SubagentRole: "default",
		})
		request.TransitionGroups = append(request.TransitionGroups,
			workflow.TransitionGroup{ID: incoming, WorkflowID: workflowID, SourceNodeID: source, TransitionID: "move", DisplayName: "Move"},
			workflow.TransitionGroup{ID: outgoing, WorkflowID: workflowID, SourceNodeID: target, TransitionID: "finish", DisplayName: "Done"},
		)
		request.Edges = append(request.Edges,
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: workflowID, TransitionGroupID: incoming,
				Key: "move", TargetNodeID: target, ContextMode: workflow.ContextModeNewSession,
				AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, PromptTemplate: "Continue work."},
			workflow.Edge{ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: workflowID, TransitionGroupID: outgoing,
				Key: "finish", TargetNodeID: *terminal, ContextMode: workflow.ContextModeNewSession,
				AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured},
		)
	})
	return target
}

func (f *taskRecoveryFixture) waitInterrupted(t *testing.T) workflow.CurrentNode {
	t.Helper()
	var current []workflow.CurrentNode
	testsetup.RequireUntil(t, time.Now().Add(10*time.Second), 10*time.Millisecond, func() bool {
		var err error
		current, err = f.store.ListCurrentNodes(context.Background(), f.task.ID)
		return err == nil && len(current) == 1 && current[0].Scheduling != nil && current[0].Scheduling.Interruption != nil
	}, "Task preparation did not persist interruption")
	return current[0]
}

func waitRecoveryModel(t *testing.T, barrier *testsetup.StartBarrier, store *workflowstore.Store, taskID runtimeids.TaskID) {
	t.Helper()
	select {
	case <-barrier.Entered():
	case <-time.After(10 * time.Second):
		nodes, err := store.ListCurrentNodes(context.Background(), taskID)
		details, encodeErr := json.Marshal(nodes)
		t.Fatalf("Task model execution did not begin: nodes=%s read=%v encode=%v", details, err, encodeErr)
	}
}
