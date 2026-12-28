package runprompt

import (
	"context"
	"errors"
	"testing"
	"time"

	"core/internal/testharness/testsetup"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
	"core/shared/serverapi"
)

func TestSlowRunProgressReaderEndsOnlyObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	progress := newContinuationProgress()
	sink := testsetup.NewStartBarrier()
	defer sink.Unblock()
	event := &runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_AssistantMessage{
		AssistantMessage: &runpromptpb.AssistantMessage{Phase: runpromptpb.MessagePhase_MESSAGE_PHASE_COMMENTARY, Content: "update"},
	}}
	observation, finish := progress.observe(ctx, serverapi.RunPromptProgressFunc(func(*runpromptpb.ProgressEvent) {
		_ = sink.ArriveAndWait(ctx)
	}), nil)
	progress.PublishRunPromptProgress(event)
	select {
	case <-sink.Entered():
	case <-ctx.Done():
		t.Fatal("progress did not reach the blocked reader")
	}
	produced := make(chan struct{})
	go func() {
		defer close(produced)
		for range 1000 {
			progress.PublishRunPromptProgress(event)
		}
	}()
	select {
	case <-produced:
	case <-ctx.Done():
		t.Fatal("progress producer waited for the client")
	}
	if !errors.Is(context.Cause(observation), serverapi.ErrRunProgressOverflow) || context.Cause(ctx) != nil {
		t.Fatalf("observation cause = %v; run context cause = %v", context.Cause(observation), context.Cause(ctx))
	}
	sink.Unblock()
	if err := finish(); !errors.Is(err, serverapi.ErrRunProgressOverflow) {
		t.Fatalf("observation completion = %v", err)
	}
}
