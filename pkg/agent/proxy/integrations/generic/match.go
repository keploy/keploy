package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
)

// Binary match Jaccard shingle similarity floors used by findBinaryMatch for
// filtered (per-test) and unfiltered (session) generic mocks. Shared between
// fuzzyMatch and decodeGeneric's framing extension check so both apply the
// exact same plain-Jaccard whole-match rule without length weighting.
const (
	filteredBinaryMatchThreshold   = 0.9
	unfilteredBinaryMatchThreshold = 0.4
)

func binaryMatchThreshold(m *models.Mock) float64 {
	if m.TestModeInfo.IsFiltered {
		return filteredBinaryMatchThreshold
	}
	return unfilteredBinaryMatchThreshold
}

// maxSketchShingles bounds the in-memory Bottom-K shingle sketch used when
// streaming a recorded Generic mock for binary-match evaluation without
// allocating a decoded payload buffer. Up to 512 distinct shingles are tracked
// exactly (bit-for-bit identical to util.JaccardSimilarity on small payloads);
// larger payloads stay O(K) in memory (~16 KiB) and allow mathematically exact
// early termination when the upper bound on full-mock Jaccard drops <= threshold.
const maxSketchShingles = 512

func mix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

type shingleSketch struct {
	k    int
	mask uint64
	seen int
	win  uint64
	buf  []uint64
	maxH uint64
	full bool
}

func newShingleSketch(k int) *shingleSketch {
	var mask uint64
	if k >= 8 {
		mask = ^uint64(0)
	} else {
		mask = (uint64(1) << (k * 8)) - 1
	}
	return &shingleSketch{
		k:    k,
		mask: mask,
		buf:  make([]uint64, 0, maxSketchShingles*2),
		maxH: math.MaxUint64,
	}
}

func (s *shingleSketch) reset() {
	s.buf = s.buf[:0]
	s.maxH = math.MaxUint64
	s.full = false
	s.seen = 0
	s.win = 0
}

func (s *shingleSketch) compact() {
	if len(s.buf) <= 1 {
		return
	}
	slices.Sort(s.buf)
	n := 0
	for _, v := range s.buf {
		if n == 0 || v != s.buf[n-1] {
			s.buf[n] = v
			n++
		}
	}
	if n > maxSketchShingles {
		s.full = true
		n = maxSketchShingles
		s.maxH = s.buf[n-1]
	}
	s.buf = s.buf[:n]
}

func (s *shingleSketch) write(p []byte) {
	win := s.win
	seen := s.seen
	k := s.k
	mask := s.mask
	full := s.full
	maxH := s.maxH
	buf := s.buf
	const capLimit = maxSketchShingles * 2
	for _, b := range p {
		win = (win << 8) | uint64(b)
		seen++
		if seen < k {
			continue
		}
		h := mix64(win & mask)
		if full && h >= maxH {
			continue
		}
		buf = append(buf, h)
		if len(buf) == capLimit {
			s.buf = buf
			s.full = full
			s.maxH = maxH
			s.compact()
			buf = s.buf
			full = s.full
			maxH = s.maxH
		}
	}
	s.win = win
	s.seen = seen
	s.buf = buf
	s.full = full
	s.maxH = maxH
}

