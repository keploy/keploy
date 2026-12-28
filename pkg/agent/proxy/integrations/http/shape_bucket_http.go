package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"hash"
	"hash/fnv"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	httpShapeBucketMaxBodyBytes      = 64 << 10
	httpShapeBucketMaxJSONDepth      = 3
	httpShapeBucketMaxSlots          = 24
	httpShapeBucketRAMMinMocks       = 257
	httpShapeBucketBigShapeThreshold = 256
	httpShapeBucketWindow64          = 64
	httpShapeBucketSubKind           = 1
)

type httpBucketWriteClaimsSlot struct{}

type httpResidentByNameSlot struct{}

// httpResidentByNameCache caches the staging-scoped name->*models.Mock lookup
// for outside resident pools keyed by StagingGenerationOf + WhenRestaged so
// open-test resident fallbacks stay O(1) without rebuilding maps per call.
type httpResidentByNameCache struct {
	mu       sync.RWMutex
	built    bool
	stageGen uint64
	hooked   bool
	byName   map[string]*models.Mock
}

func (c *httpResidentByNameCache) reset() {
	c.mu.Lock()
	c.built = false
	c.stageGen = 0
	c.hooked = false
	c.byName = nil
	c.mu.Unlock()
}

func (c *httpResidentByNameCache) lookup(rootDb integrations.MockMemDb, name string) (*models.Mock, bool) {
	if c == nil || rootDb == nil || name == "" {
		return nil, false
	}
	curStageGen, hasStageGen := integrations.StagingGenerationOf(rootDb, models.HTTP)
	if !hasStageGen {
		return nil, false
	}
	c.mu.RLock()
	if c.built && c.stageGen == curStageGen {
		m := c.byName[name]
		c.mu.RUnlock()
		return m, true
	}
	c.mu.RUnlock()

	builtMap := make(map[string]*models.Mock, 32)
	add := func(list []*models.Mock) {
		for _, m := range list {
			if m != nil && m.Name != "" && httpMockIsOutsideForBucket(rootDb, m) {
				if _, exists := builtMap[m.Name]; !exists {
					builtMap[m.Name] = m
				}
			}
		}
	}
	if otPool, _, okOT := integrations.OutsideTestPool(rootDb, models.HTTP); okOT && len(otPool) > 0 {
		add(otPool)
	}
	if startup, sErr := rootDb.GetStartupMocks(); sErr == nil {
		add(startup)
	}
	if sess, sErr := rootDb.GetSessionScopedMocks(); sErr == nil {
		add(sess)
	}

	c.mu.Lock()
	if !c.built || c.stageGen != curStageGen {
		c.byName = builtMap
		c.stageGen = curStageGen
		c.built = true
		needHook := !c.hooked
		if needHook {
			c.hooked = true
		}
		m := c.byName[name]
		c.mu.Unlock()
		if needHook {
			integrations.WhenRestaged(rootDb, httpResidentByNameSlot{}, func() {
				c.reset()
			})
		}
		return m, true
	}
	m := c.byName[name]
	c.mu.Unlock()
	return m, true
}

func httpResidentByNameCacheFor(rootDb integrations.MockMemDb) *httpResidentByNameCache {
	if rootDb == nil {
		return nil
	}
	v, ok := integrations.Keep(rootDb, httpResidentByNameSlot{}, func() any {
		return &httpResidentByNameCache{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*httpResidentByNameCache)
	return c
}

// httpBucketWriteClaimsFor returns a dedicated per-store in-flight reservation
// set for ShapeBucketIndex giant/window write claims so 200 concurrent callers
// receive 200 distinct recordings in O(1) without colliding with
// outsidePauseClaimsFor in outside_pause_wiring.go.
func httpBucketWriteClaimsFor(mockDb integrations.MockMemDb) *httpOutsidePauseClaims {
	if mockDb == nil {
		return nil
	}
	v, ok := integrations.Keep(mockDb, httpBucketWriteClaimsSlot{}, func() any {
		return &httpOutsidePauseClaims{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*httpOutsidePauseClaims)
	return c
}

var (
	httpShapeBucketQueryCount    atomic.Int64
	httpShapeBucketSlowPathCount atomic.Int64
)

// HTTPShapeBucketQueryCount returns the cumulative number of ShapeBucketIndex
// Query calls issued by the HTTP/1.1 adapter (used in tests and diagnostics).
func HTTPShapeBucketQueryCount() int64 {
	return httpShapeBucketQueryCount.Load()
}

// HTTPShapeBucketSlowPathCount returns the cumulative number of calls that
// fell back past the HTTP/1.1 ShapeBucketIndex pre-walk gate.
func HTTPShapeBucketSlowPathCount() int64 {
	return httpShapeBucketSlowPathCount.Load()
}

// ResetHTTPShapeBucketCounters resets diagnostic query/slow-path counters for
// isolated benchmark and regression tests.
func ResetHTTPShapeBucketCounters() {
	httpShapeBucketQueryCount.Store(0)
	httpShapeBucketSlowPathCount.Store(0)
}

func httpRespEqualityDigest(resp *models.HTTPResp) (uint64, bool) {
	if resp == nil {
		return 0, false
	}
	h := fnv.New64a()
	var sc [4]byte
	sc[0] = byte(resp.StatusCode)
	sc[1] = byte(resp.StatusCode >> 8)
	_, _ = h.Write(sc[:2])
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(resp.EffectiveBody()))
	d := h.Sum64()
	if d == 0 {
		d = 1
	}
	return d, true
}

func allHTTPBucketUnsafeSlotsEphemeral(slots []integrations.ShapeBucketSlot) bool {
	for _, sl := range slots {
		if sl.Class == integrations.ShapeBucketSlotUnsafe && !isHTTPBucketUnsafeFieldName(sl.FieldName) {
			return false
		}
	}
	return true
}

type httpBucketSlotOrigin uint8

const (
	httpBucketFromPath httpBucketSlotOrigin = iota
	httpBucketFromQuery
	httpBucketFromBody
	httpBucketFromHeader
)

const (
	httpBucketNullSentinel  = "\x00null"
	httpBucketEmptySentinel = "\x00empty"
)

// isHTTPBucketSelectorHeader reports whether lowerKey is a non-auth HTTP
// request-meaning, conditional, or tenant-selector header that distinguishes
// responses and must participate in ShapeBucketIndex slots (excluding transport
// headers and client negotiation headers such as Accept).
func isHTTPBucketSelectorHeader(lowerKey string, headerNoise map[string][]string) bool {
	if lowerKey == "" || strings.HasPrefix(lowerKey, "keploy") {
		return false
	}
	for nk := range headerNoise {
		if strings.EqualFold(nk, lowerKey) {
			return false
		}
	}
	if models.IsRequestMeaningHeader(lowerKey) {
		return lowerKey != "content-type" && lowerKey != "x-amz-target"
	}
	switch lowerKey {
	case "if-none-match", "if-match",
		"x-tenant-id", "x-tenant", "x-org-id", "x-organization-id",
		"x-account-id", "x-workspace-id", "x-project-id",
		"x-customer-id", "x-user-id", "x-company-id":
		return true
	}
	return strings.HasPrefix(lowerKey, "x-tenant-") ||
		strings.HasPrefix(lowerKey, "x-org-") ||
		strings.HasPrefix(lowerKey, "x-account-") ||
		strings.HasPrefix(lowerKey, "x-workspace-")
}

func liveHasHTTPSelectorHeader(hdr map[string][]string, headerNoise map[string][]string) bool {
	for k := range hdr {
		if isHTTPBucketSelectorHeader(strings.ToLower(strings.TrimSpace(k)), headerNoise) {
			return true
		}
	}
	return false
}

func httpSelectorHeadersEqual(input *req, m *models.Mock, headerNoise map[string][]string) bool {
	if input == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	rec := m.Spec.HTTPReq.Header
	for k, vals := range input.header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isHTTPBucketSelectorHeader(lk, headerNoise) {
			continue
		}
		lv := strings.TrimSpace(strings.Join(vals, ","))
		found := false
		for rk, rv := range rec {
			if strings.EqualFold(strings.TrimSpace(rk), lk) {
				if strings.TrimSpace(rv) != lv {
					return false
				}
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for rk := range rec {
		lk := strings.ToLower(strings.TrimSpace(rk))
		if !isHTTPBucketSelectorHeader(lk, headerNoise) {
			continue
		}
		if len(input.header.Values(rk)) == 0 {
			hasLive := false
			for k := range input.header {
				if strings.EqualFold(strings.TrimSpace(k), lk) {
					hasLive = true
					break
				}
			}
			if !hasLive {
				return false
			}
		}
	}
	return true
}

func filterMocksByHTTPSelectorHeaders(input *req, cands []*models.Mock, headerNoise map[string][]string) []*models.Mock {
	if len(cands) <= 1 || input == nil || !liveHasHTTPSelectorHeader(input.header, headerNoise) {
		return cands
	}
	matched := make([]*models.Mock, 0, len(cands))
	for _, m := range cands {
		if httpSelectorHeadersEqual(input, m, headerNoise) {
			matched = append(matched, m)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	return cands
}

type httpBucketSlotKey struct {
	origin   httpBucketSlotOrigin
	pathIdx  int
	name     string // canonical field name, e.g. "path.2", "query.id", "body.user.email"
	rawKey   string // query key or dotted JSON path
	isUnsafe bool
}

type httpBucketLiveSpec struct {
	shape          string
	isWrite        bool
	isLockCall     bool
	winKey         string
	useCoarse      bool
	normPath       string
	coarsePathKey  string
	hostKey        string
	slotKeys       []httpBucketSlotKey
	liveSlots      []integrations.ShapeBucketSlot
	loginHash      uint64
	hasClockDate   bool
	hasDateSlot    bool
	hasUUIDSlot    bool
	hasUnsafeSlot  bool
	hasLockOwner   bool
	hasWeekdaySlot bool
	hasNonUUIDSafe bool
}

// isHTTPBucketUnsafeFieldName flags HTTP request field names whose values the
// matcher allows to vary across calls (ephemeral request/trace IDs, counters,
// measured latencies/durations, nonces).
func isHTTPBucketUnsafeFieldName(fieldName string) bool {
	if isOutsideCounterFieldPath(fieldName) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if i := strings.LastIndexByte(low, '.'); i >= 0 {
		low = low[i+1:]
	}
	switch low {
	case "nonce", "salt", "csrf", "csrf_token", "xsrf", "state",
		"request_id", "requestid", "req_id", "reqid",
		"correlation_id", "correlationid", "trace_id", "traceid", "span_id", "spanid",
		"idempotency_key", "idempotencykey", "dedup_key", "dedupkey",
		"latency", "latency_ms", "duration", "duration_ms", "elapsed", "elapsed_ms",
		"rtt", "rtt_ms", "took", "took_ms":
		return true
	}
	return false
}

func isHTTPBucketLockOwnerFieldName(fieldName string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if i := strings.LastIndexByte(low, '.'); i >= 0 {
		low = low[i+1:]
	}
	switch low {
	case "locked_by", "lockedby", "holder_identity", "holderidentity",
		"lock_owner", "lockowner", "lock_holder", "lockholder",
		"lock_host", "lockhost", "lease_holder", "leaseholder",
		"lease_owner", "leaseowner", "scheduler_instance_id", "sched_instance_id",
		"instance_name", "instancename":
		return true
	}
	return false
}

func isHTTPBucketWeekdayField(fieldName string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if i := strings.LastIndexByte(low, '.'); i >= 0 {
		low = low[i+1:]
	}
	switch low {
	case "dow", "wday", "isodow", "weekday", "day_of_week", "dayofweek", "week_day", "day_name", "dayname":
		return true
	}
	return false
}

func isHTTPBucketWeekdayToken(trimmed string) bool {
	switch strings.ToLower(strings.TrimSpace(trimmed)) {
	case "mon", "tue", "tues", "wed", "thu", "thur", "thurs", "fri", "sat", "sun",
		"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday":
		return true
	}
	return false
}

// httpBucketValueLooksLikeDate reports whether a scalar HTTP field value looks
// like a calendar date, timestamp, or dated text so it is classified as
// ShapeBucketSlotDate rather than splitting a static equality bucket.
func httpBucketValueLooksLikeDate(trimmed string) bool {
	if len(trimmed) < 6 {
		return false
	}
	return isClockDateOrTimeToken(trimmed) || normalizeDatedPathSegment(trimmed) != ""
}

// classifyHTTPBucketSlot assigns one HTTP request field to Plain, UUID, Date,
// or Unsafe symmetrically for both live requests and recorded mocks (never
// depending on whether a recording happens to have a bare receipt). On writes,
// weekday fields stay Plain (exact-indexed) so any unrecorded weekday write
// fails closed in O(1) via ShapeBucketQueryNeverRecorded without window scans.
func classifyHTTPBucketSlot(fieldName, val string, isNull, forceUnsafe, isWrite bool) integrations.ShapeBucketSlot {
	slot := integrations.ShapeBucketSlot{
		FieldName:      fieldName,
		Value:          val,
		IsNullOrAbsent: isNull,
	}
	if forceUnsafe {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isHTTPBucketUnsafeFieldName(fieldName) || isHTTPBucketLockOwnerFieldName(fieldName) || (!isWrite && isHTTPBucketWeekdayField(fieldName)) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isNull {
		slot.Class = integrations.ShapeBucketSlotPlain
		return slot
	}
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		slot.IsNullOrAbsent = true
		slot.Class = integrations.ShapeBucketSlotPlain
		return slot
	}
	if dynamicval.IsMeasuredEqualValue(fieldName, trimmed) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed) ||
		dynamicval.IsULID(trimmed) || dynamicval.IsObjectID(trimmed) || dynamicval.IsKSUID(trimmed) {
		slot.Class = integrations.ShapeBucketSlotUUID
		return slot
	}
	if httpBucketValueLooksLikeDate(trimmed) {
		slot.Class = integrations.ShapeBucketSlotDate
		return slot
	}
	slot.Class = integrations.ShapeBucketSlotPlain
	return slot
}

func flattenHTTPBucketJSON(raw []byte) (vals map[string]string, nulls map[string]bool, unsafes map[string]bool, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil, nil, true
	}
	if len(trimmed) > httpShapeBucketMaxBodyBytes || trimmed[0] != '{' {
		return nil, nil, nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, nil, nil, false
	}
	vals = make(map[string]string, len(doc))
	nulls = make(map[string]bool)
	unsafes = make(map[string]bool)

	var walk func(prefix string, obj map[string]any, depth int) bool
	walk = func(prefix string, obj map[string]any, depth int) bool {
		if depth > httpShapeBucketMaxJSONDepth {
			return false
		}
		for k, v := range obj {
			if len(vals)+len(nulls)+len(unsafes) > httpShapeBucketMaxSlots {
				return false
			}
			fullKey := k
			if prefix != "" {
				fullKey = prefix + "." + k
			}
			switch tv := v.(type) {
			case nil:
				nulls[fullKey] = true
			case string:
				vals[fullKey] = tv
			case json.Number:
				vals[fullKey] = tv.String()
			case bool:
				vals[fullKey] = strconv.FormatBool(tv)
			case map[string]any:
				if !walk(fullKey, tv, depth+1) {
					return false
				}
			case []any:
				// Flatten single-element JSON arrays (len<=1) by element index
				// so everyday single-item lists like {"ids":["<uuid>"]} or
				// {"items":[{"sku":"A","qty":1}]} use ShapeBucketIndex directly
				// with zero reordering ambiguity; multi-element arrays (len>1)
				// route to httpArrayRouteIndex which preserves both exact order
				// and order-insensitive full-matcher forwarding.
				if len(tv) > 1 {
					return false
				}
				if len(tv) == 0 {
					vals[fullKey] = "\x00empty_array\x00"
					continue
				}
				for i, elem := range tv {
					if len(vals)+len(nulls)+len(unsafes) > httpShapeBucketMaxSlots {
						return false
					}
					elemKey := fullKey + "[" + strconv.Itoa(i) + "]"
					switch ev := elem.(type) {
					case nil:
						nulls[elemKey] = true
					case string:
						vals[elemKey] = ev
					case json.Number:
						vals[elemKey] = ev.String()
					case bool:
						vals[elemKey] = strconv.FormatBool(ev)
					case map[string]any:
						if !walk(elemKey, ev, depth+1) {
							return false
						}
					default:
						return false
					}
				}
			default:
				unsafes[fullKey] = true
			}
		}
		return true
	}
	if !walk("", doc, 0) {
		return nil, nil, nil, false
	}
	return vals, nulls, unsafes, true
}

func httpBucketLoginHash(hdr map[string]string, body string) uint64 {
	if len(hdr) == 0 {
		return 0
	}
	lowerH := make(map[string]string, 4)
	for k, v := range hdr {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "cookie" || models.IsRequestLoginHeader(lk) {
			if tv := strings.TrimSpace(v); tv != "" {
				lowerH[lk] = tv
			}
		}
	}
	if len(lowerH) == 0 {
		return 0
	}
	person := models.RequestPersonIdentity(lowerH, body)
	h := fnv.New64a()
	if person != "" {
		_, _ = h.Write([]byte("P:"))
		_, _ = h.Write([]byte(person))
		return h.Sum64()
	}
	names := make([]string, 0, len(lowerH))
	for lk := range lowerH {
		names = append(names, lk)
	}
	sort.Strings(names)
	_, _ = h.Write([]byte("H:"))
	for _, lk := range names {
		_, _ = h.Write([]byte(lk))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(lowerH[lk]))
		_, _ = h.Write([]byte{0})
	}
	return h.Sum64()
}

func httpBucketLoginHashFromHeader(hdr map[string][]string, body string) uint64 {
	if len(hdr) == 0 {
		return 0
	}
	flat := make(map[string]string, len(hdr))
	for k, vals := range hdr {
		if len(vals) > 0 {
			flat[k] = vals[0]
		}
	}
	return httpBucketLoginHash(flat, body)
}

func httpPathSegmentIsDynamic(seg string) bool {
	if seg == "" {
		return false
	}
	if dynamicval.IsUUID(seg) || dynamicval.IsUUIDNoDash(seg) ||
		httpBucketValueLooksLikeDate(seg) || dynamicval.IsWrappedOrBareStructuredID(seg) ||
		isHTTPBucketWeekdayToken(seg) {
		return true
	}
	hasDigit := false
	for i := 0; i < len(seg); i++ {
		if seg[i] >= '0' && seg[i] <= '9' {
			hasDigit = true
			break
		}
	}
	// Any segment with digits (plain numbers, order-N, 12-hex, private IPs,
	// batch numbers) is dynamic under coarse URL bucketing.
	return hasDigit
}

func httpRespEchoesAnyExtractedID(respBody string, slots []integrations.ShapeBucketSlot) bool {
	if respBody == "" || len(slots) == 0 {
		return false
	}
	lowResp := strings.ToLower(respBody)
	for _, s := range slots {
		if s.IsNullOrAbsent || s.Class == integrations.ShapeBucketSlotDate || s.Class == integrations.ShapeBucketSlotUnsafe {
			continue
		}
		if isHTTPBucketUnsafeFieldName(s.FieldName) {
			continue
		}
		v := strings.TrimSpace(s.Value)
		if len(v) < 2 {
			continue
		}
		if strings.Contains(lowResp, strings.ToLower(v)) {
			return true
		}
	}
	return false
}

// httpBucketWeekdayMatchesTime reports whether val (ISO 1..7 Mon..Sun, Go 0..6
// Sun..Sat, or English weekday name/abbreviation) matches t in zone.
func httpBucketWeekdayMatchesTime(val string, t time.Time, zone *time.Location) bool {
	if t.IsZero() {
		return false
	}
	if zone != nil {
		t = t.In(zone)
	}
	wd := t.Weekday()
	iso := (int(wd)+6)%7 + 1 // Monday=1 .. Sunday=7
	low := strings.ToLower(strings.TrimSpace(val))
	if low == "" {
		return false
	}
	if low == strconv.Itoa(iso) || (wd == time.Sunday && low == "0") {
		return true
	}
	full := strings.ToLower(wd.String())
	return low == full || (len(full) >= 3 && low == full[:3])
}

// httpParseCalendarDate extracts a calendar date (YYYY-MM-DD in UTC midnight)
// from a date or timestamp token (including prefixed/suffixed path segments
// such as "2026-12-28.csv"), returning ok=false when no calendar date is found.
func httpParseCalendarDate(val string) (time.Time, bool) {
	s := strings.TrimSpace(val)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		if dt, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return dt, true
		}
	}
	if p := integrations.ParseShapeBucketDate(s, 0); p.Kind != 0 && p.DayEpoch != 0 {
		return time.Unix(int64(p.DayEpoch)*86400, 0).UTC(), true
	}
	return time.Time{}, false
}

// httpMovedCalendarDateFromDiffs returns the live calendar date carried by any
// moved calendar-day date/timestamp diff in diffs (requiring recDay != liveDay),
// or ok=false when diffs carry no moved date.
func httpMovedCalendarDateFromDiffs(diffs []strictField) (time.Time, bool) {
	for _, f := range diffs {
		if f.diff.Path == "path" {
			rSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "/"), "/")
			lSegs := strings.Split(strings.Trim(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "/"), "/")
			if len(rSegs) == len(lSegs) {
				for i := range rSegs {
					if rSegs[i] == lSegs[i] {
						continue
					}
					rd, rok := httpParseCalendarDate(rSegs[i])
					ld, lok := httpParseCalendarDate(lSegs[i])
					if rok && lok && !rd.Equal(ld) {
						return ld, true
					}
				}
			}
			continue
		}
		if f.diff.Path == "query" {
			rq, rErr := url.ParseQuery(strings.TrimPrefix(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected)), "?"))
			lq, lErr := url.ParseQuery(strings.TrimPrefix(strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual)), "?"))
			if rErr == nil && lErr == nil {
				for k, lVals := range lq {
					if len(lVals) == 0 {
						continue
					}
					rVals := rq[k]
					if len(rVals) == 0 || rVals[0] == lVals[0] {
						continue
					}
					rd, rok := httpParseCalendarDate(rVals[0])
					ld, lok := httpParseCalendarDate(lVals[0])
					if rok && lok && !rd.Equal(ld) {
						return ld, true
					}
				}
			}
			continue
		}
		rv := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Expected))
		lv := strings.TrimSpace(unquoteStrictDiffVal(f.diff.Actual))
		if rv == "" || lv == "" || rv == lv {
			continue
		}
		rd, rok := httpParseCalendarDate(rv)
		ld, lok := httpParseCalendarDate(lv)
		if rok && lok && !rd.Equal(ld) {
			return ld, true
		}
	}
	return time.Time{}, false
}

