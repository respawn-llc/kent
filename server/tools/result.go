package tools

import (
	"encoding/json"

	"core/shared/textutil"
)

func ErrorResult(c Call, msg string) Result {
	body, _ := json.Marshal(map[string]string{"error": msg})
	return Result{
		CallID: c.ID, Name: c.Name, Output: body, IsError: true,
		Summary: textutil.OptionalExactString(msg),
	}
}
