package dynamicval

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211

	originBitOutside      uint8 = 1 << 0 // seen in any recorded ANSWER or open test's INBOUND request
	originBitRecorded     uint8 = 1 << 1 // seen in any recorded mock (request or answer)
	originBitLegacyShared uint8 = 1 << 2 // legacy AddRecorded(mockName, v) seen in >=2 distinct mockNames
	originBitInbound      uint8 = 1 << 3 // explicitly added as inbound/outside (preserved when recorded compact dates are pruned)
)

// KnownSet is a compact, hash-only origin index of values seen across a staged
// test set and an open test's inbound request.
//
// Zero raw strings are retained on the heap: every value is normalized
// (trimmed, ASCII-lowercased, and dashless-canonicalized for UUIDs) and hashed
// into a 64-bit FNV-1a digest. Calling Freeze compacts the mutable maps into
// sorted []uint64 slices (8 bytes per distinct hash, zero Go pointers) for
// immutable, lock-free concurrent reads across the whole staged test set.
//
// Origin semantics (one-bit model):
//   - FromOutside(v): true iff v appeared in ANY recorded answer (count >= 1)
//     OR in the open test's inbound request. Values seen ONLY in outgoing
//     requests — even across two or more outgoing calls — do NOT set
//     FromOutside ("made by the app").
//   - InRecordedSet(v): true iff v appeared anywhere in the recorded set
//     (any recorded request or answer, count >= 1), so swapping a live value
//     to another tenant's or another recorded call's value stays refused.
//   - Token-answer origin: values extracted from credential/token fields of
//     recorded answers also record hash(token) -> hash(endpointKey) so callers
//     can allow rotation from the same token call while refusing cross-tenant
//     swaps.
type compactCalToken struct {
	raw [8]byte
	n   uint8
}

func (c compactCalToken) str() string {
	return string(c.raw[:c.n])
}

func parseCompactCalToken(s string) (compactCalToken, bool) {
	switch len(s) {
	case 8:
		if _, ok := parseCompactCalendarDate(s); ok {
			var ct compactCalToken
			copy(ct.raw[:], s)
			ct.n = 8
			return ct, true
		}
	case 6:
		if _, _, ok := parseCompactYearMonth(s); ok {
			var ct compactCalToken
			copy(ct.raw[:], s)
			ct.n = 6
			return ct, true
		}
		if _, _, ok := parseCompactYearWeek(s); ok {
			var ct compactCalToken
			copy(ct.raw[:], s)
			ct.n = 6
			return ct, true
		}
	}
	return compactCalToken{}, false
}

func isCompactCalNearClock(s string, clock time.Time) bool {
	if clock.IsZero() {
		return false
	}
	switch len(s) {
	case 8:
		return isCompactDateWithinWindow(s, clock, MaxRelativeTimeOffset)
	case 6:
		return isCompactYearMonthWithinWindow(s, clock, 24) || isCompactYearWeekWithinWindow(s, clock, 60)
	}
	return false
}

// minRecordedOrderNano is 2000-01-01T00:00:00Z in Unix nanoseconds, separating
// real recording timestamps passed to MergeMockOriginAtStream from synthetic
// sequence counters (1, 2, ...) and untimed negative order sentinels.
const minRecordedOrderNano int64 = 946684800_000_000_000

type inboundPairEdge struct {
	from [32]byte
	to   [32]byte
}

const (
	// maxInboundLiveValues bounds how many distinct non-weak inbound pair live
	// halves are retained for whole-shape shortcut substring checks. Exceeding
	// this cap sets inboundLiveOverflow so LiveContainsInboundLive fails closed.
	maxInboundLiveValues = 256
	// maxInboundLiveBytes bounds total retained bytes across inboundLive.
	maxInboundLiveBytes = 32 << 10
)

type inboundLiveEntry struct {
	raw     string
	lower   string
	uuidAlt string
}

func formatDashedUUID32(u [32]byte) string {
	var buf [36]byte
	copy(buf[0:8], u[0:8])
	buf[8] = '-'
	copy(buf[9:13], u[8:12])
	buf[13] = '-'
	copy(buf[14:18], u[12:16])
	buf[18] = '-'
	copy(buf[19:23], u[16:20])
	buf[23] = '-'
	copy(buf[24:36], u[20:32])
	return string(buf[:])
}

func makeInboundLiveEntry(sent string) (inboundLiveEntry, bool) {
	raw := trimASCIIWhitespace(sent)
	if raw == "" || isWeakInboundToken(raw) {
		return inboundLiveEntry{}, false
	}
	lower := strings.ToLower(raw)
	uuidAlt := ""
	if c, ok := canonicalUUID32Lower(raw); ok {
		if len(raw) == 36 {
			uuidAlt = string(c[:])
		} else if len(raw) == 32 {
			uuidAlt = formatDashedUUID32(c)
		}
	}
	return inboundLiveEntry{
		raw:     raw,
		lower:   lower,
		uuidAlt: uuidAlt,
	}, true
}

func compareInboundLiveEntry(a, b inboundLiveEntry) int {
	if a.lower != b.lower {
		if a.lower < b.lower {
			return -1
		}
		return 1
	}
	if a.raw != b.raw {
		if a.raw < b.raw {
			return -1
		}
		return 1
	}
	if a.uuidAlt != b.uuidAlt {
		if a.uuidAlt < b.uuidAlt {
			return -1
		}
		return 1
	}
	return 0
}

type KnownSet struct {
	// Mutable build-time tables (guarded by mu; cleared on Freeze to release
	// build overhead). Once frozen is stored true, all read methods take the
	// lock-free fast path over the immutable sorted []uint64 slices.
	mu                  sync.RWMutex
	entries             originBuildTable
	tokenEndpoints      map[uint64]uint64
	compactCal          map[uint64]compactCalToken
	answerDates         map[uint64]struct{}
	reqDates            map[uint64]struct{}
	inboundPairs        map[[32]byte]struct{}
	inboundFieldPairs   map[[32]byte]struct{}
	inboundFields       map[[32]byte]struct{}
	inboundAnyValues    []uint64
	inboundAnyTruncated bool
	inboundByRec        map[[32]byte][][32]byte
	inboundByLive       map[[32]byte][][32]byte
	inboundLive         []inboundLiveEntry
	inboundLiveSeen     map[string]struct{}
	inboundLiveBytes    int
	inboundLiveOverflow bool
	phraseWordFlags     map[uint64]uint8
	phraseWordFirstResp map[uint64]int64
	recordedPhrases     map[uint64]struct{}
	phraseIndexCut      bool
	recordedPhraseCut   bool
	phraseCutReason     string
	inboundDays         map[uint32]struct{}
	recordedAt          time.Time
	mergeSeq            int64

	// Immutable post-Freeze tables: sorted []uint64 (8 bytes/entry, noscan).
	frozen                    atomic.Bool
	frozenPhraseCut           bool
	frozenRecPhraseCut        bool
	frozenPhraseCutReason     string
	outsideHashes             []uint64
	outsideRespStartNanos     []int64
	recordHashes              []uint64
	sharedHashes              []uint64
	answerDateHashes          []uint64
	outsidePhraseWordHashes   []uint64
	phraseRespKeys            []uint64
	phraseRespStartNanos      []int64
	recordedPhraseHashes      []uint64
	tokenKeys                 []uint64
	tokenVals                 []uint64
	respStartKeys             []uint64
	respStartNanos            []int64
	frozenInboundPairs        [][32]byte
	frozenInboundFieldPairs   [][32]byte
	frozenInboundFields       [][32]byte
	frozenInboundAnyValues    []uint64
	frozenInboundAnyTruncated bool
	frozenInboundByRec        []inboundPairEdge
	frozenInboundByLive       []inboundPairEdge
	frozenInboundLive         []inboundLiveEntry
	frozenInboundLiveOverflow bool
	frozenInboundDays         []uint32
}

// NewKnownSet returns an empty mutable KnownSet.
func NewKnownSet() *KnownSet {
	return &KnownSet{}
}

// SetRecordedAt records the mock's capture clock on a mutable KnownSet so
// compact YYYYMMDD, YYYYMM, and YYYYWW values near that clock are excluded
// from recorded indexing while far-from-clock numeric IDs remain indexed.
func (s *KnownSet) SetRecordedAt(t time.Time) {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		s.recordedAt = t
		if !t.IsZero() && len(s.compactCal) > 0 {
			for h, ct := range s.compactCal {
				if !isCompactCalNearClock(ct.str(), t) {
					continue
				}
				delete(s.compactCal, h)
				if f, ok := s.entries.pruneCompactCalDate(h); ok {
					if f&originBitOutside != 0 && f&originBitInbound == 0 {
						if s.answerDates == nil {
							s.answerDates = make(map[uint64]struct{})
						}
						s.answerDates[h] = struct{}{}
					} else if f&originBitRecorded != 0 && f&originBitOutside == 0 {
						if s.reqDates == nil {
							s.reqDates = make(map[uint64]struct{})
						}
						s.reqDates[h] = struct{}{}
					}
				}
			}
		}
	}
	s.mu.Unlock()
}

// Reset clears a mutable KnownSet for reuse across mocks without reallocating
// its backing maps. No-op on nil or frozen sets.
func (s *KnownSet) Reset() {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	s.entries.reset()
	if len(s.tokenEndpoints) > 0 {
		clear(s.tokenEndpoints)
	}
	if len(s.compactCal) > 0 {
		clear(s.compactCal)
	}
	if len(s.answerDates) > 0 {
		clear(s.answerDates)
	}
	if len(s.reqDates) > 0 {
		clear(s.reqDates)
	}
	if len(s.inboundPairs) > 0 {
		clear(s.inboundPairs)
	}
	if len(s.inboundFieldPairs) > 0 {
		clear(s.inboundFieldPairs)
	}
	if len(s.inboundFields) > 0 {
		clear(s.inboundFields)
	}
	if len(s.inboundAnyValues) > 0 {
		s.inboundAnyValues = s.inboundAnyValues[:0]
	}
	s.inboundAnyTruncated = false
	if len(s.inboundByRec) > 0 {
		clear(s.inboundByRec)
	}
	if len(s.inboundByLive) > 0 {
		clear(s.inboundByLive)
	}
	if len(s.inboundLive) > 0 {
		s.inboundLive = s.inboundLive[:0]
	}
	if len(s.inboundLiveSeen) > 0 {
		clear(s.inboundLiveSeen)
	}
	s.inboundLiveBytes = 0
	s.inboundLiveOverflow = false
	if len(s.phraseWordFlags) > 0 {
		clear(s.phraseWordFlags)
	}
	if len(s.phraseWordFirstResp) > 0 {
		clear(s.phraseWordFirstResp)
	}
	if len(s.recordedPhrases) > 0 {
		clear(s.recordedPhrases)
	}
	s.phraseIndexCut = false
	s.recordedPhraseCut = false
	s.phraseCutReason = ""
	if len(s.inboundDays) > 0 {
		clear(s.inboundDays)
	}
	s.recordedAt = time.Time{}
	s.mergeSeq = 0
	s.mu.Unlock()
}

// MergeMockOrigin merges a single mock's request hashes (reqSet) and response
// hashes (respSet) into s using a monotonically increasing fallback order.
// Callers with recording timestamps should use MergeMockOriginAt so time order
// is enforced chronologically regardless of iteration order.
func (s *KnownSet) MergeMockOrigin(reqSet, respSet *KnownSet) {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return
	}
	s.mergeSeq++
	s.mergeMockOriginLocked(reqSet, respSet, s.mergeSeq, s.mergeSeq, false)
}

// MergeMockOriginAt merges a single mock's request hashes (reqSet) and
// response hashes (respSet) into s at the given chronological order values
// (typically reqTimestamp.UnixNano() / resTimestamp.UnixNano(), or a monotonic
// fallback sequence when timestamps are absent) for single-piece answers.
//
// Every value in reqSet or respSet is marked InRecordedSet (originBitRecorded)
// and updates firstReqOrder[h] (for reqSet). A value in respSet updates
// firstRespOrder[h] and its token-endpoint origin ONLY when it did NOT already
// appear in that same mock's own request (reqSet). At Freeze (and on mutable
// reads), a merged value counts as FromOutside ONLY when an answer brought it
// strictly BEFORE the first outgoing request that carried it (or no outgoing
// request ever carried it). Explicitly added inbound/outside values always
// count as FromOutside.
func (s *KnownSet) MergeMockOriginAt(reqSet, respSet *KnownSet, reqOrder, respOrder int64) {
	s.MergeMockOriginAtStream(reqSet, respSet, reqOrder, respOrder, false)
}

// MergeMockOriginAtStream merges a single mock's request and response hashes
// with explicit stream semantics.
//
// When isStream is true (real streams such as text/event-stream, ndjson, gRPC
// streams, and Kafka streams), a token in the stream may have arrived as early
// as reqOrder, so overlapping calls at reqOrder <= t <= respOrder see
// AnsweredBefore == true (VerdictUnclear).
//
// When isStream is false (single-piece answers including HTTP long polls and
// SQS ReceiveMessage), the answer cannot have delivered a token before it
// ended at respOrder, so AnsweredBefore triggers only at t >= respOrder.
func (s *KnownSet) MergeMockOriginAtStream(reqSet, respSet *KnownSet, reqOrder, respOrder int64, isStream bool) {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return
	}
	s.mergeMockOriginLocked(reqSet, respSet, reqOrder, respOrder, isStream)
}

func (s *KnownSet) mergeMockOriginLocked(reqSet, respSet *KnownSet, reqOrder, respOrder int64, isStream bool) {
	var recClock time.Time
	if reqOrder >= minRecordedOrderNano {
		recClock = time.Unix(0, reqOrder).UTC()
	} else if respOrder >= minRecordedOrderNano {
		recClock = time.Unix(0, respOrder).UTC()
	} else if !s.recordedAt.IsZero() {
		recClock = s.recordedAt
	}
	if reqSet != nil {
		reqSet.mu.RLock()
		defer reqSet.mu.RUnlock()
		if recClock.IsZero() && !reqSet.recordedAt.IsZero() {
			recClock = reqSet.recordedAt
		}
	}
	if respSet != nil {
		respSet.mu.RLock()
		defer respSet.mu.RUnlock()
		if recClock.IsZero() && !respSet.recordedAt.IsZero() {
			recClock = respSet.recordedAt
		}
	}
	var reqDates map[uint64]struct{}
	if reqSet != nil {
		reqDates = reqSet.reqDates
		reqSet.entries.forEachResolved(func(h uint64, _ originResolvedEntry) {
			if reqSet.compactCal != nil {
				if ct, ok := reqSet.compactCal[h]; ok {
					if !recClock.IsZero() && isCompactCalNearClock(ct.str(), recClock) {
						if s.reqDates == nil {
							s.reqDates = make(map[uint64]struct{})
						}
						s.reqDates[h] = struct{}{}
						return
					}
					if recClock.IsZero() {
						if s.compactCal == nil {
							s.compactCal = make(map[uint64]compactCalToken)
						}
						s.compactCal[h] = ct
					}
				}
			}
			s.entries.recordReqOrder(h, reqOrder)
		})
		if len(reqDates) > 0 {
			if s.reqDates == nil {
				s.reqDates = make(map[uint64]struct{}, len(reqDates))
			}
			for h := range reqDates {
				s.reqDates[h] = struct{}{}
			}
		}
	}
	reqEchoed := func(h uint64) bool {
		return reqSet != nil && reqSet.entries.containsAny(h)
	}
	if respSet != nil {
		var startOrd int64
		if isStream && reqOrder > 0 {
			startOrd = reqOrder
		} else if respOrder > 0 {
			startOrd = respOrder
		}
		respSet.entries.forEachResolved(func(h uint64, re originResolvedEntry) {
			f := re.flags
			if respSet.compactCal != nil {
				if ct, ok := respSet.compactCal[h]; ok {
					if !recClock.IsZero() && isCompactCalNearClock(ct.str(), recClock) {
						if f&originBitOutside != 0 {
							echoedFlag := reqEchoed(h)
							_, echoedDate := reqDates[h]
							if !echoedFlag && !echoedDate {
								if s.answerDates == nil {
									s.answerDates = make(map[uint64]struct{})
								}
								s.answerDates[h] = struct{}{}
							}
						}
						return
					}
					if recClock.IsZero() {
						if s.compactCal == nil {
							s.compactCal = make(map[uint64]compactCalToken)
						}
						s.compactCal[h] = ct
					}
				}
			}
			if reqEchoed(h) {
				s.entries.addFlag(h, originBitRecorded)
				return
			}
			extraFlags := uint8(0)
			if f&originBitLegacyShared != 0 {
				extraFlags |= originBitLegacyShared
			}
			if f&originBitOutside != 0 {
				s.entries.recordRespOrder(h, extraFlags, startOrd, respOrder)
			} else {
				s.entries.addFlag(h, originBitRecorded|extraFlags)
			}
		})
		if len(respSet.tokenEndpoints) > 0 {
			if s.tokenEndpoints == nil {
				s.tokenEndpoints = make(map[uint64]uint64, len(respSet.tokenEndpoints))
			}
			for tokH, epH := range respSet.tokenEndpoints {
				if reqEchoed(tokH) {
					continue
				}
				if prev, exists := s.tokenEndpoints[tokH]; !exists {
					s.tokenEndpoints[tokH] = epH
				} else if prev != epH {
					s.tokenEndpoints[tokH] = 0
				}
			}
		}
		if len(respSet.answerDates) > 0 {
			for h := range respSet.answerDates {
				if reqEchoed(h) {
					continue
				}
				if _, echoedDate := reqDates[h]; echoedDate {
					continue
				}
				if s.answerDates == nil {
					s.answerDates = make(map[uint64]struct{}, len(respSet.answerDates))
				}
				s.answerDates[h] = struct{}{}
			}
		}
	}
	s.mergePhraseWordsLocked(reqSet, respSet, reqOrder, respOrder, isStream)
}

func (s *KnownSet) isHashOutsideMutableLocked(h uint64) bool {
	e, ok := s.entries.lookup(h)
	return ok && e.isOutside()
}

