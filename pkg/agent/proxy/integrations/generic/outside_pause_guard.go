package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

func isTDSOutsideWritePacket(buf []byte) bool {
	if len(buf) < 8 || (buf[0] != 0x01 && buf[0] != 0x03) {
		return false
	}
	pktType, payload, ok := reassembleTDSPacket(buf)
	if !ok {
		return false
	}
	if pktType == 0x01 {
		lSQL, okL := decodeUTF16LEString(skipTDSAllHeaders(payload))
		if !okL || !isPlausibleTDSSQLText(lSQL) {
			return false
		}
		if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(lSQL); okInner {
			_, hasWrite := tdsSQLTextHasSelectAndNoWrites(innerSQL)
			return hasWrite
		}
		_, hasWrite := tdsSQLTextHasSelectAndNoWrites(lSQL)
		return hasWrite
	}
	rpc, okR := parseTDSRPCRequest(payload)
	if !okR || len(rpc.params) == 0 {
		return false
	}
	for i := 0; i < len(rpc.params) && i < 3; i++ {
		s := strings.TrimSpace(rpc.params[i].val)
		if s == "" || !isPlausibleTDSSQLText(s) {
			continue
		}
		_, hasWrite := tdsSQLTextHasSelectAndNoWrites(s)
		if hasWrite {
			return true
		}
	}
	return false
}

func genericOutsideWriteAnswerCarriesData(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	var raw bytes.Buffer
	for _, p := range m.Spec.GenericResponses {
		for _, msg := range p.Message {
			if msg.Data == "" {
				continue
			}
			if strings.EqualFold(string(msg.Type), "base64") || strings.EqualFold(string(msg.Type), "binary") {
				if dec, err := base64.StdEncoding.DecodeString(msg.Data); err == nil {
					raw.Write(dec)
					continue
				}
			}
			raw.WriteString(msg.Data)
		}
	}
	b := bytes.TrimSpace(raw.Bytes())
	if len(b) == 0 {
		return false
	}
	// Tiny binary protocol acks (e.g. MQTT PUBACK/PINGRESP 2-4 bytes) carry no data.
	if len(b) <= 4 && !bytes.HasPrefix(b, []byte("{")) && !bytes.HasPrefix(b, []byte("[")) {
		s := strings.ToLower(string(b))
		switch s {
		case "ok", "ack", "1", "true", "done", "+ok":
			return false
		}
		allASCIIAlnum := true
		for _, c := range b {
			isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
			if !isAlphaNum {
				allASCIIAlnum = false
				break
			}
		}
		if !allASCIIAlnum {
			return false
		}
	}
	s := strings.ToLower(strings.TrimSpace(string(b)))
	switch s {
	case "ok", "+ok", "ack", "accepted", "success", "true", "done", "healthy", "queued",
		`{"ok":true}`, `{"status":"ok"}`, `{"accepted":true}`, `{"success":true}`:
		return false
	}
	return true
}

func classifyGenericOutsideWriteDiffs(res dynamicMatchResult, matchedViaNoise bool) []integrations.OutsideWriteDiff {
	if matchedViaNoise || (res.maskedInlineCount > 0 && res.dynCount == 0 && res.unclearCount == 0) {
		return []integrations.OutsideWriteDiff{{MarkedOrMasked: true}}
	}
	if res.dynCount == 0 && res.unclearCount == 0 {
		if res.usedArrayReorder || res.usedUnorderedList {
			return []integrations.OutsideWriteDiff{{ListOrderOnly: true}}
		}
		return []integrations.OutsideWriteDiff{{ListOrderOnly: true}}
	}
	if res.unclearCount == 0 && res.dynCount > 0 {
		if !res.nonDateAppMadeInt && !res.nonTimestampAppMadeInt &&
			len(res.nonDateAppMadeStrHashes) == 0 && !res.nonDateAppMadeOverflow {
			return []integrations.OutsideWriteDiff{{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindTimestamp,
			}}
		}
		return []integrations.OutsideWriteDiff{{
			Verdict: dynamicval.VerdictAppMinted,
			Kind:    dynamicval.KindUUID,
		}}
	}
	return []integrations.OutsideWriteDiff{{Verdict: dynamicval.VerdictUnclear}}
}

