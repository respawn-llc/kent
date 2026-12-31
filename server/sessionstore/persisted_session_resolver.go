package session

import (
	"context"
	"errors"
	"strings"

	"core/shared/config"
	"core/shared/runtimeids"
)

// PersistedSessionRecord is the authoritative persisted session lookup result.
// On success, SessionDir must be a non-empty absolute normalized path to the
// session artifact directory. Meta should be nil only when metadata truly does
// not exist for an otherwise valid record.
type PersistedSessionRecord struct {
	SessionDir   string
	ShortID      *runtimeids.SessionShortID
	Meta         *Meta
	ContextFacts SessionContextFacts
}

// AppendState returns the artifact directory and committed sequence of a hydrated Session.
func (r PersistedSessionRecord) AppendState() AppendState {
	return AppendState{SessionDir: r.SessionDir, LastSequence: r.Meta.LastSequence}
}

// PersistedSessionResolver resolves authoritative persisted session metadata.
// ResolvePersistedSession must return a fully normalized SessionDir and a
// populated Meta on success, or a zero-value PersistedSessionRecord with a
// non-nil error on failure.
type PersistedSessionResolver interface {
	ResolvePersistedSession(ctx context.Context, sessionID string) (PersistedSessionRecord, error)
}

func ResolvePersistedSessionRecord(ctx context.Context, resolver PersistedSessionResolver, sessionID string) (PersistedSessionRecord, error) {
	if resolver == nil {
		return PersistedSessionRecord{}, ErrPersistedSessionResolverRequired
	}
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return PersistedSessionRecord{}, errors.New("session id is required")
	}
	record, err := resolver.ResolvePersistedSession(ctx, id)
	if err != nil {
		return PersistedSessionRecord{}, err
	}
	if err := validatePersistedSessionRecord(id, record); err != nil {
		return PersistedSessionRecord{}, err
	}
	return record, nil
}

func validatePersistedSessionDir(expectedDir, authoritativeDir string) error {
	expectedIdentity, err := config.CanonicalPathIdentity(expectedDir)
	if err != nil {
		return err
	}
	authoritativeIdentity, err := config.CanonicalPathIdentity(authoritativeDir)
	if err != nil {
		return err
	}
	if expectedIdentity != authoritativeIdentity {
		return errResolverRecordSessionDirMismatch
	}
	return nil
}
