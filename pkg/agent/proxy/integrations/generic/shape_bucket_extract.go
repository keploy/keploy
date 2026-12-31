package generic

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	genericShapeBucketSubKind uint8 = 205
)

const (
	genericShapeBucketMaxDepth   = 6
	genericShapeBucketMaxLeaves  = 64
	genericShapeBucketMaxTextTok = 32
)

// GenericShapeBucketLive holds the extracted shape, read/write classification,
// and ordered slots for one live Generic or SQL Server (TDS) request.
type GenericShapeBucketLive struct {
	ShapeKey  string
	IsWrite   bool
	IsTDS     bool
	LoginHash uint64
	Slots     []integrations.ShapeBucketSlot
}

// ExtractGenericShapeBucketLive parses a live Generic or SQL Server (TDS)
// request into a canonical shape key and ordered ShapeBucketSlots. Returns
// (res, false) for login/handshake frames, opaque binary protocols, or
// malformed/oversized payloads so callers fall back to the normal matcher
// without ever falsely refusing.
func ExtractGenericShapeBucketLive(
	reqBuff [][]byte,
	raw []byte,
	livePrep *preparedGenericPayload,
	loginHash uint64,
) (GenericShapeBucketLive, bool) {
	if len(raw) == 0 {
		total := totalBytes(reqBuff)
		if total <= 0 || total > maxGenericDynamicValBytes {
			return GenericShapeBucketLive{}, false
		}
		raw = joinChunksBounded(reqBuff, total)
	}
	if len(raw) == 0 || len(raw) > maxGenericDynamicValBytes {
		return GenericShapeBucketLive{}, false
	}
	if isGenericOutsideHandshakeOrLogin(raw) {
		return GenericShapeBucketLive{}, false
	}

	// 1. SQL Server MS-TDS (0x01 SQL_BATCH, 0x03 RPC Request).
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		var tdsInfo *preparedTDSInfo
		if livePrep != nil && livePrep.isTDSPacket() {
			tdsInfo = livePrep.getTDS()
		}
		shape, isWrite, slots, ok := extractTDSShapeBucket(raw, tdsInfo, false, false)
		if !ok {
			return GenericShapeBucketLive{}, false
		}
		return GenericShapeBucketLive{
			ShapeKey:  shape,
			IsWrite:   isWrite,
			IsTDS:     true,
			LoginHash: loginHash,
			Slots:     slots,
		}, true
	}

	// 2. JSON Generic payloads (pure JSON object or static text prefix + JSON).
	if shape, isWrite, slots, ok := extractGenericJSONShapeBucket(reqBuff, raw); ok {
		return GenericShapeBucketLive{
			ShapeKey:  shape,
			IsWrite:   isWrite,
			LoginHash: loginHash,
			Slots:     slots,
		}, true
	}

	// 3. Single-line plain-text Generic commands (READ/WRITE/GET/SET/...).
	if shape, isWrite, slots, ok := extractGenericTextShapeBucket(reqBuff, raw); ok {
		return GenericShapeBucketLive{
			ShapeKey:  shape,
			IsWrite:   isWrite,
			LoginHash: loginHash,
			Slots:     slots,
		}, true
	}

	return GenericShapeBucketLive{}, false
}

// ExtractGenericShapeBucketMock extracts ShapeBucketExtracted from one recorded
// Generic or SQL Server (TDS) mock for indexing. Noisy mocks, opaque/unparsed
// frames, oversized payloads, and shape mismatches are marked Undecided=true
// (or excluded by matching shape) so the index never causes a false refusal.
func ExtractGenericShapeBucketMock(m *models.Mock, expectedShape string) integrations.ShapeBucketExtracted {
	shape, ext, parsedOK := extractGenericShapeBucketMockWithShape(m)
	if !parsedOK || (expectedShape != "" && shape != expectedShape) {
		ext.Slots = nil
		ext.Undecided = true
	}
	return ext
}

// extractGenericShapeBucketMockWithShape extracts shape and slots once so
// ShapeBucketConfig.IsHidden can skip provably-different shapes while keeping
// noisy, opaque, oversized, or unparsed mocks as Undecided=true.
func extractGenericShapeBucketMockWithShape(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool) {
	return extractGenericShapeBucketMockWithShapeOpts(m, false)
}

// extractGenericTDSHookedShapeBucketMockWithShape extracts a request-masked
// MS-TDS read mock keeping its recorded (masked) slot values indexed as keys
// so a deterministic replay payload hook can look up all-masked TDS reads
// (such as WHERE email = @p1 across RAM and evicted disk pauses) in O(1).
func extractGenericTDSHookedShapeBucketMockWithShape(m *models.Mock) (string, integrations.ShapeBucketExtracted, bool) {
	if m == nil || !genericMockHasRequestMask(m) || len(m.Spec.GenericRequests) != 1 {
		return "", integrations.ShapeBucketExtracted{Undecided: true}, false
	}
	raw, okRaw := mockRecordedRawBounded(m)
	if !okRaw || len(raw) < 8 || (raw[0] != 0x01 && raw[0] != 0x03) || len(raw) > maxGenericDynamicValBytes {
		return "", integrations.ShapeBucketExtracted{Undecided: true}, false
	}
	return extractGenericShapeBucketMockWithShapeOpts(m, true)
}

func extractGenericShapeBucketMockWithShapeOpts(m *models.Mock, keepMaskedTDSValues bool) (string, integrations.ShapeBucketExtracted, bool) {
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
	hasReqMask := genericMockHasRequestMask(m) && !keepMaskedTDSValues
	var (
		rpm       *mocknoise.RequestPlaceMatcher
		namedOnly bool
	)
	if hasReqMask {
		rpm = mocknoise.NewRequestPlaceMatcher(m)
		var allowed bool
		allowed, namedOnly = genericAllowsPerPlaceIndexing(m, rpm)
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
	if isGenericOutsideHandshakeOrLogin(raw) {
		return "", integrations.ShapeBucketExtracted{
			AnswerHasData: answerHasData,
			AnswerHash:    answerHash,
			LoginHash:     loginHash,
			Flags:         flags,
			Undecided:     true,
		}, false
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
		maskedCount, okMasked := genericMarkMaskedShapeSlots(m, rpm, raw, slots)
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

// genericAllowsPerPlaceIndexing reports whether a request-masked recording m
// may be indexed per-place (marking only masked slots Unsafe while keeping
// clear sibling IDs indexed). When namedOnly is true, the caller must fail
// closed if any extracted slot lacks a real field name (positional slots).
// Plain unmasked recordings never call this helper.
func genericAllowsPerPlaceIndexing(m *models.Mock, rpm *mocknoise.RequestPlaceMatcher) (allowed bool, namedOnly bool) {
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
			// Secret redaction never writes keployPIIFields; if PII metadata is
			// also present without AllowsPerPlaceIndexing proof, Mock.Noise may
			// contain only PII fakes and omit the redacted secret.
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
		if _, strictOK := genericPIIFieldsStrictValueKinds(piiFields); strictOK {
			return true, false
		}
		if genericPIIFieldsAllNamed(piiFields) {
			return true, true
		}
		return false, false
	}
	return hasNoise, false
}

func genericHasNonEmptyNoise(noise []string) bool {
	for _, pat := range noise {
		if strings.TrimSpace(pat) != "" {
			return true
		}
	}
	return false
}

type genericStrictPIIKindMask uint8

const (
	genericStrictPIIEmail genericStrictPIIKindMask = 1 << iota
	genericStrictPIIIP
	genericStrictPIIUUID
)

// genericPIIFieldsStrictValueKinds returns a bitmask and true when every entry
// in a non-truncated keployPIIFields header is a strictly value-typed builtin
// PII kind (email, ip, uuid) with an explicit "<kind>: <place>" entry. For
// those kinds, any extracted slot whose value cannot belong to the masked kind
// (e.g. numeric ID "1500001" when only email was masked) is provably unmasked
// even when the recorder emitted a bare protocol place such as "email: generic".
func genericPIIFieldsStrictValueKinds(piiFields string) (genericStrictPIIKindMask, bool) {
	lowAll := strings.ToLower(strings.TrimSpace(piiFields))
	if lowAll == "" ||
		strings.Contains(lowAll, "and more") ||
		strings.Contains(lowAll, "...") ||
		strings.ContainsRune(lowAll, '\u2026') {
		return 0, false
	}
	parts := strings.Split(piiFields, ",")
	var mask genericStrictPIIKindMask
	for _, rawEntry := range parts {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			return 0, false
		}
		colon := strings.IndexByte(entry, ':')
		if colon <= 0 || colon >= len(entry)-1 {
			return 0, false
		}
		kind := strings.ToLower(strings.TrimSpace(entry[:colon]))
		path := strings.TrimSpace(entry[colon+1:])
		lowPath := strings.ToLower(path)
		if path == "" || lowPath == "a field" || strings.ContainsAny(path, " \t\r\n") {
			return 0, false
		}
		switch kind {
		case "email", "e-mail":
			mask |= genericStrictPIIEmail
		case "ip", "ipv4", "ipv6":
			mask |= genericStrictPIIIP
		case "uuid":
			mask |= genericStrictPIIUUID
		default:
			return 0, false
		}
	}
	return mask, mask != 0
}

func genericValueMayMatchStrictPIIKind(val string, mask genericStrictPIIKindMask) bool {
	if mask == 0 || val == "" {
		return false
	}
	if mask&genericStrictPIIEmail != 0 && strings.IndexByte(val, '@') >= 0 {
		return true
	}
	if mask&genericStrictPIIIP != 0 {
		if strings.IndexByte(val, ':') >= 0 || strings.Count(val, ".") >= 3 {
			return true
		}
	}
	if mask&genericStrictPIIUUID != 0 {
		if isTDSValueUUIDCandidate(val) || dynamicval.IsUUID(val) || genericContainsEmbeddedUUID(val) {
			return true
		}
	}
	return false
}

func genericPIIFieldsAllNamed(piiFields string) bool {
	lowAll := strings.ToLower(strings.TrimSpace(piiFields))
	if lowAll == "" ||
		strings.Contains(lowAll, "and more") ||
		strings.Contains(lowAll, "...") ||
		strings.ContainsRune(lowAll, '\u2026') {
		return false
	}
	parts := strings.Split(piiFields, ",")
	if len(parts) == 0 {
		return false
	}
	for _, rawEntry := range parts {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			return false
		}
		colon := strings.IndexByte(entry, ':')
		if colon <= 0 || colon >= len(entry)-1 {
			return false
		}
		path := strings.TrimSpace(entry[colon+1:])
		lowPath := strings.ToLower(path)
		if path == "" || lowPath == "a field" || strings.ContainsAny(path, " \t\r\n") {
			return false
		}
		if !isGenericValidNamedPIIPlace(path) {
			return false
		}
	}
	return true
}

func isGenericValidNamedPIIPlace(path string) bool {
	low := strings.ToLower(strings.TrimSpace(path))
	if low == "" || strings.ContainsAny(low, "*?[]") {
		return false
	}
	prefixes := []string{
		"generic.", "tds.", "sqlserver.", "mssql.", "postgresv3.", "postgres.",
		"mysql.", "mongo.", "redis.", "http.", "http2.", "grpc.", "kafka.",
		"pulsar.", "sqs.", "memcached.", "couchbase.", "aerospike.", "zookeeper.", "zk.",
		"request.", "req.", "httpreq.", "http_req.", "http2req.", "http2_req.",
		"grpcreq.", "grpc_req.", "body.", "payload.", "value.", "data.", "json.",
		"params.", "args.", "query.", "form.", "header.", "headers.", "metadata.", "meta.",
	}
	for {
		trimmed := false
		for _, pref := range prefixes {
			if strings.HasPrefix(low, pref) {
				low = strings.TrimSpace(low[len(pref):])
				trimmed = true
				break
			}
		}
		if !trimmed {
			break
		}
	}
	if low == "" {
		return false
	}
	leaf := low
	if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
		leaf = leaf[dot+1:]
	}
	if leaf == "" {
		return false
	}
	hasLetter := false
	for i := 0; i < len(leaf); i++ {
		if leaf[i] >= 'a' && leaf[i] <= 'z' {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return false
	}
	switch leaf {
	case "generic", "tds", "mssql", "sqlserver", "redis", "mongo", "mysql",
		"postgres", "postgresv3", "http", "http2", "grpc", "kafka", "pulsar",
		"sqs", "memcached", "couchbase", "aerospike", "zk", "zookeeper",
		"request", "req", "httpreq", "http_req", "http2req", "http2_req",
		"grpcreq", "grpc_req",
		"response", "resp", "httpresp", "http_resp", "http2resp", "http2_resp",
		"grpcresp", "grpc_resp",
		"body", "payload", "value", "data", "bins",
		"url", "query", "form", "header", "headers", "metadata", "meta",
		"unknown":
		return false
	}
	return true
}

func genericSlotsHavePositionalUnnamed(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if sl.IsNullOrAbsent {
			continue
		}
		if isGenericPositionalSlotName(sl.FieldName) {
			return true
		}
	}
	return false
}

