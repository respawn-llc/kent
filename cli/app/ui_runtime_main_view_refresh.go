package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"strings"
	"sync/atomic"
	"time"

	"core/cli/app/internal/runtimeattach"
	"core/cli/tui"

	tea "github.com/charmbracelet/bubbletea"
)

type runtimeMainViewCandidateClient interface {
	fetchMainView(func(error)) (*runtimepb.MainView, error)
}

type runtimeMainViewRequest struct {
	recovery    *ongoingReopenPhase
	observation atomic.Pointer[error]
}

func (m *uiModel) startReopenMainViewRefresh() tea.Cmd {
	if reopen := m.ongoingRehydration.reopen; reopen != nil {
		return m.requestRuntimeMainView(&runtimeMainViewRequest{recovery: reopen})
	}
	return nil
}

func (m *uiModel) acceptsRuntimeMainView(request *runtimeMainViewRequest) bool {
	return request.recovery == nil || request.recovery == m.ongoingRehydration.reopen
}

func (m *uiModel) startRuntimeMainViewRefresh() tea.Cmd {
	return m.requestRuntimeMainView(&runtimeMainViewRequest{})
}

func (m *uiModel) requestRuntimeMainView(request *runtimeMainViewRequest) tea.Cmd {
	if m == nil || !m.hasRuntimeClient() || !m.acceptsRuntimeMainView(request) {
		return nil
	}
	if m.runtimeMainViewInFlight != nil {
		if pending := m.runtimeMainViewPending; pending == nil || pending.recovery != nil {
			m.runtimeMainViewPending = request
		}
		return nil
	}
	m.runtimeMainViewRetry = nil
	m.runtimeMainViewInFlight = request
	client := m.runtimeClient()
	var observe func(error)
	if request.recovery != nil {
		// Connection observations can supersede this result before the reducer receives it.
		observe = func(err error) { request.observation.Store(new(err)) }
	}
	return func() tea.Msg {
		var (
			view *runtimepb.MainView
			err  error
		)
		if candidateClient, ok := client.(runtimeMainViewCandidateClient); ok {
			view, err = candidateClient.fetchMainView(observe)
		} else {
			view, err = client.RefreshMainView()
			if observe != nil {
				observe(err)
			}
		}
		return runtimeMainViewRefreshedMsg{
			request: request,
			view:    view,
			err:     err,
		}
	}
}

func (m *uiModel) drainPendingRuntimeMainViewRefresh() tea.Cmd {
	if m == nil || m.runtimeMainViewPending == nil || m.runtimeMainViewInFlight != nil {
		return nil
	}
	request := m.runtimeMainViewPending
	m.runtimeMainViewPending = nil
	return m.requestRuntimeMainView(request)
}

func (m *uiModel) handleRuntimeMainViewRefreshed(msg runtimeMainViewRefreshedMsg) tea.Cmd {
	if m == nil || m.runtimeMainViewInFlight == nil || msg.request != m.runtimeMainViewInFlight {
		return nil
	}
	m.runtimeMainViewInFlight = nil
	if msg.request.recovery == nil {
		m.observeRuntimeRequestResult(msg.err)
	} else if outcome := msg.request.observation.Load(); outcome != nil {
		m.observeRuntimeRequestResult(*outcome)
	}
	if !m.acceptsRuntimeMainView(msg.request) {
		return m.drainPendingRuntimeMainViewRefresh()
	}
	if msg.err != nil {
		if msg.request.recovery != nil && m.runtimeMainViewPending != nil && m.runtimeMainViewPending.recovery == nil {
			return m.drainPendingRuntimeMainViewRefresh()
		}
		if m.runtimeDisconnectStatusVisible() &&
			(runtimeattach.IsRuntimeConnectionError(msg.err) || runtimeattach.IsRuntimeTimeoutError(msg.err)) {
			m.runtimeMainViewRetry = msg.request
			return tea.Tick(transcriptSubscriptionRetryDelay, func(time.Time) tea.Msg {
				return runtimeMainViewRetryMsg{request: msg.request}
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
