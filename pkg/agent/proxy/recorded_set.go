package proxy

import (
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

type inboundOriginState struct {
	ks     *dynamicval.KnownSet
	unread bool
}

type originIndexHooks struct {
	inbound  atomic.Pointer[inboundOriginState]
	appClock atomic.Pointer[func(time.Time) (time.Time, bool)]
}

var _ integrations.DynamicValLoggerProvider = (*MockManager)(nil)

// DynamicValLogger implements integrations.DynamicValLoggerProvider so
// set-level origin-index notices (such as phrase-index work-limit cuts) reach
// the proxy's configured logger instead of zap.L().
func (m *MockManager) DynamicValLogger() *zap.Logger {
	if m == nil {
		return nil
	}
	return m.logger
}

// RangeRecordedSet implements integrations.RecordedSetRanger: the recordings
// of kind its trees hold (per-test, session, startup), then those the agent
// keeps on disk (SetRecordedOfKind), each once by name, whatever a read
// shows of them (a test's window, a consume, exact serving's view). With no
// on-disk source staged, whole is false and nothing is visited: the agent
// hands one as it stages a set it keeps on disk (Agent.stageMocks), and the
// trees of a set it keeps resident may hold only the open test's window. So
// it is for a kind the agent's on-disk store does not list (diskListsKind),
// which that source ranges none of.
//
// The trees and the source are read together under swapMu, as one staging
// installed them (installRecordedOfKindLocked): the agent hands a set's
// source before it stages that set, so a read between the two still ranges
// the set staged, never its trees with the next set's on-disk recordings.
func (m *MockManager) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return m.rangeRecordedSetIn(m.activeReadView(), kind, visit, false)
}

var _ integrations.RecordedSetMockByNameLoader = (*MockManager)(nil)

// LoadRecordedSetMockByName implements integrations.RecordedSetMockByNameLoader:
// resolves one recording of kind by exact name in O(1) across resident trees
// and the staged on-disk stores without active-view filtering or linear scans.
// Resident trees and byNameStaged are snapshotted together under swapMu so a
// lookup never pairs one staging's trees with another set's on-disk source.
func (m *MockManager) LoadRecordedSetMockByName(kind models.Kind, name string) (*models.Mock, error) {
	if m == nil || m.closed.Load() || name == "" {
		return nil, nil
	}
	m.swapMu.RLock()
	if st := m.outsideNow(); st != nil && st.epoch == m.stagingEpoch.Load() {
		if cand := st.lookupStaged(name); cand != nil && (kind == "" || cand.Kind == kind) {
			m.swapMu.RUnlock()
			return cand, nil
		}
	}
	m.treesMu.RLock()
	trees := []*TreeDb{m.startup, m.filtered, m.unfiltered}
	m.treesMu.RUnlock()
	m.exact.ofKind.mu.Lock()
	byName := m.exact.ofKind.byNameStaged
	m.exact.ofKind.mu.Unlock()
	m.swapMu.RUnlock()
	for _, tr := range trees {
		if tr == nil {
			continue
		}
		if cand, indexed := tr.findByNameAndKind(name, kind); indexed {
			if cand != nil {
				return cand, nil
			}
			continue
		}
		for _, cand := range m.treeValues(tr, kind) {
			if cand != nil && cand.Name == name && (kind == "" || cand.Kind == kind) {
				return cand, nil
			}
		}
	}
	if byName == nil {
		return nil, nil
	}
	mk, err := byName(name)
	if err != nil || mk == nil {
		return nil, err
	}
	if kind != "" && mk.Kind != kind {
		return nil, nil
	}
	return mk, nil
}

// RangeRecordedSetForAppStart implements integrations.RecordedSetAppStartRanger:
// hides later-pause timed per-test recordings at app start just like
// RangeRecordedSet, while returning scannedToEnd=true whenever the underlying
// source completed cleanly without error so app-start serving and miss-memo
// callers neither rescan nor fall back to unfiltered RangeAllRecordedSet.
func (m *MockManager) RangeRecordedSetForAppStart(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	var skipped atomic.Bool
	return m.rangeRecordedSetTracked(m.activeReadView(), kind, visit, false, nil, &skipped)
}

// IsAppStartHidden implements integrations.AppStartHiddenChecker.
func (m *MockManager) IsAppStartHidden(mk *models.Mock) bool {
	if m == nil || mk == nil {
		return false
	}
	return m.isAppStartHiddenIn(m.activeReadView(), mk)
}

