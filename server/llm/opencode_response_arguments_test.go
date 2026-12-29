package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/textutil"

	"github.com/openai/openai-go/v3/responses"
)

func TestOpenCodeCompletedResponseRejectsCredentialInToolArguments(t *testing.T) {
	const syntheticCredential = `fixture-value-with-"quoted-part"`
	providers := []struct {
		id         string
		credential *string
	}{
		{id: string(config.ConnectionOpenCodeGo), credential: textutil.Value(syntheticCredential)},
		{id: string(config.ConnectionOpenCodeConsole), credential: textutil.Value(syntheticCredential)},
		{id: "openai-compatible"},
	}
	callTypes := []struct {
		itemType      ResponseItemType
		argumentField string
		custom        bool
	}{
		{itemType: ResponseItemTypeFunctionCall, argumentField: "arguments"},
		{itemType: ResponseItemTypeCustomToolCall, argumentField: "input", custom: true},
	}
	values := []struct {
		name  string
		value string
	}{
		{name: "neutral", value: `Text with "quotes"`},
		{name: "matching-fixture-value", value: syntheticCredential},
	}

	for _, provider := range providers {
		t.Run(provider.id, func(t *testing.T) {
			registration, ok := lookupProviderVariantContract(provider.id)
			if !ok {
				t.Fatal("response variant is unavailable")
			}
			for _, call := range callTypes {
				t.Run(string(call.itemType), func(t *testing.T) {
					for _, value := range values {
						t.Run(value.name, func(t *testing.T) {
							checkCompletedToolArguments(t, registration.Variant, provider.credential,
								call.itemType, call.argumentField, call.custom, value.value)
						})
					}
				})
			}
		})
	}
}

type completedToolArgumentsFixture struct {
	Nested struct {
		Values []string `json:"values"`
	} `json:"nested"`
}

