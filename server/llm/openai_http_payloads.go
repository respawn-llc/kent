package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

// ErrCustomToolNameRequired is returned when a custom tool param omits its name.
// Callers match it via errors.Is.
var ErrCustomToolNameRequired = errors.New("custom tool name is required")

type responsesRequestPayloadBuilder struct {
	policy         responsesPolicy
	store          bool
	cyberAccess    bool
	modelVerbosity string
	capabilities   ProviderCapabilities
}

type responsesPayloadToolControls struct {
	tools  []responses.ToolUnionParam
	choice responses.ToolChoiceOptions
}

// This comparable projection is the entire request input to the provider's
// controls builder. History and per-turn routing are always handled separately.
type responsesPayloadControls struct {
	*RequestDeclarations
	Temperature             float64
	MaxTokens               int
	ReasoningEffort         string
	SupportsReasoningEffort bool
	FastMode                bool
	EnableNativeWebSearch   bool
	PromptCacheKey          string
	ToolChoiceMode          ToolChoiceMode
}

func (r ResponsesRequest) payloadControls(prior *RequestDeclarations) responsesPayloadControls {
	return responsesPayloadControls{
		RequestDeclarations:     prior.snapshot(r.Model, r.SystemPrompt, r.Tools, r.StructuredOutput),
		Temperature:             r.Temperature,
		MaxTokens:               r.MaxTokens,
		ReasoningEffort:         r.ReasoningEffort,
		SupportsReasoningEffort: r.SupportsReasoningEffort,
		FastMode:                r.FastMode,
		EnableNativeWebSearch:   r.EnableNativeWebSearch,
		PromptCacheKey:          r.PromptCacheKey,
		ToolChoiceMode:          r.ToolChoiceMode,
	}
}

func effectiveServiceTier(fastMode bool, capabilities ProviderCapabilities) *responses.ResponseNewParamsServiceTier {
	if fastMode && SupportsFastModeProvider(capabilities) {
		tier := responses.ResponseNewParamsServiceTierPriority
		return &tier
	}
	return nil
}

func (t *HTTPTransport) effectiveRequestCapabilities(connectionCapabilities ProviderCapabilities) ProviderCapabilities {
	if t.RequestCapabilities != nil {
		return *t.RequestCapabilities
	}
	return connectionCapabilities
}

func (t *HTTPTransport) requestPayloadBuilder(connectionCapabilities ProviderCapabilities, policy responsesPolicy) responsesRequestPayloadBuilder {
	return responsesRequestPayloadBuilder{
		policy:      policy,
		cyberAccess: t.CyberAccess,
		store:       t.Store, modelVerbosity: strings.ToLower(strings.TrimSpace(t.ModelVerbosity)),
		capabilities: t.effectiveRequestCapabilities(connectionCapabilities),
	}
}

func (t *HTTPTransport) buildPayload(request ResponsesRequest, mode OpenAIAuthMode, capabilities ProviderCapabilities) (responses.ResponseNewParams, error) {
	variant := t.registration.Variant
	builder := t.requestPayloadBuilder(capabilities, variant.ResponsesPolicy)
	return builder.BuildResponse(request, mode)
}

func (t *HTTPTransport) buildDispatchPayload(
	request ResponsesRequest,
	mode OpenAIAuthMode,
	capabilities ProviderCapabilities,
	projection *codexDispatchProjection,
) (responses.ResponseNewParams, error) {
	payload, err := t.buildPayload(request, mode, capabilities)
	if err != nil {
		return responses.ResponseNewParams{}, err
	}
	applyCodexClientMetadata(&payload, projection, nil)
	return payload, nil
}

func (b responsesRequestPayloadBuilder) BuildResponse(request ResponsesRequest, mode OpenAIAuthMode) (responses.ResponseNewParams, error) {
	input, err := request.prepareInput(buildResponsesInput)
	if err != nil {
		return responses.ResponseNewParams{}, err
	}
	out, err := b.buildControls(request.payloadControls(nil), mode)
	if err != nil {
		return responses.ResponseNewParams{}, err
	}
	out.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: input}
	return out, nil
}

func (request ResponsesRequest) prepareInput(build func([]ResponseItem) (responses.ResponseInputParam, error)) (responses.ResponseInputParam, error) {
	if err := ValidateModelReasoningEffort(request.Model, request.ReasoningEffort); err != nil {
		return nil, err
	}
	return build(request.Items)
}

