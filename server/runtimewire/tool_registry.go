package runtimewire

import (
	"core/prompts"
	"core/server/runtimewire/toolcontracts"
	"core/server/tools"
	askquestion "core/server/tools"
	triggerhandofftool "core/server/tools"
	edittool "core/server/tools/edit"
	patchtool "core/server/tools/patch"
	readimagetool "core/server/tools/readimage"
	shelltool "core/server/tools/shell"
	"core/server/tools/shell/postprocess"
	"core/shared/config"
	"core/shared/jsoncontract"
	"core/shared/runtimeids"
	"core/shared/toolspec"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Logger interface {
	Logf(format string, args ...any)
}

// errWorkspaceRootRequired is returned when a local tool registry binding is created or rebound without a workspace root.
var errWorkspaceRootRequired = errors.New("workspace root is required")

type LocalToolRuntimeContext struct {
	WorkspacePermissions            *tools.WorkspacePermissions
	FilesystemContext               tools.FilesystemContext
	OwnerSessionID                  string
	ExecutionCorrelation            *runtimeids.ExecutionCorrelation
	ShellOutputMaxChars             int
	ModelContextWindow              int
	EstimateText                    func(string) int
	AllowNonCwdEdits                bool
	SupportsVision                  func() bool
	SupportsDocuments               func() bool
	RawImageOriginalDetail          func() bool
	AskQuestionBroker               *askquestion.AskQuestionBroker
	QuestionsEnabledGetter          func() bool
	BackgroundShellManager          *shelltool.Manager
	ShellPostprocessor              *postprocess.Runner
	TriggerHandoffController        func() triggerhandofftool.TriggerHandoffController
	OutsideWorkspaceEditApprover    tools.FileAccessApprover
	OutsideWorkspaceReadApprover    tools.FileAccessApprover
	ViewImageOutsideWorkspaceLogger readimagetool.OutsideWorkspaceAuditLogger
	EditPathDenyPolicy              tools.PathDenyPolicy
}

type LocalToolRegistryBinding struct {
	configRoot string
	registry   *tools.Registry
	ctx        LocalToolRuntimeContext
	enabled    []toolspec.ID
	mu         sync.Mutex
}

func BuildLocalRuntimeHandler(def tools.Definition, ctx LocalToolRuntimeContext) (tools.Handler, error) {
	access := tools.FileAccessPolicyConfig{
		Context:               ctx.FilesystemContext,
		Permissions:           ctx.WorkspacePermissions,
		AllowOutsideWorkspace: ctx.AllowNonCwdEdits,
	}
	switch def.LocalRuntimeBuilder() {
	case tools.LocalRuntimeBuilderExecCommand:
		workingDirectory := ctx.FilesystemContext.Access.WorkingDirectory.LexicalPath
		if ctx.BackgroundShellManager == nil {
			return nil, fmt.Errorf("exec_command background manager is unavailable")
		}
		return shelltool.NewExecCommandToolWithConfig(workingDirectory, ctx.ShellOutputMaxChars, ctx.ModelContextWindow, ctx.BackgroundShellManager, ctx.OwnerSessionID, shelltool.ExecCommandToolConfig{
			Postprocessor:        ctx.ShellPostprocessor,
			ExecutionCorrelation: ctx.ExecutionCorrelation,
			EstimateText:         ctx.EstimateText,
		}), nil
	case tools.LocalRuntimeBuilderWriteStdin:
		if ctx.BackgroundShellManager == nil {
			return nil, fmt.Errorf("write_stdin background manager is unavailable")
		}
		return shelltool.NewWriteStdinTool(ctx.BackgroundShellManager), nil
	case tools.LocalRuntimeBuilderPatch, tools.LocalRuntimeBuilderEdit:
		if ctx.OutsideWorkspaceEditApprover == nil {
			return nil, fmt.Errorf("%s outside-workspace approver is unavailable", def.ID)
		}
		access.Approver = ctx.OutsideWorkspaceEditApprover
		access.PathDenyPolicy = ctx.EditPathDenyPolicy
		if def.LocalRuntimeBuilder() == tools.LocalRuntimeBuilderPatch {
			return patchtool.New(access)
		}
		return edittool.New(access)
	case tools.LocalRuntimeBuilderAskQuestion:
		if ctx.AskQuestionBroker == nil {
			return nil, fmt.Errorf("ask_question broker is unavailable")
		}
		return askquestion.NewAskQuestionTool(ctx.AskQuestionBroker, ctx.QuestionsEnabledGetter), nil
	case tools.LocalRuntimeBuilderTriggerHandoff:
		if ctx.TriggerHandoffController == nil {
			return nil, fmt.Errorf("trigger_handoff controller is unavailable")
		}
		return triggerhandofftool.NewTriggerHandoffTool(ctx.TriggerHandoffController), nil
	case tools.LocalRuntimeBuilderViewImage:
		if ctx.OutsideWorkspaceReadApprover == nil {
			return nil, fmt.Errorf("view_image outside-workspace approver is unavailable")
		}
		access.Approver = ctx.OutsideWorkspaceReadApprover
		return readimagetool.New(readimagetool.Config{
			Access:                 access,
			Supported:              ctx.SupportsVision,
			SupportsDocuments:      ctx.SupportsDocuments,
			Audit:                  ctx.ViewImageOutsideWorkspaceLogger,
			RawImageOriginalDetail: ctx.RawImageOriginalDetail,
		})
	default:
		return nil, fmt.Errorf("unsupported local runtime builder %q for tool %q", def.LocalRuntimeBuilder(), def.ID)
	}
}

func (b *LocalToolRegistryBinding) ReplaceEnabledTools(enabled []toolspec.ID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx := b.ctx
	if enabledToolsContainShell(enabled) && ctx.ModelContextWindow <= 0 {
		return errors.New("model context window is required for shell tools")
	}
	if enabledToolsNeedEditDenyPolicy(enabled) {
		policy, err := generatedAssetsEditDenyPolicy(b.configRoot)
		if err != nil {
			return err
		}
		ctx.EditPathDenyPolicy = policy
	}
	return b.installLocked(append([]toolspec.ID(nil), enabled...), ctx)
}

func (b *LocalToolRegistryBinding) ReplaceFilesystemContext(next tools.FilesystemContext) error {
	if b == nil {
		return fmt.Errorf("local tool registry binding is required")
	}
	if err := validateFilesystemContext(next); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx := b.ctx
	ctx.FilesystemContext = next
	return b.installLocked(b.enabled, ctx)
}

func (b *LocalToolRegistryBinding) FilesystemContext() tools.FilesystemContext {
	if b == nil {
		return tools.FilesystemContext{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ctx.FilesystemContext
}

func (b *LocalToolRegistryBinding) RetainExecutionTarget(root tools.FilesystemRoot) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ctx.WorkspacePermissions.Retain(root)
}

// BindExecutionCorrelation binds the exact execution scope for subsequently constructed local tool handlers.
// Passing nil returns the registered resource to its unscoped idle state.
func (b *LocalToolRegistryBinding) BindExecutionCorrelation(correlation *runtimeids.ExecutionCorrelation) error {
	if b == nil {
		return fmt.Errorf("local tool registry binding is required")
	}
	if correlation != nil {
		if err := correlation.Validate(); err != nil {
			return fmt.Errorf("validate execution correlation: %w", err)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx := b.ctx
	ctx.ExecutionCorrelation = correlation
	return b.installLocked(b.enabled, ctx)
}

func (b *LocalToolRegistryBinding) installLocked(enabled []toolspec.ID, ctx LocalToolRuntimeContext) error {
	handlers, err := localRuntimeHandlers(enabled, ctx)
	if err != nil {
		return err
	}
	if err := b.registry.ReplaceHandlers(handlers...); err != nil {
		return err
	}
	b.enabled, b.ctx = enabled, ctx
	return nil
}

func localRuntimeHandlers(enabled []toolspec.ID, ctx LocalToolRuntimeContext) ([]tools.HandlerRegistration, error) {
	handlers := make([]tools.HandlerRegistration, 0, len(enabled))
	enabledSet := make(map[toolspec.ID]struct{}, len(enabled))
	for _, id := range enabled {
		enabledSet[id] = struct{}{}
	}
	for _, id := range tools.CatalogIDs() {
		if _, ok := enabledSet[id]; !ok {
			continue
		}
		if id == toolspec.ToolCompleteNode {
			continue
		}
		def, ok := tools.DefinitionFor(id)
		if !ok {
			return nil, fmt.Errorf("missing tool definition for %q", id)
		}
		if !def.AvailableInLocalRuntime() {
			continue
		}
		handler, err := BuildLocalRuntimeHandler(def, ctx)
		if err != nil {
			return nil, err
		}
		handlers = append(handlers, tools.HandlerRegistration{ID: id, Handler: handler})
	}
	return handlers, nil
}

type LocalToolRegistryOptions struct {
	WorkspaceMembership      WorkspaceMembership
	FilesystemContext        tools.FilesystemContext
	OwnerSessionID           string
	ExecutionCorrelation     *runtimeids.ExecutionCorrelation
	Enabled                  []toolspec.ID
	MinimumExecToBgTime      time.Duration
	ShellOutputMaxChars      int
	ModelContextWindow       int
	EstimateText             func(string) int
	AllowNonCwdEdits         bool
	SupportsVision           func() bool
	SupportsDocuments        func() bool
	RawImageOriginalDetail   func() bool
	Logger                   Logger
	Background               *shelltool.Manager
	ShellPostprocessor       *postprocess.Runner
	TriggerHandoffController func() triggerhandofftool.TriggerHandoffController
	QuestionsEnabledGetter   func() bool
	GlobalConfigDir          string
	Debug                    bool
}

func NewLocalToolRegistryBinding(opts LocalToolRegistryOptions) (*LocalToolRegistryBinding, *askquestion.AskQuestionBroker, *shelltool.Manager, error) {
	if err := validateFilesystemContext(opts.FilesystemContext); err != nil {
		return nil, nil, nil, err
	}
	if opts.ExecutionCorrelation != nil {
		if err := opts.ExecutionCorrelation.Validate(); err != nil {
			return nil, nil, nil, fmt.Errorf("validate execution correlation: %w", err)
		}
	}
	broker := askquestion.NewAskQuestionBroker()
	background := opts.Background
	if background == nil {
		var err error
		background, err = shelltool.NewManager(opts.GlobalConfigDir, shelltool.WithMinimumExecToBgTime(opts.MinimumExecToBgTime))
		if err != nil {
			return nil, nil, nil, err
		}
	}
	background.SetMinimumExecToBgTime(opts.MinimumExecToBgTime)
	patchOutsideWorkspaceApprover := NewOutsideWorkspaceApprover(broker)
	readOutsideWorkspaceApprover := NewOutsideWorkspaceApprover(broker)
	staticContracts, err := toolcontracts.Prepare(jsoncontract.NewPreparer(opts.Debug))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("prepare local static tool contracts: %w", err)
	}
	registry, err := tools.NewStaticToolRegistry(staticContracts)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create local static tool registry: %w", err)
	}
	ctx := LocalToolRuntimeContext{
		WorkspacePermissions:         tools.NewWorkspacePermissions(workspaceRootLookup(opts.WorkspaceMembership, opts.Debug)),
		FilesystemContext:            opts.FilesystemContext,
		OwnerSessionID:               opts.OwnerSessionID,
		ExecutionCorrelation:         opts.ExecutionCorrelation,
		ShellOutputMaxChars:          opts.ShellOutputMaxChars,
		ModelContextWindow:           opts.ModelContextWindow,
		EstimateText:                 opts.EstimateText,
		AllowNonCwdEdits:             opts.AllowNonCwdEdits,
		SupportsVision:               opts.SupportsVision,
		SupportsDocuments:            opts.SupportsDocuments,
		RawImageOriginalDetail:       opts.RawImageOriginalDetail,
		AskQuestionBroker:            broker,
		QuestionsEnabledGetter:       opts.QuestionsEnabledGetter,
		BackgroundShellManager:       background,
		ShellPostprocessor:           opts.ShellPostprocessor,
		TriggerHandoffController:     opts.TriggerHandoffController,
		OutsideWorkspaceEditApprover: patchOutsideWorkspaceApprover,
		OutsideWorkspaceReadApprover: readOutsideWorkspaceApprover,
		ViewImageOutsideWorkspaceLogger: readimagetool.OutsideWorkspaceAuditLogger(func(entry readimagetool.OutsideWorkspaceAudit) {
			if opts.Logger == nil {
				return
			}
			opts.Logger.Logf(
				"tool.view_image.outside_workspace.approved requested=%q resolved=%q reason=%s",
				entry.RequestedPath,
				entry.ResolvedPath,
				entry.Reason,
			)
		}),
	}
	binding := &LocalToolRegistryBinding{
		configRoot: opts.GlobalConfigDir,
		registry:   registry,
		ctx:        ctx,
	}
	if err := binding.ReplaceEnabledTools(opts.Enabled); err != nil {
		return nil, nil, nil, err
	}
	return binding, broker, background, nil
}

func NewFilesystemContext(workdir string, targetRoot string, projectID string) (tools.FilesystemContext, error) {
	if strings.TrimSpace(projectID) == "" {
		return tools.FilesystemContext{}, errors.New("Project identity is required")
	}
	working, err := requiredRootForPath(workdir)
	if err != nil {
		return tools.FilesystemContext{}, fmt.Errorf("resolve working directory: %w", err)
	}
	target, err := requiredRootForPath(targetRoot)
	if err != nil {
		return tools.FilesystemContext{}, fmt.Errorf("resolve execution target root: %w", err)
	}
	ctx := tools.FilesystemContext{Access: tools.FileAccessScope{
		WorkingDirectory: working, ExecutionTargetRoot: target, ProjectID: projectID,
	}}
	if err := validateFilesystemContext(ctx); err != nil {
		return tools.FilesystemContext{}, err
	}
	return ctx, nil
}

type ExecutionRoots struct {
	Workspace string
	Worktree  *string
	Workdir   string
}

func (r ExecutionRoots) targetRoot() string {
	if r.Worktree != nil {
		return *r.Worktree
	}
	return r.Workspace
}

func (r ExecutionRoots) FilesystemContext(projectID, baseDir string, managedRoots []string) (tools.FilesystemContext, error) {
	filesystem, err := NewFilesystemContext(r.Workdir, r.targetRoot(), projectID)
	if err != nil {
		return tools.FilesystemContext{}, err
	}
	if strings.TrimSpace(baseDir) != "" {
		filesystem.ManagedWorktree, err = tools.NewManagedWorktreePathContext(baseDir, r.Worktree, managedRoots)
		if err != nil {
			return tools.FilesystemContext{}, err
		}
	}
	return filesystem, nil
}

func (r ExecutionRoots) Rebind(projectID string, managed *tools.ManagedWorktreePathContext) (tools.FilesystemContext, error) {
	next, err := NewFilesystemContext(r.Workdir, r.targetRoot(), projectID)
	if err != nil {
		return tools.FilesystemContext{}, err
	}
	next.ManagedWorktree, err = managed.WithCurrentWorktreeRoot(r.Worktree)
	return next, err
}

func requiredRootForPath(root string) (tools.FilesystemRoot, error) {
	resolved, err := trustedRootForPath(root)
	if err != nil {
		return tools.FilesystemRoot{}, err
	}
	if resolved.Info == nil {
		return tools.FilesystemRoot{}, fmt.Errorf("%w: required filesystem root %q is unavailable", os.ErrNotExist, root)
	}
	return resolved, nil
}

func validateFilesystemContext(context tools.FilesystemContext) error {
	if err := tools.ValidateFileAccessScope(context.Access); err != nil {
		return errors.Join(errWorkspaceRootRequired, err)
	}
	if strings.TrimSpace(context.Access.ProjectID) == "" {
		return errors.New("project workspace project id is required")
	}
	if context.Access.WorkingDirectory.Info == nil || context.Access.ExecutionTargetRoot.Info == nil {
		return fmt.Errorf("%w: required filesystem root is unavailable", os.ErrNotExist)
	}
	for _, root := range []tools.FilesystemRoot{context.Access.WorkingDirectory, context.Access.ExecutionTargetRoot} {
		if !root.Info.IsDir() {
			return fmt.Errorf("filesystem root %q is not a directory", root.LexicalPath)
		}
	}
	inside, err := context.Access.ExecutionTargetRoot.Contains(context.Access.WorkingDirectory.RealPath)
	if err != nil {
		return err
	}
	if !inside {
		return fmt.Errorf("working directory %q is outside execution target root %q",
			context.Access.WorkingDirectory.LexicalPath, context.Access.ExecutionTargetRoot.LexicalPath)
	}
	return nil
}

func trustedRootForPath(root string) (tools.FilesystemRoot, error) {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return tools.FilesystemRoot{}, errors.New("filesystem root is required")
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return tools.FilesystemRoot{}, fmt.Errorf("resolve trusted root: %w", err)
	}
	info, statErr := os.Stat(absolute)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return tools.FilesystemRoot{}, fmt.Errorf("stat trusted root: %w", statErr)
	}
	real, err := config.ResolveExistingAncestorRealPath(absolute)
	if err != nil {
		return tools.FilesystemRoot{}, fmt.Errorf("resolve trusted root real path: %w", err)
	}
	return tools.FilesystemRoot{LexicalPath: absolute, RealPath: real, Info: info}, nil
}

