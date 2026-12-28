package integrations

import (
	"context"
	"math"
	"sort"
	"sync/atomic"
)

// ShapeBucketClaimStatus reports the outcome of a caller's tryClaim callback
// in ClaimNextOrdered.
type ShapeBucketClaimStatus uint8

const (
	// ShapeBucketClaimWon means this caller claimed and consumed recIdx;
	// marks the entry spent in the cursor bitset and advances headIdx.
	ShapeBucketClaimWon ShapeBucketClaimStatus = iota
	// ShapeBucketClaimWonKeepUnspent means this caller matched recIdx for a
	// non-consuming/repeatable read; returns won=true WITHOUT marking spentBits
	// so later callers may reuse the same recording.
	ShapeBucketClaimWonKeepUnspent
	// ShapeBucketClaimAlreadySpent means another caller or prior request already
	// spent recIdx globally; marks spent, advances cursor, and continues.
	ShapeBucketClaimAlreadySpent
	// ShapeBucketClaimSkipCaller means recIdx did not fit this caller's extra
	// predicate (e.g. unconsumable or transient error); leaves entry unspent
	// for other callers and continues scanning without advancing headIdx.
	ShapeBucketClaimSkipCaller
	// ShapeBucketClaimStop stops ClaimNextOrdered immediately without marking
	// recIdx spent.
	ShapeBucketClaimStop
)

// shapeBucketRankKey is a pure value key (zero pointers, zero raw live dates)
// for a Layer-2 date-ordered giant-bucket claim entry.
type shapeBucketRankKey struct {
	bucketSig          [32]byte
	liveDateHash       uint64
	liveDayUTC         int32
	appZoneKey         string
	loginHash          uint64
	curPause           int16
	hasCurPause        bool
	presentPauseOnly   bool
	excludeOut         bool
	rejectDateMismatch bool
}

type shapeBucketRankEntry struct {
	ordered      []uint32 // recIdxs sorted in (login -> DateZoneRank -> pause -> recIdx) order
	headIdx      atomic.Int64
	spentBits    []atomic.Uint64
	inFlightBits []atomic.Uint64
}

type shapeBucketRankCall struct {
	done  chan struct{}
	entry *shapeBucketRankEntry
}

func (idx *ShapeBucketIndex) buildRankEntryCandidates(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) []uint32 {
	type matchedRange struct {
		recIdxs []uint32
	}
	var ranges []matchedRange
	for p := 0; p < idx.NumSlots; p++ {
		if idx.posUnsafe[p] || idx.posIsDate[p] || p >= len(liveSlots) {
			continue
		}
		liveSl := liveSlots[p]
		safe, _ := isShapeBucketSlotSafe(liveSl, idx.UUIDSafeInView)
		if !safe {
			continue
		}
		h, ok := idx.canonicalQuerySlotHash(p, liveSl)
		if !ok {
			continue
		}
		pi := &idx.posIndexes[p]
		lo, hi := findHashRange(pi.hashes, h)
		if lo == hi {
			if len(idx.undecidedRecs) == 0 {
				return nil
			}
			return idx.filterVisibleRecs(idx.undecidedRecs, opts)
		}
		ranges = append(ranges, matchedRange{recIdxs: pi.recIdxs[lo:hi]})
	}

	var cur []uint32
	if len(ranges) == 0 {
		cur = make([]uint32, 0, idx.NumRecs)
		for i := 0; i < idx.NumRecs; i++ {
			if !idx.recMatchesOpts(uint32(i), opts) {
				continue
			}
			cur = append(cur, uint32(i))
		}
	} else {
		sort.Slice(ranges, func(i, j int) bool {
			return len(ranges[i].recIdxs) < len(ranges[j].recIdxs)
		})
		cur = ranges[0].recIdxs
		for ri := 1; ri < len(ranges) && len(cur) > 0; ri++ {
			cur = intersectSortedUint32(cur, ranges[ri].recIdxs)
		}
		if len(idx.undecidedRecs) > 0 {
			cur = unionSortedUint32(cur, idx.undecidedRecs)
		}
		if opts.ExcludeOutside || (opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0) {
			cur = idx.filterVisibleRecs(cur, opts)
		}
		cp := make([]uint32, len(cur))
		copy(cp, cur)
		cur = cp
	}
	liveDates := idx.parseLiveDates(liveSlots)
	cur = idx.filterDateMismatches(cur, liveDates, opts)
	idx.sortCandidatesInPlace(cur, liveDates, opts)
	return cur
}

