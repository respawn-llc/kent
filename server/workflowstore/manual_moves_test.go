package workflowstore

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"core/server/metadata"
	"core/server/workflow"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/workflowcontract"
)

func TestManualMoveBacklogAcrossLinkedWorkflows(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	source := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	sourceLink := linkWorkflow(t, ctx, store, binding.ProjectID, source, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	destination := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	destinationLink := linkWorkflow(t, ctx, store, binding.ProjectID, destination, false)
	definition, _, err := store.GetDefinition(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	target := nodeByKind(t, definition, workflow.NodeKindStart)
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(target)})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanManualMove(ctx, prepared, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.CommitManualMove(ctx, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Mutation.Created) != 1 || result.Mutation.Created[0].Reference.NodeID != workflow.NodeIDOf(target) {
		t.Fatalf("destination=%+v", result)
	}
	moved, err := store.queries.GetTask(ctx, string(task.ID))
	if err != nil {
		t.Fatal(err)
	}
	if moved.WorkflowID != destination || moved.ShortID != task.ShortID || moved.ID != string(task.ID) {
		t.Fatalf("moved task=%+v", moved)
	}
	unlinked, err := store.UnlinkProjectWorkflow(ctx, sourceLink.ID, destinationLink.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(unlinked.Blockers) != 0 {
		t.Fatalf("unlink blocked: %+v", unlinked)
	}
}

func TestManualMoveTerminalAcrossWorkflowsPreservesTaskAfterBoardDeletion(t *testing.T) {
	ctx, store, binding, cfg := newTestStoreWithConfigContext(t)
	source := createValidWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, source, true)
	tag, err := store.CreateProjectLabel(ctx, binding.ProjectID, "Migration")
	if err != nil {
		t.Fatal(err)
	}
	task := createTask(t, ctx, store, CreateTaskRequest{ProjectID: binding.ProjectID, Title: "Retained Task", Body: "Retained content", LabelIDs: []string{tag.ID.String()}})
	started := startTask(t, ctx, store, task.ID)
	sessionID := associateTaskSessionForTest(t, ctx, store, binding, cfg, started.Mutation.Created[0].Reference, time.Now())
	sessionCount, err := store.CountTaskSessions(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	comment, err := store.AddComment(ctx, task.ID, "Retained context", "user", "operator")
	if err != nil {
		t.Fatal(err)
	}
	definition, _, err := store.GetDefinition(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := moveTask(t, store, ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(nodeByKind(t, definition, workflow.NodeKindTerminal))}); err != nil {
		t.Fatal(err)
	}
	destination := createValidWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, destination, true)
	peer := createDefaultTask(t, ctx, store, binding.ProjectID)
	if _, err := store.AddTaskDependency(ctx, TaskDependencyAddRequest{BlockerTaskID: task.ID, BlockedTaskID: peer.ID}); err != nil {
		t.Fatal(err)
	}
	definition, _, err = store.GetDefinition(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := moveTask(t, store, ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(nodeByKind(t, definition, workflow.NodeKindTerminal))}); err != nil {
		t.Fatal(err)
	}
	impact, err := store.PreviewWorkflowDelete(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := store.DeleteWorkflow(ctx, confirmedWorkflowDeleteRequest(impact, false))
	if err != nil || !deleted.Deleted {
		t.Fatalf("delete=%+v err=%v", deleted, err)
	}
	retained, err := store.queries.GetTask(ctx, string(task.ID))
	if err != nil {
		t.Fatal(err)
	}
	if retained.WorkflowID != destination || retained.Title != task.Title || retained.Body != task.Body || retained.ShortID != task.ShortID {
		t.Fatalf("retained=%+v", retained)
	}
	comments, err := store.ListComments(ctx, task.ID)
	if err != nil || len(comments) != 1 || comments[0].ID != comment.ID {
		t.Fatalf("comments=%+v err=%v", comments, err)
	}
	owner, err := store.TaskIDForSession(ctx, sessionID)
	if err != nil || owner == nil || *owner != task.ID {
		t.Fatalf("Session owner=%v err=%v", owner, err)
	}
	if count, err := store.CountTaskSessions(ctx, task.ID); err != nil || count != sessionCount {
		t.Fatalf("Sessions=%d err=%v", count, err)
	}
	assertTaskDependencyCount(t, store, task.ID, peer.ID, 1)
	tags, err := store.GetTaskLabelIDs(ctx, task.ID)
	if err != nil || len(tags) != 1 || tags[0] != tag.ID {
		t.Fatalf("labels=%v err=%v", tags, err)
	}
}

func TestManualMoveAcrossWorkflowsRejectsInProgressAndExecutableTargets(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	source := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, source, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	destination := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	definition, _, err := store.GetDefinition(ctx, destination)
	if err != nil {
		t.Fatal(err)
	}
	target := workflow.NodeIDOf(nodeByKind(t, definition, workflow.NodeKindStart))
	if _, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: target}); !errors.Is(err, ErrManualMoveDestinationUnlinked) {
		t.Fatalf("unlinked destination: %v", err)
	}
	linkWorkflow(t, ctx, store, binding.ProjectID, destination, false)
	executable := workflow.NodeIDOf(nodeByKey(t, definition, "implement"))
	if _, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: executable}); !errors.Is(err, ErrManualMoveDestinationExecutable) {
		t.Fatalf("executable destination: %v", err)
	}
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: target})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.PlanManualMove(ctx, prepared, nil)
	if err != nil {
		t.Fatal(err)
	}
	started := startTask(t, ctx, store, task.ID)
	if _, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: target}); !errors.Is(err, ErrManualMoveSourceInProgress) {
		t.Fatalf("in-progress source: %v", err)
	}
	if _, err := store.CommitManualMove(ctx, plan, nil); err == nil {
		t.Fatal("accepted stale Backlog plan after Task Start")
	}
	nodes, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != len(started.Mutation.Created) || !nodes[0].Reference.Equal(started.Mutation.Created[0].Reference) {
		t.Fatalf("changed rejected task: %+v", nodes)
	}
}

