package app

import (
	"bytes"
	"context"
	"core/shared/clientui"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"errors"
	tea "github.com/charmbracelet/bubbletea"
	"io"
	"strings"
	"sync"
	"testing"
)

func approvalCommentary(answer *promptpb.ApprovalAnswer) string {
	if answer == nil || answer.Commentary == nil {
		return ""
	}
	return *answer.Commentary
}

type deadlineThenSuccessPromptControl struct {
	singlePromptOnlyControl
	mu           sync.Mutex
	askRequests  []*promptpb.AnswerBatchRequest
	firstStarted chan struct{}
	firstRelease chan struct{}
}

type scriptedAskPromptControl struct {
	singlePromptOnlyControl
	mu          sync.Mutex
	results     []error
	askRequests []*promptpb.AnswerBatchRequest
}

func (c *scriptedAskPromptControl) AnswerPromptBatch(
	_ context.Context,
	request *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := len(c.askRequests)
	c.askRequests = append(c.askRequests, request)
	if call < len(c.results) && c.results[call] != nil {
		return &promptpb.AnswerBatchSuccess{}, c.results[call]
	}
	return resolvedPromptBatchResponse(request), nil
}

func (c *scriptedAskPromptControl) requests() []*promptpb.AnswerBatchRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*promptpb.AnswerBatchRequest(nil), c.askRequests...)
}

func newDeadlineThenSuccessPromptControl() *deadlineThenSuccessPromptControl {
	return &deadlineThenSuccessPromptControl{
		firstStarted: make(chan struct{}),
		firstRelease: make(chan struct{}),
	}
}

func (c *deadlineThenSuccessPromptControl) AnswerPromptBatch(
	ctx context.Context,
	request *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error) {
	c.mu.Lock()
	call := len(c.askRequests)
	c.askRequests = append(c.askRequests, request)
	c.mu.Unlock()
	if call != 0 {
		response := resolvedPromptBatchResponse(request)
		response.Results[0].Outcome = promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_SKIPPED
		return response, nil
	}
	close(c.firstStarted)
	select {
	case <-ctx.Done():
		return &promptpb.AnswerBatchSuccess{}, ctx.Err()
	case <-c.firstRelease:
		return &promptpb.AnswerBatchSuccess{}, context.DeadlineExceeded
	}
}

func (c *deadlineThenSuccessPromptControl) requests() []*promptpb.AnswerBatchRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*promptpb.AnswerBatchRequest(nil), c.askRequests...)
}

