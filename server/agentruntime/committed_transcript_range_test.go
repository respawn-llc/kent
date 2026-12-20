package runtime

import (
	"context"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

func TestStepLoopPersistsReasoningAsDetailLocalEntry(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	client := &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{
			Role:    llm.RoleAssistant,
			Content: textutil.Value("final"),
			Phase:   textutil.Value(llm.MessagePhaseFinal),
		},
		Reasoning: []llm.ReasoningEntry{{
			Role: textutil.Value(string(transcript.EntryRoleReasoning)),
			Text: "reasoning progress",
		}},
		Usage: llm.Usage{WindowTokens: 200_000},
	}}}
	var events []Event
	engine := mustNewTestEngine(
		t,
		store,
		client,
		tools.NewRegistry(),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()

	if _, err := engine.runStepLoop(context.Background(), activeStepID); err != nil {
		t.Fatalf("run step loop: %v", err)
	}

	var localEvents []Event
	for index := range events {
		event := events[index]
		if event.Kind == EventLocalEntryAdded {
			localEvents = append(localEvents, event)
		}
	}
	if len(localEvents) != 1 {
		t.Fatalf("reasoning local-entry events = %+v", localEvents)
	}
	localEvent := localEvents[0]
	if !localEvent.CommittedTranscriptChanged ||
		localEvent.LocalEntry == nil ||
		localEvent.LocalEntry.Visibility != transcript.EntryVisibilityDetail {
		t.Fatalf("reasoning local-entry event = %+v", localEvent)
	}

	window, err := mustMaterializeTestEventLog(t, store).ReadRecentRecords(8)
	if err != nil {
		t.Fatalf("read bounded reasoning records: %v", err)
	}
	var localRecords []session.LocalEntryRecord
	for _, record := range window.Records {
		entry, ok := mustSessionEventPayload(record).(session.LocalEntryRecord)
		if ok {
			localRecords = append(localRecords, entry)
		}
	}
	if len(localRecords) != 1 || localRecords[0].Visibility != session.EntryVisibilityDetail {
		t.Fatalf("persisted reasoning local entries = %+v", localRecords)
	}
}

func TestDeveloperContextTranscriptRowsRespectVisibilityMatrix(t *testing.T) {
	t.Parallel()
	tests := []struct {
		messageType llm.MessageType
		visibility  transcript.EntryVisibility
	}{
		{llm.MessageTypeSubagents, transcript.EntryVisibilityDetail},
		{llm.MessageTypeWorkspaces, transcript.EntryVisibilityDetail},
		{llm.MessageTypeWorkflowMode, transcript.EntryVisibilityOngoingCollapsed},
		{llm.MessageTypeWorktreeMode, transcript.EntryVisibilityOngoing},
		{llm.MessageTypeWorktreeModeExit, transcript.EntryVisibilityOngoing},
		{llm.MessageTypeGoal, transcript.EntryVisibilityOngoing},
		{llm.MessageTypeActiveGoalContinuation, transcript.EntryVisibilityDetail},
		{llm.MessageTypeBackgroundNotice, transcript.EntryVisibilityOngoingCollapsed},
	}

	for _, test := range tests {
		facts := TranscriptCommittedRowFactsFromEvent(Event{
			Kind: EventConversationUpdated,
			Message: llm.Message{
				Role:        llm.RoleDeveloper,
				MessageType: textutil.Value(test.messageType),
				Content:     textutil.Value("context"),
			},
		})
		if len(facts) != 1 ||
			facts[0].Kind != TranscriptCommittedRowFactNotice ||
			facts[0].Notice == nil ||
			facts[0].Notice.MessageType != test.messageType ||
			facts[0].Visibility != test.visibility {
			t.Fatalf("developer-context transcript rows = %+v", facts)
		}
	}
}

func TestAssistantTranscriptRowsRespectPhaseVisibility(t *testing.T) {
	t.Parallel()
	tests := []struct {
		phase      llm.MessagePhase
		visibility transcript.EntryVisibility
	}{
		{llm.MessagePhaseCommentary, transcript.EntryVisibilityOngoing},
		{llm.MessagePhaseFinal, transcript.EntryVisibilityOngoing},
	}

	for _, test := range tests {
		facts := TranscriptCommittedRowFactsFromEvent(Event{
			Kind: EventAssistantMessage,
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Phase:   textutil.Value(test.phase),
				Content: textutil.Value("response"),
			},
		})
		if len(facts) != 1 ||
			facts[0].Kind != TranscriptCommittedRowFactAssistant ||
			facts[0].Assistant == nil ||
			facts[0].Assistant.Phase != test.phase ||
			facts[0].Visibility != test.visibility {
			t.Fatalf("assistant transcript rows = %+v", facts)
		}
	}
}

func TestBackgroundNoticeTranscriptRowPreservesExitCode(t *testing.T) {
	t.Parallel()
	exitCode := 2
	facts := TranscriptCommittedRowFactsFromEvent(Event{
		Kind: EventConversationUpdated,
		Message: llm.Message{
			Role:               llm.RoleDeveloper,
			MessageType:        textutil.Value(llm.MessageTypeBackgroundNotice),
			Content:            textutil.Value("background"),
			BackgroundExitCode: &exitCode,
		},
	})
	if len(facts) != 1 ||
		facts[0].Kind != TranscriptCommittedRowFactNotice ||
		facts[0].Notice == nil ||
		facts[0].Notice.MessageType != llm.MessageTypeBackgroundNotice ||
		facts[0].Notice.BackgroundExitCode == nil ||
		*facts[0].Notice.BackgroundExitCode != exitCode {
		t.Fatalf("background-notice transcript rows = %+v", facts)
	}
}

