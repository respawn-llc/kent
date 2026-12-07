package runtime

import (
	"errors"
	"fmt"
	"strings"

	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/clientui"
	"core/shared/textutil"
)

func (e *Engine) SteerWorktreeTransitionFailure(outcome clientui.WorktreeTransitionOutcome) error {
	if err := outcome.ValidateSourceDiagnostic(); err != nil {
		return fmt.Errorf("validate worktree transition outcome: %w", err)
	}
	if outcome.State != clientui.WorktreeTransitionFailed {
		return errors.New("failed worktree transition outcome is required")
	}
	diagnostic := strings.TrimSpace(outcome.Failure.Diagnostic)
	if selector := outcome.Failure.SelectorError; selector != nil {
		diagnostic = fmt.Sprintf("selector %q did not resolve to one available Worktree; choose an exact Worktree ID or path", selector.Input)
	}
	return e.steerRuntime(steerMessagesWithPersistenceIntent(steeringPriorityNormal, steeringMessageEventDefault, true, []llm.Message{{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeErrorFeedback),
		Content: textutil.Value(fmt.Sprintf(
			"Scheduled worktree %s transition %s failed: %s",
			outcome.Transition,
			outcome.OperationID.String(),
			diagnostic,
		)),
	}}))
}

func (e *Engine) materializePendingWorktreeReminder(stepID string) error {
	state := e.store.Meta().WorktreeReminder
	if state == nil {
		return nil
	}
	activeItems := e.transcriptRuntimeState().SnapshotItems()
	if state.Mode == session.WorktreeReminderModeExit {
		// A new generation in the main workspace has no worktree context to exit.
		if _, ok := latestActiveMetaContextForSlot(activeItems, metaContextKindWorktree); !ok {
			return nil
		}
	}
	messages, err := e.worktreeSwitchMessages(state)
	if err != nil {
		return err
	}
	_, err = e.steerNewMetaContext(stepID, messages, activeItems)
	return err
}

func (e *Engine) worktreeSwitchMessages(state *session.WorktreeReminderState) ([]llm.Message, error) {
	if state == nil {
		return nil, nil
	}
	metaResult, err := e.activeMetaContextBuilder(e.currentModel(), e.cfg.SkillPolicy).Build(metaContextBuildOptions{
		WorktreeReminder: state, WorktreePromptKind: prompts.WorktreePromptSwitch,
	})
	if err != nil {
		return nil, err
	}
	return append(metaResult.Worktree, metaResult.WorktreeExit...), nil
}

type worktreeTransitionDeliveryError struct{ error }

func (*worktreeTransitionDeliveryError) WorktreeTransitionApplied() {}

func worktreeTargetChanged(previous, current *session.WorktreeReminderState) bool {
	return current != nil && (previous == nil || !session.WorktreeReminderTargetEqual(*previous, *current))
}

func (e *Engine) steerWorktreeTransitionRaw(previous *session.WorktreeReminderState) error {
	current := e.store.Meta().WorktreeReminder
	if !worktreeTargetChanged(previous, current) {
		return nil
	}
	messages, err := e.worktreeSwitchMessages(current)
	if err == nil {
		err = e.steerOrdered(sessionSteeringProvenance(), steerMessagesWithPersistenceIntent(
			steeringPriorityRuntimeContext, steeringMessageEventDefault, true, messages,
		))
	}
	if err != nil {
		return &worktreeTransitionDeliveryError{err}
	}
	return nil
}

// The caller holds dormant Session admission and has already applied the target.
func SteerPersistedWorktreeTransition(store *session.Store, previous *session.WorktreeReminderState) error {
	engine, err := newPersistedSteeringEngine(store)
	if err != nil {
		return &worktreeTransitionDeliveryError{err}
	}
	recent, err := engine.eventLog.ReadRecentRecords(1)
	if err != nil {
		return &worktreeTransitionDeliveryError{err}
	}
	if len(recent.Records) == 0 {
		return nil
	}
	return engine.steerWorktreeTransitionRaw(previous)
}
