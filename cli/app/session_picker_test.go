package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"core/shared/clientui"
	"core/shared/config"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/types/known/emptypb"
)

type staticAuthStatusClient struct {
	response *authpb.Status
	err      error
	calls    int
	request  *authpb.GetStatusRequest
}

func TestSessionPickerUnnamedTitleUsesSuppliedIdentity(t *testing.T) {
	id := runtimeids.NewSessionID()
	number, err := runtimeids.NewSessionShortID(73)
	if err != nil {
		t.Fatal(err)
	}
	for _, shortID := range []*runtimeids.SessionShortID{nil, &number} {
		item := clientui.SessionSummary{SessionID: id, ShortID: shortID}
		selector, err := runtimeids.ParseSessionSelector(sessionPickerTitle(item, sessioncontract.SessionCategoryMain))
		var expected runtimeids.SessionSelector = id
		if shortID != nil {
			expected = *shortID
		}
		if err != nil || selector != expected || item.SessionID != id {
			t.Fatalf("picker identity = %v, %v", selector, err)
		}
		subagentTitle := sessionPickerTitle(item, sessioncontract.SessionCategorySubagent)
		if shortID == nil {
			if subagentTitle != id.String() {
				t.Fatal("subagent picker lost UUID identity")
			}
		} else {
			category := sessioncontract.SessionCategorySubagent
			if subagentTitle != sessionDisplayTitle(nil, &category, shortID, id.String()) {
				t.Fatal("subagent picker lost category title")
			}
		}
		name := "Authored name"
		item.Name = &name
		for _, category := range []sessioncontract.SessionCategory{sessioncontract.SessionCategoryMain, sessioncontract.SessionCategorySubagent} {
			if sessionPickerTitle(item, category) != name {
				t.Fatal("picker replaced authored name")
			}
		}
	}
}

func (c *staticAuthStatusClient) GetStatus(_ context.Context, request *authpb.GetStatusRequest) (*authpb.Status, error) {
	c.calls++
	c.request = request
	return c.response, c.err
}

func authStatusResponse(method authpb.AuthMethod) *authpb.Status {
	facts := &authpb.StatusFacts{
		Provider:           &authpb.ProviderFacts{Kind: authpb.ProviderKind_PROVIDER_KIND_OPENAI, Identifier: "openai"},
		ConnectionIdentity: &authpb.StatusFacts_ConnectionId{ConnectionId: "test"},
	}
	switch method {
	case authpb.AuthMethod_AUTH_METHOD_NONE:
		facts.MethodFacts = &authpb.StatusFacts_NoAuth{NoAuth: &emptypb.Empty{}}
	case authpb.AuthMethod_AUTH_METHOD_API_KEY:
		facts.MethodFacts = &authpb.StatusFacts_ApiKey{ApiKey: &authpb.APIKeyFacts{EnvironmentVariable: "TEST_KEY"}}
	case authpb.AuthMethod_AUTH_METHOD_OAUTH:
		facts.MethodFacts = &authpb.StatusFacts_Oauth{Oauth: &authpb.OAuthFacts{}}
	}
	return &authpb.Status{
		Resolution: &authpb.StatusResolution{
			Resolution: &authpb.StatusResolution_Known{Known: facts},
		},
		Subscription: &authpb.SubscriptionFacts{},
	}
}

func newTestSessionPickerModel(t *testing.T, summaries []clientui.SessionSummary, header sessionPickerHeaderInfo) *sessionPickerModel {
	t.Helper()
	model := newUninitializedTestSessionPickerModel(t, summaries, header)
	runSessionPickerCommands(t, model, model.Init())
	return model
}

func newUninitializedTestSessionPickerModel(t *testing.T, summaries []clientui.SessionSummary, header sessionPickerHeaderInfo) *sessionPickerModel {
	t.Helper()
	if summaries == nil {
		summaries = []clientui.SessionSummary{pickerTestSummary(t, "20000000-0000-4000-8000-000000000008", time.Now().UTC())}
	}
	loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		response := pickerPageResponse(t, request)
		if request.Category == sessioncontract.SessionCategoryMain {
			response.Sessions = append([]clientui.SessionSummary(nil), summaries...)
		}
		return sessionPageLoadResult{response: response}
	}}
	return newSessionPickerModel(context.Background(), loader, "dark", header)
}

