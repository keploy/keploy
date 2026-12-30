package replay

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func init() {
	overlapTokenChainSetFactory = newOverlapTokenChainSet
}

const (
	overlapTokenMinLen           = 8
	overlapTokenMaxLen           = 512
	overlapTokenMaxTotalCalls    = 16384
	overlapTokenPayloadBatch     = 64
	overlapTokenMaxBytesPerMock  = 256 * 1024
	overlapTokenMaxSetBytes      = 32 * 1024 * 1024
	overlapTokenMaxTokensPerMock = 2048
	overlapTokenMaxWorkSteps     = 1_000_000
	overlapTokenMaxJSONDepth     = 16
)

// OverlapTokenChainSetFactory builds a whole-recording Step (2b) token-chain
// evidence index once per test set (covering all test cases, all owned mocks
// including single-test components and outliving calls, and all context mocks
// such as startup/session/worker/outside-window calls) without retaining raw
// payload bodies in memory.
type OverlapTokenChainSetFactory func(
	allTests []*models.TestCase,
	winEnds []int64,
	allMocks []*models.Mock,
	outsideMockMask []bool,
	extraContextMocks []*models.Mock,
) *OverlapTokenChainSet

// OverlapTokenChainRoundCall describes a call in an overlap component for one
// in-memory Step (2b) resolution round.
type OverlapTokenChainRoundCall struct {
	MockIdx     int32
	FitTestIdxs []int // global test indices (0..len(allTests)-1)
	FixedTest   int   // >= 0 when fixed (including single-window anchor), -1 when open
}

type tokenChainSlot struct {
	reqAt       int64
	resAt       int64
	validTimes  bool
	noLend      bool
	callKind    string
	proofTokens []string // sorted unique eligible body/row tokens (never answer headers)
}

// OverlapTokenChainSet holds the whole-recording, string-cloned Step (2b) index
// built once before Pass 3 so multi-round fixed-point resolution performs zero
// disk re-hydration and zero retained payload bodies.
type OverlapTokenChainSet struct {
	aborted        bool
	fallbackReason string

	numOwnedMocks int
	winEnds       []int64

	slots            []tokenChainSlot
	inboundTokens    map[string]struct{}
	testRespOwner    map[string]int // token -> global testIdx (>=0), or -2 if seen in >=2 test responses
	globalRetCount   map[string]uint8
	globalReqCarrier map[string][]int32 // token -> mock indices (0..total-1) carrying token in request
	outsideCallKinds map[string]bool
	workLeft         int
}

// Aborted reports whether the set bailed out due to a deterministic bound or
// incomplete payload knowledge.
func (s *OverlapTokenChainSet) Aborted() bool {
	return s == nil || s.aborted
}

// FallbackReason returns a safe, value-free fallback label when Aborted() is
// true (for debug/info observability), or empty string otherwise.
func (s *OverlapTokenChainSet) FallbackReason() string {
	if s == nil {
		return ""
	}
	return s.fallbackReason
}

func abortedTokenChainSet(reason string) *OverlapTokenChainSet {
	return &OverlapTokenChainSet{
		aborted:        true,
		fallbackReason: reason,
	}
}

func newOverlapTokenChainSetInit(
	allTests []*models.TestCase,
	winEnds []int64,
	nOwned int,
	total int,
) (*OverlapTokenChainSet, int, bool) {
	if nOwned == 0 || len(allTests) == 0 {
		return &OverlapTokenChainSet{numOwnedMocks: nOwned}, 0, false
	}
	if total > overlapTokenMaxTotalCalls {
		return abortedTokenChainSet("token_chain_size_bound"), 0, false
	}

	s := &OverlapTokenChainSet{
		numOwnedMocks:    nOwned,
		winEnds:          winEnds,
		slots:            make([]tokenChainSlot, total),
		inboundTokens:    make(map[string]struct{}, min(len(allTests), 256)),
		testRespOwner:    make(map[string]int, min(len(allTests), 256)),
		globalRetCount:   make(map[string]uint8, min(total, 512)),
		globalReqCarrier: make(map[string][]int32, min(total, 512)),
		outsideCallKinds: make(map[string]bool, 16),
		workLeft:         overlapTokenMaxWorkSteps,
	}
	bytesLeft := overlapTokenMaxSetBytes
	inbScratch := make(map[string]struct{}, 32)
	respScratch := make(map[string]struct{}, 64)

	// 1. Index every test's inbound request (excluded values) AND recorded
	// response (never attribute token v to T if v stands in
	// another test's recorded response).
	for wIdx, tc := range allTests {
		s.workLeft--
		if s.workLeft <= 0 {
			return abortedTokenChainSet("token_chain_work_bound"), 0, false
		}
		if tc == nil {
			return abortedTokenChainSet("token_chain_incomplete_payload"), 0, false
		}
		clear(inbScratch)
		if reason := extractInboundTestRequestTokens(tc, inbScratch, &bytesLeft); reason != "" {
			return abortedTokenChainSet(reason), 0, false
		}
		s.workLeft -= len(inbScratch)
		if s.workLeft <= 0 {
			return abortedTokenChainSet("token_chain_work_bound"), 0, false
		}
		for tok := range inbScratch {
			s.inboundTokens[tok] = struct{}{}
		}
		clear(respScratch)
		if reason := extractTestResponseTokens(tc, respScratch, &bytesLeft); reason != "" {
			return abortedTokenChainSet(reason), 0, false
		}
		s.workLeft -= len(respScratch)
		if s.workLeft <= 0 {
			return abortedTokenChainSet("token_chain_work_bound"), 0, false
		}
		for tok := range respScratch {
			if prev, exists := s.testRespOwner[tok]; !exists {
				s.testRespOwner[tok] = wIdx
			} else if prev != wIdx {
				s.testRespOwner[tok] = -2
			}
		}
	}

	return s, bytesLeft, true
}

func (s *OverlapTokenChainSet) ingestHydratedMock(
	i int,
	mk *models.Mock,
	precomputedKind string,
	nOwned int,
	outsideMockMask []bool,
	bytesLeft *int,
	ansAllScratch map[string]struct{},
	ansProofScratch map[string]struct{},
	reqScratch map[string]struct{},
) *OverlapTokenChainSet {
	s.workLeft--
	if s.workLeft <= 0 {
		return abortedTokenChainSet("token_chain_work_bound")
	}
	if mk == nil || mk.PayloadOnDisk() {
		return abortedTokenChainSet("token_chain_incomplete_payload")
	}
	reqAt, resAt, validTimes := overlapMockStrictReqResNano(mk)
	var callKind string
	if precomputedKind != "" {
		callKind = strings.Clone(precomputedKind)
	} else {
		callKind = strings.Clone(extractOverlapPlaceCallKind(mk))
	}
	isOutside := i >= nOwned || (i < len(outsideMockMask) && outsideMockMask[i])
	if isOutside && callKind != "" {
		s.outsideCallKinds[callKind] = true
	}

	clear(ansAllScratch)
	clear(ansProofScratch)
	if reason := extractMockAnswerTokens(mk, ansAllScratch, ansProofScratch, bytesLeft); reason != "" {
		return abortedTokenChainSet(reason)
	}
	s.workLeft -= len(ansAllScratch)
	if s.workLeft <= 0 {
		return abortedTokenChainSet("token_chain_work_bound")
	}
	for tok := range ansAllScratch {
		if s.globalRetCount[tok] < 2 {
			s.globalRetCount[tok]++
		}
	}
	var proofList []string
	if i < nOwned && !isOutside && len(ansProofScratch) > 0 {
		proofList = make([]string, 0, len(ansProofScratch))
		for tok := range ansProofScratch {
			proofList = append(proofList, tok)
		}
		sort.Strings(proofList)
	}

	clear(reqScratch)
	if reason := extractMockRequestTokens(mk, reqScratch, bytesLeft); reason != "" {
		return abortedTokenChainSet(reason)
	}
	s.workLeft -= len(reqScratch)
	if s.workLeft <= 0 {
		return abortedTokenChainSet("token_chain_work_bound")
	}
	for tok := range reqScratch {
		s.globalReqCarrier[tok] = append(s.globalReqCarrier[tok], int32(i))
	}

	s.slots[i] = tokenChainSlot{
		reqAt:       reqAt,
		resAt:       resAt,
		validTimes:  validTimes,
		noLend:      models.IsMessageDelivery(mk) || models.IsAnswerPlaced(mk),
		callKind:    callKind,
		proofTokens: proofList,
	}
	return s
}

