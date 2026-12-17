package manager

import (
	"math/bits"
	"sort"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

const (
	heldLeafMax  = 128
	heldInnerMax = 64
)

// heldTree is an ordered B-tree of heldMock entries sorted by ReqTimestampMock
// (with FIFO insertion order preserved for equal timestamps).
//
// It replaces the flat sorted []heldMock slice so that holdLocked, takeHeldLocked,
// dropHeldLocked, oweUnclaimedLocked, and PendingIn run in O(log H + K) without
// O(H) memmove shifts under SyncMockManager.mu.
type heldTree struct {
	root *heldNode
	// ops counts B-tree work performed by insert, takeRange, and
	// dropOldestToCap: node visits, slice shifts/splits/compactions, and
	// takeRange leaf binary-search probes (not insert/inner searches or
	// read-only tree walks). Guarded by the caller's SyncMockManager.mu;
	// used by scale tests alongside wall-clock bounds to guard O(log H)
	// tree work without TSAN timing sensitivity (deterministic for
	// single-threaded sequences and bounded under concurrent load).
	ops uint64
}

func (t *heldTree) workOps() uint64 {
	return t.ops
}

type heldNode struct {
	leaf     bool
	count    int
	bytes    int64
	shared   int
	minAt    time.Time
	maxAt    time.Time
	entries  []heldMock
	children []*heldNode
}

func (n *heldNode) recompute() {
	if n.leaf {
		n.count = len(n.entries)
		var b int64
		var s int
		for i := range n.entries {
			b += n.entries[i].size
			if n.entries[i].owner != nil {
				s++
			}
		}
		n.bytes = b
		n.shared = s
		if n.count > 0 {
			n.minAt = n.entries[0].mock.Spec.ReqTimestampMock
			n.maxAt = n.entries[n.count-1].mock.Spec.ReqTimestampMock
		}
		return
	}
	var cnt, s int
	var b int64
	for _, c := range n.children {
		cnt += c.count
		b += c.bytes
		s += c.shared
	}
	n.count = cnt
	n.bytes = b
	n.shared = s
	if len(n.children) > 0 {
		n.minAt = n.children[0].minAt
		n.maxAt = n.children[len(n.children)-1].maxAt
	}
}

func (t *heldTree) len() int {
	if t.root == nil {
		return 0
	}
	return t.root.count
}

func (t *heldTree) totalBytes() int64 {
	if t.root == nil {
		return 0
	}
	return t.root.bytes
}

func (t *heldTree) collapseRoot() {
	for t.root != nil {
		if t.root.count == 0 {
			t.root = nil
			return
		}
		if !t.root.leaf && len(t.root.children) == 1 {
			t.root = t.root.children[0]
			continue
		}
		return
	}
}

// insert places h in request-time order, after any existing entries with the
// same ReqTimestampMock (matching sort.Search upper-bound FIFO semantics).
func (t *heldTree) insert(h heldMock) {
	at := h.mock.Spec.ReqTimestampMock
	if t.root == nil {
		t.ops++
		entries := make([]heldMock, 1, 16)
		entries[0] = h
		s := 0
		if h.owner != nil {
			s = 1
		}
		t.root = &heldNode{
			leaf:    true,
			count:   1,
			bytes:   h.size,
			shared:  s,
			minAt:   at,
			maxAt:   at,
			entries: entries,
		}
		return
	}
	if right := insertHeldNode(t.root, h, at, &t.ops); right != nil {
		t.ops++
		nr := &heldNode{
			leaf:     false,
			children: []*heldNode{t.root, right},
		}
		nr.recompute()
		t.root = nr
	}
}

func insertHeldNode(n *heldNode, h heldMock, at time.Time, ops *uint64) *heldNode {
	*ops++
	if n.leaf {
		i := sort.Search(len(n.entries), func(i int) bool {
			return at.Before(n.entries[i].mock.Spec.ReqTimestampMock)
		})
		n.entries = append(n.entries, heldMock{})
		copy(n.entries[i+1:], n.entries[i:])
		*ops += uint64(len(n.entries) - i)
		n.entries[i] = h
		n.count++
		n.bytes += h.size
		if h.owner != nil {
			n.shared++
		}
		if i == 0 {
			n.minAt = at
		}
		if i == len(n.entries)-1 {
			n.maxAt = at
		}
		if len(n.entries) <= heldLeafMax {
			return nil
		}
		mid := len(n.entries) / 2
		*ops += uint64(len(n.entries))
		rightEntries := make([]heldMock, len(n.entries)-mid, heldLeafMax)
		copy(rightEntries, n.entries[mid:])
		clear(n.entries[mid:])
		n.entries = n.entries[:mid]
		n.recompute()
		right := &heldNode{leaf: true, entries: rightEntries}
		right.recompute()
		return right
	}

	// Find the first child whose minAt > at; insert into the preceding child
	// (or child 0) so equal timestamps land after all earlier equal entries.
	j := sort.Search(len(n.children), func(i int) bool {
		return at.Before(n.children[i].minAt)
	})
	idx := j - 1
	if idx < 0 {
		idx = 0
	}
	right := insertHeldNode(n.children[idx], h, at, ops)
	if right == nil {
		n.count++
		n.bytes += h.size
		if h.owner != nil {
			n.shared++
		}
		if idx == 0 {
			n.minAt = n.children[0].minAt
		}
		if idx == len(n.children)-1 {
			n.maxAt = n.children[idx].maxAt
		}
		return nil
	}
	pos := idx + 1
	n.children = append(n.children, nil)
	copy(n.children[pos+1:], n.children[pos:])
	*ops += uint64(len(n.children) - pos)
	n.children[pos] = right
	if len(n.children) <= heldInnerMax {
		n.recompute()
		return nil
	}
	mid := len(n.children) / 2
	*ops += uint64(len(n.children))
	rightChildren := make([]*heldNode, len(n.children)-mid, heldInnerMax)
	copy(rightChildren, n.children[mid:])
	clear(n.children[mid:])
	n.children = n.children[:mid]
	n.recompute()
	rightInner := &heldNode{leaf: false, children: rightChildren}
	rightInner.recompute()
	return rightInner
}

// takeRange removes and returns held mocks within [start, end] in request order,
// respecting sharedFrom/others/self when sharedFrom is non-zero.
func (t *heldTree) takeRange(start, end, sharedFrom time.Time, others claims, self func() *resolvedWindow) (taken []*models.Mock, deltaBytes int64, deltaShared int) {
	if t.root == nil || start.After(end) || end.Before(t.root.minAt) || start.After(t.root.maxAt) {
		return nil, 0, 0
	}
	if takeRangeNode(t.root, start, end, sharedFrom, others, self, &taken, &deltaBytes, &deltaShared, &t.ops) {
		t.root = nil
		return taken, deltaBytes, deltaShared
	}
	t.collapseRoot()
	return taken, deltaBytes, deltaShared
}

func collectAllMocks(n *heldNode, out *[]*models.Mock) {
	if n.leaf {
		for i := range n.entries {
			*out = append(*out, n.entries[i].mock)
		}
		return
	}
	for _, c := range n.children {
		collectAllMocks(c, out)
	}
}

func takeRangeNode(
	n *heldNode,
	start, end, sharedFrom time.Time,
	others claims,
	self func() *resolvedWindow,
	taken *[]*models.Mock,
	deltaBytes *int64,
	deltaShared *int,
	ops *uint64,
) (emptied bool) {
	*ops++
	if end.Before(n.minAt) || start.After(n.maxAt) {
		return false
	}
	if sharedFrom.IsZero() && !n.minAt.Before(start) && !n.maxAt.After(end) {
		*ops += uint64(n.count)
		collectAllMocks(n, taken)
		*deltaBytes -= n.bytes
		*deltaShared -= n.shared
		return true
	}
	if n.leaf {
		*ops += uint64(2 * bits.Len(uint(len(n.entries))))
		lo := sort.Search(len(n.entries), func(i int) bool {
			return !n.entries[i].mock.Spec.ReqTimestampMock.Before(start)
		})
		hi := sort.Search(len(n.entries), func(i int) bool {
			return n.entries[i].mock.Spec.ReqTimestampMock.After(end)
		})
		if lo >= hi {
			return false
		}
		*ops += uint64(len(n.entries) - lo)
		if sharedFrom.IsZero() {
			for i := lo; i < hi; i++ {
				h := n.entries[i]
				*taken = append(*taken, h.mock)
				*deltaBytes -= h.size
				if h.owner != nil {
					*deltaShared--
				}
			}
			k := lo + copy(n.entries[lo:], n.entries[hi:])
			clear(n.entries[k:])
			n.entries = n.entries[:k]
		} else {
			stay := lo
			for i := lo; i < hi; i++ {
				h := n.entries[i]
				if at := h.mock.Spec.ReqTimestampMock; at.After(sharedFrom) && (h.owner != nil || others.covers(at)) {
					if h.owner == nil {
						h.owner = self()
						*deltaShared++
					}
					n.entries[stay] = h
					stay++
					continue
				}
				*taken = append(*taken, h.mock)
				if h.owner != nil {
					*deltaShared--
				}
				*deltaBytes -= h.size
			}
			k := stay + copy(n.entries[stay:], n.entries[hi:])
			clear(n.entries[k:])
			n.entries = n.entries[:k]
		}
		if len(n.entries) == 0 {
			return true
		}
		n.recompute()
		return false
	}

	first := sort.Search(len(n.children), func(i int) bool {
		return !n.children[i].maxAt.Before(start)
	})
	if first >= len(n.children) {
		return false
	}
	stay := first
	changed := false
	i := first
	for ; i < len(n.children); i++ {
		c := n.children[i]
		if c.minAt.After(end) {
			break
		}
		beforeCount := c.count
		beforeShared := c.shared
		if takeRangeNode(c, start, end, sharedFrom, others, self, taken, deltaBytes, deltaShared, ops) {
			changed = true
			continue
		}
		if c.count != beforeCount || c.shared != beforeShared {
			changed = true
		}
		n.children[stay] = c
		stay++
	}
	if stay != i {
		*ops += uint64(len(n.children) - stay)
		k := stay + copy(n.children[stay:], n.children[i:])
		clear(n.children[k:])
		n.children = n.children[:k]
	}
	if len(n.children) == 0 {
		return true
	}
	if changed {
		n.recompute()
	}
	return false
}

// dropPrefixBefore removes all entries with ReqTimestampMock < from (or all
// entries when dropAll is true), calling visit on each removed entry in order.
func (t *heldTree) dropPrefixBefore(from time.Time, dropAll bool, visit func(heldMock)) (deltaBytes int64, deltaShared int) {
	if t.root == nil || (!dropAll && !t.root.minAt.Before(from)) {
		return 0, 0
	}
	if dropPrefixNode(t.root, from, dropAll, visit, &deltaBytes, &deltaShared) {
		t.root = nil
		return deltaBytes, deltaShared
	}
	t.collapseRoot()
	return deltaBytes, deltaShared
}

func visitAllHeld(n *heldNode, visit func(heldMock)) {
	if n.leaf {
		for i := range n.entries {
			visit(n.entries[i])
		}
		return
	}
	for _, c := range n.children {
		visitAllHeld(c, visit)
	}
}

func dropPrefixNode(
	n *heldNode,
	from time.Time,
	dropAll bool,
	visit func(heldMock),
	deltaBytes *int64,
	deltaShared *int,
) (emptied bool) {
	if dropAll || n.maxAt.Before(from) {
		visitAllHeld(n, visit)
		*deltaBytes -= n.bytes
		*deltaShared -= n.shared
		return true
	}
	if !n.minAt.Before(from) {
		return false
	}
	if n.leaf {
		cut := sort.Search(len(n.entries), func(i int) bool {
			return !n.entries[i].mock.Spec.ReqTimestampMock.Before(from)
		})
		if cut == 0 {
			return false
		}
		for i := 0; i < cut; i++ {
			h := n.entries[i]
			visit(h)
			*deltaBytes -= h.size
			if h.owner != nil {
				*deltaShared--
			}
		}
		k := copy(n.entries, n.entries[cut:])
		clear(n.entries[k:])
		n.entries = n.entries[:k]
		if len(n.entries) == 0 {
			return true
		}
		n.recompute()
		return false
	}

	removed := 0
	changed := false
	for i := 0; i < len(n.children); i++ {
		c := n.children[i]
		if !c.minAt.Before(from) {
			break
		}
		beforeCount := c.count
		if dropPrefixNode(c, from, false, visit, deltaBytes, deltaShared) {
			removed = i + 1
			changed = true
			continue
		}
		if c.count != beforeCount {
			changed = true
		}
		// Boundary child retained at least one entry >= from, so all following
		// children also start >= from.
		break
	}
	if removed > 0 {
		k := copy(n.children, n.children[removed:])
		clear(n.children[k:])
		n.children = n.children[:k]
	}
	if len(n.children) == 0 {
		return true
	}
	if changed {
		n.recompute()
	}
	return false
}

// dropOldestToCap drops entries from the oldest end until total bytes <= targetBytes,
// calling visit on each dropped entry in request order. Used as an OOM hard backstop.
func (t *heldTree) dropOldestToCap(targetBytes int64, visit func(heldMock)) (deltaBytes int64, deltaShared int) {
	if t.root == nil || t.root.bytes <= targetBytes {
		return 0, 0
	}
	need := t.root.bytes - targetBytes
	if dropOldestBytesNode(t.root, &need, visit, &deltaBytes, &deltaShared, &t.ops) {
		t.root = nil
		return deltaBytes, deltaShared
	}
	t.collapseRoot()
	return deltaBytes, deltaShared
}

func dropOldestBytesNode(
	n *heldNode,
	need *int64,
	visit func(heldMock),
	deltaBytes *int64,
	deltaShared *int,
	ops *uint64,
) (emptied bool) {
	*ops++
	if *need <= 0 {
		return false
	}
	if n.bytes <= *need {
		*ops += uint64(n.count)
		visitAllHeld(n, visit)
		*need -= n.bytes
		*deltaBytes -= n.bytes
		*deltaShared -= n.shared
		return true
	}
	if n.leaf {
		*ops += uint64(len(n.entries))
		cut := 0
		for cut < len(n.entries) && *need > 0 {
			h := n.entries[cut]
			visit(h)
			*need -= h.size
			*deltaBytes -= h.size
			if h.owner != nil {
				*deltaShared--
			}
			cut++
		}
		k := copy(n.entries, n.entries[cut:])
		clear(n.entries[k:])
		n.entries = n.entries[:k]
		if len(n.entries) == 0 {
			return true
		}
		n.recompute()
		return false
	}
	removed := 0
	changed := false
	for i := 0; i < len(n.children) && *need > 0; i++ {
		c := n.children[i]
		beforeCount := c.count
		if dropOldestBytesNode(c, need, visit, deltaBytes, deltaShared, ops) {
			removed = i + 1
			changed = true
			continue
		}
		if c.count != beforeCount {
			changed = true
		}
		break
	}
	if removed > 0 {
		*ops += uint64(len(n.children) - removed)
		k := copy(n.children, n.children[removed:])
		clear(n.children[k:])
		n.children = n.children[:k]
	}
	if len(n.children) == 0 {
		return true
	}
	if changed {
		n.recompute()
	}
	return false
}

// lastBefore returns the ReqTimestampMock of the rightmost entry strictly
// before limit (or the rightmost entry overall when !hasLimit).
func (t *heldTree) lastBefore(limit time.Time, hasLimit bool) (time.Time, bool) {
	if t.root == nil {
		return time.Time{}, false
	}
	if !hasLimit {
		return t.root.maxAt, true
	}
	if !t.root.minAt.Before(limit) {
		return time.Time{}, false
	}
	n := t.root
	for !n.leaf {
		// Find rightmost child with minAt < limit.
		j := sort.Search(len(n.children), func(i int) bool {
			return !n.children[i].minAt.Before(limit)
		})
		if j == 0 {
			return time.Time{}, false
		}
		c := n.children[j-1]
		if c.maxAt.Before(limit) {
			return c.maxAt, true
		}
		n = c
	}
	cut := sort.Search(len(n.entries), func(i int) bool {
		return !n.entries[i].mock.Spec.ReqTimestampMock.Before(limit)
	})
	if cut == 0 {
		return time.Time{}, false
	}
	return n.entries[cut-1].mock.Spec.ReqTimestampMock, true
}

// oweUnclaimed scans only subtrees with shared > 0 at/after from, removing
// entries where h.owner != nil && unclaimed(at) and passing them to onOwed.
func (t *heldTree) oweUnclaimed(from time.Time, unclaimed func(time.Time) bool, onOwed func(heldMock)) (deltaBytes int64, deltaShared int) {
	if t.root == nil || t.root.shared == 0 || t.root.maxAt.Before(from) {
		return 0, 0
	}
	if oweUnclaimedNode(t.root, from, unclaimed, onOwed, &deltaBytes, &deltaShared) {
		t.root = nil
		return deltaBytes, deltaShared
	}
	t.collapseRoot()
	return deltaBytes, deltaShared
}

func oweUnclaimedNode(
	n *heldNode,
	from time.Time,
	unclaimed func(time.Time) bool,
	onOwed func(heldMock),
	deltaBytes *int64,
	deltaShared *int,
) (emptied bool) {
	if n.shared == 0 || n.maxAt.Before(from) {
		return false
	}
	if n.leaf {
		lo := sort.Search(len(n.entries), func(i int) bool {
			return !n.entries[i].mock.Spec.ReqTimestampMock.Before(from)
		})
		stay := lo
		changed := false
		for i := lo; i < len(n.entries); i++ {
			h := n.entries[i]
			if h.owner != nil && unclaimed(h.mock.Spec.ReqTimestampMock) {
				onOwed(h)
				*deltaBytes -= h.size
				*deltaShared--
				changed = true
				continue
			}
			n.entries[stay] = h
			stay++
		}
		if !changed {
			return false
		}
		clear(n.entries[stay:])
		n.entries = n.entries[:stay]
		if len(n.entries) == 0 {
			return true
		}
		n.recompute()
		return false
	}

	first := sort.Search(len(n.children), func(i int) bool {
		return !n.children[i].maxAt.Before(from)
	})
	if first >= len(n.children) {
		return false
	}
	stay := first
	changed := false
	for i := first; i < len(n.children); i++ {
		c := n.children[i]
		if c.shared > 0 {
			beforeCount := c.count
			if oweUnclaimedNode(c, from, unclaimed, onOwed, deltaBytes, deltaShared) {
				changed = true
				continue
			}
			if c.count != beforeCount {
				changed = true
			}
		}
		n.children[stay] = c
		stay++
	}
	if stay != len(n.children) {
		clear(n.children[stay:])
		n.children = n.children[:stay]
	}
	if len(n.children) == 0 {
		return true
	}
	if changed {
		n.recompute()
	}
	return false
}

// hasSharedInRange reports whether any held mock with owner != nil lies in [start, end].
func (t *heldTree) hasSharedInRange(start, end time.Time) bool {
	if t.root == nil || t.root.shared == 0 || start.After(end) || end.Before(t.root.minAt) || start.After(t.root.maxAt) {
		return false
	}
	return hasSharedInRangeNode(t.root, start, end)
}

func hasSharedInRangeNode(n *heldNode, start, end time.Time) bool {
	if n.shared == 0 || end.Before(n.minAt) || start.After(n.maxAt) {
		return false
	}
	if !n.minAt.Before(start) && !n.maxAt.After(end) {
		return n.shared > 0
	}
	if n.leaf {
		lo := sort.Search(len(n.entries), func(i int) bool {
			return !n.entries[i].mock.Spec.ReqTimestampMock.Before(start)
		})
		hi := sort.Search(len(n.entries), func(i int) bool {
			return n.entries[i].mock.Spec.ReqTimestampMock.After(end)
		})
		for i := lo; i < hi; i++ {
			if n.entries[i].owner != nil {
				return true
			}
		}
		return false
	}
	first := sort.Search(len(n.children), func(i int) bool {
		return !n.children[i].maxAt.Before(start)
	})
	for i := first; i < len(n.children); i++ {
		c := n.children[i]
		if c.minAt.After(end) {
			break
		}
		if hasSharedInRangeNode(c, start, end) {
			return true
		}
	}
	return false
}

// all returns a flat slice of all held entries in request order (for tests and
// invariant checks).
func (t *heldTree) all() []heldMock {
	if t.root == nil || t.root.count == 0 {
		return nil
	}
	out := make([]heldMock, 0, t.root.count)
	visitAllHeld(t.root, func(h heldMock) {
		out = append(out, h)
	})
	return out
}
