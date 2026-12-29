package app

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"core/shared/apicontract"
	"core/shared/protoapi"
	chatpb "core/shared/protoapi/gen/kent/api/chat"
	chatcontextpb "core/shared/protoapi/gen/kent/api/chat_context"
	chatsettingspb "core/shared/protoapi/gen/kent/api/chat_settings"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type runtimeControlFakeClient struct {
	apicontract.ChatMutationService
	apicontract.RuntimeControlService
	apicontract.RuntimeLiveControlService
	apicontract.ChatSettingsService
	apicontract.RuntimePendingWorkService
	status                *runtimepb.Status
	sessionView           *runtimepb.SessionView
	mainView              *runtimepb.MainView
	cachedMainView        *runtimepb.MainView
	hasCachedMainView     bool
	setSessionNameArg     *runtimepb.SessionNameMutation
	goal                  *runtimepb.GoalView
	showGoalCalls         int
	setGoalArg            string
	pauseGoalCalls        int
	resumeGoalCalls       int
	clearGoalCalls        int
	goalCallEvents        *[]string
	appendCalls           int
	feedback              *transcriptpb.ReportOperatorFeedbackRequest
	submitText            string
	submitInput           runtimeinput.Input
	submitRequest         inputAdmissionRequest
	submitCalls           int
	submitResult          string
	interruptCalls        int
	discardQueuedID       string
	discardQueuedCalls    int
	discardQueuedResult   bool
	recordedPromptHistory string
	refreshMainViewCalls  int
	compactGuidance       *string
	err                   error
	appendErr             error
	submitErr             error
	submitDiagnostic      error
	interruptErr          error
	collaborative         bool
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return false }

func (f *runtimeControlFakeClient) MainView() *runtimepb.MainView {
	if f.mainView != nil {
		view := proto.Clone(f.mainView).(*runtimepb.MainView)
		if view.Status == nil {
			view.Status = f.Status()
		}
		if view.Session == nil {
			view.Session = f.SessionView()
		}
		return view
	}
	return &runtimepb.MainView{Status: f.Status(), Session: f.SessionView()}
}
func (f *runtimeControlFakeClient) IsCollaborativeRuntime() bool { return f.collaborative }
func (f *runtimeControlFakeClient) CachedMainView() (*runtimepb.MainView, bool) {
	if f.hasCachedMainView {
		return proto.Clone(f.cachedMainView).(*runtimepb.MainView), true
	}
	return f.MainView(), true
}
func (f *runtimeControlFakeClient) RefreshMainView() (*runtimepb.MainView, error) {
	f.refreshMainViewCalls++
	return f.MainView(), f.err
}
func (f *runtimeControlFakeClient) Status() *runtimepb.Status {
	if f.status == nil {
		return &runtimepb.Status{}
	}
	return proto.Clone(f.status).(*runtimepb.Status)
}
func (f *runtimeControlFakeClient) SessionView() *runtimepb.SessionView {
	if f.sessionView == nil {
		return &runtimepb.SessionView{}
	}
	return proto.Clone(f.sessionView).(*runtimepb.SessionView)
}
func (f *runtimeControlFakeClient) SetSessionName(_ context.Context, request *runtimepb.SetSessionNameRequest) error {
	f.setSessionNameArg = request.Mutation
	return f.err
}
func (f *runtimeControlFakeClient) ReadChatSettings(context.Context, *chatsettingspb.ReadRequest) (*chatsettingspb.ReadSuccess, error) {
	return &chatsettingspb.ReadSuccess{Target: &chatsettingspb.ReadSuccess_Session{Session: &chatsettingspb.SessionSettings{Settings: runtimeControlFakeChatSettings()}}}, f.err
}
func (f *runtimeControlFakeClient) MutateChatSettings(_ context.Context, request *chatsettingspb.MutationRequest) (*chatsettingspb.MutationSuccess, error) {
	operation := request.Operation
	settings := runtimeControlFakeChatSettings()
	switch operation := operation.Operation.(type) {
	case *chatsettingspb.MutationOperation_Thinking:
		settings.SelectedAgent.Thinking = operation.Thinking
		if f.status == nil {
			f.status = &runtimepb.Status{}
		}
		f.status.ThinkingLevel = settings.SelectedAgent.Thinking
	case *chatsettingspb.MutationOperation_Supervisor:
		settings.Supervisor.Value = operation.Supervisor
	case *chatsettingspb.MutationOperation_FastEnabled:
		settings.Fast = &chatsettingspb.Fast{Value: operation.FastEnabled}
	case *chatsettingspb.MutationOperation_QuestionsEnabled:
		settings.Questions.Enabled = operation.QuestionsEnabled
	case *chatsettingspb.MutationOperation_AutoCompactionEnabled:
		settings.AutoCompaction.Stored = operation.AutoCompactionEnabled
		settings.AutoCompaction.Effective = operation.AutoCompactionEnabled
	}
	return &chatsettingspb.MutationSuccess{
		Context:  &chatcontextpb.Context{},
		Result:   &chatsettingspb.MutationResult{Outcome: &chatsettingspb.MutationResult_Applied{Applied: &chatsettingspb.MutationApplied{Changed: true}}},
		Settings: settings}, f.err
}

