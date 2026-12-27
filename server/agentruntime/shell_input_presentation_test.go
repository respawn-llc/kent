package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"core/internal/testharness/toolfixture"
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

	handler := toolfixture.InputCaptureHandler{Inputs: make(chan json.RawMessage, 1)}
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

	executableInput := <-handler.Inputs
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
	completionMeta := <-completed
	if completionMeta == nil || completionMeta.ShellInput == nil || *completionMeta.ShellInput != selectedValue {
		t.Fatalf("live Shell input completion = %+v, want %q", completionMeta, selectedValue)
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
	savedCallMeta := transcript.DecodeAcceptedToolCallMeta(savedCall.ToolCalls[0].Presentation)
	if savedCallMeta.Kind != transcript.ToolCallMetaDecodeCurrent ||
		savedCallMeta.AcceptedShellInputField == nil ||
		*savedCallMeta.AcceptedShellInputField != selectedField {
		t.Fatalf("saved Shell input call field reference = %+v, raw=%s, want %q",
			savedCallMeta, savedCall.ToolCalls[0].Presentation, selectedField)
	}
	if savedCallMeta.Meta.ShellInput != nil {
		t.Fatalf("saved Shell input call copied text into presentation: %+v", savedCallMeta.Meta)
	}
	if savedCompletion == nil || savedCompletion.ShellInput != nil {
		t.Fatalf("saved Shell input completion retained call input metadata: %+v", savedCompletion)
	}
}

func TestAcceptedCustomShellInputProjectsTheSelectedOriginalField(t *testing.T) {
	const inputFromStdin = "  selected stdin\nline  "
	originalInput := json.RawMessage(`{"session_id":12,"input":"value from input","stdin":"  selected stdin\nline  "}`)
	executableInput := json.RawMessage(`{"session_id":12,"chars":"  selected stdin\nline  "}`)
	selectedField := "stdin"
	presentation, err := transcript.TryEncodeAcceptedToolCallMeta(
		transcript.ToolCallMeta{ToolName: string(toolspec.ToolWriteStdin)},
		&selectedField,
	)
	if err != nil {
		t.Fatalf("encode accepted custom Shell input presentation: %v", err)
	}
	call := llm.ToolCall{
		ID:           "custom-shell-input",
		Name:         string(toolspec.ToolWriteStdin),
		Input:        executableInput,
		Custom:       true,
		CustomInput:  textutil.Value(string(originalInput)),
		Presentation: presentation,
	}

	projection, err := projectToolCallTranscriptPresentation(call, "", callArgumentsOriginal)
	if err != nil {
		t.Fatalf("project accepted custom Shell input: %v", err)
	}
	if projection.meta == nil || projection.meta.ShellInput == nil ||
		*projection.meta.ShellInput != inputFromStdin {
		t.Fatalf("accepted custom Shell input projection = %+v, want exact selected input %q",
			projection.meta, inputFromStdin)
	}
}

func TestAcceptedCustomShellInputKeepsItsPreparedValueForExecution(t *testing.T) {
	const selectedInput = "  selected stdin\nline  "
	selectedField := "stdin"
	presentation, err := transcript.TryEncodeAcceptedToolCallMeta(
		transcript.ToolCallMeta{ToolName: string(toolspec.ToolWriteStdin)},
		&selectedField,
	)
	if err != nil {
		t.Fatalf("encode accepted custom Shell input presentation: %v", err)
	}
	call := llm.ToolCall{
		ID:           "custom-shell-input",
		Name:         string(toolspec.ToolWriteStdin),
		Input:        json.RawMessage(`{"session_id":12,"chars":"  selected stdin\nline  "}`),
		Custom:       true,
		CustomInput:  textutil.Value(`{"session_id":12,"input":"other input","stdin":"  selected stdin\nline  "}`),
		Presentation: presentation,
	}

	engine := &Engine{
		registry: newTestToolRegistry(t, tools.HandlerRegistration{
			ID:      toolspec.ToolWriteStdin,
			Handler: acceptedShellInputTestHandler{inputs: make(chan json.RawMessage, 1)},
		}),
	}
	prepared, err := prepareExecutorToolCalls(engine, "step", false, []llm.ToolCall{call})
	if err != nil {
		t.Fatalf("prepare accepted custom Shell input for execution: %v", err)
	}
	if len(prepared) != 1 || prepared[0].inputErr != nil {
		t.Fatalf("prepare accepted custom Shell input = %+v", prepared)
	}
	var executionInput struct {
		Chars string `json:"chars"`
	}
	if err := json.Unmarshal(prepared[0].executableCall.Input, &executionInput); err != nil {
		t.Fatalf("decode prepared accepted Shell input %s: %v",
			prepared[0].executableCall.Input, err)
	}
	if executionInput.Chars != selectedInput {
		t.Fatalf("prepared accepted Shell input chars = %q, want %q",
			executionInput.Chars, selectedInput)
	}
}

func TestAcceptedShellInputWithUnavailableToolStillAppearsOnFailedRows(t *testing.T) {
	const inputText = "  input through stdin\nsecond line  "
	arguments := json.RawMessage(`{"session_id":12,"stdin":"  input through stdin\nsecond line  "}`)
	providerItem, err := json.Marshal(struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{
		Type: "function_call", ID: "call-unknown-shell", CallID: "call-unknown-shell",
		Name: string(toolspec.ToolWriteStdin), Arguments: string(arguments),
	})
	if err != nil {
		t.Fatalf("encode unavailable Shell input provider item: %v", err)
	}
	assistant, err := llm.MessageFromNativeResponse(session.NativeResponseBody{
		Format: session.NativeResponseOpenAI,
		Items:  [][]byte{providerItem},
	})
	if err != nil {
		t.Fatalf("decode unavailable Shell input call: %v", err)
	}

	started := make(chan *transcript.ToolCallMeta, 1)
	completed := make(chan *transcript.ToolCallMeta, 1)
	failed := make(chan bool, 1)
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
	engine := mustNewTestEngine(
		t,
		store,
		client,
		newTestToolRegistry(t),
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
					failed <- event.ToolResult.IsError
				}
			}
		}},
	)
	if _, err := engine.SubmitUserMessage(context.Background(), "write the supplied text"); err != nil {
		t.Fatalf("submit unavailable Shell input: %v", err)
	}

	startMeta := <-started
	if startMeta == nil || startMeta.ShellInput == nil || *startMeta.ShellInput != inputText {
		t.Fatalf("failed Shell input start = %+v, want supplied text %q", startMeta, inputText)
	}
	completionMeta := <-completed
	if completionMeta == nil || completionMeta.ShellInput == nil || *completionMeta.ShellInput != inputText {
		t.Fatalf("failed Shell input completion = %+v, want supplied text %q", completionMeta, inputText)
	}
	if !<-failed {
		t.Fatal("unavailable Shell tool unexpectedly completed successfully")
	}
}