func TestApplyManualMoveRejectsAgentPlacementWithoutAssignmentPreparation(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	startTask(t, ctx, store, task.ID)
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual plan"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	plan, err := store.PlanManualMove(ctx, prepared, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitManualMove(ctx, plan, nil); err == nil {
		t.Fatal("ApplyManualMove allowed Agent placement without assignment preparation")
	}
	currentNodes, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes: %v", err)
	}
	if len(currentNodes) != 1 || currentNodes[0].Reference.NodeID == workflow.NodeIDOf(target) {
		t.Fatalf("Current Nodes after rejected Agent move = %+v, want unchanged origin", currentNodes)
	}
}

func TestManualMoveAssignmentPreparationIncludesCommentary(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	startTask(t, ctx, store, task.ID)
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Commentary:   "  operator handoff  ",
		Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual plan"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	var observed []CurrentNodeStartContext
	if _, err := applyManualMoveForStoreTestWithPreparation(
		t,
		ctx,
		store,
		prepared,
		nil,
		func(inputs []CurrentNodeStartContext) {
			observed = append([]CurrentNodeStartContext(nil), inputs...)
		},
	); err != nil {
		t.Fatalf("ApplyManualMoveWithTargetAssignments: %v", err)
	}
	if len(observed) != 1 ||
		observed[0].CurrentNode.CurrentInputValues[workflow.RuntimePromptParameterCommentary] != "operator handoff" {
		t.Fatalf("assignment preparation contexts = %+v, want trimmed operator commentary", observed)
	}
}

func TestManualMoveAssignmentPreparationResolvesPriorTransitionSessionID(t *testing.T) {
	ctx, store, binding, cfg := newTestStoreWithConfigContext(t)
	workflowID := createPromptNodeReferenceWorkflow(t, ctx, store)
	saveWorkflowGraphFixture(t, ctx, store, workflowID, func(def workflow.Definition, req *WorkflowGraphSaveRequest) {
		audit := edgeByKey(t, def, "audit")
		workflowGraphSaveEdgeRecord(t, req.Edges, audit.ID).PromptTemplate = "Audit {{.Params.next.session_id}}."
	})
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	plan := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	reviewResult, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       plan.Reference,
		TransitionID: "next",
		OutputValues: map[string]string{"summary": "approved plan"},
	})
	if err != nil {
		t.Fatalf("CompleteCurrentNode plan: %v", err)
	}
	priorSessionID := associateTaskSessionForTest(t, ctx, store, binding, cfg, plan.Reference, time.UnixMilli(1_700_000_000_000).UTC())
	review := reviewResult.Mutation.Created[0]
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "audit")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	var observed []CurrentNodeStartContext
	if _, err := applyManualMoveForStoreTestWithPreparation(
		t,
		ctx,
		store,
		prepared,
		nil,
		func(inputs []CurrentNodeStartContext) {
			observed = append([]CurrentNodeStartContext(nil), inputs...)
		},
	); err != nil {
		t.Fatalf("ApplyManualMoveWithTargetAssignments: %v", err)
	}
	if len(observed) != 1 ||
		observed[0].CurrentNode.Reference.NodeID != workflow.NodeIDOf(target) ||
		observed[0].PriorSessionIDs["next"] == nil ||
		*observed[0].PriorSessionIDs["next"] != priorSessionID {
		t.Fatalf("Manual Move assignment contexts = %+v, want prior Session %q from selected edge source after review %v", observed, priorSessionID, review.Reference)
	}
}

