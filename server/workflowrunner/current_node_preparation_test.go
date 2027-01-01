package workflowrunner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/server/launch"
	"core/server/llm"
	"core/server/runprompt"
	"core/server/runtimewire"
	"core/server/sessionlaunch"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/config"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/toolspec"
	"core/shared/workflowcontract"
)

func TestCompactAndContinuePreparesAnUnboundSessionWithOneAssignment(t *testing.T) {
	f, input := newMaterializedRoleSelectionStart(t)
	input.ContextMode = workflow.ContextModeCompactAndContinueSession
	input.EnteringEdge.ContextMode = workflow.ContextModeCompactAndContinueSession
	store, err := session.Create(filepath.Join(f.cfg.PersistenceRoot, "projects", input.Task.ProjectID, "sessions"),
		"sessions", f.workspace, "main", f.starter.storeOptions...)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatal(err)
	}
	id, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	input.CurrentNode.SessionID, input.SourceSessionID = &id, &id
	cfg := f.cfg
	cfg.Settings.Connections["other"] = cfg.Settings.Connections["test"]
	cfg.Settings.ConnectionOrder = []config.ConnectionID{"test", "other"}
	selection := config.ConnectionSelection{"test", "other"}
	cfg.Settings.Connection = &selection
	f.changeConfig(t, cfg)
	f.starter.connectionRotation = launch.NewConnectionRotation(testsetup.OpenStore(t, t.TempDir()), 0)
	before := len(f.runtimeRequests())
	if _, err := f.starter.PrepareCurrentNode(t.Context(), input, workflowruntime.TaskPromptDeliveryAssignment); err != nil {
		t.Fatal(err)
	}
	if len(f.runtimeRequests()) != before {
		t.Fatal("target constructed an executable provider client before compaction")
	}
	next, err := f.starter.connectionRotation.Prepare(t.Context(), cfg.Settings, true)
	if err != nil || next != "other" {
		t.Fatalf("next allocation = %s, %v, want other after selecting test", next, err)
	}
}

