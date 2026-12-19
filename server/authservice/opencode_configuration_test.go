package authservice

import (
	"os"
	"path/filepath"
	"testing"

	"core/server/authmanager"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/textutil"
)

func TestOpenCodeAddSelectAndEditReferencesWithoutReadingCredentials(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resolver := NewConnectionResolver(root, nil, func(string) (string, bool) {
		t.Error("connection configuration inspected a credential")
		return "", false
	}, config.Loaders{})
	service := NewBootstrapService(t.Context(), resolver, auth.OpenAIOAuthOptions{})

	for _, mode := range []struct {
		id       string
		protocol authpb.ConnectionProtocol
	}{
		{"team-go", authpb.ConnectionProtocol_CONNECTION_PROTOCOL_OPENCODE_GO},
		{"team-console", authpb.ConnectionProtocol_CONNECTION_PROTOCOL_OPENCODE_CONSOLE},
	} {
		t.Run(mode.id, func(t *testing.T) {
			apply := func(req *authpb.ConfigureConnectionRequest) {
				t.Helper()
				if err := protoapi.Validate(req); err != nil {
					t.Fatalf("configuration request rejected by the wire contract: %v", err)
				}
				if _, err := service.ConfigureConnection(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			}
			apply(&authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_Add{Add: &authpb.ConnectionDefinition{
				Id: mode.id, Protocol: mode.protocol, EnvironmentVariable: textutil.Value("PREVIOUS_KEY"),
			}}})
			apply(&authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_DefaultConnectionId{DefaultConnectionId: mode.id}})
			apply(&authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_Reference{Reference: &authpb.ConnectionReferenceEdit{
				ConnectionId: mode.id, EnvironmentVariable: "EDITED_KEY",
			}}})
			catalog, err := service.GetConnections(t.Context(), &authpb.GetConnectionsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if ids := catalog.GetDefaultSelection().GetIds(); len(ids) != 1 || ids[0] != mode.id {
				t.Errorf("default connection = %v, want %s", ids, mode.id)
			}
			for _, conn := range catalog.GetConnections() {
				if conn.GetId() != mode.id {
					continue
				}
				if conn.GetProtocol() != mode.protocol || conn.GetEnvironmentVariable() != "EDITED_KEY" || conn.Endpoint != nil {
					t.Errorf("read-after-edit connection = %v", conn)
				}
				return
			}
			t.Errorf("catalog missing saved connection %s", mode.id)
		})
	}
}
