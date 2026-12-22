package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"core/cli/app"
	"core/shared/clientui"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestObservationCleanupClosesOnceAndPreservesPrimaryEnvelope(t *testing.T) {
	closeCalls := 0
	var stdout bytes.Buffer
	code := emitObservationJSONWithCleanup(
		&stdout,
		observationJSONEnvelope{
			Status: "success",
			Target: observationTargetTask("task-1"),
		},
		0,
		nil,
		func() error {
			closeCalls++
			return errors.New("close failed")
		},
	)
	if code != 0 || closeCalls != 1 {
		t.Fatalf("exit=%d close calls=%d output=%q", code, closeCalls, stdout.String())
	}
	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	var envelope struct {
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
	}
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		t.Fatalf("second JSON value=%v", extra)
	}
	if envelope.Status != "success" || len(envelope.Warnings) != 1 {
		t.Fatalf("envelope=%+v", envelope)
	}
}

func TestTaskObservationJSONUsageWritesExactlyOneObjectAndNoStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := taskObservationSubcommand(
		[]string{"--json", "--unknown", "task-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"},
		&stdout,
		&stderr, taskpb.ObservationMode_OBSERVATION_MODE_WAIT,
	); code != 2 || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	var envelope struct {
		Status string `json:"status"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	var extra any
	if err := decoder.Decode(&extra); err == nil {
		t.Fatalf("second JSON value=%v", extra)
	}
	if envelope.Status != "error" || envelope.Error.Code != "usage" {
		t.Fatalf("envelope=%+v", envelope)
	}
}

func TestTaskObservationHelpReturnsSuccessWithoutJSONEnvelope(t *testing.T) {
	var stdout, stderr strings.Builder
	if code := taskWaitSubcommand([]string{"--json", "--help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("stdout=%q stderr=%q, want human help on stderr only", stdout.String(), stderr.String())
	}
}

func TestProjectRunWatchJSONQuestionUsesAnswerTargetAndOrderedSuggestions(t *testing.T) {
	recommended := 2
	responseSessionID := runtimeids.NewSessionID()
	shortID := int64(123)
	response := &promptpb.LiveWatchSuccess{
		SessionId: responseSessionID.String(),
		ShortId:   &shortID,
		Outcome: &promptpb.LiveWatchOutcome{
			Outcome: &promptpb.LiveWatchOutcome_Question{
				Question: mustCLIObservationQuestion(t, serverapi.ObservationQuestion{Ask: &clientui.PendingAsk{
					ToolCallID: "ask-1", SessionID: responseSessionID, StepID: questionCommandStepID(), Question: "Proceed?", CreatedAt: time.Unix(1, 0),
					Suggestions: []string{"yes", "no"}, RecommendedOptionIndex: &recommended,
				}}),
			},
		},
	}
	envelope, code, err := projectRunWatchJSON(response)
	if err != nil || code != 0 {
		t.Fatalf("projection = %#v, code=%d, err=%v", envelope, code, err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	target := decoded["target"].(map[string]any)
	if target["session_id"] != responseSessionID.String() {
		t.Fatalf("target = %#v", target)
	}
	outcome := decoded["outcomes"].([]any)[0].(map[string]any)
	if outcome["answer_target"].(map[string]any)["session_id"] != responseSessionID.String() {
		t.Fatalf("answer_target = %#v", outcome["answer_target"])
	}
	if _, present := outcome["session_id"]; present {
		t.Fatal("question repeated an outcome-level session_id")
	}
}

func TestProjectTaskObservationJSONPreservesQuestionNodeAndKeepsDoneEmpty(t *testing.T) {
	typedSessionID := runtimeids.NewSessionID()
	sessionID := typedSessionID.String()
	nodeKey := "build"
	envelope, _, err := projectTaskObservationJSON("task-id", &taskpb.ObserveSuccess{
		TaskId: "response-task", TaskShortId: "T-1",
		Outcomes: []*taskpb.ObserveOutcome{
			{Outcome: &taskpb.ObserveOutcome_Done{Done: &taskpb.ObserveDone{SessionId: &sessionID, NodeKey: &nodeKey}}},
			{Outcome: &taskpb.ObserveOutcome_Question{Question: &taskpb.ObserveQuestion{SessionId: &sessionID, NodeKey: &nodeKey,
				Question: observationQuestionForTest(t, serverapi.ObservationQuestion{Approval: &clientui.PendingApproval{
					ToolCallID: "ask", SessionID: typedSessionID, StepID: questionCommandStepID(),
					Options:       []clientui.ApprovalOption{{Decision: clientui.ApprovalDecisionAllowOnce}},
					AccessTargets: []clientui.FileAccessTarget{{RequestedPath: "/alias/file", ResolvedPath: "/real/file"}},
					CreatedAt:     time.UnixMilli(1),
				}}),
			}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Outcomes []map[string]any `json:"outcomes"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Outcomes) != 2 {
		t.Fatalf("outcomes = %#v", decoded.Outcomes)
	}
	if len(decoded.Outcomes[0]) != 1 || decoded.Outcomes[0]["kind"] != "task_done" {
		t.Fatalf("task_done = %#v", decoded.Outcomes[0])
	}
	if decoded.Outcomes[1]["node_key"] != nodeKey {
		t.Fatalf("question node_key = %#v", decoded.Outcomes[1])
	}
	suggestions, ok := decoded.Outcomes[1]["suggestions"].([]any)
	if !ok || len(suggestions) != 1 || suggestions[0] != "Allow once" {
		t.Fatalf("question suggestions = %#v, want Approval option", decoded.Outcomes[1]["suggestions"])
	}
	targets, ok := decoded.Outcomes[1]["access_targets"].([]any)
	if !ok || len(targets) != 1 || targets[0].(map[string]any)["requested_path"] != "/alias/file" || targets[0].(map[string]any)["resolved_path"] != "/real/file" {
		t.Fatalf("question access_targets = %#v", decoded.Outcomes[1]["access_targets"])
	}
}

