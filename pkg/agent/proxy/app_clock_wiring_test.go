package proxy

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

// TestAppClockWiring_PreManagerThroughProxyMockAndDynamicVal exercises the
// production startup order where Proxy.SetAppClock runs before Proxy.Mock
// creates the MockManager, across both provenswitch modes and across a second
// Proxy.Mock test-set reuse (ResetForReplaySession), verifying that
// DynamicValOptions.Now and dynamicval.MatchValue observe the frozen app clock
// and zone rather than falling back to host wall time.
func TestAppClockWiring_PreManagerThroughProxyMockAndDynamicVal(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	recAt := time.Date(2020, 5, 15, 10, 0, 0, 0, time.UTC)
	frozenUTC := time.Date(2021, 7, 20, 10, 0, 0, 0, time.UTC)
	frozenNow := frozenUTC.In(ist) // 2021-07-20 15:30:00 +0530 IST

	for _, proven := range []bool{false, true} {
		name := "proven_off"
		if proven {
			name = "proven_on"
		}
		t.Run(name, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			dm, err := NewDiskMocks(zap.NewNop())
			if err != nil {
				t.Fatalf("NewDiskMocks: %v", err)
			}
			defer func() { _ = dm.Close() }()
			if err := dm.Add(&models.Mock{
				Name: "m-clock-1",
				Kind: models.HTTP,
				Spec: models.MockSpec{
					HTTPReq:  &models.HTTPReq{Method: "POST", URL: "http://svc/ts", Body: `{"at":"2020-05-15T10:00:00Z"}`},
					HTTPResp: &models.HTTPResp{StatusCode: 200, Body: `{"ok":true}`},
				},
			}); err != nil {
				t.Fatalf("dm.Add: %v", err)
			}

			p := New(zap.NewNop(), fakeDestInfo{}, config.New())
			p.nsswitchData = []byte("preseeded-by-test")
			p.appZone = ist

			// Set app clock (returning UTC) BEFORE Proxy.Mock creates the
			// MockManager; appClockWithZone must wrap it into p.appZone (IST).
			p.SetAppClock(func(time.Time) (time.Time, bool) { return frozenUTC, true })

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true}); err != nil {
				t.Fatalf("first Proxy.Mock: %v", err)
			}
			t.Cleanup(func() {
				if mm := p.getMockManager(); mm != nil {
					mm.Close()
				}
			})

			checkClockAndDynamicVal := func(phase string) {
				t.Helper()
				mm := p.getMockManager()
				if mm == nil {
					t.Fatalf("%s: expected MockManager after Proxy.Mock", phase)
				}
				if err := p.SetRecordedAll(dm.RangeAll); err != nil {
					t.Fatalf("%s: SetRecordedAll: %v", phase, err)
				}
				if err := p.SetMocksWithWindow(ctx, nil, nil, models.BaseTime, time.Now()); err != nil {
					t.Fatalf("%s: SetMocksWithWindow: %v", phase, err)
				}
				mm.ServeExactPool(models.PoolKeyNone, nil)

				opts := integrations.DynamicValOptions(mm, recAt)
				if opts.IndexIncomplete {
					t.Fatalf("%s: unexpected IndexIncomplete=true", phase)
				}
				if !opts.Now.Equal(frozenNow) || opts.Now.Location().String() != "IST" {
					t.Fatalf("%s: opts.Now = %v (%s), want %v (IST)", phase, opts.Now, opts.Now.Location(), frozenNow)
				}
				kind, ok := dynamicval.MatchValue("2020-05-15T10:00:00Z", "2021-07-20T10:00:00Z", opts)
				if !ok || kind != dynamicval.KindTimestamp {
					t.Fatalf("%s: dynamicval.MatchValue = (%v, %v), want (KindTimestamp, true)", phase, kind, ok)
				}
			}

			checkClockAndDynamicVal("first_mock_session")

			// A second test set reuses the MockManager via ResetForReplaySession;
			// the pre-manager app clock must remain active.
			if err := p.Mock(ctx, models.OutgoingOptions{Mocking: true, StartsTestSet: true}); err != nil {
				t.Fatalf("second Proxy.Mock: %v", err)
			}
			checkClockAndDynamicVal("reused_mock_session")
		})
	}
}

