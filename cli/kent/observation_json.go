package main

import (
	"context"
	"core/cli/tui"
	"core/shared/client"
	"core/shared/clientui"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

type observationJSONTarget interface{ observationTarget() }
type observationJSONRunTarget struct {
	SessionID *string `json:"session_id,omitempty"`
}
type observationJSONTaskTarget struct {
	TaskID string `json:"task_id"`
}
type observationJSONAnswerTarget = observationJSONRunTarget
type observationJSONError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type observationJSONOutcome interface{ observationOutcome() }
type observationJSONKind struct {
	Kind string `json:"kind"`
}

func (observationJSONKind) observationOutcome() {}

type observationJSONQuestion struct {
	observationJSONKind
	QuestionID             string                        `json:"question_id"`
	Text                   string                        `json:"text"`
	Suggestions            []string                      `json:"suggestions"`
	AccessTargets          []observationJSONAccessTarget `json:"access_targets,omitempty"`
	RecommendedOptionIndex *int                          `json:"recommended_option_index,omitempty"`
	AnswerTarget           observationJSONAnswerTarget   `json:"answer_target"`
	NodeKey                *string                       `json:"node_key,omitempty"`
}
type observationJSONAccessTarget struct {
	RequestedPath string `json:"requested_path"`
	ResolvedPath  string `json:"resolved_path"`
}
type observationJSONFinalAnswer struct {
	observationJSONKind
	Result      *string  `json:"result,omitempty"`
	SessionName *string  `json:"session_name,omitempty"`
	DurationMS  *int64   `json:"duration_ms,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}
type observationJSONExecutionError struct {
	observationJSONKind
	Reason     string  `json:"reason"`
	Diagnostic *string `json:"diagnostic,omitempty"`
	SessionID  *string `json:"session_id,omitempty"`
	ScriptPath *string `json:"script_path,omitempty"`
	NodeKey    *string `json:"node_key,omitempty"`
}
type observationJSONInterrupted struct {
	observationJSONKind
	Reason     string  `json:"reason"`
	Diagnostic *string `json:"diagnostic,omitempty"`
	SessionID  *string `json:"session_id,omitempty"`
	ScriptPath *string `json:"script_path,omitempty"`
	NodeKey    *string `json:"node_key,omitempty"`
}
type observationJSONTaskDone struct{ observationJSONKind }
type observationJSONWorkflowNode struct {
	Name string  `json:"name"`
	Key  *string `json:"key,omitempty"`
}
type observationJSONWorkflowTransitionApproval struct {
	observationJSONKind
	TransitionKey   *string                       `json:"transition_key,omitempty"`
	SourceNode      observationJSONWorkflowNode   `json:"source_node"`
	TargetNodes     []observationJSONWorkflowNode `json:"target_nodes"`
	OutputValues    map[string]string             `json:"output_values"`
	Commentary      *string                       `json:"commentary,omitempty"`
	ChoiceAvailable bool                          `json:"choice_available"`
}
type observationJSONEnvelope struct {
	Status   string                   `json:"status"`
	Target   observationJSONTarget    `json:"target,omitempty"`
	Outcomes []observationJSONOutcome `json:"outcomes,omitempty"`
	Error    *observationJSONError    `json:"error,omitempty"`
	Warnings []string                 `json:"warnings,omitempty"`
}

type observationOperation uint8

const (
	observationOperationRunWait observationOperation = iota
	observationOperationRunWatch
	observationOperationTaskWait
	observationOperationTaskWatch
)

func (observationJSONRunTarget) observationTarget()  {}
func (observationJSONTaskTarget) observationTarget() {}

func writeObservationJSON(w io.Writer, envelope observationJSONEnvelope) error {
	if w == nil {
		return errors.New("JSON output writer is required")
	}
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(envelope)
}
func emitObservationJSON(w io.Writer, envelope observationJSONEnvelope, exitCode int) int {
	if err := writeObservationJSON(w, envelope); err != nil {
		return 1
	}
	return exitCode
}
func emitObservationJSONWithCleanup(w io.Writer, envelope observationJSONEnvelope, exitCode int, warnings []string, closeFn func() error) int {
	envelope.Warnings = append(envelope.Warnings, warnings...)
	if closeFn != nil {
		if err := closeFn(); err != nil {
			envelope.Warnings = append(envelope.Warnings, err.Error())
		}
	}
	return emitObservationJSON(w, envelope, exitCode)
}
func writeObservationUsage(w io.Writer, message string) int {
	return emitObservationJSON(w, observationJSONEnvelope{
		Status: "error", Error: &observationJSONError{Code: "usage", Message: message},
	}, 2)
}
func observationTargetSession(id string) observationJSONTarget {
	return observationJSONRunTarget{SessionID: &id}
}

func observationSessionErrorTarget(selector string, err error) observationJSONTarget {
	var target *serverapi.SessionTargetError
	if errors.As(err, &target) {
		if id := target.SessionID(); id != nil {
			return observationTargetSession(id.String())
		}
	}
	parsed, parseErr := runtimeids.ParseSessionSelector(selector)
	if parseErr == nil {
		if id, ok := parsed.(runtimeids.SessionID); ok {
			return observationTargetSession(id.String())
		}
	}
	return observationJSONRunTarget{}
}
func observationTargetTask(id string) observationJSONTarget {
	return observationJSONTaskTarget{TaskID: id}
}
func taskObservationOperation(mode taskpb.ObservationMode) observationOperation {
	if mode == taskpb.ObservationMode_OBSERVATION_MODE_WATCH {
		return observationOperationTaskWatch
	}
	return observationOperationTaskWait
}
func projectTaskObservationError(
	operation observationOperation,
	target observationJSONTarget,
	caller context.Context,
	err error,
) (observationJSONEnvelope, int) {
	envelope, exitCode := projectObservationError(operation, target, caller, err)
	if envelope.Error != nil {
		envelope.Error.Message = taskObservationFailureMessage(envelope.Error.Code)
	}
	return envelope, exitCode
}
func taskObservationErrorMessage(operation observationOperation, caller context.Context, err error) string {
	envelope, _ := projectTaskObservationError(operation, nil, caller, err)
	if envelope.Error == nil {
		return "Task observation failed."
	}
	return envelope.Error.Message
}
func taskObservationFailureMessage(code string) string {
	switch code {
	case "target_not_found":
		return "Workflow Task could not be found."
	case "unavailable":
		return "Task observation is unavailable."
	case "timeout":
		return "Task observation timed out."
	case "interrupted":
		return "Task observation was interrupted."
	default:
		return "Task observation failed."
	}
}
func projectObservationQuestion(question serverapi.ObservationQuestion, answerSessionID string, nodeKey *string) (observationJSONOutcome, error) {
	var id, text string
	suggestions := make([]string, 0)
	var accessTargets []observationJSONAccessTarget
	var recommendation *int
	switch {
	case question.Ask != nil:
		id, text, suggestions, recommendation = string(question.Ask.ToolCallID), question.Ask.Question, append(suggestions, question.Ask.Suggestions...), question.Ask.RecommendedOptionIndex
	case question.Approval != nil:
		id, text = string(question.Approval.ToolCallID), question.Approval.Question
		suggestions = make([]string, 0, len(question.Approval.Options))
		for _, option := range question.Approval.Options {
			suggestions = append(suggestions, tui.ApprovalDecisionLabel(option.Decision))
		}
		if len(question.Approval.AccessTargets) > 0 {
			text = clientui.FormatFileAccessApprovalMarkdown(question.Approval.AccessTargets)
			accessTargets = make([]observationJSONAccessTarget, 0, len(question.Approval.AccessTargets))
			for _, target := range question.Approval.AccessTargets {
				accessTargets = append(accessTargets, observationJSONAccessTarget{
					RequestedPath: target.RequestedPath,
					ResolvedPath:  target.ResolvedPath,
				})
			}
		}
	default:
		return nil, errors.New("question outcome has no question payload")
	}
	return observationJSONQuestion{
		observationJSONKind: observationJSONKind{Kind: "question"}, QuestionID: id, Text: text, Suggestions: suggestions,
		AccessTargets: accessTargets, RecommendedOptionIndex: recommendation,
		AnswerTarget: observationJSONAnswerTarget{SessionID: &answerSessionID}, NodeKey: nodeKey,
	}, nil
}
func projectRunWatchJSON(response *promptpb.LiveWatchSuccess) (observationJSONEnvelope, int, error) {
	target := observationTargetSession(response.SessionId)
	switch selected := response.Outcome.Outcome.(type) {
	case *promptpb.LiveWatchOutcome_Question:
		question, err := protoapi.ObservationQuestionFromProto(selected.Question)
		if err != nil {
			return observationJSONEnvelope{}, 1, err
		}
		outcome, err := projectObservationQuestion(question, response.SessionId, nil)
		if err != nil {
			return observationJSONEnvelope{}, 1, err
		}
		return observationJSONEnvelope{Status: "success", Target: target, Outcomes: []observationJSONOutcome{outcome}}, 0, nil
	case *promptpb.LiveWatchOutcome_FinalAnswer:
		return observationJSONEnvelope{Status: "success", Target: target, Outcomes: []observationJSONOutcome{
			observationJSONFinalAnswer{
				observationJSONKind: observationJSONKind{Kind: "final_answer"},
				Result:              selected.FinalAnswer.Result,
				SessionName:         selected.FinalAnswer.SessionName,
				DurationMS:          textutil.Value(selected.FinalAnswer.Duration.AsDuration().Milliseconds()),
			},
		}}, 0, nil
	case *promptpb.LiveWatchOutcome_NoFinalResult:
		return observationJSONEnvelope{Status: "success", Target: target, Outcomes: []observationJSONOutcome{
			observationJSONFinalAnswer{observationJSONKind: observationJSONKind{Kind: "final_answer"}},
		}}, 0, nil
	case *promptpb.LiveWatchOutcome_ExecutionError, *promptpb.LiveWatchOutcome_Interrupted:
		failure := response.Outcome.GetExecutionError()
		interrupted := response.Outcome.GetInterrupted() != nil
		if interrupted {
			failure = response.Outcome.GetInterrupted()
		}
		outcome := projectFailure(interrupted, failure.Reason, failure.Diagnostic, nil, nil, nil)
		if interrupted {
			return observationJSONEnvelope{Status: "interrupted", Target: target, Outcomes: []observationJSONOutcome{outcome}}, 130, nil
		}
		return observationJSONEnvelope{Status: "error", Target: target, Outcomes: []observationJSONOutcome{outcome}}, 1, nil
	default:
		return observationJSONEnvelope{}, 1, fmt.Errorf("unknown live watch outcome %T", selected)
	}
}
func projectRunWaitJSON(targetSessionID string, result *runtimepb.LiveWaitSuccess, err error, caller context.Context) (observationJSONEnvelope, int) {
	if errors.Is(err, serverapi.ErrRuntimeNoFinalAnswer) {
		return observationJSONEnvelope{
			Status: "success", Target: observationSessionErrorTarget(targetSessionID, err),
			Outcomes: []observationJSONOutcome{observationJSONFinalAnswer{
				observationJSONKind: observationJSONKind{Kind: "final_answer"},
			}},
		}, 0
	}
	if err != nil {
		return projectObservationError(observationOperationRunWait, observationSessionErrorTarget(targetSessionID, err), caller, err)
	}
	return observationJSONEnvelope{
		Status: "success", Target: observationTargetSession(result.SessionId),
		Outcomes: []observationJSONOutcome{observationJSONFinalAnswer{
			observationJSONKind: observationJSONKind{Kind: "final_answer"},
			Result:              textutil.Value(result.GetAssistantFinalAnswer().GetResult()), SessionName: result.SessionName,
			DurationMS: textutil.Value(result.Duration.AsDuration().Milliseconds()),
		}},
	}, 0
}
func emitRunWaitJSON(w io.Writer, target string, result *runtimepb.LiveWaitSuccess, err error, caller context.Context, closeFn func() error) int {
	envelope, code := projectRunWaitJSON(target, result, err, caller)
	return emitObservationJSONWithCleanup(w, envelope, code, nil, closeFn)
}
func projectTaskObservationJSON(targetTaskID string, response *taskpb.ObserveSuccess) (observationJSONEnvelope, int, error) {
	outcomes := make([]observationJSONOutcome, 0, len(response.Outcomes))
	status, exitCode := "success", 0
	for _, observed := range response.Outcomes {
		switch selected := observed.Outcome.(type) {
		case *taskpb.ObserveOutcome_Done:
			outcomes = append(outcomes, observationJSONTaskDone{observationJSONKind: observationJSONKind{Kind: "task_done"}})
		case *taskpb.ObserveOutcome_Question:
			detail := selected.Question
			question, err := protoapi.ObservationQuestionFromProto(detail.Question)
			if err != nil {
				return observationJSONEnvelope{}, 1, err
			}
			var outcome observationJSONOutcome
			switch {
			case question.Ask != nil:
				outcome, err = projectObservationQuestion(question, question.Ask.SessionID.String(), detail.NodeKey)
			case question.Approval != nil:
				outcome, err = projectObservationQuestion(question, question.Approval.SessionID.String(), detail.NodeKey)
			default:
				err = errors.New("question outcome has no question payload")
			}
			if err != nil {
				return observationJSONEnvelope{}, 1, err
			}
			outcomes = append(outcomes, outcome)
		case *taskpb.ObserveOutcome_ExecutionError, *taskpb.ObserveOutcome_Interrupted:
			interrupted := observed.GetInterrupted() != nil
			detail := observed.GetExecutionError()
			if interrupted {
				detail = observed.GetInterrupted()
			}
			outcomes = append(outcomes, projectFailure(interrupted, detail.Failure.Reason, detail.Failure.Diagnostic, detail.SessionId, detail.ScriptPath, detail.NodeKey))
			if !interrupted {
				status, exitCode = "error", 1
			} else if exitCode == 0 {
				status, exitCode = "interrupted", 130
			}
		case *taskpb.ObserveOutcome_WorkflowTransitionApproval:
			snapshot := selected.WorkflowTransitionApproval.GetApprovalSnapshot()
			if snapshot == nil {
				return observationJSONEnvelope{}, 1, errors.New("workflow transition approval outcome has no snapshot")
			}
			targetNodes := make([]observationJSONWorkflowNode, 0, len(snapshot.Targets))
			for _, target := range snapshot.Targets {
				targetNodes = append(targetNodes, observationJSONWorkflowNode{Name: target.DisplayName, Key: target.Key})
			}
			outputValues := make(map[string]string, len(snapshot.OutputValues))
			for _, output := range snapshot.OutputValues {
				outputValues[output.Name] = output.Value
			}
			outcomes = append(outcomes, observationJSONWorkflowTransitionApproval{
				observationJSONKind: observationJSONKind{Kind: "workflow_transition_approval"},
				TransitionKey:       snapshot.TransitionKey,
				SourceNode: observationJSONWorkflowNode{
					Name: snapshot.SourceNodeDisplayName, Key: snapshot.SourceNodeKey,
				},
				TargetNodes: targetNodes, OutputValues: outputValues,
				Commentary: snapshot.Commentary,
				ChoiceAvailable: snapshot.ChoiceAvailability ==
					taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_AVAILABLE,
			})
		default:
			return observationJSONEnvelope{}, 1, errors.New("task observation outcome is required")
		}
	}
	return observationJSONEnvelope{Status: status, Target: observationTargetTask(targetTaskID), Outcomes: outcomes}, exitCode, nil
}
func projectFailure(interrupted bool, reason string, diagnostic, sessionID, scriptPath, nodeKey *string) observationJSONOutcome {
	if interrupted {
		return observationJSONInterrupted{observationJSONKind: observationJSONKind{Kind: "interrupted"}, Reason: reason, Diagnostic: diagnostic, SessionID: sessionID, ScriptPath: scriptPath, NodeKey: nodeKey}
	}
	return observationJSONExecutionError{observationJSONKind: observationJSONKind{Kind: "execution_error"}, Reason: reason, Diagnostic: diagnostic, SessionID: sessionID, ScriptPath: scriptPath, NodeKey: nodeKey}
}
func projectObservationError(operation observationOperation, target observationJSONTarget, caller context.Context, err error) (observationJSONEnvelope, int) {
	code := "runtime"
	var invalidResponse *client.InvalidResponseError
	switch {
	case errors.As(err, &invalidResponse):
		code = "invalid_response"
	case errors.Is(err, serverapi.ErrStreamUnavailable), errors.Is(err, serverapi.ErrStreamFailed),
		errors.Is(err, serverapi.ErrStreamGap), errors.Is(err, serverapi.ErrRuntimeUnavailable),
		errors.Is(err, serverapi.ErrProjectUnavailable):
		code = "unavailable"
	case caller != nil && caller.Err() != nil && errors.Is(caller.Err(), context.Canceled):
		code = "interrupted"
	case operation == observationOperationRunWait && caller != nil && caller.Err() == nil && errors.Is(err, context.Canceled):
		return observationJSONEnvelope{
			Status: "interrupted", Target: target,
			Outcomes: []observationJSONOutcome{observationJSONInterrupted{
				observationJSONKind: observationJSONKind{Kind: "interrupted"}, Reason: runErrorMessage(err),
			}},
		}, 130
	case errors.Is(err, context.DeadlineExceeded):
		code = "timeout"
	case errors.Is(err, serverapi.ErrWorkflowTaskNotFound), errors.Is(err, serverapi.ErrProjectNotFound), errors.Is(err, sql.ErrNoRows):
		code = "target_not_found"
	case errors.Is(err, serverapi.ErrRuntimeNoActiveRun):
		code = "no_active_execution"
	}
	exitCode := 1
	if code == "interrupted" {
		exitCode = 130
	}
	return observationJSONEnvelope{
		Status: "error", Target: target,
		Error: &observationJSONError{Code: code, Message: runErrorMessage(err)},
	}, exitCode
}
func emitObservationError(w io.Writer, operation observationOperation, target observationJSONTarget, caller context.Context, err error, warnings []string, closeFn func() error) int {
	envelope, code := projectObservationError(operation, target, caller, err)
	return emitObservationJSONWithCleanup(w, envelope, code, warnings, closeFn)
}
