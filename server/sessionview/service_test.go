package sessionview

import (
	"context"
	"core/internal/testharness/testsetup"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"core/server/llm"
	"core/server/metadata"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/sessioncontract"
	"core/shared/textutil"
)

type serviceFakeLLM struct {
	responses []llm.Response
}

func (f *serviceFakeLLM) Generate(context.Context, llm.Request, llm.StreamCallbacks) (llm.Response, error) {
	if len(f.responses) == 0 {
		return llm.Response{}, nil
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	return resp, nil
}

func (f *serviceFakeLLM) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true}, nil
}

type serviceBlockingLLM struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

type staticExecutionTargetResolver struct {
	target *worktreepb.SessionExecutionTarget
}

func availableSessionExecutionTarget(workdir string) *worktreepb.SessionExecutionTarget {
	return &worktreepb.SessionExecutionTarget{
		WorkspaceId:           textutil.Value("workspace-id"),
		WorkspaceName:         "workspace",
		WorkspaceRoot:         workdir,
		WorkspaceAvailability: projectpb.ProjectAvailability_PROJECT_AVAILABILITY_AVAILABLE,
		CwdRelpath:            ".",
		EffectiveWorkdir:      workdir,
	}
}

func newDormantMainViewTestService(
	t *testing.T,
	store *session.Store,
	target *worktreepb.SessionExecutionTarget,
) *Service {
	t.Helper()
	settings := config.DefaultOnboardingSettings()
	return NewService(
		newTestSessionResolver(store),
		nil,
		staticExecutionTargetResolver{target: target}, nil,
	).WithChatContextWorkspaceResolver(&sessionChatContextWorkspaceResolver{
		app: testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow),
	})
}

func (r staticExecutionTargetResolver) ResolveSessionExecutionTarget(context.Context, string) (*worktreepb.SessionExecutionTarget, error) {
	return r.target, nil
}

type failingPersistedSessionResolver struct {
	fileRecordSource
	err error
}

func (r failingPersistedSessionResolver) ResolvePersistedSession(context.Context, string) (session.PersistedSessionRecord, error) {
	return session.PersistedSessionRecord{}, r.err
}

func (c *serviceBlockingLLM) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	select {
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	case <-c.release:
		content := "done"
		phase := llm.MessagePhaseFinal
		return llm.Response{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: &content, Phase: &phase},
			Usage:     llm.Usage{WindowTokens: 200000},
		}, nil
	}
}

func (*serviceBlockingLLM) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return llm.ProviderCapabilities{ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true}, nil
}

func TestServiceGetSessionMainViewReturnsCompletedRuntimeProjectionWhileRunIsBlocked(t *testing.T) {
	dir := t.TempDir()
	store := newSessionViewStore(t, dir, "ws", dir)
	started := make(chan struct{})
	release := make(chan struct{})
	client := &serviceBlockingLLM{started: started, release: release}
	fixture := newSessionViewRuntimeFixture(t, store, client)
	svc := NewService(newTestSessionResolver(store), fixture.activity, nil, nil)
	handle := fixture.startUserTurn(t, "run tools")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active run")
	}

	resp, err := svc.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get session main view: %v", err)
	}
	if resp.MainView.Activity.State == runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
		t.Fatalf("expected completed Runtime Main View, got %+v", resp.MainView.Activity)
	}
	close(release)
	if err := handle.Wait(context.Background()); err != nil {
		t.Fatalf("submit user message: %v", err)
	}
}

func TestServiceGetSessionMainViewDoesNotRequireStoreResolutionForLiveRuntime(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	fixture := newSessionViewRuntimeFixture(t, store, &serviceFakeLLM{})
	response, err := NewService(failingPersistedSessionResolver{err: errors.New("store unavailable")}, fixture.activity, nil, nil).
		GetSessionMainView(t.Context(), &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get live main view: %v", err)
	}
	if response.MainView.Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE {
		t.Fatalf("live activity = %+v, want registered idle", response.MainView.Activity)
	}
}

