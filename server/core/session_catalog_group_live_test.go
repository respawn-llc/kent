package core

import (
	"context"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/llm"
	"core/server/runtimewire"
	"core/server/tools"
	"core/shared/apicontract"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	"core/shared/runtimeids"
	"core/shared/toolspec"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type catalogModelGate struct {
	started chan struct{}
	release chan struct{}
}

func newCatalogModelGate() *catalogModelGate {
	return &catalogModelGate{started: make(chan struct{}), release: make(chan struct{})}
}

func (g *catalogModelGate) hold(ctx context.Context) error {
	close(g.started)
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *catalogModelGate) await(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(5 * time.Second):
		t.Fatal("model did not reach controlled request")
	}
}

func catalogAwaitActivity(t *testing.T, f catalogFixture, id string, state runtimepb.ActivityState) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		view, err := f.app.SessionViewClient().GetSessionMainView(ctx, &sessionpb.MainViewRequest{SessionId: requestfixture.Selector(t, id)})
		if err != nil {
			t.Fatal(err)
		}
		if view.GetMainView().GetActivity().GetState() == state {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Session %s activity = %s, want %s", id, view.GetMainView().GetActivity().GetState(), state)
		case <-ticker.C:
		}
	}
}

func TestSessionCatalogGroupLiveQuestionApprovalAndReadOnlyObservation(t *testing.T) {
	for _, approval := range []bool{false, true} {
		name := "Question"
		if approval {
			name = "Approval"
		}
		t.Run(name, func(t *testing.T) {
			first, resumed := newCatalogModelGate(), newCatalogModelGate()
			call := llm.ToolCall{ID: "catalog-prompt", Name: string(toolspec.ToolAskQuestion), Input: json.RawMessage(`{"question":"Continue?"}`)}
			if approval {
				path := filepath.Join(testsetup.NonTemporaryDirectory(t, "kent-catalog-approval-", tools.IsPathInTemporaryDir), "image.png")
				file, err := os.Create(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := png.Encode(file, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
					_ = file.Close()
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
				input, err := json.Marshal(map[string]string{"path": path})
				if err != nil {
					t.Fatal(err)
				}
				call.Name, call.Input = string(toolspec.ToolViewImage), input
			}
			prompt := scriptedllm.ToolBatch("working", call)
			prompt.Response.OutputItems = []llm.ResponseItem{{
				Type: llm.ResponseItemTypeFunctionCall,
				ID:   new(string(call.ID)), CallID: new(string(call.ID)),
			}}
			prompt.BeforeResponse = first.hold
			finish := scriptedllm.FinalAnswer("done")
			finish.BeforeResponse = resumed.hold
			finish.ExpectedToolResults = []scriptedllm.ExpectedToolResult{{CallID: string(call.ID), Name: call.Name}}
			model := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{prompt, finish}})
			f := newCatalogFixture(t, func(_ context.Context, request runtimewire.RuntimeClientRequest) (llm.Client, error) {
				if request.Purpose == runtimewire.RuntimeClientPurposeMain {
					return model, nil
				}
				return scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{scriptedllm.FinalAnswer("done")}}), nil
			})
			id := f.registered(t, catalogMain, time.Now().UTC())
			cold := f.durable(t, catalogMain)
			pid := f.binding.ProjectID
			assertMembership := func(want projectpb.SessionGroup) {
				t.Helper()
				for _, group := range []projectpb.SessionGroup{catalogAttention, catalogActive, catalogInactive} {
					page := f.page(t, pid, catalogMain, &group, nil, nil)
					wantIDs := map[string]bool{id: group == want, cold: group == catalogInactive}
					seen := make(map[string]int)
					for _, row := range page.Sessions {
						seen[row.SessionId]++
					}
					for sessionID, present := range wantIDs {
						wantCount := 0
						if present {
							wantCount = 1
						}
						if seen[sessionID] != wantCount {
							t.Errorf("Page %s contains %s %d times, want %d", group, sessionID, seen[sessionID], wantCount)
						}
					}
					if page.GetGroupInfo().GetGroup() != group {
						t.Errorf("group info = %v, want %s", page.GroupInfo, group)
					}
				}
			}
			checkEntry := func(sub apicontract.WorkflowEventSubscription, want projectpb.SessionGroup) {
				t.Helper()
				event, err := readCatalogEvent(t.Context(), sub, true)
				if err != nil {
					// Continue the controlled scenario on scaffold to verify
					// live Question/Approval and every downstream boundary.
					t.Errorf("entry into %s: %v", want, err)
				} else if err := protoapi.Validate(event); err != nil {
					t.Error(err)
				} else if event.GetProjectId() != pid || event.SessionGroupEntry.Category != catalogMain || event.SessionGroupEntry.Group != want {
					t.Errorf("entry = %v, want %s", event, want)
				}
				// Read the catalog immediately upon notification, while
				// the subsequent Runtime step is explicitly held.
				assertMembership(want)
			}
			assertMembership(catalogInactive)
			sub := f.subscribe(t)
			_, err := f.app.RuntimeControlClient().SubmitUserTurn(t.Context(), &runtimepb.SubmitUserTurnRequest{
				QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: id,
				Input: &runtimepb.UserTurnInput{Input: &runtimepb.UserTurnInput_Text{Text: "work"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			checkEntry(sub, catalogActive)
			first.await(t)
			catalogAwaitActivity(t, f, id, catalogRunning)
			assertMembership(catalogActive)
			// The only catalog observer is closed while the Model is held.
			// Reopening it and reading both Sessions must leave the run intact.
			if err := sub.Close(); err != nil {
				t.Fatal(err)
			}
			catalogAwaitActivity(t, f, id, catalogRunning)
			catalogAwaitActivity(t, f, cold, runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE)
			assertMembership(catalogActive)
			sub = f.subscribe(t)
			close(first.release)
			checkEntry(sub, catalogAttention)
			catalogAwaitActivity(t, f, id, catalogWaiting)
			assertMembership(catalogAttention)
			pending := &promptpb.ListPendingRequest{SessionId: requestfixture.Selector(t, id)}
			answer := &promptpb.AnswerBatchRequest{SessionId: pending.SessionId}
			if approval {
				list, err := f.app.ApprovalViewClient().ListPendingApprovalsBySession(t.Context(), pending)
				if err != nil {
					t.Fatal(err)
				}
				if len(list.Approvals) != 1 || list.Approvals[0].ToolCallId != string(call.ID) {
					t.Fatalf("pending approvals = %v", list)
				}
				item := list.Approvals[0]
				answer.StepId = item.StepId
				answer.Entries = []*promptpb.AnswerBatchEntry{{ToolCallId: item.ToolCallId,
					Answer: &promptpb.AnswerBatchEntry_ApprovalAnswer{ApprovalAnswer: &promptpb.ApprovalAnswer{
						Decision: promptpb.ApprovalDecision_APPROVAL_DECISION_DENY,
					}},
				}}
			} else {
				list, err := f.app.AskViewClient().ListPendingAsksBySession(t.Context(), pending)
				if err != nil {
					t.Fatal(err)
				}
				if len(list.Questions) != 1 || list.Questions[0].ToolCallId != string(call.ID) {
					t.Fatalf("pending questions = %v", list)
				}
				item := list.Questions[0]
				freeform := "continue"
				answer.StepId = item.StepId
				answer.Entries = []*promptpb.AnswerBatchEntry{{ToolCallId: item.ToolCallId,
					Answer: &promptpb.AnswerBatchEntry_QuestionAnswer{QuestionAnswer: &promptpb.QuestionAnswer{Freeform: &freeform}},
				}}
			}
			result, err := f.app.PromptControlClient().AnswerPromptBatch(t.Context(), answer)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Results) != 1 || result.Results[0].Outcome != promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_RESOLVED {
				t.Fatalf("prompt answer = %v", result)
			}
			checkEntry(sub, catalogActive)
			resumed.await(t)
			catalogAwaitActivity(t, f, id, catalogRunning)
			assertMembership(catalogActive)
			close(resumed.release)
			checkEntry(sub, catalogInactive)
			catalogAwaitActivity(t, f, id, catalogIdle)
			assertMembership(catalogInactive)
		})
	}
}
