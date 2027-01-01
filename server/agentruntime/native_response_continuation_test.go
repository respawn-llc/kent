package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"core/cli/tui/ongoing"
	"core/internal/testharness/httpclient"
	"core/internal/testharness/pty"
	"core/internal/testharness/pty/analyzer"
	"core/internal/testharness/runtimewirefixture"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	patchtool "core/server/tools/patch"
	"core/shared/config"
	"core/shared/modelcontract"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	"github.com/coder/websocket"
)

func TestNativeMessageBoundaryPromotesNextSourceBeforeAcceptance(t *testing.T) {
	first, second := "First source paragraph.\n\n", "Second source paragraph.\n\n"
	output := []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"type":"message","id":"first","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":%q,"annotations":[]}]}`, first)),
		json.RawMessage(`{"type":"web_search_call","id":"pending-search","status":"completed","action":{"type":"search","query":"sample"}}`),
		json.RawMessage(fmt.Sprintf(`{"type":"message","id":"second","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q,"annotations":[]}]}`, second)),
	}
	ready, release := make(chan struct{}, 1), make(chan struct{})
	client := nativeResponseTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		if _, _, err := socket.Read(t.Context()); err != nil {
			return
		}
		for index, raw := range output {
			preview := raw
			if index == 1 {
				preview = json.RawMessage(`{"type":"web_search_call","id":"pending-search","status":"in_progress","action":{"type":"search","query":"sample"}}`)
			}
			events := []string{fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, index, preview)}
			if index != 1 {
				text := first
				if index == 2 {
					text = second
				}
				events = append(events, fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":%q}`, index, text),
					fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, raw))
			}
			if index == 1 {
				events = append(events, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, raw))
			}
			for _, event := range events {
				if err := socket.Write(t.Context(), websocket.MessageText, []byte(event)); err != nil {
					return
				}
			}
		}
		select {
		case <-release:
		case <-t.Context().Done():
			return
		}
		_ = socket.Write(t.Context(), websocket.MessageText, []byte(fmt.Sprintf(
			`{"type":"response.completed","response":{"id":"response","status":"completed","output":[%s]}}`,
			bytes.Join(nativeBytes(output), []byte(",")))))
	}))
	var terminalOutput bytes.Buffer
	surface := ongoing.NewSurface(&terminalOutput)
	frame := ongoing.FrameInput{Size: ongoing.Size{Width: 80, Height: 30}, Theme: "dark"}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", WebSearchMode: "native", EnabledTools: []toolspec.ID{toolspec.ToolWebSearch},
		OnEvent: func(event Event) {
			apply := func(payload *transcriptpb.Event) {
				if _, err := surface.ApplyTerminalMessage(&transcriptpb.Message{Event: payload}, frame); err != nil {
					t.Error(err)
				}
			}
			switch event.Kind {
			case EventToolCallStarted:
				apply(&transcriptpb.Event{Payload: &transcriptpb.Event_ToolStart{ToolStart: &transcriptpb.ToolStart{
					StepId: *event.StepID, ToolCallId: string(event.ToolCall.ToolCallID), ToolName: event.ToolCall.ToolName,
				}}})
			case EventAssistantDelta:
				phase := transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY
				if event.AssistantDeltaPhase == llm.MessagePhaseFinal {
					phase = transcriptpb.AssistantPhase_ASSISTANT_PHASE_FINAL
				}
				apply(&transcriptpb.Event{Payload: &transcriptpb.Event_AssistantDelta{AssistantDelta: &transcriptpb.AssistantDelta{
					StreamId: event.AssistantTranscriptStreamID.String(), Delta: event.AssistantDelta,
					Phase: phase, OutputIndex: event.AssistantStreamMetadata.OutputIndex,
				}}})
			case EventAssistantSourceComplete:
				source := event.AssistantSource
				apply(&transcriptpb.Event{Payload: &transcriptpb.Event_AssistantSourceComplete{AssistantSourceComplete: &transcriptpb.AssistantStream{
					StreamId: source.StreamID.String(), Text: source.Text,
					Phase:       transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY,
					SourceState: transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE,
				}}})
				if *source.Metadata.OutputIndex == 2 {
					ready <- struct{}{}
				}
			case EventAssistantMessage:
				for _, row := range TranscriptCommittedRowFactsFromEvent(event) {
					if row.Assistant == nil {
						continue
					}
					id := row.Assistant.StreamID.String()
					if row.Assistant.SourceState != AssistantSourceComplete {
						t.Error("native commit lost the completed-source outcome")
					}
					state := transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE
					apply(&transcriptpb.Event{Payload: &transcriptpb.Event_CommittedRow{CommittedRow: &transcriptpb.CommittedRow{
						Row: &transcriptpb.CommittedRow_Assistant{Assistant: &transcriptpb.AssistantRow{
							Text: row.Assistant.Text, StreamId: &id, SourceState: &state,
						}},
					}}})
				}
			}
		},
	})
	done := make(chan error, 1)
	go func() { _, err := engine.SubmitUserMessage(t.Context(), "answer"); done <- err }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("message boundary did not release source before response acceptance")
	}
	hydration := hydrationSnapshot(t, engine)
	if len(hydration.ActiveAssistants) == 0 {
		t.Fatal("source-complete awaiting acceptance was missing from hydration")
	}
	for _, source := range hydration.ActiveAssistants {
		if source.SourceState != AssistantSourceComplete {
			t.Fatal("hydration did not retain completed source lifecycle")
		}
	}
	assertOnce := func() {
		t.Helper()
		terminal, err := analyzer.NewStream(pty.MustDimensions(frame.Size.Height, frame.Size.Width))
		if err != nil {
			t.Fatal(err)
		}
		if err := terminal.Feed(terminalOutput.Bytes()); err != nil {
			t.Fatal(err)
		}
		screen, err := terminal.ScreenSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{first, second} {
			if strings.Count(screen.RenderText(), strings.TrimSpace(source)) != 1 {
				t.Fatal("source did not emit exactly once")
			}
		}
	}
	assertOnce()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertOnce()
}