func TestCompactAndContinueChildSessionsAllocateFreshConnections(t *testing.T) {
	client := NewCompactingScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true},
		[]llm.CompactionResponse{
			workflowPostCompletionCompactionResponse("source"),
			workflowPostCompletionCompactionResponse("branch a"),
			workflowPostCompletionCompactionResponse("branch b"),
		},
		ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`),
		ScriptedFinalAnswer(`{"commentary":"branch a"}`),
		ScriptedFinalAnswer(`{"commentary":"branch b"}`),
	)
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.cfg.Settings.Connections["other"] = f.cfg.Settings.Connections["test"]
	f.cfg.Settings.ConnectionOrder = []config.ConnectionID{"other", "test"}
	selection := config.ConnectionSelection{"test", "other"}
	f.cfg.Settings.Connection = &selection
	f.changeConfig(t, f.cfg)
	workflowID, _ := createCurrentNodeFanoutWorkflow(t, f.store, true, workflow.ContextModeCompactAndContinueSession)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	if _, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID); err != nil {
		t.Fatal(err)
	}
	f.waitForModelRequests(t, 3)
	f.waitForTaskQuiescence(t, task.ID)
	requests := f.runtimeRequests()
	bindings := make(map[string]config.ConnectionID)
	for _, request := range requests {
		bindings[request.SessionID] = request.Connection.ID
	}
	if len(bindings) != 3 {
		t.Fatalf("Session bindings = %+v, want source and two fresh children", bindings)
	}
	source := requests[0]
	counts := make(map[config.ConnectionID]int)
	for id, connection := range bindings {
		if id != source.SessionID {
			counts[connection]++
		}
	}
	if counts["test"] != 1 || counts["other"] != 1 {
		t.Fatalf("child allocations = %+v, want one assignment per Connection", counts)
	}
	next, err := f.starter.connectionRotation.Prepare(t.Context(), f.cfg.Settings, true)
	if err != nil || next != "test" {
		t.Fatalf("next allocation = %s, %v, want test after one assignment per child", next, err)
	}
}

func TestRuntimeUsesBoundConnectionWhenPreparedMemberDisappears(t *testing.T) {
	f := newCurrentNodeRunnerFixture(t, ScriptedToolBatch("done", llm.ToolCall{
		ID: "finish", Name: string(toolspec.ToolCompleteNode), Input: json.RawMessage(`{"commentary":"done"}`),
	}))
	cfg := f.cfg
	cfg.Settings.Workflow.UseRequiredToolCalls = false
	other := cfg.Settings.Connections["test"]
	other.Capabilities = config.ProviderCapabilitiesOverride{ProviderID: "openai-compatible", SupportsResponsesAPI: false}
	cfg.Settings.Connections["other"] = other
	cfg.Settings.ConnectionOrder = []config.ConnectionID{"test", "other"}
	members := config.ConnectionSelection{"test", "other"}
	cfg.Settings.Connection = &members
	f.changeConfig(t, cfg)
	factory := f.starter.runtimeClientFactory
	superseded := NewScriptedClient(llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true})
	f.starter.runtimeClientFactory = func(ctx context.Context, request runtimewire.RuntimeClientRequest) (llm.Client, error) {
		client, err := factory(ctx, request)
		if err != nil {
			return nil, err
		}
		if request.Connection.ID == "test" {
			delete(cfg.Settings.Connections, "test")
			cfg.Settings.ConnectionOrder = []config.ConnectionID{"other"}
			f.changeConfig(t, cfg)
			return superseded, nil
		}
		return client, nil
	}
	task := f.createTask(t, createCurrentNodeAgentWorkflowWithCompletionMode(t, f.store, string(config.WorkflowCompletionModeAuto)))
	f.startTask(t, task)
	f.waitForTaskQuiescence(t, task.ID)
	requests := f.runtimeRequests()
	if len(requests) != 2 || requests[0].Connection.ID != "test" || requests[1].Connection.ID != "other" {
		var ids []config.ConnectionID
		for _, request := range requests {
			ids = append(ids, request.Connection.ID)
		}
		t.Errorf("client requests = %v, want [test other]", ids)
	}
	if got := f.onlyProjectSessionMeta(t).ConnectionID; got == nil || *got != "other" {
		t.Errorf("saved Connection = %v, want other", got)
	}
	if observed := len(superseded.Requests()); observed != 0 {
		t.Errorf("superseded client received %d model requests", observed)
	}
	if snapshot := f.onlyProjectSessionMeta(t).WorkflowSnapshot; snapshot == nil || snapshot.CompletionMode != workflowruntime.CompletionModeTool {
		t.Errorf("replacement completion snapshot = %+v, want tool", snapshot)
	}
	requireToolCompletionRequests(t, f.client.Requests())
	if len(f.client.Requests()) != 1 {
		nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
		for _, node := range nodes {
			if node.Scheduling != nil {
				t.Logf("Current Node interruption: %+v", node.Scheduling.Interruption)
			}
		}
		t.Fatalf("model requests = %d, want 1; list Current Nodes = %v", len(f.client.Requests()), err)
	}
}

func TestApprovalCloneStartupWaitsForSourcePostTurnCompaction(t *testing.T) {
	client := &heldLazyCompactionClient{
		compactingScriptedClient: NewCompactingScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true},
			[]llm.CompactionResponse{
				workflowPostCompletionCompactionResponse("source"),
				workflowPostCompletionCompactionResponse("branch a"),
				workflowPostCompletionCompactionResponse("branch b"),
			},
			ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`),
			ScriptedCancellation(), ScriptedCancellation(),
		),
		started: make(chan context.Context, 3),
		release: make(chan struct{}),
	}
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	release := sync.OnceFunc(func() { close(client.release) })
	t.Cleanup(release)
	workflowID, _ := createCurrentNodeFanoutWorkflow(t, f.store, true, workflow.ContextModeCompactAndContinueSession)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	select {
	case <-client.started:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("source did not enter post-turn compaction")
	}
	approval := f.waitForPendingApproval(t, task.ID)
	association, err := f.store.LatestTaskSessionForNode(t.Context(), approval.Source)
	if err != nil {
		t.Fatal(err)
	}
	steerCtx, cancelSteer := context.WithTimeout(t.Context(), currentNodeRunnerWait)
	defer cancelSteer()
	receipt, steerErr := runprompt.LiveSteer(steerCtx, runprompt.HeadlessBootstrap{
		Metadata: f.metadata, RuntimeAuthority: f.authority, PromptHistory: f.metadata,
		ResolveSessionLaunch: func(context.Context, string) (*sessionlaunch.Service, error) {
			return nil, errors.New("ordinary launch selected while the outgoing execution was still compacting")
		},
	}, &runtimepb.LiveSteerRequest{
		SessionId:   requestfixture.Selector(t, association.SessionID.String()),
		QueueItemId: runtimeids.NewQueueItemID().String(),
		Text:        "follow up after the completed Node",
	})
	if receipt != nil || !errors.Is(steerErr, serverapi.ErrWorkflowSteerScopeClosed) {
		t.Fatalf("steer during outgoing Workflow compaction = %v, %v", receipt, steerErr)
	}
	applied := make(chan error, 1)
	go func() {
		_, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID)
		applied <- err
	}()
	crossed := false
	select {
	case <-client.started:
		crossed = true
	case err := <-applied:
		release()
		t.Fatalf("Approval startup completed before the source barrier: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-applied:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Approval did not continue after the source barrier")
	}
	if crossed {
		t.Fatal("Approval cloned and compacted a target before source post-turn compaction finished")
	}
	f.waitForModelRequests(t, 3)
	f.waitForTaskQuiescence(t, task.ID)
	if calls := client.CompactionCalls(); len(calls) != 1 {
		t.Fatalf("clones did not reuse the source summary: compaction calls=%d", len(calls))
	}
}