func sketchJaccard(a, b *shingleSketch) float64 {
	a.compact()
	b.compact()
	if len(a.buf) == 0 || len(b.buf) == 0 {
		return 0
	}
	limit := min(a.maxH, b.maxH)
	sa, sb := a.buf, b.buf
	i, j := 0, 0
	inter, union := 0, 0
	for i < len(sa) && sa[i] <= limit && j < len(sb) && sb[j] <= limit {
		if sa[i] == sb[j] {
			inter++
			union++
			i++
			j++
		} else if sa[i] < sb[j] {
			union++
			i++
		} else {
			union++
			j++
		}
	}
	for i < len(sa) && sa[i] <= limit {
		union++
		i++
	}
	for j < len(sb) && sb[j] <= limit {
		union++
		j++
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// sketchMaxPossibleJaccard returns an exact upper bound on
// sketchJaccard(live, mFull) given only a prefix sketch mPrefix of mFull.
// Requires live to have been compacted. Once mPrefix has filled
// maxSketchShingles hashes with mPrefix.maxH <= live.maxH, any extension
// mFull satisfies mFull.maxH <= mPrefix.maxH <= live.maxH, so every hash in
// (live ∩ mFull) <= mFull.maxH lies in live.buf <= mPrefix.maxH while
// union >= maxSketchShingles, proving sketchJaccard(live, mFull) <= inLive/K.
func sketchMaxPossibleJaccard(live, mPrefix *shingleSketch) float64 {
	mPrefix.compact()
	if !mPrefix.full || mPrefix.maxH > live.maxH {
		return 1.0
	}
	inLive, found := slices.BinarySearch(live.buf, mPrefix.maxH)
	if found {
		inLive++
	}
	return float64(inLive) / float64(maxSketchShingles)
}

// streamGenericMockBytes streams a recorded Generic mock's decoded request
// bytes in stack-sized chunks without allocating a full decoded payload buffer.
// When binaryOnly is true, it matches bytesSimilarity/findBinaryMatch semantics
// (skips models.String payloads and noisy messages). When limit >= 0, streaming
// stops once limit bytes have been emitted. Returning false from fn stops early.
func streamGenericMockBytes(m *models.Mock, binaryOnly bool, limit int64, fn func(chunk []byte) bool) {
	streamGenericMockBytesFrom(m, binaryOnly, 0, limit, fn)
}

func streamGenericMockBytesFrom(m *models.Mock, binaryOnly bool, startOff, limit int64, fn func(chunk []byte) bool) {
	recorded := m.Spec.GenericRequests
	for _, p := range recorded {
		if len(p.Message) == 0 {
			return
		}
	}
	var nc *util.NoiseChecker
	if binaryOnly && len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	var strBuf [4096]byte
	var b64In [4096]byte
	var decBuf [3072]byte
	var skipped int64
	var emitted int64
	emit := func(b []byte) bool {
		if len(b) == 0 {
			return true
		}
		if limit >= 0 {
			rem := limit - emitted
			if rem <= 0 {
				return false
			}
			if int64(len(b)) > rem {
				b = b[:rem]
			}
		}
		emitted += int64(len(b))
		return fn(b)
	}
	for _, p := range recorded {
		msg := p.Message[0]
		if msg.Type == models.String {
			if binaryOnly {
				continue
			}
			pLen := int64(len(msg.Data))
			if skipped+pLen <= startOff {
				skipped += pLen
				continue
			}
			off := 0
			if skipped < startOff {
				off = int(startOff - skipped)
				skipped = startOff
			}
			for off < len(msg.Data) {
				n := copy(strBuf[:], msg.Data[off:])
				off += n
				if !emit(strBuf[:n]) {
					return
				}
				if limit >= 0 && emitted >= limit {
					return
				}
			}
			continue
		}
		data := msg.Data
		if nc != nil && nc.IsNoisy(data) {
			continue
		}
		if len(data) == 0 || len(data)%4 != 0 {
			continue
		}
		pLen := int64(recordedPieceLen(p))
		if pLen <= 0 {
			continue
		}
		if skipped+pLen <= startOff {
			skipped += pLen
			continue
		}
		off := 0
		trim := 0
		if skipped < startOff {
			inPiece := startOff - skipped
			off = int((inPiece / 3) * 4)
			trim = int(inPiece % 3)
			skipped = startOff
		}
		for off < len(data) {
			take := min(len(b64In), len(data)-off)
			copy(b64In[:take], data[off:off+take])
			off += take
			dn, err := base64.StdEncoding.Decode(decBuf[:], b64In[:take])
			if err != nil {
				break
			}
			out := decBuf[:dn]
			if trim > 0 {
				if trim >= len(out) {
					trim -= len(out)
					continue
				}
				out = out[trim:]
				trim = 0
			}
			if !emit(out) {
				return
			}
			if limit >= 0 && emitted >= limit {
				return
			}
		}
	}
}

func mockHasBinaryRequest(m *models.Mock) bool {
	if len(m.Spec.GenericRequests) == 0 {
		return false
	}
	hasBin := false
	for _, p := range m.Spec.GenericRequests {
		if len(p.Message) == 0 {
			return false
		}
		if p.Message[0].Type != models.String {
			hasBin = true
		}
	}
	return hasBin
}

// evaluateBinaryMatchWholeAndPrefix scores mock m against liveSketch using
// findBinaryMatch's exact plain-Jaccard semantics and binaryMatchThreshold(m)
// (0.9 filtered, 0.4 unfiltered, zero length weighting). Streaming stops early
// as soon as any needed prefix similarity at totalRead bytes has been captured
// and sketchMaxPossibleJaccard proves the full mock cannot exceed threshold.
func evaluateBinaryMatchWholeAndPrefix(
	m *models.Mock,
	liveSketch *shingleSketch,
	mSketch *shingleSketch,
	totalRead int64,
	needPrefix bool,
) (matchedWhole bool, wholeSim float64, prefixSim float64) {
	threshold := binaryMatchThreshold(m)
	mSketch.reset()
	var streamed int64
	prefixChecked := !needPrefix
	earlyStopped := false
	streamGenericMockBytes(m, true, -1, func(chunk []byte) bool {
		if !prefixChecked && streamed+int64(len(chunk)) >= totalRead {
			need := int(totalRead - streamed)
			if need > 0 {
				mSketch.write(chunk[:need])
			}
			prefixSim = sketchJaccard(liveSketch, mSketch)
			prefixChecked = true
			if need < len(chunk) {
				mSketch.write(chunk[need:])
			}
		} else {
			mSketch.write(chunk)
		}
		streamed += int64(len(chunk))
		if prefixChecked && sketchMaxPossibleJaccard(liveSketch, mSketch) <= threshold {
			earlyStopped = true
			return false
		}
		return true
	})
	if earlyStopped {
		return false, 0, prefixSim
	}
	wholeSim = sketchJaccard(liveSketch, mSketch)
	return wholeSim > threshold, wholeSim, prefixSim
}

// fuzzyMatch performs a fuzzy matching algorithm to find the best matching mock for the given request.
// It takes a context, a request buffer, and a mock database as input parameters.
// The function iterates over the mocks in the database and applies the fuzzy matching algorithm to find the best match.
// If a match is found, it returns the corresponding response mock and a boolean value indicating success.
// If no match is found, it returns false and a nil response.
// If an error occurs during the matching process, it returns an error.
//
// What it consumes is told to the learn step as served in this connection's
// request (integrations.ServingIn), so a request aloft on another connection
// that reads no recording leaves this one's serve in its order, and with
// what the serve gave the application (stateServed).
//
// Under exact serving (the proven switch) a recording answers only the
// exchange it recorded: one whose every request buffer is the recorded one,
// byte for byte, a buffer the obfuscator redacted included (findExactMatch).
// The closest recording is never served for an exchange that changed, at
// either similarity: that is a miss, which the replay reports as
// keploy/unmocked_call. Exact serving is read at each attempt, as it begins
// and ends with tests. Without it the match is as before.
// allowedMockSet restricts fuzzyMatchAllowed to the set of recorded mocks
// whose prefix justified extending a request's read window past quietWindow.
// Matching checks pointer identity and non-empty mock Name so wrapped stores
// that return copies still preserve the exact justifying set.
type allowedMockSet struct {
	ptrs           map[*models.Mock]struct{}
	names          map[string]struct{}
	fuzzyWithinLen bool
	maxFuzzyLen    int64
}

// recordedRequestLen returns the total decoded byte length of m's recorded
// GenericRequests without allocating decoded payload buffers, reusing
// recordedPieceLen. Returns (0, false) if m has no valid request payloads.
func recordedRequestLen(m *models.Mock) (int64, bool) {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return 0, false
	}
	var total int64
	for _, p := range m.Spec.GenericRequests {
		n := recordedPieceLen(p)
		if n < 0 {
			return 0, false
		}
		total += int64(n)
	}
	return total, total > 0
}

// canFuzzyMatchAllowed reports whether fuzzy (binary-shingle) matching is
// permitted for a request of reqBytes under allowed. Once a request's read
// window has been extended past quietWindow (fuzzyWithinLen == true), fuzzy
// matching is permitted ONLY while reqBytes does not exceed the shortest
// justifying recording's length (maxFuzzyLen); past that length, only an exact
// match may answer so a merged pipelined request cannot fall through to a
// longer prefix-sharing recording.
func canFuzzyMatchAllowed(allowed *allowedMockSet, reqBytes int64) bool {
	if allowed == nil || !allowed.fuzzyWithinLen {
		return true
	}
	return allowed.maxFuzzyLen > 0 && reqBytes <= allowed.maxFuzzyLen
}

func minRecordedLen(mocks []*models.Mock) int64 {
	var minLen int64
	for _, m := range mocks {
		if m == nil {
			continue
		}
		n, ok := recordedRequestLen(m)
		if !ok {
			return 0
		}
		if minLen == 0 || n < minLen {
			minLen = n
		}
	}
	return minLen
}

func newAllowedMockSet(mocks []*models.Mock) *allowedMockSet {
	s := &allowedMockSet{
		ptrs:        make(map[*models.Mock]struct{}, len(mocks)),
		names:       make(map[string]struct{}, len(mocks)),
		maxFuzzyLen: minRecordedLen(mocks),
	}
	for _, m := range mocks {
		if m == nil {
			continue
		}
		s.ptrs[m] = struct{}{}
		if m.Name != "" {
			s.names[m.Name] = struct{}{}
		}
	}
	return s
}

func (a *allowedMockSet) contains(m *models.Mock) bool {
	if a == nil {
		return true
	}
	if _, ok := a.ptrs[m]; ok {
		return true
	}
	if m.Name != "" {
		_, ok := a.names[m.Name]
		return ok
	}
	return false
}

func (a *allowedMockSet) intersect(mocks []*models.Mock) bool {
	nextPtrs := make(map[*models.Mock]struct{}, len(mocks))
	nextNames := make(map[string]struct{}, len(mocks))
	var kept []*models.Mock
	for _, m := range mocks {
		if m == nil || !a.contains(m) {
			continue
		}
		nextPtrs[m] = struct{}{}
		if m.Name != "" {
			nextNames[m.Name] = struct{}{}
		}
		kept = append(kept, m)
	}
	if len(nextPtrs) == 0 {
		return false
	}
	a.ptrs = nextPtrs
	a.names = nextNames
	nextMin := minRecordedLen(kept)
	if nextMin == 0 || nextMin < a.maxFuzzyLen {
		a.maxFuzzyLen = nextMin
	}
	return true
}

func fuzzyMatch(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb) (bool, []models.Payload, error) {
	return fuzzyMatchAllowed(ctx, logger, reqBuff, mockDb, nil)
}

func fuzzyMatchAllowed(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb, allowed *allowedMockSet) (bool, []models.Payload, error) {
	serving := integrations.ServingIn(ctx, mockDb)
	for {
		select {
		case <-ctx.Done():
			return false, nil, ctx.Err()
		default:
			mocks, err := mockDb.GetSessionMocks()
			if err != nil {
				return false, nil, fmt.Errorf("error while getting session mocks: %w", err)
			}

			var filteredMocks []*models.Mock
			var unfilteredMocks []*models.Mock

			for _, mock := range mocks {
				if mock.Kind != "Generic" {
					continue
				}
				if allowed != nil && !allowed.contains(mock) {
					continue
				}
				if mock.TestModeInfo.IsFiltered {
					filteredMocks = append(filteredMocks, mock)
				} else {
					unfilteredMocks = append(unfilteredMocks, mock)
				}
			}

			logger.Debug("List of mocks in the database", zap.Int("Filtered Mocks", len(filteredMocks)), zap.Int("Unfiltered Mocks", len(unfilteredMocks)))
			for i, mock := range filteredMocks {
				logger.Debug("Filtered Mocks", zap.String(fmt.Sprintf("Mock[%d]", i), mock.Name), zap.Int64("sortOrder", mock.TestModeInfo.SortOrder))
			}
			for i, mock := range unfilteredMocks {
				logger.Debug("Unfiltered Mocks", zap.String(fmt.Sprintf("Mock[%d]", i), mock.Name), zap.Int64("sortOrder", mock.TestModeInfo.SortOrder))
			}

			exact := integrations.ExactServing(mockDb)
			var reqBytes int64
			for _, b := range reqBuff {
				reqBytes += int64(len(b))
			}

			var matchedMock *models.Mock
			if index := findExactMatch(filteredMocks, reqBuff, exact); index != -1 {
				matchedMock = filteredMocks[index]
			} else if !exact && canFuzzyMatchAllowed(allowed, reqBytes) {
				if index := findBinaryMatch(filteredMocks, reqBuff, filteredBinaryMatchThreshold); index != -1 {
					matchedMock = filteredMocks[index]
				}
			}

			// Concurrency note for both branches below: see HTTP's
			// updateMock — matchedMock points into the shared mock pool, so we
			// mutate a fresh copy rather than the pool pointer and pass the
			// copy to UpdateUnFilteredMock.
			if matchedMock != nil {
				responseMock := make([]models.Payload, len(matchedMock.Spec.GenericResponses))
				copy(responseMock, matchedMock.Spec.GenericResponses)
				updatedMock := *matchedMock
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				isUpdated := serving.UpdateUnFilteredMock(matchedMock, &updatedMock)
				if !isUpdated {
					continue
				}
				stateServed(ctx, matchedMock, reqBuff)
				logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
				return true, responseMock, nil
			}

			if index := findExactMatch(unfilteredMocks, reqBuff, exact); index != -1 {
				matchedMock = unfilteredMocks[index]
			} else if !exact && canFuzzyMatchAllowed(allowed, reqBytes) {
				if index := findBinaryMatch(unfilteredMocks, reqBuff, unfilteredBinaryMatchThreshold); index != -1 {
					matchedMock = unfilteredMocks[index]
				}
			}
			if matchedMock != nil {
				responseMock := make([]models.Payload, len(matchedMock.Spec.GenericResponses))
				copy(responseMock, matchedMock.Spec.GenericResponses)
				updatedMock := *matchedMock
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				isUpdated := serving.UpdateUnFilteredMock(matchedMock, &updatedMock)
				if !isUpdated {
					continue
				}
				stateServed(ctx, matchedMock, reqBuff)
				logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
				return true, responseMock, nil
			}
			return false, nil, nil
		}
	}
}

// extraCall tells, for an exchange no mock answered under exact serving (the
// proven switch), whether it is one exchange more than the open test
// recorded: one its own mocks already answered, matched as exact serving
// matches the pool (fuzzyMatch): exactly. An exchange merely like one the
// test answered is a changed exchange, not one more. It returns how many
// times the test recorded that exchange, 0 when it is not one or exact
// serving is off, and -1 when the exchange's view moved (answeredExchanges):
// its miss and the test's answered list may be of two views, so it is told
// neither one exchange more than recorded nor not one, which would name an
// exchange made elsewhere for it; it misses plainly.
func extraCall(reqBuffs [][]byte, mockDb integrations.MockMemDb) int {
	answered, oneView := answeredExchanges(mockDb)
	if !oneView {
		return -1
	}
	if len(answered) == 0 {
		return 0
	}
	idx := findExactMatch(answered, reqBuffs, true)
	if idx == -1 {
		return 0
	}
	n := 0
	for _, mk := range answered {
		if sameRequests(mk.Spec.GenericRequests, answered[idx].Spec.GenericRequests) {
			n++
		}
	}
	return max(n, 1)
}

// answeredExchanges are, under exact serving (the proven switch), the open
// test's Generic mocks that have answered, in the order they did: in no read
// any more, each answers once. None when exact serving is off. oneView is
// false, and they are none, when the exchange's view moved
// (integrations.ConsumedInCallView): they may be of another view than its
// miss.
func answeredExchanges(mockDb integrations.MockMemDb) (answered []*models.Mock, oneView bool) {
	consumed, oneView := integrations.ConsumedInCallView(mockDb)
	for _, mk := range consumed {
		if mk.Kind == models.GENERIC {
			answered = append(answered, mk)
		}
	}
	return answered, oneView
}

// sameRequests reports whether two recorded exchanges sent the same bytes.
func sameRequests(a, b []models.Payload) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i].Message) != len(b[i].Message) {
			return false
		}
		for j := range a[i].Message {
			if a[i].Message[j] != b[i].Message[j] {
				return false
			}
		}
	}
	return true
}

