package app

import (
	"context"

	"core/shared/clientui"
	"core/shared/runtimeids"

	tea "github.com/charmbracelet/bubbletea"
)

type sessionObservationLoadedMsg struct {
	scope       context.Context
	sessionID   runtimeids.SessionID
	plan        sessionLaunchPlan
	observation *runtimeLaunchPlan
	err         error
}

func (m *uiModel) applyNewSessionActionDone(msg newSessionActionDoneMsg) tea.Cmd {
	if msg.origin != m {
		return nil
	}
	m.pendingNewChatActions--
	if m.exitAction != UIActionNone {
		return nil
	}
	m.observeRuntimeRequestResult(msg.err)
	var cmds []tea.Cmd
	if msg.err != nil {
		if msg.submittedText != nil {
			m.inputController().restoreSubmittedTextIntoInput(*msg.submittedText)
		}
		cmds = append(cmds, m.sendTransientStatusWithNoticeID(msg.err.Error(), uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
	}
	if msg.diagnostic != nil {
		cmds = append(cmds, m.acceptedSubmissionDiagnosticCmd(msg.diagnostic))
	}
	if msg.session != nil {
		if m.currentRuntimeSessionID() == msg.session.SessionId {
			return tea.Batch(append(cmds, m.reconcileSpinnerTicking(false))...)
		}
		if m.drafts != nil && m.currentRuntimeSessionID() != msg.session.SessionId {
			m.drafts = newUIDraftPersistence(m.drafts.client, nil)
		}
		m.stopSessionObservation()
		m.setKnownSessionTarget(msg.session.SessionId)
		m.sessionSettings = nil
		m.sessionSettingsErr = nil
		m.sessionObservationErr = nil
		m.resetPendingWorkRefreshScope(m.presentationTarget.(uiKnownSessionTarget).id)
		m.reconcileMissingPromptRecoveryScope()
		m.runtimeActivityProjection = nil
		m.runtimeLifecycle.Run = clientui.IdleRunLifecycle()
		m.sessionExecutionTarget = nil
		m.eventDispatcher = newUIEventDispatcher(nil)
		m.ongoingTranscript = nil
		m.runtimeMainViewToken++
		m.runtimeMainViewBusy = false
		m.runtimeMainViewPendingSet = false
		cmds = append(cmds, m.resetSessionTranscriptPresentation())
		cmds = append(cmds, m.observeAdoptedSessionCmd())
	}
	cmds = append(cmds, m.reconcileSpinnerTicking(false))
	return tea.Batch(cmds...)
}

func (m *uiModel) stopSessionObservation() {
	m.sessionRuntime = nil
	m.runtimeConnectionEvents = nil
	if m.stopAttention != nil {
		m.stopAttention()
		m.stopAttention = nil
	}
	if m.cancelObservation != nil {
		m.cancelObservation()
		m.cancelObservation = nil
	}
	if m.sessionObservation != nil {
		m.sessionObservation.Close()
		m.sessionObservation = nil
	}
}

func (m *uiModel) isCurrentObservation(scope context.Context) bool {
	return scope == m.observationScope && (scope == nil || scope.Err() == nil)
}

func (m *uiModel) observeAdoptedSessionCmd() tea.Cmd {
	if m.observeSession == nil {
		return nil
	}
	m.sessionObservationErr = nil
	id := m.presentationTarget.(uiKnownSessionTarget).id
	parent := m.observationContext
	if parent == nil {
		parent = context.Background()
	}
	scope, cancel := context.WithCancel(parent)
	m.observationScope = scope
	m.cancelObservation = cancel
	observe := m.observeSession
	return func() tea.Msg {
		plan, observation, err := observe(scope, id)
		return sessionObservationLoadedMsg{
			scope: scope, sessionID: id, plan: plan, observation: observation, err: err,
		}
	}
}

func (m *uiModel) sessionObservationLoading() bool {
	return m.cancelObservation != nil && m.sessionRuntime == nil
}

func (m *uiModel) applySessionObservationLoaded(msg sessionObservationLoadedMsg) tea.Cmd {
	if msg.scope.Err() != nil || m.exitAction != UIActionNone || m.currentRuntimeSessionID() != msg.sessionID.String() {
		msg.observation.Close()
		return nil
	}
	if msg.err != nil {
		msg.observation.Close()
		m.stopSessionObservation()
		m.sessionObservationErr = msg.err
		m.observeRuntimeRequestResult(msg.err)
		return tea.Batch(
			m.agentSettingsFailureNotice(msg.err, uiAgentPickerLoad),
			m.reconcileSpinnerTicking(false),
		)
	}
	m.sessionObservationErr = nil
	m.sessionObservation = msg.observation
	m.observeRuntimeRequestResult(nil)
	return m.installSessionObservation(msg.observation.Wiring, msg.plan)
}

func (m *uiModel) installSessionObservation(wiring *runtimeWiring, plan sessionLaunchPlan) tea.Cmd {
	m.sessionSettingsErr = plan.ChatSettingsErr
	if plan.ChatSettings != nil {
		m.applyChatSettingsProjection(plan.ChatSettings)
		if m.agentPicker != nil && m.agentPicker.selectedRole == nil {
			m.focusCurrentAgent()
		}
	}
	m.sessionRuntime = wiring.runtimeClient
	m.eventDispatcher = wiring.eventDispatcher
	if m.observationScope != nil {
		m.eventDispatcher.observationDone = m.observationScope.Done()
	}
	m.eventDispatcher.lifecycleHookIssues = wiring.lifecycleHookIssues
	m.eventDispatcher.lifecycleHookDone = wiring.lifecycleHookDone
	if wiring.attentionNotifications != nil {
		m.eventDispatcher.attentionEvents, m.stopAttention = startSessionAttentionEvents(m.observationScope, m.currentRuntimeSessionID(), wiring.attentionNotifications)
	}
	m.requestOngoingOpen = wiring.requestTranscriptOpen
	m.turnQueueHook = wiring.turnQueueHook
	events := make(chan runtimeConnectionStateChangedMsg, 1)
	m.runtimeConnectionEvents = events
	m.promptAnswers = wiring.promptAnswers.withConnectionOutcomeSink(func(err error) {
		enqueueRuntimeConnectionStateChange(events, err)
	})
	m.promptAttention = wiring.promptAttention
	if m.terminalFocus.Known() {
		if m.terminalFocus.FocusedForAttention() {
			wiring.terminalFocus.MarkFocused()
		} else {
			wiring.terminalFocus.MarkBlurred()
		}
	}
	m.terminalFocus = wiring.terminalFocus
	m.statusConfig = plan.StatusConfig
	client := m.sessionRuntime
	m.ongoingTranscript = newOngoingTranscriptController(m.ongoingSurface, m.ongoingFrameInput, client.admitTranscriptMessageState, m.applyPreparedTranscriptState)
	// The replacement controller starts owned. Sync it to the current terminal
	// before the transcript wait starts, or a fast history page is painted at
	// the fallback size and the first real WindowSize erases it.
	ownershipCmd := m.adoptOngoingTranscriptOwnership()
	var settingsNotice tea.Cmd
	if m.sessionSettingsErr != nil {
		settingsNotice = m.agentSettingsFailureNotice(m.sessionSettingsErr, uiAgentPickerLoad)
	}
	return tea.Batch(ownershipCmd, m.startSessionObservationLoads(), settingsNotice)
}

func (m *uiModel) startSessionObservationLoads() tea.Cmd {
	if m.eventDispatcher != nil && m.eventDispatcher.transcriptEvents != nil {
		m.eventDispatcher.initialHistoryPending = true
	}
	return tea.Batch(
		m.reconcileSpinnerTicking(false),
		m.eventDispatcher.waitSideEvents(),
		m.armTranscriptDispatch(),
		waitRuntimeConnectionStateChange(m.runtimeConnectionEvents, m.observationScope),
		m.loadPromptHistoryCmd(),
		m.startRuntimeMainViewRefresh(),
	)
}
