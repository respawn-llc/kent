package protoapi_test

import (
	"errors"
	"testing"

	"buf.build/go/protovalidate"
	"core/shared/protoapi"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"google.golang.org/protobuf/proto"
)

func TestWorkflowApprovalIdentityBoundary(t *testing.T) {
	for _, test := range []struct {
		id       string
		accepted bool
	}{
		{id: "11111111-1111-4111-8111-111111111111", accepted: true},
		{id: ""},
		{id: "approval-1"},
		{id: " 11111111-1111-4111-8111-111111111111"},
		{id: "11111111-1111-4111-8111-111111111111\t"},
		{id: "11111111-1111-1111-8111-111111111111"},
	} {
		t.Run(test.id, func(t *testing.T) {
			encoded, err := protoapi.Marshal(&taskpb.ApproveRequest{
				Target: &taskpb.ApproveRequest_ApprovalId{ApprovalId: test.id},
			})
			if err != nil {
				t.Fatal(err)
			}
			err = protoapi.Decode(encoded, &taskpb.ApproveRequest{})
			if (err == nil) != test.accepted {
				t.Errorf("approval identity acceptance = %v, want %t", err, test.accepted)
			}
		})
	}
}

func TestWorkflowApprovalTaskTargetValidatesWorkflowSelectors(t *testing.T) {
	valid := &taskpb.ApproveRequest{
		Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{
			TaskId: "task-1", TransitionKey: proto.String("plan_review"), SourceNodeKey: proto.String("plan"),
		}},
	}
	if err := protoapi.Validate(valid); err != nil {
		t.Fatalf("valid approval selectors: %v", err)
	}

	for _, test := range []struct {
		field string
		build func() *taskpb.ApproveRequest
	}{
		{
			field: "transition_key",
			build: func() *taskpb.ApproveRequest {
				return &taskpb.ApproveRequest{
					Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{
						TaskId: "task-1", TransitionKey: proto.String("Plan Review"),
					}},
				}
			},
		},
		{
			field: "source_node_key",
			build: func() *taskpb.ApproveRequest {
				return &taskpb.ApproveRequest{
					Target: &taskpb.ApproveRequest_Task{Task: &taskpb.ApproveTaskTarget{
						TaskId: "task-1", SourceNodeKey: proto.String("Plan Review"),
					}},
				}
			},
		},
	} {
		t.Run(test.field, func(t *testing.T) {
			err := protoapi.Validate(test.build())
			var validation *protovalidate.ValidationError
			if err == nil || !errors.As(err, &validation) {
				t.Fatalf("approval selector validation = %v, want a Protobuf validation failure", err)
			}
			for _, violation := range validation.Violations {
				if violation.Proto.GetField() == nil {
					continue
				}
				for _, element := range violation.Proto.GetField().GetElements() {
					if element.GetFieldName() == test.field {
						return
					}
				}
			}
			t.Fatalf("validation did not identify selector field %q: %v", test.field, err)
		})
	}
}

func TestWorkflowApprovalResponsesValidateWorkflowKeys(t *testing.T) {
	invalidKey := proto.String("Plan Review")
	tests := []struct {
		name    string
		message proto.Message
		field   string
	}{
		{
			name: "target key",
			message: &taskpb.ApprovalSnapshot{
				SourceNodeDisplayName: "Plan",
				ChoiceAvailability:    taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_AVAILABLE,
				Targets: []*taskpb.ApprovalTarget{
					{DisplayName: "Implement", Key: invalidKey},
				},
			},
			field: "key",
		},
		{
			name: "source node key",
			message: &taskpb.ApprovalSnapshot{
				SourceNodeDisplayName: "Plan",
				SourceNodeKey:         invalidKey,
				ChoiceAvailability:    taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_AVAILABLE,
			},
			field: "source_node_key",
		},
		{
			name: "transition key",
			message: &taskpb.ApprovalSnapshot{
				SourceNodeDisplayName: "Plan",
				TransitionKey:         invalidKey,
				ChoiceAvailability:    taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_AVAILABLE,
			},
			field: "transition_key",
		},
		{
			name: "selection candidate transition key",
			message: &taskpb.ApprovalSelectionDetails{
				Reason: taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_AMBIGUOUS,
				Candidates: []*taskpb.ApprovalSelectionCandidate{
					{TransitionKey: invalidKey},
				},
			},
			field: "transition_key",
		},
		{
			name: "selection candidate source node key",
			message: &taskpb.ApprovalSelectionDetails{
				Reason: taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_AMBIGUOUS,
				Candidates: []*taskpb.ApprovalSelectionCandidate{
					{SourceNodeKey: invalidKey},
				},
			},
			field: "source_node_key",
		},
		{
			name: "selection transition key",
			message: &taskpb.ApprovalSelectionDetails{
				Reason:        taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_MATCH,
				TransitionKey: invalidKey,
			},
			field: "transition_key",
		},
		{
			name: "selection source node key",
			message: &taskpb.ApprovalSelectionDetails{
				Reason:        taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_MATCH,
				SourceNodeKey: invalidKey,
			},
			field: "source_node_key",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := protoapi.Validate(test.message)
			var validation *protovalidate.ValidationError
			if err == nil || !errors.As(err, &validation) {
				t.Fatalf("response validation = %v, want a Protobuf validation failure", err)
			}
			for _, violation := range validation.Violations {
				if violation.Proto.GetField() == nil {
					continue
				}
				for _, element := range violation.Proto.GetField().GetElements() {
					if element.GetFieldName() == test.field {
						return
					}
				}
			}
			t.Fatalf("validation did not identify Workflow-key field %q: %v", test.field, err)
		})
	}
}

func TestWorkflowApprovalResponsesAllowAbsentWorkflowKeys(t *testing.T) {
	for _, message := range []proto.Message{
		&taskpb.ApprovalSnapshot{
			SourceNodeDisplayName: "Plan",
			ChoiceAvailability:    taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_UNAVAILABLE,
		},
		&taskpb.ApprovalSelectionDetails{
			Reason: taskpb.ApprovalSelectionReason_APPROVAL_SELECTION_REASON_NO_LONGER_PENDING,
		},
	} {
		if err := protoapi.Validate(message); err != nil {
			t.Fatalf("valid Approval response with absent keys was rejected: %v", err)
		}
	}
}

func TestWorkflowApprovalResponsesAllowWorkflowKeysWithSurroundingWhitespace(t *testing.T) {
	message := &taskpb.ApprovalSnapshot{
		SourceNodeDisplayName: "Plan",
		SourceNodeKey:         proto.String(" plan "),
		TransitionKey:         proto.String(" review "),
		Targets: []*taskpb.ApprovalTarget{
			{DisplayName: "Done", Key: proto.String("done ")},
		},
		ChoiceAvailability: taskpb.ApprovalChoiceAvailability_APPROVAL_CHOICE_AVAILABILITY_AVAILABLE,
	}
	if err := protoapi.Validate(message); err != nil {
		t.Fatalf("valid Approval response with Workflow keys accepted by Workflow validation was rejected: %v", err)
	}
}
