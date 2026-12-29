package onboarding

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"core/server/authservice"
	"core/server/llm"
	"core/server/onboardingimports"
	"core/shared/config"
	"core/shared/protoapi"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	"core/shared/serverapi"
	"core/shared/theme"
	"core/shared/toolspec"
)

type Finalizer struct {
	persistenceRoot string
	workspaceRoot   string
	settingsPath    string
	homeDir         string
	connections     *authservice.BootstrapService
	baseline        config.Settings
	baselineSources map[string]config.Origin
}

type Options struct {
	PersistenceRoot string
	WorkspaceRoot   string
	SettingsPath    string
	HomeDir         string
	Connections     *authservice.BootstrapService
	Baseline        config.Settings
	BaselineSources map[string]config.Origin
}

func NewFinalizer(options Options) (*Finalizer, error) {
	root := strings.TrimSpace(options.PersistenceRoot)
	if root == "" {
		return nil, errors.New("persistence root is required")
	}
	if options.Connections == nil {
		return nil, errors.New("connection setup owner is required")
	}
	if strings.TrimSpace(options.Baseline.Model) == "" {
		return nil, errors.New("published onboarding baseline is required")
	}
	settingsPath := strings.TrimSpace(options.SettingsPath)
	if settingsPath == "" {
		var err error
		settingsPath, err = config.ResolveSettingsFilePathInRoot(root)
		if err != nil {
			return nil, err
		}
	}
	homeDir := strings.TrimSpace(options.HomeDir)
	return &Finalizer{
		persistenceRoot: root,
		workspaceRoot:   strings.TrimSpace(options.WorkspaceRoot),
		settingsPath:    settingsPath,
		homeDir:         homeDir,
		connections:     options.Connections,
		baseline:        options.Baseline,
		baselineSources: maps.Clone(options.BaselineSources),
	}, nil
}

func (f *Finalizer) Finalize(_ context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	settingsPath := strings.TrimSpace(f.settingsPath)
	if exists, err := pathExists(settingsPath); err != nil {
		return nil, configWriteFailed(settingsPath, "validate", err)
	} else if exists {
		return nil, serverapi.OnboardingConfigAlreadyExists(settingsPath)
	}
	ledger := &mutationLedger{}
	path, err := f.connections.FinishSetup(settingsPath, f.baseline, func(ctx context.Context, initial config.Settings) (config.Settings, config.OnboardingWriteOptions, error) {
		settings, preserved, err := projectSettings(req, initial, f.baselineSources)
		options := config.OnboardingWriteOptions{PreservedDefaults: preserved}
		if err != nil {
			return config.Settings{}, options, err
		}
		if req.Supervisor == nil && settings.Reviewer.Frequency != "off" && !preserved["reviewer.model"] {
			provider, err := llm.ResolveRuntimeProviderCapabilities(initial)
			if err != nil {
				return config.Settings{}, options, err
			}
			if provider.IsOpenAIFirstParty {
				settings.Reviewer.Model = "gpt-6-luna"
				if preserved == nil {
					preserved = map[string]bool{}
				}
				preserved["reviewer.model"] = true
				options.PreservedDefaults = preserved
			}
		}
		if _, err := config.RenderSettingsTOMLForOnboarding(settings, options); err != nil {
			return config.Settings{}, options, invalidRequest("settings", "invalid")
		}
		if err := f.executeImports(ctx, req, ledger); err != nil {
			return config.Settings{}, options, err
		}
		return settings, options, nil
	})
	if err != nil {
		var finalizeErr *serverapi.OnboardingFinalizeError
		if errors.As(err, &finalizeErr) {
			return nil, err
		}
		if rollbackErr := ledger.rollback(); rollbackErr != nil {
			return nil, rollbackFailed(configWriteFailed(settingsPath, "write", err), rollbackErr)
		}
		if config.IsSettingsFileAlreadyExists(err) {
			return nil, serverapi.OnboardingConfigAlreadyExists(settingsPath)
		}
		if exists, statErr := pathExists(settingsPath); statErr == nil && exists {
			return nil, serverapi.OnboardingConfigAlreadyExists(settingsPath)
		}
		return nil, configWriteFailed(settingsPath, "write", err)
	}
	return &onboardingpb.FinalizeSuccess{SettingsPath: path}, nil
}

