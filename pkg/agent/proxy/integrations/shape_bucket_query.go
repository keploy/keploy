package integrations

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
)

// ShapeBucketQueryStatus distinguishes every outcome of Query so callers never
// conflate "none in present pause", "none visible", or "use slow path" with
// "never recorded in the whole set".
type ShapeBucketQueryStatus uint8

const (
	// ShapeBucketQueryMatched means Candidates or GiantBucket holds matching
	// recordings. Callers MUST still verify every candidate with their own
	// full comparison (login, tenant, DB, and shared judge) and claim in the
	// store before serving.
	ShapeBucketQueryMatched ShapeBucketQueryStatus = iota
	// ShapeBucketQueryNeverRecorded means idx.Complete && !idx.Truncated and
	// NOTHING in the WHOLE recorded set agrees on the safe positions (or every
	// date value in the whole set was proved VerdictDifferent by the shared
	// judge). Never set because of pause, visibility, spent, or busy state.
	ShapeBucketQueryNeverRecorded
	// ShapeBucketQueryNoneInPresentPause means matching recordings exist in
	// the whole set, but none belong to opts.CurPause under PresentPauseOnly.
	// Callers MUST ask the shared pause rule (DecideOutsideChangedCall)
	// instead of refusing directly.
	ShapeBucketQueryNoneInPresentPause
	// ShapeBucketQueryNoneVisible means matching recordings exist in the whole
	// set, but none survive ExcludeOutside visibility filtering. Callers must
	// defer to their normal view/pause rule rather than treating this as
	// NeverRecorded.
	ShapeBucketQueryNoneVisible
	// ShapeBucketQueryUseSlowPath means the index cannot decide this call
	// (incomplete, truncated, variable-arity, mismatched slot count, or single
	// recording of the shape where the released choice applies) and the caller
	// must run its normal path.
	ShapeBucketQueryUseSlowPath
)

// ShapeBucketRefuseUnclearMode controls whether Query may refuse on positions
// whose values are VerdictUnclear in the shared judge. The D1 default is Off
// (refuse ONLY where the shared judge returns VerdictDifferent). Callers may
// enable wider refusal ONLY for protocol x state x read/write cells where
// 3.13.23's measured table proves refusal.
type ShapeBucketRefuseUnclearMode uint8

const (
	// ShapeBucketRefuseUnclearOff (default, D1): refuse ONLY where the shared
	// judge says VerdictDifferent.
	ShapeBucketRefuseUnclearOff ShapeBucketRefuseUnclearMode = iota
	// ShapeBucketRefuseUnclearAlways refuses VerdictUnclear positions even
	// when no calendar date changed (for cells where 3.13.23 refuses both the
	// pair and the value alone).
	ShapeBucketRefuseUnclearAlways
	// ShapeBucketRefuseUnclearOnlyWithChangedDate refuses VerdictUnclear
	// positions ONLY when the live call also carries a calendar date that
	// differs from every recorded calendar date on that date slot (for cells
	// where 3.13.23 refuses the pair with a changed date but answers the value
	// alone).
	ShapeBucketRefuseUnclearOnlyWithChangedDate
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
	// BeforeFirstTest marks an app-start query before the first test begins.
	// Callers must set BeforeFirstTest explicitly (never inferred from
	// CurPause == 0, because Test 1 also observes CurPause == 0 while open).
	// When true, opt-in UUIDSafeInView and RefuseUnknownUUID are ignored so
	// boot-generated instance UUIDs are never refused at app start.
	BeforeFirstTest bool
	// RefuseUnclear opts into refusing VerdictUnclear positions (default Off).
	RefuseUnclear ShapeBucketRefuseUnclearMode
	// RefuseUnknownUUID opts into refusing unknown UUIDs on posPreferUUID
	// positions when idx.AllAnswersHaveData is true (for example, open-test
	// data-bearing writes sharing a staging-scoped D2 write index).
	RefuseUnknownUUID bool
	// AllowReadPresence opts a read index into ProbeSlotValuePresence ONLY for
	// parsers that already refuse that read class on the slow path (never for
	// parsers where the release answers such reads). Ignored by Query.
	AllowReadPresence bool
	// BaseDynamicOpts supplies shared-judge options (such as IsKnownValue,
	// RecClearCount, LiveClearCount, MockReplay) for per-distinct-value date
	// refusal checks and raw/embedded date fallback evaluation.
	BaseDynamicOpts dynamicval.Options
	Stats           *ShapeBucketStats
}