func TestAskDeadlineKeepsEditedRetryDraftActionableUntilCanonicalResolution(t *testing.T) {
	disableTransientStatusClearForTest(t)
	control := newDeadlineThenSuccessPromptControl()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	model := newProjectedStaticUIModel()
	model.promptAnswers = newTranscriptPromptAnswerer(ctx, control)
	model.setRuntimeActivityBusyForTest(true)
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
		testQuestionPrompt("ask-deadline", "How should I proceed?", "Use the draft", "Stop"),
	)})
	var output bytes.Buffer
	model.programStatus = &programStatusEmitter{output: newUITerminalOutput(&output)}
	turn := ongoingTestStepID().String()
	model.applyTurnOverlay(&turn, true, false)
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyTab})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("original")})
	blocked := "\x1b]7501;state=blocked:app=kent:kind=question\x1b\\"
	if output.String() != blocked {
		t.Fatalf("pending Question report = %q", output.String())
	}

	next, firstDelivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	if firstDelivery == nil {
		t.Fatal("submitting an answer did not return a stateless delivery command")
	}
	if !testPromptAnswerDeliveryActive(model) {
		t.Fatal("answer delivery is not active after submission")
	}

	firstResult := make(chan tea.Msg, 1)
	go func() {
		firstResult <- firstDelivery()
	}()
	<-control.firstStarted

	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(" edited")})
	if got := testAskInput(model); got != "original edited" {
		t.Fatalf("retry draft = %q, want edited draft while delivery is outstanding", got)
	}
	if got := testAskSelection(model); got != nil {
		t.Fatalf("unexpected selection while retaining freeform draft: %d", *got)
	}

	close(control.firstRelease)
	model = updateUIModel(t, model, <-firstResult)
	if testPromptAnswerDeliveryActive(model) {
		t.Fatal("deadline left answer delivery active")
	}
	if testActiveAsk(model) == nil {
		t.Fatal("deadline locally resolved the prompt")
	}
	if model.activity != uiActivityQuestion {
		t.Fatalf("deadline activity = %d, want question", model.activity)
	}
	if got := testAskInput(model); got != "original edited" {
		t.Fatalf("retry draft = %q after deadline, want edited draft preserved", got)
	}
	if model.transientStatusKind != uiStatusNoticeError || model.transientStatus == "" {
		t.Fatalf("deadline notice = kind %d text %q, want visible error", model.transientStatusKind, model.transientStatus)
	}

	next, secondDelivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	if secondDelivery == nil {
		t.Fatal("resubmitting the edited draft did not return a delivery command")
	}
	model = updateUIModel(t, model, secondDelivery())
	if testPromptAnswerDeliveryActive(model) || testActiveAsk(model) == nil {
		t.Fatal("Skipped delivery did not leave the prompt pending")
	}
	if output.String() != blocked {
		t.Fatalf("Skipped response changed terminal status: %q", output.String())
	}
	resolveAnsweredTestAskThroughTranscript(t, model)
	_, _ = finalizeUIUpdate(model, nil)
	if output.String() != blocked+"\x1b]7501;state=working:app=kent\x1b\\" {
		t.Fatalf("ordered resolution did not restore working: %q", output.String())
	}
	successor := testQuestionPrompt("ask-successor", "Next?", "Continue", "Stop")
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(successor)})
	if active := testActiveAsk(model); active == nil || transcriptPromptToolCallID(active.prompt) != transcriptPromptToolCallID(successor) {
		t.Fatalf("later authoritative successor = %+v", active)
	}

	requests := control.requests()
	if len(requests) != 2 {
		t.Fatalf("ask requests = %d, want deadline attempt plus user resubmission", len(requests))
	}
	if freeform := requireQuestionAnswerEntry(t, requests[0]).GetQuestionAnswer().Freeform; freeform == nil || *freeform != "original" {
		t.Fatalf("first immutable request = %+v, want original draft", requests[0])
	}
	if freeform := requireQuestionAnswerEntry(t, requests[1]).GetQuestionAnswer().Freeform; freeform == nil || *freeform != "original edited" {
		t.Fatalf("resubmitted request = %+v, want edited retry draft", requests[1])
	}
}

func TestAskRepeatedEnterWhileDeliveryActiveDoesNotSubmitAgain(t *testing.T) {
	disableTransientStatusClearForTest(t)
	control := newDeadlineThenSuccessPromptControl()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	model := newProjectedStaticUIModel()
	model.promptAnswers = newTranscriptPromptAnswerer(ctx, control)
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
		testQuestionPrompt("ask-duplicate", "Proceed?", "Yes", "No"),
	)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})

	next, delivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	result := make(chan tea.Msg, 1)
	go func() {
		result <- delivery()
	}()
	<-control.firstStarted

	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if len(control.requests()) != 1 {
		t.Fatalf("ask requests = %d, want one while delivery is active", len(control.requests()))
	}
	if !testPromptAnswerDeliveryActive(model) {
		t.Fatal("repeated Enter cleared the active delivery")
	}
	if model.transientStatusKind != uiStatusNoticeInfo || model.transientStatus == "" {
		t.Fatalf("sending notice = kind %d text %q, want nonblocking info", model.transientStatusKind, model.transientStatus)
	}

	close(control.firstRelease)
	model = updateUIModel(t, model, <-result)
	if testPromptAnswerDeliveryActive(model) {
		t.Fatal("deadline result left the delivery active")
	}

	resolved := &scriptedAskPromptControl{}
	model.promptAnswers = newTranscriptPromptAnswerer(ctx, resolved)
	next, delivery = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = runPromptDeliveryCommand(t, next.(*uiModel), delivery)
	if !model.ask.hasCurrent() || testPromptAnswerDeliveryActive(model) {
		t.Fatal("Resolved response must end sending and leave ordered prompt state in place")
	}
	next, delivery = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	if delivery != nil {
		t.Fatal("repeat submission started another command")
	}
	if len(resolved.requests()) != 1 {
		t.Fatal("repeated submission followed a Resolved response")
	}
	next, delivery = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = runPromptDeliveryCommand(t, next.(*uiModel), delivery)
	requests := resolved.requests()
	if len(requests) != 2 || requests[1].GetEntries()[0].GetDeclined() == nil {
		t.Fatal("Esc did not request prompt cancellation after Resolved")
	}
	resolveAnsweredTestAskThroughTranscript(t, model)
	if model.ask.hasCurrent() {
		t.Fatal("ordered resolution did not retire the prompt")
	}
}

