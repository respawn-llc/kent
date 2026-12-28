package sessionservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/metadata"
	"core/server/sessionstore"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/worktreecontract"

	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"github.com/google/uuid"
)

type rebindContinuationClient func(context.Context, llm.Request) (llm.Response, error)

func (c rebindContinuationClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	return c(ctx, req)
}

func (rebindContinuationClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.InferProviderCapabilities("openai")
}

func TestCrossProjectSelfRebindContinuesWithoutAnotherUserMessage(t *testing.T) {
	tests := []struct {
		name           string
		explicitTarget bool
	}{
		{name: "path-only", explicitTarget: false},
		{name: "explicit-project", explicitTarget: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRealSessionRetargetFixture(t, false)
			if _, err := fixture.metadata.AttachWorkspaceToProject(
				t.Context(),
				fixture.targetProject.ProjectID,
				fixture.targetWorkspaceRoot,
			); err != nil {
				t.Fatalf("AttachWorkspaceToProject target: %v", err)
			}
			retargeter := fixture.retargeter(fixture.metadata, retargetProcessSource{})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			continued := make(chan string, 1)
			var engine *runtime.Engine
			calls := 0
			engine = fixture.openRuntimeWithClient(t, rebindContinuationClient(func(ctx context.Context, req llm.Request) (llm.Response, error) {
				calls++
				if calls == 1 {
					active := engine.ActiveRun()
					if active == nil {
						return llm.Response{}, errors.New("originating model Step is missing")
					}
					request := metadata.SessionWorkspaceRetargetRequest{
						SessionID:     fixture.childID.String(),
						WorkspaceRoot: fixture.targetWorkspaceRoot,
					}
					if test.explicitTarget {
						targetProject := fixture.targetProject.ProjectID
						request.ProjectID = &targetProject
					}
					sourceWorkdir := engine.TranscriptWorkingDir()
					if canonicalRetargetTestPath(t, sourceWorkdir) != canonicalRetargetTestPath(t, fixture.sourceBinding.CanonicalRoot) {
						return llm.Response{}, fmt.Errorf("originating model Step started outside source Project: %q", sourceWorkdir)
					}
					sourceBelongs, err := fixture.metadata.SessionBelongsToProject(ctx, fixture.childID.String(), fixture.sourceBinding.ProjectID)
					if err != nil {
						return llm.Response{}, err
					}
					if !sourceBelongs {
						return llm.Response{}, errors.New("originating model Step started without source Project ownership")
					}
					_, err = retargeter.scheduleWorkspaceRetarget(t,
						ctx,
						request,
						&sessionlaunchpb.RuntimeStepOrigin{StepId: active.StepID},
						worktreecontract.NewOperationID(),
					)
					if err != nil {
						return llm.Response{}, err
					}
					if canonicalRetargetTestPath(t, engine.TranscriptWorkingDir()) != canonicalRetargetTestPath(t, sourceWorkdir) {
						return llm.Response{}, errors.New("scheduled rebind changed the originating Step Working Directory")
					}
					sourceBelongs, err = fixture.metadata.SessionBelongsToProject(ctx, fixture.childID.String(), fixture.sourceBinding.ProjectID)
					if err != nil {
						return llm.Response{}, err
					}
					if !sourceBelongs {
						return llm.Response{}, errors.New("scheduled rebind changed ownership before the originating Step ended")
					}
					return llm.Response{
						Assistant: llm.Message{Role: llm.RoleAssistant},
						ToolCalls: []llm.ToolCall{{
							ID: "rebind-tool", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"pwd"}`),
						}},
						Usage: llm.Usage{WindowTokens: 200000},
					}, nil
				}
				if !requestHasRebindReminder(req) {
					t.Error("model continued without the Session move reminder")
				}
				targetBelongs, err := fixture.metadata.SessionBelongsToProject(ctx, fixture.childID.String(), fixture.targetProject.ProjectID)
				if err != nil {
					t.Error(err)
				} else if !targetBelongs {
					t.Error("model continued before the destination Project was applied")
				}
				continued <- engine.TranscriptWorkingDir()
				return llm.Response{
					Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("moved and continued"), Phase: textutil.Value(llm.MessagePhaseFinal)},
					Usage:     llm.Usage{WindowTokens: 200000},
				}, nil
			}))
			descriptor, err := session.NewOpenSessionDescriptor(fixture.childID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = fixture.authority.SubmitAgentInput(ctx, descriptor,
				runtimeinput.PendingWorkLaneSteer, runtime.QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "move and keep working", CanonicalPresentation: "move and keep working"},
				func(commit func() (bool, error)) (bool, error) { return commit() })
			if err != nil {
				t.Fatalf("rebind interrupted the originating execution: %v", err)
			}
			select {
			case workdir := <-continued:
				if canonicalRetargetTestPath(t, workdir) != canonicalRetargetTestPath(t, fixture.targetWorkspaceRoot) {
					t.Fatalf("model continued in %q instead of destination %q", workdir, fixture.targetWorkspaceRoot)
				}
			case <-ctx.Done():
				t.Fatal("rebind required another user message before the model could continue")
			}
			if !fixture.runtimeAvailable(t) {
				t.Fatal("successful rebind retired the Session runtime")
			}
		})
	}
}

func TestHumanRebindPreservesExecutionAndQueuedInputAfterCallerDisconnects(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	service := newTestGlobalSessionLifecycleService(t, fixture.metadata.PersistenceRoot(), fixture.authority, fixture.metadata).
		WithWorkspaceRetargeter(fixture.retargeter(fixture.metadata, retargetProcessSource{}))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	requests := make(chan llm.Request, 8)
	sourceDir := fixture.child.Dir()
	var engine *runtime.Engine
	calls := 0
	engine = fixture.openRuntimeWithClient(t, rebindContinuationClient(func(ctx context.Context, req llm.Request) (llm.Response, error) {
		calls++
		if calls == 1 {
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return llm.Response{}, context.Cause(ctx)
			}
			return llm.Response{
				Assistant: llm.Message{Role: llm.RoleAssistant},
				ToolCalls: []llm.ToolCall{{ID: "human-rebind-tool", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"pwd"}`)}},
				Usage:     llm.Usage{WindowTokens: 200000},
			}, nil
		}
		if canonicalRetargetTestPath(t, engine.TranscriptWorkingDir()) != canonicalRetargetTestPath(t, fixture.targetWorkspaceRoot) {
			t.Error("successor model request used the source Working Directory")
		}
		if !requestHasRebindReminder(req) {
			t.Error("model continued without the Session move reminder")
		}
		requests <- req
		return llm.Response{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("continued"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		}, nil
	}))
	descriptor, err := session.NewOpenSessionDescriptor(fixture.childID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := fixture.authority.SubmitAgentInput(ctx, descriptor,
			runtimeinput.PendingWorkLaneSteer, runtime.QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "keep working", CanonicalPresentation: "keep working"},
			func(commit func() (bool, error)) (bool, error) { return commit() })
		done <- err
	}()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal(context.Cause(ctx))
	}
	execution, active := fixture.authority.SessionExecution(fixture.childID)
	if !active {
		t.Fatal("originating execution is not active")
	}
	callerCtx, disconnect := context.WithCancel(ctx)
	targetProject := fixture.targetProject.ProjectID
	response, err := service.RetargetSessionWorkspace(callerCtx, &sessionlaunchpb.SessionRetargetWorkspaceRequest{
		SessionId: requestfixture.Selector(t, fixture.childID.String()), WorkspaceRoot: fixture.targetWorkspaceRoot, ProjectId: &targetProject,
	})
	disconnect()
	if err != nil || response.Scheduled == nil || response.Binding != nil {
		t.Fatalf("human rebind was not scheduled during execution: %+v, %v", response, err)
	}
	if fixture.child.Dir() != sourceDir {
		t.Fatal("rebind moved artifacts before the running Step finished")
	}
	const queuedInput = "verify the destination after moving"
	err = fixture.authority.RunCurrentTurn(ctx, descriptor,
		func(commit func() (bool, error)) (bool, error) { return commit() },
		func(ctx context.Context, current *runtime.Engine, accept runtime.CommandAcceptance) error {
			_, _, accepted, err := current.QueueSteerForActiveRun(ctx, runtimeids.NewQueueItemID().String(), queuedInput, nil, runtime.QueueInputOwner{}, accept)
			if err == nil && !accepted {
				return errors.New("queued input was rejected")
			}
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	close(releaseFirst)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("rebind interrupted execution: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(context.Cause(ctx))
	}
	if err := execution.Wait(ctx); err != nil {
		t.Fatalf("wait for rebind continuation: %v", err)
	}
	close(requests)
	foundInput := false
	for req := range requests {
		for _, item := range req.Items {
			if item.Role != nil && *item.Role == llm.RoleUser && item.Content != nil && *item.Content == queuedInput {
				foundInput = true
			}
		}
	}
	if !foundInput {
		t.Fatal("queued user input did not reach the model after rebind")
	}
	if err := fixture.authority.WithCurrentRuntime(ctx, fixture.childID, func(_ context.Context, current *runtime.Engine) error {
		if current != engine {
			return errors.New("rebind replaced the running agent")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sourceDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source artifact directory was recreated: %v", err)
	}
}

func requestHasRebindReminder(req llm.Request) bool {
	for _, item := range req.Items {
		if item.MessageType != nil && *item.MessageType == llm.MessageTypeSessionRebind {
			return true
		}
	}
	return false
}

func TestSelfRebindRejectsAStaleOriginWithoutInterruptingExecution(t *testing.T) {
	fixture := newRealSessionRetargetFixture(t, false)
	retargeter := fixture.retargeter(fixture.metadata, retargetProcessSource{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sourceDir := fixture.child.Dir()
	rejected := make(chan error, 1)
	fixture.openRuntimeWithClient(t, rebindContinuationClient(func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		targetProject := fixture.targetProject.ProjectID
		_, err := retargeter.scheduleWorkspaceRetarget(t, ctx, metadata.SessionWorkspaceRetargetRequest{
			SessionID: fixture.childID.String(), WorkspaceRoot: fixture.targetWorkspaceRoot, ProjectID: &targetProject,
		}, &sessionlaunchpb.RuntimeStepOrigin{StepId: uuid.NewString()}, worktreecontract.NewOperationID())
		rejected <- err
		return llm.Response{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("continued"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		}, nil
	}))
	descriptor, err := session.NewOpenSessionDescriptor(fixture.childID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.authority.SubmitAgentInput(ctx, descriptor,
		runtimeinput.PendingWorkLaneSteer, runtime.QueuedUserInput{ID: runtimeids.NewQueueItemID().String(), ExecutionText: "keep working", CanonicalPresentation: "keep working"},
		func(commit func() (bool, error)) (bool, error) { return commit() }); err != nil {
		t.Fatal(err)
	}
	if err := <-rejected; !errors.Is(err, runtime.ErrActiveStepInactive) {
		t.Fatalf("stale origin error = %v", err)
	}
	if fixture.child.Dir() != sourceDir || !fixture.runtimeAvailable(t) {
		t.Fatal("stale self-rebind changed the Session location or retired its runtime")
	}
}
