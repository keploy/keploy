package generic

import (
	"encoding/base64"
	"io"
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	// shingleCompactBatch is the number of raw uint64 shingles buffered before
	// in-place sort+dedup compaction (1M * 8 B = 8 MiB scratch).
	shingleCompactBatch = 1 << 20

	// shinglePartitionTarget bounds the expected distinct shingles per
	// bijective partition pass (2M * 8 B = 16 MiB per side) so multi-MiB
	// fuzzy/mismatch comparisons stay O(1) heap and fast without truncation.
	shinglePartitionTarget = 2 << 20

	// maxShinglePartitions caps partition passes for very large payloads.
	maxShinglePartitions = 32
)

// mix64 is the SplitMix64 finalizer, a true 1-to-1 bijection on uint64.
// Mapping packed k-shingles (k in [3,8]) through mix64 preserves set identity
// and exact Jaccard similarity while uniformly spreading skewed inputs across
// high-bit partitions.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// byteStream feeds raw bytes into emit(chunk) on demand; returning false from
// emit stops streaming immediately. May be called multiple times for
// partitioned passes.
type byteStream func(emit func(chunk []byte) bool)

func chunksByteStream(chunks [][]byte) byteStream {
	return func(emit func(chunk []byte) bool) {
		for _, c := range chunks {
			if len(c) == 0 {
				continue
			}
			if !emit(c) {
				return
			}
		}
	}
}

// base64PieceValidAndLen validates s with base64.StdEncoding (matching
// util.DecodeBase64's all-or-nothing behavior on invalid base64) and returns
// its exact decoded byte length without retaining the decoded bytes or
// heap-allocating a base64.NewDecoder struct per call.
func base64PieceValidAndLen(s string, scratch []byte) (int, bool) {
	if len(s) == 0 {
		return 0, true
	}
	if len(scratch) >= 16 && !strings.ContainsAny(s, "\r\n") {
		if len(s)%4 != 0 {
			return 0, false
		}
		half := len(scratch) / 2
		inCap := half &^ 3
		outBuf := scratch[:half]
		inBuf := scratch[half : half+inCap]
		total := 0
		for off := 0; off < len(s); {
			rem := len(s) - off
			chunk := inCap
			if rem < chunk {
				chunk = rem
			}
			copy(inBuf[:chunk], s[off:off+chunk])
			n, err := base64.StdEncoding.Decode(outBuf, inBuf[:chunk])
			if err != nil {
				return 0, false
			}
			off += chunk
			if off < len(s) && inBuf[chunk-1] == '=' {
				return 0, false
			}
			total += n
		}
		return total, true
	}
	dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(s))
	n, err := io.CopyBuffer(io.Discard, dec, scratch)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

func streamBase64String(s string, scratch []byte, emit func([]byte) bool) bool {
	if len(s) == 0 {
		return true
	}
	if len(scratch) >= 16 && !strings.ContainsAny(s, "\r\n") && len(s)%4 == 0 {
		half := len(scratch) / 2
		inCap := half &^ 3
		outBuf := scratch[:half]
		inBuf := scratch[half : half+inCap]
		for off := 0; off < len(s); {
			rem := len(s) - off
			chunk := inCap
			if rem < chunk {
				chunk = rem
			}
			copy(inBuf[:chunk], s[off:off+chunk])
			n, err := base64.StdEncoding.Decode(outBuf, inBuf[:chunk])
			if n > 0 && !emit(outBuf[:n]) {
				return false
			}
			if err != nil {
				return true
			}
			off += chunk
		}
		return true
	}
	dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(s))
	for {
		n, err := dec.Read(scratch)
		if n > 0 {
			if !emit(scratch[:n]) {
				return false
			}
		}
		if err == io.EOF {
			return true
		}
		if err != nil {
			return true
		}
	}
}

func streamRawString(s string, scratch []byte, emit func([]byte) bool) bool {
	for off := 0; off < len(s); {
		n := copy(scratch, s[off:])
		off += n
		if !emit(scratch[:n]) {
			return false
		}
	}
	return true
}

// shingleCollector accumulates distinct mix64-bijected k-shingles for a single
// partition (or all partitions when numParts == 1), compacting in-place via
// sort+dedup every compactEvery additions and stopping early if distinctLimit
// is reached.
type shingleCollector struct {
	k             int
	mask          uint64
	shift         uint
	part          uint64
	singlePart    bool
	win           uint64
	seen          int
	buf           []uint64
	compactEvery  int
	distinctLimit int // 0 means no early-stop limit
	aborted       bool
}

