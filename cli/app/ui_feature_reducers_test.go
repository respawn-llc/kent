package app

import processpb "core/shared/protoapi/gen/kent/api/process"

import (
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	tea "github.com/charmbracelet/bubbletea"
	"testing"
	"time"
)

func TestZeroValueUIModelUsesPromotedFeatureDefaultsSafely(t *testing.T) {
	m := &uiModel{}

	if got := m.inputMode(); got != uiInputModeMain {
		t.Fatalf("zero-value input mode = %q, want %q", got, uiInputModeMain)
	}
	if result := m.reduceFeatureMessage(tea.WindowSizeMsg{Width: 80, Height: 24}); !result.handled {
		t.Fatal("expected zero-value model to route window messages through feature reducers")
	}
	size := m.terminalGeometry.Size()
	if !m.terminalGeometry.IsKnown() || size == nil || size.width != 80 || size.height != 24 {
		t.Fatalf("expected terminal geometry updated, got %+v", size)
	}
}

func TestUIUpdateRoutesWorktreeMessagesThroughReducer(t *testing.T) {
	m := newProjectedStaticUIModel()
	m.worktrees.open = true
	m.worktrees.list = &worktreeListDestination{inFlight: 1}

	next, _ := m.Update(worktreeListDoneMsg{destination: m.worktrees.list, workspace: &worktreepb.WorkspaceListSuccess{}})
	updated := next.(*uiModel)

	if updated.worktrees.isLoading() {
		t.Fatal("expected worktree list completion to be handled by worktree reducer")
	}
}

func TestReopeningProcessListRetiresPreviousRefreshTimer(t *testing.T) {
	previous := processListRefreshInterval
	processListRefreshInterval = time.Millisecond
	t.Cleanup(func() { processListRefreshInterval = previous })
	m := newProjectedStaticUIModel(WithUIProcessClient(fixedUIProcessClient{}))
	first := m.inputController().startProcessListFlowCmd()
	tick := (<-runUntilMessage[processListRefreshTickMsg](first)).(processListRefreshTickMsg)
	m.closeProcessList()
	m.openProcessList()
	_, cmd := m.Update(tick)
	for _, message := range collectCmdMessages(t, cmd) {
		if _, ok := message.(processListRefreshTickMsg); ok {
			t.Fatal("reopening the process list started a second periodic refresh")
		}
	}
}

func TestProcessPasteAfterReopeningTargetsOriginalDraft(t *testing.T) {
	for _, changed := range []bool{true, false} {
		m := newProjectedStaticUIModel(WithUIProcessClient(fixedUIProcessClient{}))
		m.replaceMainInputAtEnd("draft")
		m.openProcessList()
		_, paste := m.inputController().runProcessAction("inline", "proc-1")
		m.closeProcessList()
		if changed {
			m.replaceMainInputAtEnd("edited")
		}
		m.openProcessList()
		m.Update(paste())
		if m.processList.overlay == nil || (changed && m.mainEditor.Text() != "edited") || (!changed && m.mainEditor.Text() == "draft") {
			t.Fatalf("late paste after edit=%t: draft=%q", changed, m.mainEditor.Text())
		}
	}
}

func TestUIUpdateRoutesProcessRefreshThroughReducer(t *testing.T) {
	previousInterval := processListRefreshInterval
	processListRefreshInterval = time.Millisecond
	t.Cleanup(func() { processListRefreshInterval = previousInterval })

	m := newProjectedStaticUIModel(WithUIProcessClient(fixedUIProcessClient{
		entries: []*processpb.BackgroundProcess{{Id: "proc-1", Command: "sleep 1"}}}))
	m.openProcessList()

	next, cmd := m.Update(processListRefreshTickMsg{m.processList.overlay})
	updated := next.(*uiModel)

	if len(updated.processList.entries) != 0 {
		t.Fatalf("expected process refresh tick to defer entries until command completion, got %#v", updated.processList.entries)
	}
	msgs := collectCmdMessages(t, cmd)
	var refresh processListRefreshDoneMsg
	foundRefresh := false
	for _, msg := range msgs {
		if typed, ok := msg.(processListRefreshDoneMsg); ok {
			refresh = typed
			foundRefresh = true
			break
		}
	}
	if !foundRefresh {
		t.Fatalf("expected process refresh command to produce completion, got %+v", msgs)
	}
	next, _ = updated.Update(refresh)
	updated = next.(*uiModel)

	if len(updated.processList.entries) != 1 || updated.processList.entries[0].Id != "proc-1" {
		t.Fatalf("expected process refresh reducer to update entries, got %#v", updated.processList.entries)
	}
}

func TestProcessRefreshSingleFlightSchedulesOneDirtyFollowUp(t *testing.T) {
	m := newProjectedStaticUIModel(WithUIProcessClient(fixedUIProcessClient{
		entries: []*processpb.BackgroundProcess{{Id: "proc-1", Command: "sleep 1"}}}))
	m.openProcessList()

	first := m.requestProcessListRefresh()
	if first == nil {
		t.Fatal("expected first refresh command")
	}
	second := m.requestProcessListRefresh()
	if second != nil {
		t.Fatal("expected in-flight refresh to coalesce instead of starting another command")
	}
	if !m.processList.overlay.refreshDirty {
		t.Fatal("expected in-flight refresh to mark dirty follow-up")
	}

	next, followUp := m.Update(processListRefreshDoneMsg{
		entries: []*processpb.BackgroundProcess{{Id: "proc-1", Command: "sleep 1"}}})
	updated := next.(*uiModel)
	if !updated.processList.refreshInFlight {
		t.Fatal("expected dirty follow-up refresh to start after first completion")
	}
	if updated.processList.overlay.refreshDirty {
		t.Fatal("expected dirty flag cleared after scheduling follow-up")
	}
	if followUp == nil {
		t.Fatal("expected follow-up refresh command")
	}
}

func TestUIUpdateRoutesClipboardPasteMessagesThroughReducer(t *testing.T) {
	m := newProjectedStaticUIModel()
	m.mainInputDraftToken = 3

	next, cmd := m.Update(clipboardPasteDoneMsg{
		Target:         uiClipboardPasteTargetMain,
		MainDraftToken: 3,
		Content:        retainedClipboardImage("/tmp/image.png"),
	})
	updated := next.(*uiModel)

	if testMainInput(updated) != "/tmp/image.png" {
		t.Fatalf("expected clipboard reducer to insert pasted image path, got %q", testMainInput(updated))
	}
	if cmd != nil {
		t.Fatalf("did not expect command after successful clipboard image paste, got %T", cmd())
	}
}