func (m *MockManager) isAppStartHiddenIn(v *exactView, mk *models.Mock) bool {
	if m == nil || v == nil || mk == nil || !v.atAppStart || v.startSchedule.Len() == 0 {
		return false
	}
	check := mk
	if check.Spec.ReqTimestampMock.IsZero() && check.Spec.ResTimestampMock.IsZero() && check.Name != "" {
		if resolved := m.resolveMockForAppStartCheck(v, check); resolved != nil {
			check = resolved
		}
	}
	return !v.isReusableWorkerMock(check) && v.isLaterPauseAtAppStart(check)
}

// RangeRecordedSetRequestsOnly implements integrations.RecordedSetRequestsOnlyRanger.
func (m *MockManager) RangeRecordedSetRequestsOnly(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	return m.rangeRecordedSetIn(m.activeReadView(), kind, visit, true)
}

// RangeRecordedSetFilteredRequestsOnly implements integrations.RecordedSetFilteredRequestsOnlyRanger.
func (m *MockManager) RangeRecordedSetFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return integrations.RangeRecordedSetRequestsOnly(self, kind, visit)
	}
	var skipped atomic.Bool
	sourceOK, err := m.rangeRecordedSetTracked(m.activeReadView(), kind, visit, true, skipMeta, &skipped)
	return sourceOK && !skipped.Load(), err
}

// RangeRecordedHTTPWordSkel implements integrations.RecordedHTTPWordSkelRanger:
// streams ONLY HTTP request key fields (Name, Method, URL, Body) for resident
// HTTP mocks and on-disk HTTP mocks (scoped to windowKeys + pinned HTTP mocks
// when a window-key index is present) without decoding full models.Mock structs.
func (m *MockManager) RangeRecordedHTTPWordSkel(self integrations.MockMemDb, windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	return m.rangeRecordedHTTPWordSkelIn(windowKeys, visit)
}

func (m *MockManager) rangeRecordedHTTPWordSkelIn(windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (bool, error) {
	if m.closed.Load() || !diskListsKind(models.HTTP) {
		return false, nil
	}
	m.swapMu.RLock()
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.httpWordSkelStaged
	m.exact.ofKind.mu.Unlock()
	var staged []*models.Mock
	if src != nil {
		staged = m.stagedOfKind(models.HTTP)
	}
	m.swapMu.RUnlock()
	if src == nil {
		return false, nil
	}
	seen := make(map[string]struct{}, len(staged))
	for _, mk := range staged {
		if mk == nil || mk.Kind != models.HTTP || mk.Spec.HTTPReq == nil {
			continue
		}
		if mk.Name != "" {
			if _, dup := seen[mk.Name]; dup {
				continue
			}
			seen[mk.Name] = struct{}{}
		}
		r := mk.Spec.HTTPReq
		var body []byte
		if r.BodyUndecoded {
			body = []byte(r.BodyRaw)
		} else if r.Body != "" {
			body = []byte(r.Body)
		}
		if !visit(mk.Name, string(r.Method), r.URL, body) {
			return true, nil
		}
	}
	err := src(windowKeys, func(name, method, rawURL string, body []byte) bool {
		if name != "" {
			if _, dup := seen[name]; dup {
				return true
			}
			seen[name] = struct{}{}
		}
		return visit(name, method, rawURL, body)
	})
	return err == nil, err
}

// RangeRecordedSetPinned implements integrations.RecordedSetPinnedRanger:
// visits every resident mock of kind followed by every on-disk mock of kind
// marked pinned by WindowKeyExtractor (protocol metadata such as MySQL
// handshakes, InitDB, ChangeUser, and StmtPrepare), skipping off-heap
// key-paged data mocks without decoding them. Because this is a set-wide
// metadata index ranger (never a serving door), it does not hide later-pause
// pinned metadata at app start.
func (m *MockManager) RangeRecordedSetPinned(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return false, nil
	}
	return m.rangeRecordedSetPinnedIn(kind, visit)
}