// Freeze compacts the KnownSet into sorted, pointer-free []uint64 slices and
// releases the build-time maps. Once frozen, all read methods are lock-free
// and safe for concurrent use without synchronization.
func (s *KnownSet) Freeze() {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return
	}
	outside, outsideRespStarts, recorded, shared, respStarts := s.entries.freezeIntoWithOutsideRespStarts()

	if len(respStarts) > 0 {
		s.respStartKeys = make([]uint64, len(respStarts))
		s.respStartNanos = make([]int64, len(respStarts))
		for i, e := range respStarts {
			s.respStartKeys[i] = e.h
			s.respStartNanos[i] = e.start
		}
	}

	if len(s.tokenEndpoints) > 0 {
		type kv struct{ k, v uint64 }
		pairs := make([]kv, 0, len(s.tokenEndpoints))
		for k, v := range s.tokenEndpoints {
			pairs = append(pairs, kv{k: k, v: v})
		}
		slices.SortFunc(pairs, func(a, b kv) int {
			if a.k < b.k {
				return -1
			}
			if a.k > b.k {
				return 1
			}
			return 0
		})
		s.tokenKeys = make([]uint64, len(pairs))
		s.tokenVals = make([]uint64, len(pairs))
		for i, p := range pairs {
			s.tokenKeys[i] = p.k
			s.tokenVals[i] = p.v
		}
	}

	var answerDates []uint64
	if len(s.answerDates) > 0 {
		answerDates = make([]uint64, 0, len(s.answerDates))
		for h := range s.answerDates {
			answerDates = append(answerDates, h)
		}
	}

	var frozenPairs [][32]byte
	if len(s.inboundPairs) > 0 {
		frozenPairs = make([][32]byte, 0, len(s.inboundPairs))
		for d := range s.inboundPairs {
			frozenPairs = append(frozenPairs, d)
		}
		slices.SortFunc(frozenPairs, func(a, b [32]byte) int {
			return bytes.Compare(a[:], b[:])
		})
	}

	var frozenFieldPairs [][32]byte
	if len(s.inboundFieldPairs) > 0 {
		frozenFieldPairs = make([][32]byte, 0, len(s.inboundFieldPairs))
		for d := range s.inboundFieldPairs {
			frozenFieldPairs = append(frozenFieldPairs, d)
		}
		slices.SortFunc(frozenFieldPairs, func(a, b [32]byte) int {
			return bytes.Compare(a[:], b[:])
		})
	}

	var frozenFields [][32]byte
	if len(s.inboundFields) > 0 {
		frozenFields = make([][32]byte, 0, len(s.inboundFields))
		for d := range s.inboundFields {
			frozenFields = append(frozenFields, d)
		}
		slices.SortFunc(frozenFields, func(a, b [32]byte) int {
			return bytes.Compare(a[:], b[:])
		})
	}

	var frozenAnyValues []uint64
	if len(s.inboundAnyValues) > 0 {
		frozenAnyValues = s.inboundAnyValues
		slices.Sort(frozenAnyValues)
		frozenAnyValues = slices.Compact(frozenAnyValues)
	}
	frozenAnyTruncated := s.inboundAnyTruncated

	var frozenByRec []inboundPairEdge
	if len(s.inboundByRec) > 0 {
		for k, vals := range s.inboundByRec {
			for _, v := range vals {
				frozenByRec = append(frozenByRec, inboundPairEdge{from: k, to: v})
			}
		}
		slices.SortFunc(frozenByRec, compareInboundPairEdge)
		frozenByRec = dedupSortedInboundPairEdges(frozenByRec)
	}

	var frozenByLive []inboundPairEdge
	if len(s.inboundByLive) > 0 {
		for k, vals := range s.inboundByLive {
			for _, v := range vals {
				frozenByLive = append(frozenByLive, inboundPairEdge{from: k, to: v})
			}
		}
		slices.SortFunc(frozenByLive, compareInboundPairEdge)
		frozenByLive = dedupSortedInboundPairEdges(frozenByLive)
	}

	var frozenInboundLive []inboundLiveEntry
	frozenInboundLiveOverflow := s.inboundLiveOverflow
	if !frozenInboundLiveOverflow && len(s.inboundLive) > 0 {
		frozenInboundLive = make([]inboundLiveEntry, len(s.inboundLive))
		copy(frozenInboundLive, s.inboundLive)
		slices.SortFunc(frozenInboundLive, compareInboundLiveEntry)
	}

	var frozenDays []uint32
	if len(s.inboundDays) > 0 {
		frozenDays = make([]uint32, 0, len(s.inboundDays))
		for d := range s.inboundDays {
			frozenDays = append(frozenDays, d)
		}
		slices.Sort(frozenDays)
	}

	// Release mutable build maps before sorting remaining small slices so peak
	// memory stays lean. outside, recorded, and shared are already sorted by
	// originBuildTable.freezeInto.
	s.entries.release()
	s.tokenEndpoints = nil
	s.compactCal = nil
	s.answerDates = nil
	s.reqDates = nil
	s.inboundPairs = nil
	s.inboundFieldPairs = nil
	s.inboundFields = nil
	s.inboundAnyValues = nil
	s.inboundAnyTruncated = false
	s.inboundByRec = nil
	s.inboundByLive = nil
	s.inboundLive = nil
	s.inboundLiveSeen = nil
	s.inboundLiveBytes = 0
	s.inboundLiveOverflow = false
	s.inboundDays = nil
	s.recordedAt = time.Time{}

	slices.Sort(answerDates)
	s.outsideHashes = outside
	s.outsideRespStartNanos = outsideRespStarts
	s.recordHashes = recorded
	s.sharedHashes = shared
	s.answerDateHashes = answerDates
	s.frozenInboundPairs = frozenPairs
	s.frozenInboundFieldPairs = frozenFieldPairs
	s.frozenInboundFields = frozenFields
	s.frozenInboundAnyValues = frozenAnyValues
	s.frozenInboundAnyTruncated = frozenAnyTruncated
	s.frozenInboundByRec = frozenByRec
	s.frozenInboundByLive = frozenByLive
	s.frozenInboundLive = frozenInboundLive
	s.frozenInboundLiveOverflow = frozenInboundLiveOverflow
	s.freezePhraseWordsLocked()
	s.frozenInboundDays = frozenDays
	s.frozen.Store(true)
}

// Frozen reports whether Freeze has completed and the KnownSet holds only its
// immutable sorted fingerprint tables.
func (s *KnownSet) Frozen() bool {
	return s != nil && s.frozen.Load()
}

// EstimatedBuildBytes returns a conservative O(1) estimate of the heap bytes
// held by a mutable KnownSet's build-time maps and slices (0 when nil or
// already frozen). Used by OriginIndexBuilder to enforce MaxOriginIndexBuildBytes.
func (s *KnownSet) EstimatedBuildBytes() int64 {
	if s == nil || s.frozen.Load() {
		return 0
	}
	s.mu.RLock()
	n := s.estimatedBuildBytesLocked()
	s.mu.RUnlock()
	return n
}

func (s *KnownSet) estimatedBuildBytesLocked() int64 {
	if s.frozen.Load() {
		return 0
	}
	// Map bucket + load-factor + growth headroom (~2x slot size per live entry):
	//   map[uint64]uint8 / map[uint64]uint64 / map[uint64]int64 -> 32 B/entry
	//   map[uint64]respTimeSpan / map[uint64]compactCalToken    -> 48 B/entry
	//   map[uint64]struct{}                                     -> 16 B/entry
	//   map[[32]byte]struct{}                                   -> 64 B/entry
	//   map[[32]byte][][32]byte                                 -> 128 B/entry
	//   map[uint32]struct{}                                     -> 8 B/entry
	return s.entries.estimatedBytes() +
		int64(len(s.tokenEndpoints))*32 +
		int64(len(s.compactCal))*48 +
		int64(len(s.answerDates))*16 +
		int64(len(s.reqDates))*16 +
		int64(len(s.phraseWordFlags))*32 +
		int64(len(s.phraseWordFirstResp))*32 +
		int64(len(s.recordedPhrases))*16 +
		int64(len(s.inboundPairs))*64 +
		int64(len(s.inboundFieldPairs))*64 +
		int64(len(s.inboundFields))*64 +
		int64(cap(s.inboundAnyValues))*8 +
		int64(len(s.inboundByRec))*128 +
		int64(len(s.inboundByLive))*128 +
		int64(len(s.inboundDays))*8
}

// FrozenBytes returns the exact backing-slice byte footprint of a frozen
// KnownSet's sorted fingerprint tables (0 if nil or not yet frozen).
func (s *KnownSet) FrozenBytes() int64 {
	if s == nil || !s.frozen.Load() {
		return 0
	}
	var inboundLiveBytes int64
	for _, ent := range s.frozenInboundLive {
		inboundLiveBytes += 48 + int64(len(ent.raw)+len(ent.lower)+len(ent.uuidAlt))
	}
	return int64(cap(s.outsideHashes))*8 +
		int64(cap(s.outsideRespStartNanos))*8 +
		int64(cap(s.recordHashes))*8 +
		int64(cap(s.sharedHashes))*8 +
		int64(cap(s.answerDateHashes))*8 +
		int64(cap(s.outsidePhraseWordHashes))*8 +
		int64(cap(s.phraseRespKeys))*8 +
		int64(cap(s.phraseRespStartNanos))*8 +
		int64(cap(s.recordedPhraseHashes))*8 +
		int64(cap(s.tokenKeys))*8 +
		int64(cap(s.tokenVals))*8 +
		int64(cap(s.respStartKeys))*8 +
		int64(cap(s.respStartNanos))*8 +
		int64(cap(s.frozenInboundPairs))*32 +
		int64(cap(s.frozenInboundFieldPairs))*32 +
		int64(cap(s.frozenInboundFields))*32 +
		int64(cap(s.frozenInboundAnyValues))*8 +
		int64(cap(s.frozenInboundByRec))*64 +
		int64(cap(s.frozenInboundByLive))*64 +
		inboundLiveBytes +
		int64(cap(s.frozenInboundDays))*4
}

// EqualFrozen reports whether s and other are both frozen and hold identical
// sorted fingerprint tables and cut flags. Used to verify value-for-value
// equivalence between pre-built and scan-built origin indexes.
func (s *KnownSet) EqualFrozen(other *KnownSet) bool {
	if s == other {
		return true
	}
	if s == nil || other == nil || !s.frozen.Load() || !other.frozen.Load() {
		return false
	}
	return s.frozenPhraseCut == other.frozenPhraseCut &&
		s.frozenRecPhraseCut == other.frozenRecPhraseCut &&
		s.frozenPhraseCutReason == other.frozenPhraseCutReason &&
		slices.Equal(s.outsideHashes, other.outsideHashes) &&
		slices.Equal(s.outsideRespStartNanos, other.outsideRespStartNanos) &&
		slices.Equal(s.recordHashes, other.recordHashes) &&
		slices.Equal(s.sharedHashes, other.sharedHashes) &&
		slices.Equal(s.answerDateHashes, other.answerDateHashes) &&
		slices.Equal(s.outsidePhraseWordHashes, other.outsidePhraseWordHashes) &&
		slices.Equal(s.phraseRespKeys, other.phraseRespKeys) &&
		slices.Equal(s.phraseRespStartNanos, other.phraseRespStartNanos) &&
		slices.Equal(s.recordedPhraseHashes, other.recordedPhraseHashes) &&
		slices.Equal(s.tokenKeys, other.tokenKeys) &&
		slices.Equal(s.tokenVals, other.tokenVals) &&
		slices.Equal(s.respStartKeys, other.respStartKeys) &&
		slices.Equal(s.respStartNanos, other.respStartNanos) &&
		slices.Equal(s.frozenInboundPairs, other.frozenInboundPairs) &&
		slices.Equal(s.frozenInboundFieldPairs, other.frozenInboundFieldPairs) &&
		slices.Equal(s.frozenInboundFields, other.frozenInboundFields) &&
		slices.Equal(s.frozenInboundAnyValues, other.frozenInboundAnyValues) &&
		s.frozenInboundAnyTruncated == other.frozenInboundAnyTruncated &&
		slices.Equal(s.frozenInboundByRec, other.frozenInboundByRec) &&
		slices.Equal(s.frozenInboundByLive, other.frozenInboundByLive) &&
		s.frozenInboundLiveOverflow == other.frozenInboundLiveOverflow &&
		slices.Equal(s.frozenInboundLive, other.frozenInboundLive) &&
		slices.Equal(s.frozenInboundDays, other.frozenInboundDays)
}

// HashCount returns the number of distinct hashes in the fromOutside and
// inRecordedSet tables.
func (s *KnownSet) HashCount() (outside, recorded int) {
	if s == nil {
		return 0, 0
	}
	if s.frozen.Load() {
		return len(s.outsideHashes), len(s.recordHashes)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.outsideHashes), len(s.recordHashes)
	}
	s.entries.forEachResolved(func(_ uint64, e originResolvedEntry) {
		if e.isOutside() {
			outside++
		}
		if e.flags&originBitRecorded != 0 {
			recorded++
		}
	})
	return outside, recorded
}

// Add marks v as a known outside/inbound value (always refused as dynamic).
func (s *KnownSet) Add(v string) {
	s.AddInbound(v)
}

// AddInbound marks v as originating from the open test's inbound request.
// Single-token values up to MaxJWTLen are also indexed into the phrase-word
// table; callers passing full bodies larger than MaxJWTLen must also call
// AddInboundTokensFromText (values above maxPhraseTextScanBytes mark the
// phrase index cut immediately so direct oversized calls still fail closed).
func (s *KnownSet) AddInbound(v string) {
	s.addInbound(v, true, true)
	if len(v) <= MaxJWTLen {
		s.addPhraseTextOrScalar(v, true, false, false)
	} else if len(v) > maxPhraseTextScanBytes {
		s.markPhraseCutReason(true, false, false, phraseCutReasonTextSize)
	}
}

// AddInboundHeader records an inbound HTTP/gRPC header (headerName, val) with
// FromOutside (for >=6-char values), field-value, any-inbound-value, and phrase
// indexing. Unix-epoch inbound days (10/13-digit integers) are never extracted
// from HTTP headers, and all calendar-day extraction (raw and decoded) is
// skipped for auth, cookie, signature, tracing, and transport-clock headers.
func (s *KnownSet) AddInboundHeader(headerName, val string) {
	if s == nil || s.frozen.Load() || val == "" {
		return
	}
	noDay := isNoDayInboundHeaderName(headerName)
	trimmed := trimASCIIWhitespace(val)
	if len(trimmed) >= 6 {
		s.addInboundOpts(val, true, !noDay, false)
	} else if trimmed != "" && headerName == "" {
		s.addInboundAnyValue(trimmed)
	}
	if len(val) <= MaxJWTLen {
		s.addPhraseTextOrScalar(val, true, false, false)
	} else if len(val) > maxPhraseTextScanBytes {
		s.markPhraseCutReason(true, false, false, phraseCutReasonTextSize)
	}
	s.addInboundTokensFromTextOpts(val, noDay, true)
	if headerName != "" && trimmed != "" {
		if len(trimmed) > MaxJWTLen {
			s.markInboundAnyTruncated()
			s.addPhraseTextOrScalar(trimmed, true, false, false)
		} else {
			s.addInboundFieldValueOnly(headerName, trimmed)
			if !noDay {
				s.addInboundDaysFromValueOpts(trimmed, false)
			}
			if trimmed != val {
				s.addPhraseTextOrScalar(trimmed, true, false, false)
			}
		}
	}
}

func (s *KnownSet) addInboundOutsideOnlyNoDays(v string) {
	if s == nil || s.frozen.Load() {
		return
	}
	if h, canonical, hasCanon, ok := hashKnownValue(v); ok {
		s.mu.Lock()
		if !s.frozen.Load() {
			s.entries.addFlag(h, originBitOutside|originBitInbound)
			if hasCanon {
				s.entries.addFlag(canonical, originBitOutside|originBitInbound)
			}
		}
		s.mu.Unlock()
	}
}

func (s *KnownSet) addInbound(v string, recordAnyValue, allowUnixEpoch bool) {
	s.addInboundOpts(v, recordAnyValue, true, allowUnixEpoch)
}

func (s *KnownSet) addInboundOpts(v string, recordAnyValue, extractDays, allowUnixEpoch bool) {
	if s == nil || s.frozen.Load() {
		return
	}
	if recordAnyValue && len(v) > MaxJWTLen {
		s.markInboundAnyTruncated()
	}
	if h, canonical, hasCanon, ok := hashKnownValue(v); ok {
		s.mu.Lock()
		if !s.frozen.Load() {
			s.entries.addFlag(h, originBitOutside|originBitInbound)
			if hasCanon {
				s.entries.addFlag(canonical, originBitOutside|originBitInbound)
			}
			if recordAnyValue && len(v) <= MaxJWTLen {
				s.appendInboundAnyValueLocked(h, canonical, hasCanon)
			}
		}
		s.mu.Unlock()
	}
	if extractDays {
		s.addInboundDaysFromValueOpts(v, allowUnixEpoch)
	}
}

func (s *KnownSet) markInboundAnyTruncated() {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		s.inboundAnyTruncated = true
	}
	s.mu.Unlock()
}

func packInboundCalendarDay(year, month, day int) uint32 {
	if year < 1900 || year > 2100 || month < 1 || month > 12 || day < 1 || day > 31 {
		return 0
	}
	return uint32(year*10000 + month*100 + day)
}

// HasInboundDays reports whether s holds at least one calendar day extracted
// from the open test's own inbound request.
func (s *KnownSet) HasInboundDays() bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		return len(s.frozenInboundDays) > 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.frozenInboundDays) > 0
	}
	return len(s.inboundDays) > 0
}

// HasInboundDay reports whether the calendar date (year, month, day) appeared
// in the open test's own inbound request.
func (s *KnownSet) HasInboundDay(year, month, day int) bool {
	if s == nil {
		return false
	}
	packed := packInboundCalendarDay(year, month, day)
	if packed == 0 {
		return false
	}
	if s.frozen.Load() {
		if len(s.frozenInboundDays) == 0 {
			return false
		}
		_, found := slices.BinarySearch(s.frozenInboundDays, packed)
		return found
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if len(s.frozenInboundDays) == 0 {
			return false
		}
		_, found := slices.BinarySearch(s.frozenInboundDays, packed)
		return found
	}
	if len(s.inboundDays) == 0 {
		return false
	}
	_, exists := s.inboundDays[packed]
	return exists
}

func (s *KnownSet) addInboundDaysFromValueOpts(v string, allowUnixEpoch bool) {
	if s == nil || s.frozen.Load() || len(v) < 8 || len(v) > maxOutsideClockLen {
		return
	}
	var daysBuf [8]uint32
	n := 0
	var overflow []uint32
	extractCalendarDaysFromStringOpts(v, allowUnixEpoch, func(packed uint32) {
		if packed == 0 {
			return
		}
		for i := 0; i < n; i++ {
			if daysBuf[i] == packed {
				return
			}
		}
		if n < len(daysBuf) {
			daysBuf[n] = packed
			n++
			return
		}
		overflow = append(overflow, packed)
	})
	if n == 0 {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.inboundDays == nil {
			s.inboundDays = make(map[uint32]struct{}, n+len(overflow))
		}
		for i := 0; i < n; i++ {
			s.inboundDays[daysBuf[i]] = struct{}{}
		}
		for _, d := range overflow {
			s.inboundDays[d] = struct{}{}
		}
	}
	s.mu.Unlock()
}

func isHTTPHeaderNameChars(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func isNoDayInboundHeaderName(headerName string) bool {
	norm := normalizeInboundFieldName(headerName)
	switch norm {
	case "authorization", "proxyauthorization", "cookie", "setcookie",
		"xauthtoken", "xaccesstoken", "xidtoken", "xsessiontoken",
		"xamzsecuritytoken", "xcsrftoken", "xxsrftoken", "xapikey",
		"stripesignature", "xslackrequesttimestamp", "xhubsignature",
		"xhubsignature256", "xsignature", "xwebhooktimestamp",
		"xrequeststart", "xqueuestart",
		"traceparent", "tracestate", "xb3traceid", "xcloudtracecontext",
		"xamzntraceid", "date", "xamzdate", "ifmodifiedsince",
		"ifunmodifiedsince":
		return true
	}
	return false
}

func isNoDayInboundHeaderLine(line string) bool {
	trimmed := trimASCIIWhitespace(line)
	if len(trimmed) < 6 {
		return false
	}
	if len(trimmed) >= 7 && strings.EqualFold(trimmed[:7], "bearer ") {
		return true
	}
	if colon := strings.IndexByte(trimmed, ':'); colon > 0 && colon <= 64 {
		hdrName := trimmed[:colon]
		if isHTTPHeaderNameChars(hdrName) && isNoDayInboundHeaderName(hdrName) {
			return true
		}
	}
	return false
}

func containsNoDayInboundHeaderLine(text string) bool {
	if strings.IndexByte(text, '\n') < 0 {
		return isNoDayInboundHeaderLine(text)
	}
	rest := text
	for rest != "" {
		var line string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = ""
		}
		if isNoDayInboundHeaderLine(line) {
			return true
		}
	}
	return false
}

func isNoEpochInboundFieldName(fieldName string) bool {
	norm := normalizeInboundFieldName(fieldName)
	switch norm {
	case "authorization", "proxyauthorization", "cookie", "setcookie",
		"xauthtoken", "xaccesstoken", "xidtoken", "xsessiontoken",
		"xamzsecuritytoken", "xcsrftoken", "xxsrftoken", "xapikey",
		"ga", "gid", "gat", "fbp", "fbc":
		return true
	}
	return false
}

