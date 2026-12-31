package workflowview

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"core/server/metadata/sqlitegen"
	"core/server/runtimeactivity"
	"core/server/workflow"
	"core/server/workflowstore"
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"

	"core/shared/sessioncontract"
	"google.golang.org/protobuf/proto"
)

type taskSessionActivitySource struct {
	snapshots []runtimeactivity.ActiveSessionSnapshot
	calls     *int
}

func TestTaskSessionsAfterWorkflowMigrationAndSourceDeletion(t *testing.T) {
	fixture := newCurrentNodeViewFixture(t, false)
	started := fixture.startTask(t, "Retained migrated Session")
	sessionID := fixture.bindCurrentNodeSession(t, started)
	readModel := newTaskSessionsForTest(t, fixture, taskSessionActivitySource{})
	before := listTaskSessionsForTest(t, readModel, started.task.ID.String(), 0, 10)
	if len(before.Items) != 1 || before.Items[0].NodeName == nil {
		t.Fatalf("source Session projection=%+v", before.Items)
	}
	moveToTerminal := func(workflowID runtimeids.WorkflowID) {
		t.Helper()
		definition, _, err := fixture.store.GetDefinition(fixture.ctx, workflowID)
		if err != nil {
			t.Fatal(err)
		}
		var terminal workflow.Node
		for _, node := range definition.Nodes {
			if node.Kind() == workflow.NodeKindTerminal {
				terminal = node
				break
			}
		}
		if terminal == nil {
			t.Fatal("fixture has no terminal")
		}
		prepared, err := fixture.store.PrepareManualMove(fixture.ctx, workflowstore.ManualMoveRequest{
			TaskID: started.task.ID, TargetNodeID: workflow.NodeIDOf(terminal),
		})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := fixture.store.PlanManualMove(fixture.ctx, prepared, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.store.CommitManualMove(fixture.ctx, plan, nil); err != nil {
			t.Fatal(err)
		}
	}
	moveToTerminal(fixture.workflowID)
	destination := currentNodeViewWorkflow(t, fixture.store, false)
	if _, err := fixture.store.LinkWorkflowWithDefaultPolicy(fixture.ctx, fixture.binding.ProjectID, destination, workflowstore.WorkflowLinkDefaultAlways); err != nil {
		t.Fatal(err)
	}
	moveToTerminal(destination)
	migrated := listTaskSessionsForTest(t, readModel, started.task.ID.String(), 0, 10)
	if len(migrated.Items) != 1 || !proto.Equal(before.Items[0], migrated.Items[0]) {
		t.Fatalf("migration changed historical Session projection: %+v", migrated.Items)
	}
	impact, err := fixture.store.PreviewWorkflowDelete(fixture.ctx, fixture.workflowID)
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := fixture.store.DeleteWorkflow(fixture.ctx, workflowstore.WorkflowDeleteRequest{
		WorkflowID: fixture.workflowID, Confirmed: true, ExpectedVersion: impact.Version,
		ExpectedProjectCount: impact.ProjectCount, ExpectedLinkCount: impact.LinkCount, ExpectedTaskCount: impact.TaskCount,
	})
	if err != nil || !deleted.Deleted {
		t.Fatalf("deleted=%+v err=%v", deleted, err)
	}
	after := listTaskSessionsForTest(t, readModel, started.task.ID.String(), 0, 10)
	if len(after.Items) != 1 || after.Items[0].SessionId != sessionID.String() {
		t.Fatalf("retained Session=%+v", after.Items)
	}
	// Deleted graph nodes have no display label. The Session keeps its identity
	// and metadata; migration must not attribute old work to a destination node.
	expected := proto.Clone(before.Items[0]).(*taskpb.SessionItem)
	expected.NodeName = nil
	if !proto.Equal(expected, after.Items[0]) {
		t.Fatalf("deleted source projection=%+v", after.Items[0])
	}
	if _, err := fixture.metadata.ResolvePersistedSession(fixture.ctx, sessionID.String()); err != nil {
		t.Fatal(err)
	}
}

func (s taskSessionActivitySource) ActiveRuntimeActivitySnapshots(context.Context) ([]runtimeactivity.ActiveSessionSnapshot, error) {
	if s.calls != nil {
		(*s.calls)++
	}
	return append([]runtimeactivity.ActiveSessionSnapshot(nil), s.snapshots...), nil
}

func TestTaskSessionsProjectsActiveParallelOrdinaryAndIdleMetadata(t *testing.T) {
	fixture := newCurrentNodeViewFixture(t, false)
	started := fixture.startTask(t, "Task Session projection")
	namedIdleID := fixture.bindCurrentNodeSession(t, started)
	record, err := fixture.metadata.ResolvePersistedSession(fixture.ctx, namedIdleID.String())
	if err != nil {
		t.Fatal(err)
	}
	namedRole := "reviewer"
	if _, err := fixture.metadata.DB().ExecContext(fixture.ctx, `UPDATE sessions SET continuation_json = ? WHERE id = ?`, `{"agent_role":"reviewer"}`, namedIdleID.String()); err != nil {
		t.Fatalf("persist named role: %v", err)
	}
	runningID := associateTaskSessionForViewTest(t, fixture, started, "running")
	questionID := associateTaskSessionForViewTest(t, fixture, started, "question")
	ordinaryID := associateTaskSessionForViewTest(t, fixture, started, "")
	registeredIdleID := insertRetainedTaskSessionForViewTest(t, fixture, started, 2_000)
	missingNodeID := insertRetainedTaskSessionForViewTest(t, fixture, started, 1_000)
	if _, err := fixture.metadata.DB().ExecContext(
		fixture.ctx,
		`DELETE FROM session_workflow_node_associations WHERE session_id = ?`,
		missingNodeID.String(),
	); err != nil {
		t.Fatalf("delete Session Node association: %v", err)
	}
	fixture.setSessionCreatedAt(t, namedIdleID, 3_000)
	fixture.setSessionCreatedAt(t, runningID, 4_000)
	fixture.setSessionCreatedAt(t, questionID, 6_000)
	fixture.setSessionCreatedAt(t, ordinaryID, 5_000)

	readModel := newTaskSessionsForTest(t, fixture, taskSessionActivitySource{
		snapshots: []runtimeactivity.ActiveSessionSnapshot{
			taskSessionSnapshot(t, questionID, runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT),
			taskSessionSnapshot(t, registeredIdleID, runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE),
			taskSessionSnapshot(t, runningID, runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING),
			taskSessionSnapshot(t, ordinaryID, runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING),
		},
	})
	response := listTaskSessionsForTest(t, readModel, started.task.ID.String(), 0, 10)
	if len(response.Items) != 6 {
		t.Fatalf("items = %+v, want six retained Sessions", response.Items)
	}
	want := []struct {
		id     runtimeids.SessionID
		status taskpb.SessionStatus
	}{
		{id: ordinaryID, status: taskpb.SessionStatus_SESSION_STATUS_RUNNING},
		{id: runningID, status: taskpb.SessionStatus_SESSION_STATUS_RUNNING},
		{id: questionID, status: taskpb.SessionStatus_SESSION_STATUS_QUESTION},
		{id: namedIdleID, status: taskpb.SessionStatus_SESSION_STATUS_IDLE},
		{id: registeredIdleID, status: taskpb.SessionStatus_SESSION_STATUS_IDLE},
		{id: missingNodeID, status: taskpb.SessionStatus_SESSION_STATUS_IDLE},
	}
	for index, expected := range want {
		item := response.Items[index]
		if item.SessionId != expected.id.String() || item.Status != expected.status {
			t.Fatalf("item %d = %+v, want Session %s status %s", index, item, expected.id, expected.status)
		}
	}
	namedIdle := response.Items[3]
	if record.ShortID == nil || namedIdle.ShortId == nil || *namedIdle.ShortId != record.ShortID.Int64() {
		t.Fatalf("Session identity projection = %v, want %v", namedIdle.ShortId, record.ShortID)
	}
	if namedIdle.SessionName == nil || *namedIdle.SessionName != "Current Node session" ||
		namedIdle.NodeName == nil || *namedIdle.NodeName != "Agent" ||
		namedIdle.AgentRole != namedRole {
		t.Fatalf("named Idle metadata = %+v", namedIdle)
	}
	if response.Items[4].AgentRole != workflow.DefaultAgentRole || response.Items[5].NodeName != nil {
		t.Fatalf("fallback metadata = %+v, %+v", response.Items[4], response.Items[5])
	}
}

func TestTaskSessionsPaginatesActiveThenLargeIdleHistoryBoundedly(t *testing.T) {
	fixture := newCurrentNodeViewFixture(t, false)
	started := fixture.startTask(t, "Paginated Task Sessions")
	fixture.setSessionCreatedAt(t, fixture.bindCurrentNodeSession(t, started), 500)
	runningID := insertRetainedTaskSessionForViewTest(t, fixture, started, 2_000)
	questionID := insertRetainedTaskSessionForViewTest(t, fixture, started, 3_000)
	idleIDs := make([]runtimeids.SessionID, 0, 105)
	for index := range 105 {
		idleIDs = append(idleIDs, insertRetainedTaskSessionForViewTest(t, fixture, started, int64(1_000+index)))
	}
	activityCalls := 0
	readModel := newTaskSessionsForTest(t, fixture, taskSessionActivitySource{
		calls: &activityCalls,
		snapshots: []runtimeactivity.ActiveSessionSnapshot{
			taskSessionSnapshot(t, questionID, runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT),
			taskSessionSnapshot(t, runningID, runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING),
		},
	})

	tests := []struct {
		name      string
		offset    int
		limit     int
		wantFirst runtimeids.SessionID
		wantCount int
		wantNext  *int
	}{
		{name: "active page", offset: 0, limit: 1, wantFirst: runningID, wantCount: 1, wantNext: intPointer(1)},
		{name: "active offset", offset: 1, limit: 1, wantFirst: questionID, wantCount: 1, wantNext: intPointer(2)},
		{name: "spill into Idle", offset: 2, limit: 3, wantFirst: idleIDs[104], wantCount: 3, wantNext: intPointer(5)},
		{name: "past one hundred", offset: 100, limit: 5, wantFirst: idleIDs[6], wantCount: 5, wantNext: intPointer(105)},
		{name: "beyond end", offset: 117, limit: 5},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := listTaskSessionsForTest(t, readModel, started.task.ID.String(), test.offset, test.limit)
			if len(response.Items) != test.wantCount {
				t.Fatalf("items = %+v, want %d", response.Items, test.wantCount)
			}
			if test.wantCount > 0 && response.Items[0].SessionId != test.wantFirst.String() {
				t.Fatalf("first item = %s, want %s", response.Items[0].SessionId, test.wantFirst)
			}
			if !equalOptionalInt(response.NextOffset, test.wantNext) {
				t.Fatalf("next offset = %v, want %v", response.NextOffset, test.wantNext)
			}
		})
	}
	if activityCalls != len(tests) {
		t.Fatalf("active snapshot calls = %d, want one per request independent of %d Idle Sessions", activityCalls, len(idleIDs))
	}
}