func (m *MockManager) rangeRecordedSetPinnedIn(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if m.closed.Load() || !diskListsKind(kind) {
		return false, nil
	}
	m.swapMu.RLock()
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.pinnedStaged
	m.exact.ofKind.mu.Unlock()
	var staged []*models.Mock
	if src != nil {
		staged = m.stagedOfKind(kind)
	}
	m.swapMu.RUnlock()
	if src == nil {
		return false, nil
	}
	type item struct {
		name string
		load func() (*models.Mock, error)
	}
	seen := make(map[string]bool, len(staged))
	for _, mk := range staged {
		seen[mk.Name] = true
	}
	var diskItems []item
	usedIdx, srcErr := src(kind, func(name string, load func() (*models.Mock, error)) bool {
		if seen[name] {
			return true
		}
		seen[name] = true
		diskItems = append(diskItems, item{name: name, load: load})
		return true
	})
	if srcErr != nil || !usedIdx {
		return false, srcErr
	}
	for _, mk := range staged {
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			return true, nil
		}
	}
	for _, it := range diskItems {
		if !visit(it.name, it.load) {
			return true, nil
		}
	}
	return true, nil
}

func (m *MockManager) rangeRecordedSetIn(v *exactView, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool) (bool, error) {
	var skipped atomic.Bool
	sourceOK, err := m.rangeRecordedSetTracked(v, kind, visit, requestsOnly, nil, &skipped)
	return sourceOK && !skipped.Load(), err
}

// appStartSkipMetaFunc returns a compact-metadata predicate that skips
// post-cutoff LifetimePerTest later-pause recordings BEFORE any disk decode
// during app start (mirroring isLaterPauseAtCutoffWithAck). Returns nil when
// not at app start, when no positive first-test cutoff exists (cutoff == 0),
// or when declared sessionCalls are active.
func (m *MockManager) appStartSkipMetaFunc(v *exactView) func(OffHeapEntryMeta) bool {
	if v == nil || !v.atAppStart || v.startSchedule.Len() == 0 || models.SessionCallsDeclared() {
		return nil
	}
	firstStartNano := v.startSchedule.Window(0).Start.UnixNano()
	if firstStartNano <= 0 {
		return nil
	}
	return func(meta OffHeapEntryMeta) bool {
		if meta.OrigLifetime != models.LifetimePerTest || meta.ProtocolPhase || meta.AppStartExempt {
			return false
		}
		if meta.ReqTsNano == 0 && meta.ResTsNano == 0 {
			return false
		}
		if meta.PlaceTsNano < firstStartNano {
			return false
		}
		if v.isReusableWorker(meta.Name) || v.isReusableWorkerRule(meta.Name) {
			return false
		}
		return true
	}
}

func (m *MockManager) rangeRecordedSetTracked(v *exactView, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool, callerSkipMeta func(integrations.RecordedSetEntryMeta) bool, skipped *atomic.Bool) (bool, error) {
	if m.closed.Load() || !diskListsKind(kind) {
		return false, nil
	}
	skipAtAppStart := func(mk *models.Mock) bool {
		return v != nil && mk != nil && !v.isReusableWorkerMock(mk) && v.isLaterPauseAtAppStart(mk)
	}
	filterDisk := v != nil && v.atAppStart && v.startSchedule.Len() > 0
	var appStartSkip func(OffHeapEntryMeta) bool
	if filterDisk {
		appStartSkip = m.appStartSkipMetaFunc(v)
	}
	var appStartSkipped atomic.Bool
	var skipMeta func(OffHeapEntryMeta) bool
	if appStartSkip != nil || callerSkipMeta != nil {
		skipMeta = func(meta OffHeapEntryMeta) bool {
			if appStartSkip != nil && appStartSkip(meta) {
				appStartSkipped.Store(true)
				return true
			}
			if callerSkipMeta != nil && callerSkipMeta(integrations.RecordedSetEntryMeta{
				Name:      meta.Name,
				ReqTsNano: meta.ReqTsNano,
				BgScope:   meta.BgScope,
			}) {
				return true
			}
			return false
		}
	}
	m.swapMu.RLock()
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.staged
	if requestsOnly && m.exact.ofKind.reqOnlyStaged != nil {
		src = m.exact.ofKind.reqOnlyStaged
	}
	filteredSrc := m.exact.ofKind.filteredStaged
	m.exact.ofKind.mu.Unlock()
	var staged []*models.Mock
	if src != nil || filteredSrc != nil {
		staged = m.stagedOfKind(kind)
	}
	m.swapMu.RUnlock()
	if src == nil && filteredSrc == nil {
		return false, nil
	}
	seen := map[string]bool{}
	for _, mk := range staged {
		seen[mk.Name] = true
		if skipAtAppStart(mk) {
			skipped.Store(true)
			continue
		}
		if callerSkipMeta != nil && mk != nil {
			var reqTsNano int64
			if !mk.Spec.ReqTimestampMock.IsZero() {
				reqTsNano = mk.Spec.ReqTimestampMock.UnixNano()
			}
			bgScope := mk.Spec.Metadata["scope"] == "startup" || mk.Spec.Metadata["scope"] == "worker"
			if callerSkipMeta(integrations.RecordedSetEntryMeta{
				Name:      mk.Name,
				ReqTsNano: reqTsNano,
				BgScope:   bgScope,
			}) {
				continue
			}
		}
		if !visit(mk.Name, func() (*models.Mock, error) { return mk, nil }) {
			return true, nil
		}
	}
	visitDisk := func(name string, load func() (*models.Mock, error)) bool {
		if seen[name] {
			return true
		}
		seen[name] = true
		wrappedLoad := load
		if !requestsOnly || filterDisk {
			wrappedLoad = func() (*models.Mock, error) {
				mk, lerr := load()
				if lerr == nil && mk != nil {
					if skipAtAppStart(mk) {
						skipped.Store(true)
						return nil, nil
					}
					if !requestsOnly {
						m.noteAppStartDiskVerified(mk)
					}
				}
				return mk, lerr
			}
		}
		return visit(name, wrappedLoad)
	}
	if filteredSrc != nil && skipMeta != nil {
		skippedAny, err := filteredSrc(kind, requestsOnly, skipMeta, visitDisk)
		if appStartSkipped.Load() || (callerSkipMeta == nil && skippedAny) {
			skipped.Store(true)
		}
		return err == nil, err
	}
	if src == nil {
		_, err := filteredSrc(kind, requestsOnly, nil, visitDisk)
		return err == nil, err
	}
	err := src(kind, visitDisk)
	return err == nil, err
}