func runtimeControlFakeChatSettings() *chatsettingspb.Settings {
	return &chatsettingspb.Settings{
		SelectedAgent: &chatsettingspb.AgentSummary{
			Role:     "default",
			Model:    "gpt-6-sol",
			Thinking: "medium"},
		Supervisor: &chatsettingspb.Supervisor{
			Value:    chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_OFF,
			Baseline: chatsettingspb.SupervisorValue_SUPERVISOR_VALUE_AFTER_EDITS},
		Questions: &chatsettingspb.Questions{Enabled: true},
		AutoCompaction: &chatsettingspb.AutoCompaction{
			Stored:    true,
			Effective: true}}
}
func (f *runtimeControlFakeClient) ShowGoal(context.Context, *runtimepb.GoalShowRequest) (*runtimepb.GoalShowSuccess, error) {
	f.showGoalCalls++
	goal := cloneRuntimeGoal(f.goal)
	if goal == nil {
		return &runtimepb.GoalShowSuccess{}, f.err
	}
	return &runtimepb.GoalShowSuccess{Goal: goal.Goal}, f.err
}
func (f *runtimeControlFakeClient) SetGoal(_ context.Context, request *runtimepb.GoalSetRequest) (*runtimepb.GoalSetSuccess, error) {
	objective := request.Objective
	f.setGoalArg = objective
	f.goal = runtimeControlTestGoal(objective, runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE)
	return &runtimepb.GoalSetSuccess{
		Session: &chatpb.ExistingSessionTarget{SessionId: request.Target.GetSession().SessionId.GetSessionId()},
		Outcome: &runtimepb.GoalSetSuccess_Mutation{
			Mutation: &runtimepb.GoalMutationSuccess{
				Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
				Goal: f.goal.Goal,
			},
		},
	}, f.err
}
func (f *runtimeControlFakeClient) PauseGoal(context.Context, *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	f.pauseGoalCalls++
	if f.goalCallEvents != nil {
		*f.goalCallEvents = append(*f.goalCallEvents, "pause-started")
	}
	if f.goal == nil {
		f.goal = runtimeControlTestGoal("objective", runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE)
	}
	f.goal.Goal.Status = runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED
	return &runtimepb.GoalMutationSuccess{
		Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
		Goal: f.goal.Goal}, f.err
}
func (f *runtimeControlFakeClient) ResumeGoal(context.Context, *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	f.resumeGoalCalls++
	if f.goal == nil {
		f.goal = runtimeControlTestGoal("objective", runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE)
	}
	f.goal.Goal.Status = runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE
	return &runtimepb.GoalMutationSuccess{
		Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
		Goal: f.goal.Goal}, f.err
}
func (f *runtimeControlFakeClient) CompleteGoal(context.Context, *runtimepb.GoalMutationRequest) (*runtimepb.GoalMutationSuccess, error) {
	if f.goal == nil {
		f.goal = runtimeControlTestGoal("objective", runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE)
	}
	f.goal.Goal.Status = runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_COMPLETE
	return &runtimepb.GoalMutationSuccess{
		Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
		Goal: f.goal.Goal}, f.err
}
func (f *runtimeControlFakeClient) ClearGoal(context.Context, *runtimepb.GoalClearRequest) (*runtimepb.GoalMutationSuccess, error) {
	f.clearGoalCalls++
	f.goal = nil
	return &runtimepb.GoalMutationSuccess{Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_CLEAR}, f.err
}

