package runtime

import (
	"context"
	"errors"
	"time"

	"core/prompts"
	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/workflow"
	"core/shared/textutil"
	"core/shared/transcriptmodel"
)

// A compacted output becomes request-ready at live request dispatch, which can
// happen immediately or after an arbitrarily long dormant interval.
type generationContext interface {
	generationContext()
}

type freshGenerationContext struct{}
type preparedGenerationContext struct{}
type pendingGenerationContext struct {
	replacement historyReplacementPayload
}

func (freshGenerationContext) generationContext()    {}
func (preparedGenerationContext) generationContext() {}
func (pendingGenerationContext) generationContext()  {}

func (e *Engine) generationContextSnapshot() generationContext {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.generationContext
}

func (e *Engine) setGenerationContext(generation generationContext) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.generationContext = generation
}

type compactionOutput struct {
	workflowInputEnd      *int
	backgroundNotices     []llm.ResponseItem
	preservedInstructions *session.CompactionPreservedInstructions
	summary               []llm.ResponseItem
	continuingCurrentNode *workflow.CurrentNodeReference
	preservedUserMessage  *llm.Message
	futureAgentMessage    *llm.Message
}

func (output compactionOutput) estimateTokens(estimator llm.TokenEstimator) int {
	var projection projectedGenerationContext
	if output.preservedInstructions != nil {
		projection.reminder = textutil.Value(selectedUserReminder(*output.preservedInstructions, time.Now()))
	}
	return llm.EstimateItemsTokens(estimator, output.items(projection))
}

func (e *Engine) estimatedProviderHistoryTokens() int {
	estimated := e.transcriptState.EstimatedProviderTokens()
	if pending, ok := e.generationContextSnapshot().(pendingGenerationContext); ok {
		estimated += pending.replacement.Output.estimateTokens(e.connectionSnapshot().TokenEstimator)
	}
	return estimated
}

func (output compactionOutput) items(projection projectedGenerationContext) []llm.ResponseItem {
	items := llm.ItemsFromMessages(projection.before)
	items = append(items, output.summary...)
	items = append(items, llm.ItemsFromMessages(projection.after)...)
	var continuation []llm.Message
	for _, message := range []*llm.Message{projection.reminder, output.preservedUserMessage, output.futureAgentMessage} {
		if message != nil {
			continuation = append(continuation, *message)
		}
	}
	return append(items, llm.ItemsFromMessages(continuation)...)
}

func continuationPrefix(engine session.CompactionEngine, meta metaContextProjection) []llm.Message {
	var before []llm.Message
	if engine == session.CompactionEngineRemote {
		before = append(before, llm.Message{
			Role: llm.RoleDeveloper, Content: textutil.Value(prompts.CompactionContinuationReminder),
		})
	}
	return append(before, meta.StablePrefix...)
}

func prepareGenerationContext(engine session.CompactionEngine, meta metaContextProjection, runningShells []llm.Message) (session.GenerationContextRecord, error) {
	before := continuationPrefix(engine, meta)
	after := append(runningShells, meta.Environment...)
	record := session.GenerationContextRecord{}
	for _, segment := range []struct {
		messages []llm.Message
		target   *[]session.MessageRecord
	}{{before, &record.BeforeSummary}, {after, &record.AfterSummary}} {
		for _, message := range segment.messages {
			stored, err := sessionMessageRecordFromLLM(message)
			if err != nil {
				return session.GenerationContextRecord{}, err
			}
			*segment.target = append(*segment.target, stored)
		}
	}
	return record, nil
}