// RangeAllRecordedSet implements integrations.AllRecordedSetRanger: visits
// EVERY recording of the complete staged test set across all kinds (both
// resident and on-disk mocks, each once by name), regardless of open test
// windows or consumed state. Returns whole=false whenever no complete-set
// source has been installed (e.g. an older proxy), the manager is closed, or
// the source returns a load error.
func (m *MockManager) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return m.rangeAllRecordedSet(visit, false)
}

// RangeAllRecordedSetRequestsOnly implements integrations.AllRecordedSetRequestsOnlyRanger.
func (m *MockManager) RangeAllRecordedSetRequestsOnly(self integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(m) {
		return integrations.RangeAllRecordedSet(self, visit)
	}
	return m.rangeAllRecordedSet(visit, true)
}

func (m *MockManager) rangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool) (bool, error) {
	if m.closed.Load() {
		return false, nil
	}
	m.swapMu.RLock()
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.allStaged
	if requestsOnly && m.exact.ofKind.allReqOnlyStaged != nil {
		src = m.exact.ofKind.allReqOnlyStaged
	}
	m.exact.ofKind.mu.Unlock()
	m.swapMu.RUnlock()
	if src == nil {
		return false, nil
	}
	err := src(visit)
	return err == nil, err
}

// PrebuiltOriginIndex implements integrations.PrebuiltOriginIndexProvider,
// returning the frozen set-wide origin index staged with the current set (if
// any). Returns PrebuiltOriginIndexIncomplete once closed, or
// PrebuiltOriginIndexAbsent when no pre-built index was staged.
func (m *MockManager) PrebuiltOriginIndex() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
	if m == nil || m.closed.Load() {
		return nil, integrations.PrebuiltOriginIndexIncomplete
	}
	m.swapMu.RLock()
	m.exact.ofKind.mu.Lock()
	src := m.exact.ofKind.originStaged
	m.exact.ofKind.mu.Unlock()
	m.swapMu.RUnlock()
	if src == nil {
		return nil, integrations.PrebuiltOriginIndexAbsent
	}
	return src()
}

// SetInboundOrigin atomically installs the frozen inbound origin index for the
// currently open test case (or marks the inbound request unread for fail-closed
// behavior). Passing ks == nil && !unread clears the inbound origin state.
func (m *MockManager) SetInboundOrigin(ks *dynamicval.KnownSet, unread bool) {
	if m == nil {
		return
	}
	if ks == nil && !unread {
		m.exact.origin.inbound.Store(nil)
		return
	}
	if ks != nil {
		ks.Freeze()
	}
	m.exact.origin.inbound.Store(&inboundOriginState{ks: ks, unread: unread})
}