func (idx *ShapeBucketIndex) getOrBuildRankEntry(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
) (*shapeBucketRankEntry, error) {
	liveDates := idx.parseLiveDates(liveSlots)
	ldHash, liveDay := liveDateDayDistanceHash(liveDates, opts.Now, opts.AppZone)
	curPause := int16(-1)
	if opts.HasCurPause && opts.CurPause >= math.MinInt16 && opts.CurPause <= math.MaxInt16 {
		curPause = int16(opts.CurPause)
	}
	rk := shapeBucketRankKey{
		bucketSig:          bucketSig,
		liveDateHash:       ldHash,
		liveDayUTC:         liveDay,
		appZoneKey:         appZoneValueKey(opts.AppZone, opts.Now),
		loginHash:          opts.LoginHash,
		curPause:           curPause,
		hasCurPause:        opts.HasCurPause,
		presentPauseOnly:   opts.PresentPauseOnly,
		excludeOut:         opts.ExcludeOutside,
		rejectDateMismatch: opts.RejectDateMismatch,
	}

	idx.rankMu.Lock()
	if e, ok := idx.rankEntries[rk]; ok {
		idx.rankMu.Unlock()
		return e, nil
	}
	if inFlight, ok := idx.rankInFlight[rk]; ok {
		idx.rankMu.Unlock()
		if opts.Stats != nil {
			opts.Stats.SingleflightWaits.Add(1)
		}
		if ctx != nil {
			select {
			case <-inFlight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			<-inFlight.done
		}
		return inFlight.entry, nil
	}
	call := &shapeBucketRankCall{done: make(chan struct{})}
	if idx.rankInFlight == nil {
		idx.rankInFlight = make(map[shapeBucketRankKey]*shapeBucketRankCall, 4)
	}
	idx.rankInFlight[rk] = call
	idx.rankMu.Unlock()

	published := false
	defer func() {
		if !published {
			idx.rankMu.Lock()
			if idx.rankInFlight[rk] == call {
				delete(idx.rankInFlight, rk)
			}
			idx.rankMu.Unlock()
			close(call.done)
		}
	}()

	// Rank outside every lock.
	if opts.Stats != nil {
		opts.Stats.RankPasses.Add(1)
	}
	ordered := idx.buildRankEntryCandidates(liveSlots, opts)
	words := (len(ordered) + 63) / 64
	entry := &shapeBucketRankEntry{
		ordered:      clipUint32(ordered),
		spentBits:    make([]atomic.Uint64, words),
		inFlightBits: make([]atomic.Uint64, words),
	}

	entryBytes := int64(len(entry.ordered))*4 + int64(len(entry.spentBits)+len(entry.inFlightBits))*8 + 64
	idx.rankMu.Lock()
	if idx.rankEntries == nil {
		idx.rankEntries = make(map[shapeBucketRankKey]*shapeBucketRankEntry, 4)
	}
	for len(idx.rankOrder) > 0 && (len(idx.rankOrder) >= shapeBucketMaxRankEntries || idx.rankBytes+entryBytes > shapeBucketMaxRankBytes) {
		evict := idx.rankOrder[0]
		idx.rankOrder = idx.rankOrder[1:]
		if old, ok := idx.rankEntries[evict]; ok {
			oldBytes := int64(len(old.ordered))*4 + int64(len(old.spentBits)+len(old.inFlightBits))*8 + 64
			idx.rankBytes -= oldBytes
			if idx.rankBytes < 0 {
				idx.rankBytes = 0
			}
			delete(idx.rankEntries, evict)
		}
	}
	idx.rankEntries[rk] = entry
	idx.rankOrder = append(idx.rankOrder, rk)
	idx.rankBytes += entryBytes
	call.entry = entry
	if idx.rankInFlight[rk] == call {
		delete(idx.rankInFlight, rk)
	}
	published = true
	idx.rankMu.Unlock()
	close(call.done)
	return entry, nil
}

// ClaimNextOrdered handles giant single buckets (e.g. 6,000 recordings
// differing only in date, or 200 concurrent callers claiming the recorded call
// with today's date, or 200 bare-receipt / between-tests data writes with a new
// UUID): ranks candidates ONCE via singleflight under a value-only key and
// hands each concurrent caller the next unused recording in O(1) amortized via
// lock-free spent/inFlight bitsets.
//
// Between-tests data writes should set opts.PresentPauseOnly = true (and/or
// check meta.PauseIdx == curPause in tryClaim, returning ShapeBucketClaimStop
// if outside the present pause) so writes never cross pauses. Repeatable reads
// that should not permanently burn spentBits may return
// ShapeBucketClaimWonKeepUnspent.
//
// isSpent is checked on recording name metadata BEFORE tryClaim loads or
// admits the mock from disk.
func (idx *ShapeBucketIndex) ClaimNextOrdered(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
	isSpent func(name string) bool,
	tryClaim func(recIdx uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error),
) (won bool, wonRecIdx uint32, err error) {
	if idx == nil || !idx.Complete || idx.Truncated || tryClaim == nil {
		return false, 0, nil
	}
	entry, err := idx.getOrBuildRankEntry(ctx, bucketSig, liveSlots, opts)
	if err != nil || entry == nil || len(entry.ordered) == 0 {
		return false, 0, err
	}

	n := len(entry.ordered)
	markSpent := func(pos int) {
		w := pos >> 6
		bit := uint64(1) << uint(pos&63)
		for {
			old := entry.spentBits[w].Load()
			if old&bit != 0 {
				break
			}
			if entry.spentBits[w].CompareAndSwap(old, old|bit) {
				break
			}
		}
		// Advance headIdx monotonically across contiguous spent prefix.
		for {
			h := int(entry.headIdx.Load())
			if h >= n {
				return
			}
			hw := h >> 6
			hbit := uint64(1) << uint(h&63)
			if entry.spentBits[hw].Load()&hbit == 0 {
				return
			}
			entry.headIdx.CompareAndSwap(int64(h), int64(h+1))
		}
	}

	tryAcquireInFlight := func(pos int) bool {
		w := pos >> 6
		bit := uint64(1) << uint(pos&63)
		for {
			old := entry.inFlightBits[w].Load()
			if old&bit != 0 {
				return false
			}
			if entry.inFlightBits[w].CompareAndSwap(old, old|bit) {
				return true
			}
		}
	}

	releaseInFlight := func(pos int) {
		w := pos >> 6
		bit := uint64(1) << uint(pos&63)
		for {
			old := entry.inFlightBits[w].Load()
			if old&bit == 0 {
				return
			}
			if entry.inFlightBits[w].CompareAndSwap(old, old&^bit) {
				return
			}
		}
	}

	for pass := 0; pass < 2; pass++ {
		start := int(entry.headIdx.Load())
		if start >= n {
			return false, 0, nil
		}
		sawInFlight := false
		for pos := start; pos < n; pos++ {
			if ctx != nil && ctx.Err() != nil {
				return false, 0, ctx.Err()
			}
			w := pos >> 6
			bit := uint64(1) << uint(pos&63)
			if entry.spentBits[w].Load()&bit != 0 {
				continue
			}
			if !tryAcquireInFlight(pos) {
				sawInFlight = true
				continue
			}
			// Re-check spent after acquiring inFlight.
			if entry.spentBits[w].Load()&bit != 0 {
				releaseInFlight(pos)
				continue
			}
			ri := entry.ordered[pos]
			name := idx.RecName(ri)
			if isSpent != nil && name != "" && isSpent(name) {
				markSpent(pos)
				releaseInFlight(pos)
				continue
			}
			status, cerr := tryClaim(ri, name, idx.recs[ri])
			if cerr != nil {
				releaseInFlight(pos)
				return false, 0, cerr
			}
			switch status {
			case ShapeBucketClaimWon:
				markSpent(pos)
				releaseInFlight(pos)
				return true, ri, nil
			case ShapeBucketClaimWonKeepUnspent:
				releaseInFlight(pos)
				return true, ri, nil
			case ShapeBucketClaimAlreadySpent:
				markSpent(pos)
				releaseInFlight(pos)
			case ShapeBucketClaimSkipCaller:
				releaseInFlight(pos)
			case ShapeBucketClaimStop:
				releaseInFlight(pos)
				return false, 0, nil
			}
		}
		if !sawInFlight {
			break
		}
	}
	return false, 0, nil
}
