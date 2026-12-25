package proxy

import (
	"context"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/models"
)

// legacyProtocolMockDB wraps a MockMemDb for a protocol whose entry in
// provenswitch.ExactMatchingFor is false. It presents v3.13.23 store behaviour
// even when the underlying MockManager has an exactView installed (mixed-set
// replay) or SetExactMatching(true) armed (keploy mock replay / runner):
//
//   - ExactServing, ExactMatchingArmed, ExactMatchingSuppressed, and MockSpent
//     all return false.
//   - Reads and consumes bypass exactView and operate on the v==nil trees
//     (and, in a mixed set, the separate legacyFiltered per-test window tree so
//     ON-protocol exactView pool/worker mocks in m.filtered are untouched).
//   - HoldToRound and ServingIn keep the legacy wrapper instead of installing
//     exact round scopes.
//   - It intentionally does NOT implement BaseMockDb() so no parser can unwrap
//     past it to observe ExactServing()==true on the underlying MockManager.
type legacyProtocolMockDB struct {
	base integrations.MockMemDb
	mm   *MockManager
}

func newLegacyProtocolMockDB(base integrations.MockMemDb) integrations.MockMemDb {
	if base == nil {
		return nil
	}
	if _, already := base.(*legacyProtocolMockDB); already {
		return base
	}
	if mm, ok := base.(*MockManager); ok {
		return mm.LegacyView()
	}
	return &legacyProtocolMockDB{
		base: base,
		mm:   unwrapMockManagerForLegacy(base),
	}
}

// LegacyView returns the single stable *legacyProtocolMockDB view cached on m,
// so pointer-keyed parser caches and cursors remain stable across connections.
func (m *MockManager) LegacyView() integrations.MockMemDb {
	if m == nil {
		return nil
	}
	m.legacyDBOnce.Do(func() {
		m.legacyDB = &legacyProtocolMockDB{base: m, mm: m}
	})
	return m.legacyDB
}

func unwrapMockManagerForLegacy(db integrations.MockMemDb) *MockManager {
	for db != nil {
		if mm, ok := db.(*MockManager); ok {
			return mm
		}
		if lp, ok := db.(*legacyProtocolMockDB); ok {
			return lp.mm
		}
		if bp, ok := db.(interface{ BaseMockDb() integrations.MockMemDb }); ok {
			next := bp.BaseMockDb()
			if next == db {
				break
			}
			db = next
			continue
		}
		break
	}
	return nil
}

// --- Exact-mode capabilities (always false for OFF protocols) ---

func (l *legacyProtocolMockDB) ExactServing() bool            { return false }
func (l *legacyProtocolMockDB) ExactMatchingArmed() bool      { return false }
func (l *legacyProtocolMockDB) ExactMatchingSuppressed() bool { return false }
func (l *legacyProtocolMockDB) MockSpent(string) bool         { return false }

func (l *legacyProtocolMockDB) StagingGeneration() uint64 {
	if l.mm != nil {
		return l.mm.Revision()
	}
	if r, ok := l.base.(interface{ Revision() uint64 }); ok {
		return r.Revision()
	}
	return 0
}

func (l *legacyProtocolMockDB) StagingGenerationByKind(kind models.Kind) uint64 {
	if l.mm != nil {
		return l.mm.RevisionByKind(kind)
	}
	if r, ok := l.base.(interface{ RevisionByKind(models.Kind) uint64 }); ok {
		return r.RevisionByKind(kind)
	}
	return 0
}

func (l *legacyProtocolMockDB) HoldToRound(integrations.CallRound) (integrations.MockMemDb, func() bool) {
	return l, func() bool { return false }
}

// --- MockReader (v == nil legacy paths) ---

func (l *legacyProtocolMockDB) GetFilteredMocks() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.legacyGetFilteredMocks()
	}
	return l.base.GetFilteredMocks()
}

func (l *legacyProtocolMockDB) GetFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.legacyGetFilteredMocksByKind(kind)
	}
	if bk, ok := l.base.(interface {
		GetFilteredMocksByKind(models.Kind) ([]*models.Mock, error)
	}); ok {
		return bk.GetFilteredMocksByKind(kind)
	}
	return l.base.GetFilteredMocks()
}

func (l *legacyProtocolMockDB) GetUnFilteredMocks() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getUnFilteredMocksIn(nil)
	}
	return l.base.GetUnFilteredMocks()
}