func TestAskCtrlCInterruptsRuntimeWithoutSubmittingPromptCancellation(t *testing.T) {
	disableTransientStatusClearForTest(t)
	control := &scriptedAskPromptControl{}
	runtimeClient := &runtimeControlFakeClient{}
	model := newProjectedTestUIModel(runtimeClient)
	model.promptAnswers = newTranscriptPromptAnswerer(context.Background(), control)
	model.setKnownSessionTarget(ongoingTestSessionID().String())
	model.setRuntimeActivityBusyForTest(true)
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
		testQuestionPrompt("ask-interrupt-order", "Proceed?", "Yes", "No"),
	)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})
	next, delivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = runPromptDeliveryCommand(t, next.(*uiModel), delivery)
	if !model.ask.hasCurrent() || testPromptAnswerDeliveryActive(model) {
		t.Fatal("Resolved response must leave the prompt visible without an active delivery")
	}

	next, interruptCommand := model.askController().handleKey(tea.KeyMsg{Type: tea.KeyCtrlC})
	model = next.(*uiModel)
	if interruptCommand == nil {
		t.Fatal("Ctrl+C did not start runtime interruption")
	}
	_ = collectCmdMessages(t, interruptCommand)
	if runtimeClient.interruptCalls != 1 {
		t.Fatalf("runtime interrupt calls = %d, want one", runtimeClient.interruptCalls)
	}
	if requests := control.requests(); len(requests) != 1 {
		t.Fatalf("prompt requests = %d, want only the original answer", len(requests))
	}
}

func TestAskDeliveryRejectionKeepsQuestionActivity(t *testing.T) {
	disableTransientStatusClearForTest(t)
	model, control := newProjectedPromptTestUIModel(t)
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
		testQuestionPrompt("ask-empty-setup-failure", "Provide details"),
	)})

	next, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	for _, message := range collectCmdMessages(t, command) {
		model = updateUIModel(t, model, message)
	}
	if model.activity != uiActivityQuestion || testActiveAsk(model) == nil || testPromptAnswerDeliveryActive(model) {
		t.Fatalf(
			"setup failure state = activity %d prompt %v delivery %t, want actionable question",
			model.activity,
			testActiveAsk(model) != nil,
			testPromptAnswerDeliveryActive(model),
		)
	}
	if model.transientStatusKind != uiStatusNoticeError || model.transientStatus == "" {
		t.Fatalf("setup failure notice = kind %d text %q, want visible error", model.transientStatusKind, model.transientStatus)
	}
	if len(control.batchRequests) != 0 {
		t.Fatalf("setup failure recorded %d batch requests, want zero", len(control.batchRequests))
	}
}