func (s *KnownSet) addInboundDaysFromTextOpts(text string, forceNoEpoch bool) {
	if s == nil || s.frozen.Load() || len(text) < 8 || len(text) > maxOutsideClockLen {
		return
	}
	if forceNoEpoch {
		s.addInboundDaysFromValueOpts(text, false)
		return
	}
	if strings.IndexByte(text, '\n') < 0 {
		if isNoDayInboundHeaderLine(text) {
			return
		}
		s.addInboundDaysFromValueOpts(text, true)
		return
	}
	rest := text
	for rest != "" {
		var line string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = ""
		}
		if isNoDayInboundHeaderLine(line) {
			continue
		}
		s.addInboundDaysFromValueOpts(line, true)
	}
}

// stripJWTVolatileClaimsJSON returns a JSON object with top-level keys in
// jwtVolatileClaims (iat, exp, nbf, auth_time, etc.) removed so temporal JWT
// or session claims never pollute inboundDays while non-volatile claims remain
// scanned. The second return value reports whether dec was a JSON object.
func stripJWTVolatileClaimsJSON(dec []byte) (string, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(dec, &raw); err != nil {
		return "", false
	}
	if len(raw) == 0 {
		return "", true
	}
	for k := range raw {
		if jwtVolatileClaims[k] {
			delete(raw, k)
		}
	}
	if len(raw) == 0 {
		return "", true
	}
	out, err := json.Marshal(raw)
	if err != nil {
		return "", true
	}
	return string(out), true
}

// extractCalendarDaysFromString extracts wall calendar dates written in plain
// ISO, compact, slash, dot, named dates, partitioned and English month-day-year
// forms, date-hours, date-hour-minutes, RFC3339, SQL datetimes, naive ISO-T,
// AmzDate, or embedded dates inside URLs, keys, or payloads, emitting each
// packed YYYYMMDD uint32 to emit.
func extractCalendarDaysFromString(v string, emit func(packed uint32)) {
	extractCalendarDaysFromStringOpts(v, true, emit)
}

func extractCalendarDaysFromStringOpts(v string, allowUnixEpoch bool, emit func(packed uint32)) {
	if len(v) < 8 || len(v) > maxOutsideClockLen || emit == nil {
		return
	}
	digits := 0
	for i := 0; i < len(v); i++ {
		if v[i] >= '0' && v[i] <= '9' {
			digits++
			if digits >= 5 {
				break
			}
		}
	}
	if digits < 5 {
		return
	}
	emitTime := func(t time.Time) {
		if p := packInboundCalendarDay(t.Year(), int(t.Month()), t.Day()); p != 0 {
			emit(p)
		}
	}
	emitStandalone := func(s string) {
		if len(s) < 8 || len(s) > maxCrossZoneEmbeddedSpan {
			return
		}
		if dk := plainDateKind(s); dk != plainDateNone {
			if dt, err := time.Parse(dk.layout(), s); err == nil {
				emitTime(dt)
			}
		}
		if isAdditionalNumericDate(s) {
			for _, layout := range additionalNumericDateLayouts {
				if dt, err := time.Parse(layout, s); err == nil && dt.Format(layout) == s {
					emitTime(dt)
				}
			}
		}
		if len(s) >= 10 && len(s) <= 12 {
			for _, layout := range crossZoneNamedDateLayouts {
				if dt, err := time.Parse(layout, s); err == nil && dt.Format(layout) == s {
					emitTime(dt)
				}
			}
		}
		if ef, ok := parseExtraDateForm(s); ok {
			emitTime(ef.t)
		}
		if dt, _, ok := parseCrossZoneDateHourMinute(s); ok {
			emitTime(dt)
		}
		if dt, _, ok := parseCrossZoneDateHour(s); ok {
			emitTime(dt)
		}
		if dt, fmtKind := parseTimestamp(s, time.UTC); isISODateTimeFormat(fmtKind) {
			emitTime(dt)
			if hasExplicitDateTimeZone(fmtKind) {
				emitTime(dt.UTC())
			}
		}
	}
	emitEmbeddedOffsetDateTime := func(s string, i int) {
		n := len(s)
		if i+16 > n || s[i+4] != '-' || s[i+7] != '-' ||
			(s[i+10] != 'T' && s[i+10] != 't' && s[i+10] != ' ') || s[i+13] != ':' {
			return
		}
		j := i + 16
		if j+3 <= n && s[j] == ':' && isASCIIDigitByte(s[j+1]) && isASCIIDigitByte(s[j+2]) {
			j += 3
		}
		if j < n && s[j] == '.' {
			k := j + 1
			for k < n && isASCIIDigitByte(s[k]) {
				k++
			}
			if k > j+1 {
				j = k
			}
		}
		if j+1 < n && s[j] == ' ' && (s[j+1] == '+' || s[j+1] == '-') {
			j++
		}
		end := -1
		if j < n && (s[j] == 'Z' || s[j] == 'z') {
			end = j + 1
		} else if j+3 <= n && (s[j] == '+' || s[j] == '-') && isASCIIDigitByte(s[j+1]) && isASCIIDigitByte(s[j+2]) {
			end = j + 3
			if end+3 <= n && s[end] == ':' && isASCIIDigitByte(s[end+1]) && isASCIIDigitByte(s[end+2]) {
				end += 3
			} else if end+2 <= n && isASCIIDigitByte(s[end]) && isASCIIDigitByte(s[end+1]) {
				end += 2
			}
		}
		if end <= i || end-i > maxCrossZoneEmbeddedSpan || (end < n && isASCIIAlnumByte(s[end])) {
			return
		}
		if dt, fk := parseTimestamp(s[i:end], time.UTC); isISODateTimeFormat(fk) && hasExplicitDateTimeZone(fk) {
			emitTime(dt)
			emitTime(dt.UTC())
		}
	}
	scanStr := func(s string) {
		s = trimASCIIWhitespace(s)
		if len(s) < 8 {
			return
		}
		emitStandalone(s)
		n := len(s)
		for i := 0; i+8 <= n; i++ {
			if i > 0 && isASCIIAlnumByte(s[i-1]) {
				continue
			}
			if i+11 <= n {
				c := s[i]
				if c == 'y' {
					if ef, end, ok := parsePartitionedDateFormPrefix(s, i); ok && (end == n || !isASCIIAlnumByte(s[end])) {
						emitTime(ef.t)
					}
				} else if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
					if ef, end, ok := parseNamedMonthDayYearPrefix(s, i); ok && (end == n || !isASCIIAlnumByte(s[end])) {
						emitTime(ef.t)
					}
				}
			}
			if !isASCIIDigitByte(s[i]) {
				continue
			}
			// 10-char YYYY-MM-DD / YYYY/MM/DD / YYYY.MM.DD (including prefix of
			// RFC3339, SQL datetime, naive ISO-T, date-hour, date-hour-minute).
			if i+10 <= n && (s[i+4] == '-' || s[i+4] == '/' || s[i+4] == '.') && s[i+7] == s[i+4] {
				rightOK := i+10 == n || !isASCIIAlnumByte(s[i+10]) ||
					((s[i+10] == 'T' || s[i+10] == 't') && i+12 <= n && isASCIIDigitByte(s[i+11]))
				if rightOK {
					if y, mo, d, ok := parseDelimitedYMD(s[i : i+10]); ok {
						if p := packInboundCalendarDay(y, mo, d); p != 0 {
							emit(p)
						}
					}
					if s[i+4] == '-' {
						emitEmbeddedOffsetDateTime(s, i)
					}
				}
			}
			// 10-char DD/MM/YYYY, MM/DD/YYYY, DD.MM.YYYY, DD-MM-YYYY.
			if i+10 <= n && (s[i+2] == '/' || s[i+2] == '.' || s[i+2] == '-') && s[i+5] == s[i+2] {
				if i+10 == n || !isASCIIAlnumByte(s[i+10]) {
					sub := s[i : i+10]
					if dk := plainDateKind(sub); dk != plainDateNone {
						if dt, err := time.Parse(dk.layout(), sub); err == nil {
							emitTime(dt)
						}
					}
					if isAdditionalNumericDate(sub) {
						for _, layout := range additionalNumericDateLayouts {
							if dt, err := time.Parse(layout, sub); err == nil && dt.Format(layout) == sub {
								emitTime(dt)
							}
						}
					}
				}
			}
			// 11-char 02-Jan-2006 / 2006-Jan-02.
			if i+11 <= n && (i+11 == n || !isASCIIAlnumByte(s[i+11])) {
				sub := s[i : i+11]
				if dk := plainDateKind(sub); dk == plainDateNamedDMY || dk == plainDateNamedYMD {
					if dt, err := time.Parse(dk.layout(), sub); err == nil {
						emitTime(dt)
					}
				}
			}
			// 8-digit compact YYYYMMDD, AmzDate, compact date-hour/min/sec, or
			// standalone 10-digit/13-digit Unix epochs.
			if isAllOutsideClockDigits(s[i : i+8]) {
				if i+8 == n || !isASCIIAlnumByte(s[i+8]) {
					sub := s[i : i+8]
					if plainDateKind(sub) == plainDateCompact {
						if dt, err := time.Parse("20060102", sub); err == nil {
							emitTime(dt)
						}
					}
				} else if i+16 <= n && s[i+8] == 'T' && s[i+15] == 'Z' && (i+16 == n || !isASCIIAlnumByte(s[i+16])) {
					if dt, fk := parseTimestamp(s[i:i+16], time.UTC); fk == tsFormatAmzDate {
						emitTime(dt)
					}
				} else if i+14 <= n && isAllOutsideClockDigits(s[i+8:i+14]) && (i+14 == n || !isASCIIAlnumByte(s[i+14])) {
					if dt, fk := parseTimestamp(s[i:i+14], time.UTC); fk == tsFormatCompactDateTime {
						emitTime(dt)
					}
				} else if i+13 <= n && isAllOutsideClockDigits(s[i+8:i+13]) && (i+13 == n || !isASCIIAlnumByte(s[i+13])) {
					if allowUnixEpoch && (i == 0 || s[i-1] != '.') {
						if ms, err := strconv.ParseInt(s[i:i+13], 10, 64); err == nil && ms >= 946684800000 && ms <= 4102444800000 {
							emitTime(time.UnixMilli(ms).UTC())
						}
					}
				} else if i+12 <= n && isAllOutsideClockDigits(s[i+8:i+12]) && (i+12 == n || !isASCIIAlnumByte(s[i+12])) {
					if dt, _, ok := parseCrossZoneDateHourMinute(s[i : i+12]); ok {
						emitTime(dt)
					}
				} else if i+10 <= n && isAllOutsideClockDigits(s[i+8:i+10]) && (i+10 == n || !isASCIIAlnumByte(s[i+10])) {
					if dt, _, ok := parseCrossZoneDateHour(s[i : i+10]); ok {
						emitTime(dt)
					} else if allowUnixEpoch && (i == 0 || s[i-1] != '.') {
						if sec, err := strconv.ParseInt(s[i:i+10], 10, 64); err == nil && sec >= 946684800 && sec <= 4102444800 {
							emitTime(time.Unix(sec, 0).UTC())
						}
					}
				}
			}
		}
	}
	scanStr(v)
	if strings.IndexByte(v, '+') >= 0 {
		if uPlus := normalizeQueryPlusNamedDate(normalizeQueryPlusDateTime(v)); uPlus != v {
			scanStr(uPlus)
		}
	}
	if strings.IndexByte(v, '%') >= 0 {
		uPath := unescapeOutsideClockPercent(v)
		if uPath != v {
			scanStr(uPath)
		}
		if uQuery, err := url.QueryUnescape(v); err == nil && uQuery != v && uQuery != uPath {
			scanStr(uQuery)
		} else if uPath == v {
			if uPartial := decodePartialDateTimePercent(v); uPartial != v {
				scanStr(uPartial)
			}
		}
	}
}

func (s *KnownSet) appendInboundAnyValueLocked(h, canonical uint64, hasCanon bool) {
	if len(s.inboundAnyValues) >= maxInboundAnyValuesCap {
		s.inboundAnyTruncated = true
		return
	}
	if s.inboundAnyValues == nil {
		s.inboundAnyValues = make([]uint64, 0, 8)
	}
	s.inboundAnyValues = append(s.inboundAnyValues, h)
	if hasCanon {
		if len(s.inboundAnyValues) < maxInboundAnyValuesCap {
			s.inboundAnyValues = append(s.inboundAnyValues, canonical)
		} else {
			s.inboundAnyTruncated = true
		}
	}
}

func decodePartialDateTimePercent(s string) string {
	var b strings.Builder
	last := 0
	for i := 0; i+2 < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		var rep byte
		switch {
		case s[i+1] == '2' && (s[i+2] == 'B' || s[i+2] == 'b'):
			rep = '+'
		case s[i+1] == '3' && (s[i+2] == 'A' || s[i+2] == 'a'):
			rep = ':'
		case s[i+1] == '2' && (s[i+2] == 'F' || s[i+2] == 'f'):
			rep = '/'
		case s[i+1] == '2' && s[i+2] == '0':
			rep = ' '
		case s[i+1] == '2' && (s[i+2] == 'C' || s[i+2] == 'c'):
			rep = ','
		case s[i+1] == '3' && (s[i+2] == 'D' || s[i+2] == 'd'):
			rep = '='
		case s[i+1] == '2' && s[i+2] == '6':
			rep = '&'
		default:
			continue
		}
		if b.Len() == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:i])
		b.WriteByte(rep)
		last = i + 3
		i += 2
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func compareInboundPairEdge(a, b inboundPairEdge) int {
	if c := bytes.Compare(a.from[:], b.from[:]); c != 0 {
		return c
	}
	return bytes.Compare(a.to[:], b.to[:])
}

func dedupSortedInboundPairEdges(edges []inboundPairEdge) []inboundPairEdge {
	if len(edges) <= 1 {
		return edges
	}
	out := edges[:1]
	for i := 1; i < len(edges); i++ {
		if edges[i] != out[len(out)-1] {
			out = append(out, edges[i])
		}
	}
	return out
}

func appendUniqueSHA256(dst [][32]byte, v [32]byte) [][32]byte {
	for _, existing := range dst {
		if existing == v {
			return dst
		}
	}
	return append(dst, v)
}

func lookupSortedInboundEdges(sorted []inboundPairEdge, key [32]byte, out [][32]byte) [][32]byte {
	idx, _ := slices.BinarySearchFunc(sorted, key, func(e inboundPairEdge, k [32]byte) int {
		return bytes.Compare(e.from[:], k[:])
	})
	for i := idx; i < len(sorted) && sorted[i].from == key; i++ {
		out = appendUniqueSHA256(out, sorted[i].to)
	}
	return out
}

func (s *KnownSet) recordInboundLiveLocked(ent inboundLiveEntry) {
	if s.inboundLiveOverflow {
		return
	}
	if s.inboundLiveSeen != nil {
		if _, dup := s.inboundLiveSeen[ent.lower]; dup {
			return
		}
	}
	addBytes := len(ent.raw) + len(ent.lower) + len(ent.uuidAlt)
	if len(s.inboundLive) >= maxInboundLiveValues || s.inboundLiveBytes+addBytes > maxInboundLiveBytes {
		s.inboundLiveOverflow = true
		return
	}
	if s.inboundLiveSeen == nil {
		s.inboundLiveSeen = make(map[string]struct{}, 8)
	}
	s.inboundLiveSeen[ent.lower] = struct{}{}
	s.inboundLive = append(s.inboundLive, ent)
	s.inboundLiveBytes += addBytes
}

// AddInboundPair records a directed (recorded, sent) pair from the open test's
// templatized inbound request using SHA-256 digests plus a bounded (<=256
// entries, <=32 KiB) set of non-weak live halves for whole-shape shortcut
// substring checks. Equal, empty, or oversized (> MaxJWTLen) values are ignored.
func (s *KnownSet) AddInboundPair(rec, sent string) {
	if s == nil || s.frozen.Load() || len(rec) > MaxJWTLen || len(sent) > MaxJWTLen {
		return
	}
	primary, canon, hasCanon, ok := hashInboundPair(rec, sent)
	if !ok {
		return
	}
	rH, rCanon, rHasCanon, okR := hashInboundToken(rec)
	lH, lCanon, lHasCanon, okL := hashInboundToken(sent)
	liveEnt, hasLiveEnt := makeInboundLiveEntry(sent)
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.inboundPairs == nil {
			s.inboundPairs = make(map[[32]byte]struct{}, 4)
		}
		s.inboundPairs[primary] = struct{}{}
		if hasCanon {
			s.inboundPairs[canon] = struct{}{}
		}
		if okR && okL {
			if s.inboundByRec == nil {
				s.inboundByRec = make(map[[32]byte][][32]byte, 4)
				s.inboundByLive = make(map[[32]byte][][32]byte, 4)
			}
			s.inboundByRec[rH] = appendUniqueSHA256(s.inboundByRec[rH], lH)
			s.inboundByLive[lH] = appendUniqueSHA256(s.inboundByLive[lH], rH)
			if rHasCanon && lHasCanon {
				s.inboundByRec[rCanon] = appendUniqueSHA256(s.inboundByRec[rCanon], lCanon)
				s.inboundByLive[lCanon] = appendUniqueSHA256(s.inboundByLive[lCanon], rCanon)
			}
		}
		if hasLiveEnt {
			s.recordInboundLiveLocked(liveEnt)
		}
	}
	s.mu.Unlock()
}

