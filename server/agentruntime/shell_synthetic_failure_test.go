package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"core/server/llm"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func assertSyntheticFailureOutput(t *testing.T, output json.RawMessage, tool string, wantMessage string) {
	t.Helper()
	var message string
	switch toolspec.ID(tool) {
	case toolspec.ToolExecCommand, toolspec.ToolWriteStdin:
		if err := json.Unmarshal(output, &message); err != nil {
			t.Fatalf("decode plaintext shell error: %v", err)
		}
	default:
		var result struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("decode structured tool error: %v", err)
		}
		message = result.Error
	}
	if message != wantMessage {
		t.Fatalf("synthetic error disposition = %q, want %q", message, wantMessage)
	}
}

func TestShellRepairOutputsArePlaintext(t *testing.T) {
	t.Parallel()
	for _, tool := range []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolWriteStdin} {
		for _, fresh := range []bool{false, true} {
			name := string(tool) + "/live"
			if fresh {
				name = string(tool) + "/fresh"
			}
			t.Run(name, func(t *testing.T) {
				store := mustCreateFileTestSession(t)
				client := &fakeClient{responses: []llm.Response{finalTextResponse("done")}}
				call := llm.ToolCall{ID: "missing-shell", Name: string(tool), Input: json.RawMessage(`{}`)}
				if fresh {
					mustAppendTestEvent(t, store, "step", llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}})
					store = mustOpenFileTestSession(t, store.Dir())
				} else {
					client.errors = []error{&llm.ProviderAPIError{ProviderID: "openai", StatusCode: textutil.Value(400), Code: llm.UnifiedErrorCodeUnknown}}
				}
				engine := mustNewTestEngine(t, store, client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
				if !fresh {
					seedDanglingToolCall(t, engine, call)
				}
				if _, err := engine.SubmitUserMessage(context.Background(), "continue"); err != nil {
					t.Fatal(err)
				}
				_, completion := repairCompletionRecord(t, store, string(call.ID))
				if !completion.IsError {
					t.Fatal("repair did not record an error")
				}
				assertPlaintextShellFailure(t, completion.Output)
				request := client.calls[len(client.calls)-1]
				found := false
				for _, item := range request.Items {
					if item.Type == llm.ResponseItemTypeFunctionCallOutput && item.CallID != nil && *item.CallID == string(call.ID) {
						assertPlaintextShellFailure(t, item.Output)
						found = true
					}
				}
				if !found {
					t.Fatal("model request omitted repaired shell output")
				}
				if !fresh && repairRequestHasToolOutput(client.calls[0].Items, string(call.ID)) {
					t.Fatal("repair mutated the previously sent request")
				}
			})
		}
	}
}

func assertPlaintextShellFailure(t *testing.T, output json.RawMessage) {
	t.Helper()
	var message string
	if err := json.Unmarshal(output, &message); err != nil {
		t.Fatalf("shell failure must be a JSON-encoded plaintext string: %s: %v", output, err)
	}
	if message == "" {
		t.Fatal("shell failure omitted its explanation")
	}
}

func TestInterruptedShellOutputsArePlaintext(t *testing.T) {
	t.Parallel()
	for _, tool := range []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolWriteStdin} {
		t.Run(string(tool), func(t *testing.T) {
			store := mustCreateFileTestSession(t)
			started := make(chan struct{})
			engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t, tools.HandlerRegistration{
				ID: tool, Handler: interruptedShellTool{started: started},
			}), Config{Model: "gpt-6-sol"})
			stepID, restore := holdActiveTestRun(t, engine, ActiveKindUserTurn)
			defer restore()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			input := json.RawMessage(`{"cmd":"true"}`)
			if tool == toolspec.ToolWriteStdin {
				input = json.RawMessage(`{"session_id":1}`)
			}
			name := string(tool)
			if tool == toolspec.ToolExecCommand {
				name = "bash"
			}
			go func() {
				_, err := executeToolCallsForTest(ctx, engine, stepID, []llm.ToolCall{
					{ID: "started", Name: name, Input: input},
				})
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("execution ended before handler started: %v", err)
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted execution error = %v", err)
			}
			_, completion := repairCompletionRecord(t, store, "started")
			if !completion.IsError {
				t.Fatal("interruption is not an error")
			}
			if completion.Name != tool {
				t.Errorf("interrupted tool name = %q, want canonical %q", completion.Name, tool)
			}
			assertSyntheticFailureOutput(t, completion.Output, string(tool), missingToolOutputInterruptedMessage)
		})
	}
}

type interruptedShellTool struct {
	started chan struct{}
}

func (h interruptedShellTool) Call(ctx context.Context, _ tools.Call) (tools.Result, error) {
	close(h.started)
	<-ctx.Done()
	return tools.Result{}, ctx.Err()
}
