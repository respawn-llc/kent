package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	promptpb "core/shared/protoapi/gen/kent/api/prompt"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	taskpb "core/shared/protoapi/gen/kent/api/workflow_task"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessionenv"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type stubQuestionCommandRemote struct {
	listResponses     []*promptpb.ListQuestionsSuccess
	listRequests      []*promptpb.ListPendingRequest
	approvalRequests  []*promptpb.ListPendingRequest
	listAsks          func(context.Context) error
	approvalResponses []*promptpb.ListApprovalsSuccess
	answerRequests    []*promptpb.AnswerBatchRequest
	watchRequests     []*promptpb.FollowUpWatchRequest
	batchErr          error
	watchErr          error
	followUpErr       error
	watchNext         func(context.Context) error
	followUpKind      promptpb.FollowUpKind
	outcome           promptpb.AnswerBatchOutcome
	watchNexts        int
	remoteClosed      bool
	subscription      *stubPromptFollowUpSubscription
	historyRequests   []*sessionpb.QuestionHistorySubscribeRequest
	historySub        serverapi.QuestionHistorySubscription
	historyErr        error
}

type stubPromptFollowUpSubscription struct {
	remote *stubQuestionCommandRemote
	closed bool
}

type stubQuestionTaskRemote struct {
	apicontract.ProjectViewService
	apicontract.WorkflowService
	task               *taskpb.TaskDetail
	taskRequests       []*taskpb.GetRequest
	attentionResponses []*taskpb.TaskAttentionListSuccess
	attentionRequests  []*taskpb.TaskAttentionListRequest
	*stubQuestionCommandRemote
}

func (r *stubQuestionTaskRemote) GetWorkflowTask(
	_ context.Context,
	req *taskpb.GetRequest,
) (*taskpb.GetSuccess, error) {
	r.taskRequests = append(r.taskRequests, req)
	return &taskpb.GetSuccess{Task: r.task}, nil
}

func (r *stubQuestionTaskRemote) ListWorkflowTaskAttention(
	_ context.Context,
	req *taskpb.TaskAttentionListRequest,
) (*taskpb.TaskAttentionListSuccess, error) {
	r.attentionRequests = append(r.attentionRequests, req)
	if len(r.attentionResponses) == 0 {
		return &taskpb.TaskAttentionListSuccess{}, nil
	}
	response := r.attentionResponses[0]
	r.attentionResponses = r.attentionResponses[1:]
	return response, nil
}

func (r *stubQuestionTaskRemote) ResolveProjectPath(
	_ context.Context,
	_ *projectpb.ResolvePathRequest,
) (*projectpb.ResolvePathSuccess, error) {
	return &projectpb.ResolvePathSuccess{
		Binding: &projectpb.ProjectBinding{ProjectId: "project-1"},
	}, nil
}

func (r *stubQuestionCommandRemote) ListPendingAsksBySession(
	ctx context.Context,
	req *promptpb.ListPendingRequest,
) (*promptpb.ListQuestionsSuccess, error) {
	r.listRequests = append(r.listRequests, req)
	if r.listAsks != nil {
		if err := r.listAsks(ctx); err != nil {
			return &promptpb.ListQuestionsSuccess{}, err
		}
	}
	if len(r.listResponses) == 0 {
		return &promptpb.ListQuestionsSuccess{}, nil
	}
	response := r.listResponses[0]
	r.listResponses = r.listResponses[1:]
	return response, nil
}

func (r *stubQuestionCommandRemote) AnswerPromptBatch(_ context.Context, req *promptpb.AnswerBatchRequest) (*promptpb.AnswerBatchSuccess, error) {
	if len(r.watchRequests) == 0 {
		return &promptpb.AnswerBatchSuccess{}, errors.New("batch opened before follow-up watch")
	}
	r.answerRequests = append(r.answerRequests, req)
	if r.batchErr != nil {
		return &promptpb.AnswerBatchSuccess{}, r.batchErr
	}
	outcome := r.outcome
	if outcome == promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_UNSPECIFIED {
		outcome = promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_RESOLVED
	}
	return &promptpb.AnswerBatchSuccess{Results: []*promptpb.AnswerBatchEntryResult{{ToolCallId: req.Entries[0].ToolCallId, Outcome: outcome}}}, nil
}

func (r *stubQuestionCommandRemote) ListPendingApprovalsBySession(
	_ context.Context,
	req *promptpb.ListPendingRequest,
) (*promptpb.ListApprovalsSuccess, error) {
	r.approvalRequests = append(r.approvalRequests, req)
	if len(r.approvalResponses) == 0 {
		return &promptpb.ListApprovalsSuccess{}, nil
	}
	response := r.approvalResponses[0]
	r.approvalResponses = r.approvalResponses[1:]
	return response, nil
}

func (r *stubQuestionCommandRemote) SubscribeFollowUp(_ context.Context, req *promptpb.FollowUpWatchRequest) (serverapi.PromptFollowUpSubscription, error) {
	r.watchRequests = append(r.watchRequests, req)
	if r.watchErr != nil {
		return nil, r.watchErr
	}
	kind := r.followUpKind
	if kind == promptpb.FollowUpKind_FOLLOW_UP_KIND_UNSPECIFIED {
		kind = promptpb.FollowUpKind_FOLLOW_UP_KIND_NO_PREPARED_SUCCESSOR
	}
	r.followUpKind = kind
	r.subscription = &stubPromptFollowUpSubscription{remote: r}
	return r.subscription, nil
}