func runtimeControlTestGoal(objective string, status runtimepb.GoalStatus) *runtimepb.GoalView {
	now := time.Unix(1, 0)
	return &runtimepb.GoalView{Goal: &runtimepb.Goal{Id: "goal-1",
		Objective: objective,
		Status:    status,
		CreatedAt: timestamppb.New(now),
		UpdatedAt: timestamppb.New(now)}}
}
func (f *runtimeControlFakeClient) ReportOperatorFeedback(_ context.Context, request *transcriptpb.ReportOperatorFeedbackRequest) error {
	f.appendCalls++
	f.feedback = request
	if f.appendErr != nil {
		return f.appendErr
	}
	return f.err
}
func (f *runtimeControlFakeClient) Steer(_ context.Context, req *chatpb.SteerRequest) (*chatpb.InputMutationSuccess, error) {
	f.submitCalls++
	f.submitInput = runtimeinput.Text(req.Activation.GetText())
	if command := req.Activation.GetCommand(); command != nil {
		f.submitInput = runtimeinput.Command(command.CatalogIdentity, command.Arguments)
	}
	if shell := req.Activation.GetShell(); shell != nil {
		f.submitInput = runtimeinput.Shell(shell.Command)
	}
	f.submitRequest = inputAdmissionRequest{
		Input: f.submitInput, Intent: runtimeinput.PendingWorkLaneSteer,
	}
	id, err := runtimeids.QueueItemIDFromProto(req.QueueItemId)
	if err != nil {
		return nil, err
	}
	f.submitRequest.QueueItemID = id
	f.submitText = f.submitInput.CanonicalHistoryText()
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	var diagnostic *chatpb.AcceptedDiagnostic
	if f.submitDiagnostic != nil {
		diagnostic = &chatpb.AcceptedDiagnostic{Detail: &chatpb.AcceptedDiagnostic_PromptHistoryFailure{PromptHistoryFailure: protoapi.InternalFailureToProto(f.submitDiagnostic)}}
	}
	return &chatpb.InputMutationSuccess{Session: &chatpb.ExistingSessionTarget{SessionId: req.Target.GetSession().SessionId.GetSessionId()},
		Outcome: &chatpb.InputMutationSuccess_Accepted{Accepted: &chatpb.InputAccepted{Diagnostic: diagnostic, QueueItem: &chatpb.QueueItemIdentity{Id: id.String()}, Disposition: chatpb.InputAdmissionDisposition_INPUT_ADMISSION_DISPOSITION_STARTED_TURN}}}, f.err
}
func (f *runtimeControlFakeClient) Queue(ctx context.Context, request *chatpb.QueueRequest) (*chatpb.InputMutationSuccess, error) {
	response, err := f.Steer(ctx, &chatpb.SteerRequest{Target: request.Target, Activation: request.Activation, QueueItemId: request.QueueItemId})
	f.submitRequest.Intent = runtimeinput.PendingWorkLaneQueue
	return response, err
}
func (f *runtimeControlFakeClient) Compact(_ context.Context, request *chatpb.CompactRequest) (*chatpb.CompactionMutationSuccess, error) {
	f.compactGuidance = optionalCompactionGuidance(request.Invocation.RawGuidance)
	return &chatpb.CompactionMutationSuccess{Session: &chatpb.ExistingSessionTarget{SessionId: request.Target.GetSession().SessionId.GetSessionId()},
		Outcome: &chatpb.CompactionMutationSuccess_Accepted{Accepted: &chatpb.CompactionAccepted{}}}, f.err
}
func (f *runtimeControlFakeClient) ListPendingWork(context.Context, *runtimepb.ListPendingWorkRequest) (*runtimepb.ListPendingWorkSuccess, error) {
	return &runtimepb.ListPendingWorkSuccess{PendingWork: &runtimepb.PendingWork{}}, f.err
}
func (f *runtimeControlFakeClient) LiveStop(context.Context, *runtimepb.LiveStopRequest) (*runtimepb.LiveStopSuccess, error) {
	f.interruptCalls++
	if f.interruptErr != nil {
		return nil, f.interruptErr
	}
	return &runtimepb.LiveStopSuccess{Status: runtimepb.LiveStopStatus_RUNTIME_LIVE_STOP_STATUS_STOPPED}, f.err
}
func (f *runtimeControlFakeClient) RemovePendingWork(_ context.Context, request *runtimepb.RemovePendingWorkRequest) (*runtimepb.RemovePendingWorkSuccess, error) {
	f.discardQueuedCalls++
	f.discardQueuedID = request.ItemId
	if f.discardQueuedResult {
		return &runtimepb.RemovePendingWorkSuccess{}, nil
	}
	return nil, errors.New("queued item unavailable")
}
func (f *runtimeControlFakeClient) RecordPromptHistory(_ context.Context, request *promptpb.RecordHistoryRequest) error {
	f.recordedPromptHistory = request.Text
	return f.err
}