// ShapeBucketQueryResult describes the outcome of Query.
//
// Caller contract:
//   - NeverRecorded is true ONLY when Status == ShapeBucketQueryNeverRecorded
//     (nothing in the whole recorded set agrees).
//   - Never turn NoneInPresentPause, NoneVisible, UseSlowPath, or won=false
//     into "never recorded".
//   - Every candidate returned in Candidates or offered by ClaimNextOrdered is
//     a hash-level match and MUST pass the parser's full comparison (including
//     login, tenant, DB, and shared judge) and store claim before serving.
//   - Recordings from another known login stay at the tail of Candidates
//     (login tier 2) unless filtered by the parser.
type ShapeBucketQueryResult struct {
	Status ShapeBucketQueryStatus
	// NeverRecorded is true ONLY when Status == ShapeBucketQueryNeverRecorded.
	NeverRecorded bool
	// UseSlowPath is true ONLY when Status == ShapeBucketQueryUseSlowPath.
	UseSlowPath bool
	// Candidates holds the matching recIdxs when narrowed to a small set
	// (sorted by login -> changed-date DateZoneRank -> equal-date tie-break ->
	// pause -> recorded order).
	Candidates []uint32
	// GiantBucket is true when matching visible candidates exceed
	// shapeBucketSmallCandCutoff; callers should use ClaimNextOrdered so 200
	// callers share ONE ranking pass and O(1) claims.
	GiantBucket bool
	// BucketSig is always populated for every non-NeverRecorded / non-SlowPath
	// outcome (encoding matched safe slots, undecided/all-unsafe domain tag,
	// and preferential recorded-UUID hash or unknown-UUID marker so distinct
	// candidate sets and distinct recorded UUIDs never share a rank entry).
	BucketSig [32]byte
	// TotalInShape is the total recording count in the whole indexed shape
	// (so callers know when effectiveTotal < 2 for the shared pause rule).
	TotalInShape int
	// HasOtherPauseRecs is true when matching recordings exist in pauses other
	// than opts.CurPause.
	HasOtherPauseRecs bool
	// HasEarlierPauseRecs is true when matching recordings exist in pauses
	// strictly earlier than opts.CurPause.
	HasEarlierPauseRecs bool
	// AllAnswersHaveData mirrors idx.AllAnswersHaveData for pause-rule callers.
	AllAnswersHaveData bool
	// AllAnswersEqual mirrors idx.AllAnswersEqual (computed once at build time).
	AllAnswersEqual bool
	// OwnedByRecordedUUID is true when a preferential UUID slot matched the
	// live UUID in the recorded set and candidates were narrowed strictly to
	// that UUID's own recordings.
	OwnedByRecordedUUID bool
	// UUIDPositionDroppedForSize is true when the index byte budget forced
	// shedding a UUID/strong-ID position (after all non-UUID positions); Query
	// returns UseSlowPath=true so callers take the slow path and preserve D6
	// ownership rather than offering another ID's recording.
	UUIDPositionDroppedForSize bool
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

// Query narrows recordings in idx using safe non-date positions first, then
// preferential recorded-UUID ownership (for both reads and writes), then
// shared-judge per-distinct-date checks, and finally visibility/pause
// classification without ever conflating pause/visibility misses with
// NeverRecorded.
func (idx *ShapeBucketIndex) Query(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) ShapeBucketQueryResult {
	if idx == nil || !idx.Complete || idx.Truncated || idx.HasVariableArity {
		return ShapeBucketQueryResult{
			Status:      ShapeBucketQueryUseSlowPath,
			UseSlowPath: true,
		}
	}
	if idx.NumRecs == 0 {
		return ShapeBucketQueryResult{
			Status:             ShapeBucketQueryNeverRecorded,
			NeverRecorded:      true,
			AllAnswersHaveData: idx.AllAnswersHaveData,
		}
	}
	if idx.NumRecs == 1 {
		// Single recording of the shape: the shared pause rule returns
		// FallbackReleased when effectiveTotal < 2; never refuse from index.
		return ShapeBucketQueryResult{
			Status:             ShapeBucketQueryUseSlowPath,
			UseSlowPath:        true,
			TotalInShape:       1,
			AllAnswersHaveData: idx.AllAnswersHaveData,
		}
	}
	if len(liveSlots) != idx.NumSlots {
		return ShapeBucketQueryResult{
			Status:             ShapeBucketQueryUseSlowPath,
			UseSlowPath:        true,
			TotalInShape:       idx.NumRecs,
			AllAnswersHaveData: idx.AllAnswersHaveData,
		}
	}

	resolved := idx.resolveWholeSetCandidates(liveSlots, opts)
	if resolved.uuidDroppedForSize {
		return ShapeBucketQueryResult{
			Status:                     ShapeBucketQueryUseSlowPath,
			UseSlowPath:                true,
			UUIDPositionDroppedForSize: true,
			TotalInShape:               idx.NumRecs,
			AllAnswersHaveData:         idx.AllAnswersHaveData,
			AllAnswersEqual:            idx.AllAnswersEqual,
		}
	}
	if resolved.wholeSetEmpty {
		return ShapeBucketQueryResult{
			Status:              ShapeBucketQueryNeverRecorded,
			NeverRecorded:       true,
			BucketSig:           resolved.bucketSig,
			TotalInShape:        idx.NumRecs,
			AllAnswersHaveData:  idx.AllAnswersHaveData,
			OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
		}
	}

	// Fast path for giant candidate sets: check shared-judge date refusal on
	// the whole set first (same semantics as len(ranges)>0), then check
	// visibility and present-pause presence without copying 6,000+ uint32s.
	if resolved.allRecs {
		if idx.NumRecs <= shapeBucketSmallCandCutoff {
			allWhole := make([]uint32, idx.NumRecs)
			for i := 0; i < idx.NumRecs; i++ {
				allWhole[i] = uint32(i)
			}
			liveDates := idx.parseLiveDates(liveSlots)
			filtered, judgedAllDiff := idx.filterDatesBySharedJudge(allWhole, liveSlots, liveDates, opts)
			if judgedAllDiff && len(idx.undecidedRecs) == 0 {
				return ShapeBucketQueryResult{
					Status:              ShapeBucketQueryNeverRecorded,
					NeverRecorded:       true,
					BucketSig:           resolved.bucketSig,
					TotalInShape:        idx.NumRecs,
					AllAnswersHaveData:  idx.AllAnswersHaveData,
					OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
				}
			}
			vis := idx.classifySliceVisibility(filtered, opts)
			if vis.visibleCount == 0 {
				return ShapeBucketQueryResult{
					Status:              ShapeBucketQueryNoneVisible,
					BucketSig:           resolved.bucketSig,
					TotalInShape:        idx.NumRecs,
					AllAnswersHaveData:  idx.AllAnswersHaveData,
					OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
				}
			}
			if vis.pauseCount == 0 {
				return ShapeBucketQueryResult{
					Status:              ShapeBucketQueryNoneInPresentPause,
					BucketSig:           resolved.bucketSig,
					TotalInShape:        idx.NumRecs,
					HasOtherPauseRecs:   true,
					HasEarlierPauseRecs: vis.hasEarlierPause,
					AllAnswersHaveData:  idx.AllAnswersHaveData,
					OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
				}
			}
			out := make([]uint32, 0, vis.pauseCount)
			for _, ri := range filtered {
				if idx.recMatchesOpts(ri, opts) {
					out = append(out, ri)
				}
			}
			return idx.finalizeSmallCandidates(out, liveSlots, opts, resolved.bucketSig, resolved.ownedByRecordedUUID, resolved.preferredUnclear)
		}
		if len(idx.undecidedRecs) == 0 && idx.datesAllDifferent(nil, true, liveSlots, opts) {
			return ShapeBucketQueryResult{
				Status:              ShapeBucketQueryNeverRecorded,
				NeverRecorded:       true,
				BucketSig:           resolved.bucketSig,
				TotalInShape:        idx.NumRecs,
				AllAnswersHaveData:  idx.AllAnswersHaveData,
				OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
			}
		}
		vis := idx.classifyAllRecsVisibility(opts)
		if vis.visibleCount == 0 {
			return ShapeBucketQueryResult{
				Status:              ShapeBucketQueryNoneVisible,
				BucketSig:           resolved.bucketSig,
				TotalInShape:        idx.NumRecs,
				AllAnswersHaveData:  idx.AllAnswersHaveData,
				OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
			}
		}
		if vis.pauseCount == 0 {
			return ShapeBucketQueryResult{
				Status:              ShapeBucketQueryNoneInPresentPause,
				BucketSig:           resolved.bucketSig,
				TotalInShape:        idx.NumRecs,
				HasOtherPauseRecs:   true,
				HasEarlierPauseRecs: vis.hasEarlierPause,
				AllAnswersHaveData:  idx.AllAnswersHaveData,
				OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
			}
		}
		if vis.pauseCount > shapeBucketSmallCandCutoff {
			return ShapeBucketQueryResult{
				Status:              ShapeBucketQueryMatched,
				GiantBucket:         true,
				BucketSig:           resolved.bucketSig,
				TotalInShape:        idx.NumRecs,
				AllAnswersHaveData:  idx.AllAnswersHaveData,
				AllAnswersEqual:     idx.AllAnswersEqual,
				OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
			}
		}
		all := make([]uint32, 0, vis.pauseCount)
		for i := 0; i < idx.NumRecs; i++ {
			if idx.recMatchesOpts(uint32(i), opts) {
				all = append(all, uint32(i))
			}
		}
		return idx.finalizeSmallCandidates(all, liveSlots, opts, resolved.bucketSig, resolved.ownedByRecordedUUID, resolved.preferredUnclear)
	}

	raw := resolved.cands
	if len(raw) == 0 {
		return ShapeBucketQueryResult{
			Status:              ShapeBucketQueryNeverRecorded,
			NeverRecorded:       true,
			BucketSig:           resolved.bucketSig,
			TotalInShape:        idx.NumRecs,
			AllAnswersHaveData:  idx.AllAnswersHaveData,
			OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
		}
	}

	// On small whole-set candidate lists, check shared-judge date refusal
	// BEFORE pause/visibility filtering so NeverRecorded stays whole-set only.
	if len(raw) <= shapeBucketSmallCandCutoff {
		liveDates := idx.parseLiveDates(liveSlots)
		filtered, judgedAllDiff := idx.filterDatesBySharedJudge(raw, liveSlots, liveDates, opts)
		if judgedAllDiff && len(idx.undecidedRecs) == 0 {
			return ShapeBucketQueryResult{
				Status:              ShapeBucketQueryNeverRecorded,
				NeverRecorded:       true,
				BucketSig:           resolved.bucketSig,
				TotalInShape:        idx.NumRecs,
				AllAnswersHaveData:  idx.AllAnswersHaveData,
				OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
			}
		}
		raw = filtered
	} else if len(idx.undecidedRecs) == 0 && idx.datesAllDifferent(raw, false, liveSlots, opts) {
		return ShapeBucketQueryResult{
			Status:              ShapeBucketQueryNeverRecorded,
			NeverRecorded:       true,
			BucketSig:           resolved.bucketSig,
			TotalInShape:        idx.NumRecs,
			AllAnswersHaveData:  idx.AllAnswersHaveData,
			OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
		}
	}

	// Visibility (ExcludeOutside) then PresentPauseOnly classification.
	vis := idx.classifySliceVisibility(raw, opts)
	if vis.visibleCount == 0 {
		return ShapeBucketQueryResult{
			Status:              ShapeBucketQueryNoneVisible,
			BucketSig:           resolved.bucketSig,
			TotalInShape:        idx.NumRecs,
			AllAnswersHaveData:  idx.AllAnswersHaveData,
			OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
		}
	}
	if vis.pauseCount == 0 {
		return ShapeBucketQueryResult{
			Status:              ShapeBucketQueryNoneInPresentPause,
			BucketSig:           resolved.bucketSig,
			TotalInShape:        idx.NumRecs,
			HasOtherPauseRecs:   true,
			HasEarlierPauseRecs: vis.hasEarlierPause,
			AllAnswersHaveData:  idx.AllAnswersHaveData,
			OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
		}
	}
	if vis.pauseCount > shapeBucketSmallCandCutoff {
		return ShapeBucketQueryResult{
			Status:              ShapeBucketQueryMatched,
			GiantBucket:         true,
			BucketSig:           resolved.bucketSig,
			TotalInShape:        idx.NumRecs,
			AllAnswersHaveData:  idx.AllAnswersHaveData,
			OwnedByRecordedUUID: resolved.ownedByRecordedUUID,
		}
	}

	out := make([]uint32, 0, vis.pauseCount)
	for _, ri := range raw {
		if idx.recMatchesOpts(ri, opts) {
			out = append(out, ri)
		}
	}
	return idx.finalizeSmallCandidates(out, liveSlots, opts, resolved.bucketSig, resolved.ownedByRecordedUUID, resolved.preferredUnclear)
}

type shapeBucketWholeSetResolution struct {
	wholeSetEmpty       bool
	allRecs             bool
	uuidDroppedForSize  bool
	cands               []uint32
	preferredUnclear    []uint32
	bucketSig           [32]byte
	ownedByRecordedUUID bool
}

// resolveWholeSetCandidates narrows the WHOLE indexed set by safe non-date
// positions and preferential recorded-UUID ownership (for both reads and
// writes), always computing a collision-free BucketSig carrying the candidate
// domain tag and any matched/unknown preferential UUID hash.
func (idx *ShapeBucketIndex) resolveWholeSetCandidates(liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) shapeBucketWholeSetResolution {
	type matchedRange struct {
		pos     int
		recIdxs []uint32
	}
	var ranges []matchedRange
	sigH := sha256.New()
	var sigBuf [13]byte

	allowUnclear := false
	switch opts.RefuseUnclear {
	case ShapeBucketRefuseUnclearAlways:
		allowUnclear = true
	case ShapeBucketRefuseUnclearOnlyWithChangedDate:
		allowUnclear = idx.hasChangedCalendarDateInWholeSet(idx.parseLiveDates(liveSlots))
	}
	beforeFirst := opts.BeforeFirstTest
	uuidSafeAtQuery := idx.UUIDSafeInView && !beforeFirst
	if allowUnclear {
		_, _ = sigH.Write([]byte{'R', 1})
	} else {
		_, _ = sigH.Write([]byte{'R', 0})
	}
	if beforeFirst {
		_, _ = sigH.Write([]byte{'B', 1})
	}
	if opts.RefuseUnknownUUID && !beforeFirst {
		_, _ = sigH.Write([]byte{'K', 1})
	}

	safeMiss := false
	for p := 0; p < idx.NumSlots && p < len(liveSlots); p++ {
		if idx.posIsDate[p] {
			continue
		}
		isUnclearRefusable := allowUnclear &&
			idx.posUnclearRefusable != nil &&
			p < len(idx.posUnclearRefusable) &&
			idx.posUnclearRefusable[p] &&
			p < len(idx.posIndexes) &&
			len(idx.posIndexes[p].hashes) > 0
		if idx.posUnsafe[p] && !isUnclearRefusable {
			continue
		}
		liveSl := liveSlots[p]
		skipRefusalOnMiss := false
		if !isUnclearRefusable {
			_, liveCls, safe, _ := classifyShapeBucketSlot(liveSl, ShapeBucketSlotSafeOpts{
				UUIDSafeInView: uuidSafeAtQuery,
			})
			if !safe {
				if idx.posHasDateLikeNum != nil && p < len(idx.posHasDateLikeNum) && idx.posHasDateLikeNum[p] && !liveSl.IsNullOrAbsent {
					valForKey := liveSl.Value
					if liveSl.TrimBlank {
						valForKey = strings.TrimSpace(valForKey)
					}
					if dateLike, _ := dynamicval.IsDateOrEpochLikePlainNumber(liveSl.FieldName, valForKey, dynamicval.SafeDifferentKeyOptions{
						CaseInsensitive: liveSl.CaseInsensitive,
					}); dateLike {
						skipRefusalOnMiss = true
					} else {
						continue
					}
				} else {
					continue
				}
			} else if idx.posSafeClass != nil && p < len(idx.posSafeClass) {
				// D1 class parity: SafeDifferentBucketKey guarantees
				// VerdictDifferent only within compatible slot safe classes.
				// Cross-class pairs (e.g. Number vs Word or Word vs Email)
				// must not refuse.
				recCls := idx.posSafeClass[p]
				if recCls != shapeBucketSafeClassNone && !shapeBucketSlotClassesCompatible(recCls, liveCls) {
					continue
				}
			}
		} else {
			// RefuseUnclear may refuse non-AppMinted VerdictUnclear values
			// only, using the exact same single source of truth as build.go
			// and slots.go (never UUIDs, wrapped IDs, runtime numeric/clock
			// fields, compact datetimes, fractional epochs, JWTs, or tokens).
			_, _, okUnclear, sawUUID := classifyShapeBucketSlot(liveSl, ShapeBucketSlotSafeOpts{
				UUIDSafeInView:      uuidSafeAtQuery,
				AllowUnclearRefusal: true,
			})
			if !okUnclear || sawUUID {
				if !sawUUID && idx.posHasDateLikeNum != nil && p < len(idx.posHasDateLikeNum) && idx.posHasDateLikeNum[p] && !liveSl.IsNullOrAbsent {
					valForKey := liveSl.Value
					if liveSl.TrimBlank {
						valForKey = strings.TrimSpace(valForKey)
					}
					if dateLike, _ := dynamicval.IsDateOrEpochLikePlainNumber(liveSl.FieldName, valForKey, dynamicval.SafeDifferentKeyOptions{
						CaseInsensitive: liveSl.CaseInsensitive,
					}); dateLike {
						skipRefusalOnMiss = true
					} else {
						continue
					}
				} else {
					continue
				}
			}
		}
		if idx.posHasUncertainNum != nil && p < len(idx.posHasUncertainNum) && idx.posHasUncertainNum[p] && isShapeBucketLargePlainNumber(liveSl) {
			skipRefusalOnMiss = true
		}
		h, ok := idx.canonicalQuerySlotHash(p, liveSl)
		if !ok {
			continue
		}
		pi := &idx.posIndexes[p]
		lo, hi := findHashRange(pi.hashes, h)
		if lo == hi {
			if skipRefusalOnMiss {
				continue
			}
			safeMiss = true
			break
		}
		ranges = append(ranges, matchedRange{
			pos:     p,
			recIdxs: pi.recIdxs[lo:hi],
		})
		sigBuf[0] = 'S'
		binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(p))
		binary.LittleEndian.PutUint64(sigBuf[5:13], h)
		_, _ = sigH.Write(sigBuf[:13])
	}

	if safeMiss {
		if len(idx.undecidedRecs) == 0 {
			return shapeBucketWholeSetResolution{wholeSetEmpty: true}
		}
		_, _ = sigH.Write([]byte{'X', 0})
		var bsig [32]byte
		copy(bsig[:], sigH.Sum(nil))
		return shapeBucketWholeSetResolution{
			cands:     idx.undecidedRecs,
			bucketSig: bsig,
		}
	}

	// B4: If size pressure forced dropping a UUID/strong-ID position, we cannot
	// prove D6 ownership from the index; return UseSlowPath so callers enforce
	// ownership via the slow path instead of offering another ID's row.
	if idx.UUIDPositionDroppedForSize {
		for p := 0; p < idx.NumSlots && p < len(liveSlots); p++ {
			if idx.posDroppedUUIDForSize != nil && p < len(idx.posDroppedUUIDForSize) && idx.posDroppedUUIDForSize[p] {
				if !liveSlots[p].IsNullOrAbsent && strings.TrimSpace(liveSlots[p].Value) != "" {
					return shapeBucketWholeSetResolution{uuidDroppedForSize: true}
				}
			}
		}
	}

	// Probe preferential UUID positions (both reads and writes where UUID was
	// downgraded to unsafe): a recorded UUID ALWAYS owns its own recordings
	// first and is hashed into BucketSig so distinct recorded UUIDs never
	// share a rank entry.
	type uuidProbeHit struct {
		pos           int
		hash          uint64
		recIdxs       []uint32
		bareRefusable bool
	}
	var uuidHits []uuidProbeHit
	var uuidMissPositions []int
	probePreferUUID := idx.posPreferUUID != nil || (beforeFirst && idx.UUIDSafeInView && idx.posSafeClass != nil)
	if probePreferUUID {
		for p := 0; p < idx.NumSlots && p < len(liveSlots); p++ {
			isPrefer := idx.posPreferUUID != nil && p < len(idx.posPreferUUID) && idx.posPreferUUID[p]
			isAppStartSafeUUID := beforeFirst && idx.UUIDSafeInView &&
				idx.posSafeClass != nil && p < len(idx.posSafeClass) &&
				idx.posSafeClass[p] == shapeBucketSafeClassUUID
			if !isPrefer && !isAppStartSafeUUID {
				continue
			}
			liveSl := liveSlots[p]
			if liveSl.IsNullOrAbsent || liveSl.Class == ShapeBucketSlotUnsafe || liveSl.Class == ShapeBucketSlotDate {
				continue
			}
			// Only probe posPreferUUID when the live slot itself carries a
			// UUID/ID token (never NULL, empty string, or plain text).
			_, sawUUID := isShapeBucketSlotSafe(liveSl, false)
			if !sawUUID {
				continue
			}
			h, ok := idx.canonicalQuerySlotHash(p, liveSl)
			if !ok {
				continue
			}
			pi := &idx.posIndexes[p]
			if len(pi.hashes) == 0 {
				continue
			}
			canRefuseBareID := opts.RefuseUnknownUUID &&
				!beforeFirst &&
				idx.AllAnswersHaveData &&
				!idx.HasOwnedByOpenTest &&
				idx.posBareIDRefusable != nil &&
				p < len(idx.posBareIDRefusable) &&
				idx.posBareIDRefusable[p] &&
				isShapeBucketBareRefusableID(liveSl)
			lo, hi := findHashRange(pi.hashes, h)
			if lo < hi {
				uuidHits = append(uuidHits, uuidProbeHit{
					pos:           p,
					hash:          h,
					recIdxs:       pi.recIdxs[lo:hi],
					bareRefusable: canRefuseBareID,
				})
			} else if canRefuseBareID {
				if len(idx.undecidedRecs) == 0 {
					return shapeBucketWholeSetResolution{wholeSetEmpty: true}
				}
				_, _ = sigH.Write([]byte{'X', 0})
				var bsig [32]byte
				copy(bsig[:], sigH.Sum(nil))
				return shapeBucketWholeSetResolution{
					cands:     idx.undecidedRecs,
					bucketSig: bsig,
				}
			} else {
				uuidMissPositions = append(uuidMissPositions, p)
			}
		}
	}

	// Collect plain-number preference hits on mixed unsafe/date columns
	// (posPreferNumber). A hit narrows strictly when matching visible
	// recordings exist in the requested pause; a miss or hidden-only hit NEVER
	// refuses and NEVER cuts candidates.
	type numProbeHit struct {
		pos     int
		hash    uint64
		recIdxs []uint32
	}
	var numHits []numProbeHit
	if idx.posPreferNumber != nil {
		for p := 0; p < idx.NumSlots && p < len(idx.posPreferNumber) && p < len(liveSlots); p++ {
			if !idx.posPreferNumber[p] || idx.posIsDate[p] || !idx.posUnsafe[p] {
				continue
			}
			liveSl := liveSlots[p]
			if liveSl.IsNullOrAbsent || liveSl.Class == ShapeBucketSlotUnsafe || liveSl.Class == ShapeBucketSlotDate {
				continue
			}
			if isShapeBucketUnsafeFieldName(liveSl.FieldName) ||
				dynamicval.IsMeasuredEqualValue(liveSl.FieldName, liveSl.Value) ||
				dynamicval.IsAppMintedOrRuntimeBucketValue(liveSl.FieldName, liveSl.Value) {
				continue
			}
			if _, isNum, unc := canonicalNumericText(strings.TrimSpace(liveSl.Value)); !isNum || unc {
				continue
			}
			if p >= len(idx.posIndexes) || len(idx.posIndexes[p].hashes) == 0 {
				continue
			}
			h, ok := idx.canonicalQuerySlotHash(p, liveSl)
			if !ok {
				continue
			}
			pi := &idx.posIndexes[p]
			lo, hi := findHashRange(pi.hashes, h)
			if lo < hi {
				numHits = append(numHits, numProbeHit{
					pos:     p,
					hash:    h,
					recIdxs: pi.recIdxs[lo:hi],
				})
			}
		}
	}

	applyNumHits := func(base []uint32, isAll bool) ([]uint32, bool) {
		if len(numHits) == 0 {
			return base, false
		}
		var narrowed []uint32
		if isAll {
			narrowed = numHits[0].recIdxs
			for i := 1; i < len(numHits) && len(narrowed) > 0; i++ {
				narrowed = intersectSortedUint32(narrowed, numHits[i].recIdxs)
			}
		} else {
			narrowed = base
			for i := 0; i < len(numHits) && len(narrowed) > 0; i++ {
				narrowed = intersectSortedUint32(narrowed, numHits[i].recIdxs)
			}
		}
		if len(narrowed) == 0 {
			return base, false
		}
		if len(idx.undecidedRecs) > 0 {
			narrowed = unionSortedUint32(narrowed, idx.undecidedRecs)
		}
		if idx.classifySliceVisibility(narrowed, opts).pauseCount == 0 {
			return base, false
		}
		for _, nh := range numHits {
			sigBuf[0] = 'P'
			binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(nh.pos))
			binary.LittleEndian.PutUint64(sigBuf[5:13], nh.hash)
			_, _ = sigH.Write(sigBuf[:13])
		}
		return narrowed, true
	}

	// Preferential unclear-value ranking (when RefuseUnclear is off): a HIT on
	// posUnclearRefusable (NEVER posExactOnly) is a PURE PREFERENCE, NEVER a
	// cut. Base candidates stay identical to 7400f5029f so an unclear hit alone
	// never yields NoneVisible, NoneInPresentPause, AllSpent, or NeverRecorded.
	var preferredUnclear []uint32
	if !allowUnclear {
		preferredUnclear = idx.preferredUnclearRecs(liveSlots)
	}

	writeUnknownUUIDs := func() {
		for _, p := range uuidMissPositions {
			sigBuf[0] = 'N'
			binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(p))
			_, _ = sigH.Write(sigBuf[:5])
		}
	}

	if len(ranges) == 0 {
		_, _ = sigH.Write([]byte{'A', 0})
		if len(uuidHits) > 0 {
			narrowed := uuidHits[0].recIdxs
			for i := 1; i < len(uuidHits) && len(narrowed) > 0; i++ {
				narrowed = intersectSortedUint32(narrowed, uuidHits[i].recIdxs)
			}
			if len(narrowed) > 0 {
				if len(idx.undecidedRecs) > 0 {
					narrowed = unionSortedUint32(narrowed, idx.undecidedRecs)
				}
				for _, uh := range uuidHits {
					sigBuf[0] = 'U'
					binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(uh.pos))
					binary.LittleEndian.PutUint64(sigBuf[5:13], uh.hash)
					_, _ = sigH.Write(sigBuf[:13])
				}
				if narrowedNum, ok := applyNumHits(narrowed, false); ok {
					narrowed = narrowedNum
				}
				writeUnknownUUIDs()
				var bsig [32]byte
				copy(bsig[:], sigH.Sum(nil))
				return shapeBucketWholeSetResolution{
					cands:               narrowed,
					preferredUnclear:    preferredUnclear,
					bucketSig:           bsig,
					ownedByRecordedUUID: true,
				}
			}
			// Full intersection across all UUID slots was empty. When
			// RefuseUnknownUUID is active on bare-ID-only slots, intersect
			// ONLY the bareRefusable hits so unsafe/wrapped ID positions
			// never trigger a false refusal while conflicting bare IDs refuse.
			var bareNarrowed []uint32
			hasBare := false
			for _, uh := range uuidHits {
				if !uh.bareRefusable {
					continue
				}
				if !hasBare {
					bareNarrowed = uh.recIdxs
					hasBare = true
				} else if len(bareNarrowed) > 0 {
					bareNarrowed = intersectSortedUint32(bareNarrowed, uh.recIdxs)
				}
			}
			if hasBare {
				if len(bareNarrowed) == 0 {
					if len(idx.undecidedRecs) == 0 {
						return shapeBucketWholeSetResolution{wholeSetEmpty: true}
					}
					_, _ = sigH.Write([]byte{'X', 0})
					var bsig [32]byte
					copy(bsig[:], sigH.Sum(nil))
					return shapeBucketWholeSetResolution{
						cands:     idx.undecidedRecs,
						bucketSig: bsig,
					}
				}
				if len(idx.undecidedRecs) > 0 {
					bareNarrowed = unionSortedUint32(bareNarrowed, idx.undecidedRecs)
				}
				for _, uh := range uuidHits {
					if uh.bareRefusable {
						sigBuf[0] = 'U'
						binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(uh.pos))
						binary.LittleEndian.PutUint64(sigBuf[5:13], uh.hash)
						_, _ = sigH.Write(sigBuf[:13])
					} else {
						uuidMissPositions = append(uuidMissPositions, uh.pos)
					}
				}
				writeUnknownUUIDs()
				var bsig [32]byte
				copy(bsig[:], sigH.Sum(nil))
				return shapeBucketWholeSetResolution{
					cands:               bareNarrowed,
					preferredUnclear:    preferredUnclear,
					bucketSig:           bsig,
					ownedByRecordedUUID: true,
				}
			}
			for _, uh := range uuidHits {
				uuidMissPositions = append(uuidMissPositions, uh.pos)
			}
		}
		if narrowedNum, ok := applyNumHits(nil, true); ok {
			writeUnknownUUIDs()
			var bsig [32]byte
			copy(bsig[:], sigH.Sum(nil))
			return shapeBucketWholeSetResolution{
				cands:            narrowedNum,
				preferredUnclear: preferredUnclear,
				bucketSig:        bsig,
			}
		}
		writeUnknownUUIDs()
		var bsig [32]byte
		copy(bsig[:], sigH.Sum(nil))
		return shapeBucketWholeSetResolution{
			allRecs:          true,
			preferredUnclear: preferredUnclear,
			bucketSig:        bsig,
		}
	}

	sort.Slice(ranges, func(i, j int) bool {
		return len(ranges[i].recIdxs) < len(ranges[j].recIdxs)
	})

	cur := ranges[0].recIdxs
	for ri := 1; ri < len(ranges) && len(cur) > 0; ri++ {
		cur = intersectSortedUint32(cur, ranges[ri].recIdxs)
	}
	if len(idx.undecidedRecs) > 0 {
		cur = unionSortedUint32(cur, idx.undecidedRecs)
	}
	if len(cur) == 0 {
		return shapeBucketWholeSetResolution{wholeSetEmpty: true}
	}

	ownedByUUID := false
	if len(uuidHits) > 0 {
		narrowed := cur
		for _, uh := range uuidHits {
			narrowed = intersectSortedUint32(narrowed, uh.recIdxs)
			if len(narrowed) == 0 {
				break
			}
		}
		if len(narrowed) > 0 {
			if len(idx.undecidedRecs) > 0 {
				narrowed = unionSortedUint32(narrowed, idx.undecidedRecs)
			}
			cur = narrowed
			ownedByUUID = true
			for _, uh := range uuidHits {
				sigBuf[0] = 'U'
				binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(uh.pos))
				binary.LittleEndian.PutUint64(sigBuf[5:13], uh.hash)
				_, _ = sigH.Write(sigBuf[:13])
			}
		} else {
			bareNarrowed := cur
			hasBare := false
			for _, uh := range uuidHits {
				if !uh.bareRefusable {
					continue
				}
				hasBare = true
				bareNarrowed = intersectSortedUint32(bareNarrowed, uh.recIdxs)
				if len(bareNarrowed) == 0 {
					break
				}
			}
			if hasBare && len(bareNarrowed) == 0 {
				if len(idx.undecidedRecs) == 0 {
					return shapeBucketWholeSetResolution{wholeSetEmpty: true}
				}
				_, _ = sigH.Write([]byte{'X', 0})
				var bsig [32]byte
				copy(bsig[:], sigH.Sum(nil))
				return shapeBucketWholeSetResolution{
					cands:     idx.undecidedRecs,
					bucketSig: bsig,
				}
			}
			if hasBare {
				if len(idx.undecidedRecs) > 0 {
					bareNarrowed = unionSortedUint32(bareNarrowed, idx.undecidedRecs)
				}
				cur = bareNarrowed
				ownedByUUID = true
				for _, uh := range uuidHits {
					if uh.bareRefusable {
						sigBuf[0] = 'U'
						binary.LittleEndian.PutUint32(sigBuf[1:5], uint32(uh.pos))
						binary.LittleEndian.PutUint64(sigBuf[5:13], uh.hash)
						_, _ = sigH.Write(sigBuf[:13])
					} else {
						uuidMissPositions = append(uuidMissPositions, uh.pos)
					}
				}
			} else {
				for _, uh := range uuidHits {
					uuidMissPositions = append(uuidMissPositions, uh.pos)
				}
			}
		}
	}
	if narrowedNum, ok := applyNumHits(cur, false); ok {
		cur = narrowedNum
	}
	writeUnknownUUIDs()
	var bsig [32]byte
	copy(bsig[:], sigH.Sum(nil))
	return shapeBucketWholeSetResolution{
		cands:               cur,
		preferredUnclear:    preferredUnclear,
		bucketSig:           bsig,
		ownedByRecordedUUID: ownedByUUID,
	}
}

