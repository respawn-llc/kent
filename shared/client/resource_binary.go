package client

import (
	"context"

	"core/shared/apicontract"
	resourcepb "core/shared/protoapi/gen/kent/api/resource"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/emptypb"
)

var _ apicontract.ResourceService = (*Remote)(nil)

func (c *Remote) ClaimResource(ctx context.Context, request *resourcepb.ClaimRequest) (*resourcepb.ClaimSuccess, error) {
	return callGeneratedBinary(c, ctx,
		bootstrapMethod(resourcepb.File_kent_api_resource_resource_proto, "ResourceService", "ClaimResource"),
		request, &resourcepb.ClaimResult{}, resourceGeneratedError)
}

func (c *Remote) ReleaseResource(ctx context.Context, request *resourcepb.ReleaseRequest) (*resourcepb.ReleaseSuccess, error) {
	return callGeneratedBinary(c, ctx,
		bootstrapMethod(resourcepb.File_kent_api_resource_resource_proto, "ResourceService", "ReleaseResource"),
		request, &resourcepb.ReleaseResult{}, resourceGeneratedError)
}

func (c *Remote) CancelResourceClaim(ctx context.Context, request *resourcepb.CancelRequest) (*resourcepb.CancelSuccess, error) {
	return callGeneratedBinary(c, ctx,
		bootstrapMethod(resourcepb.File_kent_api_resource_resource_proto, "ResourceService", "CancelResourceClaim"),
		request, &resourcepb.CancelResult{}, resourceGeneratedError)
}

func (c *Remote) ListResources(ctx context.Context, request *emptypb.Empty) (*resourcepb.ListSuccess, error) {
	return callGeneratedBinary(c, ctx,
		bootstrapMethod(resourcepb.File_kent_api_resource_resource_proto, "ResourceService", "ListResources"),
		request, &resourcepb.ListResult{}, resourceGeneratedError)
}

func (c *Remote) InspectResource(ctx context.Context, request *resourcepb.InspectRequest) (*resourcepb.InspectSuccess, error) {
	return callGeneratedBinary(c, ctx,
		bootstrapMethod(resourcepb.File_kent_api_resource_resource_proto, "ResourceService", "InspectResource"),
		request, &resourcepb.InspectResult{}, resourceGeneratedError)
}

func resourceGeneratedError(failure *resourcepb.ResourceError) error {
	if details := failure.GetResourceFailure(); details != nil {
		return &serverapi.ResourceError{Details: details}
	}
	return operationCodeError(failure)
}
