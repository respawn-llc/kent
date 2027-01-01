package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"core/shared/apicontract"
	"core/shared/clientui"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"

	tea "github.com/charmbracelet/bubbletea"
)

var runSessionPickerFlow = runSessionPicker

const sessionPickerPageSize = 50

type sessionPageLoader interface {
	Subscribe(context.Context) (apicontract.WorkflowEventSubscription, error)
	ProjectID() string
	ListSessionPage(context.Context, sessionPageRequest) (sessionPageResponse, error)
}

type sessionPageRequest struct {
	ProjectID string
	Category  sessioncontract.SessionCategory
	Offset    *int
	Limit     *int
}

type sessionPageResponse struct {
	ProjectID  string
	Category   sessioncontract.SessionCategory
	Sessions   []clientui.SessionSummary
	NextOffset *int
}

type sessionPickerResult interface {
	isSessionPickerResult()
}

type sessionPickerCreateResult struct{}
type sessionPickerCancelResult struct{}
type sessionPickerOpenResult struct {
	sessionID runtimeids.SessionID
}

func newSessionPickerCreateResult() sessionPickerResult {
	return sessionPickerCreateResult{}
}

func newSessionPickerCancelResult() sessionPickerResult {
	return sessionPickerCancelResult{}
}

func newSessionPickerOpenResult(sessionID runtimeids.SessionID) sessionPickerResult {
	return sessionPickerOpenResult{sessionID: sessionID}
}

func (sessionPickerCreateResult) isSessionPickerResult() {}
func (sessionPickerCancelResult) isSessionPickerResult() {}
func (sessionPickerOpenResult) isSessionPickerResult()   {}

type sessionPickerModel struct {
	subscription   apicontract.WorkflowEventSubscription
	loader         sessionPageLoader
	requestContext context.Context
	header         sessionPickerHeaderInfo
	activeTab      sessioncontract.SessionCategory
	main           sessionPickerTab
	subagents      sessionPickerTab
	width          int
	height         int
	theme          string
	styles         sessionPickerStyles
	result         sessionPickerResult

	spinnerFrame               int
	spinnerSequence            uint64
	scheduledSpinnerGeneration *uint64
	startupStatus              *startupPickerStatusModel
	updateStatus               *serverpb.UpdateStatus
	clock                      func() time.Time
	headerFactsLoading         bool
	headerFactsErr             error
}

type sessionPickerPageRequest = startupPickerPageRequest[sessionPageRequest]

type sessionPickerPageLoadedMsg struct {
	request  *sessionPickerPageRequest
	response sessionPageResponse
	err      error
}

type sessionPickerSpinnerTickMsg struct {
	generation uint64
}

func newSessionPickerModel(
	requestContext context.Context,
	loader sessionPageLoader,
	theme string,
	header sessionPickerHeaderInfo,
) *sessionPickerModel {
	if requestContext == nil {
		panic("session picker requires a request context")
	}
	if loader == nil {
		panic("session picker requires a page loader")
	}
	startupStatus := newStartupPickerStatusModel()
	if header.Notice != nil {
		startupStatus.notice = *header.Notice
	}
	return &sessionPickerModel{
		loader:             loader,
		requestContext:     requestContext,
		header:             header,
		activeTab:          sessioncontract.SessionCategoryMain,
		main:               newSessionPickerTab(sessioncontract.SessionCategoryMain),
		subagents:          newSessionPickerTab(sessioncontract.SessionCategorySubagent),
		width:              defaultPickerWidth,
		height:             defaultPickerHeight,
		theme:              theme,
		styles:             newSessionPickerStyles(theme),
		startupStatus:      startupStatus,
		clock:              time.Now,
		headerFactsLoading: header.loadHeaderFacts != nil,
	}
}

