package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	genericSecretMemoMaxRPM          = 4096
	genericSecretMemoMaxNoiseChecker = 1024
)

// isTDSHandshakeRaw reports whether raw starts with a valid MS-TDS non-query
// protocol framing packet (Login7 0x10, SSPI 0x11, PreLogin 0x12, Attention
// 0x06, TransactionManager 0x0E, or BulkLoad 0x07). The packet-type byte
// raw[0] is wire framing and is never masked, so this check applies to both
// plain and request-masked recordings (preventing masked Login7 mocks from
// polluting ShapeBucketIndex as Undecided or mp.unparsed).
func isTDSHandshakeRaw(raw []byte) bool {
	if len(raw) < 8 {
		return false
	}
	pktType := raw[0]
	switch pktType {
	case 0x10, 0x11, 0x12, 0x06, 0x0e, 0x07:
	default:
		return false
	}
	pktLen := int(raw[2])<<8 | int(raw[3])
	return pktLen >= 8 && pktLen <= len(raw)
}

// isTDSHandshakeRawStrict applies tighter MS-TDS header invariants suitable
// for protocol-agnostic callers (such as buildSharedMarkedReadPool) where non-
// TDS binary protocols may share the pool.
func isTDSHandshakeRawStrict(raw []byte) bool {
	if len(raw) < 8 {
		return false
	}
	pktType := raw[0]
	status := raw[1]
	pktLen := int(raw[2])<<8 | int(raw[3])
	if pktLen < 8 || pktLen != len(raw) {
		return false
	}
	switch pktType {
	case 0x10: // Login7: fixed header >= 36 bytes, little-endian Length == pktLen-8.
		if status != 0x01 || len(raw) < 8+36 {
			return false
		}
		l7Len := binary.LittleEndian.Uint32(raw[8:12])
		return int(l7Len) == pktLen-8
	case 0x12: // PreLogin: EOM, spid==0, first option token VERSION (0x00).
		return status == 0x01 && len(raw) >= 14 && raw[4] == 0 && raw[5] == 0 && raw[8] == 0x00
	case 0x06: // Attention: exact 8-byte EOM control packet.
		return status == 0x01 && pktLen == 8
	default:
		return false
	}
}

// isTDSHandshakeMock reports whether m is a single-frame MS-TDS non-query
// control/handshake mock (plain or request-masked). Safe to call when the
// live request is known to be a TDS query (0x01 SQLBatch or 0x03 RPC).
func isTDSHandshakeMock(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) == 0 {
		return false
	}
	raw, ok := mockRecordedRawBounded(m)
	return ok && isTDSHandshakeRaw(raw)
}

// isTDSHandshakeMockStrict reports whether m is provably a MS-TDS handshake
// (Login7 / PreLogin / Attention) even in protocol-agnostic caches such as
// buildSharedMarkedReadPool.
func isTDSHandshakeMockStrict(m *models.Mock) bool {
	if m == nil || len(m.Spec.GenericRequests) != 1 {
		return false
	}
	raw, ok := mockRecordedRawBounded(m)
	return ok && isTDSHandshakeRawStrict(raw)
}

type genericStrictPIICacheEntry struct {
	mask genericStrictPIIKindMask
	ok   bool
}

// genericShapeSecretMemo is a single-goroutine build-pass memo (modeled on
// PostgreSQL's PGShapeSecretMemo) used during ONE GetOrBuildShapeBucketIndex
// pass so repeated keployPIIFields parses, identical RequestPlaceMatchers
// (e.g. 4,996 repeated poll recordings or shared secret patterns), and
// NoiseCheckers are compiled once per build pass instead of once per mock.
// It is discarded when the build finishes (zero persistent memory overhead).
type genericShapeSecretMemo struct {
	rpmByKey            map[string]*mocknoise.RequestPlaceMatcher
	piiStrictByFields   map[string]genericStrictPIICacheEntry
	piiAllNamedByFields map[string]bool
	noiseCheckerByKey   map[string]*util.NoiseChecker

	piiFieldsParses int
	rpmCacheHits    int
	rpmCacheMisses  int
}

func newGenericShapeSecretMemo() *genericShapeSecretMemo {
	return &genericShapeSecretMemo{
		rpmByKey:            make(map[string]*mocknoise.RequestPlaceMatcher, 64),
		piiStrictByFields:   make(map[string]genericStrictPIICacheEntry, 8),
		piiAllNamedByFields: make(map[string]bool, 8),
		noiseCheckerByKey:   make(map[string]*util.NoiseChecker, 16),
	}
}

// genericSecretMemoRPMKey builds a canonical cache key for
// mocknoise.NewRequestPlaceMatcher(m) that intentionally EXCLUDES the unique
// per-mock keployPII hash ("v1:<hex>"), capturing only whether keployPII is
// absent, "blanked", or present so recordings sharing the same Noise and
// metadata shape reuse a single compiled RequestPlaceMatcher.
func genericSecretMemoRPMKey(m *models.Mock) string {
	var b strings.Builder
	md := m.Spec.Metadata
	if len(md) > 0 {
		pii := strings.TrimSpace(md[mocknoise.PIIMetadataKey])
		switch {
		case pii == "":
			b.WriteByte('0')
		case strings.EqualFold(pii, mocknoise.PIIBlankedStamp):
			b.WriteByte('B')
		default:
			b.WriteByte('1')
		}
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(md["keployPIIUnmasked"]))
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(md[mocknoise.PIIFieldsMetadataKey]))
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(md[mocknoise.PIINoiseMetadataKey]))
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(md[mocknoise.RedactionMetadataKey]))
		b.WriteByte('|')
		b.WriteString(strings.TrimSpace(md["keployRedacted"]))
	}
	if len(m.Spec.ReqBodyNoise) > 0 {
		b.WriteString("|RBN")
	}
	for _, pat := range m.Noise {
		if strings.TrimSpace(pat) != "" {
			b.WriteByte('\x00')
			b.WriteString(pat)
		}
	}
	return b.String()
}

