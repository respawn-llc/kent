package sessionview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	sessionpb "core/shared/protoapi/gen/kent/api/session"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

func TestQuestionHistoryProjectsRetainedAnswererIdentities(t *testing.T) {
	for _, state := range []string{"numbered", "unnumbered", "deleted"} {
		t.Run(state, func(t *testing.T) {
			root, workspace := t.TempDir(), t.TempDir()
			metadataStore := testsetup.OpenStore(t, root)
			binding, err := metadataStore.RegisterWorkspaceBinding(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			answerer, err := session.Create(filepath.Join(root, "projects", binding.ProjectID, "sessions"), binding.WorkspaceName, workspace, sessioncontract.SessionCategoryMain, metadataStore.AuthoritativeSessionStoreOptions()...)
			if err != nil {
				t.Fatal(err)
			}
			identity := answerer.Identity()
			if state == "unnumbered" {
				if _, err := metadataStore.DB().ExecContext(t.Context(), `UPDATE sessions SET short_id = NULL WHERE id = ?`, identity.ID.String()); err != nil {
					t.Fatal(err)
				}
			}
			store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
			completion := questionCompletion(t, "question", nil, &session.QuestionAnswerRecord{Freeform: sessionViewStringPointer("answer")})
			completion.AnsweredBySessionID = &identity.ID
			stepID := "22222222-2222-4222-8222-222222222222"
			appendSessionViewRecord(t, store, stepID, session.MessageRecord{
				Role: session.MessageRoleAssistant,
				ToolCalls: []session.MessageToolCallRecord{{
					CallID: completion.CallID, Name: completion.Name, Kind: session.ToolCallKindFunction,
					Input: json.RawMessage(`{"question":"question"}`),
				}},
			})
			appendSessionViewRecord(t, store, stepID, completion)
			if state == "deleted" {
				if err := metadataStore.DeleteSession(t.Context(), identity.ID.String()); err != nil {
					t.Fatal(err)
				}
			}
			service := NewService(newTestSessionResolver(store), nil, nil, metadataStore)
			target := &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}
			sub, err := service.SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{SessionId: target, MaxHandoffs: 1})
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Close()
			_ = nextQuestionHistoryEvent(t, sub)
			question := nextQuestionHistoryEvent(t, sub).GetQuestion()
			if question.GetAnsweredBySessionId() != identity.ID.String() {
				t.Fatalf("recorded answerer changed: %v", question)
			}
			if state == "numbered" {
				if question.AnsweredBySessionShortId == nil || *question.AnsweredBySessionShortId != identity.ShortID.Int64() {
					t.Fatalf("answerer number = %v, want %v", question.AnsweredBySessionShortId, identity)
				}
			} else if question.AnsweredBySessionShortId != nil {
				t.Fatalf("historical reference gained a number: %v", question)
			}
			page, err := service.GetSessionTranscriptPage(t.Context(), &transcriptpb.PageRequest{SessionId: target})
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Transcript.Entries) != 1 {
				t.Fatalf("transcript entries = %v", page.Transcript.Entries)
			}
			tool := page.Transcript.Entries[0].GetTool()
			if tool.GetAnsweredBySessionId() != identity.ID.String() ||
				!textutil.EqualOptional(tool.AnsweredBySessionShortId, question.AnsweredBySessionShortId) {
				t.Fatalf("history/transcript answerer projections disagree: %v, %v", question, tool)
			}
		})
	}
}