// httpInputMovedDateMatchesWeekday reports whether input vs m carries a moved
// calendar date (in query or path) whose weekday matches liveVal.
func httpInputMovedDateMatchesWeekday(input *req, m *models.Mock, liveVal string) bool {
	if input == nil || input.url == nil || m == nil || m.Spec.HTTPReq == nil {
		return false
	}
	recPath, recQuery := recordedStrictURL(m)
	liveQuery := input.url.Query()
	for k, lVals := range liveQuery {
		if len(lVals) == 0 {
			continue
		}
		rVals := recQuery[k]
		if len(rVals) == 0 || rVals[0] == lVals[0] {
			continue
		}
		rd, rok := httpParseCalendarDate(rVals[0])
		ld, lok := httpParseCalendarDate(lVals[0])
		if rok && lok && !rd.Equal(ld) {
			if httpBucketWeekdayMatchesTime(liveVal, ld, nil) {
				return true
			}
		}
	}
	rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
	lSegs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
	if len(rSegs) == len(lSegs) {
		for i := range rSegs {
			if rSegs[i] == lSegs[i] {
				continue
			}
			rd, rok := httpParseCalendarDate(rSegs[i])
			ld, lok := httpParseCalendarDate(lSegs[i])
			if rok && lok && !rd.Equal(ld) {
				if httpBucketWeekdayMatchesTime(liveVal, ld, nil) {
					return true
				}
			}
		}
	}
	return false
}

// httpBucketWeekdayMatchesLiveDate checks whether a live weekday value matches
// the calendar weekday of any actual live date slot (never falling back to now
// when the live request carries no date).
func httpBucketWeekdayMatchesLiveDate(val string, liveSlots []integrations.ShapeBucketSlot) bool {
	for _, sl := range liveSlots {
		if sl.Class != integrations.ShapeBucketSlotDate || sl.IsNullOrAbsent {
			continue
		}
		if dt, ok := httpParseCalendarDate(sl.Value); ok {
			if httpBucketWeekdayMatchesTime(val, dt, nil) {
				return true
			}
		}
	}
	return false
}

// httpOwnCoarsePathCouldMatch reports whether an open test's own recording on
// recPath could legitimately match livePath via a dynamic UUID or date path
// segment (never hijacking foreign plain-number, order-N, or 12-hex calls).
func httpOwnCoarsePathCouldMatch(recPath, livePath string) bool {
	if recPath == livePath {
		return true
	}
	rSegs := strings.Split(strings.Trim(recPath, "/"), "/")
	lSegs := strings.Split(strings.Trim(livePath, "/"), "/")
	if len(rSegs) != len(lSegs) {
		return false
	}
	for i := range rSegs {
		if rSegs[i] == lSegs[i] {
			continue
		}
		rIsDyn := reSegUUID.MatchString(rSegs[i]) || dynamicval.IsUUID(rSegs[i]) || dynamicval.IsUUIDNoDash(rSegs[i]) || httpBucketValueLooksLikeDate(rSegs[i])
		lIsDyn := reSegUUID.MatchString(lSegs[i]) || dynamicval.IsUUID(lSegs[i]) || dynamicval.IsUUIDNoDash(lSegs[i]) || httpBucketValueLooksLikeDate(lSegs[i])
		if !rIsDyn || !lIsDyn {
			return false
		}
	}
	return true
}

// buildHTTPBucketLiveSpec extracts the canonical staging-scoped shape key and
// classified live slots for an incoming HTTP/1.1 request. Never embeds view
// coordinates, pointers, or live request values in Shape.
func buildHTTPBucketLiveSpec(
	input *req,
	live destination,
	exactWinKey string,
	coarseWinKey string,
	exactGiant bool,
	autoURLDynamic bool,
	exactMatch bool,
	headerNoise map[string][]string,
) (httpBucketLiveSpec, bool) {
	if input == nil || input.url == nil {
		return httpBucketLiveSpec{}, false
	}
	lowPath := strings.ToLower(input.url.Path)
	if strings.Contains(lowPath, "/token") || strings.Contains(lowPath, "/oauth") ||
		strings.Contains(lowPath, "/login") || strings.Contains(lowPath, "/signin") {
		return httpBucketLiveSpec{}, false
	}
	bodyVals, bodyNulls, bodyUnsafes, okBody := flattenHTTPBucketJSON(input.body)
	if !okBody {
		return httpBucketLiveSpec{}, false
	}

	var keys []httpBucketSlotKey
	var liveSlots []integrations.ShapeBucketSlot

	isWrite := !isReadOnlyHTTPInput(input)
	normPath := normalizeExactPath(input.url.Path)
	useCoarse := (coarseWinKey != "" && coarseWinKey != exactWinKey && !exactGiant) ||
		(coarseWinKey == "" && !exactGiant && strings.ContainsRune(idKey(input.method, input.url.Path), 0))
	if useCoarse {
		segs := strings.Split(strings.Trim(input.url.Path, "/"), "/")
		for i, seg := range segs {
			if httpPathSegmentIsDynamic(seg) {
				name := "path." + strconv.Itoa(i)
				keys = append(keys, httpBucketSlotKey{
					origin:  httpBucketFromPath,
					pathIdx: i,
					name:    name,
				})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, seg, false, false, isWrite))
			}
		}
	}

	q := input.url.Query()
	if len(q) > 0 {
		qNames := make([]string, 0, len(q))
		for k := range q {
			qNames = append(qNames, k)
		}
		sort.Strings(qNames)
		for _, k := range qNames {
			vals := q[k]
			name := "query." + k
			if len(vals) > 1 {
				// Multi-value query params carry ordered/multi-element
				// semantics; let the full HTTP matcher compare them directly.
				return httpBucketLiveSpec{}, false
			}
			v := ""
			if len(vals) == 1 {
				v = vals[0]
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromQuery, name: name, rawKey: k})
			if v == "" {
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, httpBucketEmptySentinel, false, false, isWrite))
			} else {
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, v, false, false, isWrite))
			}
		}
	}

	if len(bodyVals)+len(bodyNulls)+len(bodyUnsafes) > 0 {
		bNames := make([]string, 0, len(bodyVals)+len(bodyNulls)+len(bodyUnsafes))
		seen := make(map[string]struct{}, len(bodyVals)+len(bodyNulls)+len(bodyUnsafes))
		for k := range bodyVals {
			seen[k] = struct{}{}
			bNames = append(bNames, k)
		}
		for k := range bodyNulls {
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				bNames = append(bNames, k)
			}
		}
		for k := range bodyUnsafes {
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				bNames = append(bNames, k)
			}
		}
		sort.Strings(bNames)
		_, isJSONRPC := bodyVals["jsonrpc"]
		for _, k := range bNames {
			name := "body." + k
			// JSON-RPC root id beside "jsonrpc" is an ephemeral correlation id.
			if bodyUnsafes[k] || (isJSONRPC && k == "id") {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k, isUnsafe: true})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", false, true, isWrite))
				continue
			}
			if bodyNulls[k] {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, httpBucketNullSentinel, false, false, isWrite))
				continue
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
			bv := bodyVals[k]
			if bv == "" {
				bv = httpBucketEmptySentinel
			}
			liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, bv, false, false, isWrite))
		}
	}

	if len(input.header) > 0 {
		hVals := make(map[string]string, len(input.header))
		for k, vals := range input.header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if !isHTTPBucketSelectorHeader(lk, headerNoise) {
				continue
			}
			if len(vals) > 1 {
				return httpBucketLiveSpec{}, false
			}
			v := ""
			if len(vals) == 1 {
				v = strings.TrimSpace(vals[0])
			}
			hVals[lk] = v
		}
		if len(hVals) > 0 {
			hNames := make([]string, 0, len(hVals))
			for lk := range hVals {
				hNames = append(hNames, lk)
			}
			sort.Strings(hNames)
			for _, lk := range hNames {
				name := "hdr." + lk
				hv := hVals[lk]
				if hv == "" {
					hv = httpBucketEmptySentinel
				}
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromHeader, name: name, rawKey: lk})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, hv, false, false, isWrite))
			}
		}
	}

	if len(keys) == 0 || len(keys) > httpShapeBucketMaxSlots {
		return httpBucketLiveSpec{}, false
	}

	routeKey := exactWinKey
	if useCoarse {
		routeKey = coarseWinKey
	}
	if routeKey == "" {
		if useCoarse {
			routeKey = idKey(input.method, input.url.Path)
		} else {
			routeKey = input.method + ":" + input.url.Path
		}
	}

	var schemaB strings.Builder
	for i, k := range keys {
		if i > 0 {
			schemaB.WriteByte('\x1f')
		}
		schemaB.WriteString(k.name)
	}
	amzTarget := ""
	if input.header != nil {
		amzTarget = strings.TrimSpace(input.header.Get("X-Amz-Target"))
	}
	hostKey := strings.ToLower(strings.TrimSpace(live.host))
	if hostKey == "" {
		hostKey = strings.ToLower(strings.TrimSpace(live.key))
	}
	shape := strings.Join([]string{
		"h1b",
		input.method,
		routeKey,
		hostKey,
		amzTarget,
		boolTag(exactMatch),
		boolTag(isWrite),
		boolTag(hasURLRedaction()),
		schemaB.String(),
	}, "\x00")

	hasDateSlot := false
	hasUUIDSlot := false
	hasUnsafeSlot := false
	hasLockOwner := false
	hasWeekdaySlot := false
	hasNonUUIDSafe := false
	for _, sl := range liveSlots {
		if isHTTPBucketLockOwnerFieldName(sl.FieldName) {
			hasLockOwner = true
		}
		if isHTTPBucketWeekdayField(sl.FieldName) {
			hasWeekdaySlot = true
		}
		switch sl.Class {
		case integrations.ShapeBucketSlotDate:
			hasDateSlot = true
		case integrations.ShapeBucketSlotUUID:
			hasUUIDSlot = true
		case integrations.ShapeBucketSlotUnsafe:
			hasUnsafeSlot = true
		case integrations.ShapeBucketSlotPlain:
			hasNonUUIDSafe = true
		}
	}

	return httpBucketLiveSpec{
		shape:          shape,
		isWrite:        isWrite,
		isLockCall:     httpInputIsLockRenewal(input),
		winKey:         routeKey,
		useCoarse:      useCoarse,
		normPath:       normPath,
		coarsePathKey:  idKey(input.method, input.url.Path),
		hostKey:        hostKey,
		slotKeys:       keys,
		liveSlots:      liveSlots,
		loginHash:      httpBucketLoginHashFromHeader(input.header, string(input.body)),
		hasClockDate:   requestHasClockDateOrTime(input),
		hasDateSlot:    hasDateSlot,
		hasUUIDSlot:    hasUUIDSlot,
		hasUnsafeSlot:  hasUnsafeSlot,
		hasLockOwner:   hasLockOwner,
		hasWeekdaySlot: hasWeekdaySlot,
		hasNonUUIDSafe: hasNonUUIDSafe,
	}, true
}

