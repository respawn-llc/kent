package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"core/prompts"
	"core/server/attentionnotify"
	"core/server/authservice"
	serverbootstrap "core/server/bootstrap"
	"core/server/capabilityfacts"
	"core/server/chatcontext"
	"core/server/chatmutation"
	"core/server/launch"
	"core/server/metadata"
	"core/server/nano"

	"core/server/agentruntime"
	"core/server/processview"
	"core/server/projectview"
	"core/server/promptcontrol"
	"core/server/registry"
	"core/server/runtimecontrol"
	"core/server/runtimewire"
	"core/server/serverstatus"
	"core/server/sessionlaunch"
	"core/server/sessionnaming"
	"core/server/sessionruntime"
	"core/server/sessionservice"
	"core/server/sessionview"
	"core/server/sleepguard"
	"core/server/speechservice"
	shelltool "core/server/tools/shell"
	"core/server/workflow"
	"core/server/workflowattention"
	"core/server/workflowexecution"
	"core/server/workflowrunner"
	"core/server/workflowstore"
	"core/server/workflowsvc"
	"core/server/workflowview"
	"core/server/worktreeservice"
	"core/shared/clientui"
	"core/shared/config"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/workflowcontract"
)

func New(cfg config.App, authSupport serverbootstrap.AuthSupport, background *shelltool.Manager) (*Core, error) {
	return NewWithContext(context.Background(), cfg, authSupport, background)
}

func NewWithContext(ctx context.Context, cfg config.App, authSupport serverbootstrap.AuthSupport, background *shelltool.Manager) (*Core, error) {
	return NewWithContextOptions(ctx, cfg, authSupport, background, Options{})
}

type Options struct {
	MetadataStore              *metadata.Store
	RuntimeClientFactory       runtimewire.RuntimeClientFactory
	RootLease                  *RootLockLease
	WorkspaceConfigLoadOptions config.LoadOptions
}

