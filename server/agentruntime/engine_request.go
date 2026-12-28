package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/workflowruntime"
	"core/shared/jsoncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
)

type requestAssembly struct {
	request  llm.Request
	thinking nativeThinkingProjection
}

type nativeThinkingProjection struct {
	effort   string
	original *string
	update   *llm.ResponseItem
}

func prepareNativeThinkingBaseline(desired string, original *string, supported bool) (nativeThinkingProjection, error) {
	projection := nativeThinkingProjection{effort: desired}
	if !supported {
		return projection, nil
	}
	if strings.TrimSpace(desired) == "" {
		return nativeThinkingProjection{}, errors.New("desired Thinking effort is required")
	}
	if original == nil {
		original = &desired
	}
	if err := session.ValidateOriginalThinkingEffort(original); err != nil {
		return nativeThinkingProjection{}, err
	}
	projection.effort = *original
	projection.original = original
	return projection, nil
}

func prepareNativeThinking(items []llm.ResponseItem, replacementEnd *int, desired string, original *string, supported bool) (nativeThinkingProjection, error) {
	projection, err := prepareNativeThinkingBaseline(desired, original, supported)
	if err != nil || !supported {
		return projection, err
	}
	applied := projection.effort
	reestablish := replacementEnd != nil
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Type != llm.ResponseItemTypeConfigurationUpdate {
			continue
		}
		if items[i].ConfigurationEffort == nil || *items[i].ConfigurationEffort == "" {
			return nativeThinkingProjection{}, errors.New("configuration update effort is required")
		}
		applied = *items[i].ConfigurationEffort
		if replacementEnd != nil && i >= *replacementEnd {
			reestablish = false
		}
		break
	}
	if applied == desired && !reestablish {
		return projection, nil
	}
	if len(items) > 0 && items[len(items)-1].Type == llm.ResponseItemTypeConfigurationUpdate {
		return projection, nil
	}
	item := llm.PrepareResponsesInputItems([]llm.ResponseItem{{
		Type: llm.ResponseItemTypeConfigurationUpdate, ConfigurationEffort: &desired,
	}})[0]
	projection.update = &item
	return projection, nil
}

type dispatchRequestFactory llm.CodexDispatchFacts

func (e *Engine) buildRequest(ctx context.Context, extra []llm.ResponseItem, allowTools bool) (llm.Request, error) {
	assembly, err := e.assembleRequest(ctx, extra, allowTools)
	return assembly.request, err
}

func (e *Engine) assembleRequest(ctx context.Context, extra []llm.ResponseItem, allowTools bool) (requestAssembly, error) {
	if _, pending := e.generationContextSnapshot().(pendingGenerationContext); pending {
		return requestAssembly{}, errors.New("compacted output requires generation context before request assembly")
	}
	locked, err := e.ensureLocked()
	if err != nil {
		return requestAssembly{}, err
	}
	if _, err := e.lockedRequestShape(); err != nil {
		return requestAssembly{}, err
	}
	locked, err = e.ensureMainPromptFacingContractFresh(ctx, locked)
	if err != nil {
		return requestAssembly{}, err
	}

	req, err := e.requestShape(ctx, locked, liveGeneration, allowTools, nil)
	if err != nil {
		return requestAssembly{}, err
	}
	items, replacementEnd := e.transcriptRuntimeState().SnapshotRequestItems()
	caps, err := e.providerCapabilities(ctx)
	if err != nil {
		return requestAssembly{}, err
	}
	effort := llm.ProviderThinkingEffort(locked.Model, e.ThinkingLevel())
	if err := llm.ValidateModelReasoningEffort(locked.Model, effort); err != nil {
		return requestAssembly{}, err
	}
	thinking, err := prepareNativeThinking(items, replacementEnd, effort, e.store.Meta().OriginalThinkingEffort, llm.SupportsNativeThinkingUpdates(locked.Model, caps))
	if err != nil {
		return requestAssembly{}, err
	}
	if thinking.update != nil {
		items = append(items, *thinking.update)
	}
	req.Items = append(items, llm.CloneResponseItems(extra)...)
	e.applyGenerationSettings(ctx, &req, thinking.effort)
	if err := req.Validate(); err != nil {
		return requestAssembly{}, err
	}
	return requestAssembly{request: req, thinking: thinking}, nil
}

func (e *Engine) applyGenerationSettings(ctx context.Context, req *llm.Request, effort string) {
	req.ReasoningEffort = effort
	req.FastMode = e.FastModeEnabled()
	if e.supportsPromptCacheKey(ctx) {
		if cacheKey := e.conversationPromptCacheKey(e.SessionID()); cacheKey != "" {
			req.PromptCacheKey = cacheKey
			req.PromptCacheScope = transcript.CacheWarningScopeConversation
		}
	}
}

