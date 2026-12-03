package app

import (
	"context"
	"core/cli/app/internal/runtimeattach"
	"core/cli/tui"
	tuiinput "core/cli/tui/input"
	"core/shared/clientui"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type uiAskController struct {
	model *uiModel
}

type askPromptLineKind int

const (
	askPromptLineKindQuestion askPromptLineKind = iota
	askPromptLineKindOption
	askPromptLineKindHint
	askPromptLineKindInput
)

type askPromptLine struct {
	Text        string
	Kind        askPromptLineKind
	Selected    bool
	Recommended bool
	MutedSuffix string
	Disabled    bool
	InputPrefix string
	InputEditor tuiinput.Editor
	ShowsCursor bool
	Option      *int
}

type askFreeformMode int

const (
	askFreeformModeGeneric askFreeformMode = iota
	askFreeformModeApprovalCommentary
)

const askFreeformSelectionOptionText = "Freeform answer"
const askAnswerSendingNoticeID = "prompt-answer-sending"

func (c uiAskController) acceptEvent(evt askEvent) tea.Cmd {
	m := c.model
	if evt.isResolution() {
		return c.resolvePrompt(evt.toolCallID())
	}
	incomingToolCallID := strings.TrimSpace(transcriptPromptToolCallID(evt.prompt))
	if m.ask.hasCurrent() && strings.TrimSpace(transcriptPromptToolCallID(m.ask.current.prompt)) == incomingToolCallID {
		m.ask.current.prompt = evt.prompt
		m.ask.current.statusPreview = evt.statusPreview
		return m.scheduleCurrentQuestionProjection()
	}
	if !m.ask.hasCurrent() {
		c.setActiveAsk(evt)
		if m.inputMode() == uiInputModeMain && (m.view.Mode() == "" || m.view.Mode() == tui.ModeOngoing) {
			m.setInputMode(uiInputModeAsk)
		}
		return m.scheduleCurrentQuestionProjection()
	}
	for i, queued := range m.ask.queue {
		if queued.toolCallID() == incomingToolCallID {
			m.ask.queue[i] = evt
			return nil
		}
	}
	m.ask.queue = append(m.ask.queue, evt)
	return nil
}

func (c uiAskController) resolvePrompt(toolCallID string) tea.Cmd {
	m := c.model
	targetID := strings.TrimSpace(toolCallID)
	filteredQueue := m.ask.queue[:0]
	for _, queued := range m.ask.queue {
		if strings.TrimSpace(transcriptPromptToolCallID(queued.prompt)) == targetID {
			continue
		}
		filteredQueue = append(filteredQueue, queued)
	}
	m.ask.queue = filteredQueue
	if !m.ask.hasCurrent() || strings.TrimSpace(transcriptPromptToolCallID(m.ask.current.prompt)) != targetID {
		return nil
	}
	return c.advancePromptHead()
}

func (c uiAskController) reconcileSnapshot(prompts []*transcriptpb.Prompt, previews map[string]string) tea.Cmd {
	m := c.model
	m.ask.queue = nil
	if len(prompts) == 0 && !m.ask.hasCurrent() {
		return nil
	}
	eventAt := func(prompt *transcriptpb.Prompt) askEvent {
		event := m.transcriptPromptEvent(prompt)
		event.statusPreview = previews[event.toolCallID()]
		event.origin = promptDeliveryHydration
		return event
	}
	if len(prompts) == 0 {
		return c.advancePromptHead()
	}
	head := eventAt(prompts[0])
	replaceHead := m.ask.hasCurrent() && head.toolCallID() != m.ask.current.toolCallID()
	if replaceHead {
		m.ask.queue = append(m.ask.queue, head)
	}
	for _, prompt := range prompts[1:] {
		m.ask.queue = append(m.ask.queue, eventAt(prompt))
	}
	if replaceHead {
		return c.advancePromptHead()
	}
	return c.acceptEvent(head)
}

func (c uiAskController) advancePromptHead() tea.Cmd {
	m := c.model
	ownsInput := m.surface() == uiSurfaceOngoingTranscript || m.surface() == uiSurfaceAsk
	deliveryCmd := c.cancelActiveDelivery()
	m.ask.answerAccepted = false
	if len(m.ask.queue) > 0 {
		next := m.ask.queue[0]
		m.ask.queue = m.ask.queue[1:]
		c.setActiveAsk(next)
		if ownsInput {
			m.restorePrimaryInputMode()
		}
		return batchCmds(deliveryCmd, m.scheduleCurrentQuestionProjection())
	}
	m.ask.current = nil
	m.ask.currentToken = nextNonZeroToken(m.ask.currentToken)
	m.ask.activeProjection = nil
	m.ask.latestDesiredProjection = nil
	m.ask.selectedOption = nil
	m.clearAskInput()
	m.ask.freeform = false
	m.ask.freeformMode = askFreeformModeGeneric
	m.ask.chosenApproval = nil
	m.ask.dedicated = nil
	if ownsInput {
		m.restorePrimaryInputMode()
	}
	if m.surface() == uiSurfaceAsk {
		return batchCmds(deliveryCmd, m.activateSurface(uiSurfaceOngoingTranscript))
	}
	return deliveryCmd
}

func (c uiAskController) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m := c.model
	if !m.ask.hasCurrent() {
		return m, nil
	}
	if msg.Type != tea.KeyEnter && msg.Type != keyTypeShiftEnterCSI {
		m.inputController().clearPendingCSIShiftEnter()
	}
	req := m.ask.current.prompt
	if c.handleDedicatedNavigation(msg) {
		return m, nil
	}
	if c.handleChoiceShortcut(msg) {
		return m, nil
	}
	if m.askEditorAcceptsInput() && isClipboardPasteKey(msg) {
		m.focusDedicatedAskEditor()
		return m, m.pasteClipboardCmd(uiClipboardPasteTargetAsk)
	}
	if m.askEditorAcceptsInput() && applySharedInputEditKeyForGOOS(msg, &m.ask.editor, runtime.GOOS).Handled {
		m.focusDedicatedAskEditor()
		return m, nil
	}
	if m.askEditorAcceptsInput() && applySharedInputMovementKey(msg, &m.ask.editor) {
		m.focusDedicatedAskEditor()
		return m, nil
	}

	switch msg.Type {
	case tea.KeyCtrlC:
		return c.handleCtrlC()
	case tea.KeyEsc:
		deliveryCmd := c.cancelActiveDelivery()
		return m, batchCmds(deliveryCmd, c.answer(clientui.PromptAnswer{}, errors.New("question canceled")))
	case tea.KeyTab:
		if presentation := m.ask.dedicated; presentation != nil && !m.askHasAnswerFocus() {
			if transcriptPromptIsApproval(req) {
				if m.ask.chosenApproval == nil {
					return m, nil
				}
				m.ask.freeformMode = askFreeformModeApprovalCommentary
			}
			focus := askFocusReading
			presentation.freeformReturn = &focus
			m.ask.freeform = true
			m.focusDedicatedAskEditor()
			return m, nil
		}
		if m.ask.freeform {
			presentation := m.ask.dedicated
			dedicatedApprovalReturn := transcriptPromptIsApproval(req) && presentation != nil && presentation.freeformReturn != nil
			inlineApprovalReturn := transcriptPromptIsApproval(req) && presentation == nil &&
				m.ask.freeformMode == askFreeformModeApprovalCommentary
			if !askSupportsDraftRoundTrip(req) && !dedicatedApprovalReturn && !inlineApprovalReturn {
				return m, nil
			}
			m.ask.freeform = false
			if presentation := m.ask.dedicated; presentation != nil && presentation.freeformReturn != nil {
				presentation.focus = *presentation.freeformReturn
				if presentation.focus == askFocusReading {
					presentation.row = 0
					presentation.scroll = 0
				} else if m.ask.selectedOption != nil {
					if rows, ok := m.layout().askDocument(m.layout().effectiveWidth()).options[*m.ask.selectedOption]; ok {
						presentation.row = rows.start
					}
				}
				presentation.freeformReturn = nil
			}
			return m, nil
		}
		if presentation := m.ask.dedicated; presentation != nil {
			focus := presentation.focus
			presentation.freeformReturn = &focus
		}
		if approvalSupportsCommentary(req) {
			decision, ok := selectedApprovalDecision(req, m.ask.selectedOption)
			m.ask.freeformMode = askFreeformModeApprovalCommentary
			if ok {
				if m.ask.chosenApproval != nil && *m.ask.chosenApproval != decision {
					m.clearAskInput()
				}
				m.ask.chosenApproval = &decision
			}
		}
		m.ask.freeform = true
		m.focusDedicatedAskEditor()
		return m, nil
	case tea.KeyEnter:
		if !m.askHasVisibleAnswerFocus() {
			return m, nil
		}
		if m.ask.activeDelivery != nil {
			return m, m.sendTransientStatusWithNoticeID("Answer is already sending", uiStatusNoticeInfo, transientStatusDuration, uiStatusNoticeReplace, askAnswerSendingNoticeID)
		}
		if m.ask.answerAccepted {
			return m, nil
		}
		if !m.ask.freeform && askOptionCount(req) > 0 && m.ask.selectedOption == nil {
			return m, nil
		}
		m.inputController().normalizePendingCSIShiftEnterOnEnter()
		if m.ask.freeform {
			commentary := strings.TrimSpace(m.ask.editor.Text())
			if askRequiresFreeformSelectionCommentary(req, m.ask.selectedOption) && commentary == "" {
				return m, sequenceCmds(
					c.model.sendTransientStatusWithNoticeID("Write your response before submitting the freeform option", uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""),
					ringBellCmd(),
				)
			}
			resp := clientui.PromptAnswer{FreeformAnswer: commentary}
			if optionNumber, ok := selectedAskOptionNumber(req, m.ask.selectedOption); ok {
				presentation := m.ask.dedicated
				if presentation == nil || presentation.freeformReturn == nil || *presentation.freeformReturn == askFocusAnswer {
					resp.SelectedOptionNumber = textutil.Value(optionNumber)
				}
			}
			if transcriptPromptIsApproval(req) {
				if m.ask.freeformMode == askFreeformModeApprovalCommentary {
					decision := c.commentaryDecision()
					if decision == nil {
						return m, nil
					}
					resp = approvalPromptAnswer(*decision, commentary)
					return m, c.answer(resp, nil)
				}
			}
			return m, c.answer(resp, nil)
		}
		optionCount := askOptionCount(req)
		if optionCount == 0 {
			m.ask.freeform = true
			return m, nil
		}
		if askHasFreeformSelectionOption(req) &&
			m.ask.selectedOption != nil &&
			*m.ask.selectedOption == len(askVisibleOptions(req)) {
			commentary := strings.TrimSpace(m.ask.editor.Text())
			if commentary == "" {
				m.ask.freeform = true
				return m, nil
			}
			return m, c.answer(clientui.PromptAnswer{FreeformAnswer: commentary}, nil)
		}
		resp := clientui.PromptAnswer{}
		if decision, ok := selectedApprovalDecision(req, m.ask.selectedOption); ok {
			commentary := ""
			if m.ask.dedicated == nil {
				commentary = strings.TrimSpace(m.ask.editor.Text())
			}
			resp = approvalPromptAnswer(decision, commentary)
		} else if optionNumber, ok := selectedAskOptionNumber(req, m.ask.selectedOption); ok {
			resp.SelectedOptionNumber = textutil.Value(optionNumber)
			if commentary := strings.TrimSpace(m.ask.editor.Text()); askSupportsDraftRoundTrip(req) && commentary != "" {
				resp.FreeformAnswer = commentary
			}
		} else {
			return m, nil
		}
		return m, c.answer(resp, nil)
	case tea.KeyUp:
		if m.ask.freeform {
			m.moveAskCursorVertical(-1)
			return m, nil
		}
		c.selectAdjacentOption(-1)
		return m, nil
	case tea.KeyDown:
		if m.ask.freeform {
			m.moveAskCursorVertical(1)
			return m, nil
		}
		c.selectAdjacentOption(1)
		return m, nil
	case tea.KeyCtrlJ, keyTypeShiftEnterCSI:
		if !m.askEditorAcceptsInput() {
			return m, nil
		}
		m.insertAskInputRunes([]rune{'\n'})
		if msg.Type == keyTypeShiftEnterCSI {
			m.inputController().markPendingCSIShiftEnter()
		}
		return m, nil
	case tea.KeySpace:
		if m.askEditorAcceptsInput() {
			m.insertAskInputRunes([]rune{' '})
		}
		return m, nil
	case tea.KeyHome, tea.KeyCtrlA:
		if m.askEditorAcceptsInput() {
			m.ask.editor.MoveLineStart()
			m.focusDedicatedAskEditor()
		}
		return m, nil
	case tea.KeyEnd, tea.KeyCtrlE, tea.KeyCtrlEnd:
		if m.askEditorAcceptsInput() {
			m.ask.editor.MoveLineEnd()
			m.focusDedicatedAskEditor()
		}
		return m, nil
	default:
		if isShiftEnterKey(msg) {
			if !m.askEditorAcceptsInput() {
				return m, nil
			}
			m.insertAskInputRunes([]rune{'\n'})
			return m, nil
		}
		if m.askEditorAcceptsInput() && msg.Type == tea.KeyRunes {
			m.insertAskInputRunes(msg.Runes)
			return m, nil
		}
		return m, nil
	}
}

