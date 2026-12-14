package core

import (
	"sync"

	"core/server/authservice"
	serverbootstrap "core/server/bootstrap"
	"core/server/chatcontext"
	"core/server/launch"
	"core/server/metadata"
	"core/server/operation"
	"core/server/processview"
	"core/server/registry"
	"core/server/runtimecontrol"
	"core/server/serverstatus"
	"core/server/sessionlaunch"
	"core/server/sessionruntime"
	"core/server/sessionview"
	"core/server/sleepguard"
	shelltool "core/server/tools/shell"
	"core/server/workflowexecution"
	"core/shared/apicontract"
	"core/shared/config"
)

type Core struct {
	cfg                config.App
	projectID          string
	freshWorkspace     chatcontext.FixedRootWorkspaceResolver
	connectionRotation *launch.ConnectionRotation
	metadataStore      *metadata.Store
	runtimeRegistry    *registry.RuntimeRegistry
	runtimeAuthority   *sessionruntime.Authority
	runtimeControls    *runtimecontrol.Service
	settingsChanges    *sessionlaunch.SettingsBroadcaster

	authBootstrap    *authservice.BootstrapService
	authStatus       apicontract.AuthStatusService
	serverStatus     apicontract.ServerStatusService
	capability       apicontract.CapabilityFactsService
	speech           apicontract.SpeechService
	processes        *processview.ProcessViewService
	mutations        apicontract.ChatMutationService
	projectViews     apicontract.ProjectViewService
	sessionViews     *sessionview.Service
	sessionLifecycle apicontract.SessionLifecycleService
	promptViews      interface {
		apicontract.AskViewService
		apicontract.ApprovalViewService
	}
	promptControl apicontract.PromptControlService
	workflows     apicontract.WorkflowService
	imports       apicontract.TaskImportService
	worktrees     apicontract.WorktreeService

	operations *operation.OperationOwner
	sleep      *sleepguard.Manager
	controller *workflowexecution.CurrentNodeController
	updates    *serverstatus.UpdateStatusService
	background *shelltool.Manager
	rootLease  *RootLockLease
	closeOnce  sync.Once
	closeErr   error
}

func validateAuthBundleSupport(authSupport serverbootstrap.AuthSupport, persistenceRoot string) error {
	if authSupport.AuthManager() == nil {
		return bundleResourceRequiredError("auth", "auth manager")
	}
	resolver := authSupport.ConnectionResolver()
	if resolver == nil {
		return bundleResourceRequiredError("auth", "connection resolver")
	}
	return resolver.ValidatePersistenceRoot(persistenceRoot)
}
