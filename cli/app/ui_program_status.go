package app

import (
	"encoding/base64"
	"fmt"
	"io"
	"unicode/utf8"

	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"

	tea "github.com/charmbracelet/bubbletea"
)

type programStatusState string

const (
	programStatusIdle    programStatusState = "idle"
	programStatusWorking programStatusState = "working"
	programStatusBlocked programStatusState = "blocked"
	programStatusDone    programStatusState = "done"
	programStatusError   programStatusState = "error"
)

type programStatusKind string

const (
	programStatusQuestion   programStatusKind = "question"
	programStatusPermission programStatusKind = "permission"
)

type programStatusReport struct {
	state          programStatusState
	kind           *programStatusKind
	message        string
	finishedStepID *string
}

type programStatusEmitter struct {
	output *uiTerminalOutput
	last   string
}

func (e *programStatusEmitter) write(report programStatusReport, force bool) error {
	frame := "\x1b]7501;state=" + string(report.state) + ":app=kent"
	if report.kind != nil {
		frame += ":kind=" + string(*report.kind)
	}
	if message := terminalNotificationSingleLine(report.message); message != "" {
		if len(message) > 2048 {
			end := 2048
			for !utf8.RuneStart(message[end]) {
				end--
			}
			message = message[:end]
		}
		frame += ":msg=" + base64.StdEncoding.EncodeToString([]byte(message))
	}
	frame += "\x1b\\"
	if len(frame) > 4096 {
		return fmt.Errorf("oversized Program Status frame: %d bytes", len(frame))
	}
	if !force && e.last == frame {
		return nil
	}
	n, err := io.WriteString(e.output, frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	e.last = frame
	return nil
}

func (m *uiModel) reportReadyProgramStatus() tea.Cmd {
	if m.exitAction != UIActionNone || !m.terminalGeometry.IsKnown() {
		return nil
	}
	if m.turnStatus == nil && m.newSessionConnectionReady() {
		return m.setTurnStatus(programStatusReport{state: programStatusIdle}, false)
	}
	// A dormant Session has no hydration to wait for. Once the current feed
	// has hydrated, only that feed can replace its presentation.
	reopen := m.ongoingRehydration.reopen
	if m.turnStatus != nil && (reopen == nil || *reopen != ongoingReopenHydrating) {
		return nil
	}
	if m.cachedRuntimeMainView().GetActivity().GetState() != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
		return nil
	}
	if m.turnStatus != nil && m.turnStatus.state == programStatusIdle {
		return nil
	}
	m.turnActiveStep = nil
	return m.setTurnStatus(programStatusReport{state: programStatusIdle}, false)
}

func (m *uiModel) setTurnStatus(report programStatusReport, force bool) tea.Cmd {
	m.turnStatus = &report
	if err := m.writeProgramStatus(report, force); err != nil {
		m.logf("app.fatal program_status_error=%q", err)
		return m.handleFatalUIError(err.Error(), err)
	}
	return nil
}

func (m *uiModel) writeProgramStatus(report programStatusReport, force bool) error {
	if e := m.programStatus; e != nil {
		if err := e.write(report, force); err != nil {
			m.programStatus = nil
			return fmt.Errorf("program status output failed: %w", err)
		}
	}
	return nil
}

func (m *uiModel) applyTurnActivity(baseline bool) tea.Cmd {
	turnStepID := agentTurnStepID(m.turnActiveStep)
	var finishedStepID *string
	if !baseline && m.turnStatus != nil {
		finishedStepID = m.turnStatus.finishedStepID
	}
	if m.ask.hasCurrent() && (finishedStepID == nil || transcriptPromptStepID(m.ask.current.prompt) != *finishedStepID) {
		prompt := m.ask.current.prompt
		kind := programStatusQuestion
		var message string
		if transcriptPromptIsApproval(prompt) {
			kind = programStatusPermission
			message = "Waits for approval"
		} else {
			message = notificationMarkdownPreview(transcriptPromptQuestion(prompt), m.markdownLinks)
		}
		return m.setTurnStatus(programStatusReport{state: programStatusBlocked, kind: &kind, message: message}, baseline)
	}
	if finishedStepID != nil && (turnStepID == nil || *turnStepID == *finishedStepID) {
		return nil
	}
	if turnStepID != nil {
		return m.setTurnStatus(programStatusReport{state: programStatusWorking}, baseline)
	}
	return m.setTurnStatus(programStatusReport{state: programStatusIdle}, baseline)
}

func agentTurnStepID(active *runtimepb.ActiveStep) *string {
	if active == nil {
		return nil
	}
	if active.OwningAgentTurnStepId != nil {
		return active.OwningAgentTurnStepId
	}
	if isAgentTurnKind(active.ActiveKind) {
		return &active.StepId
	}
	return nil
}

func (m *uiModel) applyTurnFinish(step *transcriptpb.StepState) tea.Cmd {
	if step.Lifecycle != transcriptpb.StepLifecycle_STEP_LIFECYCLE_FINISHED {
		return nil
	}
	failure := step.GetFailure()
	isAbort := failure != nil && failure.RuntimeAbortResultGroupCommitted != nil
	if !isAgentTurnKind(step.ActiveKind) && !isAbort {
		return nil
	}
	report := programStatusReport{finishedStepID: &step.StepId}
	switch step.Status {
	case transcriptpb.RunStatus_RUN_STATUS_COMPLETED:
		report.state = programStatusDone
		report.message = turnCompletionNotificationMessage(step.GetAssistantFinal())
	case transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED:
		report.state = programStatusIdle
	case transcriptpb.RunStatus_RUN_STATUS_FAILED:
		report.state = programStatusError
		report.message = m.stepFailurePreview(failure)
		if isAbort {
			if owner := agentTurnStepID(m.turnActiveStep); owner != nil {
				report.finishedStepID = owner
			}
		}
	default:
		return nil
	}
	return m.setTurnStatus(report, true)
}

func isAgentTurnKind(kind runtimepb.ActivityActiveKind) bool {
	switch kind {
	case runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
		runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_WORKFLOW_TURN,
		runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_GOAL_LOOP,
		runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_BACKGROUND:
		return true
	default:
		return false
	}
}
