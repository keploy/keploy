package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"hash/fnv"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

const (
	genericBodyKeyMinPoolSize = 64
	genericBodyKeyMaxBytes    = 256 << 10
)

var (
	genericBodyKeyStats        integrations.BodyKeyStats
	genericBodyKeyBypassToggle atomic.Bool
)

// GenericBodyKeyStatsSnapshot captures cumulative body-key index counters for
// diagnostics and unit tests.
type GenericBodyKeyStatsSnapshot struct {
	Builds            int64
	CacheHits         int64
	SingleflightWaits int64
	OverCapBuilds     int64
	KeyHits           int64
	KeyMisses         int64
	FallbackCalls     int64
	CandidateLoads    int64
}

// GetGenericBodyKeyStatsSnapshot returns the current cumulative body-key stats.
func GetGenericBodyKeyStatsSnapshot() GenericBodyKeyStatsSnapshot {
	return GenericBodyKeyStatsSnapshot{
		Builds:            genericBodyKeyStats.Builds.Load(),
		CacheHits:         genericBodyKeyStats.CacheHits.Load(),
		SingleflightWaits: genericBodyKeyStats.SingleflightWaits.Load(),
		OverCapBuilds:     genericBodyKeyStats.OverCapBuilds.Load(),
		KeyHits:           genericBodyKeyStats.KeyHits.Load(),
		KeyMisses:         genericBodyKeyStats.KeyMisses.Load(),
		FallbackCalls:     genericBodyKeyStats.FallbackCalls.Load(),
		CandidateLoads:    genericBodyKeyStats.CandidateLoads.Load(),
	}
}

// ResetGenericBodyKeyStats zeroes the package-level body-key counters.
func ResetGenericBodyKeyStats() {
	genericBodyKeyStats.Builds.Store(0)
	genericBodyKeyStats.CacheHits.Store(0)
	genericBodyKeyStats.SingleflightWaits.Store(0)
	genericBodyKeyStats.OverCapBuilds.Store(0)
	genericBodyKeyStats.KeyHits.Store(0)
	genericBodyKeyStats.KeyMisses.Store(0)
	genericBodyKeyStats.FallbackCalls.Store(0)
	genericBodyKeyStats.CandidateLoads.Store(0)
}

type genericBodyKeyParts struct {
	primaryKey   [16]byte
	coarseKey    [16]byte
	hasCoarse    bool
	templateHash [32]byte
	rawHash      uint64
}

var genericBodyKeyJSONOpts = integrations.BodyKeyJSONOpts{
	MaxBodyBytes: genericBodyKeyMaxBytes,
	IsDynamicKey: isGenericBodyKeyDynamicField,
}

func isGenericBodyKeyDynamicField(k string) bool {
	if k == "" {
		return false
	}
	if dynamicval.IsMeasuredEqualValue(k, "1") {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(k))
	switch low {
	case "request_id", "requestid", "req_id", "reqid",
		"request_ids", "requestids", "req_ids", "reqids",
		"correlation_id", "correlationid", "trace_id", "traceid",
		"span_id", "spanid", "x-request-id", "x-correlation-id",
		"timestamp", "ts", "created_at", "updated_at", "sent_at",
		"nonce", "idempotency_key", "idempotencykey":
		return true
	}
	return false
}

func isGenericTDSPacketTypeByte(b byte) bool {
	switch b {
	case 0x01, 0x03, 0x10, 0x11, 0x12:
		return true
	}
	return false
}

func genericBodyKeyRawHash(raw []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(raw)
	return h.Sum64()
}

func isGenericPrintableText(raw []byte) bool {
	if len(raw) == 0 || !utf8.Valid(raw) {
		return false
	}
	for _, b := range raw {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
		if b == 0x7f {
			return false
		}
	}
	return true
}

func splitGenericKVToken(tok string) (key, val string, ok bool) {
	sep := strings.IndexByte(tok, '=')
	if sep <= 0 || sep >= len(tok)-1 {
		return "", "", false
	}
	k := tok[:sep]
	for i := 0; i < len(k); i++ {
		c := k[i]
		isIdent := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.'
		if !isIdent {
			return "", "", false
		}
	}
	return k, tok[sep+1:], true
}

func writeGenericTextTokens(
	hp, hc, dwH hash.Hash,
	text []byte,
	nonOpaque *int,
) {
	fields := bytes.Fields(text)
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(fields)))
	_, _ = hp.Write(lenBuf[:])
	_, _ = hc.Write(lenBuf[:])
	for _, f := range fields {
		tok := string(f)
		if k, v, okKV := splitGenericKVToken(tok); okKV {
			_, _ = hp.Write([]byte{'K'})
			_, _ = hp.Write([]byte(k))
			_, _ = hp.Write([]byte{0})
			_, _ = hc.Write([]byte{'K'})
			_, _ = hc.Write([]byte(k))
			_, _ = hc.Write([]byte{0})
			if isGenericBodyKeyDynamicField(k) {
				_, _ = hp.Write([]byte{'X', 0})
				_, _ = hc.Write([]byte{'X', 0})
				continue
			}
			integrations.WriteCanonicalBodyKeyScalar(hp, dwH, k, v, false, nonOpaque, genericBodyKeyJSONOpts)
			integrations.WriteCanonicalBodyKeyScalar(hc, nil, k, v, true, nil, genericBodyKeyJSONOpts)
			continue
		}
		integrations.WriteCanonicalBodyKeyScalar(hp, dwH, "", tok, false, nonOpaque, genericBodyKeyJSONOpts)
		integrations.WriteCanonicalBodyKeyScalar(hc, nil, "", tok, true, nil, genericBodyKeyJSONOpts)
	}
}

func findGenericEmbeddedJSONSpan(trimmed []byte) (start, end int, ok bool) {
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c != '{' && c != '[' {
			continue
		}
		if i > 0 {
			prev := trimmed[i-1]
			if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' && prev != ':' && prev != '=' {
				continue
			}
		}
		closeCh := byte('}')
		if c == '[' {
			closeCh = ']'
		}
		last := bytes.LastIndexByte(trimmed[i:], closeCh)
		if last <= 0 {
			continue
		}
		return i, i + last, true
	}
	return 0, 0, false
}

