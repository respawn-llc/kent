package app

import (
	"errors"
	"testing"

	"core/shared/sessioncontract"

	"github.com/charmbracelet/lipgloss"
	ansi "github.com/charmbracelet/x/ansi"
)

type sessionPickerFailureProjection struct {
	status *startupPickerStatusModel
}

type sessionPickerStatusFailure struct {
	Tab        sessioncontract.SessionCategory
	Operation  sessionPickerOperationKind
	Kind       sessionPickerFailureKind
	Diagnostic error
}

func newSessionPickerFailureProjection() *sessionPickerFailureProjection {
	return &sessionPickerFailureProjection{status: newStartupPickerStatusModel()}
}

func (p *sessionPickerFailureProjection) Record(failure sessionPickerStatusFailure) {
	p.status.Record(startupPickerStatusFailure{
		Operation: startupPickerSessionOperation{tab: failure.Tab, kind: failure.Operation},
		Kind:      failure.Kind, Diagnostic: failure.Diagnostic,
	})
}

func sessionFailureOperation(failure *startupPickerStatusFailure) *sessionPickerOperationKind {
	if failure == nil {
		return nil
	}
	operation, ok := failure.Operation.(startupPickerSessionOperation)
	if !ok {
		return nil
	}
	kind := operation.kind
	return &kind
}

func (p *sessionPickerFailureProjection) Clear(tab sessioncontract.SessionCategory, operation sessionPickerOperationKind) {
	p.status.Clear(startupPickerSessionOperation{tab: tab, kind: operation})
}

func (p *sessionPickerFailureProjection) Status(activeTab sessioncontract.SessionCategory) *startupPickerStatusFailure {
	p.status.activeTab = &activeTab
	return projectStartupPickerStatus(p.status).Failure
}

func TestSessionPickerFailureProjectionKeepsOverlappingSourcesKeyed(t *testing.T) {
	t.Parallel()

	failures := newSessionPickerFailureProjection()
	failures.Record(sessionPickerStatusFailure{
		Tab:        sessioncontract.SessionCategoryMain,
		Operation:  sessionPickerOperationBodyPage,
		Kind:       sessionPickerFailurePageRequest,
		Diagnostic: errors.New("body failed"),
	})
	failures.Record(sessionPickerStatusFailure{
		Tab:        sessioncontract.SessionCategoryMain,
		Operation:  sessionPickerOperationDirectionalPage,
		Kind:       sessionPickerFailurePageRequest,
		Diagnostic: errors.New("directional failed"),
	})
	got := failures.Status(sessioncontract.SessionCategoryMain)
	if kind := sessionFailureOperation(got); kind == nil || *kind != sessionPickerOperationDirectionalPage {
		t.Fatalf("newest failure = %+v, want directional page", got)
	}
	failures.Clear(sessioncontract.SessionCategoryMain, sessionPickerOperationDirectionalPage)
	got = failures.Status(sessioncontract.SessionCategoryMain)
	if kind := sessionFailureOperation(got); kind == nil || *kind != sessionPickerOperationBodyPage {
		t.Fatalf("after directional recovery = %+v, want body page", got)
	}
	failures.Clear(sessioncontract.SessionCategoryMain, sessionPickerOperationBodyPage)
	if got := failures.Status(sessioncontract.SessionCategoryMain); got != nil {
		t.Fatalf("cleared failure projection = %+v, want empty", got)
	}
}

func TestSessionPickerFailureProjectionPrefersActiveTabThenInactiveRecency(t *testing.T) {
	t.Parallel()

	failures := newSessionPickerFailureProjection()
	failures.Record(sessionPickerStatusFailure{
		Tab:        sessioncontract.SessionCategoryMain,
		Operation:  sessionPickerOperationBodyPage,
		Kind:       sessionPickerFailurePageRequest,
		Diagnostic: errors.New("main"),
	})
	failures.Record(sessionPickerStatusFailure{
		Tab:        sessioncontract.SessionCategorySubagent,
		Operation:  sessionPickerOperationDirectionalPage,
		Kind:       sessionPickerFailurePageRequest,
		Diagnostic: errors.New("subagent"),
	})

	got := failures.Status(sessioncontract.SessionCategoryMain)
	if kind := sessionFailureOperation(got); kind == nil || *kind != sessionPickerOperationBodyPage {
		t.Fatalf("active tab failure = %+v, want body page", got)
	}
	got = failures.Status(sessioncontract.SessionCategorySubagent)
	if kind := sessionFailureOperation(got); kind == nil || *kind != sessionPickerOperationDirectionalPage {
		t.Fatalf("switched tab failure = %+v, want directional page", got)
	}
}

func TestSessionPickerFailureRenderProjectionExcludesDiagnostics(t *testing.T) {
	t.Parallel()

	for _, kind := range []sessionPickerFailureKind{
		sessionPickerFailurePageRequest,
		sessionPickerFailurePageContract,
	} {
		t.Run(string(kind), func(t *testing.T) {
			diagnostic := errors.New("opaque internal diagnostic /tmp/private read tcp 127.0.0.1:1")
			status := newStartupPickerStatusModel()
			status.Record(startupPickerStatusFailure{
				Operation:  startupPickerSessionOperation{tab: sessioncontract.SessionCategoryMain, kind: sessionPickerOperationBodyPage},
				Kind:       kind,
				Diagnostic: diagnostic,
			})

			projection := projectStartupPickerStatus(status)
			if projection.Failure == nil || !errors.Is(projection.Failure.Diagnostic, diagnostic) {
				t.Fatal("status projection discarded the typed diagnostic cause")
			}
			renderProjection := projectStartupPickerStatusRender(projection)
			if renderProjection == nil || renderProjection.Kind != startupPickerStatusRenderFailure || !renderProjection.IsError {
				t.Fatalf("render projection = %+v, want typed failure", renderProjection)
			}
		})
	}
}

func TestSessionPickerResponsiveTabsStackFullLabelsOnlyAtSupportedNarrowWidth(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		width   int
		stacked bool
	}{
		{name: "wide", width: 120, stacked: false},
		{name: "supported narrow", width: 40, stacked: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			projection := projectSessionPickerTabs(sessionPickerTabsProjectionInput{
				Width:     test.width,
				ActiveTab: sessioncontract.SessionCategoryMain,
				Geometry:  terminalGeometryKnown(test.width, 10),
				Theme:     "dark",
			})
			wantRows := 1
			if test.stacked {
				wantRows = 2
			}
			if len(projection.Rows) != wantRows {
				t.Fatalf("tab rows = %d, want %d", len(projection.Rows), wantRows)
			}
			for _, row := range projection.Rows {
				if width := lipgloss.Width(ansi.Strip(row)); width > test.width {
					t.Fatalf("tab row width = %d, want <= %d", width, test.width)
				}
			}
		})
	}
}
