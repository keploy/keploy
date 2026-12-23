package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strings"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.uber.org/zap"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// fuzzyMatch matches a Generic TCP exchange strictly: exact bytes (or exact
// modulo learned noise/spans/clocks/variables from round F), plus round-F
// pairing via learn.Tracker when active. Legacy Jaccard/shingle fuzzy
// matching is deleted.
func fuzzyMatch(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb) (bool, []models.Payload, error) {
	return fuzzyMatchWithLearn(ctx, logger, reqBuff, mockDb, !integrations.LearnEnded(mockDb))
}

func fuzzyMatchWithLearn(ctx context.Context, logger *zap.Logger, reqBuff [][]byte, mockDb integrations.MockMemDb, learnAllowed bool) (bool, []models.Payload, error) {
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
				if mock.TestModeInfo.IsFiltered {
					filteredMocks = append(filteredMocks, mock)
				} else {
					unfilteredMocks = append(unfilteredMocks, mock)
				}
			}

			logger.Debug("List of mocks in the database", zap.Int("Filtered Mocks", len(filteredMocks)), zap.Int("Unfiltered Mocks", len(unfilteredMocks)))

			index := findExactMatch(filteredMocks, reqBuff)
			var delta genericLearnedDelta
			if index == -1 && learnAllowed {
				index, delta = tryGenericLearn(ctx, logger, filteredMocks, reqBuff)
			}

			// Concurrency note for both branches below: see HTTP's
			// updateMock — filteredMocks[index] / unfilteredMocks[index]
			// are pointers into the shared mock pool, so we mutate a
			// fresh copy rather than the pool pointer and pass the copy
			// to UpdateUnFilteredMock.
			if index != -1 {
				responseMock := make([]models.Payload, len(filteredMocks[index].Spec.GenericResponses))
				copy(responseMock, filteredMocks[index].Spec.GenericResponses)
				updatedMock := *filteredMocks[index]
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				applyGenericLearnedDelta(&updatedMock.Spec, delta)
				isUpdated := serving.UpdateUnFilteredMock(filteredMocks[index], &updatedMock)
				if !isUpdated {
					continue
				}
				stateServed(ctx, filteredMocks[index], reqBuff)
				logger.Debug("Filtered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
				return true, responseMock, nil
			}

			index = findExactMatch(unfilteredMocks, reqBuff)
			delta = genericLearnedDelta{}
			if index == -1 && learnAllowed {
				index, delta = tryGenericLearn(ctx, logger, unfilteredMocks, reqBuff)
			}
			if index != -1 {
				responseMock := make([]models.Payload, len(unfilteredMocks[index].Spec.GenericResponses))
				copy(responseMock, unfilteredMocks[index].Spec.GenericResponses)
				updatedMock := *unfilteredMocks[index]
				updatedMock.TestModeInfo.IsFiltered = false
				updatedMock.TestModeInfo.SortOrder = pkg.GetNextSortNum()
				applyGenericLearnedDelta(&updatedMock.Spec, delta)
				isUpdated := serving.UpdateUnFilteredMock(unfilteredMocks[index], &updatedMock)
				if !isUpdated {
					continue
				}
				stateServed(ctx, unfilteredMocks[index], reqBuff)
				logger.Debug("Unfiltered mock found for generic request", zap.String("Mock", updatedMock.Name), zap.Int64("sortOrder", updatedMock.TestModeInfo.SortOrder))
				return true, responseMock, nil
			}
			return false, nil, nil
		}
	}
}

// extraCall tells, for an exchange no mock answered under exact serving (the
// exact serving), whether it is one exchange more than the open test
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
	idx := findExactMatch(answered, reqBuffs)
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

// exactOwnRepeat checks whether reqBuffs EXACTLY matches a Generic mock
// already consumed by the SAME open test (and not a shared/concurrent mock of
// another test) while the call's view has not moved. When matched, it returns
// a copy of the last matching consumed recording's responses for re-serve.
func exactOwnRepeat(reqBuffs [][]byte, mockDb integrations.MockMemDb) ([]models.Payload, bool) {
	answered, oneView := answeredExchanges(mockDb)
	if !oneView || len(answered) == 0 {
		return nil, false
	}
	var matched []*models.Mock
	for _, mk := range answered {
		if mk == nil || mk.TestModeInfo.Concurrent {
			continue
		}
		if findExactMatch([]*models.Mock{mk}, reqBuffs) != -1 {
			matched = append(matched, mk)
		}
	}
	picked, ok := integrations.AnswerOwnRepeat(mockDb, matched)
	if !ok || picked == nil {
		return nil, false
	}
	resp := make([]models.Payload, len(picked.Spec.GenericResponses))
	copy(resp, picked.Spec.GenericResponses)
	return resp, true
}