func extractGenericBodyKeyParts(raw []byte) (genericBodyKeyParts, bool) {
	if len(raw) == 0 || len(raw) > genericBodyKeyMaxBytes {
		return genericBodyKeyParts{}, false
	}

	// 1. SQL Server TDS packet (SQLBatch, RPC, Login7, SSPI, Prelogin).
	if len(raw) >= 8 && isGenericTDSPacketTypeByte(raw[0]) && isCompleteTDSFramedRequest([][]byte{raw}) {
		hp := sha256.New()
		hc := sha256.New()
		dwH := sha256.New()
		_, _ = hp.Write([]byte{'T', raw[0], 0})
		_, _ = hc.Write([]byte{'T', raw[0], 0})
		nonOpaque := 0

		tgt, hasTgt := extractOutsideTarget(raw)
		tmpl := extractOutsideReadSQLTemplateMaskedComparedNumbers(raw)
		slots := extractOutsideReadFilterSlots(raw)
		if hasTgt || tmpl != "" || len(slots) > 0 {
			if hasTgt {
				_, _ = hp.Write([]byte(tgt.kind))
				_, _ = hp.Write([]byte{0})
				_, _ = hp.Write([]byte(tgt.verb))
				_, _ = hp.Write([]byte{0})
				for _, tb := range tgt.targets {
					_, _ = hp.Write([]byte(tb))
					_, _ = hp.Write([]byte{0})
				}
				_, _ = hc.Write([]byte(tgt.kind))
				_, _ = hc.Write([]byte{0})
				_, _ = hc.Write([]byte(tgt.verb))
				_, _ = hc.Write([]byte{0})
				for _, tb := range tgt.targets {
					_, _ = hc.Write([]byte(tb))
					_, _ = hc.Write([]byte{0})
				}
			}
			_, _ = hp.Write([]byte(tmpl))
			_, _ = hp.Write([]byte{0})
			_, _ = hc.Write([]byte(tmpl))
			_, _ = hc.Write([]byte{0})
			var lenBuf [4]byte
			binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(slots)))
			_, _ = hp.Write(lenBuf[:])
			_, _ = hc.Write(lenBuf[:])
			for _, sl := range slots {
				fieldKey := sl.field
				if fieldKey == "" {
					fieldKey = sl.key
				}
				_, _ = hp.Write([]byte(fieldKey))
				_, _ = hp.Write([]byte{0})
				_, _ = hc.Write([]byte(fieldKey))
				_, _ = hc.Write([]byte{0})
				trimmed := strings.TrimSpace(sl.val)
				if isGenericBodyKeyDynamicField(fieldKey) {
					_, _ = hp.Write([]byte{'X', 0})
					_, _ = hc.Write([]byte{'X', 0})
					continue
				}
				if len(trimmed) >= 2 && (trimmed[0] == '{' || trimmed[0] == '[') {
					jRes := integrations.ComputeCanonicalJSONBodyKey([]byte(fieldKey), normalizeGenericDynamicRequestIDListJSON([]byte(trimmed)), genericBodyKeyJSONOpts)
					if jRes.OK {
						_, _ = hp.Write([]byte{'J'})
						_, _ = hp.Write(jRes.PrimaryKey[:])
						_, _ = hc.Write([]byte{'J'})
						_, _ = hc.Write(jRes.CoarseKey[:])
						_, _ = dwH.Write(jRes.DateWeekdayHash[:])
						nonOpaque += jRes.NonOpaqueIDCount
						continue
					}
				}
				integrations.WriteCanonicalBodyKeyScalar(hp, dwH, fieldKey, trimmed, false, &nonOpaque, genericBodyKeyJSONOpts)
				integrations.WriteCanonicalBodyKeyScalar(hc, nil, fieldKey, trimmed, true, nil, genericBodyKeyJSONOpts)
			}
		} else {
			// Handshake / login / non-SQL TDS frame.
			_, _ = hp.Write([]byte("tds_hdr"))
			_, _ = hc.Write([]byte("tds_hdr"))
		}

		var out genericBodyKeyParts
		var pSum, cSum [32]byte
		hp.Sum(pSum[:0])
		hc.Sum(cSum[:0])
		copy(out.primaryKey[:], pSum[:16])
		copy(out.coarseKey[:], cSum[:16])
		out.hasCoarse = nonOpaque > 0 && out.coarseKey != out.primaryKey
		dwH.Sum(out.templateHash[:0])
		out.rawHash = genericBodyKeyRawHash(raw)
		return out, true
	}

	// 2. Printable text / JSON Generic payload.
	if !isGenericPrintableText(raw) {
		return genericBodyKeyParts{}, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return genericBodyKeyParts{}, false
	}

	hp := sha256.New()
	hc := sha256.New()
	dwH := sha256.New()
	nonOpaque := 0

	if jStart, jEnd, okSpan := findGenericEmbeddedJSONSpan(trimmed); okSpan {
		jBytes := trimmed[jStart : jEnd+1]
		jRes := integrations.ComputeCanonicalJSONBodyKey(nil, normalizeGenericDynamicRequestIDListJSON(jBytes), genericBodyKeyJSONOpts)
		if jRes.OK {
			_, _ = hp.Write([]byte("GJ:"))
			_, _ = hc.Write([]byte("GJ:"))
			if jStart > 0 {
				writeGenericTextTokens(hp, hc, dwH, trimmed[:jStart], &nonOpaque)
			}
			_, _ = hp.Write([]byte{'J'})
			_, _ = hp.Write(jRes.PrimaryKey[:])
			_, _ = hc.Write([]byte{'J'})
			_, _ = hc.Write(jRes.CoarseKey[:])
			_, _ = dwH.Write(jRes.DateWeekdayHash[:])
			nonOpaque += jRes.NonOpaqueIDCount
			if jEnd+1 < len(trimmed) {
				_, _ = hp.Write([]byte{'|'})
				_, _ = hc.Write([]byte{'|'})
				writeGenericTextTokens(hp, hc, dwH, trimmed[jEnd+1:], &nonOpaque)
			}
			var out genericBodyKeyParts
			var pSum, cSum [32]byte
			hp.Sum(pSum[:0])
			hc.Sum(cSum[:0])
			copy(out.primaryKey[:], pSum[:16])
			copy(out.coarseKey[:], cSum[:16])
			out.hasCoarse = nonOpaque > 0 && out.coarseKey != out.primaryKey
			dwH.Sum(out.templateHash[:0])
			out.rawHash = genericBodyKeyRawHash(raw)
			return out, true
		}
	}

	_, _ = hp.Write([]byte("GT:"))
	_, _ = hc.Write([]byte("GT:"))
	writeGenericTextTokens(hp, hc, dwH, trimmed, &nonOpaque)
	var out genericBodyKeyParts
	var pSum, cSum [32]byte
	hp.Sum(pSum[:0])
	hc.Sum(cSum[:0])
	copy(out.primaryKey[:], pSum[:16])
	copy(out.coarseKey[:], cSum[:16])
	out.hasCoarse = nonOpaque > 0 && out.coarseKey != out.primaryKey
	dwH.Sum(out.templateHash[:0])
	out.rawHash = genericBodyKeyRawHash(raw)
	return out, true
}

const genericReqMaskMemoCap = 65536

var (
	genericReqMaskMemoMu sync.RWMutex
	genericReqMaskMemo   = make(map[[16]byte]bool, 256)
)

