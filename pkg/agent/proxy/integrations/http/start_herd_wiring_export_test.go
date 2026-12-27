package http

import "go.keploy.io/server/v3/pkg/agent/proxy/integrations"

// SetStartHerdDisabledForTest toggles start-herd miss coalescing on an HTTP
// parser instance so differential tests can compare the shared fast path
// against the unshared full path on identical stores and request streams.
func SetStartHerdDisabledForTest(h integrations.Integrations, disabled bool) {
	if hp, ok := h.(*HTTP); ok && hp != nil {
		hp.disableStartHerd.Store(disabled)
	}
}
