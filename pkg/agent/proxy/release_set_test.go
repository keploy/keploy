package proxy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// releaseTestSet is a set to stage: per-test mocks, and read-through mocks the
// manager keeps in its read-through store.
func releaseTestSet(t *testing.T, base time.Time) []*models.Mock {
	t.Helper()
	var mocks []*models.Mock
	for i := 0; i < 4; i++ {
		mocks = append(mocks, newMockForTest(fmt.Sprintf("pt-%d", i), base.Add(time.Duration(i)*time.Second), models.LifetimePerTest))
	}
	for i := 0; i < 4; i++ {
		ts := base.Add(-time.Hour + time.Duration(i)*time.Millisecond)
		mk := &models.Mock{
			Version: models.Version("api.keploy.io/v1beta2"),
			Name:    fmt.Sprintf("rt-%d", i),
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					"destAddr":                 "cfg.internal:8080",
				},
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://cfg.internal:8080/v1/blob/%d", i), Header: map[string]string{"Host": "cfg.internal:8080"}},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: fmt.Sprintf(`{"idx":%d}`, i)},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		if !models.MarkReadThrough(mk) {
			t.Fatalf("MarkReadThrough failed for mock %d", i)
		}
		mocks = append(mocks, mk)
	}
	return mocks
}

// heldOfTheSet is what m holds of a staged set, in a form a test can compare:
// its tiers, their indexes, the read-through store, the catalog, the
// background and the set's start.
func heldOfTheSet(t *testing.T, m *MockManager) string {
	t.Helper()
	filtered, err := m.GetFilteredMocks()
	if err != nil {
		t.Fatal(err)
	}
	unfiltered, err := m.GetUnFilteredMocks()
	if err != nil {
		t.Fatal(err)
	}
	startup, err := m.GetStartupMocks()
	if err != nil {
		t.Fatal(err)
	}
	m.treesMu.RLock()
	indexes := fmt.Sprintf("byKind=%d/%d stateless=%d/%d byName=%d dups=%d untimed=%d mapped=%d sessMapped=%d/%d dirty=%d stagedStartup=%d startupKeys=%d readThrough=%d",
		len(m.filteredByKind), len(m.unfilteredByKind), len(m.statelessFiltered), len(m.statelessUnfiltered),
		len(m.unfilteredByName), len(m.unfilteredNameDups), len(m.unfilteredUntimed), len(m.mappedUnfiltered),
		len(m.sessionMappedUnfiltered), m.sessionMappedState,
		len(m.retainedDirty), len(m.stagedStartupByKind), len(m.startupKeys), len(m.readThrough.byKey))
	m.treesMu.RUnlock()
	m.startupRestorableMu.Lock()
	restorable := len(m.startupRestorable)
	m.startupRestorableMu.Unlock()
	m.swapMu.Lock()
	background, seeded, appStart := m.background.Load() != nil, len(m.backgroundSeeded), m.appStart != nil
	m.swapMu.Unlock()
	return fmt.Sprintf("filtered=%d unfiltered=%d startup=%d %s restorable=%d catalog=%d background=%v seeded=%d appStart=%v",
		len(filtered), len(unfiltered), len(startup), indexes, restorable, len(m.StatementCatalog(models.HTTP)), background, seeded, appStart)
}

