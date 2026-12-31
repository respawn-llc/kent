package workflowrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"sync"
	"testing"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/server/launch"
	"core/server/llm"
	"core/server/runprompt"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowruntime"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/llmerrors"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestCompactAndContinuePreservesAccountDespiteChangedAssignmentOrder(t *testing.T) {
	a, err := modelstub.StartScriptedResponsesStub(modelstub.Script{Steps: []modelstub.ScriptStep{
		modelstub.FinalAnswer(`{"transition":"next","commentary":"done"}`),
		modelstub.FinalAnswer("Outgoing summary."),
		modelstub.FinalAnswer("Reviewed."),
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Stop() })
	b, err := modelstub.StartScriptedResponsesStub(modelstub.Script{Steps: []modelstub.ScriptStep{
		modelstub.FinalAnswer(`{"commentary":"done"}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Stop() })
	type observedRequest struct {
		Member config.ConnectionID
		Auth   string
		Model  string
	}
	observed := make(chan observedRequest, 8)
	proxy := func(member config.ConnectionID, destination string) *httptest.Server {
		target, err := url.Parse(destination)
		if err != nil {
			t.Fatal(err)
		}
		target.Path = ""
		upstream := httputil.NewSingleHostReverseProxy(target)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				http.Error(w, "read request", http.StatusBadRequest)
				return
			}
			var request struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
				http.Error(w, "decode request", http.StatusBadRequest)
				return
			}
			observed <- observedRequest{Member: member, Auth: r.Header.Get("Authorization"), Model: request.Model}
			r.Body = io.NopCloser(bytes.NewReader(body))
			upstream.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		return server
	}
	endpointA, endpointB := proxy("a", a.URL()), proxy("b", b.URL())
	f := newCurrentNodeRunnerFixtureWithLoadOptions(t, config.LoadOptions{})
	cfg := &f.cfg
	cfg.Settings.Model = "gpt-6-sol"
	cfg.Settings.CompactionMode = config.CompactionModeNone
	cfg.Settings.Workflow.CompletionMode = config.WorkflowCompletionModeAuto
	selection := config.ConnectionSelection{"b", "a"}
	cfg.Settings.Connection = &selection
	cfg.Settings.ConnectionOrder = []config.ConnectionID{"a", "b"}
	cfg.Settings.Connections = map[config.ConnectionID]config.ProviderConnection{}
	for _, member := range []struct {
		id        config.ConnectionID
		endpoint  string
		key       string
		responses bool
	}{
		{"a", endpointA.URL + "/v1", "KENT_TEST_ACCOUNT_A", false},
		{"b", endpointB.URL + "/v1", "KENT_TEST_ACCOUNT_B", true},
	} {
		t.Setenv(member.key, "credential-"+string(member.id))
		cfg.Settings.Connections[member.id] = config.ProviderConnection{
			Protocol: config.ConnectionResponses, Endpoint: textutil.Value(member.endpoint), EnvironmentVariable: textutil.Value(member.key),
			Capabilities: config.ProviderCapabilitiesOverride{ProviderID: "openai-compatible", SupportsResponsesAPI: member.responses},
		}
	}
	for _, roleName := range []string{"coder", "reviewer"} {
		role := cfg.Settings.Subagents[roleName]
		role.Settings.Model = "gpt-6-sol"
		cfg.Settings.Subagents[roleName] = role
	}
	f.changeConfig(t, *cfg)
	f.starter.runtimeClientFactory = nil
	workflowID := createCurrentNodeTwoStepWorkflowWithTransition(t, f.store, "Sticky Connection dispatch",
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete.", completionMode: string(config.WorkflowCompletionModeUnstructured)},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review.", completionMode: string(config.WorkflowCompletionModeUnstructured)},
		currentNodeLinearTransition{id: "next", mode: workflow.ContextModeCompactAndContinueSession, requiresApproval: true},
	)
	task := f.createTask(t, workflowID)
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	source := f.onlyProjectSessionMeta(t)
	for _, member := range []config.ConnectionID{"b", "a"} {
		selected, err := f.starter.connectionRotation.Prepare(t.Context(), cfg.Settings, true)
		if err != nil || selected != member {
			t.Fatalf("competing allocation = %s, %v, want %s", selected, err, member)
		}
	}
	cfg.Settings.CompactionMode = config.CompactionModeLocal
	f.changeConfig(t, *cfg)
	if _, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID); err != nil {
		t.Fatalf("apply compact-and-continue Approval: %v", err)
	}
	for index, want := range []config.ConnectionID{"a", "a", "a"} {
		select {
		case request := <-observed:
			if request.Member != want || request.Auth != "Bearer credential-"+string(want) || request.Model != "gpt-6-sol" {
				t.Fatalf("request %d = %+v; want member %s with its credential/model", index, request, want)
			}
		case <-time.After(currentNodeRunnerWait):
			nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
			for _, node := range nodes {
				if node.Scheduling != nil {
					t.Logf("scheduling=%+v interruption=%+v", *node.Scheduling, node.Scheduling.Interruption)
				}
			}
			t.Fatalf("request %d did not reach selected member %s; nodes=%+v error=%v", index, want, nodes, err)
		}
	}
	f.waitForTaskQuiescence(t, task.ID)
	meta := f.onlyProjectSessionMeta(t)
	if meta.SessionID != source.SessionID || meta.ConnectionID == nil || *meta.ConnectionID != "a" || meta.Locked == nil ||
		meta.WorkflowSnapshot == nil || meta.WorkflowSnapshot.CompletionMode != workflowruntime.CompletionModeUnstructuredOutput {
		t.Fatalf("continuation did not preserve Session account and its completion capabilities: %+v", meta)
	}
	selected, err := f.starter.connectionRotation.Prepare(t.Context(), cfg.Settings, true)
	if err != nil || selected != "b" {
		t.Fatalf("continuation changed assignment order: next allocation = %s, %v, want b", selected, err)
	}
}

func TestLazyCompactAndContinueUsesOutgoingConfiguration(t *testing.T) {
	client := newLazyCompactionClient([]llm.CompactionResponse{workflowPostCompletionCompactionResponse("lazy-source")})
	f, approval := prepareLazyCompactionApproval(t, client)
	if calls := client.CompactionCalls(); len(calls) != 0 {
		t.Fatalf("source was pre-compacted: %d calls", len(calls))
	}
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); err != nil {
		t.Fatalf("apply target Approval: %v", err)
	}
	requests := f.waitForModelRequests(t, 3)
	if requests[1].Model != "workflow-coder" || requests[1].ReasoningEffort != "low" {
		t.Fatalf("source configuration = %q/%q, want workflow-coder/low", requests[1].Model, requests[1].ReasoningEffort)
	}
	if requests[2].Model != "workflow-reviewer" || requests[2].ReasoningEffort != "high" {
		t.Errorf("target configuration = %q/%q, want workflow-reviewer/high", requests[2].Model, requests[2].ReasoningEffort)
	}
	compactions := client.CompactionCalls()
	if len(compactions) != 1 {
		t.Fatalf("lazy compactions = %d, want one", len(compactions))
	}
	if compactions[0].Model != requests[1].Model || compactions[0].ReasoningEffort != requests[1].ReasoningEffort {
		t.Errorf("compaction configuration = %q/%q, want outgoing %q/%q",
			compactions[0].Model, compactions[0].ReasoningEffort, requests[1].Model, requests[1].ReasoningEffort)
	}
	requireLazyCompactionPreservesRequestPrefix(t, requests[1], compactions[0])
	factoryRequests := f.runtimeRequests()
	var targetID *string
	for _, request := range factoryRequests {
		if request.ActiveSettings.Model == "workflow-reviewer" && request.Connection.ID == "coder" {
			targetID = &request.SessionID
		}
	}
	if targetID == nil {
		t.Fatal("lazy continuation did not use the target model with the saved connection")
	}
	record, err := f.metadata.ResolvePersistedSession(t.Context(), *targetID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.ConnectionID == nil || *record.Meta.ConnectionID != "coder" {
		t.Fatal("lazy continuation changed the saved binding")
	}
}

func TestCompactAndContinueAllocatesDeletedConnectionOnce(t *testing.T) {
	client := newLazyCompactionClient([]llm.CompactionResponse{workflowPostCompletionCompactionResponse("replacement")})
	f, approval := prepareLazyCompactionApproval(t, client)
	source := lazyCompactionSourceMeta(t, f, approval.Source)
	if retired, err := f.authority.RetireIdleRuntime(t.Context(), source.SessionID); err != nil || !retired {
		t.Fatalf("retire outgoing Runtime = %t, %v", retired, err)
	}
	cfg := f.cfg
	delete(cfg.Settings.Connections, "coder")
	cfg.Settings.Connections["a"] = cfg.Settings.Connections["reviewer"]
	cfg.Settings.Connections["b"] = cfg.Settings.Connections["reviewer"]
	cfg.Settings.ConnectionOrder = []config.ConnectionID{"a", "b", "reviewer", "test"}
	members := config.ConnectionSelection{"a", "b"}
	coder := cfg.Settings.Subagents["coder"]
	coder.Settings.Connection = &members
	cfg.Settings.Subagents["coder"] = coder
	f.changeConfig(t, cfg)

	before := len(f.runtimeRequests())
	if _, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID); err != nil {
		t.Fatal(err)
	}
	f.waitForModelRequests(t, 3)
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	requests := f.runtimeRequests()[before:]
	if len(requests) != 2 {
		t.Fatalf("provider clients built after deleting the saved Connection = %d, want 2", len(requests))
	}
	for _, request := range requests {
		if request.Connection.ID != "a" || request.SessionID != source.SessionID {
			t.Fatalf("model %q prepared for Session %s with %s; want Session %s with a",
				request.ActiveSettings.Model, request.SessionID, request.Connection.ID, source.SessionID)
		}
	}
	after, err := f.metadata.ResolvePersistedSession(t.Context(), source.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Meta.ConnectionID == nil || *after.Meta.ConnectionID != "a" {
		t.Fatalf("saved Connection = %v, want a", after.Meta.ConnectionID)
	}
	cfg.Settings.Connection = &members
	next, err := f.starter.connectionRotation.Prepare(t.Context(), cfg.Settings, true)
	if err != nil || next != "b" {
		t.Fatalf("next allocation = %s, %v, want b", next, err)
	}
}

func TestCompactAndContinueKeepsConnectionReplacedDuringCompaction(t *testing.T) {
	client := &replacingLazyCompactionClient{
		compactingScriptedClient: newLazyCompactionClient([]llm.CompactionResponse{workflowPostCompletionCompactionResponse("replacement")}),
	}
	f, approval := prepareLazyCompactionApproval(t, client)
	source := lazyCompactionSourceMeta(t, f, approval.Source)
	client.removeConnection = func() {
		cfg := f.cfg
		delete(cfg.Settings.Connections, "coder")
		cfg.Settings.Connections["replacement"] = cfg.Settings.Connections["reviewer"]
		coder := cfg.Settings.Subagents["coder"]
		coder.Settings.Connection = config.SingleConnection("replacement")
		cfg.Settings.Subagents["coder"] = coder
		f.changeConfig(t, cfg)
	}
	if _, err := f.controller.ApplyPendingApproval(t.Context(), approval.ID); err != nil {
		t.Fatal(err)
	}
	f.waitForModelRequests(t, 3)
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	requests := f.runtimeRequests()
	target := requests[len(requests)-1]
	outgoing := requests[len(requests)-2]
	if outgoing.ActiveSettings.Model != "workflow-coder" || outgoing.Connection.ID != "replacement" || outgoing.SessionID != source.SessionID {
		t.Fatalf("outgoing compaction used %q/%s in Session %s", outgoing.ActiveSettings.Model, outgoing.Connection.ID, outgoing.SessionID)
	}
	if target.ActiveSettings.Model != "workflow-reviewer" || target.Connection.ID != "replacement" || target.SessionID != source.SessionID {
		t.Fatalf("target used %q/%s in Session %s", target.ActiveSettings.Model, target.Connection.ID, target.SessionID)
	}
	after, err := f.metadata.ResolvePersistedSession(t.Context(), source.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Meta.ConnectionID == nil || *after.Meta.ConnectionID != "replacement" {
		t.Fatalf("saved Connection = %v, want replacement", after.Meta.ConnectionID)
	}
}

type replacingLazyCompactionClient struct {
	*compactingScriptedClient
	removeConnection func()
}

func (c *replacingLazyCompactionClient) Compact(ctx context.Context, request llm.CompactionRequest) (llm.CompactionResponse, error) {
	if remove := c.removeConnection; remove != nil {
		c.removeConnection = nil
		remove()
		return llm.CompactionResponse{}, &llm.AuthError{
			ConnectionID: new(config.ConnectionID("coder")),
			Err:          &llmerrors.ConnectionRemovedError{ID: "coder"},
		}
	}
	return c.compactingScriptedClient.Compact(ctx, request)
}

func TestDirectCompactAndContinueRejectsSteerUntilOutgoingExecutionRetires(t *testing.T) {
	f, _, task, source, unblock := holdDirectContinuationCompaction(t)
	defer unblock()
	association, err := f.store.LatestTaskSessionForNode(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	id := association.SessionID
	nodes, err := f.store.ListCurrentNodes(t.Context(), task.ID)
	if err != nil || len(nodes) != 1 || nodes[0].Reference.Equal(source) || nodes[0].SessionID == nil || *nodes[0].SessionID != id {
		t.Fatalf("committed same-Session successor: %+v, %v", nodes, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const text = "send during outgoing compaction"
	receipt, err := runprompt.LiveSteer(ctx, runprompt.HeadlessBootstrap{
		Metadata: f.metadata, RuntimeAuthority: f.authority, PromptHistory: f.metadata,
	}, &runtimepb.LiveSteerRequest{
		SessionId: requestfixture.Selector(t, id.String()), QueueItemId: runtimeids.NewQueueItemID().String(), Text: text,
	})
	if receipt != nil || !errors.Is(err, serverapi.ErrWorkflowSteerScopeClosed) {
		t.Fatalf("steer during same-Session cutover = %v, %v", receipt, err)
	}
	unblock()
	requests := f.waitForModelRequests(t, 2)
	f.waitForTaskQuiescence(t, task.ID)
	for _, message := range llm.MessagesFromItems(requests[1].Items) {
		if message.Role == llm.RoleUser && message.Content != nil && *message.Content == text {
			t.Fatal("rejected steer reached the successor")
		}
	}
}

func holdDirectContinuationCompaction(t *testing.T) (*currentNodeRunnerFixture, context.Context, workflowstore.TaskRecord, workflow.CurrentNodeReference, func()) {
	t.Helper()
	client := &heldLazyCompactionClient{
		compactingScriptedClient: NewCompactingScriptedClient(
			llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true},
			[]llm.CompactionResponse{workflowPostCompletionCompactionResponse("direct-interrupt")},
			ScriptedToolBatch("complete source", llm.ToolCall{
				ID: "complete-source", Name: string(toolspec.ToolCompleteNode),
				Input: json.RawMessage(`{"transition":"next","commentary":"done"}`),
			}),
			ScriptedFinalAnswer(`{"commentary":"reviewed"}`),
		),
		started: make(chan context.Context, 1),
		release: make(chan struct{}),
	}
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	configureCompactionThinking(t, f)
	var once sync.Once
	unblock := func() { once.Do(func() { close(client.release) }) }
	t.Cleanup(unblock)
	workflowID := createCurrentNodeTwoStepWorkflow(t, f.store, "Direct interrupt",
		workflow.ContextModeCompactAndContinueSession,
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Complete."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review."},
	)
	task := f.createTask(t, workflowID)
	source := f.startTask(t, task)
	select {
	case compactionContext := <-client.started:
		return f, compactionContext, task, source, unblock
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("direct continuation did not start compaction")
	}
	panic("unreachable")
}

func TestDirectCompactAndContinueTaskInterruptPreservesOutgoingConfiguration(t *testing.T) {
	f, compactionContext, task, source, unblock := holdDirectContinuationCompaction(t)
	defer unblock()
	interrupted := make(chan error, 1)
	go func() {
		interrupted <- f.controller.Interrupt(t.Context(), workflowexecution.InterruptSelector{TaskID: task.ID})
	}()
	select {
	case <-compactionContext.Done():
	case err := <-interrupted:
		t.Fatalf("Task Interrupt returned without canceling direct compaction: %v", err)
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Task Interrupt did not cancel direct compaction")
	}
	unblock()
	select {
	case err := <-interrupted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Task Interrupt did not finish")
	}
	f.waitForTaskQuiescence(t, task.ID)
	nodes := f.waitForCurrentNode(t, task.ID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && !nodes[0].Reference.Equal(source) &&
			nodes[0].Scheduling != nil && nodes[0].Scheduling.Interruption != nil
	})
	if len(f.client.Requests()) != 1 || nodes[0].SessionID == nil {
		t.Fatal("interrupted direct continuation generated target input or lost the source Session")
	}
	meta := lazyCompactionSourceMeta(t, f, source)
	settings, err := launch.ResolveReadOnlySessionContextSettings(f.cfg, meta, false)
	if err != nil {
		t.Fatal(err)
	}
	if settings.Settings.Model != "workflow-coder" || settings.Settings.ThinkingLevel != "low" {
		t.Fatal("interrupted direct compaction changed outgoing model or Thinking")
	}
	if meta.ConnectionID == nil || *meta.ConnectionID != "coder" {
		t.Fatal("interrupted direct compaction changed the outgoing connection")
	}
}

func newLazyCompactionClient(responses []llm.CompactionResponse) *compactingScriptedClient {
	return NewCompactingScriptedClient(
		llm.ProviderCapabilities{ProviderID: "test", SupportsResponsesAPI: true, SupportsResponsesCompact: true, SupportsPromptCacheKey: true},
		responses,
		ScriptedToolBatch("first", llm.ToolCall{ID: "first", Name: string(toolspec.ToolCompleteNode), Input: json.RawMessage(`{"transition":"next_1","commentary":"done"}`)}),
		ScriptedToolBatch("second", llm.ToolCall{ID: "second", Name: string(toolspec.ToolCompleteNode), Input: json.RawMessage(`{"transition":"next_2","commentary":"done"}`)}),
		ScriptedFinalAnswer(`{"commentary":"reviewed"}`),
	)
}

func prepareLazyCompactionApproval(t *testing.T, client currentNodeRunnerClient) (*currentNodeRunnerFixture, workflow.PendingApproval) {
	t.Helper()
	f := newCurrentNodeRunnerFixtureWithClient(t, client)
	// Enable compaction only after outgoing completion to exercise an
	// un-precompacted Session at the lazy continuation boundary.
	f.cfg.Settings.CompactionMode = config.CompactionModeNone
	f.changeConfig(t, f.cfg)
	configureCompactionThinking(t, f)
	task := f.createTask(t, createCurrentNodeThreeStepWorkflow(
		t, f.store, "Lazy compaction configuration",
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "First."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "coder", prompt: "Second."},
		currentNodeWorkflowStep{kind: workflow.NodeKindAgent, role: "reviewer", prompt: "Review."},
	))
	f.startTask(t, task)
	approval := f.waitForPendingApproval(t, task.ID)
	f.waitForTaskQuiescence(t, task.ID)
	f.cfg.Settings.CompactionMode = config.CompactionModeNative
	f.changeConfig(t, f.cfg)
	return f, approval
}

func configureCompactionThinking(t *testing.T, f *currentNodeRunnerFixture) {
	t.Helper()
	if f.cfg.Settings.Connections == nil {
		f.cfg.Settings.Connections = make(map[config.ConnectionID]config.ProviderConnection)
	}
	for role, effort := range map[string]string{"coder": "low", "reviewer": "high"} {
		settings := f.cfg.Settings.Subagents[role]
		id := config.ConnectionID(role)
		settings.Settings.Connection = config.SingleConnection(id)
		f.cfg.Settings.Connections[id] = config.ProviderConnection{Protocol: config.ConnectionChatGPT}
		settings.Sources["connection"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "connection"}}
		settings.Settings.ThinkingLevel = effort
		settings.Settings.ModelCapabilities.SupportsReasoningEffort = true
		settings.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

		settings.Sources["model_capabilities"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model_capabilities"}}

		f.cfg.Settings.Subagents[role] = settings
	}
	f.cfg.Settings = testsetup.ProviderSettings(f.cfg.Settings)
	f.changeConfig(t, f.cfg)
}

func TestLazyCompactAndContinueFailureRetainsOutgoingConfiguration(t *testing.T) {
	client := newLazyCompactionClient(nil)
	f, approval := prepareLazyCompactionApproval(t, client)
	before := lazyCompactionSourceMeta(t, f, approval.Source)
	if calls := client.CompactionCalls(); len(calls) != 0 {
		t.Fatalf("source was pre-compacted: %d calls", len(calls))
	}
	if _, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID); !errors.Is(err, ErrScriptedRuntime) {
		t.Fatalf("apply target Approval error = %v, want failed compaction", err)
	}
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	if calls := client.CompactionCalls(); len(calls) == 0 {
		t.Fatal("failed compaction was not attempted")
	}
	requireLazyCompactionRetainsOutgoingConfiguration(t, f, approval.Source, before)
}

type heldLazyCompactionClient struct {
	*compactingScriptedClient
	started chan context.Context
	release chan struct{}
}

func (c *heldLazyCompactionClient) Compact(ctx context.Context, request llm.CompactionRequest) (llm.CompactionResponse, error) {
	c.started <- ctx
	<-c.release
	return c.compactingScriptedClient.Compact(ctx, request)
}

func TestLazyCompactAndContinueTaskInterruptRetainsOutgoingConfiguration(t *testing.T) {
	client := &heldLazyCompactionClient{
		compactingScriptedClient: newLazyCompactionClient([]llm.CompactionResponse{workflowPostCompletionCompactionResponse("lazy-interrupt")}),
		started:                  make(chan context.Context, 1),
		release:                  make(chan struct{}),
	}
	f, approval := prepareLazyCompactionApproval(t, client)
	runLazyCompactionTaskInterrupt(t, f, approval, client, func() error {
		_, err := f.controller.ApplyPendingApproval(context.Background(), approval.ID)
		return err
	})
}

func runLazyCompactionTaskInterrupt(t *testing.T, f *currentNodeRunnerFixture, approval workflow.PendingApproval, client *heldLazyCompactionClient, apply func() error) {
	t.Helper()
	before := lazyCompactionSourceMeta(t, f, approval.Source)
	var release sync.Once
	unblock := func() { release.Do(func() { close(client.release) }) }
	t.Cleanup(unblock)
	applied := make(chan error, 1)
	go func() {
		applied <- apply()
	}()
	var compactionContext context.Context
	select {
	case compactionContext = <-client.started:
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("lazy compaction did not start")
	}
	target := approval.Branches[0].Target.Reference.NodeID
	f.waitForCurrentNode(t, approval.Source.TaskID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.NodeID == target
	})
	interrupted := make(chan error, 1)
	go func() {
		interrupted <- f.controller.Interrupt(context.Background(), workflowexecution.InterruptSelector{TaskID: approval.Source.TaskID})
	}()
	select {
	case <-compactionContext.Done():
	case err := <-interrupted:
		t.Fatalf("Task Interrupt returned before canceling compaction: %v", err)
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Task Interrupt did not cancel compaction")
	}
	unblock()
	select {
	case err := <-interrupted:
		if err != nil {
			t.Fatalf("Task Interrupt: %v", err)
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Task Interrupt did not finish after compaction released")
	}
	select {
	case err := <-applied:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("apply target Approval: %v", err)
		}
	case <-time.After(currentNodeRunnerWait):
		t.Fatal("Approval did not finish after compaction released")
	}
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	f.waitForCurrentNode(t, approval.Source.TaskID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.NodeID == target &&
			nodes[0].Scheduling != nil && nodes[0].Scheduling.Interruption != nil
	})
	requireLazyCompactionRetainsOutgoingConfiguration(t, f, approval.Source, before)
}

func TestLazyCompactAndContinueManualMovePreservesRequestPrefix(t *testing.T) {
	client := newLazyCompactionClient([]llm.CompactionResponse{workflowPostCompletionCompactionResponse("lazy-move")})
	f, approval := prepareLazyCompactionApproval(t, client)
	apply := prepareLazyCompactionManualMove(t, f, approval)
	if err := apply(); err != nil {
		t.Fatalf("Manual Move: %v", err)
	}
	requests := f.waitForModelRequests(t, 3)
	compactions := client.CompactionCalls()
	if len(compactions) != 1 {
		t.Fatalf("Manual Move compactions = %d, want one", len(compactions))
	}
	requireLazyCompactionPreservesRequestPrefix(t, requests[1], compactions[0])
	if requests[2].Model != "workflow-reviewer" || requests[2].ReasoningEffort != "high" {
		t.Errorf("Manual Move target configuration = %q/%q, want workflow-reviewer/high", requests[2].Model, requests[2].ReasoningEffort)
	}
}

func TestLazyCompactAndContinueManualMoveTaskInterrupt(t *testing.T) {
	client := &heldLazyCompactionClient{
		compactingScriptedClient: newLazyCompactionClient([]llm.CompactionResponse{workflowPostCompletionCompactionResponse("lazy-move-interrupt")}),
		started:                  make(chan context.Context, 1),
		release:                  make(chan struct{}),
	}
	f, approval := prepareLazyCompactionApproval(t, client)
	runLazyCompactionTaskInterrupt(t, f, approval, client, prepareLazyCompactionManualMove(t, f, approval))
}

func TestLazyCompactAndContinueManualMoveFailureKeepsTarget(t *testing.T) {
	client := newLazyCompactionClient(nil)
	f, approval := prepareLazyCompactionApproval(t, client)
	before := lazyCompactionSourceMeta(t, f, approval.Source)
	if err := prepareLazyCompactionManualMove(t, f, approval)(); err != nil && !errors.Is(err, ErrScriptedRuntime) {
		t.Fatalf("Manual Move: %v", err)
	}
	target := approval.Branches[0].Target.Reference.NodeID
	f.waitForCurrentNode(t, approval.Source.TaskID, func(nodes []workflow.CurrentNode) bool {
		return len(nodes) == 1 && nodes[0].Reference.NodeID == target &&
			nodes[0].Scheduling != nil && nodes[0].Scheduling.Interruption != nil
	})
	f.waitForTaskQuiescence(t, approval.Source.TaskID)
	if len(client.CompactionCalls()) == 0 {
		t.Fatal("Manual Move did not attempt compaction")
	}
	requireLazyCompactionRetainsOutgoingConfiguration(t, f, approval.Source, before)
}

func prepareLazyCompactionManualMove(t *testing.T, f *currentNodeRunnerFixture, approval workflow.PendingApproval) func() error {
	t.Helper()
	if len(approval.Branches) != 1 {
		t.Fatalf("Approval branches = %d, want one", len(approval.Branches))
	}
	prepared, err := f.store.PrepareManualMove(context.Background(), workflowstore.ManualMoveRequest{
		TaskID:       approval.Source.TaskID,
		TargetNodeID: approval.Branches[0].Target.Reference.NodeID,
	})
	if err != nil {
		t.Fatalf("prepare Manual Move: %v", err)
	}
	return func() error {
		_, err := f.controller.ApplyManualMove(context.Background(), prepared, nil)
		return err
	}
}

func requireLazyCompactionPreservesRequestPrefix(t *testing.T, outgoing, compaction llm.Request) {
	t.Helper()
	if compaction.Model != outgoing.Model || compaction.ReasoningEffort != outgoing.ReasoningEffort ||
		compaction.SystemPrompt != outgoing.SystemPrompt || compaction.FastMode != outgoing.FastMode {
		t.Error("compaction changed outgoing model, Thinking, system prompt, or fast mode")
	}
	if outgoing.PromptCacheKey == "" || compaction.PromptCacheKey != outgoing.PromptCacheKey {
		t.Error("compaction did not preserve the nonempty outgoing prompt cache key")
	}
	if !reflect.DeepEqual(compaction.Tools, outgoing.Tools) {
		names := func(tools []llm.Tool) []string {
			out := make([]string, 0, len(tools))
			for _, tool := range tools {
				out = append(out, tool.Name)
			}
			return out
		}
		t.Errorf("compaction changed outgoing tool definitions: before=%v after=%v", names(outgoing.Tools), names(compaction.Tools))
	}
	if len(outgoing.Items) == 0 || len(compaction.Items) < len(outgoing.Items) {
		t.Fatalf("compaction items = %d, cannot preserve outgoing prefix of %d items", len(compaction.Items), len(outgoing.Items))
	}
	rawItems := 0
	for index, item := range outgoing.Items {
		if len(item.Raw) > 0 {
			rawItems++
		}
		if !bytes.Equal(item.Raw, compaction.Items[index].Raw) || !reflect.DeepEqual(item, compaction.Items[index]) {
			t.Errorf("compaction changed previously dispatched input item %d (type %s)", index, item.Type)
		}
	}
	if rawItems == 0 {
		t.Fatal("outgoing fixture contains no Raw input bytes to verify")
	}
}

func requireLazyCompactionRetainsOutgoingConfiguration(t *testing.T, f *currentNodeRunnerFixture, source workflow.CurrentNodeReference, before session.Meta) {
	t.Helper()
	requests := f.client.Requests()
	if len(requests) != 2 {
		t.Fatalf("generation requests = %d, want only two outgoing turns", len(requests))
	}
	if requests[1].Model != "workflow-coder" || requests[1].ReasoningEffort != "low" {
		t.Fatalf("source configuration = %q/%q, want workflow-coder/low", requests[1].Model, requests[1].ReasoningEffort)
	}
	meta := lazyCompactionSourceMeta(t, f, source)
	if meta.Locked == nil || meta.Locked.Model != "workflow-coder" {
		t.Errorf("Session contract = %+v, want outgoing model workflow-coder", meta.Locked)
	}
	if !reflect.DeepEqual(meta.ChatSettings, before.ChatSettings) ||
		!reflect.DeepEqual(meta.Continuation, before.Continuation) ||
		!reflect.DeepEqual(meta.ConnectionID, before.ConnectionID) {
		t.Errorf("outgoing Session configuration changed: before settings=%+v continuation=%+v; after settings=%+v continuation=%+v",
			before.ChatSettings, before.Continuation, meta.ChatSettings, meta.Continuation)
	}
}

func lazyCompactionSourceMeta(t *testing.T, f *currentNodeRunnerFixture, source workflow.CurrentNodeReference) session.Meta {
	t.Helper()
	sourceSession, err := f.store.LatestTaskSessionForNode(context.Background(), source)
	if err != nil {
		t.Fatalf("resolve outgoing Session: %v", err)
	}
	record, err := f.metadata.ResolvePersistedSession(context.Background(), sourceSession.SessionID.String())
	if err != nil || record.Meta == nil {
		t.Fatalf("resolve outgoing Session metadata: %+v, %v", record, err)
	}
	return *record.Meta
}
