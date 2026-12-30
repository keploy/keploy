package integrations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	// DefaultBodyKeyMaxRouteBytes bounds one route's body-key hash index at 4 MiB.
	DefaultBodyKeyMaxRouteBytes int64 = 4 << 20
	// DefaultBodyKeyMaxTotalBytes bounds all body-key indexes kept on one store at 16 MiB.
	DefaultBodyKeyMaxTotalBytes int64 = 16 << 20
	// DefaultBodyKeyMaxRoutes bounds the number of cached route entries per store.
	DefaultBodyKeyMaxRoutes = 128
	// MaxBodyKeyLoadLimit is the hard upper bound on recordings hydrated per LoadBodyKeyCandidates call.
	MaxBodyKeyLoadLimit = 64

	bodyKeySmallBucketCap      = 64
	bodyKeyMaxTemplateReps     = 21
	bodyKeyMaxMarkedInline     = 256
	bodyKeyMaxUnindexedInline  = 64
	bodyKeyMaxConcurrentBuilds = 4
	bodyKeyMarkerBytes         = 128
	bodyKeyRecMetaBytes        = 32
	bodyKeyMaxJSONDepth        = 16
	bodyKeyMaxJSONNodes        = 1024
)

// BodyKeyStats collects atomic counters for body-key index builds and lookups.
type BodyKeyStats struct {
	Builds            atomic.Int64
	CacheHits         atomic.Int64
	SingleflightWaits atomic.Int64
	OverCapBuilds     atomic.Int64
	KeyHits           atomic.Int64
	KeyMisses         atomic.Int64
	FallbackCalls     atomic.Int64
	CandidateLoads    atomic.Int64
}

// BodyKeyExtracted describes the key material extracted from one recording by
// a protocol-specific extractor function.
type BodyKeyExtracted struct {
	// PrimaryKey is the 128-bit hash of the canonical request shape with
	// per-call dynamic values removed while retaining business identifiers.
	PrimaryKey [16]byte
	// HasCoarseKey enables a single earliest fallback entry under CoarseKey
	// when a lookup misses PrimaryKey.
	HasCoarseKey bool
	CoarseKey    [16]byte
	// RawHash is an optional 64-bit hash of the unstripped request for fast
	// in-memory exact-request detection inside large buckets.
	RawHash uint64
	// HasTemplateHash enables per-bucket representative deduplication for large
	// buckets (>64 recordings) sharing identical request templates.
	HasTemplateHash bool
	TemplateHash    [32]byte
	// Skip excludes this recording from the index (e.g. non-replayable entries).
	Skip bool
	// Marked places this recording in the global marked list evaluated alongside
	// bucket candidates (e.g. noise-marked or redacted recordings).
	Marked bool
	// Unindexed places this recording in the small unindexed list so recordings
	// whose body cannot be keyed are still surfaced as candidates.
	Unindexed bool
	// RecUnix is the recording timestamp in Unix nanoseconds for deterministic
	// earliest-first ordering (0 sorts after known timestamps).
	RecUnix int64
}

// BodyKeyConfig configures loading or building a staging-scoped BodyKeyIndex.
type BodyKeyConfig struct {
	Kind          models.Kind
	ViewTag       string
	RouteKey      string
	MaxRouteBytes int64
	MaxTotalBytes int64
	MaxRoutes     int
	Stream        func(ctx context.Context, visit func(m *models.Mock) bool) error
	Extract       func(m *models.Mock) BodyKeyExtracted
	Stats         *BodyKeyStats
	Logger        *zap.Logger
}

// BodyKeyQuery carries the live request's key hashes for candidate lookup.
type BodyKeyQuery struct {
	PrimaryKey  [16]byte
	HasRawHash  bool
	RawHash     uint64
	AllowCoarse bool
	CoarseKey   [16]byte
}

// BodyKeyLookupResult returns candidate recording positions and names only;
// callers always run their full protocol comparison to decide whether a
// candidate matches.
type BodyKeyLookupResult struct {
	// Fallback is true when the index cannot narrow this lookup (over byte cap,
	// marked/unindexed overflow, or non-uniform bucket larger than the inline cap).
	// Callers must fall back to their full scan path and never treat Fallback as a refusal.
	// A plain miss (!HitPrimary && !Fallback) also requires the caller's normal scan
	// path unless the caller proves a miss is definitive for its protocol.
	Fallback                bool
	HitPrimary              bool
	BucketCount             int
	ExactCandidatePositions []uint32
	CandidatePositions      []uint32
	MarkedPositions         []uint32
	UnindexedPositions      []uint32
	HasCoarsePos            bool
	CoarseEarliestPos       uint32
	ExactCandidateNames     []string
	CandidateNames          []string
	MarkedNames             []string
	UnindexedNames          []string
	CoarseEarliestName      string
}

// BodyKeyLoadOpts configures bounded candidate hydration from disk or memory
// for the positions returned by BodyKeyIndex.Lookup.
type BodyKeyLoadOpts struct {
	// Limit caps the number of recordings loaded in one call (default and max 64).
	Limit int
	// PresentPauseFirst orders recordings from the current pause ahead of other
	// pauses while preserving earliest-recorded order within each group.
	PresentPauseFirst bool
	// Keys restricts off-heap window hydration via HydrateWindowMockByName when
	// Hydrate is nil.
	Keys []string
	// Hydrate optionally overrides how a recording name is loaded (for example,
	// checking a resident pool before falling back to HydrateWindowMockByName).
	// When nil, LoadBodyKeyCandidates calls HydrateWindowMockByName directly.
	Hydrate func(name string) (*models.Mock, error)
	// Stats optionally records the number of candidate hydrations performed.
	Stats *BodyKeyStats
}

type bodyKeyRecMeta struct {
	nameOff    uint32
	nameLen    uint16
	pauseIdx   int32
	recUnix    int64
	rawReqHash uint64
}

type bodyKeyRepGroup struct {
	off   uint32
	count uint32
}

type bodyKeyBucket struct {
	off      uint32
	count    uint32
	repOff   uint32
	repCount uint16
	flags    uint16
}

type bodyKeyCoarseEntry struct {
	earliestIdx uint32
	earliestAt  int64
}

const (
	bodyKeyBucketUniformOverflow uint16 = 1 << iota
)

// BodyKeyIndex is an immutable, staging-scoped, pointer-free byte-bounded hash
// index mapping canonical request body hashes to candidate recording positions.
// It produces candidates only and never issues a match or refusal verdict.
type BodyKeyIndex struct {
	Kind              models.Kind
	RouteKey          string
	OverCap           bool
	Complete          bool
	MarkedOverflow    bool
	UnindexedOverflow bool

	estBytes       int64
	nameSlab       string
	recs           []bodyKeyRecMeta
	postings       []uint32
	buckets        map[[16]byte]bodyKeyBucket
	repGroups      []bodyKeyRepGroup
	coarseEarliest map[[16]byte]bodyKeyCoarseEntry
	globalMarked   []uint32
	unindexed      []uint32

	hits      atomic.Int64
	misses    atomic.Int64
	fallbacks atomic.Int64
}

// NumRecs returns the number of recordings indexed.
func (idx *BodyKeyIndex) NumRecs() int {
	if idx == nil {
		return 0
	}
	return len(idx.recs)
}

// EstimatedBytes returns the accounted heap footprint of idx in bytes.
func (idx *BodyKeyIndex) EstimatedBytes() int64 {
	if idx == nil {
		return 0
	}
	return idx.estBytes
}

// IsOverCap reports whether the route exceeded MaxRouteBytes during build.
func (idx *BodyKeyIndex) IsOverCap() bool {
	return idx != nil && idx.OverCap
}

// RecName returns the recording name at pos as a zero-allocation substring of
// the immutable name slab.
func (idx *BodyKeyIndex) RecName(pos uint32) string {
	if idx == nil || int(pos) >= len(idx.recs) {
		return ""
	}
	r := idx.recs[pos]
	if r.nameLen == 0 || int(r.nameOff)+int(r.nameLen) > len(idx.nameSlab) {
		return ""
	}
	return idx.nameSlab[r.nameOff : r.nameOff+uint32(r.nameLen)]
}

// RecPauseIdx returns the recorded pause index at pos, or -1 if the recording
// has no pause or belongs to a recorded test window.
func (idx *BodyKeyIndex) RecPauseIdx(pos uint32) int {
	if idx == nil || int(pos) >= len(idx.recs) {
		return -1
	}
	return int(idx.recs[pos].pauseIdx)
}

// RecUnix returns the recorded timestamp (Unix nanoseconds) at pos, or 0 if unset.
func (idx *BodyKeyIndex) RecUnix(pos uint32) int64 {
	if idx == nil || int(pos) >= len(idx.recs) {
		return 0
	}
	return idx.recs[pos].recUnix
}

// StatsSnapshot returns the index-local cumulative lookup counts.
func (idx *BodyKeyIndex) StatsSnapshot() (hits, misses, fallbacks int64) {
	if idx == nil {
		return 0, 0, 0
	}
	return idx.hits.Load(), idx.misses.Load(), idx.fallbacks.Load()
}

func bodyKeyShouldLogCount(n int64) bool {
	if n == 1 || n == 16 || n == 64 || n == 256 {
		return true
	}
	return n > 256 && (n&(n-1)) == 0
}

