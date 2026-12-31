package integrations

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

const (
	shapeBucketRankBuildMaxRetries = 3
	shapeBucketDateQuarterSeconds  = 900
	shapeBucketPartitionMaxBytes   = 256 << 10
	shapeBucketRankPlanMaxEntries  = 16
	shapeBucketRankPlanMaxBytes    = 256 << 10
	shapeBucketPrefMaxTries        = 256
)

var (
	errShapeBucketRankBuildFailed = errors.New("shape bucket rank build failed")
	errShapeBucketNotUsable       = errors.New("shape bucket partition not usable")
)

// ShapeBucketClaimStatus reports the outcome of a caller's tryClaim callback
// in ClaimNextOrdered and ClaimNextOrderedDetailed.
//
// Authoritative store-claim contract:
//   - Return ShapeBucketClaimWon ONLY AFTER the store's authoritative claim or
//     consumption mark has succeeded. Never return Won before the store claim.
//   - Return ShapeBucketClaimAlreadySpent ONLY for a final authoritative spent
//     state in the store. For a transient claim in progress by another caller,
//     return ShapeBucketClaimSkipCaller so the recording is not permanently
//     marked spent.
//   - Index-wide spent marks are an O(1) hint reconciled against isSpent: when
//     a previously claimed recording is given back by the store (e.g. a
//     repeated test, ReleaseExactTest, or store rollback), callers supplying
//     isSpent automatically see the recording as available again in recorded
//     order without requiring ReleaseClaimed. Callers without isSpent may still
//     call idx.ReleaseClaimed(recIdx).
type ShapeBucketClaimStatus uint8

const (
	// ShapeBucketClaimWon means this caller authoritatively claimed and consumed
	// recIdx in the store; marks recIdx spent in the index-wide spent bitset.
	ShapeBucketClaimWon ShapeBucketClaimStatus = iota
	// ShapeBucketClaimWonKeepUnspent means this caller matched recIdx for a
	// non-consuming or repeatable read; returns won=true WITHOUT marking recIdx
	// spent so concurrent and later callers may reuse the same recording.
	ShapeBucketClaimWonKeepUnspent
	// ShapeBucketClaimAlreadySpent means another caller or prior request already
	// spent recIdx authoritatively in the store; marks recIdx spent and continues.
	ShapeBucketClaimAlreadySpent
	// ShapeBucketClaimSkipCaller means recIdx did not fit this caller's extra
	// predicate (or was transiently held in the store); leaves recIdx unspent for
	// other callers and continues scanning.
	ShapeBucketClaimSkipCaller
	// ShapeBucketClaimStop stops scanning immediately without marking recIdx spent.
	ShapeBucketClaimStop
	// ShapeBucketClaimRefusedByGate means a shape-wide gate decision (such as
	// MayServeWithReason reporting shapeWideRefusal=true) proved that no
	// visible recording anywhere in this shape can serve the live request.
	// Stops scanning immediately (1 check, never 64-skip WindowEnded, no
	// waiting on in-flight items) without marking recIdx spent and returns
	// ShapeBucketClaimOutcomeRefused.
	ShapeBucketClaimRefusedByGate
)

// ShapeBucketClaimOutcome distinguishes every terminal result of
// ClaimNextOrderedDetailed so callers never conflate "busy", "all spent",
// "stopped", "skipped", "refused", and "not usable" with "never recorded".
type ShapeBucketClaimOutcome uint8

const (
	ShapeBucketClaimOutcomeWon ShapeBucketClaimOutcome = iota
	ShapeBucketClaimOutcomeNoCandidates
	ShapeBucketClaimOutcomeAllSpent
	ShapeBucketClaimOutcomeStopped
	ShapeBucketClaimOutcomeBusy
	ShapeBucketClaimOutcomeSkippedAll
	ShapeBucketClaimOutcomeNotUsable
	// ShapeBucketClaimOutcomeWindowEnded means ClaimOpts.MaxLooks distinct
	// unused recordings were evaluated by tryClaim without winning (after
	// waiting on and re-checking any recordings passed over only because
	// another caller held them in-flight). WindowEnded is never "never recorded".
	ShapeBucketClaimOutcomeWindowEnded
	// ShapeBucketClaimOutcomeRefused means tryClaim returned
	// ShapeBucketClaimRefusedByGate on a shape-wide gate decision and no exact
	// preference-tier candidate matched. Callers should treat Refused as an
	// authoritative gate refusal for this shape rather than WindowEnded.
	ShapeBucketClaimOutcomeRefused
)

// ShapeBucketClaimOpts configures ClaimNextOrderedDetailed behavior.
type ShapeBucketClaimOpts struct {
	// RepeatableRead marks a read call that may share/repeat recordings across
	// concurrent callers. When true, ClaimNextOrderedDetailed takes NO in-flight
	// exclusivity and never marks winning recordings spent so concurrent callers
	// of the same repeatable read all evaluate and receive the best-ranked
	// recording. When isSpent is also supplied, already-spent entries discovered
	// via isSpent or ShapeBucketClaimAlreadySpent are cached in spentBits so
	// repeated calls start at cached firstUnspentPos; when isSpent is nil, spent
	// marks are ignored.
	RepeatableRead bool
	// MaxLooks bounds the number of distinct unused recordings passed to
	// tryClaim in one call (for example, 64 for a sliding window cap).
	// Recordings already spent or temporarily held in-flight by another caller
	// do not count toward MaxLooks. When MaxLooks is reached without winning,
	// any passed-over in-flight recordings are waited on and re-checked before
	// returning ShapeBucketClaimOutcomeWindowEnded. Zero or negative means
	// unlimited.
	MaxLooks int
}

// ShapeBucketClaimResult holds the structured outcome of
// ClaimNextOrderedDetailed.
type ShapeBucketClaimResult struct {
	Won     bool
	RecIdx  uint32
	Outcome ShapeBucketClaimOutcome
}

// shapeBucketRankKey is a pure value key (zero pointers) used inside
// idx.rankEntries for the index-wide claim state sentinel, static bucket
// partitions, and compact ranked date plans.
type shapeBucketRankKey struct {
	kind             uint8 // 0=rankPlan, 1=indexState, 2=bucketPartition
	bucketSig        [32]byte
	liveDateHash     uint64
	liveDayUTC       int32
	nowQuarter       int64
	appZoneKey       string
	loginHash        uint64
	curPause         int32
	hasCurPause      bool
	presentPauseOnly bool
	excludeOut       bool
}

const (
	shapeBucketRankKeyPlan      uint8 = 0
	shapeBucketRankKeyState     uint8 = 1
	shapeBucketRankKeyPartition uint8 = 2
)

// shapeBucketIndexClaimState holds the SINGLE index-wide spent and in-flight
// bitsets (indexed by recIdx) plus a broadcast wakeup signal. Keeping spent
// state once per index ensures that rank-plan evictions or multiple rank keys
// never lose spent marks or hand out a consumed recording twice.
type shapeBucketIndexClaimState struct {
	spentBits    []atomic.Uint64
	inFlightBits []atomic.Uint64

	scopeMu      sync.Mutex
	hasScope     bool
	lastScopeKey string
	lastScopePtr atomic.Pointer[string]

	waitMu sync.Mutex
	waitCh chan struct{}
}

func newShapeBucketIndexClaimState(numRecs int) *shapeBucketIndexClaimState {
	words := (numRecs + 63) / 64
	return &shapeBucketIndexClaimState{
		spentBits:    make([]atomic.Uint64, words),
		inFlightBits: make([]atomic.Uint64, words),
		waitCh:       make(chan struct{}),
	}
}

func (st *shapeBucketIndexClaimState) isSpent(ri uint32) bool {
	w := int(ri >> 6)
	if w >= len(st.spentBits) {
		return false
	}
	bit := uint64(1) << uint(ri&63)
	return st.spentBits[w].Load()&bit != 0
}

func (st *shapeBucketIndexClaimState) markSpent(ri uint32) {
	w := int(ri >> 6)
	if w >= len(st.spentBits) {
		return
	}
	bit := uint64(1) << uint(ri&63)
	for {
		old := st.spentBits[w].Load()
		if old&bit != 0 {
			return
		}
		if st.spentBits[w].CompareAndSwap(old, old|bit) {
			return
		}
	}
}

func (st *shapeBucketIndexClaimState) clearSpent(ri uint32) {
	w := int(ri >> 6)
	if w >= len(st.spentBits) {
		return
	}
	bit := uint64(1) << uint(ri&63)
	for {
		old := st.spentBits[w].Load()
		if old&bit == 0 {
			return
		}
		if st.spentBits[w].CompareAndSwap(old, old&^bit) {
			return
		}
	}
}

func (st *shapeBucketIndexClaimState) clearAllSpent() {
	for i := range st.spentBits {
		st.spentBits[i].Store(0)
	}
}

func (st *shapeBucketIndexClaimState) tryAcquireInFlight(ri uint32) bool {
	w := int(ri >> 6)
	if w >= len(st.inFlightBits) {
		return false
	}
	bit := uint64(1) << uint(ri&63)
	for {
		old := st.inFlightBits[w].Load()
		if old&bit != 0 {
			return false
		}
		if st.inFlightBits[w].CompareAndSwap(old, old|bit) {
			return true
		}
	}
}

func (st *shapeBucketIndexClaimState) releaseInFlight(ri uint32) {
	w := int(ri >> 6)
	if w >= len(st.inFlightBits) {
		return
	}
	bit := uint64(1) << uint(ri&63)
	for {
		old := st.inFlightBits[w].Load()
		if old&bit == 0 {
			return
		}
		if st.inFlightBits[w].CompareAndSwap(old, old&^bit) {
			st.notifyWaiters()
			return
		}
	}
}

func (st *shapeBucketIndexClaimState) waitSignal() <-chan struct{} {
	st.waitMu.Lock()
	ch := st.waitCh
	st.waitMu.Unlock()
	return ch
}

func (st *shapeBucketIndexClaimState) notifyWaiters() {
	st.waitMu.Lock()
	old := st.waitCh
	st.waitCh = make(chan struct{})
	st.waitMu.Unlock()
	close(old)
}