type requestPurpose uint8

const (
	liveGeneration requestPurpose = iota
	generationEstimate
	compactionSummary
)

func (e *Engine) requestShape(ctx context.Context, locked session.LockedContract, purpose requestPurpose, allowTools bool, items []llm.ResponseItem) (llm.Request, error) {
	prompt, err := e.requestWorkflowPrompt()
	if err != nil {
		return llm.Request{}, err
	}
	var requestTools []llm.Tool
	if allowTools {
		requestTools, err = e.requestTools(prompt)
		if err != nil {
			return llm.Request{}, err
		}
	} else {
		requestTools = []llm.Tool{}
	}

	systemPrompt := ""
	if purpose == liveGeneration {
		systemPrompt, err = e.systemPrompt(locked)
	} else {
		systemPrompt, err = e.systemPromptWithoutBackfill(locked)
	}
	if err != nil {
		return llm.Request{}, err
	}
	nativeWebSearch := false
	if allowTools {
		nativeWebSearch, err = e.enableNativeWebSearch(ctx)
		if err != nil {
			return llm.Request{}, err
		}
	}
	toolChoiceMode := llm.ToolChoiceModeAutomatic
	if allowTools && purpose != compactionSummary {
		toolChoiceMode = toolChoiceModeForWorkflowCompletion(prompt)
	}
	req, err := llm.RequestFromLockedContract(locked, systemPrompt, items, requestTools, llm.ToolControls{
		ChoiceMode:            toolChoiceMode,
		EnableNativeWebSearch: nativeWebSearch,
	})
	if err != nil {
		return llm.Request{}, err
	}
	if purpose != compactionSummary && prompt != nil && prompt.CompletionMode == workflowruntime.CompletionModeStructuredOutput {
		output, outputErr := workflowruntime.StructuredOutput(prompt.Contract)
		if outputErr != nil {
			return llm.Request{}, outputErr
		}
		req.StructuredOutput = output
	}
	return req, e.validateToolChoiceSupport(ctx, toolChoiceMode)
}

func (e *Engine) activeDispatchRequestFactory(stepID string, requestKind *llm.CodexRequestKind) (dispatchRequestFactory, error) {
	active := e.ActiveRun()
	if active == nil || active.StepID != stepID {
		return dispatchRequestFactory{}, fmt.Errorf("%w: active Step identity is required for dispatch", llm.ErrInvalidRequest)
	}
	lifetime, ok := e.stepLifecycle.TurnStateLifetimeForStep(stepID)
	if !ok {
		return dispatchRequestFactory{}, fmt.Errorf("%w: active Step routing lifetime is required for dispatch", llm.ErrInvalidRequest)
	}
	return dispatchRequestFactory{
		SessionID:            e.SessionID(),
		StepID:               stepID,
		CompactionGeneration: e.compaction.Count(),
		RequestKind:          requestKind,
		TurnStateLifetime:    lifetime,
	}, nil
}

func (e *Engine) localCompactionDispatchRequestFactory(stepID string) (dispatchRequestFactory, error) {
	factory, err := e.activeDispatchRequestFactory(stepID, nil)
	if err != nil {
		return dispatchRequestFactory{}, err
	}
	factory.TurnStateLifetime = llm.NewCodexTurnStateLifetime()
	return factory, nil
}

func (f dispatchRequestFactory) generation(base llm.Request) (llm.Request, error) {
	request, err := f.bind(base)
	if err != nil {
		return llm.Request{}, err
	}
	if err := request.Validate(); err != nil {
		return llm.Request{}, err
	}
	return request, nil
}

func (f dispatchRequestFactory) bind(request llm.Request) (llm.Request, error) {
	dispatch, err := llm.NewCodexDispatchContext(llm.CodexDispatchFacts(f))
	if err != nil {
		return llm.Request{}, err
	}
	request.SessionID = textutil.Value(f.SessionID)
	request.CodexDispatch = dispatch
	return request, nil
}

func toolChoiceModeForWorkflowCompletion(prompt *workflowruntime.PromptContract) llm.ToolChoiceMode {
	if prompt == nil || prompt.UseAutomaticToolChoice {
		return llm.ToolChoiceModeAutomatic
	}
	switch prompt.CompletionMode {
	case workflowruntime.CompletionModeShellCommand, workflowruntime.CompletionModeTool:
		return llm.ToolChoiceModeRequired
	default:
		return llm.ToolChoiceModeAutomatic
	}
}

