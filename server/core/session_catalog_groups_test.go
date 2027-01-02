package core

import (
	"context"
	"core/internal/testharness/httpclient"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/server/authmanager"
	serverbootstrap "core/server/bootstrap"
	"core/server/launch"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimeactivity"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/transport"
	"core/shared/apicontract"
	remoteclient "core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	settingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/protocol"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/workflowcontract"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	catalogAttention = projectpb.SessionGroup_SESSION_GROUP_NEEDS_ATTENTION
	catalogActive    = projectpb.SessionGroup_SESSION_GROUP_ACTIVE
	catalogInactive  = projectpb.SessionGroup_SESSION_GROUP_INACTIVE
	catalogMain      = projectpb.SessionCategory_SESSION_CATEGORY_MAIN
	catalogSubagent  = projectpb.SessionCategory_SESSION_CATEGORY_SUBAGENT
	catalogIdle      = runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE
	catalogRunning   = runtimepb.ActivityState_RUNTIME_ACTIVITY_RUNNING
	catalogWaiting   = runtimepb.ActivityState_RUNTIME_ACTIVITY_AWAITING_PROMPT
)

type catalogFixture struct {
	app     *Core
	binding metadata.Binding
	factory runtimewire.RuntimeClientFactory
}

func newCatalogFixture(t *testing.T, factory runtimewire.RuntimeClientFactory) catalogFixture {
	t.Helper()
	resolved, err := serverbootstrap.ResolveConfig(serverbootstrap.Request{
		WorkspaceRoot: t.TempDir(),
		LoadOptions:   config.LoadOptions{ConfigRoot: t.TempDir()},
	})
	if err != nil {
		t.Fatal(err)
	}
	store := testsetup.OpenStore(t, resolved.Config.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, store, resolved.Config.WorkspaceRoot)
	return catalogFixture{
		app:     newCoreTestAppWithOptions(t, resolved.Config, auth.EmptyState(), Options{MetadataStore: store, RuntimeClientFactory: factory}),
		binding: binding,
		factory: factory,
	}
}