// MergeInboundOrigin merges additional inbound origin values into the open
// test's inbound state (used by client tests that send multiple or streaming
// ingress requests during a single open test). An unread flag stays sticky
// until ClearInboundOrigin or SetInboundOrigin replaces it for the next test.
func (m *MockManager) MergeInboundOrigin(ks *dynamicval.KnownSet, unread bool) {
	if m == nil {
		return
	}
	if unread {
		m.exact.origin.inbound.Store(&inboundOriginState{ks: nil, unread: true})
		return
	}
	if ks == nil {
		return
	}
	for {
		prev := m.exact.origin.inbound.Load()
		if prev != nil && prev.unread {
			return
		}
		merged := dynamicval.NewKnownSet()
		if prev != nil && prev.ks != nil {
			merged.MergeOutsideFrom(prev.ks)
		}
		merged.MergeOutsideFrom(ks)
		merged.Freeze()
		if m.exact.origin.inbound.CompareAndSwap(prev, &inboundOriginState{ks: merged, unread: false}) {
			return
		}
	}
}

// ClearInboundOrigin clears the open test case's inbound origin state.
func (m *MockManager) ClearInboundOrigin() {
	if m == nil {
		return
	}
	m.exact.origin.inbound.Store(nil)
}

// InboundOrigin implements integrations.InboundOriginProvider.
func (m *MockManager) InboundOrigin() (*dynamicval.KnownSet, bool) {
	if m == nil || m.closed.Load() {
		return nil, true
	}
	st := m.exact.origin.inbound.Load()
	if st == nil {
		return nil, false
	}
	return st.ks, st.unread
}

// RecordedWindowSchedule implements integrations.RecordedWindowScheduleReader,
// returning the immutable recorded test-window schedule for the current set
// even when exact serving is active or no carry-over predicate is registered.
func (m *MockManager) RecordedWindowSchedule() *models.WindowSchedule {
	if m == nil || m.closed.Load() {
		return nil
	}
	if tw := m.testWindows.Load(); tw != nil {
		return tw
	}
	return m.recordedWindows.Load()
}

// SetAppClock installs the application's clock reader on m (nil clears it so
// callers fall back to host wall time).
func (m *MockManager) SetAppClock(f func(time.Time) (time.Time, bool)) {
	if m == nil {
		return
	}
	if f == nil {
		m.exact.origin.appClock.Store(nil)
		return
	}
	m.exact.origin.appClock.Store(&f)
}

// AppClockNow implements integrations.AppClockProvider.
func (m *MockManager) AppClockNow(real time.Time) (time.Time, bool) {
	if m == nil {
		return time.Time{}, false
	}
	fp := m.exact.origin.appClock.Load()
	if fp == nil || *fp == nil {
		return time.Time{}, false
	}
	return (*fp)(real)
}

// RangeRecordedSet is the manager's while the staging is still h's call's
// after the range: the set the call was marked in. Once it moved, nothing is
// visited and whole is false, so the call is never decided from the
// recordings of a set the replay staged after its mark.
func (h *heldScope) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	h.noteStartRead()
	return h.rangeRecordedSetIn(h.readView(), kind, visit, false)
}

func (h *heldScope) RangeRecordedSetForAppStart(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	h.noteStartRead()
	type seen struct {
		name string
		load func() (*models.Mock, error)
	}
	var all []seen
	var skipped atomic.Bool
	sourceOK, err := h.rangeRecordedSetTracked(h.readView(), kind, func(name string, load func() (*models.Mock, error)) bool {
		all = append(all, seen{name, load})
		return true
	}, false, nil, &skipped)
	if !sourceOK || h.moved() {
		return false, err
	}
	for _, s := range all {
		if !visit(s.name, s.load) {
			break
		}
	}
	return !h.moved(), nil
}

func (h *heldScope) IsAppStartHidden(mk *models.Mock) bool {
	if h == nil || h.MockManager == nil || mk == nil {
		return false
	}
	return h.isAppStartHiddenIn(h.readView(), mk)
}

func (h *heldScope) RangeRecordedSetRequestsOnly(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	return h.rangeRecordedSetIn(h.readView(), kind, visit, true)
}

