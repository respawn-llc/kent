package runtime

import (
	"core/shared/runtimeids"
	"errors"
	"fmt"
	"sync/atomic"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/server/tools"
	"core/shared/textutil"
	"core/shared/toolspec"
)

type resultGroupCallIdentity struct {
	CallID     runtimeids.ToolCallID
	Name       toolspec.ID
	OutputKind session.ToolOutputKind
}

type resultGroupUnit struct {
	result tools.Result
}

type resultGroupSlot struct {
	ordinal int
	call    resultGroupCallIdentity
	result  *resultGroupUnit
}

type resultGroupCollectorState uint8

const (
	resultGroupCollectorActive resultGroupCollectorState = iota + 1
	resultGroupCollectorAborted
	resultGroupCollectorClosed
)

type resultGroupReportOutcome uint8

const (
	resultGroupReportAccepted resultGroupReportOutcome = iota + 1
	resultGroupReportIgnoredAfterAbort
)

type resultGroupFatal struct {
	Committed bool
	Cause     error
}

type resultGroupRuntimeAbort struct {
	fatal     *resultGroupFatal
	ancillary error
}

func (e *resultGroupRuntimeAbort) Error() string {
	return errors.Join(e.fatal, e.ancillary).Error()
}

func (e *resultGroupRuntimeAbort) Unwrap() []error {
	if e.ancillary == nil {
		return []error{e.fatal}
	}
	return []error{e.fatal, e.ancillary}
}

func (f resultGroupFatal) Error() string {
	if f.Cause == nil {
		return fmt.Sprintf("result group durability failed (committed=%t)", f.Committed)
	}
	return fmt.Sprintf(
		"result group durability failed (committed=%t): %v",
		f.Committed,
		f.Cause,
	)
}

func (f resultGroupFatal) Unwrap() error {
	return f.Cause
}

func (f resultGroupFatal) RuntimeAbortDisposition() (bool, error) {
	return f.Committed, f.Cause
}

func resultGroupFatalFromError(err error) (*resultGroupFatal, bool) {
	var fatal *resultGroupFatal
	if !errors.As(err, &fatal) {
		return nil, false
	}
	return fatal, true
}

type resultGroupCollector struct {
	slots  []resultGroupSlot
	cursor int
	state  resultGroupCollectorState
	fatal  atomic.Pointer[resultGroupFatal]
}

func newResultGroupCollector(roster []resultGroupCallIdentity) (*resultGroupCollector, error) {
	if len(roster) == 0 {
		return nil, errors.New("result group roster is required")
	}
	slots := make([]resultGroupSlot, len(roster))
	seen := make(map[runtimeids.ToolCallID]struct{}, len(roster))
	for ordinal, call := range roster {
		if call.CallID == "" {
			return nil, fmt.Errorf("result group call %d ID is required", ordinal)
		}
		if _, exists := seen[call.CallID]; exists {
			return nil, fmt.Errorf("result group call ID %q is duplicated", call.CallID)
		}
		seen[call.CallID] = struct{}{}
		switch call.OutputKind {
		case session.ToolOutputKindFunction, session.ToolOutputKindCustom:
		default:
			return nil, fmt.Errorf(
				"result group call %q has invalid output kind %q",
				call.CallID,
				call.OutputKind,
			)
		}
		slots[ordinal] = resultGroupSlot{
			ordinal: ordinal,
			call:    call,
		}
	}
	return &resultGroupCollector{
		slots: slots,
		state: resultGroupCollectorActive,
	}, nil
}

func (c *resultGroupCollector) report(
	callID runtimeids.ToolCallID,
	unit resultGroupUnit,
) (*resultGroupReportOutcome, error) {
	if c == nil {
		return nil, errors.New("result group collector is required")
	}
	switch c.state {
	case resultGroupCollectorAborted:
		outcome := resultGroupReportIgnoredAfterAbort
		return &outcome, nil
	case resultGroupCollectorClosed:
		return nil, errors.New("result group collector is closed")
	case resultGroupCollectorActive:
	default:
		return nil, fmt.Errorf("result group collector has invalid state %d", c.state)
	}
	for index := range c.slots {
		slot := &c.slots[index]
		if slot.call.CallID != callID {
			continue
		}
		if slot.result != nil {
			return nil, fmt.Errorf("result group call %q was already reported", callID)
		}
		copyUnit := cloneResultGroupUnit(unit)
		slot.result = &copyUnit
		outcome := resultGroupReportAccepted
		return &outcome, nil
	}
	return nil, fmt.Errorf("result group call %q is not in the roster", callID)
}

