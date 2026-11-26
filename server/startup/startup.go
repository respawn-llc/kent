package startup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"core/prompts"
	serverbootstrap "core/server/bootstrap"
	"core/server/core"
	"core/server/metadata"
	"core/shared/config"
)

type Request struct {
	WorkspaceRoot         string
	WorkspaceRootExplicit bool
	SessionID             string
	LoadOptions           config.LoadOptions
}

func startConfiguredCore(ctx context.Context, bootstrapReq serverbootstrap.Request, cfg config.App, authSupport serverbootstrap.AuthSupport, lease *core.RootLockLease) (*core.Core, error) {
	if !cfg.Source.SettingsFileExists() {
		return nil, ErrOnboardingRequired
	}
	return startCore(ctx, cfg, authSupport, coreOptionsForBootstrap(bootstrapReq, lease))
}

func startCore(ctx context.Context, cfg config.App, authSupport serverbootstrap.AuthSupport, opts core.Options) (*core.Core, error) {
	transferred := false
	if opts.RootLease == nil {
		lease, err := core.AcquireRootLock(cfg.PersistenceRoot)
		if err != nil {
			return nil, fmt.Errorf("persistence bundle: root lock: %w", err)
		}
		opts.RootLease = lease
		defer func() {
			if !transferred {
				_ = lease.Close()
			}
		}()
	}
	if err := prompts.GeneratedSync(ctx, strings.TrimSpace(cfg.PersistenceRoot)); err != nil {
		return nil, fmt.Errorf("persistence bundle: generated support: %w", err)
	}
	background, err := serverbootstrap.BuildShellManager(cfg)
	if err != nil {
		return nil, err
	}
	appCore, err := core.NewWithContextOptions(
		ctx,
		cfg,
		authSupport,
		background,
		opts,
	)
	if err != nil {
		_ = background.Close()
		panicOnMetadataMigrationFailure(err)
		return nil, err
	}
	transferred = true
	return appCore, nil
}

func panicOnMetadataMigrationFailure(err error) {
	var migrationErr *metadata.WorkspaceChatDraftCutoverMigrationError
	if errors.As(err, &migrationErr) {
		panic(err)
	}
}

func coreOptionsForBootstrap(req serverbootstrap.Request, rootLease *core.RootLockLease) core.Options {
	loadOptions := req.LoadOptions
	return core.Options{
		RootLease:                  rootLease,
		WorkspaceConfigLoadOptions: loadOptions,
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