// buildGenericMismatchReport builds the universal mock-miss report for the
// generic (opaque TCP) parser. Field-level diffs are impossible for unparsed
// wire bytes, so the report carries the closest candidate by Jaccard
// similarity with its score — enough for the user to tell "nothing remotely
// similar was recorded" (re-record) apart from "a near-miss exists"
// (protocol drift, likely needs re-record of just this dependency).
//
// answered are, under exact serving, the open test's exchanges that already
// answered (answeredExchanges), which no read shows any more: compared after
// the pool's, so a test's changed exchange is still told how close it is to
// the one it recorded. They are only compared, never served. The caller
// passes none for an extra call.
func buildGenericMismatchReport(ctx context.Context, reqBuffs [][]byte, mockDb integrations.MockMemDb, answered []*models.Mock) *models.MockMismatchReport {
	summary := fmt.Sprintf("opaque TCP exchange (%d request buffer(s), first %d bytes)", len(reqBuffs), func() int {
		if len(reqBuffs) == 0 {
			return 0
		}
		return len(reqBuffs[0])
	}())

	mocks, err := mockDb.GetSessionMocks()
	if err != nil || ctx.Err() != nil {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
	}
	var genericMocks []*models.Mock
	for _, m := range mocks {
		if m.Kind == "Generic" {
			genericMocks = append(genericMocks, m)
		}
	}
	genericMocks = append(genericMocks, answered...)
	if len(genericMocks) == 0 {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).
			WithPhase(models.MatchPhaseNoMocks, 0).Build()
	}

	// The request's bytes are compared with each recording's, wherever reads
	// cut either (findBinaryMatch).
	req := newSentRequest(reqBuffs)
	bestIdx, bestSim := -1, -1.0
	for idx, mock := range genericMocks {
		var recorded []byte
		comparable := len(mock.Spec.GenericRequests) > 0
		for _, p := range mock.Spec.GenericRequests {
			if len(p.Message) == 0 {
				comparable = false
				break
			}
			msg := p.Message[0]
			// The recorder stores ASCII payloads verbatim (Type String) and
			// binary payloads base64-encoded — decode per the recorded type,
			// otherwise the similarity is computed against nil bytes and the
			// closest-candidate ranking degrades to noise.
			if msg.Type == models.String {
				recorded = append(recorded, msg.Data...)
				continue
			}
			decoded, err := util.DecodeBase64(msg.Data)
			if err != nil {
				comparable = false
				break
			}
			recorded = append(recorded, decoded...)
		}
		if !comparable {
			continue
		}
		if sim := fuzzyCheck(recorded, req.bytes()); sim > bestSim {
			bestSim = sim
			bestIdx = idx
		}
	}

	b := mismatch.NewReport(mismatch.ProtocolGeneric, summary).
		WithPhase(models.MatchPhaseExhausted, len(genericMocks))
	if bestIdx >= 0 {
		// Under exact serving no similarity serves (fuzzyMatch): the
		// thresholds would tell a near-miss it should have been answered.
		served := "thresholds: 0.9 per-test, 0.4 session"
		if integrations.ExactServing(mockDb) {
			served = "exact serving answers only an identical exchange"
		}
		b = b.WithClosest(genericMocks[bestIdx].Name, nil).
			WithDiff(fmt.Sprintf("closest recorded exchange %q has Jaccard similarity %.2f (%s)", genericMocks[bestIdx].Name, bestSim, served))
	} else {
		b = b.WithDiff("no recorded exchange's request could be read to compare")
	}
	return b.Build()
}

