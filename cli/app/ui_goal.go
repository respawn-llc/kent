package app

import runtimepb "core/shared/protoapi/gen/kent/api/runtime"

import (
	"context"
	"strings"

	"core/cli/app/commands"
	"core/cli/app/internal/runtimeattach"
	"core/cli/tui"
	"core/shared/client"
	"core/shared/protoapi"
	"core/shared/runtimeids"
	sharedtheme "core/shared/theme"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"google.golang.org/protobuf/proto"
)

const noGoalHint = "No goal to manage yet. First, start a goal with /goal <objective>"

func (c uiInputController) handleGoalCommand(mode commands.GoalMode, objective string) (tea.Model, tea.Cmd) {
	m := c.model
	switch mode {
	case commands.GoalModeShow, "":
		return m, c.startGoalFlowCmd()
	case commands.GoalModeSet:
		return m, m.goalRuntimeCommand(goalRuntimeCheckSet, objective)
	case commands.GoalModePause:
		return m, m.goalRuntimeCommand(goalRuntimePause, "")
	case commands.GoalModeResume:
		return m, m.goalRuntimeCommand(goalRuntimeResume, "")
	case commands.GoalModeClear:
		return m, m.goalRuntimeCommand(goalRuntimeCheckClear, "")
	default:
		errText := "Usage: /goal [show|pause|resume|clear|<objective>]"
		return m, sequenceCmds(c.model.reportOperatorFeedback(feedbackCommandError, errText), c.model.sendTransientStatusWithNoticeID(errText, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
	}
}

func (m *uiModel) workflowSessionActive() bool {
	if m == nil {
		return false
	}
	status := m.cachedRuntimeStatus()
	return status.WorkflowSession != nil
}

func goalIsActive(goal *runtimepb.GoalView) bool {
	return goal != nil && goal.Goal != nil && goal.Goal.Status == runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE
}

func goalIsPresent(goal *runtimepb.GoalView) bool {
	if goal == nil || goal.Goal == nil {
		return false
	}
	switch goal.Goal.Status {
	case runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE, runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED:
		return true
	default:
		return false
	}
}

func goalRequiresClearConfirmation(goal *runtimepb.GoalView) bool {
	return goalIsActive(goal)
}

func (c uiInputController) startGoalFlowCmd() tea.Cmd {
	m := c.model
	m.openGoalOverlay(nil, nil)
	return tea.Batch(m.activateSurface(uiSurfaceGoal), m.goalRuntimeCommand(goalRuntimeShow, ""))
}

func (c uiInputController) stopGoalFlowCmd() tea.Cmd {
	m := c.model
	overlayCmd := m.restoreTranscriptSurface()
	m.closeGoalOverlay()
	return overlayCmd
}

func (c uiInputController) handleGoalOverlayKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m := c.model
	if strings.TrimSpace(m.goal.confirmMode) != "" {
		return c.handleGoalConfirmKey(msg)
	}
	switch strings.ToLower(msg.String()) {
	case "ctrl+c":
		return c.handleRuntimeCtrlC(c.closeTranscriptSurfaceForRuntimeCtrlC(m.closeGoalOverlay))
	case "esc", "q":
		return m, c.stopGoalFlowCmd()
	case "up":
		m.moveGoalScroll(-1)
	case "down":
		m.moveGoalScroll(1)
	case "pgup":
		m.moveGoalScrollPage(-1)
	case "pgdown":
		m.moveGoalScrollPage(1)
	case "home":
		m.goal.scroll = 0
	case "end":
		m.goal.scroll = 1 << 30
	}
	return m, nil
}

func (c uiInputController) handleGoalConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m := c.model
	switch strings.ToLower(msg.String()) {
	case "ctrl+c":
		return c.handleRuntimeCtrlC(c.closeTranscriptSurfaceForRuntimeCtrlC(m.closeGoalOverlay))
	case "esc", "q", "n":
		return m, c.stopGoalFlowCmd()
	case "tab", "shift+tab", "left", "right", "h", "l":
		m.toggleGoalConfirmSelection()
		return m, nil
	case "up":
		m.moveGoalScroll(-1)
		return m, nil
	case "down":
		m.moveGoalScroll(1)
		return m, nil
	case "pgup":
		m.moveGoalScrollPage(-1)
		return m, nil
	case "pgdown":
		m.moveGoalScrollPage(1)
		return m, nil
	case "home":
		m.goal.scroll = 0
		return m, nil
	case "end":
		m.goal.scroll = 1 << 30
		return m, nil
	case "enter", "y":
		if strings.ToLower(msg.String()) == "y" {
			m.goal.confirmSelection = goalConfirmSelectionConfirm
		}
		if m.goal.confirmSelection != goalConfirmSelectionConfirm {
			return m, c.stopGoalFlowCmd()
		}
		mode := strings.TrimSpace(m.goal.confirmMode)
		objective := m.goal.pendingObjective
		switch mode {
		case "replace":
			return m, m.goalRuntimeCommand(goalRuntimeSet, objective)
		case "clear":
			return m, m.goalRuntimeCommand(goalRuntimeClear, "")
		}
	}
	return m, nil
}

