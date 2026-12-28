package sessionruntime

import (
	"context"
	"errors"
	"maps"
	"os"
	"strings"

	"core/server/agentruntime"
	"core/server/launch"
	"core/server/runlog"
	"core/server/runtimewire"
	"core/server/sessionstore"
	shelltool "core/server/tools/shell"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptdiag"
)

type AgentRuntimePlanOptions struct {
	runtimewire.RuntimeInputs
	OnEvent                  func(runtime.Event)
	OnLoggingFailure         func(string)
	StartLogLines            []string
	RecoveredWarningProvider func() (string, bool, error)
	AgentSelection           *session.ChatSettingsState
	ExplicitToolSelection    *config.ToolSelection
}

type AgentRuntimePlan struct {
	options AgentRuntimePlanOptions
}

func NewAgentRuntimePlan(options AgentRuntimePlanOptions) (AgentRuntimePlan, error) {
	if strings.TrimSpace(options.MainWorkspaceRoot) == "" {
		return AgentRuntimePlan{}, errors.New("Main Workspace root is required")
	}
	if err := options.ValidateSessionSettings(); err != nil {
		return AgentRuntimePlan{}, err
	}
	if strings.TrimSpace(options.FilesystemContext.Access.WorkingDirectory.LexicalPath) == "" ||
		strings.TrimSpace(options.FilesystemContext.Access.WorkingDirectory.RealPath) == "" ||
		strings.TrimSpace(options.FilesystemContext.Access.ExecutionTargetRoot.LexicalPath) == "" ||
		strings.TrimSpace(options.FilesystemContext.Access.ExecutionTargetRoot.RealPath) == "" {
		return AgentRuntimePlan{}, errors.New("agent runtime filesystem context is required")
	}
	options.Settings = options.Settings.CloneForAgent()
	options.ExplicitToolSelection = config.CloneToolSelection(options.ExplicitToolSelection)
	options.EnabledTools = append([]toolspec.ID(nil), options.EnabledTools...)
	options.RequiredTools = append([]toolspec.ID(nil), options.RequiredTools...)
	options.Sources = maps.Clone(options.Sources)
	options.StartLogLines = append([]string(nil), options.StartLogLines...)
	options.FilesystemContext = options.FilesystemContext.Clone()
	options.QuestionsEnabled = textutil.Pointer(options.QuestionsEnabled)
	options.AutoCompactionEnabled = textutil.Pointer(options.AutoCompactionEnabled)
	if options.AgentSelection != nil {
		selection := *options.AgentSelection
		selection.AgentRole = textutil.Pointer(selection.AgentRole)
		options.AgentSelection = &selection
	}
	if options.ProviderCapabilitiesOverride != nil {
		value := *options.ProviderCapabilitiesOverride
		options.ProviderCapabilitiesOverride = &value
	}
	return AgentRuntimePlan{options: options}, nil
}

func (a *Authority) materializeRuntimeStore(descriptor session.SessionDescriptor) (*session.Store, error) {
	if a.options.ConnectionResolver == nil {
		return nil, errors.New("authority connection resolver is required")
	}
	return session.MaterializeSessionDescriptor(a.options.ConnectionResolver.PersistenceRoot(), descriptor, a.options.StoreOptions...)
}

func (a *Authority) buildAgentResource(
	ctx context.Context,
	descriptor session.SessionDescriptor,
	plan *AgentRuntimePlan,
	admittedStore *session.Store,
) (*agentResource, error) {
	sessionID := descriptor.SessionID()
	if admittedStore == nil {
		var err error
		admittedStore, err = a.materializeRuntimeStore(descriptor)
		if err != nil {
			return nil, err
		}
	}
	store := admittedStore
	if err := store.EnsureDurable(); err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, ErrAgentRuntimePlanRequired
	}
	adopted, err := store.AdoptToolSelection(plan.options.ExplicitToolSelection)
	if err != nil {
		return nil, err
	}
	// An Agent change clears the previous locked tool contract.
	if selection := plan.options.AgentSelection; selection != nil {
		if _, err := store.CommitChatSettingsState(*selection); err != nil {
			return nil, err
		}
	}
	if meta := store.Meta(); meta.RetainedToolSelection != nil {
		effective := config.App{Settings: plan.options.Settings, Source: config.SourceReport{Sources: plan.options.Sources}}
		if adopted {
			selection := plan.options.ExplicitToolSelection
			effective.Settings, effective.Source.Sources = config.OverlayToolSelection(effective.Settings, effective.Source.Sources, selection.Tools, selection.Origin)
		} else {
			effective, err = launch.ApplyRetainedToolSelection(effective, meta)
			if err != nil {
				return nil, err
			}
		}
		copiedPlan := *plan
		copiedPlan.options.Settings, copiedPlan.options.Sources = effective.Settings, effective.Source.Sources
		copiedPlan.options.EnabledTools, err = launch.ActiveToolIDsForPlan(effective.Settings, effective.Source, meta.Locked)
		if err != nil {
			return nil, err
		}
		required := launch.WithRequiredRunPromptTools(launch.SessionPlan{ActiveSettings: copiedPlan.options.Settings, EnabledTools: copiedPlan.options.EnabledTools}, copiedPlan.options.RequiredTools)
		copiedPlan.options.Settings, copiedPlan.options.EnabledTools = required.ActiveSettings, required.EnabledTools
		if required.QuestionsEnabled {
			copiedPlan.options.QuestionsEnabled = textutil.Value(true)
		}
		plan = &copiedPlan
	}
	if err := appendRecoveredWarning(store, plan.options.RecoveredWarningProvider); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.nextResource++
	generation := a.nextResource
	if generation == 0 {
		a.mu.Unlock()
		panic("session runtime resource generation overflow")
	}
	a.mu.Unlock()
	ref := runtimeids.NewSessionResourceRef(sessionID, generation)
	resourceContext, cancel := context.WithCancel(context.Background())
	resource := &agentResource{
		authority:          a,
		ref:                ref,
		ctx:                resourceContext,
		cancel:             cancel,
		changed:            make(chan struct{}),
		pendingWorkChanged: make(chan struct{}, 1),
		state:              AgentResourceBuilding,
		store:              store,
	}
	logger, err := runlog.NewRunLogger(store.Dir(), func(message string) {
		if plan.options.OnLoggingFailure != nil {
			plan.options.OnLoggingFailure(message)
		}
	}, a.options.OpenRunLog)
	if err != nil {
		cancel()
		return nil, err
	}
	for _, line := range plan.options.StartLogLines {
		logger.Logf("%s", line)
	}
	wiring, err := a.newRuntimeWiringFromPlan(ctx, resource, store, logger, *plan)
	if err != nil {
		cancel()
		err = errors.Join(err, logger.Close())
		return nil, err
	}
	if wiring == nil || wiring.Engine == nil {
		cancel()
		_ = logger.Close()
		return nil, errors.New("agent runtime factory returned no engine")
	}
	resource.mu.Lock()
	resource.engine = wiring.Engine
	resource.logger = logger
	resource.localTools = wiring.LocalTools
	resource.askBroker = wiring.AskBroker
	resource.backgroundLimit = plan.options.Settings.ShellOutputMaxChars
	resource.backgroundMode = shelltool.NormalizeBackgroundOutputMode(string(plan.options.Settings.BGShellsOutput))
	resource.close = func() error {
		return errors.Join(wiring.Close(), logger.Close())
	}
	resource.state = AgentResourceReady
	resource.signalLocked()
	resource.mu.Unlock()
	return resource, nil
}