// TestAppClockWiring_UpdateClearReplaceAndWorkers verifies the full lifecycle
// of Proxy.SetAppClock across:
//   - pre-manager set -> first MockManager and ServeInstance worker
//   - post-creation update -> active MockManager, active worker, and later worker
//   - replacing MockManager -> new MockManager inherits current clock
//   - clearing clock (nil) -> clears frozen clock (or falls back to zone-only)
//   - nil Proxy safety and preserving direct MockManager.SetAppClock when Proxy
//     has neither clock nor zone.
func TestAppClockWiring_UpdateClearReplaceAndWorkers(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2022, 1, 10, 12, 0, 0, 0, ist)
	t2 := time.Date(2023, 3, 15, 18, 45, 0, 0, ist)

	// Nil receiver must never panic.
	var nilProxy *Proxy
	nilProxy.SetAppClock(func(time.Time) (time.Time, bool) { return t1, true })

	for _, proven := range []bool{false, true} {
		name := "proven_off"
		if proven {
			name = "proven_on"
		}
		t.Run(name, func(t *testing.T) {
			provenswitch.Pin(proven)
			t.Cleanup(provenswitch.Unpin)

			p := New(zap.NewNop(), nil, config.New())
			p.appZone = ist
			p.SetAppClock(func(time.Time) (time.Time, bool) { return t1, true })

			mm1 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mm1.Close()
			p.setMockManager(mm1)

			assertClock := func(label string, db integrations.MockMemDb, want time.Time) {
				t.Helper()
				got := integrations.DynamicValOptions(db, recAt).Now
				if !got.Equal(want) || got.Location().String() != "IST" {
					t.Fatalf("%s: got %v (%s), want %v (IST)", label, got, got.Location(), want)
				}
			}

			assertClock("mm1_pre_manager", mm1, t1)

			if _, err := p.ServeInstance(1); err != nil {
				t.Fatalf("ServeInstance(1): %v", err)
			}
			defer func() { _ = p.StopServingInstance(1) }()
			wm1 := p.instanceManager(1)
			assertClock("wm1_inherits_t1", wm1, t1)

			// Update clock after creation: both run manager and active worker update.
			p.SetAppClock(func(time.Time) (time.Time, bool) { return t2, true })
			assertClock("mm1_updated_t2", mm1, t2)
			assertClock("wm1_updated_t2", wm1, t2)

			// A later worker also gets the updated clock.
			if _, err := p.ServeInstance(2); err != nil {
				t.Fatalf("ServeInstance(2): %v", err)
			}
			defer func() { _ = p.StopServingInstance(2) }()
			wm2 := p.instanceManager(2)
			assertClock("wm2_gets_t2", wm2, t2)

			// Replacing MockManager propagates t2 to the replacement manager.
			mm2 := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mm2.Close()
			p.setMockManager(mm2)
			assertClock("mm2_inherits_t2", mm2, t2)

			// Clearing clock on a Proxy with appZone reverts to live wall clock in IST.
			p.SetAppClock(nil)
			clearedNow := integrations.DynamicValOptions(mm2, recAt).Now
			if clearedNow.Equal(t2) || clearedNow.Location().String() != "IST" {
				t.Fatalf("cleared with zone: got %v (%s), want non-frozen IST wall time", clearedNow, clearedNow.Location())
			}

			// Clearing clock on a Proxy with no appZone clears AppClockNow completely.
			pNoZone := &Proxy{logger: zap.NewNop()}
			mmNoZone := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mmNoZone.Close()
			pNoZone.SetAppClock(func(time.Time) (time.Time, bool) { return t1, true })
			pNoZone.setMockManager(mmNoZone)
			if got, ok := mmNoZone.AppClockNow(time.Now()); !ok || !got.Equal(t1) {
				t.Fatalf("no-zone pre-manager clock: got (%v, %v), want (%v, true)", got, ok, t1)
			}
			pNoZone.SetAppClock(nil)
			if got, ok := mmNoZone.AppClockNow(time.Now()); ok {
				t.Fatalf("no-zone after SetAppClock(nil): got (%v, true), want (_, false)", got)
			}

			// Attaching a MockManager with its own clock to a Proxy with neither
			// clock nor zone preserves the manager's direct clock.
			pEmpty := &Proxy{logger: zap.NewNop()}
			mmDirect := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
			defer mmDirect.Close()
			mmDirect.SetAppClock(func(time.Time) (time.Time, bool) { return t1, true })
			pEmpty.setMockManager(mmDirect)
			if got, ok := mmDirect.AppClockNow(time.Now()); !ok || !got.Equal(t1) {
				t.Fatalf("direct manager clock wiped by empty Proxy: got (%v, %v), want (%v, true)", got, ok, t1)
			}
		})
	}
}

// TestAppClockWiring_MultipleProxiesAndConcurrentRace verifies that multiple
// Proxy instances remain isolated and that concurrent SetAppClock and
// setMockManager calls are race-free and never lose the latest clock on the
// installed MockManager.
func TestAppClockWiring_MultipleProxiesAndConcurrentRace(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	est := time.FixedZone("EST", -5*3600)
	frozenA := time.Date(2022, 6, 1, 9, 0, 0, 0, ist)
	frozenB := time.Date(2024, 8, 2, 14, 0, 0, 0, est)
	recAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	pA := &Proxy{logger: zap.NewNop(), appZone: ist}
	pB := &Proxy{logger: zap.NewNop(), appZone: est}
	pA.SetAppClock(func(time.Time) (time.Time, bool) { return frozenA, true })
	pB.SetAppClock(func(time.Time) (time.Time, bool) { return frozenB, true })

	mmA := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	mmB := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())
	defer mmA.Close()
	defer mmB.Close()
	pA.setMockManager(mmA)
	pB.setMockManager(mmB)

	gotA := integrations.DynamicValOptions(mmA, recAt).Now
	gotB := integrations.DynamicValOptions(mmB, recAt).Now
	if !gotA.Equal(frozenA) || gotA.Location().String() != "IST" {
		t.Fatalf("proxy A clock = %v (%s), want %v (IST)", gotA, gotA.Location(), frozenA)
	}
	if !gotB.Equal(frozenB) || gotB.Location().String() != "EST" {
		t.Fatalf("proxy B clock = %v (%s), want %v (EST)", gotB, gotB.Location(), frozenB)
	}

	// Repeated concurrent race between SetAppClock and setMockManager: after
	// both goroutines complete, the installed MockManager MUST observe the
	// clock that was set (never lost in the gap between Store and swap).
	for round := 0; round < 200; round++ {
		p := &Proxy{logger: zap.NewNop(), appZone: ist}
		want := frozenA.Add(time.Duration(round) * time.Minute)
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.NewNop())

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			p.SetAppClock(func(time.Time) (time.Time, bool) { return want, true })
		}()
		go func() {
			defer wg.Done()
			<-start
			p.setMockManager(mm)
		}()
		close(start)
		wg.Wait()

		got, ok := mm.AppClockNow(time.Now())
		mm.Close()
		if !ok || !got.Equal(want) || got.Location().String() != "IST" {
			t.Fatalf("round %d: concurrent SetAppClock/setMockManager lost clock: got (%v, %v), want (%v IST, true)",
				round, got, ok, want)
		}
	}
}
