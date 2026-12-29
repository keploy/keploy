package proxy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/starts"
	"go.keploy.io/server/v3/pkg/matcher/learn"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/pkg/variables"
)

// Per-PID (worker-keyed) mock scoping — "Design A".
//
// A test process (a worker) marks its current test through the scope API
// (POST /agent/scope/begin|end) so replay serves only that test's recorded
// mocks. Keying the filter by the worker's PID keeps two workers' begin/end
// calls from overwriting one shared filter, but it does NOT isolate tests that
// run at the same time: it narrows only the worker's own process tree. So a
// replay without the suite mark or an app-start mark refuses a begin with a pid
// (service/agent pidCannotScope); with them, a process no registered worker
// started (an app server the tests share) is served the one open test's
// mocks, or refused while more than one test is open (scopedFor,
// starts.Unattributed). At record such a process's calls, and every call of
// two tests open at once in one process, are charged by time (service/mock
// correlateScopes). Run scoped tests one at a time; a shared app server needs
// a begin without a pid, which narrows the global pool.
//
// A worker self-reports its PID in the scope call (ScopeReq.Pid — e.g. Node
// process.pid), which registers an allowlist of that test's mock names on the
// proxy (SetWorkerScope). A connection's origin PID (OutgoingOptions.SrcPid,
// from the eBPF redirect map) is resolved up its process tree once, when
// it opens; each read on it is then filtered by the allowlist of the nearest
// worker on that chain registered at that moment, so the connection follows
// its worker from test to test. Connections from unregistered process trees
// (and every connection when no worker has scoped) get the whole pool — so
// suite-level and single-worker sequential scoping behave exactly as before.
//
// Scope of the isolation: this filters VISIBILITY (which per-test mocks a call
// can see), over the one shared pool. Per-test mocks are per-test-named in
// mappings.yaml, so worker allowlists are disjoint in practice and consumption
// (DeleteFilteredMock) does not collide.
//
// The STARTUP tier is filtered too, and that is not obvious: it sounds like a
// shared bootstrap tier, but SetMocksWithWindow puts the whole per-test slice
// into it during BaseTime staging — and in `keploy mock replay`, the one mode
// where worker scoping exists, the pool is staged once at BaseTime and never
// re-partitioned, so the startup tier IS the whole pool. Leaving it unfiltered
// let a worker read, and DELETE, another worker's mocks. The file used to say
// startup passed through unfiltered while also filtering GetSessionMocks, which
// is defined as startup ∪ session — so the same mock was filtered through one
// accessor and leaked through the other. It assumes the agent and the workers share a PID namespace, which
// is the case for the normal `keploy mock <cmd>` wrap.

// scopedMockDb wraps the process-wide MockMemDb with a per-worker allowlist,
// narrowing the read views a scoped worker sees. Writers and consumers forward
// to the embedded db unchanged via interface embedding.
//
// The filter keeps a mock when it is in THIS worker's allowlist, OR when it
// belongs to no test at all (its name is absent from `universe`, the union of
// every test's mapped mock names). So a worker sees its own test's mocks plus
// genuinely-shared recordings (auth/handshake/bootstrap calls made outside any
// scope), but never another test's mocks. This is applied to BOTH the per-test
// and the session read tiers: `keploy mock record` classifies its captured
// calls into the session/config tier, so filtering only the per-test tier would
// leave every worker seeing the whole set (the isolation would be a no-op).
type scopedMockDb struct {
	integrations.MockMemDb
	// live: the view is resolved from the starts registry, per read, for pid.
	pid  uint32
	live bool
	// src (allow mode) makes the view follow its worker: every read resolves,
	// from the proxy's worker scopes as they are now, the nearest registered
	// worker the connection's process (chain) descends from, and that
	// worker's current test. A connection outlives a test — a keep-alive
	// client the worker reuses in its next test — so a view fixed when it
	// opened would serve the previous test's mocks. A wrap with neither live
	// nor src (a test seam for the forwarded capabilities) filters nothing.
	//
	// One request of a parser may read more than once (its per-test tier, its
	// session tier, a cursor peek); a test boundary landing between them can
	// mix two tests' views in that one request, as it would with any
	// boundary that lands mid-request.
	src   *Proxy
	chain []uint32 // the connection's process and its ancestors, nearest first
	born  uint64   // the proxy's scope sequence when this view was made (see Revision)
	// lastScope is the scope the latest cursor peek resolved; the commit after
	// it reuses it. A view serves one connection, whose requests are
	// sequential.
	lastScope string
	// ownElsewhereGen is this view's fixed non-kept outside-pool generation
	// (integrations.ElsewhereGeneration + seq*elsewhereStride), stamped once
	// per view so repeated reads of the same view see the same value while
	// distinct processes and parallel workers never collide. Stored as a plain
	// uint64 (accessed via sync/atomic helpers) so shallow copies of
	// scopedMockDb (e.g. HoldToRound) remain copy-safe and keep the view's gen.
	ownElsewhereGen uint64
}

var _ integrations.AbsentNamesMatcher = (*scopedMockDb)(nil)

// workerView is what a scoped call may see, resolved for one read.
type workerView struct {
	allow    map[string]struct{}
	universe map[string]struct{}
	scope    string // the worker's current scope ("" for none); keys stateful cursors
	// refused is why keploy refused the worker's open test at its begin
	// (Proxy.RefuseWorker): every read of the view is refused with it.
	refused string
	// kept is the per-scope ParserKeep store owned by this worker scope.
	kept   *scopedKeep
	hitPID uint32
	// version is the proxy's scope sequence at the latest change to anything
	// this view is made from: the scope of a worker on its chain, or the
	// mapped universe. It only grows, and never returns to an earlier value.
	version uint64
}

// current resolves this view for one read.
func (s *scopedMockDb) current() workerView {
	if s.src == nil {
		return workerView{}
	}
	return s.src.workerViewFor(s.chain)
}

// visibleIn is whether a view shows m: in its allowlist, or belonging to no
// test. Without a filter every non-nil mock is visible.
func visibleIn(v workerView, m *models.Mock) bool {
	if m == nil {
		return false
	}
	if v.allow == nil || v.universe == nil {
		return true
	}
	if _, mine := v.allow[m.Name]; mine {
		return true
	}
	_, mapped := v.universe[m.Name]
	return !mapped // shared / unmapped mock — visible to everyone
}

// keep returns the mocks visible to this worker: those in its allowlist plus any
// that belong to no test (absent from the universe of mapped names), less what
// its open test consumed (DeleteFilteredMock). With no test open to the worker
// it is the whole pool less what ended tests consumed (spent).
//
// That holds for the calls a scoped view serves. A call served the bare
// manager (scopedFor: a connection opened before any worker registered, or
// one with no pid) sees the whole pool, held and spent recordings included,
// and its consume deletes them from the store.
func (s *scopedMockDb) keep(mocks []*models.Mock, err error) ([]*models.Mock, error) {
	if err != nil || s.passThrough() {
		return mocks, err
	}
	if s.live {
		shown, err := byStart(s.pid, mocks)
		if err != nil {
			return nil, err
		}
		return without(shown, s.consumed(workerView{})), nil
	}
	v := s.current()
	if v.refused != "" {
		return nil, v.refusal()
	}
	gone := s.consumed(v)
	if v.allow == nil || v.universe == nil {
		return without(mocks, gone), nil
	}
	out := mocks[:0:0]
	for _, m := range mocks {
		if visibleIn(v, m) && (gone == nil || !gone(m.Name)) {
			out = append(out, m)
		}
	}
	return out, nil
}

// consumed returns whether this view, resolved as v for one read, hides a
// recording, by name, as consumed: one the test open to it consumed
// (DeleteFilteredMock) or, with no test open, one an ended test consumed
// (spent). nil when it hides none.
func (s *scopedMockDb) consumed(v workerView) func(name string) bool {
	switch {
	case s.live:
		return s.usedUpIn(starts.Default.Scope(s.pid))
	case s.src == nil:
		return nil
	case v.allow == nil || v.universe == nil:
		if sl, ok := s.MockMemDb.(spentLister); ok {
			return sl.spentNames()
		}
		return nil
	}
	return s.usedUpIn(v.scope)
}