func (r *stubQuestionCommandRemote) SubscribeQuestionHistory(
	_ context.Context,
	req *sessionpb.QuestionHistorySubscribeRequest,
) (serverapi.QuestionHistorySubscription, error) {
	r.historyRequests = append(r.historyRequests, req)
	if r.historyErr != nil {
		return nil, r.historyErr
	}
	if r.historySub == nil {
		r.historySub = &questionHistoryScriptSubscription{
			events: []*sessionpb.QuestionHistoryEvent{
				{Event: &sessionpb.QuestionHistoryEvent_Started{Started: &sessionpb.QuestionHistoryStarted{LargeHistory: false}}},
				{Event: &sessionpb.QuestionHistoryEvent_Completed{Completed: &sessionpb.QuestionHistoryCompleted{HistoryOmitted: false}}},
			},
		}
	}
	return r.historySub, nil
}

func (r *stubQuestionCommandRemote) Close() error {
	r.remoteClosed = true
	return nil
}

func (s *stubPromptFollowUpSubscription) Next(ctx context.Context) (*promptpb.FollowUpEvent, error) {
	r := s.remote
	r.watchNexts++
	if r.watchNext != nil {
		if err := r.watchNext(ctx); err != nil {
			return &promptpb.FollowUpEvent{}, err
		}
	}
	return &promptpb.FollowUpEvent{Kind: r.followUpKind}, r.followUpErr
}

func (s *stubPromptFollowUpSubscription) Close() error { s.closed = true; return nil }

func requireQuestionBatchEntry(t *testing.T, request *promptpb.AnswerBatchRequest) *promptpb.AnswerBatchEntry {
	t.Helper()
	if len(request.Entries) != 1 || request.Entries[0].GetQuestionAnswer() == nil {
		t.Fatalf("batch request = %+v, want one Question answer", request)
	}
	return request.Entries[0]
}

func requireQuestionWatch(t *testing.T, remote *stubQuestionCommandRemote, wantNext int) {
	t.Helper()
	if len(remote.watchRequests) != 1 {
		t.Fatalf("watch requests = %d, want 1", len(remote.watchRequests))
	}
	if !remote.remoteClosed ||
		remote.watchErr == nil && (remote.subscription == nil || !remote.subscription.closed || remote.watchNexts != wantNext) {
		t.Fatalf("subscription = %+v, want closed with %d reads", remote, wantNext)
	}
}

func questionCommandWithRemote(remote questionCommandRemote) (questionCommand, *[]string) {
	openedSessions := []string{}
	return questionCommand{
		openRemote: func(_ context.Context, sessionID string) (questionCommandRemote, error) {
			openedSessions = append(openedSessions, sessionID)
			return remote, nil
		},
	}, &openedSessions
}

func questionCommandWithTaskRemote(remote *stubQuestionTaskRemote) questionCommand {
	command, _ := questionCommandWithRemote(remote.stubQuestionCommandRemote)
	return command
}

func questionTaskSelector(taskRef string) questionCommandSelector {
	return questionCommandSelector{
		TaskRef: &taskRef,

		Command: config.Command + " question",
	}
}

func unsetSessionIDEnvironmentForTest(t *testing.T) {
	t.Helper()
	previous, present := os.LookupEnv(sessionenv.SessionIDEnv)
	if err := os.Unsetenv(sessionenv.SessionIDEnv); err != nil {
		t.Fatalf("unset %s: %v", sessionenv.SessionIDEnv, err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(sessionenv.SessionIDEnv, previous)
		} else {
			_ = os.Unsetenv(sessionenv.SessionIDEnv)
		}
	})
}

func pendingAsk(sessionID, askID, question string, suggestions ...string) *promptpb.Question {
	return &promptpb.Question{
		ToolCallId:  askID,
		SessionId:   sessionID,
		StepId:      questionCommandStepID().String(),
		Question:    question,
		Suggestions: suggestions,
		CreatedAt:   timestamppb.New(time.Unix(1, 0)),
	}
}

func pendingApprovalProto(
	sessionID string,
	approvalID string,
	question string,
	createdAt time.Time,
	decisions ...promptpb.ApprovalDecision,
) *promptpb.Approval {
	options := make([]*promptpb.ApprovalOption, 0, len(decisions))
	for _, decision := range decisions {
		options = append(options, &promptpb.ApprovalOption{Decision: decision})
	}
	return &promptpb.Approval{
		ToolCallId: approvalID,
		SessionId:  sessionID,
		StepId:     questionCommandStepID().String(),
		Question:   &question,
		Options:    options,
		CreatedAt:  timestamppb.New(createdAt),
	}
}

func taskQuestionAttention(
	taskID string,
	sessionID string,
	sessionName string,
	askID string,
	question string,
	occurredAt int64,
) *taskpb.AttentionItem {
	return &taskpb.AttentionItem{
		TaskId: taskID,
		Detail: &taskpb.AttentionItem_Question{Question: &taskpb.QuestionAttention{
			SessionName: &sessionName,
			Question: &promptpb.ObservationQuestion{
				Question: &promptpb.ObservationQuestion_Ask{Ask: pendingAsk(sessionID, askID, question)},
			},
		}},
		OccurredAt: timestamppb.New(time.UnixMilli(occurredAt)),
	}
}

