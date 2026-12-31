package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"hash/fnv"
	"math/big"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/containerkey"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/authid"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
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

type httpBucketWriteClaimsSlot struct{ scopeRev uint64 }

type httpResidentByNameSlot struct{ scopeRev uint64 }

// httpResidentByNameCache caches the staging-scoped name->*models.Mock lookup
// for outside resident pools keyed by StagingGenerationOf + WhenRestaged so
// open-test resident fallbacks stay O(1) without rebuilding maps per call.
type httpResidentByNameCache struct {
	mu       sync.RWMutex
	slotKey  httpResidentByNameSlot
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

const maxHTTPFallbackBodyBytes int64 = 32 << 20

type httpBodyReadBudget struct {
	mu      sync.Mutex
	cond    *sync.Cond
	limit   int64
	inUse   int64
	peakUse int64
}

func newHTTPBodyReadBudget(limit int64) *httpBodyReadBudget {
	b := &httpBodyReadBudget{limit: limit}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *httpBodyReadBudget) acquire(ctx context.Context, n int64) (int64, error) {
	if b == nil || n <= 0 {
		return 0, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	req := n
	if req > b.limit {
		req = b.limit
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var stopCancel func() bool
	if ctx != nil && b.inUse+req > b.limit && b.inUse > 0 {
		stopCancel = context.AfterFunc(ctx, func() {
			b.mu.Lock()
			b.cond.Broadcast()
			b.mu.Unlock()
		})
		defer stopCancel()
	}
	for b.inUse+req > b.limit && b.inUse > 0 {
		if ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		b.cond.Wait()
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	b.inUse += req
	if b.inUse > b.peakUse {
		b.peakUse = b.inUse
	}
	return req, nil
}

func (b *httpBodyReadBudget) release(granted int64) {
	if b == nil || granted <= 0 {
		return
	}
	b.mu.Lock()
	b.inUse -= granted
	if b.inUse < 0 {
		b.inUse = 0
	}
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *httpBodyReadBudget) stats() (inUse, peak int64) {
	b.mu.Lock()
	inUse, peak = b.inUse, b.peakUse
	b.mu.Unlock()
	return inUse, peak
}

func (b *httpBodyReadBudget) resetPeak() {
	b.mu.Lock()
	b.peakUse = b.inUse
	b.mu.Unlock()
}

var httpFallbackBodyBudget = newHTTPBodyReadBudget(maxHTTPFallbackBodyBytes)

var (
	httpArrayRouteIndexBuilds atomic.Int64
	httpArrayRouteIndexHits   atomic.Int64
	httpArrayRouteIndexMisses atomic.Int64
)

func httpMockBodyBytes(m *models.Mock) int64 {
	if m == nil {
		return 0
	}
	var total int64
	if m.Spec.HTTPReq != nil {
		total += int64(len(m.Spec.HTTPReq.Body))
	}
	if m.Spec.HTTPResp != nil {
		total += int64(len(m.Spec.HTTPResp.Body))
	}
	return total
}

// httpStructuralStagingEpoch returns a generation that advances only on real
// restaging or recorded-set replacement (never on consume or gap-order bumps).
func httpStructuralStagingEpoch(db integrations.MockMemDb) (uint64, bool) {
	if db == nil {
		return 0, false
	}
	hasStruct := false
	var structGen uint64
	if r, ok := db.(integrations.StructuralStagingGenerationReader); ok {
		structGen = r.StructuralStagingGeneration()
		hasStruct = true
	} else if ep, ok := integrations.StagingEpochOf(db); ok {
		structGen = ep
		hasStruct = true
	}
	recGen, hasRec := integrations.RecordedSetGenOf(db)
	if hasStruct || hasRec {
		return (recGen << 32) ^ structGen, true
	}
	return integrations.StagingGenerationOf(db, models.HTTP)
}

func (c *httpResidentByNameCache) lookup(rootDb integrations.MockMemDb, name string) (*models.Mock, bool) {
	if c == nil || rootDb == nil || name == "" {
		return nil, false
	}
	curStageGen, hasStageGen := httpStructuralStagingEpoch(rootDb)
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
			integrations.WhenRestaged(rootDb, c.slotKey, func() {
				c.reset()
			})
		}
		return m, true
	}
	m := c.byName[name]
	c.mu.Unlock()
	return m, true
}

func httpResidentByNameCacheFor(db integrations.MockMemDb) *httpResidentByNameCache {
	if db == nil {
		return nil
	}
	root := unwrapHTTPCacheKeyDb(db)
	if root == nil {
		root = db
	}
	slot := httpResidentByNameSlot{scopeRev: httpScopedKeepRev(db)}
	v, ok := integrations.Keep(root, slot, func() any {
		return &httpResidentByNameCache{slotKey: slot}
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
	root := unwrapHTTPCacheKeyDb(mockDb)
	if root == nil {
		root = mockDb
	}
	slot := httpBucketWriteClaimsSlot{scopeRev: httpScopedKeepRev(mockDb)}
	v, ok := integrations.Keep(root, slot, func() any {
		return &httpOutsidePauseClaims{root: root, slotKey: slot}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*httpOutsidePauseClaims)
	return c
}

type httpShapeUndecidedNamesSlot struct{ scopeRev uint64 }

type httpShapeUndecidedEntry struct {
	names       []string
	mocks       []*models.Mock
	mocksLoaded bool
	overflow    bool
}

type httpShapeUndecidedCache struct {
	mu      sync.RWMutex
	epoch   uint64
	hooked  bool
	entries map[string]httpShapeUndecidedEntry
}

func (c *httpShapeUndecidedCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.epoch = 0
	c.hooked = false
	c.entries = nil
	c.mu.Unlock()
}

func httpShapeUndecidedNamesFor(db integrations.MockMemDb) *httpShapeUndecidedCache {
	if db == nil {
		return nil
	}
	root := unwrapHTTPCacheKeyDb(db)
	if root == nil {
		root = db
	}
	slot := httpShapeUndecidedNamesSlot{scopeRev: httpScopedKeepRev(db)}
	v, ok := integrations.Keep(root, slot, func() any {
		return &httpShapeUndecidedCache{}
	})
	if !ok {
		return nil
	}
	c, _ := v.(*httpShapeUndecidedCache)
	if c == nil {
		return nil
	}
	c.mu.Lock()
	needHook := !c.hooked
	if needHook {
		c.hooked = true
	}
	c.mu.Unlock()
	if needHook {
		integrations.WhenRestaged(root, slot, func() {
			c.clear()
		})
	}
	return c
}

func (c *httpShapeUndecidedCache) store(epoch uint64, shape string, names []string, overflow bool) {
	if c == nil || shape == "" {
		return
	}
	var cp []string
	if !overflow && len(names) > 0 {
		cp = make([]string, len(names))
		copy(cp, names)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || c.epoch != epoch || len(c.entries) >= 64 {
		c.entries = make(map[string]httpShapeUndecidedEntry, 8)
		c.epoch = epoch
	}
	c.entries[shape] = httpShapeUndecidedEntry{names: cp, overflow: overflow}
}

func (c *httpShapeUndecidedCache) lookup(epoch uint64, shape string) ([]string, bool, bool) {
	if c == nil || shape == "" {
		return nil, false, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.epoch != epoch || c.entries == nil {
		return nil, false, false
	}
	e, ok := c.entries[shape]
	if !ok {
		return nil, false, false
	}
	return e.names, e.overflow, true
}

func (c *httpShapeUndecidedCache) lookupMocks(epoch uint64, shape string) ([]*models.Mock, bool) {
	if c == nil || shape == "" {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.epoch != epoch || c.entries == nil {
		return nil, false
	}
	e, ok := c.entries[shape]
	if !ok || !e.mocksLoaded || e.overflow {
		return nil, false
	}
	return e.mocks, true
}

func (c *httpShapeUndecidedCache) storeMocks(epoch uint64, shape string, mocks []*models.Mock) {
	if c == nil || shape == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch || c.entries == nil {
		return
	}
	e, ok := c.entries[shape]
	if !ok || e.overflow {
		return
	}
	e.mocks = mocks
	e.mocksLoaded = true
	c.entries[shape] = e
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
	slotWrite      bool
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

func isHTTPBucketHostOrPodFieldName(fieldName string) bool {
	low := strings.ToLower(strings.TrimSpace(fieldName))
	if i := strings.LastIndexByte(low, '.'); i >= 0 {
		low = low[i+1:]
	}
	switch low {
	case "pod", "pod_name", "podname", "pod-name", "pod_id", "podid", "pod-id",
		"caller_pod", "source_pod", "target_pod",
		"host", "hostname", "host_name", "host-name",
		"node", "nodename", "node_name", "node-name",
		"instance", "instance_id", "instanceid", "instance-id",
		"worker", "worker_name", "workername", "worker_id", "workerid",
		"container", "container_name", "containername", "container_id", "containerid",
		"replica", "replica_name", "replica_id":
		return true
	}
	return false
}

// httpValueHasSharedStructuredIDOrInternalHost reports whether trimmed carries
// a shared structured dynamic ID / Kubernetes Deployment -HASH-SUFFIX pod
// suffix (via dynamicval.StripStructuredIDs) or an internal cluster hostname
// (*.internal, *.local, *.svc, *.cluster.local), so the quick shape index
// defers to the full matcher rather than hard-refusing on rollout/ID rotation.
func httpValueHasSharedStructuredIDOrInternalHost(trimmed string) bool {
	if len(trimmed) < 6 || len(trimmed) > 256 {
		return false
	}
	if strings.ContainsAny(trimmed, " \t\r\n/@") {
		return false
	}
	low := strings.ToLower(trimmed)
	if strings.HasSuffix(low, ".internal") || strings.HasSuffix(low, ".local") ||
		strings.HasSuffix(low, ".svc") || strings.HasSuffix(low, ".cluster.local") {
		return true
	}
	rest, had := dynamicval.StripStructuredIDs(trimmed)
	if had && rest != "" {
		return true
	}
	return httpLooksLikeTwoSuffixDeploymentPod(trimmed)
}

// httpLooksLikeTwoSuffixDeploymentPod reports whether s ends with a Kubernetes
// Deployment-style -<8..10-lower-alnum-with-digit-and-letter>-<5-lower-alnum>
// suffix (e.g. orders-api-7f8b9c4d5-abc12), while excluding single-suffix
// tokens such as cust-m7r2d or cust-24567. Used ONLY by the quick shape index
// to defer to the full matcher rather than hard-refusing on rollout rotation.
func httpLooksLikeTwoSuffixDeploymentPod(s string) bool {
	last := strings.LastIndexByte(s, '-')
	if last <= 0 || len(s)-last-1 != 5 {
		return false
	}
	pod := s[last+1:]
	for i := 0; i < len(pod); i++ {
		c := pod[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	prev := strings.LastIndexByte(s[:last], '-')
	if prev <= 0 {
		return false
	}
	rs := s[prev+1 : last]
	if len(rs) < 8 || len(rs) > 10 {
		return false
	}
	var hasDigit, hasLetter bool
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'z':
			hasLetter = true
		default:
			return false
		}
	}
	if !hasDigit || !hasLetter {
		return false
	}
	prefix := s[:prev]
	if len(prefix) < 2 {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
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
	if isHTTPBucketUnsafeFieldName(fieldName) || isHTTPBucketLockOwnerFieldName(fieldName) || isHTTPBucketHostOrPodFieldName(fieldName) || (!isWrite && (isHTTPBucketWeekdayField(fieldName) || isHTTPBucketWeekdayToken(val))) {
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
	if httpValueHasSharedStructuredIDOrInternalHost(trimmed) || dynamicval.IsAppMintedOrRuntimeBucketValue(fieldName, trimmed) {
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
	return httpBucketLoginHashFiltered(hdr, body, nil, nil, nil, nil)
}

func httpBucketLoginHashForMockWithNoise(m *models.Mock, body string, headerNoise map[string][]string) uint64 {
	return httpBucketLoginHashForMockWithNC(m, body, headerNoise, nil)
}

func httpBucketLoginHashForMockWithNC(m *models.Mock, body string, headerNoise map[string][]string, nc *util.NoiseChecker) uint64 {
	if m == nil || m.Spec.HTTPReq == nil || len(m.Spec.HTTPReq.Header) == 0 {
		return 0
	}
	return httpBucketLoginHashFiltered(m.Spec.HTTPReq.Header, body, m.Noise, nc, headerNoise, m.Spec.Metadata)
}

func httpPIIFieldsCoversRequestHeader(raw, lowerHeader string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if strings.EqualFold(p, "and more") || strings.EqualFold(p, "a field") ||
			strings.Contains(p, "...") || strings.Contains(p, "\u2026") {
			return true
		}
		if idx := strings.IndexByte(p, ':'); idx >= 0 {
			p = strings.TrimSpace(p[idx+1:])
		}
		lp := strings.ToLower(p)
		for _, pref := range []string{
			"request.header.", "request.headers.",
			"req.header.", "req.headers.",
			"httpreq.header.", "httpreq.headers.",
			"http_req.header.", "http_req.headers.",
			"header.", "headers.",
		} {
			if strings.HasPrefix(lp, pref) {
				h := strings.TrimSpace(lp[len(pref):])
				if h == "" || h == "*" || h == lowerHeader {
					return true
				}
			}
		}
		switch lp {
		case "request.header", "request.headers",
			"req.header", "req.headers",
			"httpreq.header", "httpreq.headers",
			"http_req.header", "http_req.headers",
			"header", "headers":
			return true
		}
	}
	return false
}

func httpLoginHeaderIsMasked(lk, tv string, noise []string, nc *util.NoiseChecker, headerNoise map[string][]string, metadata map[string]string) bool {
	if strings.Contains(tv, "[REDACTED]") || authid.IsMasked(tv) {
		return true
	}
	if lk == "authorization" {
		if _, ok := parseSigV4Authorization(tv); ok {
			return true
		}
	}
	if nc != nil && nc.IsNoisyWithin(tv) {
		return true
	}
	for _, raw := range noise {
		lp := strings.ToLower(strings.TrimSpace(raw))
		if lp == "header."+lk || lp == "header" || lp == "header.*" ||
			lp == "request.header."+lk || lp == "req.header."+lk {
			return true
		}
	}
	for nk := range headerNoise {
		if strings.EqualFold(strings.TrimSpace(nk), lk) {
			return true
		}
	}
	if len(noise) == 0 && len(metadata) > 0 {
		if httpPIIFieldsCoversRequestHeader(metadata[piiFieldsMetadataKey], lk) {
			return true
		}
	}
	return false
}

func httpBucketLoginHashFiltered(hdr map[string]string, body string, noise []string, nc *util.NoiseChecker, headerNoise map[string][]string, metadata map[string]string) uint64 {
	if len(hdr) == 0 {
		return 0
	}
	ncBuilt := nc != nil
	lowerH := make(map[string]string, 4)
	for k, v := range hdr {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "cookie" || models.IsRequestLoginHeader(lk) {
			if tv := strings.TrimSpace(v); tv != "" {
				if !ncBuilt && len(noise) > 0 {
					ncBuilt = true
					nc = util.NewNoiseChecker(noise)
				}
				// Skip redacted/masked/noisy login headers (matching
				// isLoginHeaderExempt) so a redacted Authorization/X-Api-Key
				// header never causes recEx.LoginHash != spec.loginHash on the
				// fast path. If any login header was masked (even alongside an
				// unmasked Cookie), return 0 (wildcard) so the recorded hash
				// never mismatches the live combined header hash.
				if httpLoginHeaderIsMasked(lk, tv, noise, nc, headerNoise, metadata) {
					return 0
				}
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
	return httpBucketLoginHashFromHeaderWithNoise(hdr, body, nil)
}

func httpBucketLoginHashFromHeaderWithNoise(hdr map[string][]string, body string, headerNoise map[string][]string) uint64 {
	if len(hdr) == 0 {
		return 0
	}
	flat := make(map[string]string, len(hdr))
	for k, vals := range hdr {
		if len(vals) > 0 {
			flat[k] = vals[0]
		}
	}
	return httpBucketLoginHashFiltered(flat, body, nil, nil, headerNoise, nil)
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
// httpMovedCalendarDatePairFromDiffs returns the (recorded, live) calendar-day
// pair for the first moved date/timestamp diff in diffs (requiring recDay != liveDay),
// or ok=false when diffs carry no moved date.
func httpMovedCalendarDatePairFromDiffs(diffs []strictField) (time.Time, time.Time, bool) {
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
						return rd, ld, true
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
						return rd, ld, true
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
			return rd, ld, true
		}
	}
	return time.Time{}, time.Time{}, false
}

func httpMovedCalendarDateFromDiffs(diffs []strictField) (time.Time, bool) {
	_, ld, ok := httpMovedCalendarDatePairFromDiffs(diffs)
	return ld, ok
}

// httpInputMovedDateMatchesWeekday reports whether input vs m carries a moved
// calendar date (in query or path) whose live date fits liveVal.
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

func recordedResponseBody(m *models.Mock) []byte {
	if m == nil || m.Spec.HTTPResp == nil {
		return nil
	}
	return []byte(strconv.Itoa(m.Spec.HTTPResp.StatusCode) + "\x00" + m.Spec.HTTPResp.Body)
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
	return buildHTTPBucketLiveSpecWithPause(input, live, exactWinKey, coarseWinKey, exactGiant, false, autoURLDynamic, exactMatch, headerNoise)
}

func buildHTTPBucketLiveSpecWithPause(
	input *req,
	live destination,
	exactWinKey string,
	coarseWinKey string,
	exactGiant bool,
	multiPauseActive bool,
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
	slotWrite := isWrite && !isReadOnlyOrLookupHTTPInput(input)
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, seg, false, false, slotWrite))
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, httpBucketEmptySentinel, false, false, slotWrite))
			} else {
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, v, false, false, slotWrite))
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, "", false, true, slotWrite))
				continue
			}
			if bodyNulls[k] {
				keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, httpBucketNullSentinel, false, false, slotWrite))
				continue
			}
			keys = append(keys, httpBucketSlotKey{origin: httpBucketFromBody, name: name, rawKey: k})
			bv := bodyVals[k]
			if bv == "" {
				bv = httpBucketEmptySentinel
			}
			liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, bv, false, false, slotWrite))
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
				liveSlots = append(liveSlots, classifyHTTPBucketSlot(name, hv, false, false, slotWrite))
			}
		}
	}

	if len(keys) == 0 && exactGiant && !isWrite && multiPauseActive {
		// Giant exact-path GET/HEAD with empty query/body/selector headers
		// (e.g. 4,448 equal polls on GET /own/<uuid>): emit one literal-path
		// slot so ShapeBucketIndex indexes all pauses in O(1) and serves the
		// present pause first without scanning chunk 0.
		keys = append(keys, httpBucketSlotKey{
			origin:  httpBucketFromPath,
			pathIdx: -1,
			name:    "path",
		})
		liveSlots = append(liveSlots, integrations.ShapeBucketSlot{
			FieldName: "path",
			Value:     normPath,
			Class:     integrations.ShapeBucketSlotPlain,
		})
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
		if isHTTPBucketWeekdayField(sl.FieldName) || isHTTPBucketWeekdayToken(sl.Value) {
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
		slotWrite:      slotWrite,
		isLockCall:     httpInputIsLockRenewal(input),
		winKey:         routeKey,
		useCoarse:      useCoarse,
		normPath:       normPath,
		coarsePathKey:  idKey(input.method, input.url.Path),
		hostKey:        hostKey,
		slotKeys:       keys,
		liveSlots:      liveSlots,
		loginHash:      httpBucketLoginHashFromHeaderWithNoise(input.header, string(input.body), headerNoise),
		hasClockDate:   requestHasClockDateOrTime(input),
		hasDateSlot:    hasDateSlot,
		hasUUIDSlot:    hasUUIDSlot,
		hasUnsafeSlot:  hasUnsafeSlot,
		hasLockOwner:   hasLockOwner,
		hasWeekdaySlot: hasWeekdaySlot,
		hasNonUUIDSafe: hasNonUUIDSafe,
	}, true
}

func httpReqBodyNoiseAllUnsafeForNonList(noise map[string][]string) bool {
	if len(noise) == 0 {
		return true
	}
	for k := range noise {
		canon, wild := canonicalizeHTTPArrayNoisePath(k)
		if wild || canon == "" || !httpArrayFieldIsUnsafe(canon) {
			return false
		}
	}
	return true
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
	return mockMadeWithPIIMasking(m)
}

// extractHTTPShapeBucketSlots extracts one HTTP/1.1 recording's slots aligned
// to spec.slotKeys along with its parsed path and raw body bytes.
func extractHTTPShapeBucketSlots(m *models.Mock, spec httpBucketLiveSpec, headerNoise map[string][]string) ([]integrations.ShapeBucketSlot, string, []byte, bool) {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return nil, "", nil, false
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
		return nil, recPath, rawBody, false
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
			return nil, recPath, rawBody, false
		}
	}
	for k := range bodyVals {
		if _, ok := expectedBody[k]; !ok {
			return nil, recPath, rawBody, false
		}
	}
	for k := range bodyNulls {
		if _, ok := expectedBody[k]; !ok {
			return nil, recPath, rawBody, false
		}
	}
	for k := range bodyUnsafes {
		if _, ok := expectedBody[k]; !ok {
			return nil, recPath, rawBody, false
		}
	}
	recHeaders := make(map[string]string, len(req.Header))
	for k, v := range req.Header {
		lk := strings.ToLower(strings.TrimSpace(k))
		if !isHTTPBucketSelectorHeader(lk, headerNoise) {
			continue
		}
		if _, ok := expectedHeader[lk]; !ok {
			return nil, recPath, rawBody, false
		}
		recHeaders[lk] = strings.TrimSpace(v)
	}

	_, isJSONRPC := bodyVals["jsonrpc"]

	slots := make([]integrations.ShapeBucketSlot, len(spec.slotKeys))
	for i, sk := range spec.slotKeys {
		switch sk.origin {
		case httpBucketFromPath:
			if sk.pathIdx == -1 {
				slots[i] = integrations.ShapeBucketSlot{
					FieldName: sk.name,
					Value:     normalizeExactPath(recPath),
					Class:     integrations.ShapeBucketSlotPlain,
				}
				continue
			}
			if sk.pathIdx < 0 || sk.pathIdx >= len(recPathSegs) {
				return nil, recPath, rawBody, false
			}
			slots[i] = classifyHTTPBucketSlot(sk.name, recPathSegs[sk.pathIdx], false, sk.isUnsafe, spec.slotWrite)
		case httpBucketFromQuery:
			vals, exists := recQuery[sk.rawKey]
			if len(vals) > 1 {
				return nil, recPath, rawBody, false
			}
			if !exists {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, sk.isUnsafe, spec.slotWrite)
			} else if len(vals) == 0 || vals[0] == "" {
				slots[i] = classifyHTTPBucketSlot(sk.name, httpBucketEmptySentinel, false, sk.isUnsafe, spec.slotWrite)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, vals[0], false, sk.isUnsafe, spec.slotWrite)
			}
		case httpBucketFromBody:
			if sk.isUnsafe || bodyUnsafes[sk.rawKey] || (isJSONRPC && sk.rawKey == "id") {
				slots[i] = classifyHTTPBucketSlot(sk.name, bodyVals[sk.rawKey], false, true, spec.slotWrite)
			} else if bodyNulls[sk.rawKey] {
				slots[i] = classifyHTTPBucketSlot(sk.name, httpBucketNullSentinel, false, false, spec.slotWrite)
			} else if v, ok := bodyVals[sk.rawKey]; ok {
				if v == "" {
					v = httpBucketEmptySentinel
				}
				slots[i] = classifyHTTPBucketSlot(sk.name, v, false, false, spec.slotWrite)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false, spec.slotWrite)
			}
		case httpBucketFromHeader:
			if v, ok := recHeaders[sk.rawKey]; ok {
				if v == "" {
					v = httpBucketEmptySentinel
				}
				slots[i] = classifyHTTPBucketSlot(sk.name, v, false, false, spec.slotWrite)
			} else {
				slots[i] = classifyHTTPBucketSlot(sk.name, "", true, false, spec.slotWrite)
			}
		}
	}
	return slots, recPath, rawBody, true
}

// httpBucketRPMPlaceName maps shape-bucket header slot names ("hdr.<name>") to
// the canonical "header.<name>" place path used by mocknoise.RequestPlaceMatcher.
func httpBucketRPMPlaceName(slotName string) string {
	if strings.HasPrefix(slotName, "hdr.") {
		return "header." + strings.TrimPrefix(slotName, "hdr.")
	}
	return slotName
}

