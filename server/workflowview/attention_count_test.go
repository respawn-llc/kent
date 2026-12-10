package workflowview

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"core/internal/testharness/workflowfixture"
	"core/server/sessionruntime"
	"core/server/tools"
	"core/server/workflow"
	"core/server/workflowstore"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type countItemKind int

const (
	countOrdinary countItemKind = iota + 1
	countRuntimeApproval
	countWorkflowApproval
	countInterruption
)

type countExpectedItem struct {
	taskID workflow.TaskID
	kind   countItemKind
}

func countQuestionItem(taskID workflow.TaskID, kind countItemKind) countExpectedItem {
	return countExpectedItem{taskID: taskID, kind: kind}
}

// Check the existing paged Inbox against independently assigned Task IDs and
// item kinds before testing the new aggregate. A failure of the aggregate
// should not prevent the remaining fixture transitions from exercising it.
func checkAttentionCount(t *testing.T, attention *Attention, expected ...countExpectedItem) {
	t.Helper()
	wantItems := make(map[countExpectedItem]int)
	wantTasks := make(map[workflow.TaskID]bool)
	for _, item := range expected {
		wantItems[item]++
		wantTasks[item.taskID] = true
	}
	gotItems := make(map[countExpectedItem]int)
	gotTasks := make(map[workflow.TaskID]bool)
	itemIDs := make(map[string]bool)
	var token *string
	for {
		page, err := attention.List(t.Context(), &taskpb.AttentionListRequest{PageSize: 40, PageToken: token})
		if err != nil {
			t.Fatalf("Inbox page failed: %v", err)
		}
		for _, item := range page.Items {
			if itemIDs[item.Id] {
				t.Fatalf("duplicate item across Inbox pages: %s", item.Id)
			}
			itemIDs[item.Id] = true
			taskID := workflow.TaskID(item.TaskId)
			var kind countItemKind
			switch detail := item.Detail.(type) {
			case *taskpb.AttentionItem_Question:
				switch detail.Question.GetQuestion().GetQuestion().(type) {
				case *promptpb.ObservationQuestion_Ask:
					kind = countOrdinary
				case *promptpb.ObservationQuestion_Approval:
					kind = countRuntimeApproval
				default:
					t.Fatalf("unexpected prompt detail: %v", detail.Question)
				}
			case *taskpb.AttentionItem_Approval:
				kind = countWorkflowApproval
			case *taskpb.AttentionItem_InterruptedCurrentNode:
				kind = countInterruption
			default:
				t.Fatalf("unexpected attention detail: %v", item.Detail)
			}
			gotItems[countExpectedItem{taskID: taskID, kind: kind}]++
			gotTasks[taskID] = true
		}
		if page.NextPageToken == nil {
			break
		}
		if len(page.Items) == 0 || (token != nil && *token == *page.NextPageToken) {
			t.Fatal("Inbox continuation failed to advance")
		}
		token = page.NextPageToken
	}
	if !maps.Equal(wantTasks, gotTasks) || !maps.Equal(wantItems, gotItems) {
		t.Fatalf("Inbox fixture items = %v, want %v", gotItems, wantItems)
	}
	t.Logf("Inbox fixture verified: %d items, %d distinct Tasks", len(expected), len(wantTasks))
	count, err := attention.CountTasks(t.Context())
	if err != nil {
		t.Errorf("CountTasks for %d distinct Tasks: %v", len(wantTasks), err)
	} else if count == nil || int(count.TaskCount) != len(wantTasks) {
		t.Errorf("CountTasks = %v, want %d distinct Tasks", count, len(wantTasks))
	}
}

