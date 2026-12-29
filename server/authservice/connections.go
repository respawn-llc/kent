package authservice

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"core/server/authmanager"
	"core/server/llm"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/textutil"
)

type ConnectionResolver struct {
	root        string
	manager     *auth.Manager
	environment func(string) (string, bool)
	loaders     config.Loaders
}

type ResolvedConnection struct {
	ID         config.ConnectionID
	Definition config.ProviderConnection
	Auth       llm.DispatchAuthProvider
}

func NewConnectionResolver(root string, manager *auth.Manager, environment func(string) (string, bool), loaders config.Loaders) *ConnectionResolver {
	if environment == nil {
		environment = os.LookupEnv
	}
	return &ConnectionResolver{root: root, manager: manager, environment: environment, loaders: loaders}
}

func (r *ConnectionResolver) PersistenceRoot() string { return r.root }

func (r *ConnectionResolver) globalConfig() (config.App, error) {
	return r.loaders.LoadGlobal(config.LoadOptions{ConfigRoot: r.root})
}

func (r *ConnectionResolver) RefreshCatalog(settings *config.Settings) error {
	app, err := r.globalConfig()
	if err != nil {
		return err
	}
	settings.Connections = app.Settings.Connections
	settings.ConnectionOrder = app.Settings.ConnectionOrder
	return nil
}

func (r *ConnectionResolver) LoadWorkspace(sharedRoot, mainRoot string, options config.LoadOptions) (config.App, error) {
	options.ConfigRoot = r.root
	return r.loaders.LoadWorkspace(sharedRoot, mainRoot, options)
}

func (r *ConnectionResolver) Resolve(settings config.Settings) (ResolvedConnection, error) {
	definition, err := settings.SelectedConnection()
	if err != nil {
		return ResolvedConnection{}, err
	}
	selected, err := settings.Connection.ConcreteID()
	if err != nil {
		return ResolvedConnection{}, err
	}
	id := *selected
	return ResolvedConnection{
		ID: id, Definition: definition,
		Auth: connectionAuth{owner: r, id: id, protocol: definition.Protocol, endpoint: textutil.Pointer(definition.Endpoint)},
	}, nil
}

func (r *ConnectionResolver) resolveTarget(raw *string) (ResolvedConnection, config.Settings, error) {
	app, err := r.globalConfig()
	if err != nil {
		return ResolvedConnection{}, config.Settings{}, err
	}
	if raw != nil {
		id := config.ConnectionID(*raw)
		app.Settings.Connection = config.SingleConnection(id)
		definition, err := app.Settings.ConnectionDefinition(id)
		return ResolvedConnection{ID: id, Definition: definition, Auth: connectionAuth{owner: r, id: id}}, app.Settings, err
	}
	connection, err := r.Resolve(app.Settings)
	return connection, app.Settings, err
}

func (r *ConnectionResolver) apiKey(id config.ConnectionID, protocol config.ConnectionProtocol, name string) (string, error) {
	value, present := r.environment(name)
	if !present || value == "" {
		return "", &llmerrors.MissingAPIKeyError{
			ConnectionID: id, Protocol: protocol,
			Environment: llmerrors.APIKeyEnvironment{Variable: name, EnvFile: textutil.Value(filepath.Join(r.root, ".env"))},
		}
	}
	return value, nil
}

func (r *ConnectionResolver) ResolveDecision(ctx context.Context, id config.ConnectionID) (config.ProviderConnection, *llm.DispatchAuth, error) {
	app, err := r.globalConfig()
	if err != nil {
		return config.ProviderConnection{}, nil, err
	}
	def, err := app.Settings.ConnectionDefinition(id)
	if err != nil {
		return def, nil, &llm.AuthError{ConnectionID: &id, Err: err}
	}
	if def.Protocol != config.ConnectionSystemOne {
		return def, nil, &llm.AuthError{ConnectionID: &id, Err: &config.ConnectionReferenceError{Connection: &id}}
	}
	auth, err := r.ResolveDefinitionAuth(ctx, id, def)
	return def, auth, err
}

type connectionSnapshot struct {
	connection ResolvedConnection
	settings   config.Settings
	oauth      *auth.OAuthMethod
	apiKey     *string
	failure    error
	pending    *pendingConnection
}