func pickerTestSummary(t *testing.T, raw string, updatedAt time.Time) clientui.SessionSummary {
	t.Helper()
	id, err := runtimeids.ParseSessionID(raw)
	if err != nil {
		t.Fatalf("ParseSessionID(%q): %v", raw, err)
	}
	return clientui.SessionSummary{
		SessionID: id,
		UpdatedAt: updatedAt,
	}
}

func TestSessionPickerScrollsAndSelects(t *testing.T) {
	now := time.Date(2026, time.February, 8, 12, 0, 0, 0, time.UTC)
	summaries := make([]clientui.SessionSummary, 0, 20)
	for i := 0; i < 20; i++ {
		summaries = append(summaries, pickerTestSummary(t, fmt.Sprintf("10000000-0000-4000-8000-%012d", i), now.Add(-time.Duration(i)*time.Minute)))
	}

	m := newTestSessionPickerModel(t, summaries, sessionPickerHeaderInfo{})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 8})
	m = next.(*sessionPickerModel)
	for i := 0; i < 16; i++ {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = next.(*sessionPickerModel)
	}

	tab := m.tab(sessioncontract.SessionCategoryMain)
	if got := tab.selectedIndex(); got == nil || *got != 16 {
		t.Fatalf("selected index=%v want 16", got)
	}
	if tab.offset == 0 {
		t.Fatalf("offset should advance for scroll")
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(*sessionPickerModel)
	open, present := m.result.(sessionPickerOpenResult)
	if !present || open.sessionID != summaries[15].SessionID {
		t.Fatalf("selected=%+v want %s", m.result, summaries[15].SessionID.String())
	}
}

func TestSessionPickerPageKeysMoveByVisibleWindow(t *testing.T) {
	now := time.Date(2026, time.February, 8, 12, 0, 0, 0, time.UTC)
	summaries := make([]clientui.SessionSummary, 0, 20)
	for i := 0; i < 20; i++ {
		summaries = append(summaries, pickerTestSummary(t, fmt.Sprintf("10000000-0000-4000-8000-%012d", i), now.Add(-time.Duration(i)*time.Minute)))
	}
	model := newTestSessionPickerModel(t, summaries, sessionPickerHeaderInfo{})
	model.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	tab := model.tab(sessioncontract.SessionCategoryMain)
	pageSize := len(model.visibleRowsFromOffset(tab, tab.offset))
	if pageSize < 1 {
		t.Fatal("visible picker page is empty")
	}

	runSessionPickerCommands(t, model, pickerUpdateCommand(t, model, tea.KeyMsg{Type: tea.KeyPgDown}))
	if selected := tab.selectedIndex(); selected == nil || *selected != pageSize {
		t.Fatalf("PgDn selected index = %v, want %d", selected, pageSize)
	}
	runSessionPickerCommands(t, model, pickerUpdateCommand(t, model, tea.KeyMsg{Type: tea.KeyPgUp}))
	if selected := tab.selectedIndex(); selected == nil || *selected != 0 {
		t.Fatalf("PgUp selected index = %v, want 0", selected)
	}
}

func TestSessionPickerEnterDefaultsToCreateNew(t *testing.T) {
	m := newTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{})
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(*sessionPickerModel)
	if _, ok := m.result.(sessionPickerCreateResult); !ok {
		t.Fatal("expected default selection to create a new session")
	}
}