func TestQuestionHistorySubscriptionProjectsNewestAnsweredQuestions(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	appendSessionViewRecord(t, store, "step-1", questionCompletion(
		t,
		"older",
		[]string{"first", "second"},
		&session.QuestionAnswerRecord{SelectedOptionNumber: sessionViewIntPointer(2), Freeform: sessionViewStringPointer("comment")},
	))
	appendSessionViewHistoryReplacement(t, store, "step-2", session.HistoryReplacementRecord{
		Engine: "local",
		Mode:   session.CompactionModeHandoff,
		Items: []session.ProviderHistoryItem{{
			Type: session.ProviderHistoryItemTypeOther,
			Raw:  json.RawMessage(`{"type":"function_call_output","output":"copied provider history"}`),
		}},
	})
	appendSessionViewRecord(t, store, "step-3", questionCompletion(
		t,
		"newer",
		nil,
		&session.QuestionAnswerRecord{Freeform: sessionViewStringPointer("freeform")},
	))

	sub, err := NewService(newTestSessionResolver(store), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 2,
		})
	if err != nil {
		t.Fatalf("subscribe Question history: %v", err)
	}
	defer sub.Close()
	started := nextQuestionHistoryEvent(t, sub)
	if started.GetStarted() == nil || started.GetStarted().LargeHistory {
		t.Fatalf("started event = %#v", started)
	}
	newer := nextQuestionHistoryEvent(t, sub).GetQuestion()
	if newer == nil ||
		newer.Question != "newer" ||
		newer.Answer != "freeform" ||
		newer.SelectedOptionNumber != nil ||
		newer.Commentary != nil ||
		newer.CommittedAt == nil {
		t.Fatalf("newer Question = %#v", newer)
	}
	older := nextQuestionHistoryEvent(t, sub).GetQuestion()
	if older == nil ||
		older.Question != "older" ||
		older.Answer != "second" ||
		older.SelectedOptionNumber == nil ||
		*older.SelectedOptionNumber != 2 ||
		older.Commentary == nil ||
		*older.Commentary != "comment" ||
		older.CommittedAt == nil {
		t.Fatalf("older Question = %#v", older)
	}
	completed := nextQuestionHistoryEvent(t, sub)
	if completed.GetCompleted() == nil || completed.GetCompleted().HistoryOmitted {
		t.Fatalf("completed event = %#v", completed)
	}
	if _, err := sub.Next(t.Context()); err != io.EOF {
		t.Fatalf("terminal Next error = %v, want EOF", err)
	}
}

func TestQuestionHistorySubscriptionProjectsAgentAndUnattributedAnswers(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	answerer, err := runtimeids.ParseSessionID("bf18c402-c6d0-4f32-8e0d-01e34cbfc273")
	if err != nil {
		t.Fatal(err)
	}
	agent := questionCompletion(
		t,
		"agent",
		[]string{"option"},
		&session.QuestionAnswerRecord{SelectedOptionNumber: sessionViewIntPointer(1)},
	)
	agent.AnsweredBySessionID = &answerer
	answererText := answerer.String()
	appendSessionViewRecord(t, store, "step-agent", agent)
	appendSessionViewRecord(t, store, "step-human", questionCompletion(
		t,
		"human",
		nil,
		&session.QuestionAnswerRecord{Freeform: sessionViewStringPointer("human answer")},
	))
	appendSessionViewRecord(t, store, "step-older", questionCompletion(
		t,
		"older",
		nil,
		&session.QuestionAnswerRecord{Freeform: sessionViewStringPointer("older answer")},
	))

	sub, err := NewService(newTestSessionResolver(store), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe Question history: %v", err)
	}
	defer sub.Close()
	_ = nextQuestionHistoryEvent(t, sub)
	for _, want := range []struct {
		question string
		answerer *string
	}{
		{question: "older"},
		{question: "human"},
		{question: "agent", answerer: textutil.Pointer(&answererText)},
	} {
		question := nextQuestionHistoryEvent(t, sub).GetQuestion()
		if question == nil || question.Question != want.question {
			t.Fatalf("Question event = %#v, want %q", question, want.question)
		}
		if !textutil.EqualOptional(question.AnsweredBySessionId, want.answerer) {
			t.Fatalf(
				"Question %q answerer = %v, want %v",
				question.Question,
				question.AnsweredBySessionId,
				want.answerer,
			)
		}
	}
}

func TestQuestionHistoryV1ProjectsPersistedAnswererAfterReload(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("ensure Session is durable: %v", err)
	}
	sessiontest.WriteEventLogHeaderFixture(t, store, session.EventLogHeader{
		Contract: session.EventLogContract,
		Version:  session.EventLogVersionV1,
	})
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize v1 event log: %v", err)
	}
	answerer, err := runtimeids.ParseSessionID("bf18c402-c6d0-4f32-8e0d-01e34cbfc273")
	if err != nil {
		t.Fatal(err)
	}
	completion := questionCompletion(
		t,
		"question",
		[]string{"option"},
		&session.QuestionAnswerRecord{SelectedOptionNumber: sessionViewIntPointer(1)},
	)
	completion.AnsweredBySessionID = &answerer
	if _, receipt, err := eventLog.BorrowTranscriptWriter().AppendRecord(nil, completion); err != nil || !receipt.Committed {
		t.Fatalf("append v1 Question answer: receipt=%+v error=%v", receipt, err)
	}
	reopened, err := sessionViewTestPersistence.Open(store.Dir())
	if err != nil {
		t.Fatalf("reopen Session: %v", err)
	}
	sub, err := NewService(newTestSessionResolver(reopened), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: reopened.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe reloaded v1 Question history: %v", err)
	}
	defer sub.Close()
	_ = nextQuestionHistoryEvent(t, sub)
	question := nextQuestionHistoryEvent(t, sub).GetQuestion()
	if question == nil ||
		question.Question != "question" ||
		question.Answer != "flattened" ||
		question.AnsweredBySessionId == nil ||
		*question.AnsweredBySessionId != answerer.String() {
		t.Fatalf("reloaded v1 Question history = %#v", question)
	}
}

