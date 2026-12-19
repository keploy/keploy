package proxy

import "go.keploy.io/server/v3/pkg/models"

// ReleaseSetMocks releases what the proxy built of the test set it last
// served that answers no call once the set is over, on the run's manager and
// on every worker's (MockManager.ReleaseSetMocks).
//
// The agent calls it as the next set's mocks begin to arrive. A replay that
// keeps the application and the agent alive across test sets uploads each
// set's mocks to the same agent, and the set it served is over by then: the
// replay has read its end. Kept until the next set's first staging, what it
// built of the set was in memory together with the next set's mocks for the
// whole of that upload, and an agent that holds one set ran out of memory on
// a replay's third.
//
// What can answer the application's calls before the next set's staging is
// kept, as the set boundary keeps it (MockManager.ResetForReplaySession): an
// application kept alive across the sets goes on calling, and a call that
// finds no recording is a hard miss, which crash-loops it. So are the
// stagings that replay the set on a worker started meanwhile.
func (p *Proxy) ReleaseSetMocks() {
	s := &p.instances
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	s.mu.RLock()
	mgrs := make([]*MockManager, 0, len(s.mgrs)+1)
	for _, wm := range s.mgrs {
		mgrs = append(mgrs, wm)
	}
	s.mu.RUnlock()
	if m := p.getMockManager(); m != nil {
		mgrs = append(mgrs, m)
	}
	for _, m := range mgrs {
		m.ReleaseSetMocks()
	}
}

// ReleaseSetMocks empties what the manager holds of the set it served that
// answers no call once the set is over: its per-test tier (a set's last test
// has run; the next test's staging fills it again; its carry-over mocks are
// parked for that staging), and what the parsers
// built of its tiers (WhenRestaged), which a call builds again from the tiers
// kept. The start-up and session tiers, the read-through store, the
// background recordings, the set's start and the window bits stay as they
// are, and with them what a staging may keep of them (an upload refused part
// way leaves the set published, and its next test retains them as before).
func (m *MockManager) ReleaseSetMocks() {
	// As a staging swaps a tier: after a re-arm of the set's start or a
	// test's opening (rearmMu), and with what serves calls by it (swapMu).
	m.rearmMu.Lock()
	m.swapMu.Lock()
	m.treesMu.Lock()
	old := m.filtered
	touched := make([]models.Kind, 0, len(m.filteredByKind))
	for k := range m.filteredByKind {
		touched = append(touched, k)
	}
	m.filtered = NewTreeDb(customComparator)
	m.filteredByKind = make(map[models.Kind]*TreeDb)
	m.statelessFiltered = make(map[models.Kind]map[string][]*models.Mock)
	m.treesMu.Unlock()
	// A carry-over mock of the tier may answer a call of the next window (a
	// delivery the set's last test caused): parked, as closing the window
	// parks it (CloseActiveTestWindow), for the next staging to offer. Each
	// is claimed out of the old tree first, so a call still holding it cannot
	// consume it too.
	if models.CarryOverRegistered() && old != nil {
		var carried []*models.Mock
		old.rangeValues(func(v interface{}) bool {
			if mk, ok := v.(*models.Mock); ok && mk != nil && models.IsCarryOver(mk) {
				carried = append(carried, mk)
			}
			return true
		})
		for _, mk := range carried {
			if old.deleteMock(mk.TestModeInfo, *mk) {
				m.closedCarryOver = append(m.closedCarryOver, mk)
			}
		}
	}
	m.swapMu.Unlock()
	m.rearmMu.Unlock()

	// A consumer caching the per-test tier by revision would go on serving
	// the released mocks.
	for _, k := range touched {
		m.bumpRevisionKind(k)
	}
	m.bumpRevisionAll()
	// What the parsers built of the set's tiers goes now (WhenRestaged); a
	// call made before the next staging builds it again from the tiers kept.
	m.letDerivedGo()
}
