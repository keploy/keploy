package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

var (
	ruleADateRe    = regexp.MustCompile(`(^|[^0-9])(?:19|20)\d{2}[-_/]?(?:0[1-9]|1[0-2])[-_/]?(?:0[1-9]|[12]\d|3[01])($|[^0-9])`)
	ruleAUUIDRe    = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	ruleALongHexRe = regexp.MustCompile(`(?i)(?:^|[:/_-])([0-9a-f]{8,})\b`)

	// outsideRuleABypassFastPathForTest disables the cached pool-meta,
	// single-pass releasedHit, and identical-payload dedup optimizations so
	// differential tests can prove bit-for-bit parity against the full scan.
	outsideRuleABypassFastPathForTest atomic.Bool
)

type genericReqPayloadSig struct {
	typ  string
	data string
}

func genericSingleReqSig(m *models.Mock) (genericReqPayloadSig, bool) {
	if m == nil || genericMockHasRequestMask(m) || len(m.Spec.GenericRequests) != 1 || len(m.Spec.GenericRequests[0].Message) != 1 {
		return genericReqPayloadSig{}, false
	}
	msg := m.Spec.GenericRequests[0].Message[0]
	return genericReqPayloadSig{typ: msg.Type, data: msg.Data}, true
}

func genericSingleRespSig(m *models.Mock) (genericReqPayloadSig, bool) {
	if m == nil || len(m.Spec.GenericResponses) != 1 || len(m.Spec.GenericResponses[0].Message) != 1 {
		return genericReqPayloadSig{}, false
	}
	msg := m.Spec.GenericResponses[0].Message[0]
	return genericReqPayloadSig{typ: msg.Type, data: msg.Data}, true
}

// isOutsideShortEntityID reports whether s is a short letter-prefixed entity
// code (1-3 ASCII letters followed by digits, len <= 8, e.g. U7, U11, C42)
// so SQL Server gap reads for another customer code never cross onto U7's row.
func isOutsideShortEntityID(s string) bool {
	if len(s) < 2 || len(s) > 8 {
		return false
	}
	i := 0
	for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
		i++
	}
	if i == 0 || i > 3 || i == len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// tryGenericOutsideExactDiskMock checks the on-disk app-start index for an
// exact outside recording before falling back to in-memory used repeats.
func tryGenericOutsideExactDiskMock(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	sentReq *sentRequest,
	isRead bool,
) ([]models.Payload, bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if mockDb == nil || len(reqBuff) == 0 || !integrations.OutsideTestView(mockDb) {
		return nil, false
	}
	if integrations.MockReplaySession(mockDb) && integrations.ExactServing(mockDb) {
		return nil, false
	}
	total := totalBytes(reqBuff)
	if total == 0 {
		return nil, false
	}
	var keys []string
	if total <= 64*1024 {
		raw := joinChunksBounded(reqBuff, total)
		keys = []string{sha256HexKey("g:eq:", raw)}
	}
	h := sha256.New()
	for _, chunk := range reqBuff {
		var lb [8]byte
		binary.LittleEndian.PutUint64(lb[:], uint64(len(chunk)))
		_, _ = h.Write(lb[:])
		_, _ = h.Write(chunk)
	}
	reqKey := hex.EncodeToString(h.Sum(nil))
	matched, err := integrations.FindExactAppStartDiskMock(mockDb, integrations.AppStartDiskLookup{
		Kind:       models.GENERIC,
		Keys:       keys,
		RequestKey: reqKey,
		Equal: func(cand *models.Mock) bool {
			if cand == nil || cand.Kind != models.GENERIC || len(cand.Spec.GenericRequests) == 0 || len(cand.Spec.GenericResponses) == 0 {
				return false
			}
			if models.IsMessageDelivery(cand) {
				return false
			}
			if !isRead && (cand.TestModeInfo.Lifetime == models.LifetimePerTest || cand.TestModeInfo.IsFiltered) {
				return false
			}
			nc := util.NewNoiseChecker(cand.Noise)
			return sentReq.isRecorded(cand.Spec.GenericRequests, nc, false)
		},
		IsRead: isRead,
		Logger: logger,
	})
	if err != nil || matched == nil {
		return nil, false
	}
	responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
	copy(responseMock, matched.Spec.GenericResponses)
	responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
	if t := learn.TrackerFrom(ctx); t != nil {
		if in := integrations.InFlightOf(ctx); in != nil {
			t.ServedMockIn(matched, in)
		} else {
			t.ServedMock(matched)
		}
	}
	stateServed(ctx, matched, reqBuff)
	return responseMock, true
}

func genericExactOutsideLookupKeys(liveRaw []byte) []string {
	if len(liveRaw) == 0 {
		return nil
	}
	keys := make([]string, 0, 5)
	addKey := func(k string) {
		for _, prev := range keys {
			if prev == k {
				return
			}
		}
		keys = append(keys, k)
	}
	addKey(sha256HexKey("g:eq:", liveRaw))
	// MS-TDS SQL_BATCH (0x01), RPC (0x03), or TMGR (0x0e): go-mssqldb toggles
	// header status reset bits 0x08 / 0x10 across pooled connections on both
	// reads and writes; probe the cleared/set variants so O(1) keyed lookup
	// matches exact recorded queries across connections.
	if len(liveRaw) >= 16 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x0e) &&
		liveRaw[4] == 0x00 && liveRaw[5] == 0x00 && liveRaw[7] == 0x00 {
		baseStatus := liveRaw[1] &^ 0x18
		for _, st := range []byte{baseStatus, baseStatus | 0x08, baseStatus | 0x10} {
			if st == liveRaw[1] {
				continue
			}
			alt := make([]byte, len(liveRaw))
			copy(alt, liveRaw)
			alt[1] = st
			addKey(sha256HexKey("g:eq:", alt))
		}
		if norm, ok := normalizeTDSForColdCache(liveRaw); ok {
			addKey(sha256HexKey("g:tds:", norm))
		}
	}
	return keys
}

func genericExactOutsideBytesMatch(recRaw, liveRaw []byte) bool {
	if bytes.Equal(recRaw, liveRaw) {
		return true
	}
	if len(recRaw) >= 16 && len(recRaw) == len(liveRaw) &&
		(liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x0e) &&
		recRaw[0] == liveRaw[0] &&
		(recRaw[1]&^0x18) == (liveRaw[1]&^0x18) &&
		bytes.Equal(recRaw[2:], liveRaw[2:]) {
		return true
	}
	return false
}

// findGenericRecordedSetExactOutside resolves a byte-for-byte recorded
// between-tests call (read or write) across ALL pauses 1..9 via O(1) keyed
// RecordedSet lookup (RangeRecordedSetByKeys), covering pauses evicted from
// the resident UnfilteredWindow RAM while never serving another test's own
// recording. Ordering
// exact unmarked bytes first, present pause first, then recorded order.
func findGenericRecordedSetExactOutside(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	isRead bool,
	refused map[any]struct{},
) (chosen *models.Mock, newlyClaimed bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if mockDb == nil || len(reqBuff) == 0 || genericBeforeFirstTest(mockDb) {
		return nil, false
	}
	if integrations.MockReplaySession(mockDb) && integrations.ExactServing(mockDb) {
		return nil, false
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > 64*1024 {
		return nil, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	keys := genericExactOutsideLookupKeys(liveRaw)
	if len(keys) == 0 {
		return nil, false
	}
	echo, echoEp, _, _ := getGenericDynamicEcho(mockDb)
	if echo != nil && len(refused) == 0 && echo.isExactDiskOwnedEmpty(echoEp, keys[0]) {
		return nil, false
	}

	handshakeBySig := make(map[genericReqPayloadSig]bool, 2)
	visited := 0
	sawNonOwnedSkip := false
	var matches []*models.Mock
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			sawNonOwnedSkip = true
			return false
		}
		m, err := load()
		if err != nil {
			sawNonOwnedSkip = true
			return true
		}
		if m == nil || m.Kind != models.GENERIC {
			return true
		}
		if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 {
			return true
		}
		visited++
		if genericMockHasRequestMask(m) || models.IsMessageDelivery(m) || hasGenericMorePagesMark(m.Spec.GenericResponses) {
			sawNonOwnedSkip = true
			return true
		}
		if refused != nil && isRefusedMock(refused, m) {
			sawNonOwnedSkip = true
			return true
		}
		if outsideMockOwnedByTestWithHandshakeCache(mockDb, m, handshakeBySig) || !genericOutsideMockBelongsToNoTest(mockDb, m) {
			return true
		}
		recRaw, okRec := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
		if !okRec || !genericExactOutsideBytesMatch(recRaw, liveRaw) {
			sawNonOwnedSkip = true
			return true
		}
		matches = append(matches, m)
		return true
	}

	usedIdx, err := integrations.RangeRecordedSetByKeys(mockDb, models.GENERIC, keys, visit)
	if err != nil {
		return nil, false
	}
	if !usedIdx {
		if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
			usedIdx, err = integrations.RangeRecordedSetByKeys(base, models.GENERIC, keys, visit)
			if err != nil || !usedIdx {
				return nil, false
			}
		} else {
			return nil, false
		}
	}
	if len(matches) == 0 {
		if echo != nil && visited >= 32 && !sawNonOwnedSkip && len(refused) == 0 {
			echo.setExactDiskOwnedEmpty(echoEp, keys[0])
		}
		return nil, false
	}
	if len(matches) > 1 {
		slices.SortStableFunc(matches, func(a, b *models.Mock) int {
			if earlierRecordedGeneric(a, b) {
				return -1
			}
			if earlierRecordedGeneric(b, a) {
				return 1
			}
			return 0
		})
	}

	root := unwrapGenericBaseDB(mockDb)
	if root == nil {
		root = mockDb
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(root)
	var curMatches, otherMatches []*models.Mock
	if hasP && schedP != nil && curP > 0 {
		for _, m := range matches {
			if rp, placed := integrations.RecordingPauseIndex(schedP, m); placed && rp == curP {
				curMatches = append(curMatches, m)
			} else {
				otherMatches = append(otherMatches, m)
			}
		}
	} else {
		otherMatches = matches
	}

	if isRead {
		if len(matches) >= 2 {
			firstResp := matches[0].Spec.GenericResponses
			diff := false
			for i := 1; i < len(matches); i++ {
				if !sameGenericResponses(firstResp, matches[i].Spec.GenericResponses) {
					diff = true
					break
				}
			}
			if diff {
				won, claimed := pickGenericPollReadCandidate(mockDb, matches, nil)
				return won, claimed
			}
		}
		for _, list := range [][]*models.Mock{curMatches, otherMatches} {
			for _, m := range list {
				if !isOutsideServedOnDB(mockDb, m) && !integrations.IsRecordingUsed(mockDb, m) && !integrations.IsOutsidePoolUsed(mockDb, m.Name) {
					return m, true
				}
			}
		}
		if len(curMatches) > 0 {
			return curMatches[0], false
		}
		return otherMatches[0], false
	}

	// Write: claim an unused exact recording (present pause first, then other
	// pauses in recorded order). If all exact matches are already spent, repeat
	// ONLY bare receipts (or at app start).
	for _, list := range [][]*models.Mock{curMatches, otherMatches} {
		for _, m := range list {
			if isOutsideServedOnDB(mockDb, m) || integrations.IsRecordingUsed(mockDb, m) || integrations.IsOutsidePoolUsed(mockDb, m.Name) {
				continue
			}
			if tryClaimOutsideServedOnDB(mockDb, m) {
				return m, true
			}
		}
	}
	atStart := genericIsAtAppStart(mockDb, false)
	for _, list := range [][]*models.Mock{curMatches, otherMatches} {
		for i := len(list) - 1; i >= 0; i-- {
			m := list[i]
			if atStart || integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, genericCanonicalAnswerBytesForPause(m)) {
				return m, false
			}
		}
	}
	return nil, false
}

// genericOpenOwnGuard enforces the recorded-ID-first invariant at ONE place
// ahead of every non-exact open-test own-recording door (text, prepared, RPC,
// body-key, masked exact, answered-own repeat, last-door, and masked own
// fallback): when the live call's business key/ID is recorded in this shape
// OUTSIDE the open test (in any pause or another test, in RAM or on disk), an
// open test's own recording of a DIFFERENT ID must step aside so only a row of
// that exact ID (or refusal) answers the call. Open-test own recordings of the
// SAME ID, and calls whose ID is recorded nowhere, remain allowed.
type genericOpenOwnGuard struct {
	prepDone                bool
	rawOK                   bool
	liveRaw                 []byte
	isHandshake             bool
	partsOK                 bool
	liveParts               genericBodyKeyParts
	liveShapeOK             bool
	liveShape               GenericShapeBucketLive
	appMadeLoaded           bool
	appMade                 *genericShapeAppMadeInfo
	outsideDone             bool
	hasOutside              bool
	neverRecordedMaskedRead bool
	outsideSource           uint8 // 1=exact, 2=bodykey, 3=shapebucket, 4=smallscan
}

func (g *genericOpenOwnGuard) ensurePrep(mockDb integrations.MockMemDb, reqBuff [][]byte) {
	if g.prepDone {
		return
	}
	g.prepDone = true
	if mockDb == nil || len(reqBuff) == 0 {
		return
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > genericBodyKeyMaxBytes {
		return
	}
	g.liveRaw = joinChunksBounded(reqBuff, total)
	g.rawOK = true
	g.isHandshake = isGenericOutsideHandshakeOrLogin(g.liveRaw)
	if g.isHandshake {
		return
	}
	g.liveParts, g.partsOK = extractGenericBodyKeyParts(g.liveRaw)
}

func (g *genericOpenOwnGuard) candidateMatchesLiveID(mockDb integrations.MockMemDb, cand *models.Mock, reqBuff [][]byte, baseOpts dynamicval.Options, bgPool []*models.Mock) bool {
	if cand == nil || !g.rawOK {
		return false
	}
	// Use recordedPayloadsBytes (NOT mockRecordedRawBounded) so >256 KiB binary
	// recordings are skipped BEFORE base64 decoding.
	recRaw, okRec := recordedPayloadsBytes(cand.Spec.GenericRequests, maxGenericDynamicValBytes)
	if !okRec || len(recRaw) == 0 {
		return false
	}
	if genericExactOutsideBytesMatch(recRaw, g.liveRaw) {
		return true
	}
	if genericMockHasRequestMask(cand) {
		if !g.liveShapeOK {
			g.liveShape, g.liveShapeOK = ExtractGenericShapeBucketLive(reqBuff, g.liveRaw, nil, genericLiveLoginHash(mockDb))
		}
		if g.liveShapeOK && g.liveShape.ShapeKey != "" {
			if !g.appMadeLoaded {
				g.appMadeLoaded = true
				if len(bgPool) >= 2 {
					g.appMade = getOrBuildGenericShapeAppMadeInfo(mockDb, g.liveShape.ShapeKey, bgPool, nil)
				}
				if g.appMade == nil {
					g.appMade = getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, g.liveShape.ShapeKey, bgPool)
				}
			}
			if sh, recSlots, okM := extractGenericMarkedReadShapeAndSlots(cand); okM && sh == g.liveShape.ShapeKey && len(recSlots) == len(g.liveShape.Slots) {
				if okSlots, sum := genericMarkedRowUnmarkedSlotsAllowedWithAppMade(cand, nil, nil, recSlots, g.liveShape.Slots, baseOpts, g.appMade); okSlots && sum.HasClearDecision && !sum.HasClearMismatch {
					return true
				}
			}
		}
	}
	if g.partsOK {
		if candParts, okCand := extractGenericBodyKeyParts(recRaw); okCand {
			return candParts.primaryKey == g.liveParts.primaryKey
		}
		return false
	}
	if g.outsideSource == 3 && g.liveShapeOK {
		return genericReadCandidateSafeSlotsMatch(nil, nil, cand, g.liveShape, true, nil)
	}
	return false
}

func (g *genericOpenOwnGuard) outsideCandidateFitsLive(
	mockDb integrations.MockMemDb,
	idxAll *integrations.ShapeBucketIndex,
	c *models.Mock,
	baseOpts dynamicval.Options,
) bool {
	if c == nil || c.Kind != models.GENERIC || len(c.Spec.GenericRequests) == 0 {
		return false
	}
	if integrations.OwnedByOpenTest(mockDb, c) {
		return false
	}
	if !genericMockHasRequestMask(c) {
		if g.partsOK {
			cRaw, okR := recordedPayloadsBytes(c.Spec.GenericRequests, maxGenericDynamicValBytes)
			if !okR {
				return false
			}
			cParts, okP := extractGenericBodyKeyParts(cRaw)
			if !okP || cParts.primaryKey != g.liveParts.primaryKey {
				return false
			}
		}
		if g.liveShapeOK {
			return genericReadCandidateSafeSlotsMatch(mockDb, idxAll, c, g.liveShape, true, nil)
		}
		return false
	}
	if !g.liveShapeOK || g.liveShape.ShapeKey == "" {
		return false
	}
	sh, recSlots, okM := extractGenericMarkedReadShapeAndSlots(c)
	if !okM || sh != g.liveShape.ShapeKey || len(recSlots) != len(g.liveShape.Slots) {
		return false
	}
	if !g.appMadeLoaded {
		g.appMadeLoaded = true
		g.appMade = getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, g.liveShape.ShapeKey, nil)
	}
	okSlots, sum := genericMarkedRowUnmarkedSlotsAllowedWithAppMade(c, nil, nil, recSlots, g.liveShape.Slots, baseOpts, g.appMade)
	return okSlots && sum.HasClearDecision && !sum.HasClearMismatch
}

func (g *genericOpenOwnGuard) ensureOutsideChecked(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	baseOpts dynamicval.Options,
	bgPool []*models.Mock,
) {
	if g.outsideDone {
		return
	}
	g.outsideDone = true
	if !g.rawOK || g.isHandshake {
		return
	}
	// 1. O(1) whole-set exact-request lookup across ALL pauses and tests.
	if len(g.liveRaw) <= 64*1024 {
		if keys := genericExactOutsideLookupKeys(g.liveRaw); len(keys) > 0 {
			foundExact := false
			visit := func(_ string, load func() (*models.Mock, error)) bool {
				if ctx != nil && ctx.Err() != nil {
					return false
				}
				m, err := load()
				if err != nil || m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
					return true
				}
				if integrations.OwnedByOpenTest(mockDb, m) {
					return true
				}
				mRaw, okM := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
				if okM && genericExactOutsideBytesMatch(mRaw, g.liveRaw) {
					foundExact = true
					return false
				}
				return true
			}
			used, err := integrations.RangeAllRecordedSetByKeys(mockDb, models.GENERIC, keys, visit)
			if err == nil && !used {
				if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
					used, err = integrations.RangeAllRecordedSetByKeys(base, models.GENERIC, keys, visit)
				}
			}
			if err == nil && !used {
				used, err = integrations.RangeRecordedSetByKeys(mockDb, models.GENERIC, keys, visit)
				if err == nil && !used {
					if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
						_, _ = integrations.RangeRecordedSetByKeys(base, models.GENERIC, keys, visit)
					}
				}
			}
			if foundExact {
				g.hasOutside = true
				g.outsideSource = 1
				return
			}
		}
	}
	// 2. O(1) whole-set BodyKeyIndex primary-key hit outside open test (covers
	// unmarked TDS Batch/RPC/OPENJSON + Generic JSON/text, reads + writes,
	// UUIDs + plain numbers + strings, in RAM or on disk, M0 == M0-hook).
	bkAvailable := false
	maskedPool := genericPoolPredominantlyRequestMasked(bgPool)
	if g.partsOK && g.liveParts.hasCoarse && !maskedPool {
		var hit bool
		hit, bkAvailable = tryGenericBodyKeyAllRecordedOutsidePrimaryHit(ctx, logger, mockDb, g.liveParts, bgPool)
		if hit {
			g.hasOutside = true
			g.outsideSource = 2
			return
		}
		if len(bgPool) > 0 {
			hitPool, poolAvail := tryGenericBodyKeyPoolOutsidePrimaryHit(ctx, logger, mockDb, g.liveParts, bgPool)
			if hitPool {
				g.hasOutside = true
				g.outsideSource = 2
				return
			}
			if poolAvail {
				bkAvailable = true
			}
		}
	}
	// 3. O(1) whole-set ShapeBucketIndex check covering BOTH unmarked AND
	// per-place request-masked recordings across all pauses and tests (even
	// when bgPool is empty and no pause schedule exists), including bounded
	// GiantBucket probing (MaxLooks: 16).
	if !g.liveShapeOK {
		g.liveShape, g.liveShapeOK = ExtractGenericShapeBucketLive(reqBuff, g.liveRaw, nil, genericLiveLoginHash(mockDb))
	}
	sbCovered := false
	if g.liveShapeOK && g.liveShape.ShapeKey != "" {
		if !g.appMadeLoaded && genericLiveHasUUIDSlot(g.liveShape.Slots) {
			if len(bgPool) >= 2 {
				g.appMadeLoaded = true
				g.appMade = getOrBuildGenericShapeAppMadeInfo(mockDb, g.liveShape.ShapeKey, bgPool, nil)
			}
			if g.appMade == nil && g.liveShape.IsTDS && len(bgPool) > 0 {
				g.appMadeLoaded = true
				g.appMade = getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, g.liveShape.ShapeKey, bgPool)
			}
		}
		var idxAll *integrations.ShapeBucketIndex
		var okIdx bool
		useUnifiedMaskedTDS := g.liveShape.IsTDS && !g.liveShape.IsWrite && maskedPool
		if useUnifiedMaskedTDS {
			idxAll, okIdx = getOrBuildGenericShapeBucketIndexModeWithAppMade(ctx, mockDb, "open_guard", g.liveShape, true, g.appMade, nil, bgPool)
		} else {
			idxAll, okIdx = getOrBuildGenericAllWithMaskedShapeBucketIndex(ctx, mockDb, g.liveShape, bgPool)
		}
		if okIdx && idxAll != nil && idxAll.NumRecs >= 2 {
			qOpts := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, g.liveShape.LoginHash, false)
			qOpts.RefuseUnknownUUID = true
			qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
			res := idxAll.Query(g.liveShape.Slots, qOpts)
			if !res.UseSlowPath && !idxAll.HasVariableArity && !res.UUIDPositionDroppedForSize {
				sbCovered = true
				if res.NeverRecorded {
					if useUnifiedMaskedTDS && !idxAll.AllAnswersEqual && !genericLiveMatchesInboundPair(g.liveShape, baseOpts) {
						bound := false
						if echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb); echo != nil && echo.hasBoundLiveSlot(scopeKey, hasScope, g.liveShape.Slots) {
							bound = true
						}
						if !bound {
							g.neverRecordedMaskedRead = true
						}
					}
				} else {
					root := unwrapGenericRootDB(mockDb)
					if root == nil {
						root = mockDb
					}
					hydrate := makeGenericAllRecordedHydrator(mockDb, root, genericBeforeFirstTest(mockDb), bgPool)
					if len(res.Candidates) > 0 {
						limit := len(res.Candidates)
						if limit > 16 {
							limit = 16
						}
						for _, ri := range res.Candidates[:limit] {
							nm := idxAll.RecName(ri)
							if nm == "" {
								continue
							}
							c, errH := hydrate(nm)
							if errH != nil || c == nil {
								continue
							}
							if g.outsideCandidateFitsLive(mockDb, idxAll, c, baseOpts) {
								g.hasOutside = true
								g.outsideSource = 3
								return
							}
						}
					} else if res.GiantBucket {
						claimOpts := integrations.ShapeBucketClaimOpts{MaxLooks: 16, RepeatableRead: true}
						claimRes, errC := idxAll.ClaimNextOrderedDetailed(ctx, res.BucketSig, g.liveShape.Slots, qOpts, claimOpts, nil,
							func(_ uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
								if name == "" {
									return integrations.ShapeBucketClaimSkipCaller, nil
								}
								c, errH := hydrate(name)
								if errH != nil || c == nil {
									return integrations.ShapeBucketClaimSkipCaller, nil
								}
								if g.outsideCandidateFitsLive(mockDb, idxAll, c, baseOpts) {
									return integrations.ShapeBucketClaimWonKeepUnspent, nil
								}
								return integrations.ShapeBucketClaimSkipCaller, nil
							},
						)
						if errC == nil && claimRes.Won {
							g.hasOutside = true
							g.outsideSource = 3
							return
						}
					}
				}
			}
		}
		// 3b. O(1) inverted clear-slot index for legacy/in-doubt masked
		// recordings in bgPool (which parse Undecided for ShapeBucketIndex).
		if len(bgPool) > 0 && (!sbCovered || !useUnifiedMaskedTDS) {
			if marked := getOrBuildGenericMarkedReadList(ctx, mockDb, g.liveShape.ShapeKey, bgPool); len(marked) > 0 {
				cands := marked
				if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
					if mp := echo.getOrBuildSharedMarkedReads(ctx, mockDb, echoEp, bgPool); mp != nil {
						if sIdx := mp.byShapeIdx[g.liveShape.ShapeKey]; sIdx != nil {
							if !g.appMadeLoaded {
								g.appMadeLoaded = true
								g.appMade = sIdx.appMade
							}
							if len(marked) > genericShapeBucketBigShapeThreshold && !sIdx.allPureMasked {
								cands = sIdx.lookup(marked, g.liveShape.Slots)
							}
						}
					}
				}
				if !g.appMadeLoaded {
					g.appMadeLoaded = true
					g.appMade = getOrBuildGenericShapeAppMadeInfo(mockDb, g.liveShape.ShapeKey, bgPool, nil)
				}
				limit := len(cands)
				if limit > 32 {
					limit = 32
				}
				for _, e := range cands[:limit] {
					if g.outsideCandidateFitsLive(mockDb, nil, e.mock, baseOpts) {
						g.hasOutside = true
						g.outsideSource = 3
						return
					}
				}
			}
		}
	}
	// 4. Small-set fallback (lightweight tests, pause-free multi-test sets, or
	// pools with <= 256 recordings where BodyKey/ShapeBucket did not cover
	// legacy/masked entries).
	if sbCovered && (bkAvailable || (g.liveShapeOK && g.liveShape.IsTDS && !g.liveShape.IsWrite && maskedPool)) {
		return
	}
	checkCand := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return false
		}
		if integrations.OwnedByOpenTest(mockDb, m) {
			return false
		}
		if genericMockHasRequestMask(m) {
			return g.outsideCandidateFitsLive(mockDb, nil, m, baseOpts)
		}
		mRaw, okM := recordedPayloadsBytes(m.Spec.GenericRequests, maxGenericDynamicValBytes)
		if !okM || len(mRaw) == 0 {
			return false
		}
		if genericExactOutsideBytesMatch(mRaw, g.liveRaw) {
			return true
		}
		if g.partsOK && g.liveParts.hasCoarse {
			if mParts, okP := extractGenericBodyKeyParts(mRaw); okP && mParts.primaryKey == g.liveParts.primaryKey {
				return true
			}
		}
		return false
	}
	if len(bgPool) > 0 && len(bgPool) <= 256 {
		for _, m := range bgPool {
			if checkCand(m) {
				g.hasOutside = true
				g.outsideSource = 4
				return
			}
		}
	}
	rootDb := unwrapGenericBaseDB(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	scanned := 0
	foundSmall := false
	visitSmall := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		scanned++
		if scanned > 256 {
			return false
		}
		m, err := load()
		if err != nil {
			return true
		}
		if checkCand(m) {
			foundSmall = true
			return false
		}
		return true
	}
	if _, hasAll := rootDb.(integrations.AllRecordedSetRanger); hasAll {
		_, _ = integrations.RangeAllRecordedSet(rootDb, visitSmall)
	} else if _, hasRec := rootDb.(integrations.RecordedSetRanger); hasRec {
		_, _ = integrations.RangeRecordedSet(rootDb, models.GENERIC, visitSmall)
	}
	if foundSmall {
		g.hasOutside = true
		g.outsideSource = 4
	}
}

