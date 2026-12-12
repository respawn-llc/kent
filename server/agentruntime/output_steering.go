package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

// Each command owns its payload and the effect of a successful mutation on
// Workflow post-completion. A failed command can still carry a durable receipt.
type steeringIntent func(*steeringOutput) error

type steeringOutput struct {
	*Engine
	steeringProvenance
	receipt  session.CommitReceipt
	activity workflowPostCompletionActivity
}

func (out *steeringOutput) record(receipt session.CommitReceipt, err error) error {
	out.receipt = receipt
	return err
}

func steerStepCommand(apply func(*steeringOutput, string) error) steeringIntent {
	return func(out *steeringOutput) error {
		stepID, err := out.requireExactStepID()
		if err != nil {
			return err
		}
		return apply(out, stepID)
	}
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

// Callers own batch order. Only the last command's receipt acknowledges the
// batch: an earlier committed prefix cannot acknowledge pending meta context.
func (e *Engine) applySteering(provenance steeringProvenance, intents ...steeringIntent) (session.CommitReceipt, error) {
	var receipt session.CommitReceipt
	for i, command := range intents {
		out := steeringOutput{Engine: e, steeringProvenance: provenance}
		err := command(&out)
		if i == len(intents)-1 {
			receipt = out.receipt
		}
		if err != nil {
			return receipt, err
		}
		e.compactionRuntimeState().ApplyWorkflowPostCompletionActivity(out.activity)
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

func requireExactSteeringStepID(stepID *string) (string, error) {
	if stepID == nil {
		return "", errors.New("steering intent requires exact Step provenance")
	}
	identity, err := runtimeids.ParseStepID(*stepID)
	if err != nil {
		return "", errors.New("steering intent requires exact Step provenance")
	}
	return identity.String(), nil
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
	return awaitEngineRuntimeOperation(
		context.Background(),
		e,
		func(context.Context) (session.CommitReceipt, error) {
			return e.steerWithCommitReceiptRaw(sessionSteeringProvenance(), intents...)
		},
	)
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

func steerMessageIntent(message llm.Message) steeringIntent {
	return messageCommand(message, steeringMessageEventDefault, nil)
}

func steerSilentMessageIntent(message llm.Message) steeringIntent {
	return messageCommand(message, steeringMessageEventNone, nil)
}

func steerMessagesIntent(messages []llm.Message) []steeringIntent {
	return messageCommands(messages, steeringMessageEventDefault)
}

func steerSilentMessagesIntent(messages []llm.Message) []steeringIntent {
	return messageCommands(messages, steeringMessageEventNone)
}

func messageCommands(messages []llm.Message, policy steeringMessageEventPolicy) []steeringIntent {
	commands := make([]steeringIntent, 0, len(messages))
	for _, message := range messages {
		commands = append(commands, messageCommand(message, policy, nil))
	}
	return commands
}

func messageCommand(message llm.Message, policy steeringMessageEventPolicy, source *runtimeids.QueueItemID) steeringIntent {
	return func(out *steeringOutput) error {
		out.activity = workflowPostCompletionMessageActivity(message)
		return out.record(out.appendMessageRaw(out.stepID(), message, policy, nil, source))
	}
}

func steerPreparedModelInputIntent(ctx context.Context, prepared *preparedUserInjections, thinking nativeThinkingProjection) steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		input := steeringPreparedModelInput{ctx: ctx, prepared: prepared, thinking: thinking}
		err := out.record(out.appendPreparedModelInput(&stepID, input))
		if err == nil && (len(prepared.groups) > 0 || len(prepared.prefix) > 0) {
			out.activity = workflowPostCompletionDurableActivity
		}
		return err
	})
}

func steerLocalEntryIntent(entry storedLocalEntry) steeringIntent {
	return localEntryIntent(entry, nil)
}

func steerReasoningLocalEntryIntent(entry storedLocalEntry, identity TranscriptReasoningTraceIdentity) steeringIntent {
	return localEntryIntent(entry, &identity)
}

func localEntryIntent(entry storedLocalEntry, identity *TranscriptReasoningTraceIdentity) steeringIntent {
	return func(out *steeringOutput) error {
		receipt, _, err := out.appendPersistedLocalEntryRecordRaw(out.stepID(), entry, identity)
		return out.record(receipt, err)
	}
}

func steerGoalNoticeAndStatusIntent(message llm.Message, update GoalStatusUpdate) steeringIntent {
	return func(out *steeringOutput) error {
		out.activity = workflowPostCompletionDurableActivity
		err := out.record(out.appendMessageRaw(out.stepID(), message, steeringMessageEventDefault, nil, nil))
		if !out.receipt.Committed {
			return err
		}
		return errors.Join(err, out.emitRaw(Event{Kind: EventGoalStatusUpdated, StepID: out.stepID(), GoalStatus: &update}))
	}
}

func steerReviewerFeedbackIntent(suggestions []string, visibility transcript.EntryVisibility) steeringIntent {
	suggestions = append([]string(nil), suggestions...)
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		stored, err := sessionEntryVisibilityFromRuntime(visibility)
		if err != nil {
			return err
		}
		record := session.ReviewerFeedbackRecord{ID: runtimeids.NewReviewerFeedbackID(), Suggestions: suggestions, Visibility: stored}
		return out.appendReviewerRecord(stepID, record, func(provenance *TranscriptCommittedRowProvenance) ChatEntry {
			return reviewerFeedbackChatEntryFromSessionRecord(record, stepID, provenance)
		})
	})
}

