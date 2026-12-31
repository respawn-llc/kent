package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"core/shared/apicontract"
	"core/shared/clientui"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"

	tea "github.com/charmbracelet/bubbletea"
)

type sessionPageLoadResult struct {
	response sessionPageResponse
	err      error
}

type sessionPageLoadCall struct {
	context  context.Context
	request  sessionPageRequest
	complete chan sessionPageLoadResult
}

type recordingSessionPageLoader struct {
	responses func(sessionPageRequest) sessionPageLoadResult
	started   chan sessionPageLoadCall
}

func (*recordingSessionPageLoader) Subscribe(context.Context) (apicontract.WorkflowEventSubscription, error) {
	return quietPickerSubscription{}, nil
}

type quietPickerSubscription struct{}

func (quietPickerSubscription) Next(context.Context) (*workflowpb.ProjectEvent, error) {
	return nil, io.EOF
}
func (quietPickerSubscription) Close() error { return nil }

type pickerBroadcastSubscription struct {
	events []*workflowpb.ProjectEvent
}

func (s *pickerBroadcastSubscription) Next(context.Context) (*workflowpb.ProjectEvent, error) {
	if len(s.events) == 0 {
		return nil, io.EOF
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}

func (*pickerBroadcastSubscription) Close() error { return nil }

func TestSessionPickerIgnoresCatalogChangesForOtherProjects(t *testing.T) {
	lifecycle := newTestSessionPickerLifecycle(t, &recordingSessionPageLoader{})
	otherProject := "other-project"
	subscription := &pickerBroadcastSubscription{events: []*workflowpb.ProjectEvent{
		{ProjectId: &otherProject, Resource: workflowpb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG},
	}}
	_, observe := lifecycle.Update(sessionPickerSubscribedMsg{subscription: subscription})
	_, next := lifecycle.Update(observe())
	if next != nil {
		t.Fatal("the picker scheduled a refresh for another Project's catalog change")
	}
}

func (*recordingSessionPageLoader) ProjectID() string {
	return "picker-test-project"
}

func (l *recordingSessionPageLoader) ListSessionPage(ctx context.Context, request sessionPageRequest) (sessionPageResponse, error) {
	if l.started != nil {
		call := sessionPageLoadCall{context: ctx, request: request, complete: make(chan sessionPageLoadResult, 1)}
		l.started <- call
		select {
		case result := <-call.complete:
			return result.response, result.err
		case <-ctx.Done():
			return sessionPageResponse{}, ctx.Err()
		}
	}
	if l.responses == nil {
		return sessionPageResponse{}, nil
	}
	result := l.responses(request)
	return result.response, result.err
}

func TestSessionPickerLifecycleInitialJourneys(t *testing.T) {
	identities := map[sessioncontract.SessionCategory]runtimeids.SessionID{
		sessioncontract.SessionCategoryMain:     runtimeids.NewSessionID(),
		sessioncontract.SessionCategorySubagent: runtimeids.NewSessionID(),
	}
	started := make(chan sessionPageLoadCall, 2)
	loader := &recordingSessionPageLoader{started: started}
	lifecycle := newTestSessionPickerLifecycle(t, loader)
	messages := startSessionPickerCommands(lifecycle.Init())
	calls := make(map[sessioncontract.SessionCategory]sessionPageLoadCall, 2)
	for range 2 {
		call := waitSessionPickerValue(t, started)
		requireSessionPicker(t, call.request.ProjectID == loader.ProjectID() &&
			sessionPickerRequestOffset(t, call.request) == 0 &&
			sessionPickerRequestLimit(t, call.request) == sessionPickerPageSize, "initial page request = %+v", call.request)
		calls[call.request.Category] = call
	}
	requireSessionPicker(t, len(calls) == 2, "initial categories = %+v, want main and subagent", calls)
	for category, call := range calls {
		call.complete <- sessionPageLoadResult{response: pickerPageResponse(t, call.request, identities[category].String())}
		lifecycle.Update(waitSessionPickerPageLoaded(t, messages, category))
	}
	lifecycle.Update(tea.KeyMsg{Type: tea.KeyEnter})
	requireSessionPickerResult(t, lifecycle.Result(), sessionPickerCreateResult{})

	empty := newTestSessionPickerLifecycle(t, &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		return sessionPageLoadResult{response: pickerPageResponse(t, request)}
	}})
	runSessionPickerTestCommands(empty.Init(), empty)
	requireSessionPickerResult(t, empty.Result(), sessionPickerCreateResult{})
	selectionLoader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		return sessionPageLoadResult{response: pickerPageResponse(t, request, identities[request.Category].String())}
	}}
	for _, test := range []struct {
		keys []tea.Msg
		want sessionPickerResult
	}{
		{[]tea.Msg{tea.KeyDown, tea.KeyTab, tea.KeyDown, tea.KeyShiftTab, tea.KeyEnter}, newSessionPickerOpenResult(identities[sessioncontract.SessionCategoryMain])},
		{[]tea.Msg{tea.KeyDown, tea.KeyTab, tea.KeyDown, tea.KeyShiftTab, tea.KeyTab, tea.KeyEnter}, newSessionPickerOpenResult(identities[sessioncontract.SessionCategorySubagent])},
	} {
		lifecycle := newTestSessionPickerLifecycle(t, selectionLoader)
		runSessionPickerTestCommands(lifecycle.Init(), lifecycle)
		updateSessionPickerLifecycle(t, lifecycle, test.keys...)
		requireSessionPickerResult(t, lifecycle.Result(), test.want)
	}
}

