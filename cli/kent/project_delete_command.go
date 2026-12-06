package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessionenv"

	"google.golang.org/protobuf/types/known/emptypb"
)

type projectDeleteOperations interface {
	ListWorkflowTasks(context.Context, *taskpb.ListRequest) (*taskpb.ListSuccess, error)
	DeleteProject(context.Context, *projectpb.DeleteProjectRequest) (*projectpb.DeleteProjectSuccess, error)
}

type projectDeleteError struct {
	Code      string
	Message   string
	ProjectID *string
	Blockers  []projectDeleteBlocker
}

type projectDeleteBlocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Count   *int   `json:"count,omitempty"`
}

type projectDeleteOutcome struct {
	Result *projectDeleteResult
	Error  *projectDeleteError
}

type projectDeleteResult struct {
	ProjectID string `json:"project_id"`
}

type projectDeleteJSONError struct {
	Code      string                 `json:"code"`
	Message   string                 `json:"message"`
	ProjectID *string                `json:"project_id"`
	Blockers  []projectDeleteBlocker `json:"blockers,omitempty"`
}

type projectDeleteJSONEnvelope struct {
	Status string                  `json:"status"`
	Result *projectDeleteResult    `json:"result,omitempty"`
	Error  *projectDeleteJSONError `json:"error,omitempty"`
}

func projectDeleteSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" project delete", stderr, projectDeleteUsage)
	confirm := fs.Bool("confirm", false, "confirm project deletion")
	jsonOut := fs.Bool("json", false, "write a stable JSON envelope")
	positionals, ok, exitCode := parseInterspersedPositionals(fs, args)
	if !ok {
		return exitCode
	}
	if len(positionals) != 1 {
		fmt.Fprintln(stderr, "project delete requires <project-id>")
		return 2
	}
	selector := strings.TrimSpace(positionals[0])
	if selector == "" {
		fmt.Fprintln(stderr, "project id must not be blank")
		return 2
	}

	var requestedID *string
	if !protoapi.IsShortProjectID(selector) {
		if _, err := runtimeids.ParseCanonicalUUIDv4(selector, "Project ID"); err != nil {
			return writeProjectDeleteOutcome(stdout, stderr, projectDeleteFailure(nil, "request_failed",
				fmt.Errorf("Could not resolve Project %q. Use a Project ID or prefix from `kent project list`.", selector)), *jsonOut)
		}
		requestedID = &selector
	}
	_, remote, err := openBindingCommandRemote(context.Background(), ".")
	if err != nil {
		if requestedID == nil {
			err = fmt.Errorf("Could not resolve Project %q: %w", selector, err)
		}
		return writeProjectDeleteOutcome(stdout, stderr, projectDeleteFailure(requestedID, "request_failed", err), *jsonOut)
	}
	ctx, cancel := context.WithTimeout(context.Background(), workflowCommandTimeout)
	defer cancel()
	_, agent := sessionenv.LookupSessionID(os.LookupEnv)
	resolved := selector
	if requestedID == nil {
		resolved, err = resolveProjectIDPrefix(ctx, remote, selector)
	}
	outcome := projectDeleteOutcome{}
	if err != nil {
		diagnostic := fmt.Errorf("Could not resolve Project %q: %w", selector, err)
		if errors.Is(err, serverapi.ErrProjectNotFound) {
			diagnostic = fmt.Errorf("Project ID prefix %q did not match a Project. Run `kent project list` to find its ID", selector)
		}
		outcome = projectDeleteFailure(nil, projectDeleteErrorCode(err), diagnostic)
	} else {
		outcome = runProjectDeleteUseCase(ctx, remote, resolved, *confirm, agent)
	}
	exitCode = writeProjectDeleteOutcome(stdout, stderr, outcome, *jsonOut)
	if closeErr := closeCommandRemote(remote, "project deletion", nil); closeErr != nil {
		fmt.Fprintln(stderr, closeErr)
	}
	return exitCode
}

