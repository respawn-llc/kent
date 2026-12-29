package transport

import (
	"fmt"

	"core/shared/protoapi"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
)

type gatewayRegistration map[string]gatewayBinaryBinding

func (r gatewayRegistration) register(binding gatewayBinaryBinding) error {
	name := binding.operation.Name
	if _, exists := r[name]; exists {
		return fmt.Errorf("duplicate Gateway binding for %q", name)
	}
	r[name] = binding
	return nil
}

func productionGatewayRegistration() (gatewayRegistration, error) {
	operations, err := protoapi.Operations()
	if err != nil {
		return nil, err
	}
	bindings, err := productionGatewayBinaryBindings()
	if err != nil {
		return nil, err
	}
	for _, operation := range operations {
		name := operation.Name
		if operation.Options.Kind == sharedpb.OperationKind_OPERATION_KIND_NOTIFICATION {
			if operation.Options.Direction != sharedpb.Direction_DIRECTION_SERVER_TO_CLIENT {
				return nil, fmt.Errorf("notification %q has invalid direction", name)
			}
			if err := gatewayRegistration(bindings).register(gatewayBinaryBinding{operation: operation}); err != nil {
				return nil, err
			}
			continue
		}
		binding, exists := bindings[name]
		if !exists {
			return nil, fmt.Errorf("operation %q has no binding", name)
		}
		if err := validateBinaryBinding(operation, binding); err != nil {
			return nil, err
		}
	}
	if len(bindings) != len(operations) {
		return nil, fmt.Errorf("Gateway has %d bindings without descriptor operations", len(bindings)-len(operations))
	}
	return bindings, nil
}

func validateBinaryBinding(operation protoapi.Operation, binding gatewayBinaryBinding) error {
	if binding.operation.Name != operation.Name ||
		binding.operation.Descriptor.FullName() != operation.Descriptor.FullName() {
		return fmt.Errorf("binary binding %q has a mismatched method descriptor", operation.Name)
	}
	if binding.request == nil {
		return fmt.Errorf("binary binding %q has no request constructor", operation.Name)
	}
	switch binding.policy {
	case gatewayBinaryPreCoreOrdinary,
		gatewayBinaryPreCoreExclusive,
		gatewayBinaryCoreActiveOrdinary,
		gatewayBinaryCoreActiveExclusive:
	default:
		return fmt.Errorf("binary binding %q has no execution policy", operation.Name)
	}
	request := binding.request()
	if request == nil || request.ProtoReflect().Descriptor().FullName() != operation.Descriptor.Input().FullName() {
		return fmt.Errorf("binary binding %q has a mismatched request type", operation.Name)
	}
	if binding.failure == nil {
		return fmt.Errorf("binary binding %q has no failure mapper", operation.Name)
	}
	switch operation.Options.Kind {
	case sharedpb.OperationKind_OPERATION_KIND_UNARY:
		if binding.invoke == nil || binding.subscribe != nil || binding.associated != nil || binding.progressEvent != nil {
			return fmt.Errorf("binary unary binding %q has invalid handlers", operation.Name)
		}
	case sharedpb.OperationKind_OPERATION_KIND_SUBSCRIPTION:
		if binding.invoke != nil || binding.subscribe == nil || binding.associated == nil ||
			binding.start == nil || binding.complete == nil || binding.progressEvent != nil {
			return fmt.Errorf("binary subscription binding %q has invalid handlers", operation.Name)
		}
	case sharedpb.OperationKind_OPERATION_KIND_PROGRESS:
		if binding.invoke == nil || binding.progressEvent == nil || binding.subscribe != nil || binding.associated != nil {
			return fmt.Errorf("binary progress binding %q has invalid handlers", operation.Name)
		}
	default:
		return fmt.Errorf("binary binding %q has unsupported operation kind %s", operation.Name, operation.Options.Kind)
	}
	return nil
}
