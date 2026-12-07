package runtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"core/server/llm"
	"core/shared/config"
	"core/shared/textutil"
)

func TestCompactionSelectionUsesInclusiveCutoff(t *testing.T) {
	var calls int
	decision := testCompactionDecision()
	setDecisionTestTarget(decision)
	decision.Request = func(_ context.Context, b llm.DecisionBatch, dispatch func([]byte) error) (llm.DecisionResult, error) {
		calls++
		if err := dispatch([]byte("bounded fixture input")); err != nil {
			return llm.DecisionResult{}, err
		}
		if len(b.State) != 3 || len(b.Questions) != 3 {
			t.Fatalf("batch=%+v", b)
		}
		if calls == 2 {
			want := []string{"first", "third", "fourth"}
			for i, candidate := range b.State {
				if candidate.Text != want[i] {
					t.Fatalf("next compaction candidate %d=%q, want %q", i, candidate.Text, want[i])
				}
			}
			return llm.DecisionResult{}, llm.ErrInvalidRequest
		}
		return llm.DecisionResult{Answers: map[string]float64{b.State[0].Name: 0.65, b.State[1].Name: 0, b.State[2].Name: 0.9}}, nil
	}
	eng := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeCompactionClient{responses: []llm.Response{finalOutputItemResponse("summary"), finalOutputItemResponse("second summary")}}, Config{Decision: decision, Model: "gpt-6-sol", CompactionMode: "local"})
	for _, v := range []string{"first", "second", "third"} {
		if err := eng.steerRuntime(steerMessagesWithPersistenceIntent(steeringPriorityNormal, steeringMessageEventDefault, true, []llm.Message{{Role: llm.RoleUser, Content: textutil.Value(v)}})); err != nil {
			t.Fatal(err)
		}
	}
	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	out := eng.generationContextSnapshot().(pendingGenerationContext).replacement.Output
	if calls != 1 || !slices.Equal(out.selectedMessages, []string{"first", "third"}) {
		t.Fatalf("calls=%d selected=%v", calls, out.selectedMessages)
	}
	buildActiveTurnRequestForTest(t, eng, nil, true)
	if err := eng.steerRuntime(steerMessagesWithPersistenceIntent(steeringPriorityNormal, steeringMessageEventDefault, true, []llm.Message{{Role: llm.RoleUser, Content: textutil.Value("fourth")}})); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	out = eng.generationContextSnapshot().(pendingGenerationContext).replacement.Output
	if calls != 2 || !slices.Equal(out.selectedMessages, []string{"first", "third"}) {
		t.Fatalf("failed selection calls=%d survivors=%v", calls, out.selectedMessages)
	}
}

func TestSelectedMessagesFitReplacement(t *testing.T) {
	d := testCompactionDecision()
	setDecisionTestTarget(d)
	round := 0
	var batches [][]string
	d.Request = func(_ context.Context, b llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
		round++
		values := make(map[string]float64, len(b.State))
		var batch []string
		for _, q := range b.State {
			batch = append(batch, q.Text)
			if round == 1 {
				values[q.Name] = 1
			} else {
				values[q.Name] = 0
			}
		}
		batches = append(batches, batch)
		return llm.DecisionResult{Answers: values}, nil
	}
	engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(100, 1, 16000), remoteCompactionReplacement(100, 1, 16000)}}, Config{Decision: d, Model: "gpt-6-sol", CompactionMode: "native", ContextWindowTokens: 16000, MaxTokens: 128})
	large := strings.Repeat("large ", 15000)
	run := func(messages []string) []string {
		t.Helper()
		for _, text := range messages {
			if err := engine.steerRuntime(steerMessagesWithPersistenceIntent(steeringPriorityNormal, steeringMessageEventDefault, true, []llm.Message{{Role: llm.RoleUser, Content: textutil.Value(text)}})); err != nil {
				t.Fatal(err)
			}
		}
		completeManualEligibilityAgentStep(t, engine)
		scheduleManualCompactionAndWait(t, engine)
		return engine.generationContextSnapshot().(pendingGenerationContext).replacement.Output.selectedMessages
	}
	input := []string{"first", large, "third"}
	if got := run(input); !slices.Equal(got, []string{"first", "third"}) {
		t.Fatalf("saved %d messages; expected only the two fitting instructions", len(got))
	}
	buildActiveTurnRequestForTest(t, engine, nil, true)
	if got := run([]string{"fourth"}); len(got) != 0 {
		t.Fatalf("empty selection saved %d messages", len(got))
	}
	if len(batches) != 2 || !slices.Equal(batches[0], input) || !slices.Equal(batches[1], []string{"first", "third", "fourth"}) {
		t.Fatal("next compaction did not use only saved survivors and new input")
	}
}

