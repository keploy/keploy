package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpWindowExactPrefix     = "P\x00"
	httpWindowCoarsePrefix    = "I\x00"
	httpWindowExactBodyPrefix = "B\x00"
	httpWindowMaxBodyKeyBytes = 64 << 10
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.HTTP, extractHTTPWindowKeys)
}

func httpWindowExactKey(method, path string) string {
	return httpWindowExactPrefix + pathKey(method, path)
}

func httpWindowCoarseKey(method, path string) string {
	return httpWindowCoarsePrefix + idKey(method, foldHTTPWindowISOTimestamps(path))
}

func foldHTTPWindowISOTimestamps(path string) string {
	if !strings.ContainsAny(path, "Tt ") || !strings.ContainsRune(path, ':') {
		return path
	}
	var b strings.Builder
	b.Grow(len(path))
	last := 0
	for i := 0; i < len(path); {
		if n, ok := matchWindowISOTimestampAt(path, i); ok {
			b.WriteString(path[last:i])
			b.WriteString("2000-01-01")
			i += n
			last = i
			continue
		}
		i++
	}
	if last == 0 {
		return path
	}
	b.WriteString(path[last:])
	return b.String()
}

func matchWindowISOTimestampAt(seg string, i int) (int, bool) {
	if i > 0 {
		p := seg[i-1]
		if (p >= 'a' && p <= 'z') || (p >= 'A' && p <= 'Z') || (p >= '0' && p <= '9') {
			return 0, false
		}
	}
	rem := seg[i:]
	if len(rem) < 19 || rem[4] != '-' || rem[7] != '-' || (rem[10] != 'T' && rem[10] != 't' && rem[10] != ' ') || rem[13] != ':' || rem[16] != ':' {
		return 0, false
	}
	for _, idx := range []int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
		if rem[idx] < '0' || rem[idx] > '9' {
			return 0, false
		}
	}
	pos := 19
	if pos < len(rem) && rem[pos] == '.' {
		fracStart := pos + 1
		fracEnd := fracStart
		for fracEnd < len(rem) && fracEnd-fracStart < 9 && rem[fracEnd] >= '0' && rem[fracEnd] <= '9' {
			fracEnd++
		}
		if fracEnd == fracStart {
			return 0, false
		}
		pos = fracEnd
	}
	if pos < len(rem) {
		switch rem[pos] {
		case 'Z', 'z':
			pos++
		case '+', '-':
			if pos+5 < len(rem) && rem[pos+3] == ':' {
				pos += 6
			} else if pos+4 < len(rem) {
				pos += 5
			}
		}
	}
	if pos < len(rem) {
		c := rem[pos]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return 0, false
		}
	}
	return pos, true
}

func httpWindowExactBodyKey(method, path, body string) string {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return ""
	}
	sum := sha256.Sum256([]byte(body))
	return httpWindowExactBodyPrefix + pathKey(method, path) + "\x00" + hex.EncodeToString(sum[:16])
}

func httpWindowExactBodyKeyBytes(method, path string, body []byte) string {
	if len(body) == 0 || len(body) > httpWindowMaxBodyKeyBytes {
		return ""
	}
	sum := sha256.Sum256(body)
	return httpWindowExactBodyPrefix + pathKey(method, path) + "\x00" + hex.EncodeToString(sum[:16])
}

func httpWindowKeysFor(method, path string) []string {
	exact := httpWindowExactKey(method, path)
	coarse := httpWindowCoarseKey(method, path)
	if exact == coarse {
		return []string{exact}
	}
	return []string{exact, coarse}
}

func httpWindowKeysForWithBody(method, path, body string) []string {
	keys := httpWindowKeysFor(method, path)
	if bk := httpWindowExactBodyKey(method, path, body); bk != "" {
		keys = append(keys, bk)
	}
	return keys
}

func httpWindowKeysForWithBodyBytes(method, path string, body []byte) []string {
	keys := httpWindowKeysFor(method, path)
	if bk := httpWindowExactBodyKeyBytes(method, path, body); bk != "" {
		keys = append(keys, bk)
	}
	return keys
}

func splitHTTPWindowKeys(keys []string) (exactKey, coarseKey, bodyKey string) {
	for _, k := range keys {
		switch {
		case strings.HasPrefix(k, httpWindowExactPrefix):
			exactKey = k
		case strings.HasPrefix(k, httpWindowCoarsePrefix):
			coarseKey = k
		case strings.HasPrefix(k, httpWindowExactBodyPrefix):
			bodyKey = k
		}
	}
	if coarseKey == "" {
		coarseKey = exactKey
	}
	return exactKey, coarseKey, bodyKey
}

