package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"core/shared/llmerrors"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	"core/shared/protocol"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/textutil"
)

func liveErrorSelector(request runtimeids.SessionSelector, err error) string {
	var target *serverapi.SessionTargetError
	if errors.As(err, &target) {
		if identity := target.Projection(); identity != nil {
			return identity.String()
		}
		if id := target.SessionID(); id != nil {
			return id.String()
		}
	}
	return request.String()
}

type runJSONResult struct {
	Outcome     observationJSONOutcome `json:"outcome,omitempty"`
	Status      string                 `json:"status"`
	Result      string                 `json:"result,omitempty"`
	SessionID   *string                `json:"session_id,omitempty"`
	SessionName *string                `json:"session_name,omitempty"`
	ContinueID  *string                `json:"continue_id,omitempty"`
	ContinueCmd *string                `json:"continue_command,omitempty"`
	Warnings    []string               `json:"warnings,omitempty"`
	DurationMS  int64                  `json:"duration_ms"`
	Error       *runJSONError          `json:"error,omitempty"`
}

type runJSONError struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	AttemptedDepth *int   `json:"attempted_depth,omitempty"`
	MaxDepth       *int   `json:"max_depth,omitempty"`
}

type runOutputMode string

const (
	runOutputModeFinalText runOutputMode = "final-text"
	runOutputModeJSON      runOutputMode = "json"
)

func parseRunOutputMode(raw string) (runOutputMode, error) {
	switch runOutputMode(strings.TrimSpace(raw)) {
	case runOutputModeFinalText:
		return runOutputModeFinalText, nil
	case runOutputModeJSON:
		return runOutputModeJSON, nil
	default:
		return "", fmt.Errorf("invalid --output-mode value %q", raw)
	}
}

func runErrorMessage(err error) string {
	if errors.Is(err, serverapi.ErrRunProgressOverflow) {
		return "Run progress fell behind. The run can continue independently."
	}
	if errors.Is(err, serverapi.ErrRuntimeWatchPromptsExcluded) {
		return "Run watch found pending prompts, but every one is excluded by the selected filters."
	}
	var target *serverapi.SessionTargetError
	if errors.Is(err, serverapi.ErrRuntimeUnavailable) && errors.As(err, &target) && target.SessionID() == nil {
		return "The Session does not exist; it may have been deleted."
	}
	var selection *serverapi.RunSelectionRejectedError
	if errors.As(err, &selection) {
		switch selection.Reason {
		case chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_THINKING_UNAVAILABLE:
			return "The requested Thinking value is unavailable for this agent and model. Choose a supported value from the session settings."
		case chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_AGENT_LOCKED:
			return "This session's agent is locked. Continue without changing the agent, or start a new session with the requested agent."
		case chatsettingspb.MutationRejectionReason_MUTATION_REJECTION_REASON_AGENT_UNAVAILABLE:
			return "The requested agent is unavailable. Choose an available configured agent."
		default:
			return "The Run selection could not be applied. Check the selected agent, model, and Thinking value."
		}
	}
	var policy *protocol.SubagentLaunchPolicyError
	if errors.As(err, &policy) {
		return policy.Error()
	}
	var denied *serverapi.SubagentLaunchDeniedError
	if errors.As(err, &denied) {
		target := ""
		if denied.Target != nil {
			target = strings.TrimSpace(*denied.Target)
		}
		switch denied.Kind {
		case serverapi.SubagentLaunchDenialTargetMissing:
			if len(denied.AvailableRoles) > 0 {
				return fmt.Sprintf("subagent role %q is unavailable; available roles: %s", target, strings.Join(denied.AvailableRoles, ", "))
			}
			return fmt.Sprintf("subagent role %q is unavailable", target)
		case serverapi.SubagentLaunchDenialNotCallable:
			return "Calling this subagent was explicitly disabled by the user, use another fitting role described in a developer reminder, proceed without using subagents, or if subagent launch was requested explicitly by the user, ask them how to proceed"
		case serverapi.SubagentLaunchDenialCallerMissing:
			return fmt.Sprintf("The calling Kent session could not be found; it may have been deleted. Diagnostics: %v", err)
		case serverapi.SubagentLaunchDenialParentMissing:
			return "the parent session no longer exists"
		default:
			return "the subagent launch request is invalid"
		}
	}
	if message := llmerrors.UserFacingError(err); message != "" {
		return message
	}
	return err.Error()
}

func runErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, serverapi.ErrRunProgressOverflow) {
		return "progress_overflow"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "interrupted"
	}
	var selection *serverapi.RunSelectionRejectedError
	if errors.As(err, &selection) {
		return "selection_rejected"
	}
	var denied *serverapi.SubagentLaunchDeniedError
	if errors.As(err, &denied) {
		return "subagent_denied"
	}
	var policy *protocol.SubagentLaunchPolicyError
	if errors.As(err, &policy) && policy.Kind == protocol.SubagentLaunchPolicyMaxDepthExceeded {
		return "subagent_max_depth_exceeded"
	}
	return "runtime"
}

func newRunJSONError(err error) *runJSONError {
	if err == nil {
		return nil
	}
	result := &runJSONError{
		Code:    runErrorCode(err),
		Message: runErrorMessage(err),
	}
	var policy *protocol.SubagentLaunchPolicyError
	if !errors.As(err, &policy) || policy.Kind != protocol.SubagentLaunchPolicyMaxDepthExceeded {
		return result
	}
	result.AttemptedDepth = textutil.Pointer(policy.AttemptedDepth)
	result.MaxDepth = textutil.Pointer(policy.MaxDepth)
	return result
}

func emitRunJSON(v runJSONResult) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(os.Stderr, "failed to encode JSON output: %v\n", err)
	}
}

func emitRunUsageError(mode runOutputMode, message string) {
	if mode == runOutputModeJSON {
		emitRunJSON(runJSONResult{
			Status: "error",
			Error:  &runJSONError{Code: "usage", Message: message},
		})
		return
	}
	_, _ = fmt.Fprintln(os.Stderr, message)
}

func emitRunFinalText(w io.Writer, warnings []string, result string, continueHint string) {
	if w == nil {
		return
	}
	emitWarnings(w, warnings)
	trimmedResult := strings.TrimRight(result, "\n")
	trimmedHint := strings.TrimSpace(continueHint)
	switch {
	case trimmedResult != "" && trimmedHint != "":
		_, _ = fmt.Fprintf(w, "%s\n\n%s\n", trimmedResult, trimmedHint)
	case trimmedResult != "":
		_, _ = fmt.Fprintln(w, trimmedResult)
	case trimmedHint != "":
		_, _ = fmt.Fprintln(w, trimmedHint)
	}
}

func emitWarnings(w io.Writer, warnings []string) {
	if w == nil || len(warnings) == 0 {
		return
	}
	for _, warning := range warnings {
		trimmed := strings.TrimSpace(warning)
		if trimmed == "" {
			continue
		}
		_, _ = fmt.Fprintln(w, trimmed)
	}
	_, _ = fmt.Fprintln(w)
}

func inferRunOutputMode(args []string) runOutputMode {
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		switch {
		case arg == "--output-mode" || arg == "-output-mode":
			if i+1 >= len(args) {
				return runOutputModeFinalText
			}
			if mode, err := parseRunOutputMode(args[i+1]); err == nil {
				return mode
			}
			return runOutputModeFinalText
		case strings.HasPrefix(arg, "--output-mode="):
			if mode, err := parseRunOutputMode(strings.TrimPrefix(arg, "--output-mode=")); err == nil {
				return mode
			}
			return runOutputModeFinalText
		case strings.HasPrefix(arg, "-output-mode="):
			if mode, err := parseRunOutputMode(strings.TrimPrefix(arg, "-output-mode=")); err == nil {
				return mode
			}
			return runOutputModeFinalText
		}
	}
	return runOutputModeFinalText
}
