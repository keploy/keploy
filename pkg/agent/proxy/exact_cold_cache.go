package proxy

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
)

type coldCacheNoticeKey struct {
	kind  models.Kind
	shape string
}

// coldCacheState holds the per-set cold-cache READ candidate cache, test
// ownership map, and once-per-set report notice ledger on MockManager.exact.
//
// Candidates for a given (rev, kind) are immutable once built so parsers can
// index them once per test set (keyed by ColdCacheSet.Rev) and reuse that
// index across every test case in the set without rebuilding on consumes or
// test open/close transitions.
type coldCacheState struct {
	rev atomic.Uint64

	mu           sync.Mutex
	ownerByMock  map[string]string
	testOrder    []string
	testOrderIdx map[string]int
	testStart    map[string]time.Time
	ownedByTest  map[string][]*models.Mock
	cacheRev     uint64
	byKind       map[models.Kind][]integrations.ColdCacheCandidate

	noticesMu sync.Mutex
	notices   map[coldCacheNoticeKey]*integrations.ColdCacheReadNotice
}

func (c *coldCacheState) reset() {
	c.mu.Lock()
	c.ownerByMock = nil
	c.testOrder = nil
	c.testOrderIdx = nil
	c.testStart = nil
	c.ownedByTest = nil
	c.byKind = nil
	c.cacheRev = 0
	c.rev.Add(1)
	c.mu.Unlock()

	c.noticesMu.Lock()
	c.notices = nil
	c.noticesMu.Unlock()
}

func (c *coldCacheState) invalidateCache() {
	c.mu.Lock()
	c.byKind = nil
	c.cacheRev = 0
	c.rev.Add(1)
	c.mu.Unlock()
}

func (c *coldCacheState) setOwners(ownerByMock map[string]string, testOrder []string) {
	c.mu.Lock()
	if len(ownerByMock) > 0 {
		c.ownerByMock = make(map[string]string, len(ownerByMock))
		for k, v := range ownerByMock {
			if k != "" && v != "" {
				c.ownerByMock[k] = v
			}
		}
	} else {
		c.ownerByMock = nil
	}
	c.testOrder = append([]string(nil), testOrder...)
	if len(testOrder) > 0 {
		c.testOrderIdx = make(map[string]int, len(testOrder))
		for i := len(testOrder) - 1; i >= 0; i-- {
			c.testOrderIdx[testOrder[i]] = i
		}
	} else {
		c.testOrderIdx = nil
	}
	c.byKind = nil
	c.cacheRev = 0
	c.rev.Add(1)
	c.mu.Unlock()

	c.noticesMu.Lock()
	c.notices = nil
	c.noticesMu.Unlock()
}

// noteTestOpened records a test's opening (even when it owns zero mocks) and
// its owned mocks so resident-only sets without an explicit SetColdCacheOwners
// map still know each test's relative order and owned recordings. Only bumps
// rev if owned contains a mock name not already present in the cached slice
// for its kind.
func (c *coldCacheState) noteTestOpened(test string, owned []*models.Mock) {
	if test == "" {
		return
	}
	c.mu.Lock()
	if c.testOrderIdx == nil {
		c.testOrderIdx = make(map[string]int)
	}
	if _, exists := c.testOrderIdx[test]; !exists {
		c.testOrderIdx[test] = len(c.testOrder)
		c.testOrder = append(c.testOrder, test)
	}
	if len(owned) == 0 {
		c.mu.Unlock()
		return
	}
	if c.ownerByMock == nil {
		c.ownerByMock = make(map[string]string, len(owned))
	}
	if c.ownedByTest == nil {
		c.ownedByTest = make(map[string][]*models.Mock)
	}
	if c.testStart == nil {
		c.testStart = make(map[string]time.Time)
	}
	var minTs time.Time
	needInvalidate := false
	copied := make([]*models.Mock, 0, len(owned))
	for _, mk := range owned {
		if mk == nil || mk.IsProtocolPhase() {
			continue
		}
		copied = append(copied, mk)
		if mk.Name != "" {
			if prev, ok := c.ownerByMock[mk.Name]; !ok || prev == "" {
				c.ownerByMock[mk.Name] = test
				if len(c.byKind) > 0 {
					needInvalidate = true
				}
			}
			if list, ok := c.byKind[mk.Kind]; ok {
				found := false
				for _, cand := range list {
					if cand.Mock != nil && cand.Mock.Name == mk.Name {
						found = true
						break
					}
				}
				if !found {
					needInvalidate = true
				}
			}
		}
		if ts := mk.Spec.ReqTimestampMock; !ts.IsZero() && (minTs.IsZero() || ts.Before(minTs)) {
			minTs = ts
		}
	}
	c.ownedByTest[test] = copied
	if !minTs.IsZero() {
		if cur, ok := c.testStart[test]; !ok || cur.IsZero() || minTs.Before(cur) {
			c.testStart[test] = minTs
		}
	}
	if needInvalidate {
		c.byKind = nil
		c.cacheRev = 0
		c.rev.Add(1)
	}
	c.mu.Unlock()
}

