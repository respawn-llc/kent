package core

import (
	"errors"
	"sync"

	"core/server/authservice"
	serverbootstrap "core/server/bootstrap"
	"core/server/chatcontext"
	"core/server/commandenv"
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

	operations         *operation.OperationOwner
	sleep              *sleepguard.Manager
	controller         *workflowexecution.CurrentNodeController
	updates            *serverstatus.UpdateStatusService
	background         *shelltool.Manager
	serviceEnvironment *commandenv.ServiceEnvironment
	rootLease          *RootLockLease
	closeOnce          sync.Once
	closeErr           error
}

func bindConnections(authSupport serverbootstrap.AuthSupport, persistenceRoot string) (*authservice.ConnectionResolver, error) {
	if authSupport.AuthManager() == nil {
		return nil, bundleResourceRequiredError("auth", "auth manager")
	}
	resolver := authSupport.ConnectionResolver()
	if resolver == nil {
		return nil, bundleResourceRequiredError("auth", "connection resolver")
	}
	root, err := config.NormalizePersistenceRoot(persistenceRoot)
	if err != nil {
		return nil, err
	}
	if resolver.PersistenceRoot() != root {
		return nil, errors.New("supplied connection resolver belongs to a different persistence root")
	}
	return resolver, nil
}