func TestGoalShowSupersededByMutationDoesNotOverwriteMutationResult(t *testing.T) {
	m := newProjectedClosedUIModel(&runtimeControlFakeClient{})
	m.setKnownSessionTarget(detailTestSessionID)
	m.openGoalOverlay(nil, nil)

	if cmd := m.goalRuntimeCommand(goalRuntimePause, ""); cmd == nil {
		t.Fatal("initial Goal mutation did not start")
	}
	mutationToken := m.goalRuntimePending.token
	if cmd := m.goalRuntimeCommand(goalRuntimeShow, ""); cmd == nil {
		t.Fatal("Goal read did not start")
	}
	showToken := m.goalRuntimeToken
	showMutationSerial := m.goalRuntimeMutationSerial
	if cmd := m.goalRuntimeCommand(goalRuntimePause, ""); cmd != nil {
		t.Fatal("matching Goal mutation did not coalesce")
	}

	paused := &runtimepb.GoalView{
		Goal: &runtimepb.Goal{Id: "goal-1", Objective: "latest", Status: runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED}}
	m.applyGoalRuntimeDone(goalRuntimeDoneMsg{
		token:          mutationToken,
		sessionID:      m.currentRuntimeSessionID(),
		mutationSerial: m.goalRuntimePending.inFlightMutationSerial,
		operation:      goalRuntimePause,
		mutation: &runtimepb.GoalMutationSuccess{
			Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
			Goal: paused.Goal}})
	stale := &runtimepb.GoalView{
		Goal: &runtimepb.Goal{Id: "goal-1", Objective: "stale", Status: runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE}}
	m.applyGoalRuntimeDone(goalRuntimeDoneMsg{
		token:          showToken,
		sessionID:      m.currentRuntimeSessionID(),
		mutationSerial: showMutationSerial,
		operation:      goalRuntimeShow,
		goal:           stale})

	if m.goal.goal == nil ||
		m.goal.goal.Objective != "latest" ||
		m.goal.goal.Status != runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_PAUSED {
		t.Fatalf("Goal projection = %+v, want latest paused mutation result", m.goal.goal)
	}
}

func TestGoalSetSettlesWarningBeforePendingFollowUp(t *testing.T) {
	var events []string
	previousSchedule := scheduleTransientStatusClear
	scheduleTransientStatusClear = func(time.Duration, uint64) tea.Cmd {
		return nil
	}
	t.Cleanup(func() { scheduleTransientStatusClear = previousSchedule })

	client := &runtimeControlFakeClient{goalCallEvents: &events}
	m := newProjectedClosedUIModel(client)
	m.setKnownSessionTarget(detailTestSessionID)
	if cmd := m.goalRuntimeCommand(goalRuntimeSet, "first"); cmd == nil {
		t.Fatal("initial Goal Set did not start")
	}
	pending := m.goalRuntimePending
	mutationSerial := m.goalRuntimeMutationSerial
	if cmd := m.goalRuntimeCommand(goalRuntimePause, ""); cmd != nil {
		t.Fatal("pending follow-up started before the first Goal Set settled")
	}
	setResult := &runtimepb.GoalSetSuccess{
		Outcome: &runtimepb.GoalSetSuccess_Mutation{
			Mutation: &runtimepb.GoalMutationSuccess{
				Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
				Goal: &runtimepb.Goal{
					Id:        "goal-1",
					Objective: "first",
					Status:    runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE,
				},
			},
		},
		Diagnostic: &runtimepb.GoalSetError{
			Code: "internal_failure",
			Detail: &runtimepb.GoalSetError_InternalFailure{
				InternalFailure: &sharedpb.InternalFailureDetails{
					Operation: proto.String("runtime.detach"),
					Cause:     proto.String("release failed"),
				},
			},
		},
	}
	cmd := m.applyGoalRuntimeDone(goalRuntimeDoneMsg{
		token:          pending.token,
		sessionID:      m.currentRuntimeSessionID(),
		mutationSerial: mutationSerial,
		operation:      goalRuntimeSet,
		objective:      "first",
		setResult:      setResult,
	})
	if m.goal.goal == nil || m.goal.goal.Objective != "first" {
		t.Fatalf("committed Goal was not applied before warning: %+v", m.goal.goal)
	}
	if m.transientStatusKind != uiStatusNoticeWarning {
		t.Fatalf("warning status kind = %v, want warning", m.transientStatusKind)
	}
	if cmd == nil || !m.goalRuntimePending.inFlight {
		t.Fatal("follow-up was not admitted before warning settlement")
	}
	events = append(events, "warning-visible")
	if message := cmd(); message == nil {
		t.Fatal("pending Goal follow-up did not start after warning")
	}
	if got, want := strings.Join(events, ","), "warning-visible,pause-started"; got != want {
		t.Fatalf("Goal follow-up order = %q, want %q", got, want)
	}
}