func bodyKeyRouteHashHex(kind models.Kind, routeKey string) string {
	sum := sha256.Sum256([]byte(string(kind) + "\x00" + routeKey))
	return hex.EncodeToString(sum[:8])
}

func (idx *BodyKeyIndex) lessRec(a, b uint32) bool {
	ra, rb := idx.recs[a], idx.recs[b]
	return bodyKeyEarlierUnix(ra.recUnix, rb.recUnix, bodyKeySlabNameAt(idx.nameSlab, ra), bodyKeySlabNameAt(idx.nameSlab, rb))
}

func (idx *BodyKeyIndex) collectExactCandidates(span bodyKeyBucket, rawHash uint64, used func(name string) bool) []uint32 {
	type pauseSlot struct {
		pauseIdx    int32
		hasEarliest bool
		earliest    uint32
		hasLatest   bool
		latest      uint32
		hasUnused   bool
		unused      uint32
	}
	var slots []pauseSlot
	var allUnused []uint32
	var allMatched []uint32

	end := span.off + span.count
	for pos := span.off; pos < end; pos++ {
		ri := idx.postings[pos]
		r := idx.recs[ri]
		if r.rawReqHash != rawHash {
			continue
		}
		nm := bodyKeySlabNameAt(idx.nameSlab, r)
		if nm == "" {
			continue
		}
		isUnused := used == nil || !used(nm)
		slotIdx := -1
		for i := range slots {
			if slots[i].pauseIdx == r.pauseIdx {
				slotIdx = i
				break
			}
		}
		if slotIdx < 0 {
			slots = append(slots, pauseSlot{pauseIdx: r.pauseIdx})
			slotIdx = len(slots) - 1
		}
		sl := &slots[slotIdx]
		if !sl.hasEarliest || idx.lessRec(ri, sl.earliest) {
			sl.earliest = ri
			sl.hasEarliest = true
		}
		if !sl.hasLatest || idx.lessRec(sl.latest, ri) {
			sl.latest = ri
			sl.hasLatest = true
		}
		if isUnused && (!sl.hasUnused || idx.lessRec(ri, sl.unused)) {
			sl.unused = ri
			sl.hasUnused = true
		}
		if isUnused {
			allUnused = append(allUnused, ri)
		}
		allMatched = append(allMatched, ri)
	}
	if len(allMatched) == 0 {
		return nil
	}

	out := make([]uint32, 0, bodyKeySmallBucketCap)
	seen := make(map[uint32]struct{}, bodyKeySmallBucketCap)
	add := func(ri uint32) bool {
		if len(out) >= bodyKeySmallBucketCap {
			return false
		}
		if _, dup := seen[ri]; dup {
			return true
		}
		seen[ri] = struct{}{}
		out = append(out, ri)
		return true
	}

	// Ensure every pause with an exact match contributes its earliest unused,
	// latest, and earliest representative first so later pauses and terminal
	// poll states are never starved by >64 exact matches.
	if len(slots) > 1 {
		sort.Slice(slots, func(i, j int) bool {
			return idx.lessRec(slots[i].earliest, slots[j].earliest)
		})
	}
	for i := range slots {
		if slots[i].hasUnused {
			if !add(slots[i].unused) {
				break
			}
		}
	}
	for i := range slots {
		if slots[i].hasLatest {
			if !add(slots[i].latest) {
				break
			}
		}
	}
	for i := range slots {
		if slots[i].hasEarliest {
			if !add(slots[i].earliest) {
				break
			}
		}
	}
	if len(out) < bodyKeySmallBucketCap && len(allUnused) > 0 {
		if len(allUnused) > 1 {
			sort.Slice(allUnused, func(i, j int) bool {
				return idx.lessRec(allUnused[i], allUnused[j])
			})
		}
		for _, ri := range allUnused {
			if !add(ri) {
				break
			}
		}
	}
	if len(out) < bodyKeySmallBucketCap {
		if len(allMatched) > 1 {
			sort.Slice(allMatched, func(i, j int) bool {
				return idx.lessRec(allMatched[i], allMatched[j])
			})
		}
		for _, ri := range allMatched {
			if !add(ri) {
				break
			}
		}
	}
	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool {
			return idx.lessRec(out[i], out[j])
		})
	}
	return out
}

// Lookup returns candidate recording positions and names for q.
// Callers must pass a non-nil used predicate for large buckets (>64); passing
// nil forces Fallback=true on buckets >64 so unused recordings are never hidden.
// used must return true for any recording the caller would skip (already
// consumed, in-flight, excluded, or belonging to another user) so concurrent
// pollers do not advance past pending entries early.
// On large uniform buckets (>64), Lookup returns the earliest representative,
// latest representative, and earliest unused recording per (pause, template)
// group (<=63 total candidates). When all matching recordings are spent, the
// latest representative remains present so terminal poll responses stay visible.
// When res.Fallback is true, or when every returned candidate is rejected by
// the caller's full comparison, the caller must run its normal scan path without
// refusing. A plain miss (!res.HitPrimary && !res.Fallback) likewise requires
// the caller's normal scan path unless the caller proves a miss is definitive
// for its protocol.
func (idx *BodyKeyIndex) Lookup(q BodyKeyQuery, used func(name string) bool, stats *BodyKeyStats, logger *zap.Logger) BodyKeyLookupResult {
	if idx == nil || !idx.Complete || idx.OverCap || idx.MarkedOverflow || idx.UnindexedOverflow {
		if stats != nil {
			stats.FallbackCalls.Add(1)
		}
		if idx != nil {
			n := idx.fallbacks.Add(1)
			if logger != nil && bodyKeyShouldLogCount(n) {
				logger.Debug("body-key index fallback",
					zap.String("kind", string(idx.Kind)),
					zap.String("route_hash", bodyKeyRouteHashHex(idx.Kind, idx.RouteKey)),
					zap.Bool("over_cap", idx.OverCap),
					zap.Bool("marked_overflow", idx.MarkedOverflow),
					zap.Bool("unindexed_overflow", idx.UnindexedOverflow),
					zap.Int64("hits", idx.hits.Load()),
					zap.Int64("misses", idx.misses.Load()),
					zap.Int64("fallbacks", n),
				)
			}
		}
		return BodyKeyLookupResult{Fallback: true}
	}

	var res BodyKeyLookupResult
	if len(idx.globalMarked) > 0 {
		res.MarkedPositions = append([]uint32(nil), idx.globalMarked...)
		res.MarkedNames = make([]string, 0, len(idx.globalMarked))
		for _, ri := range idx.globalMarked {
			if nm := idx.RecName(ri); nm != "" {
				res.MarkedNames = append(res.MarkedNames, nm)
			}
		}
	}
	if len(idx.unindexed) > 0 {
		res.UnindexedPositions = append([]uint32(nil), idx.unindexed...)
		res.UnindexedNames = make([]string, 0, len(idx.unindexed))
		for _, ri := range idx.unindexed {
			if nm := idx.RecName(ri); nm != "" {
				res.UnindexedNames = append(res.UnindexedNames, nm)
			}
		}
	}

	span, hitPrimary := idx.buckets[q.PrimaryKey]
	if hitPrimary && span.count > 0 {
		res.HitPrimary = true
		res.BucketCount = int(span.count)

		var candIdxs []uint32
		if span.count <= bodyKeySmallBucketCap {
			candIdxs = idx.postings[span.off : span.off+span.count]
		} else if used != nil && span.flags&bodyKeyBucketUniformOverflow == 0 && span.repCount > 0 {
			groups := idx.repGroups[span.repOff : span.repOff+uint32(span.repCount)]
			picked := make([]uint32, 0, len(groups)*3)
			for _, g := range groups {
				grp := idx.postings[g.off : g.off+g.count]
				if len(grp) == 0 {
					continue
				}
				firstRep := grp[0]
				lastRep := grp[len(grp)-1]
				picked = append(picked, firstRep)
				if lastRep != firstRep {
					picked = append(picked, lastRep)
				}
				for _, ri := range grp {
					nm := idx.RecName(ri)
					if nm != "" && !used(nm) {
						if ri != firstRep && ri != lastRep {
							picked = append(picked, ri)
						}
						break
					}
				}
			}
			if len(picked) > 1 {
				sort.Slice(picked, func(i, j int) bool {
					return idx.lessRec(picked[i], picked[j])
				})
			}
			candIdxs = picked
		} else {
			res.Fallback = true
			if stats != nil {
				stats.FallbackCalls.Add(1)
			}
			n := idx.fallbacks.Add(1)
			if logger != nil && bodyKeyShouldLogCount(n) {
				logger.Debug("body-key index large bucket fallback",
					zap.String("kind", string(idx.Kind)),
					zap.String("route_hash", bodyKeyRouteHashHex(idx.Kind, idx.RouteKey)),
					zap.Int("bucket_count", int(span.count)),
					zap.Bool("used_nil", used == nil),
					zap.Int64("hits", idx.hits.Load()),
					zap.Int64("misses", idx.misses.Load()),
					zap.Int64("fallbacks", n),
				)
			}
			return res
		}

		if q.HasRawHash {
			exactIdxs := idx.collectExactCandidates(span, q.RawHash, used)
			if len(exactIdxs) > 0 {
				res.ExactCandidatePositions = exactIdxs
				res.ExactCandidateNames = make([]string, 0, len(exactIdxs))
				for _, ri := range exactIdxs {
					if nm := idx.RecName(ri); nm != "" {
						res.ExactCandidateNames = append(res.ExactCandidateNames, nm)
					}
				}
			}
		}

		if len(candIdxs) > 0 {
			res.CandidatePositions = append([]uint32(nil), candIdxs...)
			res.CandidateNames = make([]string, 0, len(candIdxs))
			for _, ri := range candIdxs {
				if nm := idx.RecName(ri); nm != "" {
					res.CandidateNames = append(res.CandidateNames, nm)
				}
			}
		}

		if stats != nil {
			stats.KeyHits.Add(1)
		}
		n := idx.hits.Add(1)
		if logger != nil && bodyKeyShouldLogCount(n) {
			logger.Debug("body-key index lookup hit",
				zap.String("kind", string(idx.Kind)),
				zap.String("route_hash", bodyKeyRouteHashHex(idx.Kind, idx.RouteKey)),
				zap.Int("bucket_count", res.BucketCount),
				zap.Int("candidates", len(res.CandidatePositions)),
				zap.Int64("hits", n),
				zap.Int64("misses", idx.misses.Load()),
				zap.Int64("fallbacks", idx.fallbacks.Load()),
			)
		}
		return res
	}

	if q.AllowCoarse && len(idx.coarseEarliest) > 0 {
		if ce, ok := idx.coarseEarliest[q.CoarseKey]; ok {
			res.HasCoarsePos = true
			res.CoarseEarliestPos = ce.earliestIdx
			res.CoarseEarliestName = idx.RecName(ce.earliestIdx)
		}
	}
	if stats != nil {
		stats.KeyMisses.Add(1)
	}
	n := idx.misses.Add(1)
	if logger != nil && bodyKeyShouldLogCount(n) {
		logger.Debug("body-key index lookup miss",
			zap.String("kind", string(idx.Kind)),
			zap.String("route_hash", bodyKeyRouteHashHex(idx.Kind, idx.RouteKey)),
			zap.Bool("has_coarse", res.HasCoarsePos),
			zap.Int64("hits", idx.hits.Load()),
			zap.Int64("misses", n),
			zap.Int64("fallbacks", idx.fallbacks.Load()),
		)
	}
	return res
}