// preferredUnclearHitsKey locates every matching unclear-column posting slice
// for liveSlots together with a deterministic SHA-256 key over the matching
// (position, hash) pairs so callers can look up a cached leaf projection in
// O(1) without intersecting or scanning posting lists on every call.
func (idx *ShapeBucketIndex) preferredUnclearHitsKey(liveSlots []ShapeBucketSlot) (hitSlices [][]uint32, key [32]byte, ok bool) {
	if idx == nil || idx.posUnclearRefusable == nil {
		return nil, [32]byte{}, false
	}
	var hbuf [12]byte
	h := sha256.New()
	for p := 0; p < idx.NumSlots && p < len(idx.posUnclearRefusable) && p < len(liveSlots); p++ {
		if !idx.posUnclearRefusable[p] || idx.posIsDate[p] || !idx.posUnsafe[p] {
			continue
		}
		if idx.posPreferUUID != nil && p < len(idx.posPreferUUID) && idx.posPreferUUID[p] {
			continue
		}
		liveSl := liveSlots[p]
		if liveSl.IsNullOrAbsent || liveSl.Class == ShapeBucketSlotUnsafe || liveSl.Class == ShapeBucketSlotDate {
			continue
		}
		if isShapeBucketUnsafeFieldName(liveSl.FieldName) ||
			dynamicval.IsMeasuredEqualValue(liveSl.FieldName, liveSl.Value) ||
			dynamicval.IsAppMintedOrRuntimeBucketValue(liveSl.FieldName, liveSl.Value) {
			continue
		}
		if p >= len(idx.posIndexes) || len(idx.posIndexes[p].hashes) == 0 {
			continue
		}
		vh, valid := idx.canonicalQuerySlotHash(p, liveSl)
		if !valid {
			continue
		}
		pi := &idx.posIndexes[p]
		lo, hi := findHashRange(pi.hashes, vh)
		if lo < hi {
			hitSlices = append(hitSlices, pi.recIdxs[lo:hi])
			binary.LittleEndian.PutUint32(hbuf[0:4], uint32(p))
			binary.LittleEndian.PutUint64(hbuf[4:12], vh)
			_, _ = h.Write(hbuf[:])
		}
	}
	if len(hitSlices) == 0 {
		return nil, [32]byte{}, false
	}
	h.Sum(key[:0])
	return hitSlices, key, true
}