func TestGoalFollowUpRetainsCapturedSessionAndClient(t *testing.T) {
	eventsA := []string{}
	eventsB := []string{}
	clientA := &runtimeControlFakeClient{goalCallEvents: &eventsA}
	clientB := &runtimeControlFakeClient{goalCallEvents: &eventsB}
	m := newProjectedClosedUIModel(clientA)
	m.setKnownSessionTarget(detailTestSessionID)

	setCmd := m.goalRuntimeCommand(goalRuntimeSet, "first")
	if setCmd == nil {
		t.Fatal("initial Goal Set did not start")
	}
	pending := m.goalRuntimePending
	if cmd := m.goalRuntimeCommand(goalRuntimePause, ""); cmd != nil {
		t.Fatal("pending follow-up started before the first Goal Set settled")
	}
	followUp := m.applyGoalRuntimeDone(goalRuntimeDoneMsg{
		token:          pending.token,
		sessionID:      pending.sessionID,
		mutationSerial: pending.inFlightMutationSerial,
		operation:      goalRuntimeSet,
		objective:      pending.inFlightObjective,
		setResult: &runtimepb.GoalSetSuccess{
			Outcome: &runtimepb.GoalSetSuccess_Mutation{
				Mutation: &runtimepb.GoalMutationSuccess{
					Kind: runtimepb.GoalMutationResultKind_GOAL_MUTATION_RESULT_KIND_AUTHORITATIVE_GOAL,
					Goal: &runtimepb.Goal{Id: "goal-1", Objective: "first", Status: runtimepb.GoalStatus_RUNTIME_GOAL_STATUS_ACTIVE},
				},
			},
		},
	})
	if followUp == nil {
		t.Fatal("Goal Set did not return its pending follow-up")
	}
	if !m.goalRuntimePending.inFlight || m.goalRuntimePending.sessionID != detailTestSessionID {
		t.Fatalf("follow-up admission = %+v, want captured session-a request", m.goalRuntimePending)
	}

	m.setKnownSessionTarget(runtimeids.NewSessionID().String())
	m.engine = clientB
	rawMessage := followUp()
	msg, ok := rawMessage.(goalRuntimeDoneMsg)
	if !ok {
		t.Fatalf("follow-up message = %T, want goalRuntimeDoneMsg", rawMessage)
	}
	if msg.sessionID != detailTestSessionID {
		t.Fatalf("follow-up session = %q, want session-a", msg.sessionID)
	}
	if len(eventsA) != 1 || eventsA[0] != "pause-started" {
		t.Fatalf("captured client events = %v, want pause-started", eventsA)
	}
	if len(eventsB) != 0 {
		t.Fatalf("replacement client events = %v, want none", eventsB)
	}
}

func TestRuntimeInterruptNotAcceptedClearsPendingAttempt(t *testing.T) {
	client := &runtimeControlFakeClient{
		interruptErr: serverapi.NewRuntimeCommandNotAcceptedError(errors.New("no active Agent Turn"))}
	m := newProjectedClosedUIModel(client)
	m.setKnownSessionTarget(detailTestSessionID)
	m.setRuntimeActivityBusyForTest(true)
	m.enqueueInput("keep me", runtimeinput.Text("keep me"), runtimeinput.PendingWorkLaneSteer)
	pending := m.injectedQueue[0]

	cmd := m.inputController().interruptBusyRuntime()
	if !m.hasPendingInterrupt() {
		t.Fatal("interrupt attempt was not marked pending")
	}
	done := cmd().(interruptDoneMsg)
	next, _ := m.Update(done)
	updated := next.(*uiModel)

	if updated.hasPendingInterrupt() {
		t.Fatal("not-accepted interrupt remained pending")
	}
	if updated.runtimeMainViewInFlight == nil {
		t.Fatal("failed interrupt did not request authoritative state")
	}
	if len(updated.injectedQueue) != 1 || updated.injectedQueue[0] != pending {
		t.Fatal("not-accepted interrupt changed outstanding admission")
	}
	updated.handleRuntimeMainViewRefreshed(runtimeMainViewRefreshedMsg{
		token: updated.runtimeMainViewToken,
		view: &runtimepb.MainView{
			Status:  &runtimepb.Status{},
			Session: &runtimepb.SessionView{SessionId: detailTestSessionID},
			Activity: &runtimepb.Activity{
				State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
				Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
				QueueAccepting: true,
			},
		},
	})
	if updated.isBusy() || updated.runtimeMainViewInFlight != nil {
		t.Fatal("authoritative idle refresh left the TUI busy")
	}
}

func TestInterruptedHumanInputRestoresServerOrderBeforeComposer(t *testing.T) {
	m := newProjectedClosedUIModel(&runtimeControlFakeClient{})
	firstID := runtimeids.NewQueueItemID()
	secondID := runtimeids.NewQueueItemID()
	m.injectedQueue = []*injectedRuntimeQueueItem{
		{Request: inputAdmissionRequest{QueueItemID: firstID}, Text: "local stale first", State: injectedRuntimeQueueEnqueued},
		{Request: inputAdmissionRequest{QueueItemID: secondID}, Text: "local stale second", State: injectedRuntimeQueueEnqueued}}
	testSetMainInput(m, "composer")

	cmd := m.applyTranscriptHumanInputInterrupted(&transcriptpb.HumanInputInterrupted{
		Items: []*transcriptpb.InterruptedHumanInputItem{
			{QueueItemId: firstID.String(), Text: "  server first  "},
			{QueueItemId: secondID.String(), Text: "server second\nline"}}})
	if cmd == nil {
		t.Fatal("interruption event returned no status command")
	}
	if got, want := testMainInput(m), "  server first  \n\nserver second\nline\n\ncomposer"; got != want {
		t.Fatalf("composer = %q, want %q", got, want)
	}
	if len(m.injectedQueue) != 0 {
		t.Fatalf("interrupted items remain queued: %+v", m.injectedQueue)
	}
}