// Live request operations prepare a saved generation once. Idle Session
// activation and inspection leave it pending.
func (e *Engine) prepareRequestGenerationContext(ctx context.Context, stepID string) error {
	pending, ok := e.generationContextSnapshot().(pendingGenerationContext)
	if !ok {
		return nil
	}
	if _, err := e.ensureLocked(); err != nil {
		return err
	}
	if e.workflowPromptActive() {
		var committedErr error
		trigger := workflowTaskPromptTriggerTaskDelivery
		if execution, active := e.currentNodeExecutionConfig(); active &&
			pending.replacement.Output.continuingCurrentNode != nil &&
			pending.replacement.Output.continuingCurrentNode.Equal(execution.Instructions.CurrentNode) {
			trigger = workflowTaskPromptTriggerCompaction
		}
		err := e.currentNodeExecutionSnapshot().delivery.apply(trigger, func(trigger workflowTaskPromptTrigger) error {
			if trigger == workflowTaskPromptTriggerResumeDelivery {
				// Pending summaries without an exact unfinished-Node origin
				// cannot inherit the prepared-generation Resume template.
				trigger = workflowTaskPromptTriggerAssignmentDelivery
			}
			// A target assignment already committed after the summary keeps its
			// original row; preparing base context must not deliver it again.
			if workflowAssignmentIdentityFromItems(e.transcriptState.SnapshotItems()) != nil {
				trigger = workflowTaskPromptTriggerResumeDelivery
			}
			receipt, err := e.commitGenerationContext(ctx, stepID, pending, trigger)
			if receipt.Committed {
				committedErr = err
				return nil
			}
			return err
		})
		return errors.Join(err, committedErr)
	}
	_, err := e.commitGenerationContext(ctx, stepID, pending, workflowTaskPromptTriggerTaskDelivery)
	return err
}

func (e *Engine) commitGenerationContext(ctx context.Context, stepID string, pending pendingGenerationContext, trigger workflowTaskPromptTrigger) (session.CommitReceipt, error) {
	meta, err := e.generationMetaContextProjection(ctx, trigger)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	reminders := e.compactionRunningShellReminder()
	id := e.SessionIdentity().ID
	holdings := e.cfg.Leases.Holdings(id)
	includeResources := len(holdings.Current)+len(holdings.Pending) > 0 || holdings.Lost != nil
	if includeResources {
		reminders = append(reminders, llm.Message{Role: llm.RoleDeveloper, Content: textutil.Value(resourceNotice(holdings, false))})
	}
	record, err := prepareGenerationContext(session.CompactionEngine(pending.replacement.Engine), meta, reminders)
	if err != nil {
		return session.CommitReceipt{}, err
	}
	if pending.replacement.Output.preservedInstructions != nil {
		record.ReminderDate = textutil.Value(time.Now())
	}
	receipt, err := e.steerWithCommitReceipt(stepID, steering.GenerationContext[*outputReducer](record))
	if receipt.Committed && includeResources {
		e.cfg.Leases.Announced(id, holdings, false)
	}
	if err != nil {
		return receipt, err
	}
	if !receipt.Committed {
		return receipt, errors.New("generation context was not committed")
	}
	return receipt, nil
}

func (out *outputReducer) GenerationContext(record session.GenerationContextRecord) error {
	stepID, err := out.requireExactStepID()
	if err != nil {
		return err
	}
	return out.record(out.commitGenerationContextRaw(stepID, record))
}

func (e *outputReducer) commitGenerationContextRaw(stepID string, record session.GenerationContextRecord) (session.CommitReceipt, error) {
	if _, pending := e.generationContextSnapshot().(pendingGenerationContext); !pending {
		return session.CommitReceipt{}, errors.New("generation context requires pending compaction output")
	}
	appended, receipt, err := e.writer.AppendRecord(textutil.OptionalExactString(stepID), record)
	if !receipt.Committed {
		return receipt, err
	}
	entries, installErr := e.installGenerationContext(appended)
	if installErr != nil {
		return receipt, errors.Join(err, installErr)
	}
	return receipt, errors.Join(err, e.emitProjectedHistoryReplacementEntriesRaw(stepID, entries))
}

type projectedGenerationContext struct {
	before, after []llm.Message
	reminder      *llm.Message
	entries       []ChatEntry
}

