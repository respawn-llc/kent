package runtimewire

import (
	"context"
	"fmt"

	"core/server/agentruntime"
	"core/server/launch"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/workflowruntime"
	"core/shared/config"
)

func materializeConnection(
	store *session.Store,
	opts RuntimeInputs,
	purpose RuntimeClientPurpose,
	newClient func(config.Settings, RuntimeClientPurpose, RuntimeClientFactory, llm.ProviderCapabilities) (llm.Client, error),
) (*runtime.PreparedConnection, error) {
	settings := opts.Settings
	capabilities, err := llm.ResolveEffectiveProviderCapabilities(store.Meta().Locked, settings)
	if err != nil {
		return nil, err
	}
	if opts.ProviderCapabilitiesOverride != nil {
		capabilities = *opts.ProviderCapabilitiesOverride
	}
	definition, err := settings.SelectedConnection()
	if err != nil {
		return nil, err
	}
	id, err := settings.Connection.ConcreteID()
	if err != nil {
		return nil, err
	}
	transportCapabilities, err := llm.ResolveConnectionCapabilities(definition)
	if err != nil {
		return nil, err
	}
	if purpose == RuntimeClientPurposeWorkflow {
		snapshot := store.Meta().WorkflowSnapshot
		if snapshot != nil && snapshot.CompletionMode == workflowruntime.CompletionModeStructuredOutput && !workflowruntime.ProviderSupportsStructuredOutput(transportCapabilities) {
			return nil, workflowruntime.ErrStructuredOutputUnsupported
		}
	}
	capabilities = llm.EffectiveProviderCapabilities(&capabilities, transportCapabilities)
	estimator, err := llm.ResolveConnectionTokenEstimator(definition)
	if err != nil {
		return nil, err
	}
	variant, err := llm.ResolveConnectionVariant(definition)
	if err != nil {
		return nil, err
	}
	client := opts.Client
	if opts.PreparedClient != nil {
		client, err = opts.PreparedClient.takeIfBound(*id, definition)
		if err != nil {
			return nil, fmt.Errorf("close superseded provider client: %w", err)
		}
	}
	if client == nil {
		client, err = newClient(settings, purpose, opts.ClientFactory, capabilities)
		if err != nil {
			return nil, err
		}
	}
	return &runtime.PreparedConnection{
		ID: id, Client: client, TokenEstimator: estimator,
		RequestCapabilities: capabilities, TransportCapabilities: transportCapabilities,
		RawImageOriginalDetail: variant.Variant.Capabilities.IsOpenAIFirstParty,
	}, nil
}

func connectionMaterializer(
	store *session.Store,
	opts RuntimeInputs,
	purpose RuntimeClientPurpose,
	rotation *launch.ConnectionRotation,
	loadWorkspace config.WorkspaceLoader,
	newClient func(config.Settings, RuntimeClientPurpose, RuntimeClientFactory, llm.ProviderCapabilities) (llm.Client, error),
) runtime.ConnectionResolver {
	active := opts.Settings
	prepare := func(selection *config.ConnectionSelection, definitions map[config.ConnectionID]config.ProviderConnection) (*runtime.PreparedConnection, error) {
		replacement := opts
		replacement.Client = nil
		replacement.PreparedClient = nil
		replacement.Settings.Connection, replacement.Settings.Connections = selection, definitions
		return materializeConnection(store, replacement, purpose, newClient)
	}
	return func(ctx context.Context, request runtime.ConnectionSelectionRequest) (*runtime.PreparedConnection, error) {
		if request.Reason == runtime.ConnectionRemoved {
			if request.Failed == nil || *request.Failed != request.Current {
				return nil, nil
			}
			app, err := loadWorkspace(opts.FilesystemContext.Access.WorkingDirectory.LexicalPath, opts.MainWorkspaceRoot, config.LoadOptions{})
			if err != nil {
				return nil, err
			}
			target, err := (launch.Planner{Config: app, Rotation: rotation}).SelectedSessionPromptFacingTargetFromMeta(ctx, store.Meta(), true)
			if err != nil {
				return nil, err
			}
			id, err := target.Settings.Connection.ConcreteID()
			if err != nil {
				return nil, err
			}
			if _, attempted := request.Visited[*id]; attempted {
				return nil, fmt.Errorf("replacement connection %q was already attempted", *id)
			}
			return prepare(target.Settings.Connection, target.Settings.Connections)
		}
		if !rotation.FallbackEnabled() {
			return nil, nil
		}
		switch request.Reason {
		case runtime.ConnectionBeforeDispatch:
			if !rotation.CoolingDown(request.Current) {
				return nil, nil
			}
		case runtime.ConnectionUsageExhausted:
			if request.Failed == nil {
				return nil, fmt.Errorf("exhausted connection identity is required")
			}
			rotation.RecordExhaustion(*request.Failed)
			_, visited := request.Visited[request.Current]
			if *request.Failed != request.Current && !visited && !rotation.CoolingDown(request.Current) {
				return nil, nil
			}
		default:
			return nil, fmt.Errorf("invalid connection selection reason %d", request.Reason)
		}
		id, err := rotation.SelectReplacement(ctx, active, opts.ConnectionScope, request.Visited)
		if err != nil {
			return nil, err
		}
		if id == request.Current {
			return nil, nil
		}
		return prepare(config.SingleConnection(id), active.Connections)
	}
}
