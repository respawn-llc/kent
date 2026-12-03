package app

import (
	"bytes"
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
	"core/cli/tui/transcriptrender"
	"core/internal/testharness/pty"
	checkpoint "core/internal/testharness/pty/analyzer"
	"core/internal/testharness/pty/appfixture"
	"core/internal/testharness/pty/driver"
	"core/internal/testharness/pty/programstatus"
	"core/shared/config"
	"core/shared/llmerrors"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const programStatusFeedPTYEnv = "KENT_TEST_PTY_PROGRAM_STATUS_FEED"
const programStatusFatalCaptureEnv = "KENT_TEST_PTY_PROGRAM_STATUS_FATAL_CAPTURE"

func TestProgramStatusAdmittedTurnFinishesPTY(t *testing.T) {
	reports := runProgramStatusFeedPTY(t, "finishes").Reports
	start := slices.IndexFunc(reports, func(report programstatus.Report) bool { return report.State != "idle" })
	want := []programstatus.Report{
		{State: "error", App: "kent"},
		{State: "error", App: "kent"},
		{State: "error", App: "kent", Message: proto.String(runtimeAbortPreview)},
		{State: "error", App: "kent", Message: proto.String(llmerrors.NamedConnectionLoginAction(config.ConnectionID(programStatusFixtureConnection)))},
		{State: "error", App: "kent", Message: proto.String(llmerrors.ProviderVersionRecoveryAction)},
		{State: "error", App: "kent", Message: proto.String(llmerrors.ConnectionsUnavailableRecoveryAction)},
		{State: "error", App: "kent"},
		{State: "idle", App: "kent"},
		{State: "working", App: "kent"},
		{State: "idle", App: "kent"},
		{State: "done", App: "kent", Message: proto.String(turnCompletionNotificationMessage(""))},
		{State: "idle", App: "kent"},
		{State: "done", App: "kent"},
		{State: "idle", App: "kent"},
	}
	if start < 0 || len(reports[start:]) != len(want) {
		t.Fatalf("reports = %+v, want initial idle followed by %+v", reports, want)
	}
	reports = reports[start:]
	notice := transcriptrender.RenderCommittedRow(&transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_Notice{Notice: &transcriptpb.NoticeRow{
			Reason:   transcriptpb.NoticeReason_NOTICE_REASON_CONNECTIONS_UNAVAILABLE,
			Severity: transcriptpb.NoticeSeverity_NOTICE_SEVERITY_ERROR,
			ConnectionsUnavailable: &transcriptpb.ConnectionsUnavailable{
				Members: []*transcriptpb.UnavailableConnection{{Id: programStatusFixtureConnection}},
			},
		}},
	}, 120, "dark", transcriptrender.ModeOngoing)
	if aggregate := reports[5].Message; aggregate == nil ||
		!strings.Contains(strings.Join(transcriptrender.PlainLines(notice.Lines), " "), *aggregate) {
		t.Fatal("the transcript notice and Program Status did not offer the same connection recovery action")
	}
	selection := reports[6].Message
	if selection == nil || !strings.HasPrefix(*selection, llmerrors.ProviderSelectionRecoveryAction) ||
		!strings.Contains(*selection, "**𐍈**") || strings.Contains(*selection, "model tail") {
		t.Fatalf("report lost leading provider selection guidance: %+v", reports[6])
	}
	reports[6].Message = nil
	large := reports[len(reports)-2].Message
	if large == nil || !strings.HasPrefix(*large, "Completed 𐍈") {
		t.Fatalf("bounded final preview: %v", large)
	}
	reports[len(reports)-2].Message = nil
	if !slices.EqualFunc(reports, want, programstatus.Report.Equal) {
		t.Fatalf("reports = %+v, want initial idle followed by %+v", reports, want)
	}
}

func TestProgramStatusFatalExitPTY(t *testing.T) {
	reports := runProgramStatusFeedPTY(t, "fatal").Reports
	if len(reports) == 0 {
		t.Fatal("fatal exit emitted no Program Status")
	}
	last := reports[len(reports)-1]
	if last.State != "error" || last.App != "kent" || last.Kind != "" ||
		last.Message == nil || !strings.Contains(*last.Message, "**𐍈 failed** input") ||
		strings.Contains(*last.Message, "diagnostic tail") {
		t.Fatalf("fatal exit report = %+v", last)
	}
}

