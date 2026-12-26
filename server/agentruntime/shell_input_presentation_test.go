package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"core/server/llm"
	session "core/server/sessionstore"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

type acceptedShellInputTestHandler struct {
	inputs chan json.RawMessage
}

func (h acceptedShellInputTestHandler) Call(_ context.Context, call tools.Call) (tools.Result, error) {
	h.inputs <- append(json.RawMessage(nil), call.Input...)
	return tools.Result{
		CallID: call.ID,
		Name:   call.Name,
		Output: json.RawMessage(`{"output":"terminal result"}`),
	}, nil
}

func TestAcceptedShellInputUsesAndPersistsTheSelectedOriginalField(t *testing.T) {
	const inputFromInput = "  value from input\nsecond line  "
	const inputFromStdin = "value from stdin"
	arguments, err := json.Marshal(struct {
		SessionID int    `json:"session_id"`
		Input     string `json:"input"`
		Stdin     string `json:"stdin"`
	}{SessionID: 12, Input: inputFromInput, Stdin: inputFromStdin})
	if err != nil {
		t.Fatalf("encode native Shell input arguments: %v", err)
	}
	originalProviderItem, err := json.Marshal(struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{
		Type: "function_call", ID: "call-stdin", CallID: "call-stdin",
		Name: string(toolspec.ToolWriteStdin), Arguments: string(arguments),
	})
	if err != nil {
		t.Fatalf("encode native Shell input provider item: %v", err)
	}

	assistant, err := llm.MessageFromNativeResponse(session.NativeResponseBody{
		Format: session.NativeResponseOpenAI,
		Items:  [][]byte{originalProviderItem},
	})
	if err != nil {
		t.Fatalf("decode native Shell input call: %v", err)
	}

	handler := acceptedShellInputTestHandler{inputs: make(chan json.RawMessage, 1)}
	store := mustCreateFileTestSession(t)
	client := &fakeClient{responses: []llm.Response{
		{
			Assistant:   assistant,
			ToolCalls:   assistant.ToolCalls,
			OutputItems: assistant.NativeResponse.PresentationItems(),
			Usage:       llm.Usage{WindowTokens: 200000},
		},
		{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("done"),
				Phase:   textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
	}}
	started := make(chan *transcript.ToolCallMeta, 1)
	completed := make(chan *transcript.ToolCallMeta, 1)
	engine := mustNewTestEngine(
		t,
		store,
		client,
		newTestToolRegistry(t, tools.HandlerRegistration{
			ID: toolspec.ToolWriteStdin, Handler: handler,
		}),
		Config{Model: "gpt-6-sol", OnEvent: func(event Event) {
			switch event.Kind {
			case EventToolCallStarted:
				facts := TranscriptToolStartFactsFromEvent(event)
				if len(facts) == 1 {
					started <- facts[0].Presentation
				}
			case EventToolCallCompleted:
				if event.ToolResult != nil {
					completed <- event.ToolResult.Presentation
				}
			}
		}},
	)
	if _, err := engine.SubmitUserMessage(context.Background(), "write the selected text"); err != nil {
		t.Fatalf("submit Shell input: %v", err)
	}

	executableInput := <-handler.inputs
	var decodedInput struct {
		Chars string `json:"chars"`
	}
	if err := json.Unmarshal(executableInput, &decodedInput); err != nil {
		t.Fatalf("decode executable Shell input %s: %v", executableInput, err)
	}
	selectedValue := decodedInput.Chars
	var selectedField string
	switch selectedValue {
	case inputFromInput:
		selectedField = "input"
	case inputFromStdin:
		selectedField = "stdin"
	default:
		t.Fatalf("accepted Shell input = %q", selectedValue)
	}

	startMeta := <-started
	if startMeta == nil || startMeta.ShellInput == nil || *startMeta.ShellInput != selectedValue {
		t.Fatalf("live Shell input start = %+v, want %q", startMeta, selectedValue)
	}
	if startMeta.ShellInputField != nil {
		t.Fatalf("live Shell input start exposed accepted-field reference %q", *startMeta.ShellInputField)
	}
	completionMeta := <-completed
	if completionMeta == nil || completionMeta.ShellInput == nil || *completionMeta.ShellInput != selectedValue {
		t.Fatalf("live Shell input completion = %+v, want %q", completionMeta, selectedValue)
	}
	if completionMeta.ShellInputField != nil {
		t.Fatalf("live Shell input completion exposed accepted-field reference %q", *completionMeta.ShellInputField)
	}

	events, err := collectTestEventRecords(store)
	if err != nil {
		t.Fatalf("read persisted Session events: %v", err)
	}
	var (
		savedCall       *llm.Message
		savedCompletion *transcript.ToolCallMeta
	)
	for _, event := range events {
		switch mustSessionEventPayload(event.Record).(type) {
		case session.MessageRecord:
			message := persistedMessageForTest(t, event)
			if message.NativeResponse != nil && len(message.ToolCalls) == 1 {
				savedCall = &message
			}
		case session.ToolCompletionRecord:
			completion := persistedToolCompletionForTest(t, event)
			savedCompletion = completion.Presentation
		}
	}
	if savedCall == nil || savedCall.NativeResponse == nil || len(savedCall.NativeResponse.Record().Items) != 1 ||
		!bytes.Equal(savedCall.NativeResponse.Record().Items[0], originalProviderItem) {
		t.Fatalf("saved Shell input call did not retain original provider arguments: %+v", savedCall)
	}
	savedCallMeta := decodeToolCallMeta(savedCall.ToolCalls[0])
	if savedCallMeta == nil || savedCallMeta.ShellInputField == nil || *savedCallMeta.ShellInputField != selectedField {
		t.Fatalf("saved Shell input call field reference = %+v, want %q", savedCallMeta, selectedField)
	}
	if savedCallMeta.ShellInput != nil {
		t.Fatalf("saved Shell input call copied text into presentation: %+v", savedCallMeta)
	}
	if savedCompletion == nil || savedCompletion.ShellInputField != nil || savedCompletion.ShellInput != nil {
		t.Fatalf("saved Shell input completion retained call input metadata: %+v", savedCompletion)
	}
}