// newOverlapTokenChainSet hydrates every mock in allMocks and extraContextMocks
// at most ONCE in bounded batches via models.WithPayloads, clones every
// retained token so hydrated bodies are GC'd immediately after each batch, and
// builds the global uniqueness, carrier, inbound, and test-response indexes.
func newOverlapTokenChainSet(
	allTests []*models.TestCase,
	winEnds []int64,
	allMocks []*models.Mock,
	outsideMockMask []bool,
	extraContextMocks []*models.Mock,
) *OverlapTokenChainSet {
	nOwned := len(allMocks)
	total := nOwned + len(extraContextMocks)
	s, bytesLeft, ready := newOverlapTokenChainSetInit(allTests, winEnds, nOwned, total)
	if !ready {
		return s
	}

	// 2. Hydrate all mocks (owned + startup/session/worker/outside context)
	// ONCE in bounded batches and release each batch immediately.
	batchRaw := make([]*models.Mock, 0, overlapTokenPayloadBatch)
	ansAllScratch := make(map[string]struct{}, 64)
	ansProofScratch := make(map[string]struct{}, 64)
	reqScratch := make(map[string]struct{}, 64)

	for batchStart := 0; batchStart < total; {
		batchRaw = batchRaw[:0]
		batchBytes := 0
		batchEnd := batchStart
		for batchEnd < total && len(batchRaw) < overlapTokenPayloadBatch {
			var mk *models.Mock
			if batchEnd < nOwned {
				mk = allMocks[batchEnd]
			} else {
				mk = extraContextMocks[batchEnd-nOwned]
			}
			sz := overlapPayloadDiskBytes(mk)
			if len(batchRaw) > 0 && batchBytes+sz > overlapPlacePayloadBatchMaxBytes {
				break
			}
			batchBytes += sz
			batchRaw = append(batchRaw, mk)
			batchEnd++
		}
		resolved, _, err := models.WithPayloads(context.Background(), batchRaw)
		if err != nil || len(resolved) != len(batchRaw) {
			return abortedTokenChainSet("token_chain_incomplete_payload")
		}

		for offset, mk := range resolved {
			s = s.ingestHydratedMock(batchStart+offset, mk, "", nOwned, outsideMockMask, &bytesLeft, ansAllScratch, ansProofScratch, reqScratch)
			if s.aborted {
				return s
			}
		}
		batchStart = batchEnd
	}

	return s
}

// buildOverlapEvidenceAndTokenSets builds BOTH Step (2a) recorded-answer
// evidence and Step (2b) token-chain evidence in a SINGLE streaming
// models.WithPayloads pass so on-disk mocks are decoded from disk once instead
// of twice, while preserving the same bounded batch memory cap and identical
// per-set abort semantics.
func buildOverlapEvidenceAndTokenSets(
	ctx context.Context,
	allTests []*models.TestCase,
	winEnds []int64,
	allCalls []OverlapAnswerEvidenceCallInput,
	allMocks []*models.Mock,
	outsideMockMask []bool,
	extraContextMocks []*models.Mock,
) (*OverlapAnswerEvidenceSet, *OverlapTokenChainSet) {
	if ctx == nil {
		ctx = context.Background()
	}
	nOwned := len(allMocks)
	total := nOwned + len(extraContextMocks)

	var ev *OverlapAnswerEvidenceSet
	var possible [][]int
	var doubted []bool
	var callIdxByMockIdx []int32
	evRemaining := 0
	if len(allCalls) > 0 {
		ev, possible, doubted = newOverlapAnswerEvidenceSetInit(allTests, allCalls, defaultOverlapAnswerPlaceConfig())
		if !ev.aborted {
			callIdxByMockIdx = make([]int32, nOwned)
			for i := range callIdxByMockIdx {
				callIdxByMockIdx[i] = -1
			}
			for ci, in := range allCalls {
				if int(in.MockIdx) >= 0 && int(in.MockIdx) < nOwned {
					callIdxByMockIdx[in.MockIdx] = int32(ci)
					evRemaining++
				}
			}
		}
	}

	tok, bytesLeft, tokReady := newOverlapTokenChainSetInit(allTests, winEnds, nOwned, total)

	needEv := ev != nil && !ev.aborted && evRemaining > 0
	needTok := tokReady && !tok.aborted
	if !needEv && !needTok {
		if ev != nil && !ev.aborted {
			ev.computeWholeRecordingSure(possible, doubted)
		}
		return ev, tok
	}

	batchRaw := make([]*models.Mock, 0, overlapPlacePayloadBatchSize)
	batchIdxs := make([]int, 0, overlapPlacePayloadBatchSize)
	ansAllScratch := make(map[string]struct{}, 64)
	ansProofScratch := make(map[string]struct{}, 64)
	reqScratch := make(map[string]struct{}, 64)

	abortEv := func() {
		if ev != nil {
			ev.tests = nil
			ev.calls = nil
			ev.aborted = true
		}
		needEv = false
	}
	ingestEvBatch := func(idxs []int, mocks []*models.Mock) {
		for k, mk := range mocks {
			ci := callIdxByMockIdx[idxs[k]]
			if ci < 0 {
				continue
			}
			if _, ok := ev.ingestHydratedCall(int(ci), allCalls[ci], mk, possible, doubted); !ok {
				needEv = false
				return
			}
			evRemaining--
			if evRemaining == 0 {
				needEv = false
				return
			}
		}
	}

	cursor := 0
	for cursor < total && (needEv || needTok) {
		if !needTok && cursor >= nOwned {
			break
		}
		batchRaw = batchRaw[:0]
		batchIdxs = batchIdxs[:0]
		batchBytes := 0
		if !needTok {
			for cursor < nOwned && len(batchRaw) < overlapPlacePayloadBatchSize {
				if callIdxByMockIdx[cursor] >= 0 {
					mk := allMocks[cursor]
					sz := overlapPayloadDiskBytes(mk)
					if len(batchRaw) > 0 && batchBytes+sz > overlapPlacePayloadBatchMaxBytes {
						break
					}
					batchBytes += sz
					batchRaw = append(batchRaw, mk)
					batchIdxs = append(batchIdxs, cursor)
				}
				cursor++
			}
		} else {
			for cursor < total && len(batchRaw) < overlapPlacePayloadBatchSize {
				var mk *models.Mock
				if cursor < nOwned {
					mk = allMocks[cursor]
				} else {
					mk = extraContextMocks[cursor-nOwned]
				}
				sz := overlapPayloadDiskBytes(mk)
				if len(batchRaw) > 0 && batchBytes+sz > overlapPlacePayloadBatchMaxBytes {
					break
				}
				batchBytes += sz
				batchRaw = append(batchRaw, mk)
				batchIdxs = append(batchIdxs, cursor)
				cursor++
			}
		}
		if len(batchRaw) == 0 {
			continue
		}

		resolved, _, err := models.WithPayloads(ctx, batchRaw)
		if err != nil || len(resolved) != len(batchRaw) {
			if needTok {
				tok = abortedTokenChainSet("token_chain_incomplete_payload")
				needTok = false
			}
			if needEv {
				// Preserve exact two-pass abort isolation: an error on
				// extraContextMocks or a non-allCalls mock aborts only tok;
				// retry WithPayloads on this chunk's allCalls subset alone.
				evRaw := make([]*models.Mock, 0, len(batchRaw))
				evIdxs := make([]int, 0, len(batchRaw))
				for k, idx := range batchIdxs {
					if idx < nOwned && callIdxByMockIdx[idx] >= 0 {
						evRaw = append(evRaw, batchRaw[k])
						evIdxs = append(evIdxs, idx)
					}
				}
				if len(evRaw) == 0 {
					continue
				}
				if len(evRaw) == len(batchRaw) {
					abortEv()
					continue
				}
				evRes, _, evErr := models.WithPayloads(ctx, evRaw)
				if evErr != nil || len(evRes) != len(evRaw) {
					abortEv()
					continue
				}
				ingestEvBatch(evIdxs, evRes)
			}
			continue
		}

		for k, mk := range resolved {
			i := batchIdxs[k]
			kind := ""
			if needEv && i < nOwned {
				if ci := callIdxByMockIdx[i]; ci >= 0 {
					var ok bool
					kind, ok = ev.ingestHydratedCall(int(ci), allCalls[ci], mk, possible, doubted)
					if !ok {
						needEv = false
					} else {
						evRemaining--
						if evRemaining == 0 {
							needEv = false
						}
					}
				}
			}
			if needTok {
				tok = tok.ingestHydratedMock(i, mk, kind, nOwned, outsideMockMask, &bytesLeft, ansAllScratch, ansProofScratch, reqScratch)
				if tok.aborted {
					needTok = false
				}
			}
		}
	}

	if ev != nil && !ev.aborted {
		ev.computeWholeRecordingSure(possible, doubted)
	}
	return ev, tok
}

