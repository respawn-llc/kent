package runtimewire

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	askquestion "core/server/tools"
	triggerhandofftool "core/server/tools"
	shelltool "core/server/tools/shell"
	"core/server/tools/shell/postprocess"
	"core/server/workflowruntime"
	"core/shared/config"
	"core/shared/textutil"
	"core/shared/toolspec"
	"golang.org/x/sync/semaphore"
)

type RuntimeWiring struct {
	Engine     *runtime.Engine
	AskBroker  *askquestion.AskQuestionBroker
	Background *shelltool.Manager
	LocalTools *LocalToolRegistryBinding
}

func (w *RuntimeWiring) Close() error {
	if w == nil || w.Engine == nil {
		return nil
	}
	return w.Engine.Close()
}

// RuntimeInputs describes the resolved settings and invocation overrides for an Engine.
type RuntimeInputs struct {
	launch.RuntimeSettings
	MainWorkspaceRoot                   string
	FilesystemContext                   tools.FilesystemContext
	Headless                            bool
	Client                              llm.Client
	PreparedClient                      *PreparedRuntimeClient
	ClientFactory                       RuntimeClientFactory
	ReviewerClientFactory               RuntimeClientFactory
	ProviderCapabilitiesOverride        *llm.ProviderCapabilities
	SkipContinuationAgentRoleValidation bool
}

type RuntimeDependencies struct {
	Store                         *session.Store
	EventLog                      session.MaterializedEventLog
	ConnectionResolver            *authservice.ConnectionResolver
	ConnectionRotation            *launch.ConnectionRotation
	AdmitNano                     llm.NanoAdmission
	DecisionPermits               *semaphore.Weighted
	Logger                        Logger
	Background                    *shelltool.Manager
	Context                       context.Context
	WorkspaceMembership           WorkspaceMembership
	ProjectWorkspaceContextReader runtime.ProjectWorkspaceContextReader
	SubmitSessionNaming           func(runtime.SessionNamingInput)
	OnEvent                       func(runtime.Event)
	StepLifecycle                 runtime.StepLifecycle
	LifecycleTaskFinished         func()
	RuntimeWriteAccepted          func()
	LifecycleRuntimeAbort         func(error) error
	SubmitAgentSteer              func(context.Context, runtime.AgentSteer) error
	// Inspection supplies an already materialized Workflow Execution prompt.
	WorkflowPrompt *workflowruntime.PromptContract
}