func (memo *genericShapeSecretMemo) requestPlaceMatcher(m *models.Mock) *mocknoise.RequestPlaceMatcher {
	if m == nil {
		return nil
	}
	if memo == nil {
		return mocknoise.NewRequestPlaceMatcher(m)
	}
	key := genericSecretMemoRPMKey(m)
	if rpm, ok := memo.rpmByKey[key]; ok {
		memo.rpmCacheHits++
		return rpm
	}
	memo.rpmCacheMisses++
	rpm := mocknoise.NewRequestPlaceMatcher(m)
	if len(memo.rpmByKey) < genericSecretMemoMaxRPM {
		memo.rpmByKey[key] = rpm
	}
	return rpm
}

func (memo *genericShapeSecretMemo) strictValueKinds(piiFields string) (genericStrictPIIKindMask, bool) {
	if memo == nil {
		return genericPIIFieldsStrictValueKinds(piiFields)
	}
	if entry, ok := memo.piiStrictByFields[piiFields]; ok {
		return entry.mask, entry.ok
	}
	memo.piiFieldsParses++
	mask, ok := genericPIIFieldsStrictValueKinds(piiFields)
	memo.piiStrictByFields[piiFields] = genericStrictPIICacheEntry{mask: mask, ok: ok}
	return mask, ok
}

func (memo *genericShapeSecretMemo) allNamed(piiFields string) bool {
	if memo == nil {
		return genericPIIFieldsAllNamed(piiFields)
	}
	if ok, seen := memo.piiAllNamedByFields[piiFields]; seen {
		return ok
	}
	ok := genericPIIFieldsAllNamed(piiFields)
	memo.piiAllNamedByFields[piiFields] = ok
	return ok
}

func (memo *genericShapeSecretMemo) noiseChecker(noise []string) *util.NoiseChecker {
	if len(noise) == 0 {
		return nil
	}
	if memo == nil {
		return util.NewNoiseChecker(noise)
	}
	var b strings.Builder
	for i, pat := range noise {
		if i > 0 {
			b.WriteByte('\x00')
		}
		b.WriteString(pat)
	}
	key := b.String()
	if nc, ok := memo.noiseCheckerByKey[key]; ok {
		return nc
	}
	nc := util.NewNoiseChecker(noise)
	if len(memo.noiseCheckerByKey) < genericSecretMemoMaxNoiseChecker {
		memo.noiseCheckerByKey[key] = nc
	}
	return nc
}

// allowsPerPlaceIndexing mirrors genericAllowsPerPlaceIndexing while keeping
// the strict-PII-kind check ahead of genericPIIFieldsAllNamed (so real
// recordings with "email: generic.p1.email" allow per-place indexing of clear
// sibling IDs) and memoizing keployPIIFields parsing across the build pass.
func (memo *genericShapeSecretMemo) allowsPerPlaceIndexing(m *models.Mock, rpm *mocknoise.RequestPlaceMatcher) (allowed bool, namedOnly bool) {
	if m == nil || rpm == nil || rpm.IsWholeRequestUnclear() {
		return false, false
	}
	if rpm.AllowsPerPlaceIndexing() {
		return true, false
	}
	md := m.Spec.Metadata
	hasNoise := genericHasNonEmptyNoise(m.Noise)
	if len(md) > 0 {
		if strings.TrimSpace(md["keployReqBodyNoise"]) != "" {
			return false, false
		}
		hasRed := strings.TrimSpace(md[mocknoise.RedactionMetadataKey]) != "" ||
			strings.EqualFold(strings.TrimSpace(md["keployRedacted"]), "true")
		piiFields := strings.TrimSpace(md[models.PIIFieldsMetadataKey])
		hasPII := strings.TrimSpace(md[mocknoise.PIIMetadataKey]) != "" || piiFields != ""
		if hasRed {
			if hasPII {
				return false, false
			}
			return hasNoise, false
		}
		if piiFields == "" {
			if hasPII {
				return false, false
			}
			return hasNoise, false
		}
		if _, strictOK := memo.strictValueKinds(piiFields); strictOK {
			return true, false
		}
		if memo.allNamed(piiFields) {
			return true, true
		}
		return false, false
	}
	return hasNoise, false
}

func (memo *genericShapeSecretMemo) rawNoiseHitsOutsideSlots(m *models.Mock, raw []byte) bool {
	if m == nil || len(raw) == 0 {
		return false
	}
	if md := m.Spec.Metadata; len(md) > 0 {
		if f := strings.ToLower(strings.TrimSpace(md[models.PIIFieldsMetadataKey])); strings.Contains(f, "request.") {
			return true
		}
	}
	if len(m.Noise) == 0 {
		return false
	}
	nc := memo.noiseChecker(m.Noise)
	if nc == nil {
		return false
	}
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		if info := buildPreparedTDSInfo(raw); info != nil && info.ok {
			if info.batchSQL != "" && nc.IsNoisyWithin(info.batchSQL) {
				return true
			}
			if info.rpcOK {
				if info.rpc.procName != "" && nc.IsNoisyWithin(info.rpc.procName) {
					return true
				}
				for _, p := range info.rpc.params {
					if p.val != "" && (nc.IsNoisy(p.val) || nc.IsNoisyWithin(p.val)) {
						return true
					}
				}
			}
		}
		return false
	}
	return nc.IsNoisyWithin(string(raw))
}

