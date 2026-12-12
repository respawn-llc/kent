package runtime

import (
	"testing"

	"core/server/sessionstore"
)

func TestResultGroupFlushConsumesWorkflowPostCompletionBoundaryOnlyAfterCommit(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	prepareSimpleResultGroupCall(t, engine, activeStepID, "first")
	prepareSimpleResultGroupCall(t, engine, activeStepID, "second")
	mode := session.CompactionModeWorkflowPostCompletion
	if err := engine.compactionRuntimeState().SetHistoryReplacementMode(&mode); err != nil {
		t.Fatalf("set workflow post-completion boundary: %v", err)
	}
	collector := testResultGroupCollector(t, "first", "second")
	var secondOutcome *resultGroupReportOutcome
	if err := engine.steer(activeStepID, steerResultGroupReportIntent(collector, "second", testResultGroupUnit("second"), &secondOutcome),
		steerResultGroupFlushIntent(collector),
	); err != nil {
		t.Fatalf("flush blocked later result: %v", err)
	}
	if !engine.compactionRuntimeState().WorkflowPostCompletionBoundary() {
		t.Fatal("non-committing Result Group flush consumed the boundary")
	}
	var firstOutcome *resultGroupReportOutcome
	if err := engine.steer(activeStepID, steerResultGroupReportIntent(collector, "first", testResultGroupUnit("first"), &firstOutcome),
		steerResultGroupFlushIntent(collector),
	); err != nil {
		t.Fatalf("flush committed Result Group: %v", err)
	}
	if engine.compactionRuntimeState().WorkflowPostCompletionBoundary() {
		t.Fatal("committed Result Group flush preserved the boundary")
	}
}

func TestMissingToolOutputRepairConsumesWorkflowPostCompletionBoundaryOnlyAfterRepair(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	_, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	mode := session.CompactionModeWorkflowPostCompletion
	if err := engine.compactionRuntimeState().SetHistoryReplacementMode(&mode); err != nil {
		t.Fatalf("set workflow post-completion boundary: %v", err)
	}
	stepID := runtimeTestStepID("missing-output-workflow-boundary")
	if repaired, err := engine.repairMissingToolOutputsByAppending(&stepID, missingToolOutputRepairFreshResource); err != nil || repaired != 0 {
		t.Fatalf("no-op missing-output repair = count:%d error:%v", repaired, err)
	}
	if !engine.compactionRuntimeState().WorkflowPostCompletionBoundary() {
		t.Fatal("no-op missing-output repair consumed the boundary")
	}
	prepareSimpleResultGroupCall(t, engine, stepID, "missing")
	if err := engine.compactionRuntimeState().SetHistoryReplacementMode(&mode); err != nil {
		t.Fatalf("reset workflow post-completion boundary: %v", err)
	}
	if repaired, err := engine.repairMissingToolOutputsByAppending(&stepID, missingToolOutputRepairFreshResource); err != nil || repaired != 1 {
		t.Fatalf("committed missing-output repair = count:%d error:%v", repaired, err)
	}
	if engine.compactionRuntimeState().WorkflowPostCompletionBoundary() {
		t.Fatal("committed missing-output repair preserved the boundary")
	}
}