func TestServiceGetSessionMainViewFallsBackToDurableSessionState(t *testing.T) {
	dir := t.TempDir()
	store, parentSessionID := newSessionViewParentAgentChild(t, dir, "ws", dir)
	if err := store.SetName(textutil.Value("incident triage")); err != nil {
		t.Fatalf("set name: %v", err)
	}
	role := "worker"
	if err := store.SetContinuationContext(session.ContinuationContext{AgentRole: &role}); err != nil {
		t.Fatalf("set continuation context: %v", err)
	}
	if _, _, err := store.SetGoal("ship dormant goal", session.GoalActorUser); err != nil {
		t.Fatalf("set goal: %v", err)
	}
	appendSessionViewMessage(t, store, "step-1", session.MessageRoleUser, "hello", nil, nil)
	appendSessionViewMessage(t, store, "step-1", session.MessageRoleAssistant, "final answer", sessionViewMessagePhasePointer(session.MessagePhaseFinal), nil)
	svc := newDormantMainViewTestService(t, store, availableSessionExecutionTarget(dir))
	resp, err := svc.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get session main view: %v", err)
	}
	if err := protoapi.Validate(resp.MainView.Activity); err != nil {
		t.Fatalf("validate dormant session activity: %v", err)
	}
	if resp.MainView.Session.SessionId != store.Meta().SessionID || resp.MainView.Session.GetSessionName() != "incident triage" {
		t.Fatalf("unexpected dormant session view: %+v", resp.MainView.Session)
	}
	if resp.MainView.Session.AgentRole == nil || *resp.MainView.Session.AgentRole != role {
		t.Fatalf("dormant session agent role = %v, want %q", resp.MainView.Session.AgentRole, role)
	}
	if resp.MainView.Status.ParentAgentSessionId == nil || *resp.MainView.Status.ParentAgentSessionId != parentSessionID ||
		resp.MainView.Status.NavigationTargetSessionId == nil || *resp.MainView.Status.NavigationTargetSessionId != parentSessionID {
		t.Fatalf("unexpected dormant status: %+v", resp.MainView.Status)
	}
	if resp.MainView.Status.Goal == nil ||
		resp.MainView.Status.Goal.Goal == nil ||
		resp.MainView.Status.Goal.Goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE ||
		resp.MainView.Status.Goal.Goal.Objective != "ship dormant goal" {
		t.Fatalf("unexpected dormant goal status: %+v", resp.MainView.Status.Goal)
	}
	if resp.MainView.Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE ||
		resp.MainView.Activity.Reviewer != runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE {
		t.Fatalf("dormant activity = %+v, want unavailable", resp.MainView.Activity)
	}
}