func (h *heldScope) RangeRecordedSetFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return integrations.RangeRecordedSetRequestsOnly(self, kind, visit)
	}
	type seen struct {
		name string
		load func() (*models.Mock, error)
	}
	var all []seen
	var skipped atomic.Bool
	sourceOK, err := h.rangeRecordedSetTracked(h.readView(), kind, func(name string, load func() (*models.Mock, error)) bool {
		all = append(all, seen{name, load})
		return true
	}, true, skipMeta, &skipped)
	if !sourceOK || h.moved() {
		return false, err
	}
	for _, s := range all {
		if !visit(s.name, s.load) {
			break
		}
	}
	return !skipped.Load() && !h.moved(), nil
}

func (h *heldScope) RangeRecordedHTTPWordSkel(self integrations.MockMemDb, windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	if h.moved() {
		return false, nil
	}
	whole, err := h.rangeRecordedHTTPWordSkelIn(windowKeys, func(name, method, rawURL string, body []byte) bool {
		if h.moved() {
			return false
		}
		return visit(name, method, rawURL, body)
	})
	if !whole || h.moved() {
		return false, err
	}
	return true, nil
}

func (h *heldScope) RangeRecordedSetPinned(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return false, nil
	}
	type seen struct {
		name string
		load func() (*models.Mock, error)
	}
	var all []seen
	whole, err := h.rangeRecordedSetPinnedIn(kind, func(name string, load func() (*models.Mock, error)) bool {
		all = append(all, seen{name, load})
		return true
	})
	if !whole || h.moved() {
		return false, err
	}
	for _, s := range all {
		if !visit(s.name, s.load) {
			break
		}
	}
	return !h.moved(), nil
}

func (h *heldScope) rangeRecordedSetIn(v *exactView, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool) (bool, error) {
	type seen struct {
		name string
		load func() (*models.Mock, error)
	}
	var all []seen
	var skipped atomic.Bool
	sourceOK, err := h.rangeRecordedSetTracked(v, kind, func(name string, load func() (*models.Mock, error)) bool {
		all = append(all, seen{name, load})
		return true
	}, requestsOnly, nil, &skipped)
	// The manager tells no whole set whenever its source failed.
	if !sourceOK || h.moved() {
		return false, err
	}
	for _, s := range all {
		if !visit(s.name, s.load) {
			break
		}
	}
	return !skipped.Load() && !h.moved(), nil
}

// RangeAllRecordedSet forwards to MockManager while h's staging epoch has not
// moved; returns whole=false (fail-closed) once the staging moves.
func (h *heldScope) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return h.rangeAllRecordedSet(visit, false)
}

func (h *heldScope) RangeAllRecordedSetRequestsOnly(self integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(h) {
		return integrations.RangeAllRecordedSet(self, visit)
	}
	return h.rangeAllRecordedSet(visit, true)
}

func (h *heldScope) rangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool, requestsOnly bool) (bool, error) {
	if h.moved() {
		return false, nil
	}
	whole, err := h.MockManager.rangeAllRecordedSet(func(name string, load func() (*models.Mock, error)) bool {
		if h.moved() {
			return false
		}
		return visit(name, load)
	}, requestsOnly)
	if !whole || h.moved() {
		return false, err
	}
	return true, nil
}

// PrebuiltOriginIndex forwards to MockManager while h's staging epoch has not
// moved; returns PrebuiltOriginIndexIncomplete (fail-closed) once moved.
func (h *heldScope) PrebuiltOriginIndex() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
	if h == nil || h.MockManager == nil || h.moved() {
		return nil, integrations.PrebuiltOriginIndexIncomplete
	}
	snap, state := h.MockManager.PrebuiltOriginIndex()
	if h.moved() {
		return nil, integrations.PrebuiltOriginIndexIncomplete
	}
	return snap, state
}

// StagingEpoch returns h's pinned staging epoch while unchanged, 0 once
// MockManager is closed, ElsewhereGeneration when reading in an earlier view,
// or RestagedGeneration once the staging has moved.
func (h *heldScope) StagingEpoch() uint64 {
	if h == nil || h.MockManager == nil || h.closed.Load() {
		return 0
	}
	if h.moved() {
		return integrations.RestagedGeneration
	}
	if h.elsewhere() {
		return h.elsewhereGen()
	}
	return h.g.at.Epoch
}

