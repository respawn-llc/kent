package runtimeview

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"core/internal/testharness/scriptedllm"
	"core/server/agentruntime"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/authmodel"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	runtimepb "core/shared/protoapi/gen/kent/api/runtime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/rollbacktarget"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	patchformat "core/shared/transcriptmodel/patchformat"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestTranscriptFinishProjectsNamedDispatchMissingCredentials(t *testing.T) {
	connection := config.ConnectionID("nightly-dev")
	event := runtime.Event{
		Kind:   runtime.EventRunStateChanged,
		StepID: proto.String(uuid.NewString()),
		RunState: &runtime.RunState{
			ActiveKind: runtime.ActiveKindUserTurn,
			Status:     runtime.RunStatusFailed,
			Failure:    &llmerrors.AuthError{ConnectionID: &connection, Err: fmt.Errorf("private dispatch detail: %w", auth.ErrAuthNotConfigured)},
		},
	}
	events, err := PrepareTranscriptEvent(event).Messages(nil)
	if err != nil || len(events) != 1 {
		t.Fatalf("finish projection = %v, %v", events, err)
	}
	want := &transcriptpb.StepFailure{Reason: &transcriptpb.StepFailure_SignIn{
		SignIn: &transcriptpb.StepSignIn{ConnectionId: proto.String(string(connection))},
	}}
	if !proto.Equal(events[0].GetStepState().GetFailure(), want) {
		t.Fatalf("named dispatch auth failure = %v", events[0].GetStepState().GetFailure())
	}
	event.RunState.Failure = &llmerrors.AuthError{Err: auth.ErrAuthNotConfigured}
	events, err = PrepareTranscriptEvent(event).Messages(nil)
	if err != nil || len(events) != 1 {
		t.Fatalf("unnamed finish projection = %v, %v", events, err)
	}
	if events[0].GetStepState().GetFailure().GetSignIn() == nil {
		t.Fatalf("unnamed dispatch auth failure = %v", events[0].GetStepState().GetFailure())
	}
	event.RunState.Failure = auth.ErrAuthNotConfigured
	events, err = PrepareTranscriptEvent(event).Messages(nil)
	if err != nil || len(events) != 1 || events[0].GetStepState().GetFailure().GetSignIn() == nil {
		t.Fatalf("bare missing credentials = %v, %v", events, err)
	}
	event.RunState.Failure = &llmerrors.ProviderAPIError{
		Code: llmerrors.UnifiedErrorCodeProtocolVersion, Message: "private provider payload",
	}
	events, err = PrepareTranscriptEvent(event).Messages(nil)
	if err != nil || len(events) != 1 {
		t.Fatalf("provider version finish = %v, %v", events, err)
	}
	want = &transcriptpb.StepFailure{Reason: &transcriptpb.StepFailure_UpdateKent{UpdateKent: &emptypb.Empty{}}}
	if !proto.Equal(events[0].GetStepState().GetFailure(), want) {
		t.Fatalf("provider version finish exported more than update guidance: %v", events[0])
	}
	for _, causes := range [][]error{nil, {&llmerrors.ProviderAPIError{Code: llmerrors.UnifiedErrorCodeAuthentication}}} {
		event.RunState.Failure = &llmerrors.ConnectionsUnavailableError{
			Members: []llmerrors.UnavailableConnection{{ID: connection}},
			Causes:  causes,
		}
		events, err = PrepareTranscriptEvent(event).Messages(nil)
		if err != nil || len(events) != 1 {
			t.Fatalf("aggregate finish = %v, %v", events, err)
		}
		failure := events[0].GetStepState().GetFailure()
		if failure.GetConnectionsUnavailable() == nil || protoapi.Validate(failure) != nil {
			t.Fatalf("expected only the validated aggregate reason, got %v", failure)
		}
	}
}

func TestTranscriptAgentTurnClassificationIsFinishOnly(t *testing.T) {
	for _, tc := range []struct {
		status runtime.RunStatus
		finish bool
	}{
		{runtime.RunStatusRunning, false},
		{runtime.RunStatusCompleted, true},
	} {
		events, err := PrepareTranscriptEvent(runtime.Event{
			Kind:   runtime.EventRunStateChanged,
			StepID: proto.String(uuid.NewString()),
			RunState: &runtime.RunState{
				ActiveKind: runtime.ActiveKindUserTurn,
				Status:     tc.status,
			},
		}).Messages(nil)
		if err != nil || len(events) != 1 {
			t.Fatalf("%s projection = %v, %v", tc.status, events, err)
		}
		state := events[0].GetStepState()
		if state.GetIsAgentTurnFinish() != tc.finish {
			t.Fatalf("%s projected Turn finish = %t, want %t", tc.status, state.GetIsAgentTurnFinish(), tc.finish)
		}
		if err := protoapi.Validate(state); err != nil {
			t.Fatal(err)
		}
		if !tc.finish {
			state.IsAgentTurnFinish = true
			if err := protoapi.Validate(state); err == nil {
				t.Fatal("started event accepted a Turn finish")
			}
		}
	}
}

func assertTranscriptRoundTrip(t *testing.T, message *transcriptpb.Message) {
	t.Helper()
	if err := protoapi.Validate(message); err != nil {
		t.Fatalf("validate transcript: %v", err)
	}
	encoded, err := proto.Marshal(message)
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	decoded := new(transcriptpb.Message)
	if err := proto.Unmarshal(encoded, decoded); err != nil {
		t.Fatalf("unmarshal transcript: %v", err)
	}
	if err := protoapi.Validate(decoded); err != nil {
		t.Fatalf("validate decoded transcript: %v", err)
	}
	if !proto.Equal(message, decoded) {
		t.Fatalf("transcript binary round trip differs: got %v want %v", decoded, message)
	}
}

