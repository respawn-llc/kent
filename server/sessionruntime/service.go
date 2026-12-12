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
	"core/shared/textutil"
)

type API struct {
	metadataStore            *metadata.Store
	recoveredWarningProvider func() (string, bool, error)
	authority                *Authority
	runtimeClientFactory     runtimewire.RuntimeClientFactory
	managedWorktreeBaseDir   string
}

type APIOptions struct {
	RuntimeClientFactory     runtimewire.RuntimeClientFactory
	RecoveredWarningProvider func() (string, bool, error)
	ManagedWorktreeBaseDir   string
}

func NewAPI(metadataStore *metadata.Store, authority *Authority, options APIOptions) *API {
	return &API{
		metadataStore:            metadataStore,
		recoveredWarningProvider: options.RecoveredWarningProvider,
		authority:                authority,
		runtimeClientFactory:     options.RuntimeClientFactory,
		managedWorktreeBaseDir:   options.ManagedWorktreeBaseDir,
	}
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
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		return err
	}
	warningText := warning
	_, err = eventLog.AppendGeneratedRecoveredWarning(session.LocalEntryRecord{
		Visibility: session.EntryVisibilityOngoing,
		Role:       "warning",
		Text:       &warningText,
	})
	return err
}

func applyAgentSelection(store *session.Store, target *session.ChatSettingsState) (bool, error) {
	if target == nil {
		return false, nil
	}
	result, err := store.CommitChatSettingsState(*target)
	return result.Changed, err
}

func (s *API) ActivateSessionRuntime(ctx context.Context, req launch.SessionPlan) (err error) {
	sessionID := req.Descriptor.SessionID()
	var target serverapi.SessionTarget = serverapi.CanonicalSessionTarget{ID: sessionID}
	defer func() { err = serverapi.WithSessionTarget(target, err) }()
	if s == nil || s.authority == nil {
		return errors.New("session runtime authority is required")
	}
	identity, err := s.metadataStore.SessionIdentity(ctx, sessionID)
	if err != nil {
		return err
	}
	target = serverapi.ProjectedSessionTarget{Identity: identity}
	resource, err := s.authority.openRuntime(ctx, RuntimeOpenRequest{
		SessionID: sessionID,
	}, func(activationCtx context.Context, store *session.Store) (*AgentRuntimePlan, AgentResourceSelection, error) {
		agentSelectionChanged := false
		if req.ActivationAgentSelection != nil {
			target := *req.ActivationAgentSelection
			target.ConnectionID = store.Meta().ConnectionID
			var targetErr error
			agentSelectionChanged, targetErr = applyAgentSelection(store, &target)
			if targetErr != nil {
				return nil, nil, targetErr
			}
		}
		persisted := store.Meta().ChatSettings
		if persisted != nil && req.ThinkingOverrideExplicit {
			cloned := *persisted
			cloned.Thinking = nil
			persisted = &cloned
		}
		current := &session.ChatSettingsOverrides{
			Supervisor:     textutil.Value(req.ActiveSettings.Reviewer.Frequency),
			Thinking:       textutil.Value(req.ActiveSettings.ThinkingLevel),
			Fast:           textutil.Value(req.ActiveSettings.PriorityRequestMode),
			Questions:      &req.QuestionsEnabled,
			AutoCompaction: &req.AutoCompactionEnabled,
		}
		effective, resolveErr := session.ResolveEffectiveChatSettings(
			persisted,
			current,
			session.ChatSettings{
				Supervisor:     req.ActiveSettings.Reviewer.Frequency,
				Thinking:       req.ActiveSettings.ThinkingLevel,
				Fast:           req.ActiveSettings.PriorityRequestMode,
				Questions:      req.QuestionsEnabled,
				AutoCompaction: req.AutoCompactionEnabled,
			},
		)
		if resolveErr != nil {
			return nil, nil, resolveErr
		}
		req.ActiveSettings.Reviewer.Frequency = effective.Supervisor
		req.ActiveSettings.ThinkingLevel = effective.Thinking
		req.ActiveSettings.PriorityRequestMode = effective.Fast
		req.QuestionsEnabled = effective.Questions
		req.AutoCompactionEnabled = effective.AutoCompaction
		plan, planErr := s.interactiveRuntimePlan(ctx, req, sessionID.String())
		if planErr != nil {
			return nil, nil, planErr
		}
		if agentSelectionChanged {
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

func (s *API) interactiveRuntimePlan(ctx context.Context, req launch.SessionPlan, sessionID string) (AgentRuntimePlan, error) {
	if s == nil || s.metadataStore == nil {
		return AgentRuntimePlan{}, errors.New("metadata store is required")
	}
	target, err := s.metadataStore.ResolveSessionExecutionTarget(ctx, sessionID)
	if err != nil {
		return AgentRuntimePlan{}, err
	}
	if err := context.Cause(ctx); err != nil {
		return AgentRuntimePlan{}, err
	}
	projectID, err := s.metadataStore.ResolveSessionProjectID(ctx, sessionID)
	if err != nil {
		return AgentRuntimePlan{}, err
	}
	managedWorktreeRoots, err := s.metadataStore.ListManagedWorktreeRoots(ctx)
	if err != nil {
		return AgentRuntimePlan{}, err
	}
	req.ExecutionTarget = target
	req.ProjectID = projectID
	req.ManagedWorktreeRoots = managedWorktreeRoots
	options, err := SessionRuntimeOptions(req, s.managedWorktreeBaseDir, launch.ModeInteractive)
	if err != nil {
		return AgentRuntimePlan{}, err
	}
	options.ClientFactory = s.runtimeClientFactory
	options.RecoveredWarningProvider = s.recoveredWarningProvider
	return NewAgentRuntimePlan(options)
}

func SessionRuntimeOptions(plan launch.SessionPlan, baseDir string, mode launch.Mode) (AgentRuntimePlanOptions, error) {
	target := clientui.NormalizeSessionExecutionTarget(plan.ExecutionTarget)
	if target == nil || target.WorkspaceRoot == "" || target.EffectiveWorkdir == "" {
		return AgentRuntimePlanOptions{}, fmt.Errorf("session %q requires a workspace and working directory", plan.Descriptor.SessionID())
	}
	options, err := RuntimeOptionsForRoot(plan, baseDir, executionRoots(target))
	if err != nil {
		return AgentRuntimePlanOptions{}, err
	}
	source := "interactive"
	if mode == launch.ModeHeadless {
		source = "run_prompt"
		options.Headless = true
		options.AgentSelection = plan.ActivationAgentSelection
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
			ConnectionScope:       plan.ConnectionScope,
			MainWorkspaceRoot:     roots.Workspace,
			Settings:              plan.ActiveSettings,
			EnabledTools:          plan.EnabledTools,
			FilesystemContext:     filesystem,
			Sources:               plan.Source.Sources,
			QuestionsEnabled:      &plan.QuestionsEnabled,
			AutoCompactionEnabled: &plan.AutoCompactionEnabled,
		},
		ExplicitToolSelection: plan.ExplicitToolSelection,
	}, nil
}

func runtimeUnavailableErr(sessionID string) error {
	return errors.Join(serverapi.ErrRuntimeUnavailable, fmt.Errorf("session %q has no active runtime available", strings.TrimSpace(sessionID)))
}