// without returns mocks less those whose name drop reports, mocks itself when
// drop is nil.
func without(mocks []*models.Mock, drop func(name string) bool) []*models.Mock {
	if drop == nil {
		return mocks
	}
	out := mocks[:0:0]
	for _, m := range mocks {
		if m != nil && drop(m.Name) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// usedUpHolder is the store's record of the recordings a worker's test
// consumed (MockManager.holdUsedUp), and spentLister its record of what ended
// tests consumed (MockManager.Spend).
type usedUpHolder interface {
	holdUsedUp(key string, kind models.Kind) bool
	usedUpKeys() func(key string) bool
}

type spentLister interface {
	spentNames() func(name string) bool
}

// usedUpIn returns whether a recording, by name, was consumed in scope: nil
// when none was.
func (s *scopedMockDb) usedUpIn(scope string) func(name string) bool {
	if scope == "" {
		return nil
	}
	h, ok := s.MockMemDb.(usedUpHolder)
	if !ok {
		return nil
	}
	held := h.usedUpKeys()
	if held == nil {
		return nil
	}
	prefix := keptPrefix(scope)
	return func(name string) bool { return held(prefix + name) }
}

// DeleteFilteredMock consumes mock. A recording of the test open to this
// worker (its mapping names it) is held used up for the test instead of
// deleted from the store: no later read of the test shows it, and once the
// test ends it is spent (Proxy.noteRetained), so no call between tests is
// served it, while a run of the same test again (a retry, -count=2, a watch
// mode rerun), a new scope, is served it afresh, as a test begun without a
// worker pid is (MockManager.SetScopeMocks). Any other mock is consumed by
// the store. A call served the bare manager instead of a scoped view (see
// keep) deletes even a scoped test's recording, as before.
func (s *scopedMockDb) DeleteFilteredMock(mock models.Mock) bool {
	h, ok := s.MockMemDb.(usedUpHolder)
	if !ok || s.passThrough() {
		return s.MockMemDb.DeleteFilteredMock(mock)
	}
	scope, own := s.openScopeOwns(&mock)
	if !own {
		if !s.passThrough() && (s.live || s.src != nil) {
			outside, suiteScoped := s.outsideUnscopedStatus()
			mode, piiScope := s.piiRelaxScope(outside)
			if tr, ok := s.MockMemDb.(unscopedTracker); ok {
				if !tr.deleteFilteredMockTracked(mock, outside, suiteScoped, mode) {
					return false
				}
				if mode == relaxModeWorker {
					s.noteWorkerPIIRelaxedFor(piiScope, &mock, nil)
				}
				return true
			}
		}
		return s.MockMemDb.DeleteFilteredMock(mock)
	}
	if !h.holdUsedUp(keptPrefix(scope)+mock.Name, mock.Kind) {
		return false // consumed already, as a delete of a deleted mock
	}
	if tr, ok := s.MockMemDb.(unscopedTracker); ok {
		tr.markMockAsUsedTracked(mock, false, true, relaxModeWorker)
	} else {
		s.MockMemDb.MarkMockAsUsed(mock)
	}
	if !s.live || strings.HasPrefix(scope, "t") {
		s.noteWorkerPIIRelaxedFor(scope, &mock, nil)
	}
	if !s.live && s.src != nil {
		s.src.noteRetained(scope, s.MockMemDb, mock)
	}
	return true
}

// DeleteUnFilteredMock forwards session-tier deletes, recording unscopedSpent
// in scoped mock replay only when no worker test scope is open.
func (s *scopedMockDb) DeleteUnFilteredMock(mock models.Mock) bool {
	if !s.passThrough() && (s.live || s.src != nil) {
		outside, suiteScoped := s.outsideUnscopedStatus()
		mode, piiScope := s.piiRelaxScope(outside)
		if tr, ok := s.MockMemDb.(unscopedTracker); ok {
			if !tr.deleteUnFilteredMockTracked(mock, outside, suiteScoped, mode) {
				return false
			}
			if mode == relaxModeWorker {
				s.noteWorkerPIIRelaxedFor(piiScope, &mock, nil)
			}
			return true
		}
	}
	return s.MockMemDb.DeleteUnFilteredMock(mock)
}

// DeleteStartupMock forwards startup-tier deletes, recording unscopedSpent in
// scoped mock replay only when no worker test scope is open.
func (s *scopedMockDb) DeleteStartupMock(mock models.Mock) bool {
	if !s.passThrough() && (s.live || s.src != nil) {
		outside, suiteScoped := s.outsideUnscopedStatus()
		mode, piiScope := s.piiRelaxScope(outside)
		if tr, ok := s.MockMemDb.(unscopedTracker); ok {
			if !tr.deleteStartupMockTracked(mock, outside, suiteScoped, mode) {
				return false
			}
			if mode == relaxModeWorker {
				s.noteWorkerPIIRelaxedFor(piiScope, &mock, nil)
			}
			return true
		}
	}
	if ds, ok := s.MockMemDb.(interface{ DeleteStartupMock(models.Mock) bool }); ok {
		return ds.DeleteStartupMock(mock)
	}
	return false
}

// unscopedTracker lets scopedMockDb tell the wrapped MockManager whether a
// consume happens outside any open test scope of a scoped suite (so
// unscopedSpent tracks only genuine outside-of-test consumes, never a worker's
// own repeatable in-test mocks, while honoring MockManager.scopedSuite identically
// to outsideTestPoolUnscoped).
type unscopedTracker interface {
	deleteFilteredMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool
	deleteUnFilteredMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool
	deleteStartupMockTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool
	markMockAsUsedTracked(mock models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool
	updateUnFilteredMockTracked(old, new *models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) bool
	matchReadThroughTracked(live *models.Mock, outside, suiteScoped bool, mode unscopedRelaxMode) (*models.Mock, bool)
}

type workerPIIRelaxStore interface {
	exactMatchingBaseArmed() bool
	isPIIMaskedName(mk *models.Mock) bool
	recordWorkerDeliveredFakes(scope string, mocks ...*models.Mock)
	workerDeliveredFakesFor(scope string) *mocknoise.DeliveredFakes
}

// piiRelaxScope is the single funnel deciding PII-masked relaxation mode for
// scopedMockDb (both starts.Default live workers and SetWorkerScope allow-mode
// workers). It never returns relaxModeDefault, so a scoped worker can never
// flip manager-wide m.exact.piiMaskedServed and contaminate concurrent workers.
func (s *scopedMockDb) piiRelaxScope(outside bool) (unscopedRelaxMode, string) {
	if outside {
		return relaxModeOutside, ""
	}
	scope := s.scope()
	if scope == "" {
		return relaxModeOutside, ""
	}
	// In starts.Default live mode, only open test frames ("t<seq>") may relax;
	// guard against a TOCTOU race with starts.Default.End returning "w<pid>".
	if s.live && !strings.HasPrefix(scope, "t") {
		return relaxModeOutside, ""
	}
	return relaxModeWorker, scope
}

func (s *scopedMockDb) noteWorkerPIIRelaxedFor(scope string, mk, alt *models.Mock) {
	if scope == "" {
		return
	}
	st, ok := s.MockMemDb.(workerPIIRelaxStore)
	if !ok {
		return
	}
	if (mk != nil && st.isPIIMaskedName(mk)) || (alt != nil && st.isPIIMaskedName(alt)) {
		st.recordWorkerDeliveredFakes(scope, mk, alt)
	}
}

// outsideUnscopedStatus reports whether this scoped view is currently outside
// any open test scope and whether it belongs to a scoped suite.
func (s *scopedMockDb) outsideUnscopedStatus() (outside, suiteScoped bool) {
	if s.live {
		return starts.Default.OutsideTest(s.pid)
	}
	if s.src != nil {
		v := s.current()
		if v.refused != "" || v.scope != "" || v.allow != nil {
			return false, v.universe != nil
		}
		return true, v.universe != nil
	}
	return true, false
}

// openScopeOwns returns the scope of the test open to this worker and whether
// mock is that test's recording: its mapping names it.
func (s *scopedMockDb) openScopeOwns(mock *models.Mock) (string, bool) {
	switch {
	case s.live:
		scope := starts.Default.Scope(s.pid)
		owned, known := starts.Default.Owns(s.pid, mock.Name)
		return scope, scope != "" && known && owned
	case s.src != nil:
		v := s.current()
		if v.allow == nil || v.scope == "" {
			return "", false
		}
		_, mine := v.allow[mock.Name]
		return v.scope, mine
	}
	return "", false
}

// MarkMockAsUsed forwards a match that keeps the mock, and records a stateful
// dependency's per-test recording the worker's scope kept for its repeats,
// to be consumed when the scope ends (Proxy.noteRetained).
func (s *scopedMockDb) MarkMockAsUsed(mock models.Mock) bool {
	if !s.passThrough() && (s.live || s.src != nil) {
		outside, suiteScoped := s.outsideUnscopedStatus()
		mode, piiScope := s.piiRelaxScope(outside)
		if tr, ok := s.MockMemDb.(unscopedTracker); ok {
			if !tr.markMockAsUsedTracked(mock, outside, suiteScoped, mode) {
				return false
			}
			if mode == relaxModeWorker {
				s.noteWorkerPIIRelaxedFor(piiScope, &mock, nil)
			}
		} else if !s.MockMemDb.MarkMockAsUsed(mock) {
			return false
		}
	} else if !s.MockMemDb.MarkMockAsUsed(mock) {
		return false
	}
	if s.passThrough() {
		return true
	}
	if scope := s.scope(); scope != "" {
		if mm, ok := s.MockMemDb.(*MockManager); ok && mm != nil {
			mm.noteScopeUsed(keptPrefix(scope) + mock.Name)
		}
	}
	// Only the open test's own: a recording every test may be served stays
	// for the next.
	if s.src != nil && !s.live && retainsForRepeats(&mock) && s.OwnedByOpenTest(&mock) {
		s.src.noteRetained(s.current().scope, s.MockMemDb, mock)
	}
	return true
}

// UpdateUnFilteredMock forwards session-tier updates, tracking outside-of-test
// consumes in scoped mock replay only when no worker test scope is open.
func (s *scopedMockDb) UpdateUnFilteredMock(old *models.Mock, new *models.Mock) bool {
	if !s.passThrough() && (s.live || s.src != nil) {
		outside, suiteScoped := s.outsideUnscopedStatus()
		mode, piiScope := s.piiRelaxScope(outside)
		if tr, ok := s.MockMemDb.(unscopedTracker); ok {
			if !tr.updateUnFilteredMockTracked(old, new, outside, suiteScoped, mode) {
				return false
			}
			if mode == relaxModeWorker {
				s.noteWorkerPIIRelaxedFor(piiScope, new, old)
			}
			if scope := s.scope(); scope != "" {
				name := ""
				if new != nil && new.Name != "" {
					name = new.Name
				} else if old != nil {
					name = old.Name
				}
				if name != "" {
					if mm, ok := s.MockMemDb.(*MockManager); ok && mm != nil {
						mm.noteScopeUsed(keptPrefix(scope) + name)
					}
				}
			}
			return true
		}
	}
	return s.MockMemDb.UpdateUnFilteredMock(old, new)
}

// ExactServing forwards the store's exact serving
// (integrations.ExactServingReader). scopedFor hands a connection opened under
// exact serving the bare manager, but a view made before it began serves its
// connection for the connection's life, and under exact serving the parsers
// on it must see that MarkMockAsUsed's false for a named mock is a refusal.
func (s *scopedMockDb) ExactServing() bool { return integrations.ExactServing(s.MockMemDb) }

// ExactMatchingArmed forwards exact-matching status from the wrapped store.
// Serving a masked dependency answer never disables exact matching.
func (s *scopedMockDb) ExactMatchingArmed() bool {
	if !s.passThrough() && (s.live || s.src != nil) {
		if st, ok := s.MockMemDb.(workerPIIRelaxStore); ok {
			return st.exactMatchingBaseArmed()
		}
	}
	return integrations.ExactMatching(s.MockMemDb)
}

// ExactMatchingSuppressed always reports false: serving a masked dependency
// answer never disables exact request matching.
func (s *scopedMockDb) ExactMatchingSuppressed() bool {
	return false
}

// DeliveredPIIMaskedFakes implements integrations.DeliveredFakesReader,
// returning per-worker-scope delivered fake values when scoped so concurrent
// workers stay isolated, or forwarding the wrapped store when pass-through.
func (s *scopedMockDb) DeliveredPIIMaskedFakes() *mocknoise.DeliveredFakes {
	if s == nil {
		return nil
	}
	if !s.passThrough() && (s.live || s.src != nil) {
		st, ok := s.MockMemDb.(workerPIIRelaxStore)
		if !ok {
			return nil
		}
		outside, _ := s.outsideUnscopedStatus()
		if outside {
			return nil
		}
		if scope := s.scope(); scope != "" && (!s.live || strings.HasPrefix(scope, "t")) {
			return st.workerDeliveredFakesFor(scope)
		}
		return nil
	}
	return integrations.DeliveredPIIMaskedFakes(s.MockMemDb)
}

var _ integrations.DeliveredFakesReader = (*scopedMockDb)(nil)

// unscopedOutsidePoolReader is implemented by *MockManager, *roundScope (via
// promoted MockManager), and *heldScope so scopedMockDb.OutsideTestPool never
// drops suiteScoped when s.MockMemDb is wrapped by ServingFor or HoldToRound.
type unscopedOutsidePoolReader interface {
	outsideTestPoolUnscoped(kind models.Kind, suiteScoped bool) ([]*models.Mock, bool)
}

// unscopedOutsideTestChecker is the zero-allocation counterpart to
// unscopedOutsidePoolReader used by scopedMockDb.IsOutsideTest.
type unscopedOutsideTestChecker interface {
	isOutsideTestUnscoped(suiteScoped bool) bool
}

// IsOutsideTest implements integrations.IsOutsideTestReader, matching the ok
// result of scopedMockDb.OutsideTestPool without building or filtering the
// candidate pool (zero allocations on exact pass-through, allow-mode workers,
// registered live worker PIDs, and pid <= 1; unregistered live descendant PIDs
// walk /proc parent links without building the pool).
func (s *scopedMockDb) IsOutsideTest() bool {
	if s.passThrough() {
		return integrations.IsOutsideTest(s.MockMemDb)
	}
	outside, suiteScoped := s.outsideUnscopedStatus()
	if !outside {
		return false
	}
	if s.live || s.src != nil {
		if st, ok := s.MockMemDb.(workerPIIRelaxStore); ok {
			if !st.exactMatchingBaseArmed() {
				return false
			}
		} else if !s.ExactMatchingArmed() {
			return false
		}
	} else if !s.ExactMatchingArmed() {
		return false
	}
	if uc, okUC := s.MockMemDb.(unscopedOutsideTestChecker); okUC {
		return uc.isOutsideTestUnscoped(suiteScoped)
	}
	return integrations.IsOutsideTest(s.MockMemDb)
}

var _ integrations.IsOutsideTestReader = (*scopedMockDb)(nil)

// IsScopedSuite implements integrations.ScopedSuiteReader, reporting true for
// live or per-worker SDK-scoped views and otherwise delegating to MockMemDb.
func (s *scopedMockDb) IsScopedSuite() bool {
	return s.live || s.src != nil || integrations.IsScopedSuite(s.MockMemDb)
}

var _ integrations.ScopedSuiteReader = (*scopedMockDb)(nil)

// OutsideTestPool forwards the wrapped store's outside-of-test candidate pool
// and next-test ahead recordings (integrations.OutsideTestPoolReader), honoring
// per-worker and live-start scopes when ExactMatching is armed without an
// exact view.
func (s *scopedMockDb) OutsideTestPool(kind models.Kind) (pool, ahead []*models.Mock, ok bool) {
	if s.passThrough() {
		return integrations.OutsideTestPool(s.MockMemDb, kind)
	}
	outside, suiteScoped := s.outsideUnscopedStatus()
	if !outside {
		return nil, nil, false
	}
	if s.live || s.src != nil {
		if st, ok := s.MockMemDb.(workerPIIRelaxStore); ok {
			if !st.exactMatchingBaseArmed() {
				return nil, nil, false
			}
		} else if !s.ExactMatchingArmed() {
			return nil, nil, false
		}
	} else if !s.ExactMatchingArmed() {
		return nil, nil, false
	}
	if ur, okUR := s.MockMemDb.(unscopedOutsidePoolReader); okUR {
		raw, ok := ur.outsideTestPoolUnscoped(kind, suiteScoped)
		if !ok {
			return nil, nil, false
		}
		kept, err := s.keep(raw, nil)
		if err != nil {
			return nil, nil, false
		}
		return kept, nil, true
	}
	pool, ahead, ok = integrations.OutsideTestPool(s.MockMemDb, kind)
	if !ok {
		return nil, nil, false
	}
	kept, err := s.keep(pool, nil)
	if err != nil {
		return nil, nil, false
	}
	return kept, ahead, true
}

var _ integrations.OutsideTestPoolReader = (*scopedMockDb)(nil)

// RangeResidentOutsideStaged implements integrations.ResidentOutsideStagedRanger
// on scopedMockDb: in exact-serving passThrough mode forwards directly to
// s.MockMemDb (preserving any wrapped heldScope), and in unscoped per-worker
// or live-start mock replay enforces the worker's visibility boundary without
// filtering out already-used outside recordings.
func (s *scopedMockDb) RangeResidentOutsideStaged(kind models.Kind, visit func(*models.Mock) bool) {
	if visit == nil {
		return
	}
	if s.passThrough() {
		integrations.RangeResidentOutsideStaged(s.MockMemDb, kind, visit)
		return
	}
	outside, _ := s.outsideUnscopedStatus()
	if !outside {
		return
	}
	if s.live || s.src != nil {
		if st, ok := s.MockMemDb.(workerPIIRelaxStore); ok {
			if !st.exactMatchingBaseArmed() {
				return
			}
		} else if !s.ExactMatchingArmed() {
			return
		}
	} else if !s.ExactMatchingArmed() {
		return
	}
	if s.live {
		integrations.RangeResidentOutsideStaged(s.MockMemDb, kind, func(mk *models.Mock) bool {
			shown, err := byStart(s.pid, []*models.Mock{mk})
			if err != nil || len(shown) == 0 {
				return true
			}
			return visit(shown[0])
		})
		return
	}
	v := s.current()
	if v.refused != "" {
		return
	}
	integrations.RangeResidentOutsideStaged(s.MockMemDb, kind, func(mk *models.Mock) bool {
		if !visibleIn(v, mk) {
			return true
		}
		return visit(mk)
	})
}

var _ integrations.ResidentOutsideStagedRanger = (*scopedMockDb)(nil)

// OutsideTrailingPool forwards the wrapped store's ended-test trailing list
// (integrations.OutsideTrailingPoolReader), strictly separate from
// OutsideTestPool's pool and ahead slices.
func (s *scopedMockDb) OutsideTrailingPool(kind models.Kind) ([]*models.Mock, bool) {
	if s.passThrough() {
		return integrations.OutsideTrailingPool(s.MockMemDb, kind)
	}
	outside, _ := s.outsideUnscopedStatus()
	if !outside {
		return nil, false
	}
	trailing, ok := integrations.OutsideTrailingPool(s.MockMemDb, kind)
	if !ok {
		return nil, false
	}
	kept, err := s.keep(trailing, nil)
	if err != nil {
		return nil, false
	}
	return kept, true
}

var _ integrations.OutsideTrailingPoolReader = (*scopedMockDb)(nil)

func nextElsewhereGen() uint64 {
	return integrations.ElsewhereGeneration + elsewhereGens.Add(1)*elsewhereStride
}

func (s *scopedMockDb) elsewhereGen() uint64 {
	if g := atomic.LoadUint64(&s.ownElsewhereGen); g != 0 {
		return g
	}
	fresh := nextElsewhereGen()
	if atomic.CompareAndSwapUint64(&s.ownElsewhereGen, 0, fresh) {
		return fresh
	}
	return atomic.LoadUint64(&s.ownElsewhereGen)
}

// OutsidePoolRevision forwards the wrapped store's outside-of-test pool
// revision (integrations.OutsidePoolRevisionReader). When this view filters
// recordings per process (s.live) or per parallel worker (s.src != nil) rather
// than passing straight through under exact serving, it returns a fixed
// per-view non-kept generation (ElsewhereGeneration + seq*elsewhereStride) so
// repeated samples on one view match while distinct processes and parallel
// workers never share or collide on a store-keyed outside index.
func (s *scopedMockDb) OutsidePoolRevision(kind models.Kind) uint64 {
	if !s.passThrough() && (s.live || s.src != nil) {
		return s.elsewhereGen()
	}
	rev, _ := integrations.OutsidePoolRevision(s.MockMemDb, kind)
	return rev
}

var _ integrations.OutsidePoolRevisionReader = (*scopedMockDb)(nil)

func (s *scopedMockDb) OutsidePoolStructuralRevision(kind models.Kind) uint64 {
	if !s.passThrough() && (s.live || s.src != nil) {
		return s.elsewhereGen()
	}
	rev, _ := integrations.OutsidePoolStructuralRevision(s.MockMemDb, kind)
	return rev
}

var _ integrations.OutsidePoolStructuralRevisionReader = (*scopedMockDb)(nil)

func (s *scopedMockDb) StructuralStagingGeneration() uint64 {
	if !s.passThrough() && (s.live || s.src != nil) {
		return s.elsewhereGen()
	}
	if r, ok := s.MockMemDb.(integrations.StructuralStagingGenerationReader); ok {
		return r.StructuralStagingGeneration()
	}
	return s.StagingGeneration()
}

// Background, SpentBackground, PairingCandidates and ClaimPairing forward the
// store's background serving (integrations.ExactBackground, Pairing): a
// view made before exact serving began reads the bare manager's, nil and
// false from a store that has none.
func (s *scopedMockDb) Background(kind models.Kind) []*models.Mock {
	return integrations.Background(s.MockMemDb, kind)
}

func (s *scopedMockDb) SpentBackground(kind models.Kind) []*models.Mock {
	return integrations.SpentBackground(s.MockMemDb, kind)
}

// KindBackground and SpendByKind forward the store's by-kind background
// (integrations.ByKindBackground).
func (s *scopedMockDb) KindBackground(kind models.Kind) (unused, spent []*models.Mock) {
	return integrations.KindBackground(s.MockMemDb, kind)
}

func (s *scopedMockDb) SpendByKind(m *models.Mock) bool {
	return integrations.SpendByKind(s.MockMemDb, m)
}

var _ integrations.ByKindBackground = (*scopedMockDb)(nil)

func (s *scopedMockDb) PairingCandidates(kind models.Kind) []*models.Mock {
	return integrations.PairingCandidates(s.MockMemDb, kind)
}

func (s *scopedMockDb) ClaimPairing(m *models.Mock) bool {
	return integrations.ClaimPairing(s.MockMemDb, m)
}

// LearnElsewhereCandidates and LearnElsewhere forward the store's
// learning-only pairing (integrations.LearnElsewhere): nil and false from a
// store that has none.
func (s *scopedMockDb) LearnElsewhereCandidates(kind models.Kind, keys []string) []*models.Mock {
	return integrations.LearnElsewhereCandidates(s.MockMemDb, kind, keys)
}

func (s *scopedMockDb) LearnElsewhere(m *models.Mock, clocks map[string]models.ClockOffset) bool {
	return integrations.LearnElsewhereOnto(s.MockMemDb, m, clocks)
}

// LearnElsewhereCounted forwards integrations.LearnElsewhereCounter.
func (s *scopedMockDb) LearnElsewhereCounted(kind models.Kind, operation, outcome string) {
	integrations.CountLearnElsewhere(s.MockMemDb, kind, operation, outcome)
}

var (
	_ integrations.ExactBackground       = (*scopedMockDb)(nil)
	_ integrations.Pairing               = (*scopedMockDb)(nil)
	_ integrations.LearnElsewhere        = (*scopedMockDb)(nil)
	_ integrations.LearnElsewhereCounter = (*scopedMockDb)(nil)
)

// RoundSnapshot, WithinRound, ClaimPairingIn, SpendByKindIn and TakenLog
// forward the store's one read of exact serving's round
// (integrations.RoundReader). A view passes everything through to its
// store under exact serving (passThrough), the only time a round is read:
// a parser on a view made before exact serving began reads and takes as it
// does on the bare manager. A store that reads no round answers none.
func (s *scopedMockDb) RoundSnapshot(q integrations.RoundQuery) (integrations.RoundSnapshot, bool) {
	return integrations.SnapshotRound(s.MockMemDb, q)
}

// RoundMeta forwards the store's O(1) round metadata read
// (integrations.ExactRoundReader).
func (s *scopedMockDb) RoundMeta(tracker *learn.Tracker) (integrations.RoundMeta, bool) {
	return integrations.ReadRoundMeta(s.MockMemDb, tracker)
}

// AwaitRoundMove forwards the store's wait for its round to move
// (integrations.RoundWaiter); false, at once, from a store that has none.
func (s *scopedMockDb) AwaitRoundMove(ctx context.Context, at integrations.RoundAt) (bool, error) {
	return integrations.AwaitRoundMove(ctx, s.MockMemDb, at)
}

func (s *scopedMockDb) WithinRound(at integrations.RoundAt) integrations.RoundScope {
	return integrations.WithinRound(s.MockMemDb, at)
}

func (s *scopedMockDb) ClaimPairingIn(m *models.Mock, at integrations.RoundAt) (bool, bool, string) {
	return integrations.ClaimPairingIn(s.MockMemDb, m, at)
}

func (s *scopedMockDb) SpendByKindIn(m *models.Mock, at integrations.RoundAt) (bool, bool, string) {
	return integrations.SpendByKindIn(s.MockMemDb, m, at)
}

func (s *scopedMockDb) TakenLog(epoch uint64, from, to int) []integrations.Take {
	if r, ok := s.MockMemDb.(integrations.RoundReader); ok {
		return r.TakenLog(epoch, from, to)
	}
	return nil
}

var (
	_ integrations.RoundReader      = (*scopedMockDb)(nil)
	_ integrations.RoundWaiter      = (*scopedMockDb)(nil)
	_ integrations.ExactRoundReader = (*scopedMockDb)(nil)
)

// MarkCallRound forwards the store's (integrations.StagedFinder): the zero
// CallRound from a store that names no recording made elsewhere.
func (s *scopedMockDb) MarkCallRound() integrations.CallRound {
	return integrations.MarkCallRound(s.MockMemDb)
}

// FindStagedNotOwned forwards the store's lookup of a staged mock the open
// test does not own (integrations.StagedFinder), "" from a store that has
// none: under exact serving a Generic miss on a view made before it began is
// diagnosed as one on the bare manager is.
func (s *scopedMockDb) FindStagedNotOwned(kind models.Kind, call integrations.CallRound, match func(*models.Mock) bool) (string, bool) {
	if f, ok := s.MockMemDb.(integrations.StagedFinder); ok {
		return f.FindStagedNotOwned(kind, call, match)
	}
	return "", false
}

// FindStagedNotOwnedByKeys forwards the store's
// (integrations.StagedKeyFinder), or, from one that has none, its
// FindStagedNotOwned.
func (s *scopedMockDb) FindStagedNotOwnedByKeys(kind models.Kind, call integrations.CallRound, keys []string, match func(*models.Mock) bool) (string, bool) {
	if f, ok := s.MockMemDb.(integrations.StagedKeyFinder); ok {
		return f.FindStagedNotOwnedByKeys(kind, call, keys, match)
	}
	return s.FindStagedNotOwned(kind, call, match)
}

var _ integrations.StagedKeyFinder = (*scopedMockDb)(nil)

// HasStagedGenericPerTestDigest forwards the optional fast pre-filter for
// staged per-test Generic mocks (integrations.StagedGenericPerTestDigestChecker).
func (s *scopedMockDb) HasStagedGenericPerTestDigest(call integrations.CallRound, digest [32]byte) (bool, bool, bool) {
	if c, ok := s.MockMemDb.(integrations.StagedGenericPerTestDigestChecker); ok {
		return c.HasStagedGenericPerTestDigest(call, digest)
	}
	return false, false, false
}

var _ integrations.StagedGenericPerTestDigestChecker = (*scopedMockDb)(nil)

// FindOutsideOwnExact forwards the store's lookup of an exact counterpart
// outside the open test's own recordings (integrations.OutsideOwnExactFinder).
func (s *scopedMockDb) FindOutsideOwnExact(kind models.Kind, call integrations.CallRound, match func(*models.Mock) bool) (string, bool) {
	return integrations.FindOutsideOwnExact(s.MockMemDb, kind, call, match)
}

var _ integrations.OutsideOwnExactFinder = (*scopedMockDb)(nil)

// StagedOwnerBegun forwards the store's (integrations.BegunOwnerReader);
// false from a store that cannot tell.
func (s *scopedMockDb) StagedOwnerBegun(name string) bool {
	if b, ok := s.MockMemDb.(integrations.BegunOwnerReader); ok {
		return b.StagedOwnerBegun(name)
	}
	return false
}

var _ integrations.BegunOwnerReader = (*scopedMockDb)(nil)

// ServingFor implements integrations.ServeTeller: this view over the store's
// ServingFor(f), so a parser on a connection whose view was made before exact
// serving began (scopedFor keeps it for the connection's life) tells the
// learn step whose request it serves, as on the bare manager, and its
// consumes stay filtered by this worker's view. s itself from a store that
// does not tell: its serves are the one request aloft's. The copy is for one
// call's consumes (ServeTeller): a cursor peek resolved on it is not kept.
func (s *scopedMockDb) ServingFor(f *learn.Flight) integrations.MockMemDb {
	t, ok := s.MockMemDb.(integrations.ServeTeller)
	if !ok {
		return s
	}
	c := *s
	c.MockMemDb = t.ServingFor(f)
	return &c
}

var _ integrations.ServeTeller = (*scopedMockDb)(nil)

// HoldToRound implements integrations.RoundHolder: this view over the store
// held to call, so a parser on a connection whose view was made before exact
// serving began reads and consumes only while the staging is still its
// call's, as on the bare manager, filtered by this worker's view. s itself,
// never restaged, for a call of no round; over a store that marked the call
// but cannot hold it, this view over the fail-closed store, which reads
// nothing and tells why (Unheld). The copy is one call's (RoundHolder), as
// ServingFor's is.
func (s *scopedMockDb) HoldToRound(call integrations.CallRound) (integrations.MockMemDb, func() bool) {
	inner, restaged := integrations.HoldToRound(s.MockMemDb, call)
	if inner == s.MockMemDb {
		return s, restaged
	}
	c := *s
	c.MockMemDb = inner
	return &c, restaged
}

// DiagnoseInCallView implements integrations.CallViewDiagnoser: this view
// over the store DiagnoseInCallView returned for it.
func (s *scopedMockDb) DiagnoseInCallView() integrations.MockMemDb {
	c := *s
	c.MockMemDb = integrations.DiagnoseInCallView(s.MockMemDb)
	return &c
}

// HideBackgroundWhen implements integrations.BackgroundHider: this view over
// the store HideBackgroundWhen returned for it, a held store being one
// call's, as HoldToRound's copy is. Under exact serving scopedFor wraps no
// new connection, but scopedFor decides once per connection: one opened
// before exact serving began keeps this view, and its calls must keep the
// held store's decision too, or the background would answer a call one more
// than the test recorded on that connection.
func (s *scopedMockDb) HideBackgroundWhen(owns func() bool) integrations.MockMemDb {
	h, ok := s.MockMemDb.(integrations.BackgroundHider)
	if !ok {
		return s
	}
	inner := h.HideBackgroundWhen(owns)
	if inner == s.MockMemDb {
		return s
	}
	c := *s
	c.MockMemDb = inner
	return &c
}

// HideBackgroundForCall implements integrations.CallBackgroundHider: forwards
// the read-vs-write repeat-background rule through scopedMockDb.
func (s *scopedMockDb) HideBackgroundForCall(isWrite bool, owns func() bool) integrations.MockMemDb {
	if ch, ok := s.MockMemDb.(integrations.CallBackgroundHider); ok {
		inner := ch.HideBackgroundForCall(isWrite, owns)
		if inner == s.MockMemDb {
			return s
		}
		c := *s
		c.MockMemDb = inner
		return &c
	}
	if !isWrite {
		return s
	}
	return s.HideBackgroundWhen(owns)
}

var _ integrations.CallBackgroundHider = (*scopedMockDb)(nil)

// HidesBackground implements integrations.BackgroundHider: the held store's.
func (s *scopedMockDb) HidesBackground() bool {
	return integrations.OwnRepeat(s.MockMemDb)
}

// RefusesAnswer implements integrations.BackgroundHider: the held store's.
func (s *scopedMockDb) RefusesAnswer(mk *models.Mock) bool {
	return integrations.RefusesAnswer(s.MockMemDb, mk)
}

var _ integrations.BackgroundHider = (*scopedMockDb)(nil)

// InBackground implements integrations.BackgroundMember: the store's.
func (s *scopedMockDb) InBackground(name string) bool {
	return integrations.InBackground(s.MockMemDb, name)
}

var _ integrations.BackgroundMember = (*scopedMockDb)(nil)

// InBackgroundPool implements integrations.BackgroundPoolMember: the store's.
func (s *scopedMockDb) InBackgroundPool(name string) bool {
	return integrations.InBackgroundPool(s.MockMemDb, name)
}

var _ integrations.BackgroundPoolMember = (*scopedMockDb)(nil)

// OwnsStartup forwards the store's integrations.StartupOwner answer.
func (s *scopedMockDb) OwnsStartup(call integrations.CallRound, name string) bool {
	return integrations.OwnsStartup(s.MockMemDb, call, name)
}

var _ integrations.StartupOwner = (*scopedMockDb)(nil)

// Unheld implements integrations.UnheldTeller: the store's, so a view over
// the fail-closed store HoldToRound made says why its call read nothing.
func (s *scopedMockDb) Unheld() string { return integrations.UnheldWhy(s.MockMemDb) }

var (
	_ integrations.RoundHolder               = (*scopedMockDb)(nil)
	_ integrations.UnheldTeller              = (*scopedMockDb)(nil)
	_ integrations.TestOwner                 = (*scopedMockDb)(nil)
	_ integrations.AbsentPropagatedMatcher   = (*scopedMockDb)(nil)
	_ integrations.AbsentVerdictMatcher      = (*scopedMockDb)(nil)
	_ integrations.AbsentNamesMatcher        = (*scopedMockDb)(nil)
	_ integrations.Pass1AbsentTolerator      = (*scopedMockDb)(nil)
	_ integrations.HeaderPreferencePairStore = (*scopedMockDb)(nil)
)

// AbsentOK forwards integrations.AbsentPropagatedMatcher through scopedMockDb.
func (s *scopedMockDb) AbsentOK(m *models.Mock) func(key, recVal string) bool {
	if ap, ok := s.MockMemDb.(integrations.AbsentPropagatedMatcher); ok {
		return ap.AbsentOK(m)
	}
	return nil
}

// RecordServedAbsentExcused forwards integrations.AbsentPropagatedMatcher
// through scopedMockDb.
func (s *scopedMockDb) RecordServedAbsentExcused(m *models.Mock, keys []string) {
	if ap, ok := s.MockMemDb.(integrations.AbsentPropagatedMatcher); ok {
		ap.RecordServedAbsentExcused(m, keys)
	}
}

// AbsentVerdict forwards integrations.AbsentVerdictMatcher through scopedMockDb.
func (s *scopedMockDb) AbsentVerdict(mk *models.Mock) func(key, recVal string) integrations.AbsentHeaderVerdict {
	return integrations.AbsentVerdictFor(s.MockMemDb, mk)
}

// HasAbsentNames forwards integrations.AbsentNamesMatcher through scopedMockDb.
func (s *scopedMockDb) HasAbsentNames() bool {
	if am, ok := s.MockMemDb.(integrations.AbsentNamesMatcher); ok {
		return am.HasAbsentNames()
	}
	return false
}

// AbsentNameOK forwards integrations.AbsentNamesMatcher through scopedMockDb.
func (s *scopedMockDb) AbsentNameOK(key string) bool {
	if fn := integrations.AbsentNamesFor(s.MockMemDb); fn != nil {
		return fn(key)
	}
	return false
}

// RecordExcusedAbsentHeaderNames forwards integrations.AbsentNamesMatcher
// through scopedMockDb.
func (s *scopedMockDb) RecordExcusedAbsentHeaderNames(mk *models.Mock, excusals []models.ExcusedAbsentHeader) {
	integrations.RecordExcusedAbsentHeaderNames(s.MockMemDb, mk, excusals)
}

// RecordUncertainAnswer forwards integrations.UncertainAnswerRecorder through
// scopedMockDb.
func (s *scopedMockDb) RecordUncertainAnswer(notice models.UncertainAnswerNotice) {
	integrations.RecordUncertainAnswer(s.MockMemDb, notice)
}

// RecordUncertainAnswerWithRefTimes forwards
// integrations.UncertainAnswerRecorderWithRefTimes through scopedMockDb.
func (s *scopedMockDb) RecordUncertainAnswerWithRefTimes(notice models.UncertainAnswerNotice, refTimes []time.Time) {
	integrations.RecordUncertainAnswerWithRefTimes(s.MockMemDb, notice, refTimes)
}

var (
	_ integrations.UncertainAnswerRecorder             = (*scopedMockDb)(nil)
	_ integrations.UncertainAnswerRecorderWithRefTimes = (*scopedMockDb)(nil)
)

// TolerateAbsentHeaderKeys forwards integrations.Pass1AbsentTolerator through
// scopedMockDb.
func (s *scopedMockDb) TolerateAbsentHeaderKeys() bool {
	return integrations.TolerateAbsentHeaderKeysFor(s.MockMemDb)
}

// IsExplicitWorkerOrStartup forwards integrations.Pass1AbsentTolerator through
// scopedMockDb.
func (s *scopedMockDb) IsExplicitWorkerOrStartup(name string) bool {
	return integrations.IsExplicitWorkerOrStartupFor(s.MockMemDb, name)
}

// HeaderPreferencePairs forwards integrations.HeaderPreferencePairStore through
// scopedMockDb so default-mode wrapped connections share the MockManager's
// set-scoped pairing table and reset cleanly on ResetForReplaySession.
func (s *scopedMockDb) HeaderPreferencePairs() *models.HeaderPreferencePairs {
	return integrations.HeaderPreferencePairsFor(s.MockMemDb)
}

// passThrough reports whether this view passes every read and consume
// straight to the store it wraps: while the store serves each test exactly
// its own mocks (exact serving, the proven switch), it alone decides what
// every read shows and whether a consume may answer. A view made before
// exact serving began, which serves its connection for the connection's
// life, then narrows nothing by its worker's or start's scope, holds no
// consumed recording of its own, keys no cursor or kept recording by its
// scope, and hands each consume's answer, a refusal included, to the
// parser, as the bare manager scopedFor hands a connection opened under
// exact serving does. That holds while an agent serves one test process and
// one open test at a time, as it does under the switch (scope_proven); once
// workers run tests in parallel under it, the scoped cursors and kept
// recordings this bypasses are needed again.
func (s *scopedMockDb) passThrough() bool { return s.ExactServing() }

// ConsumedTestMocks forwards the store's answered test mocks
// (integrations.ExactConsumedReader), none when it keeps none, so a parser on
// a view made before exact serving began still tells a call its test made once
// more than it recorded from one it never recorded.
func (s *scopedMockDb) ConsumedTestMocks() []*models.Mock {
	if er, ok := s.MockMemDb.(integrations.ExactConsumedReader); ok {
		return er.ConsumedTestMocks()
	}
	return nil
}

// ConsumedTestMocksSince forwards integrations.ExactConsumedSinceReader when
// the underlying store implements it.
func (s *scopedMockDb) ConsumedTestMocksSince(from int) (uint64, int, []*models.Mock, bool) {
	if sr, ok := s.MockMemDb.(integrations.ExactConsumedSinceReader); ok {
		return sr.ConsumedTestMocksSince(from)
	}
	return 0, 0, nil, false
}

// AnswerRepeatRead forwards the store's answer to a call one more than the
// open test recorded (integrations.RepeatReadAnswerer), none when it has
// none.
func (s *scopedMockDb) AnswerRepeatRead(matched []*models.Mock) (integrations.RepeatReadAnswer, bool) {
	return integrations.AnswerRepeatRead(s.MockMemDb, matched)
}

// CallViewMoved forwards the held store's answer (integrations.CallViewTeller)
// with its answered test mocks (ConsumedTestMocks): false over a store that
// tells none.
func (s *scopedMockDb) CallViewMoved() bool { return integrations.CallViewMoved(s.MockMemDb) }

// CallViewGoneWhy forwards the held store's answer
// (integrations.CallViewGoneTeller).
func (s *scopedMockDb) CallViewGoneWhy() string { return integrations.CallViewGoneWhy(s.MockMemDb) }

var (
	_ integrations.CallViewTeller     = (*scopedMockDb)(nil)
	_ integrations.CallViewGoneTeller = (*scopedMockDb)(nil)
)

// SkippedReadsAnswered forwards the store's skipped tests' reads that
// answered in the open test's window (integrations.ExactSkippedReadsReader),
// none when it keeps none.
func (s *scopedMockDb) SkippedReadsAnswered() []*models.Mock {
	if sr, ok := s.MockMemDb.(integrations.ExactSkippedReadsReader); ok {
		return sr.SkippedReadsAnswered()
	}
	return nil
}

// ServedInOpenTest forwards the store's stamp of its open test and account of
// what it was served (integrations.ExactServedReader), 0 and none when it
// keeps none, so a learn step on a scoped view reads the store's account as
// it would the bare manager's.
func (s *scopedMockDb) ServedInOpenTest() (uint64, []*models.Mock) {
	if er, ok := s.MockMemDb.(integrations.ExactServedReader); ok {
		return er.ServedInOpenTest()
	}
	return 0, nil
}

// FindAnsweredEarlier forwards the store's lookup of a recording that
// answered an identical call earlier in the set (integrations.AnsweredFinder).
func (s *scopedMockDb) FindAnsweredEarlier(kind models.Kind, keys []string, match func(*models.Mock) bool) (integrations.AnsweredCall, bool) {
	if f, ok := s.MockMemDb.(integrations.AnsweredFinder); ok {
		return f.FindAnsweredEarlier(kind, keys, match)
	}
	return integrations.AnsweredCall{}, false
}

// AnsweredRedacting forwards the store's answered recordings that hold a
// pattern (integrations.AnsweredRedactingReader).
func (s *scopedMockDb) AnsweredRedacting(kind models.Kind) ([]*models.Mock, bool) {
	return integrations.AnsweredRedacting(s.MockMemDb, kind)
}

// HasUnservedRecording forwards the store's check of an unserved recording
// (integrations.UnservedRecordingFinder), whatever this view's allowlist
// shows: the set holds the recording a parser's hold waits for, and each
// window change re-reads it through the view. Over a store without the check
// it finds none, so the parser holds no call.
func (s *scopedMockDb) HasUnservedRecording(kind models.Kind, match func(*models.Mock) bool) (bool, error) {
	if f, ok := s.MockMemDb.(integrations.UnservedRecordingFinder); ok {
		return f.HasUnservedRecording(kind, match)
	}
	return false, nil
}

var (
	_ integrations.AnsweredRedactingReader       = (*scopedMockDb)(nil)
	_ integrations.AnsweredFinder                = (*scopedMockDb)(nil)
	_ integrations.UnservedRecordingFinder       = (*scopedMockDb)(nil)
	_ integrations.ExactServingReader            = (*scopedMockDb)(nil)
	_ integrations.ExactMatchingReader           = (*scopedMockDb)(nil)
	_ integrations.ExactMatchingSuppressedReader = (*scopedMockDb)(nil)
	_ integrations.ExactConsumedReader           = (*scopedMockDb)(nil)
	_ integrations.ExactServedReader             = (*scopedMockDb)(nil)
)

// ClaimantOf and ExactTakenCandidates forward what the store's open test's view says of the recordings it shares
// with the tests recorded beside it (integrations.ExactConcurrentReader),
// nothing from a store that says none: a parser's learn step on a view made
// before exact serving began reads them as it does on the bare manager.
func (s *scopedMockDb) ClaimantOf(name string) (string, bool) {
	if cr, ok := s.MockMemDb.(integrations.ExactConcurrentReader); ok {
		return cr.ClaimantOf(name)
	}
	return "", false
}

func (s *scopedMockDb) ExactTakenCandidates(kind models.Kind) []*models.Mock {
	if cr, ok := s.MockMemDb.(integrations.ExactConcurrentReader); ok {
		return cr.ExactTakenCandidates(kind)
	}
	return nil
}

var _ integrations.ExactConcurrentReader = (*scopedMockDb)(nil)

// StagedMocks forwards the store's staged mocks (integrations.StagedReader),
// none when it keeps none: the learn step's earlier places are the
// recording's, whatever this view's allowlist shows.
func (s *scopedMockDb) StagedMocks() []*models.Mock {
	if sr, ok := s.MockMemDb.(integrations.StagedReader); ok {
		return sr.StagedMocks()
	}
	return nil
}

var _ integrations.StagedReader = (*scopedMockDb)(nil)

// RangeStagedRecordings forwards the store's staged recordings
// (integrations.StagedRecordingReader), whatever this view's allowlist
// shows: a call that is exactly one the view does not offer is that
// recording's. Over a store that keeps no such reader it visits the store's
// staged mocks (StagedMocks) of kind, the trees' alone.
func (s *scopedMockDb) RangeStagedRecordings(kind models.Kind, keys []string, visit func(*models.Mock) bool) error {
	if r, ok := s.MockMemDb.(integrations.StagedRecordingReader); ok {
		return r.RangeStagedRecordings(kind, keys, visit)
	}
	for _, mk := range s.StagedMocks() {
		if mk != nil && mk.Kind == kind && !visit(mk) {
			return nil
		}
	}
	return nil
}

var _ integrations.StagedRecordingReader = (*scopedMockDb)(nil)

// RangeRecordedBefore forwards the store's recordings before t, or at its
// own instant (integrations.RecordedBeforeReader), whatever this view's allowlist shows:
// the learn step's earlier places are the recording's. Over a store that
// keeps no such reader it is an error, not what the view holds: the view
// cannot visit every recording made before t, and a caller that took what it
// holds for all of them would miss the ones kept on disk.
func (s *scopedMockDb) RangeRecordedBefore(t time.Time, visit func(*models.Mock) bool) error {
	if rb, ok := s.MockMemDb.(integrations.RecordedBeforeReader); ok {
		return rb.RangeRecordedBefore(t, visit)
	}
	return errNoRecordedBefore
}

// RecordingsReadable forwards the store's readable epoch (integrations.SetFollower);
// 0, no epoch, over a store that keeps none.
func (s *scopedMockDb) RecordingsReadable() uint64 {
	if f, ok := s.MockMemDb.(integrations.SetFollower); ok {
		return f.RecordingsReadable()
	}
	return 0
}

// TestCycle forwards the store's count of tests opened again
// (integrations.SetFollower).
func (s *scopedMockDb) TestCycle() uint64 {
	if f, ok := s.MockMemDb.(integrations.SetFollower); ok {
		return f.TestCycle()
	}
	return 0
}

// ExcuseRecording forwards to the store (integrations.SetFollower).
func (s *scopedMockDb) ExcuseRecording(name string) {
	if f, ok := s.MockMemDb.(integrations.SetFollower); ok {
		f.ExcuseRecording(name)
	}
}

var _ integrations.SetFollower = (*scopedMockDb)(nil)

// errNoRecordedBefore is a scoped view's answer over a store that cannot read
// every recording made before an instant.
var errNoRecordedBefore = errors.New("the mock store cannot read every recording made before an instant")

var _ integrations.RecordedBeforeReader = (*scopedMockDb)(nil)

// OwnedByTest implements integrations.TestOwnership: a mock is the open
// test's own when its worker's current allowlist (the test's mapping) names
// it.
func (s *scopedMockDb) OwnedByTest(m *models.Mock) (owned, known bool) {
	if s.live || m == nil {
		return false, false
	}
	v := s.current()
	if v.allow == nil {
		return false, false
	}
	_, owned = v.allow[m.Name]
	return owned, true
}

func (s *scopedMockDb) GetFilteredMocks() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetFilteredMocks())
}

func (s *scopedMockDb) GetFilteredMocksInWindow() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetFilteredMocksInWindow())
}

