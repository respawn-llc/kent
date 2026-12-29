package worktreecontract

import (
	"core/shared/pathutil"
)

// SanitizeBranchSuggestion returns no suggestion when the title has no letters or digits.
func SanitizeBranchSuggestion(raw string) *string {
	return pathutil.NormalizedStem(raw)
}