func (l *legacyProtocolMockDB) GetUnFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getUnFilteredMocksByKindIn(nil, kind)
	}
	if bk, ok := l.base.(interface {
		GetUnFilteredMocksByKind(models.Kind) ([]*models.Mock, error)
	}); ok {
		return bk.GetUnFilteredMocksByKind(kind)
	}
	return l.base.GetUnFilteredMocks()
}

func (l *legacyProtocolMockDB) GetMySQLCounts() (total, config, data int) {
	return l.base.GetMySQLCounts()
}

func (l *legacyProtocolMockDB) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.legacyGetFilteredMocksInWindow()
	}
	return l.base.GetFilteredMocksInWindow()
}

func (l *legacyProtocolMockDB) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.legacyGetFilteredMocksInWindow()
	}
	return l.base.GetPerTestMocksInWindow()
}

func (l *legacyProtocolMockDB) RangePerTestMocksInWindow(fn func(*models.Mock) bool) error {
	if l.mm != nil {
		mocks, err := l.mm.legacyGetFilteredMocksInWindow()
		if err != nil {
			return err
		}
		for _, mk := range mocks {
			if !fn(mk) {
				break
			}
		}
		return nil
	}
	if r, ok := l.base.(integrations.PerTestRanger); ok {
		return r.RangePerTestMocksInWindow(fn)
	}
	mocks, err := l.base.GetPerTestMocksInWindow()
	if err != nil {
		return err
	}
	for _, mk := range mocks {
		if !fn(mk) {
			break
		}
	}
	return nil
}

func (l *legacyProtocolMockDB) GetSessionMocks() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getSessionMocksIn(nil)
	}
	return l.base.GetSessionMocks()
}

func (l *legacyProtocolMockDB) GetStartupMocks() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getStartupMocksIn(nil)
	}
	return l.base.GetStartupMocks()
}

func (l *legacyProtocolMockDB) GetStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getStartupMocksByKindIn(nil, kind)
	}
	return l.base.GetStartupMocksByKind(kind)
}

func (l *legacyProtocolMockDB) GetSessionScopedMocks() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getSessionScopedMocksIn(nil)
	}
	return l.base.GetSessionScopedMocks()
}

func (l *legacyProtocolMockDB) GetConnectionMocks(connID string) ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getConnectionMocksIn(nil, connID)
	}
	return l.base.GetConnectionMocks(connID)
}

func (l *legacyProtocolMockDB) SessionMockHitCounts() map[string]uint64 {
	return l.base.SessionMockHitCounts()
}

// --- MockWriter / MockConsumer (v == nil legacy paths) ---

func (l *legacyProtocolMockDB) UpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	if l.mm != nil {
		return l.mm.legacyUpdateUnFilteredMock(old, new)
	}
	return l.base.UpdateUnFilteredMock(old, new)
}

func (l *legacyProtocolMockDB) DeleteFilteredMock(mock models.Mock) bool {
	if l.mm != nil {
		return l.mm.legacyDeleteFilteredMock(mock)
	}
	return l.base.DeleteFilteredMock(mock)
}

func (l *legacyProtocolMockDB) DeleteUnFilteredMock(mock models.Mock) bool {
	if l.mm != nil {
		return l.mm.legacyDeleteUnFilteredMock(mock)
	}
	return l.base.DeleteUnFilteredMock(mock)
}

func (l *legacyProtocolMockDB) DeleteStartupMock(mock models.Mock) bool {
	if l.mm != nil {
		return l.mm.legacyDeleteStartupMock(mock)
	}
	return l.base.DeleteStartupMock(mock)
}

func (l *legacyProtocolMockDB) MarkMockAsUsed(mock models.Mock) bool {
	if l.mm != nil {
		return l.mm.legacyMarkMockAsUsed(mock)
	}
	return l.base.MarkMockAsUsed(mock)
}

// --- WindowAware (v == nil legacy paths) ---

func (l *legacyProtocolMockDB) SetCurrentTestWindow(start, end time.Time) {
	l.base.SetCurrentTestWindow(start, end)
}

func (l *legacyProtocolMockDB) IsTestWindowActive() bool {
	if l.mm != nil {
		return l.mm.legacyIsTestWindowActive()
	}
	return l.base.IsTestWindowActive()
}

func (l *legacyProtocolMockDB) HasFirstTestFired() bool {
	if l.mm != nil {
		return l.mm.legacyHasFirstTestFired()
	}
	return l.base.HasFirstTestFired()
}

func (l *legacyProtocolMockDB) FirstTestWindowStart() time.Time {
	return l.base.FirstTestWindowStart()
}

func (l *legacyProtocolMockDB) WindowSnapshot() models.WindowSnapshot {
	if l.mm != nil {
		return l.mm.legacyWindowSnapshot()
	}
	return l.base.WindowSnapshot()
}

