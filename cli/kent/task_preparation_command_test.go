package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"core/server/transport"
	"core/shared/apicontract"
	"core/shared/config"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/protocol"
	"core/shared/worktreecontract"
	"google.golang.org/protobuf/proto"
)

type taskLifecycleCommandService struct {
	apicontract.WorkflowService
	get    func(context.Context, *taskpb.GetRequest) (*taskpb.GetSuccess, error)
	start  func(context.Context, *taskpb.StartRequest) (*taskpb.StartSuccess, error)
	resume func(context.Context, *taskpb.ResumeRequest) (*taskpb.ResumeSuccess, error)
	move   func(context.Context, *taskpb.MoveRequest) (*taskpb.MoveSuccess, error)
}

func (s taskLifecycleCommandService) GetWorkflowTask(ctx context.Context, req *taskpb.GetRequest) (*taskpb.GetSuccess, error) {
	if s.get != nil {
		return s.get(ctx, req)
	}
	return s.WorkflowService.GetWorkflowTask(ctx, req)
}

func (s taskLifecycleCommandService) StartWorkflowTask(ctx context.Context, req *taskpb.StartRequest) (*taskpb.StartSuccess, error) {
	return s.start(ctx, req)
}

func (s taskLifecycleCommandService) ResumeWorkflowTask(ctx context.Context, req *taskpb.ResumeRequest) (*taskpb.ResumeSuccess, error) {
	return s.resume(ctx, req)
}

func (s taskLifecycleCommandService) PreviewWorkflowTaskMove(context.Context, *taskpb.MovePreviewRequest) (*taskpb.MovePreviewSuccess, error) {
	return &taskpb.MovePreviewSuccess{Outcome: &taskpb.MovePreviewSuccess_Direct{Direct: &taskpb.MovePreviewDirect{}}}, nil
}

func (s taskLifecycleCommandService) MoveWorkflowTask(ctx context.Context, req *taskpb.MoveRequest) (*taskpb.MoveSuccess, error) {
	return s.move(ctx, req)
}

type taskLifecycleCommandGateway struct {
	transport.GatewayDependencies
	workflows apicontract.WorkflowService
}

func (g taskLifecycleCommandGateway) WorkflowClient() apicontract.WorkflowService { return g.workflows }

func TestTaskResumeCommandReportsNoOpWithoutRetry(t *testing.T) {
	fixture := newWorktreeCommandFixture(t)
	taskID := newTaskForLifecycleCommand(t, fixture)
	var calls atomic.Int32
	useTaskLifecycleCommandGateway(t, fixture, taskLifecycleCommandService{
		WorkflowService: fixture.core.WorkflowClient(),
		resume: func(context.Context, *taskpb.ResumeRequest) (*taskpb.ResumeSuccess, error) {
			calls.Add(1)
			return &taskpb.ResumeSuccess{Outcome: &taskpb.ResumeSuccess_NoOp{
				NoOp: &taskpb.ResumeApplied{CurrentNodes: []*taskpb.AttentionCurrentNode{{NodeId: "already-running"}}},
			}}, nil
		},
	}, nil)
	var stdout, stderr bytes.Buffer
	code := taskResumeSubcommand([]string{taskID}, &stdout, &stderr)
	if code != 0 || calls.Load() != 1 {
		t.Fatalf("Resume no-op: exit=%d calls=%d stdout=%q stderr=%q", code, calls.Load(), stdout.String(), stderr.String())
	}
}

