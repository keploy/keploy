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
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

const (
	httpShapeBucketMaxBodyBytes     = 64 << 10
	httpShapeBucketMaxJSONDepth     = 3
	httpShapeBucketMaxSlots         = 24
	httpShapeBucketRAMMinMocks      = 64
	httpShapeBucketSubKind          = 1
	httpShapeBucketMaxSeenSlotEntry = 100000
)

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

type httpBucketHydrateKey struct {
	gen    uint64
	winKey string
	name   string
}

type httpBucketHydrateWait struct {
	done chan struct{}
	mock *models.Mock
	err  error
}

// httpBucketShapeMeta stores lightweight per-shape metadata computed ONCE
// during index build (zero pointers to *models.Mock, bounded memory).
type httpBucketShapeMeta struct {
	allEq        bool
	recCount     uint32
	cursor       *atomic.Uint64
	sampleRecAt  time.Time
	sampleVals   []string
	seenSlotHash map[uint64]struct{}
	seenComplete bool
}

type httpBucketHydrateCache struct {
	mu       sync.Mutex
	gen      uint64
	entries  map[httpBucketHydrateKey]*models.Mock
	inflight map[httpBucketHydrateKey]*httpBucketHydrateWait
	meta     map[string]httpBucketShapeMeta
}

var globalHTTPBucketHydrateCache httpBucketHydrateCache

func hashHTTPBucketSlotVal(slotIdx int, trimmed string) uint64 {
	h := fnv.New64a()
	var buf [4]byte
	buf[0] = byte(slotIdx)
	buf[1] = byte(slotIdx >> 8)
	_, _ = h.Write(buf[:2])
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(trimmed))
	return h.Sum64()
}

func lookupOrHydrateHTTPBucket(
	gen uint64,
	winKey, name string,
	load func() (*models.Mock, error),
) (*models.Mock, error) {
	if gen == 0 || name == "" {
		return load()
	}
	key := httpBucketHydrateKey{gen: gen, winKey: winKey, name: name}
	globalHTTPBucketHydrateCache.mu.Lock()
	if globalHTTPBucketHydrateCache.gen != gen {
		globalHTTPBucketHydrateCache.gen = gen
		globalHTTPBucketHydrateCache.entries = make(map[httpBucketHydrateKey]*models.Mock, 8)
		globalHTTPBucketHydrateCache.inflight = make(map[httpBucketHydrateKey]*httpBucketHydrateWait, 4)
		globalHTTPBucketHydrateCache.meta = make(map[string]httpBucketShapeMeta, 8)
	}
	if m := globalHTTPBucketHydrateCache.entries[key]; m != nil {
		globalHTTPBucketHydrateCache.mu.Unlock()
		return m, nil
	}
	if w := globalHTTPBucketHydrateCache.inflight[key]; w != nil {
		globalHTTPBucketHydrateCache.mu.Unlock()
		<-w.done
		return w.mock, w.err
	}
	w := &httpBucketHydrateWait{done: make(chan struct{})}
	if globalHTTPBucketHydrateCache.inflight == nil {
		globalHTTPBucketHydrateCache.inflight = make(map[httpBucketHydrateKey]*httpBucketHydrateWait, 4)
	}
	globalHTTPBucketHydrateCache.inflight[key] = w
	globalHTTPBucketHydrateCache.mu.Unlock()

	m, err := load()
	w.mock, w.err = m, err

	globalHTTPBucketHydrateCache.mu.Lock()
	if globalHTTPBucketHydrateCache.gen == gen {
		delete(globalHTTPBucketHydrateCache.inflight, key)
		if err == nil && m != nil {
			if len(globalHTTPBucketHydrateCache.entries) >= 32 {
				globalHTTPBucketHydrateCache.entries = make(map[httpBucketHydrateKey]*models.Mock, 8)
			}
			globalHTTPBucketHydrateCache.entries[key] = m
		}
	}
	close(w.done)
	globalHTTPBucketHydrateCache.mu.Unlock()
	return m, err
}