func newTaskSessionsForTest(
	t *testing.T,
	fixture currentNodeViewFixture,
	activities taskSessionActivitySource,
) *TaskSessions {
	t.Helper()
	readModel, err := NewTaskSessions(fixture.metadata, activities)
	if err != nil {
		t.Fatalf("NewTaskSessions: %v", err)
	}
	return readModel
}

func listTaskSessionsForTest(
	t *testing.T,
	readModel *TaskSessions,
	taskID string,
	offset int,
	limit int,
) *taskpb.SessionListSuccess {
	t.Helper()
	response, err := readModel.List(t.Context(), &taskpb.TaskOffsetPageRequest{
		TaskId: taskID,
		Offset: proto.Int32(int32(offset)),
		Limit:  proto.Int32(int32(limit)),
	})
	if err != nil {
		t.Fatalf("List Task Sessions: %v", err)
	}
	if len(response.Items) > limit {
		t.Fatalf("page contains %d items, limit %d", len(response.Items), limit)
	}
	return response
}

func insertRetainedTaskSessionForViewTest(
	t *testing.T,
	fixture currentNodeViewFixture,
	started startedCurrentNodeViewTask,
	createdAtUnixMs int64,
) runtimeids.SessionID {
	t.Helper()
	sessionID := runtimeids.NewSessionID()
	if err := fixture.metadata.Queries().UpsertSession(fixture.ctx, sqlitegen.UpsertSessionParams{
		ID:               sessionID.String(),
		ProjectID:        fixture.binding.ProjectID,
		WorkspaceID:      sql.NullString{String: fixture.binding.WorkspaceID, Valid: true},
		ArtifactRelpath:  "missing/" + sessionID.String(),
		Name:             sql.NullString{String: "Session " + sessionID.String(), Valid: true},
		Category:         sql.NullString{String: string(sessioncontract.SessionCategoryMain), Valid: true},
		CreatedAtUnixMs:  createdAtUnixMs,
		UpdatedAtUnixMs:  createdAtUnixMs,
		CwdRelpath:       ".",
		ContinuationJson: "{}",
		LockedJson:       "{}",
		UsageStateJson:   "{}",
		MetadataJson:     "{}",
	}); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	associateHistoricalTaskSessionForViewTest(t, fixture, started.currentNode, sessionID, createdAtUnixMs)
	return sessionID
}

