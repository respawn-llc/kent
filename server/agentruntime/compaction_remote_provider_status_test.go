package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/testsetup"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func captureCompactionLogs(t *testing.T) *testsetup.SlogRecords {
	t.Helper()
	return testsetup.CaptureSlogRecords(t)
}

func checkpointRecords(logs *testsetup.SlogRecords) []testsetup.CapturedSlogRecord {
	var checkpointRecords []testsetup.CapturedSlogRecord
	for _, record := range logs.Records() {
		if _, ok := record.Fields["checkpoint_reason"]; ok {
			checkpointRecords = append(checkpointRecords, record)
		}
	}
	return checkpointRecords
}

func malformedCompactionCheckpointError() *llm.CompactionCheckpointContractError {
	return &llm.CompactionCheckpointContractError{
		Reason:           llm.CompactionCheckpointReasonMultiple,
		CompactionCount:  2,
		OutputCount:      3,
		OutputTypeCounts: map[llm.ResponseItemType]int{llm.ResponseItemTypeCompaction: 2, llm.ResponseItemTypeMessage: 1},
	}
}

func malformedCompactionProviderError() *llm.ProviderAPIError {
	checkpointErr := malformedCompactionCheckpointError()
	providerErr := &llm.ProviderAPIError{
		ProviderID: "openai",
		StatusCode: textutil.Value(502),
		Code:       llm.UnifiedErrorCodeProviderContract,
		Message:    checkpointErr.Error(),
		Raw:        checkpointErr.Error(),
		Err:        checkpointErr,
	}
	providerErr.ProviderRequestID = textutil.Value("provider-request")
	return providerErr
}

func TestSpeculativeRemoteCompactionRetries413OverflowByCollapsingToolOutput(t *testing.T) {
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		compactionErrors: []error{
			&llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(413),
				Code:       llm.UnifiedErrorCodeContextLengthOverflow,
			},
			nil,
		},
		compactionResponses: []llm.CompactionResponse{
			remoteCompactionReplacement(1_000, 100, 2_500),
		},
	}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model:               "gpt-6-sol",
		CompactionMode:      "native",
		ContextWindowTokens: 2_500,
	})
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
		ID:    "call-1",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"pwd"}`),
	}}}); err != nil {
		t.Fatalf("persist tool call: %v", err)
	}
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call-1")),
		Name:       textutil.Value(string(toolspec.ToolExecCommand)),
		Content:    textutil.Value(`{"output":"` + strings.Repeat("x", 4_000) + `"}`),
	}); err != nil {
		t.Fatalf("persist tool output: %v", err)
	}
	restoreStep()

	scheduleSpeculativeCompactionAndWait(t, engine)
	if len(client.compactionCalls) != 2 || len(client.calls) != 0 {
		t.Fatalf(
			"remote/local compaction calls = %d/%d, want two/zero",
			len(client.compactionCalls),
			len(client.calls),
		)
	}
	for _, item := range client.compactionCalls[1].Items {
		if item.Type == llm.ResponseItemTypeFunctionCallOutput &&
			item.CallID != nil &&
			*item.CallID == "call-1" &&
			isCollapsedCompactionOverflowShellOutput(item.Output) {
			return
		}
	}
	t.Fatal("overflow retry omitted collapsed typed tool output")
}

func TestMalformedRemoteCompactionFallbackUsesOverflowRepairedInput(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("local summary")},
		}},
		compactionErrors: []error{
			&llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(413),
				Code:       llm.UnifiedErrorCodeContextLengthOverflow,
			},
			malformedCompactionProviderError(),
		},
	}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:               "gpt-6-sol",
		CompactionMode:      "native",
		ContextWindowTokens: 2_500,
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
		ID:    "call-1",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"command":"pwd"}`),
	}}}); err != nil {
		t.Fatalf("persist tool call: %v", err)
	}
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: (*runtimeids.ToolCallID)(textutil.Value("call-1")),
		Name:       textutil.Value(string(toolspec.ToolExecCommand)),
		Content:    textutil.Value(`{"output":"` + strings.Repeat("x", 4_000) + `"}`),
	}); err != nil {
		t.Fatalf("persist tool output: %v", err)
	}

	completeManualEligibilityAgentStep(t, engine)
	if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
		t.Fatalf("compact context: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 2 || len(client.calls) != 1 {
		t.Fatalf("remote/local compaction calls = %d/%d, want two/one", len(client.compactionCalls), len(client.calls))
	}
	foundCollapsedOutput := false
	for _, item := range client.calls[0].Items {
		if item.Type == llm.ResponseItemTypeFunctionCallOutput &&
			item.CallID != nil &&
			*item.CallID == "call-1" &&
			isCollapsedCompactionOverflowShellOutput(item.Output) {
			foundCollapsedOutput = true
			break
		}
	}
	if !foundCollapsedOutput {
		t.Fatal("local fallback did not receive the exact overflow-repaired input")
	}
}