func normalizeInboundFieldName(fieldName string) string {
	leaf := leafFieldName(fieldName)
	if leaf == "" {
		return ""
	}
	if idx := strings.LastIndexByte(leaf, ':'); idx >= 0 && idx+1 < len(leaf) {
		leaf = leaf[idx+1:]
	}
	leaf = strings.TrimSpace(leaf)
	if len(leaf) >= 2 && ((leaf[0] == '"' && leaf[len(leaf)-1] == '"') ||
		(leaf[0] == '\'' && leaf[len(leaf)-1] == '\'') ||
		(leaf[0] == '`' && leaf[len(leaf)-1] == '`')) {
		leaf = strings.TrimSpace(leaf[1 : len(leaf)-1])
	}
	if len(leaf) > 128 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(leaf))
	for i := 0; i < len(leaf); i++ {
		c := leaf[i]
		if c == '_' || c == '-' {
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hashInboundFieldPair(normField, rec, sent string) (primary [32]byte, canon [32]byte, hasCanon bool, ok bool) {
	if normField == "" || len(rec) > MaxJWTLen || len(sent) > MaxJWTLen {
		return primary, canon, false, false
	}
	r := trimASCIIWhitespace(rec)
	l := trimASCIIWhitespace(sent)
	if r == "" || l == "" || asciiEqualFold(r, l) {
		return primary, canon, false, false
	}
	hashTriple := func(f, a, b string) [32]byte {
		h := sha256.New()
		var lenBuf [16]byte
		binary.BigEndian.PutUint64(lenBuf[:8], uint64(len(f)))
		binary.BigEndian.PutUint64(lenBuf[8:16], uint64(len(a)))
		_, _ = h.Write(lenBuf[:])
		writeASCIIFolded(h, f)
		writeASCIIFolded(h, a)
		writeASCIIFolded(h, b)
		var out [32]byte
		h.Sum(out[:0])
		return out
	}
	primary = hashTriple(normField, r, l)
	if cr, ok1 := canonicalUUID32Lower(r); ok1 {
		if cl, ok2 := canonicalUUID32Lower(l); ok2 && cr != cl {
			canon = hashTriple(normField, string(cr[:]), string(cl[:]))
			if canon != primary {
				hasCanon = true
			}
		}
	}
	return primary, canon, hasCanon, true
}

// AddInboundFieldPair records a directed (recorded, sent) inbound pair
// together with a hash-only binding to the field name it came from (zero
// plaintext kept).
func (s *KnownSet) AddInboundFieldPair(fieldName, rec, sent string) {
	if s == nil || s.frozen.Load() || len(rec) > MaxJWTLen || len(sent) > MaxJWTLen {
		return
	}
	s.AddInboundPair(rec, sent)
	normField := normalizeInboundFieldName(fieldName)
	if normField == "" {
		return
	}
	primary, canon, hasCanon, ok := hashInboundFieldPair(normField, rec, sent)
	if !ok {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.inboundFieldPairs == nil {
			s.inboundFieldPairs = make(map[[32]byte]struct{}, 4)
		}
		s.inboundFieldPairs[primary] = struct{}{}
		if hasCanon {
			s.inboundFieldPairs[canon] = struct{}{}
		}
	}
	s.mu.Unlock()
}

// HasInboundFieldPair reports whether the directed pair (rec, sent) was
// learned from a field with the same normalized leaf name as fieldName.
func (s *KnownSet) HasInboundFieldPair(fieldName, rec, sent string) bool {
	if s == nil || len(rec) > MaxJWTLen || len(sent) > MaxJWTLen {
		return false
	}
	normField := normalizeInboundFieldName(fieldName)
	if normField == "" {
		return false
	}
	if s.frozen.Load() {
		if len(s.frozenInboundFieldPairs) == 0 {
			return false
		}
		primary, canon, hasCanon, ok := hashInboundFieldPair(normField, rec, sent)
		if !ok {
			return false
		}
		if containsSortedSHA256(s.frozenInboundFieldPairs, primary) {
			return true
		}
		return hasCanon && containsSortedSHA256(s.frozenInboundFieldPairs, canon)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if len(s.frozenInboundFieldPairs) == 0 {
			return false
		}
		primary, canon, hasCanon, ok := hashInboundFieldPair(normField, rec, sent)
		if !ok {
			return false
		}
		if containsSortedSHA256(s.frozenInboundFieldPairs, primary) {
			return true
		}
		return hasCanon && containsSortedSHA256(s.frozenInboundFieldPairs, canon)
	}
	if len(s.inboundFieldPairs) == 0 {
		return false
	}
	primary, canon, hasCanon, ok := hashInboundFieldPair(normField, rec, sent)
	if !ok {
		return false
	}
	if _, exists := s.inboundFieldPairs[primary]; exists {
		return true
	}
	if hasCanon {
		_, exists := s.inboundFieldPairs[canon]
		return exists
	}
	return false
}

func hashInboundFieldValue(normField, val string) (primary [32]byte, canon [32]byte, hasCanon bool, ok bool) {
	if normField == "" || len(val) > MaxJWTLen {
		return primary, canon, false, false
	}
	v := trimASCIIWhitespace(val)
	if v == "" {
		return primary, canon, false, false
	}
	primary = sha256PairDigest(normField, v)
	if cv, ok1 := canonicalUUID32Lower(v); ok1 {
		canon = sha256PairDigest(normField, string(cv[:]))
		if canon != primary {
			hasCanon = true
		}
	}
	return primary, canon, hasCanon, true
}

// AddInboundFieldValue records a hash-only binding of (normalized field name,
// value) from the open test's own inbound request (zero plaintext kept).
// Short values (< 6 chars) are never added to the global FromOutside token
// set so unrelated fields are not poisoned by common request scalars like "1",
// "10", "true", or "US". It also indexes >=3-letter words and phrases into the
// isolated phrase-word index so generated-phrase checks cover direct
// AddInboundFieldValue callers without hashing per-field SHA-256 pairs at
// ForTest / MatchLive time.
func (s *KnownSet) AddInboundFieldValue(fieldName, val string) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(val)
	if trimmed == "" {
		return
	}
	if len(trimmed) > MaxJWTLen {
		s.markInboundAnyTruncated()
		s.addPhraseTextOrScalar(trimmed, true, false, false)
		return
	}
	s.addInboundFieldValueOnly(fieldName, trimmed)
	s.addInboundDaysFromValueOpts(trimmed, !isNoEpochInboundFieldName(fieldName))
	s.addPhraseTextOrScalar(trimmed, true, false, false)
}

func (s *KnownSet) addInboundFieldValueOnly(fieldName, val string) {
	if s == nil || s.frozen.Load() {
		return
	}
	if len(val) > MaxJWTLen {
		s.markInboundAnyTruncated()
		return
	}
	trimmed := trimASCIIWhitespace(val)
	if trimmed == "" {
		return
	}
	normField := normalizeInboundFieldName(fieldName)
	if normField == "" {
		return
	}
	primary, canon, hasCanon, ok := hashInboundFieldValue(normField, trimmed)
	if !ok {
		return
	}
	anyH, anyCanon, anyHasCanon, anyOK := hashKnownValue(trimmed)
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.inboundFields == nil {
			s.inboundFields = make(map[[32]byte]struct{}, 4)
		}
		s.inboundFields[primary] = struct{}{}
		if hasCanon {
			s.inboundFields[canon] = struct{}{}
		}
		if anyOK {
			s.appendInboundAnyValueLocked(anyH, anyCanon, anyHasCanon)
		}
	}
	s.mu.Unlock()
}

func (s *KnownSet) addInboundAnyValue(val string) {
	if s == nil || s.frozen.Load() {
		return
	}
	if len(val) > MaxJWTLen {
		s.markInboundAnyTruncated()
		return
	}
	h, canonical, hasCanon, ok := hashKnownValue(val)
	if !ok {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		s.appendInboundAnyValueLocked(h, canonical, hasCanon)
	}
	s.mu.Unlock()
}

// HasAnyInboundFieldValue reports whether val arrived as a whole value
// anywhere in the open test's own inbound request (under any field name, query
// parameter, header, form field, URL path segment, JSON value, or gRPC
// protoscope field), using hashes only (no plaintext retained).
//
// Fail-closed: if any inbound value was dropped at an indexing limit (4,096
// values, 512 KiB text/JSON, JSON depth > 8, value > MaxJWTLen, or the hash
// slice cap), HasAnyInboundFieldValue returns true for every non-empty value
// so callers refuse to learn rather than silently treating an unindexed value
// as absent. Callers should also check FromOutside for long tokens inside free
// text (such as Bearer tokens).
//
// Intended exclusively for learning (--mock-noise-detection) vetoes so short
// (< 6 char) request values moved to a different column or protobuf field
// number are never learned as noise. Ordinary strict matching must NOT call
// this method; it uses FromOutside and HasInboundFieldValue instead.
func (s *KnownSet) HasAnyInboundFieldValue(val string) bool {
	if s == nil || trimASCIIWhitespace(val) == "" {
		return false
	}
	if s.frozen.Load() {
		if s.frozenInboundAnyTruncated {
			return true
		}
		if len(s.frozenInboundAnyValues) == 0 || len(val) > MaxJWTLen {
			return false
		}
		h, canonical, hasCanon, ok := hashKnownValue(val)
		if !ok {
			return false
		}
		if _, found := slices.BinarySearch(s.frozenInboundAnyValues, h); found {
			return true
		}
		if hasCanon {
			_, found := slices.BinarySearch(s.frozenInboundAnyValues, canonical)
			return found
		}
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if s.frozenInboundAnyTruncated {
			return true
		}
		if len(s.frozenInboundAnyValues) == 0 || len(val) > MaxJWTLen {
			return false
		}
		h, canonical, hasCanon, ok := hashKnownValue(val)
		if !ok {
			return false
		}
		if _, found := slices.BinarySearch(s.frozenInboundAnyValues, h); found {
			return true
		}
		if hasCanon {
			_, found := slices.BinarySearch(s.frozenInboundAnyValues, canonical)
			return found
		}
		return false
	}
	if s.inboundAnyTruncated {
		return true
	}
	if len(s.inboundAnyValues) == 0 || len(val) > MaxJWTLen {
		return false
	}
	h, canonical, hasCanon, ok := hashKnownValue(val)
	if !ok {
		return false
	}
	for _, existing := range s.inboundAnyValues {
		if existing == h || (hasCanon && existing == canonical) {
			return true
		}
	}
	return false
}

// InboundAnyTruncated reports whether any inbound value was dropped at an
// indexing limit so HasAnyInboundFieldValue fails closed.
func (s *KnownSet) InboundAnyTruncated() bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		return s.frozenInboundAnyTruncated
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return s.frozenInboundAnyTruncated
	}
	return s.inboundAnyTruncated
}

// HasInboundFieldValues reports whether s holds at least one inbound
// (field name, value) binding.
func (s *KnownSet) HasInboundFieldValues() bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		return len(s.frozenInboundFields) > 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.frozenInboundFields) > 0
	}
	return len(s.inboundFields) > 0
}

// HasInboundFieldValue reports whether val appeared under a field with the
// same normalized leaf name as fieldName in the open test's inbound request.
func (s *KnownSet) HasInboundFieldValue(fieldName, val string) bool {
	if s == nil || len(val) > MaxJWTLen {
		return false
	}
	normField := normalizeInboundFieldName(fieldName)
	if normField == "" {
		return false
	}
	if s.frozen.Load() {
		if len(s.frozenInboundFields) == 0 {
			return false
		}
		primary, canon, hasCanon, ok := hashInboundFieldValue(normField, val)
		if !ok {
			return false
		}
		if containsSortedSHA256(s.frozenInboundFields, primary) {
			return true
		}
		return hasCanon && containsSortedSHA256(s.frozenInboundFields, canon)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if len(s.frozenInboundFields) == 0 {
			return false
		}
		primary, canon, hasCanon, ok := hashInboundFieldValue(normField, val)
		if !ok {
			return false
		}
		if containsSortedSHA256(s.frozenInboundFields, primary) {
			return true
		}
		return hasCanon && containsSortedSHA256(s.frozenInboundFields, canon)
	}
	if len(s.inboundFields) == 0 {
		return false
	}
	primary, canon, hasCanon, ok := hashInboundFieldValue(normField, val)
	if !ok {
		return false
	}
	if _, exists := s.inboundFields[primary]; exists {
		return true
	}
	if hasCanon {
		_, exists := s.inboundFields[canon]
		return exists
	}
	return false
}

// LookupInboundLiveHashes returns the SHA-256 digests of all sent/live tokens
// paired with rec, hashing rec once (O(log P) on a frozen set).
func (s *KnownSet) LookupInboundLiveHashes(rec string) [][32]byte {
	if s == nil || len(rec) > MaxJWTLen {
		return nil
	}
	if s.frozen.Load() {
		if len(s.frozenInboundByRec) == 0 {
			return nil
		}
		h, canon, hasCanon, ok := hashInboundToken(rec)
		if !ok {
			return nil
		}
		out := lookupSortedInboundEdges(s.frozenInboundByRec, h, nil)
		if hasCanon {
			out = lookupSortedInboundEdges(s.frozenInboundByRec, canon, out)
		}
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if len(s.frozenInboundByRec) == 0 {
			return nil
		}
		h, canon, hasCanon, ok := hashInboundToken(rec)
		if !ok {
			return nil
		}
		out := lookupSortedInboundEdges(s.frozenInboundByRec, h, nil)
		if hasCanon {
			out = lookupSortedInboundEdges(s.frozenInboundByRec, canon, out)
		}
		return out
	}
	if len(s.inboundByRec) == 0 {
		return nil
	}
	h, canon, hasCanon, ok := hashInboundToken(rec)
	if !ok {
		return nil
	}
	var out [][32]byte
	for _, v := range s.inboundByRec[h] {
		out = appendUniqueSHA256(out, v)
	}
	if hasCanon {
		for _, v := range s.inboundByRec[canon] {
			out = appendUniqueSHA256(out, v)
		}
	}
	return out
}

// LookupInboundRecHashes returns the SHA-256 digests of all recorded tokens
// paired with live, hashing live once (O(log P) on a frozen set).
func (s *KnownSet) LookupInboundRecHashes(live string) [][32]byte {
	if s == nil || len(live) > MaxJWTLen {
		return nil
	}
	if s.frozen.Load() {
		if len(s.frozenInboundByLive) == 0 {
			return nil
		}
		h, canon, hasCanon, ok := hashInboundToken(live)
		if !ok {
			return nil
		}
		out := lookupSortedInboundEdges(s.frozenInboundByLive, h, nil)
		if hasCanon {
			out = lookupSortedInboundEdges(s.frozenInboundByLive, canon, out)
		}
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if len(s.frozenInboundByLive) == 0 {
			return nil
		}
		h, canon, hasCanon, ok := hashInboundToken(live)
		if !ok {
			return nil
		}
		out := lookupSortedInboundEdges(s.frozenInboundByLive, h, nil)
		if hasCanon {
			out = lookupSortedInboundEdges(s.frozenInboundByLive, canon, out)
		}
		return out
	}
	if len(s.inboundByLive) == 0 {
		return nil
	}
	h, canon, hasCanon, ok := hashInboundToken(live)
	if !ok {
		return nil
	}
	var out [][32]byte
	for _, v := range s.inboundByLive[h] {
		out = appendUniqueSHA256(out, v)
	}
	if hasCanon {
		for _, v := range s.inboundByLive[canon] {
			out = appendUniqueSHA256(out, v)
		}
	}
	return out
}

// InboundLiveCount reports the number of distinct non-weak inbound pair live
// halves stored in s and whether the bounded cap (256 entries / 32 KiB) was
// exceeded.
func (s *KnownSet) InboundLiveCount() (int, bool) {
	if s == nil {
		return 0, false
	}
	if s.frozen.Load() {
		return len(s.frozenInboundLive), s.frozenInboundLiveOverflow
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.frozenInboundLive), s.frozenInboundLiveOverflow
	}
	return len(s.inboundLive), s.inboundLiveOverflow
}

func inboundLiveSliceContains(entries []inboundLiveEntry, cand string) bool {
	if cand == "" || len(entries) == 0 {
		return false
	}
	low := strings.ToLower(cand)
	for _, ent := range entries {
		if strings.Contains(cand, ent.raw) || strings.Contains(low, ent.lower) ||
			(ent.uuidAlt != "" && strings.Contains(low, ent.uuidAlt)) {
			return true
		}
	}
	return false
}

func (s *KnownSet) hasInboundLiveExactFrozen(cand string) bool {
	if len(s.frozenInboundByLive) == 0 || cand == "" || len(cand) > MaxJWTLen {
		return false
	}
	primary, canon, hasCanon, ok := hashInboundToken(cand)
	if !ok {
		return false
	}
	if len(lookupSortedInboundEdges(s.frozenInboundByLive, primary, nil)) > 0 {
		return true
	}
	return hasCanon && len(lookupSortedInboundEdges(s.frozenInboundByLive, canon, nil)) > 0
}

func (s *KnownSet) hasInboundLiveExactMutableLocked(cand string) bool {
	if len(s.inboundByLive) == 0 || cand == "" || len(cand) > MaxJWTLen {
		return false
	}
	primary, canon, hasCanon, ok := hashInboundToken(cand)
	if !ok {
		return false
	}
	if len(s.inboundByLive[primary]) > 0 {
		return true
	}
	return hasCanon && len(s.inboundByLive[canon]) > 0
}

// LiveContainsInboundLive reports whether liveVal (raw, lower-cased, or URL
// query/path-decoded) matches any inbound pair live half exactly or contains
// any non-weak inbound pair live half as a plain substring (no delimiter
// splitting). Returns true conservatively when the inbound live-half cap
// (>256 entries or >32 KiB) was exceeded.
func (s *KnownSet) LiveContainsInboundLive(liveVal string) bool {
	if s == nil || liveVal == "" {
		return false
	}
	checkFrozen := func() bool {
		if s.frozenInboundLiveOverflow {
			return true
		}
		if len(s.frozenInboundByLive) == 0 && len(s.frozenInboundLive) == 0 {
			return false
		}
		if len(liveVal) > MaxJWTLen {
			return true
		}
		if s.hasInboundLiveExactFrozen(liveVal) || inboundLiveSliceContains(s.frozenInboundLive, liveVal) {
			return true
		}
		if strings.ContainsAny(liveVal, "%+") {
			if q, err := url.QueryUnescape(liveVal); err == nil && q != liveVal {
				if s.hasInboundLiveExactFrozen(q) || inboundLiveSliceContains(s.frozenInboundLive, q) {
					return true
				}
			}
			if p, err := url.PathUnescape(liveVal); err == nil && p != liveVal {
				if s.hasInboundLiveExactFrozen(p) || inboundLiveSliceContains(s.frozenInboundLive, p) {
					return true
				}
			}
		}
		return false
	}
	if s.frozen.Load() {
		return checkFrozen()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return checkFrozen()
	}
	if s.inboundLiveOverflow {
		return true
	}
	if len(s.inboundByLive) == 0 && len(s.inboundLive) == 0 {
		return false
	}
	if len(liveVal) > MaxJWTLen {
		return true
	}
	if s.hasInboundLiveExactMutableLocked(liveVal) || inboundLiveSliceContains(s.inboundLive, liveVal) {
		return true
	}
	if strings.ContainsAny(liveVal, "%+") {
		if q, err := url.QueryUnescape(liveVal); err == nil && q != liveVal {
			if s.hasInboundLiveExactMutableLocked(q) || inboundLiveSliceContains(s.inboundLive, q) {
				return true
			}
		}
		if p, err := url.PathUnescape(liveVal); err == nil && p != liveVal {
			if s.hasInboundLiveExactMutableLocked(p) || inboundLiveSliceContains(s.inboundLive, p) {
				return true
			}
		}
	}
	return false
}

// HasInboundPairs reports whether s holds at least one directed inbound pair.
func (s *KnownSet) HasInboundPairs() bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		return len(s.frozenInboundPairs) > 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.frozenInboundPairs) > 0
	}
	return len(s.inboundPairs) > 0
}

// HasInboundPair reports whether the directed pair (rec, sent) was recorded
// from the open test's templatized inbound request.
func (s *KnownSet) HasInboundPair(rec, sent string) bool {
	if s == nil || len(rec) > MaxJWTLen || len(sent) > MaxJWTLen {
		return false
	}
	if s.frozen.Load() {
		if len(s.frozenInboundPairs) == 0 {
			return false
		}
		primary, canon, hasCanon, ok := hashInboundPair(rec, sent)
		if !ok {
			return false
		}
		if containsSortedSHA256(s.frozenInboundPairs, primary) {
			return true
		}
		return hasCanon && containsSortedSHA256(s.frozenInboundPairs, canon)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if len(s.frozenInboundPairs) == 0 {
			return false
		}
		primary, canon, hasCanon, ok := hashInboundPair(rec, sent)
		if !ok {
			return false
		}
		if containsSortedSHA256(s.frozenInboundPairs, primary) {
			return true
		}
		return hasCanon && containsSortedSHA256(s.frozenInboundPairs, canon)
	}
	if len(s.inboundPairs) == 0 {
		return false
	}
	primary, canon, hasCanon, ok := hashInboundPair(rec, sent)
	if !ok {
		return false
	}
	if _, exists := s.inboundPairs[primary]; exists {
		return true
	}
	if hasCanon {
		_, exists := s.inboundPairs[canon]
		return exists
	}
	return false
}

func containsSortedSHA256(sorted [][32]byte, target [32]byte) bool {
	_, found := slices.BinarySearchFunc(sorted, target, func(a, b [32]byte) int {
		return bytes.Compare(a[:], b[:])
	})
	return found
}

