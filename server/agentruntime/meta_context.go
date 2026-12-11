package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"core/prompts"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/skillcatalog"
	"core/server/subagentpolicy"
	"core/server/workflow"
	"core/server/workflowruntime"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/pathutil"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
)

func formatEnvironmentTime(now time.Time) string {
	return now.Local().Format("2006-01-02T15:04:05")
}

type metaContextKind uint8

const (
	metaContextKindUnknown metaContextKind = iota
	metaContextKindAgents
	metaContextKindSkills
	metaContextKindWorkspaces
	metaContextKindSubagents
	metaContextKindEnvironment
	metaContextKindHeadless
	metaContextKindHeadlessExit
	metaContextKindActiveGoalContinuation
	metaContextKindWorkflow
	metaContextKindWorkflowExit
	metaContextKindWorktree
	metaContextKindWorktreeExit
)

type metaContextClassification struct {
	kind            metaContextKind
	key             string
	sourcePath      string
	worktreeContext *session.WorktreeContext
	messageType     llm.MessageType
}

type metaContextBuildOptions struct {
	ExistingMessages          []llm.Message
	SessionMode               metaContextSessionMode
	IncludeAgents             bool
	IncludeSkills             bool
	IncludeSubagents          bool
	SubagentInvocationContext config.SubagentInvocationContext
	IncludeEnvironment        bool
	IncludeHeadless           bool
	IncludeHeadlessExit       bool
	ActiveGoal                *session.GoalState
	IncludeWorkflow           bool
	WorkflowMessage           *llm.Message
	ProjectWorkspacesContext  *projectWorkspacesContext
	WorktreeReminder          *session.WorktreeReminderState
	WorktreePromptKind        prompts.WorktreePromptKind
	SessionRebindReminder     *session.SessionRebindReminder
	IncludeSkillWarnings      bool
	PermissiveAgentsReadError bool
}

type metaContextBuildResult struct {
	Agents                 []llm.Message
	SkillWarnings          []string
	Skills                 []llm.Message
	Workspaces             []llm.Message
	Subagents              []llm.Message
	Environment            []llm.Message
	Headless               []llm.Message
	HeadlessExit           []llm.Message
	ActiveGoalContinuation []llm.Message
	Workflow               []llm.Message
	WorkflowExit           []llm.Message
	Worktree               []llm.Message
	WorktreeExit           []llm.Message
	SessionRebind          []llm.Message
	sessionMode            metaContextSessionMode
}
type metaContextSessionMode uint8

const (
	metaContextSessionModeOrdinary metaContextSessionMode = iota
	metaContextSessionModeGoal
	metaContextSessionModeWorkflow
	metaContextSessionModeWorkflowExit
)

type metaContextProjection struct {
	StablePrefix []llm.Message
	Environment  []llm.Message
}

func (r metaContextBuildResult) Projection() metaContextProjection {
	return metaContextProjection{
		StablePrefix: r.StablePrefixMessages(),
		Environment:  append([]llm.Message(nil), r.Environment...),
	}
}
func (p metaContextProjection) Messages() []llm.Message {
	out := make([]llm.Message, 0, len(p.StablePrefix)+len(p.Environment))
	out = append(out, p.StablePrefix...)
	out = append(out, p.Environment...)
	return out
}
func (r metaContextBuildResult) StablePrefixMessages() []llm.Message {
	out := make([]llm.Message, 0, len(r.Agents)+len(r.Skills)+len(r.Workspaces)+len(r.Subagents)+len(r.Headless)+len(r.HeadlessExit)+len(r.ActiveGoalContinuation)+len(r.Workflow)+len(r.WorkflowExit)+len(r.Worktree)+len(r.WorktreeExit)+len(r.SessionRebind))
	out = append(out, r.Headless...)
	out = append(out, r.HeadlessExit...)
	out = append(out, r.Subagents...)
	out = append(out, r.Skills...)
	out = append(out, r.Workspaces...)
	out = append(out, r.Worktree...)
	out = append(out, r.WorktreeExit...)
	out = append(out, r.SessionRebind...)
	out = append(out, r.Agents...)
	switch r.sessionMode {
	case metaContextSessionModeGoal:
		out = append(out, r.ActiveGoalContinuation...)
	case metaContextSessionModeWorkflow:
		out = append(out, r.Workflow...)
	case metaContextSessionModeWorkflowExit:
		out = append(out, r.WorkflowExit...)
	case metaContextSessionModeOrdinary:
	default:
		panic("project meta context: invalid session mode")
	}
	return out
}

type metaContextBuilder struct {
	sessionShortID  *runtimeids.SessionShortID
	workspaceRoot   string
	environmentCWD  string
	globalConfigDir string
	model           string
	thinkingLevel   string
	skillPolicy     config.SkillPolicy
	subagentConfig  config.App
	enabledTools    []toolspec.ID
	now             time.Time
}