func TestAttentionCountTasksMixedMembership(t *testing.T) {
	fixture := newCurrentNodeViewFixture(t, true)
	feed := make(countPromptFeed, 8)
	authority := fixture.newPromptAuthority(t, feed)
	plan := fixture.newAgentRuntimePlan(t)
	prompts := currentNodeViewPrompts{bySession: make(map[string][]*promptpb.ObservationQuestion)}
	definitions := mustDefinitionProjection(t, fixture.store)
	attention, err := NewAttention(fixture.metadata, definitions, authority, prompts)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("empty", func(t *testing.T) { checkAttentionCount(t, attention) })

	// Real independent execution scopes on a three-branch Task: a Question,
	// runtime Approval (projected as Question), and durable error interruption.
	parallel := fixture
	parallel.workflowID = attentionCountParallelWorkflow(t, fixture.store)
	if _, err := fixture.store.LinkWorkflowWithDefaultPolicy(t.Context(), fixture.binding.ProjectID, parallel.workflowID, workflowstore.WorkflowLinkDefaultNever); err != nil {
		t.Fatal(err)
	}
	branched := parallel.createBacklogTask(t, "Overlapping live and durable attention")
	nodes := parallel.startTaskNodes(t, branched)
	if len(nodes) != 3 {
		t.Fatalf("fan-out fixture created %d Current Nodes, want 3", len(nodes))
	}
	ordinary := countQuestionItem(branched.ID, countOrdinary)
	runtimeApproval := countQuestionItem(branched.ID, countRuntimeApproval)
	interruption := countExpectedItem{taskID: branched.ID, kind: countInterruption}

	questionRequest := countQuestionRequest()
	question := parallel.startCurrentNodePromptUsing(t, nodes[0], questionRequest, authority, plan)
	prompts.bySession[question.sessionID.String()] = []*promptpb.ObservationQuestion{feed.await(t, question)}
	t.Run("question_only", func(t *testing.T) { checkAttentionCount(t, attention, ordinary) })

	approval := parallel.startCurrentNodePromptUsing(t, nodes[1], workflowViewApprovalRequest(), authority, plan)
	prompts.bySession[approval.sessionID.String()] = []*promptpb.ObservationQuestion{feed.await(t, approval)}
	t.Run("live_overlap", func(t *testing.T) { checkAttentionCount(t, attention, ordinary, runtimeApproval) })

	interruptAttentionNode(t, fixture, nodes[2], workflow.CurrentNodeInterruptionReason("server_restart"))
	t.Run("live_durable_overlap", func(t *testing.T) {
		checkAttentionCount(t, attention, ordinary, runtimeApproval, interruption)
	})

	// A second Project in the very same store and workflow.
	second := fixture
	second.binding, err = fixture.metadata.RegisterWorkspaceBinding(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if second.binding.ProjectID == fixture.binding.ProjectID {
		t.Fatal("second fixture Project reused the first Project identity")
	}
	if err := fixture.metadata.SetProjectKey(t.Context(), second.binding.ProjectID, "TWO"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.LinkWorkflowWithDefaultPolicy(t.Context(), second.binding.ProjectID, second.workflowID, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatal(err)
	}
	durableApproval := second.startTask(t, "Workflow Approval")
	completed, err := workflowfixture.CompleteCurrentNode(t, fixture.ctx, fixture.metadata, fixture.store, workflowstore.CurrentNodeCompletionRequest{
		Source: durableApproval.currentNode, TransitionID: "done",
	})
	if err != nil || completed.PendingApproval == nil {
		t.Fatalf("complete to pending Workflow Approval: %v, %v", completed.PendingApproval, err)
	}
	approvalItem := countExpectedItem{taskID: durableApproval.task.ID, kind: countWorkflowApproval}
	errorTask := second.startTask(t, "Error interruption")
	interruptAttentionNode(t, second, errorTask, workflow.CurrentNodeInterruptionReason("server_restart"))
	errorItem := countExpectedItem{taskID: errorTask.task.ID, kind: countInterruption}
	t.Run("two_projects", func(t *testing.T) {
		checkAttentionCount(t, attention, ordinary, runtimeApproval, interruption, approvalItem, errorItem)
	})

	// Exclusions coexist with all eligible item kinds, not merely an empty
	// isolated read. The retired prompt still has a live reference, but the
	// materialized PendingPromptSource intentionally no longer contains it.
	retired := fixture.startCurrentNodePromptUsing(t, fixture.startTask(t, "Retired question"), countQuestionRequest(), authority, plan)
	_ = feed.await(t, retired)
	standalone := fixture.startPromptExecution(t, fixture.newCurrentNodeViewSession(t), countQuestionRequest(), authority, plan, nil)
	prompts.bySession[standalone.sessionID.String()] = []*promptpb.ObservationQuestion{feed.await(t, standalone)}
	interruptAttentionNode(t, second, second.startTask(t, "User interrupt"), workflow.CurrentNodeInterruptionReasonUserInterrupt)
	interruptAttentionNode(t, second, second.startTask(t, "Runtime cancellation"), workflow.CurrentNodeInterruptionReasonRuntimeCanceled)
	fixture.createBacklogTask(t, "No attention")
	disjoint := fixture.startTask(t, "Question-only Task alongside durable attention")
	disjointQuestion := fixture.startCurrentNodePromptUsing(t, disjoint, countQuestionRequest(), authority, plan)
	prompts.bySession[disjointQuestion.sessionID.String()] = []*promptpb.ObservationQuestion{feed.await(t, disjointQuestion)}
	disjointItem := countQuestionItem(disjoint.task.ID, countOrdinary)
	t.Run("mixed_with_exclusions", func(t *testing.T) {
		checkAttentionCount(t, attention, ordinary, runtimeApproval, interruption, approvalItem, errorItem, disjointItem)
	})
	disjointQuestion.resolve(t, fixture.ctx, workflowViewQuestionAnswer("Yes"))
	delete(prompts.bySession, disjointQuestion.sessionID.String())
	t.Run("disjoint_live_task_resolved", func(t *testing.T) {
		checkAttentionCount(t, attention, ordinary, runtimeApproval, interruption, approvalItem, errorItem)
	})

	// Check propagation of a read error without treating it as a successful
	// zero or returning only the durable portion of the result.
	t.Run("failed_live_read", func(t *testing.T) {
		cause := errors.New("fixture prompt source unavailable")
		failed, err := NewAttention(fixture.metadata, definitions, authority, failingCountPromptSource{cause})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := failed.List(t.Context(), &taskpb.AttentionListRequest{PageSize: 40}); !errors.Is(err, cause) {
			t.Fatalf("fixture List error = %v, want source failure", err)
		}
		if result, err := failed.CountTasks(t.Context()); result != nil || !errors.Is(err, cause) {
			t.Errorf("CountTasks failed live read = %v, %v, want source failure and no result", result, err)
		}
	})

	question.resolve(t, fixture.ctx, workflowViewQuestionAnswer("Yes"))
	delete(prompts.bySession, question.sessionID.String())
	t.Run("partial_resolution", func(t *testing.T) {
		checkAttentionCount(t, attention, runtimeApproval, interruption, approvalItem, errorItem)
	})
	approval.resolve(t, fixture.ctx, tools.AskQuestionApproval{Decision: tools.AskQuestionApprovalDecisionAllowOnce})
	delete(prompts.bySession, approval.sessionID.String())
	t.Run("only_durable_on_overlapping_task", func(t *testing.T) {
		checkAttentionCount(t, attention, interruption, approvalItem, errorItem)
	})
	interruptAttentionNode(t, fixture, nodes[1], workflow.CurrentNodeInterruptionReason("server_restart"))
	t.Run("durable_overlap", func(t *testing.T) {
		checkAttentionCount(t, attention, interruption, interruption, approvalItem, errorItem)
	})
	resumeAttentionNode(t, fixture, nodes[2].currentNode)
	t.Run("durable_partial_resolution", func(t *testing.T) {
		checkAttentionCount(t, attention, interruption, approvalItem, errorItem)
	})
	resumeAttentionNode(t, fixture, nodes[1].currentNode)
	t.Run("final_removal", func(t *testing.T) { checkAttentionCount(t, attention, approvalItem, errorItem) })
	pendingPlan, err := fixture.store.PlanPendingApproval(t.Context(), completed.PendingApproval.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.CommitPendingApproval(t.Context(), pendingPlan, workflowfixture.PrepareCurrentNodeSessions(t, t.Context(), fixture.metadata, pendingPlan.StartContexts())); err != nil {
		t.Fatal(err)
	}
	t.Run("workflow_approval_resolved", func(t *testing.T) { checkAttentionCount(t, attention, errorItem) })
	resumeAttentionNode(t, second, errorTask.currentNode)
	t.Run("only_exclusions_remain", func(t *testing.T) { checkAttentionCount(t, attention) })

	liveOnly := fixture.startTask(t, "Live-only Task")
	finalQuestion := fixture.startCurrentNodePromptUsing(t, liveOnly, countQuestionRequest(), authority, plan)
	prompts.bySession[finalQuestion.sessionID.String()] = []*promptpb.ObservationQuestion{feed.await(t, finalQuestion)}
	t.Run("live_only_task", func(t *testing.T) {
		checkAttentionCount(t, attention, countQuestionItem(liveOnly.task.ID, countOrdinary))
	})
	finalQuestion.resolve(t, fixture.ctx, workflowViewQuestionAnswer("Yes"))
	// The materialized snapshot outlives its execution here. It must not
	// contribute once its authoritative live reference is gone.
	t.Run("live_only_final_resolution", func(t *testing.T) { checkAttentionCount(t, attention) })

	approvalOnly := fixture.startTask(t, "Runtime Approval-only Task")
	finalApproval := fixture.startCurrentNodePromptUsing(t, approvalOnly, workflowViewApprovalRequest(), authority, plan)
	prompts.bySession[finalApproval.sessionID.String()] = []*promptpb.ObservationQuestion{feed.await(t, finalApproval)}
	t.Run("runtime_approval_only_task", func(t *testing.T) {
		checkAttentionCount(t, attention, countQuestionItem(approvalOnly.task.ID, countRuntimeApproval))
	})
	finalApproval.resolve(t, fixture.ctx, tools.AskQuestionApproval{Decision: tools.AskQuestionApprovalDecisionAllowOnce})
	t.Run("runtime_approval_final_resolution", func(t *testing.T) { checkAttentionCount(t, attention) })
	retired.resolve(t, fixture.ctx, workflowViewQuestionAnswer("Yes"))
	standalone.resolve(t, fixture.ctx, workflowViewQuestionAnswer("Yes"))
}

func TestAttentionCountTasksBeyondFirstPage(t *testing.T) {
	fixture := newCurrentNodeViewFixture(t, false)
	attention := fixture.attention(t)
	var expected []countExpectedItem
	var oldest *workflow.CurrentNodeReference
	for i := 0; i < 41; i++ {
		started := fixture.startTask(t, fmt.Sprintf("Interrupted Task %d", i))
		interruptAttentionNode(t, fixture, started, workflow.CurrentNodeInterruptionReason("server_restart"))
		fixture.setCurrentNodeInterruptedAt(t, started.currentNode, int64(1_000+i))
		expected = append(expected, countExpectedItem{taskID: started.task.ID, kind: countInterruption})
		if i == 0 {
			oldest = &started.currentNode
		}
	}
	first, err := attention.List(t.Context(), &taskpb.AttentionListRequest{PageSize: 40})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 40 || first.NextPageToken == nil {
		t.Fatalf("first page contains %d items, continuation = %v", len(first.Items), first.NextPageToken)
	}
	offPage := expected[0].taskID
	for _, item := range first.Items {
		if item.TaskId == string(offPage) {
			t.Fatalf("oldest Task %s unexpectedly present on first page", offPage)
		}
	}
	t.Run("41_distinct_tasks", func(t *testing.T) { checkAttentionCount(t, attention, expected...) })
	resumeAttentionNode(t, fixture, *oldest)
	t.Run("40_after_offpage_removal", func(t *testing.T) { checkAttentionCount(t, attention, expected[1:]...) })
	t.Run("failed_durable_read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := attention.List(ctx, &taskpb.AttentionListRequest{PageSize: 40}); !errors.Is(err, context.Canceled) {
			t.Fatalf("fixture List error = %v, want canceled database read", err)
		}
		if result, err := attention.CountTasks(ctx); result != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("CountTasks failed durable read = %v, %v, want canceled database read and no result", result, err)
		}
	})
}

