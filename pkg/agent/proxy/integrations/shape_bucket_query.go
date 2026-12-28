package integrations

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

// ShapeBucketQueryOpts parameterizes one live lookup against ShapeBucketIndex.
type ShapeBucketQueryOpts struct {
	Now              time.Time
	AppZone          *time.Location
	LoginHash        uint64
	CurPause         int
	HasCurPause      bool
	PresentPauseOnly bool
	ExcludeOutside   bool
	// RejectDateMismatch drops candidates whose pre-parsed calendar date ranks
	// DateZoneRankMismatch (2) when all date slots parsed cleanly (!dateHasRaw).
	// Set true when the date slot is not user-noised and mismatched dates cannot
	// match; yields 0 disk loads on never-recorded dates in giant dated cohorts.
	RejectDateMismatch bool
	// DynamicOpts, when provided with RecordedAt set per candidate, is used
	// only for raw/embedded date fallback evaluation.
	BaseDynamicOpts dynamicval.Options
	Stats           *ShapeBucketStats
}

// ShapeBucketQueryResult describes the outcome of Query.
type ShapeBucketQueryResult struct {
	// NeverRecorded is true ONLY when idx.Complete && !idx.Truncated and at
	// least one safe non-date position proved zero matching visible recordings
	// (or zero visible recordings exist in this view). Zero disk loads needed.
	NeverRecorded bool
	// UseSlowPath is true when the index is incomplete/truncated/variable-arity
	// or every slot was unsafe and the caller must run its normal fallback.
	UseSlowPath bool
	// Candidates holds the matching recIdxs when narrowed to a small set (sorted
	// by login -> DateZoneRank -> pause -> recordedOrder when dates/order apply).
	Candidates []uint32
	// GiantBucket is true when matching candidates exceed shapeBucketSmallCandCutoff
	// (e.g., 6,000 recordings differing only in date); callers should use
	// ClaimNextOrdered so 200 callers share ONE ranking pass and O(1) claims.
	GiantBucket bool
	// BucketSig is the collision-free SHA-256 signature of the matched static
	// bucket for ClaimNextOrdered.
	BucketSig [32]byte
}

// canonicalQuerySlotHash aligns live slot case-folding with the cohort's
// built normalization on position p so Query and build never diverge.
func (idx *ShapeBucketIndex) canonicalQuerySlotHash(p int, liveSl ShapeBucketSlot) (uint64, bool) {
	if idx.posCaseInsensitive != nil && p < len(idx.posCaseInsensitive) && idx.posCaseInsensitive[p] {
		liveSl.CaseInsensitive = true
	} else if liveSl.CaseInsensitive && !liveSl.IsNullOrAbsent {
		// Cohort indexed position p case-sensitively, while live asks for
		// case-insensitive equivalence: skip position p rather than risking a
		// false refusal.
		return 0, false
	}
	return CanonicalShapeBucketHash(liveSl)
}