// findBinaryMatch returns the index of the recording most like the request,
// over mxSim, or -1. The request's bytes are compared with the recording's
// (bytesSimilarity), wherever reads cut either: a read returns what has
// arrived, the recorder's as this replay's, so the same request comes in
// other pieces when it arrives at another pace or the parser is held, and
// it is still the same bytes. A recording with a noisy (obfuscated) piece
// is also compared piece by piece, that piece skipped, when the request's
// pieces line up with its own (pieceSimilarity), as it was before: only
// there are the live bytes in the redacted piece's place known. The closer
// of the two is its similarity.
func findBinaryMatch(tcsMocks []*models.Mock, reqBuffs [][]byte, mxSim float64) int {
	mxIdx := -1
	req := newSentRequest(reqBuffs)
	var old [][]byte
	for idx, mock := range tcsMocks {
		recorded := mock.Spec.GenericRequests
		nc := util.NewNoiseChecker(mock.Noise)
		sim, noisy := bytesSimilarity(recorded, nc, req)
		if noisy {
			if pieces := similarPieces(recorded, reqBuffs, &old); pieces != nil {
				if s := pieceSimilarity(recorded, nc, pieces); s > sim {
					sim = s
				}
			}
		}
		if sim > mxSim {
			mxSim = sim
			mxIdx = idx
		}
	}
	return mxIdx
}