func TestMalformedRemoteCompactionCombinesRemoteAndLocalOverflowRepairFacts(t *testing.T) {
	t.Parallel()
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		errors: []error{
			&llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(413),
				Code:       llm.UnifiedErrorCodeContextLengthOverflow,
			},
			nil,
		},
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("local summary")},
		}},
		compactionErrors: []error{
			&llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(413),
				Code:       llm.UnifiedErrorCodeContextLengthOverflow,
			},
			malformedCompactionProviderError(),
		},
	}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:               "gpt-6-sol",
		CompactionMode:      "native",
		ContextWindowTokens: 2_500,
	})
	for _, callID := range []string{"call-1", "call-2"} {
		seedDanglingToolCall(t, engine, llm.ToolCall{
			ID:    runtimeids.ToolCallID(callID),
			Name:  string(toolspec.ToolExecCommand),
			Input: json.RawMessage(`{"command":"pwd"}`),
		})
		if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: (*runtimeids.ToolCallID)(textutil.Value(callID)),
			Name:       textutil.Value(string(toolspec.ToolExecCommand)),
			Content:    textutil.Value(`{"output":"` + strings.Repeat("x", 4_000) + `"}`),
		}); err != nil {
			t.Fatalf("persist tool output %s: %v", callID, err)
		}
	}

	result, receipt, err := compactNowInActiveTestRun(
		t,
		engine,
		compactionModeManual,
		compactionInstructionsInput{},
	)
	if err != nil || !receipt.Committed {
		t.Fatalf("compact context: receipt=%+v error=%v", receipt, err)
	}
	if len(client.compactionCalls) != 2 || len(client.calls) != 2 {
		t.Fatalf("remote/local request calls = %d/%d, want two/two", len(client.compactionCalls), len(client.calls))
	}
	if got, want := result.overflowRepair.ShellOutputsCollapsed, 2; got != want {
		t.Fatalf("combined shell-output repair count = %d, want %d without loss or double counting", got, want)
	}
	if result.overflowRepair.EstimatedSavedTokens <= 0 {
		t.Fatalf("combined overflow repair facts omitted saved-token total: %+v", result.overflowRepair)
	}
}

func TestRemoteCompactionInheritsEffectiveFastMode(t *testing.T) {
	t.Run("OpenAI", testRemoteCompactionInheritsEffectiveFastMode)
	for _, protocol := range []config.ConnectionProtocol{config.ConnectionGrokOAuthAPI, config.ConnectionGrokAPIKey} {
		t.Run(string(protocol), func(t *testing.T) {
			testGrokCompactionCacheDispatch(t, protocol)
		})
	}
}

type capturingCompactionClient struct {
	llm.Client
	llm.CompactionClient
	llm.ProviderCapabilitiesClient
	request llm.CompactionRequest
}

func (c *capturingCompactionClient) Compact(ctx context.Context, request llm.CompactionRequest) (llm.CompactionResponse, error) {
	c.request = request
	return c.CompactionClient.Compact(ctx, request)
}