// extractHTTPWindowKeys classifies an HTTP/1 mock for Pass-2 unfiltered disk
// windowing. Mocks carrying variables, learned URL places, OpenAtStop
// faults, Expect: 100-continue refusals, type:config (including recordOne
// passthrough mocks), unparseable URLs, or registered models.RegisterWindowPin
// predicates (such as enterprise SQS mocks) stay permanently pinned resident.
//
// All other HTTP/1 mocks are indexed under BOTH exact pathKey(method, path)
// and coarse idKey(method, path) from lax_keyed.go (grouping dynamic ID
// segments like /orders/123 and /orders/456 together while keeping exact-path
// cohorts small even when a coarse dynamic template exceeds 4,096 mocks).
func extractHTTPWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, true, 0
	}
	if m.Spec.Metadata["type"] == "config" {
		return nil, true, 0
	}
	if hasVariables(m) || learnsURL(m) || isOpenAtStop(m) || isExpectContinueRefused(m) || pathHasRedactedSegment(m) {
		return nil, true, 0
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		return nil, true, 0
	}
	return httpWindowKeysForWithBody(method, path, m.Spec.HTTPReq.Body), false, 0
}

// ensureHTTPWindowCohort guarantees that every off-heap unfiltered HTTP/1 mock
// matching input's exact pathKey and coarse idKey(method, path) is resident
// before any HTTP pass runs. If urlNoise or envrewrite is active, or if an
// Expect: 100-continue refusal check hits a deferred giant cohort (whose
// accepted mocks must be visible to refusedOrderPool), HTTP/1 is auto-pinned
// resident for the rest of the set.
func (h *HTTP) ensureHTTPWindowCohort(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) ([]string, error) {
	if mockDb == nil || !integrations.WindowKindActive(mockDb, models.HTTP) {
		return nil, nil
	}
	if len(urlNoise) > 0 {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "urlNoise"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if envrewrite.Active(ctx) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "envrewrite"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if input == nil || input.url == nil {
		return nil, nil
	}
	keys := httpWindowKeysForWithBodyBytes(input.method, input.url.Path, input.body)
	if err := integrations.EnsureWindowCohort(mockDb, models.HTTP, keys...); err != nil {
		return nil, err
	}
	if expectContinueRefusedOnly(ctx) && len(keys) > 0 && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, keys[0]) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "expectContinueRefusedGiant"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return keys, nil
}

func mockOrderLess(a, b *models.Mock) bool {
	if a == nil || b == nil {
		return a != nil
	}
	if a.TestModeInfo.SortOrder != b.TestModeInfo.SortOrder {
		return a.TestModeInfo.SortOrder < b.TestModeInfo.SortOrder
	}
	return a.TestModeInfo.ID < b.TestModeInfo.ID
}

// outsideUsedOf returns a predicate reporting whether a recording name has
// already been served outside a test in the current staging (via either a
// keeping door or a delete door), unwrapping MockMemDb wrappers when needed.
func outsideUsedOf(db integrations.MockMemDb) func(string) bool {
	type outsideUsedReader interface{ OutsideUsed(string) bool }
	type baseProvider interface{ BaseMockDb() integrations.MockMemDb }
	cur := db
	for cur != nil {
		if ou, ok := cur.(outsideUsedReader); ok {
			return ou.OutsideUsed
		}
		bp, ok := cur.(baseProvider)
		if !ok {
			break
		}
		next := bp.BaseMockDb()
		if next == nil || next == cur {
			break
		}
		cur = next
	}
	return mockSpentOf(db)
}