func (c uiAskController) handleCtrlC() (tea.Model, tea.Cmd) {
	m := c.model
	deliveryCmd := c.cancelActiveDelivery()
	_, runtimeCtrlCCmd := m.inputController().handleRuntimeCtrlC(nil)
	m.activity = uiActivityInterrupted
	return m, batchCmds(deliveryCmd, runtimeCtrlCCmd, m.interruptedStatusNoticeCmd())
}

func (c uiAskController) selectAdjacentOption(direction int) {
	m := c.model
	optionCount := askOptionCount(m.ask.current.prompt)
	if optionCount == 0 {
		return
	}
	selected := 0
	if m.ask.selectedOption == nil {
		if direction < 0 {
			selected = optionCount - 1
		}
	} else {
		selected = min(max(*m.ask.selectedOption+direction, 0), optionCount-1)
	}
	m.ask.selectedOption = &selected
	c.chooseFocusedApproval()
}

func (c uiAskController) renderPriorityPromptLines() []askPromptLine {
	m := c.model
	if !m.ask.hasCurrent() {
		return nil
	}
	req := m.ask.current.prompt
	if isApprovalCommentaryPrompt(req, m.ask.freeform, m.ask.freeformMode) {
		decision := c.commentaryDecision()
		if decision == nil {
			return []askPromptLine{
				{Text: "Select an Approval decision before submitting", Kind: askPromptLineKindHint},
				{Kind: askPromptLineKindInput, InputPrefix: "› ", InputEditor: m.ask.editor, ShowsCursor: true},
			}
		}
		return []askPromptLine{
			{Text: fmt.Sprintf("Commentary for %s:", tui.ApprovalDecisionLabel(*decision)), Kind: askPromptLineKindHint},
			{Kind: askPromptLineKindInput, InputPrefix: "› ", InputEditor: m.ask.editor, ShowsCursor: true},
		}
	}
	lines := make([]askPromptLine, 0)
	if askOptionCount(req) > 0 && !m.ask.freeform {
		visibleOptions := askVisibleOptions(req)
		for i, s := range visibleOptions {
			selected := m.askHasAnswerFocus() && m.ask.selectedOption != nil && i == *m.ask.selectedOption
			recommended := askOptionIsRecommended(req, i)
			marker := "  "
			if selected {
				marker = "✔︎ "
			} else if recommended {
				marker = "★ "
			}
			text := fmt.Sprintf("%s%d. %s", marker, i+1, s)
			mutedSuffix := ""
			if recommended {
				mutedSuffix = " • recommended"
				text += mutedSuffix
			}
			lines = append(lines, askPromptLine{Text: text, Kind: askPromptLineKindOption, Selected: selected, Recommended: recommended, MutedSuffix: mutedSuffix, Option: textutil.Value(i)})
		}
		if askHasFreeformSelectionOption(req) {
			idx := len(visibleOptions) + 1
			selected := m.askHasAnswerFocus() &&
				m.ask.selectedOption != nil &&
				*m.ask.selectedOption == len(visibleOptions)
			prefix := "  "
			if selected {
				prefix = "✔︎ "
			}
			lines = append(lines, askPromptLine{Text: fmt.Sprintf("%s0. %s", prefix, askFreeformSelectionOptionText), Kind: askPromptLineKindOption, Selected: selected, Option: textutil.Value(idx - 1)})
		}
		if (askSupportsDraftRoundTrip(req) ||
			(approvalSupportsCommentary(req) && m.ask.freeformMode == askFreeformModeApprovalCommentary)) &&
			askHasPendingFreeformDraft(m.ask.editor.Text()) {
			lines = append(lines, askPromptLine{Kind: askPromptLineKindInput, Disabled: true, InputPrefix: "› ", InputEditor: m.ask.editor, ShowsCursor: false})
			return lines
		}
		hint := "Tab to add commentary • Enter to submit"
		if approvalSupportsCommentary(req) {
			hint = "Tab to add commentary • Enter to submit"
		}
		lines = append(lines, askPromptLine{Text: hint, Kind: askPromptLineKindHint})
		return lines
	}

	lines = append(lines, askPromptLine{Kind: askPromptLineKindInput, InputPrefix: "› ", InputEditor: m.ask.editor, ShowsCursor: true})
	hint := "Enter to submit"
	if askSupportsDraftRoundTrip(req) {
		hint = "Tab to return to picker • Enter to submit"
	}
	lines = append(lines, askPromptLine{Text: hint, Kind: askPromptLineKindHint})
	return lines
}

