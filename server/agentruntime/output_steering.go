package runtime

import (
	"context"
	"core/server/agentruntime/internal/steering"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"core/server/agentruntime/internal/eiq"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

type steeringAssistantCommitResult struct {
	provenance *TranscriptCommittedRowProvenance
	resolution completedResponseResolutionOutcome
}

type steeringCommittedAssistantMessage struct {
	message    llm.Message
	provenance *TranscriptCommittedRowProvenance
}

type completedResponseResolutionInstructionKind uint8

const (
	completedResponseResolutionInstructionInvalid completedResponseResolutionInstructionKind = iota
	completedResponseResolutionInstructionFinalize
	completedResponseResolutionInstructionAbort
)

type completedResponseResolutionInstruction struct {
	kind               completedResponseResolutionInstructionKind
	committedAssistant *steeringCommittedAssistantMessage
	abortReason        *AssistantStreamAbortReason
}

type completedResponseResolutionKind uint8

const (
	completedResponseResolutionInvalid completedResponseResolutionKind = iota
	completedResponseResolutionFinalized
	completedResponseResolutionDiscarded
	completedResponseResolutionAbsent
)

type completedResponseResolutionOutcome struct {
	kind                             completedResponseResolutionKind
	committedAssistantEventPublished bool
}

type steeringPreparedModelInput struct {
	ctx      context.Context
	prepared *preparedUserInjections
	thinking nativeThinkingProjection
}

type steeringMessageEventPolicy uint8

const (
	steeringMessageEventDefault steeringMessageEventPolicy = iota
	steeringMessageEventNone
)

type steeringIntent = steering.Intent[*outputReducer]

type outputReducer struct {
	*Engine
	steeringProvenance
	writer   session.TranscriptWriter
	receipt  session.CommitReceipt
	activity workflowPostCompletionActivity
}

func (out *outputReducer) record(receipt session.CommitReceipt, err error) error {
	out.receipt = receipt
	return err
}

func (e *Engine) steerWithCommitReceiptRaw(provenance steeringProvenance, intents ...steeringIntent) (session.CommitReceipt, error) {
	e.outputMutationMu.Lock()
	defer e.outputMutationMu.Unlock()
	return e.applySteering(provenance, intents...)
}

func (e *Engine) steerOrdered(provenance steeringProvenance, intents ...steeringIntent) error {
	_, err := e.steerWithCommitReceiptRaw(provenance, intents...)
	return err
}

func (e *Engine) steerOrderedRaw(provenance steeringProvenance, intents ...steeringIntent) error {
	_, err := e.applySteering(provenance, intents...)
	return err
}

// Only the last command in priority order acknowledges the
// batch: an earlier committed prefix cannot acknowledge pending meta context.
func (e *Engine) applySteering(provenance steeringProvenance, intents ...steeringIntent) (session.CommitReceipt, error) {
	writer := e.eventLog.BorrowTranscriptWriter()
	defer writer.Release()
	var receipt session.CommitReceipt
	for i, command := range steering.Ordered(intents) {
		out := outputReducer{Engine: e, steeringProvenance: provenance, writer: writer}
		err := command.Apply(&out)
		if i == len(intents)-1 {
			receipt = out.receipt
		}
		if err != nil {
			return receipt, err
		}
		e.compaction.ApplyWorkflowPostCompletionActivity(out.activity)
	}
	return receipt, nil
}

type steeringProvenance struct {
	exactStep *runtimeids.StepID
}

func exactSteeringProvenance(stepID string) (steeringProvenance, error) {
	identity, err := runtimeids.ParseStepID(stepID)
	if err != nil {
		return steeringProvenance{}, err
	}
	return steeringProvenance{exactStep: &identity}, nil
}

func sessionSteeringProvenance() steeringProvenance {
	return steeringProvenance{}
}

func (p steeringProvenance) stepID() *string {
	if p.exactStep == nil {
		return nil
	}
	stepID := p.exactStep.String()
	return &stepID
}

func (p steeringProvenance) requireExactStepID() (string, error) {
	if p.exactStep == nil {
		return "", errors.New("steering intent requires exact Step provenance")
	}
	return p.exactStep.String(), nil
}

func (e *Engine) steer(stepID string, intents ...steeringIntent) error {
	_, err := e.steerWithCommitReceipt(stepID, intents...)
	return err
}

func (e *Engine) steerRuntime(intents ...steeringIntent) error {
	_, err := e.steerRuntimeWithCommitReceipt(intents...)
	return err
}

func (e *Engine) steerInterruption(intents ...steeringIntent) error {
	if e == nil || e.closed.Load() {
		return ErrEngineClosed
	}
	return e.steerOrdered(sessionSteeringProvenance(), intents...)
}

func (e *Engine) steerLifecycleClose(intents ...steeringIntent) error {
	if e == nil {
		return nil
	}
	return e.steerOrdered(sessionSteeringProvenance(), intents...)
}

func (e *Engine) steerRuntimeClose(stepID string, intents ...steeringIntent) error {
	if e == nil {
		return nil
	}
	provenance, err := exactSteeringProvenance(stepID)
	if err != nil {
		return err
	}
	return e.steerOrdered(provenance, intents...)
}

func (e *Engine) steerWithCommitReceipt(stepID string, intents ...steeringIntent) (session.CommitReceipt, error) {
	if e == nil || e.closed.Load() {
		return session.CommitReceipt{}, ErrEngineClosed
	}
	provenance, err := exactSteeringProvenance(stepID)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	return e.steerWithCommitReceiptRaw(provenance, intents...)
}

func (e *Engine) steerRuntimeWithCommitReceipt(intents ...steeringIntent) (session.CommitReceipt, error) {
	return await(context.Background(), e, eiq.Steer[runtimeReducer](intents))
}

func (r runtimeReducer) Steer(_ context.Context, intents []steeringIntent) (session.CommitReceipt, error) {
	return r.engine.steerWithCommitReceiptRaw(sessionSteeringProvenance(), intents...)
}

func (e *Engine) steerDormantWithCommitReceipt(intent steeringIntent) (session.CommitReceipt, error) {
	if e == nil {
		return session.CommitReceipt{}, ErrEngineClosed
	}
	return e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), intent)
}

