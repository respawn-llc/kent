package commandenv

import (
	"context"
	"errors"
	"fmt"
)

type turnEnvironmentContextKey struct{}

type TurnEnvironment struct {
	environment *Environment
	failure     error
}

func NewTurnEnvironment(environment Environment, failure error) TurnEnvironment {
	if failure != nil {
		return TurnEnvironment{failure: failure}
	}
	selected := environment
	return TurnEnvironment{environment: &selected}
}

func (e TurnEnvironment) Resolve() (Environment, error) {
	if e.failure != nil {
		return Environment{}, e.failure
	}
	if e.environment == nil {
		return Environment{}, errors.New("Agent Turn environment is unavailable")
	}
	return *e.environment, nil
}

func WithTurnEnvironment(ctx context.Context, environment TurnEnvironment) context.Context {
	return context.WithValue(ctx, turnEnvironmentContextKey{}, environment)
}

func TurnEnvironmentFromContext(ctx context.Context) (TurnEnvironment, bool) {
	if ctx == nil {
		return TurnEnvironment{}, false
	}
	environment, present := ctx.Value(turnEnvironmentContextKey{}).(TurnEnvironment)
	return environment, present
}

type EnvironmentCaptureError struct {
	cause error
}

func (e *EnvironmentCaptureError) Error() string {
	return fmt.Sprintf("capture the server account developer environment: %v", e.cause)
}

func (e *EnvironmentCaptureError) Unwrap() error {
	return e.cause
}
