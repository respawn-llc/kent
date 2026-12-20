package status

import (
	"context"
	"core/shared/apicontract"
	"core/shared/config"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/types/known/emptypb"
)

type statusSessionViewStub struct {
	apicontract.SessionViewService
	mainViewCalls int
	view          *runtimepb.MainView
}

type statusAuthStatusStub struct {
	response *authpb.Status
	err      error
}

func (s statusAuthStatusStub) GetStatus(
	context.Context,
	*authpb.GetStatusRequest,
) (*authpb.Status, error) {
	return s.response, s.err
}

type recordingStatusAuthStatusStub struct {
	request  *authpb.GetStatusRequest
	response *authpb.Status
}

func (s *recordingStatusAuthStatusStub) GetStatus(
	_ context.Context,
	request *authpb.GetStatusRequest,
) (*authpb.Status, error) {
	s.request = request
	return s.response, nil
}

func (s *statusSessionViewStub) GetSessionMainView(_ context.Context, _ *sessionpb.MainViewRequest) (*sessionpb.MainViewSuccess, error) {
	s.mainViewCalls++
	return &sessionpb.MainViewSuccess{MainView: s.view}, nil
}

func TestCollectEnvironmentDisabledSkillRemainsVisibleAndStillCollectsAgents(t *testing.T) {
	workspace := t.TempDir()
	persistenceRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte("workspace guidance"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	skillDir := filepath.Join(workspace, config.ConfigDirName, "skills", "hidden-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: hidden-skill\ndescription: hidden\n---\n"), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	result := (Collector{}).CollectEnvironment(context.Background(), Request{
		WorkspaceRoot:   workspace,
		PersistenceRoot: persistenceRoot,
		Settings: config.Settings{
			SkillToggles: map[string]bool{"hidden-skill": false},
		},
	}, Snapshot{})

	if len(result.Skills) != 1 || result.Skills[0].Name != "hidden-skill" || !result.Skills[0].Loaded || !result.Skills[0].Disabled {
		t.Fatalf("disabled skill inspection = %+v, want visible loaded disabled skill", result.Skills)
	}
	if len(result.SkillTokenCounts) != 0 {
		t.Fatalf("disabled skill must not be tokenized for model visibility: %+v", result.SkillTokenCounts)
	}
	if result.CollectorWarning != "" {
		t.Fatalf("disabled skills emitted a collector warning: %q", result.CollectorWarning)
	}
	if len(result.AgentsPaths) == 0 || len(result.AgentTokenCounts) == 0 {
		t.Fatalf("AGENTS.md collection did not run: %+v", result)
	}
}

func TestCollectorUsesTypedAuthStatusService(t *testing.T) {
	email := "user@example.com"
	plan := "pro"
	collector := Collector{}
	result := collector.CollectAuth(context.Background(), Request{
		WorkspaceRoot: t.TempDir(),
		AuthStatus: statusAuthStatusStub{response: &authpb.Status{
			Resolution: &authpb.StatusResolution{
				Resolution: &authpb.StatusResolution_Known{Known: &authpb.StatusFacts{
					Provider: &authpb.ProviderFacts{
						Kind:       authpb.ProviderKind_PROVIDER_KIND_OPENAI,
						Identifier: "openai",
					},
					ConnectionIdentity: &authpb.StatusFacts_ConnectionId{ConnectionId: "work"},
					MethodFacts:        &authpb.StatusFacts_Oauth{Oauth: &authpb.OAuthFacts{Email: &email}},
				}},
			},
			Subscription: &authpb.SubscriptionFacts{Applicable: true, Plan: &plan},
		}},
	}, Snapshot{})
	if result.Warning != "" {
		t.Fatalf("collect auth: %s", result.Warning)
	}
	if result.Auth.Summary != email {
		t.Fatalf("auth summary = %q", result.Auth.Summary)
	}
	if !result.Subscription.Applicable {
		t.Fatalf("subscription = %+v", result.Subscription)
	}
}

func TestCollectorRequestsEffectiveSessionAuthProvider(t *testing.T) {
	provider := &authpb.ProviderFacts{
		Kind:       authpb.ProviderKind_PROVIDER_KIND_OPENAI_COMPATIBLE,
		Identifier: "openai-compatible",
		DisplayOrigin: &authpb.ProviderDisplayOrigin{
			Scheme:   "https",
			Hostname: "session.example",
		},
	}
	authStatus := &recordingStatusAuthStatusStub{
		response: &authpb.Status{
			Resolution: &authpb.StatusResolution{
				Resolution: &authpb.StatusResolution_Known{Known: &authpb.StatusFacts{
					Provider:           provider,
					ConnectionIdentity: &authpb.StatusFacts_ConnectionId{ConnectionId: "local"},
					MethodFacts:        &authpb.StatusFacts_NoAuth{NoAuth: &emptypb.Empty{}},
				}},
			},
			Subscription: &authpb.SubscriptionFacts{},
		},
	}
	id := "123e4567-e89b-42d3-a456-426614174000"

	result := (Collector{}).CollectAuth(context.Background(), Request{
		AuthStatus: authStatus,
		SessionID:  id,
	}, Snapshot{})

	if authStatus.request.Provider != nil ||
		authStatus.request.GetSessionId() != id ||
		result.Auth.Provider != "https://session.example" {
		t.Fatalf("effective provider request/result = %+v / %+v", authStatus.request, result)
	}
}

func TestCollectorRequestsSavedSessionBindingInsteadOfLaunchSelection(t *testing.T) {
	id := "123e4567-e89b-42d3-a456-426614174000"
	client := &recordingStatusAuthStatusStub{response: &authpb.Status{}}
	(Collector{}).CollectAuth(t.Context(), Request{
		SessionID: id, AuthStatus: client,
	}, Snapshot{})
	if client.request.GetSessionId() != id || client.request.Provider != nil {
		t.Fatalf("Session Auth request = %+v", client.request)
	}
}

func TestCollectBasePreservesOptionalAgentRole(t *testing.T) {
	role := "worker"
	for name, agentRole := range map[string]*string{
		"named agent":   &role,
		"default agent": nil,
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := (Collector{}).CollectBase(Request{AgentRole: agentRole})
			if agentRole == nil {
				if snapshot.AgentRole != nil {
					t.Fatalf("snapshot agent role = %v, want nil", snapshot.AgentRole)
				}
				return
			}
			if snapshot.AgentRole == nil || *snapshot.AgentRole != *agentRole {
				t.Fatalf("snapshot agent role = %v, want %q", snapshot.AgentRole, *agentRole)
			}
			if snapshot.AgentRole == agentRole {
				t.Fatal("snapshot agent role aliases request")
			}
		})
	}
}