func (e *Engine) resolveCompletedResponseStream(stepID string, instruction completedResponseResolutionInstruction) (completedResponseResolutionOutcome, error) {
	outcome := completedResponseResolutionOutcome{}
	if err := e.steer(stepID, steerCompletedResponseResolutionIntent(instruction, &outcome)); err != nil {
		return completedResponseResolutionOutcome{}, err
	}
	if outcome.kind == completedResponseResolutionInvalid {
		return completedResponseResolutionOutcome{}, errors.New("completed response stream resolution produced no outcome")
	}
	return outcome, nil
}

func steerPreparedModelInputIntent(ctx context.Context, prepared *preparedUserInjections, thinking nativeThinkingProjection) steeringIntent {
	input := steeringPreparedModelInput{ctx: ctx, prepared: prepared, thinking: thinking}
	return steering.PreparedModelInput[*outputReducer](input)
}

func (out *outputReducer) PreparedModelInput(input steeringPreparedModelInput) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	err := out.record(out.appendPreparedModelInput(&stepID, input))
	if err == nil && (len(input.prepared.groups) > 0 || len(input.prepared.prefix) > 0) {
		out.activity = workflowPostCompletionDurableActivity
	}
	return err
}

func (out *outputReducer) GoalNoticeAndStatus(kind GoalNoticeKind, update GoalStatusUpdate) error {
	var goal *session.GoalState
	if !update.Cleared {
		goal = &update.State
	}
	err := out.PersistedGoalNotice(kind, goal)
	if !out.receipt.Committed {
		return err
	}
	return errors.Join(err, out.GoalStatusUpdated(update))
}

func steerReviewerFeedbackIntent(suggestions []string) steeringIntent {
	suggestions = append([]string(nil), suggestions...)
	return steering.ReviewerFeedback[*outputReducer](suggestions)
}

