package collect

import (
	"slices"
	"strings"
)

// maxTagSet is the most distinct tags a tag set lists; past it the set is
// "over" and may hold any tag, so such a block or chunk is never pruned.
// Fixed, not configurable: it bounds the writer's union cost and the memory
// of a type whose resources carry unique tags.
const maxTagSet = 1024

// tagSet is the tags the rows of a block or chunk hold, exactly as stored
// (no case folding), for pruning collections (Expr.mayMatch). Never mutated
// after construction, so chunks may share one.
type tagSet struct {
	tags []string // sorted, distinct; nil when over or when no row has a tag
	over bool     // more than maxTagSet distinct tags: may hold any tag
}

// has reports whether a row may hold tag: true for an over set.
func (s tagSet) has(tag string) bool {
	if s.over {
		return true
	}
	_, found := slices.BinarySearch(s.tags, tag)
	return found
}

// rowsTagSet returns the set of every tag of rows.
func rowsTagSet(rows []entry) tagSet {
	var all []string
	for i := range rows {
		all = append(all, rows[i].Resource.Tags...)
	}
	if len(all) == 0 {
		return tagSet{}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	if len(all) > maxTagSet {
		return tagSet{over: true}
	}
	// Clone: all's array is sized for every row's tags, not the distinct few.
	return tagSet{tags: slices.Clone(all)}
}

// hasAll reports whether every one of tags may be in s.
func (s tagSet) hasAll(tags []string) bool {
	for _, tag := range tags {
		if !s.has(tag) {
			return false
		}
	}
	return true
}

// blocksTagSet returns the union of blocks' tag sets, over if any is over
// or the union exceeds maxTagSet.
func blocksTagSet(blocks []*block) tagSet {
	var u tagUnion
	for _, b := range blocks {
		if !u.add(b.tagSet) {
			break
		}
	}
	return u.set()
}

// tagUnion accumulates a union of tag sets. It stops merging once over, so
// a union of n sets costs at most n * 2 * maxTagSet comparisons.
type tagUnion struct {
	tags, spare []string
	over        bool
}

// add merges s into u and reports whether u is still not over (once over,
// adding changes nothing).
func (u *tagUnion) add(s tagSet) bool {
	switch {
	case u.over:
		return false
	case s.over:
		u.over, u.tags = true, nil
		return false
	case len(s.tags) == 0:
		return true
	}
	u.spare = mergeTags(u.spare[:0], u.tags, s.tags)
	u.tags, u.spare = u.spare, u.tags
	if len(u.tags) > maxTagSet {
		u.over, u.tags = true, nil
		return false
	}
	return true
}

// set returns the union as a tag set in an array of its own.
func (u *tagUnion) set() tagSet {
	if u.over {
		return tagSet{over: true}
	}
	return tagSet{tags: slices.Clone(u.tags)}
}

// mergeTags appends the sorted union of sorted, distinct a and b to dst.
func mergeTags(dst, a, b []string) []string {
	for len(a) > 0 && len(b) > 0 {
		switch c := strings.Compare(a[0], b[0]); {
		case c < 0:
			dst, a = append(dst, a[0]), a[1:]
		case c > 0:
			dst, b = append(dst, b[0]), b[1:]
		default:
			dst, a, b = append(dst, a[0]), a[1:], b[1:]
		}
	}
	return append(append(dst, a...), b...)
}
