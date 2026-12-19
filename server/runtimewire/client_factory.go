package runtimewire

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"core/server/authservice"
	"core/server/llm"
	"core/shared/config"
	"core/shared/runtimeids"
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
	RecordUsage         ConnectionUsageRecorder
	UsageObserver       llm.UsageObserver
	Purpose             RuntimeClientPurpose
	SessionID           string
	ActiveSettings      config.Settings
	EnabledTools        []toolspec.ID
	Sources             map[string]config.Origin
	Connection          authservice.ResolvedConnection
	RequestCapabilities llm.ProviderCapabilities
}

type ConnectionUsageRecorder func(context.Context, config.ConnectionID, string, llm.Usage)

type RuntimeClientFactory interface {
	NewRuntimeClient(context.Context, RuntimeClientRequest) (llm.Client, error)
}

type RuntimeClientFactoryFunc func(context.Context, RuntimeClientRequest) (llm.Client, error)

func (f RuntimeClientFactoryFunc) NewRuntimeClient(ctx context.Context, req RuntimeClientRequest) (llm.Client, error) {
	return f(ctx, req)
}

// NewRuntimeClient keeps the same resolved connection on both construction
// paths, including Workflow and Supervisor clients.
func NewRuntimeClient(ctx context.Context, factory RuntimeClientFactory, request RuntimeClientRequest) (llm.Client, error) {
	request.EnabledTools = append([]toolspec.ID(nil), request.EnabledTools...)
	request.Sources = maps.Clone(request.Sources)
	if record := request.RecordUsage; record != nil {
		connectionID := request.Connection.ID
		request.UsageObserver = func(_ context.Context, model string, usage llm.Usage) {
			// Bookkeeping belongs to the client's server-owned scope, not a model turn.
			go record(ctx, connectionID, model, usage)
		}
	}
	if factory != nil {
		client, err := factory.NewRuntimeClient(ctx, request)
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
	selected, err := llm.ResolveConnectionVariant(connection.Definition)
	if err != nil {
		return nil, err
	}
	endpoint := ""
	if connection.Definition.Endpoint != nil {
		endpoint = *connection.Definition.Endpoint
	} else if selected.Variant.BaseURL != nil {
		endpoint = *selected.Variant.BaseURL
	}
	capabilities, err := llm.ResolveConnectionCapabilities(connection.Definition)
	if err != nil {
		return nil, err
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
		Registration: selected, Model: active.Model, Auth: connection.Auth,
		ConnectionID:       &connection.ID,
		SessionID:          sessionID,
		HTTPClient:         llm.NewProviderHTTPClient(endpoint, time.Duration(active.Timeouts.ModelRequestSeconds)*time.Second),
		ModelVerbosity:     string(active.ModelVerbosity),
		CyberAccess:        active.ModelCapabilities.CyberAccess,
		ProviderIdentifier: &active.ProviderIdentifier, Store: active.Store,
		ContextWindowTokens: active.ModelContextWindow, ProviderCapabilitiesOverride: &capabilities,
		RequestCapabilities: &request.RequestCapabilities,
		UsageObserver:       request.UsageObserver,
	})
}

func cloneSources(sources map[string]config.Origin) map[string]config.Origin {
	return maps.Clone(sources)
}