func TestQuestionShowsFirstPendingQuestion(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	remote := &stubQuestionCommandRemote{
		listResponses: []*promptpb.ListQuestionsSuccess{{
			Questions: []*promptpb.Question{
				pendingAsk(sessionID, "ask-1", "First?", "Yes", "No"),
				pendingAsk(sessionID, "ask-2", "Second?"),
			},
		}},
	}
	command, openedSessions := questionCommandWithRemote(remote)

	var stdout, stderr bytes.Buffer
	exitCode := command.run([]string{"--session", "0007"}, &stdout, &stderr)

	if exitCode != 0 || stderr.Len() != 0 {
		t.Fatalf("exit=%d stderr=%q", exitCode, stderr.String())
	}
	if stdout.Len() == 0 {
		t.Fatal("question output is empty")
	}
	if len(*openedSessions) != 1 || (*openedSessions)[0] != "7" {
		t.Fatalf("opened sessions = %v, want normalized selector", *openedSessions)
	}
	if len(remote.listRequests) != 1 || remote.listRequests[0].SessionId.GetShortId() != 7 {
		t.Fatalf("list requests = %+v", remote.listRequests)
	}
	if len(remote.answerRequests) != 0 {
		t.Fatalf("answer requests = %+v, want none", remote.answerRequests)
	}
}

func questionCommandStepID() runtimeids.StepID {
	stepID, err := runtimeids.ParseStepID("33333333-3333-4333-8333-333333333333")
	if err != nil {
		panic(err)
	}
	return stepID
}

func mustQuestionCommandSessionID(raw string) runtimeids.SessionID {
	sessionID, err := runtimeids.ParseSessionID(raw)
	if err != nil {
		panic(err)
	}
	return sessionID
}

func TestQuestionsAliasDispatchesQuestionCommand(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)

	var stdout, stderr bytes.Buffer
	exitCode := rootCommand([]string{"questions", "--help"}, bytes.NewReader(nil), &stdout, &stderr)

	if exitCode != 0 || stderr.Len() == 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
}

func TestQuestionAnswerSubmitsThenReconcilesWithoutWorkflowDeadline(t *testing.T) {
	invokingSessionID := uuid.NewString()
	t.Setenv(sessionenv.SessionIDEnv, invokingSessionID)
	sessionID := uuid.NewString()
	readCount := 0
	checkTransportDeadline := func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("post-answer transport deadline is missing")
		}
		return nil
	}
	remote := &stubQuestionCommandRemote{
		outcome:      promptpb.AnswerBatchOutcome_ANSWER_BATCH_OUTCOME_SKIPPED,
		followUpKind: promptpb.FollowUpKind_FOLLOW_UP_KIND_EXECUTION_CLOSED,
		listResponses: []*promptpb.ListQuestionsSuccess{
			{Questions: []*promptpb.Question{pendingAsk(sessionID, "ask-1", "First?", "Yes", "No")}},
			{Questions: []*promptpb.Question{pendingAsk(sessionID, "ask-2", "Second?", "A", "B")}},
		},
		listAsks: func(ctx context.Context) error {
			readCount++
			if readCount == 2 {
				return checkTransportDeadline(ctx)
			}
			return nil
		},
	}
	remote.watchNext = func(ctx context.Context) error {
		if len(remote.answerRequests) != 1 {
			return errors.New("follow-up read started before batch completion")
		}
		if _, ok := ctx.Deadline(); ok {
			return errors.New("post-acceptance follow-up inherited a workflow deadline")
		}
		return nil
	}
	command, _ := questionCommandWithRemote(remote)

	var stdout, stderr bytes.Buffer
	exitCode := command.run([]string{
		"answer",
		"--session", sessionID,
		"--option", "2",
		"--commentary", "  Because it is safer \t",
	}, &stdout, &stderr)

	if exitCode != 0 || stderr.Len() != 0 || stdout.Len() == 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 1 {
		t.Fatalf("answer requests = %+v", remote.answerRequests)
	}
	request := remote.answerRequests[0]
	if request.InvokingSessionId == nil || *request.InvokingSessionId != invokingSessionID {
		t.Fatalf("invoking Session ID = %v, want %q independently of target %q", request.InvokingSessionId, invokingSessionID, request.SessionId)
	}
	entry := requireQuestionBatchEntry(t, request)
	if request.SessionId.GetSessionId() != sessionID || request.StepId != questionCommandStepID().String() || entry.ToolCallId != "ask-1" {
		t.Fatalf("answer target = %+v", request)
	}
	if len(remote.watchRequests) != 1 ||
		remote.watchRequests[0].SessionId.GetSessionId() != request.SessionId.GetSessionId() ||
		remote.watchRequests[0].StepId != request.StepId ||
		remote.watchRequests[0].ToolCallId != entry.ToolCallId {
		t.Fatalf("watch request = %+v, answer request = %+v", remote.watchRequests, request)
	}
	if entry.GetQuestionAnswer().SelectedOptionNumber == nil || *entry.GetQuestionAnswer().SelectedOptionNumber != 2 {
		t.Fatalf("selected option = %v, want 2", entry.GetQuestionAnswer().SelectedOptionNumber)
	}
	if entry.GetQuestionAnswer().Freeform == nil || *entry.GetQuestionAnswer().Freeform != "Because it is safer" {
		t.Fatalf("commentary = %v", entry.GetQuestionAnswer().Freeform)
	}
	if len(remote.listRequests) != 2 {
		t.Fatalf("list requests = %+v, want initial and post-answer reads", remote.listRequests)
	}
	requireQuestionWatch(t, remote, 1)
}