func NewWithContextOptions(ctx context.Context, cfg config.App, authSupport serverbootstrap.AuthSupport, background *shelltool.Manager, opts Options) (*Core, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rootLease := opts.RootLease
	ownsIncomingRootLease := rootLease != nil
	if rootLease == nil {
		var err error
		rootLease, err = AcquireRootLock(cfg.PersistenceRoot)
		if err != nil {
			return nil, fmt.Errorf("persistence bundle: root lock: %w", err)
		}
	}
	closeRootLeaseOnFailure := func() {
		if !ownsIncomingRootLease {
			_ = rootLease.Close()
		}
	}
	if _, err := prompts.GeneratedSync(ctx, prompts.GeneratedSyncOptions{ConfigRoot: strings.TrimSpace(cfg.PersistenceRoot)}); err != nil {
		closeRootLeaseOnFailure()
		return nil, fmt.Errorf("persistence bundle: generated support: %w", err)
	}
	metadataStore := opts.MetadataStore
	if metadataStore != nil && metadataStore.PersistenceRoot() != cfg.PersistenceRoot {
		closeRootLeaseOnFailure()
		return nil, errors.New("supplied metadata store belongs to a different persistence root")
	}
	if metadataStore == nil {
		var err error
		metadataStore, err = metadata.Open(cfg.PersistenceRoot)
		if err != nil {
			closeRootLeaseOnFailure()
			return nil, fmt.Errorf("persistence bundle: metadata store: %w", err)
		}
	}
	workspaceConfigResolver := chatcontext.NewFixedRootWorkspaceResolver(metadataStore, cfg.WorkspaceRoot, opts.WorkspaceConfigLoadOptions)
	if err := validateAuthBundleSupport(authSupport); err != nil {
		closeRootLeaseOnFailure()
		_ = metadataStore.Close()
		return nil, err
	}
	if err := validateRuntimeBundleSupport(background); err != nil {
		closeRootLeaseOnFailure()
		_ = metadataStore.Close()
		return nil, err
	}
	storeOptions := metadataStore.AuthoritativeSessionStoreOptions()
	attentionBroker := attentionnotify.NewBroker()
	runtimeRegistry := registry.NewRuntimeRegistry(metadataStore).WithAttentionNotifications(attentionBroker, metadataStore.ResolveSessionNavigationBinding)
	runtimeRegistry.WithTranscriptContractViolationPanic(cfg.Settings.Debug)
	var workflowController *workflowexecution.CurrentNodeController
	connectionRotation := launch.NewConnectionRotation(metadataStore, time.Duration(cfg.Settings.ConnectionUsageFallbackSeconds)*time.Second)
	connections := authservice.NewConnectionResolver(cfg.PersistenceRoot, authSupport.AuthManager, authSupport.Environment)
	nanoInference, err := nano.NewService(cfg.Settings.NanoConcurrency, connectionRotation, connections, opts.RuntimeClientFactory)
	if err != nil {
		closeRootLeaseOnFailure()
		_ = metadataStore.Close()
		return nil, err
	}
	var namingConsumer *sessionnaming.Service
	runtimeAuthority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		SubmitSessionNaming: func(id runtimeids.SessionID, root string, input runtime.SessionNamingInput) {
			namingConsumer.Submit(id, root, input)
		},
		RecordUsage:                   connectionRotation.RecordUsage,
		ConnectionRotation:            connectionRotation,
		Environment:                   authSupport.Environment,
		WorkspaceMembership:           metadataStore,
		ProjectWorkspaceContextReader: metadataStore,
		Debug:                         cfg.Settings.Debug,
		PersistenceRoot:               cfg.PersistenceRoot,
		AuthManager:                   authSupport.AuthManager,
		Background:                    background,
		StoreOptions:                  storeOptions,
		PromptFeed:                    runtimeRegistry,
		EventFeed: func(resource runtimeids.SessionResourceRef, event runtime.Event) {
			if err := runtimeRegistry.PublishAuthorityRuntimeEvent(resource, event); err != nil {
				if cfg.Settings.Debug {
					panic(fmt.Sprintf("publish runtime event for session resource %v: %v", resource, err))
				}
				fmt.Fprintf(os.Stderr, "publish runtime event for session resource %v: %v\n", resource, err)
			}
		},
		ResourceLifecycle: runtimeRegistry,
		StepLifecycle:     authorityStepLifecycle{registry: runtimeRegistry},
	})
	sleepManager, sleepErr := sleepguard.NewManager(cfg.Settings.PreventSleep, func(err error) {
		if publishErr := runtimeRegistry.PublishRuntimeEventToAll(runtime.Event{
			Kind:  runtime.EventSleepGuardFailed,
			Error: err.Error(),
		}); publishErr != nil {
			if cfg.Settings.Debug {
				panic(fmt.Sprintf("publish sleep-guard runtime event: %v", publishErr))
			}
			fmt.Fprintf(os.Stderr, "publish sleep-guard runtime event: %v\n", publishErr)
		}
	})
	if sleepErr != nil {
		fmt.Fprintf(os.Stderr, "sleepguard: always-mode acquire failed at startup: %v\n", sleepErr)
	}
	if observer := sleepManager.RuntimeActiveObserver(); observer != nil {
		runtimeRegistry.SetSleepObserver(observer)
	}
	projectService, err := projectview.NewMetadataService(metadataStore)
	if err != nil {
		closeRootLeaseOnFailure()
		_ = metadataStore.Close()
		return nil, fmt.Errorf("projects bundle: metadata service: %w", err)
	}
	capabilityFactsService := capabilityfacts.NewService(capabilityfacts.Options{Config: cfg})
	askService := promptcontrol.NewAskViewService(runtimeRegistry, metadataStore)
	approvalService := promptcontrol.NewApprovalViewService(runtimeRegistry, metadataStore)
	processService := processview.NewProcessViewService(background, metadataStore)
	background.SetBackgroundListChangeHandler(processService.BackgroundListChanged)
	sessionRuntimeAPI := sessionruntime.NewAPI(metadataStore, runtimeAuthority, sessionruntime.APIOptions{
		RuntimeClientFactory:   opts.RuntimeClientFactory,
		ManagedWorktreeBaseDir: cfg.Settings.Worktrees.BaseDir,
		RecoveredWarningProvider: func() (string, bool, error) {
			nonEmpty, err := prompts.RecoveredRootNonEmptyFor(cfg.PersistenceRoot)
			if err != nil {
				return "", false, err
			}
			if !nonEmpty {
				return "", false, nil
			}
			warning, warnErr := prompts.RecoveredWarningFor(cfg.PersistenceRoot)
			if warnErr != nil {
				return "", false, warnErr
			}
			return warning, true, nil
		},
	})
	projectService.WithRuntimeAuthority(runtimeAuthority)
	promptControlService := promptcontrol.NewPromptControlService(
		authorityPromptResponder{authority: runtimeAuthority},
		metadataStore,
		metadataStore,
	)
	runtimeRegistry.WithExecutionTargetResolver(metadataStore.ResolveOptionalSessionExecutionTarget)
	runtimeRegistry.WithBackgroundProcessSnapshots(background.List)
	runtimeControlService := runtimecontrol.NewService(runtimeAuthority, metadataStore).
		WithSessionSettingFeedbackPublisher(runtimeRegistry).
		WithPromptHistoryStore(metadataStore).
		WithWorkflowTaskSessionResolver(metadataStore).
		WithPersistedSessionResolver(metadataStore).
		WithLiveWatchPromptSources(runtimeRegistry, runtimeRegistry)
	runtimeControlService.WithPromptCommandResolver(promptCommandRuntimeResolver{
		effectiveWorkspace: promptCommandEffectiveWorkspaceResolver{
			persistenceRoot: cfg.PersistenceRoot,
		},
		metadataStore: metadataStore,
	})
	gitInspector := worktree.NewGitInspector(nil)
	sessionWorkspaceRetargeter := sessionservice.NewSessionWorkspaceRetargeter(metadataStore, runtimeAuthority, runtimeRegistry, background)
	worktreeService := worktree.NewService(metadataStore, gitInspector, runtimeAuthority, runtimeRegistry, background, worktree.ServiceOptions{
		PersistenceRoot:               cfg.PersistenceRoot,
		BaseDir:                       cfg.Settings.Worktrees.BaseDir,
		SessionRetargeter:             sessionWorkspaceRetargeter,
		RuntimeActivitySnapshotReader: runtimeRegistry,
		ResolveSetup: func(sourceWorkspaceRoot string) (config.WorktreeSettings, error) {
			return config.LoadWorktreeSetupSettings(sourceWorkspaceRoot, cfg.PersistenceRoot)
		},
	})
	projectViews := projectService
	speechService := speech.NewService(cfg.PersistenceRoot, connectionRotation, connections)
	authBootstrapService := authSupport.Connections
	authStatusService := authservice.NewStatusService(connections, metadataStore)
	updateStatusService := serverstatus.NewUpdateStatusService(config.Version, cfg.Settings.Debug)
	serverStatusService := serverstatus.NewServerStatusService(cfg, updateStatusService)
	sessionViewService := sessionview.NewService(metadataStore, runtimeRegistry, metadataStore, metadataStore).
		WithPromptHistoryReader(metadataStore).
		WithChatContextWorkspaceResolver(workspaceConfigResolver).
		WithCacheWarningMode(cfg.Settings.CacheWarningMode)
	sessionLifecycleService := sessionservice.NewGlobalSessionLifecycleService(cfg.PersistenceRoot, runtimeAuthority, metadataStore).
		WithConnectionRotation(connectionRotation).
		WithDebugMode(cfg.Settings.Debug).
		WithWorkspaceRetargeter(sessionWorkspaceRetargeter).
		WithNavigationTargetResolver(metadataStore)
	chatOperationOwner := chatmutation.NewOperationOwner()
	var workflowRuntimeStarter *workflowrunner.Starter
	cleanupNewFailure := func() {
		_ = chatOperationOwner.Close()
		sleepManager.Close()
		_ = worktreeService.Close()
		if workflowController != nil {
			_ = workflowController.Close()
		}
		if workflowRuntimeStarter != nil {
			_ = workflowRuntimeStarter.Close()
		}
		_ = runtimeAuthority.Close(context.Background())
		closeRootLeaseOnFailure()
		_ = metadataStore.Close()
		_ = background.Close()
	}
	workflowRoleResolver := configRoleResolver{app: cfg}
	workflowStore, err := workflowstore.New(metadataStore, workflowstore.WithRoleResolver(workflowRoleResolver))
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: store: %w", err)
	}
	workflowDefinitions, err := workflowview.NewDefinitionProjection(workflowStore)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: definitions: %w", err)
	}
	workflowTaskProjector := workflowview.NewTaskProjector()
	workflowActivity, err := workflowview.NewActivity(metadataStore)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: activity: %w", err)
	}
	workflowAttention, err := workflowview.NewAttention(
		metadataStore,
		workflowDefinitions,
		runtimeAuthority,
		workflowViewPendingPromptSource{prompts: runtimeRegistry},
	)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: attention: %w", err)
	}
	workflowAttentionFinalizer := workflowattention.NewFinalizer(workflowApprovalProjection{store: workflowStore}, attentionBroker)
	workflowTaskDependencyCounter, err := workflowview.NewTaskDependencyCounter(metadataStore)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: task dependencies: %w", err)
	}
	runtimeRegistry.WithWorkflowEventPublisher(workflowStore.PublishWorkflowEvent)
	runtimeRegistry.WithSessionCatalogEventResolver(func(ctx context.Context, id runtimeids.SessionID, group sessioncontract.SessionGroup) (*workflowcontract.Event, error) {
		routing, err := metadataStore.SessionCatalogRouting(ctx, id)
		if errors.Is(err, sessioncontract.ErrSessionNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("resolve Session catalog routing: %w", err)
		}
		if !routing.LaunchVisible {
			return nil, nil
		}
		return &workflowcontract.Event{
			ProjectID:         &routing.ProjectID,
			Resource:          workflowcontract.EventResourceSessionCatalog,
			Action:            workflowcontract.EventActionUpdated,
			PrimaryEntityID:   routing.ProjectID,
			SessionGroupEntry: &workflowcontract.SessionGroupEntry{Category: routing.Category, Group: group},
		}, nil
	})
	workflowTaskMutations := workflowexecution.NewTaskMutationCoordinator()
	workflowExecutionTargets := taskExecutionTargetInfrastructure{service: worktreeService, git: gitInspector}
	workflowRuntimeStarter, err = workflowrunner.NewStarter(cfg, metadataStore, workflowStore, authSupport.AuthManager, runtimeRegistry, workflowrunner.StarterOptions{
		RecordUsage:                connectionRotation.RecordUsage,
		ConnectionRotation:         connectionRotation,
		WorkspaceConfigLoadOptions: opts.WorkspaceConfigLoadOptions,
		Environment:                authSupport.Environment,
		RuntimeClientFactory:       opts.RuntimeClientFactory,
		RuntimeAuthority:           runtimeAuthority,
		TaskDependencies:           workflowTaskDependencyCounter,
	})
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: runtime starter: %w", err)
	}
	workflowController, err = workflowexecution.NewCurrentNodeController(
		workflowStore,
		workflowRuntimeStarter,
		runtimeAuthority,
		workflowTaskMutations,
		workflowexecution.CurrentNodeControllerConfig{
			AgentConcurrency: cfg.Settings.Workflow.Concurrency,
			Attention:        workflowAttentionFinalizer,
			ExecutionTargets: workflowExecutionTargets,
		},
	)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: current node controller: %w", err)
	}
	runtimeAuthority.SetWorkflowSessionExecutionOwner(workflowController)
	workflowTaskStatusProjection, err := workflowview.NewTaskStatusProjection(
		workflowStore,
		workflowTaskProjector,
		workflowController,
	)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: task status projection: %w", err)
	}
	workflowTaskList, err := workflowview.NewTaskList(metadataStore, workflowDefinitions, workflowTaskStatusProjection)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: task list: %w", err)
	}
	workflowTaskSearch, err := workflowview.NewTaskSearch(metadataStore, workflowTaskStatusProjection)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: task search: %w", err)
	}
	workflowTaskDependencies, err := workflowview.NewTaskDependencies(metadataStore, workflowTaskStatusProjection, workflowTaskDependencyCounter)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: task dependencies: %w", err)
	}
	workflowBoard, err := workflowview.NewBoard(metadataStore, workflowDefinitions, workflowRoleResolver, workflowTaskStatusProjection)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: board: %w", err)
	}
	workflowTaskDetail, err := workflowview.NewTaskDetail(metadataStore, workflowTaskStatusProjection, workflowTaskDependencies)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: task detail: %w", err)
	}
	workflowTaskSessions, err := workflowview.NewTaskSessions(metadataStore, runtimeRegistry)
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: Task Sessions: %w", err)
	}
	projectService.WithWorkflowExecution(workflowTaskMutations, workflowController, workflowStore)
	workflowService, err := workflowsvc.New(workflowStore, metadataStore, workflowsvc.ReadModels{
		Definitions:      workflowDefinitions,
		Board:            workflowBoard,
		TaskList:         workflowTaskList,
		TaskSearch:       workflowTaskSearch,
		TaskDetail:       workflowTaskDetail,
		TaskDependencies: workflowTaskDependencies,
		TaskSessions:     workflowTaskSessions,
		Activity:         workflowActivity,
		Attention:        workflowAttention,
		PendingPrompts:   runtimeRegistry,
	}, workflowRoleResolver, workflowTaskMutations, workflowsvc.WithExecutionTargetInfrastructure(workflowExecutionTargets), workflowsvc.WithTaskWorktreeDeleter(taskWorktreeDeleter{service: worktreeService}), workflowsvc.WithCurrentNodeExecution(workflowController), workflowsvc.WithWorkflowAttentionFinalizer(workflowAttentionFinalizer), workflowsvc.WithWorkflowTaskSetupEventPublisher(worktreeService))
	if err != nil {
		cleanupNewFailure()
		return nil, fmt.Errorf("workflow bundle: service: %w", err)
	}
	projectService.WithSessionGroupCatalogSource(sessionGroupCatalogSource{
		registry: runtimeRegistry,
		workflow: workflowService,
	})
	metadataStore.WithSessionCatalogVisibilityObserver(func(ctx context.Context, visibility metadata.SessionCatalogVisibility) error {
		return workflowStore.PublishSessionCatalogUpdate(ctx, visibility.ProjectID)
	})
	core := &Core{connectionRotation: connectionRotation, bundles: composeBundles(bundleCompositionInput{
		settingsChanges: sessionlaunch.NewSettingsBroadcaster(func(id runtimeids.SessionID) error {
			projectID, err := metadataStore.ResolveSessionProjectID(context.Background(), id.String())
			if err != nil {
				return err
			}
			return workflowStore.PublishSessionCatalogUpdate(context.Background(), projectID)
		}),
		cfg:                     cfg,
		workspaceConfigResolver: workspaceConfigResolver,
		authSupport:             authSupport,
		capabilityFactsService:  capabilityFactsService,
		speechService:           speechService,
		background:              background,
		rootLease:               rootLease,
		metadataStore:           metadataStore,
		runtimeRegistry:         runtimeRegistry,
		runtimeAuthority:        runtimeAuthority,
		projectViews:            projectViews,
		authBootstrapService:    authBootstrapService,
		authStatusService:       authStatusService,
		askService:              askService,
		approvalService:         approvalService,
		processService:          processService,
		promptControlService:    promptControlService,
		attentionService:        runtimeRegistry,
		runtimeControlService:   runtimeControlService,
		serverStatusService:     serverStatusService,
		sessionRuntimeAPI:       sessionRuntimeAPI,
		sessionViewService:      sessionViewService,
		sessionLifecycleService: sessionLifecycleService,
		updateStatusService:     updateStatusService,
		workflowService:         workflowService,
		workflowController:      workflowController,
		workflowRuntimeStarter:  workflowRuntimeStarter,
		worktreeService:         worktreeService,
		sleepManager:            sleepManager,
		chatOperationOwner:      chatOperationOwner,
	})}
	runtimeControlService.WithSessionSettingsPublisher(chatSettingsService{core: core})
	namingConsumer = sessionnaming.NewService(nanoInference, runtimeAuthority, workspaceConfigResolver.Resolve, chatSettingsService{core: core}.PublishSessionSettings,
		func(ctx context.Context, id string, cause error) {
			binding, err := metadataStore.ResolveSessionNavigationBinding(ctx, id)
			if err == nil {
				sessionID, identityErr := runtimeids.ParseSessionID(id)
				if identityErr != nil {
					slog.ErrorContext(ctx, "Session-naming failure identity parsing failed", "session_id", id, "error", identityErr)
					return
				}
				identity, identityErr := metadataStore.SessionIdentity(ctx, sessionID)
				if identityErr != nil {
					slog.ErrorContext(ctx, "Session-naming failure identity resolution failed", "session_id", id, "error", identityErr)
					return
				}
				var shortID *int64
				if identity.ShortID != nil {
					shortID = textutil.Value(identity.ShortID.Int64())
				}
				err = attentionBroker.PublishSessionNamingFailure(&attentionpb.SessionNamingFailure{
					ProjectId: binding.ProjectId, SessionId: id, ShortId: shortID,
					Error: &sharedpb.InternalFailureDetails{Cause: textutil.Value(cause.Error())},
				})
			}
			if err != nil {
				slog.ErrorContext(ctx, "Session-naming failure notification delivery failed", "session_id", id, "error", err)
			}
		})
	sourceSessionLaunch := func(
		ctx context.Context,
		sessionID runtimeids.SessionID,
	) (chatmutation.PersistedSessionPlanner, error) {
		binding, err := metadataStore.ResolveSessionNavigationBinding(ctx, sessionID.String())
		if err != nil {
			return nil, err
		}
		projectCtx, err := core.resolveProjectContext(ctx, binding.ProjectId, binding.WorkspaceId, "")
		if err != nil {
			return nil, err
		}
		return core.sessionLaunchServiceForProjectContext(projectCtx), nil
	}
	chatTargets := chatmutation.NewTargetResolver(
		metadataStore,
		func(
			ctx context.Context,
			projectID string,
			workspaceID string,
		) (chatmutation.SessionCreationService, error) {
			return core.SessionLaunchClientForProjectWorkspaceID(ctx, projectID, workspaceID)
		},
		sourceSessionLaunch,
		runtimeRegistry,
		metadataStore,
		worktreeService,
	)
	chatRuntimes := chatmutation.NewRuntimePlanner(
		runtimeAuthority,
		sourceSessionLaunch,
		sessionRuntimeAPI,
	)
	core.bundles.Chat.mutations = chatmutation.NewService(
		chatOperationOwner,
		chatTargets,
		chatRuntimes,
		runtimeControlService,
		runtimeControlService,
	)
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		binding, err := metadataStore.EnsureWorkspaceBinding(context.Background(), cfg.WorkspaceRoot)
		if err != nil && !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
			_ = core.Close()
			return nil, fmt.Errorf("projects bundle: workspace binding: %w", err)
		}
		if err == nil {
			core.bundles.Projects.projectID = binding.ProjectID
			projectSessionsDir := filepath.Join(filepath.Join(cfg.PersistenceRoot, "projects"), binding.ProjectID, "sessions")
			if err := os.MkdirAll(projectSessionsDir, 0o755); err != nil {
				_ = core.Close()
				return nil, fmt.Errorf("projects bundle: sessions root: %w", err)
			}
			core.bundles.Sessions.sessionLaunch, err = core.SessionLaunchClientForProjectWorkspace(context.Background(), binding.ProjectID, cfg.WorkspaceRoot)
			if err != nil {
				_ = core.Close()
				return nil, fmt.Errorf("sessions bundle: session launch client: %w", err)
			}
			core.bundles.Sessions.runPrompt, err = core.RunPromptClientForProjectWorkspace(context.Background(), binding.ProjectID, cfg.WorkspaceRoot)
			if err != nil {
				_ = core.Close()
				return nil, fmt.Errorf("sessions bundle: run prompt client: %w", err)
			}
		}
	}
	return core, nil
}