// matchOutsideChangedWrite routes non-exact outside-of-test Generic and SQL
// Server writes through integrations.DecideOutsideChangedCall so every path
// obeys the single shared present-pause and no-reuse rule.
//
// Return values:
//   - matched: chosen recording (nil if refused or no shape candidate fit)
//   - exhausted: true when serving a no-data/heartbeat repeat after all
//     recordings were used (caller must serve without deleting/consuming)
//   - refusePause: true when the shared pause guard explicitly refused the
//     call (caller MUST refuse immediately without falling through to Rule A)
func matchOutsideChangedWrite(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	candidates []*models.Mock,
	refused map[any]struct{},
	cache *genericOutsideCache,
	baseOpts dynamicval.Options,
) (matched *models.Mock, exhausted bool, refusePause bool) {
	if len(candidates) == 0 || (ctx != nil && ctx.Err() != nil) {
		return nil, false, false
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > maxGenericDynamicValBytes {
		return nil, false, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	livePrep := getOrPrepareLivePayload(ctx, liveRaw)
	if livePrep == nil {
		return nil, false, false
	}
	sentReq := newSentRequest(reqBuff)
	echo, echoEpoch, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	root := unwrapGenericRootDB(mockDb)
	if root == nil {
		root = mockDb
	}

	isUsed := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		key := genericRefusedKey(m)
		if _, skip := refused[key]; skip {
			return true
		}
		if echo != nil && echo.isOutsideWriteClaimed(echoEpoch, key) {
			return true
		}
		if cache != nil && (cache.isDeleted(m.Name) || cache.isUsed(m.Name)) {
			return true
		}
		return integrations.IsOutsidePoolUsed(mockDb, m.Name) || isOutsideServedOnDB(mockDb, m) || wasBgMockServed(mockDb, m)
	}

	type scoredCand struct {
		m       *models.Mock
		res     dynamicMatchResult
		byNoise bool
	}
	var fits []scoredCand
	work := 0
	for i, m := range candidates {
		if i&63 == 0 && ctx != nil && ctx.Err() != nil {
			return nil, false, false
		}
		if work >= genericDynamicTotalNodesLimit {
			break
		}
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		if !genericOutsideMockBelongsToNoTest(mockDb, m) {
			continue
		}
		var candNoise *util.NoiseChecker
		if len(m.Noise) > 0 {
			candNoise = util.NewNoiseChecker(m.Noise)
			if sentReq.isRecorded(m.Spec.GenericRequests, candNoise, false) {
				fits = append(fits, scoredCand{m: m, byNoise: true})
				continue
			}
		}
		recPrep := echo.getOrPrepareCandidate(m, echoEpoch)
		if recPrep == nil {
			continue
		}
		opts := baseOpts
		opts.RecordedAt = m.Spec.ReqTimestampMock
		res := matchGenericDynamicPreparedWithWriteLookup(ctx, recPrep, livePrep, opts, echo, scopeKey, hasScope, true, candNoise, nil, &work)
		if res.aborted {
			return nil, false, false
		}
		if !res.matched || res.opaqueBinaryDiff || res.unclearReason == "binary_frame_diff" {
			continue
		}
		fits = append(fits, scoredCand{m: m, res: res})
	}
	if len(fits) == 0 {
		return nil, false, false
	}

	// Keep candidates matching the best structural shape (no echo conflict if
	// any clean fit exists, and minimum differing-slot count so a more-specific
	// 1-diff recording beats a looser 2-diff recording while equal-shape
	// recordings stay together in recorded order).
	hasNoConflict := false
	for _, f := range fits {
		if !f.res.echoConflict {
			hasNoConflict = true
			break
		}
	}
	shapeFits := make([]scoredCand, 0, len(fits))
	for _, f := range fits {
		if hasNoConflict && f.res.echoConflict {
			continue
		}
		shapeFits = append(shapeFits, f)
	}
	if len(shapeFits) == 0 {
		shapeFits = fits
	}
	// Prefer same-clock-distance matches over wrong-distance literal matches
	// (matching matchGenericDynamicVal), then narrow to minimum differing-slot
	// count so a more-specific 1-diff recording beats a looser 2-diff recording
	// while equal-shape recordings stay together in recorded order.
	maxSameDist := 0
	for _, f := range shapeFits {
		if f.res.sameDistDateCount > maxSameDist {
			maxSameDist = f.res.sameDistDateCount
		}
	}
	if maxSameDist > 0 && len(shapeFits) > 1 {
		narrowed := make([]scoredCand, 0, len(shapeFits))
		for _, f := range shapeFits {
			if f.res.sameDistDateCount == maxSameDist {
				narrowed = append(narrowed, f)
			}
		}
		if len(narrowed) > 0 {
			shapeFits = narrowed
		}
	}
	minDiffs := -1
	for _, f := range shapeFits {
		d := 0
		if !f.byNoise {
			d = f.res.dynCount + f.res.unclearCount
		}
		if minDiffs < 0 || d < minDiffs {
			minDiffs = d
		}
	}
	if minDiffs >= 0 && len(shapeFits) > 1 {
		narrowed := make([]scoredCand, 0, len(shapeFits))
		for _, f := range shapeFits {
			d := 0
			if !f.byNoise {
				d = f.res.dynCount + f.res.unclearCount
			}
			if d == minDiffs {
				narrowed = append(narrowed, f)
			}
		}
		if len(narrowed) > 0 {
			shapeFits = narrowed
		}
	}

	sort.SliceStable(shapeFits, func(i, j int) bool {
		return earlierRecordedGeneric(shapeFits[i].m, shapeFits[j].m)
	})
	shapeCands := make([]*models.Mock, len(shapeFits))
	for i, f := range shapeFits {
		shapeCands[i] = f.m
	}

	// Classify diffs against the earliest unused candidate (or earliest
	// candidate when all are used).
	sample := shapeFits[0]
	for _, f := range shapeFits {
		if !isUsed(f.m) {
			sample = f
			break
		}
	}
	diffs := classifyGenericOutsideWriteDiffs(sample.res, sample.byNoise)
	shapeKey := ""
	if sk := genericOutsideWriteShape(reqBuff); sk != "" && len(shapeFits) == len(candidates) {
		shapeKey = "generic:" + sk
	}

	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey: shapeKey,
		Diffs:    diffs,
		MockOf:   func(m *models.Mock) *models.Mock { return m },
		IsUsed:   isUsed,
	}
	dec := integrations.DecideOutsideChangedCall(root, req, shapeCands)
	switch dec.Action {
	case integrations.OutsidePauseServe:
		return dec.Mock, false, false
	case integrations.OutsidePauseRefuse:
		return nil, false, true
	case integrations.OutsidePauseAsToday:
		for _, m := range shapeCands {
			if !isUsed(m) {
				return m, false, false
			}
		}
		last := shapeCands[len(shapeCands)-1]
		if genericReleasedWouldAnswer(last, reqBuff) {
			return last, true, false
		}
		return nil, false, true
	case integrations.OutsidePauseFallbackReleased:
		m := shapeCands[0]
		curPause, sched, hasSched := integrations.CurrentPauseIndex(root)
		if hasSched {
			if rp, ok := integrations.RecordingPauseIndex(sched, m); ok && rp != curPause && genericOutsideWriteAnswerCarriesData(m) {
				return nil, false, true
			}
		}
		if !isUsed(m) {
			return m, false, false
		}
		if !genericOutsideWriteAnswerCarriesData(m) {
			if genericReleasedWouldAnswer(m, reqBuff) {
				return m, true, false
			}
			return nil, false, true
		}
		if !hasSched {
			return nil, false, false
		}
		return nil, false, true
	default:
		return nil, false, false
	}
}