func TestAskUnavailableDeliveryKeepsPromptGroupAndDraft(t *testing.T) {
	disableTransientStatusClearForTest(t)
	for _, test := range []struct {
		name     string
		question string
		surface  uiSurface
	}{
		{name: "inline", question: "Choose", surface: uiSurfaceOngoingTranscript},
		{name: "dedicated", question: strings.Repeat("Question paragraph.\n\n", 20), surface: uiSurfaceAsk},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := sizedTestUIModel(newProjectedStaticUIModel(), 80, 10)
			model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
				testQuestionPrompt("unavailable-delivery", test.question, "Continue"),
			)})
			model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
				testQuestionPrompt("queued-after-unavailable", "Next", "Continue"),
			)})
			model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyTab})
			model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("retry draft")})
			current := model.ask.current
			surface := model.surface()
			if surface != test.surface {
				t.Fatalf("prompt surface = %v, want %v", surface, test.surface)
			}
			model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyEnter})
			if model.ask.current != current || len(model.ask.queue) != 1 || testAskInput(model) != "retry draft" || model.surface() != surface {
				t.Fatal("unavailable delivery advanced the prompt group or discarded the draft/surface")
			}
			if model.activity != uiActivityQuestion || model.inputMode() != uiInputModeAsk || testPromptAnswerDeliveryActive(model) {
				t.Fatal("unavailable delivery did not leave the active prompt actionable")
			}
			if model.transientStatusKind != uiStatusNoticeError || model.transientStatus == "" {
				t.Fatal("unavailable delivery did not surface an error")
			}
		})
	}
}

func TestAskInvalidIdentityKeepsPromptPending(t *testing.T) {
	disableTransientStatusClearForTest(t)
	model, control := newProjectedPromptTestUIModel(t)
	prompt := testQuestionPrompt("invalid-identity", "Choose", "Continue")
	prompt.GetQuestion().SessionId = ""
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(prompt)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if testActiveAsk(model) == nil || model.inputMode() != uiInputModeAsk || model.activity != uiActivityQuestion {
		t.Fatal("invalid identity dismissed the prompt")
	}
	if model.transientStatusKind != uiStatusNoticeError || model.transientStatus == "" || len(control.batchRequests) != 0 {
		t.Fatal("invalid identity did not report setup failure without sending an answer")
	}
}

func TestAskSameKeyRefreshPreservesActiveDeliveryDraftAndSelection(t *testing.T) {
	control := newDeadlineThenSuccessPromptControl()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	model := newProjectedStaticUIModel()
	model.promptAnswers = newTranscriptPromptAnswerer(ctx, control)
	prompt := testQuestionPrompt("ask-refresh", "Original question", "One", "Two")
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(prompt)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyTab})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("retry draft")})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyTab})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})

	next, delivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	active := model.ask.activeDelivery
	result := make(chan tea.Msg, 1)
	go func() {
		result <- delivery()
	}()
	<-control.firstStarted

	refreshed := cloneTranscriptPromptForAsk(prompt)
	refreshed.GetQuestion().Question = "Refreshed question"
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(refreshed)})
	if model.ask.activeDelivery != active {
		t.Fatal("same-key refresh replaced active delivery ownership")
	}
	selection := testAskSelection(model)
	if testAskInput(model) != "retry draft" || selection == nil || *selection != 1 || testAskFreeform(model) {
		t.Fatalf(
			"same-key refresh changed draft/selection: draft=%q selection=%v freeform=%t",
			testAskInput(model),
			selection,
			testAskFreeform(model),
		)
	}
	if transcriptPromptQuestion(testActiveAsk(model).prompt) != "Refreshed question" {
		t.Fatalf("same-key refresh did not update prompt payload: %+v", testActiveAsk(model).prompt)
	}

	close(control.firstRelease)
	model = updateUIModel(t, model, <-result)
	if testPromptAnswerDeliveryActive(model) {
		t.Fatal("deadline result left refreshed delivery active")
	}
}

