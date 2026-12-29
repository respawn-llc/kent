package authservice

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync/atomic"

	"core/server/authmanager"
	"core/server/chatcontext"
	"core/server/metadata"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/emptypb"
)

type pendingConnection struct {
	id         config.ConnectionID
	definition config.ProviderConnection
	credential atomic.Pointer[auth.OAuthMethod]
	finishing  bool // guarded by the owner's writeMu
}

func (s *BootstrapService) GetConnections(_ context.Context, req *authpb.GetConnectionsRequest) (*authpb.ConnectionCatalog, error) {
	app, err := s.connections.globalConfig()
	if err != nil {
		return nil, err
	}
	result := &authpb.ConnectionCatalog{}
	result.DefaultSelection = protoapi.ConnectionSelectionToProto(app.Settings.Connection)
	for _, id := range slices.Sorted(maps.Keys(app.Settings.Connections)) {
		definition := app.Settings.Connections[id]
		entry := protoapi.ConnectionToProto(id, definition)
		entry.GenerationEligible = definition.Protocol.SupportsGeneration()
		result.Connections = append(result.Connections, entry)
		if definition.Protocol.SupportsSubscriptionUsage() {
			result.SubscriptionUsageConnectionIds = append(result.SubscriptionUsageConnectionIds, string(id))
		}
	}
	if pending := s.pending.Load(); pending != nil {
		result.PendingSetup = protoapi.ConnectionToProto(pending.id, pending.definition)
	}
	if req.WorkspaceRoot != nil {
		store, err := metadata.Open(s.connections.root)
		if err != nil {
			return nil, err
		}
		workspace, resolveErr := chatcontext.NewFixedRootWorkspaceResolver(store, "", config.LoadOptions{}, s.connections.LoadWorkspace).Resolve(*req.WorkspaceRoot)
		err = errors.Join(resolveErr, store.Close())
		if err != nil {
			return nil, err
		}
		source := workspace.Source.Sources["connection"]
		if source.File != nil && source.File.Layer != config.FileGlobal && workspace.Settings.Connection != nil {
			result.WorkspaceSelection = protoapi.ConnectionSelectionToProto(workspace.Settings.Connection)
		}
	}
	return result, nil
}

func (s *BootstrapService) ConfigureConnection(_ context.Context, req *authpb.ConfigureConnectionRequest) (*emptypb.Empty, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	path, err := config.ResolveSettingsFilePathInRoot(s.connections.root)
	if err != nil {
		return nil, err
	}
	switch change := req.Change.(type) {
	case *authpb.ConfigureConnectionRequest_PendingSetup:
		if pending := s.pending.Load(); pending != nil && pending.finishing {
			return nil, serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_FINISH_ACCEPTED, nil)
		}
		if err := requireMissingSettings(path); err != nil {
			return nil, err
		}
		id, definition, err := protoapi.ConnectionFromProto(change.PendingSetup)
		if err != nil {
			return nil, err
		}
		if !definition.Protocol.SupportsGeneration() {
			return nil, &config.ConnectionReferenceError{Connection: &id}
		}
		s.pending.Store(&pendingConnection{id: id, definition: definition})
	case *authpb.ConfigureConnectionRequest_DiscardSetup:
		if pending := s.pending.Load(); pending != nil && pending.finishing {
			return nil, serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_FINISH_ACCEPTED, nil)
		}
		s.pending.Store(nil)
	case *authpb.ConfigureConnectionRequest_Add:
		id, definition, err := protoapi.ConnectionFromProto(change.Add)
		if err != nil {
			return nil, err
		}
		if definition.Protocol.IsSubscription() {
			return nil, serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SIGN_IN_REQUIRED, &id)
		}
		if err := config.AddProviderConnection(path, id, definition); err != nil {
			return nil, err
		}
	case *authpb.ConfigureConnectionRequest_Reference:
		id := config.ConnectionID(change.Reference.ConnectionId)
		name := change.Reference.EnvironmentVariable
		if change.Reference.DeepseekEndpoint != nil {
			choice, err := protoapi.DeepSeekEndpointChoiceFromProto(change.Reference.DeepseekEndpoint)
			if err != nil {
				return nil, err
			}
			if err := config.SetDeepSeekConnectionReference(path, id, name, choice); err != nil {
				return nil, err
			}
			break
		}
		if err := config.SetProviderConnectionEnvironment(path, id, name); err != nil {
			return nil, err
		}
	case *authpb.ConfigureConnectionRequest_DefaultConnectionId:
		if err := config.SetDefaultProviderConnection(path, config.ConnectionID(change.DefaultConnectionId)); err != nil {
			return nil, err
		}
	case *authpb.ConfigureConnectionRequest_RemoveConnectionId:
		id := config.ConnectionID(change.RemoveConnectionId)
		if s.connections.manager == nil {
			return nil, serverapi.NewConnectionRemovalFailure(
				id, serverapi.ConnectionRemovalCredentialClearFailure, errors.New("OAuth credential manager is required"),
			)
		}
		if err := s.connections.manager.RemoveOAuth(s.ctx, id); err != nil {
			return nil, serverapi.NewConnectionRemovalFailure(id, serverapi.ConnectionRemovalCredentialClearFailure, err)
		}
		if err := config.RemoveProviderConnection(path, id); err != nil {
			return nil, serverapi.NewConnectionRemovalFailure(id, serverapi.ConnectionRemovalDefinitionRemoveFailure, err)
		}
	}
	return &emptypb.Empty{}, nil
}

