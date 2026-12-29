package runtime

import (
	"encoding/json"
	"reflect"
	"testing"

	"core/server/llm"
	"core/shared/jsoncontract"
	"core/shared/modelcontract"
	"core/shared/textutil"
)

func TestPromptCacheDigestVerifiesDispatchEditsAgainstHistory(t *testing.T) {
	const purpose = modelcontract.ProviderOperationPurposeGeneration
	req := testPromptCacheRequest("simulation", "first", "last")
	req.Items[0].Raw = json.RawMessage(`{"key":"a"}`)
	req.Items[0].ReasoningSummary = []llm.ReasoningEntry{{Role: textutil.Value("assistant"), Text: "details"}}
	source := newChatStore()
	source.ReplaceHistoryAtCommittedEntryStart(nil, req.Items, nil, nil)
	edits := map[string]func(*llm.ResponseItem){
		"type":            func(v *llm.ResponseItem) { v.Type = llm.ResponseItemTypeOther },
		"role":            func(v *llm.ResponseItem) { *v.Role = llm.RoleDeveloper },
		"message type":    func(v *llm.ResponseItem) { v.MessageType = textutil.Value(llm.MessageTypeCompactionSummary) },
		"path":            func(v *llm.ResponseItem) { v.SourcePath = textutil.Value("") },
		"phase":           func(v *llm.ResponseItem) { v.Phase = textutil.Value(llm.MessagePhaseCommentary) },
		"id":              func(v *llm.ResponseItem) { v.ID = textutil.Value("item") },
		"name":            func(v *llm.ResponseItem) { v.Name = textutil.Value("read") },
		"call id":         func(v *llm.ResponseItem) { v.CallID = textutil.Value("call") },
		"content":         func(v *llm.ResponseItem) { *v.Content = "other" },
		"compact content": func(v *llm.ResponseItem) { v.CompactContent = textutil.Value("short") },
		"encrypted":       func(v *llm.ResponseItem) { v.EncryptedContent = textutil.Value("opaque") },
		"custom":          func(v *llm.ResponseItem) { v.CustomInput = textutil.Value("raw") },
		"presentation":    func(v *llm.ResponseItem) { v.ToolPresentation = json.RawMessage(`{}`) },
		"arguments":       func(v *llm.ResponseItem) { v.Arguments = json.RawMessage(`{}`) },
		"output":          func(v *llm.ResponseItem) { v.Output = json.RawMessage(`"result"`) },
		"raw":             func(v *llm.ResponseItem) { v.Raw[8] = 'b' },
		"summary role":    func(v *llm.ResponseItem) { v.ReasoningSummary[0].Role = nil },
		"summary text":    func(v *llm.ResponseItem) { v.ReasoningSummary[0].Text = "edited" },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			tracker := newRequestCacheTracker()
			request := req
			request.Items = source.SnapshotItems()
			before, err := tracker.Prepare(request, purpose, source)
			if err != nil {
				t.Fatal(err)
			}
			edit(&request.Items[0])
			got, err := tracker.Prepare(request, purpose, source)
			if err != nil {
				t.Fatal(err)
			}
			want, err := newRequestCacheTracker().Prepare(request, purpose, nil)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("edited dispatch did not match a full calculation: %v", err)
			}
			restored, err := tracker.Prepare(req, purpose, source)
			if err != nil || !reflect.DeepEqual(restored, before) {
				t.Fatalf("dispatch edit contaminated original history: %v", err)
			}
		})
	}
}

func TestPromptCacheDigestFollowsHistoryReplacement(t *testing.T) {
	const purpose = modelcontract.ProviderOperationPurposeGeneration
	tracker := newRequestCacheTracker()
	source := newChatStore()
	install := func(value string) {
		source.ReplaceHistoryAtCommittedEntryStart(nil, testPromptCacheRequest("simulation", value).Items, nil, nil)
	}
	check := func() {
		t.Helper()
		req := testPromptCacheRequest("simulation")
		req.Items = source.SnapshotItems()
		got, err := tracker.Prepare(req, purpose, source)
		if err != nil {
			t.Fatal(err)
		}
		want, err := newRequestCacheTracker().Prepare(req, purpose, nil)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("history changed without refreshing digest: %v", err)
		}
	}
	install("before")
	check()
	install("after")
	check()
	if err := source.AppendMessage(nil, llm.Message{Role: llm.RoleUser, Content: textutil.Value("tail")}, nil); err != nil {
		t.Fatal(err)
	}
	check()
	source.prepareGeneration(testPromptCacheRequest("simulation", "replaced checkpoint").Items, nil, nil)
	check()
	source.BeginGeneration(nil, 0, nil)
	if err := source.AppendMessage(nil, llm.Message{Role: llm.RoleUser, Content: textutil.Value("fresh")}, nil); err != nil {
		t.Fatal(err)
	}
	check()
	for _, value := range []string{"different store", "same revision"} {
		source = newChatStore()
		install(value)
		check()
	}
}

