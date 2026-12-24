package http

import (
	"context"
	"sort"
	"strings"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
)

const (
	httpWindowExactPrefix  = "P\x00"
	httpWindowCoarsePrefix = "I\x00"
)

func init() {
	integrations.RegisterWindowKeyExtractor(models.HTTP, extractHTTPWindowKeys)
	integrations.RegisterWindowStreamingKind(models.HTTP)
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

// extractHTTPWindowKeys classifies an HTTP/1 mock for bounded unfiltered disk
// windowing. Mocks carrying variables, learned URL places, OpenAtStop
// faults, Expect: 100-continue refusals, recordOne passthrough mocks, CORS
// OPTIONS preflights, unparseable URLs, or registered models.RegisterWindowPin
// predicates (such as enterprise SQS mocks) stay permanently pinned resident.
// Regular type:config / session / legacy HTTP mocks with normal method+URL are
// key-indexed and lazily admitted on demand.
//
// All other HTTP/1 mocks are indexed under BOTH exact pathKey(method, path)
// and coarse idKey(method, path) from lax_keyed.go (grouping dynamic ID
// segments like /orders/123 and /orders/456 together while keeping exact-path
// cohorts small even when a coarse dynamic template exceeds 4,096 mocks).
func extractHTTPWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, true, 0
	}
	if m.Spec.Metadata["passthrough"] != "" || strings.EqualFold(string(m.Spec.HTTPReq.Method), "OPTIONS") {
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
// before any HTTP pass runs. If urlNoise or envrewrite is active, or if an
// Expect: 100-continue refusal check hits a deferred giant cohort (whose
// accepted mocks must be visible to refusedOrderPool), HTTP/1 is auto-pinned
// resident for the rest of the set.
func (h *HTTP) ensureHTTPWindowCohort(ctx context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) ([]string, error) {
	return h.ensureHTTPWindowCohortFlags(ctx, mockDb, input, len(urlNoise) > 0)
}

func (h *HTTP) ensureHTTPWindowCohortFlags(ctx context.Context, mockDb integrations.MockMemDb, input *req, hasURLNoise bool) ([]string, error) {
	if mockDb == nil || !integrations.WindowKindActive(mockDb, models.HTTP) {
		return nil, nil
	}
	if hasURLNoise {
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
	keys := httpWindowKeysFor(input.method, input.url.Path)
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

// ensureHTTPWindowCohortForLearn admits matching off-heap HTTP cohorts before
// record's full-round learn pass; if the cohort was deferred as giant, HTTP is
// pinned via LoadKindWithIdx (LoadAll=0) so learn.Pair and full-round indexes
// observe the complete candidate set.
func (h *HTTP) ensureHTTPWindowCohortForLearn(ctx context.Context, mockDb integrations.MockMemDb, input *req, hasURLNoise bool) ([]string, error) {
	keys, err := h.ensureHTTPWindowCohortFlags(ctx, mockDb, input, hasURLNoise)
	if err != nil {
		return nil, err
	}
	if len(keys) > 0 && integrations.HasDeferredGiantCohort(mockDb, models.HTTP, keys...) {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "learnGiantCohort"); err != nil {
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

	// Load startup and resident session mocks inside the first off-heap
	// callback (after StreamWindowOffHeapCohort has fixed its off-heap index
	// snapshot) or after the stream if no callbacks fired, so a concurrent
	// AdmitServedMock cannot fall between the resident read and disk stream.
	var (
		resLoaded bool
		resErr    error
		resHTTP   []*models.Mock
		seenName  map[string]struct{}
		ri        int
	)
	loadResidentOnce := func() bool {
		if resLoaded {
			return !stopped
		}
		resLoaded = true
		startup, err := mockDb.GetStartupMocks()
		if err != nil {
			resErr = err
			stopped = true
			return false
		}
		resSession, err := mockDb.GetSessionScopedMocks()
		if err != nil {
			resErr = err
			stopped = true
			return false
		}
		seenStartup := make(map[*models.Mock]struct{}, len(startup))
		seenName = make(map[string]struct{}, len(startup)+len(resSession))
		for _, m := range startup {
			if m == nil {
				continue
			}
			seenStartup[m] = struct{}{}
			if m.Name != "" {
				seenName[m.Name] = struct{}{}
			}
			if !push(m) {
				return false
			}
		}
		resHTTP = make([]*models.Mock, 0, len(resSession))
		for _, m := range resSession {
			if m == nil || m.Kind != models.HTTP {
				continue
			}
			if _, dup := seenStartup[m]; dup {
				continue
			}
			if m.Name != "" {
				seenName[m.Name] = struct{}{}
			}
			resHTTP = append(resHTTP, m)
		}
		return true
	}

	// The merge is by (SortOrder, ID), so the off-heap stream must come in
	// that canonical order too: in timestamp mode every in-window mock
	// (SortOrder < 0) ahead of every out-of-window one. Record order is for
	// the cursor walks alone (mergeHTTPGiantByReqTime).
	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		if !loadResidentOnce() {
			return false
		}
		for _, om := range offChunk {
			if om != nil && om.Name != "" {
				if _, dup := seenName[om.Name]; dup {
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
	}); err != nil {
		return err
	}
	if resErr != nil {
		return resErr
	}
	if !resLoaded {
		if !loadResidentOnce() {
			return resErr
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

	var (
		resLoaded bool
		resErr    error
		seenInMem map[string]struct{}
		inMem     []*models.Mock
		ri        int
	)
	loadResidentOnce := func() bool {
		if resLoaded {
			return !stopped
		}
		resLoaded = true
		startup, err := mockDb.GetStartupMocks()
		if err != nil {
			resErr = err
			stopped = true
			return false
		}
		resSession, err := mockDb.GetSessionScopedMocks()
		if err != nil {
			resErr = err
			stopped = true
			return false
		}
		seenInMem = make(map[string]struct{}, len(perTest)+len(startup)+len(resSession))
		inMem = make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession))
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
		return true
	}

	if err := integrations.StreamWindowOffHeapCohortByReqTime(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		if !loadResidentOnce() {
			return false
		}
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
	if resErr != nil {
		return resErr
	}
	if !resLoaded {
		if !loadResidentOnce() {
			return resErr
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

	var (
		resLoaded bool
		resErr    error
		seenInMem map[string]struct{}
		inMem     []*models.Mock
		ri        int
	)
	loadResidentOnce := func() bool {
		if resLoaded {
			return !stopped
		}
		resLoaded = true
		startup, err := mockDb.GetStartupMocks()
		if err != nil {
			resErr = err
			stopped = true
			return false
		}
		resSession, err := mockDb.GetSessionScopedMocks()
		if err != nil {
			resErr = err
			stopped = true
			return false
		}
		stagedRes := stagedOf(mockDb)
		seenInMem = make(map[string]struct{}, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
		inMem = make([]*models.Mock, 0, len(perTest)+len(startup)+len(resSession)+len(stagedRes))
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
		return true
	}

	if err := integrations.StreamWindowOffHeapCohortStagedByReqTime(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		if !loadResidentOnce() {
			return false
		}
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
	if resErr != nil {
		return resErr
	}
	if !resLoaded {
		if !loadResidentOnce() {
			return resErr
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
