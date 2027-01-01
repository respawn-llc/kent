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

func TestDecisionCapacitySharedAcrossSessionSelections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		permits := semaphore.NewWeighted(1)
		type pendingBatch struct {
			release chan struct{}
		}
		requests := make(chan pendingBatch, 2)
		request := func(_ context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
			release := make(chan struct{})
			requests <- pendingBatch{release: release}
			<-release
			answers := make(map[string]float64, len(batch.Questions))
			for name := range batch.Questions {
				answers[name] = 1
			}
			return llm.DecisionResult{Answers: answers}, nil
		}

		firstDecision, secondDecision := testCompactionDecision(), testCompactionDecision()
		setDecisionTestTarget(firstDecision)
		setDecisionTestTarget(secondDecision)
		firstDecision.Permits, secondDecision.Permits = permits, permits
		firstDecision.Request, secondDecision.Request = request, request
		first := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: firstDecision})
		second := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: secondDecision})
		input := []session.PreservedInstruction{{Text: "one"}, {Text: "two"}, {Text: "three"}}
		results := make(chan error, 2)
		selectFor := func(engine *Engine, step string) {
			_, err := engine.selectInstructions(t.Context(), step, input)
			results <- err
		}

		go selectFor(first, "00000000-0000-4000-8000-000000000001")
		firstBatch := <-requests
		go selectFor(second, "00000000-0000-4000-8000-000000000002")
		synctest.Wait()
		select {
		case secondBatch := <-requests:
			close(firstBatch.release)
			close(secondBatch.release)
			for range 2 {
				if err := <-results; err != nil {
					t.Fatalf("select instructions: %v", err)
				}
			}
			t.Fatal("second Session dispatched while the shared capacity was occupied")
		default:
		}

		close(firstBatch.release)
		secondBatch := <-requests
		close(secondBatch.release)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatalf("select instructions: %v", err)
			}
		}
	})
}