// genericSecretMemoAnchoredLiteral extracts the unescaped exact literal from a
// QuoteMeta-anchored pattern like `^foo\.bar@shop-mail\.com$`. Returns false
// for any pattern containing non-literal regex metacharacters.
func genericSecretMemoAnchoredLiteral(pat string) (string, bool) {
	if len(pat) < 2 || pat[0] != '^' || pat[len(pat)-1] != '$' {
		return "", false
	}
	inner := pat[1 : len(pat)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\\' {
			if i+1 >= len(inner) {
				return "", false
			}
			i++
			next := inner[i]
			switch next {
			case 'd', 'D', 'w', 'W', 's', 'S', 'b', 'B', 'A', 'z', 'Z', 'p', 'P', 'x', 'Q', 'E':
				return "", false
			}
			b.WriteByte(next)
			continue
		}
		switch c {
		case '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
			return "", false
		}
		b.WriteByte(c)
	}
	return b.String(), b.Len() > 0
}

// genericSecretMemoAnchoredFastCheck returns (isMasked, decided) for slots on
// mocks whose Noise entries are all anchored literals without ReqBodyNoise or
// redaction place rules. Unlike a pure tv==lit check, a non-match is ONLY
// treated as decided when tv does not contain any noise literal as a substring
// (preserving compound-value masking) AND either keployPIINoise proof is
// present or strictMask covers all declared PII kinds without matching tv.
func (memo *genericShapeSecretMemo) anchoredFastCheck(
	m *models.Mock,
	strictMask genericStrictPIIKindMask,
	hasPIINoiseProof bool,
	val string,
) (isMasked bool, decided bool) {
	if m == nil || len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) == 0 {
		return false, false
	}
	if md := m.Spec.Metadata; len(md) > 0 {
		if strings.TrimSpace(md["keployReqBodyNoise"]) != "" ||
			strings.TrimSpace(md[mocknoise.RedactionMetadataKey]) != "" ||
			strings.EqualFold(strings.TrimSpace(md["keployRedacted"]), "true") ||
			strings.EqualFold(strings.TrimSpace(md[mocknoise.PIIMetadataKey]), mocknoise.PIIBlankedStamp) {
			return false, false
		}
	}
	tv := strings.TrimSpace(val)
	if tv == "" {
		return false, true
	}
	sawAnyLit := false
	for _, pat := range m.Noise {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		lit, ok := genericSecretMemoAnchoredLiteral(p)
		if !ok {
			return false, false
		}
		sawAnyLit = true
		if tv == lit {
			return true, true
		}
		// Compound value containing the masked literal (e.g. "contact: fake@shop-mail.com")
		// MUST fall through to rpm.IsPlaceMasked for boundary-aware span matching.
		if strings.Contains(tv, lit) {
			return false, false
		}
	}
	if !sawAnyLit {
		return false, false
	}
	if hasPIINoiseProof {
		return false, true
	}
	if strictMask != 0 && !genericValueMayMatchStrictPIIKind(tv, strictMask) {
		return false, true
	}
	return false, false
}

func (memo *genericShapeSecretMemo) markMaskedShapeSlots(
	m *models.Mock,
	rpm *mocknoise.RequestPlaceMatcher,
	raw []byte,
	slots []integrations.ShapeBucketSlot,
) (int, bool) {
	var strictMask genericStrictPIIKindMask
	hasPIINoiseProof := false
	if m != nil && len(m.Spec.Metadata) > 0 {
		hasPIINoiseProof = strings.TrimSpace(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey]) != ""
		if !rpm.AllowsPerPlaceIndexing() {
			strictMask, _ = memo.strictValueKinds(m.Spec.Metadata[models.PIIFieldsMetadataKey])
		}
	}
	maskedCount := 0
	for i := range slots {
		if slots[i].IsNullOrAbsent {
			continue
		}
		rv := strings.TrimSpace(slots[i].Value)
		if rv == "" {
			continue
		}
		isMasked, fastDecided := memo.anchoredFastCheck(m, strictMask, hasPIINoiseProof, rv)
		if !fastDecided {
			isMasked = rpm.IsPlaceMasked(slots[i].FieldName, rv)
		}
		if !isMasked && strictMask != 0 && genericValueMayMatchStrictPIIKind(rv, strictMask) {
			isMasked = true
		}
		if !isMasked && len(rv) >= 2 && (rv[0] == '{' || rv[0] == '[') {
			isMasked = genericJSONContainerHasMaskedLeaf(rpm, slots[i].FieldName, rv)
		}
		if isMasked {
			slots[i].Class = integrations.ShapeBucketSlotUnsafe
			slots[i].Value = ""
			maskedCount++
		}
	}
	if maskedCount == 0 && memo.rawNoiseHitsOutsideSlots(m, raw) {
		return 0, false
	}
	return maskedCount, true
}

// extractGenericShapeBucketMockWithShapeAndMemo is the build-pass-memoized
// counterpart of extractGenericShapeBucketMockWithShape. Pass a non-nil memo
// created once per GetOrBuildShapeBucketIndex build pass to avoid recompiling
// noise/PII matchers across 30k+ recordings.
func extractGenericShapeBucketMockWithShapeAndMemo(
	m *models.Mock,
	memo *genericShapeSecretMemo,
) (string, integrations.ShapeBucketExtracted, bool) {
	return extractGenericShapeBucketMockWithShapeOptsAndMemo(m, false, memo)
}