func (b responsesRequestPayloadBuilder) buildControls(request responsesPayloadControls, mode OpenAIAuthMode) (responses.ResponseNewParams, error) {
	toolControls, err := b.prepareToolControls(request)
	if err != nil {
		return responses.ResponseNewParams{}, err
	}

	out := responses.ResponseNewParams{Model: request.model}
	if cacheKey := strings.TrimSpace(request.PromptCacheKey); cacheKey != "" && SupportsPromptCacheKeyProvider(b.capabilities) {
		out.PromptCacheKey = openai.String(cacheKey)
	}
	if instructions := strings.TrimSpace(request.systemPrompt); instructions != "" {
		out.Instructions = openai.String(instructions)
	}
	if len(toolControls.tools) > 0 {
		out.Tools = toolControls.tools
		out.ToolChoice = responses.ResponseNewParamsToolChoiceUnion{
			OfToolChoiceMode: openai.Opt(toolControls.choice),
		}
	}
	if request.FastMode && SupportsFastModeProvider(b.capabilities) {
		out.ServiceTier = responses.ResponseNewParamsServiceTierPriority
	}
	if err := b.policy.configurePayload(b, request, mode, &out); err != nil {
		return responses.ResponseNewParams{}, err
	}
	return out, nil
}

func (b responsesRequestPayloadBuilder) prepareToolControls(request responsesPayloadControls) (responsesPayloadToolControls, error) {
	if err := ValidateToolChoiceSupport(b.capabilities, request.ToolChoiceMode); err != nil {
		return responsesPayloadToolControls{}, err
	}
	tools, err := b.buildTools(request.tools, request.EnableNativeWebSearch)
	if err != nil {
		return responsesPayloadToolControls{}, err
	}
	if request.ToolChoiceMode == ToolChoiceModeRequired && len(tools) == 0 {
		return responsesPayloadToolControls{}, fmt.Errorf("%w: required tool choice needs at least one materialized tool", ErrInvalidRequest)
	}
	choice, err := openAIToolChoice(request.ToolChoiceMode)
	if err != nil {
		return responsesPayloadToolControls{}, err
	}
	return responsesPayloadToolControls{tools: tools, choice: choice}, nil
}

func openAIToolChoice(mode ToolChoiceMode) (responses.ToolChoiceOptions, error) {
	switch mode {
	case ToolChoiceModeAutomatic:
		return responses.ToolChoiceOptionsAuto, nil
	case ToolChoiceModeRequired:
		return responses.ToolChoiceOptionsRequired, nil
	default:
		return "", fmt.Errorf("%w: unknown tool choice mode %q", ErrInvalidRequest, mode)
	}
}

func (b responsesRequestPayloadBuilder) BuildCompactV2(request ResponsesRequest, mode OpenAIAuthMode) (responses.ResponseNewParams, error) {
	out, err := b.BuildResponse(request, mode)
	if err != nil {
		return responses.ResponseNewParams{}, err
	}
	input := out.Input.OfInputItemList
	trigger := responses.NewResponseInputItemCompactionTriggerParam()
	input = append(input, responses.ResponseInputItemUnionParam{OfCompactionTrigger: &trigger})
	out.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: input}
	return out, nil
}

func applyCodexClientMetadata(payload interface{ SetExtraFields(map[string]any) }, projection *codexDispatchProjection, turnState *string) {
	if projection == nil {
		return
	}
	metadata := map[string]string{"x-codex-turn-metadata": projection.TurnMetadataJSON}
	if turnState != nil {
		metadata[codexTurnStateHeader] = *turnState
	}
	payload.SetExtraFields(map[string]any{"client_metadata": metadata})
}

func (b responsesRequestPayloadBuilder) buildTools(requestTools []Tool, enableNativeWebSearch bool) ([]responses.ToolUnionParam, error) {
	tools := make([]responses.ToolUnionParam, 0, len(requestTools)+1)
	for _, tool := range requestTools {
		toolParam, err := buildFunctionToolParam(tool)
		if err != nil {
			return nil, err
		}
		tools = append(tools, toolParam)
	}
	if enableNativeWebSearch {
		tools = append(tools, responses.ToolParamOfWebSearch(responses.WebSearchToolTypeWebSearch))
	}
	return tools, nil
}

