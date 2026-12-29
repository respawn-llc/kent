package runtimecontrol

import (
	"testing"
	"time"

	"core/server/agentruntime"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
)

func TestChatAdmissionReturnsDispositionWithoutWaitingForModel(t *testing.T) {
	for _, lane := range []runtimeinput.PendingWorkLane{runtimeinput.PendingWorkLaneSteer, runtimeinput.PendingWorkLaneQueue} {
		t.Run(string(lane), func(t *testing.T) {
			client := newCancelObservingRuntimeControlClient()
			defer close(client.release)
			store, _, service := newRuntimeControlTestService(t, client, nil, runtime.Config{})
			prepared, err := service.PrepareUserTurn(t.Context(), store.Meta().SessionID, runtimeinput.Text("start"))
			if err != nil {
				t.Fatal(err)
			}
			prepared.QueueItemID = runtimeids.NewQueueItemID().String()
			result, err := service.AdmitChatUserTurn(t.Context(), store.Meta().SessionID, lane, prepared)
			if err != nil {
				t.Fatal(err)
			}
			if !result.Accepted || result.Disposition != runtimeinput.InputAdmissionStartedTurn || result.QueueItemID.String() != prepared.QueueItemID {
				t.Fatalf("idle admission = %+v", result)
			}
			select {
			case <-client.started:
			case <-time.After(10 * time.Second):
				t.Fatal("accepted turn did not start")
			}
			for _, input := range []struct {
				lane runtimeinput.PendingWorkLane
				want runtimeinput.InputAdmissionDisposition
			}{
				{runtimeinput.PendingWorkLaneSteer, runtimeinput.InputAdmissionPendingSteer},
				{runtimeinput.PendingWorkLaneQueue, runtimeinput.InputAdmissionPendingQueue},
			} {
				prepared.QueueItemID = runtimeids.NewQueueItemID().String()
				result, err := service.AdmitChatUserTurn(t.Context(), store.Meta().SessionID, input.lane, prepared)
				if err != nil {
					t.Fatal(err)
				}
				if !result.Accepted || result.Disposition != input.want || result.QueueItemID.String() != prepared.QueueItemID {
					t.Fatalf("busy admission = %+v, want %v", result, input.want)
				}
			}
		})
	}
}