func writeASCIIFolded(w io.Writer, s string) {
	var chunk [256]byte
	for off := 0; off < len(s); {
		n := len(s) - off
		if n > len(chunk) {
			n = len(chunk)
		}
		for i := 0; i < n; i++ {
			c := s[off+i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			chunk[i] = c
		}
		_, _ = w.Write(chunk[:n])
		off += n
	}
}

// sha256PairDigest computes an unambiguous SHA-256 digest of (a, b) with an
// 8-byte big-endian length prefix for a and ASCII case folding consistent with
// KnownSet.FromOutside.
func sha256PairDigest(a, b string) [32]byte {
	n := 8 + len(a) + len(b)
	if n <= 512 {
		var buf [512]byte
		binary.BigEndian.PutUint64(buf[:8], uint64(len(a)))
		for i := 0; i < len(a); i++ {
			c := a[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[8+i] = c
		}
		off := 8 + len(a)
		for i := 0; i < len(b); i++ {
			c := b[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[off+i] = c
		}
		return sha256.Sum256(buf[:n])
	}
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(a)))
	_, _ = h.Write(lenBuf[:])
	writeASCIIFolded(h, a)
	writeASCIIFolded(h, b)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func canonicalUUID32Lower(s string) ([32]byte, bool) {
	var out [32]byte
	switch len(s) {
	case 36:
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return out, false
		}
		j := 0
		for i := 0; i < 36; i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			c := s[i]
			if c >= 'A' && c <= 'F' {
				c += 'a' - 'A'
			}
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return out, false
			}
			out[j] = c
			j++
		}
		return out, true
	case 32:
		for i := 0; i < 32; i++ {
			c := s[i]
			if c >= 'A' && c <= 'F' {
				c += 'a' - 'A'
			}
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return out, false
			}
			out[i] = c
		}
		return out, true
	default:
		return out, false
	}
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func sha256SingleDigest(a string) [32]byte {
	if len(a) <= 512 {
		var buf [512]byte
		for i := 0; i < len(a); i++ {
			c := a[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[i] = c
		}
		return sha256.Sum256(buf[:len(a)])
	}
	h := sha256.New()
	writeASCIIFolded(h, a)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func hashInboundToken(v string) (primary [32]byte, canon [32]byte, hasCanon bool, ok bool) {
	if len(v) > MaxJWTLen {
		return primary, canon, false, false
	}
	s := trimASCIIWhitespace(v)
	if s == "" {
		return primary, canon, false, false
	}
	primary = sha256SingleDigest(s)
	if c, isUUID := canonicalUUID32Lower(s); isUUID {
		canon = sha256.Sum256(c[:])
		if canon != primary {
			hasCanon = true
		}
	}
	return primary, canon, hasCanon, true
}

func hashInboundPair(rec, sent string) (primary [32]byte, canon [32]byte, hasCanon bool, ok bool) {
	if len(rec) > MaxJWTLen || len(sent) > MaxJWTLen {
		return primary, canon, false, false
	}
	r := trimASCIIWhitespace(rec)
	l := trimASCIIWhitespace(sent)
	if r == "" || l == "" || asciiEqualFold(r, l) {
		return primary, canon, false, false
	}
	primary = sha256PairDigest(r, l)
	if cr, ok1 := canonicalUUID32Lower(r); ok1 {
		if cl, ok2 := canonicalUUID32Lower(l); ok2 && cr != cl {
			var buf [8 + 32 + 32]byte
			binary.BigEndian.PutUint64(buf[:8], 32)
			copy(buf[8:40], cr[:])
			copy(buf[40:72], cl[:])
			canon = sha256.Sum256(buf[:])
			if canon != primary {
				hasCanon = true
			}
		}
	}
	return primary, canon, hasCanon, true
}

func (s *KnownSet) addAnswerDate(v string) {
	if s == nil || s.frozen.Load() {
		return
	}
	h, _, _, ok := hashKnownValue(v)
	if !ok {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.answerDates == nil {
			s.answerDates = make(map[uint64]struct{})
		}
		s.answerDates[h] = struct{}{}
	}
	s.mu.Unlock()
}

func (s *KnownSet) addRequestDate(v string) {
	if s == nil || s.frozen.Load() {
		return
	}
	h, _, _, ok := hashKnownValue(v)
	if !ok {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if s.reqDates == nil {
			s.reqDates = make(map[uint64]struct{})
		}
		s.reqDates[h] = struct{}{}
	}
	s.mu.Unlock()
}

func (s *KnownSet) addRawMarkerBit(key string, bit uint8) {
	if s == nil || s.frozen.Load() || key == "" {
		return
	}
	h := hashStringASCIIFold(key)
	s.mu.Lock()
	if !s.frozen.Load() {
		s.entries.addFlag(h, bit)
	}
	s.mu.Unlock()
}

func (s *KnownSet) addAnswerDateLocked(v string) {
	h, _, _, ok := hashKnownValue(v)
	if !ok {
		return
	}
	if s.answerDates == nil {
		s.answerDates = make(map[uint64]struct{})
	}
	s.answerDates[h] = struct{}{}
}

func (s *KnownSet) addRequestDateLocked(v string) {
	h, _, _, ok := hashKnownValue(v)
	if !ok {
		return
	}
	if s.reqDates == nil {
		s.reqDates = make(map[uint64]struct{})
	}
	s.reqDates[h] = struct{}{}
}

func (s *KnownSet) addRawMarkerBitLocked(key string, bit uint8) {
	if key == "" {
		return
	}
	h := hashStringASCIIFold(key)
	s.entries.addFlag(h, bit)
}

func (s *KnownSet) addRecordedBitLocked(v string, bit uint8) {
	trimmed := trimASCIIWhitespace(v)
	if isDateOrTimestampOnlyScalar(trimmed) {
		if bit&originBitOutside != 0 {
			s.addAnswerDateLocked(trimmed)
		} else if bit&originBitRecorded != 0 {
			s.addRequestDateLocked(trimmed)
		}
		return
	}
	if isEphemeralContainerAddressToken(trimmed) {
		if pk, bk, ok := ephemeralPodDeploymentKeys(trimmed); ok {
			s.addRawMarkerBitLocked(pk, bit)
			if bk != "" {
				s.addRawMarkerBitLocked(bk, bit)
			}
		}
		return
	}
	h, canonical, hasCanon, ok := hashKnownValue(trimmed)
	if !ok {
		return
	}
	ct, isCompactCal := parseCompactCalToken(trimmed)
	if isCompactCal && !s.recordedAt.IsZero() && isCompactCalNearClock(trimmed, s.recordedAt) {
		if bit&originBitOutside != 0 {
			if s.answerDates == nil {
				s.answerDates = make(map[uint64]struct{})
			}
			s.answerDates[h] = struct{}{}
		} else if bit&originBitRecorded != 0 {
			if s.reqDates == nil {
				s.reqDates = make(map[uint64]struct{})
			}
			s.reqDates[h] = struct{}{}
		}
		return
	}
	s.entries.addFlag(h, bit)
	if hasCanon {
		s.entries.addFlag(canonical, bit)
	}
	if isCompactCal && s.recordedAt.IsZero() {
		if s.compactCal == nil {
			s.compactCal = make(map[uint64]compactCalToken)
		}
		s.compactCal[h] = ct
	}
}

func (s *KnownSet) addRecordedBit(v string, bit uint8) {
	if s == nil || s.frozen.Load() {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		s.addRecordedBitLocked(v, bit)
	}
	s.mu.Unlock()
}

// AddAnswer marks v as originating from a recorded dependency answer (response
// body, header, DB row, broker message, etc.). Sets both FromOutside and
// InRecordedSet even on a single occurrence. Calendar dates, year-month
// strings, month names, bare years, timestamps, and near-clock compact
// dates/months/weeks are never indexed. Callers passing full bodies larger
// than MaxJWTLen must also call AddAnswerTokensFromText.
func (s *KnownSet) AddAnswer(v string) {
	s.addRecordedBit(v, originBitOutside|originBitRecorded)
	if len(v) <= MaxJWTLen {
		s.addPhraseTextOrScalar(v, false, true, false)
	} else if len(v) > maxPhraseTextScanBytes {
		s.markPhraseCutReason(false, true, false, phraseCutReasonTextSize)
	}
}

// AddRequest marks v as appearing in a recorded outgoing request. Sets
// InRecordedSet ONLY (never FromOutside), so app-minted values sent in two or
// more outgoing calls are not misclassified as coming from outside. Calendar
// dates, year-month strings, month names, bare years, timestamps, and
// near-clock compact dates/months/weeks are never indexed. Callers passing
// full bodies larger than MaxJWTLen must also call AddRequestTokensFromText.
func (s *KnownSet) AddRequest(v string) {
	s.addRecordedBit(v, originBitRecorded)
	if len(v) <= MaxJWTLen {
		s.addPhraseTextOrScalar(v, false, false, true)
	} else if len(v) > maxPhraseTextScanBytes {
		s.markPhraseCutReason(false, false, true, phraseCutReasonTextSize)
	}
}

// AddOutgoingRequest is an alias of AddRequest marking v as appearing in a
// recorded outgoing request (InRecordedSet only, never FromOutside).
func (s *KnownSet) AddOutgoingRequest(v string) {
	s.AddRequest(v)
}

// AddAnswerScalar marks a standalone scalar value (e.g. a response header or
// decoded SQL/Mongo cell) in FromOutside and InRecordedSet, skipping short
// scalars (< 6 bytes), over-long values, and recording timestamps/dates so
// response Date headers and SQL date columns never poison timestamp matching.
// Skipped dates are recorded in answerDates for SameClockDistance, and skipped
// pod hostnames record their Deployment prefix marker. Phrase indexing is
// bounded to <= MaxGeneratedPhraseLen here so large DB cells paired with
// AddAnswerTokensFromText are not scanned twice.
func (s *KnownSet) AddAnswerScalar(v string) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if len(trimmed) > 0 {
		if len(trimmed) <= MaxGeneratedPhraseLen {
			s.addPhraseTextOrScalar(trimmed, false, true, false)
		} else if len(trimmed) > maxPhraseTextScanBytes {
			s.markPhraseCutReason(false, true, false, phraseCutReasonTextSize)
		}
	}
	if len(trimmed) < 6 || len(trimmed) > MaxJWTLen {
		return
	}
	s.addRecordedBit(trimmed, originBitOutside|originBitRecorded)
}

// AddRequestScalar marks a standalone outgoing request scalar in InRecordedSet
// only, skipping short scalars (< 6 bytes), over-long values, and timestamps.
// Phrase indexing is bounded to <= MaxGeneratedPhraseLen here so large DB
// cells paired with AddRequestTokensFromText are not scanned twice.
func (s *KnownSet) AddRequestScalar(v string) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if len(trimmed) > 0 {
		if len(trimmed) <= MaxGeneratedPhraseLen {
			s.addPhraseTextOrScalar(trimmed, false, false, true)
		} else if len(trimmed) > maxPhraseTextScanBytes {
			s.markPhraseCutReason(false, false, true, phraseCutReasonTextSize)
		}
	}
	if len(trimmed) < 6 || len(trimmed) > MaxJWTLen {
		return
	}
	s.addRecordedBit(trimmed, originBitRecorded)
}

func isPlainPhraseScalar(trimmed string) bool {
	if trimmed == "" || len(trimmed) > MaxGeneratedPhraseLen {
		return false
	}
	if trimmed[0] == '{' || trimmed[0] == '[' || strings.IndexByte(trimmed, '=') >= 0 || looksLikeURLOrForm(trimmed) || looksLikeSQLWithQuotedLiterals(trimmed) {
		return false
	}
	_, isEncoded := decodeJWTOrBase64JSONPayload(trimmed)
	return !isEncoded
}

