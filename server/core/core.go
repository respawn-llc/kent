package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"core/server/chatcontext"
	"core/server/launch"
	"core/server/metadata"
	"core/server/runprompt"
	"core/server/sessionlaunch"
	"core/server/sessionview"
	"core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/config"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	"core/shared/serverapi"
	"google.golang.org/protobuf/types/known/emptypb"
)

type unavailableAttentionNotificationClient struct{}

func (unavailableAttentionNotificationClient) SubscribeAttentionNotifications(context.Context, *emptypb.Empty) (apicontract.AttentionNotificationSubscription, error) {
	return nil, serverapi.ErrStreamUnavailable
}

func (unavailableAttentionNotificationClient) SubscribeSessionAttentionNotifications(context.Context, *attentionpb.SubscribeRequest) (serverapi.SessionAttentionNotificationSubscription, error) {
	return nil, serverapi.ErrStreamUnavailable
}

type projectContext struct {
	config      config.App
	projectID   string
	projectRoot string
}

func (s *Core) ProjectExists(ctx context.Context, projectID string) error {
	if s == nil || s.metadataStore == nil {
		return errors.New("metadata store is required")
	}
	_, err := s.metadataStore.GetProjectEditMetadata(ctx, strings.TrimSpace(projectID))
	return err
}

func (s *Core) SessionBelongsToProject(ctx context.Context, sessionID string, projectID string) error {
	trimmedSessionID := strings.TrimSpace(sessionID)
	trimmedProjectID := strings.TrimSpace(projectID)
	if trimmedProjectID == "" {
		return fmt.Errorf("project id is required")
	}
	if s == nil || s.metadataStore == nil {
		return errors.New("metadata store is required")
	}
	belongs, err := s.metadataStore.SessionBelongsToProject(ctx, trimmedSessionID, trimmedProjectID)
	if err != nil {
		return fmt.Errorf(
			"resolve project membership for session %q in project %q: %w",
			trimmedSessionID,
			trimmedProjectID,
			err,
		)
	}
	if !belongs {
		return fmt.Errorf("session %q not available", trimmedSessionID)
	}
	return nil
}

func (s *Core) SessionLaunchClientForProjectWorkspaceID(ctx context.Context, projectID string, workspaceID string) (apicontract.SessionLaunchService, error) {
	projectCtx, err := s.resolveProjectContext(ctx, projectID, workspaceID, "")
	if err != nil {
		return nil, err
	}
	return s.newSessionLaunchService(projectCtx), nil
}

func (s *Core) SessionLaunchClientForProjectWorkspace(ctx context.Context, projectID string, workspaceRoot string) (apicontract.SessionLaunchService, error) {
	projectCtx, err := s.resolveProjectContext(ctx, projectID, "", workspaceRoot)
	if err != nil {
		return nil, err
	}
	return s.newSessionLaunchService(projectCtx), nil
}

func (s *Core) RunPromptClientForProjectWorkspaceID(ctx context.Context, projectID string, workspaceID string) (apicontract.RunPromptService, error) {
	projectCtx, err := s.resolveProjectContext(ctx, projectID, workspaceID, "")
	if err != nil {
		return nil, err
	}
	return s.runPromptClientForProjectContext(projectCtx), nil
}

func (s *Core) RunPromptClientForProjectWorkspace(ctx context.Context, projectID string, workspaceRoot string) (apicontract.RunPromptService, error) {
	projectCtx, err := s.resolveProjectContext(ctx, projectID, "", workspaceRoot)
	if err != nil {
		return nil, err
	}
	return s.runPromptClientForProjectContext(projectCtx), nil
}