// ResolveRound executes one pure in-memory Step (2b) resolution round over the
// calls of an overlap component. Returns map[MockIdx] -> global test index.
//
// Every strict guard holds:
//   - A is open, non-delivery (!noLend), with valid req/res timestamps;
//   - v came from A's body/rows (never answer headers), len(v) >= 8, whole
//     token, not a date/timestamp/everyday word/host/table name/status word;
//   - globalRetCount[v] == 1 across the ENTIRE recording (including startup,
//     session, worker, earlier components, and outliving calls);
//   - v is NOT in any test's inbound request;
//   - EVERY call B != A in the ENTIRE recording carrying v in its request is
//     in the current component, already fixed (or single-window anchor), began
//     strictly after A was answered (B.reqAt > A.resAt), and has the SAME
//     owner targetW;
//   - targetW is in A.FitTestIdxs;
//   - v does NOT stand in any OTHER test's recorded response;
//   - if any carrier B began strictly after another fitting test S's recorded
//     end (B.reqAt > winEnds[S]) AND B's call kind also appears outside all
//     test windows (async post-response endpoint), v must
//     also stand in targetW's own recorded response;
//   - two eligible tokens on A pointing to different tests cancel out.
func (s *OverlapTokenChainSet) ResolveRound(roundCalls []OverlapTokenChainRoundCall) map[int32]int {
	if s == nil || s.aborted || len(roundCalls) == 0 {
		return nil
	}
	fixedOwner := make(map[int]int, len(roundCalls))
	hasOpen := false
	hasFixed := false
	for _, rc := range roundCalls {
		mIdx := int(rc.MockIdx)
		if mIdx < 0 || mIdx >= s.numOwnedMocks {
			continue
		}
		if rc.FixedTest >= 0 {
			fixedOwner[mIdx] = rc.FixedTest
			hasFixed = true
		} else if len(rc.FitTestIdxs) > 0 {
			hasOpen = true
		}
	}
	if !hasOpen || !hasFixed {
		return nil
	}

	var out map[int32]int
	for _, rc := range roundCalls {
		if rc.FixedTest >= 0 || len(rc.FitTestIdxs) == 0 {
			continue
		}
		mIdx := int(rc.MockIdx)
		if mIdx < 0 || mIdx >= s.numOwnedMocks {
			continue
		}
		a := &s.slots[mIdx]
		if a.noLend || !a.validTimes || len(a.proofTokens) == 0 {
			continue
		}

		chosen := -1
		conflict := false
		for _, tok := range a.proofTokens {
			s.workLeft--
			if s.workLeft <= 0 {
				s.aborted = true
				s.fallbackReason = "token_chain_work_bound"
				return nil
			}
			if s.globalRetCount[tok] != 1 {
				continue
			}
			if _, inInbound := s.inboundTokens[tok]; inInbound {
				continue
			}
			carriers := s.globalReqCarrier[tok]
			if len(carriers) == 0 {
				continue
			}

			targetW := -1
			valid := true
			afterOtherEndOutsideKind := false
			for _, cIdx32 := range carriers {
				cIdx := int(cIdx32)
				if cIdx == mIdx {
					continue
				}
				s.workLeft--
				if s.workLeft <= 0 {
					s.aborted = true
					s.fallbackReason = "token_chain_work_bound"
					return nil
				}
				b := &s.slots[cIdx]
				if !b.validTimes || b.reqAt <= a.resAt {
					valid = false
					break
				}
				owner, isFixed := fixedOwner[cIdx]
				if !isFixed || owner < 0 {
					valid = false
					break
				}
				if targetW < 0 {
					targetW = owner
				} else if targetW != owner {
					valid = false
					break
				}
				// Check async post-response guard: if B's endpoint also runs outside
				// all test windows (async post-response hook) and B began after
				// another fitting test ended, require token in targetW's response.
				if !afterOtherEndOutsideKind && b.callKind != "" && s.outsideCallKinds[b.callKind] {
					for _, fitW := range rc.FitTestIdxs {
						if fitW == owner {
							continue
						}
						if fitW >= 0 && fitW < len(s.winEnds) && (b.reqAt > s.winEnds[fitW] || b.resAt > s.winEnds[fitW]) {
							afterOtherEndOutsideKind = true
							break
						}
					}
				}
			}
			if !valid || targetW < 0 {
				continue
			}
			if !intSliceContains(rc.FitTestIdxs, targetW) {
				continue
			}
			// Guard 2a: never assign A to targetW if tok stands
			// in another test's recorded response.
			if respOwner, inResp := s.testRespOwner[tok]; inResp {
				if respOwner != targetW {
					continue
				}
			} else if afterOtherEndOutsideKind {
				// Guard 2b: async post-response endpoint
				// after another fitting test ended, and tok is not in targetW's
				// own recorded response.
				continue
			}

			if chosen < 0 {
				chosen = targetW
			} else if chosen != targetW {
				conflict = true
				break
			}
		}

		if !conflict && chosen >= 0 {
			if out == nil {
				out = make(map[int32]int, 4)
			}
			out[rc.MockIdx] = chosen
		}
	}
	return out
}

// HasUnreferencedProofTokenForWin reports whether mock mIdx carries a unique
// non-inbound generated proof token in its recorded answer that shows signs of
// belonging to another test rather than wIdx: the token does not appear in
// wIdx's own recorded response, and either (a) it appears solely in another
// test's recorded response, or (b) no other recorded request after mIdx that
// fits inside [winStart, winEnd] carries the token.
func (s *OverlapTokenChainSet) HasUnreferencedProofTokenForWin(mIdx, wIdx int, winStart, winEnd int64) bool {
	if s == nil || s.aborted || mIdx < 0 || mIdx >= s.numOwnedMocks {
		return false
	}
	a := &s.slots[mIdx]
	if a.noLend || !a.validTimes || len(a.proofTokens) == 0 {
		return false
	}
	for _, tok := range a.proofTokens {
		if s.globalRetCount[tok] != 1 {
			continue
		}
		if _, inb := s.inboundTokens[tok]; inb {
			continue
		}
		if respOwner, hasResp := s.testRespOwner[tok]; hasResp {
			if respOwner == wIdx || respOwner == -2 {
				continue
			}
			return true
		}
		usedInWin := false
		for _, carrierIdx := range s.globalReqCarrier[tok] {
			if int(carrierIdx) == mIdx {
				continue
			}
			b := &s.slots[carrierIdx]
			if !b.validTimes || b.reqAt < a.resAt {
				continue
			}
			if b.reqAt >= winStart && b.reqAt <= winEnd {
				usedInWin = true
				break
			}
		}
		if !usedInWin {
			return true
		}
	}
	return false
}

// overlapMockStrictReqResNano returns strict request and response timestamps
// without letting PlaceOf shift reqAt to resAt on answer-placed pops or
// masking inverted clocks.
func overlapMockStrictReqResNano(mk *models.Mock) (reqAt, resAt int64, valid bool) {
	if mk == nil {
		return 0, 0, false
	}
	if !mk.Spec.ReqTimestampMock.IsZero() {
		reqAt = mk.Spec.ReqTimestampMock.UnixNano()
	} else if mk.Spec.HTTPReq != nil && !mk.Spec.HTTPReq.Timestamp.IsZero() {
		reqAt = mk.Spec.HTTPReq.Timestamp.UnixNano()
	} else if mk.Spec.HTTP2Req != nil && !mk.Spec.HTTP2Req.Timestamp.IsZero() {
		reqAt = mk.Spec.HTTP2Req.Timestamp.UnixNano()
	} else if mk.Spec.GRPCReq != nil && !mk.Spec.GRPCReq.Timestamp.IsZero() {
		reqAt = mk.Spec.GRPCReq.Timestamp.UnixNano()
	}
	if !mk.Spec.ResTimestampMock.IsZero() {
		resAt = mk.Spec.ResTimestampMock.UnixNano()
	} else if mk.Spec.HTTPResp != nil && !mk.Spec.HTTPResp.Timestamp.IsZero() {
		resAt = mk.Spec.HTTPResp.Timestamp.UnixNano()
	} else if mk.Spec.HTTP2Resp != nil && !mk.Spec.HTTP2Resp.Timestamp.IsZero() {
		resAt = mk.Spec.HTTP2Resp.Timestamp.UnixNano()
	} else if mk.Spec.GRPCResp != nil && !mk.Spec.GRPCResp.Timestamp.IsZero() {
		resAt = mk.Spec.GRPCResp.Timestamp.UnixNano()
	}
	if reqAt == 0 || resAt == 0 || resAt < reqAt {
		return 0, 0, false
	}
	return reqAt, resAt, true
}

func sortedMapKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isOverlapCompressedBinaryBody(headers map[string]string, body string) bool {
	if body == "" {
		return false
	}
	for _, k := range sortedMapKeys(headers) {
		v := headers[k]
		lk := strings.ToLower(k)
		lv := strings.ToLower(v)
		switch lk {
		case "content-encoding":
			if lv != "" && lv != "identity" {
				return true
			}
		case "content-type":
			if strings.Contains(lv, "octet-stream") ||
				strings.Contains(lv, "gzip") ||
				strings.Contains(lv, "protobuf") ||
				strings.Contains(lv, "grpc") ||
				strings.Contains(lv, "msgpack") ||
				strings.Contains(lv, "image/") ||
				strings.Contains(lv, "audio/") ||
				strings.Contains(lv, "video/") ||
				strings.Contains(lv, "pdf") ||
				strings.Contains(lv, "zip") {
				return true
			}
		}
	}
	if !utf8.ValidString(body) || strings.IndexByte(body, 0) >= 0 {
		return true
	}
	return false
}

func consumeTokenChainBytes(n int, bytesLeft *int) string {
	if n > overlapTokenMaxBytesPerMock {
		return "token_chain_size_bound"
	}
	*bytesLeft -= n
	if *bytesLeft < 0 {
		return "token_chain_size_bound"
	}
	return ""
}

