package proxy

import (
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
)

func (m *MockManager) firstWindowStartLockFree() time.Time {
	if m == nil {
		return time.Time{}
	}
	if p := m.firstWindowStartAtomic.Load(); p != nil {
		return *p
	}
	return time.Time{}
}

// IsOutsideEveryTestRecording implements
// integrations.OutsideEveryTestRecordingChecker on MockManager using its
// active read view, staged startup/background/worker/pool sets, staged owner
// tables (SetColdCacheOwners and SetPoolTests), and recorded test windows.
func (m *MockManager) IsOutsideEveryTestRecording(mk *models.Mock) bool {
	if m == nil || mk == nil {
		return false
	}
	return m.isOutsideEveryTestRecordingIn(m.activeReadView(), mk)
}

func (m *MockManager) isOutsideEveryTestRecordingIn(v *exactView, mk *models.Mock) bool {
	if m == nil || mk == nil {
		return false
	}
	// Stale recording from an earlier staging set (e.g. a parser index still
	// holding a mock from set A after set B was staged): never classify it as
	// an outside recording of the current set.
	if mk.TestModeInfo.StagedSet != 0 {
		if curGen := m.setGen.Load(); curGen != 0 && mk.TestModeInfo.StagedSet != curGen {
			return false
		}
	}
	name := mk.Name
	// 1. Owned by the open test's view (including a recording moved in from
	// the background or worker set by judging): never a recording from outside
	// every test.
	if v != nil && v.test != "" && name != "" && v.holds(name) {
		return false
	}
	// 2. Explicit outside-of-test sets on the store: startup, background,
	// worker scope, and pool.
	if name != "" {
		if names := m.startupNames.Load(); names != nil {
			if _, ok := (*names)[name]; ok {
				return true
			}
		}
		if v != nil {
			if v.bg.has(name) || v.isWorker(name) {
				return true
			}
		} else if m.InBackground(name) {
			return true
		}
		if m.IsWorkerScopeMock(name) {
			return true
		}
		if pool, known := m.InPool(mk); known && pool {
			return true
		}
	}
	// 3. Staged ownership tables (ColdCacheOwners / SetPoolTests): when
	// populated, any recording owned by a test is not from outside every test,
	// while any recording owned by no test is from outside every test (even if
	// it carries LifetimePerTest/IsFiltered or lies after the first test).
	if name != "" {
		known := false
		if coldCfg := m.coldCache.cfg.Load(); coldCfg != nil && coldCfg.ownersPresent {
			known = true
			if owner, _, ok := coldCfg.ownerOf(name); ok && owner != "" {
				return false
			}
		}
		if pt := m.exact.poolTests.Load(); pt != nil && len(pt.lists) > 0 {
			known = true
			if len(pt.of[name]) > 0 {
				return false
			}
		}
		if known {
			return true
		}
	}
	// 4. Fallback when no explicit owner table is installed: open-test window
	// ownership, recorded WindowSchedule (before first test or strict gap),
	// FirstTestWindowStart, and derived lifetime.
	if v == nil && m.OwnedByOpenTest(mk) {
		return false
	}
	sched := m.testWindows.Load()
	hasWindows := sched != nil && sched.Len() > 0
	if hasWindows {
		if place := models.PlaceOf(mk); !place.IsZero() {
			if place.Before(sched.Window(0).Start) {
				return !sched.InFlightInto(mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock, sched.Window(0).Start)
			}
			if _, _, owned := sched.OwnerOf(place, models.MockWindowEdgeSkew); owned {
				return false
			}
			if next := sched.CurrentIndex(place) + 1; next < sched.Len() &&
				sched.InFlightInto(mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock, sched.Window(next).Start) {
				return false
			}
			return true
		}
	}
	firstStart := m.firstWindowStartLockFree()
	if !firstStart.IsZero() {
		if place := models.PlaceOf(mk); !place.IsZero() && place.Before(firstStart) {
			return true
		}
	}
	if name != "" {
		if v != nil && v.test == "" {
			if _, inPool := v.pool[name]; inPool {
				return true
			}
		}
		if last := m.exact.lastPool.Load(); last != nil && last.has(name) {
			return true
		}
	}
	lt := mk.TestModeInfo.Lifetime
	if lt == models.LifetimeSession || lt == models.LifetimeConnection {
		return true
	}
	// Mock replay without the SDK (no exact view, no owner table, no recorded
	// test windows, no startup cutoff, and no test or scope has begun): no test
	// exists in this run, so staged per-test-lifetime recordings belong to the
	// outside phase rather than "another test". Legacy SetUnFilteredMocks with
	// unset Lifetime (0) also classifies as outside while SetFilteredMocks with
	// unset Lifetime (0) stays non-outside.
	if v == nil && !hasWindows && firstStart.IsZero() && !m.HasAnyTestOrScopeFired() && !m.IsTestWindowActive() {
		if lt == models.LifetimePerTest {
			if startup := m.startupTree(); startup != nil && startup.findByKeyOrID(mk) != nil {
				return true
			}
		}
		if lt == 0 && !mk.TestModeInfo.IsFiltered {
			m.treesMu.RLock()
			unfiltered := m.unfiltered
			m.treesMu.RUnlock()
			if unfiltered != nil && unfiltered.findByKeyOrID(mk) != nil {
				return true
			}
		}
	}
	return false
}