// LoadBodyKeyCandidates hydrates at most opts.Limit (capped at 64) recordings
// for the given index positions directly by name, in earliest-recorded order
// with present-pause recordings first when opts.PresentPauseFirst is set
// (present pause first in recorded order, then all other pauses -- both earlier
// and later -- in recorded order, so callers can confirm bare-receipt writes
// differing only by request ID from any pause without per-protocol ordering).
// The returned truncated flag is true whenever the deduplicated valid candidate
// list exceeded the effective limit and had to be cut.
// It never streams the full cohort from disk.
func LoadBodyKeyCandidates(
	ctx context.Context,
	db MockMemDb,
	idx *BodyKeyIndex,
	positions []uint32,
	opts BodyKeyLoadOpts,
) ([]*models.Mock, bool, error) {
	if idx == nil || len(positions) == 0 {
		return nil, false, nil
	}
	limit := opts.Limit
	if limit <= 0 || limit > MaxBodyKeyLoadLimit {
		limit = MaxBodyKeyLoadLimit
	}

	// Deduplicate valid positions.
	ordered := make([]uint32, 0, len(positions))
	seen := make(map[uint32]struct{}, len(positions))
	for _, pos := range positions {
		if int(pos) >= len(idx.recs) {
			continue
		}
		if _, dup := seen[pos]; dup {
			continue
		}
		seen[pos] = struct{}{}
		ordered = append(ordered, pos)
	}
	if len(ordered) == 0 {
		return nil, false, nil
	}

	curPause := 0
	hasCurPause := false
	if opts.PresentPauseFirst && db != nil {
		if cp, _, okP := CurrentPauseIndex(db); okP && cp >= 0 {
			curPause = cp
			hasCurPause = true
		}
	}

	if len(ordered) > 1 {
		sort.Slice(ordered, func(i, j int) bool {
			ai, aj := ordered[i], ordered[j]
			ra, rb := idx.recs[ai], idx.recs[aj]
			if hasCurPause {
				aCur := int(ra.pauseIdx) == curPause
				bCur := int(rb.pauseIdx) == curPause
				if aCur != bCur {
					return aCur
				}
			}
			return bodyKeyEarlierUnix(ra.recUnix, rb.recUnix, bodyKeySlabNameAt(idx.nameSlab, ra), bodyKeySlabNameAt(idx.nameSlab, rb))
		})
	}

	truncated := false
	if len(ordered) > limit {
		ordered = ordered[:limit]
		truncated = true
	}

	hydrate := opts.Hydrate
	if hydrate == nil {
		if db == nil {
			return nil, truncated, nil
		}
		kind := idx.Kind
		keys := opts.Keys
		hydrate = func(name string) (*models.Mock, error) {
			return HydrateWindowMockByName(db, kind, keys, name)
		}
	}

	out := make([]*models.Mock, 0, len(ordered))
	for _, pos := range ordered {
		if ctx != nil && ctx.Err() != nil {
			return nil, truncated, ctx.Err()
		}
		nm := idx.RecName(pos)
		if nm == "" {
			continue
		}
		if opts.Stats != nil {
			opts.Stats.CandidateLoads.Add(1)
		}
		m, err := hydrate(nm)
		if err != nil {
			return nil, truncated, err
		}
		if m != nil {
			out = append(out, m)
		}
	}
	return out, truncated, nil
}

// OrderBodyKeyMocksPresentPauseFirst returns a copy of mocks ordered using the
// shared pause order: recordings from the present pause first (in recorded
// order), followed by recordings from all other pauses (both earlier and later)
// in recorded order. The input slice is not modified.
func OrderBodyKeyMocksPresentPauseFirst(db MockMemDb, mocks []*models.Mock) []*models.Mock {
	if len(mocks) <= 1 {
		if len(mocks) == 0 {
			return nil
		}
		return []*models.Mock{mocks[0]}
	}
	out := append([]*models.Mock(nil), mocks...)
	curPause := -1
	var sched *models.WindowSchedule
	hasCurPause := false
	if db != nil {
		if cp, sc, okP := CurrentPauseIndex(db); okP && cp >= 0 && sc != nil {
			curPause = cp
			sched = sc
			hasCurPause = true
		}
	}
	mockUnix := func(m *models.Mock) int64 {
		if m == nil {
			return 0
		}
		if at := models.PlaceOf(m); !at.IsZero() {
			return at.UnixNano()
		}
		if !m.Spec.ReqTimestampMock.IsZero() {
			return m.Spec.ReqTimestampMock.UnixNano()
		}
		return 0
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a == nil || b == nil {
			return a != nil
		}
		if hasCurPause {
			pa, oka := RecordingPauseIndex(sched, a)
			pb, okb := RecordingPauseIndex(sched, b)
			aCur := oka && pa == curPause
			bCur := okb && pb == curPause
			if aCur != bCur {
				return aCur
			}
		}
		return bodyKeyEarlierUnix(mockUnix(a), mockUnix(b), a.Name, b.Name)
	})
	return out
}

// AllowAnyPauseReceiptWrite reports whether a write recording mk from any pause
// (including a later pause) may confirm a live write when only the request ID
// differs and the recorded response is a bare receipt. Pass isBareReceipt=true
// when the caller already verified its protocol's receipt-only response; when
// false, the built-in receipt detector is checked.
func AllowAnyPauseReceiptWrite(db MockMemDb, mk *models.Mock, isBareReceipt, onlyRequestIDDiffers bool) bool {
	if mk == nil || !onlyRequestIDDiffers {
		return false
	}
	if outsideGuardBypassed(db) {
		return true
	}
	return isBareReceipt || isReceiptOnlyWriteMock(mk)
}

type bodyKeyStoreSlot struct{}

type bodyKeyStoreKey struct {
	recGen      uint64
	structGen   uint64
	rulesGen    uint64
	beforeFirst bool
	kind        models.Kind
	routeHash   [32]byte
}

type bodyKeyStagingSnap struct {
	recGen      uint64
	structGen   uint64
	rulesGen    uint64
	beforeFirst bool
	kept        bool
}