func (a *Authority) newRuntimeWiringFromPlan(ctx context.Context, resource *agentResource, store *session.Store, logger *runlog.RunLogger, plan AgentRuntimePlan) (*runtimewire.RuntimeWiring, error) {
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		return nil, err
	}
	options := plan.options
	inputs := options.RuntimeInputs
	inputs.Sources = maps.Clone(inputs.Sources)
	if err := a.options.ConnectionResolver.RefreshCatalog(&inputs.Settings); err != nil {
		return nil, err
	}
	replacement, err := a.options.ConnectionRotation.BindPreparedSessionConnection(ctx, store, &inputs.Settings, inputs.Sources, inputs.ConnectionScope)
	if err != nil {
		return nil, err
	}
	deps := runtimewire.RuntimeDependencies{
		Store:              store,
		EventLog:           eventLog,
		ConnectionResolver: a.options.ConnectionResolver,
		ConnectionRotation: a.options.ConnectionRotation,
		Logger:             logger,
		Background:         a.options.Background,
		SubmitSessionNaming: func(input runtime.SessionNamingInput) {
			resource.mu.Lock()
			localTools := resource.localTools
			resource.mu.Unlock()
			a.options.SubmitSessionNaming(resource.ref.SessionID(), localTools.FilesystemContext().Access.ExecutionTargetRoot.RealPath, input)
		},
		WorkspaceMembership:           a.options.WorkspaceMembership,
		ProjectWorkspaceContextReader: a.options.ProjectWorkspaceContextReader,
		Context:                       resource.ctx,
		StepLifecycle:                 resource.onStepLifecycle,
		RuntimeWriteAccepted:          resource.acceptRuntimeWrite,
		LifecycleTaskFinished: func() {
			resource.mu.Lock()
			resource.signalLocked()
			resource.mu.Unlock()
		},
		LifecycleRuntimeAbort: func() error {
			return a.retireExactResource(context.Background(), resource, runtime.QueuedUserMessageFailureClosing)
		},
		SubmitAgentSteer: func(ctx context.Context, steer runtime.AgentSteer) error {
			descriptor, err := session.NewOpenSessionDescriptor(resource.ref.SessionID())
			if err != nil {
				return err
			}
			return a.RunCurrentTurn(ctx, descriptor, func(commit func() (bool, error)) (bool, error) {
				return commit()
			}, func(ctx context.Context, engine *runtime.Engine, accept runtime.CommandAcceptance) error {
				_, err := engine.QueueAgentSteer(ctx, steer, accept)
				return err
			})
		},
		OnEvent: func(event runtime.Event) {
			if event.Kind == runtime.EventPendingWorkChanged {
				select {
				case resource.pendingWorkChanged <- struct{}{}:
				default:
				}
			}
			logger.Logf("%s", runlog.FormatRuntimeEvent(event))
			if transcriptdiag.Enabled(inputs.Settings.Debug, os.Getenv) {
				logger.Logf("%s", runlog.FormatTranscriptRuntimeEventDiagnostic(resource.ref.SessionID().String(), event))
			}
			if a.options.EventFeed != nil {
				a.options.EventFeed(resource.ref, event)
			}
			if options.OnEvent != nil {
				options.OnEvent(event)
			}
			resource.publishObservedEvent(event)
		},
	}
	if a.options.SubmitSessionNaming == nil {
		deps.SubmitSessionNaming = nil
	}
	wiring, err := runtimewire.NewRuntimeWiring(inputs, deps)
	if err != nil {
		return nil, err
	}
	if replacement != nil {
		if err := wiring.Engine.PrepareConnectionReplacement(*replacement); err != nil {
			_ = wiring.Close()
			return nil, err
		}
	}
	return wiring, nil
}