func TestQuestionAnswerSelectsExactPromptAfterEarlierAccessRequest(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	ask := pendingAsk(sessionID, "reported-ask", "Proceed?", "Yes", "No")
	ask.CreatedAt = timestamppb.New(time.Unix(2, 0))
	approval := pendingApprovalProto(
		sessionID, "earlier-approval", "Allow access?", time.Unix(1, 0),
		promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE,
	)
	remote := &stubQuestionCommandRemote{
		listResponses: []*promptpb.ListQuestionsSuccess{
			{Questions: []*promptpb.Question{ask}},
			{},
		},
		approvalResponses: []*promptpb.ListApprovalsSuccess{
			{Approvals: []*promptpb.Approval{approval}},
		},
	}
	command, _ := questionCommandWithRemote(remote)

	var stdout, stderr bytes.Buffer
	exitCode := command.run([]string{
		"answer", "--session", sessionID, "--question-id", "reported-ask", "--option", "1",
	}, &stdout, &stderr)

	if exitCode != 0 || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 1 {
		t.Fatalf("answer requests = %+v, want one exact answer", remote.answerRequests)
	}
	request := remote.answerRequests[0]
	entry := requireQuestionBatchEntry(t, request)
	if request.SessionId.GetSessionId() != sessionID ||
		request.StepId != questionCommandStepID().String() ||
		entry.ToolCallId != "reported-ask" {
		t.Fatalf("answer target = %+v", request)
	}
	if len(remote.approvalRequests) != 1 || len(remote.approvalResponses) != 0 {
		t.Fatalf("approval reads = %d, queued responses = %d; earlier access request must stay pending",
			len(remote.approvalRequests), len(remote.approvalResponses))
	}
}

func TestQuestionAnswerSelectsExactAccessRequestAfterEarlierQuestion(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	ask := pendingAsk(sessionID, "earlier-ask", "Proceed?")
	ask.CreatedAt = timestamppb.New(time.Unix(1, 0))
	approval := pendingApprovalProto(
		sessionID,
		"reported-approval",
		"Allow access?",
		time.Unix(2, 0),
		promptpb.ApprovalDecision_APPROVAL_DECISION_DENY,
		promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE,
	)
	remote := &stubQuestionCommandRemote{
		listResponses: []*promptpb.ListQuestionsSuccess{
			{Questions: []*promptpb.Question{ask}},
			{Questions: []*promptpb.Question{ask}},
		},
		approvalResponses: []*promptpb.ListApprovalsSuccess{
			{Approvals: []*promptpb.Approval{approval}},
			{},
		},
	}
	command, _ := questionCommandWithRemote(remote)

	var stdout, stderr bytes.Buffer
	exitCode := command.run([]string{
		"answer", "--session", sessionID, "--question-id", "reported-approval", "--option", "2",
	}, &stdout, &stderr)

	if exitCode != 0 || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 1 {
		t.Fatalf("answer requests = %+v, want one exact answer", remote.answerRequests)
	}
	request := remote.answerRequests[0]
	entry := request.Entries[0]
	if request.SessionId.GetSessionId() != sessionID ||
		request.StepId != questionCommandStepID().String() ||
		entry.ToolCallId != "reported-approval" ||
		entry.GetApprovalAnswer() == nil ||
		entry.GetApprovalAnswer().Decision != promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE {
		t.Fatalf("answer target = %+v", request)
	}
	if len(remote.listRequests) != 2 || len(remote.approvalRequests) != 2 {
		t.Fatalf("pending prompt reads = asks %d, approvals %d; earlier Question must be observed after the exact answer",
			len(remote.listRequests), len(remote.approvalRequests))
	}
}

func TestQuestionAnswerStaleQuestionIDDoesNotSelectPendingAccessRequest(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	approval := pendingApprovalProto(
		sessionID,
		"still-pending-approval",
		"Allow access?",
		time.Unix(1, 0),
		promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE,
	)
	remote := &stubQuestionCommandRemote{
		approvalResponses: []*promptpb.ListApprovalsSuccess{{Approvals: []*promptpb.Approval{approval}}},
	}
	command, _ := questionCommandWithRemote(remote)

	var stdout, stderr bytes.Buffer
	exitCode := command.run([]string{
		"answer", "--session", sessionID, "--question-id", "resolved-before-submit", "--option", "1",
	}, &stdout, &stderr)

	if exitCode != 1 || stderr.Len() == 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q, want surfaced no-match failure", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 0 || len(remote.watchRequests) != 0 ||
		len(remote.approvalRequests) != 1 {
		t.Fatalf("stale selection attempted prompt operation: answer=%+v watch=%+v approval reads=%d",
			remote.answerRequests, remote.watchRequests, len(remote.approvalRequests))
	}
}

func TestQuestionAnswerAcceptsFreeformWithoutOption(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	remote := &stubQuestionCommandRemote{
		listResponses: []*promptpb.ListQuestionsSuccess{
			{Questions: []*promptpb.Question{pendingAsk(sessionID, "ask-1", "Explain?")}},
			{},
		},
	}
	command, _ := questionCommandWithRemote(remote)
	exitCode := command.run(
		[]string{"answer", "--session", sessionID, "--commentary", "Freeform answer"},
		io.Discard,
		io.Discard,
	)
	if exitCode != 0 || len(remote.answerRequests) != 1 {
		t.Fatalf("exit=%d answer requests=%+v", exitCode, remote.answerRequests)
	}
	entry := requireQuestionBatchEntry(t, remote.answerRequests[0])
	if entry.GetQuestionAnswer().SelectedOptionNumber != nil ||
		entry.GetQuestionAnswer().Freeform == nil ||
		*entry.GetQuestionAnswer().Freeform != "Freeform answer" {
		t.Fatalf("answer request = %+v", remote.answerRequests[0])
	}
}