func httpNoiseAffectsRequest(noise []string) bool {
	for _, k := range noise {
		lk := strings.ToLower(strings.TrimSpace(k))
		if strings.HasPrefix(lk, "header.") {
			continue
		}
		return true
	}
	return false
}

func httpReqBodyNoiseAllLockDynamic(noise map[string][]string) bool {
	if len(noise) == 0 {
		return true
	}
	for k := range noise {
		if isHTTPBucketLockOwnerFieldName(k) || integrations.HasLockOwnerOrTimeField(k) {
			continue
		}
		return false
	}
	return true
}

func httpMockHasPIIMasks(m *models.Mock) bool {
	if m == nil {
		return false
	}
	md := m.Spec.Metadata
	return md[mocknoise.PIIMetadataKey] != "" || md[mocknoise.PIIFieldsMetadataKey] != "" || md[mocknoise.RedactionMetadataKey] != ""
}

// extractHTTPShapeBucketRecord extracts one HTTP/1.1 recording's slots,
// data-bearing flag, answer hash, echo-ID flag, and login hash aligned to
// spec.slotKeys.
func extractHTTPShapeBucketRecord(m *models.Mock, spec httpBucketLiveSpec, headerNoise map[string][]string) integrations.ShapeBucketExtracted {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	if hasVariables(m) || httpNoiseAffectsRequest(m.Noise) ||
		(len(m.Spec.ReqBodyNoise) > 0 && (!spec.isLockCall || !httpReqBodyNoiseAllLockDynamic(m.Spec.ReqBodyNoise))) ||
		len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) || httpMockHasPIIMasks(m) {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	req := m.Spec.HTTPReq
	var recPath string
	var recQuery url.Values
	if u, err := url.Parse(req.URL); err == nil && u != nil {
		recPath = u.Path
		recQuery = u.Query()
	} else {
		recPath = req.URL
	}
	if len(recQuery) == 0 && len(req.URLParams) > 0 {
		recQuery = make(url.Values, len(req.URLParams))
		for k, v := range req.URLParams {
			recQuery.Set(k, v)
		}
	}
	var recPathSegs []string
	if spec.useCoarse {
		recPathSegs = strings.Split(strings.Trim(recPath, "/"), "/")
	}

	rawBody := recordedBody(req)
	bodyVals, bodyNulls, bodyUnsafes, okBody := flattenHTTPBucketJSON(rawBody)
	if !okBody {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}

	expectedQuery := make(map[string]struct{}, len(spec.slotKeys))
	expectedBody := make(map[string]struct{}, len(spec.slotKeys))
	expectedHeader := make(map[string]struct{}, len(spec.slotKeys))
	for _, sk := range spec.slotKeys {
		switch sk.origin {
		case httpBucketFromQuery:
			expectedQuery[sk.rawKey] = struct{}{}
		case httpBucketFromBody:
			expectedBody[sk.rawKey] = struct{}{}
		case httpBucketFromHeader:
			expectedHeader[sk.rawKey] = struct{}{}
		}
	}
	for k := range recQuery {
		if _, ok := expectedQuery[k]; !ok {
			return integrations.ShapeBucketExtracted{Undecided: true}
		}
	}
	for k := range bodyVals {
		if _, ok := expectedBody[k]; !ok {
			return integrations.ShapeBucketExtracted{Undecided: true}
		}
	}
	for k := range bodyNulls {
		if _, ok := expectedBody[k]; !ok {
			return integrations.ShapeBucketExtracted{Undecided: true}
		}
	}
	for k := range bodyUnsafes {
		if _, ok := expectedBody[k]; !ok {
			return integrations.ShapeBucketExtracted{Undecided: true}
		}
	}
	recHeaders := make(map[string]string, len(req.Header))
	for k, v := range req.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isHTTPBucketSelectorHeader(lk, headerNoise) {
			continue
		}
		if _, ok := expectedHeader[lk]; !ok {
			return integrations.ShapeBucketExtracted{Undecided: true}
		}
		recHeaders[lk] = strings.TrimSpace(v)
	}

	resp := httpRespOf(m)
	hasData := resp == nil || !isHTTPPureReceiptResponse(resp)
	_, isJSONRPC := bodyVals["jsonrpc"]

	slots := make([]integrations.ShapeBucketSlot, len(spec.slotKeys))
	for i, sk := range spec.slotKeys {
		switch sk.origin {
		case httpBucketFromPath:
			if sk.pathIdx < 0 || sk.pathIdx >= len(recPathSegs) {
				return integrations.ShapeBucketExtracted{Undecided: true}
			}
			slots[i] = classifyHTTPBucketSlot(sk.name, recPathSegs[sk.pathIdx], false, sk.isUnsafe, spec.isWrite)
		case httpBucketFromQuery:
			vals, exists := recQuery[sk.rawKey]
			if len(vals) > 1 {
				return integrations.ShapeBucketExtracted{Undecided: true}
			}
			if !exists {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, sk.isUnsafe, spec.isWrite)
			} else if len(vals) == 0 || vals[0] == "" {
				slots[i] = classifyHTTPBucketSlot(sk.name, httpBucketEmptySentinel, false, sk.isUnsafe, spec.isWrite)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, vals[0], false, sk.isUnsafe, spec.isWrite)
			}
		case httpBucketFromBody:
			if sk.isUnsafe || bodyUnsafes[sk.rawKey] || (isJSONRPC && sk.rawKey == "id") {
				slots[i] = classifyHTTPBucketSlot(sk.name, bodyVals[sk.rawKey], false, true, spec.isWrite)
			} else if bodyNulls[sk.rawKey] {
				slots[i] = classifyHTTPBucketSlot(sk.name, httpBucketNullSentinel, false, false, spec.isWrite)
			} else if v, ok := bodyVals[sk.rawKey]; ok {
				if v == "" {
					v = httpBucketEmptySentinel
				}
				slots[i] = classifyHTTPBucketSlot(sk.name, v, false, false, spec.isWrite)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false, spec.isWrite)
			}
		case httpBucketFromHeader:
			if v, ok := recHeaders[sk.rawKey]; ok {
				if v == "" {
					v = httpBucketEmptySentinel
				}
				slots[i] = classifyHTTPBucketSlot(sk.name, v, false, false, spec.isWrite)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false, spec.isWrite)
			}
		}
	}

	var flags integrations.ShapeBucketRecFlags
	if !m.TestModeInfo.IsFiltered {
		flags |= integrations.ShapeBucketRecOutside
	}
	if hasData {
		flags |= integrations.ShapeBucketRecHasData
	}
	var ansHash uint64
	if resp != nil {
		if httpRespEchoesAnyExtractedID(resp.EffectiveBody(), slots) {
			flags |= integrations.ShapeBucketRecEchoesID
		}
		if d, okD := httpRespEqualityDigest(resp); okD {
			ansHash = d
		}
	}

	return integrations.ShapeBucketExtracted{
		Slots:         slots,
		AnswerHasData: hasData,
		AnswerHash:    ansHash,
		LoginHash:     httpBucketLoginHash(req.Header, string(rawBody)),
		Flags:         flags,
	}
}

type httpShapeBucketOutcome uint8

const (
	httpBucketFallback httpShapeBucketOutcome = iota
	httpBucketRefuse
	httpBucketNarrowed
	httpBucketNarrowedRepeatableRead
)