func TestProjectObservationJSONStatusPrecedenceAndNoFinalProjection(t *testing.T) {
	noFinal, code, err := projectRunWatchJSON(&promptpb.LiveWatchSuccess{SessionId: "550e8400-e29b-41d4-a716-446655440000", Outcome: &promptpb.LiveWatchOutcome{Outcome: &promptpb.LiveWatchOutcome_NoFinalResult{NoFinalResult: &promptpb.LiveWatchFailure{Reason: "no final"}}}})
	rawNoFinal, marshalErr := json.Marshal(noFinal)
	if err != nil || marshalErr != nil || code != 0 || noFinal.Status != "success" {
		t.Fatalf("no-final projection = %#v, code=%d, err=%v", noFinal, code, err)
	}
	var noFinalJSON map[string]any
	if err := json.Unmarshal(rawNoFinal, &noFinalJSON); err != nil || noFinalJSON["status"] != "success" {
		t.Fatalf("no-final JSON = %s, err=%v", rawNoFinal, err)
	}
	task, code, err := projectTaskObservationJSON("task-id", &taskpb.ObserveSuccess{
		TaskId:      "response-task",
		TaskShortId: "T-1",
		Outcomes: []*taskpb.ObserveOutcome{
			{Outcome: &taskpb.ObserveOutcome_Interrupted{Interrupted: &taskpb.ObserveFailure{Failure: &promptpb.LiveWatchFailure{Reason: "stopped"}}}},
			{Outcome: &taskpb.ObserveOutcome_ExecutionError{ExecutionError: &taskpb.ObserveFailure{Failure: &promptpb.LiveWatchFailure{Reason: "failed"}}}},
		},
	})
	if err != nil || code != 1 || task.Status != "error" {
		t.Fatalf("task precedence = %#v, code=%d, err=%v", task, code, err)
	}
}