func NewRuntimeWiring(opts RuntimeInputs, deps RuntimeDependencies) (*RuntimeWiring, error) {
	store, resolver := deps.Store, deps.ConnectionResolver
	active, enabledTools := opts.ActiveSettings, opts.EnabledTools
	if strings.TrimSpace(opts.MainWorkspaceRoot) == "" {
		return nil, errors.New("Main Workspace root is required for configuration reload")
	}
	if opts.Client != nil && (opts.ClientFactory != nil || opts.PreparedClient != nil) {
		return nil, ErrRuntimeClientFactoryConflict
	}
	if resolver == nil {
		return nil, errors.New("connection resolver is required")
	}
	shellPostprocessor, err := postprocess.NewRunner(postprocess.Settings{
		PersistenceRoot: resolver.PersistenceRoot(),
		Mode:            active.Shell.PostprocessingMode,
		HookPath:        active.Shell.PostprocessHook,
	})
	if err != nil {
		return nil, fmt.Errorf("compile effective shell postprocessor: %w", err)
	}
	if deps.Context == nil {
		deps.Context = context.Background()
	}

	mainPurpose := RuntimeClientPurposeMain
	if opts.PreparedClient != nil {
		mainPurpose = RuntimeClientPurposeWorkflow
	}
	preparedConnection, err := deps.materializeConnection(opts, mainPurpose)
	if err != nil {
		return nil, err
	}
	providerCapabilities := preparedConnection.RequestCapabilities

	reviewerOptions := opts
	reviewerOptions.Client, reviewerOptions.PreparedClient = nil, nil
	if reviewerOptions.ClientFactory == nil {
		reviewerOptions.ClientFactory = opts.ReviewerClientFactory
	}
	reviewerOptions.ConnectionScope = config.ConnectionScope{Selection: active.Reviewer.Connection}
	reviewerOptions.ActiveSettings.Connection = active.Reviewer.Connection
	newReviewerConnectionClient := func(selection *config.ConnectionSelection) (llm.Client, error) {
		reviewer := reviewerOptions
		settings := &reviewer.ActiveSettings
		if err := resolver.RefreshCatalog(settings); err != nil {
			return nil, err
		}
		settings.Connection = selection
		settings.Model = active.Reviewer.Model
		settings.ThinkingLevel = active.Reviewer.ThinkingLevel
		settings.ModelVerbosity = active.Reviewer.ModelVerbosity
		settings.ModelContextWindow = active.Reviewer.ModelContextWindow
		settings.ModelCapabilities = active.Reviewer.ModelCapabilities
		settings.Timeouts.ModelRequestSeconds = active.Reviewer.TimeoutSeconds
		settings.Store = false
		prepared, err := deps.materializeConnection(reviewer, RuntimeClientPurposeReviewer)
		if err != nil {
			return nil, err
		}
		return prepared.Client, nil
	}
	newReviewerClient := func() (llm.Client, error) {
		return newReviewerConnectionClient(active.Reviewer.Connection)
	}
	var reviewerConnectionID *config.ConnectionID
	if active.Reviewer.Connection != nil {
		reviewerConnectionID, err = active.Reviewer.Connection.ConcreteID()
		if err != nil {
			return nil, err
		}
	}

	var reviewerClient llm.Client
	if strings.ToLower(strings.TrimSpace(active.Reviewer.Frequency)) != "off" {
		reviewerClient, err = newReviewerClient()
		if err != nil {
			return nil, err
		}
	}

	modelCapabilities := lockedModelCapabilitiesForConfig(active.Model, active.ModelCapabilities, providerCapabilities, opts.Source.Sources, "model_capabilities.supports_reasoning_effort", "model_capabilities.supports_vision_inputs")
	var eng *runtime.Engine
	localTools, askBroker, background, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{
		WorkspaceMembership:    deps.WorkspaceMembership,
		FilesystemContext:      opts.FilesystemContext,
		OwnerSessionID:         store.Meta().SessionID,
		Enabled:                enabledTools,
		MinimumExecToBgTime:    time.Duration(active.MinimumExecToBgSeconds) * time.Second,
		ShellOutputMaxChars:    active.ShellOutputMaxChars,
		ModelContextWindow:     active.ModelContextWindow,
		EstimateText:           func(text string) int { return eng.EstimateText(text) },
		AllowNonCwdEdits:       active.AllowNonCwdEdits,
		RawImageOriginalDetail: func() bool { return eng.RawImageOriginalDetail() },
		SupportsVision: func() bool {
			if locked := store.Meta().Locked; locked != nil {
				return llm.LockedContractSupportsVisionInputs(locked, active.Model)
			}
			return modelCapabilities.SupportsVisionInputs
		},
		SupportsDocuments:        func() bool { return eng.SupportsDocumentInputs() },
		Logger:                   deps.Logger,
		Background:               deps.Background,
		ShellPostprocessor:       shellPostprocessor,
		GlobalConfigDir:          resolver.PersistenceRoot(),
		Debug:                    active.Debug,
		TriggerHandoffController: func() triggerhandofftool.TriggerHandoffController { return eng },
		QuestionsEnabledGetter: func() bool {
			if eng == nil {
				return true
			}
			return eng.QuestionsEnabled()
		},
	})
	if err != nil {
		return nil, err
	}
	toolRegistry := localTools.registry
	promptReloader := launchPromptFacingSnapshotReloader{
		store:                               store,
		localTools:                          localTools,
		mainWorkspaceRoot:                   opts.MainWorkspaceRoot,
		loadWorkspace:                       resolver.LoadWorkspace,
		skipContinuationAgentRoleValidation: opts.SkipContinuationAgentRoleValidation,
		required:                            append([]toolspec.ID(nil), opts.RequiredTools...),
	}
	var namingConfig *runtime.SessionNamingConfig
	meta := store.Meta()
	if deps.SubmitSessionNaming != nil && meta.Name == nil &&
		(meta.ModelRequestCount == 0 || strings.TrimSpace(meta.FirstPromptPreview) != "") {
		// Capture stays bounded independently of settings, which can change on
		// Worktree enter/leave before the first Step. The consumer budgets again.
		namingConfig = &runtime.SessionNamingConfig{MaxInputRunes: 10_000, Submit: deps.SubmitSessionNaming}
		if strings.TrimSpace(meta.FirstPromptPreview) != "" {
			namingConfig.ResumeTask = textutil.Value(meta.FirstPromptPreview)
		}
	}
	decisionTarget, err := llm.ResolveDecisionTarget(config.App{Settings: active, Source: opts.Source})
	if err != nil {
		return nil, err
	}
	var decision *runtime.CompactionDecision
	if decisionTarget != nil {
		if deps.DecisionPermits == nil {
			return nil, errors.New("Decision request capacity is required")
		}
		usageObserver := connectionUsageObserver(deps.Context, deps.ConnectionRotation, decisionTarget.ID)
		timeout := time.Duration(active.Timeouts.ModelRequestSeconds) * time.Second
		decision = &runtime.CompactionDecision{Target: *decisionTarget, Permits: deps.DecisionPermits, Request: func(ctx context.Context, batch llm.DecisionBatch, dispatch func([]byte) error) (llm.DecisionResult, error) {
			def, auth, err := resolver.ResolveDecision(ctx, decisionTarget.ID)
			if err != nil {
				return llm.DecisionResult{}, err
			}
			return llm.RequestDecision(ctx, def, decisionTarget.Model, auth, timeout, batch, dispatch, usageObserver)
		}}
		if decisionTarget.NanoFallback && active.Nano != nil && deps.AdmitNano != nil {
			decision.Nano = llm.BindNanoDecision(active, deps.AdmitNano)
		}
	}
	recoverWebP := sessionWebPRecovery(deps.Context, func() (tools.FileAccessPolicyConfig, error) {
		return tools.FileAccessPolicyConfig{
			Context:               opts.FilesystemContext,
			Permissions:           tools.NewWorkspacePermissions(workspaceRootLookup(deps.WorkspaceMembership, active.Debug)),
			AllowOutsideWorkspace: active.AllowNonCwdEdits,
		}, nil
	})
	eng, err = runtime.New(store, deps.EventLog, preparedConnection.Client, toolRegistry, runtime.Config{
		WebPRecovery:                    recoverWebP,
		Decision:                        decision,
		InitialConnection:               preparedConnection,
		ResolveConnection:               deps.connectionMaterializer(opts, mainPurpose),
		SessionNaming:                   namingConfig,
		Model:                           active.Model,
		Debug:                           active.Debug,
		Temperature:                     1,
		MaxTokens:                       0,
		ThinkingLevel:                   active.ThinkingLevel,
		SupportedThinkingValues:         launch.SupportedChatThinkingValues(active.Model, active.ThinkingLevel),
		ModelCapabilities:               &modelCapabilities,
		FastModeEnabled:                 active.PriorityRequestMode,
		WebSearchMode:                   active.WebSearch,
		PromptFacingSnapshotReloader:    promptReloader,
		EnabledTools:                    enabledTools,
		SkillPolicy:                     config.ResolveSkillPolicy(active),
		SubagentCatalog:                 config.App{Settings: active, Source: opts.Source},
		SystemPromptFile:                active.SystemPromptFile,
		RefreshToolRegistry:             localTools.ReplaceEnabledTools,
		AutoCompactTokenLimit:           active.ContextCompactionThresholdTokens,
		PreSubmitCompactionLeadTokens:   active.PreSubmitCompactionLeadTokens,
		ContextWindowTokens:             active.ModelContextWindow,
		EffectiveContextWindowPercent:   95,
		LocalCompactionCarryoverLimit:   20_000,
		CompactionMode:                  string(active.CompactionMode),
		IdleResumeReminderSeconds:       config.ResolveIdleResumeReminderSeconds(active),
		CacheWarningMode:                active.CacheWarningMode,
		AutoCompactionEnabled:           textutil.Value(opts.AutoCompactionEnabled),
		QuestionsEnabled:                textutil.Value(opts.QuestionsEnabled),
		HeadlessMode:                    opts.Headless,
		ToolPreambles:                   active.ToolPreambles,
		WorkflowPrompt:                  deps.WorkflowPrompt,
		ProjectWorkspaceContextReader:   deps.ProjectWorkspaceContextReader,
		BackgroundShellManager:          background,
		TranscriptWorkingDir:            opts.FilesystemContext.Access.WorkingDirectory.LexicalPath,
		GlobalConfigDir:                 resolver.PersistenceRoot(),
		WorkflowPreCompactionTokenLimit: config.ResolveWorkflowPreCompactionTokens(active),
		Reviewer: runtime.ReviewerConfig{
			Frequency:          active.Reviewer.Frequency,
			Model:              active.Reviewer.Model,
			ThinkingLevel:      active.Reviewer.ThinkingLevel,
			ModelCapabilities:  lockedModelCapabilitiesForConfig(active.Reviewer.Model, active.Reviewer.ModelCapabilities, llm.ProviderCapabilities{}, opts.Source.Sources, "reviewer.model_capabilities.supports_reasoning_effort", "reviewer.model_capabilities.supports_vision_inputs"),
			SystemPromptFile:   active.Reviewer.SystemPromptFile,
			VerboseOutput:      active.Reviewer.VerboseOutput,
			Client:             reviewerClient,
			ClientFactory:      newReviewerClient,
			ConnectionID:       reviewerConnectionID,
			ResolveConnection:  deps.connectionMaterializer(reviewerOptions, RuntimeClientPurposeReviewer),
			InheritsConnection: !opts.Source.Sources["reviewer.connection"].Declares("reviewer.connection"),
			ConnectionClientFactory: func(id config.ConnectionID) (llm.Client, error) {
				return newReviewerConnectionClient(config.SingleConnection(id))
			},
		},
		OnEvent:               deps.OnEvent,
		StepLifecycle:         deps.StepLifecycle,
		LifecycleTaskFinished: deps.LifecycleTaskFinished,
		RuntimeWriteAccepted:  deps.RuntimeWriteAccepted,
		LifecycleRuntimeAbort: deps.LifecycleRuntimeAbort,
		SubmitAgentSteer:      deps.SubmitAgentSteer,
	})
	if err != nil {
		return nil, err
	}
	return &RuntimeWiring{
		Engine:     eng,
		AskBroker:  askBroker,
		Background: background,
		LocalTools: localTools,
	}, nil
}