func nativeResponsesSocketHandler(t *testing.T, respond func(json.RawMessage) []string) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		for {
			_, raw, err := socket.Read(t.Context())
			if err != nil {
				return
			}
			for _, event := range respond(raw) {
				if err := socket.Write(t.Context(), websocket.MessageText, []byte(event)); err != nil {
					return
				}
			}
		}
	})
}

func nativeResponseTestClient(t *testing.T, handler http.Handler) llm.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := llm.ResolveConnectionVariant(config.ProviderConnection{Protocol: config.ConnectionResponses, Endpoint: textutil.Value("https://api.openai.com/v1")})
	if err != nil {
		t.Fatal(err)
	}
	client, err := llm.NewProviderClient(llm.ProviderClientOptions{
		Registration: registration, Auth: transportStaticAuth{},
		HTTPClient:          &http.Client{Transport: httpclient.NewURLRewriteTransport(target, server.Client().Transport, "")},
		ContextWindowTokens: 200_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestNativeThinkingStatusDoesNotBecomeTranscriptHistory(t *testing.T) {
	for _, body := range []string{"", "Reasoning body"} {
		t.Run(fmt.Sprintf("body=%t", body != ""), func(t *testing.T) {
			prefix, suffix := "**Transient", " status**"
			if body != "" {
				suffix += "\n\n" + body
			}
			summary := prefix + suffix
			reasoning := fmt.Sprintf(`{"type":"reasoning","id":"status-reasoning","summary":[{"type":"summary_text","text":%q}],"encrypted_content":"opaque"}`, summary)
			answer := `{"type":"message","id":"status-answer","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}`
			client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(json.RawMessage) []string {
				return []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"status-reasoning","summary":[]}}`,
					fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"item_id":"status-reasoning","delta":%q}`, prefix),
					fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"item_id":"status-reasoning","delta":%q}`, suffix),
					fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, reasoning),
					fmt.Sprintf(`{"type":"response.output_item.done","output_index":1,"item":%s}`, answer),
					fmt.Sprintf(`{"type":"response.completed","response":{"id":"status-response","status":"completed","output":[%s,%s]}}`, reasoning, answer),
				}
			}))
			var statusDelivered bool
			var committed []TranscriptCommittedRowFact
			store := mustCreateFileTestSession(t)
			engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
				Model: "gpt-6-sol",
				OnEvent: func(event Event) {
					if event.ReasoningDelta != nil && event.ReasoningDelta.CurrentStatus != nil {
						statusDelivered = true
					}
					committed = append(committed, TranscriptCommittedRowFactsFromEvent(event)...)
				},
			})
			if _, err := engine.SubmitUserMessage(t.Context(), "finish"); err != nil {
				t.Fatal(err)
			}
			assertReasoning := func(rows []TranscriptCommittedRowFact) {
				t.Helper()
				count := 0
				for _, row := range rows {
					if row.ReasoningTrace != nil {
						count++
						if row.ReasoningTrace.Text != body {
							t.Fatalf("reasoning contains thinking status: %q", row.ReasoningTrace.Text)
						}
					}
				}
				want := 0
				if body != "" {
					want = 1
				}
				if count != want {
					t.Fatalf("reasoning rows = %d, want %d", count, want)
				}
			}
			if !statusDelivered {
				t.Fatal("thinking status was not delivered to the live status line")
			}
			assertReasoning(committed)
			assertReasoning(mustNewestTranscriptFacts(t, engine))
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
			assertReasoning(mustNewestTranscriptFacts(t, reopened))
		})
	}
}

func TestEmptyNativeFinalPublishesCommittedRowsOnce(t *testing.T) {
	output := `[{"type":"reasoning","id":"reasoning-empty-final","summary":[{"type":"summary_text","text":"Finished"}],"encrypted_content":"opaque"},{"type":"message","id":"empty-final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"","annotations":[]}]}]`
	var calls atomic.Int32
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(json.RawMessage) []string {
		if calls.Add(1) > 1 {
			return []string{`{"type":"response.completed","response":{"id":"next-response","status":"completed","output":[{"type":"message","id":"next-final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}]}}`}
		}
		return []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"reasoning-empty-final","summary":[]}}`,
			`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"Finished"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"reasoning-empty-final","summary":[{"type":"summary_text","text":"Finished"}],"encrypted_content":"opaque"}}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"empty-final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"","annotations":[]}]}}`,
			fmt.Sprintf(`{"type":"response.completed","response":{"id":"empty-final-response","status":"completed","output":%s}}`, output),
		}
	}))
	seen := make(map[transcript.CommittedRowLocator]bool)
	store := mustCreateTestSession(t)
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model:        "gpt-6-sol",
		EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
		OnEvent: func(event Event) {
			for _, row := range TranscriptCommittedRowFactsFromEvent(event) {
				if seen[row.Locator] {
					t.Errorf("committed row published twice: %+v", row.Locator)
				}
				seen[row.Locator] = true
			}
		},
	})
	if _, err := engine.ApplyGoal(t.Context(), CurrentGoalSet{Objective: "finish", Actor: session.GoalActorUser}, GoalPreserveRuntime); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "finish"); err != nil {
		t.Fatal(err)
	}
	if len(seen) == 0 {
		t.Fatal("no committed rows delivered")
	}
}