// SetColdCacheOwners installs the staged set's mock->ownerTest map and
// recorded test order so ColdCacheReadPool can label every recording's owner
// and order nearest-before then nearest-after without mutating or consuming
// recordings.
func (m *MockManager) SetColdCacheOwners(ownerByMock map[string]string, testOrder []string) {
	if m == nil {
		return
	}
	m.exact.coldCache.setOwners(ownerByMock, testOrder)
}

// ColdCacheReadPool implements integrations.ColdCacheReadPoolReader: while an
// open test is served under exact matching, returns the set's non-protocol-phase
// recordings of kind (start-up + all tests) in immutable recorded order with a
// per-set revision and Pivot for the open test.
func (m *MockManager) ColdCacheReadPool(kind models.Kind) (integrations.ColdCacheSet, bool) {
	return m.coldCacheReadPoolIn(m.exactView(), kind)
}

func (m *MockManager) coldCacheReadPoolIn(v *exactView, kind models.Kind) (integrations.ColdCacheSet, bool) {
	if m == nil || m.closed.Load() {
		return integrations.ColdCacheSet{}, false
	}
	openTest := ""
	if v != nil {
		if v.test == "" {
			// Outside a test: OutsideTestPool applies, never cold-cache read.
			return integrations.ColdCacheSet{}, false
		}
		openTest = v.test
	} else {
		// Unscoped / scoped keploy mock replay: only active when exact matching
		// is armed AND a test scope is currently open.
		if !m.exact.matching.Load() || !m.scopeIsOpen() {
			return integrations.ColdCacheSet{}, false
		}
	}
	return m.coldCacheSetFor(kind, openTest)
}

func (m *MockManager) coldCacheOpenStart(openTest string) time.Time {
	if openTest != "" {
		if w, ok := m.testWindows.Load().Of(openTest); ok && !w.Start.IsZero() {
			return w.Start
		}
	}
	m.windowMu.RLock()
	ws := m.windowStart
	m.windowMu.RUnlock()
	if !ws.IsZero() && !ws.Equal(models.BaseTime) {
		return ws
	}
	return time.Time{}
}

