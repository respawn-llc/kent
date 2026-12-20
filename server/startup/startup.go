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

type Request serverbootstrap.Request

func startCore(ctx context.Context, cfg config.App, authSupport serverbootstrap.AuthSupport, opts core.Options) (*core.Core, error) {
	if opts.RootLease == nil {
		return nil, errors.New("server activation requires the persistence root lease")
	}
	if err := prompts.GeneratedSync(ctx, strings.TrimSpace(cfg.PersistenceRoot)); err != nil {
		return nil, fmt.Errorf("persistence bundle: generated support: %w", err)
	}
	background, err := serverbootstrap.BuildShellManager(cfg)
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

func coreOptionsForBootstrap(req serverbootstrap.Request, rootLease *core.RootLockLease) core.Options {
	return core.Options{
		RootLease:                  rootLease,
		WorkspaceConfigLoadOptions: req.LoadOptions,
	}
}
