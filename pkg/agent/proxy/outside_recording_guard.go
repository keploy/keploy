package proxy

import (
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/models"
)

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
	name := mk.Name
	// 1. Owned by the open test's view (excluding background/worker entries):
	// never a recording from outside every test.
	if v != nil && v.test != "" && name != "" && v.holds(name) && !v.isWorker(name) && !v.bg.has(name) {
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
	if sched := m.testWindows.Load(); sched != nil && sched.Len() > 0 {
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
	if firstStart := m.FirstTestWindowStart(); !firstStart.IsZero() {
		if place := models.PlaceOf(mk); !place.IsZero() && place.Before(firstStart) {
			return true
		}
	}
	lt := mk.TestModeInfo.Lifetime
	return lt == models.LifetimeSession || lt == models.LifetimeConnection
}

// BeforeFirstTest implements integrations.BeforeFirstTestChecker on
// MockManager: true only while strictly before the first test (or test scope)
// has begun in the current test set.
func (m *MockManager) BeforeFirstTest() bool {
	if m == nil {
		return false
	}
	if v := m.activeReadView(); v != nil {
		return v.test == "" && v.atAppStart && !m.exact.fired.Load()
	}
	return !m.IsTestWindowActive() && !m.HasAnyTestOrScopeFired() && !m.nonSuiteTestBegun.Load()
}

var (
	_ integrations.OutsideEveryTestRecordingChecker = (*MockManager)(nil)
	_ integrations.BeforeFirstTestChecker           = (*MockManager)(nil)
)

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
	if h.trackerAhead {
		return false
	}
	if v := h.readView(); v != nil {
		return v.test == "" && v.atAppStart
	}
	return h.MockManager.BeforeFirstTest()
}

var (
	_ integrations.OutsideEveryTestRecordingChecker = (*heldScope)(nil)
	_ integrations.BeforeFirstTestChecker           = (*heldScope)(nil)
)

// InOpenTest implements integrations.OpenTestChecker on scopedMockDb so
// per-PID worker scopes in scoped mock replay accurately report when a test
// scope is open (even when the underlying MockManager's global window flag is
// false).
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
		if tw, ok := s.MockMemDb.(interface{ IsTestWindowActive() bool }); ok {
			return tw.IsTestWindowActive()
		}
		return false
	}
	outside, _ := s.outsideUnscopedStatus()
	if !outside {
		return true
	}
	if s.MockMemDb == nil {
		return false
	}
	if c, ok := s.MockMemDb.(integrations.OpenTestChecker); ok {
		return c.InOpenTest()
	}
	if tw, ok := s.MockMemDb.(interface{ IsTestWindowActive() bool }); ok {
		return tw.IsTestWindowActive()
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
// scopedMockDb: false when this worker has an open test scope or when any test
// or scope has already fired on the underlying store.
func (s *scopedMockDb) BeforeFirstTest() bool {
	if s == nil {
		return false
	}
	if s.InOpenTest() {
		return false
	}
	if !s.passThrough() {
		if s.live && starts.Default.HasBegunTest() {
			return false
		}
		if s.src != nil && s.src.hasWorkerScopeBegun() {
			return false
		}
	}
	if b, ok := s.MockMemDb.(integrations.BeforeFirstTestChecker); ok {
		return b.BeforeFirstTest()
	}
	if tw, ok := s.MockMemDb.(interface{ HasFirstTestFired() bool }); ok {
		return !tw.HasFirstTestFired()
	}
	return false
}

var (
	_ integrations.OpenTestChecker                  = (*scopedMockDb)(nil)
	_ integrations.OutsideEveryTestRecordingChecker = (*scopedMockDb)(nil)
	_ integrations.BeforeFirstTestChecker           = (*scopedMockDb)(nil)
)