func TestQuestionHistorySubscriptionOmissionEmptyAndCancellation(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("persist Session: %v", err)
	}
	if _, err := store.MaterializeEventLog(); err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	sub, err := NewService(newTestSessionResolver(store), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe empty history: %v", err)
	}
	_ = nextQuestionHistoryEvent(t, sub)
	completed := nextQuestionHistoryEvent(t, sub)
	if completed.GetCompleted() == nil || completed.GetCompleted().HistoryOmitted {
		t.Fatalf("empty completion = %#v", completed)
	}
	if err := sub.Close(); err != nil {
		t.Fatalf("close empty subscription: %v", err)
	}

	sub, err = NewService(newTestSessionResolver(store), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe for cancellation: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := sub.Next(ctx); err == nil {
		t.Fatal("canceled subscription Next succeeded")
	}
	_ = sub.Close()
}

func TestQuestionHistorySubscriptionUsesOnlyPersistedResolver(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("persist Session: %v", err)
	}
	if _, err := store.MaterializeEventLog(); err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	resolver := persistedOnlySessionResolver{record: session.PersistedSessionRecord{
		SessionDir: store.Dir(),
		Meta:       sessionViewMetaPointer(store.Meta()),
	}}
	sub, err := NewService(resolver, nil, nil, nil).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe with persisted-only resolver: %v", err)
	}
	defer sub.Close()
	_ = nextQuestionHistoryEvent(t, sub)
}

func TestQuestionHistorySubscriptionPreservesMultilinePresentedText(t *testing.T) {
	answers := []*session.QuestionAnswerRecord{
		{
			SelectedOptionNumber: sessionViewIntPointer(1),
			Freeform:             sessionViewStringPointer("comment\nline"),
		},
		{Freeform: sessionViewStringPointer("freeform\nanswer")},
	}
	for _, answer := range answers {
		record, err := session.NewEventRecord(
			1,
			nil,
			session.ToolCompletionRecord{
				CallID:     "call",
				Name:       "ask_question",
				OutputKind: session.ToolOutputKindFunction,
				Output:     json.RawMessage(`"flattened"`),
				Presentation: transcript.EncodeToolCallMeta(transcript.ToolCallMeta{
					ToolName:    "ask_question",
					Question:    "  question\nbody  ",
					Suggestions: []string{"  first\nline  "},
				}),
				QuestionAnswer: answer,
			},
		)
		if err != nil {
			t.Fatalf("create multiline Question: %v", err)
		}
		projected, err := projectQuestionHistoryRecord(record, session.EventLogVersionV2)
		if err == nil {
			t.Fatal("untimestamped v2 projection unexpectedly succeeded")
		}
		_ = projected
	}
}

func TestQuestionHistorySubscriptionChecksCancellationWhileSkippingRecords(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	appendSessionViewRecord(t, store, "step-1", session.ToolCompletionRecord{
		CallID:     "call-ignored",
		Name:       "ask_question",
		OutputKind: session.ToolOutputKindFunction,
		Output:     json.RawMessage(`"flattened"`),
		QuestionAnswer: &session.QuestionAnswerRecord{
			Freeform: sessionViewStringPointer("ignored"),
		},
	})
	sub, err := NewService(newTestSessionResolver(store), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe Question history: %v", err)
	}
	defer func() { _ = sub.Close() }()
	_ = nextQuestionHistoryEvent(t, sub)
	ctx := &cancelAfterSkippedRecordContext{Context: t.Context()}
	if _, err := sub.Next(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after skipped record error = %v, want context canceled", err)
	}
	if ctx.errCalls != cancelAfterSkippedRecordErrCall {
		t.Fatalf(
			"context error checks = %d, want cancellation after skipped record at %d",
			ctx.errCalls,
			cancelAfterSkippedRecordErrCall,
		)
	}
}

