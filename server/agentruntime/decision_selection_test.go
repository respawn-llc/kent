package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

func TestPreservedReminderGroupsOriginalTimes(t *testing.T) {
	today := time.Date(2026, 12, 29, 9, 5, 0, 0, time.Local)
	yesterday := today.Add(-10 * time.Hour)
	messages := []session.PreservedInstruction{{Text: "a", At: &yesterday}, {Text: "b", At: &yesterday}, {Text: "c", At: &today}}
	for _, tc := range []struct {
		messages []session.PreservedInstruction
		want     string
	}{
		{messages[2:], "09:05 c"},
		{messages[:2], "2026-12-28\n23:05 a\n23:05 b"},
		{messages, "2026-12-28\n23:05 a\n23:05 b\n2026-12-29\n09:05 c"},
		{[]session.PreservedInstruction{{Text: "  untimed\n"}, messages[2]}, "  untimed\n\n09:05 c"},
	} {
		instructions := session.CompactionPreservedInstructions{Introduction: "intro", Messages: tc.messages}
		reminder := selectedUserReminder(instructions, today)
		if *reminder.Content != "intro\n\n"+tc.want {
			t.Errorf("formatted times: %q", *reminder.Content)
		}
		replacement := streamScanTestEvent(t, "history_replaced", historyReplacementPayload{
			CompactionNumber: textutil.Value(1), CommittedEntryStart: textutil.Value(0),
			Output: &compactionOutput{
				summary: llm.ItemsFromMessages([]llm.Message{{
					Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value("summary"),
				}}),
				preservedInstructions: &instructions,
			},
		})
		generation, err := session.NewEventRecord(2, nil, session.GenerationContextRecord{
			ReminderDate: &today,
			BeforeSummary: []session.MessageRecord{{
				Role: session.MessageRoleDeveloper, MessageType: textutil.Value(session.MessageTypeAgentsMD), Content: textutil.Value("context"),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		page, err := segmentPageFromWindow(session.EventRecordWindow{Records: []session.EventRecord{replacement, generation}}, "")
		if err != nil {
			t.Fatal(err)
		}
		assertReminderPage(t, page, *reminder.Content, len(tc.messages))
	}
}

func (output compactionOutput) preservedMessages() []string {
	if output.preservedInstructions == nil {
		return nil
	}
	texts := make([]string, len(output.preservedInstructions.Messages))
	for i, message := range output.preservedInstructions.Messages {
		texts[i] = message.Text
	}
	return texts
}

func TestCompactionSelectionUsesInclusiveCutoff(t *testing.T) {
	var calls int
	decision := testCompactionDecision()
	setDecisionTestTarget(decision)
	decision.Request = func(_ context.Context, b llm.DecisionBatch, dispatch func([]byte) error) (llm.DecisionResult, error) {
		calls++
		if err := dispatch([]byte("bounded fixture input")); err != nil {
			return llm.DecisionResult{}, err
		}
		if len(b.State.Messages) != 3 || len(b.Questions) != 3 {
			t.Fatalf("batch=%+v", b)
		}
		if calls == 2 {
			want := []string{"first", "third", "fourth"}
			for i, candidate := range b.State.Messages {
				if candidate.Text != want[i] {
					t.Fatalf("next compaction candidate %d=%q, want %q", i, candidate.Text, want[i])
				}
			}
			return llm.DecisionResult{}, llm.ErrInvalidRequest
		}
		return llm.DecisionResult{Answers: map[string]float64{b.State.Messages[0].Name: 0.65, b.State.Messages[1].Name: 0, b.State.Messages[2].Name: 0.9}}, nil
	}
	eng := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeCompactionClient{responses: []llm.Response{finalOutputItemResponse("summary"), finalOutputItemResponse("second summary")}}, Config{Decision: decision, Model: "gpt-6-sol", CompactionMode: "local"})
	for _, v := range []string{"first", "second", "third"} {
		if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value(v)}); err != nil {
			t.Fatal(err)
		}
	}
	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	out := eng.generationContextSnapshot().(pendingGenerationContext).replacement.Output
	if calls != 1 || !slices.Equal(out.preservedMessages(), []string{"first", "third"}) {
		t.Fatalf("calls=%d selected=%v", calls, out.preservedMessages())
	}
	buildActiveTurnRequestForTest(t, eng, nil, true)
	if err := seedMessages(eng, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("fourth")}); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, eng)
	scheduleManualCompactionAndWait(t, eng)
	out = eng.generationContextSnapshot().(pendingGenerationContext).replacement.Output
	if calls != 2 || !slices.Equal(out.preservedMessages(), []string{"first", "third"}) {
		t.Fatalf("failed selection calls=%d survivors=%v", calls, out.preservedMessages())
	}
}

