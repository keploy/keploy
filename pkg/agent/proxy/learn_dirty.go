package proxy

import (
	"errors"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
)

const maxKnownBackgroundShapes = 4096

// IsLearnWindowDirty reports whether the current open test or pause has already
// experienced a non-background refused or unanswered call, disabling automatic
// noise learning for the rest of that test or pause.
func (m *MockManager) IsLearnWindowDirty() bool {
	if m == nil {
		return false
	}
	return m.learnDirty.Load()
}

// NoteLearnWindowDirty marks the current open test or pause dirty so every
// subsequent EvaluateLearnGuard call in this window fails closed with
// mocknoise.DenyTestDirty.
func (m *MockManager) NoteLearnWindowDirty() {
	if m == nil {
		return
	}
	m.learnDirty.Store(true)
}

// ResetLearnWindowDirty clears the per-window dirty flag at the start of a new
// open test or pause, resets the current-pause consumed mock list, and
// refreshes the set of background shape keys owned by the open test's own
// per-test recordings.
func (m *MockManager) ResetLearnWindowDirty(openTestMocks []*models.Mock) {
	if m == nil {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	m.resetLearnWindowStateOnlyLocked(openTestMocks)
}

func (m *MockManager) setLearnWindowState(active, firstFired, resetFirst bool) {
	if m == nil {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	m.learnWinActive = active
	if resetFirst {
		m.learnFirstFired = false
	} else if firstFired || active {
		m.learnFirstFired = true
	}
}

func (m *MockManager) transitionLearnWindow(active, firstFired bool, openTestMocks []*models.Mock) {
	if m == nil {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	m.learnWinActive = active
	if firstFired || active {
		m.learnFirstFired = true
	}
	m.resetLearnWindowStateOnlyLocked(openTestMocks)
}

func (m *MockManager) swapExactViewAndResetLearnWindow(v *exactView) *exactView {
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	prev := m.exact.view.Swap(v)
	active := v != nil && v.test != ""
	firstFired := active || (v != nil && !v.atAppStart)
	var owned []*models.Mock
	if active {
		owned = v.owned
	}
	m.learnWinActive = active
	if firstFired {
		m.learnFirstFired = true
	}
	m.resetLearnWindowStateOnlyLocked(owned)
	return prev
}

func (m *MockManager) resetLearnWindowStateOnlyLocked(openTestMocks []*models.Mock) {
	m.learnDirty.Store(false)
	m.openTestOwnedOverflow = false
	clear(m.curPauseConsumed)
	if len(openTestMocks) == 0 {
		clear(m.openTestOwnedBgShapes)
		return
	}
	if m.openTestOwnedBgShapes == nil {
		m.openTestOwnedBgShapes = make(map[string]struct{}, len(openTestMocks))
	} else {
		clear(m.openTestOwnedBgShapes)
	}
	for _, mk := range openTestMocks {
		if mk == nil || (!mk.TestModeInfo.IsFiltered && mk.TestModeInfo.Lifetime == models.LifetimeSession) {
			continue
		}
		for _, key := range models.MockOwnedBackgroundShapeKeys(mk) {
			if len(m.openTestOwnedBgShapes) < maxKnownBackgroundShapes {
				m.openTestOwnedBgShapes[key] = struct{}{}
			} else if _, exists := m.openTestOwnedBgShapes[key]; !exists {
				m.openTestOwnedOverflow = true
			}
		}
	}
}

// ResetLearnSession clears the per-window dirty flag and set-wide known
// background shape registries when a new replay session starts.
func (m *MockManager) ResetLearnSession() {
	if m == nil {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	m.learnDirty.Store(false)
	m.learnWinActive = false
	m.learnFirstFired = false
	m.openTestOwnedOverflow = false
	clear(m.startupBgShapes)
	clear(m.knownBgShapes)
	clear(m.openTestOwnedBgShapes)
	clear(m.curPauseConsumed)
	clear(m.mockShapeByName)
}

// NoteBackgroundShape registers a protocol + target-bearing shape key observed
// between tests in this run or recorded outside tests.
func (m *MockManager) NoteBackgroundShape(bgShapeKey string) {
	if m == nil || bgShapeKey == "" {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	if m.knownBgShapes == nil {
		m.knownBgShapes = make(map[string]struct{}, 32)
	}
	if len(m.knownBgShapes) < maxKnownBackgroundShapes {
		m.knownBgShapes[bgShapeKey] = struct{}{}
	}
}

// NoteStartupBackgroundShape registers a protocol + target-bearing shape key
// observed before test 1 (refused, recorded, or answered during startup before
// any test request reached the application).
func (m *MockManager) NoteStartupBackgroundShape(bgShapeKey string) {
	if m == nil || bgShapeKey == "" {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	if m.startupBgShapes == nil {
		m.startupBgShapes = make(map[string]struct{}, 32)
	}
	if len(m.startupBgShapes) < maxKnownBackgroundShapes {
		m.startupBgShapes[bgShapeKey] = struct{}{}
	}
	if m.knownBgShapes == nil {
		m.knownBgShapes = make(map[string]struct{}, 32)
	}
	if len(m.knownBgShapes) < maxKnownBackgroundShapes {
		m.knownBgShapes[bgShapeKey] = struct{}{}
	}
}

// IsKnownBackgroundShape reports whether bgShapeKey was observed outside open
// tests in this run or recorded outside tests.
func (m *MockManager) IsKnownBackgroundShape(bgShapeKey string) bool {
	if m == nil || bgShapeKey == "" {
		return false
	}
	m.learnDirtyMu.RLock()
	defer m.learnDirtyMu.RUnlock()
	_, ok := m.knownBgShapes[bgShapeKey]
	return ok
}

// RegisterStartupBackgroundMocks registers mocks explicitly tiered as startup
// (recorded before test 1) as pre-test-1 background shapes.
func (m *MockManager) RegisterStartupBackgroundMocks(mocks []*models.Mock) {
	if m == nil || len(mocks) == 0 {
		return
	}
	for _, mk := range mocks {
		if mk == nil {
			continue
		}
		if key := mockBackgroundShapeKey(mk); key != "" {
			m.NoteStartupBackgroundShape(key)
		}
	}
}

// RegisterRecordedBackgroundMocks records background shapes from recorded
// outside-test mocks staged into this replay session and indexes mock names to
// their canonical background shape keys so startup consumes before test 1 are
// recognized.
func (m *MockManager) RegisterRecordedBackgroundMocks(mocks []*models.Mock) {
	if m == nil || len(mocks) == 0 {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	if m.mockShapeByName == nil {
		m.mockShapeByName = make(map[string]string, min(len(mocks), maxKnownBackgroundShapes))
	}
	for _, mk := range mocks {
		if mk == nil {
			continue
		}
		key := mockBackgroundShapeKey(mk)
		if key == "" {
			continue
		}
		if mk.Name != "" && len(m.mockShapeByName) < maxKnownBackgroundShapes {
			m.mockShapeByName[mk.Name] = key
		}
		if !isRecordedOutsideTestMock(mk) {
			continue
		}
		if m.knownBgShapes == nil {
			m.knownBgShapes = make(map[string]struct{}, 32)
		}
		if len(m.knownBgShapes) < maxKnownBackgroundShapes {
			m.knownBgShapes[key] = struct{}{}
		}
	}
}

func (m *MockManager) noteStartupBgShapeLocked(bgShapeKey string) {
	if bgShapeKey == "" {
		return
	}
	if m.startupBgShapes == nil {
		m.startupBgShapes = make(map[string]struct{}, 32)
	}
	if len(m.startupBgShapes) < maxKnownBackgroundShapes {
		m.startupBgShapes[bgShapeKey] = struct{}{}
	}
	if m.knownBgShapes == nil {
		m.knownBgShapes = make(map[string]struct{}, 32)
	}
	if len(m.knownBgShapes) < maxKnownBackgroundShapes {
		m.knownBgShapes[bgShapeKey] = struct{}{}
	}
}

// noteConsumeForLearnLocked runs under consumedMu and acquires leaf
// learnDirtyMu once to keep startup/pause consume tracking atomic with window
// transitions and pause-dirty stripping.
func (m *MockManager) noteConsumeForLearnLocked(mock *models.MockState) {
	if m == nil || mock == nil {
		return
	}
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()
	if !m.learnFirstFired {
		if mock.Name != "" {
			if key := m.mockShapeByName[mock.Name]; key != "" {
				m.noteStartupBgShapeLocked(key)
			}
		}
		return
	}
	if !m.learnWinActive {
		if mock.Name == "" || m.learnDirty.Load() {
			models.ClearAutoLearnedNoise(mock)
			return
		}
		if m.curPauseConsumed == nil {
			m.curPauseConsumed = make(map[string]struct{}, 16)
		}
		m.curPauseConsumed[mock.Name] = struct{}{}
	}
}

func (m *MockManager) stripSingleConsumedAutoLearnedLocked(name string) {
	if idx, ok := m.consumedIndex[name]; ok && idx < len(m.consumedList) {
		models.ClearAutoLearnedNoise(&m.consumedList[idx])
	}
	if m.consumedPersistent != nil {
		if st, ok := m.consumedPersistent[name]; ok {
			models.ClearAutoLearnedNoise(&st)
			m.consumedPersistent[name] = st
		}
	}
}

// NoteRefusedCallShape updates the single shared per-open-test / per-pause
// dirty flag synchronously when a call is refused or unanswered:
//   - Before test 1 (!learnWinActive && !learnFirstFired): registers
//     bgShapeKey in both startupBgShapes and knownBgShapes (proven continuous
//     background loop running before any test request reached the application).
//   - In a pause between tests (!learnWinActive && learnFirstFired): NEVER
//     populates knownBgShapes (so late in-test refusals cannot excuse a
//     subsequent open test) and NEVER excuses a pause refusal as background;
//     always marks the pause dirty and retroactively strips auto-learned
//     marks from any mock already consumed earlier in this same pause
//     atomically under consumedMu -> learnDirtyMu.
//   - Inside an open test (learnWinActive):
//     1. Unkeyed/verb-only refusals (bgShapeKey == "") fail closed.
//     2. Shapes proven active before test 1 (startupBgShapes) are excused.
//     3. Otherwise, openTestOwnedBgShapes is checked FIRST: a refused shape
//     owned by the open test itself is NEVER excused by between-test
//     observations or background hints.
//     4. Unowned shapes carrying isBackgroundHint or in knownBgShapes are
//     excused; all other refusals immediately mark the open test dirty.
func (m *MockManager) NoteRefusedCallShape(bgShapeKey string, isBackgroundHint bool) {
	if m == nil {
		return
	}
	// Acquire consumedMu -> learnDirtyMu (same lock order as recordConsumeLocked)
	// so pause-dirty marking and stripping consumedList/consumedPersistent are
	// atomic with respect to recordConsumeLocked, GetConsumedMocks, and exact
	// or scoped window transitions.
	m.consumedMu.Lock()
	defer m.consumedMu.Unlock()
	m.learnDirtyMu.Lock()
	defer m.learnDirtyMu.Unlock()

	if !m.learnWinActive {
		if !m.learnFirstFired {
			if bgShapeKey != "" {
				m.noteStartupBgShapeLocked(bgShapeKey)
			}
			return
		}
		// Pause refusals (including late in-test refusals arriving after
		// CloseActiveTestWindow) NEVER populate knownBgShapes so they cannot
		// excuse a subsequent open test's refusal, and NEVER excuse a pause
		// refusal as background: always taint learnDirty and retroactively
		// strip auto-learned marks from mocks consumed earlier in this pause.
		m.learnDirty.Store(true)
		for name := range m.curPauseConsumed {
			m.stripSingleConsumedAutoLearnedLocked(name)
		}
		clear(m.curPauseConsumed)
		return
	}

	// Open test active: unkeyed/verb-only refusals fail closed unless the
	// mismatch was explicitly classified as background.
	if bgShapeKey == "" {
		if isBackgroundHint {
			return
		}
		m.learnDirty.Store(true)
		return
	}
	if m.openTestOwnedOverflow {
		m.learnDirty.Store(true)
		return
	}
	_, owned := m.openTestOwnedBgShapes[bgShapeKey]
	if owned && models.IsMutatingHTTPBackgroundShape(bgShapeKey) {
		m.learnDirty.Store(true)
		return
	}
	if _, startupBg := m.startupBgShapes[bgShapeKey]; startupBg {
		return
	}
	if owned {
		m.learnDirty.Store(true)
		return
	}
	if isBackgroundHint {
		return
	}
	if _, knownBg := m.knownBgShapes[bgShapeKey]; knownBg {
		return
	}
	m.learnDirty.Store(true)
}

func isRecordedOutsideTestMock(mk *models.Mock) bool {
	if mk == nil {
		return false
	}
	if mk.Spec.Metadata != nil {
		if strings.EqualFold(mk.Spec.Metadata["background"], "true") {
			return true
		}
		if strings.EqualFold(mk.Spec.Metadata["lifetime"], "background") {
			return true
		}
	}
	return mk.TestModeInfo.Lifetime == models.LifetimeSession || mk.TestModeInfo.Lifetime == models.LifetimeConnection
}

func mockBackgroundShapeKey(mk *models.Mock) string {
	return models.MockBackgroundShapeKey(mk)
}

func missBackgroundShapeKey(err error) (key string, bgHint bool) {
	if err == nil {
		return "", false
	}
	var pe models.ParserError
	if errors.As(err, &pe) && pe.MismatchReport != nil {
		r := pe.MismatchReport
		key = models.BackgroundShapeKey(r.Protocol, r.Operation, r.Command, r.ActualSummary)
		return key, r.Background || r.BackgroundRule != ""
	}
	var rep mismatchReporter
	if errors.As(err, &rep) && rep != nil {
		if r := rep.MismatchReport(); r != nil {
			key = models.BackgroundShapeKey(r.Protocol, r.Operation, r.Command, r.ActualSummary)
			return key, r.Background || r.BackgroundRule != ""
		}
	}
	return "", false
}