func TestPendingWorkTechnicalRestorationMergesBeforeComposer(t *testing.T) {
	m := newProjectedClosedUIModel(&runtimeControlFakeClient{})
	testSetMainInput(m, "composer")

	m.applyAdmittedTranscriptMessageState(transcriptTestMessage(2, &transcriptpb.PendingWorkRestored{
		Restoration: &transcriptpb.PendingWorkTechnicalRestoration{ItemId: runtimeids.NewQueueItemID().String(),
			Kind:           runtimepb.PendingWorkItemKind_PENDING_WORK_ITEM_KIND_WORKTREE_TRANSITION,
			CanonicalInput: "/wt leave"}}),
		runtimeTupleMergeResult{})
	if got, want := testMainInput(m), "/wt leave\n\ncomposer"; got != want {
		t.Fatalf("composer = %q, want %q", got, want)
	}
}

func TestTranscriptSessionSettingFeedbackUsesTransientStatusWithoutTranscriptRows(t *testing.T) {
	noticeIDs := map[string]string{
		"fast":            fastModeNoticeID,
		"rename":          sessionNameNoticeID,
		"thinking":        thinkingNoticeID,
		"supervisor":      supervisorNoticeID,
		"questions":       questionsNoticeID,
		"auto_compaction": autoCompactionNoticeID,
	}
	for name, feedback := range map[string]*transcriptpb.SessionSettingFeedback{
		"fast": {
			Value: &transcriptpb.SessionSettingFeedback_FastMode{FastMode: true},
		},
		"rename": {
			Value: &transcriptpb.SessionSettingFeedback_SessionName{SessionName: &emptypb.Empty{}},
		},
		"thinking": {
			Value: &transcriptpb.SessionSettingFeedback_Thinking{Thinking: "medium"},
		},
		"supervisor": {
			Value: &transcriptpb.SessionSettingFeedback_Supervisor{Supervisor: "edits"},
		},
		"questions": {
			Value: &transcriptpb.SessionSettingFeedback_Questions{Questions: false},
		},
		"auto_compaction": {
			Value: &transcriptpb.SessionSettingFeedback_AutoCompaction{AutoCompaction: false},
		},
	} {
		t.Run(name, func(t *testing.T) {
			disableTransientStatusClearForTest(t)
			client := &runtimeControlFakeClient{}
			model := newProjectedClosedUIModel(client)
			feedback.Changed = true
			cmd := model.applyAdmittedTranscriptMessageState(transcriptTestMessage(2, feedback),
				runtimeTupleMergeResult{})
			for _, msg := range collectCmdMessages(t, cmd) {
				next, _ := model.Update(msg)
				model = next.(*uiModel)
			}
			if model.transientStatus == "" || model.transientStatusKind != uiStatusNoticeSuccess {
				t.Fatalf("setting feedback status = %q kind=%v, want success notice", model.transientStatus, model.transientStatusKind)
			}
			if model.transientStatusNoticeID != noticeIDs[name] {
				t.Fatalf("setting feedback notice ID = %q, want %q", model.transientStatusNoticeID, noticeIDs[name])
			}
			if client.appendCalls != 0 {
				t.Fatalf("setting feedback appended %d transcript rows", client.appendCalls)
			}

			model.transientStatus = ""
			feedback.Changed = false
			if cmd := model.applyAdmittedTranscriptMessageState(transcriptTestMessage(3, feedback),
				runtimeTupleMergeResult{}); cmd != nil {
				t.Fatal("unchanged setting scheduled a notice")
			}
			if model.transientStatus != "" {
				t.Fatalf("unchanged setting emitted success notice %q", model.transientStatus)
			}
		})
	}
}

func TestThinkingQueryUsesStatusOnly(t *testing.T) {
	disableTransientStatusClearForTest(t)

	client := &runtimeControlFakeClient{status: &runtimepb.Status{ThinkingLevel: "medium"}}
	m := newProjectedTestUIModel(client)

	next, cmd := m.inputController().handleThinkingLevelCommand("")
	updated := next.(*uiModel)
	for _, msg := range collectCmdMessages(t, cmd) {
		next, _ = updated.Update(msg)
		updated = next.(*uiModel)
	}

	if client.appendCalls != 0 {
		t.Fatalf("thinking query must not append transcript entries, got %d append calls", client.appendCalls)
	}
	if updated.transientStatus == "" || updated.transientStatusKind != uiStatusNoticeInfo {
		t.Fatalf("thinking query should surface an info status notice, got status=%q kind=%v", updated.transientStatus, updated.transientStatusKind)
	}
}