func (l *legacyProtocolMockDB) CurrentTestWindow() (time.Time, time.Time) {
	if l.mm != nil {
		return l.mm.legacyCurrentTestWindow()
	}
	return l.base.CurrentTestWindow()
}

func (l *legacyProtocolMockDB) ClaimOnce(key string) bool {
	return l.base.ClaimOnce(key)
}

// --- Legacy optional facets forwarded cleanly ---

func (l *legacyProtocolMockDB) Revision() uint64 {
	if l.mm != nil {
		return l.mm.Revision()
	}
	if r, ok := l.base.(interface{ Revision() uint64 }); ok {
		return r.Revision()
	}
	return 0
}

func (l *legacyProtocolMockDB) RevisionByKind(kind models.Kind) uint64 {
	if l.mm != nil {
		return l.mm.RevisionByKind(kind)
	}
	if r, ok := l.base.(interface{ RevisionByKind(models.Kind) uint64 }); ok {
		return r.RevisionByKind(kind)
	}
	return 0
}

func (l *legacyProtocolMockDB) SessionRevisionByKind(kind models.Kind) uint64 {
	if l.mm != nil {
		return l.mm.SessionRevisionByKind(kind)
	}
	if r, ok := l.base.(interface{ SessionRevisionByKind(models.Kind) uint64 }); ok {
		return r.SessionRevisionByKind(kind)
	}
	return 0
}

func (l *legacyProtocolMockDB) IsClosed() bool {
	if l.mm != nil {
		return l.mm.IsClosed()
	}
	if c, ok := l.base.(interface{ IsClosed() bool }); ok {
		return c.IsClosed()
	}
	return false
}

func (l *legacyProtocolMockDB) WhenRestaged(slot any, release func()) {
	if l.mm != nil {
		l.mm.WhenRestaged(slot, release)
		return
	}
	if w, ok := l.base.(interface{ WhenRestaged(any, func()) }); ok {
		w.WhenRestaged(slot, release)
	}
}

func (l *legacyProtocolMockDB) Keep(slot any, mk func() any) (any, bool) {
	if l.mm != nil {
		return l.mm.Keep(slot, mk)
	}
	if k, ok := l.base.(integrations.ParserKeep); ok {
		return k.Keep(slot, mk)
	}
	return nil, false
}

func (l *legacyProtocolMockDB) MockCursorIndex(key string, n int) int {
	if l.mm != nil {
		return l.mm.cursorIndexAt(cursorSlotIn(nil, key), n)
	}
	if c, ok := l.base.(integrations.MockCursor); ok {
		return c.MockCursorIndex(key, n)
	}
	return -1
}

func (l *legacyProtocolMockDB) AdvanceMockCursor(key string, servedIdx, n int) {
	if l.mm != nil {
		l.mm.advanceCursorAt(cursorSlotIn(nil, key), servedIdx, n)
		return
	}
	if c, ok := l.base.(integrations.MockCursor); ok {
		c.AdvanceMockCursor(key, servedIdx, n)
	}
}

func (l *legacyProtocolMockDB) StatementCatalog(kind models.Kind) []*models.Mock {
	if l.mm != nil {
		return l.mm.StatementCatalog(kind)
	}
	if sc, ok := l.base.(integrations.StatementCatalog); ok {
		return sc.StatementCatalog(kind)
	}
	return nil
}

func (l *legacyProtocolMockDB) RecordedWindows() *models.WindowSchedule {
	if l.mm != nil {
		return l.mm.RecordedWindows()
	}
	if rw, ok := l.base.(integrations.RecordedWindowsReader); ok {
		return rw.RecordedWindows()
	}
	return nil
}

func (l *legacyProtocolMockDB) WindowChanged() <-chan struct{} {
	if l.mm != nil {
		return l.mm.WindowChanged()
	}
	if wp, ok := l.base.(integrations.WindowPacer); ok {
		return wp.WindowChanged()
	}
	return nil
}

func (l *legacyProtocolMockDB) StagingEpoch() uint64 {
	if l.mm != nil {
		return l.mm.StagingEpoch()
	}
	if wp, ok := l.base.(integrations.WindowPacer); ok {
		return wp.StagingEpoch()
	}
	return 0
}

func (l *legacyProtocolMockDB) WindowRewinds() (uint64, time.Time) {
	if l.mm != nil {
		return l.mm.legacyWindowRewinds()
	}
	if wr, ok := l.base.(integrations.WindowRewindCounter); ok {
		return wr.WindowRewinds()
	}
	start, _ := l.CurrentTestWindow()
	return 0, start
}