func setHTTPBucketShapeMeta(gen uint64, shape string, meta httpBucketShapeMeta) {
	if gen == 0 || shape == "" {
		return
	}
	globalHTTPBucketHydrateCache.mu.Lock()
	defer globalHTTPBucketHydrateCache.mu.Unlock()
	if globalHTTPBucketHydrateCache.gen != gen {
		globalHTTPBucketHydrateCache.gen = gen
		globalHTTPBucketHydrateCache.entries = make(map[httpBucketHydrateKey]*models.Mock, 8)
		globalHTTPBucketHydrateCache.inflight = make(map[httpBucketHydrateKey]*httpBucketHydrateWait, 4)
		globalHTTPBucketHydrateCache.meta = make(map[string]httpBucketShapeMeta, 8)
	}
	if len(globalHTTPBucketHydrateCache.meta) >= 64 {
		globalHTTPBucketHydrateCache.meta = make(map[string]httpBucketShapeMeta, 8)
	}
	if meta.cursor == nil {
		meta.cursor = &atomic.Uint64{}
	}
	globalHTTPBucketHydrateCache.meta[shape] = meta
}

func getHTTPBucketShapeMeta(gen uint64, shape string) (httpBucketShapeMeta, bool) {
	if gen == 0 || shape == "" {
		return httpBucketShapeMeta{}, false
	}
	globalHTTPBucketHydrateCache.mu.Lock()
	defer globalHTTPBucketHydrateCache.mu.Unlock()
	if globalHTTPBucketHydrateCache.gen != gen || globalHTTPBucketHydrateCache.meta == nil {
		return httpBucketShapeMeta{}, false
	}
	v, ok := globalHTTPBucketHydrateCache.meta[shape]
	return v, ok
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
	hasNonUUIDSafe bool
}