func TestSavedWebSearchFamilyProjectionPreservesResultFacts(t *testing.T) {
	meta := &transcript.ToolCallMeta{
		ToolName: string(toolspec.ToolWebSearch), Presentation: transcript.ToolPresentationDefault,
		RenderBehavior: transcript.ToolCallRenderBehaviorDefault, Command: "saved query",
		CompactText: "saved compact query", OutputTruncated: true,
	}
	saved := *meta
	starts, err := transcriptToolStartsFromRuntime([]runtime.TranscriptLiveToolStart{{
		StepID: "22222222-2222-4222-8222-222222222222", ToolCallID: "saved-search",
		ToolName: meta.ToolName, Presentation: meta,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) != 1 || starts[0].Presentation.Presentation != transcriptpb.ToolPresentationKind_TOOL_PRESENTATION_KIND_WEB_SEARCH {
		t.Fatalf("projected Web Search start = %v", starts)
	}
	locator := transcript.CommittedRowLocator{EventSequence: 17, RowOrdinal: 1}
	detail := &transcript.WebSearchDetail{
		Action: transcript.WebSearchSearch{Queries: []string{"first query", "second query"}},
		Results: []transcript.WebSearchResult{{
			Title: textutil.Value("saved title"), Destination: textutil.Value("https://example.com"),
		}},
		Sources: []string{"https://example.com"},
	}
	fact := runtime.TranscriptCommittedRowFact{
		Kind: runtime.TranscriptCommittedRowFactTool, Locator: locator,
		Visibility: transcript.EntryVisibilityOngoingCollapsed, Integrity: transcript.RowIntegrityValid,
		Tool: &runtime.TranscriptToolRowFact{
			ToolCallID: "saved-search", ToolName: meta.ToolName, Presentation: meta,
			WebSearch: detail, IsError: false,
		},
	}
	row, err := transcriptRowFromFact(fact, nil)
	if err != nil {
		t.Fatal(err)
	}
	adapted := protoapi.ToolPresentationFromProto(meta.ToolName, row.GetTool().Presentation)
	if adapted.Presentation != transcript.ToolPresentationWebSearch {
		t.Fatalf("saved search family = %q", adapted.Presentation)
	}
	expectedDetail, err := webSearchDetailToProto(detail)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(row.GetTool().WebSearch, expectedDetail) ||
		row.Locator.EventSequence != locator.EventSequence || int64(row.Locator.RowOrdinal) != locator.RowOrdinal ||
		row.GetTool().GetToolCallId() != string(fact.Tool.ToolCallID) {
		t.Fatalf("saved search result facts changed: %v", row)
	}
	adapted.Presentation = saved.Presentation
	if !reflect.DeepEqual(*adapted, saved) || !reflect.DeepEqual(*meta, saved) {
		t.Fatalf("reprojection changed saved metadata: source=%+v adapted=%+v", meta, adapted)
	}
}

func TestTranscriptProjectionOwnsNestedDeletionPresentation(t *testing.T) {
	id := patchformat.WholeFileDeletionOperationID{HunkOrdinal: 0}
	removed := 3
	source := &transcript.ToolCallMeta{
		ToolName: "patch",
		PatchPresentation: &patchformat.Presentation{
			Variant: patchformat.PresentationVariantChanges,
			Changes: &patchformat.Changes{
				Files: []patchformat.FileChange{
					{
						Path:    patchformat.Path{Absolute: "/workspace/target.txt", Relative: "target.txt"},
						Removed: &removed,
						Operations: []patchformat.FileOperation{
							{
								Kind: patchformat.FileOperationDelete,
								Deletion: &patchformat.WholeFileDeletionOperation{
									ID: id,
									Disposition: &patchformat.WholeFileDeletionDisposition{
										PhysicalGroup: patchformat.WholeFileDeletionGroupID{FirstOperation: id},
										Removed:       3,
									},
								},
							},
						},
					},
				},
			},
		},
	}

	projected, err := ToolPresentationToProto(source)
	if err != nil {
		t.Fatalf("project tool presentation: %v", err)
	}
	deletion := projected.PatchPresentation.GetChanges().Files[0].Operations[0].GetDelete()
	deletion.Disposition.Removed = 9
	deletion.Disposition.PhysicalGroup.FirstOperation.HunkOrdinal = 4

	disposition := source.PatchPresentation.Changes.Files[0].Operations[0].Deletion.Disposition
	if disposition == nil || disposition.Removed != 3 ||
		disposition.PhysicalGroup.FirstOperation.HunkOrdinal != 0 {
		t.Fatalf("runtimeview clone aliased nested deletion metadata: %+v", disposition)
	}
}

func TestShellInputPresentationProjectsThroughLiveStartAndCompletion(t *testing.T) {
	inputText := "  first line\nsecond line  "
	metaValue := tools.BuildCallTranscriptMeta(
		string(toolspec.ToolWriteStdin),
		tools.ToolCallContext{},
		json.RawMessage(`{"session_id":12,"chars":"  first line\nsecond line  "}`),
	)
	meta := &metaValue
	if meta.ShellInput == nil || *meta.ShellInput != inputText {
		t.Fatalf("Shell input call metadata = %+v", meta)
	}

	starts, err := transcriptToolStartsFromRuntime([]runtime.TranscriptLiveToolStart{{
		StepID:       "22222222-2222-4222-8222-222222222222",
		ToolCallID:   "stdin-live",
		ToolName:     string(toolspec.ToolWriteStdin),
		Presentation: meta,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) != 1 || starts[0].Presentation == nil || starts[0].Presentation.ShellInput == nil {
		t.Fatalf("live Shell input start = %v", starts)
	}
	if got := *starts[0].Presentation.ShellInput; got != inputText {
		t.Fatalf("live Shell input start text = %q, want %q", got, inputText)
	}

	row, err := transcriptRowFromFact(runtime.TranscriptCommittedRowFact{
		Kind:       runtime.TranscriptCommittedRowFactTool,
		Visibility: transcript.EntryVisibilityOngoingCollapsed,
		Integrity:  transcript.RowIntegrityValid,
		Locator:    transcript.CommittedRowLocator{EventSequence: 1, RowOrdinal: 1},
		Tool: &runtime.TranscriptToolRowFact{
			ToolCallID:   "stdin-live",
			ToolName:     string(toolspec.ToolWriteStdin),
			Presentation: meta,
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if row.GetTool() == nil || row.GetTool().Presentation == nil || row.GetTool().Presentation.ShellInput == nil {
		t.Fatalf("live Shell input completion = %v", row)
	}
	if got := *row.GetTool().Presentation.ShellInput; got != inputText {
		t.Fatalf("live Shell input completion text = %q, want %q", got, inputText)
	}
}

func TestShellInputPresentationPreservesWhitespaceOnlyInput(t *testing.T) {
	inputText := " \t\n "
	meta := tools.BuildCallTranscriptMeta(
		string(toolspec.ToolWriteStdin),
		tools.ToolCallContext{},
		json.RawMessage(`{"session_id":12,"chars":" \t\n "}`),
	)

	projected, err := ToolPresentationToProto(&meta)
	if err != nil {
		t.Fatal(err)
	}
	if projected.ShellInput == nil || *projected.ShellInput != inputText {
		t.Fatalf("whitespace-only Shell input = %v, want %q", projected.ShellInput, inputText)
	}
}

func TestShellInputPollPresentationOmitsInput(t *testing.T) {
	meta := tools.BuildCallTranscriptMeta(
		string(toolspec.ToolWriteStdin),
		tools.ToolCallContext{},
		json.RawMessage(`{"session_id":12,"yield_time_ms":1000}`),
	)
	expectedSummary := meta.CompactText

	projected, err := ToolPresentationToProto(&meta)
	if err != nil {
		t.Fatal(err)
	}
	if projected.ShellInput != nil {
		t.Fatalf("poll Shell input = %q, want absent", *projected.ShellInput)
	}
	if projected.GetShellSessionId() != 12 || projected.GetShellPollMs() != 1000 {
		t.Fatalf("poll lost its target or wait: %v", projected)
	}
	if projected.GetCompactText() != expectedSummary {
		t.Fatalf("poll compact summary = %q, want supplied summary %q", projected.GetCompactText(), expectedSummary)
	}
}

func TestTranscriptCacheWarningProjectionPreservesAbsentTokenLoss(t *testing.T) {
	notice, err := transcriptNoticeFromFact(nil, &runtime.TranscriptNoticeRowFact{
		Reason:   transcript.NoticeReasonCacheWarning,
		Severity: transcript.NoticeSeverityWarning,
		CacheWarning: &runtime.TranscriptCacheWarningFact{
			Scope:      string(transcript.CacheWarningScopeConversation),
			Reason:     string(transcript.CacheWarningReasonCompaction),
			Visibility: transcript.EntryVisibilityOngoing,
		},
	})
	if err != nil {
		t.Fatalf("project cache warning: %v", err)
	}
	if notice.CacheWarning == nil {
		t.Fatal("cache-warning projection is absent")
	}
	if notice.CacheWarning.LostInputTokens != nil {
		t.Fatalf("projected absent token loss = %v, want nil", *notice.CacheWarning.LostInputTokens)
	}
}

func TestTranscriptProviderModelMismatchProjectionPreservesTypedFacts(t *testing.T) {
	mismatch := transcript.ProviderModelMismatchNotice{
		RequestedModel: "requested-model",
		ServedModel:    "served-model",
	}
	notice, err := transcriptNoticeFromFact(nil, &runtime.TranscriptNoticeRowFact{
		Reason:                transcript.NoticeReasonProviderModelMismatch,
		Severity:              transcript.NoticeSeverityWarning,
		ProviderModelMismatch: &mismatch,
	})
	if err != nil {
		t.Fatalf("project model mismatch: %v", err)
	}
	if notice.ProviderModelMismatch == nil ||
		notice.ProviderModelMismatch.RequestedModel != mismatch.RequestedModel ||
		notice.ProviderModelMismatch.ServedModel != mismatch.ServedModel {
		t.Fatalf("provider-model mismatch projection = %+v, want %+v", notice.ProviderModelMismatch, mismatch)
	}
}

func TestTranscriptCompactionProjectionCarriesTypedFactsWithoutServerPresentation(t *testing.T) {
	count := 2
	detail := "provider summary"
	notice, err := transcriptNoticeFromFact(nil, &runtime.TranscriptNoticeRowFact{
		Reason:      transcript.NoticeReasonCompaction,
		Severity:    transcript.NoticeSeverityInfo,
		MessageType: llm.MessageTypeCompactionSummary,
		Compaction: &runtime.TranscriptCompactionNoticeFact{
			Count:  &count,
			Detail: &detail,
		},
	})
	if err != nil {
		t.Fatalf("project compaction: %v", err)
	}
	if notice.Compaction == nil ||
		notice.Compaction.Count == nil ||
		*notice.Compaction.Count != int32(count) ||
		notice.Compaction.Detail == nil ||
		*notice.Compaction.Detail != detail {
		t.Fatalf("compaction projection = %+v", notice.Compaction)
	}
	if notice.CompactLabel != nil || notice.CondensedText != nil || notice.Diagnostic != nil {
		t.Fatalf("server-authored compaction presentation leaked into client contract: %+v", notice)
	}
}

func TestTranscriptPreservedInstructionsRoundTrip(t *testing.T) {
	instructions := &runtime.PreservedInstructions{Count: 2, Body: "  Saved introduction\n\n09:30 Keep tests green.\nPreserve this line break.\n09:31   Keep indentation.  \n"}
	notice, err := transcriptNoticeFromFact(nil, &runtime.TranscriptNoticeRowFact{
		Reason:                transcript.NoticeReasonPreservedInstructions,
		Severity:              transcript.NoticeSeverityInfo,
		PreservedInstructions: instructions,
	})
	if err != nil {
		t.Fatalf("project preserved instructions: %v", err)
	}
	if err := protoapi.Validate(notice); err != nil {
		t.Fatalf("validate preserved instructions: %v", err)
	}
	encoded, err := proto.Marshal(notice)
	if err != nil {
		t.Fatal(err)
	}
	decoded := new(transcriptpb.NoticeRow)
	if err := proto.Unmarshal(encoded, decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Reason != transcriptpb.NoticeReason_NOTICE_REASON_PRESERVED_INSTRUCTIONS ||
		decoded.PreservedInstructions.GetBody() != instructions.Body || int(decoded.PreservedInstructions.GetCount()) != instructions.Count {
		t.Fatalf("decoded notice = %v", decoded)
	}
}

func TestTranscriptPendingWorkTechnicalRestorationProjection(t *testing.T) {
	itemID := runtimeids.NewQueueItemID()
	restoration := runtimeinput.PendingWorkTechnicalRestoration{
		ItemID:         itemID,
		Kind:           runtimeinput.PendingWorkItemKindWorktreeTransition,
		CanonicalInput: "/wt leave",
	}
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                   runtime.EventPendingWorkRestored,
		PendingWorkRestoration: &restoration,
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project pending work restoration: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("technical restoration messages = %+v, want one", messages)
	}
	projected := messages[0].GetPendingWorkRestored()
	want := &transcriptpb.PendingWorkTechnicalRestoration{
		ItemId:         itemID.String(),
		Kind:           runtimepb.PendingWorkItemKind_PENDING_WORK_ITEM_KIND_WORKTREE_TRANSITION,
		CanonicalInput: restoration.CanonicalInput,
	}
	if !proto.Equal(projected.Restoration, want) {
		t.Fatalf("projected technical restoration = %+v, want %+v", projected.Restoration, restoration)
	}
}

func TestTranscriptPendingWorkChangedProjectionCarriesNoCollection(t *testing.T) {
	messages, err := PrepareTranscriptEvent(runtime.Event{Kind: runtime.EventPendingWorkChanged}).Messages(nil)
	if err != nil {
		t.Fatalf("project pending work change: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("Pending Work Changed messages = %+v, want one", messages)
	}
	if messages[0].GetPendingWorkChanged() == nil {
		t.Fatalf("Pending Work Changed event = %v", messages[0])
	}
}

func TestTranscriptHydrationPreservesDeletionDispositionPresence(t *testing.T) {
	id := patchformat.WholeFileDeletionOperationID{HunkOrdinal: 0}
	tests := []struct {
		name        string
		disposition *patchformat.WholeFileDeletionDisposition
		wantRemoved *int
	}{
		{name: "absent"},
		{
			name: "present zero",
			disposition: &patchformat.WholeFileDeletionDisposition{
				PhysicalGroup: patchformat.WholeFileDeletionGroupID{FirstOperation: id},
				Removed:       0,
			},
			wantRemoved: textutil.Value(0),
		},
		{
			name: "present positive",
			disposition: &patchformat.WholeFileDeletionDisposition{
				PhysicalGroup: patchformat.WholeFileDeletionGroupID{FirstOperation: id},
				Removed:       4,
			},
			wantRemoved: textutil.Value(4),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var removed *int
			if test.disposition != nil {
				removed = textutil.Value(test.disposition.Removed)
			}
			hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{}, []runtime.TranscriptCommittedRowFact{{
				StepID:     runtimeStepIDPointer(transcriptProjectionStepID),
				Visibility: transcript.EntryVisibilityOngoingCollapsed,
				Integrity:  transcript.RowIntegrityValid,
				Kind:       runtime.TranscriptCommittedRowFactTool,
				Locator:    transcript.CommittedRowLocator{EventSequence: 1, RowOrdinal: 1},
				Provenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 1},
				Tool: &runtime.TranscriptToolRowFact{
					ToolCallID: "call-delete",
					ToolName:   "patch",
					Presentation: &transcript.ToolCallMeta{
						ToolName:       "patch",
						Presentation:   transcript.ToolPresentationDefault,
						RenderBehavior: transcript.ToolCallRenderBehaviorDefault,
						PatchPresentation: &patchformat.Presentation{
							Variant: patchformat.PresentationVariantChanges,
							Changes: &patchformat.Changes{
								Files: []patchformat.FileChange{
									{
										Path:    patchformat.Path{Absolute: "/workspace/target.txt", Relative: "target.txt"},
										Removed: removed,
										Operations: []patchformat.FileOperation{
											{
												Kind: patchformat.FileOperationDelete,
												Deletion: &patchformat.WholeFileDeletionOperation{
													ID:          id,
													Disposition: test.disposition,
												},
											},
										},
									},
								},
							},
						},
					},
				},
			}},
			)
			if len(hydration.TailSegment.Entries) != 1 ||
				hydration.TailSegment.Entries[0].GetTool() == nil ||
				hydration.TailSegment.Entries[0].GetTool().Presentation == nil ||
				hydration.TailSegment.Entries[0].GetTool().Presentation.PatchPresentation == nil ||
				hydration.TailSegment.Entries[0].GetTool().Presentation.PatchPresentation.GetChanges() == nil {
				t.Fatalf("projected deletion row = %+v", hydration.TailSegment.Entries)
			}
			file := hydration.TailSegment.Entries[0].GetTool().Presentation.PatchPresentation.GetChanges().Files[0]
			projectedRemoved := file.Removed
			disposition := file.Operations[0].GetDelete().Disposition
			if test.wantRemoved == nil {
				if projectedRemoved != nil || disposition != nil {
					t.Fatalf("projected deletion = %v, want absent count and disposition", file)
				}
				return
			}
			if projectedRemoved == nil || *projectedRemoved != int32(*test.wantRemoved) ||
				disposition == nil || disposition.Removed != int32(*test.wantRemoved) {
				t.Fatalf("projected deletion = %v, want removed %d", file, *test.wantRemoved)
			}
		})
	}
}

const (
	transcriptProjectionStepID = "10000000-0000-4000-8000-000000000012"
)

func mustTranscriptHydration(t *testing.T, snapshot runtime.TranscriptHydrationSnapshot, committedRows []runtime.TranscriptCommittedRowFact) *transcriptpb.Hydration {
	t.Helper()
	tailSegment, err := TranscriptSegment{transcriptRows: committedRows}.Tail(nil)
	if err != nil {
		t.Fatalf("project transcript hydration tail: %v", err)
	}
	hydration, err := TranscriptHydrationFromSnapshotChecked(snapshot, tailSegment)
	if err != nil {
		t.Fatalf("TranscriptHydrationFromSnapshot: %v", err)
	}
	return hydration
}

func TestTranscriptHydrationCarriesRuntimeNativeAssistantStreamIdentity(t *testing.T) {
	streamID := uuid.MustParse("f84c7d21-4c94-4a54-87fd-b41f5bd01d38")
	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{
		ActiveAssistants: []runtime.AssistantStreamSnapshot{{
			Text: "hello", Metadata: runtime.AssistantStreamMetadata{StepID: transcriptProjectionStepID},
			StreamID: streamID, Phase: llm.MessagePhaseFinal,
		}},
	}, nil)

	if len(hydration.ActiveAssistants) != 1 {
		t.Fatal("expected active assistant stream in hydration")
	}
	if got := hydration.ActiveAssistants[0].StreamId; got != streamID.String() {
		t.Fatalf("active assistant stream id = %q, want %q", got, streamID.String())
	}
	if hydration.ActiveAssistants[0].Text != "hello" {
		t.Fatalf("active assistant stream text = %q, want hello", hydration.ActiveAssistants[0].Text)
	}
	if hydration.ActiveAssistants[0].Phase != transcriptpb.AssistantPhase_ASSISTANT_PHASE_FINAL {
		t.Fatalf("active assistant stream phase = %q, want final", hydration.ActiveAssistants[0].Phase)
	}
}

func TestTranscriptHydrationProjectsRuntimeOwnedFacts(t *testing.T) {
	goalTime := time.Date(2026, time.July, 20, 10, 0, 0, 0, time.UTC)
	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{
		ActiveThinkingStatus: &runtime.TranscriptThinkingStatusState{
			StepID: transcriptProjectionStepID, Text: "Planning",
		},
		ActiveReasoningTraces: []runtime.TranscriptReasoningTraceState{{
			StepID: transcriptProjectionStepID,
			Identity: runtime.TranscriptReasoningTraceIdentity{Kent: func() *runtimeids.ReasoningTraceID {
				id := runtimeids.NewReasoningTraceID()
				return &id
			}()},
			Text: "inspect",
		}},
		InFlightTools:    []runtime.TranscriptLiveToolStart{{StepID: transcriptProjectionStepID, ToolCallID: "call-1", ToolName: "shell"}},
		ActiveCompaction: &runtime.TranscriptCompactionState{StepID: transcriptProjectionStepID, Mode: "auto", Count: 3},
		ContextUsage:     &runtime.ContextUsage{UsedTokens: 123, WindowTokens: 4000, CacheHitPercent: 25, HasCacheHitPercentage: true},
		Goal:             &session.GoalState{ID: "goal-1", Objective: "ship", Status: session.GoalStatusActive, CreatedAt: goalTime, UpdatedAt: goalTime},
	}, nil)

	if hydration.ActiveThinkingStatus == nil || hydration.ActiveThinkingStatus.Text != "Planning" ||
		len(hydration.ActiveReasoningTraces) != 1 || hydration.ActiveReasoningTraces[0].Text != "inspect" {
		t.Fatalf("reasoning = status %+v traces %+v", hydration.ActiveThinkingStatus, hydration.ActiveReasoningTraces)
	}
	if len(hydration.InFlightTools) != 1 || hydration.InFlightTools[0].ToolCallId != "call-1" {
		t.Fatalf("tools = %+v", hydration.InFlightTools)
	}
	if hydration.ActiveCompaction == nil || hydration.ActiveCompaction.Count != 3 {
		t.Fatalf("compaction = %+v", hydration.ActiveCompaction)
	}
	if hydration.ContextUsage == nil || hydration.ContextUsage.CacheHitPercent == nil ||
		*hydration.ContextUsage.CacheHitPercent != 25 || hydration.GoalStatus == nil ||
		hydration.GoalStatus.Goal == nil {
		t.Fatalf("usage/goal = usage %+v goal %+v", hydration.ContextUsage, hydration.GoalStatus)
	}
}

func TestTranscriptReasoningHydrationAndLivePreserveOrderedIdentities(t *testing.T) {
	firstIndex, secondIndex := int64(0), int64(1)
	firstID := runtimeids.NewReasoningTraceID()
	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{
		ActiveReasoningTraces: []runtime.TranscriptReasoningTraceState{
			{StepID: transcriptProjectionStepID, Identity: runtime.TranscriptReasoningTraceIdentity{Kent: &firstID}, Text: "first"},
			{StepID: transcriptProjectionStepID, Identity: runtime.TranscriptReasoningTraceIdentity{Provider: &llm.ReasoningItemIdentity{ItemID: "second", PartIndex: &secondIndex}}, Text: "second"},
		},
	}, nil)

	if len(hydration.ActiveReasoningTraces) != 2 || hydration.ActiveReasoningTraces[0].Identity.GetKentTraceId() != firstID.String() ||
		hydration.ActiveReasoningTraces[1].Identity.GetProvider() == nil {
		t.Fatalf("hydrated reasoning order = %+v", hydration.ActiveReasoningTraces)
	}
	output := int64(0)
	firstLive, err := PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventReasoningDelta, StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		ReasoningDelta: &llm.ReasoningSummaryDelta{
			SourceCoordinate: &llm.ReasoningSourceCoordinate{OutputIndex: &output, PartIndex: &firstIndex},
			Text:             "first",
		},
		ReasoningTraceIdentity: &runtime.TranscriptReasoningTraceIdentity{Kent: &firstID},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project first live reasoning event: %v", err)
	}
	secondLive, err := PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventReasoningDelta, StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		ReasoningDelta: &llm.ReasoningSummaryDelta{
			SourceCoordinate: &llm.ReasoningSourceCoordinate{OutputIndex: &output, PartIndex: &secondIndex},
			Text:             "second",
		},
		ReasoningTraceIdentity: &runtime.TranscriptReasoningTraceIdentity{
			Provider: &llm.ReasoningItemIdentity{ItemID: "second", PartIndex: &secondIndex},
		},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project second live reasoning event: %v", err)
	}
	live := append(firstLive, secondLive...)
	if len(live) != 2 {
		t.Fatalf("live reasoning messages = %+v", live)
	}
	for index, event := range live {
		update := event.GetReasoningTraceUpdate()
		hydrated := hydration.ActiveReasoningTraces[index]
		if !proto.Equal(update.Identity, hydrated.Identity) ||
			update.Text != hydrated.Text {
			t.Fatalf("live/hydration reasoning mismatch at %d: live=%+v hydration=%+v", index, update, hydrated)
		}
	}
}