func TestAcceptedNativeAnswerContinuesWithoutReconstruction(t *testing.T) {
	t.Parallel()
	native := json.RawMessage(`{"type":"message","id":"msg_native","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":"<answer>&","annotations":[]}]}`)
	var calls atomic.Int32
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(raw json.RawMessage) []string {
		if calls.Add(1) == 2 {
			var create struct {
				Input    []json.RawMessage `json:"input"`
				Previous *string           `json:"previous_response_id"`
			}
			if err := json.Unmarshal(raw, &create); err != nil {
				t.Error(err)
			}
			if create.Previous == nil || *create.Previous != "resp_native" || len(create.Input) != 1 {
				t.Errorf("accepted answer was retransmitted rather than continued: %s", raw)
			}
		}
		return []string{fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, native), fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_native","status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, native)}
	}))
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if _, err := engine.SubmitUserMessage(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	assertNative := func(engine *Engine) {
		t.Helper()
		request := buildActiveTurnRequestForTest(t, engine, nil, true)
		for _, item := range request.Items {
			if item.Role != nil && *item.Role == llm.RoleAssistant && item.Content != nil && *item.Content == "<answer>&" {
				if !bytes.Equal(item.Raw, native) {
					t.Fatalf("accepted output reconstructed:\n got %s\nwant %s", item.Raw, native)
				}
				return
			}
		}
		t.Fatal("accepted native answer missing from prepared context")
	}
	assertNative(engine)
	if _, err := engine.SubmitUserMessage(t.Context(), "next human turn"); err != nil {
		t.Fatal(err)
	}
	assertNative(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	assertNative(reopened)
}

func TestAcceptedNativeReasoningToolOutputSurvivesResultsAndReload(t *testing.T) {
	t.Parallel()
	native := []json.RawMessage{
		json.RawMessage(`{"type":"reasoning","id":"rs_native","summary":[{"type":"summary_text","text":"<plan>&"}],"encrypted_content":"opaque_ciphertext"}`),
		json.RawMessage(`{"type":"future_provider_item","id":"opaque_native","data":{"text":"<opaque>&"}}`),
		json.RawMessage(`{"type":"function_call","id":"item_native","call_id":"call_native","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}","status":"completed"}`),
		json.RawMessage(`{"type":"message","id":"after_call","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"after the call","annotations":[]}]}`),
	}
	var calls atomic.Int32
	var toolResults atomic.Int32
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(raw json.RawMessage) []string {
		var request struct {
			Input    []json.RawMessage `json:"input"`
			Previous *string           `json:"previous_response_id"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Error(err)
			return nil
		}
		var events []string
		output := bytes.Join(nativeBytes(native), []byte(","))
		if calls.Add(1) > 1 {
			for _, raw := range request.Input {
				var item struct {
					ID     string `json:"id"`
					Type   string `json:"type"`
					CallID string `json:"call_id"`
				}
				if err := json.Unmarshal(raw, &item); err != nil {
					t.Error(err)
				}
				if item.Type == "function_call_output" && item.CallID == "call_native" {
					toolResults.Add(1)
				}
			}
			if request.Previous == nil || *request.Previous != "resp_native" || len(request.Input) != 1 {
				t.Errorf("tool continuation retransmitted provider output: %s", raw)
			}
			output = []byte(`{"type":"message","id":"msg_final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}`)
		} else {
			events = append(events,
				fmt.Sprintf(`{"type":"response.output_item.added","output_index":2,"item":%s}`, native[2]),
				fmt.Sprintf(`{"type":"response.output_item.added","output_index":3,"item":%s}`, native[3]),
				`{"type":"response.output_text.delta","output_index":3,"delta":"after the call"}`)
		}
		var finalized []json.RawMessage
		if err := json.Unmarshal(append(append([]byte("["), output...), ']'), &finalized); err != nil {
			t.Fatal(err)
		}
		for index, item := range finalized {
			events = append(events, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, item))
		}
		return append(events, fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_native","status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, output))
	}))
	store := mustCreateFileTestSession(t)
	registry := newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}})
	var startedCalls []TranscriptLiveToolStart
	var streamedCommentary bool
	cfg := Config{Model: "gpt-6-sol", EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
		OnEvent: func(event Event) {
			if event.Kind == EventAssistantDelta && event.AssistantStreamMetadata != nil && event.AssistantStreamMetadata.OutputIndex != nil && *event.AssistantStreamMetadata.OutputIndex == 3 {
				streamedCommentary = true
			}
			if event.Kind == EventToolCallStarted && event.ToolCall != nil {
				startedCalls = append(startedCalls, *event.ToolCall)
			}
		},
	}
	engine := mustNewTestEngine(t, store, client, registry, cfg)
	if _, err := engine.SubmitUserMessage(t.Context(), "use the tool"); err != nil {
		t.Fatal(err)
	}
	if toolResults.Load() != 1 {
		t.Fatalf("actual tool results sent = %d", toolResults.Load())
	}
	if !streamedCommentary {
		t.Fatal("eligible commentary waited for local call acceptance")
	}
	if len(startedCalls) != 1 || startedCalls[0].OutputIndex == nil || *startedCalls[0].OutputIndex != 2 {
		t.Fatalf("local tool start lost its native position: %+v", startedCalls)
	}
	records, err := sessiontest.CollectRecords(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		payload, err := record.Payload()
		if err != nil {
			t.Fatal(err)
		}
		if local, ok := payload.(session.LocalEntryRecord); ok && local.Role == "reasoning" {
			t.Fatal("native reasoning was saved again as a local text entry")
		}
	}
	assertNative := func(engine *Engine) {
		t.Helper()
		next := 0
		for _, item := range buildActiveTurnRequestForTest(t, engine, nil, true).Items {
			if next < len(native) && bytes.Equal(item.Raw, native[next]) {
				if item.Type == llm.ResponseItemTypeReasoning && (item.Attribution == nil || item.Attribution.Type == nil || *item.Attribution.Type != modelcontract.ReasoningTypeOpenAI) {
					t.Fatal("native reasoning lost its producing-provider attribution")
				}
				next++
			}
		}
		if next != len(native) {
			t.Fatalf("prepared context retained %d/%d native items", next, len(native))
		}
	}
	assertNative(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, registry, cfg)
	assertNative(reopened)
}