// shapeBucketDateProfile represents one distinct (recorded date tuple,
// recording clock 15-minute bucket) group inside a static bucket partition.
// Date zone ranking evaluates ClockDateZoneRank ONCE per distinct profile
// instead of once per recording and caller.
type shapeBucketDateProfile struct {
	dates        []ShapeBucketParsedDate
	recAtSample  time.Time
	recAtQuarter int64
	hasRecAt     bool
}

// shapeBucketLeafGroup holds all recordings in one static bucket that share the
// same (loginHash, dateProfileIdx, pauseIdx, isOutside) tuple, in ascending
// recorded order (recIdx).
//
// minUnspent packs (releaseEpoch uint32 << 32) | uint64(prefixPos uint32) so
// ReleaseClaimed increments releaseEpoch and resets prefixPos to 0 atomically,
// preventing a stale-CAS ABA race in firstUnspentPos from skipping a released
// recording.
type shapeBucketLeafGroup struct {
	loginHash      uint64
	dateProfileIdx int32
	pauseIdx       int32
	isOutside      bool
	recIdxs        []uint32
	minUnspent     atomic.Uint64
}

func (lg *shapeBucketLeafGroup) resetMinUnspentEpoch() {
	for {
		cur := lg.minUnspent.Load()
		nextEpoch := (cur >> 32) + 1
		if lg.minUnspent.CompareAndSwap(cur, nextEpoch<<32) {
			return
		}
	}
}

func (lg *shapeBucketLeafGroup) firstUnspentPos(st *shapeBucketIndexClaimState) int {
	n := len(lg.recIdxs)
	raw := lg.minUnspent.Load()
	epoch := raw >> 32
	start := int(uint32(raw))
	if start >= n {
		return n
	}
	pos := start
	for pos < n && st.isSpent(lg.recIdxs[pos]) {
		pos++
	}
	if pos > start {
		for {
			cur := lg.minUnspent.Load()
			// Stop immediately if ReleaseClaimed bumped the release epoch.
			if cur>>32 != epoch {
				break
			}
			curPos := int(uint32(cur))
			if curPos >= pos {
				break
			}
			if lg.minUnspent.CompareAndSwap(cur, (epoch<<32)|uint64(uint32(pos))) {
				break
			}
		}
	}
	return pos
}

// shapeBucketPrefProjection projects a cached unclear-value hit set onto
// part.leaves once per (partition, unclear-value key). Each leaf with preferred
// recordings gets its own shapeBucketLeafGroup in ascending recIdx order with
// an atomic minUnspent cursor rewound alongside part.leaves.
type shapeBucketPrefProjection struct {
	byLeaf map[int32]*shapeBucketLeafGroup
}

const shapeBucketPrefCacheMax = 256

// shapeBucketPartition is built ONCE per bucketSig (independent of live date,
// replay clock, app zone, login, or current pause). Every recording in the
// bucket appears in exactly one leaf group.
type shapeBucketPartition struct {
	dateProfiles []shapeBucketDateProfile
	leaves       []shapeBucketLeafGroup
	byLogin      map[uint64][]int
	unknownLogin []int
	otherLogins  []int
	estBytes     int64

	prefMu    sync.RWMutex
	recToLeaf []int32
	prefCache map[[32]byte]*shapeBucketPrefProjection
}

func (p *shapeBucketPartition) getOrBuildPrefProjection(
	numRecs int,
	key [32]byte,
	hitSlices [][]uint32,
) *shapeBucketPrefProjection {
	if p == nil || len(p.leaves) == 0 || len(hitSlices) == 0 {
		return nil
	}
	p.prefMu.RLock()
	if p.prefCache != nil {
		if proj, ok := p.prefCache[key]; ok {
			p.prefMu.RUnlock()
			return proj
		}
	}
	p.prefMu.RUnlock()

	rawPref := intersectPrefHitSlices(hitSlices)
	if len(rawPref) == 0 {
		return nil
	}

	p.prefMu.Lock()
	defer p.prefMu.Unlock()
	if p.prefCache != nil {
		if proj, ok := p.prefCache[key]; ok {
			return proj
		}
	}
	if p.recToLeaf == nil && numRecs > 0 {
		rtl := make([]int32, numRecs)
		for i := range rtl {
			rtl[i] = -1
		}
		for li := range p.leaves {
			for _, ri := range p.leaves[li].recIdxs {
				if int(ri) < len(rtl) {
					rtl[ri] = int32(li)
				}
			}
		}
		p.recToLeaf = rtl
	}
	tmp := make(map[int32][]uint32, 4)
	for _, ri := range rawPref {
		if int(ri) < len(p.recToLeaf) {
			if li := p.recToLeaf[ri]; li >= 0 {
				tmp[li] = append(tmp[li], ri)
			}
		}
	}
	if len(tmp) == 0 {
		// Cache empty hit only when cache has room so repeated misses stay O(1).
		if p.prefCache == nil {
			p.prefCache = make(map[[32]byte]*shapeBucketPrefProjection, 8)
		}
		if len(p.prefCache) < shapeBucketPrefCacheMax {
			p.prefCache[key] = nil
		}
		return nil
	}
	byLeaf := make(map[int32]*shapeBucketLeafGroup, len(tmp))
	for li, recs := range tmp {
		byLeaf[li] = &shapeBucketLeafGroup{recIdxs: clipUint32(recs)}
	}
	proj := &shapeBucketPrefProjection{byLeaf: byLeaf}
	if p.prefCache == nil {
		p.prefCache = make(map[[32]byte]*shapeBucketPrefProjection, 8)
	}
	if len(p.prefCache) >= shapeBucketPrefCacheMax {
		if len(rawPref) > 16 {
			clear(p.prefCache)
			p.prefCache[key] = proj
		}
		return proj
	}
	p.prefCache[key] = proj
	return proj
}

func (p *shapeBucketPartition) rewindAllPrefLeaves() {
	if p == nil {
		return
	}
	p.prefMu.RLock()
	for _, proj := range p.prefCache {
		if proj == nil {
			continue
		}
		for _, lg := range proj.byLeaf {
			lg.resetMinUnspentEpoch()
		}
	}
	p.prefMu.RUnlock()
}

func collectPrefLeaves(proj *shapeBucketPrefProjection, tierLeaves []shapeBucketRankedLeaf) []*shapeBucketLeafGroup {
	if proj == nil || len(proj.byLeaf) == 0 || len(tierLeaves) == 0 {
		return nil
	}
	var out []*shapeBucketLeafGroup
	for _, rl := range tierLeaves {
		if lg := proj.byLeaf[rl.leafIdx]; lg != nil && len(lg.recIdxs) > 0 {
			out = append(out, lg)
		}
	}
	return out
}

type shapeBucketRankedLeaf struct {
	leafIdx int32
	tierKey uint16 // packed (loginTier:2 | dateZoneRank:2 | pauseTier:1 | nonEqualDates:4)
}

// shapeBucketRankEntry is stored in idx.rankEntries. Depending on the key kind
// it holds either the index-wide claim state, a static bucket partition, or a
// compact ranked leaf plan.
type shapeBucketRankEntry struct {
	state       *shapeBucketIndexClaimState
	partition   *shapeBucketPartition
	rankedLeafs []shapeBucketRankedLeaf
	estBytes    int64
}

type shapeBucketRankCall struct {
	done  chan struct{}
	entry *shapeBucketRankEntry
	err   error
}

// shapeBucketDateRankEvalCount is incremented each time distinct-date ranking
// invokes ClockDateZoneRankParsed. Exposed to same-package tests to verify
// O(distinct dates) evaluation rather than O(recordings * callers).
var shapeBucketDateRankEvalCount atomic.Int64

func (idx *ShapeBucketIndex) currentScopeKey() (string, bool) {
	if idx == nil {
		return "", false
	}
	idx.storeMu.Lock()
	st := idx.store
	idx.storeMu.Unlock()
	if st == nil {
		return "", false
	}
	return st.currentScopeKey()
}

// syncClaimStateScope binds idx's index-wide spent marks to the current test
// view (DynamicScopeKey). When the test view changes, it clears all stale spent
// marks and rewinds every cached partition leaf ONCE so recordings freed in a
// new test are offered immediately even on early Stop/MaxLooks, while repeated
// claims inside the same test view take a lock-free fast path.
func (idx *ShapeBucketIndex) syncClaimStateScope(st *shapeBucketIndexClaimState) {
	if idx == nil || st == nil {
		return
	}
	scopeKey, hasReader := idx.currentScopeKey()
	if !hasReader {
		return
	}
	if p := st.lastScopePtr.Load(); p != nil && *p == scopeKey {
		return
	}
	st.scopeMu.Lock()
	if !st.hasScope {
		st.hasScope = true
		st.lastScopeKey = scopeKey
		sk := scopeKey
		st.lastScopePtr.Store(&sk)
		st.scopeMu.Unlock()
		return
	}
	if st.lastScopeKey == scopeKey {
		st.scopeMu.Unlock()
		return
	}
	st.lastScopeKey = scopeKey
	st.clearAllSpent()
	idx.rewindAllCachedPartitions()
	sk := scopeKey
	st.lastScopePtr.Store(&sk)
	st.scopeMu.Unlock()
	st.notifyWaiters()
}

func (idx *ShapeBucketIndex) getOrInitClaimState() *shapeBucketIndexClaimState {
	rk := shapeBucketRankKey{kind: shapeBucketRankKeyState}
	idx.rankMu.Lock()
	if idx.rankEntries != nil {
		if e, ok := idx.rankEntries[rk]; ok && e != nil && e.state != nil {
			idx.rankMu.Unlock()
			return e.state
		}
	} else {
		idx.rankEntries = make(map[shapeBucketRankKey]*shapeBucketRankEntry, 8)
	}
	st := newShapeBucketIndexClaimState(idx.NumRecs)
	idx.rankEntries[rk] = &shapeBucketRankEntry{state: st}
	idx.rankMu.Unlock()
	return st
}

