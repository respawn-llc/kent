package sessionfixture

import (
	"testing"

	"core/server/operation"
)

func Operations(t testing.TB) *operation.OperationOwner {
	t.Helper()
	owner := operation.NewOperationOwner()
	t.Cleanup(func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	})
	return owner
}