func interruptAttentionNode(t *testing.T, fixture currentNodeViewFixture, started startedCurrentNodeViewTask, reason workflow.CurrentNodeInterruptionReason) {
	t.Helper()
	if err := fixture.store.InterruptCurrentNode(fixture.ctx, started.currentNode, reason, workflow.NewCurrentNodeInterruptionDetail(string(reason), nil)); err != nil {
		t.Fatalf("InterruptCurrentNode: %v", err)
	}
}

func resumeAttentionNode(t *testing.T, fixture currentNodeViewFixture, reference workflow.CurrentNodeReference) {
	t.Helper()
	plan, err := fixture.store.PlanTaskResume(fixture.ctx, reference.TaskID, []workflow.CurrentNodeReference{reference}, nil)
	if err != nil {
		t.Fatalf("PlanTaskResume: %v", err)
	}
	if _, err := fixture.store.CommitTaskResume(fixture.ctx, plan, workflowfixture.PrepareCurrentNodeSessions(t, fixture.ctx, fixture.metadata, plan.StartContexts())); err != nil {
		t.Fatalf("CommitTaskResume: %v", err)
	}
}

func countQuestionRequest() tools.AskQuestionRequest {
	return tools.AskQuestionRequest{ToolCallID: runtimeids.ToolCallID(uuid.NewString()), StepID: uuid.NewString(), Question: "Proceed?"}
}