func intersectPrefHitSlices(hitSlices [][]uint32) []uint32 {
	if len(hitSlices) == 0 {
		return nil
	}
	if len(hitSlices) == 1 {
		return hitSlices[0]
	}
	cp := make([][]uint32, len(hitSlices))
	copy(cp, hitSlices)
	sort.Slice(cp, func(i, j int) bool {
		return len(cp[i]) < len(cp[j])
	})
	cur := cp[0]
	for i := 1; i < len(cp) && len(cur) > 0; i++ {
		cur = intersectSortedUint32(cur, cp[i])
	}
	return cur
}

// preferredUnclearRecs returns the sorted recIdxs matching every hitting
// posUnclearRefusable slot (NEVER posExactOnly, NEVER unsafe/runtime/measured
// fields). Used strictly as a preference ahead of the base candidate list,
// never as a cut or refusal.
func (idx *ShapeBucketIndex) preferredUnclearRecs(liveSlots []ShapeBucketSlot) []uint32 {
	hitSlices, _, ok := idx.preferredUnclearHitsKey(liveSlots)
	if !ok {
		return nil
	}
	return intersectPrefHitSlices(hitSlices)
}

type shapeBucketVisCounts struct {
	visibleCount    int
	pauseCount      int
	hasEarlierPause bool
}