func TestSessionPickerLifecyclePageFailuresAndRetry(t *testing.T) {
	diagnostic := errors.New("page unavailable")
	request := sessionPageRequest{ProjectID: (&recordingSessionPageLoader{}).ProjectID(), Category: sessioncontract.SessionCategoryMain}
	project, category := pickerPageResponse(t, request), pickerPageResponse(t, request)
	project.ProjectID = "other-project"
	category.Category = sessioncontract.SessionCategorySubagent
	ids := make([]string, sessionPickerPageSize+1)
	for index := range ids {
		ids[index] = fmt.Sprintf("10000000-0000-4000-8000-%012d", index)
	}
	tests := []struct {
		result sessionPageLoadResult
		kind   sessionPickerFailureKind
	}{
		{sessionPageLoadResult{response: project}, sessionPickerFailurePageContract},
		{sessionPageLoadResult{response: category}, sessionPickerFailurePageContract},
		{sessionPageLoadResult{response: pickerPageResponse(t, request, ids...)}, sessionPickerFailurePageContract},
		{sessionPageLoadResult{err: diagnostic}, sessionPickerFailurePageRequest},
	}
	for _, test := range tests {
		loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
			if len(test.result.response.Sessions) > sessionPickerPageSize {
				return sessionPageLoadResult{response: pickerPageResponse(t, request, ids...)}
			}
			result := test.result
			if result.response.ProjectID != request.ProjectID {
				result.response.Category = request.Category
			} else if result.response.Category == request.Category {
				result.response.Category = sessioncontract.SessionCategoryMain
			}
			return result
		}}
		lifecycle := newTestSessionPickerLifecycle(t, loader)
		runSessionPickerTestCommands(lifecycle.Init(), lifecycle)
		mainFailure, mainOK := lifecycle.picker.startupStatus.failure(sessioncontract.SessionCategoryMain, sessionPickerOperationBodyPage)
		subFailure, subOK := lifecycle.picker.startupStatus.failure(sessioncontract.SessionCategorySubagent, sessionPickerOperationBodyPage)
		requireSessionPicker(t, mainOK && subOK && mainFailure.Kind == test.kind && subFailure.Kind == test.kind,
			"page failures = %+v/%v %+v/%v", mainFailure, mainOK, subFailure, subOK)
		requireSessionPicker(t, test.kind != sessionPickerFailurePageRequest || errors.Is(mainFailure.Diagnostic, diagnostic),
			"request failure discarded its diagnostic")
	}

	loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		if request.Category == sessioncontract.SessionCategorySubagent {
			return sessionPageLoadResult{response: pickerPageResponse(t, request)}
		}
		if sessionPickerRequestOffset(t, request) == sessionPickerPageSize {
			return sessionPageLoadResult{err: diagnostic}
		}
		response := pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000001")
		response.NextOffset = ptr(sessionPickerPageSize)
		return sessionPageLoadResult{response: response}
	}}
	lifecycle := newTestSessionPickerLifecycle(t, loader)
	runSessionPickerTestCommands(lifecycle.Init(), lifecycle)
	updateSessionPickerLifecycle(t, lifecycle, tea.KeyDown, tea.KeyDown)
	_, failed := lifecycle.picker.startupStatus.failure(sessioncontract.SessionCategoryMain, sessionPickerOperationDirectionalPage)
	started := make(chan sessionPageLoadCall, 1)
	loader.started = started
	_, retry := lifecycle.Update(tea.KeyMsg{Type: tea.KeyEnter})
	_, obsolete := lifecycle.picker.startupStatus.failure(sessioncontract.SessionCategoryMain, sessionPickerOperationDirectionalPage)
	requireSessionPicker(t, failed && !obsolete, "fresh retry did not clear its directional failure")
	messages := startSessionPickerCommands(retry)
	call := waitSessionPickerValue(t, started)
	tick, ok := waitSessionPickerValue(t, messages).(sessionPickerSpinnerTickMsg)
	_, tickCommand := lifecycle.Update(tick)
	requireSessionPicker(t, sessionPickerRequestOffset(t, call.request) == 0 && ok && tickCommand != nil,
		"retry did not start newest with a fresh spinner")
}

