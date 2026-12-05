package http

import (
	"context"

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
// windowing (N2). Mocks carrying variables, learned URL places, OpenAtStop
// faults, type:config (including recordOne passthrough mocks), unparseable
// URLs, or registered models.RegisterWindowPin predicates (such as enterprise
// SQS mocks) stay permanently pinned resident.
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
	if hasVariables(m) || learnsURL(m) || isOpenAtStop(m) {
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
// before any HTTP pass runs (H3, H4/B2, H6, H7, H8, H14). If urlNoise is
// non-empty, HTTP/1 is auto-pinned resident for the rest of the set (N2).
func (h *HTTP) ensureHTTPWindowCohort(_ context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) ([]string, error) {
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

// giantChunkMockDb is a lightweight transient MockMemDb wrapper used ONLY when
// an HTTP cohort exceeds giantCohortThreshold (>4096 mocks). It presents one
// canonical-order chunk of resident+off-heap unfiltered mocks at a time while
// delegating all writes/consumes to inner (calling AdmitWindowMock on the
// single winning mock first so only the served winner enters resident trees).
type giantChunkMockDb struct {
	integrations.MockMemDb
	chunk []*models.Mock
}

func (g *giantChunkMockDb) BaseMockDb() integrations.MockMemDb { return g.MockMemDb }

func (g *giantChunkMockDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return g.chunk, nil
}

func (g *giantChunkMockDb) GetSessionMocks() ([]*models.Mock, error) {
	return g.chunk, nil
}

func (g *giantChunkMockDb) GetUnFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if kind == models.HTTP {
		return g.chunk, nil
	}
	return nil, nil
}

func (g *giantChunkMockDb) UpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	_ = integrations.AdmitWindowMock(g.MockMemDb, old)
	return g.MockMemDb.UpdateUnFilteredMock(old, new)
}

func (g *giantChunkMockDb) DeleteUnFilteredMock(mock models.Mock) bool {
	_ = integrations.AdmitWindowMock(g.MockMemDb, &mock)
	return g.MockMemDb.DeleteUnFilteredMock(mock)
}

// Implement WindowBackstop on giantChunkMockDb with HasDeferredGiantCohort=false
// and EnsureWindowCohort=nil so matchCascade evaluates the transient chunk
// directly without re-entering giant-cohort streaming.
func (g *giantChunkMockDb) BeginWindowCall() func() { return func() {} }
func (g *giantChunkMockDb) EnsureWindowCohort(models.Kind, ...string) error {
	return nil
}
func (g *giantChunkMockDb) HasDeferredGiantCohort(models.Kind, ...string) bool {
	return false
}
func (g *giantChunkMockDb) StreamWindowOffHeapCohort(models.Kind, []string, int, func([]*models.Mock) bool) error {
	return nil
}
func (g *giantChunkMockDb) AdmitWindowMock(mk *models.Mock) error {
	return integrations.AdmitWindowMock(g.MockMemDb, mk)
}
func (g *giantChunkMockDb) WindowKindActive(models.Kind) bool { return false }
func (g *giantChunkMockDb) WindowMissAnnotation(kind models.Kind) string {
	return integrations.WindowMissAnnotation(g.MockMemDb, kind)
}
func (g *giantChunkMockDb) WindowTotalByKind(kind models.Kind) int {
	return integrations.WindowTotalByKind(g.MockMemDb, kind)
}
func (g *giantChunkMockDb) WindowGlobalPoolMeta(kind models.Kind) any {
	return integrations.WindowGlobalPoolMeta(g.MockMemDb, kind)
}
func (g *giantChunkMockDb) PinWindowKind(kind models.Kind, reason string) error {
	return integrations.PinWindowKind(g.MockMemDb, kind, reason)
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

// mergeHTTPGiantChunks merges resident HTTP unfiltered mocks with streamed
// off-heap giant-cohort chunks in exact canonical (SortOrder, ID) order,
// delivering bounded slices of size <= chunkSize to visit.
func mergeHTTPGiantChunks(mockDb integrations.MockMemDb, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if chunkSize <= 0 {
		chunkSize = 2048
	}
	var resident []*models.Mock
	if bk, ok := mockDb.(interface {
		GetUnFilteredMocksByKind(models.Kind) ([]*models.Mock, error)
	}); ok {
		res, err := bk.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			return err
		}
		resident = res
	} else {
		res, err := mockDb.GetUnFilteredMocks()
		if err != nil {
			return err
		}
		for _, m := range res {
			if m != nil && m.Kind == models.HTTP {
				resident = append(resident, m)
			}
		}
	}

	ri := 0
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

	if err := integrations.StreamWindowOffHeapCohort(mockDb, models.HTTP, keys, chunkSize, func(offChunk []*models.Mock) bool {
		for _, om := range offChunk {
			for ri < len(resident) && mockOrderLess(resident[ri], om) {
				if !push(resident[ri]) {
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
	for !stopped && ri < len(resident) {
		if !push(resident[ri]) {
			break
		}
		ri++
	}
	if !stopped {
		flush()
	}
	return nil
}