// rewindAllCachedPartitions atomically resets minUnspent across every leaf and
// cached preference projection of every partition cached on idx so no freed
// recording can remain stranded behind a sibling partition's cached prefix.
func (idx *ShapeBucketIndex) rewindAllCachedPartitions() {
	idx.rankMu.Lock()
	for rk, e := range idx.rankEntries {
		if rk.kind != shapeBucketRankKeyPartition || e == nil || e.partition == nil {
			continue
		}
		for i := range e.partition.leaves {
			e.partition.leaves[i].resetMinUnspentEpoch()
		}
		e.partition.rewindAllPrefLeaves()
	}
	idx.rankMu.Unlock()
}

// clearSpentAndRewind clears recIdx's index-wide spent bit and rewinds every
// cached partition leaf and cached preference projection leaf on idx so recIdx
// can never remain stranded behind a cached minUnspent prefix in any partition.
func (idx *ShapeBucketIndex) clearSpentAndRewind(
	st *shapeBucketIndexClaimState,
	recIdx uint32,
) {
	if st == nil {
		return
	}
	st.clearSpent(recIdx)
	idx.rewindAllCachedPartitions()
}

// ReleaseClaimed clears recIdx's spent mark in idx's index-wide claim state,
// rewinds cached leaf prefixes so recIdx can be offered again, and wakes any
// waiting callers. Call this if the store later gives back a claimed recording
// (for example on request-send cut-off or claim rollback).
func (idx *ShapeBucketIndex) ReleaseClaimed(recIdx uint32) {
	if idx == nil || int(recIdx) >= idx.NumRecs {
		return
	}
	st := idx.getOrInitClaimState()
	idx.clearSpentAndRewind(st, recIdx)
	st.notifyWaiters()
}

func (idx *ShapeBucketIndex) narrowBucketCandidates(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) ([]uint32, bool) {
	resolved := idx.resolveWholeSetCandidates(liveSlots, opts)
	if resolved.uuidDroppedForSize {
		return nil, true
	}
	if resolved.wholeSetEmpty {
		return nil, false
	}
	if resolved.allRecs {
		out := make([]uint32, idx.NumRecs)
		for i := 0; i < idx.NumRecs; i++ {
			out[i] = uint32(i)
		}
		return out, false
	}
	out := make([]uint32, len(resolved.cands))
	copy(out, resolved.cands)
	return out, false
}

func (idx *ShapeBucketIndex) buildBucketPartition(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) (*shapeBucketPartition, bool) {
	cands, notUsable := idx.narrowBucketCandidates(liveSlots, opts)
	if notUsable {
		return nil, true
	}
	part := &shapeBucketPartition{}
	if len(cands) == 0 {
		return part, false
	}

	numDateSlots := len(idx.dateSlots)

	type singleDateKey struct {
		hasRecAt     bool
		recAtQuarter int64
		kind         uint8
		fmtTag       uint8
		dayEpoch     int32
	}
	var singleDateMap map[singleDateKey]int32
	var multiDateMap map[[32]byte]int32
	if numDateSlots == 1 {
		singleDateMap = make(map[singleDateKey]int32, 16)
	} else if numDateSlots > 1 {
		multiDateMap = make(map[[32]byte]int32, 16)
	} else {
		part.dateProfiles = []shapeBucketDateProfile{{}}
	}

	type leafKey struct {
		loginHash      uint64
		dateProfileIdx int32
		pauseIdx       int32
		isOutside      bool
	}
	leafMap := make(map[leafKey]int, 16)

	var hashBuf []byte
	if numDateSlots > 1 {
		hashBuf = make([]byte, 9+numDateSlots*6)
	}

	for _, ri := range cands {
		if int(ri) >= len(idx.recs) {
			continue
		}
		meta := idx.recs[ri]

		dpIdx := int32(0)
		if numDateSlots > 0 {
			recAt := idx.RecRecordedAt(ri)
			hasRecAt := !recAt.IsZero()
			recQ := int64(0)
			if hasRecAt {
				recQ = recAt.UTC().Unix() / shapeBucketDateQuarterSeconds
			}
			if numDateSlots == 1 {
				var rd ShapeBucketParsedDate
				if int(ri) < len(idx.dateSlots[0]) {
					rd = idx.dateSlots[0][ri]
				}
				dk := singleDateKey{
					hasRecAt:     hasRecAt,
					recAtQuarter: recQ,
					kind:         rd.Kind,
					fmtTag:       rd.FormatTag,
					dayEpoch:     rd.DayEpoch,
				}
				if existing, ok := singleDateMap[dk]; ok {
					dpIdx = existing
				} else {
					dpIdx = int32(len(part.dateProfiles))
					singleDateMap[dk] = dpIdx
					part.dateProfiles = append(part.dateProfiles, shapeBucketDateProfile{
						dates:        []ShapeBucketParsedDate{rd},
						recAtSample:  recAt,
						recAtQuarter: recQ,
						hasRecAt:     hasRecAt,
					})
				}
			} else {
				if hasRecAt {
					hashBuf[0] = 1
				} else {
					hashBuf[0] = 0
				}
				binary.LittleEndian.PutUint64(hashBuf[1:9], uint64(recQ))
				off := 9
				for ord := 0; ord < numDateSlots; ord++ {
					var rd ShapeBucketParsedDate
					if int(ri) < len(idx.dateSlots[ord]) {
						rd = idx.dateSlots[ord][ri]
					}
					hashBuf[off] = rd.Kind
					hashBuf[off+1] = rd.FormatTag
					binary.LittleEndian.PutUint32(hashBuf[off+2:off+6], uint32(rd.DayEpoch))
					off += 6
				}
				sum := sha256.Sum256(hashBuf)
				if existing, ok := multiDateMap[sum]; ok {
					dpIdx = existing
				} else {
					dpIdx = int32(len(part.dateProfiles))
					multiDateMap[sum] = dpIdx
					ds := make([]ShapeBucketParsedDate, numDateSlots)
					for ord := 0; ord < numDateSlots; ord++ {
						if int(ri) < len(idx.dateSlots[ord]) {
							ds[ord] = idx.dateSlots[ord][ri]
						}
					}
					part.dateProfiles = append(part.dateProfiles, shapeBucketDateProfile{
						dates:        ds,
						recAtSample:  recAt,
						recAtQuarter: recQ,
						hasRecAt:     hasRecAt,
					})
				}
			}
		}

		pauseIdx := int32(idx.RecPauseIdx(ri))
		lk := leafKey{
			loginHash:      meta.LoginHash,
			dateProfileIdx: dpIdx,
			pauseIdx:       pauseIdx,
			isOutside:      meta.Flags&ShapeBucketRecOutside != 0,
		}
		lIdx, ok := leafMap[lk]
		if !ok {
			lIdx = len(part.leaves)
			leafMap[lk] = lIdx
			part.leaves = append(part.leaves, shapeBucketLeafGroup{
				loginHash:      meta.LoginHash,
				dateProfileIdx: dpIdx,
				pauseIdx:       pauseIdx,
				isOutside:      lk.isOutside,
			})
		}
		part.leaves[lIdx].recIdxs = append(part.leaves[lIdx].recIdxs, ri)
	}

	est := int64(128) + int64(len(part.dateProfiles))*(48+int64(numDateSlots)*12)
	part.byLogin = make(map[uint64][]int)
	for i := range part.leaves {
		part.leaves[i].recIdxs = clipUint32(part.leaves[i].recIdxs)
		est += 48 + int64(len(part.leaves[i].recIdxs))*4
		lh := part.leaves[i].loginHash
		if lh == 0 {
			part.unknownLogin = append(part.unknownLogin, i)
		} else {
			part.byLogin[lh] = append(part.byLogin[lh], i)
			part.otherLogins = append(part.otherLogins, i)
		}
	}
	est += int64(len(part.unknownLogin)+len(part.otherLogins)) * 8
	part.estBytes = est
	return part, false
}

func (idx *ShapeBucketIndex) getOrBuildBucketPartition(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
) (*shapeBucketPartition, error) {
	rk := shapeBucketRankKey{
		kind:      shapeBucketRankKeyPartition,
		bucketSig: bucketSig,
	}

	for attempt := 0; attempt <= shapeBucketRankBuildMaxRetries; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		idx.rankMu.Lock()
		if e, ok := idx.rankEntries[rk]; ok && e != nil && e.partition != nil {
			idx.rankMu.Unlock()
			return e.partition, nil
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
			if errors.Is(inFlight.err, errShapeBucketNotUsable) {
				return nil, errShapeBucketNotUsable
			}
			if inFlight.entry != nil && inFlight.entry.partition != nil && inFlight.err == nil {
				return inFlight.entry.partition, nil
			}
			// Leader failed or panicked (L3): retry so a healthy waiter can lead.
			continue
		}
		call := &shapeBucketRankCall{done: make(chan struct{})}
		if idx.rankInFlight == nil {
			idx.rankInFlight = make(map[shapeBucketRankKey]*shapeBucketRankCall, 4)
		}
		idx.rankInFlight[rk] = call
		idx.rankMu.Unlock()

		published := false
		func() {
			defer func() {
				if !published {
					idx.rankMu.Lock()
					if idx.rankInFlight[rk] == call {
						delete(idx.rankInFlight, rk)
					}
					call.err = errShapeBucketRankBuildFailed
					idx.rankMu.Unlock()
					close(call.done)
				}
			}()
			if opts.Stats != nil {
				opts.Stats.RankPasses.Add(1)
			}
			part, notUsable := idx.buildBucketPartition(liveSlots, opts)
			if notUsable {
				idx.rankMu.Lock()
				if idx.rankInFlight[rk] == call {
					delete(idx.rankInFlight, rk)
				}
				call.err = errShapeBucketNotUsable
				published = true
				idx.rankMu.Unlock()
				close(call.done)
				return
			}
			entry := &shapeBucketRankEntry{
				partition: part,
				estBytes:  part.estBytes,
			}

			var evictedBytes int64
			idx.rankMu.Lock()
			if idx.rankEntries == nil {
				idx.rankEntries = make(map[shapeBucketRankKey]*shapeBucketRankEntry, 8)
			}
			evictedBytes = idx.evictRankEntriesLocked(shapeBucketRankKeyPartition, entry.estBytes)
			idx.rankEntries[rk] = entry
			idx.rankOrder = append(idx.rankOrder, rk)
			idx.rankBytes += entry.estBytes
			call.entry = entry
			if idx.rankInFlight[rk] == call {
				delete(idx.rankInFlight, rk)
			}
			published = true
			idx.rankMu.Unlock()
			idx.accountRankBytesDelta(entry.estBytes - evictedBytes)
			close(call.done)
		}()
		if errors.Is(call.err, errShapeBucketNotUsable) {
			return nil, errShapeBucketNotUsable
		}
		if published && call.entry != nil && call.entry.partition != nil {
			return call.entry.partition, nil
		}
	}
	return nil, errShapeBucketRankBuildFailed
}

