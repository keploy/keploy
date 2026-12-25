package generic

import (
	"bytes"
	"encoding/base64"
	"io"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

const streamScratchSize = 32 << 10

// recordedSpec is a lazily-decoded summary of a Generic mock's recorded
// request bytes used for exact prefix tracking and boundary evidence checks.
// No base64 payload is eagerly decoded when building the spec; only the total
// decoded byte length and the first byte are inspected.
type recordedSpec struct {
	pieces    []models.Payload
	totalLen  int
	firstByte byte
}

// buildRecordedSpec builds a recordedSpec for mock if its request has a known,
// non-empty, unredacted byte sequence. Noisy (obfuscated) mocks and mocks with
// unknown/unreadable payload encodings are excluded so framing fails closed.
func buildRecordedSpec(mock *models.Mock, exact bool) (recordedSpec, bool) {
	if mock == nil || mock.Kind != models.GENERIC || len(mock.Spec.GenericRequests) == 0 {
		return recordedSpec{}, false
	}
	var nc *util.NoiseChecker
	if !exact && len(mock.Noise) > 0 {
		nc = util.NewNoiseChecker(mock.Noise)
	}
	total := 0
	var firstByte byte
	haveFirst := false
	for _, p := range mock.Spec.GenericRequests {
		if len(p.Message) == 0 {
			return recordedSpec{}, false
		}
		if exact && len(p.Message) != 1 {
			return recordedSpec{}, false
		}
		msg := p.Message[0]
		if nc != nil && nc.IsNoisy(msg.Data) {
			return recordedSpec{}, false
		}
		if msg.Type != models.String && msg.Type != binaryPayload {
			return recordedSpec{}, false
		}
		n := recordedPieceLen(p)
		if n < 0 {
			return recordedSpec{}, false
		}
		if !haveFirst && n > 0 {
			b0, ok := recordedPieceFirstByte(msg)
			if !ok {
				return recordedSpec{}, false
			}
			firstByte = b0
			haveFirst = true
		}
		total += n
	}
	if total == 0 || !haveFirst {
		return recordedSpec{}, false
	}
	return recordedSpec{
		pieces:    mock.Spec.GenericRequests,
		totalLen:  total,
		firstByte: firstByte,
	}, true
}

// recordedPieceFirstByte returns the first decoded byte of a non-empty
// recorded payload message without decoding the rest of the payload.
func recordedPieceFirstByte(msg models.OutputBinary) (byte, bool) {
	if msg.Type == models.String {
		if len(msg.Data) == 0 {
			return 0, false
		}
		return msg.Data[0], true
	}
	d := msg.Data
	// Fast path: first 4 non-whitespace base64 bytes decode directly on stack.
	if len(d) >= 4 && d[0] != '\r' && d[0] != '\n' && d[1] != '\r' && d[1] != '\n' && d[2] != '\r' && d[2] != '\n' && d[3] != '\r' && d[3] != '\n' {
		var in [4]byte
		var out [3]byte
		copy(in[:], d[:4])
		n, err := base64.StdEncoding.Decode(out[:], in[:])
		if err != nil || n == 0 {
			return 0, false
		}
		return out[0], true
	}
	dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(d))
	var out [1]byte
	n, err := io.ReadFull(dec, out[:])
	if err != nil || n != 1 {
		return 0, false
	}
	return out[0], true
}

// recordedReader streams the raw bytes of a slice of GenericRequest payloads
// lazily, decoding base64 payloads on demand into caller-provided scratch space.
type recordedReader struct {
	pieces []models.Payload
	idx    int
	strOff int
	b64Dec io.Reader
}

func newRecordedReader(pieces []models.Payload) recordedReader {
	return recordedReader{pieces: pieces}
}

func (r *recordedReader) readSome(dst []byte) (int, error) {
	for r.idx < len(r.pieces) {
		p := r.pieces[r.idx]
		if len(p.Message) == 0 {
			return 0, io.ErrUnexpectedEOF
		}
		msg := p.Message[0]
		if msg.Type == models.String {
			if r.strOff >= len(msg.Data) {
				r.idx++
				r.strOff = 0
				continue
			}
			n := copy(dst, msg.Data[r.strOff:])
			r.strOff += n
			return n, nil
		}
		if r.b64Dec == nil {
			r.b64Dec = base64.NewDecoder(base64.StdEncoding, strings.NewReader(msg.Data))
		}
		n, err := r.b64Dec.Read(dst)
		if n > 0 {
			if err == io.EOF {
				r.idx++
				r.b64Dec = nil
				return n, nil
			}
			return n, err
		}
		if err == io.EOF {
			r.idx++
			r.b64Dec = nil
			continue
		}
		return 0, err
	}
	return 0, io.EOF
}

// matchNext compares the next len(want) bytes from r against want using scratch.
// Returns true iff r yields len(want) bytes equal to want with no decode error.
func (r *recordedReader) matchNext(want, scratch []byte) bool {
	off := 0
	for off < len(want) {
		lim := min(len(want)-off, len(scratch))
		n, err := r.readSome(scratch[:lim])
		if n > 0 {
			if !bytes.Equal(scratch[:n], want[off:off+n]) {
				return false
			}
			off += n
		}
		if err != nil {
			return false
		}
	}
	return true
}