func (l *legacyProtocolMockDB) GetPerTestMocksWithRewinds() ([]*models.Mock, uint64, time.Time, error) {
	if l.mm != nil {
		return l.mm.legacyGetFilteredMocksInWindowWithRewinds()
	}
	if wr, ok := l.base.(integrations.WindowRewindCounter); ok {
		return wr.GetPerTestMocksWithRewinds()
	}
	mocks, err := l.GetPerTestMocksInWindow()
	start, _ := l.CurrentTestWindow()
	return mocks, 0, start, err
}

func (l *legacyProtocolMockDB) GetCarryOverMocks() ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getCarryOverMocksIn(nil)
	}
	if co, ok := l.base.(integrations.CarryOverReader); ok {
		return co.GetCarryOverMocks()
	}
	return nil, nil
}

func (l *legacyProtocolMockDB) GetCarryOverMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if l.mm != nil {
		return l.mm.getCarryOverMocksByKindIn(nil, kind)
	}
	if co, ok := l.base.(integrations.CarryOverReader); ok {
		return co.GetCarryOverMocksByKind(kind)
	}
	return nil, nil
}

func (l *legacyProtocolMockDB) StartupCutoff() time.Time {
	if l.mm != nil {
		return l.mm.StartupCutoff()
	}
	return integrations.StartupCutoffOf(l.base)
}

func (l *legacyProtocolMockDB) MaxStartupBootEpoch(cutoff time.Time, kind models.Kind, keys ...string) int {
	if l.mm != nil {
		return l.mm.MaxStartupBootEpoch(cutoff, kind, keys...)
	}
	v, _ := integrations.MaxStartupBootEpochOf(l.base, cutoff, kind, keys...)
	return v
}

func (l *legacyProtocolMockDB) RecordedWindowIndex(t time.Time) (int, bool) {
	if l.mm != nil {
		return l.mm.RecordedWindowIndex(t)
	}
	if rw, ok := l.base.(integrations.RecordedWindowIndex); ok {
		return rw.RecordedWindowIndex(t)
	}
	return -1, false
}

func (l *legacyProtocolMockDB) OwnerTestWindow(t time.Time) (models.TestWindow, bool, bool) {
	if l.mm != nil {
		return l.mm.OwnerTestWindow(t)
	}
	if wo, ok := l.base.(integrations.WindowOwnership); ok {
		return wo.OwnerTestWindow(t)
	}
	return models.TestWindow{}, false, false
}

func (l *legacyProtocolMockDB) OwnerTestWindowSpan(start, end time.Time) (models.TestWindow, bool) {
	if l.mm != nil {
		return l.mm.OwnerTestWindowSpan(start, end)
	}
	if wo, ok := l.base.(integrations.WindowOwnership); ok {
		return wo.OwnerTestWindowSpan(start, end)
	}
	return models.TestWindow{}, false
}

func (l *legacyProtocolMockDB) EdgeOwnerWindow(m *models.Mock) (models.TestWindow, bool) {
	if l.mm != nil {
		return l.mm.EdgeOwnerWindow(m)
	}
	if wo, ok := l.base.(integrations.WindowOwnership); ok {
		return wo.EdgeOwnerWindow(m)
	}
	return models.TestWindow{}, false
}

func (l *legacyProtocolMockDB) TallyOwnership(e integrations.OwnershipEvent) {
	if l.mm != nil {
		l.mm.TallyOwnership(e)
		return
	}
	if ot, ok := l.base.(integrations.OwnershipTally); ok {
		ot.TallyOwnership(e)
	}
}

func (l *legacyProtocolMockDB) RecordWindowAlternatives(consumed *models.Mock, winStart, winEnd time.Time, alts []*models.Mock) {
	if l.mm != nil {
		l.mm.recordWindowAlternatives(consumed, winStart, winEnd, alts)
		return
	}
	if wr, ok := l.base.(integrations.WindowReclaim); ok {
		wr.RecordWindowAlternatives(consumed, winStart, winEnd, alts)
	}
}

func (l *legacyProtocolMockDB) ReclaimableInWindow(winStart, winEnd time.Time) []*models.Mock {
	if l.mm != nil {
		return l.mm.reclaimableInWindow(winStart, winEnd)
	}
	if wr, ok := l.base.(integrations.WindowReclaim); ok {
		return wr.ReclaimableInWindow(winStart, winEnd)
	}
	return nil
}

