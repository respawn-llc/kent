package llm

import (
	"slices"

	"core/shared/textutil"
)

// RequestDeclarations is an immutable snapshot of the prompt and schemas.
// It contains no history, session routing, or per-turn controls.
type RequestDeclarations struct {
	model, systemPrompt string
	tools               []Tool
	output              *StructuredOutput
}

// SnapshotDeclarations returns previous only for an exact match. The
// prepared schemas are immutable. Custom formats and output descriptors
// are owned by the caller and must be copied when taking the snapshot.
func (r Request) SnapshotDeclarations(previous *RequestDeclarations) *RequestDeclarations {
	return previous.snapshot(r.Model, r.SystemPrompt, r.Tools, r.StructuredOutput)
}

func (d *RequestDeclarations) snapshot(model, systemPrompt string, tools []Tool, output *StructuredOutput) *RequestDeclarations {
	if d != nil && d.model == model && d.systemPrompt == systemPrompt &&
		slices.EqualFunc(d.tools, tools, sameToolDeclaration) && sameStructuredOutput(d.output, output) {
		return d
	}
	return &RequestDeclarations{
		model: model, systemPrompt: systemPrompt,
		tools: cloneRequestTools(tools), output: textutil.Pointer(output),
	}
}

func sameToolDeclaration(a, b Tool) bool {
	return a.Name == b.Name && a.Description == b.Description && textutil.EqualOptional(a.Custom, b.Custom) &&
		a.Schema.SameDocument(b.Schema)
}

func sameStructuredOutput(a, b *StructuredOutput) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name && a.Description == b.Description && a.Schema.SameDocument(b.Schema)
}