func checkHTTPReqComplete(req *models.HTTPReq) string {
	if req == nil {
		return ""
	}
	if req.BodyRef.Path != "" || req.BodyRef.Size > 0 || req.BodyUndecoded || len(req.BodyRaw) > 0 || req.Binary != "" {
		return "token_chain_incomplete_payload"
	}
	if isOverlapCompressedBinaryBody(req.Header, req.Body) {
		return "token_chain_incomplete_payload"
	}
	for _, fd := range req.Form {
		for _, fc := range fd.FileContents {
			if len(fc) > 0 && (!utf8.Valid(fc) || strings.IndexByte(string(fc), 0) >= 0) {
				return "token_chain_incomplete_payload"
			}
		}
	}
	return ""
}

func checkHTTPRespComplete(resp *models.HTTPResp) string {
	if resp == nil {
		return ""
	}
	if resp.BodySkipped || resp.BodyUndecoded || len(resp.BodyRaw) > 0 || resp.Binary != "" {
		return "token_chain_incomplete_payload"
	}
	if isOverlapCompressedBinaryBody(resp.Header, resp.Body) {
		return "token_chain_incomplete_payload"
	}
	return ""
}

func checkGRPCMsgsComplete(msgs []models.GrpcLengthPrefixedMessage) string {
	for _, msg := range msgs {
		if msg.MessageLength > 0 && msg.DecodedData == "" {
			return "token_chain_incomplete_payload"
		}
		if msg.DecodedData != "" && (!utf8.ValidString(msg.DecodedData) || strings.IndexByte(msg.DecodedData, 0) >= 0) {
			return "token_chain_incomplete_payload"
		}
	}
	return ""
}

func isSkippedRequestHeader(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if lk == "" {
		return true
	}
	switch lk {
	case "cookie", "host", "user-agent", "accept", "accept-encoding",
		"accept-language", "accept-charset", "content-type", "content-length",
		"connection", "keep-alive", "cache-control", "pragma", "origin",
		"referer", "upgrade", "te", "via", "forwarded", "transfer-encoding",
		"expect", "date", "if-modified-since", "if-unmodified-since",
		":authority", ":method", ":scheme", ":path":
		return true
	}
	if strings.HasPrefix(lk, "x-forwarded-") || strings.HasPrefix(lk, "sec-") || strings.HasPrefix(lk, "grpc-") {
		return true
	}
	return false
}

func stripAuthScheme(val string) string {
	trimmed := strings.TrimSpace(val)
	sp := strings.IndexByte(trimmed, ' ')
	if sp <= 0 {
		return trimmed
	}
	scheme := strings.ToLower(trimmed[:sp])
	switch scheme {
	case "bearer", "basic", "digest", "token", "apikey", "api-key", "aws4-hmac-sha256":
		return strings.TrimSpace(trimmed[sp+1:])
	}
	return trimmed
}