func (l *legacyProtocolMockDB) CommitWindowReclaim(reclaimed *models.Mock, winStart, winEnd time.Time) (*models.Mock, bool) {
	if l.mm != nil {
		return l.mm.commitWindowReclaim(reclaimed, winStart, winEnd)
	}
	if wr, ok := l.base.(integrations.WindowReclaim); ok {
		return wr.CommitWindowReclaim(reclaimed, winStart, winEnd)
	}
	return nil, false
}

func (l *legacyProtocolMockDB) ClaimStartupWireLog(name string) (string, bool) {
	if l.mm != nil {
		return l.mm.ClaimStartupWireLog(name)
	}
	if st, ok := l.base.(integrations.StartupServeTracker); ok {
		return st.ClaimStartupWireLog(name)
	}
	return "", false
}

func (l *legacyProtocolMockDB) LogStartupWireServed(name, kind, phase string, writtenBytes int64, wireDigest string, complete bool) {
	if l.mm != nil {
		l.mm.LogStartupWireServed(name, kind, phase, writtenBytes, wireDigest, complete)
		return
	}
	if st, ok := l.base.(integrations.StartupServeTracker); ok {
		st.LogStartupWireServed(name, kind, phase, writtenBytes, wireDigest, complete)
	}
}

func (l *legacyProtocolMockDB) WantStartupWireDigest(name string) bool {
	if l.mm != nil {
		return l.mm.WantStartupWireDigest(name)
	}
	if opt, ok := l.base.(integrations.StartupWireDigestOpt); ok {
		return opt.WantStartupWireDigest(name)
	}
	return false
}

// --- WindowBackstop / CallOutcomeRecorder ---

func (l *legacyProtocolMockDB) BeginWindowCall() func() {
	if l.mm != nil {
		return l.mm.BeginWindowCall()
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.BeginWindowCall()
	}
	return func() {}
}

func (l *legacyProtocolMockDB) EnsureWindowCohort(kind models.Kind, keys ...string) error {
	if l.mm != nil {
		return l.mm.EnsureWindowCohort(kind, keys...)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.EnsureWindowCohort(kind, keys...)
	}
	return nil
}

func (l *legacyProtocolMockDB) HasDeferredGiantCohort(kind models.Kind, keys ...string) bool {
	if l.mm != nil {
		return l.mm.HasDeferredGiantCohort(kind, keys...)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.HasDeferredGiantCohort(kind, keys...)
	}
	return false
}

func (l *legacyProtocolMockDB) StreamWindowOffHeapCohort(kind models.Kind, keys []string, chunkSize int, visit func(chunk []*models.Mock) bool) error {
	if l.mm != nil {
		return l.mm.StreamWindowOffHeapCohort(kind, keys, chunkSize, visit)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.StreamWindowOffHeapCohort(kind, keys, chunkSize, visit)
	}
	return nil
}

func (l *legacyProtocolMockDB) AdmitWindowMock(mk *models.Mock) error {
	if l.mm != nil {
		return l.mm.AdmitWindowMock(mk)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.AdmitWindowMock(mk)
	}
	return nil
}

func (l *legacyProtocolMockDB) WindowKindActive(kind models.Kind) bool {
	if l.mm != nil {
		return l.mm.WindowKindActive(kind)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.WindowKindActive(kind)
	}
	return false
}

func (l *legacyProtocolMockDB) WindowMissAnnotation(kind models.Kind) string {
	if l.mm != nil {
		return l.mm.WindowMissAnnotation(kind)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.WindowMissAnnotation(kind)
	}
	return ""
}

func (l *legacyProtocolMockDB) WindowTotalByKind(kind models.Kind) int {
	if l.mm != nil {
		return l.mm.WindowTotalByKind(kind)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.WindowTotalByKind(kind)
	}
	return 0
}

func (l *legacyProtocolMockDB) WindowGlobalPoolMeta(kind models.Kind) any {
	if l.mm != nil {
		return l.mm.WindowGlobalPoolMeta(kind)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.WindowGlobalPoolMeta(kind)
	}
	return nil
}

func (l *legacyProtocolMockDB) PinWindowKind(kind models.Kind, reason string) error {
	if l.mm != nil {
		return l.mm.PinWindowKind(kind, reason)
	}
	if wb, ok := l.base.(integrations.WindowBackstop); ok {
		return wb.PinWindowKind(kind, reason)
	}
	return nil
}

func (l *legacyProtocolMockDB) RecordCallOutcome(ev integrations.CallOutcomeEvent) {
	if l.mm != nil {
		l.mm.RecordCallOutcome(ev)
		return
	}
	if cr, ok := l.base.(integrations.CallOutcomeRecorder); ok {
		cr.RecordCallOutcome(ev)
	}
}