func (s *KnownSet) addScalarAndTokens(v string, isAnswer bool) {
	if s == nil || s.frozen.Load() || v == "" {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	plainPhrase := isPlainPhraseScalar(trimmed)
	bit := originBitRecorded
	if isAnswer {
		bit = originBitOutside | originBitRecorded
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		if len(trimmed) >= 6 && len(trimmed) <= MaxJWTLen {
			s.addRecordedBitLocked(trimmed, bit)
		}
		if isAnswer {
			extractKnownTokensWithSkippedDates(v, true, func(tok string) {
				s.addRecordedBitLocked(tok, bit)
			}, func(dateTok string) {
				s.addAnswerDateLocked(dateTok)
			})
		} else {
			extractKnownTokensWithSkippedDates(v, true, func(tok string) {
				s.addRecordedBitLocked(tok, bit)
			}, func(dateTok string) {
				s.addRequestDateLocked(dateTok)
			})
		}
		if plainPhrase {
			batch := phraseHashBatch{bit: bit, locked: true}
			s.indexPhraseScalarIntoBatch(trimmed, false, isAnswer, !isAnswer, &batch)
			batch.flushLocked(s)
		}
	}
	s.mu.Unlock()
	if !plainPhrase && trimmed != "" {
		s.addPhraseTextOrScalar(v, false, isAnswer, !isAnswer)
	}
}

// AddAnswerScalarAndTokens combines AddAnswerScalar and AddAnswerTokensFromText
// for decoded DB cells and headers while running phrase indexing only once.
func (s *KnownSet) AddAnswerScalarAndTokens(v string) {
	s.addScalarAndTokens(v, true)
}

// AddRequestScalarAndTokens combines AddRequestScalar and
// AddRequestTokensFromText for decoded DB cells and headers while running
// phrase indexing only once.
func (s *KnownSet) AddRequestScalarAndTokens(v string) {
	s.addScalarAndTokens(v, false)
}

// MergeOutsideFrom merges all FromOutside hashes and directed inbound pairs
// from other into mutable s without retaining raw strings.
func (s *KnownSet) MergeOutsideFrom(other *KnownSet) {
	if s == nil || s.frozen.Load() || other == nil {
		return
	}
	var src []uint64
	var srcPhraseWords []uint64
	var srcPhraseResp []uint64
	var srcPhraseCut bool
	var srcPhraseCutReason string
	var srcPairs [][32]byte
	var srcFieldPairs [][32]byte
	var srcFields [][32]byte
	var srcAnyValues []uint64
	var srcAnyTruncated bool
	var srcByRec []inboundPairEdge
	var srcByLive []inboundPairEdge
	var srcInboundLive []inboundLiveEntry
	var srcInboundLiveOverflow bool
	var srcDays []uint32
	if other.frozen.Load() {
		src = other.outsideHashes
		srcPhraseWords = other.outsidePhraseWordHashes
		srcPhraseResp = other.phraseRespKeys
		srcPhraseCut = other.frozenPhraseCut
		srcPhraseCutReason = other.frozenPhraseCutReason
		srcPairs = other.frozenInboundPairs
		srcFieldPairs = other.frozenInboundFieldPairs
		srcFields = other.frozenInboundFields
		srcAnyValues = other.frozenInboundAnyValues
		srcAnyTruncated = other.frozenInboundAnyTruncated
		srcByRec = other.frozenInboundByRec
		srcByLive = other.frozenInboundByLive
		srcInboundLive = other.frozenInboundLive
		srcInboundLiveOverflow = other.frozenInboundLiveOverflow
		srcDays = other.frozenInboundDays
	} else {
		other.mu.RLock()
		if other.frozen.Load() {
			src = other.outsideHashes
			srcPhraseWords = other.outsidePhraseWordHashes
			srcPhraseResp = other.phraseRespKeys
			srcPhraseCut = other.frozenPhraseCut
			srcPhraseCutReason = other.frozenPhraseCutReason
			srcPairs = other.frozenInboundPairs
			srcFieldPairs = other.frozenInboundFieldPairs
			srcFields = other.frozenInboundFields
			srcAnyValues = other.frozenInboundAnyValues
			srcAnyTruncated = other.frozenInboundAnyTruncated
			srcByRec = other.frozenInboundByRec
			srcByLive = other.frozenInboundByLive
			srcInboundLive = other.frozenInboundLive
			srcInboundLiveOverflow = other.frozenInboundLiveOverflow
			srcDays = other.frozenInboundDays
		} else {
			srcPhraseCut = other.phraseIndexCut
			srcPhraseCutReason = other.phraseCutReason
			other.entries.forEachResolved(func(h uint64, e originResolvedEntry) {
				if e.isOutside() {
					src = append(src, h)
				}
			})
			if len(other.phraseWordFlags) > 0 {
				srcPhraseWords = make([]uint64, 0, len(other.phraseWordFlags))
				for h, f := range other.phraseWordFlags {
					if f&originBitOutside != 0 {
						srcPhraseWords = append(srcPhraseWords, h)
					}
				}
			}
			if len(other.phraseWordFirstResp) > 0 {
				srcPhraseResp = make([]uint64, 0, len(other.phraseWordFirstResp))
				for h := range other.phraseWordFirstResp {
					srcPhraseResp = append(srcPhraseResp, h)
				}
			}
			if len(other.inboundPairs) > 0 {
				srcPairs = make([][32]byte, 0, len(other.inboundPairs))
				for d := range other.inboundPairs {
					srcPairs = append(srcPairs, d)
				}
			}
			if len(other.inboundFieldPairs) > 0 {
				srcFieldPairs = make([][32]byte, 0, len(other.inboundFieldPairs))
				for d := range other.inboundFieldPairs {
					srcFieldPairs = append(srcFieldPairs, d)
				}
			}
			if len(other.inboundFields) > 0 {
				srcFields = make([][32]byte, 0, len(other.inboundFields))
				for d := range other.inboundFields {
					srcFields = append(srcFields, d)
				}
			}
			if len(other.inboundAnyValues) > 0 {
				srcAnyValues = append([]uint64(nil), other.inboundAnyValues...)
			}
			srcAnyTruncated = other.inboundAnyTruncated
			if len(other.inboundByRec) > 0 {
				for k, vals := range other.inboundByRec {
					for _, v := range vals {
						srcByRec = append(srcByRec, inboundPairEdge{from: k, to: v})
					}
				}
			}
			if len(other.inboundByLive) > 0 {
				for k, vals := range other.inboundByLive {
					for _, v := range vals {
						srcByLive = append(srcByLive, inboundPairEdge{from: k, to: v})
					}
				}
			}
			if len(other.inboundLive) > 0 {
				srcInboundLive = append([]inboundLiveEntry(nil), other.inboundLive...)
			}
			srcInboundLiveOverflow = other.inboundLiveOverflow
			if len(other.inboundDays) > 0 {
				srcDays = make([]uint32, 0, len(other.inboundDays))
				for d := range other.inboundDays {
					srcDays = append(srcDays, d)
				}
			}
		}
		other.mu.RUnlock()
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		s.entries.addFlagsBatch(src, originBitOutside|originBitInbound)
		if len(srcPairs) > 0 {
			if s.inboundPairs == nil {
				s.inboundPairs = make(map[[32]byte]struct{}, len(srcPairs))
			}
			for _, d := range srcPairs {
				s.inboundPairs[d] = struct{}{}
			}
		}
		if len(srcFieldPairs) > 0 {
			if s.inboundFieldPairs == nil {
				s.inboundFieldPairs = make(map[[32]byte]struct{}, len(srcFieldPairs))
			}
			for _, d := range srcFieldPairs {
				s.inboundFieldPairs[d] = struct{}{}
			}
		}
		if len(srcFields) > 0 {
			if s.inboundFields == nil {
				s.inboundFields = make(map[[32]byte]struct{}, len(srcFields))
			}
			for _, d := range srcFields {
				s.inboundFields[d] = struct{}{}
			}
		}
		if srcAnyTruncated {
			s.inboundAnyTruncated = true
		}
		if len(srcAnyValues) > 0 {
			if len(s.inboundAnyValues) >= maxInboundAnyValuesCap {
				s.inboundAnyTruncated = true
			} else {
				rem := maxInboundAnyValuesCap - len(s.inboundAnyValues)
				if len(srcAnyValues) > rem {
					srcAnyValues = srcAnyValues[:rem]
					s.inboundAnyTruncated = true
				}
				s.inboundAnyValues = append(s.inboundAnyValues, srcAnyValues...)
			}
		}
		if len(srcByRec) > 0 {
			if s.inboundByRec == nil {
				s.inboundByRec = make(map[[32]byte][][32]byte, len(srcByRec))
			}
			for _, e := range srcByRec {
				s.inboundByRec[e.from] = appendUniqueSHA256(s.inboundByRec[e.from], e.to)
			}
		}
		if len(srcByLive) > 0 {
			if s.inboundByLive == nil {
				s.inboundByLive = make(map[[32]byte][][32]byte, len(srcByLive))
			}
			for _, e := range srcByLive {
				s.inboundByLive[e.from] = appendUniqueSHA256(s.inboundByLive[e.from], e.to)
			}
		}
		if srcInboundLiveOverflow {
			s.inboundLiveOverflow = true
		}
		for _, ent := range srcInboundLive {
			s.recordInboundLiveLocked(ent)
		}
		if len(srcPhraseWords) > 0 || len(srcPhraseResp) > 0 {
			if s.phraseWordFlags == nil {
				s.phraseWordFlags = make(map[uint64]uint8, len(srcPhraseWords)+len(srcPhraseResp))
			}
			for _, h := range srcPhraseWords {
				s.phraseWordFlags[h] |= originBitOutside | originBitInbound
			}
			for _, h := range srcPhraseResp {
				s.phraseWordFlags[h] |= originBitOutside | originBitInbound
			}
		}
		if srcPhraseCut {
			s.phraseIndexCut = true
			if s.phraseCutReason == "" && srcPhraseCutReason != "" {
				s.phraseCutReason = srcPhraseCutReason
			}
		}
		if len(srcDays) > 0 {
			if s.inboundDays == nil {
				s.inboundDays = make(map[uint32]struct{}, len(srcDays))
			}
			for _, d := range srcDays {
				s.inboundDays[d] = struct{}{}
			}
		}
	}
	s.mu.Unlock()
}

// AddTokenAnswer records that token appeared in a credential/token field of a
// recorded answer from endpointKey (e.g. "POST:auth.example.com:/oauth/token").
// Also marks token in both FromOutside and InRecordedSet.
func (s *KnownSet) AddTokenAnswer(endpointKey, token string) {
	if s == nil || s.frozen.Load() {
		return
	}
	h, canonical, hasCanon, ok := hashKnownValue(token)
	if !ok {
		return
	}
	eh, _, _, okE := hashKnownValue(endpointKey)
	s.mu.Lock()
	if s.frozen.Load() {
		s.mu.Unlock()
		return
	}
	s.entries.addFlag(h, originBitOutside|originBitRecorded)
	if hasCanon {
		s.entries.addFlag(canonical, originBitOutside|originBitRecorded)
	}
	if okE {
		// Reserve 0 exclusively as the "multiple/ambiguous endpoints" sentinel.
		if eh == 0 {
			eh = 1
		}
		if s.tokenEndpoints == nil {
			s.tokenEndpoints = make(map[uint64]uint64)
		}
		s.tokenEndpoints[h] = eh
		if hasCanon {
			s.tokenEndpoints[canonical] = eh
		}
	}
	s.mu.Unlock()
	s.addPhraseTextOrScalar(token, false, true, false)
}

// AddRecorded records that value v appeared in recorded mock mockName.
// Retained for compatibility with the frozen KnownSet API: marks v in
// InRecordedSet, and if two distinct mockNames record v on a mutable set,
// also marks it for ContainsSharedOrInbound. Staging origin indexing uses
// AddAnswer / AddRequest directly so outgoing-only reuse never sets FromOutside.
func (s *KnownSet) AddRecorded(mockName, v string) {
	if s == nil || s.frozen.Load() {
		return
	}
	trimmed := trimASCIIWhitespace(v)
	if isDateOrTimestampOnlyScalar(trimmed) {
		return
	}
	if isEphemeralContainerAddressToken(trimmed) {
		if pk, bk, ok := ephemeralPodDeploymentKeys(trimmed); ok {
			var mh uint64
			if mockName != "" {
				mh = hashStringASCIIFold(mockName)
			}
			s.mu.Lock()
			if !s.frozen.Load() {
				recordMarker := func(key string) {
					th := hashStringASCIIFold(key)
					s.entries.recordLegacyMock(th, mockName, mh)
				}
				recordMarker(pk)
				if bk != "" {
					recordMarker(bk)
				}
			}
			s.mu.Unlock()
		}
		return
	}
	h, canonical, hasCanon, ok := hashKnownValue(trimmed)
	if !ok {
		return
	}
	ct, isCompactCal := parseCompactCalToken(trimmed)
	var mh uint64
	if mockName != "" {
		mh = hashStringASCIIFold(mockName)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frozen.Load() {
		return
	}
	if isCompactCal && !s.recordedAt.IsZero() && isCompactCalNearClock(trimmed, s.recordedAt) {
		return
	}
	s.entries.recordLegacyMock(h, mockName, mh)
	if hasCanon {
		s.entries.recordLegacyMock(canonical, mockName, mh)
	}
	if isCompactCal && s.recordedAt.IsZero() {
		if s.compactCal == nil {
			s.compactCal = make(map[uint64]compactCalToken)
		}
		s.compactCal[h] = ct
	}
}

// AddTokensFromText extracts structured/opaque tokens from text and adds them
// as known outside/inbound values.
func (s *KnownSet) AddTokensFromText(text string) {
	s.AddInboundTokensFromText(text)
}

// AddInboundTokensFromText extracts tokens and (fieldName, value) bindings
// from inbound request text (URL, headers, body, gRPC protoscope) and marks
// them as FromOutside.
func (s *KnownSet) AddInboundTokensFromText(text string) {
	s.addInboundTokensFromTextOpts(text, false, false)
}

func (s *KnownSet) addInboundTokensFromTextOpts(text string, forceNoDays, forceNoEpoch bool) {
	if s == nil || s.frozen.Load() || text == "" {
		return
	}
	hasNoDayHdr := forceNoDays || containsNoDayInboundHeaderLine(text)
	if !forceNoDays {
		s.addInboundDaysFromTextOpts(text, forceNoEpoch)
	}
	extractKnownTokensWithDecodedPayloads(text, false, func(tok string) {
		s.addInboundOutsideOnlyNoDays(tok)
	}, func(decoded []byte, isJWT bool) {
		if forceNoDays || (strings.IndexByte(text, '\n') < 0 && isNoDayInboundHeaderLine(text)) {
			return
		}
		if isJWT {
			if filtered, isObj := stripJWTVolatileClaimsJSON(decoded); isObj && filtered != "" {
				s.addInboundDaysFromValueOpts(filtered, false)
			}
			return
		}
		if forceNoEpoch || hasNoDayHdr {
			if filtered, isObj := stripJWTVolatileClaimsJSON(decoded); isObj {
				if filtered != "" {
					s.addInboundDaysFromValueOpts(filtered, false)
				}
				return
			}
			s.addInboundDaysFromValueOpts(string(decoded), false)
			return
		}
		s.addInboundDaysFromValueOpts(string(decoded), true)
	})
	extractInboundFieldValuesFromText(text, func(fieldName, val string) {
		s.addInboundFieldValueOnly(fieldName, val)
		if !forceNoDays && !hasNoDayHdr {
			s.addInboundDaysFromValueOpts(val, !forceNoEpoch && !isNoEpochInboundFieldName(fieldName))
		}
	}, func(val string) {
		s.addInboundAnyValue(val)
	}, func() {
		s.markInboundAnyTruncated()
	})
	s.addPhraseLeavesFromText(text, true, false, false)
}

const (
	maxInboundFieldJSONBytes    = 512 * 1024
	maxInboundFieldTextBytes    = 512 * 1024
	maxInboundFieldJSONDepth    = 8
	maxInboundFieldValuesBudget = 4096
	maxInboundAnyValuesCap      = maxInboundFieldValuesBudget * 2
)

func extractInboundFieldValuesFromText(text string, emit func(fieldName, val string), emitAny func(val string), onCut func()) {
	if text == "" || (emit == nil && emitAny == nil) {
		return
	}
	cut := func() {
		if onCut != nil {
			onCut()
		}
	}
	emitted := 0
	emitBounded := func(k, v string) bool {
		k = trimASCIIWhitespace(k)
		v = trimASCIIWhitespace(v)
		if v == "" {
			return true
		}
		if len(v) > MaxJWTLen {
			cut()
			return true
		}
		if emitted >= maxInboundFieldValuesBudget {
			cut()
			return false
		}
		if k != "" && len(k) <= 128 && emit != nil {
			emitted++
			emit(k, v)
			return true
		}
		if emitAny != nil {
			emitted++
			emitAny(v)
			return true
		}
		return true
	}

	// 1. JSON objects / arrays in deterministic document order (up to depth 8,
	// first maxInboundFieldValuesBudget values).
	trimmed := trimASCIIWhitespace(text)
	isJSONLike := len(trimmed) >= 2 &&
		((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') ||
			(trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']'))
	if isJSONLike {
		if len(trimmed) > maxInboundFieldJSONBytes {
			cut()
		} else {
			dec := json.NewDecoder(strings.NewReader(trimmed))
			dec.UseNumber()
			if walkInboundFieldJSONDecoder(dec, "", 0, emitBounded, cut) {
				return
			}
		}
	}

	if len(text) > maxInboundFieldTextBytes {
		cut()
		text = text[:maxInboundFieldTextBytes]
	}

	// 2. URL path segments (whole path segments only, e.g. /cities/Leh or
	// https://host/users/42/orders?from=Goa).
	if emitAny != nil && len(trimmed) > 0 &&
		(trimmed[0] == '/' || strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://")) {
		extractInboundURLPathValues(trimmed, func(seg string) bool {
			return emitBounded("", seg)
		})
	}

	// 3. URL query strings / form-encoded / key=value text.
	if strings.IndexByte(text, '=') >= 0 {
		extractInboundKVFieldValues(text, emitBounded)
	}

	// 4. gRPC protoscope decoded messages (e.g. `1: {"Leh"}`, `2: 42`,
	// `3: 8307i32`, `4: { 1: 42 2: {"Goa"} }`).
	if emitAny != nil && strings.IndexByte(text, ':') >= 0 {
		extractInboundProtoscopeValues(text, func(val string) bool {
			return emitBounded("", val)
		})
	}
}

func skipInboundJSONValue(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return true
	}
	if d == '{' || d == '[' {
		depth := 1
		for depth > 0 {
			t, terr := dec.Token()
			if terr != nil {
				return false
			}
			if dd, isD := t.(json.Delim); isD {
				switch dd {
				case '{', '[':
					depth++
				case '}', ']':
					depth--
				}
			}
		}
	}
	return true
}

func walkInboundFieldJSONDecoder(dec *json.Decoder, fieldName string, depth int, emit func(k, val string) bool, onCut func()) bool {
	if depth > maxInboundFieldJSONDepth {
		if onCut != nil {
			onCut()
		}
		return skipInboundJSONValue(dec)
	}
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for dec.More() {
				ktok, kerr := dec.Token()
				if kerr != nil {
					return false
				}
				key, _ := ktok.(string)
				if !walkInboundFieldJSONDecoder(dec, key, depth+1, emit, onCut) {
					return false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false
			}
		case '[':
			for dec.More() {
				if !walkInboundFieldJSONDecoder(dec, fieldName, depth+1, emit, onCut) {
					return false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false
			}
		}
	case string:
		if t != "" {
			if !emit(fieldName, t) {
				return false
			}
			if fieldName != "" && strings.IndexByte(t, '?') >= 0 && strings.IndexByte(t, '=') >= 0 {
				extractInboundKVFieldValues(t, emit)
			}
		}
	case json.Number:
		if s := t.String(); s != "" {
			if !emit(fieldName, s) {
				return false
			}
		}
	case bool:
		if t {
			if !emit(fieldName, "true") {
				return false
			}
		} else {
			if !emit(fieldName, "false") {
				return false
			}
		}
	}
	return true
}

func isInboundKVSepByte(c byte) bool {
	if c <= 0x20 || c >= 0x7f {
		return true
	}
	switch c {
	case '&', '?', ';', ',', '(', ')', '{', '}', '<', '>', '#', '"', '\'':
		return true
	}
	return false
}

func isValidInboundKVKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	hasAlpha := false
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasAlpha = true
		case (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == ':' || c == '[' || c == ']':
		default:
			return false
		}
	}
	return hasAlpha
}

func extractInboundKVFieldValues(text string, emit func(k, v string) bool) {
	n := len(text)
	i := 0
	for i < n {
		for i < n && (isInboundKVSepByte(text[i]) || text[i] == '=') {
			i++
		}
		keyStart := i
		for i < n && !isInboundKVSepByte(text[i]) && text[i] != '=' {
			i++
		}
		if i >= n || text[i] != '=' {
			continue
		}
		rawKey := text[keyStart:i]
		i++ // consume '='
		if i >= n || text[i] == '=' {
			continue
		}
		var rawVal string
		quoted := false
		if text[i] == '"' || text[i] == '\'' {
			quote := text[i]
			valStart := i + 1
			j := valStart
			for j < n && text[j] != '\n' && text[j] != '\r' {
				if text[j] == '\\' && quote == '"' && j+1 < n {
					j += 2
					continue
				}
				if text[j] == quote {
					break
				}
				j++
			}
			if j < n && text[j] == quote {
				rawVal = text[valStart:j]
				i = j + 1
				quoted = true
			}
		}
		if !quoted {
			valStart := i
			for i < n && !isInboundKVSepByte(text[i]) {
				i++
			}
			rawVal = text[valStart:i]
		}
		if rawKey == "" || rawVal == "" {
			continue
		}
		key := rawKey
		if strings.IndexByte(key, '%') >= 0 {
			if unesc, err := url.QueryUnescape(key); err == nil && unesc != "" {
				key = unesc
			}
		}
		if !isValidInboundKVKey(key) {
			if isAllASCIIDigits(key) {
				if !emit("", rawVal) {
					return
				}
				if !quoted && (strings.IndexByte(rawVal, '%') >= 0 || strings.IndexByte(rawVal, '+') >= 0) {
					if unesc, err := url.QueryUnescape(rawVal); err == nil && unesc != "" && unesc != rawVal {
						if !emit("", unesc) {
							return
						}
					}
				}
			}
			continue
		}
		if !emit(key, rawVal) {
			return
		}
		if !quoted && (strings.IndexByte(rawVal, '%') >= 0 || strings.IndexByte(rawVal, '+') >= 0) {
			if unesc, err := url.QueryUnescape(rawVal); err == nil && unesc != "" && unesc != rawVal {
				if !emit(key, unesc) {
					return
				}
			}
		}
	}
}

func isAllASCIIDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// extractInboundURLPathValues extracts whole '/'-delimited path segments from
// a URL or path (e.g. "/cities/Leh" or "https://api.example.com/users/42?a=1")
// without ever splitting words into substrings.
func extractInboundURLPathValues(trimmed string, emit func(seg string) bool) {
	pathPart := trimmed
	if idx := strings.Index(pathPart, "://"); idx >= 0 {
		rest := pathPart[idx+3:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return
		}
		pathPart = rest[slash:]
	}
	if len(pathPart) == 0 || pathPart[0] != '/' {
		return
	}
	if end := strings.IndexAny(pathPart, "?# \t\r\n"); end >= 0 {
		pathPart = pathPart[:end]
	}
	for i := 0; i < len(pathPart); {
		for i < len(pathPart) && pathPart[i] == '/' {
			i++
		}
		start := i
		for i < len(pathPart) && pathPart[i] != '/' {
			i++
		}
		if i <= start {
			continue
		}
		seg := pathPart[start:i]
		if !emit(seg) {
			return
		}
		if strings.IndexByte(seg, '%') >= 0 {
			if unesc, err := url.PathUnescape(seg); err == nil && unesc != "" && unesc != seg {
				if !emit(unesc) {
					return
				}
			}
		}
	}
}

// extractInboundProtoscopeValues extracts whole scalar values from gRPC
// protoscope text (e.g. `1: {"Leh"}`, `2: 42`, `3: 8307i32`, nested
// `4: { 1: 42 2: {"Goa"} }`) without splitting words into substrings.
func extractInboundProtoscopeValues(text string, emit func(val string) bool) {
	n := len(text)
	i := 0
	for i < n {
		// Skip whitespace, delimiters, and closing braces between fields.
		for i < n && (isASCIIWhitespace(text[i]) || text[i] == '}' || text[i] == ';' || text[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		// Skip protoscope hex literals (`0102...`) or comments (# ...).
		if text[i] == '`' {
			i++
			for i < n && text[i] != '`' {
				i++
			}
			if i < n {
				i++
			}
			continue
		}
		if text[i] == '#' {
			for i < n && text[i] != '\n' {
				i++
			}
			continue
		}
		// Match protoscope field number: one or more ASCII digits followed by ':'.
		if text[i] < '0' || text[i] > '9' {
			// Advance to next whitespace or line boundary.
			for i < n && !isASCIIWhitespace(text[i]) && text[i] != '{' && text[i] != '}' {
				i++
			}
			if i < n && (text[i] == '{' || text[i] == '}') {
				i++
			}
			continue
		}
		numStart := i
		for i < n && text[i] >= '0' && text[i] <= '9' {
			i++
		}
		if i == numStart || i >= n || text[i] != ':' {
			continue
		}
		i++ // consume ':'
		// Protoscope always separates `<fieldNum>:` from its value with
		// whitespace; requiring whitespace avoids misparsing clock times
		// (`10:30:00`) or `host:port` tokens.
		if i >= n || !isASCIIWhitespace(text[i]) {
			continue
		}
		for i < n && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		switch {
		case text[i] == '{':
			// Either a length-delimited string `{"Leh"}` or a nested message `{ 1: 42 }`.
			j := i + 1
			for j < n && isASCIIWhitespace(text[j]) {
				j++
			}
			if j < n && text[j] == '"' {
				s, next, ok := readProtoscopeQuotedString(text, j)
				if ok {
					k := next
					for k < n && isASCIIWhitespace(text[k]) {
						k++
					}
					if k < n && text[k] == '}' {
						if s != "" && !emit(s) {
							return
						}
						i = k + 1
						continue
					}
				}
			}
			// Nested message: step inside '{' and continue parsing child fields.
			i++
		case text[i] == '"':
			s, next, ok := readProtoscopeQuotedString(text, i)
			if ok {
				if s != "" && !emit(s) {
					return
				}
				i = next
			} else {
				i++
			}
		case text[i] == '`':
			i++
			for i < n && text[i] != '`' {
				i++
			}
			if i < n {
				i++
			}
		case (text[i] >= '0' && text[i] <= '9') || (text[i] == '-' && i+1 < n && text[i+1] >= '0' && text[i+1] <= '9'):
			valStart := i
			if text[i] == '-' {
				i++
			}
			for i < n && ((text[i] >= '0' && text[i] <= '9') || text[i] == '.') {
				i++
			}
			numVal := text[valStart:i]
			// Consume optional protoscope numeric type suffix (i32, i64, f32, f64, z, s).
			for i < n && ((text[i] >= 'a' && text[i] <= 'z') || (text[i] >= 'A' && text[i] <= 'Z') || (text[i] >= '0' && text[i] <= '9')) {
				i++
			}
			if numVal != "" && numVal != "-" && !emit(numVal) {
				return
			}
		default:
			for i < n && !isASCIIWhitespace(text[i]) && text[i] != '}' {
				i++
			}
		}
	}
}

func readProtoscopeQuotedString(text string, quotePos int) (string, int, bool) {
	n := len(text)
	if quotePos >= n || text[quotePos] != '"' {
		return "", quotePos, false
	}
	i := quotePos + 1
	hasEscape := false
	for i < n {
		c := text[i]
		if c == '\\' {
			hasEscape = true
			i += 2
			continue
		}
		if c == '"' {
			raw := text[quotePos+1 : i]
			if !hasEscape {
				return raw, i + 1, true
			}
			if unq, err := strconv.Unquote(text[quotePos : i+1]); err == nil {
				return unq, i + 1, true
			}
			return raw, i + 1, true
		}
		if c == '\n' || c == '\r' {
			return "", quotePos, false
		}
		i++
	}
	return "", quotePos, false
}

// AddAnswerTokensFromText extracts tokens from recorded answer text (response
// bodies, headers, DB rows, broker messages) with no size cap and marks them
// in both FromOutside and InRecordedSet. Skipped calendar dates and timestamps
// are recorded separately in answerDates for SameClockDistance only.
func (s *KnownSet) AddAnswerTokensFromText(text string) {
	if s == nil || s.frozen.Load() || text == "" {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		extractKnownTokensWithSkippedDates(text, true, func(tok string) {
			s.addRecordedBitLocked(tok, originBitOutside|originBitRecorded)
		}, func(dateTok string) {
			s.addAnswerDateLocked(dateTok)
		})
	}
	s.mu.Unlock()
	s.addPhraseLeavesFromText(text, false, true, false)
}

// AddRequestTokensFromText extracts tokens from recorded outgoing request text
// with no size cap and marks them in InRecordedSet only (never FromOutside).
func (s *KnownSet) AddRequestTokensFromText(text string) {
	if s == nil || s.frozen.Load() || text == "" {
		return
	}
	s.mu.Lock()
	if !s.frozen.Load() {
		extractKnownTokensWithSkippedDates(text, true, func(tok string) {
			s.addRecordedBitLocked(tok, originBitRecorded)
		}, func(dateTok string) {
			s.addRequestDateLocked(dateTok)
		})
	}
	s.mu.Unlock()
	s.addPhraseLeavesFromText(text, false, false, true)
}

// AddOutgoingRequestTokensFromText is an alias of AddRequestTokensFromText.
func (s *KnownSet) AddOutgoingRequestTokensFromText(text string) {
	s.AddRequestTokensFromText(text)
}

// AddRecordedTokensFromText extracts tokens from recorded mock text and adds
// them via AddRecorded(mockName, tok).
func (s *KnownSet) AddRecordedTokensFromText(mockName, text string) {
	if s == nil || s.frozen.Load() || text == "" {
		return
	}
	extractKnownTokens(text, true, func(tok string) {
		s.AddRecorded(mockName, tok)
	})
}

// AnsweredBefore reports whether v (or its canonical dashless UUID form)
// appeared in a non-echoed recorded answer whose request started at or before
// at (covering both Create-List-Use and in-flight stream overlap). Values that
// are already FromOutside are handled first by IsKnownValue; AnsweredBefore
// tracks non-outside values so normal sets retain zero extra memory after Freeze.
func (s *KnownSet) AnsweredBefore(v string, at time.Time) bool {
	if s == nil || at.IsZero() {
		return false
	}
	atNano := at.UnixNano()
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		if idx, found := slices.BinarySearch(s.respStartKeys, h); found && s.respStartNanos[idx] <= atNano {
			return true
		}
		if hasCanon {
			if idx, found := slices.BinarySearch(s.respStartKeys, canonical); found && s.respStartNanos[idx] <= atNano {
				return true
			}
		}
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if idx, found := slices.BinarySearch(s.respStartKeys, h); found && s.respStartNanos[idx] <= atNano {
			return true
		}
		if hasCanon {
			if idx, found := slices.BinarySearch(s.respStartKeys, canonical); found && s.respStartNanos[idx] <= atNano {
				return true
			}
		}
		return false
	}
	if e, exists := s.entries.lookup(h); exists && e.hasResp && e.firstRespStart > 0 && e.firstRespStart <= atNano {
		return true
	}
	if hasCanon {
		if e, exists := s.entries.lookup(canonical); exists && e.hasResp && e.firstRespStart > 0 && e.firstRespStart <= atNano {
			return true
		}
	}
	return false
}

// IsAnswerDate reports whether v is a calendar date, period, or timestamp seen
// in a non-echoed recorded answer. Consulted only by SameClockDistance, never
// by MatchValueVerdict.
func (s *KnownSet) IsAnswerDate(v string) bool {
	if s == nil {
		return false
	}
	h, _, _, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		return containsSortedUint64(s.answerDateHashes, h)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return containsSortedUint64(s.answerDateHashes, h)
	}
	_, exists := s.answerDates[h]
	return exists
}

