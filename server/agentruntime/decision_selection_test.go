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
	est := llm.DefaultTokenEstimator{}
	out := compactionOutput{summary: llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleDeveloper, Content: textutil.Value("summary")}}), selectedMessages: []string{"first", strings.Repeat("large ", 1000), "third"}}
	request := llm.Request{SystemPrompt: "instructions", Items: llm.ItemsFromMessages([]llm.Message{{Role: llm.RoleUser, Content: textutil.Value("next input")}})}
	if err := out.fitSelectedMessages(est, request, 200); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.selectedMessages, []string{"first", "third"}) {
		t.Fatalf("survivors=%q", out.selectedMessages)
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
	d.Nano = func(_ context.Context, prepare llm.NanoPrepareRequest) (llm.Response, error) {
		nano++
		req, err := prepare(llm.NanoTarget{Settings: config.Settings{Model: "local-nano", Connection: config.SingleConnection("nano")}})
		if err != nil {
			return llm.Response{}, err
		}
		if req.StructuredOutput == nil || req.ObserveAttempt == nil {
			t.Fatal("expected observed structured fallback")
		}
		return llm.Response{Assistant: llm.Message{Content: textutil.Value(`{"m1":0,"m2":1,"m3":0.8}`)}}, nil
	}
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
	d.Target.Definition.Protocol = config.ConnectionSystemOne
}