// InOpenTest implements integrations.OpenTestChecker on MockManager.
func (m *MockManager) InOpenTest() bool {
	if m == nil {
		return false
	}
	if v := m.activeReadView(); v != nil {
		return v.test != ""
	}
	return m.IsTestWindowActive()
}

// BeforeFirstTest implements integrations.BeforeFirstTestChecker on
// MockManager: true only while strictly before the first test (or test scope)
// has begun in the current test set.
func (m *MockManager) BeforeFirstTest() bool {
	if m == nil {
		return false
	}
	if m.testBegunThisSet.Load() {
		return false
	}
	if v := m.activeReadView(); v != nil {
		return v.test == "" && v.atAppStart
	}
	return !m.IsTestWindowActive() && !m.HasAnyTestOrScopeFired()
}

// ownUsedInView reports whether an open test's own recording (v.holds(name))
// has been consumed or spent during this test view v, ignoring prior start-up
// or outside-pool uses from before v opened.
func (v *exactView) ownUsedInView(name string) bool {
	if v == nil || name == "" {
		return false
	}
	if _, gone := v.spent.Load(name); gone {
		return true
	}
	v.mu.Lock()
	var used bool
	if i, own := v.index[name]; own {
		used = v.consumed[i] || v.takenByOther(i)
	}
	v.mu.Unlock()
	return used
}

// IsRecordingUsed implements integrations.RecordingUsedChecker on MockManager.
func (m *MockManager) IsRecordingUsed(mk *models.Mock) bool {
	if m == nil || mk == nil {
		return false
	}
	if mk.Name == "" {
		return true
	}
	if v := m.activeReadView(); v != nil {
		if v.test != "" && v.holds(mk.Name) {
			return v.ownUsedInView(mk.Name)
		}
		return v.spentNow(mk.Name) || m.IsOutsidePoolUsed(mk.Name) || m.OutsideUsedBetween(mk.Name)
	}
	// For an open test's own recording without an exact view, only per-test
	// state (scopeUsed, cleared at every SetScopeMocks/SetScopeMocksWithReplaced)
	// marks it used -- never session-wide servedCount, m.spent, or prior
	// start-up outside-pool uses.
	if m.OwnedByOpenTest(mk) {
		return m.isScopeUsed(mk.Name)
	}
	if m.MockSpent(mk.Name) || m.Spent(mk) || m.IsOutsidePoolUsed(mk.Name) || m.OutsideUsedBetween(mk.Name) {
		return true
	}
	if m.isScopeUsed(mk.Name) {
		return true
	}
	m.consumedMu.Lock()
	used := m.servedCount[mk.Name] > 0
	m.consumedMu.Unlock()
	return used
}

// SetStrictMockWindowOptedOut records whether the active test set opted out of
// strict mock-window containment so the shared outside-recording guard leaves
// legacy matching completely untouched.
func (m *MockManager) SetStrictMockWindowOptedOut(optedOut bool) {
	if m == nil {
		return
	}
	m.strictMockWindowOptedOut.Store(optedOut)
}