func (m *MockManager) coldCacheSetFor(kind models.Kind, openTest string) (integrations.ColdCacheSet, bool) {
	fallbackStart := m.coldCacheOpenStart(openTest)

	m.exact.coldCache.mu.Lock()
	curRev := m.exact.coldCache.rev.Load() + 1
	if m.exact.coldCache.cacheRev == curRev {
		if cached, ok := m.exact.coldCache.byKind[kind]; ok {
			pivot := m.coldCachePivotLocked(cached, openTest, fallbackStart)
			m.exact.coldCache.mu.Unlock()
			return integrations.ColdCacheSet{
				Candidates: cached,
				Rev:        curRev,
				OpenTest:   openTest,
				Pivot:      pivot,
			}, true
		}
	}
	// Snapshot ownership & test-order metadata before reading trees/disk so we
	// never hold coldCache.mu across swapMu or RangeRecordedSet.
	ownerSnap := make(map[string]string, len(m.exact.coldCache.ownerByMock))
	for k, v := range m.exact.coldCache.ownerByMock {
		ownerSnap[k] = v
	}
	orderIdxSnap := make(map[string]int, len(m.exact.coldCache.testOrderIdx))
	for k, v := range m.exact.coldCache.testOrderIdx {
		orderIdxSnap[k] = v
	}
	var extraOwned []*models.Mock
	for _, list := range m.exact.coldCache.ownedByTest {
		extraOwned = append(extraOwned, list...)
	}
	m.exact.coldCache.mu.Unlock()

	// Collect all non-protocol-phase recordings of kind from resident trees,
	// remembered test-owned slices, and on-disk recorded set (without consuming).
	seenName := make(map[string]struct{})
	seenPtr := make(map[*models.Mock]struct{})
	var raw []*models.Mock
	addMock := func(mk *models.Mock) {
		if mk == nil || mk.IsProtocolPhase() {
			return
		}
		if kind != "" && mk.Kind != kind {
			return
		}
		if mk.Name != "" {
			if _, dup := seenName[mk.Name]; dup {
				return
			}
			seenName[mk.Name] = struct{}{}
		} else {
			if _, dup := seenPtr[mk]; dup {
				return
			}
			seenPtr[mk] = struct{}{}
		}
		raw = append(raw, mk)
	}

	m.swapMu.RLock()
	staged := m.stagedOfKind(kind)
	m.swapMu.RUnlock()
	for _, mk := range staged {
		addMock(mk)
	}
	for _, mk := range extraOwned {
		addMock(mk)
	}
	if whole, err := m.RangeRecordedSet(kind, func(name string, load func() (*models.Mock, error)) bool {
		if name != "" {
			if _, dup := seenName[name]; dup {
				return true
			}
		}
		mk, loadErr := load()
		if loadErr != nil || mk == nil {
			return true
		}
		addMock(mk)
		return true
	}); err == nil && whole {
		// On-disk set enumerated cleanly.
	}

	cands := make([]integrations.ColdCacheCandidate, 0, len(raw))
	for _, mk := range raw {
		owner := ""
		if mk.Name != "" {
			owner = ownerSnap[mk.Name]
		}
		cands = append(cands, integrations.ColdCacheCandidate{
			Mock:      mk,
			OwnerTest: owner,
		})
	}

	// Sort deterministically in recorded order using a strict weak order:
	//   1. Start-up/unowned recordings (OwnerTest == "") first.
	//   2. Known testOrder indices before unknown test names, then by index.
	//   3. Non-zero ReqTimestampMock before zero, then ascending timestamp.
	//   4. SortOrder, then Name.
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		aStart := a.OwnerTest == ""
		bStart := b.OwnerTest == ""
		if aStart != bStart {
			return aStart
		}
		if !aStart && !bStart && a.OwnerTest != b.OwnerTest {
			ai, aOK := orderIdxSnap[a.OwnerTest]
			bi, bOK := orderIdxSnap[b.OwnerTest]
			if aOK != bOK {
				return aOK
			}
			if aOK && ai != bi {
				return ai < bi
			}
		}
		ta, tb := a.Mock.Spec.ReqTimestampMock, b.Mock.Spec.ReqTimestampMock
		if ta.IsZero() != tb.IsZero() {
			return !ta.IsZero()
		}
		if !ta.IsZero() && !ta.Equal(tb) {
			return ta.Before(tb)
		}
		if a.Mock.TestModeInfo.SortOrder != b.Mock.TestModeInfo.SortOrder {
			return a.Mock.TestModeInfo.SortOrder < b.Mock.TestModeInfo.SortOrder
		}
		return a.Mock.Name < b.Mock.Name
	})
	for i := range cands {
		cands[i].Index = i
	}

	// Publish into cache only if rev did not advance while we built it.
	// If rev advanced concurrently, keep the pre-advance curRev (< newRev) on
	// the returned snapshot so callers keying an index by Rev never alias stale
	// candidates under the newer revision.
	m.exact.coldCache.mu.Lock()
	if m.exact.coldCache.rev.Load()+1 == curRev {
		if m.exact.coldCache.cacheRev != curRev || m.exact.coldCache.byKind == nil {
			m.exact.coldCache.byKind = make(map[models.Kind][]integrations.ColdCacheCandidate)
			m.exact.coldCache.cacheRev = curRev
		}
		m.exact.coldCache.byKind[kind] = cands
	}
	pivot := m.coldCachePivotLocked(cands, openTest, fallbackStart)
	m.exact.coldCache.mu.Unlock()

	return integrations.ColdCacheSet{
		Candidates: cands,
		Rev:        curRev,
		OpenTest:   openTest,
		Pivot:      pivot,
	}, true
}