// Query narrows visible recordings in idx using safe non-date positions first
// (Condition a, b, c, f). If any safe non-date position has 0 matching visible
// recordings and idx.Complete && !idx.Truncated, returns NeverRecorded=true
// with zero disk loads and zero date evaluations.
func (idx *ShapeBucketIndex) Query(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) ShapeBucketQueryResult {
	if idx == nil || !idx.Complete || idx.Truncated || idx.HasVariableArity {
		return ShapeBucketQueryResult{UseSlowPath: true}
	}
	if idx.NumRecs == 0 {
		return ShapeBucketQueryResult{NeverRecorded: true}
	}
	if len(liveSlots) != idx.NumSlots {
		return ShapeBucketQueryResult{UseSlowPath: true}
	}

	type matchedRange struct {
		pos     int
		lo, hi  int
		recIdxs []uint32
	}
	var ranges []matchedRange
	sigH := sha256.New()
	var sigBuf [12]byte

	for p := 0; p < idx.NumSlots; p++ {
		if idx.posUnsafe[p] || idx.posIsDate[p] {
			continue
		}
		liveSl := liveSlots[p]
		// Apply the same Condition (a)/(b) safety check on the live slot so an
		// uncertain or dynamic live value never triggers a false refusal.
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
				return ShapeBucketQueryResult{NeverRecorded: true}
			}
			// Must still inspect undecided recordings (never falsely refuse).
			cands := idx.filterVisibleRecs(idx.undecidedRecs, opts)
			if len(cands) == 0 {
				return ShapeBucketQueryResult{NeverRecorded: true}
			}
			return idx.finalizeSmallCandidates(cands, liveSlots, opts)
		}
		ranges = append(ranges, matchedRange{
			pos:     p,
			lo:      lo,
			hi:      hi,
			recIdxs: pi.recIdxs[lo:hi],
		})
		binary.LittleEndian.PutUint32(sigBuf[0:4], uint32(p))
		binary.LittleEndian.PutUint64(sigBuf[4:12], h)
		_, _ = sigH.Write(sigBuf[:])
	}

	var bucketSig [32]byte
	if len(ranges) > 0 {
		copy(bucketSig[:], sigH.Sum(nil))
	}

	if len(ranges) == 0 {
		// All slots are dates or unsafe (e.g., 6,000 recordings differing only
		// in date). If small, score inline; if giant, route to ClaimNextOrdered.
		if idx.NumRecs > shapeBucketSmallCandCutoff {
			return ShapeBucketQueryResult{
				GiantBucket: true,
				BucketSig:   bucketSig,
			}
		}
		all := make([]uint32, 0, idx.NumRecs)
		for i := 0; i < idx.NumRecs; i++ {
			if !idx.recMatchesOpts(uint32(i), opts) {
				continue
			}
			all = append(all, uint32(i))
		}
		if len(all) == 0 {
			return ShapeBucketQueryResult{NeverRecorded: true}
		}
		return idx.finalizeSmallCandidates(all, liveSlots, opts)
	}

	// Intersect smallest posting list first.
	sort.Slice(ranges, func(i, j int) bool {
		return len(ranges[i].recIdxs) < len(ranges[j].recIdxs)
	})

	// Fast check: if the smallest posting list is already giant (> cutoff) and
	// there is only 1 range (no further narrowing), avoid copying 6,000 uint32s
	// per caller and hand off directly to ClaimNextOrdered.
	if len(ranges) == 1 && len(ranges[0].recIdxs)+len(idx.undecidedRecs) > shapeBucketSmallCandCutoff {
		return ShapeBucketQueryResult{
			GiantBucket: true,
			BucketSig:   bucketSig,
		}
	}

	cur := ranges[0].recIdxs
	for ri := 1; ri < len(ranges) && len(cur) > 0; ri++ {
		cur = intersectSortedUint32(cur, ranges[ri].recIdxs)
	}
	if len(idx.undecidedRecs) > 0 {
		cur = unionSortedUint32(cur, idx.undecidedRecs)
	}
	if opts.ExcludeOutside || (opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0) {
		cur = idx.filterVisibleRecs(cur, opts)
	}
	if len(cur) == 0 {
		return ShapeBucketQueryResult{NeverRecorded: true}
	}
	if len(cur) > shapeBucketSmallCandCutoff {
		return ShapeBucketQueryResult{
			GiantBucket: true,
			BucketSig:   bucketSig,
		}
	}
	// Copy out before sorting in place so we never mutate pi.recIdxs.
	out := make([]uint32, len(cur))
	copy(out, cur)
	res := idx.finalizeSmallCandidates(out, liveSlots, opts)
	res.BucketSig = bucketSig
	return res
}

func (idx *ShapeBucketIndex) recMatchesOpts(ri uint32, opts ShapeBucketQueryOpts) bool {
	if int(ri) >= len(idx.recs) {
		return false
	}
	r := idx.recs[ri]
	if opts.ExcludeOutside && r.Flags&ShapeBucketRecOutside != 0 {
		return false
	}
	if opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0 && int(r.PauseIdx) != opts.CurPause {
		return false
	}
	return true
}

func (idx *ShapeBucketIndex) filterVisibleRecs(in []uint32, opts ShapeBucketQueryOpts) []uint32 {
	if !opts.ExcludeOutside && (!opts.PresentPauseOnly || !opts.HasCurPause || opts.CurPause < 0) {
		return in
	}
	var out []uint32
	for _, ri := range in {
		if idx.recMatchesOpts(ri, opts) {
			out = append(out, ri)
		}
	}
	return out
}

