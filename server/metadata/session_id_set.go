package metadata

// SetsEqual reports whether both inputs contain the same distinct
// values. Duplicate values are invalid and compare unequal.
func SetsEqual[T comparable](left []T, right []T) bool {
	if len(left) != len(right) {
		return false
	}
	remaining := make(map[T]struct{}, len(left))
	for _, id := range left {
		if _, exists := remaining[id]; exists {
			return false
		}
		remaining[id] = struct{}{}
	}
	for _, id := range right {
		if _, exists := remaining[id]; !exists {
			return false
		}
		delete(remaining, id)
	}
	return len(remaining) == 0
}
