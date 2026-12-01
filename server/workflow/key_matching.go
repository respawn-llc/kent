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
	Retained       KeyPairs
	Removed, Added GraphKeys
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

func matchKeys[K comparable](collection string, old, next []K, explicit map[K]K, ordinary func(K) (K, bool), documentOnly bool) (map[K]K, []K, []K, error) {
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
			return nil, nil, nil, RenameError[K]{InvalidRename, collection, a, b}
		}
		reserved[b] = true
		if original[a] {
			pairs[a] = b
			used[b] = true
		}
	}
	var removed, added []K
	for _, a := range old {
		if _, ok := pairs[a]; ok {
			continue
		}
		b, ok := ordinary(a)
		if ok && present[b] {
			if used[b] {
				return nil, nil, nil, RenameError[K]{OverlappingRename, collection, a, b}
			}
			if !reserved[b] {
				pairs[a] = b
				used[b] = true
				continue
			}
		}
		removed = append(removed, a)
	}
	for _, b := range next {
		if !used[b] {
			added = append(added, b)
		}
	}
	return pairs, removed, added, nil
}

// BindGraphKeys accepts missing originals only when the document already
// verified the edit. Such destinations are additions, not ordinary matches.
func BindGraphKeys(old, next GraphKeys, renames KeyPairs, verified bool) (m KeyMatch, err error) {
	same := func(k ModelKey) (ModelKey, bool) { return k, true }
	m.Retained.Groups, m.Removed.Groups, m.Added.Groups, err = matchKeys("groups", old.Groups, next.Groups, renames.Groups, same, verified)
	if err != nil {
		return
	}
	m.Retained.Nodes, m.Removed.Nodes, m.Added.Nodes, err = matchKeys("nodes", old.Nodes, next.Nodes, renames.Nodes, same, verified)
	if err != nil {
		return
	}
	m.Retained.Transitions, m.Removed.Transitions, m.Added.Transitions, err = matchKeys("transitions", old.Transitions, next.Transitions, renames.Transitions, same, verified)
	if err != nil {
		return
	}
	parent := func(k BranchKey) (BranchKey, bool) {
		p, ok := m.Retained.Transitions[k.Transition]
		return BranchKey{p, k.Branch}, ok
	}
	for a, b := range renames.Branches {
		p, ok := parent(a)
		if ok && p.Transition != b.Transition || !ok && !verified {
			return m, RenameError[BranchKey]{ChangedRenameOwner, "branches", a, b}
		}
	}
	m.Retained.Branches, m.Removed.Branches, m.Added.Branches, err = matchKeys("branches", old.Branches, next.Branches, renames.Branches, parent, verified)
	return
}
