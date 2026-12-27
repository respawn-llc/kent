package runtime

import (
	"core/server/llm"
	"core/server/tools"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	"fmt"
	"os"
	goruntime "runtime"
	"strings"
)

func normalizeMessageForTranscript(msg llm.Message, workingDir string) llm.Message {
	normalized, err := normalizeMessageForTranscriptChecked(msg, workingDir)
	if err != nil {
		panic(err)
	}
	return normalized
}

func normalizeMessageForTranscriptChecked(msg llm.Message, workingDir string) (llm.Message, error) {
	if len(msg.ToolCalls) == 0 {
		return msg, nil
	}
	normalized := msg
	calls, err := normalizeToolCallsForTranscriptChecked(msg.ToolCalls, workingDir)
	if err != nil {
		return llm.Message{}, err
	}
	normalized.ToolCalls = calls
	return normalized, nil
}

func normalizeToolCallsForTranscriptChecked(calls []llm.ToolCall, workingDir string) ([]llm.ToolCall, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	out := make([]llm.ToolCall, 0, len(calls))
	for _, call := range calls {
		normalized, err := normalizeToolCallForTranscriptChecked(call, workingDir)
		if err != nil {
			return nil, err
		}
		out = append(out, normalized)
	}
	return out, nil
}

func normalizeToolCallForTranscriptChecked(call llm.ToolCall, workingDir string) (llm.ToolCall, error) {
	projection, err := projectToolCallTranscriptPresentation(
		call,
		workingDir,
		callArgumentsExecutable,
	)
	if err != nil {
		return llm.ToolCall{}, err
	}
	return normalizeToolCallWithMeta(call, projection.meta, projection.acceptedShellInputField)
}

func normalizeAcceptedNativeToolCallForTranscriptChecked(
	call llm.ToolCall,
	workingDir string,
	shellInputField *string,
) (llm.ToolCall, error) {
	projection, err := projectToolCallTranscriptPresentation(
		call,
		workingDir,
		callArgumentsExecutable,
	)
	if err != nil {
		return llm.ToolCall{}, err
	}
	return normalizeToolCallWithMeta(call, projection.meta, shellInputField)
}

func normalizeToolCallWithMeta(
	call llm.ToolCall,
	meta *transcript.ToolCallMeta,
	shellInputField *string,
) (llm.ToolCall, error) {
	normalized := call
	if meta == nil {
		return normalized, nil
	}
	presentation, err := transcript.TryEncodeAcceptedToolCallMeta(*meta, shellInputField)
	if err != nil {
		return llm.ToolCall{}, fmt.Errorf(
			"encode accepted tool call presentation for tool call %q: %w",
			call.ID,
			err,
		)
	}
	normalized.Presentation = presentation
	return normalized, nil
}

type toolCallTranscriptProjection struct {
	meta                    *transcript.ToolCallMeta
	acceptedShellInputField *string
}

type callArgumentsSource uint8

const (
	callArgumentsExecutable callArgumentsSource = iota
	callArgumentsOriginal
)

func projectToolCallTranscriptPresentation(
	call llm.ToolCall,
	workingDir string,
	argumentsSource callArgumentsSource,
) (toolCallTranscriptProjection, error) {
	decoded := transcript.DecodeAcceptedToolCallMeta(call.Presentation)
	var meta *transcript.ToolCallMeta
	switch decoded.Kind {
	case transcript.ToolCallMetaDecodeCurrent, transcript.ToolCallMetaDecodeLegacyNormalized:
		if decoded.Meta == nil {
			return toolCallTranscriptProjection{}, fmt.Errorf(
				"tool call %q metadata decode outcome %d has no metadata",
				call.ID,
				decoded.Kind,
			)
		}
		meta = decoded.Meta
	case transcript.ToolCallMetaDecodeAbsent, transcript.ToolCallMetaDecodeInvalid:
		meta = buildToolCallMeta(call, workingDir)
	default:
		return toolCallTranscriptProjection{}, fmt.Errorf(
			"tool call %q metadata decode returned unknown outcome %d",
			call.ID,
			decoded.Kind,
		)
	}
	if meta != nil && meta.ToolName == string(toolspec.ToolWriteStdin) &&
		decoded.Kind != transcript.ToolCallMetaDecodeAbsent &&
		decoded.Kind != transcript.ToolCallMetaDecodeInvalid {
		var selectedField *string
		input := call.Input
		if argumentsSource == callArgumentsOriginal {
			selectedField = decoded.AcceptedShellInputField
			if call.Custom && call.CustomInput != nil {
				input = normalizeRuntimeToolInput(*call.CustomInput)
			}
		}
		meta.ShellInput = tools.WriteStdinInputFromCall(input, selectedField)
	}
	return toolCallTranscriptProjection{
		meta:                    meta,
		acceptedShellInputField: decoded.AcceptedShellInputField,
	}, nil
}

func buildToolCallMeta(call llm.ToolCall, workingDir string) *transcript.ToolCallMeta {
	input := call.Input
	if call.Custom && call.CustomInput != nil &&
		strings.TrimSpace(*call.CustomInput) != "" {
		input = normalizeRuntimeToolInput(*call.CustomInput)
	}
	built := tools.BuildCallTranscriptMeta(call.Name, tools.ToolCallContext{
		WorkingDir:       workingDir,
		DefaultShellPath: currentTranscriptDefaultShellPath(),
		GOOS:             goruntime.GOOS,
	}, input)
	return &built
}

func currentTranscriptDefaultShellPath() string {
	if shellPath := strings.TrimSpace(os.Getenv("SHELL")); shellPath != "" {
		return shellPath
	}
	return strings.TrimSpace(os.Getenv("COMSPEC"))
}
