package app

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"core/cli/tui/ongoing"
	"core/cli/tui/transcriptrender"
	"core/internal/testharness/pty/programstatus"
	tea "github.com/charmbracelet/bubbletea"
)

func TestTerminalSequenceWriteFailureUsesFatalTerminalErrorPolicy(t *testing.T) {
	originalWrite := writeTerminalSequence
	writeTerminalSequence = func(string) error {
		return errors.New("terminal unavailable")
	}
	t.Cleanup(func() {
		writeTerminalSequence = originalWrite
	})

	msg := enableAlternateScrollCmd()()
	if _, ok := msg.(terminalSequenceWriteErrMsg); !ok {
		t.Fatalf("terminal write failure message = %T, want terminalSequenceWriteErrMsg", msg)
	}
	model := updateUIModel(t, newProjectedStaticUIModel(), msg)
	if !model.Transition().Exit || !model.forcedLocalExit {
		t.Fatalf("terminal write failure did not request a clean local exit: transition=%+v forced=%t", model.Transition(), model.forcedLocalExit)
	}
}

func TestProgramStatusFlushKeepsMarkerAcrossCompositeFrameWrites(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after uiTurnPhase
		want          string
		semantic      bool
		message       *string
	}{
		{name: "working repaint", before: uiTurnWorking, want: "working"},
		{name: "ready composer", after: uiTurnIdle, want: "idle"},
		{name: "Stop", before: uiTurnWorking, after: uiTurnIdle, want: "idle", semantic: true},
		{name: "replacement idle", before: uiTurnIdle, after: uiTurnIdle, want: "idle", semantic: true},
		{name: "new completion", before: uiTurnDone, after: uiTurnDone, want: "done", semantic: true},
		{name: "held completion", before: uiTurnDone},
		{name: "bounded UTF-8", after: uiTurnDone, want: "done", message: new("Line one\n" + strings.Repeat("𐍈", 600))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := sizedTestUIModel(newProjectedStaticUIModel(), 80, 24)
			var raw bytes.Buffer
			output := newUITerminalOutput(&raw)
			emitter := &programStatusEmitter{output: output}
			m.programStatus = emitter
			if tc.before != 0 {
				m.setTurnStatus(uiTurnPresentation{state: tc.before}, false)
				finalizeUIUpdate(m, nil)
				raw.Reset()
			}
			surface := ongoing.NewSurfaceWithOptions(output, ongoing.SurfaceOptions{
				TerminalResize:        ongoing.TerminalResizeSemanticPrompt,
				MarkdownLinks:         transcriptrender.MarkdownLinkLabelOnly,
				SemanticPromptRedrawn: emitter.semanticPromptRedrawn,
			})
			frame := ongoing.FrameInput{Size: ongoing.Size{Width: 80, Height: 24},
				Sections: []ongoing.FrameSection{{Kind: ongoing.FrameSectionInput, Lines: []string{"composer"}}}}
			if _, err := surface.Render(frame); err != nil {
				t.Fatal(err)
			}
			if _, err := surface.ResetForScratchHydration(ongoing.RehydrateReasonSequenceGap, frame); err != nil {
				t.Fatal(err)
			}
			if tc.after != 0 {
				m.setTurnStatus(uiTurnPresentation{state: tc.after, message: tc.message}, tc.semantic)
			}
			finalizeUIUpdate(m, nil)
			var decoded programstatus.Decoder
			decoded.Feed(raw.Bytes())
			if decoded.Err != nil || len(decoded.Redraws) != 1 || decoded.Redraws[0] != 0 {
				t.Fatalf("expected one marker before the flush: %+v", decoded)
			}
			if tc.want == "" {
				if len(decoded.Reports) != 0 {
					t.Fatalf("replayed held result: %+v", decoded.Reports)
				}
			} else if len(decoded.Reports) != 1 || decoded.Reports[0].State != tc.want || decoded.ReportRedrawCounts[0] != 1 {
				t.Fatalf("expected %s after the marker and marker-free frame: %+v", tc.want, decoded)
			}
			if tc.message != nil {
				message := decoded.Reports[0].Message
				want := "Line one " + strings.Repeat("𐍈", 509)
				if message == nil || *message != want {
					t.Fatal("message was not flattened and capped at a UTF-8 boundary")
				}
			}
		})
	}
}

func TestProgramStatusWriteFailureUsesFatalTerminalErrorPolicy(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "failed write", err: io.ErrClosedPipe},
		{name: "short write"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := sizedTestUIModel(newProjectedStaticUIModel(), 80, 24)
			writer := &shortProgramStatusWriter{err: test.err}
			model.programStatus = &programStatusEmitter{output: newUITerminalOutput(writer)}
			model.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, false)
			_, cmd := finalizeUIUpdate(model, nil)
			if cmd == nil || !model.Transition().Exit || model.fatalExitMessage == nil ||
				model.transientStatus != "" || writer.writes != 1 {
				t.Fatalf("terminal write: exit=%t writes=%d status notice=%q", model.Transition().Exit, writer.writes, model.transientStatus)
			}
			if _, quit := cmd().(tea.QuitMsg); !quit {
				t.Fatal("terminal write failure did not request immediate quit")
			}
		})
	}
}

func TestFatalProgramStatusWriteFailurePrintsBothDiagnosticsAfterExit(t *testing.T) {
	model := sizedTestUIModel(newProjectedStaticUIModel(), 80, 3)
	writer := &shortProgramStatusWriter{err: io.ErrClosedPipe}
	model.programStatus = &programStatusEmitter{output: newUITerminalOutput(writer)}
	primary := programStatusFatalDiagnostic
	model.handleFatalUIError(primary, errors.New(primary))
	_, cmd := finalizeUIUpdate(model, nil)
	if cmd == nil || writer.writes != 1 || !model.Transition().Exit {
		t.Fatalf("failed terminal output did not exit after one write: writes=%d", writer.writes)
	}
	if _, quit := cmd().(tea.QuitMsg); !quit {
		t.Fatal("failed terminal output did not immediately quit")
	}
	var exit bytes.Buffer
	if err := writeFatalUIExitStatus(&exit, model); err != nil {
		t.Fatal(err)
	}
	gotPrimary, gotWriteError, ok := strings.Cut(exit.String(), "diagnostic tail\n")
	if !ok || gotPrimary+"diagnostic tail" != primary || !strings.Contains(gotWriteError, io.ErrClosedPipe.Error()) {
		t.Fatal("exit reporter did not write both diagnostics in full")
	}
}

type shortProgramStatusWriter struct {
	writes int
	err    error
}

func (w *shortProgramStatusWriter) Write(data []byte) (int, error) {
	w.writes++
	return len(data) - 1, w.err
}