func (s *scopedMockDb) GetPerTestMocksInWindow() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetPerTestMocksInWindow())
}

// RangePerTestMocksInWindow forwards the per-test walk of the wrapped store
// through the same name filter as GetPerTestMocksInWindow. A store without
// the walk, or a live view (which orders the read by start), is read whole.
func (s *scopedMockDb) RangePerTestMocksInWindow(fn func(*models.Mock) bool) error {
	r, ok := s.MockMemDb.(integrations.PerTestRanger)
	if ok && s.passThrough() {
		return r.RangePerTestMocksInWindow(fn)
	}
	if !ok || s.live {
		all, err := s.GetPerTestMocksInWindow()
		if err != nil {
			return err
		}
		for _, mk := range all {
			if !fn(mk) {
				break
			}
		}
		return nil
	}
	v := s.current()
	if v.refused != "" {
		return v.refusal()
	}
	gone := s.consumed(v)
	return r.RangePerTestMocksInWindow(func(mk *models.Mock) bool {
		return !visibleIn(v, mk) || (gone != nil && gone(mk.Name)) || fn(mk)
	})
}

func (s *scopedMockDb) BaseMockDb() integrations.MockMemDb { return s.MockMemDb }

// LoadWindowMockByName implements integrations.WindowMockByNameLoader so O(1)
// name hydration honors s's worker scope and nested heldScope / MockManager
// exact-view visibility filters.
func (s *scopedMockDb) LoadWindowMockByName(kind models.Kind, name string) (*models.Mock, error) {
	if s == nil {
		return nil, nil
	}
	mk, supported, err := integrations.LoadWindowMockByName(s.MockMemDb, kind, name)
	if err != nil || !supported || mk == nil {
		return nil, err
	}
	kept, _ := s.keep([]*models.Mock{mk}, nil)
	if len(kept) == 0 {
		return nil, nil
	}
	return kept[0], nil
}

