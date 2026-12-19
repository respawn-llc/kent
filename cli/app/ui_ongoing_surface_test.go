package app

import (
	"bytes"
	"core/cli/tui/ongoing"
	"core/internal/testharness/pty"
	"core/internal/testharness/pty/analyzer"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"errors"
	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
	"reflect"
	"strings"
	"testing"
	"time"
)

func withUIOngoingTranscriptController(controller *ongoingTranscriptController) UIOption {
	return func(m *uiModel) {
		m.ongoingTranscript = controller
		m.terminalGeometry = terminalGeometryKnown(80, 24)
	}
}

func TestInitialHistoryReadUsesComposerSpinner(t *testing.T) {
	for _, test := range []struct {
		name  string
		event ongoingTranscriptEvent
	}{
		{name: "loaded", event: ongoingTranscriptEvent{Kind: ongoingTranscriptEventHistory, Page: &transcriptpb.Page{}}},
		{name: "failed", event: ongoingTranscriptEvent{Kind: ongoingTranscriptEventHistory, Err: errors.New("read failed")}},
		{name: "closed", event: ongoingTranscriptEvent{Kind: ongoingTranscriptEventClosed}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := sizedTestUIModel(newProjectedStaticUIModel(
				WithUIOngoingSurface(ongoing.NewSurface(&bytes.Buffer{}))), 80, 24)
			model.ongoingTranscript = newNoopOngoingTranscriptController(model.ongoingSurface, model.ongoingFrameInput)
			model.eventDispatcher = newUIEventDispatcher(make(chan ongoingTranscriptEvent))
			model.startSessionObservationLoads()
			if !model.statusLineSpinning() || !model.shouldAnimateSpinner() || model.spinnerTickToken == 0 {
				t.Fatal("initial history read did not activate composer spinner")
			}
			model.Update(test.event)
			if model.statusLineSpinning() {
				t.Fatal("finished history read left composer spinner active")
			}
			if test.event.Err != nil && model.transientStatusKind != uiStatusNoticeError {
				t.Fatal("failed history read did not surface an error notice")
			}
		})
	}
}

func TestNativeOngoingViewSuppressesBubbleTeaNormalBufferFrame(t *testing.T) {
	gate := newUIRendererOutputGateState()
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIRendererOutputGateState(gate),
		WithUIOngoingSurface(ongoing.NewSurface(&bytes.Buffer{}))), 40, 10)

	if got := m.View(); got != "" {
		t.Fatalf("ongoing View() = %q, want empty renderer frame", got)
	}

	var rendererOut bytes.Buffer
	writer := newUIRendererOutputGateWriter(&rendererOut, gate)
	if _, err := writer.Write([]byte("renderer frame")); err != nil {
		t.Fatalf("write renderer frame: %v", err)
	}
	if got := rendererOut.String(); got != "" {
		t.Fatalf("suppressed renderer frame leaked: %q", got)
	}
}

func TestNativeOngoingSurfaceWritesBypassRendererGate(t *testing.T) {
	gate := newUIRendererOutputGateState()
	gate.SetSuppressRendererWrites(true)
	var out bytes.Buffer
	renderer := newUIRendererOutputGateWriter(&out, gate)
	if _, err := renderer.Write([]byte("suppressed renderer frame")); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatal("suppressed renderer frame reached terminal output")
	}
	surface := ongoing.NewSurface(&out)

	if _, err := surface.Render(ongoing.FrameInput{
		Size:     ongoing.Size{Width: 20, Height: 3},
		Sections: []ongoing.FrameSection{{Kind: ongoing.FrameSectionStatus, Lines: []string{"ready"}}}}); err != nil {
		t.Fatalf("render ongoing surface: %v", err)
	}

	stream, err := analyzer.NewStream(pty.MustDimensions(3, 20))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Feed(out.Bytes()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := stream.ScreenSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snapshot.RenderText(), "ready") {
		t.Fatalf("ongoing surface did not bypass renderer suppression: %q", snapshot.RenderText())
	}
}

func TestNativeOngoingInitDefersRenderUntilWindowSizeKnown(t *testing.T) {
	var out bytes.Buffer
	m := newProjectedStaticUIModel(WithUIOngoingSurface(ongoing.NewSurface(&out)))

	_ = m.Init()

	if out.Len() != 0 {
		t.Fatalf("native ongoing init wrote before real window size: %q", out.String())
	}

	m.Update(tea.WindowSizeMsg{Width: 40, Height: 10})

	if out.Len() == 0 {
		t.Fatal("native ongoing surface did not render after first window size")
	}
}

