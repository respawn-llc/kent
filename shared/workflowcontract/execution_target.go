package workflowcontract

type ExecutionTargetMode string

const (
	ExecutionTargetModeNone                ExecutionTargetMode = "none"
	ExecutionTargetModeHead                ExecutionTargetMode = "head"
	ExecutionTargetModeDefaultBranch       ExecutionTargetMode = "default_branch"
	ExecutionTargetModeCustomRef           ExecutionTargetMode = "custom_ref"
	ExecutionTargetModeAskOnFirstExecution ExecutionTargetMode = "ask_on_first_execution"
)

func (mode ExecutionTargetMode) ValidPolicyMode() bool {
	return mode == ExecutionTargetModeAskOnFirstExecution || mode.Concrete()
}

func (mode ExecutionTargetMode) Concrete() bool {
	switch mode {
	case ExecutionTargetModeNone, ExecutionTargetModeHead, ExecutionTargetModeDefaultBranch, ExecutionTargetModeCustomRef:
		return true
	default:
		return false
	}
}

type ExecutionTargetUnavailableCause string

const (
	ExecutionTargetUnavailableCauseInvalidRevision        ExecutionTargetUnavailableCause = "invalid_revision"
	ExecutionTargetUnavailableCauseNonCommit              ExecutionTargetUnavailableCause = "non_commit"
	ExecutionTargetUnavailableCauseDefaultBranchMissing   ExecutionTargetUnavailableCause = "default_branch_missing"
	ExecutionTargetUnavailableCauseDefaultBranchAmbiguous ExecutionTargetUnavailableCause = "default_branch_ambiguous"
	ExecutionTargetUnavailableCauseGitFailure             ExecutionTargetUnavailableCause = "git_failure"
)
