package runtime

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/server/tools"
	"core/shared/textutil"
)

type overloadTimingClient struct {
	fakeCompactionClient
	mu              sync.Mutex
	startedAt       time.Time
	generationTimes []time.Duration
	compactionTimes []time.Duration
}

func (c *overloadTimingClient) Generate(ctx context.Context, request llm.Request, callbacks llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	c.generationTimes = append(c.generationTimes, time.Since(c.startedAt))
	c.mu.Unlock()
	return c.fakeCompactionClient.Generate(ctx, request, callbacks)
}

func (c *overloadTimingClient) Compact(ctx context.Context, request llm.CompactionRequest) (llm.CompactionResponse, error) {
	c.mu.Lock()
	c.compactionTimes = append(c.compactionTimes, time.Since(c.startedAt))
	c.mu.Unlock()
	return c.fakeCompactionClient.Compact(ctx, request)
}

func (c *overloadTimingClient) setStartTime() {
	c.mu.Lock()
	c.startedAt = time.Now()
	c.generationTimes = nil
	c.compactionTimes = nil
	c.mu.Unlock()
}

func (c *overloadTimingClient) attemptTimes() ([]time.Duration, []time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.generationTimes...), append([]time.Duration(nil), c.compactionTimes...)
}

func TestSubmitUserMessagePollsProviderOverloadOnTheSamePreparedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &overloadTimingClient{
			fakeCompactionClient: fakeCompactionClient{
				errors:    []error{&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}, nil},
				responses: []llm.Response{finalTextResponse("completed")},
			},
		}
		engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
		client.setStartTime()

		assistant, err := engine.SubmitUserMessage(t.Context(), "continue the work")
		if err != nil {
			t.Fatalf("SubmitUserMessage: %v", err)
		}
		if assistant.Content == nil || *assistant.Content != "completed" {
			t.Fatalf("assistant response = %+v, want the successful second attempt", assistant)
		}
		generationTimes, _ := client.attemptTimes()
		if len(generationTimes) != 2 || generationTimes[0] != 0 || generationTimes[1] != 20*time.Second {
			t.Fatalf("Agent Step attempts at %v, want second attempt after 20 seconds", generationTimes)
		}
		client.fakeCompactionClient.mu.Lock()
		requests := append([]llm.Request(nil), client.fakeCompactionClient.calls...)
		client.fakeCompactionClient.mu.Unlock()
		if len(requests) != 2 || !reflect.DeepEqual(requests[0], requests[1]) {
			t.Fatalf("Agent Step requests = %d, want the same prepared request on both attempts", len(requests))
		}
	})
}

func TestManualCompactionPollsProviderOverloadForLocalAndNativeCompaction(t *testing.T) {
	for _, mode := range []string{"local", "native"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &overloadTimingClient{
					fakeCompactionClient: fakeCompactionClient{
						responses: []llm.Response{finalTextResponse("seed turn"), finalTextResponse("local summary")},
						errors:    []error{nil, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}, nil},
						compactionErrors: []error{
							&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload},
							nil,
						},
						compactionResponses: []llm.CompactionResponse{
							remoteCompactionReplacement(100, 10, 200_000),
						},
					},
				}
				engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
					Model:          "gpt-6-sol",
					CompactionMode: mode,
				})
				if _, err := engine.SubmitUserMessage(t.Context(), "seed the transcript"); err != nil {
					t.Fatalf("seed transcript: %v", err)
				}
				client.setStartTime()

				if err := engine.CompactContext(t.Context(), ""); err != nil {
					t.Fatalf("CompactContext: %v", err)
				}
				waitEngineLifecycleTasks(t, engine)

				generationTimes, compactionTimes := client.attemptTimes()
				var attempts []time.Duration
				if mode == "local" {
					attempts = generationTimes
				} else {
					attempts = compactionTimes
				}
				if len(attempts) != 2 || attempts[0] != 0 || attempts[1] != 20*time.Second {
					t.Fatalf("%s compaction attempts at %v, want second attempt after 20 seconds", mode, attempts)
				}
				client.fakeCompactionClient.mu.Lock()
				generationRequests := append([]llm.Request(nil), client.fakeCompactionClient.calls...)
				compactionRequests := append([]llm.CompactionRequest(nil), client.fakeCompactionClient.compactionCalls...)
				client.fakeCompactionClient.mu.Unlock()
				if mode == "local" {
					requests := generationRequests[1:]
					if len(requests) != 2 || !reflect.DeepEqual(requests[0], requests[1]) {
						t.Fatalf("local compaction requests = %d, want the same prepared request on both attempts", len(requests))
					}
				} else if len(compactionRequests) != 2 || !reflect.DeepEqual(compactionRequests[0], compactionRequests[1]) {
					t.Fatalf("native compaction requests = %d, want the same prepared request on both attempts", len(compactionRequests))
				}
			})
		})
	}
}