func makeGenericReqMaskMemoKey(m *models.Mock) ([16]byte, bool) {
	if m == nil || m.Name == "" {
		return [16]byte{}, false
	}
	h := sha256.New()
	var lenBuf [8]byte
	writeChunk := func(s string) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeChunk(m.Name)
	if m.HasSpilledResponse() {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	if md := m.Spec.Metadata; md != nil {
		writeChunk(md[mocknoise.PIIMetadataKey])
		writeChunk(md[mocknoise.PIIFieldsMetadataKey])
		writeChunk(md[mocknoise.PIINoiseMetadataKey])
		writeChunk(md["keployPIIUnmasked"])
		writeChunk(md[mocknoise.RedactionMetadataKey])
	}
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(m.Noise)))
	_, _ = h.Write(lenBuf[:])
	for _, pat := range m.Noise {
		writeChunk(pat)
	}
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(m.Spec.GenericRequests)))
	_, _ = h.Write(lenBuf[:])
	for _, p := range m.Spec.GenericRequests {
		for _, msg := range p.Message {
			writeChunk(msg.Type)
			writeChunk(msg.Data)
		}
	}
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(m.Spec.GenericResponses)))
	_, _ = h.Write(lenBuf[:])
	for _, p := range m.Spec.GenericResponses {
		for _, msg := range p.Message {
			writeChunk(msg.Type)
			writeChunk(msg.Data)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	var out [16]byte
	copy(out[:], sum[:16])
	return out, true
}

// genericMockHasRequestMask reports whether m carries a request-side mask or
// noise rule, delegating to mocknoise.HasMaskedRequestValues and also checking
// decoded binary MS-TDS RPC parameter values when m.Noise is non-empty (so a
// binary int/bigint RPC parameter matched by m.Noise stays treated as masked
// while response-only masks remain false). Results for masked/noised recordings
// are memoized per recording key with bounded memory and zero Mock retention.
func genericMockHasRequestMask(m *models.Mock) bool {
	if m == nil || !mocknoise.HasMaskedValues(m) {
		return false
	}
	if mocknoise.HasMaskedRequestValues(m) {
		return true
	}
	if len(m.Spec.Metadata) > 0 &&
		strings.TrimSpace(m.Spec.Metadata[models.PIIFieldsMetadataKey]) != "" &&
		strings.TrimSpace(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey]) == "" {
		return true
	}
	if len(m.Noise) == 0 || len(m.Spec.GenericRequests) == 0 {
		return false
	}
	key, canCache := makeGenericReqMaskMemoKey(m)
	if canCache {
		genericReqMaskMemoMu.RLock()
		v, ok := genericReqMaskMemo[key]
		genericReqMaskMemoMu.RUnlock()
		if ok {
			return v
		}
	}
	res := computeGenericMockHasRequestMask(m)
	if canCache {
		genericReqMaskMemoMu.Lock()
		if len(genericReqMaskMemo) >= genericReqMaskMemoCap {
			clear(genericReqMaskMemo)
		}
		genericReqMaskMemo[key] = res
		genericReqMaskMemoMu.Unlock()
	}
	return res
}

func computeGenericMockHasRequestMask(m *models.Mock) bool {
	if mocknoise.HasMaskedRequestValues(m) {
		return true
	}
	// Non-HTTP protocols (Generic/TDS) never set HTTP/1.1 side-scoped
	// "response." entries in keployPIIFields: without keployPIINoise proof,
	// any non-empty keployPIIFields (including "email: response.email", even
	// when m.Noise carries a response secret) may name a masked request field
	// such as {"response":{"email":...}}.
	if len(m.Spec.Metadata) > 0 &&
		strings.TrimSpace(m.Spec.Metadata[models.PIIFieldsMetadataKey]) != "" &&
		strings.TrimSpace(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey]) == "" {
		return true
	}
	if len(m.Noise) == 0 || len(m.Spec.GenericRequests) == 0 {
		return false
	}
	raw, ok := mockRecordedRawBounded(m)
	if !ok || len(raw) < 8 || raw[0] != 0x03 {
		return false
	}
	info := buildPreparedTDSInfo(raw)
	if info == nil || !info.rpcOK || len(info.rpc.params) == 0 {
		return false
	}
	nc := util.NewNoiseChecker(m.Noise)
	for _, p := range info.rpc.params {
		if p.val != "" && (nc.IsNoisy(p.val) || nc.IsNoisyWithin(p.val)) {
			return true
		}
	}
	return false
}

func extractGenericMockBodyKey(m *models.Mock, coarseAsPrimary bool) integrations.BodyKeyExtracted {
	if m == nil || m.Name == "" || len(m.Spec.GenericRequests) == 0 {
		return integrations.BodyKeyExtracted{Skip: true}
	}
	var recUnix int64
	if !m.Spec.ReqTimestampMock.IsZero() {
		recUnix = m.Spec.ReqTimestampMock.UnixNano()
	}
	if genericMockHasRequestMask(m) {
		if len(m.Noise) > 0 && len(m.Spec.Metadata) > 0 &&
			strings.TrimSpace(m.Spec.Metadata[mocknoise.PIINoiseMetadataKey]) != "" &&
			mocknoise.HasMaskedRequestValues(m) {
			return integrations.BodyKeyExtracted{
				Marked:  true,
				RecUnix: recUnix,
			}
		}
		// If per-place extraction proves zero request slots are masked (e.g.
		// answer-only keployPIIFields), keep the recording indexed normally in
		// BodyKeyIndex instead of flagging Marked:true. Plain unmasked
		// recordings never enter this branch.
		_, ext, parsed := extractGenericShapeBucketMockWithShape(m)
		if !parsed || ext.Undecided || genericExtractedHasUnsafeSlot(ext) {
			return integrations.BodyKeyExtracted{
				Marked:  true,
				RecUnix: recUnix,
			}
		}
	}
	raw, ok := mockRecordedRawBounded(m)
	if !ok || len(raw) == 0 {
		return integrations.BodyKeyExtracted{
			Unindexed: true,
			RecUnix:   recUnix,
		}
	}
	parts, okParts := extractGenericBodyKeyParts(raw)
	if !okParts {
		return integrations.BodyKeyExtracted{
			Unindexed: true,
			RecUnix:   recUnix,
		}
	}
	primary := parts.primaryKey
	if coarseAsPrimary {
		primary = parts.coarseKey
	}
	return integrations.BodyKeyExtracted{
		PrimaryKey:      primary,
		HasCoarseKey:    !coarseAsPrimary && parts.hasCoarse,
		CoarseKey:       parts.coarseKey,
		RawHash:         parts.rawHash,
		HasTemplateHash: true,
		TemplateHash:    parts.templateHash,
		RecUnix:         recUnix,
	}
}

func appendUniqueBodyKeyPositions(dst []uint32, seen map[uint32]struct{}, src []uint32, limit int) []uint32 {
	for _, pos := range src {
		if len(dst) >= limit {
			break
		}
		if _, dup := seen[pos]; dup {
			continue
		}
		seen[pos] = struct{}{}
		dst = append(dst, pos)
	}
	return dst
}

func isGenericComparableMockDb(db integrations.MockMemDb) bool {
	if db == nil {
		return false
	}
	t := reflect.TypeOf(db)
	return t != nil && t.Comparable()
}

func loadGenericBodyKeyPoolIndex(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	viewTag string,
	routeKey string,
	coarseAsPrimary bool,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
) (*integrations.BodyKeyIndex, bool) {
	if !isGenericComparableMockDb(db) {
		return nil, false
	}
	cfg := integrations.BodyKeyConfig{
		Kind:     models.GENERIC,
		ViewTag:  viewTag,
		RouteKey: routeKey,
		Stream:   stream,
		Extract: func(m *models.Mock) integrations.BodyKeyExtracted {
			return extractGenericMockBodyKey(m, coarseAsPrimary)
		},
		Stats:  &genericBodyKeyStats,
		Logger: logger,
	}
	idx, ok, err := integrations.LoadBodyKeyIndex(ctx, db, cfg)
	if err != nil || !ok || idx == nil {
		return nil, false
	}
	return idx, true
}