func (idx *ShapeBucketIndex) evictRankEntriesLocked(targetKind uint8, incomingBytes int64) int64 {
	var evictedBytes int64
	maxCount := shapeBucketRankPlanMaxEntries
	maxKindBytes := int64(shapeBucketRankPlanMaxBytes)
	if targetKind == shapeBucketRankKeyPartition {
		maxCount = 4
		maxKindBytes = int64(shapeBucketPartitionMaxBytes)
	}
	kindStats := func(k uint8) (int, int64) {
		c := 0
		var b int64
		for _, rk := range idx.rankOrder {
			if rk.kind != k {
				continue
			}
			c++
			if e := idx.rankEntries[rk]; e != nil {
				b += e.estBytes
			}
		}
		return c, b
	}
	for {
		c, b := kindStats(targetKind)
		if c < maxCount && b+incomingBytes <= maxKindBytes {
			break
		}
		evictPos := -1
		for i, rk := range idx.rankOrder {
			if rk.kind == targetKind {
				evictPos = i
				break
			}
		}
		if evictPos < 0 {
			break
		}
		evict := idx.rankOrder[evictPos]
		idx.rankOrder = append(idx.rankOrder[:evictPos], idx.rankOrder[evictPos+1:]...)
		if old, ok := idx.rankEntries[evict]; ok {
			if old != nil {
				evictedBytes += old.estBytes
				idx.rankBytes -= old.estBytes
				if idx.rankBytes < 0 {
					idx.rankBytes = 0
				}
			}
			delete(idx.rankEntries, evict)
		}
	}
	return evictedBytes
}

type distinctDateScore struct {
	dateRank      uint8
	nonEqualDates uint8 // 0..15 count of differing calendar-day slots (breaks ties AFTER pauseTier)
	rejected      bool  // true iff shared judge returned VerdictDifferent on a non-equal date slot
}

// scoreDateProfiles evaluates the shared judge and ClockDateZoneRankParsed AT
// MOST ONCE per distinct (slot ordinal, recorded day, recording 15-minute clock
// bucket, app-zone day). Equal dates never count in the clock-date rank and
// never refuse; nonEqualDates only breaks ties after (loginTier, dateRank,
// pauseTier).
func (idx *ShapeBucketIndex) scoreDateProfiles(
	profiles []shapeBucketDateProfile,
	liveSlots []ShapeBucketSlot,
	liveDates []ShapeBucketParsedDate,
	opts ShapeBucketQueryOpts,
) []distinctDateScore {
	scores := make([]distinctDateScore, len(profiles))
	if len(profiles) == 0 || len(liveDates) == 0 || opts.Now.IsZero() {
		for i := range scores {
			scores[i] = distinctDateScore{dateRank: dynamicval.DateZoneRankKnownZone}
		}
		return scores
	}

	canJudge := idx.canJudgeDateSlots()
	ordField := make([]string, len(liveDates))
	ordLiveISO := make([]string, len(liveDates))
	if canJudge {
		for p, ord := range idx.datePosOrdinals {
			if ord < 0 || ord >= len(liveDates) {
				continue
			}
			if liveDates[ord].Kind == shapeDateKindDay {
				ordLiveISO[ord] = formatDayEpochISO(liveDates[ord].DayEpoch)
				if p < len(liveSlots) {
					ordField[ord] = liveSlots[p].FieldName
				}
			}
		}
	}
	baseDyn := opts.BaseDynamicOpts
	baseDyn.Now = opts.Now
	baseDyn.AppZone = opts.AppZone

	type pairCacheKey struct {
		ord          int32
		recDay       int32
		recAtQuarter int64
		recAtAppDay  int32
	}
	type judgeCacheKey struct {
		ord          int32
		recDay       int32
		recAtQuarter int64
	}
	pairCache := make(map[pairCacheKey]uint8, len(profiles))
	judgeCache := make(map[judgeCacheKey]dynamicval.Verdict, len(profiles))

	for i, dp := range profiles {
		if !dp.hasRecAt {
			scores[i] = distinctDateScore{dateRank: dynamicval.DateZoneRankKnownZone}
			continue
		}
		worst := uint8(dynamicval.DateZoneRankKnownZone)
		var nonEq uint8
		rejected := false
		recAtAppDay := dayEpochInLoc(dp.recAtSample, opts.AppZone)
		for ord, liveD := range liveDates {
			if liveD.Kind != shapeDateKindDay || ord >= len(dp.dates) {
				continue
			}
			recD := dp.dates[ord]
			if recD.Kind == shapeDateKindRaw {
				if nonEq < 15 {
					nonEq++
				}
				if worst < dynamicval.DateZoneRankMismatch {
					worst = dynamicval.DateZoneRankMismatch
				}
				continue
			}
			if recD.Kind != shapeDateKindDay {
				continue
			}
			// Equal calendar date: NEVER counts in dateRank and NEVER refuses;
			// leaves nonEq unchanged so exact-date matches break ties after
			// (loginTier, dateRank, pauseTier).
			if recD.DayEpoch == liveD.DayEpoch {
				continue
			}
			if nonEq < 15 {
				nonEq++
			}
			if canJudge && idx.canJudgeDateOrd(ord) {
				jk := judgeCacheKey{
					ord:          int32(ord),
					recDay:       recD.DayEpoch,
					recAtQuarter: dp.recAtQuarter,
				}
				v, cached := judgeCache[jk]
				if !cached {
					recDyn := baseDyn
					recDyn.RecordedAt = dp.recAtSample
					v, _, _ = dynamicval.MatchFieldValueVerdict(
						ordField[ord],
						formatDayEpochISO(recD.DayEpoch),
						ordLiveISO[ord],
						recDyn,
					)
					judgeCache[jk] = v
				}
				if v == dynamicval.VerdictDifferent {
					rejected = true
					break
				}
			}
			ck := pairCacheKey{
				ord:          int32(ord),
				recDay:       recD.DayEpoch,
				recAtQuarter: dp.recAtQuarter,
				recAtAppDay:  recAtAppDay,
			}
			r, cached := pairCache[ck]
			if !cached {
				shapeBucketDateRankEvalCount.Add(1)
				r = ClockDateZoneRankParsed(recD, liveD, dp.recAtSample, opts.Now, opts.AppZone)
				pairCache[ck] = r
			}
			if r > worst {
				worst = r
			}
		}
		scores[i] = distinctDateScore{
			dateRank:      worst,
			nonEqualDates: nonEq,
			rejected:      rejected,
		}
	}
	return scores
}

// packTierKey orders strictly by:
//  1. loginTier (0 same > 1 unknown > 2 other)
//  2. dateZoneRank (0 known zone > 1 other offset > 2 mismatch)
//  3. pauseTier (0 present pause > 1 other pause)
//  4. nonEqualDates (0..15, equal-date tie-break strictly AFTER pauseTier)
func packTierKey(loginTier, dateRank, pauseTier, nonEqualDates uint8) uint16 {
	if nonEqualDates > 15 {
		nonEqualDates = 15
	}
	return (uint16(loginTier) << 7) | (uint16(dateRank) << 5) | (uint16(pauseTier) << 4) | uint16(nonEqualDates)
}

func unpackTierDateRank(tk uint16) uint8 {
	return uint8((tk >> 5) & 0x3)
}

func (idx *ShapeBucketIndex) buildRankedLeavesForCaller(
	part *shapeBucketPartition,
	liveSlots []ShapeBucketSlot,
	liveDates []ShapeBucketParsedDate,
	opts ShapeBucketQueryOpts,
) []shapeBucketRankedLeaf {
	if part == nil || len(part.leaves) == 0 {
		return nil
	}
	profileScores := idx.scoreDateProfiles(part.dateProfiles, liveSlots, liveDates, opts)

	appendLeaf := func(out []shapeBucketRankedLeaf, leafIdx int, loginTier uint8) []shapeBucketRankedLeaf {
		lg := &part.leaves[leafIdx]
		if opts.ExcludeOutside && lg.isOutside {
			return out
		}
		if opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0 && int(lg.pauseIdx) != opts.CurPause {
			return out
		}
		pt := uint8(0)
		if opts.HasCurPause && opts.CurPause >= 0 && int(lg.pauseIdx) != opts.CurPause {
			pt = 1
		}
		ds := distinctDateScore{dateRank: dynamicval.DateZoneRankKnownZone}
		if int(lg.dateProfileIdx) >= 0 && int(lg.dateProfileIdx) < len(profileScores) {
			ds = profileScores[lg.dateProfileIdx]
		}
		if ds.rejected {
			return out
		}
		return append(out, shapeBucketRankedLeaf{
			leafIdx: int32(leafIdx),
			tierKey: packTierKey(loginTier, ds.dateRank, pt, ds.nonEqualDates),
		})
	}

	var out []shapeBucketRankedLeaf
	if opts.LoginHash == 0 {
		out = make([]shapeBucketRankedLeaf, 0, len(part.leaves))
		for i := range part.leaves {
			out = appendLeaf(out, i, 0)
		}
	} else {
		out = make([]shapeBucketRankedLeaf, 0, len(part.byLogin[opts.LoginHash])+len(part.unknownLogin)+len(part.otherLogins))
		for _, li := range part.byLogin[opts.LoginHash] {
			out = appendLeaf(out, li, 0)
		}
		for _, li := range part.unknownLogin {
			out = appendLeaf(out, li, 1)
		}
		for _, li := range part.otherLogins {
			if part.leaves[li].loginHash == opts.LoginHash {
				continue
			}
			out = appendLeaf(out, li, 2)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].tierKey != out[j].tierKey {
			return out[i].tierKey < out[j].tierKey
		}
		return out[i].leafIdx < out[j].leafIdx
	})
	return out
}

