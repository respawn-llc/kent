package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"core/cli/tui/ongoing"
	"core/internal/testharness/pty"
	checkpoint "core/internal/testharness/pty/analyzer"
	"core/internal/testharness/pty/appfixture"
	"core/internal/testharness/pty/driver"
	"core/internal/testharness/pty/programstatus"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const programStatusFeedPTYEnv = "KENT_TEST_PTY_PROGRAM_STATUS_FEED"

func TestProgramStatusAdmittedTurnFinishesPTY(t *testing.T) {
	reports := runProgramStatusFeedPTY(t, "finishes")
	start := slices.IndexFunc(reports, func(report programstatus.Report) bool { return report.State != "idle" })
	want := []programstatus.Report{
		{State: "error", App: "kent"},
		{State: "error", App: "kent"},
		{State: "error", App: "kent"},
		{State: "idle", App: "kent"},
		{State: "working", App: "kent"},
		{State: "idle", App: "kent"},
	}
	if start < 0 || !slices.EqualFunc(reports[start:], want, programstatus.Report.Equal) {
		t.Fatalf("reports = %+v, want initial idle followed by %+v", reports, want)
	}
}

func TestProgramStatusFatalExitPTY(t *testing.T) {
	reports := runProgramStatusFeedPTY(t, "fatal")
	if len(reports) == 0 {
		t.Fatal("fatal exit emitted no Program Status")
	}
	last := reports[len(reports)-1]
	if last.State != "error" || last.App != "kent" || last.Kind != "" ||
		last.Message == nil || !strings.ContainsRune(*last.Message, '𐍈') {
		t.Fatalf("fatal exit report = %+v", last)
	}
}

func TestProgramStatusReplacementBaselineAndResizePTY(t *testing.T) {
	for _, test := range []struct {
		scenario string
		wantIdle bool
	}{
		{scenario: "fallback-resize", wantIdle: true},
		{scenario: "repaint"},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			reports := runProgramStatusFeedPTY(t, test.scenario)
			want := []programstatus.Report{
				{State: "idle", App: "kent"},
				{State: "working", App: "kent"},
				{State: "working", App: "kent"},
				{State: "done", App: "kent", Message: proto.String(turnCompletionNotificationMessage(""))},
			}
			if test.wantIdle {
				want = append(want, programstatus.Report{State: "idle", App: "kent"})
			}
			if !slices.EqualFunc(reports, want, programstatus.Report.Equal) {
				t.Fatalf("reports = %+v, want %+v", reports, want)
			}
		})
	}
}

func runProgramStatusFeedPTY(t *testing.T, scenario string) []programstatus.Report {
	t.Helper()
	root := t.TempDir()
	script := filepath.Join(root, "unused-provider.json")
	if err := writePTYFixtureScript(script, map[string]any{"final": "provider not called"}); err != nil {
		t.Fatal(err)
	}
	env := ptyFixtureProcessEnv(t, root, filepath.Join(root, "workspace"), filepath.Join(root, "persistence"),
		script, filepath.Join(root, "observations.json"))
	ctx, cancel := context.WithTimeout(t.Context(), ptyFixtureTestTimeout)
	defer cancel()
	envVars := append(os.Environ(), env, programStatusFeedPTYEnv+"="+scenario, "TMUX=", "KITTY_WINDOW_ID=", "TERM_PROGRAM=")
	if scenario == "repaint" {
		envVars = append(envVars, "TERM_PROGRAM=ghostty")
	}
	session, err := driver.StartSession(driver.SessionSpec{
		Path: ptyFixtureExecutable(t), Args: []string{appfixture.ProcessTestRunArgument},
		Env: envVars, Dimensions: pty.MustDimensions(24, 80),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		select {
		case <-session.Done():
		default:
			_ = session.ForceKill()
		}
	})
	resizing, quitting := false, false
	for {
		select {
		case event, ok := <-session.Events():
			if !ok {
				goto exited
			}
			if event.Err != nil {
				t.Fatal(event.Err)
			}
			if event.Analysis == nil {
				continue
			}
			for _, phase := range event.Analysis.PhaseEvents {
				switch phase.Phase {
				case pty.PhaseScenarioComplete:
					if !resizing {
						resizing = true
						size := pty.MustDimensions(28, 93)
						if err := session.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandResize, Dimensions: &size}); err != nil {
							t.Fatal(err)
						}
					}
				case pty.PhaseReadyForQuit:
					if !quitting {
						quitting = true
						if err := session.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandWrite, Bytes: []byte{0x03}}); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
		case <-ctx.Done():
			t.Fatalf("PTY fixture timed out: resize=%t quit=%t: %v", resizing, quitting, ctx.Err())
		}
	}
