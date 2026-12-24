package bootstrap

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"core/server/authmanager"
	"core/server/authservice"
	"core/server/chatcontext"
	"core/server/commandenv"
	"core/server/launch"
	"core/server/llm"
	shelltool "core/server/tools/shell"
	"core/shared/config"
	"core/shared/textutil"
)

type Request struct {
	WorkspaceRoot         string
	WorkspaceRootExplicit bool
	SessionID             string
	LoadOptions           config.LoadOptions
}

type ConfigPlan struct {
	Config config.App
	Client config.ClientSettings
}

type AuthSupport struct {
	authManager        *auth.Manager
	connectionResolver *authservice.ConnectionResolver
	connections        *authservice.BootstrapService
	lookupEnv          func(string) (string, bool)
}

func (s AuthSupport) AuthManager() *auth.Manager { return s.authManager }
func (s AuthSupport) ConnectionResolver() *authservice.ConnectionResolver {
	return s.connectionResolver
}
func (s AuthSupport) Connections() *authservice.BootstrapService { return s.connections }
func (s AuthSupport) LookupEnv(key string) (string, bool)        { return s.lookupEnv(key) }

func ResolveConfig(req Request) (ConfigPlan, error) {
	persistenceRoot, err := config.ResolvePersistenceRoot(req.LoadOptions.ConfigRoot)
	if err != nil {
		return ConfigPlan{}, err
	}
	bootstrapPlan, err := launch.ResolveBootstrapPlan(persistenceRoot, launch.BootstrapRequest{
		WorkspaceRoot:         strings.TrimSpace(req.WorkspaceRoot),
		WorkspaceRootExplicit: req.WorkspaceRootExplicit,
		SessionID:             strings.TrimSpace(req.SessionID),
	})
	if err != nil {
		return ConfigPlan{}, err
	}
	return loadConfig(req.LoadOptions, persistenceRoot, bootstrapPlan)
}

func BuildAuthSupport(ctx context.Context, root string, store auth.Store, lookupEnv func(string) (string, bool), loaders config.Loaders) (AuthSupport, error) {
	if store == nil {
		return AuthSupport{}, errors.New("auth store is required")
	}
	root, err := config.ResolvePersistenceRoot(root)
	if err != nil {
		return AuthSupport{}, err
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	clientID, _ := lookupEnv("KENT_OAUTH_CLIENT_ID")
	oauthOpts := auth.OpenAIOAuthOptions{
		Issuer:   auth.DefaultOpenAIIssuer,
		ClientID: textutil.FirstNonEmpty(strings.TrimSpace(clientID), auth.DefaultOpenAIClientID),
	}
	grokRefresher := auth.NewOAuthRefresher(time.Now, 5*time.Minute, func(ctx context.Context, credential auth.OAuthMethod) (auth.OAuthMethod, error) {
		return auth.RefreshGrokAuthToken(ctx, nil, credential)
	})
	manager := auth.NewManager(store, map[config.ConnectionProtocol]*auth.OAuthRefresher{
		config.ConnectionChatGPT:      auth.NewOpenAIOAuthRefresher(oauthOpts, time.Now, 5*time.Minute),
		config.ConnectionGrokCLIProxy: grokRefresher,
		config.ConnectionGrokOAuthAPI: grokRefresher,
	})
	resolver := authservice.NewConnectionResolver(root, manager, lookupEnv, loaders)
	return AuthSupport{
		authManager:        manager,
		connectionResolver: resolver,
		connections:        authservice.NewBootstrapService(ctx, resolver, oauthOpts),
		lookupEnv:          lookupEnv,
	}, nil
}

func BuildShellManager(cfg config.App, serviceEnvironments ...*commandenv.ServiceEnvironment) (*shelltool.Manager, error) {
	if len(serviceEnvironments) > 1 {
		return nil, errors.New("only one service environment can be supplied")
	}
	var serviceEnvironment *commandenv.ServiceEnvironment
	if len(serviceEnvironments) == 1 {
		serviceEnvironment = serviceEnvironments[0]
	}
	return shelltool.NewManager(cfg.PersistenceRoot,
		shelltool.WithMaxConcurrent(cfg.Settings.Shell.MaxConcurrent),
		shelltool.WithMinimumExecToBgTime(time.Duration(cfg.Settings.MinimumExecToBgSeconds)*time.Second),
		shelltool.WithServiceEnvironment(serviceEnvironment),
	)
}

func loadConfig(loadOpts config.LoadOptions, persistenceRoot string, plan launch.BootstrapPlan) (ConfigPlan, error) {
	if strings.TrimSpace(plan.WorkspaceRoot) == "" {
		app, err := config.LoadGlobal(loadOpts)
		if err == nil {
			_, err = llm.ResolveNanoTargets(app.Settings)
		}
		return ConfigPlan{Config: app}, err
	}
	mainRoot := plan.MainWorkspaceRoot
	if mainRoot == nil {
		root, err := chatcontext.ResolveMainWorkspaceRoot(persistenceRoot, plan.WorkspaceRoot)
		if err != nil {
			return ConfigPlan{}, err
		}
		mainRoot = &root
	}
	app, client, err := config.LoadInteractive(plan.WorkspaceRoot, *mainRoot, loadOpts)
	if err == nil {
		_, err = llm.ResolveNanoTargets(app.Settings)
	}
	return ConfigPlan{Config: app, Client: client}, err
}
