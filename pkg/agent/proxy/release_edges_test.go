package proxy

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// The edges of a served set's release (ReleaseSetMocks) as a replay that
// keeps the application and the agent alive across sets drives them: the
// application's calls before the next set's staging, an upload refused part
// way after the release (the set goes on), a worker started meanwhile, a
// pass-2 unfiltered window, and the next set's staging. What can answer a
// call before the next staging stays, and with it what a staging may keep.
func TestReleaseEdgeCases(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
	mock := func(name string, at time.Time, lifetime models.Lifetime) *models.Mock {
		mk := newMockForTest(name, at, lifetime)
		mk.TestModeInfo.LifetimeDerived = true
		mk.TestModeInfo.IsFiltered = lifetime == models.LifetimePerTest
		return mk
	}
	type set struct {
		boot, session []*models.Mock
		test          func(k int) []*models.Mock
	}
	newSet := func(prefix string, base time.Time) set {
		return set{
			boot:    []*models.Mock{mock(prefix+"boot-0", base.Add(-10*time.Second), models.LifetimePerTest), mock(prefix+"boot-1", base.Add(-9*time.Second), models.LifetimePerTest)},
			session: []*models.Mock{mock(prefix+"cfg-0", base.Add(-time.Hour), models.LifetimeSession), mock(prefix+"cfg-1", base.Add(-time.Hour+time.Second), models.LifetimeSession)},
			test: func(k int) []*models.Mock {
				return []*models.Mock{mock(fmt.Sprintf("%spt-%d", prefix, k), base.Add(time.Duration(k)*10*time.Second+time.Second), models.LifetimePerTest)}
			},
		}
	}
	window := func(base time.Time, k int) (time.Time, time.Time) {
		s := base.Add(time.Duration(k) * 10 * time.Second)
		return s, s.Add(5 * time.Second)
	}
	names := func(ms []*models.Mock, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range ms {
			out = append(out, m.Name)
		}
		slices.Sort(out)
		return out
	}
	of := func(ms []*models.Mock) []string { return names(ms, nil) }
	tiers := func(m *MockManager) (startup, session []string) {
		t.Helper()
		return names(m.GetStartupMocks()), names(m.GetUnFilteredMocks())
	}
	// staged is a proxy serving s: its start staged, then two of its tests,
	// the second keeping the start-up and session tiers as the agent asks.
	staged := func(t *testing.T, s set) *Proxy {
		t.Helper()
		p := testProxy(t)
		p.mockManager = p.shareWindows(NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop()))
		t.Cleanup(p.mockManager.Close)
		p.SeedStartupCutoff(base)
		if err := p.SetMocksWithWindow(ctx, s.boot, s.session, models.BaseTime, base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		// A test's full staging carries the start-up band, as the agent's.
		s0, e0 := window(base, 0)
		if err := p.SetMocksWithWindow(ctx, append(slices.Clone(s.boot), s.test(0)...), s.session, s0, e0); err != nil {
			t.Fatal(err)
		}
		s1, e1 := window(base, 1)
		if err := p.SetMocksWithWindowRetainingStartup(ctx, s.test(1), s.session, s1, e1, true); err != nil {
			t.Fatalf("the set's second test does not retain its tiers: %v", err)
		}
		if st, se := tiers(p.mockManager); !slices.Equal(st, of(s.boot)) || !slices.Equal(se, of(s.session)) {
			t.Fatalf("staged set serves start-up %v and session %v, want %v and %v", st, se, of(s.boot), of(s.session))
		}
		return p
	}
	served := newSet("", base)

	t.Run("a call before the next set's staging", func(t *testing.T) {
		p := staged(t, served)
		p.ReleaseSetMocks()
		st, se := tiers(p.mockManager)
		if !slices.Equal(st, of(served.boot)) || !slices.Equal(se, of(served.session)) {
			t.Fatalf("after the release a call finds start-up %v and session %v, want %v and %v", st, se, of(served.boot), of(served.session))
		}
	})

	// The upload of the next set is refused part way: the set's corpus stays
	// published and its next test is staged as the agent stages it, keeping
	// the start-up tier (and the session tier, or staging that again).
	for _, keepSession := range []bool{true, false} {
		t.Run(fmt.Sprintf("an upload refused part way, then the set's next test keeping the session tier %v", keepSession), func(t *testing.T) {
			p := staged(t, served)
			p.ReleaseSetMocks()
			s2, e2 := window(base, 2)
			if err := p.SetMocksWithWindowRetainingStartup(ctx, served.test(2), served.session, s2, e2, keepSession); err != nil {
				t.Fatalf("the kept tiers are refused: %v", err)
			}
			if st, se := tiers(p.mockManager); !slices.Equal(st, of(served.boot)) || !slices.Equal(se, of(served.session)) {
				t.Fatalf("the set's next test is served start-up %v and session %v, want %v and %v", st, se, of(served.boot), of(served.session))
			}
			s3, e3 := window(base, 3)
			if err := p.SetMocksWithWindowRetainingStartup(ctx, served.test(3), served.session, s3, e3, true); err != nil {
				t.Fatalf("the test after it does not retain the tiers staged again: %v", err)
			}
		})
	}

	t.Run("a worker started before the next set's staging", func(t *testing.T) {
		p := staged(t, served)
		p.ReleaseSetMocks()
		if _, err := p.ServeInstance(7); err != nil {
			t.Fatal(err)
		}
		worker := p.instances.mgrs[7]
		t.Cleanup(worker.Close)
		st, se := tiers(worker)
		if !slices.Equal(st, of(served.boot)) || !slices.Equal(se, of(served.session)) {
			t.Fatalf("the worker serves start-up %v and session %v, want %v and %v", st, se, of(served.boot), of(served.session))
		}
	})

	t.Run("a pass-2 unfiltered window", func(t *testing.T) {
		p := staged(t, served)
		disk, err := NewDiskMocksWithBudget(zap.NewNop(), 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetSortByReqTime()
		for _, m := range served.session {
			if err := disk.Add(m.DeepCopy()); err != nil {
				t.Fatal(err)
			}
		}
		disk.Finalize()
		win, err := NewUnfilteredWindow(disk, 64<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.SetUnfilteredWindow(win); err != nil {
			t.Fatal(err)
		}
		p.ReleaseSetMocks()
		if p.mockManager.ActiveUnfilteredWindow() != win || !p.CanRetainUnfiltered() {
			t.Fatalf("after the release the window is attached %v and the session tier retainable %v, want both kept", p.mockManager.ActiveUnfilteredWindow() == win, p.CanRetainUnfiltered())
		}
	})

	// The next set's staging serves that set alone, as a proxy that never
	// served the last one serves it after the same staging.
	t.Run("the next set's staging", func(t *testing.T) {
		nextBase := base.Add(time.Hour)
		next := newSet("next-", nextBase)
		stageNext := func(p *Proxy) {
			t.Helper()
			p.mockManager.ResetForReplaySession()
			p.SeedStartupCutoff(nextBase)
			if err := p.SetMocksWithWindow(ctx, next.boot, next.session, models.BaseTime, nextBase.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		p := staged(t, served)
		p.ReleaseSetMocks()
		stageNext(p)
		fresh := testProxy(t)
		fresh.mockManager = fresh.shareWindows(NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop()))
		t.Cleanup(fresh.mockManager.Close)
		stageNext(fresh)
		st, se := tiers(p.mockManager)
		wst, wse := tiers(fresh.mockManager)
		if !slices.Equal(st, wst) || !slices.Equal(se, wse) {
			t.Fatalf("the next set is served start-up %v and session %v, want %v and %v as on a fresh proxy", st, se, wst, wse)
		}
	})
}

// A release runs while tests are staged, calls are served by the tiers it
// swaps and test windows close, under the locks a staging takes, so the race
// detector sees no unsynchronised access between them.
func TestReleaseSetMocksRacesStagings(t *testing.T) {
	// Carry-over on, so the release parks mocks where closing a window does.
	defer models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool { return true })()
	ctx := context.Background()
	base := time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
	p := testProxy(t)
	p.mockManager = p.shareWindows(NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop()))
	t.Cleanup(p.mockManager.Close)
	session := []*models.Mock{newMockForTest("cfg-0", base.Add(-time.Hour), models.LifetimeSession)}
	if err := p.SetMocksWithWindow(ctx, nil, session, models.BaseTime, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for k := 0; k < 50; k++ {
			s := base.Add(time.Duration(k) * time.Second)
			_ = p.SetMocksWithWindow(ctx, []*models.Mock{newMockForTest(fmt.Sprintf("pt-%d", k), s.Add(time.Millisecond), models.LifetimePerTest)}, session, s, s.Add(500*time.Millisecond))
		}
	}()
	read := make(chan struct{})
	go func() { // calls served by the tiers, and test windows closed, as the release runs
		defer close(read)
		for k := 0; k < 200; k++ {
			_, _ = p.mockManager.GetFilteredMocks()
			_, _ = p.mockManager.GetUnFilteredMocks()
			p.mockManager.CloseActiveTestWindow()
		}
	}()
	for k := 0; k < 50; k++ {
		p.ReleaseSetMocks()
	}
	<-done
	<-read
}
