package workflow

import (
	"errors"
	"strings"

	"core/shared/runtimeids"
	"core/shared/workflowcontract"
	"core/shared/worktreecontract"
)

type ExecutionTargetPolicy struct {
	Mode      workflowcontract.ExecutionTargetMode
	CustomRef *string
}

type ExecutionTargetSelection struct {
	Mode      workflowcontract.ExecutionTargetMode `json:"mode"`
	CustomRef *string                              `json:"custom_ref,omitempty"`
}

type ExecutionTargetRestoreRequest struct {
	TaskID                 runtimeids.TaskID
	InitialBranchAssertion *string
	SetupOperationID       *worktreecontract.SetupOperationID
}

type ConfiguredExecutionTargetUnavailable struct {
	Mode         workflowcontract.ExecutionTargetMode             `json:"mode"`
	RequestedRef *string                                          `json:"requested_ref,omitempty"`
	Cause        workflowcontract.ExecutionTargetUnavailableCause `json:"cause"`
}

func (u ConfiguredExecutionTargetUnavailable) Validate() error {
	selection := ExecutionTargetSelection{Mode: u.Mode, CustomRef: u.RequestedRef}
	if err := selection.Validate(); err != nil {
		return err
	}
	switch u.Cause {
	case workflowcontract.ExecutionTargetUnavailableCauseInvalidRevision,
		workflowcontract.ExecutionTargetUnavailableCauseNonCommit,
		workflowcontract.ExecutionTargetUnavailableCauseDefaultBranchMissing,
		workflowcontract.ExecutionTargetUnavailableCauseDefaultBranchAmbiguous,
		workflowcontract.ExecutionTargetUnavailableCauseGitFailure:
		return nil
	default:
		return errors.New("configured execution target unavailable cause is invalid")
	}
}

func DefaultExecutionTargetPolicy() ExecutionTargetPolicy {
	return ExecutionTargetPolicy{Mode: workflowcontract.ExecutionTargetModeAskOnFirstExecution}
}

func (p ExecutionTargetPolicy) Canonical() ExecutionTargetPolicy {
	if p.Mode == "" {
		return DefaultExecutionTargetPolicy()
	}
	return p
}

func (s ExecutionTargetSelection) Validate() error {
	if !s.Mode.Concrete() {
		return errors.New("execution target selection mode must be concrete")
	}
	if s.Mode != workflowcontract.ExecutionTargetModeCustomRef {
		if s.CustomRef != nil {
			return errors.New("execution target custom ref is only valid for custom_ref selection")
		}
		return nil
	}
	if s.CustomRef == nil || strings.TrimSpace(*s.CustomRef) == "" {
		return errors.New("execution target custom ref is required")
	}
	return nil
}

func (s ExecutionTargetSelection) Equal(other ExecutionTargetSelection) bool {
	if s.Mode != other.Mode {
		return false
	}
	if s.CustomRef == nil || other.CustomRef == nil {
		return s.CustomRef == nil && other.CustomRef == nil
	}
	return *s.CustomRef == *other.CustomRef
}
