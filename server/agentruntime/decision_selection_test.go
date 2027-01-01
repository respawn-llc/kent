package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
	"golang.org/x/sync/semaphore"
)

type controlledDecisionReply struct {
	result llm.DecisionResult
	err    error
}

type controlledDecisionRequest struct {
	batch          llm.DecisionBatch
	replies        chan controlledDecisionReply
	cancelObserved chan struct{}
	stop           chan struct{}
}

type controlledDecisionProvider struct {
	requests chan *controlledDecisionRequest
	shutdown chan struct{}
}

func newControlledDecisionProvider(t *testing.T, capacity int) *controlledDecisionProvider {
	t.Helper()
	provider := &controlledDecisionProvider{
		requests: make(chan *controlledDecisionRequest, capacity),
		shutdown: make(chan struct{}),
	}
	t.Cleanup(func() { close(provider.shutdown) })
	return provider
}

func (p *controlledDecisionProvider) request(ctx context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
	call := &controlledDecisionRequest{
		batch:          batch,
		replies:        make(chan controlledDecisionReply, 1),
		cancelObserved: make(chan struct{}, 1),
		stop:           make(chan struct{}),
	}
	select {
	case p.requests <- call:
	case <-ctx.Done():
		return llm.DecisionResult{}, ctx.Err()
	}
	select {
	case reply := <-call.replies:
		return reply.result, reply.err
	case <-ctx.Done():
		call.cancelObserved <- struct{}{}
		select {
		case <-call.stop:
		case <-p.shutdown:
		}
		return llm.DecisionResult{}, ctx.Err()
	}
}

func (p *controlledDecisionProvider) availableRequests() []*controlledDecisionRequest {
	var requests []*controlledDecisionRequest
	for {
		select {
		case request := <-p.requests:
			requests = append(requests, request)
		default:
			return requests
		}
	}
}

func (r *controlledDecisionRequest) texts() []string {
	texts := make([]string, len(r.batch.State.Messages))
	for index, candidate := range r.batch.State.Messages {
		texts[index] = candidate.Text
	}
	return texts
}

func (r *controlledDecisionRequest) answers(keep func(string) bool) map[string]float64 {
	answers := make(map[string]float64, len(r.batch.State.Messages))
	for _, candidate := range r.batch.State.Messages {
		if keep(candidate.Text) {
			answers[candidate.Name] = 1
		} else {
			answers[candidate.Name] = 0
		}
	}
	return answers
}

func (r *controlledDecisionRequest) reply(result llm.DecisionResult, err error) {
	r.replies <- controlledDecisionReply{result: result, err: err}
}

func (r *controlledDecisionRequest) stopAfterCancellation() {
	close(r.stop)
}

type controlledDecisionSelection struct {
	cancel context.CancelFunc
	result chan decisionSelectionResult
}

type decisionSelectionResult struct {
	messages []session.PreservedInstruction
	err      error
}

func startControlledDecisionSelection(
	t *testing.T,
	engine *Engine,
	step string,
	messages []session.PreservedInstruction,
) *controlledDecisionSelection {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	selection := &controlledDecisionSelection{cancel: cancel, result: make(chan decisionSelectionResult, 1)}
	go func() {
		selected, err := engine.selectInstructions(ctx, step, messages)
		selection.result <- decisionSelectionResult{messages: selected, err: err}
	}()
	t.Cleanup(selection.cancel)
	return selection
}

