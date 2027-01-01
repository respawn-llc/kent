package app

import (
	"context"
	"errors"
	"strings"
	"time"

	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"

	tea "github.com/charmbracelet/bubbletea"
)

const finalAnswerLookupTimeout = time.Second

type uiFinalAnswerOperationPhase uint8

const (
	uiFinalAnswerOperationLookup uiFinalAnswerOperationPhase = iota
	uiFinalAnswerOperationClipboard
)

type uiFinalAnswerOperation struct {
	sessionID       string
	parentSessionID *string
	phase           uiFinalAnswerOperationPhase
}

type latestFinalAnswerDoneMsg struct {
	operation *uiFinalAnswerOperation
	answer    *string
	err       error
}

type latestFinalAnswerTimeoutMsg struct {
	operation *uiFinalAnswerOperation
}

func (m *uiModel) startFinalAnswerOperation(parentSessionID *string) tea.Cmd {
	if m == nil || m.finalAnswerOperation != nil {
		return nil
	}
	sessionID := strings.TrimSpace(m.currentRuntimeSessionID())
	if sessionID == "" {
		return m.sendTransientStatusWithNoticeID("session id is required", uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
	}
	op := &uiFinalAnswerOperation{
		sessionID:       sessionID,
		parentSessionID: parentSessionID,
		phase:           uiFinalAnswerOperationLookup,
	}
	m.finalAnswerOperation = op
	reads := m.statusConfig.SessionViews
	lookup := func() tea.Msg {
		if reads == nil {
			return latestFinalAnswerDoneMsg{operation: op, err: errors.New("session view client is unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), finalAnswerLookupTimeout)
		defer cancel()
		resp, err := reads.GetLatestCommittedAssistantFinalAnswer(ctx, &transcriptpb.LatestFinalAnswerRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: op.sessionID}}})
		if err != nil {
			return latestFinalAnswerDoneMsg{operation: op, err: err}
		}
		return latestFinalAnswerDoneMsg{operation: op, answer: resp.Answer}
	}
	timeout := tea.Tick(finalAnswerLookupTimeout, func(time.Time) tea.Msg { return latestFinalAnswerTimeoutMsg{operation: op} })
	return tea.Batch(lookup, timeout)
}

func (m *uiModel) ownsFinalAnswerOperation(op *uiFinalAnswerOperation, phase uiFinalAnswerOperationPhase) bool {
	return op != nil && m.finalAnswerOperation == op && op.phase == phase &&
		m.exitAction == UIActionNone && m.currentRuntimeSessionID() == op.sessionID
}

func (m *uiModel) handleLatestFinalAnswerDone(msg latestFinalAnswerDoneMsg) tea.Cmd {
	op := msg.operation
	if !m.ownsFinalAnswerOperation(op, uiFinalAnswerOperationLookup) {
		return nil
	}
	if msg.err != nil {
		m.finalAnswerOperation = nil
		return m.sendTransientStatusWithNoticeID(msg.err.Error(), uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
	}
	if op.parentSessionID != nil {
		m.finalAnswerOperation = nil
		m.nextSessionInitialInput = textutil.Pointer(msg.answer)
		m.nextSessionID = *op.parentSessionID
		m.exitAction = UIActionOpenSession
		return tea.Quit
	}
	if msg.answer == nil {
		m.finalAnswerOperation = nil
		return m.noFinalAnswerToCopyCmd()
	}
	op.phase = uiFinalAnswerOperationClipboard
	return m.copyClipboardTextCmdForOperation(op, *msg.answer)
}

func (m *uiModel) noFinalAnswerToCopyCmd() tea.Cmd {
	return m.sendTransientStatusWithNoticeID("No final answer available to copy", uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
}

func (m *uiModel) handleLatestFinalAnswerTimeout(msg latestFinalAnswerTimeoutMsg) tea.Cmd {
	if !m.ownsFinalAnswerOperation(msg.operation, uiFinalAnswerOperationLookup) {
		return nil
	}
	m.finalAnswerOperation = nil
	return m.sendTransientStatusWithNoticeID("final answer lookup timed out", uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
}