func TestRunFinalJSONPreservesSessionNameAndDuration(t *testing.T) {
	resultText := "done"
	envelope, code, err := projectRunWatchJSON(&promptpb.LiveWatchSuccess{
		SessionId: "session",
		Outcome: &promptpb.LiveWatchOutcome{
			Outcome: &promptpb.LiveWatchOutcome_FinalAnswer{FinalAnswer: &promptpb.LiveWatchFinal{
				Result: &resultText, SessionName: textutil.Value("live"), Duration: durationpb.New(2500 * time.Millisecond),
			}},
		},
	})

	if err != nil || code != 0 {
		t.Fatalf("projection = %#v, code=%d, err=%v", envelope, code, err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	outcome := generic["outcomes"].([]any)[0].(map[string]any)
	if outcome["session_name"] != "live" || outcome["duration_ms"] != float64(2500) {
		t.Fatalf("final outcome = %#v", outcome)
	}
	waitID := runtimeids.NewSessionID()
	wait, code := projectRunWaitJSON("123", &runtimepb.LiveWaitSuccess{
		SessionId:   waitID.String(),
		Result:      &runtimepb.LiveWaitSuccess_AssistantFinalAnswer{AssistantFinalAnswer: &runtimepb.LiveWaitAssistantFinalAnswer{Result: "done"}},
		SessionName: textutil.Value("waited"), Duration: durationpb.New(1500 * time.Millisecond),
	}, nil, context.Background())
	if code != 0 {
		t.Fatalf("wait projection code = %d", code)
	}
	raw, err = json.Marshal(wait)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if generic["target"].(map[string]any)["session_id"] != waitID.String() {
		t.Fatalf("wait target = %v", generic["target"])
	}
	outcome = generic["outcomes"].([]any)[0].(map[string]any)
	if outcome["session_name"] != "waited" || outcome["duration_ms"] != float64(1500) {
		t.Fatalf("wait final outcome = %#v", outcome)
	}
}

func TestTaskFailureJSONPreservesTypedDiscriminatorMetadata(t *testing.T) {
	sessionID, scriptPath, nodeKey := "session", "script.sh", "build"
	envelope, _, err := projectTaskObservationJSON("task", &taskpb.ObserveSuccess{
		TaskId: "task", TaskShortId: "T-1",
		Outcomes: []*taskpb.ObserveOutcome{{Outcome: &taskpb.ObserveOutcome_ExecutionError{ExecutionError: &taskpb.ObserveFailure{
			SessionId: &sessionID, ScriptPath: &scriptPath, NodeKey: &nodeKey,
			Failure: &promptpb.LiveWatchFailure{Reason: "failed"},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	outcome := generic["outcomes"].([]any)[0].(map[string]any)
	for key, want := range map[string]string{"session_id": sessionID, "script_path": scriptPath, "node_key": nodeKey} {
		if outcome[key] != want {
			t.Fatalf("outcome[%q] = %#v", key, outcome[key])
		}
	}
}

func TestRunWaitJSONSeparatesFinalAndCleanupWarnings(t *testing.T) {
	var output bytes.Buffer
	result := &runtimepb.LiveWaitSuccess{
		Result: &runtimepb.LiveWaitSuccess_AssistantFinalAnswer{AssistantFinalAnswer: &runtimepb.LiveWaitAssistantFinalAnswer{Result: "done"}},
	}
	if code := emitRunWaitJSON(&output, "session", result, nil, context.Background(), func() error {
		return errors.New("close warning")
	}); code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	var envelope struct {
		Outcomes []struct {
			Warnings []string `json:"warnings"`
		} `json:"outcomes"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(output.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Outcomes) != 1 || len(envelope.Outcomes[0].Warnings) != 0 ||
		len(envelope.Warnings) != 1 || envelope.Warnings[0] != "close warning" {
		t.Fatalf("envelope = %#v", envelope)
	}
}

func TestRunWaitJSONOmitsUnresolvedNumericIdentity(t *testing.T) {
	envelope, code := projectRunWaitJSON("123", nil, serverapi.WithSessionTarget(serverapi.UnresolvedSessionTarget{}, serverapi.ErrRuntimeUnavailable), context.Background())
	if code != 1 {
		t.Fatalf("missing Session exit = %d", code)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if target, present := decoded["target"]; present {
		if _, present := target.(map[string]any)["session_id"]; present {
			t.Fatalf("unresolved number acquired a UUID: %s", raw)
		}
	}
}

func TestRunWaitJSONRetainsResolvedNumericIdentity(t *testing.T) {
	id := runtimeids.NewSessionID()
	short, err := runtimeids.NewSessionShortID(123)
	if err != nil {
		t.Fatal(err)
	}
	envelope, code := projectRunWaitJSON("00123", nil, &serverapi.SessionTargetError{
		Target: serverapi.ProjectedSessionTarget{Identity: runtimeids.SessionIdentity{ID: id, ShortID: &short}},
		Cause:  serverapi.ErrRuntimeNoActiveRun,
	}, context.Background())
	target, ok := envelope.Target.(observationJSONRunTarget)
	if code != 1 || !ok || target.SessionID == nil || *target.SessionID != id.String() {
		t.Fatalf("known target = %v, exit %d", envelope, code)
	}
}

func TestProjectObservationErrorCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code string
		exit int
	}{
		{"not found", serverapi.ErrWorkflowTaskNotFound, "target_not_found", 1},
		{"no active", serverapi.ErrRuntimeNoActiveRun, "no_active_execution", 1},
		{"timeout", context.DeadlineExceeded, "timeout", 1},
		{"unavailable", serverapi.ErrStreamUnavailable, "unavailable", 1},
		{"approval read failed", serverapi.ErrWorkflowTaskApprovalReadFailed, "unavailable", 1},
		{"project unavailable", serverapi.ErrProjectUnavailable, "unavailable", 1},
		{"runtime", errors.New("failed"), "runtime", 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			envelope, code := projectObservationError(observationOperationTaskWait, nil, context.Background(), test.err)
			if envelope.Error == nil || envelope.Error.Code != test.code || code != test.exit {
				t.Fatalf("projection = %#v, code=%d", envelope, code)
			}
		})
	}
}

func TestTaskObservationApprovalReadFailureDoesNotExposeDatabaseCause(t *testing.T) {
	const databaseDiagnostic = "SQLITE_IO_ERROR: private database diagnostic"
	err := errors.Join(serverapi.ErrWorkflowTaskApprovalReadFailed, errors.New(databaseDiagnostic))
	envelope, exit := projectObservationError(observationOperationTaskWait, nil, context.Background(), err)
	if exit != 1 || envelope.Error == nil || envelope.Error.Code != "unavailable" {
		t.Fatalf("JSON observation error = %#v, exit=%d; want unavailable failure", envelope, exit)
	}
	if strings.Contains(envelope.Error.Message, databaseDiagnostic) {
		t.Fatalf("JSON observation error exposed database diagnostic: %q", envelope.Error.Message)
	}
	text := taskObservationErrorMessage(err, err.Error())
	if strings.Contains(text, databaseDiagnostic) {
		t.Fatalf("text observation error exposed database diagnostic: %q", text)
	}
}

type observationFailingWriter struct{}

func (observationFailingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestObservationJSONWriteFailureIsReported(t *testing.T) {
	if code := emitObservationJSON(observationFailingWriter{}, observationJSONEnvelope{Status: "success"}, 0); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

func TestObservationErrorCancellationPrecedence(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	envelope, exitCode := projectObservationError(observationOperationTaskWait, observationTargetTask("task-id"), canceled, context.Canceled)
	if envelope.Status != "error" || envelope.Error == nil || envelope.Error.Code != "interrupted" || exitCode != 130 || len(envelope.Outcomes) != 0 {
		t.Fatalf("observer cancellation = %#v, code=%d", envelope, exitCode)
	}
	target, exitCode := projectObservationError(observationOperationRunWait, observationTargetSession("session-id"), context.Background(), context.Canceled)
	if target.Status != "interrupted" || target.Error != nil || len(target.Outcomes) != 1 || exitCode != 130 {
		t.Fatalf("target interruption = %#v, code=%d", target, exitCode)
	}
	stream := errors.Join(serverapi.ErrStreamUnavailable, context.Canceled)
	envelope, exitCode = projectObservationError(observationOperationRunWait, observationTargetSession("session-id"), context.Background(), stream)
	if envelope.Status != "error" || envelope.Error == nil || envelope.Error.Code != "unavailable" || exitCode != 1 {
		t.Fatalf("stream cancellation = %#v, code=%d", envelope, exitCode)
	}
}

func TestRunWaitHardCutoverAndHeadlessEscape(t *testing.T) {
	sessionID := runtimeids.NewSessionID().String()
	previousWait, previousPrompt := runLiveWaitApp, runPromptApp
	defer func() { runLiveWaitApp, runPromptApp = previousWait, previousPrompt }()
	waitCalls, promptCalls := 0, 0
	runLiveWaitApp = func(context.Context, app.Options, runtimeids.SessionSelector) (*runtimepb.LiveWaitSuccess, error) {
		waitCalls++
		return &runtimepb.LiveWaitSuccess{SessionId: sessionID}, nil
	}
	runPromptApp = func(context.Context, app.Options, string, time.Duration, serverapi.RunPromptProgressSink) (app.RunPromptResult, error) {
		promptCalls++
		return app.RunPromptResult{Outcome: app.RunPromptFinalAnswer{Text: "done"}}, nil
	}
	if code := runSubcommand([]string{"wait", "ordinary", "text"}); code != 2 {
		t.Fatalf("wait text exit = %d", code)
	}
	if waitCalls != 0 || promptCalls != 0 {
		t.Fatalf("calls after malformed Wait = wait:%d prompt:%d", waitCalls, promptCalls)
	}
	if code := runSubcommand([]string{"wait", sessionID}); code != 0 {
		t.Fatalf("wait command exit = %d", code)
	}
	if waitCalls != 1 {
		t.Fatalf("wait calls = %d, want 1", waitCalls)
	}
	if code := runSubcommand([]string{"--", "wait", "for", "CI"}); code != 0 {
		t.Fatalf("headless escape exit = %d", code)
	}
	if promptCalls != 1 {
		t.Fatalf("prompt calls = %d, want 1", promptCalls)
	}
}

func TestRunWaitCanonicalValidationPrecedesRemote(t *testing.T) {
	previous := runLiveWaitApp
	defer func() { runLiveWaitApp = previous }()
	calls := 0
	runLiveWaitApp = func(context.Context, app.Options, runtimeids.SessionSelector) (*runtimepb.LiveWaitSuccess, error) {
		calls++
		return &runtimepb.LiveWaitSuccess{}, nil
	}
	if code := runSubcommand([]string{"wait", "legacy-session"}); code != 2 || calls != 0 {
		t.Fatalf("invalid Wait target exit=%d calls=%d", code, calls)
	}
}
