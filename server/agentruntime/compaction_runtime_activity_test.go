package runtime

import (
	"context"
	"core/server/agentruntime/internal/steering"
	"testing"
)

func TestActiveStepSnapshotProjectsAuthoritativeCompactionActivity(t *testing.T) {
	events := make([]Event, 0, 4)
	engine := mustNewTestEngine(t, mustCreateTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{
		OnEvent: func(event Event) {
			events = append(events, event)
		},
	})

	err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(_ context.Context, stepID string) error {
		baseline := engine.ActiveStepSnapshot()
		if baseline == nil || baseline.ActiveKind != ActiveKindUserTurn {
			t.Fatalf("baseline activity = %+v, want active user turn", baseline)
		}
		if err := engine.steer(stepID, steering.CompactionActivity[*outputReducer](compactionModeAuto, 1)); err != nil {
			return err
		}
		if active := engine.ActiveStepSnapshot(); active == nil || active.StepID != stepID || active.ActiveKind != ActiveKindCompaction {
			t.Fatalf("compaction activity = %+v", active)
		}
		if err := engine.steer(
			stepID,
			steering.CompactionFinishedWithBackgroundNotices[*outputReducer](stepID, nil),
		); err != nil {
			return err
		}
		if restored := engine.ActiveStepSnapshot(); restored == nil || restored.ActiveKind != ActiveKindUserTurn {
			t.Fatalf("activity after clearing compaction = %+v", restored)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("run active user turn: %v", err)
	}

	activityEvents := 0
	for _, event := range events {
		if event.Kind == EventRuntimeActivityChanged {
			activityEvents++
		}
	}
	if activityEvents != 2 {
		t.Fatalf("runtime activity events = %d, want start and clear for compaction", activityEvents)
	}
}
