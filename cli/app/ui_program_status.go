package app

import (
	"encoding/base64"
	"fmt"
	"io"
	"unicode/utf8"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"

	tea "github.com/charmbracelet/bubbletea"
)

type uiTurnPhase uint8

const (
	uiTurnIdle uiTurnPhase = iota + 1
	uiTurnWorking
	uiTurnBlocked
	uiTurnDone
	uiTurnError
)

type uiTurnPromptKind uint8

const (
	uiTurnQuestion uiTurnPromptKind = iota + 1
	uiTurnApproval
)

const approvalWaitPreview = "Waits for approval"

type uiTurnPresentation struct {
	state          uiTurnPhase
	kind           *uiTurnPromptKind
	message        *string
	finishedStepID *string
}

type programStatusEmitter struct {
	output   *uiTerminalOutput
	last     *string
	due      bool
	semantic bool
	redrawn  bool
}

func (e *programStatusEmitter) semanticPromptRedrawn() {
	e.redrawn = true
}

func (e *programStatusEmitter) flush(report *uiTurnPresentation) error {
	due, semantic, redrawn := e.due, e.semantic, e.redrawn
	e.due, e.semantic, e.redrawn = false, false, false
	if report == nil {
		return nil
	}
	reassert := redrawn && (report.state == uiTurnWorking || report.state == uiTurnBlocked)
	if !due && !reassert {
		return nil
	}
	return e.write(*report, semantic || reassert)
}

func (e *programStatusEmitter) write(report uiTurnPresentation, force bool) error {
	var state string
	switch report.state {
	case uiTurnIdle:
		state = "idle"
	case uiTurnWorking:
		state = "working"
	case uiTurnBlocked:
		state = "blocked"
	case uiTurnDone:
		state = "done"
	case uiTurnError:
		state = "error"
	default:
		return fmt.Errorf("invalid Program Status phase: %d", report.state)
	}
	frame := "\x1b]7501;state=" + state + ":app=kent"
	if report.kind != nil {
		switch *report.kind {
		case uiTurnQuestion:
			frame += ":kind=question"
		case uiTurnApproval:
			frame += ":kind=permission"
		default:
			return fmt.Errorf("invalid Program Status prompt kind: %d", *report.kind)
		}
	}
	if report.message != nil {
		message := terminalNotificationSingleLine(*report.message)
		if len(message) > 2048 {
			end := 2048
			for !utf8.RuneStart(message[end]) {
				end--
			}
			message = message[:end]
		}
		if message != "" {
			frame += ":msg=" + base64.StdEncoding.EncodeToString([]byte(message))
		}
	}
	frame += "\x1b\\"
	if len(frame) > 4096 {
		return fmt.Errorf("oversized Program Status frame: %d bytes", len(frame))
	}
	if !force && e.last != nil && *e.last == frame {
		return nil
	}
	n, err := io.WriteString(e.output, frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	e.last = &frame
	return nil
}

type dormantTurnBaseline uint8

const (
	noDormantTurnBaseline dormantTurnBaseline = iota
	initialDormantTurnBaseline
	replacementDormantTurnBaseline
	admittedDormantTurnBaseline
)

func (m *uiModel) reconcileTurnBaseline() tea.Cmd {
	if m.exitAction != UIActionNone {
		return nil
	}
	switch m.dormantTurnBaseline {
	case replacementDormantTurnBaseline:
		m.dormantTurnBaseline = admittedDormantTurnBaseline
		m.finishOngoingRehydration()
		cmd := m.reconcileTranscriptPrompts(nil)
		m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, true)
		return m.batchWithNativeOngoingRepaint(cmd)
	case initialDormantTurnBaseline:
		if m.nativeOngoingSurfaceActive() {
			m.dormantTurnBaseline = noDormantTurnBaseline
			m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, false)
		}
	case admittedDormantTurnBaseline:
	default:
		if m.turnStatus == nil && m.newSessionConnectionReady() && m.nativeOngoingSurfaceActive() && m.inputMode() == uiInputModeMain {
			m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, false)
		}
	}
	return nil
}

func (m *uiModel) setTurnStatus(report uiTurnPresentation, semantic bool) {
	m.turnStatus = &report
	if e := m.programStatus; e != nil {
		e.due = true
		e.semantic = e.semantic || semantic
	}
}

func (m *uiModel) flushProgramStatus() tea.Cmd {
	e := m.programStatus
	if e == nil {
		return nil
	}
	if err := e.flush(m.turnStatus); err != nil {
		m.programStatus = nil
		err = fmt.Errorf("program status output failed: %w", err)
		m.logf("app.fatal program_status_error=%q", err)
		if m.fatalExitMessage != nil {
			message := *m.fatalExitMessage + "\n" + err.Error()
			m.fatalExitMessage = &message
			return tea.Quit
		}
		return m.handleFatalUIError(err.Error(), err)
	}
	return nil
}

func (m *uiModel) applyTurnActivity(baseline bool) {
	turnStepID := m.owningTurnID()
	var finishedStepID *string
	if !baseline && m.turnStatus != nil {
		finishedStepID = m.turnStatus.finishedStepID
	}
	if m.ask.hasCurrent() && (finishedStepID == nil || transcriptPromptStepID(m.ask.current.prompt) != *finishedStepID) {
		prompt := m.ask.current.prompt
		kind := uiTurnQuestion
		var message string
		if transcriptPromptIsApproval(prompt) {
			kind = uiTurnApproval
			message = approvalWaitPreview
		} else {
			message = notificationMarkdownPreview(transcriptPromptQuestion(prompt), m.markdownLinks)
		}
		m.setTurnStatus(uiTurnPresentation{state: uiTurnBlocked, kind: &kind, message: textutil.OptionalExactString(message)}, baseline)
		return
	}
	if finishedStepID != nil && (turnStepID == nil || *turnStepID == *finishedStepID) {
		return
	}
	if turnStepID != nil {
		m.setTurnStatus(uiTurnPresentation{state: uiTurnWorking}, baseline)
		return
	}
	m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, baseline)
}

func (m *uiModel) owningTurnID() *string {
	active := m.runtimeActivityProjection.GetActiveStep()
	if active == nil {
		return nil
	}
	return active.OwningAgentTurnStepId
}

func (m *uiModel) applyTurnFinish(step *transcriptpb.StepState) {
	if step.Lifecycle != transcriptpb.StepLifecycle_STEP_LIFECYCLE_FINISHED {
		return
	}
	failure := step.GetFailure()
	isAbort := failure.GetDisposition() == transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED
	if step.Status != transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED && !step.IsAgentTurnFinish && !isAbort {
		return
	}
	report := uiTurnPresentation{finishedStepID: &step.StepId}
	switch step.Status {
	case transcriptpb.RunStatus_RUN_STATUS_COMPLETED:
		report.state = uiTurnDone
		report.message = textutil.OptionalExactString(turnCompletionNotificationMessage(step.GetAssistantFinal()))
	case transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED:
		report.state = uiTurnIdle
	case transcriptpb.RunStatus_RUN_STATUS_FAILED:
		report.state = uiTurnError
		report.message = textutil.OptionalExactString(m.stepFailurePreview(failure))
		if isAbort {
			if owner := m.owningTurnID(); owner != nil {
				report.finishedStepID = owner
			}
		}
	default:
		return
	}
	m.setTurnStatus(report, true)
}