func (idx *ShapeBucketIndex) canRejectDateMismatch() bool {
	if len(idx.dateSlots) == 0 {
		return false
	}
	for _, raw := range idx.dateHasRaw {
		if raw {
			return false
		}
	}
	return true
}

func (idx *ShapeBucketIndex) filterDateMismatches(cands []uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts) []uint32 {
	if !opts.RejectDateMismatch || len(liveDates) == 0 || opts.Now.IsZero() || !idx.canRejectDateMismatch() {
		return cands
	}
	kept := make([]uint32, 0, len(cands))
	for _, ri := range cands {
		if idx.candidateDateZoneRank(ri, liveDates, opts) < dynamicval.DateZoneRankMismatch {
			kept = append(kept, ri)
		}
	}
	return kept
}

func (idx *ShapeBucketIndex) finalizeSmallCandidates(cands []uint32, liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) ShapeBucketQueryResult {
	liveDates := idx.parseLiveDates(liveSlots)
	cands = idx.filterDateMismatches(cands, liveDates, opts)
	if len(cands) == 0 {
		return ShapeBucketQueryResult{NeverRecorded: true}
	}
	if len(cands) <= 1 {
		return ShapeBucketQueryResult{Candidates: cands}
	}
	idx.sortCandidatesInPlace(cands, liveDates, opts)
	return ShapeBucketQueryResult{Candidates: cands}
}

func (idx *ShapeBucketIndex) parseLiveDates(liveSlots []ShapeBucketSlot) []ShapeBucketParsedDate {
	if len(idx.dateSlots) == 0 {
		return nil
	}
	out := make([]ShapeBucketParsedDate, len(idx.dateSlots))
	for p, ord := range idx.datePosOrdinals {
		if ord < 0 || p >= len(liveSlots) {
			continue
		}
		out[ord] = ParseShapeBucketDate(liveSlots[p].Value, idx.baseUnixSec)
	}
	return out
}

// candidateDateZoneRank returns the worst ClockDateZoneRank across all date
// slots for recIdx using pre-parsed 12-byte dates.
func (idx *ShapeBucketIndex) candidateDateZoneRank(recIdx uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts) uint8 {
	if len(liveDates) == 0 || opts.Now.IsZero() {
		return dynamicval.DateZoneRankKnownZone
	}
	recAt := idx.RecRecordedAt(recIdx)
	if recAt.IsZero() {
		return dynamicval.DateZoneRankKnownZone
	}
	worst := uint8(dynamicval.DateZoneRankKnownZone)
	for ord, liveD := range liveDates {
		if liveD.Kind != shapeDateKindDay {
			continue
		}
		if ord >= len(idx.dateSlots) || int(recIdx) >= len(idx.dateSlots[ord]) {
			continue
		}
		recD := idx.dateSlots[ord][recIdx]
		if recD.Kind != shapeDateKindDay {
			continue
		}
		if r := ClockDateZoneRankParsed(recD, liveD, recAt, opts.Now, opts.AppZone); r > worst {
			worst = r
			if worst >= dynamicval.DateZoneRankMismatch {
				return worst
			}
		}
	}
	return worst
}

func (idx *ShapeBucketIndex) loginTierOf(recIdx uint32, liveLogin uint64) uint8 {
	if liveLogin == 0 || int(recIdx) >= len(idx.recs) {
		return 0
	}
	recLogin := idx.recs[recIdx].LoginHash
	if recLogin == liveLogin {
		return 0
	}
	if recLogin == 0 {
		return 1
	}
	return 2
}

func (idx *ShapeBucketIndex) pauseTierOf(recIdx uint32, opts ShapeBucketQueryOpts) uint8 {
	if !opts.HasCurPause || opts.CurPause < 0 || int(recIdx) >= len(idx.recs) {
		return 0
	}
	rp := int(idx.recs[recIdx].PauseIdx)
	if rp == opts.CurPause {
		return 0
	}
	return 1
}

