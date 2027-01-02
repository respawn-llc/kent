package chatmutation

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"core/server/operation"
	"core/server/runtimecontrol"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
)

type chatStage int

const (
	resolveChat chatStage = iota
	createSession
	openRuntime
	admitInput
)

type chatLifecycle struct {
	session  runtimeids.SessionID
	target   *chatpb.NewChatTarget
	wait     func(context.Context, chatStage) error
	accepted bool
	reject   error
}

func (f *chatLifecycle) steer(ctx context.Context, owner *operation.OperationOwner) (*chatpb.InputMutationSuccess, error) {
	targets := NewTargetResolver(nil, func(ctx context.Context, project, workspace string) (SessionCreationService, error) {
		if project != f.target.ProjectId || workspace != f.target.WorkspaceId {
			return nil, errors.New("wrong Chat destination")
		}
		return f, f.wait(ctx, resolveChat)
	}, nil, nil, nil, nil)
	return NewService(owner, targets, f, f, nil).Steer(ctx, &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(),
		Target:      &chatpb.ChatTarget{Target: &chatpb.ChatTarget_NewChat{NewChat: f.target}},
		Activation:  &chatpb.Activation{Input: &chatpb.Activation_Text{Text: "continue"}},
	})
}

func (f *chatLifecycle) PlanSession(ctx context.Context, req *sessionlaunchpb.SessionPlanRequest) (*sessionlaunchpb.SessionPlanSuccess, error) {
	if !proto.Equal(req.InitialChatSettings, f.target.InitialSettings) || req.GetInitialInputDraft() != "continue" {
		return nil, errors.New("missing initial Chat inputs")
	}
	return &sessionlaunchpb.SessionPlanSuccess{Plan: &sessionlaunchpb.SessionPlan{
		SessionId: f.session.String(),
	}}, f.wait(ctx, createSession)
}

func (f *chatLifecycle) Open(ctx context.Context, _ runtimeids.SessionID, _ *serverapi.RunPromptOverrides) error {
	return f.wait(ctx, openRuntime)
}

func (*chatLifecycle) PrepareUserTurn(ctx context.Context, id string, input runtimeinput.Input) (runtimecontrol.PreparedUserTurn, error) {
	return (*runtimecontrol.Service)(nil).PrepareUserTurn(ctx, id, input)
}

func (f *chatLifecycle) AdmitChatUserTurn(
	ctx context.Context, _ string, _ runtimeinput.PendingWorkLane, _ runtimecontrol.PreparedUserTurn,
) (serverapi.ChatInputAdmissionResult, error) {
	if err := f.wait(ctx, admitInput); err != nil {
		return serverapi.ChatInputAdmissionResult{}, err
	}
	if f.reject != nil {
		return serverapi.ChatInputAdmissionResult{}, f.reject
	}
	f.accepted = true
	return serverapi.ChatInputAdmissionResult{
		QueueItemID:          runtimeids.NewQueueItemID(),
		Disposition:          runtimeinput.InputAdmissionStartedTurn,
		Accepted:             true,
		PromptHistoryFailure: errors.New("prompt history unavailable"),
	}, nil
}

func (*chatLifecycle) AdmitManualCompaction(context.Context, *runtimepb.CompactContextRequest) (bool, error) {
	panic("unexpected compaction")
}

func (*chatLifecycle) AdmitChatShellInput(context.Context, runtimeids.SessionID, runtimeids.QueueItemID, runtimeinput.ShellCommand, runtimeinput.PendingWorkLane) (serverapi.ChatInputAdmissionResult, error) {
	panic("unexpected Shell admission")
}

func TestChatOperationLifetime(t *testing.T) {
	for stage, name := range map[chatStage]string{resolveChat: "resolution", createSession: "creation", openRuntime: "opening", admitInput: "admission"} {
		for disconnect, action := range map[bool]string{true: "disconnect", false: "shutdown"} {
			t.Run(name+"/"+action, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					owner := operation.NewOperationOwner()
					caller, cancel := context.WithCancel(t.Context())
					defer cancel()
					entered := make(chan context.Context, 1)
					release := make(chan struct{})
					f := chatLifecycle{session: runtimeids.NewSessionID(), target: validNewChatTarget()}
					f.wait = func(ctx context.Context, at chatStage) error {
						if at == stage {
							entered <- ctx
							<-release
						}
						return context.Cause(ctx)
					}
					result := make(chan error, 1)
					go func() {
						_, err := f.steer(caller, owner)
						result <- err
					}()
					work := <-entered
					if disconnect {
						cancel()
						if err := <-result; !errors.Is(err, context.Canceled) || work.Err() != nil {
							t.Fatalf("caller: %v, operation: %v", err, work.Err())
						}
						close(release)
						synctest.Wait()
						if !f.accepted {
							t.Fatal("disconnected Chat failed to reach admission")
						}
						_ = owner.Close()
						return
					}
					closed := make(chan error, 1)
					go func() { closed <- owner.Close() }()
					synctest.Wait()
					if !errors.Is(context.Cause(work), operation.ErrOperationOwnerClosed) || len(closed) != 0 {
						t.Fatal("shutdown must cancel and wait for Chat")
					}
					if _, err := f.steer(caller, owner); !errors.Is(err, operation.ErrOperationOwnerClosed) {
						t.Fatalf("late Chat: %v", err)
					}
					close(release)
					if err := <-closed; err != nil || f.accepted {
						t.Fatalf("shutdown: %v, accepted: %v", err, f.accepted)
					}
					<-result
				})
			})
		}
	}
}

func TestChatAdmissionOutcomesCarrySession(t *testing.T) {
	owner := operation.NewOperationOwner()
	defer owner.Close()
	for _, reject := range []error{nil, &serverapi.PendingWorkCapacityError{}} {
		f := chatLifecycle{session: runtimeids.NewSessionID(), target: validNewChatTarget(), reject: reject, wait: func(context.Context, chatStage) error { return nil }}
		result, err := f.steer(t.Context(), owner)
		if err != nil || result.GetSession().GetSessionId() != f.session.String() {
			t.Fatalf("Steer: %v, %v", result, err)
		}
		if reject != nil {
			if result.GetNotAccepted().GetPendingWorkCapacity() == nil {
				t.Fatalf("missing capacity rejection: %v", result)
			}
		} else if result.GetAccepted().GetDisposition() != chatpb.InputAdmissionDisposition_INPUT_ADMISSION_DISPOSITION_STARTED_TURN ||
			result.GetAccepted().GetDiagnostic().GetPromptHistoryFailure() == nil {
			t.Fatalf("missing turn or history diagnostic: %v", result)
		}
	}
}

func validNewChatTarget() *chatpb.NewChatTarget {
	questions, autoCompaction := true, true
	return &chatpb.NewChatTarget{
		ProjectId:   "project-1",
		WorkspaceId: "workspace-1",
		InitialSettings: &chatsettingspb.InitialChatSettings{
			AgentRole:             "default",
			Supervisor:            chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF,
			QuestionsEnabled:      &questions,
			AutoCompactionEnabled: &autoCompaction,
		},
	}
}