func TestServiceGetSessionMainViewProjectsCompleteDormantStateWithoutGoal(t *testing.T) {
	workspaceRoot := t.TempDir()
	executionRoot := t.TempDir()
	store := newSessionViewStore(t, t.TempDir(), "workspace", workspaceRoot)
	if _, err := store.SetUsageState(&session.UsageState{InputTokens: textutil.Value(25_000), ReportedContextTokens: textutil.Value(25_000)}); err != nil {
		t.Fatalf("SetUsageState: %v", err)
	}
	if err := store.SetSessionContextFacts(2, true); err != nil {
		t.Fatalf("SetSessionContextFacts: %v", err)
	}
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.Frequency = "edits"
	settings.ThinkingLevel = "high"
	settings.ModelContextWindow = 100_000
	settings.ContextCompactionThresholdTokens = 75_000
	settings.CompactionMode = config.CompactionModeLocal
	target := availableSessionExecutionTarget(executionRoot)
	service := NewService(
		newTestSessionResolver(store),
		nil,
		staticExecutionTargetResolver{target: target}, nil,
	).WithChatContextWorkspaceResolver(&sessionChatContextWorkspaceResolver{
		app: testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow),
	})

	response, err := service.GetSessionMainView(t.Context(), &sessionpb.MainViewRequest{
		SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}},
	})
	if err != nil {
		t.Fatalf("GetSessionMainView: %v", err)
	}
	if err := protoapi.Validate(response); err != nil {
		t.Fatalf("dormant Main View contract: %v", err)
	}
	status := response.MainView.Status
	if status.ReviewerFrequency != "edits" ||
		status.ThinkingLevel != "high" ||
		status.CompactionMode != string(config.CompactionModeLocal) {
		t.Fatalf("dormant status settings = %+v", status)
	}
	if status.ContextUsage.UsedTokens != 25_000 ||
		status.ContextUsage.WindowTokens != 100_000 ||
		status.CompactionCount != 2 {
		t.Fatalf("dormant Context status = %+v", status)
	}
	if status.Goal == nil || status.Goal.Goal != nil ||
		status.Goal.Availability == nil ||
		*status.Goal.Availability != runtimepb.GoalAvailability_GOAL_AVAILABILITY_AVAILABLE {
		t.Fatalf("dormant no-Goal projection = %+v", status.Goal)
	}
	if response.MainView.Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
		t.Fatalf("dormant activity = %+v, want unavailable", response.MainView.Activity)
	}
	if response.MainView.Session.ExecutionTarget != target {
		t.Fatalf("execution target = %+v, want %+v", response.MainView.Session.ExecutionTarget, target)
	}
}

func TestServiceGetSessionMainViewIncludesExecutionTarget(t *testing.T) {
	dir := t.TempDir()
	store := newSessionViewStore(t, dir, "ws", dir)
	target := &worktreepb.SessionExecutionTarget{
		WorkspaceId:           textutil.Value("workspace-1"),
		WorkspaceName:         "workspace",
		WorkspaceAvailability: projectpb.ProjectAvailability_PROJECT_AVAILABILITY_AVAILABLE,
		WorkspaceRoot:         dir,
		CwdRelpath:            ".",
		EffectiveWorkdir:      dir,
	}
	svc := newDormantMainViewTestService(t, store, target)

	resp, err := svc.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get session main view: %v", err)
	}
	if resp.MainView.Session.ExecutionTarget.GetWorkspaceId() != "workspace-1" {
		t.Fatalf("workspace id = %q, want workspace-1", resp.MainView.Session.ExecutionTarget.GetWorkspaceId())
	}
	if resp.MainView.Session.ExecutionTarget.EffectiveWorkdir != dir {
		t.Fatalf("effective workdir = %q, want %q", resp.MainView.Session.ExecutionTarget.EffectiveWorkdir, dir)
	}
}

func TestServiceRequiresSessionStoreResolverForDormantReads(t *testing.T) {
	svc := NewService(nil, nil, nil, nil)

	if _, err := svc.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: "33333333-3333-4333-8333-333333333333"}}}); err == nil || !errors.Is(err, session.ErrPersistedSessionResolverRequired) {
		t.Fatalf("expected explicit persisted Session resolver error for main view, got %v", err)
	}
}

