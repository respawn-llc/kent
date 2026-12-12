package protoapi_test

import (
	"testing"

	"core/shared/protoapi"
	pb "core/shared/protoapi/gen/kent/api/auth"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestBootstrapPollingIntervalFitsDuration(t *testing.T) {
	for _, seconds := range []int64{9223372036, 9223372037} {
		encoded, err := protoapi.Marshal(&pb.DeviceBootstrapContinuation{
			Code: "device-code", UserCode: "user-code", PollIntervalSeconds: seconds,
		})
		if err != nil {
			t.Fatal(err)
		}
		err = protoapi.Decode(encoded, &pb.DeviceBootstrapContinuation{})
		if (err == nil) != (seconds == 9223372036) {
			t.Errorf("polling interval %d acceptance = %v", seconds, err)
		}
	}
}

func TestConnectionSelectionIdentityAlphabet(t *testing.T) {
	for _, id := range []string{"openai", "local-2_api", "Bad", " padded ", "bad/name", "é"} {
		valid := id == "openai" || id == "local-2_api"
		if err := protoapi.Validate(&pb.ConnectionSelection{Ids: []string{id}}); (err == nil) != valid {
			t.Errorf("connection %q acceptance = %v", id, err)
		}
	}
}

func TestBootstrapResponsesRequireExplicitAuthMethod(t *testing.T) {
	for _, method := range []pb.AuthMethod{pb.AuthMethod_AUTH_METHOD_UNSPECIFIED, pb.AuthMethod_AUTH_METHOD_NONE} {
		for _, result := range []proto.Message{
			&pb.GetBootstrapStatusResult{Outcome: &pb.GetBootstrapStatusResult_Success{
				Success: &pb.BootstrapStatus{ConnectionId: "openai", Method: method},
			}},
			&pb.CompleteBootstrapResult{Outcome: &pb.CompleteBootstrapResult_Success{
				Success: &pb.BootstrapCompletion{ConnectionId: "openai", Method: method},
			}},
		} {
			encoded, err := protoapi.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			proto.Reset(result)
			if err := protoapi.Decode(encoded, result); (err == nil) != (method == pb.AuthMethod_AUTH_METHOD_NONE) {
				t.Errorf("%T method %v decode error = %v", result, method, err)
			}
		}
	}
}

func TestConnectionOutputIdentityAlphabet(t *testing.T) {
	for _, id := range []string{"openai", "local-2_api", "", "Bad", " padded ", "bad/name", "é"} {
		valid := id == "openai" || id == "local-2_api"
		for _, result := range []proto.Message{
			&pb.BootstrapStatus{ConnectionId: id, Method: pb.AuthMethod_AUTH_METHOD_NONE},
			&pb.BootstrapCompletion{ConnectionId: id, Method: pb.AuthMethod_AUTH_METHOD_NONE},
			&pb.ConnectionFacts{ConnectionId: id, Method: pb.AuthMethod_AUTH_METHOD_NONE},
			&pb.ConnectionFailureDetails{ConnectionId: &id, Reason: pb.ConnectionFailureReason_CONNECTION_FAILURE_REASON_NOT_FOUND},
			&pb.StatusFacts{
				ConnectionIdentity: &pb.StatusFacts_ConnectionId{ConnectionId: id},
				Provider:           &pb.ProviderFacts{Kind: pb.ProviderKind_PROVIDER_KIND_OPENAI, Identifier: "openai"},
				MethodFacts:        &pb.StatusFacts_NoAuth{NoAuth: &emptypb.Empty{}},
			},
			&pb.StatusFacts{
				ConnectionIdentity: &pb.StatusFacts_SessionConnectionId{SessionConnectionId: id},
				Provider:           &pb.ProviderFacts{Kind: pb.ProviderKind_PROVIDER_KIND_OPENAI, Identifier: "openai"},
				MethodFacts:        &pb.StatusFacts_NoAuth{NoAuth: &emptypb.Empty{}},
			},
		} {
			if err := protoapi.Validate(result); (err == nil) != valid {
				t.Errorf("%T connection %q acceptance = %v", result, id, err)
			}
		}
	}
}

func TestGetStatusResultDecodeRequiresIdentityAndMethodForKnownStatus(t *testing.T) {
	facts := &pb.StatusFacts{
		ConnectionIdentity: &pb.StatusFacts_ConnectionId{ConnectionId: "openai"},
		Provider:           &pb.ProviderFacts{Kind: pb.ProviderKind_PROVIDER_KIND_OPENAI, Identifier: "openai"},
	}
	result := &pb.GetStatusResult{Outcome: &pb.GetStatusResult_Success{Success: &pb.Status{
		Resolution:   &pb.StatusResolution{Resolution: &pb.StatusResolution_Known{Known: facts}},
		Subscription: &pb.SubscriptionFacts{},
	}}}
	decode := func() error {
		t.Helper()
		encoded, err := protoapi.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		return protoapi.Decode(encoded, &pb.GetStatusResult{})
	}
	if err := decode(); err == nil {
		t.Fatal("accepted known Auth Status without a method")
	}
	facts.MethodFacts = &pb.StatusFacts_NoAuth{NoAuth: &emptypb.Empty{}}
	if err := decode(); err != nil {
		t.Fatalf("rejected explicitly auth-less status with an ordinary Connection identity: %v", err)
	}
	facts.ConnectionIdentity = nil
	if err := decode(); err == nil {
		t.Fatal("accepted known Auth Status without an identity")
	}
	facts.ConnectionIdentity = &pb.StatusFacts_SessionConnectionId{SessionConnectionId: "openai"}
	if err := decode(); err != nil {
		t.Fatalf("rejected explicitly auth-less status with a Session Connection identity: %v", err)
	}
}

func TestConnectionRequestIdentityAlphabet(t *testing.T) {
	for _, id := range []string{"openai", "local-2_api", "Bad", " padded ", "bad/name", "é"} {
		valid := id == "openai" || id == "local-2_api"
		for _, request := range []proto.Message{
			&pb.ConnectionDefinition{Id: id, Protocol: pb.ConnectionProtocol_CONNECTION_PROTOCOL_CHATGPT},
			&pb.ConnectionTarget{Target: &pb.ConnectionTarget_ConnectionId{ConnectionId: id}},
			&pb.ProviderSelection{ConnectionId: id},
			&pb.ConnectionReferenceEdit{ConnectionId: id, EnvironmentVariable: "API_KEY"},
			&pb.ConfigureConnectionRequest{Change: &pb.ConfigureConnectionRequest_DefaultConnectionId{DefaultConnectionId: id}},
		} {
			if err := protoapi.Validate(request); (err == nil) != valid {
				t.Errorf("%T connection %q acceptance = %v", request, id, err)
			}
		}
	}
}
