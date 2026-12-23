package integrations

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// DynamicValKnownProvider is an optional MockMemDb capability supplying known
// values from the open test's inbound request and the staged mock set (Rule 1).
// Stores that implement this interface (such as MockManager or test doubles)
// provide O(1) known-value lookups directly into DynamicValOptions.
type DynamicValKnownProvider interface {
	// DynamicValKnownValue reports whether v is known from the open test's
	// inbound request or appears in >= 2 distinct recorded mocks of the set.
	DynamicValKnownValue(v string) bool
	// DynamicValRecordedValue reports whether v appears anywhere in the
	// recorded set of mocks (any mock, count >= 1).
	DynamicValRecordedValue(v string) bool
}

// DynamicValObservedChangingProvider is an optional MockMemDb capability
// reporting whether two or more recordings in the staged set already showed
// fieldName taking different values (Rule 3).
type DynamicValObservedChangingProvider interface {
	DynamicValObservedChanging(fieldName string) bool
}

type dynamicValCacheSlot struct{}

type dynamicValSetCache struct {
	mu          sync.RWMutex
	restageOnce sync.Once
	epoch       uint64
	built       bool
	whole       bool
	rev         uint64
	known       *dynamicval.KnownSet
	changing    map[string]bool
}

func (c *dynamicValSetCache) invalidate() {
	c.mu.Lock()
	c.epoch++
	c.built = false
	c.whole = false
	c.rev = 0
	c.known = nil
	c.changing = nil
	c.mu.Unlock()
}

func dbRevisionOf(db MockMemDb) (uint64, bool) {
	if r, ok := db.(interface{ Revision() uint64 }); ok {
		return r.Revision(), true
	}
	return StagingGenerationOf(db, "")
}

func (c *dynamicValSetCache) snapshot(db MockMemDb) (*dynamicval.KnownSet, map[string]bool) {
	rev, hasRev := dbRevisionOf(db)
	c.mu.RLock()
	startEpoch := c.epoch
	if c.built && (c.whole || !hasRev || c.rev == rev) {
		k, ch := c.known, c.changing
		c.mu.RUnlock()
		return k, ch
	}
	c.mu.RUnlock()

	known, changing, whole := buildDynamicValSnapshot(db)
	c.mu.Lock()
	// Avoid TOCTOU staleness: if invalidate() fired or a newer revision won
	// while we built unlocked, return what we built without overwriting cache.
	if c.epoch == startEpoch && (!c.built || !hasRev || rev >= c.rev) {
		c.built = true
		c.whole = whole
		c.rev = rev
		c.known = known
		c.changing = changing
	}
	c.mu.Unlock()
	return known, changing
}

// DynamicValOptions is the single shared constructor for dynamicval.Options
// across all protocol parsers. It wires:
//   - RecordedAt (leaving Now zero so MatchTimestamp checks UTC and local
//     timezones symmetrically on non-UTC hosts);
//   - Rule 1 known-value checks in ONE place (from DynamicValKnownProvider
//     when implemented by db, plus a lazy per-store cached KnownSet over the
//     staged recorded set invalidated via WhenRestaged);
//   - Rule 3 observed-changing field checks (from
//     DynamicValObservedChangingProvider when implemented by db, plus fields
//     that already varied across >= 2 recordings of the same operation in the
//     staged set).
//
// Building the recorded-set snapshot is strictly lazy (only executed if a miss
// actually consults dynamicval), adding zero overhead to exact hits.
func DynamicValOptions(db MockMemDb, recordedAt time.Time) dynamicval.Options {
	opts := dynamicval.Options{
		RecordedAt: recordedAt,
	}
	if db == nil {
		return opts
	}

	knownProv, hasKnownProv := db.(DynamicValKnownProvider)
	changeProv, hasChangeProv := db.(DynamicValObservedChangingProvider)

	// Per-store cache via Keep + WhenRestaged when supported; otherwise a
	// per-Options lazy cache so lightweight test stubs need no extra hooks.
	var cache *dynamicValSetCache
	if kept, ok := Keep(db, dynamicValCacheSlot{}, func() any {
		return &dynamicValSetCache{}
	}); ok {
		if c, ok := kept.(*dynamicValSetCache); ok {
			cache = c
			c.restageOnce.Do(func() {
				WhenRestaged(db, dynamicValCacheSlot{}, c.invalidate)
			})
		}
	}
	if cache == nil {
		cache = &dynamicValSetCache{}
	}

	opts.IsKnownValue = func(v string) bool {
		if hasKnownProv && knownProv.DynamicValKnownValue(v) {
			return true
		}
		ks, _ := cache.snapshot(db)
		return ks != nil && ks.ContainsSharedOrInbound(v)
	}
	opts.IsKnownRecordedValue = func(v string) bool {
		if hasKnownProv && knownProv.DynamicValRecordedValue(v) {
			return true
		}
		ks, _ := cache.snapshot(db)
		return ks != nil && ks.ContainsAny(v)
	}
	opts.IsObservedChanging = func(fieldName string) bool {
		if hasChangeProv && changeProv.DynamicValObservedChanging(fieldName) {
			return true
		}
		_, ch := cache.snapshot(db)
		if len(ch) == 0 {
			return false
		}
		norm := normalizeObservedFieldName(fieldName)
		if ch[norm] {
			return true
		}
		if stripped, ok := strings.CutPrefix(norm, "body."); ok {
			return ch[stripped]
		}
		return false
	}
	return opts
}

