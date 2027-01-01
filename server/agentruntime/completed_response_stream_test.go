package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"core/internal/testharness/scriptedllm"
	"core/server/leases"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

func TestCompletedResponseActiveStreamFinalizesOnce(t *testing.T) {
	t.Parallel()
	step := scriptedllm.FinalAnswer("completed")
	step.StreamDeltas = []llm.AssistantDelta{{
		Text:  "draft",
		Phase: llm.MessagePhaseFinal,
	}}
	var events []Event
	engine := mustNewExecTestEngine(
		t,
		mustCreateTestSession(t),
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{step}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	var delta, assistant, reset *Event
	deltaIndex, resetIndex, assistantIndex := -1, -1, -1
	for index := range events {
		event := &events[index]
		switch event.Kind {
		case EventAssistantDelta:
			if delta != nil {
				t.Fatalf("multiple assistant deltas: %+v", events)
			}
			delta = event
			deltaIndex = index
		case EventAssistantMessage:
			if assistant != nil {
				t.Fatalf("multiple assistant messages: %+v", events)
			}
			assistant = event
			assistantIndex = index
		case EventAssistantDeltaReset:
			if reset != nil {
				t.Fatalf("multiple assistant stream terminals: %+v", events)
			}
			reset = event
			resetIndex = index
		}
	}

	if delta == nil || assistant == nil || reset == nil ||
		delta.AssistantTranscriptStreamID == nil ||
		reset.AssistantTranscriptStreamID == nil ||
		len(assistant.AssistantStreamCorrelations) != 0 ||
		assistant.Message.Role != llm.RoleAssistant ||
		assistant.Message.Phase == nil ||
		*assistant.Message.Phase != llm.MessagePhaseFinal ||
		!assistant.CommittedTranscriptChanged || assistant.CommittedProvenance == nil {
		t.Fatalf(
			"stream finalization facts = delta:%+v assistant:%+v reset:%+v",
			delta,
			assistant,
			reset,
		)
	}
	if deltaIndex >= resetIndex || resetIndex >= assistantIndex {
		t.Fatalf(
			"stream divergence order = delta:%d reset:%d assistant:%d events:%+v",
			deltaIndex,
			resetIndex,
			assistantIndex,
			events,
		)
	}
	if *delta.AssistantTranscriptStreamID != *reset.AssistantTranscriptStreamID ||
		reset.AssistantStreamAbortReason != string(AssistantStreamAbortSuperseded) {
		t.Fatalf(
			"divergent stream terminal = delta:%s reset:%s reason:%q",
			*delta.AssistantTranscriptStreamID,
			*reset.AssistantTranscriptStreamID,
			reset.AssistantStreamAbortReason,
		)
	}
}

func TestCompletedFinalAnswerRecordsReasoningBeforeAssistant(t *testing.T) {
	t.Parallel()
	const reasoningText = "synthetic completed reasoning"
	step := scriptedllm.FinalAnswer("completed")
	step.Response.Reasoning = []llm.ReasoningEntry{{
		Role: textutil.Value(string(transcript.EntryRoleReasoning)),
		Text: reasoningText,
	}}
	var events []Event
	store := mustCreateTestSession(t)
	engine := mustNewExecTestEngine(
		t,
		store,
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{step}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	assertReasoningPrecedesFinalAnswer(
		t,
		events,
		store,
		reasoningText,
		"completed",
		textutil.Value(llm.MessagePhaseFinal),
	)
}

func TestNonFirstPartyPhaseAbsentAnswerRecordsReasoningBeforeAssistant(t *testing.T) {
	t.Parallel()
	const reasoningText = "synthetic phase-absent reasoning"
	step := scriptedllm.FinalAnswer("completed")
	step.Response.Assistant.Phase = nil
	step.Response.ProviderPhase = llm.AbsentProviderPhase()
	step.Response.Reasoning = []llm.ReasoningEntry{{
		Role: textutil.Value(string(transcript.EntryRoleReasoning)),
		Text: reasoningText,
	}}
	capabilities := llm.ProviderCapabilities{
		ProviderID:           string(llm.ProviderGrok),
		SupportsResponsesAPI: true,
		IsOpenAIFirstParty:   false,
	}
	var events []Event
	store := mustCreateTestSession(t)
	engine := mustNewExecTestEngine(
		t,
		store,
		scriptedllm.NewClient(scriptedllm.Script{
			Capabilities: &capabilities,
			Steps:        []scriptedllm.Step{step},
		}),
		Config{
			Model:         "grok-4.7",
			ThinkingLevel: "high",
			OnEvent:       func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}
	if step.Response.ProviderPhase == nil || !step.Response.ProviderPhase.IsAbsent() {
		t.Fatalf("scripted provider phase = %v, want explicit absence", step.Response.ProviderPhase)
	}
	assertReasoningPrecedesFinalAnswer(
		t,
		events,
		store,
		reasoningText,
		"completed",
		nil,
	)
}

func TestEarlyStreamedReasoningPrecedesCompletedFinalAnswer(t *testing.T) {
	t.Parallel()
	var events []Event
	store := mustCreateTestSession(t)
	engine := mustNewExecTestEngine(
		t,
		store,
		fakeReasoningStreamClient{},
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	var reasoningDeltaIndex, assistantDeltaIndex *int
	for index, event := range events {
		switch event.Kind {
		case EventReasoningDelta:
			if reasoningDeltaIndex == nil {
				eventIndex := index
				reasoningDeltaIndex = &eventIndex
			}
		case EventAssistantDelta:
			if assistantDeltaIndex == nil {
				eventIndex := index
				assistantDeltaIndex = &eventIndex
			}
		}
	}
	if reasoningDeltaIndex == nil || assistantDeltaIndex == nil || *reasoningDeltaIndex >= *assistantDeltaIndex {
		t.Fatalf("early provider delta order is invalid: events:%+v", events)
	}
	assertReasoningPrecedesFinalAnswer(
		t,
		events,
		store,
		"Plan summary",
		"done",
		nil,
	)
}

func TestLateStreamedReasoningDoesNotDelayAssistantAndPrecedesFinalHistory(t *testing.T) {
	t.Parallel()
	const reasoningText = "synthetic late reasoning"
	outputIndex, partIndex := int64(0), int64(0)
	coordinate := &llm.ReasoningSourceCoordinate{
		OutputIndex: &outputIndex,
		PartIndex:   &partIndex,
	}
	step := scriptedllm.FinalAnswer("completed")
	step.StreamDeltas = []llm.AssistantDelta{{
		Text:  "answer started",
		Phase: llm.MessagePhaseFinal,
	}}
	step.ReasoningDeltas = []llm.ReasoningSummaryDelta{{
		SourceCoordinate: coordinate,
		Role:             string(transcript.EntryRoleReasoning),
		Text:             reasoningText,
	}}
	step.Response.Reasoning = []llm.ReasoningEntry{{
		Role:             textutil.Value(string(transcript.EntryRoleReasoning)),
		Text:             reasoningText,
		SourceCoordinate: coordinate,
	}}
	var events []Event
	store := mustCreateTestSession(t)
	engine := mustNewExecTestEngine(
		t,
		store,
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{step}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	var assistantDeltaIndex, reasoningDeltaIndex *int
	for index, event := range events {
		switch event.Kind {
		case EventAssistantDelta:
			if assistantDeltaIndex == nil {
				eventIndex := index
				assistantDeltaIndex = &eventIndex
			}
		case EventReasoningDelta:
			if reasoningDeltaIndex == nil {
				eventIndex := index
				reasoningDeltaIndex = &eventIndex
			}
		}
	}
	if assistantDeltaIndex == nil || reasoningDeltaIndex == nil || *assistantDeltaIndex >= *reasoningDeltaIndex {
		t.Fatalf("late provider delta order is invalid: events:%+v", events)
	}
	assertReasoningPrecedesFinalAnswer(
		t,
		events,
		store,
		reasoningText,
		"completed",
		textutil.Value(llm.MessagePhaseFinal),
	)
}

func assertReasoningPrecedesFinalAnswer(
	t *testing.T,
	events []Event,
	store *session.Store,
	reasoningText string,
	assistantText string,
	assistantPhase *llm.MessagePhase,
) {
	t.Helper()
	committed := committedTranscriptEventsWithEntries(events)
	var reasoningEventIndex, assistantEventIndex *int
	reasoningEventCount, assistantEventCount := 0, 0
	for index, event := range committed {
		switch event.Kind {
		case EventLocalEntryAdded:
			if event.LocalEntry != nil && event.LocalEntry.Role == string(transcript.EntryRoleReasoning) {
				reasoningEventCount++
				if event.LocalEntry.Text != reasoningText {
					t.Fatalf("committed reasoning text = %q, want unchanged provider text", event.LocalEntry.Text)
				}
				eventIndex := index
				reasoningEventIndex = &eventIndex
			}
		case EventAssistantMessage:
			phase, _ := textutil.OptionalValue(event.Message.Phase)
			if event.Message.Role == llm.RoleAssistant &&
				transcript.ClassifyAssistantPhase(string(phase)) == transcript.AssistantPhaseFinal {
				assistantEventCount++
				eventIndex := index
				assistantEventIndex = &eventIndex
				if (event.Message.Phase == nil) != (assistantPhase == nil) ||
					(assistantPhase != nil && *event.Message.Phase != *assistantPhase) {
					t.Fatalf("committed assistant phase = %v, want %v", event.Message.Phase, assistantPhase)
				}
				if messageContent(event.Message) != assistantText {
					t.Fatalf("committed assistant text = %q, want %q", messageContent(event.Message), assistantText)
				}
			}
		}
	}
	if reasoningEventIndex == nil ||
		reasoningEventCount != 1 ||
		assistantEventCount != 1 ||
		assistantEventIndex == nil ||
		*reasoningEventIndex >= *assistantEventIndex {
		t.Fatalf(
			"committed reasoning/final order is invalid: reasoning_count:%d final_count:%d events:%+v",
			reasoningEventCount,
			assistantEventCount,
			committed,
		)
	}

	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded final-answer history: %v", err)
	}
	var persistedReasoningIndex, persistedAssistantIndex *int
	persistedReasoningCount, persistedAssistantCount := 0, 0
	for index, record := range window.Records {
		switch payload := mustSessionEventPayload(record).(type) {
		case session.LocalEntryRecord:
			if payload.Role == string(transcript.EntryRoleReasoning) && payload.Text != nil {
				persistedReasoningCount++
				if *payload.Text != reasoningText {
					t.Fatalf("persisted reasoning text = %q, want unchanged provider text", *payload.Text)
				}
				recordIndex := index
				persistedReasoningIndex = &recordIndex
			}
		case session.MessageRecord:
			message, restoreErr := llmMessageFromSessionRecord(payload)
			if restoreErr != nil {
				t.Fatalf("restore persisted message: %v", restoreErr)
			}
			phase, _ := textutil.OptionalValue(message.Phase)
			if message.Role == llm.RoleAssistant &&
				transcript.ClassifyAssistantPhase(string(phase)) == transcript.AssistantPhaseFinal {
				persistedAssistantCount++
				recordIndex := index
				persistedAssistantIndex = &recordIndex
				if (message.Phase == nil) != (assistantPhase == nil) ||
					(assistantPhase != nil && *message.Phase != *assistantPhase) {
					t.Fatalf("persisted assistant phase = %v, want %v", message.Phase, assistantPhase)
				}
				if messageContent(message) != assistantText {
					t.Fatalf("persisted assistant text = %q, want %q", messageContent(message), assistantText)
				}
			}
		}
	}
	if persistedReasoningIndex == nil ||
		persistedReasoningCount != 1 ||
		persistedAssistantCount != 1 ||
		persistedAssistantIndex == nil ||
		*persistedReasoningIndex >= *persistedAssistantIndex {
		t.Fatalf(
			"persisted reasoning/final order is invalid: reasoning_count:%d final_count:%d records:%+v",
			persistedReasoningCount,
			persistedAssistantCount,
			window.Records,
		)
	}
}

func TestCompletedResponseWithoutActiveStreamPublishesNoStreamTerminal(t *testing.T) {
	t.Parallel()
	var events []Event
	engine := mustNewExecTestEngine(
		t,
		mustCreateTestSession(t),
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{
			scriptedllm.FinalAnswer("completed"),
		}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	var assistant *Event
	resetCount := 0
	for index := range events {
		event := &events[index]
		switch event.Kind {
		case EventAssistantMessage:
			if assistant != nil {
				t.Fatalf("multiple assistant messages: %+v", events)
			}
			assistant = event
		case EventAssistantDeltaReset:
			resetCount++
		}
	}
	if assistant == nil ||
		resetCount != 0 ||
		assistant.AssistantStreamMetadata != nil ||
		len(assistant.AssistantStreamCorrelations) != 0 ||
		assistant.Message.Role != llm.RoleAssistant ||
		assistant.Message.Phase == nil ||
		*assistant.Message.Phase != llm.MessagePhaseFinal ||
		!assistant.CommittedTranscriptChanged || assistant.CommittedProvenance == nil {
		t.Fatalf("non-streamed final assistant event = %+v", assistant)
	}
}

func TestCompletedResponseWorkflowPreflightAbortsBeforeContinuation(t *testing.T) {
	t.Parallel()
	scopeID := runtimeids.NewExecutionScopeID()
	controller := &workflowCompletionAccountingController{}
	rejected := scriptedllm.ToolBatch(
		"working",
		workflowCompleteNodeCall("duplicate-completion-a", `{"transition":"done","summary":"done"}`),
		workflowCompleteNodeCall("duplicate-completion-b", `{"transition":"done","summary":"done"}`),
	)
	rejected.StreamDeltas = []llm.AssistantDelta{{
		Text:  "draft",
		Phase: llm.MessagePhaseCommentary,
	}}
	rejectedOutput, rejectedPart := int64(0), int64(0)
	rejected.ReasoningDeltas = []llm.ReasoningSummaryDelta{{
		SourceCoordinate: &llm.ReasoningSourceCoordinate{
			OutputIndex: &rejectedOutput,
			PartIndex:   &rejectedPart,
		},
		Text: "rejected reasoning",
	}}
	accepted := scriptedllm.FinalAnswer(`{"transition":"done","summary":"done"}`)
	accepted.StreamDeltas = []llm.AssistantDelta{{
		Text:  `{"transition"`,
		Phase: llm.MessagePhaseFinal,
	}}
	var events []Event
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateTestSession(t),
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{rejected, accepted}}),
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				Contract: workflowruntime.CompletionContract{
					Transitions: []workflow.CompletionTransition{{
						ID:         "done",
						Parameters: []workflow.Parameter{{Key: "summary"}},
					}},
				},
				CompletionMode: workflowruntime.CompletionModeUnstructuredOutput,
			},
			ScopeID:                      scopeID,
			MaxInvalidCompletionAttempts: 2,
			Controller:                   controller,
		},
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("submit workflow turn: %v", err)
	}

	assertSupersededStreamPrecedesFinalContinuation(t, events, "workflow preflight")
	if got := controller.violations.Load(); got != 1 {
		t.Fatalf("workflow protocol violations = %d, want one", got)
	}
	if got := controller.completions.Load(); got != 1 {
		t.Fatalf("workflow completions = %d, want one", got)
	}
	reasoningResets := 0
	for _, event := range events {
		if event.Kind == EventReasoningDeltaReset {
			reasoningResets++
		}
	}
	if reasoningResets != 1 {
		t.Fatalf("workflow preflight reasoning resets = %d, want one", reasoningResets)
	}
}