func (m *sessionPickerModel) Init() tea.Cmd {
	commands := []tea.Cmd{
		m.subscribeCatalogCmd(),
		m.startBodyRequest(sessioncontract.SessionCategoryMain, sessionPickerBodyRequestInitial),
		m.startBodyRequest(sessioncontract.SessionCategorySubagent, sessionPickerBodyRequestInitial),
		collectSessionPickerStatusCmd(m.header),
		m.collectHeaderFactsCmd(),
	}
	if updateStatus := m.collectUpdateStatusCmd(); updateStatus != nil {
		commands = append(commands, updateStatus)
	}
	if tick := m.reconcileSpinnerTick(); tick != nil {
		commands = append(commands, tick)
	}
	return tea.Batch(commands...)
}

func (m *sessionPickerModel) tab(category sessioncontract.SessionCategory) *sessionPickerTab {
	switch category {
	case sessioncontract.SessionCategoryMain:
		return &m.main
	case sessioncontract.SessionCategorySubagent:
		return &m.subagents
	default:
		panic(fmt.Sprintf("unknown session picker category %q", category))
	}
}

func (m *sessionPickerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch message := msg.(type) {
	case sessionPickerSubscribedMsg:
		if message.err != nil {
			m.header.Notice = &startupPickerNotice{Text: "Session updates unavailable", Kind: startupPickerNoticeError, Diagnostic: message.err}
			return m, nil
		}
		m.subscription = message.subscription
		return m, m.waitCatalogChangeCmd()
	case sessionPickerCatalogChangedMsg:
		if message.err != nil {
			m.header.Notice = &startupPickerNotice{Text: "Session updates stopped", Kind: startupPickerNoticeError, Diagnostic: message.err}
			return m, nil
		}
		m.main.refreshPending = true
		m.subagents.refreshPending = true
		return m, tea.Batch(
			m.startBodyRequest(sessioncontract.SessionCategoryMain, sessionPickerBodyRequestRetry),
			m.startBodyRequest(sessioncontract.SessionCategorySubagent, sessionPickerBodyRequestRetry),
			m.waitCatalogChangeCmd(),
		)
	case sessionPickerPageLoadedMsg:
		tab := m.tab(message.request.intent.Category)
		if tab.request != message.request {
			return m, nil
		}
		cmd := m.applyPageLoaded(tab, message)
		if tab.refreshPending {
			cmd = tea.Batch(cmd, m.startBodyRequest(tab.category, sessionPickerBodyRequestRetry))
		}
		return m, tea.Batch(cmd, m.reconcileSpinnerTick())
	case sessionPickerSpinnerTickMsg:
		if m.scheduledSpinnerGeneration == nil || message.generation != *m.scheduledSpinnerGeneration {
			return m, nil
		}
		m.scheduledSpinnerGeneration = nil
		m.spinnerFrame++
		return m, m.reconcileSpinnerTick()
	case sessionPickerStatusMsg:
		m.header.CWD = sessionPickerStatusText(message.cwd)
		m.header.Branch = sessionPickerStatusText(message.branch)
		m.ensureSelectedVisible(m.tab(m.activeTab))
		return m, nil
	case sessionPickerHeaderFactsMsg:
		m.headerFactsLoading = false
		m.headerFactsErr = message.err
		if message.facts != nil {
			m.header.Model = sessionPickerStatusText(sessionPickerModelSummary(message.facts.Model))
			m.header.Provider = message.facts.Provider
		}
		m.ensureSelectedVisible(m.tab(m.activeTab))
		return m, m.reconcileSpinnerTick()
	case sessionPickerUpdateStatusMsg:
		return m, m.applyUpdateStatus(message)
	case tea.WindowSizeMsg:
		if message.Width > 0 {
			m.width = message.Width
		}
		if message.Height > 0 {
			m.height = message.Height
		}
		m.ensureSelectedVisible(m.tab(m.activeTab))
		return m, nil
	case tea.KeyMsg:
		return m, m.handleKey(message)
	case tea.KeyType:
		return m, m.handleKey(tea.KeyMsg{Type: message})
	}
	return m, nil
}

