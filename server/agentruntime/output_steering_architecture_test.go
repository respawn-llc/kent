package runtime

import (
	"errors"
	"testing"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/textutil"
)

func TestContextCommitsBeforeFailedToolReportWithoutAcknowledgingBatch(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	step, release := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer release()
	collector := testResultGroupCollector(t, "call")
	message := llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeSkills), Content: textutil.Value("skills")}
	before := engine.CommittedTranscriptEntryCount()
	cause := errors.New("result unavailable")
	receipt, err := engine.steerWithCommitReceipt(step, steering.ResultGroupOperationalFailure[*outputReducer](collector, cause),
		steering.GoalNoticeAndStatus[*outputReducer](GoalNoticeClear, GoalStatusUpdate{Cleared: true}),
		steering.MetaContext[*outputReducer](contextPayload(message)), steering.ReviewerError[*outputReducer]("unreachable", nil),
	)
	if !errors.Is(err, cause) || receipt.Committed {
		t.Fatalf("failed batch receipt=%+v err=%v", receipt, err)
	}
	if count := engine.CommittedTranscriptEntryCount(); count != before+2 {
		t.Fatalf("committed %d entries, want the goal notice and meta context", count-before)
	}
}

func TestSkillWarningAloneDoesNotAcknowledgeContext(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	before := engine.CommittedTranscriptEntryCount()
	receipt, err := engine.steerSessionMetaContextBuildResult(metaContextBuildResult{SkillWarnings: []string{"invalid skill"}})
	if err != nil || receipt.Committed || engine.CommittedTranscriptEntryCount() != before+1 {
		t.Fatalf("warning only: receipt=%+v err=%v appended=%d", receipt, err, engine.CommittedTranscriptEntryCount()-before)
	}
}

func TestRejectedMetaContextStopsBatchBeforeSkillWarning(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	step, release := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer release()
	result := metaContextBuildResult{
		Skills:        []llm.Message{{Role: llm.RoleDeveloper}},
		SkillWarnings: []string{"invalid skill"},
	}
	before := engine.CommittedTranscriptEntryCount()
	receipt, err := engine.steerMetaContextBuildResult(step, result)
	if err == nil || receipt.Committed || engine.CommittedTranscriptEntryCount() != before {
		t.Fatalf("rejected context: receipt=%+v err=%v appended=%d", receipt, err, engine.CommittedTranscriptEntryCount()-before)
	}
}

func TestCommittedMetaContextAcknowledgedWhenSkillWarningFails(t *testing.T) {
	store := mustCreateFileTestSession(t)
	var blocker *testEventLogAppendBlocker
	engine := mustNewTestEngine(t, store, &fakeClient{}, newTestToolRegistry(t), Config{
		Model: "gpt-6-sol",
		OnEvent: func(event Event) {
			if event.Kind == EventConversationUpdated && event.Message.MessageType != nil && *event.Message.MessageType == llm.MessageTypeSkills {
				blocker = mustBlockTestEventLogAppends(t, store)
			}
		},
	})
	step, release := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer release()
	result := metaContextBuildResult{
		Skills:        []llm.Message{{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeSkills), Content: textutil.Value("skills")}},
		SkillWarnings: []string{"invalid skill"},
	}
	before := engine.CommittedTranscriptEntryCount()
	receipt, err := engine.steerMetaContextBuildResult(step, result)
	if blocker == nil {
		t.Fatal("missing committed skills event")
	}
	if restoreErr := blocker.Restore(); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err == nil || !receipt.Committed || engine.CommittedTranscriptEntryCount() != before+1 {
		t.Fatalf("warning failure: receipt=%+v err=%v appended=%d", receipt, err, engine.CommittedTranscriptEntryCount()-before)
	}
}

func TestResultGroupFlushConsumesWorkflowPostCompletionBoundaryOnlyAfterCommit(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	activeStepID, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	prepareSimpleResultGroupCall(t, engine, activeStepID, "first")
	prepareSimpleResultGroupCall(t, engine, activeStepID, "second")
	mode := session.CompactionModeWorkflowPostCompletion
	if err := engine.compaction.SetHistoryReplacementMode(mode); err != nil {
		t.Fatalf("set workflow post-completion boundary: %v", err)
	}
	collector := testResultGroupCollector(t, "first", "second")
	var secondOutcome *resultGroupReportOutcome
	if err := engine.steer(activeStepID, steerResultGroupReportIntent(collector, "second", testResultGroupUnit("second"), &secondOutcome), steering.ResultGroupFlush[*outputReducer](collector)); err != nil {
		t.Fatalf("flush blocked later result: %v", err)
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("non-committing Result Group flush consumed the boundary")
	}
	var firstOutcome *resultGroupReportOutcome
	if err := engine.steer(activeStepID, steerResultGroupReportIntent(collector, "first", testResultGroupUnit("first"), &firstOutcome), steering.ResultGroupFlush[*outputReducer](collector)); err != nil {
		t.Fatalf("flush committed Result Group: %v", err)
	}
	if engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("committed Result Group flush preserved the boundary")
	}
}

func TestMissingToolOutputRepairConsumesWorkflowPostCompletionBoundaryOnlyAfterRepair(t *testing.T) {
	engine := mustNewTestEngine(t, mustCreateFileTestSession(t), &fakeClient{}, newTestToolRegistry(t), Config{Model: "gpt-6-sol"})
	_, restoreStep := holdActiveTestRun(t, engine, ActiveKindUserTurn)
	defer restoreStep()
	mode := session.CompactionModeWorkflowPostCompletion
	if err := engine.compaction.SetHistoryReplacementMode(mode); err != nil {
		t.Fatalf("set workflow post-completion boundary: %v", err)
	}
	stepID := runtimeTestStepID("missing-output-workflow-boundary")
	if repaired, err := engine.repairMissingToolOutputsByAppending(&stepID, missingToolOutputRepairFreshResource); err != nil || repaired != 0 {
		t.Fatalf("no-op missing-output repair = count:%d error:%v", repaired, err)
	}
	if !engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("no-op missing-output repair consumed the boundary")
	}
	prepareSimpleResultGroupCall(t, engine, stepID, "missing")
	if err := engine.compaction.SetHistoryReplacementMode(mode); err != nil {
		t.Fatalf("reset workflow post-completion boundary: %v", err)
	}
	if repaired, err := engine.repairMissingToolOutputsByAppending(&stepID, missingToolOutputRepairFreshResource); err != nil || repaired != 1 {
		t.Fatalf("committed missing-output repair = count:%d error:%v", repaired, err)
	}
	if engine.compaction.WorkflowPostCompletionBoundary() {
		t.Fatal("committed missing-output repair preserved the boundary")
	}
}
