package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"core/server/commandenv"
	"core/server/llm"
	"core/server/tools"
	"core/shared/runtimeids"
	"core/shared/toolspec"
)

type turnEnvironmentSequence struct {
	launch   commandenv.Environment
	captured []commandenv.Environment
	failure  error
	calls    int
	mu       sync.Mutex
}

func (s *turnEnvironmentSequence) Capture(context.Context) (commandenv.Environment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure != nil {
		s.calls++
		return commandenv.Environment{}, s.failure
	}
	selected := s.captured[s.calls]
	s.calls++
	return selected, nil
}

func (s *turnEnvironmentSequence) LaunchEnvironment() commandenv.Environment {
	return s.launch
}

func (s *turnEnvironmentSequence) captureCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type turnEnvironmentProbeTool struct {
	mu    sync.Mutex
	paths []string
}

func (p *turnEnvironmentProbeTool) Call(ctx context.Context, call tools.Call) (tools.Result, error) {
	selected, present := commandenv.TurnEnvironmentFromContext(ctx)
	path := ""
	if present {
		environment, err := selected.Resolve()
		if err == nil {
			path, _ = environment.Lookup("PATH")
		}
	}
	p.mu.Lock()
	p.paths = append(p.paths, path)
	p.mu.Unlock()
	return tools.Result{
		CallID: call.ID, Name: call.Name, Output: mustJSON("completed"),
	}, nil
}

func (p *turnEnvironmentProbeTool) capturedPaths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.paths...)
}

func TestEachAgentTurnCapturesOnceAndRefreshesInTheSameSession(t *testing.T) {
	launch, err := commandenv.NewEnvironment([]string{"PATH=/usr/bin", "CI=launch"})
	if err != nil {
		t.Fatal(err)
	}
	startup, err := commandenv.NewEnvironment([]string{"PATH=/startup"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := commandenv.NewEnvironment([]string{"PATH=/developer/first", "CI=profile"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := commandenv.NewEnvironment([]string{"PATH=/developer/second", "CI=profile"})
	if err != nil {
		t.Fatal(err)
	}
	capturer := &turnEnvironmentSequence{launch: launch, captured: []commandenv.Environment{first, second}}
	serviceEnvironment, err := commandenv.NewServiceEnvironment(capturer, startup)
	if err != nil {
		t.Fatal(err)
	}
	probe := &turnEnvironmentProbeTool{}
	client := &fakeClient{responses: []llm.Response{
		commentaryResponse("running", turnEnvironmentToolCall("call-one"), turnEnvironmentToolCall("call-two")),
		finalTextResponse("first turn complete"),
		commentaryResponse("running", turnEnvironmentToolCall("call-three")),
		finalTextResponse("second turn complete"),
	}}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t,
		tools.HandlerRegistration{ID: toolspec.ToolExecCommand, Handler: probe}),
		Config{Model: "gpt-6-sol", ServiceEnvironment: &serviceEnvironment})
	t.Cleanup(func() {
		if err := engine.Close(); err != nil {
			t.Error(err)
		}
	})

	if _, err := engine.SubmitUserMessage(t.Context(), "first turn"); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.SubmitUserMessage(t.Context(), "second turn"); err != nil {
		t.Fatal(err)
	}
	if got := capturer.captureCount(); got != 2 {
		t.Fatalf("environment captures = %d, want once per Agent Turn", got)
	}
	got := probe.capturedPaths()
	want := []string{"/developer/first", "/developer/first", "/developer/second"}
	if len(got) != len(want) {
		t.Fatalf("tool environments = %#v, want %#v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Errorf("tool %d PATH = %q, want %q", index, got[index], want[index])
		}
	}
}

func turnEnvironmentToolCall(id string) llm.ToolCall {
	return llm.ToolCall{
		ID: runtimeids.ToolCallID(id), Name: string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"cmd":"sleep 30","shell":"/bin/sh","login":false}`),
	}
}
