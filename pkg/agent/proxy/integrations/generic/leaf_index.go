package generic

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	// maxGenericLeafIndexBytes bounds the total memory of a lazily built
	// per-bucket leaf hash index (allLeafHashes + longLeafMocks). If a bucket
	// exceeds this cap, indexComplete stays false and full scan runs.
	maxGenericLeafIndexBytes = 16 * 1024 * 1024
	// genericLeafIndexLazyScanThreshold is the number of candidates scanned
	// without an orderedAppFit before building the bucket's leaf hash index.
	genericLeafIndexLazyScanThreshold = 8
	// genericLongLeafMinBytes is the minimum length of a plain prose string
	// leaf indexed for O(1) exact-hit prioritization and unbeatable Tier-1
	// unclearFits early-stop.
	genericLongLeafMinBytes = 64
)

func hashLeafString64(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// genericBucketLeafIndex is an immutable leaf-hash index built lazily over one
// candidate bucket (snap.ownAll or the shared background pool).
type genericBucketLeafIndex struct {
	allLeafHashes map[uint64]struct{}
	allLongWords  map[uint64]struct{}
	longLeafMocks map[uint64][]int
	indexComplete bool
	hasNoise      bool
	approxBytes   int
}

func hashLowerWord64(s string) uint64 {
	h := fnv.New64a()
	var buf [64]byte
	for i := 0; i < len(s); {
		n := 0
		for i < len(s) && n < len(buf) {
			c := s[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[n] = c
			n++
			i++
		}
		_, _ = h.Write(buf[:n])
	}
	return h.Sum64()
}

func forEachWhitespaceWord(s string, fn func(w string) bool) {
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '\r' {
			i++
		}
		if i > start {
			if !fn(s[start:i]) {
				return
			}
		}
	}
}

// genericLeafIndexHint binds a candidate slice (snap.ownAll[fa:] or
// snap.bgUnf[fb:]) back to its immutable bucket and base offset so bucket
// indices can be shifted by -baseOffset safely.
type genericLeafIndexHint struct {
	baseOffset int
	getIfBuilt func() *genericBucketLeafIndex
	getOrBuild func(ctx context.Context) *genericBucketLeafIndex
}

// isTier1UnclearFitProvablyUnbeatable checks soundness invariants proving no
// later candidate in tcsMocks can beat fit under pickBestGenericDynamicFit +
// pickTieredGenericDynamicFit.
func isTier1UnclearFitProvablyUnbeatable(
	f genericDynamicFit,
	snapIdx *genericBucketLeafIndex,
	sig liveLeafIndexSignals,
	liveHasClockDate bool,
	liveHasBoundRef bool,
	liveHasTieID bool,
	liveMaxTieID int,
	now time.Time,
) bool {
	if snapIdx == nil || !snapIdx.indexComplete || snapIdx.hasNoise {
		return false
	}
	k := len(sig.guaranteedUnclearHashes)
	if k == 0 {
		return false
	}
	// Tier-1 normalFit only, unserved, no echo conflict, no unordered list
	// equalLeafCount loss, no dynamic key rename, no numeric/epoch app-made
	// leaf, and no hash-list overflow.
	if f.alreadyServed || f.echoConflict || f.wholeBinaryMasked || f.oversizedBinary ||
		f.isOpaqueBinaryDiff() || f.isCassandraExecuteDiff() || f.isFramedTextDiff() ||
		f.usedUnorderedList || f.usedDynamicKeyRename || f.nonDateAppMadeInt ||
		f.nonDateAppMadeOverflow || f.unclearLeafOverflow {
		return false
	}
	// Unconditional date safety plus same UTC calendar day when live has a date.
	if f.missedInboundDate || f.missedSameClockDist || f.dateZoneRank != dynamicval.DateZoneRankKnownZone || f.diffBareDateCount != 0 {
		return false
	}
	if liveHasClockDate && !isSameCalendarDayUTC(f.recordedAt, now) {
		return false
	}
	if liveHasBoundRef && !f.usedExistingBinding {
		return false
	}
	if liveHasTieID && f.idMatchScore < liveMaxTieID {
		return false
	}
	// Every unclear leaf of f must be one of the k unindexed guaranteed-unclear
	// plain prose leaves, so no later recording can have unclearCount < k.
	if f.unclearCount != k || len(f.unclearLeafHashes) != k {
		return false
	}
	for _, h := range f.unclearLeafHashes {
		if _, ok := sig.guaranteedUnclearHashes[h]; !ok {
			return false
		}
	}
	// If any unclear leaf was classified as mostly different text, early-stop
	// only when every such leaf has strictly more than half of its words absent
	// from the bucket's complete long-leaf word vocabulary (proving no later
	// recording can avoid mostly-different-text on that leaf).
	if f.mostlyDiffTextCount > 0 {
		if f.mostlyDiffLeafOverflow || len(f.mostlyDiffLeafHashes) != f.mostlyDiffTextCount {
			return false
		}
		for _, h := range f.mostlyDiffLeafHashes {
			if _, ok := sig.guaranteedMostlyDiffHashes[h]; !ok {
				return false
			}
		}
	}
	// Every non-date app-made string leaf of f must be absent from the
	// complete bucket leaf index, so no later recording can earn +1 equalLeafCount.
	for _, h := range f.nonDateAppMadeStrHashes {
		if _, exists := snapIdx.allLeafHashes[h]; exists {
			return false
		}
	}
	return true
}

func buildGenericBucketLeafIndex(ctx context.Context, bucket []*models.Mock, echo *genericDynamicEchoState, echoEpoch uint64) (*genericBucketLeafIndex, bool) {
	if len(bucket) == 0 {
		return &genericBucketLeafIndex{indexComplete: true}, true
	}
	idx := &genericBucketLeafIndex{
		allLeafHashes: make(map[uint64]struct{}, min(len(bucket)*8, 65536)),
		allLongWords:  make(map[uint64]struct{}, min(len(bucket)*16, 65536)),
		longLeafMocks: make(map[uint64][]int, min(len(bucket)*2, 16384)),
		indexComplete: true,
	}
	approx := 256
	overCap := false
	addLeaf := func(s string, mockIdx int, seenLong map[uint64]struct{}) {
		if overCap || s == "" {
			return
		}
		h := hashLeafString64(s)
		if _, exists := idx.allLeafHashes[h]; !exists {
			idx.allLeafHashes[h] = struct{}{}
			approx += 24
		}
		if len(s) >= genericLongLeafMinBytes {
			if _, dup := seenLong[h]; !dup {
				seenLong[h] = struct{}{}
				if _, exists := idx.longLeafMocks[h]; !exists {
					approx += 48
				}
				idx.longLeafMocks[h] = append(idx.longLeafMocks[h], mockIdx)
				approx += 8
				forEachWhitespaceWord(s, func(w string) bool {
					wh := hashLowerWord64(w)
					if _, exists := idx.allLongWords[wh]; !exists {
						idx.allLongWords[wh] = struct{}{}
						approx += 24
						if approx > maxGenericLeafIndexBytes {
							overCap = true
							return false
						}
					}
					return true
				})
			}
		}
		if approx > maxGenericLeafIndexBytes {
			overCap = true
		}
	}

	var walkJSON func(v any, depth int, mockIdx int, seenLong map[uint64]struct{}) bool
	walkJSON = func(v any, depth int, mockIdx int, seenLong map[uint64]struct{}) bool {
		if overCap || depth > maxGenericDynamicJSONDepth {
			return false
		}
		switch x := v.(type) {
		case string:
			addLeaf(x, mockIdx, seenLong)
		case *compiledJSONObj:
			for _, e := range x.scalars {
				if !walkJSON(e.val, depth+1, mockIdx, seenLong) {
					return false
				}
			}
			for _, e := range x.containers {
				if !walkJSON(e.val, depth+1, mockIdx, seenLong) {
					return false
				}
			}
		case map[string]any:
			for _, val := range x {
				if !walkJSON(val, depth+1, mockIdx, seenLong) {
					return false
				}
			}
		case []any:
			for _, el := range x {
				if !walkJSON(el, depth+1, mockIdx, seenLong) {
					return false
				}
			}
		}
		return !overCap
	}

	var walkPackStream func(v any, depth int, mockIdx int, seenLong map[uint64]struct{}) bool
	walkPackStream = func(v any, depth int, mockIdx int, seenLong map[uint64]struct{}) bool {
		if overCap || depth > maxGenericDynamicJSONDepth {
			return false
		}
		switch x := v.(type) {
		case string:
			addLeaf(x, mockIdx, seenLong)
		case []any:
			for _, el := range x {
				if !walkPackStream(el, depth+1, mockIdx, seenLong) {
					return false
				}
			}
		case packStreamMap:
			for _, val := range x.entries {
				if !walkPackStream(val, depth+1, mockIdx, seenLong) {
					return false
				}
			}
		case packStreamStruct:
			for _, f := range x.fields {
				if !walkPackStream(f, depth+1, mockIdx, seenLong) {
					return false
				}
			}
		}
		return !overCap
	}

	seenLong := make(map[uint64]struct{}, 8)
	for i, mock := range bucket {
		if ctx != nil && ctx.Err() != nil {
			// Never cache a cancelled build.
			return nil, false
		}
		if mock == nil || len(mock.Spec.GenericRequests) == 0 {
			continue
		}
		if genericMockHasRequestMask(mock) {
			idx.hasNoise = true
		}
		prep := echo.getOrPrepareCandidate(mock, echoEpoch)
		if prep == nil || len(prep.raw) == 0 {
			// Oversized or undecodable recording -> index is not complete.
			idx.indexComplete = false
			continue
		}
		clear(seenLong)
		if prep.isJSON {
			if !walkJSON(prep.jsonVal, 0, i, seenLong) {
				idx.indexComplete = false
			}
		} else if msgs, ok := prep.getBoltMessages(); ok {
			for _, m := range msgs {
				if !walkPackStream(m, 0, i, seenLong) {
					idx.indexComplete = false
					break
				}
			}
		} else if frames, ok := prep.getAMQPFrames(); ok {
			stripped := stripAMQP091Heartbeats(frames)
			for fi := 0; fi < len(stripped); {
				f := stripped[fi]
				if f.frameType == 3 {
					body, nextIdx := collectAMQP091Body(stripped, fi, f.channel)
					if len(body) > 0 {
						bp := prep.getAMQPBodyPrep(fi, body, false)
						if bp.isJSON {
							if !walkJSON(bp.jsonVal, 0, i, seenLong) {
								idx.indexComplete = false
							}
						} else if bp.isUTF8 {
							addLeaf(string(bp.raw), i, seenLong)
						} else {
							idx.indexComplete = false
						}
					}
					fi = nextIdx
					continue
				}
				fi++
			}
		} else if pkt, ok := parseMQTTPublishPacket(prep.raw); ok {
			addLeaf(pkt.topic, i, seenLong)
			if len(pkt.payload) > 0 {
				pp := prepareGenericPayload(pkt.payload, false)
				if pp.isJSON {
					if !walkJSON(pp.jsonVal, 0, i, seenLong) {
						idx.indexComplete = false
					}
				} else if pp.isUTF8 {
					addLeaf(string(pp.raw), i, seenLong)
				} else {
					idx.indexComplete = false
				}
			}
		} else if sf, ok := parseSTOMPSendFrame(prep.raw); ok {
			for _, hdr := range sf.headers {
				addLeaf(hdr.val, i, seenLong)
			}
			if len(sf.body) > 0 {
				pp := prepareGenericPayload(sf.body, false)
				if pp.isJSON {
					if !walkJSON(pp.jsonVal, 0, i, seenLong) {
						idx.indexComplete = false
					}
				} else if pp.isUTF8 {
					addLeaf(string(pp.raw), i, seenLong)
				} else {
					idx.indexComplete = false
				}
			}
		} else {
			// Unstructured text or binary recording cannot be safely ruled out
			// by structured leaf hashes alone.
			idx.indexComplete = false
		}
		if overCap {
			idx.indexComplete = false
			break
		}
	}
	idx.approxBytes = approx
	if !idx.indexComplete {
		// Drop partial maps to reclaim memory immediately.
		idx.allLeafHashes = nil
		idx.allLongWords = nil
		idx.longLeafMocks = nil
	}
	return idx, true
}

// isLiveLeafGuaranteedUnclearAnchor reports — strictly from live leaf L and
// fieldName alone (independent of any recording) — whether L is a plain
// unsplittable >=64 B prose value that can never match a different recording
// as app-made, can never split to earn extra equalLeafCount, and holds no
// embedded dynamic ID, date, or inbound-known token.
func isLiveLeafGuaranteedUnclearAnchor(fieldName, L string, isCypherRunField0 bool, opts dynamicval.Options) bool {
	if isCypherRunField0 || len(L) < genericLongLeafMinBytes {
		return false
	}
	if fieldName != "" && (dynamicval.IsCredentialFieldName(fieldName) ||
		dynamicval.IsOpaqueTokenFieldName(fieldName) ||
		dynamicval.IsCredentialHeader(fieldName) ||
		strings.EqualFold(fieldName, "cookie") ||
		dynamicval.IsCorrelationHeader(fieldName)) {
		return false
	}
	if strings.IndexByte(L, ' ') < 0 {
		return false
	}
	trim := strings.TrimSpace(L)
	if len(trim) < genericLongLeafMinBytes {
		return false
	}
	if looksLikeJSONContainer([]byte(trim)) {
		return false
	}
	if trim[0] == '/' || strings.Contains(L, "://") {
		return false
	}
	// ';' triggers list splitting with spaces; ':' triggers colon-ISO timestamps.
	if strings.IndexByte(L, ';') >= 0 || strings.IndexByte(L, ':') >= 0 {
		return false
	}
	// Reject any date/time shape or month/date keyword anywhere in L.
	if reqBytesContainDateCandidate([]byte(L)) {
		return false
	}
	// Linear scan over L: reject any alphanumeric run >= 16 chars (catches
	// ULID, ObjectID, KSUID, hex/base64/opaque tokens, prefixed hashes),
	// any hyphenated UUID/prefixed-ID token, any embedded date/time token,
	// or any token known from inbound/recorded answers.
	alnumRun := 0
	tokStart := -1
	checkWord := func(w string) bool {
		if w == "" {
			return true
		}
		// Reject UUIDs (36-char hyphenated) or prefixed UUIDs (e.g. ord_<uuid>).
		if len(w) >= 36 && strings.Count(w, "-") >= 4 {
			return false
		}
		if dateTimeShapeOf(w) != dtShapeNone {
			return false
		}
		// Reject long digit-containing tokens (>= 8 chars with digits, e.g.
		// epoch timestamps, order IDs, ULIDs, prefixed structured IDs).
		if len(w) >= 8 {
			hasDigit := false
			for i := 0; i < len(w); i++ {
				if w[i] >= '0' && w[i] <= '9' {
					hasDigit = true
					break
				}
			}
			if hasDigit {
				return false
			}
		}
		if opts.IsKnownValue != nil && opts.IsKnownValue(w) {
			return false
		}
		return true
	}
	for i := 0; i <= len(L); i++ {
		var c byte
		isAlnum := false
		isWordChar := false
		if i < len(L) {
			c = L[i]
			isAlnum = (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			isWordChar = isAlnum || c == '-' || c == '_'
		}
		if isAlnum {
			alnumRun++
			if alnumRun >= 16 {
				return false
			}
		} else {
			alnumRun = 0
		}
		if isWordChar {
			if tokStart < 0 {
				tokStart = i
			}
		} else if tokStart >= 0 {
			w := L[tokStart:i]
			if !checkWord(w) {
				return false
			}
			// Also check sub-tokens split on '_' or '-' (e.g. "ord_<uuid>").
			if strings.ContainsAny(w, "_-") {
				subStart := 0
				for j := 0; j <= len(w); j++ {
					if j == len(w) || w[j] == '_' || w[j] == '-' {
						if j > subStart && !checkWord(w[subStart:j]) {
							return false
						}
						subStart = j + 1
					}
				}
			}
			tokStart = -1
		}
	}
	if opts.IsKnownValue != nil && opts.IsKnownValue(L) {
		return false
	}
	return true
}

type liveLeafIndexSignals struct {
	// guaranteedUnclearHashes are hashes of live plain unsplittable >=64 B
	// leaves NOT present in snapIdx.allLeafHashes.
	guaranteedUnclearHashes map[uint64]struct{}
	// guaranteedMostlyDiffHashes is the subset of guaranteedUnclearHashes whose
	// words are strictly >50% absent from snapIdx.allLongWords (so no recording
	// in the bucket can avoid mostly-different-text on that leaf).
	guaranteedMostlyDiffHashes map[uint64]struct{}
	// prioritizedIndices are shifted (0..len(tcsMocks)-1) ascending candidate
	// indices matching a live plain unsplittable >=64 B leaf that IS in
	// snapIdx.longLeafMocks (so exact-text + changed-UUID orderedAppFits hit first).
	prioritizedIndices []int
	prioritizedSafe    bool
}

func extractLiveLeafIndexSignals(livePrep *preparedGenericPayload, snapIdx *genericBucketLeafIndex, baseOffset, candLen int, opts dynamicval.Options) liveLeafIndexSignals {
	var out liveLeafIndexSignals
	if livePrep == nil || snapIdx == nil || !snapIdx.indexComplete || snapIdx.hasNoise {
		return out
	}
	var hitSet map[int]struct{}
	inspectLeaf := func(fieldName, L string, isCypherRunField0 bool) {
		if !isLiveLeafGuaranteedUnclearAnchor(fieldName, L, isCypherRunField0, opts) {
			return
		}
		h := hashLeafString64(L)
		if _, exists := snapIdx.allLeafHashes[h]; !exists {
			if out.guaranteedUnclearHashes == nil {
				out.guaranteedUnclearHashes = make(map[uint64]struct{}, 2)
			}
			out.guaranteedUnclearHashes[h] = struct{}{}
			totalWords, absentWords := 0, 0
			forEachWhitespaceWord(L, func(w string) bool {
				totalWords++
				if _, ok := snapIdx.allLongWords[hashLowerWord64(w)]; !ok {
					absentWords++
				}
				return true
			})
			if totalWords >= 6 && absentWords*2 > totalWords {
				if out.guaranteedMostlyDiffHashes == nil {
					out.guaranteedMostlyDiffHashes = make(map[uint64]struct{}, 2)
				}
				out.guaranteedMostlyDiffHashes[h] = struct{}{}
			}
			return
		}
		if rawIdxs := snapIdx.longLeafMocks[h]; len(rawIdxs) > 0 {
			if hitSet == nil {
				hitSet = make(map[int]struct{}, len(rawIdxs))
			}
			for _, rawIdx := range rawIdxs {
				shifted := rawIdx - baseOffset
				if shifted >= 0 && shifted < candLen {
					hitSet[shifted] = struct{}{}
				}
			}
			out.prioritizedSafe = true
		}
	}

	var walkJSON func(fieldName string, v any, depth int)
	walkJSON = func(fieldName string, v any, depth int) {
		if depth > maxGenericDynamicJSONDepth {
			return
		}
		switch x := v.(type) {
		case string:
			inspectLeaf(fieldName, x, false)
		case *compiledJSONObj:
			for _, e := range x.scalars {
				walkJSON(e.key, e.val, depth+1)
			}
			for _, e := range x.containers {
				walkJSON(e.key, e.val, depth+1)
			}
		case map[string]any:
			for k, val := range x {
				walkJSON(k, val, depth+1)
			}
		case []any:
			elemField := singularArrayFieldName(fieldName)
			for _, el := range x {
				walkJSON(elemField, el, depth+1)
			}
		}
	}

	var walkPackStream func(fieldName string, v any, depth int, isRunField0 bool)
	walkPackStream = func(fieldName string, v any, depth int, isRunField0 bool) {
		if depth > maxGenericDynamicJSONDepth {
			return
		}
		switch x := v.(type) {
		case string:
			inspectLeaf(fieldName, x, isRunField0)
		case []any:
			elemField := singularArrayFieldName(fieldName)
			for _, el := range x {
				walkPackStream(elemField, el, depth+1, false)
			}
		case packStreamMap:
			for k, val := range x.entries {
				walkPackStream(k, val, depth+1, false)
			}
		case packStreamStruct:
			for i, f := range x.fields {
				walkPackStream(fieldName, f, depth+1, x.tag == 0x10 && i == 0)
			}
		}
	}

	if livePrep.isJSON {
		walkJSON("", livePrep.jsonVal, 0)
	} else if msgs, ok := livePrep.getBoltMessages(); ok {
		for _, m := range msgs {
			walkPackStream("bolt_message", m, 0, false)
		}
	} else if frames, ok := livePrep.getAMQPFrames(); ok {
		stripped := stripAMQP091Heartbeats(frames)
		for fi := 0; fi < len(stripped); {
			f := stripped[fi]
			if f.frameType == 3 {
				body, nextIdx := collectAMQP091Body(stripped, fi, f.channel)
				if len(body) > 0 {
					bp := livePrep.getAMQPBodyPrep(fi, body, false)
					if bp.isJSON {
						walkJSON("", bp.jsonVal, 0)
					} else if bp.isUTF8 {
						inspectLeaf("amqp_body", string(bp.raw), false)
					}
				}
				fi = nextIdx
				continue
			}
			fi++
		}
	} else if pkt, ok := parseMQTTPublishPacket(livePrep.raw); ok {
		inspectLeaf("mqtt_topic", pkt.topic, false)
		if len(pkt.payload) > 0 {
			pp := prepareGenericPayload(pkt.payload, true)
			if pp.isJSON {
				walkJSON("mqtt_payload", pp.jsonVal, 0)
			} else if pp.isUTF8 {
				inspectLeaf("mqtt_payload", string(pp.raw), false)
			}
		}
	} else if sf, ok := parseSTOMPSendFrame(livePrep.raw); ok {
		for _, hdr := range sf.headers {
			inspectLeaf(hdr.name, hdr.val, false)
		}
		if len(sf.body) > 0 {
			pp := prepareGenericPayload(sf.body, true)
			if pp.isJSON {
				walkJSON("stomp_body", pp.jsonVal, 0)
			} else if pp.isUTF8 {
				inspectLeaf("stomp_body", string(pp.raw), false)
			}
		}
	}

	if len(hitSet) > 0 {
		out.prioritizedIndices = make([]int, 0, len(hitSet))
		for idx := range hitSet {
			out.prioritizedIndices = append(out.prioritizedIndices, idx)
		}
		slices.Sort(out.prioritizedIndices)
	}
	return out
}

func jsonNumberIsPlainEpoch(n json.Number) bool {
	s := n.String()
	return len(s) >= 10 && isAllASCIIDigits(s)
}