func (g *genericOpenOwnGuard) blocksOwnCandidate(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	baseOpts dynamicval.Options,
	bgPool []*models.Mock,
	cand *models.Mock,
) bool {
	if g == nil || mockDb == nil || cand == nil || len(reqBuff) == 0 {
		return false
	}
	if integrations.IsOutsideTest(mockDb) || integrations.OutsideTestView(mockDb) || integrations.MockReplaySession(mockDb) {
		return false
	}
	if !genericExactMatching(mockDb) {
		return false
	}
	if !integrations.OwnedByOpenTest(mockDb, cand) {
		return false
	}
	g.ensurePrep(mockDb, reqBuff)
	if !g.rawOK || g.isHandshake {
		return false
	}
	// If the candidate own recording itself has the exact same business ID as
	// the live call, it is a row of this exact ID and never needs a
	// RecordedSet query.
	if g.candidateMatchesLiveID(mockDb, cand, reqBuff, baseOpts, bgPool) {
		return false
	}
	g.ensureOutsideChecked(ctx, logger, mockDb, reqBuff, baseOpts, bgPool)
	if g.neverRecordedMaskedRead && genericMockHasRequestMask(cand) {
		return true
	}
	if !g.hasOutside {
		return false
	}
	// Re-check ShapeBucket-based ID equality if ensureOutsideChecked just
	// populated liveShape (non-BodyKey protocol).
	if g.outsideSource == 3 && g.candidateMatchesLiveID(mockDb, cand, reqBuff, baseOpts, bgPool) {
		return false
	}
	return true
}

// genericMarkedRowBlockedByRecordedElsewhere
// a noise-marked recording steps aside ONLY when ANOTHER unmarked recording of
// the same shape fits this live call without needing a mark (every non-date
// field equal, dates by the clock rule; any pause, also inside a test, also on
// disk). No ID-shape regex or minimum length: short IDs (42/43) count like
// UUIDs, and values from answers or other fields never cause false refusals.
func genericMarkedRowBlockedByRecordedElsewhere(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	cand *models.Mock,
	reqBuff [][]byte,
	liveRaw []byte,
	baseOpts dynamicval.Options,
) bool {
	if mockDb == nil || cand == nil || !genericMockHasRequestMask(cand) {
		return false
	}
	if len(liveRaw) == 0 {
		total := totalBytes(reqBuff)
		if total == 0 || total > 64*1024 {
			return false
		}
		liveRaw = joinChunksBounded(reqBuff, total)
	}
	recRaw, okRec := recordedPayloadsBytes(cand.Spec.GenericRequests, 64*1024)
	if okRec && genericExactOutsideBytesMatch(recRaw, liveRaw) {
		return false
	}
	// 1. O(1) whole-set exact-request lookup across ALL pauses and ALL tests
	// (including on disk via RangeAllRecordedSetByKeys / RangeRecordedSetByKeys).
	if keys := genericExactOutsideLookupKeys(liveRaw); len(keys) > 0 {
		foundElsewhere := false
		visit := func(name string, load func() (*models.Mock, error)) bool {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if name != "" && name == cand.Name {
				return true
			}
			m, err := load()
			if err != nil || m == nil || m.Kind != models.GENERIC || m.Name == cand.Name {
				return true
			}
			if genericMockHasRequestMask(m) || len(m.Spec.GenericRequests) == 0 {
				return true
			}
			mRaw, okM := recordedPayloadsBytes(m.Spec.GenericRequests, 64*1024)
			if okM && genericExactOutsideBytesMatch(mRaw, liveRaw) {
				foundElsewhere = true
				return false
			}
			return true
		}
		used, err := integrations.RangeAllRecordedSetByKeys(mockDb, models.GENERIC, keys, visit)
		if err == nil && !used {
			if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
				used, err = integrations.RangeAllRecordedSetByKeys(base, models.GENERIC, keys, visit)
			}
		}
		if err == nil && !used {
			used, err = integrations.RangeRecordedSetByKeys(mockDb, models.GENERIC, keys, visit)
			if err == nil && !used {
				if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
					_, _ = integrations.RangeRecordedSetByKeys(base, models.GENERIC, keys, visit)
				}
			}
		}
		if ctx != nil && ctx.Err() != nil {
			return true
		}
		if foundElsewhere {
			return true
		}
	}
	// 2. O(1) whole-set unmarked ShapeBucketIndex check (same shape, every
	// non-date slot equal, date slots by clock rule; any pause, also inside a
	// test, also on disk). Built once per (RecordedSetGen, ShapeKey).
	if len(reqBuff) == 0 {
		reqBuff = [][]byte{liveRaw}
	}
	live, okLive := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(mockDb))
	if !okLive || live.ShapeKey == "" {
		return false
	}
	if genericWholeShapeHasNoUnmarked(mockDb, live.ShapeKey) {
		return false
	}
	idxAll, okIdx := getOrBuildGenericAllUnmarkedShapeBucketIndex(ctx, mockDb, live)
	if okIdx && idxAll != nil {
		if idxAll.NumRecs == 0 {
			return false
		}
		if idxAll.NumRecs >= 2 {
			qOpts := makeGenericShapeBucketQueryOpts(ctx, mockDb, baseOpts, live.LoginHash, false)
			qOpts.RefuseUnknownUUID = true
			qOpts.RefuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
			res := idxAll.Query(live.Slots, qOpts)
			if !res.UseSlowPath {
				if res.NeverRecorded || (len(res.Candidates) == 0 && !res.GiantBucket) {
					return false
				}
				// Verify date slots are within the clock-shift bound (+-402d) so a
				// wildly out-of-window date does not falsely trigger step-aside.
				for p, sl := range live.Slots {
					if idxAll.PosIsDate(p) {
						if pd := integrations.ParseShapeBucketDate(sl.Value, 0); pd.Kind == 1 || pd.Kind == 2 {
							if hits, complete := idxAll.ProbeDateDayRangeComplete(p, pd.DayEpoch-402, pd.DayEpoch+402); complete && len(hits) == 0 {
								return false
							}
						}
					}
				}
				return true
			}
		}
	}
	// 3. Single-recording / small-set fallback (when idxAll.NumRecs == 1, where
	// ShapeBucketIndex.Query returns UseSlowPath): look up cached lightweight
	// unmarked slot entries built ONCE per RecordedSetGen via singleflight
	// so candidate loops never rescan the recorded set from disk.
	if okIdx && idxAll != nil && idxAll.NumRecs > 256 {
		return false
	}
	rootDb := unwrapGenericBaseDB(mockDb)
	if rootDb == nil {
		rootDb = mockDb
	}
	nowClock := baseOpts.Now
	if nowClock.IsZero() {
		nowClock = integrations.AppClockNow(mockDb, time.Now())
	}
	if cachedMap, okCached := getOrBuildGenericSmallUnmarkedShapeSlots(ctx, rootDb); okCached {
		entries := cachedMap[live.ShapeKey]
		for _, e := range entries {
			if e.name == cand.Name || len(e.slots) != len(live.Slots) {
				continue
			}
			if genericSlotsFitUnmarkedWithClockTime(e.reqTS, e.slots, live.Slots, nowClock, baseOpts) {
				return true
			}
		}
		return false
	}
	matchedSmall := false
	scanned := 0
	hadErr := false
	truncated := false
	visitSmall := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			hadErr = true
			return false
		}
		scanned++
		if scanned > 256 {
			truncated = true
			return false
		}
		m, err := load()
		if err != nil {
			hadErr = true
			return false
		}
		if m == nil || m.Kind != models.GENERIC || m.Name == cand.Name {
			return true
		}
		if genericMockHasRequestMask(m) || len(m.Spec.GenericRequests) == 0 {
			return true
		}
		sh, ext, parsed := extractGenericShapeBucketMockWithShape(m)
		if !parsed || sh != live.ShapeKey || len(ext.Slots) != len(live.Slots) {
			return true
		}
		if genericSlotsFitUnmarkedWithClock(m, ext.Slots, live.Slots, nowClock, baseOpts) {
			matchedSmall = true
			return false
		}
		return true
	}
	var rangeErr error
	var whole bool
	if _, hasAll := rootDb.(integrations.AllRecordedSetRanger); hasAll {
		whole, rangeErr = integrations.RangeAllRecordedSet(rootDb, visitSmall)
	} else if _, hasRec := rootDb.(integrations.RecordedSetRanger); hasRec {
		whole, rangeErr = integrations.RangeRecordedSet(rootDb, models.GENERIC, visitSmall)
	} else {
		whole = true
	}
	if matchedSmall {
		return true
	}
	if hadErr || truncated || rangeErr != nil || (!whole && scanned > 0) || (ctx != nil && ctx.Err() != nil) {
		return true
	}
	return false
}

type genericSmallUnmarkedSlot struct{}

type genericSmallUnmarkedEntry struct {
	name  string
	reqTS time.Time
	slots []integrations.ShapeBucketSlot
}

type genericSmallUnmarkedState struct {
	mu       sync.Mutex
	built    bool
	builtKey uint64
	building chan struct{}
	byShape  map[string][]genericSmallUnmarkedEntry
	hooked   bool
}

func (st *genericSmallUnmarkedState) armWhenRestaged(mockDb integrations.MockMemDb) {
	st.mu.Lock()
	if st.hooked {
		st.mu.Unlock()
		return
	}
	st.hooked = true
	st.mu.Unlock()
	integrations.WhenRestaged(mockDb, genericSmallUnmarkedSlot{}, func() {
		st.mu.Lock()
		st.built = false
		st.builtKey = 0
		st.byShape = nil
		st.hooked = false
		st.mu.Unlock()
	})
}

func buildGenericSmallUnmarkedShapeSlots(
	ctx context.Context,
	rootDb integrations.MockMemDb,
) (map[string][]genericSmallUnmarkedEntry, bool) {
	byShape := make(map[string][]genericSmallUnmarkedEntry, 16)
	overflowed := make(map[string]struct{})
	const maxSmallPerShape = 256
	const maxTotalEntries = 32768
	totalEntries := 0
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		m, err := load()
		if err != nil || m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return true
		}
		if genericMockHasRequestMask(m) {
			return true
		}
		sh, ext, parsed := extractGenericShapeBucketMockWithShape(m)
		if !parsed || sh == "" || len(ext.Slots) == 0 {
			return true
		}
		if _, over := overflowed[sh]; over {
			return true
		}
		cur := byShape[sh]
		if len(cur) >= maxSmallPerShape {
			delete(byShape, sh)
			overflowed[sh] = struct{}{}
			return true
		}
		if totalEntries >= maxTotalEntries {
			return true
		}
		byShape[sh] = append(cur, genericSmallUnmarkedEntry{
			name:  m.Name,
			reqTS: m.Spec.ReqTimestampMock,
			slots: ext.Slots,
		})
		totalEntries++
		return true
	}
	used, err := integrations.RangeAllRecordedSetRequestsOnly(rootDb, visit)
	if err != nil {
		return nil, false
	}
	if !used {
		used, err = integrations.RangeRecordedSetRequestsOnly(rootDb, models.GENERIC, visit)
		if err != nil {
			return nil, false
		}
	}
	if !used {
		if _, hasAll := rootDb.(integrations.AllRecordedSetRanger); hasAll {
			used, err = integrations.RangeAllRecordedSet(rootDb, visit)
		} else if _, hasRec := rootDb.(integrations.RecordedSetRanger); hasRec {
			used, err = integrations.RangeRecordedSet(rootDb, models.GENERIC, visit)
		}
		if err != nil || !used {
			return nil, false
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	return byShape, true
}

func getOrBuildGenericSmallUnmarkedShapeSlots(
	ctx context.Context,
	rootDb integrations.MockMemDb,
) (map[string][]genericSmallUnmarkedEntry, bool) {
	if rootDb == nil {
		return nil, false
	}
	curKey, curOK := genericMaskedSetKey(rootDb)
	if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
		return nil, false
	}
	v, kept := integrations.Keep(rootDb, genericSmallUnmarkedSlot{}, func() any {
		return &genericSmallUnmarkedState{}
	})
	if !kept {
		return nil, false
	}
	st, ok := v.(*genericSmallUnmarkedState)
	if !ok || st == nil {
		return nil, false
	}
	for {
		curKey, curOK = genericMaskedSetKey(rootDb)
		if !curOK || curKey == 0 || !integrations.KeptGeneration(curKey) {
			return nil, false
		}
		st.mu.Lock()
		if st.built && st.builtKey == curKey {
			out := st.byShape
			st.mu.Unlock()
			return out, true
		}
		if waitCh := st.building; waitCh != nil {
			st.mu.Unlock()
			if ctx != nil {
				select {
				case <-waitCh:
				case <-ctx.Done():
					return nil, false
				}
			} else {
				<-waitCh
			}
			if ctx != nil && ctx.Err() != nil {
				return nil, false
			}
			continue
		}
		ch := make(chan struct{})
		st.building = ch
		st.mu.Unlock()

		var built map[string][]genericSmallUnmarkedEntry
		var okBuilt bool
		func() {
			armRestage := false
			defer func() {
				st.mu.Lock()
				if st.building == ch {
					st.building = nil
				}
				st.mu.Unlock()
				close(ch)
				if armRestage {
					st.armWhenRestaged(rootDb)
				}
			}()
			built, okBuilt = buildGenericSmallUnmarkedShapeSlots(ctx, rootDb)
			ctxCanceled := ctx != nil && ctx.Err() != nil
			afterKey, afterOK := genericMaskedSetKey(rootDb)
			sameGen := afterOK && afterKey == curKey && integrations.KeptGeneration(curKey)
			st.mu.Lock()
			if okBuilt && !ctxCanceled && sameGen {
				st.byShape = built
				st.builtKey = curKey
				st.built = true
				armRestage = true
			}
			st.mu.Unlock()
		}()
		if !okBuilt {
			return nil, false
		}
		return built, true
	}
}

func genericSlotsFitUnmarkedWithClock(
	rec *models.Mock,
	recSlots []integrations.ShapeBucketSlot,
	liveSlots []integrations.ShapeBucketSlot,
	nowClock time.Time,
	baseOpts dynamicval.Options,
) bool {
	if rec == nil {
		return false
	}
	return genericSlotsFitUnmarkedWithClockTime(rec.Spec.ReqTimestampMock, recSlots, liveSlots, nowClock, baseOpts)
}

func genericSlotsFitUnmarkedWithClockTime(
	recTS time.Time,
	recSlots []integrations.ShapeBucketSlot,
	liveSlots []integrations.ShapeBucketSlot,
	nowClock time.Time,
	baseOpts dynamicval.Options,
) bool {
	if len(recSlots) != len(liveSlots) {
		return false
	}
	for i := range liveSlots {
		rs, ls := recSlots[i], liveSlots[i]
		if rs.IsNullOrAbsent != ls.IsNullOrAbsent {
			return false
		}
		if rs.IsNullOrAbsent {
			continue
		}
		if rs.Value == ls.Value {
			continue
		}
		if rs.Class == integrations.ShapeBucketSlotDate || ls.Class == integrations.ShapeBucketSlotDate {
			opts := baseOpts
			opts.RecordedAt = recTS
			opts.Now = nowClock
			opts = normalizeGenericClockOpts(opts)
			if dynamicval.SameClockDistance(rs.Value, ls.Value, opts) {
				continue
			}
			return false
		}
		return false
	}
	return true
}

// outsideRuleASecondLook implements the outside-every-test fallback: when
// strict outside selection finds nothing, select a candidate with the released version's
// own similarity rules (exact/masked -> 0.9 filtered -> 0.4 unfiltered)
// WITHOUT consuming the recording, refusing only when:
//
//	(0) the released version finds nothing either;
//	(b) a differing live customer/user/tenant/filter value is known from
//	 another recording (IsKnownRecordedValue); or
//	(c) the candidate is a recording of another thing (different key, path,
//	 table, collection, topic/queue, or statement, apart from dates and
//	 app-made parts in the name) or a read whose filter value differs when
//	 the pool holds more than one distinct filter value for that statement.
//
// Callers MUST only invoke this outside every test and NEVER under
// mockReplayExactOnly. Callers MUST NOT consume the returned mock.
func outsideRuleASecondLook(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	filtered []*models.Mock,
	unfiltered []*models.Mock,
	baseOpts dynamicval.Options,
	isRead bool,
) ([]models.Payload, bool) {
	return outsideRuleASecondLookWithMeta(ctx, logger, mockDb, reqBuff, filtered, unfiltered, baseOpts, isRead, nil, nil)
}

