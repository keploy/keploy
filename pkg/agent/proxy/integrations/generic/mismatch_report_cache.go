package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mismatch"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	// maxGenericMismatchCacheEntries bounds the per-store mismatch report
	// summary cache so an adversarial workload with thousands of distinct
	// shapes stays O(1) memory (each entry is a small value struct with zero
	// *models.Mock pointers).
	maxGenericMismatchCacheEntries = 256

	// maxMismatchShapeBytes caps the raw request bytes joined when computing a
	// mismatch shape key so multi-MiB opaque bodies never allocate large keys.
	maxMismatchShapeBytes = 64 * 1024
)

var (
	genericMismatchReportScans     atomic.Int64
	genericMismatchReportCacheHits atomic.Int64
)

func genericMismatchReportScanCount() int64 {
	return genericMismatchReportScans.Load()
}

func genericMismatchReportCacheHitCount() int64 {
	return genericMismatchReportCacheHits.Load()
}

type genericMismatchCacheSlot struct{}

type genericMismatchCacheKey struct {
	epoch         uint64
	stageGen      uint64
	outsideRev    uint64
	pauseIdx      int
	testName      string
	useOutside    bool
	exact         bool
	answeredCount int
	answeredHash  uint64
	shapeKey      string
}

type genericMismatchPoolKey struct {
	epoch      uint64
	stageGen   uint64
	outsideRev uint64
	pauseIdx   int
	testName   string
}

// genericMismatchSummary stores only immutable report summary scalars (zero
// *models.Mock pointers) so concurrent misses of the same shape in the same
// pause/view reuse one finished mismatch scan without retaining mock memory.
type genericMismatchSummary struct {
	phase             string
	considered        int
	hasClosest        bool
	closest           string
	bestSim           float64
	exact             bool
	closestStructured bool
	closestAllMasked  bool
	closestEntries    []integrations.ClearIDEntry
	closestMasked     map[string]bool
}

type genericMismatchInFlight struct {
	done chan struct{}
	res  genericMismatchSummary
	ok   bool
}

type genericMismatchCache struct {
	mu       sync.Mutex
	armed    bool
	epoch    uint64
	entries  map[genericMismatchCacheKey]genericMismatchSummary
	inFlight map[genericMismatchCacheKey]*genericMismatchInFlight

	poolKey  genericMismatchPoolKey
	hasPool  bool
	poolList []*models.Mock
}

func (c *genericMismatchCache) armWhenRestaged(db integrations.MockMemDb) {
	integrations.WhenRestaged(db, genericMismatchCacheSlot{}, func() {
		c.mu.Lock()
		c.armed = false
		c.epoch = 0
		c.entries = nil
		c.hasPool = false
		c.poolList = nil
		c.mu.Unlock()
	})
}

func genericMismatchCacheRetained(db integrations.MockMemDb) (entries int, poolLen int) {
	if kept, ok := integrations.Keep(genericKeepDB(db), genericMismatchCacheSlot{}, func() any {
		return &genericMismatchCache{}
	}); ok {
		c := kept.(*genericMismatchCache)
		c.mu.Lock()
		entries = len(c.entries)
		poolLen = len(c.poolList)
		c.mu.Unlock()
	}
	return entries, poolLen
}

func hashGenericMockNames(mocks []*models.Mock) uint64 {
	if len(mocks) == 0 {
		return 0
	}
	h := fnv.New64a()
	var sep [1]byte
	for _, m := range mocks {
		if m != nil {
			if m.Name != "" {
				_, _ = h.Write([]byte(m.Name))
			} else if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 {
				_, _ = h.Write([]byte(m.Spec.GenericRequests[0].Message[0].Data))
			}
		}
		_, _ = h.Write(sep[:])
	}
	return h.Sum64()
}

