package proxy

import "go.keploy.io/server/v3/pkg/agent/proxy/integrations"

// IsWorkerScopeMock implements integrations.WorkerScopeMockChecker so parsers
// caching the outside-of-test pool mark worker-scope recordings served between
// tests as used (last answer repeats) rather than deleted.
func (m *MockManager) IsWorkerScopeMock(name string) bool {
	if m == nil || name == "" {
		return false
	}
	v := m.exactView()
	return v != nil && v.isWorker(name) && !v.isSkippedRead(name)
}

func (h *heldScope) IsWorkerScopeMock(name string) bool {
	if h == nil || name == "" {
		return false
	}
	v := h.readView()
	return v != nil && v.isWorker(name) && !v.isSkippedRead(name)
}

func (s *scopedMockDb) IsWorkerScopeMock(name string) bool {
	if s == nil {
		return false
	}
	return integrations.IsWorkerScopeMock(s.MockMemDb, name)
}

func (m *MockManager) IsSkippedWorkerMock(name string) bool {
	if m == nil || name == "" {
		return false
	}
	v := m.exactView()
	return v != nil && v.isSkippedRead(name)
}

func (h *heldScope) IsSkippedWorkerMock(name string) bool {
	if h == nil || name == "" {
		return false
	}
	v := h.readView()
	return v != nil && v.isSkippedRead(name)
}

func (s *scopedMockDb) IsSkippedWorkerMock(name string) bool {
	if s == nil {
		return false
	}
	return integrations.IsSkippedWorkerMock(s.MockMemDb, name)
}

func (m *MockManager) IsOutsidePoolUsed(name string) bool {
	if m == nil || name == "" {
		return false
	}
	if v := m.exactView(); v != nil {
		e := v.epoch.Load()
		return v.outside != nil && v.outside.anyOutsidePoolUsed(e) && v.outside.consumedOutsidePool(name, e)
	}
	if m.exact.unscopedKeptUsedN.Load() == 0 {
		return false
	}
	m.exact.unscopedSpentMu.RLock()
	_, ok := m.exact.unscopedKeptUsed[name]
	m.exact.unscopedSpentMu.RUnlock()
	return ok
}

func (h *heldScope) IsOutsidePoolUsed(name string) bool {
	if h == nil || name == "" {
		return false
	}
	v := h.readView()
	if v == nil {
		if h.MockManager == nil {
			return false
		}
		return h.MockManager.IsOutsidePoolUsed(name)
	}
	if v.outside == nil {
		return false
	}
	e := v.epoch.Load()
	return v.outside.anyOutsidePoolUsed(e) && v.outside.consumedOutsidePool(name, e)
}

func (s *scopedMockDb) IsOutsidePoolUsed(name string) bool {
	if s == nil {
		return false
	}
	return integrations.IsOutsidePoolUsed(s.MockMemDb, name)
}

var (
	_ integrations.WorkerScopeMockChecker = (*MockManager)(nil)
	_ integrations.WorkerScopeMockChecker = (*heldScope)(nil)
	_ integrations.WorkerScopeMockChecker = (*scopedMockDb)(nil)
	_ integrations.OutsidePoolUsedChecker = (*MockManager)(nil)
	_ integrations.OutsidePoolUsedChecker = (*heldScope)(nil)
	_ integrations.OutsidePoolUsedChecker = (*scopedMockDb)(nil)
)