func TestQuestionAnswerAcceptsOptionWithoutCommentary(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	remote := &stubQuestionCommandRemote{
		listResponses: []*promptpb.ListQuestionsSuccess{
			{Questions: []*promptpb.Question{pendingAsk(sessionID, "ask-1", "Choose?", "One", "Two")}},
			{},
		},
	}
	command, _ := questionCommandWithRemote(remote)
	exitCode := command.run(
		[]string{"answer", "--session", sessionID, "--option", "1"},
		io.Discard,
		io.Discard,
	)
	if exitCode != 0 || len(remote.answerRequests) != 1 {
		t.Fatalf("exit=%d answer requests=%+v", exitCode, remote.answerRequests)
	}
	entry := requireQuestionBatchEntry(t, remote.answerRequests[0])
	if entry.GetQuestionAnswer().SelectedOptionNumber == nil || *entry.GetQuestionAnswer().SelectedOptionNumber != 1 ||
		entry.GetQuestionAnswer().Freeform != nil {
		t.Fatalf("answer request = %+v", remote.answerRequests[0])
	}
}

func TestQuestionAnswerFailuresDoNotAuthorizeMutationOrDone(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	tests := []struct {
		name                string
		remote              *stubQuestionCommandRemote
		wantBatch, wantNext int
	}{
		{name: "watch", remote: &stubQuestionCommandRemote{watchErr: errors.New("unknown prompt")}},
		{name: "batch", remote: &stubQuestionCommandRemote{batchErr: errors.New("answer failed")}, wantBatch: 1},
		{name: "follow-up", remote: &stubQuestionCommandRemote{followUpErr: errors.New("watch failed")}, wantBatch: 1, wantNext: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := test.remote
			remote.listResponses = []*promptpb.ListQuestionsSuccess{{Questions: []*promptpb.Question{
				pendingAsk(sessionID, "ask-1", "Choose?", "One"),
			}}}
			command, _ := questionCommandWithRemote(remote)
			var stdout, stderr bytes.Buffer

			exitCode := command.run([]string{"answer", "--session", sessionID, "--option", "1"}, &stdout, &stderr)

			if exitCode != 1 || stdout.Len() != 0 || stderr.Len() == 0 ||
				len(remote.answerRequests) != test.wantBatch ||
				len(remote.listRequests) != 1 {
				t.Fatalf("exit=%d stdout=%q stderr=%q batches=%d reads=%d", exitCode, stdout.String(), stderr.String(), len(remote.answerRequests), len(remote.listRequests))
			}
			requireQuestionWatch(t, remote, test.wantNext)
		})
	}
}

func TestQuestionAnswerWithoutPendingQuestionFailsWithoutSubmitting(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	remote := &stubQuestionCommandRemote{
		listResponses: []*promptpb.ListQuestionsSuccess{{}},
	}
	command, _ := questionCommandWithRemote(remote)

	var stdout, stderr bytes.Buffer
	exitCode := command.run(
		[]string{"answer", "--session", sessionID, "--option", "1"},
		&stdout,
		&stderr,
	)

	if exitCode != 1 || stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 0 {
		t.Fatalf("answer requests = %+v, want none", remote.answerRequests)
	}
}

func TestQuestionAnswerRequiresOptionOrCommentary(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	command, openedSessions := questionCommandWithRemote(&stubQuestionCommandRemote{})
	exitCode := command.run(
		[]string{"answer", "--session", sessionID},
		io.Discard,
		io.Discard,
	)
	if exitCode != 2 || len(*openedSessions) != 0 {
		t.Fatalf("exit=%d opened=%v", exitCode, *openedSessions)
	}
}

func TestQuestionAnswerRejectsExplicitBlankCommentaryWithOption(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	command, openedSessions := questionCommandWithRemote(&stubQuestionCommandRemote{})
	exitCode := command.run(
		[]string{"answer", "--session", sessionID, "--option", "1", "--commentary", " \t "},
		io.Discard,
		io.Discard,
	)
	if exitCode != 2 || len(*openedSessions) != 0 {
		t.Fatalf("exit=%d opened=%v", exitCode, *openedSessions)
	}
}

func TestQuestionRejectsCurrentAgentSession(t *testing.T) {
	sessionID := uuid.NewString()
	previous, present := os.LookupEnv(sessionenv.SessionIDEnv)
	if err := os.Setenv(sessionenv.SessionIDEnv, sessionID); err != nil {
		t.Fatalf("set %s: %v", sessionenv.SessionIDEnv, err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(sessionenv.SessionIDEnv, previous)
		} else {
			_ = os.Unsetenv(sessionenv.SessionIDEnv)
		}
	})
	remote := &stubQuestionCommandRemote{listAsks: func(context.Context) error {
		id, err := runtimeids.ParseSessionID(sessionID)
		if err != nil {
			t.Fatal(err)
		}
		return &serverapi.SessionSelfTargetError{SessionID: id}
	}}
	command, openedSessions := questionCommandWithRemote(remote)

	exitCode := command.run(
		[]string{"--session", sessionID},
		io.Discard,
		io.Discard,
	)

	if exitCode != 2 {
		t.Fatalf("exit=%d, want usage error", exitCode)
	}
	if len(*openedSessions) != 1 {
		t.Fatalf("opened sessions = %v, want server request", *openedSessions)
	}
}

