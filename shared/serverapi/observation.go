package serverapi

import (
	"sort"
	"time"

	"core/shared/clientui"
)

type ObservationQuestion struct {
	Ask      *clientui.PendingAsk      `json:"ask,omitempty"`
	Approval *clientui.PendingApproval `json:"approval,omitempty"`
}

type PendingPromptObservation struct {
	ID        string
	CreatedAt time.Time
	Question  ObservationQuestion
}

// PendingPromptPrecedes is the ordering of actionable prompts in observations.
func PendingPromptPrecedes(leftTime time.Time, leftID string, rightTime time.Time, rightID string) bool {
	if !leftTime.Equal(rightTime) {
		return leftTime.Before(rightTime)
	}
	return leftID < rightID
}

func FirstPendingPromptObservation(
	asks []clientui.PendingAsk,
	approvals []clientui.PendingApproval,
) (PendingPromptObservation, bool) {
	prompts := make([]PendingPromptObservation, 0, len(asks)+len(approvals))
	for index := range asks {
		prompts = append(prompts, PendingPromptObservation{
			ID: string(asks[index].ToolCallID), CreatedAt: asks[index].CreatedAt,
			Question: ObservationQuestion{Ask: &asks[index]},
		})
	}
	for index := range approvals {
		prompts = append(prompts, PendingPromptObservation{
			ID: string(approvals[index].ToolCallID), CreatedAt: approvals[index].CreatedAt,
			Question: ObservationQuestion{Approval: &approvals[index]},
		})
	}
	sort.SliceStable(prompts, func(i, j int) bool {
		return PendingPromptPrecedes(prompts[i].CreatedAt, prompts[i].ID, prompts[j].CreatedAt, prompts[j].ID)
	})
	if len(prompts) == 0 {
		return PendingPromptObservation{}, false
	}
	return prompts[0], true
}