// openTestPauseContextIn resolves the open test's present pause index (0-based
// recorded window index) and recorded window end time for view v. Returns ok=false
// when v is not an open test view or no recorded WindowSchedule is installed.
func (m *MockManager) openTestPauseContextIn(v *exactView) (int, time.Time, bool) {
	if m == nil || v == nil || v.test == "" {
		return -1, time.Time{}, false
	}
	sched := m.testWindows.Load()
	if sched == nil || sched.Len() == 0 {
		return -1, time.Time{}, false
	}
	if idx, ok := sched.IndexOfTest(v.test); ok {
		return idx, sched.Window(idx).End, true
	}
	cur, _, ok := integrations.CurrentPauseIndex(m)
	if !ok {
		return -1, time.Time{}, false
	}
	var end time.Time
	if cur >= 0 && cur < sched.Len() {
		end = sched.Window(cur).End
	}
	return cur, end, true
}

// IsOpenTestConcurrentCandidate implements
// integrations.OpenTestConcurrentCandidateChecker on MockManager.
func (m *MockManager) IsOpenTestConcurrentCandidate(mk *models.Mock) bool {
	if m == nil || mk == nil {
		return false
	}
	if v := m.activeReadView(); v != nil {
		return v.isConcurrentCandName(mk.Name)
	}
	return false
}

// OpenTestPauseContext implements integrations.OpenTestWindowIndexChecker on
// MockManager.
func (m *MockManager) OpenTestPauseContext() (int, time.Time, bool) {
	if m == nil {
		return -1, time.Time{}, false
	}
	return m.openTestPauseContextIn(m.activeReadView())
}

// StrictMockWindowOptedOut implements
// integrations.StrictMockWindowOptOutChecker on MockManager.
func (m *MockManager) StrictMockWindowOptedOut() bool {
	if m == nil {
		return false
	}
	return m.strictMockWindowOptedOut.Load() || !pkg.IsStrictMockWindow(true)
}

var (
	_ integrations.OpenTestChecker                    = (*MockManager)(nil)
	_ integrations.OutsideEveryTestRecordingChecker   = (*MockManager)(nil)
	_ integrations.BeforeFirstTestChecker             = (*MockManager)(nil)
	_ integrations.RecordingUsedChecker               = (*MockManager)(nil)
	_ integrations.StrictMockWindowOptOutChecker      = (*MockManager)(nil)
	_ integrations.OpenTestConcurrentCandidateChecker = (*MockManager)(nil)
	_ integrations.OpenTestWindowIndexChecker         = (*MockManager)(nil)
)

// InOpenTest implements integrations.OpenTestChecker on heldScope pinned to
// the call's held readView.
func (h *heldScope) InOpenTest() bool {
	if h == nil || h.MockManager == nil {
		return false
	}
	if h.TrackerAhead() {
		return true
	}
	if v := h.readView(); v != nil {
		return v.test != ""
	}
	return h.MockManager.IsTestWindowActive()
}

// OwnedByOpenTest implements integrations.TestOwner on heldScope pinned to the
// call's held readView so a call that began inside an open test keeps its own
// test ownership even after the manager moves to a gap view.
func (h *heldScope) OwnedByOpenTest(mk *models.Mock) bool {
	if h == nil || h.MockManager == nil || mk == nil {
		return false
	}
	if v := h.readView(); v != nil {
		return v.test != "" && mk.Name != "" && v.holds(mk.Name)
	}
	return h.MockManager.OwnedByOpenTest(mk)
}

// IsOpenTestConcurrentCandidate implements
// integrations.OpenTestConcurrentCandidateChecker on heldScope pinned to the
// call's held readView.
func (h *heldScope) IsOpenTestConcurrentCandidate(mk *models.Mock) bool {
	if h == nil || h.MockManager == nil || mk == nil {
		return false
	}
	if v := h.readView(); v != nil {
		return v.isConcurrentCandName(mk.Name)
	}
	return h.MockManager.IsOpenTestConcurrentCandidate(mk)
}

// OpenTestPauseContext implements integrations.OpenTestWindowIndexChecker on
// heldScope pinned to the call's held readView.
func (h *heldScope) OpenTestPauseContext() (int, time.Time, bool) {
	if h == nil || h.MockManager == nil {
		return -1, time.Time{}, false
	}
	if v := h.readView(); v != nil {
		return h.openTestPauseContextIn(v)
	}
	return h.MockManager.OpenTestPauseContext()
}