var _ integrations.WindowMockByNameLoader = (*scopedMockDb)(nil)

// FilterWindowChunk implements integrations.WindowChunkFilter so transient
// giant-cohort chunks streamed off-heap honor s's worker scope and any nested
// heldScope / MockManager exact view filters identically to GetUnFilteredMocks.
func (s *scopedMockDb) FilterWindowChunk(chunk []*models.Mock) []*models.Mock {
	out, _ := s.keep(chunk, nil)
	if f, ok := s.MockMemDb.(integrations.WindowChunkFilter); ok {
		out = f.FilterWindowChunk(out)
	}
	return out
}

func (s *scopedMockDb) GetSessionMocks() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetSessionMocks())
}

// GetSessionMocksInWindow forwards the window index of the wrapped store through
// the same name filter as GetSessionMocks; both filters are per mock, so their
// order does not matter. A store without the index is walked.
func (s *scopedMockDb) GetSessionMocksInWindow(start, end time.Time) ([]*models.Mock, error) {
	if r, ok := s.MockMemDb.(integrations.SessionWindowReader); ok {
		return s.keep(r.GetSessionMocksInWindow(start, end))
	}
	all, err := s.GetSessionMocks()
	if err != nil {
		return nil, err
	}
	out := make([]*models.Mock, 0, len(all))
	for _, mk := range all {
		if mk != nil && recordedIn(mk, start, end) {
			out = append(out, mk)
		}
	}
	return out, nil
}