// coldCachePivotLocked computes the first index in sorted cands at or after
// openTest (so indices [0..pivot-1] are strictly BEFORE openTest — start-up
// and earlier tests — and [pivot..len-1] are openTest and later tests).
// Caller holds m.exact.coldCache.mu (leaf lock — no other mutex acquired).
func (m *MockManager) coldCachePivotLocked(cands []integrations.ColdCacheCandidate, openTest string, fallbackStart time.Time) int {
	n := len(cands)
	if n == 0 {
		return 0
	}
	if openTest == "" {
		// No named test (unscoped mock replay): treat start-up as before and
		// remaining mocks in order.
		for i, c := range cands {
			if c.OwnerTest != "" {
				return i
			}
		}
		return n
	}
	openIdx, hasOrder := m.exact.coldCache.testOrderIdx[openTest]
	openStart := m.exact.coldCache.testStart[openTest]
	if openStart.IsZero() {
		openStart = fallbackStart
	}
	for i, c := range cands {
		if c.OwnerTest == "" {
			continue
		}
		if c.OwnerTest == openTest {
			return i
		}
		if hasOrder {
			if ci, ok := m.exact.coldCache.testOrderIdx[c.OwnerTest]; ok {
				if ci >= openIdx {
					return i
				}
				continue
			}
		}
		if !openStart.IsZero() && c.Mock != nil && !c.Mock.Spec.ReqTimestampMock.IsZero() {
			if !c.Mock.Spec.ReqTimestampMock.Before(openStart) {
				return i
			}
		}
	}
	return n
}

// RecordColdCacheRead implements integrations.ColdCacheReadRecorder: records a
// deduplicated per-set notice for (kind, callShape) answered from ownerTest
// (or start-up when ownerTest == "") without consuming the recording.
func (m *MockManager) RecordColdCacheRead(kind models.Kind, callShape, ownerTest string) bool {
	if m == nil {
		return false
	}
	key := coldCacheNoticeKey{kind: kind, shape: callShape}
	m.exact.coldCache.noticesMu.Lock()
	defer m.exact.coldCache.noticesMu.Unlock()
	if m.exact.coldCache.notices == nil {
		m.exact.coldCache.notices = make(map[coldCacheNoticeKey]*integrations.ColdCacheReadNotice)
	}
	if existing, ok := m.exact.coldCache.notices[key]; ok {
		existing.Count++
		return false
	}
	m.exact.coldCache.notices[key] = &integrations.ColdCacheReadNotice{
		Kind:      kind,
		CallShape: callShape,
		OwnerTest: ownerTest,
		Message:   integrations.FormatColdCacheReadMessage(ownerTest),
		Count:     1,
	}
	return true
}

// ColdCacheReadNotices returns a deterministic snapshot of all deduplicated
// cold-cache READ notices recorded in the current set.
func (m *MockManager) ColdCacheReadNotices() []integrations.ColdCacheReadNotice {
	if m == nil {
		return nil
	}
	m.exact.coldCache.noticesMu.Lock()
	defer m.exact.coldCache.noticesMu.Unlock()
	if len(m.exact.coldCache.notices) == 0 {
		return nil
	}
	out := make([]integrations.ColdCacheReadNotice, 0, len(m.exact.coldCache.notices))
	for _, n := range m.exact.coldCache.notices {
		out = append(out, *n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].CallShape < out[j].CallShape
	})
	return out
}

// ColdCacheReadPool implements integrations.ColdCacheReadPoolReader on
// heldScope, pinned to h's readView and failing closed once the held staging
// or view has moved/closed.
func (h *heldScope) ColdCacheReadPool(kind models.Kind) (integrations.ColdCacheSet, bool) {
	if h == nil || h.MockManager == nil {
		return integrations.ColdCacheSet{}, false
	}
	v := h.readView()
	if v == nil && h.g.at.Epoch == 0 {
		return h.MockManager.coldCacheReadPoolIn(nil, kind)
	}
	if h.moved() || h.viewGone() || (h.heldIn != nil && (h.exactView() == nil || (h.heldIn.test != "" && !h.exact.fired.Load()))) {
		return integrations.ColdCacheSet{}, false
	}
	set, ok := h.MockManager.coldCacheReadPoolIn(v, kind)
	if !ok || h.moved() || h.viewGone() || (h.heldIn != nil && (h.exactView() == nil || (h.heldIn.test != "" && !h.exact.fired.Load()))) {
		return integrations.ColdCacheSet{}, false
	}
	return set, true
}

// RecordColdCacheRead forwards cold-cache notice recording to MockManager.
func (h *heldScope) RecordColdCacheRead(kind models.Kind, callShape, ownerTest string) bool {
	if h == nil || h.MockManager == nil {
		return false
	}
	return h.MockManager.RecordColdCacheRead(kind, callShape, ownerTest)
}