func newShingleCollector(k, part, numParts, compactEvery, distinctLimit int, reuse []uint64) *shingleCollector {
	var shift uint
	if numParts > 1 {
		// numParts is a power of two.
		bits := uint(0)
		for (1 << bits) < numParts {
			bits++
		}
		shift = 64 - bits
	}
	if compactEvery <= 0 {
		compactEvery = shingleCompactBatch
	}
	return &shingleCollector{
		k:             k,
		mask:          ^uint64(0) >> (64 - 8*k),
		shift:         shift,
		part:          uint64(part),
		singlePart:    numParts <= 1,
		buf:           reuse[:0],
		compactEvery:  compactEvery,
		distinctLimit: distinctLimit,
	}
}

func (c *shingleCollector) compact() {
	if len(c.buf) <= 1 {
		return
	}
	slices.Sort(c.buf)
	out := 1
	for i := 1; i < len(c.buf); i++ {
		if c.buf[i] != c.buf[out-1] {
			c.buf[out] = c.buf[i]
			out++
		}
	}
	c.buf = c.buf[:out]
}

func (c *shingleCollector) feed(chunk []byte) bool {
	if c.aborted {
		return false
	}
	k := c.k
	mask := c.mask
	win := c.win
	seen := c.seen
	single := c.singlePart
	shift := c.shift
	part := c.part

	for _, b := range chunk {
		win = ((win << 8) | uint64(b)) & mask
		seen++
		if seen < k {
			continue
		}
		h := mix64(win)
		if !single && (h>>shift) != part {
			continue
		}
		c.buf = append(c.buf, h)
		if len(c.buf) >= c.compactEvery {
			c.compact()
			if c.distinctLimit > 0 && len(c.buf) >= c.distinctLimit {
				c.aborted = true
				c.win, c.seen = win, seen
				return false
			}
			// Ensure we make progress before the next compaction even if
			// distinct count already approaches compactEvery.
			if len(c.buf)+shingleCompactBatch/4 > c.compactEvery {
				c.compactEvery = len(c.buf) + shingleCompactBatch
			}
		}
	}
	c.win, c.seen = win, seen
	return true
}

func (c *shingleCollector) finish() []uint64 {
	c.compact()
	return c.buf
}

func intersectSortedUint64(a, b []uint64) int {
	i, j, common := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			common++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return common
}

// exactUpperLimit returns the smallest integer distinct count L such that
// float64(smallDistinct)/float64(L) <= minSim (strictly ruling out sim > minSim).
// Returns 0 when minSim <= 0 or smallDistinct == 0 (no early-stop).
func exactUpperLimit(smallDistinct int, minSim float64) int {
	if minSim <= 0 || smallDistinct <= 0 {
		return 0
	}
	raw := float64(smallDistinct) / minSim
	if raw >= float64(shinglePartitionTarget+1) {
		return shinglePartitionTarget + 1
	}
	limit := int(raw)
	for limit <= 0 || float64(smallDistinct)/float64(limit) > minSim {
		limit++
	}
	return limit
}

// exactJaccardStreams computes the exact Jaccard similarity of the k-shingle
// sets of recStream and liveStream (k = AdaptiveK(liveLen, 3, 8, 5)), matching
// util.CreateShingles + util.JaccardSimilarity bit-for-bit with bounded memory:
// - If either side is small (<= shinglePartitionTarget bytes), that side is
// materialized in one pass and the other side is streamed with compaction
// and exact mathematical early-stop whenever minSim > 0 rules out sim > minSim.
// - If both sides are large (> shinglePartitionTarget bytes), the bijective
// mix64 shingle space is partitioned into P powers-of-two buckets so each
// pass holds only ~1/P of distinct shingles (~16 MiB per side).
func exactJaccardStreams(recLen int, recStream byteStream, liveLen int, liveStream byteStream, minSim float64) float64 {
	k := util.AdaptiveK(liveLen, 3, 8, 5)
	if recLen < k || liveLen < k {
		return 0.0
	}

	// Case 1: recorded side fits in a single small pass, and live side is
	// either also small or early-stoppable within shinglePartitionTarget.
	if recLen <= shinglePartitionTarget {
		rc := newShingleCollector(k, 0, 1, shingleCompactBatch, 0, nil)
		recStream(rc.feed)
		recSet := rc.finish()
		if len(recSet) == 0 {
			return 0.0
		}
		limit := exactUpperLimit(len(recSet), minSim)
		if liveLen <= shinglePartitionTarget || (limit > 0 && limit <= shinglePartitionTarget) {
			compactEvery := shingleCompactBatch
			if limit > 0 {
				compactEvery = min(shingleCompactBatch, max(1024, limit*2))
			}
			lc := newShingleCollector(k, 0, 1, compactEvery, limit, nil)
			liveStream(lc.feed)
			if lc.aborted {
				return 0.0
			}
			liveSet := lc.finish()
			return sortedJaccard(recSet, liveSet)
		}
	}

	// Case 2: live side fits in a single small pass (recorded side is large),
	// and recorded side is early-stoppable within shinglePartitionTarget.
	if liveLen <= shinglePartitionTarget {
		lc := newShingleCollector(k, 0, 1, shingleCompactBatch, 0, nil)
		liveStream(lc.feed)
		liveSet := lc.finish()
		if len(liveSet) == 0 {
			return 0.0
		}
		limit := exactUpperLimit(len(liveSet), minSim)
		if limit > 0 && limit <= shinglePartitionTarget {
			compactEvery := min(shingleCompactBatch, max(1024, limit*2))
			rc := newShingleCollector(k, 0, 1, compactEvery, limit, nil)
			recStream(rc.feed)
			if rc.aborted {
				return 0.0
			}
			recSet := rc.finish()
			return sortedJaccard(recSet, liveSet)
		}
	}

	// Case 3: both sides are large -> partition the bijective mix64 space into
	// P disjoint buckets so peak heap stays bounded (~16 MiB per side) while
	// summing exact per-partition intersection and cardinalities.
	maxLen := max(recLen, liveLen)
	numParts := 2
	for numParts < maxShinglePartitions && maxLen/numParts > shinglePartitionTarget {
		numParts <<= 1
	}

	var recBuf, liveBuf []uint64
	var totalRec, totalLive, totalInter int
	for p := 0; p < numParts; p++ {
		rc := newShingleCollector(k, p, numParts, shingleCompactBatch, 0, recBuf)
		recStream(rc.feed)
		recSet := rc.finish()
		recBuf = recSet

		lc := newShingleCollector(k, p, numParts, shingleCompactBatch, 0, liveBuf)
		liveStream(lc.feed)
		liveSet := lc.finish()
		liveBuf = liveSet

		totalRec += len(recSet)
		totalLive += len(liveSet)
		totalInter += intersectSortedUint64(recSet, liveSet)
	}
	union := totalRec + totalLive - totalInter
	if union == 0 {
		return 0.0
	}
	return float64(totalInter) / float64(union)
}