func (r *ConnectionResolver) snapshot(ctx context.Context, raw *string) (connectionSnapshot, error) {
	connection, settings, err := r.resolveTarget(raw)
	if err != nil {
		return connectionSnapshot{}, err
	}
	snapshot := connectionSnapshot{connection: connection, settings: settings}
	if connection.Definition.Protocol.IsSubscription() {
		if r.manager == nil {
			snapshot.failure = auth.ErrAuthNotConfigured
			return snapshot, nil
		}
		state, err := r.manager.Load(ctx)
		if err != nil {
			return connectionSnapshot{}, err
		}
		if credential, present := state.Connections[connection.ID]; present {
			snapshot.oauth = &credential
		} else {
			snapshot.failure = fmt.Errorf("connection %s: %w; sign in to this connection", connection.ID, auth.ErrAuthNotConfigured)
		}
	} else if name := connection.Definition.EnvironmentVariable; name != nil {
		key, err := r.apiKey(connection.ID, connection.Definition.Protocol, *name)
		if err != nil {
			snapshot.failure = err
		} else if connection.Definition.Protocol == config.ConnectionOpenCodeGo {
			snapshot.apiKey = &key
		}
	}
	return snapshot, nil
}

type connectionAuth struct {
	owner    *ConnectionResolver
	id       config.ConnectionID
	protocol config.ConnectionProtocol
	endpoint *string
}

func (a connectionAuth) ResolveDispatchAuth(ctx context.Context) (*llm.DispatchAuth, error) {
	// Credential references can change between dispatches. The runtime
	// client's protocol and destination are fixed at construction.
	app, err := a.owner.globalConfig()
	if err != nil {
		return nil, &llm.AuthError{ConnectionID: &a.id, Err: err}
	}
	definition, present := app.Settings.Connections[a.id]
	if !present {
		return nil, &llm.AuthError{ConnectionID: &a.id, Err: &llmerrors.ConnectionRemovedError{ID: a.id}}
	}
	if !definition.Protocol.SupportsGeneration() {
		return nil, &llm.AuthError{ConnectionID: &a.id, Err: &config.ConnectionReferenceError{Connection: &a.id}}
	}
	if definition.Protocol != a.protocol || !textutil.EqualOptional(definition.Endpoint, a.endpoint) {
		return nil, &llm.AuthError{ConnectionID: &a.id, Err: fmt.Errorf(
			"provider connection %q changed its protocol or endpoint; start a new session or restore the original protocol and endpoint", a.id)}
	}
	return a.owner.ResolveDefinitionAuth(ctx, a.id, definition)
}

// ResolveDefinitionAuth keeps an invocation's destination and credential reference
// bound to the same selected definition. Ordinary chat reloads before calling it.
func (r *ConnectionResolver) ResolveDefinitionAuth(ctx context.Context, id config.ConnectionID, definition config.ProviderConnection) (result *llm.DispatchAuth, err error) {
	defer func() {
		if err != nil {
			err = &llm.AuthError{ConnectionID: &id, Err: err}
		}
	}()
	if err := definition.Validate(); err != nil {
		return nil, err
	}
	switch definition.Protocol {
	case config.ConnectionSystemOne, config.ConnectionResponses, config.ConnectionGrokAPIKey, config.ConnectionDeepSeekAPIKey, config.ConnectionOpenCodeGo, config.ConnectionOpenCodeConsole:
		if definition.EnvironmentVariable == nil {
			return nil, nil
		}
		name := *definition.EnvironmentVariable
		value, err := r.apiKey(id, definition.Protocol, name)
		if err != nil {
			return nil, err
		}
		return &llm.DispatchAuth{Header: "Bearer " + value}, nil
	case config.ConnectionChatGPT, config.ConnectionGrokCLIProxy, config.ConnectionGrokOAuthAPI:
		if r.manager == nil {
			return nil, fmt.Errorf("connection %s: %w", id, auth.ErrAuthNotConfigured)
		}
		credential, err := r.manager.CurrentOAuth(ctx, id, definition.Protocol)
		if err != nil {
			return nil, err
		}
		mode := llm.OpenAIAuthMode{IsOAuth: true}
		if definition.Protocol == config.ConnectionChatGPT {
			mode.AccountID = credential.AccountID
		}
		return &llm.DispatchAuth{
			Header: "Bearer " + credential.AccessToken,
			Mode:   mode,
		}, nil
	default:
		return nil, fmt.Errorf("connection %s has unsupported protocol %q", id, definition.Protocol)
	}
}