func TestProgramStatusUndersizeKeepsAttentionAndOrderedFinishesPTY(t *testing.T) {
	decoded := runProgramStatusFeedPTY(t, "held-repaint")
	var finishes []programstatus.Report
	for _, report := range decoded.Reports {
		if report.State == "done" || report.State == "error" {
			finishes = append(finishes, report)
		}
	}
	if len(finishes) != 3 || finishes[0].State != "done" || !finishes[0].Equal(finishes[1]) || finishes[2].State != "error" {
		t.Fatalf("held finishes did not resume in feed order: %+v", finishes)
	}
}

func TestProgramStatusReplacementBaselineAndResizePTY(t *testing.T) {
	for _, test := range []struct {
		scenario string
		wantIdle bool
	}{
		{scenario: "fallback-resize", wantIdle: true},
		{scenario: "resize-refresh-before-hydration"},
		{scenario: "repaint"},
		{scenario: "active-repaint"},
		{scenario: "active-replacement"},
		{scenario: "dormant-replacement"},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			decoded := runProgramStatusFeedPTY(t, test.scenario)
			reports := decoded.Reports
			want := []programstatus.Report{
				{State: "working", App: "kent"},
				{State: "working", App: "kent"},
				{State: "done", App: "kent", Message: proto.String(turnCompletionNotificationMessage(""))},
			}
			if len(reports) > 0 && reports[0].State == "idle" {
				reports = reports[1:]
			}
			switch test.scenario {
			case "resize-refresh-before-hydration":
				want = append(want[:1], want[2:]...)
			case "active-repaint":
				if len(decoded.Redraws) == 0 {
					t.Fatal("active repaint did not emit a semantic prompt marker")
				}
				marker := decoded.Redraws[len(decoded.Redraws)-1]
				if marker == len(decoded.Reports) || decoded.Reports[marker].State != "working" ||
					decoded.ReportRedrawCounts[marker] != len(decoded.Redraws) {
					t.Fatalf("active repaint did not restore working after its marker: %+v", decoded)
				}
				return
			case "repaint":
				reports = slices.CompactFunc(reports, programstatus.Report.Equal)
				want = append(want[:1], want[2:]...)
			case "active-replacement":
				want[1], want[2] = want[2], want[1]
			case "dormant-replacement":
				if len(reports) != 3 || reports[0].State != "blocked" || reports[1].State != "idle" || reports[2].State != "idle" {
					t.Fatalf("dormant replacement reports = %+v, want blocked followed by two idle baselines", reports)
				}
				return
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

func runProgramStatusFeedPTY(t *testing.T, scenario string) programstatus.Decoder {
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
	size := pty.MustDimensions(24, 80)
	diagnosticPath := filepath.Join(root, "fatal-output")
	if scenario == "fatal" {
		envVars = append(envVars, programStatusFatalCaptureEnv+"="+diagnosticPath)
		size = pty.MustDimensions(3, 80)
	}
	if scenario == "repaint" || scenario == "active-repaint" || scenario == "held-repaint" {
		envVars = append(envVars, "TERM_PROGRAM=ghostty")
	}
	session, err := driver.StartSession(driver.SessionSpec{
		Path: ptyFixtureExecutable(t), Args: []string{appfixture.ProcessTestRunArgument},
		Env: envVars, Dimensions: size,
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
					if scenario == "fatal" {
						continue
					}
					if !resizing {
						resizing = true
						size := pty.MustDimensions(28, 93)
						if scenario == "held-repaint" {
							size = pty.MustDimensions(3, 80)
						}
						if err := session.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandResize, Dimensions: &size}); err != nil {
							t.Fatal(err)
						}
					}
				case pty.PhaseScenarioFinalApplied:
					if scenario == "held-repaint" {
						size := pty.MustDimensions(28, 93)
						if err := session.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandResize, Dimensions: &size}); err != nil {
							t.Fatal(err)
						}
					}
				case pty.PhaseReadyForQuit:
					if !quitting {
						quitting = true
						input := []byte{0x03}
						if scenario == "active-repaint" || scenario == "active-replacement" || scenario == "held-repaint" {
							input = []byte("/exit\r")
						}
						if err := session.Enqueue(driver.SessionCommand{ID: uuid.New(), Kind: driver.SessionCommandWrite, Bytes: input}); err != nil {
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
	if scenario == "held-repaint" {
		analysis, err := checkpoint.Analyze(capture)
		if err != nil {
			t.Fatal(err)
		}
		notification := slices.IndexFunc(analysis.PhaseEvents, func(event checkpoint.PhaseEvent) bool {
			return event.Phase == checkpoint.KindScenarioFinalApplied
		})
		if notification < 0 {
			t.Fatal("no unfocused notification was requested at the small size")
		}
		var small programstatus.Decoder
		small.Feed(capture.Raw[:analysis.PhaseEvents[notification].ByteRange.Start])
		for _, report := range small.Reports {
			if report.State == "done" || report.State == "error" {
				t.Fatal("a finish was reported before the notification and enlargement")
			}
		}
	}
	if scenario == "fatal" {
		diagnostic, err := os.ReadFile(diagnosticPath)
		if err != nil {
			t.Fatal(err)
		}
		want := "ongoing transcript failed: open transcript subscription: " + programStatusFatalDiagnostic + "\n"
		if string(diagnostic) != want {
			t.Fatalf("exit writer did not print the complete fatal diagnostic: got %d bytes, want %d", len(diagnostic), len(want))
		}
		analysis, err := checkpoint.Analyze(capture)
		if err != nil {
			t.Fatal(err)
		}
		boundary := slices.IndexFunc(analysis.PhaseEvents, func(event checkpoint.PhaseEvent) bool {
			return event.Phase == checkpoint.KindScenarioComplete
		})
		if boundary < 0 {
			t.Fatal("exit reporter checkpoint was not captured")
		}
		decode.Feed(capture.Raw[:analysis.PhaseEvents[boundary].ByteRange.Start])
		if len(decode.Reports) != 1 || decode.Reports[0].State != "error" {
			t.Fatal("fatal report was not the sole report before the exit diagnostic at unusable size")
		}
		decode = programstatus.Decoder{}
	}
	decode.Feed(capture.Raw)
	if decode.Err != nil {
		t.Fatal(decode.Err)
	}
	if scenario == "resize-refresh-before-hydration" && !bytes.Contains(capture.Raw, []byte(resizeReplacementUserText)) {
		t.Fatal("replacement hydration row did not reach terminal scrollback")
	}
	return decode
}

func programStatusFinishState(id string, kind runtimepb.ActivityActiveKind, status transcriptpb.RunStatus) *transcriptpb.StepState {
	return &transcriptpb.StepState{
		StepId: id, ActiveKind: kind, Status: status,
		IsAgentTurnFinish: kind == runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
		Lifecycle:         transcriptpb.StepLifecycle_STEP_LIFECYCLE_FINISHED,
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
	events                    []ongoingTranscriptEvent
	started                   bool
	resizeScenario            bool
	resizeRequested           bool
	resizeBaseline            *transcriptpb.Message
	resizeReopen              chan ongoing.RehydrateReason
	dormantView               *runtimepb.MainView
	dormantReads              int
	releaseResizeAfterRefresh bool
	heldRepaint               *programStatusHeldRepaint
}

type programStatusHeldRepaint struct {
	feed          chan ongoingTranscriptEvent
	attention     chan sessionAttentionEvent
	hydration     ongoingTranscriptEvent
	finishes      []ongoingTranscriptEvent
	attentionSent bool
}

type programStatusCheckpointNotifier struct{ terminal *checkpoint.Writer }

func (programStatusCheckpointNotifier) Bell() {}
func (n programStatusCheckpointNotifier) Notify(string) {
	if err := n.terminal.Emit(checkpoint.KindScenarioFinalApplied, nil); err != nil {
		panic(err)
	}
}

const resizeReplacementUserText = "replacement hydration user row"

var programStatusFatalDiagnostic = "**𐍈 failed**\ninput " + strings.Repeat("𐍈 diagnostic\n", 220) + "diagnostic tail"

func configureProgramStatusFeedPTY(ctx context.Context, wiring *runtimeWiring, scenario string) (*programStatusFeedPTY, error) {
	view, err := wiring.runtimeClient.fetchMainView()
	if err != nil {
		return nil, err
	}
	feed := &programStatusFeedPTY{resizeReopen: make(chan ongoing.RehydrateReason, 1)}
	switch scenario {
	case "held-repaint":
		reconnect, _ := programStatusReconnectFeed(view)
		hydration := reconnect[0]
		step := hydration.Message.Event.GetHydration().RuntimeReadModelUpdate.Activity.ActiveStep
		held := &programStatusHeldRepaint{
			feed: make(chan ongoingTranscriptEvent, 3), attention: make(chan sessionAttentionEvent, 1),
			hydration: hydration,
		}
		for i, status := range []transcriptpb.RunStatus{
			transcriptpb.RunStatus_RUN_STATUS_COMPLETED, transcriptpb.RunStatus_RUN_STATUS_COMPLETED, transcriptpb.RunStatus_RUN_STATUS_FAILED,
		} {
			finish := programStatusFinishState(uuid.NewString(), step.ActiveKind, status)
			if status == transcriptpb.RunStatus_RUN_STATUS_FAILED {
				finish.FinishDetail = &transcriptpb.StepState_Failure{Failure: &transcriptpb.StepFailure{
					Reason: &transcriptpb.StepFailure_InternalFailure{InternalFailure: &emptypb.Empty{}},
				}}
			}
			held.finishes = append(held.finishes, programStatusTranscriptEvent(transcriptTestMessage(uint64(i+2), finish)))
		}
		feed.heldRepaint = held
		wiring.attentionNotifications = nil
		wiring.eventDispatcher.attentionEvents = held.attention
		wiring.eventDispatcher.transcriptEvents = held.feed
		return feed, nil
	case "finishes":
		feed.events = programStatusTurnFinishFeed(view)
	case "fatal":
		feed.events = []ongoingTranscriptEvent{{
			Kind: ongoingTranscriptEventFailure, Err: errors.New(programStatusFatalDiagnostic),
		}}
	case "fallback-resize", "resize-refresh-before-hydration", "repaint", "active-repaint", "active-replacement", "dormant-replacement":
		feed.resizeScenario = true
		feed.events, feed.resizeBaseline = programStatusReconnectFeed(view)
		if scenario == "resize-refresh-before-hydration" {
			feed.releaseResizeAfterRefresh = true
			running := feed.events[0].Message
			hydration := running.Event.GetHydration()
			stepID := hydration.RuntimeReadModelUpdate.Activity.ActiveStep.StepId
			hydration.TailSegment.Entries = []*transcriptpb.CommittedRow{{
				Locator:    &transcriptpb.CommittedRowLocator{EventSequence: 2, RowOrdinal: 1},
				Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING,
				Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
				Row:        &transcriptpb.CommittedRow_User{User: &transcriptpb.UserRow{Text: resizeReplacementUserText, StepId: &stepID}},
			}}
			feed.dormantView = proto.CloneOf(view)
			feed.dormantView.Version = proto.CloneOf(feed.resizeBaseline.Event.GetHydration().RuntimeReadModelUpdate.Version)
			feed.dormantView.Activity = proto.CloneOf(feed.resizeBaseline.Event.GetHydration().RuntimeReadModelUpdate.Activity)
			feed.resizeBaseline = running
			initial := programStatusFixtureHydration(view)
			initial.Event.GetHydration().RuntimeReadModelUpdate.Activity = proto.CloneOf(view.Activity)
			feed.events = []ongoingTranscriptEvent{programStatusTranscriptEvent(initial)}
		}
		if scenario == "repaint" {
			feed.resizeBaseline = nil
		}
		if scenario == "active-repaint" {
			feed.events = feed.events[:1]
			feed.resizeBaseline = nil
		}
		if scenario == "active-replacement" {
			feed.resizeScenario = false
			events := feed.events
			feed.events = []ongoingTranscriptEvent{events[0], events[4]}
			feed.events[1].Message.Sequence = 2
			feed.events = append(feed.events, events[1:4]...)
		}
		if scenario == "dormant-replacement" {
			feed.resizeScenario = false
			hydration := feed.events[0].Message.Event.GetHydration()
			hydration.RuntimeReadModelUpdate.Activity.State = runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT
			prompt := testQuestionPrompt(uuid.NewString(), "Still waiting?")
			prompt.GetQuestion().SessionId = view.Session.SessionId
			prompt.GetQuestion().StepId = hydration.RuntimeReadModelUpdate.Activity.ActiveStep.StepId
			hydration.PendingPrompts = []*transcriptpb.Prompt{prompt}
			feed.events = feed.events[:3]
			feed.dormantView = proto.CloneOf(view)
			feed.dormantView.Version.Sequence = hydration.RuntimeReadModelUpdate.Version.Sequence + 1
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
	read.Activity.ActiveStep = &runtimepb.ActiveStep{StepId: stepID, ActiveKind: kind, OwningAgentTurnStepId: &stepID}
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
	return prepareTranscriptEvent(message, currentTerminalCapabilities().MarkdownLinks)
}

const programStatusFixtureConnection = "nightly-dev"

func programStatusTurnFinishFeed(view *runtimepb.MainView) []ongoingTranscriptEvent {
	const turn = runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN
	runtimeFailure := func(kind runtimepb.ActivityActiveKind, disposition *transcriptpb.StepFailure_Disposition) *transcriptpb.StepState {
		state := programStatusFinishState(uuid.NewString(), kind, transcriptpb.RunStatus_RUN_STATUS_FAILED)
		state.FinishDetail = &transcriptpb.StepState_Failure{Failure: &transcriptpb.StepFailure{
			Reason:      &transcriptpb.StepFailure_InternalFailure{InternalFailure: &emptypb.Empty{}},
			Disposition: disposition,
		}}
		return state
	}
	authFailure := runtimeFailure(turn, nil)
	authFailure.GetFailure().Reason = &transcriptpb.StepFailure_ProviderFailure{ProviderFailure: &transcriptpb.StepProviderFailure{
		Reason:       transcriptpb.StepProviderFailure_REASON_AUTHENTICATION,
		ConnectionId: proto.String(programStatusFixtureConnection),
	}}
	versionFailure := runtimeFailure(turn, nil)
	versionFailure.GetFailure().Reason = &transcriptpb.StepFailure_ProviderFailure{ProviderFailure: &transcriptpb.StepProviderFailure{
		Reason: transcriptpb.StepProviderFailure_REASON_PROTOCOL_VERSION,
	}}
	aggregateFailure := runtimeFailure(turn, nil)
	aggregateFailure.GetFailure().Reason = &transcriptpb.StepFailure_ConnectionsUnavailable{ConnectionsUnavailable: &emptypb.Empty{}}
	selectionFailure := runtimeFailure(turn, nil)
	selectionFailure.GetFailure().Reason = &transcriptpb.StepFailure_ProviderSelection{ProviderSelection: &transcriptpb.StepProviderSelectionFailure{
		Model: proto.String("**𐍈**\x1b" + strings.Repeat("𐍈model\n", 1200) + "model tail"),
	}}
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
			ActiveStep: &runtimepb.ActiveStep{StepId: stopID, ActiveKind: turn, OwningAgentTurnStepId: &stopID},
			Reviewer:   runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
		},
	}
	running.Version.Sequence += 2
	idle := proto.CloneOf(reconnect.Event.GetHydration().RuntimeReadModelUpdate)
	idle.Version.Sequence = running.Version.Sequence + 1
	const shell = runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_SHELL
	shellStepID := uuid.NewString()
	shellActivity := proto.CloneOf(running)
	shellActivity.Version.Sequence = idle.Version.Sequence + 1
	shellActivity.Activity.ActiveStep = &runtimepb.ActiveStep{StepId: shellStepID, ActiveKind: shell}
	shellIdle := proto.CloneOf(idle)
	shellIdle.Version.Sequence = shellActivity.Version.Sequence + 1
	compaction := proto.CloneOf(shellActivity)
	compaction.Version.Sequence = shellIdle.Version.Sequence + 1
	compaction.Activity.ActiveStep = &runtimepb.ActiveStep{
		StepId: uuid.NewString(), ActiveKind: runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_COMPACTION,
	}
	compactionIdle := proto.CloneOf(shellIdle)
	compactionIdle.Version.Sequence = compaction.Version.Sequence + 1
	largeFinish := programStatusFinishState(uuid.NewString(), turn, transcriptpb.RunStatus_RUN_STATUS_COMPLETED)
	largeFinish.FinishDetail = &transcriptpb.StepState_AssistantFinal{AssistantFinal: "<!--" + strings.Repeat("hidden", 1200) + "-->\n\n**Completed**\n" + strings.Repeat("𐍈", 1200)}
	event := programStatusTranscriptEvent
	return []ongoingTranscriptEvent{
		event(hydrate),
		event(transcriptTestMessage(2, runtimeFailure(turn, nil))),
		event(transcriptTestMessage(3, runtimeFailure(turn, nil))),
		event(transcriptTestMessage(4, runtimeFailure(runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_SHELL,
			transcriptpb.StepFailure_DISPOSITION_RUNTIME_ABORTED.Enum()))),
		event(transcriptTestMessage(5, authFailure)),
		event(transcriptTestMessage(6, versionFailure)),
		event(transcriptTestMessage(7, aggregateFailure)),
		event(transcriptTestMessage(8, selectionFailure)),
		{Kind: ongoingTranscriptEventLoss, Err: io.EOF},
		event(transcriptTestMessage(9, runtimeFailure(turn, nil))),
		{Kind: ongoingTranscriptEventCutover, Reason: &resize},
		event(reconnect),
		event(transcriptTestMessage(2, running)),
		event(transcriptTestMessage(3, programStatusFinishState(stopID, turn, transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED))),
		event(transcriptTestMessage(4, idle)),
		event(transcriptTestMessage(5, programStatusFinishState(uuid.NewString(), turn, transcriptpb.RunStatus_RUN_STATUS_COMPLETED))),
		event(transcriptTestMessage(6, runtimeFailure(shell, nil))),
		event(transcriptTestMessage(7, shellActivity)),
		event(transcriptTestMessage(8, programStatusFinishState(shellStepID, shell, transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED))),
		event(transcriptTestMessage(9, shellIdle)),
		event(transcriptTestMessage(10, largeFinish)),
		event(transcriptTestMessage(11, compaction)),
		event(transcriptTestMessage(12, programStatusFinishState(compaction.Activity.ActiveStep.StepId, compaction.Activity.ActiveStep.ActiveKind, transcriptpb.RunStatus_RUN_STATUS_INTERRUPTED))),
		event(transcriptTestMessage(13, compactionIdle)),
		{Kind: ongoingTranscriptEventClosed},
	}
}

func (f *programStatusFeedPTY) after(msg tea.Msg, terminal *checkpoint.Writer, model tea.Model) tea.Cmd {
	if f == nil {
		return nil
	}
	app := model.(*uiModel)
	if held := f.heldRepaint; held != nil {
		switch value := msg.(type) {
		case tea.WindowSizeMsg:
			if !f.started {
				f.started = true
				app.turnQueueHook = newTurnQueueHooks(newBellHooks(programStatusCheckpointNotifier{terminal}, nil), nil)
				held.feed <- held.hydration
			} else if value.Height == 3 && !f.resizeRequested {
				f.resizeRequested = true
				for _, finish := range held.finishes {
					held.feed <- finish
				}
			}
		case uiDispatchedEventMsg:
			switch value.event.Message.GetSequence() {
			case 1:
				if err := terminal.Emit(checkpoint.KindScenarioComplete, nil); err != nil {
					panic(err)
				}
			case 2:
				if !held.attentionSent {
					held.attentionSent = true
					held.attention <- sessionAttentionEvent{turnEnd: &attentionpb.SessionTurnEnd{AssistantContent: "finished while unfocused"}}
				}
			case 4:
				f.readyToQuit(terminal)
			}
		}
		return nil
	}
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
		if f.releaseResizeAfterRefresh && value.event.Kind == ongoingTranscriptEventCutover {
			return nil
		}
	case runtimeDormancyReadMsg:
		if f.dormantView == nil || value.view != f.dormantView {
			return nil
		}
		if f.releaseResizeAfterRefresh {
			step := f.resizeBaseline.Event.GetHydration().RuntimeReadModelUpdate.Activity.ActiveStep
			f.events = []ongoingTranscriptEvent{
				programStatusTranscriptEvent(f.resizeBaseline),
				programStatusTranscriptEvent(transcriptTestMessage(2, programStatusFinishState(step.StepId, step.ActiveKind, transcriptpb.RunStatus_RUN_STATUS_COMPLETED))),
				programStatusTranscriptEvent(transcriptTestMessage(3, &runtimepb.ReadModelUpdate{
					Version: f.dormantView.Version, Activity: f.dormantView.Activity,
				})),
			}
			f.dormantView = nil
			break
		}
		if app.ask.hasCurrent() || app.inputMode() != uiInputModeMain {
			panic("dormant observation retained the detached Question")
		}
		f.dormantReads++
		if f.dormantReads == 1 {
			reason := ongoing.RehydrateReasonSequenceGap
			return func() tea.Msg {
				return uiDispatchedEventMsg{source: app.eventDispatcher, event: ongoingTranscriptEvent{Kind: ongoingTranscriptEventCutover, Reason: &reason}}
			}
		}
		hydration := programStatusFixtureHydration(f.dormantView)
		hydration.Event.GetHydration().RuntimeReadModelUpdate.Activity = proto.CloneOf(f.dormantView.Activity)
		f.events = []ongoingTranscriptEvent{programStatusTranscriptEvent(hydration)}
	default:
		return nil
	}
	if len(f.events) == 0 {
		if app.exitAction != UIActionNone {
			return nil
		}
		if !f.releaseResizeAfterRefresh && f.dormantView != nil && f.dormantReads < 2 {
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
			if !f.releaseResizeAfterRefresh {
				f.events = []ongoingTranscriptEvent{programStatusTranscriptEvent(f.resizeBaseline)}
			}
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
