package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/textutil"

	tea "github.com/charmbracelet/bubbletea"
)

func runFinalAnswerLookup(t *testing.T, cmd tea.Cmd) (lookup, deadline func() tea.Msg) {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a final-answer lookup")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	results := make(chan tea.Msg, 1)
	deadlines := make(chan tea.Msg, 1)
	var run func(tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		msg := cmd()
		var destination chan<- tea.Msg
		switch result := msg.(type) {
		case tea.BatchMsg:
			for _, child := range result {
				go run(child)
			}
		case latestFinalAnswerDoneMsg:
			destination = results
		case latestFinalAnswerTimeoutMsg:
			destination = deadlines
		}
		if destination != nil {
			select {
			case destination <- msg:
			case <-ctx.Done():
			}
		}
	}
	go run(cmd)
	await := func(messages <-chan tea.Msg, description string) func() tea.Msg {
		return func() tea.Msg {
			t.Helper()
			select {
			case msg := <-messages:
				return msg
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for the final-answer %s", description)
				return nil
			}
		}
	}
	return await(results, "lookup result"), await(deadlines, "deadline")
}

func assertFinalAnswerInputBlocked(t *testing.T, m *uiModel) {
	t.Helper()
	draft := testMainInput(m)
	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyCtrlC},
		{Type: tea.KeyEnter},
		{Type: tea.KeyEsc},
		{Type: tea.KeyRunes, Runes: []rune("/new")},
	} {
		m = updateUIModel(t, m, key)
		if testMainInput(m) != draft || m.Transition().Action != UIActionNone {
			t.Fatalf("key %v changed draft or navigated: draft=%q transition=%+v", key, testMainInput(m), m.Transition())
		}
	}
}

func assertFinalAnswerInputEditable(t *testing.T, m *uiModel) {
	t.Helper()
	want := testMainInput(m) + "x"
	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if testMainInput(m) != want || m.Transition().Action != UIActionNone {
		t.Fatalf("child input=%q, want %q; transition=%+v", testMainInput(m), want, m.Transition())
	}
}

func TestCopyFinalAnswerOperationBlocksInputUntilClipboardCompletes(t *testing.T) {
	answer := "\nexact durable answer  \n"
	copier := &stubClipboardTextCopier{}
	m := newProjectedStaticUIModel(WithUISessionID(detailTestSessionID), WithUIClipboardTextCopier(copier))
	m.statusConfig.SessionViews = &countingSessionViewClient{finalAnswer: &answer}

	_, cmd := m.inputController().handleCopyCommand()
	lookup, deadline := runFinalAnswerLookup(t, cmd)
	assertFinalAnswerInputBlocked(t, m)
	if cmd := m.startFinalAnswerOperation(textutil.Value("parent-1")); cmd != nil {
		t.Fatal("Back started while a lookup was active")
	}

	next, write := m.Update(lookup())
	m = next.(*uiModel)
	if write == nil {
		t.Fatal("lookup did not start a clipboard write")
	}
	m = updateUIModel(t, m, deadline())
	assertFinalAnswerInputBlocked(t, m)
	if _, cmd := m.inputController().handleCopyCommand(); cmd != nil {
		t.Fatal("second Copy started before the clipboard write completed")
	}

	m = updateUIModel(t, m, write())
	if copier.text != answer || copier.calls != 1 || m.transientStatusKind != uiStatusNoticeSuccess {
		t.Fatalf("clipboard=%q calls=%d status=%v, want one successful exact copy", copier.text, copier.calls, m.transientStatusKind)
	}
	assertFinalAnswerInputEditable(t, m)
}

