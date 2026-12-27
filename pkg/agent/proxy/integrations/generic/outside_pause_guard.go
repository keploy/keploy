package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"sort"
	"strings"
	"unicode"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// tdsSQLTextHasDMLWrite reports whether text contains a real SQL DML/DDL write
// verb (INSERT/UPDATE/DELETE/MERGE/DROP/ALTER/CREATE/TRUNCATE), excluding
// locking reads such as SELECT ... WITH (UPDLOCK, READPAST).
func tdsSQLTextHasDMLWrite(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripTDSSQLQuotedIdents(stripSQLCommentsPreserveQuotedIdents(text, true))
	upper := strings.ToUpper(cleaned)
	for _, tok := range strings.FieldsFunc(upper, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		switch tok {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "DROP", "ALTER", "CREATE", "TRUNCATE":
			return true
		}
	}
	return false
}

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
			return tdsSQLTextHasDMLWrite(innerSQL)
		}
		return tdsSQLTextHasDMLWrite(lSQL)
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
		if tdsSQLTextHasDMLWrite(s) {
			return true
		}
	}
	return false
}

// genericCanonicalAnswerBytesForPause extracts recorded GenericResponses bytes
// and zeroes transport/protocol server-generated receipt bytes that change per
// connection or write without carrying application data:
//   - SQL Server TDS 0x04 tabular result packets: header bytes 4..7 (SPID,
//     PacketID, Window) on every packet in the stream.
//   - MQTT 4-byte publish acks (PUBACK 0x40, PUBREC 0x50, PUBREL 0x62,
//     PUBCOMP 0x70): bytes 2..3 (Packet Identifier).
//   - AMQP 0-9-1 frames (ending with 0xCE): bytes 1..2 (channel) and, on
//     Basic.Ack (class 60, method 80), bytes 11..18 (delivery-tag).
func genericCanonicalAnswerBytesForPause(m *models.Mock) []byte {
	if m == nil || len(m.Spec.GenericResponses) == 0 {
		return nil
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
	b := raw.Bytes()
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)

	// 1. SQL Server TDS 0x04 tabular result stream: zero SPID (bytes 4..5),
	// PacketID (byte 6), and Window (byte 7) on each valid packet header.
	if len(out) >= 8 && out[0] == 0x04 {
		validTDS := true
		off := 0
		for off < len(out) {
			if off+8 > len(out) || out[off] != 0x04 {
				validTDS = false
				break
			}
			pktLen := int(binary.BigEndian.Uint16(out[off+2 : off+4]))
			if pktLen < 8 || off+pktLen > len(out) {
				validTDS = false
				break
			}
			off += pktLen
		}
		if validTDS && off == len(out) {
			for pos := 0; pos < len(out); {
				pktLen := int(binary.BigEndian.Uint16(out[pos+2 : pos+4]))
				out[pos+4] = 0
				out[pos+5] = 0
				out[pos+6] = 0
				out[pos+7] = 0
				pos += pktLen
			}
			return out
		}
	}

	// 2. MQTT publish acks (PUBACK/PUBREC/PUBREL/PUBCOMP): zero Packet ID
	// (bytes 2..3) for both MQTT 3.1.1 (4 bytes) and MQTT 5.0 (reason/props).
	if len(out) >= 4 && int(out[1]) == len(out)-2 && out[1] >= 2 {
		switch out[0] {
		case 0x40, 0x50, 0x62, 0x70:
			out[2] = 0
			out[3] = 0
			return out
		}
	}

	// 3. AMQP 0-9-1 frame stream: zero channel (bytes 1..2) and Basic.Ack
	// delivery-tag (bytes 11..18).
	if len(out) >= 8 && (out[0] == 1 || out[0] == 2 || out[0] == 3 || out[0] == 8) {
		validAMQP := true
		off := 0
		for off < len(out) {
			if off+8 > len(out) {
				validAMQP = false
				break
			}
			ft := out[off]
			if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
				validAMQP = false
				break
			}
			sz := int(binary.BigEndian.Uint32(out[off+3 : off+7]))
			if sz < 0 || off+7+sz+1 > len(out) || out[off+7+sz] != 0xce {
				validAMQP = false
				break
			}
			off += 7 + sz + 1
		}
		if validAMQP && off == len(out) {
			for pos := 0; pos < len(out); {
				ft := out[pos]
				sz := int(binary.BigEndian.Uint32(out[pos+3 : pos+7]))
				out[pos+1] = 0
				out[pos+2] = 0
				if ft == 1 && sz >= 13 {
					classID := binary.BigEndian.Uint16(out[pos+7 : pos+9])
					methodID := binary.BigEndian.Uint16(out[pos+9 : pos+11])
					if classID == 60 && methodID == 80 { // Basic.Ack
						for k := 11; k < 19; k++ {
							out[pos+k] = 0
						}
					}
				}
				pos += 7 + sz + 1
			}
			return out
		}
	}

	return out
}

