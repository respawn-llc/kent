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
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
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
		{name: "blocked repaint", before: uiTurnBlocked, want: "blocked"},
		{name: "ready composer", after: uiTurnIdle, want: "idle"},
		{name: "Stop", before: uiTurnWorking, after: uiTurnIdle, want: "idle", semantic: true},
		{name: "replacement idle", before: uiTurnIdle, after: uiTurnIdle, want: "idle", semantic: true},
		{name: "new completion", before: uiTurnDone, after: uiTurnDone, want: "done", semantic: true},
		{name: "held completion", before: uiTurnDone},
		{name: "held failure", before: uiTurnError},
		{name: "bounded UTF-8", after: uiTurnDone, want: "done", message: new("Line one\n" + strings.Repeat("𐍈", 600))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := sizedTestUIModel(newProjectedStaticUIModel(), 80, 24)
			var raw bytes.Buffer
			output := newUITerminalOutput(&raw)
			emitter := &programStatusEmitter{output: output}
			m.programStatus = emitter
			if tc.before != 0 {
				report := uiTurnPresentation{state: tc.before}
				if tc.before == uiTurnBlocked {
					report.kind = new(uiTurnQuestion)
				}
				m.setTurnStatus(report, programStatusOrdinary)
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
				delivery := programStatusOrdinary
				if tc.semantic {
					delivery = programStatusSemantic
				}
				m.setTurnStatus(uiTurnPresentation{state: tc.after, message: tc.message}, delivery)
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
			model.setTurnStatus(uiTurnPresentation{state: uiTurnIdle}, programStatusOrdinary)
			_, cmd := finalizeUIUpdate(model, nil)
			if cmd == nil || !model.Transition().Exit || !model.forcedLocalExit ||
				model.transientStatusKind != uiStatusNoticeError || writer.writes != 1 {
				t.Fatalf("terminal write: exit=%t writes=%d status notice=%q", model.Transition().Exit, writer.writes, model.transientStatus)
			}
			if _, quit := cmd().(tea.QuitMsg); !quit {
				t.Fatal("terminal write failure did not request immediate quit")
			}

			model = sizedTestUIModel(newProjectedStaticUIModel(), 80, 3)
			writer.writes = 0
			model.programStatus = &programStatusEmitter{output: newUITerminalOutput(writer)}
			const diagnostic = "primary fatal diagnostic"
			_, cmd = finalizeUIUpdate(model, model.exitWithUIError(diagnostic))
			if cmd == nil || writer.writes != 1 || model.transientStatus != diagnostic {
				t.Fatalf("fatal status write: writes=%d diagnostic=%q", writer.writes, model.transientStatus)
			}
			if _, quit := cmd().(tea.QuitMsg); !quit {
				t.Fatal("failed fatal status write did not request immediate quit")
			}
		})
	}
}

func TestProgramStatusLiveReportReplacesDormantReadinessInBlankDetail(t *testing.T) {
	m := sizedTestUIModel(newProjectedStaticUIModel(), 80, 3)
	var out bytes.Buffer
	m.programStatus = &programStatusEmitter{output: newUITerminalOutput(&out)}
	dormant := runtimeTupleTestView(11, &runtimepb.Activity{State: runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE})
	dormant.Session.SessionId = detailTestSessionID
	_, _ = m.Update(runtimeMainViewRefreshedMsg{token: m.runtimeMainViewToken, view: dormant})
	if out.Len() != 0 {
		t.Fatal("dormant baseline was written in undersized Ongoing")
	}
	m.activeSurface = uiSurfaceTranscriptDetail
	setTestUITerminalSize(m, 80, 9)
	m.setTurnStatus(uiTurnPresentation{state: uiTurnDone}, programStatusSemantic)
	_, _ = finalizeUIUpdate(m, nil)
	var decoded programstatus.Decoder
	decoded.Feed(out.Bytes())
	if decoded.Err != nil || len(decoded.Reports) != 1 || decoded.Reports[0].State != "done" {
		t.Fatalf("replacement live report in blank Detail: %+v", decoded)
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