func (out *outputReducer) ReviewerFeedback(suggestions []string) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	visibility := transcript.EntryVisibilityOngoingCollapsed
	if out.cfg.Reviewer.VerboseOutput {
		visibility = transcript.EntryVisibilityOngoing
	}
	stored, err := sessionEntryVisibilityFromRuntime(visibility)
	if err != nil {
		return err
	}
	record := session.ReviewerFeedbackRecord{ID: runtimeids.NewReviewerFeedbackID(), Suggestions: suggestions, Visibility: stored}
	return out.appendReviewerRecord(stepID, record, func(provenance *TranscriptCommittedRowProvenance) ChatEntry {
		return reviewerFeedbackChatEntryFromSessionRecord(record, stepID, provenance)
	})
}

func steerReviewerErrorIntent(detail string) steeringIntent {

	return steering.ReviewerError[*outputReducer](detail)
}

func (out *outputReducer) ReviewerError(detail string) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	record := session.ReviewerErrorRecord{ID: runtimeids.NewReviewerErrorID(), Detail: detail}
	return out.appendReviewerRecord(stepID, record, func(provenance *TranscriptCommittedRowProvenance) ChatEntry {
		return reviewerErrorChatEntryFromSessionRecord(record, stepID, provenance)
	})
}

func (out *outputReducer) appendReviewerRecord(stepID string, record session.EventRecordPayload, project func(*TranscriptCommittedRowProvenance) ChatEntry) error {
	out.activity = workflowPostCompletionDurableActivity
	appended, receipt, err := out.writer.AppendRecord(&stepID, record)
	out.receipt = receipt
	if !receipt.Committed {
		return err
	}
	provenance, provenanceErr := transcriptProvenanceFromRecord(appended)
	if provenanceErr != nil {
		return errors.Join(err, provenanceErr)
	}
	entry := project(&provenance)
	out.transcriptRuntimeState().CountLocalEntry(entry)
	return errors.Join(err, out.emitRaw(Event{
		Kind: EventLocalEntryAdded, StepID: &stepID, LocalEntry: &entry, LocalEntryProjected: true,
		CommittedTranscriptChanged: true, CommittedProvenance: &provenance,
	}))
}

func steerHistoryReplacementIntent(engine string, mode compactionMode, compactionNumber int, lastCommittedAssistantFinalAnswer *string, output compactionOutput) steeringIntent {
	return historyReplacementIntent(historyReplacementPayload{
		Engine:                            normalizeHistoryReplacementEngine(engine),
		Mode:                              string(mode),
		CompactionNumber:                  textutil.Value(compactionNumber),
		LastCommittedAssistantFinalAnswer: textutil.Pointer(lastCommittedAssistantFinalAnswer),
		Output:                            &output,
	})
}

func historyReplacementIntent(payload historyReplacementPayload) steeringIntent {

	return steering.HistoryReplacement[*outputReducer](payload)
}

func (out *outputReducer) HistoryReplacement(payload historyReplacementPayload) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	return out.record(out.replaceHistoryRaw(stepID, payload))
}

func steerResultGroupReportIntent(collector *resultGroupCollector, callID runtimeids.ToolCallID, unit resultGroupUnit, outcome **resultGroupReportOutcome) steeringIntent {
	unit = cloneResultGroupUnit(unit)
	return steering.ResultGroupReport[*outputReducer](collector, callID, unit, outcome, nil)
}

func (out *outputReducer) ResultGroupReport(collector *resultGroupCollector, callID runtimeids.ToolCallID, unit resultGroupUnit, outcome **resultGroupReportOutcome, batch *tools.AskQuestionBatchMetadata) error {
	if batch != nil {
		if err := out.emitStepEvent(Event{Kind: EventQuestionCandidateFinished, FinishedQuestionCandidate: &callID}); err != nil {
			return err
		}
	}
	if collector == nil || outcome == nil {
		return errors.New("result group report requires collector and outcome destination")
	}
	reported, err := collector.report(callID, unit)
	if err != nil {
		if collector.state != resultGroupCollectorActive {
			return err
		}
		fatal, abortErr := collector.abortOperational(fmt.Errorf("report result group call %q: %w", callID, err))
		if abortErr != nil {
			return errors.Join(err, abortErr)
		}
		return fatal
	}
	*outcome = reported
	return nil
}