// precomputeLiveShingles materializes the sorted mix64 k-shingle set of
// liveStream once for callers scoring many recordings against the same live
// request (e.g. buildGenericMismatchReport). Returns (k, liveSet, true) when
// liveLen <= shinglePartitionTarget; otherwise returns (k, nil, false) so the
// caller falls back to exactJaccardStreams.
func precomputeLiveShingles(liveLen int, liveStream byteStream) (int, []uint64, bool) {
	k := util.AdaptiveK(liveLen, 3, 8, 5)
	if liveLen < k {
		return k, nil, true
	}
	if liveLen > shinglePartitionTarget {
		return k, nil, false
	}
	lc := newShingleCollector(k, 0, 1, shingleCompactBatch, 0, nil)
	liveStream(lc.feed)
	return k, lc.finish(), true
}

// exactJaccardWithPrecomputedLive computes the exact same Jaccard similarity
// as exactJaccardStreams using a precomputed liveSet (avoiding re-shingling
// the live request for every recording) and reusing rcBuf across recordings.
// Falls back to exactJaccardStreams when recLen > shinglePartitionTarget.
func exactJaccardWithPrecomputedLive(
	k int,
	recLen int,
	recStream byteStream,
	liveLen int,
	liveStream byteStream,
	liveSet []uint64,
	minSim float64,
	rcBuf []uint64,
) (float64, []uint64) {
	if recLen < k || len(liveSet) == 0 {
		return 0.0, rcBuf
	}
	if recLen > shinglePartitionTarget {
		return exactJaccardStreams(recLen, recStream, liveLen, liveStream, minSim), rcBuf
	}
	// Exact mathematical length upper bound: a recording of recLen bytes has at
	// most (recLen - k + 1) distinct shingles, so |A ∩ B| <= maxRec and
	// |A ∪ B| >= |liveSet| -> sim <= maxRec / |liveSet|.
	if minSim > 0 && float64(recLen-k+1) <= minSim*float64(len(liveSet)) {
		return 0.0, rcBuf
	}
	limit := exactUpperLimit(len(liveSet), minSim)
	compactEvery := shingleCompactBatch
	if limit > 0 {
		compactEvery = min(shingleCompactBatch, max(1024, limit*2))
	}
	rc := newShingleCollector(k, 0, 1, compactEvery, limit, rcBuf[:0])
	recStream(rc.feed)
	if rc.aborted {
		return 0.0, rc.buf[:0]
	}
	recSet := rc.finish()
	sim := sortedJaccard(recSet, liveSet)
	return sim, recSet[:0]
}