func newMetaContextBuilder(workspaceRoot, model, thinkingLevel string, skillPolicy config.SkillPolicy, now time.Time) metaContextBuilder {
	trimmedRoot := strings.TrimSpace(workspaceRoot)
	return metaContextBuilder{
		workspaceRoot:  trimmedRoot,
		environmentCWD: trimmedRoot,
		model:          strings.TrimSpace(model),
		thinkingLevel:  strings.TrimSpace(thinkingLevel),
		skillPolicy:    skillPolicy,
		now:            now,
	}
}

func baseMetaContextBuildOptions(includeSkillWarnings bool) metaContextBuildOptions {
	return metaContextBuildOptions{
		IncludeAgents:             true,
		IncludeSkills:             true,
		IncludeSubagents:          true,
		SubagentInvocationContext: config.SubagentInvocationContextOrdinary,
		IncludeEnvironment:        true,
		IncludeSkillWarnings:      includeSkillWarnings,
	}
}

func (b metaContextBuilder) withEnvironmentCWD(cwd string) metaContextBuilder {
	if trimmed := strings.TrimSpace(cwd); trimmed != "" {
		b.environmentCWD = trimmed
	}
	return b
}

// withGlobalConfigDir selects the absolute persistence root that owns global
// model-visible context (global AGENTS.md, skills, generated skills). Empty
// leaves the home-based default in effect.
func (b metaContextBuilder) withGlobalConfigDir(globalConfigDir string) metaContextBuilder {
	b.globalConfigDir = strings.TrimSpace(globalConfigDir)
	return b
}

func (b metaContextBuilder) withSubagents(app config.App, enabledTools []toolspec.ID) metaContextBuilder {
	b.subagentConfig = app
	b.enabledTools = append([]toolspec.ID(nil), enabledTools...)
	return b
}

func (b metaContextBuilder) Build(opts metaContextBuildOptions) (metaContextBuildResult, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return metaContextBuildResult{}, fmt.Errorf("resolve home for context paths: %w", err)
	}
	ranks, rankErr := b.agentPathRanks()
	if rankErr != nil && opts.IncludeAgents && !opts.PermissiveAgentsReadError {
		return metaContextBuildResult{}, rankErr
	}
	collector := newMetaContextCollector(ranks)
	collector.addMessages(opts.ExistingMessages)

	if opts.IncludeAgents {
		agents, err := b.discoverAgents(home, opts.PermissiveAgentsReadError)
		if err != nil {
			return metaContextBuildResult{}, err
		}
		collector.addMessages(agents)
	}

	if opts.IncludeSkills {
		result, err := skillcatalog.Discover(skillcatalog.Options{
			WorkspaceRoot: b.workspaceRoot,
			ConfigRoot:    b.globalConfigDir,
			Policy:        b.skillPolicy,
		})
		if err != nil {
			return metaContextBuildResult{}, err
		}
		if opts.IncludeSkillWarnings {
			collector.addWarnings(skillDiscoveryWarningTexts(result.DiscoveryWarnings(), b.environmentCWD, home))
		}
		if skills := result.PromptSkills(); len(skills) > 0 {
			collector.addMessages([]llm.Message{{
				Role:        llm.RoleDeveloper,
				MessageType: textutil.Value(llm.MessageTypeSkills),
				Content:     textutil.Value(renderSkillsContext(skills, b.environmentCWD, home)),
			}})
		}
	}

	if opts.ProjectWorkspacesContext != nil {
		message, ok, err := projectWorkspacesMetaMessage(*opts.ProjectWorkspacesContext, home)
		if err != nil {
			return metaContextBuildResult{}, err
		}
		if ok {
			collector.addMessages([]llm.Message{message})
		}
	}

	if opts.IncludeSubagents {
		message, ok, err := b.subagentsMetaMessage(opts.SubagentInvocationContext)
		if err != nil {
			return metaContextBuildResult{}, err
		}
		if ok {
			collector.addMessages([]llm.Message{message})
		}
	}

	if opts.IncludeEnvironment {
		environmentMessage, err := environmentContextMessage(b.environmentCWD, b.model, b.now)
		if err != nil {
			return metaContextBuildResult{}, err
		}
		if b.sessionShortID != nil {
			environmentMessage += "\nSession ID: " + b.sessionShortID.String()
		}
		collector.addMessages([]llm.Message{{
			Role:        llm.RoleDeveloper,
			MessageType: textutil.Value(llm.MessageTypeEnvironment),
			Content:     textutil.Value(environmentMessage),
		}})
	}

	if opts.IncludeHeadless {
		if message, ok := headlessModeMetaMessage(); ok {
			collector.addMessages([]llm.Message{message})
		}
	}

	if opts.IncludeHeadlessExit {
		if message, ok := headlessModeExitMetaMessage(); ok {
			collector.addMessages([]llm.Message{message})
		}
	}
	if opts.ActiveGoal != nil {
		if message, ok := activeGoalContinuationMetaMessage(*opts.ActiveGoal); ok {
			collector.addMessages([]llm.Message{message})
		}
	}
	if opts.IncludeWorkflow {
		if opts.WorkflowMessage != nil {
			collector.addMessages([]llm.Message{*opts.WorkflowMessage})
		}
	}
	if opts.WorktreeReminder != nil {
		var (
			message llm.Message
			ok      bool
		)
		switch opts.WorktreeReminder.Mode {
		case session.WorktreeReminderModeEnter:
			message, ok = worktreeModeMetaMessage(*opts.WorktreeReminder, home, opts.WorktreePromptKind)
		case session.WorktreeReminderModeExit:
			message, ok = worktreeModeExitMetaMessage(*opts.WorktreeReminder, home, opts.WorktreePromptKind)
		}
		if ok {
			collector.addMessages([]llm.Message{message})
		}
	}
	result := collector.result()
	if opts.SessionRebindReminder != nil {
		if message, ok := sessionRebindMetaMessage(*opts.SessionRebindReminder); ok {
			result.SessionRebind = []llm.Message{message}
		}
	}
	switch opts.SessionMode {
	case metaContextSessionModeOrdinary, metaContextSessionModeGoal, metaContextSessionModeWorkflow, metaContextSessionModeWorkflowExit:
	default:
		return metaContextBuildResult{}, errors.New("meta context has an invalid session mode")
	}
	result.sessionMode = opts.SessionMode
	switch {
	case opts.IncludeWorkflow:
		switch opts.SessionMode {
		case metaContextSessionModeGoal:
			return metaContextBuildResult{}, errors.New("meta context cannot select Goal and Workflow modes together")
		case metaContextSessionModeWorkflowExit:
			return metaContextBuildResult{}, errors.New("meta context cannot select Workflow and Workflow exit modes together")
		}
		result.sessionMode = metaContextSessionModeWorkflow
	case opts.ActiveGoal != nil:
		if opts.SessionMode == metaContextSessionModeWorkflow {
			return metaContextBuildResult{}, errors.New("meta context cannot select Workflow and Goal modes together")
		}
		result.sessionMode = metaContextSessionModeGoal
	}
	return result, nil
}

