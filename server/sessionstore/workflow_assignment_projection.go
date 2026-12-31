package session

import (
	"errors"
	"fmt"

	"core/shared/textutil"
)

const activeWorkflowAssignmentMigrationMaxRecords = 4096

// ActiveWorkflowAssignmentIdentity resolves an unknown projection on first use.
func (s *Store) ActiveWorkflowAssignmentIdentity() (*string, error) {
	if s == nil {
		return nil, errors.New("session store is required")
	}
	s.mu.Lock()
	state := s.meta.ActiveWorkflowAssignmentState
	s.mu.Unlock()
	if state != nil {
		return textutil.Pointer(state.Identity), nil
	}
	return s.initializeActiveWorkflowAssignmentState()
}

func (s *Store) initializeActiveWorkflowAssignmentState() (*string, error) {
	eventLog, err := s.MaterializeEventLog()
	if err != nil {
		return nil, err
	}
	window, err := eventLog.ReadRecentRecords(activeWorkflowAssignmentMigrationMaxRecords)
	if err != nil {
		return nil, err
	}
	state, err := advanceActiveWorkflowAssignmentFromRecords(nil, window.Records)
	if err != nil {
		return nil, err
	}
	if state == nil {
		if !window.ReachedStart {
			return nil, fmt.Errorf(
				"cannot initialize workflow assignment from the most recent %d Session records",
				activeWorkflowAssignmentMigrationMaxRecords,
			)
		}
		state = &ActiveWorkflowAssignmentState{}
	}
	_, err = s.updateMetadata(func(meta *Meta) (metadataEdit, error) {
		if meta.ActiveWorkflowAssignmentState != nil {
			state = meta.ActiveWorkflowAssignmentState
			return metadataUnchanged, nil
		}
		meta.ActiveWorkflowAssignmentState = state
		return persistMetadata, nil
	})
	if err != nil {
		return nil, err
	}
	return textutil.Pointer(state.Identity), nil
}
