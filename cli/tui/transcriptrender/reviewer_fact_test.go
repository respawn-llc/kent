package transcriptrender

import (
	"reflect"
	"strings"
	"testing"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"

	"github.com/charmbracelet/lipgloss"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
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

func mustReviewerStepID(t *testing.T) runtimeids.StepID {
	t.Helper()
	stepID, err := runtimeids.ParseStepID(uuid.NewString())
	if err != nil {
		t.Fatalf("parse step id: %v", err)
	}
	return stepID
}
