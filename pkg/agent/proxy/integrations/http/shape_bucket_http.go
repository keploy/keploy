package http

import (
	"bytes"
	"context"
	"encoding/json"
	"hash/fnv"
	"net/url"
	"sort"
	"strconv"
	"strings"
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
	httpShapeBucketRAMMinMocks       = 64
	httpShapeBucketBigShapeThreshold = 256
	httpShapeBucketWindow64          = 64
	httpShapeBucketSubKind           = 1
)

type httpBucketWriteClaimsSlot struct{}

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
)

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
	case "dow", "weekday", "day_of_week", "dayofweek", "week_day":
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

// isHTTPBucketEntityIDField reports whether a query/body field name is an
// entity-ID or business-value field whose differing scalar value HTTP's matcher
// refuses rather than a non-entity routing attribute (zone/shard/worker_no).
func isHTTPBucketEntityIDField(fieldName string) bool {
	if strings.HasPrefix(fieldName, "path.") {
		return true
	}
	if strings.HasPrefix(fieldName, "body.") && isOutsideWriteProtectedBodyKey(fieldName) {
		return true
	}
	if strings.HasPrefix(fieldName, "query.") && isOutsideWriteEntityQueryKey(fieldName) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if i := strings.LastIndexByte(low, '.'); i >= 0 {
		low = low[i+1:]
	}
	switch low {
	case "id", "order_id", "orderid", "order", "item_id", "itemid",
		"job_id", "jobid", "invoice_id", "invoiceid", "sku", "code", "ref",
		"email", "mail", "amount", "price", "total", "qty", "quantity",
		"day", "day_of_week", "weekday", "week_day", "dayofweek", "dow",
		"birth_date", "birthdate", "dob", "born",
		"batch", "batch_id", "batchid", "batch_no", "batchno",
		"ip", "client_ip", "clientip", "src_ip", "remote_ip",
		"session", "session_id", "sessionid", "sess",
		"container", "container_id", "containerid":
		return true
	}
	return false
}

// classifyHTTPBucketSlot assigns one HTTP request field to Plain, UUID, Date,
// or Unsafe symmetrically for both live requests and recorded mocks (never
// depending on whether a recording happens to have a bare receipt).
func classifyHTTPBucketSlot(fieldName, val string, isNull, forceUnsafe bool) integrations.ShapeBucketSlot {
	slot := integrations.ShapeBucketSlot{
		FieldName:      fieldName,
		Value:          val,
		IsNullOrAbsent: isNull,
	}
	if forceUnsafe {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isHTTPBucketUnsafeFieldName(fieldName) || isHTTPBucketLockOwnerFieldName(fieldName) || isHTTPBucketWeekdayField(fieldName) {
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
				unsafes[fullKey] = true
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
	var auth, cookie, apiKey string
	for k, v := range hdr {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "authorization":
			auth = strings.TrimSpace(v)
		case "cookie":
			cookie = strings.TrimSpace(v)
		case "x-api-key", "api-key":
			apiKey = strings.TrimSpace(v)
		}
	}
	if auth == "" && cookie == "" && apiKey == "" {
		return 0
	}
	lowerH := make(map[string]string, 3)
	if auth != "" {
		lowerH["authorization"] = auth
	}
	if cookie != "" {
		lowerH["cookie"] = cookie
	}
	if apiKey != "" {
		lowerH["x-api-key"] = apiKey
	}
	person := models.RequestPersonIdentity(lowerH, body)
	h := fnv.New64a()
	if person != "" {
		_, _ = h.Write([]byte("P:"))
		_, _ = h.Write([]byte(person))
		return h.Sum64()
	}
	_, _ = h.Write([]byte("H:"))
	_, _ = h.Write([]byte(auth))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(cookie))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(apiKey))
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

