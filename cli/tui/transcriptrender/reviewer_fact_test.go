package transcriptrender

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	authpb "core/shared/protoapi/gen/kent/api/auth"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"

	"github.com/charmbracelet/lipgloss"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTypedReviewerFeedbackRendersCountCollapsedAndMarkdownExpanded(t *testing.T) {
	stepID, err := runtimeids.ParseStepID(uuid.NewString())
	if err != nil {
		t.Fatalf("parse step id: %v", err)
	}
	row := &transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_ReviewerFeedback{ReviewerFeedback: &transcriptpb.ReviewerFeedbackRow{
			Id:              runtimeids.NewReviewerFeedbackID().String(),
			StepId:          stepID.String(),
			Suggestions:     []string{"  **first**  ", "second\nline"},
			SuggestionCount: 2,
		}},
	}
	collapsed := RenderCommittedRow(row, 80, "dark", ModeOngoingCollapsed)
	expanded := RenderCommittedRow(row, 80, "dark", ModeDetailExpanded)
	if len(collapsed.Lines) == 0 || len(expanded.Lines) <= len(collapsed.Lines) {
		t.Fatalf("typed feedback presentation did not expand: collapsed=%+v expanded=%+v", collapsed, expanded)
	}
	if expanded.Group != GroupReviewerFeedback {
		t.Fatalf("typed feedback group = %q", expanded.Group)
	}
	if reflect.DeepEqual(collapsed.Lines, RenderCommittedRow(row, 80, "dark", ModeDetailExpanded).Lines) {
		t.Fatal("collapsed feedback unexpectedly rendered the full source")
	}
	countChanged := proto.Clone(row).(*transcriptpb.CommittedRow)
	countChanged.GetReviewerFeedback().SuggestionCount++
	if reflect.DeepEqual(collapsed.Lines, RenderCommittedRow(countChanged, 80, "dark", ModeOngoingCollapsed).Lines) {
		t.Fatal("collapsed feedback ignored the structured suggestion count")
	}
	sourceChanged := proto.Clone(row).(*transcriptpb.CommittedRow)
	sourceChanged.GetReviewerFeedback().Suggestions[0] = "different source"
	if reflect.DeepEqual(expanded.Lines, RenderCommittedRow(sourceChanged, 80, "dark", ModeDetailExpanded).Lines) {
		t.Fatal("expanded feedback ignored the persisted suggestion source")
	}
}