type goalRuntimeRequest struct {
	sessionID string
	operation goalRuntimeOperation
	objective string
}

func (m *uiModel) goalRuntimeCommand(operation goalRuntimeOperation, objective string) tea.Cmd {
	if m == nil {
		return nil
	}
	if m.newSessionTarget() != nil && (operation == goalRuntimeCheckSet || operation == goalRuntimeSet) {
		return m.newSessionActionCmd(chatGoalAction{objective: objective}, nil)
	}
	return m.startGoalRequest(&goalRuntimeRequest{
		sessionID: strings.TrimSpace(m.currentRuntimeSessionID()),
		operation: operation,
		objective: strings.TrimSpace(objective),
	})
}

func (m *uiModel) startGoalRequest(request *goalRuntimeRequest) tea.Cmd {
	sessionID, operation := request.sessionID, request.operation
	result := goalRuntimeDoneMsg{goalRuntimeRequest: request}
	switch operation {
	case goalRuntimeShow:
		result.observedChange = m.latestGoalChange
	case goalRuntimeCheckSet, goalRuntimeCheckClear:
		m.goalCheck = request
	default:
		m.goalCheck = nil
		m.latestGoalChange = request
		if m.goalWrite != nil && m.goalWrite.sessionID == sessionID {
			return nil
		}
		m.goalWrite = request
	}
	if sessionID == "" {
		return func() tea.Msg { return result }
	}
	id, err := runtimeids.ParseSessionID(sessionID)
	if err != nil {
		panic(err)
	}
	selector := protoapi.SessionSelectorToProto(id)
	controls := m.sessionControls
	var set func() chatActionResult
	if operation == goalRuntimeSet {
		set = m.captureChatAction(chatGoalAction{objective: request.objective}, nil)
	}
	return func() tea.Msg {
		msg := result
		switch operation {
		case goalRuntimeShow, goalRuntimeCheckSet, goalRuntimeCheckClear:
			response, err := runtimeGoalCall(func(ctx context.Context) (*runtimepb.GoalShowSuccess, error) {
				return controls.ShowGoal(ctx, &runtimepb.GoalShowRequest{SessionId: selector})
			})
			msg.err = err
			if err == nil {
				msg.goal = runtimeGoalFromResponse(response)
			}
		case goalRuntimeSet:
			result := set()
			msg.setResult, msg.err = result.goal, result.err
		case goalRuntimePause:
			msg.mutation, msg.err = runtimeGoalCall(func(ctx context.Context) (*runtimepb.GoalMutationSuccess, error) {
				return controls.PauseGoal(ctx, &runtimepb.GoalMutationRequest{SessionId: selector, Actor: "user"})
			})
		case goalRuntimeResume:
			msg.mutation, msg.err = runtimeGoalCall(func(ctx context.Context) (*runtimepb.GoalMutationSuccess, error) {
				return controls.ResumeGoal(ctx, &runtimepb.GoalMutationRequest{SessionId: selector, Actor: "user"})
			})
		case goalRuntimeComplete:
			msg.mutation, msg.err = runtimeGoalCall(func(ctx context.Context) (*runtimepb.GoalMutationSuccess, error) {
				return controls.CompleteGoal(ctx, &runtimepb.GoalMutationRequest{SessionId: selector, Actor: "user"})
			})
		case goalRuntimeClear:
			msg.mutation, msg.err = runtimeGoalCall(func(ctx context.Context) (*runtimepb.GoalMutationSuccess, error) {
				return controls.ClearGoal(ctx, &runtimepb.GoalClearRequest{SessionId: selector, Actor: "user"})
			})
		}
		return msg
	}
}

