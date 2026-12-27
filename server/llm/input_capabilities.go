package llm

import (
	"encoding/json"
	"fmt"

	"core/server/llm/openaiwire"
)

// Decode the content field directly from the message bytes. Only the
// envelope is required to decode. A scalar or unknown part is still an
// unstructured message for both validation and token accounting.
type messageInputContent []openaiwire.InputContent

func (c *messageInputContent) UnmarshalJSON(data []byte) error {
	*c, _ = openaiwire.DecodeInputContentItems(data)
	return nil
}

func decodeMessageInputContent(raw json.RawMessage) ([]openaiwire.InputContent, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var message struct {
		Content messageInputContent `json:"content"`
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, err
	}
	return message.Content, nil
}

func ValidateVisionInputs(items []ResponseItem, supported bool) error {
	if supported {
		return nil
	}
	for _, item := range items {
		var content []openaiwire.InputContent
		switch item.Type {
		case ResponseItemTypeMessage:
			var err error
			content, err = decodeMessageInputContent(item.Raw)
			if err != nil {
				return fmt.Errorf("%w: decode caller message content: %w", ErrInvalidRequest, err)
			}
		case ResponseItemTypeFunctionCallOutput:
			content, _ = openaiwire.DecodeInputContentItems(item.Output)
		default:
			continue
		}
		for _, part := range content {
			switch part.Type {
			case "input_image", "input_file":
				return fmt.Errorf("%w: nano model does not support vision inputs", ErrInvalidRequest)
			}
		}
	}
	return nil
}
