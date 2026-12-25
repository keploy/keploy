package proxy

import (
	"fmt"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
)

// DynamicScopeKey implements integrations.DynamicScopeKeyReader so per-run
// dynamicval echo bindings and one-per-set notices stay scoped to the active
// worker/process across fresh per-connection views and HoldToRound wrappers,
// and isolate parallel workers and test reruns sharing one MockManager.
func (s *scopedMockDb) DynamicScopeKey() string {
	if s == nil {
		return ""
	}
	switch {
	case s.live:
		if sc := starts.Default.Scope(s.pid); sc != "" {
			return "live:" + sc
		}
		return fmt.Sprintf("live:pid:%d", s.pid)
	case s.src != nil:
		if sc := s.current().scope; sc != "" {
			return sc
		}
	}
	return integrations.DynamicScopeKeyOf(s.MockMemDb)
}

// DynamicScopeKey implements integrations.DynamicScopeKeyReader so per-test
// dynamicval echo bindings isolate each ServeExactTest attempt (including
// A -> B -> A reruns and distinct tests sharing one MockManager).
func (m *MockManager) DynamicScopeKey() string {
	if m == nil {
		return ""
	}
	if v := m.exactView(); v != nil && v.test != "" {
		return fmt.Sprintf("exact:%d", v.gen)
	}
	return ""
}

// DynamicScopeKey implements integrations.DynamicScopeKeyReader by consulting
// the held view first (preserving the call's exact test attempt generation) and
// otherwise forwarding to the underlying MockManager.
func (h *heldScope) DynamicScopeKey() string {
	if h == nil {
		return ""
	}
	if v := h.readView(); v != nil && v.test != "" {
		return fmt.Sprintf("exact:%d", v.gen)
	}
	return integrations.DynamicScopeKeyOf(h.MockManager)
}

var (
	_ integrations.DynamicScopeKeyReader = (*MockManager)(nil)
	_ integrations.DynamicScopeKeyReader = (*scopedMockDb)(nil)
	_ integrations.DynamicScopeKeyReader = (*heldScope)(nil)
)
