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

func TestTypedReviewerErrorRendersExpandedDiagnostic(t *testing.T) {
	row := &transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_ReviewerError{ReviewerError: &transcriptpb.ReviewerErrorRow{
			Id:     runtimeids.NewReviewerErrorID().String(),
			StepId: mustReviewerStepID(t).String(),
			Detail: "raw failure detail",
		}},
	}
	rendered := RenderCommittedRow(row, 80, "dark", ModeOngoing)
	if len(rendered.Lines) == 0 || rendered.Group != GroupReviewerError {
		t.Fatalf("typed Reviewer error presentation = %+v", rendered)
	}
	var renderedDetail string
	for _, span := range rendered.Lines[0].Spans {
		renderedDetail += span.Text
	}
	if strings.TrimSpace(renderedDetail) != strings.TrimSpace(row.GetReviewerError().Detail) {
		t.Fatalf("Reviewer error detail was not preserved: got %q", renderedDetail)
	}
}

func TestOpenCodeReviewerErrorRendersProviderRefusalFacts(t *testing.T) {
	window := authpb.OpenCodeGoQuotaWindow_OPEN_CODE_GO_QUOTA_WINDOW_FIVE_HOURS
	reason := &transcriptpb.ProviderRefusalFacts{
		ConnectionId: "team", Reason: transcriptpb.ProviderRefusalReason_PROVIDER_REFUSAL_REASON_OPENCODE_GO_QUOTA_EXHAUSTED,
		Window: &window, RetryAfter: durationpb.New(120 * time.Second),
	}
	row := openCodeReviewerRefusalRow(t, reason)
	original := RenderCommittedRow(row, 100, "dark", ModeOngoing)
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
		got := RenderCommittedRow(variant, 100, "dark", ModeOngoing)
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
				rendered := RenderCommittedRow(row, 160, "dark", ModeOngoing)
				lines := renderedNoticeTextLines(rendered)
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
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING,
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