func extractGenericShapeBucketMockWithShapeOptsAndMemo(
	m *models.Mock,
	keepMaskedTDSValues bool,
	memo *genericShapeSecretMemo,
) (string, integrations.ShapeBucketExtracted, bool) {
	if m == nil {
		return "", integrations.ShapeBucketExtracted{Undecided: true}, false
	}
	flags := genericShapeBucketBaseFlags(m)
	loginHash := GenericShapeBucketLoginHash(m.Spec.Metadata)
	canonResp := genericCanonicalAnswerBytesForPause(m)
	answerHasData := len(canonResp) > 0 && !integrations.IsSingleAnswerBytesReceiptOnly(integrations.OutsideAnswerKindGeneric, canonResp)
	answerHash := genericShapeBucketAnswerHash(canonResp)

	if len(m.Spec.GenericRequests) != 1 {
		if answerHasData && genericMarkedMockEchoesID(m, canonResp) {
			flags |= integrations.ShapeBucketRecEchoesID
		}
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			AnswerHash:    answerHash,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}
	raw, okRaw := mockRecordedRawBounded(m)
	if !okRaw || len(raw) == 0 || len(raw) > maxGenericDynamicValBytes {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			AnswerHash:    answerHash,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}
	if isGenericOutsideHandshakeOrLogin(raw) || isTDSHandshakeRawStrict(raw) {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			AnswerHash:    answerHash,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}

	hasReqMask := genericMockHasRequestMask(m) && !keepMaskedTDSValues
	var (
		rpm       *mocknoise.RequestPlaceMatcher
		namedOnly bool
	)
	if hasReqMask {
		rpm = memo.requestPlaceMatcher(m)
		var allowed bool
		allowed, namedOnly = memo.allowsPerPlaceIndexing(m, rpm)
		if !allowed {
			if answerHasData && genericMarkedMockEchoesID(m, canonResp) {
				flags |= integrations.ShapeBucketRecEchoesID
			}
			return "", integrations.ShapeBucketExtracted{
				AnswerHasData: answerHasData,
				AnswerHash:    answerHash,
				LoginHash:     loginHash,
				Flags:         flags,
				Undecided:     true,
			}, false
		}
	}

	var (
		shape string
		slots []integrations.ShapeBucketSlot
		ok    bool
	)
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		shape, _, slots, ok = extractTDSShapeBucket(raw, nil, true, answerHasData)
	} else {
		reqBuff := [][]byte{raw}
		shape, _, slots, ok = extractGenericJSONShapeBucket(reqBuff, raw)
		if !ok {
			shape, _, slots, ok = extractGenericTextShapeBucket(reqBuff, raw)
		}
	}
	if !ok {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			AnswerHash:    answerHash,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
	}
	if hasReqMask && rpm != nil {
		recEchoesID := answerHasData && genericAnswerEchoesRequestID(canonResp, slots)
		if namedOnly && genericSlotsHavePositionalUnnamed(slots) {
			if recEchoesID {
				flags |= integrations.ShapeBucketRecEchoesID
			}
			return "", integrations.ShapeBucketExtracted{
				AnswerHasData: answerHasData,
				AnswerHash:    answerHash,
				LoginHash:     loginHash,
				Flags:         flags,
				Undecided:     true,
			}, false
		}
		maskedCount, okMasked := memo.markMaskedShapeSlots(m, rpm, raw, slots)
		if !okMasked {
			if recEchoesID {
				flags |= integrations.ShapeBucketRecEchoesID
			}
			return "", integrations.ShapeBucketExtracted{
				AnswerHasData: answerHasData,
				AnswerHash:    answerHash,
				LoginHash:     loginHash,
				Flags:         flags,
				Undecided:     true,
			}, false
		}
		if maskedCount > 0 && recEchoesID {
			flags |= integrations.ShapeBucketRecEchoesID
		}
	}

	if answerHasData && genericAnswerEchoesRequestID(canonResp, slots) {
		flags |= integrations.ShapeBucketRecEchoesID
	}

	return shape, integrations.ShapeBucketExtracted{
		Slots:         slots,
		AnswerHasData: answerHasData,
		AnswerHash:    answerHash,
		LoginHash:     loginHash,
		Flags:         flags,
	}, true
}

// genericShapeAppMadeAcc accumulates per-shape app-made correlation-ID
// statistics in ONE streaming pass (suitable for folding directly into
// GetOrBuildShapeBucketIndex without a second RangeAllRecordedSet scan).
// Byte-identical recorded requests are deduplicated once by 16-byte SHA-256
// prefix of their raw request bytes so thousands of identical poll recordings
// never disqualify a per-call request_id.
type genericShapeAppMadeAcc struct {
	memo        *genericShapeSecretMemo
	stats       map[string]*genericAppMadeSlotStat
	seenReqHash map[[16]byte]struct{}
	allSame     bool
	firstAns    []byte
	haveAns     bool
	seenRecs    int
}

func newGenericShapeAppMadeAcc(memo *genericShapeSecretMemo) *genericShapeAppMadeAcc {
	return &genericShapeAppMadeAcc{
		memo:        memo,
		stats:       make(map[string]*genericAppMadeSlotStat, 8),
		seenReqHash: make(map[[16]byte]struct{}, 128),
		allSame:     true,
	}
}