func isGenericPositionalSlotName(fieldName string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if low == "" {
		return true
	}
	if dot := strings.LastIndexByte(low, '.'); dot >= 0 {
		low = low[dot+1:]
	}
	low = strings.TrimPrefix(low, "@")
	for _, pref := range []string{"arg", "hdr", "tok", "param", "val", "col", "bind", "p"} {
		if strings.HasPrefix(low, pref) && len(low) > len(pref) {
			rest := low[len(pref):]
			allDigits := true
			for i := 0; i < len(rest); i++ {
				if rest[i] < '0' || rest[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return true
			}
		}
	}
	return false
}

// genericMarkMaskedShapeSlots downgrades ONLY masked slots to
// ShapeBucketSlotUnsafe (keeping clear sibling IDs indexed). Returns false
// (fail-closed -> Undecided) only when zero slots were marked yet a
// request-side noise rule matched raw bytes outside the extracted slots.
func genericMarkMaskedShapeSlots(
	m *models.Mock,
	rpm *mocknoise.RequestPlaceMatcher,
	raw []byte,
	slots []integrations.ShapeBucketSlot,
) (int, bool) {
	var strictMask genericStrictPIIKindMask
	if !rpm.AllowsPerPlaceIndexing() && m != nil && len(m.Spec.Metadata) > 0 {
		strictMask, _ = genericPIIFieldsStrictValueKinds(m.Spec.Metadata[models.PIIFieldsMetadataKey])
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
		isMasked := false
		if fastHit, fastOK := genericNoiseFastMatchExact(m, slots[i].FieldName, rv); fastOK {
			isMasked = fastHit
		} else {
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
	if maskedCount == 0 && genericRawNoiseHitsOutsideSlots(m, raw) {
		return 0, false
	}
	return maskedCount, true
}

func genericJSONContainerHasMaskedLeaf(rpm *mocknoise.RequestPlaceMatcher, prefix, rawJSON string) bool {
	var doc any
	if err := json.Unmarshal([]byte(rawJSON), &doc); err != nil {
		return false
	}
	return genericJSONValHasMaskedLeaf(rpm, prefix, doc, 0)
}

func genericJSONValHasMaskedLeaf(rpm *mocknoise.RequestPlaceMatcher, path string, v any, depth int) bool {
	if depth > genericShapeBucketMaxDepth || v == nil {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			child := k
			if path != "" {
				child = path + "." + k
			}
			if genericJSONValHasMaskedLeaf(rpm, child, val, depth+1) {
				return true
			}
		}
	case []any:
		limit := len(x)
		if limit > genericShapeBucketMaxLeaves {
			limit = genericShapeBucketMaxLeaves
		}
		for i := 0; i < limit; i++ {
			if genericJSONValHasMaskedLeaf(rpm, path+"[]", x[i], depth+1) {
				return true
			}
		}
	case string:
		return x != "" && rpm.IsPlaceMasked(path, x)
	case float64:
		s := strconv.FormatFloat(x, 'g', -1, 64)
		return rpm.IsPlaceMasked(path, s)
	case bool:
		if x {
			return rpm.IsPlaceMasked(path, "true")
		}
		return rpm.IsPlaceMasked(path, "false")
	}
	return false
}

func genericRawNoiseHitsOutsideSlots(m *models.Mock, raw []byte) bool {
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
	nc := util.NewNoiseChecker(m.Noise)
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

func genericExtractedHasUnsafeSlot(ext integrations.ShapeBucketExtracted) bool {
	for _, sl := range ext.Slots {
		if sl.Class == integrations.ShapeBucketSlotUnsafe {
			return true
		}
	}
	return false
}

func genericShapeBucketAnswerHash(canonResp []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(canonResp)
	v := h.Sum64()
	if v == 0 {
		return 1
	}
	return v
}

// GenericShapeBucketLoginHash hashes connection/login identity metadata so
// ShapeBucketIndex ranks same-login recordings ahead of cross-login ones
// before evaluating clock-date zone tiers.
func GenericShapeBucketLoginHash(meta map[string]string) uint64 {
	if len(meta) == 0 {
		return 0
	}
	keys := []string{"user", "auth_user", "username", "database", "db", "tenant", "connID"}
	var b strings.Builder
	for _, k := range keys {
		v := strings.TrimSpace(meta[k])
		if v == "" {
			continue
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strings.ToLower(v))
		b.WriteByte(0)
	}
	if b.Len() == 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(b.String()))
	return h.Sum64()
}

func genericShapeBucketBaseFlags(m *models.Mock) integrations.ShapeBucketRecFlags {
	if m == nil {
		return 0
	}
	var flags integrations.ShapeBucketRecFlags
	if m.Spec.Metadata["type"] == "config" {
		flags |= integrations.ShapeBucketRecConfig
	}
	if m.Spec.Metadata[models.MetadataLifetimeKey] == models.MetadataLifetimeSession ||
		!m.TestModeInfo.IsFiltered {
		flags |= integrations.ShapeBucketRecOutside
	}
	return flags
}

// extractTDSShapeBucket extracts shape, isWrite, and slots from an MS-TDS
// 0x01 (SQL Batch) or 0x03 (RPC Request) packet.
func extractTDSShapeBucket(
	raw []byte,
	preInfo *preparedTDSInfo,
	isRecording bool,
	answerHasData bool,
) (shape string, isWrite bool, slots []integrations.ShapeBucketSlot, ok bool) {
	info := preInfo
	if info == nil {
		info = buildPreparedTDSInfo(raw)
	}
	if info == nil || !info.ok {
		return "", false, nil, false
	}
	isWrite = isTDSOutsideWritePacket(raw)

	var (
		sqlText    string
		shapeParts strings.Builder
		rawSlots   []rawGenericSlot
	)

	switch info.pktType {
	case 0x01:
		if !info.batchSQLOK || info.batchSQL == "" || !info.batchToksOK {
			return "", false, nil, false
		}
		toks := info.batchToks
		_, tokCols := extractTDSSQLParamColumnMap(toks)
		sqlText = info.batchSQL
		argStart := 0
		isExecSp := false
		if innerSQL, stmtTokIdx, okInner := extractTDSExecSpExecuteSQLInnerSQLTokens(toks); okInner {
			isExecSp = true
			sqlText = innerSQL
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
			if innerToks, okIT := tokenizeTDSSQL(sqlText); okIT {
				_, innerCols := extractTDSSQLParamColumnMap(innerToks)
				rawSlots = appendTDSTokenValueSlots(rawSlots, innerToks, innerCols, 0, false)
			}
		}
		rawSlots = appendTDSTokenValueSlots(rawSlots, toks, tokCols, argStart, isExecSp)
		normSQL := normalizeTDSSQLForShapeKey(sqlText)
		if normSQL == "" {
			return "", false, nil, false
		}
		sum := sha256.Sum256([]byte(normSQL))
		shapeParts.WriteString("tds:batch:")
		shapeParts.WriteString(hex.EncodeToString(sum[:12]))

	case 0x03:
		if !info.rpcOK {
			return "", false, nil, false
		}
		rpc := info.rpc
		if rpc.procID == 15 { // sp_unprepare
			return "", false, nil, false
		}
		if info.stmtIdx >= 0 && info.stmtIdx < len(rpc.params) && !rpc.params[info.stmtIdx].isNull {
			sqlText = info.stmtSQL
			if inner, okInner := extractTDSExecSpExecuteSQLInnerSQL(sqlText); okInner {
				sqlText = inner
			}
			if stmtToks, okTok := tokenizeTDSSQL(sqlText); okTok {
				_, stmtCols := extractTDSSQLParamColumnMap(stmtToks)
				rawSlots = appendTDSTokenValueSlots(rawSlots, stmtToks, stmtCols, 0, false)
			}
		} else if rpc.procID != 12 && (rpc.procID != 0 || rpc.procName == "") {
			return "", false, nil, false
		}
		for i := info.boundStartIdx; i < len(rpc.params); i++ {
			p := rpc.params[i]
			field := resolveTDSBoundParamFieldName(info, i, p)
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName: field,
				val:       p.val,
				isNull:    p.isNull,
				isGUID:    p.isGUID,
			})
		}
		shapeParts.WriteString("tds:rpc:")
		shapeParts.WriteString(strconv.Itoa(int(rpc.procID)))
		if rpc.procID == 0 {
			shapeParts.WriteByte(':')
			shapeParts.WriteString(strings.ToLower(stripTDSSQLQuotes(rpc.procName)))
		}
		if info.declNorm != "" {
			shapeParts.WriteByte(':')
			declSum := sha256.Sum256([]byte(info.declNorm))
			shapeParts.WriteString(hex.EncodeToString(declSum[:6]))
		}
		if sqlText != "" {
			normSQL := normalizeTDSSQLForShapeKey(sqlText)
			if normSQL == "" {
				return "", false, nil, false
			}
			sum := sha256.Sum256([]byte(normSQL))
			shapeParts.WriteByte(':')
			shapeParts.WriteString(hex.EncodeToString(sum[:12]))
		}
		for _, rs := range rawSlots {
			if !rs.isNull && isTDSShapeDiscriminatorColumn(rs.fieldName) && isStaticTDSShapeDiscriminator(rs.val) {
				shapeParts.WriteByte('|')
				shapeParts.WriteString(strings.ToLower(strings.TrimSpace(rs.fieldName)))
				shapeParts.WriteByte('=')
				shapeParts.WriteString(strings.ToLower(strings.TrimSpace(rs.val)))
				break
			}
		}
	default:
		return "", false, nil, false
	}

	var (
		expandedRaw   []rawGenericSlot
		expandedAny   bool
		jsonParamSigs []string
	)
	for i := range rawSlots {
		if rawSlots[i].isNull {
			if expandedAny {
				expandedRaw = append(expandedRaw, rawSlots[i])
			}
			continue
		}
		tv := strings.TrimSpace(rawSlots[i].val)
		// Embedded JSON objects/arrays inside a TDS parameter (e.g.
		// INSERT INTO t(payload) VALUES ('{"worker":...,"amt":12.5}')) are
		// recursively parsed leaf-by-leaf by matchGenericDynamicPrepared;
		// never treat the whole JSON blob as one opaque SAFE scalar slot.
		// For writes, keep the SQL shape and sibling scalar/UUID/date slots in
		// ShapeBucketIndex and mark the JSON param UNSAFE so the full matcher
		// judges it (including reordered JSON lists) in O(1) via ClaimNext.
		// For reads (e.g. OPENJSON(@p1, '$.filters')), flatten the embedded
		// JSON leaves into indexed slots with their structural signature so
		// recorded list searches hit O(1) and never-recorded IDs refuse.
		if len(tv) >= 2 && ((tv[0] == '{' && tv[len(tv)-1] == '}') || (tv[0] == '[' && tv[len(tv)-1] == ']')) {
			if isWrite {
				if sig, droppedDyn, okSig := canonicalStaticJSONBlobSig(tv); okSig {
					rawSlots[i].val = sig
					if droppedDyn {
						rawSlots[i].fieldName += "[dyn]"
					}
					if expandedAny {
						expandedRaw = append(expandedRaw, rawSlots[i])
					}
					continue
				}
				rawSlots[i].fieldName += "[dyn]"
				rawSlots[i].forceUnsafe = true
				if expandedAny {
					expandedRaw = append(expandedRaw, rawSlots[i])
				}
				continue
			}
			decoded, okDec := decodeJSONUseNumber([]byte(tv))
			if !okDec {
				return "", false, nil, false
			}
			var jsig strings.Builder
			var leaves []rawGenericSlot
			if !appendGenericJSONStructuralSig(&jsig, decoded, 0) ||
				!appendGenericEmbeddedJSONScalarSlots(rawSlots[i].fieldName, decoded, 0, &leaves) ||
				len(leaves) == 0 {
				return "", false, nil, false
			}
			if !expandedAny {
				expandedRaw = make([]rawGenericSlot, 0, len(rawSlots)+len(leaves))
				expandedRaw = append(expandedRaw, rawSlots[:i]...)
				expandedAny = true
			}
			expandedRaw = append(expandedRaw, leaves...)
			jsonParamSigs = append(jsonParamSigs, rawSlots[i].fieldName+"="+jsig.String())
			continue
		}
		if expandedAny {
			expandedRaw = append(expandedRaw, rawSlots[i])
		}
	}
	if expandedAny {
		rawSlots = expandedRaw
		shapeParts.WriteString(":json:")
		shapeParts.WriteString(strings.Join(jsonParamSigs, ";"))
	}

	slots = classifyRawGenericSlots(rawSlots, true, isWrite, isRecording && !answerHasData)
	shapeParts.WriteString(":n=")
	shapeParts.WriteString(strconv.Itoa(len(slots)))
	return shapeParts.String(), isWrite, slots, true
}

type rawGenericSlot struct {
	fieldName       string
	val             string
	isNull          bool
	isGUID          bool
	caseInsensitive bool
	forceUnsafe     bool
}

func tdsTokPrecededByInequality(toks []tdsSQLTok, i int) bool {
	if i >= 2 && toks[i-2].kind == tdsSQLTokPunct && toks[i-1].kind == tdsSQLTokPunct {
		op := toks[i-2].text + toks[i-1].text
		if op == "<>" || op == "!=" {
			return true
		}
	}
	return false
}