func TestSessionPickerLifecycleDirectionalTraversal(t *testing.T) {
	newest := make([]string, sessionPickerPageSize)
	for index := range newest {
		newest[index] = fmt.Sprintf("10000000-0000-4000-8000-%012d", index)
	}
	requests := make([]int, 0, 4)
	loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		if request.Category == sessioncontract.SessionCategorySubagent {
			return sessionPageLoadResult{response: pickerPageResponse(t, request)}
		}
		offset := sessionPickerRequestOffset(t, request)
		requests = append(requests, offset)
		switch offset {
		case 0:
			response := pickerPageResponse(t, request, newest...)
			response.NextOffset = ptr(sessionPickerPageSize)
			return sessionPageLoadResult{response: response}
		case sessionPickerPageSize:
			response := pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000002")
			response.NextOffset = ptr(2 * sessionPickerPageSize)
			return sessionPageLoadResult{response: response}
		case 2 * sessionPickerPageSize:
			return sessionPageLoadResult{response: pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000003")}
		default:
			t.Fatalf("unexpected page request: %+v", request)
			return sessionPageLoadResult{}
		}
	}}
	lifecycle := newTestSessionPickerLifecycle(t, loader)
	runSessionPickerTestCommands(lifecycle.Init(), lifecycle)
	for range sessionPickerPageSize {
		updateSessionPickerLifecycle(t, lifecycle, tea.KeyMsg{Type: tea.KeyDown})
	}
	_, loadOlder := lifecycle.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, repeated := lifecycle.Update(tea.KeyMsg{Type: tea.KeyDown})
	requireSessionPicker(t, loadOlder != nil && repeated == nil, "crossing a loading edge should issue one page request")
	runSessionPickerTestCommands(loadOlder, lifecycle)
	updateSessionPickerLifecycle(t, lifecycle, tea.KeyMsg{Type: tea.KeyDown})
	requireSessionPicker(t, !lifecycle.picker.main.includesCreateRow(), "evicted newest page retained create row")
	updateSessionPickerLifecycle(t, lifecycle, tea.KeyMsg{Type: tea.KeyUp}, tea.KeyMsg{Type: tea.KeyUp})
	requireSessionPicker(t, len(requests) == 4 &&
		requests[0] == 0 &&
		requests[1] == sessionPickerPageSize &&
		requests[2] == 2*sessionPickerPageSize &&
		requests[3] == 0,
		"directional offsets = %v, want [0 50 100 0]", requests)
	requireSessionPicker(t, len(lifecycle.picker.main.segments) == 2 &&
		lifecycle.picker.main.includesCreateRow(), "picker did not reload newest edge within two-page bound")
	updateSessionPickerLifecycle(t, lifecycle, tea.KeyMsg{Type: tea.KeyEnter})
	requireSessionPickerResult(t, lifecycle.Result(), newSessionPickerOpenResult(mustPickerValue(t, newest[len(newest)-1], runtimeids.ParseSessionID)))
}