// httpBucketWeekdayMatchesLiveDate checks whether a live weekday value matches
// the calendar weekday of a live date slot (or now in zone).
func httpBucketWeekdayMatchesLiveDate(val string, liveSlots []integrations.ShapeBucketSlot, now time.Time, zone *time.Location) bool {
	for _, sl := range liveSlots {
		if sl.Class != integrations.ShapeBucketSlotDate || sl.IsNullOrAbsent {
			continue
		}
		s := strings.TrimSpace(sl.Value)
		if len(s) >= 10 {
			if dt, err := time.Parse("2006-01-02", s[:10]); err == nil {
				return httpBucketWeekdayMatchesTime(val, dt, nil)
			}
		}
	}
	return httpBucketWeekdayMatchesTime(val, now, zone)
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
		rIsDyn := dynamicval.IsUUID(rSegs[i]) || dynamicval.IsUUIDNoDash(rSegs[i]) || httpBucketValueLooksLikeDate(rSegs[i])
		lIsDyn := dynamicval.IsUUID(lSegs[i]) || dynamicval.IsUUIDNoDash(lSegs[i]) || httpBucketValueLooksLikeDate(lSegs[i])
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

	normPath := normalizeExactPath(input.url.Path)
	useCoarse := coarseWinKey != "" && coarseWinKey != exactWinKey && !exactGiant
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, seg, false, false))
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
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromQuery, name: name, rawKey: k, isUnsafe: true})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", false, true))
				continue
			}
			v := ""
			if len(vals) == 1 {
				v = vals[0]
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromQuery, name: name, rawKey: k})
			liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, v, v == "", false))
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
			// INBOX 12:04 #2 (F3): JSON-RPC root id beside "jsonrpc" is an
			// ephemeral correlation id (like HTTP/2 shape_bucket_extract.go).
			if bodyUnsafes[k] || (isJSONRPC && k == "id") {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k, isUnsafe: true})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", false, true))
				continue
			}
			if bodyNulls[k] {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", true, false))
				continue
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
			liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, bodyVals[k], false, false))
		}
	}

	if len(keys) == 0 || len(keys) > httpShapeBucketMaxSlots {
		return httpBucketLiveSpec{}, false
	}

	isWrite := !isReadOnlyHTTPInput(input)
	routeKey := exactWinKey
	if useCoarse {
		routeKey = coarseWinKey
	}
	if routeKey == "" {
		routeKey = input.method + ":" + input.url.Path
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

// extractHTTPShapeBucketRecord extracts one HTTP/1.1 recording's slots,
// data-bearing flag, answer hash, echo-ID flag, and login hash aligned to
// spec.slotKeys.
func extractHTTPShapeBucketRecord(m *models.Mock, spec httpBucketLiveSpec) integrations.ShapeBucketExtracted {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	if hasVariables(m) || len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 ||
		len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) || mocknoise.HasProvenMasks(m) {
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
	for _, sk := range spec.slotKeys {
		switch sk.origin {
		case httpBucketFromQuery:
			expectedQuery[sk.rawKey] = struct{}{}
		case httpBucketFromBody:
			expectedBody[sk.rawKey] = struct{}{}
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
	for k := range bodyUnsafes {
		if _, ok := expectedBody[k]; !ok {
			return integrations.ShapeBucketExtracted{Undecided: true}
		}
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
			slots[i] = classifyHTTPBucketSlot(sk.name, recPathSegs[sk.pathIdx], false, sk.isUnsafe)
		case httpBucketFromQuery:
			vals := recQuery[sk.rawKey]
			if len(vals) > 1 {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", false, true)
			} else if len(vals) == 0 || vals[0] == "" {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, sk.isUnsafe)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, vals[0], false, sk.isUnsafe)
			}
		case httpBucketFromBody:
			if sk.isUnsafe || bodyUnsafes[sk.rawKey] || (isJSONRPC && sk.rawKey == "id") {
				slots[i] = classifyHTTPBucketSlot(sk.name, bodyVals[sk.rawKey], false, true)
			} else if bodyNulls[sk.rawKey] {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false)
			} else if v, ok := bodyVals[sk.rawKey]; ok {
				slots[i] = classifyHTTPBucketSlot(sk.name, v, false, false)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false)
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

func httpBucketMockMatchesRoute(m *models.Mock, method string, liveDest destination, spec httpBucketLiveSpec, livePath string) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	// Staging-scoped outside index NEVER ingests per-test owned mocks (SBI-1).
	if m.TestModeInfo.IsFiltered {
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
			if !httpBucketMockMatchesRoute(m, method, liveDest, spec, livePath) {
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

// isHTTPBucketAllDigits reports whether s is a non-empty ASCII decimal integer.
func isHTTPBucketAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isHTTPBucketPlainDigitsOnlyEntity reports whether every non-date, non-unsafe
// entity slot in liveSlots is a short (<10 digit) plain decimal integer (and
// never a weekday field), matching 3.13.23's same-day gap read answer without
// admitting order-N, 12-hex, private IPs, batch numbers, or weekdays.
func isHTTPBucketPlainDigitsOnlyEntity(liveSlots []integrations.ShapeBucketSlot) bool {
	sawPlainNum := false
	for _, sl := range liveSlots {
		if sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUnsafe || sl.IsNullOrAbsent {
			continue
		}
		if isHTTPBucketUnsafeFieldName(sl.FieldName) {
			continue
		}
		if isHTTPBucketWeekdayField(sl.FieldName) {
			return false
		}
		trimmed := strings.TrimSpace(sl.Value)
		if !isHTTPBucketAllDigits(trimmed) || len(trimmed) >= 10 {
			return false
		}
		sawPlainNum = true
	}
	return sawPlainNum
}

// tryHTTPShapeBucketLookup queries the shared staging-scoped ShapeBucketIndex
// BEFORE the first HTTP/1.1 candidate walk (both RAM and giant off-heap Disk,
// in both M0 with KEPLOY_PROVEN unset and M1 with KEPLOY_PROVEN=1), following
// Rule 13 Final (INBOX 12:28): (1) own recordings, (2) recorded calls,
// (3) everyday writes via abacf4ee6a with atomic reservation, (4) 64-recording
// unused sliding window from present pause for heartbeat/lock-renewal only,
// (5) parity-first decision without per-caller walks for shapes > 256.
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
	liveDest := liveDestination(ctx, input)
	// Adapter Rule 4: when a test is open, ask the open test's OWN recordings
	// BEFORE consulting the staging outside index -- matching exact paths
	// immediately and deferring coarse dynamic-path refusals ONLY when an
	// unconsumed own recording could match via a dynamic UUID/date path segment
	// (never letting foreign plain-number, order-N, 12-hex, or weekday calls
	// steal own recordings or walk 12,000 recordings).
	hasCoarseOwnMock := false
	if !outsideTest && len(perTestMocks) > 0 {
		liveCoarse := idKey(input.method, input.url.Path)
		exactServing := integrations.ExactServing(mockDb)
		for _, pm := range perTestMocks {
			if pm == nil || pm.Kind != models.HTTP || pm.Spec.HTTPReq == nil {
				continue
			}
			isOwn := integrations.OwnedByOpenTest(mockDb, pm) || (!exactServing && pm.TestModeInfo.IsFiltered)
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
				if isReadOnlyHTTPInput(input) || !integrations.IsRecordingUsed(mockDb, pm) {
					return httpBucketFallback, nil, ""
				}
				continue
			}
			if idKey(input.method, recPath) == liveCoarse &&
				httpOwnCoarsePathCouldMatch(recPath, input.url.Path) &&
				!integrations.IsRecordingUsed(mockDb, pm) {
				hasCoarseOwnMock = true
			}
		}
	}
	refuseOrFallback := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if hasCoarseOwnMock {
			return httpBucketFallback, nil, ""
		}
		return httpBucketRefuse, nil, ""
	}
	useGiant := exactGiant || (coarseGiant && coarseWinKey != "")
	if !useGiant && len(residentMocks) < httpShapeBucketRAMMinMocks {
		return httpBucketFallback, nil, ""
	}
	exactMatch := provenswitch.On() && integrations.ExactServing(mockDb)
	spec, ok := buildHTTPBucketLiveSpec(input, liveDest, exactWinKey, coarseWinKey, exactGiant, autoURLDynamic, exactMatch)
	if !ok {
		return httpBucketFallback, nil, ""
	}

	rootDb := unwrapHTTPRootMockDb(mockDb)
	defer integrations.BeginWindowCall(rootDb)()

	var resByName map[string]*models.Mock
	if len(residentMocks) > 0 {
		resByName = make(map[string]*models.Mock, len(residentMocks))
		for _, m := range residentMocks {
			if m != nil && m.Name != "" && !m.TestModeInfo.IsFiltered {
				resByName[m.Name] = m
			}
		}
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
	// INBOX 12:14 #4 (a): always build from the WHOLE staged set across all
	// pauses (never the call's view or app-start filtered window) via
	// RangeAllRecordedSetByKeys -> RangeAllRecordedSet, falling back to
	// off-heap + resident streaming only on synthetic test DBs that implement
	// neither recorded-set ranger.
	streamFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		seen := make(map[string]struct{}, 128)
		stopped := false
		emitOne := func(m *models.Mock) bool {
			if sctx.Err() != nil {
				stopped = true
				return false
			}
			if !httpBucketMockMatchesRoute(m, input.method, liveDest, spec, livePath) {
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
				if lErr != nil || m == nil {
					return true
				}
				return emitOne(m)
			})
			if kErr != nil || stopped {
				return kErr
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
			if lErr != nil || m == nil {
				return true
			}
			return emitOne(m)
		})
		if aErr != nil || stopped {
			return aErr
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
			if err != nil || stopped {
				return err
			}
		}
		return streamHTTPResidentOutsideMocks(rootDb, input.method, liveDest, spec, livePath, emitOne)
	}

	// INBOX 11:40 #3: HTTP/1.1 leaves UUIDSafeInView at default false (never
	// refuses new UUID reads on same day or app start; posPreferUUID still
	// narrows recorded UUIDs to their own recordings).
	cfg := integrations.ShapeBucketConfig{
		Kind:           models.HTTP,
		SubKind:        httpShapeBucketSubKind,
		IsWrite:        spec.isWrite,
		UUIDSafeInView: false,
		Shape:          spec.shape,
		Stream:         streamFn,
		StreamResident: streamResidentFn,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			return extractHTTPShapeBucketRecord(m, spec)
		},
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, mockDb, cfg)
	if err != nil || idx == nil || !idx.Complete || idx.Truncated || idx.NumRecs == 0 {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	hasDroppedForSize := false
	hasUnsafeOrDroppedIDPos := false
	for p := 0; p < idx.NumSlots; p++ {
		if idx.PosDroppedForSize(p) {
			hasDroppedForSize = true
			hasUnsafeOrDroppedIDPos = true
		}
		if p < len(spec.liveSlots) {
			sl := spec.liveSlots[p]
			if !idx.PosIsDate(p) && !isHTTPBucketUnsafeFieldName(sl.FieldName) &&
				!isHTTPBucketLockOwnerFieldName(sl.FieldName) && !isHTTPBucketWeekdayField(sl.FieldName) &&
				!spec.slotKeys[p].isUnsafe {
				if idx.PosUnsafe(p) && !idx.PosPreferUUID(p) {
					hasUnsafeOrDroppedIDPos = true
				}
			}
		}
	}
	shapeAllAnswersEqual := idx.AllAnswersEqual && !idx.AllEchoID

	curPause, _, hasPause := integrations.CurrentPauseIndex(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	dateChanged := spec.hasDateSlot && !httpBucketLiveDateMatchesAnyRecordedDay(idx, spec.liveSlots)
	beforeFirst := isHTTPBeforeFirstTest(mockDb)
	bigShape := idx.NumRecs > httpShapeBucketBigShapeThreshold && !beforeFirst && !hasCoarseOwnMock && !hasDroppedForSize

	livePerson := ""
	if spec.loginHash != 0 {
		liveH := buildLiveHeaderLower(input.header)
		livePerson = models.RequestPersonIdentity(liveH, string(input.body))
	}

	// INBOX 12:04 #2/#3, 12:14 #4 (c), 12:22 #4, 12:25 (a)-(d): compare every
	// hydrated candidate against the live request's login identity and every
	// slot before handing a narrowed slice to match.go.
	candidateFitsLive := func(m *models.Mock, allowPlainNumGap, allowEphemeralOnly bool) bool {
		if m == nil || !httpBucketMockMatchesRoute(m, input.method, liveDest, spec, livePath) {
			return false
		}
		recEx := extractHTTPShapeBucketRecord(m, spec)
		if recEx.Undecided || len(recEx.Slots) != len(spec.liveSlots) {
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
			if !spec.isWrite && (idx.PosIsDate(p) || liveSl.Class == integrations.ShapeBucketSlotDate) {
				continue
			}
			if lv == rv {
				continue
			}
			if !spec.isWrite && isHTTPBucketWeekdayField(liveSl.FieldName) {
				// INBOX 12:25 (b): read with recorded ID + moved date + weekday
				// matching live date returns the recorded ID's own row.
				if dateChanged && httpBucketWeekdayMatchesLiveDate(lv, spec.liveSlots, now, httpAppZoneOf(ctx)) {
					continue
				}
				return false
			}
			if !spec.isWrite && allowPlainNumGap && isHTTPBucketEntityIDField(liveSl.FieldName) && !isHTTPBucketWeekdayField(liveSl.FieldName) &&
				isHTTPBucketAllDigits(lv) && len(lv) < 10 {
				continue
			}
			if !spec.isWrite && allowPlainNumGap && !dateChanged &&
				(liveSl.Class == integrations.ShapeBucketSlotUUID || dynamicval.IsWrappedOrBareStructuredID(lv)) {
				continue
			}
			if spec.isWrite {
				// INBOX 12:22 #4: frozen shared admit list alone decides every
				// differing column (including date, locked_by, weekday, ID).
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

	refuseUnclear := integrations.ShapeBucketRefuseUnclearOff
	if spec.isWrite {
		if !spec.hasLockOwner {
			refuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
		}
	} else if !beforeFirst {
		// On HTTP/1.1 reads after app start, 3.13.23 refuses non-UUID entity
		// IDs (order-N, 12-hex, private IP) while Push #3 keeps UUID &
		// sess:<uuid> in posPreferUUID (never refused on same day).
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

	// Always hydrate through live store lookup (HydrateWindowMockByName checks
	// resident memory first in O(1) and returns the live pointer -- zero stale
	// global cache pointers across UpdateUnFilteredMock).
	hydrateOne := func(name string) (*models.Mock, error) {
		if name == "" {
			return nil, nil
		}
		if useGiant {
			return integrations.HydrateWindowMockByName(mockDb, models.HTTP, []string{spec.winKey}, name)
		}
		if m := resByName[name]; m != nil {
			return m, nil
		}
		return integrations.HydrateWindowMockByName(mockDb, models.HTTP, []string{spec.winKey}, name)
	}

	wClaims := httpBucketWriteClaimsFor(mockDb)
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

	// Rule 13 Final step (4): scan at most 64 unused recordings of the shape in
	// recorded order starting at the present pause's first unused recording.
	// May ONLY answer (heartbeat / polling loop / lock renewal > 256); never
	// proves a refusal and never says "all answers are equal".
	scanWindow64 := func() (*models.Mock, string) {
		if !bigShape {
			return nil, ""
		}
		if !spec.isWrite && spec.hasWeekdaySlot {
			return nil, ""
		}
		if spec.isWrite && (idx.AllEchoID || idx.AllAnswersHaveData) {
			return nil, ""
		}
		startIdx := 0
		if hasPause && curPause > 0 {
			for i := 0; i < idx.NumRecs; i++ {
				if idx.RecPauseIdx(uint32(i)) >= curPause {
					startIdx = i
					break
				}
			}
		}
		checked := 0
		for offset := 0; offset < idx.NumRecs && checked < httpShapeBucketWindow64; offset++ {
			if ctx.Err() != nil {
				return nil, ""
			}
			ri := uint32((startIdx + offset) % idx.NumRecs)
			name := idx.RecName(ri)
			if name == "" {
				continue
			}
			if spec.isWrite {
				if meta, okM := idx.RecMeta(ri); okM && meta.Flags&integrations.ShapeBucketRecEchoesID != 0 {
					continue
				}
				if isWriteSpent(name) {
					continue
				}
			}
			checked++
			m, hErr := hydrateOne(name)
			if hErr != nil || m == nil {
				continue
			}
			if spec.isWrite {
				if integrations.IsRecordingUsed(mockDb, m) {
					continue
				}
				if !candidateFitsLive(m, false, false) {
					continue
				}
				if wClaims != nil && !wClaims.tryReserve(name) {
					continue
				}
				return m, name
			}
			if candidateFitsLive(m, false, false) {
				return m, ""
			}
		}
		return nil, ""
	}

	// Rule 13 Final step (5): parity-first immediate decision for shapes > 256
	// when (1)-(4) found nothing, with zero further recording reads.
	bigShapeStep5 := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if !spec.isWrite {
			ephemeralOnly := !spec.useCoarse && shapeAllAnswersEqual && allHTTPBucketUnsafeSlotsEphemeral(spec.liveSlots)
			if ephemeralOnly && idx.NumRecs > 0 {
				if firstName := idx.RecName(0); firstName != "" {
					if picked, hErr := hydrateOne(firstName); hErr == nil && picked != nil && candidateFitsLive(picked, false, true) {
						return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
					}
				}
			}
			sameDayParityRead := !dateChanged && !spec.hasWeekdaySlot &&
				((spec.hasUUIDSlot && !spec.hasNonUUIDSafe) || (outsideTest && isHTTPBucketPlainDigitsOnlyEntity(spec.liveSlots)))
			if sameDayParityRead && idx.NumRecs > 0 {
				// First by recorded order (includes app-start recordings like
				// 1900001 / 679ca37c) without loading the remaining recordings.
				if firstName := idx.RecName(0); firstName != "" {
					if picked, hErr := hydrateOne(firstName); hErr == nil && picked != nil && candidateFitsLive(picked, true, false) {
						return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
					}
				}
			}
		}
		return refuseOrFallback()
	}

	ephemeralEqualRead := !spec.isWrite && !spec.useCoarse && shapeAllAnswersEqual && allHTTPBucketUnsafeSlotsEphemeral(spec.liveSlots)

	res := idx.Query(spec.liveSlots, qOpts)
	switch res.Status {
	case integrations.ShapeBucketQueryNeverRecorded:
		if !spec.isWrite {
			if beforeFirst {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if bigShape {
				return bigShapeStep5()
			}
			if spec.hasUUIDSlot && !dateChanged && !spec.hasNonUUIDSafe && !spec.hasWeekdaySlot {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if outsideTest && !dateChanged && !spec.hasWeekdaySlot && isHTTPBucketPlainDigitsOnlyEntity(spec.liveSlots) {
				if firstName := idx.RecName(0); firstName != "" {
					if picked, hErr := hydrateOne(firstName); hErr == nil && picked != nil && candidateFitsLive(picked, true, false) {
						return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
					}
				}
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			return refuseOrFallback()
		}
		return refuseOrFallback()

	case integrations.ShapeBucketQueryNoneInPresentPause, integrations.ShapeBucketQueryNoneVisible:
		if bigShape {
			if picked, preRes := scanWindow64(); picked != nil {
				if spec.isWrite {
					return httpBucketNarrowed, []*models.Mock{picked}, preRes
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
			}
			return bigShapeStep5()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""

	case integrations.ShapeBucketQueryUseSlowPath:
		if ephemeralEqualRead && idx.NumRecs > 0 {
			if firstName := idx.RecName(0); firstName != "" {
				if picked, hErr := hydrateOne(firstName); hErr == nil && picked != nil && candidateFitsLive(picked, false, true) {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
				}
			}
		}
		if bigShape {
			if picked, preRes := scanWindow64(); picked != nil {
				if spec.isWrite {
					return httpBucketNarrowed, []*models.Mock{picked}, preRes
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
			}
			return bigShapeStep5()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	if res.GiantBucket {
		// INBOX 12:04 #2 & 12:25 (b): allow giant-bucket read narrowing when
		// every unsafe slot is ephemeral or a weekday field (verified per-rec
		// by candidateFitsLive).
		allUnsafeReadOK := true
		for _, sl := range spec.liveSlots {
			if sl.Class == integrations.ShapeBucketSlotUnsafe &&
				!isHTTPBucketUnsafeFieldName(sl.FieldName) && !isHTTPBucketWeekdayField(sl.FieldName) {
				allUnsafeReadOK = false
				break
			}
		}
		readFastAllowed := !spec.isWrite && !hasUnsafeOrDroppedIDPos &&
			((allUnsafeReadOK && (!spec.useCoarse || idx.UUIDSafeInView || spec.hasUUIDSlot || spec.hasNonUUIDSafe)) ||
				ephemeralEqualRead)
		if readFastAllowed {
			// INBOX 11:50 #1, 11:51 #3, SR#205/#206: repeatable HTTP reads
			// NEVER consume or mark recordings spent in ShapeBucketIndex --
			// RepeatableRead is ALWAYS true and callback ALWAYS returns
			// ClaimWonKeepUnspent after comparing the candidate against live.
			var picked *models.Mock
			cRes, cErr := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, spec.liveSlots, qOpts,
				integrations.ShapeBucketClaimOpts{RepeatableRead: true}, nil,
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
					if !candidateFitsLive(m, false, ephemeralEqualRead) {
						if spec.hasWeekdaySlot {
							// Weekday mismatch on a uniform-weekday bucket: stop
							// after 1 comparison instead of scanning 64 recs.
							return integrations.ShapeBucketClaimStop, nil
						}
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					picked = m
					return integrations.ShapeBucketClaimWonKeepUnspent, nil
				},
			)
			if cErr == nil && cRes.Won && picked != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
			}
			if bigShape {
				if wPicked, _ := scanWindow64(); wPicked != nil {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{wPicked}, ""
				}
				return bigShapeStep5()
			}
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		// B3 + B4: giant bare-receipt writes run in BOTH gap AND open (with
		// PresentPauseOnly in gap), allow lock-owner/ephemeral unsafe slots
		// (verified by AdmitBareReceiptWriteDiffWithOptions in candidateFitsLive),
		// pass live isSpent, return SkipCaller on m==nil, and atomically
		// reserve via wClaims.tryReserve so 200 callers get 200 distinct recs.
		allUnsafeWriteOK := true
		for _, sl := range spec.liveSlots {
			if sl.Class == integrations.ShapeBucketSlotUnsafe &&
				!isHTTPBucketUnsafeFieldName(sl.FieldName) && !isHTTPBucketLockOwnerFieldName(sl.FieldName) && !isHTTPBucketWeekdayField(sl.FieldName) {
				allUnsafeWriteOK = false
				break
			}
		}
		if spec.isWrite && !idx.UUIDSafeInView && !idx.AllEchoID && !idx.AllAnswersHaveData && allUnsafeWriteOK && !hasUnsafeOrDroppedIDPos {
			claimOpts := qOpts
			claimOpts.PresentPauseOnly = outsideTest
			var candidate *models.Mock
			var preResName string
			cRes, cErr := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, spec.liveSlots, claimOpts,
				integrations.ShapeBucketClaimOpts{}, isWriteSpent,
				func(_ uint32, name string, meta integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
					if meta.Flags&integrations.ShapeBucketRecEchoesID != 0 {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					if isWriteSpent(name) {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					m, hErr := hydrateOne(name)
					if hErr != nil {
						return integrations.ShapeBucketClaimStop, hErr
					}
					if m == nil {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					if integrations.IsRecordingUsed(mockDb, m) {
						return integrations.ShapeBucketClaimAlreadySpent, nil
					}
					if !candidateFitsLive(m, false, false) {
						return integrations.ShapeBucketClaimStop, nil
					}
					if wClaims != nil && !wClaims.tryReserve(name) {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					candidate = m
					preResName = name
					return integrations.ShapeBucketClaimWon, nil
				},
			)
			if cErr == nil && cRes.Won && candidate != nil {
				return httpBucketNarrowed, []*models.Mock{candidate}, preResName
			}
			if preResName != "" && wClaims != nil {
				wClaims.unreserve(preResName)
			}
			if bigShape && cRes.Outcome == integrations.ShapeBucketClaimOutcomeStopped {
				return bigShapeStep5()
			}
		}
		if bigShape {
			if wPicked, preRes := scanWindow64(); wPicked != nil {
				if spec.isWrite {
					return httpBucketNarrowed, []*models.Mock{wPicked}, preRes
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{wPicked}, ""
			}
			return bigShapeStep5()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	if len(res.Candidates) == 0 {
		if bigShape {
			if wPicked, preRes := scanWindow64(); wPicked != nil {
				if spec.isWrite {
					return httpBucketNarrowed, []*models.Mock{wPicked}, preRes
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{wPicked}, ""
			}
			return bigShapeStep5()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	narrowed := make([]*models.Mock, 0, len(res.Candidates))
	for _, rIdx := range res.Candidates {
		m, hErr := hydrateOne(idx.RecName(rIdx))
		if hErr != nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		if m != nil && candidateFitsLive(m, false, false) {
			narrowed = append(narrowed, m)
		}
	}
	if len(narrowed) == 0 {
		if bigShape {
			if wPicked, preRes := scanWindow64(); wPicked != nil {
				if spec.isWrite {
					return httpBucketNarrowed, []*models.Mock{wPicked}, preRes
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{wPicked}, ""
			}
			return bigShapeStep5()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	if !spec.isWrite && len(narrowed) == 1 && !integrations.OwnedByOpenTest(mockDb, narrowed[0]) {
		return httpBucketNarrowedRepeatableRead, narrowed, ""
	}
	return httpBucketNarrowed, narrowed, ""
}