func TestQuestionAnswerByTaskSelectsUniqueSession(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	taskID := "task-1"
	sessionID := uuid.NewString()
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{},
		task: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{Id: taskID},
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{
			{Items: []*taskpb.AttentionItem{
				taskQuestionAttention(taskID, sessionID, "Implementer", "ask-1", "Continue?", 1),
			}},
			{},
		},
	}
	command := questionCommandWithTaskRemote(remote)
	commentary := "Proceed"

	var stdout, stderr bytes.Buffer
	exitCode := command.answerResolvedTaskQuestion(
		config.Command+" question",
		remote,
		&taskpb.TaskSummary{Id: taskID, ShortId: "KENT-335"},
		nil,
		&commentary,
		&stdout,
		&stderr,
	)

	if exitCode != 0 || stderr.Len() != 0 || stdout.Len() == 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 1 {
		t.Fatalf("answer requests = %+v", remote.answerRequests)
	}
	request := remote.answerRequests[0]
	entry := requireQuestionBatchEntry(t, request)
	if request.SessionId.GetSessionId() != sessionID ||
		request.StepId != questionCommandStepID().String() ||
		entry.ToolCallId != "ask-1" ||
		entry.GetQuestionAnswer().Freeform == nil ||
		*entry.GetQuestionAnswer().Freeform != "Proceed" {
		t.Fatalf("answer request = %+v", request)
	}
	if len(remote.attentionRequests) != 2 {
		t.Fatalf("attention requests = %+v", remote.attentionRequests)
	}
	requireQuestionWatch(t, remote.stubQuestionCommandRemote, 1)
	if len(remote.listRequests) != 0 || len(remote.approvalRequests) != 0 {
		t.Fatal("Task answer reread Session prompts")
	}
}

func TestQuestionByTaskApprovalReadsSuccessorQuestion(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	taskID := "task-1"
	sessionID := uuid.NewString()
	toolCallID := "approval-1"
	successorQuestion := "Next?"
	attention := taskQuestionAttention(taskID, sessionID, "Implementer", toolCallID, "Allow access?", 1)
	approval := clientui.PendingApproval{
		CreatedAt:  time.Unix(1, 0),
		ToolCallID: runtimeids.ToolCallID(toolCallID), SessionID: mustQuestionCommandSessionID(sessionID),
		StepID: questionCommandStepID(),
		Options: []clientui.ApprovalOption{
			{Decision: clientui.ApprovalDecisionDeny},
			{Decision: clientui.ApprovalDecisionAllowOnce},
		},
		Batch: &clientui.QuestionBatch{ToolCallIDs: []string{toolCallID, "approval-2"}, UnmaterializedCount: 1},
		AccessTargets: []clientui.FileAccessTarget{
			{RequestedPath: "/alias/a", ResolvedPath: "/real/file"},
			{RequestedPath: "/alias/b", ResolvedPath: "/real/file"},
			{RequestedPath: "/real/other", ResolvedPath: "/real/other"},
		},
	}
	projectedApproval, err := protoapi.ApprovalFromPendingApproval(approval)
	if err != nil {
		t.Fatal(err)
	}
	attention.GetQuestion().Question = &promptpb.ObservationQuestion{
		Question: &promptpb.ObservationQuestion_Approval{Approval: projectedApproval},
	}
	candidates, err := taskQuestionCandidates([]*taskpb.AttentionItem{attention})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || len(candidates[0].Questions) != 1 {
		t.Fatalf("message-less access request candidates = %+v", candidates)
	}
	batch := candidates[0].Questions[0].Approval.Batch
	if batch == nil || batch.UnmaterializedCount != 1 ||
		len(batch.ToolCallIDs) != 2 || batch.ToolCallIDs[0] != toolCallID || batch.ToolCallIDs[1] != "approval-2" {
		t.Fatalf("access request batch = %+v", batch)
	}
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{},
		task: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{Id: taskID},
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{
			{Items: []*taskpb.AttentionItem{attention}},
			{Items: []*taskpb.AttentionItem{attention}},
			{Items: []*taskpb.AttentionItem{
				taskQuestionAttention(taskID, sessionID, "Implementer", "ask-next", successorQuestion, 2),
			}},
		},
	}
	command := questionCommandWithTaskRemote(remote)
	selector := questionTaskSelector(taskID)

	var stdout, stderr bytes.Buffer
	if exitCode := command.showResolvedTaskQuestion(selector.Command, remote, remote.task.Summary, &stdout, &stderr); exitCode != 0 ||
		stderr.Len() != 0 {
		t.Fatalf("show exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	output := stdout.String()
	previous := -1
	for _, text := range []string{"/alias/a → /real/file", "/alias/b → /real/file", "/real/other"} {
		index := strings.Index(output, text)
		if index <= previous {
			t.Fatalf("access targets are missing or out of order at %q:\n%s", text, output)
		}
		previous = index
	}
	stdout.Reset()
	option := 2
	exitCode := command.answerResolvedTaskQuestion(
		selector.Command,
		remote,
		remote.task.Summary,
		&option,
		nil,
		&stdout,
		&stderr,
	)

	if exitCode != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), successorQuestion) {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 1 {
		t.Fatalf("approval requests = %+v", remote.answerRequests)
	}
	request := remote.answerRequests[0]
	if len(request.Entries) != 1 || request.Entries[0].GetApprovalAnswer() == nil {
		t.Fatalf("approval batch request = %+v", request)
	}
	entry := request.Entries[0]
	if request.SessionId.GetSessionId() != sessionID || request.StepId != questionCommandStepID().String() ||
		entry.GetApprovalAnswer().Decision != promptpb.ApprovalDecision_APPROVAL_DECISION_ALLOW_ONCE ||
		entry.GetApprovalAnswer().Commentary != nil {
		t.Fatalf("approval request = %+v", request)
	}
	if len(remote.attentionRequests) != 3 {
		t.Fatalf("attention requests = %+v", remote.attentionRequests)
	}
	requireQuestionWatch(t, remote.stubQuestionCommandRemote, 1)
	if len(remote.listRequests) != 0 || len(remote.approvalRequests) != 0 {
		t.Fatal("Task access request reread Session prompts")
	}
}