func metaContextSessionModeForMessages(messages []llm.Message) (metaContextSessionMode, error) {
	mode := metaContextSessionModeOrdinary
	for _, message := range messages {
		classification, ok := classifyMetaContextMessage(message)
		if !ok {
			continue
		}
		switch classification.kind {
		case metaContextKindActiveGoalContinuation:
			mode = metaContextSessionModeGoal
		case metaContextKindWorkflow:
			mode = metaContextSessionModeWorkflow
		case metaContextKindWorkflowExit:
			mode = metaContextSessionModeWorkflowExit
		}
	}
	return mode, nil
}

func activeGoalContinuationMetaMessage(goal session.GoalState) (llm.Message, bool) {
	content := prompts.RenderActiveGoalContinuationPrompt(goal.Objective)
	if strings.TrimSpace(content) == "" {
		return llm.Message{}, false
	}
	return llm.Message{
		Role:           llm.RoleDeveloper,
		MessageType:    textutil.Value(llm.MessageTypeActiveGoalContinuation),
		Content:        textutil.Value(content),
		CompactContent: textutil.Value(clientui.GoalNudgeCompactLabel),
	}, true
}

func (b metaContextBuilder) agentPathRanks() (map[string]int, error) {
	paths, err := agentsInjectionPaths(b.workspaceRoot, b.globalConfigDir)
	if err != nil {
		return nil, err
	}
	ranks := make(map[string]int, len(paths))
	for idx, path := range paths {
		ranks[agentSourceKey(path)] = idx
	}
	return ranks, nil
}

func (b metaContextBuilder) discoverAgents(home string, permissive bool) ([]llm.Message, error) {
	paths, err := agentsInjectionPaths(b.workspaceRoot, b.globalConfigDir)
	if err != nil {
		if permissive {
			return nil, nil
		}
		return nil, err
	}
	out := make([]llm.Message, 0, len(paths))
	for _, path := range paths {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) || permissive {
				continue
			}
			return nil, fmt.Errorf("read AGENTS.md: %w", readErr)
		}
		out = append(out, llm.Message{
			Role:           llm.RoleDeveloper,
			MessageType:    textutil.Value(llm.MessageTypeAgentsMD),
			SourcePath:     textutil.Value(path),
			CompactContent: textutil.Value(pathutil.Compact(path, &home, &b.environmentCWD) + " content"),
			Content: textutil.Value(fmt.Sprintf(
				"# Authoritative instructions, rules, and important context from the %s file:\n\n%s",
				pathutil.Compact(path, &home, &b.environmentCWD), data,
			)),
		})
	}
	return out, nil
}

