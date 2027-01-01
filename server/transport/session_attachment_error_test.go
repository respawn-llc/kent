package transport

import (
	"errors"
	"net/http/httptest"
	"testing"

	"core/internal/testharness/httpclient"
	"core/shared/client"
	"core/shared/protocol"
	"core/shared/sessioncontract"
)

func TestSessionAttachmentReportsMissingSessionThroughRPC(t *testing.T) {
	fixture := newRoutePolicyFixture(t)
	gateway, err := NewGateway(fixture.appCore, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gateway.Handler())
	defer server.Close()
	remote, err := client.DialRemoteForSession(t.Context(), client.WebSocketTarget(httpclient.WebSocketURL(t, server.URL+protocol.RPCPath)), "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")
	if remote != nil {
		_ = remote.Close()
	}
	if !errors.Is(err, sessioncontract.ErrSessionNotFound) {
		t.Fatalf("missing session attachment returned %v", err)
	}
}

func TestSessionAttachmentKeepsInternalFailuresDistinctFromMissingSession(t *testing.T) {
	fixture := newRoutePolicyFixture(t)
	gateway, err := NewGateway(fixture.appCore, gatewayTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gateway.Handler())
	defer server.Close()
	if err := fixture.appCore.MetadataStore().Close(); err != nil {
		t.Fatal(err)
	}
	remote, err := client.DialRemoteForSession(t.Context(), client.WebSocketTarget(httpclient.WebSocketURL(t, server.URL+protocol.RPCPath)), fixture.ownSessionID)
	if remote != nil {
		_ = remote.Close()
	}
	if err == nil || errors.Is(err, sessioncontract.ErrSessionNotFound) {
		t.Fatalf("database failure mislabeled as missing Session: %v", err)
	}
}