// Observe folds one same-shape recording into the accumulator. When raw is
// empty, Observe lazily fetches mockRecordedRawBounded(m).
func (a *genericShapeAppMadeAcc) Observe(m *models.Mock, raw []byte, slots []integrations.ShapeBucketSlot) {
	if a == nil || m == nil || len(slots) == 0 {
		return
	}
	if len(raw) == 0 {
		if r, okR := mockRecordedRawBounded(m); okR && len(r) > 0 {
			raw = r
		}
	}
	if len(raw) > 0 {
		full := sha256.Sum256(raw)
		var rh [16]byte
		copy(rh[:], full[:16])
		if _, dupReq := a.seenReqHash[rh]; dupReq {
			return
		}
		a.seenReqHash[rh] = struct{}{}
	}
	a.seenRecs++
	if a.allSame {
		ans := genericCanonicalAnswerBytesForPause(m)
		if len(ans) == 0 {
			a.allSame = false
		} else if !a.haveAns {
			a.firstAns = ans
			a.haveAns = true
		} else if !bytes.Equal(a.firstAns, ans) {
			a.allSame = false
		}
	}
	var (
		hasMask          = genericMockHasRequestMask(m)
		strictMask       genericStrictPIIKindMask
		hasPIINoiseProof bool
		rpm              *mocknoise.RequestPlaceMatcher
		rpmLoaded        bool
	)
	if hasMask && len(m.Spec.Metadata) > 0 {
		hasPIINoiseProof = strings.TrimSpace(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey]) != ""
		strictMask, _ = a.memo.strictValueKinds(m.Spec.Metadata[models.PIIFieldsMetadataKey])
	}
	perRecSeen := make(map[string]int, len(slots))
	for _, sl := range slots {
		if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotUnsafe {
			continue
		}
		fn := normGenericAppMadeFieldName(sl.FieldName)
		if fn == "" {
			continue
		}
		if sl.Class == integrations.ShapeBucketSlotDate {
			perRecSeen[fn]++
			if st := a.stats[fn]; st != nil {
				st.disqual = true
				st.seen = nil
			}
			continue
		}
		v := strings.TrimSpace(sl.Value)
		if hasMask {
			isMasked, fastDecided := a.memo.anchoredFastCheck(m, strictMask, hasPIINoiseProof, v)
			if !fastDecided {
				if !rpmLoaded {
					rpmLoaded = true
					rpm = a.memo.requestPlaceMatcher(m)
				}
				isMasked = rpm != nil && rpm.IsPlaceMasked(sl.FieldName, v)
			}
			if isMasked {
				// Masked slots cannot act as an independent clear discriminator
				// beside a clear entity ID.
				continue
			}
		}
		st := a.stats[fn]
		if st == nil {
			st = &genericAppMadeSlotStat{}
			a.stats[fn] = st
		}
		if v != "" {
			if st.anySeen == nil {
				st.anySeen = make(map[string]struct{}, 4)
			}
			if len(st.anySeen) < 2 {
				st.anySeen[strings.ToLower(v)] = struct{}{}
			}
		}
		perRecSeen[fn]++
		if perRecSeen[fn] > 1 || strings.Contains(sl.FieldName, "].") {
			st.disqual = true
			st.seen = nil
		}
		if st.disqual {
			continue
		}
		if !isTDSValueUUIDCandidate(v) && !dynamicval.IsUUID(v) && !dynamicval.IsUUIDNoDash(v) {
			st.disqual = true
			st.seen = nil
			continue
		}
		lv := strings.ToLower(v)
		if st.seen == nil {
			st.seen = make(map[string]struct{}, 64)
		}
		if _, dup := st.seen[lv]; dup {
			st.disqual = true
			st.seen = nil
			continue
		}
		st.seen[lv] = struct{}{}
		if genericRespContainsToken(m, lv) {
			st.disqual = true
			st.seen = nil
			continue
		}
		st.count++
	}
}

// Finalize computes the immutable genericShapeAppMadeInfo summary and drops
// transient per-value hash sets.
func (a *genericShapeAppMadeAcc) Finalize() *genericShapeAppMadeInfo {
	if a == nil || a.seenRecs < 2 {
		return nil
	}
	varyingCount := 0
	for _, st := range a.stats {
		if len(st.anySeen) >= 2 {
			varyingCount++
		}
	}
	if !a.allSame && varyingCount < 2 {
		return &genericShapeAppMadeInfo{allSameAnswer: false}
	}
	var fields map[string]bool
	for fn, st := range a.stats {
		if !st.disqual && st.count >= 2 {
			if fields == nil {
				fields = make(map[string]bool, 2)
			}
			fields[fn] = true
		}
	}
	if len(fields) == 0 {
		if !a.allSame {
			return &genericShapeAppMadeInfo{allSameAnswer: false}
		}
		return nil
	}
	hasVaryingNonAM := false
	for fn, st := range a.stats {
		if !fields[fn] && len(st.anySeen) >= 2 {
			hasVaryingNonAM = true
			break
		}
	}
	return &genericShapeAppMadeInfo{
		fields:               fields,
		allSameAnswer:        a.allSame,
		hasVaryingNonAppMade: hasVaryingNonAM,
	}
}

type genericWholeShapeBucketCacheSlot struct{}

type genericWholeShapeBucketKey struct {
	rulesGen    uint64
	beforeFirst bool
	isWrite     bool
	shape       string
	viewTag     string
}

type genericWholeShapeBucketCache struct {
	mu         sync.Mutex
	recGen     uint64
	armed      bool
	byKey      map[genericWholeShapeBucketKey]*integrations.ShapeBucketIndex
	building   map[genericWholeShapeBucketKey]chan struct{}
	noUnmarked map[string]bool
}