// RangeSessionMocksWithKey forwards the key index of the wrapped store through
// the same name filter as GetSessionMocks. A store without the index is
// walked, which costs each lookup a whole GetSessionMocks snapshot; the agent
// always wraps the mock manager, which has it.
func (s *scopedMockDb) RangeSessionMocksWithKey(ix *integrations.MockIndex, key string, fn func(*models.Mock) bool) error {
	if r, ok := s.MockMemDb.(integrations.SessionKeyReader); ok {
		if s.passThrough() {
			return r.RangeSessionMocksWithKey(ix, key, fn)
		}
		v := s.current()
		if v.refused != "" {
			return v.refusal()
		}
		gone := s.consumed(v)
		shown := func(mk *models.Mock) bool { return visibleIn(v, mk) }
		if s.live {
			var err error
			if shown, err = startShown(s.pid); err != nil {
				return err
			}
		}
		return r.RangeSessionMocksWithKey(ix, key, func(mk *models.Mock) bool {
			return !shown(mk) || (gone != nil && gone(mk.Name)) || fn(mk)
		})
	}
	all, err := s.GetSessionMocks()
	if err != nil {
		return err
	}
	for _, mk := range all {
		if mk != nil && slices.Contains(ix.Keys(mk), key) && !fn(mk) {
			break
		}
	}
	return nil
}

func (s *scopedMockDb) GetUnFilteredMocks() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetUnFilteredMocks())
}

func (s *scopedMockDb) GetSessionScopedMocks() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetSessionScopedMocks())
}

// The wrapper embeds the integrations.MockMemDb INTERFACE, so only that
// interface's method set is promoted. Everything a parser reaches for by type
// assertion — the revision counters and the by-kind readers — lives on
// *MockManager and is silently erased by the wrap, turning every kind-aware
// parser into its legacy branch for scoped workers only. Redis says so in its
// own fallback ("there is no legacy startup accessor"), and in `keploy mock
// replay` — the only mode where scoping exists — the startup tier is the whole
// pool, so that branch reads nothing.
//
// Forward them explicitly. The by-kind readers go through keep() for the same
// reason the plain ones do.
//
// The revision counters tell a parser that caches what it read (an index of
// the pool) when to read again. A view that follows its worker changes what it
// shows when the worker begins or ends a test, with no change to the pool, so
// its revisions add the view's version: the proxy's scope sequence at the
// latest change to this view (workerView.version). Both only grow, so the sum
// does; only this connection's parsers re-read, since another worker's test
// does not change this view's version; and a view that returns to showing
// what it showed before (between two tests) still reports a new revision.
//
// A view starts at the sequence value it took when it was made, above
// anything an earlier view reported: a parser that keys its cache on the
// store's address must not take a new view at a recycled address for the old
// one.

func (s *scopedMockDb) Revision() uint64 {
	var rev uint64
	if r, ok := s.MockMemDb.(interface{ Revision() uint64 }); ok {
		rev = r.Revision()
	}
	return rev + s.viewVersion()
}

func (s *scopedMockDb) RevisionByKind(kind models.Kind) uint64 {
	var rev uint64
	if r, ok := s.MockMemDb.(interface {
		RevisionByKind(models.Kind) uint64
	}); ok {
		rev = r.RevisionByKind(kind)
	}
	return rev + s.viewVersion()
}

// StagingGeneration and StagingGenerationByKind are the store's
// (integrations.StagingGenerations) plus the view's version, as Revision is:
// a worker beginning or ending a test changes what this view shows.
func (s *scopedMockDb) StagingGeneration() uint64 {
	var gen uint64
	if g, ok := s.MockMemDb.(integrations.StagingGenerations); ok {
		gen = g.StagingGeneration()
	} else if r, ok := s.MockMemDb.(interface{ Revision() uint64 }); ok {
		gen = r.Revision()
	}
	return gen + s.viewVersion()
}

func (s *scopedMockDb) StagingGenerationByKind(kind models.Kind) uint64 {
	var gen uint64
	if g, ok := s.MockMemDb.(integrations.StagingGenerations); ok {
		gen = g.StagingGenerationByKind(kind)
	} else if r, ok := s.MockMemDb.(interface {
		RevisionByKind(models.Kind) uint64
	}); ok {
		gen = r.RevisionByKind(kind)
	}
	return gen + s.viewVersion()
}

// MockSpent is the store's while this view passes through to it (exact
// serving) or when no worker scope is open (outside-of-test pool in scoped
// mock replay). Inside a worker's open test, a consumed recording moves the
// store's revisions and staging generations (holdUsedUp, Spend), so MockSpent
// reports false there.
func (s *scopedMockDb) MockSpent(name string) bool {
	if !s.passThrough() {
		if h, ok := s.MockMemDb.(interface{ hasAnyUnscopedSpent() bool }); ok && !h.hasAnyUnscopedSpent() {
			return false
		}
		outside, _ := s.outsideUnscopedStatus()
		if !outside {
			return false
		}
	}
	g, ok := s.MockMemDb.(integrations.StagingGenerations)
	return ok && g.MockSpent(name)
}

var _ integrations.StagingGenerations = (*scopedMockDb)(nil)

func (s *scopedMockDb) viewVersion() uint64 {
	if s.src == nil {
		return 0
	}
	return max(s.born, s.current().version)
}

// A scoped call's stateful cursors are its scope's own: two workers reading
// the same request never advance each other, and a worker's next test (or a
// re-run of one) starts its sequences from the first recording instead of
// where the previous test left off. Dropping these on the wrap silently turned
// stateful replay off for every scoped worker: repeated requests replayed
// their first recording forever.
//
// The scope is the one this view's visibility uses, resolved on every read as
// visibility is — per peek, and the commit that follows it on this connection
// reuses it, so a test boundary landing between the two cannot advance another
// scope's cursor.
func (s *scopedMockDb) MockCursorIndex(key string, n int) int {
	c, ok := s.MockMemDb.(integrations.MockCursor)
	if !ok {
		return -1
	}
	s.resolveCursorScope()
	return c.MockCursorIndex(s.cursorKey(key), n)
}

func (s *scopedMockDb) AdvanceMockCursor(key string, servedIdx, n int) {
	if c, ok := s.MockMemDb.(integrations.MockCursor); ok {
		c.AdvanceMockCursor(s.cursorKey(key), servedIdx, n)
	}
}

// SequenceView implements integrations.SequenceViewer: under exact serving,
// where this view passes through (passThrough: its scope is the store's
// view), the store's sequence view, so a parser on a view made before exact
// serving began walks the view in force with its window, its peek and commit
// through one view; else none, and the parser keeps this view's own cursor
// (MockCursorIndex), its scope's.
func (s *scopedMockDb) SequenceView() (integrations.SequenceView, bool) {
	if !s.passThrough() {
		return integrations.SequenceView{}, false
	}
	return integrations.SequenceViewOf(s.MockMemDb)
}

// TrackerAhead implements integrations.TrackerAheadTeller, forwarding from the
// underlying store when this view passes through.
func (s *scopedMockDb) TrackerAhead() bool {
	if !s.passThrough() {
		return false
	}
	if t, ok := s.MockMemDb.(integrations.TrackerAheadTeller); ok {
		return t.TrackerAhead()
	}
	return false
}

// OutsideTestView implements integrations.OutsideTestViewer, forwarding the
// frozen call-start decision from the wrapped store when this view passes
// through.
func (s *scopedMockDb) OutsideTestView() (bool, bool) {
	if !s.passThrough() {
		return false, false
	}
	if v, ok := s.MockMemDb.(integrations.OutsideTestViewer); ok {
		return v.OutsideTestView()
	}
	return false, false
}

var (
	_ integrations.SequenceViewer     = (*scopedMockDb)(nil)
	_ integrations.TrackerAheadTeller = (*scopedMockDb)(nil)
	_ integrations.OutsideTestViewer  = (*scopedMockDb)(nil)
)

// resolveCursorScope resolves, for a peek, the scope its cursor key is in
// (cursorKey), which the commit after it reuses.
func (s *scopedMockDb) resolveCursorScope() {
	switch {
	case s.passThrough():
		s.lastScope = ""
	case s.live:
		s.lastScope = starts.Default.Scope(s.pid)
	default:
		s.lastScope = s.current().scope
	}
}

// BackgroundCursor forwards the store's background cursor under the background rules
// (integrations.BackgroundCursor), its keys in this view's scope as every
// other cursor key of it is (cursorKey): false from a store that has none.
func (s *scopedMockDb) BackgroundCursor() (integrations.MockCursor, bool) {
	inner, ok := integrations.BackgroundCursorOf(s.MockMemDb)
	if !ok {
		return nil, false
	}
	return scopedBackgroundCursor{s: s, inner: inner}, true
}

// StartupCutoff forwards the store's first-recorded-test cutoff through the
// scoped view.
func (s *scopedMockDb) StartupCutoff() time.Time {
	return integrations.StartupCutoffOf(s.MockMemDb)
}

// scopedBackgroundCursor is the store's background cursor through a scoped
// view (scopedMockDb.BackgroundCursor).
type scopedBackgroundCursor struct {
	s     *scopedMockDb
	inner integrations.MockCursor
}

func (c scopedBackgroundCursor) MockCursorIndex(key string, n int) int {
	c.s.resolveCursorScope()
	return c.inner.MockCursorIndex(c.s.cursorKey(key), n)
}

func (c scopedBackgroundCursor) AdvanceMockCursor(key string, servedIdx, n int) {
	c.inner.AdvanceMockCursor(c.s.cursorKey(key), servedIdx, n)
}

var _ integrations.BackgroundCursor = (*scopedMockDb)(nil)

// InTestWindow forwards integrations.TestWindows.
func (s *scopedMockDb) InTestWindow(t time.Time) bool {
	if w, ok := s.MockMemDb.(integrations.TestWindows); ok {
		return w.InTestWindow(t)
	}
	return false
}

// InRecordedTestWindow forwards integrations.TestWindows.
func (s *scopedMockDb) InRecordedTestWindow(t time.Time) (bool, bool) {
	if w, ok := s.MockMemDb.(integrations.TestWindows); ok {
		return w.InRecordedTestWindow(t)
	}
	return false, false
}

// InPool forwards integrations.PoolMembership: whose a mock is by the
// replay's scope table is the store's, whatever view a worker reads.
func (s *scopedMockDb) InPool(m *models.Mock) (bool, bool) {
	return integrations.InPool(s.MockMemDb, m)
}

// TrailOf forwards integrations.TrailedTests: the test a recording trails
// by the replay's scope table is the store's, whatever view a worker reads.
func (s *scopedMockDb) TrailOf(mock string) learn.Trail {
	return integrations.TrailOf(s.MockMemDb, mock)
}

var _ integrations.TrailedTests = (*scopedMockDb)(nil)

// SourcesOf forwards integrations.DeclaredSourcesOf: the sources rules
// declared give a recording's fields by the replay's scope table are the
// store's, whatever view a worker reads.
func (s *scopedMockDb) SourcesOf(mock string) []models.DeclaredSource {
	return integrations.SourcesOf(s.MockMemDb, mock)
}

var _ integrations.DeclaredSourcesOf = (*scopedMockDb)(nil)

// DeclaresSources forwards integrations.SourcesDeclarer: whether the
// replay's scope table declares sources is the store's, whatever view a
// worker reads; a store that cannot tell declares them.
func (s *scopedMockDb) DeclaresSources() bool {
	return integrations.DeclaresSources(s.MockMemDb)
}

var _ integrations.SourcesDeclarer = (*scopedMockDb)(nil)

// TimeForm forwards integrations.TimeFormReader: whether the replay turned
// the time default on is the store's, whatever view a worker reads.
func (s *scopedMockDb) TimeForm() bool {
	return integrations.TimeFormOf(s.MockMemDb)
}

var _ integrations.TimeFormReader = (*scopedMockDb)(nil)

// RecordedWindowIndex forwards integrations.RecordedWindowIndex.
func (s *scopedMockDb) RecordedWindowIndex(t time.Time) (int, bool) {
	if w, ok := s.MockMemDb.(integrations.RecordedWindowIndex); ok {
		return w.RecordedWindowIndex(t)
	}
	return -1, false
}

// OwnerTestWindow forwards integrations.WindowOwnership.
func (s *scopedMockDb) OwnerTestWindow(t time.Time) (models.TestWindow, bool, bool) {
	if w, ok := s.MockMemDb.(integrations.WindowOwnership); ok {
		return w.OwnerTestWindow(t)
	}
	return models.TestWindow{}, false, false
}

// OwnerTestWindowSpan forwards integrations.WindowOwnership.
func (s *scopedMockDb) OwnerTestWindowSpan(start, end time.Time) (models.TestWindow, bool) {
	if w, ok := s.MockMemDb.(integrations.WindowOwnership); ok {
		return w.OwnerTestWindowSpan(start, end)
	}
	return models.TestWindow{}, false
}

// EdgeOwnerWindow forwards integrations.WindowOwnership.
func (s *scopedMockDb) EdgeOwnerWindow(m *models.Mock) (models.TestWindow, bool) {
	if w, ok := s.MockMemDb.(integrations.WindowOwnership); ok {
		return w.EdgeOwnerWindow(m)
	}
	return models.TestWindow{}, false
}

