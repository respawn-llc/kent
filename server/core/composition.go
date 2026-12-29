package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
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
	"core/server/operation"
	"core/server/taskimport"

	"core/server/agentruntime"
	"core/server/processview"
	"core/server/projectview"
	"core/server/promptcontrol"
	"core/server/registry"
	"core/server/runlog"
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
	"core/server/workflowattention"
	"core/server/workflowconfig"
	"core/server/workflowexecution"
	"core/server/workflowrunner"
	"core/server/workflowstore"
	"core/server/workflowsvc"
	"core/server/workflowview"
	"core/server/worktreeservice"
	"core/shared/config"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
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
	GitInspector               *worktree.GitInspector
	OpenRunLog                 runlog.OpenSink
}

func NewWithContextOptions(ctx context.Context, cfg config.App, authSupport serverbootstrap.AuthSupport, background *shelltool.Manager, opts Options) (result *Core, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	core := &Core{cfg: cfg}
	// Core owns a lock it acquires immediately. A caller's lease transfers
	// only after successful activation.
	if opts.RootLease == nil {
		core.rootLease, err = AcquireRootLock(cfg.PersistenceRoot)
		if err != nil {
			return nil, fmt.Errorf("persistence bundle: root lock: %w", err)
		}
	}
	defer func() {
		if result == nil {
			if closeErr := core.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	metadataStore := opts.MetadataStore
	if metadataStore != nil && metadataStore.PersistenceRoot() != cfg.PersistenceRoot {
		return nil, errors.New("supplied metadata store belongs to a different persistence root")
	}
	if metadataStore == nil {
		metadataStore, err = metadata.Open(cfg.PersistenceRoot)
		if err != nil {
			return nil, fmt.Errorf("persistence bundle: metadata store: %w", err)
		}
	}
	core.metadataStore = metadataStore
	connections, err := bindConnections(authSupport, metadataStore.PersistenceRoot())
	if err != nil {
		return nil, err
	}
	if background == nil {
		return nil, bundleResourceRequiredError("runtime", "background manager")
	}
	storeOptions := metadataStore.AuthoritativeSessionStoreOptions()
	attentionBroker := attentionnotify.NewBroker()
	runtimeRegistry := registry.NewRuntimeRegistry(metadataStore).WithAttentionNotifications(attentionBroker, metadataStore.ResolveSessionNavigationBinding)
	runtimeRegistry.WithTranscriptContractViolationPanic(cfg.Settings.Debug)
	var workflowController *workflowexecution.CurrentNodeController
	connectionRotation := launch.NewConnectionRotation(metadataStore, time.Duration(cfg.Settings.ConnectionUsageFallbackSeconds)*time.Second)
	workspaceConfigResolver := chatcontext.NewFixedRootWorkspaceResolver(metadataStore, cfg.WorkspaceRoot, opts.WorkspaceConfigLoadOptions, connections.LoadWorkspace)
	nanoInference, err := nano.NewService(cfg.Settings.NanoConcurrency, connectionRotation, connections, opts.RuntimeClientFactory)
	if err != nil {
		return nil, err
	}
	var namingConsumer *sessionnaming.Service
	runtimeAuthority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		AdmitNano: nanoInference.Admit,
		SubmitSessionNaming: func(id runtimeids.SessionID, root string, input runtime.SessionNamingInput) {
			namingConsumer.Submit(id, root, input)
		},
		ConnectionRotation:            connectionRotation,
		ConnectionResolver:            connections,
		OpenRunLog:                    opts.OpenRunLog,
		WorkspaceMembership:           metadataStore,
		ProjectWorkspaceContextReader: metadataStore,
		Debug:                         cfg.Settings.Debug,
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
		StepLifecycle:     runtimewire.NewStepLifecycle(runtimeRegistry),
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
	operationOwner := operation.NewOperationOwner()
	core.runtimeAuthority = runtimeAuthority
	core.sleep = sleepManager
	core.operations = operationOwner
	projectService, err := projectview.NewMetadataService(metadataStore, operationOwner)
	if err != nil {
		return nil, fmt.Errorf("projects bundle: metadata service: %w", err)
	}
	core.background = background
	capabilityFactsService := capabilityfacts.NewService(capabilityfacts.Options{Config: cfg})
	promptViews := promptcontrol.NewViewService(runtimeRegistry, metadataStore)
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
		runtimeAuthority,
		metadataStore,
		metadataStore,
	)
	runtimeRegistry.WithExecutionTargetResolver(metadataStore.ResolveOptionalSessionExecutionTarget)
	runtimeRegistry.WithBackgroundProcessSnapshots(background.List)
	runtimeControlService := runtimecontrol.NewService(runtimeAuthority, metadataStore).
		WithSessionSettingFeedbackPublisher(runtimeRegistry).
		WithPromptHistoryStore(metadataStore).
		WithPersistedSessionResolver(metadataStore).
		WithLiveWatchPromptSources(runtimeRegistry, runtimeRegistry)
	runtimeControlService.WithPromptCommandResolver(promptCommandRuntimeResolver{
		effectiveWorkspace: promptCommandEffectiveWorkspaceResolver{
			persistenceRoot: cfg.PersistenceRoot,
		},
		metadataStore: metadataStore,
	})
	gitInspector := opts.GitInspector
	if gitInspector == nil {
		gitInspector = worktree.NewGitInspector(nil)
	}
	sessionWorkspaceRetargeter := sessionservice.NewSessionWorkspaceRetargeter(metadataStore, runtimeAuthority, runtimeRegistry, background)
	worktreeService := worktree.NewService(metadataStore, gitInspector, runtimeAuthority, runtimeRegistry, background, worktree.ServiceOptions{
		Operations:                    operationOwner,
		PersistenceRoot:               cfg.PersistenceRoot,
		BaseDir:                       cfg.Settings.Worktrees.BaseDir,
		SessionRetargeter:             sessionWorkspaceRetargeter,
		RuntimeActivitySnapshotReader: runtimeRegistry,
		ResolveSetup: func(sourceWorkspaceRoot string) (config.WorktreeSettings, error) {
			return config.LoadWorktreeSetupSettings(sourceWorkspaceRoot, cfg.PersistenceRoot)
		},
	})
	speechService := speech.NewService(cfg.PersistenceRoot, connectionRotation, connections)
	authBootstrapService := authSupport.Connections()
	authStatusService := authservice.NewStatusService(connections, metadataStore)
	updateStatusService := serverstatus.NewUpdateStatusService(config.Version, cfg.Settings.Debug)
	serverStatusService := serverstatus.NewServerStatusService(cfg, updateStatusService)
	sessionViewService := sessionview.NewService(metadataStore, runtimeRegistry, metadataStore, metadataStore).
		WithPromptHistoryReader(metadataStore).
		WithChatContextWorkspaceResolver(workspaceConfigResolver).
		WithCacheWarningMode(cfg.Settings.CacheWarningMode)
	sessionLifecycleService := sessionservice.NewGlobalSessionLifecycleService(cfg.PersistenceRoot, runtimeAuthority, metadataStore, operationOwner).
		WithConnectionRotation(connectionRotation).
		WithDebugMode(cfg.Settings.Debug).
		WithWorkspaceRetargeter(sessionWorkspaceRetargeter).
		WithNavigationTargetResolver(metadataStore)
	core.updates = updateStatusService
	workflowRoleResolver := workflowconfig.Catalog{App: cfg}
	workflowStore, err := workflowstore.New(metadataStore, workflowstore.WithRoleResolver(workflowRoleResolver))
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: store: %w", err)
	}
	workflowDefinitions, err := workflowview.NewDefinitionProjection(workflowStore)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: definitions: %w", err)
	}
	workflowActivity, err := workflowview.NewActivity(metadataStore)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: activity: %w", err)
	}
	workflowAttention, err := workflowview.NewAttention(
		metadataStore,
		workflowDefinitions,
		runtimeAuthority,
		runtimeRegistry,
	)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: attention: %w", err)
	}
	workflowAttentionFinalizer := workflowattention.NewFinalizer(workflowStore, attentionBroker)
	workflowTaskDependencyCounter, err := workflowview.NewTaskDependencyCounter(metadataStore)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: task dependencies: %w", err)
	}
	runtimeRegistry.WithWorkflowEventPublisher(workflowStore.PublishWorkflowEvent)
	workflowTaskMutations := workflowexecution.NewTaskMutationCoordinator()
	workflowRuntimeStarter, err := workflowrunner.NewStarter(cfg.Settings, metadataStore, workflowStore, connections, runtimeRegistry, workflowrunner.StarterOptions{
		ConnectionRotation:   connectionRotation,
		WorkspaceConfig:      workspaceConfigResolver,
		RuntimeClientFactory: opts.RuntimeClientFactory,
		RuntimeAuthority:     runtimeAuthority,
		TaskDependencies:     workflowTaskDependencyCounter,
	})
	if err != nil {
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
			ExecutionTargets: worktreeService,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: current node controller: %w", err)
	}
	core.controller = workflowController
	runtimeAuthority.SetWorkflowSessionExecutionOwner(workflowController)
	workflowTaskStatusProjection, err := workflowview.NewTaskStatusProjection(
		workflowStore,
		workflowController,
	)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: task status projection: %w", err)
	}
	workflowTaskList, err := workflowview.NewTaskList(metadataStore, workflowDefinitions, workflowTaskStatusProjection)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: task list: %w", err)
	}
	workflowTaskSearch, err := workflowview.NewTaskSearch(metadataStore, workflowTaskStatusProjection)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: task search: %w", err)
	}
	workflowTaskDependencies, err := workflowview.NewTaskDependencies(workflowTaskStatusProjection, workflowTaskDependencyCounter)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: task dependencies: %w", err)
	}
	workflowBoard, err := workflowview.NewBoard(metadataStore, workflowDefinitions, workflowTaskStatusProjection)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: board: %w", err)
	}
	workflowTaskDetail, err := workflowview.NewTaskDetail(metadataStore, workflowTaskStatusProjection, workflowTaskDependencies)
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: task detail: %w", err)
	}
	workflowTaskSessions, err := workflowview.NewTaskSessions(metadataStore, runtimeRegistry)
	if err != nil {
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
	}, workflowRoleResolver, workflowTaskMutations, workflowsvc.WithExecutionTargetInfrastructure(worktreeService), workflowsvc.WithTaskWorktreeDeleter(worktreeService), workflowsvc.WithCurrentNodeExecution(workflowController), workflowsvc.WithWorkflowAttentionFinalizer(workflowAttentionFinalizer), workflowsvc.WithWorkflowTaskSetupEventPublisher(worktreeService))
	if err != nil {
		return nil, fmt.Errorf("workflow bundle: service: %w", err)
	}
	runtimeRegistry.WithSessionGroupPublisher(workflowService.PublishSessionGroupEntry)
	projectService.WithSessionGroupCatalogSource(sessionGroupCatalogSource{
		registry: runtimeRegistry,
		workflow: workflowService,
	})
	metadataStore.WithSessionCatalogVisibilityObserver(runtimeRegistry.SessionCatalogVisibilityChanged)
	imports := ownedTaskImport{
		importer: taskimport.New(metadataStore, workflowService, gitInspector, http.DefaultClient, authSupport.LookupEnv),
		owner:    workflowController,
	}
	core.settingsChanges = sessionlaunch.NewSettingsBroadcaster(func(id runtimeids.SessionID) error {
		projectID, err := metadataStore.ResolveSessionProjectID(context.Background(), id.String())
		if err != nil {
			return err
		}
		return workflowStore.PublishSessionCatalogUpdate(context.Background(), projectID)
	})
	core.connectionRotation = connectionRotation
	core.freshWorkspace = workspaceConfigResolver
	core.capability = capabilityFactsService
	core.speech = speechService
	core.runtimeRegistry = runtimeRegistry
	core.projectViews = projectService
	core.authBootstrap = authBootstrapService
	core.authStatus = authStatusService
	core.promptViews = promptViews
	core.processes = processService
	core.promptControl = promptControlService
	core.runtimeControls = runtimeControlService
	core.serverStatus = serverStatusService
	core.sessionViews = sessionViewService
	core.sessionLifecycle = sessionLifecycleService
	core.workflows = workflowService
	core.imports = imports
	core.worktrees = worktreeService
	runtimeControlService.WithSessionSettingsPublisher(chatSettingsService{core: core})
	namingConsumer = sessionnaming.NewService(nanoInference, runtimeAuthority, workspaceConfigResolver.Resolve, chatSettingsService{core: core}.PublishSessionSettings,
		func(ctx context.Context, id string, cause error) {
			binding, err := metadataStore.ResolveSessionNavigationBinding(ctx, id)
			if err == nil {
				err = attentionBroker.PublishSessionNamingFailure(&attentionpb.SessionNamingFailure{
					ProjectId: binding.ProjectId, SessionId: id,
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
		return core.newSessionLaunchService(projectCtx), nil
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
	runtimeControlService.WithRuntimeOpeningService(chatRuntimes)
	core.mutations = chatmutation.NewService(
		operationOwner,
		chatTargets,
		chatRuntimes,
		runtimeControlService,
		runtimeControlService,
	)
	if strings.TrimSpace(cfg.WorkspaceRoot) != "" {
		binding, err := metadataStore.EnsureWorkspaceBinding(context.Background(), cfg.WorkspaceRoot)
		if err != nil && !errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
			return nil, fmt.Errorf("projects bundle: workspace binding: %w", err)
		}
		if err == nil {
			core.projectID = binding.ProjectID
			project, err := core.resolveProjectContext(context.Background(), binding.ProjectID, "", cfg.WorkspaceRoot)
			if err != nil {
				return nil, fmt.Errorf("sessions bundle: session launch client: %w", err)
			}
			if err := os.MkdirAll(project.sessionDir(), 0o755); err != nil {
				return nil, fmt.Errorf("projects bundle: sessions root: %w", err)
			}
		}
	}
	if opts.RootLease != nil {
		core.rootLease = opts.RootLease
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
