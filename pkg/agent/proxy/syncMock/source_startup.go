package manager

import "go.keploy.io/server/v3/pkg/models"

// sources is what SetSourceOf tells a manager whose mocks come from several sources.
type sources struct {
	of func(*models.Mock) string
}

// SetSourceOf decides start-up per source (a pod incarnation) named by of, "" when unknown; signal its requests with SetFirstRequestSignaledFrom.
func (m *SyncMockManager) SetSourceOf(of func(*models.Mock) string) {
	if of == nil {
		m.sourceOf.Store(nil)
		return
	}
	m.sourceOf.Store(&sources{of: of})
}

// SetFirstRequestSignaledFrom is SetFirstRequestSignaled for a request of src, named as SetSourceOf names its mocks.
func (m *SyncMockManager) SetFirstRequestSignaledFrom(src string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.firstReqSeen = true
	if src == "" {
		m.srcUnattributed = true
		return
	}
	if m.srcStarted == nil {
		m.srcStarted = make(map[string]struct{})
	}
	m.srcStarted[src] = struct{}{}
}

// ForgetSource lets go of src once its captures have drained.
func (m *SyncMockManager) ForgetSource(src string) {
	m.mu.Lock()
	delete(m.srcStarted, src)
	m.mu.Unlock()
}

// mockSource names the source mock came from, "" when the manager cannot tell.
func (m *SyncMockManager) mockSource(mock *models.Mock) string {
	s := m.sourceOf.Load()
	if s == nil || mock == nil {
		return ""
	}
	return s.of(mock)
}

// bootingLocked reports whether src signalled no request yet, while every request signalled named its source. Under mu.
func (m *SyncMockManager) bootingLocked(src string) bool {
	if src == "" || m.srcUnattributed {
		return false
	}
	_, started := m.srcStarted[src]
	return !started
}
