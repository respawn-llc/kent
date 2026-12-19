package llm

import (
	"net/http"

	"core/server/httpcompression"
	"core/shared/config"
	"core/shared/modelcontract"
	"core/shared/runtimeids"
	"core/shared/textutil"

	"github.com/openai/openai-go/v3/responses"
)

func openCodeVariant(protocol config.ConnectionProtocol, baseURL string) ProviderVariantContract {
	return ProviderVariantContract{
		ProviderID:         string(protocol),
		generationProtocol: responsesSSE,
		BaseURL:            textutil.Value(baseURL),
		ReasoningType:      textutil.Value(modelcontract.ReasoningTypeUnencrypted),
		ResponsesPolicy:    openCodeResponsesPolicy{},
		RequestCompression: httpcompression.ContentCodingIdentity,
		NewErrorReducer:    newOpenAICompatibleErrorReducer,
		Capabilities: ProviderCapabilities{
			ProviderID:           string(protocol),
			SupportsResponsesAPI: true,
		},
	}
}

type openCodeResponsesPolicy struct {
	plainResponsesPolicy
	sessionID runtimeids.SessionID
}

func (p openCodeResponsesPolicy) requestHeaders(string, ResponsesRequest, responsesDispatchPreparation) http.Header {
	headers := make(http.Header)
	headers.Set("X-OpenCode-Session", p.sessionID.String())
	return headers
}

func (openCodeResponsesPolicy) configurePayload(_ responsesRequestPayloadBuilder, request ResponsesRequest, _ OpenAIAuthMode, out *responses.ResponseNewParams) error {
	applySamplingControls(request, out)
	return applyResponseTextConfig(request, "", out)
}