func (c uiAskController) answer(resp clientui.PromptAnswer, err error) tea.Cmd {
	m := c.model
	if !m.ask.hasCurrent() {
		return nil
	}
	currentToolCallID := strings.TrimSpace(transcriptPromptToolCallID(m.ask.current.prompt))
	answerToolCallID := strings.TrimSpace(string(resp.ToolCallID))
	if answerToolCallID != "" && answerToolCallID != currentToolCallID {
		return nil
	}
	if answerToolCallID == "" {
		resp.ToolCallID = runtimeids.ToolCallID(currentToolCallID)
	} else {
		resp.ToolCallID = runtimeids.ToolCallID(answerToolCallID)
	}
	active, cmd, deliveryErr := m.promptAnswers.delivery(m.ask.current.prompt, resp, err)
	if deliveryErr != nil {
		return m.sendTransientStatusWithNoticeID(deliveryErr.Error(), uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, "")
	}
	m.ask.activeDelivery = active
	return cmd
}

func (c uiAskController) setActiveAsk(evt askEvent) {
	m := c.model
	m.ask.answerAccepted = false
	current := evt
	m.ask.currentToken = nextNonZeroToken(m.ask.currentToken)
	m.ask.current = &current
	m.ask.activeProjection = nil
	m.ask.latestDesiredProjection = nil
	m.ask.selectedOption = nil
	m.clearAskInput()
	m.ask.freeform = askOptionCount(current.prompt) == 0
	m.ask.freeformMode = askFreeformModeGeneric
	m.ask.chosenApproval = nil
	if m.ask.dedicated != nil {
		m.ask.dedicated = &askDedicatedPresentation{focus: askFocusReading}
	}
}