// The proxy releases, on the run's manager and on every test worker's, what
// it holds of the set it served that answers no call once the set is over:
// the per-test tier, its revision, and what the parsers built of the tiers.
// What can answer a call before the next set's staging stays as the set
// boundary leaves it: the start-up and session tiers with their indexes, the
// read-through store, the catalog, the background recordings, the set's
// start, the session revision, what a staging may retain, and every staging
// that would replay the set on a worker started meanwhile. Released at the
// set's start no per-test tier is staged yet; after one of its tests, its
// window's; after the next session's reset, before its staging, the same.
func TestReleaseSetMocksReleasesTheSetItServed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		test   bool // a test of the set was staged
		reset  bool // the next session's reset came before the release
		staged string
	}{
		{"at the set's start", false, false,
			fmt.Sprintf("filtered=0 unfiltered=5 startup=10 byKind=0/2 stateless=0/1 byName=4 dups=1 untimed=1 mapped=1 sessMapped=1/%d dirty=1 stagedStartup=1 startupKeys=10 readThrough=4 restorable=1 catalog=8 background=true seeded=0 appStart=true", sessionMappedMapping)},
		{"after one of its tests", true, false,
			fmt.Sprintf("filtered=5 unfiltered=5 startup=0 byKind=2/2 stateless=1/1 byName=4 dups=1 untimed=1 mapped=1 sessMapped=1/%d dirty=1 stagedStartup=1 startupKeys=0 readThrough=4 restorable=1 catalog=8 background=true seeded=0 appStart=false", sessionMappedMapping)},
		{"after the next session's reset", true, true,
			fmt.Sprintf("filtered=5 unfiltered=5 startup=0 byKind=2/2 stateless=1/1 byName=0 dups=0 untimed=0 mapped=1 sessMapped=1/%d dirty=1 stagedStartup=1 startupKeys=0 readThrough=0 restorable=1 catalog=8 background=false seeded=1 appStart=false", sessionMappedMapping)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := testProxy(t)
			p.mockManager = p.shareWindows(NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop()))
			// The session's stagings, named here: the test must not read
			// which they are from the code under test.
			for _, key := range []string{"session", "repeat-read-noise"} {
				p.stage(p.mockManager, key, func(*MockManager) {})
			}
			if _, err := p.ServeInstance(7); err != nil {
				t.Fatal(err)
			}
			worker := p.instances.mgrs[7]
			t.Cleanup(worker.Close)

			base := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
			mocks := releaseTestSet(t, base)
			dns := func(name string, at time.Time, lifetime models.Lifetime) *models.Mock {
				mk := newMockForTest(name, at, lifetime)
				mk.Kind = models.DNS
				return mk
			}
			mocks = append(mocks, dns("dns-pt", base.Add(2*time.Second), models.LifetimePerTest))
			// Session mocks: one with a name another shares, a DNS one, and
			// one recorded with no time.
			untimed := newMockForTest("cfg-untimed", time.Time{}, models.LifetimeSession)
			untimed.Spec.ResTimestampMock = time.Time{}
			session := []*models.Mock{
				newMockForTest("cfg-0", base.Add(-2*time.Hour), models.LifetimeSession),
				newMockForTest("cfg-1", base.Add(-2*time.Hour+time.Second), models.LifetimeSession),
				newMockForTest("cfg-1", base.Add(-2*time.Hour+2*time.Second), models.LifetimeSession),
				dns("dns-cfg", base.Add(-2*time.Hour+3*time.Second), models.LifetimeSession),
				untimed,
			}
			if err := p.SetMocksWithWindow(ctx, mocks, session, models.BaseTime, base.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if tc.test {
				if err := p.SetMocksWithWindow(ctx, append(mocks[:4:4], mocks[len(mocks)-1]), session, base.Add(-time.Second), base.Add(10*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			p.SeedStatementCatalog(mocks)
			if tc.reset {
				p.stage(p.mockManager, "session", func(m *MockManager) { m.ResetForReplaySession() })
			}
			p.SeedBackgroundRecordings([]models.BackgroundRecording{{Mock: mocks[0]}})
			p.mockManager.consumedMu.Lock()
			p.mockManager.consumedList = append(p.mockManager.consumedList, models.MockState{Name: "pt-0"})
			p.mockManager.consumedMu.Unlock()

			managers := []*MockManager{p.mockManager, worker}
			// Bookkeeping other stagings fill, set as they leave it: a
			// retained unfiltered tier's restores, the mapped unfiltered
			// names, the session-mapped ones with the mode they were mapped
			// in, and the start-up a kind's staging reads.
			for _, m := range managers {
				m.treesMu.Lock()
				m.retainedDirty = map[*models.Mock]*models.Mock{session[0]: session[1]}
				m.mappedUnfiltered = map[string]struct{}{"cfg-0": {}}
				m.sessionMappedUnfiltered = map[string]struct{}{"cfg-1": {}}
				m.sessionMappedState = sessionMappedMapping
				// A start-up mock a test removed, held to restore.
				m.startupRestorableMu.Lock()
				m.startupRestorable = []startupRemovedEntry{{tree: m.startup, mock: mocks[0]}}
				m.startupRestorableMu.Unlock()
				m.stagedStartupByKind = map[models.Kind][]*models.Mock{models.HTTP: {mocks[0]}}
				m.treesMu.Unlock()
			}
			var stagings []string
			for _, st := range p.instances.staged {
				stagings = append(stagings, st.key)
			}
			canRetain := make([]bool, len(managers))
			windows := make([]string, len(managers))
			revs := make([]uint64, len(managers))
			kindRevs := make([]uint64, len(managers))
			sessionRevs := make([]uint64, len(managers))
			// What a parser built of the set, kept until the manager's
			// tiers change (WhenRestaged).
			parserKept := make([]bool, len(managers))
			for i, m := range managers {
				if got := heldOfTheSet(t, m); got != tc.staged {
					t.Fatalf("manager %d was staged with %s, want %s", i, got, tc.staged)
				}
				revs[i], kindRevs[i] = m.Revision(), m.RevisionByKind(models.HTTP)
				canRetain[i] = m.CanRetainUnfiltered()
				windows[i] = windowOf(m)
				sessionRevs[i] = m.SessionRevisionByKind(models.HTTP)
				parserKept[i] = true
				m.WhenRestaged(&parserKept[i], func() { parserKept[i] = false })
			}

			p.ReleaseSetMocks()

			// Only the per-test tier goes: the rest reads as it was staged.
			want := strings.NewReplacer(" byKind=2/", " byKind=0/", " stateless=1/", " stateless=0/").Replace(tc.staged)
			want = "filtered=0 " + strings.TrimPrefix(strings.TrimPrefix(want, "filtered=5 "), "filtered=0 ")
			for i, m := range managers {
				if got := heldOfTheSet(t, m); got != want {
					t.Errorf("manager %d holds %s after the release, want %s", i, got, want)
				}
				// A consumer caching by revision must not go on serving the
				// released per-test mocks.
				if m.Revision() == revs[i] {
					t.Errorf("manager %d released the set without moving its revision", i)
				}
				if tc.test && m.RevisionByKind(models.HTTP) == kindRevs[i] {
					t.Errorf("manager %d released the set's per-test HTTP mocks without moving that kind's revision", i)
				}
				// The session tier is kept, so is what a cache of it reads.
				if m.SessionRevisionByKind(models.HTTP) != sessionRevs[i] {
					t.Errorf("manager %d moved the session revision of a session tier it kept", i)
				}
				// What a parser built of the set goes now; a call builds it
				// again from the tiers kept.
				if parserKept[i] {
					t.Errorf("manager %d released the set but a parser keeps what it built of it", i)
				}
				// The kept tiers are as staged, so a staging may keep them
				// as before (an upload refused part way leaves the set).
				// The window bits route a call as before.
				if got := windowOf(m); got != windows[i] {
					t.Errorf("manager %d's window is %s after the release, %s before", i, got, windows[i])
				}
				if m.CanRetainUnfiltered() != canRetain[i] {
					t.Errorf("manager %d: CanRetainUnfiltered %v after the release, %v before", i, m.CanRetainUnfiltered(), canRetain[i])
				}
			}
			var kept []string
			for _, st := range p.instances.staged {
				kept = append(kept, st.key)
			}
			if !slices.Equal(kept, stagings) {
				t.Errorf("stagings kept %v, want every one %v: a worker started before the next set's staging is staged with the served set", kept, stagings)
			}
			p.mockManager.consumedMu.Lock()
			consumed := len(p.mockManager.consumedList)
			p.mockManager.consumedMu.Unlock()
			if consumed != 1 {
				t.Errorf("consumed history = %d entries, want the 1 the session kept", consumed)
			}
		})
	}
}

// The release moves the revision of the kinds the per-test tier held, and
// of no kind only a kept tier holds.
func TestReleaseSetMocksMovesThePerTestKinds(t *testing.T) {
	m := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(m.Close)
	const perTest, startupOnly models.Kind = "release-per-test", "release-startup-only"
	pt := newMockForTest("pt", time.Unix(1, 0), models.LifetimePerTest)
	pt.Kind = perTest
	st := newMockForTest("st", time.Unix(2, 0), models.LifetimePerTest)
	st.Kind = startupOnly
	m.treesMu.Lock()
	m.filteredByKind = map[models.Kind]*TreeDb{perTest: NewTreeDb(customComparator)}
	m.filteredByKind[perTest].insert(pt.TestModeInfo, pt)
	m.startup.insert(st.TestModeInfo, st)
	m.treesMu.Unlock()
	ptRev, stRev := m.RevisionByKind(perTest), m.RevisionByKind(startupOnly)
	m.ReleaseSetMocks()
	if m.RevisionByKind(perTest) == ptRev {
		t.Error("released the per-test tier without moving its kind's revision")
	}
	if m.RevisionByKind(startupOnly) != stRev {
		t.Error("moved the revision of a kind only the kept start-up tier holds")
	}
}

// windowOf is m's test window as a call is routed by it.
func windowOf(m *MockManager) string {
	m.windowMu.RLock()
	defer m.windowMu.RUnlock()
	return fmt.Sprintf("%v..%v scope=%v active=%v", m.windowStart, m.windowEnd, m.scopeOpen, m.windowActiveLocked())
}

// A carry-over mock of the released per-test tier (a delivery the set's last
// test caused) is parked for the next staging to offer, as closing the
// window parks it; a per-test mock that is not one goes with the tier.
func TestReleaseSetMocksParksThePerTestTiersCarryOver(t *testing.T) {
	defer models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool { return m.Name == "push-1" })()
	m := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	t.Cleanup(m.Close)
	base := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
	push := newMockForTest("push-1", base.Add(time.Second), models.LifetimePerTest)
	plain := newMockForTest("pt-0", base.Add(2*time.Second), models.LifetimePerTest)
	m.SetMocksWithWindow([]*models.Mock{push, plain}, nil, base, base.Add(5*time.Second))
	if f, _ := m.GetFilteredMocks(); len(f) != 2 {
		t.Fatalf("the per-test tier holds %d mocks, want both", len(f))
	}
	m.ReleaseSetMocks()
	m.swapMu.Lock()
	var parked []string
	for _, mk := range m.closedCarryOver {
		parked = append(parked, mk.Name)
	}
	m.swapMu.Unlock()
	if !slices.Equal(parked, []string{"push-1"}) {
		t.Fatalf("parked %v for the next staging, want the carry-over push-1 alone", parked)
	}
}
