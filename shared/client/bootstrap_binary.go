package client

import (
	"errors"
	"fmt"

	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/serverapi"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func bootstrapMethod(
	file protoreflect.FileDescriptor,
	serviceName protoreflect.Name,
	methodName protoreflect.Name,
) protoreflect.MethodDescriptor {
	service := file.Services().ByName(serviceName)
	if service == nil {
		panic(fmt.Sprintf("generated %s descriptor is required", serviceName))
	}
	method := service.Methods().ByName(methodName)
	if method == nil {
		panic(fmt.Sprintf("generated %s.%s descriptor is required", serviceName, methodName))
	}
	return method
}

func authGeneratedError[Failure interface {
	GetCode() string
	GetConnectionFailure() *authpb.ConnectionFailureDetails
}](failure Failure) error {
	if details := failure.GetConnectionFailure(); details != nil {
		return &serverapi.ConnectionFailure{Details: details}
	}
	return operationCodeError(failure)
}

func generatedOperationFailure(code string) error {
	if code == "" {
		return errors.New("server operation failed")
	}
	return fmt.Errorf("server operation failed with code %q", code)
}