func TestSelectedMessagesFitReplacement(t *testing.T) {
	d := testCompactionDecision()
	setDecisionTestTarget(d)
	round := 0
	var batches [][]string
	d.Request = func(_ context.Context, b llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
		round++
		values := make(map[string]float64, len(b.State.Messages))
		var batch []string
		for _, q := range b.State.Messages {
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
	run := func(messages []string) llm.Request {
		t.Helper()
		for _, text := range messages {
			if err := seedMessages(engine, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value(text)}); err != nil {
				t.Fatal(err)
			}
		}
		completeManualEligibilityAgentStep(t, engine)
		scheduleManualCompactionAndWait(t, engine)
		return buildActiveTurnRequestForTest(t, engine, nil, true)
	}
	input := []string{"first", large, "third"}
	body := providerReminderBody(t, run(input))
	assertReminderPage(t, mustEngineNewestSegmentPage(t, engine), body, 2)
	run([]string{"fourth"})
	newest := mustEngineNewestSegmentPage(t, engine)
	for _, fact := range TranscriptCommittedRowFactsFromSnapshot(newest.Snapshot) {
		if fact.Notice != nil && fact.Notice.Reason == transcript.NoticeReasonPreservedInstructions {
			t.Fatal("empty selection projected a reminder")
		}
	}
	older, err := engine.TranscriptSegmentPage(newest.OlderCursor)
	if err != nil {
		t.Fatal(err)
	}
	assertReminderPage(t, older, body, 2)
	if len(batches) != 2 || !slices.Equal(batches[0], input) || !slices.Equal(batches[1], []string{"first", "third", "fourth"}) {
		t.Fatal("next compaction did not use only saved survivors and new input")
	}
}

func TestCompactionOmitsReminderWhenEstimateCannotBuildContinuationRequest(t *testing.T) {
	diagnostics := make(chan error, 1)
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(compactionEstimateDiagnostics{
		Handler: slog.NewTextHandler(io.Discard, nil),
		errors:  diagnostics,
	}))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	decision := testCompactionDecision()
	setDecisionTestTarget(decision)
	client := &fakeCompactionClient{compactionResponses: []llm.CompactionResponse{remoteCompactionReplacement(100, 1, 16000)}}
	var warnings []TranscriptCommittedRowFact
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), client, tools.NewRegistry(), Config{
		Decision: decision, Model: "gpt-6-sol", CompactionMode: "native",
		// Native compaction accepts an empty tool set. The continuation
		// request built for estimation rejects it in shell-command mode.
		WorkflowPrompt: &workflowruntime.PromptContract{CompletionMode: workflowruntime.CompletionModeShellCommand},
		OnEvent: func(event Event) {
			for _, row := range TranscriptCommittedRowFactsFromEvent(event) {
				if row.Notice != nil && row.Notice.Decision != nil {
					warnings = append(warnings, row)
				}
			}
		},
	})
	if err := seedMessages(engine, nil, steeringMessageEventDefault, llm.Message{Role: llm.RoleUser, Content: textutil.Value("keep this instruction")}); err != nil {
		t.Fatal(err)
	}
	completeManualEligibilityAgentStep(t, engine)
	scheduleManualCompactionAndWait(t, engine)
	if engine.CompactionCount() != 1 {
		t.Fatal("ordinary compaction did not commit")
	}
	for _, row := range TranscriptCommittedRowFactsFromSnapshot(mustEngineNewestSegmentPage(t, engine).Snapshot) {
		if row.Notice != nil && row.Notice.PreservedInstructions != nil {
			t.Fatalf("paged transcript contains an unestimated reminder: %+v", row.Notice)
		}
	}
	select {
	case err := <-diagnostics:
		if !errors.Is(err, llm.ErrInvalidRequest) {
			t.Fatalf("estimation diagnostic = %v, want invalid request", err)
		}
	default:
		t.Fatal("missing estimation diagnostic")
	}
	if len(warnings) != 0 {
		t.Fatalf("live transcript contains %d Decision warnings after estimate failure", len(warnings))
	}
}