func TestSessionPickerLifecyclePreservesRepeatedLiveRows(t *testing.T) {
	loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		if request.Category == sessioncontract.SessionCategorySubagent {
			return sessionPageLoadResult{response: pickerPageResponse(t, request)}
		}
		if sessionPickerRequestOffset(t, request) == 0 {
			response := pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000004")
			response.NextOffset = ptr(sessionPickerPageSize)
			return sessionPageLoadResult{response: response}
		}
		return sessionPageLoadResult{response: pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000004", "20000000-0000-4000-8000-000000000005")}
	}}
	lifecycle := newTestSessionPickerLifecycle(t, loader)
	runSessionPickerTestCommands(lifecycle.Init(), lifecycle)
	updateSessionPickerLifecycle(t, lifecycle, tea.KeyDown, tea.KeyDown)

	sessions := lifecycle.picker.main.sessions()
	requireSessionPicker(t, len(sessions) == 3 &&
		sessions[0].SessionID == sessions[1].SessionID &&
		sessions[2].SessionID.String() == "20000000-0000-4000-8000-000000000005",
		"repeated live rows were changed: %+v", sessions)
	requireSessionPicker(t, lifecycle.picker.main.residentSessionCount() == 3,
		"resident count = %d, want repeated rows included", lifecycle.picker.main.residentSessionCount())
}

func TestSessionPickerLateCompletionCannotSettleRetryAtSameOffset(t *testing.T) {
	firstFailure := errors.New("first page unavailable")
	loader := &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		return sessionPageLoadResult{err: firstFailure}
	}}
	model := newSessionPickerModel(t.Context(), loader, "dark", sessionPickerHeaderInfo{})
	first := model.startBodyRequest(sessioncontract.SessionCategoryMain, sessionPickerBodyRequestInitial)()
	model.Update(first)
	loader.responses = func(request sessionPageRequest) sessionPageLoadResult {
		return sessionPageLoadResult{response: pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000001")}
	}
	_, retry := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	_, next := model.Update(first)
	failure, ok := model.startupStatus.failure(sessioncontract.SessionCategoryMain, sessionPickerOperationBodyPage)
	requireSessionPicker(t, next == nil && model.main.bodyPhase == sessionPickerBodyInitialLoading &&
		ok && errors.Is(failure.Diagnostic, firstFailure), "late completion interrupted the retry")

	runSessionPickerTestCommands(retry, &sessionPickerLifecycle{picker: model})
	_, failed := model.startupStatus.failure(sessioncontract.SessionCategoryMain, sessionPickerOperationBodyPage)
	requireSessionPicker(t, !failed && model.main.residentSessionCount() == 1, "retry did not display the page")
}

func TestSessionPickerInvalidDirectionalResultUsesDebugPolicy(t *testing.T) {
	for _, debugMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%t", debugMode), func(t *testing.T) {
			model := newSessionPickerModel(
				t.Context(),
				&recordingSessionPageLoader{},
				"dark",
				sessionPickerHeaderInfo{
					Debug: debugMode,
				},
			)
			model.main.bodyPhase = sessionPickerBodyReady
			pageRequest := model.pageRequest(sessioncontract.SessionCategoryMain, startupPickerPageDirection(0), sessionPickerPageSize)
			model.main.request = pageRequest
			message := sessionPickerPageLoadedMsg{
				request: pageRequest,
				response: sessionPageResponse{
					ProjectID: model.loader.ProjectID(),
					Category:  sessioncontract.SessionCategoryMain,
				},
			}

			if debugMode {
				defer func() {
					if recover() == nil {
						t.Fatal("debug picker did not panic on invalid directional movement")
					}
				}()
				model.Update(message)
				return
			}

			model.Update(message)
			failure, ok := model.startupStatus.failure(
				sessioncontract.SessionCategoryMain,
				sessionPickerOperationDirectionalPage,
			)
			requireSessionPicker(t, ok &&
				failure.Kind == sessionPickerFailurePageContract &&
				failure.Diagnostic != nil &&
				model.main.bodyPhase == sessionPickerBodyFailed,
				"release picker did not surface invalid direction: failure=%+v present=%v phase=%q",
				failure, ok, model.main.bodyPhase)
		})
	}
}