func (c uiAskController) commentaryDecision() *clientui.ApprovalDecision {
	if c.model.ask.chosenApproval != nil {
		return c.model.ask.chosenApproval
	}
	if c.model.ask.dedicated == nil {
		if decision, ok := selectedApprovalDecision(c.model.ask.current.prompt, c.model.ask.selectedOption); ok {
			return &decision
		}
	}
	return nil
}

func (c uiAskController) cancelActiveDelivery() tea.Cmd {
	m := c.model
	if m == nil || m.ask.activeDelivery == nil {
		return nil
	}
	m.ask.activeDelivery.cancelPending()
	m.ask.activeDelivery = nil
	if m.transientStatusNoticeID == askAnswerSendingNoticeID {
		return m.advanceTransientStatusQueue()
	}
	return nil
}

func (c uiAskController) applyDeliveryResult(result promptAnswerDeliveryResultMsg) tea.Cmd {
	m := c.model
	if m == nil || !m.ask.activeDelivery.matches(result.key, result.generation) {
		return nil
	}
	deliveryCmd := c.cancelActiveDelivery()
	if result.err == nil {
		m.ask.answerAccepted = result.outcome != nil && *result.outcome == promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_RESOLVED
	} else if !errors.Is(result.err, context.Canceled) && !runtimeattach.IsRuntimeConnectionError(result.err) {
		deliveryCmd = batchCmds(deliveryCmd, m.sendTransientStatusWithNoticeID(result.err.Error(), uiStatusNoticeError, transientStatusDuration, uiStatusNoticeReplace, ""))
	}
	m.layout().syncViewport()
	return m.batchWithNativeOngoingRepaint(deliveryCmd)
}