func TestSessionPickerNewHotkeyAndExitKeys(t *testing.T) {
	m := newTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{})

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = next.(*sessionPickerModel)
	if _, ok := m.result.(sessionPickerCreateResult); !ok {
		t.Fatal("expected create-new result")
	}

	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyEsc},
		{Type: tea.KeyRunes, Runes: []rune{'q'}},
	} {
		m = newTestSessionPickerModel(t, []clientui.SessionSummary{pickerTestSummary(t, "20000000-0000-4000-8000-000000000009", time.Now().UTC())}, sessionPickerHeaderInfo{})
		next, cmd := m.Update(key)
		m = next.(*sessionPickerModel)
		if cmd != nil {
			t.Fatalf("%v unexpectedly ended the session picker", key)
		}
		selected := m.tab(sessioncontract.SessionCategoryMain).selectedIndex()
		if selected == nil || *selected != 0 || m.result != nil {
			t.Fatalf("%v changed picker state: selected=%v result=%+v", key, selected, m.result)
		}
	}

	m = newTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{})
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	m = next.(*sessionPickerModel)
	if cmd == nil {
		t.Fatal("expected Ctrl+C to exit the session picker")
	}
	if _, ok := m.result.(sessionPickerCancelResult); !ok {
		t.Fatal("expected Ctrl+C cancellation result")
	}
}

func TestSessionPickerIgnoresMouseSGRRunes(t *testing.T) {
	m := newTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{})
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("[<64;81;40M[<65;80;39M")})
	m = next.(*sessionPickerModel)
	if m.result != nil {
		t.Fatalf("expected mouse sgr runes ignored, got result=%+v", m.result)
	}
}

func TestSessionPickerHeaderLoadingKeepsAnimatingAfterPagesComplete(t *testing.T) {
	m := newUninitializedTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{
		loadHeaderFacts: func(context.Context) (*sessionPickerHeaderFacts, error) {
			return &sessionPickerHeaderFacts{Model: sessionPickerTestModelFacts("gpt-5", "high")}, nil
		},
	})
	main := m.startBodyRequest(sessioncontract.SessionCategoryMain, sessionPickerBodyRequestInitial)
	subagents := m.startBodyRequest(sessioncontract.SessionCategorySubagent, sessionPickerBodyRequestInitial)
	m.Update(main())
	m.Update(subagents())
	_, tick := m.Update(sessionPickerSpinnerTickMsg{generation: *m.scheduledSpinnerGeneration})
	if tick == nil {
		t.Fatal("header loading must continue animating after Session pages finish")
	}
	m.Update(tick())
	if m.spinnerFrame < 2 {
		t.Fatal("header loading did not advance the spinner")
	}
	m.Update(m.collectHeaderFactsCmd()())
	if m.reconcileSpinnerTick() != nil {
		t.Fatal("completed header loading continued scheduling animation")
	}
}

func TestSessionPickerHeaderFailureDoesNotBlockSessionOpening(t *testing.T) {
	failure := errors.New("settings unavailable")
	summaries := make([]clientui.SessionSummary, 20)
	for i := range summaries {
		summaries[i] = pickerTestSummary(t, fmt.Sprintf("10000000-0000-4000-8000-%012d", i), time.Now().UTC())
	}
	m := newTestSessionPickerModel(t, summaries, sessionPickerHeaderInfo{
		loadHeaderFacts: func(context.Context) (*sessionPickerHeaderFacts, error) {
			return nil, failure
		},
	})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 10})
	for range 15 {
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	selected := m.main.selected
	offset := m.main.offset
	activeTab := m.activeTab
	pages := append([]sessionPickerPageSegment(nil), m.main.segments...)
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.main.selected != selected || !reflect.DeepEqual(m.main.segments, pages) || m.main.offset != offset || m.activeTab != activeTab {
		t.Fatal("opening changed Session selection, loaded pages, viewport, or active tab")
	}
	if !errors.Is(m.headerFactsErr, failure) {
		t.Fatal("header failure diagnostic was lost")
	}
	if _, ok := m.result.(sessionPickerOpenResult); !ok {
		t.Fatal("header failure blocked opening the selected Session")
	}
}

