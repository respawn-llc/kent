package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"strings"
	"time"

	"core/cli/app/internal/runtimeattach"
	"core/cli/tui"

	tea "github.com/charmbracelet/bubbletea"
)

type runtimeMainViewCandidateClient interface {
	fetchMainView() (*runtimepb.MainView, error)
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
	cutover := m.ongoingRehydration.refreshAtCutover
	dormantBaseline := cutover != nil && token == *cutover
	client := m.runtimeClient()
	m.runtimeMainViewBusy = true
	return func() tea.Msg {
		var (
			view *runtimepb.MainView
			err  error
		)
		if candidateClient, ok := client.(runtimeMainViewCandidateClient); ok {
			view, err = candidateClient.fetchMainView()
		} else {
			view, err = client.RefreshMainView()
		}
		return runtimeMainViewRefreshedMsg{
			token:           token,
			view:            view,
			err:             err,
			dormantBaseline: dormantBaseline,
		}
	}
}

func (m *uiModel) drainPendingRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || m.runtimeMainViewBusy {
		return nil
	}
	if cutover := m.ongoingRehydration.refreshAtCutover; cutover != nil && *cutover == m.runtimeMainViewToken+1 {
		return m.startRuntimeMainViewRefresh()
	}
	if !m.runtimeMainViewPendingSet {
		return nil
	}
	m.runtimeMainViewPendingSet = false
	return m.startRuntimeMainViewRefresh()
}

func (m *uiModel) handleRuntimeMainViewRefreshed(msg runtimeMainViewRefreshedMsg) tea.Cmd {
	if m == nil || msg.token != m.runtimeMainViewToken {
		return nil
	}
	m.runtimeMainViewBusy = false
	if msg.dormantBaseline {
		cutover := m.ongoingRehydration.refreshAtCutover
		if cutover == nil || *cutover != msg.token {
			return m.drainPendingRuntimeMainViewRefresh()
		}
		if msg.err == nil {
			m.observeRuntimeRequestResult(nil)
			return m.admitDormantBaselineRefresh(msg.view)
		}
	}
	if msg.err != nil {
		m.observeRuntimeRequestResult(msg.err)
		if !msg.dormantBaseline && m.runtimeDisconnectStatusVisible() &&
			(runtimeattach.IsRuntimeConnectionError(msg.err) || runtimeattach.IsRuntimeTimeoutError(msg.err)) {
			return tea.Tick(transcriptSubscriptionRetryDelay, func(time.Time) tea.Msg {
				return runtimeMainViewRetryMsg{token: msg.token}
			})
		}
		return tea.Batch(
			m.drainPendingRuntimeMainViewRefresh(),
			m.sendTransientStatusWithNoticeID(
				"Runtime state refresh failed: "+runtimeattach.FormatSubmissionError(msg.err),
				uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "",
			),
		)
	}
	m.observeRuntimeRequestResult(nil)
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
		switch {
		case canonical.GetActivity().GetState() != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE &&
			m.dormantTurnBaseline == initialDormantTurnBaseline:
			m.dormantTurnBaseline = noDormantTurnBaseline
		case canonical.GetActivity().GetState() == runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE &&
			m.ongoingRehydration.refreshAtCutover == nil && m.turnStatus == nil:
			m.dormantTurnBaseline = initialDormantTurnBaseline
		}
	}
	return sequenceCmds(applyCmd, m.applyRuntimeSessionMetadata(canonical.Session), m.drainPendingRuntimeMainViewRefresh())
}

func (m *uiModel) admitDormantBaselineRefresh(view *runtimepb.MainView) tea.Cmd {
	if view.GetActivity().GetState() != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE ||
		view.GetSession().GetSessionId() != m.currentRuntimeSessionID() {
		return m.drainPendingRuntimeMainViewRefresh()
	}
	candidate := runtimeTupleFromMainView(view)
	canonical := view
	if client, ok := m.runtimeClient().(*sessionRuntimeClient); ok {
		canonical = client.mergeRuntimeTuple(candidate, runtimeTupleIngressAuthoritativeSnapshot).view
	}
	if !runtimeTupleMatchesView(candidate, canonical) {
		return m.drainPendingRuntimeMainViewRefresh()
	}
	m.dormantTurnBaseline = replacementDormantTurnBaseline
	cmd := m.applyTranscriptRuntimeReadModelUpdate(runtimeTupleMergeResult{view: canonical, project: true})
	return sequenceCmds(cmd, m.drainPendingRuntimeMainViewRefresh())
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