func TestTranscriptThinkingStatusIsNeverProjectedAsReasoningTrace(t *testing.T) {
	status := &llm.ReasoningStatus{Text: "checking"}
	events, err := PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventReasoningDelta, StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		ReasoningDelta: &llm.ReasoningSummaryDelta{CurrentStatus: status},
	}).Messages(nil)

	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].GetThinkingStatusUpdate() == nil {
		t.Fatalf("status-only update generated transcript content: %+v", events)
	}
	identity := runtimeids.NewReasoningTraceID()
	events, err = PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventReasoningDelta, StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		ReasoningDelta:         &llm.ReasoningSummaryDelta{CurrentStatus: status, Text: "actual reasoning"},
		ReasoningTraceIdentity: &runtime.TranscriptReasoningTraceIdentity{Kent: &identity},
	}).Messages(nil)

	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].GetThinkingStatusUpdate() == nil ||
		events[1].GetReasoningTraceUpdate() == nil || events[1].GetReasoningTraceUpdate().Text != "actual reasoning" {
		t.Fatalf("status and real reasoning lost their separate channels: %+v", events)
	}
}

func TestTranscriptCommittedRowsPreserveRuntimeVisibility(t *testing.T) {
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                runtime.EventLocalEntryAdded,
		StepID:              runtimeStepIDPointer(transcriptProjectionStepID),
		LocalEntryProjected: true,
		LocalEntry: &runtime.ChatEntry{
			Visibility: transcript.EntryVisibilityDetail,
			Role:       "user",
			Text:       "detail-only row",
			CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
				EventSequence: 1,
			},
		},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project runtime visibility row: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages = %+v, want one committed row", messages)
	}
	row := messages[0].GetCommittedRow()
	if got := row.Visibility; got != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL {
		t.Fatalf("committed row visibility = %q, want detail", got)
	}

	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{}, []runtime.TranscriptCommittedRowFact{{
		StepID:     runtimeStepIDPointer(transcriptProjectionStepID),
		Visibility: transcript.EntryVisibilityHidden,
		Kind:       runtime.TranscriptCommittedRowFactUser,
		Locator:    transcript.CommittedRowLocator{EventSequence: 2, RowOrdinal: 1},
		User:       &runtime.TranscriptUserRowFact{Text: "hidden row"},
		Provenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 2,
		},
	}},
	)
	if len(hydration.TailSegment.Entries) != 1 {
		t.Fatalf("hydration rows = %+v, want one committed row", hydration.TailSegment.Entries)
	}
	if got := hydration.TailSegment.Entries[0].Visibility; got != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_HIDDEN {
		t.Fatalf("hydration visibility = %q, want hidden", got)
	}
}