func TestThinkingSetUsesChatSettingsService(t *testing.T) {
	disableTransientStatusClearForTest(t)

	m := newProjectedTestUIModel(&runtimeControlFakeClient{})

	next, cmd := m.inputController().handleThinkingLevelCommand("low")
	updated := next.(*uiModel)
	for _, msg := range collectCmdMessages(t, cmd) {
		next, _ = updated.Update(msg)
		updated = next.(*uiModel)
	}

	if updated.thinkingLevel != "low" {
		t.Fatalf("thinking level = %q, want low", updated.thinkingLevel)
	}
	if updated.transientStatus == "" || updated.transientStatusKind != uiStatusNoticeSuccess {
		t.Fatalf("thinking set should surface a success status notice, got status=%q kind=%v", updated.transientStatus, updated.transientStatusKind)
	}
}

func TestThinkingRuntimeCompletionUsesStatusOnly(t *testing.T) {
	disableTransientStatusClearForTest(t)

	client := &runtimeControlFakeClient{}
	m := newProjectedTestUIModel(client)
	cmd := m.chatSettingsMutationCommand(&chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_Thinking{Thinking: "high"}})
	msgs := collectCmdMessages(t, cmd)

	var done chatSettingsDoneMsg
	for _, msg := range msgs {
		if typed, ok := msg.(chatSettingsDoneMsg); ok {
			done = typed
		}
	}
	next, cmd := m.Update(done)
	updated := next.(*uiModel)
	for _, msg := range collectCmdMessages(t, cmd) {
		next, _ = updated.Update(msg)
		updated = next.(*uiModel)
	}

	if client.appendCalls != 0 {
		t.Fatalf("thinking runtime completion must not append transcript entries, got %d append calls", client.appendCalls)
	}
	if updated.thinkingLevel != "high" {
		t.Fatalf("thinking level = %q, want high", updated.thinkingLevel)
	}
	if updated.transientStatus == "" || updated.transientStatusKind != uiStatusNoticeSuccess {
		t.Fatalf("thinking runtime completion should surface a success status notice, got status=%q kind=%v", updated.transientStatus, updated.transientStatusKind)
	}
}

func TestSessionRenameAppliesLatestRequestedNameAfterPendingWrite(t *testing.T) {
	client := &runtimeControlFakeClient{}
	m := newProjectedTestUIModel(client)
	first := m.renameCommand(sessionNameCommandMutation("first"))
	for _, name := range []string{"second", "third"} {
		if m.renameCommand(sessionNameCommandMutation(name)) != nil {
			t.Fatal("concurrent rename escaped the pending write")
		}
	}
	_, followUp := m.Update(first())
	select {
	case msg := <-runUntilMessage[renameDoneMsg](followUp):
		if err, ok := msg.(error); ok {
			t.Fatal(err)
		}
		_, _ = m.Update(msg)
	case <-time.After(time.Second):
		t.Fatal("follow-up rename did not finish")
	}
	if m.sessionName == nil || *m.sessionName != "third" {
		t.Fatalf("latest requested name was not applied: %v", m.sessionName)
	}
}

