package app

import (
	"context"
	"errors"

	"core/shared/clientui"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"google.golang.org/protobuf/proto"

	tea "github.com/charmbracelet/bubbletea"
)

type transcriptPromptAnswerer struct {
	ctx                   context.Context
	control               promptBatchAnswerer
	connectionOutcomeSink func(error)
}

type promptBatchAnswerer interface {
	AnswerPromptBatch(context.Context, *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error)
}

type activePromptAnswerDelivery struct {
	cancel context.CancelFunc
}

type promptAnswerDeliveryResultMsg struct {
	delivery *activePromptAnswerDelivery
	outcome  promptpb.AnswerBatchOutcome
	err      error
}

func newTranscriptPromptAnswerer(ctx context.Context, control promptBatchAnswerer) *transcriptPromptAnswerer {
	if ctx == nil || control == nil {
		return nil
	}
	return &transcriptPromptAnswerer{
		ctx: ctx, control: control,
	}
}

func (a *transcriptPromptAnswerer) withConnectionOutcomeSink(sink func(error)) *transcriptPromptAnswerer {
	if a == nil {
		return nil
	}
	copy := *a
	copy.connectionOutcomeSink = sink
	return &copy
}

func (a *transcriptPromptAnswerer) event(prompt *transcriptpb.Prompt) askEvent {
	return askEvent{prompt: cloneTranscriptPromptForAsk(prompt)}
}

func (a *transcriptPromptAnswerer) delivery(
	prompt *transcriptpb.Prompt,
	answer clientui.PromptAnswer,
	answerErr error,
) (*activePromptAnswerDelivery, tea.Cmd, error) {
	if a == nil || a.ctx == nil || a.control == nil {
		return nil, nil, errors.New("prompt answer delivery is unavailable")
	}
	submit, err := a.submitter(prompt, answer, answerErr)
	if err != nil {
		return nil, nil, err
	}
	deliveryCtx, cancel := context.WithCancel(a.ctx)
	active := &activePromptAnswerDelivery{cancel: cancel}
	return active, func() tea.Msg {
		result := promptAnswerDeliveryResultMsg{delivery: active, err: context.Cause(deliveryCtx)}
		if result.err == nil {
			result.outcome, result.err = submit(deliveryCtx)
			if a.connectionOutcomeSink != nil {
				a.connectionOutcomeSink(result.err)
			}
		}
		return result
	}, nil
}

func (a *transcriptPromptAnswerer) submitter(
	prompt *transcriptpb.Prompt,
	answer clientui.PromptAnswer,
	answerErr error,
) (func(context.Context) (promptpb.AnswerBatchOutcome, error), error) {
	sessionID, err := runtimeids.ParseSessionID(transcriptPromptSessionID(prompt))
	if err != nil {
		return nil, errors.New("prompt answer session id is required")
	}
	stepID := transcriptPromptStepID(prompt)
	if _, err := runtimeids.StepIDFromProto(stepID); err != nil {
		return nil, errors.New("prompt answer step id is required")
	}
	entry := &promptpb.AnswerBatchEntry{ToolCallId: transcriptPromptToolCallID(prompt)}
	if entry.ToolCallId == "" {
		return nil, errors.New("prompt answer tool call id is required")
	}
	switch {
	case answerErr != nil:
		entry.Answer = &promptpb.AnswerBatchEntry_Declined{Declined: &promptpb.Declined{}}
	case transcriptPromptIsApproval(prompt) && answer.Approval != nil:
		decision, err := protoapi.ApprovalDecisionToProto(answer.Approval.Decision)
		if err != nil {
			return nil, err
		}
		entry.Answer = &promptpb.AnswerBatchEntry_ApprovalAnswer{ApprovalAnswer: &promptpb.ApprovalAnswer{
			Decision:   decision,
			Commentary: textutil.OptionalExactString(answer.Approval.Commentary),
		}}
	case transcriptPromptIsApproval(prompt):
		return nil, errors.New("approval response is required")
	case answer.Approval != nil:
		return nil, errors.New("question response cannot carry approval answer")
	default:
		question := &promptpb.QuestionAnswer{Freeform: textutil.OptionalExactString(answer.FreeformAnswer)}
		if answer.SelectedOptionNumber != nil {
			selected, err := protoapi.Int32(*answer.SelectedOptionNumber, "selected_option_number")
			if err != nil {
				return nil, err
			}
			question.SelectedOptionNumber = &selected
		}
		entry.Answer = &promptpb.AnswerBatchEntry_QuestionAnswer{QuestionAnswer: question}
	}
	request := &promptpb.AnswerBatchRequest{
		SessionId: protoapi.SessionSelectorToProto(sessionID),
		StepId:    stepID,
		Entries:   []*promptpb.AnswerBatchEntry{entry},
	}
	return func(ctx context.Context) (promptpb.AnswerBatchOutcome, error) {
		response, err := a.control.AnswerPromptBatch(ctx, request)
		if err != nil {
			return promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_UNSPECIFIED, err
		}
		return response.Results[0].Outcome, nil
	}, nil
}

func (d *activePromptAnswerDelivery) cancelPending() {
	if d != nil {
		d.cancel()
	}
}

func cloneTranscriptPromptForAsk(prompt *transcriptpb.Prompt) *transcriptpb.Prompt {
	return proto.CloneOf(prompt)
}