// Observes publication by the real execution authority, including standalone
// Sessions. The fixture controls the materialized projection separately to
// exercise the live-reference/materialization intersection.
type countPromptFeed chan *promptpb.ObservationQuestion

func (f countPromptFeed) PromptPendingScope(scope sessionruntime.ExecutionScope, request tools.AskQuestionRequest, createdAt time.Time) error {
	resource, ok := scope.Resource()
	if !ok {
		return errors.New("fixture expected an Agent prompt")
	}
	if request.Approval {
		f <- &promptpb.ObservationQuestion{Question: &promptpb.ObservationQuestion_Approval{Approval: &promptpb.Approval{
			SessionId: resource.SessionID().String(), StepId: request.StepID, ToolCallId: string(request.ToolCallID),
			CreatedAt: timestamppb.New(createdAt), Question: &request.Question,
			Options: []*promptpb.ApprovalOption{
				{Decision: promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE},
				{Decision: promptpb.ApprovalDecision_APPROVAL_DECISION_DENY},
			},
		}}}
	} else {
		f <- &promptpb.ObservationQuestion{Question: &promptpb.ObservationQuestion_Ask{Ask: &promptpb.Question{
			SessionId: resource.SessionID().String(), StepId: request.StepID, ToolCallId: string(request.ToolCallID),
			CreatedAt: timestamppb.New(createdAt), Question: request.Question,
		}}}
	}
	return nil
}

