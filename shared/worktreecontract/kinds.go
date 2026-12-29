package worktreecontract

type DirtyStateKind string
type SetupFailureKind string

const (
	DirtyStateClean                     DirtyStateKind   = "clean"
	DirtyStateDirty                     DirtyStateKind   = "dirty"
	DirtyStateUnknown                   DirtyStateKind   = "unknown"
	SetupFailureProcessExit             SetupFailureKind = "process_exit"
	SetupFailureTimeout                 SetupFailureKind = "timeout"
	SetupFailureTargetPreparation       SetupFailureKind = "target_preparation"
	SetupFailureInterruptionPersistence SetupFailureKind = "interruption_persistence"
	SetupFailureCanceled                SetupFailureKind = "canceled"
	SetupFailureControllerShutdown      SetupFailureKind = "controller_shutdown"
	SetupFailureOperational             SetupFailureKind = "operational"
)

func IsRetryReadySetupFailure(kind SetupFailureKind) bool {
	return kind == SetupFailureProcessExit || kind == SetupFailureTimeout || kind == SetupFailureTargetPreparation || kind == SetupFailureOperational
}
func IsNonRetryableSetupFailure(kind SetupFailureKind) bool {
	return kind == SetupFailureInterruptionPersistence || kind == SetupFailureCanceled || kind == SetupFailureControllerShutdown
}
func HasFixedRetryReadiness(kind SetupFailureKind) bool { return kind != SetupFailureOperational }