// IsOutsideEveryTestRecording implements
// integrations.OutsideEveryTestRecordingChecker on heldScope pinned to the
// call's held readView.
func (h *heldScope) IsOutsideEveryTestRecording(mk *models.Mock) bool {
	if h == nil || h.MockManager == nil || mk == nil {
		return false
	}
	return h.MockManager.isOutsideEveryTestRecordingIn(h.readView(), mk)
}

// BeforeFirstTest implements integrations.BeforeFirstTestChecker on heldScope
// pinned to the call's held readView, failing closed once restaged or when the
// learn tracker has already opened the next test ahead of the store.
func (h *heldScope) BeforeFirstTest() bool {
	if h == nil || h.MockManager == nil {
		return false
	}
	if h.g.at.Epoch != 0 && h.moved() {
		return false
	}
	if h.TrackerAhead() {
		return false
	}
	if h.MockManager.testBegunThisSet.Load() {
		return false
	}
	if v := h.readView(); v != nil {
		return v.test == "" && v.atAppStart
	}
	return h.MockManager.BeforeFirstTest()
}

// IsRecordingUsed implements integrations.RecordingUsedChecker on heldScope
// pinned to the call's held readView.
func (h *heldScope) IsRecordingUsed(mk *models.Mock) bool {
	if h == nil || h.MockManager == nil || mk == nil {
		return false
	}
	if mk.Name == "" {
		return true
	}
	if h.hidesName(mk.Name) {
		return true
	}
	if v := h.readView(); v != nil {
		if v.test != "" && v.holds(mk.Name) {
			return v.ownUsedInView(mk.Name)
		}
		return v.spentNow(mk.Name) || h.MockManager.IsOutsidePoolUsed(mk.Name) || h.OutsideUsedBetween(mk.Name)
	}
	return h.MockManager.IsRecordingUsed(mk)
}

var (
	_ integrations.OpenTestChecker                    = (*heldScope)(nil)
	_ integrations.TestOwner                          = (*heldScope)(nil)
	_ integrations.OutsideEveryTestRecordingChecker   = (*heldScope)(nil)
	_ integrations.BeforeFirstTestChecker             = (*heldScope)(nil)
	_ integrations.RecordingUsedChecker               = (*heldScope)(nil)
	_ integrations.StrictMockWindowOptOutChecker      = (*heldScope)(nil)
	_ integrations.OpenTestConcurrentCandidateChecker = (*heldScope)(nil)
	_ integrations.OpenTestWindowIndexChecker         = (*heldScope)(nil)
	_ integrations.StrictMockWindowOptOutChecker      = (*roundScope)(nil)
)

// InOpenTest implements integrations.OpenTestChecker on scopedMockDb so
// per-PID worker scopes and live SDK views in scoped mock replay accurately
// report when a test scope is open (even when the underlying MockManager's
// global window flag is false, or when a begin without a PID opened the
// manager's own scope).
func (s *scopedMockDb) InOpenTest() bool {
	if s == nil {
		return false
	}
	if s.passThrough() {
		if integrations.OutsideTestView(s.MockMemDb) {
			return false
		}
		if t, ok := s.MockMemDb.(integrations.TrackerAheadTeller); ok && t.TrackerAhead() {
			return true
		}
		if c, ok := s.MockMemDb.(integrations.OpenTestChecker); ok {
			return c.InOpenTest()
		}
		if v, ok := s.MockMemDb.(integrations.OutsideTestViewer); ok {
			if outside, decided := v.OutsideTestView(); decided {
				return !outside
			}
		}
		if sv, exact := integrations.SequenceViewOf(s.MockMemDb); exact {
			return sv.Test != ""
		}
		return false
	}
	outside, _ := s.outsideUnscopedStatus()
	if !outside {
		return true
	}
	if s.MockMemDb != nil {
		if c, ok := s.MockMemDb.(integrations.OpenTestChecker); ok {
			return c.InOpenTest()
		}
		if m, ok := s.MockMemDb.(*MockManager); ok && m != nil {
			return m.IsTestWindowActive()
		}
	}
	return false
}

// IsOutsideEveryTestRecording implements
// integrations.OutsideEveryTestRecordingChecker on scopedMockDb.
func (s *scopedMockDb) IsOutsideEveryTestRecording(mk *models.Mock) bool {
	if s == nil || mk == nil {
		return false
	}
	if s.passThrough() {
		return integrations.IsOutsideEveryTestRecording(s.MockMemDb, mk)
	}
	if s.OwnedByOpenTest(mk) {
		return false
	}
	if !s.live && s.src != nil {
		v := s.current()
		if v.universe != nil {
			if _, inAnyTest := v.universe[mk.Name]; inAnyTest {
				return false
			}
			return true
		}
	}
	return integrations.IsOutsideEveryTestRecording(s.MockMemDb, mk)
}