func genericWholeShapeHasNoUnmarked(db integrations.MockMemDb, shape string) bool {
	if db == nil || shape == "" {
		return false
	}
	rootDb := unwrapGenericBaseDB(db)
	if rootDb == nil {
		rootDb = db
	}
	recGen, okRec := integrations.RecordedSetGenOf(rootDb)
	if !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return false
	}
	keepDb := genericKeepDB(rootDb)
	if keepDb == nil {
		keepDb = rootDb
	}
	v, kept := integrations.Keep(keepDb, genericWholeShapeBucketCacheSlot{}, func() any {
		return &genericWholeShapeBucketCache{}
	})
	if !kept {
		return false
	}
	cache, _ := v.(*genericWholeShapeBucketCache)
	if cache == nil {
		return false
	}
	cache.mu.Lock()
	ok := cache.recGen == recGen && cache.noUnmarked != nil && cache.noUnmarked[shape]
	cache.mu.Unlock()
	return ok
}

func (c *genericWholeShapeBucketCache) armWhenRestaged(keepDb integrations.MockMemDb, expectedRecGen uint64) {
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(keepDb, genericWholeShapeBucketCacheSlot{}, func() {
		curRecGen, okCur := integrations.RecordedSetGenOf(keepDb)
		if okCur && curRecGen != 0 && curRecGen == expectedRecGen && integrations.KeptGeneration(curRecGen) {
			// Same recorded set across a SetMocksWithWindow pause/open
			// transition: keep the whole-set read ShapeBucketIndex intact and
			// re-arm so the RangeAllRecordedSet scan runs ONCE across all test
			// windows. Guard against synchronous re-entrant re-arm on closed
			// stores.
			if !inArm.Load() {
				c.armWhenRestaged(keepDb, expectedRecGen)
			}
			return
		}
		c.mu.Lock()
		c.recGen = 0
		c.byKey = nil
		c.building = nil
		c.noUnmarked = nil
		c.armed = false
		c.mu.Unlock()
	})
	inArm.Store(false)
}

// getOrBuildGenericWholeShapeBucketIndexByRecGen caches whole-set read
// ShapeBucketIndex instances (built from immutable RangeAllRecordedSet streams)
// on genericKeepDB(rootDb) keyed by RecordedSetGen instead of stageEpoch so
// SetMocksWithWindow test open/close transitions reuse the single built index
// instead of triggering repeated RangeAllRecordedSet rebuild storms.
// Write indexes keep stageEpoch-scoped store attachment for Claim state, and
// incomplete, truncated, or error builds are never cached.
func getOrBuildGenericWholeShapeBucketIndexByRecGen(
	ctx context.Context,
	db, rootDb integrations.MockMemDb,
	cfg integrations.ShapeBucketConfig,
) (*integrations.ShapeBucketIndex, bool) {
	return getOrBuildGenericWholeShapeBucketIndexByRecGenOpt(ctx, db, rootDb, cfg, nil)
}

func getOrBuildGenericWholeShapeBucketIndexByRecGenOpt(
	ctx context.Context,
	db, rootDb integrations.MockMemDb,
	cfg integrations.ShapeBucketConfig,
	noUnmarkedFn func() bool,
) (*integrations.ShapeBucketIndex, bool) {
	if db == nil || rootDb == nil || cfg.Shape == "" {
		return nil, false
	}
	if cfg.IsWrite {
		return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfg)
	}
	recGen, okRec := integrations.RecordedSetGenOf(rootDb)
	if !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfg)
	}
	if db != rootDb {
		dbRecGen, okDb := integrations.RecordedSetGenOf(db)
		if !okDb || dbRecGen != recGen || !integrations.KeptGeneration(dbRecGen) {
			return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfg)
		}
	}
	keepDb := genericKeepDB(rootDb)
	if keepDb == nil {
		keepDb = rootDb
	}
	v, kept := integrations.Keep(keepDb, genericWholeShapeBucketCacheSlot{}, func() any {
		return &genericWholeShapeBucketCache{}
	})
	if !kept {
		return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfg)
	}
	cache, _ := v.(*genericWholeShapeBucketCache)
	if cache == nil {
		return getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfg)
	}
	key := genericWholeShapeBucketKey{
		rulesGen:    models.MockRulesGeneration(),
		beforeFirst: genericBeforeFirstTest(db),
		isWrite:     cfg.IsWrite,
		shape:       cfg.Shape,
		viewTag:     cfg.ViewTag,
	}

	var buildCh chan struct{}
	for {
		cache.mu.Lock()
		if cache.recGen != recGen {
			cache.recGen = recGen
			cache.byKey = make(map[genericWholeShapeBucketKey]*integrations.ShapeBucketIndex, 4)
			cache.building = nil
			cache.noUnmarked = nil
			cache.armed = false
		}
		if idx, ok := cache.byKey[key]; ok {
			cache.mu.Unlock()
			return idx, idx != nil && idx.Complete && !idx.Truncated
		}
		if cache.building != nil {
			if waitCh, busy := cache.building[key]; busy {
				cache.mu.Unlock()
				if ctx != nil {
					select {
					case <-waitCh:
					case <-ctx.Done():
						return nil, false
					}
				} else {
					<-waitCh
				}
				continue
			}
		} else {
			cache.building = make(map[genericWholeShapeBucketKey]chan struct{}, 2)
		}
		buildCh = make(chan struct{})
		cache.building[key] = buildCh
		cache.mu.Unlock()
		break
	}
	defer func() {
		if buildCh != nil {
			cache.mu.Lock()
			if cache.building != nil && cache.building[key] == buildCh {
				delete(cache.building, key)
			}
			cache.mu.Unlock()
			close(buildCh)
		}
	}()

	idx, okIdx := getOrBuildGenericWholeShapeBucketIndex(ctx, db, rootDb, true, cfg)
	if !okIdx || idx == nil || !idx.Complete || idx.Truncated {
		return nil, false
	}
	if afterRec, okAfter := integrations.RecordedSetGenOf(rootDb); okAfter && afterRec == recGen && integrations.KeptGeneration(afterRec) {
		arm := false
		cache.mu.Lock()
		if cache.recGen == recGen {
			if cache.byKey == nil {
				cache.byKey = make(map[genericWholeShapeBucketKey]*integrations.ShapeBucketIndex, 4)
			}
			if len(cache.byKey) < 64 {
				cache.byKey[key] = idx
			}
			if noUnmarkedFn != nil && noUnmarkedFn() {
				if cache.noUnmarked == nil {
					cache.noUnmarked = make(map[string]bool, 4)
				}
				if len(cache.noUnmarked) < 64 {
					cache.noUnmarked[cfg.Shape] = true
				}
			}
			if !cache.armed {
				cache.armed = true
				arm = true
			}
		}
		cache.mu.Unlock()
		if arm {
			cache.armWhenRestaged(keepDb, recGen)
		}
	}
	return idx, true
}

