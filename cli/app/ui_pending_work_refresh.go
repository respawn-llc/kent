package app

import (
	"context"
	"fmt"

	"core/cli/app/internal/runtimeattach"
	"core/shared/protoapi"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"

	tea "github.com/charmbracelet/bubbletea"
)

type pendingWorkRefreshOwner struct {
	sessionID        runtimeids.SessionID
	inFlight         *runtimepb.ListPendingWorkRequest
	followUpRequired bool
	collection       runtimeinput.PendingWork
}

type pendingWorkRefreshDoneMsg struct {
	request     *runtimepb.ListPendingWorkRequest
	pendingWork runtimeinput.PendingWork
	err         error
}

func (m *uiModel) advancePendingWorkRefreshScope(sessionID runtimeids.SessionID) tea.Cmd {
	if m == nil {
		return nil
	}
	m.resetPendingWorkRefreshScope(sessionID)
	return m.startPendingWorkRefresh()
}

func (m *uiModel) resetPendingWorkRefreshScope(sessionID runtimeids.SessionID) {
	m.pendingWorkRefresh = pendingWorkRefreshOwner{sessionID: sessionID}
}

func (m *uiModel) requestPendingWorkRefresh(sessionID runtimeids.SessionID) tea.Cmd {
	if m == nil || sessionID.IsZero() {
		return nil
	}
	owner := &m.pendingWorkRefresh
	if sessionID != owner.sessionID {
		return nil
	}
	if owner.inFlight != nil {
		owner.followUpRequired = true
		return nil
	}
	return m.startPendingWorkRefresh()
}

func (m *uiModel) startPendingWorkRefresh() tea.Cmd {
	if m == nil || m.pendingWorkRefresh.sessionID.IsZero() || m.pendingWorkRefresh.inFlight != nil {
		return nil
	}
	request := &runtimepb.ListPendingWorkRequest{SessionId: m.pendingWorkRefresh.sessionID.String()}
	m.pendingWorkRefresh.inFlight = request
	client := m.pendingWorkClient
	return func() tea.Msg {
		response, err := runtimeControlCall(func(ctx context.Context) (*runtimepb.ListPendingWorkSuccess, error) {
			return client.ListPendingWork(ctx, request)
		})
		if err != nil {
			return pendingWorkRefreshDoneMsg{request: request, err: err}
		}
		pendingWork, err := protoapi.PendingWorkFromProto(response.PendingWork)
		return pendingWorkRefreshDoneMsg{request: request, pendingWork: pendingWork, err: err}
	}
}

func (m *uiModel) applyPendingWorkRefreshDone(msg pendingWorkRefreshDoneMsg) tea.Cmd {
	if m == nil || msg.request == nil || msg.request != m.pendingWorkRefresh.inFlight {
		return nil
	}
	owner := &m.pendingWorkRefresh
	owner.inFlight = nil
	if msg.err == nil {
		owner.collection = msg.pendingWork
	}
	followUpRequired := owner.followUpRequired
	owner.followUpRequired = false

	var errorCmd tea.Cmd
	if msg.err != nil {
		detail := runtimeattach.FormatSubmissionError(fmt.Errorf("refresh Pending Work: %w", msg.err))
		m.logf("pending_work.refresh.error err=%q", detail)
		errorCmd = m.sendTransientStatusWithNoticeID(
			detail,
			uiStatusNoticeError,
			transientStatusDuration,
			uiStatusNoticeReplace,
			"",
		)
	}
	if !followUpRequired {
		return errorCmd
	}
	return tea.Batch(errorCmd, m.startPendingWorkRefresh())
}
