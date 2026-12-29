package client

import (
	"context"
	"errors"
	"testing"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/requestfixture"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	"core/shared/runtimeids"
	"core/shared/serverapi"

	"golang.org/x/net/websocket"
)

func TestRemoteLiveWatchPreservesStreamFailureAndSessionTarget(t *testing.T) {
	const sessionID = "018fdd67-89ab-4cde-8123-456789abcdef"
	target := serverapi.CanonicalSessionTarget{ID: runtimeids.SessionIDFromProto(sessionID)}
	method := bootstrapMethod(promptpb.File_kent_api_prompt_prompt_proto, "LiveWatchService", "Watch")
	server := newRemoteTestServer(t, func(ws *websocket.Conn) {
		acceptRemoteHandshake(t, ws)
		correlation := receiveRemoteDescriptorCallIfOpen(t, ws, method, &promptpb.LiveWatchRequest{})
		if correlation == nil {
			return
		}
		sendRemoteDescriptorResult(t, ws, method, correlation, &promptpb.LiveWatchResult{
			Outcome: &promptpb.LiveWatchResult_Error{Error: &promptpb.LiveWatchError{
				Code: "stream_failed",
				Detail: &promptpb.LiveWatchError_StreamFailed{StreamFailed: &sharedpb.InternalFailureDetails{
					SessionTarget: protoapi.SessionTargetErrorContext(serverapi.WithSessionTarget(target, serverapi.ErrStreamFailed)),
				}},
			}},
		})
	})

	ctx := context.Background()
	remote, err := DialRemote(ctx, WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	_, err = remote.LiveWatch(ctx, &promptpb.LiveWatchRequest{SessionId: requestfixture.Selector(t, sessionID)})
	var failure *serverapi.SessionTargetError
	if !errors.Is(err, serverapi.ErrStreamFailed) || !errors.As(err, &failure) || failure.Target != target {
		t.Fatalf("LiveWatch error = %v, want stream failure with target %v", err, target)
	}
}