type sessionGroupCatalogSource struct {
	registry *registry.RuntimeRegistry
	workflow *workflowsvc.Service
}

func (s sessionGroupCatalogSource) SessionGroupMembership() projectview.SessionGroupMembership {
	var snapshot projectview.SessionGroupMembership
	for _, entry := range s.registry.SessionCatalogEntries() {
		switch entry.Group {
		case sessioncontract.SessionGroupNeedsAttention:
			snapshot.NeedsAttention = append(snapshot.NeedsAttention, entry.SessionID)
		case sessioncontract.SessionGroupActive:
			snapshot.Active = append(snapshot.Active, entry.SessionID)
		}
	}
	return snapshot
}

func (s sessionGroupCatalogSource) SessionGroupEntryVersion(projectID string, category sessioncontract.SessionCategory) *projectpb.SessionGroupEntryVersion {
	return s.workflow.SessionGroupEntryVersion(projectID, category)
}

func (s sessionGroupCatalogSource) ReleaseSessionGroupEntries(projectID string) {
	s.workflow.ReleaseSessionGroupEntries(projectID)
}

type taskExecutionTargetInfrastructure struct {
	service *worktree.Service
	git     *worktree.GitInspector
}

func (i taskExecutionTargetInfrastructure) InspectProspectiveInitialTaskBranch(ctx context.Context, req workflowsvc.InitialTaskBranchInspectionRequest) error {
	if i.service == nil {
		return errors.New("worktree service is required")
	}
	return i.service.InspectProspectiveInitialTaskBranch(ctx, req.SourceWorkspaceRoot, req.BranchName)
}