// bytesSimilarity is the similarity of the request's bytes with recorded's
// joined, its noisy (obfuscated) pieces left out: 0 when every piece is
// noisy, as no bytes are like any. noisy reports whether a piece is noisy.
// A recording a piece of which holds no message is compared with nothing:
// 0, and not noisy, so it is not compared piece by piece either.
func bytesSimilarity(recorded []models.Payload, nc *util.NoiseChecker, req *sentRequest) (sim float64, noisy bool) {
	var joined []byte
	for _, p := range recorded {
		if len(p.Message) == 0 {
			return 0, false
		}
		mockData := p.Message[0].Data
		if nc.IsNoisy(mockData) {
			noisy = true
			continue
		}
		encoded, _ := util.DecodeBase64(mockData)
		joined = append(joined, encoded...)
	}
	return fuzzyCheck(joined, req.bytes()), noisy
}

// pieceSimilarity is the average similarity of each of pieces with the
// recorded piece at its index, a noisy (obfuscated) recorded piece skipped.
// Every piece noisy, it is neutral (1.0), so the mock remains matchable:
// schema/length already matched.
func pieceSimilarity(recorded []models.Payload, nc *util.NoiseChecker, pieces [][]byte) float64 {
	var simSum float64
	var simCount int
	for requestIndex, reqBuff := range pieces {
		mockData := recorded[requestIndex].Message[0].Data

		// Skip noisy (obfuscated) buffers — don't let them influence similarity
		if nc.IsNoisy(mockData) {
			continue
		}

		encoded, _ := util.DecodeBase64(mockData)

		similarity := fuzzyCheck(encoded, reqBuff)
		simSum += similarity
		simCount++
	}
	if simCount == 0 {
		// All buffers were noisy — neutral match
		return 1.0
	}
	return simSum / float64(simCount)
}

