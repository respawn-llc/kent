package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"core/server/agentruntime"
	"core/server/launch"
	"core/server/metadata"
	"core/server/runlog"
	"core/server/runtimewire"
	"core/server/sessionstore"
	"core/shared/clientui"
	"core/shared/serverapi"
)

type API struct {
	metadataStore *metadata.Store
	authority     *Authority
	options       APIOptions
}

type APIOptions struct {
	RuntimeClientFactory     runtimewire.RuntimeClientFactory
	RecoveredWarningProvider func() (string, bool, error)
	ManagedWorktreeBaseDir   string
}

func NewAPI(metadataStore *metadata.Store, authority *Authority, options APIOptions) *API {
	return &API{metadataStore: metadataStore, authority: authority, options: options}
}

func appendRecoveredWarning(store *session.Store, provider func() (string, bool, error)) error {
	if provider == nil {
		return nil
	}
	warning, ok, err := provider()
	if err != nil {
		return err
	}
	if !ok || warning == "" || store == nil {
		return nil
	}
	if store.Meta().GeneratedRecoveredWarningIssued {
		return nil
	}
	_, err = store.AppendGeneratedRecoveredWarning(warning)
	return err
}

func (s *API) ActivateSessionRuntime(ctx context.Context, req launch.SessionPlan) (err error) {
	sessionID := req.Descriptor.SessionID()
	var target serverapi.SessionTarget = serverapi.CanonicalSessionTarget{ID: sessionID}
	defer func() { err = serverapi.WithSessionTarget(target, err) }()
	if s == nil || s.authority == nil {
		return errors.New("session runtime authority is required")
	}
	if s.metadataStore == nil {
		return errors.New("metadata store is required")
	}
	identity, err := s.metadataStore.SessionIdentity(ctx, sessionID)
	if err != nil {
		return err
	}
	target = serverapi.ProjectedSessionTarget{Identity: identity}
	resource, err := s.authority.openRuntime(ctx, RuntimeOpenRequest{
		SessionID: sessionID,
	}, func(activationCtx context.Context, store *session.Store) (*AgentRuntimePlan, AgentResourceSelection, error) {
		meta := store.Meta()
		var selection *session.ChatSettingsState
		if req.ActivationAgentSelection != nil {
			target := *req.ActivationAgentSelection
			target.ConnectionID = meta.ConnectionID
			projected, changed, targetErr := session.ProjectChatSettingsState(meta, target)
			if targetErr != nil {
				return nil, nil, targetErr
			}
			if changed {
				selection = &target
				meta = projected
			}
		}
		resolved := req
		if err := resolved.BindChatSettings(meta.ChatSettings); err != nil {
			return nil, nil, err
		}
		resolved.ActivationAgentSelection = selection
		plan, planErr := s.interactiveRuntimePlan(activationCtx, resolved)
		if planErr != nil {
			return nil, nil, planErr
		}
		if selection != nil {
			return &plan, ReplaceAgentResource{}, nil
		}
		return &plan, OpenAgentResource{}, nil
	})
	if err == nil && req.ThinkingOverrideExplicit {
		// The FIFO may wait for the current Step. Do not hold Session admission
		// while that Step's tools may still need it.
		return s.authority.WithRuntime(ctx, resource, func(ctx context.Context, engine *runtime.Engine) error {
			return engine.SetThinkingLevel(ctx, req.ActiveSettings.ThinkingLevel)
		})
	}
	return err
}

func (s *API) interactiveRuntimePlan(ctx context.Context, req launch.SessionPlan) (AgentRuntimePlan, error) {
	planner := launch.Planner{ExecutionTargets: s.metadataStore, SessionProjects: s.metadataStore, ManagedWorktreeRoots: s.metadataStore}
	execution, err := planner.ResolveExecutionContext(ctx, req.Descriptor.SessionID().String())
	if err != nil {
		return AgentRuntimePlan{}, err
	}
	req.PreparedExecutionContext = execution
	options, err := SessionRuntimeOptions(req, s.options.ManagedWorktreeBaseDir, launch.ModeInteractive)
	if err != nil {
		return AgentRuntimePlan{}, err
	}
	options.ClientFactory = s.options.RuntimeClientFactory
	options.RecoveredWarningProvider = s.options.RecoveredWarningProvider
	return NewAgentRuntimePlan(options)
}

func SessionRuntimeOptions(plan launch.SessionPlan, baseDir string, mode launch.Mode) (AgentRuntimePlanOptions, error) {
	target := clientui.NormalizeSessionExecutionTarget(plan.ExecutionTarget)
	if target == nil || target.WorkspaceRoot == "" || target.EffectiveWorkdir == "" {
		return AgentRuntimePlanOptions{}, fmt.Errorf("session %q requires a workspace and working directory", plan.Descriptor.SessionID())
	}
	roots, err := executionRoots(target)
	if err != nil {
		return AgentRuntimePlanOptions{}, err
	}
	options, err := RuntimeOptionsForRoot(plan, baseDir, roots)
	if err != nil {
		return AgentRuntimePlanOptions{}, err
	}
	source := "interactive"
	options.AgentSelection = plan.ActivationAgentSelection
	if mode == launch.ModeHeadless {
		source = "run_prompt"
		options.Headless = true
	}
	options.StartLogLines = []string{
		fmt.Sprintf("app.%s.start session_id=%s workspace=%s workdir=%s model=%s", source, plan.Descriptor.SessionID(), target.WorkspaceRoot, target.EffectiveWorkdir, plan.ActiveSettings.Model),
		fmt.Sprintf("config.settings files=%+v", plan.Source.Files),
	}
	for _, line := range runlog.FormatConfigSourceLines(plan.Source.Sources) {
		options.StartLogLines = append(options.StartLogLines, "config.source "+line)
	}
	return options, nil
}

func RuntimeOptionsForRoot(plan launch.SessionPlan, baseDir string, roots runtimewire.ExecutionRoots) (AgentRuntimePlanOptions, error) {
	filesystem, err := roots.FilesystemContext(plan.ProjectID, baseDir, plan.ManagedWorktreeRoots)
	if err != nil {
		return AgentRuntimePlanOptions{}, err
	}
	return AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			RuntimeSettings:   plan.RuntimeSettings,
			MainWorkspaceRoot: roots.Workspace,
			FilesystemContext: filesystem,
		},
	}, nil
}

func runtimeUnavailableErr(sessionID string) error {
	return errors.Join(serverapi.ErrRuntimeUnavailable, fmt.Errorf("session %q has no active runtime available", strings.TrimSpace(sessionID)))
}