func TestCompletedResponsePersistsOnlyPlannedAcceptedCalls(t *testing.T) {
	t.Parallel()
	const phantomCallID = "assistant-only-phantom"
	store := mustCreateTestSession(t)
	client := &fakeClient{responses: []llm.Response{
		{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("working"),
				Phase:   textutil.Value(llm.MessagePhaseCommentary),
				ToolCalls: []llm.ToolCall{{
					ID:    phantomCallID,
					Name:  string(toolspec.ToolExecCommand),
					Input: json.RawMessage(`{"cmd":"true"}`),
				}},
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
		{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("done"),
				Phase:   textutil.Value(llm.MessagePhaseFinal),
			},
			Usage: llm.Usage{WindowTokens: 200000},
		},
	}}
	engine := mustNewExecTestEngine(t, store, client, Config{Model: "gpt-6-sol"})

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(32)
	if err != nil {
		t.Fatalf("read persisted response records: %v", err)
	}
	for _, record := range window.Records {
		messageRecord, ok := mustSessionEventPayload(record).(session.MessageRecord)
		if !ok {
			continue
		}
		message, err := llmMessageFromSessionRecord(messageRecord)
		if err != nil {
			t.Fatalf("restore persisted response message: %v", err)
		}
		for _, call := range message.ToolCalls {
			if call.ID == phantomCallID {
				t.Fatalf("unplanned assistant-only call became durable: %+v", message)
			}
		}
	}
}

