package runtime

import (
	"errors"
	"testing"

	"core/server/llm"
	contextpb "core/shared/protoapi/gen/kent/api/chat_context"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
)

func completeManualEligibilityAgentStep(t *testing.T, engine *Engine) {
	t.Helper()
	engine.compaction.SetManualCompactionEligible(true)
}

func TestManualCompactionRejectsTooSoonBeforeScheduling(t *testing.T) {
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("summary"),
			},
		}},
	}
	engine := mustNewTestEngine(t, mustCreateTestSession(t), client, newTestToolRegistry(t), Config{
		Model:          "gpt-6-sol",
		CompactionMode: "local",
	})
	engine.compaction.SetManualCompactionEligible(false)

	if err := engine.CompactContextAdmissionWithAcceptance(
		t.Context(),
		runtimeinput.ManualCompactionAdmission{},
		nil,
	); !errors.Is(err, ErrManualCompactionTooSoon) {
		t.Fatalf("fresh-session compaction error = %v, want too soon", err)
	}
	pending, err := engine.PendingWorkSnapshot()
	if err != nil {
		t.Fatalf("PendingWorkSnapshot: %v", err)
	}
	if len(pending.Items) != 0 {
		t.Fatalf("fresh-session compaction changed Pending Work: %+v", pending.Items)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.compactionCalls) != 0 || len(client.calls) != 0 {
		t.Fatalf("provider calls after rejected compaction = compaction:%d completion:%d, want zero", len(client.compactionCalls), len(client.calls))
	}
}

func TestManualCompactionAcceptsAfterAgentStepBoundary(t *testing.T) {
	store := mustCreateFileTestSession(t)
	cfg := Config{Model: "gpt-6-sol", CompactionMode: "local"}
	first := mustNewTestEngine(t, store, &fakeClient{responses: []llm.Response{{
		Assistant: llm.Message{Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseFinal)},
		EndTurn:   textutil.Value(true),
	}}}, newTestToolRegistry(t), cfg)
	outcome, err := first.SubmitUserMessageWithOutcomeWithHooks(t.Context(), "finish silently", nil, nil)
	if err != nil || outcome.Kind != UserTurnResultSilentFinal {
		t.Fatalf("silent turn: outcome=%v err=%v", outcome.Kind, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	client := &fakeCompactionClient{
		responses: []llm.Response{{
			Assistant: llm.Message{
				Role:    llm.RoleAssistant,
				Content: textutil.Value("summary"),
			},
		}},
	}
	engine := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), client, newTestToolRegistry(t), cfg)

	scheduleManualCompactionAndWait(t, engine)
	client.mu.Lock()
	if len(client.calls) != 1 {
		client.mu.Unlock()
		t.Fatalf("provider completion calls = %d, want one", len(client.calls))
	}
	client.mu.Unlock()

	if engine.compaction.ManualCompactionEligible() {
		t.Fatal("successful compaction retained manual eligibility")
	}
}

func TestManualCompactionAdmissionReturnsDuringAgentStep(t *testing.T) {
	engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol", CompactionMode: "local"})
	release := pendingWorkTestHoldStep(t, engine, ActiveKindUserTurn)
	firstID := schedulePendingManualCompaction(t, engine)
	secondID := schedulePendingManualCompaction(t, engine)
	pending := pendingWorkTestSnapshot(t, engine)
	if !pendingWorkTestContains(pending, firstID) || !pendingWorkTestContains(pending, secondID) {
		t.Fatalf("repeated manual compactions were coalesced: %+v", pending.Items)
	}
	_, err := engine.RemovePendingWork(t.Context(), firstID)
	pendingWorkTestNoError(t, err)
	release()
	waitEngineLifecycleTasks(t, engine)
	if pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), secondID) {
		t.Fatal("manual compaction remained in Pending Work after its boundary started")
	}
}