func outsideRuleASecondLookWithMeta(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	filtered []*models.Mock,
	unfiltered []*models.Mock,
	baseOpts dynamicval.Options,
	isRead bool,
	cachedPoolMeta *outsideRuleAPoolMetaCache,
	snap *genericOutsideSnapshot,
) ([]models.Payload, bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if len(reqBuff) == 0 {
		return nil, false
	}
	if integrations.MockReplaySession(mockDb) && integrations.ExactServing(mockDb) {
		return nil, false
	}
	total := totalBytes(reqBuff)
	if total == 0 {
		return nil, false
	}
	var liveRaw []byte
	if total <= maxGenericDynamicValBytes {
		liveRaw = joinChunksBounded(reqBuff, total)
	} else {
		liveRaw = joinChunksPrefix(reqBuff, oversizedPrefixBytes)
	}
	if baseOpts.Now.IsZero() {
		baseOpts.Now = integrations.AppClockNow(mockDb, time.Now())
	}
	var allCands []*models.Mock
	allCandsReady := false
	getAllCands := func() []*models.Mock {
		if allCandsReady {
			return allCands
		}
		allCandsReady = true
		switch {
		case len(filtered) == 0:
			allCands = unfiltered
		case len(unfiltered) == 0:
			allCands = filtered
		default:
			allCands = make([]*models.Mock, 0, len(filtered)+len(unfiltered))
			allCands = append(allCands, filtered...)
			allCands = append(allCands, unfiltered...)
		}
		return allCands
	}
	echo, echoEp, _, _ := getGenericDynamicEcho(mockDb)
	poolCache := cachedPoolMeta
	sentReq := newSentRequest(reqBuff)
	isRootSnap := snap != nil && mockDb != nil && mockDb == unwrapGenericRootDB(mockDb)
	var (
		liveHookRaw     []byte
		liveHookOK      bool
		liveHookChecked bool
	)
	getLiveHook := func() ([]byte, bool) {
		if !liveHookChecked {
			liveHookChecked = true
			if len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
				liveHookRaw, liveHookOK = applyGenericPayloadHook(liveRaw)
			}
		}
		return liveHookRaw, liveHookOK
	}
	accept := func(cand *models.Mock) bool {
		if cand == nil {
			return false
		}
		recRaw, okRec := mockRecordedRawBounded(cand)
		isEqualOrMasked := okRec && len(liveRaw) > 0 && bytes.Equal(recRaw, liveRaw)
		if !isEqualOrMasked && okRec && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
			if hr, okH := getLiveHook(); okH && bytes.Equal(recRaw, hr) {
				isEqualOrMasked = true
			}
		}
		if !isEqualOrMasked && genericMockHasRequestMask(cand) && len(cand.Noise) > 0 {
			var nc *util.NoiseChecker
			if echo != nil {
				nc = echo.getNoiseChecker(cand.Noise)
			} else {
				nc = util.NewNoiseChecker(cand.Noise)
			}
			isEqualOrMasked = sentReq.isRecorded(cand.Spec.GenericRequests, nc, false) ||
				sentReq.isRecordedMasked(cand.Spec.GenericRequests, nc)
		}
		if !isEqualOrMasked && !isRead && !isGenericOutsideHandshakeOrLogin(liveRaw) &&
			integrations.S12Background(mockDb) &&
			cand.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimePerTest &&
			integrations.IsRecordingUsed(mockDb, cand) {
			return false
		}
		if isEqualOrMasked {
			return true
		}
		if isRead && !isTDSReadPacketBuf(reqBuff) && !genericBeforeFirstTest(mockDb) && genericMockInFuturePause(mockDb, cand) {
			return false
		}
		candOpts := baseOpts
		candOpts.RecordedAt = cand.Spec.ReqTimestampMock
		return outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, getAllCands(), &poolCache, candOpts, isRead, false, liveHookChecked, liveHookRaw, liveHookOK)
	}
	// Config-typed outside-every-test filtered recordings (which the released version
	// placed in unfiltered at threshold 0.4) remain eligible at the 0.4 tier
	// after 0.9 so between-test MS-TDS SELECTs with a fresh unbound UUID and
	// moved timestamp match just like the released version.
	appendConfigFiltered := func(unf, filt []*models.Mock) []*models.Mock {
		if len(filt) == 0 {
			return unf
		}
		if isRootSnap && len(snap.getRootConfigFilteredOutside(mockDb)) == 0 {
			return unf
		}
		var extra []*models.Mock
		for _, m := range filt {
			if m == nil || m.Spec.Metadata["type"] != "config" {
				continue
			}
			if snap.isOwnedByTest(mockDb, m) || !integrations.IsOutsideEveryTestRecording(mockDb, m) {
				continue
			}
			extra = append(extra, m)
		}
		if len(extra) == 0 {
			return unf
		}
		merged := make([]*models.Mock, 0, len(unf)+len(extra))
		merged = append(merged, unf...)
		merged = append(merged, extra...)
		return merged
	}
	var rejectKeyFn func(*models.Mock) (outsideReadRejectKey, bool)
	if isRead {
		if tryGenericShapeBucketReadCanFastRefuse(ctx, mockDb, reqBuff, liveRaw, baseOpts, "rulea", filtered, unfiltered) {
			return nil, false
		}
		liveHasDate := reqBytesContainDateCandidate(liveRaw)
		if !liveHasDate && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03) {
			var tds *preparedTDSInfo
			if livePrep := getOrPrepareLivePayload(ctx, liveRaw); livePrep != nil {
				tds = livePrep.getTDS()
			} else {
				tds = buildPreparedTDSInfo(liveRaw)
			}
			if tds != nil && tds.hasDateOrEpoch {
				liveHasDate = true
			}
		}
		rejectKeyFn = func(m *models.Mock) (outsideReadRejectKey, bool) {
			respSig, okResp := genericSingleRespSig(m)
			if !okResp {
				return outsideReadRejectKey{}, false
			}
			recSec := int64(0)
			if liveHasDate && !m.Spec.ReqTimestampMock.IsZero() {
				recSec = m.Spec.ReqTimestampMock.UTC().Unix()
			}
			return outsideReadRejectKey{
				outside:   integrations.IsOutsideEveryTestRecording(mockDb, m),
				recSecUTC: recSec,
				resp:      respSig,
			}, true
		}
	} else if tryGenericShapeBucketWriteCanFastRefuse(ctx, mockDb, reqBuff, liveRaw, baseOpts, "rulea_w", filtered, unfiltered) {
		return nil, false
	}

	var matched *models.Mock
	// Rule A gate: the second look may ONLY answer when legacy mode
	// read-only selection itself finds a match (zero consumption / zero state
	// mutation). When no protocol-specific similarity boost applies, fuse the
	// releasedHit check directly into the single ordered scan so large
	// repetitive pools (e.g. 6,000 SQL Server TDS copies) are never scanned twice.
	releasedHit := false
	_, liveIsCHQ := parseClickHouseNativeQuery(liveRaw)
	liveLoginKind := genericOutsideLoginKind(liveRaw)
	_, liveIsAMQPTgt := extractAMQPOutsideTarget(liveRaw)
	canFuseReleasedCheck := !outsideRuleABypassFastPathForTest.Load() && !liveIsCHQ && liveLoginKind == "" && !liveIsAMQPTgt
	// Order non-test-owned recordings before any remaining in-window
	// recordings so outside-every-test recordings always win first while
	// in-window config heartbeats can still answer non-consumingly last.
	deferTestOwnedToBack := func(list []*models.Mock) []*models.Mock {
		if len(list) < 2 || mockDb == nil {
			return list
		}
		if isRootSnap {
			rootOwned := snap.getRootOwned(mockDb)
			if len(rootOwned) == 0 || len(rootOwned) == len(snap.pool) {
				return list
			}
		}
		var handshakeBySig map[genericReqPayloadSig]bool
		if !isRootSnap && !outsideRuleABypassFastPathForTest.Load() && len(list) >= 16 {
			handshakeBySig = make(map[genericReqPayloadSig]bool, 16)
		}
		var owned []*models.Mock
		var clean []*models.Mock
		for i, m := range list {
			var isOwned bool
			if isRootSnap {
				isOwned = snap.isOwnedByTest(mockDb, m)
			} else {
				isOwned = outsideMockOwnedByTestWithHandshakeCache(mockDb, m, handshakeBySig)
			}
			if isOwned {
				if clean == nil {
					clean = make([]*models.Mock, 0, len(list))
					clean = append(clean, list[:i]...)
				}
				owned = append(owned, m)
				continue
			}
			if clean != nil {
				clean = append(clean, m)
			}
		}
		if len(owned) == 0 || len(clean) == 0 {
			return list
		}
		return append(clean, owned...)
	}
	var dateRankFn func(*models.Mock) uint8
	if reqBytesContainDateCandidate(liveRaw) {
		dateRankFn = func(m *models.Mock) uint8 {
			return genericOutsideDateZoneRank(ctx, m, liveRaw, baseOpts)
		}
	}
	findHookExact := func(list []*models.Mock) *models.Mock {
		if !hasPayloadHook() || len(list) == 0 || len(liveRaw) < 8 || (liveRaw[0] != 0x01 && liveRaw[0] != 0x03 && liveRaw[0] != 0x10) {
			return nil
		}
		hr, okH := getLiveHook()
		if !okH || len(hr) == 0 {
			return nil
		}
		for _, m := range list {
			if m == nil {
				continue
			}
			if recRaw, okRec := mockRecordedRawBounded(m); okRec && genericExactOutsideBytesMatch(recRaw, hr) {
				releasedHit = true
				return m
			}
		}
		return nil
	}
	if canFuseReleasedCheck {
		orderedFilt := deferTestOwnedToBack(echo.secondLookOrder(echoEp, filtered))
		if len(orderedFilt) > 0 {
			if hm := findHookExact(orderedFilt); hm != nil {
				matched = hm
			} else if idx := findExactMatchOutcomeFilteredWithHit(orderedFilt, reqBuff, accept, &releasedHit); idx != -1 {
				matched = orderedFilt[idx]
			} else if idx := findBinaryMatchFilteredWithHit(orderedFilt, reqBuff, liveRaw, 0.9, accept, &releasedHit, rejectKeyFn, dateRankFn); idx != -1 {
				matched = orderedFilt[idx]
			}
		}
		if matched == nil && isRootSnap &&
			len(unfiltered) >= 64 && len(unfiltered) == len(snap.unfiltered) &&
			&unfiltered[0] == &snap.unfiltered[0] &&
			len(snap.unfilteredByKey) > 0 && len(snap.unkeyedUnfiltered) == 0 && len(snap.maskedUnfiltered) == 0 &&
			len(snap.getRootConfigFilteredOutside(mockDb)) == 0 {
			if bucket := snap.unfilteredByKey[sentKey(reqBuff)]; len(bucket) > 0 {
				matchBucketExact := func(m *models.Mock) bool {
					if !sentReq.isRecorded(m.Spec.GenericRequests, nil, true) {
						return false
					}
					releasedHit = true
					return accept(m)
				}
				nb, filteredOwned := snap.filterNonOwnedBucket(mockDb, bucket)
				if len(nb) > 0 {
					matched = echo.secondLookPickExact(echoEp, nb, matchBucketExact)
				}
				if matched == nil && filteredOwned {
					matched = echo.secondLookPickExact(echoEp, bucket, func(m *models.Mock) bool {
						if !snap.isOwnedByTest(mockDb, m) {
							return false
						}
						return matchBucketExact(m)
					})
				}
			}
		}
		if matched == nil {
			orderedUnf := deferTestOwnedToBack(echo.secondLookOrder(echoEp, appendConfigFiltered(unfiltered, filtered)))
			if len(orderedUnf) > 0 {
				if hm := findHookExact(orderedUnf); hm != nil {
					matched = hm
				} else if idx := findExactMatchOutcomeFilteredWithHit(orderedUnf, reqBuff, accept, &releasedHit); idx != -1 {
					matched = orderedUnf[idx]
				} else if mTier := findBinaryMatchTDSPauseTiered(ctx, mockDb, isRead, orderedUnf, reqBuff, liveRaw, 0.4, accept, &releasedHit, rejectKeyFn, dateRankFn, true); mTier != nil {
					matched = mTier
				}
			}
		}
	} else {
		unfilteredOrConfig := appendConfigFiltered(unfiltered, filtered)
		if len(filtered) > 0 {
			if idx, _ := findExactMatchOutcome(filtered, reqBuff, false); idx != -1 {
				releasedHit = true
			} else if findBinaryMatch(filtered, reqBuff, 0.9) != -1 {
				releasedHit = true
			}
		}
		if !releasedHit && len(unfilteredOrConfig) > 0 {
			if idx, _ := findExactMatchOutcome(unfilteredOrConfig, reqBuff, false); idx != -1 {
				releasedHit = true
			} else if findBinaryMatch(unfilteredOrConfig, reqBuff, 0.4) != -1 {
				releasedHit = true
			}
		}
		if releasedHit {
			orderedFilt := deferTestOwnedToBack(echo.secondLookOrder(echoEp, filtered))
			orderedUnf := deferTestOwnedToBack(echo.secondLookOrder(echoEp, unfilteredOrConfig))
			if len(orderedFilt) > 0 {
				if idx := findExactMatchOutcomeFiltered(orderedFilt, reqBuff, accept); idx != -1 {
					matched = orderedFilt[idx]
				} else if idx := findBinaryMatchFilteredWithHit(orderedFilt, reqBuff, liveRaw, 0.9, accept, nil, nil, dateRankFn); idx != -1 {
					matched = orderedFilt[idx]
				}
			}
			if matched == nil && len(orderedUnf) > 0 {
				if idx := findExactMatchOutcomeFiltered(orderedUnf, reqBuff, accept); idx != -1 {
					matched = orderedUnf[idx]
				} else if mTier := findBinaryMatchTDSPauseTiered(ctx, mockDb, isRead, orderedUnf, reqBuff, liveRaw, 0.4, accept, nil, nil, dateRankFn, false); mTier != nil {
					matched = mTier
				}
			}
		}
	}
	// Streaming miss-fallback: when the staged pool itself had no released
	// match at app start (e.g. only boot exchanges are resident or staged is
	// empty and a handshake lives on disk), stream RangeRecordedSet one
	// recording at a time with O(1) memory under the exact same released
	// per-tier thresholds (0.9 filtered, 0.4 unfiltered) and Rule A guards.
	// If releasedHit was already true on the staged pool and Rule A refused
	// every staged candidate, do NOT bypass that refusal by falling back to
	// disk.
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if matched == nil && !releasedHit {
		matched = outsideRuleAStreamRecordedSetFallback(ctx, logger, mockDb, echo, reqBuff, liveRaw, allCands, &poolCache, baseOpts, isRead)
	}
	if matched == nil || (ctx != nil && ctx.Err() != nil) {
		return nil, false
	}

	pollDetected := false
	pollClaimed := false
	if isRead && !genericBeforeFirstTest(mockDb) && !genericMockHasRequestMask(matched) && !outsideMockOwnedByTest(mockDb, matched) {
		var peers []*models.Mock
		answersDiffer := false
		for _, peer := range unfiltered {
			if peer == nil || genericMockHasRequestMask(peer) || len(peer.Spec.GenericResponses) == 0 || outsideMockOwnedByTest(mockDb, peer) {
				continue
			}
			if peer != matched && !sameGenericPollReadRequests(matched.Spec.GenericRequests, peer.Spec.GenericRequests) {
				continue
			}
			if peer != matched && !accept(peer) {
				continue
			}
			peers = append(peers, peer)
			if !sameGenericResponses(matched.Spec.GenericResponses, peer.Spec.GenericResponses) {
				answersDiffer = true
			}
		}
		if len(peers) >= 2 && answersDiffer {
			pollDetected = true
			slices.SortStableFunc(peers, func(a, b *models.Mock) int {
				if earlierRecordedGeneric(a, b) {
					return -1
				}
				if earlierRecordedGeneric(b, a) {
					return 1
				}
				return 0
			})
			curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericBaseDB(mockDb))
			allowLater := isTDSReadPacketBuf(reqBuff) && !integrations.MockReplaySession(mockDb)
			var pres, earl, lat []*models.Mock
			for _, p := range peers {
				if isMockInPresentPause(p, curP, schedP, hasP) {
					pres = append(pres, p)
				} else if genericMockInFuturePause(mockDb, p) {
					if allowLater {
						lat = append(lat, p)
					}
				} else {
					earl = append(earl, p)
				}
			}
			for _, tier := range [][]*models.Mock{pres, earl, lat} {
				if len(tier) == 0 {
					continue
				}
				if won, claimed := pickGenericPollReadCandidate(mockDb, tier, nil); won != nil {
					matched = won
					pollClaimed = claimed
					break
				}
			}
		}
	}

	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if !genericFinalMayServe(mockDb, matched, reqBuff, nil) {
		return nil, false
	}

	echo.markSecondLookAnswered(echoEp, matched)
	if !isRead {
		recordOutsideRuleAWriteUUIDBindings(mockDb, matched, liveRaw)
	}
	responseMock := make([]models.Payload, len(matched.Spec.GenericResponses))
	copy(responseMock, matched.Spec.GenericResponses)
	responseMock = rewriteAMQP091ResponseChannel(matched.Spec.GenericRequests, reqBuff, responseMock)
	if t := learn.TrackerFrom(ctx); t != nil {
		if in := integrations.InFlightOf(ctx); in != nil {
			t.ServedMockIn(matched, in)
		} else {
			t.ServedMock(matched)
		}
	}
	if isRead && !genericBeforeFirstTest(mockDb) && !outsideMockOwnedByTest(mockDb, matched) &&
		(!pollDetected || pollClaimed) &&
		(!isTDSReadPacketBuf(reqBuff) || !genericMockInFuturePause(mockDb, matched)) {
		markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, matched)
	}
	stateServed(ctx, matched, reqBuff)
	noteGenericOutsideSecondLookServe(logger, mockDb, outsideRuleANoticeShape(liveRaw, reqBuff), matched.Name)
	return responseMock, true
}

func outsideRuleAStreamRecordedSetFallback(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	echo *genericDynamicEchoState,
	reqBuff [][]byte,
	liveRaw []byte,
	stagedCands []*models.Mock,
	poolCache **outsideRuleAPoolMetaCache,
	baseOpts dynamicval.Options,
	isRead bool,
) *models.Mock {
	if mockDb == nil || !integrations.OutsideTestView(mockDb) || !integrations.MarkCallRound(mockDb).BeforeFirstTest() {
		return nil
	}
	h := sha256.New()
	for _, chunk := range reqBuff {
		var lb [8]byte
		binary.LittleEndian.PutUint64(lb[:], uint64(len(chunk)))
		_, _ = h.Write(lb[:])
		_, _ = h.Write(chunk)
	}
	var reqDigest [32]byte
	copy(reqDigest[:], h.Sum(nil))
	if echo.hasOutsideDiskMiss(mockDb, reqDigest) {
		return nil
	}
	req := newSentRequest(reqBuff)
	liveHasDate := reqBytesContainDateCandidate(liveRaw)
	scratch := make([]byte, streamScratchSize)
	var old [][][]byte
	bestFiltSim := 0.9
	bestFiltRank := uint8(0xff)
	var bestFiltMock *models.Mock
	bestUnfSim := 0.4
	bestUnfRank := uint8(0xff)
	var bestUnfExact *models.Mock
	var bestUnfMock *models.Mock
	spentReader, hasSpentReader := mockDb.(integrations.StagingGenerations)
	hadLoadErr := false
	var liveHookRaw []byte
	var liveHookOK bool
	if hasPayloadHook() && len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
		liveHookRaw, liveHookOK = applyGenericPayloadHook(liveRaw)
	}
	whole, err := integrations.RangeRecordedSetForAppStart(mockDb, models.GENERIC, func(name string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		m, lerr := load()
		if lerr != nil {
			hadLoadErr = true
			if logger != nil {
				logger.Warn("generic outside recorded-set fallback: failed to load mock", zap.String("mock", name), zap.Error(lerr))
			}
			return true
		}
		if m == nil || m.Kind != models.GENERIC {
			return true
		}
		if len(m.Spec.GenericRequests) == 0 || len(m.Spec.GenericResponses) == 0 || models.IsMessageDelivery(m) {
			return true
		}
		if hasSpentReader && spentReader.MockSpent(m.Name) {
			return true
		}
		if !isRead && (integrations.IsOutsidePoolUsed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m) || integrations.OutsideUsedBetween(mockDb, m.Name)) {
			return true
		}
		var nc *util.NoiseChecker
		if genericMockHasRequestMask(m) && len(m.Noise) > 0 {
			nc = util.NewNoiseChecker(m.Noise)
		}
		candOpts := baseOpts
		candOpts.RecordedAt = m.Spec.ReqTimestampMock
		checkAllowed := func() bool {
			cands := stagedCands
			if len(cands) == 0 {
				cands = []*models.Mock{m}
			}
			return outsideRuleACandidateAllowedWithHook(mockDb, m, req, liveRaw, cands, poolCache, candOpts, isRead, false, true, liveHookRaw, liveHookOK)
		}
		if m.TestModeInfo.IsFiltered {
			if req.isRecorded(m.Spec.GenericRequests, nc, false) || (nc != nil && req.isRecordedMasked(m.Spec.GenericRequests, nc)) {
				if checkAllowed() {
					bestFiltMock = m
					return false
				}
				return true
			}
			sim, noisy := bytesSimilarityWithThreshold(m.Spec.GenericRequests, nc, req, 0.9, scratch)
			if noisy {
				if pieces := similarPieceSpans(m.Spec.GenericRequests, reqBuff, &old); pieces != nil {
					if s := pieceSimilaritySpans(m.Spec.GenericRequests, nc, pieces, scratch); s > sim {
						sim = s
					}
				}
			}
			if sim > 0.9 && (bestFiltMock == nil || sim >= bestFiltSim-1e-12) && checkAllowed() {
				rank := dynamicval.DateZoneRankKnownZone
				if liveHasDate {
					rank = genericOutsideDateZoneRank(ctx, m, liveRaw, baseOpts)
				}
				betterSim := bestFiltMock == nil || sim > bestFiltSim+1e-12
				tiedSim := bestFiltMock != nil && !betterSim && sim >= bestFiltSim-1e-12
				if bestFiltMock == nil ||
					(betterSim && (rank != genericOutsideDateZoneRankUnmatched || bestFiltRank >= genericOutsideDateZoneRankUnmatched)) ||
					(tiedSim && rank < bestFiltRank) {
					bestFiltRank = rank
					bestFiltSim = sim
					bestFiltMock = m
				}
			}
			return true
		}
		if req.isRecorded(m.Spec.GenericRequests, nc, false) || (nc != nil && req.isRecordedMasked(m.Spec.GenericRequests, nc)) {
			if bestUnfExact == nil && checkAllowed() {
				bestUnfExact = m
			}
			return true
		}
		if bestUnfExact != nil || bestFiltMock != nil {
			return true
		}
		sim, noisy := bytesSimilarityWithThreshold(m.Spec.GenericRequests, nc, req, 0.4, scratch)
		if noisy {
			if pieces := similarPieceSpans(m.Spec.GenericRequests, reqBuff, &old); pieces != nil {
				if s := pieceSimilaritySpans(m.Spec.GenericRequests, nc, pieces, scratch); s > sim {
					sim = s
				}
			}
		}
		if sim > 0.4 && (bestUnfMock == nil || sim >= bestUnfSim-1e-12) && checkAllowed() {
			rank := dynamicval.DateZoneRankKnownZone
			if liveHasDate {
				rank = genericOutsideDateZoneRank(ctx, m, liveRaw, baseOpts)
			}
			betterSim := bestUnfMock == nil || sim > bestUnfSim+1e-12
			tiedSim := bestUnfMock != nil && !betterSim && sim >= bestUnfSim-1e-12
			if bestUnfMock == nil ||
				(betterSim && (rank != genericOutsideDateZoneRankUnmatched || bestUnfRank >= genericOutsideDateZoneRankUnmatched)) ||
				(tiedSim && rank < bestUnfRank) {
				bestUnfRank = rank
				bestUnfSim = sim
				bestUnfMock = m
			}
		}
		return true
	})
	if err != nil && logger != nil {
		logger.Warn("Generic outside second-look recorded-set scan failed", zap.Error(err))
	}
	if err != nil || !whole || hadLoadErr || (ctx != nil && ctx.Err() != nil) {
		return nil
	}
	var chosen *models.Mock
	switch {
	case bestFiltMock != nil:
		chosen = bestFiltMock
	case bestUnfExact != nil:
		chosen = bestUnfExact
	default:
		chosen = bestUnfMock
	}
	if chosen == nil && whole && err == nil && !hadLoadErr && (ctx == nil || ctx.Err() == nil) {
		echo.noteOutsideDiskMiss(mockDb, reqDigest)
	}
	return chosen
}

func outsideRuleANoticeShape(liveRaw []byte, reqBuff [][]byte) string {
	if s := genericOutsideWriteShape(reqBuff); s != "" && s != "generic_write" {
		return s
	}
	if t, ok := extractOutsideTarget(liveRaw); ok && t.kind != "" {
		var b strings.Builder
		b.WriteString(t.kind)
		if t.verb != "" {
			b.WriteByte(':')
			b.WriteString(t.verb)
		}
		if len(t.targets) > 0 {
			b.WriteByte(':')
			for i, tgt := range t.targets {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(maskOutsideTargetName(tgt))
			}
		}
		return b.String()
	}
	return genericOutsideWriteShape(reqBuff)
}

func findExactMatchOutcomeFiltered(tcsMocks []*models.Mock, reqBuffs [][]byte, accept func(*models.Mock) bool) int {
	return findExactMatchOutcomeFilteredWithHit(tcsMocks, reqBuffs, accept, nil)
}

func findExactMatchOutcomeFilteredWithHit(tcsMocks []*models.Mock, reqBuffs [][]byte, accept func(*models.Mock) bool, anyHit *bool) int {
	req := newSentRequest(reqBuffs)
	useDedup := !outsideRuleABypassFastPathForTest.Load() && len(tcsMocks) >= 8
	var seenMiss map[genericReqPayloadSig]struct{}
	if useDedup {
		seenMiss = make(map[genericReqPayloadSig]struct{}, 16)
	}
	for idx, mock := range tcsMocks {
		if mock == nil {
			continue
		}
		noteGenericCandidateVisitForTest()
		var sig genericReqPayloadSig
		var hasSig bool
		if useDedup {
			sig, hasSig = genericSingleReqSig(mock)
			if hasSig {
				if _, missed := seenMiss[sig]; missed {
					continue
				}
			}
		}
		var nc *util.NoiseChecker
		if genericMockHasRequestMask(mock) && len(mock.Noise) > 0 {
			nc = util.NewNoiseChecker(mock.Noise)
		}
		if req.isRecorded(mock.Spec.GenericRequests, nc, false) || (nc != nil && req.isRecordedMasked(mock.Spec.GenericRequests, nc)) {
			if anyHit != nil {
				*anyHit = true
			}
			if accept == nil || accept(mock) {
				return idx
			}
		} else if hasSig {
			seenMiss[sig] = struct{}{}
		}
	}
	return -1
}

type outsideReadRejectKey struct {
	outside   bool
	recSecUTC int64
	resp      genericReqPayloadSig
}

type binaryFilteredEval struct {
	sim          float64
	slotScore    int
	dateRank     uint8
	hasSlot      bool
	accepted     bool
	hasRejectKey bool
	rejectKey    outsideReadRejectKey
}

func findBinaryMatchFiltered(tcsMocks []*models.Mock, reqBuffs [][]byte, liveRaw []byte, mxSim float64, accept func(*models.Mock) bool) int {
	return findBinaryMatchFilteredWithHit(tcsMocks, reqBuffs, liveRaw, mxSim, accept, nil, nil, nil)
}

