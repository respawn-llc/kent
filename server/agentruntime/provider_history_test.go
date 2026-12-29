package runtime

import (
	"encoding/json"
	"reflect"
	"testing"

	"core/server/llm"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func TestProviderHistoryTokenEstimateMatchesDispatch(t *testing.T) {
	chat := newChatStoreWithCWD(t.TempDir())
	var estimator llm.TokenEstimator = llm.OpenAITokenEstimator{}
	chat.bindTokenEstimator(estimator)
	check := func(stage string) {
		t.Helper()
		items := chat.SnapshotItems()
		want := llm.EstimateItemsTokens(estimator, items)
		for range 2 {
			if got := chat.EstimatedProviderTokens(); got != want {
				t.Fatalf("%s: got %d tokens, want %d", stage, got, want)
			}
		}
	}
	add := func(msg llm.Message) {
		t.Helper()
		if err := chat.AppendMessage(nil, msg, nil); err != nil {
			t.Fatal(err)
		}
	}
	call := func(id runtimeids.ToolCallID) llm.ToolCall {
		return llm.ToolCall{ID: id, Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{}`)}
	}
	complete := func(id runtimeids.ToolCallID, out string) {
		chat.RecordStoredToolCompletion(storedToolCompletion{Result: tools.Result{CallID: id, Name: toolspec.ToolExecCommand, Output: json.RawMessage(out)}})
	}
	materialize := func(id runtimeids.ToolCallID, output string) {
		add(llm.Message{Role: llm.RoleTool, ToolCallID: &id, Content: &output})
	}
	check("empty")
	add(llm.Message{Role: llm.RoleUser, Content: textutil.Value("check the latest build log.")})
	check("user")
	complete("second", `"restored"`)
	check("completion before call")
	add(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call("first"), call("second")}})
	check("parallel calls")
	complete("first", `"ok"`)
	check("synthesized")
	complete("first", `"longer synthetic output"`)
	check("replaced completion")
	materialize("first", `"materialized"`)
	check("partial materialization")
	materialize("second", `"restored"`)
	check("materialized")
	estimator = llm.GrokTokenEstimator{}
	chat.bindTokenEstimator(estimator)
	check("rebind")
	history := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("summary")}})
	chat.ReplaceHistoryAtCommittedEntryStart(nil, history, nil, nil)
	check("replacement")
	add(llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("ready")})
	check("appended after replacement")
	chat.AppendConfigurationItem(llm.ResponseItem{Type: llm.ResponseItemTypeConfigurationUpdate, ConfigurationEffort: textutil.Value("high")})
	check("configuration")
	chat.BeginGeneration(nil, 0, nil)
	check("empty generation")
	chat.prepareGeneration(history, nil, nil)
	check("generation")
	chat.prepareGeneration(llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("preparing a longer replacement generation")}}), nil, nil)
	check("generation replaced in place")
	chat.ReplaceHistoryAtCommittedEntryStart(nil, llm.ItemsFromMessages([]llm.Message{{
		Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call("one"), call("two")},
	}}), nil, nil)
	complete("one", `"first"`)
	complete("two", `"second"`)
	check("checkpoint with two pending outputs")
	materialize("two", `"accepted"`)
	add(llm.Message{Role: llm.RoleUser, Content: textutil.Value("continue")})
	check("outputs across checkpoint boundary")
	items, boundary := chat.SnapshotRequestItems()
	if len(items) != 5 || boundary == nil || *boundary != 2 ||
		items[2].CallID == nil || *items[2].CallID != "two" ||
		items[3].CallID == nil || *items[3].CallID != "one" {
		t.Fatalf("wrong cross-boundary output order: %+v", items)
	}
	if dangling := chat.danglingToolCalls(); len(dangling) != 0 {
		t.Fatalf("unexpected missing outputs: %+v", dangling)
	}
}

func TestProviderHistorySnapshotOwnershipAndOrdering(t *testing.T) {
	chat := newChatStoreWithCWD(t.TempDir())
	callID := runtimeids.ToolCallID("a")
	calls := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: callID, Name: "read", Input: json.RawMessage(`{}`)}}}})
	chat.ReplaceHistoryAtCommittedEntryStart(nil, calls, nil, nil)
	output := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleTool, ToolCallID: &callID, Content: textutil.Value(`"result"`)}})
	chat.RecordStoredToolCompletion(storedToolCompletion{Result: tools.Result{CallID: callID}, ProviderItems: output})
	items, boundary := chat.SnapshotRequestItems()
	if len(items) != 2 || boundary == nil || *boundary != 2 || !reflect.DeepEqual(items[1], output[0]) {
		t.Fatalf("unexpected checkpoint: %v, boundary %v", items, boundary)
	}
	if err := chat.AppendMessage(nil, llm.Message{Role: llm.RoleUser, Content: textutil.Value("next")}, nil); err != nil {
		t.Fatal(err)
	}
	items, boundary = chat.SnapshotRequestItems()
	if len(items) != 3 || boundary == nil || *boundary != 1 || !reflect.DeepEqual(items[1], output[0]) {
		t.Fatalf("unexpected snapshot: %v, boundary %v", items, boundary)
	}
	want := llm.CloneResponseItems(items)
	for i := range items {
		items[i].Raw[0] = '!'
	}
	*items[0].CallID = "changed"
	items[1].Output[0] = '!'
	*items[2].Content = "changed"
	if got := chat.SnapshotItems(); !reflect.DeepEqual(got, want) {
		t.Fatal("snapshot mutation affected stored items")
	}
}

func TestProviderHistoryPendingGroupsAcrossCheckpoint(t *testing.T) {
	cwd := t.TempDir()
	chat := newChatStoreWithCWD(cwd)
	chat.bindTokenEstimator(llm.OpenAITokenEstimator{})
	call := func(id runtimeids.ToolCallID) llm.Message {
		tool, err := normalizeToolCallForTranscriptChecked(llm.ToolCall{ID: id, Name: "read", Input: json.RawMessage(`{}`)}, cwd, nil)
		if err != nil {
			t.Fatal(err)
		}
		return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{tool}}
	}
	output := func(id runtimeids.ToolCallID) llm.Message {
		return llm.Message{Role: llm.RoleTool, ToolCallID: &id, Content: textutil.Value("result " + string(id))}
	}
	separator := llm.Message{Role: llm.RoleUser, Content: textutil.Value("continue")}
	checkpoint := []llm.Message{call("a"), separator, call("b")}
	chat.ReplaceHistoryAtCommittedEntryStart(nil, llm.ItemsFromMessages(checkpoint), nil, nil)
	for _, msg := range []llm.Message{output("b"), separator, call("c"), separator, call("d")} {
		if err := chat.AppendMessage(nil, msg, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []runtimeids.ToolCallID{"d", "c", "b", "a"} {
		chat.RecordStoredToolCompletion(storedToolCompletion{
			Result: tools.Result{CallID: id}, ProviderItems: llm.ItemsFromMessages([]llm.Message{output(id)}),
		})
	}
	want := llm.ItemsFromMessages([]llm.Message{
		call("a"), output("a"), separator, call("b"), output("b"), separator,
		call("c"), output("c"), separator, call("d"), output("d"),
	})
	got, boundary := chat.SnapshotRequestItems()
	if !reflect.DeepEqual(got, want) || boundary == nil || *boundary != 4 {
		t.Fatal("pending groups displaced a materialized output or changed the checkpoint boundary")
	}
	if chat.EstimatedProviderTokens() != llm.EstimateItemsTokens(llm.OpenAITokenEstimator{}, want) {
		t.Fatal("token estimate does not match the assembled history")
	}
}

func TestProviderHistoryOwnsPendingOutputBeforeCall(t *testing.T) {
	chat := newChatStoreWithCWD(t.TempDir())
	estimator := llm.OpenAITokenEstimator{}
	chat.bindTokenEstimator(estimator)
	id := runtimeids.ToolCallID("pending")
	output := json.RawMessage(`"abcdefghijklmnopqr"`)
	chat.RecordStoredToolCompletion(storedToolCompletion{Result: tools.Result{
		CallID: id, Name: toolspec.ToolExecCommand, Output: output,
	}})
	if err := chat.AppendMessage(nil, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
		ID: id, Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{}`),
	}}}, nil); err != nil {
		t.Fatal(err)
	}
	want := chat.SnapshotItems()
	if len(want) != 2 || !reflect.DeepEqual(want[1].Output, output) {
		t.Fatal("missing recorded output")
	}
	estimated := chat.EstimatedProviderTokens()
	copy(output, `"\u0061\u0062\u0063"`)
	got := chat.SnapshotItems()
	if count := llm.EstimateItemsTokens(estimator, got); count != estimated {
		t.Errorf("cached estimate %d differs from dispatch %d", estimated, count)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("reusing the completion buffer changed provider history")
	}
}