// sortCandidatesInPlace orders candidates strictly by:
//  1. login tier (same known > unknown > other known -- login before zone!)
//  2. ClockDateZoneRank (known zone 0 > other offset 1 > mismatch 2)
//  3. present pause first
//  4. recorded order (recIdx)
func (idx *ShapeBucketIndex) sortCandidatesInPlace(cands []uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts) {
	if len(cands) <= 1 {
		return
	}
	type scored struct {
		recIdx uint32
		key    uint64
	}
	buf := make([]scored, len(cands))
	for i, ri := range cands {
		lt := uint64(idx.loginTierOf(ri, opts.LoginHash))
		dz := uint64(idx.candidateDateZoneRank(ri, liveDates, opts))
		pt := uint64(idx.pauseTierOf(ri, opts))
		// Pack (loginTier:2 | dateZoneRank:2 | pauseTier:1 | recIdx:32) into uint64.
		buf[i] = scored{
			recIdx: ri,
			key:    (lt << 36) | (dz << 34) | (pt << 33) | uint64(ri),
		}
	}
	sort.Slice(buf, func(i, j int) bool {
		return buf[i].key < buf[j].key
	})
	for i := range buf {
		cands[i] = buf[i].recIdx
	}
}

func liveDateDayDistanceHash(liveDates []ShapeBucketParsedDate, now time.Time, appZone *time.Location) (uint64, int32) {
	nowDay := int32(0)
	utcDay := int32(0)
	if !now.IsZero() {
		nowDay = dayEpochInLoc(now, appZone)
		utcDay = utcDayEpoch(now)
	}
	h := sha256.New()
	var buf [12]byte
	for _, ld := range liveDates {
		buf[0] = ld.Kind
		buf[1] = ld.FormatTag
		binary.LittleEndian.PutUint16(buf[2:4], uint16(ld.TZOffsetM))
		dayDist := ld.DayEpoch - nowDay
		binary.LittleEndian.PutUint32(buf[4:8], uint32(dayDist))
		binary.LittleEndian.PutUint32(buf[8:12], uint32(utcDay))
		_, _ = h.Write(buf[:])
	}
	sum := h.Sum(nil)
	return binary.LittleEndian.Uint64(sum[:8]), nowDay
}

func appZoneValueKey(loc *time.Location, now time.Time) string {
	if loc == nil {
		return ""
	}
	ref := now
	if ref.IsZero() {
		ref = time.Unix(0, 0).UTC()
	}
	name, off := ref.In(loc).Zone()
	return fmt.Sprintf("%s|%s|%d", loc.String(), name, off)
}

// ProbeDateDayRange returns the recIdxs in date slot p whose pre-parsed
// DayEpoch lies in [minDay, maxDay] inclusive (binary search, O(log N)).
// Useful when callers want to probe only liveDay - clockShift +- 1 on an
// all-date-only cohort.
func (idx *ShapeBucketIndex) ProbeDateDayRange(slotPos int, minDay, maxDay int32) []uint32 {
	if idx == nil || slotPos < 0 || slotPos >= len(idx.datePosOrdinals) || minDay > maxDay {
		return nil
	}
	ord := idx.datePosOrdinals[slotPos]
	if ord < 0 || ord >= len(idx.dateDayIndexes) {
		return nil
	}
	di := &idx.dateDayIndexes[ord]
	lo := sort.Search(len(di.dayEpochs), func(i int) bool { return di.dayEpochs[i] >= minDay })
	hi := sort.Search(len(di.dayEpochs), func(i int) bool { return di.dayEpochs[i] > maxDay })
	if lo >= hi {
		return nil
	}
	out := make([]uint32, hi-lo)
	copy(out, di.recIdxs[lo:hi])
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func findHashRange(hashes []uint64, target uint64) (lo, hi int) {
	lo = sort.Search(len(hashes), func(i int) bool { return hashes[i] >= target })
	if lo >= len(hashes) || hashes[lo] != target {
		return lo, lo
	}
	hi = lo + 1
	for hi < len(hashes) && hashes[hi] == target {
		hi++
	}
	return lo, hi
}

func intersectSortedUint32(a, b []uint32) []uint32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make([]uint32, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return out
}

func unionSortedUint32(a, b []uint32) []uint32 {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]uint32, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			out = append(out, a[i])
			i++
		} else {
			out = append(out, b[j])
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}
