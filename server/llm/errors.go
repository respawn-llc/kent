package llm

import (
	"errors"
	"fmt"
	"time"

	"core/shared/llmerrors"
)

var ErrModelStreamStalled = llmerrors.ErrModelStreamStalled

type UnifiedErrorCode = llmerrors.UnifiedErrorCode
type ProviderAPIError = llmerrors.ProviderAPIError
type AuthError = llmerrors.AuthError
type ProviderSelectionError = llmerrors.ProviderSelectionError

type CompactionCheckpointReason string

type RetainedContextCompatibilityError struct {
	ItemType ResponseItemType
}

func (e *RetainedContextCompatibilityError) Error() string {
	return fmt.Sprintf("selected connection cannot use retained %s context; restore a compatible connection before continuing", e.ItemType)
}

const (
	CompactionCheckpointReasonZero                    CompactionCheckpointReason = "zero_checkpoints"
	CompactionCheckpointReasonMultiple                CompactionCheckpointReason = "multiple_checkpoints"
	CompactionCheckpointReasonMissingEncryptedContent CompactionCheckpointReason = "missing_encrypted_content"
)

type CompactionCheckpointContractError struct {
	Reason           CompactionCheckpointReason
	CompactionCount  int
	OutputCount      int
	OutputTypeCounts map[ResponseItemType]int
}

func (e *CompactionCheckpointContractError) Error() string {
	if e == nil {
		return "compaction checkpoint contract error"
	}
	return fmt.Sprintf(
		"Responses compaction V2 checkpoint contract violation (reason=%s compaction_count=%d output_count=%d output_type_counts=%v)",
		e.Reason,
		e.CompactionCount,
		e.OutputCount,
		e.OutputTypeCounts,
	)
}

const (
	UnifiedErrorCodeUnknown               = llmerrors.UnifiedErrorCodeUnknown
	UnifiedErrorCodeAuthentication        = llmerrors.UnifiedErrorCodeAuthentication
	UnifiedErrorCodeUsageExhausted        = llmerrors.UnifiedErrorCodeUsageExhausted
	UnifiedErrorCodeContextLengthOverflow = llmerrors.UnifiedErrorCodeContextLengthOverflow
	UnifiedErrorCodeProviderContract      = llmerrors.UnifiedErrorCodeProviderContract
	UnifiedErrorCodeProviderOverload      = llmerrors.UnifiedErrorCodeProviderOverload
)

func IsAuthenticationError(err error) bool {
	return llmerrors.IsAuthenticationError(err)
}

func IsUsageExhaustionError(err error) bool { return llmerrors.IsUsageExhaustionError(err) }

func IsLongRetryError(err error) bool {
	var providerErr *ProviderAPIError
	return errors.As(err, &providerErr) && providerErr.Code == UnifiedErrorCodeProviderOverload
}

func IsNonRetriableModelError(err error) bool {
	return errors.Is(err, ErrInvalidRequest) || errors.Is(err, ErrUnsupportedToolChoicePolicy) || llmerrors.IsNonRetriableModelError(err)
}

func IsContextLengthOverflowError(err error) bool {
	return llmerrors.IsContextLengthOverflowError(err)
}

const maxProviderRetryAfter = 15 * time.Minute

// RetryDelay respects a provider's bounded Retry-After hint while preserving
// the ordinary retry schedule as the floor.
func RetryDelay(err error, fallback time.Duration) time.Duration {
	var providerErr *ProviderAPIError
	if errors.As(err, &providerErr) && providerErr.RetryAfter != nil {
		delay := *providerErr.RetryAfter
		if delay > maxProviderRetryAfter {
			delay = maxProviderRetryAfter
		}
		if delay > fallback {
			return delay
		}
	}
	return fallback
}

func HasHTTPStatus(err error, statusCode int) bool {
	return llmerrors.HasHTTPStatus(err, statusCode)
}

func UserFacingError(err error) string {
	return llmerrors.UserFacingError(err)
}