func TestCompactionDecisionRunsIndependentBatchesConcurrentlyInInputOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batchSize = 20
		maxQuestions := batchSize
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Target.Limits.MaxQuestions = &maxQuestions
		decision.Permits = semaphore.NewWeighted(5)
		provider := newControlledDecisionProvider(t, 5)
		decision.Request = provider.request
		input := make([]session.PreservedInstruction, 100)
		textToIndex := make(map[string]int, len(input))
		firstTextToGroup := make(map[string]int, len(input)/batchSize)
		for index := range input {
			text := "instruction " + strconv.Itoa(index)
			input[index] = session.PreservedInstruction{Text: text}
			textToIndex[text] = index
			if index%batchSize == 0 {
				firstTextToGroup[text] = index / batchSize
			}
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		selection := startControlledDecisionSelection(t, engine, "00000000-0000-4000-8000-000000000003", input)
		synctest.Wait()
		pending := provider.availableRequests()
		if len(pending) != 5 {
			t.Fatalf("admitted batches = %d, want five before releasing any", len(pending))
		}

		batchesByGroup := make(map[int]*controlledDecisionRequest, len(pending))
		for _, request := range pending {
			if len(request.batch.State.Messages) != batchSize || len(request.batch.Questions) != batchSize {
				t.Fatalf("batch has %d messages and %d questions, want %d each", len(request.batch.State.Messages), len(request.batch.Questions), batchSize)
			}
			group, ok := firstTextToGroup[request.batch.State.Messages[0].Text]
			if !ok || group < 0 || group >= 5 {
				t.Fatalf("unexpected or duplicate request group starting with %q", request.batch.State.Messages[0].Text)
			}
			if _, exists := batchesByGroup[group]; exists {
				t.Fatalf("duplicate request group starting with %q", request.batch.State.Messages[0].Text)
			}
			for offset, candidate := range request.batch.State.Messages {
				index := group*batchSize + offset
				if candidate.Text != input[index].Text {
					t.Fatalf("group %d message %d = %q, want %q", group, offset, candidate.Text, input[index].Text)
				}
				if _, exists := request.batch.Questions[candidate.Name]; !exists {
					t.Fatalf("question for message %q was missing from the provider batch", candidate.Text)
				}
			}
			batchesByGroup[group] = request
		}

		for group := 4; group >= 0; group-- {
			request := batchesByGroup[group]
			request.reply(llm.DecisionResult{Answers: request.answers(func(text string) bool {
				return textToIndex[text]%batchSize == group
			})}, nil)
			synctest.Wait()
		}
		got := <-selection.result
		if got.err != nil {
			t.Fatalf("select instructions: %v", got.err)
		}
		want := make([]session.PreservedInstruction, 0, 5)
		for group := range 5 {
			want = append(want, input[group*batchSize+group])
		}
		if !slices.Equal(got.messages, want) {
			t.Fatalf("selected messages = %v, want %v", got.messages, want)
		}
	})
}

func TestCompactionDecisionCapacityIsSharedAcrossSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		firstDecision := testCompactionDecision()
		setDecisionTestTarget(firstDecision)
		firstDecision.Permits = semaphore.NewWeighted(1)
		secondDecision := *firstDecision
		provider := newControlledDecisionProvider(t, 2)
		firstDecision.Request = provider.request
		secondDecision.Request = provider.request

		firstEngine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: firstDecision})
		secondEngine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: &secondDecision})
		firstInput := []session.PreservedInstruction{{Text: "first session one"}, {Text: "first session two"}, {Text: "first session three"}}
		secondInput := []session.PreservedInstruction{{Text: "second session one"}, {Text: "second session two"}, {Text: "second session three"}}
		first := startControlledDecisionSelection(t, firstEngine, "00000000-0000-4000-8000-000000000007", firstInput)
		synctest.Wait()
		firstRequest := provider.availableRequests()
		if len(firstRequest) != 1 {
			t.Fatalf("first Session requests = %d, want one held request", len(firstRequest))
		}

		second := startControlledDecisionSelection(t, secondEngine, "00000000-0000-4000-8000-000000000008", secondInput)
		synctest.Wait()
		if waiting := provider.availableRequests(); len(waiting) != 0 {
			t.Fatalf("second Session reached provider while first reply held: %d requests", len(waiting))
		}

		firstRequest[0].reply(llm.DecisionResult{Answers: firstRequest[0].answers(func(string) bool { return true })}, nil)
		synctest.Wait()
		secondRequest := provider.availableRequests()
		if len(secondRequest) != 1 {
			t.Fatalf("requests admitted after first reply = %d, want the waiting Session batch", len(secondRequest))
		}
		secondRequest[0].reply(llm.DecisionResult{Answers: secondRequest[0].answers(func(string) bool { return true })}, nil)
		synctest.Wait()

		firstResult := <-first.result
		secondResult := <-second.result
		if firstResult.err != nil || !slices.Equal(firstResult.messages, firstInput) {
			t.Fatalf("first Session selection = (%v, %v), want all first Session messages", firstResult.messages, firstResult.err)
		}
		if secondResult.err != nil || !slices.Equal(secondResult.messages, secondInput) {
			t.Fatalf("second Session selection = (%v, %v), want all second Session messages", secondResult.messages, secondResult.err)
		}
	})
}

