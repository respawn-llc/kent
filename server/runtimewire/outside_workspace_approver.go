package runtimewire

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"core/server/tools"
)

type OutsideWorkspaceApprover struct {
	broker         *tools.AskQuestionBroker
	mu             sync.Mutex
	sessionAllowed bool
}

func NewOutsideWorkspaceApprover(broker *tools.AskQuestionBroker) *OutsideWorkspaceApprover {
	return &OutsideWorkspaceApprover{broker: broker}
}

func (a *OutsideWorkspaceApprover) SessionAllowed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessionAllowed
}

func (a *OutsideWorkspaceApprover) Approve(ctx context.Context, targets []tools.FileAccessTarget) (tools.FileAccessApproval, error) {
	if a.SessionAllowed() {
		return tools.FileAccessApproval{Kind: tools.FileAccessApprovalSessionCached}, nil
	}
	if len(targets) == 0 {
		return tools.FileAccessApproval{}, errors.New("outside-workspace Approval requires at least one target")
	}
	identity, err := tools.ExecutionIdentityFromContext(ctx)
	if err != nil {
		return tools.FileAccessApproval{}, fmt.Errorf("outside-workspace Approval owner: %w", err)
	}
	var consumerOnce sync.Once
	var consumerErr error
	var approval tools.FileAccessApproval
	request := tools.AskQuestionRequest{
		Approval:      true,
		AccessTargets: targets,
		StepID:        identity.StepID,
		ToolCallID:    identity.ToolCallID,
		ApprovalOptions: []tools.AskQuestionApprovalOption{
			{Decision: tools.AskQuestionApprovalDecisionAllowOnce},
			{Decision: tools.AskQuestionApprovalDecisionAllowSession},
			{Decision: tools.AskQuestionApprovalDecisionDeny},
		},
		ApprovalConsumer: func(answer tools.AskQuestionApproval) error {
			consumerOnce.Do(func() {
				approval, consumerErr = outsideWorkspaceApproval(answer)
				if consumerErr == nil && approval.Kind == tools.FileAccessApprovalAllowSession {
					a.mu.Lock()
					a.sessionAllowed = true
					a.mu.Unlock()
				}
			})
			return consumerErr
		},
	}
	_, err = a.broker.Ask(ctx, request)
	if err != nil {
		return tools.FileAccessApproval{Kind: tools.FileAccessApprovalDeny}, err
	}

	return approval, nil
}

func outsideWorkspaceApproval(answer tools.AskQuestionApproval) (tools.FileAccessApproval, error) {
	approval := tools.FileAccessApproval{Commentary: answer.Commentary}
	switch answer.Decision {
	case tools.AskQuestionApprovalDecisionAllowOnce:
		approval.Kind = tools.FileAccessApprovalAllowOnce
	case tools.AskQuestionApprovalDecisionAllowSession:
		approval.Kind = tools.FileAccessApprovalAllowSession
	case tools.AskQuestionApprovalDecisionDeny:
		approval.Kind = tools.FileAccessApprovalDeny
	default:
		return tools.FileAccessApproval{}, fmt.Errorf("unsupported approval decision %q", answer.Decision)
	}
	return approval, nil
}