func projectSettings(req *onboardingpb.FinalizeRequest, settings config.Settings, sources map[string]config.Origin) (config.Settings, map[string]bool, error) {
	sources = maps.Clone(sources)
	if err := llm.ApplyConnectionModelDefaults(&settings, sources); err != nil {
		return config.Settings{}, nil, err
	}
	settings.EnabledTools = maps.Clone(settings.EnabledTools)
	preserved := map[string]bool{}
	for key, origin := range sources {
		if origin.Declares(key) {
			preserved[key] = true
		}
	}
	effectiveModel := settings.Model
	if req.Model != nil {
		model, err := modelChoiceValue(req.Model)
		if err != nil {
			return config.Settings{}, nil, err
		}
		if model != settings.Model {
			settings.Model = model
			effectiveModel = model
			if err := llm.ApplyDerivedModelContextBudget(&settings, model, settings.ModelContextWindow, settings.ContextCompactionThresholdTokens); err != nil {
				return config.Settings{}, nil, err
			}
		}
		preserved["model"] = true
	}
	if req.Theme != nil {
		themeValue := onboardingTheme(*req.Theme)
		settings.Theme = theme.Normalize(themeValue)
	}
	if req.ContextWindow != nil {
		if err := applyContextWindow(&settings, effectiveModel, req.ContextWindow); err != nil {
			return config.Settings{}, nil, err
		}
		if req.ContextWindow.Kind != onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_DEFAULT {
			preserved["model_context_window"] = true
		}
	}
	if req.Thinking != nil {
		value, err := thinkingChoiceValue(req.Thinking, effectiveModel, settings.ThinkingLevel, "thinking")
		if err != nil {
			return config.Settings{}, nil, err
		}
		settings.ThinkingLevel = value
		if req.Thinking.Kind != onboardingpb.ThinkingKind_THINKING_KIND_DEFAULT {
			preserved["thinking_level"] = true
		}
	}
	if req.Verbosity != nil {
		if !supportsVerbosity(settings, effectiveModel) {
			return config.Settings{}, nil, invalidRequest("verbosity", "unsupported_for_model")
		}
		value := onboardingVerbosity(*req.Verbosity)
		settings.ModelVerbosity = config.ModelVerbosity(value)
	}
	if req.AskQuestion != nil {
		if settings.EnabledTools == nil {
			settings.EnabledTools = map[toolspec.ID]bool{}
		}
		settings.EnabledTools[toolspec.ToolAskQuestion] = *req.AskQuestion
	}
	if req.Supervisor != nil {
		if err := applySupervisor(&settings, preserved, req.Supervisor); err != nil {
			return config.Settings{}, nil, err
		}
	}
	if req.Compaction != nil {
		if *req.Compaction == onboardingpb.CompactionMode_COMPACTION_MODE_NATIVE && !supportsNativeCompaction(settings, effectiveModel) {
			return config.Settings{}, nil, invalidRequest("compaction", "unsupported_for_provider")
		}
		value := onboardingCompaction(*req.Compaction)
		settings.CompactionMode = config.CompactionMode(value)
	}
	if len(req.DisabledSkillNames) > 0 {
		settings.SkillToggles = map[string]bool{}
		for index, name := range req.DisabledSkillNames {
			normalized := config.NormalizeSkillName(name)
			if _, exists := settings.SkillToggles[normalized]; exists {
				return config.Settings{}, nil, invalidRequest(fmt.Sprintf("disabled_skill_names.%d", index), "duplicate")
			}
			settings.SkillToggles[normalized] = false
		}
	}
	if len(preserved) == 0 {
		preserved = nil
	}
	return settings, preserved, nil
}

func modelChoiceValue(choice *onboardingpb.ModelChoice) (string, error) {
	if choice.Kind == onboardingpb.ModelKind_MODEL_KIND_KNOWN {
		model := strings.TrimSpace(choice.GetModelId())
		if _, ok := llm.LookupModelCapabilityContract(model); !ok {
			return "", invalidRequest("model.model_id", "unknown_model")
		}
		return model, nil
	}
	return strings.TrimSpace(choice.GetAlias()), nil
}