// PendingSettings is a completed-state projection and never waits for sign-in
// or Finish. Wizard facts and finalization share this connection selection.
func (s *BootstrapService) PendingSettings(settings config.Settings) (config.Settings, error) {
	pending := s.pending.Load()
	if pending == nil {
		return config.Settings{}, serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SELECTION_REQUIRED, nil)
	}
	return pending.settings(settings), nil
}

func (p *pendingConnection) settings(settings config.Settings) config.Settings {
	settings.Connection = config.SingleConnection(p.id)
	settings.Connections = map[config.ConnectionID]config.ProviderConnection{p.id: p.definition}
	return settings
}

func (s *BootstrapService) FinishSetup(path string, baseline config.Settings, prepare func(context.Context, config.Settings) (config.Settings, config.OnboardingWriteOptions, error)) (string, error) {
	s.finishMu.Lock()
	defer s.finishMu.Unlock()
	s.writeMu.Lock()
	pending := s.pending.Load()
	if pending == nil {
		s.writeMu.Unlock()
		return "", serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SELECTION_REQUIRED, nil)
	}
	credential := pending.credential.Load()
	if pending.definition.Protocol.IsSubscription() && credential == nil {
		s.writeMu.Unlock()
		return "", auth.ErrAuthNotConfigured
	}
	pending.finishing = true
	s.writeMu.Unlock()
	defer func() {
		s.writeMu.Lock()
		pending.finishing = false
		s.writeMu.Unlock()
	}()
	settings, options, err := prepare(s.ctx, pending.settings(baseline))
	if err != nil {
		return "", err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return "", err
	}
	if credential != nil {
		if err := s.connections.manager.SaveOAuth(s.ctx, pending.id, *credential); err != nil {
			return "", err
		}
	}
	written, err := config.WriteSettingsFileForOnboardingWithOptionsAt(path, settings, options)
	if err == nil {
		s.pending.Store(nil)
	}
	return written, err
}

func requireMissingSettings(path string) error {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	return serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SETUP_COMPLETED, nil)
}

func (s *BootstrapService) targetSnapshot(ctx context.Context, target *authpb.ConnectionTarget) (connectionSnapshot, error) {
	switch value := target.Target.(type) {
	case *authpb.ConnectionTarget_ConnectionId:
		return s.connections.snapshot(ctx, &value.ConnectionId)
	case *authpb.ConnectionTarget_PendingSetup:
		pending := s.pending.Load()
		if pending == nil {
			return connectionSnapshot{}, serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SELECTION_REQUIRED, nil)
		}
		snapshot := connectionSnapshot{connection: ResolvedConnection{ID: pending.id, Definition: pending.definition}, pending: pending, oauth: pending.credential.Load()}
		if pending.definition.Protocol.IsSubscription() && snapshot.oauth == nil {
			snapshot.failure = auth.ErrAuthNotConfigured
		}
		return snapshot, nil
	case *authpb.ConnectionTarget_AddConnection:
		id, definition, err := protoapi.ConnectionFromProto(value.AddConnection)
		if err != nil {
			return connectionSnapshot{}, err
		}
		if err := s.requireUnusedID(id); err != nil {
			return connectionSnapshot{}, err
		}
		return connectionSnapshot{connection: ResolvedConnection{ID: id, Definition: definition}, failure: auth.ErrAuthNotConfigured}, nil
	default:
		return connectionSnapshot{}, errors.New("connection target is required")
	}
}

func (s *BootstrapService) requireUnusedID(id config.ConnectionID) error {
	app, err := s.connections.globalConfig()
	if err != nil {
		return err
	}
	if !app.Source.SettingsFileExists() {
		return serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SETUP_REQUIRED, nil)
	}
	if _, present := app.Settings.Connections[id]; present {
		return &config.ConnectionAlreadyExistsError{ID: id}
	}
	return nil
}

func (s *BootstrapService) commitOAuth(target *authpb.ConnectionTarget, snapshot connectionSnapshot, credential auth.OAuthMethod) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	switch value := target.Target.(type) {
	case *authpb.ConnectionTarget_PendingSetup:
		if s.pending.Load() != snapshot.pending {
			return serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_SETUP_CHANGED, nil)
		}
		snapshot.pending.credential.Store(&credential)
		return nil
	case *authpb.ConnectionTarget_AddConnection:
		if err := s.requireUnusedID(snapshot.connection.ID); err != nil {
			return err
		}
	case *authpb.ConnectionTarget_ConnectionId:
		current, _, err := s.connections.resolveTarget(&value.ConnectionId)
		if err != nil {
			return err
		}
		if !current.Definition.Protocol.IsSubscription() {
			return serverapi.NewConnectionFailure(authpb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_NOT_SUBSCRIPTION, &current.ID)
		}
	default:
		return errors.New("connection target is required")
	}
	if err := s.connections.manager.SaveOAuth(s.ctx, snapshot.connection.ID, credential); err != nil {
		return err
	}
	if _, add := target.Target.(*authpb.ConnectionTarget_AddConnection); add {
		path, err := config.ResolveSettingsFilePathInRoot(s.connections.root)
		if err != nil {
			return err
		}
		return config.AddProviderConnection(path, snapshot.connection.ID, snapshot.connection.Definition)
	}
	return nil
}