func TestSessionPickerListFailureKeepsRetryPriorityOverHeaderFailure(t *testing.T) {
	failure := errors.New("read unavailable")
	failedMain := false
	loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		if request.Category == sessioncontract.SessionCategoryMain && !failedMain {
			failedMain = true
			return sessionPageLoadResult{err: failure}
		}
		response := pickerPageResponse(t, request)
		if request.Category == sessioncontract.SessionCategoryMain {
			response.Sessions = []clientui.SessionSummary{pickerTestSummary(t, "20000000-0000-4000-8000-000000000010", time.Now().UTC())}
		}
		return sessionPageLoadResult{response: response}
	}}
	m := newSessionPickerModel(t.Context(), loader, "dark", sessionPickerHeaderInfo{
		loadHeaderFacts: func(context.Context) (*sessionPickerHeaderFacts, error) {
			return nil, failure
		},
	})
	runSessionPickerCommands(t, m, m.Init())
	_, retry := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	runSessionPickerCommands(t, m, retry)
	if m.main.bodyPhase != sessionPickerBodyReady || !errors.Is(m.headerFactsErr, failure) {
		t.Fatal("Enter must recover the failed active list before retrying header metadata")
	}
}

func TestSessionPickerHeaderIdentifiesWorkingDirectory(t *testing.T) {
	for _, inHome := range []bool{true, false} {
		t.Run(fmt.Sprintf("inside home=%t", inHome), func(t *testing.T) {
			workdir := t.TempDir()
			home := t.TempDir()
			want := filepath.ToSlash(workdir)
			if inHome {
				home = filepath.Dir(workdir)
				want = "~/" + filepath.Base(workdir)
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Chdir(workdir)
			model := newUninitializedTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{
				StatusRequest: uiStatusRequest{WorkspaceRoot: workdir},
			})
			cmd := collectSessionPickerStatusCmd(model.header)
			if cmd == nil {
				t.Fatal("missing header status collection")
			}
			model.Update(cmd())
			if model.header.CWD != want {
				t.Fatalf("header working directory = %q, want %q", model.header.CWD, want)
			}
		})
	}
}

func TestSessionPickerHeaderLoadsGitBranchAsync(t *testing.T) {
	repoRoot := initStatusLineGitRepo(t, "picker-branch")
	m := newUninitializedTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{
		Version: "1.2.3",
		loadHeaderFacts: func(context.Context) (*sessionPickerHeaderFacts, error) {
			return &sessionPickerHeaderFacts{Model: sessionPickerTestModelFacts("gpt-6.1-sol", "high")}, nil
		},
		StatusRequest: uiStatusRequest{
			WorkspaceRoot: repoRoot,
			Settings:      config.Settings{Model: "gpt-6.1-sol", ThinkingLevel: "high"},
			AuthStatus:    &staticAuthStatusClient{response: authStatusResponse(authpb.AuthMethod_AUTH_METHOD_NONE)},
		},
	})
	cmd := collectSessionPickerStatusCmd(m.header)
	if cmd == nil {
		t.Fatal("expected async git branch command")
	}

	next, _ := m.Update(cmd())
	updated := next.(*sessionPickerModel)
	updated.Update(updated.collectHeaderFactsCmd()())
	plain := stripANSIAndTrimRight(updated.renderHeader())
	for _, want := range []string{"git picker-branch", "gpt-6.1-sol high"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected async status value %q in header, got %q", want, plain)
		}
	}
}