func TestManualMoveAssignmentPreparationResolvesSkippedTailLatestSessionID(t *testing.T) {
	ctx, store, binding, cfg := newTestStoreWithConfigContext(t)
	workflowID := createPromptNodeReferenceWorkflow(t, ctx, store)
	saveWorkflowGraphFixture(t, ctx, store, workflowID, func(def workflow.Definition, req *WorkflowGraphSaveRequest) {
		audit := edgeByKey(t, def, "audit")
		workflowGraphSaveEdgeRecord(t, req.Edges, audit.ID).PromptTemplate = "Audit {{.SessionId}}."
	})
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	startTask(t, ctx, store, task.ID)
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	review := nodeByKey(t, definition, "review")
	target := nodeByKey(t, definition, "audit")
	reviewReference, err := workflow.NewCurrentNodeReference(task.ID, workflow.NodeIDOf(review), nil)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference review: %v", err)
	}
	reviewSessionID := associateTaskSessionForTest(
		t,
		ctx,
		store,
		binding,
		cfg,
		reviewReference,
		time.UnixMilli(1_700_000_000_000).UTC(),
	)
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	var observed []CurrentNodeStartContext
	if _, err := applyManualMoveForStoreTestWithPreparation(
		t,
		ctx,
		store,
		prepared,
		nil,
		func(inputs []CurrentNodeStartContext) {
			observed = append([]CurrentNodeStartContext(nil), inputs...)
		},
	); err != nil {
		t.Fatalf("ApplyManualMoveWithTargetAssignments: %v", err)
	}
	if len(observed) != 1 {
		t.Fatalf("skipped-tail assignment contexts = %+v, want one target context", observed)
	}
	if observed[0].PromptSessionID == nil || *observed[0].PromptSessionID != reviewSessionID {
		t.Fatalf(
			"skipped-tail Session ID = %v, want existing Review Session %q",
			observed[0].PromptSessionID,
			reviewSessionID,
		)
	}
}

func TestManualMoveAssignmentPreparationRendersMissingSkippedTailSessionIDAsEmpty(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createPromptNodeReferenceWorkflow(t, ctx, store)
	saveWorkflowGraphFixture(t, ctx, store, workflowID, func(def workflow.Definition, req *WorkflowGraphSaveRequest) {
		audit := edgeByKey(t, def, "audit")
		workflowGraphSaveEdgeRecord(t, req.Edges, audit.ID).PromptTemplate = "Audit {{.SessionId}}."
	})
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	startTask(t, ctx, store, task.ID)
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "audit")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	var observed []CurrentNodeStartContext
	if _, err := applyManualMoveForStoreTestWithPreparation(
		t,
		ctx,
		store,
		prepared,
		nil,
		func(inputs []CurrentNodeStartContext) {
			observed = append([]CurrentNodeStartContext(nil), inputs...)
		},
	); err != nil {
		t.Fatalf("ApplyManualMoveWithTargetAssignments: %v", err)
	}
	if len(observed) != 1 {
		t.Fatalf("missing skipped-tail assignment contexts = %+v, want one target context", observed)
	}
	if observed[0].PromptSessionID != nil {
		t.Fatalf("missing skipped-tail Session ID = %v, want empty lookup", observed[0].PromptSessionID)
	}
}

func TestManualMoveRejectsWorkflowVersionChangeAfterAssignmentPreparation(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	origin := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	definition, record, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual plan"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	plan, err := store.PlanManualMove(ctx, prepared, nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions := plannedSessionsForStoreTest(t, ctx, store, plan.StartContexts())
	edit := NewWorkflowGraphSaveRequest(definition, record.Version)
	edit.Metadata = &WorkflowGraphSaveMetadata{Name: record.Name, Description: "Edited after move preparation"}
	result, err := store.SaveWorkflowGraph(ctx, edit)
	if err != nil || result.Version != record.Version+1 {
		t.Fatalf("advance Workflow Version: %d, %v", result.Version, err)
	}
	_, err = store.CommitManualMove(ctx, plan, sessions)
	if err == nil {
		t.Fatal("ApplyManualMoveWithTargetAssignments accepted changed Workflow Version")
	}
	currentNodes, listErr := store.ListCurrentNodes(ctx, task.ID)
	if listErr != nil {
		t.Fatalf("ListCurrentNodes: %v", listErr)
	}
	if len(currentNodes) != 1 || !currentNodes[0].Reference.Equal(origin.Reference) {
		t.Fatalf("Current Nodes after Workflow edit = %+v, want origin %v", currentNodes, origin.Reference)
	}
}

