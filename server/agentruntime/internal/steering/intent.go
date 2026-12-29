// Package steering defines the closed vocabulary of Engine output operations.
package steering

import (
	"cmp"
	"errors"
	"slices"
)

type priority uint8

const (
	runtimeContext priority = iota
	user
	normal
	runtimeEvent
)

// R binds runtime-private payloads to their receiver without importing the
// runtime. Each constructor requires the receiver's exact method signature.
type Intent[R any] struct {
	op       operation[R]
	priority priority
}

type operation[R any] interface {
	dispatch(R) error
}

func (i Intent[R]) Apply(r R) error {
	if i.op == nil {
		return errors.New("missing steering operation")
	}
	return i.op.dispatch(r)
}

func Ordered[R any](batch []Intent[R]) []Intent[R] {
	compare := func(a, b Intent[R]) int { return cmp.Compare(a.priority, b.priority) }
	if slices.IsSortedFunc(batch, compare) {
		return batch
	}
	ordered := slices.Clone(batch)
	slices.SortStableFunc(ordered, compare)
	return ordered
}
