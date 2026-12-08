package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"core/shared/client"
	"core/shared/config"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"

	"google.golang.org/protobuf/proto"
)

type projectDeleteTestOperations struct {
	listResponse   *taskpb.ListSuccess
	listErr        error
	deleteResponse *projectpb.DeleteProjectSuccess
	deleteErr      error
	listRequests   []*taskpb.ListRequest
	deleteRequests []*projectpb.DeleteProjectRequest
}

func (r *projectDeleteTestOperations) ListWorkflowTasks(_ context.Context, req *taskpb.ListRequest) (*taskpb.ListSuccess, error) {
	r.listRequests = append(r.listRequests, req)
	return r.listResponse, r.listErr
}

func (r *projectDeleteTestOperations) DeleteProject(_ context.Context, req *projectpb.DeleteProjectRequest) (*projectpb.DeleteProjectSuccess, error) {
	r.deleteRequests = append(r.deleteRequests, req)
	return r.deleteResponse, r.deleteErr
}

func TestProjectDeleteWithoutConfirmPreflightsAndReturnsJSONError(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listResponse: &taskpb.ListSuccess{
			Scope: &taskpb.ListScope{ProjectId: projectID},
			Tasks: []*taskpb.ListItem{},
		},
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", false, false)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if exitCode := writeProjectDeleteOutcome(&stdout, &stderr, outcome, true); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1; stderr=%q", exitCode, stderr.String())
	}
	if len(remote.listRequests) != 1 {
		t.Fatalf("list requests = %d, want 1", len(remote.listRequests))
	}
	if len(remote.deleteRequests) != 0 {
		t.Fatalf("delete requests = %d, want 0", len(remote.deleteRequests))
	}
	var envelope struct {
		Status string `json:"status"`
		Error  struct {
			Code      string `json:"code"`
			ProjectID string `json:"project_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode output: %v; output=%q", err, stdout.String())
	}
	if envelope.Status != "error" ||
		envelope.Error.Code != "confirmation_required" ||
		envelope.Error.ProjectID != projectID {
		t.Fatalf("envelope = %+v, want confirmation error for %q", envelope, projectID)
	}
}

func TestProjectDeleteHelpDispatchesExplicitly(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if exitCode := projectSubcommand([]string{"delete", "--help"}, &stdout, &stderr); exitCode != 0 {
		t.Fatalf("exit code = %d; stderr=%q", exitCode, stderr.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("help output is empty")
	}
}

func TestProjectDeleteOutcomeRejectsAmbiguousSuccessState(t *testing.T) {
	tests := []projectDeleteOutcome{
		{},
		{
			Result: &projectDeleteResult{ProjectID: "project-123", key: "APP"},
			Error:  &projectDeleteError{Code: "request_failed", Message: "failed", ProjectID: proto.String("project-123")},
		},
	}
	for index, outcome := range tests {
		t.Run(fmt.Sprintf("case-%d", index), func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			if exitCode := writeProjectDeleteOutcome(&stdout, &stderr, outcome, false); exitCode != 1 {
				t.Fatalf("exit code = %d, want 1", exitCode)
			}
			if stdout.Len() != 0 || stderr.Len() == 0 {
				t.Fatalf("streams = stdout %q stderr %q, want diagnostic-only failure", stdout.String(), stderr.String())
			}
		})
	}
}

func TestProjectDeleteAgentWithBacklogIsDeniedBeforeConfirmation(t *testing.T) {
	const projectID, projectKey = "project-123", "APP"
	remote := &projectDeleteTestOperations{
		listResponse: projectDeleteTaskListResponse(projectID, &taskpb.TaskStatus{
			Kind:        taskpb.TaskStatusKind_TASK_STATUS_KIND_BACKLOG,
			NativeState: taskpb.TaskNativeState_TASK_NATIVE_STATE_ACTIVE,
		}),
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, projectKey, false, true)

	assertProjectDeleteFailure(t, outcome, "human_only_unfinished_work", projectID)
	if !slices.Contains(strings.Fields(outcome.Error.Message), projectKey) {
		t.Fatalf("denial did not name the Project key inline: %q", outcome.Error.Message)
	}
	if len(remote.deleteRequests) != 0 {
		t.Fatalf("delete requests = %d, want 0", len(remote.deleteRequests))
	}
	assertProjectDeletePreflightRequest(t, remote.listRequests)
}

func TestProjectDeleteHumanWithBacklogContinuesToConfirmation(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listResponse: projectDeleteTaskListResponse(projectID, &taskpb.TaskStatus{
			Kind:        taskpb.TaskStatusKind_TASK_STATUS_KIND_BACKLOG,
			NativeState: taskpb.TaskNativeState_TASK_NATIVE_STATE_ACTIVE,
		}),
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", false, false)

	assertProjectDeleteFailure(t, outcome, "confirmation_required", projectID)
	if len(remote.deleteRequests) != 0 {
		t.Fatalf("delete requests = %d, want 0", len(remote.deleteRequests))
	}
}

func TestProjectDeleteAgentWithoutUnfinishedWorkContinuesToConfirmation(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listResponse: projectDeleteTaskListResponse(projectID),
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", false, true)

	assertProjectDeleteFailure(t, outcome, "confirmation_required", projectID)
}

func TestProjectDeleteTreatsCorrectlyScopedNoLinkedWorkflowsAsEmpty(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listErr: &client.TaskListError{Failure: &taskpb.ListError{
			Code: "scope_error", Detail: &taskpb.ListError_ScopeError{ScopeError: &taskpb.ListScopeErrorDetails{
				Reason: taskpb.ListScopeErrorReason_LIST_SCOPE_ERROR_REASON_NO_LINKED_WORKFLOWS, ProjectId: projectID,
			}},
		}},
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", false, true)

	assertProjectDeleteFailure(t, outcome, "confirmation_required", projectID)
}

func TestProjectDeleteRejectsInvalidPreflightScopesAndStatuses(t *testing.T) {
	const projectID = "project-123"
	tests := []struct {
		name     string
		response *taskpb.ListSuccess
		err      error
	}{
		{
			name: "mismatched project",
			response: &taskpb.ListSuccess{
				Scope: &taskpb.ListScope{ProjectId: "other-project"},
			},
		},
		{
			name: "workflow scope",
			response: &taskpb.ListSuccess{
				Scope: &taskpb.ListScope{
					ProjectId:  projectID,
					WorkflowId: workflowIDPointer(t),
				},
			},
		},
		{
			name: "terminal task",
			response: projectDeleteTaskListResponse(projectID, &taskpb.TaskStatus{
				Kind:        taskpb.TaskStatusKind_TASK_STATUS_KIND_DONE,
				NativeState: taskpb.TaskNativeState_TASK_NATIVE_STATE_TERMINAL,
			}),
		},
		{
			name: "workflow scoped no links",
			err: &serverapi.WorkflowTaskListScopeError{
				Reason:     serverapi.WorkflowTaskListScopeReasonNoLinkedWorkflows,
				ProjectID:  stringPointer(projectID),
				WorkflowID: func() *runtimeids.WorkflowID { id := runtimeids.NewWorkflowID(); return &id }(),
			},
		},
		{
			name: "transport failure",
			err:  errors.New("preflight failed"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &projectDeleteTestOperations{listResponse: test.response, listErr: test.err}
			outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", true, false)
			assertProjectDeleteFailure(t, outcome, "request_failed", projectID)
			if len(remote.deleteRequests) != 0 {
				t.Fatalf("delete requests = %d, want 0", len(remote.deleteRequests))
			}
		})
	}
}

func TestProjectDeleteConfirmedSuccessCallsDeleteOnceAndProjectsJSON(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listResponse: projectDeleteTaskListResponse(projectID),
		deleteResponse: &projectpb.DeleteProjectSuccess{
			ProjectId: projectID,
			Deleted:   true,
		},
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", true, false)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if exitCode := writeProjectDeleteOutcome(&stdout, &stderr, outcome, true); exitCode != 0 {
		t.Fatalf("exit code = %d; stderr=%q", exitCode, stderr.String())
	}
	if len(remote.listRequests) != 1 || len(remote.deleteRequests) != 1 {
		t.Fatalf("requests = list %d, delete %d; want one each", len(remote.listRequests), len(remote.deleteRequests))
	}
	if remote.deleteRequests[0].ProjectId != projectID {
		t.Fatalf("delete project id = %q, want %q", remote.deleteRequests[0].ProjectId, projectID)
	}
	var envelope struct {
		Status string `json:"status"`
		Result struct {
			ProjectID string `json:"project_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode output: %v; output=%q", err, stdout.String())
	}
	if envelope.Status != "ok" || envelope.Result.ProjectID != projectID {
		t.Fatalf("envelope = %+v, want successful project result", envelope)
	}
}