// genericReleasedWouldAnswer reports whether released v3.13.23 similarity
// selection (Guard 0: 0.9 filtered / 0.4 unfiltered) would answer reqBuff
// with m, ensuring exhausted heartbeat/as-today repeats never answer a call
// that v3.13.23 itself refuses.
func genericReleasedWouldAnswer(m *models.Mock, reqBuff [][]byte) bool {
	if m == nil {
		return false
	}
	single := []*models.Mock{m}
	if idx, _ := findExactMatchOutcome(single, reqBuff, false); idx != -1 {
		return true
	}
	threshold := 0.4
	if m.TestModeInfo.IsFiltered {
		threshold = 0.9
	}
	if findBinaryMatch(single, reqBuff, threshold) != -1 {
		return true
	}
	// Hand-authored string-typed generic mocks (Type == models.String) carry
	// raw UTF-8 text rather than base64; compare them with the same Jaccard
	// threshold so v3.13.23 similarity semantics hold for both encodings.
	if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 &&
		m.Spec.GenericRequests[0].Message[0].Type == models.String {
		var recBytes []byte
		for _, p := range m.Spec.GenericRequests {
			for _, msg := range p.Message {
				recBytes = append(recBytes, msg.Data...)
			}
		}
		if len(recBytes) > 0 {
			req := newSentRequest(reqBuff)
			sim := exactJaccardStreams(len(recBytes), func(emit func([]byte) bool) { emit(recBytes) }, req.total, chunksByteStream(req.pieces), threshold)
			return sim > threshold
		}
	}
	return false
}