func TestCompletedResponseReasoningOnlyAbortsBeforeContinuation(t *testing.T) {
	t.Parallel()
	reasoning := scriptedllm.Step{
		Response: llm.Response{
			Assistant: llm.Message{
				Role: llm.RoleAssistant,
				ReasoningItems: []llm.ReasoningItem{{
					ID:               "reasoning-checkpoint",
					EncryptedContent: "encrypted",
				}},
			},
			ReasoningItems: []llm.ReasoningItem{{
				ID:               "reasoning-checkpoint",
				EncryptedContent: "encrypted",
			}},
			OutputItems: []llm.ResponseItem{{
				Type:             llm.ResponseItemTypeReasoning,
				ID:               textutil.Value("reasoning-checkpoint"),
				EncryptedContent: textutil.Value("encrypted"),
			}},
			Usage: llm.Usage{WindowTokens: 200_000},
		},
		StreamDeltas: []llm.AssistantDelta{{
			Text:  "draft",
			Phase: llm.MessagePhaseCommentary,
		}},
	}
	final := scriptedllm.FinalAnswer("completed")
	final.StreamDeltas = []llm.AssistantDelta{{
		Text:  "complete",
		Phase: llm.MessagePhaseFinal,
	}}
	var events []Event
	engine := mustNewExecTestEngine(
		t,
		mustCreateTestSession(t),
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{reasoning, final}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	assertSupersededStreamPrecedesFinalContinuation(t, events, "reasoning-only")
}

func assertSupersededStreamPrecedesFinalContinuation(t *testing.T, events []Event, label string) {
	t.Helper()
	var firstDelta, firstReset, secondDelta, finalAssistant *Event
	firstDeltaIndex, firstResetIndex, secondDeltaIndex, finalAssistantIndex := -1, -1, -1, -1
	for index := range events {
		event := &events[index]
		switch event.Kind {
		case EventAssistantDelta:
			if firstDelta == nil {
				firstDelta = event
				firstDeltaIndex = index
				continue
			}
			if secondDelta != nil {
				t.Fatalf("%s emitted unexpected assistant deltas: %+v", label, events)
			}
			secondDelta = event
			secondDeltaIndex = index
		case EventAssistantDeltaReset:
			if firstDelta != nil &&
				firstDelta.AssistantTranscriptStreamID != nil &&
				event.AssistantTranscriptStreamID != nil &&
				*event.AssistantTranscriptStreamID == *firstDelta.AssistantTranscriptStreamID {
				if firstReset != nil {
					t.Fatalf("%s emitted multiple terminals for the superseded stream: %+v", label, events)
				}
				firstReset = event
				firstResetIndex = index
			}
		case EventAssistantMessage:
			if finalAssistant != nil {
				t.Fatalf("%s published multiple assistant messages: %+v", label, events)
			}
			finalAssistant = event
			finalAssistantIndex = index
		}
	}

	if firstDelta == nil || firstReset == nil || secondDelta == nil || finalAssistant == nil ||
		firstDelta.AssistantTranscriptStreamID == nil ||
		firstReset.AssistantTranscriptStreamID == nil ||
		secondDelta.AssistantTranscriptStreamID == nil ||
		len(finalAssistant.AssistantStreamCorrelations) != 1 ||
		finalAssistant.Message.Role != llm.RoleAssistant ||
		finalAssistant.Message.Phase == nil ||
		*finalAssistant.Message.Phase != llm.MessagePhaseFinal ||
		!finalAssistant.CommittedTranscriptChanged || finalAssistant.CommittedProvenance == nil {
		t.Fatalf(
			"%s stream facts = first_delta:%+v first_reset:%+v second_delta:%+v final:%+v",
			label,
			firstDelta,
			firstReset,
			secondDelta,
			finalAssistant,
		)
	}
	if *firstDelta.AssistantTranscriptStreamID != *firstReset.AssistantTranscriptStreamID ||
		*firstDelta.AssistantTranscriptStreamID == *secondDelta.AssistantTranscriptStreamID ||
		*secondDelta.AssistantTranscriptStreamID != finalAssistant.AssistantStreamCorrelations[0].StreamID {
		t.Fatalf(
			"%s stream UUIDs = first:%s reset:%s second:%s final:%s",
			label,
			*firstDelta.AssistantTranscriptStreamID,
			*firstReset.AssistantTranscriptStreamID,
			*secondDelta.AssistantTranscriptStreamID,
			finalAssistant.AssistantStreamCorrelations[0].StreamID,
		)
	}
	if firstDeltaIndex >= firstResetIndex ||
		firstResetIndex >= secondDeltaIndex ||
		secondDeltaIndex >= finalAssistantIndex {
		t.Fatalf(
			"%s stream order = first_delta:%d first_reset:%d second_delta:%d final:%d events:%+v",
			label,
			firstDeltaIndex,
			firstResetIndex,
			secondDeltaIndex,
			finalAssistantIndex,
			events,
		)
	}
}

func TestHeadlessRunLeaseAcceptsRetryAfterTools(t *testing.T) {
	const answer = "finished after checking"
	t.Run("final phase", func(t *testing.T) {
		testHeadlessRunRetryAfterTools(t, scriptedllm.FinalAnswer(answer))
	})
	t.Run("explicit end turn", func(t *testing.T) {
		retry := scriptedllm.FinalAnswer(answer)
		retry.Response.Assistant.Phase = textutil.Value(llm.MessagePhaseCommentary)
		retry.Response.EndTurn = new(true)
		testHeadlessRunRetryAfterTools(t, retry)
	})
}

func testHeadlessRunRetryAfterTools(t *testing.T, retry scriptedllm.Step) {
	store := mustCreateTestSession(t)
	owner := leases.New()
	t.Cleanup(owner.Close)
	owner.Claim(store.Identity(), "held", leases.Options{})
	answer := messageContent(retry.Response.Assistant)
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{
		scriptedllm.FinalAnswer("premature"),
		scriptedllm.ToolBatch("", llm.ToolCall{ID: "check", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"true"}`)}),
		retry,
	}})
	events := &liveRunEventCollector{}
	engine := mustNewExecTestEngine(t, store, client, Config{
		Model: "gpt-6-sol", Leases: owner, OnEvent: events.accept,
	})
	if err := engine.SubmitHeadlessPrompt(t.Context(), "finish", nil, nil); err != nil {
		t.Fatal(err)
	}
	result := events.single(t)
	if result.Status != RunStatusCompleted || messageContent(result.AssistantMessage) != answer || owner.Inspect("held") != nil {
		t.Fatalf("retry result = %+v; lease = %+v", result, owner.Inspect("held"))
	}
}

func TestHeadlessRunLeaseEscapeAfterFinalAnswerWithTools(t *testing.T) {
	store := mustCreateTestSession(t)
	owner := leases.New()
	t.Cleanup(owner.Close)
	if !owner.Claim(store.Identity(), "held", leases.Options{}).Acquired {
		t.Fatal("could not acquire test lease")
	}
	const answer = "answer with attached tool"
	step := scriptedllm.ToolBatch(answer, llm.ToolCall{
		ID:    "attached-tool",
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"cmd":"true"}`),
	})
	step.Response.Assistant.Phase = textutil.Value(llm.MessagePhaseFinal)
	client := scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{step, scriptedllm.FinalAnswer("")}})
	events := &liveRunEventCollector{}
	engine := mustNewExecTestEngine(t, store, client, Config{
		Model: "gpt-6-sol", Leases: owner, OnEvent: events.accept,
	})
	if err := engine.SubmitHeadlessPrompt(t.Context(), "finish", nil, nil); err != nil {
		t.Fatal(err)
	}
	result := events.single(t)
	if result.Status != RunStatusCompleted || result.RetryProvenance == nil ||
		messageContent(result.AssistantMessage) != answer || owner.Inspect("held") != nil {
		t.Fatalf("tool-assisted empty exit result = %+v; lease = %+v", result, owner.Inspect("held"))
	}
}