func TestDisabledCompactionDecisionSkipsBypass(t *testing.T) {
	model := "jev-latest"
	settings := config.Settings{Decision: config.DecisionSettings{Model: &model, Connection: config.SingleConnection("decision"), Enabled: false}}
	target, err := llm.ResolveDecisionTarget(config.App{Settings: settings})
	if err != nil || target != nil {
		t.Fatalf("disabled target = %+v, %v", target, err)
	}
	engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeCompactionClient{responses: []llm.Response{finalOutputItemResponse("summary")}}, Config{Model: "gpt-6-sol", CompactionMode: "local"})
	if err := engine.steerRuntime(steerMessagesWithPersistenceIntent(steeringPriorityNormal, steeringMessageEventDefault, true, []llm.Message{{Role: llm.RoleUser, Content: textutil.Value("first")}, {Role: llm.RoleUser, Content: textutil.Value("second")}})); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, engine)
	scheduleManualCompactionAndWait(t, engine)
	if len(engine.generationContextSnapshot().(pendingGenerationContext).replacement.Output.selectedMessages) != 0 {
		t.Fatal("disabled selection carried instructions")
	}
	for _, r := range TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, engine).Snapshot) {
		if r.Notice != nil && r.Notice.Decision != nil {
			t.Fatal("disabled selection emitted a warning")
		}
	}
}

func TestDecisionRetriesThenUsesConfiguredNano(t *testing.T) {
	withGenerateRetryDelays(t, []time.Duration{0})
	d := testCompactionDecision()
	setDecisionTestTarget(d)
	calls := 0
	d.Request = func(context.Context, llm.DecisionBatch, func([]byte) error) (llm.DecisionResult, error) {
		calls++
		return llm.DecisionResult{}, errors.New("fixture transport")
	}
	nano := 0
	d.Nano = llm.BindNanoDecision(config.Settings{}, func() (llm.NanoInvocation, error) {
		return func(_ context.Context, _ config.Settings, prepare llm.NanoPrepareRequest) (llm.Response, error) {
			nano++
			req, err := prepare(llm.NanoTarget{Settings: config.Settings{Model: "local-nano", Connection: config.SingleConnection("nano")}})
			if err != nil {
				return llm.Response{}, err
			}
			if req.StructuredOutput == nil || req.ObserveAttempt == nil {
				t.Fatal("expected observed structured fallback")
			}
			return llm.Response{Assistant: llm.Message{Content: textutil.Value(`{"m1":0,"m2":1,"m3":0.8}`)}}, nil
		}, nil
	})
	eng := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: d})
	step := runtimeTestStepID("decision")
	done := setTestActiveStep(eng, step)
	defer done()
	got, err := eng.selectInstructions(t.Context(), step, []string{"a", "b", "c"})
	if err != nil || calls != 2 || nano != 1 || !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("native=%d nano=%d selected=%v err=%v", calls, nano, got, err)
	}
}

func TestCompactionDecisionSplitsOverflow(t *testing.T) {
	d := testCompactionDecision()
	var batches [][]string
	d.Request = func(_ context.Context, b llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
		var texts []string
		for _, v := range b.State {
			texts = append(texts, v.Text)
		}
		batches = append(batches, texts)
		if len(b.State) > 2 || slices.Contains(texts, "oversize") {
			return llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow}
		}
		a := map[string]float64{}
		for _, v := range b.State {
			a[v.Name] = 1
		}
		return llm.DecisionResult{Answers: a}, nil
	}
	setDecisionTestTarget(d)
	eng := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: d})
	step := runtimeTestStepID("decision")
	done := setTestActiveStep(eng, step)
	defer done()
	got, err := eng.selectInstructions(t.Context(), step, []string{"first", "oversize", "third", "fourth"})
	if err != nil || !slices.Equal(got, []string{"first", "third", "fourth"}) || len(batches) != 5 {
		t.Fatalf("batches=%v got=%v err=%v", batches, got, err)
	}
}

func setDecisionTestTarget(d *CompactionDecision) {
	d.Target.ID = "decider"
	d.Target.Model = "local"
}