func newTaskForLifecycleCommand(t *testing.T, fixture worktreeCommandFixture) string {
	t.Helper()
	service := fixture.core.WorkflowClient()
	created, err := service.CreateAndLinkWorkflowToProject(t.Context(), &workflowpb.CreateAndLinkProjectRequest{
		ProjectId: fixture.a.ProjectID, Name: "Resume", DefaultPolicy: workflowpb.ProjectLinkDefaultMode_WORKFLOW_PROJECT_LINK_DEFAULT_MODE_ALWAYS.Enum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := service.CreateWorkflowTask(t.Context(), &taskpb.CreateRequest{
		ProjectId: fixture.a.ProjectID, WorkflowId: proto.String(created.Workflow.Id), Title: "Already resumed",
	})
	if err != nil {
		t.Fatal(err)
	}
	return task.Summary.Id
}

func useTaskLifecycleCommandGateway(t *testing.T, fixture worktreeCommandFixture, service apicontract.WorkflowService, onConnection func(net.Conn, http.ConnState)) {
	t.Helper()
	gateway, err := transport.NewGateway(taskLifecycleCommandGateway{GatewayDependencies: fixture.core, workflows: service}, protocol.ServerIdentity{
		ProtocolVersion: protocol.Version, ServerID: "task-lifecycle-test", PID: os.Getpid(),
		PersistenceRootID: config.PersistenceRootHash(fixture.core.Config().PersistenceRoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(gateway.Handler())
	server.Config.ConnState = onConnection
	server.Start()
	t.Cleanup(server.Close)
	t.Cleanup(gateway.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KENT_SERVER_HOST", host)
	t.Setenv("KENT_SERVER_PORT", port)
}

func TestTaskStartJSONReportsTypedSetupFailure(t *testing.T) {
	fixture := newWorktreeCommandFixture(t)
	taskID := newTaskForLifecycleCommand(t, fixture)
	var calls atomic.Int32
	useTaskLifecycleCommandGateway(t, fixture, taskLifecycleCommandService{
		WorkflowService: fixture.core.WorkflowClient(),
		start: func(context.Context, *taskpb.StartRequest) (*taskpb.StartSuccess, error) {
			calls.Add(1)
			return nil, &worktreecontract.SetupRetainedError{Details: &worktreepb.SetupRetainedDetails{
				RecoveryDisposition: worktreepb.SetupRecoveryDisposition_SETUP_RECOVERY_DISPOSITION_RETRY_EXISTING,
				Diagnostic:          "setup process failed",
				ScriptPath:          "/repo/setup.sh",
				Worktree:            taskContractSetupWorktree("/tmp/retained").GetRegistered(),
			}}
		},
	}, nil)
	var stdout, stderr bytes.Buffer
	code := taskStartSubcommand([]string{taskID, "--json"}, &stdout, &stderr)
	if code != 1 || calls.Load() != 1 {
		t.Fatalf("Start setup failure: exit=%d calls=%d stdout=%q stderr=%q", code, calls.Load(), stdout.String(), stderr.String())
	}
	var output taskSetupRetainedJSON
	if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
		t.Fatalf("decode setup failure: %v (stdout=%q, stderr=%q)", err, stdout.String(), stderr.String())
	}
	if output.Diagnostic != "setup process failed" || output.ScriptPath != "/repo/setup.sh" || output.Worktree.Registered.Git.CanonicalRoot != "/tmp/retained" {
		t.Fatalf("setup failure diagnostics: %+v", output)
	}
}

func TestTaskPreparationReportsRetainedPreviousWorktree(t *testing.T) {
	const previousRoot = "/tmp/previous-worktree"
	for _, action := range []string{"start", "start-json", "resume", "move"} {
		t.Run(action, func(t *testing.T) {
			fixture := newWorktreeCommandFixture(t)
			taskID := newTaskForLifecycleCommand(t, fixture)
			previous := &worktreepb.RetainedPreviousWorktree{Worktree: taskContractSetupWorktree(previousRoot).GetRegistered()}
			nodes := []*taskpb.AttentionCurrentNode{{NodeId: "prepared"}}
			var calls, taskReads atomic.Int32
			service := fixture.core.WorkflowClient()
			useTaskLifecycleCommandGateway(t, fixture, taskLifecycleCommandService{
				WorkflowService: service,
				get: func(ctx context.Context, req *taskpb.GetRequest) (*taskpb.GetSuccess, error) {
					taskReads.Add(1)
					return service.GetWorkflowTask(ctx, req)
				},
				start: func(context.Context, *taskpb.StartRequest) (*taskpb.StartSuccess, error) {
					calls.Add(1)
					return &taskpb.StartSuccess{Outcome: &taskpb.StartSuccess_Applied{
						Applied: &taskpb.StartApplied{CurrentNodes: nodes, RetainedPreviousWorktree: previous},
					}}, nil
				},
				resume: func(context.Context, *taskpb.ResumeRequest) (*taskpb.ResumeSuccess, error) {
					calls.Add(1)
					return &taskpb.ResumeSuccess{Outcome: &taskpb.ResumeSuccess_Applied{
						Applied: &taskpb.ResumeApplied{CurrentNodes: nodes, RetainedPreviousWorktree: previous},
					}}, nil
				},
				move: func(context.Context, *taskpb.MoveRequest) (*taskpb.MoveSuccess, error) {
					calls.Add(1)
					return &taskpb.MoveSuccess{Outcome: &taskpb.MoveSuccess_Applied{
						Applied: &taskpb.MoveApplied{CurrentNodes: nodes, RetainedPreviousWorktree: previous},
					}}, nil
				},
			}, nil)
			var stdout, stderr bytes.Buffer
			var code int
			switch action {
			case "start":
				code = taskStartSubcommand([]string{taskID}, &stdout, &stderr)
			case "start-json":
				code = taskStartSubcommand([]string{taskID, "--json"}, &stdout, &stderr)
			case "resume":
				code = taskResumeSubcommand([]string{taskID}, &stdout, &stderr)
			case "move":
				nodes = []*taskpb.AttentionCurrentNode{{NodeId: taskPreparationMoveDestination(t, service, taskID)}}
				code = taskMoveSubcommand([]string{taskID, "prepared"}, &stdout, &stderr)
			}
			list := commandString([]string{config.Command, "worktree", "list"})
			if code != 0 || calls.Load() != 1 || taskReads.Load() != 1 ||
				!strings.Contains(stderr.String(), previousRoot) || !strings.Contains(stderr.String(), list) {
				t.Fatalf("%s retained previous worktree: exit=%d calls=%d task reads=%d stdout=%q stderr=%q", action, code, calls.Load(), taskReads.Load(), stdout.String(), stderr.String())
			}
			if action == "start-json" {
				var output taskExecutionActionJSON
				if err := json.Unmarshal(stdout.Bytes(), &output); err != nil {
					t.Fatal(err)
				}
				if output.Outcome != "applied" || output.Applied == nil || output.Applied.RetainedPreviousWorktree == nil ||
					output.Applied.RetainedPreviousWorktree.Worktree.Registered.Git.CanonicalRoot != previousRoot {
					t.Fatalf("Start JSON retained previous worktree: %s", stdout.String())
				}
			}
		})
	}
}

func TestTaskPreparationBoundsObservation(t *testing.T) {
	_, err := awaitTaskPreparation(io.Discard, "Starting", "task-1",
		func(ctx context.Context) (bool, error) {
			deadline, present := ctx.Deadline()
			if !present || time.Until(deadline) > 2*time.Minute {
				t.Error("preparation request has no bounded observation deadline")
			}
			return false, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestTaskPreparationLostObservationOffersInspectionWithoutReplay(t *testing.T) {
	for _, action := range []string{"start", "resume", "move"} {
		t.Run(action, func(t *testing.T) {
			fixture := newWorktreeCommandFixture(t)
			taskID := newTaskForLifecycleCommand(t, fixture)
			connection := make(chan net.Conn, 1)
			var calls atomic.Int32
			drop := func() {
				if calls.Add(1) == 1 {
					if err := (<-connection).Close(); err != nil {
						t.Error(err)
					}
				}
			}
			nodes := []*taskpb.AttentionCurrentNode{{NodeId: "prepared"}}
			useTaskLifecycleCommandGateway(t, fixture, taskLifecycleCommandService{
				WorkflowService: fixture.core.WorkflowClient(),
				start: func(context.Context, *taskpb.StartRequest) (*taskpb.StartSuccess, error) {
					drop()
					return &taskpb.StartSuccess{Outcome: &taskpb.StartSuccess_Applied{
						Applied: &taskpb.StartApplied{CurrentNodes: nodes},
					}}, nil
				},
				resume: func(context.Context, *taskpb.ResumeRequest) (*taskpb.ResumeSuccess, error) {
					drop()
					return &taskpb.ResumeSuccess{Outcome: &taskpb.ResumeSuccess_Applied{
						Applied: &taskpb.ResumeApplied{CurrentNodes: nodes},
					}}, nil
				},
				move: func(context.Context, *taskpb.MoveRequest) (*taskpb.MoveSuccess, error) {
					drop()
					return &taskpb.MoveSuccess{Outcome: &taskpb.MoveSuccess_Applied{
						Applied: &taskpb.MoveApplied{CurrentNodes: nodes},
					}}, nil
				},
			}, func(conn net.Conn, state http.ConnState) {
				if state == http.StateHijacked {
					select {
					case connection <- conn:
					default:
					}
				}
			})
			var stdout, stderr bytes.Buffer
			var code int
			switch action {
			case "start":
				code = taskStartSubcommand([]string{taskID}, &stdout, &stderr)
			case "resume":
				code = taskResumeSubcommand([]string{taskID}, &stdout, &stderr)
			case "move":
				nodes = []*taskpb.AttentionCurrentNode{{NodeId: taskPreparationMoveDestination(
					t,
					fixture.core.WorkflowClient(),
					taskID,
				)}}
				code = taskMoveSubcommand([]string{taskID, "prepared"}, &stdout, &stderr)
			}
			inspect := commandString([]string{config.Command, "task", "show", taskID})
			if code != 1 || calls.Load() != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), inspect) {
				t.Fatalf("%s with lost observation: exit=%d calls=%d stdout=%q stderr=%q", action, code, calls.Load(), stdout.String(), stderr.String())
			}
		})
	}
}

func taskPreparationMoveDestination(
	t *testing.T,
	service apicontract.WorkflowService,
	taskID string,
) string {
	t.Helper()
	detail, err := service.GetWorkflowTask(t.Context(), &taskpb.GetRequest{TaskId: &taskID})
	if err != nil {
		t.Fatal(err)
	}
	agentID, _ := saveTaskMoveTestGraph(t, service, detail.Task.Summary.WorkflowId, "prepared")
	return agentID
}