func (i taskExecutionTargetInfrastructure) AssertInitialTaskBranch(ctx context.Context, req workflowsvc.InitialTaskBranchAssertionRequest) error {
	if i.service == nil {
		return errors.New("worktree service is required")
	}
	return i.service.AssertInitialTaskBranch(ctx, req.TaskID, req.BranchName)
}

func (i taskExecutionTargetInfrastructure) ResolveExecutionTarget(ctx context.Context, req workflowsvc.ExecutionTargetResolveRequest) (workflowstore.ExecutionTargetSnapshot, error) {
	if i.git == nil {
		return workflowstore.ExecutionTargetSnapshot{}, errors.New("git inspector is required")
	}
	if err := req.Selection.Validate(); err != nil {
		return workflowstore.ExecutionTargetSnapshot{}, err
	}
	var revision worktree.GitRevision
	var err error
	switch req.Selection.Mode {
	case workflow.ExecutionTargetModeHead:
		revision, err = i.git.ResolveHEAD(ctx, req.SourceWorkspaceRoot)
	case workflow.ExecutionTargetModeDefaultBranch:
		var defaultBranch worktree.GitDefaultBranch
		defaultBranch, err = i.git.ResolveDefaultBranch(ctx, req.SourceWorkspaceRoot)
		if err == nil {
			revision, err = i.git.ResolveRevision(ctx, req.SourceWorkspaceRoot, defaultBranch.Ref)
		}
	case workflow.ExecutionTargetModeCustomRef:
		revision, err = i.git.ResolveRevision(ctx, req.SourceWorkspaceRoot, *req.Selection.CustomRef)
	default:
		return workflowstore.ExecutionTargetSnapshot{}, fmt.Errorf("execution target mode %q is not managed", req.Selection.Mode)
	}
	if err != nil {
		return workflowstore.ExecutionTargetSnapshot{}, err
	}
	requestedRef := revision.RequestedRef
	commitOID := revision.CommitOID
	return workflowstore.ExecutionTargetSnapshot{
		Mode:         req.Selection.Mode,
		RequestedRef: &requestedRef,
		ResolvedRef:  revision.CanonicalRef,
		CommitOID:    &commitOID,
		Provenance:   workflowstore.ExecutionTargetProvenanceResolved,
	}, nil
}

