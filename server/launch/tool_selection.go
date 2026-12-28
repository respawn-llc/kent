package launch

import (
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/runtimeids"
)

func ApplyRetainedToolSelection(app config.App, meta session.Meta) (config.App, error) {
	if meta.RetainedToolSelection == nil {
		return app, nil
	}
	id, err := runtimeids.ParseSessionID(meta.SessionID)
	if err != nil {
		return config.App{}, err
	}
	origin := config.Origin{Kind: config.SourceSession, Property: config.PropertyAddress{Key: "tools"}, RetainedSessionID: &id}
	app.Settings, app.Source.Sources = config.OverlayToolSelection(app.Settings, app.Source.Sources, meta.RetainedToolSelection.Tools, origin)
	return app, nil
}

func retainedPreparedToolTargets(prepared PreparedRunPromptOverrides, meta session.Meta) (PreparedRunPromptOverrides, error) {
	if meta.RetainedToolSelection == nil {
		return prepared, nil
	}
	var err error
	prepared.overrideConfig, err = ApplyRetainedToolSelection(prepared.overrideConfig, meta)
	if err != nil {
		return PreparedRunPromptOverrides{}, err
	}
	prepared.target, err = retainedToolTarget(prepared.target, meta)
	if err != nil {
		return PreparedRunPromptOverrides{}, err
	}
	return prepared, nil
}

func retainedToolTarget(target PreparedBaseTarget, meta session.Meta) (PreparedBaseTarget, error) {
	app, err := ApplyRetainedToolSelection(config.App{Settings: target.Settings, Source: target.Source}, meta)
	if err != nil {
		return PreparedBaseTarget{}, err
	}
	target.Settings, target.Source = app.Settings, app.Source
	target.EnabledTools, err = ActiveToolIDsForPlan(app.Settings, app.Source, meta.Locked)
	return target, err
}