func TestFanoutPreparationFailureLeavesSourceBeforeExplicitRetry(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSource := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSource)
	f := newCurrentNodeRunnerFixture(t,
		ScriptedRuntimeStep{
			BeforeResponse: func(ctx context.Context) error {
				close(entered)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			},
			Response: ScriptedFinalAnswer(`{"transition":"split","commentary":"source"}`).Response,
		},
		ScriptedFinalAnswer(`{"transition":"split","commentary":"retry"}`),
		ScriptedCancellation(), ScriptedCancellation(),
	)
	workflowID, _ := createCurrentNodeFanoutContinuationWorkflow(t, f.store, false)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	select {
	case <-entered:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("source did not reach provider execution")
	}
	f.mu.Lock()
	f.clientErr = errors.New("provider readiness failed before branch materialization")
	f.mu.Unlock()
	releaseSource()
	f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.Equal(source) &&
			nodes[0].Scheduling != nil && nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, task.ID)
	sourceBinding, err := f.store.LatestTaskSessionForNode(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if count, err := f.store.CountTaskSessions(t.Context(), task.ID); err != nil || count != 1 {
		t.Fatalf("preparation published branch Sessions: count=%d error=%v", count, err)
	}
	f.mu.Lock()
	f.clientErr = nil
	f.mu.Unlock()
	_, err = f.controller.ResumeTask(t.Context(), task.ID, nil)
	if err != nil {
		t.Fatalf("explicit Resume after readiness failure: %v", err)
	}
	seen := map[runtimeids.SessionID]bool{sourceBinding.SessionID: true}
	branches := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		if len(nodes) != 2 {
			return false
		}
		for _, node := range nodes {
			if node.SessionID == nil || node.Scheduling == nil || node.Scheduling.Interruption == nil {
				return false
			}
		}
		return true
	})
	for _, node := range branches {
		if node.SessionID == nil || seen[*node.SessionID] {
			t.Fatalf("fanout reused source or sibling Session: %+v", branches)
		}
		seen[*node.SessionID] = true
		if err := f.store.ValidateCurrentNodeSessionBinding(t.Context(), *node.SessionID, node.Reference); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("fanout bindings = %d; want source and two exact clones", len(seen))
	}
	f.waitForModelRequests(t, 4)
	f.waitForTaskQuiescence(t, task.ID)
}

