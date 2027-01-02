package app

import (
	"context"
	"testing"

	"core/shared/apicontract"
	"core/shared/config"
)

type sessionUITestServer struct {
	sessionTranscript apicontract.SessionTranscriptService
	sessionViews      apicontract.SessionViewService
	runtimeControl    apicontract.RuntimeControlService
}

func (s sessionUITestServer) SessionUIClients() sessionUIClients {
	return sessionUIClients{
		RuntimeControls:   s.runtimeControl,
		SessionTranscript: s.sessionTranscript,
		SessionViews:      s.sessionViews,
	}
}

func TestSessionUIRequiresTranscriptService(t *testing.T) {
	server := sessionUITestServer{}
	_, err := prepareSharedRuntime(context.Background(), server, sessionLaunchPlan{SessionID: "session-1"})
	if err == nil {
		t.Fatal("expected missing transcript service error")
	}
}

func TestSessionUIDefersMainViewUntilFeedHydration(t *testing.T) {
	sessionViews := &countingSessionViewClient{}
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.ModelContextWindow = settings.ModelContextWindow
	server := sessionUITestServer{
		sessionTranscript: &recordingTranscriptSubscriber{subs: []*scriptedTranscriptSubscription{{}}},
		sessionViews:      sessionViews,
		runtimeControl:    &reconnectRetryRuntimeControlClient{},
	}

	plan, err := prepareSharedRuntime(context.Background(), server, sessionLaunchPlan{SessionID: "session-1", ActiveSettings: settings})
	if err != nil {
		t.Fatalf("prepareSharedRuntime: %v", err)
	}
	plan.Close()
	if got := sessionViews.mainViewCount.Load(); got != 0 {
		t.Fatalf("startup main-view reads = %d, want 0 before feed hydration", got)
	}
}