func applyContextWindow(settings *config.Settings, model string, choice *onboardingpb.ContextWindowChoice) error {
	switch choice.Kind {
	case onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_DEFAULT:
		defaults := config.DefaultOnboardingSettings()
		if err := llm.ApplyDerivedModelContextBudget(settings, model, defaults.ModelContextWindow, defaults.ContextCompactionThresholdTokens); err != nil {
			return err
		}
	case onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_LARGE:
		meta, err := llm.ModelContextForSettings(*settings, model)
		if err != nil {
			return err
		}
		if meta == nil || meta.LargeContextWindowTokens == nil {
			return invalidRequest("context_window.kind", "unsupported_for_model")
		}
		settings.ModelContextWindow = *meta.LargeContextWindowTokens
	case onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_CUSTOM:
		settings.ModelContextWindow = int(choice.GetTokens())
	}
	settings.ContextCompactionThresholdTokens = settings.ModelContextWindow * 95 / 100
	return nil
}

func thinkingChoiceValue(choice *onboardingpb.ThinkingChoice, model, defaultEffort, field string) (string, error) {
	switch choice.Kind {
	case onboardingpb.ThinkingKind_THINKING_KIND_DEFAULT:
		return defaultEffort, nil
	case onboardingpb.ThinkingKind_THINKING_KIND_DISABLED:
		if llm.SupportsReasoningEffortModel(model) && !contains(llm.SupportedThinkingLevelsModel(model), "none") {
			return "", invalidRequest(field+".kind", "unsupported_for_model")
		}
		return llm.ProviderThinkingEffort(model, ""), nil
	case onboardingpb.ThinkingKind_THINKING_KIND_LEVEL:
		level := strings.TrimSpace(choice.GetLevel())
		if !contains(llm.SupportedThinkingLevelsModel(model), level) {
			return "", invalidRequest(field+".level", "unsupported_for_model")
		}
		return level, nil
	}
	return strings.TrimSpace(choice.GetValue()), nil
}

func applySupervisor(settings *config.Settings, preserved map[string]bool, choice *onboardingpb.SupervisorChoice) error {
	settings.Reviewer.Frequency = onboardingSupervisorFrequency(choice.Frequency)
	// A submitted Supervisor choice describes the whole visible selection:
	// absent overrides mean inheritance. An absent Supervisor preserves baseline.
	if choice.Model == nil {
		delete(preserved, "reviewer.model")
	}
	if choice.Thinking == nil {
		delete(preserved, "reviewer.thinking_level")
	}
	if choice.Model != nil {
		model, err := modelChoiceValue(choice.Model)
		if err != nil {
			return err
		}
		settings.Reviewer.Model = model
		preserved["reviewer.model"] = true
	}
	reviewerModel := settings.Model
	if preserved["reviewer.model"] {
		reviewerModel = settings.Reviewer.Model
	}
	if choice.Thinking != nil {
		if choice.Thinking.Kind == onboardingpb.ThinkingKind_THINKING_KIND_DEFAULT {
			return nil
		}
		thinking, err := thinkingChoiceValue(choice.Thinking, reviewerModel, settings.ThinkingLevel, "supervisor.thinking")
		if err != nil {
			return err
		}
		settings.Reviewer.ThinkingLevel = thinking
		preserved["reviewer.thinking_level"] = true
	}
	return nil
}

func onboardingTheme(value onboardingpb.Theme) string {
	return map[onboardingpb.Theme]string{
		onboardingpb.Theme_THEME_AUTO:  "auto",
		onboardingpb.Theme_THEME_LIGHT: "light",
		onboardingpb.Theme_THEME_DARK:  "dark",
	}[value]
}

func onboardingVerbosity(value onboardingpb.Verbosity) string {
	return map[onboardingpb.Verbosity]string{
		onboardingpb.Verbosity_VERBOSITY_LOW:    "low",
		onboardingpb.Verbosity_VERBOSITY_MEDIUM: "medium",
		onboardingpb.Verbosity_VERBOSITY_HIGH:   "high",
	}[value]
}