func testGrokCompactionCacheDispatch(t *testing.T, protocol config.ConnectionProtocol) {
	var wire struct {
		Input        []json.RawMessage `json:"input"`
		Tools        []json.RawMessage `json:"tools"`
		CacheKey     string            `json:"prompt_cache_key"`
		Tier         string            `json:"service_tier"`
		Instructions string            `json:"instructions"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses/compact" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":[{"type":"compaction","encrypted_content":"opaque"}],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer server.Close()
	definition := config.ProviderConnection{Protocol: protocol}
	if protocol == config.ConnectionGrokAPIKey {
		definition.EnvironmentVariable = textutil.Value("GROK_KEY")
	}
	registration, err := llm.ResolveConnectionVariant(definition)
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := llm.NewProviderClient(llm.ProviderClientOptions{
		Registration: registration, Auth: transportStaticAuth{},
		HTTPClient:          &http.Client{Transport: httpclient.NewURLRewriteTransport(target, server.Client().Transport, "")},
		ContextWindowTokens: 256_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &capturingCompactionClient{Client: provider, CompactionClient: provider.(llm.CompactionClient), ProviderCapabilitiesClient: provider.(llm.ProviderCapabilitiesClient)}
	store := mustCreateTestSession(t)
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t, tools.HandlerRegistration{
		ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand},
	}), Config{
		Model: "grok-4.7", ThinkingLevel: "high", CompactionMode: "native", FastModeEnabled: true,
		EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("compact")}); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, engine)
	scheduleManualCompactionAndWait(t, engine)
	if len(client.request.Tools) != 1 || len(wire.Tools) != 1 || wire.CacheKey != engine.SessionID() ||
		wire.Tier != "priority" || wire.Instructions != client.request.SystemPrompt || wire.Instructions == "" ||
		len(wire.Input) != len(client.request.Items) {
		t.Fatalf("observed/dispatch request mismatch: observed tools=%d wire tools=%s key=%q tier=%q observed items=%d wire items=%d",
			len(client.request.Tools), wire.Tools, wire.CacheKey, wire.Tier, len(client.request.Items), len(wire.Input))
	}
	for index, item := range client.request.Items {
		var observed, dispatched any
		if err := json.Unmarshal(item.Raw, &observed); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(wire.Input[index], &dispatched); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(observed, dispatched) {
			t.Fatalf("wire input %d differs from observed item", index)
		}
	}
	expected, err := summarizePromptCacheRequest(client.request)
	if err != nil {
		t.Fatal(err)
	}
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(32)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range window.Records {
		if record, ok := mustSessionEventPayload(event).(session.CacheRequestObservationRecord); ok {
			found = true
			if record.TerminalHash != expected.terminalHash || record.CacheKey == nil || *record.CacheKey != wire.CacheKey || record.ChunkCount != expected.chunkCount {
				t.Fatalf("cache observation differs from dispatch: %+v", record)
			}
		}
	}
	if !found {
		t.Fatal("missing compaction cache observation")
	}
}

func testRemoteCompactionInheritsEffectiveFastMode(t *testing.T) {
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(1_000, 100, 2_500)},
		caps: llm.ProviderCapabilities{
			ProviderID:               "chatgpt-codex",
			SupportsResponsesAPI:     true,
			SupportsFastMode:         true,
			SupportsResponsesCompact: true,
			IsOpenAIFirstParty:       true,
		},
	}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:           "gpt-6-sol",
		CompactionMode:  "native",
		FastModeEnabled: true,
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}

	completeManualEligibilityAgentStep(t, engine)
	if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
		t.Fatalf("compact context: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 1 {
		t.Fatalf("compaction calls = %d, want one", len(client.compactionCalls))
	}
	if !client.compactionCalls[0].FastMode {
		t.Fatal("remote compaction did not inherit effective Fast Mode")
	}
}

func TestRemoteCompactionPreservesNativeWebSearchDeclaration(t *testing.T) {
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(1_000, 100, 2_500)},
		caps:                openAIFirstPartyNativeWebSearchCaps(),
	}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:          "gpt-6-sol",
		CompactionMode: "native",
		WebSearchMode:  "native",
		EnabledTools:   []toolspec.ID{toolspec.ToolWebSearch},
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}

	completeManualEligibilityAgentStep(t, engine)
	if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
		t.Fatalf("compact context: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 1 {
		t.Fatalf("compaction calls = %d, want one", len(client.compactionCalls))
	}
	if !client.compactionCalls[0].EnableNativeWebSearch {
		t.Fatal("remote compaction dropped the native web-search declaration")
	}
}

func TestRemoteCompactionTransientRetryReusesUnchangedDispatchState(t *testing.T) {
	withCompactionRetryDelays(t, []time.Duration{0})
	t.Run("closed admission stops retries", func(t *testing.T) {
		client := &fakeCompactionClient{compactionErrors: []error{errors.New("temporary provider failure")}}
		engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
			Model: "gpt-6-sol", CompactionMode: "native",
		})
		if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
			t.Fatal(err)
		}
		// Admission closes synchronously before the Step sees cancellation.
		client.onCompact = engine.closeAdmissionAfterRuntimeAbort
		_, err := engine.CompactContextForWorkflowPostCompletion(t.Context())
		if err == nil || len(client.compactionCalls) != 1 {
			t.Fatalf("compaction after admission closed: calls=%d, err=%v", len(client.compactionCalls), err)
		}
	})
	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		compactionErrors: []error{
			errors.New("temporary provider failure"),
			nil,
		},
		compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(1_000, 100, 2_500)},
	}
	engine := mustNewTestEngine(t, store, client, newTestToolRegistry(t), Config{
		Model:          "gpt-6-sol",
		CompactionMode: "native",
	})
	if err := seedActiveMessages(t, engine, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}

	completeManualEligibilityAgentStep(t, engine)
	if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
		t.Fatalf("compact context: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 2 {
		t.Fatalf("compaction calls = %d, want transient retry", len(client.compactionCalls))
	}
	first := client.compactionCalls[0].CodexDispatch
	second := client.compactionCalls[1].CodexDispatch
	if first == nil || second == nil {
		t.Fatal("transient retry omitted Codex dispatch state")
	}
	if first != second {
		t.Fatal("unchanged transient retry allocated a fresh dispatch-state handle")
	}
}

func TestStandaloneCompactionUsesItsOwnCodexTurnIdentity(t *testing.T) {
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{
				Role: llm.RoleAssistant, Content: textutil.Value("ordinary completion"),
				Phase: textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 1_000},
		}},
		compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(1_000, 100, 2_500)},
	}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", CompactionMode: "native", ContextWindowTokens: 200_000,
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "ordinary work"); err != nil {
		t.Fatalf("ordinary execution: %v", err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("ordinary generation calls = %d, want one", len(client.calls))
	}
	ordinaryTurnID := codexTurnIDForDispatch(t, client.calls[0].CodexDispatch)

	if err := requestManualCompaction(engine, t.Context(), ""); err != nil {
		t.Fatalf("standalone compaction: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 1 {
		t.Fatalf("standalone compaction calls = %d, want one", len(client.compactionCalls))
	}
	compactionTurnID := codexTurnIDForDispatch(t, client.compactionCalls[0].CodexDispatch)
	if ordinaryTurnID == compactionTurnID {
		t.Fatal("standalone compaction reused the prior execution identity")
	}
}

func TestRemoteCompactionFailureAndCheckpointFallback(t *testing.T) {
	t.Run("non-overflow provider 400 fails without replacement or fallback", func(t *testing.T) {
		store, client, engine := newRemoteCompactionFixture(t, &llm.ProviderAPIError{
			ProviderID: "openai",
			StatusCode: textutil.Value(400),
			Code:       llm.UnifiedErrorCodeUnknown,
		})
		var events []Event
		engine.cfg.OnEvent = func(event Event) {
			events = append(events, event)
		}
		if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
			t.Fatalf("schedule compaction: %v", err)
		}
		waitEngineLifecycleTasks(t, engine)
		assertRemoteCompactionFailureWithoutReplacementOrFallback(
			t,
			store,
			client,
			events,
			1,
		)
	})

	t.Run("404 fails without replacement or fallback", func(t *testing.T) {
		store, client, engine := newRemoteCompactionFixture(t, &llm.ProviderAPIError{
			ProviderID: "openai",
			StatusCode: textutil.Value(404),
			Code:       llm.UnifiedErrorCodeUnknown,
		})
		var events []Event
		engine.cfg.OnEvent = func(event Event) {
			events = append(events, event)
		}
		if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
			t.Fatalf("schedule compaction: %v", err)
		}
		waitEngineLifecycleTasks(t, engine)
		assertRemoteCompactionFailureWithoutReplacementOrFallback(t, store, client, events, 1)
	})

	t.Run("missing checkpoint falls back to local", func(t *testing.T) {
		_, client, engine := newRemoteCompactionFixture(t, malformedCompactionProviderError())
		if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
			t.Fatalf("schedule compaction: %v", err)
		}
		waitEngineLifecycleTasks(t, engine)
		buildActiveTurnRequestForTest(t, engine, nil, true)
		summaries := 0
		for _, item := range engine.transcriptRuntimeState().SnapshotItems() {
			if item.Type == llm.ResponseItemTypeMessage &&
				item.MessageType != nil &&
				*item.MessageType == llm.MessageTypeCompactionSummary {
				summaries++
			}
			if item.Type == llm.ResponseItemTypeMessage && item.MessageType == nil &&
				item.Role != nil && *item.Role == llm.RoleDeveloper {
				t.Fatalf("local fallback retained a native continuation reminder: %+v", item)
			}
		}
		if len(client.compactionCalls) != 1 || len(client.calls) != 1 || summaries != 1 {
			t.Fatalf(
				"remote/local/summary calls = %d/%d/%d, want one/one/one",
				len(client.compactionCalls),
				len(client.calls),
				summaries,
			)
		}
	})
}

func TestRemoteCompactionOrdinaryProviderFailuresDoNotFallbackToLocal(t *testing.T) {
	withCompactionRetryDelays(t, []time.Duration{0})
	tests := []struct {
		name string
		err  error
		ctx  func() context.Context
	}{
		{
			name: "authentication",
			err: &llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(401),
				Code:       llm.UnifiedErrorCodeAuthentication,
			},
			ctx: context.Background,
		},
		{
			name: "transport",
			err:  errors.New("transport connection failed"),
			ctx:  context.Background,
		},
		{
			name: "timeout",
			err:  context.DeadlineExceeded,
			ctx:  context.Background,
		},
		{
			name: "cancellation",
			err:  context.Canceled,
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
		},
		{
			name: "unrelated provider contract",
			err: &llm.ProviderAPIError{
				ProviderID: "openai",
				StatusCode: textutil.Value(502),
				Code:       llm.UnifiedErrorCodeProviderContract,
				Err:        errors.New("non-checkpoint contract failure"),
			},
			ctx: context.Background,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, client, engine := newRemoteCompactionFixture(t, test.err)
			client.compactionErrors = nil
			client.compactionErr = test.err
			err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
				_, _, compactErr := engine.compactNow(test.ctx(), stepID, compactionModeManual, compactionInstructionsInput{}, llm.RetryOrdinary)
				return compactErr
			})
			if err == nil {
				t.Fatal("compaction succeeded after ordinary provider failure")
			}
			if len(client.calls) != 0 {
				t.Fatalf("local Generate calls = %d, want zero", len(client.calls))
			}
			if !errors.Is(err, test.err) &&
				!(errors.Is(test.err, context.Canceled) && errors.Is(err, context.Canceled)) {
				t.Fatalf("compaction error = %v, want original provider failure %v", err, test.err)
			}
		})
	}
}

func TestMalformedRemoteCompactionPanicsInDebugBeforeLocalFallback(t *testing.T) {
	t.Parallel()
	_, client, engine := newRemoteCompactionFixture(t, malformedCompactionProviderError())
	engine.cfg.Debug = true

	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("malformed checkpoint did not panic in debug mode")
		}
		err, ok := recovered.(error)
		if !ok {
			t.Fatalf("panic = %T %v, want checkpoint contract error", recovered, recovered)
		}
		var checkpointErr *llm.CompactionCheckpointContractError
		if !errors.As(err, &checkpointErr) {
			t.Fatalf("panic = %T %v, want checkpoint contract error", err, err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("local compaction calls = %d, want zero in debug mode", len(client.calls))
		}
	}()

	_ = withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		_, _, compactErr := engine.compactNow(context.Background(), stepID, compactionModeManual, compactionInstructionsInput{}, llm.RetryOrdinary)
		return compactErr
	})
}

func TestMalformedRemoteCompactionLogsSafeDiagnosticAndFallsBackOnce(t *testing.T) {
	logs := captureCompactionLogs(t)
	store, client, engine := newRemoteCompactionFixture(t, malformedCompactionProviderError())
	client.responses = []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("local summary")},
	}}

	if err := requestManualCompaction(engine, context.Background(), ""); err != nil {
		t.Fatalf("compact context: %v", err)
	}
	waitEngineLifecycleTasks(t, engine)
	if len(client.compactionCalls) != 1 || len(client.calls) != 1 {
		t.Fatalf("remote/local compaction calls = %d/%d, want one/one", len(client.compactionCalls), len(client.calls))
	}
	if _, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(4); err != nil {
		t.Fatalf("read committed compaction records: %v", err)
	}
	records := checkpointRecords(logs)
	if len(records) != 1 {
		t.Fatalf("structured diagnostics = %d, want one", len(records))
	}
	record := records[0]
	if record.Level != slog.LevelError {
		t.Fatalf("diagnostic level = %s, want error", record.Level)
	}
	wantKeys := map[string]bool{
		"provider_id": true, "status_code": true, "request_id": true,
		"checkpoint_reason": true, "compaction_count": true, "output_count": true,
		"output_type_counts": true,
	}
	if len(record.Fields) != len(wantKeys) {
		t.Fatalf("diagnostic keys = %v, want %v", record.Fields, wantKeys)
	}
	for key := range wantKeys {
		if _, ok := record.Fields[key]; !ok {
			t.Fatalf("diagnostic omitted approved key %q", key)
		}
	}
	if got, ok := record.Fields["provider_id"].(string); !ok || got != "openai" {
		t.Fatalf("provider_id = %q, want openai", got)
	}
	if got, ok := record.Fields["status_code"].(int64); !ok || got != 502 {
		t.Fatalf("status_code = %d, want 502", got)
	}
	if got, ok := record.Fields["request_id"].(string); !ok || got != "provider-request" {
		t.Fatalf("request_id = %q, want provider-request", got)
	}
	if got, ok := record.Fields["checkpoint_reason"].(string); !ok || got != string(llm.CompactionCheckpointReasonMultiple) {
		t.Fatalf("checkpoint_reason = %q, want %q", got, llm.CompactionCheckpointReasonMultiple)
	}
	if got, ok := record.Fields["compaction_count"].(int64); !ok || got != 2 {
		t.Fatalf("compaction_count = %d, want 2", got)
	}
	if got, ok := record.Fields["output_count"].(int64); !ok || got != 3 {
		t.Fatalf("output_count = %d, want 3", got)
	}
	if got, ok := record.Fields["output_type_counts"].(map[llm.ResponseItemType]int); !ok || !reflect.DeepEqual(got, map[llm.ResponseItemType]int{llm.ResponseItemTypeCompaction: 2, llm.ResponseItemTypeMessage: 1}) {
		t.Fatalf("output_type_counts = %#v, want typed counts", record.Fields["output_type_counts"])
	}
}

func TestMalformedRemoteCompactionJoinsLocalFailureAndKeepsOneDiagnostic(t *testing.T) {
	logs := captureCompactionLogs(t)
	_, client, engine := newRemoteCompactionFixture(t, malformedCompactionProviderError())
	client.responses = []llm.Response{{ToolCalls: []llm.ToolCall{{ID: "local-failure", Name: "exec_command"}}}}

	err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		_, _, compactErr := engine.compactNow(context.Background(), stepID, compactionModeManual, compactionInstructionsInput{}, llm.RetryOrdinary)
		return compactErr
	})
	var checkpointErr *llm.CompactionCheckpointContractError
	if !errors.As(err, &checkpointErr) {
		t.Fatalf("compaction error = %T %v, want original checkpoint contract error", err, err)
	}
	if len(client.compactionCalls) != 1 || len(client.calls) == 0 {
		t.Fatalf("remote/local compaction calls = %d/%d, want one/at least one", len(client.compactionCalls), len(client.calls))
	}
	if records := checkpointRecords(logs); len(records) != 1 {
		t.Fatalf("structured diagnostics = %d, want one", len(records))
	}
}

func TestMalformedRemoteCompactionJoinsLocalDispatchFailure(t *testing.T) {
	logs := captureCompactionLogs(t)
	base := &fakeCompactionClient{
		compactionErrors: []error{malformedCompactionProviderError()},
	}
	client := &compactionCallbackClient{fakeCompactionClient: base}
	localDispatchErr := errors.New("local model connection unavailable")
	remoteDispatched := false
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
		Model:          "gpt-6-sol",
		CompactionMode: "native",
		ConnectionID:   textutil.Value(config.ConnectionID("test")),
		ResolveConnection: func(context.Context, ConnectionSelectionRequest) (*PreparedConnection, error) {
			if remoteDispatched {
				return nil, localDispatchErr
			}
			return nil, nil
		},
	})
	client.onCompact = func() { remoteDispatched = true }
	err := withActiveTestRun(t, engine, ActiveKindCompaction, func(ctx context.Context, stepID string) error {
		if err := seedMessages(engine, &stepID, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
			return err
		}
		_, _, err := engine.compactNow(ctx, stepID, compactionModeManual, compactionInstructionsInput{}, llm.RetryOrdinary)
		return err
	})
	var checkpointErr *llm.CompactionCheckpointContractError
	if !errors.Is(err, localDispatchErr) || !errors.As(err, &checkpointErr) {
		t.Fatalf("compaction failure = %v, want checkpoint and local dispatch failures", err)
	}
	if len(base.compactionCalls) != 1 || len(base.calls) != 0 {
		t.Fatalf("remote/local compaction calls = %d/%d, want one/zero", len(base.compactionCalls), len(base.calls))
	}
	if records := checkpointRecords(logs); len(records) != 1 {
		t.Fatalf("structured diagnostics = %d, want one", len(records))
	}
}

func newRemoteCompactionFixture(
	t *testing.T,
	compactionError error,
) (*session.Store, *fakeCompactionClient, *Engine) {
	t.Helper()

	store := mustCreateTestSession(t)
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("summary")},
		}},
		compactionErrors: []error{compactionError},
		compactionResponses: []llm.CompactionResponse{{
			OutputItems: []llm.ResponseItem{llm.ResponseItem{
				Type:             llm.ResponseItemTypeCompaction,
				EncryptedContent: textutil.Value("checkpoint"),
			}},
			Usage: llm.Usage{InputTokens: textutil.Value(1_000), OutputTokens: textutil.Value(100), WindowTokens: 200_000, ContextUsage: &llm.ContextUsage{Tokens: 1_000, MeasurementPoint: llm.ContextMeasurementInput}},
		}},
	}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model:          "gpt-6-sol",
		CompactionMode: "native",
	})
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	if err := seedMessages(engine, &activeStepID, steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist compaction input: %v", err)
	}
	restoreStep()
	completeManualEligibilityAgentStep(t, engine)
	return store, client, engine
}

type compactionCallbackClient struct {
	*fakeCompactionClient
	onCompact  func()
	onGenerate func(llm.Request)
}

func (c *compactionCallbackClient) Generate(
	ctx context.Context,
	request llm.Request,
	callbacks llm.StreamCallbacks,
) (llm.Response, error) {
	if observe := c.onGenerate; observe != nil {
		observe(request)
	}
	return c.fakeCompactionClient.Generate(ctx, request, callbacks)
}

func (c *compactionCallbackClient) Compact(ctx context.Context, req llm.CompactionRequest) (llm.CompactionResponse, error) {
	if callback := c.onCompact; callback != nil {
		c.onCompact = nil
		callback()
	}
	return c.fakeCompactionClient.Compact(ctx, req)
}

func assertRemoteCompactionFailureWithoutReplacementOrFallback(
	t *testing.T,
	store *session.Store,
	client *fakeCompactionClient,
	events []Event,
	wantRemoteCalls int,
) {
	t.Helper()
	if !hasEventKind(events, EventCompactionFailed) {
		t.Fatalf("compaction events = %+v, want failed event", events)
	}
	if len(client.compactionCalls) != wantRemoteCalls || len(client.calls) != 0 {
		t.Fatalf(
			"remote/local compaction calls = %d/%d, want %d/zero",
			len(client.compactionCalls),
			len(client.calls),
			wantRemoteCalls,
		)
	}
	recent, readErr := mustMaterializeTestEventLog(t, store).ReadRecentRecords(4)
	if readErr != nil {
		t.Fatalf("read bounded compaction records: %v", readErr)
	}
	for _, record := range recent.Records {
		if _, ok := mustSessionEventPayload(record).(session.HistoryReplacementRecord); ok {
			t.Fatalf("provider failure committed history replacement: %+v", record)
		}
	}
}
