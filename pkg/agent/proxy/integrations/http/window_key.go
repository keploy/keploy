package http

import (
	"context"
	"sort"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpWindowExactPrefix  = "P\x00"
	httpWindowCoarsePrefix = "I\x00"
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.HTTP, extractHTTPWindowKeys)
}

func httpWindowExactKey(method, path string) string {
	return httpWindowExactPrefix + pathKey(method, path)
}

func httpWindowCoarseKey(method, path string) string {
	return httpWindowCoarsePrefix + idKey(method, path)
}

func httpWindowKeysFor(method, path string) []string {
	exact := httpWindowExactKey(method, path)
	coarse := httpWindowCoarseKey(method, path)
	if exact == coarse {
		return []string{exact}
	}
	return []string{exact, coarse}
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
	if hasVariables(m) || learnsURL(m) || isOpenAtStop(m) || isExpectContinueRefused(m) {
		return nil, true, 0
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		return nil, true, 0
	}
	return httpWindowKeysFor(method, path), false, 0
}

// ensureHTTPWindowCohort guarantees that every off-heap unfiltered HTTP/1 mock
// matching input's exact pathKey and coarse idKey(method, path) is resident
// before any HTTP pass runs (for normal cohorts <= 4,096). When urlNoise is
// active, HTTP/1 is auto-pinned resident for the rest of the set.
//
// Active env rewrites and Expect: 100-continue refusal probes hitting deferred
// giant cohorts never pin models.HTTP resident: unchanged-path calls hit the
// admitted cohort on the keyed fast path, while keyed misses and refusal-order
// checks stream off-heap HTTP mocks in bounded chunks.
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
	if input == nil || input.url == nil {
		return nil, nil
	}
	keys := httpWindowKeysFor(input.method, input.url.Path)
	if err := integrations.EnsureWindowCohort(mockDb, models.HTTP, keys...); err != nil {
		return nil, err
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
	for _, m := range startup {
		if m == nil {
			continue
		}
		seenStartup[m] = struct{}{}
		if !push(m) {
			return nil
		}
	}

	// Filter resident session mocks to HTTP only (preserving canonical tree order).
	resHTTP := make([]*models.Mock, 0, len(resSession))
	seenResNames := make(map[string]struct{}, len(startup)+len(resSession))
	for _, m := range startup {
		if m != nil && m.Name != "" {
			seenResNames[m.Name] = struct{}{}
		}
	}
	for _, m := range resSession {
		if m == nil || m.Kind != models.HTTP {
			continue
		}
		if _, dup := seenStartup[m]; dup {
			continue
		}
		if m.Name != "" {
			seenResNames[m.Name] = struct{}{}
		}
		resHTTP = append(resHTTP, m)
	}

	ri := 0
	mergeOffChunk := func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenResNames[om.Name]; dup {
					continue
				}
			}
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
	}
	if len(keys) > 0 {
		if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, mergeOffChunk); err != nil {
			return err
		}
	} else {
		if err := integrations.StreamWindowOffHeapKind(mockDb, models.HTTP, chunkSize, mergeOffChunk); err != nil {
			return err
		}
	}
	for !stopped && ri < len(resHTTP) {
		if !push(resHTTP[ri]) {
			break
		}
		ri++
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
	mergeOffReqTime := func(offChunk []*models.Mock) bool {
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
	}
	if len(keys) > 0 {
		if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, mergeOffReqTime); err != nil {
			return err
		}
	} else {
		if err := integrations.StreamWindowOffHeapKindByReqTime(mockDb, models.HTTP, chunkSize, mergeOffReqTime); err != nil {
			return err
		}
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
	mergeOffStaged := func(offChunk []*models.Mock) bool {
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
	}
	if len(keys) > 0 {
		if err := integrations.StreamWindowOffHeapCohortStaged(mockDb, models.HTTP, keys, chunkSize, mergeOffStaged); err != nil {
			return err
		}
	} else {
		if err := integrations.StreamWindowOffHeapKindStagedByReqTime(mockDb, models.HTTP, chunkSize, mergeOffStaged); err != nil {
			return err
		}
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