func (m *uiModel) applyGoalRuntimeDone(msg goalRuntimeDoneMsg) tea.Cmd {
	if m == nil {
		return nil
	}
	if msg.sessionID != m.currentRuntimeSessionID() {
		return nil
	}
	var followUpCmd tea.Cmd
	switch msg.operation {
	case goalRuntimeShow:
		target, ok := m.presentationTarget.(uiKnownSessionTarget)
		if !ok || msg.sessionID != target.id.String() || msg.observedChange != m.latestGoalChange || !m.goal.open || m.goal.confirmMode != "" {
			return nil
		}
	case goalRuntimeCheckSet, goalRuntimeCheckClear:
		if msg.goalRuntimeRequest != m.goalCheck {
			return nil
		}
		m.goalCheck = nil
	default:
		if msg.goalRuntimeRequest != m.goalWrite {
			return nil
		}
		m.goalWrite = nil
		if msg.err == nil && *m.latestGoalChange != *msg.goalRuntimeRequest {
			followUpCmd = m.startGoalRequest(m.latestGoalChange)
		}
	}
	m.observeRuntimeRequestResult(msg.err)
	if msg.err != nil {
		detailErr := runtimeattach.FormatSubmissionError(msg.err)
		if m.goal.open {
			m.goal.error = detailErr
			return nil
		}
		return sequenceCmds(
			m.reportOperatorFeedback(feedbackCommandError, detailErr),
			m.sendTransientStatusWithNoticeID(detailErr, uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""),
		)
	}
	switch msg.operation {
	case goalRuntimeShow:
		m.goal.goal = goalCoreFromRuntimeGoal(msg.goal)
		m.goal.error = ""
		return nil
	case goalRuntimeCheckSet:
		if goalIsActive(msg.goal) {
			m.openGoalConfirmOverlay("replace", msg.goal, msg.objective, nil)
			return m.activateSurface(uiSurfaceGoal)
		}
		return m.goalRuntimeCommand(goalRuntimeSet, msg.objective)
	case goalRuntimeCheckClear:
		if goalRequiresClearConfirmation(msg.goal) {
			m.openGoalConfirmOverlay("clear", msg.goal, "", nil)
			return m.activateSurface(uiSurfaceGoal)
		}
		return m.goalRuntimeCommand(goalRuntimeClear, "")
	case goalRuntimeSet:
		m.goal.goal = goalCoreFromGoalSetResult(msg.setResult)
		if m.goal.open && strings.TrimSpace(m.goal.confirmMode) != "" {
			m.goal.confirmMode = ""
		}
		if msg.setResult != nil && msg.setResult.GetDiagnostic() != nil {
			return sequenceCmds(
				m.sendTransientStatusWithNoticeID(
					client.GoalSetErrorAsError(msg.setResult.GetDiagnostic()).Error(),
					uiStatusNoticeWarning,
					transientStatusDuration,
					uiStatusNoticeReplace,
					"",
				),
				followUpCmd,
			)
		}
		return followUpCmd
	case goalRuntimePause, goalRuntimeResume, goalRuntimeComplete:
		if goal := goalCoreFromMutationResult(msg.mutation); goal != nil {
			m.goal.goal = goal
		}
		return followUpCmd
	case goalRuntimeClear:
		overlayCmd := tea.Cmd(nil)
		if m.goal.open && strings.TrimSpace(m.goal.confirmMode) != "" {
			overlayCmd = m.inputController().stopGoalFlowCmd()
		}
		return sequenceCmds(overlayCmd, followUpCmd)
	default:
		return followUpCmd
	}
}