func TestManualMoveAssignmentWaitDoesNotBlockAnotherTaskInSameWorkflow(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	firstTask := createDefaultTask(t, ctx, store, binding.ProjectID)
	secondTask := createDefaultTask(t, ctx, store, binding.ProjectID)
	startTask(t, ctx, store, firstTask.ID)
	startTask(t, ctx, store, secondTask.ID)
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	prepare := func(taskID workflow.TaskID) ManualMovePreparation {
		prepared, prepareErr := store.PrepareManualMove(ctx, ManualMoveRequest{
			TaskID:       taskID,
			TargetNodeID: workflow.NodeIDOf(target),
			Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual plan"}},
		})
		if prepareErr != nil {
			t.Fatalf("PrepareManualMove %q: %v", taskID, prepareErr)
		}
		return prepared
	}
	firstPrepared := prepare(firstTask.ID)
	secondPrepared := prepare(secondTask.ID)
	firstWaiting := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseFirst) })
	})
	firstDone := make(chan error, 1)
	go func() {
		_, moveErr := applyManualMoveForStoreTestWithPreparation(
			t,
			ctx,
			store,
			firstPrepared,
			nil,
			func(_ []CurrentNodeStartContext) {
				close(firstWaiting)
				<-releaseFirst
			},
		)
		firstDone <- moveErr
	}()
	select {
	case <-firstWaiting:
	case <-time.After(time.Second):
		t.Fatal("first Manual Move did not reach assignment wait")
	}
	secondDone := make(chan error, 1)
	go func() {
		_, moveErr := applyManualMoveForStoreTest(
			t,
			ctx,
			store,
			secondPrepared,
			nil,
		)
		secondDone <- moveErr
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second Manual Move: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second Task Manual Move blocked on first Task assignment wait")
	}
	releaseOnce.Do(func() { close(releaseFirst) })
	if err := <-firstDone; err != nil {
		t.Fatalf("first Manual Move: %v", err)
	}
}

func createManualMoveAssignmentSession(
	t *testing.T,
	ctx context.Context,
	store *Store,
	binding metadata.Binding,
) runtimeids.SessionID {
	t.Helper()
	sessionID, err := runtimeids.ParseSessionID(createTestSession(t, ctx, store, binding, config.App{
		PersistenceRoot: store.metadata.PersistenceRoot(),
		WorkspaceRoot:   binding.CanonicalRoot,
	}))
	if err != nil {
		t.Fatalf("parse test Session ID: %v", err)
	}
	return sessionID
}

func TestApplyManualMoveRejectsScriptDestinationWithAgentFanoutWithoutAssignmentPreparation(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createMixedExecutableFanoutWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	startTask(t, ctx, store, task.ID)
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	script := nodeByKey(t, definition, "script")
	transition := workflow.TransitionID("split")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:        task.ID,
		TargetNodeID:  workflow.NodeIDOf(script),
		TransitionKey: &transition,
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	plan, err := store.PlanManualMove(ctx, prepared, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitManualMove(ctx, plan, nil); err == nil {
		t.Fatal("ApplyManualMove allowed mixed executable fan-out without assignment preparation")
	}
	var observed []CurrentNodeStartContext
	moved, err := applyManualMoveForStoreTestWithPreparation(
		t,
		ctx,
		store,
		prepared,
		nil,
		func(inputs []CurrentNodeStartContext) {
			observed = append([]CurrentNodeStartContext(nil), inputs...)
		},
	)
	if err != nil {
		t.Fatalf("ApplyManualMoveWithTargetAssignments: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied || len(moved.Mutation.Created) != 2 {
		t.Fatalf("mixed fan-out Manual Move = %+v, want two applied targets", moved)
	}
	var agentContexts int
	var scriptContexts int
	for _, input := range observed {
		switch input.Node.Kind {
		case workflow.NodeKindAgent:
			agentContexts++
		case workflow.NodeKindScript:
			scriptContexts++
		}
	}
	if agentContexts != 1 || scriptContexts != 1 {
		t.Fatalf("mixed fan-out assignment contexts = Agent %d Script %d, want one each", agentContexts, scriptContexts)
	}
}

func TestManualMoveReopensCompletedTaskWithReplacementTarget(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	createLinkedValidWorkflow(t, ctx, store, binding.ProjectID)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	attachManagedWorktree(t, ctx, store, binding.WorkspaceID, task.ID, t.TempDir())
	started, err := seedStartedTask(t, ctx, store, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	source := started.Mutation.Created[0]
	if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source: source.Reference, TransitionID: "done",
	}); err != nil {
		t.Fatal(err)
	}
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: source.Reference.NodeID})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil || moved.Outcome != ManualMoveResultOutcomeApplied {
		t.Fatalf("completed replacement Move = %+v: %v", moved, err)
	}
}