func TestEnrichBaseUsesCurrentSessionRoleAsAuthoritative(t *testing.T) {
	cachedRole := "stale"
	storedRole := "qa_tester"
	for name, role := range map[string]*string{"named agent": &storedRole, "default agent": nil} {
		t.Run(name, func(t *testing.T) {
			sessionViews := &statusSessionViewStub{view: &runtimepb.MainView{Session: &runtimepb.SessionView{SessionId: "session-1", AgentRole: role}}}
			snapshot := (Collector{}).EnrichBase(context.Background(), Request{
				SessionID:    "session-1",
				SessionViews: sessionViews,
			}, Snapshot{
				SessionID: "session-1",
				AgentRole: &cachedRole,
			})
			if sessionViews.mainViewCalls != 1 {
				t.Fatalf("current session view calls = %d, want 1", sessionViews.mainViewCalls)
			}
			if role == nil {
				if snapshot.AgentRole != nil {
					t.Fatalf("snapshot agent role = %v, want nil", snapshot.AgentRole)
				}
				return
			}
			if snapshot.AgentRole == nil || *snapshot.AgentRole != *role {
				t.Fatalf("snapshot agent role = %v, want %q", snapshot.AgentRole, *role)
			}
			if snapshot.AgentRole == role {
				t.Fatal("snapshot agent role aliases current session view")
			}
		})
	}
}
