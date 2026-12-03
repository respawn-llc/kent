package authservice

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"core/internal/testharness/httpclient"
	"core/server/authmanager"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"
	"core/shared/textutil"
)

func TestSignInSurvivesCanceledObserver(t *testing.T) {
	manager := auth.NewManager(auth.NewMemoryStore(auth.EmptyState()), nil)
	service := NewBootstrapService(t.Context(), authServiceResolver(t, manager, nil), auth.OpenAIOAuthOptions{
		HTTPClient: &http.Client{Transport: httpclient.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				t.Errorf("observer canceled server-owned sign-in: %v", err)
				return nil, err
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"access_token":"signed-in","refresh_token":"refresh","token_type":"Bearer","expires_in":3600}`)),
			}, nil
		})},
	})
	observer, cancel := context.WithCancel(t.Context())
	cancel()
	start, err := service.StartBootstrap(observer, &authpb.StartBootstrapRequest{
		Target:      protoapi.ExistingConnectionTarget("work"),
		Mode:        authpb.BootstrapMode_BOOTSTRAP_MODE_BROWSER_CALLBACK_CODE,
		RedirectUri: textutil.Value("http://localhost:1455/auth/callback"),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.CompleteBootstrap(observer, &authpb.CompleteBootstrapRequest{
		Target:        protoapi.ExistingConnectionTarget("work"),
		Mode:          authpb.BootstrapMode_BOOTSTRAP_MODE_BROWSER_CALLBACK_CODE,
		CallbackInput: textutil.Value("grant"), Continuation: start.Continuation,
	})
	if err != nil || !result.GetAuthReady() {
		t.Fatalf("sign-in with disconnected observer: %v, %v", result, err)
	}
	state, err := manager.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.Connections["work"].AccessToken != "signed-in" {
		t.Fatal("completed sign-in did not save credentials")
	}
}

func authServiceResolver(t *testing.T, manager *auth.Manager, lookup func(string) (string, bool)) *ConnectionResolver {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(`
connection = "work"
[connections.work]
protocol = "chatgpt-codex"
[connections.personal]
protocol = "chatgpt-codex"
[connections.local]
protocol = "responses"
endpoint = "http://localhost:1234"
[connections.api]
protocol = "responses"
endpoint = "http://localhost:1234"
environment_variable = "SERVER_KEY"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewConnectionResolver(root, manager, lookup, config.Loaders{})
}

func TestConnectionOAuthSignInReauthenticationAndFailure(t *testing.T) {
	manager := auth.NewManager(auth.NewMemoryStore(auth.EmptyState()), nil)
	if err := manager.SaveOAuth(t.Context(), "personal", auth.OAuthMethod{AccessToken: "personal"}); err != nil {
		t.Fatal(err)
	}
	var exchanges atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected OAuth endpoint %s", r.URL.Path)
		}
		call := exchanges.Add(1)
		if call >= 3 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"work-%d","refresh_token":"refresh","token_type":"Bearer","expires_in":3600}`, call)
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	service := NewBootstrapService(t.Context(), authServiceResolver(t, manager, nil), auth.OpenAIOAuthOptions{
		HTTPClient: &http.Client{Transport: httpclient.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			copy := r.Clone(r.Context())
			copy.URL.Scheme, copy.URL.Host = target.Scheme, target.Host
			return server.Client().Transport.RoundTrip(copy)
		})},
	})
	start, err := service.StartBootstrap(t.Context(), &authpb.StartBootstrapRequest{
		Target: protoapi.ExistingConnectionTarget("work"), Mode: authpb.BootstrapMode_BOOTSTRAP_MODE_BROWSER_CALLBACK_CODE,
		RedirectUri: textutil.Value("http://localhost:1455/auth/callback"),
	})
	if err != nil {
		t.Fatal(err)
	}
	request := &authpb.CompleteBootstrapRequest{
		Target: protoapi.ExistingConnectionTarget("work"), Mode: authpb.BootstrapMode_BOOTSTRAP_MODE_BROWSER_CALLBACK_CODE,
		CallbackInput: textutil.Value("grant"), Continuation: start.Continuation,
	}
	for attempt := 1; attempt <= 3; attempt++ {
		request.Force = attempt > 1
		result, err := service.CompleteBootstrap(t.Context(), request)
		if attempt == 3 {
			if err == nil {
				t.Fatal("rejected OAuth exchange reported success")
			}
		} else if err != nil || !result.AuthReady || result.ConnectionId != "work" {
			t.Fatalf("sign-in attempt %d: %+v, %v", attempt, result, err)
		}
		state, err := manager.Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if state.Connections["personal"].AccessToken != "personal" || state.Connections["work"].AccessToken != fmt.Sprintf("work-%d", min(attempt, 2)) {
			t.Fatal("sign-in changed another connection or replaced credentials after failure")
		}
	}
	request.Target = &authpb.ConnectionTarget{Target: &authpb.ConnectionTarget_AddConnection{
		AddConnection: &authpb.ConnectionDefinition{Id: "new-subscription", Protocol: authpb.ConnectionProtocol_CONNECTION_PROTOCOL_CHATGPT},
	}}
	if _, err := service.CompleteBootstrap(t.Context(), request); err == nil {
		t.Fatal("failed Add sign-in reported success")
	}
	app, err := config.LoadGlobal(config.LoadOptions{ConfigRoot: service.connections.root})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := app.Settings.Connections["new-subscription"]; present {
		t.Fatal("failed Add sign-in saved a connection definition")
	}
}
