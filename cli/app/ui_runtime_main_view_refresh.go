package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"strings"
	"time"

	"core/cli/app/internal/runtimeattach"
	"core/cli/tui"
	"core/shared/clientui"

	tea "github.com/charmbracelet/bubbletea"
)

type runtimeMainViewCandidateClient interface {
	fetchMainView() (*runtimepb.MainView, error)
}

func readMainViewCandidate(client clientui.RuntimeClient) (*runtimepb.MainView, error) {
	if candidate, ok := client.(runtimeMainViewCandidateClient); ok {
		return candidate.fetchMainView()
	}
	return client.RefreshMainView()
}

func (m *uiModel) readReplacementDormancy(replacement *ongoingReplacementObservation) tea.Cmd {
	if !m.hasRuntimeClient() {
		return nil
	}
	client, scope := m.runtimeClient(), m.observationScope
	return func() tea.Msg {
		view, err := readMainViewCandidate(client)
		return runtimeDormancyReadMsg{scope: scope, replacement: replacement, view: view, err: err}
	}
}

func (m *uiModel) startRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || !m.hasRuntimeClient() {
		return nil
	}
	if m.runtimeMainViewBusy {
		m.runtimeMainViewPendingSet = true
		return nil
	}
	m.runtimeMainViewToken++
	token := m.runtimeMainViewToken
	scope, replacement := m.observationScope, m.ongoingRehydration.replacement
	client := m.runtimeClient()
	m.runtimeMainViewBusy = true
	return func() tea.Msg {
		view, err := readMainViewCandidate(client)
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
	if m == nil || msg.token != m.runtimeMainViewToken || !m.isCurrentObservation(msg.scope) {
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
	canonical := msg.view
	if client, ok := m.runtimeClient().(*sessionRuntimeClient); ok {
		canonical = client.mergeMainViewCandidate(
			msg.view,
			runtimeTupleIngressAuthoritativeSnapshot,
		).view
	}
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
	if !m.isCurrentObservation(msg.scope) {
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
	candidate := runtimeTupleFromMainView(msg.view)
	canonical := msg.view
	if client, ok := m.runtimeClient().(*sessionRuntimeClient); ok {
		canonical = client.mergeRuntimeTuple(candidate, runtimeTupleIngressAuthoritativeSnapshot).view
	}
	if !runtimeTupleMatchesView(candidate, canonical) {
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
