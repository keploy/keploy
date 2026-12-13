package manager

import (
	"sort"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

// maxUndecided bounds the mocks held for their source's first request; past it a mock goes the way it did without sources.
var maxUndecided = 1 << 16

// sources is what SetSourceOf tells a manager whose mocks come from several sources.
type sources struct {
	of func(*models.Mock) string
}

// undecidedMock is a late-window manager's mock that may be a boot one or its source's first request's (decideUndecided).
type undecidedMock struct {
	src  string
	mock *models.Mock
}

// SetSourceOf decides start-up per source (a pod incarnation) named by of, exactly as its requests are signalled, "" when unknown; nil turns it off.
func (m *SyncMockManager) SetSourceOf(of func(*models.Mock) string) {
	if of != nil {
		m.sourceOf.Store(&sources{of: of})
		return
	}
	m.sourceOf.Store(nil)
	m.mu.Lock()
	m.undecidedToBufferLocked()
	m.mu.Unlock()
}

// SetSourcesReadThrough, which a late-window manager should wire, decides a held mock once readThrough(at) says every request begun by at was signalled; without it the mock waits for StaleHorizon and goes out after its pod's first request's.
func (m *SyncMockManager) SetSourcesReadThrough(readThrough func(at time.Time) bool) {
	if readThrough == nil {
		m.srcReadThrough.Store(nil)
		return
	}
	m.srcReadThrough.Store(&readThrough)
}

// SetFirstRequestSignaledFrom signals a request of src (named as SetSourceOf names it) begun at at, zero when unknown; src "" ends per-source start-up for the recording.
func (m *SyncMockManager) SetFirstRequestSignaledFrom(src string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.firstReqSeen = true
	if src == "" {
		m.srcUnattributed = true
		m.undecidedToBufferLocked()
		return
	}
	first, ok := m.srcFirst[src]
	switch {
	case ok && first.IsZero():
		return
	case !ok || at.IsZero() || at.Before(first):
		first = at
	default:
		return
	}
	if m.srcFirst == nil {
		m.srcFirst = make(map[string]time.Time)
	}
	m.srcFirst[src] = first
	m.decideSourceLocked(src, first)
}

// ForgetSource lets go of src once its captures have drained.
func (m *SyncMockManager) ForgetSource(src string) {
	m.mu.Lock()
	delete(m.srcFirst, src)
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

// sourceDecisionLocked reports whether mock of src is a boot one (boot), or may still be its source's first request's (hold). Under mu.
func (m *SyncMockManager) sourceDecisionLocked(src string, mock *models.Mock) (boot, hold bool) {
	if src == "" || m.srcUnattributed {
		return false, false
	}
	at := mock.Spec.ReqTimestampMock
	first, signalled := m.srcFirst[src]
	switch {
	case signalled && (first.IsZero() || at.IsZero() || !at.Before(first)):
		return false, false
	case !m.windowsOpenLate:
		return true, false
	}
	// One no window owns rides the buffer as without sources, keeping its place among its connection's calls.
	return false, !at.IsZero() && !ownedByNoWindow(mock)
}

// holdUndecidedLocked holds mock of src, in request order, until decideSourceLocked or decideUndecided decides it. Under mu.
func (m *SyncMockManager) holdUndecidedLocked(src string, mock *models.Mock) bool {
	if len(m.undecided) >= maxUndecided {
		return false
	}
	at := mock.Spec.ReqTimestampMock
	i := sort.Search(len(m.undecided), func(i int) bool { return at.Before(m.undecided[i].mock.Spec.ReqTimestampMock) })
	m.undecided = append(m.undecided, undecidedMock{})
	copy(m.undecided[i+1:], m.undecided[i:])
	m.undecided[i] = undecidedMock{src: src, mock: mock}
	if m.undecidedOf == nil {
		m.undecidedOf = make(map[string]int)
	}
	m.undecidedOf[src]++
	return true
}

// decideSourceLocked buffers src's held mocks requested at or after its first request, or all when that time is unknown. Under mu.
func (m *SyncMockManager) decideSourceLocked(src string, first time.Time) {
	if m.undecidedOf[src] == 0 {
		return
	}
	k := 0
	for _, u := range m.undecided {
		if u.src == src && (first.IsZero() || !u.mock.Spec.ReqTimestampMock.Before(first)) {
			m.buffer = append(m.buffer, u.mock)
			m.undecidedOf[src]--
			continue
		}
		m.undecided[k] = u
		k++
	}
	if m.undecidedOf[src] == 0 {
		delete(m.undecidedOf, src)
	}
	clear(m.undecided[k:])
	m.undecided = m.undecided[:k]
}

// undecidedToBufferLocked buffers every held mock, as a manager without sources would have. Under mu.
func (m *SyncMockManager) undecidedToBufferLocked() {
	if len(m.undecided) == 0 {
		return
	}
	for _, u := range m.undecided {
		m.buffer = append(m.buffer, u.mock)
	}
	clear(m.undecided)
	m.undecided = m.undecided[:0]
	m.undecidedOf = nil
}

// decideUndecided sends as boot mocks those held past StaleHorizon or readThrough, or all when final.
func (m *SyncMockManager) decideUndecided(final bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if len(m.undecided) == 0 {
		m.mu.Unlock()
		return
	}
	var through time.Time
	if rt := m.srcReadThrough.Load(); rt != nil && !final {
		ats := make([]time.Time, len(m.undecided))
		for i, u := range m.undecided {
			ats[i] = u.mock.Spec.ReqTimestampMock
		}
		m.mu.Unlock()
		for _, at := range ats {
			if !(*rt)(at) {
				break
			}
			through = at
		}
		m.mu.Lock()
	}
	cutoff := m.now().Add(-StaleHorizon)
	bound, closed := m.outChanStatus()
	type boot struct {
		mock *models.Mock
		id   uint64
	}
	var sends []boot
	k := 0
	for _, u := range m.undecided {
		at := u.mock.Spec.ReqTimestampMock
		if !final && !at.Before(cutoff) && (through.IsZero() || at.After(through)) {
			m.undecided[k] = u
			k++
			continue
		}
		if m.undecidedOf[u.src]--; m.undecidedOf[u.src] <= 0 {
			delete(m.undecidedOf, u.src)
		}
		u.mock.TestModeInfo.IsStartup = true
		if bound || closed {
			sends = append(sends, boot{u.mock, m.noteSendingAt(at)})
		} else {
			m.buffer = append(m.buffer, u.mock)
		}
	}
	clear(m.undecided[k:])
	m.undecided = m.undecided[:k]
	m.mu.Unlock()
	for _, b := range sends {
		m.send(b.mock, "", func(bool) { m.sentID(b.id) })
	}
}