// findBinaryMatchFilteredWithHitShared coalesces concurrent callers scanning a
// large (> 256) candidate pool into ONE shared pass via
// integrations.RunShapeBucketBatchedFallback so 200 callers
// never walk tens of thousands of mocks simultaneously.
func findBinaryMatchTDSPauseTiered(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	isRead bool,
	tcsMocks []*models.Mock,
	reqBuffs [][]byte,
	liveRaw []byte,
	mxSim float64,
	accept func(*models.Mock) bool,
	anyHit *bool,
	rejectKeyFn func(*models.Mock) (outsideReadRejectKey, bool),
	dateRankFn func(*models.Mock) uint8,
	useShared bool,
) *models.Mock {
	runOne := func(slice []*models.Mock, shared bool) *models.Mock {
		if len(slice) == 0 {
			return nil
		}
		var idx int
		if shared {
			idx = findBinaryMatchFilteredWithHitShared(ctx, mockDb, "rulea_unf", slice, reqBuffs, liveRaw, mxSim, accept, anyHit, rejectKeyFn, dateRankFn)
		} else {
			idx = findBinaryMatchFilteredWithHit(slice, reqBuffs, liveRaw, mxSim, accept, anyHit, rejectKeyFn, dateRankFn)
		}
		if idx >= 0 && idx < len(slice) {
			return slice[idx]
		}
		return nil
	}
	if !isRead || len(tcsMocks) <= 1 || genericBeforeFirstTest(mockDb) || !isTDSReadPacketBuf(reqBuffs) {
		return runOne(tcsMocks, useShared)
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(unwrapGenericBaseDB(mockDb))
	if !hasP || schedP == nil || curP < 0 {
		return runOne(tcsMocks, useShared)
	}
	var pres, earl, lat, owned []*models.Mock
	for _, m := range tcsMocks {
		if m == nil {
			continue
		}
		if outsideMockOwnedByTest(mockDb, m) {
			owned = append(owned, m)
		} else if isMockInPresentPause(m, curP, schedP, hasP) {
			pres = append(pres, m)
		} else if genericMockInFuturePause(mockDb, m) {
			lat = append(lat, m)
		} else {
			earl = append(earl, m)
		}
	}
	nonEmpty := 0
	for _, t := range [][]*models.Mock{pres, earl, lat, owned} {
		if len(t) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty <= 1 {
		return runOne(tcsMocks, useShared)
	}
	for _, tier := range [][]*models.Mock{pres, earl, lat, owned} {
		if m := runOne(tier, false); m != nil {
			return m
		}
	}
	return nil
}

func findBinaryMatchFilteredWithHitShared(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	tag string,
	tcsMocks []*models.Mock,
	reqBuffs [][]byte,
	liveRaw []byte,
	mxSim float64,
	accept func(*models.Mock) bool,
	anyHit *bool,
	rejectKeyFn func(*models.Mock) (outsideReadRejectKey, bool),
	dateRankFn func(*models.Mock) uint8,
) int {
	if mockDb == nil || outsideRuleABypassFastPathForTest.Load() || len(tcsMocks) <= genericShapeBucketBigShapeThreshold {
		return findBinaryMatchFilteredWithHit(tcsMocks, reqBuffs, liveRaw, mxSim, accept, anyHit, rejectKeyFn, dateRankFn)
	}
	baseThreshold := mxSim
	mxIdx := -1
	mxSlotScore := -1 << 30
	mxDateRank := uint8(0xff)
	req := newSentRequest(reqBuffs)
	scratchPtr := genericStreamScratchPool.Get().(*[]byte)
	defer genericStreamScratchPool.Put(scratchPtr)
	scratch := *scratchPtr
	var old [][][]byte
	liveCHQ, liveIsCHQ := parseClickHouseNativeQuery(liveRaw)
	liveLoginKind := genericOutsideLoginKind(liveRaw)
	liveAMQPTgt, liveIsAMQPTgt := extractAMQPOutsideTarget(liveRaw)
	liveSlots := extractOutsideReadFilterSlots(liveRaw)
	seenEval := make(map[genericReqPayloadSig]binaryFilteredEval, 16)
	const maxSeenEvalEntries = 2048

	idxByMock := make(map[*models.Mock]int, len(tcsMocks))
	for i, m := range tcsMocks {
		if m != nil {
			if _, exists := idxByMock[m]; !exists {
				idxByMock[m] = i
			}
		}
	}
	visitIdx := 0
	evalMock := func(mock *models.Mock) bool {
		idx := visitIdx
		visitIdx++
		if origIdx, ok := idxByMock[mock]; ok {
			idx = origIdx
		}
		if mock == nil {
			return false
		}
		noteGenericCandidateVisitForTest()
		sig, hasSig := genericSingleReqSig(mock)
		var prevEv binaryFilteredEval
		var hasPrevEv bool
		var curRejectKey outsideReadRejectKey
		hasCurRejectKey := false
		curRejectChecked := false
		candRank := dynamicval.DateZoneRankKnownZone
		hasCandRank := false
		if hasSig {
			prevEv, hasPrevEv = seenEval[sig]
			if hasPrevEv && prevEv.accepted {
				if prevEv.sim <= baseThreshold {
					return false
				}
				if anyHit != nil {
					*anyHit = true
				}
				if mxIdx != -1 && prevEv.sim < mxSim-1e-12 {
					return false
				}
				if prevEv.dateRank == dynamicval.DateZoneRankKnownZone {
					return false
				}
				if dateRankFn != nil {
					candRank = dateRankFn(mock)
					hasCandRank = true
				}
				if candRank >= prevEv.dateRank {
					return false
				}
			}
			if hasPrevEv && !prevEv.accepted && prevEv.hasRejectKey && rejectKeyFn != nil {
				curRejectKey, hasCurRejectKey = rejectKeyFn(mock)
				curRejectChecked = true
				if hasCurRejectKey && curRejectKey == prevEv.rejectKey {
					if prevEv.sim > baseThreshold && anyHit != nil {
						*anyHit = true
					}
					return false
				}
			}
		}
		var sim float64
		var recRaw []byte
		var hasRecRaw bool
		getRecRaw := func() ([]byte, bool) {
			if !hasRecRaw {
				recRaw, hasRecRaw = mockRecordedRawBounded(mock)
			}
			return recRaw, hasRecRaw
		}
		if hasPrevEv {
			sim = prevEv.sim
		} else {
			recorded := mock.Spec.GenericRequests
			nc := util.NewNoiseChecker(mock.Noise)
			minForRaw := mxSim
			if len(liveSlots) > 0 {
				minForRaw = baseThreshold
			} else if dateRankFn != nil && mxSim > baseThreshold {
				minForRaw = mxSim - 1e-9
				if minForRaw < baseThreshold {
					minForRaw = baseThreshold
				}
			}
			var noisy bool
			sim, noisy = bytesSimilarityWithThreshold(recorded, nc, req, minForRaw, scratch)
			if noisy {
				if pieces := similarPieceSpans(recorded, reqBuffs, &old); pieces != nil {
					if s := pieceSimilaritySpans(recorded, nc, pieces, scratch); s > sim {
						sim = s
					}
				}
			}
			if liveIsCHQ && liveCHQ.sql != "" {
				if rr, okR := getRecRaw(); okR {
					if recQ, okQ := parseClickHouseNativeQuery(rr); okQ && recQ.sql != "" {
						var s float64
						if recQ.sql == liveCHQ.sql {
							s = 1.0
						} else {
							recSQL := []byte(recQ.sql)
							liveSQL := []byte(liveCHQ.sql)
							s = exactJaccardStreams(len(recSQL), chunksByteStream([][]byte{recSQL}), len(liveSQL), chunksByteStream([][]byte{liveSQL}), minForRaw)
						}
						if s > sim {
							sim = s
						}
					}
				}
			}
			if baseThreshold < 0.9 && liveLoginKind != "" {
				if rr, okR := getRecRaw(); okR && genericOutsideLoginKind(rr) == liveLoginKind {
					rawSim := exactJaccardStreams(len(rr), chunksByteStream([][]byte{rr}), len(liveRaw), chunksByteStream([][]byte{liveRaw}), 0)
					boosted := 0.41 + 0.58*rawSim
					if boosted > sim {
						sim = boosted
					}
				}
			}
			if baseThreshold < 0.9 && liveIsAMQPTgt && liveAMQPTgt.verb != "publish" && len(liveAMQPTgt.targets) == 1 {
				if rr, okR := getRecRaw(); okR {
					if recT, okT := extractAMQPOutsideTarget(rr); okT && recT.verb == liveAMQPTgt.verb && len(recT.targets) == 1 &&
						recT.targets[0] != liveAMQPTgt.targets[0] && matchAMQPAppMadeName(recT.targets[0], liveAMQPTgt.targets[0]) {
						rawSim := exactJaccardStreams(len(rr), chunksByteStream([][]byte{rr}), len(liveRaw), chunksByteStream([][]byte{liveRaw}), 0)
						boosted := 0.41 + 0.58*rawSim
						if boosted > sim {
							sim = boosted
						}
					}
				}
			}
		}
		recordSeen := func(ev binaryFilteredEval) {
			if hasSig && (hasPrevEv || len(seenEval) < maxSeenEvalEntries) {
				seenEval[sig] = ev
			}
		}
		if sim <= baseThreshold {
			if !hasPrevEv {
				recordSeen(binaryFilteredEval{sim: sim, accepted: true})
			}
			return false
		}
		if anyHit != nil {
			*anyHit = true
		}
		betterSim := mxIdx == -1 || sim > mxSim+1e-12
		tiedSim := mxIdx != -1 && !betterSim && sim >= mxSim-1e-12
		if !betterSim && !tiedSim {
			if !hasPrevEv {
				recordSeen(binaryFilteredEval{sim: sim, accepted: true})
			}
			return false
		}
		slotScore := 0
		if len(liveSlots) > 0 {
			if hasPrevEv && prevEv.hasSlot {
				slotScore = prevEv.slotScore
			} else if rr, okR := getRecRaw(); okR {
				slotScore = outsideReadFilterSlotMatchScore(extractOutsideReadFilterSlots(rr), liveSlots)
			}
		}
		if tiedSim && dateRankFn == nil && slotScore <= mxSlotScore {
			if !hasPrevEv {
				recordSeen(binaryFilteredEval{sim: sim, slotScore: slotScore, hasSlot: len(liveSlots) > 0, accepted: true})
			}
			return false
		}
		if accept != nil && !accept(mock) {
			if !hasPrevEv {
				ev := binaryFilteredEval{sim: sim, slotScore: slotScore, hasSlot: len(liveSlots) > 0, accepted: false}
				if rejectKeyFn != nil {
					if !curRejectChecked {
						curRejectKey, hasCurRejectKey = rejectKeyFn(mock)
					}
					if hasCurRejectKey {
						ev.hasRejectKey = true
						ev.rejectKey = curRejectKey
					}
				}
				recordSeen(ev)
			}
			return false
		}
		if !hasCandRank && dateRankFn != nil {
			candRank = dateRankFn(mock)
		}
		if mxIdx != -1 {
			if betterSim {
				if candRank == genericOutsideDateZoneRankUnmatched && mxDateRank < genericOutsideDateZoneRankUnmatched {
					if !hasPrevEv || candRank < prevEv.dateRank {
						recordSeen(binaryFilteredEval{sim: sim, slotScore: slotScore, dateRank: candRank, hasSlot: len(liveSlots) > 0, accepted: true})
					}
					return false
				}
			} else if candRank > mxDateRank || (candRank == mxDateRank && (len(liveSlots) == 0 || slotScore <= mxSlotScore)) {
				if !hasPrevEv || candRank < prevEv.dateRank {
					recordSeen(binaryFilteredEval{sim: sim, slotScore: slotScore, dateRank: candRank, hasSlot: len(liveSlots) > 0, accepted: true})
				}
				return false
			}
		}
		recordSeen(binaryFilteredEval{sim: sim, slotScore: slotScore, dateRank: candRank, hasSlot: len(liveSlots) > 0, accepted: true})
		mxDateRank = candRank
		mxSim = sim
		mxSlotScore = slotScore
		mxIdx = idx
		return false
	}

	nowAt := integrations.AppClockNow(mockDb, time.Now())
	appZone := integrations.AppZoneOf(ctx)
	var zeroKey [32]byte
	viewTag := "bin:" + tag + "|" + strconv.Itoa(len(tcsMocks)) + "|" + strconv.Itoa(int(baseThreshold*100))
	stream := func(sCtx context.Context, visit func(m *models.Mock) bool) error {
		for i, m := range tcsMocks {
			if i&63 == 0 && sCtx != nil && sCtx.Err() != nil {
				return sCtx.Err()
			}
			if m != nil && !visit(m) {
				return nil
			}
		}
		return nil
	}
	if _, bErr := integrations.RunShapeBucketBatchedFallback(
		ctx, mockDb, models.GENERIC, "bin:"+tag, viewTag, zeroKey, nowAt, appZone, nil, stream, evalMock,
	); bErr != nil || (ctx != nil && ctx.Err() != nil) {
		return -1
	}
	return mxIdx
}

// genericOutsideDateZoneRankUnmatched is returned when dynamic comparison
// refuses or aborts before matching the date field, keeping refused candidates
// strictly worse than any matched date-zone rank (0, 1, or 2).
const genericOutsideDateZoneRankUnmatched uint8 = dynamicval.DateZoneRankMismatch + 1

func genericOutsideDateZoneRank(ctx context.Context, m *models.Mock, liveRaw []byte, baseOpts dynamicval.Options) uint8 {
	if m == nil || m.Spec.ReqTimestampMock.IsZero() || len(liveRaw) == 0 || len(liveRaw) > maxGenericDynamicValBytes {
		return dynamicval.DateZoneRankKnownZone
	}
	now := baseOpts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if !dynamicval.ClockDayMoved(m.Spec.ReqTimestampMock, now) {
		return dynamicval.DateZoneRankKnownZone
	}
	recRaw, ok := mockRecordedRawBounded(m)
	if !ok || len(recRaw) == 0 || bytes.Equal(recRaw, liveRaw) {
		return dynamicval.DateZoneRankKnownZone
	}
	candOpts := baseOpts
	candOpts.RecordedAt = m.Spec.ReqTimestampMock
	candOpts.Now = now
	if candOpts.AppZone == nil && ctx != nil {
		candOpts.AppZone = integrations.AppZoneOf(ctx)
	}
	recPrep := prepareGenericPayload(recRaw, false)
	livePrep := getOrPrepareLivePayload(ctx, liveRaw)
	work := 0
	res := matchGenericDynamicPreparedWithArraysNoise(ctx, recPrep, livePrep, candOpts, nil, genericDynamicScopeKey{}, false, true, util.NewNoiseChecker(m.Noise), &work)
	if res.aborted || !res.matched {
		return genericOutsideDateZoneRankUnmatched
	}
	return res.dateZoneRank
}

func findBinaryMatchFilteredWithHit(tcsMocks []*models.Mock, reqBuffs [][]byte, liveRaw []byte, mxSim float64, accept func(*models.Mock) bool, anyHit *bool, rejectKeyFn func(*models.Mock) (outsideReadRejectKey, bool), dateRankFn func(*models.Mock) uint8) int {
	baseThreshold := mxSim
	mxIdx := -1
	mxSlotScore := -1 << 30
	mxDateRank := uint8(0xff)
	req := newSentRequest(reqBuffs)
	scratchPtr := genericStreamScratchPool.Get().(*[]byte)
	defer genericStreamScratchPool.Put(scratchPtr)
	scratch := *scratchPtr
	var old [][][]byte
	liveCHQ, liveIsCHQ := parseClickHouseNativeQuery(liveRaw)
	liveLoginKind := genericOutsideLoginKind(liveRaw)
	liveAMQPTgt, liveIsAMQPTgt := extractAMQPOutsideTarget(liveRaw)
	liveSlots := extractOutsideReadFilterSlots(liveRaw)
	useDedup := !outsideRuleABypassFastPathForTest.Load() && len(tcsMocks) >= 8
	const maxSeenEvalEntries = 2048
	var seenEval map[genericReqPayloadSig]binaryFilteredEval
	if useDedup {
		seenEval = make(map[genericReqPayloadSig]binaryFilteredEval, 16)
	}
	for idx, mock := range tcsMocks {
		if mock == nil {
			continue
		}
		noteGenericCandidateVisitForTest()
		var sig genericReqPayloadSig
		var hasSig bool
		var prevEv binaryFilteredEval
		var hasPrevEv bool
		var curRejectKey outsideReadRejectKey
		hasCurRejectKey := false
		curRejectChecked := false
		candRank := dynamicval.DateZoneRankKnownZone
		hasCandRank := false
		if useDedup {
			sig, hasSig = genericSingleReqSig(mock)
			if hasSig {
				prevEv, hasPrevEv = seenEval[sig]
				if hasPrevEv && prevEv.accepted {
					if prevEv.sim <= baseThreshold {
						continue
					}
					if anyHit != nil {
						*anyHit = true
					}
					if mxIdx != -1 && prevEv.sim < mxSim-1e-12 {
						continue
					}
					if prevEv.dateRank == dynamicval.DateZoneRankKnownZone {
						// Rank 0 is unbeatable; skip dateRankFn on all duplicates.
						continue
					}
					if dateRankFn != nil {
						candRank = dateRankFn(mock)
						hasCandRank = true
					}
					if candRank >= prevEv.dateRank {
						// An identical non-noisy request payload with equal or
						// better date-zone rank already won (or was accepted
						// and beaten); since mxDateRank is non-increasing and
						// mxSim/mxSlotScore are non-decreasing within a rank,
						// this duplicate can never beat the current best.
						continue
					}
				}
				if hasPrevEv && !prevEv.accepted && prevEv.hasRejectKey && rejectKeyFn != nil {
					curRejectKey, hasCurRejectKey = rejectKeyFn(mock)
					curRejectChecked = true
					if hasCurRejectKey && curRejectKey == prevEv.rejectKey {
						if prevEv.sim > baseThreshold && anyHit != nil {
							*anyHit = true
						}
						continue
					}
				}
			}
		}
		var sim float64
		var recRaw []byte
		var hasRecRaw bool
		getRecRaw := func() ([]byte, bool) {
			if !hasRecRaw {
				recRaw, hasRecRaw = mockRecordedRawBounded(mock)
			}
			return recRaw, hasRecRaw
		}
		if hasPrevEv {
			sim = prevEv.sim
		} else {
			recorded := mock.Spec.GenericRequests
			nc := util.NewNoiseChecker(mock.Noise)
			// Pass baseThreshold (not mxSim) when liveSlots is non-empty so tied
			// candidates (e.g. ClickHouse queries differing only in a numeric
			// parameter) are never early-pruned before slot tie-breaking. When
			// dateRankFn is active, lower the pruning bar by 1e-9 so strictly
			// lower-similarity candidates still early-prune while exact
			// similarity ties survive for date-zone rank tie-breaking.
			minForRaw := mxSim
			if len(liveSlots) > 0 {
				minForRaw = baseThreshold
			} else if dateRankFn != nil && mxSim > baseThreshold {
				minForRaw = mxSim - 1e-9
				if minForRaw < baseThreshold {
					minForRaw = baseThreshold
				}
			}
			var noisy bool
			sim, noisy = bytesSimilarityWithThreshold(recorded, nc, req, minForRaw, scratch)
			if noisy {
				if pieces := similarPieceSpans(recorded, reqBuffs, &old); pieces != nil {
					if s := pieceSimilaritySpans(recorded, nc, pieces, scratch); s > sim {
						sim = s
					}
				}
			}
			// ClickHouse native Query packets wrap SQL inside ~60 bytes of varying
			// client metadata (query_id, addr:port, os_user, hostname). Always
			// compare SQL on the same scale across every ClickHouse candidate so
			// tied recordings preserve parameter matching and ordered selection.
			if liveIsCHQ && liveCHQ.sql != "" {
				if rr, okR := getRecRaw(); okR {
					if recQ, okQ := parseClickHouseNativeQuery(rr); okQ && recQ.sql != "" {
						var s float64
						if recQ.sql == liveCHQ.sql {
							s = 1.0
						} else {
							recSQL := []byte(recQ.sql)
							liveSQL := []byte(liveCHQ.sql)
							s = exactJaccardStreams(len(recSQL), chunksByteStream([][]byte{recSQL}), len(liveSQL), chunksByteStream([][]byte{liveSQL}), minForRaw)
						}
						if s > sim {
							sim = s
						}
					}
				}
			}
			// Same-protocol login/handshake frames outside a test (e.g. CI renamed
			// ClickHouse Hello, STOMP CONNECT, MQTT CONNECT, Bolt HELLO/LOGON,
			// LDAP Bind, AMQP start-ok): score every same-protocol login candidate
			// on the same unfiltered scale so higher byte similarity and ordered
			// ties stay consistent.
			if baseThreshold < 0.9 && liveLoginKind != "" {
				if rr, okR := getRecRaw(); okR && genericOutsideLoginKind(rr) == liveLoginKind {
					rawSim := exactJaccardStreams(len(rr), chunksByteStream([][]byte{rr}), len(liveRaw), chunksByteStream([][]byte{liveRaw}), 0)
					boosted := 0.41 + 0.58*rawSim
					if boosted > sim {
						sim = boosted
					}
				}
			}
			// AMQP queue.declare / basic.consume / basic.get frames with a short
			// queue prefix + varying Spring anonymous or K8s pod suffix (8..10-char
			// RS hash) can shift frame length bytes and dip just under raw 0.40;
			// score matching same-verb app-made AMQP targets consistently on the
			// unfiltered bar while keeping distinct plain queue names unboosted.
			if baseThreshold < 0.9 && liveIsAMQPTgt && liveAMQPTgt.verb != "publish" && len(liveAMQPTgt.targets) == 1 {
				if rr, okR := getRecRaw(); okR {
					if recT, okT := extractAMQPOutsideTarget(rr); okT && recT.verb == liveAMQPTgt.verb && len(recT.targets) == 1 &&
						recT.targets[0] != liveAMQPTgt.targets[0] && matchAMQPAppMadeName(recT.targets[0], liveAMQPTgt.targets[0]) {
						rawSim := exactJaccardStreams(len(rr), chunksByteStream([][]byte{rr}), len(liveRaw), chunksByteStream([][]byte{liveRaw}), 0)
						boosted := 0.41 + 0.58*rawSim
						if boosted > sim {
							sim = boosted
						}
					}
				}
			}
		}
		if sim <= baseThreshold {
			if hasSig && !hasPrevEv && len(seenEval) < maxSeenEvalEntries {
				seenEval[sig] = binaryFilteredEval{sim: sim, accepted: true}
			}
			continue
		}
		if anyHit != nil {
			*anyHit = true
		}
		betterSim := mxIdx == -1 || sim > mxSim+1e-12
		tiedSim := mxIdx != -1 && !betterSim && sim >= mxSim-1e-12
		if !betterSim && !tiedSim {
			if hasSig && !hasPrevEv && len(seenEval) < maxSeenEvalEntries {
				seenEval[sig] = binaryFilteredEval{sim: sim, accepted: true}
			}
			continue
		}
		slotScore := 0
		if len(liveSlots) > 0 {
			if hasPrevEv && prevEv.hasSlot {
				slotScore = prevEv.slotScore
			} else if rr, okR := getRecRaw(); okR {
				slotScore = outsideReadFilterSlotMatchScore(extractOutsideReadFilterSlots(rr), liveSlots)
			}
		}
		if tiedSim && dateRankFn == nil && slotScore <= mxSlotScore {
			if hasSig && !hasPrevEv && len(seenEval) < maxSeenEvalEntries {
				seenEval[sig] = binaryFilteredEval{sim: sim, slotScore: slotScore, hasSlot: len(liveSlots) > 0, accepted: true}
			}
			continue
		}
		if accept != nil && !accept(mock) {
			if hasSig && !hasPrevEv && len(seenEval) < maxSeenEvalEntries {
				ev := binaryFilteredEval{sim: sim, slotScore: slotScore, hasSlot: len(liveSlots) > 0, accepted: false}
				if rejectKeyFn != nil {
					if !curRejectChecked {
						curRejectKey, hasCurRejectKey = rejectKeyFn(mock)
					}
					if hasCurRejectKey {
						ev.hasRejectKey = true
						ev.rejectKey = curRejectKey
					}
				}
				seenEval[sig] = ev
			}
			continue
		}
		if !hasCandRank && dateRankFn != nil {
			candRank = dateRankFn(mock)
		}
		if mxIdx != -1 {
			if betterSim {
				if candRank == genericOutsideDateZoneRankUnmatched && mxDateRank < genericOutsideDateZoneRankUnmatched {
					if hasSig && ((!hasPrevEv && len(seenEval) < maxSeenEvalEntries) || (hasPrevEv && candRank < prevEv.dateRank)) {
						seenEval[sig] = binaryFilteredEval{sim: sim, slotScore: slotScore, dateRank: candRank, hasSlot: len(liveSlots) > 0, accepted: true}
					}
					continue
				}
			} else {
				// Tied on similarity: prefer lower dateZoneRank, then higher slotScore.
				if candRank > mxDateRank || (candRank == mxDateRank && (len(liveSlots) == 0 || slotScore <= mxSlotScore)) {
					if hasSig && ((!hasPrevEv && len(seenEval) < maxSeenEvalEntries) || (hasPrevEv && candRank < prevEv.dateRank)) {
						seenEval[sig] = binaryFilteredEval{sim: sim, slotScore: slotScore, dateRank: candRank, hasSlot: len(liveSlots) > 0, accepted: true}
					}
					continue
				}
			}
		}
		if hasSig && (hasPrevEv || len(seenEval) < maxSeenEvalEntries) {
			seenEval[sig] = binaryFilteredEval{sim: sim, slotScore: slotScore, dateRank: candRank, hasSlot: len(liveSlots) > 0, accepted: true}
		}
		mxDateRank = candRank
		mxSim = sim
		mxSlotScore = slotScore
		mxIdx = idx
	}
	return mxIdx
}

// outsideReadFilterSlotMatchScore ranks candidates when similarity scores tie:
// more exact-equal parameter/setting/filter slots (and fewer differing slots)
// strictly win before falling back to the not-yet-answered poll order.
func outsideReadFilterSlotMatchScore(recSlots, liveSlots []outsideReadFilterSlot) int {
	if len(recSlots) == 0 || len(liveSlots) == 0 {
		return 0
	}
	recByKey := make(map[string]string, len(recSlots))
	for _, s := range recSlots {
		recByKey[s.key] = s.val
	}
	score := 0
	for _, ls := range liveSlots {
		if rv, ok := recByKey[ls.key]; ok {
			if rv == ls.val {
				score += 2
			} else {
				score--
			}
		}
	}
	return score
}

func genericOutsideLoginKind(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if isClickHouseNativeHello(raw) {
		return "ch_hello"
	}
	if _, ok := parseLDAPBindRequest(raw); ok {
		return "ldap_bind"
	}
	if _, ok := parseSTOMPConnectFrame(raw); ok {
		return "stomp_connect"
	}
	if _, ok := parseMQTTConnectPacket(raw); ok {
		return "mqtt_connect"
	}
	if msgs, ok := parseBoltPackStreamMessages(raw); ok && len(msgs) > 0 {
		for _, m := range msgs {
			if m.tag == 0x01 {
				return "bolt_hello"
			}
			if m.tag == 0x6a {
				return "bolt_logon"
			}
		}
	}
	if frames := parseLeadingAMQP091Frames(raw); len(frames) > 0 && frames[0].frameType == 1 && len(frames[0].payload) >= 4 {
		cls := binary.BigEndian.Uint16(frames[0].payload[0:2])
		meth := binary.BigEndian.Uint16(frames[0].payload[2:4])
		if cls == 10 && meth == 11 { // connection.start-ok
			return "amqp_start_ok"
		}
	}
	return ""
}

func mockRecordedRawBounded(cand *models.Mock) ([]byte, bool) {
	if cand == nil || len(cand.Spec.GenericRequests) == 0 {
		return nil, false
	}
	if recRaw, ok := recordedPayloadsBytes(cand.Spec.GenericRequests, maxGenericDynamicValBytes); ok {
		return recRaw, true
	}
	recPrefix, _, okP := recordedPayloadsPrefix(cand.Spec.GenericRequests, oversizedPrefixBytes)
	if !okP || len(recPrefix) == 0 {
		return nil, false
	}
	return recPrefix, true
}

func outsideRuleACandidateAllowed(mockDb integrations.MockMemDb, cand *models.Mock, sentReq *sentRequest, liveRaw []byte, allCands []*models.Mock, poolCache **outsideRuleAPoolMetaCache, baseOpts dynamicval.Options, isRead bool) bool {
	return outsideRuleACandidateAllowedWithHook(mockDb, cand, sentReq, liveRaw, allCands, poolCache, baseOpts, isRead, false, false, nil, false)
}

func outsideRuleACandidateAllowedWithHook(mockDb integrations.MockMemDb, cand *models.Mock, sentReq *sentRequest, liveRaw []byte, allCands []*models.Mock, poolCache **outsideRuleAPoolMetaCache, baseOpts dynamicval.Options, isRead bool, maskInlineNumbers bool, hasHookResult bool, hookRaw []byte, okHook bool) bool {
	if len(liveRaw) == 0 {
		return false
	}
	recRaw, ok := mockRecordedRawBounded(cand)
	if !ok {
		return false
	}
	if bytes.Equal(recRaw, liveRaw) {
		return true
	}
	if len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03 || liveRaw[0] == 0x10) {
		if !hasHookResult {
			hookRaw, okHook = applyGenericPayloadHook(liveRaw)
		}
		if okHook && genericExactOutsideBytesMatch(recRaw, hookRaw) {
			return true
		}
		if isRead && okHook && len(hookRaw) > 0 && genericMockHasRequestMask(cand) &&
			(liveRaw[0] == 0x01 || liveRaw[0] == 0x03) {
			if !tdsHookedFieldsMatchRecorded(recRaw, liveRaw, hookRaw) {
				return false
			}
			if liveSB, okL := ExtractGenericShapeBucketLive(nil, liveRaw, nil, 0); okL && !liveSB.IsWrite {
				appMade := getOrBuildGenericShapeAppMadeInfo(mockDb, liveSB.ShapeKey, allCands, nil)
				if recShape, recExt, okR := extractGenericShapeBucketMockWithShape(cand); okR && !recExt.Undecided &&
					recShape == liveSB.ShapeKey && genericExtractedHasSafeUUIDSlotWithAppMade(recExt, appMade) &&
					!genericReadCandidateSafeSlotsMatchWithAppMade(mockDb, cand, liveSB, true, nil, appMade, baseOpts.IsKnownRecordedValue) {
					return false
				}
			}
		}
	}
	if genericMockHasRequestMask(cand) && len(cand.Noise) > 0 && sentReq != nil {
		if genericMarkedRowBlockedByRecordedElsewhere(context.Background(), mockDb, cand, nil, liveRaw, baseOpts) ||
			!genericLearnedMarkAllowsCandidate(context.Background(), mockDb, nil, liveRaw, cand, allCands, baseOpts) {
			return false
		}
		nc := util.NewNoiseChecker(cand.Noise)
		if sentReq.isRecorded(cand.Spec.GenericRequests, nc, false) || sentReq.isRecordedMasked(cand.Spec.GenericRequests, nc) {
			return true
		}
	}
	compareRaw := liveRaw
	if okHook && len(hookRaw) > 0 && genericMockHasRequestMask(cand) {
		compareRaw = hookRaw
	}
	if outsideRuleAViolatesSameThingGuard(recRaw, compareRaw, baseOpts, isRead) {
		return false
	}
	if outsideRuleAViolatesChangedWHOGuard(recRaw, compareRaw, baseOpts) {
		return false
	}
	if (isRead || !outsideRuleAWriteSkipsKnownCustomerGuard(mockDb, cand, compareRaw, allCands, poolCache, baseOpts)) &&
		outsideRuleAViolatesKnownCustomerGuard(recRaw, compareRaw, baseOpts) {
		return false
	}
	_, isSTOMPSub := parseSTOMPSubscribeFrame(compareRaw)
	if (isRead || isSTOMPSub) && outsideRuleAViolatesReadFilterOnlyOneGuardWithMode(mockDb, cand, recRaw, compareRaw, allCands, poolCache, baseOpts, maskInlineNumbers) {
		return false
	}
	return true
}

func isGenericOutsideHandshakeOrLoginBuf(reqBuff [][]byte) bool {
	total := totalBytes(reqBuff)
	if total <= 0 || total > maxGenericDynamicValBytes {
		return false
	}
	return isGenericOutsideHandshakeOrLogin(joinChunksBounded(reqBuff, total))
}

func isGenericOutsideHandshakeOrLogin(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if stripped := stripClickHouseLeadingAddendum(raw); len(stripped) == 1 && stripped[0] == 0x04 {
		return true
	}
	if isClickHouseNativeHello(raw) {
		return true
	}
	if _, ok := parseLDAPBindRequest(raw); ok {
		return true
	}
	if _, ok := parseSTOMPConnectFrame(raw); ok {
		return true
	}
	if _, ok := parseMQTTConnectPacket(raw); ok {
		return true
	}
	if len(raw) >= 4 && raw[0] == 0x60 && raw[1] == 0x60 && raw[2] == 0xb0 && raw[3] == 0x17 {
		return true
	}
	if msgs, ok := parseBoltPackStreamMessages(raw); ok && len(msgs) > 0 {
		allAuth := true
		for _, m := range msgs {
			if m.tag != 0x01 && m.tag != 0x6a && m.tag != 0x0f {
				allAuth = false
				break
			}
		}
		if allAuth {
			return true
		}
	}
	if len(raw) == 8 && bytes.Equal(raw, []byte{'A', 'M', 'Q', 'P', 0, 0, 9, 1}) {
		return true
	}
	if frames := parseLeadingAMQP091Frames(raw); len(frames) > 0 && frames[0].frameType == 1 && len(frames[0].payload) >= 4 {
		cls := binary.BigEndian.Uint16(frames[0].payload[0:2])
		if cls == 10 || cls == 20 { // AMQP connection (start-ok/tune-ok/open) and channel.open
			return true
		}
	}
	if op, ok := parseCassandraRequestOpcode(raw); ok && (op == 0x01 || op == 0x05 || op == 0x0f) {
		return true
	}
	if len(raw) >= 8 && (raw[0] == 0x12 || raw[0] == 0x10) &&
		raw[4] == 0x00 && raw[5] == 0x00 && raw[7] == 0x00 && (raw[1]&^0x1b) == 0 {
		pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
		if pktLen >= 8 && pktLen <= len(raw) && (raw[1]&0x01 == 0 || pktLen == len(raw)) {
			return true
		}
	}
	if len(raw) == 2 && raw[0] == 0xc0 && raw[1] == 0x00 {
		return true
	}
	if utf8.Valid(raw) {
		fields := strings.Fields(strings.ToLower(string(raw)))
		if len(fields) > 0 {
			switch fields[0] {
			case "helo", "ehlo", "noop", "quit", "ping", "auth", "connect", "info":
				return true
			}
		}
	}
	return false
}

// outsideRuleAViolatesKnownCustomerGuard implements Guard (b): refuse when a
// differing live customer/user/tenant value in the call is known from another
// recording (IsKnownRecordedValue), excluding login frames, dates, UUIDs, and
// pure numbers.
func outsideRuleAViolatesKnownCustomerGuard(recRaw, liveRaw []byte, baseOpts dynamicval.Options) bool {
	if baseOpts.IsKnownRecordedValue == nil {
		return false
	}
	if isGenericOutsideHandshakeOrLogin(liveRaw) {
		return false
	}
	recVals := extractOutsideGuardValues(recRaw)
	liveVals := extractOutsideGuardValues(liveRaw)
	if len(liveVals) == 0 {
		return false
	}
	recMasked := make(map[string]struct{}, len(recVals))
	for v := range recVals {
		recMasked[maskOutsideTargetName(v)] = struct{}{}
	}
	for lv := range liveVals {
		if _, same := recVals[lv]; same {
			continue
		}
		if _, sameMasked := recMasked[maskOutsideTargetName(lv)]; sameMasked {
			continue
		}
		if isOutsideGuardIgnorableToken(lv) {
			continue
		}
		if baseOpts.IsKnownRecordedValue(lv) {
			return true
		}
	}
	return false
}

func isOutsideGuardIgnorableToken(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return true
	}
	if ruleADateRe.MatchString(s) || ruleAYearMonthRe.MatchString(s) || ruleAUUIDRe.MatchString(s) {
		return true
	}
	if isPlainNumericWord(s) {
		return true
	}
	switch strings.ToLower(s) {
	case "true", "false", "null", "none", "select", "insert", "update", "delete",
		"from", "where", "into", "values", "limit", "offset", "order", "group",
		"and", "not", "set", "get", "put", "post", "head", "send", "publish",
		"application/json", "text/plain", "utf-8", "default", "localhost":
		return true
	}
	return false
}