func TestSessionPickerHeaderInitialAsyncPaintUsesOnlyStaticShell(t *testing.T) {
	repoRoot := initStatusLineGitRepo(t, "picker-branch")
	m := newUninitializedTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{
		Version:       "1.2.3",
		ServerAddress: "127.0.0.1:53082",
		loadHeaderFacts: func(context.Context) (*sessionPickerHeaderFacts, error) {
			return &sessionPickerHeaderFacts{Model: sessionPickerTestModelFacts("gpt-6.1-sol", "high")}, nil
		},
		StatusRequest: uiStatusRequest{
			WorkspaceRoot: repoRoot,
			Settings:      config.Settings{Model: "gpt-6.1-sol", ThinkingLevel: "high"},
			AuthStatus:    &staticAuthStatusClient{response: authStatusResponse(authpb.AuthMethod_AUTH_METHOD_NONE)},
		},
	})
	m.width = 80
	cmd := collectSessionPickerStatusCmd(m.header)
	if cmd == nil {
		t.Fatal("expected async status command")
	}

	before := stripANSIAndTrimRight(m.View())
	for _, unexpected := range []string{"git picker-branch", "No auth", "gpt-6.1-sol high", repoRoot} {
		if strings.Contains(before, unexpected) {
			t.Fatalf("did not expect async value %q before status arrives, got %q", unexpected, before)
		}
	}
}

func TestSessionPickerStatusOmitsAbsentModel(t *testing.T) {
	header := sessionPickerHeaderInfo{
		StatusRequest: uiStatusRequest{
			WorkspaceRoot: t.TempDir(),
			Settings: config.Settings{
				Model:          "server-default",
				ThinkingLevel:  "high",
				ModelVerbosity: config.ModelVerbosity("high"),
			},
			AuthStatus: &staticAuthStatusClient{response: authStatusResponse(authpb.AuthMethod_AUTH_METHOD_OAUTH)},
		},
	}
	cmd := collectSessionPickerStatusCmd(header)
	if cmd == nil {
		t.Fatal("expected async status command")
	}
	model := newTestSessionPickerModel(t, nil, header)
	model.Update(cmd())
	if model.header.Model != "" {
		t.Fatalf("absent model projected as %q", model.header.Model)
	}
}

func sessionPickerTestModelFacts(name, thinkingLevel string) *sessionPickerModelFacts {
	return &sessionPickerModelFacts{
		Name:          &name,
		ThinkingLevel: &thinkingLevel,
	}
}

func TestSessionPickerHeaderReflowsMainInfoWhenNarrow(t *testing.T) {
	m := newTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{
		Version:       "1.2.3",
		CWD:           "~/very/long/repository/path",
		Branch:        "main",
		Model:         "gpt-5.1-ultra high",
		ServerAddress: "127.0.0.1:53082",
	})
	m.width = 24

	plain := stripANSIAndTrimRight(m.renderHeader())
	if strings.Contains(plain, "git main · ~/very/long/repository/path") {
		t.Fatalf("expected narrow header to reflow main info, got %q", plain)
	}
	for _, want := range []string{
		"Kent v1.2.3",
		"git main",
		"…",
		"gpt-5.1-ultra high",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected narrow header to contain %q, got %q", want, plain)
		}
	}
}

func TestSessionPickerHeaderRendersMissingRemoteAddressFallback(t *testing.T) {
	m := newTestSessionPickerModel(t, nil, sessionPickerHeaderInfo{
		Version: "1.2.3",
		CWD:     "~/repo",
		Model:   "gpt-5 high",
	})
	m.width = 80

	plain := stripANSIAndTrimRight(m.renderHeader())
	if !strings.Contains(plain, "Server") {
		t.Fatalf("expected remote server fallback copy, got %q", plain)
	}
}

func TestSessionPickerHeaderTinyWidthKeepsRowsVisible(t *testing.T) {
	m := newTestSessionPickerModel(t, []clientui.SessionSummary{pickerTestSummary(t, "20000000-0000-4000-8000-000000000009", time.Now().UTC())}, sessionPickerHeaderInfo{
		Version:       "1.2.3",
		CWD:           "~/very/long/path/to/repo",
		Branch:        "feature/very-long-branch",
		Model:         "custom-model high",
		ServerAddress: "127.0.0.1:53082",
	})
	m.width = 8
	m.height = 8

	if got := m.visibleLineBudget(); got < 1 {
		t.Fatalf("visible line budget = %d, want at least 1", got)
	}
	view := stripANSIAndTrimRight(m.View())
	if !strings.Contains(view, "◈") {
		t.Fatalf("expected at least selected row visible at tiny width, got %q", view)
	}
}