func TestCompletedResponseFinalAnswerWithToolsFinalizesAfterToolPersistence(t *testing.T) {
	t.Parallel()
	const callID = "final-tool"
	step := scriptedllm.ToolBatch("completed", llm.ToolCall{
		ID:    callID,
		Name:  string(toolspec.ToolExecCommand),
		Input: json.RawMessage(`{"cmd":"true"}`),
	})
	step.Response.Assistant.Phase = textutil.Value(llm.MessagePhaseFinal)
	step.StreamDeltas = []llm.AssistantDelta{{
		Text:  "complete",
		Phase: llm.MessagePhaseFinal,
	}}
	var events []Event
	store := mustCreateTestSession(t)
	engine := mustNewExecTestEngine(
		t,
		store,
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{step}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit user turn: %v", err)
	}

	var delta, toolStart, toolCompletion, finalAssistant, terminal *Event
	deltaIndex, toolStartIndex, toolCompletionIndex, finalAssistantIndex, terminalIndex := -1, -1, -1, -1, -1
	for index := range events {
		event := &events[index]
		switch event.Kind {
		case EventAssistantDelta:
			if delta != nil {
				t.Fatalf("multiple assistant deltas: %+v", events)
			}
			delta = event
			deltaIndex = index
		case EventToolCallStarted:
			if event.ToolCall == nil || event.ToolCall.ToolCallID != callID {
				continue
			}
			if toolStart != nil {
				t.Fatalf("multiple starts for final-attached tool: %+v", events)
			}
			toolStart = event
			toolStartIndex = index
		case EventToolCallCompleted:
			if event.ToolResult == nil || event.ToolResult.CallID != callID {
				continue
			}
			if toolCompletion != nil {
				t.Fatalf("multiple completions for final-attached tool: %+v", events)
			}
			toolCompletion = event
			toolCompletionIndex = index
		case EventAssistantMessage:
			if event.Message.Role != llm.RoleAssistant ||
				event.Message.Phase == nil ||
				*event.Message.Phase != llm.MessagePhaseFinal {
				continue
			}
			if finalAssistant != nil {
				t.Fatalf("multiple final assistant events: %+v", events)
			}
			finalAssistant = event
			finalAssistantIndex = index
		case EventAssistantDeltaReset:
			if terminal != nil {
				t.Fatalf("multiple assistant stream terminals: %+v", events)
			}
			terminal = event
			terminalIndex = index
		}
	}

	if delta == nil || toolStart == nil || toolCompletion == nil || finalAssistant == nil || terminal == nil ||
		delta.AssistantTranscriptStreamID == nil ||
		len(finalAssistant.AssistantStreamCorrelations) != 1 ||
		terminal.AssistantTranscriptStreamID == nil ||
		finalAssistant.Message.Role != llm.RoleAssistant ||
		finalAssistant.Message.Phase == nil ||
		*finalAssistant.Message.Phase != llm.MessagePhaseFinal ||
		!finalAssistant.CommittedTranscriptChanged || finalAssistant.CommittedProvenance == nil {
		t.Fatalf(
			"final-attached tool stream facts = delta:%+v start:%+v completion:%+v final:%+v terminal:%+v",
			delta,
			toolStart,
			toolCompletion,
			finalAssistant,
			terminal,
		)
	}
	if deltaIndex >= toolStartIndex ||
		toolStartIndex >= toolCompletionIndex ||
		toolCompletionIndex >= finalAssistantIndex ||
		finalAssistantIndex >= terminalIndex {
		t.Fatalf(
			"final-attached tool event order = delta:%d start:%d completion:%d final:%d terminal:%d events:%+v",
			deltaIndex,
			toolStartIndex,
			toolCompletionIndex,
			finalAssistantIndex,
			terminalIndex,
			events,
		)
	}
	if *delta.AssistantTranscriptStreamID != finalAssistant.AssistantStreamCorrelations[0].StreamID ||
		*delta.AssistantTranscriptStreamID != *terminal.AssistantTranscriptStreamID {
		t.Fatalf(
			"final-attached tool stream UUIDs = delta:%s final:%s terminal:%s",
			*delta.AssistantTranscriptStreamID,
			finalAssistant.AssistantStreamCorrelations[0].StreamID,
			*terminal.AssistantTranscriptStreamID,
		)
	}

	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded final-attached tool records: %v", err)
	}
	toolCompletionRecordIndex, finalAssistantRecordIndex := -1, -1
	for index, record := range window.Records {
		switch payload := mustSessionEventPayload(record).(type) {
		case session.ToolCompletionRecord:
			if payload.CallID != callID {
				continue
			}
			if toolCompletionRecordIndex >= 0 {
				t.Fatalf("multiple persisted completions for final-attached tool: %+v", window.Records)
			}
			if payload.Name != string(toolspec.ToolExecCommand) || payload.IsError {
				t.Fatalf("persisted final-attached tool completion = %+v", payload)
			}
			toolCompletionRecordIndex = index
		case session.MessageRecord:
			message, restoreErr := llmMessageFromSessionRecord(payload)
			if restoreErr != nil {
				t.Fatalf("restore persisted message: %v", restoreErr)
			}
			if message.Role != llm.RoleAssistant ||
				message.Phase == nil ||
				*message.Phase != llm.MessagePhaseFinal {
				continue
			}
			if finalAssistantRecordIndex >= 0 {
				t.Fatalf("multiple persisted final assistants: %+v", window.Records)
			}
			finalAssistantRecordIndex = index
		}
	}
	if toolCompletionRecordIndex < 0 ||
		finalAssistantRecordIndex < 0 ||
		toolCompletionRecordIndex >= finalAssistantRecordIndex {
		t.Fatalf(
			"final-attached tool persisted order = completion:%d final:%d records:%+v",
			toolCompletionRecordIndex,
			finalAssistantRecordIndex,
			window.Records,
		)
	}
}