// answeredExchanges are, under exact serving (exact serving), the open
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
	// cut either (findBinaryMatch), using the same lazy streaming decoder and
	// bounded exact uint64 shingle matcher so a miss on a multi-MiB body never
	// allocates multi-GiB shingle maps.
	req := newSentRequest(reqBuffs)
	liveStream := chunksByteStream(req.pieces)
	scratch := make([]byte, streamScratchSize)
	bestIdx, bestSim := -1, -1.0
	for idx, mock := range genericMocks {
		recLen, recStream, comparable := typedPiecesStream(mock.Spec.GenericRequests, scratch)
		if !comparable {
			continue
		}
		minSim := 0.0
		if bestSim > 0 {
			minSim = bestSim
		}
		if sim := exactJaccardStreams(recLen, recStream, req.total, liveStream, minSim); sim > bestSim {
			bestSim = sim
			bestIdx = idx
		}
	}

	b := mismatch.NewReport(mismatch.ProtocolGeneric, summary).
		WithPhase(models.MatchPhaseExhausted, len(genericMocks))
	if bestIdx >= 0 {
		b = b.WithClosest(genericMocks[bestIdx].Name, nil).
			WithDiff(fmt.Sprintf("closest recorded exchange %q has byte similarity %.2f (exact serving answers only an identical exchange)", genericMocks[bestIdx].Name, bestSim))
	} else {
		b = b.WithDiff("no recorded exchange's request could be read to compare")
	}
	return b.Build()
}

// findExactMatch returns the index of the first mock whose recorded request
// matches reqBuffs' bytes exactly (or modulo learned spans/JSON fields from
// round F), or -1.
func findExactMatch(tcsMocks []*models.Mock, reqBuffs [][]byte) int {
	req := newSentRequest(reqBuffs)
	for idx, mock := range tcsMocks {
		if req.isRecorded(mock.Spec.GenericRequests, nil, true) {
			return idx
		}
		if hasGenericLearnedRules(mock) && matchesWithLearnedNoise(mock, req.bytes()) {
			return idx
		}
	}
	return -1
}