// extractInboundTestRequestTokens collects whole tokens from a test case's
// inbound request (URL path+query values, headers, form values, body, gRPC).
// Returns "" on success or a non-empty fallback reason on incomplete/over-cap.
func extractInboundTestRequestTokens(tc *models.TestCase, out map[string]struct{}, bytesLeft *int) string {
	if tc == nil {
		return "token_chain_incomplete_payload"
	}
	if reason := checkHTTPReqComplete(&tc.HTTPReq); reason != "" {
		return reason
	}
	if tc.HTTPReq.URL != "" {
		if reason := scanURLPathAndQueryValues(tc.HTTPReq.URL, out, bytesLeft); reason != "" {
			return reason
		}
	}
	for _, k := range sortedMapKeys(tc.HTTPReq.URLParams) {
		if reason := scanTextForTokens(tc.HTTPReq.URLParams[k], false, out, bytesLeft); reason != "" {
			return reason
		}
	}
	for _, k := range sortedMapKeys(tc.HTTPReq.Header) {
		v := tc.HTTPReq.Header[k]
		if reason := scanTextForTokens(v, false, out, bytesLeft); reason != "" {
			return reason
		}
	}
	for _, fd := range tc.HTTPReq.Form {
		for _, v := range fd.Values {
			if reason := scanTextForTokens(v, false, out, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, fc := range fd.FileContents {
			if len(fc) > 0 {
				if reason := scanTextForTokens(string(fc), false, out, bytesLeft); reason != "" {
					return reason
				}
			}
		}
	}
	if tc.HTTPReq.Body != "" {
		if reason := scanStructuredBody(tc.HTTPReq.Body, out, bytesLeft); reason != "" {
			return reason
		}
	}

	if tc.GrpcReq.Headers.PseudoHeaders != nil {
		for _, k := range sortedMapKeys(tc.GrpcReq.Headers.PseudoHeaders) {
			if reason := scanTextForTokens(tc.GrpcReq.Headers.PseudoHeaders[k], false, out, bytesLeft); reason != "" {
				return reason
			}
		}
	}
	if tc.GrpcReq.Headers.OrdinaryHeaders != nil {
		for _, k := range sortedMapKeys(tc.GrpcReq.Headers.OrdinaryHeaders) {
			if reason := scanTextForTokens(tc.GrpcReq.Headers.OrdinaryHeaders[k], false, out, bytesLeft); reason != "" {
				return reason
			}
		}
	}
	if !tc.GrpcReq.NoMessages {
		msgs := tc.GrpcReq.AllMessages()
		if reason := checkGRPCMsgsComplete(msgs); reason != "" {
			return reason
		}
		for _, msg := range msgs {
			if msg.DecodedData != "" {
				if reason := scanProtoscopeValues(msg.DecodedData, out, bytesLeft); reason != "" {
					return reason
				}
			}
		}
	}
	return ""
}

// extractTestResponseTokens collects eligible tokens from a test case's own
// recorded HTTP/gRPC response body (used by response-attribution Guards 2a and 2b).
func extractTestResponseTokens(tc *models.TestCase, out map[string]struct{}, bytesLeft *int) string {
	if tc == nil {
		return "token_chain_incomplete_payload"
	}
	if reason := checkHTTPRespComplete(&tc.HTTPResp); reason != "" {
		return reason
	}
	if tc.HTTPResp.Body != "" {
		if reason := scanStructuredBody(tc.HTTPResp.Body, out, bytesLeft); reason != "" {
			return reason
		}
	}
	if tc.GrpcResp.OmittedMessages > 0 || tc.GrpcResp.BodySkipped {
		return "token_chain_incomplete_payload"
	}
	if !tc.GrpcResp.NoMessages {
		msgs := tc.GrpcResp.AllMessages()
		if reason := checkGRPCMsgsComplete(msgs); reason != "" {
			return reason
		}
		for _, msg := range msgs {
			if msg.DecodedData != "" {
				if reason := scanProtoscopeValues(msg.DecodedData, out, bytesLeft); reason != "" {
					return reason
				}
			}
		}
	}
	return ""
}

// extractMockAnswerTokens scans a mock's recorded answer.
//   - allOut receives tokens from BOTH headers/trailers AND body/rows (for
//     global uniqueness count).
//   - proofOut receives tokens from body/rows ONLY (NEVER answer headers or
//     trailers, excluding Set-Cookie and structural headers).
func extractMockAnswerTokens(mk *models.Mock, allOut, proofOut map[string]struct{}, bytesLeft *int) string {
	if mk == nil {
		return "token_chain_incomplete_payload"
	}
	if len(mk.Spec.PostgresRequestsV2) > 0 || len(mk.Spec.PostgresResponsesV2) > 0 {
		return "token_chain_incomplete_payload"
	}
	addBoth := func(tok string) {
		allOut[tok] = struct{}{}
		proofOut[tok] = struct{}{}
	}
	bodyTmp := make(map[string]struct{}, 32)
	flushBody := func() {
		for tok := range bodyTmp {
			addBoth(tok)
		}
		clear(bodyTmp)
	}

	if resp := mk.Spec.HTTPResp; resp != nil {
		if reason := checkHTTPRespComplete(resp); reason != "" {
			return reason
		}
		// Headers count toward uniqueness only, NEVER as proof.
		for _, k := range sortedMapKeys(resp.Header) {
			if reason := scanTextForTokens(resp.Header[k], false, allOut, bytesLeft); reason != "" {
				return reason
			}
		}
		if resp.Body != "" {
			if reason := scanStructuredBody(resp.Body, bodyTmp, bytesLeft); reason != "" {
				return reason
			}
			flushBody()
		}
	}

	if resp := mk.Spec.HTTP2Resp; resp != nil {
		if isOverlapCompressedBinaryBody(resp.Headers, resp.Body) {
			return "token_chain_incomplete_payload"
		}
		for _, k := range sortedMapKeys(resp.Headers) {
			if reason := scanTextForTokens(resp.Headers[k], false, allOut, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, k := range sortedMapKeys(resp.Trailers) {
			if reason := scanTextForTokens(resp.Trailers[k], false, allOut, bytesLeft); reason != "" {
				return reason
			}
		}
		if resp.Body != "" {
			if reason := scanStructuredBody(resp.Body, bodyTmp, bytesLeft); reason != "" {
				return reason
			}
			flushBody()
		}
	}

	if resp := mk.Spec.GRPCResp; resp != nil {
		if resp.OmittedMessages > 0 || resp.BodySkipped {
			return "token_chain_incomplete_payload"
		}
		for _, k := range sortedMapKeys(resp.Headers.OrdinaryHeaders) {
			if reason := scanTextForTokens(resp.Headers.OrdinaryHeaders[k], false, allOut, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, k := range sortedMapKeys(resp.Trailers.OrdinaryHeaders) {
			if reason := scanTextForTokens(resp.Trailers.OrdinaryHeaders[k], false, allOut, bytesLeft); reason != "" {
				return reason
			}
		}
		if !resp.NoMessages {
			msgs := resp.AllMessages()
			if reason := checkGRPCMsgsComplete(msgs); reason != "" {
				return reason
			}
			for _, msg := range msgs {
				if msg.DecodedData != "" {
					if reason := scanProtoscopeValues(msg.DecodedData, bodyTmp, bytesLeft); reason != "" {
						return reason
					}
				}
			}
			flushBody()
		}
	}

	// Reuse battle-tested protocol answer decoders from overlap_answer_evidence.go
	// (handling PostgresV3 binary/B64/arrays, MySQL value+pointer, Mongo
	// OP_MSG { SectionSingle msg: ... } minus $clusterTime, Redis/Generic base64).
	if pg := mk.Spec.PostgresV3; pg != nil && pg.Query != nil && pg.Query.Response != nil {
		var scalars []string
		truncated := false
		extractPlacePostgresV3Scalars(pg, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		if truncated {
			return "token_chain_size_bound"
		}
		if reason := scanProtocolScalars(scalars, bodyTmp, bytesLeft); reason != "" {
			return reason
		}
		flushBody()
	}

	if len(mk.Spec.MySQLResponses) > 0 {
		var scalars []string
		truncated := false
		extractPlaceMySQLScalars(mk.Spec.MySQLResponses, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		if truncated {
			return "token_chain_size_bound"
		}
		if reason := scanProtocolScalars(scalars, bodyTmp, bytesLeft); reason != "" {
			return reason
		}
		flushBody()
	}

	if len(mk.Spec.MongoResponses) > 0 {
		var scalars []string
		truncated := false
		extractPlaceMongoScalars(mk.Spec.MongoResponses, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		if truncated {
			return "token_chain_size_bound"
		}
		if reason := scanProtocolScalars(scalars, bodyTmp, bytesLeft); reason != "" {
			return reason
		}
		flushBody()
	}

	if len(mk.Spec.GenericResponses) > 0 {
		if reason := checkGenericPayloadsUTF8(mk.Spec.GenericResponses); reason != "" {
			return reason
		}
		var scalars []string
		truncated := false
		if mk.Kind == models.REDIS {
			extractPlaceRedisScalars(mk.Spec.GenericResponses, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		} else {
			extractPlaceGenericPayloadScalars(mk.Spec.GenericResponses, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		}
		if truncated {
			return "token_chain_incomplete_payload"
		}
		if reason := scanProtocolScalars(scalars, bodyTmp, bytesLeft); reason != "" {
			return reason
		}
		flushBody()
	}

	return ""
}

// extractMockRequestTokens extracts eligible carrier tokens from a mock's
// recorded request while skipping structural headers (Cookie, Host, User-Agent,
// Accept*, Content-Type), URL/JSON keys, Mongo metadata ($clusterTime), and
// SQL skeletons/keywords/table/column names (BindValues/literals only).
func extractMockRequestTokens(mk *models.Mock, out map[string]struct{}, bytesLeft *int) string {
	if mk == nil {
		return "token_chain_incomplete_payload"
	}
	if len(mk.Spec.PostgresRequestsV2) > 0 || len(mk.Spec.PostgresResponsesV2) > 0 {
		return "token_chain_incomplete_payload"
	}

	if req := mk.Spec.HTTPReq; req != nil {
		if reason := checkHTTPReqComplete(req); reason != "" {
			return reason
		}
		if req.URL != "" {
			if reason := scanURLPathAndQueryValues(req.URL, out, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, k := range sortedMapKeys(req.URLParams) {
			if reason := scanTextForTokens(req.URLParams[k], false, out, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, k := range sortedMapKeys(req.Header) {
			if isSkippedRequestHeader(k) {
				continue
			}
			v := req.Header[k]
			if strings.EqualFold(k, "authorization") || strings.EqualFold(k, "proxy-authorization") {
				v = stripAuthScheme(v)
			}
			if reason := scanTextForTokens(v, false, out, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, fd := range req.Form {
			for _, v := range fd.Values {
				if reason := scanTextForTokens(v, false, out, bytesLeft); reason != "" {
					return reason
				}
			}
			for _, fc := range fd.FileContents {
				if len(fc) > 0 {
					if reason := scanTextForTokens(string(fc), false, out, bytesLeft); reason != "" {
						return reason
					}
				}
			}
		}
		if req.Body != "" {
			if reason := scanStructuredBody(req.Body, out, bytesLeft); reason != "" {
				return reason
			}
		}
	}

	if req := mk.Spec.HTTP2Req; req != nil {
		if isOverlapCompressedBinaryBody(req.Headers, req.Body) {
			return "token_chain_incomplete_payload"
		}
		if req.URL != "" {
			if reason := scanURLPathAndQueryValues(req.URL, out, bytesLeft); reason != "" {
				return reason
			}
		}
		for _, k := range sortedMapKeys(req.Headers) {
			if isSkippedRequestHeader(k) {
				continue
			}
			v := req.Headers[k]
			if strings.EqualFold(k, "authorization") || strings.EqualFold(k, "proxy-authorization") {
				v = stripAuthScheme(v)
			}
			if reason := scanTextForTokens(v, false, out, bytesLeft); reason != "" {
				return reason
			}
		}
		if req.Body != "" {
			if reason := scanStructuredBody(req.Body, out, bytesLeft); reason != "" {
				return reason
			}
		}
	}

	if req := mk.Spec.GRPCReq; req != nil {
		for _, k := range sortedMapKeys(req.Headers.OrdinaryHeaders) {
			if isSkippedRequestHeader(k) {
				continue
			}
			v := req.Headers.OrdinaryHeaders[k]
			if strings.EqualFold(k, "authorization") || strings.EqualFold(k, "proxy-authorization") {
				v = stripAuthScheme(v)
			}
			if reason := scanTextForTokens(v, false, out, bytesLeft); reason != "" {
				return reason
			}
		}
		if !req.NoMessages {
			msgs := req.AllMessages()
			if reason := checkGRPCMsgsComplete(msgs); reason != "" {
				return reason
			}
			for _, msg := range msgs {
				if msg.DecodedData != "" {
					if reason := scanProtoscopeValues(msg.DecodedData, out, bytesLeft); reason != "" {
						return reason
					}
				}
			}
		}
	}

	// PostgresV3: BindValues + Literals ONLY (NEVER SQLNormalized, SQL
	// keywords, table names, or column identifiers).
	if pg := mk.Spec.PostgresV3; pg != nil && pg.Query != nil {
		var scalars []string
		truncated := false
		for _, bv := range pg.Query.BindValues {
			extractPlacePostgresCell(bv.Value, 0, &scalars, overlapTokenMaxTokensPerMock, &truncated)
			if truncated {
				return "token_chain_size_bound"
			}
		}
		for _, lit := range pg.Query.Literals {
			extractPlacePostgresCell(lit.Value, 0, &scalars, overlapTokenMaxTokensPerMock, &truncated)
			if truncated {
				return "token_chain_size_bound"
			}
		}
		if reason := scanProtocolScalars(scalars, out, bytesLeft); reason != "" {
			return reason
		}
	}

	// MySQL: StmtExecutePacket params + QueryPacket/StmtPreparePacket quoted
	// literals ONLY (value AND pointer types; never SQL table/column names).
	if len(mk.Spec.MySQLRequests) > 0 {
		var scalars []string
		truncated := false
		for _, r := range mk.Spec.MySQLRequests {
			extractMySQLReqScalars(r.Message, &scalars, overlapTokenMaxTokensPerMock, &truncated)
			if truncated {
				return "token_chain_size_bound"
			}
		}
		if reason := scanProtocolScalars(scalars, out, bytesLeft); reason != "" {
			return reason
		}
	}

	// Mongo: OP_MSG/OP_QUERY/OP_INSERT/OP_UPDATE/OP_DELETE/OP_GET_MORE (value
	// AND pointer types), skipping protocol metadata ($clusterTime etc.).
	if len(mk.Spec.MongoRequests) > 0 {
		var scalars []string
		truncated := false
		extractMongoReqScalars(mk.Spec.MongoRequests, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		if truncated {
			return "token_chain_incomplete_payload"
		}
		if reason := scanProtocolScalars(scalars, out, bytesLeft); reason != "" {
			return reason
		}
	}

	// Redis / Generic requests (with base64 decoding).
	if len(mk.Spec.GenericRequests) > 0 {
		if reason := checkGenericPayloadsUTF8(mk.Spec.GenericRequests); reason != "" {
			return reason
		}
		var scalars []string
		truncated := false
		if mk.Kind == models.REDIS {
			extractPlaceRedisScalars(mk.Spec.GenericRequests, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		} else {
			extractPlaceGenericPayloadScalars(mk.Spec.GenericRequests, &scalars, overlapTokenMaxTokensPerMock, &truncated)
		}
		if truncated {
			return "token_chain_incomplete_payload"
		}
		if reason := scanProtocolScalars(scalars, out, bytesLeft); reason != "" {
			return reason
		}
	}

	return ""
}

func checkGenericPayloadsUTF8(payloads []models.Payload) string {
	for _, p := range payloads {
		for _, msg := range p.Message {
			if msg.Data == "" || strings.EqualFold(msg.Type, "base64") {
				continue
			}
			if !utf8.ValidString(msg.Data) || strings.IndexByte(msg.Data, 0) >= 0 {
				return "token_chain_incomplete_payload"
			}
		}
	}
	return ""
}

func extractMySQLReqScalars(msg any, out *[]string, limit int, truncated *bool) {
	if msg == nil || *truncated {
		return
	}
	switch m := msg.(type) {
	case *mysql.StmtExecutePacket:
		if m != nil {
			for _, p := range m.Parameters {
				extractPlaceMySQLVal(p.Value, out, limit, truncated)
			}
		}
	case mysql.StmtExecutePacket:
		for _, p := range m.Parameters {
			extractPlaceMySQLVal(p.Value, out, limit, truncated)
		}
	case *mysql.QueryPacket:
		if m != nil && m.Query != "" {
			extractSQLQuotedAndNumericLiterals(m.Query, out, limit, truncated)
		}
	case mysql.QueryPacket:
		if m.Query != "" {
			extractSQLQuotedAndNumericLiterals(m.Query, out, limit, truncated)
		}
	case *mysql.StmtPreparePacket:
		if m != nil && m.Query != "" {
			extractSQLQuotedAndNumericLiterals(m.Query, out, limit, truncated)
		}
	case mysql.StmtPreparePacket:
		if m.Query != "" {
			extractSQLQuotedAndNumericLiterals(m.Query, out, limit, truncated)
		}
	case map[string]any:
		if q, ok := m["query"].(string); ok && q != "" {
			extractSQLQuotedAndNumericLiterals(q, out, limit, truncated)
		}
	}
}

func extractMongoReqScalars(reqs []models.MongoRequest, out *[]string, limit int, truncated *bool) {
	walkDoc := func(raw string) {
		if raw == "" || *truncated {
			return
		}
		if len(raw) > overlapTokenMaxBytesPerMock {
			*truncated = true
			return
		}
		jsonBody := raw
		if strings.Contains(raw, "SectionSingle") || strings.Contains(raw, "SectionSequence") {
			jsonBody = extractOverlapMongoSectionJSON(raw)
		}
		if jsonBody == "" {
			return
		}
		dec := json.NewDecoder(strings.NewReader(jsonBody))
		dec.UseNumber()
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			*truncated = true
			return
		}
		for drop := range overlapPlaceProtocolMetaKeys {
			delete(doc, drop)
		}
		// Drop Mongo command/collection-name top-level keys (e.g. "find": "orders",
		// "$db": "shop") so collection names never act as carrier tokens.
		for _, cmdKey := range []string{"find", "insert", "update", "delete", "aggregate", "count", "distinct", "getMore", "findAndModify", "$db", "collection"} {
			if _, isStr := doc[cmdKey].(string); isStr {
				delete(doc, cmdKey)
			}
		}
		walkPlaceJSONScalars(doc, out, limit, truncated)
	}

	for _, r := range reqs {
		if *truncated {
			return
		}
		switch m := r.Message.(type) {
		case *models.MongoOpMessage:
			if m != nil {
				for _, sec := range m.Sections {
					walkDoc(sec)
				}
			}
		case models.MongoOpMessage:
			for _, sec := range m.Sections {
				walkDoc(sec)
			}
		case *models.MongoOpQuery:
			if m != nil {
				walkDoc(m.Query)
			}
		case models.MongoOpQuery:
			walkDoc(m.Query)
		case *models.MongoOpInsert:
			if m != nil {
				for _, d := range m.Documents {
					walkDoc(d)
				}
			}
		case models.MongoOpInsert:
			for _, d := range m.Documents {
				walkDoc(d)
			}
		case *models.MongoOpUpdate:
			if m != nil {
				walkDoc(m.Selector)
				walkDoc(m.Update)
			}
		case models.MongoOpUpdate:
			walkDoc(m.Selector)
			walkDoc(m.Update)
		case *models.MongoOpDelete:
			if m != nil {
				walkDoc(m.Selector)
			}
		case models.MongoOpDelete:
			walkDoc(m.Selector)
		case *models.MongoOpGetMore:
			if m != nil && m.CursorID != 0 {
				appendPlaceScalar(out, limit, strconv.FormatInt(m.CursorID, 10), truncated)
			}
		case models.MongoOpGetMore:
			if m.CursorID != 0 {
				appendPlaceScalar(out, limit, strconv.FormatInt(m.CursorID, 10), truncated)
			}
		case map[string]any:
			if rawSec, ok := m["sections"].([]any); ok {
				for _, s := range rawSec {
					if str, ok := s.(string); ok {
						walkDoc(str)
					}
				}
			}
		}
	}
}

// extractSQLQuotedAndNumericLiterals extracts single-quoted SQL string literals
// ('...') and standalone >=8-digit numeric literals from a SQL query without
// ever scanning SQL keywords, table names, or column identifiers.
func extractSQLQuotedAndNumericLiterals(sql string, out *[]string, limit int, truncated *bool) {
	n := len(sql)
	for i := 0; i < n; {
		if len(*out) >= limit {
			*truncated = true
			return
		}
		if sql[i] == '\'' {
			i++
			var sb strings.Builder
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						sb.WriteByte('\'')
						i += 2
						continue
					}
					i++
					break
				}
				sb.WriteByte(sql[i])
				i++
			}
			if sb.Len() >= overlapTokenMinLen {
				appendPlaceScalar(out, limit, sb.String(), truncated)
			}
			continue
		}
		// Standalone >= 8-digit integer literal (e.g. WHERE id = 10000001).
		if sql[i] >= '0' && sql[i] <= '9' {
			prevOK := i == 0 || (!isSQLIdentChar(sql[i-1]) && sql[i-1] != '$')
			start := i
			for i < n && sql[i] >= '0' && sql[i] <= '9' {
				i++
			}
			nextOK := i == n || !isSQLIdentChar(sql[i])
			if prevOK && nextOK && i-start >= overlapTokenMinLen {
				appendPlaceScalar(out, limit, sql[start:i], truncated)
			}
			continue
		}
		i++
	}
}

func isSQLIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func scanProtocolScalars(scalars []string, out map[string]struct{}, bytesLeft *int) string {
	for _, s := range scalars {
		if s == "" {
			continue
		}
		if reason := consumeTokenChainBytes(len(s), bytesLeft); reason != "" {
			return reason
		}
		if reason := scanWholeTokens(s, out); reason != "" {
			return reason
		}
	}
	return ""
}

// scanURLPathAndQueryValues extracts tokens from URL path segments (after
// stripping scheme and host) and query parameter values only (never hostnames
// or parameter keys).
func scanURLPathAndQueryValues(rawURL string, out map[string]struct{}, bytesLeft *int) string {
	if reason := consumeTokenChainBytes(len(rawURL), bytesLeft); reason != "" {
		return reason
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return scanWholeTokens(rawURL, out)
	}
	if u.Path != "" {
		for _, seg := range strings.Split(u.Path, "/") {
			if seg == "" {
				continue
			}
			if reason := scanWholeTokens(seg, out); reason != "" {
				return reason
			}
			if strings.IndexByte(seg, '%') >= 0 {
				if dec, err := url.PathUnescape(seg); err == nil && dec != seg {
					if reason := scanWholeTokens(dec, out); reason != "" {
						return reason
					}
				}
			}
		}
	}
	if u.RawQuery != "" {
		vals, err := url.ParseQuery(u.RawQuery)
		if err == nil {
			keys := make([]string, 0, len(vals))
			for k := range vals {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				for _, v := range vals[k] {
					if reason := scanWholeTokens(v, out); reason != "" {
						return reason
					}
				}
			}
		}
	}
	return ""
}

// scanStructuredBody scans JSON (single document or NDJSON stream, checking
// io.EOF and skipping keys/protocol metadata), URL-encoded form values, or
// plain text. Cut JSON ('{' or '[' that fails decode) returns incomplete.
func scanStructuredBody(body string, out map[string]struct{}, bytesLeft *int) string {
	if body == "" {
		return ""
	}
	if reason := consumeTokenChainBytes(len(body), bytesLeft); reason != "" {
		return reason
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	looksJSON := trimmed[0] == '{' || trimmed[0] == '['
	if looksJSON {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		decodedAny := false
		for {
			var root any
			err := dec.Decode(&root)
			if err == io.EOF {
				break
			}
			if err != nil {
				return "token_chain_incomplete_payload"
			}
			decodedAny = true
			if reason := walkTokenChainJSON(root, 0, out); reason != "" {
				return reason
			}
		}
		if !decodedAny {
			return "token_chain_incomplete_payload"
		}
		return ""
	}
	// Form-urlencoded body (e.g. "grant_type=client_credentials&token=tok-..."):
	// scan values only so form keys never act as tokens.
	if strings.IndexByte(trimmed, '=') >= 0 && !strings.ContainsAny(trimmed, " \t\r\n") {
		if vals, err := url.ParseQuery(trimmed); err == nil && len(vals) > 0 {
			keys := make([]string, 0, len(vals))
			for k := range vals {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				for _, v := range vals[k] {
					if reason := scanWholeTokens(v, out); reason != "" {
						return reason
					}
				}
			}
			return ""
		}
	}
	return scanWholeTokens(body, out)
}

func walkTokenChainJSON(v any, depth int, out map[string]struct{}) string {
	if depth > overlapTokenMaxJSONDepth {
		return "token_chain_incomplete_payload"
	}
	switch val := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if _, skip := overlapPlaceProtocolMetaKeys[k]; skip {
				continue
			}
			if reason := walkTokenChainJSON(val[k], depth+1, out); reason != "" {
				return reason
			}
		}
	case []any:
		for _, item := range val {
			if reason := walkTokenChainJSON(item, depth+1, out); reason != "" {
				return reason
			}
		}
	case string:
		if val == "" {
			return ""
		}
		return scanWholeTokens(val, out)
	case json.Number:
		return scanWholeTokens(val.String(), out)
	}
	return ""
}

// scanProtoscopeValues extracts scalar values from gRPC protoscope text
// without scanning field numbers or wire framing keywords.
func scanProtoscopeValues(decoded string, out map[string]struct{}, bytesLeft *int) string {
	if decoded == "" {
		return ""
	}
	if reason := consumeTokenChainBytes(len(decoded), bytesLeft); reason != "" {
		return reason
	}
	var scalars []string
	truncated := false
	extractPlaceGRPCDecodedScalars(decoded, &scalars, overlapTokenMaxTokensPerMock, &truncated)
	if truncated {
		return "token_chain_size_bound"
	}
	for _, s := range scalars {
		if reason := scanWholeTokens(s, out); reason != "" {
			return reason
		}
	}
	return ""
}

func scanTextForTokens(s string, forceJSON bool, out map[string]struct{}, bytesLeft *int) string {
	if s == "" {
		return ""
	}
	if forceJSON {
		return scanStructuredBody(s, out, bytesLeft)
	}
	if reason := consumeTokenChainBytes(len(s), bytesLeft); reason != "" {
		return reason
	}
	return scanWholeTokens(s, out)
}

// scanWholeTokens extracts whole eligible tokens (>= 8 chars) using Unicode
// rune boundaries (e.g. "e-acute + abcd1234" is one non-ASCII word and never
// yields the substring "abcd1234"), and stores strings.Clone(tok) so hydrated
// payload backing arrays can be GC'd immediately.
func scanWholeTokens(s string, out map[string]struct{}) string {
	n := len(s)
	for i := 0; i < n; {
		r, sz := utf8.DecodeRuneInString(s[i:])
		if !isOverlapTokenRune(r) {
			i += sz
			continue
		}
		start := i
		hasNonASCII := false
		for i < n {
			r, sz = utf8.DecodeRuneInString(s[i:])
			if !isOverlapTokenRune(r) {
				break
			}
			if r >= utf8.RuneSelf {
				hasNonASCII = true
			}
			i += sz
		}
		if hasNonASCII {
			continue
		}
		raw := s[start:i]
		tok := strings.Trim(raw, ".-")
		if len(tok) < overlapTokenMinLen || len(tok) > overlapTokenMaxLen {
			continue
		}
		if isOverlapTokenExcluded(tok) {
			continue
		}
		if _, exists := out[tok]; !exists {
			if len(out) >= overlapTokenMaxTokensPerMock {
				return "token_chain_size_bound"
			}
			out[strings.Clone(tok)] = struct{}{}
		}
	}
	return ""
}

func isOverlapTokenRune(r rune) bool {
	if r < utf8.RuneSelf {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.'
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isOverlapTokenExcluded rejects short strings, repeated characters, dates and
// timestamps (including negative UTC offset fractional tails and SQL space
// timestamps), everyday words, hostnames, SQL table/column identifiers,
// cloud regions, versions, and status words.
func isOverlapTokenExcluded(tok string) bool {
	if len(tok) < overlapTokenMinLen || len(tok) > overlapTokenMaxLen {
		return true
	}
	if isOverlapRepeatedChar(tok) {
		return true
	}
	// Fast path before Lower/date-layout parsing: a valid 3-segment JWT is
	// always accepted; any other string without ASCII digits is a plain word,
	// identifier, or header and cannot be a generated token.
	if strings.HasPrefix(tok, "eyJ") && strings.Count(tok, ".") == 2 && len(tok) >= 20 {
		return false
	}
	hasDigit := false
	for i := 0; i < len(tok); i++ {
		if tok[i] >= '0' && tok[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return true
	}
	low := strings.ToLower(tok)
	if overlapExcludedWords[low] {
		return true
	}
	if isOverlapDateOrTimestamp(tok) {
		return true
	}
	if isOverlapEverydayWordOrHost(tok, low) {
		return true
	}
	return false
}

func isOverlapRepeatedChar(s string) bool {
	c0 := s[0]
	for i := 1; i < len(s); i++ {
		if s[i] != c0 {
			return false
		}
	}
	return true
}

// isOverlapEverydayWordOrHost rejects hostnames/domains, IPv4 addresses,
// semantic versions, cloud regions/availability zones, everyday words,
// table/column names, numbered hosts (e.g. "orders-svc-02"), year-tagged
// tables (e.g. "orders_2024"), and price/tier labels (e.g. "gold-tier-3").
// Only strings with concrete generated-token or ID structure pass.
func isOverlapEverydayWordOrHost(tok, low string) bool {
	// Valid 3-segment JWT (eyJ...) is always a real token.
	if strings.HasPrefix(tok, "eyJ") && strings.Count(tok, ".") == 2 && len(tok) >= 20 {
		return false
	}

	// Plain words, snake_case table/column names, status words, MIME types,
	// Title-Case headers, PascalCase error names, and camelCase identifiers
	// have zero digits.
	hasDigit := false
	for i := 0; i < len(tok); i++ {
		if tok[i] >= '0' && tok[i] <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return true
	}

	// Dotted hostnames, domains, IPv4 addresses, and dotted version strings.
	if strings.IndexByte(low, '.') >= 0 {
		if isOverlapIPv4(low) || isOverlapDomainOrVersion(low) {
			return true
		}
	}

	// Cloud region and availability-zone names (e.g. us-east-1, us-east-1a,
	// ap-south-1b, us-central1-a).
	if isOverlapCloudRegion(low) {
		return true
	}

	return !looksLikeOverlapGeneratedToken(low)
}

// looksLikeOverlapGeneratedToken requires a concrete generated-ID or token
// shape so numbered hosts ("orders-svc-02"), zones ("us-east-1a"), year-tagged
// tables ("orders_2024", "events_20241226"), and tier/plan labels
// ("gold-tier-3", "worker-node-12") never pass as Step (2b) proof.
func looksLikeOverlapGeneratedToken(low string) bool {
	if isOverlapUUID(low) {
		return true
	}
	mixedSegs := 0
	mixedSegDigits := 0
	i := 0
	n := len(low)
	for i < n {
		for i < n && (low[i] == '-' || low[i] == '_' || low[i] == '.' || low[i] == ':' || low[i] == '/') {
			i++
		}
		start := i
		for i < n && low[i] != '-' && low[i] != '_' && low[i] != '.' && low[i] != ':' && low[i] != '/' {
			i++
		}
		seg := low[start:i]
		if len(seg) == 0 {
			continue
		}
		letters, digits, transitions := 0, 0, 0
		allHex := true
		prevKind := 0 // 1=letter, 2=digit
		curDigitRun := 0
		digitRunStart := -1
		for j := 0; j < len(seg); j++ {
			b := seg[j]
			isDig := b >= '0' && b <= '9'
			isLet := b >= 'a' && b <= 'z'
			if isDig {
				digits++
				if curDigitRun == 0 {
					digitRunStart = j
				}
				curDigitRun++
				if prevKind == 1 {
					transitions++
				}
				prevKind = 2
			} else {
				if curDigitRun >= 6 && !isOverlapCalendarDigitRun(seg[digitRunStart:j]) {
					return true
				}
				curDigitRun = 0
				if isLet {
					letters++
					if b > 'f' {
						allHex = false
					}
					if prevKind == 2 {
						transitions++
					}
					prevKind = 1
				} else {
					allHex = false
					prevKind = 0
				}
			}
		}
		if curDigitRun >= 6 && !isOverlapCalendarDigitRun(seg[digitRunStart:]) {
			return true
		}
		// Single high-entropy alphanumeric segment (e.g. ObjectId, ULID, hex,
		// base64url/nanoid token): accept >= 3 letter/digit transitions,
		// mixed hex with >= 2 transitions (e.g. 8-char UUID prefix "ab12cdef"),
		// or >= 12-char mixed hex with >= 3 digits (rejecting non-hex machine
		// and table names like "server01a", "region12east",
		// "orders2024archive", "region12eastcoast", "customer42account",
		// "3tier2024").
		if len(seg) >= 8 && letters >= 2 && digits >= 2 {
			if transitions >= 3 ||
				(allHex && transitions >= 2) ||
				(allHex && len(seg) >= 12 && digits >= 3) {
				return true
			}
		}
		if allHex && len(seg) >= 4 && letters >= 1 && digits >= 1 && transitions >= 2 {
			mixedSegs++
			mixedSegDigits += digits
		}
	}
	// Multi-segment mixed hex code such as "tok-a1b2-c3d4" or "a1b2-c3d4"
	// (rejecting machine names like "rack12-node03", "k8s-node12", "db01-web02").
	return mixedSegs >= 2 && mixedSegDigits >= 3
}

func isOverlapUUID(low string) bool {
	if len(low) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		b := low[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if b != '-' {
				return false
			}
			continue
		}
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

// isOverlapCalendarDigitRun rejects 6-digit YYYYMM, 8-digit YYYYMMDD,
// 14-digit YYYYMMDDHHMMSS, and 10/13/16/19-digit Unix epochs embedded inside
// table or partition names (e.g. "orders_202412", "events_20241226").
func isOverlapCalendarDigitRun(d string) bool {
	n := len(d)
	if n == 6 {
		yr, _ := strconv.Atoi(d[0:4])
		mo, _ := strconv.Atoi(d[4:6])
		return yr >= 1970 && yr <= 2100 && mo >= 1 && mo <= 12
	}
	return isOverlapDateOrTimestamp(d)
}

func isOverlapIPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if len(p) == 0 || len(p) > 3 || !isAllDigits(p) {
			return false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return false
		}
	}
	return true
}

func isOverlapDomainOrVersion(low string) bool {
	parts := strings.Split(low, ".")
	if len(parts) < 2 {
		return false
	}
	last := parts[len(parts)-1]
	if overlapDomainTLDs[last] {
		return true
	}
	// Version strings like v1.2.3, 1.2.3, go1.24.0, 1.2.3-rc1, http-1.1.
	first := strings.TrimLeft(parts[0], "abcdefghijklmnopqrstuvwxyz-_")
	if first != "" && isAllDigits(first) && len(first) <= 4 {
		allShort := true
		for _, p := range parts[1:] {
			core := p
			if dash := strings.IndexByte(core, '-'); dash >= 0 {
				core = core[:dash]
			}
			if len(core) == 0 || len(core) > 4 || !isAllDigits(core) {
				allShort = false
				break
			}
		}
		if allShort {
			return true
		}
	}
	return false
}

func isOverlapCloudRegion(low string) bool {
	parts := strings.Split(low, "-")
	if len(parts) < 3 || len(parts) > 4 {
		return false
	}
	switch parts[0] {
	case "us", "eu", "ap", "ca", "sa", "me", "af", "cn", "il", "asia", "europe", "australia":
	default:
		return false
	}
	last := parts[len(parts)-1]
	// AWS region ("us-east-1") or AZ ("us-east-1a").
	if len(last) == 1 && last[0] >= '0' && last[0] <= '9' {
		return true
	}
	if len(last) == 2 && last[0] >= '0' && last[0] <= '9' && last[1] >= 'a' && last[1] <= 'z' {
		return true
	}
	// GCP AZ ("us-central1-a", "europe-west1-b").
	if len(last) == 1 && last[0] >= 'a' && last[0] <= 'z' {
		prev := parts[len(parts)-2]
		if len(prev) >= 2 && prev[len(prev)-1] >= '0' && prev[len(prev)-1] <= '9' {
			return true
		}
	}
	return false
}

var overlapDomainTLDs = map[string]bool{
	"local": true, "internal": true, "test": true, "localhost": true,
	"example": true, "invalid": true, "com": true, "net": true, "org": true,
	"io": true, "dev": true, "app": true, "svc": true, "cluster": true,
	"lan": true, "home": true, "arpa": true, "gov": true, "edu": true,
	"co": true, "uk": true, "in": true, "de": true, "ai": true,
}

// isOverlapDateOrTimestamp rejects ISO-8601 dates/timestamps, SQL space
// timestamps, negative/positive UTC offset fractional tails,
// YYYY_MM_DD / DD-MM-YYYY / MM-DD-YYYY, compact YYYYMMDD[HHMMSS], and Unix
// epoch seconds/ms/us/ns (2000..2100).
func isOverlapDateOrTimestamp(s string) bool {
	n := len(s)
	// YYYY-MM-DD, YYYY.MM.DD, YYYY_MM_DD (optionally followed by T/space/_/- time).
	if n >= 10 && isAllDigits(s[0:4]) && (s[4] == '-' || s[4] == '.' || s[4] == '_') &&
		isAllDigits(s[5:7]) && s[7] == s[4] && isAllDigits(s[8:10]) {
		yr, _ := strconv.Atoi(s[0:4])
		mo, _ := strconv.Atoi(s[5:7])
		dy, _ := strconv.Atoi(s[8:10])
		if yr >= 1970 && yr <= 2100 && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
			if n == 10 || s[10] == 'T' || s[10] == 't' || s[10] == ' ' || s[10] == '_' || s[10] == '-' {
				return true
			}
		}
	}
	// DD-MM-YYYY, MM-DD-YYYY, DD.MM.YYYY, MM.DD.YYYY, DD_MM_YYYY.
	if n == 10 && isAllDigits(s[0:2]) && (s[2] == '-' || s[2] == '.' || s[2] == '_') &&
		isAllDigits(s[3:5]) && s[5] == s[2] && isAllDigits(s[6:10]) {
		a, _ := strconv.Atoi(s[0:2])
		b, _ := strconv.Atoi(s[3:5])
		yr, _ := strconv.Atoi(s[6:10])
		if yr >= 1970 && yr <= 2100 && ((a >= 1 && a <= 31 && b >= 1 && b <= 12) || (a >= 1 && a <= 12 && b >= 1 && b <= 31)) {
			return true
		}
	}
	// Pure digits: compact YYYYMMDD / YYYYMMDDHHMMSS or Unix epoch.
	if isAllDigits(s) {
		if n == 8 || n == 14 {
			yr, _ := strconv.Atoi(s[0:4])
			mo, _ := strconv.Atoi(s[4:6])
			dy, _ := strconv.Atoi(s[6:8])
			if yr >= 1970 && yr <= 2100 && mo >= 1 && mo <= 12 && dy >= 1 && dy <= 31 {
				return true
			}
		}
		if n == 10 || n == 13 || n == 16 || n == 19 {
			if sec, err := strconv.ParseInt(s[:10], 10, 64); err == nil && sec >= 946684800 && sec <= 4102444800 {
				return true
			}
		}
	}
	// Fractional-second tail split from an ISO/SQL timestamp, including
	// negative/positive UTC offsets (e.g. "00.123456789Z", "12.123-05",
	// "12.123456-0500", "12.123+0530").
	if n >= 6 && isAllDigits(s[0:2]) && s[2] == '.' {
		tail := s[3:]
		tail = strings.TrimSuffix(strings.TrimSuffix(tail, "Z"), "z")
		if len(tail) > 3 {
			if idx := strings.LastIndexAny(tail, "-+"); idx > 0 {
				off := tail[idx+1:]
				if (len(off) == 2 || len(off) == 4) && isAllDigits(off) {
					tail = tail[:idx]
				}
			}
		}
		if len(tail) >= 3 && isAllDigits(tail) {
			return true
		}
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999-07",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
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

var overlapExcludedWords = map[string]bool{
	"accepted":            true,
	"application":         true,
	"approved":            true,
	"authorized":          true,
	"available":           true,
	"bad_gateway":         true,
	"bad-gateway":         true,
	"bad_request":         true,
	"bad-request":         true,
	"canceled":            true,
	"cancelled":           true,
	"complete":            true,
	"completed":           true,
	"confirmed":           true,
	"conflict":            true,
	"connected":           true,
	"continue":            true,
	"declined":            true,
	"deferred":            true,
	"delivered":           true,
	"disabled":            true,
	"duplicate":           true,
	"encoding":            true,
	"finished":            true,
	"forbidden":           true,
	"inactive":            true,
	"in_progress":         true,
	"in-progress":         true,
	"internal":            true,
	"keep-alive":          true,
	"keep_alive":          true,
	"localhost":           true,
	"modified":            true,
	"multipart":           true,
	"no-cache":            true,
	"no_cache":            true,
	"no-store":            true,
	"no_store":            true,
	"not_found":           true,
	"not-found":           true,
	"not_modified":        true,
	"not-modified":        true,
	"partially":           true,
	"permanent":           true,
	"processing":          true,
	"protocol":            true,
	"published":           true,
	"received":            true,
	"redirect":            true,
	"rejected":            true,
	"released":            true,
	"replaced":            true,
	"request":             true,
	"required":            true,
	"resolved":            true,
	"response":            true,
	"retrying":            true,
	"rollback":            true,
	"scheduled":           true,
	"selected":            true,
	"service_unavailable": true,
	"service-unavailable": true,
	"standard":            true,
	"succeeded":           true,
	"successful":          true,
	"suspended":           true,
	"temporary":           true,
	"timed_out":           true,
	"timed-out":           true,
	"unauthorized":        true,
	"unavailable":         true,
	"undefined":           true,
	"unhealthy":           true,
	"unprocessable":       true,
	"unverified":          true,
	"validated":           true,
	"verified":            true,
	"127.0.0.1":           true,
}