func (i taskExecutionTargetInfrastructure) MaterializeExecutionTarget(ctx context.Context, req workflowsvc.ExecutionTargetMaterializeRequest) (workflowsvc.ExecutionTargetMaterialization, error) {
	if i.service == nil {
		return workflowsvc.ExecutionTargetMaterialization{}, errors.New("worktree service is required")
	}
	if req.Snapshot.Mode == workflow.ExecutionTargetModeNone {
		prepared, err := i.service.PrepareTaskExecutionRoot(ctx, worktree.TaskExecutionRootPreparationRequest{
			Purpose: req.Purpose,
			TaskID:  req.TaskID, SetupOperationID: req.SetupOperationID, SetupRequirement: req.SetupRequirement,
		})
		return workflowsvc.ExecutionTargetMaterialization{RetainedPreviousWorktree: prepared.RetainedPreviousWorktree}, err
	}
	prepared, err := i.service.PrepareTaskExecutionRoot(ctx, worktree.TaskExecutionRootPreparationRequest{
		Purpose:          req.Purpose,
		TaskID:           req.TaskID,
		SetupOperationID: req.SetupOperationID,
		BranchName:       req.InitialBranchAssertion,
		ManagedTarget: &worktree.GitRevision{
			RequestedRef: *req.Snapshot.RequestedRef,
			CommitOID:    *req.Snapshot.CommitOID,
			CanonicalRef: req.Snapshot.ResolvedRef,
		},
		SetupRequirement: req.SetupRequirement,
	})
	if prepared.Root.Managed == nil {
		if err == nil {
			return workflowsvc.ExecutionTargetMaterialization{}, errors.New("prepared task execution root is not managed")
		}
		return workflowsvc.ExecutionTargetMaterialization{RetainedPreviousWorktree: prepared.RetainedPreviousWorktree}, err
	}
	var retainedWorktree *worktreepb.RegisteredFacts
	if prepared.Materialization != nil {
		retainedWorktree = prepared.Materialization.Worktree.GetRegistered()
	}
	return workflowsvc.ExecutionTargetMaterialization{
		RetainedRoot:             prepared.Root.Managed,
		SetupResult:              prepared.SetupResult,
		RetainedWorktree:         retainedWorktree,
		RetainedPreviousWorktree: prepared.RetainedPreviousWorktree,
	}, err
}