// TallyOwnership forwards integrations.OwnershipTally.
func (s *scopedMockDb) TallyOwnership(e integrations.OwnershipEvent) {
	if w, ok := s.MockMemDb.(integrations.OwnershipTally); ok {
		w.TallyOwnership(e)
	}
}

// RecordWindowAlternatives forwards integrations.WindowReclaim.
func (s *scopedMockDb) RecordWindowAlternatives(consumed *models.Mock, winStart, winEnd time.Time, alts []*models.Mock) {
	if w, ok := s.MockMemDb.(integrations.WindowReclaim); ok {
		w.RecordWindowAlternatives(consumed, winStart, winEnd, alts)
	}
}

// ReclaimableInWindow forwards integrations.WindowReclaim.
func (s *scopedMockDb) ReclaimableInWindow(winStart, winEnd time.Time) []*models.Mock {
	if w, ok := s.MockMemDb.(integrations.WindowReclaim); ok {
		return w.ReclaimableInWindow(winStart, winEnd)
	}
	return nil
}

// CommitWindowReclaim forwards integrations.WindowReclaim.
func (s *scopedMockDb) CommitWindowReclaim(reclaimed *models.Mock, winStart, winEnd time.Time) (*models.Mock, bool) {
	if w, ok := s.MockMemDb.(integrations.WindowReclaim); ok {
		return w.CommitWindowReclaim(reclaimed, winStart, winEnd)
	}
	return nil, false
}

var (
	_ integrations.RecordedWindowIndex = (*MockManager)(nil)
	_ integrations.RecordedWindowIndex = (*scopedMockDb)(nil)
	_ integrations.WindowOwnership     = (*MockManager)(nil)
	_ integrations.WindowOwnership     = (*scopedMockDb)(nil)
	_ integrations.WindowReclaim       = (*MockManager)(nil)
	_ integrations.WindowReclaim       = (*scopedMockDb)(nil)
	_ integrations.OwnershipTally      = (*scopedMockDb)(nil)
)

// SameRecordedTestWindow forwards integrations.TestWindows.
func (s *scopedMockDb) SameRecordedTestWindow(a, b time.Time) (bool, bool) {
	if w, ok := s.MockMemDb.(integrations.TestWindows); ok {
		return w.SameRecordedTestWindow(a, b)
	}
	return false, false
}

// StatementCatalog forwards the staged set's statement catalog: describe-only,
// the same for every view (it serves no test's answer).
func (s *scopedMockDb) StatementCatalog(kind models.Kind) []*models.Mock {
	if c, ok := s.MockMemDb.(integrations.StatementCatalog); ok {
		return c.StatementCatalog(kind)
	}
	return nil
}

// Variables forwards the replay's variable table. Under the proven switch one
// test is open at a time in an agent, so every view shares the one table.
func (s *scopedMockDb) Variables() *variables.Table {
	if v, ok := s.MockMemDb.(integrations.VariableStore); ok {
		return v.Variables()
	}
	return nil
}

func (s *scopedMockDb) cursorKey(key string) string {
	if s.lastScope == "" {
		return key
	}
	return s.lastScope + "\x00" + key
}

// BackgroundRecordings is the set's background recordings whatever this
// view's allowlist (integrations.BackgroundRecordingReader): they are read,
// never served.
func (s *scopedMockDb) BackgroundRecordings(kind models.Kind) []models.BackgroundRecording {
	return integrations.BackgroundRecordingsOf(s.MockMemDb, kind)
}

// BackgroundRecordingsIn is the background recordings of the set call was
// marked in (integrations.RoundBackgroundReader), whatever this view's
// allowlist.
func (s *scopedMockDb) BackgroundRecordingsIn(call integrations.CallRound, kind models.Kind) []models.BackgroundRecording {
	return integrations.BackgroundRecordingsAt(s.MockMemDb, call, kind)
}

var _ integrations.RoundBackgroundReader = (*scopedMockDb)(nil)

// StreamBackgroundRecordingsForKeysIn forwards bounded keyed off-heap
// background streaming for the set call was marked in
// (integrations.RoundKeyedBackgroundReader).
func (s *scopedMockDb) StreamBackgroundRecordingsForKeysIn(ctx context.Context, call integrations.CallRound, kind models.Kind, keys []string, chunkSize int, visit func([]models.BackgroundRecording) bool) {
	integrations.StreamBackgroundRecordingsForKeysAt(ctx, s.MockMemDb, call, kind, keys, chunkSize, visit)
}

var _ integrations.RoundKeyedBackgroundReader = (*scopedMockDb)(nil)

// BoundValuesIn is the bound values of the set call was marked in
// (integrations.RoundBoundReader): the store's, as Variables and TrailOf.
func (s *scopedMockDb) BoundValuesIn(call integrations.CallRound) integrations.BoundValues {
	return integrations.BoundValuesAt(s.MockMemDb, call)
}

var _ integrations.RoundBoundReader = (*scopedMockDb)(nil)

// RecordedWindows, WindowChanged and StagingEpoch carry no mock data, so they
// pass straight through.
func (s *scopedMockDb) RecordedWindows() *models.WindowSchedule {
	if r, ok := s.MockMemDb.(integrations.RecordedWindowsReader); ok {
		return r.RecordedWindows()
	}
	return nil
}

// WindowChanged of a manager without the signal returns nil, a channel that
// never fires — the same "no signal" a consumer sees when the assertion fails.
func (s *scopedMockDb) WindowChanged() <-chan struct{} {
	if p, ok := s.MockMemDb.(integrations.WindowPacer); ok {
		return p.WindowChanged()
	}
	return nil
}

// RunPlace and RunPlaceChanged carry no mock data either. A wrapped store
// without the facet reports the set's end and a channel that never fires: a
// parser holds nothing over it, as over a store with no facet at all.
func (s *scopedMockDb) RunPlace() models.RunPlace {
	if p, ok := s.MockMemDb.(integrations.RunPlacer); ok {
		return p.RunPlace()
	}
	return models.RunPlace{SetEnd: true}
}

func (s *scopedMockDb) RunPlaceChanged() <-chan struct{} {
	if p, ok := s.MockMemDb.(integrations.RunPlacer); ok {
		return p.RunPlaceChanged()
	}
	return nil
}

// IdleUntilRunPlaceChanges over a wrapped store without the facet marks
// nothing: its place is the set's end, so no parser waits on it.
func (s *scopedMockDb) IdleUntilRunPlaceChanges(changed <-chan struct{}, mark func() (release func())) (func(), bool) {
	if p, ok := s.MockMemDb.(integrations.RunPlacer); ok {
		return p.IdleUntilRunPlaceChanges(changed, mark)
	}
	return func() {}, false
}

// OpenTestRecordings is the wrapped store's: a parser reads it for the
// recordings a call could have been answered with in its test, so more of
// them only makes it hold less. ClaimHold of a wrapped store without the
// facet claims nothing: no parser holds over it.
func (s *scopedMockDb) OpenTestRecordings() []*models.Mock {
	if p, ok := s.MockMemDb.(integrations.RunPlacer); ok {
		return p.OpenTestRecordings()
	}
	return nil
}

func (s *scopedMockDb) ClaimHold(name string) bool {
	if p, ok := s.MockMemDb.(integrations.RunPlacer); ok {
		return p.ClaimHold(name)
	}
	return false
}

// The carry-over tier is a read tier like the others, so it goes through keep().
func (s *scopedMockDb) GetCarryOverMocks() ([]*models.Mock, error) {
	if r, ok := s.MockMemDb.(integrations.CarryOverReader); ok {
		return s.keep(r.GetCarryOverMocks())
	}
	return nil, nil
}

func (s *scopedMockDb) GetCarryOverMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if r, ok := s.MockMemDb.(integrations.CarryOverReader); ok {
		return s.keep(r.GetCarryOverMocksByKind(kind))
	}
	return nil, nil
}

// AtSetEnd hands on the wrapped store's SetEndFiler: a scoped connection's
// misses are filed where its store's are, so the store's set's end read is
// its own. Over a test worker's manager, or a store without the facet, it is
// !ok, as theirs is.
func (s *scopedMockDb) AtSetEnd(kind models.Kind, file func(ctx context.Context)) (cancel func(), ok bool) {
	if f, ok := s.MockMemDb.(integrations.SetEndFiler); ok {
		return f.AtSetEnd(kind, file)
	}
	return func() {}, false
}

func (s *scopedMockDb) StagingEpoch() uint64 {
	if p, ok := s.MockMemDb.(integrations.WindowPacer); ok {
		return p.StagingEpoch()
	}
	if r, ok := s.MockMemDb.(integrations.StagingEpochReader); ok {
		return r.StagingEpoch()
	}
	return 0
}

// WindowRewinds carries no mock data either. A wrapped store without the facet
// counts none, with its window start.
func (s *scopedMockDb) WindowRewinds() (uint64, time.Time) {
	if r, ok := s.MockMemDb.(integrations.WindowRewindCounter); ok {
		return r.WindowRewinds()
	}
	start, _ := s.CurrentTestWindow()
	return 0, start
}

// GetPerTestMocksWithRewinds is the wrapped store's, through the same name
// filter as GetPerTestMocksInWindow. A wrapped store without the facet counts
// none, and its start and tier are read apart.
func (s *scopedMockDb) GetPerTestMocksWithRewinds() ([]*models.Mock, uint64, time.Time, error) {
	if r, ok := s.MockMemDb.(integrations.WindowRewindCounter); ok {
		mocks, rewinds, start, err := r.GetPerTestMocksWithRewinds()
		mocks, err = s.keep(mocks, err)
		return mocks, rewinds, start, err
	}
	_, start := s.WindowRewinds()
	mocks, err := s.GetPerTestMocksInWindow()
	return mocks, 0, start, err
}

// ClaimOnce delegates to the underlying store so distinct per-connection
// wrappers over one MockManager share its once-per-staging claim set.
func (s *scopedMockDb) ClaimOnce(key string) bool {
	return s.MockMemDb.ClaimOnce(key)
}

// ClaimStartupWireLog forwards integrations.StartupServeTracker to the
// underlying MockManager so scoped connections share its once-per-(staging
// epoch, name) startup wire logging.
func (s *scopedMockDb) ClaimStartupWireLog(name string) (string, bool) {
	if st, ok := s.MockMemDb.(integrations.StartupServeTracker); ok {
		return st.ClaimStartupWireLog(name)
	}
	return "", false
}

// LogStartupWireServed forwards integrations.StartupServeTracker to the
// underlying MockManager.
func (s *scopedMockDb) LogStartupWireServed(name, kind, phase string, writtenBytes int64, wireDigest string, complete bool) {
	if st, ok := s.MockMemDb.(integrations.StartupServeTracker); ok {
		st.LogStartupWireServed(name, kind, phase, writtenBytes, wireDigest, complete)
	}
}

// WantStartupWireDigest forwards integrations.StartupWireDigestOpt to the
// underlying MockManager so scoped connections skip SHA-256 wire hashing when
// DEBUG logging is off or name is already sealed in this epoch.
func (s *scopedMockDb) WantStartupWireDigest(name string) bool {
	if opt, ok := s.MockMemDb.(integrations.StartupWireDigestOpt); ok {
		return opt.WantStartupWireDigest(name)
	}
	return false
}

var (
	_ integrations.MockMemDb            = (*scopedMockDb)(nil)
	_ integrations.StartupServeTracker  = (*scopedMockDb)(nil)
	_ integrations.StartupWireDigestOpt = (*scopedMockDb)(nil)
)

func (s *scopedMockDb) GetFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if bk, ok := s.MockMemDb.(interface {
		GetFilteredMocksByKind(models.Kind) ([]*models.Mock, error)
	}); ok {
		return s.keep(bk.GetFilteredMocksByKind(kind))
	}
	return s.keep(s.MockMemDb.GetFilteredMocks())
}

func (s *scopedMockDb) GetUnFilteredMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if bk, ok := s.MockMemDb.(interface {
		GetUnFilteredMocksByKind(models.Kind) ([]*models.Mock, error)
	}); ok {
		return s.keep(bk.GetUnFilteredMocksByKind(kind))
	}
	return s.keep(s.MockMemDb.GetUnFilteredMocks())
}

func (s *scopedMockDb) GetStartupMocks() ([]*models.Mock, error) {
	return s.keep(s.MockMemDb.GetStartupMocks())
}

func (s *scopedMockDb) GetStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	type byKind interface {
		GetStartupMocksByKind(models.Kind) ([]*models.Mock, error)
	}
	if bk, ok := s.MockMemDb.(byKind); ok {
		return s.keep(bk.GetStartupMocksByKind(kind))
	}
	return s.keep(s.MockMemDb.GetStartupMocks())
}

func (s *scopedMockDb) GetStagedStartupMocksByKind(kind models.Kind) ([]*models.Mock, error) {
	if sr, ok := s.MockMemDb.(integrations.StagedStartupReader); ok {
		return s.keep(sr.GetStagedStartupMocksByKind(kind))
	}
	return nil, nil
}

func (s *scopedMockDb) StagedStartupGeneration() uint64 {
	var gen uint64
	if sr, ok := s.MockMemDb.(integrations.StagedStartupReader); ok {
		gen = sr.StagedStartupGeneration()
	}
	return gen + s.viewVersion()
}

var _ integrations.StagedStartupReader = (*scopedMockDb)(nil)

func (s *scopedMockDb) MatchReadThrough(live *models.Mock) (*models.Mock, bool) {
	if s == nil || s.MockMemDb == nil {
		return nil, false
	}
	if !s.passThrough() && !s.live {
		if v := s.current(); v.refused != "" {
			return nil, false
		}
	}
	if !s.passThrough() && (s.live || s.src != nil) {
		outside, suiteScoped := s.outsideUnscopedStatus()
		mode, piiScope := s.piiRelaxScope(outside)
		if tr, ok := s.MockMemDb.(unscopedTracker); ok {
			served, matched := tr.matchReadThroughTracked(live, outside, suiteScoped, mode)
			if matched && mode == relaxModeWorker {
				s.noteWorkerPIIRelaxedFor(piiScope, served, nil)
			}
			return served, matched
		}
	}
	return integrations.MatchReadThrough(s.MockMemDb, live)
}