func TestProjectDeleteProjectsServerBlockersInOrderWithTypedCounts(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listResponse: projectDeleteTaskListResponse(projectID),
		deleteResponse: &projectpb.DeleteProjectSuccess{
			ProjectId: projectID,
			Blockers: []*projectpb.ProjectDeleteBlocker{
				{Code: "non_terminal_tasks", Count: 1},
				{Code: "active_sessions", Count: 3},
			},
		},
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", true, false)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if exitCode := writeProjectDeleteOutcome(&stdout, &stderr, outcome, true); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1; stderr=%q", exitCode, stderr.String())
	}
	var envelope struct {
		Status string `json:"status"`
		Error  struct {
			Code      string `json:"code"`
			ProjectID string `json:"project_id"`
			Blockers  []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Count   *int   `json:"count,omitempty"`
			} `json:"blockers"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode output: %v; output=%q", err, stdout.String())
	}
	if envelope.Status != "error" || envelope.Error.Code != "project_delete_blocked" ||
		envelope.Error.ProjectID != projectID || len(envelope.Error.Blockers) != 2 {
		t.Fatalf("envelope = %+v, want ordered blockers", envelope)
	}
	if envelope.Error.Blockers[0].Code != "non_terminal_tasks" || envelope.Error.Blockers[0].Count == nil ||
		*envelope.Error.Blockers[0].Count != 1 ||
		envelope.Error.Blockers[1].Code != "active_sessions" || envelope.Error.Blockers[1].Count == nil ||
		*envelope.Error.Blockers[1].Count != 3 {
		t.Fatalf("blockers = %+v, want ordered positive counts", envelope.Error.Blockers)
	}
}

func TestProjectDeletePlainOutputUsesExpectedStreams(t *testing.T) {
	const projectID, projectKey = "project-123", "APP"
	success := runProjectDeleteUseCase(
		context.Background(),
		&projectDeleteTestOperations{
			listResponse:   projectDeleteTaskListResponse(projectID),
			deleteResponse: &projectpb.DeleteProjectSuccess{ProjectId: projectID, Deleted: true},
		},
		projectID,
		projectKey,
		true,
		false,
	)
	var successStdout bytes.Buffer
	var successStderr bytes.Buffer
	if exitCode := writeProjectDeleteOutcome(&successStdout, &successStderr, success, false); exitCode != 0 {
		t.Fatalf("success exit code = %d; stderr=%q", exitCode, successStderr.String())
	}
	if !slices.Contains(strings.Fields(successStdout.String()), projectKey+".") || successStderr.Len() != 0 {
		t.Fatalf("success streams = stdout %q stderr %q", successStdout.String(), successStderr.String())
	}

	blocked := runProjectDeleteUseCase(
		context.Background(),
		&projectDeleteTestOperations{
			listResponse: projectDeleteTaskListResponse(projectID),
			deleteResponse: &projectpb.DeleteProjectSuccess{
				ProjectId: projectID,
				Blockers:  []*projectpb.ProjectDeleteBlocker{{Code: "active_sessions", Count: 2}},
			},
		},
		projectID,
		"APP",
		true,
		false,
	)
	var blockedStdout bytes.Buffer
	var blockedStderr bytes.Buffer
	if exitCode := writeProjectDeleteOutcome(&blockedStdout, &blockedStderr, blocked, false); exitCode != 1 {
		t.Fatalf("blocked exit code = %d, want 1", exitCode)
	}
	if blockedStdout.Len() != 0 || blockedStderr.Len() == 0 {
		t.Fatalf("blocked streams = stdout %q stderr %q", blockedStdout.String(), blockedStderr.String())
	}
}

func TestProjectDeletePlainOutputFailureReturnsNonZero(t *testing.T) {
	outcome := projectDeleteOutcome{
		Result: &projectDeleteResult{ProjectID: "project-123", key: "APP"},
	}
	var stderr bytes.Buffer
	if exitCode := writeProjectDeleteOutcome(failingCLIWriter{}, &stderr, outcome, false); exitCode != 1 {
		t.Fatalf("exit code = %d, want 1", exitCode)
	}
	if stderr.Len() == 0 {
		t.Fatal("stderr is empty, want write diagnostic")
	}
}

func TestProjectDeletePlainBlockerRenderingPreservesOptionalCount(t *testing.T) {
	var withoutCount bytes.Buffer
	absent := projectDeleteBlockerCount(nil)
	writeWorkflowBlockerLine(&withoutCount, "blocked", "message", absent)

	positive := 2
	var withCount bytes.Buffer
	present := projectDeleteBlockerCount(&positive)
	writeWorkflowBlockerLine(&withCount, "blocked", "message", present)

	if withoutCount.Len() == 0 || withCount.Len() <= withoutCount.Len() || bytes.Equal(withoutCount.Bytes(), withCount.Bytes()) {
		t.Fatalf("plain blocker outputs have unexpected count shapes: absent=%q positive=%q", withoutCount.String(), withCount.String())
	}
}

func TestProjectDeleteMapsNotFoundAndDeleteFailures(t *testing.T) {
	const projectID = "project-123"
	tests := []struct {
		name string
		err  error
		code string
	}{
		{name: "not found", err: serverapi.ErrProjectNotFound, code: "project_not_found"},
		{name: "request failure", err: errors.New("delete failed"), code: "request_failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &projectDeleteTestOperations{
				listResponse: projectDeleteTaskListResponse(projectID),
				deleteErr:    test.err,
			}
			outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", true, false)
			assertProjectDeleteFailure(t, outcome, test.code, projectID)
			if len(remote.listRequests) != 1 || len(remote.deleteRequests) != 1 {
				t.Fatalf("requests = list %d, delete %d; want one each", len(remote.listRequests), len(remote.deleteRequests))
			}
		})
	}
}

func TestProjectDeleteMapsPreflightNotFound(t *testing.T) {
	const projectID = "project-123"
	remote := &projectDeleteTestOperations{
		listErr: serverapi.ErrProjectNotFound,
	}

	outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", true, false)

	assertProjectDeleteFailure(t, outcome, "project_not_found", projectID)
	if len(remote.deleteRequests) != 0 {
		t.Fatalf("delete requests = %d, want 0", len(remote.deleteRequests))
	}
}

func TestProjectDeleteRejectsMalformedDeleteResponses(t *testing.T) {
	const projectID = "project-123"
	tests := []struct {
		name     string
		response *projectpb.DeleteProjectSuccess
	}{
		{
			name: "mismatched identity",
			response: &projectpb.DeleteProjectSuccess{
				ProjectId: "other-project",
				Deleted:   true,
			},
		},
		{
			name: "blank blocker code",
			response: &projectpb.DeleteProjectSuccess{
				ProjectId: projectID,
				Blockers: []*projectpb.ProjectDeleteBlocker{
					{Count: 1},
				},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &projectDeleteTestOperations{
				listResponse:   projectDeleteTaskListResponse(projectID),
				deleteResponse: test.response,
			}
			outcome := runProjectDeleteUseCase(context.Background(), remote, projectID, "APP", true, false)
			assertProjectDeleteFailure(t, outcome, "request_failed", projectID)
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			if exitCode := writeProjectDeleteOutcome(&stdout, &stderr, outcome, true); exitCode != 1 {
				t.Fatalf("exit code = %d, want 1", exitCode)
			}
			var envelope struct {
				Status string `json:"status"`
				Error  struct {
					Code      string `json:"code"`
					ProjectID string `json:"project_id"`
					Blockers  []any  `json:"blockers"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
				t.Fatalf("decode output: %v; output=%q", err, stdout.String())
			}
			if envelope.Error.ProjectID != projectID || envelope.Error.Code != "request_failed" || envelope.Error.Blockers != nil {
				t.Fatalf("envelope = %+v, want request_failed with project id and no blockers", envelope)
			}
		})
	}
}