func appendTDSTokenValueSlots(
	dst []rawGenericSlot,
	toks []tdsSQLTok,
	tokCols map[int]string,
	startIdx int,
	allowUnmappedNum bool,
) []rawGenericSlot {
	for i := startIdx; i < len(toks); i++ {
		tk := toks[i]
		if tk.kind == tdsSQLTokString {
			dst = append(dst, rawGenericSlot{
				fieldName: tokCols[i],
				val:       strings.TrimSpace(tk.text),
			})
			continue
		}
		if tk.kind == tdsSQLTokWord && isPlainNumericWord(tk.text) && (allowUnmappedNum || tokCols[i] != "") {
			val := tk.text
			opIdx := i
			if i > startIdx && toks[i-1].kind == tdsSQLTokPunct && toks[i-1].text == "-" {
				val = "-" + val
				opIdx = i - 1
			}
			dst = append(dst, rawGenericSlot{
				fieldName:   tokCols[i],
				val:         val,
				forceUnsafe: tdsTokPrecededByInequality(toks, opIdx),
			})
			continue
		}
		if tk.kind == tdsSQLTokWord && strings.EqualFold(tk.text, "NULL") && tokCols[i] != "" {
			dst = append(dst, rawGenericSlot{
				fieldName: tokCols[i],
				isNull:    true,
			})
		}
	}
	return dst
}

func resolveTDSBoundParamFieldName(info *preparedTDSInfo, idx int, p tdsRPCParam) string {
	var pName string
	if p.name != "" {
		pName = strings.TrimPrefix(strings.TrimSpace(p.name), "@")
	} else {
		rel := idx - info.boundStartIdx
		if rel >= 0 && rel < len(info.declParamNames) {
			pName = info.declParamNames[rel]
		}
	}
	if pName != "" && info.paramCols != nil {
		if col := info.paramCols[strings.ToLower(pName)]; col != "" {
			return col
		}
	}
	if pName != "" && !isTDSPositionalParamName(pName) {
		return pName
	}
	return "p" + strconv.Itoa(idx-info.boundStartIdx)
}

// extractGenericJSONShapeBucket parses either a pure JSON object or a short
// static text command prefix followed by a JSON object.
func extractGenericJSONShapeBucket(
	reqBuff [][]byte,
	raw []byte,
) (shape string, isWrite bool, slots []integrations.ShapeBucketSlot, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || !utf8.Valid(trimmed) {
		return "", false, nil, false
	}
	var (
		prefix    string
		prefixRaw []rawGenericSlot
		jsonBody  []byte
	)
	if trimmed[0] == '{' {
		jsonBody = trimmed
	} else if idx := bytes.IndexByte(trimmed, '{'); idx > 0 && idx < len(trimmed) {
		// Only accept single-line ASCII command prefixes before JSON (avoid
		// grabbing arbitrary multi-line binary/text frames).
		head := bytes.TrimSpace(trimmed[:idx])
		if bytes.ContainsAny(head, "\r\n\x00") || len(head) > 96 {
			return "", false, nil, false
		}
		prefix = genericNormalizedTextShapePrefix(head)
		if prefix == "" {
			return "", false, nil, false
		}
		// Extract dynamic header tokens (UUIDs, dates, numbers, colon-IDs) as
		// ordered slots so ShapeBucketIndex indexes them (AllEchoID, date,
		// RefuseUnknownUUID) instead of hiding them inside the static prefix.
		for _, tok := range strings.Fields(string(head)) {
			low := strings.ToLower(tok)
			if isDynamicTextShapeID(low) || isGenericSlotDate(low) || isPlainNumericWord(low) {
				prefixRaw = append(prefixRaw, rawGenericSlot{
					fieldName: "hdr" + strconv.Itoa(len(prefixRaw)),
					val:       tok,
				})
			} else if colon := strings.LastIndexByte(low, ':'); colon > 0 && colon < len(low)-1 {
				tail := low[colon+1:]
				if isDynamicTextShapeID(tail) || isPlainNumericWord(tail) {
					prefixRaw = append(prefixRaw, rawGenericSlot{
						fieldName: "hdr" + strconv.Itoa(len(prefixRaw)),
						val:       tok,
					})
				}
			}
		}
		jsonBody = bytes.TrimSpace(trimmed[idx:])
	} else {
		return "", false, nil, false
	}
	if len(jsonBody) < 2 || jsonBody[0] != '{' || jsonBody[len(jsonBody)-1] != '}' {
		return "", false, nil, false
	}
	isWrite = !isGenericReadRequest(reqBuff)
	// flattenGenericJSONObject rejects arrays on reads (!allowUnsafeArrays);
	// bail before decodeJSONUseNumber so embedded-JSON read commands do not
	// pay a wasted full JSON map decode before extractGenericTextShapeBucket.
	if !isWrite && bytes.IndexByte(jsonBody, '[') >= 0 {
		return "", false, nil, false
	}
	decoded, okDec := decodeJSONUseNumber(jsonBody)
	if !okDec {
		return "", false, nil, false
	}
	obj, okObj := decoded.(map[string]any)
	if !okObj || len(obj) == 0 {
		return "", false, nil, false
	}
	var (
		discParts []string
		rawSlots  []rawGenericSlot
	)
	rawSlots = append(rawSlots, prefixRaw...)
	if !flattenGenericJSONObject("", obj, 0, isWrite, &discParts, &rawSlots) {
		return "", false, nil, false
	}

	slots = classifyRawGenericSlots(rawSlots, false, isWrite, false)

	var sb strings.Builder
	sb.WriteString("json:")
	if prefix != "" {
		sb.WriteString(prefix)
		sb.WriteByte(':')
	}
	if len(discParts) > 0 {
		sb.WriteString(strings.Join(discParts, ","))
		sb.WriteByte(':')
	}
	for i, rs := range rawSlots {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(rs.fieldName)
	}
	return sb.String(), isWrite, slots, true
}

func flattenGenericJSONObject(
	pathPrefix string,
	obj map[string]any,
	depth int,
	allowUnsafeArrays bool,
	discParts *[]string,
	out *[]rawGenericSlot,
) bool {
	if depth > genericShapeBucketMaxDepth {
		return false
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fullKey := k
		if pathPrefix != "" {
			fullKey = pathPrefix + "." + k
		}
		v := obj[k]
		if depth == 0 && isGenericJSONShapeDiscriminatorKey(k) {
			if s, okStr := v.(string); okStr && isStaticGenericDiscriminatorVal(s) {
				*discParts = append(*discParts, strings.ToLower(k)+"="+strings.ToLower(strings.TrimSpace(s)))
				continue
			}
		}
		switch tv := v.(type) {
		case nil:
			*out = append(*out, rawGenericSlot{fieldName: fullKey, isNull: true})
		case bool:
			if tv {
				*out = append(*out, rawGenericSlot{fieldName: fullKey, val: "true"})
			} else {
				*out = append(*out, rawGenericSlot{fieldName: fullKey, val: "false"})
			}
		case json.Number:
			*out = append(*out, rawGenericSlot{fieldName: fullKey, val: tv.String()})
		case string:
			*out = append(*out, rawGenericSlot{fieldName: fullKey, val: tv})
		case map[string]any:
			if !flattenGenericJSONObject(fullKey, tv, depth+1, allowUnsafeArrays, discParts, out) {
				return false
			}
		case []any:
			// For writes, compute an order-insensitive static signature when
			// every item element is cleanly static or a known dynamic kind
			// (UUID, date, 24-hex OID, epoch) so reordered lists share one O(1)
			// bucket while changed static list items refuse in O(1). Anything
			// ambiguous (e.g. embedded /orders/<uuid>, random tokens) stays
			// ShapeBucketSlotUnsafe so the full matcher decides with zero false
			// refusals. Reads keep returning false so shared_read_scan handles them.
			if !allowUnsafeArrays {
				return false
			}
			if sig, droppedDyn, okSig := canonicalStaticJSONArraySigDetailed(tv); okSig {
				fn := fullKey + "[len=" + strconv.Itoa(len(tv)) + "]"
				if droppedDyn {
					fn += "[dyn]"
				}
				*out = append(*out, rawGenericSlot{
					fieldName: fn,
					val:       sig,
				})
			} else {
				*out = append(*out, rawGenericSlot{
					fieldName:   fullKey + "[len=" + strconv.Itoa(len(tv)) + "]",
					forceUnsafe: true,
				})
			}
		default:
			return false
		}
		if len(*out) > genericShapeBucketMaxLeaves {
			return false
		}
	}
	return true
}

func isGenericJSONShapeDiscriminatorKey(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "op", "action", "method", "cmd", "table", "collection", "topic", "entity", "resource", "type", "kind":
		return true
	}
	return false
}

func isStaticGenericDiscriminatorVal(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	if dynamicval.IsUUID(s) || dynamicval.IsUUIDNoDash(s) || reqBytesContainDateCandidate([]byte(s)) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':'
		if !ok {
			return false
		}
	}
	return true
}

// extractGenericTextShapeBucket parses single-line plain-text Generic commands
// such as "READ own 1500000 2026-12-27\n", "WRITE log <uuid> 42.50\n", or
// "WRITE log id=<uuid> amount=50 date=2026-12-27\n".
func extractGenericTextShapeBucket(
	reqBuff [][]byte,
	raw []byte,
) (shape string, isWrite bool, slots []integrations.ShapeBucketSlot, ok bool) {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", false, nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.ContainsAny(trimmed, "\r\n") {
		return "", false, nil, false
	}
	// Avoid misclassifying raw SQL, RESP arrays, or JSON as simple text tokens.
	if trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '*' {
		return "", false, nil, false
	}
	for _, b := range trimmed {
		if b < 0x20 && b != '\t' {
			return "", false, nil, false
		}
	}
	fields := strings.Fields(string(trimmed))
	if len(fields) < 2 || len(fields) > genericShapeBucketMaxTextTok {
		return "", false, nil, false
	}
	verb := strings.ToLower(fields[0])
	if !isStaticGenericTextVerb(verb) {
		return "", false, nil, false
	}

	valStart := 1
	target := ""
	if len(fields) >= 3 && isStaticGenericTextTargetToken(fields[1]) {
		target = strings.ToLower(fields[1])
		valStart = 2
	}

	isWrite = !isGenericReadRequest(reqBuff)
	rawSlots := make([]rawGenericSlot, 0, len(fields)-valStart)
	var keySig strings.Builder
	for i := valStart; i < len(fields); i++ {
		tok := fields[i]
		if k, v, isKV := splitGenericTextKVToken(tok); isKV {
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName: k,
				val:       v,
			})
			keySig.WriteByte(',')
			keySig.WriteString(k)
		} else if len(tok) >= 2 && (tok[0] == '{' || tok[0] == '[') {
			slotPrefix := "arg" + strconv.Itoa(i-valStart)
			if decoded, okDec := decodeJSONUseNumber([]byte(tok)); okDec {
				var jsig strings.Builder
				if appendGenericJSONStructuralSig(&jsig, decoded, 0) {
					keySig.WriteString(",json:")
					keySig.WriteString(jsig.String())
					if !isWrite {
						var leaves []rawGenericSlot
						if appendGenericEmbeddedJSONScalarSlots(slotPrefix, decoded, 0, &leaves) && len(leaves) > 0 {
							rawSlots = append(rawSlots, leaves...)
							continue
						}
					}
					rawSlots = append(rawSlots, rawGenericSlot{
						fieldName: slotPrefix,
						val:       tok,
					})
					continue
				}
			}
			// Even an un-flattenable JSON-like token must never share the bare
			// scalar shape ",#" with a plain ID request.
			keySig.WriteString(",{")
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName:   slotPrefix,
				val:         tok,
				forceUnsafe: true,
			})
		} else {
			rawSlots = append(rawSlots, rawGenericSlot{
				fieldName: "arg" + strconv.Itoa(i-valStart),
				val:       tok,
			})
			keySig.WriteString(",#")
		}
	}

	slots = classifyRawGenericSlots(rawSlots, false, isWrite, false)

	var sb strings.Builder
	sb.WriteString("text:")
	sb.WriteString(verb)
	if target != "" {
		sb.WriteByte(':')
		sb.WriteString(target)
	}
	sb.WriteString(":n=")
	sb.WriteString(strconv.Itoa(len(slots)))
	sb.WriteString(keySig.String())
	return sb.String(), isWrite, slots, true
}

func appendGenericJSONStructuralSig(b *strings.Builder, v any, depth int) bool {
	if depth > genericShapeBucketMaxDepth || b.Len() > 512 {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		if len(x) > 32 {
			return false
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(k)
			b.WriteByte(':')
			if !appendGenericJSONStructuralSig(b, x[k], depth+1) {
				return false
			}
		}
		b.WriteByte('}')
		return true
	case []any:
		if len(x) > 16 {
			return false
		}
		b.WriteByte('[')
		for i, elem := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if !appendGenericJSONStructuralSig(b, elem, depth+1) {
				return false
			}
		}
		b.WriteByte(']')
		return true
	case string, json.Number, bool, nil:
		b.WriteByte('s')
		return true
	default:
		return false
	}
}