func TestCompactionDecisionRunsIndependentBatchesConcurrentlyInInputOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batchSize = 20
		maxQuestions := batchSize
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Target.Limits.MaxQuestions = &maxQuestions
		decision.Permits = semaphore.NewWeighted(5)

		input := make([]session.PreservedInstruction, 100)
		nameToIndex := make(map[string]int, len(input))
		firstTextToGroup := make(map[string]int, len(input)/batchSize)
		for index := range input {
			text := "instruction " + strconv.Itoa(index)
			input[index] = session.PreservedInstruction{Text: text}
			nameToIndex["m"+strconv.Itoa(index+1)] = index
			if index%batchSize == 0 {
				firstTextToGroup[text] = index / batchSize
			}
		}

		type pendingBatch struct {
			batch   llm.DecisionBatch
			release chan struct{}
		}
		requests := make(chan pendingBatch, 5)
		completions := make(chan int, 5)
		decision.Request = func(ctx context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
			release := make(chan struct{})
			requests <- pendingBatch{batch: batch, release: release}
			select {
			case <-ctx.Done():
				return llm.DecisionResult{}, ctx.Err()
			case <-release:
			}

			group, ok := firstTextToGroup[batch.State.Messages[0].Text]
			if !ok {
				return llm.DecisionResult{}, errors.New("request did not start at an original batch boundary")
			}
			answers := make(map[string]float64, len(batch.Questions))
			for _, candidate := range batch.State.Messages {
				index := nameToIndex[candidate.Name]
				if index%batchSize == group {
					answers[candidate.Name] = 1
				} else {
					answers[candidate.Name] = 0
				}
			}
			completions <- group
			return llm.DecisionResult{Answers: answers}, nil
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type selection struct {
			messages []session.PreservedInstruction
			err      error
		}
		result := make(chan selection, 1)
		go func() {
			messages, err := engine.selectInstructions(ctx, "00000000-0000-4000-8000-000000000003", input)
			result <- selection{messages: messages, err: err}
		}()

		pending := []pendingBatch{<-requests}
		synctest.Wait()
	collect:
		for len(pending) < 5 {
			select {
			case request := <-requests:
				pending = append(pending, request)
			default:
				break collect
			}
		}
		releasePending := func() {
			cancel()
			for _, request := range pending {
				close(request.release)
			}
			<-result
		}
		if len(pending) != 5 {
			releasePending()
			t.Fatalf("admitted batches = %d, want five before releasing any", len(pending))
		}

		batchesByGroup := make(map[int]pendingBatch, len(pending))
		for _, request := range pending {
			if len(request.batch.State.Messages) != batchSize || len(request.batch.Questions) != batchSize {
				releasePending()
				t.Fatalf("batch has %d messages and %d questions, want %d each", len(request.batch.State.Messages), len(request.batch.Questions), batchSize)
			}
			group, ok := firstTextToGroup[request.batch.State.Messages[0].Text]
			if !ok || group < 0 || group >= 5 || batchesByGroup[group].release != nil {
				releasePending()
				t.Fatalf("unexpected or duplicate request group starting with %q", request.batch.State.Messages[0].Text)
			}
			for offset, candidate := range request.batch.State.Messages {
				index := group*batchSize + offset
				if candidate.Text != input[index].Text || candidate.Name != "m"+strconv.Itoa(index+1) {
					releasePending()
					t.Fatalf("group %d message %d = (%q, %q), want (%q, %q)", group, offset, candidate.Text, candidate.Name, input[index].Text, "m"+strconv.Itoa(index+1))
				}
			}
			batchesByGroup[group] = request
		}

		for group := 4; group >= 0; group-- {
			close(batchesByGroup[group].release)
			if completed := <-completions; completed != group {
				t.Fatalf("completed group = %d, want %d", completed, group)
			}
		}
		got := <-result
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

func TestCompactionDecisionFailureCancelsActiveAndWaitingBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const batchSize = 20
		maxQuestions := batchSize
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Target.Limits.MaxQuestions = &maxQuestions
		decision.Permits = semaphore.NewWeighted(2)
		input := make([]session.PreservedInstruction, 80)
		firstTextToGroup := make(map[string]int, len(input)/batchSize)
		for index := range input {
			text := "instruction " + strconv.Itoa(index)
			input[index] = session.PreservedInstruction{Text: text}
			if index%batchSize == 0 {
				firstTextToGroup[text] = index / batchSize
			}
		}
		type pendingBatch struct {
			group   int
			release chan struct{}
		}
		requests := make(chan pendingBatch, 4)
		completed := make(chan int, 1)
		cancelled := make(chan int, 1)
		decision.Request = func(ctx context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
			group, ok := firstTextToGroup[batch.State.Messages[0].Text]
			if !ok {
				return llm.DecisionResult{}, llm.ErrInvalidRequest
			}
			release := make(chan struct{})
			requests <- pendingBatch{group: group, release: release}
			select {
			case <-ctx.Done():
				cancelled <- group
				return llm.DecisionResult{}, ctx.Err()
			case <-release:
			}
			if group == 1 {
				return llm.DecisionResult{}, llm.ErrInvalidRequest
			}
			answers := make(map[string]float64, len(batch.Questions))
			for question := range batch.Questions {
				answers[question] = 1
			}
			if group == 0 {
				completed <- group
			}
			return llm.DecisionResult{Answers: answers}, nil
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type selection struct {
			messages []session.PreservedInstruction
			err      error
		}
		result := make(chan selection, 1)
		go func() {
			messages, err := engine.selectInstructions(ctx, "00000000-0000-4000-8000-000000000005", input)
			result <- selection{messages: messages, err: err}
		}()

		started := []pendingBatch{<-requests}
		synctest.Wait()
	collect:
		for len(started) < 2 {
			select {
			case request := <-requests:
				started = append(started, request)
			default:
				break collect
			}
		}
		releaseStarted := func() {
			cancel()
			for _, request := range started {
				close(request.release)
			}
			<-result
		}
		if len(started) != 2 {
			releaseStarted()
			t.Fatalf("active batches = %d, want two", len(started))
		}
		byGroup := map[int]pendingBatch{}
		for _, request := range started {
			byGroup[request.group] = request
		}
		if byGroup[0].release == nil || byGroup[1].release == nil {
			releaseStarted()
			t.Fatalf("initial active groups = %v, want 0 and 1", byGroup)
		}

		close(byGroup[0].release)
		if group := <-completed; group != 0 {
			t.Fatalf("successful batch = %d, want group 0", group)
		}
		third := <-requests
		if third.group != 2 {
			t.Fatalf("next admitted batch = %d, want group 2", third.group)
		}
		synctest.Wait()
		select {
		case extra := <-requests:
			close(extra.release)
			close(byGroup[1].release)
			cancel()
			<-result
			t.Fatalf("batch %d reached the provider while both permits were occupied", extra.group)
		default:
		}

		close(byGroup[1].release)
		if group := <-cancelled; group != 2 {
			t.Fatalf("cancelled active sibling = %d, want group 2", group)
		}
		got := <-result
		if !errors.Is(got.err, llm.ErrInvalidRequest) || len(got.messages) != 0 {
			t.Fatalf("selection after terminal failure = (%v, %v), want no partial messages and invalid request", got.messages, got.err)
		}
		synctest.Wait()
		select {
		case extra := <-requests:
			t.Fatalf("cancelled waiting batch %d reached the provider", extra.group)
		default:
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
		input := make([]session.PreservedInstruction, 60)
		firstTextToGroup := make(map[string]int, len(input)/batchSize)
		for index := range input {
			text := "instruction " + strconv.Itoa(index)
			input[index] = session.PreservedInstruction{Text: text}
			if index%batchSize == 0 {
				firstTextToGroup[text] = index / batchSize
			}
		}
		started := make(chan int, 3)
		cancelObserved := make(chan int, 3)
		stop := []chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
		decision.Request = func(ctx context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
			group, ok := firstTextToGroup[batch.State.Messages[0].Text]
			if !ok {
				return llm.DecisionResult{}, llm.ErrInvalidRequest
			}
			started <- group
			select {
			case <-ctx.Done():
				cancelObserved <- group
				<-stop[group]
				return llm.DecisionResult{}, ctx.Err()
			case <-stop[group]:
				return llm.DecisionResult{}, errors.New("controlled Decision request stopped")
			}
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		ctx, cancel := context.WithCancel(t.Context())
		type selection struct {
			messages []session.PreservedInstruction
			err      error
		}
		result := make(chan selection, 1)
		go func() {
			messages, err := engine.selectInstructions(ctx, "00000000-0000-4000-8000-000000000006", input)
			result <- selection{messages: messages, err: err}
		}()

		active := []int{<-started}
		synctest.Wait()
	collect:
		for {
			select {
			case group := <-started:
				active = append(active, group)
			default:
				break collect
			}
		}
		stopped := map[int]bool{}
		stopActive := func() {
			cancel()
			for _, group := range active {
				if !stopped[group] {
					close(stop[group])
					stopped[group] = true
				}
			}
			<-result
		}
		if len(active) != 2 || active[0] == active[1] {
			stopActive()
			t.Fatalf("active batches = %v, want two distinct groups", active)
		}
		cancel()
		cancelled := map[int]bool{}
		synctest.Wait()
	drain:
		for {
			select {
			case group := <-cancelObserved:
				cancelled[group] = true
			default:
				break drain
			}
		}
		if len(cancelled) != len(active) {
			stopActive()
			t.Fatalf("active providers observing cancellation = %v, want batches %v", cancelled, active)
		}
		select {
		case got := <-result:
			for _, group := range active {
				if !stopped[group] {
					close(stop[group])
					stopped[group] = true
				}
			}
			t.Fatalf("selection returned before active provider requests stopped: %+v", got)
		default:
		}
		select {
		case group := <-started:
			active = append(active, group)
			stopActive()
			t.Fatalf("waiting batch %d reached the provider after interruption", group)
		default:
		}
		for _, group := range active {
			close(stop[group])
			stopped[group] = true
		}
		got := <-result
		if !errors.Is(got.err, context.Canceled) || len(got.messages) != 0 {
			t.Fatalf("interrupted selection = (%v, %v), want no partial messages and cancellation", got.messages, got.err)
		}
		synctest.Wait()
		select {
		case group := <-started:
			t.Fatalf("cancelled waiting batch %d reached the provider", group)
		default:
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
	synctest.Test(t, func(t *testing.T) {
		decision := testCompactionDecision()
		setDecisionTestTarget(decision)
		decision.Permits = semaphore.NewWeighted(3)
		type pendingBatch struct {
			name    string
			texts   []string
			release chan struct{}
		}
		requests := make(chan pendingBatch, 5)
		completions := make(chan string, 3)
		decision.Request = func(ctx context.Context, batch llm.DecisionBatch, _ func([]byte) error) (llm.DecisionResult, error) {
			texts := make([]string, len(batch.State.Messages))
			for index, candidate := range batch.State.Messages {
				texts[index] = candidate.Text
			}
			name := ""
			switch {
			case slices.Equal(texts, []string{"first", "oversize", "third", "fourth"}):
				name = "root"
			case slices.Equal(texts, []string{"first", "oversize"}):
				name = "left"
			case slices.Equal(texts, []string{"third", "fourth"}):
				name = "right"
			case slices.Equal(texts, []string{"first"}):
				name = "first"
			case slices.Equal(texts, []string{"oversize"}):
				name = "oversize"
			default:
				return llm.DecisionResult{}, llm.ErrInvalidRequest
			}
			release := make(chan struct{})
			requests <- pendingBatch{name: name, texts: texts, release: release}
			if name == "root" || name == "left" {
				return llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow}
			}
			select {
			case <-ctx.Done():
				return llm.DecisionResult{}, ctx.Err()
			case <-release:
			}
			completions <- name
			if name == "oversize" {
				return llm.DecisionResult{}, &llm.ProviderAPIError{Code: llm.UnifiedErrorCodeContextLengthOverflow}
			}
			answers := make(map[string]float64, len(batch.Questions))
			for question := range batch.Questions {
				answers[question] = 1
			}
			return llm.DecisionResult{Answers: answers}, nil
		}

		engine := mustNewExecTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, Config{Decision: decision})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type selection struct {
			messages []session.PreservedInstruction
			err      error
		}
		result := make(chan selection, 1)
		input := []session.PreservedInstruction{{Text: "first"}, {Text: "oversize"}, {Text: "third"}, {Text: "fourth"}}
		go func() {
			messages, err := engine.selectInstructions(ctx, "00000000-0000-4000-8000-000000000004", input)
			result <- selection{messages: messages, err: err}
		}()

		requestsSeen := []pendingBatch{<-requests}
		synctest.Wait()
	collect:
		for len(requestsSeen) < 5 {
			select {
			case request := <-requests:
				requestsSeen = append(requestsSeen, request)
			default:
				break collect
			}
		}
		releasePending := func() {
			cancel()
			for _, request := range requestsSeen {
				close(request.release)
			}
			<-result
		}
		if len(requestsSeen) != 5 {
			releasePending()
			t.Fatalf("provider calls admitted while sibling replies were held = %d, want five", len(requestsSeen))
		}
		byName := make(map[string]pendingBatch, len(requestsSeen))
		for _, request := range requestsSeen {
			if _, exists := byName[request.name]; exists {
				releasePending()
				t.Fatalf("duplicate Decision batch %q", request.name)
			}
			byName[request.name] = request
		}
		for _, name := range []string{"root", "left", "right", "first", "oversize"} {
			if _, exists := byName[name]; !exists {
				releasePending()
				t.Fatalf("missing Decision batch %q", name)
			}
		}
		if !slices.Equal(byName["right"].texts, []string{"third", "fourth"}) {
			releasePending()
			t.Fatalf("held sibling batch = %v", byName["right"].texts)
		}

		for _, name := range []string{"oversize", "first", "right"} {
			close(byName[name].release)
			if completed := <-completions; completed != name {
				t.Fatalf("completed batch = %q, want %q", completed, name)
			}
		}
		got := <-result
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
