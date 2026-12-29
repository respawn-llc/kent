package serverapi

import (
	"time"

	"core/shared/clientui"
	"core/shared/runtimeids"
)

type ObservationQuestion struct {
	Ask      *clientui.PendingAsk      `json:"ask,omitempty"`
	Approval *clientui.PendingApproval `json:"approval,omitempty"`
}

func (q ObservationQuestion) StepID() runtimeids.StepID {
	if q.Ask != nil {
		return q.Ask.StepID
	}
	return q.Approval.StepID
}

func (q ObservationQuestion) order() (time.Time, runtimeids.ToolCallID) {
	if q.Ask != nil {
		return q.Ask.CreatedAt, q.Ask.ToolCallID
	}
	return q.Approval.CreatedAt, q.Approval.ToolCallID
}

func (q ObservationQuestion) Earliest(other *ObservationQuestion) *ObservationQuestion {
	if other == nil {
		return &q
	}
	at, id := q.order()
	otherAt, otherID := other.order()
	if PendingPromptPrecedes(at, id, otherAt, otherID) {
		return &q
	}
	return other
}

// PendingPromptPrecedes orders actionable prompts for both Watch and the Session catalog.
func PendingPromptPrecedes(at time.Time, id runtimeids.ToolCallID, otherAt time.Time, otherID runtimeids.ToolCallID) bool {
	return at.Before(otherAt) || (at.Equal(otherAt) && id < otherID)
}