func TestManualMoveShutdownSurfacesCancellationAfterDrain(t *testing.T) {
	requestStarted := make(chan struct{})
	requestStopping := make(chan struct{})
	releaseRequest := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseRequest) })
	f := newCurrentNodeRunnerFixture(t, ScriptedRuntimeStep{
		BeforeResponse: func(ctx context.Context) error {
			close(requestStarted)
			<-ctx.Done()
			close(requestStopping)
			<-releaseRequest
			return context.Cause(ctx)
		},
		Response: llm.Response{},
	})
	t.Cleanup(release)
	task := f.createTask(t, createCurrentNodeAgentWorkflow(t, f.store))
	f.startTask(t, task)
	select {
	case <-requestStarted:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("provider execution did not start")
	}
	definition, _, err := f.store.GetDefinition(t.Context(), task.WorkflowID)
	if err != nil {
		t.Fatalf("GetDefinition: %v", err)
	}
	var terminal workflow.NodeID
	for _, node := range definition.Nodes {
		if node.Kind() == workflow.NodeKindTerminal {
			terminal = workflow.NodeIDOf(node)
			break
		}
	}
	if terminal == "" {
		t.Fatal("Workflow has no Terminal Node")
	}
	prepared, err := f.store.PrepareManualMove(t.Context(), workflowstore.ManualMoveRequest{
		TaskID: task.ID, TargetNodeID: terminal,
	})
	if err != nil {
		t.Fatalf("PrepareManualMove: %v", err)
	}
	shutdownObserved := make(chan struct{})
	moveDone := make(chan error, 1)
	go func() {
		moveDone <- f.controller.RunTaskOperation(context.Background(), func(ctx context.Context) error {
			stop := context.AfterFunc(ctx, func() { close(shutdownObserved) })
			defer stop()
			_, err := f.controller.ManualMove(ctx, prepared, nil)
			return err
		})
	}()
	select {
	case <-requestStopping:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Manual Move did not stop the exact live execution")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- f.controller.Close() }()
	select {
	case <-shutdownObserved:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("shutdown did not reach the accepted operation")
	}
	release()
	select {
	case err := <-moveDone:
		if err == nil {
			t.Fatal("Manual Move succeeded after controller shutdown canceled the accepted operation")
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Manual Move and shutdown deadlocked while finalizing the exact execution")
	}
	currentNodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
	if err != nil {
		t.Fatalf("ListCurrentNodes after shutdown: %v", err)
	}
	if len(currentNodes) != 1 || currentNodes[0].Reference.NodeID == terminal {
		t.Fatalf("Current Nodes after shutdown = %+v, want interrupted source Node", currentNodes)
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("shutdown did not drain the accepted operation")
	}
}

func TestPreparationDoesNotPublishSessionBeforeCutover(t *testing.T) {
	f := newMemoryCurrentNodeRunnerFixture(t)
	ctx := context.Background()
	task := f.createTask(t, createCurrentNodeAgentWorkflow(t, f.store))
	plan, err := f.store.PlanTaskStart(ctx, task.ID, &workflowstore.ExecutionTargetCandidate{
		Snapshot: workflowstore.ExecutionTargetSnapshot{Mode: workflowcontract.ExecutionTargetModeNone, Provenance: workflowstore.ExecutionTargetProvenanceResolved},
		Root:     workflowstore.ExecutionRoot{SourceWorkspaceID: f.workspaceID, SourceWorkspaceRoot: f.workspace},
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := f.starter.PrepareCurrentNode(ctx, plan.StartContexts()[0], workflowruntime.TaskPromptDeliveryAssignment)
	if err != nil {
		t.Fatal(err)
	}
	id := prepared.Session.SessionID
	if _, err := f.metadata.ResolvePersistedSession(ctx, id.String()); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatalf("private Session lookup = %v; want absent", err)
	}
	dir := filepath.Join(f.cfg.PersistenceRoot, "projects", f.projectID, "sessions", id.String())
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private Session artifacts = %v; want absent", err)
	}
	nodes, err := f.store.ListCurrentNodes(ctx, task.ID)
	if err != nil || len(nodes) != 1 || nodes[0].Scheduling != nil {
		t.Fatalf("Task during preparation = %+v, %v; want Start", nodes, err)
	}
	started, err := f.store.CommitTaskStart(ctx, plan, []workflowstore.PlannedCurrentNodeSession{*prepared.Session})
	if err != nil {
		t.Fatal(err)
	}
	if len(started.Mutation.Created) != 1 || started.Mutation.Created[0].SessionID == nil || *started.Mutation.Created[0].SessionID != id {
		t.Fatalf("committed binding = %+v; want %s", started.Mutation.Created, id)
	}
	for range 2 {
		if _, err := prepared.Assignment(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if count := f.workflowAssignmentRecordCount(t, id); count != 1 {
		t.Fatalf("repeated startup assignments = %d; want one", count)
	}
	if requests := f.client.Requests(); len(requests) != 0 {
		t.Fatalf("provider requests before execution admission = %d; want none", len(requests))
	}
}