// matchNextBudgeted compares want against the next len(want) bytes of r,
// deducting every byte read from *budget and failing closed when *budget <= 0.
func (r *recordedReader) matchNextBudgeted(want, scratch []byte, budget *int) bool {
	off := 0
	for off < len(want) {
		if *budget <= 0 {
			return false
		}
		lim := min(len(want)-off, len(scratch))
		if lim > *budget {
			lim = *budget
		}
		n, err := r.readSome(scratch[:lim])
		if n > 0 {
			*budget -= n
			if !bytes.Equal(scratch[:n], want[off:off+n]) {
				return false
			}
			off += n
		}
		if err != nil {
			return false
		}
	}
	return true
}

// atEnd reports whether r has no remaining unread bytes and no trailing decode error.
func (r *recordedReader) atEnd(scratch []byte) bool {
	if len(scratch) == 0 {
		var b [1]byte
		scratch = b[:]
	}
	n, err := r.readSome(scratch[:1])
	return n == 0 && err == io.EOF
}

type prefixCandidate struct {
	spec   recordedSpec
	reader recordedReader
}

// prefixTracker tracks, from byte 0 across reads, which recorded requests match
// the live stream as an exact prefix. Every candidate retained in live has
// spec.totalLen > fed (strictly longer than the bytes fed so far). lastEnd
// remembers the largest byte offset <= fed where any recorded request matched
// completely.
type prefixTracker struct {
	specs   []recordedSpec
	live    []prefixCandidate
	fed     int
	lastEnd int
	scratch []byte
}

func newPrefixTrackerFromDb(mockDb integrations.MockMemDb) *prefixTracker {
	if mockDb == nil {
		return &prefixTracker{}
	}
	//nolint:staticcheck // SA1019: the generic parser reads its pool through GetSessionMocks.
	mocks, err := mockDb.GetSessionMocks()
	if err != nil || len(mocks) == 0 {
		return &prefixTracker{}
	}
	exact := integrations.ExactServing(mockDb)
	return newPrefixTracker(mocks, exact)
}

func newPrefixTracker(mocks []*models.Mock, exact bool) *prefixTracker {
	specs := make([]recordedSpec, 0, len(mocks))
	for _, m := range mocks {
		if s, ok := buildRecordedSpec(m, exact); ok {
			specs = append(specs, s)
		}
	}
	return &prefixTracker{specs: specs}
}

// hasShorterMatchingFirstByte reports whether specs contains at least one
// recording strictly shorter than total whose first byte equals b0. A cut at
// 0 < lastEnd < total is impossible unless such a recording exists.
func (t *prefixTracker) hasShorterMatchingFirstByte(total int, b0 byte) bool {
	for _, s := range t.specs {
		if s.totalLen < total && s.firstByte == b0 {
			return true
		}
	}
	return false
}

// Feed advances the prefix tracker by chunk.
func (t *prefixTracker) Feed(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if t.fed == 0 {
		b0 := chunk[0]
		for _, s := range t.specs {
			if s.firstByte == b0 {
				t.live = append(t.live, prefixCandidate{
					spec:   s,
					reader: newRecordedReader(s.pieces),
				})
			}
		}
		if len(t.live) > 0 && t.scratch == nil {
			t.scratch = make([]byte, streamScratchSize)
		}
	}

	nextFed := t.fed + len(chunk)
	if len(t.live) == 0 {
		t.fed = nextFed
		return
	}

	kept := t.live[:0]
	for i := range t.live {
		cand := &t.live[i]
		rem := cand.spec.totalLen - t.fed
		if rem <= len(chunk) {
			// Candidate completes within (or at the end of) this chunk.
			if cand.reader.matchNext(chunk[:rem], t.scratch) && cand.reader.atEnd(t.scratch) {
				if cand.spec.totalLen > t.lastEnd {
					t.lastEnd = cand.spec.totalLen
				}
			}
			// Completed or mismatched: cannot continue strictly past nextFed.
			continue
		}
		if cand.reader.matchNext(chunk, t.scratch) {
			kept = append(kept, *cand)
		}
	}
	t.live = kept
	t.fed = nextFed
}

const (
	// chainCompareBudgetFactor bounds total bytes compared inside
	// isCompleteChain to a small constant times (end - start) so adversarial
	// repetitive inputs (e.g. a long zero run with a 1-byte zero recording and
	// a large near-matching recording) stay strictly O(L) and fail closed to
	// keeping all L bytes.
	chainCompareBudgetFactor = 8
	chainCompareMinBudget    = 4096
)

type chainStats struct {
	pops            int
	bytesCompared   int
	budgetExhausted bool
}