func appendGenericEmbeddedJSONScalarSlots(prefix string, v any, depth int, out *[]rawGenericSlot) bool {
	if depth > genericShapeBucketMaxDepth || len(*out) >= 64 {
		return false
	}
	switch x := v.(type) {
	case map[string]any:
		if len(x) > 32 {
			return false
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			sub := k
			if prefix != "" {
				sub = prefix + "." + k
			}
			if !appendGenericEmbeddedJSONScalarSlots(sub, x[k], depth+1, out) {
				return false
			}
		}
		return true
	case []any:
		if len(x) > 16 {
			return false
		}
		if len(x) > 1 {
			allStr := true
			for _, elem := range x {
				if _, ok := elem.(string); !ok {
					allStr = false
					break
				}
			}
			if allStr {
				sorted := make([]string, len(x))
				for i, elem := range x {
					sorted[i] = elem.(string)
				}
				slices.Sort(sorted)
				for i, s := range sorted {
					if len(*out) >= 64 {
						return false
					}
					*out = append(*out, rawGenericSlot{
						fieldName: prefix + "[" + strconv.Itoa(i) + "]",
						val:       s,
					})
				}
				return true
			}
			allNum := true
			for _, elem := range x {
				if _, ok := elem.(json.Number); !ok {
					allNum = false
					break
				}
			}
			if allNum {
				sorted := make([]string, len(x))
				for i, elem := range x {
					sorted[i] = canonicalGenericJSONNumText(elem.(json.Number).String())
				}
				slices.Sort(sorted)
				for i, s := range sorted {
					if len(*out) >= 64 {
						return false
					}
					*out = append(*out, rawGenericSlot{
						fieldName: prefix + "[" + strconv.Itoa(i) + "]",
						val:       s,
					})
				}
				return true
			}
		}
		for i, elem := range x {
			sub := prefix + "[" + strconv.Itoa(i) + "]"
			if !appendGenericEmbeddedJSONScalarSlots(sub, elem, depth+1, out) {
				return false
			}
		}
		return true
	case string:
		*out = append(*out, rawGenericSlot{fieldName: prefix, val: x})
		return true
	case json.Number:
		*out = append(*out, rawGenericSlot{fieldName: prefix, val: x.String()})
		return true
	case bool:
		*out = append(*out, rawGenericSlot{fieldName: prefix, val: strconv.FormatBool(x)})
		return true
	case nil:
		*out = append(*out, rawGenericSlot{fieldName: prefix, isNull: true})
		return true
	default:
		return false
	}
}

func genericTextLineFormSig(raw []byte) (sig string, hasJSONTok bool, ok bool) {
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return "", false, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.ContainsAny(trimmed, "\r\n") || trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '*' {
		return "", false, false
	}
	fields := strings.Fields(string(trimmed))
	if len(fields) < 2 || len(fields) > genericShapeBucketMaxTextTok {
		return "", false, false
	}
	verb := strings.ToLower(fields[0])
	if !isStaticGenericTextVerb(verb) {
		return "", false, false
	}
	var b strings.Builder
	b.WriteString(verb)
	start := 1
	if len(fields) >= 3 && isStaticGenericTextTargetToken(fields[1]) {
		b.WriteByte(':')
		b.WriteString(strings.ToLower(fields[1]))
		start = 2
	}
	for i := start; i < len(fields); i++ {
		tok := fields[i]
		if k, _, isKV := splitGenericTextKVToken(tok); isKV {
			b.WriteByte(',')
			b.WriteString(k)
			continue
		}
		if len(tok) >= 2 && (tok[0] == '{' || tok[0] == '[') {
			hasJSONTok = true
			if decoded, okDec := decodeJSONUseNumber([]byte(tok)); okDec {
				var jsig strings.Builder
				if appendGenericJSONStructuralSig(&jsig, decoded, 0) {
					b.WriteString(",json:")
					b.WriteString(jsig.String())
					continue
				}
			}
			b.WriteString(",{")
			continue
		}
		b.WriteString(",#")
	}
	return b.String(), hasJSONTok, true
}

func outsideTextLineFormMismatch(recRaw, liveRaw []byte) bool {
	recSig, recHasJ, okR := genericTextLineFormSig(recRaw)
	liveSig, liveHasJ, okL := genericTextLineFormSig(liveRaw)
	if !recHasJ && !liveHasJ {
		return false
	}
	if !okR || !okL {
		return true
	}
	return recSig != liveSig
}

func canonicalGenericJSONNumText(s string) string {
	if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(iv, 10)
	}
	if fv, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(fv, 'g', -1, 64)
	}
	return s
}

func extractGenericJSONScalar(v any) (val string, isNull bool, ok bool) {
	switch x := v.(type) {
	case string:
		return x, false, true
	case json.Number:
		return canonicalGenericJSONNumText(x.String()), false, true
	case bool:
		return strconv.FormatBool(x), false, true
	case nil:
		return "", true, true
	default:
		return "", false, false
	}
}

func compareGenericJSONScalarDiff(fieldName, rVal, lVal string, inList, listOnly bool, opts dynamicval.Options, appMade *genericShapeAppMadeInfo) bool {
	if listOnly && !inList {
		return false
	}
	if rVal == lVal {
		return false
	}
	v, k, _ := dynamicval.MatchFieldValueVerdict(fieldName, rVal, lVal, opts)
	if (k == dynamicval.KindTimestamp || k == dynamicval.KindMeasured) && v != dynamicval.VerdictDifferent {
		return false
	}
	if inList {
		if appMade.hasField(fieldName) &&
			(opts.IsKnownRecordedValue == nil || !opts.IsKnownRecordedValue(lVal)) &&
			(isTDSReadUUIDPair(k, rVal, lVal) || v == dynamicval.VerdictAppMinted) {
			return false
		}
		return true
	}
	// Top-level field outside any list: allow top-level UUID/correlation
	// changes only when they satisfy the shape's app-made check (or when no
	// shape info is available on write/list-only checks).
	if appMade != nil && (isTDSReadUUIDPair(k, rVal, lVal) || v == dynamicval.VerdictAppMinted) {
		if opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(lVal) {
			return true
		}
		return !appMade.hasField(fieldName)
	}
	return !isTDSReadUUIDPair(k, rVal, lVal) && v != dynamicval.VerdictAppMinted
}

// compareGenericJSONContainerDiff compares two decoded JSON trees directly up
// to maxGenericDynamicJSONNodes (no 16-item / 512-byte shape-bucket cap). When
// depth/node budget is exceeded, decided is false so callers never refuse an
// unchanged large list solely due to a size limit.
func compareGenericJSONContainerDiff(prefix string, recNode, liveNode any, inList, listOnly bool, opts dynamicval.Options, appMade *genericShapeAppMadeInfo, depth int, nodes *int) (diff bool, decided bool) {
	if depth > 32 || *nodes >= maxGenericDynamicJSONNodes {
		return false, false
	}
	*nodes++
	switch r := recNode.(type) {
	case map[string]any:
		l, ok := liveNode.(map[string]any)
		if !ok || len(r) != len(l) {
			return true, true
		}
		for k, rv := range r {
			lv, exists := l[k]
			if !exists {
				return true, true
			}
			sub := k
			if prefix != "" {
				sub = prefix + "." + k
			}
			d, dec := compareGenericJSONContainerDiff(sub, rv, lv, inList, listOnly, opts, appMade, depth+1, nodes)
			if !dec {
				return false, false
			}
			if d {
				return true, true
			}
		}
		return false, true
	case []any:
		l, ok := liveNode.([]any)
		if !ok || len(r) != len(l) {
			return true, true
		}
		if len(r) > 1 {
			allStr := true
			for i := range r {
				if _, okR := r[i].(string); !okR {
					allStr = false
					break
				}
				if _, okL := l[i].(string); !okL {
					allStr = false
					break
				}
			}
			if allStr {
				rs := make([]string, len(r))
				ls := make([]string, len(l))
				for i := range r {
					rs[i] = r[i].(string)
					ls[i] = l[i].(string)
				}
				slices.Sort(rs)
				slices.Sort(ls)
				for i := range rs {
					if *nodes >= maxGenericDynamicJSONNodes {
						return false, false
					}
					*nodes++
					sub := prefix + "[" + strconv.Itoa(i) + "]"
					if compareGenericJSONScalarDiff(sub, rs[i], ls[i], true, listOnly, opts, appMade) {
						return true, true
					}
				}
				return false, true
			}
			allNum := true
			for i := range r {
				if _, okR := r[i].(json.Number); !okR {
					allNum = false
					break
				}
				if _, okL := l[i].(json.Number); !okL {
					allNum = false
					break
				}
			}
			if allNum {
				rs := make([]string, len(r))
				ls := make([]string, len(l))
				for i := range r {
					rs[i] = canonicalGenericJSONNumText(r[i].(json.Number).String())
					ls[i] = canonicalGenericJSONNumText(l[i].(json.Number).String())
				}
				slices.Sort(rs)
				slices.Sort(ls)
				for i := range rs {
					if *nodes >= maxGenericDynamicJSONNodes {
						return false, false
					}
					*nodes++
					sub := prefix + "[" + strconv.Itoa(i) + "]"
					if compareGenericJSONScalarDiff(sub, rs[i], ls[i], true, listOnly, opts, appMade) {
						return true, true
					}
				}
				return false, true
			}
		}
		for i := range r {
			sub := prefix + "[" + strconv.Itoa(i) + "]"
			d, dec := compareGenericJSONContainerDiff(sub, r[i], l[i], true, listOnly, opts, appMade, depth+1, nodes)
			if !dec {
				return false, false
			}
			if d {
				return true, true
			}
		}
		return false, true
	default:
		rVal, rNull, rOK := extractGenericJSONScalar(recNode)
		lVal, lNull, lOK := extractGenericJSONScalar(liveNode)
		if !rOK || !lOK {
			return false, false
		}
		if rNull != lNull {
			return true, true
		}
		if rNull {
			return false, true
		}
		return compareGenericJSONScalarDiff(prefix, rVal, lVal, inList, listOnly, opts, appMade), true
	}
}

func collectGenericJSONListUUIDs(v any, inList bool, appMade *genericShapeAppMadeInfo, depth int, nodes *int, out *[]string) {
	if depth > 32 || *nodes >= maxGenericDynamicJSONNodes {
		return
	}
	*nodes++
	switch x := v.(type) {
	case map[string]any:
		for k, elem := range x {
			if appMade.hasField(k) {
				continue
			}
			collectGenericJSONListUUIDs(elem, inList, appMade, depth+1, nodes, out)
		}
	case []any:
		for _, elem := range x {
			collectGenericJSONListUUIDs(elem, true, appMade, depth+1, nodes, out)
		}
	case string:
		if !inList {
			return
		}
		tv := strings.TrimSpace(x)
		if len(tv) == 36 && isCanonicalUUID36(tv) {
			*out = append(*out, strings.ToLower(tv))
		}
	}
}

// jsonContainerListHasNonDateDiff for JSON read
// parameters: refuses when JSON container structure differs, when ANY leaf
// INSIDE a JSON array differs by a non-date value, or when a top-level
// non-UUID/non-date value differs. A changed top-level UUID (e.g. request_id)
// BESIDE an unchanged/date-only list does NOT trigger refusal, regardless of
// list length or byte size.
func jsonContainerListHasNonDateDiff(recVal, liveVal string, opts dynamicval.Options, appMade *genericShapeAppMadeInfo) bool {
	decR, okR := decodeJSONUseNumber([]byte(strings.TrimSpace(recVal)))
	decL, okL := decodeJSONUseNumber([]byte(strings.TrimSpace(liveVal)))
	if !okR || !okL {
		return okR != okL
	}
	nodes := 0
	diff, decided := compareGenericJSONContainerDiff("", decR, decL, false, false, opts, appMade, 0, &nodes)
	if !decided {
		return false
	}
	if diff {
		return true
	}
	if appMade != nil && !appMade.allSameAnswer {
		// An answer with data is never served on a top-level UUID diff unless
		// another clear scalar in the same call was compared and matched equal.
		nodes2 := 0
		eqClear, diffAM := 0, 0
		d2, dec2 := compareGenericJSONContainerStrict("", decR, decL, false, appMade, &eqClear, &diffAM, opts, 0, &nodes2)
		if dec2 && (d2 || !appMade.allowsCandidate(diffAM, eqClear)) {
			return true
		}
	}
	return false
}

func normGenericAppMadeFieldName(fieldName string) string {
	if fieldName == "" {
		return ""
	}
	if idx := strings.LastIndexByte(fieldName, '.'); idx >= 0 {
		fieldName = fieldName[idx+1:]
	}
	if br := strings.IndexByte(fieldName, '['); br >= 0 {
		fieldName = fieldName[:br]
	}
	return strings.ToLower(strings.TrimSpace(fieldName))
}

type genericShapeAppMadeInfo struct {
	fields               map[string]bool
	allSameAnswer        bool
	hasVaryingNonAppMade bool
}

func (info *genericShapeAppMadeInfo) shouldWildcardInExactIndex() bool {
	return info != nil && len(info.fields) > 0 && info.hasVaryingNonAppMade
}

func applyGenericAppMadeUnsafeSlots(slots []integrations.ShapeBucketSlot, appMade *genericShapeAppMadeInfo) []integrations.ShapeBucketSlot {
	if len(slots) == 0 || !appMade.shouldWildcardInExactIndex() {
		return slots
	}
	var out []integrations.ShapeBucketSlot
	for i, sl := range slots {
		if sl.Class == integrations.ShapeBucketSlotUUID && appMade.hasField(sl.FieldName) {
			if out == nil {
				out = make([]integrations.ShapeBucketSlot, len(slots))
				copy(out, slots)
			}
			out[i].Class = integrations.ShapeBucketSlotUnsafe
		}
	}
	if out != nil {
		return out
	}
	return slots
}

func (info *genericShapeAppMadeInfo) hasField(fieldName string) bool {
	if info == nil || len(info.fields) == 0 {
		return false
	}
	return info.fields[normGenericAppMadeFieldName(fieldName)]
}

