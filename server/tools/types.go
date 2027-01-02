package tools

import (
	"context"
	"core/shared/jsoncontract"
	"core/shared/runtimeids"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
)

type Call struct {
	ID               runtimeids.ToolCallID
	Name             toolspec.ID
	Input            json.RawMessage
	StepID           string
	AskQuestionBatch QuestionBatch
}

type AskQuestionOrigin string

const (
	AskQuestionOriginModelTool AskQuestionOrigin = "model_tool"
)

type QuestionBatch interface {
	ToolCallIDs() []string
	Position(runtimeids.ToolCallID) (int, bool)
	Len() int
	Equal(QuestionBatch) bool
	roster() *questionBatch
}

type questionBatch struct {
	ids       []string
	positions map[runtimeids.ToolCallID]int
}

func NewQuestionBatch(ids []string) (QuestionBatch, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("prepared Question batch is empty")
	}
	positions := make(map[runtimeids.ToolCallID]int, len(ids))
	for i, raw := range ids {
		id := runtimeids.ToolCallID(raw)
		if err := id.Validate(); err != nil {
			return nil, err
		}
		if _, exists := positions[id]; exists {
			return nil, fmt.Errorf("prepared Question batch repeats tool call %q", id)
		}
		positions[id] = i
	}
	return &questionBatch{ids: slices.Clone(ids), positions: positions}, nil
}

func (b *questionBatch) ToolCallIDs() []string {
	return slices.Clone(b.ids)
}

func (b *questionBatch) Position(id runtimeids.ToolCallID) (int, bool) {
	index, ok := b.positions[id]
	return index, ok
}

func (b *questionBatch) Len() int { return len(b.ids) }

func (b *questionBatch) roster() *questionBatch { return b }

func (b *questionBatch) Equal(other QuestionBatch) bool {
	return other != nil && (b == other.roster() || slices.Equal(b.ids, other.roster().ids))
}

type Result struct {
	WebP                *PreparedWebP               `json:"-"`
	ViewedImageKind     *transcript.ViewedImageKind `json:"-"`
	CallID              runtimeids.ToolCallID       `json:"call_id"`
	Name                toolspec.ID                 `json:"name"`
	Output              json.RawMessage             `json:"output"`
	IsError             bool                        `json:"is_error"`
	ProviderItemOnly    bool                        `json:"-"`
	Terminal            bool                        `json:"terminal,omitempty"`
	Summary             *string                     `json:"summary,omitempty"`
	CondensedText       *string                     `json:"condensed_text,omitempty"`
	ModelWarnings       []ModelWarning              `json:"-"`
	Presentation        *transcript.ToolCallMeta    `json:"presentation,omitempty"`
	QuestionAnswer      *AskQuestionAnswer          `json:"question_answer,omitempty"`
	AnsweredBySessionID *runtimeids.SessionID       `json:"-"`
	// PresentationDelta is transient handler output. Runtime consumes it before
	// persistence and materializes Presentation from authoritative call input.
	PresentationDelta *transcript.ToolResultPresentationDelta `json:"-"`

	// CompletedBackgroundSessionID is transient completion provenance consumed
	// by runtime orchestration before the result is persisted.
	CompletedBackgroundSessionID *int `json:"-"`
}

type PreparedWebP struct {
	Bytes          []byte
	OriginalPath   string
	OriginalDigest string
	Raw            bool
	Detail         string
}

type Definition struct {
	ID          toolspec.ID
	Description string
	Schema      jsoncontract.Function
	contract    Contract
}

type Handler interface {
	Call(ctx context.Context, c Call) (Result, error)
}

type HandlerRegistration struct {
	ID      toolspec.ID
	Handler Handler
}

type Registry struct {
	mu        sync.RWMutex
	contracts *StaticToolContracts
	byName    map[toolspec.ID]Handler
	order     []toolspec.ID
}

func NewRegistry() *Registry {
	return &Registry{byName: map[toolspec.ID]Handler{}}
}

func NewStaticToolRegistry(
	contracts StaticToolContracts,
	handlers ...HandlerRegistration,
) (*Registry, error) {
	r := &Registry{contracts: &contracts}
	if err := r.replaceLocked(handlers); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Registry) Get(name toolspec.ID) (Handler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.byName[name]
	return h, ok
}

func (r *Registry) Definitions() []Definition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Definition, 0, len(r.byName))
	for _, id := range r.order {
		def, ok := r.contracts.definition(id)
		if !ok {
			continue
		}
		out = append(out, def)
	}
	return out
}

func (r *Registry) PrepareInput(id toolspec.ID, raw json.RawMessage) (json.RawMessage, error) {
	prepared, err := r.PrepareInputOutcome(id, raw)
	if err != nil {
		return nil, err
	}
	if prepared.ValidationError != nil {
		return nil, fmt.Errorf("prepare %q input: %w", id, prepared.ValidationError)
	}
	return json.RawMessage(prepared.Canonical), nil
}

func (r *Registry) PrepareInputOutcome(id toolspec.ID, raw json.RawMessage) (PreparedInput, error) {
	if r == nil {
		return PreparedInput{}, fmt.Errorf("tool registry is required")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.byName[id]; !ok {
		return PreparedInput{}, fmt.Errorf("tool %q is not registered", id)
	}
	if r.contracts == nil {
		return PreparedInput{}, fmt.Errorf("tool registry has no static contracts")
	}
	prepared, err := r.contracts.prepareInputOutcome(id, raw)
	if err != nil {
		return PreparedInput{}, fmt.Errorf("prepare %q input: %w", id, err)
	}
	return prepared, nil
}

func (r *Registry) ReplaceHandlers(handlers ...HandlerRegistration) error {
	if r == nil {
		return fmt.Errorf("tool registry is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.replaceLocked(handlers)
}

func (r *Registry) replaceLocked(handlers []HandlerRegistration) error {
	if len(handlers) > 0 && r.contracts == nil {
		return fmt.Errorf("empty tool registry cannot install ordinary handlers")
	}
	m := make(map[toolspec.ID]Handler, len(handlers))
	order := make([]toolspec.ID, 0, len(handlers))
	for _, h := range handlers {
		id := h.ID
		if _, ok := definitions[id]; !ok {
			return fmt.Errorf("tool %q is missing centralized definition", id)
		}
		if _, ok := r.contracts.contract(id); !ok {
			return fmt.Errorf("tool %q is missing prepared static contract", id)
		}
		if h.Handler == nil {
			return fmt.Errorf("tool %q handler is required", id)
		}
		if _, exists := m[id]; exists {
			return fmt.Errorf("duplicate tool handler registration for %q", id)
		}
		m[id] = h.Handler
		order = append(order, id)
	}
	toolspec.ValidateModelToolAliases(order)
	r.byName = m
	r.order = order
	return nil
}