func (c *resultGroupCollector) readyPrefix() []resultGroupUnit {
	if c == nil || c.state != resultGroupCollectorActive {
		return nil
	}
	result := make([]resultGroupUnit, 0, len(c.slots)-c.cursor)
	for index := c.cursor; index < len(c.slots); index++ {
		if c.slots[index].result == nil {
			break
		}
		result = append(result, cloneResultGroupUnit(*c.slots[index].result))
	}
	return result
}

func (c *resultGroupCollector) result(callID runtimeids.ToolCallID) (tools.Result, bool, error) {
	if c == nil {
		return tools.Result{}, false, errors.New("result group collector is required")
	}
	for _, slot := range c.slots {
		if slot.call.CallID != callID {
			continue
		}
		if slot.result == nil {
			return tools.Result{}, false, nil
		}
		return cloneToolResult(slot.result.result), true, nil
	}
	return tools.Result{}, false, fmt.Errorf("result group call %q is not in the roster", callID)
}

func (c *resultGroupCollector) advanceReadyPrefix(count int) error {
	if c == nil {
		return errors.New("result group collector is required")
	}
	if c.state != resultGroupCollectorActive {
		return fmt.Errorf(
			"result group collector cannot advance in state %d",
			c.state,
		)
	}
	ready := c.readyPrefix()
	if count <= 0 || count > len(ready) {
		return fmt.Errorf(
			"result group cursor advance %d exceeds ready prefix %d at cursor %d",
			count,
			len(ready),
			c.cursor,
		)
	}
	c.cursor += count
	return nil
}

func (c *resultGroupCollector) requireCompleteForClose() error {
	if c == nil {
		return errors.New("result group collector is required")
	}
	if c.state == resultGroupCollectorAborted {
		return nil
	}
	if c.state != resultGroupCollectorActive {
		return fmt.Errorf(
			"result group collector cannot prepare close in state %d",
			c.state,
		)
	}
	for index := c.cursor; index < len(c.slots); index++ {
		if c.slots[index].result == nil {
			return fmt.Errorf(
				"result group close found empty slot ordinal=%d call_id=%q cursor=%d slots=%d",
				c.slots[index].ordinal,
				c.slots[index].call.CallID,
				c.cursor,
				len(c.slots),
			)
		}
	}
	return nil
}

func (c *resultGroupCollector) abort(fatal resultGroupFatal) {
	if c == nil {
		return
	}
	if fatal.Cause == nil {
		panic("result group fatal cause is required")
	}
	copyFatal := fatal
	if c.fatal.CompareAndSwap(nil, &copyFatal) {
		c.state = resultGroupCollectorAborted
	}
}

func (c *resultGroupCollector) abortOperational(cause error) (*resultGroupFatal, error) {
	if c == nil {
		return nil, errors.New("result group collector is required")
	}
	if cause == nil {
		return nil, errors.New("result group operational abort cause is required")
	}
	if fatal := c.fatalSnapshot(); fatal != nil {
		return fatal, nil
	}
	if c.state != resultGroupCollectorActive {
		return nil, fmt.Errorf(
			"result group collector cannot abort operationally in state %d",
			c.state,
		)
	}
	c.abort(resultGroupFatal{Committed: false, Cause: cause})
	fatal := c.fatalSnapshot()
	if fatal == nil {
		panic("result group operational abort did not store fatal")
	}
	return fatal, nil
}

func (c *resultGroupCollector) fatalSnapshot() *resultGroupFatal {
	if c == nil {
		return nil
	}
	fatal := c.fatal.Load()
	if fatal == nil {
		return nil
	}
	copyFatal := *fatal
	return &copyFatal
}

func (e *Engine) abortResultGroupForOperationalFailure(
	stepID string,
	collector *resultGroupCollector,
	cause error,
) *resultGroupFatal {
	if collector == nil {
		panic("result group operational failure requires collector")
	}
	if cause == nil {
		panic("result group operational failure requires cause")
	}
	if fatal := collector.fatalSnapshot(); fatal != nil {
		return fatal
	}
	steerErr := e.steerRuntimeClose(
		stepID, steering.ResultGroupOperationalFailure[*outputReducer](collector, cause),
	)
	fatal := collector.fatalSnapshot()
	if fatal == nil {
		fatal, _ = collector.abortOperational(errors.Join(cause, steerErr))
	}
	return fatal
}

func (c *resultGroupCollector) close() error {
	if c == nil {
		return errors.New("result group collector is required")
	}
	switch c.state {
	case resultGroupCollectorAborted:
		c.state = resultGroupCollectorClosed
		return nil
	case resultGroupCollectorActive:
		if err := c.requireCompleteForClose(); err != nil {
			return err
		}
		if c.cursor != len(c.slots) {
			return fmt.Errorf(
				"result group close cursor=%d slots=%d",
				c.cursor,
				len(c.slots),
			)
		}
		c.state = resultGroupCollectorClosed
		return nil
	case resultGroupCollectorClosed:
		return errors.New("result group collector is already closed")
	default:
		return fmt.Errorf("result group collector has invalid state %d", c.state)
	}
}