const genericTDSHandshakeCacheMax = 64

type genericTDSHandshakeCacheSlot struct{}

type genericTDSHandshakeCache struct {
	mu       sync.Mutex
	recGen   uint64
	armed    bool
	scanned  bool
	building chan struct{}
	login7   []*models.Mock
	prelogin []*models.Mock
	byName   map[string]struct{}
	consumed map[string]struct{}
}

func (c *genericTDSHandshakeCache) armWhenRestaged(keepDb integrations.MockMemDb, expectedRecGen uint64) {
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(keepDb, genericTDSHandshakeCacheSlot{}, func() {
		curRecGen, okCur := integrations.RecordedSetGenOf(keepDb)
		if okCur && curRecGen != 0 && curRecGen == expectedRecGen && integrations.KeptGeneration(curRecGen) {
			if !inArm.Load() {
				c.armWhenRestaged(keepDb, expectedRecGen)
			}
			return
		}
		c.mu.Lock()
		c.recGen = 0
		c.armed = false
		c.scanned = false
		c.building = nil
		c.login7 = nil
		c.prelogin = nil
		c.byName = nil
		c.consumed = nil
		c.mu.Unlock()
	})
	inArm.Store(false)
}

func getGenericTDSHandshakeCache(db integrations.MockMemDb) (*genericTDSHandshakeCache, integrations.MockMemDb, uint64, bool) {
	if db == nil {
		return nil, nil, 0, false
	}
	rootDb := unwrapGenericRootDB(db)
	if rootDb == nil {
		rootDb = db
	}
	recGen, okRec := integrations.RecordedSetGenOf(rootDb)
	if !okRec || recGen == 0 || !integrations.KeptGeneration(recGen) {
		return nil, rootDb, 0, false
	}
	keepDb := genericKeepDB(rootDb)
	if keepDb == nil {
		keepDb = rootDb
	}
	v, kept := integrations.Keep(keepDb, genericTDSHandshakeCacheSlot{}, func() any {
		return &genericTDSHandshakeCache{}
	})
	if !kept {
		return nil, rootDb, 0, false
	}
	cache, _ := v.(*genericTDSHandshakeCache)
	if cache == nil {
		return nil, rootDb, 0, false
	}
	return cache, keepDb, recGen, true
}

func (c *genericTDSHandshakeCache) resetForRecGenLocked(recGen uint64) {
	if c.recGen == recGen {
		return
	}
	c.recGen = recGen
	c.armed = false
	c.scanned = false
	c.building = nil
	c.login7 = nil
	c.prelogin = nil
	c.byName = make(map[string]struct{}, 8)
	c.consumed = make(map[string]struct{}, 8)
}

func (c *genericTDSHandshakeCache) addMockLocked(m *models.Mock) {
	if m == nil {
		return
	}
	if m.Name != "" {
		if c.byName == nil {
			c.byName = make(map[string]struct{}, 8)
		}
		if _, dup := c.byName[m.Name]; dup {
			return
		}
	}
	if isTDSLogin7Mock(m) {
		if len(c.login7) >= genericTDSHandshakeCacheMax {
			return
		}
		if m.Name != "" {
			c.byName[m.Name] = struct{}{}
		}
		c.login7 = append(c.login7, m.DeepCopy())
		return
	}
	if isTDSPreloginMock(m) {
		if len(c.prelogin) >= genericTDSHandshakeCacheMax {
			return
		}
		if m.Name != "" {
			c.byName[m.Name] = struct{}{}
		}
		c.prelogin = append(c.prelogin, m.DeepCopy())
	}
}

// rememberGenericTDSHandshake retains a small copy of a matched MS-TDS
// PreLogin/Login7 handshake mock in the RecordedSetGen-scoped cache so
// concurrent connections reuse it in O(1) even after the store marks the
// original perTest mock used.
func rememberGenericTDSHandshake(db integrations.MockMemDb, m *models.Mock) {
	if m == nil {
		return
	}
	cache, keepDb, recGen, ok := getGenericTDSHandshakeCache(db)
	if !ok {
		return
	}
	arm := false
	cache.mu.Lock()
	cache.resetForRecGenLocked(recGen)
	cache.addMockLocked(m)
	if !cache.armed {
		cache.armed = true
		arm = true
	}
	cache.mu.Unlock()
	if arm {
		cache.armWhenRestaged(keepDb, recGen)
	}
}

