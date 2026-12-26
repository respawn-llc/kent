package runtimewire

import (
	"context"
	"fmt"

	"core/server/agentruntime"
	"core/server/launch"
	"core/server/llm"
	"core/server/workflowruntime"
	"core/shared/config"
)

func (deps *RuntimeDependencies) materializeConnection(opts RuntimeInputs, purpose RuntimeClientPurpose) (*runtime.PreparedConnection, error) {
	connection, err := deps.ConnectionResolver.Resolve(opts.ActiveSettings)
	if err != nil {
		return nil, err
	}
	provider, err := llm.ResolveProviderConnection(connection.Definition)
	if err != nil {
		return nil, err
	}
	meta := deps.Store.Meta()
	if snapshot := meta.WorkflowSnapshot; purpose == RuntimeClientPurposeWorkflow && snapshot != nil &&
		snapshot.CompletionMode == workflowruntime.CompletionModeStructuredOutput && !workflowruntime.ProviderSupportsStructuredOutput(provider.Capabilities) {
		return nil, workflowruntime.ErrStructuredOutputUnsupported
	}
	capabilities := provider.Capabilities
	if purpose != RuntimeClientPurposeReviewer {
		capabilities = provider.RequestCapabilities(meta.Locked, opts.ProviderCapabilitiesOverride)
	}
	client := opts.Client
	if opts.PreparedClient != nil {
		client, err = opts.PreparedClient.takeIfBound(connection.ID, connection.Definition)
		if err != nil {
			return nil, fmt.Errorf("close superseded provider client: %w", err)
		}
	}
	if client == nil {
		client, err = NewRuntimeClient(deps.Context, opts.ClientFactory, deps.ConnectionRotation, RuntimeClientRequest{
			Purpose: purpose, SessionID: meta.SessionID, ActiveSettings: opts.ActiveSettings,
			EnabledTools: opts.EnabledTools, Sources: opts.Source.Sources, Connection: connection,
			RequestCapabilities: capabilities,
		})
		if err != nil {
			return nil, err
		}
	}
	return &runtime.PreparedConnection{
		ID: &connection.ID, Client: client, TokenEstimator: provider.TokenEstimator,
		RequestCapabilities: capabilities, TransportCapabilities: provider.Capabilities,
		RawImageOriginalDetail: provider.Registration.Variant.Capabilities.IsOpenAIFirstParty,
	}, nil
}

func (deps *RuntimeDependencies) connectionMaterializer(opts RuntimeInputs, purpose RuntimeClientPurpose) runtime.ConnectionResolver {
	rotation := deps.ConnectionRotation
	opts.Client, opts.PreparedClient = nil, nil
	active := opts.ActiveSettings
	prepare := func(selection *config.ConnectionSelection, definitions map[config.ConnectionID]config.ProviderConnection) (*runtime.PreparedConnection, error) {
		replacement := opts
		replacement.ActiveSettings.Connection, replacement.ActiveSettings.Connections = selection, definitions
		return deps.materializeConnection(replacement, purpose)
	}
	return func(ctx context.Context, request runtime.ConnectionSelectionRequest) (*runtime.PreparedConnection, error) {
		if request.Reason == runtime.ConnectionRemoved {
			if request.Failed == nil || *request.Failed != request.Current {
				return nil, nil
			}
			app, err := deps.ConnectionResolver.LoadWorkspace(opts.FilesystemContext.Access.WorkingDirectory.LexicalPath, opts.MainWorkspaceRoot, config.LoadOptions{})
			if err != nil {
				return nil, err
			}
			target, err := (launch.Planner{Config: app, Rotation: rotation}).SelectedSessionPromptFacingTargetFromMeta(ctx, deps.Store.Meta(), true)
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