func nativeBytes(items []json.RawMessage) [][]byte {
	result := make([][]byte, len(items))
	for i, item := range items {
		result[i] = item
	}
	return result
}

func TestNativeCustomPatchExecutesOnceAndReplaysToGrokAfterReload(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	patch, err := patchtool.New(tools.FileAccessPolicyConfig{Context: runtimewirefixture.FilesystemContext(t, workspace)})
	if err != nil {
		t.Fatal(err)
	}
	patchInput := "*** Begin Patch\n*** Add File: marker.txt\n+marker\n*** End Patch\n"
	raw, err := json.Marshal(map[string]any{
		"type": "custom_tool_call", "id": "patch_item", "call_id": "patch_call",
		"name": "patch", "input": patchInput,
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var started atomic.Int32
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(create json.RawMessage) []string {
		if calls.Add(1) == 1 {
			return runtimeCompletedResponseEvents([]byte("[" + string(raw) + "]"))
		}
		var request struct {
			Input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			} `json:"input"`
		}
		if err := json.Unmarshal(create, &request); err != nil {
			t.Error(err)
		}
		if len(request.Input) != 1 || request.Input[0].Type != "custom_tool_call_output" || request.Input[0].CallID != "patch_call" {
			t.Errorf("custom patch continuation lost its single result: %s", create)
		}
		return runtimeFinalAnswerEvents("done")
	}))
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, client,
		newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolPatch, Handler: patch}),
		Config{Model: "gpt-6-sol", TranscriptWorkingDir: workspace, EnabledTools: []toolspec.ID{toolspec.ToolPatch}, OnEvent: func(event Event) {
			if event.Kind == EventToolCallStarted && event.ToolCall != nil && event.ToolCall.ToolCallID == "patch_call" {
				started.Add(1)
			}
		}})
	if _, err := engine.SubmitUserMessage(t.Context(), "patch"); err != nil {
		t.Fatal(err)
	}
	if started.Load() != 1 || calls.Load() != 2 {
		t.Fatalf("custom patch starts=%d requests=%d", started.Load(), calls.Load())
	}
	marker, err := os.ReadFile(filepath.Join(workspace, "marker.txt"))
	if err != nil || string(marker) != "marker\n" {
		t.Fatalf("custom patch effect=%q err=%v", marker, err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	var grokCalls atomic.Int32
	grok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grokCalls.Add(1)
		var request struct {
			Input []json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var foundCall, foundOutput bool
		for _, input := range request.Input {
			var item struct {
				Type   string `json:"type"`
				ID     string `json:"id"`
				CallID string `json:"call_id"`
				Input  string `json:"input"`
			}
			if err := json.Unmarshal(input, &item); err != nil {
				t.Error(err)
				continue
			}
			if item.CallID != "patch_call" {
				continue
			}
			switch item.Type {
			case "custom_tool_call":
				foundCall = item.ID == "patch_item" && item.Input == patchInput && bytes.Equal(input, raw)
			case "custom_tool_call_output":
				foundOutput = true
			}
		}
		if !foundCall || !foundOutput {
			t.Errorf("Grok replay lost native custom call identity or result: %s", request.Input)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range runtimeFinalAnswerEvents("continued") {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}))
	t.Cleanup(grok.Close)
	target, err := url.Parse(grok.URL)
	if err != nil {
		t.Fatal(err)
	}
	registration, err := llm.ResolveConnectionVariant(config.ProviderConnection{Protocol: config.ConnectionGrokCLIProxy})
	if err != nil {
		t.Fatal(err)
	}
	grokClient, err := llm.NewProviderClient(llm.ProviderClientOptions{
		Registration: registration, Auth: transportStaticAuth{},
		HTTPClient:          &http.Client{Transport: httpclient.NewURLRewriteTransport(target, grok.Client().Transport, "")},
		ContextWindowTokens: 256_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), grokClient, newTestToolRegistry(t),
		Config{Model: "grok-4.7", TranscriptWorkingDir: workspace, EnabledTools: []toolspec.ID{toolspec.ToolPatch}})
	if _, err := reopened.SubmitUserMessage(t.Context(), "continue on Grok"); err != nil {
		t.Fatal(err)
	}
	if grokCalls.Load() != 1 {
		t.Fatalf("Grok requests = %d, want 1", grokCalls.Load())
	}
}

func TestStopCancelsResponsesSocketRetry(t *testing.T) {
	withGenerateRetryDelays(t, []time.Duration{0})
	retrying := make(chan struct{})
	disconnected := make(chan struct{})
	var openings atomic.Int32
	client := nativeResponseTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		if _, _, err := socket.Read(t.Context()); err != nil {
			return
		}
		if openings.Add(1) == 1 {
			_ = socket.Write(t.Context(), websocket.MessageText, []byte(`{"type":"error","status":503,"error":{"code":"server_error","message":"retry"}}`))
			return
		}
		close(retrying)
		_, _, err = socket.Read(t.Context())
		if err == nil {
			t.Error("retry socket did not terminate")
		}
		close(disconnected)
	}))
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	result := make(chan error, 1)
	go func() {
		_, err := engine.SubmitUserMessage(t.Context(), "retry then stop")
		result <- err
	}()
	select {
	case <-retrying:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	if interrupted, err := engine.TryInterruptActiveRun(); err != nil || !interrupted {
		t.Fatalf("retry live Stop interrupted=%t err=%v", interrupted, err)
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("retry Stop result = %v", err)
	}
	<-disconnected
}