// tryClaimGenericTDSHandshakeConsume returns true at most once per (recGen,
// mock name) so a burst of concurrent connections marks a reusable MS-TDS
// handshake used on the store once without thrashing pool/staging revisions.
func tryClaimGenericTDSHandshakeConsume(db integrations.MockMemDb, m *models.Mock) bool {
	if m == nil || m.Name == "" {
		return true
	}
	cache, keepDb, recGen, ok := getGenericTDSHandshakeCache(db)
	if !ok {
		return true
	}
	arm := false
	cache.mu.Lock()
	cache.resetForRecGenLocked(recGen)
	if c := cache.consumed; c != nil {
		if _, done := c[m.Name]; done {
			cache.mu.Unlock()
			return false
		}
	} else {
		cache.consumed = make(map[string]struct{}, 8)
	}
	cache.consumed[m.Name] = struct{}{}
	if !cache.armed {
		cache.armed = true
		arm = true
	}
	cache.mu.Unlock()
	if arm {
		cache.armWhenRestaged(keepDb, recGen)
	}
	return true
}

func matchGenericTDSHandshakeList(pktType byte, list []*models.Mock, hsRaw []byte, skip func(*models.Mock) bool) *models.Mock {
	switch pktType {
	case 0x10:
		return matchTDSLogin7MockInList(list, hsRaw, skip)
	case 0x12:
		return matchTDSPreloginMockInList(list, hsRaw, skip)
	default:
		return nil
	}
}

// lookupGenericTDSHandshakeCache resolves a live MS-TDS PreLogin (0x12) or
// Login7 (0x10) packet against the RecordedSetGen-cached handshake list,
// populating it at most once via singleflight RangeAllRecordedSet when
// handshakes were consumed or evicted from RAM.
func lookupGenericTDSHandshakeCache(
	ctx context.Context,
	db integrations.MockMemDb,
	pktType byte,
	hsRaw []byte,
	skip func(*models.Mock) bool,
) *models.Mock {
	if db == nil || (pktType != 0x10 && pktType != 0x12) {
		return nil
	}
	cache, keepDb, recGen, ok := getGenericTDSHandshakeCache(db)
	if !ok {
		return nil
	}
	rootDb := unwrapGenericRootDB(db)
	if rootDb == nil {
		rootDb = db
	}

	var buildCh chan struct{}
	for {
		cache.mu.Lock()
		cache.resetForRecGenLocked(recGen)
		var list []*models.Mock
		if pktType == 0x10 {
			list = cache.login7
		} else {
			list = cache.prelogin
		}
		scanned := cache.scanned
		waitCh := cache.building
		cache.mu.Unlock()

		if len(list) > 0 {
			if hm := matchGenericTDSHandshakeList(pktType, list, hsRaw, skip); hm != nil {
				return hm
			}
		}
		if scanned {
			return nil
		}
		if waitCh != nil {
			if ctx != nil {
				select {
				case <-waitCh:
				case <-ctx.Done():
					return nil
				}
			} else {
				<-waitCh
			}
			continue
		}
		cache.mu.Lock()
		cache.resetForRecGenLocked(recGen)
		if cache.scanned {
			cache.mu.Unlock()
			continue
		}
		if cache.building != nil {
			cache.mu.Unlock()
			continue
		}
		buildCh = make(chan struct{})
		cache.building = buildCh
		cache.mu.Unlock()
		break
	}
	defer func() {
		if buildCh != nil {
			cache.mu.Lock()
			if cache.building == buildCh {
				cache.building = nil
			}
			cache.mu.Unlock()
			close(buildCh)
		}
	}()

	var foundLogin7, foundPrelogin []*models.Mock
	aborted := false
	complete, err := integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
		if ctx != nil && ctx.Err() != nil {
			aborted = true
			return false
		}
		m, lerr := load()
		if lerr != nil {
			aborted = true
			return false
		}
		if m == nil || m.Kind != models.GENERIC {
			return true
		}
		if len(foundLogin7) < genericTDSHandshakeCacheMax && isTDSLogin7Mock(m) {
			foundLogin7 = append(foundLogin7, m.DeepCopy())
		} else if len(foundPrelogin) < genericTDSHandshakeCacheMax && isTDSPreloginMock(m) {
			foundPrelogin = append(foundPrelogin, m.DeepCopy())
		}
		return true
	})
	if err != nil || !complete || aborted {
		// Never cache an incomplete/cancelled scan, though any handshakes
		// already observed can still answer the current call.
		if pktType == 0x10 {
			return matchGenericTDSHandshakeList(pktType, foundLogin7, hsRaw, skip)
		}
		return matchGenericTDSHandshakeList(pktType, foundPrelogin, hsRaw, skip)
	}

	arm := false
	var list []*models.Mock
	if afterRec, okAfter := integrations.RecordedSetGenOf(rootDb); okAfter && afterRec == recGen && integrations.KeptGeneration(afterRec) {
		cache.mu.Lock()
		if cache.recGen == recGen {
			for _, m := range foundLogin7 {
				cache.addMockLocked(m)
			}
			for _, m := range foundPrelogin {
				cache.addMockLocked(m)
			}
			cache.scanned = true
			if !cache.armed {
				cache.armed = true
				arm = true
			}
			if pktType == 0x10 {
				list = cache.login7
			} else {
				list = cache.prelogin
			}
		}
		cache.mu.Unlock()
		if arm {
			cache.armWhenRestaged(keepDb, recGen)
		}
	} else {
		if pktType == 0x10 {
			list = foundLogin7
		} else {
			list = foundPrelogin
		}
	}
	return matchGenericTDSHandshakeList(pktType, list, hsRaw, skip)
}
