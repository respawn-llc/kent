package runtime

import (
	"errors"
	"fmt"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

func (out *outputReducer) publish(message llm.Message) error {
	out.activity = workflowPostCompletionMessageActivity(message)
	return out.record(out.appendMessageRaw(out.stepID(), message, steeringMessageEventDefault, nil, nil))
}

func (out *outputReducer) Approval(commentary string) error {
	return out.publish(llm.Message{Role: llm.RoleUser, Content: &commentary})
}

func userShellResultMessage(command, output string) *llm.Message {
	return &llm.Message{
		Role: llm.RoleUser, MessageType: textutil.Value(llm.MessageTypeUserShellCommand),
		Content:        textutil.Value(fmt.Sprintf("User ran a shell command:\n<command>%s</command>\n%s", command, output)),
		CompactContent: &command,
	}
}

func (out *outputReducer) UserShellResult(command, output string, source runtimeids.QueueItemID) error {
	out.activity = workflowPostCompletionDurableActivity
	return out.record(out.appendMessageRaw(out.stepID(), *userShellResultMessage(command, output), steeringMessageEventDefault, nil, &source))
}

func (out *outputReducer) Interruption() error {
	return out.publish(llm.Message{
		Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeInterruption),
		Content: textutil.Value(interruptMessage),
	})
}

func (out *outputReducer) ModelFeedback(text string) error {
	return out.publish(llm.Message{
		Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeErrorFeedback), Content: &text,
	})
}

func (out *outputReducer) CompactionReminder(text string) error {
	return out.publish(llm.Message{
		Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeCompactionSoonReminder), Content: &text,
	})
}

func (out *outputReducer) BackgroundNotice(event BackgroundShellEvent) error {
	return out.publish(backgroundShellDeveloperNotice(event))
}

func (out *outputReducer) GoalNudge(goal session.GoalState) error {
	return out.publish(goalNudgeMessage(goal, out.transcriptWorkingDir()))
}

func (out *outputReducer) PersistedGoalNotice(kind GoalNoticeKind, goal *session.GoalState) error {
	message, err := goalNoticeMessage(kind, goal)
	if err != nil {
		return err
	}
	return out.publish(message)
}

func finalAnswerToolCalls(calls []llm.ToolCall) llm.Message {
	return llm.Message{
		Role: llm.RoleAssistant, Phase: textutil.Value(llm.MessagePhaseCommentary), ToolCalls: calls,
	}
}

func (out *outputReducer) FinalAnswerToolCalls(calls []llm.ToolCall) error {
	out.activity = workflowPostCompletionDurableActivity
	return out.record(out.appendMessageRaw(out.stepID(), finalAnswerToolCalls(calls), steeringMessageEventNone, nil, nil))
}

func (out *outputReducer) MetaContext(context steering.Context) error {
	message := llm.Message{
		Role: llm.RoleDeveloper, MessageType: context.Kind, SourcePath: context.SourcePath,
		Content: context.Content, CompactContent: context.CompactContent, WorktreeContext: context.Worktree,
	}
	if context.Kind == nil {
		return errors.New("meta context kind is required")
	}
	switch *context.Kind {
	case llm.MessageTypeSessionRebind, llm.MessageTypeErrorFeedback, llm.MessageTypeGoal:
		// One-shot reminders share the startup projection with persistent slots.
	default:
		if _, ok := classifyMetaContextMessage(message); !ok {
			return errors.New("invalid meta context")
		}
	}
	return out.publish(message)
}

func contextPayload(message llm.Message) steering.Context {
	return steering.Context{
		Kind: message.MessageType, Content: message.Content, CompactContent: message.CompactContent,
		SourcePath: message.SourcePath, Worktree: message.WorktreeContext,
	}
}

func contextIntents(messages []llm.Message, warnings []string) []steeringIntent {
	intents := make([]steeringIntent, 0, len(messages))
	warning := strings.TrimSpace(strings.Join(warnings, "\n"))
	if len(messages) == 0 && warning != "" {
		return []steeringIntent{steering.SkillWarning[*outputReducer](nil, warning)}
	}
	for i, message := range messages {
		payload := contextPayload(message)
		if i == len(messages)-1 && warning != "" {
			intents = append(intents, steering.SkillWarning[*outputReducer](&payload, warning))
		} else {
			intents = append(intents, steering.MetaContext[*outputReducer](payload))
		}
	}
	return intents
}