func TestNativeOngoingHydrationWaitsForWindowSize(t *testing.T) {
	var out bytes.Buffer
	nativeSurface := ongoing.NewSurface(&out)
	spySurface := &ongoingSurfaceSpy{}
	m := newProjectedStaticUIModel(WithUIOngoingSurface(nativeSurface))
	m.ongoingTranscript = newNoopOngoingTranscriptController(spySurface, m.ongoingFrameInput)

	_ = m.Init()
	_, _ = m.Update(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: ongoingHydrationMessage(1)})
	if len(spySurface.calls) != 0 {
		t.Fatalf("surface calls before window size = %v, want none", spySurface.callKinds())
	}

	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	for _, call := range spySurface.calls {
		if call.name == "apply" {
			if got := call.frame.Size.Width; got != 80 {
				t.Fatalf("hydration frame width = %d, want 80", got)
			}
			return
		}
	}
	t.Fatal("hydration did not render after the window size was known")
}

func TestNativeOngoingAbsoluteFloorHoldsOnlyUnsupportedGeometry(t *testing.T) {
	var output bytes.Buffer
	gate := newUIRendererOutputGateState()
	surface := ongoing.NewSurface(&output)
	m := newProjectedStaticUIModel(WithUIOngoingSurface(surface), WithUIRendererOutputGateState(gate))
	m.ongoingTranscript = newNoopOngoingTranscriptController(surface, m.ongoingFrameInput)
	_ = m.Init()
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 3})
	if frame := m.View(); frame != "" {
		t.Fatalf("undersized ongoing painted a fallback frame: %q", frame)
	}
	var rendererOutput bytes.Buffer
	writer := newUIRendererOutputGateWriter(&rendererOutput, gate)
	if _, err := writer.Write([]byte("fallback frame")); err != nil {
		t.Fatal(err)
	}
	if rendererOutput.Len() != 0 {
		t.Fatal("undersized ongoing leaked renderer output")
	}
	hydration := ongoingHydrationMessage(1)
	m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventMessage, Message: hydration})
	before := output.Len()
	message := ongoingTranscriptMessage(2, reflect.TypeFor[*transcriptpb.Event_CommittedRow]())
	m.Update(ongoingTranscriptEvent{Kind: ongoingTranscriptEventMessage, Message: message})
	if output.Len() != before {
		t.Fatal("unsupported geometry delivered transcript")
	}
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 4})
	if !m.nativeOngoingSurfaceActive() || output.Len() == before {
		t.Fatal("four-row ongoing did not acquire ownership and drain transcript")
	}
	m.Update(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: ongoingTranscriptMessage(3, reflect.TypeFor[*transcriptpb.Event_ToolStart]()),
	})
	m.Update(ongoingTranscriptEvent{
		Kind: ongoingTranscriptEventMessage,
		Message: transcriptTestMessage(4, &transcriptpb.AssistantDelta{
			StreamId: runtimeids.NewAssistantStreamID().String(), StepId: ongoingTestStepID().String(),
			Phase: transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY, Delta: "volatile commentary",
		}),
	})
	m.pendingWorkRefresh.collection = runtimeinput.PendingWork{Items: []runtimeinput.PendingWorkItem{
		pendingWorkMessageForTest(runtimeinput.PendingWorkLaneSteer, "queued one"),
		pendingWorkMessageForTest(runtimeinput.PendingWorkLaneSteer, "queued two"),
	}}
	for index, height := range []int{8, 7, 8, 4} {
		transactionStart := output.Len()
		m.Update(tea.WindowSizeMsg{Width: 40, Height: height})
		before := output.Len()
		m.Update(ongoingTranscriptEvent{
			Kind:    ongoingTranscriptEventMessage,
			Message: ongoingTranscriptMessage(uint64(index+5), reflect.TypeFor[*transcriptpb.Event_CommittedRow]()),
		})
		if !m.nativeOngoingSurfaceActive() || output.Len() <= before {
			t.Fatalf("supported height %d stopped committed delivery", height)
		}
		stream, err := analyzer.NewStream(pty.MustDimensions(height, 40))
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Feed(output.Bytes()[transactionStart:]); err != nil {
			t.Fatal(err)
		}
		snapshot, err := stream.ScreenSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		divider := m.layout().inputPaneProjectionWithBudget(40, 1, uiThemeStyles(m.theme)).Lines[0]
		if visible := strings.Contains(snapshot.RenderText(), xansi.Strip(divider)); visible != (height >= 8) {
			t.Fatalf("mixed-content live visibility at %d rows = %t: screen=%q queue=%d tools=%d", height, visible, snapshot.RenderText(), len(m.layout().queuedMessages()), len(m.ongoingTranscript.liveReadModel.pendingTools))
		}
	}
	before = output.Len()
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 3})
	m.View()
	if output.Len() != before {
		t.Fatal("unsupported resize erased or repainted native content")
	}
}