func TestProviderHistoryAssembledRequestOwnsItsInputs(t *testing.T) {
	store := mustCreateFileTestSession(t)
	history := testPromptCacheRequest("simulation", "stored").Items
	persistRetainedItems(t, store, history)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	if err := engine.transcriptRuntimeState().AppendMessage(nil, llm.Message{Role: llm.RoleUser, Content: textutil.Value("active")}, nil); err != nil {
		t.Fatal(err)
	}
	extra := testPromptCacheRequest("simulation", "extra").Items
	assemble := func() llm.Request {
		t.Helper()
		req, err := engine.buildRequest(t.Context(), extra, true)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	first := assemble()
	want := llm.CloneResponseItems(first.Items)
	expected := append(engine.transcriptRuntimeState().SnapshotItems(), extra...)
	if !reflect.DeepEqual(want, expected) {
		t.Fatal("request lost the ordering of the checkpoint, active tail or additional input")
	}
	for i := range first.Items {
		if len(first.Items[i].Raw) > 0 {
			first.Items[i].Raw[0] = '!'
		}
		if first.Items[i].Content != nil {
			*first.Items[i].Content = "changed"
		}
	}
	if got := assemble().Items; !reflect.DeepEqual(got, want) {
		t.Fatal("request mutation changed retained or extra inputs")
	}
}

func TestProviderHistoryReasoningOwnership(t *testing.T) {
	for _, generation := range []bool{false, true} {
		chat := newChatStoreWithCWD(t.TempDir())
		items := []llm.ResponseItem{{
			Type: llm.ResponseItemTypeReasoning, ID: textutil.Value("rs_1"),
			Raw: json.RawMessage(`{"type":"reasoning","id":"rs_1","summary":[]}`),
			ReasoningSummary: []llm.ReasoningEntry{{
				Role: textutil.Value("summary"), Text: "Checking",
				SourceCoordinate: &llm.ReasoningSourceCoordinate{OutputIndex: textutil.Value(int64(3)), PartIndex: textutil.Value(int64(2))},
				ItemIdentity:     &llm.ReasoningItemIdentity{ItemID: "rs_1", PartIndex: textutil.Value(int64(1))},
			}},
		}}
		if generation {
			chat.prepareGeneration(items, nil, nil)
		} else {
			chat.ReplaceHistoryAtCommittedEntryStart(nil, items, nil, nil)
		}
		for _, external := range [][]llm.ResponseItem{items, chat.SnapshotItems()} {
			external[0].Raw[0] = '!'
			*external[0].ID = "changed"
			entry := external[0].ReasoningSummary[0]
			*entry.Role = "changed"
			*entry.SourceCoordinate.OutputIndex = 99
			*entry.SourceCoordinate.PartIndex = 99
			entry.ItemIdentity.ItemID = "changed"
			*entry.ItemIdentity.PartIndex = 99
			stored := chat.SnapshotItems()[0]
			got := stored.ReasoningSummary[0]
			if stored.Raw[0] != '{' || *stored.ID != "rs_1" || *got.Role != "summary" ||
				*got.SourceCoordinate.OutputIndex != 3 || *got.SourceCoordinate.PartIndex != 2 ||
				got.ItemIdentity.ItemID != "rs_1" || *got.ItemIdentity.PartIndex != 1 {
				t.Fatalf("external mutation reached retained reasoning (generation=%v)", generation)
			}
		}
	}
}
