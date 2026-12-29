package runtimewire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"time"

	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
)

var ErrRuntimeClientFactoryConflict = errors.New("runtime client factory cannot be combined with direct client override")

type RuntimeClientPurpose int

const (
	RuntimeClientPurposeMain RuntimeClientPurpose = iota + 1
	RuntimeClientPurposeReviewer
	RuntimeClientPurposeWorkflow
	RuntimeClientPurposeNano
)

type RuntimeClientRequest struct {
	UsageObserver       llm.UsageObserver
	Purpose             RuntimeClientPurpose
	SessionID           string
	ActiveSettings      config.Settings
	EnabledTools        []toolspec.ID
	Sources             map[string]config.Origin
	Connection          authservice.ResolvedConnection
	RequestCapabilities llm.ProviderCapabilities
}

type RuntimeClientFactory func(context.Context, RuntimeClientRequest) (llm.Client, error)

// PreparedRuntimeClient carries a preflight-built client with its Connection.
// Runtime construction can reuse it only after binding the same definition.
type PreparedRuntimeClient struct {
	client     llm.Client
	connection authservice.ResolvedConnection
}

func resolveSessionClient(resolver *authservice.ConnectionResolver, settings launch.RuntimeSettings, id string, purpose RuntimeClientPurpose, locked *session.LockedContract, override *llm.ProviderCapabilities) (RuntimeClientRequest, llm.ResolvedProvider, error) {
	connection, err := resolver.Resolve(settings.ActiveSettings)
	if err != nil {
		return RuntimeClientRequest{}, llm.ResolvedProvider{}, err
	}
	provider, err := llm.ResolveProviderConnection(connection.Definition)
	if err != nil {
		return RuntimeClientRequest{}, llm.ResolvedProvider{}, err
	}
	capabilities := provider.Capabilities
	if purpose != RuntimeClientPurposeReviewer {
		capabilities = provider.RequestCapabilities(locked, override)
	}
	return RuntimeClientRequest{
		Purpose: purpose, SessionID: id, ActiveSettings: settings.ActiveSettings,
		EnabledTools: settings.EnabledTools, Sources: settings.Source.Sources,
		Connection: connection, RequestCapabilities: capabilities,
	}, provider, nil
}

func PrepareWorkflowClient(ctx context.Context, factory RuntimeClientFactory, rotation *launch.ConnectionRotation, resolver *authservice.ConnectionResolver, plan launch.SessionPlan) (*PreparedRuntimeClient, error) {
	request, _, err := resolveSessionClient(resolver, plan.RuntimeSettings, plan.Descriptor.SessionID().String(), RuntimeClientPurposeWorkflow, plan.Locked, nil)
	if err != nil {
		return nil, err
	}
	client, err := NewRuntimeClient(ctx, factory, rotation, request)
	if err != nil {
		return nil, err
	}
	return &PreparedRuntimeClient{client: client, connection: request.Connection}, nil
}

func (p *PreparedRuntimeClient) takeIfBound(id config.ConnectionID, definition config.ProviderConnection) (llm.Client, error) {
	candidate := p.connection.Definition
	if p.connection.ID == id && candidate.Protocol == definition.Protocol &&
		candidate.Capabilities == definition.Capabilities &&
		textutil.EqualOptional(candidate.Endpoint, definition.Endpoint) &&
		textutil.EqualOptional(candidate.EnvironmentVariable, definition.EnvironmentVariable) &&
		textutil.EqualOptional(candidate.SpeechToTextModel, definition.SpeechToTextModel) {
		return p.client, nil
	}
	if closer, ok := p.client.(io.Closer); ok {
		return nil, closer.Close()
	}
	return nil, nil
}

// NewRuntimeClient keeps the same resolved connection on both construction
// paths, including Workflow and Supervisor clients.
func NewRuntimeClient(ctx context.Context, factory RuntimeClientFactory, rotation *launch.ConnectionRotation, request RuntimeClientRequest) (llm.Client, error) {
	if observer := connectionUsageObserver(ctx, rotation, request.Connection.ID); observer != nil {
		request.UsageObserver = observer
	}
	if factory != nil {
		request.EnabledTools = append([]toolspec.ID(nil), request.EnabledTools...)
		request.Sources = maps.Clone(request.Sources)
		client, err := factory(ctx, request)
		if err != nil {
			return nil, err
		}
		if client == nil {
			return nil, fmt.Errorf("runtime client factory returned nil client for purpose %d", request.Purpose)
		}
		return client, nil
	}
	active := request.ActiveSettings
	connection := request.Connection
	provider, err := llm.ResolveProviderConnection(connection.Definition)
	if err != nil {
		return nil, err
	}
	endpoint := ""
	if connection.Definition.Endpoint != nil {
		endpoint = *connection.Definition.Endpoint
	} else if provider.Registration.Variant.BaseURL != nil {
		endpoint = *provider.Registration.Variant.BaseURL
	}
	var sessionID *runtimeids.SessionID
	if connection.Definition.Protocol.IsOpenCode() {
		parsed, err := runtimeids.ParseSessionID(request.SessionID)
		if err != nil {
			return nil, err
		}
		sessionID = &parsed
	}
	return llm.NewProviderClient(llm.ProviderClientOptions{
		Debug:        active.Debug,
		Registration: provider.Registration, Model: active.Model, Auth: connection.Auth,
		ConnectionID:       &connection.ID,
		SessionID:          sessionID,
		HTTPClient:         llm.NewProviderHTTPClient(endpoint, time.Duration(active.Timeouts.ModelRequestSeconds)*time.Second),
		ModelVerbosity:     string(active.ModelVerbosity),
		CyberAccess:        active.ModelCapabilities.CyberAccess,
		ProviderIdentifier: &active.ProviderIdentifier, Store: active.Store,
		ContextWindowTokens: active.ModelContextWindow, ProviderCapabilitiesOverride: &provider.Capabilities,
		RequestCapabilities: &request.RequestCapabilities,
		UsageObserver:       request.UsageObserver,
	})
}

func connectionUsageObserver(ctx context.Context, rotation *launch.ConnectionRotation, id config.ConnectionID) llm.UsageObserver {
	if rotation == nil {
		return nil
	}
	return func(_ context.Context, model string, usage llm.Usage) {
		// Bookkeeping belongs to the client's server-owned scope, not a model turn.
		go rotation.RecordUsage(ctx, id, model, usage)
	}
}