func onboardingSupervisorFrequency(value onboardingpb.SupervisorFrequency) string {
	return map[onboardingpb.SupervisorFrequency]string{
		onboardingpb.SupervisorFrequency_SUPERVISOR_FREQUENCY_OFF:   "off",
		onboardingpb.SupervisorFrequency_SUPERVISOR_FREQUENCY_EDITS: "edits",
		onboardingpb.SupervisorFrequency_SUPERVISOR_FREQUENCY_ALL:   "all",
	}[value]
}

func onboardingCompaction(value onboardingpb.CompactionMode) string {
	return map[onboardingpb.CompactionMode]string{
		onboardingpb.CompactionMode_COMPACTION_MODE_NATIVE: "native",
		onboardingpb.CompactionMode_COMPACTION_MODE_LOCAL:  "local",
		onboardingpb.CompactionMode_COMPACTION_MODE_NONE:   "none",
	}[value]
}

func supportsNativeCompaction(settings config.Settings, model string) bool {
	caps, err := llm.ResolveRuntimeProviderCapabilities(settings)
	if err != nil {
		return false
	}
	return caps.SupportsResponsesCompact
}

func supportsVerbosity(settings config.Settings, model string) bool {
	caps, err := llm.ResolveRuntimeProviderCapabilities(settings)
	if err != nil {
		return llm.VerbositySupportForModelAndProvider(model, llm.ProviderCapabilities{}).Supported
	}
	return llm.VerbositySupportForModelAndProvider(model, caps).Supported
}

func (f *Finalizer) executeImports(ctx context.Context, req *onboardingpb.FinalizeRequest, ledger *mutationLedger) error {
	skillsRequested := importRequested(req.SkillsImport)
	commandsRequested := importRequested(req.CommandsImport)
	if !skillsRequested && !commandsRequested {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return canceled(onboardingpb.CancelPhase_CANCEL_PHASE_DISCOVERING_IMPORTS)
	}
	skills := filepath.Join(f.persistenceRoot, "skills")
	prompts := filepath.Join(f.persistenceRoot, "prompts")
	if skillsRequested {
		if err := checkImportTargets(req.SkillsImport, onboardingpb.ImportKind_IMPORT_KIND_SKILLS, skills); err != nil {
			return err
		}
	}
	if commandsRequested {
		if err := checkImportTargets(req.CommandsImport, onboardingpb.ImportKind_IMPORT_KIND_COMMANDS, prompts, filepath.Join(f.persistenceRoot, "commands")); err != nil {
			return err
		}
	}
	workspaceRoot := strings.TrimSpace(f.workspaceRoot)
	var workspaceRootPtr *string
	if workspaceRoot != "" {
		workspaceRootPtr = &workspaceRoot
	}
	discovery, err := onboardingimports.Discover(onboardingimports.Options{ConfigRoot: f.persistenceRoot, WorkspaceRoot: workspaceRootPtr, HomeDir: f.homeDir})
	if err != nil {
		return importFailed(&onboardingpb.ImportFailedDetails{Operation: onboardingpb.ImportOperation_IMPORT_OPERATION_DISCOVER}, err)
	}
	if err := executeSelection(ctx, ledger, discovery.Skills.Choices, discovery.Errors, req.SkillsImport, skills, onboardingpb.ImportKind_IMPORT_KIND_SKILLS); err != nil {
		return rollbackAfterImportError(err, ledger)
	}
	if err := executeSelection(ctx, ledger, discovery.Commands.Choices, discovery.Errors, req.CommandsImport, prompts, onboardingpb.ImportKind_IMPORT_KIND_COMMANDS); err != nil {
		return rollbackAfterImportError(err, ledger)
	}
	return nil
}

