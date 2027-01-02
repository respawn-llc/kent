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
)

type resultGroupSlot struct {
	callID runtimeids.ToolCallID
	custom bool
	result *tools.Result
}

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
	byID   map[runtimeids.ToolCallID]*resultGroupSlot
	cursor int
	closed bool
	fatal  atomic.Pointer[resultGroupFatal]
}

func newResultGroupCollector(roster []llm.ToolCall) (*resultGroupCollector, error) {
	if len(roster) == 0 {
		return nil, errors.New("result group roster is required")
	}
	slots := make([]resultGroupSlot, len(roster))
	byID := make(map[runtimeids.ToolCallID]*resultGroupSlot, len(roster))
	for ordinal, call := range roster {
		if err := call.ID.Validate(); err != nil {
			return nil, fmt.Errorf("result group call %d ID: %w", ordinal, err)
		}
		if _, exists := byID[call.ID]; exists {
			return nil, fmt.Errorf("result group call ID %q is duplicated", call.ID)
		}
		slots[ordinal] = resultGroupSlot{callID: call.ID, custom: call.Custom}
		byID[call.ID] = &slots[ordinal]
	}
	return &resultGroupCollector{
		slots: slots,
		byID:  byID,
	}, nil
}

func (c *resultGroupCollector) report(unit tools.Result) error {
	callID := unit.CallID
	if c == nil {
		return errors.New("result group collector is required")
	}
	if c.closed {
		return errors.New("result group collector is closed")
	}
	if c.fatal.Load() != nil {
		return nil
	}
	slot, err := c.slot(callID)
	if err != nil {
		return err
	}
	if slot.result != nil {
		return fmt.Errorf("result group call %q was already reported", callID)
	}
	copyUnit := cloneToolResult(unit)
	slot.result = &copyUnit
	return nil
}

func (c *resultGroupCollector) readyPrefix() []resultGroupSlot {
	if c == nil || c.closed || c.fatal.Load() != nil {
		return nil
	}
	end := c.cursor
	for end < len(c.slots) && c.slots[end].result != nil {
		end++
	}
	return c.slots[c.cursor:end]
}

func (c *resultGroupCollector) slot(callID runtimeids.ToolCallID) (*resultGroupSlot, error) {
	if c == nil {
		return nil, errors.New("result group collector is required")
	}
	if slot := c.byID[callID]; slot != nil {
		return slot, nil
	}
	return nil, fmt.Errorf("result group call %q is not in the roster", callID)
}

func (c *resultGroupCollector) result(callID runtimeids.ToolCallID) (*tools.Result, error) {
	slot, err := c.slot(callID)
	if err != nil {
		return nil, err
	}
	return slot.result, nil
}

func (c *resultGroupCollector) requireCompleteForClose() error {
	if c.closed {
		return errors.New("result group collector is already closed")
	}
	for index := c.cursor; index < len(c.slots); index++ {
		if c.slots[index].result == nil {
			return fmt.Errorf(
				"result group close found empty slot ordinal=%d call_id=%q cursor=%d slots=%d",
				index,
				c.slots[index].callID,
				c.cursor,
				len(c.slots),
			)
		}
	}
	return nil
}

func (c *resultGroupCollector) abort(fatal resultGroupFatal) *resultGroupFatal {
	if fatal.Cause == nil {
		panic("result group fatal cause is required")
	}
	c.fatal.CompareAndSwap(nil, &fatal)
	return c.fatalSnapshot()
}

func (c *resultGroupCollector) abortOperational(cause error) error {
	if fatal := c.fatalSnapshot(); fatal != nil {
		return fatal
	}
	if c.closed {
		return errors.New("result group collector is closed")
	}
	return c.abort(resultGroupFatal{Cause: cause})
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
	if fatal := collector.fatalSnapshot(); fatal != nil {
		return fatal
	}
	return &resultGroupFatal{Cause: errors.Join(cause, steerErr)}
}

