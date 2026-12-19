package runtime

import (
	"errors"
	"slices"
	"testing"

	"core/server/llm"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
)

func TestQueuedUserMessageStorePreservesTypedAgentSteer(t *testing.T) {
	sourceID := runtimeids.NewSessionID()
	steer := NewAgentSteer(runtimeids.SessionIdentity{ID: sourceID}, "report status")
	message := steer.Message()
	admission := pendingWorkSteerAdmission(1)
	item, err := enqueueTestMessage(&queuedUserMessageStore{}, QueuedUserMessage{
		ID:                    runtimeids.NewQueueItemID().String(),
		Message:               &message,
		CanonicalPresentation: "report status",
	}, queuedUserMessageAssociation{steerAdmission: &admission})
	if err != nil {
		t.Fatalf("QueueItem: %v", err)
	}
	if item.Message.Role != llm.RoleDeveloper ||
		item.Message.MessageType == nil || *item.Message.MessageType != llm.MessageTypeAgentSteer {
		t.Fatalf("queued message lost typed agent steer: %+v", item.Message)
	}
}

func TestQueuedUserMessageStoreRestoresStoppedUnstartedInputsInOrder(t *testing.T) {
	store := newQueuedUserMessageStore()
	first, second, third, fourth := plainQueuedUserInput("first"), plainQueuedUserInput("second"), plainQueuedUserInput("third"), plainQueuedUserInput("fourth")
	admission := pendingWorkSteerAdmission(1)
	stoppedRun, otherRun := &liveRunGroup{}, &liveRunGroup{}
	stoppedAssociation := queuedUserMessageAssociation{run: stoppedRun, steerAdmission: &admission}
	queueUserInputForTest(t, store, first, stoppedAssociation)
	queueUserInputForTest(t, store, second, queuedUserMessageAssociation{run: otherRun, steerAdmission: &admission})
	queueUserInputForTest(t, store, third, stoppedAssociation)
	queueUserInputForTest(t, store, fourth, stoppedAssociation)
	claim := store.ClaimSteers()
	if claim == nil || len(claim.items) != 4 {
		t.Fatalf("expected four pending Steers in claim: %+v", claim)
	}
	if drained := store.DrainStopped(stoppedRun); len(drained) != 0 {
		t.Fatalf("Stop removed claimed inputs before their disposition: %+v", drained)
	}
	if !store.ClaimStopped(claim) {
		t.Fatal("claim did not observe Stop")
	}
	technical, stopped := store.FailClaimItems(claim, map[string]struct{}{third.ID: {}, second.ID: {}})
	if len(technical) != 1 || technical[0].message.ID != second.ID || len(stopped) != 1 || stopped[0].ID != third.ID {
		t.Fatalf("technical restoration = %+v, Stop restoration = %+v", technical, stopped)
	}
	restored := store.ReleaseClaim(claim)
	if len(restored) != 2 || restored[0].ID != first.ID || restored[1].ID != fourth.ID {
		t.Fatalf("released Stop inputs = %+v, want first and fourth in acceptance order", restored)
	}
	if pending := store.Snapshot(); len(pending) != 0 {
		t.Fatalf("settled messages are still pending: %+v", pending)
	}
}

func TestQueuedUserMessageStoreRetainsShellOutcomeAcrossRelease(t *testing.T) {
	store := newQueuedUserMessageStore()
	item := QueuedUserMessage{
		ID: runtimeids.NewQueueItemID().String(), Shell: &runtimeinput.ShellCommand{Command: "pwd"},
		CanonicalPresentation: "pwd",
	}
	run := &liveRunGroup{}
	if _, err := enqueueTestMessage(store, item, queuedUserMessageAssociation{run: run, autoStart: true}); err != nil {
		t.Fatal(err)
	}
	claim := store.ClaimQueuedTurn(store.nextRunnable())
	if claim == nil {
		t.Fatal("no pending Shell action claimed")
	}
	before := store.EntrySnapshot()
	const shellOutput = "working directory"
	result := llm.Message{Role: llm.RoleUser, Content: textutil.Value(shellOutput)}
	store.SetShellOutcome(claim, 0, userShellOutcome{message: &result})
	if len(before) != 1 || before[0].shellOutcome != nil {
		t.Fatal("recording Shell output modified an earlier snapshot")
	}
	ids := map[string]struct{}{item.ID: {}}
	if drained := store.DrainStopped(run); len(drained) != 0 {
		t.Fatalf("Stop drained executed Shell: %+v", drained)
	}
	if removed := store.ReleaseClaim(claim); len(removed) != 0 {
		t.Fatalf("Stop restored executed Shell as unstarted input: %+v", removed)
	}
	claimedAgain := store.ClaimQueuedTurn(store.nextRunnable())
	if claimedAgain == nil || len(claimedAgain.items) != 1 || claimedAgain.items[0].shellOutcome == nil {
		t.Fatalf("released Shell action has no result to settle: %+v", claimedAgain)
	}
	message := claimedAgain.items[0].shellOutcome.message
	if message == nil || message.Content == nil || *message.Content != shellOutput {
		t.Fatalf("released Shell action lost its output: %+v", message)
	}
	if removed := store.ReleaseClaim(claim); len(removed) != 0 || !store.ClaimStopped(claimedAgain) {
		t.Fatal("released claim could affect a subsequent claim of the same action")
	}
	store.FinalizeClaimItems(claimedAgain, ids)
	if pending := store.Snapshot(); len(pending) != 0 {
		t.Fatalf("finalized Shell action is still pending: %+v", pending)
	}
}