func (idx *ShapeBucketIndex) classifyAllRecsVisibility(opts ShapeBucketQueryOpts) shapeBucketVisCounts {
	needPause := opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0
	if !opts.ExcludeOutside && !needPause {
		return shapeBucketVisCounts{
			visibleCount: idx.NumRecs,
			pauseCount:   idx.NumRecs,
		}
	}
	var out shapeBucketVisCounts
	for i := 0; i < idx.NumRecs; i++ {
		r := idx.recs[i]
		if opts.ExcludeOutside && r.Flags&ShapeBucketRecOutside != 0 {
			continue
		}
		out.visibleCount++
		rp := idx.RecPauseIdx(uint32(i))
		if !needPause || rp == opts.CurPause {
			out.pauseCount++
			if out.pauseCount > shapeBucketSmallCandCutoff {
				return out
			}
		} else if rp >= 0 && rp < opts.CurPause {
			out.hasEarlierPause = true
		}
	}
	return out
}

func (idx *ShapeBucketIndex) classifySliceVisibility(in []uint32, opts ShapeBucketQueryOpts) shapeBucketVisCounts {
	needPause := opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0
	if !opts.ExcludeOutside && !needPause {
		return shapeBucketVisCounts{
			visibleCount: len(in),
			pauseCount:   len(in),
		}
	}
	var out shapeBucketVisCounts
	for _, ri := range in {
		if int(ri) >= len(idx.recs) {
			continue
		}
		r := idx.recs[ri]
		if opts.ExcludeOutside && r.Flags&ShapeBucketRecOutside != 0 {
			continue
		}
		out.visibleCount++
		rp := idx.RecPauseIdx(ri)
		if !needPause || rp == opts.CurPause {
			out.pauseCount++
			if out.pauseCount > shapeBucketSmallCandCutoff {
				return out
			}
		} else if rp >= 0 && rp < opts.CurPause {
			out.hasEarlierPause = true
		}
	}
	return out
}

