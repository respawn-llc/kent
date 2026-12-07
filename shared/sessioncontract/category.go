package sessioncontract

import "fmt"

type SessionCategory string

const (
	SessionCategoryMain     SessionCategory = "main"
	SessionCategorySubagent SessionCategory = "subagent"
)

// SessionGroup is the operator-facing status group of a cataloged Session.
type SessionGroup string

const (
	SessionGroupNeedsAttention SessionGroup = "needs_attention"
	SessionGroupActive         SessionGroup = "active"
	SessionGroupInactive       SessionGroup = "inactive"
)

func ParseSessionCategory(raw string) (SessionCategory, error) {
	category := SessionCategory(raw)
	switch category {
	case SessionCategoryMain, SessionCategorySubagent:
		return category, nil
	default:
		return "", fmt.Errorf("invalid session category %q", raw)
	}
}