func (s *Core) resolveProjectContext(ctx context.Context, projectID string, workspaceID string, workspaceRoot string) (projectContext, error) {
	if s == nil || s.metadataStore == nil {
		return projectContext{}, errors.New("metadata store is required")
	}
	trimmedProjectID := strings.TrimSpace(projectID)
	if trimmedProjectID == "" {
		return projectContext{}, errors.New("project id is required")
	}
	trimmedWorkspaceID := strings.TrimSpace(workspaceID)
	if trimmedWorkspaceID != "" {
		binding, err := s.metadataStore.LookupWorkspaceBindingByID(ctx, trimmedWorkspaceID)
		if err != nil {
			return projectContext{}, err
		}
		if strings.TrimSpace(binding.ProjectID) != trimmedProjectID {
			return projectContext{}, fmt.Errorf("workspace %q is not bound to project %q", binding.CanonicalRoot, trimmedProjectID)
		}
		availability := clientui.ProjectAvailability(binding.WorkspaceStatus)
		switch availability {
		case clientui.ProjectAvailabilityMissing, clientui.ProjectAvailabilityInaccessible:
			return projectContext{}, serverapi.ProjectUnavailableError{
				ProjectID:    trimmedProjectID,
				RootPath:     binding.CanonicalRoot,
				Availability: availability,
			}
		}
		return s.projectContextAt(trimmedProjectID, binding.CanonicalRoot)
	}
	trimmedWorkspaceRoot := strings.TrimSpace(workspaceRoot)
	if trimmedWorkspaceRoot != "" {
		store := s.metadataStore
		resolution, err := store.ResolveProjectWorkspacePath(ctx, trimmedProjectID, trimmedWorkspaceRoot)
		if err != nil {
			return projectContext{}, err
		}
		switch resolution.Kind {
		case metadata.ProjectWorkspacePathWorkspace:
			return s.projectContextAt(trimmedProjectID, resolution.Binding.CanonicalRoot)
		case metadata.ProjectWorkspacePathWorktree, metadata.ProjectWorkspacePathOtherProject:
			return projectContext{}, serverapi.ErrWorkspaceNotRegistered
		case metadata.ProjectWorkspacePathUnregistered:
			// An entirely unregistered root may use the Project default below.
		default:
			return projectContext{}, fmt.Errorf("invalid Project Workspace path resolution kind %d", resolution.Kind)
		}
	}
	_, err := s.metadataStore.GetProjectEditMetadata(ctx, trimmedProjectID)
	if err != nil {
		return projectContext{}, err
	}
	primaryWorkspace, err := s.metadataStore.ResolveProjectSourceWorkspace(ctx, trimmedProjectID)
	if err != nil {
		return projectContext{}, err
	}
	if strings.TrimSpace(primaryWorkspace.CanonicalRootPath) == "" {
		return projectContext{}, fmt.Errorf("project %q has no root path", trimmedProjectID)
	}
	availability := metadata.PathAvailability(primaryWorkspace.CanonicalRootPath)
	switch availability {
	case clientui.ProjectAvailabilityMissing, clientui.ProjectAvailabilityInaccessible:
		return projectContext{}, serverapi.ProjectUnavailableError{
			ProjectID:    trimmedProjectID,
			RootPath:     primaryWorkspace.CanonicalRootPath,
			Availability: availability,
		}
	}
	return s.projectContextAt(trimmedProjectID, primaryWorkspace.CanonicalRootPath)
}

func (s *Core) projectContextAt(projectID, root string) (projectContext, error) {
	projectCfg, err := s.configForWorkspace(root)
	if err != nil {
		return projectContext{}, err
	}
	return projectContext{config: projectCfg, projectID: projectID, projectRoot: root}, nil
}

func (p projectContext) sessionDir() string {
	return filepath.Join(p.config.PersistenceRoot, "projects", p.projectID, "sessions")
}

func (s *Core) configForWorkspace(workspaceRoot string) (config.App, error) {
	if s == nil {
		return config.App{}, errors.New("core is required")
	}
	if strings.TrimSpace(s.cfg.WorkspaceRoot) != "" {
		currentRoot, currentErr := config.CanonicalWorkspaceRoot(s.cfg.WorkspaceRoot)
		requestedRoot, requestedErr := config.CanonicalWorkspaceRoot(workspaceRoot)
		if currentErr == nil && requestedErr == nil && currentRoot == requestedRoot {
			projectCfg := s.cfg
			projectCfg.WorkspaceRoot = requestedRoot
			return projectCfg, nil
		}
	}
	return s.reloadWorkspaceConfig(workspaceRoot)
}