exited:
	<-session.Done()
	capture, err := session.Capture()
	if err != nil || capture.ProcessExit == nil || capture.ProcessExit.Code != 0 {
		t.Fatalf("Program Status feed exit = %+v, %v\n%s", capture.ProcessExit, err, capture.Raw)
	}
	var decode programstatus.Decoder
	decode.Feed(capture.Raw)
	if decode.Err != nil {
		t.Fatal(decode.Err)
	}
	return decode.Reports
}

func programStatusFinishState(id string, kind runtimepb.ActivityActiveKind, status transcriptpb.RunStatus) *transcriptpb.StepState {
	return &transcriptpb.StepState{
		StepId: id, ActiveKind: kind, Status: status,
		Lifecycle: transcriptpb.StepLifecycle_STEP_LIFECYCLE_FINISHED,
	}
}

func programStatusFixtureHydration(view *runtimepb.MainView) *transcriptpb.Message {
	message := ongoingHydrationMessage(1)
	hydration := message.Event.GetHydration()
	hydration.SessionIdentity.SessionId = view.Session.SessionId
	hydration.RuntimeReadModelUpdate.Version = proto.CloneOf(view.Version)
	return message
}

type programStatusFeedPTY struct {
	events          []ongoingTranscriptEvent
	started         bool
	resizeScenario  bool
	resizeRequested bool
	resizeBaseline  *transcriptpb.Message
	resizeReopen    chan ongoing.RehydrateReason
}

func configureProgramStatusFeedPTY(ctx context.Context, wiring *runtimeWiring, scenario string) (*programStatusFeedPTY, error) {
	view, err := wiring.runtimeClient.RefreshMainView()
	if err != nil {
		return nil, err
	}
	feed := &programStatusFeedPTY{resizeReopen: make(chan ongoing.RehydrateReason, 1)}
	switch scenario {
	case "finishes":
		feed.events = programStatusTurnFinishFeed(view)
	case "fatal":
		feed.events = []ongoingTranscriptEvent{{
			Kind: ongoingTranscriptEventFailure, Err: errors.New("𐍈 failed\ninput"),
		}}
	case "fallback-resize", "repaint":
		feed.resizeScenario = true
		feed.events, feed.resizeBaseline = programStatusReconnectFeed(view)
		if scenario == "repaint" {
			feed.resizeBaseline = nil
		}
	default:
		return nil, fmt.Errorf("unknown Program Status PTY scenario %q", scenario)
	}
	silent := make(chan ongoingTranscriptEvent)
	context.AfterFunc(ctx, func() { close(silent) })
	wiring.eventDispatcher.transcriptEvents = silent
	wiring.requestTranscriptOpen = func(reason ongoing.RehydrateReason) {
		if !feed.resizeRequested {
			return
		}
		if feed.resizeBaseline == nil || reason != ongoing.RehydrateReasonResize {
			panic(fmt.Sprintf("unexpected subscription reopen after resize: %v", reason))
		}
		feed.resizeReopen <- reason
	}
	return feed, nil
}

func programStatusReconnectFeed(view *runtimepb.MainView) ([]ongoingTranscriptEvent, *transcriptpb.Message) {
	hydration := programStatusFixtureHydration(view)
	read := hydration.Event.GetHydration().RuntimeReadModelUpdate
	read.Version.Sequence++
	stepID := uuid.NewString()
	const kind = runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN
	read.Activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING
	read.Activity.ActiveStep = &runtimepb.ActiveStep{StepId: stepID, ActiveKind: kind}
	idle := programStatusFixtureHydration(view)
	idle.Event.GetHydration().RuntimeReadModelUpdate.Version.Sequence = read.Version.Sequence + 1
	cutover := ongoing.RehydrateReasonSequenceGap
	return []ongoingTranscriptEvent{
		programStatusTranscriptEvent(hydration),
		{Kind: ongoingTranscriptEventLoss, Err: io.EOF},
		{Kind: ongoingTranscriptEventCutover, Reason: &cutover},
		programStatusTranscriptEvent(proto.CloneOf(hydration)),
		programStatusTranscriptEvent(transcriptTestMessage(2, programStatusFinishState(stepID, kind, transcriptpb.RunStatus_RUN_STATUS_COMPLETED))),
		programStatusTranscriptEvent(transcriptTestMessage(3, idle.Event.GetHydration().RuntimeReadModelUpdate)),
	}, idle
}

