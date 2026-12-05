package http

import (
	"context"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

const httpWindowCoarsePrefix = "I\x00"

func init() {
	integrations.RegisterWindowKeyExtractor(models.HTTP, extractHTTPWindowKeys)
}

func httpWindowCoarseKey(method, path string) string {
	return httpWindowCoarsePrefix + idKey(method, path)
}

// extractHTTPWindowKeys classifies an HTTP/1 mock for Pass-2 unfiltered disk
// windowing (N2). Mocks carrying variables, learned URL places, OpenAtStop
// faults, config/session lifetime (including recordOne passthrough mocks),
// unparseable URLs, or registered models.RegisterWindowPin predicates (such as
// enterprise SQS mocks) stay permanently pinned resident.
//
// All other HTTP/1 mocks are indexed under the exact idKey(method, path) from
// lax_keyed.go (a strict superset of pathKey(method, path) that also groups
// dynamic ID segments like /orders/123 and /orders/456 together).
func extractHTTPWindowKeys(m *models.Mock) (windowKeys []string, pinned bool, protoFlags uint8) {
	if m == nil || m.Spec.HTTPReq == nil {
		return nil, true, 0
	}
	if hasVariables(m) || learnsURL(m) || isOpenAtStop(m) {
		return nil, true, 0
	}
	method, path, ok := indexedRequest(m)
	if !ok {
		return nil, true, 0
	}
	return []string{httpWindowCoarseKey(method, path)}, false, 0
}

// ensureHTTPWindowCohort guarantees that every off-heap unfiltered HTTP/1 mock
// matching input's coarse idKey(method, path) is resident before any HTTP pass
// runs (H3, H4/B2, H6, H7, H8, H14). If urlNoise is non-empty, HTTP/1 is
// auto-pinned resident for the rest of the set (N2).
func (h *HTTP) ensureHTTPWindowCohort(_ context.Context, mockDb integrations.MockMemDb, input *req, urlNoise []string) (string, error) {
	if mockDb == nil || !integrations.WindowKindActive(mockDb, models.HTTP) {
		return "", nil
	}
	if len(urlNoise) > 0 {
		if err := integrations.PinWindowKind(mockDb, models.HTTP, "urlNoise"); err != nil {
			return "", err
		}
		return "", nil
	}
	if input == nil || input.url == nil {
		return "", nil
	}
	key := httpWindowCoarseKey(input.method, input.url.Path)
	if err := integrations.EnsureWindowCohort(mockDb, models.HTTP, key); err != nil {
		return "", err
	}
	return key, nil
}