func hasDynamicJudgeCallbacks(d dynamicval.Options) bool {
	return d.MockReplay ||
		d.IndexIncomplete ||
		d.IsKnownValue != nil ||
		d.IsKnownRecordedValue != nil ||
		d.SeenClear != nil ||
		d.WasAnsweredBefore != nil ||
		d.IsKnownDate != nil ||
		d.IsInboundPair != nil ||
		d.IsInboundFieldPair != nil ||
		d.IsInboundFieldValue != nil ||
		d.IsKnownRecordedPhrase != nil ||
		d.AnyKnownWordOrPhraseIn != nil
}

func (idx *ShapeBucketIndex) getOrBuildRankedLeaves(
	part *shapeBucketPartition,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	liveDates []ShapeBucketParsedDate,
	opts ShapeBucketQueryOpts,
) []shapeBucketRankedLeaf {
	if part == nil || len(part.leaves) == 0 {
		return nil
	}
	// Never share a cached rank plan across callers when per-caller origin
	// callbacks (e.g. IsKnownValue / IsKnownDate / IsInboundPair) are present:
	// buildRankedLeavesForCaller already runs in O(distinct dates), not O(N).
	if hasDynamicJudgeCallbacks(opts.BaseDynamicOpts) {
		return idx.buildRankedLeavesForCaller(part, liveSlots, liveDates, opts)
	}
	ldHash, liveDay := liveDateDayDistanceHash(liveDates, opts.Now, opts.AppZone)
	nowQuarter := int64(0)
	if !opts.Now.IsZero() {
		nowQuarter = opts.Now.UTC().Unix() / shapeBucketDateQuarterSeconds
	}
	curPause := int32(-1)
	if opts.HasCurPause && opts.CurPause >= math.MinInt32 && opts.CurPause <= math.MaxInt32 {
		curPause = int32(opts.CurPause)
	}
	rk := shapeBucketRankKey{
		kind:             shapeBucketRankKeyPlan,
		bucketSig:        bucketSig,
		liveDateHash:     ldHash,
		liveDayUTC:       liveDay,
		nowQuarter:       nowQuarter,
		appZoneKey:       appZoneValueKey(opts.AppZone, opts.Now),
		loginHash:        opts.LoginHash,
		curPause:         curPause,
		hasCurPause:      opts.HasCurPause,
		presentPauseOnly: opts.PresentPauseOnly,
		excludeOut:       opts.ExcludeOutside,
	}

	idx.rankMu.Lock()
	if e, ok := idx.rankEntries[rk]; ok && e != nil {
		idx.rankMu.Unlock()
		return e.rankedLeafs
	}
	idx.rankMu.Unlock()

	ranked := idx.buildRankedLeavesForCaller(part, liveSlots, liveDates, opts)
	planBytes := int64(len(ranked))*8 + 64

	idx.rankMu.Lock()
	if idx.rankEntries == nil {
		idx.rankEntries = make(map[shapeBucketRankKey]*shapeBucketRankEntry, 8)
	}
	if e, ok := idx.rankEntries[rk]; ok && e != nil {
		idx.rankMu.Unlock()
		return e.rankedLeafs
	}
	evictedBytes := idx.evictRankEntriesLocked(shapeBucketRankKeyPlan, planBytes)
	var curPlanBytes int64
	for _, k := range idx.rankOrder {
		if k.kind == shapeBucketRankKeyPlan {
			if e := idx.rankEntries[k]; e != nil {
				curPlanBytes += e.estBytes
			}
		}
	}
	var addedBytes int64
	if curPlanBytes+planBytes <= shapeBucketRankPlanMaxBytes {
		idx.rankEntries[rk] = &shapeBucketRankEntry{
			rankedLeafs: ranked,
			estBytes:    planBytes,
		}
		idx.rankOrder = append(idx.rankOrder, rk)
		idx.rankBytes += planBytes
		addedBytes = planBytes
	}
	idx.rankMu.Unlock()
	idx.accountRankBytesDelta(addedBytes - evictedBytes)
	return ranked
}

type tierLeafCursor struct {
	recIdxs []uint32
	pos     int
}

type tierLeafMinHeap []tierLeafCursor