func extractOutsideGuardValues(raw []byte) map[string]struct{} {
	out := make(map[string]struct{}, 16)
	addVal := func(v string) {
		v = strings.TrimSpace(v)
		if len(v) < 2 || len(v) > 256 {
			return
		}
		out[v] = struct{}{}
	}
	var walkJSON func(v any, parentIsWHO bool, depth int)
	walkJSON = func(v any, parentIsWHO bool, depth int) {
		if depth > 12 {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			for k, mv := range x {
				keyIsWHO := isOutsideWHOKey(k)
				effWHO := keyIsWHO || (parentIsWHO && isOutsideWHOChildKey(k))
				switch tv := mv.(type) {
				case map[string]any, []any:
					walkJSON(tv, keyIsWHO, depth+1)
				case string:
					if effWHO {
						addVal(tv)
					}
				}
			}
		case []any:
			for _, elem := range x {
				walkJSON(elem, parentIsWHO, depth+1)
			}
		case string:
			if parentIsWHO {
				addVal(x)
			}
		}
	}
	extractText := func(text string) {
		trimmed := strings.TrimSpace(text)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			var doc any
			if json.Unmarshal([]byte(trimmed), &doc) == nil {
				walkJSON(doc, false, 0)
				return
			}
		}
		// Extract single-quoted SQL/text literals.
		for i := 0; i < len(text); i++ {
			if text[i] == '\'' {
				j := i + 1
				for j < len(text) && text[j] != '\'' {
					if text[j] == '\\' && j+1 < len(text) {
						j += 2
						continue
					}
					j++
				}
				if j < len(text) && j > i+1 {
					addVal(text[i+1 : j])
					i = j
				}
			}
		}
		// Extract key=value / key:value scalar tokens and slash-delimited topic/path segments.
		for _, tok := range strings.Fields(text) {
			tok = strings.Trim(tok, ",;()[]{}'\"")
			if eq := strings.IndexAny(tok, "=:"); eq > 0 && eq+1 < len(tok) {
				rhs := strings.Trim(tok[eq+1:], "'\",;()")
				addVal(rhs)
			}
			if strings.Contains(tok, "/") {
				for _, seg := range strings.Split(tok, "/") {
					seg = strings.Trim(seg, "'\",;()")
					addVal(seg)
				}
			}
		}
	}

	if tds, ok := extractTDSOutsideReadMeta(raw); ok {
		for _, sl := range tds.slots {
			addVal(sl.val)
		}
		return out
	}
	if q, ok := parseClickHouseNativeQuery(raw); ok {
		extractText(q.sql)
		for k, v := range q.settings {
			if !isClickHouseOrderOnlySetting(k) && !isClickHouseDiagnosticSetting(k) {
				addVal(strings.Trim(v, "'"))
			}
		}
		for _, v := range q.params {
			addVal(strings.Trim(v, "'"))
		}
		if q.quotaKey != "" {
			addVal(q.quotaKey)
		}
		return out
	}
	if cql, ok := extractCQLQueryString(raw); ok {
		extractText(cql)
		return out
	}
	if pkt, ok := parseMQTTPublishPacket(raw); ok {
		for _, seg := range strings.Split(pkt.topic, "/") {
			addVal(seg)
		}
		if utf8.Valid(pkt.payload) {
			extractText(string(pkt.payload))
		}
		return out
	}
	if sf, ok := parseSTOMPSendFrame(raw); ok {
		for _, seg := range strings.Split(sf.destination, "/") {
			addVal(seg)
		}
		for _, h := range sf.headers {
			if !strings.EqualFold(h.name, "receipt") && !strings.EqualFold(h.name, "content-type") {
				addVal(h.val)
			}
		}
		if utf8.Valid(sf.body) {
			extractText(string(sf.body))
		}
		return out
	}
	if sf, ok := parseSTOMPSubscribeFrame(raw); ok {
		for _, seg := range strings.Split(sf.destination, "/") {
			addVal(seg)
		}
		for _, h := range sf.headers {
			if !strings.EqualFold(h.name, "receipt") && !strings.EqualFold(h.name, "id") && !strings.EqualFold(h.name, "ack") {
				addVal(h.val)
			}
		}
		return out
	}
	if utf8.Valid(raw) {
		extractText(string(raw))
		return out
	}
	for _, run := range extractBinaryTextRuns(raw) {
		extractText(string(run.data))
	}
	return out
}

type outsideTarget struct {
	kind    string
	verb    string
	targets []string
}

func maskOutsideTargetName(s string) string {
	s = strings.ToLower(strings.TrimSpace(strings.Trim(s, "`\"'[];,()")))
	s = ruleAUUIDRe.ReplaceAllString(s, "<id>")
	s = ruleADateRe.ReplaceAllString(s, "${1}<date>${2}")
	s = ruleAYearMonthRe.ReplaceAllString(s, "${1}<ym>${2}")
	s = ruleALongHexRe.ReplaceAllStringFunc(s, func(m string) string {
		if !strings.ContainsAny(m, "abcdefABCDEF") {
			return m
		}
		if m[0] == ':' || m[0] == '/' || m[0] == '_' || m[0] == '-' {
			return m[:1] + "<id>"
		}
		return "<id>"
	})
	return s
}

func stripSQLCommentsPreserveQuotedIdents(sql string, stripSingleQuoted bool) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); i++ {
		ch := sql[i]
		if ch == '-' && i+1 < len(sql) && sql[i+1] == '-' {
			b.WriteByte(' ')
			i += 2
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(sql) && sql[i+1] == '*' {
			b.WriteByte(' ')
			i += 2
			for i+1 < len(sql) && (sql[i] != '*' || sql[i+1] != '/') {
				i++
			}
			if i+1 < len(sql) {
				i++
			}
			continue
		}
		if ch == '\'' {
			if !stripSingleQuoted {
				b.WriteByte(ch)
				continue
			}
			b.WriteByte(' ')
			i++
			for i < len(sql) {
				if sql[i] == '\\' && i+1 < len(sql) {
					i += 2
					continue
				}
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			continue
		}
		if ch == '`' || ch == '"' {
			// Strip identifier quote delimiters while keeping the quoted name.
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func extractCQLQueryString(raw []byte) (string, bool) {
	if len(raw) < 13 {
		return "", false
	}
	if inner, ok := unwrapCassandraV5Frames(raw); ok {
		raw = inner
	}
	op, ok := parseCassandraRequestOpcode(raw)
	if !ok || (op != 0x07 && op != 0x09) || len(raw) < 13 {
		return "", false
	}
	qLen := int(binary.BigEndian.Uint32(raw[9:13]))
	if qLen <= 0 || 13+qLen > len(raw) {
		return "", false
	}
	return string(raw[13 : 13+qLen]), true
}

func isClickHouseDiagnosticSetting(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "log_comment", "http_user_agent", "client_name", "query_id":
		return true
	}
	return false
}

func cleanRawOutsideTargetName(s string) string {
	return strings.ToLower(strings.TrimSpace(strings.Trim(s, "`\"'[];,()")))
}

func cleanCasePreservingTargetName(s string) string {
	return strings.TrimSpace(strings.Trim(s, "`\"'[];,()"))
}

func extractSQLTarget(sql string) (outsideTarget, bool) {
	cleaned := strings.TrimSpace(stripSQLCommentsPreserveQuotedIdents(sql, true))
	if cleaned == "" {
		return outsideTarget{}, false
	}
	rawToks := strings.FieldsFunc(cleaned, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' && r != '-'
	})
	if len(rawToks) == 0 {
		return outsideTarget{}, false
	}
	verb := strings.ToUpper(rawToks[0])
	switch verb {
	case "SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXISTS", "EXPLAIN",
		"INSERT", "UPDATE", "DELETE", "REPLACE", "MERGE", "ALTER", "TRUNCATE":
	default:
		return outsideTarget{}, false
	}
	// SHOW TABLES [FROM|IN <db>] [LIKE...] and SHOW DATABASES name a database
	// qualifier rather than a table; keep the SHOW subcommand as the target so
	// a renamed CI database (shop -> shop_ci) is ordered by similarity and
	// never refused as a different table.
	if verb == "SHOW" && len(rawToks) >= 2 {
		sub := strings.ToUpper(rawToks[1])
		if sub == "TABLES" || sub == "DATABASES" || sub == "SCHEMAS" || sub == "DICTIONARIES" || sub == "VIEWS" {
			return outsideTarget{
				kind:    "sql",
				verb:    verb,
				targets: []string{strings.ToLower(sub)},
			}, true
		}
	}
	var tables []string
	for i := 0; i < len(rawToks); i++ {
		u := strings.ToUpper(rawToks[i])
		if (u == "FROM" || u == "JOIN" || u == "INTO" || u == "UPDATE" || u == "DESCRIBE" || u == "DESC" || u == "EXISTS" || u == "TRUNCATE") && i+1 < len(rawToks) {
			next := rawToks[i+1]
			nextU := strings.ToUpper(next)
			if nextU == "TABLE" && i+2 < len(rawToks) {
				next = rawToks[i+2]
				nextU = strings.ToUpper(next)
			}
			if nextU != "SELECT" && nextU != "LATERAL" && nextU != "VALUES" && nextU != "SET" {
				tables = append(tables, cleanRawOutsideTargetName(next))
			}
		}
	}
	if verb == "SHOW" && len(tables) == 0 && len(rawToks) >= 2 {
		tables = append(tables, cleanRawOutsideTargetName(rawToks[1]))
	}
	return outsideTarget{
		kind:    "sql",
		verb:    verb,
		targets: tables,
	}, true
}

func extractRESPTarget(raw []byte) (outsideTarget, bool) {
	if len(raw) < 4 || raw[0] != '*' {
		return outsideTarget{}, false
	}
	lines := bytes.Split(raw, []byte("\r\n"))
	var args []string
	for i := 1; i+1 < len(lines); i++ {
		if len(lines[i]) > 0 && lines[i][0] == '$' {
			args = append(args, string(lines[i+1]))
			i++
		}
	}
	if len(args) < 2 {
		return outsideTarget{}, false
	}
	verb := strings.ToLower(strings.TrimSpace(args[0]))
	switch verb {
	case "get", "mget", "hget", "hgetall", "hmget", "lrange", "lindex", "llen",
		"smembers", "sismember", "scard", "zrange", "zscore", "zcard", "exists", "ttl", "pttl",
		"set", "setex", "psetex", "setnx", "hset", "lpush", "rpush", "sadd", "zadd", "del", "incr", "decr", "publish":
		return outsideTarget{
			kind:    "kv",
			verb:    verb,
			targets: []string{cleanRawOutsideTargetName(args[1])},
		}, true
	}
	return outsideTarget{}, false
}

func extractAMQPOutsideTarget(raw []byte) (outsideTarget, bool) {
	frames := parseLeadingAMQP091Frames(raw)
	for _, f := range frames {
		if f.frameType != 1 || len(f.payload) < 7 {
			continue
		}
		cls := binary.BigEndian.Uint16(f.payload[0:2])
		meth := binary.BigEndian.Uint16(f.payload[2:4])
		readShortStr := func(pos int) (string, int, bool) {
			if pos >= len(f.payload) {
				return "", pos, false
			}
			n := int(f.payload[pos])
			pos++
			if pos+n > len(f.payload) {
				return "", pos, false
			}
			return string(f.payload[pos : pos+n]), pos + n, true
		}
		if cls == 60 && meth == 40 { // basic.publish
			exch, pos, ok1 := readShortStr(6) // skip 2-byte reserved1
			if !ok1 {
				continue
			}
			rk, _, ok2 := readShortStr(pos)
			if !ok2 || (exch == "" && rk == "") {
				continue
			}
			return outsideTarget{
				kind:    "amqp",
				verb:    "publish",
				targets: []string{cleanCasePreservingTargetName(exch + "/" + rk)},
			}, true
		}
		if cls == 60 && (meth == 20 || meth == 70) { // basic.consume / basic.get
			q, _, ok1 := readShortStr(6)
			if !ok1 || q == "" {
				continue
			}
			verb := "consume"
			if meth == 70 {
				verb = "get"
			}
			return outsideTarget{
				kind:    "amqp",
				verb:    verb,
				targets: []string{cleanCasePreservingTargetName(q)},
			}, true
		}
		if cls == 50 && meth == 10 { // queue.declare
			q, _, ok1 := readShortStr(6)
			if !ok1 || q == "" {
				continue
			}
			return outsideTarget{
				kind:    "amqp",
				verb:    "queue.declare",
				targets: []string{cleanCasePreservingTargetName(q)},
			}, true
		}
	}
	return outsideTarget{}, false
}

func extractLDAPSearchBaseDN(raw []byte) (string, bool) {
	if len(raw) < 10 || raw[0] != 0x30 {
		return "", false
	}
	seqLen, pos, ok := parseBERLength(raw, 1)
	if !ok || pos+seqLen != len(raw) {
		return "", false
	}
	if pos >= len(raw) || raw[pos] != 0x02 {
		return "", false
	}
	idLen, idStart, ok := parseBERLength(raw, pos+1)
	if !ok || idLen < 1 || idLen > 4 || idStart+idLen >= len(raw) {
		return "", false
	}
	opPos := idStart + idLen
	if opPos >= len(raw) || raw[opPos] != 0x63 { // SearchRequest
		return "", false
	}
	opLen, p, ok := parseBERLength(raw, opPos+1)
	if !ok || p+opLen > len(raw) || p >= p+opLen || raw[p] != 0x04 {
		return "", false
	}
	dnLen, dnStart, ok := parseBERLength(raw, p+1)
	if !ok || dnStart+dnLen > p+opLen {
		return "", false
	}
	return string(raw[dnStart : dnStart+dnLen]), true
}

type tdsOutsideReadMeta struct {
	target outsideTarget
	sql    string
	slots  []outsideReadFilterSlot
}

// extractTDSOutsideReadMeta extracts target table/verb, normalized SQL text,
// and bound filter parameters from MS-TDS 0x01 (SQL_BATCH, including Rails
// EXEC sp_executesql) and 0x03 (RPC Request, including sp_executesql /
// sp_prepare / sp_prepexec / sp_execute) packets so the outside second-look
// guards judge MS-TDS text and numeric filter values with the same strictness
// as UTF-8 SQL protocols.
func extractTDSOutsideReadMeta(raw []byte) (tdsOutsideReadMeta, bool) {
	if len(raw) < 8 || (raw[0] != 0x01 && raw[0] != 0x03) {
		return tdsOutsideReadMeta{}, false
	}
	pktType, payload, ok := reassembleTDSPacket(raw)
	if !ok || len(payload) == 0 {
		return tdsOutsideReadMeta{}, false
	}
	if pktType == 0x01 {
		sqlText, okSQL := decodeUTF16LEString(skipTDSAllHeaders(payload))
		if !okSQL || !isPlausibleTDSSQLText(sqlText) {
			return tdsOutsideReadMeta{}, false
		}
		toks, okTok := tokenizeTDSSQL(sqlText)
		if !okTok || len(toks) == 0 {
			return tdsOutsideReadMeta{}, false
		}
		_, tokCols := extractTDSSQLParamColumnMap(toks)
		targetSQL := sqlText
		argStart := 0
		isExecSp := false
		if innerSQL, stmtTokIdx, okInner := extractTDSExecSpExecuteSQLInnerSQLTokens(toks); okInner {
			isExecSp = true
			targetSQL = innerSQL
			argStart = stmtTokIdx + 1
			if argStart < len(toks) && toks[argStart].kind == tdsSQLTokPunct && toks[argStart].text == "," {
				argStart++
				pIdx := argStart
				if pIdx+1 < len(toks) && toks[pIdx].kind == tdsSQLTokWord &&
					(strings.EqualFold(toks[pIdx].text, "@params") || strings.EqualFold(toks[pIdx].text, "@parameters")) &&
					toks[pIdx+1].kind == tdsSQLTokPunct && toks[pIdx+1].text == "=" {
					pIdx += 2
				}
				if pIdx < len(toks) && toks[pIdx].kind == tdsSQLTokString {
					argStart = pIdx + 1
					if argStart < len(toks) && toks[argStart].kind == tdsSQLTokPunct && toks[argStart].text == "," {
						argStart++
					}
				}
			}
		}
		tgt, okTgt := extractSQLTarget(targetSQL)
		if !okTgt {
			return tdsOutsideReadMeta{}, false
		}
		var slots []outsideReadFilterSlot
		pos := 0
		if isExecSp {
			if innerToks, okIT := tokenizeTDSSQL(targetSQL); okIT {
				_, innerCols := extractTDSSQLParamColumnMap(innerToks)
				for i, tk := range innerToks {
					if tk.kind == tdsSQLTokString || (tk.kind == tdsSQLTokWord && isPlainNumericWord(tk.text) && innerCols[i] != "") {
						slots = append(slots, outsideReadFilterSlot{
							key:   "tds_sql#" + strconv.Itoa(pos),
							field: innerCols[i],
							val:   strings.TrimSpace(tk.text),
						})
						pos++
					}
				}
			}
		}
		for i := argStart; i < len(toks); i++ {
			tk := toks[i]
			if tk.kind == tdsSQLTokString || (tk.kind == tdsSQLTokWord && isPlainNumericWord(tk.text) && (isExecSp || tokCols[i] != "")) {
				slots = append(slots, outsideReadFilterSlot{
					key:   "tds_sql#" + strconv.Itoa(pos),
					field: tokCols[i],
					val:   strings.TrimSpace(tk.text),
				})
				pos++
			}
		}
		return tdsOutsideReadMeta{target: tgt, sql: targetSQL, slots: slots}, true
	}

	rpc, okRPC := parseTDSRPCRequest(payload)
	if !okRPC {
		return tdsOutsideReadMeta{}, false
	}
	stmtIdx, declIdx, boundStart := -1, -1, 0
	switch rpc.procID {
	case 10: // sp_executesql
		if len(rpc.params) >= 1 {
			stmtIdx = 0
		}
		if len(rpc.params) >= 2 {
			declIdx = 1
		}
		boundStart = 2
	case 11, 13: // sp_prepare, sp_prepexec
		if len(rpc.params) >= 2 {
			declIdx = 1
		}
		if len(rpc.params) >= 3 {
			stmtIdx = 2
		}
		boundStart = 3
	case 12: // sp_execute
		boundStart = 1
	case 15: // sp_unprepare
		return tdsOutsideReadMeta{}, false
	}
	var targetSQL string
	var tgt outsideTarget
	var paramCols map[string]string
	var declNames []string
	if declIdx >= 0 && declIdx < len(rpc.params) && !rpc.params[declIdx].isNull {
		declNames = parseTDSParamDeclNames(rpc.params[declIdx].val)
	}
	if stmtIdx >= 0 && stmtIdx < len(rpc.params) && !rpc.params[stmtIdx].isNull {
		stmt := rpc.params[stmtIdx].val
		targetSQL = stmt
		if inner, okInner := extractTDSExecSpExecuteSQLInnerSQL(stmt); okInner {
			targetSQL = inner
		}
		var okTgt bool
		tgt, okTgt = extractSQLTarget(targetSQL)
		if !okTgt {
			return tdsOutsideReadMeta{}, false
		}
		if stmtToks, okTok := tokenizeTDSSQL(targetSQL); okTok {
			paramCols, _ = extractTDSSQLParamColumnMap(stmtToks)
		}
	} else if rpc.procID == 12 || (rpc.procID == 0 && rpc.procName != "") {
		verb := "sp_execute"
		if rpc.procID == 0 {
			verb = strings.ToLower(stripTDSSQLQuotes(rpc.procName))
		}
		tgt = outsideTarget{
			kind:    "tds_rpc",
			verb:    verb,
			targets: []string{verb},
		}
	} else {
		return tdsOutsideReadMeta{}, false
	}
	var slots []outsideReadFilterSlot
	pos := 0
	if targetSQL != "" {
		if stmtToks, okTok := tokenizeTDSSQL(targetSQL); okTok {
			_, stmtCols := extractTDSSQLParamColumnMap(stmtToks)
			for i, tk := range stmtToks {
				if tk.kind == tdsSQLTokString || (tk.kind == tdsSQLTokWord && isPlainNumericWord(tk.text) && stmtCols[i] != "") {
					slots = append(slots, outsideReadFilterSlot{
						key:   "tds_sql#" + strconv.Itoa(pos),
						field: stmtCols[i],
						val:   strings.TrimSpace(tk.text),
					})
					pos++
				}
			}
		}
	}
	for i := boundStart; i < len(rpc.params); i++ {
		p := rpc.params[i]
		val := strings.TrimSpace(p.val)
		if p.isNull {
			val = "NULL"
		}
		pName := strings.TrimPrefix(p.name, "@")
		if pName == "" && boundStart > 0 {
			if bi := i - boundStart; bi < len(declNames) {
				pName = declNames[bi]
			}
		}
		col := pName
		if mapped := paramCols[strings.ToLower(pName)]; mapped != "" {
			col = mapped
		}
		slots = append(slots, outsideReadFilterSlot{
			key:   "tds_rpc#" + strconv.Itoa(i),
			field: col,
			val:   val,
		})
	}
	return tdsOutsideReadMeta{target: tgt, sql: targetSQL, slots: slots}, true
}

func extractOutsideTarget(raw []byte) (outsideTarget, bool) {
	if tds, ok := extractTDSOutsideReadMeta(raw); ok {
		return tds.target, true
	}
	if q, ok := parseClickHouseNativeQuery(raw); ok {
		return extractSQLTarget(q.sql)
	}
	if cql, ok := extractCQLQueryString(raw); ok {
		return extractSQLTarget(cql)
	}
	if t, ok := extractAMQPOutsideTarget(raw); ok {
		return t, true
	}
	if baseDN, ok := extractLDAPSearchBaseDN(raw); ok {
		return outsideTarget{
			kind:    "ldap",
			verb:    "search",
			targets: []string{cleanRawOutsideTargetName(baseDN)},
		}, true
	}
	if pkt, ok := parseMQTTPublishPacket(raw); ok {
		return outsideTarget{
			kind:    "mqtt_pub",
			verb:    "publish",
			targets: []string{cleanRawOutsideTargetName(pkt.topic)},
		}, true
	}
	if sf, ok := parseSTOMPSendFrame(raw); ok {
		return outsideTarget{
			kind:    "stomp_send",
			verb:    "send",
			targets: []string{cleanRawOutsideTargetName(sf.destination)},
		}, true
	}
	if sf, ok := parseSTOMPSubscribeFrame(raw); ok {
		return outsideTarget{
			kind:    "stomp_sub",
			verb:    "subscribe",
			targets: []string{cleanRawOutsideTargetName(sf.destination)},
		}, true
	}
	if msgs, ok := parseBoltPackStreamMessages(raw); ok && len(msgs) > 0 {
		for _, m := range msgs {
			if m.tag == 0x10 && len(m.fields) > 0 {
				if cypher, okStr := m.fields[0].(string); okStr {
					var labels []string
					verb := "CYPHER"
					if fs := strings.Fields(cypher); len(fs) > 0 {
						verb = strings.ToUpper(fs[0])
					}
					for _, tok := range strings.Fields(cypher) {
						if idx := strings.IndexByte(tok, ':'); idx >= 0 && idx+1 < len(tok) {
							lbl := strings.Trim(tok[idx+1:], "()[]{};,")
							if lbl != "" {
								labels = append(labels, cleanRawOutsideTargetName(lbl))
							}
						}
					}
					return outsideTarget{kind: "cypher", verb: verb, targets: labels}, true
				}
			}
		}
	}
	// Memcached binary GET/SET opcodes.
	if len(raw) >= 24 && raw[0] == 0x80 {
		op := raw[1]
		var verb string
		switch op {
		case 0x00, 0x09, 0x0c, 0x0d:
			verb = "get"
		case 0x01, 0x02, 0x03, 0x04, 0x11, 0x12, 0x13, 0x14:
			verb = "write"
		}
		if verb != "" {
			kLen := int(binary.BigEndian.Uint16(raw[2:4]))
			extLen := int(raw[4])
			start := 24 + extLen
			if kLen > 0 && start+kLen <= len(raw) {
				return outsideTarget{
					kind:    "mc",
					verb:    verb,
					targets: []string{cleanRawOutsideTargetName(string(raw[start : start+kLen]))},
				}, true
			}
		}
	}
	if t, ok := extractRESPTarget(raw); ok {
		return t, true
	}
	if utf8.Valid(raw) {
		trimmed := strings.TrimSpace(string(raw))
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var obj map[string]any
			if json.Unmarshal([]byte(trimmed), &obj) == nil {
				verb := ""
				for _, k := range []string{"op", "action", "method", "cmd"} {
					if s, ok := obj[k].(string); ok && s != "" {
						verb = strings.ToLower(s)
						break
					}
				}
				var targets []string
				for _, k := range []string{"table", "collection", "key", "path", "topic", "index", "entity", "resource"} {
					if s, ok := obj[k].(string); ok && s != "" {
						targets = append(targets, k+"="+cleanRawOutsideTargetName(s))
					}
				}
				if len(targets) > 0 {
					return outsideTarget{kind: "json", verb: verb, targets: targets}, true
				}
			}
		}
		if t, ok := extractSQLTarget(trimmed); ok {
			return t, true
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 {
			v := strings.ToLower(fields[0])
			switch v {
			case "get", "gets", "gat", "gats", "mget", "mg", "hget", "hgetall", "hmget",
				"lrange", "lindex", "llen", "smembers", "sismember", "scard",
				"zrange", "zscore", "zcard", "exists", "ttl", "pttl",
				"fetch", "read", "lookup", "find", "search", "query", "list", "head", "count",
				"set", "put", "post", "del", "delete":
				return outsideTarget{
					kind:    "kv",
					verb:    v,
					targets: []string{cleanRawOutsideTargetName(fields[1])},
				}, true
			}
		}
	}
	return outsideTarget{}, false
}

func outsideTargetsMatch(recTargets, liveTargets []string, kind string, opts dynamicval.Options) bool {
	if len(recTargets) != len(liveTargets) {
		return false
	}
	tOpts := opts
	tOpts.SQLName = kind == "sql"
	// Do not let IsKnownRecordedValue refuse a valid date/month/hour bucket
	// rename whose recorded table name is naturally in the recorded set.
	tOpts.IsKnownRecordedValue = nil
	for i := range liveTargets {
		rName, lName := recTargets[i], liveTargets[i]
		if rName == lName {
			continue
		}
		if kind == "json" {
			rEq, lEq := strings.IndexByte(rName, '='), strings.IndexByte(lName, '=')
			if rEq < 0 || lEq < 0 || rName[:rEq] != lName[:lEq] {
				return false
			}
			rName, lName = rName[rEq+1:], lName[lEq+1:]
			if rName == lName {
				continue
			}
		}
		if kind == "amqp" && matchAMQPAppMadeName(rName, lName) {
			continue
		}
		if kind == "sql" {
			// Allow renamed leading database/keyspace qualifiers (e.g.
			// shop.products -> shop_ci.products, ks.users -> ks_ci.users)
			// while still comparing the unqualified table name strictly.
			if dot := strings.LastIndexByte(rName, '.'); dot >= 0 && dot+1 < len(rName) {
				rName = rName[dot+1:]
			}
			if dot := strings.LastIndexByte(lName, '.'); dot >= 0 && dot+1 < len(lName) {
				lName = lName[dot+1:]
			}
			if rName == lName {
				continue
			}
		}
		if kind == "ldap" {
			// Allow renamed dc= domain components in LDAP base DNs
			// (e.g. ou=users,dc=prod,dc=local -> ou=users,dc=ci,dc=local)
			// while keeping non-dc= RDN parts (ou=, cn=, o=) strict.
			rNonDC := stripLDAPDomainRDNs(rName)
			lNonDC := stripLDAPDomainRDNs(lName)
			if rNonDC == lNonDC {
				continue
			}
			if rNonDC == "" || lNonDC == "" {
				return false
			}
			rName, lName = rNonDC, lNonDC
		}
		v, _ := dynamicval.MatchTableNameVerdict(rName, lName, tOpts)
		if v == dynamicval.VerdictDifferent {
			return false
		}
	}
	return true
}

func stripLDAPDomainRDNs(dn string) string {
	parts := strings.Split(dn, ",")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "dc=") {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, ",")
}

func matchAMQPAppMadeName(rec, live string) bool {
	if rec == live {
		return true
	}
	rSlash := strings.IndexByte(rec, '/')
	lSlash := strings.IndexByte(live, '/')
	if rSlash >= 0 && lSlash >= 0 {
		return matchAMQPAppMadeSegment(rec[:rSlash], live[:lSlash]) &&
			matchAMQPAppMadeSegment(rec[rSlash+1:], live[lSlash+1:])
	}
	if rSlash >= 0 || lSlash >= 0 {
		return false
	}
	return matchAMQPAppMadeSegment(rec, live)
}

func matchAMQPAppMadeSegment(a, b string) bool {
	if a == b {
		return true
	}
	// Spring Cloud Stream / RabbitMQ anonymous queue suffix:
	// <prefix>.anonymous.<22 base64url chars>
	const anonMark = ".anonymous."
	if ia, ib := strings.LastIndex(a, anonMark), strings.LastIndex(b, anonMark); ia >= 0 && ia == ib && a[:ia] == b[:ib] {
		sa, sb := a[ia+len(anonMark):], b[ib+len(anonMark):]
		if isBase64URLTokenLen(sa, 22) && isBase64URLTokenLen(sb, 22) {
			return true
		}
	}
	// Spring AMQP generated queue name: spring.gen-<22 base64url chars>
	const springGenPrefix = "spring.gen-"
	if strings.HasPrefix(a, springGenPrefix) && strings.HasPrefix(b, springGenPrefix) {
		sa, sb := a[len(springGenPrefix):], b[len(springGenPrefix):]
		if isBase64URLTokenLen(sa, 22) && isBase64URLTokenLen(sb, 22) {
			return true
		}
	}
	// Kubernetes pod name suffix: <prefix>-<7..10 k8s-safe rs-hash>-<5 k8s-safe pod>
	// using Kubernetes' exact safe-alphanum alphabet (bcdfghjklmnpqrstvwxz2456789)
	// so English words like order-created-event vs order-refunded-event never match.
	if pa, rsa, poda, okA := splitK8sPodQueueName(a); okA {
		if pb, rsb, podb, okB := splitK8sPodQueueName(b); okB && pa == pb {
			if isK8sSafeAlnumLen(rsa, 7, 10) && isK8sSafeAlnumLen(rsb, 7, 10) &&
				isK8sSafeAlnumLen(poda, 5, 5) && isK8sSafeAlnumLen(podb, 5, 5) {
				return true
			}
		}
	}
	return false
}

func isBase64URLTokenLen(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func splitK8sPodQueueName(s string) (prefix, rsHash, podHash string, ok bool) {
	last := strings.LastIndexByte(s, '-')
	if last <= 0 || last+1 >= len(s) {
		return "", "", "", false
	}
	podHash = s[last+1:]
	rem := s[:last]
	prev := strings.LastIndexByte(rem, '-')
	if prev <= 0 || prev+1 >= len(rem) {
		return "", "", "", false
	}
	rsHash = rem[prev+1:]
	prefix = rem[:prev]
	return prefix, rsHash, podHash, true
}

func isK8sSafeAlnumLen(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'b', 'c', 'd', 'f', 'g', 'h', 'j', 'k', 'l', 'm', 'n', 'p', 'q', 'r', 's', 't', 'v', 'w', 'x', 'z',
			'2', '4', '5', '6', '7', '8', '9':
			continue
		default:
			return false
		}
	}
	return true
}

