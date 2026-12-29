package runprompt

import (
	"context"
	"errors"
	"strings"
	"sync"

	"core/server/agentruntime"
	"core/server/llm"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/serverapi"

	"google.golang.org/protobuf/types/known/emptypb"
)

type runPromptProgressDelivery struct {
	mu     sync.RWMutex
	sink   serverapi.RunPromptProgressSink
	closed bool
}

func newRunPromptProgressDelivery(sink serverapi.RunPromptProgressSink) *runPromptProgressDelivery {
	return &runPromptProgressDelivery{sink: sink}
}

func (d *runPromptProgressDelivery) PublishRunPromptProgress(ctx context.Context, progress *runpromptpb.ProgressEvent) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.closed && d.sink != nil {
		d.sink.PublishRunPromptProgress(ctx, progress)
	}
}

func (d *runPromptProgressDelivery) Close() {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
}

// Runtime event producers can hold admission or output locks. They only
// enqueue; the observer serializes delivery to the client.
type continuationProgress struct {
	mu       sync.Mutex
	events   chan *runpromptpb.ProgressEvent
	closed   bool
	overflow bool
	cancel   context.CancelCauseFunc
	capture  *runtime.QueuedInputCapture
}

func newContinuationProgress(capture *runtime.QueuedInputCapture) *continuationProgress {
	return &continuationProgress{events: make(chan *runpromptpb.ProgressEvent, 64), capture: capture}
}

func (p *continuationProgress) PublishRunPromptProgress(_ context.Context, progress *runpromptpb.ProgressEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.overflow || p.capture != nil && p.capture.Settled() {
		return
	}
	select {
	case p.events <- progress:
	default:
		p.overflow = true
		if p.cancel != nil {
			p.cancel(serverapi.ErrRunProgressOverflow)
		}
	}
}

func (p *continuationProgress) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		p.cancel = nil
		close(p.events)
	}
}

func (p *continuationProgress) discard() {
	p.close()
	for range p.events {
	}
}

func (p *continuationProgress) deliver(ctx context.Context, cancel context.CancelCauseFunc, sink serverapi.RunPromptProgressSink, first *runpromptpb.ProgressEvent) func() error {
	p.mu.Lock()
	p.cancel = cancel
	if p.overflow {
		cancel(serverapi.ErrRunProgressOverflow)
	}
	p.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if first != nil && ctx.Err() == nil {
			sink.PublishRunPromptProgress(ctx, first)
		}
		for event := range p.events {
			if ctx.Err() == nil {
				sink.PublishRunPromptProgress(ctx, event)
			}
		}
	}()
	return func() error {
		p.close()
		<-done
		if errors.Is(context.Cause(ctx), serverapi.ErrRunProgressOverflow) {
			return serverapi.ErrRunProgressOverflow
		}
		return nil
	}
}

func PublishRunPromptProgress(ctx context.Context, progress serverapi.RunPromptProgressSink, evt runtime.Event) {
	if progress == nil {
		return
	}
	state, ok := RunPromptProgressFromRuntimeEvent(evt)
	if !ok {
		return
	}
	progress.PublishRunPromptProgress(ctx, state)
}

func RunPromptProgressFromRuntimeEvent(evt runtime.Event) (*runpromptpb.ProgressEvent, bool) {
	switch evt.Kind {
	case runtime.EventAssistantMessage:
		content := evt.Message.Content
		if evt.Message.Role != llm.RoleAssistant ||
			content == nil ||
			evt.Message.Phase == nil ||
			strings.TrimSpace(*content) == "" {
			return nil, false
		}
		var phase runpromptpb.MessagePhase
		switch *evt.Message.Phase {
		case llm.MessagePhaseCommentary:
			phase = runpromptpb.MessagePhase_MESSAGE_PHASE_COMMENTARY
		case llm.MessagePhaseFinal:
			phase = runpromptpb.MessagePhase_MESSAGE_PHASE_FINAL
		default:
			return nil, false
		}
		return &runpromptpb.ProgressEvent{
			Payload: &runpromptpb.ProgressEvent_AssistantMessage{AssistantMessage: &runpromptpb.AssistantMessage{
				Phase:   phase,
				Content: *content,
			}},
		}, true
	case runtime.EventCompactionStarted:
		return &runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_CompactionStarted{CompactionStarted: &emptypb.Empty{}}}, true
	case runtime.EventCompactionFailed:
		var detail string
		if evt.Compaction != nil {
			detail = evt.Compaction.Error
		}
		return &runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_CompactionFailed{CompactionFailed: runPromptFailure(detail)}}, true
	case runtime.EventInFlightClearFailed:
		return &runpromptpb.ProgressEvent{
			Payload: &runpromptpb.ProgressEvent_RunCleanupFailed{RunCleanupFailed: runPromptFailure(evt.Error)},
		}, true
	default:
		return nil, false
	}
}

func runPromptFailure(raw string) *runpromptpb.ProgressFailure {
	detail := strings.TrimSpace(raw)
	if detail == "" {
		return &runpromptpb.ProgressFailure{}
	}
	return &runpromptpb.ProgressFailure{Error: &detail}
}
