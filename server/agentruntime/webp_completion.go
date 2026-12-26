package runtime

import (
	"encoding/json"
	"fmt"

	"core/server/llm"
	"core/server/llm/openaiwire"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/tools/readimage"
	"core/shared/textutil"
)

func webpPresentationOutcome(attachment *session.WebPAttachment) *tools.WebPOutcome {
	if attachment == nil {
		return nil
	}
	if attachment.File != nil {
		return textutil.Value(tools.WebPSaved)
	}
	return textutil.Value(tools.WebPUnavailable)
}

func validateCompactionWebPReplacement(items []llm.ResponseItem, files []session.WebPArtifact) error {
	if len(files) == 0 {
		return nil
	}
	digests := make(map[string]struct{}, len(files))
	for _, file := range files {
		digests[file.Digest] = struct{}{}
	}
	matches := func(reference string) bool {
		mediaType, data, inline, err := llm.DecodeImageDataURL(reference)
		if err != nil || !inline || mediaType != "image/webp" {
			return false
		}
		_, ok := digests[session.WebPDigest(data)]
		return ok
	}
	for _, item := range items {
		var envelope struct {
			Type    llm.ResponseItemType `json:"type"`
			Content json.RawMessage      `json:"content"`
			Output  json.RawMessage      `json:"output"`
		}
		if len(item.Raw) != 0 {
			if err := json.Unmarshal(item.Raw, &envelope); err != nil {
				return fmt.Errorf("inspect Grok compaction item: %w", err)
			}
		}
		var content json.RawMessage
		switch envelope.Type {
		case llm.ResponseItemTypeMessage:
			content = envelope.Content
		case llm.ResponseItemTypeFunctionCallOutput, llm.ResponseItemTypeCustomToolOutput:
			content = envelope.Output
			var encoded string
			if json.Unmarshal(content, &encoded) == nil {
				content = json.RawMessage(encoded)
			}
		default:
			// Opaque Grok items can carry an exact data URL in an extension
			// field, even when the provider supplies no attachment envelope.
			var opaque any
			if len(item.Raw) != 0 {
				if err := json.Unmarshal(item.Raw, &opaque); err != nil {
					return fmt.Errorf("inspect opaque Grok compaction item: %w", err)
				}
				if opaqueContainsSavedWebP(opaque, matches) {
					return fmt.Errorf("Grok compaction returned a saved view_image WebP")
				}
			}
		}
		if parts, ok := openaiwire.DecodeInputContentItems(content); ok {
			for _, part := range parts {
				if part.Type == "input_image" && matches(part.ImageURL) {
					return fmt.Errorf("Grok compaction returned a saved view_image WebP")
				}
			}
		}
	}
	return nil
}

func opaqueContainsSavedWebP(value any, matches func(string) bool) bool {
	switch value := value.(type) {
	case string:
		return matches(value)
	case []any:
		for _, child := range value {
			if opaqueContainsSavedWebP(child, matches) {
				return true
			}
		}
	case map[string]any:
		for _, child := range value {
			if opaqueContainsSavedWebP(child, matches) {
				return true
			}
		}
	}
	return false
}
func (e *Engine) restoreToolCompletion(record session.ToolCompletionRecord) error {
	completion, err := storedToolCompletionFromSessionRecord(record)
	if err != nil {
		return fmt.Errorf("restore session tool completion record: %w", err)
	}
	if completion.WebP != nil {
		if !e.store.UsesExternalWebP() {
			return fmt.Errorf("external WebP in inline Session completion %s", record.CallID)
		}
		var data []byte
		if file := completion.WebP.File; file != nil {
			data, err = e.store.ReadWebP(*file)
			if err != nil {
				return err
			}
		}
		if err := projectWebPCompletion(&completion, data); err != nil {
			return err
		}
	}
	e.transcriptRuntimeState().RecordStoredToolCompletion(completion)
	return nil
}

func projectWebPCompletion(completion *storedToolCompletion, data []byte) error {
	var err error
	if file := completion.WebP.File; file != nil {
		completion.Output, err = readimage.WebPOutput(data, file.Detail)
	} else {
		completion.Output, err = json.Marshal(tools.UnavailableImageMessage)
	}
	return err
}
