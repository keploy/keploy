package generic

import (
	"bytes"
	"context"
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
	pieces      []models.Payload
	pieceMasked []bool
	totalLen    int
	firstByte   byte
	firstMasked bool
	firstBinary bool
}

func (s recordedSpec) firstByteMatches(b byte) bool {
	if !s.firstMasked {
		return s.firstByte == b
	}
	if s.firstBinary {
		return true
	}
	return sameMaskedByte(s.firstByte, b)
}

// buildRecordedSpec builds a recordedSpec for mock if its request has a known,
// non-empty byte sequence. Under exact matching, masked pieces listed in
// mock.Noise are tracked by length and shape (matching findExactMatch); without
// exact matching noisy mocks remain excluded so framing fails closed.
func buildRecordedSpec(mock *models.Mock, exact bool) (recordedSpec, bool) {
	if mock == nil || mock.Kind != models.GENERIC || len(mock.Spec.GenericRequests) == 0 {
		return recordedSpec{}, false
	}
	var nc *util.NoiseChecker
	if genericMockHasRequestMask(mock) && len(mock.Noise) > 0 {
		nc = util.NewNoiseChecker(mock.Noise)
	}
	total := 0
	var firstByte byte
	haveFirst := false
	firstMasked := false
	firstBinary := false
	var pieceMasked []bool
	for i, p := range mock.Spec.GenericRequests {
		if len(p.Message) == 0 {
			return recordedSpec{}, false
		}
		if exact && len(p.Message) != 1 {
			return recordedSpec{}, false
		}
		msg := p.Message[0]
		noisy := nc != nil && nc.IsNoisy(msg.Data)
		if noisy {
			if !exact {
				return recordedSpec{}, false
			}
			if pieceMasked == nil {
				pieceMasked = make([]bool, len(mock.Spec.GenericRequests))
			}
			pieceMasked[i] = true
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
			firstMasked = noisy
			firstBinary = msg.Type == binaryPayload
		}
		total += n
	}
	if total == 0 || !haveFirst {
		return recordedSpec{}, false
	}
	return recordedSpec{
		pieces:      mock.Spec.GenericRequests,
		pieceMasked: pieceMasked,
		totalLen:    total,
		firstByte:   firstByte,
		firstMasked: firstMasked,
		firstBinary: firstBinary,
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
	pieces      []models.Payload
	pieceMasked []bool
	idx         int
	strOff      int
	b64Dec      io.Reader
}

func newRecordedReader(pieces []models.Payload) recordedReader {
	return recordedReader{pieces: pieces}
}

func newMaskedRecordedReader(pieces []models.Payload, pieceMasked []bool) recordedReader {
	return recordedReader{pieces: pieces, pieceMasked: pieceMasked}
}

func (r *recordedReader) readSomeWithFlags(dst []byte) (int, bool, bool, error) {
	for r.idx < len(r.pieces) {
		p := r.pieces[r.idx]
		if len(p.Message) == 0 {
			return 0, false, false, io.ErrUnexpectedEOF
		}
		msg := p.Message[0]
		masked := r.pieceMasked != nil && r.pieceMasked[r.idx]
		binary := msg.Type == binaryPayload
		if msg.Type == models.String {
			if r.strOff >= len(msg.Data) {
				r.idx++
				r.strOff = 0
				continue
			}
			n := copy(dst, msg.Data[r.strOff:])
			r.strOff += n
			return n, masked, false, nil
		}
		if r.b64Dec == nil {
			r.b64Dec = base64.NewDecoder(base64.StdEncoding, strings.NewReader(msg.Data))
		}
		n, err := r.b64Dec.Read(dst)
		if n > 0 {
			if err == io.EOF {
				r.idx++
				r.b64Dec = nil
				return n, masked, binary, nil
			}
			return n, masked, binary, err
		}
		if err == io.EOF {
			r.idx++
			r.b64Dec = nil
			continue
		}
		return 0, masked, binary, err
	}
	return 0, false, false, io.EOF
}

// matchNext compares the next len(want) bytes from r against want using scratch.
// Returns true iff r yields len(want) bytes matching want (byte-for-byte on
// non-masked pieces, length/shape on masked pieces) with no decode error.
func (r *recordedReader) matchNext(want, scratch []byte) bool {
	off := 0
	for off < len(want) {
		lim := min(len(want)-off, len(scratch))
		n, masked, binary, err := r.readSomeWithFlags(scratch[:lim])
		if n > 0 {
			if masked {
				if !maskedBytesMatch(scratch[:n], want[off:off+n], binary) {
					return false
				}
			} else if !bytes.Equal(scratch[:n], want[off:off+n]) {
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
		n, masked, binary, err := r.readSomeWithFlags(scratch[:lim])
		if n > 0 {
			*budget -= n
			if masked {
				if !maskedBytesMatch(scratch[:n], want[off:off+n], binary) {
					return false
				}
			} else if !bytes.Equal(scratch[:n], want[off:off+n]) {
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
	n, _, _, err := r.readSomeWithFlags(scratch[:1])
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
	return newPrefixTrackerFromMode(mockDb, resolveGenericCallMode(mockDb))
}

func newPrefixTrackerFromMode(mockDb integrations.MockMemDb, mode genericCallMode) *prefixTracker {
	if mockDb == nil {
		return &prefixTracker{}
	}
	if mode.useOutsidePool {
		snap := mode.outsideSnap
		if snap == nil {
			snap, _, _ = getGenericOutsideSnapshot(mockDb)
		}
		specs := snap.getPrefixSpecs()
		if len(specs) == 0 {
			return &prefixTracker{}
		}
		return &prefixTracker{specs: specs}
	}
	if mode.exact && !mode.outside && !integrations.OutsideTestView(mockDb) && genericStoreViewKept(mockDb) && !outsideRuleABypassFastPathForTest.Load() {
		if gen, hasGen := integrations.StagingGenerationOf(mockDb, models.GENERIC); hasGen && gen != 0 && integrations.KeptGeneration(gen) {
			if echo, _, snapScopeKey, _ := getGenericDynamicEcho(mockDb); echo != nil {
				if snap, err := echo.getOrBuildStagedSnapshot(context.Background(), mockDb, snapScopeKey, gen); err == nil && snap != nil {
					specs := snap.getPrefixSpecsExact()
					if len(specs) == 0 {
						return &prefixTracker{}
					}
					return &prefixTracker{specs: specs}
				}
			}
		}
	}
	var mocks []*models.Mock
	var err error
	//nolint:staticcheck // SA1019: the generic parser reads its pool through GetSessionMocks.
	mocks, err = mockDb.GetSessionMocks()
	if err != nil {
		return &prefixTracker{}
	}
	if len(mocks) == 0 {
		return &prefixTracker{}
	}
	return newPrefixTracker(mocks, mode.exact)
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
		if s.totalLen < total && s.firstByteMatches(b0) {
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
			if s.firstByteMatches(b0) {
				t.live = append(t.live, prefixCandidate{
					spec:   s,
					reader: newMaskedRecordedReader(s.pieces, s.pieceMasked),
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

// isCompleteChain reports whether bytes [start:end) of chunks equal a
// concatenation of one or more exact recorded requests in specs. Uses
// memoized reachability over byte offsets and a linear byte-comparison budget
// so overlapping or repetitive mocks cannot cause super-linear work; if the
// budget is exhausted it fails closed (returns false) so the caller keeps L.
func isCompleteChain(chunks [][]byte, start, end int, specs []recordedSpec) bool {
	if start >= end || len(specs) == 0 {
		return false
	}
	var byFirst [256][]int
	for i, s := range specs {
		if s.totalLen > 0 && s.totalLen <= end-start {
			if !s.firstMasked {
				byFirst[s.firstByte] = append(byFirst[s.firstByte], i)
				continue
			}
			for b := 0; b < 256; b++ {
				if s.firstByteMatches(byte(b)) {
					byFirst[b] = append(byFirst[b], i)
				}
			}
		}
	}

	budget := max(chainCompareMinBudget, chainCompareBudgetFactor*(end-start))
	visited := make(map[int]struct{}, 16)
	visited[start] = struct{}{}
	stack := []int{start}
	scratch := make([]byte, streamScratchSize)

	for len(stack) > 0 && budget > 0 {
		off := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		b0, ok := chunkByteAt(chunks, off)
		if !ok {
			continue
		}
		for _, idx := range byFirst[b0] {
			if budget <= 0 {
				return false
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
					return true
				}
				visited[next] = struct{}{}
				stack = append(stack, next)
			}
		}
	}
	return false
}

// matchSpecAt reports whether chunks[off: off+spec.totalLen] equals spec's
// recorded bytes, streaming lazily with scratch and charging every compared
// byte against *budget.
func matchSpecAt(chunks [][]byte, off int, spec recordedSpec, scratch []byte, budget *int) bool {
	ci, co := locateChunkOffset(chunks, off)
	if ci < 0 {
		return false
	}
	r := newMaskedRecordedReader(spec.pieces, spec.pieceMasked)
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
