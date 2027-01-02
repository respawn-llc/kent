package runtime

import (
	"fmt"
	"strings"
	"sync"

	"core/server/llm"
	"core/server/sessionstore"
)

type workflowPostCompletionActivity uint8

const (
	workflowPostCompletionNoActivity workflowPostCompletionActivity = iota
	workflowPostCompletionDurableActivity
)

func workflowPostCompletionMessageActivity(message llm.Message) workflowPostCompletionActivity {
	if message.MessageType == nil {
		return workflowPostCompletionDurableActivity
	}
	if *message.MessageType == llm.MessageTypeCompactionSoonReminder {
		return workflowPostCompletionNoActivity
	}
	if *message.MessageType == llm.MessageTypeBackgroundNotice {
		return workflowPostCompletionNoActivity
	}
	if _, ok := classifyMetaContextMessage(message); ok {
		return workflowPostCompletionNoActivity
	}
	return workflowPostCompletionDurableActivity
}

type compactionRuntimeState struct {
	mu                             sync.Mutex
	count                          int
	soonReminderIssued             bool
	manualEligible                 bool
	handoff                        *handoffRequest
	workflowPostCompletionBoundary bool
	active                         *TranscriptCompactionState
}

func (s *compactionRuntimeState) ManualCompactionEligible() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.manualEligible
}

func (s *compactionRuntimeState) SetManualCompactionEligible(eligible bool) {
	s.mu.Lock()
	s.manualEligible = eligible
	s.mu.Unlock()
}

func (s *compactionRuntimeState) SetActive(stepID string, mode compactionMode, count int) {
	s.mu.Lock()
	s.active = &TranscriptCompactionState{StepID: stepID, Mode: string(mode), Count: count}
	s.mu.Unlock()
}

func (s *compactionRuntimeState) ClearActive(stepID string) {
	s.mu.Lock()
	if s.active != nil && s.active.StepID == stepID {
		s.active = nil
	}
	s.mu.Unlock()
}

func (s *compactionRuntimeState) ActiveSnapshot() *TranscriptCompactionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		return nil
	}
	active := *s.active
	return &active
}

func (s *compactionRuntimeState) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count
}

func (s *compactionRuntimeState) IncrementCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count++
	return s.count
}

func (s *compactionRuntimeState) SetCount(count int) {
	if count < 0 {
		count = 0
	}
	s.mu.Lock()
	s.count = count
	s.mu.Unlock()
}

func (s *compactionRuntimeState) SoonReminderIssued() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.soonReminderIssued
}

func (s *compactionRuntimeState) SetSoonReminderIssued(issued bool) {
	s.mu.Lock()
	s.soonReminderIssued = issued
	s.mu.Unlock()
}

func (s *compactionRuntimeState) SetHistoryReplacementMode(mode session.CompactionMode) error {
	normalized := session.CompactionMode(strings.TrimSpace(string(mode)))
	switch normalized {
	case session.CompactionModeAuto,
		session.CompactionModeHandoff,
		session.CompactionModeManual,
		session.CompactionModeWorkflowPostCompletion:
	default:
		return fmt.Errorf("invalid history replacement mode %q", normalized)
	}
	s.mu.Lock()
	s.workflowPostCompletionBoundary = normalized == session.CompactionModeWorkflowPostCompletion
	s.mu.Unlock()
	return nil
}

func (s *compactionRuntimeState) WorkflowPostCompletionBoundary() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workflowPostCompletionBoundary
}

func (s *compactionRuntimeState) ApplyWorkflowPostCompletionActivity(activity workflowPostCompletionActivity) bool {
	if activity != workflowPostCompletionDurableActivity {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.workflowPostCompletionBoundary {
		return false
	}
	s.workflowPostCompletionBoundary = false
	return true
}