// SetWorkerScope registers (or replaces) the per-test mock allowlist for a
// worker PID. An empty/nil name list clears the worker's scope (it then serves
// the whole pool), matching "no mapping for this test ⇒ suite-level".
func (p *Proxy) SetWorkerScope(pid uint32, names []string) {
	if pid == 0 {
		return
	}
	if len(names) == 0 {
		p.ClearWorkerScope(pid)
		return
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		set[n] = struct{}{}
	}
	p.workerScopeMu.Lock()
	if p.workerScope == nil {
		p.workerScope = make(map[uint32]workerScopeEntry)
	}
	// The scope this one replaces ends here.
	oldEntry := p.workerScope[pid]
	oldScope := oldEntry.scope
	oldKept := oldEntry.kept
	ended := p.takeRetainedLocked(oldScope)
	// Each registration is a new scope (the worker's next test, or a re-run of
	// the same one), named by its place in the scope sequence, so its
	// stateful cursors start over. Replace (never mutate) the entry so a set
	// a read resolved stays an immutable snapshot.
	at := p.stampWorkerLocked(pid)
	p.workerScope[pid] = workerScopeEntry{allow: set, scope: fmt.Sprintf("w%d.%d", pid, at), kept: newScopedKeep()}
	p.workerScopeMu.Unlock()
	oldKept.Close()
	p.clearWorkerPIIRelaxedOnManagers(oldScope)
	consumeRetained(ended)
	p.setScopedSuiteOnManagers(true)
	p.NoteTestBegun()
}

// RefuseWorker refuses every read of a connection worker pid, or a process
// it started, opened while it is registered, until its test ends
// (ClearWorkerScope) or it registers its next one: keploy refused the
// worker's test at its begin, for the reason why, and a harness that runs
// the test anyway is never served the whole pool. A view made for the
// worker's previous test follows it, so it is refused too.
func (p *Proxy) RefuseWorker(pid uint32, why string) {
	if pid == 0 {
		return
	}
	p.workerScopeMu.Lock()
	if p.workerScope == nil {
		p.workerScope = make(map[uint32]workerScopeEntry)
	}
	oldEntry := p.workerScope[pid]
	oldScope := oldEntry.scope
	oldKept := oldEntry.kept
	ended := p.takeRetainedLocked(oldScope)
	at := p.stampWorkerLocked(pid)
	p.workerScope[pid] = workerScopeEntry{refused: why, scope: fmt.Sprintf("w%d.%d", pid, at), kept: newScopedKeep()}
	p.workerScopeMu.Unlock()
	oldKept.Close()
	p.clearWorkerPIIRelaxedOnManagers(oldScope)
	consumeRetained(ended)
}

// refusal is the error every read of a view of a refused worker returns.
func (v workerView) refusal() error {
	return fmt.Errorf("keploy serves no recording to a call of a test it refused at its begin, until that test ends: %s", v.refused)
}

// retainedUse is a per-test recording of a stateful dependency a worker's
// scope was served and kept for the scope's repeats of the request (a cursor
// mock, models.ConsumeCursorSaturate), and the store that holds it.
type retainedUse struct {
	db   integrations.MockMemDb
	name string
}

// retainsForRepeats reports whether a match keeps m for its test's repeats
// rather than consuming it: a stated per-test HTTP recording of a stateful
// dependency (the HTTP integration's updateMock marks it used instead).
func retainsForRepeats(m *models.Mock) bool {
	return m.TestModeInfo.Lifetime == models.LifetimePerTest &&
		m.TestModeInfo.Consume == models.ConsumeCursorSaturate && m.StatesLifetime()
}

// noteRetained records that scope was served and kept mock (retainedUse).
func (p *Proxy) noteRetained(scope string, db integrations.MockMemDb, mock models.Mock) {
	if scope == "" {
		return
	}
	p.workerScopeMu.Lock()
	defer p.workerScopeMu.Unlock()
	if p.retained == nil {
		p.retained = make(map[string][]retainedUse)
	}
	p.retained[scope] = append(p.retained[scope], retainedUse{db: db, name: mock.Name})
}

// takeRetainedLocked removes and returns what scope kept for its repeats.
// workerScopeMu must be held.
func (p *Proxy) takeRetainedLocked(scope string) []retainedUse {
	if scope == "" {
		return nil
	}
	uses := p.retained[scope]
	delete(p.retained, scope)
	return uses
}

// consumeRetained spends what an ended scope kept for its repeats
// (MockManager.Spend): the test is over, so no later test, and no call
// between tests, is served its recordings, as when its matches consumed them;
// a later run of the same test is.
func consumeRetained(uses []retainedUse) {
	for _, u := range uses {
		if sp, ok := u.db.(interface{ Spend(...string) }); ok {
			sp.Spend(u.name)
		}
	}
}

// KeepForRepeats and KeptForRepeats key a worker's kept recordings by its
// scope, as its cursors are, so a later run of the same test starts afresh.
func (s *scopedMockDb) KeepForRepeats(name string) {
	if k, ok := s.MockMemDb.(integrations.RepeatKeeper); ok {
		k.KeepForRepeats(s.keptKey(name))
	}
}

func (s *scopedMockDb) KeptForRepeats() func(name string) bool {
	k, ok := s.MockMemDb.(integrations.RepeatKeeper)
	if !ok {
		return nil
	}
	kept := k.KeptForRepeats()
	if kept == nil {
		return nil
	}
	prefix := keptPrefix(s.scope())
	return func(name string) bool { return kept(prefix + name) }
}

func (s *scopedMockDb) keptKey(name string) string {
	return keptPrefix(s.scope()) + name
}

// scope is the scope this view serves a call in now: the test open to it, or
// its worker's.
func (s *scopedMockDb) scope() string {
	switch {
	case s.passThrough():
		return ""
	case s.live:
		return starts.Default.Scope(s.pid)
	case s.src != nil:
		return s.current().scope
	}
	return ""
}

func keptPrefix(scope string) string {
	if scope == "" {
		return ""
	}
	return scope + "\x00"
}

// OwnedByOpenTest reports whether m is the recording of the test open to this
// worker (integrations.TestOwner): its test's mapping names it. A mock mapped
// to no test, which every worker sees, is no test's own; so is every mock
// while no test is open to the worker. A view with no mapping to tell by asks
// the store it wraps.
func (s *scopedMockDb) OwnedByOpenTest(m *models.Mock) bool {
	if m == nil {
		return false
	}
	if s.passThrough() {
		return integrations.OwnedByOpenTest(s.MockMemDb, m)
	}
	if s.live {
		if owned, known := starts.Default.Owns(s.pid, m.Name); known {
			return owned
		}
		return integrations.OwnedByOpenTest(s.MockMemDb, m)
	}
	v := s.current()
	if v.allow == nil || v.universe == nil {
		return integrations.OwnedByOpenTest(s.MockMemDb, m)
	}
	_, mine := v.allow[m.Name]
	return mine
}

// MappedToOtherTest implements integrations.MappedOwnerReader, forwarding to
// the underlying store under exact-serving pass-through and checking this
// worker's mapping-file scope in keploy mock replay.
func (s *scopedMockDb) MappedToOtherTest(mockName string) bool {
	if mockName == "" {
		return false
	}
	if s.passThrough() {
		return integrations.MappedToOtherTest(s.MockMemDb, mockName)
	}
	if s.live {
		if other, known := starts.Default.MappedToOtherTest(s.pid, mockName); known {
			return other
		}
		return integrations.MappedToOtherTest(s.MockMemDb, mockName)
	}
	v := s.current()
	if v.universe != nil {
		if v.allow == nil {
			// No test is open for this worker: outside-test rules decide.
			return false
		}
		if _, mine := v.allow[mockName]; mine {
			return false
		}
		_, inUniverse := v.universe[mockName]
		return inUniverse
	}
	return integrations.MappedToOtherTest(s.MockMemDb, mockName)
}

var _ integrations.MappedOwnerReader = (*scopedMockDb)(nil)

// Spent hides what an ended test kept for its repeats (MockManager.Spent)
// from this worker, unless it is the worker's current test's own: a later run
// of the same test is served its recordings again.
func (s *scopedMockDb) Spent(m *models.Mock) bool {
	sr, ok := s.MockMemDb.(integrations.SpentReader)
	if !ok || !sr.Spent(m) {
		return false
	}
	if s.live || s.src == nil || s.passThrough() {
		return true
	}
	_, mine := s.current().allow[m.Name]
	return !mine
}

// workerScopeEntry is a registered worker's current test: the mock names it
// may see, and its scope, which keys its stateful cursors.
type workerScopeEntry struct {
	allow map[string]struct{}
	scope string
	// refused, set by RefuseWorker, is why keploy refused the test at its
	// begin; allow is nil then.
	refused string
	// kept holds per-scope ParserKeep values and Restaged callbacks, shared
	// across all connections/callers of this scope and closed when it ends.
	kept *scopedKeep
}

// stampWorkerLocked records that pid's scope changed now, and returns the
// scope sequence value of the change. workerScopeMu must be held.
func (p *Proxy) stampWorkerLocked(pid uint32) uint64 {
	p.scopeSeq++
	if p.workerScopeAt == nil {
		p.workerScopeAt = make(map[uint32]uint64)
	}
	p.workerScopeAt[pid] = p.scopeSeq
	return p.scopeSeq
}

// ClearWorkerScope drops a worker's scope (called on /agent/scope/end and when a
// test has no mapping). Idempotent.
func (p *Proxy) ClearWorkerScope(pid uint32) {
	p.workerScopeMu.Lock()
	var ended []retainedUse
	var oldScope string
	var oldKept *scopedKeep
	if e, ok := p.workerScope[pid]; ok {
		oldScope = e.scope
		oldKept = e.kept
		ended = p.takeRetainedLocked(oldScope)
		delete(p.workerScope, pid)
		p.stampWorkerLocked(pid)
	}
	p.workerScopeMu.Unlock()
	oldKept.Close()
	p.clearWorkerPIIRelaxedOnManagers(oldScope)
	consumeRetained(ended)
}

// ClearAllWorkerScopes wipes every worker scope and the mapped universe. Called
// when a replay session starts, so a worker of the session before that never
// sent /scope/end cannot leave an entry that mis-scopes a recycled PID.
func (p *Proxy) ClearAllWorkerScopes() {
	p.workerScopeMu.Lock()
	var oldKepts []*scopedKeep
	for _, e := range p.workerScope {
		if e.kept != nil {
			oldKepts = append(oldKepts, e.kept)
		}
	}
	p.workerScope = nil
	p.retained = nil
	p.mappedUniverse = nil
	p.scopeSeq++
	p.universeAt = p.scopeSeq
	p.workerScopeMu.Unlock()
	for _, k := range oldKepts {
		k.Close()
	}
	p.clearAllWorkerPIIRelaxedOnManagers()
	p.setScopedSuiteOnManagers(false)
	p.anyTestBegun.Store(false)
	p.setTestBegunOnManagers(false)
}

// SetMappedUniverse records the union of every test's mapped mock names (from
// mappings.yaml), so a scoped worker can tell "another test's mock" (drop) from
// a genuinely-shared, unmapped recording (keep). Pushed once when the replay CLI
// installs the scope table. Replaces (never mutates) the set.
func (p *Proxy) SetMappedUniverse(names []string) {
	var set map[string]struct{}
	if len(names) > 0 {
		set = make(map[string]struct{}, len(names))
		for _, n := range names {
			set[n] = struct{}{}
		}
	}
	p.workerScopeMu.Lock()
	p.mappedUniverse = set
	p.scopeSeq++
	p.universeAt = p.scopeSeq
	p.workerScopeMu.Unlock()
	p.setScopedSuiteOnManagers(len(set) > 0)
}

// scopedFor returns a mock view for an outgoing call from kpid. In a run with
// the suite mark or an app-start mark (starts.Default.Active) every call, kpid == 0
// (non-eBPF platform / lookup miss) included, gets a view resolved from the
// app starts on every read (scopedMockDb.live): a call of no test process is
// the one open test's, or refused while more than one is open (starts
// Unattributed). Otherwise a call whose process descends from a registered
// worker gets a view that follows that worker from test to test, resolved on
// every read (see scopedMockDb.src); any other call gets the bare manager
// (whole pool), as does kpid == 0.
//
// A connection opened before its process (or an ancestor) registered as a
// worker — a client a test binary dialled during its setup — keeps the bare
// manager: it is not wrapped on the chance that it might belong to a worker
// later, because a wrap is a new store identity, and parsers that key their
// indexes and stateful cursors on the store (enterprise Redis, Memcached,
// Couchbase, HBase) would then split one app's state per connection. So a
// pid begin cannot narrow a connection its app opened outside a test (its pool
// at boot, or one opened between two tests), and keploy refuses a pid begin in
// a run without the suite mark or an app-start mark (service/agent pidCannotScope).
// Under exact serving (below) a begin with any pid is served exactly.
func (p *Proxy) scopedFor(kpid uint32, mgr integrations.MockMemDb) integrations.MockMemDb {
	if mgr == nil {
		return mgr
	}
	// Under exact serving (the proven switch) the manager itself decides what
	// every read shows (exact.go): no per-worker or per-start view narrows or
	// widens it.
	if mm, ok := mgr.(*MockManager); ok && mm.exactView() != nil {
		return mgr
	}
	if starts.Default.Active() {
		return &scopedMockDb{MockMemDb: mgr, pid: kpid, live: true, ownElsewhereGen: nextElsewhereGen()}
	}
	if kpid == 0 {
		return mgr
	}
	p.workerScopeMu.RLock()
	nobody := len(p.workerScope) == 0
	p.workerScopeMu.RUnlock()
	if nobody {
		return mgr // fast path: no worker scoped — no process-tree walk, exact old behavior
	}
	chain := ancestorChain(kpid)
	if v := p.workerViewFor(chain); v.allow == nil && v.refused == "" {
		return mgr
	}
	p.workerScopeMu.Lock()
	p.scopeSeq++
	born := p.scopeSeq
	p.workerScopeMu.Unlock()
	return &scopedMockDb{MockMemDb: mgr, src: p, chain: chain, born: born, ownElsewhereGen: nextElsewhereGen()}
}

// WorkerViewForTest is the mock view a call from pid gets (scopedFor), for the
// tests of a parser outside this package that serve it as a scoped worker's
// call.
func (p *Proxy) WorkerViewForTest(pid uint32, mgr integrations.MockMemDb) integrations.MockMemDb {
	return p.scopedFor(pid, mgr)
}

// ancestorChain is pid and its ancestors, nearest first, read from the host's
// process table (starts.ParentOf: /proc on Linux, sysctl on macOS) once per
// connection, outside any lock. Bounded so a reparent race or an unexpected
// process table can never spin.
func ancestorChain(pid uint32) []uint32 {
	chain := make([]uint32, 0, 8)
	for i := 0; i < 32 && pid > 1; i++ {
		chain = append(chain, pid)
		ppid, ok := starts.ParentOf(pid)
		if !ok {
			break
		}
		pid = ppid
	}
	return chain
}