func TestQuestionByTaskRejectsAmbiguousSessionsWithoutAnswering(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	taskID := "task-1"
	firstSessionID := uuid.NewString()
	secondSessionID := uuid.NewString()
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{},
		task: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{Id: taskID},
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{{
			Items: []*taskpb.AttentionItem{
				taskQuestionAttention(taskID, firstSessionID, "Planner", "ask-1", "Plan?", 1),
				taskQuestionAttention(taskID, secondSessionID, "Implementer", "ask-2", "Build?", 2),
			},
		}},
	}
	command := questionCommandWithTaskRemote(remote)
	option := 1

	var stdout, stderr bytes.Buffer
	exitCode := command.answerResolvedTaskQuestion(
		config.Command+" question",
		remote,
		&taskpb.TaskSummary{Id: taskID, ShortId: "KENT-335"},
		&option,
		nil,
		&stdout,
		&stderr,
	)

	if exitCode != 1 || stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout.String(), stderr.String())
	}
	if len(remote.answerRequests) != 0 {
		t.Fatalf("answer requests = %+v, want none", remote.answerRequests)
	}
}

func TestQuestionByTaskRejectsCurrentAgentSession(t *testing.T) {
	taskID := "task-1"
	sessionID := uuid.NewString()
	previous, present := os.LookupEnv(sessionenv.SessionIDEnv)
	if err := os.Setenv(sessionenv.SessionIDEnv, sessionID); err != nil {
		t.Fatalf("set %s: %v", sessionenv.SessionIDEnv, err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv(sessionenv.SessionIDEnv, previous)
		} else {
			_ = os.Unsetenv(sessionenv.SessionIDEnv)
		}
	})
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{},
		task: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{Id: taskID},
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{{
			Items: []*taskpb.AttentionItem{
				taskQuestionAttention(taskID, sessionID, "Current", "ask-1", "Continue?", 1),
			},
		}},
	}
	command := questionCommandWithTaskRemote(remote)

	exitCode := command.showResolvedTaskQuestion(
		config.Command+" question",
		remote,
		&taskpb.TaskSummary{Id: taskID, ShortId: "KENT-335"},
		io.Discard,
		io.Discard,
	)

	if exitCode != 2 {
		t.Fatalf("exit=%d, want usage error", exitCode)
	}
	remote.attentionResponses = []*taskpb.TaskAttentionListSuccess{{
		Items: []*taskpb.AttentionItem{
			taskQuestionAttention(taskID, sessionID, "Current", "ask-1", "Continue?", 1),
		},
	}}
	commentary := "Proceed"
	exitCode = command.answerResolvedTaskQuestion(
		config.Command+" question", remote, &taskpb.TaskSummary{Id: taskID, ShortId: "KENT-335"}, nil, &commentary, io.Discard, io.Discard,
	)
	if exitCode != 2 || len(remote.answerRequests) != 0 || len(remote.watchRequests) != 0 ||
		len(remote.listRequests) != 0 || len(remote.approvalRequests) != 0 {
		t.Fatalf("exit=%d remote=%+v", exitCode, remote.stubQuestionCommandRemote)
	}
}

func TestQuestionByTaskUsesOldestQuestionInSelectedSession(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	taskID := "task-1"
	sessionID := uuid.NewString()
	oldest := taskQuestionAttention(taskID, sessionID, "Implementer", "ask-old", "Older?", 1)
	oldestStepID := uuid.NewString()
	oldest.GetQuestion().Question.GetAsk().StepId = oldestStepID
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{},
		task: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{Id: taskID},
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{{
			Items: []*taskpb.AttentionItem{
				taskQuestionAttention(taskID, sessionID, "Implementer", "ask-new", "Newer?", 2),
				oldest,
			},
		}, {}},
	}
	command := questionCommandWithTaskRemote(remote)
	commentary := "Answer"

	exitCode := command.answerResolvedTaskQuestion(
		config.Command+" question",
		remote,
		&taskpb.TaskSummary{Id: taskID, ShortId: "KENT-335"},
		nil,
		&commentary,
		io.Discard,
		io.Discard,
	)

	if exitCode != 0 || len(remote.answerRequests) != 1 {
		t.Fatalf("exit=%d answer requests=%+v", exitCode, remote.answerRequests)
	}
	if entry := requireQuestionBatchEntry(t, remote.answerRequests[0]); entry.ToolCallId != "ask-old" {
		t.Fatalf("answered ask = %q, want oldest", entry.ToolCallId)
	}
	if remote.answerRequests[0].StepId != oldestStepID || remote.watchRequests[0].StepId != oldestStepID {
		t.Fatalf("answer/watch did not preserve Step identity: answer=%+v watch=%+v", remote.answerRequests[0], remote.watchRequests[0])
	}
}

func TestTaskQuestionCandidatesPreserveRecommendationAbsence(t *testing.T) {
	sessionID := uuid.NewString()
	withoutRecommendation := taskQuestionAttention(
		"task-1",
		sessionID,
		"Implementer",
		"ask-1",
		"First?",
		1,
	)
	withRecommendation := taskQuestionAttention(
		"task-1",
		sessionID,
		"Implementer",
		"ask-2",
		"Second?",
		2,
	)
	recommendedOptionIndex := int32(2)
	withRecommendation.GetQuestion().Question.GetAsk().RecommendedOptionIndex = &recommendedOptionIndex
	withRecommendation.GetQuestion().Question.GetAsk().Suggestions = []string{"One", "Two"}

	candidates, err := taskQuestionCandidates([]*taskpb.AttentionItem{
		withoutRecommendation,
		withRecommendation,
	})
	if err != nil {
		t.Fatalf("task question candidates: %v", err)
	}
	if len(candidates) != 1 || len(candidates[0].Questions) != 2 {
		t.Fatalf("task question candidates = %+v, want one Session with two Questions", candidates)
	}
	if candidates[0].Questions[0].RecommendedOptionIndex != nil {
		t.Fatalf(
			"absent recommendation = %v, want nil",
			*candidates[0].Questions[0].RecommendedOptionIndex,
		)
	}
	if got := candidates[0].Questions[1].RecommendedOptionIndex; got == nil || *got != 2 {
		t.Fatalf("present recommendation = %v, want 2", got)
	}
}