func steerResultGroupOperationalFailureIntent(collector *resultGroupCollector, cause error) steeringIntent {

	return steering.ResultGroupOperationalFailure[*outputReducer](collector, cause)
}

func (out *outputReducer) ResultGroupOperationalFailure(collector *resultGroupCollector, cause error) error {
	if collector == nil || cause == nil {
		return errors.New("result group failure requires collector and cause")
	}
	fatal, err := collector.abortOperational(cause)
	if err != nil {
		return err
	}
	return fatal
}

func steerResultGroupFlushIntent(collector *resultGroupCollector) steeringIntent {

	return steering.ResultGroupFlush[*outputReducer](collector)
}

func (out *outputReducer) ResultGroupFlush(collector *resultGroupCollector) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	if collector == nil {
		return out.flushResultGroup(stepID, nil)
	}
	cursor := collector.cursor
	err := out.flushResultGroup(stepID, collector)
	if collector.cursor > cursor {
		out.activity = workflowPostCompletionDurableActivity
	}
	return err
}

func steerResultGroupCloseIntent(collector *resultGroupCollector) steeringIntent {

	return steering.ResultGroupClose[*outputReducer](collector)
}

func (out *outputReducer) ResultGroupClose(collector *resultGroupCollector) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	return out.closeResultGroup(stepID, collector)
}

func steerCompactionActivityIntent(mode compactionMode, count int) steeringIntent {

	return steering.CompactionActivity[*outputReducer](mode, count)
}

func (out *outputReducer) CompactionActivity(mode compactionMode, count int) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	out.compaction.SetActive(stepID, mode, count)
	return out.emitRaw(Event{Kind: EventRuntimeActivityChanged})
}

func steerCompactionFinishedIntent() steeringIntent {

	return steering.CompactionFinished[*outputReducer]()
}

func (out *outputReducer) CompactionFinished() error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	out.compaction.ClearActive(stepID)
	return out.emitRaw(Event{Kind: EventRuntimeActivityChanged})
}

func steerAgentActivityIntent(completedAt time.Time) steeringIntent {

	return steering.AgentActivity[*outputReducer](completedAt)
}

func (out *outputReducer) AgentActivity(completedAt time.Time) error {
	if err := out.store.RecordAgentActivity(completedAt); err != nil {
		return out.emitRaw(Event{
			Kind: EventContextFactsPersistFailed, StepID: out.stepID(),
			Error: fmt.Errorf("persist Session model/tool activity: %w", err).Error(),
		})
	}
	return nil
}

func steerConnectionReplacementIntent(replacement config.ConnectionReplacement) steeringIntent {

	return steering.ConnectionReplacement[*outputReducer](replacement)
}

func (out *outputReducer) ConnectionReplacement(replacement config.ConnectionReplacement) error {
	out.transcriptRuntimeState().SetConnectionReplacement(replacement)
	return nil
}

func steerLiveToolAbortIntent(reason string) steeringIntent {

	return steering.LiveToolAbort[*outputReducer](reason)
}

func (out *outputReducer) LiveToolAbort(reason string) error {
	return out.emitLiveToolAbortsRaw(strings.TrimSpace(reason))
}

func steerCommittedAssistantMessageIntent(msg llm.Message, provenance *TranscriptCommittedRowProvenance) steeringIntent {
	committed := steeringCommittedAssistantMessage{message: msg, provenance: cloneTranscriptCommittedRowProvenance(provenance)}
	return steering.CommittedAssistantMessage[*outputReducer](committed)
}

func (out *outputReducer) CommittedAssistantMessage(committed steeringCommittedAssistantMessage) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	out.activity = workflowPostCompletionDurableActivity
	return out.emitCommittedAssistantMessageRaw(stepID, committed)
}

func steerCompletedResponseResolutionIntent(instruction completedResponseResolutionInstruction, outcome *completedResponseResolutionOutcome) steeringIntent {

	return steering.CompletedResponseResolution[*outputReducer](instruction, outcome)
}

func (out *outputReducer) CompletedResponseResolution(instruction completedResponseResolutionInstruction, outcome *completedResponseResolutionOutcome) error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	if outcome == nil {
		return errors.New("completed response stream resolution requires an outcome destination")
	}
	out.activity = workflowPostCompletionDurableActivity
	resolved, err := out.resolveCompletedResponseStreamRaw(stepID, instruction)
	if err == nil {
		*outcome = resolved
	}
	return err
}