func sessionPickerStatusText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (m *sessionPickerModel) handleKey(key tea.KeyMsg) tea.Cmd {
	switch key.Type {
	case tea.KeyUp:
		return m.moveSelection(-1)
	case tea.KeyDown:
		return m.moveSelection(1)
	case tea.KeyPgUp:
		return m.moveSelectionPage(-1)
	case tea.KeyPgDown:
		return m.moveSelectionPage(1)
	case tea.KeyTab, tea.KeyShiftTab, tea.KeyLeft, tea.KeyRight:
		return m.switchTab()
	case tea.KeyRunes:
		filtered, _ := stripMouseSGRRunes(key.Runes)
		if len(filtered) != 1 {
			return nil
		}
		switch filtered[0] {
		case 'k':
			return m.moveSelection(-1)
		case 'j':
			return m.moveSelection(1)
		case 'h', 'l':
			return m.switchTab()
		case 'n':
			m.result = newSessionPickerCreateResult()
			return tea.Quit
		}
	case tea.KeyEnter:
		tab := m.tab(m.activeTab)
		if tab.bodyPhase == sessionPickerBodyFailed {
			return m.startBodyRequest(m.activeTab, sessionPickerBodyRequestRetry)
		}
		switch selected := tab.selected.(type) {
		case sessionPickerCreateSelection:
			m.result = newSessionPickerCreateResult()
			return tea.Quit
		case sessionPickerSessionSelection:
			m.result = newSessionPickerOpenResult(selected.sessionID)
			return tea.Quit
		}
	case tea.KeyCtrlC:
		m.result = newSessionPickerCancelResult()
		return tea.Quit
	}
	return nil
}

func (m *sessionPickerModel) switchTab() tea.Cmd {
	if m.activeTab == sessioncontract.SessionCategoryMain {
		m.activeTab = sessioncontract.SessionCategorySubagent
	} else {
		m.activeTab = sessioncontract.SessionCategoryMain
	}
	tab := m.tab(m.activeTab)
	m.ensureSelectedVisible(tab)
	if tab.bodyPhase == sessionPickerBodyFailed {
		return m.startBodyRequest(m.activeTab, sessionPickerBodyRequestRetry)
	}
	return nil
}

func (m *sessionPickerModel) moveSelection(delta int) tea.Cmd {
	tab := m.tab(m.activeTab)
	if tab.bodyPhase != sessionPickerBodyReady && tab.bodyPhase != sessionPickerBodyEmpty {
		return nil
	}
	index := tab.selectedIndex()
	if index == nil {
		if tab.itemCount() > 0 {
			return m.selectTabIndex(tab, 0)
		}
		return nil
	}
	next := *index + delta
	if next >= 0 && next < tab.itemCount() {
		return m.selectTabIndex(tab, next)
	}
	if delta > 0 {
		if len(tab.segments) == 0 {
			return nil
		}
		nextOffset := tab.segments[len(tab.segments)-1].nextOffset
		if nextOffset == nil {
			return nil
		}
		return m.startDirectionalRequest(tab, *nextOffset, startupPickerPageNext)
	}
	if !tab.containsNewestEdge() {
		requestedOffset := tab.segments[0].requestedOffset - sessionPickerPageSize
		if requestedOffset < 0 {
			requestedOffset = 0
		}
		return m.startDirectionalRequest(tab, requestedOffset, startupPickerPagePrevious)
	}
	return nil
}

func (m *sessionPickerModel) moveSelectionPage(direction int) tea.Cmd {
	if direction != -1 && direction != 1 {
		panic("session picker page direction must be -1 or 1")
	}
	tab := m.tab(m.activeTab)
	if tab.bodyPhase != sessionPickerBodyReady && tab.bodyPhase != sessionPickerBodyEmpty {
		return nil
	}
	index := tab.selectedIndex()
	if index == nil {
		if tab.itemCount() == 0 {
			return nil
		}
		if direction > 0 {
			return m.selectTabIndex(tab, 0)
		}
		return m.selectTabIndex(tab, tab.itemCount()-1)
	}
	pageSize := len(m.visibleRowsFromOffset(tab, tab.offset))
	if pageSize < 1 {
		pageSize = 1
	}
	next := *index + direction*pageSize
	if next >= 0 && next < tab.itemCount() {
		return m.selectTabIndex(tab, next)
	}
	if direction > 0 {
		if len(tab.segments) > 0 {
			nextOffset := tab.segments[len(tab.segments)-1].nextOffset
			if nextOffset != nil {
				return m.startDirectionalRequest(tab, *nextOffset, startupPickerPageNext)
			}
		}
		if tab.itemCount() > 0 {
			return m.selectTabIndex(tab, tab.itemCount()-1)
		}
		return nil
	}
	if !tab.containsNewestEdge() {
		requestedOffset := tab.segments[0].requestedOffset - sessionPickerPageSize
		if requestedOffset < 0 {
			requestedOffset = 0
		}
		return m.startDirectionalRequest(tab, requestedOffset, startupPickerPagePrevious)
	}
	if tab.itemCount() > 0 {
		return m.selectTabIndex(tab, 0)
	}
	return nil
}

