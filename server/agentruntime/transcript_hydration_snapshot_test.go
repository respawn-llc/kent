package runtime

import (
	"encoding/json"
	"testing"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/textutil"
)

func TestTranscriptHydrationUpdatesPendingWebSearchTarget(t *testing.T) {
	for _, tc := range []struct {
		name, initialAction, action, target string
	}{
		{"search", `null`, `{"type":"search","query":"kent session transcripts"}`, "kent session transcripts"},
		{"open page", `null`, `{"type":"open_page","url":"https://example.com/docs"}`, "https://example.com/docs"},
		{"find in page", `{"type":"find_in_page","pattern":"install"}`, `{"type":"find_in_page","pattern":"install","url":"https://example.com/docs"}`, "https://example.com/docs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newTranscriptHydrationSnapshotTestEngine(t, &fakeClient{})
			stepID := runtimeTestStepID("web-search-target")
			defer setTestActiveStep(engine, stepID)()
			run := &RunSnapshot{StepID: stepID, Status: RunStatusRunning, ActiveKind: ActiveKindUserTurn}
			engine.liveRun.beginStep(run)
			publish := func(raw string) {
				t.Helper()
				if err := engine.steerProviderOutputItem(stepID, llm.ResponseItem{
					Type: llm.ResponseItemTypeOther, Raw: json.RawMessage(raw),
				}); err != nil {
					t.Fatal(err)
				}
			}
			publish(`{"type":"web_search_call","id":"ws_target","status":"in_progress","action":` + tc.initialAction + `}`)
			starts := hydrationSnapshot(t, engine).InFlightTools
			if len(starts) != 1 || starts[0].Presentation == nil || starts[0].Presentation.Command != "" {
				t.Fatalf("search without a target = %+v", starts)
			}
			publish(`{"type":"web_search_call","id":"ws_target","status":"completed","action":` + tc.action + `}`)
			updated := hydrationSnapshot(t, engine).InFlightTools
			if len(updated) != 1 || updated[0].ToolCallID != starts[0].ToolCallID ||
				updated[0].Presentation == nil || updated[0].Presentation.Command != tc.target {
				t.Fatalf("search with target %q = %+v", tc.target, updated)
			}
			_, result := engine.liveRun.finishStepDeferred(run, RunStatusCompleted, nil, false)
			if result == nil || result.WorkPerformed {
				t.Fatalf("one search with a target update yielded %+v", result)
			}
		})
	}
}

func newTranscriptHydrationSnapshotTestEngine(t *testing.T, client llm.Client) *Engine {
	t.Helper()
	return mustNewTestEngine(t, mustCreateFileTestSession(t), client, tools.NewRegistry(), Config{Model: "gpt-6-sol"})
}

func hydrationSnapshot(t *testing.T, engine *Engine) TranscriptHydrationSnapshot {
	t.Helper()
	var snapshot TranscriptHydrationSnapshot
	if err := engine.WithTranscriptHydrationSnapshot(func(value TranscriptHydrationSnapshot) error {
		snapshot = value
		return nil
	}); err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	return snapshot
}

func TestTranscriptHydrationSnapshotProjectsLiveAssistantStream(t *testing.T) {
	engine := newTranscriptHydrationSnapshotTestEngine(t, &fakeClient{})
	stepID := runtimeTestStepID("streaming-assistant")
	restoreStep := setTestActiveStep(engine, stepID)
	defer restoreStep()

	engine.transcriptRuntimeState().AppendStreamingDelta(
		stepID,
		4,
		2,
		llm.AssistantDelta{Text: "hello", Phase: llm.MessagePhaseFinal},
	)

	snapshot := hydrationSnapshot(t, engine)
	if len(snapshot.ActiveAssistants) != 1 ||
		snapshot.ActiveAssistants[0].Text != "hello" ||
		snapshot.ActiveAssistants[0].Metadata.StepID != stepID ||
		snapshot.ActiveAssistants[0].Metadata.BaseRevision != 4 ||
		snapshot.ActiveAssistants[0].Metadata.BaseCommittedEntryCount != 2 ||
		snapshot.ActiveAssistants[0].Phase != llm.MessagePhaseFinal {
		t.Fatalf("live assistant stream = %+v", snapshot)
	}
}