func TestFinalAnswerLookupTimeoutIgnoresLateBackDuringRetry(t *testing.T) {
	copier := &stubClipboardTextCopier{}
	m := newProjectedStaticUIModel(WithUISessionID(detailTestSessionID), WithUIClipboardTextCopier(copier))
	releaseLookup := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLookup) })
	t.Cleanup(release)
	m.statusConfig.SessionViews = stubSessionViewClient{
		getLatestFinalAnswer: func(context.Context, *transcriptpb.LatestFinalAnswerRequest) (*transcriptpb.LatestFinalAnswerSuccess, error) {
			<-releaseLookup
			return &transcriptpb.LatestFinalAnswerSuccess{Answer: textutil.Value("late child answer")}, nil
		},
	}
	testSetMainInput(m, "editable child draft")
	late, deadline := runFinalAnswerLookup(t, m.startFinalAnswerOperation(textutil.Value("parent-1")))

	m = updateUIModel(t, m, deadline())
	if testMainInput(m) != "editable child draft" || m.transientStatusKind != uiStatusNoticeError {
		t.Fatalf("timeout draft=%q status=%v", testMainInput(m), m.transientStatusKind)
	}
	assertFinalAnswerInputEditable(t, m)

	answer := "answer from retry"
	m.statusConfig.SessionViews = &countingSessionViewClient{finalAnswer: &answer}
	_, cmd := m.inputController().handleCopyCommand()
	retry, _ := runFinalAnswerLookup(t, cmd)
	release()
	m = updateUIModel(t, m, late())
	assertFinalAnswerInputBlocked(t, m)
	next, write := m.Update(retry())
	if write == nil {
		t.Fatal("late lookup prevented the retry from reaching the clipboard")
	}
	m = updateUIModel(t, next.(*uiModel), write())
	if copier.calls != 1 || copier.text != answer {
		t.Fatalf("clipboard=%q calls=%d, want exactly the retry answer", copier.text, copier.calls)
	}
	assertFinalAnswerInputEditable(t, m)
}

func TestFinalAnswerOperationIgnoresCompletionFromAnotherSession(t *testing.T) {
	first := newProjectedStaticUIModel(WithUISessionID("11111111-1111-4111-8111-111111111111"), WithUIClipboardTextCopier(&stubClipboardTextCopier{}))
	first.statusConfig.SessionViews = &countingSessionViewClient{finalAnswer: textutil.Value("first answer")}
	firstLookup, deadline := runFinalAnswerLookup(t, first.startFinalAnswerOperation(nil))
	firstResult := firstLookup()
	first.setKnownSessionTarget(first.currentRuntimeSessionID())
	_, firstWrite := first.Update(firstResult)
	if firstWrite == nil {
		t.Fatal("first Session did not start its clipboard write")
	}
	first.setKnownSessionTarget("22222222-2222-4222-8222-222222222222")
	first = updateUIModel(t, first, firstResult)
	first = updateUIModel(t, first, deadline())
	assertFinalAnswerInputEditable(t, first)

	copier := &stubClipboardTextCopier{}
	second := newProjectedStaticUIModel(WithUISessionID("22222222-2222-4222-8222-222222222222"), WithUIClipboardTextCopier(copier))
	second.statusConfig.SessionViews = &countingSessionViewClient{finalAnswer: textutil.Value("second answer")}
	secondLookup, _ := runFinalAnswerLookup(t, second.startFinalAnswerOperation(nil))
	second = updateUIModel(t, second, firstResult)
	next, secondWrite := second.Update(secondLookup())
	if secondWrite == nil {
		t.Fatal("unrelated lookup prevented the second Session from copying")
	}
	second = updateUIModel(t, next.(*uiModel), firstWrite())
	if second.transientStatus != "" || copier.calls != 0 {
		t.Fatalf("unrelated write produced clipboard feedback or a write: status=%q calls=%d", second.transientStatus, copier.calls)
	}
	assertFinalAnswerInputBlocked(t, second)
	second = updateUIModel(t, second, secondWrite())
	if copier.calls != 1 || copier.text != "second answer" {
		t.Fatalf("second clipboard=%q calls=%d", copier.text, copier.calls)
	}
	assertFinalAnswerInputEditable(t, second)
}