func cloneResultGroupUnit(unit resultGroupUnit) resultGroupUnit {
	return resultGroupUnit{result: cloneToolResult(unit.result)}
}

type resultGroupPreparedUnit struct {
	completion        preparedFinalizedToolCompletion
	completionStart   int
	output            preparedMessageProjection
	outputRecordIndex int
}

type resultGroupProjectionPlan struct {
	payloads []session.EventRecordPayload
	units    []resultGroupPreparedUnit
	webps    []session.WebPArtifact
}

func (plan resultGroupProjectionPlan) discardWebPs(store *session.Store) error {
	var err error
	for _, webp := range plan.webps {
		err = errors.Join(err, store.ReleaseWebP(webp))
	}
	return err
}

func resultGroupRosterFromAcceptedCalls(calls acceptedResponseCalls) []resultGroupCallIdentity {
	ordered := calls.toolCalls()
	roster := make([]resultGroupCallIdentity, len(ordered))
	for index, call := range ordered {
		roster[index] = resultGroupIdentityFromToolCall(call)
	}
	return roster
}

func resultGroupIdentityFromToolCall(call llm.ToolCall) resultGroupCallIdentity {
	outputKind := session.ToolOutputKindFunction
	if call.Custom {
		outputKind = session.ToolOutputKindCustom
	}
	return resultGroupCallIdentity{
		CallID:     call.ID,
		Name:       toolspec.ID(call.Name),
		OutputKind: outputKind,
	}
}

func (e *outputReducer) flushResultGroup(
	stepID string,
	collector *resultGroupCollector,
) error {
	if collector == nil {
		return errors.New("result group collector is required")
	}
	if fatal := collector.fatalSnapshot(); fatal != nil {
		return fatal
	}
	ready := collector.readyPrefix()
	if len(ready) == 0 {
		return nil
	}
	plan, err := e.prepareResultGroupProjection(stepID, collector, ready)
	if err != nil {
		collector.abort(resultGroupFatal{Committed: false, Cause: errors.Join(err, plan.discardWebPs(e.store))})
		return collector.fatalSnapshot()
	}
	records, receipt, appendErr := e.writer.AppendRecordsAtomic(
		textutil.OptionalExactString(stepID),
		plan.payloads,
	)
	if !receipt.Committed {
		fatal := resultGroupFatal{Committed: false, Cause: appendErr}
		if fatal.Cause == nil {
			fatal.Cause = errors.New("result group append did not commit")
		}
		var indeterminate *session.IndeterminatePersistenceError
		if !errors.As(appendErr, &indeterminate) {
			fatal.Cause = errors.Join(fatal.Cause, plan.discardWebPs(e.store))
		}
		collector.abort(fatal)
		return collector.fatalSnapshot()
	}
	if err := collector.advanceReadyPrefix(len(ready)); err != nil {
		panic(fmt.Sprintf(
			"committed result group failed cursor advance (step_id=%q results=%d records=%d error=%v)",
			stepID,
			len(ready),
			len(records),
			err,
		))
	}
	if projectionErr := e.applyResultGroupProjection(stepID, plan, records); projectionErr != nil {
		fatal := resultGroupFatal{Committed: true, Cause: projectionErr}
		collector.abort(fatal)
		return collector.fatalSnapshot()
	}
	if appendErr != nil {
		fatal := resultGroupFatal{Committed: true, Cause: appendErr}
		collector.abort(fatal)
		return collector.fatalSnapshot()
	}
	return nil
}

func (e *outputReducer) closeResultGroup(
	stepID string,
	collector *resultGroupCollector,
) error {
	if collector == nil {
		return errors.New("result group collector is required")
	}
	if fatal := collector.fatalSnapshot(); fatal != nil {
		closeErr := collector.close()
		return errors.Join(fatal, closeErr)
	}
	if err := collector.requireCompleteForClose(); err != nil {
		return err
	}
	if len(collector.readyPrefix()) > 0 {
		if err := e.flushResultGroup(stepID, collector); err != nil {
			closeErr := collector.close()
			return errors.Join(err, closeErr)
		}
	}
	return collector.close()
}