// captureBodyKeyStagingSnap keys the body-key cache solely on structural
// generations (RecordedSetGen and StructuralStagingGeneration, falling back to
// StagingEpoch) plus rule generation and before-first-test state. It never reads
// StagingGenerationOf or OutsidePoolRevision so consuming recordings never
// invalidates or rebuilds the index.
func captureBodyKeyStagingSnap(db, base MockMemDb) bodyKeyStagingSnap {
	recGen, hasRec := RecordedSetGenOf(db)
	if !hasRec && base != nil && base != db {
		recGen, hasRec = RecordedSetGenOf(base)
	}
	var structGen uint64
	hasStruct := false
	if r, ok := db.(StructuralStagingGenerationReader); ok {
		structGen, hasStruct = r.StructuralStagingGeneration(), true
	} else if base != nil && base != db {
		if r, ok := base.(StructuralStagingGenerationReader); ok {
			structGen, hasStruct = r.StructuralStagingGeneration(), true
		}
	}
	if !hasStruct {
		if ep, ok := StagingEpochOf(db); ok {
			structGen, hasStruct = ep, true
		} else if base != nil && base != db {
			if ep, ok := StagingEpochOf(base); ok {
				structGen, hasStruct = ep, true
			}
		}
	}
	kept := (!hasRec || (recGen != 0 && KeptGeneration(recGen))) &&
		(!hasStruct || (structGen != 0 && KeptGeneration(structGen)))
	return bodyKeyStagingSnap{
		recGen:      recGen,
		structGen:   structGen,
		rulesGen:    models.MockRulesGeneration(),
		beforeFirst: shapeBucketBeforeFirstOn(db, base),
		kept:        kept,
	}
}

type bodyKeyInFlight struct {
	done chan struct{}
	idx  *BodyKeyIndex
	ok   bool
	err  error
}

type bodyKeyStore struct {
	mu            sync.Mutex
	hooked        bool
	recGen        uint64
	structGen     uint64
	rulesGen      uint64
	hasSnap       bool
	maxTotalBytes int64
	totalBytes    int64
	entries       map[bodyKeyStoreKey]*BodyKeyIndex
	order         []bodyKeyStoreKey
	inFlight      map[bodyKeyStoreKey]*bodyKeyInFlight
	loggedCap     map[bodyKeyStoreKey]struct{}
	buildSem      chan struct{}
}

func getBodyKeyStore(base MockMemDb) *bodyKeyStore {
	if base == nil {
		return nil
	}
	raw, kept := Keep(base, bodyKeyStoreSlot{}, func() any {
		return &bodyKeyStore{
			maxTotalBytes: DefaultBodyKeyMaxTotalBytes,
			entries:       make(map[bodyKeyStoreKey]*BodyKeyIndex),
			inFlight:      make(map[bodyKeyStoreKey]*bodyKeyInFlight),
			loggedCap:     make(map[bodyKeyStoreKey]struct{}),
			buildSem:      make(chan struct{}, bodyKeyMaxConcurrentBuilds),
		}
	})
	if !kept {
		return nil
	}
	st, ok := raw.(*bodyKeyStore)
	if !ok || st == nil {
		return nil
	}
	// Register WhenRestaged outside st.mu: on a closed MockManager, WhenRestaged
	// invokes clearAll synchronously on the caller's goroutine.
	st.mu.Lock()
	needHook := !st.hooked
	if needHook {
		st.hooked = true
	}
	st.mu.Unlock()
	if needHook {
		WhenRestaged(base, bodyKeyStoreSlot{}, func() {
			st.clearAll()
		})
	}
	return st
}

func (st *bodyKeyStore) clearAll() {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.entries = make(map[bodyKeyStoreKey]*BodyKeyIndex)
	st.order = nil
	st.totalBytes = 0
	st.hasSnap = false
	st.hooked = false
	st.loggedCap = make(map[bodyKeyStoreKey]struct{})
	st.mu.Unlock()
}

func (st *bodyKeyStore) syncStagingLocked(recGen, structGen, rulesGen uint64) {
	if st.hasSnap && st.recGen == recGen && st.structGen == structGen && st.rulesGen == rulesGen {
		return
	}
	st.entries = make(map[bodyKeyStoreKey]*BodyKeyIndex)
	st.order = nil
	st.totalBytes = 0
	st.loggedCap = make(map[bodyKeyStoreKey]struct{})
	st.recGen = recGen
	st.structGen = structGen
	st.rulesGen = rulesGen
	st.hasSnap = true
}

// BodyKeyStoreEntryCount returns the number of cached route indexes currently
// retained on db's staging-scoped body-key store (intended for tests and diagnostics).
func BodyKeyStoreEntryCount(db MockMemDb) int {
	if db == nil {
		return 0
	}
	base := unwrapShapeScanBase(db)
	if base == nil {
		return 0
	}
	st := getBodyKeyStore(base)
	if st == nil {
		return 0
	}
	st.mu.Lock()
	n := len(st.entries)
	st.mu.Unlock()
	return n
}

func (st *bodyKeyStore) evictOldestExceptLocked(keep bodyKeyStoreKey) bool {
	for i := 0; i < len(st.order); i++ {
		cand := st.order[i]
		if cand == keep {
			continue
		}
		st.order = append(st.order[:i], st.order[i+1:]...)
		if old, ok := st.entries[cand]; ok {
			delete(st.entries, cand)
			if old != nil {
				st.totalBytes -= bodyKeyAccountedBytes(old)
				if st.totalBytes < 0 {
					st.totalBytes = 0
				}
			}
			return true
		}
		i--
	}
	return false
}

func bodyKeyAccountedBytes(idx *BodyKeyIndex) int64 {
	if idx == nil || idx.OverCap || !idx.Complete || idx.estBytes < bodyKeyMarkerBytes {
		return bodyKeyMarkerBytes
	}
	return idx.estBytes
}

func (st *bodyKeyStore) storeEntryLocked(key bodyKeyStoreKey, idx *BodyKeyIndex, maxRoutes int, maxTotalBytes int64) {
	if idx == nil {
		return
	}
	limitTotal := st.maxTotalBytes
	if limitTotal <= 0 || limitTotal > DefaultBodyKeyMaxTotalBytes {
		limitTotal = DefaultBodyKeyMaxTotalBytes
	}
	if maxTotalBytes > 0 && maxTotalBytes < limitTotal {
		limitTotal = maxTotalBytes
	}
	entryBytes := bodyKeyAccountedBytes(idx)
	if entryBytes > limitTotal {
		return
	}
	if prev, exists := st.entries[key]; exists {
		if prev != nil {
			st.totalBytes -= bodyKeyAccountedBytes(prev)
			if st.totalBytes < 0 {
				st.totalBytes = 0
			}
		}
		delete(st.entries, key)
		for i, k := range st.order {
			if k == key {
				st.order = append(st.order[:i], st.order[i+1:]...)
				break
			}
		}
	}
	for (len(st.entries) >= maxRoutes || st.totalBytes+entryBytes > limitTotal) && len(st.order) > 0 {
		if !st.evictOldestExceptLocked(key) {
			break
		}
	}
	if len(st.entries) >= maxRoutes || st.totalBytes+entryBytes > limitTotal {
		return
	}
	st.entries[key] = idx
	st.order = append(st.order, key)
	st.totalBytes += entryBytes
}

func bodyKeyRouteHash(cfg BodyKeyConfig) [32]byte {
	var b strings.Builder
	b.Grow(len(cfg.RouteKey) + len(cfg.ViewTag) + 24)
	b.WriteString("bki:v1\x00r=")
	b.WriteString(cfg.RouteKey)
	b.WriteString("\x00v=")
	b.WriteString(cfg.ViewTag)
	fmt.Fprintf(&b, "\x00k=%s", string(cfg.Kind))
	return sha256.Sum256([]byte(b.String()))
}

func bodyKeyNormalizedLimits(cfg BodyKeyConfig) (maxRouteBytes, maxTotalBytes int64, maxRoutes int) {
	maxTotalBytes = cfg.MaxTotalBytes
	if maxTotalBytes <= 0 || maxTotalBytes > DefaultBodyKeyMaxTotalBytes {
		maxTotalBytes = DefaultBodyKeyMaxTotalBytes
	}
	maxRouteBytes = cfg.MaxRouteBytes
	if maxRouteBytes <= 0 {
		maxRouteBytes = DefaultBodyKeyMaxRouteBytes
	}
	if maxRouteBytes > maxTotalBytes {
		maxRouteBytes = maxTotalBytes
	}
	maxRoutes = cfg.MaxRoutes
	if maxRoutes <= 0 || maxRoutes > DefaultBodyKeyMaxRoutes {
		maxRoutes = DefaultBodyKeyMaxRoutes
	}
	return maxRouteBytes, maxTotalBytes, maxRoutes
}

// GetBodyKeyIndex returns an already-built BodyKeyIndex from the staging-scoped
// store without streaming or building.
func GetBodyKeyIndex(db MockMemDb, cfg BodyKeyConfig) (*BodyKeyIndex, bool) {
	if db == nil || cfg.RouteKey == "" {
		return nil, false
	}
	base := unwrapShapeScanBase(db)
	if base == nil || shapeBucketBypassedOn(db, base) {
		return nil, false
	}
	snap := captureBodyKeyStagingSnap(db, base)
	if !snap.kept {
		return nil, false
	}
	st := getBodyKeyStore(base)
	if st == nil {
		return nil, false
	}
	key := bodyKeyStoreKey{
		recGen:      snap.recGen,
		structGen:   snap.structGen,
		rulesGen:    snap.rulesGen,
		beforeFirst: snap.beforeFirst,
		kind:        cfg.Kind,
		routeHash:   bodyKeyRouteHash(cfg),
	}
	st.mu.Lock()
	st.syncStagingLocked(snap.recGen, snap.structGen, snap.rulesGen)
	idx, ok := st.entries[key]
	st.mu.Unlock()
	if ok && idx != nil {
		if cfg.Stats != nil {
			cfg.Stats.CacheHits.Add(1)
		}
		return idx, true
	}
	return nil, false
}