func askVisibleOptions(req *transcriptpb.Prompt) []string {
	if approval := req.GetApproval(); approval != nil {
		out := make([]string, len(approval.Options))
		for index, decision := range transcriptPromptApprovalOptions(req) {
			out[index] = tui.ApprovalDecisionLabel(decision)
		}
		return out
	}
	return req.GetQuestion().GetSuggestions()
}

func approvalSupportsCommentary(req *transcriptpb.Prompt) bool {
	if !transcriptPromptIsApproval(req) {
		return false
	}
	return len(askVisibleOptions(req)) > 0
}

func askHasFreeformSelectionOption(req *transcriptpb.Prompt) bool {
	if transcriptPromptIsApproval(req) {
		return false
	}
	return len(askVisibleOptions(req)) > 0
}

func askOptionCount(req *transcriptpb.Prompt) int {
	count := len(askVisibleOptions(req))
	if askHasFreeformSelectionOption(req) {
		count++
	}
	return count
}

func isApprovalCommentaryPrompt(req *transcriptpb.Prompt, freeform bool, mode askFreeformMode) bool {
	if !freeform || mode != askFreeformModeApprovalCommentary {
		return false
	}
	return transcriptPromptIsApproval(req)
}

func selectedApprovalDecision(req *transcriptpb.Prompt, selectedOption *int) (clientui.ApprovalDecision, bool) {
	if !transcriptPromptIsApproval(req) || selectedOption == nil ||
		*selectedOption < 0 || *selectedOption >= len(transcriptPromptApprovalOptions(req)) {
		return "", false
	}
	return transcriptPromptApprovalOptions(req)[*selectedOption], true
}