// mergeHTTPGiantChunks yields bounded canonical chunks (size <= chunkSize) for
// a giant HTTP cohort (>4096) in exact MockManager tier order without wrapping
// mockDb:
//  1. perTest mocks (if supplied by the caller);
//  2. startup mocks (GetStartupMocks — strictly ahead of session mocks, never
//     interleaved with m.unfiltered's independent SortOrder space);
//  3. two-pointer merge of resident session mocks (GetSessionScopedMocks) and
//     off-heap giant-cohort mocks (StreamWindowOffHeapCohort, filtered through
//     WindowChunkFilter) in exact canonical (SortOrder, ID) order.
func mergeHTTPGiantChunks(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	isOT := false
	if otPool, _, ok := integrations.OutsideTestPool(mockDb, models.HTTP); ok && len(otPool) > 0 {
		resSession = otPool
		isOT = true
	}
	isSpent := outsideUsedOf(mockDb)

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	for _, m := range perTest {
		if !push(m) {
			return nil
		}
	}
	seenStartup := make(map[*models.Mock]struct{}, len(startup))
	var deferredSpent []*models.Mock
	for _, m := range startup {
		if m == nil {
			continue
		}
		seenStartup[m] = struct{}{}
		if isOT && m.Name != "" && isSpent(m.Name) {
			deferredSpent = append(deferredSpent, m)
			continue
		}
		if !push(m) {
			return nil
		}
	}

	// Filter resident session mocks to HTTP only (preserving canonical tree order).
	// Outside a test, defer already-spent resident mocks until after off-heap
	// unspent chunks so unused off-heap recordings always rank before spent
	// resident recordings (matching OutsideTestPool unused-first order).
	resHTTP := make([]*models.Mock, 0, len(resSession))
	for _, m := range resSession {
		if m == nil || m.Kind != models.HTTP {
			continue
		}
		if _, dup := seenStartup[m]; dup {
			continue
		}
		if isOT && m.Name != "" && isSpent(m.Name) {
			deferredSpent = append(deferredSpent, m)
			continue
		}
		resHTTP = append(resHTTP, m)
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			for ri < len(resHTTP) && mockOrderLess(resHTTP[ri], om) {
				if !push(resHTTP[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(resHTTP) {
		if !push(resHTTP[ri]) {
			break
		}
		ri++
	}
	for _, sm := range deferredSpent {
		if stopped || !push(sm) {
			break
		}
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantByReqTime streams all candidate HTTP mocks (perTest, startup,
// resident session, and off-heap giant cohort) in exact record order
// (recordedBefore: ReqTimestampMock) for stateful cursor resolution.
// Unlike mergeHTTPGiantChunks (which orders by SortOrder and moves served
// resident mocks to the end), merging by ReqTimestampMock keeps SortOrder-bumped
// resident mocks in their original recorded slot so cursor index N always picks
// the exact N-th recording in record order without bulk-inserting the cohort.
func mergeHTTPGiantByReqTime(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}

	// Collect all in-memory HTTP candidates (perTest + startup + resident session)
	// deduplicated by name and sorted by recordedBefore (ReqTimestampMock).
	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenInMem[om.Name]; dup {
					continue
				}
			}
			for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
				if !push(inMem[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(inMem) {
		if !push(inMem[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}

// mergeHTTPGiantStagedByReqTime streams ALL staged HTTP mocks for a giant
// cohort (perTest, startup, resident session, stagedOf(mockDb) including spent
// or unoffered resident mocks, and raw unfiltered off-heap staged mocks via
// StreamWindowOffHeapCohortStaged) in exact record order (recordedBefore) for
// exact-serving stateful sequence walks.
func mergeHTTPGiantStagedByReqTime(mockDb integrations.MockMemDb, perTest []*models.Mock, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	startup, err := mockDb.GetStartupMocks()
	if err != nil {
		return err
	}
	resSession, err := mockDb.GetSessionScopedMocks()
	if err != nil {
		return err
	}
	if otPool, _, isOT := integrations.OutsideTestPool(mockDb, models.HTTP); isOT && len(otPool) > 0 {
		resSession = otPool
	}
	stagedRes := stagedOf(mockDb)

	seenInMem := make(map[string]struct{}, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	inMem := make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
	addInMem := func(list []*models.Mock) {
		for _, m := range list {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if m.Name != "" {
				if _, dup := seenInMem[m.Name]; dup {
					continue
				}
				seenInMem[m.Name] = struct{}{}
			}
			inMem = append(inMem, m)
		}
	}
	addInMem(perTest)
	addInMem(startup)
	addInMem(resSession)
	addInMem(stagedRes)
	sort.SliceStable(inMem, func(i, j int) bool {
		return recordedBefore(inMem[i], inMem[j])
	})

	buf := make([]*models.Mock, 0, chunkSize)
	stopped := false
	flush := func() bool {
		if len(buf) == 0 {
			return true
		}
		ok := visit(buf)
		buf = buf[:0]
		if !ok {
			stopped = true
		}
		return ok
	}
	push := func(m *models.Mock) bool {
		if m == nil {
			return true
		}
		buf = append(buf, m)
		if len(buf) >= chunkSize {
			return flush()
		}
		return true
	}

	ri := 0
	if err := integrations.StreamWindowOffHeapCohortStaged(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenInMem[om.Name]; dup {
					continue
				}
			}
			for ri < len(inMem) && !recordedBefore(om, inMem[ri]) {
				if !push(inMem[ri]) {
					return false
				}
				ri++
			}
			if !push(om) {
				return false
			}
		}
		return true
	}); err != nil {
		return err
	}
	for !stopped && ri < len(inMem) {
		if !push(inMem[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}