func TestEagerSpeculativeCompactionKeepsSingleOverloadAttemptAndSuccessfulTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &overloadTimingClient{
			fakeCompactionClient: fakeCompactionClient{
				responses: []llm.Response{{
					Assistant: finalTextResponse("successful turn").Assistant,
					Usage: llm.Usage{
						InputTokens:  textutil.Value(1_900),
						WindowTokens: 2_000,
						ContextUsage: &llm.ContextUsage{
							Tokens: 1_900, MeasurementPoint: llm.ContextMeasurementInput,
						},
					},
				}},
				compactionErrors: []error{&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}},
			},
		}
		engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
			Model:                         "gpt-6-sol",
			CompactionMode:                "native",
			ContextWindowTokens:           2_000,
			AutoCompactTokenLimit:         1_900,
			PreSubmitCompactionLeadTokens: textutil.Value(350),
		})
		client.setStartTime()

		assistant, err := engine.SubmitUserMessage(t.Context(), "finish and compact")
		if err != nil {
			t.Fatalf("SubmitUserMessage: %v", err)
		}
		if assistant.Content == nil || *assistant.Content != "successful turn" {
			t.Fatalf("assistant response = %+v, want completed turn", assistant)
		}
		waitEngineLifecycleTasks(t, engine)
		_, compactionTimes := client.attemptTimes()
		if len(compactionTimes) != 1 || compactionTimes[0] != 0 {
			t.Fatalf("eager speculative compaction attempts at %v, want one immediate attempt", compactionTimes)
		}
		client.fakeCompactionClient.mu.Lock()
		compactionRequests := append([]llm.CompactionRequest(nil), client.fakeCompactionClient.compactionCalls...)
		client.fakeCompactionClient.mu.Unlock()
		if len(compactionRequests) != 1 {
			t.Fatalf("eager speculative compaction requests = %d, want one", len(compactionRequests))
		}
		preservedInput := false
		for _, item := range compactionRequests[0].Items {
			if item.Content != nil && *item.Content == "successful turn" {
				preservedInput = true
			}
		}
		if !preservedInput {
			t.Fatal("eager speculative compaction request omitted the preceding successful turn")
		}
		preservedTurn := false
		for _, item := range engine.transcriptRuntimeState().SnapshotItems() {
			preservedTurn = preservedTurn || item.Content != nil && *item.Content == "successful turn"
		}
		if !preservedTurn {
			t.Fatal("failed eager compaction removed the preceding successful turn")
		}
	})
}

func TestTryInterruptActiveRunStopsProviderOverloadPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		activityChanged := make(chan struct{}, 8)
		client := &overloadTimingClient{
			fakeCompactionClient: fakeCompactionClient{
				errors: []error{&llm.ProviderAPIError{Code: llm.UnifiedErrorCodeProviderOverload}},
			},
		}
		engine := mustNewTestEngine(t, mustCreateTestSession(t), client, tools.NewRegistry(), Config{
			Model: "gpt-6-sol",
			OnEvent: func(event Event) {
				if event.Kind == EventRuntimeActivityChanged {
					select {
					case activityChanged <- struct{}{}:
					default:
					}
				}
			},
		})
		done := make(chan error, 1)
		go func() {
			_, err := engine.SubmitUserMessage(t.Context(), "stop during provider recovery")
			done <- err
		}()

		polling := false
		for !polling {
			<-activityChanged
			active := engine.ActiveStepSnapshot()
			polling = active != nil && active.ProviderOverloadReason != nil
		}
		stopped, err := engine.TryInterruptActiveRun()
		if err != nil || !stopped {
			t.Fatalf("TryInterruptActiveRun = %t, %v; want ordinary Stop to interrupt", stopped, err)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped user turn error = %v, want context cancellation", err)
			}
		default:
			t.Fatal("stopped Agent Step did not finish")
		}
		generationTimes, _ := client.attemptTimes()
		if len(generationTimes) != 1 {
			t.Fatalf("provider attempts after Stop = %d, want no retry after the scheduled wait", len(generationTimes))
		}
		interrupted := false
		for _, message := range engine.transcriptRuntimeState().SnapshotMessages() {
			interrupted = interrupted ||
				(message.MessageType != nil && *message.MessageType == llm.MessageTypeInterruption)
		}
		if !interrupted {
			t.Fatal("Stop did not publish the ordinary interruption message")
		}
	})
}