func (i taskExecutionTargetInfrastructure) RestoreExecutionTarget(ctx context.Context, req workflow.ExecutionTargetRestoreRequest) error {
	if i.service == nil {
		return errors.New("worktree service is required")
	}
	_, err := i.service.RestoreLockedTaskWorktree(ctx, worktree.LockedTaskWorktreeRestoreRequest{
		TaskID:           req.TaskID,
		BranchName:       req.InitialBranchAssertion,
		SetupOperationID: req.SetupOperationID,
	})
	return executionTargetError(err)
}

func (i taskExecutionTargetInfrastructure) InspectExecutionTarget(ctx context.Context, req workflow.ExecutionTargetRestoreRequest) error {
	return executionTargetError(i.service.InspectLockedTaskWorktree(ctx, worktree.LockedTaskWorktreeRestoreRequest{
		TaskID: req.TaskID, BranchName: req.InitialBranchAssertion,
	}))
}

func (i taskExecutionTargetInfrastructure) InspectReplacementBranch(ctx context.Context, taskID workflow.TaskID, branch *string) error {
	return i.service.InspectTaskReplacementBranch(ctx, taskID, branch)
}

func executionTargetError(err error) error {
	var locked *worktree.LockedTaskWorktreeError
	if errors.As(err, &locked) {
		return &serverapi.WorkflowLockedExecutionTargetError{Cause: serverapi.WorkflowLockedExecutionTargetCause(locked.Cause)}
	}
	return err
}

