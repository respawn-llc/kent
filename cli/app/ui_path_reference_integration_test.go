package app

import (
	"testing"

	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"

	tea "github.com/charmbracelet/bubbletea"
)

func TestPathReferenceCompletionKeys(t *testing.T) {
	tests := []struct {
		name       string
		key        tea.KeyMsg
		matches    []uiPathReferenceCandidate
		moveDown   bool
		nestedRune string
		wantInput  string
	}{
		{
			name:      "Tab selects file",
			key:       tea.KeyMsg{Type: tea.KeyTab},
			matches:   []uiPathReferenceCandidate{{Path: "cli/app", Directory: true}, {Path: "cli/app/ui.go"}},
			moveDown:  true,
			wantInput: "inspect @cli/app/ui.go",
		},
		{
			name:      "Enter selects directory",
			key:       tea.KeyMsg{Type: tea.KeyEnter},
			matches:   []uiPathReferenceCandidate{{Path: "cli/app", Directory: true}},
			wantInput: "inspect @cli/app/",
		},
		{
			name:       "directory selection reactivates nested search",
			key:        tea.KeyMsg{Type: tea.KeyEnter},
			matches:    []uiPathReferenceCandidate{{Path: "cli/app", Directory: true}},
			nestedRune: "u",
			wantInput:  "inspect @cli/app/",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m, search := newPathReferenceTestModel("inspect @ab")
			m = deliverPathReferenceTestMatches(t, m, search.requests[0], test.matches)
			if test.moveDown {
				m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyDown})
			}
			m = updateUIModel(t, m, test.key)
			if testMainInput(m) != test.wantInput {
				t.Fatalf("input = %q, want %q", testMainInput(m), test.wantInput)
			}
			if m.isBusy() {
				t.Fatal("completion started submission")
			}
			if test.nestedRune == "" {
				return
			}
			m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(test.nestedRune)})
			if !m.pathReference.tracked.Active || m.pathReference.tracked.RawQuery != "cli/app/u" {
				t.Fatalf("nested query = %+v", m.pathReference.tracked)
			}
			if got := search.requests[len(search.requests)-1].NormalizedQuery; got != "cli/app/u" {
				t.Fatalf("search query = %q, want cli/app/u", got)
			}
		})
	}
}

func TestPathReferenceTabFallsThroughWhenNoMatches(t *testing.T) {
	m, _ := newPathReferenceTestModel("echo @ab")
	updated := updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyTab})
	if !updated.hasPendingInputAdmission() {
		t.Fatal("expected normal tab submission when no matches exist")
	}
}

func TestPathReferenceEnterDoesNotSubmitWhileQueryIsPending(t *testing.T) {
	m, search := newPathReferenceTestModel("echo @ab")
	m = deliverPathReferenceTestMatches(t, m, search.requests[0], []uiPathReferenceCandidate{{Path: "stale.go"}})
	m = updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})

	updated := updateUIModel(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if updated.isBusy() {
		t.Fatal("did not expect enter to submit while path-reference query is still pending")
	}
	if testMainInput(updated) != "echo @abc" {
		t.Fatalf("input = %q, want unchanged draft", testMainInput(updated))
	}
}

func TestPathReferenceAcceptanceSkipsUnsafeCandidate(t *testing.T) {
	for _, key := range []tea.KeyType{tea.KeyTab, tea.KeyEnter} {
		t.Run(key.String(), func(t *testing.T) {
			m, search := newPathReferenceTestModel("echo @ab")
			m = deliverPathReferenceTestMatches(t, m, search.requests[0], []uiPathReferenceCandidate{
				{Path: "evil\x1b[31mred.go"},
				{Path: "safe.go"},
			})

			updated := updateUIModel(t, m, tea.KeyMsg{Type: key})
			if testMainInput(updated) != "echo @safe.go" {
				t.Fatalf("input = %q, want exact safe candidate", testMainInput(updated))
			}
			if updated.isBusy() {
				t.Fatal("did not expect completion to start submission")
			}
			if len(updated.injectedQueue) != 0 {
				t.Fatalf("did not expect completion to submit input: %+v", updated.injectedQueue)
			}
			if updated.transientStatus != "" {
				t.Fatalf("unexpected status UI %q", updated.transientStatus)
			}
		})
	}
}

func TestPathReferenceUIRecoversAfterBuildFailureInSameWorkspace(t *testing.T) {
	m, search := newPathReferenceTestModel("@ab")
	initialRequests := len(search.requests)

	updated := updateUIModel(t, m, uiPathReferenceMatchResultMsg{Request: search.requests[0], Err: errPathReferenceWorkspaceUnavailable})
	if updated.pathReferencePicker().visible {
		t.Fatal("expected failed build to hide picker")
	}

	updated = updateUIModel(t, updated, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})
	if len(search.requests) != initialRequests+1 {
		t.Fatalf("expected retry search request after later query, got %d requests", len(search.requests))
	}
	last := search.requests[len(search.requests)-1]
	if last.NormalizedQuery != "abc" {
		t.Fatalf("expected retry query abc, got %+v", last)
	}

	updated = deliverPathReferenceTestMatches(t, updated, last, []uiPathReferenceCandidate{{Path: "cli/app/ui.go"}})
	updated = updateUIModel(t, updated, tea.KeyMsg{Type: tea.KeyTab})
	if got := testMainInput(updated); got != "@cli/app/ui.go" {
		t.Fatalf("completion after retry = %q", got)
	}
}

func TestPathReferenceRefreshesUnchangedDraftWhenWorkdirChanges(t *testing.T) {
	const main = "/workspace"
	const worktree = "/worktree"
	client := &runtimeControlFakeClient{}
	search := newStubUIPathReferenceSearch()
	model := newProjectedTestUIModel(client, WithUIPathReferenceSearch(search), WithUIStatusConfig(uiStatusConfig{WorkspaceRoot: main}))
	model.replaceMainInputAtEnd("inspect @ab")
	oldMain := search.requests[0]

	publishWorkdir := func(root string) {
		client.mainView = &runtimepb.MainView{
			Session: &runtimepb.SessionView{
				ExecutionTarget: &worktreepb.SessionExecutionTarget{WorkspaceRoot: main, EffectiveWorkdir: root},
			},
		}
		model = updateUIModel(t, model, model.startRuntimeMainViewRefresh()())
	}

	publishWorkdir(worktree)
	model = deliverPathReferenceTestMatches(t, model, oldMain, []uiPathReferenceCandidate{{Path: "ab-old.go"}})
	if model.pathReferencePicker().visible {
		t.Fatal("main workspace suggestions appeared in the worktree")
	}
	if len(search.requests) != 2 || search.requests[1].WorkspaceRoot != worktree {
		t.Fatal("active draft did not search the new worktree")
	}
	publishWorkdir(main)
	model = deliverPathReferenceTestMatches(t, model, search.requests[1], []uiPathReferenceCandidate{{Path: "ab-worktree.go"}})
	if model.pathReferencePicker().visible {
		t.Fatal("worktree suggestions appeared after returning to the main workspace")
	}
	if len(search.requests) != 3 || search.requests[2].WorkspaceRoot != main {
		t.Fatal("active draft did not search after returning to the main workspace")
	}
	model = deliverPathReferenceTestMatches(t, model, search.requests[2], []uiPathReferenceCandidate{{Path: "ab-current.go"}})
	model = updateUIModel(t, model, tea.KeyMsg{Type: tea.KeyTab})
	if got := testMainInput(model); got != "inspect @ab-current.go" {
		t.Fatalf("completion after returning to the main workspace = %q", got)
	}
}
