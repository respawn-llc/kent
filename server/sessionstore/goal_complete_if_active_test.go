package session

import "testing"

func TestCompleteGoalIfActiveRespectsGuard(t *testing.T) {
	store := newSessionTestStore(t)
	active, _, err := store.SetGoal("ship the rework", GoalActorUser)
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}

	if _, _, err := store.SetGoalStatus(GoalStatusPaused); err != nil {
		t.Fatalf("pause: %v", err)
	}
	goal, receipt, err := store.CompleteGoalIfActive(active.ID)
	if err != nil || receipt.Committed {
		t.Fatalf("paused guard: goal=%+v receipt.Committed=%v err=%v, want no transition", goal, receipt.Committed, err)
	}
	if store.Meta().Goal.Status != GoalStatusPaused {
		t.Fatalf("paused goal mutated to %q", store.Meta().Goal.Status)
	}

	if _, _, err := store.SetGoalStatus(GoalStatusActive); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, receipt, err := store.CompleteGoalIfActive("some-other-id"); err != nil || receipt.Committed {
		t.Fatalf("id guard: receipt.Committed=%v err=%v, want no transition for mismatched id", receipt.Committed, err)
	}
	if store.Meta().Goal.Status != GoalStatusActive {
		t.Fatalf("active goal mutated to %q after id-mismatch", store.Meta().Goal.Status)
	}

	completed, receipt, err := store.CompleteGoalIfActive(active.ID)
	if err != nil || !receipt.Committed {
		t.Fatalf("active match: receipt.Committed=%v err=%v, want transition", receipt.Committed, err)
	}
	if completed.Status != GoalStatusComplete || store.Meta().Goal.Status != GoalStatusComplete {
		t.Fatalf("goal not completed: %+v", store.Meta().Goal)
	}

	if _, receipt, err := store.CompleteGoalIfActive(active.ID); err != nil || receipt.Committed {
		t.Fatalf("already complete: receipt.Committed=%v err=%v, want no second transition", receipt.Committed, err)
	}
}
