package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/chatfixture"
	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/testsetup"
	runtime "core/server/agentruntime"
	auth "core/server/authmanager"
	"core/server/authservice"
	serverbootstrap "core/server/bootstrap"
	"core/server/llm"
	"core/server/metadata"
	"core/server/nano"
	"core/server/runtimewire"
	"core/server/sessionnaming"
	session "core/server/sessionstore"
	"core/shared/config"
	"core/shared/protoapi"
	attentionpb "core/shared/protoapi/gen/kent/api/attention"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
)

type blockedSessionNamingClient struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockedSessionNamingClient) Generate(
	ctx context.Context,
	_ llm.Request,
	_ llm.StreamCallbacks,
) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	select {
	case <-c.release:
		title := "Unused Nano title"
		return llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant, Content: &title}}, nil
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
}

func TestNamingContinuesAfterTurnAndCallerEnd(t *testing.T) {
	testNamingAfterExecutionTargetChange(t, false, false, false)
}

func TestNamingOptOutAfterExecutionTargetChange(t *testing.T) {
	testNamingAfterExecutionTargetChange(t, true, false, false)
}

func TestNamingFailurePublishesAttention(t *testing.T) {
	testNamingAfterExecutionTargetChange(t, false, true, false)
}

func TestNamingFailurePreservesManualName(t *testing.T) {
	testNamingAfterExecutionTargetChange(t, false, true, true)
}

