package app

import (
	"context"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/registry"
	"core/server/runtimeview"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/sessionview"
	"core/server/tools"
	"core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/protoapi"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"path/filepath"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func transcriptTestMessage(sequence uint64, payload proto.Message) *transcriptpb.Message {
	event := &transcriptpb.Event{}
	switch payload := payload.(type) {
	case *transcriptpb.Hydration:
		event.Payload = &transcriptpb.Event_Hydration{Hydration: payload}
	case *transcriptpb.CommittedRow:
		event.Payload = &transcriptpb.Event_CommittedRow{CommittedRow: payload}
	case *transcriptpb.AssistantDelta:
		event.Payload = &transcriptpb.Event_AssistantDelta{AssistantDelta: payload}
	case *transcriptpb.AssistantStreamAbort:
		event.Payload = &transcriptpb.Event_AssistantStreamAbort{AssistantStreamAbort: payload}
	case *transcriptpb.ThinkingStatusUpdate:
		event.Payload = &transcriptpb.Event_ThinkingStatusUpdate{ThinkingStatusUpdate: payload}
	case *transcriptpb.ReasoningTraceUpdate:
		event.Payload = &transcriptpb.Event_ReasoningTraceUpdate{ReasoningTraceUpdate: payload}
	case *transcriptpb.ReasoningTraceReset:
		event.Payload = &transcriptpb.Event_ReasoningTraceReset{ReasoningTraceReset: payload}
	case *transcriptpb.ToolStart:
		event.Payload = &transcriptpb.Event_ToolStart{ToolStart: payload}
	case *transcriptpb.ToolAbort:
		event.Payload = &transcriptpb.Event_ToolAbort{ToolAbort: payload}
	case *transcriptpb.UserMessageFlushed:
		event.Payload = &transcriptpb.Event_UserMessageFlushed{UserMessageFlushed: payload}
	case *transcriptpb.QueuedMessageState:
		event.Payload = &transcriptpb.Event_QueuedMessageState{QueuedMessageState: payload}
	case *transcriptpb.StepState:
		event.Payload = &transcriptpb.Event_StepState{StepState: payload}
	case *runtimepb.ReadModelUpdate:
		event.Payload = &transcriptpb.Event_RuntimeReadModelUpdate{RuntimeReadModelUpdate: payload}
	case *transcriptpb.SessionStatus:
		event.Payload = &transcriptpb.Event_SessionStatus{SessionStatus: payload}
	case *transcriptpb.SessionIdentity:
		event.Payload = &transcriptpb.Event_SessionIdentity{SessionIdentity: payload}
	case *transcriptpb.CompactionStatus:
		event.Payload = &transcriptpb.Event_CompactionStatus{CompactionStatus: payload}
	case *runtimepb.ContextUsage:
		event.Payload = &transcriptpb.Event_ContextUsage{ContextUsage: payload}
	case *runtimepb.GoalView:
		event.Payload = &transcriptpb.Event_GoalStatus{GoalStatus: payload}
	case *transcriptpb.BackgroundActivity:
		event.Payload = &transcriptpb.Event_BackgroundActivity{BackgroundActivity: payload}
	case *transcriptpb.Prompt:
		event.Payload = &transcriptpb.Event_Prompt{Prompt: payload}
	case *transcriptpb.WorktreeTransitionOutcome:
		event.Payload = &transcriptpb.Event_WorktreeTransitionOutcome{WorktreeTransitionOutcome: payload}
	case *transcriptpb.OperationalDiagnostic:
		event.Payload = &transcriptpb.Event_OperationalDiagnostic{OperationalDiagnostic: payload}
	case *transcriptpb.LiveRunFinished:
		event.Payload = &transcriptpb.Event_LiveRunFinished{LiveRunFinished: payload}
	case *transcriptpb.PendingWorkChanged:
		event.Payload = &transcriptpb.Event_PendingWorkChanged{PendingWorkChanged: payload}
	case *transcriptpb.PendingWorkRestored:
		event.Payload = &transcriptpb.Event_PendingWorkRestored{PendingWorkRestored: payload}
	case *transcriptpb.SessionSettingFeedback:
		event.Payload = &transcriptpb.Event_SessionSettingFeedback{SessionSettingFeedback: payload}
	case *transcriptpb.HumanInputInterrupted:
		event.Payload = &transcriptpb.Event_HumanInputInterrupted{HumanInputInterrupted: payload}
	default:
		panic("unsupported transcript test payload")
	}
	return &transcriptpb.Message{Sequence: sequence, Event: event}
}

func waitForTestCondition(t *testing.T, timeout time.Duration, label string, condition func() bool) {
	t.Helper()
	testsetup.RequireUntil(t, time.Now().Add(timeout), 10*time.Millisecond, condition, "timed out waiting for %s", label)
}

func newProjectedTestUIModel(runtimeClient clientui.RuntimeClient, opts ...UIOption) *uiModel {
	var selected *sessionRuntimeClient
	if client, ok := runtimeClient.(*sessionRuntimeClient); ok {
		selected = client
	} else if runtimeClient != nil {
		view := runtimeClient.MainView()
		if view.Session == nil {
			view.Session = &runtimepb.SessionView{}
		}
		if view.Session.SessionId == "" {
			view.Session.SessionId = detailTestSessionID
		}
		if view.Status == nil {
			view.Status = &runtimepb.Status{}
		}
		var reads apicontract.SessionViewService = &countingSessionViewClient{view: view}
		if reader, ok := runtimeClient.(interface {
			GetSessionMainView(context.Context, *sessionpb.MainViewRequest) (*sessionpb.MainViewSuccess, error)
		}); ok {
			reads = stubSessionViewClient{getSessionMainView: reader.GetSessionMainView}
		}
		selected = newUIRuntimeClientWithReads(view.Session.SessionId, reads)
		selected.storeMainView(view)
	}
	model := NewProjectedUIModel(selected, opts...).(*uiModel)
	services := &runtimeControlFakeClient{}
	model.chatMutations = services
	model.sessionControls = services
	model.sessionLiveControls = services
	model.pendingWorkClient = services
	model.chatSettings = services
	if runtimeClient != nil && model.presentationTarget == nil {
		model.setKnownSessionTarget(detailTestSessionID)
	}
	if service, ok := runtimeClient.(apicontract.ChatMutationService); ok {
		model.chatMutations = service
	}
	if service, ok := runtimeClient.(apicontract.RuntimeControlService); ok {
		model.sessionControls = service
	}
	if service, ok := runtimeClient.(apicontract.RuntimeLiveControlService); ok {
		model.sessionLiveControls = service
	}
	if service, ok := runtimeClient.(apicontract.RuntimePendingWorkService); ok {
		model.pendingWorkClient = service
	}
	if service, ok := runtimeClient.(apicontract.ChatSettingsService); ok {
		model.chatSettings = service
	}
	return model
}

func newProjectedClosedUIModel(runtimeClient clientui.RuntimeClient, opts ...UIOption) *uiModel {
	return newProjectedTestUIModel(runtimeClient, opts...)
}

func newSizedProjectedClosedUIModel(runtimeClient clientui.RuntimeClient, width, height int, opts ...UIOption) *uiModel {
	return sizedTestUIModel(newProjectedClosedUIModel(runtimeClient, opts...), width, height)
}

func setTestUITerminalSize(m *uiModel, width, height int) *uiModel {
	m.terminalGeometry = terminalGeometryKnown(width, height)
	return m
}

func sizedTestUIModel(m *uiModel, width, height int) *uiModel {
	m = setTestUITerminalSize(m, width, height)
	return m
}

func newProjectedStaticUIModel(opts ...UIOption) *uiModel {
	// Static fixtures have a selected Session but no observation attachment.
	options := append([]UIOption{WithUISessionID(detailTestSessionID)}, opts...)
	return newProjectedTestUIModel(nil, options...)
}

func newSessionSettingsReadResult(t *testing.T, cmd tea.Cmd) newSessionSettingsLoadedMsg {
	t.Helper()
	for _, msg := range collectCmdMessages(t, cmd) {
		if result, ok := msg.(newSessionSettingsLoadedMsg); ok {
			return result
		}
	}
	t.Fatal("settings command did not complete a read")
	return newSessionSettingsLoadedMsg{}
}

type recordingPromptControl struct {
	singlePromptOnlyControl
	batchRequests chan *promptpb.AnswerBatchRequest
}

type singlePromptOnlyControl struct{}

func (singlePromptOnlyControl) AnswerPromptBatch(context.Context, *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error) {
	panic("unexpected prompt batch answer")
}

func newRecordingPromptControl() *recordingPromptControl {
	return &recordingPromptControl{batchRequests: make(chan *promptpb.AnswerBatchRequest, 8)}
}

func (c *recordingPromptControl) AnswerPromptBatch(_ context.Context, request *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error) {
	if err := protoapi.Validate(request); err != nil {
		return nil, err
	}
	c.batchRequests <- request
	return resolvedPromptBatchResponse(request), nil
}

func resolvedPromptBatchResponse(request *promptpb.AnswerBatchRequest) *promptpb.AnswerBatchSuccess {
	results := make([]*promptpb.AnswerBatchEntryResult, 0, len(request.Entries))
	for _, entry := range request.Entries {
		results = append(results, &promptpb.AnswerBatchEntryResult{ToolCallId: entry.ToolCallId, Outcome: promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_RESOLVED})
	}
	return &promptpb.AnswerBatchSuccess{Results: results}
}

func newProjectedPromptTestUIModel(t *testing.T, opts ...UIOption) (*uiModel, *recordingPromptControl) {
	t.Helper()
	control := newRecordingPromptControl()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	model := newProjectedStaticUIModel(opts...)
	model.promptAnswers = newTranscriptPromptAnswerer(ctx, control)
	return model, control
}

func runPromptDeliveryCommand(t *testing.T, model *uiModel, command tea.Cmd) *uiModel {
	t.Helper()
	if command == nil {
		t.Fatal("expected prompt delivery command")
	}
	return updateUIModel(t, model, command())
}

func submitAskPromptKey(t *testing.T, model *uiModel, control *recordingPromptControl, key tea.KeyMsg) (*uiModel, *promptpb.AnswerBatchRequest) {
	t.Helper()
	next, command := model.Update(key)
	updated := runPromptDeliveryCommand(t, next.(*uiModel), command)
	request := requirePromptAnswerBatchRequest(t, control)
	return applyDeliveredPromptResolution(t, updated, request.Entries[0].ToolCallId), request
}

func applyDeliveredPromptResolution(t *testing.T, model *uiModel, toolCallID string) *uiModel {
	t.Helper()
	if active := testActiveAsk(model); active == nil || active.toolCallID() != toolCallID || testPromptAnswerDeliveryActive(model) {
		t.Fatal("delivery acknowledgement must end feedback without advancing the prompt")
	}
	return updateUIModel(t, model, askEventMsg{event: askEvent{resolvedToolCallID: runtimeids.ToolCallID(toolCallID)}})
}
func requirePromptAnswerBatchRequest(t *testing.T, control *recordingPromptControl) *promptpb.AnswerBatchRequest {
	t.Helper()
	select {
	case request := <-control.batchRequests:
		return request
	default:
		t.Fatal("completed prompt delivery recorded no prompt answer batch request")
		return &promptpb.AnswerBatchRequest{}
	}
}

func requireQuestionAnswerEntry(t *testing.T, request *promptpb.AnswerBatchRequest) *promptpb.AnswerBatchEntry {
	t.Helper()
	if len(request.Entries) != 1 || request.Entries[0].GetQuestionAnswer() == nil {
		t.Fatalf("prompt answer batch = %+v, want one Question answer", request)
	}
	return request.Entries[0]
}

func requireApprovalAnswerEntry(t *testing.T, request *promptpb.AnswerBatchRequest) *promptpb.AnswerBatchEntry {
	t.Helper()
	if len(request.Entries) != 1 || request.Entries[0].GetApprovalAnswer() == nil {
		t.Fatalf("prompt answer batch = %+v, want one Approval answer", request)
	}
	return request.Entries[0]
}

type projectedAuthorityRuntime struct {
	client    clientui.RuntimeClient
	reads     *sessionview.Service
	sessionID string
}

func newProjectedAuthorityUIModel(t *testing.T, client llm.Client, cfg runtime.Config, opts ...UIOption) *uiModel {
	t.Helper()
	store, persistence := createTestSessionWithPersistence(t, t.TempDir(), "ws", t.TempDir(), sessiontest.NewMemoryPersistence(session.EventLogVersionV2))
	fixture := newProjectedAuthorityRuntime(t, store, persistence, client, cfg)
	return newProjectedTestUIModel(fixture.client, opts...)
}

func newProjectedAuthorityRuntime(
	t *testing.T,
	store *session.Store,
	persistence *sessiontest.Persistence,
	client llm.Client,
	cfg runtime.Config,
) projectedAuthorityRuntime {
	t.Helper()
	if store == nil || persistence == nil {
		t.Fatal("projected Authority runtime requires a durable session fixture")
	}
	sessionID, err := runtimeids.ParseSessionID(store.Meta().SessionID)
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}
	settings := config.DefaultOnboardingSettings()
	root := t.TempDir()
	settings = testsetup.ProviderSettings(settings)
	settings.Reviewer.Frequency = "off"
	metadataStore := testsetup.OpenStore(t, filepath.Dir(store.Dir()))
	testsetup.ImportSessionProjectWorkspaceContext(t, metadataStore, store)
	if cfg.Model == "" {
		settings.Model = "gpt-6-sol"
	} else {
		settings.Model = cfg.Model
	}
	if cfg.ContextWindowTokens > 0 {
		settings.ModelContextWindow = cfg.ContextWindowTokens
	}
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		MainWorkspaceRoot:     store.Meta().WorkspaceRoot,
		Settings:              settings,
		QuestionsEnabled:      textutil.Value(true),
		AutoCompactionEnabled: textutil.Value(true),
		FilesystemContext: func() tools.FilesystemContext {
			context, err := runtimewire.NewFilesystemContext(store.Meta().WorkspaceRoot, store.Meta().WorkspaceRoot, "test")
			if err != nil {
				t.Fatalf("NewFilesystemContext: %v", err)
			}
			return context
		}(),
		Client: client,
	})
	if err != nil {
		t.Fatalf("new projected runtime plan: %v", err)
	}
	activity := registry.NewRuntimeRegistry(nil)
	authority := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		PersistenceRoot:               root,
		ConfigLoaders:                 testsetup.StaticConfigLoaders(testsetup.ProgrammaticConfigAt(root, store.Meta().WorkspaceRoot, settings, testsetup.OmitReviewerContextWindow)),
		StoreOptions:                  persistence.Options(),
		ProjectWorkspaceContextReader: metadataStore,
		ResourceLifecycle:             activity,
		EventFeed: func(resource runtimeids.SessionResourceRef, event runtime.Event) {
			activity.PublishAuthorityRuntimeEvent(resource, event)
		},
	})
	if _, err := authority.OpenRuntime(t.Context(), sessionruntime.RuntimeOpenRequest{
		SessionID: sessionID,

		Runtime: &plan,
	}); err != nil {
		t.Fatalf("open projected runtime: %v", err)
	}
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close projected runtime: %v", err)
		}
	})
	reads := sessionview.NewService(persistence, activity, nil, nil)
	runtimeClient := newUIRuntimeClientWithReads(sessionID.String(), reads)
	snapshot, err := activity.RuntimeReadModelFeedSnapshot(context.Background(), sessionID.String())
	if err != nil {
		t.Fatalf("projected runtime snapshot: %v", err)
	}
	err = authority.WithCurrentRuntime(t.Context(), sessionID, func(_ context.Context, engine *runtime.Engine) error {
		view, err := runtimeview.MainViewFromRuntimeActivity(
			engine,
			snapshot.Version,
			snapshot.Activity,
		)
		if err != nil {
			return err
		}
		runtimeClient.storeMainView(view)
		return nil
	})
	if err != nil {
		t.Fatalf("read projected runtime: %v", err)
	}
	return projectedAuthorityRuntime{
		client:    runtimeClient,
		reads:     reads,
		sessionID: sessionID.String(),
	}
}

