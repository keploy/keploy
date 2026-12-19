package generic

import (
	"bytes"
	"context"
	"fmt"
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

			index := findExactMatch(filteredMocks, reqBuff, true)
			var delta genericLearnedDelta
			if index == -1 {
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

			index = findExactMatch(unfilteredMocks, reqBuff, true)
			delta = genericLearnedDelta{}
			if index == -1 {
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
		if sim := boundedByteSimilarity(recorded, req.bytes()); sim > bestSim {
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
func findExactMatch(tcsMocks []*models.Mock, reqBuffs [][]byte, _ bool) int {
	req := newSentRequest(reqBuffs)
	for idx, mock := range tcsMocks {
		if req.isRecorded(mock.Spec.GenericRequests, nil, true) {
			return idx
		}
		if matchesWithLearnedNoise(mock, req.bytes()) {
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