func TestBackLookupCannotBlockOrNavigateReplacementSession(t *testing.T) {
	m := newProjectedStaticUIModel(WithUISessionID(detailTestSessionID))
	m.statusConfig.SessionViews = &countingSessionViewClient{finalAnswer: textutil.Value("previous answer")}
	lookup, deadline := runFinalAnswerLookup(t, m.startFinalAnswerOperation(textutil.Value("parent")))
	m.setKnownSessionTarget("22222222-2222-4222-8222-222222222222")
	m = updateUIModel(t, m, lookup())
	m = updateUIModel(t, m, deadline())
	assertFinalAnswerInputEditable(t, m)
}

func TestBackCommandMissingParentPreservesEditableChildWithoutLookupOrTransition(t *testing.T) {
	m := newProjectedStaticUIModel(WithUISessionID(detailTestSessionID))
	controls := &runtimeControlFakeClient{}
	m.sessionControls = controls
	testSetMainInput(m, "editable child draft")

	next, errorCmd := m.inputController().handleBackCommand()
	m = next.(*uiModel)
	if errorCmd == nil {
		t.Fatal("missing parent did not surface an operator-visible error")
	}
	m = updateUIModel(t, m, errorCmd())
	if controls.appendCalls != 1 || controls.feedback.GetKind() != feedbackCommandInfo || controls.feedback.GetNoticeId() == "" || controls.feedback.GetText() == "" {
		t.Fatal("missing parent did not publish its ordinary Session notice")
	}
	if testMainInput(m) != "editable child draft" {
		t.Fatalf("child input = %q, want preserved draft", testMainInput(m))
	}
	assertFinalAnswerInputEditable(t, m)
}

func TestFinalAnswerLookupErrorRestoresInputWithoutNavigation(t *testing.T) {
	m := newProjectedStaticUIModel(WithUISessionID(detailTestSessionID))
	m.statusConfig.SessionViews = &countingSessionViewClient{finalAnswerErr: errors.New("durable lookup failed")}
	testSetMainInput(m, "editable child draft")
	lookup, _ := runFinalAnswerLookup(t, m.startFinalAnswerOperation(textutil.Value("parent-1")))

	m = updateUIModel(t, m, lookup())
	if testMainInput(m) != "editable child draft" || m.transientStatusKind != uiStatusNoticeError {
		t.Fatalf("lookup failure draft=%q status=%v", testMainInput(m), m.transientStatusKind)
	}
	assertFinalAnswerInputEditable(t, m)
}

type timeoutFinalAnswerClipboardCopier struct{}

func (timeoutFinalAnswerClipboardCopier) CopyText(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestClipboardFailureAndTimeoutReleaseInputWhenCopyReturns(t *testing.T) {
	for _, tt := range []struct {
		name   string
		copier uiClipboardTextCopier
	}{
		{"failure", &stubClipboardTextCopier{err: errors.New("clipboard failed")}},
		{"timeout", timeoutFinalAnswerClipboardCopier{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			previousTimeout := clipboardTextCopyTimeout
			clipboardTextCopyTimeout = time.Millisecond
			t.Cleanup(func() { clipboardTextCopyTimeout = previousTimeout })

			m := newProjectedStaticUIModel(WithUISessionID(detailTestSessionID), WithUIClipboardTextCopier(tt.copier))
			m.statusConfig.SessionViews = &countingSessionViewClient{finalAnswer: textutil.Value("answer")}
			lookup, _ := runFinalAnswerLookup(t, m.startFinalAnswerOperation(nil))
			next, write := m.Update(lookup())
			m = next.(*uiModel)
			if write == nil {
				t.Fatal("lookup did not start a clipboard write")
			}
			assertFinalAnswerInputBlocked(t, m)
			m = updateUIModel(t, m, write())
			if m.transientStatusKind != uiStatusNoticeError {
				t.Fatalf("clipboard failure status=%v", m.transientStatusKind)
			}
			assertFinalAnswerInputEditable(t, m)
		})
	}
}