// BodyKeyBuilder accumulates a BodyKeyIndex incrementally during an existing
// index build pass so no second walk over disk recordings is needed.
type BodyKeyBuilder struct {
	db            MockMemDb
	base          MockMemDb
	cfg           BodyKeyConfig
	snap          bodyKeyStagingSnap
	sched         *models.WindowSchedule
	maxRouteBytes int64
	maxTotalBytes int64
	maxRoutes     int

	slab              strings.Builder
	recs              []bodyKeyRecMeta
	tempBuckets       map[[16]byte]*bodyKeyTempBucket
	coarse            map[[16]byte]bodyKeyCoarseEntry
	globalMarked      []uint32
	markedOverflow    bool
	unindexed         []uint32
	unindexedOverflow bool
	estBytes          int64
	overCap           bool
	disabled          bool
}

// NewBodyKeyBuilder creates a single-pass builder that can be fed recordings
// inside an existing index build loop and committed with Commit upon completion.
func NewBodyKeyBuilder(db MockMemDb, cfg BodyKeyConfig) *BodyKeyBuilder {
	b := &BodyKeyBuilder{
		db:  db,
		cfg: cfg,
	}
	if db == nil || cfg.Extract == nil || cfg.RouteKey == "" {
		b.disabled = true
		return b
	}
	base := unwrapShapeScanBase(db)
	if base == nil || shapeBucketBypassedOn(db, base) {
		b.disabled = true
		return b
	}
	snap := captureBodyKeyStagingSnap(db, base)
	if !snap.kept {
		b.disabled = true
		return b
	}
	maxRouteBytes, maxTotalBytes, maxRoutes := bodyKeyNormalizedLimits(cfg)
	_, sched, _ := CurrentPauseIndex(db)
	if sched == nil && base != db {
		_, sched, _ = CurrentPauseIndex(base)
	}
	b.base = base
	b.snap = snap
	b.sched = sched
	b.maxRouteBytes = maxRouteBytes
	b.maxTotalBytes = maxTotalBytes
	b.maxRoutes = maxRoutes
	b.recs = make([]bodyKeyRecMeta, 0, 256)
	b.tempBuckets = make(map[[16]byte]*bodyKeyTempBucket, 64)
	b.coarse = make(map[[16]byte]bodyKeyCoarseEntry, 16)
	return b
}

// Add indexes one recording into the builder in O(1) amortized time.
func (b *BodyKeyBuilder) Add(m *models.Mock) {
	if b == nil || b.disabled || b.overCap || m == nil {
		return
	}
	ext := b.cfg.Extract(m)
	if ext.Skip {
		return
	}
	nameLen := len(m.Name)
	if nameLen > 0xFFFF {
		nameLen = 0xFFFF
	}
	nameOff := uint32(b.slab.Len())
	if nameLen > 0 {
		b.slab.WriteString(m.Name[:nameLen])
	}
	pauseIdx := int32(-1)
	if b.sched != nil {
		if rp, okP := RecordingPauseIndex(b.sched, m); okP {
			pauseIdx = int32(rp)
		}
	}
	ri := uint32(len(b.recs))
	b.recs = append(b.recs, bodyKeyRecMeta{
		nameOff:    nameOff,
		nameLen:    uint16(nameLen),
		pauseIdx:   pauseIdx,
		recUnix:    ext.RecUnix,
		rawReqHash: ext.RawHash,
	})
	b.estBytes += int64(nameLen) + bodyKeyRecMetaBytes
	if b.estBytes > b.maxRouteBytes {
		b.overCap = true
		return
	}

	if ext.Marked {
		if !b.markedOverflow {
			if len(b.globalMarked) < bodyKeyMaxMarkedInline {
				b.globalMarked = append(b.globalMarked, ri)
				b.estBytes += 4
			} else {
				b.markedOverflow = true
				b.globalMarked = nil
			}
		}
		return
	}

	if ext.Unindexed {
		if !b.unindexedOverflow {
			if len(b.unindexed) < bodyKeyMaxUnindexedInline {
				b.unindexed = append(b.unindexed, ri)
				b.estBytes += 4
			} else {
				b.unindexedOverflow = true
				b.unindexed = nil
			}
		}
		return
	}

	tb := b.tempBuckets[ext.PrimaryKey]
	if tb == nil {
		tb = &bodyKeyTempBucket{}
		b.tempBuckets[ext.PrimaryKey] = tb
		b.estBytes += 64
	}
	tb.indices = append(tb.indices, ri)
	b.estBytes += 4

	if !tb.uniformOverflow {
		if !ext.HasTemplateHash {
			// Any recording without a template hash makes large-bucket group
			// deduplication incomplete; mark overflow so >64 buckets fall back
			// instead of dropping un-templated recordings.
			tb.uniformOverflow = true
			tb.repKeys = nil
			tb.repGroups = nil
		} else {
			repKey := bodyKeyRepKey{pauseIdx: pauseIdx, hash: ext.TemplateHash}
			foundRep := -1
			for i := range tb.repKeys {
				if tb.repKeys[i] == repKey {
					foundRep = i
					break
				}
			}
			if foundRep >= 0 {
				tb.repGroups[foundRep] = append(tb.repGroups[foundRep], ri)
			} else if len(tb.repKeys) < bodyKeyMaxTemplateReps {
				tb.repKeys = append(tb.repKeys, repKey)
				tb.repGroups = append(tb.repGroups, []uint32{ri})
				b.estBytes += 8
			} else {
				tb.uniformOverflow = true
				tb.repKeys = nil
				tb.repGroups = nil
			}
		}
	}

	if ext.HasCoarseKey {
		ce, okC := b.coarse[ext.CoarseKey]
		if !okC {
			b.coarse[ext.CoarseKey] = bodyKeyCoarseEntry{earliestIdx: ri, earliestAt: ext.RecUnix}
			b.estBytes += 64
		} else if bodyKeyEarlierUnix(ext.RecUnix, ce.earliestAt, m.Name, bodyKeySlabNameAt(b.slab.String(), b.recs[ce.earliestIdx])) {
			b.coarse[ext.CoarseKey] = bodyKeyCoarseEntry{earliestIdx: ri, earliestAt: ext.RecUnix}
		}
	}

	if b.estBytes > b.maxRouteBytes {
		b.overCap = true
	}
}

func (b *BodyKeyBuilder) finalize() (*BodyKeyIndex, bool) {
	if b == nil || b.disabled {
		return nil, false
	}
	// Mark builder single-use so subsequent calls cannot mutate slices/maps
	// handed off to the published immutable BodyKeyIndex.
	b.disabled = true
	if b.cfg.Stats != nil {
		b.cfg.Stats.Builds.Add(1)
	}
	if b.overCap {
		if b.cfg.Stats != nil {
			b.cfg.Stats.OverCapBuilds.Add(1)
		}
		return &BodyKeyIndex{
			Kind:     b.cfg.Kind,
			RouteKey: b.cfg.RouteKey,
			OverCap:  true,
			Complete: true,
			estBytes: bodyKeyMarkerBytes,
		}, true
	}

	nameSlab := b.slab.String()
	totalPostings := 0
	totalRepGroups := 0
	for _, tb := range b.tempBuckets {
		totalPostings += len(tb.indices)
		if len(tb.indices) > bodyKeySmallBucketCap && !tb.uniformOverflow && len(tb.repGroups) > 0 {
			totalRepGroups += len(tb.repGroups)
		}
	}
	postings := make([]uint32, 0, totalPostings)
	repGroups := make([]bodyKeyRepGroup, 0, totalRepGroups)
	buckets := make(map[[16]byte]bodyKeyBucket, len(b.tempBuckets))

	lessRec := func(a, c uint32) bool {
		ra, rc := b.recs[a], b.recs[c]
		return bodyKeyEarlierUnix(ra.recUnix, rc.recUnix, bodyKeySlabNameAt(nameSlab, ra), bodyKeySlabNameAt(nameSlab, rc))
	}

	for k, tb := range b.tempBuckets {
		var bFlags uint16
		if tb.uniformOverflow {
			bFlags |= bodyKeyBucketUniformOverflow
		}
		off := uint32(len(postings))
		var repOff uint32
		var repCount uint16

		if len(tb.indices) > bodyKeySmallBucketCap && !tb.uniformOverflow && len(tb.repGroups) > 0 {
			// Partition the large uniform bucket's postings contiguously by
			// (pause, template) group, each group sorted earliest-first, so
			// Lookup can pick the earliest representative + earliest unused per
			// group without duplicating postings in memory.
			for i := range tb.repGroups {
				grp := tb.repGroups[i]
				if len(grp) > 1 {
					sort.Slice(grp, func(a, c int) bool {
						return lessRec(grp[a], grp[c])
					})
				}
			}
			if len(tb.repGroups) > 1 {
				sort.Slice(tb.repGroups, func(i, j int) bool {
					return lessRec(tb.repGroups[i][0], tb.repGroups[j][0])
				})
			}
			repOff = uint32(len(repGroups))
			for _, grp := range tb.repGroups {
				if len(grp) == 0 {
					continue
				}
				grpOff := uint32(len(postings))
				postings = append(postings, grp...)
				repGroups = append(repGroups, bodyKeyRepGroup{
					off:   grpOff,
					count: uint32(len(grp)),
				})
			}
			repCount = uint16(len(repGroups) - int(repOff))
		} else {
			if len(tb.indices) > 1 {
				sort.Slice(tb.indices, func(i, j int) bool {
					return lessRec(tb.indices[i], tb.indices[j])
				})
			}
			postings = append(postings, tb.indices...)
		}

		buckets[k] = bodyKeyBucket{
			off:      off,
			count:    uint32(len(tb.indices)),
			repOff:   repOff,
			repCount: repCount,
			flags:    bFlags,
		}
	}

	finalBytes := int64(len(nameSlab)) +
		int64(len(b.recs))*bodyKeyRecMetaBytes +
		int64(len(postings))*4 +
		int64(len(repGroups))*8 +
		int64(len(buckets))*64 +
		int64(len(b.coarse))*64 +
		int64(len(b.globalMarked))*4 +
		int64(len(b.unindexed))*4
	if finalBytes > b.maxRouteBytes {
		if b.cfg.Stats != nil {
			b.cfg.Stats.OverCapBuilds.Add(1)
		}
		return &BodyKeyIndex{
			Kind:     b.cfg.Kind,
			RouteKey: b.cfg.RouteKey,
			OverCap:  true,
			Complete: true,
			estBytes: bodyKeyMarkerBytes,
		}, true
	}

	return &BodyKeyIndex{
		Kind:              b.cfg.Kind,
		RouteKey:          b.cfg.RouteKey,
		Complete:          true,
		MarkedOverflow:    b.markedOverflow,
		UnindexedOverflow: b.unindexedOverflow,
		estBytes:          finalBytes,
		nameSlab:          nameSlab,
		recs:              b.recs,
		postings:          clipUint32(postings),
		buckets:           buckets,
		repGroups:         repGroups[:len(repGroups):len(repGroups)],
		coarseEarliest:    b.coarse,
		globalMarked:      clipUint32(b.globalMarked),
		unindexed:         clipUint32(b.unindexed),
	}, true
}