func fuzzyCheck(encoded, reqBuf []byte) float64 {
	k := util.AdaptiveK(len(reqBuf), 3, 8, 5)
	shingles1 := util.CreateShingles(encoded, k)
	shingles2 := util.CreateShingles(reqBuf, k)
	similarity := util.JaccardSimilarity(shingles1, shingles2)
	return similarity
}

// findExactMatch returns the index of the first mock whose recorded request
// is reqBuffs' bytes, or -1. The pieces a recording holds need not be the
// pieces this replay read: a read returns what has arrived, at most
// pUtil.ReadChunkSize, and the old read loop joined what arrived together
// into one piece (a 40 KiB request recorded whole is read here as 32 KiB and
// 8 KiB). So a mock whose pieces are not reqBuffs' is compared with
// reqBuffs' bytes cut where its own pieces end (cutLikeRecorded).
//
// Without exact serving a recorded piece that matches the mock's Noise is
// skipped, so any live piece matches it. For Generic, Noise lists the
// obfuscator's redactions (keploy writes none): a piece recorded wholly as a
// redaction is one whose secret was taken out. Under exact serving (exact,
// the proven switch) that is no excuse: the piece is compared as recorded,
// as every other one is, so a request that does not send those bytes misses
// (keploy/unmocked_call). Otherwise a one-piece recording of a redacted
// token would answer any one-piece request to its destination, and an
// exchange whose token piece changed would be served the recorded answer.
// keploy has no way to redact a live piece as the recording was, so under
// exact serving such a recording fails closed: the same token misses too.
// Under exact serving the pieces are compared as bytes (isRecordedBytes),
// never as the text the recording stores them in.
func findExactMatch(tcsMocks []*models.Mock, reqBuffs [][]byte, exact bool) int {
	req := newSentRequest(reqBuffs)
	for idx, mock := range tcsMocks {
		var nc *util.NoiseChecker
		if !exact {
			nc = util.NewNoiseChecker(mock.Noise)
		}
		if req.isRecorded(mock.Spec.GenericRequests, nc, exact) {
			return idx
		}
	}
	return -1
}

