package runtimewire

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"

	askquestion "core/server/tools"
)

func TestOutsideWorkspaceApprovalDecisionAndCache(t *testing.T) {
	for _, decision := range []struct {
		answer askquestion.AskQuestionApprovalDecision
		kind   askquestion.FileAccessApprovalKind
	}{
		{askquestion.AskQuestionApprovalDecisionAllowOnce, askquestion.FileAccessApprovalAllowOnce},
		{askquestion.AskQuestionApprovalDecisionAllowSession, askquestion.FileAccessApprovalAllowSession},
		{askquestion.AskQuestionApprovalDecisionDeny, askquestion.FileAccessApprovalDeny},
	} {
		t.Run(string(decision.answer), func(t *testing.T) {
			commentary := "approval commentary"
			answer := askquestion.AskQuestionApproval{Decision: decision.answer, Commentary: &commentary}
			calls := 0
			broker := askquestion.NewAskQuestionBroker()
			broker.SetLifecycleAskHandler(func(_ context.Context, request askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
				calls++
				return answer, request.AcceptApproval(answer)
			})
			approver := NewOutsideWorkspaceApprover(broker)
			for call := 1; call <= 2; call++ {
				request := outsideWorkspaceApprovalRequest()
				if call == 2 {
					request = []askquestion.FileAccessTarget{{
						RequestedPath: "/different/outside/file",
						ResolvedPath:  "/different/outside/file",
					}}
				}
				result, err := approver.Approve(outsideWorkspaceApprovalContext(), request)
				want := askquestion.FileAccessApproval{Kind: decision.kind, Commentary: &commentary}
				wantCalls := call
				if call == 2 && decision.kind == askquestion.FileAccessApprovalAllowSession {
					want = askquestion.FileAccessApproval{Kind: askquestion.FileAccessApprovalSessionCached}
					wantCalls = 1
				}
				if err != nil || !reflect.DeepEqual(result, want) || calls != wantCalls {
					t.Fatalf("Approve #%d = %+v, %v; prompts = %d; want %+v, prompts = %d", call, result, err, calls, want, wantCalls)
				}
			}
		})
	}
}

func TestOutsideWorkspaceApprovalFailureDoesNotCache(t *testing.T) {
	cause := errors.New("approval handler failed")
	for _, failure := range []struct {
		name string
		err  error
	}{
		{name: "invalid decision"},
		{name: "handler failure", err: cause},
	} {
		t.Run(failure.name, func(t *testing.T) {
			broker := askquestion.NewAskQuestionBroker()
			calls := 0
			broker.SetLifecycleAskHandler(func(context.Context, askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
				calls++
				return askquestion.AskQuestionApproval{Decision: "invalid"}, failure.err
			})
			approver := NewOutsideWorkspaceApprover(broker)
			for call := 1; call <= 2; call++ {
				result, err := approver.Approve(outsideWorkspaceApprovalContext(), outsideWorkspaceApprovalRequest())
				if err == nil || result.Kind != askquestion.FileAccessApprovalDeny || calls != call {
					t.Fatalf("Approve #%d = %+v, %v; prompts = %d", call, result, err, calls)
				}
				if failure.err != nil && !errors.Is(err, failure.err) {
					t.Fatalf("Approve error = %v, want %v", err, failure.err)
				}
			}
		})
	}
}

func outsideWorkspaceApprovalContext() context.Context {
	ctx, _ := askquestion.BeginExecution(context.Background(), askquestion.ExecutionIdentity{
		StepID:     "22222222-2222-4222-8222-222222222222",
		ToolCallID: "call-edit",
	})
	return ctx
}

func outsideWorkspaceApprovalRequest() []askquestion.FileAccessTarget {
	return []askquestion.FileAccessTarget{{
		RequestedPath: "/outside/file",
		ResolvedPath:  "/real/outside/file",
	}}
}

func TestOutsideWorkspaceApprovalRetainsExecutingToolIdentity(t *testing.T) {
	broker := askquestion.NewAskQuestionBroker()
	var received askquestion.AskQuestionRequest
	broker.SetLifecycleAskHandler(func(_ context.Context, request askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		received = request
		resolution := askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce}
		return resolution, request.AcceptApproval(resolution)
	})
	approver := NewOutsideWorkspaceApprover(broker)
	targets := []askquestion.FileAccessTarget{{
		RequestedPath: "/outside/file",
		ResolvedPath:  "/real/outside/file",
	}}

	_, err := approver.Approve(
		outsideWorkspaceApprovalContext(),
		targets,
	)
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if received.StepID != "22222222-2222-4222-8222-222222222222" ||
		received.ToolCallID != "call-edit" {
		t.Fatalf("approval identity = step %q tool %q", received.StepID, received.ToolCallID)
	}
	if !reflect.DeepEqual(received.AccessTargets, targets) {
		t.Fatalf("approval targets = %+v, want %+v", received.AccessTargets, targets)
	}
	if received.Question != "" {
		t.Fatalf("server materialized access Approval copy %q", received.Question)
	}
}

func TestOutsideWorkspaceApprovalWaitsForOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		broker := askquestion.NewAskQuestionBroker()
		requests := make(chan askquestion.AskQuestionRequest)
		answers := make(chan askquestion.AskQuestionApproval)
		broker.SetLifecycleAskHandler(func(_ context.Context, request askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
			requests <- request
			answer := <-answers
			return answer, request.AcceptApproval(answer)
		})
		done := make(chan error, 1)
		go func() {
			_, err := NewOutsideWorkspaceApprover(broker).Approve(outsideWorkspaceApprovalContext(), outsideWorkspaceApprovalRequest())
			done <- err
		}()
		request := <-requests
		want := []askquestion.AskQuestionApprovalOption{
			{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce},
			{Decision: askquestion.AskQuestionApprovalDecisionAllowSession},
			{Decision: askquestion.AskQuestionApprovalDecisionDeny},
		}
		if !request.Approval || len(request.Suggestions) != 0 || !reflect.DeepEqual(request.ApprovalOptions, want) {
			t.Fatalf("unexpected choices: %+v", request)
		}
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("returned before owner decision: %v", err)
		default:
		}
		answers <- askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionDeny}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