// Commit finalizes the builder and stores the immutable BodyKeyIndex in the
// staging-scoped Keep store so subsequent lookups hit without re-streaming.
func (b *BodyKeyBuilder) Commit() (*BodyKeyIndex, bool) {
	idx, ok := b.finalize()
	if !ok || idx == nil {
		return nil, false
	}
	st := getBodyKeyStore(b.base)
	if st == nil {
		return nil, false
	}
	snapAfter := captureBodyKeyStagingSnap(b.db, b.base)
	if !snapAfter.kept ||
		snapAfter.recGen != b.snap.recGen ||
		snapAfter.structGen != b.snap.structGen ||
		snapAfter.rulesGen != b.snap.rulesGen ||
		snapAfter.beforeFirst != b.snap.beforeFirst {
		return nil, false
	}
	key := bodyKeyStoreKey{
		recGen:      b.snap.recGen,
		structGen:   b.snap.structGen,
		rulesGen:    b.snap.rulesGen,
		beforeFirst: b.snap.beforeFirst,
		kind:        b.cfg.Kind,
		routeHash:   bodyKeyRouteHash(b.cfg),
	}
	shouldLogCap := false
	st.mu.Lock()
	st.syncStagingLocked(snapAfter.recGen, snapAfter.structGen, snapAfter.rulesGen)
	st.storeEntryLocked(key, idx, b.maxRoutes, b.maxTotalBytes)
	if idx.OverCap {
		if _, seen := st.loggedCap[key]; !seen {
			st.loggedCap[key] = struct{}{}
			shouldLogCap = true
		}
	}
	st.mu.Unlock()
	if shouldLogCap && b.cfg.Logger != nil {
		b.cfg.Logger.Info(
			"body-key index exceeded route byte cap; falling back to scan",
			zap.String("kind", string(b.cfg.Kind)),
			zap.String("route_hash", bodyKeyRouteHashHex(b.cfg.Kind, b.cfg.RouteKey)),
			zap.Int64("cap_bytes", b.maxRouteBytes),
		)
	}
	return idx, true
}

// WrapStreamWithBodyKeyBuilder wraps an existing index-build stream function so
// the BodyKeyIndex is populated in the same single pass without an extra disk walk.
// If the BodyKeyIndex for cfg is already cached, the wrapper delegates directly
// without rebuilding.
func WrapStreamWithBodyKeyBuilder(
	db MockMemDb,
	cfg BodyKeyConfig,
) func(ctx context.Context, visit func(m *models.Mock) bool) error {
	baseStream := cfg.Stream
	if baseStream == nil {
		return nil
	}
	return func(ctx context.Context, visit func(m *models.Mock) bool) error {
		if _, cached := GetBodyKeyIndex(db, cfg); cached {
			return baseStream(ctx, visit)
		}
		builder := NewBodyKeyBuilder(db, cfg)
		completed := true
		err := baseStream(ctx, func(m *models.Mock) bool {
			if ctx != nil && ctx.Err() != nil {
				completed = false
				return false
			}
			builder.Add(m)
			if !visit(m) {
				completed = false
				return false
			}
			return true
		})
		if err != nil {
			return err
		}
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if completed {
			builder.Commit()
		}
		return nil
	}
}

