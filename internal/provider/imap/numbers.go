package imap

import (
	"cmp"
	"slices"

	"github.com/emersion/go-imap/v2"
)

// numbers is a set of the numbers of messages, in ranges, as a server gave
// them: never more of them than most, counted before any range is written out.
type numbers struct {
	spans []span
	most  uint64
	have  uint64
	count uint32 // what the server counted, when it was asked to
}

type span struct{ lo, hi uint32 }

// add takes one more range, unless there would then be more numbers than most,
// or one of them is 0, which no message is. What comes in order, up or down,
// takes no room.
func (n *numbers) add(lo, hi uint32) bool {
	if n.have += uint64(hi) - uint64(lo) + 1; lo == 0 || n.have > n.most {
		return false
	}
	if len(n.spans) > 0 {
		switch last := &n.spans[len(n.spans)-1]; {
		case uint64(last.hi)+1 == uint64(lo):
			last.hi = hi
			return true
		case uint64(hi)+1 == uint64(last.lo):
			last.lo = lo
			return true
		}
	}
	n.spans = append(n.spans, span{lo, hi})
	return true
}

// uids is every number there is, once each and in order, and nil for none.
func (n *numbers) uids() []imap.UID {
	slices.SortFunc(n.spans, func(a, b span) int { return cmp.Compare(a.lo, b.lo) })
	var out []imap.UID
	next := uint64(1)
	for _, s := range n.spans {
		if out == nil {
			out = make([]imap.UID, 0, n.have)
		}
		for next = max(next, uint64(s.lo)); next <= uint64(s.hi); next++ {
			out = append(out, imap.UID(next)) //nolint:gosec // no higher than hi, which is 32 bits
		}
	}
	return out
}

// uidsOf is the numbers of a set of go-imap's, or false for one with no end, or
// with more of them than most.
func uidsOf(set imap.UIDSet, most int) ([]imap.UID, bool) {
	n := numbers{most: uint64(most)} //nolint:gosec // a count
	for _, r := range set {
		if r.Stop < r.Start || !n.add(uint32(r.Start), uint32(r.Stop)) {
			return nil, false
		}
	}
	return n.uids(), true
}
