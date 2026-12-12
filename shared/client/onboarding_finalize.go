package client

import (
	"context"

	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	"core/shared/serverapi"
)

func (c *Remote) Finalize(ctx context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	return callGeneratedBinary(c, ctx,
		bootstrapMethod(onboardingpb.File_kent_api_onboarding_onboarding_proto, "OnboardingService", "Finalize"),
		req,
		&onboardingpb.FinalizeResult{},
		onboardingFinalizeFailure)
}

func onboardingFinalizeFailure(failure *onboardingpb.FinalizeError) error {
	return &serverapi.OnboardingFinalizeError{Failure: failure}
}
