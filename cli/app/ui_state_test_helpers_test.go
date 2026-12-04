package app

import (
	"context"
	"core/cli/tui/ongoing"
	"core/cli/tui/transcriptrender"
	"core/shared/protoapi"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
	"testing"
)

func startTestSessionTranscriptEvents(ctx context.Context, sessionID string, readHistory sessionTranscriptHistoryReader, subscribe sessionTranscriptSubscriber, observers ...func(*transcriptpb.Message)) ongoingTranscriptEventStream {
	return startSessionTranscriptEvents(ctx, sessionID, readHistory, subscribe, transcriptrender.MarkdownLinkLabelOnly, observers...)
}

func (c *ongoingTranscriptController) Accept(message *transcriptpb.Message) (ongoing.Result, tea.Cmd, error) {
	return c.AcceptEvent(prepareTranscriptEvent(message, transcriptrender.MarkdownLinkLabelOnly))
}

func (m *uiModel) applyAdmittedTranscriptMessageState(message *transcriptpb.Message, admission runtimeTupleMergeResult) tea.Cmd {
	return m.applyPreparedTranscriptState(prepareTranscriptEvent(message, m.markdownLinks), admission)
}

func (m *uiModel) applyTranscriptHydration(hydration *transcriptpb.Hydration, admission runtimeTupleMergeResult) tea.Cmd {
	prepared := prepareTranscriptEvent(transcriptTestMessage(1, hydration), m.markdownLinks)
	return m.applyPreparedTranscriptHydration(hydration, admission, prepared.Previews.questions)
}

func (m *uiModel) reconcileTranscriptPrompts(prompts []*transcriptpb.Prompt) tea.Cmd {
	prepared := prepareTranscriptEvent(transcriptTestMessage(1, &transcriptpb.Hydration{PendingPrompts: prompts}), m.markdownLinks)
	return m.reconcilePreparedTranscriptPrompts(prompts, prepared.Previews.questions)
}
func testActiveAsk(m *uiModel) *askEvent {
	if m == nil {
		return nil
	}
	return m.ask.current
}

func testSetActiveAsk(m *uiModel, event *askEvent) {
	if m == nil {
		return
	}
	m.ask.currentToken = nextNonZeroToken(m.ask.currentToken)
	m.ask.current = event
	if event != nil {
		testInstallCurrentAskProjection(m)
		m.setInputMode(uiInputModeAsk)
		return
	}
	m.ask.activeProjection = nil
	m.restorePrimaryInputMode()
}

func testInstallCurrentAskProjection(m *uiModel) {
	if m == nil || m.ask.current == nil {
		return
	}
	identity, ok := m.currentQuestionRenderIdentity()
	if !ok {
		identity = questionRenderIdentity{
			questionSource:   transcriptPromptQuestion(m.ask.current.prompt),
			terminalWidth:    80,
			theme:            m.theme,
			linkPresentation: m.markdownLinks,
		}
	}
	result := projectAskQuestionMarkdown(questionRenderRequest{
		currentToken:   m.ask.currentToken,
		operationToken: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		identity:       identity,
		questionSource: identity.questionSource,
	})
	m.ask.activeProjection = &activeQuestionProjection{
		renderedAt: identity,
		rows:       result.rows,
	}
	m.ask.inFlightProjection = nil
	m.ask.latestDesiredProjection = nil
}

func testAskFreeform(m *uiModel) bool {
	if m == nil {
		return false
	}
	return m.ask.freeform
}

func testAskSelection(m *uiModel) *int {
	if m == nil {
		return nil
	}
	return m.ask.selectedOption
}

func testAskInput(m *uiModel) string {
	if m == nil {
		return ""
	}
	return m.ask.editor.Text()
}

func testAskInputCursor(m *uiModel) int {
	if m == nil {
		return 0
	}
	return runeOffsetForByteCursor(m.ask.editor.Text(), m.ask.editor.Cursor())
}

func testSetMainInput(m *uiModel, text string) {
	m.mainEditor.Replace(text)
	m.mainEditor.SetCursor(len(text))
}

func testSetMainInputAtRuneCursor(m *uiModel, text string, cursor int) {
	m.mainEditor.Replace(text)
	m.mainEditor.SetCursor(byteOffsetForRuneCursor(text, cursor))
}

func testMainInput(m *uiModel) string {
	return m.mainEditor.Text()
}

func testMainInputRuneCursor(m *uiModel) int {
	return runeOffsetForByteCursor(m.mainEditor.Text(), m.mainEditor.Cursor())
}

func testSetPromptHistorySelection(m *uiModel, selection int) {
	m.promptHistorySelection = &selection
}

func testSetAskInput(m *uiModel, text string) {
	m.ask.editor.Replace(text)
	m.ask.editor.SetCursor(len(text))
}

func testSetAskInputAtRuneCursor(m *uiModel, text string, cursor int) {
	m.ask.editor.Replace(text)
	m.ask.editor.SetCursor(byteOffsetForRuneCursor(text, cursor))
}

func testAskInputRuneCursor(m *uiModel) int {
	return runeOffsetForByteCursor(m.ask.editor.Text(), m.ask.editor.Cursor())
}

func testAskPaneContent(m *uiModel, width int) ([]uiInputPaneContentLine, *int) {
	height := 1
	if size := m.terminalGeometry.Size(); size != nil {
		height = size.height
	}
	viewport := m.layout().askInputViewport(width, inputContentLineLimit(height))
	if !viewport.cursor.Visible {
		return viewport.lines, nil
	}
	row := viewport.cursor.Row
	return viewport.lines, &row
}

func testVisibleAskPaneContent(m *uiModel, width int) ([]uiInputPaneContentLine, *int) {
	return testAskPaneContent(m, width)
}

func resolveAnsweredTestAskThroughTranscript(t *testing.T, m *uiModel) {
	t.Helper()
	active := testActiveAsk(m)
	if active == nil {
		t.Fatal("answered ask was resolved before the canonical transcript resolution")
	}
	if m.ask.activeDelivery == nil {
		t.Fatal("answered ask is not awaiting the canonical transcript resolution")
	}
	resolved := cloneTranscriptPromptForAsk(active.prompt)
	resolved.Status = transcriptpb.PromptStatus_PROMPT_STATUS_RESOLVED
	message := transcriptTestMessage(2, resolved)

	if err := protoapi.Validate(message); err != nil {
		t.Fatalf("validate prompt resolution transcript message: %v", err)
	}
	if cmd := m.applyAdmittedTranscriptMessageState(message, runtimeTupleMergeResult{}); cmd != nil {
		t.Fatal("prompt resolution transcript message unexpectedly returned a command")
	}
}