func TestNamingAdmissionBusySavesFormattedName(t *testing.T) {
	root, workspace := t.TempDir(), t.TempDir()
	body := `model = "gpt-6-sol"
connection = "local"
[connections.local]
protocol = "responses"
endpoint = "http://127.0.0.1:1/v1"
[nano]
connection = "local"
model = "gpt-6-sol"
timeout_seconds = 60
[nano.features]
session_naming = true
`
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{
		WorkspaceRoot: workspace, LoadOptions: config.LoadOptions{ConfigRoot: root},
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := testsetup.OpenStore(t, root)
	binding := testsetup.ProjectForWorkspace(t, meta, workspace)
	app := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: meta})
	store := createCoreSettingsSession(t, app, resolved.Config, binding.ProjectID)
	chatfixture.OpenRuntime(t, app.ChatMutationClient(), app.SessionTranscriptClient(), store.Meta().SessionID)

	client := &blockedSessionNamingClient{started: make(chan struct{}), release: make(chan struct{})}
	resolver := authservice.NewConnectionResolver(root, nil, nil, config.Loaders{})
	inference, err := nano.NewService(
		1,
		app.connectionRotation,
		resolver,
		runtimewire.RuntimeClientFactoryFunc(func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return client, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(target llm.NanoTarget) (llm.Request, error) {
		return sessionnaming.PrepareRequest(target, "Fix invoice totals", nil)
	}
	active, err := inference.Admit()
	if err != nil {
		t.Fatal(err)
	}
	activeContext, cancelActive := context.WithCancel(context.Background())
	activeDone := make(chan error, 1)
	go func() {
		_, err := active(activeContext, resolved.Config.Settings, prepare)
		activeDone <- err
	}()
	select {
	case <-client.started:
	case <-time.After(10 * time.Second):
		t.Fatal("Nano request did not occupy the only permit")
	}

	waiting := make([]nano.Invocation, 0, 100)
	for range 100 {
		invoke, err := inference.Admit()
		if err != nil {
			t.Fatalf("reserve Nano waiting slot: %v", err)
		}
		waiting = append(waiting, invoke)
	}
	settingsEntered := make(chan struct{})
	releaseSettings := make(chan struct{})
	var releaseSettingsOnce sync.Once
	releaseSettingsLock := func() {
		releaseSettingsOnce.Do(func() { close(releaseSettings) })
	}
	settingsDone := make(chan error, 1)
	go func() {
		settingsDone <- app.runtimeAuthority.WithSessionChatSettings(
			t.Context(),
			store.Meta().SessionID,
			func(context.Context, *session.Store, *runtime.Engine) (bool, error) {
				close(settingsEntered)
				<-releaseSettings
				return false, nil
			},
		)
	}()
	select {
	case <-settingsEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("could not hold the Session settings lock")
	}
	defer func() {
		releaseSettingsLock()
		select {
		case <-settingsDone:
		default:
		}
		cancelActive()
		for _, invoke := range waiting {
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			_, _ = invoke(cancelled, resolved.Config.Settings, prepare)
		}
		close(client.release)
		<-activeDone
	}()

	failures := make(chan error, 1)
	naming := sessionnaming.NewService(
		inference,
		app.runtimeAuthority,
		func(string) (config.App, error) { return resolved.Config, nil },
		meta.SessionHasWorkflowTask,
		chatSettingsService{core: app}.PublishSessionSettings,
		func(_ context.Context, _ string, err error) { failures <- err },
	)
	submitReturned := make(chan struct{})
	go func() {
		naming.Submit(store.Identity().ID, root, runtime.SessionNamingInput{Task: "Fix invoice totals"})
		close(submitReturned)
	}()
	select {
	case <-submitReturned:
	case <-time.After(time.Second):
		t.Fatal("Nano admission failure blocked Session naming submission on the settings lock")
	}
	releaseSettingsLock()
	if err := <-settingsDone; err != nil {
		t.Fatalf("release held Session settings operation: %v", err)
	}

	select {
	case failure := <-failures:
		var busy *nano.BusyError
		if !errors.As(failure, &busy) {
			t.Fatalf("reported naming failure = %v, want Nano busy failure", failure)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Nano admission failure was not reported")
	}
	record, err := meta.ResolvePersistedSession(t.Context(), store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	formattedName := session.FormatAutomaticSessionName(config.DefaultSubagentRole, store.Identity())
	if formattedName == nil {
		t.Fatal("default Agent role did not produce a formatted name")
	}
	wantName := *formattedName
	if record.Meta.Name == nil || *record.Meta.Name != wantName {
		t.Fatalf("name after Nano admission failure = %v, want %q", record.Meta.Name, wantName)
	}
}

func testNamingAfterExecutionTargetChange(t *testing.T, optOut, namingFails, manualName bool) {
	t.Helper()
	nanoStarted := make(chan struct{})
	releaseNano := make(chan struct{})
	requests := make(chan string, 10)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requests <- request.Model
		if request.Model == "gpt-6-luna" {
			close(nanoStarted)
			select {
			case <-releaseNano:
				if namingFails {
					modelstub.WriteCompletedResponseStream(w, "", 10, 4)
				} else {
					modelstub.WriteCompletedResponseStream(w, "Fix invoice totals", 10, 4)
				}
			case <-r.Context().Done():
				t.Error("naming was canceled by the completed Turn/caller")
			}
		} else {
			modelstub.WriteCompletedResponseStream(w, "Fixed", 10, 4)
		}
	}))
	defer endpoint.Close()
	root, workspace := t.TempDir(), t.TempDir()
	body := fmt.Sprintf("model = \"gpt-6-sol\"\nconnection = \"local\"\n[connections.local]\nprotocol = \"responses\"\nendpoint = %q\n[nano]\nconnection = \"local\"\nmodel = \"gpt-6-sol\"\n[nano.features]\nsession_naming = %t\n", endpoint.URL, optOut)
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{WorkspaceRoot: workspace, LoadOptions: config.LoadOptions{ConfigRoot: root}})
	if err != nil {
		t.Fatal(err)
	}
	meta := testsetup.OpenStore(t, root)
	binding := testsetup.ProjectForWorkspace(t, meta, workspace)

	worktree, worktreeID := filepath.Join(root, "worktrees", "naming"), uuid.NewString()
	if err := meta.UpsertWorktreeRecord(t.Context(), metadata.WorktreeRecord{
		ID: worktreeID, WorkspaceID: binding.WorkspaceID, CanonicalRoot: worktree, Managed: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, ".kent"), 0o755); err != nil {
		t.Fatal(err)
	}
	nanoConfig := fmt.Sprintf("[nano]\nmodel = \"gpt-6-luna\"\n[nano.features]\nsession_naming = %t\n", !optOut)
	if err := os.WriteFile(filepath.Join(worktree, ".kent", "config.toml"), []byte(nanoConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	app := newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: meta})
	store := createCoreSettingsSession(t, app, resolved.Config, binding.ProjectID)
	id := store.Identity().ID.String()
	desktopAttention, err := app.AttentionNotificationClient().SubscribeAttentionNotifications(t.Context(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	defer desktopAttention.Close()
	sessionAttention, err := app.AttentionNotificationClient().SubscribeSessionAttentionNotifications(
		t.Context(), &attentionpb.SubscribeRequest{SessionId: id},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessionAttention.Close()
	catalogChanges, err := app.WorkflowClient().SubscribeWorkflowProject(t.Context(), &workflowpb.ProjectSubscribeRequest{ProjectId: &binding.ProjectID})
	if err != nil {
		t.Fatal(err)
	}
	defer catalogChanges.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	chatfixture.OpenRuntime(t, app.ChatMutationClient(), app.SessionTranscriptClient(), id)
	if err := meta.UpdateSessionExecutionTarget(t.Context(), metadata.SessionExecutionTargetUpdate{
		SessionID: id, Workspace: &metadata.SessionExecutionTargetUpdateWorkspace{ID: binding.WorkspaceID},
		Worktree: &metadata.SessionExecutionTargetUpdateWorktree{ID: worktreeID},
	}); err != nil {
		t.Fatal(err)
	}
	target, err := meta.ResolveSessionExecutionTarget(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.runtimeAuthority.SyncExecutionTarget(t.Context(), id, target, nil); err != nil {
		t.Fatal(err)
	}
	input, err := protoapi.UserTurnInputToProto(runtimeinput.Text("Fix invoice totals"))
	if err != nil {
		t.Fatal(err)
	}
	caller, endCaller := context.WithCancel(ctx)
	if _, err := app.RuntimeControlClient().SubmitUserTurn(caller, &runtimepb.SubmitUserTurnRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: id, Input: input,
	}); err != nil {
		t.Fatal(err)
	}
	if optOut {
		defer endCaller()
		close(releaseNano)
		if first := <-requests; first != "gpt-6-sol" {
			t.Fatalf("main model = %s", first)
		}
		select {
		case model := <-requests:
			t.Fatalf("opted-out naming requested model %s", model)
		case <-time.After(250 * time.Millisecond):
		}
		record, err := meta.ResolvePersistedSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if record.Meta.Name != nil {
			t.Fatal("opted-out Session was named")
		}
		return
	}
	select {
	case <-nanoStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	manualTitle := "Operator title"
	if manualName {
		err := app.RuntimeControlClient().SetSessionName(ctx, &runtimepb.SetSessionNameRequest{
			SessionId: id,
			Mutation: &runtimepb.SessionNameMutation{
				Action: &runtimepb.SessionNameMutation_Set{Set: manualTitle},
			},
		})
		if err != nil {
			t.Fatalf("set manual Session name during Nano naming: %v", err)
		}
		record, err := meta.ResolvePersistedSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if record.Meta.Name == nil || *record.Meta.Name != manualTitle {
			t.Fatalf("manual name while Nano runs = %v, want %q", record.Meta.Name, manualTitle)
		}
	}
	endCaller()
	close(releaseNano)
	record, err := meta.ResolvePersistedSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if preview := record.Meta.FirstPromptPreview; preview != "Fix invoice totals" {
		t.Fatalf("initial user preview = %q", preview)
	}
	if namingFails {
		desktopEvent, err := desktopAttention.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sessionEvent, err := sessionAttention.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		desktopFailure := desktopEvent.GetSessionNamingFailure()
		if desktopFailure == nil || desktopFailure.ProjectId != binding.ProjectID || desktopFailure.SessionId != id ||
			desktopFailure.GetError().GetCause() == "" {
			t.Fatalf("desktop naming failure attention = %+v", desktopEvent)
		}
		sessionFailure := sessionEvent.GetSessionNamingFailure()
		if sessionFailure == nil || sessionFailure.ProjectId != binding.ProjectID || sessionFailure.SessionId != id ||
			sessionFailure.GetError().GetCause() == "" {
			t.Fatalf("Session naming failure attention = %+v", sessionEvent)
		}
		if desktopEvent.Sequence != sessionEvent.Sequence {
			t.Fatalf("desktop/Session naming failure sequences = %d, %d", desktopEvent.Sequence, sessionEvent.Sequence)
		}
		change, err := catalogChanges.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if change.Resource != workflowpb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG {
			t.Fatalf("failed Nano fallback did not invalidate Session catalog: %v", change.Resource)
		}
		record, err := meta.ResolvePersistedSession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		formattedName := session.FormatAutomaticSessionName(config.DefaultSubagentRole, store.Identity())
		if formattedName == nil {
			t.Fatal("default Agent role did not produce a formatted name")
		}
		wantName := *formattedName
		if manualName {
			wantName = manualTitle
		}
		if record.Meta.Name == nil || *record.Meta.Name != wantName {
			t.Fatalf("failed naming saved title = %v, want %q", record.Meta.Name, wantName)
		}
		return
	}
	change, err := catalogChanges.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if change.Resource != workflowpb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG {
		t.Fatalf("saved name did not invalidate Session catalog: %v", change.Resource)
	}
	record, err = meta.ResolvePersistedSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.Name == nil || *record.Meta.Name != "Fix invoice totals" {
		t.Fatalf("saved title = %v", record.Meta.Name)
	}
}