// genericMismatchShapeKey extracts a deterministic shape key for mismatch
// report deduplication across concurrent misses of the same operation shape
// (such as 200 never-recorded SQL Server TDS reads/writes with different
// parameter values). Returns "" for unshaped opaque requests so distinct
// opaque binary traffic never collides.
func genericMismatchShapeKey(reqBuffs [][]byte) string {
	total := totalBytes(reqBuffs)
	if total == 0 || total > maxMismatchShapeBytes {
		return ""
	}
	var liveRaw []byte
	if len(reqBuffs) == 1 {
		liveRaw = reqBuffs[0]
	} else {
		liveRaw = make([]byte, 0, total)
		for _, ch := range reqBuffs {
			liveRaw = append(liveRaw, ch...)
		}
	}
	// SQL Server TDS (0x01 SQLBatch / sp_executesql, 0x03 RPC): handle BOTH
	// reads (SELECT) and writes (INSERT/UPDATE/DELETE) by normalizing literals
	// while keeping statement template and static discriminators intact.
	if len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03) {
		if pktType, payload, ok := reassembleTDSPacket(liveRaw); ok && len(payload) > 0 {
			var sqlText string
			if pktType == 0x01 {
				if lSQL, okSQL := decodeUTF16LEString(skipTDSAllHeaders(payload)); okSQL && isPlausibleTDSSQLText(lSQL) {
					if innerSQL, okInner := extractTDSExecSpExecuteSQLInnerSQL(lSQL); okInner {
						sqlText = innerSQL
					} else {
						sqlText = lSQL
					}
				}
			} else if _, stmt, okStmt := extractTDSRPCStatementText(payload); okStmt && isPlausibleTDSSQLText(stmt) {
				sqlText = stmt
			}
			var discSuffix string
			if sqlText != "" {
				if tdsMeta, okMeta := extractTDSOutsideReadMeta(liveRaw); okMeta {
					for _, sl := range tdsMeta.slots {
						if isTDSShapeDiscriminatorColumn(sl.field) && isStaticTDSShapeDiscriminator(sl.val) {
							discSuffix = "|" + strings.ToLower(strings.TrimSpace(sl.field)) + "=" + strings.ToLower(sl.val)
							break
						}
					}
				}
			}
			if norm := normalizeTDSSQLForShapeKey(sqlText); norm != "" {
				sum := sha256.Sum256([]byte(norm + discSuffix))
				return fmt.Sprintf("generic:tds:%02x:%s", pktType, hex.EncodeToString(sum[:12]))
			}
		}
	}
	if key := genericOutsidePauseShapeKey(liveRaw, reqBuffs, nil); key != "" {
		return key
	}
	return genericPlainTextMismatchShapeKey(liveRaw)
}

