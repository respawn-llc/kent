package serverapi

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"core/shared/runtimeids"
)

type presentedSessionRetargetError struct {
	Message string
	Cause   error
}

func (e *presentedSessionRetargetError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *presentedSessionRetargetError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func PresentSessionRetargetFailure(commandName string, cause error, projectID func(string) string) error {
	if cause == nil {
		return nil
	}
	var retargetErr *SessionRetargetError
	if !errors.As(cause, &retargetErr) {
		return cause
	}
	return &presentedSessionRetargetError{
		Message: sessionRetargetFailureText(commandName, cause, projectID),
		Cause:   cause,
	}
}

func SessionRetargetFailureText(commandName string, cause error) string {
	return sessionRetargetFailureText(commandName, cause, func(id string) string { return id })
}

func sessionRetargetFailureText(commandName string, cause error, projectID func(string) string) string {
	if cause == nil {
		return ""
	}
	var retargetErr *SessionRetargetError
	if !errors.As(cause, &retargetErr) {
		return cause.Error()
	}
	id := runtimeids.SessionIDFromProto(retargetErr.SessionID)
	selector := (runtimeids.SessionIdentity{ID: id, ShortID: retargetErr.ShortID}).String()
	sourceProject := projectID(retargetErr.SourceProject.ID)
	details := fmt.Sprintf(
		"Session %s in source Project %q (%s); target path %q.",
		selector,
		retargetErr.SourceProject.Name,
		sourceProject,
		retargetErr.TargetRoot,
	)
	if retargetErr.Reason == SessionRetargetWorkflowOwned && len(retargetErr.WorkflowTaskIDs) > 0 {
		taskIDs := append([]string(nil), retargetErr.WorkflowTaskIDs...)
		sort.Strings(taskIDs)
		details += fmt.Sprintf(" Owning Workflow Task IDs: %s.", strings.Join(taskIDs, ", "))
	}
	guidance := ""
	switch retargetErr.Reason {
	case SessionRetargetWorkflowOwned:
		guidance = "Moving across projects during workflow makes no sense: the task would stay stuck in the old project"
	case SessionRetargetTargetProjectRequired, SessionRetargetTargetProjectConflict:
		guidance = fmt.Sprintf(
			"Run `%s` to see Project keys. Choose a Project attached to the target path and substitute its key in: %s",
			ShellCommand(commandName, "project", "list"),
			ShellCommand(commandName, "rebind", "--project", "<project>", selector, retargetErr.TargetRoot),
		)
		if retargetErr.Reason == SessionRetargetTargetProjectRequired {
			guidance += fmt.Sprintf(
				"\nTo keep the source Project, attach the path first: %s\nThen rebind: %s",
				ShellCommand(commandName, "attach", "--project", sourceProject, retargetErr.TargetRoot),
				ShellCommand(commandName, "rebind", selector, retargetErr.TargetRoot),
			)
		}
	}
	if guidance == "" {
		return cause.Error() + "\n" + details
	}
	return cause.Error() + "\n" + details + "\n" + guidance
}

func ShellCommand(args ...string) string {
	if len(args) == 0 {
		return ""
	}
	parts := make([]string, 0, len(args))
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuote(value string) string {
	if value != "" && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:@%+,", r))
	}) < 0 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
