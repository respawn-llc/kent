package client

import (
	"context"
	"fmt"

	"core/shared/protoapi"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"

	"google.golang.org/protobuf/proto"
)

// WorkflowLabelError retains the generated detail selected by the operation.
type WorkflowLabelError struct {
	Detail proto.Message
	reason string
}

func workflowLabelRequestValidation(projectID string) func(error) error {
	return func(err error) error {
		if detail := protoapi.WorkflowProjectLabelValidationDetail(projectID, err); detail != nil {
			if _, invalidName := detail.(*pb.LabelInvalidNameDetails); invalidName {
				return workflowLabelError("invalid_name", detail)
			}
			return workflowLabelError("invalid_mutation", detail)
		}
		return err
	}
}

func (e *WorkflowLabelError) Error() string {
	reason := e.reason
	if detail, ok := e.Detail.(*taskpb.LabelErrorDetails); ok {
		var err error
		reason, err = protoapi.TaskLabelErrorReason.Decode(detail.Reason)
		if err != nil {
			return fmt.Sprintf("unsupported Workflow label error reason %v", detail.Reason)
		}
	}
	return "workflow label error: " + reason
}

func workflowLabelError(code string, detail proto.Message) error {
	if _, invalid := detail.(*pb.RequestValidationDetails); invalid {
		return generatedOperationFailure(code)
	}
	return &WorkflowLabelError{Detail: detail, reason: code}
}

func (c *Remote) GetWorkflowTaskLabels(ctx context.Context, req *taskpb.LabelsGetRequest) (*taskpb.LabelsGetSuccess, error) {
	method := taskpb.File_kent_api_workflow_task_read_proto.Services().ByName("TaskLabelReadService").Methods().ByName("Get")
	response, err := callDetailedBinary(c, ctx, method, req, &taskpb.LabelsGetResult{}, workflowLabelError)
	if err != nil {
		return nil, err
	}
	if response.Assignment.TaskId != req.TaskId {
		return nil, fmt.Errorf("label assignment Task %q does not match request %q", response.Assignment.TaskId, req.TaskId)
	}
	return response, nil
}

func (c *Remote) UpdateWorkflowTaskLabels(ctx context.Context, req *taskpb.LabelsUpdateRequest) (*taskpb.LabelsUpdateSuccess, error) {
	method := taskpb.File_kent_api_workflow_task_lifecycle_proto.Services().ByName("TaskLabelService").Methods().ByName("Update")
	response, err := callDetailedBinary(c, ctx, method, req, &taskpb.LabelsUpdateResult{},
		workflowLabelError, func(err error) error {
			if detail := protoapi.WorkflowTaskLabelValidationDetail(req.GetTaskId(), err); detail != nil {
				return workflowLabelError("label", detail)
			}
			return err
		})
	if err != nil {
		return nil, err
	}
	if response.Assignment.TaskId != req.TaskId {
		return nil, fmt.Errorf("label assignment Task %q does not match request %q", response.Assignment.TaskId, req.TaskId)
	}
	return response, nil
}

func (c *Remote) CreateWorkflowProjectLabel(ctx context.Context, req *pb.ProjectLabelCreateRequest) (*pb.ProjectLabelCreateSuccess, error) {
	return callDetailedBinary(c, ctx, workflowMethod("ProjectLabelService", "Create"), req, &pb.ProjectLabelCreateResult{},
		workflowLabelError, workflowLabelRequestValidation(req.GetProjectId()))
}

func (c *Remote) ListWorkflowProjectLabels(ctx context.Context, req *pb.ProjectLabelCatalogRequest) (*pb.ProjectLabelCatalogSuccess, error) {
	response, err := callDetailedBinary(c, ctx, workflowMethod("ProjectLabelService", "List"), req, &pb.ProjectLabelCatalogResult{},
		workflowLabelError)
	if err != nil {
		return nil, err
	}
	if response.Catalog.ProjectId != req.ProjectId {
		return nil, fmt.Errorf("label catalog Project %q does not match request %q", response.Catalog.ProjectId, req.ProjectId)
	}
	return response, nil
}

func (c *Remote) RenameWorkflowProjectLabel(ctx context.Context, req *pb.ProjectLabelRenameRequest) (*pb.ProjectLabelRenameSuccess, error) {
	response, err := callDetailedBinary(c, ctx, workflowMethod("ProjectLabelService", "Rename"), req, &pb.ProjectLabelRenameResult{},
		workflowLabelError, workflowLabelRequestValidation(req.GetProjectId()))
	if err != nil {
		return nil, err
	}
	if response.Label.Id != req.LabelId {
		return nil, fmt.Errorf("renamed label %q does not match request %q", response.Label.Id, req.LabelId)
	}
	return response, nil
}

func (c *Remote) DeleteWorkflowProjectLabel(ctx context.Context, req *pb.ProjectLabelDeleteRequest) (*pb.ProjectLabelDeleteSuccess, error) {
	response, err := callDetailedBinary(c, ctx, workflowMethod("ProjectLabelService", "Delete"), req, &pb.ProjectLabelDeleteResult{},
		workflowLabelError, workflowLabelRequestValidation(req.GetProjectId()))
	if err != nil {
		return nil, err
	}
	if response.LabelId != req.LabelId {
		return nil, fmt.Errorf("deleted label %q does not match request %q", response.LabelId, req.LabelId)
	}
	return response, nil
}

func (c *Remote) ReorderWorkflowProjectLabels(ctx context.Context, req *pb.ProjectLabelReorderRequest) (*pb.ProjectLabelReorderSuccess, error) {
	return callDetailedBinary(c, ctx, workflowMethod("ProjectLabelService", "Reorder"), req, &pb.ProjectLabelReorderResult{},
		workflowLabelError, workflowLabelRequestValidation(req.GetProjectId()))
}