func TestNativeStreamOnlyReasoningRemainsReadableAfterReload(t *testing.T) {
	t.Parallel()
	native := json.RawMessage(`{"type":"reasoning","id":"rs_empty","summary":[],"encrypted_content":"opaque"}`)
	answer := json.RawMessage(`{"type":"message","id":"msg_answer","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}`)
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(json.RawMessage) []string {
		return []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_empty","summary":[]}}`,
			`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"item_id":"rs_empty","delta":"visual only"}`,
			fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, native),
			fmt.Sprintf(`{"type":"response.output_item.done","output_index":1,"item":%s}`, answer),
			fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_empty","status":"completed","output":[%s,%s]}}`, native, answer),
		}
	}))
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if _, err := engine.SubmitUserMessage(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	check := func(engine *Engine) {
		t.Helper()
		mustEngineNewestSegmentPage(t, engine)
		var reasoning []llm.ResponseItem
		for _, item := range buildActiveTurnRequestForTest(t, engine, nil, true).Items {
			if item.Type == llm.ResponseItemTypeReasoning {
				reasoning = append(reasoning, item)
			}
		}
		if len(reasoning) != 1 || !bytes.Equal(reasoning[0].Raw, native) {
			t.Fatalf("stream-only summary changed native API input: %+v", reasoning)
		}
	}
	check(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	check(mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"}))
}

func TestNativeLeadingWhitespacePresentationSurvivesReload(t *testing.T) {
	t.Parallel()
	output := []json.RawMessage{
		json.RawMessage(`{"type":"message","id":"msg_first","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"\n\nHello world","annotations":[]}]}`),
		json.RawMessage(`{"type":"message","id":"msg_second","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"\n  unchanged","annotations":[]}]}`),
	}
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(json.RawMessage) []string {
		return []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_first","role":"assistant","phase":"commentary","content":[]}}`,
			`{"type":"response.output_text.delta","output_index":0,"delta":"\n\nHello"}`,
			`{"type":"response.output_text.delta","output_index":0,"delta":" world"}`,
			fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, output[0]),
			fmt.Sprintf(`{"type":"response.output_item.done","output_index":1,"item":%s}`, output[1]),
			fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_whitespace","status":"completed","output":[%s]}}`, bytes.Join(nativeBytes(output), []byte(","))),
		}
	}))
	store := mustCreateFileTestSession(t)
	var streamed string
	surface := ongoing.NewSurface(&bytes.Buffer{})
	frame := ongoing.FrameInput{Size: ongoing.Size{Width: 80, Height: 24}}
	apply := func(event *transcriptpb.Event) {
		t.Helper()
		if _, err := surface.ApplyTerminalMessage(&transcriptpb.Message{Event: event}, frame); err != nil {
			t.Fatal(err)
		}
	}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", OnEvent: func(event Event) {
			if event.Kind == EventAssistantDelta {
				streamed += event.AssistantDelta
				apply(&transcriptpb.Event{Payload: &transcriptpb.Event_AssistantDelta{AssistantDelta: &transcriptpb.AssistantDelta{
					StreamId: event.AssistantTranscriptStreamID.String(), Delta: event.AssistantDelta,
					Phase: transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY,
				}}})
			}
			for _, row := range TranscriptCommittedRowFactsFromEvent(event) {
				if row.Assistant != nil && row.Assistant.StreamID != nil {
					id := row.Assistant.StreamID.String()
					apply(&transcriptpb.Event{Payload: &transcriptpb.Event_CommittedRow{CommittedRow: &transcriptpb.CommittedRow{
						Row: &transcriptpb.CommittedRow_Assistant{Assistant: &transcriptpb.AssistantRow{
							StreamId: &id, Text: row.Assistant.Text, Phase: transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY,
						}},
					}}})
				}
			}
		},
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	check := func(engine *Engine) {
		t.Helper()
		var answers []string
		for _, row := range TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, engine).Snapshot) {
			if row.Assistant != nil {
				answers = append(answers, row.Assistant.Text)
			}
		}
		if !reflect.DeepEqual(answers, []string{streamed, "\n  unchanged"}) {
			t.Fatalf("native per-item display changed streamed prefix or unstreamed whitespace: %q", answers)
		}
		next := 0
		for _, item := range buildActiveTurnRequestForTest(t, engine, nil, true).Items {
			if next < len(output) && bytes.Equal(item.Raw, output[next]) {
				next++
			}
		}
		if next != len(output) {
			t.Fatal("presentation changed native API bytes")
		}
	}
	check(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	check(mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"}))
}

func TestNativeOutputPresentationKeepsInterleavedHostedCalls(t *testing.T) {
	t.Parallel()
	output := []json.RawMessage{
		json.RawMessage(`{"type":"message","id":"before","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"before","annotations":[]}]}`),
		json.RawMessage(`{"type":"reasoning","id":"rs_middle","summary":[{"type":"summary_text","text":"consider search"}]}`),
		json.RawMessage(`{"type":"web_search_call","id":"search_native","status":"completed","action":{"type":"search","query":"sample"}}`),
		json.RawMessage(`{"type":"message","id":"after","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"after","annotations":[]}]}`),
		json.RawMessage(`{"type":"message","id":"final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"final","annotations":[]}]}`),
	}
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(json.RawMessage) []string {
		var events []string
		for index, item := range output {
			events = append(events, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, item))
		}
		return append(events, fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_ordered","status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, bytes.Join(nativeBytes(output), []byte(","))))
	}))
	store := mustCreateFileTestSession(t)
	cfg := Config{Model: "gpt-6-sol", WebSearchMode: "native", EnabledTools: []toolspec.ID{toolspec.ToolWebSearch}}
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), cfg)
	if _, err := engine.SubmitUserMessage(t.Context(), "search"); err != nil {
		t.Fatal(err)
	}
	assertOrder := func(engine *Engine) {
		t.Helper()
		var actual []string
		snapshot := mustEngineNewestSegmentPage(t, engine).Snapshot
		for _, entry := range snapshot.Entries {
			if entry.Role == "assistant" {
				actual = append(actual, entry.Text)
			} else if entry.Role == "reasoning" {
				actual = append(actual, "reasoning")
			} else if entry.ToolCallID == "search_native" && entry.Role == "tool_call" {
				actual = append(actual, string(entry.ToolCallID))
			}
		}
		if !reflect.DeepEqual(actual, []string{"before", "reasoning", "search_native", "after", "final"}) {
			t.Fatalf("provider item presentation order changed: %v", actual)
		}
		var committedOrder []string
		for _, row := range TranscriptCommittedRowFactsFromSnapshot(snapshot) {
			if row.Assistant != nil {
				committedOrder = append(committedOrder, row.Assistant.Text)
			} else if row.Tool != nil {
				committedOrder = append(committedOrder, string(row.Tool.ToolCallID))
			} else if row.ReasoningTrace != nil {
				committedOrder = append(committedOrder, "reasoning")
			}
		}
		if !reflect.DeepEqual(committedOrder, actual) {
			t.Fatalf("client-facing committed projection changed native order: %v", committedOrder)
		}
		items := buildActiveTurnRequestForTest(t, engine, nil, true).Items
		next := 0
		for _, item := range items {
			if next < len(output) && bytes.Equal(item.Raw, output[next]) {
				next++
			}
		}
		if next != len(output) {
			t.Fatalf("native output retained %d/%d ordered items", next, len(output))
		}
	}
	assertOrder(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), cfg)
	assertOrder(reopened)
}