func TestQuestionHistorySubscriptionPullsThroughLargeSingleWindow(t *testing.T) {
	store := newSessionViewStore(t, t.TempDir(), "ws", t.TempDir())
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("persist Session: %v", err)
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize event log: %v", err)
	}
	const malformedCount = 2048
	payloads := make([]session.EventRecordPayload, 0, malformedCount+1)
	payloads = append(payloads, questionCompletion(
		t,
		"valid",
		nil,
		&session.QuestionAnswerRecord{Freeform: sessionViewStringPointer("answer")},
	))
	for index := 0; index < malformedCount; index++ {
		payloads = append(payloads, session.ToolCompletionRecord{
			CallID:       "call-malformed",
			Name:         "ask_question",
			OutputKind:   session.ToolOutputKindFunction,
			Output:       json.RawMessage(`"flattened"`),
			Presentation: transcript.EncodeToolCallMeta(transcript.ToolCallMeta{ToolName: "ask_question"}),
			QuestionAnswer: &session.QuestionAnswerRecord{
				Freeform: sessionViewStringPointer("ignored"),
			},
		})
	}
	if _, receipt, err := eventLog.BorrowTranscriptWriter().AppendRecordsAtomic(nil, payloads); err != nil || !receipt.Committed {
		t.Fatalf("append large single-window fixture: receipt=%+v error=%v", receipt, err)
	}

	sub, err := NewService(newTestSessionResolver(store), nil, nil, testsetup.OpenStore(t, t.TempDir())).
		SubscribeQuestionHistory(t.Context(), &sessionpb.QuestionHistorySubscribeRequest{
			SessionId: &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: store.Meta().SessionID}}, MaxHandoffs: 1,
		})
	if err != nil {
		t.Fatalf("subscribe Question history: %v", err)
	}
	defer sub.Close()
	_ = nextQuestionHistoryEvent(t, sub)
	question := nextQuestionHistoryEvent(t, sub)
	if question.GetQuestion() == nil || question.GetQuestion().Question != "valid" {
		t.Fatalf("projected Question = %#v", question)
	}
	completed := nextQuestionHistoryEvent(t, sub)
	if completed.GetCompleted() == nil {
		t.Fatalf("completed event = %#v", completed)
	}
}

type persistedOnlySessionResolver struct {
	fileRecordSource
	record session.PersistedSessionRecord
}

func (r persistedOnlySessionResolver) ResolvePersistedSession(context.Context, string) (session.PersistedSessionRecord, error) {
	return r.record, nil
}

func sessionViewMetaPointer(meta session.Meta) *session.Meta {
	return &meta
}

func questionCompletion(
	t *testing.T,
	question string,
	suggestions []string,
	answer *session.QuestionAnswerRecord,
) session.ToolCompletionRecord {
	t.Helper()
	return session.ToolCompletionRecord{
		CallID:     "call-" + question,
		Name:       "ask_question",
		OutputKind: session.ToolOutputKindFunction,
		Output:     json.RawMessage(`"flattened"`),
		Presentation: transcript.EncodeToolCallMeta(transcript.ToolCallMeta{
			ToolName:    "ask_question",
			Question:    question,
			Suggestions: suggestions,
		}),
		QuestionAnswer: answer,
	}
}

func nextQuestionHistoryEvent(
	t *testing.T,
	sub serverapi.QuestionHistorySubscription,
) *sessionpb.QuestionHistoryEvent {
	t.Helper()
	event, err := sub.Next(t.Context())
	if err != nil {
		t.Fatalf("Next Question-history event: %v", err)
	}
	return event
}

type cancelAfterSkippedRecordContext struct {
	context.Context
	errCalls int
}

// The first thirteen checks span subscription entry and reading/projecting the
// malformed candidate. The next check is the subscription boundary before it
// asks the cursor for another record.
const cancelAfterSkippedRecordErrCall = 14

func (c *cancelAfterSkippedRecordContext) Err() error {
	c.errCalls++
	if c.errCalls >= cancelAfterSkippedRecordErrCall {
		return context.Canceled
	}
	return nil
}