func TestNativeOngoingFirstWindowSizeSuppressesDelayedRendererClearAfterHydration(t *testing.T) {
	var out bytes.Buffer
	gate := newUIRendererOutputGateState()
	surface := ongoing.NewSurface(&out)
	m := newProjectedStaticUIModel(
		WithUIRendererOutputGateState(gate),
		WithUIOngoingSurface(surface))
	m.ongoingTranscript = newNoopOngoingTranscriptController(surface, m.ongoingFrameInput)

	_ = m.Init()
	hydration := ongoingHydrationMessage(1)
	hydrationPayload := hydration.GetEvent().GetHydration()
	hydrationPayload.TailSegment.Entries = []*transcriptpb.CommittedRow{
		ongoingTranscriptMessage(2, reflect.TypeFor[*transcriptpb.Event_CommittedRow]()).GetEvent().GetCommittedRow()}
	hydration = transcriptTestMessage(1, hydrationPayload)
	_, _ = m.Update(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: hydration})
	beforeHydration := append([]byte(nil), out.Bytes()...)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	afterHydration := append([]byte(nil), out.Bytes()...)
	if bytes.Equal(afterHydration, beforeHydration) {
		t.Fatal("first window size did not emit queued hydration")
	}

	renderer := newUIRendererOutputGateWriter(&out, gate)
	if _, err := renderer.Write([]byte(xansi.EraseEntireScreen)); err != nil {
		t.Fatalf("write delayed renderer clear: %v", err)
	}
	if got := out.Bytes(); !bytes.Equal(got, afterHydration) {
		t.Fatalf("delayed renderer clear changed hydrated normal buffer: before=%q after=%q", afterHydration, got)
	}
}

func TestOngoingTranscriptEventReachesNativeSurface(t *testing.T) {
	var out bytes.Buffer
	surface := ongoing.NewSurface(&out)
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(surface)), 40, 10)
	m.ongoingTranscript = newNoopOngoingTranscriptController(surface, m.ongoingFrameInput)

	hydration := ongoingHydrationMessage(1)
	hydrationPayload := hydration.GetEvent().GetHydration()
	hydrationPayload.TailSegment.Entries = []*transcriptpb.CommittedRow{
		ongoingTranscriptMessage(2, reflect.TypeFor[*transcriptpb.Event_CommittedRow]()).GetEvent().GetCommittedRow()}
	hydrationPayload.TailSegment.Entries[0].GetUser().Text = "hydrated row"
	hydration = transcriptTestMessage(1, hydrationPayload)
	_, cmd := m.Update(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: hydration})

	if cmd != nil {
		_ = cmd()
	}
	if got := out.String(); !strings.Contains(got, "hydrated row") {
		t.Fatalf("native surface output = %q, want hydrated row", got)
	}
}

func TestOngoingTranscriptHydrationRestoresAssistantCommentary(t *testing.T) {
	var out bytes.Buffer
	surface := ongoing.NewSurface(&out)
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(surface)), 40, 10)
	m.ongoingTranscript = newNoopOngoingTranscriptController(surface, m.ongoingFrameInput)

	hydration := ongoingHydrationMessage(1)
	payload := hydration.GetEvent().GetHydration()
	payload.TailSegment.Entries = []*transcriptpb.CommittedRow{{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Locator:    &transcriptpb.CommittedRowLocator{EventSequence: 1, RowOrdinal: 1},
		Row: &transcriptpb.CommittedRow_Assistant{Assistant: &transcriptpb.AssistantRow{
			StepId: ongoingTestStepID().String(),
			Text:   "restored assistant commentary",
			Phase:  transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY,
		}},
	}}
	hydration = transcriptTestMessage(1, payload)
	_, cmd := m.Update(ongoingTranscriptEvent{
		Kind:    ongoingTranscriptEventMessage,
		Message: hydration})

	if cmd != nil {
		_ = cmd()
	}
	if got := out.String(); !strings.Contains(got, "restored assistant commentary") {
		t.Fatalf("native surface output = %q, want restored commentary", got)
	}
}

