package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/tools/readimage"
	"core/shared/imagefileio"
	"core/shared/runtimeids"
	"core/shared/toolspec"
)

func applyWebPResult(completion *storedToolCompletion) {
	if completion.WebP == nil {
		return
	}
	if completion.WebP.File != nil {
		_, completion.ViewedImageKind = tools.ViewedRasterImage()
		return
	}
	result := tools.ErrorResult(tools.Call{ID: completion.CallID, Name: completion.Name}, "Image unavailable.")
	completion.IsError = result.IsError
	completion.Output = result.Output
	completion.Summary = result.Summary
	completion.ViewedImageKind = nil
}

func validateCompactionWebPReplacement(input, output []llm.ResponseItem, files map[runtimeids.ToolCallID]session.WebPArtifact) error {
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
		_, ok := digests[imagefileio.SHA256(data)]
		return ok
	}
	imageCalls := make(map[string]struct{})
	for _, item := range input {
		if item.CallID != nil && isGrokCompactionViewImageCall(item) {
			imageCalls[*item.CallID] = struct{}{}
		}
	}
	for _, item := range output {
		if isToolCallItem(item.Type) {
			retainedImageCall := false
			if item.CallID != nil {
				if _, retained := files[runtimeids.ToolCallID(*item.CallID)]; retained {
					return fmt.Errorf("Grok compaction returned view_image call %q with a saved WebP", *item.CallID)
				}
				_, retainedImageCall = imageCalls[*item.CallID]
			}
			if !retainedImageCall && isGrokCompactionViewImageCall(item) {
				return errors.New("Grok compaction requested view_image while a saved WebP was active")
			}
		}
		if len(item.Raw) == 0 {
			continue
		}
		wire, err := grokCompactionWireValues(item.Raw)
		if err != nil {
			return fmt.Errorf("inspect Grok compaction item: %w", err)
		}
		if containsSavedWebP(wire, matches) {
			return errors.New("Grok compaction returned a saved view_image WebP")
		}
	}
	return nil
}

func isGrokCompactionViewImageCall(item llm.ResponseItem) bool {
	if !isToolCallItem(item.Type) || item.Name == nil {
		return false
	}
	tool, ok := toolspec.ResolveModelToolName(*item.Name, nil)
	return ok && tool == toolspec.ToolViewImage
}

func grokCompactionWireValues(raw json.RawMessage) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var wire map[string]any
	if err := decoder.Decode(&wire); err != nil {
		return nil, err
	}
	// Tool output can hold a JSON-encoded value. Decode only this wire field;
	// the returned provider item itself is left intact.
	kind, _ := wire["type"].(string)
	if isToolOutputItem(llm.ResponseItemType(kind)) {
		if encoded, ok := wire["output"].(string); ok && json.Valid([]byte(encoded)) {
			decoder := json.NewDecoder(bytes.NewBufferString(encoded))
			decoder.UseNumber()
			var output any
			if err := decoder.Decode(&output); err != nil {
				return nil, err
			}
			wire["output"] = output
		}
	}
	return wire, nil
}

func containsSavedWebP(value any, matches func(string) bool) bool {
	switch value := value.(type) {
	case string:
		return matches(value)
	case []any:
		for _, child := range value {
			if containsSavedWebP(child, matches) {
				return true
			}
		}
	case map[string]any:
		for _, child := range value {
			if containsSavedWebP(child, matches) {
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
			data, err = e.store.RestoreWebP(*file, e.cfg.WebPRecovery)
			if err != nil {
				return err
			}
			if data == nil {
				completion.WebP = &session.WebPAttachment{}
				applyWebPResult(&completion)
			}
		}
		if err := projectWebPCompletion(&completion, data); err != nil {
			return err
		}
	}
	e.transcriptState.RecordStoredToolCompletion(completion)
	return nil
}

func projectWebPCompletion(completion *storedToolCompletion, data []byte) error {
	if file := completion.WebP.File; file != nil {
		var err error
		completion.Output, err = readimage.WebPOutput(data, file.Detail)
		return err
	}
	return nil
}
