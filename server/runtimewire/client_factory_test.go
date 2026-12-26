package runtimewire

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"core/internal/testharness/pty/blackbox"
	"core/server/agentruntime"
	"core/server/launch"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/toolspec"

	"github.com/google/uuid"
)

func TestRuntimeClientFactoryKeepsReviewerIndependentOfMainContract(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "factory")
	const lockedProvider = "locked-main"
	if err := store.MarkModelDispatchLocked(session.LockedContract{
		Model:            "gpt-6-sol",
		ProviderContract: session.LockedProviderCapabilities{ProviderID: lockedProvider, SupportsResponsesAPI: true},
	}); err != nil {
		t.Fatal(err)
	}
	requests := make(map[RuntimeClientPurpose]RuntimeClientRequest)
	factory := func(_ context.Context, req RuntimeClientRequest) (llm.Client, error) {
		requests[req.Purpose] = req
		return &runtimewireCaptureClient{responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("ok"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}}}}, nil
	}

	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		ClientFactory:     factory,
		RuntimeSettings: launch.RuntimeSettings{
			ActiveSettings: config.Settings{
				Model:              "gpt-6-sol",
				ProviderIdentifier: "factory-agent",
				ModelContextWindow: 200000,
				Reviewer:           config.ReviewerSettings{Frequency: "all", Model: "gpt-6-sol"},
				Timeouts:           config.Timeouts{ModelRequestSeconds: 1},
				Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			},
			EnabledTools:          []toolspec.ID{toolspec.ToolExecCommand},
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
		},
	}, RuntimeDependencies{Store: store})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
	main, reviewer := requests[RuntimeClientPurposeMain], requests[RuntimeClientPurposeReviewer]
	if main.ActiveSettings.ProviderIdentifier != "factory-agent" || reviewer.ActiveSettings.ProviderIdentifier != "factory-agent" {
		t.Fatal("expected both clients to receive the configured provider identifier")
	}
	want, err := llm.ResolveProviderConnection(reviewer.Connection.Definition)
	if err != nil {
		t.Fatal(err)
	}
	if main.RequestCapabilities.ProviderID != lockedProvider || want.Capabilities.ProviderID == lockedProvider ||
		reviewer.RequestCapabilities.ProviderID != want.Capabilities.ProviderID ||
		reviewer.RequestCapabilities.SupportsProviderVerbosity != want.Capabilities.SupportsProviderVerbosity {
		t.Fatalf("main = %+v, reviewer = %+v, want reviewer connection capabilities %+v", main.RequestCapabilities, reviewer.RequestCapabilities, want.Capabilities)
	}
}

func TestRuntimeClientFactoryRejectsDirectClientOverride(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "factory-conflict")
	_, err := newTestRuntimeWiring(t, RuntimeInputs{
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		Client:            &runtimewireCaptureClient{},
		ClientFactory:     func(context.Context, RuntimeClientRequest) (llm.Client, error) { return nil, nil },
		RuntimeSettings:   runtimeWireSettings(config.Settings{Model: "gpt-6-sol", ModelContextWindow: 200000, Timeouts: config.Timeouts{ModelRequestSeconds: 1}}),
	}, RuntimeDependencies{Store: store})

	if !errors.Is(err, ErrRuntimeClientFactoryConflict) {
		t.Fatalf("error = %v, want ErrRuntimeClientFactoryConflict", err)
	}
}

func TestReviewerRuntimeClientFactoryCanPairWithDirectMainClient(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "reviewer-factory")
	reviewerCalls := 0
	factory := func(_ context.Context, req RuntimeClientRequest) (llm.Client, error) {
		reviewerCalls++
		if req.Purpose != RuntimeClientPurposeReviewer {
			t.Fatalf("factory purpose = %v, want reviewer", req.Purpose)
		}
		return &runtimewireCaptureClient{responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("review"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}}}}, nil
	}

	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		FilesystemContext:     runtimeWireFilesystemContext(t, root),
		Client:                &runtimewireCaptureClient{responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("ok"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}}}},
		ReviewerClientFactory: factory,
		RuntimeSettings: runtimeWireSettings(config.Settings{
			Model:              "gpt-6-sol",
			ModelContextWindow: 200000,
			Reviewer:           config.ReviewerSettings{Frequency: "all", Model: "gpt-6-sol"},
			Timeouts:           config.Timeouts{ModelRequestSeconds: 1},
			Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		}),
	}, RuntimeDependencies{Store: store})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
	if reviewerCalls != 1 {
		t.Fatalf("reviewer factory calls = %d, want 1", reviewerCalls)
	}
}