func checkImportTargets(selection *onboardingpb.ImportSelection, kind onboardingpb.ImportKind, targets ...string) error {
	for _, target := range targets {
		blocked, err := targetUnavailableForImport(target)
		if err != nil {
			return importFailed(&onboardingpb.ImportFailedDetails{
				ImportKind: &kind, Operation: onboardingpb.ImportOperation_IMPORT_OPERATION_PREPARE_TARGET,
			}, err)
		}
		if blocked {
			return importUnavailable(selection, kind, onboardingpb.ImportUnavailableReason_IMPORT_UNAVAILABLE_REASON_TARGET_EXISTS)
		}
	}
	return nil
}

func rollbackAfterImportError(primary error, ledger *mutationLedger) error {
	if ledger == nil || len(ledger.ops) == 0 {
		return primary
	}
	if rollbackErr := ledger.rollback(); rollbackErr != nil {
		return rollbackFailed(primary, rollbackErr)
	}
	return primary
}

func importRequested(selection *onboardingpb.ImportSelection) bool {
	return selection != nil && selection.Mode == onboardingpb.ImportMode_IMPORT_MODE_SYMLINK_SOURCE
}

func executeSelection(ctx context.Context, ledger *mutationLedger, choices []onboardingimports.Choice, discoveryErrors []onboardingimports.Error, selection *onboardingpb.ImportSelection, target string, kind onboardingpb.ImportKind) error {
	if selection == nil || selection.Mode == onboardingpb.ImportMode_IMPORT_MODE_NONE {
		return nil
	}
	choice, err := selectedImportChoice(choices, discoveryErrors, selection, kind)
	if err != nil {
		return err
	}
	sourceRoot := strings.TrimSpace(derefString(choice.Ref.SourceRoot))
	if sourceRoot == "" {
		return importUnavailable(selection, kind, onboardingpb.ImportUnavailableReason_IMPORT_UNAVAILABLE_REASON_NOT_DISCOVERED)
	}
	if err := ctx.Err(); err != nil {
		return canceled(onboardingpb.CancelPhase_CANCEL_PHASE_IMPORTING)
	}
	if err := executeSymlink(ledger, target, sourceRoot); err != nil {
		return importFailed(&onboardingpb.ImportFailedDetails{
			ImportKind: &kind, ImportProviderId: selection.ImportProviderId, SourceRootPath: selection.SourceRootPath, Operation: onboardingpb.ImportOperation_IMPORT_OPERATION_CREATE_SYMLINK,
		}, err)
	}
	return nil
}