func TestCompactionDecisionFailureCancelsActiveAndWaitingBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batchSize = 20
		maxQuestions := batchSize
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Target.Limits.MaxQuestions = &maxQuestions
		decision.Permits = semaphore.NewWeighted(2)
		provider := newControlledDecisionProvider(t, 4)
		decision.Request = provider.request
		input := make([]session.PreservedInstruction, 80)
		for index := range input {
			input[index] = session.PreservedInstruction{Text: "instruction " + strconv.Itoa(index)}
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		selection := startControlledDecisionSelection(t, engine, "00000000-0000-4000-8000-000000000005", input)
		synctest.Wait()
		started := provider.availableRequests()
		if len(started) != 2 {
			t.Fatalf("active batches = %d, want two", len(started))
		}

		successfulBatch, failingBatch := started[0], started[1]
		successfulBatch.reply(llm.DecisionResult{Answers: successfulBatch.answers(func(string) bool { return true })}, nil)
		synctest.Wait()
		next := provider.availableRequests()
		if len(next) != 1 {
			t.Fatalf("newly admitted requests after one success = %d, want one", len(next))
		}
		activeSibling := next[0]
		synctest.Wait()
		if extra := provider.availableRequests(); len(extra) != 0 {
			t.Fatalf("waiting batches reached the provider while both permits were occupied: %d", len(extra))
		}

		failingBatch.reply(llm.DecisionResult{}, llm.ErrInvalidRequest)
		synctest.Wait()
		select {
		case <-activeSibling.cancelObserved:
		default:
			t.Fatal("active sibling did not observe terminal-failure cancellation")
		}
		select {
		case got := <-selection.result:
			t.Fatalf("selection returned before its active sibling stopped: %+v", got)
		default:
		}
		if extra := provider.availableRequests(); len(extra) != 0 {
			t.Fatalf("cancelled waiting batches reached the provider: %d", len(extra))
		}

		activeSibling.stopAfterCancellation()
		synctest.Wait()
		got := <-selection.result
		if !errors.Is(got.err, llm.ErrInvalidRequest) || len(got.messages) != 0 {
			t.Fatalf("selection after terminal failure = (%v, %v), want no partial messages and invalid request", got.messages, got.err)
		}
	})
}

