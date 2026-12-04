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
			token: token,
			view:  view,
			err:   err,
		}
	}
}

func (m *uiModel) drainPendingRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || !m.runtimeMainViewPendingSet || m.runtimeMainViewBusy {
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
	if msg.err != nil {
		m.observeRuntimeRequestResult(msg.err)
		if m.runtimeDisconnectStatusVisible() &&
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
	admission := runtimeTupleMergeResult{decision: runtimeTupleApply, view: msg.view}
	if client, ok := m.runtimeClient().(*sessionRuntimeClient); ok {
		admission = client.mergeMainViewCandidate(
			msg.view,
			runtimeTupleIngressAuthoritativeSnapshot,
		)
	}
	canonical := admission.view
	applyCmd := m.applyRuntimeMainViewState(canonical)
	var dormantCmd tea.Cmd
	if canonical.GetSession().GetSessionId() == m.currentRuntimeSessionID() && admission.decision.admitsActivity() {
		if canonical.GetActivity().GetState() == runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
			if m.ongoingTranscript == nil || !m.ongoingTranscript.hydrated {
				dormantCmd = m.reconcilePreparedTranscriptPrompts(nil, nil)
				m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, programStatusDormant)
			}
		} else if e := m.programStatus; e != nil && e.pending == programStatusDormant {
			e.pending = programStatusNotDue
		}
	}
	return sequenceCmds(applyCmd, dormantCmd, m.applyRuntimeSessionMetadata(canonical.Session), m.drainPendingRuntimeMainViewRefresh())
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