func projectGenerationContext(record session.EventRecord, context session.GenerationContextRecord, instructions *session.CompactionPreservedInstructions) (projectedGenerationContext, error) {
	var projection projectedGenerationContext
	for _, segment := range []struct {
		records []session.MessageRecord
		target  *[]llm.Message
	}{{context.BeforeSummary, &projection.before}, {context.AfterSummary, &projection.after}} {
		for _, stored := range segment.records {
			message, err := llmMessageFromSessionRecord(stored)
			if err != nil {
				return projectedGenerationContext{}, err
			}
			*segment.target = append(*segment.target, message)
			projection.entries = append(projection.entries, VisibleChatEntriesFromMessage(message)...)
		}
	}
	if instructions != nil {
		if context.ReminderDate == nil {
			return projectedGenerationContext{}, errors.New("preserved instructions require a generation date")
		}
		reminder := selectedUserReminder(*instructions, *context.ReminderDate)
		projection.reminder = &reminder
		projection.entries = append(projection.entries, ChatEntry{
			Visibility:            messageTypeTranscriptVisibility(reminder.MessageType),
			Role:                  string(transcript.EntryRoleCompactionPreservedUserMessage),
			PreservedInstructions: &PreservedInstructions{Count: len(instructions.Messages), Body: *reminder.Content},
		})
	}
	var err error
	projection.entries, err = committedCompactionEntries(record, projection.entries)
	return projection, err
}

func (e *Engine) installGenerationContext(record session.EventRecord) ([]ChatEntry, error) {
	pending, ok := e.generationContextSnapshot().(pendingGenerationContext)
	if !ok {
		return nil, errors.New("generation context has no pending compaction output")
	}
	payload, err := record.Payload()
	if err != nil {
		return nil, err
	}
	context := payload.(session.GenerationContextRecord)
	output := pending.replacement.Output
	projection, err := projectGenerationContext(record, context, output.preservedInstructions)
	if err != nil {
		return nil, err
	}
	e.transcriptState.prepareGeneration(output.items(projection), projection.entries, output.preservedInstructions)
	e.setGenerationContext(preparedGenerationContext{})
	return projection.entries, nil
}

func compactionOutputFromRecord(record session.CompactedOutput) (compactionOutput, error) {
	output := compactionOutput{preservedInstructions: record.PreservedInstructions}
	if record.ContinuingCurrentNode != nil {
		reference, err := record.ContinuingCurrentNode.Reference()
		if err != nil {
			return compactionOutput{}, err
		}
		output.continuingCurrentNode = &reference
	}
	summary, err := restoredProviderHistory(record.Summary)
	if err != nil {
		return compactionOutput{}, err
	}
	output.summary = summary
	output.backgroundNotices, err = restoredProviderHistory(record.BackgroundNotices)
	if err != nil {
		return compactionOutput{}, err
	}
	if record.PreservedUserMessage != nil {
		message, err := llmMessageFromSessionRecord(*record.PreservedUserMessage)
		if err != nil {
			return compactionOutput{}, err
		}
		output.preservedUserMessage = &message
	}
	if record.FutureAgentMessage != nil {
		message, err := llmMessageFromSessionRecord(*record.FutureAgentMessage)
		if err != nil {
			return compactionOutput{}, err
		}
		output.futureAgentMessage = &message
	}
	return output, nil
}

func compactedOutputRecord(output compactionOutput) (session.CompactedOutput, error) {
	record := session.CompactedOutput{
		PreservedInstructions: output.preservedInstructions,
		BackgroundNotices:     sessionProviderHistory(output.backgroundNotices),
	}
	if node := output.continuingCurrentNode; node != nil {
		record.ContinuingCurrentNode = &session.CompactionCurrentNode{TaskID: node.TaskID, NodeID: node.NodeID}
		if branch, present := node.TransitionBranchKey(); present {
			record.ContinuingCurrentNode.TransitionBranchKey = &branch
		}
	}
	record.Summary = sessionProviderHistory(llm.PrepareResponsesInputItems(output.summary))
	if output.futureAgentMessage != nil {
		stored, err := sessionMessageRecordFromLLM(*output.futureAgentMessage)
		if err != nil {
			return session.CompactedOutput{}, err
		}
		record.FutureAgentMessage = &stored
	}
	return record, nil
}

func (e *Engine) finishCompactionCommit(stepID string) error {
	return errors.Join(
		e.emitRaw(Event{Kind: EventConversationUpdated, StepID: exactStepIDPointer(stepID)}),
		e.resetWorkflowProtocolViolationBudget(),
	)
}