func (s *Core) reloadWorkspaceConfig(workspaceRoot string) (config.App, error) {
	if s == nil {
		return config.App{}, errors.New("core is required")
	}
	return s.freshWorkspace.Resolve(workspaceRoot)
}

func (s *Core) newSessionLaunchService(projectCtx projectContext) *sessionlaunch.Service {
	return sessionlaunch.NewService(launch.Planner{
		Rotation:          s.connectionRotation,
		Config:            projectCtx.config,
		ContainerDir:      projectCtx.sessionDir(),
		ProjectScope:      &projectCtx.projectID,
		StoreOptions:      s.metadataStore.ProjectSessionStoreOptions(projectCtx.projectID),
		PersistedSessions: s.metadataStore,
		CallerSessions:    s.metadataStore,
		ExecutionTargets:  s.metadataStore,
		SessionProjects:   s.metadataStore, ManagedWorktreeRoots: s.metadataStore,
		ReloadConfig: func() (config.App, error) {
			return s.reloadWorkspaceConfig(projectCtx.projectRoot)
		},
	}, sessionlaunch.ChatSettingsOwner{
		Authority: s.runtimeAuthority,
		Registry:  s.runtimeRegistry,
		Changes:   s.settingsChanges,
	}, s.metadataStore)
}

func (s *Core) runPromptClientForProjectContext(projectCtx projectContext) apicontract.RunPromptService {
	boot := s.headlessBootstrap()
	boot.SessionLaunch = s.newSessionLaunchService(projectCtx)
	return runprompt.NewInProcessRunPromptClient(boot)
}

func (s *Core) headlessBootstrap() runprompt.HeadlessBootstrap {
	return runprompt.HeadlessBootstrap{
		Operations:             s.operations,
		Metadata:               s.metadataStore,
		PromptHistory:          s.metadataStore,
		RuntimeAuthority:       s.runtimeAuthority,
		LiveRunObserver:        s.runtimeControls,
		ManagedWorktreeBaseDir: s.cfg.Settings.Worktrees.BaseDir,
	}
}

func (s *Core) Config() config.App {
	if s == nil {
		return config.App{}
	}
	return s.cfg
}

func (s *Core) MetadataStore() *metadata.Store {
	if s == nil {
		return nil
	}
	return s.metadataStore
}

func (s *Core) SessionViewClient() apicontract.SessionViewService {
	if s == nil {
		return nil
	}
	service := s.sessionViews
	if service == nil {
		return nil
	}
	return service
}

func (s *Core) ViewedImageOriginalOpener() sessionview.ViewedImageOriginalOpener {
	if s == nil {
		return nil
	}
	service := s.sessionViews
	if service == nil {
		return nil
	}
	return service
}

func (s *Core) SessionChatContextOwner() chatcontext.SessionOwner {
	if s == nil || s.sessionViews == nil {
		return nil
	}
	return s.sessionViews
}

func (s *Core) ChatSettingsClient() apicontract.ChatSettingsService {
	return chatSettingsService{core: s}
}

func (s *Core) ChatMutationClient() apicontract.ChatMutationService {
	if s == nil {
		return nil
	}
	return s.mutations
}

func (s *Core) ProjectID() string {
	if s == nil {
		return ""
	}
	return s.projectID
}

func (s *Core) ProjectViewClient() apicontract.ProjectViewService {
	if s == nil {
		return nil
	}
	return s.projectViews
}

func (s *Core) AuthBootstrapClient() apicontract.AuthBootstrapService {
	if s == nil || s.authBootstrap == nil {
		return nil
	}
	return s.authBootstrap
}

func (s *Core) ConnectionManagementClient() apicontract.ConnectionManagementService {
	if s == nil || s.authBootstrap == nil {
		return nil
	}
	return s.authBootstrap
}