func TestSessionPickerLifecycleGeometryAndResults(t *testing.T) {
	lifecycle := newTestSessionPickerLifecycle(t, &recordingSessionPageLoader{})
	requireSessionPicker(t, lifecycle.Init() != nil && lifecycle.View() == "",
		"unknown-geometry picker did not stay blank while starting effects")
	lifecycle.Update(tea.KeyMsg{Type: tea.KeyEsc})
	requireSessionPicker(t, lifecycle.Result() == nil, "Esc result = %+v, want no-op", lifecycle.Result())
	lifecycle.Update(tea.WindowSizeMsg{Width: 39, Height: 9})
	requireSessionPicker(t, lifecycle.View() == "", "sub-minimum picker rendered output")
	lifecycle.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	requireSessionPickerResult(t, lifecycle.Result(), sessionPickerCreateResult{})
	lifecycle.Update(tea.WindowSizeMsg{Width: 40, Height: 10})
	requireSessionPicker(t, lifecycle.View() != "", "exact 40x10 geometry remained blank")

	open := newTestSessionPickerLifecycle(t, &recordingSessionPageLoader{responses: func(request sessionPageRequest) sessionPageLoadResult {
		return sessionPageLoadResult{response: pickerPageResponse(t, request, "20000000-0000-4000-8000-000000000006")}
	}})
	runSessionPickerTestCommands(open.Init(), open)
	updateSessionPickerLifecycle(t, open, tea.KeyMsg{Type: tea.KeyDown}, tea.KeyMsg{Type: tea.KeyEnter})
	requireSessionPickerResult(t, open.Result(), newSessionPickerOpenResult(mustPickerValue(t, "20000000-0000-4000-8000-000000000006", runtimeids.ParseSessionID)))
	cancel := newTestSessionPickerLifecycle(t, &recordingSessionPageLoader{})
	updateSessionPickerLifecycle(t, cancel, tea.KeyMsg{Type: tea.KeyCtrlC})
	requireSessionPickerResult(t, cancel.Result(), sessionPickerCancelResult{})
	for _, result := range []sessionPickerResult{newSessionPickerCreateResult(), newSessionPickerCancelResult(), newSessionPickerOpenResult(mustPickerValue(t, "20000000-0000-4000-8000-000000000011", runtimeids.ParseSessionID))} {
		requireSessionPicker(t, validateSessionPickerLifecycleResult(result) == nil, "validate %T failed", result)
	}
	for _, result := range []sessionPickerResult{nil} {
		requireSessionPicker(t, validateSessionPickerLifecycleResult(result) != nil, "validate %T unexpectedly succeeded", result)
	}
}

func TestSessionPickerLifecycleCloseCancelsOutstandingPageRequests(t *testing.T) {
	sessionID := mustPickerValue(t, "20000000-0000-4000-8000-000000000007", runtimeids.ParseSessionID)
	for _, test := range []struct {
		name string
		key  *tea.KeyMsg
		want sessionPickerResult
	}{
		{"create", &tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}}, sessionPickerCreateResult{}},
		{"open", &tea.KeyMsg{Type: tea.KeyEnter}, newSessionPickerOpenResult(sessionID)},
		{"cancel", &tea.KeyMsg{Type: tea.KeyCtrlC}, sessionPickerCancelResult{}},
		{"direct-close", nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan sessionPageLoadCall, 3)
			loader := &recordingSessionPageLoader{started: started}
			lifecycle := newTestSessionPickerLifecycle(t, loader)
			initialMessages := startSessionPickerCommands(lifecycle.Init())
			initial := make(map[sessioncontract.SessionCategory]sessionPageLoadCall, 2)
			for range 2 {
				call := waitSessionPickerValue(t, started)
				initial[call.request.Category] = call
			}
			response := pickerPageResponse(t, initial[sessioncontract.SessionCategoryMain].request, sessionID.String())
			response.NextOffset = ptr(sessionPickerPageSize)
			initial[sessioncontract.SessionCategoryMain].complete <- sessionPageLoadResult{response: response}
			lifecycle.Update(waitSessionPickerPageLoaded(t, initialMessages, sessioncontract.SessionCategoryMain))
			lifecycle.Update(tea.KeyMsg{Type: tea.KeyDown})
			_, directional := lifecycle.Update(tea.KeyMsg{Type: tea.KeyDown})
			directionalMessages := startSessionPickerCommands(directional)
			directionalCall := waitSessionPickerValue(t, started)
			requireSessionPicker(t, sessionPickerRequestOffset(t, directionalCall.request) == sessionPickerPageSize,
				"directional offset = %d, want %d", sessionPickerRequestOffset(t, directionalCall.request), sessionPickerPageSize)
			if test.key != nil {
				lifecycle.Update(*test.key)
			}
			requireSessionPickerResult(t, lifecycle.Result(), test.want)
			lifecycle.Close()
			for _, pending := range []struct {
				call   sessionPageLoadCall
				loaded sessionPickerPageLoadedMsg
			}{
				{initial[sessioncontract.SessionCategorySubagent], waitSessionPickerPageLoaded(t, initialMessages, sessioncontract.SessionCategorySubagent)},
				{directionalCall, waitSessionPickerPageLoaded(t, directionalMessages, sessioncontract.SessionCategoryMain)},
			} {
				waitSessionPickerValue(t, pending.call.context.Done())
				requireSessionPicker(t, errors.Is(pending.call.context.Err(), context.Canceled) && errors.Is(pending.loaded.err, context.Canceled),
					"canceled page context/message = %v/%v", pending.call.context.Err(), pending.loaded.err)
			}
		})
	}
}

