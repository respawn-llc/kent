package session

import (
	"errors"
	"fmt"
)

func (fileRecordStorage) Materialize(s *Store) (
	snapshot MutableRecordSnapshot,
	resultErr error,
) {
	s.mu.Lock()
	sessionDir := s.sessionDir
	s.mu.Unlock()

	lock, lockPath, err := acquireEventLogPersistenceLock(sessionDir)
	if err != nil {
		return nil, wrapEventLogPreparationError(false, err)
	}
	committed := false
	defer func() {
		if closeErr := releaseEventLogPersistenceLock(lock, lockPath); closeErr != nil {
			resultErr = errors.Join(
				resultErr,
				closeErr,
			)
			if resultErr != nil {
				resultErr = wrapEventLogMaterializationError(
					EventLogMaterializationStagePreparation,
					committed,
					false,
					resultErr,
				)
			}
		}
	}()

	preparation, preparationCommitted, err :=
		s.prepareEventLogMaterializationWithStableLockHeld()
	committed = preparationCommitted
	if err != nil {
		return nil, wrapEventLogPreparationError(committed, err)
	}
	switch preparation.State {
	case eventLogCurrentReconciliationPending:
	default:
		return nil, wrapEventLogPreparationError(
			committed,
			fmt.Errorf(
				"event-log materialization preparation reached state %d",
				preparation.State,
			),
		)
	}

	if err := s.reconcileCurrentEventLogWithStableLockHeld(); err != nil {
		return nil, err
	}
	return s.openReconciledEventLog()
}

func (s *Store) openReconciledEventLog() (MutableRecordSnapshot, error) {
	s.mu.Lock()
	path := s.eventsFP
	expectedRevision := s.meta.LastSequence
	if s.eventLogMaterialization == nil ||
		s.eventLogMaterialization.state != eventLogCurrent {
		s.mu.Unlock()
		return nil, errors.New(
			"current event-log capability requires reconciled materialization",
		)
	}
	s.mu.Unlock()

	log, err := openCommittedEventLog(path, currentEventLogAuthoritative, expectedRevision)
	if err != nil {
		return nil, wrapEventLogMaterializationError(
			EventLogMaterializationStageReconciliation,
			true,
			false,
			err,
		)
	}
	if log.lastSequence != expectedRevision {
		return nil, wrapEventLogMaterializationError(
			EventLogMaterializationStageReconciliation,
			true,
			false,
			fmt.Errorf(
				"current event log revision %d does not match metadata revision %d",
				log.lastSequence,
				expectedRevision,
			),
		)
	}
	return fileRecordSnapshot{*log}, nil
}