func programStatusTranscriptEvent(message *transcriptpb.Message) ongoingTranscriptEvent {
	return ongoingTranscriptEvent{Kind: ongoingTranscriptEventMessage, Message: message}
}

func programStatusTurnFinishFeed(view *runtimepb.MainView) []ongoingTranscriptEvent {
	const turn = runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN
	runtimeFailure := func(kind runtimepb.ActivityActiveKind, abort *bool) *transcriptpb.StepState {
		state := programStatusFinishState(uuid.NewString(), kind, transcriptpb.RunStatus_RUN_STATUS_FAILED)
		state.FinishDetail = &transcriptpb.StepState_Failure{Failure: &transcriptpb.StepFailure{
			Reason:                           &transcriptpb.StepFailure_InternalFailure{InternalFailure: &emptypb.Empty{}},
			RuntimeAbortResultGroupCommitted: abort,
		}}
		return state
	}
	version := proto.CloneOf(view.Version)
	version.Sequence++
	hydrate := programStatusFixtureHydration(view)
	hydrate.Event.GetHydration().RuntimeReadModelUpdate.Version = version
	stopID := uuid.NewString()
	resize := ongoing.RehydrateReasonResize
	reconnect := programStatusFixtureHydration(view)
	reconnect.Event.GetHydration().RuntimeReadModelUpdate.Version.Sequence = version.Sequence + 1
	running := &runtimepb.ReadModelUpdate{
		Version: proto.CloneOf(version),
		Activity: &runtimepb.Activity{
			State:      runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING,
			ActiveStep: &runtimepb.ActiveStep{StepId: stopID, ActiveKind: turn},
			Reviewer:   runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		},
	}
	running.Version.Sequence += 2
	idle := proto.CloneOf(reconnect.Event.GetHydration().RuntimeReadModelUpdate)
	idle.Version.Sequence = running.Version.Sequence + 1
	event := programStatusTranscriptEvent
	return []ongoingTranscriptEvent{
		event(hydrate),
		event(transcriptTestMessage(2, runtimeFailure(turn, nil))),
		event(transcriptTestMessage(3, runtimeFailure(turn, nil))),
		event(transcriptTestMessage(4, runtimeFailure(runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_SHELL, proto.Bool(false)))),
		{Kind: ongoingTranscriptEventLoss, Err: io.EOF},
		event(transcriptTestMessage(5, runtimeFailure(turn, nil))),
		{Kind: ongoingTranscriptEventCutover, Reason: &resize},
		event(reconnect),
		event(transcriptTestMessage(2, running)),
		event(transcriptTestMessage(3, programStatusFinishState(stopID, turn, transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED))),
		event(transcriptTestMessage(4, idle)),
		{Kind: ongoingTranscriptEventClosed},
	}
}

func (f *programStatusFeedPTY) after(msg tea.Msg, terminal *checkpoint.Writer, model tea.Model) tea.Cmd {
	if f == nil {
		return nil
	}
	app := model.(*uiModel)
	switch value := msg.(type) {
	case tea.WindowSizeMsg:
		if f.resizeRequested && f.resizeBaseline == nil && value.Width == 93 {
			f.readyToQuit(terminal)
			return nil
		}
		if f.started || !app.terminalGeometry.IsKnown() {
			return nil
		}
		f.started = true
	case uiDispatchedEventMsg:
		if value.event.Kind == "" {
			return nil
		}
	default:
		return nil
	}
	if len(f.events) == 0 {
		if app.exitAction != UIActionNone {
			return nil
		}
		if f.resizeScenario && !f.resizeRequested {
			f.resizeRequested = true
			if err := terminal.Emit(checkpoint.KindScenarioComplete, nil); err != nil {
				panic(err)
			}
			if f.resizeBaseline == nil {
				return nil
			}
			f.events = []ongoingTranscriptEvent{programStatusTranscriptEvent(f.resizeBaseline)}
			return func() tea.Msg {
				reason := <-f.resizeReopen
				return uiDispatchedEventMsg{source: app.eventDispatcher, event: ongoingTranscriptEvent{
					Kind: ongoingTranscriptEventCutover, Reason: &reason,
				}}
			}
		}
		f.readyToQuit(terminal)
		return nil
	}
	event := f.events[0]
	f.events = f.events[1:]
	return func() tea.Msg { return uiDispatchedEventMsg{source: app.eventDispatcher, event: event} }
}

func (*programStatusFeedPTY) readyToQuit(terminal *checkpoint.Writer) {
	if err := terminal.Emit(checkpoint.KindReadyForQuit, nil); err != nil {
		panic(err)
	}
}
