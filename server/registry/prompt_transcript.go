package registry

import (
	"core/server/runtimeview"
	"core/shared/protoapi"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
)

type pendingPromptEventType uint8

const (
	pendingPromptEventPending pendingPromptEventType = iota + 1
	pendingPromptEventResolved
)

func publishPendingPrompt(feed *sessionFeedSequencer, sessionID string, snapshot runtimeview.PendingPromptSnapshot, eventType pendingPromptEventType) {
	if feed == nil {
		return
	}
	prompt, err := transcriptPendingPromptFromSnapshot(sessionID, snapshot, eventType)
	if err != nil {
		panic(err)
	}
	feed.Publish([]*transcriptpb.Event{{Payload: &transcriptpb.Event_Prompt{Prompt: prompt}}})
}

func transcriptPendingPromptFromSnapshot(sessionID string, snapshot runtimeview.PendingPromptSnapshot, eventType pendingPromptEventType) (*transcriptpb.Prompt, error) {
	result := &transcriptpb.Prompt{Status: transcriptpb.PromptStatus_PROMPT_STATUS_PENDING}
	if eventType == pendingPromptEventResolved {
		result.Status = transcriptpb.PromptStatus_PROMPT_STATUS_RESOLVED
	}
	prompt, err := snapshot.Observation(runtimeids.SessionIdentity{ID: runtimeids.SessionIDFromProto(sessionID)})
	if err != nil {
		return nil, err
	}
	if prompt.Approval != nil {
		approval, err := protoapi.ApprovalFromPendingApproval(*prompt.Approval)
		if err != nil {
			return nil, err
		}
		result.Prompt = &transcriptpb.Prompt_Approval{Approval: approval}
	} else {
		question, err := protoapi.QuestionFromPendingAsk(*prompt.Ask)
		if err != nil {
			return nil, err
		}
		result.Prompt = &transcriptpb.Prompt_Question{Question: question}
		if eventType == pendingPromptEventPending {
			result.QuestionBatchNotificationId = snapshot.QuestionBatchNotificationID
		}
	}
	return result, nil
}