func runProjectDeleteUseCase(
	ctx context.Context,
	operations projectDeleteOperations,
	projectID string,
	confirmed bool,
	agent bool,
) projectDeleteOutcome {
	projectID = strings.TrimSpace(projectID)
	if unfinished, err := projectDeleteHasUnfinishedWork(ctx, operations, projectID); err != nil {
		return projectDeleteFailure(&projectID, projectDeleteErrorCode(err), err)
	} else if agent && unfinished {
		return projectDeleteFailure(
			&projectID,
			"human_only_unfinished_work",
			fmt.Errorf("Project deletion is human-only because project %s contains unfinished work.", projectID),
		)
	}
	if !confirmed {
		return projectDeleteFailure(
			&projectID,
			"confirmation_required",
			fmt.Errorf("Project deletion was not confirmed. Rerun with --confirm to delete project %s.", projectID),
		)
	}
	response, err := operations.DeleteProject(ctx, &projectpb.DeleteProjectRequest{ProjectId: projectID})
	if err != nil {
		return projectDeleteFailure(&projectID, projectDeleteErrorCode(err), err)
	}
	if response.ProjectId != projectID {
		return projectDeleteFailure(&projectID, "request_failed", errors.New("project deletion returned a mismatched project identity"))
	}
	if response.Deleted {
		return projectDeleteOutcome{Result: &projectDeleteResult{ProjectID: projectID}}
	}
	blockers, err := projectDeleteBlockersForCLI(response.Blockers)
	if err != nil {
		return projectDeleteFailure(&projectID, "request_failed", err)
	}
	return projectDeleteOutcome{
		Error: &projectDeleteError{
			Code:      "project_delete_blocked",
			Message:   "project deletion was blocked",
			ProjectID: &projectID,
			Blockers:  blockers,
		},
	}
}

func projectDeleteHasUnfinishedWork(ctx context.Context, operations projectDeleteOperations, projectID string) (bool, error) {
	projectID = strings.TrimSpace(projectID)
	limit := int32(1)
	requestProjectID := projectID
	response, err := operations.ListWorkflowTasks(ctx, &taskpb.ListRequest{
		ProjectId:   &requestProjectID,
		StatusKinds: projectDeleteUnfinishedTaskStatuses(),
		LabelFilter: &taskpb.LabelFilter{Filter: &taskpb.LabelFilter_None{None: &emptypb.Empty{}}},
		Limit:       &limit,
	})
	if err != nil {
		var listError *client.TaskListError
		if errors.As(err, &listError) {
			scope := listError.Failure.GetScopeError()
			if scope != nil && scope.Reason == taskpb.ListScopeErrorReason_LIST_SCOPE_ERROR_REASON_NO_LINKED_WORKFLOWS &&
				scope.ProjectId == projectID && scope.WorkflowId == nil {
				return false, nil
			}
		}
		return false, err
	}
	if response.Scope.ProjectId != projectID || response.Scope.WorkflowId != nil {
		return false, errors.New("project deletion task preflight returned an unexpected scope")
	}
	if len(response.Tasks) > 1 {
		return false, errors.New("project deletion task preflight returned too many tasks")
	}
	if len(response.Tasks) == 0 {
		return false, nil
	}
	task := response.Tasks[0]
	if task.Status.Kind == taskpb.TaskStatusKind_TASK_STATUS_KIND_DONE ||
		task.Status.NativeState == taskpb.TaskNativeState_TASK_NATIVE_STATE_TERMINAL {
		return false, errors.New("project deletion task preflight returned an invalid task status")
	}
	return true, nil
}

func projectDeleteUnfinishedTaskStatuses() []taskpb.TaskStatusKind {
	return []taskpb.TaskStatusKind{
		taskpb.TaskStatusKind_TASK_STATUS_KIND_WAITING_QUESTION,
		taskpb.TaskStatusKind_TASK_STATUS_KIND_WAITING_APPROVAL,
		taskpb.TaskStatusKind_TASK_STATUS_KIND_INTERRUPTED,
		taskpb.TaskStatusKind_TASK_STATUS_KIND_RUNNING,
		taskpb.TaskStatusKind_TASK_STATUS_KIND_QUEUED,
		taskpb.TaskStatusKind_TASK_STATUS_KIND_BACKLOG,
		taskpb.TaskStatusKind_TASK_STATUS_KIND_ACTIVE,
	}
}

func projectDeleteFailure(projectID *string, code string, err error) projectDeleteOutcome {
	return projectDeleteOutcome{
		Error: &projectDeleteError{
			Code:      code,
			Message:   err.Error(),
			ProjectID: projectID,
		},
	}
}

func projectDeleteErrorCode(err error) string {
	if errors.Is(err, serverapi.ErrProjectNotFound) {
		return "project_not_found"
	}
	return "request_failed"
}

