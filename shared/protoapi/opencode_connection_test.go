package protoapi_test

import (
	"testing"

	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/textutil"

	"google.golang.org/protobuf/proto"
)

func TestOpenCodeConnectionWireRoundTrip(t *testing.T) {
	for _, mode := range []struct {
		protocol config.ConnectionProtocol
		wire     authpb.ConnectionProtocol
	}{
		{"opencode-go", authpb.ConnectionProtocol_CONNECTION_PROTOCOL_OPENCODE_GO},
		{"opencode-console", authpb.ConnectionProtocol_CONNECTION_PROTOCOL_OPENCODE_CONSOLE},
	} {
		t.Run(string(mode.protocol), func(t *testing.T) {
			wire := &authpb.ConnectionDefinition{
				Id: "team", Protocol: mode.wire, EnvironmentVariable: textutil.Value("TEST_OPENCODE_KEY"),
			}
			if err := protoapi.Validate(wire); err != nil {
				t.Fatalf("valid fixed-endpoint connection rejected by the wire contract: %v", err)
			}
			for _, invalid := range []*authpb.ConnectionDefinition{
				{Id: wire.Id, Protocol: wire.Protocol},
				{Id: wire.Id, Protocol: wire.Protocol, EnvironmentVariable: textutil.Value(" ")},
				{Id: wire.Id, Protocol: wire.Protocol, EnvironmentVariable: wire.EnvironmentVariable, Endpoint: textutil.Value("https://custom.example/v1")},
			} {
				if err := protoapi.Validate(invalid); err == nil {
					t.Errorf("wire validation accepted %v", invalid)
				}
			}
			id, received, err := protoapi.ConnectionFromProto(wire)
			if err != nil || id != "team" || received.Protocol != mode.protocol ||
				received.Endpoint != nil || received.EnvironmentVariable == nil || *received.EnvironmentVariable != wire.GetEnvironmentVariable() {
				t.Fatalf("decoded connection = %q, %+v, %v", id, received, err)
			}
			if encoded := protoapi.ConnectionToProto(id, received); !proto.Equal(wire, encoded) {
				t.Fatalf("encoded connection = %v, want %v", encoded, wire)
			}
		})
	}
}