func TestTranscriptHydrationSnapshotProjectsAndResetsOwnerLiveFacts(t *testing.T) {
	engine := newTranscriptHydrationSnapshotTestEngine(t, &fakeClient{})
	stepID := runtimeTestStepID("step-current")
	restoreStep := setTestActiveStep(engine, stepID)
	defer restoreStep()
	outputIndex, partIndex := int64(0), int64(0)
	if err := engine.steer(stepID, steerReasoningDeltaIntent(llm.ReasoningSummaryDelta{
		SourceCoordinate: &llm.ReasoningSourceCoordinate{OutputIndex: &outputIndex, PartIndex: &partIndex},
		Text:             "inspect the repository", CurrentStatus: &llm.ReasoningStatus{Text: "Planning"},
	})); err != nil {
		t.Fatalf("reasoning: %v", err)
	}
	for _, call := range []llm.ToolCall{{ID: "call-1", Name: "shell"}, {ID: "call-2", Name: "patch"}} {
		if _, err := engine.transcriptRuntimeState().RecordLiveToolStart(stepID, call); err != nil {
			t.Fatalf("tool %s: %v", call.ID, err)
		}
	}
	snapshot := hydrationSnapshot(t, engine)
	if snapshot.ActiveThinkingStatus == nil || snapshot.ActiveThinkingStatus.StepID != stepID ||
		snapshot.ActiveThinkingStatus.Text != "Planning" ||
		len(snapshot.ActiveReasoningTraces) != 1 ||
		snapshot.ActiveReasoningTraces[0].Text != "inspect the repository" {
		t.Fatalf("reasoning = status %+v traces %+v", snapshot.ActiveThinkingStatus, snapshot.ActiveReasoningTraces)
	}
	if len(snapshot.InFlightTools) != 2 || snapshot.InFlightTools[0].ToolCallID != "call-1" ||
		snapshot.InFlightTools[1].ToolCallID != "call-2" {
		t.Fatalf("owner facts = tools %+v", snapshot.InFlightTools)
	}
	if err := engine.steer(stepID, steerClearStreamingStateIntent(), steerResetReasoningStateIntent()); err != nil {
		t.Fatalf("reset reasoning: %v", err)
	}
	afterReset := hydrationSnapshot(t, engine)
	if afterReset.ActiveThinkingStatus == nil || afterReset.ActiveThinkingStatus.Text != "Planning" {
		t.Fatalf("thinking status after reset = %+v", afterReset.ActiveThinkingStatus)
	}
	if len(afterReset.ActiveReasoningTraces) != 0 {
		t.Fatalf("reasoning traces after reset = %+v", afterReset.ActiveReasoningTraces)
	}
}

func TestTranscriptHydrationSnapshotProjectsAndResetsRuntimeOwners(t *testing.T) {
	engine := newTranscriptHydrationSnapshotTestEngine(t, &fakeClient{})
	stepID := runtimeTestStepID("step-owner")
	restoreStep := setTestActiveStep(engine, stepID)
	defer restoreStep()
	engine.compactionRuntimeState().SetCount(7)
	if err := engine.steer(stepID,
		steerCompactionActivityIntent(true, "remote", 8, ActiveKindCompaction),
		steerEventIntent(Event{Kind: EventCompactionStarted, StepID: exactStepIDPointer(stepID), Compaction: &CompactionStatus{Mode: "remote", Count: 8}}),
	); err != nil {
		t.Fatalf("steer active owner events: %v", err)
	}
	engine.setLastUsage(llm.Usage{InputTokens: textutil.Value(123), WindowTokens: 1000, ContextUsage: &llm.ContextUsage{Tokens: 123, MeasurementPoint: llm.ContextMeasurementInput}})
	if _, err := engine.SetGoal(t.Context(), "ship the owner snapshot", session.GoalActorUser); err != nil {
		t.Fatalf("set goal: %v", err)
	}
	snapshot := hydrationSnapshot(t, engine)
	if snapshot.ActiveCompaction == nil || snapshot.ActiveCompaction.StepID != stepID ||
		snapshot.ActiveCompaction.Count != 8 {
		t.Fatalf("compaction = active %+v", snapshot.ActiveCompaction)
	}
	if snapshot.ContextUsage == nil ||
		snapshot.ContextUsage.WindowTokens != engine.ContextUsage().WindowTokens ||
		snapshot.ContextUsage.UsedTokens <= 0 {
		t.Fatalf("context usage = %+v", snapshot.ContextUsage)
	}
	if snapshot.Goal == nil || snapshot.Goal.Status != session.GoalStatusActive {
		t.Fatalf("goal = %+v", snapshot.Goal)
	}

	if err := engine.steer(stepID,
		steerCompactionActivityIntent(false, "", 0, ActiveKindCompaction),
		steerEventIntent(Event{Kind: EventCompactionCompleted, StepID: exactStepIDPointer(stepID)}),
	); err != nil {
		t.Fatalf("steer terminal owner events: %v", err)
	}
	snapshot = hydrationSnapshot(t, engine)
	if snapshot.ActiveCompaction != nil {
		t.Fatalf("terminal owner state = compaction %+v", snapshot.ActiveCompaction)
	}
}

func TestEngineCloseAbortsLiveToolsWithTheirRecordedExactStep(t *testing.T) {
	var events []Event
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, tools.NewRegistry(), Config{
		Model:   "gpt-6-sol",
		OnEvent: func(event Event) { events = append(events, event) },
	})
	stepID := runtimeTestStepID("close-live-tool")
	call := llm.ToolCall{ID: "call-close", Name: "shell"}
	if _, err := engine.transcriptRuntimeState().RecordLiveToolStart(stepID, call); err != nil {
		t.Fatalf("record live tool: %v", err)
	}

	if err := engine.Close(); err != nil {
		t.Fatalf("close engine: %v", err)
	}
	if live := engine.transcriptRuntimeState().LiveToolSnapshot(); len(live) != 0 {
		t.Fatalf("live tools after close = %+v, want none", live)
	}
	for _, event := range events {
		if event.Kind == EventToolCallAborted && event.ToolCall != nil && event.ToolCall.ID == call.ID {
			if event.StepID == nil || *event.StepID != stepID {
				t.Fatalf("aborted tool Step = %v, want %s", event.StepID, stepID)
			}
			return
		}
	}
	t.Fatal("close did not publish the live tool abort")
}