func pickerPageResponse(t *testing.T, request sessionPageRequest, ids ...string) sessionPageResponse {
	response := sessionPageResponse{ProjectID: request.ProjectID, Category: request.Category}
	for index, raw := range ids {
		response.Sessions = append(response.Sessions, clientui.SessionSummary{
			SessionID: mustPickerValue(t, raw, runtimeids.ParseSessionID),
			UpdatedAt: time.Unix(int64(len(ids)-index), 0).UTC(),
		})
	}
	return response
}

func sessionPickerRequestOffset(t *testing.T, request sessionPageRequest) int {
	t.Helper()
	if request.Offset == nil {
		t.Fatal("Session page request omitted offset")
	}
	return *request.Offset
}

func sessionPickerRequestLimit(t *testing.T, request sessionPageRequest) int {
	t.Helper()
	if request.Limit == nil {
		t.Fatal("Session page request omitted limit")
	}
	return *request.Limit
}

func mustPickerValue[T any](t *testing.T, raw string, parse func(string) (T, error)) T {
	value, err := parse(raw)
	if err != nil {
		t.Fatalf("parse picker value %q: %v", raw, err)
	}
	return value
}

func runSessionPickerCommands(t *testing.T, model *sessionPickerModel, command tea.Cmd) {
	runSessionPickerTestCommands(command, model)
}

func pickerUpdateCommand(t *testing.T, model *sessionPickerModel, message tea.Msg) tea.Cmd {
	_, command := model.Update(message)
	return command
}

func newTestSessionPickerLifecycle(t *testing.T, loader sessionPageLoader) *sessionPickerLifecycle {
	lifecycle := newSessionPickerLifecycle(sessionPickerLifecycleOptions{Loader: loader, Theme: "dark"})
	t.Cleanup(func() {
		if err := lifecycle.Close(); err != nil {
			t.Error(err)
		}
	})
	return lifecycle
}

func updateSessionPickerLifecycle(t *testing.T, lifecycle *sessionPickerLifecycle, messages ...tea.Msg) {
	for _, message := range messages {
		_, command := lifecycle.Update(message)
		runSessionPickerTestCommands(command, lifecycle)
	}
}

func requireSessionPickerResult(t *testing.T, got, want sessionPickerResult) {
	requireSessionPicker(t, got == want, "session picker result = %+v, want %+v", got, want)
}

func requireSessionPicker(t *testing.T, condition bool, format string, args ...any) {
	if !condition {
		t.Fatalf(format, args...)
	}
}

func runSessionPickerTestCommands(command tea.Cmd, updater tea.Model) {
	if command == nil {
		return
	}
	switch message := command().(type) {
	case tea.BatchMsg:
		for _, child := range message {
			runSessionPickerTestCommands(child, updater)
		}
	default:
		_, next := updater.Update(message)
		runSessionPickerTestCommands(next, updater)
	}
}

func startSessionPickerCommands(command tea.Cmd) <-chan tea.Msg {
	messages := make(chan tea.Msg, 16)
	var start func(tea.Cmd)
	start = func(command tea.Cmd) {
		go func() {
			switch message := command().(type) {
			case tea.BatchMsg:
				for _, child := range message {
					start(child)
				}
			default:
				messages <- message
			}
		}()
	}
	start(command)
	return messages
}

func waitSessionPickerValue[T any](t *testing.T, values <-chan T) T {
	select {
	case value := <-values:
		return value
	case <-time.After(time.Second):
		t.Fatal("session picker operation timed out")
		return *new(T)
	}
}

func waitSessionPickerPageLoaded(t *testing.T, messages <-chan tea.Msg, category sessioncontract.SessionCategory) sessionPickerPageLoadedMsg {
	for {
		if loaded, ok := waitSessionPickerValue(t, messages).(sessionPickerPageLoadedMsg); ok && loaded.request.intent.Category == category {
			return loaded
		}
	}
}