// isRecorded reports whether the request is recorded's bytes, in its own
// pieces or cut where recorded's end (cutLikeRecorded), a noisy
// (obfuscated) recorded piece not compared where nc names it (nil: every
// piece compared). With exact, each piece is compared as bytes
// (sameAsRecorded).
func (r *sentRequest) isRecorded(recorded []models.Payload, nc *util.NoiseChecker, exact bool) bool {
	if len(recorded) == len(r.pieces) && sameAsRecorded(recorded, r.pieces, nc, exact) {
		return true
	}
	pieces := r.cutLikeRecorded(recorded)
	return pieces != nil && sameAsRecorded(recorded, pieces, nc, exact)
}

// sameAsRecorded reports whether each piece is the recorded piece at its
// index. With nc set (no exact serving), a noisy (obfuscated) recorded piece
// is not compared. Under exact serving each piece must be the recorded
// piece's bytes (isRecordedBytes).
func sameAsRecorded(recorded []models.Payload, pieces [][]byte, nc *util.NoiseChecker, exact bool) bool {
	for i, piece := range pieces {
		if exact {
			if !isRecordedBytes(recorded[i], piece) {
				return false
			}
			continue
		}
		mockData := recorded[i].Message[0].Data
		if nc != nil && nc.IsNoisy(mockData) {
			continue
		}
		// The recorder keeps an ASCII piece as it is, any other base64
		// encoded (encodePayload): the piece is compared in that form.
		bufStr := string(piece)
		if !util.IsASCII(bufStr) {
			bufStr = util.EncodeBase64(piece)
		}
		if mockData != bufStr {
			return false
		}
	}
	return true
}

// isRecordedBytes reports whether piece is the bytes the recorded piece p
// holds: its message's Data for a piece the recorder kept as text
// (models.String), what that Data decodes from base64 to for one it kept as
// binary (encodePayload). The text is not compared with the piece's own
// encoding: a live binary piece whose base64 is a recorded text piece, or a
// live text piece that is a recorded binary piece's base64, is other bytes (a
// client that stops base64-wrapping what it sent, or starts). A piece of any
// other type, or binary data that is not base64, holds no bytes keploy can
// compare, so it differs. So does a recorded piece that holds no message, or
// more than one: encodePayload writes exactly one, and comparing only the
// first of several would answer a live piece that sent part of what was
// recorded (a hand-edited or imported mock).
func isRecordedBytes(p models.Payload, piece []byte) bool {
	if len(p.Message) != 1 {
		return false
	}
	msg := p.Message[0]
	switch msg.Type {
	case models.String:
		return msg.Data == string(piece)
	case binaryPayload:
		b, err := util.DecodeBase64(msg.Data)
		return err == nil && bytes.Equal(b, piece)
	}
	return false
}

