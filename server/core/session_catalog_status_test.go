package core

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	modelstub "core/internal/testharness/pty/blackbox"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/server/metadata"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/shared/apicontract"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
)

func requireCatalogSessionStatus(t *testing.T, app *Core, projectID, sessionID string, category projectpb.SessionCategory, want projectpb.SessionStatus) {
	t.Helper()
	requireCatalogPageStatus(t, app.ProjectViewClient(), projectID, sessionID, category, want)
}

func requireCatalogPageStatus(t *testing.T, catalog apicontract.ProjectViewService, projectID, sessionID string, category projectpb.SessionCategory, want projectpb.SessionStatus) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	page, err := catalog.ListSessionPage(ctx, &projectpb.SessionPageRequest{
		ProjectId: projectID, Category: category, Offset: new(int32(0)), Limit: new(int32(50)),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Sessions {
		if row.SessionId == sessionID {
			if row.Status != want {
				t.Errorf("catalog Session %s: status = %v, want %v", sessionID, row.Status, want)
			}
			return
		}
	}
	t.Fatalf("Session %s missing from catalog page", sessionID)
}

// Hold an actual maintenance Step on the existing resource. Catalog reads
// remain independent of that Step and do not classify it as execution.
func assertCatalogStatusThroughMaintenance(t *testing.T, app *Core, projectID, sessionID string, want projectpb.SessionStatus) {
	t.Helper()
	entered := make(chan bool, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() {
		done <- app.bundles.Runtime.runtimeAuthority.RunSessionMaintenance(
			ctx, sessionID, func(ctx context.Context, _ *session.Store, active *sessionruntime.ActiveRuntimeMaintenance) error {
				entered <- active != nil
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			})
	}()
	select {
	case active := <-entered:
		if !active {
			t.Fatal("maintenance did not enter the retained Runtime")
		}
	case err := <-done:
		t.Fatalf("maintenance ended before execution barrier: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireCatalogSessionStatus(t, app, projectID, sessionID, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, want)
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireCatalogSessionStatus(t, app, projectID, sessionID, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, want)
}

func TestSessionCatalogStatusesPreserveProjectCategoryWindows(t *testing.T) {
	app, cfg, first, _ := newChatCommandCore(t, nil)
	second, err := app.MetadataStore().RegisterWorkspaceBinding(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if first.ProjectID == second.ProjectID {
		t.Fatal("expected distinct Projects")
	}
	base := time.Date(2026, time.July, 14, 12, 0, 0, 0, time.UTC)
	const count = 52
	type window struct {
		projectID string
		category  projectpb.SessionCategory
		ids       []string
	}
	var windows []window
	for pi, binding := range []metadata.Binding{first, second} {
		for ci, category := range []sessioncontract.SessionCategory{
			sessioncontract.SessionCategoryMain, sessioncontract.SessionCategorySubagent,
		} {
			categoryWire := projectpb.SessionCategory_SESSION_CATEGORY_MAIN
			if category == sessioncontract.SessionCategorySubagent {
				categoryWire = projectpb.SessionCategory_SESSION_CATEGORY_SUBAGENT
			}
			// Identical recency within pairs exercises the ID tiebreaker.
			ids := make([]string, count)
			for i := range count {
				id := fmt.Sprintf("00000000-0000-4000-8000-%012d", 1000*(pi+1)+100*(ci+1)+i)
				ids[count-1-i] = id
				updated := base.Add(time.Duration(i/2) * time.Minute)
				err := app.MetadataStore().ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{
					SessionDir: filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions", id),
					Meta: session.Meta{
						SessionID: id, Name: &id, Category: &category,
						WorkspaceRoot:      binding.CanonicalRoot,
						WorkspaceContainer: filepath.Base(binding.CanonicalRoot),
						CreatedAt:          base.Add(-time.Hour), UpdatedAt: updated,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			windows = append(windows, window{binding.ProjectID, categoryWire, ids})
		}
	}
	for _, window := range windows {
		t.Run(window.projectID+"/"+window.category.String(), func(t *testing.T) {
			for _, offset := range []int{0, 50, 52} {
				page, err := app.ProjectViewClient().ListSessionPage(t.Context(), &projectpb.SessionPageRequest{
					ProjectId: window.projectID, Category: window.category, Offset: new(int32(offset)), Limit: new(int32(50)),
				})
				if err != nil {
					t.Fatal(err)
				}
				end := min(offset+50, count)
				if page.ProjectId != window.projectID || page.Category != window.category || len(page.Sessions) != end-offset {
					t.Fatalf("unexpected page scope or size: project=%s category=%s offset=%d rows=%d", page.ProjectId, page.Category, offset, len(page.Sessions))
				}
				if end < count {
					if page.NextOffset == nil || *page.NextOffset != int32(end) {
						t.Fatalf("next offset = %v; want %d", page.NextOffset, end)
					}
				} else if page.NextOffset != nil {
					t.Fatal("unexpected next offset")
				}
				var nonIdle []string
				for i, row := range page.Sessions {
					wantUpdated := base.Add(time.Duration((count-1-offset-i)/2) * time.Minute)
					if row.SessionId != window.ids[offset+i] || row.Category != window.category || !row.UpdatedAt.AsTime().Equal(wantUpdated) {
						t.Fatalf("row at %d: wrong identity/category/recency: %v", offset+i, row)
					}
					if row.Status != projectpb.SessionStatus_SESSION_STATUS_IDLE {
						nonIdle = append(nonIdle, row.SessionId)
					}
					if _, exists := app.bundles.Runtime.runtimeRegistry.RuntimeMainViewSnapshot(row.SessionId); exists {
						t.Fatal("catalog read activated a dormant Runtime")
					}
				}
				if len(nonIdle) > 0 {
					t.Errorf("offset %d: %d dormant Sessions have non-Idle status, first: %s", offset, len(nonIdle), nonIdle[0])
				}
			}
		})
	}
}

// A held actual provider request establishes execution independently of the
// catalog. Explicit retirement after RunPrompt confirms that subsequent reads
// do not rely on a retained idle Runtime.
func TestSessionCatalogRetainsTerminalOutcomeUntilNextExecution(t *testing.T) {
	const category = projectpb.SessionCategory_SESSION_CATEGORY_MAIN
	const idle = projectpb.SessionStatus_SESSION_STATUS_IDLE
	const working = projectpb.SessionStatus_SESSION_STATUS_WORKING
	for _, tc := range []struct {
		name  string
		want  projectpb.SessionStatus
		retry bool
	}{
		{"success", idle, false},
		{"failure", projectpb.SessionStatus_SESSION_STATUS_ERROR, false},
		{"interruption", projectpb.SessionStatus_SESSION_STATUS_STOPPED, false},
		{"retry_then_success", idle, true},
		{"retry_then_failure", projectpb.SessionStatus_SESSION_STATUS_ERROR, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type request struct {
				reply chan int
			}
			requests := make(chan request)
			app, store, client := newRunThinkingSession(t, func(w http.ResponseWriter, r *http.Request) {
				call := request{reply: make(chan int, 1)}
				select {
				case requests <- call:
				case <-r.Context().Done():
					return
				case <-t.Context().Done():
					return
				}
				select {
				case status := <-call.reply:
					if status == http.StatusOK {
						modelstub.WriteCompletedResponseStream(w, "done", 1, 1)
					} else {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(status)
						if status == http.StatusServiceUnavailable {
							_, _ = w.Write([]byte(`{"error":{"message":"unavailable","type":"server_error","code":"server_error"}}`))
						} else {
							_, _ = w.Write([]byte(`{"error":{"message":"invalid request","type":"invalid_request_error","code":"invalid_request"}}`))
						}
					}
				case <-r.Context().Done():
				case <-t.Context().Done():
				}
			})
			id, err := runtimeids.ParseSessionID(store.Meta().SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetName(new("Catalog outcome fixture")); err != nil {
				t.Fatal(err)
			}
			binding, err := app.MetadataStore().ResolveSessionNavigationBinding(t.Context(), id.String())
			if err != nil {
				t.Fatal(err)
			}
			projectID := binding.ProjectId
			control := createCoreSettingsSession(t, app, app.Config(), projectID)
			if err := control.SetName(new("Catalog control")); err != nil {
				t.Fatal(err)
			}
			registry := app.bundles.Runtime.runtimeRegistry
			assertStatus := func(want projectpb.SessionStatus) {
				t.Helper()
				requireCatalogSessionStatus(t, app, projectID, id.String(), category, want)
				requireCatalogSessionStatus(t, app, projectID, control.Meta().SessionID, category, idle)
			}
			assertRetired := func() {
				t.Helper()
				testsetup.RequireUntil(t, time.Now().Add(5*time.Second), time.Millisecond, func() bool {
					_, exists := registry.RuntimeMainViewSnapshot(id.String())
					return !exists
				}, "headless Runtime did not release its live MainView")
			}
			retire := func() {
				t.Helper()
				authority := app.bundles.Runtime.runtimeAuthority
				testsetup.RequireUntil(t, time.Now().Add(5*time.Second), time.Millisecond, func() bool {
					retired, retireErr := authority.RetireIdleRuntime(t.Context(), id.String())
					if retireErr != nil {
						t.Fatal(retireErr)
					}
					return retired
				}, "idle Runtime was not eligible for retirement")
				assertRetired()
			}
			assertStatus(idle)
			assertRetired()
			start := func() (request, <-chan error) {
				t.Helper()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				t.Cleanup(cancel)
				req := requestfixture.RunPrompt(t, serverapi.RunPromptRequest{
					Intent: serverapi.OpenExistingSessionLaunchIntent(id), Prompt: "complete this work",
				})
				done := make(chan error, 1)
				go func() {
					_, runErr := client.RunPrompt(ctx, req, nil)
					done <- runErr
				}()
				select {
				case call := <-requests:
					return call, done
				case runErr := <-done:
					t.Fatalf("RunPrompt returned before reaching provider: %v", runErr)
				case <-ctx.Done():
					t.Fatal("RunPrompt did not reach provider")
				}
				return request{}, done
			}
			awaitResult := func(done <-chan error, failed bool) {
				t.Helper()
				select {
				case runErr := <-done:
					if (runErr != nil) != failed {
						t.Fatalf("RunPrompt result = %v, want failure=%v", runErr, failed)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("RunPrompt did not reach terminal result")
				}
			}
			stop := func(want runtimepb.LiveStopStatus) {
				t.Helper()
				response, err := app.RuntimeLiveControlClient().LiveStop(t.Context(), &runtimepb.LiveStopRequest{
					SessionId: protoapi.SessionSelectorToProto(id),
				})
				if err != nil || response.GetStatus() != want {
					t.Fatalf("LiveStop = %v, %v; want %v", response, err, want)
				}
			}

			call, done := start()
			assertStatus(working)
			if tc.retry {
				call.reply <- http.StatusServiceUnavailable
				select {
				case call = <-requests:
				case runErr := <-done:
					t.Fatalf("execution ended before retry reached provider: %v", runErr)
				case <-time.After(10 * time.Second):
					t.Fatal("provider retry did not execute")
				}
				assertStatus(working)
			}
			switch tc.want {
			case projectpb.SessionStatus_SESSION_STATUS_STOPPED:
				stop(runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED)
			case projectpb.SessionStatus_SESSION_STATUS_ERROR:
				call.reply <- http.StatusBadRequest
			default:
				call.reply <- http.StatusOK
			}
			awaitResult(done, tc.want != idle)
			assertStatus(tc.want)

			assertCatalogStatusThroughMaintenance(t, app, projectID, id.String(), tc.want)

			retire()
			assertStatus(tc.want)

			// Neither a read of an existing Chat nor an idle Stop is execution.
			_, err = app.SessionViewClient().GetSessionMainView(t.Context(), &sessionpb.MainViewRequest{
				SessionId: protoapi.SessionSelectorToProto(id),
			})
			if err != nil {
				t.Fatal(err)
			}
			stop(runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_IDLE)
			assertStatus(tc.want)
			assertRetired()

			// Rejected manual compaction of this short conversation cannot
			// clear a previous result in the absence of actual execution.
			if tc.want != idle {
				rejected, err := app.ChatMutationClient().Compact(t.Context(), &chatpb.CompactRequest{
					Target:     chatCommandTarget(id.String()),
					Invocation: &chatpb.CompactionInvocation{Token: "/compact"},
				})
				if err != nil || rejected.GetNotAccepted().GetTooSoon() == nil {
					t.Fatalf("expected ineligible compaction: %v, %v", rejected, err)
				}
				assertStatus(tc.want)
			}

			call, done = start()
			assertStatus(working)
			call.reply <- http.StatusOK
			awaitResult(done, false)
			retire()
			assertStatus(idle)
		})
	}
}

func TestSessionCatalogWorkingDuringUserShell(t *testing.T) {
	app, store, _ := newRunThinkingSession(t, nil)
	if err := store.SetName(new("User shell fixture")); err != nil {
		t.Fatal(err)
	}
	id := store.Meta().SessionID
	binding, err := app.MetadataStore().ResolveSessionNavigationBinding(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(store.Meta().WorkspaceRoot, "shell-started")
	release := filepath.Join(store.Meta().WorkspaceRoot, "shell-release")
	releaseShell := func() {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	defer releaseShell()
	command := serverapi.ShellCommand("touch", started) +
		"; while ! " + serverapi.ShellCommand("test", "-e", release) + "; do sleep 0.01; done"
	result, err := app.ChatMutationClient().Steer(t.Context(), &chatpb.SteerRequest{
		QueueItemId: runtimeids.NewQueueItemID().String(), Target: chatCommandTarget(id),
		Activation: &chatpb.Activation{Input: &chatpb.Activation_Shell{Shell: &chatpb.ShellCommand{Command: command}}},
	})
	if err != nil || result.GetAccepted() == nil {
		t.Fatalf("Shell admission = %v, %v", result, err)
	}
	testsetup.RequireUntil(t, time.Now().Add(5*time.Second), time.Millisecond, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, "accepted Shell did not reach its execution barrier")
	requireCatalogSessionStatus(t, app, binding.ProjectId, id, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_WORKING)
	releaseShell()
	authority := app.bundles.Runtime.runtimeAuthority
	testsetup.RequireUntil(t, time.Now().Add(5*time.Second), time.Millisecond, func() bool {
		retired, err := authority.RetireIdleRuntime(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return retired
	}, "completed Shell Runtime did not retire")
	requireCatalogSessionStatus(t, app, binding.ProjectId, id, projectpb.SessionCategory_SESSION_CATEGORY_MAIN, projectpb.SessionStatus_SESSION_STATUS_IDLE)
}