// isHTTPBucketUnsafeFieldName flags HTTP request field names whose values the
// matcher allows to vary across calls (ephemeral request/trace IDs, counters,
// measured latencies/durations, timestamps, nonces).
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
		"day_of_week", "weekday", "dow",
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
// or Unsafe. Shared Push #3 slot classification in ShapeBucketIndex performs
// all D1 safety and AllowUnclearRefusal downgrades automatically so entity and
// bare-receipt fields carrying order-N, 12-hex, private IP, sess:<uuid>,
// batch numbers, or weekdays are indexed cleanly without pre-downgrading.
func classifyHTTPBucketSlot(fieldName, val string, isNull, forceUnsafe, bareReceipt bool) integrations.ShapeBucketSlot {
	slot := integrations.ShapeBucketSlot{
		FieldName:      fieldName,
		Value:          val,
		IsNullOrAbsent: isNull,
	}
	if forceUnsafe {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isHTTPBucketUnsafeFieldName(fieldName) || isHTTPBucketLockOwnerFieldName(fieldName) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
		return slot
	}
	if isNull {
		if !bareReceipt && !isHTTPBucketEntityIDField(fieldName) {
			slot.Class = integrations.ShapeBucketSlotUnsafe
			return slot
		}
		slot.Class = integrations.ShapeBucketSlotPlain
		return slot
	}
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		slot.IsNullOrAbsent = true
		if !bareReceipt && !isHTTPBucketEntityIDField(fieldName) {
			slot.Class = integrations.ShapeBucketSlotUnsafe
			return slot
		}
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
	if !bareReceipt && !isHTTPBucketEntityIDField(fieldName) {
		slot.Class = integrations.ShapeBucketSlotUnsafe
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
		httpBucketValueLooksLikeDate(seg) || dynamicval.IsWrappedOrBareStructuredID(seg) {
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
		if strings.Contains(respBody, v) {
			return true
		}
	}
	return false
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
	useCoarse := autoURLDynamic && coarseWinKey != "" && coarseWinKey != exactWinKey && !exactGiant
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, seg, false, false, false))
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", false, true, false))
				continue
			}
			v := ""
			if len(vals) == 1 {
				v = vals[0]
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromQuery, name: name, rawKey: k})
			liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, v, v == "", false, false))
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
		for _, k := range bNames {
			name := "body." + k
			if bodyUnsafes[k] {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k, isUnsafe: true})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", false, true, false))
				continue
			}
			if bodyNulls[k] {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", true, false, false))
				continue
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
			liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, bodyVals[k], false, false, false))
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
	hasNonUUIDSafe := false
	for _, sl := range liveSlots {
		if isHTTPBucketLockOwnerFieldName(sl.FieldName) {
			hasLockOwner = true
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
	if hasVariables(m) || len(m.Noise) > 0 || len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) {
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
	bareReceipt := spec.isWrite && !hasData

	slots := make([]integrations.ShapeBucketSlot, len(spec.slotKeys))
	for i, sk := range spec.slotKeys {
		switch sk.origin {
		case httpBucketFromPath:
			if sk.pathIdx < 0 || sk.pathIdx >= len(recPathSegs) {
				return integrations.ShapeBucketExtracted{Undecided: true}
			}
			slots[i] = classifyHTTPBucketSlot(sk.name, recPathSegs[sk.pathIdx], false, sk.isUnsafe, bareReceipt)
		case httpBucketFromQuery:
			vals := recQuery[sk.rawKey]
			if len(vals) > 1 {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", false, true, bareReceipt)
			} else if len(vals) == 0 || vals[0] == "" {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, sk.isUnsafe, bareReceipt)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, vals[0], false, sk.isUnsafe, bareReceipt)
			}
		case httpBucketFromBody:
			if sk.isUnsafe || bodyUnsafes[sk.rawKey] {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", false, true, bareReceipt)
			} else if bodyNulls[sk.rawKey] {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false, bareReceipt)
			} else if v, ok := bodyVals[sk.rawKey]; ok {
				slots[i] = classifyHTTPBucketSlot(sk.name, v, false, false, bareReceipt)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false, bareReceipt)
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
)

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
// entity slot in liveSlots is a short (<10 digit) plain decimal integer (e.g.
// GET /own/8900100?before=2026-12-27), matching 3.13.23's same-day gap read
// answer without admitting order-N, 12-hex, private IPs, or batch numbers.
func isHTTPBucketPlainDigitsOnlyEntity(liveSlots []integrations.ShapeBucketSlot) bool {
	sawPlainNum := false
	for _, sl := range liveSlots {
		if sl.Class == integrations.ShapeBucketSlotDate || sl.Class == integrations.ShapeBucketSlotUnsafe || sl.IsNullOrAbsent {
			continue
		}
		if isHTTPBucketUnsafeFieldName(sl.FieldName) {
			continue
		}
		trimmed := strings.TrimSpace(sl.Value)
		if !isHTTPBucketAllDigits(trimmed) || len(trimmed) >= 10 {
			return false
		}
		sawPlainNum = true
	}
	return sawPlainNum
}