func TestRuntimeControlCompletionsAreScopedPerOperation(t *testing.T) {
	client := &runtimeControlFakeClient{}
	m := newProjectedTestUIModel(client)
	m.startupCmds = nil

	sessionCmd := m.renameCommand(sessionNameCommandMutation("incident triage"))
	thinkingCmd := m.chatSettingsMutationCommand(&chatsettingspb.MutationOperation{Operation: &chatsettingspb.MutationOperation_Thinking{Thinking: "high"}})
	sessionMsgs := collectCmdMessages(t, sessionCmd)
	thinkingMsgs := collectCmdMessages(t, thinkingCmd)

	var sessionDone renameDoneMsg
	for _, msg := range sessionMsgs {
		if typed, ok := msg.(renameDoneMsg); ok {
			sessionDone = typed
		}
	}
	var thinkingDone chatSettingsDoneMsg
	for _, msg := range thinkingMsgs {
		if typed, ok := msg.(chatSettingsDoneMsg); ok {
			thinkingDone = typed
		}
	}

	next, _ := m.Update(thinkingDone)
	updated := next.(*uiModel)
	next, _ = updated.Update(sessionDone)
	updated = next.(*uiModel)
	if updated.thinkingLevel != "high" || updated.sessionName == nil || *updated.sessionName != "incident triage" {
		t.Fatalf("expected independent completions to apply, session=%v thinking=%q", updated.sessionName, updated.thinkingLevel)
	}
}
func TestSubmitErrorShowsTransientStatusWithoutPersisting(t *testing.T) {
	disableTransientStatusClearForTest(t)

	client := &runtimeControlFakeClient{}
	m := newProjectedStaticUIModel()
	m.engine = client
	m.setRuntimeActivityBusyForTest(true)
	m.enqueueInput("prompt", runtimeinput.Text("prompt"), runtimeinput.PendingWorkLaneSteer)

	next, cmd := m.Update(injectedQueueCreateDoneMsg{pending: m.injectedQueue[0], err: errors.New("submit failed")})
	updated := next.(*uiModel)

	if updated.activity != uiActivityRunning {
		t.Fatalf("expected authoritative running activity, got %v", updated.activity)
	}
	for _, msg := range collectCmdMessages(t, cmd) {
		next, _ = updated.Update(msg)
		updated = next.(*uiModel)
	}
	if client.feedback != nil {
		t.Fatalf("engine is sole persister: client must not persist a run-error entry, got %v", client.feedback)
	}
	if updated.transientStatus == "" || updated.transientStatusKind != uiStatusNoticeError {
		t.Fatalf("expected a transient error status for a submit failure, got status=%q kind=%v", updated.transientStatus, updated.transientStatusKind)
	}
}

func observeRuntimeOutcomeForTest(model *uiModel, err error) (struct{}, error) {
	model.observeRuntimeRequestResult(err)
	return struct{}{}, err
}

func TestRuntimeControlMarksDisconnectOnTransportError(t *testing.T) {
	client := &runtimeControlFakeClient{submitErr: io.EOF}
	m := newProjectedTestUIModel(client)

	if _, err := observeRuntimeOutcomeForTest(m, client.submitErr); !errors.Is(err, io.EOF) {
		t.Fatalf("submit runtime user message err = %v, want EOF", err)
	}
	if !m.runtimeDisconnectStatusVisible() {
		t.Fatal("expected runtime disconnect notice after transport error")
	}
}

func TestRuntimeControlClearsDisconnectOnReachableServerError(t *testing.T) {
	client := &runtimeControlFakeClient{submitErr: errors.New("request rejected")}
	m := newProjectedTestUIModel(client)
	m.setRuntimeDisconnected(true)

	if _, err := observeRuntimeOutcomeForTest(m, client.submitErr); err == nil {
		t.Fatal("expected submit runtime user message error")
	}
	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("expected reachable server error to clear disconnect notice")
	}
}

func TestRuntimeControlTimeoutDoesNotMarkDisconnect(t *testing.T) {
	client := &runtimeControlFakeClient{submitErr: context.DeadlineExceeded}
	m := newProjectedTestUIModel(client)

	if _, err := observeRuntimeOutcomeForTest(m, client.submitErr); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("submit runtime user message err = %v, want deadline exceeded", err)
	}
	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("did not expect timeout to mark disconnect")
	}
}

func TestRuntimeControlTimeoutDoesNotClearExistingDisconnect(t *testing.T) {
	client := &runtimeControlFakeClient{submitErr: context.DeadlineExceeded}
	m := newProjectedTestUIModel(client)
	m.setRuntimeDisconnected(true)

	if _, err := observeRuntimeOutcomeForTest(m, client.submitErr); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("submit runtime user message err = %v, want deadline exceeded", err)
	}
	if !m.runtimeDisconnectStatusVisible() {
		t.Fatal("expected timeout not to clear existing disconnect notice")
	}
}

func TestRuntimeControlURLTimeoutDoesNotMarkDisconnect(t *testing.T) {
	client := &runtimeControlFakeClient{submitErr: &url.Error{Op: "Get", URL: "http://example.test", Err: timeoutNetError{}}}
	m := newProjectedTestUIModel(client)

	if _, err := observeRuntimeOutcomeForTest(m, client.submitErr); err == nil {
		t.Fatal("expected submit runtime user message error")
	}
	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("did not expect URL timeout to mark disconnect")
	}
}

func TestRuntimeControlOpTimeoutDoesNotMarkDisconnect(t *testing.T) {
	client := &runtimeControlFakeClient{submitErr: &net.OpError{Op: "read", Net: "tcp", Err: timeoutNetError{}}}
	m := newProjectedTestUIModel(client)

	if _, err := observeRuntimeOutcomeForTest(m, client.submitErr); err == nil {
		t.Fatal("expected submit runtime user message error")
	}
	if m.runtimeDisconnectStatusVisible() {
		t.Fatal("did not expect op timeout to mark disconnect")
	}
}