func (m *uiModel) openGoalOverlay(goal *runtimepb.GoalView, err error) {
	m.goal.open = true
	m.goal.scroll = 0
	m.goal.goal = goalCoreFromRuntimeGoal(goal)
	m.goal.error = ""
	if err != nil {
		m.goal.error = err.Error()
	}
	m.setInputMode(uiInputModeGoal)
}

func (m *uiModel) openGoalConfirmOverlay(mode string, goal *runtimepb.GoalView, pendingObjective string, err error) {
	m.openGoalOverlay(goal, err)
	m.goal.confirmMode = strings.TrimSpace(mode)
	m.goal.confirmSelection = goalConfirmSelectionCancel
	m.goal.pendingObjective = strings.TrimSpace(pendingObjective)
}

func (m *uiModel) closeGoalOverlay() {
	m.goal = uiGoalOverlayState{}
	m.restorePrimaryInputMode()
}

func (m *uiModel) moveGoalScroll(delta int) {
	m.goal.scroll += delta
	if m.goal.scroll < 0 {
		m.goal.scroll = 0
	}
}

func (m *uiModel) moveGoalScrollPage(deltaPages int) {
	height := m.layout().effectiveHeight()
	if height < 1 {
		height = 1
	}
	m.moveGoalScroll(deltaPages * max(1, height-4))
}

const (
	goalConfirmSelectionCancel = iota
	goalConfirmSelectionConfirm
)

type goalOverlayLineBuilder struct {
	model *uiModel
	width int
	lines []string
}

func newGoalOverlayLineBuilder(model *uiModel, width int) *goalOverlayLineBuilder {
	return &goalOverlayLineBuilder{model: model, width: width, lines: make([]string, 0, 24)}
}

func (b *goalOverlayLineBuilder) appendWrapped(text string, lineStyle lipgloss.Style) {
	wrapped := wrapLine(strings.TrimRight(text, " \t"), b.width)
	if len(wrapped) == 0 {
		b.lines = append(b.lines, padRight("", b.width))
		return
	}
	for _, line := range wrapped {
		b.lines = append(b.lines, padANSIRight(lineStyle.Render(line), b.width))
	}
}

func (b *goalOverlayLineBuilder) appendMarkdown(text string) {
	renderer := b.goalMarkdownRenderer()
	if renderer == nil {
		b.appendWrapped(text, lipgloss.Style{})
		return
	}
	rendered := renderer.Render(text, b.width)
	for _, line := range strings.Split(strings.TrimRight(rendered, "\n"), "\n") {
		b.lines = append(b.lines, padANSIRight(line, b.width))
	}
}

func (b *goalOverlayLineBuilder) goalMarkdownRenderer() *startupMarkdownRenderer {
	if b.model == nil {
		return nil
	}
	return newStartupMarkdownRendererWithLinkPresentation(
		strings.TrimSpace(b.model.theme),
		b.model.markdownLinks,
	)
}

func (b *goalOverlayLineBuilder) appendGap() {
	if len(b.lines) > 0 {
		b.lines = append(b.lines, padRight("", b.width))
	}
}

func (m *uiModel) toggleGoalConfirmSelection() {
	if m.goal.confirmSelection == goalConfirmSelectionConfirm {
		m.goal.confirmSelection = goalConfirmSelectionCancel
		return
	}
	m.goal.confirmSelection = goalConfirmSelectionConfirm
}

func (l uiViewLayout) renderGoalOverlay(width, height int, _ uiStyles) []string {
	if width < 1 || height < 1 {
		return []string{padRight("", width)}
	}
	content := l.goalOverlayContentLines(width)
	maxScroll := max(0, len(content)-height)
	if l.model.goal.scroll > maxScroll {
		l.model.goal.scroll = maxScroll
	}
	if l.model.goal.scroll < 0 {
		l.model.goal.scroll = 0
	}
	start := l.model.goal.scroll
	end := min(len(content), start+height)
	visible := append([]string(nil), content[start:end]...)
	for len(visible) < height {
		visible = append(visible, padRight("", width))
	}
	return visible
}

