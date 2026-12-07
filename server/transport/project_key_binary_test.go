package transport

import (
	"testing"

	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestProjectKeyBinaryDistinguishesInvalidMissingAndResolved(t *testing.T) {
	app, server := newGatewayTestServer(t)
	t.Cleanup(func() { _ = app.Close() })
	t.Cleanup(server.Close)
	conn := dialGateway(t, server)
	t.Cleanup(func() { _ = conn.Close() })
	handshakeGateway(t, conn)
	methods := projectpb.File_kent_api_project_project_proto.Services().ByName("ProjectCatalogService").Methods()
	method := methods.ByName("ResolveKey")

	badRequest := &projectpb.ResolveKeyRequest{ProjectKey: "lower"}
	if err := protoapi.Validate(badRequest); err == nil {
		t.Fatal("generated request contract accepted an invalid Project key")
	}
	wire, err := protoapi.Marshal(badRequest)
	if err != nil {
		t.Fatal(err)
	}
	envelope := callGatewayDescriptorPayload(t, conn, "invalid-project-key", method, wire)
	var invalid projectpb.ResolveKeyResult
	if err := protoapi.Decode(envelope.GetResult().GetPayload(), &invalid); err != nil || invalid.GetError().GetInvalidProjectKey() == nil {
		t.Fatalf("invalid Project key returned %v, decode error %v", envelope, err)
	}

	binding, err := app.MetadataStore().CreateProjectForWorkspaceWithKey(t.Context(), t.TempDir(), "Named Project", "NAMED")
	if err != nil {
		t.Fatal(err)
	}
	var listed projectpb.ProjectListResult
	callGatewayDescriptor(t, conn, "list-project-keys", methods.ByName("List"), &emptypb.Empty{}, &listed)
	var key string
	for _, summary := range listed.GetSuccess().GetProjects() {
		if summary.GetProjectId() == binding.ProjectID {
			key = summary.GetProjectKey()
		}
	}
	if key != binding.ProjectKey {
		t.Fatalf("Project list did not expose %q: %v", binding.ProjectKey, &listed)
	}

	const missingKey = "ABSENT"
	var missing projectpb.ResolveKeyResult
	callGatewayDescriptor(t, conn, "missing-project-key", method, &projectpb.ResolveKeyRequest{ProjectKey: missingKey}, &missing)
	if got := missing.GetError().GetProjectKeyNotFound().GetProjectKey(); got != missingKey {
		t.Fatalf("missing Project key %q returned %v", missingKey, &missing)
	}

	var resolved projectpb.ResolveKeyResult
	callGatewayDescriptor(t, conn, "matching-project-key", method, &projectpb.ResolveKeyRequest{ProjectKey: key}, &resolved)
	if got := resolved.GetSuccess().GetProjectId(); got != binding.ProjectID {
		t.Fatalf("matching Project key resolved to %q, want %q", got, binding.ProjectID)
	}
}

func TestScopedProjectPathReportsMissingProject(t *testing.T) {
	app, server := newGatewayTestServer(t)
	t.Cleanup(func() { _ = app.Close() })
	t.Cleanup(server.Close)
	conn := dialGateway(t, server)
	t.Cleanup(func() { _ = conn.Close() })
	handshakeGateway(t, conn)
	method := projectpb.File_kent_api_project_project_proto.Services().ByName("ProjectCatalogService").Methods().ByName("ResolvePath")
	missingID := uuid.NewString()
	var result projectpb.ResolvePathResult
	callGatewayDescriptor(t, conn, "missing-scoped-project", method, &projectpb.ResolvePathRequest{
		Path: t.TempDir(), ProjectSelection: &projectpb.ResolvePathRequest_ProjectId{ProjectId: missingID},
	}, &result)
	if got := result.GetError().GetProjectNotFound().GetProjectId(); got != missingID {
		t.Fatalf("missing Project %q returned %v", missingID, &result)
	}
}
