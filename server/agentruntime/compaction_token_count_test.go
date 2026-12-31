package runtime

import (
	"strings"
	"testing"

	"core/server/llm"
	"core/shared/textutil"
)

func TestCompletedResponseContextMeasurementAnchorsAcceptedOutput(t *testing.T) {
	for _, count := range []int{0, 100} {
		engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
			Model: "grok-4.7", ContextWindowTokens: 2_000,
		})
		requestItems := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("request")}})
		output := llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleAssistant, Content: textutil.Value(strings.Repeat("response ", 100))}})
		if err := seedMessages(engine, textutil.Value(runtimeTestStepID("context-anchor")), steeringMessageEventNone, []llm.Message{{Role: llm.RoleUser, Content: textutil.Value("request")}, {Role: llm.RoleAssistant, Content: textutil.Value(strings.Repeat("response ", 100))}}...); err != nil {
			t.Fatal(err)
		}
		candidate := newSuccessfulRequestCandidate(engine.connectionSnapshot().TokenEstimator, llm.Request{Model: "grok-4.7", Items: requestItems, ReasoningEffort: "high"}, llm.Response{
			OutputItems: output,
			Usage: llm.Usage{InputTokens: textutil.Value(12), OutputTokens: textutil.Value(8), ContextUsage: &llm.ContextUsage{
				Tokens: count, MeasurementPoint: llm.ContextMeasurementCompletedResponse,
			}},
		})
		if _, err := engine.commitAcceptedResponseCandidate("accepted", candidate, false); err != nil {
			t.Fatal(err)
		}
		if got := engine.ContextUsage().UsedTokens; got != count {
			t.Fatalf("context = %d, want provider measurement %d", got, count)
		}
		later := llm.Message{Role: llm.RoleUser, Content: textutil.Value("later request")}
		if err := seedMessages(engine, textutil.Value(runtimeTestStepID("context-growth")), steeringMessageEventNone, later); err != nil {
			t.Fatal(err)
		}
		want := count + llm.EstimateItemsTokens(engine.connectionSnapshot().TokenEstimator, llm.ItemsFromMessages([]llm.Message{later}))
		if got := engine.ContextUsage().UsedTokens; got != want {
			t.Fatalf("grown context = %d, want %d without repeating accepted output", got, want)
		}
		reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, engine.store.Dir()), &fakeClient{}, newTestToolRegistry(t), Config{
			Model: "grok-4.7", ContextWindowTokens: 2_000,
		})
		if got := reopened.ContextUsage().UsedTokens; got != want {
			t.Fatalf("reopened context = %d, want %d", got, want)
		}
	}
}

func TestMissingContextMeasurementUsesEstimateInsteadOfBilling(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
		Model: "grok-4.7", ContextWindowTokens: 2_000,
	})
	if err := seedMessages(engine, textutil.Value(runtimeTestStepID("context-fallback")), steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("request without context measurement")}); err != nil {
		t.Fatal(err)
	}
	items := engine.transcriptRuntimeState().SnapshotItems()
	candidate := newSuccessfulRequestCandidate(engine.connectionSnapshot().TokenEstimator, llm.Request{Model: "grok-4.7", Items: items, ReasoningEffort: "high"}, llm.Response{
		Usage: llm.Usage{InputTokens: textutil.Value(1900), OutputTokens: textutil.Value(100)},
	})
	if _, err := engine.commitAcceptedResponseCandidate("accepted", candidate, false); err != nil {
		t.Fatal(err)
	}
	if got, want := engine.ContextUsage().UsedTokens, llm.EstimateItemsTokens(engine.connectionSnapshot().TokenEstimator, items); got != want {
		t.Fatalf("context = %d, want estimate %d", got, want)
	}
}

func TestEagerCompactionUsesOnlyConsumedContext(t *testing.T) {
	for _, test := range []struct {
		lead    *int
		trigger int
	}{
		{nil, 239_360},
		{textutil.Value(35_000), 237_000},
	} {
		engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
			Model: "gpt-6-sol", ContextWindowTokens: 272_000, AutoCompactTokenLimit: 250_000,
			MaxTokens: 8_000, PreSubmitCompactionLeadTokens: test.lead, CompactionMode: "local",
		})
		for _, used := range []int{test.trigger - 1, test.trigger} {
			engine.setLastUsage(llm.Usage{ContextUsage: &llm.ContextUsage{Tokens: used, MeasurementPoint: llm.ContextMeasurementCompletedResponse}})
			if got := engine.eagerCompactionEligible(); got != (used >= test.trigger) {
				t.Fatalf("consumed=%d trigger=%d: eligible=%t", used, test.trigger, got)
			}
		}
	}
}

func TestShouldAutoCompactAccountsForMessagesAppendedAfterLastUsage(t *testing.T) {
	t.Parallel()
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
		Model:                 "gpt-6-sol",
		ContextWindowTokens:   2_000,
		AutoCompactTokenLimit: 300,
	})
	engine.setLastUsage(llm.Usage{InputTokens: textutil.Value(120), WindowTokens: 2_000, ContextUsage: &llm.ContextUsage{Tokens: 120, MeasurementPoint: llm.ContextMeasurementInput}})
	if err := seedMessages(engine, textutil.Value(runtimeTestStepID("active-tail")), steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value(strings.Repeat("tail ", 320))}); err != nil {
		t.Fatalf("persist active-tail message: %v", err)
	}
	if usage := engine.ContextUsage(); usage.UsedTokens < 300 {
		t.Fatalf("active-tail usage = %+v, want at least compaction threshold", usage)
	}
	if !engine.compactionBudget().forced() {
		t.Fatal("active-tail growth after the usage checkpoint did not trigger auto compaction")
	}
}

