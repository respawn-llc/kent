package runtime

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/server/tools/readimage"
	"core/shared/textutil"
	"core/shared/toolspec"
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

// Native compaction can return opaque JSON. Inspect its string values without
// reshaping any provider item. Local summary text and encrypted checkpoints
// don't carry the original model attachment.
func validateCompactionWebPReplacement(record session.HistoryReplacementRecord, files []session.WebPArtifact) error {
	items := record.Items
	if record.CompactedOutput != nil {
		items = record.CompactedOutput.Summary
	}
	for _, item := range items {
		if item.Type == session.ProviderHistoryItemTypeFunctionCall && item.Name != nil && *item.Name == string(toolspec.ToolViewImage) {
			return fmt.Errorf("native compaction requested view_image")
		}
		if len(files) == 0 || len(item.Raw) == 0 || item.Type == session.ProviderHistoryItemTypeCompaction {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(item.Raw))
		for {
			token, err := decoder.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return fmt.Errorf("inspect compaction item for retained WebP: %w", err)
			}
			text, ok := token.(string)
			if !ok {
				continue
			}
			encoded, ok := strings.CutPrefix(text, readimage.WebPDataURLPrefix)
			if !ok {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				continue
			}
			for _, file := range files {
				if file.Matches(data) {
					return fmt.Errorf("native compaction returned a saved view_image WebP (%s)", file.ID)
				}
			}
		}
	}
	return nil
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
	if err != nil {
		return err
	}
	completion.ProviderItems = llm.PrepareResponsesInputItems([]llm.ResponseItem{{
		Type:   llm.ResponseItemTypeFunctionCallOutput,
		CallID: textutil.Value(string(completion.CallID)),
		Name:   textutil.Value(string(completion.Name)),
		Output: completion.Output,
	}})
	return nil
}