func (out *outputReducer) local(entry storedLocalEntry) error {
	receipt, _, err := out.appendPersistedLocalEntryRecordRaw(out.stepID(), entry, nil)
	return out.record(receipt, err)
}

func (out *outputReducer) OperatorFeedback(text string, condensed *string) error {
	return out.local(storedLocalEntry{
		Role: string(transcript.EntryRoleDeveloperErrorFeedback), Text: text, CondensedText: condensed,
	})
}

func (out *outputReducer) ClientFeedback(feedback OperatorFeedback) error {
	var role transcript.EntryRole
	switch feedback.Kind {
	case FeedbackCommandInfo:
		role = transcript.EntryRoleSystem
	case FeedbackCommandError:
		role = "error"
	case FeedbackRuntimeError:
		role = transcript.EntryRoleDeveloperErrorFeedback
	default:
		return fmt.Errorf("invalid operator feedback kind %d", feedback.Kind)
	}
	return out.local(storedLocalEntry{
		Role: string(role), Text: feedback.Text, Visibility: transcript.EntryVisibilityAuto,
		NoticeID: &feedback.NoticeID,
	})
}

func (out *outputReducer) SkillWarning(final *steering.Context, text string) error {
	// Only the final context write acknowledges delivery, even if the diagnostic fails.
	if final != nil {
		if err := out.MetaContext(*final); err != nil {
			return err
		}
	}
	_, _, err := out.appendPersistedLocalEntryRecordRaw(out.stepID(), storedLocalEntry{
		Visibility: transcript.EntryVisibilityOngoing, Role: string(transcript.EntryRoleWarning), Text: text,
	}, nil)
	return err
}

func (out *outputReducer) ReasoningTrace(text string, duration *int64, identity *TranscriptReasoningTraceIdentity) error {
	receipt, _, err := out.appendPersistedLocalEntryRecordRaw(out.stepID(), storedLocalEntry{
		Visibility: transcript.EntryVisibilityDetail, Role: string(transcript.EntryRoleReasoning), Text: text, DurationMs: duration,
	}, identity)
	return out.record(receipt, err)
}

func (out *outputReducer) ReasoningOmission(count int) error {
	return out.local(storedLocalEntry{
		Visibility: transcript.EntryVisibilityOngoing, Role: string(transcript.EntryRoleWarning),
		ReasoningOmission: &transcript.ReasoningOmissionNotice{Count: count},
	})
}

func (out *outputReducer) ProviderModelMismatch(requested string, served string) error {
	visibility := transcript.EntryVisibilityDetail
	if out.cfg.Debug {
		visibility = transcript.EntryVisibilityOngoing
	}
	return out.local(storedLocalEntry{
		Visibility: visibility, Role: string(transcript.EntryRoleWarning),
		ProviderModelMismatch: &transcript.ProviderModelMismatchNotice{RequestedModel: requested, ServedModel: served},
	})
}

func (out *outputReducer) ConnectionFallback(notice *config.ConnectionReplacement, refusal *llmerrors.ProviderRefusal) error {
	role := transcript.EntryRoleSystem
	if notice == nil {
		role = transcript.EntryRoleWarning
	}
	return out.local(storedLocalEntry{
		Visibility: transcript.EntryVisibilityOngoing, Role: string(role), ConnectionFallback: notice, ProviderRefusal: refusal,
	})
}

func (out *outputReducer) ProviderFailure(detail string, failure transcript.ProviderFailure) error {
	return out.local(storedLocalEntry{
		Visibility: transcript.EntryVisibilityAuto, Role: string(transcript.EntryRoleDeveloperErrorFeedback), Text: detail,
		ConnectionsUnavailable: failure.Unavailable, ProviderRefusal: failure.Refusal,
	})
}
