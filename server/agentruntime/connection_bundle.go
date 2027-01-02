package runtime

import (
	"context"
	"errors"
	"maps"

	"core/server/agentruntime/internal/steering"
	"core/server/llm"
	"core/shared/config"
	"core/shared/llmerrors"
	"core/shared/textutil"
)

type ConnectionSelectionReason uint8

const (
	ConnectionBeforeDispatch ConnectionSelectionReason = iota + 1
	ConnectionUsageExhausted
	ConnectionRemoved
)

type ConnectionSelectionRequest struct {
	Current config.ConnectionID
	Failed  *config.ConnectionID
	Reason  ConnectionSelectionReason
	Visited map[config.ConnectionID]struct{}
	Refusal *llmerrors.ProviderRefusal
}

type PreparedConnection struct {
	ID                     *config.ConnectionID
	Client                 llm.Client
	TokenEstimator         llm.TokenEstimator
	RequestCapabilities    llm.ProviderCapabilities
	TransportCapabilities  llm.ProviderCapabilities
	RawImageOriginalDetail bool
}

func (prepared PreparedConnection) snapshot() *PreparedConnection {
	prepared.ID = textutil.Pointer(prepared.ID)
	return &prepared
}

func (e *Engine) connectionSnapshot() *PreparedConnection {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.connection
}

func (e *Engine) EstimateText(text string) int {
	return e.connectionSnapshot().TokenEstimator.EstimateText(text)
}

func (e *Engine) RawImageOriginalDetail() bool {
	return e.connectionSnapshot().RawImageOriginalDetail
}

func (e *Engine) SupportsDocumentInputs() bool {
	return llm.SupportsInlineDocumentInputs(e.connectionSnapshot().TransportCapabilities)
}

type ConnectionResolver func(context.Context, ConnectionSelectionRequest) (*PreparedConnection, error)

func (e *Engine) selectConnection(ctx context.Context, stepID string, request ConnectionSelectionRequest) (*PreparedConnection, error) {
	return e.selectConnectionWithPreparation(ctx, stepID, request, nil)
}

func (e *Engine) selectConnectionWithPreparation(ctx context.Context, stepID string, request ConnectionSelectionRequest, prepare func(*PreparedConnection) error) (_ *PreparedConnection, resultErr error) {
	current := e.connectionSnapshot()
	var replacement *PreparedConnection
	if e.cfg.ResolveConnection != nil && current.ID != nil {
		request.Current = *current.ID
		var err error
		replacement, err = e.cfg.ResolveConnection(ctx, request)
		if err != nil {
			return nil, err
		}
	}
	next := current
	release := current.Client
	if replacement != nil {
		next = replacement.snapshot()
		release = next.Client
		defer func() { resultErr = errors.Join(resultErr, closeModelClient(release)) }()
		if err := ValidateSessionProviderChange(e.eventLog, next.TransportCapabilities); err != nil {
			return nil, err
		}
	}
	if prepare != nil {
		if err := prepare(next); err != nil {
			return nil, err
		}
	}
	if replacement == nil {
		if request.Refusal != nil && request.Failed != nil && current.ID != nil && *request.Failed != *current.ID {
			// A concurrent request already changed the binding. The retry can
			// use it, but the original provider refusal still belongs to this Step.
			if err := e.steer(stepID, steering.ConnectionFallback[*outputReducer](nil, request.Refusal)); err != nil {
				return nil, err
			}
		}
		return next, nil
	}
	if err := e.store.SetConnectionID(*next.ID); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.connection = next
	e.transcriptState.bindTokenEstimator(next.TokenEstimator)
	e.mu.Unlock()
	release = current.Client
	notice := config.ConnectionReplacement{Previous: *current.ID, Current: *next.ID}
	if err := e.steer(stepID, steering.ConnectionFallback[*outputReducer](&notice, request.Refusal)); err != nil {
		return nil, err
	}
	if err := e.steer(stepID, steering.ConnectionReplacement[*outputReducer](notice), steering.ConnectionReplaced[*outputReducer](notice)); err != nil {
		return nil, err
	}
	return next, nil
}

// Each operation owns its accepted input and re-prepares it for the captured
// bundle. Transient retries remain within that attempt's existing retry policy.
func withConnectionFallback[T any](
	ctx context.Context,
	selectConnection func(context.Context, ConnectionSelectionRequest) (*PreparedConnection, error),
	operation func(*PreparedConnection) (T, error),
) (T, error) {
	var zero T
	visited := make(map[config.ConnectionID]struct{})
	var causes []error
	current, err := selectConnection(ctx, ConnectionSelectionRequest{Reason: ConnectionBeforeDispatch, Visited: maps.Clone(visited)})
	if err != nil {
		return zero, err
	}
	for {
		if current.ID != nil {
			visited[*current.ID] = struct{}{}
		}
		result, err := operation(current)
		reason := ConnectionUsageExhausted
		var removed *llmerrors.ConnectionRemovedError
		if errors.As(err, &removed) && current.ID != nil && removed.ID == *current.ID {
			reason = ConnectionRemoved
		} else if !llm.IsUsageExhaustionError(err) {
			return result, err
		}
		causes = append(causes, err)
		refusal := llmerrors.ProviderRefusalFromError(err)
		next, selectionErr := selectConnection(ctx, ConnectionSelectionRequest{
			Reason: reason, Failed: textutil.Pointer(current.ID), Visited: maps.Clone(visited),
			Refusal: refusal,
		})
		if selectionErr != nil {
			var unavailable *llmerrors.ConnectionsUnavailableError
			if errors.As(selectionErr, &unavailable) {
				return zero, &llmerrors.ConnectionsUnavailableError{Members: unavailable.Members, Causes: causes}
			}
			if refusal != nil {
				return zero, errors.Join(err, selectionErr)
			}
			return zero, selectionErr
		}
		if next == current {
			return zero, err
		}
		current = next
	}
}