func TestManualMoveForwardExecutableAgentReplacesSerialCurrentNode(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	edge := edgeByKey(t, definition, "next")

	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Commentary:   "  manual note  ",
		Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual plan"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	if !prepared.RequiresExecutionTarget() {
		t.Fatal("forward executable move did not require execution-target selection")
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied {
		t.Fatalf("manual move outcome = %q, want applied", moved.Outcome)
	}
	if len(moved.Mutation.Removed) != 1 || !moved.Mutation.Removed[0].Equal(source.Reference) {
		t.Fatalf("manual move removed = %+v, want source current node", moved.Mutation.Removed)
	}
	if len(moved.Mutation.Created) != 1 ||
		moved.Mutation.Created[0].Reference.NodeID != workflow.NodeIDOf(target) ||
		moved.Mutation.Created[0].EnteredByEdgeID == nil ||
		*moved.Mutation.Created[0].EnteredByEdgeID != edge.ID ||
		moved.Mutation.Created[0].Scheduling == nil ||
		moved.Mutation.Created[0].Scheduling.State != workflow.CurrentNodeSchedulingAdmitted ||
		moved.Mutation.Created[0].CurrentInputValues["prior_summary"] != "manual plan" ||
		moved.Mutation.Created[0].CurrentInputValues[workflow.RuntimePromptParameterCommentary] != "manual note" {
		t.Fatalf("manual move created = %+v, want admitted materialized target", moved.Mutation.Created)
	}
	currentNodes, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes: %v", err)
	}
	if len(currentNodes) != 1 || !currentNodes[0].Reference.Equal(moved.Mutation.Created[0].Reference) {
		t.Fatalf("current nodes after manual move = %+v, want target only", currentNodes)
	}
	targetContext, err := store.GetTaskExecutionTargetContext(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.ExecutionTarget == nil || targetContext.Task.ExecutionTarget.Mode != workflowcontract.ExecutionTargetModeNone {
		t.Fatalf("execution target after manual move = %+v, want locked none target", targetContext.Task.ExecutionTarget)
	}
}

func TestManualMoveRepairsCurrentNodeWhoseEnteringEdgeWasRetargetedToRequestedTarget(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	gateNodeID := testNodeID("node-manual-move-repair-gate-" + workflowID.String())
	gateGroupID := testTransitionGroupID("group-manual-move-repair-gate-" + workflowID.String())
	continueGroupID := testTransitionGroupID("group-manual-move-repair-continue-" + workflowID.String())
	saveWorkflowGraphFixture(t, ctx, store, workflowID, func(definition workflow.Definition, request *WorkflowGraphSaveRequest) {
		plan := nodeByKey(t, definition, "plan")
		implementation := nodeByKey(t, definition, "implement")
		request.Nodes = append(request.Nodes, NodeRecord{
			ID:           gateNodeID,
			WorkflowID:   workflowID,
			Key:          "repair_gate",
			Kind:         workflow.NodeKindAgent,
			DisplayName:  "Repair Gate",
			SubagentRole: "coder",
		})
		request.TransitionGroups = append(request.TransitionGroups,
			workflow.TransitionGroup{
				ID:           gateGroupID,
				WorkflowID:   workflowID,
				SourceNodeID: workflow.NodeIDOf(plan),
				TransitionID: "gate",
				DisplayName:  "Gate",
			},
			workflow.TransitionGroup{
				ID:           continueGroupID,
				WorkflowID:   workflowID,
				SourceNodeID: gateNodeID,
				TransitionID: "continue",
				DisplayName:  "Continue",
			},
		)
		request.Edges = append(request.Edges,
			workflow.Edge{
				ID:                testEdgeID("edge-manual-move-repair-gate-" + workflowID.String()),
				WorkflowID:        workflowID,
				TransitionGroupID: gateGroupID,
				Key:               "gate",
				TargetNodeID:      gateNodeID,
				ContextMode:       workflow.ContextModeNewSession,
				PromptTemplate:    "Check the plan.",
				AssigneeSelection: workflow.AssigneeSelectionConfigured,
				ThinkingSelection: workflow.ThinkingSelectionConfigured,
			},
			workflow.Edge{
				ID:                testEdgeID("edge-manual-move-repair-continue-" + workflowID.String()),
				WorkflowID:        workflowID,
				TransitionGroupID: continueGroupID,
				Key:               "continue",
				TargetNodeID:      workflow.NodeIDOf(implementation),
				ContextMode:       workflow.ContextModeNewSession,
				PromptTemplate:    "Implement the checked plan.",
				AssigneeSelection: workflow.AssigneeSelectionConfigured,
				ThinkingSelection: workflow.ThinkingSelectionConfigured,
			},
		)
	})
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)

	plan := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	implementationResult, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       plan.Reference,
		TransitionID: "next",
		OutputValues: map[string]string{"prior_summary": "approved plan"},
	})
	if err != nil {
		t.Fatalf("CompleteCurrentNode: %v", err)
	}
	implementation := implementationResult.Mutation.Created[0]
	if implementation.EnteredByEdgeID == nil {
		t.Fatal("implementation Current Node has no entering Edge")
	}
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	gate := nodeByKey(t, definition, "repair_gate")
	if _, err := store.db.ExecContext(ctx, `
UPDATE workflow_edges
SET target_node_id = ?
WHERE id = ?`,
		testGraphEntityIDBlob(t, string(workflow.NodeIDOf(gate))),
		testGraphEntityIDBlob(t, string(*implementation.EnteredByEdgeID)),
	); err != nil {
		t.Fatalf("retarget entering Edge: %v", err)
	}

	if _, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: plan.Reference.NodeID,
	}); err == nil {
		t.Fatal("manual move to unrelated target accepted retargeted entering Edge")
	}

	transition := workflow.TransitionID("next")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:        task.ID,
		TargetNodeID:  workflow.NodeIDOf(gate),
		TransitionKey: &transition,
		Values: map[workflow.ModelKey]map[string]string{
			"plan": {"prior_summary": "approved plan"},
		},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove to retargeted entering Edge target: %v", err)
	}
	moved, err := applyManualMoveForStoreTest(
		t,
		ctx,
		store,
		prepared,
		nil,
	)
	if err != nil {
		t.Fatalf("ApplyManualMove to retargeted entering Edge target: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied ||
		len(moved.Mutation.Created) != 1 ||
		moved.Mutation.Created[0].Reference.NodeID != workflow.NodeIDOf(gate) ||
		moved.Mutation.Created[0].EnteredByEdgeID == nil ||
		*moved.Mutation.Created[0].EnteredByEdgeID != *implementation.EnteredByEdgeID {
		t.Fatalf("manual move repair = %+v, want exact retargeted entering Edge destination", moved)
	}
}

func TestPrepareManualMoveValidatesExecutableCompletionShapeWithoutMutation(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	started := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	_ = started
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	before, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes before rejected move: %v", err)
	}
	_, err = store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Values: map[workflow.ModelKey]map[string]string{
			"plan": {"unknown": "value"},
		},
	})
	if !errors.Is(err, ErrManualMoveValuesInvalid) {
		t.Fatalf("PrepareManualMove error = %T %v, want ErrManualMoveValuesInvalid", err, err)
	}
	currentNodes, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes: %v", err)
	}
	if len(currentNodes) != len(before) {
		t.Fatalf("current nodes after rejected move = %+v, before = %+v", currentNodes, before)
	}
	for index := range before {
		if !currentNodes[index].Reference.Equal(before[index].Reference) {
			t.Fatalf("current nodes after rejected move = %+v, before = %+v", currentNodes, before)
		}
	}
}