// FromOutside reports whether v (or its canonical dashless UUID form) appeared
// in any recorded answer or in the open test's inbound request.
func (s *KnownSet) FromOutside(v string) bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		if len(s.outsideHashes) == 0 {
			return false
		}
		h, canonical, hasCanon, ok := hashKnownValue(v)
		if !ok {
			return false
		}
		if containsSortedUint64(s.outsideHashes, h) {
			return true
		}
		return hasCanon && containsSortedUint64(s.outsideHashes, canonical)
	}
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if containsSortedUint64(s.outsideHashes, h) {
			return true
		}
		return hasCanon && containsSortedUint64(s.outsideHashes, canonical)
	}
	if s.isHashOutsideMutableLocked(h) {
		return true
	}
	return hasCanon && s.isHashOutsideMutableLocked(canonical)
}

// FromOutsideAt reports whether v (or its canonical dashless UUID form) came
// from an inbound request, an untimed recorded answer, or a timed recorded
// answer whose request started at or before at. When at is zero, it falls back
// to FromOutside(v).
func (s *KnownSet) FromOutsideAt(v string, at time.Time) bool {
	if s == nil {
		return false
	}
	if at.IsZero() {
		return s.FromOutside(v)
	}
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	atNano := at.UnixNano()
	checkFrozen := func(key uint64) bool {
		if idx, found := slices.BinarySearch(s.outsideHashes, key); found {
			if len(s.outsideRespStartNanos) != len(s.outsideHashes) || s.outsideRespStartNanos[idx] == 0 {
				return true
			}
			if s.outsideRespStartNanos[idx] <= atNano {
				return true
			}
		}
		return false
	}
	if s.frozen.Load() {
		return checkFrozen(h) || (hasCanon && checkFrozen(canonical))
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return checkFrozen(h) || (hasCanon && checkFrozen(canonical))
	}
	checkMutable := func(key uint64) bool {
		e, exists := s.entries.lookup(key)
		if !exists {
			return false
		}
		if e.flags&originBitOutside != 0 {
			return true
		}
		if e.isOutside() && e.hasResp {
			return e.firstRespStart == 0 || e.firstRespStart <= atNano
		}
		return false
	}
	return checkMutable(h) || (hasCanon && checkMutable(canonical))
}

// InRecordedSet reports whether v (or its canonical dashless UUID form)
// appeared in any recorded mock (request or answer, count >= 1).
func (s *KnownSet) InRecordedSet(v string) bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		if len(s.recordHashes) == 0 {
			return false
		}
		h, canonical, hasCanon, ok := hashKnownValue(v)
		if !ok {
			return false
		}
		if containsSortedUint64(s.recordHashes, h) {
			return true
		}
		return hasCanon && containsSortedUint64(s.recordHashes, canonical)
	}
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if containsSortedUint64(s.recordHashes, h) {
			return true
		}
		return hasCanon && containsSortedUint64(s.recordHashes, canonical)
	}
	if s.entries.hasFlag(h, originBitRecorded) {
		return true
	}
	return hasCanon && s.entries.hasFlag(canonical, originBitRecorded)
}

func (s *KnownSet) tokenEndpointOf(v string) (uint64, bool) {
	if s == nil {
		return 0, false
	}
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return 0, false
	}
	if s.frozen.Load() {
		if idx, found := slices.BinarySearch(s.tokenKeys, h); found {
			return s.tokenVals[idx], true
		}
		if hasCanon {
			if idx, found := slices.BinarySearch(s.tokenKeys, canonical); found {
				return s.tokenVals[idx], true
			}
		}
		return 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if idx, found := slices.BinarySearch(s.tokenKeys, h); found {
			return s.tokenVals[idx], true
		}
		if hasCanon {
			if idx, found := slices.BinarySearch(s.tokenKeys, canonical); found {
				return s.tokenVals[idx], true
			}
		}
		return 0, false
	}
	if ep, found := s.tokenEndpoints[h]; found {
		return ep, true
	}
	if hasCanon {
		if ep, found := s.tokenEndpoints[canonical]; found {
			return ep, true
		}
	}
	return 0, false
}

// FromTokenAnswer reports whether v was seen in a credential/token field of a
// recorded answer.
func (s *KnownSet) FromTokenAnswer(v string) bool {
	_, ok := s.tokenEndpointOf(v)
	return ok
}

// HasTokenAnswerOrigins reports whether s recorded at least one token endpoint
// answer origin (so SameTokenAnswerOrigin can ever return true).
func (s *KnownSet) HasTokenAnswerOrigins() bool {
	if s == nil {
		return false
	}
	if s.frozen.Load() {
		return len(s.tokenKeys) > 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.tokenKeys) > 0
	}
	return len(s.tokenEndpoints) > 0
}

// SameTokenAnswerOrigin reports whether recVal came from a recorded token
// answer with a single unambiguous endpoint and liveVal either came from a
// recorded token answer of that exact same endpoint or is a freshly issued
// token not recorded elsewhere. Endpoint hash 0 means "no single origin"
// (seen at two or more endpoints) and always returns false.
func (s *KnownSet) SameTokenAnswerOrigin(recVal, liveVal string) bool {
	if s == nil {
		return false
	}
	recEP, ok := s.tokenEndpointOf(recVal)
	if !ok || recEP == 0 {
		return false
	}
	if liveEP, okLive := s.tokenEndpointOf(liveVal); okLive {
		return liveEP != 0 && liveEP == recEP
	}
	// If liveVal appeared anywhere else in the recorded set (e.g., another
	// tenant's static key or another token endpoint's token), refuse.
	return !s.InRecordedSet(liveVal)
}

// Contains reports whether v is known via FromOutside or legacy multi-mock
// AddRecorded (alias of ContainsSharedOrInbound).
func (s *KnownSet) Contains(v string) bool {
	return s.ContainsSharedOrInbound(v)
}

// ContainsAny reports whether v appears anywhere in the KnownSet (inbound,
// recorded answer, or recorded request).
func (s *KnownSet) ContainsAny(v string) bool {
	if s == nil {
		return false
	}
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		if containsSortedUint64(s.recordHashes, h) || containsSortedUint64(s.outsideHashes, h) {
			return true
		}
		return hasCanon && (containsSortedUint64(s.recordHashes, canonical) || containsSortedUint64(s.outsideHashes, canonical))
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if containsSortedUint64(s.recordHashes, h) || containsSortedUint64(s.outsideHashes, h) {
			return true
		}
		return hasCanon && (containsSortedUint64(s.recordHashes, canonical) || containsSortedUint64(s.outsideHashes, canonical))
	}
	if s.entries.containsAny(h) {
		return true
	}
	return hasCanon && s.entries.containsAny(canonical)
}

// ContainsSharedOrInbound reports whether v came from outside (any recorded
// answer or inbound request) or, for legacy mutable AddRecorded callers, was
// seen across two or more distinct recorded mocks.
func (s *KnownSet) ContainsSharedOrInbound(v string) bool {
	if s == nil {
		return false
	}
	if s.FromOutside(v) {
		return true
	}
	h, canonical, hasCanon, ok := hashKnownValue(v)
	if !ok {
		return false
	}
	if s.frozen.Load() {
		if containsSortedUint64(s.sharedHashes, h) {
			return true
		}
		return hasCanon && containsSortedUint64(s.sharedHashes, canonical)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		if containsSortedUint64(s.sharedHashes, h) {
			return true
		}
		return hasCanon && containsSortedUint64(s.sharedHashes, canonical)
	}
	if s.entries.hasFlag(h, originBitLegacyShared) {
		return true
	}
	return hasCanon && s.entries.hasFlag(canonical, originBitLegacyShared)
}

// Len returns the number of distinct values tracked in KnownSet.
func (s *KnownSet) Len() int {
	if s == nil {
		return 0
	}
	mergeCount := func() int {
		a, b := s.outsideHashes, s.recordHashes
		i, j, n := 0, 0, 0
		for i < len(a) && j < len(b) {
			switch {
			case a[i] < b[j]:
				n++
				i++
			case b[j] < a[i]:
				n++
				j++
			default:
				n++
				i++
				j++
			}
		}
		return n + (len(a) - i) + (len(b) - j)
	}
	if s.frozen.Load() {
		return mergeCount()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return mergeCount()
	}
	return s.entries.distinctLen()
}

// PhraseLen returns the number of mutable phrase-index entries currently held
// in s (used to bound scratch map retention between mocks).
func (s *KnownSet) PhraseLen() int {
	if s == nil {
		return 0
	}
	if s.frozen.Load() {
		return len(s.outsidePhraseWordHashes) + len(s.phraseRespKeys) + len(s.recordedPhraseHashes)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.frozen.Load() {
		return len(s.outsidePhraseWordHashes) + len(s.phraseRespKeys) + len(s.recordedPhraseHashes)
	}
	return len(s.phraseWordFlags) + len(s.phraseWordFirstResp) + len(s.recordedPhrases)
}

func containsSortedUint64(sorted []uint64, target uint64) bool {
	_, found := slices.BinarySearch(sorted, target)
	return found
}

// hashKnownValue trims ASCII whitespace, computes the lowercase FNV-1a 64-bit
// hash with zero allocations, and also returns a canonical dashless 32-hex
// hash when the trimmed value is a 36-char dashed UUID (8-4-4-4-12).
func hashKnownValue(v string) (h uint64, canonical uint64, hasCanon bool, ok bool) {
	start, end := 0, len(v)
	for start < end && isASCIIWhitespace(v[start]) {
		start++
	}
	for end > start && isASCIIWhitespace(v[end-1]) {
		end--
	}
	if start >= end {
		return 0, 0, false, false
	}
	trimmed := v[start:end]
	h = hashStringASCIIFold(trimmed)
	if len(trimmed) == 36 && trimmed[8] == '-' && trimmed[13] == '-' && trimmed[18] == '-' && trimmed[23] == '-' {
		ch, valid := hashDashedUUIDCanonical(trimmed)
		if valid && ch != h {
			return h, ch, true, true
		}
	}
	return h, 0, false, true
}

func hashStringASCIIFold(s string) uint64 {
	h := fnvOffset64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}

func hashDashedUUIDCanonical(s string) (uint64, bool) {
	h := fnvOffset64
	for i := 0; i < len(s); i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		c := s[i]
		if c >= 'A' && c <= 'F' {
			c += 'a' - 'A'
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return 0, false
		}
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h, true
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

var tokenSplitByteTable = func() [256]bool {
	var t [256]bool
	for c := 0; c < 0x20; c++ {
		t[c] = true
	}
	for c := 0x7f; c < 256; c++ {
		t[c] = true
	}
	for _, c := range []byte{' ', '"', '\'', ',', ';', '{', '}', '[', ']', '(', ')', '?', '&', '=', '<', '>'} {
		t[c] = true
	}
	return t
}()

func isTokenSplitByte(c byte) bool {
	return tokenSplitByteTable[c]
}

// isFollowedByTimeOfDayWithSeconds reports whether text[pos:] begins with
// " HH:MM:SS" (e.g. a SQL/Python space-separated datetime
// "2026-12-23 10:00:00").
func isFollowedByTimeOfDayWithSeconds(text string, pos int) bool {
	if pos+9 > len(text) || text[pos] != ' ' {
		return false
	}
	t := text[pos+1 : pos+9]
	return t[0] >= '0' && t[0] <= '9' &&
		t[1] >= '0' && t[1] <= '9' &&
		t[2] == ':' &&
		t[3] >= '0' && t[3] <= '9' &&
		t[4] >= '0' && t[4] <= '9' &&
		t[5] == ':' &&
		t[6] >= '0' && t[6] <= '9' &&
		t[7] >= '0' && t[7] <= '9'
}

// isFollowedByTimeOfDay reports whether text[pos:] begins with " HH:MM" or
// " HH:MM:SS" (e.g. "2026-12-23 10:00:00" or "2026-12-25 09:00"), so we do
// NOT split the date prefix off as a standalone known plain date that would
// poison same-day "today" matching across multiple recorded mocks.
func isFollowedByTimeOfDay(text string, pos int) bool {
	if pos >= len(text) || text[pos] != ' ' {
		return false
	}
	return isFollowedByTimeOfDayWithSeconds(text, pos) || timeOfDaySuffixLen(text[pos+1:]) > 0
}

func trimASCIIWhitespace(v string) string {
	start, end := 0, len(v)
	for start < end && isASCIIWhitespace(v[start]) {
		start++
	}
	for end > start && isASCIIWhitespace(v[end-1]) {
		end--
	}
	return v[start:end]
}

func isASCIIHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isJSONEscapeSplit(text string, pos int) (int, bool) {
	if text[pos] != '\\' {
		return 0, false
	}
	if pos+1 < len(text) {
		switch text[pos+1] {
		case '"', '\\', '/', 'n', 'r', 't', 'b', 'f':
			return 2, true
		case 'u':
			if pos+5 < len(text) &&
				isASCIIHexByte(text[pos+2]) && isASCIIHexByte(text[pos+3]) &&
				isASCIIHexByte(text[pos+4]) && isASCIIHexByte(text[pos+5]) {
				return 6, true
			}
		}
	}
	return 1, true
}

const (
	// maxDecodePayloadBytes bounds 1-level JWT payload and base64 JSON decoding
	// inside extractKnownTokensDepth so huge binary blobs are never expanded.
	maxDecodePayloadBytes = 64 * 1024
	maxDecodeInputBytes   = (maxDecodePayloadBytes/3 + 2) * 4
)

// extractKnownTokens splits text on structural delimiters (with NO 64 KiB cap)
// and emits full tokens plus embedded segments split by '/', ':', '_', '-', '.',
// embedded 8-4-4-4-12 UUIDs at any byte offset, and 1-level decoded JWT /
// base64 JSON payloads so UUIDs, ObjectIDs, ULIDs, KSUIDs, hex IDs,
// percent-encoded tokens, JWT claims, Pub/Sub push payloads, and nested
// JSON-in-JSON payloads are captured in one streaming pass.
func extractKnownTokens(text string, skipTimestamps bool, emit func(tok string)) {
	extractKnownTokensDepth(text, skipTimestamps, 0, emit, nil, nil)
}

func extractKnownTokensWithDecodedPayloads(text string, skipTimestamps bool, emit func(tok string), onDecoded func(dec []byte, isJWT bool)) {
	extractKnownTokensDepth(text, skipTimestamps, 0, emit, nil, onDecoded)
}

func extractKnownTokensForMultiWordText(text string, emit func(tok string)) {
	i := 0
	n := len(text)
	for i < n {
		c := text[i]
		if c == ' ' {
			i++
			continue
		}
		if c == '\\' {
			if step, esc := isJSONEscapeSplit(text, i); esc {
				i += step
				continue
			}
			i++
			continue
		}
		if tokenSplitByteTable[c] {
			i++
			continue
		}
		start := i
		allASCIIAlpha := true
		for i < n {
			b := text[i]
			if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') {
				i++
				continue
			}
			if tokenSplitByteTable[b] || b == '\\' {
				break
			}
			if (b == '.' || b == '!' || b == '?') && (i+1 == n || tokenSplitByteTable[text[i+1]]) {
				i++
				break
			}
			allASCIIAlpha = false
			i++
		}
		if subStart, spanLen := findExtraDateFormSpanInToken(text, start, i); spanLen > 0 {
			if subStart > start {
				if pfx := strings.TrimRight(strings.TrimLeft(text[start:subStart], ":"), ":/"); len(pfx) >= 6 && (!isLettersOnlyTextToken(pfx) || mayBeLettersOnlyBase64JSON(pfx)) {
					emitSingleTokenDepth(pfx, false, 0, emit, nil, nil)
				}
			}
			emit(text[subStart : subStart+spanLen])
			i = subStart + spanLen
			continue
		}
		if i-start < 6 {
			continue
		}
		tok := text[start:i]
		if allASCIIAlpha {
			if !mayBeLettersOnlyBase64JSON(tok) {
				continue
			}
		} else {
			if tok[0] == ':' {
				tok = strings.TrimLeft(tok, ":")
			}
			if len(tok) < 6 || (isLettersOnlyTextToken(tok) && !mayBeLettersOnlyBase64JSON(tok)) {
				continue
			}
		}
		if isKnownSetSkippedDate(tok) && isFollowedByTimeOfDayWithSeconds(text, i) {
			i++ // consume space
			for i < n && !tokenSplitByteTable[text[i]] && text[i] != '\\' {
				i++
			}
			emit(text[start:i])
			continue
		}
		emitSingleTokenDepth(tok, false, 0, emit, nil, nil)
		if strings.IndexByte(tok, '%') >= 0 {
			if decoded, err := url.QueryUnescape(tok); err == nil && decoded != tok {
				emitSingleTokenDepth(decoded, false, 0, emit, nil, nil)
			}
		}
	}
}

func extractKnownTokensWithSkippedDates(text string, skipTimestamps bool, emit func(tok string), emitSkippedDate func(tok string)) {
	extractKnownTokensDepth(text, skipTimestamps, 0, emit, emitSkippedDate, nil)
}

func mayBeLettersOnlyBase64JSON(tok string) bool {
	if len(tok) < 8 {
		return false
	}
	switch tok[0] {
	case 'e':
		return tok[1] >= 'w' && tok[1] <= 'z'
	case 'W', 'I', 'C', 'D':
		return true
	}
	return false
}

func canCacheKnownToken(rawTok, tok string) bool {
	if len(rawTok) == 0 || len(rawTok) > 64 {
		return false
	}
	end := len(rawTok)
	segStart := end
	for segStart > 0 && ((rawTok[segStart-1] >= 'a' && rawTok[segStart-1] <= 'z') || (rawTok[segStart-1] >= 'A' && rawTok[segStart-1] <= 'Z')) {
		segStart--
	}
	if segStart < end {
		seg := rawTok[segStart:end]
		if seg == "year" || seg == "y" || isEnglishMonthName(seg) {
			return false
		}
	}
	return !isKnownSetSkippedDate(tok)
}

func extractKnownTokensDepth(text string, skipTimestamps bool, depth int, emit func(tok string), emitSkippedDate func(tok string), onDecoded func(dec []byte, isJWT bool)) {
	i := 0
	n := len(text)
	useDedup := n > 4096 && onDecoded == nil
	var seenTok [128]string
	for i < n {
		for i < n {
			if step, esc := isJSONEscapeSplit(text, i); esc {
				i += step
				continue
			}
			if isTokenSplitByte(text[i]) {
				i++
				continue
			}
			break
		}
		start := i
		for i < n && !isTokenSplitByte(text[i]) && text[i] != '\\' {
			i++
		}
		if i <= start {
			continue
		}
		rawTok := text[start:i]
		var cacheSlot uint32
		checkCache := useDedup && len(rawTok) <= 64
		if checkCache {
			var h uint32 = 2166136261
			for k := 0; k < len(rawTok); k++ {
				h ^= uint32(rawTok[k])
				h *= 16777619
			}
			cacheSlot = h & 127
			if seenTok[cacheSlot] == rawTok {
				continue
			}
		}
		if subStart, spanLen := findExtraDateFormSpanInToken(text, start, i); spanLen > 0 {
			if subStart > start {
				if pfx := strings.TrimRight(strings.TrimLeft(text[start:subStart], ":"), ":/"); pfx != "" {
					emitSingleTokenDepth(pfx, skipTimestamps, depth, emit, emitSkippedDate, onDecoded)
				}
			}
			full := text[subStart : subStart+spanLen]
			i = subStart + spanLen
			if !skipTimestamps {
				emit(full)
			} else if emitSkippedDate != nil {
				emitSkippedDate(full)
			}
			continue
		}
		tok := strings.TrimLeft(rawTok, ":")
		// Preserve space-separated SQL/Python datetimes as a single token so
		// recording-day timestamps don't emit bare dates into KnownSet,
		// while still indexing the full datetime for inbound text (!skipTimestamps).
		if isKnownSetSkippedDate(tok) && (isFollowedByTimeOfDayWithSeconds(text, i) || (skipTimestamps && isFollowedByTimeOfDay(text, i))) {
			i++ // consume space
			for i < n && !isTokenSplitByte(text[i]) && text[i] != '\\' {
				i++
			}
			full := text[start:i]
			if !skipTimestamps {
				emit(full)
			} else if emitSkippedDate != nil {
				emitSkippedDate(full)
			}
			continue
		}
		emitSingleTokenDepth(tok, skipTimestamps, depth, emit, emitSkippedDate, onDecoded)
		if strings.IndexByte(tok, '%') >= 0 {
			if decoded, err := url.QueryUnescape(tok); err == nil && decoded != tok {
				emitSingleTokenDepth(decoded, skipTimestamps, depth, emit, emitSkippedDate, onDecoded)
			}
		}
		if checkCache && canCacheKnownToken(rawTok, tok) {
			seenTok[cacheSlot] = rawTok
		}
	}
}

func emitSingleTokenDepth(tok string, skipTimestamps bool, depth int, emit func(tok string), emitSkippedDate func(tok string), onDecoded func(dec []byte, isJWT bool)) {
	if len(tok) < 6 {
		if skipTimestamps && emitSkippedDate != nil && len(tok) >= 3 && (isBareCalendarYear(tok) || isEnglishMonthName(tok) || isEnglishWeekdayName(tok)) {
			emitSkippedDate(tok)
		}
		return
	}
	if len(tok) <= MaxJWTLen {
		if skipTimestamps && isTimestampOrDateToken(tok) {
			if emitSkippedDate != nil {
				emitSkippedDate(tok)
			}
			return
		}
		emit(tok)
		emitEmbeddedSegments(tok, skipTimestamps, emit, emitSkippedDate)
		// MySQL / SQL 0x<32-hex> binary UUID literal.
		if len(tok) == 34 && tok[0] == '0' && (tok[1] == 'x' || tok[1] == 'X') && isAllASCIIHex(tok[2:]) {
			emit(tok[2:])
		}
	}
	if len(tok) > 36 {
		scanEmbeddedUUIDs(tok, emit)
	}
	if depth == 0 && len(tok) <= maxDecodeInputBytes {
		decodeJWTOrBase64JSON(tok, skipTimestamps, emit, emitSkippedDate, onDecoded)
	}
}

func isAllASCIIHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isASCIIHexByte(s[i]) {
			return false
		}
	}
	return len(s) > 0
}