func associateTaskSessionForViewTest(
	t *testing.T,
	fixture currentNodeViewFixture,
	started startedCurrentNodeViewTask,
	branch string,
) runtimeids.SessionID {
	t.Helper()
	sessionID := fixture.newCurrentNodeViewSession(t)
	reference := started.currentNode
	if branch != "" {
		branchKey := workflow.TransitionBranchKey(branch)
		var err error
		reference, err = workflow.NewCurrentNodeReference(started.task.ID, started.currentNode.NodeID, &branchKey)
		if err != nil {
			t.Fatalf("NewCurrentNodeReference: %v", err)
		}
	}
	associateHistoricalTaskSessionForViewTest(t, fixture, reference, sessionID, time.Now().UnixMilli())
	return sessionID
}
func associateHistoricalTaskSessionForViewTest(t *testing.T, fixture currentNodeViewFixture, reference workflow.CurrentNodeReference, sessionID runtimeids.SessionID, associatedAt int64) {
	t.Helper()
	if _, err := fixture.store.AssociateTaskSession(fixture.ctx, workflowstore.TaskSessionAssociationRequest{
		SessionID:    sessionID,
		CurrentNode:  reference,
		AssociatedAt: time.UnixMilli(associatedAt).UTC(),
	}); err != nil {
		t.Fatalf("associate historical Task Session: %v", err)
	}
}
func taskSessionSnapshot(
	t *testing.T,
	sessionID runtimeids.SessionID,
	state runtimepb.ActivityState,
) runtimeactivity.ActiveSessionSnapshot {
	t.Helper()
	return runtimeactivity.ActiveSessionSnapshot{
		SessionID: sessionID.String(),
		Activity:  taskSessionRuntimeActivity(t, state),
	}
}

func taskSessionRuntimeActivity(t *testing.T, state runtimepb.ActivityState) *runtimepb.Activity {
	t.Helper()
	if !protoapi.RuntimeActivityActiveForControl(&runtimepb.Activity{State: state}) {
		return &runtimepb.Activity{
			State:          state,
			Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
			QueueAccepting: state == runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
		}
	}
	stepID, err := runtimeids.ParseStepID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatalf("ParseStepID: %v", err)
	}
	return &runtimepb.Activity{
		State:    state,
		Reviewer: runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		ActiveStep: &runtimepb.ActiveStep{
			StepId: stepID.String(), ActiveKind: runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_WORKFLOW_TURN,
		},
		QueueAccepting: true,
	}
}

func equalOptionalInt(left *int32, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return int(*left) == *right
}
