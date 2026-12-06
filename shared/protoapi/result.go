package protoapi

import (
	"fmt"

	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type OperationOutcome uint8

const (
	OperationSuccess OperationOutcome = iota + 1
	OperationKnownFailure
	OperationGenericFailure
)

type ClassifiedResult struct {
	Outcome OperationOutcome
	Success protoreflect.Message
	Failure *ClassifiedFailure
}

type ClassifiedFailure struct {
	Code   string
	Detail protoreflect.Message
}

func ClassifyResult(message proto.Message) (ClassifiedResult, error) {
	reflected := message.ProtoReflect()
	convention, err := inspectResult(reflected.Descriptor())
	if err != nil {
		return ClassifiedResult{}, err
	}
	if reflected.WhichOneof(convention.outcome) == convention.success {
		return ClassifiedResult{
			Outcome: OperationSuccess,
			Success: reflected.Get(convention.success).Message(),
		}, nil
	}
	return classifyFailure(reflected.Get(convention.failure).Message(), convention.error), nil
}

type resultConvention struct {
	outcome protoreflect.OneofDescriptor
	success protoreflect.FieldDescriptor
	failure protoreflect.FieldDescriptor
	error   errorConvention
}

type errorConvention struct {
	code         protoreflect.FieldDescriptor
	detail       protoreflect.OneofDescriptor
	detailByCode map[string]protoreflect.FieldDescriptor
}

// ResultFailureFields resolves an operation's declared failure fields for client generation.
func ResultFailureFields(result protoreflect.MessageDescriptor) (protoreflect.FieldDescriptor, protoreflect.FieldDescriptor, map[string]protoreflect.FieldDescriptor, error) {
	c, err := inspectResult(result)
	return c.failure, c.error.code, c.error.detailByCode, err
}

func inspectResult(descriptor protoreflect.MessageDescriptor) (resultConvention, error) {
	if descriptor == nil {
		return resultConvention{}, fmt.Errorf("operation result descriptor is required")
	}
	var convention resultConvention
	fields := descriptor.Fields()
	for index := 0; index < fields.Len(); index++ {
		field := fields.Get(index)
		options, err := resultFieldOptions(field)
		if err != nil {
			return resultConvention{}, err
		}
		if options == nil {
			return resultConvention{}, fmt.Errorf("%s field %s has no result role", descriptor.FullName(), field.Name())
		}
		switch options.Role {
		case sharedpb.ResultFieldRole_RESULT_FIELD_ROLE_SUCCESS:
			if convention.success != nil {
				return resultConvention{}, fmt.Errorf("%s declares multiple success fields", descriptor.FullName())
			}
			convention.success = field
		case sharedpb.ResultFieldRole_RESULT_FIELD_ROLE_ERROR:
			if convention.failure != nil {
				return resultConvention{}, fmt.Errorf("%s declares multiple error fields", descriptor.FullName())
			}
			convention.failure = field
		default:
			return resultConvention{}, fmt.Errorf(
				"%s field %s has invalid top-level result role %s",
				descriptor.FullName(),
				field.Name(),
				options.Role,
			)
		}
		if options.ErrorCode != nil {
			return resultConvention{}, fmt.Errorf("%s top-level field %s must not declare an error code", descriptor.FullName(), field.Name())
		}
		if field.Kind() != protoreflect.MessageKind {
			return resultConvention{}, fmt.Errorf("%s field %s must be a message", descriptor.FullName(), field.Name())
		}
		outcome := field.ContainingOneof()
		if outcome == nil || outcome.IsSynthetic() {
			return resultConvention{}, fmt.Errorf("%s field %s must belong to the outcome oneof", descriptor.FullName(), field.Name())
		}
		if convention.outcome == nil {
			convention.outcome = outcome
		} else if convention.outcome != outcome {
			return resultConvention{}, fmt.Errorf("%s success and error fields must share one outcome oneof", descriptor.FullName())
		}
	}
	if convention.success == nil || convention.failure == nil || fields.Len() != 2 || convention.outcome.Fields().Len() != 2 {
		return resultConvention{}, fmt.Errorf("%s must declare exactly one success and one error field", descriptor.FullName())
	}
	errorConvention, err := inspectError(convention.failure.Message())
	if err != nil {
		return resultConvention{}, fmt.Errorf("%s error: %w", descriptor.FullName(), err)
	}
	convention.error = errorConvention
	return convention, nil
}

func inspectError(descriptor protoreflect.MessageDescriptor) (errorConvention, error) {
	convention := errorConvention{detailByCode: map[string]protoreflect.FieldDescriptor{}}
	fields := descriptor.Fields()
	for index := 0; index < fields.Len(); index++ {
		field := fields.Get(index)
		options, err := resultFieldOptions(field)
		if err != nil {
			return errorConvention{}, err
		}
		if options == nil {
			return errorConvention{}, fmt.Errorf("%s field %s has no error role", descriptor.FullName(), field.Name())
		}
		switch options.Role {
		case sharedpb.ResultFieldRole_RESULT_FIELD_ROLE_ERROR_CODE:
			if convention.code != nil ||
				field.Kind() != protoreflect.StringKind ||
				field.ContainingOneof() != nil ||
				options.ErrorCode != nil {
				return errorConvention{}, fmt.Errorf("%s field %s is not a valid error code field", descriptor.FullName(), field.Name())
			}
			convention.code = field
		case sharedpb.ResultFieldRole_RESULT_FIELD_ROLE_ERROR_DETAIL:
			detail := field.ContainingOneof()
			if field.Kind() != protoreflect.MessageKind || detail == nil || detail.IsSynthetic() {
				return errorConvention{}, fmt.Errorf("%s field %s is not a typed detail oneof field", descriptor.FullName(), field.Name())
			}
			code := options.GetErrorCode()
			if code == "" {
				return errorConvention{}, fmt.Errorf("%s detail field %s requires a non-empty error code", descriptor.FullName(), field.Name())
			}
			if _, duplicate := convention.detailByCode[code]; duplicate {
				return errorConvention{}, fmt.Errorf("%s declares duplicate detail code %q", descriptor.FullName(), code)
			}
			if convention.detail == nil {
				convention.detail = detail
			} else if convention.detail != detail {
				return errorConvention{}, fmt.Errorf("%s detail fields must share one detail oneof", descriptor.FullName())
			}
			convention.detailByCode[code] = field
		default:
			return errorConvention{}, fmt.Errorf("%s field %s has invalid error role %s", descriptor.FullName(), field.Name(), options.Role)
		}
	}
	if convention.code == nil {
		return errorConvention{}, fmt.Errorf("%s does not declare an error code field", descriptor.FullName())
	}
	if convention.detail == nil || convention.detail.Fields().Len() != len(convention.detailByCode) {
		return errorConvention{}, fmt.Errorf("%s must declare one typed detail oneof", descriptor.FullName())
	}
	return convention, nil
}

func classifyFailure(failure protoreflect.Message, convention errorConvention) ClassifiedResult {
	code := failure.Get(convention.code).String()
	selectedDetail := failure.WhichOneof(convention.detail)
	_, known := convention.detailByCode[code]
	if !known {
		var detail protoreflect.Message
		if selectedDetail != nil {
			detail = failure.Get(selectedDetail).Message()
		}
		return ClassifiedResult{
			Outcome: OperationGenericFailure,
			Failure: &ClassifiedFailure{Code: code, Detail: detail},
		}
	}
	return ClassifiedResult{
		Outcome: OperationKnownFailure,
		Failure: &ClassifiedFailure{Code: code, Detail: failure.Get(selectedDetail).Message()},
	}
}

func ValidateResultErrorDetail(message proto.Message) error {
	reflected := message.ProtoReflect()
	if _, err := inspectResult(reflected.Descriptor()); err != nil {
		return err
	}
	return protorange.Range(reflected, func(values protopath.Values) error {
		nested, ok := values.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok {
			return nil
		}
		fields := nested.Descriptor().Fields()
		for index := 0; index < fields.Len(); index++ {
			options, err := resultFieldOptions(fields.Get(index))
			if err != nil {
				return err
			}
			if options == nil || options.Role != sharedpb.ResultFieldRole_RESULT_FIELD_ROLE_ERROR_CODE {
				continue
			}
			convention, err := inspectError(nested.Descriptor())
			if err != nil {
				return err
			}
			return validateErrorDetail(nested, convention)
		}
		return nil
	})
}

func validateErrorDetail(failure protoreflect.Message, convention errorConvention) error {
	code := failure.Get(convention.code).String()
	selectedDetail := failure.WhichOneof(convention.detail)
	requiredDetail, known := convention.detailByCode[code]
	if !known {
		return nil
	}
	if selectedDetail == nil {
		return fmt.Errorf(
			"%s known error code %q requires detail %s",
			failure.Descriptor().FullName(),
			code,
			requiredDetail.Name(),
		)
	}
	if selectedDetail != requiredDetail {
		return fmt.Errorf(
			"%s known error code %q requires detail %s, got %s",
			failure.Descriptor().FullName(),
			code,
			requiredDetail.Name(),
			selectedDetail.Name(),
		)
	}
	return nil
}

func resultFieldOptions(field protoreflect.FieldDescriptor) (*sharedpb.KentResultFieldOptions, error) {
	options := field.Options()
	if !proto.HasExtension(options, sharedpb.E_KentResultField) {
		return nil, nil
	}
	value, ok := proto.GetExtension(options, sharedpb.E_KentResultField).(*sharedpb.KentResultFieldOptions)
	if !ok {
		return nil, fmt.Errorf("%s result field options have unexpected Go type", field.FullName())
	}
	return value, nil
}
