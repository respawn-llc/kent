package runtime

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"core/server/workflowruntime"
)

type CurrentNodeExecutionBinding struct {
	state *currentNodeExecutionState
	once  sync.Once
	err   error
}

func (e *Engine) BindCurrentNodeExecution(
	config *workflowruntime.CurrentNodeExecutionConfig,
) (*CurrentNodeExecutionBinding, error) {
	if e == nil {
		return nil, errors.New("runtime engine is required")
	}
	if err := validateCurrentNodeExecutionConfig(config); err != nil {
		return nil, err
	}
	state := e.currentNodeExecution
	if state == nil {
		return nil, errors.New("current node execution state is unavailable")
	}
	cloned := cloneCurrentNodeExecutionConfig(config)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.owner != nil {
		return nil, fmt.Errorf("current node execution scope %s cannot publish while scope %s owns the state", cloned.ScopeID, state.config.ScopeID)
	}
	if state.config != nil && state.config.ScopeID == cloned.ScopeID &&
		!state.config.Instructions.CurrentNode.Equal(cloned.Instructions.CurrentNode) {
		return nil, fmt.Errorf("current node execution scope %s cannot change Current Node", cloned.ScopeID)
	}
	state.currentNodeExecutionSnapshot = nodeExecutionSnapshot(cloned)
	state.owner = &CurrentNodeExecutionBinding{state: state}
	return state.owner, nil
}

type currentNodeExecutionSnapshot struct {
	config     *workflowruntime.CurrentNodeExecutionConfig
	delivery   *workflowPromptDeliveryState
	completion *workflowruntime.CompletionResult
}

type currentNodeExecutionState struct {
	mu sync.RWMutex
	currentNodeExecutionSnapshot
	owner *CurrentNodeExecutionBinding
}

func newCurrentNodeExecutionState() *currentNodeExecutionState {
	return &currentNodeExecutionState{
		currentNodeExecutionSnapshot: nodeExecutionSnapshot(nil),
	}
}

func nodeExecutionSnapshot(config *workflowruntime.CurrentNodeExecutionConfig) currentNodeExecutionSnapshot {
	return currentNodeExecutionSnapshot{config: config, delivery: newWorkflowPromptDeliveryState(config)}
}

func (b *CurrentNodeExecutionBinding) Close() error {
	if b == nil || b.state == nil {
		return nil
	}
	b.once.Do(func() {
		state := b.state
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.owner != b {
			b.err = errors.New("current node execution binding does not own the active scope")
			return
		}
		state.owner = nil
		if state.completion != nil {
			state.currentNodeExecutionSnapshot = nodeExecutionSnapshot(nil)
		}
	})
	return b.err
}

func (e *Engine) currentNodeExecutionSnapshot() currentNodeExecutionSnapshot {
	if e == nil || e.currentNodeExecution == nil {
		return currentNodeExecutionSnapshot{}
	}
	e.currentNodeExecution.mu.RLock()
	defer e.currentNodeExecution.mu.RUnlock()
	return e.currentNodeExecution.currentNodeExecutionSnapshot
}

func (e *Engine) currentNodeExecutionConfig() (*workflowruntime.CurrentNodeExecutionConfig, bool) {
	snapshot := e.currentNodeExecutionSnapshot()
	return snapshot.config, snapshot.config != nil
}

func validateCurrentNodeExecutionConfig(config *workflowruntime.CurrentNodeExecutionConfig) error {
	if config == nil {
		return errors.New("current node execution config is required")
	}
	if config.ScopeID.IsZero() {
		return errors.New("current node execution scope id is required")
	}
	if err := config.Instructions.CurrentNode.Validate(); err != nil {
		return fmt.Errorf("current node execution reference: %w", err)
	}
	return nil
}

func cloneCurrentNodeExecutionConfig(
	config *workflowruntime.CurrentNodeExecutionConfig,
) *workflowruntime.CurrentNodeExecutionConfig {
	if config == nil {
		return nil
	}
	cloned := *config
	cloned.PromptContract = cloneWorkflowPrompt(config.PromptContract)
	return &cloned
}

func cloneWorkflowPrompt(prompt workflowruntime.PromptContract) workflowruntime.PromptContract {
	prompt.Contract.Transitions = slices.Clone(prompt.Contract.Transitions)
	for i := range prompt.Contract.Transitions {
		transition := &prompt.Contract.Transitions[i]
		transition.Parameters = slices.Clone(transition.Parameters)
	}
	return prompt
}