func (h tierLeafMinHeap) Len() int           { return len(h) }
func (h tierLeafMinHeap) Less(i, j int) bool { return h[i].recIdxs[h[i].pos] < h[j].recIdxs[h[j].pos] }
func (h tierLeafMinHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *tierLeafMinHeap) Push(x any)        { *h = append(*h, x.(tierLeafCursor)) }
func (h *tierLeafMinHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// forEachRecInTier yields every currently unspent recIdx across the leaf slice
// group sharing one tierKey in strictly ascending recorded order (recIdx).
// When isSpent is provided on a non-repeatable walk, an index-wide spent mark
// is NEVER trusted alone to hide a recording that is fresh in the current view;
// stale marks are cleared together with all cached leaf prefixes via
// clearSpentAndRewind.
func (idx *ShapeBucketIndex) forEachRecInTier(
	part *shapeBucketPartition,
	st *shapeBucketIndexClaimState,
	tierLeaves []shapeBucketRankedLeaf,
	repeatable bool,
	isSpent func(name string) bool,
	visit func(ri uint32) bool,
) (sawAnyCandidate bool, sawUnspent bool) {
	if len(tierLeaves) == 0 {
		return false, false
	}
	if len(tierLeaves) == 1 {
		return idx.forEachRecInLeafGroups([]*shapeBucketLeafGroup{&part.leaves[tierLeaves[0].leafIdx]}, st, repeatable, isSpent, visit)
	}
	leaves := make([]*shapeBucketLeafGroup, len(tierLeaves))
	for i, rl := range tierLeaves {
		leaves[i] = &part.leaves[rl.leafIdx]
	}
	return idx.forEachRecInLeafGroups(leaves, st, repeatable, isSpent, visit)
}

func (idx *ShapeBucketIndex) forEachRecInLeafGroups(
	leaves []*shapeBucketLeafGroup,
	st *shapeBucketIndexClaimState,
	repeatable bool,
	isSpent func(name string) bool,
	visit func(ri uint32) bool,
) (sawAnyCandidate bool, sawUnspent bool) {
	if len(leaves) == 0 {
		return false, false
	}
	skipSpent := !repeatable || isSpent != nil
	const maxConfirmedSpentProbes = 2
	confirmedSpentProbes := 0
	shouldSkipMarked := func(ri uint32) bool {
		if !skipSpent || !st.isSpent(ri) {
			return false
		}
		if isSpent == nil {
			return true
		}
		if confirmedSpentProbes >= maxConfirmedSpentProbes {
			return true
		}
		if nm := idx.RecName(ri); nm == "" || isSpent(nm) {
			confirmedSpentProbes++
			return true
		}
		confirmedSpentProbes = 0
		idx.clearSpentAndRewind(st, ri)
		return false
	}
	if len(leaves) == 1 {
		lg := leaves[0]
		if lg == nil || len(lg.recIdxs) == 0 {
			return false, false
		}
		sawAnyCandidate = true
		start := 0
		if skipSpent {
			start = lg.firstUnspentPos(st)
		}
		for pos := start; pos < len(lg.recIdxs); pos++ {
			ri := lg.recIdxs[pos]
			if skipSpent && st.isSpent(ri) {
				if next := lg.firstUnspentPos(st); next > pos {
					pos = next - 1
					continue
				}
				if shouldSkipMarked(ri) {
					continue
				}
			}
			sawUnspent = true
			if !visit(ri) {
				return sawAnyCandidate, sawUnspent
			}
		}
		return sawAnyCandidate, sawUnspent
	}

	cursors := make([]tierLeafCursor, 0, len(leaves))
	for _, lg := range leaves {
		if lg == nil || len(lg.recIdxs) == 0 {
			continue
		}
		sawAnyCandidate = true
		pos := 0
		if skipSpent {
			pos = lg.firstUnspentPos(st)
		}
		if pos < len(lg.recIdxs) {
			cursors = append(cursors, tierLeafCursor{recIdxs: lg.recIdxs, pos: pos})
		}
	}
	if len(cursors) == 0 {
		return sawAnyCandidate, false
	}

	if len(cursors) <= 8 {
		for len(cursors) > 0 {
			bestIdx := 0
			bestRI := cursors[0].recIdxs[cursors[0].pos]
			for i := 1; i < len(cursors); i++ {
				if ri := cursors[i].recIdxs[cursors[i].pos]; ri < bestRI {
					bestRI = ri
					bestIdx = i
				}
			}
			cursors[bestIdx].pos++
			if skipSpent {
				for cursors[bestIdx].pos < len(cursors[bestIdx].recIdxs) &&
					shouldSkipMarked(cursors[bestIdx].recIdxs[cursors[bestIdx].pos]) {
					cursors[bestIdx].pos++
				}
			}
			if cursors[bestIdx].pos >= len(cursors[bestIdx].recIdxs) {
				last := len(cursors) - 1
				cursors[bestIdx] = cursors[last]
				cursors = cursors[:last]
			}
			if shouldSkipMarked(bestRI) {
				continue
			}
			sawUnspent = true
			if !visit(bestRI) {
				return sawAnyCandidate, sawUnspent
			}
		}
		return sawAnyCandidate, sawUnspent
	}

	h := tierLeafMinHeap(cursors)
	heap.Init(&h)
	for len(h) > 0 {
		top := h[0]
		ri := top.recIdxs[top.pos]
		top.pos++
		if skipSpent {
			for top.pos < len(top.recIdxs) &&
				shouldSkipMarked(top.recIdxs[top.pos]) {
				top.pos++
			}
		}
		if top.pos < len(top.recIdxs) {
			h[0] = top
			heap.Fix(&h, 0)
		} else {
			heap.Pop(&h)
		}
		if shouldSkipMarked(ri) {
			continue
		}
		sawUnspent = true
		if !visit(ri) {
			return sawAnyCandidate, sawUnspent
		}
	}
	return sawAnyCandidate, sawUnspent
}

// ClaimNextOrdered handles giant single buckets (e.g. 6,000 recordings
// differing only in date, or 200 concurrent callers claiming the recorded call
// with today's date, or 200 bare-receipt / between-tests data writes with a new
// UUID). It partitions the bucket once, evaluates date zone rank once per
// distinct date (not per recording and caller), keeps spent marks once per
// index, waits on in-flight entries before crossing into a worse rank tier or
// declaring exhaustion, and delegates to ClaimNextOrderedDetailed.
//
// Callers MUST ensure tryClaim returns ShapeBucketClaimWon ONLY AFTER the
// store's authoritative claim succeeds, and MUST use ClaimNextOrderedRepeatable
// (or ClaimNextOrderedDetailed with RepeatableRead: true) for repeatable reads
// that may concurrently reuse the same recording without exclusivity.
func (idx *ShapeBucketIndex) ClaimNextOrdered(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
	isSpent func(name string) bool,
	tryClaim func(recIdx uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error),
) (won bool, wonRecIdx uint32, err error) {
	res, err := idx.ClaimNextOrderedDetailed(ctx, bucketSig, liveSlots, opts, ShapeBucketClaimOpts{}, isSpent, tryClaim)
	return res.Won, res.RecIdx, err
}

// ClaimNextOrderedRepeatable is a convenience wrapper over
// ClaimNextOrderedDetailed with RepeatableRead enabled so concurrent callers
// of a repeatable read never block or skip each other and take no spent mark.
func (idx *ShapeBucketIndex) ClaimNextOrderedRepeatable(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
	isSpent func(name string) bool,
	tryClaim func(recIdx uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error),
) (won bool, wonRecIdx uint32, err error) {
	res, err := idx.ClaimNextOrderedDetailed(
		ctx,
		bucketSig,
		liveSlots,
		opts,
		ShapeBucketClaimOpts{RepeatableRead: true},
		isSpent,
		tryClaim,
	)
	return res.Won, res.RecIdx, err
}

// ClaimNextOrderedDetailed executes ordered claiming over a giant bucket and
// returns a structured ShapeBucketClaimResult distinguishing Won, NoCandidates,
// AllSpent, Stopped, Busy, SkippedAll, and NotUsable.
func (idx *ShapeBucketIndex) ClaimNextOrderedDetailed(
	ctx context.Context,
	bucketSig [32]byte,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
	claimOpts ShapeBucketClaimOpts,
	isSpent func(name string) bool,
	tryClaim func(recIdx uint32, name string, meta ShapeBucketRecMeta) (ShapeBucketClaimStatus, error),
) (ShapeBucketClaimResult, error) {
	if idx == nil || !idx.Complete || idx.Truncated || tryClaim == nil {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNotUsable}, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeBusy}, ctx.Err()
	}
	part, err := idx.getOrBuildBucketPartition(ctx, bucketSig, liveSlots, opts)
	if err != nil {
		if errors.Is(err, errShapeBucketNotUsable) {
			return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNotUsable}, nil
		}
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNotUsable}, err
	}
	if part == nil || len(part.leaves) == 0 {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNoCandidates}, nil
	}
	liveDates := idx.parseLiveDates(liveSlots)
	rankedLeaves := idx.getOrBuildRankedLeaves(part, bucketSig, liveSlots, liveDates, opts)
	if len(rankedLeaves) == 0 {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNoCandidates}, nil
	}

	st := idx.getOrInitClaimState()
	idx.syncClaimStateScope(st)

	// Selective unclear-value preference (when RefuseUnclear is off): project
	// matching posUnclearRefusable recordings onto part.leaves ONCE per
	// (partition, unclear-value key). Each leaf keeps its own atomic minUnspent
	// cursor, so callers pay O(1) amortized work inside each (loginTier,
	// dateZoneRank, pauseTier) group with zero per-caller date-judging or sorting
	// and never drop >256 raw hits.
	var prefProj *shapeBucketPrefProjection
	allowUnclearClaim := opts.RefuseUnclear == ShapeBucketRefuseUnclearAlways ||
		(opts.RefuseUnclear == ShapeBucketRefuseUnclearOnlyWithChangedDate && idx.hasChangedCalendarDateInWholeSet(liveDates))
	if hitSlices, prefKey, ok := idx.preferredHitsKey(liveSlots, !allowUnclearClaim); ok {
		prefProj = part.getOrBuildPrefProjection(idx.NumRecs, prefKey, hitSlices)
	}

	// Repeatable reads take NO in-flight exclusivity and never mark winning
	// recordings spent, but still start at cached firstUnspentPos and record
	// already-spent entries discovered via isSpent / AlreadySpent so repeated
	// calls do not re-query isSpent across long spent prefixes.
	if claimOpts.RepeatableRead {
		var (
			sawAny      bool
			sawSkipped  bool
			stopped     bool
			refused     bool
			windowEnded bool
			won         bool
			wonRI       uint32
			callErr     error
			looks       int
		)
		var triedPref map[uint32]struct{}
		var repSkipped map[uint32]struct{}
		markRepSkipped := func(ri uint32) {
			if repSkipped == nil {
				repSkipped = make(map[uint32]struct{}, 8)
			}
			repSkipped[ri] = struct{}{}
		}
		wasRepSkipped := func(ri uint32) bool {
			if repSkipped == nil {
				return false
			}
			_, ok := repSkipped[ri]
			return ok
		}
		for scanPass := 0; scanPass < 2; scanPass++ {
			for i := 0; i < len(rankedLeaves); {
				group := int(rankedLeaves[i].tierKey >> 4)
				gEnd := i + 1
				for gEnd < len(rankedLeaves) && int(rankedLeaves[gEnd].tierKey>>4) == group {
					gEnd++
				}
				// Offer preferred unclear hits belonging to THIS (login, date, pause) group first.
				if prefProj != nil {
					tries := 0
					for sub := i; sub < gEnd && tries < shapeBucketPrefMaxTries; {
						tk := rankedLeaves[sub].tierKey
						tierDateRank := unpackTierDateRank(tk)
						subEnd := sub + 1
						for subEnd < gEnd && rankedLeaves[subEnd].tierKey == tk {
							subEnd++
						}
						prefLeaves := collectPrefLeaves(prefProj, rankedLeaves[sub:subEnd])
						if len(prefLeaves) > 0 {
							if isSpent != nil {
								idx.reconcileLeafGroupsSpentHints(prefLeaves, st, isSpent)
							}
							tierAny, _ := idx.forEachRecInLeafGroups(prefLeaves, st, true, isSpent, func(ri uint32) bool {
								if ctx != nil && ctx.Err() != nil {
									callErr = ctx.Err()
									return false
								}
								if wasRepSkipped(ri) {
									return true
								}
								if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
									windowEnded = true
									return false
								}
								name := idx.RecName(ri)
								if isSpent != nil && name != "" && isSpent(name) {
									st.markSpent(ri)
									return true
								}
								if tries >= shapeBucketPrefMaxTries {
									return false
								}
								tries++
								if triedPref == nil {
									triedPref = make(map[uint32]struct{}, 16)
								}
								triedPref[ri] = struct{}{}
								meta := idx.recs[ri]
								meta.DateRank = tierDateRank
								status, cerr := tryClaim(ri, name, meta)
								if cerr != nil {
									callErr = cerr
									return false
								}
								switch status {
								case ShapeBucketClaimWon, ShapeBucketClaimWonKeepUnspent:
									won = true
									wonRI = ri
									return false
								case ShapeBucketClaimStop:
									stopped = true
									return false
								case ShapeBucketClaimRefusedByGate:
									refused = true
									return false
								case ShapeBucketClaimAlreadySpent:
									if isSpent != nil {
										st.markSpent(ri)
									}
									return true
								default:
									sawSkipped = true
									markRepSkipped(ri)
									looks++
									if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
										windowEnded = true
										return false
									}
									return true
								}
							})
							if tierAny {
								sawAny = true
							}
							if callErr != nil {
								return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeBusy}, callErr
							}
							if won {
								return ShapeBucketClaimResult{Won: true, RecIdx: wonRI, Outcome: ShapeBucketClaimOutcomeWon}, nil
							}
							if stopped {
								return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeStopped}, nil
							}
							if refused {
								return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeRefused}, nil
							}
							if windowEnded {
								return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeWindowEnded}, nil
							}
						}
						sub = subEnd
					}
				}
				for sub := i; sub < gEnd; {
					tk := rankedLeaves[sub].tierKey
					tierDateRank := unpackTierDateRank(tk)
					subEnd := sub + 1
					for subEnd < gEnd && rankedLeaves[subEnd].tierKey == tk {
						subEnd++
					}
					if isSpent != nil {
						idx.reconcileTierSpentHints(part, st, rankedLeaves[sub:subEnd], isSpent)
					}
					tierAny, _ := idx.forEachRecInTier(part, st, rankedLeaves[sub:subEnd], true, isSpent, func(ri uint32) bool {
						if ctx != nil && ctx.Err() != nil {
							callErr = ctx.Err()
							return false
						}
						if wasRepSkipped(ri) {
							return true
						}
						if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
							windowEnded = true
							return false
						}
						if triedPref != nil {
							if _, done := triedPref[ri]; done {
								return true
							}
						}
						name := idx.RecName(ri)
						if isSpent != nil && name != "" && isSpent(name) {
							st.markSpent(ri)
							return true
						}
						meta := idx.recs[ri]
						meta.DateRank = tierDateRank
						status, cerr := tryClaim(ri, name, meta)
						if cerr != nil {
							callErr = cerr
							return false
						}
						switch status {
						case ShapeBucketClaimWon, ShapeBucketClaimWonKeepUnspent:
							won = true
							wonRI = ri
							return false
						case ShapeBucketClaimStop:
							stopped = true
							return false
						case ShapeBucketClaimRefusedByGate:
							refused = true
							return false
						case ShapeBucketClaimAlreadySpent:
							if isSpent != nil {
								st.markSpent(ri)
							}
							return true
						case ShapeBucketClaimSkipCaller:
							sawSkipped = true
							markRepSkipped(ri)
							looks++
							if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
								windowEnded = true
								return false
							}
							return true
						default:
							sawSkipped = true
							markRepSkipped(ri)
							looks++
							if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
								windowEnded = true
								return false
							}
							return true
						}
					})
					if tierAny {
						sawAny = true
					}
					if callErr != nil {
						return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeBusy}, callErr
					}
					if won {
						return ShapeBucketClaimResult{Won: true, RecIdx: wonRI, Outcome: ShapeBucketClaimOutcomeWon}, nil
					}
					if stopped {
						return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeStopped}, nil
					}
					if refused {
						return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeRefused}, nil
					}
					if windowEnded {
						return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeWindowEnded}, nil
					}
					sub = subEnd
				}
				i = gEnd
			}
			if !sawAny {
				break
			}
			if scanPass == 0 && isSpent != nil {
				if idx.reconcileAllPartitionSpentHints(part, st, rankedLeaves, prefProj, isSpent) {
					continue
				}
			}
			break
		}
		if !sawAny {
			return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNoCandidates}, nil
		}
		if sawSkipped {
			return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeSkippedAll}, nil
		}
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeAllSpent}, nil
	}

	// Non-repeatable / consuming path: wait on in-flight items before crossing
	// into a lower-ranked tier or declaring exhaustion; always clear inFlight in
	// a defer so a panic in tryClaim or isSpent never strands a slot.
	var callerSkipped map[uint32]struct{}
	markCallerSkipped := func(ri uint32) {
		if callerSkipped == nil {
			callerSkipped = make(map[uint32]struct{}, 8)
		}
		callerSkipped[ri] = struct{}{}
	}
	wasCallerSkipped := func(ri uint32) bool {
		if callerSkipped == nil {
			return false
		}
		_, ok := callerSkipped[ri]
		return ok
	}

	type attemptOutcome uint8
	const (
		attemptContinue attemptOutcome = iota
		attemptAlreadySpent
		attemptInFlight
		attemptWon
		attemptStopped
		attemptRefusedByGate
		attemptErr
	)

	tryCandidate := func(ri uint32, dateRank uint8) (ao attemptOutcome, cerr error) {
		if st.isSpent(ri) {
			if isSpent == nil {
				return attemptAlreadySpent, nil
			}
			if nm := idx.RecName(ri); nm == "" || isSpent(nm) {
				return attemptAlreadySpent, nil
			}
			idx.clearSpentAndRewind(st, ri)
		}
		if !st.tryAcquireInFlight(ri) {
			return attemptInFlight, nil
		}
		defer st.releaseInFlight(ri)

		name := idx.RecName(ri)
		if isSpent != nil && name != "" {
			if isSpent(name) {
				st.markSpent(ri)
				return attemptAlreadySpent, nil
			}
			if st.isSpent(ri) {
				idx.clearSpentAndRewind(st, ri)
			}
		} else if st.isSpent(ri) {
			return attemptAlreadySpent, nil
		}
		meta := idx.recs[ri]
		meta.DateRank = dateRank
		status, err := tryClaim(ri, name, meta)
		if err != nil {
			return attemptErr, err
		}
		switch status {
		case ShapeBucketClaimWon:
			st.markSpent(ri)
			return attemptWon, nil
		case ShapeBucketClaimWonKeepUnspent:
			return attemptWon, nil
		case ShapeBucketClaimAlreadySpent:
			st.markSpent(ri)
			return attemptAlreadySpent, nil
		case ShapeBucketClaimSkipCaller:
			markCallerSkipped(ri)
			return attemptContinue, nil
		case ShapeBucketClaimStop:
			return attemptStopped, nil
		case ShapeBucketClaimRefusedByGate:
			return attemptRefusedByGate, nil
		default:
			markCallerSkipped(ri)
			return attemptContinue, nil
		}
	}

	var (
		sawAnyCandidate bool
		sawAnyUnspent   bool
		looks           int
	)

	// waitAndRecheck waits (via st.waitSignal, zero busy-spin, bounded by ctx)
	// for every recording in pending to be released from in-flight, re-checking
	// each one as soon as it becomes available. Skipped re-checks still count
	// toward looks so callers do not spill past MaxLooks into lower tiers, while
	// every remaining item in pending is still re-checked before returning.
	waitAndRecheck := func(pending []uint32, dateRank uint8) (won bool, wonRI uint32, stopped bool, refused bool, busy bool, werr error) {
		for len(pending) > 0 {
			if ctx != nil && ctx.Err() != nil {
				return false, 0, false, false, true, ctx.Err()
			}
			// Snapshot release channel BEFORE probing inFlightBits so no release
			// transition between probe and wait can ever be missed.
			waitCh := st.waitSignal()
			nextPending := make([]uint32, 0, len(pending))
			for _, ri := range pending {
				if wasCallerSkipped(ri) {
					continue
				}
				if st.isSpent(ri) {
					if isSpent == nil {
						continue
					}
					if nm := idx.RecName(ri); nm == "" || isSpent(nm) {
						continue
					}
					idx.clearSpentAndRewind(st, ri)
				}
				ao, cerr := tryCandidate(ri, dateRank)
				switch ao {
				case attemptWon:
					return true, ri, false, false, false, nil
				case attemptStopped:
					return false, 0, true, false, false, nil
				case attemptRefusedByGate:
					return false, 0, false, true, false, nil
				case attemptErr:
					return false, 0, false, false, false, cerr
				case attemptInFlight:
					nextPending = append(nextPending, ri)
				case attemptContinue:
					looks++
				}
			}
			pending = nextPending
			if len(pending) == 0 {
				return false, 0, false, false, false, nil
			}
			if ctx != nil {
				select {
				case <-waitCh:
				case <-ctx.Done():
					return false, 0, false, false, true, ctx.Err()
				}
			} else {
				<-waitCh
			}
		}
		return false, 0, false, false, false, nil
	}

	// Run up to 2 passes if a concurrent ReleaseClaimed or store give-back frees
	// an entry mid-scan (avoids falsely returning AllSpent or SkippedAll when
	// unspent recordings exist in the current view).
	for scanPass := 0; scanPass < 2; scanPass++ {
		for i := 0; i < len(rankedLeaves); {
			group := int(rankedLeaves[i].tierKey >> 4)
			gEnd := i + 1
			for gEnd < len(rankedLeaves) && int(rankedLeaves[gEnd].tierKey>>4) == group {
				gEnd++
			}

			// Preference sub-pass inside THIS (loginTier, dateRank, pauseTier) group:
			// walk cached preferred leaves using their persistent minUnspent cursors
			// (O(1) amortized per caller, zero index-0 scans) and bound non-spent tries
			// by shapeBucketPrefMaxTries instead of dropping >256 hits.
			if prefProj != nil {
				tries := 0
				for sub := i; sub < gEnd && tries < shapeBucketPrefMaxTries; {
					tk := rankedLeaves[sub].tierKey
					tierDateRank := unpackTierDateRank(tk)
					subEnd := sub + 1
					for subEnd < gEnd && rankedLeaves[subEnd].tierKey == tk {
						subEnd++
					}
					prefLeaves := collectPrefLeaves(prefProj, rankedLeaves[sub:subEnd])
					if len(prefLeaves) > 0 {
						idx.reconcileLeafGroupsSpentHints(prefLeaves, st, isSpent)
						var (
							prefInFlight    []uint32
							prefWon         bool
							prefWonRI       uint32
							prefStopped     bool
							prefRefused     bool
							prefWindowEnded bool
							prefErr         error
							prefBusy        bool
						)
						tAny, _ := idx.forEachRecInLeafGroups(prefLeaves, st, false, isSpent, func(ri uint32) bool {
							if ctx != nil && ctx.Err() != nil {
								prefBusy = true
								prefErr = ctx.Err()
								return false
							}
							if wasCallerSkipped(ri) {
								return true
							}
							if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
								prefWindowEnded = true
								return false
							}
							if tries >= shapeBucketPrefMaxTries {
								return false
							}
							ao, cerr := tryCandidate(ri, tierDateRank)
							switch ao {
							case attemptAlreadySpent:
								return true
							case attemptWon:
								sawAnyUnspent = true
								prefWon = true
								prefWonRI = ri
								return false
							case attemptStopped:
								sawAnyUnspent = true
								prefStopped = true
								return false
							case attemptRefusedByGate:
								sawAnyUnspent = true
								prefRefused = true
								return false
							case attemptErr:
								prefErr = cerr
								return false
							case attemptInFlight:
								sawAnyUnspent = true
								prefInFlight = append(prefInFlight, ri)
								return true
							default:
								sawAnyUnspent = true
								tries++
								looks++
								if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
									prefWindowEnded = true
									return false
								}
								return true
							}
						})
						if tAny {
							sawAnyCandidate = true
						}
						if prefErr != nil {
							outcome := ShapeBucketClaimOutcomeNotUsable
							if prefBusy || (ctx != nil && errors.Is(prefErr, ctx.Err())) {
								outcome = ShapeBucketClaimOutcomeBusy
							}
							return ShapeBucketClaimResult{Outcome: outcome}, prefErr
						}
						if prefWon {
							return ShapeBucketClaimResult{Won: true, RecIdx: prefWonRI, Outcome: ShapeBucketClaimOutcomeWon}, nil
						}
						if prefStopped {
							return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeStopped}, nil
						}
						if prefRefused {
							return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeRefused}, nil
						}
						if len(prefInFlight) > 0 {
							wWon, wRI, wStopped, wRefused, wBusy, wErr := waitAndRecheck(prefInFlight, tierDateRank)
							if wErr != nil {
								outcome := ShapeBucketClaimOutcomeNotUsable
								if wBusy {
									outcome = ShapeBucketClaimOutcomeBusy
								}
								return ShapeBucketClaimResult{Outcome: outcome}, wErr
							}
							if wWon {
								return ShapeBucketClaimResult{Won: true, RecIdx: wRI, Outcome: ShapeBucketClaimOutcomeWon}, nil
							}
							if wStopped {
								return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeStopped}, nil
							}
							if wRefused {
								return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeRefused}, nil
							}
						}
						if prefWindowEnded || (claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks) {
							return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeWindowEnded}, nil
						}
					}
					sub = subEnd
				}
			}

			for sub := i; sub < gEnd; {
				tk := rankedLeaves[sub].tierKey
				tierDateRank := unpackTierDateRank(tk)
				subEnd := sub + 1
				for subEnd < gEnd && rankedLeaves[subEnd].tierKey == tk {
					subEnd++
				}

				var (
					tierInFlight []uint32
					won          bool
					wonRI        uint32
					stopped      bool
					refused      bool
					windowEnded  bool
					callErr      error
				)
				if isSpent != nil {
					idx.reconcileTierSpentHints(part, st, rankedLeaves[sub:subEnd], isSpent)
				}
				tierAny, tierUnspent := idx.forEachRecInTier(part, st, rankedLeaves[sub:subEnd], false, isSpent, func(ri uint32) bool {
					if ctx != nil && ctx.Err() != nil {
						callErr = ctx.Err()
						return false
					}
					if wasCallerSkipped(ri) {
						return true
					}
					if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
						windowEnded = true
						return false
					}
					ao, cerr := tryCandidate(ri, tierDateRank)
					switch ao {
					case attemptAlreadySpent:
						return true
					case attemptWon:
						won = true
						wonRI = ri
						return false
					case attemptStopped:
						stopped = true
						return false
					case attemptRefusedByGate:
						refused = true
						return false
					case attemptErr:
						callErr = cerr
						return false
					case attemptInFlight:
						tierInFlight = append(tierInFlight, ri)
						return true
					default:
						looks++
						if claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks {
							windowEnded = true
							return false
						}
						return true
					}
				})
				if tierAny {
					sawAnyCandidate = true
				}
				if tierUnspent {
					sawAnyUnspent = true
				}
				if callErr != nil {
					outcome := ShapeBucketClaimOutcomeNotUsable
					if ctx != nil && errors.Is(callErr, ctx.Err()) {
						outcome = ShapeBucketClaimOutcomeBusy
					}
					return ShapeBucketClaimResult{Outcome: outcome}, callErr
				}
				if won {
					return ShapeBucketClaimResult{Won: true, RecIdx: wonRI, Outcome: ShapeBucketClaimOutcomeWon}, nil
				}
				if stopped {
					return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeStopped}, nil
				}
				if refused {
					return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeRefused}, nil
				}

				// Before crossing into a lower-ranked tier, returning after the last
				// tier, or declaring WindowEnded, wait for any in-flight candidates
				// passed over in THIS tier so a recording another caller is merely
				// comparing is never forgotten when MaxLooks is reached.
				if len(tierInFlight) > 0 {
					wWon, wRI, wStopped, wRefused, wBusy, wErr := waitAndRecheck(tierInFlight, tierDateRank)
					if wErr != nil {
						outcome := ShapeBucketClaimOutcomeNotUsable
						if wBusy {
							outcome = ShapeBucketClaimOutcomeBusy
						}
						return ShapeBucketClaimResult{Outcome: outcome}, wErr
					}
					if wWon {
						return ShapeBucketClaimResult{Won: true, RecIdx: wRI, Outcome: ShapeBucketClaimOutcomeWon}, nil
					}
					if wStopped {
						return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeStopped}, nil
					}
					if wRefused {
						return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeRefused}, nil
					}
				}
				if windowEnded || (claimOpts.MaxLooks > 0 && looks >= claimOpts.MaxLooks) {
					return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeWindowEnded}, nil
				}

				sub = subEnd
			}

			i = gEnd
		}
		if !sawAnyCandidate {
			break
		}
		// Full check before BOTH SkippedAll and AllSpent when isSpent is given
		// so a stale spent mark or pre-prefix free recording from an earlier
		// view is never hidden by a skipped recording or unprobed hole.
		if scanPass == 0 && isSpent != nil {
			if idx.reconcileAllPartitionSpentHints(part, st, rankedLeaves, prefProj, isSpent) {
				continue
			}
			break
		}
		if len(callerSkipped) > 0 || allPartitionSpent(part, st, rankedLeaves) {
			break
		}
	}

	if !sawAnyCandidate {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeNoCandidates}, nil
	}
	if len(callerSkipped) > 0 {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeSkippedAll}, nil
	}
	if !sawAnyUnspent || allPartitionSpent(part, st, rankedLeaves) {
		return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeAllSpent}, nil
	}
	return ShapeBucketClaimResult{Outcome: ShapeBucketClaimOutcomeBusy}, nil
}