func (e *Engine) validateToolChoiceSupport(ctx context.Context, mode llm.ToolChoiceMode) error {
	if mode != llm.ToolChoiceModeRequired {
		return nil
	}
	capabilities, err := e.providerCapabilities(ctx)
	if err != nil {
		return fmt.Errorf("resolve provider capabilities for required tool choice: %w", err)
	}
	return llm.ValidateToolChoiceSupport(capabilities, mode)
}

func (e *Engine) supportsPromptCacheKey(ctx context.Context) bool {
	caps, err := e.providerCapabilities(ctx)
	if err != nil {
		return false
	}
	return llm.SupportsPromptCacheKeyProvider(caps)
}

func supportsPromptCacheKeyForClient(ctx context.Context, client *observedModelClient) bool {
	if client == nil {
		return false
	}
	caps, err := client.capabilities(ctx)
	if err != nil {
		return false
	}
	return llm.SupportsPromptCacheKeyProvider(caps)
}

func (e *Engine) enableNativeWebSearch(ctx context.Context) (bool, error) {
	shape, err := e.lockedRequestShape()
	if err != nil {
		return false, err
	}
	if !tools.NeedsNativeWebSearch(shape.EnabledTools, shape.WebSearchMode) {
		return false, nil
	}
	caps, err := e.providerCapabilities(ctx)
	if err != nil {
		return false, fmt.Errorf("resolve provider capabilities for native web search: %w", err)
	}
	return caps.SupportsNativeWebSearch, nil
}

func (e *Engine) currentNodeExecutionActive() bool {
	_, active := e.currentNodeExecutionConfig()
	return active
}

func (e *Engine) workflowPromptActive() bool {
	_, configured := e.workflowPrompt()
	return configured
}

func (e *Engine) workflowPrompt() (*workflowruntime.PromptContract, bool) {
	if e == nil {
		return nil, false
	}
	if e.cfg.WorkflowPrompt != nil {
		return e.cfg.WorkflowPrompt, true
	}
	execution, active := e.currentNodeExecutionConfig()
	if !active {
		return nil, false
	}
	return &execution.PromptContract, true
}

func (e *Engine) requestWorkflowPrompt() (*workflowruntime.PromptContract, error) {
	prompt, configured := e.workflowPrompt()
	if !configured {
		return nil, nil
	}
	resolved := *prompt
	mode, err := e.workflowCompletionMode(prompt)
	if err != nil {
		return nil, err
	}
	resolved.CompletionMode = mode
	return &resolved, nil
}

func (e *Engine) CurrentNodeExecutionConfigured() bool {
	return e.currentNodeExecutionActive()
}

func (e *Engine) workflowCompletionMode(prompt *workflowruntime.PromptContract) (workflowruntime.CompletionMode, error) {
	promptMode, err := workflowruntime.ParseCompletionMode(string(prompt.CompletionMode))
	if err != nil {
		return "", err
	}
	snapshot := e.store.Meta().WorkflowSnapshot
	if snapshot == nil {
		return promptMode, nil
	}
	lockedMode, err := workflowruntime.ParseCompletionMode(string(snapshot.CompletionMode))
	if err != nil {
		return "", fmt.Errorf("parse Session-locked workflow completion mode: %w", err)
	}
	if lockedMode != promptMode {
		return "", fmt.Errorf(
			"workflow completion mode invariant violated: Session contract has %q while live execution has %q",
			lockedMode,
			promptMode,
		)
	}
	return lockedMode, nil
}

func (e *Engine) systemPrompt(locked session.LockedContract) (string, error) {
	if locked.HasSystemPrompt {
		return strings.TrimSpace(locked.SystemPrompt), nil
	}
	if prompt := strings.TrimSpace(locked.SystemPrompt); prompt != "" {
		return prompt, nil
	}
	prompt, err := e.buildSystemPromptSnapshotForRoot(locked, e.systemPromptWorkspaceRoot())
	if err != nil {
		return "", err
	}
	if err := e.store.BackfillLockedSystemPrompt(prompt); err != nil {
		return "", err
	}
	if meta := e.store.Meta(); meta.Locked != nil && meta.Locked.HasSystemPrompt {
		persisted := strings.TrimSpace(meta.Locked.SystemPrompt)
		prompt = persisted
	}
	e.lockedContractState().FillSystemPrompt(prompt)
	return prompt, nil
}

func (e *Engine) systemPromptWithoutBackfill(locked session.LockedContract) (string, error) {
	if locked.HasSystemPrompt {
		return strings.TrimSpace(locked.SystemPrompt), nil
	}
	if prompt := strings.TrimSpace(locked.SystemPrompt); prompt != "" {
		return prompt, nil
	}
	return e.buildSystemPromptSnapshotForRoot(locked, e.systemPromptWorkspaceRoot())
}