func (countPromptFeed) PromptResolvedScope(sessionruntime.ExecutionScope, string) error { return nil }

func (f countPromptFeed) await(t *testing.T, prompt currentNodeViewPrompt) *promptpb.ObservationQuestion {
	t.Helper()
	select {
	case snapshot := <-f:
		details, err := pendingPromptDetails(snapshot)
		if err != nil || details.GetSessionId() != prompt.sessionID.String() || details.GetToolCallId() != string(prompt.request.ToolCallID) {
			t.Fatalf("unexpected prompt publication: %+v", snapshot)
		}
		return snapshot
	case <-time.After(3 * time.Second):
		t.Fatal("fixture prompt was not published")
		return nil
	}
}

type failingCountPromptSource struct{ cause error }

func (f failingCountPromptSource) ListPendingPrompts(string) ([]*promptpb.ObservationQuestion, error) {
	return nil, f.cause
}

func attentionCountParallelWorkflow(t *testing.T, store *workflowstore.Store) runtimeids.WorkflowID {
	t.Helper()
	created, err := store.CreateWorkflow(t.Context(), workflowstore.CreateWorkflowRequest{Name: "Parallel attention"})
	if err != nil {
		t.Fatal(err)
	}
	workflowfixture.SaveStoreGraph(t, t.Context(), store, created.ID, func(definition workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		start := currentNodeViewNodeIDByKind(t, definition, workflow.NodeKindStart)
		terminal := currentNodeViewNodeIDByKind(t, definition, workflow.NodeKindTerminal)
		join := workflow.NodeID(runtimeids.NewGraphEntityID())
		request.Nodes = append(request.Nodes, workflowstore.NodeRecord{ID: join, WorkflowID: created.ID, Key: "join", Kind: workflow.NodeKindJoin, DisplayName: "Join"})
		addGroup := func(source workflow.NodeID, key string) workflow.TransitionGroupID {
			id := workflow.TransitionGroupID(runtimeids.NewGraphEntityID())
			request.TransitionGroups = append(request.TransitionGroups, workflowstore.TransitionGroupRecord{ID: id, WorkflowID: created.ID, SourceNodeID: source, TransitionID: workflow.TransitionID(key), DisplayName: key})
			return id
		}
		addEdge := func(group workflow.TransitionGroupID, target workflow.NodeID, key, prompt string) {
			request.Edges = append(request.Edges, workflowstore.EdgeRecord{
				ID: workflow.EdgeID(runtimeids.NewGraphEntityID()), WorkflowID: created.ID, TransitionGroupID: group, Key: workflow.ModelKey(key), TargetNodeID: target,
				AssigneeSelection: workflow.AssigneeSelectionConfigured, ThinkingSelection: workflow.ThinkingSelectionConfigured, ContextMode: workflow.ContextModeNewSession, PromptTemplate: prompt,
			})
		}
		split := addGroup(start, "start")
		for _, key := range []string{"question", "approval", "interruption"} {
			node := workflow.NodeID(runtimeids.NewGraphEntityID())
			request.Nodes = append(request.Nodes, workflowstore.NodeRecord{ID: node, WorkflowID: created.ID, Key: workflow.ModelKey(key), Kind: workflow.NodeKindAgent, DisplayName: key, SubagentRole: "coder"})
			addEdge(split, node, key, "Perform work.")
			addEdge(addGroup(node, "join_"+key), join, "join_"+key, "")
		}
		addEdge(addGroup(join, "done"), terminal, "done", "")
	})
	return created.ID
}