func TestTranscriptHydrationRetainsAdjacentRowsAroundProviderEmptyAssistant(t *testing.T) {
	t.Parallel()
	const (
		beforeStepID = "11111111-1111-4111-8111-111111111111"
		emptyStepID  = "22222222-2222-4222-8222-222222222222"
		afterStepID  = "33333333-3333-4333-8333-333333333333"
	)
	store := mustCreateFileTestSession(t)
	for _, testCase := range []struct {
		stepID  string
		message llm.Message
	}{
		{
			stepID:  beforeStepID,
			message: llm.Message{Role: llm.RoleUser, Content: textutil.Value("before")},
		},
		{
			stepID:  emptyStepID,
			message: llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal)},
		},
		{
			stepID:  afterStepID,
			message: llm.Message{Role: llm.RoleUser, Content: textutil.Value("after")},
		},
	} {
		if _, _, err := appendTestEvent(t, store, testCase.stepID, testCase.message); err != nil {
			t.Fatalf("append persisted message for step %q: %v", testCase.stepID, err)
		}
	}

	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	_, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	rows := mustNewestTranscriptFacts(t, engine)
	if len(rows) != 2 {
		t.Fatalf("hydrated rows = %+v", rows)
	}
	for index, stepID := range []string{beforeStepID, afterStepID} {
		row := rows[index]
		if row.StepID == nil || *row.StepID != stepID || row.Kind != TranscriptCommittedRowFactUser || row.User == nil {
			t.Fatalf("hydrated row[%d] = %+v", index, row)
		}
	}
}

func TestReopenedCompactionAdvancesTranscriptOnLocalAppend(t *testing.T) {
	t.Parallel()
	store := mustCreateFileTestSession(t)
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
	for _, id := range []string{"first", "second"} {
		if err := engine.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "notice", NoticeID: id}); err != nil {
			t.Fatalf("append pre-compaction entry: %v", err)
		}
	}
	if err := steerInActiveTestRun(t, engine,
		steerTestPreparedHistoryIntent("local", compactionModeAuto, 1, nil, preparedCompactionHistory{items: llm.ItemsFromMessages([]llm.Message{{
			Role:        llm.RoleUser,
			MessageType: textutil.Value(llm.MessageTypeCompactionSummary),
			Content:     textutil.Value("summary"),
		}})}),
	); err != nil {
		t.Fatalf("persist history replacement: %v", err)
	}
	if got := engine.CommittedTranscriptEntryCount(); got != 3 {
		t.Fatalf("pre-reopen committed entry count = %d", got)
	}
	if err := engine.Close(); err != nil {
		t.Fatalf("close compacted engine: %v", err)
	}

	var events []Event
	reopened := mustNewTestEngine(
		t,
		mustOpenFileTestSession(t, store.Dir()),
		&fakeClient{},
		tools.NewRegistry(),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened engine: %v", err)
		}
	})
	if got := reopened.CommittedTranscriptEntryCount(); got != 3 {
		t.Fatalf("reopened committed entry count = %d", got)
	}
	if err := reopened.ReportOperatorFeedback(t.Context(), OperatorFeedback{Kind: FeedbackCommandInfo, Text: "notice", NoticeID: "third"}); err != nil {
		t.Fatalf("append post-reopen entry: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("post-reopen events = %+v", events)
	}
	event := events[0]
	if event.Kind != EventLocalEntryAdded || !event.CommittedTranscriptChanged ||
		event.CommittedProvenance == nil || reopened.CommittedTranscriptEntryCount() != 4 {
		t.Fatalf("post-reopen append = %+v", event)
	}
}

func TestHistoryReplacementPublishesPreservedUserMessageBeforeFollowingLocalEntry(t *testing.T) {
	t.Parallel()
	var events []Event
	engine := mustNewTestEngine(
		t,
		mustCreateFileTestSession(t),
		&fakeClient{},
		tools.NewRegistry(),
		Config{
			Model:   "gpt-6-sol",
			OnEvent: func(event Event) { events = append(events, event) },
		},
	)
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	carryover := llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionPreservedUserMessage), Content: textutil.Value("carryover")}
	if err := engine.steer(activeStepID, steerTestPreparedHistoryIntent("local", compactionModeManual, 1, nil, preparedCompactionHistory{items: llm.ItemsFromMessages([]llm.Message{
		{
			Role:        llm.RoleUser,
			MessageType: textutil.Value(llm.MessageTypeCompactionSummary),
			Content:     textutil.Value("summary"),
		},
		carryover,
	})}),
	); err != nil {
		t.Fatalf("persist manual history replacement: %v", err)
	}
	if err := seedStepLocal(engine, activeStepID, storedLocalEntry{
		Role: string(transcript.EntryRoleSystem),
		Text: "notice",
	}); err != nil {
		t.Fatalf("append following local entry: %v", err)
	}

	committed := committedTranscriptEventsWithEntries(events)
	if len(committed) != 3 {
		t.Fatalf("manual-compaction committed events = %+v", committed)
	}
	if !committed[0].LocalEntryProjected ||
		!committed[1].LocalEntryProjected ||
		committed[2].LocalEntryProjected {
		t.Fatalf("manual-compaction projection provenance = %+v", committed)
	}
	wantTypes := []llm.MessageType{
		llm.MessageTypeCompactionSummary,
		llm.MessageTypeCompactionPreservedUserMessage,
	}
	for index, wantType := range wantTypes {
		facts := TranscriptCommittedRowFactsFromEvent(committed[index])
		if len(facts) != 1 ||
			facts[0].Notice == nil ||
			facts[0].Notice.MessageType != wantType {
			t.Fatalf("manual-compaction projected row[%d] = %+v", index, facts)
		}
	}
}