func TestDeveloperMessageProjectsAsRegularNotice(t *testing.T) {
	entry := runtime.ChatEntry{
		Visibility: transcript.EntryVisibilityOngoing,
		Role:       string(transcript.EntryRoleDeveloperContext),
		Text:       "continuation context",
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 1,
		},
	}
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                runtime.EventLocalEntryAdded,
		LocalEntryProjected: true,
		LocalEntry:          &entry,
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project developer context row: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("native reminder events = %d, want one", len(messages))
	}
	live := messages[0].GetCommittedRow()
	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{}, runtime.TranscriptCommittedRowFactsFromSnapshot(runtime.ChatSnapshot{
		Entries: []runtime.ChatEntry{entry},
	}),
	)
	if len(hydration.TailSegment.Entries) != 1 {
		t.Fatalf("hydrated native reminder rows = %d, want one", len(hydration.TailSegment.Entries))
	}
	for _, row := range []*transcriptpb.CommittedRow{live, hydration.TailSegment.Entries[0]} {
		if row.Visibility != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING ||
			row.GetNotice() == nil ||
			row.GetNotice().MessageType != nil {
			t.Fatalf("developer context must use the ordinary notice contract: %+v", row)
		}
		if err := protoapi.Validate(row); err != nil {
			t.Fatalf("native reminder notice contract: %v", err)
		}
	}
}

func TestTranscriptCommittedRowsProjectCommitTime(t *testing.T) {
	committedAt := transcript.CommittedAtUnixMs(123)
	stepID := runtimeStepIDPointer(transcriptProjectionStepID)
	for _, fact := range []runtime.TranscriptCommittedRowFact{
		{
			Visibility: transcript.EntryVisibilityOngoing,
			Integrity:  transcript.RowIntegrityValid,
			Kind:       runtime.TranscriptCommittedRowFactUser,
			Provenance: &runtime.TranscriptCommittedRowProvenance{
				EventSequence:     1,
				CommittedAtUnixMs: &committedAt,
			},
			User: &runtime.TranscriptUserRowFact{
				Text: "user",
			},
		},
		{
			StepID:     stepID,
			Visibility: transcript.EntryVisibilityOngoing,
			Integrity:  transcript.RowIntegrityValid,
			Kind:       runtime.TranscriptCommittedRowFactAssistant,
			Provenance: &runtime.TranscriptCommittedRowProvenance{
				EventSequence:     1,
				CommittedAtUnixMs: &committedAt,
			},
			Assistant: &runtime.TranscriptAssistantRowFact{
				Text:  "assistant",
				Phase: llm.MessagePhaseFinal,
			},
		},
	} {
		row, err := transcriptRowFromFact(fact, nil)
		if err != nil {
			t.Fatalf("project committed time: %v", err)
		}
		switch {
		case row.GetUser() != nil:
			if row.GetUser().CommittedAt == nil || row.GetUser().CommittedAt.AsTime().UnixMilli() != committedAt.UnixMs() {
				t.Fatalf("user committed time = %v, want %d", row.GetUser().CommittedAt, committedAt.UnixMs())
			}
		case row.GetAssistant() != nil:
			if row.GetAssistant().CommittedAt == nil || row.GetAssistant().CommittedAt.AsTime().UnixMilli() != committedAt.UnixMs() {
				t.Fatalf("assistant committed time = %v, want %d", row.GetAssistant().CommittedAt, committedAt.UnixMs())
			}
		default:
			t.Fatalf("projected row = %+v, want user or assistant", row)
		}
	}
}

func TestTranscriptCommittedRowsOmitCommitTimeWithoutProvenanceTimestamp(t *testing.T) {
	stepID := runtimeStepIDPointer(transcriptProjectionStepID)
	for _, fact := range []runtime.TranscriptCommittedRowFact{
		{
			Visibility: transcript.EntryVisibilityOngoing,
			Integrity:  transcript.RowIntegrityValid,
			Kind:       runtime.TranscriptCommittedRowFactUser,
			User:       &runtime.TranscriptUserRowFact{Text: "user"},
		},
		{
			StepID:     stepID,
			Visibility: transcript.EntryVisibilityOngoing,
			Integrity:  transcript.RowIntegrityValid,
			Kind:       runtime.TranscriptCommittedRowFactAssistant,
			Provenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 1},
			Assistant: &runtime.TranscriptAssistantRowFact{
				Text:  "assistant",
				Phase: llm.MessagePhaseFinal,
			},
		},
	} {
		row, err := transcriptRowFromFact(fact, nil)
		if err != nil {
			t.Fatalf("project committed row without timestamp: %v", err)
		}
		switch {
		case row.GetUser() != nil:
			if row.GetUser().CommittedAt != nil {
				t.Fatalf("user committed time = %v, want omission", row.GetUser().CommittedAt)
			}
		case row.GetAssistant() != nil:
			if row.GetAssistant().CommittedAt != nil {
				t.Fatalf("assistant committed time = %v, want omission", row.GetAssistant().CommittedAt)
			}
		default:
			t.Fatalf("projected row = %+v, want user or assistant", row)
		}
	}
}