func (f catalogFixture) seed(t *testing.T, binding metadata.Binding, category projectpb.SessionCategory, at time.Time, visible bool) string {
	t.Helper()
	id := runtimeids.NewSessionID().String()
	cat := protoapi.SessionCategoryFromProto(category)
	meta := session.Meta{
		SessionID: id, Category: &cat, WorkspaceRoot: binding.CanonicalRoot,
		WorkspaceContainer: filepath.Base(binding.CanonicalRoot), CreatedAt: at.Add(-time.Hour), UpdatedAt: at,
	}
	if visible {
		meta.Name = &id
	}
	if err := f.app.MetadataStore().ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{
		Meta: meta, SessionDir: filepath.Join(f.app.Config().PersistenceRoot, "projects", binding.ProjectID, "sessions", id),
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f catalogFixture) durable(t *testing.T, category projectpb.SessionCategory) string {
	return f.durableWithVisibility(t, category, true)
}

func (f catalogFixture) durableWithVisibility(t *testing.T, category projectpb.SessionCategory, visible bool) string {
	t.Helper()
	store, err := session.Create(
		filepath.Join(f.app.Config().PersistenceRoot, "projects", f.binding.ProjectID, "sessions"),
		"catalog", f.binding.CanonicalRoot, protoapi.SessionCategoryFromProto(category),
		f.app.MetadataStore().AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatal(err)
	}
	id := store.Meta().SessionID
	if visible {
		if err := store.SetName(&id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EnsureDurable(); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f catalogFixture) registered(t *testing.T, category projectpb.SessionCategory, at time.Time) string {
	t.Helper()
	return f.registeredWithVisibility(t, category, at, true)
}

func (f catalogFixture) registeredWithVisibility(t *testing.T, category projectpb.SessionCategory, at time.Time, visible bool) string {
	t.Helper()
	id := f.durableWithVisibility(t, category, visible)
	workspace := f.binding.CanonicalRoot
	filesystem, err := runtimewire.NewFilesystemContext(workspace, workspace, f.binding.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	cfg := f.app.Config()
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot: workspace, FilesystemContext: filesystem, ClientFactory: f.factory,
			RuntimeSettings: launch.RuntimeSettings{
				ActiveSettings: cfg.Settings, Source: cfg.Source,
				QuestionsEnabled: true,
				EnabledTools:     []toolspec.ID{toolspec.ToolAskQuestion, toolspec.ToolViewImage},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.runtimeAuthority.OpenRuntime(t.Context(), sessionruntime.RuntimeOpenRequest{
		SessionID: requestfixture.SessionID(t, id), Runtime: &plan,
	}); err != nil {
		t.Fatal(err)
	}
	// Freeze the metadata recency independently of the published Runtime activity.
	snapshot, err := f.app.MetadataStore().ResolvePersistedSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Meta.UpdatedAt = at
	snapshot.Meta.CreatedAt = at.Add(-time.Hour)
	if err := f.app.MetadataStore().ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{Meta: *snapshot.Meta, SessionDir: snapshot.SessionDir}); err != nil {
		t.Fatal(err)
	}
	return id
}

func catalogNoModel(t *testing.T) runtimewire.RuntimeClientFactory {
	return func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
		return newChatSettingsBoundaryLLMClient(), nil
	}
}

func (f catalogFixture) publish(id string, state runtimepb.ActivityState) {
	activity := &runtimepb.Activity{State: state, Reviewer: runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE}
	switch state {
	case catalogRunning, catalogWaiting:
		activity.ActiveStep = &runtimepb.ActiveStep{
			StepId:     uuid.NewString(),
			ActiveKind: runtimepb.ActivityActiveKind_RUNTIME_ACTIVITY_ACTIVE_KIND_USER_TURN,
		}
		activity.QueueAccepting = true
	case catalogIdle:
		activity.QueueAccepting = true
	}
	f.app.runtimeRegistry.PublishRuntimeReadModelUpdate(id, &runtimepb.ReadModelUpdate{
		Version: runtimeactivity.NextReadModelVersion(id), Activity: activity,
	})
}

func (f catalogFixture) page(t *testing.T, projectID string, category projectpb.SessionCategory, group *projectpb.SessionGroup, offset, limit *int32) *projectpb.SessionPageSuccess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	page, err := f.app.ProjectViewClient().ListSessionPage(ctx, &projectpb.SessionPageRequest{
		ProjectId: projectID, Category: category, Group: group, Offset: offset, Limit: limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.ProjectId != projectID || page.Category != category {
		t.Errorf("Page scope = %v, want %s/%s", page, projectID, category)
	}
	if err := protoapi.Validate(page); err != nil {
		t.Errorf("invalid Page: %v", err)
	}
	return page
}

func catalogIDs(page *projectpb.SessionPageSuccess) []string {
	ids := make([]string, 0, len(page.Sessions))
	for _, row := range page.Sessions {
		ids = append(ids, row.SessionId)
	}
	return ids
}

func assertCatalogPage(t *testing.T, page *projectpb.SessionPageSuccess, group *projectpb.SessionGroup, present bool, next *int32, ids ...string) {
	t.Helper()
	actual := catalogIDs(page)
	if len(actual) != len(ids) {
		t.Errorf("Page %v returned %d IDs, want %d", group, len(actual), len(ids))
	}
	for index := range min(len(actual), len(ids)) {
		if actual[index] != ids[index] {
			t.Errorf("Page %v ID at %d = %s, want %s", group, index, actual[index], ids[index])
			break
		}
	}
	if !textutil.EqualOptional(page.NextOffset, next) {
		t.Errorf("next offset = %v, want %v", page.NextOffset, next)
	}
	if group == nil {
		if page.GroupInfo != nil {
			t.Errorf("flat Page group info = %v", page.GroupInfo)
		}
		return
	}
	info := page.GroupInfo
	if info == nil || info.Group != *group || info.HasSessions != present {
		t.Errorf("group info = %v, want %s present=%v", info, *group, present)
		return
	}
	if (info.EntryVersion != nil) != (*group == catalogAttention) {
		t.Errorf("group version presence = %v for %s", info.EntryVersion, *group)
	}
}

func TestSessionCatalogGroupPageMembershipAndPagination(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	second := testsetup.ProjectForWorkspace(t, f.app.MetadataStore(), t.TempDir())
	// Metadata imports advance recency monotonically; keep these controlled
	// timestamps above the creation times assigned by the live Runtime.
	base := time.Now().UTC().Add(24 * time.Hour)
	for _, category := range []projectpb.SessionCategory{catalogMain, catalogSubagent} {
		t.Run(category.String(), func(t *testing.T) {
			pid := f.binding.ProjectID
			var inactive []string
			for i := range 200 {
				inactive = append(inactive, f.seed(t, f.binding, category, base.Add(time.Duration(i/2)*time.Minute), true))
			}
			for i := 0; i < len(inactive); i += 2 {
				slices.Sort(inactive[i : i+2])
			}
			slices.Reverse(inactive)
			idle := f.registered(t, category, base.Add(-time.Minute))
			inactive = append(inactive, idle)
			active := f.registered(t, category, base.Add(-2*time.Minute))
			waiting := f.registered(t, category, base.Add(-3*time.Minute))
			f.publish(active, catalogRunning)
			f.publish(waiting, catalogWaiting)
			foreign := f.seed(t, second, category, base.Add(time.Hour*100), true)
			f.seed(t, f.binding, category, base.Add(time.Hour*100), false)

			for group, id := range map[projectpb.SessionGroup]string{catalogAttention: waiting, catalogActive: active} {
				assertCatalogPage(t, f.page(t, pid, category, &group, nil, proto.Int32(50)), &group, true, nil, id)
				assertCatalogPage(t, f.page(t, pid, category, &group, proto.Int32(1), proto.Int32(50)), &group, true, nil)
			}
			group := catalogInactive
			for _, tc := range []struct {
				offset, limit, end int
				next               *int32
			}{
				{0, 1, 1, proto.Int32(1)}, {0, 50, 50, proto.Int32(50)}, {0, 100, 100, proto.Int32(100)},
				{50, 50, 100, proto.Int32(100)}, {200, 50, 201, nil}, {201, 50, 201, nil},
			} {
				assertCatalogPage(t, f.page(t, pid, category, &group, proto.Int32(int32(tc.offset)), proto.Int32(int32(tc.limit))), &group, true, tc.next, inactive[tc.offset:tc.end]...)
			}
			assertCatalogPage(t, f.page(t, pid, category, &group, nil, nil), &group, true, proto.Int32(100), inactive[:100]...)
			flat := append(slices.Clone(inactive), active, waiting)
			assertCatalogPage(t, f.page(t, pid, category, nil, nil, nil), nil, true, proto.Int32(100), flat[:100]...)
			assertCatalogPage(t, f.page(t, pid, category, nil, proto.Int32(200), proto.Int32(100)), nil, true, nil, flat[200:]...)
			assertCatalogPage(t, f.page(t, second.ProjectID, category, &group, nil, nil), &group, true, nil, foreign)
			for _, group := range []projectpb.SessionGroup{catalogActive, catalogAttention} {
				assertCatalogPage(t, f.page(t, second.ProjectID, category, &group, nil, nil), &group, false, nil)
			}
		})
	}
}

func (f catalogFixture) subscribe(t *testing.T) apicontract.WorkflowEventSubscription {
	t.Helper()
	sub, err := f.app.WorkflowClient().SubscribeWorkflowProject(t.Context(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	return sub
}

func nextCatalogEvent(t *testing.T, sub apicontract.WorkflowEventSubscription, entryOnly bool) *pb.ProjectEvent {
	t.Helper()
	event, err := readCatalogEvent(t.Context(), sub, entryOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err := protoapi.Validate(event); err != nil {
		t.Errorf("invalid event: %v", err)
	}
	return event
}

func readCatalogEvent(ctx context.Context, sub apicontract.WorkflowEventSubscription, entryOnly bool) (*pb.ProjectEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		event, err := sub.Next(ctx)
		if err != nil {
			return nil, err
		}
		if event.Resource == pb.ProjectEventResource_WORKFLOW_PROJECT_EVENT_RESOURCE_SESSION_CATALOG && (!entryOnly || event.SessionGroupEntry != nil) {
			return event, nil
		}
	}
}

func TestSessionCatalogGroupLifecyclePublishedStartingRunningWaitingAndClosing(t *testing.T) {
	for _, category := range []projectpb.SessionCategory{catalogMain, catalogSubagent} {
		t.Run(category.String(), func(t *testing.T) {
			checkCatalogGroupLifecycle(t, category)
		})
	}
}

func checkCatalogGroupLifecycle(t *testing.T, category projectpb.SessionCategory) {
	t.Helper()
	f := newCatalogFixture(t, catalogNoModel(t))
	id := f.registered(t, category, time.Now())
	sub := f.subscribe(t)
	for _, tc := range []struct {
		state runtimepb.ActivityState
		group projectpb.SessionGroup
	}{
		{runtimepb.ActivityState_RUNTIME_ACTIVITY_STARTING, catalogActive},
		{catalogRunning, catalogActive},
		{catalogWaiting, catalogAttention},
		{catalogRunning, catalogActive},
		{catalogWaiting, catalogAttention},
		{runtimepb.ActivityState_RUNTIME_ACTIVITY_DRAINING, catalogActive},
		{runtimepb.ActivityState_RUNTIME_ACTIVITY_CLOSING, catalogActive},
		{catalogIdle, catalogInactive},
	} {
		t.Run(tc.state.String(), func(t *testing.T) {
			f.publish(id, tc.state)
			for _, group := range []projectpb.SessionGroup{catalogAttention, catalogActive, catalogInactive} {
				var ids []string
				if group == tc.group {
					ids = []string{id}
				}
				assertCatalogPage(t, f.page(t, f.binding.ProjectID, category, &group, nil, nil), &group, len(ids) > 0, nil, ids...)
			}
		})
	}
	for _, group := range []projectpb.SessionGroup{catalogActive, catalogAttention, catalogActive, catalogAttention, catalogActive, catalogInactive} {
		event := nextCatalogEvent(t, sub, true)
		if event.GetProjectId() != f.binding.ProjectID || event.SessionGroupEntry.GetCategory() != category || event.SessionGroupEntry.GetGroup() != group {
			t.Errorf("catalog transition = %v; want category %v and group %v", event, category, group)
		}
	}
}

func catalogVersion(t *testing.T, page *projectpb.SessionPageSuccess) *projectpb.SessionGroupEntryVersion {
	t.Helper()
	version := page.GetGroupInfo().GetEntryVersion()
	if version == nil {
		t.Fatal("Needs Attention Page omitted its entry version")
	}
	if err := protoapi.Validate(version); err != nil {
		t.Fatal(err)
	}
	return version
}

func TestSessionCatalogGroupEntryVersionBeforeSubscription(t *testing.T) {
	var previousPublisher *string
	for _, replace := range []bool{false, true} {
		name := "control"
		if replace {
			name = "entry outside retained window"
		}
		t.Run(name, func(t *testing.T) {
			f := newCatalogFixture(t, catalogNoModel(t))
			pid := f.binding.ProjectID
			attention := catalogAttention
			readVersion := func(category projectpb.SessionCategory) *projectpb.SessionGroupEntryVersion {
				return catalogVersion(t, f.page(t, pid, category, &attention, nil, proto.Int32(50)))
			}
			initial := f.page(t, pid, catalogMain, &attention, nil, nil)
			initialVersion := initial.GetGroupInfo().GetEntryVersion()
			if initialVersion == nil || initialVersion.Entries != 0 {
				t.Errorf("initial entry version = %v, want zero published entries", initialVersion)
			}
			if initialVersion != nil {
				if previousPublisher != nil && *previousPublisher == initialVersion.PublisherId {
					t.Errorf("new Core reused publisher identity %s", initialVersion.PublisherId)
				}
				previousPublisher = &initialVersion.PublisherId
			}

			base := time.Now().UTC().Add(24 * time.Hour)
			oldWaiting := f.registered(t, catalogMain, base.Add(-2*time.Hour))
			oldIdle := f.registered(t, catalogMain, base.Add(-time.Hour))
			f.publish(oldWaiting, catalogWaiting)
			var waitingByRecency []string
			for i := range 50 {
				id := f.registered(t, catalogMain, base.Add(time.Duration(i)*time.Minute))
				f.publish(id, catalogWaiting)
				waitingByRecency = append(waitingByRecency, id)
			}
			slices.Reverse(waitingByRecency)
			for i := range 200 {
				f.seed(t, f.binding, catalogMain, base.Add(time.Duration(i)*time.Minute), true)
			}
			groups := []projectpb.SessionGroup{catalogAttention, catalogActive, catalogInactive}
			readWindows := func() []*projectpb.SessionPageSuccess {
				var windows []*projectpb.SessionPageSuccess
				for _, group := range groups {
					windows = append(windows, f.page(t, pid, catalogMain, &group, nil, proto.Int32(50)))
				}
				return windows
			}
			before := readWindows()
			assertCatalogPage(t, before[0], &attention, true, proto.Int32(50), waitingByRecency...)
			for i, window := range before {
				wantPresent := groups[i] != catalogActive
				wantCount := 50
				if !wantPresent {
					wantCount = 0
				}
				if len(window.Sessions) != wantCount || window.GetGroupInfo().GetGroup() != groups[i] ||
					window.GetGroupInfo().GetHasSessions() != wantPresent || (wantPresent && window.GetNextOffset() != 50) {
					t.Errorf("initial window for %s: rows=%d, group info=%v, next offset=%v", groups[i], len(window.Sessions), window.GroupInfo, window.NextOffset)
				}
			}
			beforeVersion := before[0].GetGroupInfo().GetEntryVersion()
			if beforeVersion == nil {
				t.Error("Needs Attention Page omitted its initial version")
			}
			if len(before[0].Sessions) != 50 || slices.Contains(catalogIDs(before[0]), oldWaiting) || slices.Contains(catalogIDs(before[2]), oldIdle) {
				t.Error("old Sessions unexpectedly appeared in the first windows")
			}
			// The broker has no subscriber yet. The first pages and their
			// lookahead are identical across this replacement.
			if replace {
				f.publish(oldWaiting, catalogIdle)
				f.publish(oldIdle, catalogWaiting)
			}
			sub := f.subscribe(t)
			after := readWindows()
			assertCatalogPage(t, after[0], &attention, true, proto.Int32(50), waitingByRecency...)
			for i, window := range after {
				expected := proto.Clone(before[i]).(*projectpb.SessionPageSuccess)
				if i == 0 && expected.GroupInfo != nil {
					expected.GroupInfo.EntryVersion = window.GetGroupInfo().GetEntryVersion()
				}
				if !proto.Equal(expected, window) {
					t.Errorf("%s first window changed when replacing excluded rows", groups[i])
				}
			}
			afterVersion := after[0].GetGroupInfo().GetEntryVersion()
			if beforeVersion != nil && afterVersion != nil {
				want := beforeVersion.Entries
				if replace {
					want++
				}
				if beforeVersion.PublisherId != afterVersion.PublisherId || afterVersion.Entries != want {
					t.Errorf("entry version after open = %v; want publisher %s, entries %d", afterVersion, beforeVersion.PublisherId, want)
				}
				if initialVersion != nil && (initialVersion.PublisherId != beforeVersion.PublisherId || beforeVersion.Entries != initialVersion.Entries+51) {
					t.Errorf("51 entries before observation: starting %v, ending %v", initialVersion, beforeVersion)
				}
			} else {
				t.Error("Needs Attention Page omitted its entry version across registration")
			}
			// A live entry's version must survive registry -> Store -> broker
			// -> Project observation and equal the following Page's version.
			other := f.registered(t, catalogMain, base.Add(-3*time.Hour))
			f.publish(other, catalogWaiting)
			live := nextCatalogEvent(t, sub, true)
			entry := live.SessionGroupEntry
			if live.GetProjectId() != pid || entry.Category != catalogMain || entry.Group != catalogAttention {
				t.Errorf("live Needs Attention entry = %v", live)
			}
			version := readVersion(catalogMain)
			if !proto.Equal(entry.EntryVersion, version) || afterVersion == nil || version.Entries != afterVersion.Entries+1 {
				t.Errorf("live entry %v, previous Page %v, subsequent Page %v", entry.EntryVersion, afterVersion, version)
			}
			// A repeat and an exit without entry preserve the entry count.
			f.publish(other, catalogWaiting)
			if got := readVersion(catalogMain); !proto.Equal(got, version) {
				t.Errorf("same state changed entry version: %v -> %v", version, got)
			}
			f.publish(other, catalogIdle)
			exit := nextCatalogEvent(t, sub, true)
			if exit.SessionGroupEntry.Group != catalogInactive || exit.SessionGroupEntry.EntryVersion != nil {
				t.Errorf("exit entry = %v", exit)
			}
			if got := readVersion(catalogMain); !proto.Equal(got, version) {
				t.Errorf("exit changed Needs Attention version: %v -> %v", version, got)
			}
			// The other category advances independently.
			beforeSubagent := readVersion(catalogSubagent)
			agent := f.registered(t, catalogSubagent, base)
			f.publish(agent, catalogWaiting)
			entrant := nextCatalogEvent(t, sub, true).SessionGroupEntry
			afterSubagent := readVersion(catalogSubagent)
			if entrant.Category != catalogSubagent || !proto.Equal(entrant.EntryVersion, afterSubagent) || afterSubagent.Entries != beforeSubagent.Entries+1 {
				t.Errorf("subagent entry = %v; page versions %v -> %v", entrant, beforeSubagent, afterSubagent)
			}
			if got := readVersion(catalogMain); !proto.Equal(got, version) {
				t.Errorf("different category advanced main version: %v -> %v", version, got)
			}
			foreignBinding := testsetup.ProjectForWorkspace(t, f.app.MetadataStore(), t.TempDir())
			foreign := catalogFixture{app: f.app, binding: foreignBinding, factory: f.factory}
			foreignID := foreign.registered(t, catalogMain, base)
			foreignBefore := catalogVersion(t, f.page(t, foreignBinding.ProjectID, catalogMain, &attention, nil, nil))
			foreign.publish(foreignID, catalogWaiting)
			foreignAfter := catalogVersion(t, f.page(t, foreignBinding.ProjectID, catalogMain, &attention, nil, nil))
			if foreignAfter.PublisherId != foreignBefore.PublisherId || foreignAfter.Entries != foreignBefore.Entries+1 {
				t.Errorf("foreign project version = %v -> %v", foreignBefore, foreignAfter)
			}
			if got := readVersion(catalogMain); !proto.Equal(got, version) {
				t.Errorf("different project advanced main version: %v -> %v", version, got)
			}
			// The shared stream carries both Projects, each with its own version.
			foreignEvent := nextCatalogEvent(t, sub, true)
			if foreignEvent.GetProjectId() != foreignBinding.ProjectID || !proto.Equal(foreignEvent.SessionGroupEntry.EntryVersion, foreignAfter) {
				t.Fatalf("foreign project observation received wrong event: %v", foreignEvent)
			}
			f.publish(other, catalogWaiting)
			own := nextCatalogEvent(t, sub, true)
			if own.GetProjectId() != pid || own.SessionGroupEntry.Category != catalogMain || own.SessionGroupEntry.Group != catalogAttention {
				t.Errorf("own project observation received wrong event: %v", own)
			}
			version = readVersion(catalogMain)
			f.publish(other, catalogIdle)
			nextCatalogEvent(t, sub, true)
			if err := sub.Close(); err != nil {
				t.Fatal(err)
			}
			sub = f.subscribe(t)
			// The same category's regular settings event carries no entry.
			settings, err := f.app.ChatSettingsClient().ReadChatSettings(t.Context(), &settingspb.ReadRequest{
				Target: &settingspb.ReadRequest_Session{Session: &settingspb.SessionTarget{SessionId: requestfixture.Selector(t, other)}},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.app.ChatSettingsClient().MutateChatSettings(t.Context(), &settingspb.MutationRequest{
				Session:   &settingspb.SessionTarget{SessionId: requestfixture.Selector(t, other)},
				Operation: &settingspb.MutationOperation{Operation: &settingspb.MutationOperation_QuestionsEnabled{QuestionsEnabled: !settings.GetSession().Settings.Questions.Enabled}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if event := nextCatalogEvent(t, sub, false); event.SessionGroupEntry != nil {
				t.Errorf("settings event unexpectedly entered group: %v", event)
			}
			beyond := f.page(t, pid, catalogMain, &attention, proto.Int32(100), proto.Int32(50))
			assertCatalogPage(t, beyond, &attention, true, nil)
			if got := catalogVersion(t, beyond); !proto.Equal(got, version) {
				t.Errorf("offset changed version: %v -> %v", version, got)
			}
		})
	}
}

func TestSessionCatalogGroupMembershipSwapKeepsActiveCardinality(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	pid := f.binding.ProjectID
	base := time.Now().UTC().Add(24 * time.Hour)
	older := f.registered(t, catalogMain, base)
	newer := f.registered(t, catalogMain, base.Add(time.Minute))
	held := f.registered(t, catalogMain, base.Add(2*time.Minute))
	f.publish(older, catalogRunning)
	f.publish(held, catalogRunning)
	group := catalogActive
	assertCatalogPage(t, f.page(t, pid, catalogMain, &group, nil, nil), &group, true, nil, held, older)
	sub := f.subscribe(t)
	f.publish(older, catalogIdle)
	f.publish(newer, catalogRunning)
	// The active population still has two Sessions; only IDs changed.
	// No count-based invalidation can account for this exchange.
	for _, want := range []projectpb.SessionGroup{catalogInactive, catalogActive} {
		event := nextCatalogEvent(t, sub, true)
		if event.GetProjectId() != pid || event.SessionGroupEntry.Category != catalogMain || event.SessionGroupEntry.Group != want {
			t.Errorf("swap event = %v, want group %s", event, want)
		}
	}
	assertCatalogPage(t, f.page(t, pid, catalogMain, &group, nil, nil), &group, true, nil, held, newer)
	group = catalogInactive
	assertCatalogPage(t, f.page(t, pid, catalogMain, &group, nil, nil), &group, true, nil, older)
}

// Group versions belong to the same in-memory Project broker as Page reads.
// A failed or delayed workflow sink must not hold an activity transition.
func TestSessionCatalogGroupEntrySurvivesUnavailableWorkflowSink(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	f.app.runtimeRegistry.WithWorkflowEventPublisher(func(context.Context, workflowcontract.Event) error {
		return context.DeadlineExceeded
	})
	id := f.registered(t, catalogMain, time.Now())
	group := catalogAttention
	version := func() uint64 {
		return catalogVersion(t, f.page(t, f.binding.ProjectID, catalogMain, &group, nil, nil)).Entries
	}
	before := version()
	f.publish(id, catalogWaiting)
	if got := version(); got != before+1 {
		t.Fatalf("entry version after a new pending request = %d, want %d", got, before+1)
	}
}

func TestSessionCatalogGroupDrainPageWhilePublisherHeld(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	id := f.registered(t, catalogMain, time.Now())
	reg := f.app.runtimeRegistry
	published := make(chan string, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var first sync.Once
	reg.WithSessionGroupPublisher(func(ctx context.Context, projectID string, entry workflowcontract.SessionGroupEntry) error {
		first.Do(func() {
			if entry.Category != sessioncontract.SessionCategoryMain || entry.Group != sessioncontract.SessionGroupActive {
				t.Errorf("held drain entry = %+v", entry)
			}
			// Deliver the published event before holding the publisher's
			// return. The reader can now observe the lifecycle boundary.
			published <- projectID
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- f.app.runtimeAuthority.Close(context.Background()) }()
	select {
	case projectID := <-published:
		if projectID != f.binding.ProjectID {
			t.Fatalf("held catalog publication scope: %q", projectID)
		}
	case err := <-done:
		t.Fatalf("Runtime retired before calling catalog publisher: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Runtime drain did not call catalog publisher")
	}
	for _, group := range []projectpb.SessionGroup{catalogActive, catalogInactive} {
		type pageResult struct {
			page *projectpb.SessionPageSuccess
			err  error
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		result := make(chan pageResult, 1)
		go func() {
			page, err := f.app.ProjectViewClient().ListSessionPage(ctx, &projectpb.SessionPageRequest{
				ProjectId: f.binding.ProjectID, Category: catalogMain, Group: &group,
			})
			result <- pageResult{page, err}
		}()
		select {
		case response := <-result:
			if response.err != nil {
				t.Fatal(response.err)
			}
			if group == catalogActive {
				assertCatalogPage(t, response.page, &group, true, nil, id)
			} else {
				assertCatalogPage(t, response.page, &group, false, nil)
			}
		case <-ctx.Done():
			t.Fatal("catalog Page waited for held draining publication")
		}
	}
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Runtime did not retire")
	}
	group := catalogInactive
	assertCatalogPage(t, f.page(t, f.binding.ProjectID, catalogMain, &group, nil, nil), &group, true, nil, id)
	group = catalogActive
	assertCatalogPage(t, f.page(t, f.binding.ProjectID, catalogMain, &group, nil, nil), &group, false, nil)
}

func TestSessionCatalogGroupDrainPublishesEntriesWhileMetadataPoolBusy(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	id := f.registered(t, catalogMain, time.Now())
	sub := f.subscribe(t)

	// A draining Runtime must be able to publish both transitions even
	// when no metadata connection is available to read its Project.
	func() {
		db := f.app.MetadataStore().DB()
		db.SetMaxOpenConns(1)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		done := make(chan error, 1)
		go func() { done <- f.app.runtimeAuthority.Close(ctx) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("Runtime retirement waited for a metadata connection")
		}
	}()
	for _, group := range []projectpb.SessionGroup{catalogActive, catalogInactive} {
		event := nextCatalogEvent(t, sub, true)
		if event.GetProjectId() != f.binding.ProjectID || event.SessionGroupEntry.Category != catalogMain || event.SessionGroupEntry.Group != group {
			t.Errorf("drain Project event = %v, want %s", event, group)
		}
	}
	group := catalogInactive
	assertCatalogPage(t, f.page(t, f.binding.ProjectID, catalogMain, &group, nil, nil), &group, true, nil, id)
	group = catalogActive
	assertCatalogPage(t, f.page(t, f.binding.ProjectID, catalogMain, &group, nil, nil), &group, false, nil)
}

func (f catalogFixture) attentionVersion(t *testing.T, projectID string, category projectpb.SessionCategory, want ...string) uint64 {
	t.Helper()
	group := catalogAttention
	page := f.page(t, projectID, category, &group, nil, nil)
	assertCatalogPage(t, page, &group, len(want) > 0, nil, want...)
	return catalogVersion(t, page).Entries
}

func TestSessionCatalogGroupRebindMovesResidentEntriesBetweenProjects(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	source := f.binding.ProjectID
	target := testsetup.ProjectForWorkspace(t, f.app.MetadataStore(), t.TempDir())
	id := f.registered(t, catalogSubagent, time.Now().UTC())
	sourceBefore := f.attentionVersion(t, source, catalogSubagent)
	targetBefore := f.attentionVersion(t, target.ProjectID, catalogSubagent)
	left := f.subscribe(t)
	joined := f.subscribe(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := f.app.SessionLifecycleClient().RetargetSessionWorkspace(ctx, &sessionlaunchpb.SessionRetargetWorkspaceRequest{
		SessionId: requestfixture.Selector(t, id), WorkspaceRoot: target.CanonicalRoot, ProjectId: &target.ProjectID,
	}); err != nil {
		t.Fatal(err)
	}
	// The initial response may only acknowledge scheduling. Maintenance can
	// enter Active before the move, then return to Inactive in the new scope.
	for {
		event := nextCatalogEvent(t, left, false)
		if event.GetProjectId() == source && event.SessionGroupEntry == nil {
			break
		}
	}
	for {
		event := nextCatalogEvent(t, joined, true)
		if event.GetProjectId() == source {
			continue
		}
		if event.GetProjectId() != target.ProjectID || event.SessionGroupEntry.Category != catalogSubagent {
			t.Fatalf("entry routed outside the target Subagent catalog: %v", event)
		}
		if event.SessionGroupEntry.Group == catalogInactive {
			break
		}
	}
	group := catalogInactive
	assertCatalogPage(t, f.page(t, source, catalogSubagent, &group, nil, nil), &group, false, nil)
	assertCatalogPage(t, f.page(t, target.ProjectID, catalogSubagent, &group, nil, nil), &group, true, nil, id)
	f.publish(id, catalogWaiting)
	if got := f.attentionVersion(t, source, catalogSubagent); got != sourceBefore {
		t.Errorf("source entries after rebind = %d, want %d", got, sourceBefore)
	}
	if got := f.attentionVersion(t, target.ProjectID, catalogSubagent, id); got != targetBefore+1 {
		t.Fatalf("target entries after rebind = %d, want %d", got, targetBefore+1)
	}
	event := nextCatalogEvent(t, joined, true)
	if event.GetProjectId() != target.ProjectID || event.SessionGroupEntry.Category != catalogSubagent || event.SessionGroupEntry.Group != catalogAttention {
		t.Errorf("entry after rebind = %v, want target Subagent Needs Attention", event)
	}
}

func TestSessionCatalogGroupPromotionRoutesResidentEntriesToMain(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	pid := f.binding.ProjectID
	id := f.registered(t, catalogSubagent, time.Now().UTC())
	mainBefore := f.attentionVersion(t, pid, catalogMain)
	f.publish(id, catalogWaiting)
	subagentBefore := f.attentionVersion(t, pid, catalogSubagent, id)
	sub := f.subscribe(t)
	if _, err := f.app.SessionLifecycleClient().Promote(t.Context(), &sessionlaunchpb.SessionPromoteRequest{
		SessionId: requestfixture.Selector(t, id),
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.attentionVersion(t, pid, catalogMain, id); got != mainBefore+1 {
		t.Fatalf("Main entry version after promotion = %d, want %d", got, mainBefore+1)
	}
	snapshot, err := f.app.MetadataStore().ResolvePersistedSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	// A nil category still means Main. Clearing the name must not hide a
	// previously visible Session or announce an additional entry.
	snapshot.Meta.Category = nil
	snapshot.Meta.Name = nil
	if err := f.app.MetadataStore().ImportSessionSnapshot(t.Context(), session.PersistedStoreSnapshot{
		Meta: *snapshot.Meta, SessionDir: snapshot.SessionDir,
	}); err != nil {
		t.Fatal(err)
	}
	f.publish(id, catalogRunning)
	f.publish(id, catalogWaiting)
	if got := f.attentionVersion(t, pid, catalogMain, id); got != mainBefore+2 {
		t.Errorf("Main entry version = %d, want %d", got, mainBefore+2)
	}
	if got := f.attentionVersion(t, pid, catalogSubagent); got != subagentBefore {
		t.Errorf("Subagent entry version = %d, want %d", got, subagentBefore)
	}
	for _, want := range []projectpb.SessionGroup{catalogAttention, catalogActive, catalogAttention} {
		event := nextCatalogEvent(t, sub, true)
		if event.GetProjectId() != pid || event.SessionGroupEntry.Category != catalogMain || event.SessionGroupEntry.Group != want {
			t.Errorf("entry after promotion = %v, want Main %s", event, want)
		}
	}
}

func TestSessionCatalogGroupHiddenRuntimeEntryDoesNotAdvanceVersion(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	pid := f.binding.ProjectID
	at := time.Now().UTC().Add(time.Hour)
	hidden := f.registeredWithVisibility(t, catalogMain, at, false)
	visible := f.registered(t, catalogMain, at.Add(time.Minute))
	flat := f.page(t, pid, catalogMain, nil, nil, nil)
	assertCatalogPage(t, flat, nil, true, nil, visible)
	sub := f.subscribe(t)
	group := catalogAttention
	beforePage := f.page(t, pid, catalogMain, &group, nil, nil)
	before := beforePage.GetGroupInfo().GetEntryVersion()
	f.publish(hidden, catalogWaiting)
	hiddenPage := f.page(t, pid, catalogMain, &group, nil, nil)
	assertCatalogPage(t, hiddenPage, &group, false, nil)
	if before == nil || !proto.Equal(hiddenPage.GetGroupInfo().GetEntryVersion(), before) {
		t.Errorf("hidden runtime changed entry version: %v -> %v", before, hiddenPage.GetGroupInfo().GetEntryVersion())
	}
	f.publish(visible, catalogWaiting)
	after := f.page(t, pid, catalogMain, &group, nil, nil)
	assertCatalogPage(t, after, &group, true, nil, visible)
	event := nextCatalogEvent(t, sub, true)
	version := after.GetGroupInfo().GetEntryVersion()
	if before == nil || version == nil || version.Entries != before.Entries+1 || !proto.Equal(event.SessionGroupEntry.GetEntryVersion(), version) ||
		event.GetProjectId() != pid || event.SessionGroupEntry.Category != catalogMain || event.SessionGroupEntry.Group != catalogAttention {
		t.Errorf("visible event following hidden publication = %v, versions %v -> %v", event, before, version)
	}
}

func TestSessionCatalogGroupRemoteFlatRecency(t *testing.T) {
	f := newCatalogFixture(t, catalogNoModel(t))
	base := time.Now().UTC().Add(time.Hour)
	active := f.registered(t, catalogMain, base)
	attention := f.registered(t, catalogMain, base.Add(time.Minute))
	inactive := f.seed(t, f.binding, catalogMain, base.Add(2*time.Minute), true)
	f.publish(active, catalogRunning)
	f.publish(attention, catalogWaiting)
	gateway, err := transport.NewGateway(f.app, protocol.ServerIdentity{
		ProtocolVersion: protocol.Version, ServerID: uuid.NewString(), PID: os.Getpid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gateway.Close)
	server := httptest.NewServer(gateway.Handler())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := remoteclient.DialRemote(ctx, remoteclient.WebSocketTarget(httpclient.WebSocketURL(t, server.URL)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	page, err := client.ListSessionPage(ctx, &projectpb.SessionPageRequest{
		ProjectId: f.binding.ProjectID, Category: catalogMain, Limit: proto.Int32(50),
	})
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogPage(t, page, nil, true, nil, inactive, attention, active)
}