func buildFunctionToolParam(tool Tool) (responses.ToolUnionParam, error) {
	if tool.Custom != nil {
		name := strings.TrimSpace(tool.Name)
		if name == "" {
			return responses.ToolUnionParam{}, ErrCustomToolNameRequired
		}
		format := shared.CustomToolInputFormatUnionParam{}
		switch strings.TrimSpace(tool.Custom.Type) {
		case "grammar":
			definition := tool.Custom.Definition
			if strings.TrimSpace(definition) == "" {
				return responses.ToolUnionParam{}, fmt.Errorf("custom tool grammar definition is required for %s", name)
			}
			syntax := strings.TrimSpace(tool.Custom.Syntax)
			if syntax == "" {
				syntax = "lark"
			}
			format = shared.CustomToolInputFormatParamOfGrammar(definition, syntax)
		case "", "text":
			text := shared.NewCustomToolInputFormatTextParam()
			format = shared.CustomToolInputFormatUnionParam{OfText: &text}
		default:
			return responses.ToolUnionParam{}, fmt.Errorf("unsupported custom tool format %q for %s", tool.Custom.Type, name)
		}
		custom := responses.CustomToolParam{Name: name, Format: format}
		if description := strings.TrimSpace(tool.Description); description != "" {
			custom.Description = openai.String(description)
		}
		return responses.ToolUnionParam{OfCustom: &custom}, nil
	}
	if !tool.Schema.Prepared() {
		return responses.ToolUnionParam{}, fmt.Errorf("tool schema is not prepared for %s", tool.Name)
	}
	raw, err := json.Marshal(struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      bool            `json:"strict"`
	}{
		Type:        "function",
		Name:        tool.Name,
		Description: strings.TrimSpace(tool.Description),
		Parameters:  json.RawMessage(tool.Schema.JSON()),
		Strict:      tool.Schema.Strict(),
	})
	if err != nil {
		return responses.ToolUnionParam{}, fmt.Errorf("serialize tool schema for %s: %w", tool.Name, err)
	}
	function := param.Override[responses.FunctionToolParam](json.RawMessage(raw))
	return responses.ToolUnionParam{OfFunction: &function}, nil
}

func buildResponseTextConfig(output *StructuredOutput, verbosity string) (responses.ResponseTextConfigParam, bool, error) {
	text := responses.ResponseTextConfigParam{}
	if verbosity != "" {
		text.Verbosity = responses.ResponseTextConfigVerbosity(verbosity)
	}
	if output == nil {
		return text, text.Verbosity != "", nil
	}
	if !output.Schema.Prepared() {
		return responses.ResponseTextConfigParam{}, false, errors.New("structured output schema is not prepared")
	}
	format, err := buildStructuredOutputFormat(output)
	if err != nil {
		return responses.ResponseTextConfigParam{}, false, err
	}
	text.Format = format
	return text, true, nil
}

func buildStructuredOutputFormat(
	output *StructuredOutput,
) (responses.ResponseFormatTextConfigUnionParam, error) {
	raw, err := json.Marshal(struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Schema      json.RawMessage `json:"schema"`
		Strict      bool            `json:"strict"`
		Description string          `json:"description,omitempty"`
	}{
		Type:        "json_schema",
		Name:        strings.TrimSpace(output.Name),
		Schema:      json.RawMessage(output.Schema.JSON()),
		Strict:      output.Schema.Strict(),
		Description: strings.TrimSpace(output.Description),
	})
	if err != nil {
		return responses.ResponseFormatTextConfigUnionParam{}, fmt.Errorf(
			"serialize structured output schema for %s: %w",
			output.Name,
			err,
		)
	}
	format := param.Override[responses.ResponseFormatTextJSONSchemaConfigParam](json.RawMessage(raw))
	return responses.ResponseFormatTextConfigUnionParam{OfJSONSchema: &format}, nil
}

func shouldApplyReasoningEffort(contractSupport bool, model, effort string) bool {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return false
	}
	if contractSupport {
		return true
	}
	return SupportsReasoningEffortModel(model)
}

func buildReasoningParam(model, effort string) shared.ReasoningParam {
	param := shared.ReasoningParam{Effort: shared.ReasoningEffort(strings.TrimSpace(effort))}
	if SupportsReasoningSummaryModel(model) {
		param.Summary = shared.ReasoningSummaryConcise
	}
	return param
}

func configuredTextVerbosity(model, configured string, providerCaps ProviderCapabilities) string {
	normalized := strings.ToLower(strings.TrimSpace(configured))
	switch normalized {
	case "low", "medium", "high":
	default:
		return ""
	}
	support := VerbositySupportForModelAndProvider(model, providerCaps)
	if !support.Supported {
		return ""
	}
	for _, level := range support.Levels {
		if level == normalized {
			return normalized
		}
	}
	return ""
}