func TestRuntimeScopedUserFlushProjectsWithoutExactStep(t *testing.T) {
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:             runtime.EventUserMessageFlushed,
		UserMessage:      "idle input",
		UserMessageBatch: []string{"idle input"},
		UserMessageBatchQueuedItems: []runtime.QueuedUserMessageIdentity{{
			QueueItemID: "10000000-0000-4000-8000-000000000020",
		}},
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 1, QueueItemIDs: []string{"10000000-0000-4000-8000-000000000020"}},
	}).Messages(nil)
	if err != nil {
		t.Fatalf("project Runtime user flush: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("Runtime user flush messages = %+v, want committed row and flush", messages)
	}
	var userRow *transcriptpb.UserRow
	var flushed *transcriptpb.UserMessageFlushed
	for index := range messages {
		assertTranscriptRoundTrip(t, &transcriptpb.Message{Sequence: uint64(index + 2), Event: messages[index]})
		switch payload := messages[index].Payload.(type) {
		case *transcriptpb.Event_CommittedRow:
			userRow = payload.CommittedRow.GetUser()
		case *transcriptpb.Event_UserMessageFlushed:
			flushed = payload.UserMessageFlushed
		}
	}
	if userRow == nil || userRow.StepId != nil || flushed == nil || flushed.StepId != nil {
		t.Fatalf("Runtime user/flush Step provenance = user:%+v flush:%+v, want absent", userRow, flushed)
	}
	if len(userRow.QueueItemIds) != 1 || userRow.QueueItemIds[0] != "10000000-0000-4000-8000-000000000020" {
		t.Fatalf("delivery identity = %+v", userRow)
	}
}

func TestRuntimeScopedToolCompletionProjectsLiveAndHydratedWithoutExactStep(t *testing.T) {
	result := tools.Result{
		CallID: "call-runtime",
		Name:   toolspec.ToolExecCommand,
		Output: json.RawMessage(`{"output":"done"}`),
	}
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                runtime.EventToolCallCompleted,
		ToolResult:          &result,
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 2},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project Runtime tool completion: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("Runtime tool completion messages = %+v, want one committed row", messages)
	}
	assertTranscriptRoundTrip(t, &transcriptpb.Message{Sequence: 2, Event: messages[0]})
	liveRow := messages[0].GetCommittedRow()
	if liveRow.GetTool() == nil || liveRow.GetTool().StepId != nil {
		t.Fatalf("Runtime live tool Step provenance = %+v, want absent", liveRow.GetTool())
	}

	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{}, []runtime.TranscriptCommittedRowFact{
		{
			Visibility: transcript.EntryVisibilityOngoing,
			Integrity:  transcript.RowIntegrityValid,
			Kind:       runtime.TranscriptCommittedRowFactUser,
			Locator:    transcript.CommittedRowLocator{EventSequence: 3, RowOrdinal: 1},
			Provenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 3},
			User:       &runtime.TranscriptUserRowFact{Text: "idle input"},
		},
		{
			Visibility: transcript.EntryVisibilityOngoingCollapsed,
			Integrity:  transcript.RowIntegrityValid,
			Kind:       runtime.TranscriptCommittedRowFactTool,
			Locator:    transcript.CommittedRowLocator{EventSequence: 4, RowOrdinal: 1},
			Provenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 4},
			Tool: &runtime.TranscriptToolRowFact{
				ToolCallID: "call-runtime",
				ToolName:   string(toolspec.ToolExecCommand),
				Text:       "done",
			},
		},
	})

	if len(hydration.TailSegment.Entries) != 2 {
		t.Fatalf("Runtime hydration rows = %+v, want user and tool", hydration.TailSegment.Entries)
	}
	hydration.SessionIdentity = &transcriptpb.SessionIdentity{
		Category:  projectpb.SessionCategory_SESSION_CATEGORY_MAIN,
		SessionId: projectionWorkspaceID,
	}
	hydration.SessionStatus = &transcriptpb.SessionStatus{
		ReviewerFrequency: "off",
		ThinkingLevel:     "medium",
		CompactionMode:    "local",
	}
	hydration.RuntimeReadModelUpdate = &runtimepb.ReadModelUpdate{
		Version: &runtimepb.ReadModelVersion{Epoch: "runtime-scoped-hydration", Generation: 1, Sequence: 1},
		Activity: &runtimepb.Activity{
			State:          runtimepb.ActivityState_RUNTIME_ACTIVITY_REGISTERED_IDLE,
			Reviewer:       runtimepb.ReviewerActivity_REVIEWER_ACTIVITY_INACTIVE,
			QueueAccepting: true,
		},
	}
	assertTranscriptRoundTrip(t, &transcriptpb.Message{
		Sequence: 1,
		Event:    &transcriptpb.Event{Payload: &transcriptpb.Event_Hydration{Hydration: hydration}},
	})
	for index := range hydration.TailSegment.Entries {
		if err := protoapi.Validate(hydration.TailSegment.Entries[index]); err != nil {
			t.Fatalf("Runtime hydration row %d failed validation: %v", index, err)
		}
	}
	if hydration.TailSegment.Entries[0].GetUser() == nil || hydration.TailSegment.Entries[0].GetUser().StepId != nil ||
		hydration.TailSegment.Entries[1].GetTool() == nil || hydration.TailSegment.Entries[1].GetTool().StepId != nil {
		t.Fatalf("Runtime hydration Step provenance = %+v, want absent", hydration.TailSegment.Entries)
	}
}

func TestQuestionAnswererProjectsAcrossLiveHydrationAndPageRows(t *testing.T) {
	answerer, err := runtimeids.ParseSessionID("bf18c402-c6d0-4f32-8e0d-01e34cbfc273")
	if err != nil {
		t.Fatal(err)
	}
	shortID, err := runtimeids.NewSessionShortID(42)
	if err != nil {
		t.Fatal(err)
	}
	identities := func(ids []runtimeids.SessionID) map[runtimeids.SessionID]runtimeids.SessionIdentity {
		if len(ids) != 1 || ids[0] != answerer {
			t.Fatalf("Question answerer references = %v, want %v", ids, answerer)
		}
		return map[runtimeids.SessionID]runtimeids.SessionIdentity{answerer: {ID: answerer, ShortID: &shortID}}
	}
	presentation := transcript.NormalizeToolCallMeta(transcript.ToolCallMeta{
		ToolName:     string(toolspec.ToolAskQuestion),
		Presentation: transcript.ToolPresentationAskQuestion,
		Question:     "Choose",
		Suggestions:  []string{"option"},
	})
	result := tools.Result{
		CallID:              "call-question",
		Name:                toolspec.ToolAskQuestion,
		Output:              json.RawMessage(`"Agent answered"`),
		Presentation:        &presentation,
		AnsweredBySessionID: &answerer,
	}
	event := PrepareTranscriptEvent(runtime.Event{
		Kind:                runtime.EventToolCallCompleted,
		ToolResult:          &result,
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 1},
	})
	live, err := event.Messages(identities(event.ReferencedSessions()))
	if err != nil {
		t.Fatalf("project live Question completion: %v", err)
	}
	if len(live) != 1 || live[0].GetCommittedRow().GetTool() == nil {
		t.Fatalf("live Question rows = %+v, want one ToolRow", live)
	}
	assertQuestionAnswererToolRow(t, live[0].GetCommittedRow().GetTool(), answerer)

	provenance := &runtime.TranscriptCommittedRowProvenance{EventSequence: 1}
	snapshot := runtime.ChatSnapshot{Entries: []runtime.ChatEntry{{
		Visibility:          transcript.EntryVisibilityOngoingCollapsed,
		Role:                "tool_result_ok",
		Text:                "Agent answered",
		ToolCallID:          "call-question",
		ToolCall:            &presentation,
		AnsweredBySessionID: &answerer,
		CommittedProvenance: provenance,
	}}}
	segment := PrepareTranscriptSegment(runtime.TranscriptSegmentPage{Snapshot: snapshot})
	resolved := identities(segment.ReferencedSessions())
	page, err := segment.Page("12345678-1234-4234-8234-123456789012", resolved)
	if err != nil {
		t.Fatalf("project Question page: %v", err)
	}
	if len(page.Entries) != 1 || page.Entries[0].GetTool() == nil {
		t.Fatalf("Question page rows = %+v, want one ToolRow", page.Entries)
	}
	assertQuestionAnswererToolRow(t, page.Entries[0].GetTool(), answerer)

	tail, err := segment.Tail(resolved)
	if err != nil {
		t.Fatal(err)
	}
	hydration, err := TranscriptHydrationFromSnapshotChecked(runtime.TranscriptHydrationSnapshot{}, tail)
	if err != nil {
		t.Fatal(err)
	}
	if len(hydration.TailSegment.Entries) != 1 || hydration.TailSegment.Entries[0].GetTool() == nil {
		t.Fatalf("Question hydration rows = %+v, want one ToolRow", hydration.TailSegment.Entries)
	}
	assertQuestionAnswererToolRow(t, hydration.TailSegment.Entries[0].GetTool(), answerer)
}

func assertQuestionAnswererToolRow(
	t *testing.T,
	row *transcriptpb.ToolRow,
	answerer runtimeids.SessionID,
) {
	t.Helper()
	if row == nil ||
		row.AnsweredBySessionId == nil ||
		*row.AnsweredBySessionId != answerer.String() ||
		row.AnsweredBySessionShortId == nil || *row.AnsweredBySessionShortId != 42 ||
		row.QuestionAnswer != nil {
		t.Fatalf("Question ToolRow = %+v, want answerer %s and no structured answer", row, answerer)
	}
}