// outsideRuleAViolatesSameThingGuard implements Guard (c) for BOTH reads and
// writes: only answer with a recording of the same thing (same key, path,
// table, collection, topic/queue, or statement), apart from dates and app-made
// parts in the name (checked with shared dynamicval.MatchTableNameVerdict).
func outsideRuleAViolatesSameThingGuard(recRaw, liveRaw []byte, opts dynamicval.Options, isRead bool) bool {
	liveLogin := isGenericOutsideHandshakeOrLogin(liveRaw)
	recLogin := isGenericOutsideHandshakeOrLogin(recRaw)
	if liveLogin || recLogin {
		return liveLogin != recLogin
	}
	if isRead && !isGenericReadRequest([][]byte{recRaw}) {
		return true
	}
	if outsideTextLineFormMismatch(recRaw, liveRaw) {
		return true
	}
	liveT, okL := extractOutsideTarget(liveRaw)
	if !okL {
		return false
	}
	recT, okR := extractOutsideTarget(recRaw)
	if !okR {
		return true
	}
	if recT.kind != liveT.kind || recT.verb != liveT.verb {
		return true
	}
	if len(liveT.targets) > 0 || len(recT.targets) > 0 {
		if !outsideTargetsMatch(recT.targets, liveT.targets, liveT.kind, opts) {
			return true
		}
	}
	return false
}

type outsideReadFilterSlot struct {
	key   string
	field string
	val   string
}

func extractOutsideReadFilterSlots(raw []byte) []outsideReadFilterSlot {
	var slots []outsideReadFilterSlot
	extractSQLQuotes := func(sql string) {
		noComments := stripSQLCommentsPreserveQuotedIdents(sql, false)
		pos := 0
		for i := 0; i < len(noComments); i++ {
			if noComments[i] == '\'' {
				j := i + 1
				for j < len(noComments) && noComments[j] != '\'' {
					if noComments[j] == '\\' && j+1 < len(noComments) {
						j += 2
						continue
					}
					j++
				}
				if j < len(noComments) && j > i+1 {
					slots = append(slots, outsideReadFilterSlot{
						key: "sql#" + strconv.Itoa(pos),
						val: strings.TrimSpace(noComments[i+1 : j]),
					})
					pos++
					i = j
				}
			}
		}
	}
	if tds, ok := extractTDSOutsideReadMeta(raw); ok {
		return tds.slots
	}
	if q, ok := parseClickHouseNativeQuery(raw); ok {
		extractSQLQuotes(q.sql)
		if len(q.settings) > 0 {
			keys := make([]string, 0, len(q.settings))
			for k := range q.settings {
				if !isClickHouseOrderOnlySetting(k) && !isClickHouseDiagnosticSetting(k) {
					keys = append(keys, k)
				}
			}
			slices.Sort(keys)
			for _, k := range keys {
				slots = append(slots, outsideReadFilterSlot{
					key:   "setting:" + k,
					field: k,
					val:   strings.TrimSpace(strings.Trim(q.settings[k], "'")),
				})
			}
		}
		if len(q.params) > 0 {
			keys := make([]string, 0, len(q.params))
			for k := range q.params {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				slots = append(slots, outsideReadFilterSlot{
					key:   "param:" + k,
					field: k,
					val:   strings.TrimSpace(strings.Trim(q.params[k], "'")),
				})
			}
		}
	} else if cql, ok := extractCQLQueryString(raw); ok {
		extractSQLQuotes(cql)
	} else if sf, ok := parseSTOMPSubscribeFrame(raw); ok {
		for _, h := range sf.headers {
			if strings.EqualFold(h.name, "selector") && strings.TrimSpace(h.val) != "" {
				extractSQLQuotes(h.val)
			}
		}
	} else if utf8.Valid(raw) {
		s := strings.TrimSpace(string(raw))
		if len(s) > 0 && s[0] == '{' {
			var obj map[string]any
			if json.Unmarshal([]byte(s), &obj) == nil {
				keys := make([]string, 0, len(obj))
				for k := range obj {
					switch k {
					case "op", "action", "method", "cmd", "table", "collection", "key", "path", "topic", "index", "entity", "resource":
						continue
					}
					if _, ok := obj[k].(string); ok {
						keys = append(keys, k)
					}
				}
				slices.Sort(keys)
				for _, k := range keys {
					sv, _ := obj[k].(string)
					slots = append(slots, outsideReadFilterSlot{
						key:   "json:" + k,
						field: k,
						val:   strings.TrimSpace(sv),
					})
				}
			}
		} else {
			extractedTextJSON := false
			if !strings.ContainsAny(s, "\r\n") && (strings.Contains(s, "{") || strings.Contains(s, "[")) {
				fields := strings.Fields(s)
				for fi, tok := range fields {
					if len(tok) >= 2 && (tok[0] == '{' || tok[0] == '[') {
						if dec, okDec := decodeJSONUseNumber([]byte(tok)); okDec {
							var leaves []rawGenericSlot
							if appendGenericEmbeddedJSONScalarSlots("tok"+strconv.Itoa(fi), dec, 0, &leaves) && len(leaves) > 0 {
								extractedTextJSON = true
								for _, lv := range leaves {
									slots = append(slots, outsideReadFilterSlot{
										key:   "txtjson:" + lv.fieldName,
										field: lv.fieldName,
										val:   strings.TrimSpace(lv.val),
									})
								}
							}
						}
					} else if extractedTextJSON && isGenericSlotDate(tok) {
						slots = append(slots, outsideReadFilterSlot{
							key: "txtdate#" + strconv.Itoa(fi),
							val: strings.TrimSpace(tok),
						})
					}
				}
			}
			if !extractedTextJSON {
				extractSQLQuotes(s)
			}
		}
	}
	return slots
}

type outsideRuleAPoolMetaEntry struct {
	target        outsideTarget
	hasTgt        bool
	tmpl          string
	tmplNumMasked string
	slots         []outsideReadFilterSlot
	recAt         time.Time
	respDigest    [32]byte
	hasRespDigest bool
	isErrResp     bool
	isTDSErrResp  bool
}

type outsideRuleAPoolBucketKey struct {
	kind      string
	verb      string
	tmpl      string
	slotCount int
}

type outsideRuleAPoolMetaCache struct {
	entries        []outsideRuleAPoolMetaEntry
	byKey          map[outsideRuleAPoolBucketKey][]int
	byKeyNumMasked map[outsideRuleAPoolBucketKey][]int
}

// maskTDSComparedNumbersInSQL replaces ONLY inline numeric literals that map
// to a compared SQL column in extractTDSSQLParamColumnMap (matching the exact
// numeric slots emitted by extractTDSOutsideReadMeta). Unmapped numbers such
// as IN (1001, 1002), BETWEEN 1 AND 1000, modulo expressions, or COALESCE
// defaults stay verbatim in the template so differing literal lists are never
// merged across workers.
func maskTDSComparedNumbersInSQL(sql string) string {
	if sql == "" {
		return ""
	}
	toks, ok := tokenizeTDSSQL(sql)
	if !ok || len(toks) == 0 {
		return sql
	}
	_, tokCols := extractTDSSQLParamColumnMap(toks)
	if len(tokCols) == 0 {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql))
	last := 0
	replaced := false
	for i, tk := range toks {
		if tk.kind != tdsSQLTokWord || !isPlainNumericWord(tk.text) || tokCols[i] == "" {
			continue
		}
		if tk.start < last || tk.end > len(sql) || tk.start >= tk.end {
			continue
		}
		b.WriteString(sql[last:tk.start])
		b.WriteString("<n>")
		last = tk.end
		replaced = true
	}
	if !replaced {
		return sql
	}
	b.WriteString(sql[last:])
	return b.String()
}

func extractOutsideReadSQLTemplateMaskedComparedNumbers(raw []byte) string {
	if tds, ok := extractTDSOutsideReadMeta(raw); ok && tds.sql != "" {
		maskedSQL := maskTDSComparedNumbersInSQL(tds.sql)
		cleaned := stripSQLCommentsPreserveQuotedIdents(maskedSQL, true)
		stripped := stripSQLTableQualifiersForTemplate(cleaned)
		return maskOutsideTargetName(stripped)
	}
	return extractOutsideReadSQLTemplate(raw)
}

func isTDSErrorResponseBytes(rb []byte) bool {
	return len(rb) > 8 && rb[0] == 0x04 && rb[8] == 0xaa
}

func outsideResponseBytesLookLikeError(rb []byte) bool {
	if len(rb) == 0 {
		return false
	}
	// ClickHouse Native Server Exception packet (code 0x02, non-zero LE error code).
	if len(rb) >= 6 && rb[0] == 0x02 && binary.LittleEndian.Uint32(rb[1:5]) != 0 {
		return true
	}
	// Cassandra CQL Error response frame (v3..v5 response 0x83..0x85, opcode 0x00).
	if len(rb) >= 9 && (rb[0] == 0x83 || rb[0] == 0x84 || rb[0] == 0x85) && rb[4] == 0x00 {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(string(rb)))
	if strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "-err") ||
		strings.HasPrefix(lower, "err:") || strings.HasPrefix(lower, "exception") ||
		strings.Contains(lower, "db::exception") || strings.Contains(lower, "sqlstate") ||
		strings.Contains(lower, "duplicate key") || strings.Contains(lower, "constraint") {
		return true
	}
	return false
}

func outsideResponseLooksLikeError(resps []models.Payload) bool {
	if len(resps) == 0 {
		return false
	}
	rb, ok := recordedPayloadsBytes(resps, 64*1024)
	if !ok || len(rb) == 0 {
		return false
	}
	return outsideResponseBytesLookLikeError(rb)
}

func canonicalOutsideRuleARespBytes(m *models.Mock, rb []byte) []byte {
	if len(rb) >= 8 && rb[0] == 0x04 {
		validTDS := true
		off := 0
		for off < len(rb) {
			if off+8 > len(rb) || rb[off] != 0x04 {
				validTDS = false
				break
			}
			pktLen := int(binary.BigEndian.Uint16(rb[off+2 : off+4]))
			if pktLen < 8 || off+pktLen > len(rb) {
				validTDS = false
				break
			}
			off += pktLen
		}
		if validTDS && off == len(rb) {
			out := make([]byte, len(rb))
			copy(out, rb)
			for pos := 0; pos < len(out); {
				pktLen := int(binary.BigEndian.Uint16(out[pos+2 : pos+4]))
				out[pos+4] = 0
				out[pos+5] = 0
				out[pos+6] = 0
				out[pos+7] = 0
				pos += pktLen
			}
			if m != nil && isTDSPrepareOrPrepExecMock(m) {
				zeroTDSPreparedHandleInResponse(out)
			}
			return out
		}
	}
	return rb
}

var genericRuleAPoolMetaBuilds atomic.Int64

func getOutsideRuleAPoolMeta(allCands []*models.Mock, cachePtr **outsideRuleAPoolMetaCache) *outsideRuleAPoolMetaCache {
	if cachePtr != nil && *cachePtr != nil {
		return *cachePtr
	}
	genericRuleAPoolMetaBuilds.Add(1)
	c := &outsideRuleAPoolMetaCache{
		entries: make([]outsideRuleAPoolMetaEntry, 0, len(allCands)),
	}
	type parsedReqMeta struct {
		ok            bool
		target        outsideTarget
		hasTgt        bool
		tmpl          string
		tmplNumMasked string
		slots         []outsideReadFilterSlot
	}
	type parsedRespMeta struct {
		respDigest    [32]byte
		hasRespDigest bool
		isErrResp     bool
		isTDSErrResp  bool
	}
	useDedup := !outsideRuleABypassFastPathForTest.Load() && len(allCands) >= 8
	var reqMemo map[genericReqPayloadSig]parsedReqMeta
	var respMemo map[genericReqPayloadSig]parsedRespMeta
	type entrySigMeta struct {
		sig    genericReqPayloadSig
		hasSig bool
	}
	var entrySigs []entrySigMeta
	if useDedup {
		reqMemo = make(map[genericReqPayloadSig]parsedReqMeta, 16)
		respMemo = make(map[genericReqPayloadSig]parsedRespMeta, 16)
		entrySigs = make([]entrySigMeta, 0, len(allCands))
	}
	for _, m := range allCands {
		var rMeta parsedReqMeta
		var rSigCur genericReqPayloadSig
		var hasRSigCur bool
		if useDedup {
			if rSig, okSig := genericSingleReqSig(m); okSig {
				rSigCur = rSig
				hasRSigCur = true
				if cached, hit := reqMemo[rSig]; hit {
					rMeta = cached
				} else {
					if mRaw, ok := mockRecordedRawBounded(m); ok {
						mT, okT := extractOutsideTarget(mRaw)
						rMeta = parsedReqMeta{
							ok:            true,
							target:        mT,
							hasTgt:        okT,
							tmpl:          extractOutsideReadSQLTemplate(mRaw),
							tmplNumMasked: extractOutsideReadSQLTemplateMaskedComparedNumbers(mRaw),
							slots:         extractOutsideReadFilterSlots(mRaw),
						}
					}
					reqMemo[rSig] = rMeta
				}
			} else if mRaw, ok := mockRecordedRawBounded(m); ok {
				mT, okT := extractOutsideTarget(mRaw)
				rMeta = parsedReqMeta{
					ok:            true,
					target:        mT,
					hasTgt:        okT,
					tmpl:          extractOutsideReadSQLTemplate(mRaw),
					tmplNumMasked: extractOutsideReadSQLTemplateMaskedComparedNumbers(mRaw),
					slots:         extractOutsideReadFilterSlots(mRaw),
				}
			}
		} else if mRaw, ok := mockRecordedRawBounded(m); ok {
			mT, okT := extractOutsideTarget(mRaw)
			rMeta = parsedReqMeta{
				ok:            true,
				target:        mT,
				hasTgt:        okT,
				tmpl:          extractOutsideReadSQLTemplate(mRaw),
				tmplNumMasked: extractOutsideReadSQLTemplateMaskedComparedNumbers(mRaw),
				slots:         extractOutsideReadFilterSlots(mRaw),
			}
		}
		if !rMeta.ok {
			continue
		}
		var recAt time.Time
		var respM parsedRespMeta
		if m != nil {
			recAt = m.Spec.ReqTimestampMock
			if len(m.Spec.GenericResponses) > 0 {
				if useDedup {
					if respSig, okSig := genericSingleRespSig(m); okSig {
						if cached, hit := respMemo[respSig]; hit {
							respM = cached
						} else {
							if rb, okR := recordedPayloadsBytes(m.Spec.GenericResponses, 64*1024); okR && len(rb) > 0 {
								canon := canonicalOutsideRuleARespBytes(m, rb)
								respM.respDigest = sha256.Sum256(canon)
								respM.hasRespDigest = true
								respM.isErrResp = outsideResponseBytesLookLikeError(rb)
								respM.isTDSErrResp = isTDSErrorResponseBytes(rb)
							}
							respMemo[respSig] = respM
						}
					} else if rb, okR := recordedPayloadsBytes(m.Spec.GenericResponses, 64*1024); okR && len(rb) > 0 {
						canon := canonicalOutsideRuleARespBytes(m, rb)
						respM.respDigest = sha256.Sum256(canon)
						respM.hasRespDigest = true
						respM.isErrResp = outsideResponseBytesLookLikeError(rb)
						respM.isTDSErrResp = isTDSErrorResponseBytes(rb)
					}
				} else if rb, okR := recordedPayloadsBytes(m.Spec.GenericResponses, 64*1024); okR && len(rb) > 0 {
					canon := canonicalOutsideRuleARespBytes(m, rb)
					respM.respDigest = sha256.Sum256(canon)
					respM.hasRespDigest = true
					respM.isErrResp = outsideResponseBytesLookLikeError(rb)
					respM.isTDSErrResp = isTDSErrorResponseBytes(rb)
				}
			}
		}
		c.entries = append(c.entries, outsideRuleAPoolMetaEntry{
			target:        rMeta.target,
			hasTgt:        rMeta.hasTgt,
			tmpl:          rMeta.tmpl,
			tmplNumMasked: rMeta.tmplNumMasked,
			slots:         rMeta.slots,
			recAt:         recAt,
			respDigest:    respM.respDigest,
			hasRespDigest: respM.hasRespDigest,
			isErrResp:     respM.isErrResp,
			isTDSErrResp:  respM.isTDSErrResp,
		})
		if useDedup {
			entrySigs = append(entrySigs, entrySigMeta{sig: rSigCur, hasSig: hasRSigCur})
		}
	}
	if !outsideRuleABypassFastPathForTest.Load() && len(c.entries) >= 8 {
		c.byKey = make(map[outsideRuleAPoolBucketKey][]int, 16)
		c.byKeyNumMasked = make(map[outsideRuleAPoolBucketKey][]int, 16)
		type bucketEntryDedupKey struct {
			sig           genericReqPayloadSig
			respDigest    [32]byte
			hasRespDigest bool
			isErrResp     bool
			isTDSErrResp  bool
		}
		targetHasDigit := func(tgts []string) bool {
			for _, t := range tgts {
				for i := 0; i < len(t); i++ {
					if t[i] >= '0' && t[i] <= '9' {
						return true
					}
				}
			}
			return false
		}
		var seenByKey map[outsideRuleAPoolBucketKey]map[bucketEntryDedupKey]struct{}
		var seenByKeyNM map[outsideRuleAPoolBucketKey]map[bucketEntryDedupKey]struct{}
		if useDedup {
			seenByKey = make(map[outsideRuleAPoolBucketKey]map[bucketEntryDedupKey]struct{}, 16)
			seenByKeyNM = make(map[outsideRuleAPoolBucketKey]map[bucketEntryDedupKey]struct{}, 16)
		}
		for idx := range c.entries {
			e := &c.entries[idx]
			if !e.hasTgt {
				continue
			}
			k := outsideRuleAPoolBucketKey{
				kind:      e.target.kind,
				verb:      e.target.verb,
				tmpl:      e.tmpl,
				slotCount: len(e.slots),
			}
			kn := outsideRuleAPoolBucketKey{
				kind:      e.target.kind,
				verb:      e.target.verb,
				tmpl:      e.tmplNumMasked,
				slotCount: len(e.slots),
			}
			if useDedup && idx < len(entrySigs) && entrySigs[idx].hasSig && !targetHasDigit(e.target.targets) {
				dk := bucketEntryDedupKey{
					sig:           entrySigs[idx].sig,
					respDigest:    e.respDigest,
					hasRespDigest: e.hasRespDigest,
					isErrResp:     e.isErrResp,
					isTDSErrResp:  e.isTDSErrResp,
				}
				sm := seenByKey[k]
				if sm == nil {
					sm = make(map[bucketEntryDedupKey]struct{}, 8)
					seenByKey[k] = sm
				}
				if _, dup := sm[dk]; !dup {
					sm[dk] = struct{}{}
					c.byKey[k] = append(c.byKey[k], idx)
				}
				smn := seenByKeyNM[kn]
				if smn == nil {
					smn = make(map[bucketEntryDedupKey]struct{}, 8)
					seenByKeyNM[kn] = smn
				}
				if _, dup := smn[dk]; !dup {
					smn[dk] = struct{}{}
					c.byKeyNumMasked[kn] = append(c.byKeyNumMasked[kn], idx)
				}
				continue
			}
			c.byKey[k] = append(c.byKey[k], idx)
			c.byKeyNumMasked[kn] = append(c.byKeyNumMasked[kn], idx)
		}
	}
	if cachePtr != nil {
		*cachePtr = c
	}
	return c
}