func summarizeOutputItemTypes(items []llm.ResponseItem) []string {
	if len(items) == 0 {
		return nil
	}
	counts := make(map[string]int, len(items))
	order := make([]string, 0, len(items))
	for _, item := range items {
		t := strings.TrimSpace(string(item.Type))
		if t == "" {
			t = "unknown"
		}
		if _, ok := counts[t]; !ok {
			order = append(order, t)
		}
		counts[t]++
	}
	out := make([]string, 0, len(order))
	for _, t := range order {
		out = append(out, fmt.Sprintf("%s:%d", t, counts[t]))
	}
	return out
}

type hostedToolExecution struct {
	Call           llm.ToolCall
	Result         tools.Result
	outputPosition int
}

func hostedToolExecutionsFromOutputItems(items []llm.ResponseItem, defs []tools.Definition) []hostedToolExecution {
	out := make([]hostedToolExecution, 0, len(items))
	for position, item := range items {
		switch item.Type {
		case llm.ResponseItemTypeFunctionCall, llm.ResponseItemTypeCustomToolCall:
			// The provider parser already classified these as local calls.
			continue
		}
		id, _ := textutil.OptionalTrimmed(item.ID)
		callID, _ := textutil.OptionalTrimmed(item.CallID)
		decoded := tools.HostedExecutionsFromOutputs([]tools.HostedToolOutput{{
			ID:     id,
			CallID: callID,
			Raw:    append(json.RawMessage(nil), item.Raw...),
		}}, defs)
		for _, execution := range decoded {
			out = append(out, hostedToolExecution{
				Call: llm.ToolCall{
					OutputIndex:  textutil.Value(item.OutputIndex),
					ID:           execution.Call.ID,
					Name:         string(execution.Call.Name),
					Input:        execution.Call.Input,
					ProviderItem: append(json.RawMessage(nil), execution.Call.ProviderItem...),
				},
				Result:         execution.Result,
				outputPosition: position,
			})
		}
	}
	return out
}

func (e *Engine) requestTools(prompt *workflowruntime.PromptContract) ([]llm.Tool, error) {
	workflowToolMode := prompt != nil && prompt.CompletionMode == workflowruntime.CompletionModeTool
	shape, err := e.lockedRequestShape()
	if err != nil {
		return nil, err
	}
	exposure := tools.RequestExposureContext{
		SupportsVision:     llm.LockedContractSupportsVisionInputs(e.store.Meta().Locked, e.cfg.Model),
		WorkflowCompletion: workflowToolMode,
	}
	defs := tools.RequestExposedDefinitionsForSession(shape.EnabledTools, e.registry.Definitions(), exposure)
	if workflowToolMode {
		if def, ok := tools.DefinitionFor(toolspec.ToolCompleteNode); ok && !definitionListContains(defs, toolspec.ToolCompleteNode) {
			defs = append(defs, def)
		}
	}
	if len(defs) == 0 {
		return nil, nil
	}
	out := make([]llm.Tool, 0, len(defs))
	caps := e.connectionSnapshot().transportCapabilities
	customPatchSupported := caps.SupportsResponsesAPI && caps.IsOpenAIFirstParty
	for _, d := range defs {
		tool := llm.Tool{Name: string(d.ID), Description: d.Description, Schema: d.Schema}
		if d.ID == toolspec.ToolCompleteNode {
			if !workflowToolMode {
				return nil, errors.New("workflow completion contract is unavailable")
			}
			document, err := workflowruntime.CompletionJSONSchema(prompt.Contract)
			if err != nil {
				return nil, fmt.Errorf("prepare complete_node request schema: %w", err)
			}
			schema, err := jsoncontract.NewPreparer(e.cfg.Debug).FunctionDocument(
				"workflow completion function",
				document,
			)
			if err != nil {
				return nil, fmt.Errorf("prepare complete_node request schema: %w", err)
			}
			tool.Schema = schema
		}
		if d.ID == toolspec.ToolPatch && customPatchSupported {
			tool.Schema = jsoncontract.Function{}
			tool.Custom = &llm.CustomToolFormat{Type: "grammar", Syntax: "lark", Definition: llm.PatchToolLarkGrammar}
		}
		out = append(out, tool)
	}
	return out, nil
}

func definitionListContains(defs []tools.Definition, id toolspec.ID) bool {
	for _, def := range defs {
		if def.ID == id {
			return true
		}
	}
	return false
}
