package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"strings"
	"time"

	"core/cli/app/internal/runtimeattach"
	"core/cli/tui"

	tea "github.com/charmbracelet/bubbletea"
)

func (m *uiModel) readReplacementDormancy(replacement *ongoingReplacementObservation) tea.Cmd {
	client, scope := m.sessionRuntime, m.observationScope
	if client == nil {
		return nil
	}
	dispatchVersion := client.activityVersion()
	return func() tea.Msg {
		view, err := client.fetchMainView()
		return runtimeDormancyReadMsg{scope: scope, replacement: replacement, dispatchVersion: dispatchVersion, view: view, err: err}
	}
}

func (m *uiModel) startRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || m.sessionRuntime == nil {
		return nil
	}
	if m.runtimeMainViewBusy {
		m.runtimeMainViewPendingSet = true
		return nil
	}
	m.runtimeMainViewToken++
	token := m.runtimeMainViewToken
	scope, replacement := m.observationScope, m.ongoingRehydration.replacement
	client := m.sessionRuntime
	m.runtimeMainViewBusy = true
	return func() tea.Msg {
		view, err := client.fetchMainView()
		return runtimeMainViewRefreshedMsg{
			token: token, scope: scope, replacement: replacement, view: view, err: err,
		}
	}
}

func (m *uiModel) drainPendingRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || m.runtimeMainViewBusy {
		return nil
	}
	if !m.runtimeMainViewPendingSet {
		return nil
	}
	m.runtimeMainViewPendingSet = false
	return m.startRuntimeMainViewRefresh()
}

func (m *uiModel) handleRuntimeMainViewRefreshed(msg runtimeMainViewRefreshedMsg) tea.Cmd {
	if m == nil || m.sessionRuntime == nil || msg.token != m.runtimeMainViewToken || !m.isCurrentObservation(msg.scope) {
		return nil
	}
	m.runtimeMainViewBusy = false
	m.observeRuntimeRequestResult(msg.err)
	if msg.err != nil {
		if runtimeattach.IsRuntimeConnectionError(msg.err) ||
			(runtimeattach.IsRuntimeTimeoutError(msg.err) && m.runtimeDisconnectStatusVisible()) {
			return tea.Tick(transcriptSubscriptionRetryDelay, func(time.Time) tea.Msg {
				return runtimeMainViewRetryMsg{token: msg.token, scope: msg.scope}
			})
		}
		return tea.Batch(m.drainPendingRuntimeMainViewRefresh(), m.runtimeMainViewErrorNotice(msg.err))
	}
	if msg.view.GetSession().GetSessionId() != m.currentRuntimeSessionID() {
		return m.drainPendingRuntimeMainViewRefresh()
	}
	canonical := m.sessionRuntime.mergeMainViewCandidate(msg.view, runtimeTupleIngressAuthoritativeSnapshot).view
	applyCmd := m.applyRuntimeMainViewState(canonical)
	if runtimeTupleMatchesView(runtimeTupleFromMainView(msg.view), canonical) &&
		canonical.GetSession().GetSessionId() == m.currentRuntimeSessionID() {
		if !m.isDormantSessionView(canonical) && m.dormantTurnBaseline == initialDormantTurnBaseline {
			m.dormantTurnBaseline = noDormantTurnBaseline
		} else if m.isDormantSessionView(canonical) {
			if m.ongoingRehydration.replacement != nil {
				m.offerDormantBaseline(msg.replacement, canonical.Version)
			} else if msg.replacement == nil && m.turnStatus == nil {
				m.dormantTurnBaseline = initialDormantTurnBaseline
			}
		}
	}
	return sequenceCmds(applyCmd, m.applyRuntimeSessionMetadata(canonical.Session), m.drainPendingRuntimeMainViewRefresh())
}

func (m *uiModel) runtimeMainViewErrorNotice(err error) tea.Cmd {
	return m.sendTransientStatusWithNoticeID(
		"Runtime state refresh failed: "+runtimeattach.FormatSubmissionError(err),
		uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "",
	)
}

func (m *uiModel) isDormantSessionView(view *runtimepb.MainView) bool {
	id := view.GetSession().GetSessionId()
	return id != "" && id == m.currentRuntimeSessionID() &&
		view.GetActivity().GetState() == runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE
}

func (m *uiModel) handleReplacementDormancy(msg runtimeDormancyReadMsg) tea.Cmd {
	if m.sessionRuntime == nil || !m.isCurrentObservation(msg.scope) {
		return nil
	}
	m.observeRuntimeRequestResult(msg.err)
	if msg.err != nil {
		if runtimeattach.IsRuntimeConnectionError(msg.err) {
			return nil
		}
		return m.runtimeMainViewErrorNotice(msg.err)
	}
	if msg.replacement != m.ongoingRehydration.replacement || !m.isDormantSessionView(msg.view) {
		return nil
	}
	canonical := m.sessionRuntime.admitDormantActivity(runtimeTupleFromMainView(msg.view), msg.dispatchVersion)
	if canonical == nil {
		return nil
	}
	m.offerDormantBaseline(msg.replacement, canonical.Version)
	return m.applyTranscriptRuntimeReadModelUpdate(runtimeTupleMergeResult{view: canonical, project: true})
}

func (m *uiModel) applyRuntimeSessionMetadata(session *runtimepb.SessionView) tea.Cmd {
	if m == nil {
		return nil
	}
	previousSessionID := strings.TrimSpace(m.currentRuntimeSessionID())
	nextSessionID := strings.TrimSpace(session.SessionId)
	if nextSessionID != "" {
		m.setKnownSessionTarget(nextSessionID)
	}
	m.sessionName = session.SessionName
	if previousSessionID == "" || previousSessionID == nextSessionID {
		return nil
	}
	rollbackCmd := m.discardRollbackStateForSessionReplacement()
	cancelCmd := m.cancelPendingDetailTranscriptRequest()
	m.detailTranscript.reset()
	resetCmd := m.forwardToView(tui.ResetDetailTranscriptMsg{})
	loadCmd := m.loadDetailTranscriptPageCmd(m.detailTranscript.requestedPageForDetailEntry())
	return sequenceCmds(rollbackCmd, cancelCmd, resetCmd, loadCmd)
}
