package app

import (
	"context"
	"strconv"
	"strings"
	"time"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"

	bubblespinner "github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
)

const (
	feedbackCommandInfo  = transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_INFO
	feedbackCommandError = transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_ERROR
	feedbackRuntimeError = transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_RUNTIME_ERROR
)

type uiInputController struct {
	model *uiModel
}

var pendingToolSpinner = bubblespinner.Spinner{
	Frames: []string{"⢎ ", "⠎⠁", "⠊⠑", "⠈⠱", " ⡱", "⢀⡰", "⢄⡠", "⢆⡀"},
	FPS:    80 * time.Millisecond,
}
var spinnerTickInterval = pendingToolSpinner.FPS
var transientStatusDuration = 8 * time.Second
var spinnerTickRearmGrace = 3 * time.Second
var scheduleTransientStatusClear = func(duration time.Duration, token uint64) tea.Cmd {
	if duration <= 0 {
		duration = transientStatusDuration
	}
	return tea.Tick(duration, func(time.Time) tea.Msg {
		return clearTransientStatusMsg{token: token}
	})
}
var processListRefreshInterval = 1500 * time.Millisecond
var rollbackDoubleEscWindow = 500 * time.Millisecond
var csiShiftEnterDedupWindow = 120 * time.Millisecond

func (m *uiModel) nextLocalNoticeID() string {
	if m == nil {
		return ""
	}
	m.localNoticeSequence++
	return "local-notice-" + strconv.FormatUint(m.localNoticeSequence, 10)
}

func tickSpinner(token uint64, delay time.Duration) tea.Cmd {
	if delay <= 0 {
		delay = spinnerTickInterval
	}
	return tea.Tick(delay, func(now time.Time) tea.Msg {
		return spinnerTickMsg{token: token, at: now}
	})
}

func (m *uiModel) shouldAnimateSpinner() bool {
	if m == nil {
		return false
	}
	if m.statusLineSpinning() {
		return true
	}
	if m.nativeOngoingSurfaceActive() && m.ongoingTranscript != nil && len(m.ongoingTranscript.liveReadModel.pendingTools) > 0 {
		return true
	}
	if m.finalAnswerOperation != nil || m.surfaceHasPendingOperation() {
		return true
	}
	return m.processListHasRunningEntries() || m.worktrees.hasPendingOperation()
}

func (m *uiModel) reconcileSpinnerTicking(force bool) tea.Cmd {
	if m == nil {
		return nil
	}
	if !m.shouldAnimateSpinner() {
		m.stopSpinnerTicking()
		return nil
	}
	now := uiAnimationNow()
	if m.spinnerTickToken != 0 && !m.spinnerClock.anchor.IsZero() && !m.spinnerTickDue.IsZero() {
		rearmAfter := m.spinnerTickDue.Add(spinnerTickRearmGrace)
		if force {
			rearmAfter = m.spinnerTickDue
		}
		if !now.After(rearmAfter) {
			return nil
		}
	}
	if m.spinnerClock.anchor.IsZero() {
		m.spinnerClock.Start(now)
		m.spinnerFrame = 0
	} else {
		frameCount := len(pendingToolSpinner.Frames)
		if frameCount <= 0 {
			frameCount = 1
		}
		m.spinnerFrame = m.spinnerClock.Frame(now, frameCount, spinnerTickInterval)
	}
	m.spinnerGeneration++
	m.spinnerTickToken = m.spinnerGeneration
	if m.spinnerTickToken == 0 {
		m.spinnerGeneration++
		m.spinnerTickToken = m.spinnerGeneration
	}
	return m.scheduleSpinnerTick(m.spinnerTickToken, now)
}

func (m *uiModel) stopSpinnerTicking() {
	if m == nil {
		return
	}
	m.spinnerTickToken = 0
	m.spinnerTickDue = time.Time{}
	m.spinnerClock.Stop()
}

func (m *uiModel) scheduleSpinnerTick(token uint64, now time.Time) tea.Cmd {
	if m == nil || token == 0 {
		return nil
	}
	if now.IsZero() {
		now = uiAnimationNow()
	}
	delay := m.spinnerClock.NextDelay(now, spinnerTickInterval)
	m.spinnerTickDue = now.Add(delay)
	return tickSpinner(token, delay)
}

func (c uiInputController) interruptBusyRuntime() tea.Cmd {
	m := c.model
	return m.runtimeControlCommand(runtimeControlInterrupt, nil)
}

func parseUserShellCommand(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "$") {
		return "", false
	}
	command := strings.TrimSpace(strings.TrimPrefix(trimmed, "$"))
	if command == "" {
		return "", false
	}
	return command, true
}

func (m *uiModel) reportOperatorFeedback(kind transcriptpb.OperatorFeedbackKind, text string) tea.Cmd {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	noticeID := m.nextLocalNoticeID()
	if _, known := m.presentationTarget.(uiKnownSessionTarget); !known {
		status := uiStatusNoticeError
		if kind == feedbackCommandInfo {
			status = uiStatusNoticeInfo
		}
		return m.sendTransientStatusWithNoticeID(text, status, transientStatusDuration, uiStatusNoticeReplace, noticeID)
	}
	controls, sessionID := m.sessionControls, m.currentRuntimeSessionID()
	return func() tea.Msg {
		err := runtimeControlCallNoResult(func(ctx context.Context) error {
			return controls.ReportOperatorFeedback(ctx, &transcriptpb.ReportOperatorFeedbackRequest{
				SessionId: sessionID, Kind: kind, Text: text, NoticeId: noticeID,
			})
		})
		return operatorFeedbackDoneMsg{noticeID: noticeID, err: err}
	}
}
