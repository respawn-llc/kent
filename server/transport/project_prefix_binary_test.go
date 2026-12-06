package transport

import (
	"testing"

	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"

	"github.com/google/uuid"
)

func TestProjectPrefixBinaryDistinguishesInvalidMissingAndResolved(t *testing.T) {
	app, server := newGatewayTestServer(t)
	t.Cleanup(func() { _ = app.Close() })
	t.Cleanup(server.Close)
	conn := dialGateway(t, server)
	t.Cleanup(func() { _ = conn.Close() })
	handshakeGateway(t, conn)
	method := projectpb.File_kent_api_project_project_proto.Services().ByName("ProjectCatalogService").Methods().ByName("ResolveIDPrefix")

	badRequest := &projectpb.ResolveIDPrefixRequest{Prefix: "0123456*"}
	if err := protoapi.Validate(badRequest); err == nil {
		t.Fatal("generated request contract accepted an invalid prefix")
	}
	wire, err := protoapi.Marshal(badRequest)
	if err != nil {
		t.Fatal(err)
	}
	envelope := callGatewayDescriptorPayload(t, conn, "invalid-project-prefix", method, wire)
	var invalid projectpb.ResolveIDPrefixResult
	if err := protoapi.Decode(envelope.GetResult().GetPayload(), &invalid); err != nil || invalid.GetError().GetInvalidProjectIdPrefix() == nil {
		t.Fatalf("invalid prefix returned %v, decode error %v", envelope, err)
	}

	projectID := app.ProjectID()
	missingPrefix := "00000000"
	if projectID[:8] == missingPrefix {
		missingPrefix = "11111111"
	}
	var missing projectpb.ResolveIDPrefixResult
	callGatewayDescriptor(t, conn, "missing-project-prefix", method, &projectpb.ResolveIDPrefixRequest{Prefix: missingPrefix}, &missing)
	if got := missing.GetError().GetProjectIdPrefixNotFound().GetPrefix(); got != missingPrefix {
		t.Fatalf("missing prefix %q returned %v", missingPrefix, &missing)
	}

	var resolved projectpb.ResolveIDPrefixResult
	callGatewayDescriptor(t, conn, "matching-project-prefix", method, &projectpb.ResolveIDPrefixRequest{Prefix: projectID[:8]}, &resolved)
	if got := resolved.GetSuccess().GetProjectId(); got != projectID {
		t.Fatalf("matching prefix resolved to %q, want %q", got, projectID)
	}
	if err := protoapi.Validate(&projectpb.ResolveIDPrefixSuccess{ProjectId: projectID[:8]}); err == nil {
		t.Fatal("generated success contract accepted an unresolved prefix")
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