type scopedColdCacheReader interface {
	coldCacheReadPoolScoped(kind models.Kind, openTest string) (integrations.ColdCacheSet, bool)
}

func (m *MockManager) coldCacheReadPoolScoped(kind models.Kind, openTest string) (integrations.ColdCacheSet, bool) {
	if m == nil || m.closed.Load() || !m.exact.matching.Load() {
		return integrations.ColdCacheSet{}, false
	}
	return m.coldCacheSetFor(kind, openTest)
}

func (h *heldScope) coldCacheReadPoolScoped(kind models.Kind, openTest string) (integrations.ColdCacheSet, bool) {
	if h == nil || h.MockManager == nil {
		return integrations.ColdCacheSet{}, false
	}
	if h.g.at.Epoch != 0 && (h.moved() || h.viewGone()) {
		return integrations.ColdCacheSet{}, false
	}
	set, ok := h.MockManager.coldCacheReadPoolScoped(kind, openTest)
	if !ok || (h.g.at.Epoch != 0 && (h.moved() || h.viewGone())) {
		return integrations.ColdCacheSet{}, false
	}
	return set, true
}

// ColdCacheReadPool implements integrations.ColdCacheReadPoolReader on
// scopedMockDb, honoring per-worker and live-start scopes when ExactMatching
// is armed without an exact view while keeping Candidates and Index immutable
// per Rev (excluding own-test recordings non-destructively via SkipNames).
func (s *scopedMockDb) ColdCacheReadPool(kind models.Kind) (integrations.ColdCacheSet, bool) {
	if s == nil || s.MockMemDb == nil {
		return integrations.ColdCacheSet{}, false
	}
	if s.passThrough() {
		return integrations.ColdCacheReadPool(s.MockMemDb, kind)
	}
	if !s.ExactMatchingArmed() {
		return integrations.ColdCacheSet{}, false
	}
	// Bare wrapper (neither live registry nor proxy worker-allow): delegate to
	// the wrapped store so MockManager's global scopeIsOpen() check applies.
	if !s.live && s.src == nil {
		return integrations.ColdCacheReadPool(s.MockMemDb, kind)
	}
	var openTest string
	var skipNames map[string]struct{}
	if s.live {
		name, open := starts.Default.OpenTest(s.pid)
		if !open {
			return integrations.ColdCacheSet{}, false
		}
		openTest = name
	} else {
		v := s.current()
		if v.refused != "" || v.scope == "" || v.allow == nil {
			return integrations.ColdCacheSet{}, false
		}
		skipNames = v.allow
	}
	var (
		set integrations.ColdCacheSet
		ok  bool
	)
	if sr, okSR := s.MockMemDb.(scopedColdCacheReader); okSR {
		set, ok = sr.coldCacheReadPoolScoped(kind, openTest)
	} else {
		set, ok = integrations.ColdCacheReadPool(s.MockMemDb, kind)
	}
	if !ok {
		return integrations.ColdCacheSet{}, false
	}
	if s.live {
		for _, c := range set.Candidates {
			if c.Mock == nil || c.Mock.Name == "" {
				continue
			}
			if owned, known := starts.Default.Owns(s.pid, c.Mock.Name); known && owned {
				if skipNames == nil {
					skipNames = make(map[string]struct{})
				}
				skipNames[c.Mock.Name] = struct{}{}
			}
		}
	}
	if len(skipNames) > 0 {
		set.SkipNames = skipNames
	}
	return set, true
}

// RecordColdCacheRead forwards cold-cache notice recording through scopedMockDb.
func (s *scopedMockDb) RecordColdCacheRead(kind models.Kind, callShape, ownerTest string) bool {
	if s == nil || s.MockMemDb == nil {
		return false
	}
	return integrations.RecordColdCacheRead(s.MockMemDb, kind, callShape, ownerTest)
}

var (
	_ integrations.ColdCacheReadPoolReader = (*MockManager)(nil)
	_ integrations.ColdCacheReadRecorder   = (*MockManager)(nil)
	_ integrations.ColdCacheReadPoolReader = (*heldScope)(nil)
	_ integrations.ColdCacheReadRecorder   = (*heldScope)(nil)
	_ integrations.ColdCacheReadPoolReader = (*scopedMockDb)(nil)
	_ integrations.ColdCacheReadRecorder   = (*scopedMockDb)(nil)
)
