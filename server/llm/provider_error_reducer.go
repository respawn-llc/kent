package llm

import (
	"fmt"
	"net/http"
	"strings"
)

// ProviderErrorReducer reduces provider failures using provider-owned evidence.
type ProviderErrorReducer interface {
	Reduce(err error, rawResp *http.Response) (*ProviderAPIError, bool)
	// Classify makes the provider-specific category decision from structured evidence.
	Classify(evidence ProviderErrorEvidence) UnifiedErrorCode
}

type ProviderErrorSource uint8

const (
	ProviderErrorSourceHTTPResponse ProviderErrorSource = iota
	ProviderErrorSourceStreamEvent
)

// ProviderErrorCodeKind retains whether a provider code arrived as a JSON string or number.
type ProviderErrorCodeKind uint8

const (
	ProviderErrorCodeKindString ProviderErrorCodeKind = iota + 1
	ProviderErrorCodeKindNumber
)

// ProviderErrorCode is reducer-local wire evidence, not a client-facing error field.
type ProviderErrorCode struct {
	Kind ProviderErrorCodeKind
	Text string
}

// ProviderErrorEnvelopeOrigin identifies the structured error envelope selected by the decoder.
type ProviderErrorEnvelopeOrigin uint8

const (
	ProviderErrorEnvelopeOriginTopLevel ProviderErrorEnvelopeOrigin = iota + 1
	ProviderErrorEnvelopeOriginError
	ProviderErrorEnvelopeOriginResponseError
	ProviderErrorEnvelopeOriginIncomplete
	ProviderErrorEnvelopeOriginFlatError
	ProviderErrorEnvelopeOriginSDKProjection
)

// ProviderErrorFieldKind records the JSON kind of the Responses error field.
type ProviderErrorFieldKind uint8

const (
	ProviderErrorFieldKindMissing ProviderErrorFieldKind = iota
	ProviderErrorFieldKindNull
	ProviderErrorFieldKindObject
	ProviderErrorFieldKindString
	ProviderErrorFieldKindMalformed
)

// ProviderErrorEventKind is the validated Responses event kind used for classification and advice.
type ProviderErrorEventKind uint8

const (
	ProviderErrorEventKindUnknown ProviderErrorEventKind = iota
	ProviderErrorEventKindError
	ProviderErrorEventKindResponseFailed
	ProviderErrorEventKindOther
)

// ProviderErrorEvidence is server-local structured evidence supplied to a provider classifier.
type ProviderErrorEvidence struct {
	StatusCode     *int
	Code           *ProviderErrorCode
	ProviderType   string
	Source         ProviderErrorSource
	EnvelopeOrigin ProviderErrorEnvelopeOrigin
	ErrorFieldKind ProviderErrorFieldKind
	EventKind      ProviderErrorEventKind
}

func providerErrorReducerForID(providerID string) (ProviderErrorReducer, error) {
	normalizedID := strings.TrimSpace(providerID)
	registration, ok := lookupProviderVariantContract(normalizedID)
	if !ok {
		return nil, fmt.Errorf("no error reducer registered for provider_id %q; register a provider contract variant for this provider_id", normalizedID)
	}
	reducer := registration.Variant.NewErrorReducer(normalizedID)
	if reducer == nil {
		return nil, fmt.Errorf("error reducer factory returned nil for provider_id %q", normalizedID)
	}
	return reducer, nil
}