func (idx *ShapeBucketIndex) reconcileLeafGroupsSpentHints(
	leaves []*shapeBucketLeafGroup,
	st *shapeBucketIndexClaimState,
	isSpent func(name string) bool,
) {
	if isSpent == nil {
		return
	}
	clearedAny := false
	for _, lg := range leaves {
		if lg == nil {
			continue
		}
		pos := lg.firstUnspentPos(st)
		if pos <= 0 {
			continue
		}
		if !idx.leafSpentHintStale(lg, pos, isSpent) {
			continue
		}
		for k := 0; k < pos; k++ {
			ri := lg.recIdxs[k]
			if !st.isSpent(ri) {
				continue
			}
			if nm := idx.RecName(ri); nm != "" && !isSpent(nm) {
				st.clearSpent(ri)
				clearedAny = true
			}
		}
	}
	if clearedAny {
		idx.rewindAllCachedPartitions()
	}
}

// reconcileTierSpentHints performs O(1) boundary probes on each leaf group in
// tierLeaves when isSpent is supplied so store give-backs (such as a reopened
// test or ReleaseExactTest) clear stale spent hints and rewind minUnspent to
// the earliest unspent recording without scanning on steady-state claims.
func (idx *ShapeBucketIndex) reconcileTierSpentHints(
	part *shapeBucketPartition,
	st *shapeBucketIndexClaimState,
	tierLeaves []shapeBucketRankedLeaf,
	isSpent func(name string) bool,
) {
	if isSpent == nil {
		return
	}
	clearedAny := false
	for _, rl := range tierLeaves {
		lg := &part.leaves[rl.leafIdx]
		pos := lg.firstUnspentPos(st)
		if pos <= 0 {
			continue
		}
		if !idx.leafSpentHintStale(lg, pos, isSpent) {
			continue
		}
		for k := 0; k < pos; k++ {
			ri := lg.recIdxs[k]
			if !st.isSpent(ri) {
				continue
			}
			if nm := idx.RecName(ri); nm != "" && !isSpent(nm) {
				st.clearSpent(ri)
				clearedAny = true
			}
		}
	}
	if clearedAny {
		idx.rewindAllCachedPartitions()
	}
}