type workflowApprovalProjection struct {
	store *workflowstore.Store
}

func (p workflowApprovalProjection) PendingApprovalProjection(ctx context.Context, approvalID workflow.ApprovalID) (workflowattention.ApprovalProjection, bool, error) {
	if p.store == nil {
		return workflowattention.ApprovalProjection{}, false, nil
	}
	projection, ok, err := p.store.PendingApprovalAttentionProjection(ctx, approvalID)
	if err != nil {
		return workflowattention.ApprovalProjection{}, false, err
	}
	if !ok {
		return workflowattention.ApprovalProjection{}, false, nil
	}
	return workflowattention.ApprovalProjectionFromStore(projection), true, nil
}

func (p workflowApprovalProjection) PendingInterruptedCurrentNodeProjection(ctx context.Context, currentNode workflow.CurrentNodeReference) (workflowattention.InterruptedCurrentNodeProjection, bool, error) {
	if p.store == nil {
		return workflowattention.InterruptedCurrentNodeProjection{}, false, nil
	}
	projection, ok, err := p.store.PendingInterruptedCurrentNodeAttentionProjection(ctx, currentNode)
	if err != nil {
		return workflowattention.InterruptedCurrentNodeProjection{}, false, err
	}
	if !ok {
		return workflowattention.InterruptedCurrentNodeProjection{}, false, nil
	}
	return workflowattention.InterruptedCurrentNodeProjectionFromStore(projection), true, nil
}