func (info *genericShapeAppMadeInfo) allowsCandidate(diffCount, equalClear int) bool {
	if diffCount == 0 {
		return true
	}
	if info == nil {
		return false
	}
	if info.allSameAnswer {
		return true
	}
	return diffCount == 1 && equalClear > 0
}

func genericRespContainsToken(m *models.Mock, tok string) bool {
	if m == nil || len(tok) < 8 || len(m.Spec.GenericResponses) == 0 {
		return false
	}
	low := strings.ToLower(tok)
	for i := range m.Spec.GenericResponses {
		for j := range m.Spec.GenericResponses[i].Message {
			raw := decodeGenericPayloadBytes(m.Spec.GenericResponses[i].Message[j])
			if len(raw) < len(low) {
				continue
			}
			if bytes.Contains(bytes.ToLower(raw), []byte(low)) {
				return true
			}
			if len(raw) >= 2*len(low) && bytes.IndexByte(raw, 0) >= 0 {
				var ascii bytes.Buffer
				ascii.Grow(len(raw) / 2)
				for k := 0; k+1 < len(raw); k += 2 {
					if raw[k+1] == 0 {
						ascii.WriteByte(raw[k])
					}
				}
				if bytes.Contains(bytes.ToLower(ascii.Bytes()), []byte(low)) {
					return true
				}
			}
		}
	}
	return false
}

type genericAppMadeSlotStat struct {
	count   int
	seen    map[string]struct{}
	anySeen map[string]struct{}
	disqual bool
}

// genericAnchoredExactLiteral extracts the exact literal string from a
// QuoteMeta-anchored pattern like `^foo\.bar@example\.com$`, avoiding
// regexp.Compile / backtracking on the hot 30k-mock index-build path.
func genericAnchoredExactLiteral(pat string) (string, bool) {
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
			case '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$', '\\':
				b.WriteByte(next)
			default:
				return "", false
			}
			continue
		}
		switch c {
		case '.', '+', '*', '?', '(', ')', '|', '[', ']', '{', '}', '^', '$':
			return "", false
		}
		b.WriteByte(c)
	}
	return b.String(), true
}

// genericNoiseFastMatchExact returns (matched, handled) when every non-empty
// Noise pattern on m is an anchored literal and m has no ReqBodyNoise/redaction
// or whole-request-unclear metadata, avoiding per-mock regexp.Compile during
// 30k-mock builds. On tv != lit it falls through to rpm.IsPlaceMasked whenever
// tv contains any literal (compound noise spans) or keployPIIFields without
// keployPIINoise could match the slot by path or value kind.
func genericNoiseFastMatchExact(m *models.Mock, fieldName, val string) (bool, bool) {
	if m == nil || len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) == 0 {
		return false, false
	}
	var hasPIINoise bool
	var piiFields string
	if len(m.Spec.Metadata) > 0 {
		md := m.Spec.Metadata
		if strings.TrimSpace(md["keployReqBodyNoise"]) != "" ||
			strings.TrimSpace(md[mocknoise.RedactionMetadataKey]) != "" ||
			strings.TrimSpace(md["keployPIIUnmasked"]) != "" ||
			strings.EqualFold(strings.TrimSpace(md[mocknoise.PIIMetadataKey]), mocknoise.PIIBlankedStamp) {
			return false, false
		}
		hasPIINoise = strings.TrimSpace(md[mocknoise.PIINoiseMetadataKey]) != ""
		piiFields = strings.TrimSpace(md[models.PIIFieldsMetadataKey])
	}
	tv := strings.TrimSpace(val)
	matched := false
	maybeCompound := false
	for _, pat := range m.Noise {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		lit, ok := genericAnchoredExactLiteral(p)
		if !ok {
			return false, false
		}
		if tv == lit {
			matched = true
		} else if lit != "" && strings.Contains(tv, lit) {
			maybeCompound = true
		}
	}
	if matched {
		return true, true
	}
	if maybeCompound {
		return false, false
	}
	if !hasPIINoise && piiFields != "" {
		strictMask, okStrict := genericPIIFieldsStrictValueKinds(piiFields)
		if !okStrict || strictMask == 0 || genericValueMayMatchStrictPIIKind(tv, strictMask) {
			return false, false
		}
		lowField := strings.ToLower(strings.TrimSpace(fieldName))
		if dot := strings.LastIndexByte(lowField, '.'); dot >= 0 {
			lowField = lowField[dot+1:]
		}
		if lowField == "" || strings.Contains(strings.ToLower(piiFields), lowField) {
			return false, false
		}
	}
	return false, true
}

func computeGenericShapeAppMadeInfo(n int, iter func(fn func(m *models.Mock, slots []integrations.ShapeBucketSlot))) *genericShapeAppMadeInfo {
	if n < 2 {
		return nil
	}
	stats := make(map[string]*genericAppMadeSlotStat, 8)
	seenRaw := make(map[[16]byte]struct{}, n)
	allSame := true
	var firstAns []byte
	haveAns := false
	seenRecs := 0
	iter(func(m *models.Mock, slots []integrations.ShapeBucketSlot) {
		if m == nil || len(slots) == 0 {
			return
		}
		// Byte-identical requests count ONCE in the app-made statistic so a
		// background poll repeated thousands of times never disqualifies a
		// per-call request_id UUID on distinct customer rows.
		if raw, okR := mockRecordedRawBounded(m); okR && len(raw) > 0 {
			sum := sha256.Sum256(raw)
			var rk [16]byte
			copy(rk[:], sum[:16])
			if _, dupRaw := seenRaw[rk]; dupRaw {
				return
			}
			seenRaw[rk] = struct{}{}
		}
		seenRecs++
		if allSame {
			ans := genericCanonicalAnswerBytesForPause(m)
			if len(ans) == 0 {
				allSame = false
			} else if !haveAns {
				firstAns = ans
				haveAns = true
			} else if !bytes.Equal(firstAns, ans) {
				allSame = false
			}
		}
		hasMask := genericMockHasRequestMask(m)
		var rpm *mocknoise.RequestPlaceMatcher
		rpmLoaded := false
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
				// Polymorphic leaf name (e.g. filters[0].value holds a date
				// while filters[1].value holds a customer UUID) cannot be an
				// app-made correlation ID.
				perRecSeen[fn]++
				if st := stats[fn]; st != nil {
					st.disqual = true
				}
				continue
			}
			v := strings.TrimSpace(sl.Value)
			if hasMask {
				if fastHit, fastOK := genericNoiseFastMatchExact(m, sl.FieldName, v); fastOK {
					if fastHit {
						continue
					}
				} else {
					if !rpmLoaded {
						rpmLoaded = true
						rpm = mocknoise.NewRequestPlaceMatcher(m)
					}
					if rpm != nil && rpm.IsPlaceMasked(sl.FieldName, v) {
						continue
					}
				}
			}
			st := stats[fn]
			if st == nil {
				st = &genericAppMadeSlotStat{}
				stats[fn] = st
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
			}
			if st.disqual {
				continue
			}
			if !isTDSValueUUIDCandidate(v) && !dynamicval.IsUUID(v) && !dynamicval.IsUUIDNoDash(v) {
				st.disqual = true
				continue
			}
			lv := strings.ToLower(v)
			if st.seen == nil {
				st.seen = make(map[string]struct{}, n)
			}
			if _, dup := st.seen[lv]; dup {
				st.disqual = true
				continue
			}
			st.seen[lv] = struct{}{}
			if genericRespContainsToken(m, lv) {
				st.disqual = true
				continue
			}
			st.count++
		}
	})
	if seenRecs < 2 {
		return nil
	}
	varyingCount := 0
	for _, st := range stats {
		if len(st.anySeen) >= 2 {
			varyingCount++
		}
	}
	if !allSame && varyingCount < 2 {
		// Single varying non-date slot with differing answers (e.g. WHERE
		// account_id = @p1 or customer_id beside a constant tenant): no field
		// may be treated as a free app-made correlation ID. Return a non-nil
		// empty-fields descriptor so JSON-container checks still enforce
		// refusal on differing single-UUID shapes.
		return &genericShapeAppMadeInfo{allSameAnswer: false}
	}
	var fields map[string]bool
	for fn, st := range stats {
		if !st.disqual && st.count >= 2 {
			if fields == nil {
				fields = make(map[string]bool, 2)
			}
			fields[fn] = true
		}
	}
	if len(fields) == 0 {
		if !allSame {
			return &genericShapeAppMadeInfo{allSameAnswer: false}
		}
		return nil
	}
	hasVaryingNonAM := false
	for fn, st := range stats {
		if !fields[fn] && len(st.anySeen) >= 2 {
			hasVaryingNonAM = true
			break
		}
	}
	return &genericShapeAppMadeInfo{fields: fields, allSameAnswer: allSame, hasVaryingNonAppMade: hasVaryingNonAM}
}

type genericAppMadeCacheSlot struct{}

type genericAppMadeCacheState struct {
	mu       sync.Mutex
	builtKey uint64
	armed    bool
	byShape  map[string]*genericShapeAppMadeInfo
	building map[string]chan struct{}
}

func genericDBSupportsAllRecordedSet(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if _, ok := mockDb.(integrations.AllRecordedSetRanger); ok {
		return true
	}
	if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
		if _, ok := base.(integrations.AllRecordedSetRanger); ok {
			return true
		}
	}
	return false
}

func genericAppMadeCacheKey(mockDb integrations.MockMemDb) (integrations.MockMemDb, uint64, bool) {
	if mockDb == nil {
		return nil, 0, false
	}
	keepDb := genericKeepDB(mockDb)
	if keepDb != nil {
		if gen, ok := genericMaskedSetKey(keepDb); ok && gen != 0 {
			return keepDb, gen, true
		}
	}
	if gen, ok := genericMaskedSetKey(mockDb); ok && gen != 0 {
		return keepDb, gen, true
	}
	return keepDb, 0, false
}

func (st *genericAppMadeCacheState) invalidateIfStale(keepDb integrations.MockMemDb) bool {
	if st == nil {
		return true
	}
	curKey, hasKey := integrations.RecordedSetGenOf(keepDb)
	if !hasKey || curKey == 0 || !integrations.KeptGeneration(curKey) {
		st.mu.Lock()
		st.builtKey = 0
		st.byShape = nil
		st.building = nil
		st.armed = false
		st.mu.Unlock()
		return true
	}
	st.mu.Lock()
	stale := st.builtKey != 0 && st.builtKey != curKey
	if stale {
		st.builtKey = 0
		st.byShape = nil
		st.building = nil
		st.armed = false
	}
	st.mu.Unlock()
	return stale
}

func (st *genericAppMadeCacheState) armWhenRestaged(db integrations.MockMemDb) {
	if st == nil || db == nil {
		return
	}
	keepDb := genericKeepDB(db)
	var inArm atomic.Bool
	inArm.Store(true)
	integrations.WhenRestaged(keepDb, genericAppMadeCacheSlot{}, func() {
		if !st.invalidateIfStale(keepDb) && !inArm.Load() {
			st.armWhenRestaged(keepDb)
		}
	})
	inArm.Store(false)
	st.invalidateIfStale(keepDb)
}