func TestAskTypedTerminalFailureRestoresDraftAndShowsError(t *testing.T) {
	disableTransientStatusClearForTest(t)
	control := &scriptedAskPromptControl{results: []error{serverapi.ErrPromptNotFound}}
	var outcome error
	answerer := newTranscriptPromptAnswerer(context.Background(), control).withConnectionOutcomeSink(func(err error) {
		outcome = err
	})

	model := newProjectedStaticUIModel()
	model.promptAnswers = answerer
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
		testQuestionPrompt("ask-terminal", "Provide details"),
	)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("retry draft")})

	next, delivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = runPromptDeliveryCommand(t, next.(*uiModel), delivery)
	if testPromptAnswerDeliveryActive(model) {
		t.Fatal("typed terminal failure left answer delivery active")
	}
	if testActiveAsk(model) == nil || testAskInput(model) != "retry draft" {
		t.Fatal("typed terminal failure did not preserve the actionable retry draft")
	}
	if model.transientStatusKind != uiStatusNoticeError || model.transientStatus == "" {
		t.Fatalf("typed failure notice = kind %d text %q, want visible error", model.transientStatusKind, model.transientStatus)
	}
	if !errors.Is(outcome, serverapi.ErrPromptNotFound) || len(control.requests()) != 1 {
		t.Fatalf("connection outcome = %v requests = %d", outcome, len(control.requests()))
	}
}

func TestAskSessionReplacementCancelsDeliveryAndClearsOldPrompt(t *testing.T) {
	control := newDeadlineThenSuccessPromptControl()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	model := newProjectedStaticUIModel()
	model.promptAnswers = newTranscriptPromptAnswerer(ctx, control)
	prompt := testQuestionPrompt("ask-old-session", "Proceed?", "Yes", "No")
	model.setKnownSessionTarget(transcriptPromptSessionID(prompt))
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(prompt)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})

	next, delivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	result := make(chan tea.Msg, 1)
	go func() {
		result <- delivery()
	}()
	<-control.firstStarted

	model.applyTranscriptSessionIdentity(&transcriptpb.SessionIdentity{SessionId: runtimeids.NewSessionID().String(),
		Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
	})
	if testActiveAsk(model) != nil || testPromptAnswerDeliveryActive(model) {
		t.Fatal("session replacement retained the old prompt delivery")
	}
	model = updateUIModel(t, model, <-result)
	if testActiveAsk(model) != nil || testPromptAnswerDeliveryActive(model) {
		t.Fatal("stale canceled result restored the old-session prompt")
	}
}

func TestAskSessionReplacementRunsQueuedProjectionBeforeReplacementPrompt(t *testing.T) {
	model := sizedTestUIModel(newProjectedStaticUIModel(), 64, 20)
	model.setKnownSessionTarget(runtimeids.NewSessionID().String())
	next, firstProjection := model.Update(askEventMsg{event: testQuestionAskEvent(
		"ask-old-current",
		"Old current?",
		"yes",
	)})
	model = next.(*uiModel)
	next, _ = model.Update(firstProjection())
	model = next.(*uiModel)
	next, _ = model.Update(askEventMsg{event: testQuestionAskEvent(
		"ask-old-queued",
		"Old queued?",
		"yes",
	)})
	model = next.(*uiModel)
	if model.ask.activeProjection == nil || model.ask.inFlightProjection != nil || len(model.ask.queue) != 1 {
		t.Fatal("test setup did not establish a visible current prompt and queued prompt")
	}

	replacementSessionID := runtimeids.NewSessionID()
	replacementCmd := model.applyTranscriptSessionIdentity(&transcriptpb.SessionIdentity{SessionId: replacementSessionID.String(),
		Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
	})
	if replacementCmd == nil {
		t.Fatal("session replacement dropped prompt reconciliation projection work")
	}
	for _, msg := range collectCmdMessages(t, replacementCmd) {
		next, _ = model.Update(msg)
		model = next.(*uiModel)
	}
	if model.ask.inFlightProjection != nil {
		t.Fatal("session replacement left an orphaned in-flight projection")
	}

	next, projectionCmd := model.Update(askEventMsg{event: testQuestionAskEvent(
		"ask-new-session",
		"New session?",
		"yes",
	)})
	model = next.(*uiModel)
	if projectionCmd == nil {
		t.Fatal("replacement-session prompt could not start projection")
	}
	next, _ = model.Update(projectionCmd())
	model = next.(*uiModel)
	if model.ask.current == nil || transcriptPromptToolCallID(model.ask.current.prompt) != "ask-new-session" ||
		!model.askReadyForInteraction() {
		t.Fatal("replacement-session prompt did not become visible")
	}
}