func TestManualMoveForwardExecutableReplacesApprovalWithoutStartingTarget(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	requireApprovalOnWorkflowEdge(t, ctx, store, workflowID, "next")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	completed, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       source.Reference,
		TransitionID: "next",
		OutputValues: map[string]string{"prior_summary": "automatic proposal"},
	})
	if err != nil {
		t.Fatalf("CompleteCurrentNode: %v", err)
	}
	if completed.PendingApproval == nil {
		t.Fatal("CompleteCurrentNode returned no pending Approval")
	}
	supersededApprovalID := completed.PendingApproval.ID
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")

	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Commentary:   "  Manual proposal is ready.  ",
		Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual proposal"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied {
		t.Fatalf("manual move outcome = %q, want applied", moved.Outcome)
	}
	if len(moved.TaskAttentionResolution.Approvals) != 1 ||
		moved.TaskAttentionResolution.Approvals[0].ApprovalID != supersededApprovalID {
		t.Fatalf("manual move attention resolution = %+v, want superseded Approval", moved.TaskAttentionResolution)
	}
	if len(moved.Mutation.Removed) != 1 || !moved.Mutation.Removed[0].Equal(source.Reference) ||
		len(moved.Mutation.Created) != 1 ||
		moved.Mutation.Created[0].Reference.NodeID != workflow.NodeIDOf(target) ||
		moved.Mutation.Created[0].CurrentInputValues["prior_summary"] != "manual proposal" ||
		moved.Mutation.Created[0].CurrentInputValues[workflow.RuntimePromptParameterCommentary] != "Manual proposal is ready." {
		t.Fatalf("manual move mutation = %+v, want immediate approved replacement", moved.Mutation)
	}
	currentNodes, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes before Approval: %v", err)
	}
	if len(currentNodes) != 1 || !currentNodes[0].Reference.Equal(moved.Mutation.Created[0].Reference) {
		t.Fatalf("current nodes after manual Approval = %+v, want target only", currentNodes)
	}
	approvals, err := store.ListPendingApprovals(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingApprovals: %v", err)
	}
	if len(approvals) != 0 {
		t.Fatalf("pending Approvals = %+v, want none after manual Approval", approvals)
	}
	targetContext, err := store.GetTaskExecutionTargetContext(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.ExecutionTarget == nil || targetContext.Task.ExecutionTarget.Mode != workflowcontract.ExecutionTargetModeNone {
		t.Fatalf("execution target after manual move = %+v, want locked none target", targetContext.Task.ExecutionTarget)
	}

}