// workerViewFor is what a call from a process with the given ancestor chain
// may see now: the allowlist and current scope of the nearest registered
// worker, or — when it descends from none — the whole pool.
func (p *Proxy) workerViewFor(chain []uint32) workerView {
	p.workerScopeMu.RLock()
	defer p.workerScopeMu.RUnlock()
	v := workerView{universe: p.mappedUniverse, version: p.universeAt}
	for _, pid := range chain {
		// Every worker on the chain counts, not only the nearest: one that
		// ended its test changed this view as much as one that began.
		v.version = max(v.version, p.workerScopeAt[pid])
		if e, ok := p.workerScope[pid]; ok && v.allow == nil && v.refused == "" {
			v.allow, v.scope, v.refused, v.kept, v.hitPID = e.allow, e.scope, e.refused, e.kept, pid
		}
	}
	return v
}

// byStart is mocks as a live view for pid shows them (starts View): those it
// may be served, in its order. An error refuses the call every recording
// (starts.Unattributed).
func byStart(pid uint32, mocks []*models.Mock) ([]*models.Mock, error) {
	rank, universe, ok, err := starts.Default.View(pid, time.Now())
	if err != nil {
		return nil, err
	}
	if !ok {
		return mocks, nil
	}
	type ranked struct {
		m *models.Mock
		r int
	}
	kept := make([]ranked, 0, len(mocks))
	for _, m := range mocks {
		if m == nil {
			continue
		}
		if r, ok := rank[m.Name]; ok {
			kept = append(kept, ranked{m, r})
			continue
		}
		if _, known := universe[m.Name]; !known {
			kept = append(kept, ranked{m, 9})
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].r < kept[j].r })
	out := make([]*models.Mock, len(kept))
	for i, k := range kept {
		out[i] = k.m
	}
	return out, nil
}

// startShown is whether a live view for pid shows a mock, as byStart keeps
// it, for a walk that keeps its own order (a keyed walk of the session
// tier). An error refuses the call every recording. With no view (View's ok
// false) rank and universe are nil, and every mock is shown.
func startShown(pid uint32) (func(*models.Mock) bool, error) {
	rank, universe, _, err := starts.Default.View(pid, time.Now())
	if err != nil {
		return nil, err
	}
	return func(m *models.Mock) bool {
		if m == nil {
			return false
		}
		if _, ranked := rank[m.Name]; ranked {
			return true
		}
		_, known := universe[m.Name]
		return !known
	}, nil
}

// Every MockMemDb the proxy hands a parser must keep the stateful cursor.
var (
	_ integrations.MockCursor    = (*MockManager)(nil)
	_ integrations.MockCursor    = (*scopedMockDb)(nil)
	_ integrations.TestOwnership = (*scopedMockDb)(nil)
)

// StatesLifetimes answers for the recording the view is cut from: whether it
// states its kind mocks' lifetimes is the set's, not the worker's.
func (s *scopedMockDb) StatesLifetimes(kind models.Kind) bool {
	return integrations.StatesLifetimes(s.MockMemDb, kind)
}

type scopedKeepKey struct {
	store any
	slot  any
}

type scopedKeepSlot struct {
	once sync.Once
	val  any
}

// scopedKeep holds ParserKeep values and Restaged release callbacks for one
// worker scope. Distinct scopes own distinct *scopedKeep instances; all
// connections and concurrent callers inside one scope share one *scopedKeep
// and run mk exactly once per (store, slot) via sync.Once. Close releases all
// kept values and unregisters from MockManager.restaged so ended scopes never
// accumulate across 1,000+ scopes.
type scopedKeep struct {
	values sync.Map // scopedKeepKey -> *scopedKeepSlot

	mu       sync.Mutex
	closed   bool
	restaged map[scopedKeepKey]func()
	watched  map[*MockManager]struct{}
}

func newScopedKeep() *scopedKeep {
	return &scopedKeep{}
}

func (k *scopedKeep) keep(store, slot any, mk func() any) (any, bool) {
	if k == nil {
		return nil, false
	}
	key := scopedKeepKey{store: store, slot: slot}
	e, ok := k.values.Load(key)
	if !ok {
		e, _ = k.values.LoadOrStore(key, &scopedKeepSlot{})
	}
	s := e.(*scopedKeepSlot)
	s.once.Do(func() {
		s.val = mk()
	})
	return s.val, true
}

func (k *scopedKeep) whenRestaged(mm *MockManager, store, slot any, release func()) {
	if k == nil || release == nil {
		return
	}
	key := scopedKeepKey{store: store, slot: slot}
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return
	}
	if k.restaged == nil {
		k.restaged = make(map[scopedKeepKey]func())
	}
	k.restaged[key] = release
	needWatch := false
	if mm != nil {
		if k.watched == nil {
			k.watched = make(map[*MockManager]struct{})
		}
		if _, ok := k.watched[mm]; !ok {
			k.watched[mm] = struct{}{}
			needWatch = true
		}
	}
	k.mu.Unlock()
	if needWatch {
		mm.WhenRestaged(k, k.releaseAll)
		k.mu.Lock()
		closed := k.closed
		k.mu.Unlock()
		if closed {
			mm.unwatchRestaged(k)
		}
	}
}

func (k *scopedKeep) releaseAll() {
	if k == nil {
		return
	}
	k.mu.Lock()
	fns := k.restaged
	k.restaged = nil
	k.watched = nil
	k.mu.Unlock()
	for _, fn := range fns {
		if fn != nil {
			fn()
		}
	}
}

// Close releases all kept values, unregisters from watched MockManagers, and
// runs any registered WhenRestaged callbacks when a worker scope ends.
func (k *scopedKeep) Close() {
	if k == nil {
		return
	}
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return
	}
	k.closed = true
	fns := k.restaged
	k.restaged = nil
	mms := k.watched
	k.watched = nil
	k.mu.Unlock()

	k.values.Clear()
	for mm := range mms {
		mm.unwatchRestaged(k)
	}
	for _, fn := range fns {
		if fn != nil {
			fn()
		}
	}
}

// keepStoreIdentity unwraps *heldScope (from HoldToRound) to its underlying
// *MockManager so repeated per-call holds within one worker scope share one
// Keep entry instead of building per call.
func keepStoreIdentity(db integrations.MockMemDb) (store any, mm *MockManager, ok bool) {
	for db != nil {
		switch x := db.(type) {
		case *MockManager:
			return x, x, true
		case *heldScope:
			if x == nil || x.MockManager == nil {
				return nil, nil, false
			}
			return x.MockManager, x.MockManager, true
		case *scopedMockDb:
			db = x.MockMemDb
			continue
		default:
			if _, isKeep := db.(integrations.ParserKeep); !isKeep {
				return nil, nil, false
			}
			t := reflect.TypeOf(db)
			if t == nil || !t.Comparable() {
				return nil, nil, false
			}
			return db, nil, true
		}
	}
	return nil, nil, false
}

func (p *Proxy) ensureWorkerScopeKeep(pid uint32) *scopedKeep {
	if p == nil || pid == 0 {
		return nil
	}
	p.workerScopeMu.Lock()
	defer p.workerScopeMu.Unlock()
	e, ok := p.workerScope[pid]
	if !ok || (e.allow == nil && e.refused == "") {
		return nil
	}
	if e.kept == nil {
		e.kept = newScopedKeep()
		p.workerScope[pid] = e
	}
	return e.kept
}

// activeScopeKeep reports whether this scopedMockDb is currently narrowed to a
// worker/test scope (narrowed=true) and returns that scope's shared *scopedKeep
// (or nil with refused=true when refused/unattributed). Views showing the whole
// store (passThrough, unscoped, or no active worker scope) return narrowed=false.
func (s *scopedMockDb) activeScopeKeep() (k *scopedKeep, narrowed bool, refused bool) {
	if s == nil || s.MockMemDb == nil || s.passThrough() {
		return nil, false, false
	}
	if s.live {
		raw, isNarrowed, isRefused := starts.Default.ScopeKeep(s.pid, func() interface{ Close() } {
			return newScopedKeep()
		})
		if !isNarrowed || isRefused {
			return nil, isNarrowed, isRefused
		}
		sk, _ := raw.(*scopedKeep)
		return sk, true, false
	}
	if s.src == nil {
		return nil, false, false
	}
	v := s.current()
	if v.allow == nil && v.refused == "" {
		return nil, false, false
	}
	if v.kept != nil {
		return v.kept, true, false
	}
	return s.src.ensureWorkerScopeKeep(v.hitPID), true, false
}

// WhenRestaged implements integrations.Restaged. Views showing the whole store
// forward directly to the store; narrowed worker scopes register per-scope so
// two scopes never overwrite each other's slot on MockManager.restaged, still
// fire on restage while open, and unregister cleanly when the scope ends.
func (s *scopedMockDb) WhenRestaged(slot any, release func()) {
	if s == nil || s.MockMemDb == nil || release == nil {
		return
	}
	k, narrowed, refused := s.activeScopeKeep()
	if !narrowed {
		integrations.WhenRestaged(s.MockMemDb, slot, release)
		return
	}
	if refused || k == nil {
		return
	}
	store, mm, ok := keepStoreIdentity(s.MockMemDb)
	if !ok {
		return
	}
	if mm != nil {
		k.whenRestaged(mm, store, slot, release)
		return
	}
	if _, isRestaged := s.MockMemDb.(integrations.Restaged); isRestaged {
		k.whenRestaged(nil, store, slot, release)
		integrations.WhenRestaged(s.MockMemDb, scopedKeepKey{store: k, slot: slot}, release)
	}
}

// Keep implements integrations.ParserKeep. Views showing the whole store
// (passThrough, unscoped, or no active worker scope) forward to the underlying
// store unchanged. Narrowed worker views keep their parser data per worker
// scope - isolated across scopes, shared across all connections and callers of
// the same scope (1 build per scope), and freed when the scope ends.
func (s *scopedMockDb) Keep(slot any, mk func() any) (any, bool) {
	if s == nil || s.MockMemDb == nil {
		return nil, false
	}
	k, narrowed, refused := s.activeScopeKeep()
	if !narrowed {
		return integrations.Keep(s.MockMemDb, slot, mk)
	}
	if refused || k == nil {
		return nil, false
	}
	store, _, ok := keepStoreIdentity(s.MockMemDb)
	if !ok {
		return nil, false
	}
	return k.keep(store, slot, mk)
}

// OutsideUsedBetween implements integrations.OutsideUsedBetweenReader by
// forwarding to the underlying store.
func (s *scopedMockDb) OutsideUsedBetween(name string) bool {
	return integrations.OutsideUsedBetween(s.MockMemDb, name)
}

// PoolOwnedClaimed implements integrations.PoolOwnedClaimedReader by
// forwarding to the underlying store.
func (s *scopedMockDb) PoolOwnedClaimed(name string) bool {
	return integrations.PoolOwnedClaimed(s.MockMemDb, name)
}

// MockReplaySession implements integrations.MockReplaySessionReader.
// A live-starts or worker-scoped view belongs to `keploy mock replay` under
// the proven switch (KEPLOY_PROVEN=1); otherwise pass-through / shipped-default
// sessions forward to the underlying MockMemDb.
func (s *scopedMockDb) MockReplaySession() bool {
	if s == nil {
		return false
	}
	if (s.live || s.src != nil) && provenswitch.On() {
		return true
	}
	return integrations.MockReplaySession(s.MockMemDb)
}

// IsMockMode implements integrations.MockModeReader.
func (s *scopedMockDb) IsMockMode() bool {
	if s == nil {
		return false
	}
	if s.live || s.src != nil {
		return true
	}
	return integrations.IsMockMode(s.MockMemDb)
}

// ColdCacheReadPool implements integrations.ColdCacheReadPoolReader on
// scopedMockDb.
func (s *scopedMockDb) ColdCacheReadPool(kind models.Kind, keys []string) (integrations.ColdCacheSet, bool) {
	if s == nil || s.MockMemDb == nil || len(keys) == 0 || integrations.IsColdCacheDisallowedKind(kind) {
		return integrations.ColdCacheSet{}, false
	}
	if integrations.MockReplaySession(s.MockMemDb) {
		return integrations.ColdCacheSet{}, false
	}
	if s.passThrough() {
		return integrations.ColdCacheReadPool(s.MockMemDb, kind, keys)
	}
	if !s.ExactMatchingArmed() {
		return integrations.ColdCacheSet{}, false
	}
	if s.live {
		openTest, processKey, ownNames, ok := starts.Default.ColdCacheScope(s.pid)
		if !ok {
			return integrations.ColdCacheSet{}, false
		}
		if sr, ok := s.MockMemDb.(scopedColdCacheReader); ok {
			return sr.coldCachePoolScoped(kind, keys, openTest, processKey, ownNames)
		}
		return integrations.ColdCacheReadPool(s.MockMemDb, kind, keys)
	}
	if s.src != nil {
		v := s.current()
		if v.refused != "" {
			return integrations.ColdCacheSet{}, false
		}
		if v.allow != nil {
			if sr, ok := s.MockMemDb.(scopedColdCacheReader); ok {
				return sr.coldCachePoolScoped(kind, keys, v.scope, "", v.allow)
			}
		}
	}
	return integrations.ColdCacheReadPool(s.MockMemDb, kind, keys)
}

// RecordColdCacheRead implements integrations.ColdCacheReadRecorder on
// scopedMockDb.
func (s *scopedMockDb) RecordColdCacheRead(kind models.Kind, callShape, ownerTest, mockName string) bool {
	if s == nil || s.MockMemDb == nil {
		return false
	}
	if !s.passThrough() {
		if s.live {
			openTest, _, _, ok := starts.Default.ColdCacheScope(s.pid)
			if !ok {
				return false
			}
			if openTest != "" {
				if sr, ok := s.MockMemDb.(scopedColdCacheRecorder); ok {
					return sr.recordColdCacheReadScoped(openTest, kind, callShape, ownerTest, mockName)
				}
			}
		} else if s.src != nil {
			v := s.current()
			if v.refused != "" {
				return false
			}
			if v.scope != "" {
				if sr, ok := s.MockMemDb.(scopedColdCacheRecorder); ok {
					return sr.recordColdCacheReadScoped(v.scope, kind, callShape, ownerTest, mockName)
				}
			}
		}
	}
	return integrations.RecordColdCacheRead(s.MockMemDb, kind, callShape, ownerTest, mockName)
}

var (
	_ integrations.ParserKeep               = (*scopedMockDb)(nil)
	_ integrations.ColdCacheReadPoolReader  = (*scopedMockDb)(nil)
	_ integrations.ColdCacheReadRecorder    = (*scopedMockDb)(nil)
	_ integrations.OutsideUsedBetweenReader = (*scopedMockDb)(nil)
	_ integrations.PoolOwnedClaimedReader   = (*scopedMockDb)(nil)
	_ integrations.MockReplaySessionReader  = (*scopedMockDb)(nil)
)
