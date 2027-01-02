package startup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"core/prompts"
	serverbootstrap "core/server/bootstrap"
	"core/server/commandenv"
	"core/server/core"
	"core/server/metadata"
	"core/shared/config"
)

type Request struct {
	WorkspaceRoot         string
	WorkspaceRootExplicit bool
	SessionID             string
	LoadOptions           config.LoadOptions
	UserService           bool
}

func startCore(ctx context.Context, cfg config.App, authSupport serverbootstrap.AuthSupport, opts core.Options) (*core.Core, error) {
	if opts.RootLease == nil {
		return nil, errors.New("server activation requires the persistence root lease")
	}
	if err := prompts.GeneratedSync(ctx, strings.TrimSpace(cfg.PersistenceRoot)); err != nil {
		return nil, fmt.Errorf("persistence bundle: generated support: %w", err)
	}
	background, err := serverbootstrap.BuildShellManager(cfg, opts.ServiceEnvironment)
	if err != nil {
		return nil, err
	}
	appCore, err := core.NewWithContextOptions(ctx, cfg, authSupport, background, opts)
	if err != nil {
		if closeErr := background.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		panicOnMetadataMigrationFailure(err)
		return nil, err
	}
	return appCore, nil
}

func panicOnMetadataMigrationFailure(err error) {
	var migrationErr *metadata.WorkspaceChatDraftCutoverMigrationError
	if errors.As(err, &migrationErr) {
		panic(err)
	}
}

func coreOptionsForBootstrap(
	req serverbootstrap.Request,
	rootLease *core.RootLockLease,
	serviceEnvironment *commandenv.ServiceEnvironment,
) core.Options {
	return core.Options{
		RootLease:                  rootLease,
		WorkspaceConfigLoadOptions: req.LoadOptions,
		ServiceEnvironment:         serviceEnvironment,
	}
}

func buildRequest(req Request) serverbootstrap.Request {
	return serverbootstrap.Request{
		WorkspaceRoot:         req.WorkspaceRoot,
		WorkspaceRootExplicit: req.WorkspaceRootExplicit,
		SessionID:             req.SessionID,
		LoadOptions:           req.LoadOptions,
	}
}
