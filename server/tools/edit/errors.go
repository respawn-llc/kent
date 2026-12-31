package edit

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"core/server/tools"
	"core/shared/textutil"
)

func editErrorResult(c tools.Call, err error) tools.Result {
	if errors.Is(err, tools.ErrForeignManagedWorktreeEdit) {
		return tools.ErrorResult(c, tools.ForeignManagedWorktreeEditDeniedMessage)
	}
	result := editResult(c, "Edit failed: "+strings.TrimSpace(err.Error()))
	result.IsError = true
	return result
}

func editFileAccessFailure(outcome tools.FileAccessOutcome) error {
	path := strings.TrimSpace(outcome.Request.RequestedPath)
	switch outcome.Kind {
	case tools.FileAccessDeniedForeignManagedWorktree:
		return tools.ErrForeignManagedWorktreeEdit
	case tools.FileAccessDeniedByPathPolicy:
		if outcome.PathDeny == nil {
			return fmt.Errorf("file access path-deny outcome has no match")
		}
		return fmt.Errorf("no file edit permission for %s. %s", path, outcome.PathDeny.Message)
	case tools.FileAccessDeniedOutsideWorkspace:
		return fmt.Errorf("no file edit permission for %s. edit target outside workspace", path)
	case tools.FileAccessDeniedByUser:
		presentation := tools.DenialCommentaryPresentation{Commentary: outcome.Commentary}
		return errors.New(presentation.Append(fmt.Sprintf("user denied the edit for %s.", path)))
	case tools.FileAccessApprovalFailed:
		if outcome.Cause == nil {
			return fmt.Errorf("file edit approval failed for %s.", path)
		}
		return fmt.Errorf("file edit approval failed for %s. %s", path, outcome.Cause)
	case tools.FileAccessPolicyFailed:
		if outcome.Cause == nil {
			return fmt.Errorf("file access policy failed for %s.", path)
		}
		return outcome.Cause
	default:
		return fmt.Errorf("unexpected file access outcome %d for %s.", outcome.Kind, path)
	}
}

func editResult(c tools.Call, message string) tools.Result {
	body, _ := json.Marshal(message)
	return tools.Result{
		CallID: c.ID, Name: c.Name, Output: body, Summary: textutil.Value(message),
	}
}
