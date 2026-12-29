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
	progress := newContinuationProgress(nil)
	sink := testsetup.NewStartBarrier()
	defer sink.Unblock()
	event := &runpromptpb.ProgressEvent{Payload: &runpromptpb.ProgressEvent_AssistantMessage{
		AssistantMessage: &runpromptpb.AssistantMessage{Phase: runpromptpb.MessagePhase_MESSAGE_PHASE_COMMENTARY, Content: "update"},
	}}
	observation, cancelObservation := context.WithCancelCause(ctx)
	defer cancelObservation(nil)
	finish := progress.deliver(observation, cancelObservation, serverapi.RunPromptProgressFunc(func(writeCtx context.Context, _ *runpromptpb.ProgressEvent) {
		_ = sink.ArriveAndWait(writeCtx)
	}), nil)
	progress.PublishRunPromptProgress(context.Background(), event)
	select {
	case <-sink.Entered():
	case <-ctx.Done():
		t.Fatal("progress did not reach the blocked reader")
	}
	produced := make(chan struct{})
	go func() {
		defer close(produced)
		for range 1000 {
			progress.PublishRunPromptProgress(context.Background(), event)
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
	finished := testsetup.Start(func() (struct{}, error) {
		return struct{}{}, finish()
	})
	select {
	case result := <-finished:
		if !errors.Is(result.Err, serverapi.ErrRunProgressOverflow) {
			t.Fatalf("observation completion = %v", result.Err)
		}
	case <-ctx.Done():
		t.Fatal("overflow did not end the blocked progress write")
	}
}