func makeGenericBodyKeyUsedNameFn(
	db integrations.MockMemDb,
	cache *genericOutsideCache,
	isUsed func(*models.Mock) bool,
	lookupMock func(name string) *models.Mock,
) func(string) bool {
	var servedCache *genericOutsideCache
	var servedEpoch uint64
	hasServedNames := false
	if db != nil {
		if kept, ok := integrations.Keep(genericKeepDB(db), genericOutsideCacheSlot{}, func() any {
			return &genericOutsideCache{}
		}); ok {
			if c, okC := kept.(*genericOutsideCache); okC && c != nil {
				ep := outsideNoticeEpoch(db)
				c.mu.Lock()
				if (c.stagingEpoch == 0 || ep == c.stagingEpoch) && len(c.servedNames) > 0 {
					servedCache = c
					servedEpoch = ep
					hasServedNames = true
				}
				c.mu.Unlock()
			}
		}
	}
	cacheActive := false
	if cache != nil {
		cache.mu.Lock()
		cacheActive = len(cache.used) > 0 || len(cache.deleted) > 0
		cache.mu.Unlock()
	}
	var poolUsedChecker integrations.OutsidePoolUsedChecker
	var recUsedChecker integrations.RecordingUsedChecker
	var sgChecker integrations.StagingGenerations
	var spentChecker integrations.SpentReader
	if db != nil {
		poolUsedChecker, _ = db.(integrations.OutsidePoolUsedChecker)
		recUsedChecker, _ = db.(integrations.RecordingUsedChecker)
		sgChecker, _ = db.(integrations.StagingGenerations)
		spentChecker, _ = db.(integrations.SpentReader)
	}
	return func(name string) bool {
		if name == "" {
			return false
		}
		if cacheActive && (cache.isUsed(name) || cache.isDeleted(name)) {
			return true
		}
		if poolUsedChecker != nil && poolUsedChecker.IsOutsidePoolUsed(name) {
			return true
		}
		if hasServedNames {
			key := outsideServedKey(db, name)
			servedCache.mu.Lock()
			seen := (servedCache.stagingEpoch == 0 || servedEpoch == servedCache.stagingEpoch) && func() bool {
				_, ok := servedCache.servedNames[key]
				return ok
			}()
			servedCache.mu.Unlock()
			if seen {
				return true
			}
		}
		if recUsedChecker != nil {
			probe := models.Mock{Name: name}
			if recUsedChecker.IsRecordingUsed(&probe) {
				return true
			}
		} else if sgChecker != nil {
			if sgChecker.MockSpent(name) {
				return true
			}
		} else if spentChecker != nil {
			probe := models.Mock{Name: name}
			if spentChecker.Spent(&probe) {
				return true
			}
		}
		if isUsed != nil && lookupMock != nil {
			if m := lookupMock(name); m != nil && isUsed(m) {
				return true
			}
		}
		return false
	}
}