func TestManualMoveForwardExecutableScriptValidatesAndMaterializesTarget(t *testing.T) {
	fixture := newScriptExecutionFixture(t, "scripts/complete", []byte("#!/bin/sh\nprintf '{}'\n"))
	definition, _, err := fixture.store.GetDefinition(fixture.ctx, fixture.workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	start := nodeByKind(t, definition, workflow.NodeKindStart)
	source, err := workflow.NewCurrentNodeReference(fixture.task.ID, workflow.NodeIDOf(start), nil)
	if err != nil {
		t.Fatalf("NewCurrentNodeReference: %v", err)
	}

	prepared, err := fixture.store.PrepareManualMove(fixture.ctx, ManualMoveRequest{
		TaskID:       fixture.task.ID,
		TargetNodeID: fixture.scriptID,
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	if !prepared.RequiresExecutionTarget() {
		t.Fatal("script move did not require an execution target")
	}
	moved, err := applyManualMoveForStoreTest(t, fixture.ctx, fixture.store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied ||
		len(moved.Mutation.Removed) != 1 || !moved.Mutation.Removed[0].Equal(source) ||
		len(moved.Mutation.Created) != 1 ||
		moved.Mutation.Created[0].Reference.NodeID != fixture.scriptID ||
		moved.Mutation.Created[0].Scheduling == nil ||
		moved.Mutation.Created[0].Scheduling.State != workflow.CurrentNodeSchedulingAdmitted {
		t.Fatalf("script move mutation = %+v, want admitted script target", moved)
	}
}

func TestManualMoveExecutableRejectsMissingBackwardAndParallelPaths(t *testing.T) {
	t.Run("missing direct edge", func(t *testing.T) {
		ctx, store, binding := newTestStoreContext(t)
		workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
		linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
		task := createDefaultTask(t, ctx, store, binding.ProjectID)
		definition, _, err := store.GetDefinition(ctx, workflowID)
		if err != nil {
			t.Fatalf("GetDefinition: %v", err)
		}
		target := nodeByKey(t, definition, "implement")

		preview, err := store.PreviewManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(target)})
		if err != nil || preview.Outcome != ManualMovePreviewOutcomeTransition {
			t.Fatalf("missing-edge manual move preview = %+v, error = %v, want transition choice", preview, err)
		}
	})

	t.Run("backward executable target", func(t *testing.T) {
		ctx, store, binding := newTestStoreContext(t)
		workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
		linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
		task := createDefaultTask(t, ctx, store, binding.ProjectID)
		source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
		if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
			Source:       source.Reference,
			TransitionID: "next",
			OutputValues: map[string]string{"prior_summary": "plan"},
		}); err != nil {
			t.Fatalf("CompleteCurrentNode: %v", err)
		}
		definition, _, err := store.GetDefinition(ctx, workflowID)
		if err != nil {
			t.Fatalf("GetDefinition: %v", err)
		}
		target := nodeByKey(t, definition, "plan")

		preview, err := store.PreviewManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(target)})
		if err != nil || preview.Outcome != ManualMovePreviewOutcomeTransition {
			t.Fatalf("backward manual move preview = %+v, error = %v, want transition choice", preview, err)
		}
	})

	t.Run("parallel current nodes", func(t *testing.T) {
		ctx, store, binding := newTestStoreContext(t)
		workflowID := createFanoutJoinWorkflow(t, ctx, store)
		linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
		task := createDefaultTask(t, ctx, store, binding.ProjectID)
		source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
		if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
			Source:       source.Reference,
			TransitionID: "split",
			OutputValues: map[string]string{"summary": "plan"},
		}); err != nil {
			t.Fatalf("CompleteCurrentNode split: %v", err)
		}
		definition, _, err := store.GetDefinition(ctx, workflowID)
		if err != nil {
			t.Fatalf("GetDefinition: %v", err)
		}
		target := nodeByKey(t, definition, "impl_a")

		preview, err := store.PreviewManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(target)})
		if err != nil || preview.Outcome != ManualMovePreviewOutcomeNoOp {
			t.Fatalf("parallel manual move preview = %+v, error = %v, want same-current no-op", preview, err)
		}
	})
}

func TestManualMoveToNonExecutableSupersedesPendingApproval(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	requireApprovalOnWorkflowEdge(t, ctx, store, workflowID, "next")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       source.Reference,
		TransitionID: "next",
		OutputValues: map[string]string{"prior_summary": "plan"},
	}); err != nil {
		t.Fatalf("CompleteCurrentNode: %v", err)
	}
	approvals, err := store.ListPendingApprovals(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingApprovals before move: %v", err)
	}
	if len(approvals) != 1 {
		t.Fatalf("pending approvals before move = %+v, want one", approvals)
	}
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	start := nodeByKind(t, definition, workflow.NodeKindStart)

	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{TaskID: task.ID, TargetNodeID: workflow.NodeIDOf(start)})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied ||
		len(moved.Mutation.Created) != 1 || moved.Mutation.Created[0].Reference.NodeID != workflow.NodeIDOf(start) {
		t.Fatalf("manual move target = %+v, want start current node", moved.Mutation.Created)
	}
	approvals, err = store.ListPendingApprovals(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingApprovals after move: %v", err)
	}
	if len(approvals) != 0 {
		t.Fatalf("pending approvals after move = %+v, want none", approvals)
	}
}

