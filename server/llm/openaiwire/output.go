package openaiwire

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

func NewFunctionCallOutput(callID string, output json.RawMessage) (Raw, error) {
	callID, err := normalizeCallID(callID)
	if err != nil {
		return Raw{}, err
	}
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) > 0 && !json.Valid(trimmed) {
		return Raw{}, &ValidationError{Kind: ValidationInvalidOutput}
	}
	var value any
	if len(trimmed) == 0 {
		value = ""
	} else if items, ok := InputContentItems(trimmed); ok {
		value = items
	} else {
		value = OutputText(trimmed)
	}
	return encodeOutputEnvelope("function_call_output", callID, value)
}

func NewCustomToolOutput(callID string, output json.RawMessage) (Raw, error) {
	callID, err := normalizeCallID(callID)
	if err != nil {
		return Raw{}, err
	}
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) > 0 && !json.Valid(trimmed) {
		return Raw{}, &ValidationError{Kind: ValidationInvalidOutput}
	}
	if len(trimmed) == 0 {
		return encodeOutputEnvelope("custom_tool_call_output", callID, "")
	}
	return encodeOutputEnvelope(
		"custom_tool_call_output",
		callID,
		OutputText(trimmed),
	)
}

// OutputText returns the plaintext body used by the provider wire projection.
func OutputText(value []byte) string {
	if text, ok := decodeOutputText(value); ok {
		return text
	}
	return string(value)
}

// OutputTextBytes counts the provider text without copying an entire
// object or array just to take the length of its lexical representation.
func OutputTextBytes(value []byte) int {
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		if size, ok := simpleStringBytes(trimmed[1 : len(trimmed)-1]); ok && utf8.Valid(value) && json.Valid(value) {
			return size
		}
	}
	if text, ok := decodeOutputText(value); ok {
		return len(text)
	}
	return len(value)
}

// In a valid UTF-8 JSON string, each non-Unicode escape uses two bytes
// for one output byte. Leave Unicode escapes (including surrogate pairs)
// and malformed input to the decoder used for the wire text.
func simpleStringBytes(body []byte) (int, bool) {
	size := len(body)
	for {
		i := bytes.IndexByte(body, '\\')
		if i < 0 {
			return size, true
		}
		if i+1 == len(body) || body[i+1] == 'u' {
			return 0, false
		}
		body = body[i+2:]
		size--
	}
}

func decodeOutputText(value []byte) (string, bool) {
	// Unmarshaling into a string accepts a JSON string or null.
	if trimmed := bytes.TrimSpace(value); len(trimmed) == 0 || (trimmed[0] != '"' && trimmed[0] != 'n') {
		return "", false
	}
	var decoded string
	err := json.Unmarshal(value, &decoded)
	return decoded, err == nil
}

func encodeOutputEnvelope(kind, callID string, output any) (Raw, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Output any    `json:"output"`
	}{
		Type:   kind,
		CallID: callID,
		Output: output,
	}); err != nil {
		return Raw{}, err
	}
	return Raw{bytes: bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'})}, nil
}

func normalizeCallID(callID string) (string, error) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return "", &ValidationError{Kind: ValidationMissingCallID}
	}
	return callID, nil
}