func (c *resultGroupCollector) close() error {
	if c == nil {
		return errors.New("result group collector is required")
	}
	if c.closed {
		return errors.New("result group collector is already closed")
	}
	if c.fatal.Load() == nil && c.cursor != len(c.slots) {
		return fmt.Errorf("result group close cursor=%d slots=%d", c.cursor, len(c.slots))
	}
	c.closed = true
	return nil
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
	plan, err := e.prepareResultGroupProjection(stepID, ready)
	if err != nil {
		return collector.abort(resultGroupFatal{Cause: errors.Join(err, plan.discardWebPs(e.store))})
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
		return collector.abort(fatal)
	}
	collector.cursor += len(ready)
	if projectionErr := e.applyResultGroupProjection(stepID, plan, records); projectionErr != nil {
		return collector.abort(resultGroupFatal{Committed: true, Cause: projectionErr})
	}
	if appendErr != nil {
		return collector.abort(resultGroupFatal{Committed: true, Cause: appendErr})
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
	if err := e.flushResultGroup(stepID, collector); err != nil {
		return errors.Join(err, collector.close())
	}
	return collector.close()
}

func (e *Engine) prepareResultGroupProjection(
	stepID string,
	ready []resultGroupSlot,
) (resultGroupProjectionPlan, error) {
	plan := resultGroupProjectionPlan{
		payloads: make([]session.EventRecordPayload, 0, len(ready)*2),
		units:    make([]resultGroupPreparedUnit, 0, len(ready)),
	}
	for _, slot := range ready {
		result := cloneToolResult(*slot.result)
		var webp *externalWebPCompletion
		if prepared := result.WebP; prepared != nil && e.store.UsesExternalWebP() {
			artifact, err := e.store.StageWebP(prepared.Bytes, prepared.OriginalPath, prepared.OriginalDigest, prepared.Raw, prepared.Detail)
			if err != nil {
				return plan, err
			}
			plan.webps = append(plan.webps, artifact)
			kind := session.ToolOutputKindFunction
			if slot.custom {
				kind = session.ToolOutputKindCustom
			}
			webp = &externalWebPCompletion{file: artifact, kind: kind}
		}
		completion, err := e.prepareFinalizedToolCompletion(e.finalizeLiveToolCompletion(result), webp)
		if err != nil {
			return plan, fmt.Errorf("prepare result group completion %q: %w", slot.callID, err)
		}
		prepared := resultGroupPreparedUnit{completion: completion, completionStart: len(plan.payloads)}
		plan.payloads = append(plan.payloads, completion.records...)
		result = completion.storedCompletion.Result
		output := llm.Message{
			Role:        llm.RoleTool,
			ToolCallID:  textutil.Value(result.CallID),
			Name:        textutil.Value(string(result.Name)),
			MessageType: llm.ToolOutputMessageType(slot.custom),
		}
		if webp == nil {
			output.Content = textutil.Value(string(result.Output))
		}
		preparedOutput, err := e.prepareMessageProjection(textutil.OptionalExactString(stepID), output)
		if err != nil {
			return plan, fmt.Errorf("prepare result group output %q: %w", slot.callID, err)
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
	events := make([]Event, 0, len(records)-len(plan.units))
	for _, unit := range plan.units {
		callID := unit.completion.storedCompletion.CallID
		if _, live := e.transcriptState.liveTools.Lookup(callID); !live {
			return fmt.Errorf("project committed result group: live tool call %q is unavailable", callID)
		}
	}
	for _, unit := range plan.units {
		applied, err := e.applyPreparedFinalizedToolCompletion(unit.completion, records[unit.completionStart:unit.outputRecordIndex])
		if err != nil {
			return err
		}
		callID := unit.completion.storedCompletion.CallID
		if err := e.transcriptState.AppendMessage(
			textutil.OptionalExactString(stepID),
			unit.output.message, records[unit.outputRecordIndex].CommittedAtUnixMs(),
		); err != nil {
			return fmt.Errorf(
				"append result group output projection %q: %w",
				callID,
				err,
			)
		}
		events = append(events, applied...)
	}
	for _, event := range events {
		if err := e.publishToolCompletionEvent(event); err != nil {
			return err
		}
	}
	return nil
}