// httpBucketWriteFastAdmitRefuse enforces the frozen shared write admit list
// (dynamicval.AdmitBareReceiptWriteDiffWithOptions) in O(1) using the
// per-shape seen-value hash set built once alongside the index: if any
// non-date value is absent from every recording in the shape AND fails the
// shared dynamicval admit list, refuse immediately without walking 12k
// recordings per caller.
func httpBucketWriteFastAdmitRefuse(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	idx *integrations.ShapeBucketIndex,
	spec httpBucketLiveSpec,
	meta httpBucketShapeMeta,
	now time.Time,
	dateChanged bool,
) bool {
	if !spec.isWrite || !meta.seenComplete || len(meta.seenSlotHash) == 0 || len(meta.sampleVals) != len(spec.liveSlots) {
		return false
	}
	bareReceipt := !idx.AllAnswersHaveData || idx.AllAnswersEqual
	baseOpts := integrations.DynamicValOptions(mockDb, meta.sampleRecAt)
	if baseOpts.Now.IsZero() {
		baseOpts.Now = now
	}
	if baseOpts.AppZone == nil {
		baseOpts.AppZone = httpAppZoneOf(ctx)
	}
	for p, sl := range spec.liveSlots {
		if idx.PosIsDate(p) || sl.Class == integrations.ShapeBucketSlotDate || sl.IsNullOrAbsent {
			continue
		}
		if isHTTPBucketUnsafeFieldName(sl.FieldName) {
			continue
		}
		trimmed := strings.TrimSpace(sl.Value)
		if trimmed == "" {
			continue
		}
		if _, seen := meta.seenSlotHash[hashHTTPBucketSlotVal(p, trimmed)]; seen {
			continue
		}
		sampleRec := strings.TrimSpace(meta.sampleVals[p])
		if sampleRec == "" || sampleRec == trimmed {
			continue
		}
		fieldName := httpWriteAdmitFieldName(input, sl.FieldName)
		fieldOpts := baseOpts
		fieldOpts.FieldName = fieldName
		if len(sampleRec) >= 6 && len(trimmed) >= 6 && !fieldOpts.RecordedAt.IsZero() && dynamicval.MatchTimestamp(sampleRec, trimmed, fieldOpts) {
			continue
		}
		if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, sampleRec, trimmed, fieldOpts) {
			continue
		}
		if bareReceipt || dateChanged || isHTTPBucketEntityIDField(sl.FieldName) {
			return true
		}
	}
	return false
}

// httpBucketReadFastUnseenRefuse refuses unseen non-UUID/non-wrapped-UUID
// entity IDs (such as 12-hex container IDs, order-N, or private IPs on path.*
// or entity query.*) in O(1) when ShapeBucketIndex left the slot posUnsafe,
// matching 3.13.23 without per-caller cohort walks.
func httpBucketReadFastUnseenRefuse(
	idx *integrations.ShapeBucketIndex,
	spec httpBucketLiveSpec,
	meta httpBucketShapeMeta,
	outsideTest bool,
	dateChanged bool,
) bool {
	if spec.isWrite || !meta.seenComplete || len(meta.seenSlotHash) == 0 || len(meta.sampleVals) != len(spec.liveSlots) {
		return false
	}
	for p, sl := range spec.liveSlots {
		if idx.PosIsDate(p) || sl.Class == integrations.ShapeBucketSlotDate || sl.IsNullOrAbsent {
			continue
		}
		if isHTTPBucketUnsafeFieldName(sl.FieldName) || !isHTTPBucketEntityIDField(sl.FieldName) {
			continue
		}
		trimmed := strings.TrimSpace(sl.Value)
		if trimmed == "" {
			continue
		}
		if _, seen := meta.seenSlotHash[hashHTTPBucketSlotVal(p, trimmed)]; seen {
			continue
		}
		// Never refuse bare or wrapped UUIDs (UUID, sess:<uuid>) on same-day
		// reads; next-day dated reads with changed date are refused.
		if dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed) ||
			dynamicval.IsULID(trimmed) || dynamicval.IsObjectID(trimmed) || dynamicval.IsKSUID(trimmed) ||
			dynamicval.IsWrappedOrBareStructuredID(trimmed) {
			if dateChanged {
				return true
			}
			continue
		}
		// Same-day plain-number gap reads stay answered as 3.13.23 does.
		if outsideTest && !dateChanged && isHTTPBucketAllDigits(trimmed) && len(trimmed) < 10 {
			continue
		}
		return true
	}
	return false
}