// extractHTTPShapeBucketRecord extracts one HTTP/1.1 recording's slots,
// data-bearing flag, answer hash, echo-ID flag, and login hash aligned to
// spec.slotKeys.
func extractHTTPShapeBucketRecord(m *models.Mock, spec httpBucketLiveSpec, headerNoise map[string][]string) integrations.ShapeBucketExtracted {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}
	rpm, perPlaceOK := httpMockCanIndexPerPlace(m)
	isUndecided := hasVariables(m) ||
		(len(m.Spec.ReqBodyNoise) > 0 && (!spec.isLockCall || !httpReqBodyNoiseAllLockDynamic(m.Spec.ReqBodyNoise))) ||
		len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) ||
		isOpenAtStop(m) || isExpectContinueRefused(m) ||
		!perPlaceOK

	slots, recPath, rawBody, okSlots := extractHTTPShapeBucketSlots(m, spec, headerNoise)
	if !okSlots {
		return integrations.ShapeBucketExtracted{Undecided: true}
	}

	var loginNC *util.NoiseChecker
	if rpm != nil && perPlaceOK {
		loginNC = httpMockPerPlaceNoiseChecker(m)
		for i, sk := range spec.slotKeys {
			if sk.origin == httpBucketFromPath && sk.pathIdx == -1 {
				if rpm.IsPlaceMasked("url.path", recPath) {
					isUndecided = true
				}
				continue
			}
			v := slots[i].Value
			if slots[i].IsNullOrAbsent || v == "" || v == httpBucketNullSentinel || v == httpBucketEmptySentinel {
				continue
			}
			if rpm.IsPlaceMasked(httpBucketRPMPlaceName(sk.name), v) {
				slots[i].Class = integrations.ShapeBucketSlotUnsafe
			}
		}
	}

	resp := httpRespOf(m)
	hasData := resp == nil || !isHTTPPureReceiptResponse(resp)

	var flags integrations.ShapeBucketRecFlags
	if !m.TestModeInfo.IsFiltered {
		flags |= integrations.ShapeBucketRecOutside
	}
	if hasData {
		flags |= integrations.ShapeBucketRecHasData
	}
	if isOpenAtStop(m) {
		flags |= integrations.ShapeBucketRecOpenAtStop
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
		Undecided:     isUndecided,
		AnswerHasData: hasData,
		AnswerHash:    ansHash,
		LoginHash:     httpBucketLoginHashForMockWithNC(m, string(rawBody), headerNoise, loginNC),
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
// recording eligible for the staging-scoped outside ShapeBucketIndex.
// Disk-loaded per-test recordings may carry IsFiltered == false while still
// belonging to a test window, and outside recordings frequently carry
// lifetime: perTest (IsFiltered == true) while belonging to no test window, so
// rootDb's authoritative OutsideEveryTestRecordingChecker takes precedence over
// IsFiltered whenever available.
func httpMockIsOutsideForBucket(rootDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if rootDb != nil {
		if checker, ok := rootDb.(integrations.OutsideEveryTestRecordingChecker); ok {
			return checker.IsOutsideEveryTestRecording(m)
		}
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
	if m == nil || m.Spec.HTTPReq == nil || hasVariables(m) || httpMockHasRequestNoise(m) ||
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
		integrations.MockReplaySession(mockDb) || integrations.MockReplaySession(rootDb) {
		return httpBucketFallback, nil, ""
	}
	if sched := integrations.RecordedWindowScheduleOf(rootDb); sched == nil || sched.Len() == 0 {
		return httpBucketFallback, nil, ""
	}
	liveDest := liveDestination(ctx, input)
	exactMatch := provenswitch.On() && integrations.ExactServing(mockDb)
	preCurPause, prePauseSched, preHasPause := integrations.CurrentPauseIndex(mockDb)
	preBeforeFirst := isHTTPBeforeFirstTest(mockDb)
	multiPauseActive := !preBeforeFirst && !integrations.MockReplaySession(mockDb) && preHasPause && prePauseSched != nil && preCurPause > 0
	literalPathPauseActive := !preBeforeFirst && !integrations.MockReplaySession(mockDb) && preHasPause && prePauseSched != nil && preCurPause >= 2
	spec, specOK := buildHTTPBucketLiveSpecWithPause(input, liveDest, exactWinKey, coarseWinKey, exactGiant, literalPathPauseActive, autoURLDynamic, exactMatch, headerNoise)
	if !specOK {
		isLockInput := httpInputIsLockRenewal(input)
		useGiant := exactGiant || (coarseGiant && coarseWinKey != "")
		if !useGiant && !integrations.WindowKindActive(rootDb, models.HTTP) && len(residentMocks) <= 256 {
			return httpBucketFallback, nil, ""
		}
		_ = isLockInput
		return h.tryHTTPUnplannableArrayBatchedFallback(
			ctx, input, mockDb, rootDb, residentMocks, perTestMocks,
			liveDest, exactWinKey, useGiant, outsideTest, headerNoise, userBodyNoise,
		)
	}
	if integrations.OwnRepeat(mockDb) || integrations.OwnRepeat(rootDb) {
		return httpBucketFallback, nil, ""
	}
	isReadLookup := !spec.isWrite || isReadOnlyOrLookupHTTPInput(input)
	isLockInput := httpInputIsLockRenewal(input)
	useGiant := exactGiant || (coarseGiant && coarseWinKey != "")
	if outsideTest && !exactGiant && !spec.hasDateSlot && !isLockInput && len(input.body) == 0 && (!exactMatch || len(residentMocks) <= 256) && outsideReadCannotMatchDifferentPath(ctx, mockDb, input, urlNoise) {
		return httpBucketFallback, nil, ""
	}
	// Date-only giant GETs (e.g. GET /v1/daily?day=...) require rank-0 exact
	// clock distance over rank-1 yesterday dates across all disk batches; hand
	// them to matchGiantStrict / streamExactBody.
	if !spec.isWrite && spec.hasDateSlot && len(spec.liveSlots) > 0 {
		allDateOnly := true
		for _, sl := range spec.liveSlots {
			if sl.Class != integrations.ShapeBucketSlotDate {
				allDateOnly = false
				break
			}
		}
		if allDateOnly {
			return httpBucketFallback, nil, ""
		}
	}
	if !useGiant && !integrations.WindowKindActive(rootDb, models.HTTP) && len(residentMocks) <= 256 {
		return httpBucketFallback, nil, ""
	}

	defer integrations.BeginWindowCall(rootDb)()

	resCache := httpResidentByNameCacheFor(mockDb)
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
			if spentBg := integrations.SpentBackground(mockDb, models.HTTP); len(spentBg) > 0 {
				addResMap(spentBg)
			}
		}
		if m := resByName[name]; m != nil {
			return m
		}
		for _, sm := range integrations.SpentBackground(mockDb, models.HTTP) {
			if sm != nil && sm.Name == name {
				return sm
			}
		}
		return nil
	}

	livePath := input.url.Path
	amzTarget := ""
	if input.header != nil {
		amzTarget = strings.TrimSpace(input.header.Get(amzTargetHeader))
	}
	reqKeys := RequestKeysOf(input.method, livePath, amzTarget, spec.useCoarse)

	undCache := httpShapeUndecidedNamesFor(mockDb)
	stageEpoch, hasStageEpoch := integrations.StagingEpochOf(mockDb)
	var builtUndecided []string
	builtUndecidedOverflow := false
	resetBuiltUndecided := func() {
		builtUndecided = builtUndecided[:0]
		builtUndecidedOverflow = false
	}
	publishBuiltUndecided := func() {
		if hasStageEpoch && undCache != nil {
			undCache.store(stageEpoch, spec.shape, builtUndecided, builtUndecidedOverflow)
		}
	}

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

	buildStreamFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		resetBuiltUndecided()
		stoppedEarly := false
		if err := streamFn(sctx, func(m *models.Mock) bool {
			if !visit(m) {
				stoppedEarly = true
				return false
			}
			return true
		}); err != nil {
			return err
		}
		if sctx.Err() == nil && !stoppedEarly {
			publishBuiltUndecided()
		}
		return nil
	}
	buildStreamResidentFn := func(sctx context.Context, visit func(*models.Mock) bool) error {
		resetBuiltUndecided()
		stoppedEarly := false
		if err := streamResidentFn(sctx, func(m *models.Mock) bool {
			if !visit(m) {
				stoppedEarly = true
				return false
			}
			return true
		}); err != nil {
			return err
		}
		if sctx.Err() == nil && !stoppedEarly {
			publishBuiltUndecided()
		}
		return nil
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
		Stream:         buildStreamFn,
		StreamResident: buildStreamResidentFn,
		Extract: func(m *models.Mock) integrations.ShapeBucketExtracted {
			ex := extractHTTPShapeBucketRecord(m, spec, headerNoise)
			if httpMockIsOutsideForBucket(rootDb, m) {
				ex.Flags |= integrations.ShapeBucketRecOutside
			}
			if ex.Undecided && m != nil && m.Name != "" && !builtUndecidedOverflow {
				if len(builtUndecided) >= httpShapeBucketBigShapeThreshold {
					builtUndecidedOverflow = true
					builtUndecided = builtUndecided[:0]
				} else {
					builtUndecided = append(builtUndecided, m.Name)
				}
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
	if !outsideTest && (len(perTestMocks) > 0 || isReadLookup) {
		liveCoarse := idKey(input.method, input.url.Path)
		checkOwnList := func(list []*models.Mock, allowConsumed bool) {
			for _, pm := range list {
				if pm == nil || pm.Kind != models.HTTP || pm.Spec.HTTPReq == nil {
					continue
				}
				if integrations.RefusesAnswer(mockDb, pm) {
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
					used := allowConsumed || integrations.IsRecordingUsed(mockDb, pm)
					if !isReadLookup && used {
						continue
					}
					if isLockInput {
						exactOwn = append(exactOwn, pm)
						continue
					}
					recEx := extractHTTPShapeBucketRecord(pm, spec, headerNoise)
					if recEx.Undecided || len(recEx.Slots) != len(spec.liveSlots) {
						if !used {
							fallbackOwn = append(fallbackOwn, pm)
						}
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
						if isHTTPBucketUnsafeFieldName(liveSl.FieldName) {
							continue
						}
						if lv == rv {
							continue
						}
						if isReadLookup && (isHTTPBucketWeekdayField(liveSl.FieldName) || isHTTPBucketWeekdayToken(lv)) {
							if ownDateMoved && httpBucketWeekdayMatchesLiveDate(lv, spec.liveSlots) {
								continue
							}
							plainMismatch = true
							allEqual = false
							continue
						}
						if isReadLookup && liveSl.Class == integrations.ShapeBucketSlotDate {
							continue
						}
						if liveSl.Class == integrations.ShapeBucketSlotPlain && !reSegUUID.MatchString(lv) && !reSegUUID.MatchString(rv) {
							plainMismatch = true
						}
						allEqual = false
					}
					if allEqual {
						exactOwn = append(exactOwn, pm)
						continue
					}
					if !used && !plainMismatch {
						fallbackOwn = append(fallbackOwn, pm)
					}
					continue
				}
				if !allowConsumed && idKey(input.method, recPath) == liveCoarse &&
					httpOwnCoarsePathCouldMatch(recPath, input.url.Path) &&
					!integrations.IsRecordingUsed(mockDb, pm) {
					fallbackOwn = append(fallbackOwn, pm)
				}
			}
		}
		livePerTest := perTestMocks
		if !isReadLookup || integrations.OwnRepeat(mockDb) {
			livePerTest = integrations.WithoutSpent(mockDb, perTestMocks)
		}
		checkOwnList(livePerTest, false)
		// Reads never use an open test's own recordings up; once all own copies
		// are marked used (e.g. calls 6..80
		// or after a new-id call claimed one), recover the exact own read from
		// ConsumedInCallView as a repeatable read (dated/weekday reads only;
		// never touches KEPLOY_PROVEN=1 view-move diagnosis counters).
		if len(exactOwn) == 0 && isReadLookup && !provenswitch.On() && (spec.hasDateSlot || spec.hasWeekdaySlot) && !integrations.OwnRepeat(mockDb) {
			if consumed, oneView := integrations.ConsumedInCallView(mockDb); oneView && len(consumed) > 0 {
				checkOwnList(consumed, true)
			}
		}
	}
	if len(exactOwn) > 0 {
		if isReadLookup && !integrations.OwnRepeat(mockDb) {
			sameOwnResp := true
			if len(exactOwn) > 1 {
				firstBody := recordedResponseBody(exactOwn[0])
				for _, om := range exactOwn[1:] {
					if !bytes.Equal(firstBody, recordedResponseBody(om)) {
						sameOwnResp = false
						break
					}
				}
			}
			if sameOwnResp {
				return httpBucketNarrowedRepeatableRead, exactOwn[:1], ""
			}
		}
		return httpBucketNarrowed, exactOwn, ""
	}
	wClaims := httpBucketWriteClaimsFor(mockDb)
	claimUnusedFallbackOwn := func() (httpShapeBucketOutcome, []*models.Mock, string, bool) {
		if len(fallbackOwn) == 0 {
			return httpBucketFallback, nil, "", false
		}
		if wClaims != nil {
			for _, pm := range fallbackOwn {
				if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) {
					continue
				}
				if wClaims.tryReserve(pm.Name) {
					return httpBucketNarrowed, []*models.Mock{pm}, pm.Name, true
				}
			}
			return httpBucketFallback, nil, "", false
		}
		return httpBucketNarrowed, fallbackOwn, "", true
	}
	fakes := integrations.DeliveredPIIMaskedFakes(mockDb)
	hasMaskedFakes := !outsideTest && fakes != nil && fakes.HasAny()
	claimFallbackOwnOrRefuse := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if out, cands, preRes, ok := claimUnusedFallbackOwn(); ok {
			return out, cands, preRes
		}
		if hasMaskedFakes && len(perTestMocks) > 0 {
			return httpBucketFallback, nil, ""
		}
		return httpBucketRefuse, nil, ""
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
	appZone := httpAppZoneOf(ctx)
	baseDynOpts := integrations.DynamicValOptions(mockDb, time.Time{})
	if baseDynOpts.Now.IsZero() {
		baseDynOpts.Now = now
	}
	if baseDynOpts.AppZone == nil {
		baseDynOpts.AppZone = appZone
	}
	dateChanged := spec.hasDateSlot && (!indexUsable || !httpBucketLiveDateMatchesAnyRecordedDay(idx, spec.liveSlots))
	beforeFirst := isHTTPBeforeFirstTest(mockDb)
	candidatePauseVisible := func(m *models.Mock, allSlotsEqual bool) bool {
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
			// A byte-/slot-equal request is always visible regardless of which
			// pause it was recorded in; pause filtering applies only when a
			// UUID-bearing request has a moved date or changed slot.
			if allSlotsEqual || (!dateChanged && !spec.hasUUIDSlot) {
				return true
			}
			return recPause == curPause || recPause == 0
		}
		if spec.isWrite && spec.hasUUIDSlot && dateChanged && !allSlotsEqual {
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

	// Precompute shared JSON body + noise helpers so both <=256 marked sets
	// (recordUndecided) and >256 marked sets (runWindowEndedBatchedFallback)
	// verify ReqBodyNoise candidates once with identical drift semantics and
	// never hand non-matching marked tenants to the lenient matcher.
	var liveJSONOnce *mocknoise.JSONBody
	liveJSONBuilt := false
	getLiveJSON := func() *mocknoise.JSONBody {
		if !liveJSONBuilt {
			liveJSONBuilt = true
			if len(input.body) > 0 {
				liveJSONOnce = mocknoise.NewJSONBody(input.body)
			}
		}
		return liveJSONOnce
	}
	normalizeNoiseFieldPath := func(field string) string {
		if !strings.ContainsRune(field, '[') {
			return field
		}
		var b strings.Builder
		b.Grow(len(field))
		for i := 0; i < len(field); i++ {
			if field[i] == '[' {
				j := i + 1
				for j < len(field) && field[j] >= '0' && field[j] <= '9' {
					j++
				}
				if j > i+1 && j < len(field) && field[j] == ']' {
					b.WriteString("[]")
					i = j
					continue
				}
			}
			b.WriteByte(field[i])
		}
		return b.String()
	}
	noiseCoversField := func(noise map[string][]string, field string) bool {
		if len(noise) == 0 {
			return false
		}
		check := func(p string) bool {
			for f := p; f != ""; {
				if _, ok := noise[f]; ok {
					return true
				}
				dot := strings.LastIndexByte(f, '.')
				if dot < 0 {
					break
				}
				f = f[:dot]
			}
			return false
		}
		if check(field) {
			return true
		}
		if norm := normalizeNoiseFieldPath(field); norm != field {
			return check(norm)
		}
		return false
	}
	looksNumeric := func(s string) bool {
		if s == "" {
			return false
		}
		_, err := strconv.ParseFloat(s, 64)
		return err == nil
	}
	markedJSONFits := func(m *models.Mock, ownedByRecordedUUID bool) bool {
		if m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		if hasVariables(m) || len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) {
			return true
		}
		liveJSON := getLiveJSON()
		if liveJSON == nil || len(m.Spec.ReqBodyNoise) == 0 || httpMockHasRequestNoise(m) || httpMockHasPIIMasks(m) {
			// Real request-side PII/Noise masks (or non-JSON GET/query masked
			// recordings): run cheap login-hash and unmasked identity-slot
			// rejection directly inside the shared batched pass with at most
			// one NoiseChecker per mock so non-matching callers reject in O(1)
			// without running full strictFitsMock on every recording.
			rpm := mocknoise.NewRequestPlaceMatcher(m)
			var nc *util.NoiseChecker
			if len(m.Noise) > 0 {
				nc = util.NewNoiseChecker(m.Noise)
			}
			rawBody := recordedBody(m.Spec.HTTPReq)
			if spec.loginHash != 0 {
				recLH := httpBucketLoginHashForMockWithNC(m, string(rawBody), headerNoise, nc)
				if recLH != 0 && recLH != spec.loginHash {
					return false
				}
			}
			recSlots, _, _, okSlots := extractHTTPShapeBucketSlots(m, spec, headerNoise)
			if okSlots && len(recSlots) == len(spec.liveSlots) {
				allowUnmarkedWriteUUID := spec.isWrite && !idx.AllEchoID && !idx.AllAnswersHaveData
				mayMaskURLChecked := false
				mayMaskURL := false
				for p, sl := range spec.liveSlots {
					if sl.IsNullOrAbsent || sl.Value == "" ||
						sl.Value == httpBucketNullSentinel || sl.Value == httpBucketEmptySentinel {
						continue
					}
					rv := strings.TrimSpace(recSlots[p].Value)
					lv := strings.TrimSpace(sl.Value)
					if lv == rv {
						continue
					}
					slotAllowUUID := allowUnmarkedWriteUUID && (!indexUsable || idx.PosUnsafe(p) || idx.PosExactOnly(p))
					isPlain := sl.Class == integrations.ShapeBucketSlotPlain && !looksNumeric(lv)
					isStrictUUID := sl.Class == integrations.ShapeBucketSlotUUID && !slotAllowUUID && !isHTTPBucketUnsafeFieldName(sl.FieldName)
					if !isPlain && !isStrictUUID {
						continue
					}
					if (indexUsable && idx.PosIsDate(p)) ||
						isHTTPBucketWeekdayField(sl.FieldName) || isHTTPBucketWeekdayToken(lv) || isHTTPBucketWeekdayToken(rv) ||
						isHTTPBucketHostOrPodFieldName(sl.FieldName) || httpValueHasSharedStructuredIDOrInternalHost(lv) || httpValueHasSharedStructuredIDOrInternalHost(rv) {
						continue
					}
					if spec.slotKeys[p].origin == httpBucketFromPath ||
						(spec.slotKeys[p].origin == httpBucketFromQuery && len(m.Noise) == 0) {
						if !mayMaskURLChecked {
							mayMaskURLChecked = true
							mayMaskURL = mockMayHaveMaskedURL(m)
						}
						if mayMaskURL {
							continue
						}
					}
					if noiseCoversField(m.Spec.ReqBodyNoise, sl.FieldName) ||
						(spec.slotKeys[p].origin == httpBucketFromQuery && noiseCoversField(m.Spec.ReqBodyNoise, "url."+sl.FieldName)) ||
						noiseCoversField(userBodyNoise, sl.FieldName) ||
						httpMockNoiseCoversField(m.Noise, sl.FieldName) ||
						(spec.slotKeys[p].origin == httpBucketFromHeader && httpMockNoiseCoversField(m.Noise, "header."+spec.slotKeys[p].rawKey)) {
						continue
					}
					ev := rpm.EvalPlace(httpBucketRPMPlaceName(sl.FieldName), rv, lv)
					if ev.Verdict == mocknoise.PlaceEqual || ev.Verdict == mocknoise.PlaceMasked || ev.Verdict == mocknoise.PlaceDynamic {
						continue
					}
					return false
				}
			}
			return true
		}
		recBody := recordedBody(m.Spec.HTTPReq)
		if len(recBody) == 0 {
			return false
		}
		if bytes.Equal(bytes.TrimSpace(recBody), bytes.TrimSpace(input.body)) {
			return true
		}
		allowUnmarkedUUID := (spec.isWrite && !idx.AllEchoID && !idx.AllAnswersHaveData) ||
			(!spec.isWrite && !ownedByRecordedUUID && !dateChanged)
		// Fast sound pre-filter before JSON unmarshal: any non-dynamic,
		// non-numeric, non-noise-marked Plain/UUID body slot value must appear
		// verbatim in an unescaped JSON recording body.
		if bytes.IndexByte(recBody, '\\') < 0 {
			for p, sl := range spec.liveSlots {
				if sl.IsNullOrAbsent || !strings.HasPrefix(sl.FieldName, "body.") || sl.Value == "" ||
					sl.Value == httpBucketNullSentinel || sl.Value == httpBucketEmptySentinel {
					continue
				}
				isPlain := sl.Class == integrations.ShapeBucketSlotPlain && !looksNumeric(sl.Value)
				isStrictUUID := sl.Class == integrations.ShapeBucketSlotUUID && !allowUnmarkedUUID
				if !isPlain && !isStrictUUID {
					continue
				}
				if (indexUsable && idx.PosIsDate(p)) ||
					isHTTPBucketWeekdayField(sl.FieldName) || isHTTPBucketWeekdayToken(sl.Value) {
					continue
				}
				if noiseCoversField(m.Spec.ReqBodyNoise, sl.FieldName) ||
					noiseCoversField(userBodyNoise, sl.FieldName) {
					continue
				}
				if !bytes.Contains(recBody, []byte(sl.Value)) {
					return false
				}
			}
		}
		recJSON := mocknoise.NewJSONBody(recBody)
		drift := mocknoise.SameCallDrift(httpNoiseAdapter{}, m, recJSON, true, liveJSON, userBodyNoise)
		if len(drift) == 0 {
			return true
		}
		for field := range drift {
			allowed := false
			for p, sl := range spec.liveSlots {
				if sl.FieldName != field {
					continue
				}
				if (indexUsable && idx.PosIsDate(p)) ||
					sl.Class == integrations.ShapeBucketSlotDate ||
					sl.Class == integrations.ShapeBucketSlotUnsafe ||
					(allowUnmarkedUUID && sl.Class == integrations.ShapeBucketSlotUUID) ||
					isHTTPBucketWeekdayField(sl.FieldName) || isHTTPBucketWeekdayToken(sl.Value) {
					allowed = true
				}
				break
			}
			if !allowed {
				return false
			}
		}
		return true
	}

	// Compare every hydrated candidate against the live request's login
	// identity and every slot before handing a narrowed slice to match.go.
	sawUndecided := false
	var undecidedCands []*models.Mock
	var undecidedSeen map[string]struct{}
	undecidedOverflow := false
	recordUndecided := func(m *models.Mock) {
		if m == nil || integrations.RefusesAnswer(mockDb, m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
			return
		}
		if spec.isWrite && !idx.AllEchoID && !isReadLookup && !isHTTPDataFreeWrite(input, m) && m.TestModeInfo.Consume != models.ConsumeCursorSaturate && isWriteSpent(m.Name) {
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
		if len(undecidedCands) >= httpShapeBucketBigShapeThreshold {
			undecidedOverflow = true
			return
		}
		if !markedJSONFits(m, false) {
			return
		}
		undecidedCands = append(undecidedCands, m)
	}
	var runWindowEndedBatchedFallback func(ownedByRecordedUUID bool) (httpShapeBucketOutcome, []*models.Mock, string)
	markedWriteIsRepeatable := func(cands []*models.Mock) bool {
		if !spec.isWrite || isReadLookup || idx.AllEchoID {
			return true
		}
		return len(cands) > 0 && isHTTPDataFreeWrite(input, cands[0])
	}
	undecidedOutcome := func(cands []*models.Mock) httpShapeBucketOutcome {
		if markedWriteIsRepeatable(cands) {
			return httpBucketNarrowedRepeatableRead
		}
		return httpBucketNarrowed
	}
	// Check whether any marked/undecided candidate explicitly owns the live
	// call's non-date/non-unsafe body identity without relying on per-mock
	// ReqBodyNoise to erase a differing static/ID field. If so, those explicit
	// owners MUST take precedence over the open test's fallbackOwn.
	markedOwnsLiveIdentity := func(cands []*models.Mock) []*models.Mock {
		if len(cands) == 0 || len(input.body) == 0 {
			return nil
		}
		liveJSON := mocknoise.NewJSONBody(input.body)
		var owners []*models.Mock
		for _, m := range cands {
			if m == nil || m.Spec.HTTPReq == nil {
				continue
			}
			if httpMockNeedsNonDateLearnedBodyMark(m, input.body, userBodyNoise) {
				continue
			}
			recBody := recordedBody(m.Spec.HTTPReq)
			if len(recBody) == 0 {
				continue
			}
			if bytes.Equal(bytes.TrimSpace(recBody), bytes.TrimSpace(input.body)) {
				owners = append(owners, m)
				continue
			}
			recJSON := mocknoise.NewJSONBody(recBody)
			drift := mocknoise.SameCallDrift(httpNoiseAdapter{}, m, recJSON, true, liveJSON, userBodyNoise)
			onlyDyn := true
			for field := range drift {
				isDyn := false
				for p, sl := range spec.liveSlots {
					if sl.FieldName == field && ((indexUsable && idx.PosIsDate(p)) ||
						sl.Class == integrations.ShapeBucketSlotDate ||
						sl.Class == integrations.ShapeBucketSlotUnsafe ||
						isHTTPBucketWeekdayField(sl.FieldName) || isHTTPBucketWeekdayToken(sl.Value)) {
						isDyn = true
						break
					}
				}
				if !isDyn {
					onlyDyn = false
					break
				}
			}
			if onlyDyn {
				owners = append(owners, m)
			}
		}
		return owners
	}
	resolveUndecidedOrFallback := func(ownedByRecordedUUID bool) (httpShapeBucketOutcome, []*models.Mock, string) {
		if !ownedByRecordedUUID && !outsideTest && len(fallbackOwn) > 0 {
			if len(undecidedCands) > 0 && !undecidedOverflow {
				if owners := markedOwnsLiveIdentity(undecidedCands); len(owners) > 0 {
					return undecidedOutcome(owners), owners, ""
				}
			}
			if undecidedOverflow && runWindowEndedBatchedFallback != nil {
				return runWindowEndedBatchedFallback(ownedByRecordedUUID)
			}
			if out, cands, preRes, ok := claimUnusedFallbackOwn(); ok {
				return out, cands, preRes
			}
			if len(undecidedCands) > 0 && !undecidedOverflow && markedWriteIsRepeatable(undecidedCands) {
				if len(undecidedCands) > 1 {
					return httpBucketNarrowedRepeatableRead, preferHTTPPresentPauseExactReads(mockDb, undecidedCands, false), ""
				}
				return httpBucketNarrowedRepeatableRead, undecidedCands, ""
			}
			return httpBucketRefuse, nil, ""
		}
		if len(undecidedCands) > 0 && !undecidedOverflow {
			if len(undecidedCands) > 1 {
				if owners := markedOwnsLiveIdentity(undecidedCands); len(owners) > 0 {
					return undecidedOutcome(owners), preferHTTPPresentPauseExactReads(mockDb, owners, false), ""
				}
				return undecidedOutcome(undecidedCands), preferHTTPPresentPauseExactReads(mockDb, undecidedCands, false), ""
			}
			return undecidedOutcome(undecidedCands), undecidedCands, ""
		}
		if undecidedOverflow && runWindowEndedBatchedFallback != nil {
			// >256 marked recordings: run ONE shared batched pass rather than
			// per-caller slow-path scans.
			return runWindowEndedBatchedFallback(ownedByRecordedUUID)
		}
		if ownedByRecordedUUID && (!beforeFirst || spec.isLockCall) {
			return httpBucketRefuse, nil, ""
		}
		return refuseOrFallback()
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
	// Zero-alloc query pre-filter for single-slot non-date/non-weekday unsafe
	// query reads (e.g. GET /api/items?id=order-999100 over 400 recorded IDs)
	// so never-recorded reads skip net/url.ParseQuery on non-matching mocks.
	fastSingleQueryVal := ""
	if !spec.isWrite && !spec.hasDateSlot && !spec.hasWeekdaySlot && len(spec.liveSlots) == 1 &&
		spec.slotKeys[0].origin == httpBucketFromQuery &&
		!spec.liveSlots[0].IsNullOrAbsent &&
		!isHTTPBucketUnsafeFieldName(spec.liveSlots[0].FieldName) &&
		spec.liveSlots[0].Value != "" &&
		spec.liveSlots[0].Value != httpBucketEmptySentinel &&
		!strings.ContainsAny(spec.liveSlots[0].Value, "%+ ") {
		fastSingleQueryVal = spec.liveSlots[0].Value
	}
	quickRejectSingleQuery := func(m *models.Mock) bool {
		if fastSingleQueryVal == "" || m == nil || m.Spec.HTTPReq == nil {
			return false
		}
		u := m.Spec.HTTPReq.URL
		if strings.IndexByte(u, '%') >= 0 || strings.IndexByte(u, '+') >= 0 {
			return false
		}
		qIdx := strings.IndexByte(u, '?')
		if qIdx < 0 {
			return true
		}
		return !strings.Contains(u[qIdx+1:], fastSingleQueryVal)
	}
	sawHostOrPodDiff := false
	candidateFitsLiveParsed := func(m *models.Mock, rpm *mocknoise.RequestPlaceMatcher, perPlaceOK bool, recEx integrations.ShapeBucketExtracted, allowUUIDSameDay, allowEphemeralOnly, requireExactDate bool) (bool, bool) {
		if len(recEx.Slots) != len(spec.liveSlots) {
			return false, false
		}
		if spec.loginHash != 0 {
			if recEx.LoginHash != 0 && recEx.LoginHash != spec.loginHash {
				return false, false
			}
			if livePerson != "" {
				if recPerson := h.cachedMockPerson(m); recPerson != "" && recPerson != livePerson {
					return false, false
				}
			}
		}
		allSlotsEqual := true
		for p, liveSl := range spec.liveSlots {
			lv := strings.TrimSpace(liveSl.Value)
			rv := strings.TrimSpace(recEx.Slots[p].Value)
			if lv != rv {
				allSlotsEqual = false
				if perPlaceOK && rpm != nil && recEx.Slots[p].Class == integrations.ShapeBucketSlotUnsafe {
					ev := rpm.EvalPlace(httpBucketRPMPlaceName(liveSl.FieldName), rv, lv)
					if ev.Verdict == mocknoise.PlaceEqual || ev.Verdict == mocknoise.PlaceMasked {
						continue
					}
				}
			}
			if isHTTPBucketUnsafeFieldName(liveSl.FieldName) {
				if allowEphemeralOnly || spec.isWrite {
					continue
				}
			}
			if spec.isWrite && liveSl.Class == integrations.ShapeBucketSlotUnsafe &&
				strings.EqualFold(liveSl.FieldName, "body.id") && bytes.Contains(input.body, []byte(`"jsonrpc"`)) {
				continue
			}
			if isReadLookup && !requireExactDate && ((indexUsable && idx.PosIsDate(p)) || liveSl.Class == integrations.ShapeBucketSlotDate) &&
				httpBucketValueLooksLikeDate(lv) && httpBucketValueLooksLikeDate(rv) {
				continue
			}
			if lv == rv {
				continue
			}
			if isHTTPBucketHostOrPodFieldName(liveSl.FieldName) || httpValueHasSharedStructuredIDOrInternalHost(lv) || httpValueHasSharedStructuredIDOrInternalHost(rv) {
				if !isHTTPBucketLockOwnerFieldName(liveSl.FieldName) {
					sawHostOrPodDiff = true
					return false, false
				}
			}
			if isReadLookup && (isHTTPBucketWeekdayField(liveSl.FieldName) || isHTTPBucketWeekdayToken(lv)) {
				// Equal weekdays (plain search value and twin alike) already
				// pass via lv == rv above; a
				// differing weekday on a read/lookup passes only when the date
				// moved and the live weekday fits the live date.
				if dateChanged && httpBucketWeekdayMatchesLiveDate(lv, spec.liveSlots) {
					continue
				}
				return false, false
			}
			if !spec.isWrite && allowUUIDSameDay && !dateChanged &&
				(liveSl.Class == integrations.ShapeBucketSlotUUID || dynamicval.IsWrappedOrBareStructuredID(lv)) &&
				(dynamicval.IsUUID(rv) || dynamicval.IsUUIDNoDash(rv) || dynamicval.IsWrappedOrBareStructuredID(rv)) {
				continue
			}
			if spec.isWrite {
				// HTTP/1.1 query lock-owner diffs are always refused by
				// strict_dynamicval (matching the released version address lock renewals).
				if spec.slotKeys[p].origin == httpBucketFromQuery && isHTTPBucketLockOwnerFieldName(liveSl.FieldName) {
					return false, false
				}
				isDateCol := (indexUsable && idx.PosIsDate(p)) || liveSl.Class == integrations.ShapeBucketSlotDate
				// Echo-ID writes never accept a different non-date ID, and
				// open-test data-bearing writes never accept a different
				// non-date value; equal recorded IDs (with or without a moved
				// date) still match cleanly above via lv == rv.
				if !isDateCol && (recEx.Flags&integrations.ShapeBucketRecEchoesID != 0 || (recEx.AnswerHasData && !outsideTest)) {
					return false, false
				}
				// Frozen shared admit list alone decides every differing column.
				opts := baseDynOpts
				opts.RecordedAt = recordedTimestampOf(m)
				fieldName := httpWriteAdmitFieldName(input, liveSl.FieldName)
				opts.FieldName = fieldName
				if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, opts) {
					continue
				}
			}
			return false, false
		}
		return true, allSlotsEqual
	}
	candidateFitsLive := func(m *models.Mock, allowUUIDSameDay, allowEphemeralOnly, requireExactDate bool) (bool, bool) {
		if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil || isOpenAtStop(m) || isExpectContinueRefused(m) {
			return false, false
		}
		rpm, perPlaceOK := httpMockCanIndexPerPlace(m)
		if hasVariables(m) ||
			(len(m.Spec.ReqBodyNoise) > 0 && (!spec.isLockCall || !httpReqBodyNoiseAllLockDynamic(m.Spec.ReqBodyNoise))) ||
			len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) ||
			!perPlaceOK {
			sawUndecided = true
			recordUndecided(m)
			return false, false
		}
		if quickRejectSingleQuery(m) {
			return false, false
		}
		if !httpBucketMockMatchesRoute(rootDb, m, input.method, liveDest, spec, livePath) {
			return false, false
		}
		recEx := extractHTTPShapeBucketRecord(m, spec, headerNoise)
		if recEx.Undecided {
			sawUndecided = true
			recordUndecided(m)
			return false, false
		}
		return candidateFitsLiveParsed(m, rpm, perPlaceOK, recEx, allowUUIDSameDay, allowEphemeralOnly, requireExactDate)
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
						if fits, allEq := candidateFitsLive(m, false, false, false); fits && candidatePauseVisible(m, allEq) {
							found = m
							return false
						}
						if sameDayUUIDRead && uuidFallback == nil {
							if fits, _ := candidateFitsLive(m, true, false, false); fits {
								uuidFallback = m
							}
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
					if fits, _ := candidateFitsLive(m, false, false, false); !fits {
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
				if hErr == nil && m != nil && !integrations.IsRecordingUsed(mockDb, m) {
					if fits, _ := candidateFitsLive(m, false, false, false); fits {
						return httpBucketNarrowed, []*models.Mock{m}, name
					}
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
		// at app start match the released version.
		if !beforeFirst || isLockRenewal {
			refuseUnclear = integrations.ShapeBucketRefuseUnclearAlways
		}
	} else if !beforeFirst {
		// On HTTP/1.1 reads after app start, the released version refuses non-UUID entity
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
		AppZone:           appZone,
		LoginHash:         spec.loginHash,
		CurPause:          curPause,
		HasCurPause:       hasPause,
		BeforeFirstTest:   beforeFirst,
		PresentPauseOnly:  false,
		RefuseUnclear:     refuseUnclear,
		RefuseUnknownUUID: refuseUnknownUUID,
		BaseDynamicOpts:   baseDynOpts,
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
	hasUndecidedInShape := sawUndecided
	if !hasUndecidedInShape && hasStageEpoch && undCache != nil {
		if names, ov, ok := undCache.lookup(stageEpoch, spec.shape); ok && (ov || len(names) > 0) {
			hasUndecidedInShape = true
		}
	}
	if spec.isWrite && spec.hasDateSlot && !beforeFirst && len(fallbackOwn) == 0 && !hasUndecidedInShape {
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
			if picked, hErr := hydrateOne(name); hErr == nil && picked != nil {
				if fits, _ := candidateFitsLive(picked, allowUUIDSameDay, allowEphemeralOnly, false); fits {
					return picked
				}
			}
		}
		return nil
	}

	// Parity-first terminal decision applied identically across small (<=256)
	// and big (>256) cohorts after a definitive miss (NeverRecorded or
	// MaxLooks:64 terminal exhaustion).
	terminalParityDecision := func() (httpShapeBucketOutcome, []*models.Mock, string) {
		if sawUndecided {
			return resolveUndecidedOrFallback(false)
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
		return o == integrations.ShapeBucketClaimOutcomeNoCandidates ||
			o == integrations.ShapeBucketClaimOutcomeSkippedAll
	}

	// Shared batched fallback for ShapeBucketClaimOutcomeWindowEnded and
	// >256 marked recordings: coalesces concurrent callers into one stream
	// pass via RunShapeBucketBatchedFallback rather than refusing or running
	// per-caller slow-path scans.
	runWindowEndedBatchedFallback = func(ownedByRecordedUUID bool) (httpShapeBucketOutcome, []*models.Mock, string) {
		var viewB strings.Builder
		viewB.WriteString("we|")
		viewB.WriteString(spec.winKey)
		viewB.WriteByte('|')
		viewB.WriteString(strconv.FormatUint(spec.loginHash, 16))
		if spec.isWrite {
			viewB.WriteString("|w")
		} else {
			viewB.WriteString("|r")
		}
		if outsideTest {
			viewB.WriteString("|out")
		}
		if beforeFirst {
			viewB.WriteString("|boot")
		}
		if hasPause {
			viewB.WriteString("|p")
			viewB.WriteString(strconv.Itoa(curPause))
		}
		if dateChanged {
			viewB.WriteString("|dc")
		}
		if sr := httpScopedKeepRev(mockDb); sr != 0 {
			viewB.WriteString("|sr")
			viewB.WriteString(strconv.FormatUint(sr, 16))
		}
		writeSlotProvenAbsent := false
		if spec.isWrite && !ownedByRecordedUUID && !hasUnsafeOrDroppedIDPos && indexUsable &&
			(idx.AllEchoID || (!outsideTest && idx.AllAnswersHaveData)) {
			pres := idx.ProbeSlotValuePresence(spec.liveSlots, qOpts)
			if pres.Usable {
				for p, st := range pres.States {
					if st == integrations.ShapeBucketSlotPresenceAbsent &&
						p < len(spec.liveSlots) &&
						(spec.liveSlots[p].Class == integrations.ShapeBucketSlotUUID || spec.liveSlots[p].Class == integrations.ShapeBucketSlotPlain) &&
						idx.PosPreferUUID(p) &&
						!isHTTPBucketUnsafeFieldName(spec.liveSlots[p].FieldName) &&
						!isHTTPBucketLockOwnerFieldName(spec.liveSlots[p].FieldName) {
						writeSlotProvenAbsent = true
						break
					}
				}
			}
		}
		echoOnlyUndecided := spec.isWrite && idx.AllEchoID && writeSlotProvenAbsent
		openDataWriteNoMatch := spec.isWrite && !outsideTest && idx.AllAnswersHaveData && writeSlotProvenAbsent
		openDataReadNoMatch := false
		if !spec.isWrite && !outsideTest && refuseUnknownUUID && !idx.AllAnswersEqual && !ownedByRecordedUUID &&
			!hasUnsafeOrDroppedIDPos && len(fallbackOwn) == 0 && !ephemeralEqualRead && indexUsable {
			pOpts := qOpts
			pOpts.AllowReadPresence = true
			pres := idx.ProbeSlotValuePresence(spec.liveSlots, pOpts)
			if pres.Usable {
				for p, st := range pres.States {
					if st == integrations.ShapeBucketSlotPresenceAbsent &&
						p < len(spec.liveSlots) &&
						(spec.liveSlots[p].Class == integrations.ShapeBucketSlotUUID || spec.liveSlots[p].Class == integrations.ShapeBucketSlotPlain) &&
						idx.PosPreferUUID(p) &&
						!isHTTPBucketUnsafeFieldName(spec.liveSlots[p].FieldName) &&
						!isHTTPBucketLockOwnerFieldName(spec.liveSlots[p].FieldName) {
						openDataReadNoMatch = true
						break
					}
				}
			}
		}
		onlyUndecided := !beforeFirst && !idx.HasVariableArity && (echoOnlyUndecided || openDataWriteNoMatch || openDataReadNoMatch)
		if onlyUndecided {
			viewB.WriteString("|ou")
			if hasMaskedFakes || len(fallbackOwn) > 0 {
				viewB.WriteString("|fb")
			}
		}
		if onlyUndecided && hasStageEpoch && undCache != nil {
			if cachedNames, overflow, ok := undCache.lookup(stageEpoch, spec.shape); ok && !overflow && len(cachedNames) == 0 {
				if hasMaskedFakes && len(perTestMocks) > 0 {
					if len(fallbackOwn) > 0 {
						return httpBucketNarrowed, fallbackOwn, ""
					}
					return httpBucketNarrowed, perTestMocks, ""
				}
				if len(fallbackOwn) > 0 {
					return claimFallbackOwnOrRefuse()
				}
				return httpBucketRefuse, nil, ""
			}
		}
		var liveKey [32]byte
		kh := sha256.New()
		_, _ = kh.Write([]byte(spec.shape))
		_, _ = kh.Write([]byte{0})
		_, _ = kh.Write([]byte(strconv.FormatUint(spec.loginHash, 16)))
		_, _ = kh.Write([]byte{0})
		_, _ = kh.Write([]byte(livePerson))
		_, _ = kh.Write([]byte{0})
		_, _ = kh.Write([]byte(input.url.RawQuery))
		_, _ = kh.Write([]byte{0})
		_, _ = kh.Write(input.body)
		if ownedByRecordedUUID {
			_, _ = kh.Write([]byte{1})
		} else {
			_, _ = kh.Write([]byte{0})
		}
		if len(input.header) > 0 {
			var selKeys []string
			for k := range input.header {
				lk := strings.ToLower(strings.TrimSpace(k))
				if isHTTPBucketSelectorHeader(lk, headerNoise) {
					selKeys = append(selKeys, k)
				}
			}
			sort.Strings(selKeys)
			for _, k := range selKeys {
				_, _ = kh.Write([]byte{0, 'H'})
				_, _ = kh.Write([]byte(strings.ToLower(strings.TrimSpace(k))))
				for _, v := range input.header[k] {
					_, _ = kh.Write([]byte{'='})
					_, _ = kh.Write([]byte(strings.TrimSpace(v)))
				}
			}
		}
		for _, sl := range spec.liveSlots {
			_, _ = kh.Write([]byte{0})
			_, _ = kh.Write([]byte(sl.FieldName))
			_, _ = kh.Write([]byte{byte(sl.Class)})
			if sl.IsNullOrAbsent {
				_, _ = kh.Write([]byte{1})
			} else {
				_, _ = kh.Write([]byte{0})
				_, _ = kh.Write([]byte(sl.Value))
			}
		}
		copy(liveKey[:], kh.Sum(nil))
		viewTagStr := viewB.String()
		waveSlot := httpBucketWaveLastSlotFor(rootDb, spec.shape+"\x00"+viewTagStr)
		baseStreamFn := streamFn
		if onlyUndecided && !hasMaskedFakes && len(fallbackOwn) == 0 && hasStageEpoch && undCache != nil {
			if cachedNames, overflow, ok := undCache.lookup(stageEpoch, spec.shape); ok && !overflow {
				namesCopy := cachedNames
				baseStreamFn = func(sctx context.Context, visit func(*models.Mock) bool) error {
					for _, name := range namesCopy {
						if sctx.Err() != nil {
							return sctx.Err()
						}
						m, hErr := hydrateOne(name)
						if hErr != nil {
							return hErr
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
			}
		}
		fastSingleQueryShape := !spec.isWrite && !spec.hasDateSlot && !spec.hasWeekdaySlot && len(spec.liveSlots) == 1 &&
			spec.slotKeys[0].origin == httpBucketFromQuery &&
			!isHTTPBucketUnsafeFieldName(spec.liveSlots[0].FieldName)
		batchStreamFn := baseStreamFn
		if waveSlot != nil {
			batchStreamFn = func(sctx context.Context, visit func(*models.Mock) bool) error {
				defer waveSlot.Store(nil)
				return baseStreamFn(sctx, func(m *models.Mock) bool {
					if m != nil {
						rpm, perPlaceOK := httpMockCanIndexPerPlace(m)
						quickUndecided := hasVariables(m) ||
							(len(m.Spec.ReqBodyNoise) > 0 && (!spec.isLockCall || !httpReqBodyNoiseAllLockDynamic(m.Spec.ReqBodyNoise))) ||
							len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) ||
							isOpenAtStop(m) || isExpectContinueRefused(m) ||
							!perPlaceOK
						routeOK := httpBucketMockMatchesRoute(rootDb, m, input.method, liveDest, spec, livePath)
						var recEx integrations.ShapeBucketExtracted
						hasRecEx := false
						if routeOK && !quickUndecided && !fastSingleQueryShape {
							recEx = extractHTTPShapeBucketRecord(m, spec, headerNoise)
							hasRecEx = true
						}
						waveSlot.Store(&httpBucketWaveLastEntry{
							m:              m,
							rpm:            rpm,
							perPlaceOK:     perPlaceOK,
							quickUndecided: quickUndecided,
							routeOK:        routeOK,
							hasRecEx:       hasRecEx,
							recEx:          recEx,
						})
					}
					return visit(m)
				})
			}
		}
		batchRes, fbErr := integrations.RunShapeBucketBatchedFallback(
			ctx, rootDb, models.HTTP, spec.shape, viewTagStr, liveKey, now, appZone, nil,
			batchStreamFn,
			func(m *models.Mock) bool {
				if m == nil {
					return false
				}
				if isOpenAtStop(m) || isExpectContinueRefused(m) {
					return false
				}
				var (
					rpm            *mocknoise.RequestPlaceMatcher
					perPlaceOK     bool
					quickUndecided bool
					routeOK        bool
					hasRecEx       bool
					recEx          integrations.ShapeBucketExtracted
					haveParsed     bool
				)
				if waveSlot != nil {
					if cached := waveSlot.Load(); cached != nil && cached.m == m {
						rpm = cached.rpm
						perPlaceOK = cached.perPlaceOK
						quickUndecided = cached.quickUndecided
						routeOK = cached.routeOK
						hasRecEx = cached.hasRecEx
						recEx = cached.recEx
						haveParsed = true
					}
				}
				if !haveParsed {
					rpm, perPlaceOK = httpMockCanIndexPerPlace(m)
					quickUndecided = hasVariables(m) ||
						(len(m.Spec.ReqBodyNoise) > 0 && (!spec.isLockCall || !httpReqBodyNoiseAllLockDynamic(m.Spec.ReqBodyNoise))) ||
						len(m.Spec.Correlations) > 0 || models.IsMessageDelivery(m) ||
						isOpenAtStop(m) || isExpectContinueRefused(m) ||
						!perPlaceOK
					routeOK = httpBucketMockMatchesRoute(rootDb, m, input.method, liveDest, spec, livePath)
				}
				if onlyUndecided {
					if !quickUndecided || !routeOK || integrations.RefusesAnswer(mockDb, m) {
						return false
					}
					return markedJSONFits(m, ownedByRecordedUUID)
				}
				if quickUndecided {
					if !routeOK || integrations.RefusesAnswer(mockDb, m) {
						return false
					}
					return markedJSONFits(m, ownedByRecordedUUID)
				}
				if quickRejectSingleQuery(m) {
					return false
				}
				if !routeOK {
					return false
				}
				if !hasRecEx {
					recEx = extractHTTPShapeBucketRecord(m, spec, headerNoise)
				}
				if recEx.Undecided {
					if integrations.RefusesAnswer(mockDb, m) {
						return false
					}
					return markedJSONFits(m, ownedByRecordedUUID)
				}
				if isReadLookup {
					fits, allEq := candidateFitsLiveParsed(m, rpm, perPlaceOK, recEx, false, ephemeralEqualRead && !spec.isWrite, false)
					return fits && candidatePauseVisible(m, allEq)
				}
				if integrations.RefusesAnswer(mockDb, m) {
					return false
				}
				fits, _ := candidateFitsLiveParsed(m, rpm, perPlaceOK, recEx, false, false, false)
				return fits
			},
		)
		if fbErr != nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		// Reset undecided tracking to the exact batch-filtered results so a
		// prior MaxLooks:64 overflow does not re-trigger another batched pass.
		undecidedCands = undecidedCands[:0]
		undecidedSeen = nil
		undecidedOverflow = false
		sawUndecided = false
		decided := make([]*models.Mock, 0, min(len(batchRes.CandidateNames), 16))
		var exactDecided []*models.Mock
		const maxBatchRetainedBodyBytes int64 = maxHTTPFallbackBodyBytes / 4
		var batchHeldBytes int64
		defer func() {
			if batchHeldBytes > 0 {
				httpFallbackBodyBudget.release(batchHeldBytes)
			}
		}()
		for _, name := range batchRes.CandidateNames {
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m == nil {
				continue
			}
			mBytes := httpMockBodyBytes(m)
			granted, bErr := httpFallbackBodyBudget.acquire(ctx, mBytes)
			if bErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if extractHTTPShapeBucketRecord(m, spec, headerNoise).Undecided {
				httpFallbackBodyBudget.release(granted)
				sawUndecided = true
				recordUndecided(m)
				continue
			}
			if isReadLookup {
				if fits, allEq := candidateFitsLive(m, false, ephemeralEqualRead && !spec.isWrite, false); fits && allEq {
					if batchHeldBytes+granted <= maxBatchRetainedBodyBytes || len(exactDecided) == 0 {
						exactDecided = append(exactDecided, m)
						batchHeldBytes += granted
					} else {
						httpFallbackBodyBudget.release(granted)
					}
					continue
				}
				if len(exactDecided) > 0 || (batchHeldBytes+granted > maxBatchRetainedBodyBytes && len(decided) > 0) {
					httpFallbackBodyBudget.release(granted)
					continue
				}
			} else if batchHeldBytes+granted > maxBatchRetainedBodyBytes && len(decided) > 0 {
				httpFallbackBodyBudget.release(granted)
				continue
			}
			decided = append(decided, m)
			batchHeldBytes += granted
		}
		if isReadLookup && len(exactDecided) > 0 {
			decided = exactDecided
		}
		if isReadLookup {
			var lastUsedSat *models.Mock
			pickDecidedRead := func(curPauseOnly bool) (*models.Mock, *models.Mock, bool) {
				var first, last *models.Mock
				var firstBody []byte
				hasDifferentUnused := false
				for _, m := range decided {
					if curPauseOnly && hasPause && pauseSched != nil {
						if rp, okP := integrations.RecordingPauseIndex(pauseSched, m); okP && rp != curPause {
							continue
						}
					}
					if m.TestModeInfo.Consume == models.ConsumeCursorSaturate || !idx.AllAnswersEqual {
						if integrations.IsRecordingUsed(mockDb, m) {
							last = m
							continue
						}
						if first == nil {
							first = m
							if !multiPauseActive || idx.AllAnswersEqual || m.TestModeInfo.Consume != models.ConsumeCursorSaturate {
								return first, last, false
							}
							firstBody = recordedResponseBody(first)
							continue
						}
						if !bytes.Equal(firstBody, recordedResponseBody(m)) {
							hasDifferentUnused = true
							return first, last, hasDifferentUnused
						}
						return first, last, false
					}
					return m, last, false
				}
				return first, last, hasDifferentUnused
			}
			if !idx.AllAnswersEqual && multiPauseActive {
				if mCur, lastCur, moreCur := pickDecidedRead(true); mCur != nil {
					if moreCur && !integrations.IsRecordingUsed(mockDb, mCur) {
						return httpBucketNarrowed, []*models.Mock{mCur}, ""
					}
					return httpBucketNarrowedRepeatableRead, []*models.Mock{mCur}, ""
				} else if lastCur != nil {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{lastCur}, ""
				}
			}
			if mAny, lastAny, moreAny := pickDecidedRead(false); mAny != nil {
				if moreAny && multiPauseActive && !idx.AllAnswersEqual && mAny.TestModeInfo.Consume == models.ConsumeCursorSaturate && !integrations.IsRecordingUsed(mockDb, mAny) {
					return httpBucketNarrowed, []*models.Mock{mAny}, ""
				}
				return httpBucketNarrowedRepeatableRead, []*models.Mock{mAny}, ""
			} else {
				lastUsedSat = lastAny
			}
			if lastUsedSat != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{lastUsedSat}, ""
			}
		} else {
			var lastSat *models.Mock
			tryClaimDecided := func(presentOnly bool) (*models.Mock, string) {
				for _, m := range decided {
					if presentOnly && hasPause && pauseSched != nil {
						if rp, placed := integrations.RecordingPauseIndex(pauseSched, m); placed && rp != curPause && rp != 0 {
							continue
						}
					}
					if m.TestModeInfo.Consume == models.ConsumeCursorSaturate {
						lastSat = m
					}
					if isWriteSpent(m.Name) || integrations.IsRecordingUsed(mockDb, m) {
						continue
					}
					if wClaims != nil && !wClaims.tryReserve(m.Name) {
						continue
					}
					return m, m.Name
				}
				return nil, ""
			}
			if outsideTest {
				if m, name := tryClaimDecided(true); m != nil {
					return httpBucketNarrowed, []*models.Mock{m}, name
				}
			}
			if m, name := tryClaimDecided(false); m != nil {
				return httpBucketNarrowed, []*models.Mock{m}, name
			}
			if lastSat != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{lastSat}, ""
			}
		}
		if ownedByRecordedUUID && (!beforeFirst || spec.isLockCall) {
			return httpBucketRefuse, nil, ""
		}
		if sawUndecided {
			if len(undecidedCands) > 0 {
				if !ownedByRecordedUUID && !outsideTest && len(fallbackOwn) > 0 {
					if owners := markedOwnsLiveIdentity(undecidedCands); len(owners) > 0 {
						return undecidedOutcome(owners), owners, ""
					}
					if out, cands, preRes, ok := claimUnusedFallbackOwn(); ok {
						return out, cands, preRes
					}
					if markedWriteIsRepeatable(undecidedCands) {
						return httpBucketNarrowedRepeatableRead, undecidedCands, ""
					}
					return httpBucketRefuse, nil, ""
				}
				return undecidedOutcome(undecidedCands), undecidedCands, ""
			}
		}
		if !beforeFirst || isLockRenewal {
			return terminalParityDecision()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	// Shared MaxLooks: 64 ordered claim window via ClaimNextOrderedDetailed
	// (no own window loop or counter). Handles both reads (RepeatableRead=true,
	// isSpent=nil) and bare-receipt writes (live isWriteSpent + atomic wClaims).
	claimOrderedWindow := func(sig [32]byte, claimSlots []integrations.ShapeBucketSlot, presentPauseOnly, requireExactDate bool) (httpShapeBucketOutcome, []*models.Mock, string, integrations.ShapeBucketClaimOutcome) {
		isReadLike := isReadLookup
		if isReadLike || idx.AllEchoID {
			runReadWindow := func(curPauseOnly, exactOnly bool) (*models.Mock, *models.Mock, bool, integrations.ShapeBucketClaimResult, error) {
				var picked *models.Mock
				var pickedBody []byte
				var lastUsedSaturate *models.Mock
				hasDifferentUnused := false
				cOpts := qOpts
				cOpts.PresentPauseOnly = curPauseOnly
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
						fits, allEq := candidateFitsLive(m, false, ephemeralEqualRead && !spec.isWrite, requireExactDate)
						if !fits || !candidatePauseVisible(m, allEq) {
							return integrations.ShapeBucketClaimSkipCaller, nil
						}
						if exactOnly && !allEq {
							return integrations.ShapeBucketClaimSkipCaller, nil
						}
						if (m.TestModeInfo.Consume == models.ConsumeCursorSaturate || (isReadLike && !idx.AllAnswersEqual)) && integrations.IsRecordingUsed(mockDb, m) {
							lastUsedSaturate = m
							return integrations.ShapeBucketClaimSkipCaller, nil
						}
						if picked != nil {
							if !bytes.Equal(pickedBody, recordedResponseBody(m)) {
								hasDifferentUnused = true
							}
							return integrations.ShapeBucketClaimStop, nil
						}
						picked = m
						if !multiPauseActive || idx.AllAnswersEqual || m.TestModeInfo.Consume != models.ConsumeCursorSaturate {
							return integrations.ShapeBucketClaimWonKeepUnspent, nil
						}
						pickedBody = recordedResponseBody(picked)
						return integrations.ShapeBucketClaimSkipCaller, nil
					},
				)
				return picked, lastUsedSaturate, hasDifferentUnused, cRes, cErr
			}
			tryReadTier := func(curPauseOnly, exactOnly bool) (httpShapeBucketOutcome, []*models.Mock, string, integrations.ShapeBucketClaimOutcome, bool) {
				picked, lastUsed, hasMore, cRes, cErr := runReadWindow(curPauseOnly, exactOnly)
				if cErr == nil && picked != nil {
					if hasMore && isReadLike && multiPauseActive && !idx.AllAnswersEqual && picked.TestModeInfo.Consume == models.ConsumeCursorSaturate && !integrations.IsRecordingUsed(mockDb, picked) {
						return httpBucketNarrowed, []*models.Mock{picked}, "", cRes.Outcome, true
					}
					return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, "", cRes.Outcome, true
				}
				if cErr == nil && lastUsed != nil {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{lastUsed}, "", cRes.Outcome, true
				}
				if cErr == nil && cRes.Outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
					return httpBucketFallback, nil, "", cRes.Outcome, true
				}
				return httpBucketFallback, nil, "", cRes.Outcome, false
			}
			// Strict tier order:
			//  1. Exact rows in present pause (skipped when dateChanged: zero rows can be allEq)
			//  2. Exact rows across all visible pauses (skipped when dateChanged)
			//  3. Non-exact rows in present pause (only when zero exact exist)
			//  4. Non-exact rows across all visible pauses (recorded order)
			if isReadLike && !idx.AllAnswersEqual && multiPauseActive {
				if !dateChanged {
					if out, cands, pre, oc, done := tryReadTier(true, true); done {
						return out, cands, pre, oc
					}
					if out, cands, pre, oc, done := tryReadTier(false, true); done {
						return out, cands, pre, oc
					}
				}
				if out, cands, pre, oc, done := tryReadTier(true, false); done {
					return out, cands, pre, oc
				}
			} else if isReadLike && !dateChanged {
				if out, cands, pre, oc, done := tryReadTier(false, true); done {
					return out, cands, pre, oc
				}
			}
			picked, lastUsedSaturate, hasMore, cRes, cErr := runReadWindow(false, false)
			if cErr == nil && picked != nil {
				if hasMore && isReadLike && multiPauseActive && !idx.AllAnswersEqual && picked.TestModeInfo.Consume == models.ConsumeCursorSaturate && !integrations.IsRecordingUsed(mockDb, picked) {
					return httpBucketNarrowed, []*models.Mock{picked}, "", cRes.Outcome
				}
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
					return integrations.ShapeBucketClaimAlreadySpent, nil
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
				if fits, _ := candidateFitsLive(m, false, false, false); !fits {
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

	var hydrateUndecidedFromCache func()
	// Unified MaxLooks:64 claim window for both small (<=256) and big (>256)
	// cohorts: always runs ClaimNextOrderedDetailed before any refusal so
	// matched giant weekday reads and matched giant data/echo-ID writes are
	// served cleanly; refuses ONLY on terminal outcomes (NoCandidates,
	// SkippedAll) and hands WindowEnded to runWindowEndedBatchedFallback.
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
		if outcome == integrations.ShapeBucketClaimOutcomeNotUsable {
			return runUnusableSharedFallback()
		}
		if outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
			return runWindowEndedBatchedFallback(ownedByRecordedUUID)
		}
		// Pause wrap: if a gap bare-receipt or fixed-UUID write exhausted the
		// present pause, try once across all pauses via
		// ClaimNextOrderedDetailed(MaxLooks:64) before any refusal or fallback.
		// When the UUID was never recorded in the present pause (NoCandidates)
		// AND the live date moved, enforce pause isolation instead of wrapping.
		if spec.isWrite && outsideTest && (outcome == integrations.ShapeBucketClaimOutcomeAllSpent ||
			(outcome == integrations.ShapeBucketClaimOutcomeNoCandidates && (!ownedByRecordedUUID || !dateChanged))) {
			out, narrowed, preRes, outcome = claimOrderedWindow(sig, claimSlots, false, false)
			if out == httpBucketNarrowed {
				return out, narrowed, preRes
			}
			if outcome == integrations.ShapeBucketClaimOutcomeNotUsable {
				return runUnusableSharedFallback()
			}
			if outcome == integrations.ShapeBucketClaimOutcomeWindowEnded {
				return runWindowEndedBatchedFallback(ownedByRecordedUUID)
			}
		}
		if isLockRenewal && spec.isWrite && outcome == integrations.ShapeBucketClaimOutcomeStopped &&
			httpLockRenewalWrapCacheFor(mockDb).lookup(httpLockRenewalWrapKeyFor(input, liveDest)) != nil {
			return httpBucketRefuse, nil, ""
		}
		if sawHostOrPodDiff {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		// Refuse an owned recorded UUID only on terminal non-AllSpent outcomes
		// (e.g. date misfit or hidden pause) AFTER the all-pauses retry; when
		// all recordings are spent, fall back so the matcher saturates on the
		// last session recording.
		if ownedByRecordedUUID && claimTerminalRefusal(outcome) && (!beforeFirst || isLockRenewal) {
			hydrateUndecidedFromCache()
			if sawUndecided {
				return resolveUndecidedOrFallback(ownedByRecordedUUID)
			}
			return httpBucketRefuse, nil, ""
		}
		hydrateUndecidedFromCache()
		if sawUndecided {
			return resolveUndecidedOrFallback(ownedByRecordedUUID)
		}
		if claimTerminalRefusal(outcome) && (!beforeFirst || isLockRenewal) {
			return terminalParityDecision()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	hydrateUndecidedFromCache = func() {
		if sawUndecided || !hasStageEpoch || undCache == nil {
			return
		}
		cachedNames, overflow, ok := undCache.lookup(stageEpoch, spec.shape)
		if !ok {
			return
		}
		if overflow {
			sawUndecided = true
			undecidedOverflow = true
			return
		}
		cachedMocks, loaded := undCache.lookupMocks(stageEpoch, spec.shape)
		if !loaded {
			hydrated := make([]*models.Mock, 0, len(cachedNames))
			allOK := true
			for _, name := range cachedNames {
				m, hErr := hydrateOne(name)
				if hErr != nil {
					allOK = false
					continue
				}
				if m != nil {
					hydrated = append(hydrated, m)
				}
			}
			if allOK {
				undCache.storeMocks(stageEpoch, spec.shape, hydrated)
			}
			cachedMocks = hydrated
		}
		for _, m := range cachedMocks {
			if m == nil {
				continue
			}
			if !httpBucketMockMatchesRoute(rootDb, m, input.method, liveDest, spec, livePath) {
				continue
			}
			sawUndecided = true
			recordUndecided(m)
		}
	}

	res := idx.Query(spec.liveSlots, qOpts)
	switch res.Status {
	case integrations.ShapeBucketQueryNeverRecorded:
		if !spec.isWrite {
			if beforeFirst {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			hydrateUndecidedFromCache()
			if res.OwnedByRecordedUUID {
				if sawUndecided {
					return resolveUndecidedOrFallback(true)
				}
				return httpBucketRefuse, nil, ""
			}
			return terminalParityDecision()
		}
		if beforeFirst && !isLockRenewal {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		hydrateUndecidedFromCache()
		if sawUndecided {
			return resolveUndecidedOrFallback(res.OwnedByRecordedUUID)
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
		if !idx.HasVariableArity && idx.NumSlots == 0 && idx.NumRecs > 256 && runWindowEndedBatchedFallback != nil {
			return runWindowEndedBatchedFallback(false)
		}
		if ephemeralEqualRead && idx.NumRecs > 0 && !idx.HasVariableArity && len(spec.liveSlots) == idx.NumSlots {
			if picked := pickFirstParityRead(false, true); picked != nil {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{picked}, ""
			}
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}

	if res.GiantBucket || len(res.Candidates) == 0 {
		// On reads (e.g. 40+ marked tenants during an open test with own rows),
		// consult the marked/undecided candidates via claimWindowAndDecide
		// before falling back to fallbackOwn so an open test's own row never
		// steals an ID recorded elsewhere in a marked recording.
		if spec.isWrite && len(fallbackOwn) > 0 && !res.OwnedByRecordedUUID {
			if out, cands, preRes, ok := claimUnusedFallbackOwn(); ok {
				return out, cands, preRes
			}
			hydrateUndecidedFromCache()
			if sawUndecided {
				return resolveUndecidedOrFallback(false)
			}
			return httpBucketRefuse, nil, ""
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
	var exactAllEqNarrowed []*models.Mock
	var exactDateNarrowed []*models.Mock
	preferExactDate := !spec.isWrite && spec.hasDateSlot && !dateChanged
	hydratedAny := false
	anyHiddenByView := false
	hiddenByPause := false
	for _, rIdx := range res.Candidates {
		m, hErr := hydrateOne(idx.RecName(rIdx))
		if hErr != nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		if m != nil {
			hydratedAny = true
			fits, allEq := candidateFitsLive(m, false, false, false)
			if !fits {
				continue
			}
			if (!spec.isWrite || res.OwnedByRecordedUUID) && !candidatePauseVisible(m, allEq) {
				hiddenByPause = true
				continue
			}
			narrowed = append(narrowed, m)
			if !spec.isWrite && allEq {
				exactAllEqNarrowed = append(exactAllEqNarrowed, m)
			}
			if preferExactDate {
				if exactFits, _ := candidateFitsLive(m, false, false, true); exactFits {
					exactDateNarrowed = append(exactDateNarrowed, m)
				}
			}
		} else {
			anyHiddenByView = true
		}
	}
	if len(exactAllEqNarrowed) > 0 {
		narrowed = exactAllEqNarrowed
	} else if len(exactDateNarrowed) > 0 {
		narrowed = exactDateNarrowed
	}
	if len(narrowed) == 0 {
		if sawHostOrPodDiff {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		// Exact/recorded-elsewhere ownership ALWAYS beats any noise-marked
		// recording: a call owned by another pause or closed test must be
		// refused rather than answered by a marked mock or slow path.
		if (res.OwnedByRecordedUUID || hiddenByPause || anyHiddenByView || (!hydratedAny && len(res.Candidates) > 0)) && (!beforeFirst || isLockRenewal) {
			return httpBucketRefuse, nil, ""
		}
		hydrateUndecidedFromCache()
		if sawUndecided {
			return resolveUndecidedOrFallback(res.OwnedByRecordedUUID)
		}
		if !beforeFirst || isLockRenewal {
			return terminalParityDecision()
		}
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	if isReadLookup && len(narrowed) > 1 {
		narrowed = preferHTTPPresentPauseExactReads(mockDb, narrowed, false)
		var unusedSat []*models.Mock
		var lastUsedSat *models.Mock
		stepByUsed := !idx.AllAnswersEqual
		if !stepByUsed {
			stepByUsed = true
			for _, nm := range narrowed {
				if nm.TestModeInfo.Consume != models.ConsumeCursorSaturate {
					stepByUsed = false
					break
				}
			}
		}
		if stepByUsed {
			for _, nm := range narrowed {
				if integrations.IsRecordingUsed(mockDb, nm) {
					lastUsedSat = nm
				} else {
					unusedSat = append(unusedSat, nm)
				}
			}
			if len(unusedSat) > 0 {
				narrowed = unusedSat
			} else if lastUsedSat != nil {
				narrowed = []*models.Mock{lastUsedSat}
			}
		}
	}
	if isReadLookup && len(narrowed) > 0 && !integrations.OwnedByOpenTest(mockDb, narrowed[0]) {
		sameResp := true
		if len(narrowed) > 1 {
			firstBody := recordedResponseBody(narrowed[0])
			for _, nm := range narrowed[1:] {
				if !bytes.Equal(firstBody, recordedResponseBody(nm)) {
					sameResp = false
					break
				}
			}
		}
		if sameResp {
			return httpBucketNarrowedRepeatableRead, narrowed[:1], ""
		}
	}
	return httpBucketNarrowed, narrowed, ""
}

type httpArrayBodySummary struct {
	nonDynHash           [32]byte
	unorderedHash        uint64
	stableUnorderedHash  uint64
	nonListHash          uint64
	uuids                map[string]string
	listUUIDs            map[string]string
	dates                map[string]string
	hasLargeArray        bool
	nonListAllSafeStatic bool
	hasDatedKey          bool
}

// httpArrayBodySummaryCache keeps only parsed hash summaries keyed by the
// body's SHA-256 digest (never retaining copied request body text).
var httpArrayBodySummaryCache struct {
	mu      sync.Mutex
	entries [8]struct {
		rawHash [32]byte
		rawLen  int
		sum     httpArrayBodySummary
		ok      bool
	}
	next int
}

type httpArrayRouteIndexSlot struct{ scopeRev uint64 }

type httpArrayRouteKey struct {
	method        string
	destKey       string
	destHost      string
	destContainer bool
	destLegacy    string
	path          string
	isWrite       bool
	epoch         uint64
}

type httpArrayOwnKey struct {
	method        string
	destKey       string
	destHost      string
	destContainer bool
	destLegacy    string
	path          string
	testName      string
	epoch         uint64
}

type httpArrayOwnIndex struct {
	ownMocks           []*models.Mock
	ownNames           map[string]struct{}
	rawPerTestNames    map[string]struct{}
	exactIdx           httpArrayHashIndex
	unorderedIdx       httpArrayHashIndex
	stableUnorderedIdx httpArrayHashIndex
	nonListIdx         httpArrayHashIndex
	clearOuterUUIDIdx  httpArrayHashIndex
	hasPerPlaceMasked  bool
	singleUUIDIdx      httpArrayHashIndex
	specialUUIDIdx     httpArrayHashIndex
	specialIdxs        []uint32
}

type httpArrayBareWritePool struct {
	mu          sync.Mutex
	byPause     map[int][]uint32
	all         []uint32
	pauseCursor map[int]int
	allCursor   int
}

// httpArrayHashIndex stores sorted (hash -> recIdx) postings in two flat
// pointer-free slices (~12 B/entry) so 30,000 recordings take ~360 KiB with
// zero per-key map buckets or GC pointer scans.
type httpArrayHashIndex struct {
	hashes  []uint64
	recIdxs []uint32
}

func (hi *httpArrayHashIndex) append(h uint64, recIdx uint32) {
	hi.hashes = append(hi.hashes, h)
	hi.recIdxs = append(hi.recIdxs, recIdx)
}

func (hi *httpArrayHashIndex) sort() {
	n := len(hi.hashes)
	if n <= 1 {
		return
	}
	order := make([]uint32, n)
	for i := range order {
		order[i] = uint32(i)
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if hi.hashes[a] != hi.hashes[b] {
			return hi.hashes[a] < hi.hashes[b]
		}
		return hi.recIdxs[a] < hi.recIdxs[b]
	})
	sortedH := make([]uint64, n)
	sortedR := make([]uint32, n)
	for i, oi := range order {
		sortedH[i] = hi.hashes[oi]
		sortedR[i] = hi.recIdxs[oi]
	}
	hi.hashes = sortedH
	hi.recIdxs = sortedR
}

func (hi *httpArrayHashIndex) find(h uint64) []uint32 {
	n := len(hi.hashes)
	if n == 0 {
		return nil
	}
	lo := sort.Search(n, func(i int) bool { return hi.hashes[i] >= h })
	if lo >= n || hi.hashes[lo] != h {
		return nil
	}
	hiEnd := lo + 1
	for hiEnd < n && hi.hashes[hiEnd] == h {
		hiEnd++
	}
	return hi.recIdxs[lo:hiEnd]
}

// httpArrayRouteIndex keeps only packed name offsets and sorted 64-bit hashes
// per recording (no request/response text, no copied bodies, zero per-recording
// GC pointers).
type httpArrayExactPauseKey struct {
	hash  [32]byte
	pause int
}

type httpArrayRouteIndex struct {
	nameSlab                  string
	nameOff                   []uint32
	reusableBits              []uint64
	recPause                  []int16
	hasRecPause               bool
	exactIdx                  httpArrayHashIndex
	uuidIdx                   httpArrayHashIndex
	clearOuterUUIDIdx         httpArrayHashIndex
	hasPerPlaceMasked         bool
	unorderedIdx              httpArrayHashIndex
	stableUnorderedIdx        httpArrayHashIndex
	nonListIdx                httpArrayHashIndex
	knownNonSpecialUUIDs      []uint64
	knownDates                []uint64
	hasAnyWithoutDate         bool
	noUUIDByNonDyn            map[[32]byte][]uint32
	unorderedMu               sync.Mutex
	unorderedCursor           map[uint64]int
	exactPausePos             map[httpArrayExactPauseKey]int
	otherTestUUIDOwners       map[uint64][]string
	otherTestSingleUUIDOwners map[uint64][]string
	otherTestNonDynOwners     map[[32]byte][]string
	otherTestUnorderedOwners  map[uint64][]string
	bareWriteByNonDyn         map[[32]byte]*httpArrayBareWritePool
	hasAnyBareWrite           bool
	specialNames              []string
	specialOverflow           bool
	markedBodyPaths           map[string]struct{}
	hasWildcardBodyMark       bool
	specialMocksMu            sync.Mutex
	specialMocksLoaded        bool
	specialMocksLoading       bool
	specialMocksDone          chan struct{}
	specialMocks              []*models.Mock
}

// preferHTTPPresentPauseExactReads narrows an exact-read candidate slice to
// recordings from the present pause when one exists, preserving recorded order
// and within-pause saturation; returns cands unchanged when beforeFirst,
// curPause <= 0, MockReplaySession is active, or the present pause has zero
// recordings (never "present pause only").
func preferHTTPPresentPauseExactReads(mockDb integrations.MockMemDb, cands []*models.Mock, unusedOnly bool) []*models.Mock {
	if len(cands) <= 1 || integrations.MockReplaySession(mockDb) || isHTTPBeforeFirstTest(mockDb) {
		return cands
	}
	if integrations.ExactServing(mockDb) {
		allWorkerCursor := true
		for _, m := range cands {
			if m == nil {
				continue
			}
			if m.TestModeInfo.Consume != models.ConsumeCursorSaturate ||
				m.TestModeInfo.LifetimeDerived ||
				!integrations.IsWorkerScopeMock(mockDb, m.Name) {
				allWorkerCursor = false
				break
			}
		}
		if allWorkerCursor {
			return cands
		}
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(mockDb)
	if !hasP || schedP == nil || curP <= 0 {
		return cands
	}
	var cur []*models.Mock
	for _, m := range cands {
		if m == nil {
			continue
		}
		if unusedOnly && integrations.IsRecordingUsed(mockDb, m) {
			continue
		}
		if rp, placed := integrations.RecordingPauseIndex(schedP, m); !placed || rp == curP {
			cur = append(cur, m)
		}
	}
	if len(cur) > 0 {
		return cur
	}
	return cands
}

// findLastSpentPresentPauseExactRead checks integrations.SpentBackground for
// the last recorded exact match in the present pause when all K present-pause
// polls were already consumed out of the active pool so call K+1 repeats the
// present pause's last answer instead of falling back to an older pause.
func findLastSpentPresentPauseExactRead(
	ctx context.Context,
	mockDb integrations.MockMemDb,
	input *req,
	live destination,
	n strictNoise,
) *models.Mock {
	if mockDb == nil || input == nil || integrations.MockReplaySession(mockDb) || isHTTPBeforeFirstTest(mockDb) {
		return nil
	}
	curP, schedP, hasP := integrations.CurrentPauseIndex(mockDb)
	if !hasP || schedP == nil || curP <= 0 {
		return nil
	}
	spent := integrations.SpentBackground(mockDb, models.HTTP)
	var sess, otPool []*models.Mock
	if cacheDb := unwrapHTTPCacheKeyDb(mockDb); cacheDb != nil {
		sess, _ = cacheDb.GetSessionScopedMocks()
	}
	if p, _, okOT := integrations.OutsideTestPool(mockDb, models.HTTP); okOT && len(p) > 0 {
		otPool = p
	}
	if len(spent) == 0 && len(sess) == 0 && len(otPool) == 0 {
		return nil
	}
	unmaskedN := unmaskedStrictNoise(n)
	unmaskedN.noiseStrict = false
	exactServing := integrations.ExactServing(mockDb)
	var last *models.Mock
	consider := func(list []*models.Mock, requireUsed bool) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
				continue
			}
			if exactServing && m.TestModeInfo.Consume == models.ConsumeCursorSaturate &&
				!m.TestModeInfo.LifetimeDerived &&
				integrations.IsWorkerScopeMock(mockDb, m.Name) {
				continue
			}
			if integrations.OwnedByOpenTest(mockDb, m) || integrations.RefusesAnswer(mockDb, m) {
				continue
			}
			if requireUsed && !integrations.IsRecordingUsed(mockDb, m) {
				continue
			}
			if rp, placed := integrations.RecordingPauseIndex(schedP, m); !placed || rp != curP {
				continue
			}
			if !strictFitsMock(ctx, input, live, m, unmaskedN) {
				continue
			}
			if last == nil || !recordedBefore(m, last) {
				last = m
			}
		}
	}
	consider(spent, false)
	consider(sess, true)
	consider(otPool, true)
	return last
}

// httpArrayMockIsReusable reports whether a disk-hydrated or resident mock is
// reusable across calls (read-only, startup/config, or explicitly derived
// ConsumeReuse). DiskMocks does not serialize TestModeInfo.Consume (json:"-"),
// so disk-hydrated writes have Consume == 0 and must NOT be treated as
// ConsumeReuse unless LifetimeDerived is true or the mock is startup/read/config.
func httpArrayMockIsReusable(mockDb integrations.MockMemDb, m *models.Mock) bool {
	if m == nil || integrations.OwnedByOpenTest(mockDb, m) {
		return false
	}
	if isReadOnlyHTTPMock(m) {
		return true
	}
	if m.TestModeInfo.IsStartup {
		return true
	}
	if cutoff := integrations.StartupCutoffOf(mockDb); !cutoff.IsZero() &&
		!m.Spec.ReqTimestampMock.IsZero() && m.Spec.ReqTimestampMock.Before(cutoff) {
		return true
	}
	if m.Spec.Metadata != nil && m.Spec.Metadata["type"] == "config" {
		return true
	}
	return m.TestModeInfo.LifetimeDerived && m.TestModeInfo.Consume == models.ConsumeReuse
}

func (idx *httpArrayRouteIndex) hasKnownNonSpecialUUID(u string) bool {
	if idx == nil || len(idx.knownNonSpecialUUIDs) == 0 || u == "" {
		return false
	}
	h := hashHTTPArrayBytes(u)
	i := sort.Search(len(idx.knownNonSpecialUUIDs), func(k int) bool { return idx.knownNonSpecialUUIDs[k] >= h })
	return i < len(idx.knownNonSpecialUUIDs) && idx.knownNonSpecialUUIDs[i] == h
}

func (idx *httpArrayRouteIndex) allRecordedDatesDiffer(dates map[string]string) bool {
	if idx == nil || len(dates) == 0 || idx.hasAnyWithoutDate || len(idx.knownDates) == 0 {
		return false
	}
	for _, dv := range dates {
		if dv == "" {
			continue
		}
		h := hashHTTPArrayBytes(dv)
		i := sort.Search(len(idx.knownDates), func(k int) bool { return idx.knownDates[k] >= h })
		if i >= len(idx.knownDates) || idx.knownDates[i] != h {
			return true
		}
	}
	return false
}

func (idx *httpArrayRouteIndex) numRecs() int {
	if idx == nil || len(idx.nameOff) <= 1 {
		return 0
	}
	return len(idx.nameOff) - 1
}

func (idx *httpArrayRouteIndex) recName(rIdx uint32) string {
	i := int(rIdx)
	if idx == nil || i < 0 || i+1 >= len(idx.nameOff) {
		return ""
	}
	return idx.nameSlab[idx.nameOff[i]:idx.nameOff[i+1]]
}

func (idx *httpArrayRouteIndex) isReusable(rIdx uint32) bool {
	w := int(rIdx >> 6)
	if idx == nil || w >= len(idx.reusableBits) {
		return false
	}
	return (idx.reusableBits[w] & (1 << (rIdx & 63))) != 0
}

func (idx *httpArrayRouteIndex) recPauseAt(rIdx uint32) int {
	if idx == nil || !idx.hasRecPause || int(rIdx) >= len(idx.recPause) {
		return -1
	}
	return int(idx.recPause[rIdx])
}

type httpArrayRouteBuildEntry struct {
	done chan struct{}
	idx  *httpArrayRouteIndex
	err  error
}

type httpArrayOwnBuildEntry struct {
	done chan struct{}
	idx  *httpArrayOwnIndex
}

type httpArrayRouteIndexCache struct {
	mu        sync.Mutex
	entries   map[httpArrayRouteKey]*httpArrayRouteBuildEntry
	curEpoch  uint64
	prevEpoch uint64
	hasCur    bool
	hasPrev   bool
	ownKey    httpArrayOwnKey
	ownIdx    *httpArrayOwnIndex
	ownBuild  *httpArrayOwnBuildEntry
	wired     bool
}

func (c *httpArrayRouteIndexCache) pruneEpochsLocked(epoch uint64) {
	if !c.hasCur {
		c.curEpoch = epoch
		c.hasCur = true
		return
	}
	if epoch == c.curEpoch {
		return
	}
	if !c.hasPrev || epoch != c.prevEpoch {
		c.prevEpoch = c.curEpoch
		c.hasPrev = true
		c.curEpoch = epoch
	}
	for k := range c.entries {
		if k.epoch != c.curEpoch && (!c.hasPrev || k.epoch != c.prevEpoch) {
			delete(c.entries, k)
		}
	}
}

func (c *httpArrayRouteIndexCache) clear() {
	c.mu.Lock()
	clear(c.entries)
	c.curEpoch = 0
	c.prevEpoch = 0
	c.hasCur = false
	c.hasPrev = false
	c.ownKey = httpArrayOwnKey{}
	c.ownIdx = nil
	c.ownBuild = nil
	c.mu.Unlock()
}

func hashHTTPArrayBytes(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func hashHTTPArrayFieldVal(field, val string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(field))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(val))
	return h.Sum64()
}

// httpArrayJSONHasAnyMaskedLeaf reports whether any scalar leaf in raw JSON
// body is classified as masked by rpm. Used during array-route index build so
// answer-only and auth-header-only masked recordings index identically to
// unmasked recordings while request-body-masked recordings use per-place clear
// identity indexing.
func httpArrayJSONHasAnyMaskedLeaf(raw []byte, rpm *mocknoise.RequestPlaceMatcher) bool {
	if rpm == nil || !rpm.HasRequestMask() || len(raw) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return true
	}
	var walk func(path string, v any, depth int) bool
	walk = func(path string, v any, depth int) bool {
		if depth > 12 {
			return false
		}
		switch tv := v.(type) {
		case string:
			return rpm.IsPlaceMasked("body."+path, tv)
		case json.Number:
			return rpm.IsPlaceMasked("body."+path, tv.String())
		case bool:
			return rpm.IsPlaceMasked("body."+path, strconv.FormatBool(tv))
		case map[string]any:
			for k, val := range tv {
				child := k
				if path != "" {
					child = path + "." + k
				}
				if walk(child, val, depth+1) {
					return true
				}
			}
		case []any:
			for i, elem := range tv {
				child := path + "[" + strconv.Itoa(i) + "]"
				if walk(child, elem, depth+1) {
					return true
				}
			}
		}
		return false
	}
	return walk("", root, 0)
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

func httpArrayIndexCacheFor(db integrations.MockMemDb) *httpArrayRouteIndexCache {
	if db == nil {
		return nil
	}
	cacheDb := unwrapHTTPCacheKeyDb(db)
	if cacheDb == nil {
		cacheDb = db
	}
	slot := httpArrayRouteIndexSlot{scopeRev: httpScopedKeepRev(db)}
	raw, kept := integrations.Keep(cacheDb, slot, func() any {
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
		integrations.WhenRestaged(cacheDb, slot, func() {
			c.clear()
		})
		return c
	}
	c.mu.Unlock()
	return c
}

func summarizeHTTPArrayBodyCached(raw string) (httpArrayBodySummary, bool) {
	if raw == "" {
		return httpArrayBodySummary{}, false
	}
	rh := sha256.Sum256([]byte(raw))
	rl := len(raw)
	httpArrayBodySummaryCache.mu.Lock()
	for i := range httpArrayBodySummaryCache.entries {
		if httpArrayBodySummaryCache.entries[i].rawLen == rl && httpArrayBodySummaryCache.entries[i].rawHash == rh {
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
	httpArrayBodySummaryCache.entries[idx].rawHash = rh
	httpArrayBodySummaryCache.entries[idx].rawLen = rl
	httpArrayBodySummaryCache.entries[idx].sum = sum
	httpArrayBodySummaryCache.entries[idx].ok = ok
	httpArrayBodySummaryCache.mu.Unlock()
	return sum, ok
}

// httpArrayRawURLParts extracts host, path, and rawQuery from a recorded HTTP
// URL with pure string slicing (zero url.Parse allocations and zero parsedOf
// global-cache retention across 30k-recording array routes).
func httpArrayRawURLParts(rawURL string) (host, path, rawQuery string) {
	s := rawURL
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			host = s[:slash]
			s = s[slash:]
		} else if q := strings.IndexByte(s, '?'); q >= 0 {
			host = s[:q]
			s = "/" + s[q:]
		} else {
			return s, "/", ""
		}
	}
	if q := strings.IndexByte(s, '?'); q >= 0 {
		path = s[:q]
		rawQuery = s[q+1:]
	} else {
		path = s
	}
	if path == "" {
		path = "/"
	}
	return host, path, rawQuery
}

func httpArrayMockSameEndpointFast(m *models.Mock, method string, liveDest destination, livePath string) bool {
	if m == nil || m.Kind != models.HTTP || m.Spec.HTTPReq == nil {
		return false
	}
	if string(m.Spec.HTTPReq.Method) != method {
		return false
	}
	recHost, recPath, _ := httpArrayRawURLParts(m.Spec.HTTPReq.URL)
	if recPath != livePath {
		return false
	}
	// Never bypass container-key isolation (strict.go sameDestination): when
	// either live or recorded belongs to a container, delegate directly to
	// sameDestination(liveDest, recordedDestination(m)).
	if liveDest.container || containerkey.RecordedContainer(m) {
		return sameDestination(liveDest, recordedDestination(m))
	}
	// Non-container fast path (zero url.Parse / parsedOf retention) matching
	// models.Mock.RecordedDestination Header["Host"] > URL host priority.
	hdr := m.Spec.HTTPReq.Header
	if hdrHost := hdr["Host"]; hdrHost != "" {
		return strings.EqualFold(strings.TrimSpace(hdrHost), liveDest.host)
	}
	if hdrHost := hdr["host"]; hdrHost != "" {
		return strings.EqualFold(strings.TrimSpace(hdrHost), liveDest.host)
	}
	for k, v := range hdr {
		if strings.EqualFold(k, "Host") && v != "" {
			return strings.EqualFold(strings.TrimSpace(v), liveDest.host)
		}
	}
	if recHost != "" {
		return strings.EqualFold(recHost, liveDest.host)
	}
	return liveDest.host == ""
}

func httpArrayLeafFieldName(path string) string {
	if idx := strings.LastIndexByte(path, '.'); idx >= 0 {
		return path[idx+1:]
	}
	return path
}

func httpArrayNumLooksLikeEpoch(s string) bool {
	if len(s) < 9 || len(s) > 19 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return false
	}
	switch {
	case v >= 946684800 && v <= 4102444800: // Unix seconds (2000..2100)
		return true
	case v >= 946684800000 && v <= 4102444800000: // Unix milliseconds
		return true
	case v >= 946684800000000 && v <= 4102444800000000: // Unix microseconds
		return true
	case v >= 946684800000000000 && v <= 4102444800000000000: // Unix nanoseconds
		return true
	}
	return false
}

func httpArrayStrLooksLikeTraceHex(s string) bool {
	if len(s) != 16 && len(s) != 32 {
		return false
	}
	hasDigit := false
	hasHexAlpha := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hasHexAlpha = true
		default:
			return false
		}
	}
	return hasDigit && hasHexAlpha
}

func httpArrayNumIsTenPlusDigits(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
	}
	if dot := strings.IndexAny(s, ".eE"); dot >= 0 {
		s = s[:dot]
	}
	if len(s) < 10 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func httpArrayContainsEmbeddedUUID(s string) bool {
	if len(s) < 36 {
		return false
	}
	if strings.HasPrefix(s, "urn:uuid:") && dynamicval.IsUUID(s[len("urn:uuid:"):]) {
		return true
	}
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 && idx+37 <= len(s) {
		if dynamicval.IsUUID(s[idx+1:]) {
			return true
		}
	}
	return false
}

func httpArrayStrIsUnstable(path, trimmed string, inArr bool) bool {
	if httpArrayFieldIsUnsafe(path) {
		return true
	}
	if trimmed == "" {
		return false
	}
	if reSegUUID.MatchString(trimmed) || dynamicval.IsUUID(trimmed) || dynamicval.IsUUIDNoDash(trimmed) ||
		dynamicval.IsULID(trimmed) || dynamicval.IsObjectID(trimmed) || dynamicval.IsKSUID(trimmed) ||
		httpArrayContainsEmbeddedUUID(trimmed) ||
		(inArr && httpArrayStrLooksLikeTraceHex(trimmed)) {
		return true
	}
	return dynamicval.IsAppMintedOrRuntimeBucketValue(httpArrayLeafFieldName(path), trimmed)
}

func httpArrayFieldIsUnsafe(path string) bool {
	if path == "" {
		return false
	}
	if isHTTPBucketUnsafeFieldName(path) {
		return true
	}
	leaf := httpArrayLeafFieldName(path)
	return leaf != path && isHTTPBucketUnsafeFieldName(leaf)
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
			if httpArrayFieldIsUnsafe(path) {
				_, _ = w.Write([]byte("U\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			if httpArrayNumLooksLikeEpoch(s) {
				_, _ = w.Write([]byte("T\x00"))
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
			if httpArrayFieldIsUnsafe(path) {
				_, _ = w.Write([]byte("U\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			if reSegUUID.MatchString(trimmedVal) || dynamicval.IsUUID(trimmedVal) || dynamicval.IsUUIDNoDash(trimmedVal) ||
				dynamicval.IsULID(trimmedVal) || dynamicval.IsObjectID(trimmedVal) || dynamicval.IsKSUID(trimmedVal) ||
				dynamicval.IsWrappedOrBareStructuredID(trimmedVal) ||
				(inArr && httpArrayStrLooksLikeTraceHex(trimmedVal)) {
				if out.uuids == nil {
					out.uuids = make(map[string]string, 2)
				}
				out.uuids[path] = trimmedVal
				if inArr {
					if out.listUUIDs == nil {
						out.listUUIDs = make(map[string]string, 2)
					}
					out.listUUIDs[path] = trimmedVal
				}
				_, _ = w.Write([]byte("I\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			if httpBucketValueLooksLikeDate(trimmedVal) {
				if !isClockDateOrTimeToken(trimmedVal) {
					out.hasDatedKey = true
				}
				if out.dates == nil {
					out.dates = make(map[string]string, 2)
				}
				out.dates[path] = trimmedVal
				_, _ = w.Write([]byte("T\x00"))
				_, _ = w.Write([]byte(path))
				_, _ = w.Write([]byte("\x00"))
				return true
			}
			if httpStringHasEmbeddedCalendarDate(trimmedVal) {
				return false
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
	var unorderedValHash func(path string, v any, inArr bool, depth int) uint64
	unorderedValHash = func(path string, v any, inArr bool, depth int) uint64 {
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
			if httpArrayFieldIsUnsafe(path) {
				_, _ = u.Write([]byte("U"))
				return u.Sum64()
			}
			s := tv.String()
			if httpArrayNumLooksLikeEpoch(s) {
				_, _ = u.Write([]byte("T"))
				return u.Sum64()
			}
			if len(s) <= 64 && strings.ContainsAny(s, ".eE") && !hasLargeExponent(s) {
				if r, ok := new(big.Rat).SetString(s); ok {
					s = r.RatString()
				}
			}
			_, _ = u.Write([]byte("D:"))
			_, _ = u.Write([]byte(s))
		case string:
			if httpArrayFieldIsUnsafe(path) {
				_, _ = u.Write([]byte("U"))
				return u.Sum64()
			}
			trimmedVal := strings.TrimSpace(tv)
			if httpBucketValueLooksLikeDate(trimmedVal) {
				_, _ = u.Write([]byte("T"))
			} else {
				_, _ = u.Write([]byte("S:"))
				_, _ = u.Write([]byte(strconv.Itoa(len(tv))))
				_, _ = u.Write([]byte{':'})
				_, _ = u.Write([]byte(tv))
			}
		case map[string]any:
			keys := make([]string, 0, len(tv))
			for k := range tv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			_, _ = u.Write([]byte("O"))
			var buf [8]byte
			for _, k := range keys {
				_, _ = u.Write([]byte{0})
				_, _ = u.Write([]byte(strconv.Itoa(len(k))))
				_, _ = u.Write([]byte{':'})
				_, _ = u.Write([]byte(k))
				_, _ = u.Write([]byte{'='})
				child := k
				if path != "" {
					child = path + "." + k
				}
				eh := unorderedValHash(child, tv[k], inArr, depth+1)
				for b := 0; b < 8; b++ {
					buf[b] = byte(eh >> (8 * b))
				}
				_, _ = u.Write(buf[:])
			}
		case []any:
			elemHashes := make([]uint64, len(tv))
			for i, elem := range tv {
				elemHashes[i] = unorderedValHash("", elem, true, depth+1)
			}
			sort.Slice(elemHashes, func(i, j int) bool { return elemHashes[i] < elemHashes[j] })
			_, _ = u.Write([]byte("A:"))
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
	out.unorderedHash = unorderedValHash("", root, false, 0)

	// stableUnorderedHash masks ALL unstable/runtime values (using
	// dynamicval.IsAppMintedOrRuntimeBucketValue + 10+-digit rule + dates) and
	// sorts array elements by their stable-value hash .
	// nonListHash strips JSON array contents out of the key while keeping outer
	// stable fields (customer, route, array lengths) so undecided lists still
	// narrow to <=64 candidates instead of scanning the route .
	nonListAllSafe := true
	var stableHash func(path string, v any, inArr bool, omitArrElems bool, depth int) uint64
	stableHash = func(path string, v any, inArr bool, omitArrElems bool, depth int) uint64 {
		u := fnv.New64a()
		if depth > 12 {
			if omitArrElems {
				nonListAllSafe = false
			}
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
			s := tv.String()
			if httpArrayFieldIsUnsafe(path) || httpArrayNumLooksLikeEpoch(s) || httpArrayNumIsTenPlusDigits(s) {
				_, _ = u.Write([]byte("U"))
				return u.Sum64()
			}
			if omitArrElems {
				if isHTTPBucketHostOrPodFieldName(path) || isHTTPBucketLockOwnerFieldName(path) ||
					isHTTPBucketWeekdayField(path) {
					nonListAllSafe = false
				} else if _, safe := dynamicval.SafeDifferentBucketKey(httpArrayLeafFieldName(path), s); !safe {
					nonListAllSafe = false
				}
			}
			if len(s) <= 64 && strings.ContainsAny(s, ".eE") && !hasLargeExponent(s) {
				if r, ok := new(big.Rat).SetString(s); ok {
					s = r.RatString()
				}
			}
			_, _ = u.Write([]byte("D:"))
			_, _ = u.Write([]byte(s))
		case string:
			trimmedVal := strings.TrimSpace(tv)
			if httpBucketValueLooksLikeDate(trimmedVal) || httpArrayStrIsUnstable(path, trimmedVal, inArr) {
				_, _ = u.Write([]byte("U"))
				return u.Sum64()
			}
			if omitArrElems {
				leaf := httpArrayLeafFieldName(path)
				if isHTTPBucketHostOrPodFieldName(path) || isHTTPBucketLockOwnerFieldName(path) ||
					isHTTPBucketWeekdayField(path) || isHTTPBucketWeekdayToken(trimmedVal) ||
					httpValueHasSharedStructuredIDOrInternalHost(trimmedVal) {
					nonListAllSafe = false
				} else if _, safe := dynamicval.SafeDifferentBucketKey(leaf, trimmedVal); !safe && !isHTTPArraySafeStaticTag(leaf, trimmedVal) {
					nonListAllSafe = false
				}
			}
			_, _ = u.Write([]byte("S:"))
			_, _ = u.Write([]byte(strconv.Itoa(len(tv))))
			_, _ = u.Write([]byte{':'})
			_, _ = u.Write([]byte(tv))
		case map[string]any:
			keys := make([]string, 0, len(tv))
			for k := range tv {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			_, _ = u.Write([]byte("O"))
			var buf [8]byte
			for _, k := range keys {
				_, _ = u.Write([]byte{0})
				_, _ = u.Write([]byte(strconv.Itoa(len(k))))
				_, _ = u.Write([]byte{':'})
				_, _ = u.Write([]byte(k))
				_, _ = u.Write([]byte{'='})
				child := k
				if path != "" {
					child = path + "." + k
				}
				eh := stableHash(child, tv[k], inArr, omitArrElems, depth+1)
				for b := 0; b < 8; b++ {
					buf[b] = byte(eh >> (8 * b))
				}
				_, _ = u.Write(buf[:])
			}
		case []any:
			if omitArrElems {
				_, _ = u.Write([]byte("A"))
				return u.Sum64()
			}
			_, _ = u.Write([]byte("A:"))
			_, _ = u.Write([]byte(strconv.Itoa(len(tv))))
			elemHashes := make([]uint64, len(tv))
			for i, elem := range tv {
				elemHashes[i] = stableHash("", elem, true, false, depth+1)
			}
			sort.Slice(elemHashes, func(i, j int) bool { return elemHashes[i] < elemHashes[j] })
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
	out.stableUnorderedHash = stableHash("", root, false, false, 0)
	out.nonListHash = stableHash("", root, false, true, 0)
	out.nonListAllSafeStatic = nonListAllSafe
	return out, true
}

func canonicalizeHTTPArrayNoisePath(p string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(p))
	s = strings.TrimPrefix(s, "$.")
	s = strings.TrimPrefix(s, "$")
	if s == "" || s == "body" {
		return "", true
	}
	s = strings.TrimPrefix(s, "body.")
	if s == "" {
		return "", true
	}
	var parts []string
	start := 0
	emit := func(tok string) {
		if tok == "" || tok == "*" {
			return
		}
		allDigits := true
		for i := 0; i < len(tok); i++ {
			if tok[i] < '0' || tok[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return
		}
		parts = append(parts, tok)
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '.' || s[i] == '[' || s[i] == ']' {
			emit(s[start:i])
			start = i + 1
		}
	}
	emit(s[start:])
	if len(parts) == 0 {
		return "", true
	}
	return strings.Join(parts, "."), false
}

func isHTTPBucketMonthToken(trimmed string) bool {
	switch strings.ToLower(strings.TrimSpace(trimmed)) {
	case "jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "sept", "oct", "nov", "dec",
		"january", "february", "march", "april", "june", "july", "august", "september", "october", "november", "december":
		return true
	}
	return false
}

// isHTTPArraySafeStaticTag reports whether (fieldName, trimmedVal) is a short
// hyphen/underscore-delimited entity tag such as "tenant-7" or "never-rec-0001"
// whose segments are strictly pure ASCII alpha words (non-weekday/month) or
// short non-year digit runs on a safe non-dynamic field name.
func isHTTPArraySafeStaticTag(fieldName, trimmedVal string) bool {
	if len(trimmedVal) < 2 || len(trimmedVal) > 48 {
		return false
	}
	if !dynamicval.IsSafeNumericFieldName(fieldName) {
		return false
	}
	hasAlphaSeg := false
	hasDigitSeg := false
	firstSeg := true
	for start := 0; start < len(trimmedVal); {
		end := start
		for end < len(trimmedVal) && trimmedVal[end] != '-' && trimmedVal[end] != '_' {
			end++
		}
		seg := trimmedVal[start:end]
		if seg == "" {
			return false
		}
		allAlpha := true
		allDigit := true
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
				allDigit = false
			} else if c >= '0' && c <= '9' {
				allAlpha = false
			} else {
				return false
			}
		}
		if allAlpha {
			if len(seg) > 12 || isHTTPBucketWeekdayToken(seg) || isHTTPBucketMonthToken(seg) {
				return false
			}
			hasAlphaSeg = true
		} else if allDigit {
			if firstSeg || len(seg) > 6 {
				return false
			}
			if len(seg) == 4 && seg >= "1970" && seg <= "2100" {
				return false
			}
			hasDigitSeg = true
		} else {
			return false
		}
		firstSeg = false
		if end == len(trimmedVal) {
			break
		}
		if end+1 == len(trimmedVal) {
			return false
		}
		start = end + 1
	}
	return hasAlphaSeg && hasDigitSeg
}

// httpJSONPathDiffsAreMovedDates walks recDoc and liveDoc in lockstep along a
// dotted/bracketed field path (handling []any elements for unindexed paths
// such as "filters.value" as well as indexed paths) and reports whether every
// differing leaf at that path is a calendar date moved consistently with
// recAt -> liveNow.
func httpJSONPathDiffsAreMovedDates(recDoc, liveDoc any, path string, recAt, liveNow time.Time) bool {
	var walk func(r, l any, rem string) bool
	walk = func(r, l any, rem string) bool {
		for rem != "" && (rem[0] == '.' || rem[0] == '[') {
			if rem[0] == '.' {
				rem = rem[1:]
				continue
			}
			end := strings.IndexByte(rem, ']')
			if end < 0 {
				return false
			}
			idxStr := rem[1:end]
			rem = rem[end+1:]
			rArr, okR := r.([]any)
			lArr, okL := l.([]any)
			if !okR || !okL || len(rArr) != len(lArr) {
				return false
			}
			if idxStr == "" {
				for i := range rArr {
					if !walk(rArr[i], lArr[i], rem) {
						return false
					}
				}
				return true
			}
			idx, err := strconv.Atoi(idxStr)
			if err != nil || idx < 0 || idx >= len(rArr) {
				return false
			}
			r, l = rArr[idx], lArr[idx]
		}
		if rem == "" {
			rs, okR := r.(string)
			ls, okL := l.(string)
			if !okR || !okL {
				return false
			}
			if rs == ls {
				return true
			}
			if !httpBucketValueLooksLikeDate(rs) || !httpBucketValueLooksLikeDate(ls) {
				return false
			}
			return liveNow.IsZero() || recAt.IsZero() || sameClockDistanceAcrossZonesHTTP(rs, recAt, ls, liveNow)
		}
		if rArr, okR := r.([]any); okR {
			lArr, okL := l.([]any)
			if !okL || len(rArr) != len(lArr) {
				return false
			}
			for i := range rArr {
				if !walk(rArr[i], lArr[i], rem) {
					return false
				}
			}
			return true
		}
		next := strings.IndexAny(rem, ".[")
		var key string
		if next < 0 {
			key, rem = rem, ""
		} else {
			key, rem = rem[:next], rem[next:]
		}
		rObj, okR := r.(map[string]any)
		lObj, okL := l.(map[string]any)
		if !okR || !okL {
			return false
		}
		rv, hasR := rObj[key]
		lv, hasL := lObj[key]
		if !hasR || !hasL {
			return false
		}
		return walk(rv, lv, rem)
	}
	return walk(recDoc, liveDoc, path)
}

func recordHTTPArraySpecialMarks(idx *httpArrayRouteIndex, m *models.Mock) {
	if idx == nil || m == nil {
		return
	}
	_, perPlaceOK := httpMockCanIndexPerPlace(m)
	if len(m.Spec.Correlations) > 0 || hasVariables(m) || !perPlaceOK {
		idx.hasWildcardBodyMark = true
	}
	addPath := func(k string) {
		norm, wild := canonicalizeHTTPArrayNoisePath(k)
		if wild {
			idx.hasWildcardBodyMark = true
			return
		}
		if idx.markedBodyPaths == nil {
			idx.markedBodyPaths = make(map[string]struct{}, 4)
		}
		idx.markedBodyPaths[norm] = struct{}{}
	}
	for k := range m.Spec.ReqBodyNoise {
		addPath(k)
	}
	if httpMockHasRequestNoise(m) {
		for _, k := range m.Noise {
			pat := strings.TrimSpace(k)
			if pat == "" || (len(pat) >= 2 && pat[0] == '^' && pat[len(pat)-1] == '$') {
				continue
			}
			lk := strings.ToLower(pat)
			if lk == "body" || strings.HasPrefix(lk, "body.") ||
				(!strings.HasPrefix(lk, "header.") && !strings.HasPrefix(lk, "url.") && !strings.HasPrefix(lk, "query.") &&
					!strings.HasPrefix(lk, "response.") && !strings.HasPrefix(lk, "resp.")) {
				addPath(pat)
			}
		}
	}
}

func (idx *httpArrayRouteIndex) hasListNoiseMarkFor(listUUIDs map[string]string, userBodyNoise map[string][]string) bool {
	if idx == nil || len(listUUIDs) == 0 {
		return false
	}
	if idx.hasWildcardBodyMark {
		return true
	}
	var userPaths map[string]struct{}
	for k := range userBodyNoise {
		norm, wild := canonicalizeHTTPArrayNoisePath(k)
		if wild {
			return true
		}
		if userPaths == nil {
			userPaths = make(map[string]struct{}, len(userBodyNoise))
		}
		userPaths[norm] = struct{}{}
	}
	if len(idx.markedBodyPaths) == 0 && len(userPaths) == 0 {
		return false
	}
	for k := range listUUIDs {
		norm, wild := canonicalizeHTTPArrayNoisePath(k)
		if wild {
			if len(idx.markedBodyPaths) > 0 || len(userPaths) > 0 {
				return true
			}
			continue
		}
		for f := norm; f != ""; {
			if _, ok := idx.markedBodyPaths[f]; ok {
				return true
			}
			if _, ok := userPaths[f]; ok {
				return true
			}
			dot := strings.LastIndexByte(f, '.')
			if dot < 0 {
				break
			}
			f = f[:dot]
		}
	}
	return false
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
	userBodyNoise map[string][]string,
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

	// Check open test's own recordings via a cached compact index (exact,
	// unordered, stableUnordered, nonList) so open tests with 300+ own list
	// rows resolve in O(1) (<5ms median, <=64 comparisons/call) without
	// scanning perTestMocks on every call or grabbing fallbackOwn[0] blindly.
	isWrite := !isReadOnlyHTTPInput(input)
	isReadLookup := !isWrite || isReadOnlyOrLookupHTTPInput(input)
	isMutatingWrite := isWrite && !isReadLookup
	livePath := input.url.Path
	liveTrimmedStr := string(liveTrimmed)
	liveExactHash := hashHTTPArrayBytes(liveTrimmedStr)
	wClaims := httpBucketWriteClaimsFor(mockDb)
	outClaims := outsidePauseClaimsFor(mockDb)
	idxCache := httpArrayIndexCacheFor(mockDb)

	var epoch uint64
	if gen, okGen := integrations.StagingGenerationOf(rootDb, models.HTTP); okGen {
		epoch = gen
	}
	var routeEpoch uint64
	if gen, okGen := httpStructuralStagingEpoch(rootDb); okGen {
		routeEpoch = gen
	}
	var ownIdx *httpArrayOwnIndex
	if !outsideTest && (len(perTestMocks) > 0 || (isReadLookup && !provenswitch.On() && !integrations.OwnRepeat(mockDb))) {
		firstName, lastName := "", ""
		if len(perTestMocks) > 0 {
			if perTestMocks[0] != nil {
				firstName = perTestMocks[0].Name
			}
			if last := perTestMocks[len(perTestMocks)-1]; last != nil {
				lastName = last.Name
			}
		}
		openTestName := ""
		ownEpoch := epoch
		if sv, okSV := integrations.SequenceViewOf(rootDb); okSV && sv.Test != "" {
			// Inside a named open test, consuming own mocks ticks StagingGeneration
			// without adding new mocks; key by openTestName + subset membership so
			// 300 sequential own-row consumes reuse ownIdx instead of rebuilding
			// 300 times (B3a <1ms median).
			openTestName = sv.Test
			ownEpoch = 0
		}
		oKey := httpArrayOwnKey{
			method:        input.method,
			destKey:       liveDest.key,
			destHost:      liveDest.host,
			destContainer: liveDest.container,
			destLegacy:    liveDest.legacy,
			path:          livePath,
			testName:      openTestName,
			epoch:         ownEpoch,
		}
		var ownBuildEntry *httpArrayOwnBuildEntry
		if idxCache != nil {
			for {
				idxCache.mu.Lock()
				if idxCache.ownIdx != nil && idxCache.ownKey == oKey && len(perTestMocks) <= len(idxCache.ownIdx.rawPerTestNames) {
					okFirst := firstName == ""
					if !okFirst {
						_, okFirst = idxCache.ownIdx.rawPerTestNames[firstName]
					}
					okLast := lastName == ""
					if !okLast {
						_, okLast = idxCache.ownIdx.rawPerTestNames[lastName]
					}
					if okFirst && okLast {
						ownIdx = idxCache.ownIdx
						idxCache.mu.Unlock()
						break
					}
				}
				if idxCache.ownBuild != nil && idxCache.ownKey == oKey {
					waitEntry := idxCache.ownBuild
					idxCache.mu.Unlock()
					select {
					case <-waitEntry.done:
					case <-ctx.Done():
						httpShapeBucketSlowPathCount.Add(1)
						return httpBucketFallback, nil, ""
					}
					continue
				}
				ownBuildEntry = &httpArrayOwnBuildEntry{done: make(chan struct{})}
				idxCache.ownKey = oKey
				idxCache.ownBuild = ownBuildEntry
				idxCache.mu.Unlock()
				break
			}
		}
		if ownIdx == nil {
			buildOwn := func() *httpArrayOwnIndex {
				ownSourceMocks := perTestMocks
				if isReadLookup && !provenswitch.On() && !integrations.OwnRepeat(mockDb) {
					if consumed, oneView := integrations.ConsumedInCallView(mockDb); oneView && len(consumed) > 0 {
						if len(ownSourceMocks) == 0 {
							ownSourceMocks = consumed
						} else {
							merged := make([]*models.Mock, 0, len(ownSourceMocks)+len(consumed))
							merged = append(merged, ownSourceMocks...)
							seenOwn := make(map[string]struct{}, len(ownSourceMocks))
							for _, pm := range ownSourceMocks {
								if pm != nil && pm.Name != "" {
									seenOwn[pm.Name] = struct{}{}
								}
							}
							for _, cm := range consumed {
								if cm == nil {
									continue
								}
								if cm.Name != "" {
									if _, dup := seenOwn[cm.Name]; dup {
										continue
									}
									seenOwn[cm.Name] = struct{}{}
								}
								merged = append(merged, cm)
							}
							ownSourceMocks = merged
						}
					}
				}
				if len(ownSourceMocks) == 0 {
					return nil
				}
				built := &httpArrayOwnIndex{
					ownNames:        make(map[string]struct{}, len(ownSourceMocks)),
					rawPerTestNames: make(map[string]struct{}, len(ownSourceMocks)),
				}
				for _, pm := range ownSourceMocks {
					if pm != nil && pm.Name != "" {
						built.rawPerTestNames[pm.Name] = struct{}{}
					}
					if pm == nil || pm.Kind != models.HTTP || pm.Spec.HTTPReq == nil {
						continue
					}
					if !integrations.OwnedByOpenTest(mockDb, pm) || integrations.IsOutsideEveryTestRecording(mockDb, pm) {
						continue
					}
					if !httpArrayMockSameEndpointFast(pm, input.method, liveDest, livePath) {
						continue
					}
					rIdx := uint32(len(built.ownMocks))
					built.ownMocks = append(built.ownMocks, pm)
					if pm.Name != "" {
						built.ownNames[pm.Name] = struct{}{}
					}
					rpmOwn, perPlaceOwn := httpMockCanIndexPerPlace(pm)
					if len(pm.Spec.ReqBodyNoise) > 0 || len(pm.Spec.Correlations) > 0 ||
						hasVariables(pm) || !perPlaceOwn {
						built.specialIdxs = append(built.specialIdxs, rIdx)
						if recBodyStr := strings.TrimSpace(string(recordedBody(pm.Spec.HTTPReq))); recBodyStr != "" {
							if recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr)); okRec {
								for _, uv := range recSum.uuids {
									if uv != "" {
										built.specialUUIDIdx.append(hashHTTPArrayBytes(uv), rIdx)
									}
								}
							}
						}
						continue
					}
					recBodyStr := strings.TrimSpace(string(recordedBody(pm.Spec.HTTPReq)))
					built.exactIdx.append(hashHTTPArrayBytes(recBodyStr), rIdx)
					recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr))
					if !okRec {
						built.specialIdxs = append(built.specialIdxs, rIdx)
						continue
					}
					if rpmOwn != nil && rpmOwn.HasRequestMask() && httpArrayJSONHasAnyMaskedLeaf([]byte(recBodyStr), rpmOwn) {
						indexedClear := false
						for k, uv := range recSum.uuids {
							if uv != "" && !rpmOwn.IsPlaceMasked("body."+k, uv) {
								built.clearOuterUUIDIdx.append(hashHTTPArrayFieldVal(k, uv), rIdx)
								indexedClear = true
							}
						}
						if indexedClear {
							built.hasPerPlaceMasked = true
						} else {
							built.specialIdxs = append(built.specialIdxs, rIdx)
							for _, uv := range recSum.uuids {
								if uv != "" {
									built.specialUUIDIdx.append(hashHTTPArrayBytes(uv), rIdx)
								}
							}
						}
						continue
					}
					built.unorderedIdx.append(recSum.unorderedHash, rIdx)
					built.stableUnorderedIdx.append(recSum.stableUnorderedHash, rIdx)
					built.nonListIdx.append(recSum.nonListHash, rIdx)
					for _, uv := range recSum.uuids {
						if uv != "" {
							built.singleUUIDIdx.append(hashHTTPArrayBytes(uv), rIdx)
						}
					}
				}
				built.exactIdx.sort()
				built.unorderedIdx.sort()
				built.stableUnorderedIdx.sort()
				built.nonListIdx.sort()
				built.clearOuterUUIDIdx.sort()
				built.singleUUIDIdx.sort()
				built.specialUUIDIdx.sort()
				return built
			}
			if ownBuildEntry != nil {
				func() {
					defer func() {
						idxCache.mu.Lock()
						if idxCache.ownBuild == ownBuildEntry {
							if ownIdx != nil {
								idxCache.ownKey = oKey
								idxCache.ownIdx = ownIdx
							}
							idxCache.ownBuild = nil
						}
						idxCache.mu.Unlock()
						close(ownBuildEntry.done)
					}()
					ownIdx = buildOwn()
					ownBuildEntry.idx = ownIdx
				}()
			} else {
				ownIdx = buildOwn()
			}
		}
	}

	var fallbackOwn []*models.Mock
	var ownMockAvail func(pm *models.Mock) bool
	var tryReturnOwn func(hits []uint32, requireByteEq bool, includeSpecials bool, allowRepeatable bool) (httpShapeBucketOutcome, []*models.Mock, string, bool)
	if ownIdx != nil && len(ownIdx.ownMocks) > 0 {
		ownMockAvail = func(pm *models.Mock) bool {
			if pm == nil {
				return false
			}
			if integrations.RefusesAnswer(mockDb, pm) {
				return false
			}
			if isMutatingWrite || (isWrite && len(liveSum.uuids) > 0 && integrations.OwnRepeat(mockDb)) {
				if integrations.IsRecordingUsed(mockDb, pm) {
					return false
				}
				if pm.Name != "" && ((wClaims != nil && wClaims.isReserved(pm.Name)) || (outClaims != nil && outClaims.isReserved(pm.Name))) {
					return false
				}
			}
			return true
		}
		collectOwnHits := func(hits []uint32, requireByteEq bool, includeSpecials bool, allowRepeatable bool) ([]*models.Mock, bool) {
			if len(hits) == 0 {
				return nil, false
			}
			// Count only unspent/available own rows
			// of the open test (never outside recordings, never spent own rows).
			out := make([]*models.Mock, 0, min(len(hits), httpShapeBucketWindow64)+len(ownIdx.specialIdxs))
			seenO := make(map[uint32]struct{}, min(len(hits), httpShapeBucketWindow64)+len(ownIdx.specialIdxs))
			for _, idx := range hits {
				if _, dup := seenO[idx]; dup {
					continue
				}
				pm := ownIdx.ownMocks[idx]
				if !ownMockAvail(pm) {
					continue
				}
				if !allowRepeatable && (integrations.IsRecordingUsed(mockDb, pm) ||
					(pm.Name != "" && ((wClaims != nil && wClaims.isReserved(pm.Name)) || (outClaims != nil && outClaims.isReserved(pm.Name))))) {
					continue
				}
				if requireByteEq && strings.TrimSpace(string(recordedBody(pm.Spec.HTTPReq))) != liveTrimmedStr {
					continue
				}
				seenO[idx] = struct{}{}
				out = append(out, pm)
				if len(out) > httpShapeBucketWindow64 {
					return nil, false
				}
			}
			if includeSpecials && len(out) > 0 {
				for _, idx := range ownIdx.specialIdxs {
					if _, dup := seenO[idx]; dup {
						continue
					}
					pm := ownIdx.ownMocks[idx]
					if !ownMockAvail(pm) {
						continue
					}
					if !allowRepeatable && (integrations.IsRecordingUsed(mockDb, pm) ||
						(pm.Name != "" && ((wClaims != nil && wClaims.isReserved(pm.Name)) || (outClaims != nil && outClaims.isReserved(pm.Name))))) {
						continue
					}
					seenO[idx] = struct{}{}
					out = append(out, pm)
				}
			}
			return out, len(out) > 0
		}
		tryReturnOwn = func(hits []uint32, requireByteEq bool, includeSpecials bool, allowRepeatable bool) (httpShapeBucketOutcome, []*models.Mock, string, bool) {
			matched, okM := collectOwnHits(hits, requireByteEq, includeSpecials, allowRepeatable)
			if !okM {
				return httpBucketFallback, nil, "", false
			}
			if allowRepeatable && isReadLookup && !integrations.OwnRepeat(mockDb) {
				return httpBucketNarrowedRepeatableRead, matched, "", true
			}
			if (isWrite || !allowRepeatable) && len(matched) == 1 && len(hits) == 1 && (!includeSpecials || len(ownIdx.specialIdxs) == 0) && wClaims != nil && matched[0].Name != "" {
				if wClaims.tryReserve(matched[0].Name) {
					return httpBucketNarrowed, matched, matched[0].Name, true
				}
				return httpBucketFallback, nil, "", false
			}
			return httpBucketNarrowed, matched, "", true
		}
		// Only exact-UUID own matches (exactIdx and unorderedIdx) short-circuit
		// before routeIdx; UUID-masking stableUnorderedIdx / nonListIdx run in
		// Step 3 AFTER Step 1 (recorded outside UUID) and Step 2 (closed other-
		// test UUID ownership) so recorded outside/other-test UUIDs never steal
		// an open test's own row.
		if out, narrowed, preRes, decided := tryReturnOwn(ownIdx.exactIdx.find(liveExactHash), true, false, true); decided {
			return out, narrowed, preRes
		}
		if out, narrowed, preRes, decided := tryReturnOwn(ownIdx.unorderedIdx.find(liveSum.unorderedHash), false, false, true); decided {
			return out, narrowed, preRes
		}
		// Keep remaining unused own mocks (if <=64) for Case-2 open-test own
		// fallback after checking closedOtherTestUUID and outside matches.
		for _, pm := range ownIdx.ownMocks {
			if !ownMockAvail(pm) {
				continue
			}
			if len(liveSum.uuids) > 0 && (integrations.IsRecordingUsed(mockDb, pm) ||
				(pm.Name != "" && ((wClaims != nil && wClaims.isReserved(pm.Name)) || (outClaims != nil && outClaims.isReserved(pm.Name))))) {
				continue
			}
			fallbackOwn = append(fallbackOwn, pm)
			if len(fallbackOwn) > httpShapeBucketWindow64 {
				break
			}
		}
	}

	defer integrations.BeginWindowCall(rootDb)()

	loginHash := httpBucketLoginHashFromHeaderWithNoise(input.header, string(input.body), headerNoise)
	now := integrations.AppClockNow(mockDb, time.Now())
	amzTarget := ""
	if input.header != nil {
		amzTarget = strings.TrimSpace(input.header.Get(amzTargetHeader))
	}
	reqKeys := RequestKeysOf(input.method, livePath, amzTarget, false)

	resCache := httpResidentByNameCacheFor(mockDb)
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
			if spentBg := integrations.SpentBackground(mockDb, models.HTTP); len(spentBg) > 0 {
				addResMap(spentBg)
			}
		}
		if m := resByName[name]; m != nil {
			return m
		}
		for _, sm := range integrations.SpentBackground(mockDb, models.HTTP) {
			if sm != nil && sm.Name == name {
				return sm
			}
		}
		return nil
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
		return httpArrayMockSameEndpointFast(m, input.method, liveDest, livePath)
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
			granted, bErr := httpFallbackBodyBudget.acquire(sctx, httpMockBodyBytes(m))
			if bErr != nil {
				loadErr = bErr
				stopped = true
				return false
			}
			keepGoing := visit(m)
			httpFallbackBodyBudget.release(granted)
			if !keepGoing {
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
				rootDb, models.HTTP, []string{exactWinKey}, 32, nil,
				func(chunk []*models.Mock) bool {
					var chunkBytes int64
					for _, m := range chunk {
						chunkBytes += httpMockBodyBytes(m)
					}
					granted, bErr := httpFallbackBodyBudget.acquire(sctx, chunkBytes)
					if bErr != nil {
						loadErr = bErr
						stopped = true
						return false
					}
					defer httpFallbackBodyBudget.release(granted)
					for _, m := range chunk {
						if !routeSameEndpoint(m) {
							continue
						}
						if m.Name != "" {
							if _, dup := seen[m.Name]; dup {
								continue
							}
							seen[m.Name] = struct{}{}
						}
						if !visit(m) {
							stopped = true
							return false
						}
					}
					return true
				}, nil, nil,
			); err != nil {
				return err
			}
			if loadErr != nil {
				return loadErr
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
	liveQuery := input.url.Query()
	liveHasSelHdr := liveHasHTTPSelectorHeader(input.header, headerNoise)
	baseDynOpts := integrations.DynamicValOptions(mockDb, time.Time{})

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
			recLH := httpBucketLoginHashForMockWithNoise(m, m.Spec.HTTPReq.Body, headerNoise)
			if recLH != 0 && recLH != loginHash {
				return false
			}
		}
		if _, _, recRawQuery := httpArrayRawURLParts(m.Spec.HTTPReq.URL); len(liveQuery) > 0 || recRawQuery != "" {
			_, recQuery := recordedURL(m.Spec.HTTPReq)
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

	routeKey := httpArrayRouteKey{
		method:        input.method,
		destKey:       liveDest.key,
		destHost:      liveDest.host,
		destContainer: liveDest.container,
		destLegacy:    liveDest.legacy,
		path:          livePath,
		isWrite:       isWrite,
		epoch:         routeEpoch,
	}

	// exact-first rule : when routeIdx is NOT yet cached
	// in RAM, probe the exact disk bodyWinKey FIRST before building the full
	// 30k route index so a recorded, unchanged list call (same_between)
	// resolves in a single key lookup with zero full-route decode pass. Once
	// routeIdx is already cached, Step 1 exactIdx is an O(log N) in-memory
	// binary search with zero DiskMocks lock contention across 200c bursts.
	routeCached := false
	if idxCache != nil {
		idxCache.mu.Lock()
		_, routeCached = idxCache.entries[routeKey]
		idxCache.mu.Unlock()
	}
	var exactMatchesCandidate func(m *models.Mock) (byteEqual bool, ok bool)
	probeExactBodyDisk := func(wantNames map[string]struct{}) (httpShapeBucketOutcome, []*models.Mock, string, bool) {
		var keysToScan []string
		bodyWinKey := httpWindowExactBodyKeyBytes(input.method, livePath, input.body)
		if len(wantNames) > 0 {
			if bodyWinKey != "" && !integrations.HasDeferredGiantCohort(rootDb, models.HTTP, bodyWinKey) {
				keysToScan = []string{bodyWinKey}
			}
			if exactWinKey != "" {
				keysToScan = append(keysToScan, exactWinKey)
			} else if len(reqKeys) > 0 {
				keysToScan = append(keysToScan, reqKeys...)
			}
		} else {
			if bodyWinKey == "" || integrations.HasDeferredGiantCohort(rootDb, models.HTTP, bodyWinKey) {
				return httpBucketFallback, nil, "", false
			}
			keysToScan = []string{bodyWinKey}
		}
		if len(keysToScan) == 0 {
			return httpBucketFallback, nil, "", false
		}
		preferCurPause := !beforeFirst && !integrations.MockReplaySession(mockDb) && arrHasPause && arrSched != nil && arrCurPause > 0
		var exactHit, fallbackHit *models.Mock
		var exactPreRes, fallbackPreRes string
		var exactRepeatable, fallbackRepeatable bool
		var spentCur, spentAny *models.Mock
		probed, pErr := integrations.RangeAllRecordedSetByKeys(rootDb, models.HTTP, keysToScan, func(rName string, load func() (*models.Mock, error)) bool {
			if len(wantNames) > 0 {
				if _, want := wantNames[rName]; !want {
					return true
				}
			}
			m, lErr := load()
			if lErr != nil || m == nil || m.Spec.HTTPReq == nil || m.Name == "" {
				return true
			}
			if !httpMockIsOutsideForBucket(rootDb, m) || !routeSameEndpoint(m) {
				return true
			}
			byteEq := true
			if len(wantNames) > 0 {
				var okCand bool
				byteEq, okCand = exactMatchesCandidate(m)
				if !okCand {
					return true
				}
			} else if strings.TrimSpace(m.Spec.HTTPReq.Body) != liveTrimmedStr {
				return true
			}
			if !arrMetaFits(m) || !arrPauseVisible(m, byteEq) {
				return true
			}
			inCurPause := false
			if preferCurPause {
				if rp, placed := integrations.RecordingPauseIndex(arrSched, m); !placed || rp == arrCurPause {
					inCurPause = true
				}
			}
			reusableExact := !integrations.OwnedByOpenTest(mockDb, m) && m.TestModeInfo.Consume == models.ConsumeReuse
			if !reusableExact {
				usedOrRes := integrations.IsRecordingUsed(mockDb, m) ||
					(isWrite && ((wClaims != nil && wClaims.isReserved(m.Name)) || (outClaims != nil && outClaims.isReserved(m.Name))))
				if usedOrRes {
					if !integrations.OwnedByOpenTest(mockDb, m) && (!isWrite || isReadOnlyOrLookupHTTPMock(m) || m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Consume == models.ConsumeCursorSaturate) {
						if inCurPause {
							spentCur = m
						}
						spentAny = m
					}
					return true
				}
				if isWrite && wClaims != nil {
					if preferCurPause && !inCurPause {
						if fallbackHit == nil {
							fallbackHit = m
						}
						return true
					}
					if !wClaims.tryReserve(m.Name) {
						if !integrations.OwnedByOpenTest(mockDb, m) && (!isWrite || isReadOnlyOrLookupHTTPMock(m) || m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Consume == models.ConsumeCursorSaturate) {
							if inCurPause {
								spentCur = m
							}
							spentAny = m
						}
						return true
					}
					exactPreRes = m.Name
				}
			} else if preferCurPause {
				if inCurPause {
					exactHit = m
					exactRepeatable = true
					return false
				}
				if fallbackHit == nil {
					fallbackHit = m
					fallbackRepeatable = true
				}
				return true
			} else {
				exactRepeatable = true
			}
			if preferCurPause && !inCurPause {
				if fallbackHit == nil {
					fallbackHit = m
					fallbackPreRes = exactPreRes
					fallbackRepeatable = exactRepeatable
				}
				return true
			}
			exactHit = m
			return false
		})
		if pErr != nil || !probed {
			return httpBucketFallback, nil, "", false
		}
		if exactHit != nil {
			if exactRepeatable {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{exactHit}, "", true
			}
			return httpBucketNarrowed, []*models.Mock{exactHit}, exactPreRes, true
		}
		if preferCurPause && spentCur != nil {
			return httpBucketNarrowedRepeatableRead, []*models.Mock{spentCur}, "", true
		}
		if fallbackHit != nil {
			if fallbackRepeatable {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{fallbackHit}, "", true
			}
			if isWrite && wClaims != nil && fallbackPreRes == "" {
				if !wClaims.tryReserve(fallbackHit.Name) {
					if spentAny != nil {
						return httpBucketNarrowedRepeatableRead, []*models.Mock{spentAny}, "", true
					}
					return httpBucketFallback, nil, "", false
				}
				fallbackPreRes = fallbackHit.Name
			}
			return httpBucketNarrowed, []*models.Mock{fallbackHit}, fallbackPreRes, true
		}
		if spentAny != nil {
			return httpBucketNarrowedRepeatableRead, []*models.Mock{spentAny}, "", true
		}
		return httpBucketFallback, nil, "", false
	}
	if !routeCached && (outsideTest || len(fallbackOwn) == 0) {
		if out, narrowed, preRes, ok := probeExactBodyDisk(nil); ok {
			return out, narrowed, preRes
		}
	}

	// Open-test mutating writes carrying outer entity UUIDs consult the shared
	// staging-scoped ShapeRefusalIndex before building the full array route
	// index or entering Step 6: recording-only facts are extracted ONCE per
	// recording under singleflight, waiting callers share that finished result,
	// and never-recorded IDs are refused via O(1) map lookups with 0 loads
	// after the initial pass (while preserving unused open-test own writes).
	if isMutatingWrite && !outsideTest && !routeCached && len(liveSum.uuids) > 0 &&
		!integrations.OwnRepeat(mockDb) && !integrations.OwnRepeat(rootDb) {
		type httpRefusalMetaKey struct {
			pii, piiFields, redaction, piiNoise, piiUnmasked string
		}
		type httpRefusalPerPlaceVal struct {
			rpm        *mocknoise.RequestPlaceMatcher
			perPlaceOK bool
		}
		perPlaceByMeta := make(map[httpRefusalMetaKey]httpRefusalPerPlaceVal, 4)
		lookupRefusalPerPlace := func(m *models.Mock) (*mocknoise.RequestPlaceMatcher, bool) {
			md := m.Spec.Metadata
			if len(m.Noise) == 0 && len(m.Spec.ReqBodyNoise) == 0 {
				if len(md) == 0 || (md[piiMetadataKey] == "" && md[piiFieldsMetadataKey] == "" &&
					md[redactionMetadataKey] == "" && md[piiNoiseMetadataKey] == "" && md[piiUnmaskedMetadataKey] == "") {
					return nil, true
				}
				onlyKnownKeployMeta := true
				for k := range md {
					if k != piiMetadataKey && k != piiFieldsMetadataKey && k != redactionMetadataKey &&
						k != piiNoiseMetadataKey && k != piiUnmaskedMetadataKey &&
						strings.HasPrefix(strings.ToLower(k), "keploy") {
						onlyKnownKeployMeta = false
						break
					}
				}
				if onlyKnownKeployMeta {
					mk := httpRefusalMetaKey{
						pii:         md[piiMetadataKey],
						piiFields:   md[piiFieldsMetadataKey],
						redaction:   md[redactionMetadataKey],
						piiNoise:    md[piiNoiseMetadataKey],
						piiUnmasked: md[piiUnmaskedMetadataKey],
					}
					if cached, ok := perPlaceByMeta[mk]; ok {
						return cached.rpm, cached.perPlaceOK
					}
					rpm, okPerPlace := computeHTTPMockCanIndexPerPlace(m, md)
					perPlaceByMeta[mk] = httpRefusalPerPlaceVal{rpm: rpm, perPlaceOK: okPerPlace}
					return rpm, okPerPlace
				}
			}
			return httpMockCanIndexPerPlace(m)
		}
		refShape := "h1arr-refuse:" + input.method + ":" + liveDest.key + ":" + liveDest.host + ":" + strconv.FormatBool(liveDest.container) + ":" + livePath
		refRes := integrations.LoadOrBuildShapeRefusalIndex(ctx, rootDb, integrations.ShapeRefusalConfig{
			Kind:   models.HTTP,
			Shape:  refShape,
			Stream: streamFn,
			Extract: func(m *models.Mock) integrations.ShapeRefusalRecordingFacts {
				if m == nil || m.Spec.HTTPReq == nil || m.Name == "" {
					return integrations.ShapeRefusalRecordingFacts{Skip: true}
				}
				recBodyStr := strings.TrimSpace(m.Spec.HTTPReq.Body)
				if !httpMockIsOutsideForBucket(rootDb, m) {
					recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr))
					if !okRec || len(recSum.uuids) == 0 {
						return integrations.ShapeRefusalRecordingFacts{Skip: true}
					}
					keys := make([]integrations.ShapeRefusalKey, 0, len(recSum.uuids))
					for k, uv := range recSum.uuids {
						if uv != "" {
							keys = append(keys, integrations.ShapeRefusalKey{Field: "pertest." + k, Value: uv})
						}
					}
					return integrations.ShapeRefusalRecordingFacts{Name: m.Name, Keys: keys}
				}
				var markedFields []string
				for k := range m.Spec.ReqBodyNoise {
					if norm, wild := canonicalizeHTTPArrayNoisePath(k); wild {
						markedFields = append(markedFields, "*")
					} else if norm != "" {
						markedFields = append(markedFields, "body."+norm)
					}
				}
				rpmRec, perPlaceRec := lookupRefusalPerPlace(m)
				isSpecial := len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Correlations) > 0 ||
					hasVariables(m) || !perPlaceRec
				if isSpecial {
					return integrations.ShapeRefusalRecordingFacts{
						Name:         m.Name,
						Undecided:    true,
						MarkedFields: markedFields,
					}
				}
				recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr))
				if !okRec {
					return integrations.ShapeRefusalRecordingFacts{
						Name:         m.Name,
						Undecided:    true,
						MarkedFields: markedFields,
					}
				}
				hasReqMask := rpmRec != nil && rpmRec.HasRequestMask()
				keys := make([]integrations.ShapeRefusalKey, 0, len(recSum.uuids))
				for k, uv := range recSum.uuids {
					if uv == "" {
						continue
					}
					if hasReqMask && rpmRec.IsPlaceMasked("body."+k, uv) {
						if norm, wild := canonicalizeHTTPArrayNoisePath("body." + k); wild {
							markedFields = append(markedFields, "*")
						} else if norm != "" {
							markedFields = append(markedFields, "body."+norm)
						}
						continue
					}
					keys = append(keys, integrations.ShapeRefusalKey{Field: "body." + k, Value: uv})
				}
				if hasReqMask {
					for k, uv := range recSum.listUUIDs {
						if uv != "" && rpmRec.IsPlaceMasked("body."+k, uv) {
							if norm, wild := canonicalizeHTTPArrayNoisePath("body." + k); wild {
								markedFields = append(markedFields, "*")
							} else if norm != "" {
								markedFields = append(markedFields, "body."+norm)
							}
						}
					}
					if len(keys) == 0 && (len(recSum.uuids) > 0 || httpArrayJSONHasAnyMaskedLeaf([]byte(recBodyStr), rpmRec)) {
						return integrations.ShapeRefusalRecordingFacts{
							Name:         m.Name,
							Undecided:    true,
							MarkedFields: markedFields,
						}
					}
				}
				echoesUUID := false
				if m.Spec.HTTPResp != nil && m.Spec.HTTPResp.Body != "" {
					for _, rv := range recSum.uuids {
						if rv != "" && strings.Contains(m.Spec.HTTPResp.Body, rv) {
							echoesUUID = true
							break
						}
					}
				}
				bare := !echoesUUID && isHTTPDataFreeWrite(input, m)
				return integrations.ShapeRefusalRecordingFacts{
					Name:         m.Name,
					BareReceipt:  bare,
					Keys:         keys,
					MarkedFields: markedFields,
				}
			},
		})
		if refRes.Err == nil && refRes.Status == integrations.ShapeRefusalBuildComplete && refRes.Index != nil {
			liveKeys := make([]integrations.ShapeRefusalKey, 0, len(liveSum.uuids))
			for k, uv := range liveSum.uuids {
				if uv != "" {
					liveKeys = append(liveKeys, integrations.ShapeRefusalKey{Field: "body." + k, Value: uv})
				}
			}
			var userMarked map[string]struct{}
			if len(userBodyNoise) > 0 {
				userMarked = make(map[string]struct{}, len(userBodyNoise))
				for k := range userBodyNoise {
					if norm, wild := canonicalizeHTTPArrayNoisePath(k); wild {
						userMarked["*"] = struct{}{}
					} else if norm != "" {
						userMarked["body."+norm] = struct{}{}
					}
				}
			}
			if q := refRes.Index.Query(liveKeys, true, userMarked); q.Outcome == integrations.ShapeRefusalDefinitelyNone {
				// Never steal an open test's own write for another closed test's UUID.
				closedOther := false
				for k, uv := range liveSum.uuids {
					if uv == "" {
						continue
					}
					if refRes.Index.HasKey(integrations.ShapeRefusalKey{Field: "pertest." + k, Value: uv}) {
						if ownIdx == nil || len(ownIdx.singleUUIDIdx.find(hashHTTPArrayBytes(uv))) == 0 {
							closedOther = true
							break
						}
					}
				}
				if closedOther {
					return httpBucketRefuse, nil, ""
				}
				if len(fallbackOwn) > 0 {
					if len(fallbackOwn) > httpShapeBucketWindow64 {
						return httpBucketFallback, nil, ""
					}
					for _, rm := range residentMocks {
						if rm != nil && !integrations.OwnedByOpenTest(mockDb, rm) && !httpMockIsOutsideForBucket(rootDb, rm) {
							return httpBucketFallback, nil, ""
						}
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
					} else {
						var unusedOwn []*models.Mock
						for _, pm := range fallbackOwn {
							if pm == nil || integrations.IsRecordingUsed(mockDb, pm) {
								continue
							}
							if pm.Name != "" && outClaims != nil && outClaims.isReserved(pm.Name) {
								continue
							}
							unusedOwn = append(unusedOwn, pm)
						}
						if len(unusedOwn) > 0 {
							return httpBucketNarrowed, unusedOwn, ""
						}
					}
				}
				return httpBucketRefuse, nil, ""
			}
		}
	}

	const maxIndexedArrayRecs = 65536
	buildRouteIdx := func(bctx context.Context) (*httpArrayRouteIndex, error) {
		httpArrayRouteIndexBuilds.Add(1)
		idx := &httpArrayRouteIndex{
			nameOff:                   make([]uint32, 1, 257),
			hasRecPause:               arrSched != nil,
			noUUIDByNonDyn:            make(map[[32]byte][]uint32, 16),
			unorderedCursor:           make(map[uint64]int, 32),
			exactPausePos:             make(map[httpArrayExactPauseKey]int, 8),
			otherTestUUIDOwners:       make(map[uint64][]string, 32),
			otherTestSingleUUIDOwners: make(map[uint64][]string, 32),
			otherTestNonDynOwners:     make(map[[32]byte][]string, 32),
			otherTestUnorderedOwners:  make(map[uint64][]string, 32),
			bareWriteByNonDyn:         make(map[[32]byte]*httpArrayBareWritePool, 4),
		}
		var nameSlabB strings.Builder
		nameSlabB.Grow(4096)
		respCount := 0
		firstRespSet := false
		allRespEqual := true
		firstRespCode := 0
		firstRespBody := ""
		anyRespEchoesUUID := false
		err := streamFn(bctx, func(m *models.Mock) bool {
			if m == nil || m.Spec.HTTPReq == nil || m.Name == "" {
				return true
			}
			recBodyStr := strings.TrimSpace(m.Spec.HTTPReq.Body)
			if !httpMockIsOutsideForBucket(rootDb, m) {
				// Track per-test ownership (UUID and non-UUID, ordered and
				// unordered list forms) so another closed/unstarted test's
				// recording never falls through to steal open fallbackOwn or
				// marked mocks.
				if recSum, okRec := summarizeHTTPArrayBody([]byte(recBodyStr)); okRec {
					if len(recSum.uuids) > 0 {
						uh := hashHTTPArrayUUIDSet(recSum.nonDynHash, recSum.uuids)
						idx.otherTestUUIDOwners[uh] = append(idx.otherTestUUIDOwners[uh], m.Name)
						idx.otherTestUnorderedOwners[recSum.unorderedHash] = append(idx.otherTestUnorderedOwners[recSum.unorderedHash], m.Name)
						for _, uv := range recSum.uuids {
							if uv != "" {
								hUV := hashHTTPArrayBytes(uv)
								idx.otherTestSingleUUIDOwners[hUV] = append(idx.otherTestSingleUUIDOwners[hUV], m.Name)
							}
						}
					} else {
						idx.otherTestNonDynOwners[recSum.nonDynHash] = append(idx.otherTestNonDynOwners[recSum.nonDynHash], m.Name)
					}
				}
				return true
			}
			if idx.numRecs() >= maxIndexedArrayRecs {
				idx.specialOverflow = true
				return false
			}
			rpmRec, perPlaceRec := httpMockCanIndexPerPlace(m)
			isSpecial := len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Correlations) > 0 ||
				hasVariables(m) || !perPlaceRec
			var recSum httpArrayBodySummary
			recSumReady := false
			recBodyHasMask := false
			var clearMaskedUUIDs map[string]string
			if !isSpecial && rpmRec != nil && rpmRec.HasRequestMask() && httpArrayJSONHasAnyMaskedLeaf([]byte(recBodyStr), rpmRec) {
				recBodyHasMask = true
				var okRec bool
				recSum, okRec = summarizeHTTPArrayBody([]byte(recBodyStr))
				recSumReady = okRec
				if !okRec {
					isSpecial = true
				} else {
					for k, uv := range recSum.uuids {
						if uv == "" {
							continue
						}
						if rpmRec.IsPlaceMasked("body."+k, uv) {
							norm, wild := canonicalizeHTTPArrayNoisePath("body." + k)
							if wild {
								idx.hasWildcardBodyMark = true
							} else if norm != "" {
								if idx.markedBodyPaths == nil {
									idx.markedBodyPaths = make(map[string]struct{}, 4)
								}
								idx.markedBodyPaths[norm] = struct{}{}
							}
							continue
						}
						if clearMaskedUUIDs == nil {
							clearMaskedUUIDs = make(map[string]string, len(recSum.uuids))
						}
						clearMaskedUUIDs[k] = uv
					}
					for k, uv := range recSum.listUUIDs {
						if uv != "" && rpmRec.IsPlaceMasked("body."+k, uv) {
							norm, wild := canonicalizeHTTPArrayNoisePath("body." + k)
							if wild {
								idx.hasWildcardBodyMark = true
							} else if norm != "" {
								if idx.markedBodyPaths == nil {
									idx.markedBodyPaths = make(map[string]struct{}, 4)
								}
								idx.markedBodyPaths[norm] = struct{}{}
							}
						}
					}
					if len(clearMaskedUUIDs) == 0 {
						isSpecial = true
					}
				}
			}
			if isSpecial {
				recordHTTPArraySpecialMarks(idx, m)
				// release rule: keep up to 256 marked recordings in
				// specialNames for direct per-call full compare (NO Step-6
				// scan); >256 triggers specialOverflow -> ONE shared batched
				// pass via RunShapeBucketBatchedFallback.
				if len(idx.specialNames) >= httpShapeBucketBigShapeThreshold {
					idx.specialOverflow = true
				} else {
					idx.specialNames = append(idx.specialNames, m.Name)
				}
				return true
			}
			recIdx := uint32(idx.numRecs())
			nameSlabB.WriteString(m.Name)
			idx.nameOff = append(idx.nameOff, uint32(nameSlabB.Len()))
			if idx.hasRecPause {
				rpVal := int16(-1)
				if rp, placed := integrations.RecordingPauseIndex(arrSched, m); placed && rp >= 0 && rp <= 32767 {
					rpVal = int16(rp)
				}
				idx.recPause = append(idx.recPause, rpVal)
			}
			if w := int(recIdx >> 6); w >= len(idx.reusableBits) {
				idx.reusableBits = append(idx.reusableBits, 0)
			}
			if m.TestModeInfo.Consume == models.ConsumeReuse {
				idx.reusableBits[recIdx>>6] |= 1 << (recIdx & 63)
			}
			idx.exactIdx.append(hashHTTPArrayBytes(recBodyStr), recIdx)

			if !recSumReady {
				var okRec bool
				recSum, okRec = summarizeHTTPArrayBody([]byte(recBodyStr))
				if !okRec {
					idx.specialOverflow = true
					return true
				}
			}
			if len(recSum.dates) == 0 {
				idx.hasAnyWithoutDate = true
			} else {
				for _, dv := range recSum.dates {
					if dv != "" {
						idx.knownDates = append(idx.knownDates, hashHTTPArrayBytes(dv))
					}
				}
			}
			if recBodyHasMask {
				idx.hasPerPlaceMasked = true
				for k, uv := range clearMaskedUUIDs {
					idx.knownNonSpecialUUIDs = append(idx.knownNonSpecialUUIDs, hashHTTPArrayBytes(uv))
					idx.clearOuterUUIDIdx.append(hashHTTPArrayFieldVal(k, uv), recIdx)
				}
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
						idx.hasAnyBareWrite = true
					}
				}
				return true
			}
			if len(recSum.uuids) > 0 {
				idx.uuidIdx.append(hashHTTPArrayUUIDSet(recSum.nonDynHash, recSum.uuids), recIdx)
				for _, uv := range recSum.uuids {
					if uv != "" {
						idx.knownNonSpecialUUIDs = append(idx.knownNonSpecialUUIDs, hashHTTPArrayBytes(uv))
					}
				}
			} else {
				idx.noUUIDByNonDyn[recSum.nonDynHash] = append(idx.noUUIDByNonDyn[recSum.nonDynHash], recIdx)
			}
			idx.unorderedIdx.append(recSum.unorderedHash, recIdx)
			idx.stableUnorderedIdx.append(recSum.stableUnorderedHash, recIdx)
			idx.nonListIdx.append(recSum.nonListHash, recIdx)
			if isMutatingWrite && m.Spec.HTTPResp != nil {
				respCount++
				rb := strings.TrimSpace(m.Spec.HTTPResp.Body)
				if !firstRespSet {
					firstRespSet = true
					firstRespCode = m.Spec.HTTPResp.StatusCode
					firstRespBody = rb
				} else if m.Spec.HTTPResp.StatusCode != firstRespCode || rb != firstRespBody {
					allRespEqual = false
				}
				if !anyRespEchoesUUID && rb != "" {
					for _, rv := range recSum.uuids {
						if rv != "" && strings.Contains(rb, rv) {
							anyRespEchoesUUID = true
							break
						}
					}
				}
			}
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
					idx.hasAnyBareWrite = true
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
		if isMutatingWrite && respCount >= 2 && allRespEqual && firstRespCode >= 200 && firstRespCode < 300 && !anyRespEchoesUUID && !idx.specialOverflow {
			idx.hasAnyBareWrite = true
		}
		idx.nameSlab = nameSlabB.String()
		idx.exactIdx.sort()
		idx.uuidIdx.sort()
		idx.clearOuterUUIDIdx.sort()
		idx.unorderedIdx.sort()
		idx.stableUnorderedIdx.sort()
		idx.nonListIdx.sort()
		dedupSortedU64 := func(s []uint64) []uint64 {
			if len(s) <= 1 {
				return s
			}
			sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
			w := 1
			for r := 1; r < len(s); r++ {
				if s[r] != s[w-1] {
					s[w] = s[r]
					w++
				}
			}
			return s[:w:w]
		}
		idx.knownNonSpecialUUIDs = dedupSortedU64(idx.knownNonSpecialUUIDs)
		idx.knownDates = dedupSortedU64(idx.knownDates)
		return idx, nil
	}

	var routeIdx *httpArrayRouteIndex
	if idxCache != nil {
		for {
			idxCache.mu.Lock()
			entry, exists := idxCache.entries[routeKey]
			if exists {
				httpArrayRouteIndexHits.Add(1)
				idxCache.mu.Unlock()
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
			httpArrayRouteIndexMisses.Add(1)
			idxCache.pruneEpochsLocked(routeKey.epoch)
			entry = &httpArrayRouteBuildEntry{done: make(chan struct{})}
			idxCache.entries[routeKey] = entry
			cacheEntriesNow := len(idxCache.entries)
			idxCache.mu.Unlock()

			built, bErr := func() (b *httpArrayRouteIndex, e error) {
				defer func() {
					entry.idx = b
					entry.err = e
					if e != nil || b == nil {
						idxCache.mu.Lock()
						if idxCache.entries[routeKey] == entry {
							delete(idxCache.entries, routeKey)
						}
						idxCache.mu.Unlock()
					}
					close(entry.done)
				}()
				// Detach singleflight index build from the leader's request ctx so a
				// cancelled leader never aborts or poisons waiting followers; the defer
				// above always cleans up idxCache.entries and closes entry.done on
				// error or panic.
				return buildRouteIdx(context.WithoutCancel(ctx))
			}()
			if ctx.Err() != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if bErr != nil || built == nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if h != nil && h.Logger != nil {
				h.Logger.Debug("http array route index built",
					zap.String("method", input.method),
					zap.String("path", livePath),
					zap.Uint64("epoch", routeKey.epoch),
					zap.Int("recs", built.numRecs()),
					zap.Int("cacheEntries", cacheEntriesNow),
					zap.Int64("builds", httpArrayRouteIndexBuilds.Load()),
					zap.Int64("hits", httpArrayRouteIndexHits.Load()),
					zap.Int64("misses", httpArrayRouteIndexMisses.Load()),
				)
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

	// Parity with loadHTTPShapeBucketIndex (idx.NumRecs <= 256): when there are
	// zero outside recordings on the route and either the open test's own index
	// is small (<=256) or carries noise-marked own mocks that require the full
	// matcher's literal-over-noise tie-breaking (e.g. overlapping per-test sets
	// with mixed body.id / body.text noise), return httpBucketFallback.
	ownCount := 0
	if ownIdx != nil {
		ownCount = len(ownIdx.ownMocks)
	}
	if !useGiant && routeIdx.numRecs() == 0 && len(routeIdx.specialNames) == 0 &&
		(ownCount <= 256 || (ownIdx != nil && len(ownIdx.specialIdxs) > 0 && ownCount <= 1024)) {
		return httpBucketFallback, nil, ""
	}

	// Step 1: exact match (byte-equal body + exact UUID set / non-UUID shape).
	// No 8-cap on byte-equal / exact hits (B4): Pass A skips spent recordings
	// by name in O(1) without hydrating to return the next unused recording;
	// Pass B walks spent candidates in reverse to repeat the last visible
	// session recording (B2 + B4 wrap past end), never refusing spent matches.
	var liveUUIDHash uint64
	var exactIdxs []uint32
	hasByteExactIdx := false
	exactSources := 0
	fromNoUUIDExact := false
	if hits := routeIdx.exactIdx.find(liveExactHash); len(hits) > 0 {
		hasByteExactIdx = true
		exactSources++
		exactIdxs = hits
	}
	if len(liveSum.uuids) > 0 {
		liveUUIDHash = hashHTTPArrayUUIDSet(liveSum.nonDynHash, liveSum.uuids)
		if hits := routeIdx.uuidIdx.find(liveUUIDHash); len(hits) > 0 {
			exactSources++
			if len(exactIdxs) == 0 {
				exactIdxs = hits
			} else {
				merged := make([]uint32, 0, len(exactIdxs)+len(hits))
				merged = append(merged, exactIdxs...)
				merged = append(merged, hits...)
				exactIdxs = merged
			}
		}
		if routeIdx.hasPerPlaceMasked {
			var bestClear []uint32
			for k, lv := range liveSum.uuids {
				if lv == "" {
					continue
				}
				if hits := routeIdx.clearOuterUUIDIdx.find(hashHTTPArrayFieldVal(k, lv)); len(hits) > 0 {
					if len(bestClear) == 0 || len(hits) < len(bestClear) {
						bestClear = hits
					}
				}
			}
			if len(bestClear) > 0 {
				exactSources++
				if len(exactIdxs) == 0 {
					exactIdxs = bestClear
				} else {
					merged := make([]uint32, 0, len(exactIdxs)+len(bestClear))
					merged = append(merged, exactIdxs...)
					merged = append(merged, bestClear...)
					exactIdxs = merged
				}
			}
		}
	} else if hits := routeIdx.noUUIDByNonDyn[liveSum.nonDynHash]; len(hits) > 0 {
		exactSources++
		if len(exactIdxs) == 0 {
			exactIdxs = hits
			fromNoUUIDExact = true
		} else {
			merged := make([]uint32, 0, len(exactIdxs)+len(hits))
			merged = append(merged, exactIdxs...)
			merged = append(merged, hits...)
			exactIdxs = merged
		}
	}

	perPlaceArrayFits := func(m *models.Mock, rpm *mocknoise.RequestPlaceMatcher, recBodyStr string) bool {
		if m == nil || rpm == nil {
			return false
		}
		recAt := recordedTimestampOf(m)
		judge := func(path, recVal, liveVal string) mocknoise.PlaceVerdict {
			bare := strings.TrimPrefix(path, "body.")
			if httpArrayFieldIsUnsafe(bare) {
				return mocknoise.PlaceDynamic
			}
			if httpBucketValueLooksLikeDate(recVal) && httpBucketValueLooksLikeDate(liveVal) {
				if isMutatingWrite {
					opts := baseDynOpts
					opts.RecordedAt = recAt
					if opts.Now.IsZero() {
						opts.Now = now
					}
					if opts.AppZone == nil {
						opts.AppZone = httpAppZoneOf(ctx)
					}
					fieldName := httpWriteAdmitFieldName(input, "body."+bare)
					opts.FieldName = fieldName
					if dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, recVal, liveVal, opts) {
						return mocknoise.PlaceDynamic
					}
					return mocknoise.PlaceDifferent
				}
				if now.IsZero() || recAt.IsZero() || sameClockDistanceAcrossZonesHTTP(recVal, recAt, liveVal, now) {
					return mocknoise.PlaceDynamic
				}
				return mocknoise.PlaceDifferent
			}
			if httpValuesMatchAfterStrippingSharedIDs(recVal, liveVal) {
				return mocknoise.PlaceDynamic
			}
			return mocknoise.PlaceDifferent
		}
		sum, okJ := rpm.WithClearJudge(judge).CompareJSONPlace("body", recBodyStr, liveTrimmedStr)
		return okJ && !sum.HasClearMismatch && sum.HasClearDecision
	}

	exactMatchesCandidate = func(m *models.Mock) (byteEqual bool, ok bool) {
		if m == nil || !arrMetaFits(m) {
			return false, false
		}
		recBodyStr := strings.TrimSpace(m.Spec.HTTPReq.Body)
		if recBodyStr == liveTrimmedStr {
			return true, true
		}
		if routeIdx.hasPerPlaceMasked {
			if rpmC, okC := httpMockCanIndexPerPlace(m); okC && rpmC != nil && rpmC.HasRequestMask() {
				if perPlaceArrayFits(m, rpmC, recBodyStr) {
					return false, true
				}
				return false, false
			}
		}
		recSum, okRec := summarizeHTTPArrayBodyCached(recBodyStr)
		if !okRec || recSum.nonDynHash != liveSum.nonDynHash ||
			len(recSum.uuids) != len(liveSum.uuids) || len(recSum.dates) != len(liveSum.dates) {
			return false, false
		}
		for k, lv := range liveSum.uuids {
			if rv, okU := recSum.uuids[k]; !okU || rv != lv {
				return false, false
			}
		}
		if isMutatingWrite {
			opts := baseDynOpts
			opts.RecordedAt = recordedTimestampOf(m)
			if opts.Now.IsZero() {
				opts.Now = now
			}
			if opts.AppZone == nil {
				opts.AppZone = httpAppZoneOf(ctx)
			}
			for k, lv := range liveSum.dates {
				rv := recSum.dates[k]
				if rv == lv {
					continue
				}
				fieldName := httpWriteAdmitFieldName(input, "body."+k)
				opts.FieldName = fieldName
				if !dynamicval.AdmitBareReceiptWriteDiffWithOptions(fieldName, rv, lv, opts) {
					return false, false
				}
			}
		}
		return false, true
	}

	hiddenByPause := false
	sawHydrateNil := false
	if len(exactIdxs) > 0 {
		preferCurPauseExact := !beforeFirst && !integrations.MockReplaySession(mockDb) && arrHasPause && arrSched != nil && arrCurPause > 0 && len(exactIdxs) > 1
		singleExactSlice := exactSources == 1
		tryExactPass := func(curPauseOnly bool) (httpShapeBucketOutcome, []*models.Mock, string, []uint32, bool) {
			var seenIdx map[uint32]struct{}
			if !singleExactSlice {
				seenIdx = make(map[uint32]struct{}, len(exactIdxs))
			}
			nExact := len(exactIdxs)
			startPos := 0
			if curPauseOnly && fromNoUUIDExact && routeIdx.hasRecPause && nExact > 16 {
				pk := httpArrayExactPauseKey{hash: liveSum.nonDynHash, pause: arrCurPause}
				routeIdx.unorderedMu.Lock()
				pos := routeIdx.exactPausePos[pk]
				if pos < 0 || pos >= nExact {
					pos = 0
				}
				for pos < nExact {
					ri := exactIdxs[pos]
					if rp := routeIdx.recPauseAt(ri); rp >= 0 && rp != arrCurPause {
						pos++
						continue
					}
					if !routeIdx.isReusable(ri) {
						nm := routeIdx.recName(ri)
						if nm != "" && (integrations.IsRecordingUsed(mockDb, &models.Mock{Name: nm}) ||
							(isWrite && ((wClaims != nil && wClaims.isReserved(nm)) || (outClaims != nil && outClaims.isReserved(nm))))) {
							pos++
							continue
						}
					}
					break
				}
				if pos < nExact {
					startPos = pos
					if routeIdx.isReusable(exactIdxs[pos]) {
						routeIdx.exactPausePos[pk] = pos
					} else {
						routeIdx.exactPausePos[pk] = pos + 1
					}
				} else {
					routeIdx.exactPausePos[pk] = 0
				}
				routeIdx.unorderedMu.Unlock()
			}
			var spentIdxs []uint32
			for step := 0; step < nExact; step++ {
				pos := startPos + step
				if pos >= nExact {
					pos -= nExact
				}
				rIdx := exactIdxs[pos]
				if seenIdx != nil {
					if _, dup := seenIdx[rIdx]; dup {
						continue
					}
					seenIdx[rIdx] = struct{}{}
				}
				if curPauseOnly && routeIdx.hasRecPause {
					if rp := routeIdx.recPauseAt(rIdx); rp >= 0 && rp != arrCurPause {
						continue
					}
				}
				if !curPauseOnly && !hasByteExactIdx && arrHasPause && arrCurPause >= 0 && routeIdx.hasRecPause {
					if rp := routeIdx.recPauseAt(rIdx); rp > arrCurPause {
						hiddenByPause = true
						continue
					}
				}
				name := routeIdx.recName(rIdx)
				if name == "" {
					continue
				}
				isReusableRec := routeIdx.isReusable(rIdx)
				if !isReusableRec {
					usedOrReserved := integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name}) ||
						(isWrite && ((wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name))))
					if usedOrReserved {
						spentIdxs = append(spentIdxs, rIdx)
						continue
					}
				}
				m, hErr := hydrateOne(name)
				if hErr != nil {
					httpShapeBucketSlowPathCount.Add(1)
					return httpBucketFallback, nil, "", nil, true
				}
				if m == nil {
					sawHydrateNil = true
					continue
				}
				byteEqual, okCand := exactMatchesCandidate(m)
				if !okCand {
					continue
				}
				if !arrPauseVisible(m, byteEqual) {
					hiddenByPause = true
					continue
				}
				if curPauseOnly {
					if rp, placed := integrations.RecordingPauseIndex(arrSched, m); placed && rp != arrCurPause {
						continue
					}
				}
				if isWrite {
					reusableExact := !integrations.OwnedByOpenTest(mockDb, m) &&
						(m.TestModeInfo.Consume == models.ConsumeReuse || (isReadLookup && !preferCurPauseExact && !integrations.OwnRepeat(mockDb)))
					if !reusableExact {
						if wClaims != nil && !wClaims.tryReserve(name) {
							spentIdxs = append(spentIdxs, rIdx)
							continue
						}
						if !integrations.OwnedByOpenTest(mockDb, m) && isReadLookup && !integrations.OwnRepeat(mockDb) {
							return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, name, nil, true
						}
						return httpBucketNarrowed, []*models.Mock{m}, name, nil, true
					}
					return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, "", nil, true
				}
				if !integrations.OwnedByOpenTest(mockDb, m) &&
					(m.TestModeInfo.Consume == models.ConsumeReuse ||
						m.TestModeInfo.Consume == models.ConsumeCursorSaturate ||
						m.TestModeInfo.Lifetime == models.LifetimeSession ||
						!integrations.OwnRepeat(mockDb)) {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, "", nil, true
				}
				return httpBucketNarrowed, []*models.Mock{m}, "", nil, true
			}
			if startPos > 0 && len(spentIdxs) > 1 {
				sort.Slice(spentIdxs, func(i, j int) bool { return spentIdxs[i] < spentIdxs[j] })
			}
			return httpBucketFallback, nil, "", spentIdxs, false
		}
		var spentIdxs []uint32
		if preferCurPauseExact {
			if out, narrowed, preRes, curSpent, decided := tryExactPass(true); decided {
				return out, narrowed, preRes
			} else if len(curSpent) > 0 && (!isWrite || isReadOnlyOrLookupHTTPInput(input) || !routeIdx.hasAnyBareWrite) {
				// Within-pause saturation: if pause curPause already had spent
				// recordings for this exact read, repeat the last pause-curPause
				// recording before falling back to earlier pauses.
				for i := len(curSpent) - 1; i >= 0 && i >= len(curSpent)-httpShapeBucketWindow64; i-- {
					name := routeIdx.recName(curSpent[i])
					if name == "" {
						continue
					}
					m, hErr := hydrateOne(name)
					if hErr != nil {
						httpShapeBucketSlowPathCount.Add(1)
						return httpBucketFallback, nil, ""
					}
					byteEqual, okCand := exactMatchesCandidate(m)
					if !okCand || !arrPauseVisible(m, byteEqual) {
						continue
					}
					if rp, placed := integrations.RecordingPauseIndex(arrSched, m); !placed || rp == arrCurPause {
						if !integrations.OwnedByOpenTest(mockDb, m) && (!isWrite || isReadOnlyOrLookupHTTPInput(input) || m.TestModeInfo.Lifetime == models.LifetimeSession || m.TestModeInfo.Consume == models.ConsumeCursorSaturate) {
							return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, ""
						}
					}
				}
			}
		}
		if out, narrowed, preRes, allSpent, decided := tryExactPass(false); decided {
			return out, narrowed, preRes
		} else {
			spentIdxs = allSpent
		}
		// Pass B (B2 + B4 wrap past end): all exact recordings were already
		// used. Walk spentIdxs in reverse (last recorded first) so a session
		// recording repeats like baseline instead of falsely refusing.
		looksB := 0
		for i := len(spentIdxs) - 1; i >= 0 && looksB < httpShapeBucketWindow64; i-- {
			name := routeIdx.recName(spentIdxs[i])
			if name == "" {
				continue
			}
			looksB++
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m == nil {
				sawHydrateNil = true
				continue
			}
			byteEqual, okCand := exactMatchesCandidate(m)
			if !okCand {
				continue
			}
			if !arrPauseVisible(m, byteEqual) {
				hiddenByPause = true
				continue
			}
			if (!integrations.OwnedByOpenTest(mockDb, m) && (isReadLookup || m.TestModeInfo.Lifetime == models.LifetimeSession)) ||
				(integrations.OwnedByOpenTest(mockDb, m) && isReadLookup && !integrations.OwnRepeat(mockDb)) {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, ""
			}
			// Non-session spent exact match: let the shared pass / full matcher
			// decide (no array-index refusal).
			break
		}
		// Exact byte-equal read or lookup POST recorded in a later pause
		// (outside ExactPoolWindow's active open-test view so hydrateOne(mockDb)
		// returned nil): hydrate ONLY the exact matched name(s) directly from
		// rootDb (zero disk decode for non-matching names) so byte-equal reads
		// across pauses 1..9 are served with a test open, while moved-date
		// later-pause searches refuse immediately.
		if (!isWrite || isReadOnlyOrLookupHTTPInput(input)) && hasByteExactIdx {
			wantNames := make(map[string]struct{}, min(len(exactIdxs), 16))
			for _, rIdx := range exactIdxs {
				if nm := routeIdx.recName(rIdx); nm != "" {
					wantNames[nm] = struct{}{}
				}
			}
			if len(wantNames) > 0 {
				if out, narrowed, preRes, ok := probeExactBodyDisk(wantNames); ok {
					return out, narrowed, preRes
				}
			}
		}
		if !outsideTest && len(liveSum.uuids) > 0 && !hasByteExactIdx && len(exactIdxs) > 0 && (hiddenByPause || sawHydrateNil) {
			if (!routeIdx.hasPerPlaceMasked && !liveSum.nonListAllSafeStatic) || liveSum.hasDatedKey {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			return httpBucketRefuse, nil, ""
		}
		if outsideTest && len(liveSum.uuids) > 0 && (!beforeFirst || isHTTPLockRenewalCall(input)) {
			if (!routeIdx.hasPerPlaceMasked && !liveSum.nonListAllSafeStatic) || liveSum.hasDatedKey {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			return httpBucketRefuse, nil, ""
		}
	}

	// Step 1.5: same JSON list items in another order are handed strictly to
	// the full matcher (never served directly and never refused by the ordered
	// shortcut). Bounded to httpShapeBucketWindow64 hydrations even when >64
	// copies share the unordered hash, advancing a per-hash cursor past
	// permanently spent non-reusable writes in O(1) and picking distinct
	// unreserved copies across concurrent POST callers.
	if hits := routeIdx.unorderedIdx.find(liveSum.unorderedHash); len(hits) > 0 {
		startPos := 0
		if isMutatingWrite && len(hits) > httpShapeBucketWindow64 {
			routeIdx.unorderedMu.Lock()
			startPos = routeIdx.unorderedCursor[liveSum.unorderedHash]
			routeIdx.unorderedMu.Unlock()
		}
		advanceTo := startPos
		sawUnspent := false
		looks := 0
		reordered := make([]*models.Mock, 0, min(len(hits), httpShapeBucketWindow64))
		seenReusableBody := make(map[uint64]struct{}, 8)
		var spentReordered []uint32
		for i := startPos; i < len(hits) && looks < httpShapeBucketWindow64; i++ {
			rIdx := hits[i]
			name := routeIdx.recName(rIdx)
			if name == "" {
				continue
			}
			isReusableRec := routeIdx.isReusable(rIdx)
			if isMutatingWrite && !isReusableRec {
				if integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name}) {
					if !sawUnspent {
						advanceTo = i + 1
					}
					spentReordered = append(spentReordered, rIdx)
					continue
				}
				if (wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name)) {
					sawUnspent = true
					spentReordered = append(spentReordered, rIdx)
					continue
				}
			}
			sawUnspent = true
			looks++
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m == nil {
				continue
			}
			if (len(liveSum.uuids) > 0 || len(liveSum.dates) > 0) && !arrPauseVisible(m, false) {
				hiddenByPause = true
				continue
			}
			if !arrMetaFits(m) {
				continue
			}
			if isMutatingWrite && (len(hits) == 1 || len(hits) > httpShapeBucketWindow64) {
				if isReusableRec && !integrations.OwnedByOpenTest(mockDb, m) {
					return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, ""
				}
				if wClaims != nil && !wClaims.tryReserve(name) {
					spentReordered = append(spentReordered, rIdx)
					looks--
					continue
				}
				return httpBucketNarrowed, []*models.Mock{m}, name
			}
			if isReadLookup {
				bh := hashHTTPArrayBytes(strings.TrimSpace(m.Spec.HTTPReq.Body))
				if _, dup := seenReusableBody[bh]; dup && len(hits) > httpShapeBucketWindow64 {
					break
				}
				seenReusableBody[bh] = struct{}{}
			}
			reordered = append(reordered, m)
		}
		if isMutatingWrite && advanceTo > startPos && len(hits) > httpShapeBucketWindow64 {
			routeIdx.unorderedMu.Lock()
			if advanceTo > routeIdx.unorderedCursor[liveSum.unorderedHash] {
				routeIdx.unorderedCursor[liveSum.unorderedHash] = advanceTo
			}
			routeIdx.unorderedMu.Unlock()
		}
		if len(reordered) > 0 {
			if (isReadLookup && !integrations.OwnRepeat(mockDb)) ||
				(len(reordered) == 1 && !integrations.OwnedByOpenTest(mockDb, reordered[0]) && reordered[0].TestModeInfo.Consume == models.ConsumeReuse) {
				return httpBucketNarrowedRepeatableRead, reordered, ""
			}
			return httpBucketNarrowed, reordered, ""
		}
		// B2 parity on reordered session writes: if all visible copies were
		// already spent, hand the last visible session copy to match.go.
		for i := len(spentReordered) - 1; i >= 0 && i >= len(spentReordered)-8; i-- {
			name := routeIdx.recName(spentReordered[i])
			if name == "" {
				continue
			}
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m != nil && arrMetaFits(m) && ((len(liveSum.uuids) == 0 && len(liveSum.dates) == 0) || arrPauseVisible(m, false)) &&
				!integrations.OwnedByOpenTest(mockDb, m) && m.TestModeInfo.Lifetime == models.LifetimeSession {
				return httpBucketNarrowedRepeatableRead, []*models.Mock{m}, ""
			}
		}
	}

	// Step 2: detect closed/unstarted other-test ownership (UUID and non-UUID,
	// ordered and unordered list forms) so it never steals open fallbackOwn or
	// marked mocks.
	closedOtherTestUUID := false
	var openNames map[string]struct{}
	if ownIdx != nil {
		openNames = ownIdx.ownNames
	}
	if len(liveSum.uuids) > 0 {
		for _, owner := range routeIdx.otherTestUUIDOwners[liveUUIDHash] {
			if _, isOpen := openNames[owner]; !isOpen {
				closedOtherTestUUID = true
				break
			}
		}
		if !closedOtherTestUUID {
			for _, owner := range routeIdx.otherTestUnorderedOwners[liveSum.unorderedHash] {
				if _, isOpen := openNames[owner]; !isOpen {
					closedOtherTestUUID = true
					break
				}
			}
		}
	} else if len(routeIdx.noUUIDByNonDyn[liveSum.nonDynHash]) == 0 {
		// Only treat a non-UUID shape as closed-other-test-exclusive when no
		// outside recording shares this nonDynHash AND the open test itself
		// does not own it (including marked own mocks such as opening-hours
		// body.updated_at).
		openOwnsNonDyn := ownIdx != nil && len(ownIdx.specialIdxs) > 0
		hasOtherOwner := false
		for _, owner := range routeIdx.otherTestNonDynOwners[liveSum.nonDynHash] {
			if _, isOpen := openNames[owner]; isOpen {
				openOwnsNonDyn = true
				break
			}
			hasOtherOwner = true
		}
		if hasOtherOwner && !openOwnsNonDyn {
			closedOtherTestUUID = true
		}
	}
	// If another non-special outside recording of this exact non-UUID shape
	// already existed in exactIdxs (e.g. a later pause with a moved date), a
	// marked row must step aside rather than stealing that call's answer.
	if !closedOtherTestUUID && len(liveSum.uuids) == 0 && len(exactIdxs) > 0 {
		hiddenByPause = true
	}

	// Compute UUID-recorded-elsewhere and marked-recording visibility BEFORE
	// Steps 3/4.5/5 so Step 4.5 never starves Step 5 specialNames (B1c).
	// Exclude UUIDs owned exclusively by the open test's own recordings so
	// open-test special/ReqBodyNoise rows are still served by Step 3.
	uuidRecordedElsewhere := func(uv string) bool {
		if routeIdx.hasKnownNonSpecialUUID(uv) {
			return true
		}
		if owners := routeIdx.otherTestSingleUUIDOwners[hashHTTPArrayBytes(uv)]; len(owners) > 0 {
			for _, owner := range owners {
				if _, isOpen := openNames[owner]; !isOpen {
					return true
				}
			}
		}
		return false
	}
	liveUUIDRecordedElsewhere := false
	anyLiveUUIDNew := false
	if len(liveSum.uuids) > 0 {
		for _, uv := range liveSum.uuids {
			if uv == "" {
				continue
			}
			if uuidRecordedElsewhere(uv) {
				liveUUIDRecordedElsewhere = true
			} else {
				anyLiveUUIDNew = true
			}
		}
	}
	anyLiveListUUIDNew := false
	if len(liveSum.listUUIDs) > 0 {
		for _, uv := range liveSum.listUUIDs {
			if uv == "" {
				continue
			}
			if !uuidRecordedElsewhere(uv) {
				anyLiveListUUIDNew = true
				break
			}
		}
	}
	if hiddenByPause || closedOtherTestUUID || (liveUUIDRecordedElsewhere && !anyLiveUUIDNew && len(exactIdxs) > 0) {
		return httpBucketRefuse, nil, ""
	}

	specInInit := false
	var specIn req
	var specNoise strictNoise
	var liveArrJSON *mocknoise.JSONBody
	liveArrJSONInit := false
	markedArrFits := func(m *models.Mock, allowOwnFallbackSkip bool) bool {
		hasPII, hasReqNoise := httpMockMaskFlags(m)
		if len(userBodyNoise) == 0 && !hasPII && !hasReqNoise && liveSum.nonListAllSafeStatic && !liveSum.hasDatedKey &&
			httpReqBodyNoiseAllUnsafeForNonList(m.Spec.ReqBodyNoise) {
			if recSum, okRec := summarizeHTTPArrayBodyCached(strings.TrimSpace(m.Spec.HTTPReq.Body)); okRec &&
				recSum.nonListAllSafeStatic && !recSum.hasDatedKey && recSum.nonListHash != liveSum.nonListHash {
				return false
			}
		}
		if !specInInit {
			specInInit = true
			specIn = *input
			specIn.headerValueOnly = strictValueOnlyHeaderSet()
			specNoise = h.newStrictNoiseFor(ctx, &specIn, strictHeaderNoiseFrom(headerNoise), nil, nil).withSources(mockDb)
		}
		if strictFitsMock(ctx, &specIn, liveDest, m, specNoise) {
			return true
		}
		// When an open test still has unspent own recordings on this shape,
		// defer moved-day outside marked rows until own rows are exhausted
		// (data-bearing writes remain gated on own rows).
		if allowOwnFallbackSkip && !outsideTest && len(fallbackOwn) > 0 && isWrite && len(liveSum.dates) > 0 {
			return false
		}
		// Allow clock-moved date fields (e.g. "before": "2026-12-28" ->
		// "2026-12-29") and outer ephemeral non-entity fields (request_id,
		// correlation_id, trace_id, nonce) alongside ReqBodyNoise marks on
		// IDs so marked app-start / pause reads still answer new IDs.
		if len(input.body) == 0 {
			return false
		}
		if !liveArrJSONInit {
			liveArrJSONInit = true
			liveArrJSON = mocknoise.NewJSONBody(input.body)
		}
		if liveArrJSON == nil {
			return false
		}
		recBody := recordedBody(m.Spec.HTTPReq)
		if len(recBody) == 0 {
			return false
		}
		recJSON := mocknoise.NewJSONBody(recBody)
		drift := mocknoise.SameCallDrift(httpNoiseAdapter{}, m, recJSON, true, liveArrJSON, nil)
		if len(drift) == 0 {
			return true
		}
		var recSum httpArrayBodySummary
		recSumOK := false
		recAt := recordedTimestampOf(m)
		liveNow := integrations.AppClockNow(mockDb, time.Now())
		var recDoc, liveDoc any
		decodedDocs := false
		for field := range drift {
			bare := strings.TrimPrefix(field, "body.")
			if httpArrayFieldIsUnsafe(bare) || httpMockNoiseCoversField(m.Noise, field) {
				continue
			}
			liveVal, isDate := liveSum.dates[bare]
			var recVal string
			if isDate {
				if !recSumOK {
					var okS bool
					recSum, okS = summarizeHTTPArrayBodyCached(string(recBody))
					if !okS {
						return false
					}
					recSumOK = true
				}
				recVal = recSum.dates[bare]
				if recVal == "" {
					return false
				}
			} else {
				if !decodedDocs {
					var okR, okL bool
					recDoc, okR = recJSON.Decoded()
					liveDoc, okL = liveArrJSON.Decoded()
					if !okR || !okL {
						return false
					}
					decodedDocs = true
				}
				if !httpJSONPathDiffsAreMovedDates(recDoc, liveDoc, bare, recAt, liveNow) {
					return false
				}
				continue
			}
			if !liveNow.IsZero() && !recAt.IsZero() && !sameClockDistanceAcrossZonesHTTP(recVal, recAt, liveVal, liveNow) {
				return false
			}
		}
		return true
	}

	// Step 3: open test's own recordings win before outside bare writes or
	// marked mocks (skipped for closed other-test UUIDs and after Step 1
	// exact/recorded-UUID outside matches). First check O(1) indexed
	// stableUnorderedIdx / nonListIdx on ownIdx (handling 300+ own Class-n
	// list rows in <1ms!), then fall back to remaining unused own rows
	// (Case-2 open test with 5 own rows) or prepend unrelated own rows ahead
	// of outside matches (combined = own + outside, B3b).
	openOwnExhausted := false
	if !outsideTest && ownIdx != nil && len(ownIdx.ownMocks) > 0 {
		if tryReturnOwn != nil {
			tryOwnWithCase2 := func(hits []uint32, includeSpecials bool, allowRepeatable bool) (httpShapeBucketOutcome, []*models.Mock, string, bool) {
				if len(hits) == 0 {
					return httpBucketFallback, nil, "", false
				}
				if anyLiveUUIDNew && wClaims != nil {
					// Open-test burst (new UUID, with or without moved date,
					// read or write): atomically reserve one unused own row so
					// 200 concurrent callers claim the N own rows once each
					// without duplicating own-0 or fighting in match.go.
					for _, idx := range hits {
						pm := ownIdx.ownMocks[idx]
						if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) || !ownMockAvail(pm) {
							continue
						}
						if wClaims.tryReserve(pm.Name) {
							return httpBucketNarrowed, []*models.Mock{pm}, pm.Name, true
						}
					}
					openOwnExhausted = true
					return httpBucketFallback, nil, "", false
				}
				if anyLiveUUIDNew {
					var unused []*models.Mock
					for _, idx := range hits {
						pm := ownIdx.ownMocks[idx]
						if pm == nil || integrations.IsRecordingUsed(mockDb, pm) || !ownMockAvail(pm) {
							continue
						}
						if pm.Name != "" && ((wClaims != nil && wClaims.isReserved(pm.Name)) || (outClaims != nil && outClaims.isReserved(pm.Name))) {
							continue
						}
						unused = append(unused, pm)
						if len(unused) > httpShapeBucketWindow64 {
							return httpBucketFallback, nil, "", false
						}
					}
					if len(unused) > 0 {
						return httpBucketNarrowed, unused, "", true
					}
					openOwnExhausted = true
					return httpBucketFallback, nil, "", false
				}
				return tryReturnOwn(hits, false, includeSpecials, allowRepeatable)
			}
			// Step 3a: direct own-UUID match. When the live call carries a
			// customer/entity UUID recorded on one or more of the open test's
			// own recordings (e.g. a matching customer alongside a new list
			// request_id or a per-place masked email), match ONLY those own
			// recordings - even if the same customer UUID also appears in an
			// outside recording - and never fall through to steal a sibling
			// customer's own recording once that customer's own recordings are
			// exhausted.
			if ownIdx.hasPerPlaceMasked && len(liveSum.uuids) > 0 {
				var bestOwnClear []uint32
				for k, lv := range liveSum.uuids {
					if lv == "" {
						continue
					}
					if hits := ownIdx.clearOuterUUIDIdx.find(hashHTTPArrayFieldVal(k, lv)); len(hits) > 0 {
						if len(bestOwnClear) == 0 || len(hits) < len(bestOwnClear) {
							bestOwnClear = hits
						}
					}
				}
				if len(bestOwnClear) > 0 {
					var fitOwnClear []uint32
					for _, idx := range bestOwnClear {
						pm := ownIdx.ownMocks[idx]
						if pm == nil || pm.Spec.HTTPReq == nil || !ownMockAvail(pm) {
							continue
						}
						if rpmO, okO := httpMockCanIndexPerPlace(pm); okO && rpmO != nil && rpmO.HasRequestMask() {
							if perPlaceArrayFits(pm, rpmO, strings.TrimSpace(string(recordedBody(pm.Spec.HTTPReq)))) {
								fitOwnClear = append(fitOwnClear, idx)
							}
						}
					}
					if len(fitOwnClear) > 0 {
						if out, narrowed, preRes, decided := tryOwnWithCase2(fitOwnClear, false, !anyLiveUUIDNew); decided {
							return out, narrowed, preRes
						}
						openOwnExhausted = true
					}
				}
			}
			if !openOwnExhausted && len(liveSum.uuids) > 0 {
				var ownUUIDHits []uint32
				var seenOwnUUID map[uint32]struct{}
				for _, uv := range liveSum.uuids {
					if uv == "" {
						continue
					}
					for _, idx := range ownIdx.singleUUIDIdx.find(hashHTTPArrayBytes(uv)) {
						if seenOwnUUID == nil {
							seenOwnUUID = make(map[uint32]struct{}, 4)
						}
						if _, dup := seenOwnUUID[idx]; dup {
							continue
						}
						seenOwnUUID[idx] = struct{}{}
						ownUUIDHits = append(ownUUIDHits, idx)
					}
				}
				if len(ownUUIDHits) > 1 {
					sort.Slice(ownUUIDHits, func(i, j int) bool { return ownUUIDHits[i] < ownUUIDHits[j] })
					if stableHits := ownIdx.stableUnorderedIdx.find(liveSum.stableUnorderedHash); len(stableHits) > 0 {
						stableSet := make(map[uint32]struct{}, len(stableHits))
						for _, idx := range stableHits {
							stableSet[idx] = struct{}{}
						}
						var narrowedHits []uint32
						for _, idx := range ownUUIDHits {
							if _, ok := stableSet[idx]; ok {
								narrowedHits = append(narrowedHits, idx)
							}
						}
						if len(narrowedHits) > 0 {
							ownUUIDHits = narrowedHits
						}
					}
				}
				if len(ownUUIDHits) > 0 {
					if out, narrowed, preRes, decided := tryOwnWithCase2(ownUUIDHits, false, false); decided {
						return out, narrowed, preRes
					}
					openOwnExhausted = true
				} else if len(ownIdx.specialIdxs) > 0 {
					var ownSpecUUIDHits []uint32
					var seenSpecUUID map[uint32]struct{}
					for _, uv := range liveSum.uuids {
						if uv == "" {
							continue
						}
						for _, idx := range ownIdx.specialUUIDIdx.find(hashHTTPArrayBytes(uv)) {
							if seenSpecUUID == nil {
								seenSpecUUID = make(map[uint32]struct{}, 4)
							}
							if _, dup := seenSpecUUID[idx]; dup {
								continue
							}
							seenSpecUUID[idx] = struct{}{}
							ownSpecUUIDHits = append(ownSpecUUIDHits, idx)
						}
					}
					if len(ownSpecUUIDHits) > 1 {
						sort.Slice(ownSpecUUIDHits, func(i, j int) bool { return ownSpecUUIDHits[i] < ownSpecUUIDHits[j] })
					}
					var fitOwnUUIDSpecials []uint32
					for _, idx := range ownSpecUUIDHits {
						pm := ownIdx.ownMocks[idx]
						if pm == nil || !ownMockAvail(pm) {
							continue
						}
						hasPII, hasReqNoise := httpMockMaskFlags(pm)
						if (len(pm.Spec.ReqBodyNoise) > 0 || hasReqNoise || hasPII) &&
							len(pm.Spec.Correlations) == 0 && !hasVariables(pm) {
							if !markedArrFits(pm, false) {
								continue
							}
						}
						fitOwnUUIDSpecials = append(fitOwnUUIDSpecials, idx)
					}
					if len(fitOwnUUIDSpecials) > 0 {
						if out, narrowed, preRes, decided := tryOwnWithCase2(fitOwnUUIDSpecials, false, !anyLiveUUIDNew); decided {
							return out, narrowed, preRes
						}
						openOwnExhausted = true
					}
				}
			}

			if !openOwnExhausted && !liveUUIDRecordedElsewhere {
				if out, narrowed, preRes, decided := tryOwnWithCase2(ownIdx.stableUnorderedIdx.find(liveSum.stableUnorderedHash), true, false); decided {
					return out, narrowed, preRes
				}
				if !openOwnExhausted {
					if out, narrowed, preRes, decided := tryOwnWithCase2(ownIdx.nonListIdx.find(liveSum.nonListHash), true, false); decided {
						return out, narrowed, preRes
					}
				}
				if !openOwnExhausted && len(ownIdx.specialIdxs) > 0 {
					var fitSpecials []uint32
					for _, idx := range ownIdx.specialIdxs {
						pm := ownIdx.ownMocks[idx]
						if pm == nil || !ownMockAvail(pm) {
							continue
						}
						hasPII, hasReqNoise := httpMockMaskFlags(pm)
						if (len(pm.Spec.ReqBodyNoise) > 0 || hasReqNoise || hasPII) &&
							len(pm.Spec.Correlations) == 0 && !hasVariables(pm) {
							if !markedArrFits(pm, false) {
								continue
							}
						}
						fitSpecials = append(fitSpecials, idx)
					}
					if len(fitSpecials) > 1 {
						var exactNonList []uint32
						for _, idx := range fitSpecials {
							pm := ownIdx.ownMocks[idx]
							if pm != nil && pm.Spec.HTTPReq != nil {
								if ps, okS := summarizeHTTPArrayBodyCached(strings.TrimSpace(pm.Spec.HTTPReq.Body)); okS && ps.nonListHash == liveSum.nonListHash {
									exactNonList = append(exactNonList, idx)
								}
							}
						}
						if len(exactNonList) > 0 {
							fitSpecials = exactNonList
						} else if anyLiveUUIDNew && len(fitSpecials) > httpShapeBucketWindow64 {
							return httpBucketFallback, nil, ""
						}
					}
					if len(fitSpecials) > 0 {
						if out, narrowed, preRes, decided := tryOwnWithCase2(fitSpecials, false, !anyLiveUUIDNew); decided {
							return out, narrowed, preRes
						}
					}
				}
			}
		}
		if !openOwnExhausted && !liveUUIDRecordedElsewhere {
			if len(fallbackOwn) == 0 {
				openOwnExhausted = true
			} else if len(fallbackOwn) <= httpShapeBucketWindow64 {
				hasOtherPerTest := false
				for _, rm := range residentMocks {
					if rm != nil && !integrations.OwnedByOpenTest(mockDb, rm) && !httpMockIsOutsideForBucket(rootDb, rm) {
						hasOtherPerTest = true
						break
					}
				}
				// Check if any outside nonListHash matches; if NOT, own rows are
				// the sole candidates (Case 2 open test: claim an own row directly
				// so 200 concurrent callers cleanly claim the 5 own rows), unless
				// overlapping non-own per-test mocks exist in residentMocks.
				outsideHasNonList := len(routeIdx.nonListIdx.find(liveSum.nonListHash)) > 0
				if !outsideHasNonList && !hasOtherPerTest {
					if wClaims != nil {
						for _, pm := range fallbackOwn {
							if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) {
								continue
							}
							if wClaims.tryReserve(pm.Name) {
								return httpBucketNarrowed, []*models.Mock{pm}, pm.Name
							}
						}
						openOwnExhausted = true
					} else {
						return httpBucketNarrowed, fallbackOwn, ""
					}
				}
			}
		}
	}

	// Guard OwnRepeat ONLY after open-test own-row narrowing misses (so open
	// tests with 300 own list rows never run O(N) OwnRepeat->strictFitsAndNear
	// on every call while still hiding outside background mocks on own repeats).
	if !outsideTest && !openOwnExhausted && (integrations.OwnRepeat(mockDb) || integrations.OwnRepeat(rootDb)) {
		return httpBucketFallback, nil, ""
	}

	// Allow matching outside Pause-1 marked recordings even when an open test
	// has own rows on this route: loadSpecialMocks and Step 6 already verify
	// ReqBodyNoise-only candidates via strictFitsMock and RefusesAnswer so
	// closed-test and non-matching marked rows never leak into open tests.
	excludeMarked := hiddenByPause || closedOtherTestUUID || liveUUIDRecordedElsewhere

	prependFallbackOwn := func(cands []*models.Mock) []*models.Mock {
		if outsideTest || len(fallbackOwn) == 0 || len(fallbackOwn) > httpShapeBucketWindow64 {
			return cands
		}
		out := make([]*models.Mock, 0, len(fallbackOwn)+len(cands))
		out = append(out, fallbackOwn...)
		out = append(out, cands...)
		return out
	}

	// Step 4: bare-receipt writes (including epoch/traceId telemetry lists
	// with or without UUIDs) claim O(1) from the indexed per-pause pool
	// (present pause first, then all-pause wrap) with zero per-call streaming.
	if isWrite && !closedOtherTestUUID && !hiddenByPause && (outsideTest || len(fallbackOwn) == 0) {
		if pool := routeIdx.bareWriteByNonDyn[liveSum.nonDynHash]; pool != nil {
			tryBarePool := func(list []uint32, pauseKey int, usePauseCursor bool) (httpShapeBucketOutcome, []*models.Mock, string, bool) {
				if len(list) == 0 {
					return httpBucketFallback, nil, "", false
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
					name := routeIdx.recName(rIdx)
					if name == "" {
						continue
					}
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
				return httpBucketFallback, nil, "", false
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

	// Helper to load visible special/marked recordings (<=256, release rule +
	//) ONCE per routeIdx shape so decoded marked rows are kept at most
	// once per shape (never hydrated/duplicated per caller), Step 4.5 never
	// starves Step 5 (B1c), startup/reusable marked recordings never get skipped
	// as spent after call #1 (17:38/list1), and spent marked session writes
	// still repeat cleanly (B4b).
	loadSpecialMocks := func() (unused []*models.Mock, spentSession *models.Mock, hErr error) {
		if excludeMarked || routeIdx.specialOverflow || len(routeIdx.specialNames) == 0 {
			return nil, nil, nil
		}
		var cached []*models.Mock
		for {
			routeIdx.specialMocksMu.Lock()
			if routeIdx.specialMocksLoaded {
				cached = routeIdx.specialMocks
				routeIdx.specialMocksMu.Unlock()
				break
			}
			if routeIdx.specialMocksLoading {
				done := routeIdx.specialMocksDone
				routeIdx.specialMocksMu.Unlock()
				select {
				case <-done:
					continue
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
			done := make(chan struct{})
			routeIdx.specialMocksLoading = true
			routeIdx.specialMocksDone = done
			routeIdx.specialMocksMu.Unlock()

			hydrated := make([]*models.Mock, 0, len(routeIdx.specialNames))
			var loadErr error
			for _, name := range routeIdx.specialNames {
				m, err := hydrateOne(name)
				if err != nil {
					loadErr = err
					break
				}
				if m != nil {
					hydrated = append(hydrated, m)
				}
			}
			routeIdx.specialMocksMu.Lock()
			if loadErr == nil {
				routeIdx.specialMocks = hydrated
				routeIdx.specialMocksLoaded = true
				cached = hydrated
			}
			routeIdx.specialMocksLoading = false
			close(done)
			routeIdx.specialMocksMu.Unlock()
			if loadErr != nil {
				return nil, nil, loadErr
			}
			break
		}
		var spentMocks []*models.Mock
		for _, m := range cached {
			if m == nil || !arrMetaFits(m) {
				continue
			}
			if integrations.RefusesAnswer(mockDb, m) || !arrPauseVisible(m, false) {
				continue
			}
			// Filter ReqBodyNoise-only marked candidates once via strictFitsMock
			// (plus clock-moved dates) so non-matching marked tenants are never
			// handed to match.go while marked app-start / pause reads still
			// answer new IDs on the next day.
			hasPII, hasReqNoise := httpMockMaskFlags(m)
			if (len(m.Spec.ReqBodyNoise) > 0 || hasReqNoise || hasPII) && len(m.Spec.Correlations) == 0 &&
				!hasVariables(m) {
				allowSkip := !openOwnExhausted || (isWrite && !isReadLookup && !isHTTPDataFreeWrite(input, m))
				if !markedArrFits(m, allowSkip) {
					continue
				}
			}
			if isWrite {
				isReusableSpec := httpArrayMockIsReusable(mockDb, m) ||
					((isReadOnlyOrLookupHTTPInput(input) || isHTTPDataFreeWrite(input, m)) && len(m.Spec.ReqBodyNoise) > 0 && !integrations.OwnedByOpenTest(mockDb, m))
				if !isReusableSpec &&
					((wClaims != nil && wClaims.isReserved(m.Name)) || (outClaims != nil && outClaims.isReserved(m.Name)) ||
						integrations.IsRecordingUsed(mockDb, m)) {
					spentMocks = append(spentMocks, m)
					continue
				}
			}
			unused = append(unused, m)
		}
		if len(unused) > 1 {
			unused = preferHTTPPresentPauseExactReads(mockDb, unused, false)
		}
		if len(unused) == 0 && len(spentMocks) > 0 {
			for i := len(spentMocks) - 1; i >= 0; i-- {
				m := spentMocks[i]
				if !integrations.OwnedByOpenTest(mockDb, m) && (m.TestModeInfo.Lifetime == models.LifetimeSession || !m.TestModeInfo.IsFiltered) {
					spentSession = m
					break
				}
			}
		}
		return unused, spentSession, nil
	}

	// Step 4.5 :
	// (a) stableUnorderedIdx narrows reordered lists carrying per-item new
	//     UUIDs, path/URN ids, 10+-digit numbers, ULID, or ObjectID in O(1).
	// (b) nonListIdx narrows by outer non-list fields (customer, service).
	// Both require len(hits) <= 64 (never truncating >64 -> fall through to
	// Step 6!), hydrate ALL unused visible candidates (both bare and data-
	// bearing writes, no 8-read cap), append visible specialNames so Step 5
	// is never starved, and only pre-reserve when there is a sole candidate.
	if !closedOtherTestUUID && !hiddenByPause && (excludeMarked || !routeIdx.specialOverflow) {
		tryNarrowIdx := func(hits []uint32) (httpShapeBucketOutcome, []*models.Mock, string, bool) {
			if len(hits) == 0 || len(hits) > httpShapeBucketWindow64 {
				return httpBucketFallback, nil, "", false
			}
			narrowed := make([]*models.Mock, 0, len(hits))
			var spentFallback []uint32
			for _, rIdx := range hits {
				name := routeIdx.recName(rIdx)
				if name == "" {
					continue
				}
				if isMutatingWrite && ((wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name)) ||
					integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name})) {
					spentFallback = append(spentFallback, rIdx)
					continue
				}
				m, hErr := hydrateOne(name)
				if hErr != nil {
					httpShapeBucketSlowPathCount.Add(1)
					return httpBucketFallback, nil, "", true
				}
				if m == nil || !arrPauseVisible(m, false) || !arrMetaFits(m) {
					continue
				}
				narrowed = append(narrowed, m)
			}
			specUnused, specSpent, sErr := loadSpecialMocks()
			if sErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, "", true
			}
			if len(specUnused) > 0 {
				narrowed = append(narrowed, specUnused...)
			}
			if len(narrowed) > 0 {
				hasFallbackOwn := !outsideTest && len(fallbackOwn) > 0 && len(fallbackOwn) <= httpShapeBucketWindow64
				narrowed = prependFallbackOwn(narrowed)
				if isReadLookup && !hasFallbackOwn && !integrations.OwnRepeat(mockDb) {
					return httpBucketNarrowedRepeatableRead, narrowed, "", true
				}
				if isMutatingWrite && len(narrowed) == 1 && len(hits) == 1 && len(specUnused) == 0 && len(fallbackOwn) == 0 {
					m := narrowed[0]
					reusable := httpArrayMockIsReusable(mockDb, m)
					if !reusable && wClaims != nil && m.Name != "" {
						if !wClaims.tryReserve(m.Name) {
							return httpBucketFallback, nil, "", false
						}
						return httpBucketNarrowed, narrowed, m.Name, true
					}
				}
				return httpBucketNarrowed, narrowed, "", true
			}
			if specSpent != nil {
				return httpBucketNarrowedRepeatableRead, prependFallbackOwn([]*models.Mock{specSpent}), "", true
			}
			for i := len(spentFallback) - 1; i >= 0 && i >= len(spentFallback)-8; i-- {
				name := routeIdx.recName(spentFallback[i])
				if name == "" {
					continue
				}
				m, hErr := hydrateOne(name)
				if hErr != nil {
					httpShapeBucketSlowPathCount.Add(1)
					return httpBucketFallback, nil, "", true
				}
				if m != nil && arrPauseVisible(m, false) && arrMetaFits(m) &&
					!integrations.OwnedByOpenTest(mockDb, m) && m.TestModeInfo.Lifetime == models.LifetimeSession {
					return httpBucketNarrowedRepeatableRead, prependFallbackOwn([]*models.Mock{m}), "", true
				}
			}
			return httpBucketFallback, nil, "", false
		}
		if hits := routeIdx.stableUnorderedIdx.find(liveSum.stableUnorderedHash); len(hits) > 0 {
			if out, narrowed, preRes, decided := tryNarrowIdx(hits); decided {
				return out, narrowed, preRes
			}
		}
		if hits := routeIdx.nonListIdx.find(liveSum.nonListHash); len(hits) > 0 {
			if out, narrowed, preRes, decided := tryNarrowIdx(hits); decided {
				return out, narrowed, preRes
			}
		}
	}

	// Step 5: few noise-marked outside recordings (<= 64) are narrowed directly
	// to match.go (when live has dates and nonListIdx has non-special
	// weekday candidates, include them or fall through to Step 6 so a marked
	// recording of another id never hides other-weekday candidates; repeat
	// spent session marked writes cleanly).
	if !excludeMarked && !routeIdx.specialOverflow && len(routeIdx.specialNames) > 0 {
		specialMocks, spentSpec, sErr := loadSpecialMocks()
		if sErr != nil {
			httpShapeBucketSlowPathCount.Add(1)
			return httpBucketFallback, nil, ""
		}
		if len(specialMocks) > 0 {
			if len(liveSum.dates) > 0 && (!anyLiveUUIDNew || !routeIdx.allRecordedDatesDiffer(liveSum.dates)) && httpArrayBodyHasWeekday(input.body) {
				nlHits := routeIdx.nonListIdx.find(liveSum.nonListHash)
				if len(nlHits) > httpShapeBucketWindow64 {
					// Fall through to Step 6 so >64 non-special weekday rows
					// are not hidden behind a marked recording of another id.
					specialMocks = nil
				} else if len(nlHits) > 0 {
					for _, rIdx := range nlHits {
						name := routeIdx.recName(rIdx)
						if name == "" {
							continue
						}
						m, hErr := hydrateOne(name)
						if hErr != nil {
							httpShapeBucketSlowPathCount.Add(1)
							return httpBucketFallback, nil, ""
						}
						if m != nil && arrPauseVisible(m, false) && arrMetaFits(m) {
							specialMocks = append(specialMocks, m)
						}
					}
				}
			}
			if len(specialMocks) > 0 {
				if !outsideTest && len(fallbackOwn) > 0 && !openOwnExhausted && wClaims != nil {
					for _, pm := range fallbackOwn {
						if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) {
							continue
						}
						if wClaims.tryReserve(pm.Name) {
							return httpBucketNarrowed, []*models.Mock{pm}, pm.Name
						}
					}
					openOwnExhausted = true
				}
				cands := specialMocks
				if !openOwnExhausted {
					cands = prependFallbackOwn(specialMocks)
				}
				if !isWrite || isReadLookup || isHTTPDataFreeWrite(input, specialMocks[0]) {
					// Marked read / lookup POST / bare-receipt write (including
					// today's date, 200 concurrent callers, gap or open after
					// own rows are spent) is served to all without consuming a
					// single-use outside slot.
					return httpBucketNarrowedRepeatableRead, cands, ""
				}
				return httpBucketNarrowed, cands, ""
			}
		} else if spentSpec != nil {
			return httpBucketNarrowedRepeatableRead, prependFallbackOwn([]*models.Mock{spentSpec}), ""
		}
	}

	// Before streaming all recordings on the route in Step 6, check two SOUND
	// O(1) proofs when routeIdx indexed 100% of the route (!specialOverflow)
	// and Step 5 already checked all <=256 special/marked recordings (rule
	// if none of the <=256 marked recordings was visible/usable,
	// do NOT fall through to a per-caller slow path or Step-6 scan!):
	//  1. Zero recordings share liveSum.nonListHash (outer non-list static
	//     fields, independent of array length), e.g. changedw with changed tag.
	//  2. Provably moved date (allRecordedDatesDiffer) + provably new UUID
	//     (anyLiveUUIDNew) on a non-bare-write route (e.g. gap changed reads /
	//     data-bearing writes), which Step 6 and match.go both refuse. Same-date
	//     calls have allRecordedDatesDiffer == false and are NEVER refused (B4).
	if !routeIdx.specialOverflow {
		tryUnusedFallbackOwn := func() (httpShapeBucketOutcome, []*models.Mock, string, bool) {
			if outsideTest || len(fallbackOwn) == 0 || liveUUIDRecordedElsewhere || openOwnExhausted {
				return httpBucketFallback, nil, "", false
			}
			// When fallbackOwn was capped above httpShapeBucketWindow64 (e.g.
			// >64 overlapping per-test array recordings with noise marks), do
			// not blindly reserve fallbackOwn[0] and drop the remaining own
			// recordings; hand back to the full matcher to compare body fields.
			if len(fallbackOwn) > httpShapeBucketWindow64 {
				return httpBucketFallback, nil, "", true
			}
			for _, rm := range residentMocks {
				if rm != nil && !integrations.OwnedByOpenTest(mockDb, rm) && !httpMockIsOutsideForBucket(rootDb, rm) {
					return httpBucketFallback, nil, "", true
				}
			}
			if anyLiveUUIDNew && wClaims != nil {
				for _, pm := range fallbackOwn {
					if pm == nil || pm.Name == "" || integrations.IsRecordingUsed(mockDb, pm) {
						continue
					}
					if wClaims.tryReserve(pm.Name) {
						return httpBucketNarrowed, []*models.Mock{pm}, pm.Name, true
					}
				}
				return httpBucketFallback, nil, "", false
			}
			var unusedOwn []*models.Mock
			for _, pm := range fallbackOwn {
				if pm == nil || integrations.IsRecordingUsed(mockDb, pm) {
					continue
				}
				if pm.Name != "" && ((wClaims != nil && wClaims.isReserved(pm.Name)) || (outClaims != nil && outClaims.isReserved(pm.Name))) {
					continue
				}
				unusedOwn = append(unusedOwn, pm)
			}
			if len(unusedOwn) > 0 {
				return httpBucketNarrowed, unusedOwn, "", true
			}
			return httpBucketFallback, nil, "", false
		}
		if !routeIdx.hasPerPlaceMasked && len(routeIdx.nonListIdx.find(liveSum.nonListHash)) == 0 {
			if out, narrowed, preRes, ok := tryUnusedFallbackOwn(); ok {
				return out, narrowed, preRes
			}
			// Only hard-refuse on a nonListHash miss when every outer non-list
			// field is proven safe-different; a new pod/host name, daily key,
			// or app-made name/key must fall through to the existing path.
			if !liveSum.nonListAllSafeStatic {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			return httpBucketRefuse, nil, ""
		}
		// When every masked recording on this route was indexed via
		// clearOuterUUIDIdx (!specialOverflow, len(specialNames)==0) and a
		// recorded customer already failed Step-1 per-place clear verification
		// (e.g. a clear sibling field differed), refuse in O(1) instead of
		// streaming the entire route in Step 6.
		if routeIdx.hasPerPlaceMasked && len(routeIdx.specialNames) == 0 && liveUUIDRecordedElsewhere && len(liveSum.uuids) > 0 {
			return httpBucketRefuse, nil, ""
		}
		// The list guard refuses ONLY outside recordings when a new entity/list
		// ID is present (ephemeral outer request_id/correlation_id/trace_id are
		// excluded from liveSum.uuids by httpArrayFieldIsUnsafe), never an open
		// test's own unused recordings, and never on anyLiveListUUIDNew when
		// any recording of the route has a noise mark on that list or its
		// parent (nor when the route index is incomplete, guarded above by
		// !routeIdx.specialOverflow).
		listUUIDRefuse := anyLiveListUUIDNew && (isWrite || !outsideTest) &&
			!routeIdx.hasListNoiseMarkFor(liveSum.listUUIDs, userBodyNoise)
		outerUUIDRefuse := isWrite && !routeIdx.hasListNoiseMarkFor(liveSum.uuids, userBodyNoise)
		if anyLiveUUIDNew && (!isWrite || !routeIdx.hasAnyBareWrite) &&
			(routeIdx.allRecordedDatesDiffer(liveSum.dates) || outerUUIDRefuse || listUUIDRefuse) {
			if out, narrowed, preRes, ok := tryUnusedFallbackOwn(); ok {
				return out, narrowed, preRes
			}
			return httpBucketRefuse, nil, ""
		}
	}

	// Step 6 : NO arbitrary array-index refusal
	// and NO 64-candidate cap inside the shared pass. Everything undecided by
	// the fast index enters ONE shared pass over the route via
	// RunShapeBucketBatchedFallbackWithFacts so recording-only facts are
	// extracted ONCE per recording across all concurrent waiters.
	shapeKey := "h1arr:" + input.method + ":" + liveDest.key + ":" + liveDest.host + ":" + strconv.FormatBool(liveDest.container) + ":" + livePath
	viewTag := fmt.Sprintf("w=%t|mw=%t|o=%t|p=%d|xm=%t|lh=%x|q=%s|co=%t|sr=%x",
		isWrite, isMutatingWrite, outsideTest, arrCurPause, excludeMarked, loginHash, input.url.RawQuery, closedOtherTestUUID, httpScopedKeepRev(mockDb))
	var exactLiveKey [32]byte
	if !liveHasSelHdr {
		exactLiveKey = sha256.Sum256([]byte(viewTag + "\x00" + liveTrimmedStr))
	} else {
		var selHdrs []string
		for k, vals := range input.header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if isHTTPBucketSelectorHeader(lk, headerNoise) {
				selHdrs = append(selHdrs, lk+"="+strings.TrimSpace(strings.Join(vals, ",")))
			}
		}
		sort.Strings(selHdrs)
		exactLiveKey = sha256.Sum256([]byte(viewTag + "\x00" + strings.Join(selHdrs, "\x01") + "\x00" + liveTrimmedStr))
	}
	type httpArrayStep6Facts struct {
		outsideOK      bool
		refusesAnswer  bool
		ownedByOpen    bool
		recPause       int
		recPausePlaced bool
		metaChecked    bool
		metaOK         bool
		reusable       bool
		dataFree       bool
		hasPII         bool
		hasReqNoise    bool
		hasVars        bool
		isSpecial      bool
		bodyParsed     bool
		recBodyStr     string
		recSum         httpArrayBodySummary
		okRec          bool
	}
	var spentStep6Count atomic.Int32
	step6In := *input
	step6In.headerValueOnly = strictValueOnlyHeaderSet()
	step6Noise := h.newStrictNoiseFor(ctx, &step6In, strictHeaderNoiseFrom(headerNoise), nil, nil).withSources(mockDb)
	bRes, bErr := integrations.RunShapeBucketBatchedFallbackWithFacts(
		ctx, rootDb, models.HTTP, shapeKey, viewTag, exactLiveKey,
		now, httpAppZoneOf(ctx), nil, streamFn,
		func(m *models.Mock) httpArrayStep6Facts {
			if m == nil || m.Spec.HTTPReq == nil || m.Name == "" {
				return httpArrayStep6Facts{}
			}
			f := httpArrayStep6Facts{
				outsideOK: httpMockIsOutsideForBucket(rootDb, m),
			}
			if !f.outsideOK {
				return f
			}
			f.refusesAnswer = integrations.RefusesAnswer(mockDb, m)
			f.ownedByOpen = integrations.OwnedByOpenTest(mockDb, m)
			if arrSched != nil {
				f.recPause, f.recPausePlaced = integrations.RecordingPauseIndex(arrSched, m)
			}
			if len(headerNoise) == 0 {
				f.metaChecked = true
				metaOK := true
				if loginHash != 0 {
					recLH := httpBucketLoginHashForMockWithNoise(m, m.Spec.HTTPReq.Body, nil)
					if recLH != 0 && recLH != loginHash {
						metaOK = false
					}
				}
				if metaOK {
					if _, _, recRawQuery := httpArrayRawURLParts(m.Spec.HTTPReq.URL); len(liveQuery) > 0 || recRawQuery != "" {
						_, recQuery := recordedURL(m.Spec.HTTPReq)
						if len(recQuery) != len(liveQuery) {
							metaOK = false
						} else {
							for k, lv := range liveQuery {
								rv, ok := recQuery[k]
								if !ok || len(rv) != len(lv) {
									metaOK = false
									break
								}
								for i := range lv {
									if lv[i] != rv[i] && (!httpBucketValueLooksLikeDate(lv[i]) || !httpBucketValueLooksLikeDate(rv[i])) {
										metaOK = false
										break
									}
								}
								if !metaOK {
									break
								}
							}
						}
					}
				}
				f.metaOK = metaOK
			}
			if !f.metaChecked || f.metaOK {
				if isMutatingWrite {
					f.reusable = httpArrayMockIsReusable(mockDb, m)
					f.dataFree = routeIdx.hasAnyBareWrite || isHTTPDataFreeWrite(input, m)
				}
				f.hasPII, f.hasReqNoise = httpMockMaskFlags(m)
				f.hasVars = hasVariables(m)
				f.isSpecial = len(m.Spec.ReqBodyNoise) > 0 || len(m.Spec.Correlations) > 0 ||
					f.hasReqNoise || f.hasVars || f.hasPII
				if !f.isSpecial && !closedOtherTestUUID {
					f.recBodyStr = strings.TrimSpace(m.Spec.HTTPReq.Body)
					f.recSum, f.okRec = summarizeHTTPArrayBodyCached(f.recBodyStr)
					f.bodyParsed = true
				}
			}
			return f
		},
		func(m *models.Mock, f httpArrayStep6Facts) bool {
			if m == nil || m.Spec.HTTPReq == nil || m.Name == "" || !f.outsideOK {
				return false
			}
			if f.metaChecked {
				if !f.metaOK {
					return false
				}
				if liveHasSelHdr && !httpSelectorHeadersEqual(input, m, headerNoise) {
					return false
				}
			} else if !arrMetaFits(m) {
				return false
			}
			arrPauseVisFact := func(byteEqual bool) bool {
				if f.refusesAnswer {
					return false
				}
				if !arrHasPause || arrSched == nil || beforeFirst {
					return true
				}
				if f.ownedByOpen && !f.outsideOK {
					return true
				}
				if !f.recPausePlaced {
					return true
				}
				if outsideTest {
					if byteEqual {
						return true
					}
					return f.recPause == arrCurPause || f.recPause == 0
				}
				if len(liveSum.uuids) > 0 && !byteEqual {
					return f.recPause <= arrCurPause
				}
				return true
			}
			// Skip permanently spent non-reusable writes (keeping at most 1
			// spent session fallback so B2 repeat still works when every
			// candidate is spent).
			isSpentWrite := isMutatingWrite && !f.reusable &&
				((wClaims != nil && wClaims.isReserved(m.Name)) ||
					(outClaims != nil && outClaims.isReserved(m.Name)) ||
					integrations.IsRecordingUsed(mockDb, m))
			if isSpentWrite && spentStep6Count.Load() >= 1 {
				return false
			}
			recordMatch := func() bool {
				if isSpentWrite {
					return spentStep6Count.Add(1) <= 1
				}
				return true
			}
			if f.isSpecial {
				if excludeMarked || !arrPauseVisFact(false) {
					return false
				}
				// release rule: when a route has >256 ReqBodyNoise-marked
				// recordings (e.g. 300 tenants x 200 concurrent never-recorded
				// callers), filter directly in the shared pass via
				// strictFitsMock so non-matching callers collect 0 candidates
				// instead of hydrating 300 non-matching mocks per caller.
				if (len(m.Spec.ReqBodyNoise) > 0 || f.hasReqNoise || f.hasPII) && len(m.Spec.Correlations) == 0 &&
					!f.hasVars {
					if !markedArrFits(m, false) {
						return false
					}
				}
				return recordMatch()
			}
			if closedOtherTestUUID {
				return false
			}
			var (
				recBodyStr string
				recSum     httpArrayBodySummary
				okRec      bool
			)
			if f.bodyParsed {
				recBodyStr = f.recBodyStr
				if recBodyStr == liveTrimmedStr {
					if !arrPauseVisFact(true) {
						return false
					}
					return recordMatch()
				}
				recSum = f.recSum
				okRec = f.okRec
			} else {
				recBodyStr = strings.TrimSpace(m.Spec.HTTPReq.Body)
				if recBodyStr == liveTrimmedStr {
					if !arrPauseVisFact(true) {
						return false
					}
					return recordMatch()
				}
				recSum, okRec = summarizeHTTPArrayBodyCached(recBodyStr)
			}
			if !okRec {
				return recordMatch()
			}
			// Moved date + different UUID on a data-bearing call is never
			// served by the full matcher (outside_disk_and_guards.go:424).
			dateDiff := false
			if len(liveSum.dates) > 0 {
				for k, lv := range liveSum.dates {
					if rv, ok := recSum.dates[k]; !ok || rv != lv {
						dateDiff = true
						break
					}
				}
			}
			uuidDiff := false
			checkOuterUUIDs := len(liveSum.uuids) > 0 && (!isReadLookup || !routeIdx.hasListNoiseMarkFor(liveSum.uuids, userBodyNoise))
			if checkOuterUUIDs {
				for k, lv := range liveSum.uuids {
					if rv, ok := recSum.uuids[k]; !ok || rv != lv {
						uuidDiff = true
						break
					}
				}
			}
			if !uuidDiff && isReadLookup && len(liveSum.listUUIDs) > 0 && !routeIdx.hasListNoiseMarkFor(liveSum.listUUIDs, userBodyNoise) {
				for k, lv := range liveSum.listUUIDs {
					if rv, ok := recSum.listUUIDs[k]; !ok || rv != lv {
						uuidDiff = true
						break
					}
				}
			}
			dataFree := isMutatingWrite && f.dataFree
			if !dataFree && uuidDiff &&
				(dateDiff || isMutatingWrite || (isReadLookup && (len(liveSum.listUUIDs) > 0 || checkOuterUUIDs) && (isWrite || !outsideTest))) &&
				!f.ownedByOpen {
				return false
			}
			if !arrPauseVisFact(false) {
				return false
			}
			if dataFree || (!isWrite && !dateDiff && recSum.nonListHash == liveSum.nonListHash) ||
				recSum.nonDynHash == liveSum.nonDynHash ||
				recSum.unorderedHash == liveSum.unorderedHash ||
				recSum.stableUnorderedHash == liveSum.stableUnorderedHash {
				return recordMatch()
			}
			return false
		},
	)
	if bErr != nil {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	if len(bRes.CandidateNames) > 0 {
		// Pick unused candidates first; never cap reads at 8,
		// and for writes only single-reserve a verified match (strictFitsMock)
		// so concurrent writers claim distinct unused mocks without
		// ever pre-reserving an unrelated first candidate ahead of a later match.
		narrowed := make([]*models.Mock, 0, min(len(bRes.CandidateNames), 64))
		const maxNarrowedBodyBytes int64 = maxHTTPFallbackBodyBytes / 4
		var narrowedHeldBytes int64
		defer func() {
			if narrowedHeldBytes > 0 {
				httpFallbackBodyBudget.release(narrowedHeldBytes)
			}
		}()
		var lastSpent string
		for _, name := range bRes.CandidateNames {
			if isWrite && ((wClaims != nil && wClaims.isReserved(name)) || (outClaims != nil && outClaims.isReserved(name)) ||
				integrations.IsRecordingUsed(mockDb, &models.Mock{Name: name})) {
				lastSpent = name
				continue
			}
			m, hErr := hydrateOne(name)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m == nil {
				continue
			}
			granted, bErr := httpFallbackBodyBudget.acquire(ctx, httpMockBodyBytes(m))
			if bErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if isWrite && !httpArrayMockIsReusable(mockDb, m) {
				if len(bRes.CandidateNames) == 1 || strictFitsMock(ctx, &step6In, liveDest, m, step6Noise) {
					httpFallbackBodyBudget.release(granted)
					if wClaims != nil && !wClaims.tryReserve(name) {
						lastSpent = name
						continue
					}
					return httpBucketNarrowed, []*models.Mock{m}, name
				}
			}
			if narrowedHeldBytes+granted > maxNarrowedBodyBytes && len(narrowed) > 0 {
				httpFallbackBodyBudget.release(granted)
				break
			}
			narrowed = append(narrowed, m)
			narrowedHeldBytes += granted
		}
		if len(narrowed) > 0 {
			hasFallbackOwn := !outsideTest && len(fallbackOwn) > 0 && len(fallbackOwn) <= httpShapeBucketWindow64
			if !isWrite && !hasFallbackOwn {
				return httpBucketNarrowedRepeatableRead, narrowed, ""
			}
			return httpBucketNarrowed, prependFallbackOwn(narrowed), ""
		}
		if lastSpent != "" {
			m, hErr := hydrateOne(lastSpent)
			if hErr != nil {
				httpShapeBucketSlowPathCount.Add(1)
				return httpBucketFallback, nil, ""
			}
			if m != nil {
				if !integrations.OwnedByOpenTest(mockDb, m) && m.TestModeInfo.Lifetime == models.LifetimeSession {
					return httpBucketNarrowedRepeatableRead, prependFallbackOwn([]*models.Mock{m}), ""
				}
				return httpBucketNarrowed, prependFallbackOwn([]*models.Mock{m}), ""
			}
		}
	}
	// Shared pass over every recording in the route confirmed zero candidates.
	// If any outer non-list field was not proven safe-different (e.g. a new
	// pod/host name or app-made key), fall through to the existing matcher.
	if !liveSum.nonListAllSafeStatic {
		httpShapeBucketSlowPathCount.Add(1)
		return httpBucketFallback, nil, ""
	}
	return httpBucketRefuse, nil, ""
}

// httpArrayBodyHasWeekday reports whether a JSON array-bearing request body
// carries any weekday field name or weekday token (e.g. "Monday", "weekday").
func httpArrayBodyHasWeekday(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	lower := strings.ToLower(string(raw))
	for _, tok := range []string{
		"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday",
		"weekday", "day_of_week", "dayofweek", `"day"`,
	} {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

// httpStringHasEmbeddedCalendarDate reports whether s contains an embedded
// compact calendar date (YYYYMMDD or YYYYMMDDHHMMSS) or separated calendar
// date (YYYY_MM_DD, YYYY-MM-DD, YYYY/MM/DD, YYYY.MM.DD) such as
// "sales_20261228.csv", so array-body digests treat such items as undecided
// rather than hashing them as static words.
func httpStringHasEmbeddedCalendarDate(s string) bool {
	n := len(s)
	if n < 8 {
		return false
	}
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	validYMD := func(y, m, d int) bool {
		if y < 1970 || y > 2100 || m < 1 || m > 12 || d < 1 || d > 31 {
			return false
		}
		t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
		return t.Year() == y && int(t.Month()) == m && t.Day() == d
	}
	parseNum := func(sub string) int {
		v := 0
		for i := 0; i < len(sub); i++ {
			v = v*10 + int(sub[i]-'0')
		}
		return v
	}
	for i := 0; i+8 <= n; i++ {
		if !isDigit(s[i]) {
			continue
		}
		if i > 0 && isDigit(s[i-1]) {
			continue
		}
		// Separated YYYY[-_/.]MM[-_/.]DD.
		if i+10 <= n &&
			isDigit(s[i+1]) && isDigit(s[i+2]) && isDigit(s[i+3]) &&
			(s[i+4] == '-' || s[i+4] == '_' || s[i+4] == '/' || s[i+4] == '.') &&
			s[i+7] == s[i+4] &&
			isDigit(s[i+5]) && isDigit(s[i+6]) && isDigit(s[i+8]) && isDigit(s[i+9]) &&
			(i+10 == n || !isDigit(s[i+10])) {
			if validYMD(parseNum(s[i:i+4]), parseNum(s[i+5:i+7]), parseNum(s[i+8:i+10])) {
				return true
			}
		}
		// Compact 8-digit YYYYMMDD or 14-digit YYYYMMDDHHMMSS.
		j := i
		for j < n && isDigit(s[j]) {
			j++
		}
		runLen := j - i
		if runLen == 8 || runLen == 14 {
			y := parseNum(s[i : i+4])
			m := parseNum(s[i+4 : i+6])
			d := parseNum(s[i+6 : i+8])
			if validYMD(y, m, d) {
				if runLen == 8 {
					return true
				}
				hh := parseNum(s[i+8 : i+10])
				mm := parseNum(s[i+10 : i+12])
				ss := parseNum(s[i+12 : i+14])
				if hh <= 23 && mm <= 59 && ss <= 59 {
					return true
				}
			}
		}
	}
	return false
}

type httpBucketWaveLastEntry struct {
	m              *models.Mock
	rpm            *mocknoise.RequestPlaceMatcher
	perPlaceOK     bool
	quickUndecided bool
	routeOK        bool
	hasRecEx       bool
	recEx          integrations.ShapeBucketExtracted
}

type httpBucketWaveLastSlotKey struct{}

type httpBucketWaveLastMap struct {
	mu     sync.Mutex
	hooked bool
	slots  map[string]*atomic.Pointer[httpBucketWaveLastEntry]
}

func httpBucketWaveLastSlotFor(rootDb integrations.MockMemDb, key string) *atomic.Pointer[httpBucketWaveLastEntry] {
	if rootDb == nil || key == "" {
		return nil
	}
	raw, ok := integrations.Keep(rootDb, httpBucketWaveLastSlotKey{}, func() any {
		return &httpBucketWaveLastMap{slots: make(map[string]*atomic.Pointer[httpBucketWaveLastEntry], 8)}
	})
	if !ok {
		return nil
	}
	wm, _ := raw.(*httpBucketWaveLastMap)
	if wm == nil {
		return nil
	}
	wm.mu.Lock()
	if !wm.hooked {
		wm.hooked = true
		wm.mu.Unlock()
		integrations.WhenRestaged(rootDb, httpBucketWaveLastSlotKey{}, func() {
			wm.mu.Lock()
			clear(wm.slots)
			wm.hooked = false
			wm.mu.Unlock()
		})
		wm.mu.Lock()
	}
	slot := wm.slots[key]
	if slot == nil {
		slot = &atomic.Pointer[httpBucketWaveLastEntry]{}
		wm.slots[key] = slot
	}
	wm.mu.Unlock()
	return slot
}
