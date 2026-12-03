package app

import (
	"encoding/base64"
	"fmt"
	"io"
	"unicode/utf8"

	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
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

func boundProgramStatusMessage(text string) string {
	const limit = 2048
	if len(text) <= limit {
		return text
	}
	end := limit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

type uiTurnPresentation struct {
	state          uiTurnPhase
	kind           *uiTurnPromptKind
	message        *string
	finishedStepID *string
	owningTurnID   *string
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
		message := boundProgramStatusMessage(terminalNotificationSingleLine(*report.message))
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
		if !m.turnBaselineSurfaceReady() {
			return nil
		}
		if !m.currentDormantReplacement() {
			m.dormantTurnBaseline = noDormantTurnBaseline
			return nil
		}
		m.dormantTurnBaseline = admittedDormantTurnBaseline
		m.finishOngoingRehydration()
		cmd := m.askController().reconcileSnapshot(nil, nil)
		m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, true)
		return m.batchWithNativeOngoingRepaint(cmd)
	case initialDormantTurnBaseline:
		if m.turnBaselineSurfaceReady() {
			m.dormantTurnBaseline = noDormantTurnBaseline
			m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, true)
		}
	case admittedDormantTurnBaseline:
	default:
		if m.turnStatus == nil && m.newSessionConnectionReady() && m.nativeOngoingSurfaceActive() && m.inputMode() == uiInputModeMain {
			m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, false)
		}
	}
	return nil
}

func (m *uiModel) programStatusGeometryReady() bool {
	destination := terminalDestinationForSurface(m.surface())
	if destination == terminalDestinationOngoing {
		return desiredOngoingOwnership(m.terminalGeometry, destination)
	}
	return m.terminalGeometry.canRenderOwnedFrame()
}

func (m *uiModel) turnBaselineSurfaceReady() bool {
	return (m.surface() == uiSurfaceOngoingTranscript || m.surface() == uiSurfaceTranscriptDetail) &&
		m.programStatusGeometryReady()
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
	if e == nil || (m.fatalExitMessage == nil && !m.programStatusGeometryReady()) {
		return nil
	}
	if err := e.flush(m.turnStatus); err != nil {
		m.programStatus = nil
		err = fmt.Errorf("program status output failed: %w", err)
		m.logf("app.fatal program_status_error=%q", err)
		if m.fatalExitMessage != nil {
			m.fatalExitWriteError = err
			return tea.Quit
		}
		return m.handleFatalUIError(err.Error(), err)
	}
	return nil
}

func (m *uiModel) applyTurnActivity(activity *runtimepb.Activity, baseline, semantic bool) {
	var owner *string
	if active := activity.GetActiveStep(); active != nil {
		owner = active.OwningAgentTurnStepId
	}
	m.applyTurnOverlay(owner, baseline, semantic)
}

func (m *uiModel) refreshTurnPrompt() {
	m.applyTurnOverlay(m.owningTurnID(), false, false)
}

func (m *uiModel) applyTurnOverlay(turnStepID *string, baseline, semantic bool) {
	current := m.turnStatus
	var finishedStepID *string
	if !baseline && current != nil {
		finishedStepID = current.finishedStepID
	}
	if m.ask.hasCurrent() && (finishedStepID == nil || transcriptPromptStepID(m.ask.current.prompt) != *finishedStepID) {
		prompt := m.ask.current.prompt
		kind := uiTurnQuestion
		var message *string
		if transcriptPromptIsApproval(prompt) {
			kind = uiTurnApproval
			message = textutil.Value(approvalWaitPreview)
		} else {
			message = textutil.OptionalExactString(m.ask.current.statusPreview)
		}
		m.setTurnStatus(uiTurnPresentation{state: uiTurnBlocked, kind: &kind, message: message, owningTurnID: turnStepID}, semantic)
		return
	}
	if finishedStepID != nil && (turnStepID == nil || *turnStepID == *finishedStepID) {
		current.owningTurnID = turnStepID
		return
	}
	if turnStepID != nil {
		m.setTurnStatus(uiTurnPresentation{state: uiTurnWorking, owningTurnID: turnStepID}, semantic)
		return
	}
	m.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, semantic)
}

func (m *uiModel) owningTurnID() *string {
	if m.turnStatus == nil {
		return nil
	}
	return m.turnStatus.owningTurnID
}

func (m *uiModel) applyTurnFinish(step *transcriptpb.StepState, preview *string) {
	if step.Lifecycle != transcriptpb.StepLifecycle_STEP_LIFECYCLE_FINISHED {
		return
	}
	failure := step.GetFailure()
	isAbort := failure.GetDisposition() == transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED
	if step.Status != transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED && !step.IsAgentTurnFinish && !isAbort {
		return
	}
	report := uiTurnPresentation{finishedStepID: &step.StepId, owningTurnID: m.owningTurnID(), message: preview}
	switch step.Status {
	case transcriptpb.RunStatus_RUN_STATUS_COMPLETED:
		report.state = uiTurnDone
		if _, ok := step.FinishDetail.(*transcriptpb.StepState_AssistantFinal); !ok {
			report.message = textutil.Value(turnCompletionWithoutAnswer)
		}
	case transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED:
		report.state = uiTurnIdle
	case transcriptpb.RunStatus_RUN_STATUS_FAILED:
		report.state = uiTurnError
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