type taskWorktreeDeleter struct {
	service *worktree.Service
}

func (d taskWorktreeDeleter) EnsureTaskWorktreeDeletable(ctx context.Context, taskID string) error {
	if d.service == nil {
		return nil
	}
	return d.service.EnsureTaskWorktreeDeletable(ctx, taskID)
}

func (d taskWorktreeDeleter) DeleteTaskWorktree(ctx context.Context, taskID string) error {
	if d.service == nil {
		return nil
	}
	_, err := d.service.DeleteTaskWorktree(ctx, worktree.DeleteTaskWorktreeRequest{TaskID: taskID})
	return err
}

type authorityPromptResponder struct {
	authority *sessionruntime.Authority
}

func (r authorityPromptResponder) ResolvePromptBatch(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	commands []sessionruntime.PromptAnswerCommand,
) ([]sessionruntime.PromptAnswerResult, error) {
	return r.authority.ResolvePromptBatch(ctx, sessionID, stepID, commands)
}

func (r authorityPromptResponder) SubscribePromptFollowUp(
	ctx context.Context,
	sessionID runtimeids.SessionID,
	stepID runtimeids.StepID,
	toolCallID clientui.ToolCallID,
) (serverapi.PromptFollowUpSubscription, error) {
	return r.authority.SubscribePromptFollowUp(ctx, sessionID, stepID, toolCallID)
}

type authorityStepLifecycle struct {
	registry *registry.RuntimeRegistry
}

func (s authorityStepLifecycle) StepBegan(ctx context.Context, resource sessionruntime.AgentResourceDescriptor, snapshot runtime.StepLifecycleSnapshot) error {
	return runtimewire.NewStepLifecycleSink(resource.Ref.SessionID().String(), s.registry).StepBegan(ctx, snapshot)
}

func (s authorityStepLifecycle) StepEnded(ctx context.Context, resource sessionruntime.AgentResourceDescriptor, snapshot runtime.StepLifecycleSnapshot) error {
	return runtimewire.NewStepLifecycleSink(resource.Ref.SessionID().String(), s.registry).StepEnded(ctx, snapshot)
}

type workflowViewPendingPromptSource struct {
	prompts interface {
		ListPendingPrompts(sessionID string) []registry.PendingPromptSnapshot
	}
}

func (s workflowViewPendingPromptSource) ListPendingPrompts(sessionID string) ([]workflowview.PendingPromptSnapshot, error) {
	if s.prompts == nil {
		return nil, nil
	}
	items := s.prompts.ListPendingPrompts(sessionID)
	typedSessionID, err := runtimeids.ParseSessionID(sessionID)
	if err != nil {
		return nil, fmt.Errorf("pending prompt session identity: %w", err)
	}
	out := make([]workflowview.PendingPromptSnapshot, 0, len(items))
	for _, item := range items {
		toolCallID := clientui.ToolCallID(item.Request.ToolCallID)
		stepID, err := runtimeids.StepIDFromProto(item.Request.StepID)
		if err != nil {
			return nil, fmt.Errorf("session %q pending prompt %q step identity: %w", sessionID, item.Request.ToolCallID, err)
		}
		recommendedOptionIndex := registry.RecommendedOptionIndexFromSnapshot(item.Request.RecommendedOptionIndex)
		decisions := make([]clientui.ApprovalDecision, 0, len(item.Request.ApprovalOptions))
		for _, option := range item.Request.ApprovalOptions {
			decisions = append(decisions, clientui.ApprovalDecision(option.Decision))
		}
		out = append(out, workflowview.PendingPromptSnapshot{
			ToolCallID:             toolCallID,
			SessionID:              typedSessionID,
			StepID:                 stepID,
			CreatedAt:              item.CreatedAt,
			Question:               item.Request.Question,
			Suggestions:            append([]string(nil), item.Request.Suggestions...),
			RecommendedOptionIndex: recommendedOptionIndex,
			Approval:               item.Request.Approval,
			ApprovalDecisions:      decisions,
			AccessTargets:          append([]clientui.FileAccessTarget(nil), item.Request.AccessTargets...),
		})
	}
	return out, nil
}