func (m *sessionPickerModel) selectTabIndex(tab *sessionPickerTab, index int) tea.Cmd {
	tab.selectIndex(index)
	m.ensureSelectedVisible(tab)
	return nil
}

func (m *sessionPickerModel) startBodyRequest(category sessioncontract.SessionCategory, kind sessionPickerBodyRequestKind) tea.Cmd {
	tab := m.tab(category)
	if tab.hasPendingRequest() {
		return nil
	}
	if kind == sessionPickerBodyRequestRetry {
		tab.refreshPending = false
		m.clearPickerFailureForTab(tab, sessionPickerOperationDirectionalPage)
		tab.resetForFreshLoad()
	}
	request := m.pageRequest(category, startupPickerPageInitial, 0)
	tab.request = request
	tab.bodyPhase = sessionPickerBodyInitialLoading
	load := m.loadPageCmd(request)
	if kind == sessionPickerBodyRequestRetry {
		return tea.Batch(load, m.reconcileSpinnerTick())
	}
	return load
}

func (m *sessionPickerModel) startDirectionalRequest(tab *sessionPickerTab, requestedOffset int, direction startupPickerPageDirection) tea.Cmd {
	if tab.hasPendingRequest() {
		return nil
	}
	request := m.pageRequest(tab.category, direction, requestedOffset)
	tab.request = request
	return tea.Batch(
		m.loadPageCmd(request),
		m.reconcileSpinnerTick(),
	)
}

func (m *sessionPickerModel) pageRequest(category sessioncontract.SessionCategory, direction startupPickerPageDirection, offset int) *sessionPickerPageRequest {
	limit := sessionPickerPageSize
	return &sessionPickerPageRequest{
		direction: direction,
		intent: sessionPageRequest{
			ProjectID: m.loader.ProjectID(),
			Category:  category,
			Offset:    &offset,
			Limit:     &limit,
		},
	}
}

func (m *sessionPickerModel) loadPageCmd(request *sessionPickerPageRequest) tea.Cmd {
	return func() tea.Msg {
		response, err := m.loader.ListSessionPage(m.requestContext, request.intent)
		return sessionPickerPageLoadedMsg{
			request: request, response: response, err: err,
		}
	}
}

func validateSessionPickerPage(
	response sessionPageResponse,
	expectedProjectID string,
	expectedCategory sessioncontract.SessionCategory,
) error {
	if response.ProjectID != expectedProjectID {
		return fmt.Errorf(
			"session picker page project %q does not match requested project %q",
			response.ProjectID,
			expectedProjectID,
		)
	}
	if response.Category != expectedCategory {
		return fmt.Errorf(
			"session picker page category %q does not match requested category %q",
			response.Category,
			expectedCategory,
		)
	}
	if len(response.Sessions) > sessionPickerPageSize {
		return fmt.Errorf(
			"session picker page contains %d sessions, exceeding requested bound %d",
			len(response.Sessions),
			sessionPickerPageSize,
		)
	}
	return nil
}

