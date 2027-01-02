package executionfixture

import (
	"context"
	"core/shared/runtimeids"
	"testing"

	"core/internal/testharness/testsetup"
	"core/server/tools"

	"github.com/google/uuid"
)

// ExecutionContext supplies the identity required by directly invoked tools.
func ExecutionContext(t testing.TB, ctx context.Context, callID string) context.Context {
	t.Helper()
	shortID := testsetup.ShellLogSessionShortID(t)
	ctx, _ = tools.BeginExecution(ctx, tools.ExecutionIdentity{
		StepID:         uuid.NewString(),
		ToolCallID:     runtimeids.ToolCallID(callID),
		SessionShortID: shortID,
	})
	return ctx
}