func TestManualCompactionRevalidatesMutableConditionsAtBoundary(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Engine)
	}{
		{"disabled policy", func(engine *Engine) {
			engine.contextPolicy.CompactionMode = contextpb.CompactionMode_COMPACTION_MODE_DISABLED
		}},
		{
			"active compaction",
			func(engine *Engine) {
				engine.compaction.SetActive(runtimeTestStepID("other-compaction"), compactionModeManual, 1)
			},
		},
		{"too soon", func(engine *Engine) { engine.compaction.SetManualCompactionEligible(false) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			engine := pendingWorkTestEngine(t, Config{Model: "gpt-6-sol", CompactionMode: "local"})
			engine.compaction.SetManualCompactionEligible(true)
			release := pendingWorkTestHoldMaintenance(t, engine)
			var terminal *CompactionStatus
			var events []Event
			engine.cfg.OnEvent = func(event Event) {
				events = append(events, event)
				if event.Kind == EventCompactionFailed && event.Compaction != nil {
					terminal = event.Compaction
				}
			}

			itemID := schedulePendingManualCompaction(t, engine)
			test.mutate(engine)
			release()
			waitEngineLifecycleTasks(t, engine)
			assertSingleDurableCompactionFailure(t, engine, events, compactionModeManual)
			if terminal == nil {
				t.Fatal("missing terminal compaction status")
			}
			if pendingWorkTestContains(pendingWorkTestSnapshot(t, engine), itemID) {
				t.Fatal("started manual compaction remained in Pending Work")
			}
		})
	}
}

func schedulePendingManualCompaction(t *testing.T, engine *Engine) runtimeids.QueueItemID {
	t.Helper()
	before := pendingWorkTestSnapshot(t, engine)
	err := engine.CompactContextAdmissionWithAcceptance(
		t.Context(), runtimeinput.ManualCompactionAdmission{}, nil)
	pendingWorkTestNoError(t, err)
	for _, item := range pendingWorkTestSnapshot(t, engine).Items {
		if item.Kind == runtimeinput.PendingWorkItemKindManualCompaction && !pendingWorkTestContains(before, item.ID) {
			return item.ID
		}
	}
	t.Fatal("accepted manual compaction missing from Pending Work")
	return runtimeids.QueueItemID{}
}

func TestCompactionCandidatesUseOrdinaryUserPrompts(t *testing.T) {
	tests := []struct {
		name  string
		items []llm.ResponseItem
		want  *string
	}{
		{
			name: "typed user prompt is skipped",
			items: []llm.ResponseItem{
				{Type: llm.ResponseItemTypeMessage, Role: textutil.Value(llm.RoleUser), Content: textutil.Value("ordinary prompt")},
				{Type: llm.ResponseItemTypeMessage, Role: textutil.Value(llm.RoleUser), MessageType: textutil.Value(llm.MessageTypeCompactionPreservedUserMessage), Content: textutil.Value("typed context")},
			},
			want: textutil.Value("ordinary prompt"),
		},
		{
			name: "typed prompts only",
			items: []llm.ResponseItem{
				{Type: llm.ResponseItemTypeMessage, Role: textutil.Value(llm.RoleUser), MessageType: textutil.Value(llm.MessageTypeCompactionSummary), Content: textutil.Value("typed summary")},
			},
		},
		{
			name: "blank ordinary prompt is skipped",
			items: []llm.ResponseItem{
				{Type: llm.ResponseItemTypeMessage, Role: textutil.Value(llm.RoleUser), Content: textutil.Value("  \n")},
				{Type: llm.ResponseItemTypeMessage, Role: textutil.Value(llm.RoleUser), Content: textutil.Value("ordinary prompt")},
			},
			want: textutil.Value("ordinary prompt"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			eng := mustNewExecTestEngine(t, mustCreateTestSession(t), &fakeClient{}, Config{Decision: testCompactionDecision()})
			for _, message := range llm.MessagesFromItems(test.items) {
				if err := eng.transcriptRuntimeState().AppendMessage(nil, message, nil); err != nil {
					t.Fatal(err)
				}
			}
			_, got := eng.transcriptRuntimeState().compactionCandidates()
			if (got != nil) != (test.want != nil) {
				t.Fatalf("carryover prompt presence = %t, want %t", got != nil, test.want != nil)
			}
			if got != nil && (len(got) != 1 || got[0].Text != *test.want) {
				t.Fatalf("carryover prompt = %v, want %q", got, *test.want)
			}
		})
	}
}