// RecordedSetGen delegates to the underlying MockManager WITHOUT checking
// h.elsewhere(): a set-wide origin index built while the open test's view
// ended stays valid for the whole staged set. Returns 0 once closed and
// RestagedGeneration if the underlying staging actually moved.
func (h *heldScope) RecordedSetGen() uint64 {
	if h == nil || h.MockManager == nil || h.closed.Load() {
		return 0
	}
	if h.moved() {
		return integrations.RestagedGeneration
	}
	return h.MockManager.RecordedSetGen()
}

// RootMockMemDb exposes the underlying MockManager so cache invalidation
// callbacks never retain a per-call heldScope pointer.
func (h *heldScope) RootMockMemDb() integrations.MockMemDb {
	if h == nil {
		return nil
	}
	return h.MockManager
}

// InboundOrigin forwards to MockManager while h's staging has not moved,
// failing closed (unread=true) once moved.
func (h *heldScope) InboundOrigin() (*dynamicval.KnownSet, bool) {
	if h.moved() {
		return nil, true
	}
	return h.MockManager.InboundOrigin()
}

// RecordedWindowSchedule forwards to MockManager while h's staging has not
// moved.
func (h *heldScope) RecordedWindowSchedule() *models.WindowSchedule {
	if h == nil || h.moved() {
		return nil
	}
	return h.MockManager.RecordedWindowSchedule()
}

// AppClockNow forwards to MockManager.
func (h *heldScope) AppClockNow(real time.Time) (time.Time, bool) {
	return h.MockManager.AppClockNow(real)
}

// RootMockMemDb exposes the underlying store behind scopedMockDb.
func (s *scopedMockDb) RootMockMemDb() integrations.MockMemDb {
	if s == nil {
		return nil
	}
	return s.MockMemDb
}

// RangeRecordedSet forwards the wrapped store's: a recording of the set is
// what decides another's place in it, and the view's reads, not this, say
// what answers the worker's calls.
func (s *roundScope) RangeRecordedSetForAppStart(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	var skipped atomic.Bool
	return s.rangeRecordedSetTracked(s.activeReadView(), kind, visit, false, nil, &skipped)
}

func (s *roundScope) RangeRecordedSetFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return integrations.RangeRecordedSetRequestsOnly(self, kind, visit)
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	var skipped atomic.Bool
	sourceOK, err := s.rangeRecordedSetTracked(s.activeReadView(), kind, visit, true, skipMeta, &skipped)
	return sourceOK && !skipped.Load(), err
}

func (s *roundScope) RangeRecordedHTTPWordSkel(self integrations.MockMemDb, windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	if s == nil || s.MockManager == nil {
		return false, nil
	}
	return s.rangeRecordedHTTPWordSkelIn(windowKeys, visit)
}

func (s *roundScope) IsAppStartHidden(mk *models.Mock) bool {
	if s == nil || s.MockManager == nil || mk == nil {
		return false
	}
	return s.isAppStartHiddenIn(s.activeReadView(), mk)
}

func (s *scopedMockDb) RangeRecordedSet(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return integrations.RangeRecordedSet(s.MockMemDb, kind, visit)
}

func (s *scopedMockDb) RangeRecordedSetForAppStart(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	return integrations.RangeRecordedSetForAppStart(s.MockMemDb, kind, visit)
}

func (s *scopedMockDb) IsAppStartHidden(mk *models.Mock) bool {
	return integrations.IsAppStartHidden(s.MockMemDb, mk)
}

func (s *scopedMockDb) RangeRecordedSetRequestsOnly(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return integrations.RangeRecordedSet(self, kind, visit)
	}
	return integrations.RangeRecordedSetRequestsOnly(s.MockMemDb, kind, visit)
}

func (s *scopedMockDb) RangeRecordedSetFilteredRequestsOnly(self integrations.MockMemDb, kind models.Kind, skipMeta func(integrations.RecordedSetEntryMeta) bool, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return integrations.RangeRecordedSetRequestsOnly(self, kind, visit)
	}
	return integrations.RangeRecordedSetFilteredRequestsOnly(s.MockMemDb, kind, skipMeta, visit)
}

func (s *scopedMockDb) RangeRecordedHTTPWordSkel(self integrations.MockMemDb, windowKeys []string, visit func(name, method, rawURL string, body []byte) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	return integrations.RangeRecordedHTTPWordSkel(s.MockMemDb, windowKeys, visit)
}