func steerClearStreamingStateIntent() steeringIntent {

	return steering.ClearStreamingState[*outputReducer]()
}

func (out *outputReducer) ClearStreamingState() error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	reason := AssistantStreamAbortSuperseded
	var errs []error
	for _, stream := range out.clearStreamingAssistantStateRaw() {
		errs = append(errs, out.emitStreamingAssistantCleanupEventsRaw(stepID, &stream.Metadata, &stream.StreamID, &reason, stream.SourceState))
	}
	return errors.Join(errs...)
}

func steerClearReasoningStateIntent() steeringIntent {

	return steering.ClearReasoningState[*outputReducer]()
}

func (out *outputReducer) ClearReasoningState() error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	out.transcriptRuntimeState().ClearReasoningState(stepID)
	return nil
}

func steerResetReasoningStateIntent() steeringIntent {

	return steering.ResetReasoningState[*outputReducer]()
}

func (out *outputReducer) ResetReasoningState() error {
	stepID, provenanceErr := out.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	out.transcriptRuntimeState().ResetReasoningTraces(stepID)
	return out.emitRaw(Event{Kind: EventReasoningDeltaReset, StepID: &stepID})
}

func completedResponseFinalizeInstruction(msg llm.Message, provenance *TranscriptCommittedRowProvenance) completedResponseResolutionInstruction {
	return completedResponseResolutionInstruction{
		kind: completedResponseResolutionInstructionFinalize,
		committedAssistant: &steeringCommittedAssistantMessage{
			message:    msg,
			provenance: cloneTranscriptCommittedRowProvenance(provenance),
		},
	}
}

func completedResponseAbortInstruction() completedResponseResolutionInstruction {
	reason := AssistantStreamAbortSuperseded
	return completedResponseResolutionInstruction{
		kind:        completedResponseResolutionInstructionAbort,
		abortReason: &reason,
	}
}

func (e *Engine) resetReasoningAndClearStreamingState(stepID string) error {
	if e == nil {
		return nil
	}
	resetErr := e.steer(stepID, steerResetReasoningStateIntent())
	clearErr := e.steer(stepID, steerClearStreamingStateIntent())
	return errors.Join(resetErr, clearErr)
}

func (e *outputReducer) AssistantCommit(response steering.AssistantResponse, result *steeringAssistantCommitResult) error {
	message := llm.Message{
		Role: llm.RoleAssistant, NativeResponse: response.NativeResponse,
		Content: response.Content, Phase: response.Phase,
		ToolCalls: response.ToolCalls, ReasoningItems: response.ReasoningItems,
	}
	stepID, provenanceErr := e.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	e.activity = workflowPostCompletionDurableActivity
	if result == nil {
		return errors.New("assistant commit requires a result destination")
	}
	visible := VisibleChatEntriesFromMessage(message)
	finalizes := committedAssistantMessageFinalizesStreaming(message, visible)
	if finalizes {
		streams, _ := e.transcriptRuntimeState().StreamingSnapshot()
		finalText := ""
		if message.Content != nil {
			finalText = *message.Content
		}
		if message.NativeResponse == nil && len(streams) > 0 && !llm.AssistantResponseTextExtendsStream(streams[0].Text, finalText) {
			outcome, resolveErr := e.resolveCompletedResponseStreamRaw(stepID, completedResponseAbortInstruction())
			result.resolution = outcome
			if resolveErr != nil {
				return resolveErr
			}
		}
	}
	err := e.record(e.appendMessageRaw(&stepID, message, steeringMessageEventNone, &result.provenance, nil))
	if err != nil || !e.receipt.Committed {
		return err
	}
	instruction := completedResponseAbortInstruction()
	if finalizes && len(visible) > 0 {
		instruction = completedResponseFinalizeInstruction(message, result.provenance)
	} else if len(visible) > 0 {
		result.resolution = completedResponseResolutionOutcome{kind: completedResponseResolutionAbsent}
		if err := e.emitCommittedAssistantMessageEventRaw(stepID, steeringCommittedAssistantMessage{
			message: message, provenance: cloneTranscriptCommittedRowProvenance(result.provenance),
		}, nil); err != nil {
			return err
		}
	}
	outcome, resolveErr := e.resolveCompletedResponseStreamRaw(stepID, instruction)
	if len(visible) > 0 && !finalizes {
		outcome.committedAssistantEventPublished = true
	}
	result.resolution = outcome
	return resolveErr
}