// exactJaccardWithPrecomputedLiveBytes computes the exact same Jaccard
// similarity as exactJaccardWithPrecomputedLive when the recorded request is
// already available as a contiguous small byte slice (avoiding double base64
// decode and per-recording byteStream closure allocations).
func exactJaccardWithPrecomputedLiveBytes(
	k int,
	rec []byte,
	liveSet []uint64,
	minSim float64,
	rcBuf []uint64,
) (float64, []uint64) {
	recLen := len(rec)
	if recLen < k || len(liveSet) == 0 {
		return 0.0, rcBuf
	}
	if minSim > 0 && float64(recLen-k+1) <= minSim*float64(len(liveSet)) {
		return 0.0, rcBuf
	}
	limit := exactUpperLimit(len(liveSet), minSim)
	compactEvery := shingleCompactBatch
	if limit > 0 {
		compactEvery = min(shingleCompactBatch, max(1024, limit*2))
	}
	rc := newShingleCollector(k, 0, 1, compactEvery, limit, rcBuf[:0])
	rc.feed(rec)
	if rc.aborted {
		return 0.0, rc.buf[:0]
	}
	recSet := rc.finish()
	sim := sortedJaccard(recSet, liveSet)
	return sim, recSet[:0]
}

// typedPiecesSingleSmall decodes a single-payload, single-message recorded
// request directly into scratch in one pass when it fits within scratch (no
// per-recording io.Reader/base64.Decoder allocations). Returns:
// - (bytes, true, true): decoded directly into bytes (either raw string slice
// or slice of scratch); caller can score without streaming.
// - (nil, false, true): handled, and payload is NOT comparable (empty or
// invalid base64).
// - (nil, false, false): multi-piece or larger than scratch; caller must fall
// back to typedPiecesStream.
func typedPiecesSingleSmall(recorded []models.Payload, scratch []byte) (data []byte, comparable bool, handled bool) {
	if len(recorded) != 1 || len(recorded[0].Message) != 1 {
		return nil, false, false
	}
	msg := recorded[0].Message[0]
	if msg.Type == models.String {
		if len(msg.Data) > len(scratch) {
			return nil, false, false
		}
		n := copy(scratch, msg.Data)
		return scratch[:n], true, true
	}
	if len(msg.Data) == 0 {
		return scratch[:0], true, true
	}
	if base64.StdEncoding.DecodedLen(len(msg.Data)) > len(scratch) {
		return nil, false, false
	}
	n, err := base64.StdEncoding.Decode(scratch, []byte(msg.Data))
	if err != nil {
		return nil, false, true
	}
	return scratch[:n], true, true
}

func sortedJaccard(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0.0
	}
	inter := intersectSortedUint64(a, b)
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0.0
	}
	return float64(inter) / float64(union)
}

// base64PiecesStream prepares a streaming view over the non-noisy base64-valid
// pieces of recorded (matching origin/main's bytesSimilarity semantics where
// non-base64 pieces yield 0 bytes). Returns (totalDecodedLen, stream, noisy, ok).
func base64PiecesStream(recorded []models.Payload, nc *util.NoiseChecker, scratch []byte) (int, byteStream, bool, bool) {
	validIdx := make([]int, 0, len(recorded))
	totalLen := 0
	noisy := false
	for i, p := range recorded {
		if len(p.Message) == 0 {
			return 0, nil, false, false
		}
		mockData := p.Message[0].Data
		if nc != nil && nc.IsNoisy(mockData) {
			noisy = true
			continue
		}
		n, ok := base64PieceValidAndLen(mockData, scratch)
		if ok && n > 0 {
			validIdx = append(validIdx, i)
			totalLen += n
		}
	}
	stream := func(emit func([]byte) bool) {
		for _, i := range validIdx {
			if !streamBase64String(recorded[i].Message[0].Data, scratch, emit) {
				return
			}
		}
	}
	return totalLen, stream, noisy, true
}

// typedPiecesStream prepares a streaming view over recorded for mismatch
// reporting (String pieces verbatim, binary pieces base64-decoded; any missing
// message or invalid base64 marks the recording non-comparable).
func typedPiecesStream(recorded []models.Payload, scratch []byte) (int, byteStream, bool) {
	if len(recorded) == 0 {
		return 0, nil, false
	}
	totalLen := 0
	for _, p := range recorded {
		if len(p.Message) == 0 {
			return 0, nil, false
		}
		msg := p.Message[0]
		if msg.Type == models.String {
			totalLen += len(msg.Data)
			continue
		}
		n, ok := base64PieceValidAndLen(msg.Data, scratch)
		if !ok {
			return 0, nil, false
		}
		totalLen += n
	}
	stream := func(emit func([]byte) bool) {
		for _, p := range recorded {
			msg := p.Message[0]
			if msg.Type == models.String {
				if !streamRawString(msg.Data, scratch, emit) {
					return
				}
				continue
			}
			if !streamBase64String(msg.Data, scratch, emit) {
				return
			}
		}
	}
	return totalLen, stream, true
}