func (e *Engine) prepareResultGroupProjection(
	stepID string,
	collector *resultGroupCollector,
	units []resultGroupUnit,
) (resultGroupProjectionPlan, error) {
	plan := resultGroupProjectionPlan{
		payloads: make([]session.EventRecordPayload, 0, len(units)*2),
		units:    make([]resultGroupPreparedUnit, 0, len(units)),
	}
	for index, unit := range units {
		slotIndex := collector.cursor + index
		if slotIndex >= len(collector.slots) {
			return plan, fmt.Errorf("result group projection slot %d exceeds roster %d", slotIndex, len(collector.slots))
		}
		slot := collector.slots[slotIndex]
		if unit.result.CallID != slot.call.CallID {
			return plan, fmt.Errorf("result group unit call %q does not match slot %q at ordinal %d", unit.result.CallID, slot.call.CallID, slot.ordinal)
		}
		var webp *externalWebPCompletion
		if prepared := unit.result.WebP; prepared != nil && e.store.UsesExternalWebP() {
			artifact, err := e.store.StageWebP(prepared.Bytes, prepared.OriginalPath, prepared.Raw, prepared.Detail)
			if err != nil {
				return plan, err
			}
			plan.webps = append(plan.webps, artifact)
			webp = &externalWebPCompletion{file: artifact, kind: slot.call.OutputKind}
		}
		completion, err := e.prepareFinalizedToolCompletion(e.finalizeLiveToolCompletion(unit.result), webp)
		if err != nil {
			return plan, fmt.Errorf("prepare result group completion %q: %w", slot.call.CallID, err)
		}
		prepared := resultGroupPreparedUnit{completion: completion, completionStart: len(plan.payloads)}
		plan.payloads = append(plan.payloads, completion.records...)
		result := completion.storedCompletion.Result
		output := llm.Message{
			Role:        llm.RoleTool,
			ToolCallID:  textutil.Value(result.CallID),
			Name:        textutil.Value(string(result.Name)),
			MessageType: llm.ToolOutputMessageType(slot.call.OutputKind == session.ToolOutputKindCustom),
		}
		if webp == nil {
			output.Content = textutil.Value(string(result.Output))
		}
		preparedOutput, err := e.prepareMessageProjection(textutil.OptionalExactString(stepID), output)
		if err != nil {
			return plan, fmt.Errorf("prepare result group output %q: %w", slot.call.CallID, err)
		}
		prepared.output = preparedOutput
		prepared.outputRecordIndex = len(plan.payloads)
		plan.payloads = append(plan.payloads, preparedOutput.record)
		plan.units = append(plan.units, prepared)
	}
	return plan, nil
}

func (e *Engine) applyResultGroupProjection(
	stepID string,
	plan resultGroupProjectionPlan,
	records []session.EventRecord,
) error {
	if len(records) != len(plan.payloads) {
		return fmt.Errorf(
			"committed result group returned %d records, want %d",
			len(records),
			len(plan.payloads),
		)
	}
	type projectedResultGroupUnit struct {
		unit                 resultGroupPreparedUnit
		completionProvenance TranscriptCommittedRowProvenance
		feedbackProvenance   *TranscriptCommittedRowProvenance
	}
	projected := make([]projectedResultGroupUnit, 0, len(plan.units))
	for _, unit := range plan.units {
		callID := unit.completion.storedCompletion.CallID
		if _, live := e.transcriptRuntimeState().liveTools.Lookup(callID); !live {
			return fmt.Errorf("project committed result group: live tool call %q is unavailable", callID)
		}
	}
	for _, unit := range plan.units {
		applied, err := e.applyPreparedFinalizedToolCompletion(textutil.OptionalExactString(stepID), unit.completion, records[unit.completionStart:unit.outputRecordIndex])
		if err != nil {
			return err
		}
		callID := unit.completion.storedCompletion.CallID
		e.transcriptRuntimeState().CompleteLiveTool(callID)
		if err := e.applyPreparedMessageProjection(
			textutil.OptionalExactString(stepID),
			unit.output,
		); err != nil {
			return fmt.Errorf(
				"append result group output projection %q: %w",
				callID,
				err,
			)
		}
		projected = append(projected, projectedResultGroupUnit{
			unit:                 unit,
			completionProvenance: applied.completionProvenance,
			feedbackProvenance:   applied.feedbackProvenance,
		})
	}
	for _, projection := range projected {
		result := cloneToolResult(projection.unit.completion.storedCompletion.Result)
		if err := e.emitResultGroupProjectionEvent(Event{
			Kind:                       EventToolCallCompleted,
			StepID:                     exactStepIDPointer(stepID),
			ToolResult:                 &result,
			CommittedTranscriptChanged: true,
			CommittedProvenance:        &projection.completionProvenance,
		}); err != nil {
			return err
		}
		if projection.unit.completion.feedback != nil {
			entry := localEntryChatEntryForStep(*projection.unit.completion.feedback, textutil.OptionalExactString(stepID))
			if err := e.emitResultGroupProjectionEvent(Event{
				Kind:                       EventLocalEntryAdded,
				StepID:                     exactStepIDPointer(stepID),
				LocalEntry:                 entry,
				CommittedTranscriptChanged: true,
				CommittedProvenance:        projection.feedbackProvenance,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