func steerReviewerErrorIntent(detail string) steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		record := session.ReviewerErrorRecord{ID: runtimeids.NewReviewerErrorID(), Detail: detail}
		return out.appendReviewerRecord(stepID, record, func(provenance *TranscriptCommittedRowProvenance) ChatEntry {
			return reviewerErrorChatEntryFromSessionRecord(record, stepID, provenance)
		})
	})
}

func (out *steeringOutput) appendReviewerRecord(stepID string, record session.EventRecordPayload, project func(*TranscriptCommittedRowProvenance) ChatEntry) error {
	out.activity = workflowPostCompletionDurableActivity
	appended, receipt, err := out.eventLog.AppendRecord(&stepID, record)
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
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		return out.record(out.replaceHistoryRaw(stepID, payload))
	})
}

func steerResultGroupReportIntent(collector *resultGroupCollector, callID runtimeids.ToolCallID, unit resultGroupUnit, outcome **resultGroupReportOutcome) steeringIntent {
	unit = cloneResultGroupUnit(unit)
	return func(*steeringOutput) error {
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
}

func steerResultGroupOperationalFailureIntent(collector *resultGroupCollector, cause error) steeringIntent {
	return func(*steeringOutput) error {
		if collector == nil || cause == nil {
			return errors.New("result group failure requires collector and cause")
		}
		fatal, err := collector.abortOperational(cause)
		if err != nil {
			return err
		}
		return fatal
	}
}

func steerResultGroupFlushIntent(collector *resultGroupCollector) steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		if collector == nil {
			return out.flushResultGroup(stepID, nil)
		}
		cursor := collector.cursor
		err := out.flushResultGroup(stepID, collector)
		if collector.cursor > cursor {
			out.activity = workflowPostCompletionDurableActivity
		}
		return err
	})
}

func steerResultGroupCloseIntent(collector *resultGroupCollector) steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		return out.closeResultGroup(stepID, collector)
	})
}

func steerCompactionActivityIntent(active bool, mode string, count int, activeKind ActiveKind) steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		if active {
			if !activeKind.Valid() {
				return errors.New("compaction activity requires a valid active kind")
			}
			out.compactionRuntimeState().SetActive(stepID, strings.TrimSpace(mode), count, activeKind)
		} else {
			out.compactionRuntimeState().ClearActive(stepID)
		}
		return out.emitRaw(Event{Kind: EventRuntimeActivityChanged})
	})
}

func steerAgentActivityIntent(completedAt time.Time) steeringIntent {
	return func(out *steeringOutput) error {
		if err := out.store.RecordAgentActivity(completedAt); err != nil {
			return out.emitRaw(Event{
				Kind: EventContextFactsPersistFailed, StepID: out.stepID(),
				Error: fmt.Errorf("persist Session model/tool activity: %w", err).Error(),
			})
		}
		return nil
	}
}