func TestManualMoveFanoutTransitionReplacesTaskWithEveryBranch(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createFanoutJoinWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "impl_a")
	transition := workflow.TransitionID("split")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:        task.ID,
		TargetNodeID:  workflow.NodeIDOf(target),
		TransitionKey: &transition,
		Values:        map[workflow.ModelKey]map[string]string{"plan": {"summary": "manual plan"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied ||
		len(moved.Mutation.Removed) != 1 ||
		!moved.Mutation.Removed[0].Equal(source.Reference) ||
		len(moved.Mutation.Created) != 2 {
		t.Fatalf("fan-out manual move = %+v, want task-wide branch replacement", moved)
	}
	branches := make(map[workflow.TransitionBranchKey]bool)
	for _, currentNode := range moved.Mutation.Created {
		branch, ok := currentNode.Reference.TransitionBranchKey()
		if !ok {
			t.Fatalf("created fan-out node = %+v, want branch scope", currentNode)
		}
		branches[branch] = true
	}
	if !branches["split_a"] || !branches["split_b"] {
		t.Fatalf("created branches = %+v, want split_a and split_b", branches)
	}
}

func TestManualMoveFromPartiallyArrivedFanoutReplacesTheWholeTaskGroup(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createFanoutJoinWorkflow(t, ctx, store)
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	plan := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	split, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       plan.Reference,
		TransitionID: "split",
		OutputValues: map[string]string{"summary": "plan"},
	})
	if err != nil {
		t.Fatalf("CompleteCurrentNode split: %v", err)
	}
	branches := make(map[workflow.TransitionBranchKey]workflow.CurrentNode)
	for _, currentNode := range split.Mutation.Created {
		branch, ok := currentNode.Reference.TransitionBranchKey()
		if !ok {
			t.Fatalf("split current node = %+v, want branch scope", currentNode)
		}
		branches[branch] = currentNode
	}
	if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       branches["split_a"].Reference,
		TransitionID: "join_a",
		OutputValues: map[string]string{"joined": "branch A"},
	}); err != nil {
		t.Fatalf("CompleteCurrentNode partial join: %v", err)
	}
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "synth")
	transition := workflow.TransitionID("synthesize")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:        task.ID,
		TargetNodeID:  workflow.NodeIDOf(target),
		TransitionKey: &transition,
		Values:        map[workflow.ModelKey]map[string]string{"impl_a": {"joined": "manual branch A"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeApplied || len(moved.Mutation.Created) != 1 ||
		moved.Mutation.Created[0].Reference.NodeID != workflow.NodeIDOf(target) {
		t.Fatalf("manual move from fan-out = %+v, want one post-Join target", moved)
	}
	currentNodes, err := store.ListCurrentNodes(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes: %v", err)
	}
	if len(currentNodes) != 1 || !currentNodes[0].Reference.Equal(moved.Mutation.Created[0].Reference) {
		t.Fatalf("current nodes = %+v, want only post-Join target", currentNodes)
	}
}

func TestManualMoveFinalRevalidationReturnsNoOpWithoutExecutionTargetMutation(t *testing.T) {
	ctx, store, binding := newTestStoreContext(t)
	workflowID := createChainedContextModeWorkflow(t, ctx, store, workflow.ContextModeNewSession, "coder")
	linkWorkflow(t, ctx, store, binding.ProjectID, workflowID, true)
	task := createDefaultTask(t, ctx, store, binding.ProjectID)
	source := startTask(t, ctx, store, task.ID).Mutation.Created[0]
	definition, _, err := store.GetDefinition(ctx, workflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	target := nodeByKey(t, definition, "implement")
	prepared, err := store.PrepareManualMove(ctx, ManualMoveRequest{
		TaskID:       task.ID,
		TargetNodeID: workflow.NodeIDOf(target),
		Values:       map[workflow.ModelKey]map[string]string{"plan": {"prior_summary": "manual plan"}},
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	if _, err := completeCurrentNode(t, store, ctx, CurrentNodeCompletionRequest{
		Source:       source.Reference,
		TransitionID: "next",
		OutputValues: map[string]string{"prior_summary": "automatic plan"},
	}); err != nil {
		t.Fatalf("CompleteCurrentNode before final apply: %v", err)
	}
	moved, err := applyManualMoveForStoreTest(t, ctx, store, prepared, nil)
	if err != nil {
		t.Fatalf("ApplyManualMove: %v", err)
	}
	if moved.Outcome != ManualMoveResultOutcomeNoOp || len(moved.CurrentNodes) != 1 ||
		moved.CurrentNodes[0].Reference.NodeID != workflow.NodeIDOf(target) {
		t.Fatalf("final revalidation result = %+v, want authoritative no-op", moved)
	}
	targetContext, err := store.GetTaskExecutionTargetContext(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTaskExecutionTargetContext: %v", err)
	}
	if targetContext.Task.ExecutionTarget == nil || targetContext.Task.ExecutionTarget.Mode != workflowcontract.ExecutionTargetModeNone {
		t.Fatalf("execution target after final no-op = %+v, want unchanged", targetContext.Task.ExecutionTarget)
	}
}
