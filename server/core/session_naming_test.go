package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/testsetup"
	auth "core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	"core/server/metadata"
	session "core/server/sessionstore"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	workflowpb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
)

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

func testNamingAfterExecutionTargetChange(t *testing.T, optOut, namingFails, manualName bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	releaseMain := make(chan struct{})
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
			case <-ctx.Done():
			case <-r.Context().Done():
				t.Error("naming was canceled by the completed Turn/caller")
			}
		} else {
			select {
			case <-releaseMain:
				modelstub.WriteCompletedResponseStream(w, "Fixed", 10, 4)
			case <-ctx.Done():
			}
		}
	}))
	defer endpoint.Close()
	defer cancel()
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
	attention, err := app.AttentionNotificationClient().SubscribeAttentionNotifications(t.Context(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	defer attention.Close()
	// Open without a shell Step. Its asynchronous status changes could
	// otherwise arrive on the Turn's catalog subscription.
	openCatalogRuntime(t, app, resolved.Config, binding.ProjectID, store.Identity().ID, nil, nil, true, false)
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
	catalogChanges, err := app.WorkflowClient().SubscribeWorkflowProject(t.Context(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	defer catalogChanges.Close()
	requireCatalogChange := func(reason string) {
		t.Helper()
		change, err := catalogChanges.Next(ctx)
		if err != nil {
			t.Fatalf("%s did not invalidate Session catalog: %v", reason, err)
		}
		if change.GetProjectId() != binding.ProjectID || change.Resource != workflowpb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG {
			t.Fatalf("expected Session catalog change for %s, got %v", reason, change.Resource)
		}
	}
	caller, endCaller := context.WithCancel(ctx)
	defer endCaller()
	if _, err := app.RuntimeControlClient().SubmitUserTurn(caller, &runtimepb.SubmitUserTurnRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), SessionId: id, Input: input,
	}); err != nil {
		t.Fatal(err)
	}
	// Keep the main response and naming response behind separate gates.
	// Consume both status invalidations before naming can commit, so neither
	// can stand in for the publication of the saved name.
	select {
	case first := <-requests:
		if first != "gpt-6-sol" {
			t.Fatalf("main model = %s", first)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireCatalogChange("Turn start")
	requireCatalogSessionStatus(t, app, binding.ProjectID, id, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_WORKING)
	close(releaseMain)
	requireCatalogChange("Turn completion")
	requireCatalogSessionStatus(t, app, binding.ProjectID, id, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_IDLE)
	if optOut {
		close(releaseNano)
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
	record, err := meta.ResolvePersistedSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if preview := record.Meta.FirstPromptPreview; preview != "Fix invoice totals" {
		t.Fatalf("initial user preview = %q", preview)
	}
	if !manualName && record.Meta.Name != nil {
		t.Fatalf("Session already named before naming response: %q", *record.Meta.Name)
	}
	close(releaseNano)
	if namingFails {
		event, err := attention.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		failure := event.GetSessionNamingFailure()
		if failure == nil || failure.ProjectId != binding.ProjectID || failure.SessionId != id ||
			failure.GetError().GetCause() == "" {
			t.Fatalf("Session naming failure attention = %+v", event)
		}
		requireCatalogChange("manual or fallback name")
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
	requireCatalogChange("saved name")
	record, err = meta.ResolvePersistedSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if record.Meta.Name == nil || *record.Meta.Name != "Fix invoice totals" {
		t.Fatalf("saved title = %v", record.Meta.Name)
	}
}
