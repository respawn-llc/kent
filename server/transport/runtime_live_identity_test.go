package transport

import (
	"errors"
	"testing"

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
	remote, err := client.DialRemoteURL(t.Context(), "ws"+server.URL[len("http"):])
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	for _, selector := range []runtimeids.SessionSelector{identity.ID, *identity.ShortID} {
		target := protoapi.SessionSelectorToProto(selector)
		caller := identity.ID.String()
		_, selfErr := remote.LiveWait(t.Context(), &runtimepb.LiveWaitRequest{SessionId: target, CallerSessionId: &caller})
		var self *serverapi.SessionSelfTargetError
		var selfTarget *serverapi.SessionTargetError
		if !errors.As(selfErr, &self) || !errors.As(selfErr, &selfTarget) || selfTarget.Projection() == nil || selfTarget.Projection().String() != identity.String() {
			t.Fatalf("self failure lost target or reason: %v", selfErr)
		}
		for _, operation := range []func() error{
			func() error {
				_, err := remote.LiveWait(t.Context(), &runtimepb.LiveWaitRequest{SessionId: target})
				return err
			},
			func() error {
				_, err := remote.LiveSteer(t.Context(), &runtimepb.LiveSteerRequest{
					QueueItemId: runtimeids.NewQueueItemID().String(),
					SessionId:   target,
					Text:        "continue",
				})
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
}

func TestLiveWatchPromptsExcludedErrorEncodesSessionIdentity(t *testing.T) {
	sessionID := runtimeids.NewSessionID()
	shortID, err := runtimeids.NewSessionShortID(42)
	if err != nil {
		t.Fatal(err)
	}
	cause := serverapi.WithSessionTarget(
		serverapi.ProjectedSessionTarget{Identity: runtimeids.SessionIdentity{ID: sessionID, ShortID: &shortID}},
		serverapi.ErrRuntimeWatchPromptsExcluded,
	)
	bindings := make(map[string]gatewayBinaryBinding)
	if err := registerRuntimeLiveGatewayBinaryBindings(bindings); err != nil {
		t.Fatalf("register Runtime live bindings: %v", err)
	}
	method := promptpb.File_kent_api_prompt_prompt_proto.Services().ByName("LiveWatchService").Methods().ByName("Watch")
	operation, err := protoapi.OperationFromDescriptor(method)
	if err != nil {
		t.Fatalf("Watch operation: %v", err)
	}
	binding, ok := bindings[operation.Name]
	if !ok || binding.failure == nil {
		t.Fatalf("LiveWatch binding %q is missing", operation.Name)
	}
	wire := binding.failure(nil, nil, &promptpb.LiveWatchRequest{}, cause)
	encoded, err := protoapi.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal LiveWatch failure: %v", err)
	}
	result := &promptpb.LiveWatchResult{}
	if err := protoapi.Unmarshal(encoded, result); err != nil {
		t.Fatalf("decode LiveWatch failure: %v", err)
	}
	if result.GetError() == nil || result.GetError().GetCode() != "prompts_excluded" {
		t.Fatalf("LiveWatch failure result = %v, want prompts_excluded", result)
	}
	identity := result.GetError().GetPromptsExcluded()
	if identity == nil || identity.SessionId != sessionID.String() ||
		identity.ShortId == nil || *identity.ShortId != shortID.Int64() {
		t.Fatalf("prompts_excluded identity = %v, want %s/%d", identity, sessionID, shortID.Int64())
	}
}