var dynamicValRecordedKinds = []models.Kind{
	models.HTTP,
	models.HTTP2,
	models.GRPC_EXPORT,
	models.Mongo,
	models.MySQL,
	models.Postgres,
	models.PostgresV2,
	models.PostgresV3,
	models.REDIS,
	models.KAFKA,
	models.DNS,
	models.Aerospike,
	models.GENERIC,
}

func buildDynamicValSnapshot(db MockMemDb) (*dynamicval.KnownSet, map[string]bool, bool) {
	ks := dynamicval.NewKnownSet()
	firstFieldVal := make(map[string]string)
	observedChanging := make(map[string]bool)
	mockSeq := 0
	indexMock := func(m *models.Mock) {
		if m == nil {
			return
		}
		mockSeq++
		// Use a unique sequential owner ID per mock instance rather than m.Name
		// because some kinds (e.g. PostgresV3Query) share a constant Mock.Name.
		mockKey := fmt.Sprintf("#%d", mockSeq)
		indexMockIntoKnownSet(ks, firstFieldVal, observedChanging, mockKey, m)
	}

	wholeAll := true
	wholeKinds := make(map[models.Kind]bool, len(dynamicValRecordedKinds))
	for _, kind := range dynamicValRecordedKinds {
		whole, err := RangeRecordedSet(db, kind, func(_ string, load func() (*models.Mock, error)) bool {
			m, lerr := load()
			if lerr == nil && m != nil {
				indexMock(m)
			}
			return true
		})
		if err == nil && whole {
			wholeKinds[kind] = true
		} else {
			wholeAll = false
		}
	}

	if !wholeAll {
		// Deduplicate only in-memory fallback pointers (never retaining
		// disk-streamed mocks from RangeRecordedSet above).
		seenPtrs := make(map[*models.Mock]struct{})
		indexFallback := func(m *models.Mock) {
			if m == nil || wholeKinds[m.Kind] {
				return
			}
			if _, dup := seenPtrs[m]; dup {
				return
			}
			seenPtrs[m] = struct{}{}
			indexMock(m)
		}
		if filtered, err := db.GetFilteredMocks(); err == nil {
			for _, m := range filtered {
				indexFallback(m)
			}
		}
		if unfiltered, err := db.GetUnFilteredMocks(); err == nil {
			for _, m := range unfiltered {
				indexFallback(m)
			}
		}
	}

	return ks, observedChanging, wholeAll
}

func isVolatileRecordedHeader(hdrName string) bool {
	low := strings.ToLower(strings.TrimSpace(hdrName))
	if low == "date" || low == "x-amz-date" || low == "cookie" || low == "set-cookie" {
		return true
	}
	return dynamicval.IsCredentialHeader(low) || dynamicval.IsCorrelationHeader(low)
}

func indexRecordedHeaders(ks *dynamicval.KnownSet, mockName string, headers map[string]string) {
	for k, v := range headers {
		// Never index rotating session credentials, correlation/trace headers,
		// or HTTP Date headers as shared "known entity" values across mocks,
		// otherwise a shared OAuth Bearer JWT or STS token reused by two mocks
		// would poison KnownSet and refuse credential rotation on replay.
		if isVolatileRecordedHeader(k) {
			continue
		}
		ks.AddRecorded(mockName, v)
		ks.AddRecordedTokensFromText(mockName, v)
	}
}