func getOrBuildGenericShapeAppMadeInfo(mockDb integrations.MockMemDb, shapeKey string, poolA, poolB []*models.Mock) *genericShapeAppMadeInfo {
	if shapeKey == "" {
		return nil
	}
	joinRAM := func() []*models.Mock {
		if len(poolB) == 0 {
			return poolA
		}
		if len(poolA) == 0 {
			return poolB
		}
		ram := make([]*models.Mock, 0, len(poolA)+len(poolB))
		ram = append(ram, poolA...)
		ram = append(ram, poolB...)
		return ram
	}
	var st *genericAppMadeCacheState
	keepDb, curKey, hasKey := genericAppMadeCacheKey(mockDb)
	if keepDb != nil && hasKey && curKey != 0 && integrations.KeptGeneration(curKey) {
		if v, kept := integrations.Keep(keepDb, genericAppMadeCacheSlot{}, func() any {
			return &genericAppMadeCacheState{}
		}); kept {
			st, _ = v.(*genericAppMadeCacheState)
		}
	}
	if len(poolA)+len(poolB) < 2 {
		if st != nil {
			if info, ok := func() (*genericShapeAppMadeInfo, bool) {
				st.mu.Lock()
				defer st.mu.Unlock()
				if st.builtKey == curKey && st.byShape != nil {
					v, hit := st.byShape[shapeKey]
					return v, hit
				}
				return nil, false
			}(); ok {
				return info
			}
		}
		if genericDBSupportsAllRecordedSet(mockDb) {
			return getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, shapeKey, joinRAM())
		}
		return nil
	}
	var buildCh chan struct{}
	if st != nil {
		for {
			st.mu.Lock()
			if st.builtKey != curKey {
				st.builtKey = curKey
				st.byShape = make(map[string]*genericShapeAppMadeInfo, 8)
				st.building = nil
			}
			if st.byShape != nil {
				if info, ok := st.byShape[shapeKey]; ok {
					st.mu.Unlock()
					return info
				}
			}
			if st.building != nil {
				if waitCh, busy := st.building[shapeKey]; busy {
					st.mu.Unlock()
					<-waitCh
					continue
				}
			} else {
				st.building = make(map[string]chan struct{}, 4)
			}
			buildCh = make(chan struct{})
			st.building[shapeKey] = buildCh
			st.mu.Unlock()
			break
		}
		defer func() {
			if buildCh != nil {
				st.mu.Lock()
				if st.building != nil && st.building[shapeKey] == buildCh {
					delete(st.building, shapeKey)
				}
				st.mu.Unlock()
				close(buildCh)
			}
		}()
	}
	if len(poolB) == 0 && mockDb != nil {
		if echo, echoEp, _, _ := getGenericDynamicEcho(mockDb); echo != nil {
			n, first, mid, last := sliceEdges(poolA)
			mKey := sharedRuleAPoolMetaKey{
				epoch:    echoEp,
				stageGen: genericStructuralStagingGen(mockDb),
				n:        n,
				first:    first,
				mid:      mid,
				last:     last,
			}
			echo.markedReadMu.Lock()
			var mp *sharedMarkedReadPool
			if echo.markedReadCache != nil {
				mp = echo.markedReadCache[mKey]
			}
			echo.markedReadMu.Unlock()
			if mp != nil {
				if si := mp.byShapeIdx[shapeKey]; si != nil {
					if st != nil && hasKey && curKey != 0 && integrations.KeptGeneration(curKey) {
						st.mu.Lock()
						if st.builtKey == curKey && st.byShape != nil {
							st.byShape[shapeKey] = si.appMade
						}
						st.mu.Unlock()
					}
					return si.appMade
				}
			}
		}
	}
	type item struct {
		m     *models.Mock
		slots []integrations.ShapeBucketSlot
	}
	var items []item
	collect := func(pool []*models.Mock) {
		for _, m := range pool {
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				continue
			}
			if genericMockHasRequestMask(m) {
				if sh, slots, okM := extractGenericMarkedReadShapeAndSlots(m); okM && sh == shapeKey && len(slots) > 0 {
					items = append(items, item{m: m, slots: slots})
				}
				continue
			}
			ext := ExtractGenericShapeBucketMock(m, shapeKey)
			if ext.Undecided || len(ext.Slots) == 0 {
				continue
			}
			items = append(items, item{m: m, slots: ext.Slots})
		}
	}
	collect(poolA)
	collect(poolB)
	info := computeGenericShapeAppMadeInfo(len(items), func(fn func(m *models.Mock, slots []integrations.ShapeBucketSlot)) {
		for _, it := range items {
			fn(it.m, it.slots)
		}
	})
	if info == nil && genericDBSupportsAllRecordedSet(mockDb) {
		info = getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb, shapeKey, joinRAM())
	}
	if st != nil && hasKey && curKey != 0 && integrations.KeptGeneration(curKey) {
		if afterKey, okAfter := genericMaskedSetKey(mockDb); okAfter && afterKey == curKey {
			arm := false
			st.mu.Lock()
			if st.builtKey == curKey {
				if st.byShape == nil {
					st.byShape = make(map[string]*genericShapeAppMadeInfo, 8)
				}
				st.byShape[shapeKey] = info
				if !st.armed {
					st.armed = true
					arm = true
				}
			}
			st.mu.Unlock()
			if arm {
				st.armWhenRestaged(mockDb)
			}
		}
	}
	return info
}

func getOrBuildGenericShapeAppMadeInfoAllRecorded(mockDb integrations.MockMemDb, shapeKey string, ramPool []*models.Mock) *genericShapeAppMadeInfo {
	if shapeKey == "" || mockDb == nil {
		return nil
	}
	cacheKey := "all:" + shapeKey
	var st *genericAppMadeCacheState
	keepDb, curKey, hasKey := genericAppMadeCacheKey(mockDb)
	if keepDb != nil && hasKey && curKey != 0 && integrations.KeptGeneration(curKey) {
		if v, kept := integrations.Keep(keepDb, genericAppMadeCacheSlot{}, func() any {
			return &genericAppMadeCacheState{}
		}); kept {
			st, _ = v.(*genericAppMadeCacheState)
		}
	}
	var buildCh chan struct{}
	if st != nil {
		for {
			st.mu.Lock()
			if st.builtKey != curKey {
				st.builtKey = curKey
				st.byShape = make(map[string]*genericShapeAppMadeInfo, 8)
				st.building = nil
			}
			if st.byShape != nil {
				if info, ok := st.byShape[cacheKey]; ok {
					st.mu.Unlock()
					return info
				}
			}
			if st.building != nil {
				if waitCh, busy := st.building[cacheKey]; busy {
					st.mu.Unlock()
					<-waitCh
					continue
				}
			} else {
				st.building = make(map[string]chan struct{}, 4)
			}
			buildCh = make(chan struct{})
			st.building[cacheKey] = buildCh
			st.mu.Unlock()
			break
		}
		defer func() {
			if buildCh != nil {
				st.mu.Lock()
				if st.building != nil && st.building[cacheKey] == buildCh {
					delete(st.building, cacheKey)
				}
				st.mu.Unlock()
				close(buildCh)
			}
		}()
	}
	secretMemo := newGenericShapeSecretMemo()
	acc := newGenericShapeAppMadeAcc(secretMemo)
	seen := make(map[string]struct{}, len(ramPool)+32)
	addMock := func(m *models.Mock) {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			return
		}
		if m.Name != "" {
			if _, dup := seen[m.Name]; dup {
				return
			}
			seen[m.Name] = struct{}{}
		}
		if isTDSHandshakeMock(m) {
			return
		}
		if genericMockHasRequestMask(m) {
			if sh, slots, okM := extractGenericMarkedReadShapeAndSlots(m); okM && sh == shapeKey && len(slots) > 0 {
				acc.Observe(m, nil, slots)
			}
			return
		}
		sh, ext, parsed := extractGenericShapeBucketMockWithShapeAndMemo(m, secretMemo)
		if !parsed || sh != shapeKey || ext.Undecided || len(ext.Slots) == 0 {
			return
		}
		acc.Observe(m, nil, ext.Slots)
	}
	for _, m := range ramPool {
		addMock(m)
	}
	var loadErr error
	visit := func(_ string, load func() (*models.Mock, error)) bool {
		m, err := load()
		if err != nil {
			loadErr = err
			return false
		}
		if m != nil {
			addMock(m)
		}
		return true
	}
	used, err := integrations.RangeAllRecordedSet(mockDb, visit)
	if err == nil && loadErr == nil && !used {
		if base, unwrapped := unwrapGenericBaseDBWithFlag(mockDb); unwrapped && base != nil {
			_, err = integrations.RangeAllRecordedSet(base, visit)
		}
	}
	if err != nil || loadErr != nil {
		return nil
	}
	info := acc.Finalize()
	if st != nil && hasKey && curKey != 0 && integrations.KeptGeneration(curKey) {
		if _, afterKey, okAfter := genericAppMadeCacheKey(mockDb); okAfter && afterKey == curKey {
			arm := false
			st.mu.Lock()
			if st.builtKey == curKey {
				if st.byShape == nil {
					st.byShape = make(map[string]*genericShapeAppMadeInfo, 8)
				}
				st.byShape[cacheKey] = info
				if !st.armed {
					st.armed = true
					arm = true
				}
			}
			st.mu.Unlock()
			if arm {
				st.armWhenRestaged(mockDb)
			}
		}
	}
	return info
}

func compareGenericJSONContainerStrict(prefix string, recNode, liveNode any, inList bool, appMade *genericShapeAppMadeInfo, equalClear, diffAppMade *int, opts dynamicval.Options, depth int, nodes *int) (diff bool, decided bool) {
	return compareGenericJSONContainerStrictWithNoise(prefix, recNode, liveNode, inList, appMade, equalClear, diffAppMade, opts, nil, depth, nodes)
}

func compareGenericJSONContainerStrictWithNoise(prefix string, recNode, liveNode any, inList bool, appMade *genericShapeAppMadeInfo, equalClear, diffAppMade *int, opts dynamicval.Options, nc *util.NoiseChecker, depth int, nodes *int) (diff bool, decided bool) {
	if depth > 32 || *nodes >= maxGenericDynamicJSONNodes {
		return false, false
	}
	*nodes++
	switch r := recNode.(type) {
	case map[string]any:
		l, ok := liveNode.(map[string]any)
		if !ok || len(r) != len(l) {
			return true, true
		}
		for k, rv := range r {
			lv, exists := l[k]
			if !exists {
				return true, true
			}
			sub := k
			if prefix != "" {
				sub = prefix + "." + k
			}
			d, dec := compareGenericJSONContainerStrictWithNoise(sub, rv, lv, inList, appMade, equalClear, diffAppMade, opts, nc, depth+1, nodes)
			if !dec {
				return false, false
			}
			if d {
				return true, true
			}
		}
		return false, true
	case []any:
		l, ok := liveNode.([]any)
		if !ok || len(r) != len(l) {
			return true, true
		}
		for i := range r {
			sub := prefix + "[" + strconv.Itoa(i) + "]"
			d, dec := compareGenericJSONContainerStrictWithNoise(sub, r[i], l[i], true, appMade, equalClear, diffAppMade, opts, nc, depth+1, nodes)
			if !dec {
				return false, false
			}
			if d {
				return true, true
			}
		}
		return false, true
	default:
		if rNum, okR := recNode.(json.Number); okR {
			if lNum, okL := liveNode.(json.Number); okL && rNum.String() != lNum.String() {
				v, k, _ := dynamicval.MatchFieldValueVerdict(prefix, rNum.String(), lNum.String(), opts)
				if (k == dynamicval.KindTimestamp || k == dynamicval.KindMeasured) && v != dynamicval.VerdictDifferent {
					return false, true
				}
				return true, true
			}
		}
		rVal, rNull, rOK := extractGenericJSONScalar(recNode)
		lVal, lNull, lOK := extractGenericJSONScalar(liveNode)
		if !rOK || !lOK {
			return false, false
		}
		if rNull != lNull {
			return true, true
		}
		if rNull || rVal == lVal {
			if !rNull && equalClear != nil {
				*equalClear++
			}
			return false, true
		}
		if nc != nil && (nc.IsNoisy(rVal) || nc.IsNoisyWithin(rVal)) {
			return false, true
		}
		v, k, _ := dynamicval.MatchFieldValueVerdict(prefix, rVal, lVal, opts)
		if (k == dynamicval.KindTimestamp || k == dynamicval.KindMeasured) && v != dynamicval.VerdictDifferent {
			return false, true
		}
		if appMade.hasField(prefix) &&
			(opts.IsKnownRecordedValue == nil || !opts.IsKnownRecordedValue(lVal)) &&
			(isTDSReadUUIDPair(k, rVal, lVal) || v == dynamicval.VerdictAppMinted) {
			if diffAppMade != nil {
				*diffAppMade++
			}
			return false, true
		}
		return true, true
	}
}

// jsonContainerOnlyClockMeasuredOrRequestIDDiff reports whether two valid JSON
// containers match structurally with every differing scalar being strictly a
// clock/date, a measured runtime value, or a behaviourally proven app-made
// UUID/token field (while all recorded answers are equal or another clear
// scalar matched literally).
func jsonContainerOnlyClockMeasuredOrRequestIDDiff(recVal, liveVal string, opts dynamicval.Options, appMade *genericShapeAppMadeInfo) bool {
	return jsonContainerOnlyClockMeasuredOrRequestIDOrNoisyDiff(recVal, liveVal, opts, appMade, nil)
}

func jsonContainerOnlyClockMeasuredOrRequestIDOrNoisyDiff(recVal, liveVal string, opts dynamicval.Options, appMade *genericShapeAppMadeInfo, nc *util.NoiseChecker) bool {
	decR, okR := decodeJSONUseNumber([]byte(strings.TrimSpace(recVal)))
	decL, okL := decodeJSONUseNumber([]byte(strings.TrimSpace(liveVal)))
	if !okR || !okL {
		return false
	}
	nodes := 0
	equalClear := 0
	diffAppMade := 0
	diff, decided := compareGenericJSONContainerStrictWithNoise("", decR, decL, false, appMade, &equalClear, &diffAppMade, opts, nc, 0, &nodes)
	if !decided || diff {
		return false
	}
	return appMade.allowsCandidate(diffAppMade, equalClear)
}

func genericExtractJSONBlobsFromRaw(raw []byte) []string {
	var blobs []string
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		if info := buildPreparedTDSInfo(raw); info != nil && info.ok && info.pktType == 0x03 && info.rpcOK {
			for i := info.boundStartIdx; i < len(info.rpc.params); i++ {
				tv := strings.TrimSpace(info.rpc.params[i].val)
				if len(tv) >= 2 && ((tv[0] == '{' && tv[len(tv)-1] == '}') || (tv[0] == '[' && tv[len(tv)-1] == ']')) {
					blobs = append(blobs, tv)
				}
			}
		}
		return blobs
	}
	tr := bytes.TrimSpace(raw)
	if len(tr) >= 2 && tr[0] == '{' && tr[len(tr)-1] == '}' {
		return []string{string(tr)}
	}
	if idx := bytes.IndexByte(tr, '{'); idx > 0 {
		tail := bytes.TrimSpace(tr[idx:])
		if len(tail) >= 2 && tail[len(tail)-1] == '}' {
			return []string{string(tail)}
		}
	}
	for _, tok := range strings.Fields(string(tr)) {
		if len(tok) >= 2 && ((tok[0] == '{' && tok[len(tok)-1] == '}') || (tok[0] == '[' && tok[len(tok)-1] == ']')) {
			blobs = append(blobs, tok)
		}
	}
	return blobs
}

