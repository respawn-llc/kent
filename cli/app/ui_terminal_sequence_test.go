package app

import (
	"errors"
	"io"
	"testing"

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

func TestProgramStatusWriteFailureUsesFatalTerminalErrorPolicy(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "failed write", err: io.ErrClosedPipe},
		{name: "short write"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := newProjectedStaticUIModel()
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

type shortProgramStatusWriter struct {
	writes int
	err    error
}

func (w *shortProgramStatusWriter) Write(data []byte) (int, error) {
	w.writes++
	return len(data) - 1, w.err
}
