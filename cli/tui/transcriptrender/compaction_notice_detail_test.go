package transcriptrender

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
)

func TestPreservedUserMessageHasDescriptiveSummaryAndKeepsSavedText(t *testing.T) {
	messageType := transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_PRESERVED_USER_MESSAGE
	saved := []string{"Last user message before handoff", "", "carry **this** forward"}
	row := &transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_Notice{Notice: &transcriptpb.NoticeRow{
			Reason:      transcriptpb.NoticeReason_NOTICE_REASON_RUNTIME_DIAGNOSTIC,
			Severity:    transcriptpb.NoticeSeverity_NOTICE_SEVERITY_INFO,
			MessageType: &messageType,
			Diagnostic:  &transcriptpb.Diagnostic{Code: "manual_compaction_carryover", Detail: strings.Join(saved, "\n")},
		}},
	}
	detail := RenderDetailPresentation(row, 80, "dark")
	if !detail.Expandable || len(detail.Collapsed) != 1 || strings.Contains(detail.Collapsed[0].Plain(), saved[0]) {
		t.Fatalf("expected a descriptive summary and expandable saved text: %q", PlainLines(detail.Collapsed))
	}
	content := PlainLines(detail.Expanded)
	if len(content) != len(saved) {
		t.Fatalf("expanded content = %q, want %d lines", content, len(saved))
	}
	for i, line := range saved {
		if !strings.HasSuffix(content[i], line) {
			t.Fatalf("expanded line %d = %q, want saved line %q", i+1, content[i], line)
		}
	}
}

func TestPreservedInstructionsRenderInOriginalOrder(t *testing.T) {
	for _, instructions := range [][]string{nil, {"Use the approved fixture.\n\n---\n\nCheck its output."}, {"Use the approved fixture.", "Keep **this text** literal.\nCheck the final output."}} {
		row := &transcriptpb.CommittedRow{
			Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED,
			Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
			Row: &transcriptpb.CommittedRow_Notice{Notice: &transcriptpb.NoticeRow{
				Reason:                transcriptpb.NoticeReason_NOTICE_REASON_PRESERVED_INSTRUCTIONS,
				Severity:              transcriptpb.NoticeSeverity_NOTICE_SEVERITY_INFO,
				PreservedInstructions: instructions,
			}},
		}
		detail := RenderDetailPresentation(row, 80, "dark")
		ongoing := RenderCommittedRow(row, 80, "dark", ModeOngoing)
		if len(instructions) == 0 {
			if detail.Expandable || len(detail.Collapsed)+len(detail.Expanded)+len(ongoing.Lines) != 0 {
				t.Fatalf("empty preserved instructions rendered: %+v, %+v", detail, ongoing)
			}
			continue
		}
		if !detail.Expandable || len(detail.Collapsed) != 1 || !detailLinesEqual(detail.Collapsed, ongoing.Lines) {
			t.Fatalf("expected the same summary in detail and ongoing, expandable in detail: %+v, %+v", detail, ongoing)
		}
		summary := detail.Collapsed[0].Plain()
		if !slices.Contains(strings.Fields(summary), strconv.Itoa(len(instructions))) {
			t.Fatalf("summary %q does not show the instruction count %d", summary, len(instructions))
		}
		content := PlainLines(detail.Expanded)
		wantLines := strings.Split(strings.Join(instructions, "\n\n"), "\n")
		if len(content) != len(wantLines) {
			t.Fatalf("rendered %d lines, want %d: %q", len(content), len(wantLines), content)
		}
		for i, want := range wantLines {
			if !strings.HasSuffix(content[i], want) {
				t.Fatalf("rendered line %d = %q, want it to end with %q", i+1, content[i], want)
			}
		}
		t.Logf("Collapsed: %s\nExpanded:\n%s", detail.Collapsed[0].Plain(), strings.Join(content, "\n"))
	}
}

func TestExpandedCompactionNoticesUseNormalTextRole(t *testing.T) {
	for _, test := range []struct {
		name        string
		messageType transcriptpb.NoticeMessageType
		compactRole StyleRole
	}{
		{
			name:        "summary",
			messageType: transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SUMMARY,
			compactRole: StyleRoleNoticeSecondary,
		},
		{
			name:        "reminder",
			messageType: transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SOON_REMINDER,
			compactRole: StyleRoleWarning,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			notice := &transcriptpb.NoticeRow{MessageType: &test.messageType}
			if test.messageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SUMMARY {
				detail := "provider compaction detail"
				notice.Reason = transcriptpb.NoticeReason_NOTICE_REASON_COMPACTION
				notice.Severity = transcriptpb.NoticeSeverity_NOTICE_SEVERITY_INFO
				notice.Compaction = &transcriptpb.CompactionNotice{Detail: &detail}
			}
			row := &transcriptpb.CommittedRow{
				Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL,
				Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
				Row:        &transcriptpb.CommittedRow_Notice{Notice: notice},
			}

			if got, _ := noticeRoleAndText(row.GetNotice(), row.Visibility, ModeDetailCollapsed); got != test.compactRole {
				t.Fatalf("compact role = %v, want %v", got, test.compactRole)
			}
			if got, _ := noticeRoleAndText(row.GetNotice(), row.Visibility, ModeDetailExpanded); got != StyleRoleNotice {
				t.Fatalf("expanded role = %v, want normal notice role %v", got, StyleRoleNotice)
			}
		})
	}
}

func TestCompactionNoticeWithoutDetailIsNotExpandable(t *testing.T) {
	messageType := transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_SUMMARY
	row := &transcriptpb.CommittedRow{
		Visibility: transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING,
		Integrity:  transcriptpb.RowIntegrity_ROW_INTEGRITY_VALID,
		Row: &transcriptpb.CommittedRow_Notice{Notice: &transcriptpb.NoticeRow{
			Reason:      transcriptpb.NoticeReason_NOTICE_REASON_COMPACTION,
			Severity:    transcriptpb.NoticeSeverity_NOTICE_SEVERITY_INFO,
			MessageType: &messageType,
			Compaction:  &transcriptpb.CompactionNotice{},
		}},
	}

	presentation := RenderDetailPresentation(row, 80, "dark")
	if presentation.Expandable {
		t.Fatal("compaction notice is expandable without additional detail")
	}
}