func TestServiceWithCacheWarningModeChangesSubsequentDormantReads(t *testing.T) {
	dir := t.TempDir()
	store := newSessionViewStore(t, dir, "ws", dir)
	appendSessionViewRecord(t, store, "step-1", session.CacheWarningRecord{
		Scope:  session.CacheScopeConversation,
		Reason: session.CacheWarningReasonNonPostfix,
	})
	svc := newDormantMainViewTestService(t, store, availableSessionExecutionTarget(dir))

	firstResponse, err := svc.GetSessionTranscriptPage(context.Background(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get dormant transcript page default: %v", err)
	}
	if len(firstResponse.Transcript.Entries) != 1 {
		t.Fatalf("default transcript entries = %d, want 1", len(firstResponse.Transcript.Entries))
	}
	if got := firstResponse.Transcript.Entries[0].Visibility; got != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL {
		t.Fatalf("default cache warning visibility = %q, want %q", got, transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL)
	}

	svc.WithCacheWarningMode(config.CacheWarningModeVerbose)
	secondResponse, err := svc.GetSessionTranscriptPage(context.Background(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get dormant transcript page verbose: %v", err)
	}
	if len(secondResponse.Transcript.Entries) != 1 {
		t.Fatalf("verbose transcript entries = %d, want 1", len(secondResponse.Transcript.Entries))
	}
	if got := secondResponse.Transcript.Entries[0].Visibility; got != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING {
		t.Fatalf("verbose cache warning visibility = %q, want %q", got, transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING)
	}
}

func TestServiceSessionTranscriptPageObservesRevisionAdvance(t *testing.T) {
	for _, fixture := range []struct {
		name string
		open func(testing.TB, string) *metadata.Store
	}{
		{"file", testsetup.OpenStore},
		{"memory", testsetup.OpenMemoryRecordStore},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			testSessionTranscriptPageObservesRevisionAdvance(t, fixture.open)
		})
	}
}