func newTestSessionRuntimeClient(reads apicontract.SessionViewService) *sessionRuntimeClient {
	return newUIRuntimeClientWithReads(detailTestSessionID, reads)
}

func (c *sessionRuntimeClient) storeMainView(view *runtimepb.MainView) *runtimepb.MainView {
	return c.mergeMainViewCandidate(view, runtimeTupleIngressAuthoritativeSnapshot).view
}

func testQuestionPrompt(id, question string, suggestions ...string) *transcriptpb.Prompt {
	return &transcriptpb.Prompt{
		Status: transcriptpb.PromptStatus_PROMPT_STATUS_PENDING,
		Prompt: &transcriptpb.Prompt_Question{Question: &promptpb.Question{
			ToolCallId:  id,
			SessionId:   ongoingTestSessionID().String(),
			StepId:      ongoingTestStepID().String(),
			Question:    question,
			CreatedAt:   timestamppb.New(time.Unix(1, 0).UTC()),
			Suggestions: append([]string(nil), suggestions...),
		}},
	}
}

func testApprovalPrompt(id, question string, decisions ...clientui.ApprovalDecision) *transcriptpb.Prompt {
	options := make([]*promptpb.ApprovalOption, 0, len(decisions))
	for _, decision := range decisions {
		generated, err := protoapi.ApprovalDecisionToProto(decision)
		if err != nil {
			panic(err)
		}
		options = append(options, &promptpb.ApprovalOption{Decision: generated})
	}
	return &transcriptpb.Prompt{
		Status: transcriptpb.PromptStatus_PROMPT_STATUS_PENDING,
		Prompt: &transcriptpb.Prompt_Approval{Approval: &promptpb.Approval{
			ToolCallId: id,
			SessionId:  ongoingTestSessionID().String(),
			StepId:     ongoingTestStepID().String(),
			Question:   &question,
			CreatedAt:  timestamppb.New(time.Unix(1, 0).UTC()),
			Options:    options,
		}},
	}
}

func testQuestionAskEvent(id, question string, suggestions ...string) askEvent {
	return askEvent{prompt: testQuestionPrompt(id, question, suggestions...)}
}

func testQuestionAskEventPtr(id, question string, suggestions ...string) *askEvent {
	event := testQuestionAskEvent(id, question, suggestions...)
	return &event
}

func testApprovalAskEvent(id, question string, decisions ...clientui.ApprovalDecision) askEvent {
	return askEvent{prompt: testApprovalPrompt(id, question, decisions...)}
}
