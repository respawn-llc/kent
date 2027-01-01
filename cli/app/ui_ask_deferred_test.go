package app

import (
	"strings"
	"testing"

	"core/cli/tui"
	tea "github.com/charmbracelet/bubbletea"
)

func TestAskEventDefersWhileDetailModeActive(t *testing.T) {
	m, control := newProjectedPromptTestUIModel(t)
	ringer := &countRinger{}
	m.promptAttention = newUnfocusedBellHooks(ringer)
	m.terminalGeometry = terminalGeometryKnown(90, 12)
	testSetMainInput(m, "hidden draft")
	m.layout().syncViewport()

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.view.Mode() != tui.ModeDetail {
		t.Fatalf("expected detail mode, got %q", m.view.Mode())
	}

	next, projectionCommand := m.Update(askEventMsg{event: testQuestionAskEvent("ask-1", "Proceed?", "Yes", "No")})
	m = next.(*uiModel)
	m = updateUIModel(t, m, projectionCommand())
	if got := m.inputMode(); got != uiInputModeMain {
		t.Fatalf("expected detail mode to defer ask input, got %q", got)
	}
	if ringer.total() != 0 {
		t.Fatal("hidden detail-mode ask emitted attention before becoming visible")
	}

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	if testMainInput(m) != "hidden draft" {
		t.Fatalf("expected deferred ask not to mutate hidden main input, got %q", testMainInput(m))
	}

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyPgUp})

	if len(control.batchRequests) != 0 {
		t.Fatal("did not expect ask answered before leaving detail mode")
	}

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.view.Mode() != tui.ModeOngoing {
		t.Fatalf("expected ongoing mode, got %q", m.view.Mode())
	}
	if got := m.inputMode(); got != uiInputModeAsk {
		t.Fatalf("expected ask input after leaving detail mode, got %q", got)
	}
	if ringer.total() != 1 {
		t.Fatalf("visible ask attention count = %d, want 1 after leaving detail mode", ringer.total())
	}
	view := stripANSIAndTrimRight(m.View())
	if !strings.Contains(view, "Proceed?") {
		t.Fatalf("expected ask prompt visible after returning to ongoing mode, got %q", view)
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(*uiModel)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = runPromptDeliveryCommand(t, next.(*uiModel), cmd)
	request := requirePromptAnswerBatchRequest(t, control)
	entry := requireQuestionAnswerEntry(t, request)
	if entry.GetQuestionAnswer().SelectedOptionNumber == nil || *entry.GetQuestionAnswer().SelectedOptionNumber != 1 {
		t.Fatalf("expected explicitly selected first option, got %+v", request)
	}
}

func TestAskDeferredOversizedPromptReturnsDirectlyToAsk(t *testing.T) {
	model := sizedTestUIModel(newProjectedStaticUIModel(), 80, 12)
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyShiftTab})
	model = updateUIModel(t, model, askEventMsg{event: testQuestionAskEvent(
		"deferred-long", strings.Repeat("Question paragraph.\n\n", 20), "Continue",
	)})
	if model.surface() != uiSurfaceTranscriptDetail || model.inputMode() != uiInputModeMain {
		t.Fatal("hidden prompt changed detail focus")
	}
	next, command := model.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	model = next.(*uiModel)
	if model.surface() != uiSurfaceAsk || model.inputMode() != uiInputModeAsk || !model.altScreenActive {
		t.Fatal("return from detail did not choose the dedicated destination")
	}
	if command != nil {
		t.Fatal("detail-to-ask unexpectedly exited or re-entered alt-screen")
	}
}

func TestAskResolutionBehindProcessListKeepsItsInputMode(t *testing.T) {
	model := sizedTestUIModel(newProjectedStaticUIModel(), 80, 12)
	model.openProcessList()
	model.activateSurface(uiSurfaceProcessList)
	model = updateUIModel(t, model, askEventMsg{event: testQuestionAskEvent("deferred-first", "Question", "Continue")})
	model = updateUIModel(t, model, askEventMsg{event: testQuestionAskEvent("deferred-next", "Question", "Continue")})
	model = updateUIModel(t, model, askEventMsg{event: askEvent{resolvedToolCallID: "deferred-first"}})
	if model.surface() != uiSurfaceProcessList || model.inputMode() != uiInputModeProcessList {
		t.Fatal("deferred FIFO activation stole process-list input")
	}
	model = updateUIModel(t, model, askEventMsg{event: askEvent{resolvedToolCallID: "deferred-next"}})
	if model.surface() != uiSurfaceProcessList || model.inputMode() != uiInputModeProcessList || model.ask.hasCurrent() {
		t.Fatal("final deferred resolution changed process-list input")
	}
}

func TestAskEventDefersWhileProcessListOverlayIsOpen(t *testing.T) {
	m, control := newProjectedPromptTestUIModel(t)
	ringer := &countRinger{}
	m.promptAttention = newUnfocusedBellHooks(ringer)
	m.terminalGeometry = terminalGeometryKnown(100, 14)
	testSetMainInput(m, "/ps")

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.processList.overlay == nil || m.surface() != uiSurfaceProcessList {
		t.Fatalf("expected process list surface open, visible=%t surface=%q", m.processList.overlay != nil, m.surface())
	}

	next, projectionCommand := m.Update(askEventMsg{event: testQuestionAskEvent("ask-1", "Pick one", "a", "b")})
	m = next.(*uiModel)
	m = updateUIModel(t, m, projectionCommand())
	if got := m.inputMode(); got != uiInputModeProcessList {
		t.Fatalf("expected process list to keep input focus while ask is pending, got %q", got)
	}
	if ringer.total() != 0 {
		t.Fatal("hidden process-list ask emitted attention before becoming visible")
	}

	if len(control.batchRequests) != 0 {
		t.Fatal("did not expect ask answered while process list overlay was open")
	}

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.processList.overlay != nil {
		t.Fatal("expected esc to close process list overlay")
	}
	if m.view.Mode() != tui.ModeOngoing {
		t.Fatalf("expected ongoing mode after closing process list, got %q", m.view.Mode())
	}
	if got := m.inputMode(); got != uiInputModeAsk {
		t.Fatalf("expected ask to become interactive after closing process list, got %q", got)
	}
	if ringer.total() != 1 {
		t.Fatalf("visible ask attention count = %d, want 1 after closing process list", ringer.total())
	}
	view := stripANSIAndTrimRight(m.View())
	if !strings.Contains(view, "Pick one") {
		t.Fatalf("expected deferred ask prompt visible after closing process list, got %q", view)
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(*uiModel)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = runPromptDeliveryCommand(t, next.(*uiModel), cmd)
	request := requirePromptAnswerBatchRequest(t, control)
	entry := requireQuestionAnswerEntry(t, request)
	if entry.GetQuestionAnswer().SelectedOptionNumber == nil || *entry.GetQuestionAnswer().SelectedOptionNumber != 1 {
		t.Fatalf("expected explicitly selected first option, got %+v", request)
	}
}

func TestDetailModeIgnoresHiddenMainInputKeys(t *testing.T) {
	m := newProjectedStaticUIModel()
	m.terminalGeometry = terminalGeometryKnown(90, 12)
	testSetMainInput(m, "draft")
	m.layout().syncViewport()

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if m.view.Mode() != tui.ModeDetail {
		t.Fatalf("expected detail mode, got %q", m.view.Mode())
	}

	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyBackspace})
	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if testMainInput(m) != "draft" {
		t.Fatalf("expected hidden main input unchanged in detail mode, got %q", testMainInput(m))
	}
}
