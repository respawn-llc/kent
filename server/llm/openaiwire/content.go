package openaiwire

import (
	"bytes"
	"encoding/json"
	"strings"
)

type InputContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Detail   string `json:"detail,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	FileData string `json:"file_data,omitempty"`
	FileURL  string `json:"file_url,omitempty"`
	Filename string `json:"filename,omitempty"`
}

func InputContentItems(raw json.RawMessage) ([]InputContent, bool) {
	items, ok := DecodeInputContentItems(raw)
	if !ok {
		return nil, false
	}
	for index := range items {
		item := &items[index]
		if item.Type == "input_image" {
			switch item.Detail {
			case "low", "high", "auto", "original":
			default:
				item.Detail = ""
			}
		}
	}
	return items, true
}

// DecodeInputContentItems interprets structured content without wire-only detail
// normalization, so local estimation retains the supplied image parameters.
func DecodeInputContentItems(raw json.RawMessage) ([]InputContent, bool) {
	// Most tool outputs are JSON strings. Only arrays can supply content
	// items. Still decode the original bytes to preserve JSON validation.
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []InputContent
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
		return nil, false
	}
	for index := range items {
		item := &items[index]
		item.Type = strings.ToLower(strings.TrimSpace(item.Type))
		switch item.Type {
		case "input_text":
		case "input_image":
			item.ImageURL = strings.TrimSpace(item.ImageURL)
			if item.ImageURL == "" {
				return nil, false
			}
			item.Detail = strings.ToLower(strings.TrimSpace(item.Detail))
		case "input_file":
			item.FileID = strings.TrimSpace(item.FileID)
			item.FileData = strings.TrimSpace(item.FileData)
			item.FileURL = strings.TrimSpace(item.FileURL)
			item.Filename = strings.TrimSpace(item.Filename)
			if item.FileID == "" && item.FileData == "" && item.FileURL == "" {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return items, true
}
