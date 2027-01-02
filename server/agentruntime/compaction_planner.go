package runtime

import (
	"core/server/llm"
	compaction "core/shared/config"
	contextpb "core/shared/protoapi/gen/kent/api/chat_context"
)

// compactionReminderTokensPerToolCall estimates post-reminder runway separately
// from the whole-context heuristic in config.EstimatedTokensPerToolCall.
//
// Under the 1,400-token estimate, the lower quartile of actual / promised calls
// was 0.587: 1,400 / 0.587 is about 2,385, rounded to 2,400. This is a conservative
// planning estimate, not a mean prediction. Historical remaining-token budgets
// were unavailable; rounded promises served as a proxy for those budgets.
//
// Provider-overflow repairs have no distinct persisted trigger marker. Excluding
// 12 intervals with nonspecific error feedback gave a lower quartile of 0.593;
// neither cohort is known to be overflow-free. Variable tool/result sizes mean
// the estimate cannot guarantee a number of calls.
const compactionReminderTokensPerToolCall = 2_400

func (e *Engine) compactionDisabled() bool {
	return e.contextPolicy.CompactionMode == contextpb.CompactionMode_COMPACTION_MODE_DISABLED
}

func (e *Engine) eagerCompactionEligible() bool {
	window := int(e.contextPolicy.ContextWindowTokens)
	if window <= 0 || e.compactionDisabled() || !e.AutoCompactionEnabled() {
		return false
	}
	trigger := compaction.SpeculativeCompactionTriggerTokens(window, e.cfg.PreSubmitCompactionLeadTokens)
	return e.estimatedCurrentTokenUsage() >= trigger
}

// Forced compaction and its reminder use the same consumed context and
// output reservation. Speculative compaction uses consumed context alone.
type compactionBudget struct {
	limit int
	used  int
}

func (e *Engine) compactionBudget(preview ...llm.ResponseItem) *compactionBudget {
	limit := int(e.contextPolicy.AutomaticThresholdTokens)
	if limit <= 0 || e.compactionDisabled() || !e.AutoCompactionEnabled() {
		return nil
	}
	reserved := max(0, e.cfg.MaxTokens)
	if locked := e.store.LockedContract(); locked != nil && locked.MaxOutputToken > 0 {
		reserved = locked.MaxOutputToken
	}
	return &compactionBudget{limit: limit, used: e.estimatedCurrentTokenUsage(preview...) + reserved}
}

func (b *compactionBudget) forced() bool {
	return b != nil && b.used >= b.limit
}

func (b *compactionBudget) reminderRunway() (int, bool) {
	if b == nil || b.forced() || b.used < max(1, b.limit*compactionSoonReminderPercent/100) {
		return 0, false
	}
	// A partial call budget does not justify promising another call.
	return (b.limit - b.used) / compactionReminderTokensPerToolCall, true
}