func (b metaContextBuilder) subagentsMetaMessage(context config.SubagentInvocationContext) (llm.Message, bool, error) {
	if !toolEnabled(b.enabledTools, toolspec.ToolExecCommand) {
		return llm.Message{}, false, nil
	}
	roles, err := b.renderableSubagentRoles(context)
	if err != nil {
		return llm.Message{}, false, err
	}
	caller := b.subagentCaller(context)
	defaultAllowed := subagentpolicy.Authorize(b.subagentConfig.Settings, caller, subagentpolicy.Target{Kind: subagentpolicy.TargetOmittedBase}) == nil
	fastAllowed := subagentpolicy.Authorize(b.subagentConfig.Settings, caller, subagentpolicy.Target{Kind: subagentpolicy.TargetNamed, Selector: config.BuiltInSubagentRoleFast}) == nil
	if !defaultAllowed && !fastAllowed && len(roles) == 0 {
		return llm.Message{}, false, nil
	}
	lines := make([]string, 0, len(roles)+3)
	lines = append(lines, "Available subagent roles:")
	if defaultAllowed {
		description := strings.TrimSpace(b.subagentConfig.Settings.Subagents[config.DefaultSubagentRole].Description)
		if description == "" {
			description = "not specifying any role will invoke the default general-purpose agent"
		}
		lines = append(lines, "- `default`: "+description)
	}
	if fastAllowed {
		description := strings.TrimSpace(b.subagentConfig.Settings.Subagents[config.BuiltInSubagentRoleFast].Description)
		if description == "" {
			description = "built-in fast role for exploration and context gathering"
		}
		lines = append(lines, "- `fast`: "+description)
	}
	for _, role := range roles {
		description := role.Description
		if description == "" {
			description = fallbackSubagentDescription(role.Settings)
		}
		lines = append(lines, "- `"+role.Name+"`: "+description)
	}
	lines = append(lines, "---")
	lines = append(lines, "Invoke with `"+prompts.LaunchCommand()+" run --agent=<role> \"<prompt>\"`.")
	return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeSubagents), Content: textutil.Value(strings.Join(lines, "\n"))}, true, nil
}

type renderedSubagentRole struct {
	Name        string
	Description string
	Settings    config.Settings
}

func (b metaContextBuilder) renderableSubagentRoles(context config.SubagentInvocationContext) ([]renderedSubagentRole, error) {
	settings := b.subagentConfig.Settings
	if len(settings.Subagents) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(settings.Subagents))
	for name := range settings.Subagents {
		normalized := config.NormalizeSubagentRole(name)
		if normalized == "" || normalized == config.BuiltInSubagentRoleFast || normalized == config.DefaultSubagentRole {
			continue
		}
		names = append(names, normalized)
	}
	sort.Strings(names)
	out := make([]renderedSubagentRole, 0, len(names))
	for _, name := range names {
		role := settings.Subagents[name]
		caller := b.subagentCaller(context)
		if subagentpolicy.Authorize(settings, caller, subagentpolicy.Target{Kind: subagentpolicy.TargetNamed, Selector: name}) != nil {
			continue
		}
		effective, _, err := config.OverlaySubagentRoleSettings(b.subagentConfig, role, true)
		if err != nil {
			return nil, err
		}
		out = append(out, renderedSubagentRole{Name: name, Description: strings.TrimSpace(role.Description), Settings: effective})
	}
	return out, nil
}

func (b metaContextBuilder) subagentCaller(context config.SubagentInvocationContext) *subagentpolicy.Caller {
	return &subagentpolicy.Caller{Workflow: context == config.SubagentInvocationContextWorkflow}
}

func fallbackSubagentDescription(effective config.Settings) string {
	parts := []string{strings.TrimSpace(effective.Model), "thinking " + strings.TrimSpace(effective.ThinkingLevel)}
	if effective.PriorityRequestMode {
		parts = append(parts, "fast mode on")
	}
	tools := effective.EnabledTools
	if tools[toolspec.ToolPatch] || tools[toolspec.ToolEdit] {
		parts = append(parts, "can edit")
	}
	if tools[toolspec.ToolExecCommand] {
		parts = append(parts, "can call shell")
	}
	filtered := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			filtered = append(filtered, trimmed)
		}
	}
	return strings.Join(filtered, ", ")
}

func toolEnabled(enabled []toolspec.ID, want toolspec.ID) bool {
	for _, id := range enabled {
		if id == want {
			return true
		}
	}
	return false
}

func headlessModeMetaMessage() (llm.Message, bool) {
	content := strings.TrimSpace(prompts.HeadlessModePrompt)
	if content == "" {
		return llm.Message{}, false
	}
	return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeHeadlessMode), Content: textutil.Value(content)}, true
}

func headlessModeExitMetaMessage() (llm.Message, bool) {
	content := strings.TrimSpace(prompts.HeadlessModeExitPrompt)
	if content == "" {
		return llm.Message{}, false
	}
	return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeHeadlessModeExit), Content: textutil.Value(content)}, true
}