func steerConnectionReplacementIntent(replacement config.ConnectionReplacement) steeringIntent {
	return func(out *steeringOutput) error {
		out.transcriptRuntimeState().SetConnectionReplacement(replacement)
		return nil
	}
}

func steerLiveToolAbortIntent(reason string) steeringIntent {
	return func(out *steeringOutput) error {
		return out.emitLiveToolAbortsRaw(strings.TrimSpace(reason))
	}
}

func steerCommittedAssistantMessageIntent(msg llm.Message, provenance *TranscriptCommittedRowProvenance) steeringIntent {
	committed := steeringCommittedAssistantMessage{message: msg, provenance: cloneTranscriptCommittedRowProvenance(provenance)}
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		out.activity = workflowPostCompletionDurableActivity
		return out.emitCommittedAssistantMessageRaw(stepID, committed)
	})
}

func steerCompletedResponseResolutionIntent(instruction completedResponseResolutionInstruction, outcome *completedResponseResolutionOutcome) steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		if outcome == nil {
			return errors.New("completed response stream resolution requires an outcome destination")
		}
		out.activity = workflowPostCompletionDurableActivity
		resolved, err := out.resolveCompletedResponseStreamRaw(stepID, instruction)
		if err == nil {
			*outcome = resolved
		}
		return err
	})
}

func steerClearStreamingStateIntent() steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		reason := AssistantStreamAbortSuperseded
		var errs []error
		for _, stream := range out.clearStreamingAssistantStateRaw() {
			errs = append(errs, out.emitStreamingAssistantCleanupEventsRaw(stepID, &stream.Metadata, &stream.StreamID, &reason, stream.SourceState))
		}
		return errors.Join(errs...)
	})
}

func steerClearReasoningStateIntent() steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		out.transcriptRuntimeState().ClearReasoningState(stepID)
		return nil
	})
}

func steerResetReasoningStateIntent() steeringIntent {
	return steerStepCommand(func(out *steeringOutput, stepID string) error {
		out.transcriptRuntimeState().ResetReasoningTraces(stepID)
		return out.emitRaw(Event{Kind: EventReasoningDeltaReset, StepID: &stepID})
	})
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

func steerAssistantCommitIntent(message llm.Message, result *steeringAssistantCommitResult) steeringIntent {
	return steerStepCommand(func(e *steeringOutput, stepID string) error {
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
	})
}
func steerEventIntent(event Event) steeringIntent {
	return func(e *steeringOutput) error {
		evt := event
		if evt.StepID == nil {
			evt.StepID = e.stepID()
		}
		if evt.Kind == EventToolCallStarted && evt.ToolCall != nil {
			eventStepID, err := requireExactSteeringStepID(evt.StepID)
			if err != nil {
				return err
			}
			change, err := e.transcriptRuntimeState().RecordLiveToolStart(eventStepID, *evt.ToolCall)
			if err != nil {
				return err
			}
			if change == liveToolStartUnchanged {
				return nil
			}
			if change == liveToolStartCreated {
				e.liveRun.recordToolStart(eventStepID)
			}
		}
		return e.emitRaw(evt)
	}
}
func steerAssistantDeltaIntent(delta llm.AssistantDelta) steeringIntent {
	return steerStepCommand(func(e *steeringOutput, stepID string) error {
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
	})
}
func steerAssistantSourceCompleteIntent(input llm.AssistantSource) steeringIntent {
	return steerStepCommand(func(e *steeringOutput, stepID string) error {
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
	})
}
func steerReasoningDeltaIntent(delta llm.ReasoningSummaryDelta) steeringIntent {
	return steerStepCommand(func(e *steeringOutput, stepID string) error {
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
	})
}
func (e *Engine) replaceHistoryRaw(stepID string, payload historyReplacementPayload) (session.CommitReceipt, error) {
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
	appended, receipt, appendErr := e.eventLog.AppendHistoryReplacement(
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