func TestAskResolutionBeforeDeliveryCommandRunsDoesNotCallPromptControl(t *testing.T) {
	control := &scriptedAskPromptControl{}
	model := newProjectedStaticUIModel()
	model.promptAnswers = newTranscriptPromptAnswerer(context.Background(), control)
	model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
		testQuestionPrompt("ask-resolved-before-command", "Proceed?", "Yes", "No"),
	)})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})

	next, delivery := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = next.(*uiModel)
	if delivery == nil || !testPromptAnswerDeliveryActive(model) {
		t.Fatal("submission did not create an active delivery command")
	}
	resolveAnsweredTestAskThroughTranscript(t, model)
	if testActiveAsk(model) != nil || testPromptAnswerDeliveryActive(model) {
		t.Fatal("canonical resolution did not cancel and remove the prompt")
	}

	result, ok := delivery().(promptAnswerDeliveryResultMsg)
	if !ok {
		t.Fatalf("delivery result = %T, want promptAnswerDeliveryResultMsg", result)
	}
	if !errors.Is(result.err, context.Canceled) {
		t.Fatalf("delivery error = %v, want context canceled", result.err)
	}
	if len(control.requests()) != 0 {
		t.Fatalf("prompt-control calls = %d, want zero after pre-execution resolution", len(control.requests()))
	}
	model = updateUIModel(t, model, result)
	if testActiveAsk(model) != nil || testPromptAnswerDeliveryActive(model) {
		t.Fatal("stale canceled result restored the resolved prompt")
	}
}

func TestApprovalCommentaryRetriesAreDeliberateAndKeepToolCallIdentity(t *testing.T) {
	for _, decision := range []clientui.ApprovalDecision{
		clientui.ApprovalDecisionAllowOnce,
		clientui.ApprovalDecisionDeny} {
		generatedDecision, err := protoapi.ApprovalDecisionToProto(decision)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(string(decision), func(t *testing.T) {
			control := &scriptedAskPromptControl{results: []error{context.DeadlineExceeded, io.ErrUnexpectedEOF}}
			model := newProjectedStaticUIModel()
			model.promptAnswers = newTranscriptPromptAnswerer(context.Background(), control)
			model = updateUIModel(t, model, askEventMsg{event: model.transcriptPromptEvent(
				testApprovalPrompt("stable-tool-call", "Allow access?", clientui.ApprovalDecisionAllowOnce, clientui.ApprovalDecisionDeny),
			)})
			selectionSteps := 1
			if decision == clientui.ApprovalDecisionDeny {
				selectionSteps = 2
			}
			for step := 0; step < selectionSteps; step++ {
				model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyDown})
			}
			model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyTab})

			wantCommentary := []string{"first", "first second", "first second third"}
			for _, appended := range []string{"first", " second", " third"} {
				model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(appended)})
				next, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
				model = runPromptDeliveryCommand(t, next.(*uiModel), command)
				if len(model.injectedQueue) != 0 {
					t.Fatalf("attempt created Approval Queue state: %+v", model.injectedQueue)
				}
			}

			requests := control.requests()
			resolveAnsweredTestAskThroughTranscript(t, model)
			if len(requests) != len(wantCommentary) || testActiveAsk(model) != nil {
				t.Fatalf("requests = %d active=%t, want three completed deliberate submissions", len(requests), testActiveAsk(model) != nil)
			}
			for i, request := range requests {
				entry := requireApprovalAnswerEntry(t, request)
				if entry.ToolCallId != "stable-tool-call" ||
					entry.GetApprovalAnswer().Decision != generatedDecision ||
					approvalCommentary(entry.GetApprovalAnswer()) != wantCommentary[i] {
					t.Fatalf("attempt %d = %+v, want immutable %q commentary for %q", i+1, request, wantCommentary[i], decision)
				}
			}
		})
	}
}

func testPromptAnswerDeliveryActive(model *uiModel) bool {
	return model != nil && model.ask.activeDelivery != nil
}