func TestTypedReviewerErrorRendersCompactLineAndKeepsCompleteDetailWhenExpanded(t *testing.T) {
	detail := strings.Repeat("quota ", 10) + "\nprovider response rejected"
	row := &transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_ReviewerError{ReviewerError: &transcriptpb.ReviewerErrorRow{
			Id:     runtimeids.NewReviewerErrorID().String(),
			StepId: mustReviewerStepID(t).String(),
			Detail: detail,
		}},
	}
	const width = 36
	ongoing := RenderCommittedRow(row, width, "dark", ModeOngoingCollapsed)
	collapsed := RenderCommittedRow(row, width, "dark", ModeDetailCollapsed)
	expanded := RenderCommittedRow(row, width, "dark", ModeDetailExpanded)
	if len(ongoing.Lines) != 1 || len(collapsed.Lines) != 1 ||
		lipgloss.Width(ongoing.Lines[0].Plain()) > width ||
		lipgloss.Width(collapsed.Lines[0].Plain()) > width {
		t.Fatalf("typed Reviewer error did not stay on one terminal-width line: ongoing=%+v detail=%+v", ongoing, collapsed)
	}
	const exactWidth = 48
	headerPrefix := "Supervisor failed: "
	exactFirstLine := strings.Repeat(
		"x",
		exactWidth-RolePrefixWidth(StyleRoleWarning)-lipgloss.Width(headerPrefix),
	)
	exactFitRow := proto.Clone(row).(*transcriptpb.CommittedRow)
	exactFitRow.GetReviewerError().Detail = exactFirstLine + "\nsecond detail line"
	for _, mode := range []Mode{ModeOngoingCollapsed, ModeDetailCollapsed} {
		exactFit := RenderCommittedRow(exactFitRow, exactWidth, "dark", mode)
		exactFitLine := exactFit.Lines[0].Plain()
		if lipgloss.Width(exactFitLine) != exactWidth || !strings.HasSuffix(exactFitLine, exactFirstLine) {
			t.Fatalf("typed Reviewer warning shortened its first line despite an exact fit in mode %d: got %q", mode, exactFitLine)
		}
	}
	blankFirstLine := proto.Clone(row).(*transcriptpb.CommittedRow)
	blankFirstLine.GetReviewerError().Detail = "\nprovider response rejected"
	blankSummary := RenderCommittedRow(blankFirstLine, width, "dark", ModeOngoingCollapsed)
	otherBlankFirstLine := proto.Clone(blankFirstLine).(*transcriptpb.CommittedRow)
	otherBlankFirstLine.GetReviewerError().Detail = "\nquota unavailable"
	otherBlankSummary := RenderCommittedRow(otherBlankFirstLine, width, "dark", ModeOngoingCollapsed)
	if !reflect.DeepEqual(PlainLines(blankSummary.Lines), PlainLines(otherBlankSummary.Lines)) {
		t.Fatal("collapsed Reviewer warning selected a later nonblank line")
	}
	if ongoing.Group != GroupReviewerError || expanded.Group != GroupReviewerError ||
		len(expanded.Lines) <= len(collapsed.Lines) ||
		!detailLinesEqual(collapsed.Lines, expanded.Lines[:len(collapsed.Lines)]) {
		t.Fatalf("typed Reviewer error presentation did not expose expanded detail: ongoing=%+v expanded=%+v", ongoing, expanded)
	}
	var renderedDetail strings.Builder
	for _, line := range expanded.Lines[len(collapsed.Lines):] {
		lineText := strings.Builder{}
		for _, span := range line.Spans {
			lineText.WriteString(span.Text)
		}
		renderedDetail.WriteString(strings.TrimLeft(lineText.String(), " "+DetailContinuationGuide+DetailContinuationClosingGuide))
	}
	if strings.ReplaceAll(renderedDetail.String(), "\n", "") != strings.ReplaceAll(detail, "\n", "") {
		t.Fatalf("expanded Reviewer error detail changed: got %q", renderedDetail.String())
	}
}

func TestOpenCodeReviewerErrorRendersProviderRefusalFacts(t *testing.T) {
	window := authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS
	reason := &transcriptpb.ProviderRefusalFacts{
		ConnectionId: "team", Reason: transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED,
		Window: &window, RetryAfter: durationpb.New(120 * time.Second),
	}
	row := openCodeReviewerRefusalRow(t, reason)
	original := RenderCommittedRow(row, 100, "dark", ModeDetailExpanded)
	if original.Group != GroupReviewerError || len(original.Lines) == 0 {
		t.Fatalf("Reviewer error presentation = %+v", original)
	}
	for _, change := range []func(*transcriptpb.ProviderRefusalFacts){
		func(f *transcriptpb.ProviderRefusalFacts) { f.ConnectionId = "other-team" },
		func(f *transcriptpb.ProviderRefusalFacts) {
			w := authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK
			f.Window = &w
		},
		func(f *transcriptpb.ProviderRefusalFacts) { f.RetryAfter = durationpb.New(7 * time.Minute) },
		func(f *transcriptpb.ProviderRefusalFacts) {
			f.Reason = transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_CREDIT_LIMIT_EXCEEDED
			f.Window, f.RetryAfter = nil, nil
		},
	} {
		variant := proto.Clone(row).(*transcriptpb.CommittedRow)
		change(variant.GetReviewerError().GetProviderRefusal())
		got := RenderCommittedRow(variant, 100, "dark", ModeDetailExpanded)
		if got.Group != GroupReviewerError || reflect.DeepEqual(original.Lines, got.Lines) {
			t.Errorf("Reviewer omitted structured refusal %v", variant.GetReviewerError().GetProviderRefusal())
		}
	}
}