func TestShouldAutoCompactUsesModelVisibleEncryptedReasoningEstimate(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		estimator llm.TokenEstimator
		tokens    int
		compact   bool
	}{
		{"first-party", llm.OpenAITokenEstimator{}, 1_488, false},
		{"compatible", llm.DefaultTokenEstimator{}, 1_900, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
				Model:                 "gpt-6-sol",
				TokenEstimator:        test.estimator,
				ContextWindowTokens:   2_000,
				AutoCompactTokenLimit: 1_500,
			})
			if err := seedMessages(engine, textutil.Value(runtimeTestStepID("reasoning-history")), steeringMessageEventNone, []llm.Message{
				{
					Role:    llm.RoleAssistant,
					Content: textutil.Value("prior"),
					ReasoningItems: []llm.ReasoningItem{{
						ID:               "reasoning-1",
						EncryptedContent: strings.Repeat("e", 4_000),
					}},
				},
				{Role: llm.RoleUser, Content: textutil.Value("next")},
			}...); err != nil {
				t.Fatalf("persist reasoning history: %v", err)
			}

			request := llm.Request{Items: engine.transcriptRuntimeState().SnapshotItems()}
			candidate := newSuccessfulRequestCandidate(test.estimator, request, llm.Response{
				Usage: llm.Usage{InputTokens: textutil.Value(900), WindowTokens: 2_000, ContextUsage: &llm.ContextUsage{Tokens: 900, MeasurementPoint: llm.ContextMeasurementInput}},
			})
			if _, err := engine.commitAcceptedResponseCandidate("accepted-response", candidate, false); err != nil {
				t.Fatalf("commit accepted response: %v", err)
			}

			if usage := engine.ContextUsage(); usage.UsedTokens != test.tokens {
				t.Fatalf("context usage = %+v, want %d", usage, test.tokens)
			}
			if engine.compactionBudget().forced() != test.compact {
				t.Fatalf("compaction eligibility did not use selected provider estimate")
			}
		})
	}
}

func TestWorkflowCompactionUsageUsesSelectedProviderEstimator(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		estimator llm.TokenEstimator
	}{
		{"first-party", llm.OpenAITokenEstimator{}},
		{"compatible", llm.DefaultTokenEstimator{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := remoteCompactionReplacement(1_000, 100, 200_000)
			response.OutputItems[0].EncryptedContent = textutil.Value(strings.Repeat("e", 4_000))
			client := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{response}}
			engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
				Model: "gpt-6-sol", TokenEstimator: test.estimator,
			})
			receipt, err := engine.CompactContextForWorkflowPostCompletion(t.Context())
			if err != nil || !receipt.Committed {
				t.Fatalf("workflow compaction: receipt=%+v error=%v", receipt, err)
			}
			expected := llm.EstimateItemsTokens(test.estimator, response.OutputItems)
			if usage := engine.ContextUsage(); usage.UsedTokens != expected {
				t.Fatalf("saved workflow context usage = %d, want %d", usage.UsedTokens, expected)
			}
		})
	}
}

func TestShouldAutoCompactUsesConfiguredThreshold(t *testing.T) {
	t.Parallel()
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
		Model:                 "gpt-6-sol",
		ContextWindowTokens:   400_000,
		AutoCompactTokenLimit: 360_000,
	})
	if err := seedMessages(engine, textutil.Value(runtimeTestStepID("input")), steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist input: %v", err)
	}
	if usage := engine.ContextUsage(); usage.WindowTokens != 400_000 {
		t.Fatalf("configured context window = %d, want 400000", usage.WindowTokens)
	}
	if engine.compactionBudget().forced() {
		t.Fatal("configured threshold unexpectedly triggered auto compaction")
	}
}

func TestShouldAutoCompactAccountsForReservedOutputBudget(t *testing.T) {
	t.Parallel()
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
		Model:                 "gpt-6-sol",
		ContextWindowTokens:   2_000,
		AutoCompactTokenLimit: 900,
		MaxTokens:             100,
	})
	engine.setLastUsage(llm.Usage{InputTokens: textutil.Value(850), WindowTokens: 2_000, ContextUsage: &llm.ContextUsage{Tokens: 850, MeasurementPoint: llm.ContextMeasurementInput}})
	if !engine.compactionBudget().forced() {
		t.Fatal("reserved output budget did not trigger auto compaction")
	}
}

func TestShouldAutoCompactStaysFalseFarBelowThreshold(t *testing.T) {
	t.Parallel()
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
		Model:                 "gpt-6-sol",
		ContextWindowTokens:   400_000,
		AutoCompactTokenLimit: 100_000,
	})
	if err := seedMessages(engine, textutil.Value(runtimeTestStepID("input")), steeringMessageEventNone, llm.Message{Role: llm.RoleUser, Content: textutil.Value("input")}); err != nil {
		t.Fatalf("persist input: %v", err)
	}
	if engine.compactionBudget().forced() {
		t.Fatal("small estimated context unexpectedly triggered auto compaction")
	}
}