func workflowModeMetaMessage(kind prompts.WorkflowTaskPromptKind, mode workflowruntime.CompletionMode, cfg *workflowruntime.PromptContract, awareness workflowruntime.TaskAwareness) (llm.Message, bool, error) {
	if cfg != nil {
		content, err := workflowTaskInstructionsContent(kind, mode, cfg, awareness)
		if err != nil {
			return llm.Message{}, false, err
		}
		if strings.TrimSpace(content) == "" {
			return llm.Message{}, false, nil
		}
		return llm.Message{Role: llm.RoleDeveloper, MessageType: textutil.Value(llm.MessageTypeWorkflowMode), Content: textutil.Value(content)}, true, nil
	}
	return llm.Message{}, false, nil
}

func buildWorkflowAssignmentMessage(assignment WorkflowAssignment) (llm.Message, error) {
	kind, err := workflowAssignmentPromptKind(assignment.ContextMode)
	if err != nil {
		return llm.Message{}, err
	}
	return buildWorkflowAssignmentMessageForKind(assignment, kind)
}

func workflowAssignmentPromptKind(contextMode workflow.ContextMode) (prompts.WorkflowTaskPromptKind, error) {
	switch contextMode {
	case workflow.ContextModeNewSession:
		return prompts.WorkflowTaskPromptInitialAssignment, nil
	case workflow.ContextModeContinueSession, workflow.ContextModeCompactAndContinueSession:
		return prompts.WorkflowTaskPromptReassignment, nil
	default:
		return 0, fmt.Errorf("unsupported workflow assignment context mode %q", contextMode)
	}
}

func buildWorkflowAssignmentMessageForKind(
	assignment WorkflowAssignment,
	kind prompts.WorkflowTaskPromptKind,
) (llm.Message, error) {
	message, ok, err := workflowModeMetaMessage(
		kind,
		assignment.CompletionMode,
		&assignment.Prompt,
		assignment.Prompt.TaskAwareness,
	)
	if err != nil {
		return llm.Message{}, err
	}
	if !ok {
		return llm.Message{}, errors.New("workflow assignment message is empty")
	}
	message.SourcePath = textutil.OptionalTrimmedString(assignment.Prompt.Identity)
	return message, nil
}

func workflowTaskInstructionsContent(kind prompts.WorkflowTaskPromptKind, mode workflowruntime.CompletionMode, cfg *workflowruntime.PromptContract, awareness workflowruntime.TaskAwareness) (string, error) {
	instructions := cfg.Instructions
	completionInstructions, err := workflowCompletionInstructionsFragment(mode, instructions.WorkflowID, workflowruntime.CompletionContract{Transitions: cfg.Transitions})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(completionInstructions) == "" {
		return "", nil
	}
	return prompts.RenderWorkflowTaskInstructions(kind, prompts.WorkflowNodeContextArgs{
		TaskId:                         string(instructions.CurrentNode.TaskID),
		TaskShortId:                    instructions.TaskShortID,
		TaskTitle:                      instructions.TaskTitle,
		TaskBody:                       instructions.TaskBody,
		WorkflowID:                     instructions.WorkflowID,
		WorkflowName:                   instructions.WorkflowName,
		NodeId:                         string(instructions.CurrentNode.NodeID),
		NodeKey:                        instructions.NodeKey,
		NodeDisplayName:                instructions.NodeDisplayName,
		ContextMode:                    instructions.ContextMode,
		SourceSessionID:                instructions.SourceSessionID,
		CompletionMode:                 string(mode),
		TaskNumberOfComments:           awareness.CommentCount,
		TaskUnsatisfiedDependencyCount: awareness.UnsatisfiedDependencyCount,
		Transitions:                    workflowInstructionTransitions(instructions.Transitions),
		TransitionPrompt:               instructions.TransitionPrompt,
	}, completionInstructions)
}

func workflowCompletionInstructionsFragment(mode workflowruntime.CompletionMode, workflowID runtimeids.WorkflowID, contract workflowruntime.CompletionContract) (string, error) {
	switch mode {
	case workflowruntime.CompletionModeTool:
		return prompts.RenderWorkflowToolCompletionInstructions(workflowID)
	case workflowruntime.CompletionModeStructuredOutput:
		return prompts.RenderWorkflowStructuredCompletionInstructions(workflowID)
	case workflowruntime.CompletionModeShellCommand:
		return prompts.RenderWorkflowShellCompletionInstructions(workflowCompletionPromptArgs(workflowID, contract))
	case workflowruntime.CompletionModeUnstructuredOutput:
		return prompts.RenderWorkflowUnstructuredCompletionInstructions(workflowCompletionPromptArgs(workflowID, contract))
	default:
		return "", nil
	}
}

func workflowCompletionPromptArgs(workflowID runtimeids.WorkflowID, contract workflowruntime.CompletionContract) prompts.WorkflowCompletionInstructionsArgs {
	return prompts.WorkflowCompletionInstructionsArgs{
		WorkflowID: workflowID,
		Contract: prompts.WorkflowCompletionContract{
			Transitions: workflowCompletionPromptTransitions(contract.Transitions),
		},
	}
}