func (idx *ShapeBucketIndex) recMatchesOpts(ri uint32, opts ShapeBucketQueryOpts) bool {
	if int(ri) >= len(idx.recs) {
		return false
	}
	r := idx.recs[ri]
	if opts.ExcludeOutside && r.Flags&ShapeBucketRecOutside != 0 {
		return false
	}
	if opts.PresentPauseOnly && opts.HasCurPause && opts.CurPause >= 0 && idx.RecPauseIdx(ri) != opts.CurPause {
		return false
	}
	return true
}

func (idx *ShapeBucketIndex) hasExactDayInDateIndex(ord int, dayEpoch int32) bool {
	if ord < 0 || ord >= len(idx.dateDayIndexes) {
		return false
	}
	ddi := &idx.dateDayIndexes[ord]
	lo := sort.Search(len(ddi.dayEpochs), func(i int) bool { return ddi.dayEpochs[i] >= dayEpoch })
	return lo < len(ddi.dayEpochs) && ddi.dayEpochs[lo] == dayEpoch
}

// hasChangedCalendarDateInWholeSet is intentionally conservative: it handles
// calendar-day slots (shapeDateKindDay) only and returns false if ANY recording
// in the whole shape already carries the live calendar day (or if any date slot
// contains unparsed/raw dates), so ShapeBucketRefuseUnclearOnlyWithChangedDate
// never over-refuses same-day calls.
func (idx *ShapeBucketIndex) hasChangedCalendarDateInWholeSet(liveDates []ShapeBucketParsedDate) bool {
	if len(liveDates) == 0 || !idx.canJudgeDateSlots() {
		return false
	}
	for ord, ld := range liveDates {
		if ld.Kind != shapeDateKindDay {
			continue
		}
		if !idx.hasExactDayInDateIndex(ord, ld.DayEpoch) {
			return true
		}
	}
	return false
}

// datesAllDifferent checks whether every candidate in the whole-set slice (or
// all recordings when allRecs is true) is judged VerdictDifferent on at least
// one calendar-day slot, memoizing MatchFieldValueVerdict once per distinct
// (ord, recDay, recQuarter). Keeps giant buckets consistent with small buckets
// while breaking immediately on the first non-VerdictDifferent candidate.
func (idx *ShapeBucketIndex) datesAllDifferent(cands []uint32, allRecs bool, liveSlots []ShapeBucketSlot, opts ShapeBucketQueryOpts) bool {
	if idx.NumRecs == 0 || opts.Now.IsZero() || !idx.canJudgeDateSlots() {
		return false
	}
	if !allRecs && len(cands) == 0 {
		return false
	}
	liveDates := idx.parseLiveDates(liveSlots)
	if len(liveDates) == 0 {
		return false
	}
	ordField := make([]string, len(liveDates))
	ordLiveISO := make([]string, len(liveDates))
	for p, ord := range idx.datePosOrdinals {
		if ord < 0 || ord >= len(liveDates) {
			continue
		}
		if p < len(liveSlots) {
			ordField[ord] = liveSlots[p].FieldName
		}
		if liveDates[ord].Kind == shapeDateKindDay {
			ordLiveISO[ord] = formatDayEpochISO(liveDates[ord].DayEpoch)
		}
	}
	verdictMemo := make(map[dateJudgeMemoKey]dynamicval.Verdict, 16)
	for ord, ld := range liveDates {
		if ld.Kind != shapeDateKindDay || ordLiveISO[ord] == "" || ord >= len(idx.dateSlots) {
			continue
		}
		if allRecs && idx.hasExactDayInDateIndex(ord, ld.DayEpoch) {
			continue
		}
		slotDates := idx.dateSlots[ord]
		if len(slotDates) != idx.NumRecs {
			continue
		}
		checkRec := func(ri uint32) bool {
			if int(ri) >= len(slotDates) {
				return false
			}
			recD := slotDates[ri]
			if recD.Kind != shapeDateKindDay || recD.DayEpoch == ld.DayEpoch {
				return false
			}
			recAt := idx.RecRecordedAt(ri)
			if recAt.IsZero() {
				return false
			}
			mk := dateJudgeMemoKey{
				ord:        ord,
				recDay:     recD.DayEpoch,
				recQuarter: recAt.UTC().Unix() / 900,
			}
			v, cached := verdictMemo[mk]
			if !cached {
				dopts := opts.BaseDynamicOpts
				dopts.RecordedAt = recAt
				dopts.Now = opts.Now
				dopts.AppZone = opts.AppZone
				v, _, _ = dynamicval.MatchFieldValueVerdict(ordField[ord], formatDayEpochISO(recD.DayEpoch), ordLiveISO[ord], dopts)
				verdictMemo[mk] = v
			}
			return v == dynamicval.VerdictDifferent
		}
		allDiff := true
		if allRecs {
			for ri := 0; ri < idx.NumRecs; ri++ {
				if !checkRec(uint32(ri)) {
					allDiff = false
					break
				}
			}
		} else {
			for _, ri := range cands {
				if !checkRec(ri) {
					allDiff = false
					break
				}
			}
		}
		if allDiff {
			return true
		}
	}
	return false
}

