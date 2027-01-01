package runtime

import (
	"core/shared/runtimeids"
	"encoding/json"
	"strings"

	"core/server/llm"
	"core/shared/textutil"
)

type responseItemMessageWalker struct {
	currentAssistant *llm.Message
	emit             func(llm.Message)
}

func newResponseItemMessageWalker(emit func(llm.Message)) *responseItemMessageWalker {
	return &responseItemMessageWalker{emit: emit}
}

func (w *responseItemMessageWalker) Apply(item llm.ResponseItem) {
	if w == nil {
		return
	}
	switch item.Type {
	case llm.ResponseItemTypeMessage:
		msg := item.Message()
		w.flushAssistant()
		if msg.Role == llm.RoleAssistant {
			w.currentAssistant = &msg
			return
		}
		w.emit(msg)
	case llm.ResponseItemTypeFunctionCall, llm.ResponseItemTypeCustomToolCall:
		assistant := w.ensureAssistant()
		callID, _ := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		name, _ := textutil.OptionalTrimmed(item.Name)
		call := llm.ToolCall{
			ID:           runtimeids.ToolCallID(callID),
			Name:         name,
			Presentation: append(json.RawMessage(nil), item.ToolPresentation...),
			Input:        normalizeRuntimeToolInput(string(item.Arguments)),
			Custom:       llm.ResponseItemTypeIsCustomToolCall(item.Type),
			CustomInput:  item.CustomInput,
		}
		if call.Custom && call.CustomInput != nil &&
			strings.TrimSpace(*call.CustomInput) != "" {
			call.Input = normalizeRuntimeToolInput(*call.CustomInput)
		}
		assistant.ToolCalls = append(assistant.ToolCalls, call)
	case llm.ResponseItemTypeFunctionCallOutput, llm.ResponseItemTypeCustomToolOutput:
		w.flushAssistant()
		callID, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID)
		if !present {
			return
		}
		w.emit(item.ToolOutputMessage(runtimeids.ToolCallID(callID)))
	case llm.ResponseItemTypeReasoning:
		if reasoning, ok := item.EncryptedReasoning(); ok {
			assistant := w.ensureAssistant()
			assistant.ReasoningItems = append(assistant.ReasoningItems, reasoning)
		}
	}
}

func (w *responseItemMessageWalker) Flush() {
	if w == nil {
		return
	}
	w.flushAssistant()
}

func (w *responseItemMessageWalker) ensureAssistant() *llm.Message {
	if w.currentAssistant != nil {
		return w.currentAssistant
	}
	w.currentAssistant = &llm.Message{Role: llm.RoleAssistant}
	return w.currentAssistant
}

func (w *responseItemMessageWalker) flushAssistant() {
	if w.currentAssistant == nil {
		return
	}
	msg := *w.currentAssistant
	w.currentAssistant = nil
	if msg.Content == nil && len(msg.ToolCalls) == 0 && len(msg.ReasoningItems) == 0 {
		return
	}
	w.emit(msg)
}

func normalizeRuntimeToolInput(arguments string) json.RawMessage {
	arguments = strings.TrimSpace(arguments)
	if arguments == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(arguments)) {
		return json.RawMessage(arguments)
	}
	quoted, _ := json.Marshal(arguments)
	return quoted
}

func collectMaterializedToolCalls(segments ...[]llm.ResponseItem) map[runtimeids.ToolCallID]struct{} {
	out := make(map[runtimeids.ToolCallID]struct{})
	for _, items := range segments {
		for _, item := range items {
			if !isToolOutputItem(item.Type) {
				continue
			}
			if id, present := textutil.FirstOptionalTrimmed(item.CallID, item.ID); present {
				out[runtimeids.ToolCallID(id)] = struct{}{}
			}
		}
	}
	return out
}