func workflowCompletionPromptTransitions(in []workflowruntime.CompletionTransition) []prompts.WorkflowCompletionTransition {
	out := make([]prompts.WorkflowCompletionTransition, 0, len(in))
	for _, transition := range in {
		id := strings.TrimSpace(transition.ID)
		if id == "" {
			continue
		}
		out = append(out, prompts.WorkflowCompletionTransition{
			ID:          id,
			DisplayName: strings.TrimSpace(transition.DisplayName),
			Description: strings.TrimSpace(transition.Description),
			Parameters:  workflowCompletionPromptParameters(transition.Parameters),
		})
	}
	return out
}

func workflowCompletionPromptParameters(in []workflow.Parameter) []prompts.WorkflowCompletionParameter {
	out := make([]prompts.WorkflowCompletionParameter, 0, len(in))
	for _, parameter := range in {
		key := strings.TrimSpace(parameter.Key)
		if key == "" {
			continue
		}
		out = append(out, prompts.WorkflowCompletionParameter{Key: key, Description: strings.TrimSpace(parameter.Description)})
	}
	return out
}

func workflowInstructionTransitions(in []workflowruntime.TransitionInstruction) []prompts.WorkflowTransition {
	out := make([]prompts.WorkflowTransition, 0, len(in))
	for _, transition := range in {
		id := strings.TrimSpace(transition.ID)
		if id == "" {
			continue
		}
		out = append(out, prompts.WorkflowTransition{ID: id, DisplayName: strings.TrimSpace(transition.DisplayName), Description: strings.TrimSpace(transition.Description)})
	}
	return out
}

func worktreeModeMetaMessage(state session.WorktreeReminderState, home string, kind prompts.WorktreePromptKind) (llm.Message, bool) {
	content := prompts.RenderWorktreeModePrompt(kind, worktreeBranchPromptValue(state.Branch), state.EffectiveCwd,
		pathutil.Compact(state.WorktreePath, &home, &state.EffectiveCwd),
		pathutil.CompactHome(state.WorkspaceRoot, &home))
	if strings.TrimSpace(content) == "" {
		return llm.Message{}, false
	}
	return llm.Message{
		Role:            llm.RoleDeveloper,
		MessageType:     textutil.Value(llm.MessageTypeWorktreeMode),
		WorktreeContext: session.CloneWorktreeContext(&state.WorktreeContext),
		Content:         textutil.Value(content),
	}, true
}

func worktreeModeExitMetaMessage(state session.WorktreeReminderState, home string, kind prompts.WorktreePromptKind) (llm.Message, bool) {
	if kind != prompts.WorktreePromptSwitch {
		return llm.Message{}, false
	}
	content := prompts.RenderWorktreeModeExitPrompt(worktreeBranchPromptValue(state.Branch), state.EffectiveCwd,
		pathutil.Compact(state.WorktreePath, &home, &state.EffectiveCwd),
		pathutil.CompactHome(state.WorkspaceRoot, &home))
	if strings.TrimSpace(content) == "" {
		return llm.Message{}, false
	}
	return llm.Message{
		Role:            llm.RoleDeveloper,
		MessageType:     textutil.Value(llm.MessageTypeWorktreeModeExit),
		WorktreeContext: session.CloneWorktreeContext(&state.WorktreeContext),
		Content:         textutil.Value(content),
	}, true
}

func sessionRebindMetaMessage(reminder session.SessionRebindReminder) (llm.Message, bool) {
	if reminder.Kind == session.SessionRebindReminderFailed {
		return llm.Message{
			Role:        llm.RoleDeveloper,
			MessageType: textutil.Value(llm.MessageTypeErrorFeedback),
			Content: textutil.Value(fmt.Sprintf(
				"Session move to Project %s failed: %s\nThe Session remains in Project %s with Working Directory %s.",
				reminder.TargetProject.Name,
				*reminder.FailureDiagnostic,
				reminder.SourceProject.Name,
				*reminder.WorkingDirectory,
			)),
		}, true
	}
	content := prompts.RenderSessionRebindPrompt(
		reminder.SourceProject.Name,
		reminder.TargetProject.Name,
		reminder.SourceProject.ID == reminder.TargetProject.ID,
		reminder.WorkingDirectory,
	)
	if strings.TrimSpace(content) == "" {
		return llm.Message{}, false
	}
	return llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeSessionRebind),
		Content:     textutil.Value(content),
	}, true
}

func worktreeBranchPromptValue(branch *string) string {
	if branch == nil {
		return ""
	}
	return *branch
}

func skillDiscoveryWarningTexts(issues []skillcatalog.Issue, cwd, home string) []string {
	if len(issues) == 0 {
		return nil
	}
	out := make([]string, 0, len(issues))
	for _, issue := range issues {
		out = append(out, formatSkillDiscoveryWarning(issue, cwd, home))
	}
	return out
}