// scanEmbeddedUUIDs finds any 36-byte 8-4-4-4-12 UUID at any byte offset
// inside s (e.g. length-prefixed protobuf/msgpack/Avro/JDK strings such as
// "$a3f8c21e-9b4d-4e7a-8c1f-2d6e9a0b4c51" where 0x24 == '$').
func scanEmbeddedUUIDs(s string, emit func(tok string)) {
	n := len(s)
	if n < 36 {
		return
	}
	for pos := 8; pos+28 <= n; {
		idx := strings.IndexByte(s[pos:n-27], '-')
		if idx < 0 {
			return
		}
		dash1 := pos + idx
		start := dash1 - 8
		if s[start+13] == '-' && s[start+18] == '-' && s[start+23] == '-' {
			cand := s[start : start+36]
			if _, valid := hashDashedUUIDCanonical(cand); valid {
				emit(cand)
				pos = start + 36 + 8
				continue
			}
		}
		pos = dash1 + 1
	}
}

// decodeJWTOrBase64JSON performs a single depth-1 decode of either a JWT
// middle payload segment (a.b.c) or a base64/base64url token that decodes to
// a JSON object or array (capped at maxDecodePayloadBytes), and indexes tokens
// inside the decoded JSON text.
func decodeJWTOrBase64JSON(tok string, skipTimestamps bool, emit func(tok string), emitSkippedDate func(tok string), onDecoded func(dec []byte, isJWT bool)) {
	// 1. JWT: header.payload.signature (exactly 2 dots).
	if dot1 := strings.IndexByte(tok, '.'); dot1 >= 4 {
		rest := tok[dot1+1:]
		if dot2 := strings.IndexByte(rest, '.'); dot2 >= 4 && strings.IndexByte(rest[dot2+1:], '.') < 0 {
			payload := rest[:dot2]
			if dec, ok := decodeBase64SegmentBounded(payload); ok && looksLikeJSONObjectOrArray(dec) && json.Valid(dec) {
				if onDecoded != nil {
					onDecoded(dec, true)
				}
				extractKnownTokensDepth(string(dec), skipTimestamps, 1, emit, emitSkippedDate, nil)
			}
			return
		}
		// Any other dot-containing token is not a raw base64 JSON payload.
		return
	}

	// 2. Base64 / Base64URL JSON object ('{' -> 'e') or array ('[' -> 'W'),
	// or leading JSON whitespace (' ' -> 'I', '\t'/'\n' -> 'C', '\r' -> 'D').
	if len(tok) < 8 {
		return
	}
	switch tok[0] {
	case 'e', 'W', 'I', 'C', 'D':
	default:
		return
	}
	// Decode the first byte on the stack before allocating a base64 buffer:
	// plain ASCII identifiers such as "endpoint", "externalId", or "Identity"
	// fail this 2-char check with zero allocations.
	v0, ok0 := base64Sextet(tok[0])
	v1, ok1 := base64Sextet(tok[1])
	if !ok0 || !ok1 {
		return
	}
	switch (v0 << 2) | (v1 >> 4) {
	case '{', '[', ' ', '\t', '\n', '\r':
	default:
		return
	}
	if dec, ok := decodeBase64SegmentBounded(tok); ok && looksLikeJSONObjectOrArray(dec) && json.Valid(dec) {
		if onDecoded != nil {
			onDecoded(dec, false)
		}
		extractKnownTokensDepth(string(dec), skipTimestamps, 1, emit, emitSkippedDate, nil)
	}
}

func base64Sextet(c byte) (byte, bool) {
	switch {
	case c >= 'A' && c <= 'Z':
		return c - 'A', true
	case c >= 'a' && c <= 'z':
		return c - 'a' + 26, true
	case c >= '0' && c <= '9':
		return c - '0' + 52, true
	case c == '+' || c == '-':
		return 62, true
	case c == '/' || c == '_':
		return 63, true
	default:
		return 0, false
	}
}

func decodeBase64SegmentBounded(s string) ([]byte, bool) {
	if len(s) < 4 || len(s) > maxDecodeInputBytes {
		return nil, false
	}
	hasStd := false
	hasURL := false
	hasPad := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
		case c == '+' || c == '/':
			hasStd = true
		case c == '-' || c == '_':
			hasURL = true
		case c == '=':
			hasPad = true
		default:
			return nil, false
		}
	}
	if hasStd && hasURL {
		return nil, false
	}
	var enc *base64.Encoding
	switch {
	case hasStd && hasPad:
		enc = base64.StdEncoding
	case hasStd:
		enc = base64.RawStdEncoding
	case hasPad:
		enc = base64.URLEncoding
	default:
		enc = base64.RawURLEncoding
	}
	if enc.DecodedLen(len(s)) > maxDecodePayloadBytes+3 {
		return nil, false
	}
	dec, err := enc.DecodeString(s)
	if err != nil || len(dec) == 0 || len(dec) > maxDecodePayloadBytes {
		return nil, false
	}
	return dec, true
}

func looksLikeJSONObjectOrArray(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) < 2 {
		return false
	}
	return (trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') ||
		(trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')
}

func asciiLowerShort(s string, buf *[9]byte) (string, bool) {
	if len(s) < 3 || len(s) > 9 {
		return "", false
	}
	hasUpper := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			return strings.ToLower(s), true
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
			c += 'a' - 'A'
		} else if c < 'a' || c > 'z' {
			return "", false
		}
		buf[i] = c
	}
	if !hasUpper {
		return s, true
	}
	return string(buf[:len(s)]), true
}

func isEnglishMonthName(s string) bool {
	var buf [9]byte
	low, ok := asciiLowerShort(s, &buf)
	if !ok {
		return false
	}
	switch low {
	case "jan", "feb", "mar", "apr", "may", "jun",
		"jul", "aug", "sep", "oct", "nov", "dec",
		"january", "february", "march", "april", "june", "july",
		"august", "september", "october", "november", "december":
		return true
	}
	return false
}

func isEnglishWeekdayName(s string) bool {
	var buf [9]byte
	low, ok := asciiLowerShort(s, &buf)
	if !ok {
		return false
	}
	switch low {
	case "sun", "mon", "tue", "wed", "thu", "fri", "sat",
		"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday":
		return true
	}
	return false
}

func isBareCalendarYear(s string) bool {
	if len(s) != 4 || !isAllDigits(s) {
		return false
	}
	y := int(s[0]-'0')*1000 + int(s[1]-'0')*100 + int(s[2]-'0')*10 + int(s[3]-'0')
	return y >= 1900 && y <= 2100
}

func isTimestampOrDateToken(tok string) bool {
	hasDigit := false
	for i := 0; i < len(tok); i++ {
		if tok[i] >= '0' && tok[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return isEnglishMonthName(tok) || isEnglishWeekdayName(tok)
	}
	if isKnownSetSkippedDate(tok) {
		return true
	}
	if _, _, _, ok := parseYearMonth(tok); ok {
		return true
	}
	if _, _, _, _, ok := parseYearQuarter(tok); ok {
		return true
	}
	if _, _, _, _, ok := parseYearISOWeek(tok); ok {
		return true
	}
	if isBareCalendarYear(tok) {
		return true
	}
	_, fmtKind := parseTimestamp(tok, time.UTC)
	// Never skip 19-digit Unix nanoseconds from recorded KnownSet indexing:
	// two sequential mocks never collide at the exact same nanosecond, whereas
	// 19-digit numbers collide with the entire Twitter/Discord/Instagram
	// Snowflake ID space (Rule 1).
	return fmtKind != tsFormatNone && fmtKind != tsFormatUnixNano
}

func isTemplateExcludedDateScalar(s string) bool {
	if isTimestampOrDateToken(s) {
		return true
	}
	// Space-separated SQL/Python datetimes with seconds ("2026-12-23 10:00:00",
	// "2026.12.23 10:00:00", "23-Dec-2026 10:00:00", "1/2/2027 10:00:00",
	// "12/25/2026 10:00:00", "25-12-2026 10:00:00", "2026/12/25 10:00:00").
	for idx := 8; idx <= 11 && idx+9 <= len(s); idx++ {
		if (s[idx] == ' ' || s[idx] == 'T') && isKnownSetSkippedDate(s[:idx]) && isFollowedByTimeOfDayWithSeconds(" "+s[idx+1:], 0) {
			return true
		}
	}
	// Standard HTTP date headers (RFC1123 / RFC1123Z / RFC850 / ANSIC).
	// Every layout contains spaces, so skip space-less tokens (e.g. 36-byte UUIDs)
	// before invoking time.Parse.
	if len(s) >= 24 && len(s) <= 40 && strings.IndexByte(s, ' ') >= 0 {
		for _, layout := range [4]string{time.RFC1123, time.RFC1123Z, time.RFC850, time.ANSIC} {
			if _, err := time.Parse(layout, s); err == nil {
				return true
			}
		}
	}
	return false
}

func isDateOrTimestampOnlyScalar(s string) bool {
	if isTemplateExcludedDateScalar(s) {
		return true
	}
	// Space/T-separated date + HH:MM without seconds (e.g. "2026-12-25 09:00").
	for idx := 8; idx <= 11 && idx+6 <= len(s); idx++ {
		if (s[idx] == ' ' || s[idx] == 'T') && isKnownSetSkippedDate(s[:idx]) && timeOfDaySuffixLen(s[idx+1:]) == len(s)-(idx+1) {
			return true
		}
	}
	return false
}

func emitEmbeddedSegments(tok string, skipTimestamps bool, emit func(tok string), emitSkippedDate func(tok string)) {
	if strings.IndexByte(tok, '/') >= 0 {
		start := 0
		for i := 0; i <= len(tok); i++ {
			if i == len(tok) || tok[i] == '/' {
				seg := tok[start:i]
				if len(seg) >= 6 {
					if !skipTimestamps || !isTimestampOrDateToken(seg) {
						emit(seg)
					} else if emitSkippedDate != nil {
						emitSkippedDate(seg)
					}
					emitPrefixSuffixInner(seg, skipTimestamps, emit)
				}
				start = i + 1
			}
		}
		return
	}
	emitPrefixSuffixInner(tok, skipTimestamps, emit)
}

func emitPrefixSuffixInner(seg string, skipTimestamps bool, emit func(tok string)) {
	// Collect delimiter positions so we capture single-sided wrappers
	// ("cust_<uuid>", "<uuid>.json") AND two-sided wrappers without '/'
	// ("cust_<uuid>.json", "req-<oid>-v1").
	var delims [32]int
	n := 0
	for i := 0; i < len(seg) && n < len(delims); i++ {
		c := seg[i]
		if c == ':' || c == '_' || c == '-' || c == '.' {
			delims[n] = i
			n++
		}
	}
	if n == 0 {
		return
	}
	emitIfID := func(sub string) {
		if len(sub) < 10 {
			return
		}
		if isBareStructuredID(sub) || (!skipTimestamps && isNonCompactPlainDate(sub)) {
			emit(sub)
		}
	}
	for a := 0; a < n; a++ {
		idx := delims[a]
		emitIfID(seg[:idx])
		emitIfID(seg[idx+1:])
		for b := a + 1; b < n; b++ {
			emitIfID(seg[idx+1 : delims[b]])
		}
	}
}

// RefusalMessage returns a standardized diagnostic naming field and telling the
// user how to mark it as changing in keploy.yml when dynamicval refuses a diff.
func RefusalMessage(field string) string {
	field = strings.TrimSpace(field)
	if field == "" {
		return "value changed and does not match any safe per-run dynamic class; if it intentionally changes on every run, add the field under noise in keploy.yml"
	}
	return fmt.Sprintf("field %q changed and does not match any safe per-run dynamic class; if it intentionally changes on every run, add %q under noise in keploy.yml", field, field)
}

func previewValue(v string) string {
	const maxLen = 64
	if len(v) <= maxLen {
		return v
	}
	return v[:maxLen-3] + "..."
}

// RefusalMessageWithValues formats a standardized refusal diagnostic naming
// field and bounded previews of both recorded and live values.
func isSensitiveRefusalField(field string) bool {
	if field == "" {
		return false
	}
	if IsCredentialFieldName(field) {
		return true
	}
	leaf := strings.ToLower(leafFieldName(field))
	if leaf == "sid" || leaf == "pin" {
		return true
	}
	low := strings.ToLower(field)
	for _, needle := range []string{
		"password", "passwd", "passphrase", "secret", "token", "auth",
		"cookie", "credential", "apikey", "api_key", "api-key", "private_key", "privatekey",
		"session", "otp",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func RefusalMessageWithValues(field, recVal, liveVal string) string {
	field = strings.TrimSpace(field)
	if isSensitiveRefusalField(field) {
		return fmt.Sprintf("field %q changed and does not match any safe per-run dynamic class; if it intentionally changes on every run, add %q under noise in keploy.yml", field, field)
	}
	rv := previewValue(recVal)
	lv := previewValue(liveVal)
	if field == "" {
		return fmt.Sprintf("value changed (recorded %q, live %q) and does not match any safe per-run dynamic class; if it intentionally changes on every run, add the field under noise in keploy.yml", rv, lv)
	}
	return fmt.Sprintf("field %q changed (recorded %q, live %q) and does not match any safe per-run dynamic class; if it intentionally changes on every run, add %q under noise in keploy.yml", field, rv, lv, field)
}

func knownRefusalMessageWithValues(field, recVal, liveVal string) string {
	field = strings.TrimSpace(field)
	if isSensitiveRefusalField(field) {
		return fmt.Sprintf("field %q matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add %q under noise in keploy.yml", field, field)
	}
	rv := previewValue(recVal)
	lv := previewValue(liveVal)
	if field == "" {
		return fmt.Sprintf("value (recorded %q, live %q) matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add the field under noise in keploy.yml", rv, lv)
	}
	return fmt.Sprintf("field %q (recorded %q, live %q) matches a known value from the recorded set or inbound request and is treated as exact; if it intentionally changes on every run, add %q under noise in keploy.yml", field, rv, lv, field)
}

// AddLiveInboundAuthHeader is a no-op.
func (s *KnownSet) AddLiveInboundAuthHeader(headerName, val string) {}

// InboundAuthTokens returns nil.
func (s *KnownSet) InboundAuthTokens() []string {
	return nil
}
