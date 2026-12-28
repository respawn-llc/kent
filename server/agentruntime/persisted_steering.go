package runtime

import (
	"errors"

	"core/server/llm"
	"core/server/sessionstore"
)

func newPersistedSteeringEngine(store *session.Store) (*Engine, error) {
	if store == nil {
		return nil, errors.New("session store is required")
	}
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		return nil, err
	}
	return &Engine{
		connection:         &PreparedConnection{TokenEstimator: llm.DefaultTokenEstimator{}},
		generationContext:  freshGenerationContext{},
		store:              store,
		eventLog:           eventLog,
		transcriptState:    newTranscriptRuntimeState(transcriptWorkingDir("", store.Meta().WorkspaceRoot)),
		modelRequestsState: newModelRequestRuntimeState(),
	}, nil
}