func getOutsideRuleAPoolMetaForDB(mockDb integrations.MockMemDb, allCands []*models.Mock, cachePtr **outsideRuleAPoolMetaCache) *outsideRuleAPoolMetaCache {
	if cachePtr != nil && *cachePtr != nil {
		return *cachePtr
	}
	if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil && !outsideRuleABypassFastPathForTest.Load() && len(allCands) >= 16 {
		if shared := echo.getOrBuildSharedRuleAPoolMeta(context.Background(), mockDb, echoEp, allCands); shared != nil {
			if cachePtr != nil {
				*cachePtr = shared
			}
			return shared
		}
	}
	return getOutsideRuleAPoolMeta(allCands, cachePtr)
}

// outsideRuleAWriteSkipsKnownCustomerGuard reports whether an outside-test
// write may skip Guard (b) after Guard (c) and the WHO guard already passed:
// - For SQL INSERT statements, skip Guard (b) whenever no same-table INSERT
// recording carries an error answer (accepting 1 recording or multiple
// recordings whose answers differ in elapsed-time/progress bytes).
// - For other outside writes, skip Guard (b) when at least two same-target
// recordings exist and all share byte-identical response payloads.
func outsideRuleAWriteSkipsKnownCustomerGuard(mockDb integrations.MockMemDb, cand *models.Mock, liveRaw []byte, allCands []*models.Mock, poolCache **outsideRuleAPoolMetaCache, baseOpts dynamicval.Options) bool {
	if cand == nil || len(cand.Spec.GenericResponses) == 0 {
		return false
	}
	liveT, okL := extractOutsideTarget(liveRaw)
	if !okL {
		// A non-read outside write with no extractable target (e.g. a
		// ClickHouse native Data block or Cassandra prepared EXECUTE) skips
		// Guard (b) when neither cand nor any same-shape no-target recording
		// holds an error answer, so batch cuts mixing known words still serve.
		if outsideResponseLooksLikeError(cand.Spec.GenericResponses) {
			return false
		}
		meta := getOutsideRuleAPoolMetaForDB(mockDb, allCands, poolCache)
		for _, entry := range meta.entries {
			if !entry.hasTgt && entry.isErrResp {
				return false
			}
		}
		return true
	}
	meta := getOutsideRuleAPoolMetaForDB(mockDb, allCands, poolCache)
	if liveT.kind == "sql" && strings.EqualFold(liveT.verb, "insert") {
		if outsideResponseLooksLikeError(cand.Spec.GenericResponses) {
			return false
		}
		for _, entry := range meta.entries {
			if !entry.hasTgt || entry.target.kind != liveT.kind || entry.target.verb != liveT.verb {
				continue
			}
			mOpts := baseOpts
			mOpts.RecordedAt = entry.recAt
			if !outsideTargetsMatch(entry.target.targets, liveT.targets, liveT.kind, mOpts) {
				continue
			}
			if entry.isErrResp {
				return false
			}
		}
		return true
	}
	if len(allCands) < 2 {
		return false
	}
	candResp, okResp := recordedPayloadsBytes(cand.Spec.GenericResponses, 64*1024)
	if !okResp || len(candResp) == 0 {
		return false
	}
	wantDigest := sha256.Sum256(canonicalOutsideRuleARespBytes(cand, candResp))
	sameTargetCount := 0
	for _, entry := range meta.entries {
		if !entry.hasTgt || entry.target.kind != liveT.kind || entry.target.verb != liveT.verb {
			continue
		}
		mOpts := baseOpts
		mOpts.RecordedAt = entry.recAt
		if !outsideTargetsMatch(entry.target.targets, liveT.targets, liveT.kind, mOpts) {
			continue
		}
		if !entry.hasRespDigest || entry.respDigest != wantDigest {
			return false
		}
		sameTargetCount++
	}
	return sameTargetCount >= 2
}

// recordOutsideRuleAWriteUUIDBindings records recorded->live UUID bindings
// from a served outside write so subsequent gap reads follow them.
func recordOutsideRuleAWriteUUIDBindings(mockDb integrations.MockMemDb, matched *models.Mock, liveRaw []byte) {
	if mockDb == nil || matched == nil || len(liveRaw) == 0 {
		return
	}
	recRaw, ok := mockRecordedRawBounded(matched)
	if !ok {
		return
	}
	recSlots := extractOutsideReadFilterSlots(recRaw)
	liveSlots := extractOutsideReadFilterSlots(liveRaw)
	if len(recSlots) == 0 || len(recSlots) != len(liveSlots) {
		return
	}
	var bindings []genericDynamicBinding
	for i := range liveSlots {
		if recSlots[i].key != liveSlots[i].key || recSlots[i].val == liveSlots[i].val {
			continue
		}
		if strings.HasPrefix(liveSlots[i].key, "tds_") && isTDSReadUUIDPair(dynamicval.KindNone, recSlots[i].val, liveSlots[i].val) {
			bindings = append(bindings, genericDynamicBinding{rec: recSlots[i].val, live: liveSlots[i].val})
		}
	}
	if len(bindings) == 0 {
		return
	}
	if echo, echoEp, scopeKey, hasScope := getGenericDynamicEcho(mockDb); echo != nil && hasScope {
		echo.recordBindings(echoEp, scopeKey, bindings)
	}
}

func outsideTDSUUIDSlotConflict(mockDb integrations.MockMemDb, cand *models.Mock, recVal, liveVal string, baseOpts dynamicval.Options) bool {
	if mockDb != nil && cand != nil && !integrations.IsOutsideEveryTestRecording(mockDb, cand) {
		return true
	}
	echo, echoEp, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	if echo != nil && hasScope {
		// Refuse only when the live UUID itself is already reverse-bound to a
		// different recorded UUID; a forward binding of recVal to an earlier
		// live cycle must not refuse a fresh unknown live UUID after an N+1
		// repeated write.
		liveLow := strings.ToLower(liveVal)
		if boundRec, ok := echo.lookupReverse(scopeKey, hasScope, liveVal); ok {
			return !strings.EqualFold(boundRec, recVal)
		}
		if liveLow != liveVal {
			if boundRec, ok := echo.lookupReverse(scopeKey, hasScope, liveLow); ok {
				return !strings.EqualFold(boundRec, recVal)
			}
		}
	}
	liveNeedles := buildTDSUUIDNeedles(liveVal, false)
	if liveNeedles == nil {
		return false
	}
	if baseOpts.IsKnownRecordedValue != nil {
		knownLive := false
		for _, ks := range liveNeedles.knownStrings {
			if baseOpts.IsKnownRecordedValue(ks) {
				knownLive = true
				break
			}
		}
		if knownLive {
			if cand == nil || echo == nil {
				return true
			}
			candSum := echo.getOrBuildTDSOwnSummary(scopeKey, hasScope, cand)
			if !tdsBytesContainUUID(candSum.reqRaw, liveNeedles) && !tdsBytesContainUUID(candSum.respRaw, liveNeedles) {
				return true
			}
		}
	}
	if cand != nil && tdsSetUUIDBelongsToOtherMock(mockDb, echo, echoEp, cand.Name, liveNeedles) {
		return true
	}
	return false
}

func outsideTDSInListEqualKeys(recRaw, liveRaw []byte) map[string]bool {
	if len(recRaw) < 8 || len(liveRaw) < 8 || recRaw[0] != liveRaw[0] {
		return nil
	}
	pktType, recPayload, okR := reassembleTDSPacket(recRaw)
	_, livePayload, okL := reassembleTDSPacket(liveRaw)
	if !okR || !okL {
		return nil
	}
	if pktType == 0x01 {
		rSQL, ok1 := decodeUTF16LEString(skipTDSAllHeaders(recPayload))
		lSQL, ok2 := decodeUTF16LEString(skipTDSAllHeaders(livePayload))
		if !ok1 || !ok2 {
			return nil
		}
		rToks, okT1 := tokenizeTDSSQL(rSQL)
		lToks, okT2 := tokenizeTDSSQL(lSQL)
		if !okT1 || !okT2 || len(rToks) != len(lToks) {
			return nil
		}
		litEq := collectTDSSQLInLiteralEqualIdxs(rToks, lToks)
		if len(litEq) == 0 {
			return nil
		}
		_, stmtCols := extractTDSSQLParamColumnMap(lToks)
		out := make(map[string]bool, len(litEq))
		pos := 0
		for i, tk := range lToks {
			if tk.kind == tdsSQLTokString || (tk.kind == tdsSQLTokWord && isPlainNumericWord(tk.text) && stmtCols[i] != "") {
				if litEq[i] {
					out["tds_sql#"+strconv.Itoa(pos)] = true
				}
				pos++
			}
		}
		return out
	}
	if pktType != 0x03 {
		return nil
	}
	recRPC, ok1 := parseTDSRPCRequest(recPayload)
	liveRPC, ok2 := parseTDSRPCRequest(livePayload)
	if !ok1 || !ok2 || recRPC.procID != liveRPC.procID || len(recRPC.params) != len(liveRPC.params) {
		return nil
	}
	stmtIdx, declIdx, boundStart := -1, -1, 0
	switch recRPC.procID {
	case 10:
		if len(recRPC.params) >= 1 {
			stmtIdx = 0
		}
		if len(recRPC.params) >= 2 {
			declIdx = 1
		}
		boundStart = 2
	case 11, 13:
		if len(recRPC.params) >= 2 {
			declIdx = 1
		}
		if len(recRPC.params) >= 3 {
			stmtIdx = 2
		}
		boundStart = 3
	default:
		return nil
	}
	if stmtIdx < 0 || stmtIdx >= len(liveRPC.params) || liveRPC.params[stmtIdx].isNull {
		return nil
	}
	stmtToks, okTok := tokenizeTDSSQL(liveRPC.params[stmtIdx].val)
	if !okTok {
		return nil
	}
	inGroups := extractTDSSQLInParamGroups(stmtToks)
	if len(inGroups) == 0 {
		return nil
	}
	var declNames []string
	if declIdx >= 0 && declIdx < len(liveRPC.params) && !liveRPC.params[declIdx].isNull {
		declNames = parseTDSParamDeclNames(liveRPC.params[declIdx].val)
	}
	eqIdxs := collectTDSRPCInUUIDEqualIdxs(recRPC, liveRPC, stmtIdx, declIdx, boundStart, declNames, inGroups)
	if len(eqIdxs) == 0 {
		return nil
	}
	out := make(map[string]bool, len(eqIdxs))
	for idx := range eqIdxs {
		out["tds_rpc#"+strconv.Itoa(idx)] = true
	}
	return out
}

// outsideRuleAViolatesReadFilterOnlyOneGuard checks read filter/parameter
// values by position after Guard (c) confirms the same statement/table/key:
// - If all differing places are app-made/dynamic per dynamicval
// (timestamps, epochs, UUIDs, NanoIDs, durations), allowed.
// - Otherwise, for every differing place i that dynamicval calls different:
// the live value must NOT be known from another recording
// (IsKnownRecordedValue), AND the pool must hold just ONE distinct
// recorded value at place i across recordings of this statement template.
func outsideRuleAViolatesReadFilterOnlyOneGuardWithMode(mockDb integrations.MockMemDb, cand *models.Mock, recRaw, liveRaw []byte, allCands []*models.Mock, poolCache **outsideRuleAPoolMetaCache, baseOpts dynamicval.Options, maskInlineNumbers bool) bool {
	if isGenericOutsideHandshakeOrLogin(liveRaw) {
		return false
	}
	if outsidePlainTextWeekdayReadMismatch(cand, recRaw, liveRaw, baseOpts) {
		return true
	}
	liveT, okL := extractOutsideTarget(liveRaw)
	if !okL {
		return false
	}
	recSlots := extractOutsideReadFilterSlots(recRaw)
	liveSlots := extractOutsideReadFilterSlots(liveRaw)
	if len(recSlots) != len(liveSlots) {
		return true
	}
	if len(recSlots) == 0 {
		return false
	}
	reqMasked := cand != nil && genericMockHasRequestMask(cand)
	var nc *util.NoiseChecker
	if reqMasked && len(cand.Noise) > 0 {
		if echoSt, _, _, _ := getGenericDynamicEcho(mockDb); echoSt != nil {
			nc = echoSt.getNoiseChecker(cand.Noise)
		} else {
			nc = util.NewNoiseChecker(cand.Noise)
		}
	}
	recCallDate, liveCallDate, hasCallDate := extractOutsideReadSlotCalendarDates(recSlots, liveSlots)
	var tdsInEqual map[string]bool
	tdsInChecked := false
	var diffIdxs []int
	hasDateDiff := false
	var appMade *genericShapeAppMadeInfo
	appMadeLoaded := false
	getAppMade := func() *genericShapeAppMadeInfo {
		if !appMadeLoaded {
			appMadeLoaded = true
			if ls, okL := ExtractGenericShapeBucketLive(nil, liveRaw, nil, genericLiveLoginHash(mockDb)); okL && ls.ShapeKey != "" {
				appMade = getOrBuildGenericShapeAppMadeInfo(mockDb, ls.ShapeKey, allCands, nil)
			}
		}
		return appMade
	}
	equalClear := 0
	maskedSlots := 0
	diffAppMade := 0
	for i := range liveSlots {
		if recSlots[i].key != liveSlots[i].key {
			return true
		}
		if recSlots[i].val == liveSlots[i].val {
			equalClear++
			if isTDSWeekdayFieldName(liveSlots[i].field) && (!baseOpts.Now.IsZero() || hasCallDate) {
				recAt := cand.Spec.ReqTimestampMock
				recFitted := (hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, recSlots[i].val, recCallDate, time.UTC)) ||
					(!recAt.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, recSlots[i].val, recAt, baseOpts.AppZone))
				liveFitted := (hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, liveSlots[i].val, liveCallDate, time.UTC)) ||
					(!baseOpts.Now.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, liveSlots[i].val, baseOpts.Now, baseOpts.AppZone))
				if recFitted && !liveFitted {
					return true
				}
			}
			continue
		}
		isJSONSlotPair := looksLikeJSONContainerStr(recSlots[i].val) && looksLikeJSONContainerStr(liveSlots[i].val)
		if isJSONSlotPair && nc != nil && (nc.IsNoisy(recSlots[i].val) || nc.IsNoisyWithin(recSlots[i].val)) {
			sdOpts := baseOpts
			if !cand.Spec.ReqTimestampMock.IsZero() {
				sdOpts.RecordedAt = cand.Spec.ReqTimestampMock
			}
			if jsonContainerOnlyClockMeasuredOrRequestIDOrNoisyDiff(recSlots[i].val, liveSlots[i].val, sdOpts, getAppMade(), nc) {
				maskedSlots++
				continue
			}
			return true
		}
		markedNoise := !isJSONSlotPair && nc != nil && (nc.IsNoisy(recSlots[i].val) || nc.IsNoisyWithin(recSlots[i].val))
		if markedNoise {
			maskedSlots++
			continue
		}
		isTDSSlot := strings.HasPrefix(liveSlots[i].key, "tds_")
		// Weekday slots on reads (named day_of_week/dow/weekday, or unnamed/
		// positional 1-digit weekday beside a calendar date PROVEN by the shape
		// at staging) must be checked BEFORE skipping non-TDS plain numbers.
		// A bare 1-digit value beside a date that is NOT proven as a weekday
		// is an ID: never match another ID's row outside app start.
		isNamedWeekday := isTDSWeekdayFieldName(liveSlots[i].field)
		isBareDigitBesideDate := !isNamedWeekday && hasCallDate &&
			isSingleDigitWeekdayVal(recSlots[i].val) && isSingleDigitWeekdayVal(liveSlots[i].val)
		isUnnamedWeekday := isBareDigitBesideDate &&
			isUnnamedOrPositionalGenericField(isTDSSlot, liveSlots[i].field) &&
			genericSlotProvenUnnamedWeekdayForRaw(mockDb, liveRaw, i, len(liveSlots), liveSlots[i].field, liveSlots[i].val, allCands)
		if isBareDigitBesideDate && !isUnnamedWeekday && !genericBeforeFirstTest(mockDb) {
			return true
		}
		isWeekdaySlot := isNamedWeekday || isUnnamedWeekday
		if isWeekdaySlot {
			recAt := cand.Spec.ReqTimestampMock
			nowAt := baseOpts.Now
			fits := false
			if hasCallDate && tdsWeekdayPairFitsDates(recSlots[i].val, recCallDate, liveSlots[i].val, liveCallDate, time.UTC) {
				fits = true
			} else if tdsWeekdayPairFitsDates(recSlots[i].val, recAt, liveSlots[i].val, nowAt, baseOpts.AppZone) {
				fits = true
			}
			if !fits {
				return true
			}
			for j := range liveSlots {
				if j != i && recSlots[j].val != liveSlots[j].val && (isTDSValueUUIDCandidate(liveSlots[j].val) || dynamicval.IsUUID(liveSlots[j].val)) {
					return true
				}
			}
			continue
		}
		// Skip unnamed pure numbers (e.g. epoch parameters, offsets) unless
		// bound to a short TDS column/slot (never 18-digit.NET ticks).
		// On a marked row, a mark frees ONLY its own field:
		// unmarked numbers must still be equal.
		if isPlainNumericWord(recSlots[i].val) && isPlainNumericWord(liveSlots[i].val) {
			if reqMasked {
				return true
			}
			isStructuredSlot := isTDSSlot || strings.HasPrefix(liveSlots[i].key, "json:") || strings.HasPrefix(liveSlots[i].key, "txtjson:")
			if !isStructuredSlot || (len(recSlots[i].val) >= 16 && len(liveSlots[i].val) >= 16) {
				continue
			}
		}
		v, k, _ := dynamicval.MatchFieldValueVerdict(liveSlots[i].field, recSlots[i].val, liveSlots[i].val, baseOpts)
		if am := getAppMade(); am.hasField(liveSlots[i].field) &&
			(baseOpts.IsKnownRecordedValue == nil || !baseOpts.IsKnownRecordedValue(liveSlots[i].val)) &&
			(v == dynamicval.VerdictAppMinted || isTDSReadUUIDPair(k, recSlots[i].val, liveSlots[i].val) ||
				(dynamicval.IsUUID(recSlots[i].val) && dynamicval.IsUUID(liveSlots[i].val))) {
			diffAppMade++
			continue
		}
		if isTDSSlot && isTDSReadUUIDPair(k, recSlots[i].val, liveSlots[i].val) {
			if !tdsInChecked {
				tdsInChecked = true
				tdsInEqual = outsideTDSInListEqualKeys(recRaw, liveRaw)
			}
			if tdsInEqual[liveSlots[i].key] {
				continue
			}
			if reqMasked {
				return true
			}
			if outsideTDSUUIDSlotConflict(mockDb, cand, recSlots[i].val, liveSlots[i].val, baseOpts) {
				return true
			}
			continue
		}
		// Any between-tests read whose changed value is judged AppMinted or
		// Unclear is answered where the released version answers it (one notice per shape),
		// regardless of date/time spelling; VerdictDifferent and short TDS
		// entity codes (unless SameClockDistance proves a moving calendar
		// period such as Q4 -> Q1) fall through to the base's single-recorded-
		// value and known-recorded-value checks below. On a marked row
		//, unmarked non-date fields (e.g. UUIDs) must still
		// be equal.
		if reqMasked && k != dynamicval.KindTimestamp {
			if looksLikeJSONContainerStr(recSlots[i].val) && looksLikeJSONContainerStr(liveSlots[i].val) {
				sdOpts := baseOpts
				if !cand.Spec.ReqTimestampMock.IsZero() {
					sdOpts.RecordedAt = cand.Spec.ReqTimestampMock
				}
				if jsonContainerOnlyClockMeasuredOrRequestIDDiff(recSlots[i].val, liveSlots[i].val, sdOpts, getAppMade()) {
					continue
				}
			}
			return true
		}
		shortEntityDiff := false
		if v == dynamicval.VerdictUnclear && isTDSSlot && isOutsideShortEntityID(recSlots[i].val) && isOutsideShortEntityID(liveSlots[i].val) {
			sdOpts := baseOpts
			sdOpts.FieldName = liveSlots[i].field
			if !cand.Spec.ReqTimestampMock.IsZero() {
				sdOpts.RecordedAt = cand.Spec.ReqTimestampMock
			}
			shortEntityDiff = !dynamicval.SameClockDistance(recSlots[i].val, liveSlots[i].val, sdOpts)
		}
		isJSONPair := looksLikeJSONContainerStr(recSlots[i].val) && looksLikeJSONContainerStr(liveSlots[i].val)
		if isJSONPair {
			sdOpts := baseOpts
			if !cand.Spec.ReqTimestampMock.IsZero() {
				sdOpts.RecordedAt = cand.Spec.ReqTimestampMock
			}
			if jsonContainerOnlyClockMeasuredOrRequestIDDiff(recSlots[i].val, liveSlots[i].val, sdOpts, getAppMade()) {
				continue
			}
		}
		jsonContainerDiff := isJSONPair &&
			jsonContainerListHasNonDateDiff(recSlots[i].val, liveSlots[i].val, baseOpts, getAppMade())
		if v != dynamicval.VerdictDifferent && !shortEntityDiff && !jsonContainerDiff {
			continue
		}
		if k == dynamicval.KindTimestamp {
			hasDateDiff = true
		}
		diffIdxs = append(diffIdxs, i)
	}
	if len(diffIdxs) == 0 {
		if diffAppMade > 0 && !getAppMade().allowsCandidate(diffAppMade, equalClear+maskedSlots) {
			return true
		}
		return false
	}
	// Never apply "only one value" to a per-test recording owned by a test
	// (e.g. a cold-cache per-test mock visible in a gap): only true outside-
	// every-test recordings follow the single-recorded-value rule.
	if mockDb != nil && cand != nil && !integrations.IsOutsideEveryTestRecording(mockDb, cand) {
		return true
	}
	// Never apply "only one value" when any differing live value is known from
	// another recording.
	if baseOpts.IsKnownRecordedValue != nil {
		for _, di := range diffIdxs {
			lv := liveSlots[di].val
			if lv != "" && baseOpts.IsKnownRecordedValue(lv) {
				return true
			}
		}
	}
	// At app start (before the first test), ordinary non-lock MS-TDS reads
	// whose never-recorded non-date key is not known from another recording
	// answer as the released version does even when two or more keys were recorded for the
	// same statement, provided no matching recording carries an error response.
	appStartOrdinaryTDSOK := false
	if genericBeforeFirstTest(mockDb) && !hasDateDiff && cand != nil && len(cand.Spec.GenericResponses) > 0 {
		allTDSSlots := true
		for _, di := range diffIdxs {
			if !strings.HasPrefix(liveSlots[di].key, "tds_") {
				allTDSSlots = false
				break
			}
		}
		if allTDSSlots {
			sqlHint := extractOutsideReadSQLTemplate(liveRaw)
			if !integrations.ClassifyLockShape(sqlHint, sqlHint) {
				if rb, okR := recordedPayloadsBytes(cand.Spec.GenericResponses, 64*1024); okR && len(rb) > 0 && !outsideResponseBytesLookLikeError(rb) && !isTDSErrorResponseBytes(rb) {
					appStartOrdinaryTDSOK = true
				}
			}
		}
	}
	// Check whether every differing slot is a plain numeric TDS counter (e.g.
	// BIGINT/INT counter in WHERE... AND cnt <> @p1). When multiple values
	// were recorded for such a counter, allow the read ONLY if every matching
	// pool recording returns one and the same non-error canonical answer; any
	// distinct answers (e.g. entity/customer ID lookups) stay refused.
	allPlainTDSNum := true
	for _, di := range diffIdxs {
		if !strings.HasPrefix(liveSlots[di].key, "tds_") ||
			!isPlainNumericWord(recSlots[di].val) ||
			!isPlainNumericWord(liveSlots[di].val) {
			allPlainTDSNum = false
			break
		}
	}
	sameAnswerOK := false
	var distinctResps map[[32]byte]struct{}
	if allPlainTDSNum && cand != nil && len(cand.Spec.GenericResponses) > 0 {
		if rb, okR := recordedPayloadsBytes(cand.Spec.GenericResponses, 64*1024); okR && len(rb) > 0 && !outsideResponseBytesLookLikeError(rb) && !isTDSErrorResponseBytes(rb) {
			canon := canonicalOutsideRuleARespBytes(cand, rb)
			distinctResps = map[[32]byte]struct{}{sha256.Sum256(canon): {}}
			sameAnswerOK = true
		}
	}
	// Check per-place distinct recorded values at each differing place di
	// across pre-parsed pool recordings for this statement/table/key template.
	liveKeyTmpl := extractOutsideReadSQLTemplate(liveRaw)
	if maskInlineNumbers {
		liveKeyTmpl = extractOutsideReadSQLTemplateMaskedComparedNumbers(liveRaw)
	}
	perPlace := make([]map[string]struct{}, len(diffIdxs))
	for k, di := range diffIdxs {
		perPlace[k] = map[string]struct{}{recSlots[di].val: {}}
	}
	meta := getOutsideRuleAPoolMetaForDB(mockDb, allCands, poolCache)
	checkEntry := func(entry *outsideRuleAPoolMetaEntry) bool {
		if !entry.hasTgt || entry.target.kind != liveT.kind || entry.target.verb != liveT.verb {
			return false
		}
		mOpts := baseOpts
		mOpts.RecordedAt = entry.recAt
		if !outsideTargetsMatch(entry.target.targets, liveT.targets, liveT.kind, mOpts) {
			return false
		}
		if liveKeyTmpl != "" {
			entryTmpl := entry.tmpl
			if maskInlineNumbers {
				entryTmpl = entry.tmplNumMasked
			}
			if entryTmpl != liveKeyTmpl {
				return false
			}
		}
		if len(entry.slots) != len(liveSlots) {
			return false
		}
		for i := range liveSlots {
			if entry.slots[i].key != liveSlots[i].key {
				return false
			}
		}
		if appStartOrdinaryTDSOK && (entry.isErrResp || entry.isTDSErrResp) {
			appStartOrdinaryTDSOK = false
		}
		if sameAnswerOK {
			if !entry.hasRespDigest || entry.isErrResp || entry.isTDSErrResp {
				sameAnswerOK = false
			} else {
				distinctResps[entry.respDigest] = struct{}{}
				if len(distinctResps) > 1 {
					sameAnswerOK = false
				}
			}
		}
		for k, di := range diffIdxs {
			perPlace[k][entry.slots[di].val] = struct{}{}
			if len(perPlace[k]) > 1 && !sameAnswerOK && !appStartOrdinaryTDSOK {
				return true
			}
		}
		return false
	}
	var bucketMap map[outsideRuleAPoolBucketKey][]int
	if !outsideRuleABypassFastPathForTest.Load() {
		if maskInlineNumbers {
			bucketMap = meta.byKeyNumMasked
		} else {
			bucketMap = meta.byKey
		}
	}
	if bucketMap != nil && liveKeyTmpl != "" {
		bKey := outsideRuleAPoolBucketKey{
			kind:      liveT.kind,
			verb:      liveT.verb,
			tmpl:      liveKeyTmpl,
			slotCount: len(liveSlots),
		}
		for _, idx := range bucketMap[bKey] {
			if checkEntry(&meta.entries[idx]) {
				return true
			}
		}
	} else {
		for idx := range meta.entries {
			if checkEntry(&meta.entries[idx]) {
				return true
			}
		}
	}
	for k := range diffIdxs {
		if len(perPlace[k]) > 1 {
			if (sameAnswerOK && len(distinctResps) == 1) || appStartOrdinaryTDSOK {
				return false
			}
			return true
		}
	}
	return false
}