func indexMockIntoKnownSet(ks *dynamicval.KnownSet, firstVal map[string]string, changing map[string]bool, name string, m *models.Mock) {
	if req := m.Spec.HTTPReq; req != nil {
		ks.AddRecordedTokensFromText(name, req.URL)
		for _, v := range req.URLParams {
			ks.AddRecorded(name, v)
			ks.AddRecordedTokensFromText(name, v)
		}
		indexRecordedHeaders(ks, name, req.Header)
		ks.AddRecordedTokensFromText(name, req.Body)
		opKey := "http:" + string(req.Method) + ":" + stripQuery(req.URL)
		trackObservedJSONFields(opKey, req.Body, firstVal, changing)
	}
	if resp := m.Spec.HTTPResp; resp != nil {
		ks.AddRecordedTokensFromText(name, resp.Body)
	}
	if req := m.Spec.HTTP2Req; req != nil {
		ks.AddRecordedTokensFromText(name, req.URL)
		ks.AddRecorded(name, req.Authority)
		indexRecordedHeaders(ks, name, req.Headers)
		ks.AddRecordedTokensFromText(name, req.Body)
		opKey := "http2:" + string(req.Method) + ":" + req.Authority + ":" + stripQuery(req.URL)
		trackObservedJSONFields(opKey, req.Body, firstVal, changing)
	}
	if resp := m.Spec.HTTP2Resp; resp != nil {
		ks.AddRecordedTokensFromText(name, resp.Body)
	}
	if req := m.Spec.GRPCReq; req != nil {
		for _, v := range req.Headers.PseudoHeaders {
			ks.AddRecordedTokensFromText(name, v)
		}
		indexRecordedHeaders(ks, name, req.Headers.OrdinaryHeaders)
		ks.AddRecordedTokensFromText(name, req.Body.DecodedData)
		for _, msg := range req.AdditionalMessages {
			ks.AddRecordedTokensFromText(name, msg.DecodedData)
		}
	}
	if resp := m.Spec.GRPCResp; resp != nil {
		ks.AddRecordedTokensFromText(name, resp.Body.DecodedData)
		for _, msg := range resp.AdditionalMessages {
			ks.AddRecordedTokensFromText(name, msg.DecodedData)
		}
	}
	for _, p := range m.Spec.GenericRequests {
		for _, msg := range p.Message {
			ks.AddRecordedTokensFromText(name, msg.Data)
		}
	}
	for _, p := range m.Spec.GenericResponses {
		for _, msg := range p.Message {
			ks.AddRecordedTokensFromText(name, msg.Data)
		}
	}
	if len(m.Spec.MongoRequests) > 0 {
		if raw, err := json.Marshal(m.Spec.MongoRequests); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
	if len(m.Spec.MongoResponses) > 0 {
		if raw, err := json.Marshal(m.Spec.MongoResponses); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
	if len(m.Spec.MySQLRequests) > 0 {
		if raw, err := json.Marshal(m.Spec.MySQLRequests); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
	if len(m.Spec.MySQLResponses) > 0 {
		if raw, err := json.Marshal(m.Spec.MySQLResponses); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
	if len(m.Spec.PostgresRequestsV2) > 0 {
		if raw, err := json.Marshal(m.Spec.PostgresRequestsV2); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
	if len(m.Spec.PostgresResponsesV2) > 0 {
		if raw, err := json.Marshal(m.Spec.PostgresResponsesV2); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
	if m.Spec.PostgresV3 != nil {
		if raw, err := json.Marshal(m.Spec.PostgresV3); err == nil {
			ks.AddRecordedTokensFromText(name, string(raw))
		}
	}
}

func stripQuery(rawURL string) string {
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		return rawURL[:idx]
	}
	return rawURL
}

func trackObservedJSONFields(opKey, body string, firstVal map[string]string, changing map[string]bool) {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) < 2 || len(trimmed) > 65536 || trimmed[0] != '{' {
		return
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || len(obj) == 0 {
		return
	}
	walkObservedJSON(opKey, "", obj, 0, firstVal, changing)
}

func walkObservedJSON(opKey, prefix string, obj map[string]any, depth int, firstVal map[string]string, changing map[string]bool) {
	if depth > 6 {
		return
	}
	for k, v := range obj {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		switch tv := v.(type) {
		case string:
			if tv == "" {
				continue
			}
			normPath := normalizeObservedFieldName(path)
			mapKey := opKey + "|" + normPath
			if prev, exists := firstVal[mapKey]; !exists {
				firstVal[mapKey] = tv
			} else if prev != tv {
				// Record only the exact field path (not bare nested leaf names)
				// so a nested "meta.value" variation never leaks to top-level "value".
				changing[normPath] = true
			}
		case map[string]any:
			walkObservedJSON(opKey, path, tv, depth+1, firstVal, changing)
		}
	}
}

func normalizeObservedFieldName(fieldName string) string {
	return strings.ToLower(strings.TrimSpace(fieldName))
}