// isHTTPBeforeFirstTest reports whether replay is currently before the first
// test window (app startup).
func isHTTPBeforeFirstTest(mockDb integrations.MockMemDb) bool {
	if mockDb == nil {
		return false
	}
	if b, ok := mockDb.(integrations.BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	return integrations.MarkCallRound(mockDb).BeforeFirstTest()
}

// httpMockIsOutsideForBucket reports whether m is an outside-every-test
// recording eligible for the staging-scoped outside ShapeBucketIndex. Outside
// recordings frequently carry lifetime: perTest (IsFiltered == true) on disk
// while still belonging to no test window, so rootDb's authoritative
// IsOutsideEveryTestRecording check takes precedence over IsFiltered.
func httpMockIsOutsideForBucket(rootDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if !m.TestModeInfo.IsFiltered {
		return true
	}
	return rootDb != nil && integrations.IsOutsideEveryTestRecording(rootDb, m)
}

// httpBucketMockHasDifferentShapeKeys reports whether m carries a plain JSON
// body or query parameter key absent from spec.slotKeys, so recordings of a
// different request shape on the same route are not appended to this shape's
// undecidedRecs list.
func httpBucketMockHasDifferentShapeKeys(m *models.Mock, spec httpBucketLiveSpec) bool {
	if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || httpNoiseAffectsRequest(m.Noise) ||
		len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Correlations) > 0 || httpMockHasPIIMasks(m) {
		return false
	}
	req := m.Spec.HTTPReq
	var recQuery url.Values
	if u, err := url.Parse(req.URL); err == nil && u != nil {
		recQuery = u.Query()
	}
	if len(recQuery) == 0 && len(req.URLParams) > 0 {
		recQuery = make(url.Values, len(req.URLParams))
		for k, v := range req.URLParams {
			recQuery.Set(k, v)
		}
	}
	rawBody := recordedBody(req)
	bodyVals, _, bodyUnsafes, okBody := flattenHTTPBucketJSON(rawBody)
	if !okBody {
		return false
	}
	if len(recQuery) == 0 && len(bodyVals) == 0 && len(bodyUnsafes) == 0 {
		return false
	}
	for k := range recQuery {
		found := false
		for _, sk := range spec.slotKeys {
			if sk.origin == httpBucketFromQuery && sk.rawKey == k {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	for k := range bodyVals {
		found := false
		for _, sk := range spec.slotKeys {
			if sk.origin == httpBucketFromBody && sk.rawKey == k {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	for k := range bodyUnsafes {
		found := false
		for _, sk := range spec.slotKeys {
			if sk.origin == httpBucketFromBody && sk.rawKey == k {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

func httpBucketMockMatchesRoute(rootDb integrations.MockMemDb, m *models.Mock, method string, liveDest destination, spec httpBucketLiveSpec, livePath string) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	// Staging-scoped outside index never ingests per-test owned mocks.
	if !httpMockIsOutsideForBucket(rootDb, m) {
		return false
	}
	if string(m.Spec.HTTPReq.Method) != method {
		return false
	}
	if !sameDestination(liveDest, recordedDestination(m)) {
		return false
	}
	recPath, _ := recordedStrictURL(m)
	if spec.useCoarse {
		return idKey(method, recPath) == spec.coarsePathKey
	}
	return recPath == livePath
}

// streamHTTPResidentOutsideMocks yields the unfiltered resident outside mocks
// matching spec's route from rootDb (never perTestMocks, never rd.pass1).
func streamHTTPResidentOutsideMocks(
	rootDb integrations.MockMemDb,
	method string,
	liveDest destination,
	spec httpBucketLiveSpec,
	livePath string,
	visit func(*models.Mock) bool,
) error {
	if rootDb == nil {
		return nil
	}
	seen := make(map[string]struct{}, 128)
	emit := func(list []*models.Mock) bool {
		for _, m := range list {
			if m == nil {
				continue
			}
			if !httpBucketMockMatchesRoute(rootDb, m, method, liveDest, spec, livePath) {
				continue
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					continue
				}
				seen[m.Name] = struct{}{}
			}
			if !visit(m) {
				return false
			}
		}
		return true
	}
	if startup, err := rootDb.GetStartupMocks(); err == nil {
		if !emit(startup) {
			return nil
		}
	}
	if otPool, _, ok := integrations.OutsideTestPool(rootDb, models.HTTP); ok && len(otPool) > 0 {
		if !emit(otPool) {
			return nil
		}
	}
	if sess, err := rootDb.GetSessionScopedMocks(); err == nil {
		if !emit(sess) {
			return nil
		}
	}
	return nil
}

// httpBucketLiveDateMatchesAnyRecordedDay reports whether every date slot in
// liveSlots appears with the exact same calendar day in idx.
func httpBucketLiveDateMatchesAnyRecordedDay(idx *integrations.ShapeBucketIndex, liveSlots []integrations.ShapeBucketSlot) bool {
	if idx == nil {
		return true
	}
	checked := false
	for p, sl := range liveSlots {
		if !idx.PosIsDate(p) {
			continue
		}
		parsed := integrations.ParseShapeBucketDate(sl.Value, 0)
		if parsed.Kind == 0 || parsed.DayEpoch == 0 {
			return true
		}
		checked = true
		if len(idx.ProbeDateDayRange(p, parsed.DayEpoch, parsed.DayEpoch)) == 0 {
			return false
		}
	}
	return checked
}

// httpInputIsLockRenewal delegates distributed lock/lease classification to
// the shared two-tier integrations.ClassifyLockShape helper (computed once per
// call with zero local lock-field allow-lists).
func httpInputIsLockRenewal(input *req) bool {
	if input == nil || input.url == nil || isReadOnlyHTTPInput(input) {
		return false
	}
	return integrations.ClassifyLockShape(input.url.RequestURI(), string(input.body))
}

// loadHTTPShapeBucketIndex applies the shared ShapeBucketIndex entry guard:
// exact matching armed, not keploy mock replay, not own-repeat, and a complete
// non-truncated index with more than 256 recordings of this shape.
func loadHTTPShapeBucketIndex(
	ctx context.Context,
	mockDb, rootDb integrations.MockMemDb,
	cfg integrations.ShapeBucketConfig,
) (*integrations.ShapeBucketIndex, bool) {
	if mockDb == nil || !integrations.ExactMatching(mockDb) ||
		httpExactMatchingSuppressed(mockDb) || httpExactMatchingSuppressed(rootDb) ||
		integrations.MockReplaySession(mockDb) || integrations.MockReplaySession(rootDb) ||
		integrations.OwnRepeat(mockDb) || integrations.OwnRepeat(rootDb) {
		return nil, false
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, mockDb, cfg)
	if err != nil || idx == nil || !idx.Complete || idx.Truncated || idx.NumRecs <= 256 {
		return nil, false
	}
	return idx, true
}

func (h *HTTP) tryHTTPShapeBucketLookup(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	residentMocks []*models.Mock,
	perTestMocks []*models.Mock,
	exactWinKey string,
	coarseWinKey string,
	exactGiant bool,
	coarseGiant bool,
	outsideTest bool,
	openOnly bool,
	refusedOnly bool,
	fallbackOnly bool,
	autoURLDynamic bool,
	schemaNoiseStrict bool,
	mockCorrelation bool,
	headerNoise map[string][]string,
	userBodyNoise map[string][]string,
	urlNoise []string,
) (httpShapeBucketOutcome, []*models.Mock, string) {
	if ctx.Err() != nil || mockDb == nil || input == nil || input.url == nil {
		return httpBucketFallback, nil, ""
	}
	if openOnly || refusedOnly || fallbackOnly || isDryMatch(ctx) ||
		schemaNoiseStrict || envrewrite.Active(ctx) ||
		len(userBodyNoise) > 0 || len(urlNoise) > 0 {
		return httpBucketFallback, nil, ""
	}
	rootDb := unwrapHTTPRootMockDb(mockDb)
	if !integrations.ExactMatching(mockDb) ||
		httpExactMatchingSuppressed(mockDb) || httpExactMatchingSuppressed(rootDb) ||
		integrations.MockReplaySession(mockDb) || integrations.MockReplaySession(rootDb) ||
		integrations.OwnRepeat(mockDb) || integrations.OwnRepeat(rootDb) {
		return httpBucketFallback, nil, ""
	}
	if sched := integrations.RecordedWindowScheduleOf(rootDb); sched == nil || sched.Len() == 0 {
		return httpBucketFallback, nil, ""
	}
	liveDest := liveDestination(ctx, input)
	exactMatch := provenswitch.On() && integrations.ExactServing(mockDb)
	spec, specOK := buildHTTPBucketLiveSpec(input, liveDest, exactWinKey, coarseWinKey, exactGiant, autoURLDynamic, exactMatch, headerNoise)
	isLockInput := httpInputIsLockRenewal(input)
	useGiant := exactGiant || (coarseGiant && coarseWinKey != "")
	if outsideTest && !exactGiant && !spec.hasDateSlot && !isLockInput && len(input.body) == 0 && len(residentMocks) <= 256 && outsideReadCannotMatchDifferentPath(ctx, mockDb, input, urlNoise) {
		return httpBucketFallback, nil, ""
	}
	if !useGiant && !integrations.WindowKindActive(rootDb, models.HTTP) && len(residentMocks) <= 256 {
		return httpBucketFallback, nil, ""
	}
	if !specOK {
		return h.tryHTTPUnplannableArrayBatchedFallback(
			ctx, input, mockDb, rootDb, residentMocks, perTestMocks,
			liveDest, exactWinKey, useGiant, outsideTest, headerNoise,
		)
	}

	defer integrations.BeginWindowCall(rootDb)()

	resCache := httpResidentByNameCacheFor(rootDb)
	var resByName map[string]*models.Mock
	resByNameBuilt := false
	addResMap := func(list []*models.Mock) {
		for _, m := range list {
			if m != nil && m.Name != "" && httpMockIsOutsideForBucket(rootDb, m) {
				if _, exists := resByName[m.Name]; !exists {
					resByName[m.Name] = m
				}
			}
		}
	}
	lookupResidentByName := func(name string) *models.Mock {
		if len(residentMocks) == 0 {
			if m, cached := resCache.lookup(rootDb, name); cached {
				return m
			}
		}
		if !resByNameBuilt {
			resByNameBuilt = true
			resByName = make(map[string]*models.Mock, len(residentMocks)+8)
			addResMap(residentMocks)
			if len(residentMocks) == 0 {
				if otPool, _, okOT := integrations.OutsideTestPool(rootDb, models.HTTP); okOT && len(otPool) > 0 {
					addResMap(otPool)
				}
			}
			if startup, sErr := rootDb.GetStartupMocks(); sErr == nil {
				addResMap(startup)
			}
			if sess, sErr := rootDb.GetSessionScopedMocks(); sErr == nil {
				addResMap(sess)
			}
		}
		return resByName[name]
	}

	livePath := input.url.Path
	amzTarget := ""
	if input.header != nil {
		amzTarget = strings.TrimSpace(input.header.Get(amzTargetHeader))
	}
	reqKeys := RequestKeysOf(input.method, livePath, amzTarget, spec.useCoarse)

	streamResidentFn := func(_ context.Context, visit func(*models.Mock) bool) error {
		return streamHTTPResidentOutsideMocks(rootDb, input.method, liveDest, spec, livePath, visit)
	}
	// Always build from the WHOLE staged set across all pauses (never the
	// call's view or app-start filtered window) via RangeAllRecordedSetByKeys
	// -> RangeAllRecordedSet, falling back to off-heap + resident streaming
	// only on synthetic test DBs that implement neither recorded-set ranger.
	streamFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		seen := make(map[string]struct{}, 128)
		stopped := false
		var loadErr error
		emitOne := func(m *models.Mock) bool {
			if sctx.Err() != nil {
				stopped = true
				return false
			}
			if !httpBucketMockMatchesRoute(rootDb, m, input.method, liveDest, spec, livePath) {
				return true
			}
			if httpBucketMockHasDifferentShapeKeys(m, spec) {
				return true
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					return true
				}
				seen[m.Name] = struct{}{}
			}
			if !visit(m) {
				stopped = true
				return false
			}
			return true
		}
		if len(reqKeys) > 0 {
			usedKeys, kErr := integrations.RangeAllRecordedSetByKeys(rootDb, models.HTTP, reqKeys, func(_ string, load func() (*models.Mock, error)) bool {
				if sctx.Err() != nil {
					stopped = true
					return false
				}
				m, lErr := load()
				if lErr != nil {
					loadErr = lErr
					stopped = true
					return false
				}
				if m == nil {
					return true
				}
				return emitOne(m)
			})
			if kErr != nil {
				return kErr
			}
			if loadErr != nil {
				return loadErr
			}
			if sctx.Err() != nil {
				return sctx.Err()
			}
			if stopped {
				return nil
			}
			if usedKeys {
				return nil
			}
		}
		wholeAll, aErr := integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
			if sctx.Err() != nil {
				stopped = true
				return false
			}
			m, lErr := load()
			if lErr != nil {
				loadErr = lErr
				stopped = true
				return false
			}
			if m == nil {
				return true
			}
			return emitOne(m)
		})
		if aErr != nil {
			return aErr
		}
		if loadErr != nil {
			return loadErr
		}
		if sctx.Err() != nil {
			return sctx.Err()
		}
		if stopped {
			return nil
		}
		if wholeAll {
			return nil
		}
		if useGiant {
			err := integrations.StreamWindowOffHeapCohortPartitioned(
				rootDb,
				models.HTTP,
				[]string{spec.winKey},
				512,
				nil,
				func(chunk []*models.Mock) bool {
					for _, m := range chunk {
						if !emitOne(m) {
							return false
						}
					}
					return true
				},
				nil,
				nil,
			)
			if err != nil {
				return err
			}
			if sctx.Err() != nil {
				return sctx.Err()
			}
			if stopped {
				return nil
			}
		}
		if err := streamHTTPResidentOutsideMocks(rootDb, input.method, liveDest, spec, livePath, emitOne); err != nil {
			return err
		}
		return sctx.Err()
	}

	// HTTP/1.1 leaves UUIDSafeInView at default false (never refuses new UUID
	// reads on same day or app start; posPreferUUID still narrows recorded
	// UUIDs to their own recordings).
	cfg := integrations.ShapeBucketConfig{
		Kind:           models.HTTP,
		SubKind:        httpShapeBucketSubKind,
		IsWrite:        spec.isWrite,
		UUIDSafeInView: false,
		Shape:          spec.shape,
		Stream:         streamFn,
		StreamResident: streamResidentFn,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			ex := extractHTTPShapeBucketRecord(m, spec, headerNoise)
			if httpMockIsOutsideForBucket(rootDb, m) {
				ex.Flags |= integrations.ShapeBucketRecOutside
			}
			return ex
		},
	}
	idx, indexUsable := loadHTTPShapeBucketIndex(ctx, mockDb, rootDb, cfg)
	if !indexUsable {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	// Ask the open test's own recordings before consulting the staging outside
	// index: exact fitting own mocks win immediately, non-fitting weekday own
	// mocks never force a full outside walk, and unused dynamic/changed own
	// mocks are preserved in fallbackOwn so refusals narrow only to them.
	var exactOwn []*models.Mock
	var fallbackOwn []*models.Mock
	if !outsideTest && len(perTestMocks) > 0 {
		liveCoarse := idKey(input.method, input.url.Path)
		livePerTest := integrations.WithoutSpent(mockDb, perTestMocks)
		for _, pm := range livePerTest {
			if pm == nil || pm.Kind != models.HTTP || pm.Spec.HTTPReq == nil {
				continue
			}
			isOwn := integrations.OwnedByOpenTest(mockDb, pm) && !integrations.IsOutsideEveryTestRecording(mockDb, pm)
			if !isOwn {
				continue
			}
			if string(pm.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if !sameDestination(liveDest, recordedDestination(pm)) {
				continue
			}
			recPath, _ := recordedStrictURL(pm)
			if recPath == input.url.Path {
				used := integrations.IsRecordingUsed(mockDb, pm)
				if !isReadOnlyHTTPInput(input) && used {
					continue
				}
				if isLockInput {
					exactOwn = append(exactOwn, pm)
					continue
				}
				recEx := extractHTTPShapeBucketRecord(pm, spec, headerNoise)
				if recEx.Undecided || len(recEx.Slots) != len(spec.liveSlots) {
					fallbackOwn = append(fallbackOwn, pm)
					continue
				}
				allEqual := true
				plainMismatch := false
				ownDateMoved := false
				for p, liveSl := range spec.liveSlots {
					if liveSl.Class == integrations.ShapeBucketSlotDate && strings.TrimSpace(liveSl.Value) != strings.TrimSpace(recEx.Slots[p].Value) {
						ownDateMoved = true
						break
					}
				}
				for p, liveSl := range spec.liveSlots {
					lv := strings.TrimSpace(liveSl.Value)
					rv := strings.TrimSpace(recEx.Slots[p].Value)
					if lv == rv || isHTTPBucketUnsafeFieldName(liveSl.FieldName) {
						continue
					}
					if !spec.isWrite && liveSl.Class == integrations.ShapeBucketSlotDate {
						continue
					}
					if !spec.isWrite && isHTTPBucketWeekdayField(liveSl.FieldName) {
						if ownDateMoved && httpBucketWeekdayMatchesLiveDate(lv, spec.liveSlots) {
							continue
						}
						// An open test's own unused recording stays eligible
						// with a new weekday (weekday refusal applies only to
						// outside recordings).
						allEqual = false
						continue
					}
					if liveSl.Class == integrations.ShapeBucketSlotPlain {
						plainMismatch = true
					}
					allEqual = false
				}
				if allEqual {
					exactOwn = append(exactOwn, pm)
					continue
				}
				if !used && (spec.isWrite || !plainMismatch) {
					fallbackOwn = append(fallbackOwn, pm)
				}
				continue
			}
			if idKey(input.method, recPath) == liveCoarse &&
				httpOwnCoarsePathCouldMatch(recPath, input.url.Path) &&
				!integrations.IsRecordingUsed(mockDb, pm) {
				fallbackOwn = append(fallbackOwn, pm)
			}
		}
	}
	if len(exactOwn) > 0 {
		return httpBucketNarrowed, exactOwn, ""
	}
	wClaims := httpBucketWriteClaimsFor(mockDb)
	claimFallbackOwnOrRefuse := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if len(fallbackOwn) == 0 {
			return httpBucketRefuse, nil, ""
		}
		if wClaims != nil {
			for _, pm := range fallbackOwn {
				if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) {
					continue
				}
				if wClaims.tryReserve(pm.Name) {
					return httpBucketNarrowed, []*models.Mock{pm}, pm.Name
				}
			}
			return httpBucketRefuse, nil, ""
		}
		return httpBucketNarrowed, fallbackOwn, ""
	}
	refuseOrFallback := claimFallbackOwnOrRefuse

	hasDroppedForSize := false
	hasUnsafeOrDroppedIDPos := false
	if indexUsable {
		for p := 0; p < idx.NumSlots; p++ {
			if idx.PosDroppedForSize(p) {
				hasDroppedForSize = true
				hasUnsafeOrDroppedIDPos = true
			}
			if p < len(spec.liveSlots) {
				sl := spec.liveSlots[p]
				if sl.Class == integrations.ShapeBucketSlotUnsafe &&
					!idx.PosIsDate(p) &&
					!isHTTPBucketUnsafeFieldName(sl.FieldName) &&
					!isHTTPBucketLockOwnerFieldName(sl.FieldName) && !isHTTPBucketWeekdayField(sl.FieldName) &&
					!spec.slotKeys[p].isUnsafe {
					if idx.PosUnsafe(p) && !idx.PosPreferUUID(p) {
						hasUnsafeOrDroppedIDPos = true
					}
				}
			}
		}
	}
	shapeAllAnswersEqual := indexUsable && idx.AllAnswersEqual && !idx.AllEchoID

	curPause, pauseSched, hasPause := integrations.CurrentPauseIndex(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	dateChanged := spec.hasDateSlot && (!indexUsable || !httpBucketLiveDateMatchesAnyRecordedDay(idx, spec.liveSlots))
	beforeFirst := isHTTPBeforeFirstTest(mockDb)
	candidatePauseVisible := func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if integrations.RefusesAnswer(mockDb, m) {
			return false
		}
		if !hasPause || pauseSched == nil || beforeFirst {
			return true
		}
		if integrations.OwnedByOpenTest(mockDb, m) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
			return true
		}
		recPause, placed := integrations.RecordingPauseIndex(pauseSched, m)
		if !placed {
			return true
		}
		if outsideTest {
			if !dateChanged && !spec.hasUUIDSlot {
				return true
			}
			return recPause == curPause || recPause == 0
		}
		if spec.hasUUIDSlot && dateChanged {
			return recPause <= curPause
		}
		return true
	}

	outClaims := outsidePauseClaimsFor(mockDb)
	isWriteSpent := func(name string) bool {
		if name == "" {
			return false
		}
		if wClaims != nil && wClaims.isReserved(name) {
			return true
		}
		if outClaims != nil && outClaims.isReserved(name) {
			return true
		}
		return integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name})
	}

	livePerson := ""
	if spec.loginHash != 0 {
		liveH := buildLiveHeaderLower(input.header)
		livePerson = models.RequestPersonIdentity(liveH, string(input.body))
	}

	// Compare every hydrated candidate against the live request's login
	// identity and every slot before handing a narrowed slice to match.go.
	sawUndecided := false
	var undecidedCands []*models.Mock
	var undecidedSeen map[string]struct{}
	undecidedOverflow := false
	recordUndecided := func(m *models.Mock) {
		if m == nil || !candidatePauseVisible(m) {
			return
		}
		if spec.isWrite && isWriteSpent(m.Name) {
			return
		}
		if m.Name != "" {
			if undecidedSeen == nil {
				undecidedSeen = make(map[string]struct{}, 8)
			}
			if _, dup := undecidedSeen[m.Name]; dup {
				return
			}
			undecidedSeen[m.Name] = struct{}{}
		}
		if len(undecidedCands) >= httpShapeBucketWindow64 {
			undecidedOverflow = true
			return
		}
		undecidedCands = append(undecidedCands, m)
	}
	resolveUndecidedOrFallback := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if undecidedOverflow {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		if !outsideTest && len(fallbackOwn) > 0 {
			return claimFallbackOwnOrRefuse()
		}
		if len(undecidedCands) > 0 {
			return httpBucketNarrowed, undecidedCands, ""
		}
		return httpBucketRefuse, nil, ""
	}
	liveHasTimeOfDayDate := func(slots []integrations.ShapeBucketSlot) bool {
		for _, sl := range slots {
			if sl.Class != integrations.ShapeBucketSlotDate {
				continue
			}
			v := strings.TrimSpace(sl.Value)
			if strings.Contains(v, ":") {
				return true
			}
			if len(v) >= 9 && len(v) <= 16 {
				allDigits := true
				for i := 0; i < len(v); i++ {
					if v[i] < '0' || v[i] > '9' {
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
	candidateFitsLive := func(m *models.Mock, allowUUIDSameDay, allowEphemeralOnly, requireExactDate bool) bool {
		if m == nil || !httpBucketMockMatchesRoute(rootDb, m, input.method, liveDest, spec, livePath) {
			return false
		}
		recEx := extractHTTPShapeBucketRecord(m, spec, headerNoise)
		if recEx.Undecided {
			sawUndecided = true
			recordUndecided(m)
			return false
		}
		if len(recEx.Slots) != len(spec.liveSlots) {
			return false
		}
		if spec.loginHash != 0 {
			if recEx.LoginHash != 0 && recEx.LoginHash != spec.loginHash {
				return false
			}
			if livePerson != "" {
				if recPerson := h.cachedMockPerson(m); recPerson != "" && recPerson != livePerson {
					return false
				}
			}
		}
		for p, liveSl := range spec.liveSlots {
			lv := strings.TrimSpace(liveSl.Value)
			rv := strings.TrimSpace(recEx.Slots[p].Value)
			if isHTTPBucketUnsafeFieldName(liveSl.FieldName) {
				if allowEphemeralOnly || spec.isWrite {
					continue
				}
			}
			if spec.isWrite && liveSl.Class == integrations.ShapeBucketSlotUnsafe &&
				strings.EqualFold(liveSl.FieldName, "body.id") && bytes.Contains(input.body, []byte(`"jsonrpc"`)) {
				continue
			}
			if !spec.isWrite && !requireExactDate && ((indexUsable && idx.PosIsDate(p)) || liveSl.Class == integrations.ShapeBucketSlotDate) &&
				httpBucketValueLooksLikeDate(lv) && httpBucketValueLooksLikeDate(rv) {
				continue
			}
			if lv == rv {
				continue
			}
			if !spec.isWrite && isHTTPBucketWeekdayField(liveSl.FieldName) {
				// Read with recorded ID + moved date + weekday matching live
				// date returns the recorded ID's own row; never falls back to
				// opts.Now when the request has no moved date.
				if dateChanged && httpBucketWeekdayMatchesLiveDate(lv, spec.liveSlots) {
					continue
				}
				return false
			}
			if !spec.isWrite && allowUUIDSameDay && !dateChanged &&
				(liveSl.Class == integrations.ShapeBucketSlotUUID || dynamicval.IsWrappedOrBareStructuredID(lv)) &&
				(dynamicval.IsUUID(rv) || dynamicval.IsUUIDNoDash(rv) || dynamicval.IsWrappedOrBareStructuredID(rv)) {
				continue
			}
			if spec.isWrite {
				// HTTP/1.1 query lock-owner diffs are always refused by
				// strict_dynamicval (matching v3.13.23 address lock renewals).
				if spec.slotKeys[p].origin == httpBucketFromQuery && isHTTPBucketLockOwnerFieldName(liveSl.FieldName) {
					return false
				}
				isDateCol := (indexUsable && idx.PosIsDate(p)) || liveSl.Class == integrations.ShapeBucketSlotDate
				// Echo-ID writes never accept a different non-date ID, and
				// open-test data-bearing writes never accept a different
				// non-date value; equal recorded IDs (with or without a moved
				// date) still match cleanly above via lv == rv.
				if !isDateCol && (recEx.Flags&integrations.ShapeBucketRecEchoesID != 0 || (recEx.AnswerHasData && !outsideTest)) {
					return false
				}
				// Frozen shared admit list alone decides every differing column.
				opts := integrations.DynamicValOptions(mockDb, recordedTimestampOf(m))
				if opts.Now.IsZero() {
					opts.Now = now
				}
				if opts.AppZone == nil {
					opts.AppZone = httpAppZoneOf(ctx)
				}
				fieldName := httpWriteAdmitFieldName(input, liveSl.FieldName)
				opts.FieldName = fieldName
				if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, opts) {
					continue
				}
			}
			return false
		}
		return true
	}

	// Always hydrate through live store lookup (HydrateWindowMockByName checks
	// resident memory first in O(1) and returns the live pointer -- zero stale
	// global cache pointers across UpdateUnFilteredMock).
	hydrateOne := func(name string) (*models.Mock, error) {
		if name == "" {
			return nil, nil
		}
		windowSupported := false
		if useGiant {
			if mk, hErr := integrations.HydrateWindowMockByName(mockDb, models.HTTP, []string{spec.winKey}, name); hErr != nil || mk != nil {
				return mk, hErr
			}
			if _, ok := rootDb.(integrations.WindowMockByNameLoader); ok {
				windowSupported = true
			}
		} else {
			if mk, supported, lErr := integrations.LoadWindowMockByName(mockDb, models.HTTP, name); supported {
				windowSupported = true
				if lErr != nil || mk != nil {
					return mk, lErr
				}
			}
		}
		if m := lookupResidentByName(name); m != nil {
			return m, nil
		}
		// When MockManager's O(1) LoadWindowMockByName returned nil and the
		// mock is not resident, it is hidden/refused in the current view (e.g.
		// a later-pause mock while an earlier test is open); never fall back
		// to an O(N) RangeAllRecordedSet disk scan per candidate.
		if windowSupported {
			return nil, nil
		}
		if !useGiant {
			if mk, hErr := integrations.HydrateWindowMockByName(mockDb, models.HTTP, []string{spec.winKey}, name); hErr == nil && mk != nil {
				return mk, nil
			}
		}
		var fromAll *models.Mock
		_, _ = integrations.RangeAllRecordedSet(rootDb, func(rName string, load func() (*models.Mock, error)) bool {
			if rName != name {
				return true
			}
			if mk, lErr := load(); lErr == nil && mk != nil {
				fromAll = mk
			}
			return false
		})
		return fromAll, nil
	}

	// Unusable index (Truncated, dropped-for-size, or incomplete during swap):
	// run ONE shared coalesced fallback per exact live key via
	// RunShapeBucketSharedFallbackWithOpts so concurrent callers never walk the
	// shape per caller. Never refuses on an unusable index, and for writes
	// collects candidate names without reserving inside the shared closure so
	// each caller independently claims its own unspent recording.
	runUnusableSharedFallback := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		extra := spec.winKey
		if outsideTest {
			extra += "|out"
		}
		if beforeFirst {
			extra += "|boot"
		}
		fbOpts := integrations.ShapeBucketFallbackOpts{
			LoginHash:        spec.loginHash,
			ExtraKey:         extra,
			CurPause:         curPause,
			HasCurPause:      hasPause,
			PresentPauseOnly: spec.isWrite && outsideTest,
		}
		if !spec.isWrite {
			sameDayUUIDRead := outsideTest && !dateChanged && !spec.hasWeekdaySlot && spec.hasUUIDSlot
			picked, _, fbErr := integrations.RunShapeBucketSharedFallbackWithOpts[*models.Mock](
				ctx, rootDb, models.HTTP, spec.shape, spec.liveSlots, now, httpAppZoneOf(ctx), fbOpts, nil,
				func(sctx context.Context) (*models.Mock, error) {
					var found *models.Mock
					var uuidFallback *models.Mock
					sErr := streamFn(sctx, func(m *models.Mock) bool {
						if sctx.Err() != nil {
							return false
						}
						if m == nil {
							return true
						}
						if candidateFitsLive(m, false, false, false) {
							found = m
							return false
						}
						if sameDayUUIDRead && uuidFallback == nil && candidateFitsLive(m, true, false, false) {
							uuidFallback = m
						}
						return true
					})
					if found == nil {
						found = uuidFallback
					}
					if sErr != nil && found == nil {
						return nil, sErr
					}
					return found, nil
				},
			)
			if fbErr == nil && picked != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
			}
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}

		names, _, fbErr := integrations.RunShapeBucketSharedFallbackWithOpts[[]string](
			ctx, rootDb, models.HTTP, spec.shape, spec.liveSlots, now, httpAppZoneOf(ctx), fbOpts, nil,
			func(sctx context.Context) ([]string, error) {
				var matched []string
				sErr := streamFn(sctx, func(m *models.Mock) bool {
					if sctx.Err() != nil {
						return false
					}
					if m == nil || m.Name == "" {
						return true
					}
					if isWriteSpent(m.Name) || integrations.IsRecordingUsed(mockDb, m) {
						return true
					}
					if !candidateFitsLive(m, false, false, false) {
						return true
					}
					matched = append(matched, m.Name)
					return len(matched) < httpShapeBucketWindow64
				})
				if sErr != nil && len(matched) == 0 {
					return nil, sErr
				}
				return matched, nil
			},
		)
		if fbErr == nil {
			for _, name := range names {
				if isWriteSpent(name) {
					continue
				}
				if wClaims != nil && !wClaims.tryReserve(name) {
					continue
				}
				m, hErr := hydrateOne(name)
				if hErr == nil && m != nil && !integrations.IsRecordingUsed(mockDb, m) && candidateFitsLive(m, false, false, false) {
					return httpBucketNarrowed, []*models.Mock{m}, name
				}
				if wClaims != nil {
					wClaims.unreserve(name)
				}
			}
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	if hasDroppedForSize {
		return runUnusableSharedFallback()
	}

	isLockRenewal := spec.isLockCall
	refuseUnclear := integrations.ShapeBucketRefuseUnclearOff
	if spec.isWrite {
		// Refuse unclear write columns in gap/open and always for lock
		// renewals (including wrong lock names at app start); ordinary writes
		// at app start match v3.13.23.
		if !beforeFirst || isLockRenewal {
			refuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
		}
	} else if !beforeFirst {
		// On HTTP/1.1 reads after app start, v3.13.23 refuses non-UUID entity
		// IDs (order-N, 12-hex, private IP) while posPreferUUID keeps UUID &
		// sess:<uuid> unrefused on the same day.
		refuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
	}
	refuseUnknownUUID := false
	if spec.isWrite {
		if !outsideTest && idx.AllAnswersHaveData {
			refuseUnknownUUID = true
		} else if idx.AllEchoID {
			refuseUnknownUUID = true
		}
	} else if !beforeFirst && spec.hasDateSlot && dateChanged {
		refuseUnknownUUID = true
	}

	qOpts := integrations.ShapeBucketQueryOpts{
		Now:               now,
		AppZone:           httpAppZoneOf(ctx),
		LoginHash:         spec.loginHash,
		CurPause:          curPause,
		HasCurPause:       hasPause,
		BeforeFirstTest:   beforeFirst,
		PresentPauseOnly:  false,
		RefuseUnclear:     refuseUnclear,
		RefuseUnknownUUID: refuseUnknownUUID,
		BaseDynamicOpts:   integrations.DynamicValOptions(mockDb, time.Time{}),
	}
	qCount := httpShapeBucketQueryCount.Add(1)
	if h.Logger != nil && (qCount == 1 || qCount == 10 || qCount == 100 || qCount%200 == 0) {
		h.Logger.Info("HTTP ShapeBucketIndex queried",
			zap.Int64("query_calls", qCount),
			zap.Int64("slow_path_calls", httpShapeBucketSlowPathCount.Load()),
			zap.String("method", input.method),
			zap.Bool("giant", useGiant),
			zap.Bool("outside", outsideTest))
	}

	// Fast deterministic date-window refusal for writes whose date column is
	// outside the 402-day bare-receipt window of both now and every recorded
	// day in the index (zero disk hydrations for far-past/far-future dates).
	if spec.isWrite && spec.hasDateSlot && !beforeFirst && len(fallbackOwn) == 0 {
		nowDay := integrations.ParseShapeBucketDate(now.UTC().Format("2006-01-02"), 0).DayEpoch
		if nowDay != 0 {
			for p, sl := range spec.liveSlots {
				if !idx.PosIsDate(p) {
					continue
				}
				parsed := integrations.ParseShapeBucketDate(sl.Value, 0)
				if parsed.Kind == 0 || parsed.DayEpoch == 0 {
					continue
				}
				diffNow := parsed.DayEpoch - nowDay
				if diffNow < 0 {
					diffNow = -diffNow
				}
				if diffNow > 402 {
					if hits, complete := idx.ProbeDateDayRangeComplete(p, parsed.DayEpoch-402, parsed.DayEpoch+402); complete && len(hits) == 0 {
						return refuseOrFallback()
					}
				}
			}
		}
	}

	ephemeralEqualRead := !spec.isWrite && !spec.useCoarse && shapeAllAnswersEqual && allHTTPBucketUnsafeSlotsEphemeral(spec.liveSlots)

	// Bounded MaxLooks: 64 parity-read candidate selection (preferring matching
	// login identity via the shared index, bounded to 64 hydrations).
	pickFirstParityRead := func(allowUUIDSameDay, allowEphemeralOnly bool) *models.Mock {
		limit := idx.NumRecs
		if limit > httpShapeBucketWindow64 {
			limit = httpShapeBucketWindow64
		}
		for rIdx := uint32(0); rIdx < uint32(limit); rIdx++ {
			name := idx.RecName(rIdx)
			if name == "" {
				continue
			}
			if picked, hErr := hydrateOne(name); hErr == nil && picked != nil && candidateFitsLive(picked, allowUUIDSameDay, allowEphemeralOnly, false) {
				return picked
			}
		}
		return nil
	}

	// Parity-first terminal decision applied identically across small (<=256)
	// and big (>256) cohorts after a definitive miss (NeverRecorded or
	// MaxLooks:64 terminal exhaustion).
	terminalParityDecision := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if sawUndecided {
			return resolveUndecidedOrFallback()
		}
		if len(fallbackOwn) > 0 {
			return claimFallbackOwnOrRefuse()
		}
		if !spec.isWrite {
			if ephemeralEqualRead && idx.NumRecs > 0 {
				if picked := pickFirstParityRead(false, true); picked != nil {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
				}
			}
			sameDayUUIDRead := outsideTest && !dateChanged && !spec.hasWeekdaySlot && spec.hasUUIDSlot
			if sameDayUUIDRead && idx.NumRecs > 0 {
				if picked := pickFirstParityRead(true, false); picked != nil {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
				}
			}
		}
		return refuseOrFallback()
	}

	claimTerminalRefusal := func(o integrations.ShapeBucketClaimOutcome) bool {
		return o == integrations.ShapeBucketClaimOutcomeWindowEnded ||
			o == integrations.ShapeBucketClaimOutcomeNoCandidates ||
			o == integrations.ShapeBucketClaimOutcomeSkippedAll
	}

	// Shared MaxLooks: 64 ordered claim window via ClaimNextOrderedDetailed
	// (no own window loop or counter). Handles both reads (RepeatableRead=true,
	// isSpent=nil) and bare-receipt writes (live isWriteSpent + atomic wClaims).
	claimOrderedWindow := func(sig [32]byte, claimSlots []integrations.ShapeBucketSlot, presentPauseOnly, requireExactDate bool) (httpShapeBucketOutcome, []*models.Mock, string, integrations.ShapeBucketClaimOutcome) {
		if !spec.isWrite {
			var picked *models.Mock
			var lastUsedSaturate *models.Mock
			cOpts := qOpts
			cOpts.PresentPauseOnly = false
			cRes, cErr := idx.ClaimNextOrderedDetailed(ctx, sig, claimSlots, cOpts,
				integrations.ShapeBucketClaimOpts{RepeatableRead: true, MaxLooks: httpShapeBucketWindow64}, nil,
				func(_ uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
					if name == "" {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					m, hErr := hydrateOne(name)
					if hErr != nil {
						return integrations.ShapeBucketClaimStop, hErr
					}
					if m == nil {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					if !candidateFitsLive(m, false, ephemeralEqualRead, requireExactDate) {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					if m.TestModeInfo.Consume == models.ConsumeCursorSaturate && integrations.IsRecordingUsed(mockDb, m) {
						lastUsedSaturate = m
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					picked = m
					return integrations.ShapeBucketClaimWonKeepUnspent, nil
				},
			)
			if cErr == nil && cRes.Won && picked != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, "", cRes.Outcome
			}
			if cErr == nil && lastUsedSaturate != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{lastUsedSaturate}, "", cRes.Outcome
			}
			if cErr != nil {
				return httpBucketFallback, nil, "", integrations.ShapeBucketClaimOutcomeBusy
			}
			return httpBucketFallback, nil, "", cRes.Outcome
		}

		claimOpts := qOpts
		claimOpts.PresentPauseOnly = presentPauseOnly
		var candidate *models.Mock
		var preResName string
		cRes, cErr := idx.ClaimNextOrderedDetailed(ctx, sig, claimSlots, claimOpts,
			integrations.ShapeBucketClaimOpts{MaxLooks: httpShapeBucketWindow64}, isWriteSpent,
			func(_ uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
				if isWriteSpent(name) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				m, hErr := hydrateOne(name)
				if hErr != nil {
					return integrations.ShapeBucketClaimStop, hErr
				}
				if m == nil {
					if isLockRenewal && httpLockRenewalWrapCacheFor(mockDb).lookup(httpLockRenewalWrapKeyFor(input, liveDest)) != nil {
						return integrations.ShapeBucketClaimStop, nil
					}
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if integrations.IsRecordingUsed(mockDb, m) {
					return integrations.ShapeBucketClaimAlreadySpent, nil
				}
				if integrations.RefusesAnswer(mockDb, m) {
					if isLockRenewal && httpLockRenewalWrapCacheFor(mockDb).lookup(httpLockRenewalWrapKeyFor(input, liveDest)) != nil {
						return integrations.ShapeBucketClaimStop, nil
					}
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if !candidateFitsLive(m, false, false, false) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				if wClaims != nil && !wClaims.tryReserve(name) {
					return integrations.ShapeBucketClaimSkipCaller, nil
				}
				// Prime the lock-renewal wrap cache as soon as a verified
				// outside-every-test bare-receipt renewal is reserved so
				// concurrent callers arriving past the visible pause count
				// (e.g. 200 concurrent callers vs 136 pre-test renewals) can
				// wrap immediately without racing with consumeWith.
				if isLockRenewal && !integrations.OwnedByOpenTest(mockDb, m) &&
					integrations.IsOutsideEveryTestRecording(rootDb, m) &&
					isHTTPDataFreeWrite(input, m) {
					httpLockRenewalWrapCacheFor(mockDb).record(httpLockRenewalWrapKeyFor(input, liveDest), m)
				}
				candidate = m
				preResName = name
				return integrations.ShapeBucketClaimWon, nil
			},
		)
		if cErr == nil && cRes.Won && candidate != nil {
			return httpBucketNarrowed, []*models.Mock{candidate}, preResName, cRes.Outcome
		}
		if preResName != "" && wClaims != nil {
			wClaims.unreserve(preResName)
		}
		if cErr != nil {
			return httpBucketFallback, nil, "", integrations.ShapeBucketClaimOutcomeBusy
		}
		return httpBucketFallback, nil, "", cRes.Outcome
	}

	// Unified MaxLooks:64 claim window for both small (<=256) and big (>256)
	// cohorts: always runs ClaimNextOrderedDetailed before any refusal so
	// matched giant weekday reads and matched giant data/echo-ID writes are
	// served cleanly; refuses ONLY on terminal outcomes (WindowEnded,
	// NoCandidates, SkippedAll) and falls back on AllSpent, Stopped, or Busy.
	claimWindowAndDecide := func(sig [32]byte, claimSlots []integrations.ShapeBucketSlot, ownedByRecordedUUID bool) (httpShapeBucketOutcome, []*models.Mock, string) {
		if !spec.isWrite && spec.hasDateSlot && !dateChanged {
			outExact, narrowedExact, preResExact, _ := claimOrderedWindow(sig, claimSlots, false, true)
			if outExact == httpBucketNarrowed || outExact == httpBucketNarrowedRepeatableRead {
				return outExact, narrowedExact, preResExact
			}
			if liveHasTimeOfDayDate(spec.liveSlots) {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
		}
		out, narrowed, preRes, outcome := claimOrderedWindow(sig, claimSlots, spec.isWrite && outsideTest, false)
		if out == httpBucketNarrowed || out == httpBucketNarrowedRepeatableRead {
			return out, narrowed, preRes
		}
		if ownedByRecordedUUID && (!beforeFirst || isLockRenewal) {
			return httpBucketRefuse, nil, ""
		}
		if sawUndecided {
			return resolveUndecidedOrFallback()
		}
		if outcome == integrations.ShapeBucketClaimOutcomeNotUsable {
			return runUnusableSharedFallback()
		}
		// Pause wrap: if a gap bare-receipt write exhausted the present pause,
		// try once across all pauses via ClaimNextOrderedDetailed(MaxLooks:64).
		if spec.isWrite && outsideTest && (outcome == integrations.ShapeBucketClaimOutcomeNoCandidates || outcome == integrations.ShapeBucketClaimOutcomeAllSpent) {
			out, narrowed, preRes, outcome = claimOrderedWindow(sig, claimSlots, false, false)
			if out == httpBucketNarrowed {
				return out, narrowed, preRes
			}
			if sawUndecided {
				return resolveUndecidedOrFallback()
			}
			if outcome == integrations.ShapeBucketClaimOutcomeNotUsable {
				return runUnusableSharedFallback()
			}
		}
		if isLockRenewal && spec.isWrite && outcome == integrations.ShapeBucketClaimOutcomeStopped &&
			httpLockRenewalWrapCacheFor(mockDb).lookup(httpLockRenewalWrapKeyFor(input, liveDest)) != nil {
			return httpBucketRefuse, nil, ""
		}
		if claimTerminalRefusal(outcome) && (!beforeFirst || isLockRenewal) {
			if ownedByRecordedUUID {
				return httpBucketRefuse, nil, ""
			}
			return terminalParityDecision()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	res := idx.Query(spec.liveSlots, qOpts)
	switch res.Status {
	case integrations.ShapeBucketQueryNeverRecorded:
		if !spec.isWrite {
			if beforeFirst {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if res.OwnedByRecordedUUID {
				return httpBucketRefuse, nil, ""
			}
			return terminalParityDecision()
		}
		if beforeFirst && !isLockRenewal {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		if res.OwnedByRecordedUUID {
			return httpBucketRefuse, nil, ""
		}
		return refuseOrFallback()

	case integrations.ShapeBucketQueryNoneInPresentPause, integrations.ShapeBucketQueryNoneVisible:
		if res.OwnedByRecordedUUID && (!beforeFirst || isLockRenewal) {
			return httpBucketRefuse, nil, ""
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""

	case integrations.ShapeBucketQueryUseSlowPath:
		if ephemeralEqualRead && idx.NumRecs > 0 && !idx.HasVariableArity && len(spec.liveSlots) == idx.NumSlots {
			if picked := pickFirstParityRead(false, true); picked != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
			}
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	if res.GiantBucket || len(res.Candidates) == 0 {
		if len(fallbackOwn) > 0 && !res.OwnedByRecordedUUID {
			return claimFallbackOwnOrRefuse()
		}
		return claimWindowAndDecide(res.BucketSig, spec.liveSlots, res.OwnedByRecordedUUID)
	}

	// Unify small (<=256) and big (>256) bare-receipt writes through the exact
	// same ordered claim + atomic reservation path so small and big sets share
	// identical verdicts and never walk >1 mock per call.
	if spec.isWrite && len(res.Candidates) > 1 && !idx.UUIDSafeInView && !idx.AllEchoID && !idx.AllAnswersHaveData && !hasUnsafeOrDroppedIDPos {
		allUnsafeWriteOK := true
		for _, sl := range spec.liveSlots {
			if sl.Class == integrations.ShapeBucketSlotUnsafe &&
				!isHTTPBucketUnsafeFieldName(sl.FieldName) && !isHTTPBucketLockOwnerFieldName(sl.FieldName) && !isHTTPBucketWeekdayField(sl.FieldName) {
				allUnsafeWriteOK = false
				break
			}
		}
		if allUnsafeWriteOK {
			return claimWindowAndDecide(res.BucketSig, spec.liveSlots, res.OwnedByRecordedUUID)
		}
	}

	narrowed := make([]*models.Mock, 0, len(res.Candidates))
	var exactDateNarrowed []*models.Mock
	preferExactDate := !spec.isWrite && spec.hasDateSlot && !dateChanged
	hydratedAny := false
	hiddenByPause := false
	for _, rIdx := range res.Candidates {
		m, hErr := hydrateOne(idx.RecName(rIdx))
		if hErr != nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		if m != nil {
			hydratedAny = true
			if (!spec.isWrite || res.OwnedByRecordedUUID) && !candidatePauseVisible(m) {
				hiddenByPause = true
				continue
			}
			if candidateFitsLive(m, false, false, false) {
				narrowed = append(narrowed, m)
				if preferExactDate && candidateFitsLive(m, false, false, true) {
					exactDateNarrowed = append(exactDateNarrowed, m)
				}
			}
		}
	}
	if len(exactDateNarrowed) > 0 {
		narrowed = exactDateNarrowed
	}
	if len(narrowed) == 0 {
		// Exact/recorded-elsewhere ownership ALWAYS beats any noise-marked
		// recording: a UUID recorded in another pause or closed test must be
		// refused rather than answered by a marked mock or slow path.
		if (res.OwnedByRecordedUUID || hiddenByPause || (!hydratedAny && len(res.Candidates) > 0)) && (!beforeFirst || isLockRenewal) {
			return httpBucketRefuse, nil, ""
		}
		if sawUndecided {
			return resolveUndecidedOrFallback()
		}
		if !beforeFirst || isLockRenewal {
			return terminalParityDecision()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	if !spec.isWrite && len(narrowed) > 1 {
		var unusedSat []*models.Mock
		var lastUsedSat *models.Mock
		allSat := true
		for _, nm := range narrowed {
			if nm.TestModeInfo.Consume != models.ConsumeCursorSaturate {
				allSat = false
				break
			}
			if integrations.IsRecordingUsed(mockDb, nm) {
				lastUsedSat = nm
			} else {
				unusedSat = append(unusedSat, nm)
			}
		}
		if allSat {
			if len(unusedSat) > 0 {
				narrowed = unusedSat
			} else if lastUsedSat != nil {
				narrowed = []*models.Mock{lastUsedSat}
			}
		}
	}
	if !spec.isWrite && len(narrowed) == 1 && !integrations.OwnedByOpenTest(mockDb, narrowed[0]) {
		return httpBucketNarrowedRepeatableRead, narrowed, ""
	}
	return httpBucketNarrowed, narrowed, ""
}

type httpArrayBodySummary struct {
	nonDynHash    [32]byte
	unorderedHash uint64
	uuids         map[string]string
	dates         map[string]string
	hasLargeArray bool
}

var httpArrayBodySummaryCache struct {
	mu      sync.Mutex
	entries [8]struct {
		raw string
		sum httpArrayBodySummary
		ok  bool
	}
	next int
}

type httpArrayRouteIndexSlot struct{}

type httpArrayRouteKey struct {
	method  string
	destKey string
	path    string
	isWrite bool
	epoch   uint64
}

type httpArrayBareWritePool struct {
	mu          sync.Mutex
	byPause     map[int][]uint32
	all         []uint32
	pauseCursor map[int]int
	allCursor   int
}

type httpArrayRouteIndex struct {
	names               []string
	exactBodyHash       map[uint64][]uint32
	uuidSetHash         map[uint64][]uint32
	noUUIDByNonDyn      map[[32]byte][]uint32
	unorderedByHash     map[uint64][]uint32
	otherTestUUIDOwners map[uint64][]string
	bareWriteByNonDyn   map[[32]byte]*httpArrayBareWritePool
	specialNames        []string
	specialOverflow     bool
}

type httpArrayRouteBuildEntry struct {
	done chan struct{}
	idx  *httpArrayRouteIndex
	err  error
}

type httpArrayRouteIndexCache struct {
	mu      sync.Mutex
	entries map[httpArrayRouteKey]*httpArrayRouteBuildEntry
	wired   bool
}

func (c *httpArrayRouteIndexCache) clear() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func hashHTTPArrayBytes(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func hashHTTPArrayUUIDSet(nonDynHash [32]byte, uuids map[string]string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(nonDynHash[:])
	keys := make([]string, 0, len(uuids))
	for k := range uuids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(uuids[k]))
	}
	return h.Sum64()
}

func httpArrayIndexCacheFor(rootDb integrations.MockMemDb) *httpArrayRouteIndexCache {
	if rootDb == nil {
		return nil
	}
	raw, kept := integrations.Keep(rootDb, httpArrayRouteIndexSlot{}, func() any {
		return &httpArrayRouteIndexCache{entries: make(map[httpArrayRouteKey]*httpArrayRouteBuildEntry, 4)}
	})
	if !kept {
		return nil
	}
	c, ok := raw.(*httpArrayRouteIndexCache)
	if !ok || c == nil {
		return nil
	}
	c.mu.Lock()
	if !c.wired {
		c.wired = true
		c.mu.Unlock()
		integrations.WhenRestaged(rootDb, httpArrayRouteIndexSlot{}, func() {
			c.clear()
		})
		return c
	}
	c.mu.Unlock()
	return c
}

func summarizeHTTPArrayBodyCached(raw string) (httpArrayBodySummary, bool) {
	httpArrayBodySummaryCache.mu.Lock()
	for i := range httpArrayBodySummaryCache.entries {
		if httpArrayBodySummaryCache.entries[i].raw == raw && raw != "" {
			sum := httpArrayBodySummaryCache.entries[i].sum
			ok := httpArrayBodySummaryCache.entries[i].ok
			httpArrayBodySummaryCache.mu.Unlock()
			return sum, ok
		}
	}
	httpArrayBodySummaryCache.mu.Unlock()
	sum, ok := summarizeHTTPArrayBody([]byte(raw))
	httpArrayBodySummaryCache.mu.Lock()
	idx := httpArrayBodySummaryCache.next
	httpArrayBodySummaryCache.next = (idx + 1) % len(httpArrayBodySummaryCache.entries)
	httpArrayBodySummaryCache.entries[idx].raw = raw
	httpArrayBodySummaryCache.entries[idx].sum = sum
	httpArrayBodySummaryCache.entries[idx].ok = ok
	httpArrayBodySummaryCache.mu.Unlock()
	return sum, ok
}

func summarizeHTTPArrayBody(raw []byte) (httpArrayBodySummary, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > httpShapeBucketMaxBodyBytes || (trimmed[0] != '{' && trimmed[0] != '[') {
		return httpArrayBodySummary{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil || root == nil {
		return httpArrayBodySummary{}, false
	}
	var out httpArrayBodySummary
	h := sha256.New()
	var writeHash func(w hash.Hash, path string, v any, inArr bool, depth int) bool
	writeHash = func(w hash.Hash, path string, v any, inArr bool, depth int) bool {
		if depth > 12 {
			return false
		}
		switch tv := v.(type) {
		case nil:
			_, _ = w.Write([]byte("N\x00"))
			_, _ = w.Write([]byte(path))
			_, _ = w.Write([]byte("\x00"))
		case bool:
			_, _ = w.Write([]byte("B\x00"))
			_, _ = w.Write([]byte(path))
			_, _ = w.Write([]byte("\x00"))
			if tv {
				_, _ = w.Write([]byte("1\x00"))
			} else {
				_, _ = w.Write([]byte("0\x00"))
			}
		case json.Number:
			s := tv.String()
			if !inArr && isHTTPBucketUnsafeFieldName(path) {
				_, _ = w.Write([]byte("U\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			_, _ = w.Write([]byte("D\x00"))
			_, _ = w.Write([]byte(path))
			_, _ = w.Write([]byte("\x00"))
			_, _ = w.Write([]byte(s))
			_, _ = w.Write([]byte("\x00"))
		case string:
			trimmedVal := strings.TrimSpace(tv)
			if !inArr && isHTTPBucketUnsafeFieldName(path) {
				_, _ = w.Write([]byte("U\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			if reSegUUID.MatchString(trimmedVal) || dynamicval.IsUUID(trimmedVal) || dynamicval.IsUUIDNoDash(trimmedVal) ||
				dynamicval.IsULID(trimmedVal) || dynamicval.IsObjectID(trimmedVal) || dynamicval.IsKSUID(trimmedVal) {
				if out.uuids == nil {
					out.uuids = make(map[string]string, 2)
				}
				out.uuids[path] = trimmedVal
				_, _ = w.Write([]byte("I\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			if httpBucketValueLooksLikeDate(trimmedVal) {
				if out.dates == nil {
					out.dates = make(map[string]string, 2)
				}
				out.dates[path] = trimmedVal
				_, _ = w.Write([]byte("T\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			_, _ = w.Write([]byte("S\x00"))
			_, _ = w.Write([]byte(path))
			_, _ = w.Write([]byte("\x00"))
			_, _ = w.Write([]byte(tv))
			_, _ = w.Write([]byte("\x00"))
		case map[string]any:
			keys := make([]string, 0, len(tv))
			for k := range tv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			_, _ = w.Write([]byte("O\x00"))
			_, _ = w.Write([]byte(path))
			_, _ = w.Write([]byte("\x00"))
			for _, k := range keys {
				child := k
				if path != "" {
					child = path + "." + k
				}
				if !writeHash(w, child, tv[k], inArr, depth+1) {
					return false
				}
			}
			_, _ = w.Write([]byte("}\x00"))
		case []any:
			if len(tv) > 1 || path == "" {
				out.hasLargeArray = true
			}
			_, _ = w.Write([]byte("A\x00"))
			_, _ = w.Write([]byte(path))
			_, _ = w.Write([]byte("\x00"))
			_, _ = w.Write([]byte(strconv.Itoa(len(tv))))
			_, _ = w.Write([]byte("\x00"))
			for i, elem := range tv {
				child := strconv.Itoa(i)
				if path != "" {
					child = path + "." + child
				}
				if !writeHash(w, child, elem, true, depth+1) {
					return false
				}
			}
			_, _ = w.Write([]byte("]\x00"))
		default:
			return false
		}
		return true
	}
	if !writeHash(h, "", root, false, 0) {
		return httpArrayBodySummary{}, false
	}
	copy(out.nonDynHash[:], h.Sum(nil))
	var unorderedValHash func(v any, depth int) uint64
	unorderedValHash = func(v any, depth int) uint64 {
		u := fnv.New64a()
		if depth > 12 {
			_, _ = u.Write([]byte("*"))
			return u.Sum64()
		}
		switch tv := v.(type) {
		case nil:
			_, _ = u.Write([]byte("N"))
		case bool:
			if tv {
				_, _ = u.Write([]byte("B1"))
			} else {
				_, _ = u.Write([]byte("B0"))
			}
		case json.Number:
			_, _ = u.Write([]byte("D"))
			_, _ = u.Write([]byte(tv.String()))
		case string:
			trimmedVal := strings.TrimSpace(tv)
			if httpBucketValueLooksLikeDate(trimmedVal) {
				_, _ = u.Write([]byte("T"))
			} else {
				_, _ = u.Write([]byte("S"))
				_, _ = u.Write([]byte(tv))
			}
		case map[string]any:
			keys := make([]string, 0, len(tv))
			for k := range tv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			_, _ = u.Write([]byte("O"))
			for _, k := range keys {
				_, _ = u.Write([]byte{0})
				_, _ = u.Write([]byte(k))
				_, _ = u.Write([]byte{'='})
				var buf [8]byte
				eh := unorderedValHash(tv[k], depth+1)
				for b := 0; b < 8; b++ {
					buf[b] = byte(eh >> (8 * b))
				}
				_, _ = u.Write(buf[:])
			}
		case []any:
			elemHashes := make([]uint64, len(tv))
			for i, elem := range tv {
				elemHashes[i] = unorderedValHash(elem, depth+1)
			}
			sort.Slice(elemHashes, func(i, j int) bool { return elemHashes[i] < elemHashes[j] })
			_, _ = u.Write([]byte("A"))
			_, _ = u.Write([]byte(strconv.Itoa(len(tv))))
			var buf [8]byte
			for _, eh := range elemHashes {
				for b := 0; b < 8; b++ {
					buf[b] = byte(eh >> (8 * b))
				}
				_, _ = u.Write(buf[:])
			}
		}
		return u.Sum64()
	}
	out.unorderedHash = unorderedValHash(root, 0)
	return out, true
}

// tryHTTPUnplannableArrayBatchedFallback handles HTTP JSON requests carrying
// arrays larger than the 16-element index flattening cap (or top-level JSON
// arrays) via Keploy's shared RunShapeBucketBatchedFallback so concurrent
// callers share ONE streaming pass instead of walking the cohort per caller.
func (h *HTTP) tryHTTPUnplannableArrayBatchedFallback(
	ctx context.Context,
	input *req,
	mockDb integrations.MockMemDb,
	rootDb integrations.MockMemDb,
	residentMocks []*models.Mock,
	perTestMocks []*models.Mock,
	liveDest destination,
	exactWinKey string,
	useGiant bool,
	outsideTest bool,
	headerNoise map[string][]string,
) (httpShapeBucketOutcome, []*models.Mock, string) {
	if input == nil || input.url == nil || len(input.body) == 0 || isHTTPBeforeFirstTest(mockDb) {
		return httpBucketFallback, nil, ""
	}
	lowPath := strings.ToLower(input.url.Path)
	if strings.Contains(lowPath, "/token") || strings.Contains(lowPath, "/oauth") ||
		strings.Contains(lowPath, "/login") || strings.Contains(lowPath, "/signin") {
		return httpBucketFallback, nil, ""
	}
	liveTrimmed := bytes.TrimSpace(input.body)
	liveSum, okSum := summarizeHTTPArrayBody(liveTrimmed)
	if !okSum || !liveSum.hasLargeArray {
		return httpBucketFallback, nil, ""
	}

	// Check open test's own recordings first: exact byte-equal own recordings
	// win immediately, and unused same-route own recordings are preserved for
	// Case-2 new-UUID open calls after checking for recorded-elsewhere UUIDs.
	isWrite := !isReadOnlyHTTPInput(input)
	livePath := input.url.Path
	var exactOwn []*models.Mock
	var fallbackOwn []*models.Mock
	if !outsideTest && len(perTestMocks) > 0 {
		livePerTest := integrations.WithoutSpent(mockDb, perTestMocks)
		for _, pm := range livePerTest {
			if pm == nil || pm.Kind != models.HTTP || pm.Spec.HTTPReq == nil {
				continue
			}
			if !integrations.OwnedByOpenTest(mockDb, pm) || integrations.IsOutsideEveryTestRecording(mockDb, pm) {
				continue
			}
			if string(pm.Spec.HTTPReq.Method) != input.method || !sameDestination(liveDest, recordedDestination(pm)) {
				continue
			}
			recPath, _ := recordedStrictURL(pm)
			if recPath != livePath {
				continue
			}
			used := integrations.IsRecordingUsed(mockDb, pm)
			if isWrite && used {
				continue
			}
			recTrimmed := bytes.TrimSpace(recordedBody(pm.Spec.HTTPReq))
			if bytes.Equal(recTrimmed, liveTrimmed) {
				exactOwn = append(exactOwn, pm)
				continue
			}
			if !used {
				fallbackOwn = append(fallbackOwn, pm)
			}
		}
	}
	if len(exactOwn) > 0 {
		return httpBucketNarrowed, exactOwn, ""
	}

	defer integrations.BeginWindowCall(rootDb)()

	loginHash := httpBucketLoginHashFromHeader(input.header, string(input.body))
	now := integrations.AppClockNow(mockDb, time.Now())
	amzTarget := ""
	if input.header != nil {
		amzTarget = strings.TrimSpace(input.header.Get(amzTargetHeader))
	}
	reqKeys := RequestKeysOf(input.method, livePath, amzTarget, false)

	resCache := httpResidentByNameCacheFor(rootDb)
	var resByName map[string]*models.Mock
	resByNameBuilt := false
	addResMap := func(list []*models.Mock) {
		for _, m := range list {
			if m != nil && m.Name != "" && httpMockIsOutsideForBucket(rootDb, m) {
				if _, exists := resByName[m.Name]; !exists {
					resByName[m.Name] = m
				}
			}
		}
	}
	lookupResidentByName := func(name string) *models.Mock {
		if len(residentMocks) == 0 {
			if m, cached := resCache.lookup(rootDb, name); cached {
				return m
			}
		}
		if !resByNameBuilt {
			resByNameBuilt = true
			resByName = make(map[string]*models.Mock, len(residentMocks)+8)
			addResMap(residentMocks)
			if len(residentMocks) == 0 {
				if otPool, _, okOT := integrations.OutsideTestPool(rootDb, models.HTTP); okOT && len(otPool) > 0 {
					addResMap(otPool)
				}
			}
			if startup, sErr := rootDb.GetStartupMocks(); sErr == nil {
				addResMap(startup)
			}
			if sess, sErr := rootDb.GetSessionScopedMocks(); sErr == nil {
				addResMap(sess)
			}
		}
		return resByName[name]
	}

	hydrateOne := func(name string) (*models.Mock, error) {
		if name == "" {
			return nil, nil
		}
		windowSupported := false
		if useGiant && exactWinKey != "" {
			if mk, hErr := integrations.HydrateWindowMockByName(mockDb, models.HTTP, []string{exactWinKey}, name); hErr != nil || mk != nil {
				return mk, hErr
			}
			if _, ok := rootDb.(integrations.WindowMockByNameLoader); ok {
				windowSupported = true
			}
		} else {
			if mk, supported, lErr := integrations.LoadWindowMockByName(mockDb, models.HTTP, name); supported {
				windowSupported = true
				if lErr != nil || mk != nil {
					return mk, lErr
				}
			}
		}
		if m := lookupResidentByName(name); m != nil {
			return m, nil
		}
		if windowSupported {
			return nil, nil
		}
		return nil, nil
	}

	routeSameEndpoint := func(m *models.Mock) bool {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
			return false
		}
		if string(m.Spec.HTTPReq.Method) != input.method {
			return false
		}
		if !sameDestination(liveDest, recordedDestination(m)) {
			return false
		}
		recPath, _ := recordedStrictURL(m)
		return recPath == livePath
	}

	streamFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		seen := make(map[string]struct{}, 128)
		stopped := false
		var loadErr error
		emitOne := func(m *models.Mock) bool {
			if sctx.Err() != nil {
				stopped = true
				return false
			}
			if !routeSameEndpoint(m) {
				return true
			}
			if m.Name != "" {
				if _, dup := seen[m.Name]; dup {
					return true
				}
				seen[m.Name] = struct{}{}
			}
			if !visit(m) {
				stopped = true
				return false
			}
			return true
		}
		if len(reqKeys) > 0 {
			usedKeys, kErr := integrations.RangeAllRecordedSetByKeys(rootDb, models.HTTP, reqKeys, func(_ string, load func() (*models.Mock, error)) bool {
				if sctx.Err() != nil {
					stopped = true
					return false
				}
				m, lErr := load()
				if lErr != nil {
					loadErr = lErr
					stopped = true
					return false
				}
				if m == nil {
					return true
				}
				return emitOne(m)
			})
			if kErr != nil {
				return kErr
			}
			if loadErr != nil {
				return loadErr
			}
			if sctx.Err() != nil {
				return sctx.Err()
			}
			if stopped || usedKeys {
				return nil
			}
		}
		wholeAll, aErr := integrations.RangeAllRecordedSet(rootDb, func(_ string, load func() (*models.Mock, error)) bool {
			if sctx.Err() != nil {
				stopped = true
				return false
			}
			m, lErr := load()
			if lErr != nil {
				loadErr = lErr
				stopped = true
				return false
			}
			if m == nil {
				return true
			}
			return emitOne(m)
		})
		if aErr != nil {
			return aErr
		}
		if loadErr != nil {
			return loadErr
		}
		if sctx.Err() != nil {
			return sctx.Err()
		}
		if stopped || wholeAll {
			return nil
		}
		if useGiant && exactWinKey != "" {
			if err := integrations.StreamWindowOffHeapCohortPartitioned(
				rootDb, models.HTTP, []string{exactWinKey}, 512, nil,
				func(chunk []*models.Mock) bool {
					for _, m := range chunk {
						if !emitOne(m) {
							return false
						}
					}
					return true
				}, nil, nil,
			); err != nil {
				return err
			}
		}
		for _, m := range residentMocks {
			if !emitOne(m) {
				break
			}
		}
		return sctx.Err()
	}

	arrCurPause, arrSched, arrHasPause := integrations.CurrentPauseIndex(mockDb)
	beforeFirst := isHTTPBeforeFirstTest(mockDb)
	var epoch uint64
	if gen, okGen := integrations.StagingGenerationOf(rootDb, models.HTTP); okGen {
		epoch = gen
	}
	routeKey := httpArrayRouteKey{
		method:  input.method,
		destKey: liveDest.key,
		path:    livePath,
		isWrite: isWrite,
		epoch:   epoch,
	}

	const maxIndexedArrayRecs = 65536
	buildRouteIdx := func(bctx context.Context) (*httpArrayRouteIndex, error) {
		idx := &httpArrayRouteIndex{
			exactBodyHash:       make(map[uint64][]uint32, 256),
			uuidSetHash:         make(map[uint64][]uint32, 256),
			noUUIDByNonDyn:      make(map[[32]byte][]uint32, 16),
			unorderedByHash:     make(map[uint64][]uint32, 256),
			otherTestUUIDOwners: make(map[uint64][]string, 32),
			bareWriteByNonDyn:   make(map[[32]byte]*httpArrayBareWritePool, 4),
		}
		err := streamFn(bctx, func(m *models.Mock) bool {
			if m == nil || m.Spec.HTTPReq == nil || m.Name == "" {
				return true
			}
			recBodyStr := strings.TrimSpace(m.Spec.HTTPReq.Body)
			if !httpMockIsOutsideForBucket(rootDb, m) {
				// Track per-test UUID ownership so another closed test's UUID
				// never falls through to steal the open test's fallbackOwn.
				if recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr)); okRec && len(recSum.uuids) > 0 {
					uh := hashHTTPArrayUUIDSet(recSum.nonDynHash, recSum.uuids)
					idx.otherTestUUIDOwners[uh] = append(idx.otherTestUUIDOwners[uh], m.Name)
				}
				return true
			}
			if len(idx.names) >= maxIndexedArrayRecs {
				idx.specialOverflow = true
				return false
			}
			isSpecial := len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Correlations) > 0 ||
				httpNoiseAffectsRequest(m.Noise) || hasVariables(m) || httpMockHasPIIMasks(m)
			if isSpecial {
				if len(idx.specialNames) >= httpShapeBucketWindow64 {
					idx.specialOverflow = true
				} else {
					idx.specialNames = append(idx.specialNames, m.Name)
				}
				return true
			}
			recIdx := uint32(len(idx.names))
			idx.names = append(idx.names, m.Name)
			eh := hashHTTPArrayBytes(recBodyStr)
			idx.exactBodyHash[eh] = append(idx.exactBodyHash[eh], recIdx)

			recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr))
			if !okRec {
				idx.specialOverflow = true
				return true
			}
			if len(recSum.uuids) > 0 {
				uh := hashHTTPArrayUUIDSet(recSum.nonDynHash, recSum.uuids)
				idx.uuidSetHash[uh] = append(idx.uuidSetHash[uh], recIdx)
			} else {
				idx.noUUIDByNonDyn[recSum.nonDynHash] = append(idx.noUUIDByNonDyn[recSum.nonDynHash], recIdx)
			}
			idx.unorderedByHash[recSum.unorderedHash] = append(idx.unorderedByHash[recSum.unorderedHash], recIdx)
			if isWrite && isHTTPDataFreeWrite(input, m) {
				echoesUUID := false
				if m.Spec.HTTPResp != nil && m.Spec.HTTPResp.Body != "" {
					for _, rv := range recSum.uuids {
						if rv != "" && strings.Contains(m.Spec.HTTPResp.Body, rv) {
							echoesUUID = true
							break
						}
					}
				}
				if !echoesUUID {
					pool := idx.bareWriteByNonDyn[recSum.nonDynHash]
					if pool == nil {
						pool = &httpArrayBareWritePool{
							byPause:     make(map[int][]uint32, 4),
							pauseCursor: make(map[int]int, 4),
						}
						idx.bareWriteByNonDyn[recSum.nonDynHash] = pool
					}
					pool.all = append(pool.all, recIdx)
					if arrSched != nil {
						if rp, placed := integrations.RecordingPauseIndex(arrSched, m); placed {
							pool.byPause[rp] = append(pool.byPause[rp], recIdx)
						}
					}
				}
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		return idx, nil
	}

	var routeIdx *httpArrayRouteIndex
	if cache := httpArrayIndexCacheFor(rootDb); cache != nil {
		for {
			cache.mu.Lock()
			entry, exists := cache.entries[routeKey]
			if exists {
				cache.mu.Unlock()
				select {
				case <-entry.done:
				case <-ctx.Done():
					httpShapeBucketSlowPathCount.Add(1)
					return httpBucketFallback, nil, ""
				}
				if entry.err == nil && entry.idx != nil {
					routeIdx = entry.idx
					break
				}
				continue
			}
			entry = &httpArrayRouteBuildEntry{done: make(chan struct{})}
			cache.entries[routeKey] = entry
			cache.mu.Unlock()

			built, bErr := buildRouteIdx(ctx)
			entry.idx = built
			entry.err = bErr
			if bErr != nil || built == nil {
				cache.mu.Lock()
				if cache.entries[routeKey] == entry {
					delete(cache.entries, routeKey)
				}
				cache.mu.Unlock()
			}
			close(entry.done)
			if bErr != nil || built == nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			routeIdx = built
			break
		}
	} else {
		built, bErr := buildRouteIdx(ctx)
		if bErr != nil || built == nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		routeIdx = built
	}

	liveQuery := input.url.Query()
	liveHasSelHdr := liveHasHTTPSelectorHeader(input.header, headerNoise)
	liveTrimmedStr := string(liveTrimmed)
	baseDynOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	wClaims := httpBucketWriteClaimsFor(mockDb)
	outClaims := outsidePauseClaimsFor(mockDb)

	arrPauseVisible := func(m *models.Mock, byteEqual bool) bool {
		if m == nil || integrations.RefusesAnswer(mockDb, m) {
			return false
		}
		if !arrHasPause || arrSched == nil || beforeFirst {
			return true
		}
		if integrations.OwnedByOpenTest(mockDb, m) && !integrations.IsOutsideEveryTestRecording(mockDb, m) {
			return true
		}
		recPause, placed := integrations.RecordingPauseIndex(arrSched, m)
		if !placed {
			return true
		}
		if outsideTest {
			if byteEqual {
				return true
			}
			return recPause == arrCurPause || recPause == 0
		}
		if len(liveSum.uuids) > 0 && !byteEqual {
			return recPause <= arrCurPause
		}
		return true
	}

	arrMetaFits := func(m *models.Mock) bool {
		if m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		if liveHasSelHdr && !httpSelectorHeadersEqual(input, m, headerNoise) {
			return false
		}
		if loginHash != 0 {
			recLH := httpBucketLoginHash(m.Spec.HTTPReq.Header, m.Spec.HTTPReq.Body)
			if recLH != 0 && recLH != loginHash {
				return false
			}
		}
		if len(liveQuery) > 0 || strings.Contains(m.Spec.HTTPReq.URL, "?") {
			_, recQuery := recordedStrictURL(m)
			if len(recQuery) != len(liveQuery) {
				return false
			}
			for k, lv := range liveQuery {
				rv, ok := recQuery[k]
				if !ok || len(rv) != len(lv) {
					return false
				}
				for i := range lv {
					if lv[i] != rv[i] && (!httpBucketValueLooksLikeDate(lv[i]) || !httpBucketValueLooksLikeDate(rv[i])) {
						return false
					}
				}
			}
		}
		return true
	}

	// Step 1: exact match (byte-equal body + exact UUID set / non-UUID shape).
	liveExactHash := hashHTTPArrayBytes(liveTrimmedStr)
	var liveUUIDHash uint64
	var exactIdxs []uint32
	if hits := routeIdx.exactBodyHash[liveExactHash]; len(hits) > 0 {
		exactIdxs = append(exactIdxs, hits...)
	}
	if len(liveSum.uuids) > 0 {
		liveUUIDHash = hashHTTPArrayUUIDSet(liveSum.nonDynHash, liveSum.uuids)
		if hits := routeIdx.uuidSetHash[liveUUIDHash]; len(hits) > 0 {
			exactIdxs = append(exactIdxs, hits...)
		}
	} else if hits := routeIdx.noUUIDByNonDyn[liveSum.nonDynHash]; len(hits) > 0 {
		exactIdxs = append(exactIdxs, hits...)
	}

	exactMatchedRecordedUUID := false
	hiddenByPause := false
	if len(exactIdxs) > 0 {
		seenIdx := make(map[uint32]struct{}, len(exactIdxs))
		narrowed := make([]*models.Mock, 0, min(len(exactIdxs), 8))
		for _, rIdx := range exactIdxs {
			if _, dup := seenIdx[rIdx]; dup {
				continue
			}
			seenIdx[rIdx] = struct{}{}
			if int(rIdx) >= len(routeIdx.names) {
				continue
			}
			name := routeIdx.names[rIdx]
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m == nil || !arrMetaFits(m) {
				continue
			}
			recBodyStr := strings.TrimSpace(m.Spec.HTTPReq.Body)
			byteEqual := recBodyStr == liveTrimmedStr
			if !byteEqual {
				recSum, okRec := summarizeHTTPArrayBodyCached(recBodyStr)
				if !okRec || recSum.nonDynHash != liveSum.nonDynHash ||
					len(recSum.uuids) != len(liveSum.uuids) || len(recSum.dates) != len(liveSum.dates) {
					continue
				}
				allUUIDEq := true
				for k, lv := range liveSum.uuids {
					if rv, ok := recSum.uuids[k]; !ok || rv != lv {
						allUUIDEq = false
						break
					}
				}
				if !allUUIDEq {
					continue
				}
				if isWrite {
					opts := baseDynOpts
					opts.RecordedAt = recordedTimestampOf(m)
					if opts.Now.IsZero() {
						opts.Now = now
					}
					if opts.AppZone == nil {
						opts.AppZone = httpAppZoneOf(ctx)
					}
					datesOK := true
					for k, lv := range liveSum.dates {
						rv := recSum.dates[k]
						if rv == lv {
							continue
						}
						fieldName := httpWriteAdmitFieldName(input, "body."+k)
						opts.FieldName = fieldName
						if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, opts) {
							datesOK = false
							break
						}
					}
					if !datesOK {
						continue
					}
				}
			}
			if len(liveSum.uuids) > 0 {
				exactMatchedRecordedUUID = true
			}
			if !arrPauseVisible(m, byteEqual) {
				hiddenByPause = true
				continue
			}
			if isWrite {
				reusableExact := !integrations.OwnedByOpenTest(mockDb, m) && m.TestModeInfo.Consume == models.ConsumeReuse
				if !reusableExact {
					if (wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name)) ||
						integrations.IsRecordingUsed(mockDb, m) {
						continue
					}
					if wClaims != nil && !wClaims.tryReserve(name) {
						continue
					}
					return httpBucketNarrowed, []*models.Mock{m}, name
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, ""
			}
			narrowed = append(narrowed, m)
			if len(narrowed) >= 8 {
				break
			}
		}
		if len(narrowed) > 0 {
			if !isWrite && len(narrowed) == 1 && !integrations.OwnedByOpenTest(mockDb, narrowed[0]) {
				return httpBucketNarrowedRepeatableRead, narrowed, ""
			}
			return httpBucketNarrowed, narrowed, ""
		}
		if exactMatchedRecordedUUID || hiddenByPause {
			return httpBucketRefuse, nil, ""
		}
	}

	// Step 1.5: same JSON list items in another order are handed directly to
	// the full matcher (never refused by the ordered shortcut).
	if hits := routeIdx.unorderedByHash[liveSum.unorderedHash]; len(hits) > 0 {
		if len(hits) > httpShapeBucketWindow64 {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		reordered := make([]*models.Mock, 0, len(hits))
		for _, rIdx := range hits {
			if int(rIdx) >= len(routeIdx.names) {
				continue
			}
			m, hErr := hydrateOne(routeIdx.names[rIdx])
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m != nil && arrMetaFits(m) {
				reordered = append(reordered, m)
			}
		}
		if len(reordered) > 0 {
			return httpBucketNarrowed, reordered, ""
		}
	}

	// Step 2: closed other-test UUID ownership never steals open fallbackOwn
	// and never falls through to noise-marked recordings.
	if len(liveSum.uuids) > 0 {
		if owners := routeIdx.otherTestUUIDOwners[liveUUIDHash]; len(owners) > 0 {
			openNames := make(map[string]struct{}, len(exactOwn)+len(fallbackOwn))
			for _, om := range exactOwn {
				if om != nil && om.Name != "" {
					openNames[om.Name] = struct{}{}
				}
			}
			for _, om := range fallbackOwn {
				if om != nil && om.Name != "" {
					openNames[om.Name] = struct{}{}
				}
			}
			for _, owner := range owners {
				if _, isOpen := openNames[owner]; !isOpen {
					return httpBucketRefuse, nil, ""
				}
			}
		}
	}

	// Step 3: open test's own recordings win before outside bare writes or
	// marked outside mocks. Once an open test's own recordings are exhausted,
	// refuse rather than leaking marked outside recordings.
	if !outsideTest && len(fallbackOwn) > 0 {
		if wClaims != nil {
			for _, pm := range fallbackOwn {
				if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) {
					continue
				}
				if wClaims.tryReserve(pm.Name) {
					return httpBucketNarrowed, []*models.Mock{pm}, pm.Name
				}
			}
			return httpBucketRefuse, nil, ""
		}
		return httpBucketNarrowed, fallbackOwn, ""
	}

	// Step 4: bare-receipt writes with new UUIDs claim O(1) from the indexed
	// per-pause pool (present pause first, then all-pause wrap) with zero
	// per-call cohort streaming.
	if isWrite && len(liveSum.uuids) > 0 && (outsideTest || len(fallbackOwn) == 0) {
		if pool := routeIdx.bareWriteByNonDyn[liveSum.nonDynHash]; pool != nil {
			tryBarePool := func(list []uint32, pauseKey int, usePauseCursor bool) (httpShapeBucketOutcome, []*models.Mock, string, bool) {
				if len(list) == 0 {
					return httpBucketRefuse, nil, "", false
				}
				pool.mu.Lock()
				startPos := pool.allCursor
				if usePauseCursor {
					startPos = pool.pauseCursor[pauseKey]
				}
				pool.mu.Unlock()
				looks := 0
				advanceTo := startPos
				sawUnspent := false
				for i := startPos; i < len(list) && looks < httpShapeBucketWindow64; i++ {
					rIdx := list[i]
					if int(rIdx) >= len(routeIdx.names) {
						continue
					}
					name := routeIdx.names[rIdx]
					if (wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name)) ||
						integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name}) {
						if !sawUnspent {
							advanceTo = i + 1
						}
						continue
					}
					sawUnspent = true
					looks++
					m, hErr := hydrateOne(name)
					if hErr != nil {
						httpShapeBucketSlowPathCount.Add(1)
						return httpBucketFallback, nil, "", true
					}
					if m == nil || !arrPauseVisible(m, false) || !arrMetaFits(m) {
						continue
					}
					recSum, okRec := summarizeHTTPArrayBodyCached(strings.TrimSpace(m.Spec.HTTPReq.Body))
					if !okRec || recSum.nonDynHash != liveSum.nonDynHash ||
						len(recSum.uuids) != len(liveSum.uuids) || len(recSum.dates) != len(liveSum.dates) {
						continue
					}
					opts := baseDynOpts
					opts.RecordedAt = recordedTimestampOf(m)
					if opts.Now.IsZero() {
						opts.Now = now
					}
					if opts.AppZone == nil {
						opts.AppZone = httpAppZoneOf(ctx)
					}
					admitted := true
					for k, lv := range liveSum.uuids {
						rv := recSum.uuids[k]
						if rv == lv {
							continue
						}
						fieldName := httpWriteAdmitFieldName(input, "body."+k)
						opts.FieldName = fieldName
						if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, opts) {
							admitted = false
							break
						}
					}
					if !admitted {
						continue
					}
					for k, lv := range liveSum.dates {
						rv := recSum.dates[k]
						if rv == lv {
							continue
						}
						fieldName := httpWriteAdmitFieldName(input, "body."+k)
						opts.FieldName = fieldName
						if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, opts) {
							admitted = false
							break
						}
					}
					if !admitted {
						continue
					}
					if wClaims != nil && !wClaims.tryReserve(name) {
						continue
					}
					if advanceTo == i {
						advanceTo = i + 1
					}
					pool.mu.Lock()
					if usePauseCursor {
						if advanceTo > pool.pauseCursor[pauseKey] {
							pool.pauseCursor[pauseKey] = advanceTo
						}
					} else if advanceTo > pool.allCursor {
						pool.allCursor = advanceTo
					}
					pool.mu.Unlock()
					return httpBucketNarrowed, []*models.Mock{m}, name, true
				}
				if advanceTo > startPos {
					pool.mu.Lock()
					if usePauseCursor {
						if advanceTo > pool.pauseCursor[pauseKey] {
							pool.pauseCursor[pauseKey] = advanceTo
						}
					} else if advanceTo > pool.allCursor {
						pool.allCursor = advanceTo
					}
					pool.mu.Unlock()
				}
				return httpBucketRefuse, nil, "", false
			}
			if arrHasPause {
				if out, narrowed, preRes, decided := tryBarePool(pool.byPause[arrCurPause], arrCurPause, true); decided {
					return out, narrowed, preRes
				}
			}
			if out, narrowed, preRes, decided := tryBarePool(pool.all, 0, false); decided {
				return out, narrowed, preRes
			}
		}
	}

	// Step 5: few noise-marked outside recordings (<= 64) are narrowed directly
	// to match.go (a few extra looks, zero 30k slow-path walk).
	if routeIdx.specialOverflow {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	if len(routeIdx.specialNames) > 0 {
		specialMocks := make([]*models.Mock, 0, len(routeIdx.specialNames))
		for _, name := range routeIdx.specialNames {
			if isWrite {
				if (wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name)) ||
					integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name}) {
					continue
				}
			}
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m == nil || !arrPauseVisible(m, false) {
				continue
			}
			specialMocks = append(specialMocks, m)
		}
		if len(specialMocks) > 0 {
			return httpBucketNarrowed, specialMocks, ""
		}
	}
	return httpBucketRefuse, nil, ""
}