var ruleAYearMonthRe = regexp.MustCompile(`(^|[^0-9])(?:19|20)\d{2}[-_/.]?(?:0[1-9]|1[0-2])($|[^0-9])`)

func extractOutsideReadSQLTemplate(raw []byte) string {
	var sql string
	if tds, ok := extractTDSOutsideReadMeta(raw); ok && tds.sql != "" {
		sql = tds.sql
	} else if q, ok := parseClickHouseNativeQuery(raw); ok {
		sql = q.sql
	} else if cql, ok := extractCQLQueryString(raw); ok {
		sql = cql
	} else if sf, ok := parseSTOMPSubscribeFrame(raw); ok {
		sel := ""
		for _, h := range sf.headers {
			if strings.EqualFold(h.name, "selector") {
				sel = h.val
				break
			}
		}
		sql = "stomp_sub:" + sf.destination + ":" + sel
	} else if utf8.Valid(raw) {
		s := strings.TrimSpace(string(raw))
		if len(s) > 0 && s[0] != '{' {
			if start, _, hasJSON := findGenericEmbeddedJSONSpan([]byte(s)); hasJSON {
				sql = strings.TrimSpace(s[:start])
			} else {
				sql = s
			}
		}
	}
	if sql == "" {
		return ""
	}
	cleaned := stripSQLCommentsPreserveQuotedIdents(sql, true)
	stripped := stripSQLTableQualifiersForTemplate(cleaned)
	return maskOutsideTargetName(stripped)
}

func stripSQLTableQualifiersForTemplate(sql string) string {
	toks := strings.Fields(sql)
	if len(toks) == 0 {
		return ""
	}
	expectTable := false
	for i, tok := range toks {
		upper := strings.ToUpper(strings.Trim(tok, "(),;"))
		if expectTable {
			expectTable = false
			if upper == "TABLE" {
				expectTable = true
				continue
			}
			if upper != "SELECT" && upper != "LATERAL" && upper != "VALUES" && upper != "SET" {
				if dot := strings.LastIndexByte(tok, '.'); dot >= 0 && dot+1 < len(tok) {
					lead := ""
					if len(tok) > 0 && tok[0] == '(' {
						lead = "("
					}
					toks[i] = lead + tok[dot+1:]
				}
			}
			continue
		}
		switch upper {
		case "FROM", "JOIN", "INTO", "UPDATE":
			expectTable = true
		}
	}
	return strings.Join(toks, " ")
}

type stompSubscribeFrame struct {
	destination string
	headers     []stompHeaderPair
}

func parseSTOMPSubscribeFrame(raw []byte) (stompSubscribeFrame, bool) {
	for len(raw) > 0 && (raw[0] == '\n' || raw[0] == '\r') {
		raw = raw[1:]
	}
	var rest []byte
	switch {
	case bytes.HasPrefix(raw, []byte("SUBSCRIBE\n")):
		rest = raw[10:]
	case bytes.HasPrefix(raw, []byte("SUBSCRIBE\r\n")):
		rest = raw[11:]
	default:
		return stompSubscribeFrame{}, false
	}
	hdrBytes, afterSep, sepOK := splitSTOMPHeaderBody(rest)
	if !sepOK {
		return stompSubscribeFrame{}, false
	}
	nul := bytes.IndexByte(afterSep, 0x00)
	if nul != 0 {
		return stompSubscribeFrame{}, false
	}
	for _, b := range afterSep[1:] {
		if b != '\n' && b != '\r' {
			return stompSubscribeFrame{}, false
		}
	}
	var hdrs []stompHeaderPair
	dest := ""
	for len(hdrBytes) > 0 {
		var line []byte
		if nl := bytes.IndexByte(hdrBytes, '\n'); nl >= 0 {
			line = hdrBytes[:nl]
			hdrBytes = hdrBytes[nl+1:]
		} else {
			line = hdrBytes
			hdrBytes = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			continue
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return stompSubscribeFrame{}, false
		}
		name := string(line[:colon])
		val := string(line[colon+1:])
		if strings.EqualFold(name, "destination") && dest == "" {
			dest = val
		}
		hdrs = append(hdrs, stompHeaderPair{name: name, val: val})
	}
	if dest == "" {
		return stompSubscribeFrame{}, false
	}
	return stompSubscribeFrame{destination: dest, headers: hdrs}, true
}

func normalizeOutsideWHOKey(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(lower, "x-") || strings.HasPrefix(lower, "x_") {
		lower = lower[2:]
	}
	var b strings.Builder
	b.Grow(len(lower))
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if c == '-' || c == '_' || c == '.' || c == ' ' {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isOutsideWHOKey(name string) bool {
	switch normalizeOutsideWHOKey(name) {
	case "tenant", "tenantid", "tenantname", "tenantslug", "tenantkey",
		"customer", "customerid", "customername", "customerslug",
		"user", "userid", "username", "useremail", "userslug",
		"account", "accountid", "accountname", "accountnumber",
		"org", "orgid", "orgname", "organization", "organizationid", "organizationname",
		"owner", "ownerid", "ownername",
		"workspace", "workspaceid", "workspacename",
		"company", "companyid", "companyname",
		"merchant", "merchantid", "merchantname",
		"subscriber", "subscriberid",
		"member", "memberid",
		"team", "teamid",
		"actor", "actorid",
		"principal", "principalid",
		"email", "emailaddress":
		return true
	}
	return false
}

type outsideWHOEntry struct {
	field string
	vals  []string
}

func isOutsideMaskedWHOVal(s string) bool {
	u := strings.ToUpper(strings.TrimSpace(s))
	if u == "" {
		return false
	}
	if strings.Contains(u, "REDACTED") || strings.Contains(u, "MASKED") || u == "***" || u == "****" {
		return true
	}
	if len(u) >= 3 && strings.Trim(u, "*") == "" {
		return true
	}
	return false
}

func addOutsideWHOVal(out map[string]*outsideWHOEntry, path, field, val string, count *int) bool {
	if *count >= 64 {
		return true
	}
	*count++
	e := out[path]
	if e == nil {
		e = &outsideWHOEntry{field: field}
		out[path] = e
	}
	e.vals = append(e.vals, val)
	return false
}

func isOutsideWHOChildKey(name string) bool {
	switch normalizeOutsideWHOKey(name) {
	case "id", "name", "slug", "key", "code", "email":
		return true
	}
	return false
}

func collectJSONWHOFields(v any, prefix string, parentIsWHO bool, depth int, out map[string]*outsideWHOEntry, count *int) bool {
	if depth > 6 || *count >= 64 {
		return true
	}
	switch container := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(container))
		for k := range container {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if *count >= 64 {
				return true
			}
			val := container[k]
			exactK := strings.ToLower(strings.TrimSpace(k))
			path := exactK
			if prefix != "" {
				path = prefix + "." + exactK
			}
			keyIsWHO := isOutsideWHOKey(k)
			effWHO := keyIsWHO || (parentIsWHO && isOutsideWHOChildKey(k))
			fieldName := k
			if !keyIsWHO && parentIsWHO {
				fieldName = path
			}
			switch tv := val.(type) {
			case map[string]any, []any:
				if collectJSONWHOFields(tv, path, keyIsWHO, depth+1, out, count) {
					return true
				}
			case string:
				if effWHO {
					if addOutsideWHOVal(out, "json:"+path, fieldName, strings.TrimSpace(tv), count) {
						return true
					}
				}
			case json.Number:
				if effWHO {
					if addOutsideWHOVal(out, "json:"+path, fieldName, strings.TrimSpace(tv.String()), count) {
						return true
					}
				}
			case bool:
				if effWHO {
					if addOutsideWHOVal(out, "json:"+path, fieldName, strconv.FormatBool(tv), count) {
						return true
					}
				}
			}
		}
	case []any:
		if len(container) > 16 {
			return true
		}
		arrPath := prefix + "[]"
		for i := 0; i < len(container); i++ {
			if collectJSONWHOFields(container[i], arrPath, parentIsWHO, depth+1, out, count) {
				return true
			}
		}
	}
	return false
}

var stompSelectorEQRe = regexp.MustCompile(`(?i)\b([a-z_][a-z0-9_.-]*)\s*=\s*'([^']*)'`)

func collectSTOMPSelectorWHO(sel string, out map[string]*outsideWHOEntry, count *int) bool {
	for _, m := range stompSelectorEQRe.FindAllStringSubmatch(sel, -1) {
		k, v := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
		if isOutsideWHOKey(k) {
			if addOutsideWHOVal(out, "sel:"+strings.ToLower(k), k, v, count) {
				return true
			}
		}
	}
	return false
}

func extractOutsideWHOFields(raw []byte) (map[string]*outsideWHOEntry, bool) {
	out := map[string]*outsideWHOEntry{}
	count := 0
	truncated := false
	addJSON := func(body []byte) {
		if !utf8.Valid(body) {
			return
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
			return
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		var parsed any
		if dec.Decode(&parsed) == nil {
			if collectJSONWHOFields(parsed, "", false, 0, out, &count) {
				truncated = true
			}
		}
	}
	if sf, ok := parseSTOMPSendFrame(raw); ok {
		for _, h := range sf.headers {
			if strings.EqualFold(h.name, "receipt") || strings.EqualFold(h.name, "content-type") ||
				strings.EqualFold(h.name, "content-length") || strings.EqualFold(h.name, "destination") {
				continue
			}
			if isOutsideWHOKey(h.name) {
				if addOutsideWHOVal(out, "hdr:"+strings.ToLower(strings.TrimSpace(h.name)), h.name, strings.TrimSpace(h.val), &count) {
					truncated = true
					break
				}
			}
		}
		if !truncated {
			addJSON(sf.body)
		}
		return out, truncated
	}
	if sf, ok := parseSTOMPSubscribeFrame(raw); ok {
		for _, h := range sf.headers {
			if strings.EqualFold(h.name, "receipt") || strings.EqualFold(h.name, "id") ||
				strings.EqualFold(h.name, "ack") || strings.EqualFold(h.name, "destination") {
				continue
			}
			if strings.EqualFold(h.name, "selector") {
				if collectSTOMPSelectorWHO(h.val, out, &count) {
					truncated = true
					break
				}
				continue
			}
			if isOutsideWHOKey(h.name) {
				if addOutsideWHOVal(out, "hdr:"+strings.ToLower(strings.TrimSpace(h.name)), h.name, strings.TrimSpace(h.val), &count) {
					truncated = true
					break
				}
			}
		}
		return out, truncated
	}
	if pkt, ok := parseMQTTPublishPacket(stripTrailingMQTTPingReq(raw)); ok {
		addJSON(pkt.payload)
		return out, truncated
	}
	if len(raw) >= 8 && raw[0] == 0x03 {
		if _, payload, ok := reassembleTDSPacket(raw); ok {
			if rpc, okR := parseTDSRPCRequest(payload); okR {
				for _, p := range rpc.params {
					if truncated {
						break
					}
					if !p.isNull && len(p.val) >= 2 {
						addJSON([]byte(p.val))
					}
				}
				return out, truncated
			}
		}
	}
	addJSON(raw)
	if len(out) == 0 && !truncated {
		if idx := bytes.IndexByte(raw, '{'); idx > 0 && idx < len(raw) {
			addJSON(raw[idx:])
		}
	}
	return out, truncated
}

func outsideWHOValuesDiffer(field string, recVals, liveVals []string, baseOpts dynamicval.Options) bool {
	// Filter empty values and drop exact matches as multisets so reordered
	// arrays (e.g. [{"user_id":1},{"user_id":2}] vs [{"user_id":2},{"user_id":1}])
	// compare equal without false refusal.
	recCounts := make(map[string]int, len(recVals))
	recNonEmpty := 0
	for _, rv := range recVals {
		if rv == "" {
			continue
		}
		recCounts[rv]++
		recNonEmpty++
	}
	var remLive []string
	liveNonEmpty := 0
	for _, lv := range liveVals {
		if lv == "" {
			continue
		}
		liveNonEmpty++
		if recCounts[lv] > 0 {
			recCounts[lv]--
		} else {
			remLive = append(remLive, lv)
		}
	}
	var remRec []string
	for _, rv := range recVals {
		if rv == "" {
			continue
		}
		if recCounts[rv] > 0 {
			recCounts[rv]--
			remRec = append(remRec, rv)
		}
	}
	if len(remLive) == 0 && len(remRec) == 0 {
		return false
	}
	// Missing or added WHO key on one side.
	if recNonEmpty == 0 || liveNonEmpty == 0 || len(remLive) != len(remRec) {
		return true
	}
	// Pair remaining unequal values; refuse ONLY when dynamicval judges a pair
	// VerdictDifferent (never refusing app-made UUIDs/pods, masked values, or
	// UNCLEAR values).
	used := make([]bool, len(remRec))
	for _, lv := range remLive {
		if isOutsideMaskedWHOVal(lv) {
			continue
		}
		matchedNonDiff := false
		for j, rv := range remRec {
			if used[j] {
				continue
			}
			if isOutsideMaskedWHOVal(rv) {
				used[j] = true
				matchedNonDiff = true
				break
			}
			v, _, _ := dynamicval.MatchFieldValueVerdict(field, rv, lv, baseOpts)
			if v != dynamicval.VerdictDifferent {
				used[j] = true
				matchedNonDiff = true
				break
			}
		}
		if !matchedNonDiff {
			return true
		}
	}
	return false
}

// outsideRuleAViolatesChangedWHOGuard refuses outside-every-test calls when
// a WHO identity field (tenant, customer, user, account, org, etc.) in a
// structured payload or STOMP header is added/dropped or judged VerdictDifferent
// by dynamicval, even when the live value does not appear in another recording.
// App-made/UNCLEAR values (UUIDs, pod names), masked values, reordered arrays,
// and truncated scans (>64 WHO fields or >16 array elements) are never refused.
func outsideRuleAViolatesChangedWHOGuard(recRaw, liveRaw []byte, baseOpts dynamicval.Options) bool {
	if isGenericOutsideHandshakeOrLogin(liveRaw) || isGenericOutsideHandshakeOrLogin(recRaw) {
		return false
	}
	recWHO, recTrunc := extractOutsideWHOFields(recRaw)
	liveWHO, liveTrunc := extractOutsideWHOFields(liveRaw)
	if recTrunc || liveTrunc {
		return false
	}
	if len(recWHO) == 0 && len(liveWHO) == 0 {
		return false
	}
	for k, le := range liveWHO {
		re := recWHO[k]
		var recVals []string
		if re != nil {
			recVals = re.vals
		}
		if outsideWHOValuesDiffer(le.field, recVals, le.vals, baseOpts) {
			return true
		}
	}
	for k, re := range recWHO {
		if _, ok := liveWHO[k]; ok {
			continue
		}
		if outsideWHOValuesDiffer(re.field, re.vals, nil, baseOpts) {
			return true
		}
	}
	return false
}

func isTDSWeekdayFieldName(field string) bool {
	// a weekday inside a JSON list (e.g. "hours[0].weekday" or
	// "weekdays[0]") is an ordinary plain value, never derived from a date
	// outside the list element.
	if strings.Contains(field, "[") {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(field))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	switch low {
	case "day_of_week", "dayofweek", "weekday", "dow", "isodow", "wday", "day_name", "dayname":
		return true
	}
	return false
}

func tdsWeekdayInZone(t time.Time, zone *time.Location) time.Weekday {
	if zone != nil {
		return t.In(zone).Weekday()
	}
	return t.UTC().Weekday()
}

func tdsWeekdayNameMatches(val string, wd time.Weekday) bool {
	low := strings.ToLower(strings.TrimSpace(val))
	full := strings.ToLower(wd.String())
	return low == full || (len(full) >= 3 && low == full[:3])
}

func tdsWeekdayISO(wd time.Weekday) int {
	if wd == time.Sunday {
		return 7
	}
	return int(wd)
}

// tdsWeekdayPairFitsDates reports whether (recVal, liveVal) both fit (recAt,
// nowAt) in zone under one consistent weekday numbering or naming convention:
// - Go/JS 0-indexed (Sunday=0..Saturday=6)
// - ISO 1-indexed (Monday=1..Sunday=7)
// - SQL Server default DATEFIRST 7 / MySQL DAYOFWEEK (Sunday=1..Saturday=7)
// - English full or 3-letter weekday names.
func tdsWeekdayPairFitsDates(recVal string, recAt time.Time, liveVal string, nowAt time.Time, zone *time.Location) bool {
	if nowAt.IsZero() {
		return false
	}
	nwd := tdsWeekdayInZone(nowAt, zone)
	if recAt.IsZero() {
		if ln, err := strconv.Atoi(strings.TrimSpace(liveVal)); err == nil {
			return ln == int(nwd) || ln == tdsWeekdayISO(nwd) || ln == int(nwd)+1
		}
		return tdsWeekdayNameMatches(liveVal, nwd)
	}
	rwd := tdsWeekdayInZone(recAt, zone)
	rn, rErr := strconv.Atoi(strings.TrimSpace(recVal))
	ln, lErr := strconv.Atoi(strings.TrimSpace(liveVal))
	if rErr == nil && lErr == nil {
		// Consistent convention across recorded and live values:
		// 0-indexed Sun=0..6, ISO Mon=1..7, or SQL Server DATEFIRST 7 Sun=1..7.
		if rn == int(rwd) && ln == int(nwd) {
			return true
		}
		if rn == tdsWeekdayISO(rwd) && ln == tdsWeekdayISO(nwd) {
			return true
		}
		if rn == int(rwd)+1 && ln == int(nwd)+1 {
			return true
		}
		return false
	}
	return tdsWeekdayNameMatches(recVal, rwd) && tdsWeekdayNameMatches(liveVal, nwd)
}

// outsidePlainTextWeekdayReadMismatch checks key=val weekday tokens (e.g.
// day_of_week=5 -> day_of_week=6) on plain-text Generic reads so mismatched
// weekdays are refused identically to MS-TDS reads.
func outsidePlainTextWeekdayReadMismatch(cand *models.Mock, recRaw, liveRaw []byte, baseOpts dynamicval.Options) bool {
	if len(recRaw) == 0 || len(liveRaw) == 0 || !utf8.Valid(recRaw) || !utf8.Valid(liveRaw) {
		return false
	}
	if baseOpts.Now.IsZero() {
		return false
	}
	rFields := strings.Fields(string(recRaw))
	lFields := strings.Fields(string(liveRaw))
	if len(rFields) != len(lFields) {
		return false
	}
	var recAt time.Time
	if cand != nil {
		recAt = cand.Spec.ReqTimestampMock
	}
	recCallDate, liveCallDate, hasCallDate := extractPlainTextCalendarDates(rFields, lFields)
	for i := range lFields {
		rk, rv, okR := strings.Cut(rFields[i], "=")
		lk, lv, okL := strings.Cut(lFields[i], "=")
		if !okR || !okL || rk != lk || !isTDSWeekdayFieldName(lk) {
			continue
		}
		rv = strings.Trim(rv, `"'.,;`)
		lv = strings.Trim(lv, `"'.,;`)
		if rv == lv {
			recFitted := (hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, rv, recCallDate, time.UTC)) ||
				(!recAt.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, rv, recAt, baseOpts.AppZone))
			liveFitted := (hasCallDate && tdsWeekdayPairFitsDates("", time.Time{}, lv, liveCallDate, time.UTC)) ||
				tdsWeekdayPairFitsDates("", time.Time{}, lv, baseOpts.Now, baseOpts.AppZone)
			if recFitted && !liveFitted {
				return true
			}
			continue
		}
		fits := (hasCallDate && tdsWeekdayPairFitsDates(rv, recCallDate, lv, liveCallDate, time.UTC)) ||
			tdsWeekdayPairFitsDates(rv, recAt, lv, baseOpts.Now, baseOpts.AppZone)
		if !fits {
			return true
		}
	}
	return false
}

func isSingleDigitWeekdayVal(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) == 1 && s[0] >= '0' && s[0] <= '7'
}

func isTDSUnnamedOrPositionalField(field string) bool {
	f := strings.ToLower(strings.TrimSpace(field))
	if f == "" {
		return true
	}
	f = strings.TrimPrefix(f, "@")
	if len(f) >= 2 && f[0] == 'p' {
		for i := 1; i < len(f); i++ {
			if f[i] < '0' || f[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func parsePlainISOCalendarDate(s string) (time.Time, bool) {
	s = strings.Trim(strings.TrimSpace(s), `"'.,;`)
	if len(s) < 10 {
		return time.Time{}, false
	}
	if s[4] != '-' || s[7] != '-' {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s[:10])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func extractOutsideReadSlotCalendarDates(recSlots, liveSlots []outsideReadFilterSlot) (time.Time, time.Time, bool) {
	for i := range liveSlots {
		if i >= len(recSlots) {
			break
		}
		if rt, okR := parsePlainISOCalendarDate(recSlots[i].val); okR {
			if lt, okL := parsePlainISOCalendarDate(liveSlots[i].val); okL {
				return rt, lt, true
			}
		}
	}
	return time.Time{}, time.Time{}, false
}

func extractPlainTextCalendarDates(rFields, lFields []string) (time.Time, time.Time, bool) {
	for i := range lFields {
		if i >= len(rFields) {
			break
		}
		rv := rFields[i]
		lv := lFields[i]
		if _, after, ok := strings.Cut(rv, "="); ok {
			rv = after
		}
		if _, after, ok := strings.Cut(lv, "="); ok {
			lv = after
		}
		if rt, okR := parsePlainISOCalendarDate(rv); okR {
			if lt, okL := parsePlainISOCalendarDate(lv); okL {
				return rt, lt, true
			}
		}
	}
	return time.Time{}, time.Time{}, false
}