// sentRequest is what a connection sent for one exchange, in the pieces its
// reads returned, and those pieces joined, made once when first asked.
type sentRequest struct {
	pieces [][]byte
	total  int
	joined []byte
}

func newSentRequest(pieces [][]byte) *sentRequest {
	r := &sentRequest{pieces: pieces}
	for _, p := range pieces {
		r.total += len(p)
	}
	return r
}

func (r *sentRequest) bytes() []byte {
	if r.joined == nil {
		if len(r.pieces) == 1 {
			r.joined = r.pieces[0]
		} else {
			r.joined = bytes.Join(r.pieces, nil)
		}
	}
	return r.joined
}

// cutLikeRecorded returns the request's bytes cut where recorded's pieces
// end, to be compared with them piece by piece. nil when the request is not
// as long as the recording (it cannot be the same bytes), when a recorded
// piece's length is unknown, or when the request's pieces already end where
// the recording's do (compared as they are).
//
// A noisy recorded piece is cut at its recorded (obfuscated) length: an
// obfuscation that changed a piece's length leaves the recording to be
// compared piece by piece only, as before.
func (r *sentRequest) cutLikeRecorded(recorded []models.Payload) [][]byte {
	if len(recorded) == 0 {
		return nil
	}
	sum, aligned := 0, len(recorded) == len(r.pieces)
	for i, p := range recorded {
		n := recordedPieceLen(p)
		if n < 0 {
			return nil
		}
		sum += n
		aligned = aligned && n == len(r.pieces[i])
	}
	if aligned || sum != r.total {
		return nil
	}
	b := r.bytes()
	out := make([][]byte, len(recorded))
	off := 0
	for i, p := range recorded {
		n := recordedPieceLen(p)
		out[i] = b[off : off+n]
		off += n
	}
	return out
}

// recordedPieceLen is how many bytes a recorded request piece holds: its
// data's length for a piece kept as text (models.String), the length its
// base64 decodes to for any other (encodePayload; the replay decodes a
// response piece the same way). -1 when that data is not base64 of a whole
// number of bytes, or the piece holds no message. A piece holding more than
// one message is cut at its first's length, as before: under exact serving
// the piece cut there is then refused (isRecordedBytes), and with the switch
// off it is compared with that first message, so switch-off is unchanged.
func recordedPieceLen(p models.Payload) int {
	if len(p.Message) == 0 {
		return -1
	}
	msg := p.Message[0]
	if msg.Type == models.String {
		return len(msg.Data)
	}
	d := msg.Data
	if len(d)%4 != 0 {
		return -1
	}
	n := len(d) / 4 * 3
	switch {
	case strings.HasSuffix(d, "=="):
		n -= 2
	case strings.HasSuffix(d, "="):
		n--
	}
	return n
}

// similarPieces is reqBuffs in pieces as many as recorded's, to be compared
// with them piece by piece for a similarity: reqBuffs as they were read, or,
// for a recording the old read loop made, as it would have read them
// (coalescedLikeOldReads, made once into *old). nil when neither has as many
// pieces. Unlike an exact match (cutLikeRecorded), a similarity never cuts the
// bytes where a recording's pieces end: a recording in other pieces than
// either is compared with no request it was not compared with before.
func similarPieces(recorded []models.Payload, reqBuffs [][]byte, old *[][]byte) [][]byte {
	if len(recorded) == len(reqBuffs) {
		return reqBuffs
	}
	if *old == nil {
		*old = coalescedLikeOldReads(reqBuffs)
	}
	if len(recorded) == len(*old) {
		return *old
	}
	return nil
}

// coalescedLikeOldReads is pieces as the old read loop would have returned
// them, for the similarity of a recording it made. It read on while a read
// filled its buffer, so what had arrived together came back as one piece; a
// read now returns at most pUtil.ReadChunkSize, and a piece that long is
// joined with the pieces after it, up to and with the first shorter one.
func coalescedLikeOldReads(pieces [][]byte) [][]byte {
	out := make([][]byte, 0, len(pieces))
	for i := 0; i < len(pieces); {
		j := i
		for j < len(pieces)-1 && len(pieces[j]) == pUtil.ReadChunkSize {
			j++
		}
		if j == i {
			out = append(out, pieces[i])
		} else {
			out = append(out, bytes.Join(pieces[i:j+1], nil))
		}
		i = j + 1
	}
	return out
}