func TestQueuedUserMessageStoreCanDiscardOldestQueueInputAfterClaimRelease(t *testing.T) {
	store := newQueuedUserMessageStore()
	first, steer, second := plainQueuedUserInput("first"), plainQueuedUserInput("steer"), plainQueuedUserInput("second")
	admission := pendingWorkSteerAdmission(1)
	queueUserInputForTest(t, store, first, queuedUserMessageAssociation{autoStart: true})
	queueUserInputForTest(t, store, steer, queuedUserMessageAssociation{steerAdmission: &admission})
	queueUserInputForTest(t, store, second, queuedUserMessageAssociation{autoStart: true})
	claim := store.ClaimQueuedTurn(store.nextRunnable())
	if claim == nil {
		t.Fatal("no eligible Queue or Steer items claimed")
	}
	got := make([]string, 0, len(claim.items))
	for _, item := range claim.items {
		got = append(got, item.message.ID)
	}
	if want := []string{first.ID, steer.ID}; !slices.Equal(got, want) {
		t.Fatalf("first turn claimed %v, want %v", got, want)
	}
	if _, discarded := store.DiscardItem(first.ID); discarded {
		t.Fatal("discard removed the claimed Queue item")
	}
	store.ReleaseClaim(claim)
	if _, discarded := store.DiscardItem(first.ID); !discarded {
		t.Fatal("released Queue item could not be discarded")
	}
	next := store.ClaimQueuedTurn(store.nextRunnable())
	if next == nil || len(next.items) != 2 || next.items[0].message.ID != steer.ID || next.items[1].message.ID != second.ID {
		t.Fatalf("replacement claim did not take the Steer and next eligible Queue item: %+v", next)
	}
}

func TestQueuedUserMessageStoreRejectsDuplicatePendingIdentity(t *testing.T) {
	store := &queuedUserMessageStore{}
	item := QueuedUserMessage{
		ID:                    runtimeids.NewQueueItemID().String(),
		CanonicalPresentation: "first",
		Message: &llm.Message{
			Role:    llm.RoleUser,
			Content: textutil.Value("first"),
		},
	}
	if _, err := enqueueTestMessage(store, item, queuedUserMessageAssociation{}); err != nil {
		t.Fatalf("QueueItem first: %v", err)
	}
	item.Message = &llm.Message{Role: llm.RoleUser, Content: textutil.Value("second")}
	if _, err := enqueueTestMessage(store, item, queuedUserMessageAssociation{}); !errors.Is(err, errDuplicateQueuedUserMessageID) {
		t.Fatalf("QueueItem duplicate error = %v, want duplicate identity rejection", err)
	}
}

func queueUserInputForTest(t *testing.T, store *queuedUserMessageStore, input QueuedUserInput, association queuedUserMessageAssociation) {
	t.Helper()
	_, err := enqueueTestMessage(store, QueuedUserMessage{
		ID:                    input.ID,
		Message:               &llm.Message{Role: llm.RoleUser, Content: textutil.Value(input.ExecutionText)},
		CanonicalPresentation: input.CanonicalPresentation,
	}, association)
	if err != nil {
		t.Fatal(err)
	}
}

func enqueueTestMessage(store *queuedUserMessageStore, item QueuedUserMessage, association queuedUserMessageAssociation) (QueuedUserMessage, error) {
	if err := store.validateAdmission(item); err != nil {
		return QueuedUserMessage{}, err
	}
	store.enqueue(item, association)
	return item, nil
}

func TestQueuedUserMessageFlushGroupsKeepAgentSteersSeparate(t *testing.T) {
	human := llm.Message{Role: llm.RoleUser, Content: textutil.Value("human")}
	first := NewAgentSteer(runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}, "first")
	second := NewAgentSteer(runtimeids.SessionIdentity{ID: runtimeids.NewSessionID()}, "second")
	firstMessage := first.Message()
	secondMessage := second.Message()
	pending := []queuedUserMessage{
		{message: QueuedUserMessage{ID: "h1", Message: &human, CanonicalPresentation: "human"}},
		{message: QueuedUserMessage{ID: "a1", Message: &firstMessage, CanonicalPresentation: "first"}},
		{message: QueuedUserMessage{ID: "a2", Message: &secondMessage, CanonicalPresentation: "second"}},
		{message: QueuedUserMessage{ID: "h2", Message: &human, CanonicalPresentation: "human"}},
	}
	groups := queuedUserMessageFlushGroups(pending)
	if len(groups) != 4 {
		t.Fatalf("flush groups = %d, want 4", len(groups))
	}
	if groups[0].message.Role != llm.RoleUser || groups[1].message.Role != llm.RoleDeveloper || groups[2].message.Role != llm.RoleDeveloper || groups[3].message.Role != llm.RoleUser {
		t.Fatalf("flush group roles = %q, %q, %q, %q", groups[0].message.Role, groups[1].message.Role, groups[2].message.Role, groups[3].message.Role)
	}
}