// LoadBodyKeyIndex returns the cached staging-scoped BodyKeyIndex for cfg,
// building it at most once per route via singleflight on first access.
// Returns (nil, false, nil) when indexing is bypassed or staging is in flux;
// callers must fall back to their normal scan path and never refuse on !ok.
func LoadBodyKeyIndex(ctx context.Context, db MockMemDb, cfg BodyKeyConfig) (*BodyKeyIndex, bool, error) {
	if db == nil || cfg.Stream == nil || cfg.Extract == nil || cfg.RouteKey == "" {
		return nil, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	base := unwrapShapeScanBase(db)
	if base == nil || shapeBucketBypassedOn(db, base) {
		return nil, false, nil
	}
	snap := captureBodyKeyStagingSnap(db, base)
	if !snap.kept {
		return nil, false, nil
	}
	st := getBodyKeyStore(base)
	if st == nil {
		return nil, false, nil
	}

	maxRouteBytes, maxTotalBytes, maxRoutes := bodyKeyNormalizedLimits(cfg)
	key := bodyKeyStoreKey{
		recGen:      snap.recGen,
		structGen:   snap.structGen,
		rulesGen:    snap.rulesGen,
		beforeFirst: snap.beforeFirst,
		kind:        cfg.Kind,
		routeHash:   bodyKeyRouteHash(cfg),
	}

	st.mu.Lock()
	st.syncStagingLocked(snap.recGen, snap.structGen, snap.rulesGen)
	if idx, ok := st.entries[key]; ok && idx != nil {
		st.mu.Unlock()
		if cfg.Stats != nil {
			cfg.Stats.CacheHits.Add(1)
		}
		return idx, true, nil
	}
	if call, ok := st.inFlight[key]; ok && call != nil {
		st.mu.Unlock()
		if cfg.Stats != nil {
			cfg.Stats.SingleflightWaits.Add(1)
		}
		if ctx != nil {
			select {
			case <-call.done:
				return call.idx, call.ok, call.err
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
		<-call.done
		return call.idx, call.ok, call.err
	}
	call := &bodyKeyInFlight{done: make(chan struct{})}
	st.inFlight[key] = call
	st.mu.Unlock()

	published := false
	defer func() {
		if !published {
			st.mu.Lock()
			if st.inFlight[key] == call {
				delete(st.inFlight, key)
			}
			call.idx = nil
			call.ok = false
			call.err = nil
			close(call.done)
			st.mu.Unlock()
		}
	}()

	var (
		idx *BodyKeyIndex
		ok  bool
		err error
	)
	var semHeld bool
	if ctx != nil {
		select {
		case st.buildSem <- struct{}{}:
			semHeld = true
		case <-ctx.Done():
			err = ctx.Err()
		}
	} else {
		st.buildSem <- struct{}{}
		semHeld = true
	}

	if semHeld {
		defer func() { <-st.buildSem }()
		builder := NewBodyKeyBuilder(db, cfg)
		completed := true
		err = cfg.Stream(ctx, func(m *models.Mock) bool {
			if ctx != nil && ctx.Err() != nil {
				completed = false
				return false
			}
			if builder.overCap {
				return false
			}
			builder.Add(m)
			return !builder.overCap
		})
		if err == nil && ctx != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		if err == nil && (completed || builder.overCap) {
			idx, ok = builder.finalize()
		}
	}

	var snapAfter bodyKeyStagingSnap
	if err == nil && ok && idx != nil {
		snapAfter = captureBodyKeyStagingSnap(db, base)
	}
	shouldLogCap := false
	st.mu.Lock()
	if st.inFlight[key] == call {
		delete(st.inFlight, key)
	}
	if err == nil && ok && idx != nil {
		if snapAfter.kept &&
			snapAfter.recGen == snap.recGen &&
			snapAfter.structGen == snap.structGen &&
			snapAfter.rulesGen == snap.rulesGen &&
			snapAfter.beforeFirst == snap.beforeFirst {
			st.syncStagingLocked(snapAfter.recGen, snapAfter.structGen, snapAfter.rulesGen)
			st.storeEntryLocked(key, idx, maxRoutes, maxTotalBytes)
			if idx.OverCap {
				if _, seen := st.loggedCap[key]; !seen {
					st.loggedCap[key] = struct{}{}
					shouldLogCap = true
				}
			}
		} else {
			ok = false
			idx = nil
		}
	}
	// Do not propagate a canceled leader's ctx.Err() to unrelated live waiters;
	// waiters receive (nil, false, nil) and cleanly fall back.
	waiterErr := err
	if ctx != nil && ctx.Err() != nil {
		waiterErr = nil
	}
	call.idx = idx
	call.ok = ok && waiterErr == nil
	call.err = waiterErr
	published = true
	close(call.done)
	st.mu.Unlock()

	if shouldLogCap && cfg.Logger != nil {
		cfg.Logger.Info(
			"body-key index exceeded route byte cap; falling back to scan",
			zap.String("kind", string(cfg.Kind)),
			zap.String("route_hash", bodyKeyRouteHashHex(cfg.Kind, cfg.RouteKey)),
			zap.Int64("cap_bytes", maxRouteBytes),
		)
	}
	return idx, ok, err
}

type bodyKeyRepKey struct {
	pauseIdx int32
	hash     [32]byte
}

type bodyKeyTempBucket struct {
	indices         []uint32
	repKeys         []bodyKeyRepKey
	repGroups       [][]uint32
	uniformOverflow bool
}

func bodyKeySlabNameAt(slab string, r bodyKeyRecMeta) string {
	if r.nameLen == 0 || int(r.nameOff)+int(r.nameLen) > len(slab) {
		return ""
	}
	return slab[r.nameOff : r.nameOff+uint32(r.nameLen)]
}

func bodyKeyEarlierUnix(aUnix, bUnix int64, aName, bName string) bool {
	if aUnix != bUnix {
		if aUnix == 0 {
			return false
		}
		if bUnix == 0 {
			return true
		}
		return aUnix < bUnix
	}
	return aName < bName
}

// BodyKeyJSONOpts customizes canonical JSON hashing for protocol-specific
// dynamic-value classification while supplying safe defaults.
// IsDateValue, IsWeekdayValue, and IsCounterValue receive the dotted JSON
// field path (for example, "order.created_at"). IsDynamicKey is checked with
// the dotted path first and, for non-"state" fields, also with the leaf key.
type BodyKeyJSONOpts struct {
	IsDynamicKey   func(key string) bool
	IsDateValue    func(fieldName, val string) bool
	IsWeekdayValue func(fieldName, val string) bool
	IsCounterValue func(fieldName, val string) bool
	MaxBodyBytes   int
}

// BodyKeyJSONResult holds the canonical hashes produced from a JSON payload.
type BodyKeyJSONResult struct {
	PrimaryKey       [16]byte
	FullSHA256       [32]byte
	DateWeekdayHash  [32]byte
	CoarseKey        [16]byte
	NonOpaqueIDCount int
	OK               bool
}

func defaultBodyKeyDynamicKey(fieldPath, leaf string) bool {
	return dynamicval.IsOpaqueTokenFieldName(fieldPath) ||
		dynamicval.IsCredentialFieldName(fieldPath) ||
		HasLockOwnerOrTimeField(leaf)
}

// isBodyKeyPerCallRequestIDKey reports whether leaf is a true per-call
// request, trace, span, correlation, idempotency, or nonce field whose literal
// value may disappear from both PrimaryKey and DateWeekdayHash. Every other
// stripped dynamic field (such as session_id, sid, sign, mac, or *_token) is
// folded into DateWeekdayHash so distinct values stay distinguishable in large
// buckets.
func isBodyKeyPerCallRequestIDKey(leaf string) bool {
	low := strings.ToLower(strings.TrimSpace(leaf))
	switch low {
	case "request_id", "request-id", "requestid", "req_id", "reqid",
		"x-request-id", "x_request_id", "x-amzn-requestid", "x-amz-request-id",
		"trace_id", "trace-id", "traceid", "x-trace-id", "x-b3-traceid", "traceparent", "tracestate",
		"span_id", "span-id", "spanid", "x-span-id", "x-b3-spanid",
		"correlation_id", "correlation-id", "correlationid", "x-correlation-id",
		"idempotency_key", "idempotency-key", "idempotencykey", "x-idempotency-key",
		"nonce", "csrf", "xsrf", "jti":
		return true
	}
	return false
}

func writeDroppedScalarToDWHash(dwHash hash.Hash, tag byte, fieldPath string, child any) {
	if dwHash == nil {
		return
	}
	_, _ = dwHash.Write([]byte{tag})
	_, _ = dwHash.Write([]byte(fieldPath))
	_, _ = dwHash.Write([]byte{0})
	switch v := child.(type) {
	case nil:
		_, _ = dwHash.Write([]byte{'N', 0})
	case bool:
		if v {
			_, _ = dwHash.Write([]byte{'T', 0})
		} else {
			_, _ = dwHash.Write([]byte{'F', 0})
		}
	case json.Number:
		_, _ = dwHash.Write([]byte{'#'})
		_, _ = dwHash.Write([]byte(bodyKeyCanonicalNumber(v.String())))
		_, _ = dwHash.Write([]byte{0})
	case string:
		_, _ = dwHash.Write([]byte{'V'})
		_, _ = dwHash.Write([]byte(strings.TrimSpace(v)))
		_, _ = dwHash.Write([]byte{0})
	}
}

func bodyKeyLooksLikeTokenValue(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 16 {
		return false
	}
	if defaultBodyKeyNonOpaqueID(s) ||
		dynamicval.IsJWT(s) ||
		dynamicval.IsBase64Token(s) ||
		dynamicval.IsHighEntropyOpaqueToken(s) {
		return true
	}
	if len(s) <= 128 {
		allHex := true
		hasDigit := false
		hasAlpha := false
		var seen uint32
		distinct := 0
		for i := 0; i < len(s); i++ {
			c := s[i]
			var idx uint32
			switch {
			case c >= '0' && c <= '9':
				hasDigit = true
				idx = uint32(c - '0')
			case c >= 'a' && c <= 'f':
				hasAlpha = true
				idx = uint32(c-'a') + 10
			case c >= 'A' && c <= 'F':
				hasAlpha = true
				idx = uint32(c-'A') + 10
			default:
				allHex = false
			}
			if !allHex {
				break
			}
			bit := uint32(1) << idx
			if seen&bit == 0 {
				seen |= bit
				distinct++
			}
		}
		if allHex && hasDigit && hasAlpha && distinct >= 5 {
			return true
		}
	}
	return false
}

func bodyKeyCanonicalNumber(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	start := 0
	neg := false
	if s[0] == '-' {
		neg = true
		start = 1
	}
	if start < len(s) {
		allDigits := true
		for i := start; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			i := start
			for i < len(s)-1 && s[i] == '0' {
				i++
			}
			digits := s[i:]
			if digits == "0" {
				return "0"
			}
			if neg {
				return "-" + digits
			}
			return digits
		}
	}
	// Preserve high-precision numbers (>15 significant digits) as exact text to
	// avoid float64 rounding collisions.
	sigDigits := 0
	for i := start; i < len(s); i++ {
		c := s[i]
		if c == 'e' || c == 'E' {
			break
		}
		if c >= '0' && c <= '9' {
			if sigDigits > 0 || c != '0' {
				sigDigits++
			}
		}
	}
	if sigDigits > 15 {
		return s
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if f == 0 {
			return "0"
		}
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return s
}

func defaultBodyKeyNonOpaqueID(s string) bool {
	return dynamicval.IsUUID(s) ||
		dynamicval.IsUUIDNoDash(s) ||
		dynamicval.IsULID(s) ||
		dynamicval.IsObjectID(s) ||
		dynamicval.IsKSUID(s) ||
		dynamicval.IsHexID(s)
}

func defaultBodyKeyIsDateValue(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		if _, err := time.Parse(time.DateOnly, s[:10]); err == nil {
			return true
		}
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		return true
	}
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return true
	}
	return false
}

func defaultBodyKeyIsWeekdayValue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
		"mon", "tue", "wed", "thu", "fri", "sat", "sun":
		return true
	}
	return false
}