func approvalPromptAnswer(decision clientui.ApprovalDecision, commentary string) clientui.PromptAnswer {
	return clientui.PromptAnswer{Approval: &clientui.ApprovalPromptAnswer{Decision: decision, Commentary: commentary}}
}

func selectedAskOptionNumber(req *transcriptpb.Prompt, selectedOption *int) (int, bool) {
	if transcriptPromptIsApproval(req) || selectedOption == nil {
		return 0, false
	}
	visibleOptions := askVisibleOptions(req)
	if *selectedOption < 0 || *selectedOption >= len(visibleOptions) {
		return 0, false
	}
	return *selectedOption + 1, true
}

func askOptionIsRecommended(req *transcriptpb.Prompt, index int) bool {
	if transcriptPromptIsApproval(req) {
		return false
	}
	return req.GetQuestion().GetRecommendedOptionIndex() == int32(index+1)
}

func askRequiresFreeformSelectionCommentary(req *transcriptpb.Prompt, selectedOption *int) bool {
	if !askHasFreeformSelectionOption(req) {
		return false
	}
	return selectedOption != nil && *selectedOption == len(askVisibleOptions(req))
}

func askHasPendingFreeformDraft(input string) bool {
	return strings.TrimSpace(input) != ""
}

func askSupportsDraftRoundTrip(req *transcriptpb.Prompt) bool {
	return !transcriptPromptIsApproval(req) && len(askVisibleOptions(req)) > 0
}

func transcriptPromptIsApproval(prompt *transcriptpb.Prompt) bool {
	return prompt.GetApproval() != nil
}

func transcriptPromptToolCallID(prompt *transcriptpb.Prompt) string {
	if approval := prompt.GetApproval(); approval != nil {
		return approval.ToolCallId
	}
	return prompt.GetQuestion().GetToolCallId()
}

func transcriptPromptSessionID(prompt *transcriptpb.Prompt) string {
	if approval := prompt.GetApproval(); approval != nil {
		return approval.SessionId
	}
	return prompt.GetQuestion().GetSessionId()
}

func transcriptPromptStepID(prompt *transcriptpb.Prompt) string {
	if approval := prompt.GetApproval(); approval != nil {
		return approval.StepId
	}
	return prompt.GetQuestion().GetStepId()
}

func transcriptPromptQuestion(prompt *transcriptpb.Prompt) string {
	if approval := prompt.GetApproval(); approval != nil {
		return approval.GetQuestion()
	}
	return prompt.GetQuestion().GetQuestion()
}

func transcriptPromptCreatedAt(prompt *transcriptpb.Prompt) time.Time {
	if approval := prompt.GetApproval(); approval != nil {
		return approval.CreatedAt.AsTime()
	}
	return prompt.GetQuestion().GetCreatedAt().AsTime()
}

func transcriptPromptApprovalOptions(prompt *transcriptpb.Prompt) []clientui.ApprovalDecision {
	options := prompt.GetApproval().GetOptions()
	decisions := make([]clientui.ApprovalDecision, len(options))
	for index, option := range options {
		decisions[index] = protoapi.ApprovalDecisionFromProto(option.Decision)
	}
	return decisions
}