func (s *Core) AuthStatusClient() apicontract.AuthStatusService {
	if s == nil {
		return nil
	}
	return s.authStatus
}

func (s *Core) CapabilityFactsClient() apicontract.CapabilityFactsService {
	if s == nil {
		return nil
	}
	capability := s.capability
	if capability == nil {
		return nil
	}
	return capability
}

func (s *Core) SpeechClient() apicontract.SpeechService {
	if s == nil {
		return nil
	}
	return s.speech
}

func (s *Core) OnboardingFinalizeClient() apicontract.OnboardingFinalizeService {
	if s == nil {
		return nil
	}
	return configuredCoreOnboardingFinalizeService{settingsPath: configuredCoreSettingsPath(s.Config())}
}

type configuredCoreOnboardingFinalizeService struct {
	settingsPath string
}

func (s configuredCoreOnboardingFinalizeService) Finalize(context.Context, *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	return nil, serverapi.OnboardingConfigAlreadyExists(s.settingsPath)
}

func configuredCoreSettingsPath(cfg config.App) string {
	if file := cfg.Source.File(config.FileGlobal); file != nil {
		return file.Path
	}
	path, err := config.ResolveSettingsFilePathInRoot(cfg.PersistenceRoot)
	if err != nil {
		return ""
	}
	return path
}

func (s *Core) AskViewClient() apicontract.AskViewService {
	if s == nil {
		return nil
	}
	return s.promptViews
}

func (s *Core) ApprovalViewClient() apicontract.ApprovalViewService {
	if s == nil {
		return nil
	}
	return s.promptViews
}

func (s *Core) ProcessViewClient() apicontract.ProcessViewService {
	if s == nil {
		return nil
	}
	processes := s.processes
	if processes == nil {
		return nil
	}
	return processes
}

func (s *Core) ProcessObservationClient() apicontract.ProcessObservationService {
	if s == nil {
		return nil
	}
	processes := s.processes
	if processes == nil {
		return nil
	}
	return processes
}

func (s *Core) RuntimeControlClient() apicontract.RuntimeControlService {
	if s == nil || s.runtimeControls == nil {
		return nil
	}
	return s.runtimeControls
}

func (s *Core) RuntimeLiveControlClient() apicontract.RuntimeLiveControlService {
	if s == nil || s.runtimeControls == nil {
		return nil
	}
	return liveControlService{Service: s.runtimeControls, core: s}
}

func (s *Core) ServerStatusClient() apicontract.ServerStatusService {
	if s == nil {
		return nil
	}
	return s.serverStatus
}

func (s *Core) PromptControlClient() apicontract.PromptControlService {
	if s == nil {
		return nil
	}
	return s.promptControl
}

func (s *Core) AttentionNotificationClient() apicontract.AttentionNotificationService {
	if s == nil || s.runtimeRegistry == nil {
		return unavailableAttentionNotificationClient{}
	}
	return s.runtimeRegistry
}

func (s *Core) ProcessControlClient() apicontract.ProcessControlService {
	if s == nil {
		return nil
	}
	processes := s.processes
	if processes == nil {
		return nil
	}
	return processes
}

func (s *Core) SessionTranscriptClient() apicontract.SessionTranscriptService {
	if s == nil || s.runtimeRegistry == nil {
		return nil
	}
	return s.runtimeRegistry
}

func (s *Core) GoalObservationClient() apicontract.GoalObservationService {
	if s == nil {
		return nil
	}
	return s.MetadataStore()
}

func (s *Core) SessionLifecycleClient() apicontract.SessionLifecycleService {
	if s == nil {
		return nil
	}
	return s.sessionLifecycle
}

func (s *Core) WorktreeClient() apicontract.WorktreeService {
	if s == nil {
		return nil
	}
	return s.worktrees
}

func (s *Core) WorkflowClient() apicontract.WorkflowService {
	if s == nil {
		return nil
	}
	return s.workflows
}