func TestTranscriptCommittedReasoningEventCarriesDedicatedPayload(t *testing.T) {
	part := int64(0)
	durationMs := int64(321)
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:   runtime.EventLocalEntryAdded,
		StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		LocalEntry: &runtime.ChatEntry{
			Visibility: transcript.EntryVisibilityDetail,
			Role:       string(transcript.EntryRoleReasoning),
			Text:       "**Planning\nDetails**",
			DurationMs: &durationMs,
		},
		ReasoningTraceIdentity: &runtime.TranscriptReasoningTraceIdentity{
			Provider: &llm.ReasoningItemIdentity{ItemID: "reason_1", PartIndex: &part},
		},
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 1},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project reasoning row: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("reasoning messages = %+v, want one committed row", messages)
	}
	row := messages[0].GetCommittedRow()
	if row.GetReasoningTrace() == nil ||
		row.GetReasoningTrace().Text != "Planning\nDetails" ||
		row.GetReasoningTrace().CompactText != "Planning" ||
		row.GetReasoningTrace().Duration == nil ||
		row.GetReasoningTrace().Duration.AsDuration().Milliseconds() != durationMs ||
		row.GetReasoningTrace().ProvisionalIdentity == nil {
		t.Fatalf("projected reasoning row = %+v", row)
	}
	if err := protoapi.Validate(row); err != nil {
		t.Fatalf("projected reasoning row failed validation: %v", err)
	}
}

func TestTranscriptReasoningDurationProjectsHydrationAndBoundedPage(t *testing.T) {
	durationMs := int64(321)
	fact := runtime.TranscriptCommittedRowFact{
		Visibility: transcript.EntryVisibilityOngoing,
		Integrity:  transcript.RowIntegrityValid,
		StepID:     runtimeStepIDPointer(transcriptProjectionStepID),
		Kind:       runtime.TranscriptCommittedRowFactReasoningTrace,
		Locator:    transcript.CommittedRowLocator{EventSequence: 1, RowOrdinal: 1},
		ReasoningTrace: &runtime.TranscriptReasoningTraceRowFact{
			Text:        "Planning\nDetails",
			CompactText: "Planning",
			DurationMs:  &durationMs,
		},
	}
	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{}, []runtime.TranscriptCommittedRowFact{fact})
	if len(hydration.TailSegment.Entries) != 1 || hydration.TailSegment.Entries[0].GetReasoningTrace() == nil ||
		hydration.TailSegment.Entries[0].GetReasoningTrace().Duration == nil ||
		hydration.TailSegment.Entries[0].GetReasoningTrace().Duration.AsDuration().Milliseconds() != durationMs {
		t.Fatalf("hydrated reasoning duration = %+v", hydration.TailSegment.Entries)
	}

	page, err := PrepareTranscriptSegment(runtime.TranscriptSegmentPage{Snapshot: runtime.ChatSnapshot{Entries: []runtime.ChatEntry{{
		StepID:     runtimeStepIDPointer(transcriptProjectionStepID),
		Role:       string(transcript.EntryRoleReasoning),
		Text:       "Planning\nDetails",
		DurationMs: &durationMs,
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 1,
		},
	}}}}).Page("58e121b5-30f7-4d0f-a1fa-fb3e6695e39c", nil)

	if err != nil {
		t.Fatalf("project bounded transcript page: %v", err)
	}
	if len(page.Entries) != 1 || page.Entries[0].GetReasoningTrace() == nil ||
		page.Entries[0].GetReasoningTrace().Duration == nil ||
		page.Entries[0].GetReasoningTrace().Duration.AsDuration().Milliseconds() != durationMs {
		t.Fatalf("paged reasoning duration = %+v", page.Entries)
	}
}

func TestUnknownToolExecutionProjectsFinalizedFailedInput(t *testing.T) {
	input := json.RawMessage(`{}`)
	call := llm.ToolCall{
		ID:    "call-unknown",
		Name:  "final_answer",
		Input: input,
	}
	client := scriptedllm.NewClient(scriptedllm.Script{
		Steps: []scriptedllm.Step{
			scriptedllm.ToolBatch("", call),
			{
				ExpectedToolResults: []scriptedllm.ExpectedToolResult{{
					CallID: string(call.ID),
					Name:   call.Name,
				}},
				Response: scriptedllm.FinalAnswer("done").Response,
			},
		},
	})
	store := newRuntimeViewStore(t)
	var completion runtime.Event
	engine := newRuntimeViewEngine(t, store, client, runtime.Config{
		Model: "gpt-6-sol",
		OnEvent: func(evt runtime.Event) {
			if evt.Kind == runtime.EventToolCallCompleted && evt.ToolResult != nil {
				completion = evt
			}
		},
	})
	if _, err := engine.SubmitUserMessage(context.Background(), "exercise unknown tool"); err != nil {
		t.Fatalf("submit user message: %v", err)
	}
	if remaining := client.RemainingSteps(); remaining != 0 {
		t.Fatalf("scripted LLM steps remaining = %d, want continuation after tool result consumed", remaining)
	}
	if completion.ToolResult == nil || !completion.ToolResult.IsError || completion.ToolResult.Presentation == nil {
		t.Fatalf("emitted completion = %+v, want finalized failed result", completion.ToolResult)
	}
	if completion.ToolResult.Presentation.Command != string(input) ||
		completion.ToolResult.Presentation.CompactText != string(input) {
		t.Fatalf("emitted presentation = %+v, want original input preserved", completion.ToolResult.Presentation)
	}

	messages, err := PrepareTranscriptEvent(completion).Messages(nil)
	if err != nil {
		t.Fatalf("project failed tool completion: %v", err)
	}
	var row *transcriptpb.CommittedRow
	for _, message := range messages {
		if message.GetCommittedRow() != nil {
			candidate := message.GetCommittedRow()
			if candidate.GetTool() == nil {
				continue
			}
			if row != nil {
				t.Fatalf("client transcript messages = %+v, want exactly one committed tool row", messages)
			}
			row = candidate
		}
	}
	if row == nil {
		t.Fatalf("client transcript messages = %+v, want one committed tool row", messages)
	}
	if row.GetTool() == nil || !row.GetTool().IsError {
		t.Fatalf("client transcript row = %+v, want failed tool row", row)
	}
	if row.GetTool().Presentation == nil ||
		row.GetTool().Presentation.GetCommand() != string(input) ||
		row.GetTool().Presentation.GetCompactText() != string(input) {
		t.Fatalf("projected tool presentation = %+v, want original input preserved", row.GetTool().Presentation)
	}
}