// isCompleteChain reports whether bytes [start:end) of chunks equal a
// concatenation of one or more exact recorded requests in specs. Uses
// memoized reachability over byte offsets and a linear byte-comparison budget
// so overlapping or repetitive mocks cannot cause super-linear work; if the
// budget is exhausted it fails closed (returns false) so the caller keeps L.
func isCompleteChain(chunks [][]byte, start, end int, specs []recordedSpec) bool {
	matched, _ := isCompleteChainWithStats(chunks, start, end, specs)
	return matched
}

func isCompleteChainWithStats(chunks [][]byte, start, end int, specs []recordedSpec) (bool, chainStats) {
	if start >= end || len(specs) == 0 {
		return false, chainStats{}
	}
	var byFirst [256][]int
	for i, s := range specs {
		if s.totalLen > 0 && s.totalLen <= end-start {
			byFirst[s.firstByte] = append(byFirst[s.firstByte], i)
		}
	}

	initialBudget := max(chainCompareMinBudget, chainCompareBudgetFactor*(end-start))
	budget := initialBudget
	visited := make(map[int]struct{}, 16)
	visited[start] = struct{}{}
	stack := []int{start}
	scratch := make([]byte, streamScratchSize)
	var stats chainStats

	for len(stack) > 0 && budget > 0 {
		off := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		stats.pops++

		b0, ok := chunkByteAt(chunks, off)
		if !ok {
			continue
		}
		for _, idx := range byFirst[b0] {
			if budget <= 0 {
				stats.bytesCompared = initialBudget - budget
				stats.budgetExhausted = true
				return false, stats
			}
			spec := specs[idx]
			next := off + spec.totalLen
			if next > end {
				continue
			}
			if _, seen := visited[next]; seen {
				continue
			}
			if matchSpecAt(chunks, off, spec, scratch, &budget) {
				if next == end {
					stats.bytesCompared = initialBudget - budget
					stats.budgetExhausted = budget <= 0
					return true, stats
				}
				visited[next] = struct{}{}
				stack = append(stack, next)
			}
		}
	}
	stats.bytesCompared = initialBudget - budget
	stats.budgetExhausted = budget <= 0
	return false, stats
}

// matchSpecAt reports whether chunks[off : off+spec.totalLen] equals spec's
// recorded bytes, streaming lazily with scratch and charging every compared
// byte against *budget.
func matchSpecAt(chunks [][]byte, off int, spec recordedSpec, scratch []byte, budget *int) bool {
	ci, co := locateChunkOffset(chunks, off)
	if ci < 0 {
		return false
	}
	r := newRecordedReader(spec.pieces)
	rem := spec.totalLen
	for rem > 0 {
		if *budget <= 0 {
			return false
		}
		if ci >= len(chunks) {
			return false
		}
		avail := chunks[ci][co:]
		if len(avail) == 0 {
			ci++
			co = 0
			continue
		}
		n := min(rem, len(avail))
		if !r.matchNextBudgeted(avail[:n], scratch, budget) {
			return false
		}
		rem -= n
		co += n
		if co >= len(chunks[ci]) {
			ci++
			co = 0
		}
	}
	return r.atEnd(scratch)
}

func totalBytes(chunks [][]byte) int {
	n := 0
	for _, c := range chunks {
		n += len(c)
	}
	return n
}

func locateChunkOffset(chunks [][]byte, off int) (chunkIdx, innerOff int) {
	if off < 0 {
		return -1, 0
	}
	rem := off
	for i, c := range chunks {
		if rem < len(c) {
			return i, rem
		}
		rem -= len(c)
	}
	return -1, 0
}

func chunkByteAt(chunks [][]byte, off int) (byte, bool) {
	ci, co := locateChunkOffset(chunks, off)
	if ci < 0 {
		return 0, false
	}
	return chunks[ci][co], true
}

// cutChunks splits chunks at byte offset cut (0 < cut < totalBytes(chunks)),
// returning head ([0:cut)), tail ([cut:total)), and tailTimes parallel to tail
// (with tailTimes[0] equal to the arrival timestamp of the chunk holding byte cut).
// Only a mid-chunk tail slice (at most one read chunk) is copied to prevent aliasing.
func cutChunks(chunks [][]byte, times []time.Time, cut int) (head [][]byte, tail [][]byte, tailTimes []time.Time) {
	rem := cut
	for i, c := range chunks {
		if rem == 0 {
			tail = append(tail, chunks[i:]...)
			if len(times) == len(chunks) {
				tailTimes = append(tailTimes, times[i:]...)
			}
			return head, tail, tailTimes
		}
		if rem >= len(c) {
			head = append(head, c)
			rem -= len(c)
			continue
		}
		// cut falls strictly inside chunk i at byte rem.
		head = append(head, c[:rem:rem])
		part := make([]byte, len(c)-rem)
		copy(part, c[rem:])
		tail = make([][]byte, 0, 1+len(chunks)-(i+1))
		tail = append(tail, part)
		tail = append(tail, chunks[i+1:]...)
		if len(times) == len(chunks) {
			tailTimes = make([]time.Time, 0, len(tail))
			tailTimes = append(tailTimes, times[i:]...)
		}
		return head, tail, tailTimes
	}
	return head, nil, nil
}
