package runtime

import (
	"fmt"
	"strings"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/server/sessionstore"
	"core/shared/textutil"
)

type resolvedReasoningEntry struct {
	entry      llm.ReasoningEntry
	identity   *TranscriptReasoningTraceIdentity
	durationMs *int64
}

func (s *transcriptRuntimeState) resolveReasoningEntries(stepID string, entries []llm.ReasoningEntry, requireAllTraces bool) ([]resolvedReasoningEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var byCoordinate map[transcriptReasoningCoordinate]int
	if s.reasoning != nil {
		byCoordinate = s.reasoning.bySource
	}
	seenCoordinates := make(map[transcriptReasoningCoordinate]struct{}, len(entries))
	seenAliases := make(map[string]transcriptReasoningCoordinate, len(entries))
	var lastMatchedOrdinal *int
	var resolved []resolvedReasoningEntry
	matched := 0
	for _, entry := range entries {
		if strings.TrimSpace(entry.Text) == "" {
			continue
		}
		coordinate, correlated, coordinateErr := reasoningCoordinateFromEntry(entry)
		if coordinateErr != nil {
			return nil, coordinateErr
		}
		if entry.ItemIdentity != nil {
			if err := entry.ItemIdentity.Validate(); err != nil {
				return nil, err
			}
		}
		if correlated {
			if _, duplicate := seenCoordinates[coordinate]; duplicate {
				return nil, fmt.Errorf("completed reasoning response repeats source coordinate output=%d part=%d", coordinate.output, coordinate.part)
			}
			seenCoordinates[coordinate] = struct{}{}
			ordinal, ok := byCoordinate[coordinate]
			if ok {
				if s.reasoning.stepID != stepID {
					return nil, fmt.Errorf("reasoning trace owner step is not active")
				}
				if lastMatchedOrdinal != nil && ordinal < *lastMatchedOrdinal {
					return nil, fmt.Errorf("completed reasoning response reorders provisional source coordinates")
				}
				lastMatchedOrdinal = textutil.Value(ordinal)
			}
			if entry.ItemIdentity != nil {
				alias, err := llm.ReasoningItemIdentityAlias(*entry.ItemIdentity)
				if err != nil {
					return nil, err
				}
				if existing, ok := seenAliases[alias]; ok && existing != coordinate {
					return nil, fmt.Errorf("completed reasoning response aliases one provider item to multiple source coordinates")
				}
				seenAliases[alias] = coordinate
			}
			if !ok {
				resolved = append(resolved, resolvedReasoningEntry{entry: entry})
				continue
			}
			if err := s.observeReasoningItemIdentityLocked(coordinate, entry.ItemIdentity); err != nil {
				return nil, err
			}
			trace := s.reasoning.traces[ordinal]
			if trace.startedAt.IsZero() {
				return nil, fmt.Errorf("reasoning trace start time is missing")
			}
			elapsed := s.now().Sub(trace.startedAt)
			if elapsed < 0 {
				return nil, fmt.Errorf("reasoning trace clock moved backwards")
			}
			resolved = append(resolved, resolvedReasoningEntry{
				entry: entry, identity: cloneTranscriptReasoningTraceIdentity(&trace.Identity),
				durationMs: textutil.Value(elapsed.Milliseconds()),
			})
			matched++
			continue
		}
		resolved = append(resolved, resolvedReasoningEntry{entry: entry})
	}
	if requireAllTraces && matched != len(byCoordinate) {
		return nil, fmt.Errorf("accepted response left provisional reasoning traces unresolved")
	}
	return resolved, nil
}

func (s *defaultStepExecutor) reconcileReasoning(stepID string, entries []llm.ReasoningEntry) error {
	resolved, err := s.engine.transcriptRuntimeState().resolveReasoningEntries(stepID, entries, true)
	if err != nil {
		return err
	}
	for _, entry := range resolved {
		receipt, err := s.engine.steerWithCommitReceipt(stepID, steering.ReasoningTrace[*outputReducer](entry.entry.Text, entry.durationMs, entry.identity))
		if receipt.Committed && entry.identity != nil {
			if consumeErr := s.engine.transcriptRuntimeState().ConsumeReasoningTrace(stepID, entry.entry.SourceCoordinate); consumeErr != nil {
				return consumeErr
			}
		}
		if err != nil {
			return err
		}
		if !receipt.Committed {
			return fmt.Errorf("reasoning trace persistence returned without a durable commit")
		}
	}
	return nil
}

func (s *defaultStepExecutor) prepareNativeReasoning(stepID string, native *llm.NativeResponse) (*llm.NativeResponse, error) {
	var entries []llm.ReasoningEntry
	for _, item := range llm.ItemsFromMessages([]llm.Message{{NativeResponse: native}}) {
		entries = append(entries, item.ReasoningSummary...)
	}
	// Stream-only summaries finish through the provisional display lifecycle.
	// Only terminal-backed coordinates can carry durable presentation facts.
	resolved, err := s.engine.transcriptRuntimeState().resolveReasoningEntries(stepID, entries, false)
	if err != nil {
		return nil, err
	}
	var presentation []session.NativeReasoningPresentation
	for _, entry := range resolved {
		if entry.entry.SourceCoordinate == nil || entry.entry.SourceCoordinate.OutputIndex == nil || entry.entry.SourceCoordinate.PartIndex == nil {
			return nil, fmt.Errorf("native reasoning has no source coordinate")
		}
		fact := session.NativeReasoningPresentation{
			OutputIndex: *entry.entry.SourceCoordinate.OutputIndex,
			PartIndex:   *entry.entry.SourceCoordinate.PartIndex,
			DurationMs:  entry.durationMs,
		}
		if entry.identity != nil {
			fact.KentTraceID = entry.identity.Kent
		}
		presentation = append(presentation, fact)
	}
	prepared, err := native.WithReasoningPresentation(presentation)
	if err != nil {
		return nil, err
	}
	if _, err := llm.MessageFromNativeResponse(*prepared.Record()); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (s *defaultStepExecutor) resolveReasoningDisposition(
	stepID string,
	next completedResponseNext,
	entries []llm.ReasoningEntry,
) error {
	switch next {
	case completedResponseNextExternalWorkflowTerminal,
		completedResponseNextWorkflowPreflightRejected:
		return s.resetProvisionalReasoning(stepID)
	case completedResponseNextAccepted,
		completedResponseNextFinalAnswerToolsTerminal:
		return s.reconcileReasoning(stepID, entries)
	default:
		return fmt.Errorf("completed response produced invalid reasoning disposition")
	}
}

func (s *defaultStepExecutor) resetProvisionalReasoning(stepID string) error {
	_, traces := s.engine.transcriptRuntimeState().ReasoningSnapshot()
	if len(traces) == 0 {
		return nil
	}
	return s.engine.steer(stepID, steering.ResetReasoningState[*outputReducer]())
}

func reasoningCoordinateFromEntry(entry llm.ReasoningEntry) (transcriptReasoningCoordinate, bool, error) {
	if entry.SourceCoordinate == nil {
		return transcriptReasoningCoordinate{}, false, nil
	}
	if err := entry.SourceCoordinate.Validate(); err != nil {
		return transcriptReasoningCoordinate{}, false, fmt.Errorf("completed reasoning entry has invalid source coordinate: %w", err)
	}
	return transcriptReasoningCoordinate{
		output: *entry.SourceCoordinate.OutputIndex,
		part:   *entry.SourceCoordinate.PartIndex,
	}, true, nil
}
