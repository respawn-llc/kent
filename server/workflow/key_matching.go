package workflow

import "fmt"

// GraphKeys are logical addresses, independent of file order and storage IDs.
type BranchKey struct{ Transition, Branch ModelKey }
type GraphKeys struct {
	Groups, Nodes, Transitions []ModelKey
	Branches                   []BranchKey
}
type KeyPairs struct {
	Groups, Nodes, Transitions map[ModelKey]ModelKey
	Branches                   map[BranchKey]BranchKey
}
type KeyMatch struct {
	Retained KeyPairs
	Added    GraphKeys
}
type RenameFailure string

const (
	InvalidRename      RenameFailure = "invalid_endpoint"
	OverlappingRename  RenameFailure = "overlapping_destination"
	ChangedRenameOwner RenameFailure = "changed_parent"
)

type RenameError[K comparable] struct {
	Reason     RenameFailure
	Collection string
	From, To   K
}

func (e RenameError[K]) Error() string {
	return fmt.Sprintf("%s rename %v to %v: %s", e.Collection, e.From, e.To, e.Reason)
}

func matchKeys[K comparable](collection string, old, next []K, explicit map[K]K, ordinary func(K) (K, bool), documentOnly bool) (map[K]K, []K, error) {
	present := map[K]bool{}
	original := map[K]bool{}
	reserved := map[K]bool{}
	for _, k := range old {
		original[k] = true
	}
	for _, k := range next {
		present[k] = true
	}
	pairs := map[K]K{}
	used := map[K]bool{}
	for a, b := range explicit {
		if !present[b] || reserved[b] || !original[a] && !documentOnly {
			return nil, nil, RenameError[K]{InvalidRename, collection, a, b}
		}
		reserved[b] = true
		if original[a] {
			pairs[a] = b
			used[b] = true
		}
	}
	var added []K
	if ordinary != nil {
		for _, a := range old {
			if _, ok := pairs[a]; ok {
				continue
			}
			b, ok := ordinary(a)
			if !ok || !present[b] || reserved[b] {
				continue
			}
			if used[b] {
				return nil, nil, RenameError[K]{OverlappingRename, collection, a, b}
			}
			pairs[a] = b
			used[b] = true
		}
	}
	for _, b := range next {
		if !used[b] {
			added = append(added, b)
		}
	}
	return pairs, added, nil
}

// MatchDraftGraphKeys binds only entities whose original identity the Draft retained.
func MatchDraftGraphKeys(old, next GraphKeys, retained KeyPairs) (KeyMatch, error) {
	return matchGraphKeys(old, next, retained, false)
}

// MatchAppliedGraphKeys reserves explicit rename destinations before matching
// by key. If an original exists only in the document, its destination is new.
func MatchAppliedGraphKeys(old, next GraphKeys, renames KeyPairs) (KeyMatch, error) {
	return matchGraphKeys(old, next, renames, true)
}

func matchGraphKeys(old, next GraphKeys, pairs KeyPairs, applied bool) (m KeyMatch, err error) {
	var same func(ModelKey) (ModelKey, bool)
	if applied {
		same = func(k ModelKey) (ModelKey, bool) { return k, true }
	}
	m.Retained.Groups, m.Added.Groups, err = matchKeys("groups", old.Groups, next.Groups, pairs.Groups, same, applied)
	if err != nil {
		return
	}
	m.Retained.Nodes, m.Added.Nodes, err = matchKeys("nodes", old.Nodes, next.Nodes, pairs.Nodes, same, applied)
	if err != nil {
		return
	}
	m.Retained.Transitions, m.Added.Transitions, err = matchKeys("transitions", old.Transitions, next.Transitions, pairs.Transitions, same, applied)
	if err != nil {
		return
	}
	parent := func(k BranchKey) (BranchKey, bool) {
		p, ok := m.Retained.Transitions[k.Transition]
		return BranchKey{p, k.Branch}, ok
	}
	for a, b := range pairs.Branches {
		p, ok := parent(a)
		if ok && p.Transition != b.Transition || !ok && !applied {
			return m, RenameError[BranchKey]{ChangedRenameOwner, "branches", a, b}
		}
	}
	var ordinaryBranch func(BranchKey) (BranchKey, bool)
	if applied {
		ordinaryBranch = parent
	}
	m.Retained.Branches, m.Added.Branches, err = matchKeys("branches", old.Branches, next.Branches, pairs.Branches, ordinaryBranch, applied)
	return
}