func lookupGenericBodyKeyCandidates(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	viewTag string,
	reqBuff [][]byte,
	stream func(ctx context.Context, visit func(m *models.Mock) bool) error,
	hydrate func(name string) (*models.Mock, error),
	presentPauseFirst bool,
	isWrite bool,
	cache *genericOutsideCache,
	isUsed func(*models.Mock) bool,
	lookupMock func(name string) *models.Mock,
) ([]*models.Mock, bool) {
	if genericBodyKeyBypassToggle.Load() || shapeBucketFastPathBypassed() || db == nil || len(reqBuff) == 0 {
		return nil, false
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > genericBodyKeyMaxBytes {
		return nil, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	parts, okParts := extractGenericBodyKeyParts(liveRaw)
	if !okParts {
		return nil, false
	}

	idx, okIdx := loadGenericBodyKeyPoolIndex(ctx, logger, db, viewTag, "primary", false, stream)
	if !okIdx {
		return nil, false
	}

	usedNameFn := makeGenericBodyKeyUsedNameFn(db, cache, isUsed, lookupMock)

	q := integrations.BodyKeyQuery{
		PrimaryKey:  parts.primaryKey,
		HasRawHash:  true,
		RawHash:     parts.rawHash,
		AllowCoarse: parts.hasCoarse,
		CoarseKey:   parts.coarseKey,
	}
	res := idx.Lookup(q, usedNameFn, &genericBodyKeyStats, logger)
	if res.Fallback || (!res.HitPrimary && !res.HasCoarsePos) {
		return nil, false
	}

	const maxLimit = integrations.MaxBodyKeyLoadLimit
	if len(res.MarkedPositions) >= maxLimit && (!res.HitPrimary || len(res.ExactCandidatePositions)+len(res.CandidatePositions)+len(res.MarkedPositions) > maxLimit) {
		return nil, false
	}
	seen := make(map[uint32]struct{}, maxLimit)
	positions := make([]uint32, 0, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.ExactCandidatePositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.CandidatePositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.UnindexedPositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.MarkedPositions, maxLimit)

	// When PrimaryKey missed on a live call carrying a new UUID/non-opaque ID
	// and CoarseKey exists in the index, query the coarse-keyed BodyKeyIndex
	// so per-(pauseIdx, date) representatives are returned in
	// present-pause-first order (<=64 loads).
	var coarseMocks []*models.Mock
	if !res.HitPrimary && res.HasCoarsePos {
		cIdx, okCoarse := loadGenericBodyKeyPoolIndex(ctx, logger, db, viewTag, "coarse", true, stream)
		if okCoarse {
			cRes := cIdx.Lookup(integrations.BodyKeyQuery{
				PrimaryKey: parts.coarseKey,
			}, usedNameFn, &genericBodyKeyStats, logger)
			if cRes.Fallback {
				return nil, false
			}
			cSeen := make(map[uint32]struct{}, maxLimit)
			cPos := make([]uint32, 0, maxLimit)
			cPos = appendUniqueBodyKeyPositions(cPos, cSeen, cRes.CandidatePositions, maxLimit)
			if !isWrite && len(cPos) > 1 {
				return nil, false
			}
			if len(cPos) > 0 {
				var truncated bool
				var err error
				coarseMocks, truncated, err = integrations.LoadBodyKeyCandidates(ctx, db, cIdx, cPos, integrations.BodyKeyLoadOpts{
					Limit:             maxLimit,
					PresentPauseFirst: presentPauseFirst,
					Hydrate:           hydrate,
					Stats:             &genericBodyKeyStats,
				})
				if err != nil || truncated {
					return nil, false
				}
			}
		} else {
			positions = appendUniqueBodyKeyPositions(positions, seen, []uint32{res.CoarseEarliestPos}, maxLimit)
		}
	}

	var primaryMocks []*models.Mock
	if len(positions) > 0 {
		var truncated bool
		var err error
		primaryMocks, truncated, err = integrations.LoadBodyKeyCandidates(ctx, db, idx, positions, integrations.BodyKeyLoadOpts{
			Limit:             maxLimit,
			PresentPauseFirst: presentPauseFirst,
			Hydrate:           hydrate,
			Stats:             &genericBodyKeyStats,
		})
		if err != nil || truncated {
			return nil, false
		}
	}

	var out []*models.Mock
	if len(coarseMocks) == 0 {
		out = primaryMocks
	} else if len(primaryMocks) == 0 {
		out = coarseMocks
	} else {
		out = make([]*models.Mock, 0, len(primaryMocks)+len(coarseMocks))
		usedPtr := make(map[*models.Mock]struct{}, len(primaryMocks)+len(coarseMocks))
		for _, m := range primaryMocks {
			if m == nil {
				continue
			}
			if _, dup := usedPtr[m]; !dup {
				usedPtr[m] = struct{}{}
				out = append(out, m)
			}
		}
		for _, m := range coarseMocks {
			if m == nil || len(out) >= maxLimit {
				break
			}
			if _, dup := usedPtr[m]; !dup {
				usedPtr[m] = struct{}{}
				out = append(out, m)
			}
		}
	}

	// For consuming writes, if every narrowed representative is already spent
	// while the bucket was larger than the cap, fall back so consuming writes
	// never starve after the representative slice is exhausted.
	if isWrite && isUsed != nil && len(out) > 0 && (!res.HitPrimary || res.BucketCount > maxLimit) {
		anyUnused := false
		for _, m := range out {
			if m != nil && !isUsed(m) {
				anyUnused = true
				break
			}
		}
		if !anyUnused {
			return nil, false
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func narrowGenericCandidatesByBodyKey(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	viewTag string,
	pool []*models.Mock,
	reqBuff [][]byte,
	isWrite bool,
	isUsed func(*models.Mock) bool,
) ([]*models.Mock, bool) {
	if len(pool) <= genericBodyKeyMinPoolSize || db == nil {
		return pool, false
	}
	var byName map[string]int
	getByName := func() map[string]int {
		if byName != nil {
			return byName
		}
		if echoSt, echoEp, _, _ := getGenericDynamicEcho(db); echoSt != nil {
			byName = echoSt.getOrBuildPoolNameMap(db, echoEp, pool)
		}
		if byName == nil {
			byName = make(map[string]int, len(pool))
			for i, m := range pool {
				if m != nil && m.Name != "" {
					if _, exists := byName[m.Name]; !exists {
						byName[m.Name] = i
					}
				}
			}
		}
		return byName
	}
	stream := func(sctx context.Context, visit func(m *models.Mock) bool) error {
		for _, m := range pool {
			if sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil {
				continue
			}
			if !visit(m) {
				break
			}
		}
		return nil
	}
	lookupMock := func(name string) *models.Mock {
		bn := getByName()
		if idx, ok := bn[name]; ok && idx >= 0 && idx < len(pool) {
			return pool[idx]
		}
		return nil
	}
	hydrate := func(name string) (*models.Mock, error) {
		return lookupMock(name), nil
	}
	cands, ok := lookupGenericBodyKeyCandidates(ctx, logger, db, viewTag, reqBuff, stream, hydrate, true, isWrite, nil, isUsed, lookupMock)
	if !ok {
		return pool, false
	}
	return cands, true
}

func narrowGenericOutsideSnapByBodyKey(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	viewTag string,
	snap *genericOutsideSnapshot,
	reqBuff [][]byte,
	refused map[any]struct{},
	cache *genericOutsideCache,
	appStartCutoff time.Time,
	skipOwned bool,
	isWrite bool,
	isUsed func(*models.Mock) bool,
) ([]*models.Mock, bool) {
	if snap == nil || db == nil || len(snap.unfiltered)+len(snap.filtered) <= genericBodyKeyMinPoolSize {
		return nil, false
	}
	byName := snap.getPoolByName()
	stream := func(sctx context.Context, visit func(m *models.Mock) bool) error {
		for _, m := range snap.unfiltered {
			if sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil {
				continue
			}
			if !visit(m) {
				return nil
			}
		}
		for _, m := range snap.filtered {
			if sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil {
				continue
			}
			if !visit(m) {
				return nil
			}
		}
		return nil
	}
	hydrate := func(name string) (*models.Mock, error) {
		m := byName[name]
		if m == nil {
			return nil, nil
		}
		if len(refused) > 0 && isRefusedMock(refused, m) {
			return nil, nil
		}
		if cache != nil && cache.isDeleted(m.Name) {
			return nil, nil
		}
		if !appStartCutoff.IsZero() && !isBeforeAppStartCutoff(m, appStartCutoff) {
			return nil, nil
		}
		if skipOwned && !genericBeforeFirstTest(db) && snap.isOwnedByTest(db, m) {
			return nil, nil
		}
		return m, nil
	}
	return lookupGenericBodyKeyCandidates(ctx, logger, db, viewTag, reqBuff, stream, hydrate, true, isWrite, cache, nil, nil)
}

// tryGenericBodyKeyPrimaryReadCandidates performs a primary-key-only lookup
// (business fields preserved, per-call request_id/dates/measured stripped) for
// read pools. Returns (cands, true, false) when the primary key hit and
// hydrated <=64 candidates without truncation so callers can evaluate them
// directly in O(1). Returns (nil, false, true) when the complete index (zero
// fallback, zero unindexed, zero marked) proved no primary or coarse match.
func tryGenericBodyKeyPrimaryReadCandidates(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	viewTag string,
	pool []*models.Mock,
	reqBuff [][]byte,
	cache *genericOutsideCache,
	isUsed func(*models.Mock) bool,
) (cands []*models.Mock, hitPrimary bool, provedMiss bool) {
	if genericBodyKeyBypassToggle.Load() || shapeBucketFastPathBypassed() || db == nil || len(pool) == 0 || len(reqBuff) == 0 {
		return nil, false, false
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > genericBodyKeyMaxBytes {
		return nil, false, false
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	parts, okParts := extractGenericBodyKeyParts(liveRaw)
	if !okParts {
		return nil, false, false
	}

	var byName map[string]int
	getByName := func() map[string]int {
		if byName != nil {
			return byName
		}
		if echoSt, echoEp, _, _ := getGenericDynamicEcho(db); echoSt != nil {
			byName = echoSt.getOrBuildPoolNameMap(db, echoEp, pool)
		}
		if byName == nil {
			byName = make(map[string]int, len(pool))
			for i, m := range pool {
				if m != nil && m.Name != "" {
					if _, exists := byName[m.Name]; !exists {
						byName[m.Name] = i
					}
				}
			}
		}
		return byName
	}
	stream := func(sctx context.Context, visit func(m *models.Mock) bool) error {
		for _, m := range pool {
			if sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil {
				continue
			}
			if !visit(m) {
				break
			}
		}
		return nil
	}
	lookupMock := func(name string) *models.Mock {
		bn := getByName()
		if idx, ok := bn[name]; ok && idx >= 0 && idx < len(pool) {
			return pool[idx]
		}
		return nil
	}
	idx, okIdx := loadGenericBodyKeyPoolIndex(ctx, logger, db, viewTag, "primary", false, stream)
	if !okIdx {
		return nil, false, false
	}
	usedNameFn := makeGenericBodyKeyUsedNameFn(db, cache, isUsed, lookupMock)
	res := idx.Lookup(integrations.BodyKeyQuery{
		PrimaryKey:  parts.primaryKey,
		HasRawHash:  true,
		RawHash:     parts.rawHash,
		AllowCoarse: parts.hasCoarse,
		CoarseKey:   parts.coarseKey,
	}, usedNameFn, &genericBodyKeyStats, logger)
	if res.Fallback || !res.HitPrimary {
		if !res.Fallback && !res.HitPrimary && res.HasCoarsePos &&
			len(res.ExactCandidatePositions) == 0 && len(res.CandidatePositions) == 0 &&
			len(res.MarkedPositions) == 0 && len(res.UnindexedPositions) == 0 {
			return nil, false, true
		}
		return nil, false, false
	}
	const maxLimit = integrations.MaxBodyKeyLoadLimit
	if len(res.MarkedPositions) >= maxLimit && (!res.HitPrimary || len(res.ExactCandidatePositions)+len(res.CandidatePositions)+len(res.MarkedPositions) > maxLimit) {
		return nil, false, false
	}
	seen := make(map[uint32]struct{}, maxLimit)
	positions := make([]uint32, 0, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.ExactCandidatePositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.CandidatePositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.UnindexedPositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.MarkedPositions, maxLimit)
	directByName := make(map[string]*models.Mock, len(positions))
	for _, pos := range positions {
		name := idx.RecName(pos)
		if name == "" {
			continue
		}
		if int(pos) < len(pool) && pool[pos] != nil && pool[pos].Name == name {
			directByName[name] = pool[pos]
		}
	}
	hydrate := func(name string) (*models.Mock, error) {
		if m, ok := directByName[name]; ok {
			return m, nil
		}
		return lookupMock(name), nil
	}
	loaded, truncated, err := integrations.LoadBodyKeyCandidates(ctx, db, idx, positions, integrations.BodyKeyLoadOpts{
		Limit:             maxLimit,
		PresentPauseFirst: true,
		Hydrate:           hydrate,
		Stats:             &genericBodyKeyStats,
	})
	if err != nil || truncated {
		return nil, false, false
	}
	return loaded, true, false
}

func genericTDSListUUIDsCanFastRefuse(mockDb integrations.MockMemDb, liveRaw []byte, baseOpts dynamicval.Options, appMade *genericShapeAppMadeInfo) bool {
	if baseOpts.IsInboundPair != nil && baseOpts.LookupInboundRecHashes == nil {
		return false
	}
	listUUIDs := genericLiveJSONListUUIDsWithAppMade(liveRaw, appMade)
	if len(listUUIDs) == 0 {
		return false
	}
	echo, _, scopeKey, hasScope := getGenericDynamicEcho(mockDb)
	hasUnknown := false
	for _, u := range listUUIDs {
		if baseOpts.LookupInboundRecHashes != nil && len(baseOpts.LookupInboundRecHashes(u)) > 0 {
			return false
		}
		if echo != nil && echo.hasBoundLiveVal(scopeKey, hasScope, u) {
			return false
		}
		if baseOpts.IsKnownRecordedValue == nil || !baseOpts.IsKnownRecordedValue(u) {
			hasUnknown = true
		}
	}
	return hasUnknown
}

// loadGenericAllRecordedBodyKeyIndex builds or reuses ONE shared
// RecordedSet-wide BodyKeyIndex over all GENERIC recordings (reads + writes,
// TDS + non-TDS, built once per RecordedSetGen via LoadBodyKeyIndex
// singleflight using request-only scans).
func loadGenericAllRecordedBodyKeyIndex(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
) (*integrations.BodyKeyIndex, integrations.MockMemDb, bool) {
	if db == nil {
		return nil, nil, false
	}
	root := unwrapGenericRootDB(db)
	if root == nil {
		root = db
	}
	beforeFirst := genericBeforeFirstTest(db)
	stream := func(sctx context.Context, visit func(m *models.Mock) bool) error {
		seen := make(map[string]struct{}, 64)
		handle := func(name string, load func() (*models.Mock, error)) bool {
			if sctx != nil && sctx.Err() != nil {
				return false
			}
			if name != "" {
				if _, dup := seen[name]; dup {
					return true
				}
				seen[name] = struct{}{}
			}
			m, err := load()
			if err != nil || m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				return true
			}
			return visit(m)
		}
		if whole, err := integrations.RangeRecordedSetRequestsOnly(root, models.GENERIC, handle); err == nil && whole {
			return nil
		}
		if !beforeFirst {
			if whole, err := integrations.RangeAllRecordedSetRequestsOnly(root, handle); err == nil && whole {
				return nil
			}
		}
		return nil
	}
	idx, okIdx := loadGenericBodyKeyPoolIndex(ctx, logger, db, "all_rec_generic", "primary", false, stream)
	if !okIdx || idx.NumRecs() == 0 {
		return nil, root, false
	}
	return idx, root, true
}

func makeGenericAllRecordedHydrator(
	db integrations.MockMemDb,
	root integrations.MockMemDb,
	beforeFirst bool,
	ramPool []*models.Mock,
) func(name string) (*models.Mock, error) {
	var ramNameIdx map[string]int
	if len(ramPool) >= 64 {
		if echo, echoEp, _, _ := getGenericDynamicEcho(db); echo != nil {
			ramNameIdx = echo.getOrBuildPoolNameMap(db, echoEp, ramPool)
		}
	}
	return func(name string) (*models.Mock, error) {
		if name == "" {
			return nil, nil
		}
		if ramNameIdx != nil {
			if pos, okR := ramNameIdx[name]; okR && pos >= 0 && pos < len(ramPool) && ramPool[pos] != nil && ramPool[pos].Name == name {
				return ramPool[pos], nil
			}
		} else if len(ramPool) > 0 {
			for _, rm := range ramPool {
				if rm != nil && rm.Name == name {
					return rm, nil
				}
			}
		}
		if mk, okR, errR := integrations.LoadRecordedSetMockByName(db, models.GENERIC, name); errR == nil && okR && mk != nil {
			return mk, nil
		}
		if root != db {
			if mk, okR, errR := integrations.LoadRecordedSetMockByName(root, models.GENERIC, name); errR == nil && okR && mk != nil {
				return mk, nil
			}
		}
		if mk, okW, errW := integrations.LoadWindowMockByName(root, models.GENERIC, name); errW == nil && okW && mk != nil {
			return mk, nil
		}
		var found *models.Mock
		findOne := func(nm string, load func() (*models.Mock, error)) bool {
			if nm != name {
				return true
			}
			if mk, err := load(); err == nil && mk != nil {
				found = mk
			}
			return false
		}
		if _, err := integrations.RangeRecordedSet(root, models.GENERIC, findOne); err == nil && found != nil {
			return found, nil
		}
		if !beforeFirst {
			_, _ = integrations.RangeAllRecordedSet(root, findOne)
		}
		return found, nil
	}
}

// tryGenericBodyKeyAllRecordedOutsidePrimaryHit checks the shared whole-set
// BodyKeyIndex (all_rec_generic) for any primary-key hit recorded OUTSIDE the
// open test (!OwnedByOpenTest). Unlike the fast-path shortcuts, this check
// runs even when KEPLOY_USE_SHAPE_BUCKET_FAST_PATH=0 so fast and fallback
// paths enforce the recorded-ID-first invariant identically.
func tryGenericBodyKeyAllRecordedOutsidePrimaryHit(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	parts genericBodyKeyParts,
	ramPool []*models.Mock,
) (foundOutside bool, indexAvailable bool) {
	if genericBodyKeyBypassToggle.Load() || db == nil {
		return false, false
	}
	idx, root, okIdx := loadGenericAllRecordedBodyKeyIndex(ctx, logger, db)
	if !okIdx || idx == nil {
		return false, false
	}
	res := idx.Lookup(integrations.BodyKeyQuery{
		PrimaryKey:  parts.primaryKey,
		HasRawHash:  true,
		RawHash:     parts.rawHash,
		AllowCoarse: false,
	}, nil, &genericBodyKeyStats, logger)
	if res.Fallback || !res.HitPrimary {
		return false, true
	}
	const maxCheck = 16
	seen := make(map[uint32]struct{}, maxCheck)
	positions := make([]uint32, 0, maxCheck)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.ExactCandidatePositions, maxCheck)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.CandidatePositions, maxCheck)
	if len(positions) == 0 {
		return false, true
	}
	hydrate := makeGenericAllRecordedHydrator(db, root, genericBeforeFirstTest(db), ramPool)
	loaded, _, err := integrations.LoadBodyKeyCandidates(ctx, db, idx, positions, integrations.BodyKeyLoadOpts{
		Limit:             maxCheck,
		PresentPauseFirst: false,
		Hydrate:           hydrate,
		Stats:             &genericBodyKeyStats,
	})
	if err != nil {
		return false, true
	}
	for _, m := range loaded {
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		if integrations.OwnedByOpenTest(db, m) {
			continue
		}
		return true, true
	}
	return false, true
}

// tryGenericBodyKeyPoolOutsidePrimaryHit checks the shared in-memory bgPool
// BodyKeyIndex (reusing viewTag "open_tds_bk") for a primary-key hit recorded
// outside the open test. This covers in-memory MockManager pools where
// bgPool holds the outside recordings and RecordedSet rangers are empty.
func tryGenericBodyKeyPoolOutsidePrimaryHit(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	parts genericBodyKeyParts,
	bgPool []*models.Mock,
) (foundOutside bool, indexAvailable bool) {
	if genericBodyKeyBypassToggle.Load() || db == nil || len(bgPool) == 0 {
		return false, false
	}
	stream := func(sctx context.Context, visit func(m *models.Mock) bool) error {
		for _, m := range bgPool {
			if sctx != nil && sctx.Err() != nil {
				return sctx.Err()
			}
			if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
				continue
			}
			if !visit(m) {
				return nil
			}
		}
		return nil
	}
	idx, okIdx := loadGenericBodyKeyPoolIndex(ctx, logger, db, "open_tds_bk", "primary", false, stream)
	if !okIdx || idx == nil || idx.NumRecs() == 0 {
		return false, false
	}
	res := idx.Lookup(integrations.BodyKeyQuery{
		PrimaryKey:  parts.primaryKey,
		HasRawHash:  true,
		RawHash:     parts.rawHash,
		AllowCoarse: false,
	}, nil, &genericBodyKeyStats, logger)
	if res.Fallback || !res.HitPrimary {
		return false, true
	}
	const maxCheck = 16
	seen := make(map[uint32]struct{}, maxCheck)
	positions := make([]uint32, 0, maxCheck)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.ExactCandidatePositions, maxCheck)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.CandidatePositions, maxCheck)
	if len(positions) == 0 {
		return false, true
	}
	var byName map[string]int
	if echoSt, echoEp, _, _ := getGenericDynamicEcho(db); echoSt != nil {
		byName = echoSt.getOrBuildPoolNameMap(db, echoEp, bgPool)
	}
	for _, pos := range positions {
		var m *models.Mock
		name := idx.RecName(pos)
		if int(pos) < len(bgPool) && bgPool[pos] != nil && (name == "" || bgPool[pos].Name == name) {
			m = bgPool[pos]
		} else if name != "" && byName != nil {
			if p, ok := byName[name]; ok && p >= 0 && p < len(bgPool) {
				m = bgPool[p]
			}
		}
		if m == nil || m.Kind != models.GENERIC || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		if integrations.OwnedByOpenTest(db, m) {
			continue
		}
		return true, true
	}
	return false, true
}

// tryGenericBodyKeyTDSAllRecordedReadCandidates queries ONE shared
// RecordedSet-wide BodyKeyIndex over all GENERIC recordings (built once per
// RecordedSetGen via LoadBodyKeyIndex singleflight using request-only scans).
// Matched names (<= 64) are hydrated on demand with zero retained loader maps
// or decoded mocks in RAM, allowing SQL Server reads with fresh request_id /
// request_ids[0] to find their exact own customer row across later pauses
// and future tests between tests.
func tryGenericBodyKeyTDSAllRecordedReadCandidates(
	ctx context.Context,
	logger *zap.Logger,
	db integrations.MockMemDb,
	reqBuff [][]byte,
	cache *genericOutsideCache,
	isUsed func(*models.Mock) bool,
	ramPool []*models.Mock,
) (cands []*models.Mock, hitPrimary bool, provedMiss bool, totalIndexed int) {
	if genericBodyKeyBypassToggle.Load() || shapeBucketFastPathBypassed() || db == nil || len(reqBuff) == 0 || !isTDSReadPacketBuf(reqBuff) {
		return nil, false, false, 0
	}
	total := totalBytes(reqBuff)
	if total == 0 || total > genericBodyKeyMaxBytes {
		return nil, false, false, 0
	}
	liveRaw := joinChunksBounded(reqBuff, total)
	parts, okParts := extractGenericBodyKeyParts(liveRaw)
	if !okParts {
		return nil, false, false, 0
	}
	idx, root, okIdx := loadGenericAllRecordedBodyKeyIndex(ctx, logger, db)
	if !okIdx || idx == nil {
		return nil, false, false, 0
	}
	hydrate := makeGenericAllRecordedHydrator(db, root, genericBeforeFirstTest(db), ramPool)
	usedNameFn := makeGenericBodyKeyUsedNameFn(db, cache, isUsed, nil)
	res := idx.Lookup(integrations.BodyKeyQuery{
		PrimaryKey:  parts.primaryKey,
		HasRawHash:  true,
		RawHash:     parts.rawHash,
		AllowCoarse: parts.hasCoarse,
		CoarseKey:   parts.coarseKey,
	}, usedNameFn, &genericBodyKeyStats, logger)
	if res.Fallback || !res.HitPrimary {
		if !res.Fallback && !res.HitPrimary && res.HasCoarsePos &&
			len(res.ExactCandidatePositions) == 0 && len(res.CandidatePositions) == 0 &&
			len(res.MarkedPositions) == 0 && len(res.UnindexedPositions) == 0 {
			return nil, false, true, idx.NumRecs()
		}
		return nil, false, false, idx.NumRecs()
	}
	const maxLimit = integrations.MaxBodyKeyLoadLimit
	seen := make(map[uint32]struct{}, maxLimit)
	positions := make([]uint32, 0, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.ExactCandidatePositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.CandidatePositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.MarkedPositions, maxLimit)
	positions = appendUniqueBodyKeyPositions(positions, seen, res.UnindexedPositions, maxLimit)
	loaded, truncated, err := integrations.LoadBodyKeyCandidates(ctx, db, idx, positions, integrations.BodyKeyLoadOpts{
		Limit:             maxLimit,
		PresentPauseFirst: true,
		Hydrate:           hydrate,
		Stats:             &genericBodyKeyStats,
	})
	if err != nil || truncated {
		return nil, false, false, idx.NumRecs()
	}
	filtered := make([]*models.Mock, 0, len(loaded))
	for _, m := range loaded {
		if m == nil || len(m.Spec.GenericRequests) == 0 {
			continue
		}
		reqBytes, decOK := decodeGenericPayloadPiece(m.Spec.GenericRequests[0], maxGenericDynamicValBytes)
		if !decOK || !isTDSReadPacketBuf([][]byte{reqBytes}) {
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered, true, false, idx.NumRecs()
}

// tryGenericBodyKeyOpenTDSRead checks the shared BodyKeyIndex ahead of
// ShapeBucket/full-pool walks for open-test SQL Server reads whose primary
// business key matches bounded recordings (e.g. a recorded customer calling
// with a fresh per-call request_id across any pause, or a >64-step poll bucket
// narrowed by used-name tracking). When presentOnly is true and primary hit
// with a valid non-present-pause match (and no present-pause match),
// deferToAllPauses is true so the caller skips the slow ShapeBucket wildcard
// scan and proceeds cleanly to the all-pause lookup. On >256 pools when
// BodyKeyIndex proves a clean miss with zero marked recordings and a refusable
// unknown UUID, refusedFast is true so never-recorded customers refuse in O(1).
func tryGenericBodyKeyOpenTDSRead(
	ctx context.Context,
	logger *zap.Logger,
	mockDb integrations.MockMemDb,
	reqBuff [][]byte,
	liveRaw []byte,
	liveSlots []outsideReadFilterSlot,
	bgUnf []*models.Mock,
	ownUnf []*models.Mock,
	refused map[any]struct{},
	baseOpts dynamicval.Options,
	presentOnly bool,
	curPause int,
	sched *models.WindowSchedule,
	hasSched bool,
) (handled bool, resp []models.Payload, chosen *models.Mock, shapeKey string, deferToAllPauses bool, refusedFast bool) {
	openUsedFn := func(m *models.Mock) bool {
		return m != nil && (wasBgMockServed(mockDb, m) || integrations.IsOutsidePoolUsed(mockDb, m.Name))
	}
	evalOpenCands := func(cands []*models.Mock) (presentEligible, otherEligible []*models.Mock) {
		sentReq := newSentRequest(reqBuff)
		var poolCache *outsideRuleAPoolMetaCache
		for _, cand := range cands {
			if cand == nil || len(cand.Spec.GenericResponses) == 0 || isRefusedMock(refused, cand) {
				continue
			}
			if !genericOutsideMockBelongsToNoTest(mockDb, cand) {
				continue
			}
			candOpts := baseOpts
			if !cand.Spec.ReqTimestampMock.IsZero() {
				candOpts.RecordedAt = cand.Spec.ReqTimestampMock
			}
			okAllow, _ := openTestTDSOutsideReadAllowed(mockDb, cand, sentReq, liveRaw, liveSlots, bgUnf, &poolCache, candOpts)
			if !okAllow {
				continue
			}
			if isMockInPresentPause(cand, curPause, sched, hasSched) {
				presentEligible = append(presentEligible, cand)
			} else {
				otherEligible = append(otherEligible, cand)
			}
		}
		return presentEligible, otherEligible
	}
	cands, hitPrimary, provedMiss := tryGenericBodyKeyPrimaryReadCandidates(ctx, logger, mockDb, "open_tds_bk", bgUnf, reqBuff, nil, openUsedFn)
	var presentEligible, otherEligible []*models.Mock
	if hitPrimary && len(cands) > 0 {
		presentEligible, otherEligible = evalOpenCands(cands)
	}
	if len(presentEligible) == 0 && len(otherEligible) == 0 && !integrations.MockReplaySession(mockDb) {
		allCands, allHit, allProvedMiss, allN := tryGenericBodyKeyTDSAllRecordedReadCandidates(ctx, logger, mockDb, reqBuff, nil, openUsedFn, bgUnf)
		if allHit && len(allCands) > 0 {
			presentEligible, otherEligible = evalOpenCands(allCands)
		} else if allProvedMiss && allN > genericShapeBucketBigShapeThreshold {
			provedMiss = true
		}
	}
	if len(presentEligible) == 0 && len(otherEligible) == 0 {
		if provedMiss && len(bgUnf) > genericShapeBucketBigShapeThreshold {
			if live, okLive := ExtractGenericShapeBucketLive(reqBuff, liveRaw, nil, genericLiveLoginHash(mockDb)); okLive {
				hasUUID := genericLiveHasUUIDSlot(live.Slots)
				var bkAppMade *genericShapeAppMadeInfo
				if hasUUID {
					bkAppMade = getOrBuildGenericShapeAppMadeInfo(mockDb, live.ShapeKey, bgUnf, nil)
				}
				knownRecUUID, exactRefusable := genericReadExactRefusable(live, hasUUID, baseOpts, bkAppMade)
				canRefuse := (hasUUID && exactRefusable && !knownRecUUID) || genericTDSListUUIDsCanFastRefuse(mockDb, liveRaw, baseOpts, bkAppMade)
				if canRefuse && len(getOrBuildGenericMarkedReadList(ctx, mockDb, live.ShapeKey, bgUnf)) == 0 {
					return false, nil, nil, "", false, true
				}
			}
		}
		return false, nil, nil, "", false, false
	}
	var winner *models.Mock
	var claimed bool
	if len(presentEligible) > 0 {
		winner, claimed = pickGenericPollReadCandidate(mockDb, presentEligible, openUsedFn)
	} else if !presentOnly && len(otherEligible) > 0 {
		winner, claimed = pickGenericPollReadCandidate(mockDb, otherEligible, openUsedFn)
	}
	if winner == nil {
		if presentOnly && len(otherEligible) > 0 {
			return false, nil, nil, "", true, false
		}
		return false, nil, nil, "", false, false
	}
	if !genericFinalMayServe(mockDb, winner, reqBuff, bgUnf) {
		return false, nil, nil, "", false, false
	}
	if claimed && !genericMockInFuturePause(mockDb, winner) && !outsideMockOwnedByTest(mockDb, winner) {
		noteBgServeAndCheckRepeat(mockDb, winner)
		markOutsideServedOnDB(mockDb, winner)
		markGenericAnswerUsedOnStore(integrations.ServingIn(ctx, mockDb), mockDb, winner)
	}
	outResp := make([]models.Payload, len(winner.Spec.GenericResponses))
	copy(outResp, winner.Spec.GenericResponses)
	return true, outResp, winner, genericOutsideWriteShape(reqBuff), false, false
}

func normalizeGenericDynamicRequestIDListJSON(jBytes []byte) []byte {
	if !bytes.Contains(jBytes, []byte("ids")) && !bytes.Contains(jBytes, []byte("Ids")) && !bytes.Contains(jBytes, []byte("IDS")) {
		return jBytes
	}
	dec, ok := decodeJSONUseNumber(jBytes)
	if !ok {
		return jBytes
	}
	changed := false
	nodes := 0
	var walk func(any, int)
	walk = func(node any, depth int) {
		if depth > 32 || nodes >= maxGenericDynamicJSONNodes {
			return
		}
		nodes++
		switch x := node.(type) {
		case map[string]any:
			for k, v := range x {
				if arr, okArr := v.([]any); okArr && isGenericBodyKeyDynamicField(k) {
					allScalar := true
					for _, el := range arr {
						if _, okS := el.(string); !okS {
							if _, okN := el.(json.Number); !okN {
								allScalar = false
								break
							}
						}
					}
					if allScalar {
						x[k] = "__req_id__"
						changed = true
						continue
					}
				}
				walk(v, depth+1)
			}
		case []any:
			for _, el := range x {
				walk(el, depth+1)
			}
		}
	}
	walk(dec, 0)
	if !changed {
		return jBytes
	}
	out, err := json.Marshal(dec)
	if err != nil {
		return jBytes
	}
	return out
}