func TestOngoingTranscriptDeliveryKeepsCursorAbsentForAskOptionPicker(t *testing.T) {
	var out bytes.Buffer
	surface := ongoing.NewSurface(&out)
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(surface),
		WithUITerminalCursorState(newUITerminalCursorState())), 77, 34)
	testSetMainInput(m, strings.Repeat("x", 91))
	m.ongoingTranscript = newNoopOngoingTranscriptController(surface, m.ongoingFrameInput)

	if _, _, err := m.ongoingTranscript.Accept(ongoingHydrationMessage(1)); err != nil {
		t.Fatalf("accept hydration: %v", err)
	}
	next, _ := m.Update(askEventMsg{event: testQuestionAskEvent(
		"ask-1",
		"Choose an option",
		"first",
		"second")})
	m = next.(*uiModel)

	if got := m.surface(); got != uiSurfaceOngoingTranscript {
		t.Fatalf("surface = %q, want ongoing transcript", got)
	}
	if !m.ongoingTranscript.normalOwned {
		t.Fatal("ongoing transcript controller lost normal-buffer ownership")
	}
	if got := m.inputMode(); got != uiInputModeAsk {
		t.Fatalf("input mode = %q, want ask", got)
	}
	if got := m.layout().inputPaneProjection(77, 0, uiThemeStyles(m.theme)).Cursor; got.Visible {
		t.Fatalf("ask option picker cursor = %+v, want absent", got)
	}

	if _, _, err := m.ongoingTranscript.Accept(transcriptTestMessage(2, &transcriptpb.AssistantDelta{StepId: ongoingTestStepID().String(), StreamId: runtimeids.NewAssistantStreamID().String(),
		Delta: "working",
		Phase: transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY})); err != nil {
		t.Fatalf("accept assistant delta: %v", err)
	}
	stream, err := analyzer.NewStream(pty.MustDimensions(34, 77))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Feed(out.Bytes()); err != nil {
		t.Fatal(err)
	}
	analysis, err := stream.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var visible *bool
	for _, change := range analysis.PrivateModeChanges {
		if change.Mode == 25 {
			state := change.Enabled
			visible = &state
		}
	}
	if visible == nil || *visible {
		t.Fatal("option picker did not hide the final terminal cursor")
	}
}

func TestNativeOngoingTransientPickersAndAskDoNotCreateBlankScrollback(t *testing.T) {
	tests := []struct {
		name  string
		open  func(*uiModel)
		close func(*uiModel)
	}{
		{
			name: "slash picker",
			open: func(m *uiModel) {
				slash := newSlashPickerScrollTestModel()
				m.commandRegistry = slash.commandRegistry
				testSetMainInput(m, "/")
				m.refreshSlashCommandFilterFromInput()
			},
			close: func(m *uiModel) {
				testSetMainInput(m, "")
				m.refreshSlashCommandFilterFromInput()
			}},
		{
			name: "file picker",
			open: func(m *uiModel) {
				testSetMainInput(m, "@ab")
				m.pathReference.tracked = detectPathReferenceQuery("@ab", 3)
				m.pathReference.matches = []uiPathReferenceCandidate{
					{Path: "match-00.go"}, {Path: "match-01.go"}, {Path: "match-02.go"},
					{Path: "match-03.go"}, {Path: "match-04.go"}, {Path: "match-05.go"},
					{Path: "match-06.go"}, {Path: "match-07.go"}, {Path: "match-08.go"}}
			},
			close: func(m *uiModel) { m.clearPathReferenceState() }},
		{
			name: "active ask",
			open: func(m *uiModel) {
				event := testQuestionAskEvent("ask-1", "Question source", "First", "Second")
				testSetActiveAsk(m, &event)
				m.ask.activeProjection.rows = []string{"question one", "question two", "question three"}
			},
			close: func(m *uiModel) {
				m.askController().resolvePrompt("ask-1")
			}}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const (
				width  = 40
				height = 12
			)
			var out bytes.Buffer
			surface := ongoing.NewSurface(&out)
			m := sizedTestUIModel(newProjectedStaticUIModel(
				WithUIOngoingSurface(surface),
				WithUITerminalCursorState(newUITerminalCursorState())), width, height)
			baseFrame := m.ongoingFrameInput()
			if _, err := surface.ApplyTerminalMessage(
				committedMessageForOngoingResizeTest(),
				baseFrame); err != nil {
				t.Fatalf("prime immutable output: %v", err)
			}
			test.open(m)
			openFrame := m.ongoingFrameInput()
			if test.name != "active ask" && openFrame.Overlay == nil {
				t.Fatal("completion overlay missing")
			}
			if _, err := surface.Render(openFrame); err != nil {
				t.Fatalf("render transient frame: %v", err)
			}
			test.close(m)
			closedFrame := m.ongoingFrameInput()
			if closedFrame.Overlay != nil {
				t.Fatal("closed transient lifecycle retained an overlay")
			}
			if _, err := surface.Render(closedFrame); err != nil {
				t.Fatalf("close transient frame: %v", err)
			}

			capture, err := pty.NewCapture(
				pty.MustDimensions(height, width),
				[]pty.Chunk{pty.NewChunk(0, time.Millisecond, out.Bytes())})
			if err != nil {
				t.Fatalf("create lifecycle capture: %v", err)
			}
			analysis, err := analyzer.Analyze(capture)
			if err != nil {
				t.Fatalf("analyze lifecycle: %v", err)
			}
			rows := strings.Split(analysis.Screen.RenderText(), "\n")
			if row := appScreenRowIndex(rows, "❯ committed"); row < 0 {
				t.Fatalf("committed output missing after lifecycle: %q", rows)
			}
		})
	}
}

