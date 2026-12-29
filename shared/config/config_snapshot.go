package config

import (
	"maps"

	"core/shared/textutil"
)

// CloneForAgent isolates mutable Agent overrides. Process settings, provider
// definitions and declaration evidence are shared read-only across Agents.
func (s Settings) CloneForAgent() Settings {
	s.PreSubmitCompactionLeadTokens = textutil.Pointer(s.PreSubmitCompactionLeadTokens)
	s.Shell.PostprocessHook = textutil.Pointer(s.Shell.PostprocessHook)
	s.SystemPromptFile = textutil.Pointer(s.SystemPromptFile)
	s.Reviewer.SystemPromptFile = textutil.Pointer(s.Reviewer.SystemPromptFile)
	s.EnabledTools = maps.Clone(s.EnabledTools)
	s.SkillToggles = maps.Clone(s.SkillToggles)
	s.Subagents = maps.Clone(s.Subagents)
	for name, role := range s.Subagents {
		role.Settings = role.Settings.CloneForAgent()
		role.Sources = maps.Clone(role.Sources)
		s.Subagents[name] = role
	}
	return s
}

// NewInputApp captures settings declared together as typed inputs.
func NewInputApp(root, workspace string, settings Settings, source SourceReport) App {
	baseDir, err := resolveWorktreeBaseDir(root, settings.Worktrees.BaseDir)
	if err != nil {
		panic(err)
	}
	settings.Worktrees.BaseDir = baseDir
	InheritReviewerSettings(&settings, source.Sources)
	return App{AppName: DefaultAppName, PersistenceRoot: root, WorkspaceRoot: workspace, Settings: settings, Source: source}
}

type WorkspaceLoader func(sharedRoot, mainRoot string, options LoadOptions) (App, error)

type Loaders struct {
	Workspace WorkspaceLoader
	Global    func(options LoadOptions) (App, error)
}

func (l Loaders) LoadWorkspace(sharedRoot, mainRoot string, options LoadOptions) (App, error) {
	if l.Workspace != nil {
		return l.Workspace(sharedRoot, mainRoot, options)
	}
	return Load(sharedRoot, mainRoot, options)
}

func (l Loaders) LoadGlobal(options LoadOptions) (App, error) {
	if l.Global != nil {
		return l.Global(options)
	}
	return LoadGlobal(options)
}

// ApplyLoadOptionsToSnapshot applies request-scoped CLI-equivalent overrides
// to an already loaded application configuration. It performs no filesystem or
// environment reads, so callers can keep one immutable config snapshot across
// validation and materialization.
func ApplyLoadOptionsToSnapshot(app App, opts LoadOptions) (App, error) {
	sources := cloneSourceMapOrDefault(app.Source.Sources)
	state := settingsState{
		Settings:        app.Settings,
		PersistenceRoot: app.PersistenceRoot,
	}
	if err := configRegistry.applyCLI(opts, &state, sources); err != nil {
		return App{}, err
	}
	InheritReviewerSettings(&state.Settings, sources)
	if err := configRegistry.validate(state, sources, resolvedContextConstraints(state.Settings)); err != nil {
		return App{}, err
	}
	next := app
	next.Settings = state.Settings
	next.Source.Sources = sources
	return next, nil
}