func TestAcceptedInvisibleNativeOutputContinuesWithoutVisibleRows(t *testing.T) {
	t.Parallel()
	opaque := json.RawMessage(`{"type":"future_provider_item","id":"invisible_native","data":"<opaque>&"}`)
	final := json.RawMessage(`{"type":"message","id":"final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}`)
	var calls atomic.Int32
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(raw json.RawMessage) []string {
		output := opaque
		turn := calls.Add(1)
		if turn > 1 {
			var request struct {
				Input    []json.RawMessage `json:"input"`
				Previous *string           `json:"previous_response_id"`
			}
			if err := json.Unmarshal(raw, &request); err != nil {
				t.Error(err)
			}
			if request.Previous == nil || *request.Previous != "resp_native" || len(request.Input) != 0 {
				t.Errorf("invisible native output not retained in provider prefix: %s", raw)
			}
			output = final
		}
		return []string{fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, output), fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_native","status":"completed","output":[%s],"end_turn":%t,"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, output, turn > 1)}
	}))
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if _, err := engine.SubmitUserMessage(t.Context(), "continue"); err != nil {
		t.Fatal(err)
	}
	assertInvisible := func(engine *Engine) {
		t.Helper()
		items := buildActiveTurnRequestForTest(t, engine, nil, true).Items
		if !slices.ContainsFunc(items, func(item llm.ResponseItem) bool { return bytes.Equal(item.Raw, opaque) }) {
			t.Fatal("invisible native output was not saved")
		}
		var assistantRows int
		for _, row := range TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, engine).Snapshot) {
			if row.Assistant != nil {
				assistantRows++
			}
		}
		if assistantRows != 1 {
			t.Fatalf("invisible output created an assistant row: %d", assistantRows)
		}
	}
	assertInvisible(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	assertInvisible(reopened)
}