func appScreenRowIndex(rows []string, want string) int {
	for index, row := range rows {
		if strings.TrimSpace(row) == want {
			return index
		}
	}
	return -1
}

func TestNativeOngoingRepaintKeepsControllerLiveFrameSections(t *testing.T) {
	var out bytes.Buffer
	nativeSurface := ongoing.NewSurface(&out)
	spySurface := &ongoingSurfaceSpy{}
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(nativeSurface)), 40, 10)
	m.ongoingTranscript = newOngoingTranscriptController(spySurface, m.ongoingFrameInput, noopOngoingTranscriptRuntimeAdmission, m.applyPreparedTranscriptState)
	if _, _, err := m.ongoingTranscript.Accept(ongoingHydrationMessage(1)); err != nil {
		t.Fatalf("accept hydration: %v", err)
	}
	if _, _, err := m.ongoingTranscript.Accept(ongoingTranscriptMessage(2, reflect.TypeFor[*transcriptpb.Event_Prompt]())); err != nil {
		t.Fatalf("accept pending prompt: %v", err)
	}
	spySurface.calls = nil

	testSetMainInput(m, "typing while prompt is pending")
	_ = m.renderNativeOngoingSurface()

	if got, want := spySurface.callKinds(), []string{"render"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("surface calls = %v, want %v", got, want)
	}
	if got, want := spySurface.lastFrameSectionLines(ongoing.FrameSectionPendingPrompt), []string{"Approve command?"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("prompt section lines = %v, want %v", got, want)
	}
}

func TestNativeOngoingClipboardPasteRepaintsInput(t *testing.T) {
	var out bytes.Buffer
	nativeSurface := ongoing.NewSurface(&out)
	spySurface := &ongoingSurfaceSpy{}
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(nativeSurface)), 40, 10)
	m.ongoingTranscript = newNoopOngoingTranscriptController(spySurface, m.ongoingFrameInput)
	m.mainInputDraftToken = 3

	next, _ := m.Update(clipboardPasteDoneMsg{
		Target:         uiClipboardPasteTargetMain,
		MainDraftToken: 3,
		Content:        retainedClipboardImage("/tmp/kent-clipboard.png")})
	updated := next.(*uiModel)

	if got, want := spySurface.callKinds(), []string{"render"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("surface calls = %v, want %v", got, want)
	}
	if testMainInput(updated) != "/tmp/kent-clipboard.png" {
		t.Fatalf("input = %q, want pasted clipboard image path", testMainInput(updated))
	}
	section, ok := frameSection(updated.ongoingFrameInput(), ongoing.FrameSectionInput)
	if !ok {
		t.Fatal("input section missing from updated ongoing frame")
	}
	if got, want := spySurface.lastFrameSectionLines(ongoing.FrameSectionInput), section.Lines; !reflect.DeepEqual(got, want) {
		t.Fatalf("rendered input section lines = %v, want %v", got, want)
	}
}