func projectWorkspacesMetaMessage(
	context projectWorkspacesContext,
	home string,
) (llm.Message, bool, error) {
	if context.WorkspaceCount <= 1 {
		return llm.Message{}, false, nil
	}
	args := prompts.ProjectWorkspacesReminderArgs{
		ProjectName:    context.ProjectName,
		WorkspaceCount: context.WorkspaceCount,
		Workspaces:     make([]prompts.ProjectWorkspacesReminderPath, 0, len(context.Workspaces)),
	}
	for _, workspace := range context.Workspaces {
		args.Workspaces = append(args.Workspaces, prompts.ProjectWorkspacesReminderPath{
			Path:      pathutil.CompactHome(workspace.CanonicalRoot, &home),
			IsDefault: workspace.IsDefault,
		})
	}
	args.RemainingWorkspaceCount = context.WorkspaceCount - int64(len(context.Workspaces))
	content, err := prompts.RenderProjectWorkspacesReminder(args)
	if err != nil {
		return llm.Message{}, false, err
	}
	if strings.TrimSpace(content) == "" {
		return llm.Message{}, false, nil
	}
	return llm.Message{
		Role:        llm.RoleDeveloper,
		MessageType: textutil.Value(llm.MessageTypeWorkspaces),
		Content:     textutil.Value(content),
	}, true, nil
}

type metaContextAgentMessage struct {
	rank    int
	seq     int
	message llm.Message
}

type metaContextCollector struct {
	agentRanks             map[string]int
	nextAgentSequence      int
	seenAgentKeys          map[string]bool
	seenWarningMessages    map[string]bool
	agents                 []metaContextAgentMessage
	skills                 *llm.Message
	workspaces             *llm.Message
	subagents              *llm.Message
	environment            *llm.Message
	headless               *llm.Message
	headlessExit           *llm.Message
	activeGoalContinuation *llm.Message
	workflow               *llm.Message
	workflowExit           *llm.Message
	worktree               *llm.Message
	worktreeExit           *llm.Message
	warnings               []string
}

func newMetaContextCollector(agentRanks map[string]int) *metaContextCollector {
	return &metaContextCollector{
		agentRanks:          agentRanks,
		seenAgentKeys:       make(map[string]bool),
		seenWarningMessages: make(map[string]bool),
	}
}

func (c *metaContextCollector) addMessages(messages []llm.Message) {
	for _, message := range messages {
		c.add(message)
	}
}

func (c *metaContextCollector) addWarnings(messages []string) {
	for _, message := range messages {
		key := strings.TrimSpace(message)
		if key == "" || c.seenWarningMessages[key] {
			continue
		}
		c.seenWarningMessages[key] = true
		c.warnings = append(c.warnings, key)
	}
}

func (c *metaContextCollector) add(message llm.Message) bool {
	classification, ok := classifyMetaContextMessage(message)
	if !ok {
		return false
	}
	message = canonicalizeMetaContextMessage(message, classification)
	if classification.key == "" {
		return false
	}
	if classification.kind == metaContextKindAgents {
		if c.seenAgentKeys[classification.key] {
			return false
		}
		c.seenAgentKeys[classification.key] = true
		rank := len(c.agentRanks) + c.nextAgentSequence
		if explicitRank, ok := c.agentRanks[classification.key]; ok {
			rank = explicitRank
		}
		c.agents = append(c.agents, metaContextAgentMessage{rank: rank, seq: c.nextAgentSequence, message: message})
		c.nextAgentSequence++
		return true
	}
	slot := c.slot(classification.kind)
	if slot == nil {
		return false
	}
	if *slot != nil {
		return false
	}
	copyMessage := message
	*slot = &copyMessage
	return true
}

func (c *metaContextCollector) slot(kind metaContextKind) **llm.Message {
	switch kind {
	case metaContextKindSkills:
		return &c.skills
	case metaContextKindWorkspaces:
		return &c.workspaces
	case metaContextKindSubagents:
		return &c.subagents
	case metaContextKindEnvironment:
		return &c.environment
	case metaContextKindHeadless:
		return &c.headless
	case metaContextKindHeadlessExit:
		return &c.headlessExit
	case metaContextKindActiveGoalContinuation:
		return &c.activeGoalContinuation
	case metaContextKindWorkflow:
		return &c.workflow
	case metaContextKindWorkflowExit:
		return &c.workflowExit
	case metaContextKindWorktree:
		return &c.worktree
	case metaContextKindWorktreeExit:
		return &c.worktreeExit
	default:
		return nil
	}
}