func (idx *ShapeBucketIndex) leafSpentHintStale(
	lg *shapeBucketLeafGroup,
	pos int,
	isSpent func(name string) bool,
) bool {
	if pos <= 0 {
		return false
	}
	probes := [3]int{0, pos - 1, pos / 2}
	nProbes := 1
	if pos > 1 {
		nProbes = 2
	}
	if pos > 2 {
		nProbes = 3
	}
	for p := 0; p < nProbes; p++ {
		ri := lg.recIdxs[probes[p]]
		if nm := idx.RecName(ri); nm != "" && !isSpent(nm) {
			return true
		}
	}
	return false
}

// reconcileAllPartitionSpentHints verifies every hinted-spent recording AND
// every recording lying before a leaf's cached minUnspent prefix against
// isSpent before ClaimNextOrderedDetailed may declare SkippedAll or AllSpent,
// catching isolated middle give-backs and cleared marks stranded behind a prefix.
func (idx *ShapeBucketIndex) reconcileAllPartitionSpentHints(
	part *shapeBucketPartition,
	st *shapeBucketIndexClaimState,
	rankedLeaves []shapeBucketRankedLeaf,
	prefProj *shapeBucketPrefProjection,
	isSpent func(name string) bool,
) bool {
	if isSpent == nil {
		return false
	}
	reconcileLeaf := func(lg *shapeBucketLeafGroup) bool {
		if lg == nil {
			return false
		}
		prefixPos := int(uint32(lg.minUnspent.Load()))
		leafCleared := false
		for k, ri := range lg.recIdxs {
			marked := st.isSpent(ri)
			beforePrefix := k < prefixPos
			if !marked && !beforePrefix {
				continue
			}
			if nm := idx.RecName(ri); nm != "" && !isSpent(nm) {
				if marked {
					st.clearSpent(ri)
				}
				leafCleared = true
			}
		}
		if leafCleared {
			lg.resetMinUnspentEpoch()
		}
		return leafCleared
	}
	clearedAny := false
	for _, rl := range rankedLeaves {
		if reconcileLeaf(&part.leaves[rl.leafIdx]) {
			clearedAny = true
		}
		if prefProj != nil {
			if plg := prefProj.byLeaf[rl.leafIdx]; plg != nil && reconcileLeaf(plg) {
				clearedAny = true
			}
		}
	}
	if clearedAny {
		idx.rewindAllCachedPartitions()
	}
	return clearedAny
}

func allPartitionSpent(part *shapeBucketPartition, st *shapeBucketIndexClaimState, rankedLeaves []shapeBucketRankedLeaf) bool {
	for _, rl := range rankedLeaves {
		lg := &part.leaves[rl.leafIdx]
		if lg.firstUnspentPos(st) < len(lg.recIdxs) {
			return false
		}
	}
	return true
}

// countSpentInIndex is a small helper for tests verifying index-wide spent bits.
func (idx *ShapeBucketIndex) countSpentInIndex() int {
	if idx == nil {
		return 0
	}
	st := idx.getOrInitClaimState()
	total := 0
	for i := range st.spentBits {
		total += bits.OnesCount64(st.spentBits[i].Load())
	}
	return total
}