func (l *legacyProtocolMockDB) AtSetEnd(kind models.Kind, file func(ctx context.Context)) (func(), bool) {
	if l.mm != nil {
		return l.mm.AtSetEnd(kind, file)
	}
	if se, ok := l.base.(integrations.SetEndFiler); ok {
		return se.AtSetEnd(kind, file)
	}
	return func() {}, false
}

func (l *legacyProtocolMockDB) RunPlace() models.RunPlace {
	if l.mm != nil {
		return l.mm.RunPlace()
	}
	if rp, ok := l.base.(integrations.RunPlacer); ok {
		return rp.RunPlace()
	}
	return models.RunPlace{}
}

func (l *legacyProtocolMockDB) RunPlaceChanged() <-chan struct{} {
	if l.mm != nil {
		return l.mm.RunPlaceChanged()
	}
	if rp, ok := l.base.(integrations.RunPlacer); ok {
		return rp.RunPlaceChanged()
	}
	return nil
}

func (l *legacyProtocolMockDB) IdleUntilRunPlaceChanges(changed <-chan struct{}, mark func() (release func())) (func(), bool) {
	if l.mm != nil {
		return l.mm.IdleUntilRunPlaceChanges(changed, mark)
	}
	if rp, ok := l.base.(integrations.RunPlacer); ok {
		return rp.IdleUntilRunPlaceChanges(changed, mark)
	}
	return nil, false
}

func (l *legacyProtocolMockDB) OpenTestRecordings() []*models.Mock {
	if l.mm != nil {
		return l.mm.legacyOpenTestRecordings()
	}
	if rp, ok := l.base.(integrations.RunPlacer); ok {
		return rp.OpenTestRecordings()
	}
	return nil
}

func (l *legacyProtocolMockDB) ClaimHold(name string) bool {
	if l.mm != nil {
		return l.mm.ClaimHold(name)
	}
	if rp, ok := l.base.(integrations.RunPlacer); ok {
		return rp.ClaimHold(name)
	}
	return false
}

// --- MockManager legacy helpers ---

// UpdateLegacyTestWindow updates the per-test tree and window bounds for
// OFF-protocol mocks inside a mixed test set without disturbing exactView,
// m.filtered (which holds ON-protocol pool/worker mocks), m.unfiltered, or
// m.startup.
func (m *MockManager) UpdateLegacyTestWindow(filtered []*models.Mock, start, end time.Time) {
	m.rearmMu.Lock()
	defer m.rearmMu.Unlock()
	m.swapMu.Lock()
	defer m.swapMu.Unlock()

	if !start.IsZero() && !end.IsZero() && len(filtered) > 0 {
		gapFrom, hasGap := m.testWindows.Load().GapBefore(start)
		kept := make([]*models.Mock, 0, len(filtered))
		for _, mk := range filtered {
			if mk == nil {
				continue
			}
			req, res := mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock
			if req.IsZero() || res.IsZero() {
				kept = append(kept, mk)
				continue
			}
			if pkg.LeaveOutAnsweredBeforeAsked(m.logger, mk) {
				continue
			}
			switch place := models.PlaceOf(mk); {
			case !place.Before(start) && !place.After(end):
				kept = append(kept, mk)
			case inFlightAtStart(mk, req, res, gapFrom, start, hasGap):
				kept = append(kept, mk)
			case m.isEdgeOwnedByWindow(mk, start, end):
				kept = append(kept, mk)
			}
		}
		filtered = kept
	}

	b := m.buildTier(filtered, true)
	m.treesMu.Lock()
	oldLegacy := m.legacyFiltered
	for k := range m.legacyFilteredByKind {
		b.touched[k] = struct{}{}
	}
	if m.tierNameIndexEnabled.Load() && b.tree != nil {
		b.tree.enableNameIndex()
	}
	m.legacyFiltered = b.tree
	m.legacyFilteredByKind = b.byKind
	m.treesMu.Unlock()

	if !start.IsZero() && !start.Equal(models.BaseTime) {
		for k := range m.fileCarryOver(oldLegacy, nil, filtered, start) {
			b.touched[k] = struct{}{}
		}
	}

	m.windowMu.Lock()
	m.windowStart = start
	m.windowEnd = end
	m.windowMu.Unlock()
	if !start.IsZero() && !start.Equal(models.BaseTime) {
		m.testFiredThisSet = true
		m.testStagedThisSet = true
	}

	for k := range b.touched {
		m.bumpRevisionKind(k)
	}
	m.bumpRevisionAll()
	m.signalWindowChange()
}

