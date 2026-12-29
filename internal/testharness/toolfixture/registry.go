package toolfixture

import (
	"context"
	"encoding/json"

	"core/server/runtimewire/toolcontracts"
	"core/server/tools"
	"core/shared/jsoncontract"
)

type InputCaptureHandler struct {
	Inputs chan json.RawMessage
}

func (h InputCaptureHandler) Call(_ context.Context, call tools.Call) (tools.Result, error) {
	h.Inputs <- append(json.RawMessage(nil), call.Input...)
	return tools.Result{
		CallID: call.ID,
		Name:   call.Name,
		Output: json.RawMessage(`{"output":"terminal result"}`),
	}, nil
}

func NewRegistry(t TestingT, registrations ...tools.HandlerRegistration) *tools.Registry {
	t.Helper()
	if len(registrations) == 0 {
		return tools.NewRegistry()
	}
	contracts, err := toolcontracts.Prepare(jsoncontract.NewPreparer(false))
	if err != nil {
		t.Fatalf("prepare test static tool contracts: %v", err)
	}
	registry, err := tools.NewStaticToolRegistry(contracts, registrations...)
	if err != nil {
		t.Fatalf("create test static tool registry: %v", err)
	}
	return registry
}