func (l uiViewLayout) goalOverlayContentLines(width int) []string {
	m := l.model
	palette := uiPalette(m.theme)
	titleStyle := lipgloss.NewStyle().Foreground(palette.primary).Bold(true)
	boldStyle := lipgloss.NewStyle().Bold(true)
	subtleStyle := lipgloss.NewStyle().Foreground(palette.muted).Faint(true)
	warningStyle := lipgloss.NewStyle().Foreground(sharedtheme.DefaultPalette().Status.Warning.Adaptive()).Bold(true)
	builder := newGoalOverlayLineBuilder(m, width)

	builder.appendWrapped("Goal", titleStyle)
	if strings.TrimSpace(m.goal.confirmMode) != "" {
		return l.goalConfirmContentLines(width, titleStyle, boldStyle, subtleStyle, warningStyle)
	}
	if strings.TrimSpace(m.goal.error) != "" {
		builder.appendGap()
		builder.appendWrapped("Could not load goal: "+m.goal.error, warningStyle)
		return builder.lines
	}
	if m.goal.goal == nil {
		builder.appendGap()
		builder.appendWrapped(noGoalHint, subtleStyle)
		return builder.lines
	}
	goal := m.goal.goal
	status, err := tui.GoalStatusLabel(goal.Status)
	if err != nil {
		panic(err)
	}
	builder.appendGap()
	builder.appendWrapped("Status: "+status, boldStyle)
	builder.appendWrapped("ID: "+strings.TrimSpace(goal.Id), subtleStyle)
	builder.appendGap()
	builder.appendWrapped("Objective", titleStyle)
	builder.appendMarkdown(goal.Objective)
	builder.appendGap()
	builder.appendWrapped("Esc/q closes. /goal pause, /goal resume, /goal clear manage lifecycle.", subtleStyle)
	return builder.lines
}

func (l uiViewLayout) goalConfirmContentLines(width int, titleStyle, boldStyle, subtleStyle, warningStyle lipgloss.Style) []string {
	m := l.model
	builder := newGoalOverlayLineBuilder(m, width)

	builder.appendWrapped("Goal", titleStyle)
	builder.appendGap()
	if strings.TrimSpace(m.goal.error) != "" {
		builder.appendWrapped("Could not update goal: "+m.goal.error, warningStyle)
		builder.appendGap()
	}
	switch strings.TrimSpace(m.goal.confirmMode) {
	case "replace":
		builder.appendWrapped("Replace active goal?", boldStyle)
		if m.goal.goal != nil {
			builder.appendWrapped("Current: "+m.goal.goal.Objective, lipgloss.Style{})
		}
		builder.appendWrapped("New: "+m.goal.pendingObjective, lipgloss.Style{})
	case "clear":
		builder.appendWrapped("Clear active goal?", boldStyle)
		if m.goal.goal != nil {
			builder.appendWrapped(m.goal.goal.Objective, lipgloss.Style{})
		}
	default:
		builder.appendWrapped("Confirm goal action?", boldStyle)
	}
	builder.appendGap()
	buttons := []uiChoiceOption{{Label: "Cancel"}, {Label: "Confirm"}}
	builder.lines = append(builder.lines, padANSIRight(renderUIChoiceGroupLine(width, m.theme, uiChoiceGroupKindButton, buttons, m.goal.confirmSelection), builder.width))
	builder.appendWrapped("Tab/←/→ select. Enter confirms. ↑/↓ scroll. Esc cancels.", subtleStyle)
	return builder.lines
}

func goalCoreFromMutationResult(result *runtimepb.GoalMutationSuccess) *runtimepb.Goal {
	if result == nil {
		return nil
	}
	return cloneGoalCore(result.Goal)
}

func goalCoreFromGoalSetResult(result *runtimepb.GoalSetSuccess) *runtimepb.Goal {
	if result == nil || result.GetMutation() == nil {
		return nil
	}
	return cloneGoalCore(result.GetMutation().Goal)
}

func goalCoreFromRuntimeGoal(runtimeGoal *runtimepb.GoalView) *runtimepb.Goal {
	if runtimeGoal == nil {
		return nil
	}
	return cloneGoalCore(runtimeGoal.Goal)
}

func cloneGoalCore(source *runtimepb.Goal) *runtimepb.Goal {
	if source == nil {
		return nil
	}
	return proto.Clone(source).(*runtimepb.Goal)
}