// WriteCanonicalBodyKeyScalar writes one normalized scalar value into h (and
// literal date/weekday tokens into dwHash when non-nil).
func WriteCanonicalBodyKeyScalar(
	h, dwHash hash.Hash,
	fieldName, raw string,
	stripIDs bool,
	nonOpaqueIDCount *int,
	opts BodyKeyJSONOpts,
) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		_, _ = h.Write([]byte{'S', 0})
		return
	}
	isDate := false
	if opts.IsDateValue != nil {
		isDate = opts.IsDateValue(fieldName, trimmed)
	} else {
		isDate = defaultBodyKeyIsDateValue(trimmed)
	}
	if isDate {
		_, _ = h.Write([]byte{'D', 0})
		if dwHash != nil {
			_, _ = dwHash.Write([]byte{'D'})
			_, _ = dwHash.Write([]byte(trimmed))
			_, _ = dwHash.Write([]byte{0})
		}
		return
	}
	isWeekday := false
	if opts.IsWeekdayValue != nil {
		isWeekday = opts.IsWeekdayValue(fieldName, trimmed)
	} else {
		isWeekday = defaultBodyKeyIsWeekdayValue(trimmed)
	}
	if isWeekday {
		_, _ = h.Write([]byte{'W', 0})
		if dwHash != nil {
			_, _ = dwHash.Write([]byte{'W'})
			_, _ = dwHash.Write([]byte(trimmed))
			_, _ = dwHash.Write([]byte{0})
		}
		return
	}
	if dynamicval.IsMeasuredEqualValue(fieldName, trimmed) {
		_, _ = h.Write([]byte{'M', 0})
		if dwHash != nil {
			_, _ = dwHash.Write([]byte{'M'})
			_, _ = dwHash.Write([]byte(fieldName))
			_, _ = dwHash.Write([]byte{0})
			_, _ = dwHash.Write([]byte(trimmed))
			_, _ = dwHash.Write([]byte{0})
		}
		return
	}
	if opts.IsCounterValue != nil && opts.IsCounterValue(fieldName, trimmed) {
		_, _ = h.Write([]byte{'C', 0})
		if dwHash != nil {
			_, _ = dwHash.Write([]byte{'C'})
			_, _ = dwHash.Write([]byte(fieldName))
			_, _ = dwHash.Write([]byte{0})
			_, _ = dwHash.Write([]byte(trimmed))
			_, _ = dwHash.Write([]byte{0})
		}
		return
	}
	if defaultBodyKeyNonOpaqueID(trimmed) {
		if nonOpaqueIDCount != nil {
			*nonOpaqueIDCount++
		}
		if stripIDs {
			_, _ = h.Write([]byte{'I', 0})
			return
		}
	}
	_, _ = h.Write([]byte{'V'})
	_, _ = h.Write([]byte(trimmed))
	_, _ = h.Write([]byte{0})
}

func writeCanonicalJSONNode(
	h, dwHash hash.Hash,
	fieldName string,
	val any,
	depth int,
	nodes *int,
	stripIDs bool,
	nonOpaqueIDCount *int,
	opts BodyKeyJSONOpts,
) bool {
	if depth > bodyKeyMaxJSONDepth {
		return false
	}
	*nodes++
	if *nodes > bodyKeyMaxJSONNodes {
		return false
	}
	switch v := val.(type) {
	case nil:
		_, _ = h.Write([]byte{'N', 0})
		return true
	case bool:
		if v {
			_, _ = h.Write([]byte{'T', 0})
		} else {
			_, _ = h.Write([]byte{'F', 0})
		}
		return true
	case json.Number:
		s := bodyKeyCanonicalNumber(v.String())
		if opts.IsCounterValue != nil && opts.IsCounterValue(fieldName, s) {
			_, _ = h.Write([]byte{'C', 0})
			if dwHash != nil {
				_, _ = dwHash.Write([]byte{'C'})
				_, _ = dwHash.Write([]byte(fieldName))
				_, _ = dwHash.Write([]byte{0})
				_, _ = dwHash.Write([]byte(s))
				_, _ = dwHash.Write([]byte{0})
			}
			return true
		}
		if dynamicval.IsMeasuredEqualValue(fieldName, s) {
			_, _ = h.Write([]byte{'M', 0})
			if dwHash != nil {
				_, _ = dwHash.Write([]byte{'M'})
				_, _ = dwHash.Write([]byte(fieldName))
				_, _ = dwHash.Write([]byte{0})
				_, _ = dwHash.Write([]byte(s))
				_, _ = dwHash.Write([]byte{0})
			}
			return true
		}
		_, _ = h.Write([]byte{'#'})
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
		return true
	case string:
		WriteCanonicalBodyKeyScalar(h, dwHash, fieldName, v, stripIDs, nonOpaqueIDCount, opts)
		return true
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		_, _ = h.Write([]byte{'{'})
		var lenBuf [4]byte
		binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(keys)))
		_, _ = h.Write(lenBuf[:])
		for _, k := range keys {
			_, _ = h.Write([]byte(k))
			_, _ = h.Write([]byte{0})
			child := v[k]
			childPath := k
			if fieldName != "" {
				childPath = fieldName + "." + k
			}
			if strings.EqualFold(strings.TrimSpace(k), "state") {
				// Only drop "state" when the field path allows an auth/opaque
				// state AND the value actually looks like an opaque token.
				// Never drop literal business states such as "open"/"closed"
				// or non-auth nested fields such as "order.state".
				allowStateDrop := dynamicval.IsOpaqueTokenFieldName(childPath)
				if !allowStateDrop && opts.IsDynamicKey != nil {
					allowStateDrop = opts.IsDynamicKey(childPath)
				}
				if allowStateDrop {
					if strVal, okStr := child.(string); okStr && bodyKeyLooksLikeTokenValue(strVal) {
						_, _ = h.Write([]byte{'X', 0})
						writeDroppedScalarToDWHash(dwHash, 'S', childPath, strVal)
						continue
					}
				}
			} else {
				isDyn := defaultBodyKeyDynamicKey(childPath, k)
				if !isDyn && opts.IsDynamicKey != nil {
					isDyn = opts.IsDynamicKey(childPath) || (childPath != k && opts.IsDynamicKey(k))
				}
				if isDyn {
					switch child.(type) {
					case nil, bool, json.Number, string:
						_, _ = h.Write([]byte{'X', 0})
						if !isBodyKeyPerCallRequestIDKey(k) {
							writeDroppedScalarToDWHash(dwHash, 'X', childPath, child)
						}
						continue
					}
				}
			}
			if !writeCanonicalJSONNode(h, dwHash, childPath, child, depth+1, nodes, stripIDs, nonOpaqueIDCount, opts) {
				return false
			}
		}
		_, _ = h.Write([]byte{'}'})
		return true
	case []any:
		type arrElem struct {
			h  [16]byte
			dw [16]byte
		}
		elems := make([]arrElem, len(v))
		for i, elem := range v {
			eh := sha256.New()
			var subDW hash.Hash
			if dwHash != nil {
				subDW = sha256.New()
			}
			if !writeCanonicalJSONNode(eh, subDW, fieldName, elem, depth+1, nodes, stripIDs, nonOpaqueIDCount, opts) {
				return false
			}
			var sum [32]byte
			eh.Sum(sum[:0])
			copy(elems[i].h[:], sum[:16])
			if subDW != nil {
				var dwSum [32]byte
				subDW.Sum(dwSum[:0])
				copy(elems[i].dw[:], dwSum[:16])
			}
		}
		sort.Slice(elems, func(i, j int) bool {
			if c := bytes.Compare(elems[i].h[:], elems[j].h[:]); c != 0 {
				return c < 0
			}
			return bytes.Compare(elems[i].dw[:], elems[j].dw[:]) < 0
		})
		_, _ = h.Write([]byte{'['})
		var lenBuf [4]byte
		binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(elems)))
		_, _ = h.Write(lenBuf[:])
		for i := range elems {
			_, _ = h.Write(elems[i].h[:])
			if dwHash != nil {
				_, _ = dwHash.Write(elems[i].dw[:])
			}
		}
		_, _ = h.Write([]byte{']'})
		return true
	default:
		return false
	}
}

// ComputeCanonicalJSONBodyKey parses a JSON object or array payload and
// hashes its canonical business shape with per-call dynamic values stripped.
// Optional prefix bytes (e.g. protocol method/path/statement envelope) are
// mixed into both the primary and coarse hashes.
func ComputeCanonicalJSONBodyKey(prefix, body []byte, opts BodyKeyJSONOpts) BodyKeyJSONResult {
	maxBytes := opts.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	if len(body) == 0 || len(body) > maxBytes {
		return BodyKeyJSONResult{}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return BodyKeyJSONResult{}
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return BodyKeyJSONResult{}
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return BodyKeyJSONResult{}
	}

	var res BodyKeyJSONResult
	hp := sha256.New()
	dwH := sha256.New()
	_, _ = hp.Write([]byte("bkj1:"))
	if len(prefix) > 0 {
		_, _ = hp.Write(prefix)
		_, _ = hp.Write([]byte{0})
	}
	nodes := 0
	if !writeCanonicalJSONNode(hp, dwH, "", root, 0, &nodes, false, &res.NonOpaqueIDCount, opts) {
		return BodyKeyJSONResult{}
	}
	hp.Sum(res.FullSHA256[:0])
	dwH.Sum(res.DateWeekdayHash[:0])
	copy(res.PrimaryKey[:], res.FullSHA256[:16])

	if res.NonOpaqueIDCount > 0 {
		hc := sha256.New()
		_, _ = hc.Write([]byte("bkj1:"))
		if len(prefix) > 0 {
			_, _ = hc.Write(prefix)
			_, _ = hc.Write([]byte{0})
		}
		nodesC := 0
		var dummy int
		if writeCanonicalJSONNode(hc, nil, "", root, 0, &nodesC, true, &dummy, opts) {
			var csum [32]byte
			hc.Sum(csum[:0])
			copy(res.CoarseKey[:], csum[:16])
		}
	} else {
		res.CoarseKey = res.PrimaryKey
	}
	res.OK = true
	return res
}