func (m *MockManager) legacyFilteredTreeLocked() *TreeDb {
	if m.exactView() != nil && m.legacyFiltered != nil {
		return m.legacyFiltered
	}
	return m.filtered
}

func (m *MockManager) legacyFilteredKindTreeLocked(kind models.Kind) *TreeDb {
	if m.exactView() != nil && m.legacyFiltered != nil {
		return m.legacyFilteredByKind[kind]
	}
	return m.filteredByKind[kind]
}

func (m *MockManager) legacyGetFilteredMocks() ([]*models.Mock, error) {
	m.treesMu.RLock()
	tree := m.legacyFilteredTreeLocked()
	m.treesMu.RUnlock()
	if tree == nil {
		return nil, nil
	}
	var out []*models.Mock
	tree.rangeValues(func(v interface{}) bool {
		if mk, ok := v.(*models.Mock); ok && mk != nil {
			out = append(out, mk)
		}
		return true
	})
	return out, nil
}

func (m *MockManager) legacyGetFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	m.treesMu.RLock()
	tree := m.legacyFilteredKindTreeLocked(kind)
	m.treesMu.RUnlock()
	if tree == nil {
		return nil, nil
	}
	var out []*models.Mock
	tree.rangeValues(func(v interface{}) bool {
		if mk, ok := v.(*models.Mock); ok && mk != nil {
			out = append(out, mk)
		}
		return true
	})
	return out, nil
}

func (m *MockManager) legacyGetFilteredMocksInWindow() ([]*models.Mock, error) {
	mocks, _, _, err := m.legacyGetFilteredMocksInWindowWithRewinds()
	return mocks, err
}

func (m *MockManager) legacyGetFilteredMocksInWindowWithRewinds() ([]*models.Mock, uint64, time.Time, error) {
	m.swapMu.RLock()
	m.treesMu.RLock()
	tree := m.legacyFilteredTreeLocked()
	m.treesMu.RUnlock()
	m.windowMu.RLock()
	start, end, rewinds := m.windowStart, m.windowEnd, m.rewinds
	m.windowMu.RUnlock()
	m.swapMu.RUnlock()

	if tree == nil {
		return nil, rewinds, start, nil
	}
	var all []*models.Mock
	tree.rangeValues(func(v interface{}) bool {
		if mk, ok := v.(*models.Mock); ok && mk != nil {
			all = append(all, mk)
		}
		return true
	})
	if start.IsZero() || end.IsZero() {
		return all, rewinds, start, nil
	}
	out := make([]*models.Mock, 0, len(all))
	gapFrom, hasGap := m.testWindows.Load().GapBefore(start)
	for _, mk := range all {
		if mk == nil {
			continue
		}
		req, res := mk.Spec.ReqTimestampMock, mk.Spec.ResTimestampMock
		if req.IsZero() || res.IsZero() {
			out = append(out, mk)
			continue
		}
		if pkg.LeaveOutAnsweredBeforeAsked(m.logger, mk) {
			continue
		}
		switch place := models.PlaceOf(mk); {
		case !place.Before(start) && !place.After(end):
			out = append(out, mk)
		case inFlightAtStart(mk, req, res, gapFrom, start, hasGap):
			out = append(out, mk)
		case m.isEdgeOwnedByWindow(mk, start, end):
			out = append(out, mk)
		}
	}
	return out, rewinds, start, nil
}

func (m *MockManager) legacyIsTestWindowActive() bool {
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.windowActiveLocked()
}

func (m *MockManager) legacyHasFirstTestFired() bool {
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.testFiredThisSet || m.scopeOpen
}

func (m *MockManager) legacyWindowSnapshot() models.WindowSnapshot {
	m.swapMu.RLock()
	defer m.swapMu.RUnlock()
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return models.WindowSnapshot{
		Active:         m.windowActiveLocked(),
		FirstTestFired: m.testFiredThisSet || m.scopeOpen,
	}
}

func (m *MockManager) legacyCurrentTestWindow() (time.Time, time.Time) {
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.windowStart, m.windowEnd
}

func (m *MockManager) legacyWindowRewinds() (uint64, time.Time) {
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return m.rewinds, m.windowStart
}

func (m *MockManager) legacyOpenTestRecordings() []*models.Mock {
	mocks, _ := m.legacyGetFilteredMocksInWindow()
	return mocks
}

