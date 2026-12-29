package protoapi_test

import (
	"testing"

	"core/shared/protoapi"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
)

func TestOperatorFeedbackRequiresKnownCategoryTextAndNoticeIdentity(t *testing.T) {
	const info = transcriptpb.OperatorFeedbackKind_OPERATOR_FEEDBACK_KIND_COMMAND_INFO
	for _, tc := range []struct {
		kind     transcriptpb.OperatorFeedbackKind
		text     string
		noticeID string
		valid    bool
	}{
		{info, "feedback", "notice", true},
		{0, "feedback", "notice", false},
		{999, "feedback", "notice", false},
		{info, " \t", "notice", false},
		{info, "feedback", " \t", false},
	} {
		req := &transcriptpb.ReportOperatorFeedbackRequest{
			SessionId: runtimeids.NewSessionID().String(), Kind: tc.kind, Text: tc.text, NoticeId: tc.noticeID,
		}
		if err := protoapi.Validate(req); (err == nil) != tc.valid {
			t.Errorf("validation of %v: %v", req, err)
		}
	}
}