func (s *scopedMockDb) RangeRecordedSetPinned(self integrations.MockMemDb, kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return false, nil
	}
	return integrations.RangeRecordedSetPinned(s.MockMemDb, kind, visit)
}

func (s *scopedMockDb) RangeAllRecordedSet(visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	return integrations.RangeAllRecordedSet(s.MockMemDb, visit)
}

func (s *scopedMockDb) RangeAllRecordedSetRequestsOnly(self integrations.MockMemDb, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if self != nil && self != integrations.MockMemDb(s) {
		return integrations.RangeAllRecordedSet(self, visit)
	}
	return integrations.RangeAllRecordedSetRequestsOnly(s.MockMemDb, visit)
}

func (s *scopedMockDb) PrebuiltOriginIndex() (*integrations.OriginIndexSnapshot, integrations.PrebuiltOriginIndexState) {
	if p, ok := s.MockMemDb.(integrations.PrebuiltOriginIndexProvider); ok {
		return p.PrebuiltOriginIndex()
	}
	return nil, integrations.PrebuiltOriginIndexAbsent
}

func (s *scopedMockDb) RecordedSetGen() uint64 {
	if gen, ok := integrations.RecordedSetGenOf(s.MockMemDb); ok {
		return gen
	}
	return 0
}

func (s *scopedMockDb) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return integrations.InboundOriginOf(s.MockMemDb)
}

func (s *scopedMockDb) RecordedWindowSchedule() *models.WindowSchedule {
	return integrations.RecordedWindowScheduleOf(s.MockMemDb)
}

func (s *scopedMockDb) AppClockNow(real time.Time) (time.Time, bool) {
	if p, ok := s.MockMemDb.(integrations.AppClockProvider); ok {
		return p.AppClockNow(real)
	}
	return time.Time{}, false
}

var (
	_ integrations.RecordedSetRanger            = (*MockManager)(nil)
	_ integrations.RecordedSetRanger            = (*heldScope)(nil)
	_ integrations.RecordedSetRanger            = (*scopedMockDb)(nil)
	_ integrations.RecordedSetAppStartRanger    = (*MockManager)(nil)
	_ integrations.RecordedSetAppStartRanger    = (*heldScope)(nil)
	_ integrations.RecordedSetAppStartRanger    = (*roundScope)(nil)
	_ integrations.RecordedSetAppStartRanger    = (*scopedMockDb)(nil)
	_ integrations.AppStartHiddenChecker        = (*MockManager)(nil)
	_ integrations.AppStartHiddenChecker        = (*heldScope)(nil)
	_ integrations.AppStartHiddenChecker        = (*roundScope)(nil)
	_ integrations.AppStartHiddenChecker        = (*scopedMockDb)(nil)
	_ integrations.AllRecordedSetRanger         = (*MockManager)(nil)
	_ integrations.AllRecordedSetRanger         = (*heldScope)(nil)
	_ integrations.AllRecordedSetRanger         = (*scopedMockDb)(nil)
	_ integrations.PrebuiltOriginIndexProvider  = (*MockManager)(nil)
	_ integrations.PrebuiltOriginIndexProvider  = (*heldScope)(nil)
	_ integrations.PrebuiltOriginIndexProvider  = (*scopedMockDb)(nil)
	_ integrations.StagingEpochReader           = (*MockManager)(nil)
	_ integrations.StagingEpochReader           = (*heldScope)(nil)
	_ integrations.StagingEpochReader           = (*scopedMockDb)(nil)
	_ integrations.RecordedSetGenReader         = (*MockManager)(nil)
	_ integrations.RecordedSetGenReader         = (*heldScope)(nil)
	_ integrations.RecordedSetGenReader         = (*scopedMockDb)(nil)
	_ integrations.InboundOriginProvider        = (*MockManager)(nil)
	_ integrations.InboundOriginProvider        = (*heldScope)(nil)
	_ integrations.InboundOriginProvider        = (*scopedMockDb)(nil)
	_ integrations.RecordedWindowScheduleReader = (*MockManager)(nil)
	_ integrations.RecordedWindowScheduleReader = (*heldScope)(nil)
	_ integrations.RecordedWindowScheduleReader = (*scopedMockDb)(nil)
	_ integrations.AppClockProvider             = (*MockManager)(nil)
	_ integrations.AppClockProvider             = (*heldScope)(nil)
	_ integrations.AppClockProvider             = (*scopedMockDb)(nil)
)