// tryHTTPShapeBucketLookup queries the shared staging-scoped ShapeBucketIndex
// BEFORE the first HTTP/1.1 candidate walk (both RAM and giant off-heap Disk).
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
) (httpShapeBucketOutcome, []*models.Mock) {
	if ctx.Err() != nil || mockDb == nil || input == nil || input.url == nil {
		return httpBucketFallback, nil
	}
	if openOnly || refusedOnly || fallbackOnly || isDryMatch(ctx) ||
		schemaNoiseStrict || envrewrite.Active(ctx) ||
		len(userBodyNoise) > 0 || len(urlNoise) > 0 {
		return httpBucketFallback, nil
	}
	if !integrations.ExactServing(mockDb) && !provenswitch.On() {
		return httpBucketFallback, nil
	}
	liveDest := liveDestination(ctx, input)
	// Adapter rule 1: when a test is open, ask the open test's OWN recordings
	// before consulting the outside-cohort index so an own recording on the
	// same method+exact path is never refused or shadowed.
	if !outsideTest && len(perTestMocks) > 0 {
		for _, pm := range perTestMocks {
			if pm == nil || pm.Kind != models.HTTP || pm.Spec.HTTPReq == nil {
				continue
			}
			if string(pm.Spec.HTTPReq.Method) != input.method {
				continue
			}
			if !sameDestination(liveDest, recordedDestination(pm)) {
				continue
			}
			if recPath, _ := recordedStrictURL(pm); recPath == input.url.Path {
				return httpBucketFallback, nil
			}
		}
	}
	useGiant := exactGiant || (autoURLDynamic && coarseGiant && coarseWinKey != "")
	if !useGiant && len(residentMocks) < httpShapeBucketRAMMinMocks {
		return httpBucketFallback, nil
	}
	exactMatch := provenswitch.On() && integrations.ExactServing(mockDb)
	spec, ok := buildHTTPBucketLiveSpec(input, liveDest, exactWinKey, coarseWinKey, exactGiant, autoURLDynamic, exactMatch)
	if !ok {
		return httpBucketFallback, nil
	}

	var (
		resByName map[string]*models.Mock
		streamFn  func(context.Context, func(*models.Mock) bool) error
	)
	if len(residentMocks) > 0 {
		resByName = make(map[string]*models.Mock, len(residentMocks))
		for _, m := range residentMocks {
			if m != nil && m.Name != "" {
				resByName[m.Name] = m
			}
		}
	}
	if !useGiant {
		streamFn = func(_ context.Context, visit func(*models.Mock) bool) error {
			for _, m := range residentMocks {
				if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
					continue
				}
				if string(m.Spec.HTTPReq.Method) != input.method {
					continue
				}
				if !sameDestination(liveDest, recordedDestination(m)) {
					continue
				}
				recPath, _ := recordedStrictURL(m)
				if spec.useCoarse {
					if idKey(input.method, recPath) != spec.coarsePathKey {
						continue
					}
				} else if recPath != input.url.Path {
					continue
				}
				if !visit(m) {
					return nil
				}
			}
			return nil
		}
	} else {
		streamFn = func(sctx context.Context, visit func(*models.Mock) bool) error {
			return mergeHTTPGiantChunksCtx(sctx, mockDb, perTestMocks, []string{spec.winKey}, 512, func(chunk []*models.Mock) bool {
				for _, m := range chunk {
					if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
						continue
					}
					if string(m.Spec.HTTPReq.Method) != input.method {
						continue
					}
					if !sameDestination(liveDest, recordedDestination(m)) {
						continue
					}
					recPath, _ := recordedStrictURL(m)
					if spec.useCoarse {
						if idKey(input.method, recPath) != spec.coarsePathKey {
							continue
						}
					} else if recPath != input.url.Path {
						continue
					}
					if !visit(m) {
						return false
					}
				}
				return true
			})
		}
	}

	var stagingGen uint64
	if sg, okSG := mockDb.(integrations.StagingGenerations); okSG {
		stagingGen = sg.StagingGeneration()
	}

	var (
		builtNow     bool
		recCount     uint32
		sampleRecAt  time.Time
		sampleVals   []string
		seenSlotHash map[uint64]struct{}
		seenComplete = true
	)

	cfg := integrations.ShapeBucketConfig{
		Kind:             models.HTTP,
		SubKind:          httpShapeBucketSubKind,
		IsWrite:          spec.isWrite,
		UUIDUnsafeInView: !spec.isWrite && !spec.hasDateSlot,
		Shape:            spec.shape,
		Stream:           streamFn,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			builtNow = true
			recCount++
			ex := extractHTTPShapeBucketRecord(m, spec)
			if ex.Undecided {
				seenComplete = false
				return ex
			}
			if sampleVals == nil && len(ex.Slots) == len(spec.slotKeys) {
				sampleRecAt = recordedTimestampOf(m)
				sampleVals = make([]string, len(ex.Slots))
				for i, sl := range ex.Slots {
					sampleVals[i] = strings.TrimSpace(sl.Value)
				}
			}
			if seenComplete && len(ex.Slots) == len(spec.slotKeys) {
				if seenSlotHash == nil {
					seenSlotHash = make(map[uint64]struct{}, 256)
				}
				for i, sl := range ex.Slots {
					if sl.Class == integrations.ShapeBucketSlotDate || sl.IsNullOrAbsent {
						continue
					}
					if isHTTPBucketUnsafeFieldName(sl.FieldName) || isHTTPBucketLockOwnerFieldName(sl.FieldName) {
						continue
					}
					tv := strings.TrimSpace(sl.Value)
					if tv == "" {
						continue
					}
					if len(seenSlotHash) >= httpShapeBucketMaxSeenSlotEntry {
						seenComplete = false
						seenSlotHash = nil
						break
					}
					seenSlotHash[hashHTTPBucketSlotVal(i, tv)] = struct{}{}
				}
			}
			return ex
		},
	}
	idx, _, err := integrations.GetOrBuildShapeBucketIndex(ctx, mockDb, cfg)
	if err != nil || idx == nil || !idx.Complete || idx.Truncated || idx.NumRecs == 0 {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil
	}
	anyDroppedForSize := false
	for p := 0; p < idx.NumSlots; p++ {
		if idx.PosDroppedForSize(p) {
			anyDroppedForSize = true
			break
		}
	}
	if builtNow {
		setHTTPBucketShapeMeta(stagingGen, spec.shape, httpBucketShapeMeta{
			allEq:        idx.AllAnswersEqual && !idx.AllEchoID,
			recCount:     recCount,
			cursor:       &atomic.Uint64{},
			sampleRecAt:  sampleRecAt,
			sampleVals:   sampleVals,
			seenSlotHash: seenSlotHash,
			seenComplete: seenComplete && sampleVals != nil,
		})
	}
	shapeMeta, _ := getHTTPBucketShapeMeta(stagingGen, spec.shape)
	shapeAllAnswersEqual := idx.AllAnswersEqual && !idx.AllEchoID

	curPause, _, hasPause := integrations.CurrentPauseIndex(mockDb)
	now := integrations.AppClockNow(mockDb, time.Now())
	dateChanged := spec.hasDateSlot && !httpBucketLiveDateMatchesAnyRecordedDay(idx, spec.liveSlots)

	refuseUnclear := integrations.ShapeBucketRefuseUnclearOff
	if spec.isWrite {
		if !spec.hasLockOwner {
			refuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
		}
	} else {
		// On HTTP/1.1 reads, 3.13.23 refuses non-UUID/non-wrapped-UUID entity
		// IDs (order-N, 12-hex, private IP) on both same-day and next-day while
		// Push #3 keeps UUID & sess:<uuid> in posPreferUUID (never refused on
		// same-day reads).
		refuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
	}
	refuseUnknownUUID := false
	if spec.isWrite {
		if !outsideTest && idx.AllAnswersHaveData {
			refuseUnknownUUID = true
		} else if idx.AllEchoID {
			refuseUnknownUUID = true
		}
	} else if spec.hasDateSlot && dateChanged {
		refuseUnknownUUID = true
	}

	qOpts := integrations.ShapeBucketQueryOpts{
		Now:               now,
		AppZone:           httpAppZoneOf(ctx),
		LoginHash:         spec.loginHash,
		CurPause:          curPause,
		HasCurPause:       hasPause,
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
	var perTestByName map[string]*models.Mock
	if useGiant && len(perTestMocks) > 0 {
		perTestByName = make(map[string]*models.Mock, len(perTestMocks))
		for _, m := range perTestMocks {
			if m != nil && m.Name != "" {
				perTestByName[m.Name] = m
			}
		}
	}
	hydrateOne := func(name string) (*models.Mock, error) {
		if name == "" {
			return nil, nil
		}
		if m := resByName[name]; m != nil {
			return m, nil
		}
		if !useGiant {
			return nil, nil
		}
		if m := perTestByName[name]; m != nil {
			return m, nil
		}
		return lookupOrHydrateHTTPBucket(stagingGen, spec.winKey, name, func() (*models.Mock, error) {
			return integrations.HydrateWindowMockByName(mockDb, models.HTTP, []string{spec.winKey}, name)
		})
	}

	res := idx.Query(spec.liveSlots, qOpts)
	switch res.Status {
	case integrations.ShapeBucketQueryNeverRecorded:
		if !spec.isWrite {
			// Same-day reads with ONLY a new UUID (no changed date) stay on
			// HTTP's own matcher so UUID-only reads stay answered.
			if spec.hasUUIDSlot && !dateChanged && !spec.hasNonUUIDSafe {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil
			}
			// Same-day plain-number gap reads (no date change, short decimal
			// integer only) stay answered with the earliest recording in O(1),
			// matching 3.13.23 (200/200) without a 12k slow-path walk.
			if outsideTest && !dateChanged && isHTTPBucketPlainDigitsOnlyEntity(spec.liveSlots) {
				if firstName := idx.RecName(0); firstName != "" {
					if picked, hErr := hydrateOne(firstName); hErr == nil && picked != nil {
						return httpBucketNarrowed, []*models.Mock{picked}
					}
				}
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil
			}
			return httpBucketRefuse, nil
		}
		return httpBucketRefuse, nil

	case integrations.ShapeBucketQueryNoneInPresentPause, integrations.ShapeBucketQueryNoneVisible:
		// Adapter rule 2: never turn NoneInPresentPause / NoneVisible into
		// NeverRecorded; defer to HTTP's shared pause / view rules.
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil

	case integrations.ShapeBucketQueryUseSlowPath:
		// Positive-list write / unseen non-UUID read O(1) guard before any
		// 12k slow-path walk (catches 12-hex, sess:<uuid>, batch, weekday).
		if httpBucketWriteFastAdmitRefuse(ctx, mockDb, input, idx, spec, shapeMeta, now, dateChanged) {
			return httpBucketRefuse, nil
		}
		if httpBucketReadFastUnseenRefuse(idx, spec, shapeMeta, outsideTest, dateChanged) {
			return httpBucketRefuse, nil
		}
		// Equal-answer exact-path reads whose ONLY slots are ephemeral (e.g.
		// GET /own/settings?request_id=<new uuid>): pick an unspent recording
		// via cursor in O(1) so 200 concurrent callers never walk 12k mocks.
		if !spec.isWrite && !spec.useCoarse && shapeAllAnswersEqual && shapeMeta.recCount > 0 && allHTTPBucketUnsafeSlotsEphemeral(spec.liveSlots) {
			var start uint32
			if shapeMeta.cursor != nil && (exactMatch || !outsideTest) {
				start = uint32((shapeMeta.cursor.Add(1) - 1) % uint64(shapeMeta.recCount))
			}
			for step := uint32(0); step < shapeMeta.recCount; step++ {
				ri := (start + step) % shapeMeta.recCount
				name := idx.RecName(ri)
				if name == "" {
					break
				}
				if integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name}) {
					continue
				}
				if picked, hErr := hydrateOne(name); hErr == nil && picked != nil {
					return httpBucketNarrowed, []*models.Mock{picked}
				}
				break
			}
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil
	}

	// ShapeBucketQueryMatched: run O(1) unseen write/read guard first in case
	// a posUnsafe slot (e.g. 12-hex, day_of_week, sess:<uuid> on a write)
	// widened the bucket to GiantBucket instead of NeverRecorded.
	if httpBucketWriteFastAdmitRefuse(ctx, mockDb, input, idx, spec, shapeMeta, now, dateChanged) {
		return httpBucketRefuse, nil
	}
	if httpBucketReadFastUnseenRefuse(idx, spec, shapeMeta, outsideTest, dateChanged) {
		return httpBucketRefuse, nil
	}

	if res.GiantBucket {
		readFastAllowed := !spec.isWrite && !anyDroppedForSize &&
			((!spec.hasUnsafeSlot && (!spec.useCoarse || idx.UUIDSafeInView)) ||
				(!spec.useCoarse && shapeAllAnswersEqual && allHTTPBucketUnsafeSlotsEphemeral(spec.liveSlots)))
		if readFastAllowed {
			var pickedName string
			claimConsuming := exactMatch || !outsideTest
			cRes, cErr := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, spec.liveSlots, qOpts,
				integrations.ShapeBucketClaimOpts{RepeatableRead: !claimConsuming}, nil,
				func(_ uint32, name string, _ integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
					if name == "" {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					if integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name}) {
						return integrations.ShapeBucketClaimAlreadySpent, nil
					}
					pickedName = name
					if claimConsuming {
						return integrations.ShapeBucketClaimWon, nil
					}
					return integrations.ShapeBucketClaimWonKeepUnspent, nil
				},
			)
			if cErr == nil && cRes.Won && pickedName != "" {
				if picked, hErr := hydrateOne(pickedName); hErr == nil && picked != nil {
					return httpBucketNarrowed, []*models.Mock{picked}
				}
			}
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil
		}
		if spec.isWrite && outsideTest && !idx.UUIDSafeInView && !spec.hasUnsafeSlot && !anyDroppedForSize {
			claimOpts := qOpts
			claimOpts.PresentPauseOnly = true
			var claimed *models.Mock
			cRes, cErr := idx.ClaimNextOrderedDetailed(ctx, res.BucketSig, spec.liveSlots, claimOpts,
				integrations.ShapeBucketClaimOpts{}, nil,
				func(_ uint32, name string, meta integrations.ShapeBucketRecMeta) (integrations.ShapeBucketClaimStatus, error) {
					if meta.Flags&integrations.ShapeBucketRecEchoesID != 0 {
						return integrations.ShapeBucketClaimSkipCaller, nil
					}
					m, hErr := hydrateOne(name)
					if hErr != nil {
						return integrations.ShapeBucketClaimStop, hErr
					}
					if m == nil || integrations.IsRecordingUsed(mockDb, m) {
						return integrations.ShapeBucketClaimAlreadySpent, nil
					}
					claimed = m
					return integrations.ShapeBucketClaimWon, nil
				},
			)
			if cErr == nil && cRes.Won && claimed != nil {
				return httpBucketNarrowed, []*models.Mock{claimed}
			}
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil
	}

	if len(res.Candidates) == 0 {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil
	}

	narrowed := make([]*models.Mock, 0, len(res.Candidates))
	for _, rIdx := range res.Candidates {
		m, hErr := hydrateOne(idx.RecName(rIdx))
		if hErr != nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil
		}
		if m != nil {
			narrowed = append(narrowed, m)
		}
	}
	if len(narrowed) == 0 {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil
	}
	return httpBucketNarrowed, narrowed
}