func TestRuntimeClientFactoryReceivesActivationContext(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "factory-context")
	type contextKey struct{}
	ctx := context.WithValue(context.Background(), contextKey{}, "activation")
	factory := func(got context.Context, req RuntimeClientRequest) (llm.Client, error) {
		if got.Value(contextKey{}) != "activation" {
			t.Fatalf("factory context value = %v, want activation", got.Value(contextKey{}))
		}
		return &runtimewireCaptureClient{responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("ok"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}}}}, nil
	}

	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		ClientFactory:     factory,
		RuntimeSettings: runtimeWireSettings(config.Settings{
			Model:              "gpt-6-sol",
			ModelContextWindow: 200000,
			Reviewer:           config.ReviewerSettings{Frequency: "off"},
			Timeouts:           config.Timeouts{ModelRequestSeconds: 1},
			Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		}),
	}, RuntimeDependencies{
		Store:   store,
		Context: ctx,
	})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
}

func TestRuntimeClientFactoryErrorDoesNotFallBackToProvider(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "factory-error")
	wantErr := errors.New("factory failed")
	calls := 0
	_, err := newTestRuntimeWiring(t, RuntimeInputs{
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		ClientFactory: func(context.Context, RuntimeClientRequest) (llm.Client, error) {
			calls++
			return nil, wantErr
		},
		RuntimeSettings: runtimeWireSettings(config.Settings{
			Model:              "",
			ModelContextWindow: 200000,
			Timeouts:           config.Timeouts{ModelRequestSeconds: 1},
			Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		}),
	}, RuntimeDependencies{Store: store})

	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want factory error", err)
	}
	if calls != 1 {
		t.Fatalf("factory calls = %d, want 1", calls)
	}
	if errors.Is(err, runtime.ErrModelRequired) {
		t.Fatalf("factory error fell through to runtime provider/model validation: %v", err)
	}
}

func TestResumedMainClientPreservesLockedGenerationCapabilities(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "locked-provider-verbosity")
	lockedVerbosity := true
	if err := store.MarkModelDispatchLocked(session.LockedContract{
		Model: "operator-alias",
		ProviderContract: session.LockedProviderCapabilities{
			ProviderID:                "custom-provider",
			SupportsResponsesAPI:      true,
			SupportsProviderVerbosity: &lockedVerbosity,
		},
	}); err != nil {
		t.Fatalf("lock session: %v", err)
	}

	recorder, err := blackbox.StartResponsesStub([]blackbox.RequiredOperation{{
		ID: uuid.New(), Route: blackbox.RouteResponses, Outcome: blackbox.OutcomeStream,
		ResponsePhase: blackbox.NewResponsePhase(blackbox.ResponsePhaseFinal),
	}})
	if err != nil {
		t.Fatalf("StartResponsesStub: %v", err)
	}
	t.Cleanup(func() { _ = recorder.Stop() })

	var mainClient llm.Client
	factory := func(ctx context.Context, req RuntimeClientRequest) (llm.Client, error) {
		if req.Purpose != RuntimeClientPurposeMain {
			t.Fatalf("factory purpose = %v, want main", req.Purpose)
		}
		client, err := NewRuntimeClient(ctx, nil, nil, req)
		if err != nil {
			return nil, err
		}
		mainClient = client
		return client, nil
	}

	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		ClientFactory:     factory,
		RuntimeSettings: runtimeWireSettings(config.Settings{
			Model:      "operator-alias",
			Connection: config.SingleConnection("local"),
			Connections: map[config.ConnectionID]config.ProviderConnection{
				"local": {Protocol: config.ConnectionResponses, Endpoint: textutil.Value(recorder.URL())},
			},
			ModelVerbosity:     config.ModelVerbosityHigh,
			ModelContextWindow: 200000,
			Reviewer:           config.ReviewerSettings{Frequency: "off"},
			Timeouts:           config.Timeouts{ModelRequestSeconds: 1},
			Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		}),
	}, RuntimeDependencies{Store: store})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })

	request := llm.Request{ToolChoiceMode: llm.ToolChoiceModeAutomatic,
		Model:     "operator-alias",
		SessionID: textutil.Value(store.Meta().SessionID),
		Items:     llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("hello")}}),
	}
	request.CodexDispatch, err = llm.NewCodexDispatchContext(llm.CodexDispatchFacts{
		SessionID:   *request.SessionID,
		StepID:      uuid.NewString(),
		RequestKind: llm.CodexRequestKindTurn.Optional(),
	})
	if err != nil {
		t.Fatalf("create generation dispatch identity: %v", err)
	}
	if _, err := mainClient.Generate(context.Background(), request, llm.StreamCallbacks{}); err != nil {
		t.Fatalf("generate through resumed main client: %v", err)
	}

	observed := recorder.Snapshot().Observed
	if len(observed) != 1 {
		t.Fatalf("captured dispatches = %d, want one", len(observed))
	}
	for _, call := range observed {
		var payload struct {
			Text map[string]string `json:"text"`
		}
		if err := json.Unmarshal(call.Body, &payload); err != nil || payload.Text["verbosity"] != "high" {
			t.Fatalf("%s request verbosity = %q, %v", call.Route, payload.Text["verbosity"], err)
		}
	}
}