func TestWebSearchLiveAndReopenedPage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		details     string
		wantDetail  bool
		wantFailure bool
	}{
		{"populated", "completed", `,"results":[{"title":"Example","url":"https://example.com","snippet":"excluded"}]`, true, false},
		{"absent", "completed", "", false, false},
		{"malformed", "completed", `,"results":[{"url":42}]`, false, true},
		{"failed", "failed", `,"results":[{"type":"text_result","title":"Example","url":"https://example.com","snippet":"excluded"}],"error":{"message":"search timed out","type":"provider_error"}`, false, true},
		{"failed without diagnostic", "failed", `,"results":[{"type":"text_result","snippet":"excluded"}]`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"type":"web_search_call","id":"ws_1","status":"` + tc.status + `","action":{"type":"search","query":"example","queries":["example"]}` + tc.details + `}`)
			caps := scriptedllm.DefaultProviderCapabilities()
			caps.SupportsNativeWebSearch = true
			client := scriptedllm.NewClient(scriptedllm.Script{
				Capabilities: &caps,
				Steps: []scriptedllm.Step{
					{Response: llm.Response{Assistant: llm.Message{Role: llm.RoleAssistant}, OutputItems: []llm.ResponseItem{{Type: llm.ResponseItemTypeOther, Raw: raw}}}},
					scriptedllm.FinalAnswer("done"),
				},
			})
			store := newRuntimeViewStore(t)
			var completion runtime.Event
			engine := newRuntimeViewEngine(t, store, client, runtime.Config{
				Model: "gpt-6-sol", WebSearchMode: "native", EnabledTools: []toolspec.ID{toolspec.ToolWebSearch},
				OnEvent: func(event runtime.Event) {
					if event.Kind == runtime.EventToolCallCompleted {
						completion = event
					}
				},
			})
			if _, err := engine.SubmitUserMessage(context.Background(), "search example"); err != nil {
				t.Fatal(err)
			}
			events, err := PrepareTranscriptEvent(completion).Messages(nil)
			if err != nil {
				t.Fatal(err)
			}
			var live *transcriptpb.ToolRow
			for _, event := range events {
				assertTranscriptRoundTrip(t, &transcriptpb.Message{Sequence: 2, Event: event})
				if row := event.GetCommittedRow(); row != nil {
					live = row.GetTool()
				}
			}
			if live == nil || (live.WebSearch != nil) != tc.wantDetail || live.IsError != tc.wantFailure {
				t.Fatalf("incorrect live projection: %+v", live)
			}
			if !tc.wantFailure && live.Text != "" {
				t.Fatalf("raw output exposed: %q", live.Text)
			}
			if tc.status == "failed" {
				var payload struct {
					Error *struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal(raw, &payload); err != nil {
					t.Fatal(err)
				}
				if payload.Error == nil && live.Text != "" ||
					payload.Error != nil && live.Text != payload.Error.Message {
					t.Fatalf("failure output must contain only the supplied diagnostic: %q", live.Text)
				}
			}
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := newRuntimeViewEngine(t, store, scriptedllm.NewClient(scriptedllm.Script{}))
			segment, err := reopened.TranscriptNewestSegmentPage()
			if err != nil {
				t.Fatal(err)
			}
			page, err := PrepareTranscriptSegment(segment).Page(projectionWorkspaceID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := protoapi.Validate(page); err != nil {
				t.Fatal(err)
			}
			encoded, err := proto.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			decoded := new(transcriptpb.Page)
			if err := proto.Unmarshal(encoded, decoded); err != nil {
				t.Fatal(err)
			}
			if err := protoapi.Validate(decoded); err != nil {
				t.Fatal(err)
			}
			for _, row := range decoded.Entries {
				if tool := row.GetTool(); tool != nil && tool.GetToolCallId() == "ws_1" {
					if !proto.Equal(live, tool) {
						t.Fatalf("live/history differ: %v / %v", live, tool)
					}
					return
				}
			}
			t.Fatal("saved search missing from bounded page")
		})
	}
}

func TestTranscriptPagePreservesRollbackTargetIdentity(t *testing.T) {
	targetID := rollbacktarget.EncodeUserMessageSeq(91)
	locator := &rollbacktarget.CandidateLocator{
		UserMessageSeq:       91,
		CandidatePageEndByte: 2048,
	}
	page, err := PrepareTranscriptSegment(runtime.TranscriptSegmentPage{
		LatestRollbackCandidate: locator,
		Snapshot: runtime.ChatSnapshot{Entries: []runtime.ChatEntry{{
			Role:             "user",
			StepID:           runtimeStepIDPointer(transcriptProjectionStepID),
			Text:             "persisted user prompt",
			RollbackTargetID: &targetID,
			CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
				EventSequence: 5,
			},
		}}},
	}).Page("58e121b5-30f7-4d0f-a1fa-fb3e6695e39c", nil)

	if err != nil {
		t.Fatalf("project page: %v", err)
	}

	if len(page.Entries) != 1 || page.Entries[0].GetUser() == nil {
		t.Fatalf("transcript page rows = %#v, want one user row", page.Entries)
	}
	if got := page.Entries[0].GetUser().RollbackTargetId; got == nil || *got != string(targetID) {
		t.Fatalf("projected rollback target = %v, want exact target %q", got, targetID)
	}
	if !proto.Equal(page.LatestRollbackCandidate, &transcriptpb.RollbackCandidate{
		UserMessageSeq:       locator.UserMessageSeq,
		CandidatePageEndByte: locator.CandidatePageEndByte,
	}) {
		t.Fatalf("projected rollback candidate locator = %#v, want %#v", page.LatestRollbackCandidate, locator)
	}
}

func TestTranscriptProjectionCanonicalizesBlankPersistedAssistantPhase(t *testing.T) {
	hydration := mustTranscriptHydration(t, runtime.TranscriptHydrationSnapshot{}, []runtime.TranscriptCommittedRowFact{{
		Visibility: transcript.EntryVisibilityOngoing,
		Integrity:  transcript.RowIntegrityValid,
		StepID:     runtimeStepIDPointer(transcriptProjectionStepID),
		Kind:       runtime.TranscriptCommittedRowFactAssistant,
		Locator:    transcript.CommittedRowLocator{EventSequence: 3, RowOrdinal: 1},
		Assistant: &runtime.TranscriptAssistantRowFact{
			Text: "legacy final answer",
		},
	}},
	)
	if len(hydration.TailSegment.Entries) != 1 || hydration.TailSegment.Entries[0].GetAssistant() == nil {
		t.Fatalf("hydration rows = %+v, want one assistant row", hydration.TailSegment.Entries)
	}
	if got := hydration.TailSegment.Entries[0].GetAssistant().Phase; got != transcriptpb.AssistantPhase_ASSISTANT_PHASE_FINAL {
		t.Fatalf("persisted assistant phase = %q, want canonical final phase", got)
	}
}

func TestTranscriptPageProjectsReviewerAndBackgroundMetadata(t *testing.T) {
	exitCode := 9
	activityID := uuid.New()
	page, err := PrepareTranscriptSegment(runtime.TranscriptSegmentPage{
		Snapshot: runtime.ChatSnapshot{Entries: []runtime.ChatEntry{
			{Role: "reviewer_status", Text: "review complete", CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{EventSequence: 6}},
			{
				Role:                 "system",
				Text:                 "background failed",
				MessageType:          llm.MessageTypeBackgroundNotice,
				BackgroundActivityID: activityID.String(),
				BackgroundProcessID:  "process-1",
				BackgroundExitCode:   &exitCode,
				CommittedProvenance:  &runtime.TranscriptCommittedRowProvenance{EventSequence: 7},
			},
		}},
	}).Page("58e121b5-30f7-4d0f-a1fa-fb3e6695e39c", nil)

	if err != nil {
		t.Fatalf("project page: %v", err)
	}

	if len(page.Entries) != 2 {
		t.Fatalf("page entries = %+v", page.Entries)
	}
	reviewerStatus := page.Entries[0]
	if reviewerStatus.Visibility != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED ||
		reviewerStatus.GetNotice() == nil ||
		reviewerStatus.GetNotice().Diagnostic == nil ||
		reviewerStatus.GetNotice().Diagnostic.Code != string(transcript.EntryRoleReviewerStatus) {
		t.Fatalf("reviewer status row = %+v, want collapsed reviewer status notice", reviewerStatus)
	}
	backgroundRow := page.Entries[1]
	if backgroundRow.GetNotice() == nil {
		t.Fatalf("background row = %+v, want notice", backgroundRow)
	}
	if background := backgroundRow.GetNotice().Background; background == nil || background.ExitCode == nil || *background.ExitCode != int64(exitCode) {
		t.Fatalf("background notice = %+v, want exit code %d", background, exitCode)
	}
}

func TestTranscriptHydrationRejectsAssistantStreamWithoutRuntimeIdentity(t *testing.T) {
	_, err := TranscriptHydrationFromSnapshotChecked(runtime.TranscriptHydrationSnapshot{
		ActiveAssistants: []runtime.AssistantStreamSnapshot{{
			Text: "hello", Metadata: runtime.AssistantStreamMetadata{StepID: transcriptProjectionStepID},
		}},
	}, &transcriptpb.TailSegment{})
	if err == nil {
		t.Fatal("expected missing assistant stream identity to be rejected")
	}
}

func TestTranscriptMessagesIgnoreEmptyAssistantDelta(t *testing.T) {
	streamID := uuid.New()
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                        runtime.EventAssistantDelta,
		AssistantDelta:              "",
		AssistantTranscriptStreamID: &streamID,
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project empty assistant delta: %v", err)
	}
	if len(messages) != 0 {
		t.Fatalf("empty assistant delta messages = %+v, want none", messages)
	}
}

func TestTranscriptMessagesIgnoreNoopAssistantResetWithoutStream(t *testing.T) {
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                       runtime.EventAssistantDeltaReset,
		AssistantStreamAbortReason: string(runtime.AssistantStreamAbortSuperseded),
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project noop assistant reset: %v", err)
	}
	if len(messages) != 0 {
		t.Fatalf("noop assistant reset messages = %+v, want none", messages)
	}
}

func TestTranscriptMessagesIgnoreFinalizedAssistantReset(t *testing.T) {
	streamID := uuid.New()
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:                        runtime.EventAssistantDeltaReset,
		StepID:                      runtimeStepIDPointer(transcriptProjectionStepID),
		AssistantTranscriptStreamID: &streamID,
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project finalized assistant reset: %v", err)
	}
	if len(messages) != 0 {
		t.Fatalf("finalized assistant reset messages = %+v, want committed assistant row to remain the sole terminal", messages)
	}
}

func TestTranscriptBackgroundActivityUsesRuntimeActivityID(t *testing.T) {
	activityID := uuid.New()
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:   runtime.EventBackgroundUpdated,
		StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		Background: &runtime.BackgroundShellEvent{
			Type:        runtime.BackgroundShellEventBackgrounded,
			ID:          uuid.NewString(),
			ActivityID:  activityID,
			OwnerStepID: transcriptProjectionStepID,
			State:       "running",
			Command:     "go test ./...",
			Workdir:     "/tmp/workspace",
			Preview:     "tests",
		},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project background activity: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages = %+v, want one background activity", messages)
	}
	background := messages[0].GetBackgroundActivity()
	if got := background.ActivityId; got != activityID.String() {
		t.Fatalf("background transcript id = %q, want activity id %q", got, activityID)
	}
	if background.OwnerStepId != transcriptProjectionStepID {
		t.Fatalf("background owner Step = %q, want %q", background.OwnerStepId, transcriptProjectionStepID)
	}
}

func TestTranscriptBackgroundActivityLifecycleIgnoresPreviewTruncation(t *testing.T) {
	tests := []struct {
		name              string
		eventType         runtime.BackgroundShellEventType
		previewRemoved    int
		userRequestedKill bool
		wantLifecycle     transcriptpb.BackgroundLifecycle
	}{
		{name: "running truncated preview remains live", eventType: runtime.BackgroundShellEventBackgrounded, previewRemoved: 2, wantLifecycle: transcriptpb.BackgroundLifecycle_BACKGROUND_LIFECYCLE_BACKGROUNDED},
		{name: "completed activity is terminal", eventType: runtime.BackgroundShellEventCompleted, wantLifecycle: transcriptpb.BackgroundLifecycle_BACKGROUND_LIFECYCLE_COMPLETED},
		{name: "killed activity is terminal", eventType: runtime.BackgroundShellEventKilled, userRequestedKill: true, wantLifecycle: transcriptpb.BackgroundLifecycle_BACKGROUND_LIFECYCLE_KILLED},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messages, err := PrepareTranscriptEvent(runtime.Event{
				Kind:   runtime.EventBackgroundUpdated,
				StepID: runtimeStepIDPointer(transcriptProjectionStepID),
				Background: &runtime.BackgroundShellEvent{
					Type:              tt.eventType,
					ID:                uuid.NewString(),
					ActivityID:        uuid.New(),
					OwnerStepID:       transcriptProjectionStepID,
					State:             string(tt.eventType),
					Command:           "sleep 2",
					Workdir:           "/tmp/workspace",
					PreviewRemoved:    tt.previewRemoved,
					UserRequestedKill: tt.userRequestedKill,
				},
			}).Messages(nil)

			if err != nil {
				t.Fatalf("project background activity: %v", err)
			}
			if len(messages) != 1 {
				t.Fatalf("messages = %+v, want one background activity", messages)
			}
			background := messages[0].GetBackgroundActivity()
			if got := background.Lifecycle; got != tt.wantLifecycle {
				t.Fatalf("background activity lifecycle = %q, want %q", got, tt.wantLifecycle)
			}
		})
	}
}

func TestTranscriptBackgroundNoticeCarriesTypedExitCode(t *testing.T) {
	exitCode := 3
	activityID := uuid.New()
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind:   runtime.EventConversationUpdated,
		StepID: runtimeStepIDPointer(transcriptProjectionStepID),
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 1,
		},
		Message: llm.Message{
			Role:                 llm.RoleDeveloper,
			Name:                 textutil.Value("process-1"),
			MessageType:          textutil.Value(llm.MessageTypeBackgroundNotice),
			Content:              textutil.Value("background failed"),
			CompactContent:       textutil.Value("background failed"),
			BackgroundActivityID: textutil.Value(activityID.String()),
			BackgroundExitCode:   &exitCode,
		},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project background notice: %v", err)
	}

	if len(messages) != 1 {
		t.Fatalf("messages = %+v, want one background notice", messages)
	}
	row := messages[0].GetCommittedRow()
	if row.GetNotice() == nil {
		t.Fatal("background notice row is missing notice payload")
	}
	background := row.GetNotice().Background
	if background == nil || background.ExitCode == nil || *background.ExitCode != int64(exitCode) {
		t.Fatalf("background notice = %+v, want exit code %d", background, exitCode)
	}
}

func TestTranscriptWorktreeNoticeCarriesTypedContextWithoutServerPresentation(t *testing.T) {
	target := session.WorktreeReminderState{
		Mode: session.WorktreeReminderModeEnter,
		WorktreeContext: session.WorktreeContext{
			Branch:        session.OptionalWorktreeBranch("feature/transcript"),
			WorktreePath:  "/tmp/worktree",
			WorkspaceRoot: "/tmp/workspace",
			EffectiveCwd:  "/tmp/worktree/pkg",
		},
	}
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventConversationUpdated,
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 2,
		},
		Message: llm.Message{
			Role:            llm.RoleDeveloper,
			MessageType:     textutil.Value(llm.MessageTypeWorktreeMode),
			SourcePath:      textutil.Value(target.EffectiveCwd),
			WorktreeContext: &target.WorktreeContext,
			Content:         textutil.Value("model-visible worktree context"),
		},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project worktree notice: %v", err)
	}

	if len(messages) != 1 {
		t.Fatalf("messages = %+v, want one worktree notice", messages)
	}
	row := messages[0].GetCommittedRow()
	if row.GetNotice() == nil {
		t.Fatal("worktree notice row is missing notice payload")
	}
	notice := row.GetNotice()
	if notice.Worktree == nil {
		t.Fatal("worktree transcript context is missing")
	}
	wantContext := &transcriptpb.WorktreeContext{
		Branch:        target.Branch,
		WorktreePath:  target.WorktreePath,
		WorkspaceRoot: target.WorkspaceRoot,
		EffectiveCwd:  target.EffectiveCwd,
	}
	if !proto.Equal(notice.Worktree, wantContext) {
		t.Fatalf("worktree transcript context = %+v, want %+v", notice.Worktree, wantContext)
	}
	if notice.CondensedText != nil || notice.CompactLabel != nil {
		t.Fatalf("server-authored worktree presentation leaked into client contract: %+v", notice)
	}
}

func TestTranscriptWorktreeNoticeKeepsMissingBranchNullable(t *testing.T) {
	context := session.WorktreeContext{
		WorktreePath:  "/tmp/detached-worktree",
		WorkspaceRoot: "/tmp/workspace",
		EffectiveCwd:  "/tmp/detached-worktree",
	}
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventConversationUpdated,
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 3,
		},
		Message: llm.Message{
			Role:            llm.RoleDeveloper,
			MessageType:     textutil.Value(llm.MessageTypeWorktreeMode),
			WorktreeContext: &context,
			Content:         textutil.Value("model-visible detached worktree context"),
		},
	}).Messages(nil)

	if err != nil {
		t.Fatalf("project detached worktree notice: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages = %+v, want one typed worktree notice", messages)
	}
	row := messages[0].GetCommittedRow()
	if row.GetNotice() == nil || row.GetNotice().Worktree == nil {
		t.Fatal("typed worktree notice is missing projected context")
	}
	if branch := row.GetNotice().Worktree.Branch; branch != nil {
		t.Fatalf("projected detached worktree branch = %v, want null", branch)
	}
}

func TestTranscriptWorkspacesNoticePreservesTypedMessageAndVisibility(t *testing.T) {
	messages, err := PrepareTranscriptEvent(runtime.Event{
		Kind: runtime.EventConversationUpdated,
		CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
			EventSequence: 3,
		},
		Message: llm.Message{
			Role:        llm.RoleDeveloper,
			MessageType: textutil.Value(llm.MessageTypeWorkspaces),
			Content:     textutil.Value("project workspace context"),
		},
	}).Messages(nil)
	if err != nil {
		t.Fatalf("project Workspaces notice: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want one Workspaces notice", len(messages))
	}
	row := messages[0].GetCommittedRow()
	if row.GetNotice() == nil ||
		row.GetNotice().GetMessageType() != transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_WORKSPACES ||
		row.Visibility != transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL {
		t.Fatalf("Workspaces notice projection = %+v, want typed detail notice", row)
	}
}

func TestAssistantTranscriptMessagesDoNotReemitLiveToolStarts(t *testing.T) {
	for _, kind := range []runtime.EventKind{runtime.EventAssistantMessage, runtime.EventConversationUpdated} {
		t.Run(string(kind), func(t *testing.T) {
			messages, err := PrepareTranscriptEvent(runtime.Event{
				Kind:   kind,
				StepID: runtimeStepIDPointer(transcriptProjectionStepID),
				CommittedProvenance: &runtime.TranscriptCommittedRowProvenance{
					EventSequence: 4,
				},
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: textutil.Value("checking the repo"),
					Phase:   textutil.Value(llm.MessagePhaseCommentary),
					ToolCalls: []llm.ToolCall{{
						ID:   "call-1",
						Name: "shell",
					}},
				},
			}).Messages(nil)

			if err != nil {
				t.Fatalf("project assistant transcript event: %v", err)
			}
			if len(messages) != 1 {
				t.Fatalf("messages = %+v, want only assistant committed row", messages)
			}
			if messages[0].GetCommittedRow() == nil {
				t.Fatalf("message = %+v, want assistant committed row", messages[0])
			}
			row := messages[0].GetCommittedRow()
			if row.GetAssistant() == nil {
				t.Fatalf("message = %+v, want assistant committed row", messages[0])
			}
		})
	}
}

func TestInFlightClearFailureIsOperationalDiagnosticOnly(t *testing.T) {
	event := runtime.Event{
		Kind:   runtime.EventInFlightClearFailed,
		Error:  "clear in-flight state failed",
		StepID: runtimeStepIDPointer(transcriptProjectionStepID),
	}
	if facts := runtime.TranscriptCommittedRowFactsFromEvent(event); len(facts) != 0 {
		t.Fatalf("in-flight clear failure committed facts = %+v, want none", facts)
	}
	messages, err := PrepareTranscriptEvent(event).Messages(nil)
	if err != nil {
		t.Fatalf("project in-flight clear failure: %v", err)
	}
	if len(messages) != 1 || messages[0].GetOperationalDiagnostic() == nil {
		t.Fatalf("in-flight clear failure messages = %+v, want one operational diagnostic", messages)
	}
	diagnostic := messages[0].GetOperationalDiagnostic()
	if diagnostic.Code != transcriptpb.OperationalDiagnosticCode_OPERATIONAL_DIAGNOSTIC_CODE_IN_FLIGHT_CLEAR_FAILED {
		t.Fatalf("diagnostic code = %q, want %q", diagnostic.Code, transcriptpb.OperationalDiagnosticCode_OPERATIONAL_DIAGNOSTIC_CODE_IN_FLIGHT_CLEAR_FAILED)
	}
}

func TestContextFactPersistenceFailureIsOperationalDiagnosticOnly(t *testing.T) {
	event := runtime.Event{
		Kind:   runtime.EventContextFactsPersistFailed,
		StepID: textutil.Value(transcriptProjectionStepID),
		Error:  "persist Session Context manual Compact eligibility: disk full",
	}
	if facts := runtime.TranscriptCommittedRowFactsFromEvent(event); len(facts) != 0 {
		t.Fatalf("Context-fact persistence failure committed facts = %+v, want none", facts)
	}
	messages, err := PrepareTranscriptEvent(event).Messages(nil)
	if err != nil {
		t.Fatalf("project context-fact persistence failure: %v", err)
	}
	if len(messages) != 1 || messages[0].GetOperationalDiagnostic() == nil {
		t.Fatalf("Context-fact persistence failure messages = %+v, want one operational diagnostic", messages)
	}
	diagnostic := messages[0].GetOperationalDiagnostic()
	if diagnostic.Code != transcriptpb.OperationalDiagnosticCode_OPERATIONAL_DIAGNOSTIC_CODE_CONTEXT_FACTS_PERSIST_FAILED ||
		diagnostic.Detail == "" ||
		diagnostic.StepId == nil ||
		*diagnostic.StepId != transcriptProjectionStepID {
		t.Fatalf("Context-fact persistence diagnostic = %+v", diagnostic)
	}
}