func (m *MockManager) legacyDeleteFilteredMock(mock models.Mock) bool {
	if m.exactView() != nil {
		m.treesMu.RLock()
		legTree := m.legacyFiltered
		legKind := m.legacyFilteredByKind[mock.Kind]
		m.treesMu.RUnlock()
		if legTree != nil {
			deletedGlobal, _ := legTree.deleteMockReturning(mock.TestModeInfo, mock)
			if legKind != nil {
				m.treesMu.Lock()
				legKind.deleteMock(mock.TestModeInfo, mock)
				m.treesMu.Unlock()
			}
			if deletedGlobal {
				_ = m.flagMockAsUsed(models.MockState{
					Name:             mock.Name,
					Kind:             mock.Kind,
					Usage:            models.Deleted,
					IsFiltered:       mock.TestModeInfo.IsFiltered,
					SortOrder:        mock.TestModeInfo.SortOrder,
					Type:             mock.Spec.Metadata["type"],
					DataPlane:        dataPlaneTyped(&mock),
					Lifetime:         mock.TestModeInfo.Lifetime,
					ReqTimestampMock: models.FormatMockTimestamp(mock.Spec.ReqTimestampMock),
					ResTimestampMock: models.FormatMockTimestamp(mock.Spec.ResTimestampMock),
					AnswerPlaced:     models.IsAnswerPlaced(&mock),
					ReqBodyNoise:     reqBodyNoiseOf(mock.Spec),
				}, mock.TestModeInfo.StagedSet)
				m.bumpRevisionKind(mock.Kind)
				m.bumpRevisionAll()
				return true
			}
			return m.deleteStartupTierWithTrack(mock, false, false, "")
		}
	}
	return m.deleteFilteredTierWithTrack(mock, false, false, "")
}

func (m *MockManager) legacyDeleteUnFilteredMock(mock models.Mock) bool {
	return m.deleteUnFilteredTierWithTrack(mock, false, false, "")
}

func (m *MockManager) legacyDeleteStartupMock(mock models.Mock) bool {
	return m.deleteStartupTierWithTrack(mock, false, false, "")
}

func (m *MockManager) legacyUpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	return m.updateUnFilteredTierWithExact(old, new, false, false, "", false)
}

func (m *MockManager) legacyMarkMockAsUsed(mock models.Mock) bool {
	return m.markUsedTierWithTrack(mock, false, m.exact.learnEnded.Load(), false, "")
}

var (
	_ integrations.MockMemDb                     = (*legacyProtocolMockDB)(nil)
	_ integrations.ExactServingReader            = (*legacyProtocolMockDB)(nil)
	_ integrations.ExactMatchingReader           = (*legacyProtocolMockDB)(nil)
	_ integrations.ExactMatchingSuppressedReader = (*legacyProtocolMockDB)(nil)
	_ integrations.StagingGenerations            = (*legacyProtocolMockDB)(nil)
	_ integrations.RoundHolder                   = (*legacyProtocolMockDB)(nil)
	_ integrations.PerTestRanger                 = (*legacyProtocolMockDB)(nil)
	_ integrations.MockCursor                    = (*legacyProtocolMockDB)(nil)
	_ integrations.StatementCatalog              = (*legacyProtocolMockDB)(nil)
	_ integrations.RecordedWindowsReader         = (*legacyProtocolMockDB)(nil)
	_ integrations.WindowPacer                   = (*legacyProtocolMockDB)(nil)
	_ integrations.WindowRewindCounter           = (*legacyProtocolMockDB)(nil)
	_ integrations.CarryOverReader               = (*legacyProtocolMockDB)(nil)
	_ integrations.StartupCutoffProvider         = (*legacyProtocolMockDB)(nil)
	_ integrations.StartupBootEpochProvider      = (*legacyProtocolMockDB)(nil)
	_ integrations.RecordedWindowIndex           = (*legacyProtocolMockDB)(nil)
	_ integrations.WindowOwnership               = (*legacyProtocolMockDB)(nil)
	_ integrations.OwnershipTally                = (*legacyProtocolMockDB)(nil)
	_ integrations.WindowReclaim                 = (*legacyProtocolMockDB)(nil)
	_ integrations.StartupServeTracker           = (*legacyProtocolMockDB)(nil)
	_ integrations.StartupWireDigestOpt          = (*legacyProtocolMockDB)(nil)
	_ integrations.ParserKeep                    = (*legacyProtocolMockDB)(nil)
	_ integrations.WindowBackstop                = (*legacyProtocolMockDB)(nil)
	_ integrations.CallOutcomeRecorder           = (*legacyProtocolMockDB)(nil)
	_ integrations.SetEndFiler                   = (*legacyProtocolMockDB)(nil)
	_ integrations.RunPlacer                     = (*legacyProtocolMockDB)(nil)
)
