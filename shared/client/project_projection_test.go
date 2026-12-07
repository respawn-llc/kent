package client_test

import (
	"testing"

	"core/shared/client"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestSessionPageCategoryValidation(t *testing.T) {
	for _, tt := range []struct {
		wire     projectpb.SessionCategory
		category sessioncontract.SessionCategory
		valid    bool
	}{
		{projectpb.SessionCategory_SESSION_CATEGORY_MAIN, sessioncontract.SessionCategoryMain, true},
		{projectpb.SessionCategory_SESSION_CATEGORY_SUBAGENT, sessioncontract.SessionCategorySubagent, true},
		{projectpb.SessionCategory_SESSION_CATEGORY_UNSPECIFIED, "", false},
		{projectpb.SessionCategory(3), "", false},
	} {
		id := runtimeids.NewSessionID()
		wire := &projectpb.SessionPageSuccess{
			ProjectId: "project-1",
			Category:  tt.wire,
			Sessions: []*projectpb.SessionSummary{{
				SessionId: id.String(),
				UpdatedAt: timestamppb.Now(),
				Status:    projectpb.SessionStatus_SESSION_STATUS_IDLE,
			}},
		}
		if !tt.valid {
			if err := protoapi.Validate(wire); err == nil {
				t.Fatalf("category %v accepted at the contract boundary", tt.wire)
			}
			continue
		}
		if err := protoapi.Validate(wire); err != nil {
			t.Fatal(err)
		}
		summaries := client.SessionSummariesFromProto(wire.Sessions)
		if len(summaries) != 1 || summaries[0].SessionID != id || protoapi.SessionCategoryFromProto(wire.Category) != tt.category {
			t.Fatalf("page %v: got %v", tt.wire, summaries)
		}
	}
}

func TestSessionSummaryStatusValidation(t *testing.T) {
	for _, status := range []projectpb.SessionStatus{
		projectpb.SessionStatus_SESSION_STATUS_WORKING,
		projectpb.SessionStatus_SESSION_STATUS_COMPACTING,
		projectpb.SessionStatus_SESSION_STATUS_WAITING_FOR_QUESTION,
		projectpb.SessionStatus_SESSION_STATUS_WAITING_FOR_APPROVAL,
		projectpb.SessionStatus_SESSION_STATUS_ERROR,
		projectpb.SessionStatus_SESSION_STATUS_STOPPED,
		projectpb.SessionStatus_SESSION_STATUS_IDLE,
		projectpb.SessionStatus_SESSION_STATUS_UNSPECIFIED,
		projectpb.SessionStatus(999),
	} {
		t.Run(status.String(), func(t *testing.T) {
			wire := &projectpb.SessionSummary{
				SessionId: runtimeids.NewSessionID().String(),
				UpdatedAt: timestamppb.Now(),
				Status:    status,
			}
			err := protoapi.Validate(wire)
			invalid := status == projectpb.SessionStatus_SESSION_STATUS_UNSPECIFIED || status == projectpb.SessionStatus(999)
			if (err != nil) != invalid {
				t.Fatalf("validation of status %v: %v, want rejection=%v", status, err, invalid)
			}
		})
	}
}