func enabledToolsNeedEditDenyPolicy(enabled []toolspec.ID) bool {
	for _, id := range enabled {
		if id == toolspec.ToolPatch || id == toolspec.ToolEdit {
			return true
		}
	}
	return false
}

func enabledToolsContainShell(enabled []toolspec.ID) bool {
	for _, id := range enabled {
		if toolspec.IsShellTool(id) {
			return true
		}
	}
	return false
}

func generatedAssetsEditDenyPolicy(configRoot string) (tools.PathDenyPolicy, error) {
	layout, err := prompts.GeneratedLayoutFor(configRoot)
	if err != nil {
		return tools.PathDenyPolicy{}, err
	}
	label := "kent generated assets"
	return tools.CompilePathDenyPolicy([]tools.PathDenyRuleConfig{{
		Label:   &label,
		Message: generatedAssetsEditDenyMessage(configRoot, layout.UserSkillsRoot),
		Matcher: tools.PathMatcherConfig{
			Kind:        tools.PathMatcherLiteral,
			Pattern:     layout.GeneratedRoot,
			LiteralTree: true,
		},
	}})
}

func generatedAssetsEditDenyMessage(configRoot string, userSkillsRoot string) string {
	skillsPath := filepath.Clean(userSkillsRoot) + string(filepath.Separator)
	if isDefault, err := config.IsDefaultPersistenceRoot(configRoot); err == nil && isDefault {
		skillsPath = config.PersistenceRoot + "/skills/"
	}
	return "Do NOT attempt to edit Kent's generated files; they are overwritten every session. You cannot edit generated skills. Consider instead copying them as " + skillsPath + " and exactly matching name/id/directory structure so that the new file automatically shadows the generated skill by Kent runtime."
}
