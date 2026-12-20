package sessionruntime

import (
	"context"
	"errors"
	"sync"

	"core/server/tools"
)

// The claim transfers the action to the execution. The first terminal result
// wins under mu, then finalized publishes it together with any feed error.
type approvalPromptLifecycle struct {
	mu             sync.Mutex
	claim          *preparedPromptAnswer
	result         *executionPromptResult
	finalized      chan struct{}
	publicationErr error
}

func newApprovalPromptLifecycle() *approvalPromptLifecycle {
	return &approvalPromptLifecycle{finalized: make(chan struct{})}
}

func (s *executionPromptStore) resolveApproval(ctx context.Context, answer preparedPromptAnswer, afterClaim func() error) (bool, error) {
	entry := answer.entry
	a := entry.approval
	a.mu.Lock()
	if a.claim != nil || a.result != nil {
		a.mu.Unlock()
		<-a.finalized
		return false, nil
	}
	if err := context.Cause(ctx); err != nil {
		a.mu.Unlock()
		return false, err
	}
	a.claim = &answer
	a.mu.Unlock()

	<-entry.publicationDone
	a.mu.Lock()
	if a.result != nil {
		a.mu.Unlock()
	} else if entry.pendingErr != nil {
		s.finishApprovalLocked(entry, failedExecutionPromptResult(entry.pendingErr))
	} else {
		var err error
		if afterClaim != nil {
			err = afterClaim()
		}
		if err != nil {
			s.finishApprovalLocked(entry, failedExecutionPromptResult(err))
		} else {
			a.mu.Unlock()
			select {
			case entry.response <- answer.delivery:
			case <-a.finalized:
			}
		}
	}
	<-a.finalized
	if a.result.kind == executionPromptFailed {
		return false, errors.Join(a.result.err, a.publicationErr)
	}
	return true, a.publicationErr
}

func (s *executionPromptStore) acceptApproval(entry *executionPromptEntry, delivery executionPromptResult) executionPromptResult {
	a := entry.approval
	a.mu.Lock()
	if a.result != nil {
		a.mu.Unlock()
	} else {
		if delivery.kind == executionPromptResolved {
			if err := entry.snapshot.Request.AcceptApproval(delivery.resolution); err != nil {
				delivery = failedExecutionPromptResult(err)
			}
		}
		s.finishApprovalLocked(entry, delivery)
	}
	<-a.finalized
	result := *a.result
	if result.err == nil {
		result.err = a.publicationErr
	}
	return result
}

func (s *executionPromptStore) closeApproval(entry *executionPromptEntry, err error, waitForClaim bool) error {
	a := entry.approval
	a.mu.Lock()
	if a.result == nil && (!waitForClaim || a.claim == nil) {
		s.finishApprovalLocked(entry, failedExecutionPromptResult(err))
	} else {
		a.mu.Unlock()
	}
	<-a.finalized
	return a.publicationErr
}

func (s *executionPromptStore) finishApprovalLocked(entry *executionPromptEntry, result executionPromptResult) {
	a := entry.approval
	a.result = &result
	a.mu.Unlock()
	<-entry.publicationDone
	if entry.pendingErr == nil {
		s.mu.Lock()
		if s.removePromptEntryLocked(string(entry.snapshot.Request.ToolCallID), entry) {
			if a.claim != nil {
				s.resolvePromptFollowUpLocked(a.claim.stepID, entry.snapshot.Request.ToolCallID, a.claim.questionBatch)
			}
			a.publicationErr = s.publishResolved(entry.snapshot)
		} else {
			a.publicationErr = errors.New("Approval terminal finalizer lost its pending prompt")
		}
		s.mu.Unlock()
	}
	close(a.finalized)
}

func (s *executionPromptStore) awaitApproval(ctx context.Context, entry *executionPromptEntry) (tools.AskQuestionResolution, error) {
	select {
	case delivery := <-entry.response:
		result := s.acceptApproval(entry, delivery)
		return result.resolution, result.err
	case <-ctx.Done():
		_ = s.closeApproval(entry, context.Cause(ctx), false)
	case <-entry.approval.finalized:
	}
	result := entry.approval.result
	return result.resolution, result.err
}