func TestProjectDeleteOpenerFailureUsesOperationalJSONEnvelope(t *testing.T) {
	persistenceRoot := t.TempDir()
	workspaceRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(persistenceRoot, "config.toml"), []byte("server_host = \"127.0.0.1\"\nserver_port = 1\n"), 0o600); err != nil {
		t.Fatalf("write isolated config: %v", err)
	}
	t.Setenv(config.PersistenceRootEnvName, persistenceRoot)
	t.Chdir(workspaceRoot)

	fullID := runtimeids.NewSessionID().String()
	for _, test := range []struct {
		selector string
		id       string
	}{
		{selector: fullID, id: `"` + fullID + `"`},
		{selector: "abcdef12", id: "null"},
		{selector: "project-123", id: "null"},
	} {
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		if exitCode := projectDeleteSubcommand([]string{test.selector, "--json"}, &stdout, &stderr); exitCode != 1 {
			t.Fatalf("exit code = %d, want 1; stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
		}
		var envelope struct {
			Status string `json:"status"`
			Error  struct {
				Code      string          `json:"code"`
				ProjectID json.RawMessage `json:"project_id"`
				Message   string          `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatalf("decode output: %v; output=%q stderr=%q", err, stdout.String(), stderr.String())
		}
		if envelope.Status != "error" || envelope.Error.Code != "request_failed" || string(envelope.Error.ProjectID) != test.id {
			t.Fatalf("project delete %q returned %s", test.selector, &stdout)
		}
		stdout.Reset()
		stderr.Reset()
		if exitCode := projectDeleteSubcommand([]string{test.selector}, &stdout, &stderr); exitCode != 1 ||
			stdout.Len() != 0 || envelope.Error.Message == "" || stderr.String() != envelope.Error.Message+"\n" {
			t.Fatalf("project delete %q plain output: exit=%d stdout=%q stderr=%q JSON message=%q", test.selector, exitCode, &stdout, &stderr, envelope.Error.Message)
		}
	}
}

func projectDeleteTaskListResponse(projectID string, statuses ...*taskpb.TaskStatus) *taskpb.ListSuccess {
	response := &taskpb.ListSuccess{
		Scope: &taskpb.ListScope{ProjectId: projectID},
	}
	for _, status := range statuses {
		response.Tasks = append(response.Tasks, &taskpb.ListItem{Status: status})
	}
	return response
}

func assertProjectDeleteFailure(t *testing.T, outcome projectDeleteOutcome, code string, projectID string) {
	t.Helper()
	if outcome.Result != nil || outcome.Error == nil {
		t.Fatalf("outcome = %+v, want failure", outcome)
	}
	if outcome.Error.Code != code || outcome.Error.ProjectID == nil || *outcome.Error.ProjectID != projectID {
		t.Fatalf("error = %+v, want code %q and project %q", outcome.Error, code, projectID)
	}
}

func assertProjectDeletePreflightRequest(t *testing.T, requests []*taskpb.ListRequest) {
	t.Helper()
	if len(requests) != 1 {
		t.Fatalf("preflight requests = %d, want 1", len(requests))
	}
	request := requests[0]
	if request.GetProjectId() != "project-123" {
		t.Fatalf("project id = %v, want project-123", request.ProjectId)
	}
	limit := 1
	if request.Limit == nil || int(*request.Limit) != limit {
		t.Fatalf("limit = %v, want %d", request.Limit, limit)
	}
	if request.WorkflowId != nil || len(request.ColumnKeys) != 0 || len(request.AttentionKinds) != 0 ||
		len(request.Sort) != 0 || request.Offset != nil ||
		request.LabelFilter.GetNone() == nil {
		t.Fatalf("request filters = %+v, want project-wide unfiltered existence query", request)
	}
	if !slices.Equal(request.StatusKinds, projectDeleteUnfinishedTaskStatuses()) {
		t.Fatalf("status kinds = %v, want %v", request.StatusKinds, projectDeleteUnfinishedTaskStatuses())
	}
}

func stringPointer(value string) *string {
	return &value
}

func workflowIDPointer(t *testing.T) *string {
	t.Helper()
	value := runtimeids.NewWorkflowID().String()
	return &value
}