func (m *sessionPickerModel) applyPageLoaded(tab *sessionPickerTab, message sessionPickerPageLoadedMsg) tea.Cmd {
	request := message.request
	query := request.intent
	tab.request = nil
	operation := sessionPickerOperationDirectionalPage
	if request.direction == startupPickerPageInitial {
		operation = sessionPickerOperationBodyPage
	}
	if message.err != nil {
		tab.resetForFreshLoad()
		tab.bodyPhase = sessionPickerBodyFailed
		m.recordPickerFailureForTab(tab, operation, sessionPickerFailurePageRequest, message.err)
		return nil
	}
	if err := validateSessionPickerPage(message.response, query.ProjectID, tab.category); err != nil {
		tab.resetForFreshLoad()
		tab.bodyPhase = sessionPickerBodyFailed
		m.recordPickerFailureForTab(tab, operation, sessionPickerFailurePageContract, err)
		return nil
	}
	if request.direction == startupPickerPageInitial {
		tab.replaceSegments(*query.Offset, message.response)
		m.clearPickerFailureForTab(tab, operation)
		m.ensureSelectedVisible(tab)
		return m.maybeCompleteAllEmpty()
	}
	segment := newSessionPickerPageSegment(*query.Offset, message.response)
	switch request.direction {
	case startupPickerPageNext:
		tab.segments = appendBoundedPickerPage(tab.segments, segment)
		appended := tab.segments[len(tab.segments)-1]
		if len(appended.sessions) > 0 {
			tab.selected = newSessionPickerSessionSelection(appended.sessions[0].SessionID)
		}
	case startupPickerPagePrevious:
		tab.segments = prependBoundedPickerPage(tab.segments, segment)
		prepended := tab.segments[0]
		if len(prepended.sessions) > 0 {
			tab.selected = newSessionPickerSessionSelection(prepended.sessions[len(prepended.sessions)-1].SessionID)
		}
	default:
		err := fmt.Errorf(
			"session picker directional request has invalid direction: project=%q category=%q direction=%d requested_offset=%d",
			query.ProjectID,
			tab.category,
			request.direction,
			*query.Offset,
		)
		if m.header.Debug {
			panic(err)
		}
		tab.resetForFreshLoad()
		tab.bodyPhase = sessionPickerBodyFailed
		m.recordPickerFailureForTab(
			tab,
			operation,
			sessionPickerFailurePageContract,
			err,
		)
		return nil
	}
	tab.bodyPhase = sessionPickerBodyReady
	m.clearPickerFailureForTab(tab, operation)
	m.ensureSelectedVisible(tab)
	return nil
}

func (m *sessionPickerModel) maybeCompleteAllEmpty() tea.Cmd {
	if m.main.bodyPhase != sessionPickerBodyEmpty || m.subagents.bodyPhase != sessionPickerBodyEmpty {
		return nil
	}
	m.result = newSessionPickerCreateResult()
	return tea.Quit
}

func (m *sessionPickerModel) hasPendingPageRequest() bool {
	return m.main.hasPendingRequest() || m.subagents.hasPendingRequest()
}

func (m *sessionPickerModel) reconcileSpinnerTick() tea.Cmd {
	if (!m.hasPendingPageRequest() && !m.headerFactsLoading) || m.scheduledSpinnerGeneration != nil {
		return nil
	}
	m.spinnerSequence++
	generation := m.spinnerSequence
	m.scheduledSpinnerGeneration = &generation
	return tea.Tick(spinnerTickInterval, func(time.Time) tea.Msg {
		return sessionPickerSpinnerTickMsg{generation: generation}
	})
}

func runSessionPicker(ctx context.Context, loader sessionPageLoader, theme string, header sessionPickerHeaderInfo) (result sessionPickerResult, err error) {
	lifecycle := newSessionPickerLifecycle(sessionPickerLifecycleOptions{
		Loader: loader,
		Theme:  theme,
		Header: header,
	})
	defer func() { err = errors.Join(err, lifecycle.Close()) }()
	finalModel, err := runContextualStartupPicker(ctx, lifecycle)
	if err != nil {
		return nil, err
	}
	if finalModel != lifecycle {
		return nil, fmt.Errorf("unexpected picker lifecycle model type %T", finalModel)
	}
	result = lifecycle.Result()
	if err := validateSessionPickerLifecycleResult(result); err != nil {
		return nil, err
	}
	return result, nil
}