func TestSubmitUserMessageFinalAnswerWithMixedToolCallsMaterializesAllToolsBeforeSingleFinal(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCall{
		{ID: "final-tool-one", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"true"}`)},
		{ID: "final-tool-two", Name: string(toolspec.ToolExecCommand), Input: json.RawMessage(`{"cmd":"true"}`)},
	}
	step := scriptedllm.ToolBatch("completed", calls...)
	step.Response.Assistant.Phase = textutil.Value(llm.MessagePhaseFinal)
	step.StreamDeltas = []llm.AssistantDelta{{Text: "complete", Phase: llm.MessagePhaseFinal}}
	reasoningOutput, reasoningPart := int64(0), int64(0)
	step.ReasoningDeltas = []llm.ReasoningSummaryDelta{{
		SourceCoordinate: &llm.ReasoningSourceCoordinate{
			OutputIndex: &reasoningOutput,
			PartIndex:   &reasoningPart,
		},
		Text: "final tools reasoning",
	}}
	step.Response.Reasoning = []llm.ReasoningEntry{{
		Role: textutil.Value(string(transcript.EntryRoleReasoning)),
		Text: "final tools reasoning",
		SourceCoordinate: &llm.ReasoningSourceCoordinate{
			OutputIndex: &reasoningOutput,
			PartIndex:   &reasoningPart,
		},
	}}
	var events []Event
	store := mustCreateTestSession(t)
	engine := mustNewExecTestEngine(t, store, scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{step}}), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit turn: %v", err)
	}

	starts, completions := map[string]int{}, map[string]int{}
	finalIndex, terminalIndex, reasoningRows := -1, -1, 0
	var reasoningIndex *int
	for index, event := range events {
		switch event.Kind {
		case EventToolCallStarted:
			if event.ToolCall != nil {
				starts[string(event.ToolCall.ToolCallID)] = index
			}
		case EventToolCallCompleted:
			if event.ToolResult != nil {
				completions[string(event.ToolResult.CallID)] = index
			}
		case EventAssistantMessage:
			if event.Message.Role == llm.RoleAssistant && event.Message.Phase != nil && *event.Message.Phase == llm.MessagePhaseFinal {
				if finalIndex >= 0 {
					t.Fatalf("multiple final assistant events: %+v", events)
				}
				finalIndex = index
			}
		case EventAssistantDeltaReset:
			terminalIndex = index
		case EventLocalEntryAdded:
			if event.LocalEntry != nil && event.LocalEntry.Role == string(transcript.EntryRoleReasoning) {
				reasoningRows++
				eventIndex := index
				reasoningIndex = &eventIndex
				if event.LocalEntry.Text != "final tools reasoning" {
					t.Fatalf("final-answer-with-tools reasoning text = %q", event.LocalEntry.Text)
				}
			}
		}
	}
	if finalIndex < 0 || terminalIndex <= finalIndex {
		t.Fatalf("final/terminal order = final:%d terminal:%d events:%+v", finalIndex, terminalIndex, events)
	}
	if reasoningRows != 1 || reasoningIndex == nil || *reasoningIndex >= finalIndex {
		t.Fatalf(
			"final-answer-with-tools reasoning/final order is invalid: final:%d reasoning_rows:%d events:%+v",
			finalIndex,
			reasoningRows,
			events,
		)
	}
	for _, call := range calls {
		start, started := starts[string(call.ID)]
		completion, completed := completions[string(call.ID)]
		if !started || !completed || start >= completion || completion >= *reasoningIndex || *reasoningIndex >= finalIndex {
			t.Fatalf(
				"tool/reasoning/final order %s = start:%d completion:%d final:%d events:%+v",
				call.ID,
				start,
				completion,
				finalIndex,
				events,
			)
		}
	}
	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(16)
	if err != nil {
		t.Fatalf("read bounded records: %v", err)
	}
	recordCompletions, persistedFinalIndex := map[string]int{}, -1
	var persistedReasoningIndex *int
	persistedFinalCount, persistedReasoningCount := 0, 0
	for index, record := range window.Records {
		switch payload := mustSessionEventPayload(record).(type) {
		case session.ToolCompletionRecord:
			recordCompletions[payload.CallID] = index
		case session.LocalEntryRecord:
			if payload.Role == string(transcript.EntryRoleReasoning) && payload.Text != nil {
				persistedReasoningCount++
				recordIndex := index
				persistedReasoningIndex = &recordIndex
				if *payload.Text != "final tools reasoning" {
					t.Fatalf("persisted final-answer-with-tools reasoning text = %q", *payload.Text)
				}
			}
		case session.MessageRecord:
			message, restoreErr := llmMessageFromSessionRecord(payload)
			if restoreErr != nil {
				t.Fatalf("restore message: %v", restoreErr)
			}
			if message.Role == llm.RoleAssistant && message.Phase != nil && *message.Phase == llm.MessagePhaseFinal {
				persistedFinalCount++
				persistedFinalIndex = index
			}
		}
	}
	if persistedReasoningCount != 1 ||
		persistedReasoningIndex == nil ||
		persistedFinalCount != 1 ||
		persistedFinalIndex < 0 ||
		*persistedReasoningIndex >= persistedFinalIndex {
		t.Fatalf(
			"persisted final-answer-with-tools reasoning/final order is invalid: final:%d reasoning_count:%d final_count:%d records:%+v",
			persistedFinalIndex,
			persistedReasoningCount,
			persistedFinalCount,
			window.Records,
		)
	}
	for _, call := range calls {
		if completion, ok := recordCompletions[string(call.ID)]; !ok ||
			completion >= *persistedReasoningIndex ||
			*persistedReasoningIndex >= persistedFinalIndex {
			t.Fatalf(
				"persisted tool/reasoning/final order %s = completion:%d final:%d records:%+v",
				call.ID,
				completion,
				persistedFinalIndex,
				window.Records,
			)
		}
	}
}

func TestBlankStreamedFinalSkipsFinalPublication(t *testing.T) {
	t.Parallel()
	var events []Event
	engine := mustNewExecTestEngine(t, mustCreateTestSession(t), fakeNoopStreamClient{}, Config{
		Model:   "gpt-6-sol",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	if _, err := engine.SubmitUserMessage(context.Background(), "turn"); err != nil {
		t.Fatalf("submit blank stream: %v", err)
	}
	var delta, reset *Event
	for index := range events {
		event := &events[index]
		switch event.Kind {
		case EventAssistantDelta:
			delta = event
		case EventAssistantDeltaReset:
			reset = event
		case EventAssistantMessage, EventModelResponse:
			t.Fatalf("blank streamed final published %s: %+v", event.Kind, event)
		}
	}
	if delta != nil || reset != nil {
		t.Fatalf("blank stream emitted terminal facts = delta:%+v reset:%+v", delta, reset)
	}
}

func TestWorkflowInvalidCompletionFailClosedWhenConfiguredCapInvalid(t *testing.T) {
	t.Parallel()
	scopeID := runtimeids.NewExecutionScopeID()
	controller := &interruptingWorkflowProtocolViolationController{}
	client := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Phase:   textutil.Value(llm.MessagePhaseFinal),
			Content: textutil.Value("invalid workflow completion"),
		},
	}}}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateTestSession(t),
		client,
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				CompletionMode:         workflowruntime.CompletionModeTool,
				UseAutomaticToolChoice: true,
			},
			ScopeID:                      scopeID,
			MaxInvalidCompletionAttempts: 0,
			Controller:                   controller,
		},
		Config{
			Model: "gpt-6-sol",
		},
	)

	if _, err := engine.SubmitWorkflowTurn(context.Background()); err != nil {
		t.Fatalf("submit workflow turn: %v", err)
	}
	if len(client.calls) != 1 || client.calls[0].ToolChoiceMode != llm.ToolChoiceModeAutomatic {
		t.Fatalf("workflow requests = %+v, want one automatic-tool request", client.calls)
	}
	if len(controller.violations) != 1 {
		t.Fatalf("workflow protocol violations = %+v", controller.violations)
	}
	violation := controller.violations[0]
	if violation.MaxCount != 1 || violation.ScopeID != scopeID {
		t.Fatalf("workflow protocol violation = %+v", violation)
	}
	if controller.result.Count != 1 || !controller.result.Interrupted {
		t.Fatalf("workflow protocol violation result = %+v", controller.result)
	}
}

func TestWorkflowCompletionControllerFailureEndsTurnWithoutProtocolViolation(t *testing.T) {
	t.Parallel()
	scopeID := runtimeids.NewExecutionScopeID()
	controller := &failingWorkflowCompletionController{}
	completionResponse := llm.Response{Assistant: llm.Message{
		Role:    llm.RoleAssistant,
		Phase:   textutil.Value(llm.MessagePhaseFinal),
		Content: textutil.Value(`{"commentary":"complete","summary":"done"}`),
	}}
	engine := mustNewWorkflowTestEngine(
		t,
		mustCreateTestSession(t),
		&fakeClient{responses: []llm.Response{completionResponse}},
		&workflowruntime.CurrentNodeExecutionConfig{
			PromptContract: workflowruntime.PromptContract{
				Contract: workflowruntime.CompletionContract{
					Transitions: []workflow.CompletionTransition{{
						ID:         "done",
						Parameters: []workflow.Parameter{{Key: "summary"}},
					}},
				},
				CompletionMode: workflowruntime.CompletionModeUnstructuredOutput,
			},
			ScopeID:                      scopeID,
			MaxInvalidCompletionAttempts: 2,
			Controller:                   controller,
		},
		Config{
			Model: "gpt-6-sol",
		},
	)

	if _, err := engine.SubmitWorkflowTurn(context.Background()); err == nil {
		t.Fatal("workflow completion operational failure did not end the turn")
	}
	if len(controller.violationRequests) != 0 || len(controller.violationResults) != 0 {
		t.Fatalf(
			"operational failure consumed workflow protocol budget: requests=%+v results=%+v",
			controller.violationRequests,
			controller.violationResults,
		)
	}
	if terminal := engine.workflowCompletion(); terminal != nil {
		t.Fatalf("workflow terminal state after controller failures = %+v", terminal)
	}
}

func TestCompletedResponseCorrelatesFinalizationWithPostCompactionStream(t *testing.T) {
	t.Parallel()
	first := scriptedllm.FinalAnswer("first")
	first.StreamDeltas = []llm.AssistantDelta{{Text: "first", Phase: llm.MessagePhaseFinal}}
	second := scriptedllm.FinalAnswer("second")
	second.StreamDeltas = []llm.AssistantDelta{{Text: "second", Phase: llm.MessagePhaseFinal}}

	var events []Event
	engine := mustNewExecTestEngine(
		t,
		mustCreateTestSession(t),
		scriptedllm.NewClient(scriptedllm.Script{Steps: []scriptedllm.Step{first, second}}),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)

	if _, err := engine.SubmitUserMessage(context.Background(), "first input"); err != nil {
		t.Fatalf("submit pre-compaction message: %v", err)
	}
	if err := steerInActiveTestRun(t, engine,
		steerTestPreparedHistoryIntent("local", compactionModeAuto, 1, nil, preparedCompactionHistory{items: nil}),
	); err != nil {
		t.Fatalf("persist history replacement: %v", err)
	}
	activeSegmentStart := engine.CommittedTranscriptEntryCount()
	events = nil

	if _, err := engine.SubmitUserMessage(context.Background(), "second input"); err != nil {
		t.Fatalf("submit post-compaction message: %v", err)
	}

	var delta, finalized *Event
	for index := range events {
		event := &events[index]
		switch event.Kind {
		case EventAssistantDelta:
			if delta != nil {
				t.Fatalf("multiple post-compaction assistant deltas: %+v", events)
			}
			delta = event
		case EventAssistantMessage:
			if finalized != nil {
				t.Fatalf("multiple post-compaction finalized assistant messages: %+v", events)
			}
			finalized = event
		}
	}
	if delta == nil || finalized == nil ||
		delta.AssistantTranscriptStreamID == nil ||
		len(finalized.AssistantStreamCorrelations) != 1 ||
		delta.AssistantStreamMetadata == nil ||
		!finalized.CommittedTranscriptChanged || finalized.CommittedProvenance == nil {
		t.Fatalf("post-compaction stream finalization events = %+v", events)
	}
	if delta.AssistantStreamMetadata.BaseCommittedEntryCount != activeSegmentStart+1 ||
		*delta.AssistantTranscriptStreamID != finalized.AssistantStreamCorrelations[0].StreamID {
		t.Fatalf(
			"post-compaction stream coordinates = delta:%+v finalized:%+v active_segment_start=%d",
			delta,
			finalized,
			activeSegmentStart,
		)
	}

}

type externallyCompletedWorkflowController struct {
	engine *Engine
}

func (c *externallyCompletedWorkflowController) bindWorkflowCompletionEngine(engine *Engine) {
	c.engine = engine
}

type interruptingWorkflowProtocolViolationController struct {
	externallyCompletedWorkflowController
	violations []workflowruntime.ViolationRequest
	result     workflowruntime.ViolationResult
}

func (c *interruptingWorkflowProtocolViolationController) RecordProtocolViolation(
	_ context.Context,
	request workflowruntime.ViolationRequest,
) (workflowruntime.ViolationResult, error) {
	c.violations = append(c.violations, request)
	c.result = workflowruntime.ViolationResult{Count: 1, Interrupted: true}
	return c.result, nil
}

type failingWorkflowCompletionController struct {
	externallyCompletedWorkflowController
	violationRequests []workflowruntime.ViolationRequest
	violationResults  []workflowruntime.ViolationResult
}

func (c *failingWorkflowCompletionController) CompleteAgentCurrentNode(
	context.Context,
	workflowruntime.AgentCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	err := errors.New("workflow completion unavailable")
	return workflowruntime.CompletionResult{}, err
}

func (c *failingWorkflowCompletionController) RecordProtocolViolation(
	_ context.Context,
	request workflowruntime.ViolationRequest,
) (workflowruntime.ViolationResult, error) {
	c.violationRequests = append(c.violationRequests, request)
	result := workflowruntime.ViolationResult{
		Count:       int64(len(c.violationResults) + 1),
		Interrupted: len(c.violationResults)+1 >= request.MaxCount,
	}
	c.violationResults = append(c.violationResults, result)
	return result, nil
}

func (c *externallyCompletedWorkflowController) CompleteAgentCurrentNode(
	_ context.Context,
	req workflowruntime.AgentCompletionRequest,
) (workflowruntime.CompletionResult, error) {
	return applyWorkflowCompletionForTest(c.engine, req, func() (workflowruntime.CompletionResult, error) {
		return workflowruntime.CompletionResult{}, nil
	})
}

func (c *externallyCompletedWorkflowController) RecordProtocolViolation(
	context.Context,
	workflowruntime.ViolationRequest,
) (workflowruntime.ViolationResult, error) {
	return workflowruntime.ViolationResult{}, nil
}

func (c *externallyCompletedWorkflowController) ResetProtocolViolationBudget(runtimeids.ExecutionScopeID) error {
	return nil
}