// genericLiveJSONListUUIDsWithAppMade extracts all canonical lowercase UUIDs
// that appear strictly INSIDE a JSON array in liveRaw, ignoring fields proven
// app-made by shape behaviour and non-UUID list values such as weekdays/hours.
func genericLiveJSONListUUIDsWithAppMade(liveRaw []byte, appMade *genericShapeAppMadeInfo) []string {
	if len(liveRaw) < 36 {
		return nil
	}
	blobs := genericExtractJSONBlobsFromRaw(liveRaw)
	if len(blobs) == 0 {
		return nil
	}
	var out []string
	nodes := 0
	for _, b := range blobs {
		dec, ok := decodeJSONUseNumber([]byte(b))
		if !ok {
			continue
		}
		collectGenericJSONListUUIDs(dec, false, appMade, 0, &nodes, &out)
	}
	return out
}

// genericWriteListHasNewNonDateID for data-bearing
// list writes: returns true ONLY when a value INSIDE a JSON array in liveRaw
// differs from chosen's corresponding JSON array value by a non-date field
// (never refusing merely because a top-level request_id beside an unchanged
// list changed, or because the list exceeds 16 items / 512 bytes).
func genericWriteListHasNewNonDateID(chosen *models.Mock, liveRaw []byte, opts dynamicval.Options) bool {
	if chosen == nil || len(liveRaw) == 0 {
		return false
	}
	recRaw, ok := mockRecordedRawBounded(chosen)
	if !ok || len(recRaw) == 0 {
		return false
	}
	recBlobs := genericExtractJSONBlobsFromRaw(recRaw)
	liveBlobs := genericExtractJSONBlobsFromRaw(liveRaw)
	if len(recBlobs) == 0 && len(liveBlobs) == 0 {
		return false
	}
	if len(recBlobs) != len(liveBlobs) {
		return true
	}
	if opts.RecordedAt.IsZero() && !chosen.Spec.ReqTimestampMock.IsZero() {
		opts.RecordedAt = chosen.Spec.ReqTimestampMock
	}
	nodes := 0
	for bi := range recBlobs {
		decR, okR := decodeJSONUseNumber([]byte(recBlobs[bi]))
		decL, okL := decodeJSONUseNumber([]byte(liveBlobs[bi]))
		if !okR || !okL {
			if okR != okL {
				return true
			}
			continue
		}
		diff, decided := compareGenericJSONContainerDiff("", decR, decL, false, true, opts, nil, 0, &nodes)
		if decided && diff {
			return true
		}
	}
	return false
}

func isStaticGenericTextVerb(v string) bool {
	if len(v) == 0 || len(v) > 24 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < 'a' || c > 'z') && c != '_' && c != '-' {
			return false
		}
	}
	// Exclude SQL keywords so raw SQL statements stay on SQL/TDS extractors.
	switch v {
	case "select", "insert", "update", "delete", "merge", "create", "alter", "drop", "with", "exec", "execute":
		return false
	}
	return true
}

func isStaticGenericTextTargetToken(tok string) bool {
	if len(tok) == 0 || len(tok) > 32 || strings.ContainsAny(tok, "=@:/\\") {
		return false
	}
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func splitGenericTextKVToken(tok string) (key, val string, ok bool) {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 || eq >= len(tok)-1 || eq > 32 {
		return "", "", false
	}
	k := strings.ToLower(tok[:eq])
	for i := 0; i < len(k); i++ {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '.' && c != '-' {
			return "", "", false
		}
	}
	if k[0] < 'a' || k[0] > 'z' {
		return "", "", false
	}
	return k, tok[eq+1:], true
}

// classifyRawGenericSlots maps extracted raw slots onto ShapeBucketSlot with
// strict SAFE / DATE / UUID / UNSAFE classification.
func classifyRawGenericSlots(
	rawSlots []rawGenericSlot,
	isTDS bool,
	isWrite bool,
	isTDSBareReceiptRec bool,
) []integrations.ShapeBucketSlot {
	hasUUIDSlot := false
	for _, rs := range rawSlots {
		if rs.isNull {
			continue
		}
		t := strings.TrimSpace(rs.val)
		if rs.isGUID || isTDSValueUUIDCandidate(t) || dynamicval.IsUUID(t) || dynamicval.IsUUIDNoDash(t) || genericContainsEmbeddedUUID(t) {
			hasUUIDSlot = true
		}
	}

	out := make([]integrations.ShapeBucketSlot, len(rawSlots))
	for i, rs := range rawSlots {
		trimmed := strings.TrimSpace(rs.val)
		sl := integrations.ShapeBucketSlot{
			FieldName:       rs.fieldName,
			Value:           rs.val,
			IsNullOrAbsent:  rs.isNull,
			CaseInsensitive: rs.caseInsensitive,
			TrimBlank:       true,
		}
		if rs.isNull {
			sl.Class = integrations.ShapeBucketSlotPlain
			out[i] = sl
			continue
		}
		if rs.forceUnsafe {
			sl.Class = integrations.ShapeBucketSlotUnsafe
			out[i] = sl
			continue
		}
		// Check bare UUIDs and embedded/prefixed UUIDs (e.g. "sess:<uuid>")
		// BEFORE calendar dates so a random UUID containing an accidental
		// 8-digit YYYYMMDD run is never misclassified as ShapeBucketSlotDate.
		// Embedded/prefixed UUIDs classify directly as ShapeBucketSlotUnsafe so
		// non-UUID prefixes are never skipped or treated as bare UUIDs.
		if rs.isGUID || isTDSValueUUIDCandidate(trimmed) || dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed) {
			sl.Class = integrations.ShapeBucketSlotUUID
			out[i] = sl
			continue
		}
		if genericContainsEmbeddedUUID(trimmed) {
			sl.Class = integrations.ShapeBucketSlotUnsafe
			out[i] = sl
			continue
		}
		if isGenericSlotDate(trimmed) {
			sl.Class = integrations.ShapeBucketSlotDate
			out[i] = sl
			continue
		}
		// Positive-list default is enforced by ShapeBucketIndex's shared
		// classifier (SafeDifferentBucketKeyWithOptions); pass non-date,
		// non-UUID, non-unsafe-field scalars as ShapeBucketSlotPlain so the
		// shared index looks up 1-digit IDs as plain IDs first (never judging
		// an unnamed 1-digit value beside a date as a weekday before ID lookup).
		if rs.forceUnsafe || isGenericUnsafeFieldName(rs.fieldName) ||
			isTDSWeekdayFieldName(rs.fieldName) ||
			dynamicval.IsMeasuredEqualValue(rs.fieldName, trimmed) ||
			(isTDS && isWrite && isTDSBareReceiptRec && !hasUUIDSlot && isTDSBareReceiptIDSlot(rs.fieldName, trimmed)) {
			sl.Class = integrations.ShapeBucketSlotUnsafe
			out[i] = sl
			continue
		}
		sl.Class = integrations.ShapeBucketSlotPlain
		out[i] = sl
	}
	return out
}

func isGenericSlotDate(trimmed string) bool {
	if len(trimmed) < 8 {
		return false
	}
	// Fast-reject plain integers/emails/tokens with no date punctuation
	// (unless 8-digit YYYYMMDD or 14-digit YYYYMMDDHHMMSS).
	hasDateSep := false
	allDigits := true
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c == '-' || c == '/' || c == ':' || c == ',' || c == ' ' {
			hasDateSep = true
			allDigits = false
		} else if c < '0' || c > '9' {
			allDigits = false
		}
	}
	if !hasDateSep && (!allDigits || (len(trimmed) != 8 && len(trimmed) != 14)) {
		return false
	}
	// Reject pure 10/13/16/19-digit Unix epochs here so they route to UNSAFE
	// rather than calendar-date parsing.
	if isGenericDatedOrderValue(trimmed) {
		return false
	}
	if isGenericEpochDigits(trimmed) {
		return false
	}
	pd := integrations.ParseShapeBucketDate(trimmed, 0)
	if pd.Kind == 1 || pd.Kind == 2 { // day or datetime
		return true
	}
	return reqBytesContainDateCandidate([]byte(trimmed))
}