func (c *metaContextCollector) result() metaContextBuildResult {
	sort.SliceStable(c.agents, func(i, j int) bool {
		if c.agents[i].rank != c.agents[j].rank {
			return c.agents[i].rank < c.agents[j].rank
		}
		return c.agents[i].seq < c.agents[j].seq
	})
	result := metaContextBuildResult{
		Agents:        make([]llm.Message, 0, len(c.agents)),
		SkillWarnings: append([]string(nil), c.warnings...),
	}
	for _, agent := range c.agents {
		result.Agents = append(result.Agents, agent.message)
	}
	if c.skills != nil {
		result.Skills = []llm.Message{*c.skills}
	}
	if c.workspaces != nil {
		result.Workspaces = []llm.Message{*c.workspaces}
	}
	if c.subagents != nil {
		result.Subagents = []llm.Message{*c.subagents}
	}
	if c.environment != nil {
		result.Environment = []llm.Message{*c.environment}
	}
	if c.headless != nil {
		result.Headless = []llm.Message{*c.headless}
	}
	if c.headlessExit != nil {
		result.HeadlessExit = []llm.Message{*c.headlessExit}
	}
	if c.activeGoalContinuation != nil {
		result.ActiveGoalContinuation = []llm.Message{*c.activeGoalContinuation}
	}
	if c.workflow != nil {
		result.Workflow = []llm.Message{*c.workflow}
	}
	if c.workflowExit != nil {
		result.WorkflowExit = []llm.Message{*c.workflowExit}
	}
	if c.worktree != nil {
		result.Worktree = []llm.Message{*c.worktree}
	}
	if c.worktreeExit != nil {
		result.WorktreeExit = []llm.Message{*c.worktreeExit}
	}
	return result
}

func classifyMetaContextMessage(message llm.Message) (metaContextClassification, bool) {
	if message.Role != llm.RoleDeveloper || message.MessageType == nil {
		return metaContextClassification{}, false
	}
	sourcePath, _ := textutil.OptionalTrimmed(message.SourcePath)
	switch *message.MessageType {
	case llm.MessageTypeAgentsMD:
		sourcePath = agentSourceKey(sourcePath)
		if sourcePath == "" {
			return metaContextClassification{}, false
		}
		return metaContextClassification{
			kind:        metaContextKindAgents,
			key:         sourcePath,
			sourcePath:  sourcePath,
			messageType: llm.MessageTypeAgentsMD,
		}, true
	case llm.MessageTypeSkills:
		return metaContextClassification{kind: metaContextKindSkills, key: "skills", messageType: llm.MessageTypeSkills}, true
	case llm.MessageTypeWorkspaces:
		return metaContextClassification{kind: metaContextKindWorkspaces, key: "workspaces", messageType: llm.MessageTypeWorkspaces}, true
	case llm.MessageTypeSubagents:
		return metaContextClassification{kind: metaContextKindSubagents, key: "subagents", messageType: llm.MessageTypeSubagents}, true
	case llm.MessageTypeEnvironment:
		return metaContextClassification{kind: metaContextKindEnvironment, key: "environment", messageType: llm.MessageTypeEnvironment}, true
	case llm.MessageTypeHeadlessMode:
		return metaContextClassification{kind: metaContextKindHeadless, key: "headless", messageType: llm.MessageTypeHeadlessMode}, true
	case llm.MessageTypeHeadlessModeExit:
		return metaContextClassification{kind: metaContextKindHeadlessExit, key: "headless_exit", messageType: llm.MessageTypeHeadlessModeExit}, true
	case llm.MessageTypeActiveGoalContinuation:
		return metaContextClassification{kind: metaContextKindActiveGoalContinuation, key: "active_goal_continuation", messageType: llm.MessageTypeActiveGoalContinuation}, true
	case llm.MessageTypeWorkflowMode:
		return metaContextClassification{
			kind:        metaContextKindWorkflow,
			key:         "workflow",
			sourcePath:  sourcePath,
			messageType: llm.MessageTypeWorkflowMode,
		}, true
	case llm.MessageTypeWorkflowModeExit:
		return metaContextClassification{
			kind:        metaContextKindWorkflowExit,
			key:         "workflow_exit",
			messageType: llm.MessageTypeWorkflowModeExit,
		}, true
	case llm.MessageTypeWorktreeMode:
		return metaContextClassification{
			kind:            metaContextKindWorktree,
			key:             "worktree",
			sourcePath:      sourcePath,
			worktreeContext: message.WorktreeContext,
			messageType:     llm.MessageTypeWorktreeMode,
		}, true
	case llm.MessageTypeWorktreeModeExit:
		return metaContextClassification{
			kind:            metaContextKindWorktreeExit,
			key:             "worktree_exit",
			sourcePath:      sourcePath,
			worktreeContext: message.WorktreeContext,
			messageType:     llm.MessageTypeWorktreeModeExit,
		}, true
	}
	return metaContextClassification{}, false
}

func canonicalizeMetaContextMessage(message llm.Message, classification metaContextClassification) llm.Message {
	message.Role = llm.RoleDeveloper
	message.MessageType = textutil.Value(classification.messageType)
	return message
}

func agentSourceKey(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}
