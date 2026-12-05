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

type runtimeMainViewRecovery struct {
	transcript *ongoingTranscriptController
}

type runtimeMainViewRequest struct {
	recovery *runtimeMainViewRecovery
}

func (m *uiModel) startReopenMainViewRefresh() tea.Cmd {
	recovery := &runtimeMainViewRecovery{transcript: m.ongoingTranscript}
	m.ongoingRehydration.recovery = recovery
	return m.requestRuntimeMainView(runtimeMainViewRequest{recovery: recovery})
}

func (m *uiModel) acceptsRuntimeMainView(request runtimeMainViewRequest) bool {
	recovery := request.recovery
	return recovery == nil || (!m.ongoingRehydration.closed && recovery == m.ongoingRehydration.recovery &&
		recovery.transcript == m.ongoingTranscript && !recovery.transcript.hydrated)
}

func (m *uiModel) startRuntimeMainViewRefresh() tea.Cmd {
	return m.requestRuntimeMainView(runtimeMainViewRequest{})
}

func (m *uiModel) requestRuntimeMainView(request runtimeMainViewRequest) tea.Cmd {
	if m == nil || !m.hasRuntimeClient() || !m.acceptsRuntimeMainView(request) {
		return nil
	}
	if m.runtimeMainViewBusy {
		if pending := m.runtimeMainViewPending; pending == nil || pending.recovery != nil {
			m.runtimeMainViewPending = &request
		}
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
			token:   token,
			request: request,
			view:    view,
			err:     err,
		}
	}
}

func (m *uiModel) drainPendingRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || m.runtimeMainViewPending == nil || m.runtimeMainViewBusy {
		return nil
	}
	request := *m.runtimeMainViewPending
	m.runtimeMainViewPending = nil
	return m.requestRuntimeMainView(request)
}

func (m *uiModel) handleRuntimeMainViewRefreshed(msg runtimeMainViewRefreshedMsg) tea.Cmd {
	if m == nil || msg.token != m.runtimeMainViewToken {
		return nil
	}
	m.runtimeMainViewBusy = false
	if !m.acceptsRuntimeMainView(msg.request) {
		return m.drainPendingRuntimeMainViewRefresh()
	}
	if msg.err != nil {
		m.observeRuntimeRequestResult(msg.err)
		if m.runtimeDisconnectStatusVisible() &&
			(runtimeattach.IsRuntimeConnectionError(msg.err) || runtimeattach.IsRuntimeTimeoutError(msg.err)) {
			return tea.Tick(transcriptSubscriptionRetryDelay, func(time.Time) tea.Msg {
				return runtimeMainViewRetryMsg{token: msg.token, request: msg.request}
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