func genericPlainTextMismatchShapeKey(liveRaw []byte) string {
	verb := genericPlainTextLeadingVerb(liveRaw)
	if verb == "" {
		return ""
	}
	fields := strings.Fields(stripLeadingSQLComments(string(liveRaw)))
	if len(fields) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(liveRaw))
	for i, tok := range fields {
		if i > 0 {
			b.WriteByte(' ')
		}
		if i == 0 {
			b.WriteString(strings.ToLower(tok))
			continue
		}
		hasDigit := false
		for j := 0; j < len(tok); j++ {
			if tok[j] >= '0' && tok[j] <= '9' {
				hasDigit = true
				break
			}
		}
		if hasDigit {
			b.WriteByte('#')
		} else {
			b.WriteString(strings.ToLower(tok))
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "generic:text:" + hex.EncodeToString(sum[:12])
}

const (
	maxGenericMismatchDiffEntries = 32
	maxGenericMismatchDiffFields  = 10
	maxGenericMismatchValLen      = 40
)

func isGenericStructuredMismatchPayload(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if pktType, _, ok := reassembleTDSPacket(raw); ok && (pktType == 0x01 || pktType == 0x03) {
		return true
	}
	if len(raw) >= 8 && raw[0] == 0x01 && (raw[1]&^0x1b) == 0 {
		if extractTDSSQLText(raw) != "" {
			return true
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		return true
	}
	return false
}

func isGenericSensitiveFieldName(field string) bool {
	lf := strings.ToLower(strings.TrimSpace(field))
	if lf == "" {
		return false
	}
	for _, needle := range []string{
		"password", "passwd", "pwd", "secret", "token", "apikey", "api_key",
		"auth", "cookie", "session", "ssn", "card", "credit", "cvv",
		"email", "phone", "mobile", "bearer", "private_key", "access_key", "refresh",
	} {
		if strings.Contains(lf, needle) {
			return true
		}
	}
	return false
}

func isGenericSensitiveValue(val string) bool {
	s := strings.TrimSpace(val)
	if s == "" {
		return false
	}
	ls := strings.ToLower(s)
	if strings.HasPrefix(ls, "bearer ") || strings.HasPrefix(ls, "basic ") ||
		strings.HasPrefix(s, "eyJ") || strings.HasPrefix(s, "ghp_") ||
		strings.HasPrefix(s, "gho_") || strings.HasPrefix(s, "sk-") ||
		strings.HasPrefix(s, "AKIA") {
		return true
	}
	if strings.Contains(s, "@") && strings.Contains(s, ".") && !strings.ContainsAny(s, " \t\r\n") {
		return true
	}
	return false
}

func truncateGenericMismatchVal(val string, limit int) string {
	if len(val) <= limit {
		return val
	}
	if limit <= 3 {
		return val[:limit]
	}
	return val[:limit-3] + "..."
}

func populateGenericMismatchSummaryDiffInfo(res *genericMismatchSummary, bestMock *models.Mock) {
	if res == nil || bestMock == nil {
		return
	}
	raw, okRaw := mockRecordedRawBounded(bestMock)
	if !okRaw || !isGenericStructuredMismatchPayload(raw) {
		return
	}
	entries := extractGenericClearEntries(raw)
	if len(entries) == 0 {
		return
	}
	if len(entries) > maxGenericMismatchDiffEntries {
		entries = entries[:maxGenericMismatchDiffEntries]
	}
	res.closestStructured = true
	res.closestEntries = entries
	if mocknoise.HasMaskedRequestValues(bestMock) {
		isMasked := genericMaskedPlaceChecker(bestMock, entries)
		piiNames := genericPIIMaskedFieldNames(bestMock)
		if len(bestMock.Noise) == 0 && len(piiNames) == 0 {
			res.closestAllMasked = true
			return
		}
		if isMasked != nil {
			for _, e := range entries {
				if e.Field != "" && isMasked(e.Field) {
					if res.closestMasked == nil {
						res.closestMasked = make(map[string]bool, 4)
					}
					res.closestMasked[e.Field] = true
				}
			}
		}
	}
}

func buildGenericMismatchFieldDiffs(res genericMismatchSummary, reqBuffs [][]byte) ([]models.MockFieldDiff, []string) {
	if !res.closestStructured || len(res.closestEntries) == 0 || len(reqBuffs) == 0 {
		return nil, nil
	}
	total := totalBytes(reqBuffs)
	if total == 0 || total > maxMismatchShapeBytes {
		return nil, nil
	}
	liveRaw := joinChunksBounded(reqBuffs, total)
	if !isGenericStructuredMismatchPayload(liveRaw) {
		return nil, nil
	}
	liveEntries := extractGenericClearEntries(liveRaw)
	if len(liveEntries) == 0 {
		return nil, nil
	}
	recByField := groupGenericClearEntriesByField(res.closestEntries)
	liveByField, liveOrder := groupGenericClearEntriesByFieldOrdered(liveEntries)
	var diffs []models.MockFieldDiff
	var actionable []string
	seenAction := make(map[string]struct{}, 4)
	for _, field := range liveOrder {
		if field == "" || len(diffs) >= maxGenericMismatchDiffFields {
			break
		}
		remRec, remLive := cancelGenericEqualFieldValues(recByField[field], liveByField[field])
		if len(remRec) == 0 && len(remLive) == 0 {
			continue
		}
		recVal := ""
		if len(remRec) > 0 {
			recVal = remRec[0]
		}
		liveVal := ""
		if len(remLive) > 0 {
			liveVal = remLive[0]
		}
		redacted := res.closestAllMasked ||
			(res.closestMasked != nil && res.closestMasked[field]) ||
			isGenericSensitiveFieldName(field) ||
			isGenericSensitiveValue(recVal) ||
			isGenericSensitiveValue(liveVal)
		d := models.MockFieldDiff{
			Path: field,
			Kind: models.DiffKindValueChanged,
		}
		if !redacted {
			d.Expected = truncateGenericMismatchVal(recVal, maxGenericMismatchValLen)
			d.Actual = truncateGenericMismatchVal(liveVal, maxGenericMismatchValLen)
			if _, dup := seenAction[field]; !dup {
				seenAction[field] = struct{}{}
				actionable = append(actionable, field)
			}
		}
		diffs = append(diffs, d)
	}
	return diffs, actionable
}

func formatGenericNoiseNextSteps(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	items := make([]string, len(paths))
	for i, p := range paths {
		items[i] = "- " + p
	}
	noun := "field"
	if len(paths) > 1 {
		noun = "fields"
	}
	return fmt.Sprintf(
		"To mark the differing %s on this recording in mocks.yaml, add under noise.req: %s (or re-run once with --mock-noise-detection). Otherwise the call changed since it was recorded: re-record with %s.",
		noun, strings.Join(items, ", "), mismatch.RecordCommand(),
	)
}

func formatGenericMismatchSummary(summary string, res genericMismatchSummary, reqBuffs [][]byte) *models.MockMismatchReport {
	if res.phase == models.MatchPhaseNoMocks {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).
			WithPhase(models.MatchPhaseNoMocks, 0).Build()
	}
	b := mismatch.NewReport(mismatch.ProtocolGeneric, summary).
		WithPhase(models.MatchPhaseExhausted, res.considered)
	if res.hasClosest {
		if diffs, actionable := buildGenericMismatchFieldDiffs(res, reqBuffs); len(diffs) > 0 {
			b = b.WithClosest(res.closest, diffs)
			if steps := formatGenericNoiseNextSteps(actionable); steps != "" {
				b = b.WithNextSteps(steps)
			} else {
				b = b.WithNextSteps(fmt.Sprintf(
					"The differing masked or secret request field(s) did not match the closest recording. Check the masked/secret values or re-record with %s.",
					mismatch.RecordCommand(),
				))
			}
			return b.Build()
		}
		// Under exact serving no similarity serves (fuzzyMatch): the
		// thresholds would tell a near-miss it should have been answered.
		served := "thresholds: 0.9 per-test, 0.4 session"
		if res.exact {
			served = "exact serving answers only an identical exchange"
		}
		b = b.WithClosest(res.closest, nil).
			WithDiff(fmt.Sprintf("closest recorded exchange %q has Jaccard similarity %.2f (%s)", res.closest, res.bestSim, served))
	} else {
		b = b.WithDiff("no recorded exchange's request could be read to compare")
	}
	return b.Build()
}

func buildGenericMismatchReportCached(
	ctx context.Context,
	reqBuffs [][]byte,
	mockDb integrations.MockMemDb,
	answered []*models.Mock,
	mode genericCallMode,
) *models.MockMismatchReport {
	summary := fmt.Sprintf("opaque TCP exchange (%d request buffer(s), first %d bytes)", len(reqBuffs), func() int {
		if len(reqBuffs) == 0 {
			return 0
		}
		return len(reqBuffs[0])
	}())

	if ctx.Err() != nil {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
	}

	shapeKey := genericMismatchShapeKey(reqBuffs)
	epoch, hasEpoch := integrations.StagingEpochOf(mockDb)
	stageGen, hasStageGen := integrations.StagingGenerationOf(mockDb, models.GENERIC)
	outsideRev, hasOutsideRev := integrations.OutsidePoolRevision(mockDb, models.GENERIC)
	canCache := shapeKey != "" &&
		hasEpoch && epoch != 0 && integrations.KeptGeneration(epoch) &&
		hasStageGen && stageGen != 0 && integrations.KeptGeneration(stageGen)
	if canCache && mode.useOutsidePool {
		canCache = hasOutsideRev && outsideRev != 0 && integrations.KeptGeneration(outsideRev)
	}

	if canCache {
		curPause, _, hasPause := integrations.CurrentPauseIndex(mockDb)
		if !hasPause {
			curPause = -1
		}
		testName := ""
		if sv, hasSV := integrations.SequenceViewOf(mockDb); hasSV {
			testName = sv.Test
		}
		ansCount := len(answered)
		ansHash := hashGenericMockNames(answered)
		key := genericMismatchCacheKey{
			epoch:         epoch,
			stageGen:      stageGen,
			outsideRev:    outsideRev,
			pauseIdx:      curPause,
			testName:      testName,
			useOutside:    mode.useOutsidePool,
			exact:         mode.exact,
			answeredCount: ansCount,
			answeredHash:  ansHash,
			shapeKey:      shapeKey,
		}
		poolKey := genericMismatchPoolKey{
			epoch:      epoch,
			stageGen:   stageGen,
			outsideRev: outsideRev,
			pauseIdx:   curPause,
			testName:   testName,
		}
		if kept, ok := integrations.Keep(genericKeepDB(mockDb), genericMismatchCacheSlot{}, func() any {
			return &genericMismatchCache{}
		}); ok {
			cache := kept.(*genericMismatchCache)
			for {
				if ctx.Err() != nil {
					return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
				}
				cache.mu.Lock()
				if cache.epoch == epoch && cache.entries != nil {
					if res, hit := cache.entries[key]; hit {
						cache.mu.Unlock()
						genericMismatchReportCacheHits.Add(1)
						return formatGenericMismatchSummary(summary, res, reqBuffs)
					}
				}
				if inflight := cache.inFlight[key]; inflight != nil {
					cache.mu.Unlock()
					select {
					case <-inflight.done:
						if inflight.ok {
							genericMismatchReportCacheHits.Add(1)
							return formatGenericMismatchSummary(summary, inflight.res, reqBuffs)
						}
						// Builder was cancelled or failed; retry cleanly.
						continue
					case <-ctx.Done():
						return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
					}
				}
				call := &genericMismatchInFlight{done: make(chan struct{})}
				if cache.inFlight == nil {
					cache.inFlight = make(map[genericMismatchCacheKey]*genericMismatchInFlight)
				}
				cache.inFlight[key] = call
				needArm := !cache.armed
				if needArm {
					cache.armed = true
				}
				cache.mu.Unlock()

				if needArm {
					cache.armWhenRestaged(mockDb)
				}
				return cache.completeInFlight(ctx, summary, reqBuffs, mockDb, answered, mode, key, poolKey, call)
			}
		}
	}

	genericMocks, okList := loadGenericMismatchMocks(mockDb, answered, mode, nil, genericMismatchPoolKey{})
	if !okList || ctx.Err() != nil {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
	}
	res := scanGenericMismatchBest(ctx, reqBuffs, genericMocks, mode.exact)
	return formatGenericMismatchSummary(summary, res, reqBuffs)
}

func (c *genericMismatchCache) completeInFlight(
	ctx context.Context,
	summary string,
	reqBuffs [][]byte,
	mockDb integrations.MockMemDb,
	answered []*models.Mock,
	mode genericCallMode,
	key genericMismatchCacheKey,
	poolKey genericMismatchPoolKey,
	call *genericMismatchInFlight,
) *models.MockMismatchReport {
	completed := false
	defer func() {
		if !completed {
			c.mu.Lock()
			if c.inFlight[key] == call {
				delete(c.inFlight, key)
			}
			c.mu.Unlock()
			close(call.done)
		}
	}()

	genericMocks, okList := loadGenericMismatchMocks(mockDb, answered, mode, c, poolKey)
	if !okList || ctx.Err() != nil {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
	}
	res := scanGenericMismatchBest(ctx, reqBuffs, genericMocks, mode.exact)
	if ctx.Err() != nil {
		return mismatch.NewReport(mismatch.ProtocolGeneric, summary).Build()
	}

	// Re-check staging epoch + generation + outside revision before publishing
	// so a concurrent restage or consume never pins stale results.
	postEpoch, postHasEpoch := integrations.StagingEpochOf(mockDb)
	postGen, postHasGen := integrations.StagingGenerationOf(mockDb, models.GENERIC)
	postRev, postHasRev := integrations.OutsidePoolRevision(mockDb, models.GENERIC)
	stillValid := postHasEpoch && postEpoch == key.epoch && integrations.KeptGeneration(postEpoch) &&
		postHasGen && postGen == key.stageGen && integrations.KeptGeneration(postGen) &&
		(!mode.useOutsidePool || (postHasRev && postRev == key.outsideRev && integrations.KeptGeneration(postRev))) &&
		postRev == key.outsideRev

	c.mu.Lock()
	if c.inFlight[key] == call {
		delete(c.inFlight, key)
	}
	if stillValid {
		if c.epoch != key.epoch || len(c.entries) >= maxGenericMismatchCacheEntries {
			c.epoch = key.epoch
			c.entries = make(map[genericMismatchCacheKey]genericMismatchSummary)
		}
		if c.entries == nil {
			c.entries = make(map[genericMismatchCacheKey]genericMismatchSummary)
		}
		c.entries[key] = res
	}
	c.mu.Unlock()
	call.res = res
	call.ok = true
	completed = true
	close(call.done)
	return formatGenericMismatchSummary(summary, res, reqBuffs)
}

func loadGenericMismatchMocks(
	mockDb integrations.MockMemDb,
	answered []*models.Mock,
	mode genericCallMode,
	cache *genericMismatchCache,
	poolKey genericMismatchPoolKey,
) ([]*models.Mock, bool) {
	if mode.useOutsidePool {
		snap := mode.outsideSnap
		if snap == nil {
			snap, _, _ = getGenericOutsideSnapshot(mockDb)
		}
		if snap == nil {
			if len(answered) == 0 {
				return nil, true
			}
			out := make([]*models.Mock, len(answered))
			copy(out, answered)
			return out, true
		}
		out := make([]*models.Mock, 0, len(snap.ahead)+len(snap.pool)+len(answered))
		for _, m := range snap.ahead {
			if m != nil && m.Kind == "Generic" {
				out = append(out, m)
			}
		}
		for _, m := range snap.pool {
			if m != nil && m.Kind == "Generic" {
				out = append(out, m)
			}
		}
		out = append(out, answered...)
		return out, true
	}

	// Open-test / session path: reuse the finished Generic-only session slice
	// for this (epoch, stageGen, outsideRev, pauseIdx, testName) view when the
	// cache is armed. answered is appended on top without mutating poolList.
	if cache != nil {
		cache.mu.Lock()
		if cache.hasPool && cache.poolKey == poolKey {
			baseList := cache.poolList
			cache.mu.Unlock()
			if len(answered) == 0 {
				return baseList, true
			}
			out := make([]*models.Mock, len(baseList)+len(answered))
			copy(out, baseList)
			copy(out[len(baseList):], answered)
			return out, true
		}
		cache.mu.Unlock()
	}

	mocks, err := mockDb.GetSessionMocks() //nolint:staticcheck // union of startup+session for mismatch report
	if err != nil {
		return nil, false
	}
	baseList := make([]*models.Mock, 0, len(mocks))
	for _, m := range mocks {
		if m != nil && m.Kind == "Generic" {
			baseList = append(baseList, m)
		}
	}

	if cache != nil {
		postEpoch, postHasEpoch := integrations.StagingEpochOf(mockDb)
		postGen, postHasGen := integrations.StagingGenerationOf(mockDb, models.GENERIC)
		postRev, _ := integrations.OutsidePoolRevision(mockDb, models.GENERIC)
		if postHasEpoch && postEpoch == poolKey.epoch && integrations.KeptGeneration(postEpoch) &&
			postHasGen && postGen == poolKey.stageGen && integrations.KeptGeneration(postGen) &&
			postRev == poolKey.outsideRev {
			cache.mu.Lock()
			cache.poolKey = poolKey
			cache.poolList = baseList
			cache.hasPool = true
			cache.mu.Unlock()
		}
	}

	if len(answered) == 0 {
		return baseList, true
	}
	out := make([]*models.Mock, len(baseList)+len(answered))
	copy(out, baseList)
	copy(out[len(baseList):], answered)
	return out, true
}

func scanGenericMismatchBest(ctx context.Context, reqBuffs [][]byte, genericMocks []*models.Mock, exact bool) genericMismatchSummary {
	genericMismatchReportScans.Add(1)
	if len(genericMocks) == 0 {
		return genericMismatchSummary{
			phase: models.MatchPhaseNoMocks,
			exact: exact,
		}
	}
	// The request's bytes are compared with each recording's, wherever reads
	// cut either (findBinaryMatch), using the same lazy streaming decoder and
	// bounded exact uint64 shingle matcher with precomputed live shingles and
	// identical-payload deduplication so a single scan over 6,000 recordings
	// stays fast and O(1) extra heap.
	req := newSentRequest(reqBuffs)
	liveStream := chunksByteStream(req.pieces)
	k, liveSet, hasLiveSet := precomputeLiveShingles(req.total, liveStream)

	scratchPtr := genericStreamScratchPool.Get().(*[]byte)
	defer genericStreamScratchPool.Put(scratchPtr)
	scratch := *scratchPtr

	useDedup := len(genericMocks) >= 8
	var seenSim map[genericReqPayloadSig]struct{}
	if useDedup {
		seenSim = make(map[genericReqPayloadSig]struct{}, 16)
	}

	var rcBuf []uint64
	bestIdx, bestSim := -1, -1.0
	for idx, mock := range genericMocks {
		if idx&0x3ff == 0 && ctx.Err() != nil {
			break
		}
		if mock == nil {
			continue
		}
		var sig genericReqPayloadSig
		var hasSig bool
		if useDedup && len(mock.Spec.GenericRequests) == 1 && len(mock.Spec.GenericRequests[0].Message) == 1 {
			msg := mock.Spec.GenericRequests[0].Message[0]
			sig = genericReqPayloadSig{typ: msg.Type, data: msg.Data}
			hasSig = true
			if _, seen := seenSim[sig]; seen {
				continue
			}
		}

		minSim := 0.0
		if bestSim > 0 {
			minSim = bestSim
		}

		var sim float64
		if hasLiveSet {
			if recBytes, comp, handled := typedPiecesSingleSmall(mock.Spec.GenericRequests, scratch); handled {
				if !comp {
					if hasSig {
						seenSim[sig] = struct{}{}
					}
					continue
				}
				sim, rcBuf = exactJaccardWithPrecomputedLiveBytes(k, recBytes, liveSet, minSim, rcBuf)
			} else {
				recLen, recStream, comparable := typedPiecesStream(mock.Spec.GenericRequests, scratch)
				if !comparable {
					if hasSig {
						seenSim[sig] = struct{}{}
					}
					continue
				}
				sim, rcBuf = exactJaccardWithPrecomputedLive(k, recLen, recStream, req.total, liveStream, liveSet, minSim, rcBuf)
			}
		} else {
			recLen, recStream, comparable := typedPiecesStream(mock.Spec.GenericRequests, scratch)
			if !comparable {
				if hasSig {
					seenSim[sig] = struct{}{}
				}
				continue
			}
			sim = exactJaccardStreams(recLen, recStream, req.total, liveStream, minSim)
		}
		if hasSig {
			seenSim[sig] = struct{}{}
		}
		if sim > bestSim {
			bestSim = sim
			bestIdx = idx
		}
	}

	res := genericMismatchSummary{
		phase:      models.MatchPhaseExhausted,
		considered: len(genericMocks),
		exact:      exact,
	}
	if bestIdx >= 0 {
		res.hasClosest = true
		res.closest = genericMocks[bestIdx].Name
		res.bestSim = bestSim
		populateGenericMismatchSummaryDiffInfo(&res, genericMocks[bestIdx])
	}
	return res
}