func (idx *ShapeBucketIndex) canJudgeDateSlots() bool {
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

type dateJudgeMemoKey struct {
	ord        int
	recDay     int32
	recQuarter int64
}

// filterDatesBySharedJudge drops a candidate ONLY when the shared dynamicval
// judge (MatchFieldValueVerdict) itself returns VerdictDifferent for a changed
// calendar date slot, asked ONCE per distinct (slot, recordedDay, recQuarter).
// Equal dates (recDay == liveDay), unknown clocks, raw/unparsed dates, and any
// VerdictAppMinted or VerdictUnclear verdict are NEVER dropped.
func (idx *ShapeBucketIndex) filterDatesBySharedJudge(
	cands []uint32,
	liveSlots []ShapeBucketSlot,
	liveDates []ShapeBucketParsedDate,
	opts ShapeBucketQueryOpts,
) ([]uint32, bool) {
	if len(cands) == 0 || len(liveDates) == 0 || opts.Now.IsZero() || !idx.canJudgeDateSlots() {
		return cands, false
	}
	// Resolve slot index and field name for each date ordinal once.
	ordField := make([]string, len(liveDates))
	ordLiveISO := make([]string, len(liveDates))
	anyDaySlot := false
	for p, ord := range idx.datePosOrdinals {
		if ord < 0 || ord >= len(liveDates) {
			continue
		}
		if liveDates[ord].Kind == shapeDateKindDay {
			anyDaySlot = true
			ordLiveISO[ord] = formatDayEpochISO(liveDates[ord].DayEpoch)
			if p < len(liveSlots) {
				ordField[ord] = liveSlots[p].FieldName
			}
		}
	}
	if !anyDaySlot {
		return cands, false
	}

	baseDyn := opts.BaseDynamicOpts
	baseDyn.Now = opts.Now
	baseDyn.AppZone = opts.AppZone
	memo := make(map[dateJudgeMemoKey]dynamicval.Verdict, 8)
	kept := make([]uint32, 0, len(cands))
	for _, ri := range cands {
		recAt := idx.RecRecordedAt(ri)
		if recAt.IsZero() {
			kept = append(kept, ri)
			continue
		}
		recQuarter := recAt.UTC().Unix() / 900
		drop := false
		for ord, liveD := range liveDates {
			if liveD.Kind != shapeDateKindDay {
				continue
			}
			if ord >= len(idx.dateSlots) || int(ri) >= len(idx.dateSlots[ord]) {
				continue
			}
			recD := idx.dateSlots[ord][ri]
			if recD.Kind != shapeDateKindDay {
				continue
			}
			// Equal calendar dates NEVER refuse.
			if recD.DayEpoch == liveD.DayEpoch {
				continue
			}
			mk := dateJudgeMemoKey{ord: ord, recDay: recD.DayEpoch, recQuarter: recQuarter}
			v, cached := memo[mk]
			if !cached {
				recDyn := baseDyn
				recDyn.RecordedAt = recAt
				v, _, _ = dynamicval.MatchFieldValueVerdict(
					ordField[ord],
					formatDayEpochISO(recD.DayEpoch),
					ordLiveISO[ord],
					recDyn,
				)
				memo[mk] = v
			}
			if v == dynamicval.VerdictDifferent {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, ri)
		}
	}
	return kept, len(kept) == 0
}

func (idx *ShapeBucketIndex) finalizeSmallCandidates(
	cands []uint32,
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
	bucketSig [32]byte,
	ownedByUUID bool,
	preferredUnclear []uint32,
) ShapeBucketQueryResult {
	liveDates := idx.parseLiveDates(liveSlots)
	if len(cands) > 1 {
		idx.sortCandidatesInPlace(cands, liveDates, opts, preferredUnclear)
	}
	return ShapeBucketQueryResult{
		Status:              ShapeBucketQueryMatched,
		Candidates:          cands,
		BucketSig:           bucketSig,
		TotalInShape:        idx.NumRecs,
		AllAnswersHaveData:  idx.AllAnswersHaveData,
		AllAnswersEqual:     idx.AllAnswersEqual,
		OwnedByRecordedUUID: ownedByUUID,
	}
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

type dateRankMemoKey struct {
	ord        int
	recDay     int32
	appRecDay  int32
	recQuarter int64
}

// candidateDateScore computes:
//  1. dzRank: the worst ClockDateZoneRank across CHANGED calendar-day slots
//     only (an EQUAL date NEVER counts in the rank, so a fixed birth date
//     beside today's date never demotes a recording).
//  2. nonEqualDates: number of calendar-day slots where recDay != liveDay
//     (clamped to 15), used strictly as a tie-breaker AFTER dzRank so exact
//     equal dates win ties without altering changed-date ranking.
//
// Ranks are memoized per distinct (slot, recordedDay, appRecDay, 15m-bucket)
// so scoring 6,000 recordings calls ClockDateZoneRank once per distinct date.
func (idx *ShapeBucketIndex) candidateDateScore(
	recIdx uint32,
	liveDates []ShapeBucketParsedDate,
	opts ShapeBucketQueryOpts,
	memo map[dateRankMemoKey]uint8,
) (dzRank uint8, nonEqualDates uint8) {
	if len(liveDates) == 0 || opts.Now.IsZero() {
		return dynamicval.DateZoneRankKnownZone, 0
	}
	recAt := idx.RecRecordedAt(recIdx)
	if recAt.IsZero() {
		return dynamicval.DateZoneRankKnownZone, 0
	}
	worst := uint8(dynamicval.DateZoneRankKnownZone)
	var nonEq uint8
	var appRecDay int32
	var recQuarter int64
	hasClockKey := false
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
		// Equal calendar date: NEVER counts in dzRank; breaks ties only after rank.
		if recD.DayEpoch == liveD.DayEpoch {
			continue
		}
		if nonEq < 15 {
			nonEq++
		}
		if worst >= dynamicval.DateZoneRankMismatch {
			continue
		}
		if !hasClockKey {
			appRecDay = dayEpochInLoc(recAt, opts.AppZone)
			recQuarter = recAt.UTC().Unix() / 900
			hasClockKey = true
		}
		var r uint8
		if memo != nil {
			mk := dateRankMemoKey{
				ord:        ord,
				recDay:     recD.DayEpoch,
				appRecDay:  appRecDay,
				recQuarter: recQuarter,
			}
			var ok bool
			if r, ok = memo[mk]; !ok {
				r = ClockDateZoneRankParsed(recD, liveD, recAt, opts.Now, opts.AppZone)
				memo[mk] = r
			}
		} else {
			r = ClockDateZoneRankParsed(recD, liveD, recAt, opts.Now, opts.AppZone)
		}
		if r > worst {
			worst = r
		}
	}
	return worst, nonEq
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
	rp := idx.RecPauseIdx(recIdx)
	if rp == opts.CurPause {
		return 0
	}
	return 1
}

// sortCandidatesInPlace orders candidates strictly by:
//  0. login tier (same known 0 > unknown 1 > other known 2 -- login FIRST!)
//  1. ClockDateZoneRank over CHANGED dates only (known 0 > other 1 > mismatch 2)
//  2. present pause first (0 present > 1 other)
//  3. unclear-value preference hit (0 = in preferredUnclear, 1 = other; pure
//     preference, never drops any candidate and never crosses login or pause)
//  4. equal-date tie-break (fewer non-equal dates / more equal dates wins ties)
//  5. recorded order (recIdx)
func (idx *ShapeBucketIndex) sortCandidatesInPlace(cands []uint32, liveDates []ShapeBucketParsedDate, opts ShapeBucketQueryOpts, preferredUnclear []uint32) {
	if len(cands) <= 1 {
		return
	}
	type scored struct {
		recIdx uint32
		key    uint64
	}
	var rankMemo map[dateRankMemoKey]uint8
	if len(liveDates) > 0 && !opts.Now.IsZero() {
		rankMemo = make(map[dateRankMemoKey]uint8, 16)
	}
	hasPref := len(preferredUnclear) > 0
	buf := make([]scored, len(cands))
	for i, ri := range cands {
		var pref uint64
		if hasPref && !containsSortedUint32(preferredUnclear, ri) {
			pref = 1
		}
		lt := uint64(idx.loginTierOf(ri, opts.LoginHash))
		dz, nonEq := idx.candidateDateScore(ri, liveDates, opts, rankMemo)
		pt := uint64(idx.pauseTierOf(ri, opts))
		// Pack (loginTier:2 | dzRank:2 | pauseTier:1 | preferUnclear:1 | nonEqualDates:4 | recIdx:32).
		buf[i] = scored{
			recIdx: ri,
			key:    (lt << 40) | (uint64(dz) << 38) | (pt << 37) | (pref << 36) | (uint64(nonEq) << 32) | uint64(ri),
		}
	}
	sort.Slice(buf, func(i, j int) bool {
		return buf[i].key < buf[j].key
	})
	for i := range buf {
		cands[i] = buf[i].recIdx
	}
}

func containsSortedUint32(sorted []uint32, target uint32) bool {
	i := sort.Search(len(sorted), func(j int) bool { return sorted[j] >= target })
	return i < len(sorted) && sorted[i] == target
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

// ProbeDateDayRangeComplete returns the recIdxs in date slot p whose pre-parsed
// DayEpoch lies in [minDay, maxDay] inclusive (binary search, O(log N)) along
// with complete=true ONLY when the index is complete, has no raw unparsed dates
// on that slot, and has zero undecided recordings. Callers must NEVER refuse
// when complete is false.
func (idx *ShapeBucketIndex) ProbeDateDayRangeComplete(slotPos int, minDay, maxDay int32) ([]uint32, bool) {
	if idx == nil || !idx.Complete || idx.Truncated || slotPos < 0 || slotPos >= len(idx.datePosOrdinals) || minDay > maxDay {
		return nil, false
	}
	ord := idx.datePosOrdinals[slotPos]
	if ord < 0 || ord >= len(idx.dateDayIndexes) {
		return nil, false
	}
	complete := len(idx.undecidedRecs) == 0 && (ord >= len(idx.dateHasRaw) || !idx.dateHasRaw[ord])
	di := &idx.dateDayIndexes[ord]
	lo := sort.Search(len(di.dayEpochs), func(i int) bool { return di.dayEpochs[i] >= minDay })
	hi := sort.Search(len(di.dayEpochs), func(i int) bool { return di.dayEpochs[i] > maxDay })
	if lo >= hi {
		return nil, complete
	}
	out := make([]uint32, hi-lo)
	copy(out, di.recIdxs[lo:hi])
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, complete
}

// ProbeDateDayRange is retained for compatibility; callers deciding refusal
// should use ProbeDateDayRangeComplete.
func (idx *ShapeBucketIndex) ProbeDateDayRange(slotPos int, minDay, maxDay int32) []uint32 {
	out, _ := idx.ProbeDateDayRangeComplete(slotPos, minDay, maxDay)
	return out
}

// ShapeBucketSlotPresenceState reports whether a live slot's canonical value
// appears in at least one recording of a write ShapeBucketIndex.
type ShapeBucketSlotPresenceState uint8

const (
	// ShapeBucketSlotPresenceUnknown means presence cannot be proved for this
	// slot (read index, incomplete/truncated/variable-arity index, undecided
	// recordings present, date slot, dropped for size, unsafe or mixed slot, or
	// non-hashable live value). Callers MUST treat Unknown conservatively.
	ShapeBucketSlotPresenceUnknown ShapeBucketSlotPresenceState = iota
	// ShapeBucketSlotPresencePresent means at least one recording of this shape
	// carries this slot's canonical value.
	ShapeBucketSlotPresencePresent
	// ShapeBucketSlotPresenceAbsent means every recording of this shape was
	// hashed on this slot and zero recordings carry the live slot's value.
	ShapeBucketSlotPresenceAbsent
)

// ShapeBucketSlotPresenceResult is the write-only per-slot presence verdict
// returned by ProbeSlotValuePresence.
type ShapeBucketSlotPresenceResult struct {
	// Usable is true when idx is a complete, fixed-arity, non-empty write index
	// with zero undecided recordings and len(liveSlots) == idx.NumSlots.
	Usable bool
	// States holds one tri-state presence verdict per live slot p.
	States []ShapeBucketSlotPresenceState
	// RepresentativeRecIdx identifies one recording of this shape (preferring
	// matching login and pause/visibility opts when present, else rec 0) so a
	// write caller can hydrate at most one recording to check differing slots
	// against the shared admit list.
	RepresentativeRecIdx uint32
	HasRepresentative    bool
}

func isShapeBucketWrappedSessionField(fieldName string) bool {
	if fieldName == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	switch low {
	case "session_id", "session-id", "sessionid", "sid":
		return true
	}
	return false
}

// isShapeBucketUnsafeFieldForPresence reports whether slot carries an unsafe
// field name that must stay Unknown in ProbeSlotValuePresence. Explicit
// session-key fields (session_id / session-id / sessionid / sid) carrying a
// wrapped structured ID (e.g. sess:<uuid>) are exempted; bare UUIDs and all
// other unsafe fields (trace_id, span_id, request_id, nonce, token,
// idempotency_key, authorization, correlation headers) stay Unknown.
func isShapeBucketUnsafeFieldForPresence(slot ShapeBucketSlot) bool {
	if !isShapeBucketUnsafeFieldName(slot.FieldName) {
		return false
	}
	if isShapeBucketWrappedSessionField(slot.FieldName) && !slot.IsNullOrAbsent {
		trimmed := strings.TrimSpace(slot.Value)
		if !dynamicval.IsBareStructuredID(trimmed) && dynamicval.IsWrappedOrBareStructuredID(trimmed) {
			return false
		}
	}
	return true
}

// ProbeSlotValuePresence reports, per slot, whether each live value appears in
// at least one recording of the indexed shape (Present / Absent / Unknown) in
// O(log N) RAM with zero disk I/O.
//
// By default this runs on WRITE indexes only: calling it on a read index
// (!idx.IsWrite) returns Usable=false with all slots Unknown unless the caller
// explicitly opts in via opts.AllowReadPresence (strictly for parsers that
// already refuse that read class on the slow path).
// Slots that are dates, dropped for size, marked unsafe, carry unsafe field
// names (except wrapped session IDs on session_id/sid), are mixed (case
// sensitivity or UUID mixed with non-UUID), or are non-hashable always return
// Unknown.
func (idx *ShapeBucketIndex) ProbeSlotValuePresence(
	liveSlots []ShapeBucketSlot,
	opts ShapeBucketQueryOpts,
) ShapeBucketSlotPresenceResult {
	states := make([]ShapeBucketSlotPresenceState, len(liveSlots))
	if idx == nil || (!idx.IsWrite && !opts.AllowReadPresence) || !idx.Complete || idx.Truncated || idx.HasVariableArity ||
		idx.NumRecs == 0 || len(idx.undecidedRecs) > 0 || len(liveSlots) != idx.NumSlots {
		return ShapeBucketSlotPresenceResult{States: states}
	}

	repIdx, hasRep := idx.pickPresenceRepresentative(opts)
	for p := 0; p < idx.NumSlots; p++ {
		if idx.posIsDate != nil && p < len(idx.posIsDate) && idx.posIsDate[p] {
			continue
		}
		if idx.posDroppedForSize != nil && p < len(idx.posDroppedForSize) && idx.posDroppedForSize[p] {
			continue
		}
		if idx.posMixed != nil && p < len(idx.posMixed) && idx.posMixed[p] {
			continue
		}
		if idx.posUnsafePresence != nil && p < len(idx.posUnsafePresence) && idx.posUnsafePresence[p] {
			continue
		}
		if idx.posPreferNumber != nil && p < len(idx.posPreferNumber) && idx.posPreferNumber[p] {
			continue
		}
		if p >= len(idx.posIndexes) {
			continue
		}
		pi := &idx.posIndexes[p]
		// Only declare Present/Absent when EVERY recording of this shape
		// contributed a hash to slot p.
		if len(pi.hashes) != idx.NumRecs {
			continue
		}
		liveSl := liveSlots[p]
		if liveSl.Class == ShapeBucketSlotUnsafe || liveSl.Class == ShapeBucketSlotDate {
			continue
		}
		if isShapeBucketUnsafeFieldForPresence(liveSl) {
			continue
		}
		if !liveSl.IsNullOrAbsent && isShapeBucketRedactedSentinel(strings.TrimSpace(liveSl.Value)) {
			continue
		}
		if idx.posHasUncertainNum != nil && p < len(idx.posHasUncertainNum) && idx.posHasUncertainNum[p] && isShapeBucketLargePlainNumber(liveSl) {
			continue
		}
		h, ok := idx.canonicalQuerySlotHash(p, liveSl)
		if !ok {
			continue
		}
		lo, hi := findHashRange(pi.hashes, h)
		if lo < hi {
			states[p] = ShapeBucketSlotPresencePresent
		} else {
			states[p] = ShapeBucketSlotPresenceAbsent
		}
	}

	return ShapeBucketSlotPresenceResult{
		Usable:               true,
		States:               states,
		RepresentativeRecIdx: repIdx,
		HasRepresentative:    hasRep,
	}
}

func (idx *ShapeBucketIndex) pickPresenceRepresentative(opts ShapeBucketQueryOpts) (uint32, bool) {
	if idx == nil || idx.NumRecs == 0 {
		return 0, false
	}
	var (
		hasOptMatch bool
		optMatchIdx uint32
	)
	for i := 0; i < idx.NumRecs; i++ {
		ri := uint32(i)
		if !idx.recMatchesOpts(ri, opts) {
			continue
		}
		if opts.LoginHash == 0 || idx.recs[ri].LoginHash == opts.LoginHash {
			return ri, true
		}
		if !hasOptMatch {
			hasOptMatch = true
			optMatchIdx = ri
		}
	}
	if hasOptMatch {
		return optMatchIdx, true
	}
	return 0, true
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