func steerAssistantDeltaIntent(delta llm.AssistantDelta) steeringIntent {

	return steering.AssistantDelta[*outputReducer](delta)
}

func (e *outputReducer) AssistantDelta(delta llm.AssistantDelta) error {
	stepID, provenanceErr := e.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	if delta.Text == "" {
		return nil
	}
	revision, err := e.TranscriptRevision()
	if err != nil {
		return err
	}
	appended := e.transcriptRuntimeState().AppendStreamingDelta(stepID, revision, e.CommittedTranscriptEntryCount(), delta)
	for _, superseded := range appended.superseded {
		reason := AssistantStreamAbortSuperseded
		if err := e.emitStreamingAssistantCleanupEventsRaw(
			stepID,
			&superseded.Metadata,
			&superseded.StreamID,
			&reason,
			superseded.SourceState,
		); err != nil {
			return err
		}
	}
	return e.emitRaw(Event{
		Kind:                        EventAssistantDelta,
		StepID:                      exactStepIDPointer(stepID),
		AssistantDelta:              delta.Text,
		AssistantDeltaPhase:         delta.Phase,
		AssistantStreamMetadata:     &appended.stream.Metadata,
		AssistantTranscriptStreamID: &appended.stream.StreamID,
	})
}

func steerAssistantSourceCompleteIntent(input llm.AssistantSource) steeringIntent {

	return steering.AssistantSourceComplete[*outputReducer](input)
}

func (e *outputReducer) AssistantSourceComplete(input llm.AssistantSource) error {
	stepID, provenanceErr := e.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	revision, err := e.TranscriptRevision()
	if err != nil {
		return err
	}
	source, err := e.transcriptRuntimeState().completeStreamingSource(
		stepID, revision, e.CommittedTranscriptEntryCount(), input)
	if err != nil {
		return err
	}
	return e.emitRaw(Event{Kind: EventAssistantSourceComplete, StepID: exactStepIDPointer(stepID), AssistantSource: source})
}

func steerReasoningDeltaIntent(delta llm.ReasoningSummaryDelta) steeringIntent {

	return steering.ReasoningDelta[*outputReducer](delta)
}

func (e *outputReducer) ReasoningDelta(delta llm.ReasoningSummaryDelta) error {
	stepID, provenanceErr := e.requireExactStepID()
	if provenanceErr != nil {
		return provenanceErr
	}
	identity, replaced, err := e.transcriptRuntimeState().SetReasoningState(stepID, delta)
	if err != nil {
		return err
	}
	if replaced {
		// The wire reset replaces the Step's provisional trace collection;
		// reproject retained real traces in their existing order.
		if err := e.emitRaw(Event{Kind: EventReasoningDeltaReset, StepID: exactStepIDPointer(stepID)}); err != nil {
			return err
		}
		_, traces := e.transcriptRuntimeState().ReasoningSnapshot()
		for _, trace := range traces {
			retained := llm.ReasoningSummaryDelta{SourceCoordinate: &trace.Source, Text: trace.Text}
			if err := e.emitRaw(Event{
				Kind: EventReasoningDelta, StepID: exactStepIDPointer(stepID),
				ReasoningDelta: &retained, ReasoningTraceIdentity: &trace.Identity,
			}); err != nil {
				return err
			}
		}
	}
	return e.emitRaw(Event{
		Kind:                   EventReasoningDelta,
		StepID:                 exactStepIDPointer(stepID),
		ReasoningDelta:         &delta,
		ReasoningTraceIdentity: cloneTranscriptReasoningTraceIdentity(identity),
	})
}