// BeforeFirstTest implements integrations.BeforeFirstTestChecker on
// scopedMockDb: false when this worker has an open test scope or when any
// non-suite test has already begun in the current set.
func (s *scopedMockDb) BeforeFirstTest() bool {
	if s == nil {
		return false
	}
	if s.InOpenTest() {
		return false
	}
	if s.live && starts.Default.AnyTestBegun() {
		return false
	}
	if s.src != nil && s.src.anyTestBegun.Load() {
		return false
	}
	if b, ok := s.MockMemDb.(integrations.BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	return false
}

// IsOpenTestConcurrentCandidate implements
// integrations.OpenTestConcurrentCandidateChecker on scopedMockDb.
func (s *scopedMockDb) IsOpenTestConcurrentCandidate(mk *models.Mock) bool {
	if s == nil || mk == nil {
		return false
	}
	return integrations.IsOpenTestConcurrentCandidate(s.MockMemDb, mk)
}

// OpenTestPauseContext implements integrations.OpenTestWindowIndexChecker on
// scopedMockDb.
func (s *scopedMockDb) OpenTestPauseContext() (int, time.Time, bool) {
	if s == nil {
		return -1, time.Time{}, false
	}
	if c, ok := s.MockMemDb.(integrations.OpenTestWindowIndexChecker); ok {
		return c.OpenTestPauseContext()
	}
	return -1, time.Time{}, false
}

// IsRecordingUsed implements integrations.RecordingUsedChecker on scopedMockDb.
func (s *scopedMockDb) IsRecordingUsed(mk *models.Mock) bool {
	if s == nil || mk == nil {
		return false
	}
	if mk.Name == "" {
		return true
	}
	if s.passThrough() {
		return integrations.IsRecordingUsed(s.MockMemDb, mk)
	}
	if s.InOpenTest() && s.OwnedByOpenTest(mk) {
		if mm, ok := s.MockMemDb.(*MockManager); ok && mm != nil {
			if mm.activeReadView() != nil {
				return mm.IsRecordingUsed(mk)
			}
			if mm.isScopeUsed(s.keptKey(mk.Name)) {
				return true
			}
			if outside, _ := s.outsideUnscopedStatus(); outside && mm.isScopeUsed(mk.Name) {
				return true
			}
		}
		if s.live && s.scope() != "" {
			return s.MockSpent(mk.Name)
		}
		return false
	}
	if s.MockSpent(mk.Name) || s.Spent(mk) || integrations.IsOutsidePoolUsed(s.MockMemDb, mk.Name) || integrations.OutsideUsedBetween(s.MockMemDb, mk.Name) {
		return true
	}
	if mm, ok := s.MockMemDb.(*MockManager); ok && mm != nil {
		if mm.isScopeUsed(s.keptKey(mk.Name)) {
			return true
		}
		if outside, _ := s.outsideUnscopedStatus(); outside && mm.isScopeUsed(mk.Name) {
			return true
		}
	}
	return integrations.IsRecordingUsed(s.MockMemDb, mk)
}

// StrictMockWindowOptedOut implements
// integrations.StrictMockWindowOptOutChecker on scopedMockDb.
func (s *scopedMockDb) StrictMockWindowOptedOut() bool {
	if s == nil {
		return false
	}
	if !pkg.IsStrictMockWindow(true) {
		return true
	}
	if c, ok := s.MockMemDb.(integrations.StrictMockWindowOptOutChecker); ok {
		return c.StrictMockWindowOptedOut()
	}
	return false
}

var (
	_ integrations.OpenTestChecker                  = (*scopedMockDb)(nil)
	_ integrations.OutsideEveryTestRecordingChecker = (*scopedMockDb)(nil)
	_ integrations.BeforeFirstTestChecker           = (*scopedMockDb)(nil)
	_ integrations.RecordingUsedChecker             = (*scopedMockDb)(nil)
	_ integrations.StrictMockWindowOptOutChecker    = (*scopedMockDb)(nil)
)