func TestNativeStreamingKeepsMessageIdentityAcrossHostedCalls(t *testing.T) {
	t.Parallel()
	output := []json.RawMessage{
		json.RawMessage(`{"type":"message","id":"before","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"before complete","annotations":[]}]}`),
		json.RawMessage(`{"type":"web_search_call","id":"search_native","status":"completed","action":{"type":"search","query":"sample"}}`),
		json.RawMessage(`{"type":"message","id":"after","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"after","annotations":[]}]}`),
		json.RawMessage(`{"type":"message","id":"final","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"final","annotations":[]}]}`),
	}
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(json.RawMessage) []string {
		var events []string
		for index, raw := range output {
			events = append(events, fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, index, raw))
			var item struct {
				Type    string `json:"type"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				t.Error(err)
			}
			if item.Type == "message" {
				text := item.Content[0].Text
				if index == 0 {
					text = "before"
				}
				delta, err := json.Marshal(text)
				if err != nil {
					t.Error(err)
				}
				events = append(events, fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":%s}`, index, delta))
			}
			if index == 0 {
				continue
			}
			if index == 2 {
				events = append(events, `{"type":"response.output_text.delta","output_index":0,"delta":" complete"}`,
					fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, output[0]))
			}
			events = append(events, fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, raw))
		}
		return append(events, fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_streamed","status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`, bytes.Join(nativeBytes(output), []byte(","))))
	}))
	var events []Event
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
		Model: "gpt-6-sol", WebSearchMode: "native", EnabledTools: []toolspec.ID{toolspec.ToolWebSearch},
		OnEvent: func(event Event) { events = append(events, event) },
	})
	if _, err := engine.SubmitUserMessage(t.Context(), "search"); err != nil {
		t.Fatal(err)
	}
	var streams []string
	var timeline []EventKind
	var acceptedRows []TranscriptCommittedRowFact
	for _, event := range events {
		if event.Kind == EventAssistantMessage && event.Message.NativeResponse != nil {
			acceptedRows = append(acceptedRows, TranscriptCommittedRowFactsFromEvent(event)...)
		}
		if event.Kind == EventAssistantDelta {
			if event.AssistantTranscriptStreamID == nil {
				t.Fatal("assistant delta has no stream identity")
			}
			streams = append(streams, event.AssistantTranscriptStreamID.String())
			timeline = append(timeline, event.Kind)
		} else if event.Kind == EventToolCallStarted && event.ToolCall != nil && event.ToolCall.ToolCallID == "search_native" {
			timeline = append(timeline, event.Kind)
		}
	}
	if len(streams) != 4 || streams[0] != streams[2] || streams[0] == streams[1] || streams[1] == streams[3] || streams[0] == streams[3] {
		t.Fatalf("separate provider messages share a streaming identity: %v", streams)
	}
	if len(timeline) < 4 || timeline[0] != EventAssistantDelta || timeline[1] != EventToolCallStarted || timeline[2] != EventAssistantDelta {
		t.Fatalf("hosted call moved out of provider streaming order: %v", timeline)
	}
	if len(acceptedRows) != len(output) {
		t.Fatalf("accepted native response delivered %d of %d visible items before result delivery", len(acceptedRows), len(output))
	}
	if acceptedRows[0].ToolCall == nil || acceptedRows[0].ToolCall.ToolCallID != "search_native" {
		t.Fatal("accepted native call lost its finalized arrival slot")
	}
	for rowIndex, streamIndex := range []int{0, 1, 3} {
		row := acceptedRows[rowIndex+1]
		if row.Assistant == nil || row.Assistant.StreamID == nil || row.Assistant.StreamID.String() != streams[streamIndex] {
			t.Fatalf("arrival-position row %d lost its live message identity", rowIndex+1)
		}
	}
	for _, event := range events {
		if event.Kind != EventAssistantMessage || event.Message.NativeResponse == nil {
			continue
		}
		record := event.Message.NativeResponse.Record()
		for index, want := range []json.RawMessage{output[1], output[0], output[2], output[3]} {
			if !bytes.Equal(record.Items[index], want) {
				t.Fatalf("native item %d was not saved in finalization arrival order", index)
			}
		}
	}
	var resultLocator *TranscriptCommittedRowFact
	for _, event := range events {
		if event.Kind != EventToolCallCompleted {
			continue
		}
		for _, row := range TranscriptCommittedRowFactsFromEvent(event) {
			if row.Tool != nil && row.Tool.ToolCallID == "search_native" {
				resultLocator = &row
			}
		}
	}
	if resultLocator == nil || resultLocator.Locator != acceptedRows[0].Locator {
		t.Fatal("native result did not update its accepted call's locator")
	}
}

func TestNativeHostedSearchContinuesWithoutFunctionOutput(t *testing.T) {
	search := json.RawMessage(`{"type":"web_search_call","id":"ws_0313da9b2982b984016ae34b10012887d296d9492dbd73b558","status":"completed","action":{"type":"search","query":"example"}}`)
	local := json.RawMessage(`{"type":"function_call","id":"local-item","call_id":"local-call","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"}`)
	final := json.RawMessage(`{"type":"message","id":"final-hosted","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done","annotations":[]}]}`)
	var requests atomic.Int32
	client := nativeResponseTestClient(t, nativeResponsesSocketHandler(t, func(raw json.RawMessage) []string {
		var request struct {
			Input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			} `json:"input"`
		}
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Error(err)
			return nil
		}
		for _, item := range request.Input {
			if item.Type == "function_call_output" && item.CallID == "ws_0313da9b2982b984016ae34b10012887d296d9492dbd73b558" {
				return []string{`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"invalid_request_error","message":"No matching function call"}}`}
			}
		}
		if requests.Add(1) == 1 {
			return []string{fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, search), fmt.Sprintf(`{"type":"response.output_item.done","output_index":1,"item":%s}`, local), `{"type":"response.completed","response":{"id":"hosted-first","output":[]}}`}
		}
		return []string{fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":%s}`, final), `{"type":"response.completed","response":{"id":"hosted-final","output":[]}}`}
	}))
	store := mustCreateFileTestSession(t)
	config := Config{Model: "gpt-6-sol", WebSearchMode: "native", EnabledTools: []toolspec.ID{toolspec.ToolWebSearch, toolspec.ToolExecCommand}}
	registry := newTestToolRegistry(t, tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: fakeTool{name: toolspec.ToolExecCommand}})
	engine := mustNewTestEngine(t, store, client, registry, config)
	if _, err := engine.SubmitUserMessage(t.Context(), "search and inspect"); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("hosted/local continuation requests=%d", requests.Load())
	}
	check := func(engine *Engine) {
		items := buildActiveTurnRequestForTest(t, engine, nil, true).Items
		var searches, localResults int
		for _, item := range items {
			if bytes.Equal(item.Raw, search) {
				searches++
			}
			if item.Type == llm.ResponseItemTypeFunctionCallOutput {
				if item.CallID != nil && *item.CallID == "ws_0313da9b2982b984016ae34b10012887d296d9492dbd73b558" {
					t.Fatal("hosted search acquired a local function output")
				}
				if item.CallID != nil && *item.CallID == "local-call" {
					localResults++
				}
			}
		}
		if searches != 1 || localResults != 1 {
			t.Fatalf("searches=%d local results=%d", searches, localResults)
		}
	}
	check(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, registry, config)
	check(reopened)
	if _, err := reopened.SubmitUserMessage(t.Context(), "continue after reload"); err != nil {
		t.Fatal(err)
	}
}
