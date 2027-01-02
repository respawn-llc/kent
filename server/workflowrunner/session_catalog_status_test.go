package workflowrunner

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/workflowfixture"
	"core/server/llm"
	"core/server/operation"
	"core/server/projectview"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	"core/shared/config"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/toolspec"
)

func requireCatalogWorkflowTerminal(t *testing.T, f *currentNodeRunnerFixture, workflowID runtimeids.WorkflowID, taskID runtimeids.TaskID) {
	t.Helper()
	definition, _, err := f.store.GetDefinition(t.Context(), workflowID)
	if err != nil {
		t.Fatal(err)
	}
	terminalID := currentNodeKindID(t, definition, workflow.NodeKindTerminal)
	nodes, err := f.store.ListCurrentNodes(t.Context(), taskID)
	if err != nil || len(nodes) != 1 || nodes[0].Reference.NodeID != terminalID {
		t.Fatalf("target did not complete to terminal node: %v, %v", nodes, err)
	}
}

func requireWorkflowCatalogStatus(t *testing.T, f *currentNodeRunnerFixture, id string, want projectpb.SessionStatus) {
	t.Helper()
	owner := operation.NewOperationOwner()
	t.Cleanup(func() { _ = owner.Close() })
	catalog, err := projectview.NewMetadataService(f.metadata, owner)
	if err != nil {
		t.Fatal(err)
	}
	page, err := catalog.WithRuntimeAuthority(f.authority).WithSessionCatalogRuntime(f.runtimes).ListSessionPage(t.Context(), &projectpb.SessionPageRequest{
		ProjectId: f.projectID,
		Category:  projectpb.SessionCategory_SESSION_CATEGORY_SUBAGENT,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Sessions {
		if row.SessionId == id {
			if row.Status != want {
				t.Errorf("Session Catalog %s status = %s, want %s", id, row.Status, want)
			}
			return
		}
	}
	t.Fatalf("Session %s absent from project Session Catalog", id)
}

func TestWorkflowSessionCatalogCompactionDuringContinuation(t *testing.T) {
	for _, mode := range []string{"direct", "lazy", "post-completion"} {
		for _, outcome := range []string{"success", "failure", "interrupt"} {
			t.Run(mode+"/"+outcome, func(t *testing.T) {
				testWorkflowCatalogCompaction(t, mode, outcome)
			})
		}
	}
}

func TestWorkflowSessionCatalogBranchCloneCompactionFailure(t *testing.T) {
	client := &heldLazyCompactionClient{
		compactingScriptedClient: NewCompactingScriptedClient(llm.ProviderCapabilities{
			ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true,
			SupportsPromptCacheKey: true,
		}, nil,
			ScriptedFinalAnswer(`{"transition":"split","commentary":"source done"}`),
			ScriptedFinalAnswer(`{"commentary":"other branch done"}`),
		),
		started: make(chan context.Context, 1),
		release: make(chan struct{}),
	}
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	release := sync.OnceFunc(func() { close(client.release) })
	t.Cleanup(release)
	f.cfg.Settings.CompactionMode = config.CompactionModeNone
	f.changeConfig(t, f.cfg)
	workflowID, branches := createCurrentNodeFanoutWorkflow(t, f.store, true, workflow.ContextModeCompactAndContinueSession)
	// Only one branch needs compaction, so the held provider request is
	// unambiguously attributable to that branch's Exact Execution Scope.
	workflowfixture.SaveStoreGraph(t, t.Context(), f.store, workflowID, func(_ workflow.Definition, request *workflowstore.WorkflowGraphSaveRequest) {
		for index := range request.Edges {
			if request.Edges[index].TargetNodeID == branches["branch_b"] {
				request.Edges[index].ContextMode = workflow.ContextModeNewSession
			}
		}
	})
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	source := lazyCompactionSourceMeta(t, f, approval.Source)
	sourceID, err := runtimeids.ParseSessionID(source.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	requireWorkflowCatalogStatus(t, f, sourceID.String(), projectpb.SessionStatus_SESSION_STATUS_IDLE)
	if len(client.CompactionCalls()) != 0 {
		t.Fatal("source was already compacted before branch clone")
	}
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)

	applied := make(chan error, 1)
	go func() {
		_, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID)
		applied <- err
	}()
	select {
	case <-client.started:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("branch clone compactor never reached provider")
	}
	var targetRef *workflow.CurrentNodeReference
	for _, branch := range approval.Branches {
		if branch.Target != nil && branch.Target.Reference.NodeID == branches["branch_a"] {
			targetRef = &branch.Target.Reference
			break
		}
	}
	if targetRef == nil {
		t.Fatal("Approval does not include the compaction branch")
	}
	execution, live := f.authority.ExecutionByCurrentNode(f.projectID, workflowID, *targetRef)
	if !live {
		t.Fatal("held branch has no Exact Execution Scope")
	}
	resource, present := execution.Scope().Resource()
	if !present {
		t.Fatal("held branch has no Session resource")
	}
	targetID := resource.SessionID()
	if targetID == sourceID {
		t.Fatal("fan-out branch did not receive its own Session identity")
	}
	clone, err := f.metadata.ResolvePersistedSession(t.Context(), targetID.String())
	if err != nil || clone.Meta == nil || clone.Meta.PreviousSessionID == nil || *clone.Meta.PreviousSessionID != sourceID {
		t.Fatalf("branch clone lineage does not identify source %s: %v, %v", sourceID, clone.Meta, err)
	}
	requireWorkflowCatalogStatus(t, f, sourceID.String(), projectpb.SessionStatus_SESSION_STATUS_IDLE)
	requireWorkflowCatalogStatus(t, f, targetID.String(), projectpb.SessionStatus_SESSION_STATUS_COMPACTING)
	release()
	select {
	case err := <-applied:
		if err != nil && !errors.Is(err, ErrScriptedRuntime) {
			t.Fatalf("branch preparation: %v", err)
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("branch Approval did not finish after compaction failure")
	}
	f.waitForTaskQuiescence(t, task.ID)
	nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
	if err != nil || !slices.ContainsFunc(nodes, func(node workflow.CurrentNode) bool {
		return node.Reference.Equal(*targetRef) && node.Scheduling != nil && node.Scheduling.Interruption != nil
	}) {
		t.Fatalf("failed mandatory compaction did not interrupt branch: %v, %v", nodes, err)
	}
	if calls := client.CompactionCalls(); len(calls) != 1 {
		t.Fatalf("branch compaction provider calls = %d, want one", len(calls))
	}
	for _, request := range client.Requests() {
		if request.SessionID == nil || *request.SessionID == targetID.String() {
			t.Fatal("failed clone compaction unexpectedly started branch model work")
		}
	}
	requireWorkflowCatalogStatus(t, f, sourceID.String(), projectpb.SessionStatus_SESSION_STATUS_IDLE)
	requireWorkflowCatalogStatus(t, f, targetID.String(), projectpb.SessionStatus_SESSION_STATUS_ERROR)
}

func testWorkflowCatalogCompaction(t *testing.T, mode, outcome string) {
	t.Helper()
	caps := llm.ProviderCapabilities{
		ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true,
		SupportsPromptCacheKey: true,
	}
	var summaries []llm.CompactionResponse
	if outcome != "failure" {
		summaries = []llm.CompactionResponse{workflowPostCompletionCompactionResponse("summary")}
	}
	targetStarted, targetRelease := make(chan struct{}), make(chan struct{})
	target := ScriptedFinalAnswer(`{"commentary":"target done"}`)
	target.BeforeResponse = func(ctx context.Context) error {
		close(targetStarted)
		select {
		case <-targetRelease:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	sourceStep := func(transition string) ScriptedRuntimeStep {
		payload, err := json.Marshal(map[string]string{"transition": transition, "commentary": "done"})
		if err != nil {
			t.Fatal(err)
		}
		return ScriptedToolBatch("complete source", llm.ToolCall{
			ID: runtimeids.ToolCallID(transition), Name: string(toolspec.ToolCompleteNode), Input: payload,
		})
	}
	steps := []ScriptedRuntimeStep{sourceStep("next"), target}
	if mode != "direct" {
		steps = []ScriptedRuntimeStep{sourceStep("next_1"), sourceStep("next_2"), target}
	}
	client := &heldLazyCompactionClient{
		compactingScriptedClient: NewCompactingScriptedClient(caps, summaries, steps...),
		started:                  make(chan context.Context, 1),
		release:                  make(chan struct{}),
	}
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	var compactionOnce, targetOnce sync.Once
	releaseCompaction := func() { compactionOnce.Do(func() { close(client.release) }) }
	releaseTarget := func() { targetOnce.Do(func() { close(targetRelease) }) }
	t.Cleanup(releaseCompaction)
	t.Cleanup(releaseTarget)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	if mode == "lazy" {
		f.cfg.Settings.CompactionMode = config.CompactionModeNone
	}
	if mode == "post-completion" {
		threshold := 1
		f.cfg.Settings.Workflow.PreCompactionTokens = &threshold
	}
	f.changeConfig(t, f.cfg)
	first := currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "First."}
	second := currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Second."}
	last := currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review."}
	var workflowID runtimeids.WorkflowID
	switch mode {
	case "direct":
		workflowID = createCurrentNodeTwoStepWorkflow(t, f.store, "Direct continuation", workflow.ContextModeCompactAndContinueSession, first, last)
	case "lazy":
		workflowID = createCurrentNodeThreeStepWorkflow(t, f.store, "Lazy continuation", first, second, last)
	case "post-completion":
		// Approval holds the next turn; the already completed source is eligible
		// for threshold-driven precompaction, not mandatory CAC preparation.
		last.role = "coder"
		workflowID = createCurrentNodeThreeStepWorkflowWithTransition(t, f.store, "Workflow precompaction", first, second, last,
			currentNodeLinearTransition{
				id: "next_2", mode: workflow.ContextModeContinueSession, requiresApproval: true,
				contextSource: workflow.ContextSource{Kind: workflow.ContextSourceImmediateSource},
			})
	}
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	var approval workflow.PendingApproval
	var applied chan error
	if mode == "lazy" {
		approval = f.waitForPendingApproval(t, task.ID)
		f.waitForTaskQuiescence(t, task.ID)
		meta := lazyCompactionSourceMeta(t, f, approval.Source)
		requireWorkflowCatalogStatus(t, f, meta.SessionID, projectpb.SessionStatus_SESSION_STATUS_IDLE)
		if len(client.CompactionCalls()) != 0 {
			t.Fatal("source already compacted before lazy preparation")
		}
		f.cfg.Settings.CompactionMode = config.CompactionModeNative
		f.changeConfig(t, f.cfg)
		applied = make(chan error, 1)
		go func() {
			_, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID)
			applied <- err
		}()
	}
	var compactionContext context.Context
	select {
	case compactionContext = <-client.started:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("actual compaction did not reach provider")
	}
	requests := client.Requests()
	if len(requests) == 0 || requests[len(requests)-1].SessionID == nil {
		t.Fatal("completed source request has no Session identity")
	}
	compactingNode := source
	if mode == "lazy" {
		if len(approval.Branches) != 1 || approval.Branches[0].Target == nil {
			t.Fatal("lazy fixture did not select a single continuation branch")
		}
		compactingNode = approval.Branches[0].Target.Reference
	}
	if mode == "post-completion" {
		// Availability of this persisted Approval proves completion precedes the
		// held compactor. It is not an actionable prompt belonging to a Session.
		pending, err := f.store.ListPendingApprovals(t.Context(), task.ID)
		if err != nil || len(pending) != 1 {
			t.Fatalf("durable completion Approval = %v, %v", pending, err)
		}
		approval = pending[0]
		compactingNode = approval.Source
	}
	handle, live := f.authority.ExecutionByCurrentNode(f.projectID, workflowID, compactingNode)
	if !live {
		t.Fatal("held compactor has no exact live Workflow execution")
	}
	resource, present := handle.Scope().Resource()
	if !present {
		t.Fatal("held compactor's execution has no Session resource")
	}
	sessionID := resource.SessionID().String()
	if *requests[len(requests)-1].SessionID != sessionID {
		t.Fatal("linear fixture did not reuse the source Session at the compaction boundary")
	}
	if len(requests) == 2 {
		if requests[0].SessionID == nil || *requests[0].SessionID == sessionID {
			t.Fatal("three-step fixture did not create two distinct Sessions")
		}
		requireWorkflowCatalogStatus(t, f, *requests[0].SessionID, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	}
	requireWorkflowCatalogStatus(t, f, sessionID, projectpb.SessionStatus_SESSION_STATUS_COMPACTING)

	if outcome == "interrupt" {
		interrupted := make(chan error, 1)
		go func() {
			if mode == "post-completion" {
				id, err := runtimeids.ParseSessionID(sessionID)
				if err == nil {
					var stopped bool
					stopped, err = f.authority.InterruptSession(t.Context(), id)
					if err == nil && !stopped {
						err = errors.New("active post-completion compaction was not interrupted")
					}
				}
				interrupted <- err
				return
			}
			interrupted <- f.controller.Interrupt(t.Context(), workflowexecution.InterruptSelector{TaskID: task.ID})
		}()
		select {
		case <-compactionContext.Done():
		case <-time.After(currentNodeRunnerWait):
			t.Fatal("interrupt did not cancel compaction provider context")
		}
		releaseCompaction()
		select {
		case err := <-interrupted:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(currentNodeRunnerWait):
			t.Fatal("interrupt did not finish")
		}
	}
	releaseCompaction()
	if applied != nil {
		select {
		case err := <-applied:
			if outcome == "success" && err != nil ||
				outcome == "failure" && !errors.Is(err, ErrScriptedRuntime) ||
				outcome == "interrupt" && err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("lazy preparation outcome = %v, expected %s", err, outcome)
			}
		case <-time.After(currentNodeRunnerWait):
			t.Fatal("lazy Approval application did not finish")
		}
	}
	if mode == "post-completion" {
		f.waitForTaskQuiescence(t, task.ID)
		requireWorkflowCatalogStatus(t, f, sessionID, projectpb.SessionStatus_SESSION_STATUS_IDLE)
		if _, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID); err != nil {
			t.Fatalf("completed source Approval no longer usable: %v", err)
		}
	}
	if outcome == "success" || mode == "post-completion" {
		select {
		case <-targetStarted:
		case <-time.After(currentNodeRunnerWait):
			t.Fatal("target turn did not actually start")
		}
		targetRequests := client.Requests()
		if len(targetRequests) != len(requests)+1 {
			t.Fatalf("unexpected target request count: %d, source count: %d", len(targetRequests), len(requests))
		}
		targetRequest := targetRequests[len(targetRequests)-1]
		if targetRequest.SessionID == nil || *targetRequest.SessionID != sessionID {
			t.Fatalf("target did not continue actual compacted Session %s", sessionID)
		}
		if outcome == "success" {
			if !slices.ContainsFunc(targetRequest.Items, func(item llm.ResponseItem) bool {
				return item.Type == llm.ResponseItemTypeCompaction
			}) {
				t.Fatal("successful summary is absent from target request")
			}
			if calls := client.CompactionCalls(); len(calls) != 1 {
				t.Fatalf("successful continuation made %d compaction requests, want one", len(calls))
			}
		}
		requireWorkflowCatalogStatus(t, f, *targetRequest.SessionID, projectpb.SessionStatus_SESSION_STATUS_WORKING)
		releaseTarget()
		f.waitForTaskQuiescence(t, task.ID)
		requireCatalogWorkflowTerminal(t, f, workflowID, task.ID)
		requireWorkflowCatalogStatus(t, f, sessionID, projectpb.SessionStatus_SESSION_STATUS_IDLE)
		return
	}
	f.waitForTaskQuiescence(t, task.ID)
	select {
	case <-targetStarted:
		t.Fatal("target started after failed or interrupted mandatory compaction")
	default:
	}
	nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
	if err != nil || len(nodes) != 1 || nodes[0].Scheduling == nil || nodes[0].Scheduling.Interruption == nil {
		t.Fatalf("mandatory preparation did not leave interrupted target: %v, %v", nodes, err)
	}
	want := projectpb.SessionStatus_SESSION_STATUS_ERROR
	if outcome == "interrupt" {
		want = projectpb.SessionStatus_SESSION_STATUS_STOPPED
	}
	requireWorkflowCatalogStatus(t, f, sessionID, want)
}