func (e *outputReducer) replaceHistoryRaw(stepID string, payload historyReplacementPayload) (session.CommitReceipt, error) {
	projectedStart := e.CommittedTranscriptEntryCount()
	payload.CommittedEntryStart = &projectedStart
	payload.LatestRollbackCandidate = e.transcriptRuntimeState().LatestRollbackCandidate()
	if cache := e.modelRequests().RequestCache(); cache != nil {
		payload.CacheMetadata = cache.SnapshotMetadata(
			e.conversationPromptCacheKey(e.SessionID()),
			e.conversationPromptCacheKey(reviewerSessionID(e.SessionID())),
		)
	}
	record, adaptErr := sessionHistoryReplacementRecordFromRuntime(payload)
	if adaptErr != nil {
		return session.CommitReceipt{}, fmt.Errorf("adapt history replacement record: %w", adaptErr)
	}
	appended, receipt, appendErr := e.writer.AppendHistoryReplacement(
		textutil.OptionalExactString(stepID),
		record,
	)
	if appendErr != nil && !receipt.Committed {
		return receipt, appendErr
	}
	e.invalidateCompactedRuntime()
	entries, installErr := e.installHistoryReplacement(appended, payload)
	if installErr != nil {
		return receipt, errors.Join(appendErr, installErr)
	}
	emitErr := e.emitProjectedHistoryReplacementEntriesRaw(
		stepID,
		entries,
	)
	finishErr := e.finishCompactionCommit(stepID)
	return receipt, errors.Join(
		appendErr,
		emitErr,
		finishErr,
	)
}

func (e *Engine) emitProjectedHistoryReplacementEntriesRaw(
	stepID string,
	entries []ChatEntry,
) error {
	if e == nil || len(entries) == 0 {
		return nil
	}
	// Live subscribers must observe the same committed transcript progression that
	// restart hydration reconstructs from history_replaced. Emit projected
	// compaction rows before any later local entry.
	for idx, entry := range entries {
		copyEntry := clonePersistedChatEntry(entry)
		provenance := cloneTranscriptCommittedRowProvenance(entry.CommittedProvenance)
		if _, projected := transcriptCommittedRowFactFromChatEntry(copyEntry); projected && (provenance == nil || provenance.ProjectedOrdinal == nil) {
			return fmt.Errorf(
				"history replacement projected row %d lacks filtered ordinal (step_id=%v role=%q)",
				idx,
				copyEntry.StepID,
				copyEntry.Role,
			)
		}
		if err := e.emitRaw(Event{
			Kind:                       EventLocalEntryAdded,
			StepID:                     exactStepIDPointer(stepID),
			LocalEntry:                 &copyEntry,
			LocalEntryProjected:        true,
			CommittedTranscriptChanged: true,
			CommittedProvenance:        provenance,
		}); err != nil {
			return err
		}
	}
	return nil
}

func cloneToolResult(result tools.Result) tools.Result {
	copyResult := result
	copyResult.Summary = textutil.Pointer(result.Summary)
	copyResult.CondensedText = textutil.Pointer(result.CondensedText)
	copyResult.CompletedBackgroundSessionID = textutil.Pointer(result.CompletedBackgroundSessionID)
	copyResult.ModelWarnings = slices.Clone(result.ModelWarnings)
	if delta := textutil.Pointer(result.PresentationDelta); delta != nil {
		delta.ShellExitCode = textutil.Pointer(delta.ShellExitCode)
		delta.WholeFileDeletionFacts = slices.Clone(delta.WholeFileDeletionFacts)
		for i, fact := range delta.WholeFileDeletionFacts {
			delta.WholeFileDeletionFacts[i].OperationIDs = slices.Clone(fact.OperationIDs)
		}
		copyResult.PresentationDelta = delta
	}
	copyResult.Output = append(json.RawMessage(nil), result.Output...)
	copyResult.Presentation = clonePersistedToolCallMeta(result.Presentation)
	copyResult.QuestionAnswer = cloneAskQuestionAnswer(result.QuestionAnswer)
	copyResult.AnsweredBySessionID = cloneOptionalRuntimeSessionID(result.AnsweredBySessionID)
	return copyResult
}

func (e *Engine) emitResultGroupProjectionEvent(event Event) error {
	return e.emitRaw(event)
}