func testSessionTranscriptPageObservesRevisionAdvance(t *testing.T, open func(testing.TB, string) *metadata.Store) {
	t.Helper()
	dir := t.TempDir()
	persistence := open(t, dir)
	testsetup.ProjectForWorkspace(t, persistence, dir)

	store, err := session.Create(dir, "ws", dir, sessioncontract.SessionCategoryMain, persistence.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	appendSessionViewMessage(t, store, "11111111-1111-4111-8111-111111111111", session.MessageRoleAssistant, "line 0", sessionViewMessagePhasePointer(session.MessagePhaseFinal), nil)
	svc := NewService(persistence, nil, staticExecutionTargetResolver{target: availableSessionExecutionTarget(dir)}, persistence)

	firstResponse, err := svc.GetSessionTranscriptPage(context.Background(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get first transcript page: %v", err)
	}
	if got := len(firstResponse.Transcript.Entries); got != 1 {
		t.Fatalf("first entry count = %d, want 1", got)
	}

	appendSessionViewMessage(t, store, "22222222-2222-4222-8222-222222222222", session.MessageRoleAssistant, "line 1", sessionViewMessagePhasePointer(session.MessagePhaseFinal), nil)
	secondResponse, err := svc.GetSessionTranscriptPage(context.Background(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get second transcript page: %v", err)
	}
	if got := len(secondResponse.Transcript.Entries); got != 2 {
		t.Fatalf("updated entry count = %d, want 2", got)
	}
}

func TestServiceDormantHistoryReplacementStartsNewTranscriptSegment(t *testing.T) {
	dir := t.TempDir()
	store := newSessionViewStore(t, dir, "ws", dir)
	appendSessionViewMessage(t, store, "step-1", session.MessageRoleUser, "u1", nil, nil)
	appendSessionViewMessage(t, store, "step-1", session.MessageRoleAssistant, "rolled back final", sessionViewMessagePhasePointer(session.MessagePhaseFinal), nil)
	appendSessionViewMessage(t, store, "step-1", session.MessageRoleUser, "u2", nil, nil)
	appendSessionViewHistoryReplacement(t, store, "step-1", session.HistoryReplacementRecord{
		Engine: "local",
		Mode:   session.CompactionModeAuto,
	})

	svc := newDormantMainViewTestService(t, store, availableSessionExecutionTarget(dir))

	response, err := svc.GetSessionTranscriptPage(context.Background(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get session transcript page: %v", err)
	}
	if len(response.Transcript.Entries) != 0 {
		t.Fatalf("entry count = %d, want empty active segment", len(response.Transcript.Entries))
	}
}

func TestServiceSessionTranscriptPageKeepsDormantPersistedCompactionSummaryAndCarryover(t *testing.T) {
	const savedCarryover = "Last user message before handoff\n\ncarry this forward"
	dir := t.TempDir()
	store := newSessionViewStore(t, dir, "ws", dir)
	appendSessionViewMessage(t, store, "11111111-1111-4111-8111-111111111111", session.MessageRoleUser, "before compaction", nil, nil)
	appendSessionViewHistoryReplacement(t, store, "11111111-1111-4111-8111-111111111111", session.HistoryReplacementRecord{
		Engine: "local",
		Mode:   session.CompactionModeManual,
	})
	appendSessionViewRecord(t, store, "11111111-1111-4111-8111-111111111111", session.LocalEntryRecord{
		Visibility: session.EntryVisibilityAuto,
		Role:       "compaction_summary",
		Text:       sessionViewStringPointer("condensed summary"),
	})
	appendSessionViewMessage(t, store, "11111111-1111-4111-8111-111111111111", session.MessageRoleDeveloper, savedCarryover, nil, sessionViewMessageTypePointer(session.MessageTypeCompactionPreservedUserMessage))
	svc := newDormantMainViewTestService(t, store, availableSessionExecutionTarget(dir))

	response, err := svc.GetSessionTranscriptPage(context.Background(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get session transcript page: %v", err)
	}
	entries := response.Transcript.Entries
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (%+v)", len(entries), entries)
	}
	if notice := entries[0].GetNotice(); notice == nil || notice.GetDiagnostic() == nil || notice.GetDiagnostic().GetCode() != "compaction_summary" || notice.GetDiagnostic().GetDetail() != "condensed summary" {
		t.Fatalf("expected persisted compaction summary entry, got %+v", entries[0])
	}
	notice := entries[1].GetNotice()
	if notice.GetMessageType() != transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_COMPACTION_PRESERVED_USER_MESSAGE ||
		notice.GetReason() != transcriptpb.NoticeReason_NOTICE_REASON_RUNTIME_DIAGNOSTIC ||
		notice.GetDiagnostic().GetDetail() != savedCarryover ||
		entries[1].Visibility != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL {
		t.Fatalf("expected legacy compaction-preserved user entry, got %+v", entries[1])
	}
}

func TestServiceDormantReadsDoNotMutatePersistedEvents(t *testing.T) {
	dir := t.TempDir()
	store := newSessionViewStore(t, dir, "ws", dir)
	const stepID = "11111111-1111-4111-8111-111111111111"
	appendSessionViewMessage(t, store, stepID, session.MessageRoleUser, "hello", nil, nil)

	eventsPath := filepath.Join(store.Dir(), "events.jsonl")
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	beforeSequence, err := eventLog.Revision()
	if err != nil {
		t.Fatalf("read event-log revision before: %v", err)
	}
	beforeEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read events file before: %v", err)
	}

	svc := newDormantMainViewTestService(t, store, availableSessionExecutionTarget(dir))
	resp, err := svc.GetSessionMainView(context.Background(), &sessionpb.MainViewRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}})
	if err != nil {
		t.Fatalf("get session main view: %v", err)
	}
	if resp.MainView.Activity.State != runtimepb.ActivityState_RUNTIME_ACTIVITY_UNAVAILABLE {
		t.Fatalf("dormant activity = %+v, want unavailable", resp.MainView.Activity)
	}
	if _, err := svc.GetSessionTranscriptPage(t.Context(), &transcriptpb.PageRequest{SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}}); err != nil {
		t.Fatalf("get session transcript page: %v", err)
	}

	afterEvents, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("read events file after: %v", err)
	}
	if string(beforeEvents) != string(afterEvents) {
		t.Fatalf("events file mutated during read\nbefore=%s\nafter=%s", string(beforeEvents), string(afterEvents))
	}
	afterSequence, err := eventLog.Revision()
	if err != nil {
		t.Fatalf("read event-log revision after: %v", err)
	}
	if afterSequence != beforeSequence {
		t.Fatalf("event-log revision mutated during read: got %d want %d", afterSequence, beforeSequence)
	}
}
