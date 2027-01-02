package transport

import (
	"context"
	"core/internal/testharness/httpclient"
	"core/internal/testharness/requestfixture"
	remoteclient "core/shared/client"
	"core/shared/protoapi"
	settingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestGatewaySessionCatalogGroupsRejectInvalidSelectorsAndPageBounds(t *testing.T) {
	f := newRoutePolicyFixture(t)
	server := httptest.NewServer(f.gateway.Handler())
	t.Cleanup(server.Close)
	conn := dialGateway(t, server)
	t.Cleanup(func() { _ = conn.Close() })
	handshakeGateway(t, conn)
	method := projectpb.File_kent_api_project_session_catalog_proto.Services().ByName("SessionCatalogService").Methods().ByName("Page")
	for _, tc := range []struct {
		name          string
		group         *projectpb.SessionGroup
		offset, limit *int32
	}{
		{"unspecified", projectpb.SessionGroup_SESSION_GROUP_UNSPECIFIED.Enum(), nil, nil},
		{"undefined", projectpb.SessionGroup(99).Enum(), nil, nil},
		{"negative offset", nil, proto.Int32(-1), nil},
		{"zero limit", nil, nil, proto.Int32(0)},
		{"oversize limit", nil, nil, proto.Int32(101)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := proto.Marshal(&projectpb.SessionPageRequest{
				ProjectId: f.bindingA.ProjectID, Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
				Group: tc.group, Offset: tc.offset, Limit: tc.limit,
			})
			if err != nil {
				t.Fatal(err)
			}
			envelope := callGatewayDescriptorPayload(t, conn, tc.name, method, payload)
			if envelope.GetTransportFailure().GetCode() != sharedpb.TransportFailureCode_TRANSPORT_FAILURE_CODE_INVALID_PAYLOAD {
				t.Fatalf("invalid Page request was not rejected at wire boundary: %v", envelope)
			}
		})
	}
	var result projectpb.SessionPageResult
	callGatewayDescriptor(t, conn, "valid-flat-page", method, &projectpb.SessionPageRequest{
		ProjectId: f.bindingA.ProjectID, Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
	}, &result)
	if result.GetSuccess() == nil || result.GetSuccess().GroupInfo != nil {
		t.Fatalf("flat Page after rejected requests: %v", &result)
	}
}

func TestGatewaySessionCatalogGroupsRemotePageAndProjectObservation(t *testing.T) {
	f := newRoutePolicyFixture(t)
	server := httptest.NewServer(f.gateway.Handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := remoteclient.DialRemoteForProject(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)), f.bindingA.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for _, id := range []string{f.ownSessionID, f.foreignSessionID} {
		if err := f.appCore.RuntimeControlClient().SetSessionName(ctx, &runtimepb.SetSessionNameRequest{
			SessionId: id, Mutation: &runtimepb.SessionNameMutation{Action: &runtimepb.SessionNameMutation_Set{Set: id}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(project string, group *projectpb.SessionGroup) *projectpb.SessionPageSuccess {
		t.Helper()
		page, err := client.ListSessionPage(ctx, &projectpb.SessionPageRequest{
			ProjectId: project, Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN, Group: group, Limit: proto.Int32(50),
		})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	ids := func(page *projectpb.SessionPageSuccess) []string {
		var ids []string
		for _, row := range page.Sessions {
			ids = append(ids, row.SessionId)
		}
		return ids
	}
	inactive := projectpb.SessionGroup_SESSION_GROUP_INACTIVE
	attention := projectpb.SessionGroup_SESSION_GROUP_NEEDS_ATTENTION
	active := projectpb.SessionGroup_SESSION_GROUP_ACTIVE
	flat := read(f.bindingA.ProjectID, nil)
	if flat.GroupInfo != nil || !slices.Equal(ids(flat), []string{f.ownSessionID}) {
		t.Fatalf("flat remote Page = %v", flat)
	}
	for _, request := range []struct{ project, id string }{{f.bindingA.ProjectID, f.ownSessionID}, {f.bindingB.ProjectID, f.foreignSessionID}} {
		page := read(request.project, &inactive)
		if !slices.Equal(ids(page), []string{request.id}) || page.GetGroupInfo().GetGroup() != inactive || !page.GetGroupInfo().GetHasSessions() {
			t.Errorf("remote Inactive Page = %v; want only %s", page, request.id)
		}
	}
	for _, group := range []projectpb.SessionGroup{attention, active} {
		page := read(f.bindingA.ProjectID, &group)
		if len(page.Sessions) != 0 || page.GetGroupInfo().GetGroup() != group || page.GetGroupInfo().GetHasSessions() {
			t.Errorf("empty remote group = %v; want %s empty", page, group)
		}
		if group == attention && page.GetGroupInfo().GetEntryVersion() == nil {
			t.Error("empty Needs Attention Page omitted version")
		}
	}
	sub, err := client.SubscribeWorkflowProject(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	_, err = client.MutateChatSettings(ctx, &settingspb.MutationRequest{
		Session:   &settingspb.SessionTarget{SessionId: requestfixture.Selector(t, f.ownSessionID)},
		Operation: &settingspb.MutationOperation{Operation: &settingspb.MutationOperation_QuestionsEnabled{QuestionsEnabled: false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	event, err := sub.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := protoapi.Validate(event); err != nil {
		t.Fatal(err)
	}
	if event.GetProjectId() != f.bindingA.ProjectID || event.Resource != pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG || event.SessionGroupEntry != nil {
		t.Errorf("ordinary settings event on real Project subscription = %v", event)
	}
	// Handshake before closing SQLite so the declared Page failure is
	// exercised on an established connection.
	conn := dialGateway(t, server)
	t.Cleanup(func() { _ = conn.Close() })
	handshakeGateway(t, conn)
	if err := f.appCore.MetadataStore().Close(); err != nil {
		t.Fatal(err)
	}
	method := projectpb.File_kent_api_project_session_catalog_proto.Services().ByName("SessionCatalogService").Methods().ByName("Page")
	var failed projectpb.SessionPageResult
	callGatewayDescriptor(t, conn, "catalog-store-failure", method, &projectpb.SessionPageRequest{
		ProjectId: f.bindingA.ProjectID, Category: projectpb.SessionCategory_SESSION_CATEGORY_MAIN, Group: &attention,
	}, &failed)
	if failed.GetSuccess() != nil || failed.GetError().GetInternalFailure() == nil {
		t.Errorf("closed metadata source Page result = %v, want declared internal failure", &failed)
	}
}
