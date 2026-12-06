package sessioncontract

import (
	"errors"
	"fmt"
)

var ErrSessionNotFound = errors.New("session not found")

type SessionNotFoundError struct {
	SessionID *string
}

func (e *SessionNotFoundError) Error() string {
	if e.SessionID == nil {
		return "Kent session could not be found or is unavailable."
	}
	return fmt.Sprintf("Kent session %s could not be found or is unavailable.", *e.SessionID)
}

func (e *SessionNotFoundError) Unwrap() error {
	return ErrSessionNotFound
}