func selectedImportChoice(choices []onboardingimports.Choice, discoveryErrors []onboardingimports.Error, selection *onboardingpb.ImportSelection, kind onboardingpb.ImportKind) (onboardingimports.Choice, error) {
	providerID := onboardingimports.ProviderID(strings.TrimSpace(*selection.ImportProviderId))
	root := filepath.Clean(strings.TrimSpace(*selection.SourceRootPath))
	for _, choice := range choices {
		if choiceMatchesRef(choice, providerID, root) {
			return choice, nil
		}
	}
	if err := rootDiscoveryError(discoveryErrors, providerID, root, kind); err != nil {
		return onboardingimports.Choice{}, importDiscoveryFailed(selection, kind, err)
	}
	return onboardingimports.Choice{}, importUnavailable(selection, kind, onboardingpb.ImportUnavailableReason_IMPORT_UNAVAILABLE_REASON_NOT_DISCOVERED)
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func choiceMatchesRef(choice onboardingimports.Choice, providerID onboardingimports.ProviderID, root string) bool {
	return choice.Ref.Mode == onboardingimports.ChoiceModeSymlinkSource &&
		choice.Ref.ProviderID != nil &&
		*choice.Ref.ProviderID == providerID &&
		choice.Ref.SourceRoot != nil &&
		filepath.Clean(*choice.Ref.SourceRoot) == root
}

func rootDiscoveryError(discoveryErrors []onboardingimports.Error, providerID onboardingimports.ProviderID, root string, kind onboardingpb.ImportKind) error {
	for _, discoveryErr := range sortedDiscoveryErrors(discoveryErrors) {
		if discoveryErr.ProviderID == nil || *discoveryErr.ProviderID != providerID || discoveryErr.Path == nil || filepath.Clean(*discoveryErr.Path) != root || !discoveryErrorMatchesKind(discoveryErr, kind) {
			continue
		}
		return discoveryError(discoveryErr)
	}
	return nil
}

func sortedDiscoveryErrors(discoveryErrors []onboardingimports.Error) []onboardingimports.Error {
	out := append([]onboardingimports.Error(nil), discoveryErrors...)
	sort.Slice(out, func(i, j int) bool {
		leftPath, rightPath := derefString(out[i].Path), derefString(out[j].Path)
		if leftPath != rightPath {
			return leftPath < rightPath
		}
		return out[i].Operation < out[j].Operation
	})
	return out
}

func discoveryErrorMatchesKind(discoveryErr onboardingimports.Error, kind onboardingpb.ImportKind) bool {
	switch kind {
	case onboardingpb.ImportKind_IMPORT_KIND_SKILLS:
		return discoveryErr.Operation == "inspect_skill_root" || discoveryErr.Operation == "discover_skills"
	case onboardingpb.ImportKind_IMPORT_KIND_COMMANDS:
		return discoveryErr.Operation == "inspect_command_root" || discoveryErr.Operation == "discover_commands"
	default:
		return false
	}
}

func discoveryError(discoveryErr onboardingimports.Error) error {
	if strings.TrimSpace(discoveryErr.Operation) == "" {
		return errors.New(discoveryErr.Message)
	}
	return fmt.Errorf("%s: %s", discoveryErr.Operation, discoveryErr.Message)
}

func importDiscoveryFailed(selection *onboardingpb.ImportSelection, kind onboardingpb.ImportKind, err error) error {
	return importFailed(&onboardingpb.ImportFailedDetails{
		ImportKind: &kind, ImportProviderId: selection.ImportProviderId, SourceRootPath: selection.SourceRootPath, Operation: onboardingpb.ImportOperation_IMPORT_OPERATION_DISCOVER,
	}, err)
}

func importFailed(details *onboardingpb.ImportFailedDetails, cause error) error {
	details.Cause = cause.Error()
	return &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code:   string(serverapi.ErrOnboardingFinalizeImportFailed),
		Detail: &onboardingpb.FinalizeError_ImportFailed{ImportFailed: details},
	}, Cause: cause}
}

func canceled(phase onboardingpb.CancelPhase) error {
	return &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code:   string(serverapi.ErrOnboardingFinalizeCanceled),
		Detail: &onboardingpb.FinalizeError_Canceled{Canceled: &onboardingpb.CanceledDetails{Phase: phase}},
	}}
}

func importUnavailable(selection *onboardingpb.ImportSelection, kind onboardingpb.ImportKind, reason onboardingpb.ImportUnavailableReason) error {
	return &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code: string(serverapi.ErrOnboardingFinalizeImportUnavailable),
		Detail: &onboardingpb.FinalizeError_ImportUnavailable{ImportUnavailable: &onboardingpb.ImportUnavailableDetails{
			ImportKind: kind, Mode: selection.Mode, Reason: reason,
			ImportProviderId: selection.ImportProviderId, SourceRootPath: selection.SourceRootPath,
		}},
	}}
}

func invalidRequest(field, code string) error {
	return &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code: string(serverapi.ErrOnboardingFinalizeInvalidRequest),
		Detail: &onboardingpb.FinalizeError_InvalidRequest{InvalidRequest: &onboardingpb.InvalidRequestDetails{
			FieldErrors: []*onboardingpb.FieldError{{Field: field, Code: code}},
		}},
	}}
}

func configWriteFailed(path, op string, cause error) error {
	return &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code: string(serverapi.ErrOnboardingFinalizeConfigWriteFailed),
		Detail: &onboardingpb.FinalizeError_ConfigWriteFailed{ConfigWriteFailed: &onboardingpb.ConfigWriteFailedDetails{
			SettingsPath: path, Operation: op, Cause: cause.Error(),
		}},
	}, Cause: cause}
}

