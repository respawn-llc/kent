package app

import (
	"fmt"

	"core/cli/app/internal/lifecyclehook"

	tea "github.com/charmbracelet/bubbletea"
)

type uiDispatchedEventMsg struct {
	source          *uiEventDispatcher
	event           ongoingTranscriptEvent
	issue           *lifecycleHookIssue
	attention       *sessionAttentionEvent
	attentionClosed bool
	issuesClosed    bool
}

type uiEventDispatcher struct {
	attentionEvents       <-chan sessionAttentionEvent
	transcriptEvents      <-chan ongoingTranscriptEvent
	initialHistoryPending bool
	lifecycleHookIssues   <-chan lifecycleHookIssue
	lifecycleHookDone     <-chan struct{}
	observationDone       <-chan struct{}
	transcriptOutstanding bool
	heldTranscript        *ongoingTranscriptEvent
}

func newUIEventDispatcher(transcriptEvents <-chan ongoingTranscriptEvent) *uiEventDispatcher {
	return &uiEventDispatcher{transcriptEvents: transcriptEvents}
}

func (d *uiEventDispatcher) waitSideEvents() tea.Cmd {
	if d == nil || (d.lifecycleHookIssues == nil && d.attentionEvents == nil) {
		return nil
	}
	issues, attentionEvents := d.lifecycleHookIssues, d.attentionEvents
	return func() tea.Msg {
		select {
		case <-d.observationDone:
			return nil
		case <-d.lifecycleHookDone:
			return uiDispatchedEventMsg{source: d, issuesClosed: true}
		case attention, ok := <-attentionEvents:
			if !ok {
				return uiDispatchedEventMsg{source: d, attentionClosed: true}
			}
			return uiDispatchedEventMsg{source: d, attention: &attention}
		case issue, ok := <-issues:
			if !ok {
				return uiDispatchedEventMsg{source: d, issuesClosed: true}
			}
			return uiDispatchedEventMsg{source: d, issue: &issue}
		}
	}
}

func (m *uiModel) armTranscriptDispatch() tea.Cmd {
	d := m.eventDispatcher
	if d == nil || d.transcriptOutstanding || m.exitAction != UIActionNone {
		return nil
	}
	if d.heldTranscript != nil {
		if m.ongoingTranscriptBelowMinimum() {
			return nil
		}
		event := *d.heldTranscript
		d.transcriptOutstanding = true
		return func() tea.Msg { return uiDispatchedEventMsg{source: d, event: event} }
	}
	events := d.transcriptEvents
	if events == nil {
		return nil
	}
	d.transcriptOutstanding = true
	return func() tea.Msg {
		select {
		case <-d.observationDone:
			return nil
		case event, ok := <-events:
			if !ok {
				event = ongoingTranscriptEvent{Kind: ongoingTranscriptEventClosed}
			}
			return uiDispatchedEventMsg{source: d, event: event}
		}
	}
}

func (d *uiEventDispatcher) hasHeldHydration() bool {
	return d != nil && d.heldTranscript != nil && d.heldTranscript.Message.GetEvent().GetHydration() != nil
}

func (m *uiModel) reduceDispatchedEvent(message tea.Msg) uiFeatureUpdateResult {
	dispatched, ok := message.(uiDispatchedEventMsg)
	if !ok {
		return uiFeatureUpdateResult{}
	}
	if dispatched.source != m.eventDispatcher {
		return handledUIFeatureUpdate(m, nil)
	}
	if dispatched.attentionClosed {
		m.eventDispatcher.attentionEvents = nil
		return handledUIFeatureUpdate(m, m.eventDispatcher.waitSideEvents())
	}
	if dispatched.issuesClosed {
		m.eventDispatcher.lifecycleHookIssues = nil
		m.eventDispatcher.lifecycleHookDone = nil
		return handledUIFeatureUpdate(m, m.eventDispatcher.waitSideEvents())
	}
	if dispatched.attention != nil {
		event := dispatched.attention
		if event.turnEnd != nil {
			if m.turnQueueHook != nil {
				m.turnQueueHook.OnSessionTurnEnd(event.turnEnd.AssistantContent)
			}
			return handledUIFeatureUpdate(m, m.eventDispatcher.waitSideEvents())
		}
		message := "Session naming failed"
		if event.err != nil {
			m.logf("attention.subscription.failed err=%q", event.err.Error())
			message = "Session notifications stopped"
		} else if event.failure != nil {
			m.logf("session.naming.failed session_id=%q cause=%q", event.failure.SessionId, event.failure.Error.GetCause())
		}
		cmd := m.sendTransientStatusWithNoticeID(message, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
		return handledUIFeatureUpdate(m, tea.Batch(m.batchWithNativeOngoingRepaint(cmd), m.eventDispatcher.waitSideEvents()))
	}
	if dispatched.issue != nil {
		issue := *dispatched.issue
		var message string
		switch detail := issue.Detail.(type) {
		case lifecyclehook.ProcessIssue:
			m.logf(
				"lifecycle_hook.issue count=%d category=%q err=%q stderr=%q",
				issue.Count,
				detail.Category,
				detail.Cause,
				detail.Stderr,
			)
			message = fmt.Sprintf("Lifecycle hook failed: %v", detail.Cause)
			if issue.Count > 1 {
				message = fmt.Sprintf("%d lifecycle hooks failed; latest: %v", issue.Count, detail.Cause)
			}
		case lifecyclehook.ObservationIssue:
			m.logf(
				"lifecycle_hook.observation_issue count=%d fact=%q err=%q",
				issue.Count,
				detail.Fact,
				detail.Cause,
			)
			message = fmt.Sprintf("Lifecycle hook context rejected: %v", detail.Cause)
			if issue.Count > 1 {
				message = fmt.Sprintf("%d lifecycle issues; latest context rejection: %v", issue.Count, detail.Cause)
			}
		default:
			panic(fmt.Sprintf("unknown lifecycle issue detail %T", issue.Detail))
		}
		cmd := m.sendTransientStatusWithNoticeID(
			message,
			uiStatusNoticeError,
			transientStatusDuration,
			uiStatusNoticeReplace,
			"",
		)
		m.layout().syncViewport()
		return handledUIFeatureUpdate(
			m,
			tea.Batch(m.batchWithNativeOngoingRepaint(cmd), m.eventDispatcher.waitSideEvents()),
		)
	}
	if dispatched.event.Kind == ongoingTranscriptEventClosed {
		m.eventDispatcher.transcriptEvents = nil
	}
	m.eventDispatcher.transcriptOutstanding = false
	m.eventDispatcher.heldTranscript = nil
	if dispatched.event.Kind == ongoingTranscriptEventMessage && m.ongoingTranscriptBelowMinimum() {
		m.eventDispatcher.heldTranscript = &dispatched.event
		return handledUIFeatureUpdate(m, nil)
	}
	result := m.reduceOngoingMessage(dispatched.event)
	return handledUIFeatureUpdate(result.model, result.cmd)
}
