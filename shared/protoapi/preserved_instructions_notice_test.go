package protoapi

import (
	"testing"

	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"

	"google.golang.org/protobuf/proto"
)

func TestPreservedInstructionsNoticeValidation(t *testing.T) {
	valid := &transcriptpb.NoticeRow{
		Reason:                transcriptpb.NoticeReason_NOTICE_REASON_PRESERVED_INSTRUCTIONS,
		Severity:              transcriptpb.NoticeSeverity_NOTICE_SEVERITY_INFO,
		PreservedInstructions: &transcriptpb.PreservedInstructions{Count: 2, Body: "  Keep tests green.\n  Keep these line breaks.\nKeep going."},
	}
	if err := Validate(valid); err != nil {
		t.Fatalf("validate preserved-instructions notice: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*transcriptpb.NoticeRow)
	}{
		{"missing reminder", func(row *transcriptpb.NoticeRow) { row.PreservedInstructions = nil }},
		{"blank body", func(row *transcriptpb.NoticeRow) { row.PreservedInstructions.Body = " \n " }},
		{"empty selection", func(row *transcriptpb.NoticeRow) { row.PreservedInstructions.Count = 0 }},
		{"legacy text", func(row *transcriptpb.NoticeRow) { row.LegacyText = proto.String("duplicate text") }},
		{"unrelated reason", func(row *transcriptpb.NoticeRow) {
			row.Reason = transcriptpb.NoticeReason_NOTICE_REASON_LEGACY_UNTYPED_NOTICE
			row.LegacyText = proto.String("notice")
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			row := proto.Clone(valid).(*transcriptpb.NoticeRow)
			test.mutate(row)
			if err := Validate(row); err == nil {
				t.Fatal("invalid notice accepted")
			}
		})
	}
}