func rollbackPrimary(primary error) *onboardingpb.RollbackPrimaryFailure {
	var finalizeErr *serverapi.OnboardingFinalizeError
	if errors.As(primary, &finalizeErr) {
		switch d := finalizeErr.Failure.Detail.(type) {
		case *onboardingpb.FinalizeError_InvalidRequest:
			return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_InvalidRequest{InvalidRequest: d.InvalidRequest}}
		case *onboardingpb.FinalizeError_ConfigAlreadyExists:
			return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_ConfigAlreadyExists{ConfigAlreadyExists: d.ConfigAlreadyExists}}
		case *onboardingpb.FinalizeError_ImportUnavailable:
			return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_ImportUnavailable{ImportUnavailable: d.ImportUnavailable}}
		case *onboardingpb.FinalizeError_ImportFailed:
			return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_ImportFailed{ImportFailed: d.ImportFailed}}
		case *onboardingpb.FinalizeError_ConfigWriteFailed:
			return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_ConfigWriteFailed{ConfigWriteFailed: d.ConfigWriteFailed}}
		case *onboardingpb.FinalizeError_Canceled:
			return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_Canceled{Canceled: d.Canceled}}
		}
	}
	return &onboardingpb.RollbackPrimaryFailure{Failure: &onboardingpb.RollbackPrimaryFailure_InternalFailure{InternalFailure: protoapi.InternalFailureToProto(primary)}}
}

func rollbackFailed(primary error, rollback error) error {
	rollbackDetail := &onboardingpb.RollbackFailureFact{Operation: "rollback", Cause: rollback.Error()}
	var rollbackErr rollbackFailure
	if errors.As(rollback, &rollbackErr) {
		rollbackDetail.Operation = rollbackErr.operation
		rollbackDetail.Cause = rollbackErr.cause.Error()
	}
	return &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code: string(serverapi.ErrOnboardingFinalizeRollbackFailed),
		Detail: &onboardingpb.FinalizeError_RollbackFailed{RollbackFailed: &onboardingpb.RollbackFailedDetails{
			Primary: rollbackPrimary(primary), Rollback: rollbackDetail,
		}},
	}, Cause: errors.Join(primary, rollback)}
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func pathExists(path string) (bool, error) {
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else {
		return false, err
	}
}

type mutationLedger struct {
	ops []rollbackOp
}

type rollbackOp struct {
	operation string
	op        func() error
}

type rollbackFailure struct {
	operation string
	cause     error
}

func (e rollbackFailure) Error() string {
	return e.operation + ": " + e.cause.Error()
}

func (e rollbackFailure) Unwrap() error {
	return e.cause
}

func (l *mutationLedger) add(operation string, op func() error) {
	l.ops = append(l.ops, rollbackOp{operation: operation, op: op})
}

func (l *mutationLedger) rollback() error {
	var out error
	for i := len(l.ops) - 1; i >= 0; i-- {
		if err := l.ops[i].op(); err != nil {
			out = errors.Join(out, rollbackFailure{operation: l.ops[i].operation, cause: err})
		}
	}
	return out
}

func executeSymlink(ledger *mutationLedger, target, source string) error {
	if info, err := os.Stat(source); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("source is not directory")
	}
	targetState, err := inspectImportTarget(target)
	if err != nil {
		return err
	}
	if targetState.unavailable {
		return fmt.Errorf("target exists")
	}
	if targetState.emptyDirectory {
		if err := os.Remove(target); err != nil {
			return err
		}
		ledger.add("restore_empty_dir", func() error { return os.Mkdir(target, 0o755) })
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.Symlink(source, target); err != nil {
		return err
	}
	ledger.add("remove_created_path", func() error {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
	return nil
}

func targetUnavailableForImport(path string) (bool, error) {
	targetState, err := inspectImportTarget(path)
	if err != nil {
		return false, err
	}
	return targetState.unavailable, nil
}

type importTargetState struct {
	unavailable    bool
	emptyDirectory bool
}

func inspectImportTarget(path string) (importTargetState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return importTargetState{}, nil
	}
	if err != nil {
		return importTargetState{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return importTargetState{unavailable: true}, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return importTargetState{}, err
	}
	if len(entries) > 0 {
		return importTargetState{unavailable: true}, nil
	}
	return importTargetState{emptyDirectory: true}, nil
}
