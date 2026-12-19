package protoapi

import (
	"core/shared/llmerrors"
	authpb "core/shared/protoapi/gen/kent/api/auth"
)

func APIKeyEnvironmentToProto(environment *llmerrors.APIKeyEnvironment) *authpb.APIKeyEnvironment {
	if environment == nil {
		return nil
	}
	return &authpb.APIKeyEnvironment{EnvironmentVariable: environment.Variable, EnvFile: environment.EnvFile}
}
