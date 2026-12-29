package runtime

import (
	"context"
	"reflect"
	"testing"

	"core/server/llm"
	"core/server/tools"
	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/textutil"
)

func TestCacheWarningStepIdentitySurvivesLiveSnapshotAndReopen(t *testing.T) {
	store := mustCreateFileTestSession(t)
	var events []Event
	cfg := Config{
		Model: "gpt-6-sol", CacheWarningMode: config.CacheWarningModeVerbose,
		OnEvent: func(event Event) {
			if event.Kind == EventCacheWarning {
				events = append(events, event)
			}
		},
	}
	engine := mustNewTestEngine(t, store, &fakeClient{}, tools.NewRegistry(), cfg)
	var stepID string
	if err := withActiveTestRun(t, engine, ActiveKindUserTurn, func(ctx context.Context, activeStepID string) error {
		stepID = activeStepID
		observed, err := prepareCacheReuseDropResponse(ctx, engine, stepID)
		if err != nil {
			return err
		}
		return observed.finishAttempt(nil, nil, modelcontract.ProviderUsageEvidence{}, llm.Usage{CachedInputTokens: textutil.Value(0)})
	}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected one committed warning, got %d", len(events))
	}
	live := TranscriptCommittedRowFactsFromEvent(events[0])
	if len(live) != 1 || !textutil.EqualOptional(live[0].StepID, &stepID) {
		t.Fatalf("live warning lost its Step: %+v", live)
	}
	assertSnapshot := func(engine *Engine) {
		t.Helper()
		for _, facts := range [][]TranscriptCommittedRowFact{
			TranscriptCommittedRowFactsFromSnapshot(engine.ChatSnapshot()),
			mustNewestTranscriptFacts(t, engine),
		} {
			if !reflect.DeepEqual(live, facts) {
				t.Fatalf("warning changed across live/reopened snapshots:\nlive: %+v\nsnapshot: %+v", live, facts)
			}
		}
	}
	assertSnapshot(engine)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.OnEvent = nil
	reopened := mustNewTestEngine(t, mustOpenFileTestSession(t, store.Dir()), &fakeClient{}, tools.NewRegistry(), cfg)
	assertSnapshot(reopened)
}