type compactionEstimateDiagnostics struct {
	slog.Handler
	errors chan<- error
}

func (h compactionEstimateDiagnostics) Handle(ctx context.Context, record slog.Record) error {
	if record.Level == slog.LevelWarn {
		record.Attrs(func(attr slog.Attr) bool {
			if err, ok := attr.Value.Any().(error); attr.Key == "error" && ok {
				select {
				case h.errors <- err:
				default:
				}
			}
			return true
		})
	}
	return h.Handler.Handle(ctx, record)
}

func TestDecisionRetriesThenUsesConfiguredNano(t *testing.T) {
	withGenerateRetryDelays(t, []time.Duration{0})
	d := testCompactionDecision()
	setDecisionTestTarget(d)
	calls := 0
	var candidates []llm.DecisionCandidate
	d.Request = func(_ context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
		calls++
		candidates = batch.State.Messages
		return llm.DecisionResult{}, errors.New("fixture transport")
	}
	nano := 0
	d.Nano = llm.BindNanoDecision(config.Settings{}, func() (llm.NanoInvocation, error) {
		return func(_ context.Context, _ config.Settings, prepare llm.NanoPrepareRequest) (llm.Response, *config.ConnectionID, error) {
			nano++
			id := config.ConnectionID("nano")
			req, err := prepare(llm.NanoTarget{Settings: config.Settings{Model: "local-nano", Connection: config.SingleConnection(id)}})
			if err != nil {
				return llm.Response{}, &id, err
			}
			if req.StructuredOutput == nil || req.ObserveAttempt == nil {
				t.Fatal("expected observed structured fallback")
			}
			input := llm.MessagesFromItems(req.Items)
			if len(input) != 1 || input[0].Role != llm.RoleUser || input[0].Content == nil || req.SystemPrompt == "" {
				t.Fatal("expected a system policy and a single user data payload")
			}
			var payload struct {
				Messages []llm.DecisionCandidate `json:"messages"`
			}
			decoder := json.NewDecoder(strings.NewReader(*input[0].Content))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&payload); err != nil || !slices.Equal(payload.Messages, candidates) {
				t.Fatalf("Nano must receive only the original named candidates: %+v, %v", payload, err)
			}
			return llm.Response{Assistant: llm.Message{Content: textutil.Value(`{"m1":0,"m2":1,"m3":0.8}`)}}, &id, nil
		}, nil
	})
	eng := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: d})
	step, done := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer done()
	input := []session.PreservedInstruction{{Text: "a"}, {Text: "b"}, {Text: "c"}}
	got, err := eng.selectInstructions(t.Context(), step, input)
	if err != nil || calls != 2 || nano != 1 || !slices.Equal(got, input[1:]) {
		t.Fatalf("native=%d nano=%d selected=%v err=%v", calls, nano, got, err)
	}
}

func TestCompactionDecisionSplitsOverflow(t *testing.T) {
	d := testCompactionDecision()
	var batches [][]string
	d.Request = func(_ context.Context, b llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
		var texts []string
		for _, v := range b.State.Messages {
			texts = append(texts, v.Text)
		}
		batches = append(batches, texts)
		if len(b.State.Messages) > 2 || slices.Contains(texts, "oversize") {
			return llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow}
		}
		a := map[string]float64{}
		for _, v := range b.State.Messages {
			a[v.Name] = 1
		}
		return llm.DecisionResult{Answers: a}, nil
	}
	setDecisionTestTarget(d)
	eng := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: d})
	step, done := holdActiveTestRun(t, eng, ActiveKindUserTurn)
	defer done()
	input := []session.PreservedInstruction{{Text: "first"}, {Text: "oversize"}, {Text: "third"}, {Text: "fourth"}}
	got, err := eng.selectInstructions(t.Context(), step, input)
	if err != nil || !slices.Equal(got, []session.PreservedInstruction{input[0], input[2], input[3]}) || len(batches) != 5 {
		t.Fatalf("batches=%v got=%v err=%v", batches, got, err)
	}
}

func setDecisionTestTarget(d *CompactionDecision) {
	d.Target.ID = "decider"
	d.Target.Model = "local"
}