func appendGenericOutsideWriteDiffs(dst []integrations.OutsideWriteDiff, res dynamicMatchResult, matchedViaNoise bool) []integrations.OutsideWriteDiff {
	hasDiff := func(target integrations.OutsideWriteDiff) bool {
		for _, d := range dst {
			if d == target {
				return true
			}
		}
		return false
	}
	add := func(d integrations.OutsideWriteDiff) {
		if !hasDiff(d) {
			dst = append(dst, d)
		}
	}
	if matchedViaNoise || res.maskedInlineCount > 0 {
		add(integrations.OutsideWriteDiff{MarkedOrMasked: true})
	}
	if res.usedArrayReorder || res.usedUnorderedList {
		add(integrations.OutsideWriteDiff{ListOrderOnly: true})
	}
	if res.dynCount > 0 {
		hasNonDate := res.nonDateAppMadeInt || res.nonTimestampAppMadeInt ||
			len(res.nonDateAppMadeStrHashes) > 0 || res.nonDateAppMadeOverflow
		hasDate := res.sameTemplateDiffDateCount > 0 || res.sameDistDateCount > 0 || res.diffBareDateCount > 0
		if hasNonDate {
			add(integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindUUID,
			})
		}
		if hasDate || !hasNonDate {
			add(integrations.OutsideWriteDiff{
				Verdict: dynamicval.VerdictAppMinted,
				Kind:    dynamicval.KindTimestamp,
			})
		}
	}
	if res.unclearCount > 0 {
		add(integrations.OutsideWriteDiff{Verdict: dynamicval.VerdictUnclear})
	}
	return dst
}

func classifyGenericOutsideWriteDiffs(res dynamicMatchResult, matchedViaNoise bool) []integrations.OutsideWriteDiff {
	return appendGenericOutsideWriteDiffs(nil, res, matchedViaNoise)
}

func genericJSONShapeSuffix(obj map[string]any) string {
	if len(obj) == 0 {
		return ""
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var disc string
	for _, dk := range []string{"op", "action", "type", "kind", "cmd", "event", "method"} {
		if rawV, ok := obj[dk]; ok {
			if sv, okS := rawV.(string); okS && len(sv) > 0 && len(sv) <= 32 {
				disc = dk + "=" + sv + ":"
				break
			}
		}
	}
	return disc + strings.Join(keys, ",")
}

func genericOutsidePauseShapeKey(reqBuff [][]byte, livePrep *preparedGenericPayload) string {
	base := genericOutsideWriteShape(reqBuff)
	if base == "" {
		return ""
	}
	const maxInspect = 1024
	var buf []byte
	for _, ch := range reqBuff {
		if len(buf) >= maxInspect {
			break
		}
		rem := maxInspect - len(buf)
		if len(ch) > rem {
			buf = append(buf, ch[:rem]...)
			break
		}
		buf = append(buf, ch...)
	}
	if _, target, ok := extractStrictWriteTarget(buf); ok && target != "" {
		return "generic:" + base + ":" + target
	}
	if isTDSOutsideWritePacket(buf) {
		if pktType, payload, ok := reassembleTDSPacket(buf); ok {
			var sqlText string
			if pktType == 0x01 {
				if lSQL, okSQL := decodeUTF16LEString(skipTDSAllHeaders(payload)); okSQL && isPlausibleTDSSQLText(lSQL) {
					if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(lSQL); okInner {
						sqlText = innerSQL
					} else {
						sqlText = lSQL
					}
				}
			} else if rpc, okR := parseTDSRPCRequest(payload); okR {
				for i := 0; i < len(rpc.params) && i < 3; i++ {
					if s := strings.TrimSpace(rpc.params[i].val); s != "" && isPlausibleTDSSQLText(s) {
						sqlText = s
						break
					}
				}
			}
			if sqlText != "" {
				cleaned := stripTDSSQLQuotedIdents(stripSQLCommentsPreserveQuotedIdents(sqlText, true))
				toks := strings.FieldsFunc(strings.ToLower(cleaned), func(r rune) bool {
					return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
				})
				if len(toks) >= 3 && (toks[0] == "insert" || toks[0] == "delete") && (toks[1] == "into" || toks[1] == "from") {
					return "generic:tds:" + toks[0] + ":" + toks[2]
				}
				if len(toks) >= 2 {
					return "generic:tds:" + toks[0] + ":" + toks[1]
				}
			}
		}
		return "generic:tds"
	}
	if livePrep != nil && livePrep.isJSON {
		if cv, ok := livePrep.jsonVal.(*compiledJSONObj); ok && cv != nil {
			if suffix := genericJSONShapeSuffix(cv.byKey); suffix != "" {
				return "generic:" + base + ":" + suffix
			}
		}
	}
	if idx := bytes.IndexByte(buf, '{'); idx >= 0 && idx < len(buf) {
		if decoded, ok := decodeJSONUseNumber(bytes.TrimSpace(buf[idx:])); ok {
			if obj, okObj := decoded.(map[string]any); okObj {
				if suffix := genericJSONShapeSuffix(obj); suffix != "" {
					return "generic:" + base + ":" + suffix
				}
			}
		}
	}
	return "generic:" + base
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
			return nil, false, false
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

	// Aggregate diff classes across all fitting shape candidates so mixed
	// diffs (e.g. timestamp + UUID) and candidate-specific diffs are never
	// collapsed or silently dropped.
	var diffs []integrations.OutsideWriteDiff
	for _, f := range shapeFits {
		diffs = appendGenericOutsideWriteDiffs(diffs, f.res, f.byNoise)
	}
	shapeKey := genericOutsidePauseShapeKey(reqBuff, livePrep)

	req := integrations.OutsideChangedCallRequest[*models.Mock]{
		ShapeKey:    shapeKey,
		Diffs:       diffs,
		MockOf:      func(m *models.Mock) *models.Mock { return m },
		IsUsed:      isUsed,
		AnswerBytes: genericCanonicalAnswerBytesForPause,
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
		// Single recorded answer for this shape: follow v3.13.23 behavior
		// (serve unused regardless of pause; repeat when released similarity
		// matches; otherwise let the second look decide).
		m := shapeCands[0]
		if !isUsed(m) {
			return m, false, false
		}
		if genericReleasedWouldAnswer(m, reqBuff) {
			return m, true, false
		}
		return nil, false, false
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