func TestOpenCodeOrdinaryThrottlingWindowRendersInNoticeAndReviewer(t *testing.T) {
	for _, rowFor := range []struct {
		name string
		row  func(*testing.T, *transcriptpb.ProviderRefusalFacts) *transcriptpb.CommittedRow
	}{
		{"notice", func(_ *testing.T, facts *transcriptpb.ProviderRefusalFacts) *transcriptpb.CommittedRow {
			return errorNoticeRow(&transcriptpb.NoticeRow{
				Reason:          transcriptpb.NoticeReason_NOTICE_REASON_PROVIDER_REFUSAL,
				Severity:        transcriptpb.NoticeSeverity_NOTICE_SEVERITY_ERROR,
				ProviderRefusal: facts,
			})
		}},
		{"reviewer", openCodeReviewerRefusalRow},
	} {
		t.Run(rowFor.name, func(t *testing.T) {
			week := authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_WEEK
			month := authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_MONTH
			facts := &transcriptpb.ProviderRefusalFacts{
				ConnectionId: "team-go",
				Reason:       transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_RATE_LIMITED,
				Window:       &week,
				RetryAfter:   durationpb.New(2 * time.Second),
				ResetAt:      timestamppb.New(time.Date(2029, time.January, 8, 12, 0, 0, 0, time.UTC)),
			}
			changed := proto.Clone(facts).(*transcriptpb.ProviderRefusalFacts)
			changed.Window = &month
			weekly := renderedNoticeTextLines(RenderCommittedRow(rowFor.row(t, facts), 100, "dark", ModeOngoing))
			monthly := renderedNoticeTextLines(RenderCommittedRow(rowFor.row(t, changed), 100, "dark", ModeOngoing))
			if len(weekly) == 0 || len(monthly) == 0 || slices.Equal(weekly, monthly) {
				t.Error("changing only the ordinary 429 window did not change the rendered diagnosis")
			}
		})
	}
}

func TestOpenCodeReviewerRendersAllowedDetailWithRefusalInSameRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason transcriptpb.ProviderRefusalReason
		detail string
	}{
		{"gateway", transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_ACCESS_DENIED, "Fixture gateway denied access to the selected model."},
		{"incompatible", transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED, "Fixture replacement cannot use retained context."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := &transcriptpb.ProviderRefusalFacts{ConnectionId: "team-go", Reason: tc.reason}
			row := openCodeReviewerRefusalRow(t, reason)
			for _, detail := range []string{tc.detail, tc.detail + " See the fixture recovery instruction."} {
				row.GetReviewerError().Detail = detail
				rendered := RenderCommittedRow(row, 160, "dark", ModeDetailExpanded)
				lines := renderedNoticeTextLines(rendered)[1:]
				for i, line := range lines {
					lines[i] = strings.TrimLeft(line, " "+DetailContinuationGuide+DetailContinuationClosingGuide)
				}
				if rendered.Group != GroupReviewerError || !slices.Contains(lines, ProviderRefusalText(reason)) ||
					!slices.Contains(lines, detail) {
					t.Error("the Reviewer row must contain both the refusal and the supplied detail")
				}
			}
		})
	}
}

func openCodeReviewerRefusalRow(t *testing.T, facts *transcriptpb.ProviderRefusalFacts) *transcriptpb.CommittedRow {
	t.Helper()
	return &transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_ReviewerError{ReviewerError: &transcriptpb.ReviewerErrorRow{
			Id:     runtimeids.NewReviewerErrorID().String(),
			StepId: mustReviewerStepID(t).String(),
			Detail: "Reviewer generation failed",
			ProviderFailure: &transcriptpb.ReviewerErrorRow_ProviderRefusal{
				ProviderRefusal: facts,
			},
		}},
	}
}

func mustReviewerStepID(t *testing.T) runtimeids.StepID {
	t.Helper()
	stepID, err := runtimeids.ParseStepID(uuid.NewString())
	if err != nil {
		t.Fatalf("parse step id: %v", err)
	}
	return stepID
}