func checkCompletedToolArguments(t *testing.T, variant ProviderVariantContract, credential *string,
	itemType ResponseItemType, argumentField string, custom bool, value string,
) {
	t.Helper()
	const itemID, callID, toolName = "item_fixture", "call_fixture", "test_tool"
	wantArguments := completedToolArgumentsFixture{}
	wantArguments.Nested.Values = []string{value}
	arguments, err := json.Marshal(wantArguments)
	if err != nil {
		t.Fatal("could not encode fixture arguments")
	}
	wireItem, err := json.Marshal(map[string]string{
		"type": string(itemType), "id": itemID, "call_id": callID,
		"name": toolName, argumentField: string(arguments),
	})
	if err != nil {
		t.Fatal("could not encode fixture output item")
	}

	// Exercise final response assembly with an item already staged by the stream
	// parser. The fixture stays in memory and has no callbacks or tool executor.
	var item responses.ResponseOutputItemUnion
	if err := json.Unmarshal(wireItem, &item); err != nil {
		t.Fatal("could not decode SDK fixture output item")
	}
	wantRejection := credential != nil && value == *credential
	if credential != nil {
		checkToolArgumentFixtureEncoding(t, item, custom, *credential, wantRejection)
	}
	var completion responses.Response
	if err := json.Unmarshal([]byte(`{"id":"resp_fixture","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`), &completion); err != nil {
		t.Fatal("could not decode SDK fixture completion")
	}
	accumulator := newResponseStreamAccumulator(StreamCallbacks{}, 4096, variant.ResponsesPolicy)
	accumulator.openCodeCredential = credential
	accumulator.completed = &completion
	if err := accumulator.finalizedOutput.add(item, 0, variant.ResponsesPolicy); err != nil {
		t.Fatal(err)
	}
	evidence := modelcontract.ProviderUsageEvidence{ProviderID: textutil.Value(variant.ProviderID)}
	mapper := responsesRequestErrorMapper{providerID: variant.ProviderID, credential: credential}
	resp, err := responseFromStreamAccumulator(accumulator, &http.Response{StatusCode: http.StatusOK}, evidence, mapper)

	if wantRejection && err != nil {
		var providerErr *ProviderAPIError
		if !errors.As(err, &providerErr) {
			t.Fatalf("expected a typed provider error, got %T", err)
		}
		if providerErr.Code != UnifiedErrorCodeProviderContract || providerErr.ProviderID != variant.ProviderID ||
			providerErr.StatusCode == nil || *providerErr.StatusCode != http.StatusOK {
			t.Error("expected a provider contract error for the selected provider over HTTP 200")
		}
		safeReason := errOpenCodeOutputCredential.Error()
		if providerErr.Message != safeReason ||
			(providerErr.Raw != "" && providerErr.Raw != safeReason) ||
			(providerErr.Err != nil && !errors.Is(providerErr.Err, errOpenCodeOutputCredential)) {
			t.Error("expected only the safe credential validation reason")
		}
		if len(resp.OutputItems) != 0 || len(resp.ToolCalls) != 0 || resp.NativeResponse != nil {
			t.Error("rejected response exposed canonical output, tool calls or native output")
		}
		return
	}
	if err != nil {
		t.Fatalf("expected valid tool arguments, got error type %T", err)
	}
	if len(resp.ToolCalls) != 1 || len(resp.OutputItems) != 1 {
		t.Fatalf("expected one tool call and one output item, got %d calls and %d items", len(resp.ToolCalls), len(resp.OutputItems))
	}
	gotCall, gotItem := resp.ToolCalls[0], resp.OutputItems[0]
	if gotCall.ID != callID || gotCall.Name != toolName || gotCall.Custom != custom ||
		gotItem.Type != itemType || gotItem.ID == nil || *gotItem.ID != itemID ||
		gotItem.CallID == nil || *gotItem.CallID != callID {
		t.Error("tool call or output item identity changed")
	}
	var gotArguments completedToolArgumentsFixture
	if err := json.Unmarshal(gotCall.Input, &gotArguments); err != nil ||
		!slices.Equal(gotArguments.Nested.Values, wantArguments.Nested.Values) {
		t.Error("expected the original decoded tool arguments")
	}
	if custom {
		if gotCall.CustomInput == nil || *gotCall.CustomInput != string(arguments) ||
			gotItem.CustomInput == nil || *gotItem.CustomInput != string(arguments) {
			t.Error("custom tool input changed")
		}
	} else if !bytes.Equal(gotItem.Arguments, gotCall.Input) {
		t.Error("canonical item and tool call disagree on function arguments")
	}
	native := resp.NativeResponse.Record()
	if native == nil || len(native.Items) != 1 || !bytes.Equal(native.Items[0], wireItem) {
		t.Error("native response did not preserve the provider item")
	}
	if wantRejection {
		t.Error("accepted a tool call and native output where credential validation should reject completion")
	}
}

func checkToolArgumentFixtureEncoding(t *testing.T, item responses.ResponseOutputItemUnion, custom bool, credential string, wantDecodedMatch bool) {
	t.Helper()
	var outerArguments string
	if custom {
		outerArguments = item.AsCustomToolCall().Input
	} else {
		outerArguments = item.AsFunctionCall().Arguments
	}
	var decoded completedToolArgumentsFixture
	if err := json.Unmarshal([]byte(outerArguments), &decoded); err != nil || len(decoded.Nested.Values) != 1 {
		t.Fatal("expected one decoded fixture value")
	}
	// The outer item scan sees the arguments as a single string.
	outerMatch := openCodeStringEchoesCredential(&outerArguments, credential)
	decodedMatch := decoded.Nested.Values[0] == credential
	t.Logf("fixture: outer argument contains sample=%t, decoded value matches sample=%t", outerMatch, decodedMatch)
	if outerMatch || decodedMatch != wantDecodedMatch {
		t.Fatal("fixture does not distinguish the outer argument string from the decoded value")
	}
}
