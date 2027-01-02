package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"core/shared/modelcontract"
)

func protectOpenCodeResponseEvidence(evidence *modelcontract.ProviderUsageEvidence, credential string) {
	// A redacted identifier would look like a real model or response ID to
	// downstream consumers. Drop tainted metadata and keep ordinary evidence verbatim.
	for _, field := range []**string{&evidence.ResponseID, &evidence.ServedModel, &evidence.ServedServiceTier} {
		if openCodeStringEchoesCredential(*field, credential) {
			*field = nil
		}
	}
	evidence.Usage = safeOpenCodeEvidenceJSON(evidence.Usage, credential)
	evidence.UsageMetadata = safeOpenCodeEvidenceJSON(evidence.UsageMetadata, credential)
	evidence.HostedTools = slices.DeleteFunc(evidence.HostedTools, func(tool modelcontract.HostedToolUsageEvidence) bool {
		return openCodeStringEchoesCredential(tool.ID, credential) ||
			openCodeStringEchoesCredential(tool.Type, credential) ||
			openCodeStringEchoesCredential(tool.Status, credential) ||
			safeOpenCodeEvidenceJSON(tool.Usage, credential) != tool.Usage
	})
}

func openCodeStringEchoesCredential(value *string, credential string) bool {
	return value != nil && strings.Contains(*value, credential)
}

func safeOpenCodeEvidenceJSON(raw *json.RawMessage, credential string) *json.RawMessage {
	if raw == nil || !openCodeJSONIsCredentialFree(bytes.NewReader(*raw), credential) {
		return nil
	}
	return raw
}

func openCodeJSONIsCredentialFree(payload io.Reader, credential string) bool {
	decoder := json.NewDecoder(payload)
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return true
		}
		if err != nil {
			return false
		}
		switch value := token.(type) {
		case string:
			if strings.Contains(value, credential) {
				return false
			}
		case json.Number:
			if strings.Contains(value.String(), credential) {
				return false
			}
		}
	}
}