// isRecorded reports whether the request is recorded's bytes, in its own
// pieces or cut where recorded's end, a noisy (obfuscated) recorded piece not
// compared where nc names it (nil: every piece compared). With exact, each
// piece is compared as bytes (isRecordedBytesChunks). Compares directly across
// chunk slices without bytes.Join or full-buffer base64 allocations.
func (r *sentRequest) isRecorded(recorded []models.Payload, nc *util.NoiseChecker, exact bool) bool {
	if len(recorded) == 0 {
		return len(r.pieces) == 0
	}
	var scratch, rawScratch, b64Scratch []byte
	ensureScratch := func() {
		if scratch == nil {
			scratch = make([]byte, streamScratchSize)
		}
	}
	ensureB64Scratch := func() {
		if rawScratch == nil {
			rawScratch = make([]byte, 24<<10) // 3 * 8192 bytes -> 32 KiB base64
			b64Scratch = make([]byte, 32<<10)
		}
	}

	if len(recorded) == len(r.pieces) {
		ok := true
		for i, piece := range r.pieces {
			if !samePieceChunks(recorded[i], [][]byte{piece}, nc, exact, ensureScratch, &scratch, ensureB64Scratch, &rawScratch, &b64Scratch) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}

	sum, aligned := 0, len(recorded) == len(r.pieces)
	for i, p := range recorded {
		n := recordedPieceLen(p)
		if n < 0 {
			return false
		}
		sum += n
		aligned = aligned && n == len(r.pieces[i])
	}
	if aligned || sum != r.total {
		return false
	}

	// Walk a zero-copy cursor over r.pieces, slicing each recorded piece's
	// span without joining or copying the underlying bytes.
	ci, co := 0, 0
	var span [][]byte
	for _, p := range recorded {
		n := recordedPieceLen(p)
		span = span[:0]
		rem := n
		for rem > 0 {
			for ci < len(r.pieces) && co >= len(r.pieces[ci]) {
				ci++
				co = 0
			}
			if ci >= len(r.pieces) {
				return false
			}
			avail := r.pieces[ci][co:]
			take := min(rem, len(avail))
			span = append(span, avail[:take])
			rem -= take
			co += take
		}
		if !samePieceChunks(p, span, nc, exact, ensureScratch, &scratch, ensureB64Scratch, &rawScratch, &b64Scratch) {
			return false
		}
	}
	return true
}

func samePieceChunks(
	p models.Payload,
	chunks [][]byte,
	nc *util.NoiseChecker,
	exact bool,
	ensureScratch func(),
	scratch *[]byte,
	ensureB64 func(),
	rawScratch, b64Scratch *[]byte,
) bool {
	if exact {
		return isRecordedBytesChunks(p, chunks, ensureScratch, scratch)
	}
	if len(p.Message) == 0 {
		return false
	}
	mockData := p.Message[0].Data
	if nc != nil && nc.IsNoisy(mockData) {
		return true
	}
	// The recorder keeps an ASCII piece as it is, any other base64 encoded
	// (encodePayload): compare in that form without allocating full copies.
	if chunksAreASCII(chunks) {
		return chunksEqualString(chunks, mockData)
	}
	return chunksEqualBase64String(chunks, mockData, ensureB64, rawScratch, b64Scratch)
}

// isRecordedBytesChunks reports whether chunks hold the exact bytes recorded in p
// (see isRecordedBytes contract) without allocating a full decoded copy.
func isRecordedBytesChunks(p models.Payload, chunks [][]byte, ensureScratch func(), scratch *[]byte) bool {
	if len(p.Message) != 1 {
		return false
	}
	msg := p.Message[0]
	switch msg.Type {
	case models.String:
		return chunksEqualString(chunks, msg.Data)
	case binaryPayload:
		if !strings.ContainsAny(msg.Data, "\r\n") {
			if n := recordedPieceLen(p); n < 0 || n != totalBytes(chunks) {
				return false
			}
		}
		ensureScratch()
		dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(msg.Data))
		buf := *scratch
		for _, ch := range chunks {
			off := 0
			for off < len(ch) {
				lim := min(len(ch)-off, len(buf))
				n, err := dec.Read(buf[:lim])
				if n > 0 {
					if !bytes.Equal(buf[:n], ch[off:off+n]) {
						return false
					}
					off += n
				}
				if err == io.EOF {
					if off < len(ch) {
						return false
					}
					break
				}
				if err != nil {
					return false
				}
			}
		}
		n, err := dec.Read(buf[:1])
		return n == 0 && err == io.EOF
	}
	return false
}

func chunksAreASCII(chunks [][]byte) bool {
	for _, c := range chunks {
		for _, b := range c {
			if b > 0x7f {
				return false
			}
		}
	}
	return true
}

func chunksEqualString(chunks [][]byte, want string) bool {
	off := 0
	for _, c := range chunks {
		if off+len(c) > len(want) {
			return false
		}
		if string(c) != want[off:off+len(c)] {
			return false
		}
		off += len(c)
	}
	return off == len(want)
}

func chunksEqualBase64String(chunks [][]byte, want string, ensureB64 func(), rawScratch, b64Scratch *[]byte) bool {
	total := totalBytes(chunks)
	if base64.StdEncoding.EncodedLen(total) != len(want) {
		return false
	}
	if total == 0 {
		return true
	}
	ensureB64()
	raw := *rawScratch
	b64 := *b64Scratch
	ci, co := 0, 0
	b64Off := 0
	for {
		filled := 0
		for filled < len(raw) && ci < len(chunks) {
			avail := chunks[ci][co:]
			if len(avail) == 0 {
				ci++
				co = 0
				continue
			}
			n := copy(raw[filled:], avail)
			filled += n
			co += n
			if co >= len(chunks[ci]) {
				ci++
				co = 0
			}
		}
		if filled == 0 {
			break
		}
		encLen := base64.StdEncoding.EncodedLen(filled)
		base64.StdEncoding.Encode(b64[:encLen], raw[:filled])
		if string(b64[:encLen]) != want[b64Off:b64Off+encLen] {
			return false
		}
		b64Off += encLen
	}
	return b64Off == len(want)
}

// sentRequest is what a connection sent for one exchange, in the pieces its
// reads returned.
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

// recordedPieceLen is how many bytes a recorded request piece holds: its
// data's length for a piece kept as text (models.String), the length its
// base64 decodes to for any other (encodePayload; the replay decodes a
// response piece the same way). -1 when that data is not base64 of a whole
// number of bytes, or the piece holds no message.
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