func TestTaskQuestionCandidatesPreservePromptIdentityAndBatch(t *testing.T) {
	sessionID := uuid.NewString()
	item := taskQuestionAttention("task-1", sessionID, "Implementer", "ask-1", "Choose?", 1)
	stepID, err := runtimeids.StepIDFromProto(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	shortID := int64(42)
	ask := item.GetQuestion().Question.GetAsk()
	ask.StepId = stepID.String()
	ask.ShortId = &shortID
	ask.Batch = &promptpb.QuestionBatch{
		ToolCallIds: []string{"ask-1", "ask-2"}, UnmaterializedCount: 3,
	}

	candidates, err := taskQuestionCandidates([]*taskpb.AttentionItem{item})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || len(candidates[0].Questions) != 1 {
		t.Fatalf("candidates = %+v", candidates)
	}
	question := candidates[0].Questions[0]
	if question.SessionID.String() != sessionID || question.StepID != stepID ||
		question.ShortID == nil || question.ShortID.Int64() != shortID || question.ToolCallID != "ask-1" {
		t.Fatalf("prompt identity = %+v", question)
	}
	if question.Batch == nil || question.Batch.UnmaterializedCount != 3 ||
		len(question.Batch.ToolCallIDs) != 2 ||
		question.Batch.ToolCallIDs[0] != "ask-1" || question.Batch.ToolCallIDs[1] != "ask-2" {
		t.Fatalf("prompt batch = %+v", question.Batch)
	}
}

func TestQuestionByTaskRejectsRetiredPromptWithoutSuccess(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()
	taskID := "task-1"
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{
			batchErr: serverapi.ErrPromptNotFound,
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{{
			Items: []*taskpb.AttentionItem{
				taskQuestionAttention(taskID, sessionID, "Implementer", "ask-1", "Continue?", 1),
			},
		}},
	}
	commentary := "Proceed"
	var stdout, stderr bytes.Buffer
	exitCode := questionCommandWithTaskRemote(remote).answerResolvedTaskQuestion(
		config.Command+" question", remote, &taskpb.TaskSummary{Id: taskID, ShortId: "KENT-335"}, nil, &commentary, &stdout, &stderr,
	)
	if exitCode != 1 || stdout.Len() != 0 || stderr.Len() == 0 ||
		len(remote.answerRequests) != 1 || len(remote.attentionRequests) != 1 ||
		len(remote.listRequests) != 0 || len(remote.approvalRequests) != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q remote=%+v", exitCode, stdout.String(), stderr.String(), remote)
	}
	requireQuestionWatch(t, remote.stubQuestionCommandRemote, 0)
}

func TestTaskQuestionCandidatesIgnoreNonQuestionAttention(t *testing.T) {
	approvalID := "transition-1"
	candidates, err := taskQuestionCandidates([]*taskpb.AttentionItem{{
		Detail: &taskpb.AttentionItem_Approval{Approval: &taskpb.ApprovalAttention{ApprovalId: approvalID}},
	}, {
		Detail: &taskpb.AttentionItem_InterruptedCurrentNode{InterruptedCurrentNode: &taskpb.InterruptedAttention{
			CurrentNode: &taskpb.AttentionCurrentNode{NodeId: "node-1"},
		}},
	}})
	if err != nil {
		t.Fatalf("task question candidates: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("transition approval candidates = %+v, want none", candidates)
	}
}

func TestQuestionByTaskResolvesGlobalShortID(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	remote := &stubQuestionTaskRemote{
		stubQuestionCommandRemote: &stubQuestionCommandRemote{},
		task: &taskpb.TaskDetail{
			Summary: &taskpb.TaskSummary{Id: "task-1", ShortId: "KENT-335"},
		},
		attentionResponses: []*taskpb.TaskAttentionListSuccess{{}},
	}
	command := questionCommandWithTaskRemote(remote)
	selector := questionTaskSelector("KENT-335")
	resolvedTask, err := resolveWorkflowTask(
		context.Background(),
		config.Connection{WorkspaceRoot: "."},
		remote,
		remote,
		selector.ProjectRef,
		*selector.TaskRef,
	)
	if err != nil {
		t.Fatalf("resolve task: %v", err)
	}

	exitCode := command.showResolvedTaskQuestion(
		selector.Command,
		remote,
		resolvedTask.Summary,
		io.Discard,
		io.Discard,
	)

	if exitCode != 0 || len(remote.taskRequests) != 1 {
		t.Fatalf("exit=%d task requests=%+v", exitCode, remote.taskRequests)
	}
	request := remote.taskRequests[0]
	if request.ProjectId != nil || request.GetShortId() != "KENT-335" {
		t.Fatalf("task request = %+v", request)
	}
}

func TestQuestionRequiresExactlyOneSelector(t *testing.T) {
	unsetSessionIDEnvironmentForTest(t)
	sessionID := uuid.NewString()

	for _, args := range [][]string{
		nil,
		{"--session", sessionID, "--task", "task-1"},
	} {
		exitCode := questionSubcommand(args, io.Discard, io.Discard)
		if exitCode != 2 {
			t.Fatalf("args=%v exit=%d, want usage error", args, exitCode)
		}
	}
}