func isGenericEpochDigits(s string) bool {
	n := len(s)
	if n != 10 && n != 13 && n != 16 && n != 19 {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	p2 := int(s[0]-'0')*10 + int(s[1]-'0')
	return p2 >= 15 && p2 <= 22
}

// genericContainsEmbeddedUUID catches prefixed/delimited UUID tokens such as
// "sess:<uuid>" or "req-<uuid>" so they are never misclassified as plain IDs.
func genericContainsEmbeddedUUID(s string) bool {
	if len(s) <= 36 {
		return false
	}
	for i := 0; i+36 <= len(s); i++ {
		if s[i+8] == '-' && s[i+13] == '-' && s[i+18] == '-' && s[i+23] == '-' {
			sub := s[i : i+36]
			if isTDSValueUUIDCandidate(sub) || dynamicval.IsUUID(sub) {
				return true
			}
		}
	}
	return false
}

func isGenericUnsafeFieldName(fieldName string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	if br := strings.IndexByte(low, '['); br >= 0 {
		low = low[:br]
	}
	switch low {
	case "count", "cnt", "attempt", "attempts", "retry", "retries", "step", "tick",
		"duration", "duration_ms", "durationms", "latency", "latency_ms", "latencyms",
		"elapsed", "elapsed_ms", "elapsedms", "took", "took_ms", "tookms",
		"response_ms", "responsems", "ms", "ns", "us",
		"cpu", "cpu_pct", "memory", "mem_mb", "rss", "rss_mb",
		"day_of_week", "dayofweek", "weekday", "dow", "hour", "minute", "second", "month", "day_of_year",
		"pid", "proc_id", "process_id", "tid", "thread_id", "thread", "worker", "host", "hostname",
		"locked_by", "lockedby", "lock_owner", "owner", "instance", "instance_id", "pod", "node",
		"port", "client_port", "src_port", "source_port", "ephemeral_port",
		"expires_in", "expiresin", "ttl", "max_age", "maxage", "countdown",
		"otp", "code", "pin", "verification_code", "verify_code", "totp",
		"tz", "timezone", "time_zone", "offset", "utc_offset", "ts", "timestamp",
		"deployment_id", "deploymentid",
		"seq", "sequence", "seq_id", "seqid",
		"msg_random", "random",
		"trace", "span",
		"etag", "version", "generation":
		return true
	}
	return false
}

func isTDSBareReceiptIDSlot(fieldName, trimmed string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if idx := strings.LastIndexAny(low, "./:"); idx >= 0 && idx+1 < len(low) {
		low = low[idx+1:]
	}
	// Business columns are always SAFE even on SQL Server bare-receipt writes.
	switch low {
	case "amount", "price", "total", "cost", "fee", "balance", "qty", "quantity",
		"email", "mail", "customer", "customer_id", "user", "user_id", "username",
		"tenant", "tenant_id", "account", "account_id", "name", "status", "state",
		"currency", "country", "region", "product", "sku", "title", "note", "notes",
		"description", "message", "body", "payload", "text", "value", "kind", "type":
		return false
	}
	switch low {
	case "id", "log_id", "audit_id", "event_id", "row_id", "record_id", "entry_id", "pk", "n":
		return true
	}
	// Positional/unnamed single numeric or prefix-digit ID (e.g. "log-1600000").
	if isPlainNumericWord(trimmed) {
		return strings.HasPrefix(low, "p") && len(low) <= 3
	}
	return false
}

// genericAnswerEchoesRequestID reports whether the canonical answer echoes any
// request UUID or non-trivial ID slot value (ASCII/UTF-8 or UTF-16LE for TDS),
// e.g. "wrote-<uuid>", "row-<uuid>", or "{\"id\":\"<uuid>\"}".
func genericAnswerEchoesRequestID(canonResp []byte, slots []integrations.ShapeBucketSlot) bool {
	if len(canonResp) == 0 || len(slots) == 0 {
		return false
	}
	lowResp := bytes.ToLower(canonResp)
	for _, sl := range slots {
		if sl.IsNullOrAbsent || sl.Class == integrations.ShapeBucketSlotDate {
			continue
		}
		v := strings.TrimSpace(sl.Value)
		if len(v) < 6 {
			continue
		}
		lowVal := strings.ToLower(v)
		if bytes.Contains(lowResp, []byte(lowVal)) {
			return true
		}
		if sl.Class == integrations.ShapeBucketSlotUUID {
			nodash := strings.ReplaceAll(lowVal, "-", "")
			if len(nodash) == 32 && bytes.Contains(lowResp, []byte(nodash)) {
				return true
			}
		}
		// Check UTF-16LE encoding for SQL Server TDS nvarchar result rows.
		if len(canonResp) >= 8 && canonResp[0] == 0x04 {
			if utf16ContainsCI(canonResp, lowVal) {
				return true
			}
		}
	}
	return false
}

func utf16ContainsCI(haystack []byte, lowASCII string) bool {
	u16 := utf16.Encode([]rune(lowASCII))
	if len(u16) == 0 || len(haystack) < len(u16)*2 {
		return false
	}
	needle := make([]byte, len(u16)*2)
	for i, w := range u16 {
		needle[2*i] = byte(w)
		needle[2*i+1] = byte(w >> 8)
	}
	// Lowercase ASCII code units in haystack copy for case-insensitive match.
	lowered := make([]byte, len(haystack))
	copy(lowered, haystack)
	for i := 0; i+1 < len(lowered); i += 2 {
		if lowered[i+1] == 0 && lowered[i] >= 'A' && lowered[i] <= 'Z' {
			lowered[i] += 'a' - 'A'
		}
	}
	if bytes.Contains(lowered, needle) {
		return true
	}
	// Also check odd byte offset alignment inside TDS token streams.
	if len(lowered) > 1 {
		copy(lowered, haystack)
		for i := 1; i+1 < len(lowered); i += 2 {
			if lowered[i+1] == 0 && lowered[i] >= 'A' && lowered[i] <= 'Z' {
				lowered[i] += 'a' - 'A'
			}
		}
		return bytes.Contains(lowered, needle)
	}
	return false
}

// genericMarkedMockEchoesID reports whether a noise-marked recording's
// canonical answer echoes any UUID or non-trivial ID slot from its request, so
// ShapeBucketIndex.AllEchoID stays accurate even when a few recordings carry
// noise marks (e.g. MARKS=5).
func genericMarkedMockEchoesID(m *models.Mock, canonResp []byte) bool {
	if m == nil || len(canonResp) == 0 || len(m.Spec.GenericRequests) != 1 {
		return false
	}
	raw, okRaw := mockRecordedRawBounded(m)
	if !okRaw || len(raw) == 0 || len(raw) > maxGenericDynamicValBytes || isGenericOutsideHandshakeOrLogin(raw) {
		return false
	}
	var (
		slots []integrations.ShapeBucketSlot
		ok    bool
	)
	if len(raw) >= 8 && (raw[0] == 0x01 || raw[0] == 0x03) {
		_, _, slots, ok = extractTDSShapeBucket(raw, nil, true, true)
	} else {
		reqBuff := [][]byte{raw}
		_, _, slots, ok = extractGenericJSONShapeBucket(reqBuff, raw)
		if !ok {
			_, _, slots, ok = extractGenericTextShapeBucket(reqBuff, raw)
		}
	}
	return ok && genericAnswerEchoesRequestID(canonResp, slots)
}

// genericRespEchoesForeignRecordedUUID reports whether cand's canonical answer
// echoes a 36-char UUID (ASCII or UTF-16LE) that appeared in cand's recorded
// request (including inside JSON lists or UTF-16LE TDS parameters) and is
// absent from liveRaw.
func genericRespEchoesForeignRecordedUUID(cand *models.Mock, liveRaw []byte) bool {
	if cand == nil || len(liveRaw) == 0 {
		return false
	}
	canonResp := genericCanonicalAnswerBytesForPause(cand)
	if len(canonResp) < 36 {
		return false
	}
	recRaw, okRec := mockRecordedRawBounded(cand)
	if !okRec || len(recRaw) == 0 {
		return false
	}
	var recLow, liveLow string
	checkForeign := func(candUUID string) bool {
		if !dynamicval.IsUUID(candUUID) {
			return false
		}
		if recLow == "" {
			recLow = strings.ToLower(string(recRaw))
			liveLow = strings.ToLower(string(liveRaw))
		}
		inRec := strings.Contains(recLow, candUUID) || utf16ContainsCI(recRaw, candUUID)
		if !inRec {
			return false
		}
		inLive := strings.Contains(liveLow, candUUID) || utf16ContainsCI(liveRaw, candUUID)
		return !inLive
	}
	respLow := strings.ToLower(string(canonResp))
	for i := 0; i+36 <= len(respLow); i++ {
		if respLow[i+8] != '-' || respLow[i+13] != '-' || respLow[i+18] != '-' || respLow[i+23] != '-' {
			continue
		}
		if checkForeign(respLow[i : i+36]) {
			return true
		}
		i += 35
	}
	// Scan UTF-16LE 36-char UUIDs (72 bytes, even or odd offset) for SQL Server
	// TDS NVARCHAR response rows.
	if len(canonResp) >= 72 {
		var buf [36]byte
		for i := 0; i+72 <= len(canonResp); i++ {
			if canonResp[i+16] != '-' || canonResp[i+17] != 0 ||
				canonResp[i+26] != '-' || canonResp[i+27] != 0 ||
				canonResp[i+36] != '-' || canonResp[i+37] != 0 ||
				canonResp[i+46] != '-' || canonResp[i+47] != 0 {
				continue
			}
			okASCII := true
			for k := 0; k < 36; k++ {
				if canonResp[i+2*k+1] != 0 {
					okASCII = false
					break
				}
				b := canonResp[i+2*k]
				if b >= 'A' && b <= 'Z' {
					b += 'a' - 'A'
				}
				buf[k] = b
			}
			if okASCII && checkForeign(string(buf[:])) {
				return true
			}
		}
	}
	return false
}

func genericLiveHasNonDateDynamicDiff(res dynamicMatchResult) bool {
	return res.nonDateAppMadeInt || res.nonTimestampAppMadeInt ||
		len(res.nonDateAppMadeStrHashes) > 0 || res.nonDateAppMadeOverflow
}

func genericLiveRawHasDroppedListDynamic(reqBuff [][]byte, liveRaw []byte, livePrep *preparedGenericPayload) bool {
	live, ok := ExtractGenericShapeBucketLive(reqBuff, liveRaw, livePrep, 0)
	return ok && genericLiveHasDroppedListDynamic(live.Slots)
}

func genericShapeHasDistinctDataAnswers(cands []*models.Mock) bool {
	var first []byte
	for _, c := range cands {
		if c == nil {
			continue
		}
		ans := genericCanonicalAnswerBytesForPause(c)
		if len(ans) == 0 {
			continue
		}
		if first == nil {
			first = ans
			continue
		}
		if !bytes.Equal(first, ans) {
			return true
		}
	}
	return false
}

func is24HexObjectID(s string) bool {
	if len(s) != 24 {
		return false
	}
	hasDigit, hasAlpha := false, false
	for i := 0; i < 24; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasAlpha = true
		default:
			return false
		}
	}
	return hasDigit && hasAlpha
}

func isLikelyRandomJSONStaticToken(s string) bool {
	if len(s) < 12 {
		return false
	}
	if len(s) >= 16 && len(s) <= 64 {
		allHex := true
		hasDigit, hasAlpha := false, false
		for i := 0; i < len(s); i++ {
			c := s[i]
			switch {
			case c >= '0' && c <= '9':
				hasDigit = true
			case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
				hasAlpha = true
			default:
				allHex = false
			}
		}
		if allHex && hasDigit && hasAlpha {
			return true
		}
	}
	return dynamicval.IsHighEntropyOpaqueToken(s)
}

func genericIsValidCalendarYMD(y, m, d int) bool {
	if y < 1970 || y > 2199 || m < 1 || m > 12 || d < 1 || d > 31 {
		return false
	}
	tm := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	return tm.Year() == y && int(tm.Month()) == m && tm.Day() == d
}

func parseASCIIUint(s string) (int, bool) {
	if len(s) == 0 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// genericContainsEmbeddedCalendarDate reports whether s embeds a compact or
// separated calendar date (e.g. "sales_20261228.csv", "20261228101530",
// "sales_2026_12_28.csv", "report-2026-12-28.json"). Such strings change a day
// later and must never be hashed as static list words.
func genericContainsEmbeddedCalendarDate(s string) bool {
	n := len(s)
	if n < 8 {
		return false
	}
	for i := 0; i < n; {
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}
		j := i
		for j < n && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		runLen := j - i
		if runLen >= 8 {
			// Check compact YYYYMMDD (also matches prefix of YYYYMMDDHHMMSS).
			for off := i; off+8 <= j; off++ {
				y, okY := parseASCIIUint(s[off : off+4])
				m, okM := parseASCIIUint(s[off+4 : off+6])
				d, okD := parseASCIIUint(s[off+6 : off+8])
				if okY && okM && okD && genericIsValidCalendarYMD(y, m, d) {
					return true
				}
			}
		} else if runLen == 4 && j+6 <= n {
			sep := s[j]
			if (sep == '-' || sep == '_' || sep == '/' || sep == '.') && s[j+3] == sep {
				if j+6 == n || s[j+6] < '0' || s[j+6] > '9' {
					y, okY := parseASCIIUint(s[i:j])
					m, okM := parseASCIIUint(s[j+1 : j+3])
					d, okD := parseASCIIUint(s[j+4 : j+6])
					if okY && okM && okD && genericIsValidCalendarYMD(y, m, d) {
						return true
					}
				}
			}
		}
		i = j
	}
	return false
}

// encodeSafeStaticListWordDigest encodes the first 48 bits of sha256(sig) as
// three 4-consonant lowercase words (14 chars, zero vowels, zero digits), which
// SafeDifferentBucketKeyWithOptions always classifies as a safe static word.
func encodeSafeStaticListWordDigest(sig string) string {
	const alpha = "bcdfghjklmnpqrst"
	sum := sha256.Sum256([]byte(sig))
	var out [14]byte
	pos := 0
	for i := 0; i < 6; i++ {
		if i == 2 || i == 4 {
			out[pos] = ' '
			pos++
		}
		out[pos] = alpha[sum[i]>>4]
		out[pos+1] = alpha[sum[i]&0x0f]
		pos += 2
	}
	return string(out[:])
}

func canonicalStaticJSONValueSig(fieldName string, v any, depth int, droppedDyn *bool) (string, bool) {
	if depth > 3 {
		return "", false
	}
	switch tv := v.(type) {
	case nil:
		return "null", true
	case bool:
		if tv {
			return "true", true
		}
		return "false", true
	case json.Number:
		t := strings.TrimSpace(tv.String())
		if isGenericEpochDigits(t) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<epoch>", true
		}
		if isGenericUnsafeFieldName(fieldName) || dynamicval.IsMeasuredEqualValue(fieldName, t) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<dyn>", true
		}
		return "", false
	case string:
		t := strings.TrimSpace(tv)
		if t == "" {
			return `""`, true
		}
		if isTDSValueUUIDCandidate(t) || dynamicval.IsUUID(t) || dynamicval.IsUUIDNoDash(t) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<uuid>", true
		}
		if genericContainsEmbeddedUUID(t) {
			return "", false
		}
		if pd := integrations.ParseShapeBucketDate(t, 0); !isGenericEpochDigits(t) && (pd.Kind == 1 || pd.Kind == 2) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<date>", true
		}
		if genericContainsEmbeddedCalendarDate(t) || reqBytesContainDateCandidate([]byte(t)) {
			return "", false
		}
		if is24HexObjectID(t) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<oid>", true
		}
		if isGenericEpochDigits(t) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<epoch>", true
		}
		if isGenericUnsafeFieldName(fieldName) || dynamicval.IsMeasuredEqualValue(fieldName, t) {
			if droppedDyn != nil {
				*droppedDyn = true
			}
			return "<dyn>", true
		}
		if isPlainNumericWord(t) || isLikelyRandomJSONStaticToken(t) || dynamicval.IsWrappedOrBareStructuredID(t) {
			return "", false
		}
		if len(t) > 64 {
			h := sha256.Sum256([]byte(t))
			return "#s:" + hex.EncodeToString(h[:8]), true
		}
		return strconv.Quote(t), true
	case map[string]any:
		if len(tv) > 16 {
			return "", false
		}
		keys := make([]string, 0, len(tv))
		for k := range tv {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		var sb strings.Builder
		sb.WriteByte('{')
		for i, k := range keys {
			sub, ok := canonicalStaticJSONValueSig(k, tv[k], depth+1, droppedDyn)
			if !ok {
				return "", false
			}
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(strconv.Quote(k))
			sb.WriteByte(':')
			sb.WriteString(sub)
		}
		sb.WriteByte('}')
		return sb.String(), true
	case []any:
		if len(tv) > 16 {
			return "", false
		}
		elems := make([]string, len(tv))
		for i, elem := range tv {
			sub, ok := canonicalStaticJSONValueSig(fieldName, elem, depth+1, droppedDyn)
			if !ok {
				return "", false
			}
			elems[i] = sub
		}
		slices.Sort(elems)
		var sb strings.Builder
		sb.WriteByte('[')
		for i, e := range elems {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(e)
		}
		sb.WriteByte(']')
		return sb.String(), true
	default:
		return "", false
	}
}

func canonicalStaticJSONArraySigDetailed(arr []any) (string, bool, bool) {
	droppedDyn := false
	rawSig, ok := canonicalStaticJSONValueSig("", arr, 0, &droppedDyn)
	if !ok {
		return "", false, false
	}
	return encodeSafeStaticListWordDigest("arr:" + rawSig), droppedDyn, true
}

func canonicalStaticJSONArraySig(arr []any) (string, bool) {
	sig, _, ok := canonicalStaticJSONArraySigDetailed(arr)
	return sig, ok
}

func jsonValueContainsArray(v any, depth int) bool {
	if depth > 3 {
		return false
	}
	switch tv := v.(type) {
	case []any:
		return true
	case map[string]any:
		for _, sub := range tv {
			if jsonValueContainsArray(sub, depth+1) {
				return true
			}
		}
	}
	return false
}

func canonicalStaticJSONBlobSig(trimmed string) (string, bool, bool) {
	if len(trimmed) < 2 || len(trimmed) > maxGenericDynamicValBytes {
		return "", false, false
	}
	dec, ok := decodeJSONUseNumber([]byte(trimmed))
	if !ok || !jsonValueContainsArray(dec, 0) {
		return "", false, false
	}
	droppedDyn := false
	rawSig, okSig := canonicalStaticJSONValueSig("", dec, 0, &droppedDyn)
	if !okSig {
		return "", false, false
	}
	return encodeSafeStaticListWordDigest("blob:" + rawSig), droppedDyn, true
}
