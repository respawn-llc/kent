package app

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"

	"core/cli/internal/pathdisplay"
	"core/cli/tui"
	"core/cli/tui/transcriptrender"
	"core/shared/clientui"
	"core/shared/protoapi"

	tea "github.com/charmbracelet/bubbletea"
)

type questionRenderIdentity struct {
	questionSource   string
	terminalWidth    int
	theme            string
	linkPresentation transcriptrender.MarkdownLinkPresentation
}

type questionRenderRequest struct {
	ask      *askEvent
	identity questionRenderIdentity
}

type questionRenderResultMsg struct {
	request             *questionRenderRequest
	rows                []string
	notificationPreview string
	err                 error
	stack               []byte
}

type activeQuestionProjection struct {
	renderedAt               questionRenderIdentity
	rows                     []string
	pendingActivationPreview *string
}

type questionProjector func(questionRenderIdentity) questionRenderResultMsg

func projectAskQuestionMarkdown(identity questionRenderIdentity) questionRenderResultMsg {
	return questionRenderResultMsg{
		rows: tui.RenderAskQuestionMarkdownLines(
			identity.questionSource,
			identity.theme,
			identity.terminalWidth,
			identity.linkPresentation,
		),
	}
}

func (m *uiModel) currentQuestionRenderIdentity() (questionRenderIdentity, bool) {
	if m == nil || !m.ask.hasCurrent() {
		return questionRenderIdentity{}, false
	}
	size := m.terminalGeometry.Size()
	if size == nil || size.width < 1 {
		return questionRenderIdentity{}, false
	}
	prompt := m.ask.current.prompt
	question := transcriptPromptQuestion(prompt)
	if targets := prompt.GetApproval().GetAccessTargets(); len(targets) > 0 {
		displayTargets := protoapi.FileAccessTargetsFromProto(targets)
		for index := range displayTargets {
			displayTargets[index].RequestedPath = pathdisplay.Compact(displayTargets[index].RequestedPath, nil)
			displayTargets[index].ResolvedPath = pathdisplay.Compact(displayTargets[index].ResolvedPath, nil)
		}
		question = clientui.FormatFileAccessApprovalMarkdown(displayTargets)
	}
	return questionRenderIdentity{
		questionSource:   question,
		terminalWidth:    size.width,
		theme:            m.theme,
		linkPresentation: m.markdownLinks,
	}, true
}

func (m *uiModel) scheduleCurrentQuestionProjection() tea.Cmd {
	identity, ok := m.currentQuestionRenderIdentity()
	if !ok {
		return nil
	}
	if m.ask.activeProjection != nil && m.ask.activeProjection.renderedAt == identity {
		m.ask.latestDesiredProjection = nil
		return nil
	}
	m.ask.latestDesiredProjection = &identity
	return m.startLatestDesiredQuestionProjection()
}

func (m *uiModel) startLatestDesiredQuestionProjection() tea.Cmd {
	desired := m.ask.latestDesiredProjection
	if desired == nil || m.ask.inFlightProjection != nil {
		return nil
	}
	request := &questionRenderRequest{
		ask:      m.ask.current,
		identity: *desired,
	}
	m.ask.inFlightProjection = request
	projector := m.questionProjector
	return func() tea.Msg {
		if projector == nil {
			return questionRenderResultMsg{
				request: request,
				err:     errors.New("ask question Markdown projector is not configured"),
				stack:   debug.Stack(),
			}
		}
		result := projector(request.identity)
		result.request = request
		if result.err == nil {
			result.notificationPreview = projectedQuestionNotificationPreview(result.rows)
		}
		if result.err != nil && len(result.stack) == 0 {
			result.stack = debug.Stack()
		}
		return result
	}
}

func (m *uiModel) applyQuestionRenderResult(result questionRenderResultMsg) (tea.Cmd, bool) {
	inFlight := m.ask.inFlightProjection
	if inFlight == nil || result.request != inFlight {
		return nil, false
	}
	m.ask.inFlightProjection = nil
	desired := m.ask.latestDesiredProjection
	if inFlight.ask != m.ask.current ||
		desired == nil ||
		inFlight.identity != *desired {
		return m.startLatestDesiredQuestionProjection(), false
	}
	if result.err != nil {
		return m.handleQuestionProjectionError(result), false
	}
	initialActivation := m.ask.activeProjection == nil
	activationPending := m.ask.current.origin == promptDeliveryLive &&
		(initialActivation || m.ask.activeProjection.pendingActivationPreview != nil)
	var pendingActivationPreview *string
	if activationPending {
		preview := result.notificationPreview
		pendingActivationPreview = &preview
	}
	m.ask.activeProjection = &activeQuestionProjection{
		renderedAt:               inFlight.identity,
		rows:                     append([]string(nil), result.rows...),
		pendingActivationPreview: pendingActivationPreview,
	}
	m.ask.latestDesiredProjection = nil
	m.notifyPendingTranscriptPromptActivation()
	return nil, true
}

func (m *uiModel) handleQuestionProjectionError(result questionRenderResultMsg) tea.Cmd {
	toolCallID := ""
	if m.ask.current != nil {
		toolCallID = transcriptPromptToolCallID(m.ask.current.prompt)
	}
	m.logf(
		"ask.question_projection.error tool_call_id=%q rendered_at=%+v desired=%+v delivery_generation=%s err=%q stack=%s",
		toolCallID,
		questionRenderIdentityDiagnosticsFor(m.ask.activeProjection),
		questionRenderIdentityDiagnostics(result.request.identity),
		activePromptDeliveryGeneration(m.ask.activeDelivery),
		result.err.Error(),
		result.stack,
	)
	return m.handleFatalUIError(
		fmt.Sprintf("Could not render the question prompt: %v", result.err),
		result.err,
	)
}

type questionRenderIdentityDiagnostic struct {
	QuestionBytes    int
	TerminalWidth    int
	Theme            string
	LinkPresentation transcriptrender.MarkdownLinkPresentation
}

func questionRenderIdentityDiagnostics(identity questionRenderIdentity) questionRenderIdentityDiagnostic {
	return questionRenderIdentityDiagnostic{
		QuestionBytes:    len(identity.questionSource),
		TerminalWidth:    identity.terminalWidth,
		Theme:            identity.theme,
		LinkPresentation: identity.linkPresentation,
	}
}

func questionRenderIdentityDiagnosticsFor(projection *activeQuestionProjection) *questionRenderIdentityDiagnostic {
	if projection == nil {
		return nil
	}
	diagnostic := questionRenderIdentityDiagnostics(projection.renderedAt)
	return &diagnostic
}

type promptDeliveryGenerationDiagnostic uint64

func (g *promptDeliveryGenerationDiagnostic) String() string {
	if g == nil {
		return "<none>"
	}
	return strconv.FormatUint(uint64(*g), 10)
}

func activePromptDeliveryGeneration(delivery *activePromptAnswerDelivery) *promptDeliveryGenerationDiagnostic {
	if delivery == nil {
		return nil
	}
	generation := promptDeliveryGenerationDiagnostic(delivery.generation)
	return &generation
}