func TestNativeOngoingClipboardPasteErrorRepaintsStatus(t *testing.T) {
	var out bytes.Buffer
	nativeSurface := ongoing.NewSurface(&out)
	spySurface := &ongoingSurfaceSpy{}
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(nativeSurface)), 40, 10)
	m.ongoingTranscript = newNoopOngoingTranscriptController(spySurface, m.ongoingFrameInput)

	next, _ := m.Update(clipboardPasteDoneMsg{
		Target: uiClipboardPasteTargetMain,
		Err:    &uiClipboardPasteError{Kind: uiClipboardPasteErrorNoContent, Message: "Clipboard does not contain supported content"}})
	updated := next.(*uiModel)

	if got, want := spySurface.callKinds(), []string{"render"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("surface calls = %v, want %v", got, want)
	}
	section, ok := frameSection(updated.ongoingFrameInput(), ongoing.FrameSectionStatus)
	if !ok {
		t.Fatal("status section missing from updated ongoing frame")
	}
	if got, want := spySurface.lastFrameSectionLines(ongoing.FrameSectionStatus), section.Lines; !reflect.DeepEqual(got, want) {
		t.Fatalf("rendered status section lines = %v, want %v", got, want)
	}
}

func TestNativeOngoingViewClearsLegacyAppCursorPlacement(t *testing.T) {
	cursor := newUITerminalCursorState()
	cursor.Set(uiTerminalCursorPlacement{Visible: true, CursorRow: 1, CursorCol: 1, AnchorRow: 2})
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUITerminalCursorState(cursor),
		WithUIOngoingSurface(ongoing.NewSurface(&bytes.Buffer{}))), 40, 10)

	_ = m.View()

	if _, ok := cursor.Snapshot(); ok {
		t.Fatal("legacy app cursor placement stayed active for native ongoing surface")
	}
}

func TestScratchRehydrationResultRequestsTranscriptReopen(t *testing.T) {
	var out bytes.Buffer
	surface := ongoing.NewSurface(&out)
	controller := newNoopOngoingTranscriptController(surface, ongoingTestFrameProvider)
	if _, _, err := controller.Accept(ongoingHydrationMessage(1)); err != nil {
		t.Fatalf("accept hydration: %v", err)
	}
	reopened := false
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(surface),
		withUIOngoingTranscriptController(controller),
		WithUIOngoingTranscriptReopen(func(ongoing.RehydrateReason) { reopened = true })), 40, 10)

	cmd := m.handleOngoingResult(ongoing.Result{
		Action: ongoing.ResultRequestScratchRehydration,
		Reason: ongoing.RehydrateReasonSequenceGap})

	if cmd != nil {
		t.Fatalf("scratch rehydration command = %v, want synchronous handling", cmd)
	}
	if !reopened {
		t.Fatal("scratch rehydration did not request transcript subscription reopen")
	}
	reason := ongoing.RehydrateReasonSequenceGap
	m.handleOngoingTranscriptEvent(ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason})
	if result, _, err := controller.Accept(ongoingHydrationMessage(1)); err != nil || result.Action != ongoing.ResultNoop {
		t.Fatalf("post-reopen hydration result=%+v err=%v, want accepted hydration", result, err)
	}
}

func TestAwaitingPromptWithoutPromptRequestsTranscriptRehydration(t *testing.T) {
	var out bytes.Buffer
	surface := ongoing.NewSurface(&out)
	controller := newNoopOngoingTranscriptController(surface, ongoingTestFrameProvider)
	reopened := 0
	m := sizedTestUIModel(newProjectedStaticUIModel(
		WithUIOngoingSurface(surface),
		withUIOngoingTranscriptController(controller),
		WithUIOngoingTranscriptReopen(func(ongoing.RehydrateReason) { reopened++ })), 40, 10)
	activity := runtimeTupleTestRunningActivity()
	activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT
	command := m.applyAdmittedTranscriptMessageState(
		runtimeTupleTestUpdateMessage(2, 2, activity),
		runtimeTupleMergeResult{
			decision: runtimeTupleApply,
			view:     runtimeTupleTestView(2, activity)})
	if command == nil {
		t.Fatal("awaiting-prompt activity without a prompt did not schedule recovery")
	}
	for _, message := range collectCmdMessages(t, command) {
		next, _ := m.Update(message)
		m = next.(*uiModel)
	}
	if reopened != 1 {
		t.Fatalf("transcript reopen requests = %d, want one", reopened)
	}
}
