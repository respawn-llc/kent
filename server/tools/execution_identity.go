package tools

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"core/shared/runtimeids"
)

type ExecutionIdentity struct {
	StepID         string
	ToolCallID     runtimeids.ToolCallID
	SessionShortID *runtimeids.SessionShortID
}

func (identity ExecutionIdentity) Validate() error {
	if err := runtimeids.ValidateUUIDv4(identity.StepID, "step_id"); err != nil {
		return fmt.Errorf("tool execution identity: %w", err)
	}
	if err := identity.ToolCallID.Validate(); err != nil {
		return fmt.Errorf("tool execution identity: %w", err)
	}
	return nil
}

type executionContextKey struct{}

type Execution struct {
	identity   ExecutionIdentity
	mu         sync.Mutex
	consumed   bool
	resolution *AskQuestionApprovalDecision
}

func BeginExecution(ctx context.Context, identity ExecutionIdentity) (context.Context, *Execution) {
	if ctx == nil {
		ctx = context.Background()
	}
	execution := &Execution{identity: identity}
	return context.WithValue(ctx, executionContextKey{}, execution), execution
}

func executionFromContext(ctx context.Context) (*Execution, error) {
	if ctx != nil {
		if execution, ok := ctx.Value(executionContextKey{}).(*Execution); ok {
			return execution, execution.identity.Validate()
		}
	}
	return nil, errors.New("tool execution identity is required")
}

func ExecutionIdentityFromContext(ctx context.Context) (ExecutionIdentity, error) {
	execution, err := executionFromContext(ctx)
	if err != nil {
		return ExecutionIdentity{}, err
	}
	return execution.identity, nil
}

func (e *Execution) CountsAsToolActivity() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.consumed || e.resolution != nil && *e.resolution != AskQuestionApprovalDecisionDeny
}

func (e *Execution) resolve(decision AskQuestionApprovalDecision) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resolution = &decision
}

func (e *Execution) consumeApprovalPresentation() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.consumed {
		return errors.New("tool call already presented its internal Approval")
	}
	e.consumed = true
	return nil
}
