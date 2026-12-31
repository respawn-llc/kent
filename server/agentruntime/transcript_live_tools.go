package runtime

import (
	"container/list"
	"fmt"
	"strings"
	"sync"

	"core/server/llm"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

type TranscriptLiveToolStart struct {
	OutputIndex  *int64
	StepID       string
	ToolCallID   runtimeids.ToolCallID
	ToolName     string
	Presentation *transcript.ToolCallMeta
}

type transcriptLiveToolLedger struct {
	mu    sync.Mutex
	order list.List
	nodes map[runtimeids.ToolCallID]*list.Element
}

type liveToolStartChange uint8

const (
	liveToolStartUnchanged liveToolStartChange = iota
	liveToolStartCreated
	liveToolStartUpdated
)

func (l *transcriptLiveToolLedger) RecordStart(start TranscriptLiveToolStart) liveToolStartChange {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.nodes == nil {
		l.nodes = make(map[runtimeids.ToolCallID]*list.Element)
	}
	if node := l.nodes[start.ToolCallID]; node != nil {
		if !webSearchTargetChanged(node.Value.(TranscriptLiveToolStart), start) {
			return liveToolStartUnchanged
		}
		node.Value = cloneTranscriptLiveToolStart(start)
		return liveToolStartUpdated
	}
	l.nodes[start.ToolCallID] = l.order.PushBack(cloneTranscriptLiveToolStart(start))
	return liveToolStartCreated
}

func webSearchTargetChanged(previous, next TranscriptLiveToolStart) bool {
	// Providers can supply the target after announcing the call.
	return previous.StepID == next.StepID &&
		previous.Presentation != nil && previous.Presentation.Presentation == transcript.ToolPresentationWebSearch &&
		next.Presentation != nil && next.Presentation.Presentation == transcript.ToolPresentationWebSearch &&
		next.Presentation.Command != "" && previous.Presentation.Command != next.Presentation.Command
}

func (l *transcriptLiveToolLedger) Complete(callID runtimeids.ToolCallID) {
	l.mu.Lock()
	if node := l.nodes[callID]; node != nil {
		l.order.Remove(node)
		delete(l.nodes, callID)
	}
	l.mu.Unlock()
}

func (l *transcriptLiveToolLedger) Snapshot() []TranscriptLiveToolStart {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.order.Len() == 0 {
		return nil
	}
	out := make([]TranscriptLiveToolStart, 0, l.order.Len())
	for node := l.order.Front(); node != nil; node = node.Next() {
		out = append(out, cloneTranscriptLiveToolStart(node.Value.(TranscriptLiveToolStart)))
	}
	return out
}

func (l *transcriptLiveToolLedger) Lookup(callID runtimeids.ToolCallID) (TranscriptLiveToolStart, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	node := l.nodes[callID]
	if node == nil {
		return TranscriptLiveToolStart{}, false
	}
	return cloneTranscriptLiveToolStart(node.Value.(TranscriptLiveToolStart)), true
}

func transcriptLiveToolStartFromCall(stepID string, call llm.ToolCall) (TranscriptLiveToolStart, error) {
	if err := call.ID.Validate(); err != nil {
		return TranscriptLiveToolStart{}, fmt.Errorf("%w: %w", ErrMissingProviderToolCallID, err)
	}
	projection, err := projectToolCallTranscriptPresentation(call, "", callArgumentsExecutable)
	if err != nil {
		return TranscriptLiveToolStart{}, fmt.Errorf("project live tool start: %w", err)
	}
	return TranscriptLiveToolStart{
		OutputIndex:  textutil.Pointer(call.OutputIndex),
		StepID:       strings.TrimSpace(stepID),
		ToolCallID:   call.ID,
		ToolName:     strings.TrimSpace(call.Name),
		Presentation: projection.meta,
	}, nil
}

func cloneTranscriptLiveToolStart(start TranscriptLiveToolStart) TranscriptLiveToolStart {
	return TranscriptLiveToolStart{
		OutputIndex:  textutil.Pointer(start.OutputIndex),
		StepID:       start.StepID,
		ToolCallID:   start.ToolCallID,
		ToolName:     start.ToolName,
		Presentation: cloneTranscriptToolCallMeta(start.Presentation),
	}
}

func cloneThinkingStatusState(state *TranscriptThinkingStatusState) *TranscriptThinkingStatusState {
	if state == nil {
		return nil
	}
	return &TranscriptThinkingStatusState{
		StepID: state.StepID,
		Text:   state.Text,
	}
}

func cloneTranscriptReasoningTraceState(state *TranscriptReasoningTraceState) TranscriptReasoningTraceState {
	if state == nil {
		return TranscriptReasoningTraceState{}
	}
	out := TranscriptReasoningTraceState{
		StepID:    state.StepID,
		Source:    *llm.CloneReasoningSourceCoordinate(&state.Source),
		Text:      state.Text,
		startedAt: state.startedAt,
	}
	out.Identity.Provider = llm.CloneReasoningItemIdentity(state.Identity.Provider)
	out.ProviderMetadata = llm.CloneReasoningItemIdentity(state.ProviderMetadata)
	if state.Identity.Kent != nil {
		id := *state.Identity.Kent
		out.Identity.Kent = &id
	}
	return out
}

func cloneTranscriptReasoningTraceIdentity(identity *TranscriptReasoningTraceIdentity) *TranscriptReasoningTraceIdentity {
	if identity == nil {
		return nil
	}
	out := &TranscriptReasoningTraceIdentity{
		Provider: llm.CloneReasoningItemIdentity(identity.Provider),
	}
	if identity.Kent != nil {
		id := *identity.Kent
		out.Kent = &id
	}
	return out
}

func cloneTranscriptToolCallMeta(meta *transcript.ToolCallMeta) *transcript.ToolCallMeta {
	if meta == nil {
		return nil
	}
	normalized := transcript.NormalizeToolCallMeta(*meta)
	return clonePersistedToolCallMeta(&normalized)
}