func TestPromptCacheDigestConcurrentHistorySnapshots(t *testing.T) {
	const purpose = modelcontract.ProviderOperationPurposeGeneration
	source := newChatStore()
	tracker := newRequestCacheTracker()
	for _, message := range []string{"alpha", "other"} {
		t.Run(message, func(t *testing.T) {
			t.Parallel()
			req := testPromptCacheRequest("simulation", message)
			want, err := newRequestCacheTracker().Prepare(req, purpose, nil)
			if err != nil {
				t.Fatal(err)
			}
			for range 50 {
				source.ReplaceHistoryAtCommittedEntryStart(nil, req.Items, nil, nil)
				for range 2 {
					got, err := tracker.Prepare(req, purpose, source)
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("dispatch reused another working set: %v", err)
					}
				}
			}
		})
	}
}

func TestPromptCacheDigestRefreshesEditedDeclarations(t *testing.T) {
	req := testPromptCacheRequest("simulation", "first")
	req.Tools = []llm.Tool{{Name: "read"}, {Name: "list"}}
	req.StructuredOutput = &llm.StructuredOutput{Name: "result"}
	source := newChatStore()
	source.ReplaceHistoryAtCommittedEntryStart(nil, req.Items, nil, nil)
	var previous promptCacheRequestSummary
	check := func(label string) {
		t.Helper()
		got, err := source.summarizePromptCacheRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		want, err := summarizePromptCacheRequest(req)
		if err != nil {
			t.Fatal(err)
		}
		if got.terminalHash != want.terminalHash || got.terminalHash == previous.terminalHash {
			t.Fatalf("%s: declaration edit did not produce the current full digest", label)
		}
		previous = got
	}
	check("initial")
	req.SystemPrompt = "new prompt"
	check("instructions")
	req.Model = "new model"
	check("model")
	req.Tools[1].Description = "changed"
	check("description")
	req.Tools[0], req.Tools[1] = req.Tools[1], req.Tools[0]
	check("tool order")
	req.StructuredOutput.Description = "changed"
	check("response format")
	preparer := jsoncontract.NewPreparer(false)
	for _, field := range []string{"a", "b"} {
		document := json.RawMessage(`{"type":"object","properties":{"` + field + `":{"type":"string"}}}`)
		var err error
		req.Tools[0].Schema, err = preparer.FunctionDocument("test", document)
		if err != nil {
			t.Fatal(err)
		}
		check("tool schema")
		req.StructuredOutput.Schema, err = preparer.StructuredDocument("test", document)
		if err != nil {
			t.Fatal(err)
		}
		check("output schema")
	}
	req.StructuredOutput = nil
	check("response format removed")
}

func TestPromptCacheDigestMatchesStoredV1(t *testing.T) {
	base := testPromptCacheRequest("simulation", "α", "β")
	base.Items = append(base.Items, llm.ResponseItem{
		Type: llm.ResponseItemTypeFunctionCall, CallID: textutil.Value("call"),
		Arguments: json.RawMessage(`{ "a": 1 }`), Output: json.RawMessage(`"ok"`),
		ToolPresentation: json.RawMessage(`{"v":1}`), Raw: json.RawMessage(`{"id":"a"}`),
		ReasoningSummary: []llm.ReasoningEntry{{Role: textutil.Value("assistant"), Text: "summary"}},
	})
	base.Items = append(base.Items, testPromptCacheRequest("simulation", "γ").Items...)
	source := newChatStore()
	source.ReplaceHistoryAtCommittedEntryStart(nil, base.Items, nil, nil)
	for range 2 {
		summary, err := source.summarizePromptCacheRequest(base)
		if err != nil {
			t.Fatal(err)
		}
		const v1 = "6aac93ed325edb0fb12fc113df7f97c4f7baeae75feba35d32fc3c218e9dbe84"
		if summary.terminalHash != v1 {
			t.Fatalf("unexpected v1 digest %s", summary.terminalHash)
		}
	}
}

func summarizePromptCacheRequest(req llm.Request) (promptCacheRequestSummary, error) {
	return (*chatStore)(nil).summarizePromptCacheRequest(req)
}

func promptCacheChunks(req llm.Request) ([][]byte, error) {
	metadata, err := promptCacheMetadataChunk(req)
	if err != nil {
		return nil, err
	}
	chunks := [][]byte{metadata}
	for _, item := range req.Items {
		chunk, err := promptCacheItemChunk(item)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, chunk)
	}
	return chunks, nil
}