type launchPromptFacingSnapshotReloader struct {
	store                               *session.Store
	localTools                          *LocalToolRegistryBinding
	mainWorkspaceRoot                   string
	skipContinuationAgentRoleValidation bool
	loadWorkspace                       config.WorkspaceLoader
	required                            []toolspec.ID
}

func (r launchPromptFacingSnapshotReloader) ReloadPromptFacingSnapshotConfig(context.Context, string) (runtime.PromptFacingSnapshotConfig, error) {
	workingDirectory := r.localTools.FilesystemContext().Access.WorkingDirectory.LexicalPath
	app, err := r.loadWorkspace(workingDirectory, r.mainWorkspaceRoot, config.LoadOptions{})
	if err != nil {
		return runtime.PromptFacingSnapshotConfig{}, err
	}
	return launch.ResolvePromptFacingSnapshotConfig(app, r.store, r.skipContinuationAgentRoleValidation, r.required)
}

func lockedModelCapabilitiesForConfig(model string, override config.ModelCapabilitiesOverride, provider llm.ProviderCapabilities, sources map[string]config.Origin, reasoningKey string, visionKey string) session.LockedModelCapabilities {
	locked := llm.LockedModelCapabilitiesForModel(model, provider)
	reasoningConfigured := inheritedModelCapabilitySourceConfigured(sources, reasoningKey)
	visionConfigured := inheritedModelCapabilitySourceConfigured(sources, visionKey)
	if reasoningConfigured || override.SupportsReasoningEffort {
		locked.SupportsReasoningEffort = override.SupportsReasoningEffort
	}
	if visionConfigured || override.SupportsVisionInputs {
		locked.SupportsVisionInputs = override.SupportsVisionInputs
	}
	return locked
}

func inheritedModelCapabilitySourceConfigured(sources map[string]config.Origin, key string) bool {
	if modelCapabilitySourceConfigured(sources, key) {
		return true
	}
	switch key {
	case "reviewer.model_capabilities.supports_reasoning_effort":
		return modelCapabilitySourceConfigured(sources, "model_capabilities.supports_reasoning_effort")
	case "reviewer.model_capabilities.supports_vision_inputs":
		return modelCapabilitySourceConfigured(sources, "model_capabilities.supports_vision_inputs")
	default:
		return false
	}
}

func modelCapabilitySourceConfigured(sources map[string]config.Origin, key string) bool {
	return sources[key].Configured()
}

func boolRef(v bool) *bool { return &v }