func TestCompactionDecisionInterruptionWaitsForActiveBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batchSize = 20
		maxQuestions := batchSize
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Target.Limits.MaxQuestions = &maxQuestions
		decision.Permits = semaphore.NewWeighted(2)
		provider := newControlledDecisionProvider(t, 3)
		decision.Request = provider.request
		input := make([]session.PreservedInstruction, 60)
		for index := range input {
			input[index] = session.PreservedInstruction{Text: "instruction " + strconv.Itoa(index)}
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		selection := startControlledDecisionSelection(t, engine, "00000000-0000-4000-8000-000000000006", input)
		synctest.Wait()
		active := provider.availableRequests()
		if len(active) != 2 || active[0] == active[1] {
			t.Fatalf("active batches = %d, want two", len(active))
		}
		if waiting := provider.availableRequests(); len(waiting) != 0 {
			t.Fatalf("waiting batch reached the provider before interruption: %d", len(waiting))
		}

		selection.cancel()
		synctest.Wait()
		for _, call := range active {
			select {
			case <-call.cancelObserved:
			default:
				t.Fatal("active provider request did not observe interruption")
			}
		}
		select {
		case got := <-selection.result:
			t.Fatalf("selection returned before active provider requests stopped: %+v", got)
		default:
		}
		if waiting := provider.availableRequests(); len(waiting) != 0 {
			t.Fatalf("cancelled waiting batch reached the provider: %d", len(waiting))
		}
		for _, call := range active {
			call.stopAfterCancellation()
		}
		synctest.Wait()
		got := <-selection.result
		if !errors.Is(got.err, context.Canceled) || len(got.messages) != 0 {
			t.Fatalf("interrupted selection = (%v, %v), want no partial messages and cancellation", got.messages, got.err)
		}
	})
}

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
			answers := make(map[string]float64, len(candidates))
			for _, candidate := range candidates {
				switch candidate.Text {
				case "a":
					answers[candidate.Name] = 0
				case "b":
					answers[candidate.Name] = 1
				default:
					answers[candidate.Name] = 0.8
				}
			}
			encoded, err := json.Marshal(answers)
			if err != nil {
				return llm.Response{}, &id, err
			}
			return llm.Response{Assistant: llm.Message{Content: textutil.Value(string(encoded))}}, &id, nil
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
	synctest.Test(t, func(t *testing.T) {
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Permits = semaphore.NewWeighted(3)
		provider := newControlledDecisionProvider(t, 5)
		decision.Request = provider.request

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		input := []session.PreservedInstruction{{Text: "first"}, {Text: "oversize"}, {Text: "third"}, {Text: "fourth"}}
		selection := startControlledDecisionSelection(t, engine, "00000000-0000-4000-8000-000000000004", input)
		synctest.Wait()
		rootRequests := provider.availableRequests()
		if len(rootRequests) != 1 || !slices.Equal(rootRequests[0].texts(), []string{"first", "oversize", "third", "fourth"}) {
			t.Fatalf("initial overflow requests = %d, want one request with all candidates", len(rootRequests))
		}
		rootRequests[0].reply(llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow})
		synctest.Wait()

		children := provider.availableRequests()
		if len(children) != 2 {
			t.Fatalf("first split admitted %d children while both were ready, want two", len(children))
		}
		var left, right *controlledDecisionRequest
		for _, request := range children {
			switch {
			case slices.Equal(request.texts(), []string{"first", "oversize"}):
				left = request
			case slices.Equal(request.texts(), []string{"third", "fourth"}):
				right = request
			}
		}
		if left == nil || right == nil {
			t.Fatalf("first split contents = %v and %v", children[0].texts(), children[1].texts())
		}

		left.reply(llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow})
		synctest.Wait()
		grandchildren := provider.availableRequests()
		if len(grandchildren) != 2 {
			t.Fatalf("repeated split admitted %d children while the sibling reply was held, want two", len(grandchildren))
		}
		var first, oversize *controlledDecisionRequest
		for _, request := range grandchildren {
			switch {
			case slices.Equal(request.texts(), []string{"first"}):
				first = request
			case slices.Equal(request.texts(), []string{"oversize"}):
				oversize = request
			}
		}
		if first == nil || oversize == nil {
			t.Fatalf("repeated split contents = %v and %v", grandchildren[0].texts(), grandchildren[1].texts())
		}

		oversize.reply(llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow})
		synctest.Wait()
		first.reply(llm.DecisionResult{Answers: first.answers(func(string) bool { return true })}, nil)
		synctest.Wait()
		right.reply(llm.DecisionResult{Answers: right.answers(func(string) bool { return true })}, nil)
		synctest.Wait()
		if extra := provider.availableRequests(); len(extra) != 0 {
			t.Fatalf("unexpected additional Decision batches = %d", len(extra))
		}
		got := <-selection.result
		want := []session.PreservedInstruction{input[0], input[2], input[3]}
		if got.err != nil || !slices.Equal(got.messages, want) {
			t.Fatalf("selected=%v err=%v, want=%v", got.messages, got.err, want)
		}
	})
}

func setDecisionTestTarget(d *CompactionDecision) {
	d.Target.ID = "decider"
	d.Target.Model = "local"
}