func projectDeleteBlockersForCLI(blockers []*projectpb.ProjectDeleteBlocker) ([]projectDeleteBlocker, error) {
	output := make([]projectDeleteBlocker, 0, len(blockers))
	for _, blocker := range blockers {
		message, err := projectDeleteBlockerMessage(blocker.Code)
		if err != nil {
			return nil, err
		}
		count := int(blocker.Count)
		output = append(output, projectDeleteBlocker{
			Code:    strings.TrimSpace(blocker.Code),
			Message: message,
			Count:   &count,
		})
	}
	return output, nil
}

func projectDeleteBlockerMessage(code string) (string, error) {
	switch strings.TrimSpace(code) {
	case "non_terminal_tasks":
		return "Project has active or non-terminal tasks.", nil
	case "active_sessions":
		return "Project has active runtime sessions.", nil
	default:
		return "", fmt.Errorf("project deletion returned unsupported blocker code %q", code)
	}
}

func writeProjectDeleteOutcome(stdout io.Writer, stderr io.Writer, outcome projectDeleteOutcome, jsonOut bool) int {
	if err := outcome.validate(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if outcome.Error != nil {
		if jsonOut {
			envelope := projectDeleteJSONEnvelope{
				Status: "error",
				Error: &projectDeleteJSONError{
					Code:      outcome.Error.Code,
					Message:   outcome.Error.Message,
					ProjectID: outcome.Error.ProjectID,
					Blockers:  outcome.Error.Blockers,
				},
			}
			if err := envelope.validate(); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if exitCode := writeCommandJSON(stdout, stderr, envelope); exitCode != 0 {
				return exitCode
			}
			return 1
		}
		for _, blocker := range outcome.Error.Blockers {
			count := projectDeleteBlockerCount(blocker.Count)
			writeWorkflowBlockerLine(stderr, blocker.Code, blocker.Message, count)
		}
		fmt.Fprintln(stderr, outcome.Error.Message)
		return 1
	}
	if jsonOut {
		envelope := projectDeleteJSONEnvelope{
			Status: "ok",
			Result: outcome.Result,
		}
		if err := envelope.validate(); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return writeCommandJSON(stdout, stderr, envelope)
	}
	if _, err := fmt.Fprintf(stdout, "Deleted project %s. Workspace files were not deleted.\n", outcome.Result.ProjectID); err != nil {
		if _, stderrErr := fmt.Fprintf(stderr, "write project deletion result: %v\n", err); stderrErr != nil {
			return 1
		}
		return 1
	}
	return 0
}

func projectDeleteBlockerCount(count *int) *int64 {
	if count == nil {
		return nil
	}
	value := int64(*count)
	return &value
}

func (outcome projectDeleteOutcome) validate() error {
	if (outcome.Result == nil) == (outcome.Error == nil) {
		return errors.New("project deletion outcome must contain exactly one result or error")
	}
	if outcome.Result != nil && strings.TrimSpace(outcome.Result.ProjectID) == "" {
		return errors.New("project deletion result requires a project id")
	}
	if outcome.Error != nil {
		if outcome.Error.ProjectID != nil && strings.TrimSpace(*outcome.Error.ProjectID) == "" {
			return errors.New("project deletion error project id must not be blank")
		}
		if strings.TrimSpace(outcome.Error.Code) == "" || strings.TrimSpace(outcome.Error.Message) == "" {
			return errors.New("project deletion error requires code and message")
		}
		if outcome.Error.Code == "project_delete_blocked" && len(outcome.Error.Blockers) == 0 {
			return errors.New("project deletion blocked outcome requires blockers")
		}
		if outcome.Error.Code != "project_delete_blocked" && len(outcome.Error.Blockers) != 0 {
			return errors.New("project deletion non-blocked outcome must omit blockers")
		}
		for _, blocker := range outcome.Error.Blockers {
			if strings.TrimSpace(blocker.Message) == "" {
				return errors.New("project deletion blocker requires a message")
			}
		}
	}
	return nil
}

func (envelope projectDeleteJSONEnvelope) validate() error {
	switch envelope.Status {
	case "ok":
		if envelope.Result == nil {
			return errors.New("project deletion success envelope is invalid")
		}
	case "error":
		if envelope.Error == nil {
			return errors.New("project deletion error envelope is invalid")
		}
	default:
		return errors.New("project deletion envelope status is invalid")
	}
	return nil
}

var _ projectDeleteOperations = (*client.Remote)(nil)
