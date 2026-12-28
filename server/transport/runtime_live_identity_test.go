package transport

import (
	"errors"
	"testing"

	"core/internal/testharness/httpclient"
	"core/shared/client"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	"core/shared/runtimeids"
	"core/shared/serverapi"
)

func TestLiveControlErrorsRetainNumericTargetIdentityOverGateway(t *testing.T) {
	app, server := newGatewayTestServer(t)
	defer app.Close()
	defer server.Close()
	sess := createGatewayAuthoritativeSession(t, app)
	identity := sess.Identity()
	activateGatewayController(t, app, identity.ID.String())
	remote, err := client.DialRemote(t.Context(), client.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	for _, selector := range []runtimeids.SessionSelector{identity.ID, *identity.ShortID} {
		target := protoapi.SessionSelectorToProto(selector)
		caller := identity.ID.String()
		for _, selfOperation := range []func() error{
			func() error {
				_, err := remote.LiveWait(t.Context(), &runtimepb.LiveWaitRequest{SessionId: target, CallerSessionId: &caller})
				return err
			},
			func() error {
				_, err := remote.LiveSteer(t.Context(), &runtimepb.LiveSteerRequest{
					QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: target, CallerSessionId: &caller, Text: "continue",
				})
				return err
			},
		} {
			selfErr := selfOperation()
			var self *serverapi.SessionSelfTargetError
			var selfTarget *serverapi.SessionTargetError
			if !errors.As(selfErr, &self) || !errors.As(selfErr, &selfTarget) || selfTarget.Projection() == nil || selfTarget.Projection().String() != identity.String() {
				t.Fatalf("self failure lost target or reason: %v", selfErr)
			}
		}
		for _, operation := range []func() error{
			func() error {
				_, err := remote.LiveWait(t.Context(), &runtimepb.LiveWaitRequest{SessionId: target})
				return err
			},
			func() error {
				_, err := remote.LiveWatch(t.Context(), &promptpb.LiveWatchRequest{SessionId: target})
				return err
			},
		} {
			var failure *serverapi.SessionTargetError
			err := operation()
			if !errors.Is(err, serverapi.ErrRuntimeNoActiveRun) || !errors.As(err, &failure) ||
				failure.Projection() == nil || failure.Projection().ID != identity.ID || failure.Projection().ShortID == nil || *failure.Projection().ShortID != *identity.ShortID {
				t.Fatalf("live target %s failure = %v, identity = %v", selector, err, failure)
			}
		}
	}
	_, err = remote.LiveSteer(t.Context(), &runtimepb.LiveSteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: protoapi.SessionSelectorToProto(runtimeids.NewSessionID()), Text: "continue",
	})
	if !errors.Is(err, serverapi.ErrRuntimeUnavailable) {
		t.Fatalf("steer to an unknown Session = %v, want unavailable", err)
	}
}
