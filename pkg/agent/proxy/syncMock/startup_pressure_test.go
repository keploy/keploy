package manager

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils/stall"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func startupTestMock(rec, name string, at time.Time, bodyBytes int) *models.Mock {
	return &models.Mock{
		Kind:         models.HTTP,
		Name:         name,
		ConnectionID: "c1",
		Spec: models.MockSpec{
			Metadata: map[string]string{
				models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				"rec":                      rec,
			},
			HTTPReq: &models.HTTPReq{
				Method: "GET",
				URL:    "/boot/" + name,
				Body:   strings.Repeat("x", bodyBytes),
			},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

func startDrainChannel(t *testing.T, m *SyncMockManager, capCh int) (chan *models.Mock, *[]*models.Mock, *sync.Mutex, func()) {
	t.Helper()
	ch := make(chan *models.Mock, capCh)
	var mu sync.Mutex
	var got []*models.Mock
	done := make(chan struct{})
	exited := make(chan struct{})
	m.SetOutputChannel(ch)
	go func() {
		defer close(exited)
		for {
			select {
			case mk, ok := <-ch:
				if !ok {
					return
				}
				mu.Lock()
				got = append(got, mk)
				mu.Unlock()
			case <-done:
				return
			}
		}
	}()
	return ch, &got, &mu, func() {
		close(done)
		<-exited
	}
}

func waitZeroStartupHeld(t *testing.T, m *SyncMockManager) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if m.StartupPressureHeldBytes() == 0 && StartupPressureProcessHeldBytes() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("startup held bytes did not drain to 0: mgr=%d proc=%d",
		m.StartupPressureHeldBytes(), StartupPressureProcessHeldBytes())
}

// TestStartupMockPreservedDuringEarlyMemoryPressurePause proves that both
// pre-first-request boot calls and startup-window (< StartupMockTestCaseWindow)
// calls survive an early memory-pressure pause, deliver in arrival order, and
// release their held bytes back to 0 once drained.
func TestStartupMockPreservedDuringEarlyMemoryPressurePause(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	t.Run("boot_calls_before_first_request", func(t *testing.T) {
		m := New(zap.NewNop())
		_, got, gotMu, stop := startDrainChannel(t, m, 256)
		defer stop()

		m.StartRecordSession()
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		for i := 0; i < 10; i++ {
			mk := startupTestMock("", fmt.Sprintf("boot-%d", i), time.Now(), 512)
			if drop := m.AddMock(mk); drop.Dropped() {
				t.Fatalf("boot mock %d dropped during early pressure pause: %s", i, drop)
			}
		}
		m.SetMemoryPressure(false)
		waitZeroStartupHeld(t, m)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			gotMu.Lock()
			n := len(*got)
			gotMu.Unlock()
			if n == 10 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		gotMu.Lock()
		defer gotMu.Unlock()
		if len(*got) != 10 {
			t.Fatalf("delivered %d/10 boot mocks", len(*got))
		}
		for i, mk := range *got {
			want := fmt.Sprintf("/boot/boot-%d", i)
			if mk.Spec.HTTPReq.URL != want {
				t.Fatalf("mock[%d] URL=%q, want %q (arrival order broken)", i, mk.Spec.HTTPReq.URL, want)
			}
		}
	})

	t.Run("startup_window_buffered_when_outchan_unbound_and_explicit_startup_tag", func(t *testing.T) {
		m := New(zap.NewNop())
		m.StartRecordSession()
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		for i := 0; i < 8; i++ {
			mk := startupTestMock("", fmt.Sprintf("init-%d", i), time.Now(), 512)
			if drop := m.AddMock(mk); drop.Dropped() {
				t.Fatalf("startup-window mock %d dropped during early pause: %s", i, drop)
			}
		}
		if m.StartupPressureHeldBytes() <= 0 || StartupPressureProcessHeldBytes() <= 0 {
			t.Fatalf("expected non-zero held bytes while buffered: mgr=%d proc=%d",
				m.StartupPressureHeldBytes(), StartupPressureProcessHeldBytes())
		}

		_, got, gotMu, stop := startDrainChannel(t, m, 256)
		defer stop()
		m.FlushOwnedWindows()
		m.SetMemoryPressure(false)
		waitZeroStartupHeld(t, m)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			gotMu.Lock()
			n := len(*got)
			gotMu.Unlock()
			if n == 8 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		gotMu.Lock()
		defer gotMu.Unlock()
		if len(*got) != 8 {
			t.Fatalf("delivered %d/8 startup-window mocks", len(*got))
		}
	})
}

// TestEarlyPauseOverBudgetStillRecordsPostPauseTestCases verifies that an
// over-budget startup-pressure pause (6,000 mocks > per-dest cap) drops only
// excess mocks without opening an open-ended shared orphan span, so 50/50
// post-pause test cases record identically to main and held bytes drain to 0.
func TestEarlyPauseOverBudgetStillRecordsPostPauseTestCases(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	for _, n := range []int{200, 6000} {
		t.Run(fmt.Sprintf("mocks=%d", n), func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			m := New(zap.New(core))
			_, _, _, stop := startDrainChannel(t, m, 2048)
			defer stop()

			m.StartRecordSession()
			m.SetMemoryPressure(true)
			time.Sleep(2 * time.Millisecond)

			dropped := 0
			for i := 0; i < n; i++ {
				if m.AddMock(startupTestMock("", fmt.Sprintf("m-%d", i), time.Now(), 4096)).Dropped() {
					dropped++
				}
			}
			m.FlushOwnedWindows()
			m.SetMemoryPressure(false)
			time.Sleep(5 * time.Millisecond)
			waitZeroStartupHeld(t, m)

			if n == 200 && dropped != 0 {
				t.Fatalf("n=200 (within 256-mock / 8 MiB cap) dropped %d mocks, want 0", dropped)
			}
			if n == 6000 && dropped == 0 {
				t.Fatalf("n=6000 (~27 MiB > 8 MiB per-dest cap) dropped 0 mocks, expected cap enforcement")
			}

			sent := 0
			for i := 0; i < 50; i++ {
				s := time.Now()
				if m.AddMock(startupTestMock("", fmt.Sprintf("after-%d", i), s, 100)).Dropped() {
					t.Errorf("post-pause mock %d dropped", i)
				}
				time.Sleep(time.Millisecond)
				e := time.Now()
				name := fmt.Sprintf("test-%d", i)
				m.ResolveRange(s, e, name, true, false)
				if p, _ := m.WasPressureActiveInWindow(s, e); p {
					t.Errorf("pause reached post-pause test %d", i)
				}
				if o, _ := m.WasMockOrphanedInWindow(s, e); !o && m.SendingTestCase(name, s, e) {
					sent++
				}
			}
			if sent != 50 {
				t.Fatalf("n=%d: post-pause test cases sent=%d/50, want 50/50 (must never open shared orphan span)", n, sent)
			}
			if n == 6000 {
				errs := logs.FilterLevelExact(zapcore.ErrorLevel).All()
				if len(errs) == 0 {
					t.Fatalf("expected ERROR log on over-budget startup drop")
				}
				for _, entry := range errs {
					ns, _ := entry.ContextMap()["next_step"].(string)
					if !strings.Contains(ns, "memory limit") {
						t.Fatalf("wrong next_step=%q, want memory limit guidance", ns)
					}
					if strings.Contains(ns, "client that reads the agent's mocks keeps up") {
						t.Fatalf("must not emit reader-throughput lossNextStep on memory pressure drop")
					}
				}
			}
		})
	}
}

// TestDaemonSetNodeManagerSeveralAppsAcrossManyPauses mirrors a long-lived
// DaemonSet node manager (syncMock.Get()) where Apps A and B record across 6
// pauses while Pod C boots (both unknown "" and known "C"), proving:
//  1. Held bytes return to 0 after each drained pause (never a lifetime counter).
//  2. Both within-budget (1000 mocks/pause) and hostile over-budget (6000
//     mocks/pause) pauses NEVER harm App A or App B (20/20 every pause).
func TestDaemonSetNodeManagerSeveralAppsAcrossManyPauses(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	for _, tc := range []struct {
		name  string
		rec   string
		count int
	}{
		{"known_dest_within_budget", "C", 40},
		{"known_dest_over_budget", "C", 6000},
		{"unknown_dest_over_budget", "", 6000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(zap.NewNop())
			_, _, _, stop := startDrainChannel(t, m, 2048)
			defer stop()
			m.SetDestinationOf(func(mk *models.Mock) string { return mk.Spec.Metadata["rec"] }, func() string { return "" })
			m.StartRecordSession()
			m.SetFirstRequestSignaled()

			sendApp := func(app string) int {
				sent := 0
				for i := 0; i < 20; i++ {
					s := time.Now()
					time.Sleep(time.Millisecond)
					if SendTestCaseOf([]*SyncMockManager{m}, app, fmt.Sprintf("%s-%d", app, s.UnixNano()), s, time.Now(), func() bool { return true }) {
						sent++
					}
				}
				return sent
			}

			if a, b := sendApp("A"), sendApp("B"); a != 20 || b != 20 {
				t.Fatalf("baseline before pauses: A=%d/20 B=%d/20", a, b)
			}

			for p := 1; p <= 6; p++ {
				m.SetMemoryPressure(true)
				time.Sleep(2 * time.Millisecond)
				dropped := 0
				for i := 0; i < tc.count; i++ {
					if m.AddMock(startupTestMock(tc.rec, fmt.Sprintf("c-%d-%d", p, i), time.Now(), 4096)).Dropped() {
						dropped++
					}
				}
				m.FlushOwnedWindows()
				m.SetMemoryPressure(false)
				time.Sleep(5 * time.Millisecond)
				waitZeroStartupHeld(t, m)

				if tc.count == 40 && dropped != 0 {
					t.Fatalf("pause %d: dropped %d mocks at count=40 (budget leaked across pauses!)", p, dropped)
				}
				a, b := sendApp("A"), sendApp("B")
				if a != 20 || b != 20 {
					t.Fatalf("pause %d: Apps A/B harmed by pod C pause: A=%d/20 B=%d/20", p, a, b)
				}
				if m.StartupPressureDropped("A") != 0 || m.StartupPressureDropped("B") != 0 {
					t.Fatalf("pause %d: sibling drop counters non-zero: A=%d B=%d", p, m.StartupPressureDropped("A"), m.StartupPressureDropped("B"))
				}
			}
		})
	}
}

// TestStartupPressureBudgetReleasedOnEveryExitPath verifies the exact held-byte
// conservation invariant (mgr == 0 && proc == 0) across every exit path.
func TestStartupPressureBudgetReleasedOnEveryExitPath(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	t.Run("direct_send_delivered_and_output_closed", func(t *testing.T) {
		m := New(zap.NewNop())
		ch := make(chan *models.Mock, 8)
		m.SetOutputChannel(ch)
		m.StartRecordSession()
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		// Sync delivery releases immediately.
		if d := m.AddMock(startupTestMock("", "direct-1", time.Now(), 1024)); d.Dropped() {
			t.Fatalf("direct-1 dropped: %s", d)
		}
		<-ch
		waitZeroStartupHeld(t, m)

		// Closed output channel under pressure returns MockDroppedUnderPressure
		// (matching main), never invokes OnDrop, and never leaks a reservation.
		var closedOnDrop atomic.Int64
		m.OnDrop(func(*models.Mock) { closedOnDrop.Add(1) })
		m.CloseOutChan()
		if d := m.AddMock(startupTestMock("", "direct-closed", time.Now(), 1024)); d != MockDroppedUnderPressure {
			t.Fatalf("got %s, want MockDroppedUnderPressure", d)
		}
		if closedOnDrop.Load() != 0 {
			t.Fatalf("closed output channel under pressure invoked OnDrop %d times, want 0", closedOnDrop.Load())
		}
		waitZeroStartupHeld(t, m)
	})

	t.Run("buffered_released_by_ResolveRange_DeleteMocksStrictlyBefore_EndRecording", func(t *testing.T) {
		// ResolveRange path (explicitly tagged startup mock buffered in m.buffer).
		m1 := New(zap.NewNop())
		_, _, _, stop1 := startDrainChannel(t, m1, 64)
		defer stop1()
		m1.StartRecordSession()
		m1.SetFirstRequestSignaled()
		m1.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		t0 := time.Now()
		mk1 := startupTestMock("", "res-1", t0, 1024)
		mk1.TestModeInfo.IsStartup = true
		_ = m1.AddMock(mk1)
		if m1.StartupPressureHeldBytes() <= 0 {
			t.Fatalf("expected non-zero held bytes before ResolveRange")
		}
		m1.ResolveRange(t0.Add(-time.Second), t0.Add(time.Second), "test-1", true, false)
		waitZeroStartupHeld(t, m1)

		// DeleteMocksStrictlyBefore path.
		m2 := New(zap.NewNop())
		_, _, _, stop2 := startDrainChannel(t, m2, 64)
		defer stop2()
		m2.StartRecordSession()
		m2.SetFirstRequestSignaled()
		m2.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		t1 := time.Now()
		mk2 := startupTestMock("", "del-1", t1, 1024)
		mk2.TestModeInfo.IsStartup = true
		_ = m2.AddMock(mk2)
		m2.DeleteMocksStrictlyBefore(t1.Add(time.Second))
		waitZeroStartupHeld(t, m2)

		// EndRecording path (unwired output channel -> cleared from m.buffer).
		m3 := New(zap.NewNop())
		m3.StartRecordSession()
		m3.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		_ = m3.AddMock(startupTestMock("", "end-1", time.Now(), 1024))
		if m3.StartupPressureHeldBytes() <= 0 {
			t.Fatalf("expected non-zero held bytes before EndRecording")
		}
		m3.EndRecording()
		waitZeroStartupHeld(t, m3)
	})

	t.Run("StartRecordSession_clears_drops_keeps_held_until_drained", func(t *testing.T) {
		m := New(zap.NewNop())
		m.startupDestCapOverride = 4096
		m.StartRecordSession()
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		_ = m.AddMock(startupTestMock("", "keep-1", time.Now(), 2048))
		_ = m.AddMock(startupTestMock("", "drop-over", time.Now(), 8192))
		heldBefore := m.StartupPressureHeldBytes()
		if heldBefore <= 0 || m.StartupPressureDropped("") == 0 {
			t.Fatalf("expected held>0 (%d) and dropped>0 (%d)", heldBefore, m.StartupPressureDropped(""))
		}

		// StartRecordSession clears drop counter but keeps held bytes intact!
		m.StartRecordSession()
		if m.StartupPressureDropped("") != 0 {
			t.Fatalf("StartRecordSession must clear startupDroppedByDest, got %d", m.StartupPressureDropped(""))
		}
		if m.StartupPressureHeldBytes() != heldBefore || StartupPressureProcessHeldBytes() != heldBefore {
			t.Fatalf("StartRecordSession must keep held bytes until mocks drain: mgr=%d proc=%d want=%d",
				m.StartupPressureHeldBytes(), StartupPressureProcessHeldBytes(), heldBefore)
		}
		m.EndRecording()
		waitZeroStartupHeld(t, m)
	})

	t.Run("queued_delivery_stall_giveup_and_output_full", func(t *testing.T) {
		// 1. Queued delivery via drainer releases held bytes once consumer reads.
		m1 := New(zap.NewNop())
		ch1 := make(chan *models.Mock, 1)
		ch1 <- &models.Mock{Name: "blocker"}
		m1.SetOutputChannel(ch1)
		m1.StartRecordSession()
		m1.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		if d := m1.AddMock(startupTestMock("", "queued-1", time.Now(), 1024)); d != MockTaken {
			t.Fatalf("queued-1 got %s, want MockTaken", d)
		}
		if m1.StartupPressureHeldBytes() <= 0 {
			t.Fatalf("expected non-zero held bytes while queued in drainer")
		}
		<-ch1
		<-ch1
		waitOutQueue(t, m1)
		waitZeroStartupHeld(t, m1)

		// 2. Output-full (MockDroppedOutputFull) releases immediately.
		m2 := New(zap.NewNop())
		ch2 := make(chan *models.Mock, 1)
		ch2 <- &models.Mock{Name: "filler"}
		clk2 := &stall.ManualClock{}
		m2.outClock, m2.outStall = clk2, time.Hour
		m2.SetOutputChannel(ch2)
		processOutQueued.Add(outQueueMaxBytes)
		defer processOutQueued.Add(-outQueueMaxBytes)
		m2.StartRecordSession()
		m2.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		if d := m2.AddMock(startupTestMock("", "in-hand", time.Now(), 1024)); d != MockTaken {
			t.Fatalf("in-hand got %s, want MockTaken", d)
		}
		waitClockPending(t, clk2)
		if d := m2.AddMock(startupTestMock("", "over-byte-bound", time.Now(), 1024)); d != MockDroppedUnderPressure {
			t.Fatalf("over-byte-bound got %s, want MockDroppedUnderPressure", d)
		}
		// Stall give-up on in-hand releases its held bytes too.
		clk2.Advance(2 * time.Hour)
		waitOutQueue(t, m2)
		waitZeroStartupHeld(t, m2)
		<-ch2
	})

	t.Run("held_owed_and_end_stopped_recording", func(t *testing.T) {
		// 1. m.held -> dropHeldBeforeLocked (no owner) releases startup bytes.
		m1 := New(zap.NewNop())
		m1.StartRecordSession()
		m1.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		t1 := time.Now()
		mk1 := startupTestMock("", "held-drop-1", t1, 1024)
		if d := m1.AddMock(mk1); d != MockTaken {
			t.Fatalf("held-drop-1 got %s, want MockTaken", d)
		}
		m1.mu.Lock()
		m1.buffer = nil
		var dt1 dropTally
		m1.holdForClaimLocked(mk1, &dt1, nil)
		_, _ = m1.dropHeldBeforeLocked(t1.Add(time.Second), true, &dt1, false)
		m1.mu.Unlock()
		waitZeroStartupHeld(t, m1)

		// 2. m.held -> fitHoldLocked (pool eviction) releases startup bytes.
		m2 := New(zap.NewNop())
		m2.pool = newHoldPool(1)
		m2.StartRecordSession()
		m2.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		mk2 := startupTestMock("", "held-fit-1", time.Now(), 1024)
		if d := m2.AddMock(mk2); d != MockTaken {
			t.Fatalf("held-fit-1 got %s, want MockTaken", d)
		}
		m2.mu.Lock()
		m2.buffer = nil
		var dt2 dropTally
		m2.holdForClaimLocked(mk2, &dt2, nil)
		_ = m2.fitHoldLocked(&dt2)
		m2.mu.Unlock()
		waitZeroStartupHeld(t, m2)

		// 3. m.owed -> handOwedLocked for a gone recording releases startup bytes.
		m3 := New(zap.NewNop())
		m3.SetOutputChannel(make(chan *models.Mock, 4))
		m3.StartRecordSession()
		m3.SetFirstRequestSignaled()
		m3.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		t3 := time.Now()
		mk3 := startupTestMock("", "owed-gone-1", t3, 1024)
		mk3.TestModeInfo.IsStartup = true
		if d := m3.AddMock(mk3); d != MockTaken {
			t.Fatalf("owed-gone-1 got %s, want MockTaken", d)
		}
		m3.mu.Lock()
		m3.buffer = nil
		m3.owed = append(m3.owed, owedMock{mock: mk3, to: &resolvedWindow{recording: m3.recording - 1}})
		var send []ownedMock
		m3.handOwedLocked(true, &send, nil)
		m3.mu.Unlock()
		waitZeroStartupHeld(t, m3)

		// 4. NoteStop + EndStoppedRecording releases startup bytes held for
		// in-flight open windows (m.held via endStopFoundLocked) and m.owed.
		m4 := New(zap.NewNop())
		m4.StartRecordSession()
		m4.SetMemoryPressure(true)
		time.Sleep(5 * time.Millisecond)
		t4 := time.Now()
		_ = m4.OpenWindow(t4.Add(-3*time.Millisecond), nil)
		mkHeld := startupTestMock("", "stop-held", t4.Add(-2*time.Millisecond), 1024)
		mkOwed := startupTestMock("", "stop-owed", t4.Add(-time.Millisecond), 1024)
		for _, mk := range []*models.Mock{mkHeld, mkOwed} {
			if d := m4.AddMock(mk); d != MockTaken {
				t.Fatalf("%s got %s, want MockTaken", mk.Name, d)
			}
		}
		m4.mu.Lock()
		m4.buffer = nil
		var dt4 dropTally
		m4.holdForClaimLocked(mkHeld, &dt4, nil)
		m4.owed = append(m4.owed, owedMock{mock: mkOwed, to: &resolvedWindow{recording: m4.recording}})
		m4.mu.Unlock()
		if m4.StartupPressureHeldBytes() <= 0 {
			t.Fatalf("expected non-zero held bytes before EndStoppedRecording")
		}
		m4.NoteStop(t4.Add(10 * time.Millisecond))
		m4.EndStoppedRecording()
		waitZeroStartupHeld(t, m4)
	})
}

// TestStartupPressureProcessWideBudgetAcrossManyManagers verifies that 15
// concurrent per-app managers (DaemonSet 1 GiB -> 24 MiB process cap, 8 MiB
// per-dest cap) NEVER exceed the 24 MiB process-wide cap under -race and drain
// cleanly back to 0.
func TestStartupPressureProcessWideBudgetAcrossManyManagers(t *testing.T) {
	ResetStartupPressureLimits()
	SetStartupPressureLimit(24 << 20)
	t.Cleanup(ResetStartupPressureLimits)

	const numMgrs = 15
	mgrs := make([]*SyncMockManager, numMgrs)
	for i := 0; i < numMgrs; i++ {
		m := New(zap.NewNop())
		m.StartRecordSession()
		m.SetMemoryPressure(true)
		mgrs[i] = m
	}
	time.Sleep(2 * time.Millisecond)

	var wg sync.WaitGroup
	var maxObserved atomic.Int64
	for i := 0; i < numMgrs; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			m := mgrs[idx]
			for j := 0; j < 200; j++ {
				_ = m.AddMock(startupTestMock("", fmt.Sprintf("app%d-%d", idx, j), time.Now(), 64<<10))
				cur := StartupPressureProcessHeldBytes()
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
			}
		}(i)
	}
	wg.Wait()

	if maxObserved.Load() > 24<<20 {
		t.Fatalf("process-wide startup held bytes exceeded 24 MiB cap: max=%d", maxObserved.Load())
	}
	if maxObserved.Load() == 0 {
		t.Fatalf("expected non-zero admitted startup bytes across 15 managers")
	}

	for _, m := range mgrs {
		m.EndRecording()
	}
	if got := StartupPressureProcessHeldBytes(); got != 0 {
		t.Fatalf("process-wide held bytes=%d after all managers ended, want 0", got)
	}
}

// TestStartupPressurePerDestinationIsolation proves that one noisy booting
// destination exhausting its 8 MiB per-dest cap cannot starve a quiet sibling
// destination on the same manager.
func TestStartupPressurePerDestinationIsolation(t *testing.T) {
	ResetStartupPressureLimits()
	SetStartupPressureLimit(24 << 20)
	t.Cleanup(ResetStartupPressureLimits)

	m := New(zap.NewNop())
	m.SetDestinationOf(func(mk *models.Mock) string { return mk.Spec.Metadata["rec"] }, func() string { return "" })
	m.StartRecordSession()
	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)

	noisyDrops := 0
	for i := 0; i < 200; i++ {
		if m.AddMock(startupTestMock("noisy", fmt.Sprintf("n-%d", i), time.Now(), 64<<10)).Dropped() {
			noisyDrops++
		}
	}
	if noisyDrops == 0 || m.StartupPressureDropped("noisy") == 0 {
		t.Fatalf("expected noisy dest to hit its 8 MiB per-dest cap")
	}
	if m.StartupPressureDestHeldBytes("noisy") > 8<<20 {
		t.Fatalf("noisy dest held %d > 8 MiB cap", m.StartupPressureDestHeldBytes("noisy"))
	}

	// Quiet sibling destination must still admit mocks up to its own 8 MiB cap.
	quietKept := 0
	for i := 0; i < 50; i++ {
		if !m.AddMock(startupTestMock("quiet", fmt.Sprintf("q-%d", i), time.Now(), 64<<10)).Dropped() {
			quietKept++
		}
	}
	if quietKept != 50 || m.StartupPressureDropped("quiet") != 0 {
		t.Fatalf("quiet sibling starved by noisy dest: kept=%d/50 drops=%d", quietKept, m.StartupPressureDropped("quiet"))
	}

	m.EndRecording()
	waitZeroStartupHeld(t, m)
}

// TestStartupPressureOverBudgetLogAndConservation verifies ERROR log copy,
// next_step, and exact DropBreakdown / OnDrop conservation (zero double-count).
func TestStartupPressureOverBudgetLogAndConservation(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	for _, withOnDrop := range []bool{false, true} {
		t.Run(fmt.Sprintf("onDrop=%v", withOnDrop), func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			m := New(zap.New(core))
			m.startupDestCapOverride = 2048
			var onDropCalls atomic.Int64
			if withOnDrop {
				m.OnDrop(func(*models.Mock) { onDropCalls.Add(1) })
			}

			m.StartRecordSession()
			m.SetMemoryPressure(true)
			time.Sleep(2 * time.Millisecond)

			// Exceed cap on first large mock -> dropped loudly, NEVER calls OnDrop
			// (enterprise's OnDrop opens an open-ended leave-out span for IsStartup
			// drops before the first test case), always counts in PressureDropsCountable.
			drop := m.AddMock(startupTestMock("", "oversized", time.Now(), 8192))
			if drop != MockDroppedUnderPressure {
				t.Fatalf("got %s, want MockDroppedUnderPressure", drop)
			}
			_, pressureDrops, _, _ := m.GetDropStats()
			bd := m.DropBreakdown()
			if pressureDrops != 1 {
				t.Fatalf("pressureDrops=%d, want 1", pressureDrops)
			}
			if onDropCalls.Load() != 0 {
				t.Fatalf("withOnDrop=%v: OnDrop was called %d times on pressure drop; must NEVER call OnDrop (would open endless span in enterprise)",
					withOnDrop, onDropCalls.Load())
			}
			if bd.PressureDropsCountable != 1 {
				t.Fatalf("withOnDrop=%v: PressureDropsCountable=%d, want 1", withOnDrop, bd.PressureDropsCountable)
			}

			// Undelivered mock is never startup-protected and never increments
			// PressureDropsCountable or StartupPressureDropped.
			unread := startupTestMock("", "unread-under-pressure", time.Now(), 512)
			unread.MarkUndelivered()
			if d := m.AddMock(unread); d != MockDroppedUnderPressure {
				t.Fatalf("unread mock got %s, want MockDroppedUnderPressure", d)
			}
			if m.StartupPressureDropped("") != 1 {
				t.Fatalf("unread mock incremented StartupPressureDropped to %d, want 1", m.StartupPressureDropped(""))
			}
			if m.DropBreakdown().PressureDropsCountable != bd.PressureDropsCountable {
				t.Fatalf("unread mock incremented PressureDropsCountable")
			}

			errs := logs.FilterLevelExact(zapcore.ErrorLevel).All()
			if len(errs) != 1 {
				t.Fatalf("expected 1 ERROR log, got %d", len(errs))
			}
			ctx := errs[0].ContextMap()
			if ctx["next_step"] != startupPressureNextStep {
				t.Fatalf("next_step=%v, want %q", ctx["next_step"], startupPressureNextStep)
			}
			if ctx["startup_drop_reason"] != "per-destination startup-pressure byte budget exhausted" {
				t.Fatalf("startup_drop_reason=%v", ctx["startup_drop_reason"])
			}
		})
	}
}

// TestStartupPressureSizesOutsideLockAndSkipsWhenFullOrCeiling verifies that
// mockSize runs strictly outside m.mu (TryLock succeeds) and is completely
// skipped in calm runs, when ceiling is exceeded, or when the process pool is
// already full.
func TestStartupPressureSizesOutsideLockAndSkipsWhenFullOrCeiling(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	m := New(zap.NewNop())
	var sizerCalls atomic.Int64
	var lockHeldDuringSize atomic.Bool
	m.startupMockSizer = func(mk *models.Mock) int64 {
		sizerCalls.Add(1)
		if !m.mu.TryLock() {
			lockHeldDuringSize.Store(true)
		} else {
			m.mu.Unlock()
		}
		return 1024
	}

	m.StartRecordSession()

	// 1. Calm run: 0 sizer calls.
	_ = m.AddMock(startupTestMock("", "calm-1", time.Now(), 512))
	if sizerCalls.Load() != 0 {
		t.Fatalf("calm run invoked sizer %d times, want 0", sizerCalls.Load())
	}

	// 2. Under pressure: sizer runs OUTSIDE m.mu.
	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)
	_ = m.AddMock(startupTestMock("", "press-1", time.Now(), 512))
	if sizerCalls.Load() != 1 {
		t.Fatalf("pressure run invoked sizer %d times, want 1", sizerCalls.Load())
	}
	if lockHeldDuringSize.Load() {
		t.Fatalf("mockSize ran while m.mu was held!")
	}

	// 3. Ceiling exceeded: 0 additional sizer calls, mock dropped.
	SetMemoryCeilingExceeded(true)
	before := sizerCalls.Load()
	if d := m.AddMock(startupTestMock("", "ceil-1", time.Now(), 512)); d != MockDroppedUnderPressure {
		t.Fatalf("ceiling exceeded got %s, want MockDroppedUnderPressure", d)
	}
	if sizerCalls.Load() != before {
		t.Fatalf("ceiling exceeded invoked sizer %d extra times, want 0", sizerCalls.Load()-before)
	}
	SetMemoryCeilingExceeded(false)

	// 4. Process pool already full: 0 additional sizer calls.
	SetStartupPressureLimit(1024) // exact current held size
	before = sizerCalls.Load()
	if d := m.AddMock(startupTestMock("", "full-1", time.Now(), 512)); d != MockDroppedUnderPressure {
		t.Fatalf("full pool got %s, want MockDroppedUnderPressure", d)
	}
	if sizerCalls.Load() != before {
		t.Fatalf("full pool invoked sizer %d extra times, want 0", sizerCalls.Load()-before)
	}

	// 5. Per-destination cap already full while process pool has headroom:
	// 0 additional sizer calls for the saturated destination.
	SetStartupPressureLimit(24 << 20)
	m.startupDestCapOverride = 1024
	before = sizerCalls.Load()
	if d := m.AddMock(startupTestMock("", "dest-full-1", time.Now(), 512)); d != MockDroppedUnderPressure {
		t.Fatalf("full dest got %s, want MockDroppedUnderPressure", d)
	}
	if sizerCalls.Load() != before {
		t.Fatalf("full dest invoked sizer %d extra times, want 0", sizerCalls.Load()-before)
	}

	// 6. Steady-state post-startup pause in single-app sidecar mode:
	// 0 additional sizer calls as soon as firstReqSeen is set (or pausedReqSeen),
	// matching main's zero-reflection steady-state pressure drop.
	m.startupDestCapOverride = 0
	m.SetFirstRequestSignaled()
	before = sizerCalls.Load()
	if d := m.AddMock(startupTestMock("", "steady-drop-1", time.Now(), 512)); d != MockDroppedUnderPressure {
		t.Fatalf("steady-state drop got %s, want MockDroppedUnderPressure", d)
	}
	if sizerCalls.Load() != before {
		t.Fatalf("steady-state post-startup drop invoked sizer %d extra times, want 0", sizerCalls.Load()-before)
	}

	// 7. DaemonSet multi-destination steady-state post-startup pause:
	// once destination "appA" has resolved a test case, subsequent pressure drops
	// for "appA" also skip mockSize (0 additional sizer calls).
	mDS := New(zap.NewNop())
	var dsSizerCalls atomic.Int64
	mDS.startupMockSizer = func(*models.Mock) int64 {
		dsSizerCalls.Add(1)
		return 1024
	}
	mDS.SetDestinationOf(func(mk *models.Mock) string { return mk.Spec.Metadata["rec"] }, func() string { return "appA" })
	mDS.StartRecordSession()
	past := time.Now().Add(-time.Hour)
	mDS.ResolveRange(past, past.Add(10*time.Millisecond), "appA-tc-1", true, false)
	mDS.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)
	if d := mDS.AddMock(startupTestMock("appA", "ds-steady-drop", time.Now(), 512)); d != MockDroppedUnderPressure {
		t.Fatalf("DS steady-state drop got %s, want MockDroppedUnderPressure", d)
	}
	if dsSizerCalls.Load() != 0 {
		t.Fatalf("DS steady-state post-startup drop invoked sizer %d times, want 0", dsSizerCalls.Load())
	}
	mDS.EndRecording()

	m.EndRecording()
	waitZeroStartupHeld(t, m)
}

// TestStartupPressureFullOutputQueueNeverOpensEndlessSpan proves that when a
// startup-pressure-protected mock is rejected because the output queue is at
// its byte bound (slow reader during early memory pressure), it is counted as
// a pressure drop and NEVER calls leaveOutAfter or OnDrop, so all post-pause
// test cases continue recording normally.
func TestStartupPressureFullOutputQueueNeverOpensEndlessSpan(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	queueAt(t, outQueueMaxBytes-(2<<20))

	m := New(zap.NewNop())
	var onDropCalls atomic.Int64
	m.OnDrop(func(*models.Mock) { onDropCalls.Add(1) })

	// Unbuffered channel with no reader yet so mocks back up in the out queue.
	ch := make(chan *models.Mock)
	m.SetOutputChannel(ch)
	m.StartRecordSession()

	// Pause and send 12 x 1 MiB startup mocks that exceed the full output queue.
	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)
	qDropped := 0
	for i := 0; i < 12; i++ {
		if d := m.AddMock(startupTestMock("", fmt.Sprintf("qfull-%d", i), time.Now(), 1<<20)); d.Dropped() {
			qDropped++
		}
	}
	if qDropped == 0 {
		t.Fatalf("expected at least some startup mocks to be rejected by saturated output queue")
	}
	if onDropCalls.Load() != 0 {
		t.Fatalf("full-queue pressure drop called OnDrop %d times, want 0", onDropCalls.Load())
	}

	// Now reader catches up and pressure clears.
	stopDrain := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
			case <-stopDrain:
				return
			}
		}
	}()
	defer close(stopDrain)

	m.SetMemoryPressure(false)
	time.Sleep(5 * time.Millisecond)
	waitZeroStartupHeld(t, m)

	// All 20 post-pause test cases MUST be recorded (no endless leaveOutAfter span).
	kept := 0
	for i := 0; i < 20; i++ {
		s := time.Now()
		time.Sleep(time.Millisecond)
		e := time.Now()
		if o, _ := m.WasMockOrphanedInWindow(s, e); !o {
			kept++
		}
	}
	if kept != 20 {
		t.Fatalf("post-pause test cases kept = %d/20, want 20/20 (full-queue startup drop opened endless span!)", kept)
	}
	m.EndRecording()
}

// TestPausedIncomingRequestCallsNeverBecomeStartupOrOutsideRequests proves that:
//  1. Once an incoming request is skipped during a pause (NoteNotRecordedUnderPressure),
//     its outgoing calls are dropped as pressure drops and NEVER promoted to IsStartup.
//  2. Once firstReqSeen is set (even with < StartupMockTestCaseWindow resolved),
//     calls during a pause are dropped and NEVER stamped OutsideRequests=true.
//  3. Even a true pre-request boot call kept during a pause NEVER gets OutsideRequests=true.
func TestPausedIncomingRequestCallsNeverBecomeStartupOrOutsideRequests(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	t.Run("skipped_request_in_pause_not_promoted_to_startup", func(t *testing.T) {
		m := New(zap.NewNop())
		ch := make(chan *models.Mock, 32)
		m.SetOutputChannel(ch)
		m.StartRecordSession()

		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		// True boot call before any incoming request IS preserved without OutsideRequests.
		boot := startupTestMock("", "boot-config", time.Now(), 512)
		if d := m.AddMock(boot); d != MockTaken {
			t.Fatalf("pre-request boot mock dropped: %s", d)
		}
		gotBoot := <-ch
		if !gotBoot.TestModeInfo.IsStartup {
			t.Fatalf("pre-request boot mock missing IsStartup=true")
		}
		if gotBoot.OutsideRequests {
			t.Fatalf("pre-request boot mock during pause must NEVER be stamped OutsideRequests=true")
		}

		// Incoming request arrives during pause and is skipped by ingress.
		m.NoteNotRecordedUnderPressure("10.0.0.1:1234 -> 127.0.0.1:8080")

		// That skipped request's outgoing POST /charge call must NOT become a startup mock.
		charge := startupTestMock("", "post-charge", time.Now(), 512)
		if d := m.AddMock(charge); d != MockDroppedUnderPressure {
			t.Fatalf("call from skipped paused request got %s, want MockDroppedUnderPressure", d)
		}
		if charge.TestModeInfo.IsStartup {
			t.Fatalf("call from skipped paused request must NOT be tagged IsStartup=true")
		}
		select {
		case leaked := <-ch:
			t.Fatalf("call from skipped paused request leaked to output channel: %s", leaked.Name)
		default:
		}
		m.EndRecording()
	})

	t.Run("pause_after_first_request_drops_calls_and_never_stamps_outside_requests", func(t *testing.T) {
		m := New(zap.NewNop())
		ch := make(chan *models.Mock, 32)
		m.SetOutputChannel(ch)
		m.StartRecordSession()
		m.SetFirstRequestSignaled()
		// Resolve one prior window so m.lastWindowEnd is non-zero; without the
		// !inPressure guard, stampOutsideRequestsLocked would mark any mock
		// kept during the pause as OutsideRequests=true.
		s0 := time.Now()
		w0 := m.OpenWindow(s0, nil)
		time.Sleep(2 * time.Millisecond)
		m.ResolveRange(s0, time.Now(), "tc-1", true, false)
		w0.Close()
		time.Sleep(2 * time.Millisecond)

		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)
		call := startupTestMock("", "mid-pause-call", time.Now(), 512)
		if d := m.AddMock(call); d != MockDroppedUnderPressure {
			t.Fatalf("post-first-request pause call got %s, want MockDroppedUnderPressure", d)
		}
		if call.OutsideRequests {
			t.Fatalf("paused call must NEVER be stamped OutsideRequests=true")
		}
		// Even a pre-tagged IsStartup mock kept during a pause after a resolved
		// window must never be stamped OutsideRequests=true.
		preTagged := startupTestMock("", "pre-tagged-in-pause", time.Now(), 512)
		preTagged.TestModeInfo.IsStartup = true
		if d := m.AddMock(preTagged); d != MockTaken {
			t.Fatalf("pre-tagged startup mock got %s, want MockTaken", d)
		}
		if preTagged.OutsideRequests {
			t.Fatalf("pre-tagged mock kept during pause was stamped OutsideRequests=true")
		}
		m.EndRecording()
		waitZeroStartupHeld(t, m)
	})

	t.Run("daemonset_paused_request_stops_only_its_pod_not_sibling_pod", func(t *testing.T) {
		m := New(zap.NewNop())
		ch := make(chan *models.Mock, 32)
		m.SetOutputChannel(ch)
		m.SetDestinationOf(func(mk *models.Mock) string { return mk.ConnectionID }, nil)
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		// pod-a receives a paused incoming request; pod-b is still booting.
		m.NoteNotRecordedUnderPressure("pod-a")
		mkA := startupTestMock("pod-a", "a-after-pause-req", time.Now(), 512)
		mkA.ConnectionID = "pod-a"
		if d := m.AddMock(mkA); d != MockDroppedUnderPressure {
			t.Fatalf("pod-a mock after paused request got %s, want MockDroppedUnderPressure", d)
		}
		mkB := startupTestMock("pod-b", "b-boot", time.Now(), 512)
		mkB.ConnectionID = "pod-b"
		if d := m.AddMock(mkB); d != MockTaken {
			t.Fatalf("sibling pod-b boot mock got %s, want MockTaken", d)
		}
		m.EndRecording()
		waitZeroStartupHeld(t, m)
	})
}

// TestLongEarlyPauseBoundedByCumulativeSessionCap proves that even with a fast
// draining reader during a long early pause, startup-pressure protection is
// bounded per destination by cumulative mock count, cumulative bytes, and
// recording-start window, logging once when ended and never opening a span.
func TestLongEarlyPauseBoundedByCumulativeSessionCap(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	t.Run("cumulative_mock_count_cap", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		m := New(zap.New(core))
		_, _, _, stop := startDrainChannel(t, m, 2048)
		defer stop()
		var onDropCalls atomic.Int64
		m.OnDrop(func(*models.Mock) { onDropCalls.Add(1) })
		m.StartRecordSession()
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		kept, dropped := 0, 0
		for i := 0; i < 1500; i++ {
			if m.AddMock(startupTestMock("", fmt.Sprintf("flood-%d", i), time.Now(), 4096)).Dropped() {
				dropped++
			} else {
				kept++
			}
		}
		if uint64(kept) != DefaultMaxStartupPressureMocksPerDest {
			t.Fatalf("kept=%d dropped=%d, want kept=%d (cumulative cap)", kept, dropped, DefaultMaxStartupPressureMocksPerDest)
		}
		if onDropCalls.Load() != 0 {
			t.Fatalf("session-cap drops called OnDrop %d times, want 0", onDropCalls.Load())
		}
		warns := logs.FilterLevelExact(zapcore.WarnLevel).All()
		if len(warns) != 1 {
			t.Fatalf("expected exactly 1 WARN log when startup protection ends, got %d", len(warns))
		}
		m.SetMemoryPressure(false)
		time.Sleep(2 * time.Millisecond)
		if o, _ := m.WasMockOrphanedInWindow(time.Now(), time.Now().Add(time.Second)); o {
			t.Fatalf("cumulative cap must not open an endless orphan span")
		}
		m.EndRecording()
		waitZeroStartupHeld(t, m)
	})

	t.Run("elapsed_window_cap", func(t *testing.T) {
		// Deliberately do NOT call StartRecordSession so this also exercises
		// DaemonSet StartRuntime (which never calls StartRecordSession).
		m := New(zap.NewNop())
		m.startupMaxWindowOverride = 15 * time.Millisecond
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		if d := m.AddMock(startupTestMock("", "first-in-window", time.Now(), 512)); d != MockTaken {
			t.Fatalf("first mock in window got %s, want MockTaken", d)
		}
		time.Sleep(25 * time.Millisecond)
		if d := m.AddMock(startupTestMock("", "after-window", time.Now(), 512)); d != MockDroppedUnderPressure {
			t.Fatalf("mock after startup protection window elapsed got %s, want MockDroppedUnderPressure", d)
		}
		m.EndRecording()
		waitZeroStartupHeld(t, m)
	})

	t.Run("spilled_then_popped_stall_never_calls_on_drop_or_opens_span", func(t *testing.T) {
		m := New(zap.NewNop())
		clk := &stall.ManualClock{}
		m.outClock, m.outStall = clk, time.Hour
		m.SetOutQueueSpill(&fakeSpillFactory{ramLimit: 1})
		var onDropCalls atomic.Int64
		m.OnDrop(func(*models.Mock) { onDropCalls.Add(1) })

		// Unbuffered output channel: in-hand-boot blocks in deliverQueued,
		// spilled-boot spills into fakeSpillFactory, then reading in-hand-boot
		// causes drainOutQueue to pop spilled-boot (carrying meta.pressureCharge)
		// into q and block in deliverQueued; advancing clk triggers giveUpOutQueue
		// -> dropQueued, which MUST route through reportStartupQueueDrop, NEVER
		// OnDrop or leaveOutAfter.
		ch := make(chan *models.Mock)
		m.SetOutputChannel(ch)
		m.StartRecordSession()
		m.SetMemoryPressure(true)
		time.Sleep(2 * time.Millisecond)

		inHand := startupTestMock("", "in-hand-boot", time.Now(), 1024)
		spilled := startupTestMock("", "spilled-boot", time.Now(), 2048)
		spilledSz := mockSize(spilled)
		if d := m.AddMock(inHand); d != MockTaken {
			t.Fatalf("in-hand-boot got %s, want MockTaken", d)
		}
		waitClockPending(t, clk)
		if d := m.AddMock(spilled); d != MockTaken {
			t.Fatalf("spilled-boot got %s, want MockTaken", d)
		}
		// Wait until spilled-boot actually landed in the spill lane.
		spillWait := time.Now().Add(5 * time.Second)
		for time.Now().Before(spillWait) {
			m.outQueueMu.Lock()
			sc := int64(0)
			if m.out != nil {
				sc = m.out.spillCount.Load()
			}
			m.outQueueMu.Unlock()
			if sc == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		// Consume in-hand-boot so drainOutQueue finishes in-hand-boot (refunding
		// its charge) and pops spilled-boot from spill into q (line 2408).
		gotFirst := <-ch
		if gotFirst == nil || gotFirst.Name != "in-hand-boot" {
			t.Fatalf("first delivered mock = %v, want in-hand-boot", gotFirst)
		}
		popWait := time.Now().Add(5 * time.Second)
		for time.Now().Before(popWait) {
			m.outQueueMu.Lock()
			sc := int64(-1)
			if m.out != nil {
				sc = m.out.spillCount.Load()
			}
			m.outQueueMu.Unlock()
			if sc == 0 && m.StartupPressureHeldBytes() == spilledSz {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if m.StartupPressureHeldBytes() != spilledSz {
			t.Fatalf("after pop, StartupPressureHeldBytes=%d, want %d", m.StartupPressureHeldBytes(), spilledSz)
		}
		waitClockPending(t, clk)
		// Stall give-up on popped spilled-boot must refund charge without OnDrop or span.
		clk.Advance(2 * time.Hour)
		waitOutQueue(t, m)
		waitZeroStartupHeld(t, m)

		if onDropCalls.Load() != 0 {
			t.Fatalf("spilled-then-stalled startup mock called OnDrop %d times, want 0", onDropCalls.Load())
		}
		m.SetMemoryPressure(false)
		time.Sleep(5 * time.Millisecond)
		if o, _ := m.WasMockOrphanedInWindow(time.Now(), time.Now().Add(time.Second)); o {
			t.Fatalf("spilled-then-stalled startup mock opened an endless orphan span")
		}
		m.EndRecording()
	})
}

// TestEndStoppedRecordingReleasesAndBlocksLateStartupMocks proves that
// EndStoppedRecording refunds every remaining startup charge and refuses to
// charge late startup mocks arriving afterwards while memory pressure is active.
func TestEndStoppedRecordingReleasesAndBlocksLateStartupMocks(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	m := New(zap.NewNop())
	m.StartRecordSession()
	m.SetMemoryPressure(true)
	time.Sleep(2 * time.Millisecond)

	// Buffer a startup mock (no outChan bound -> held in m.buffer).
	if d := m.AddMock(startupTestMock("", "buffered-before-stop", time.Now(), 4096)); d != MockTaken {
		t.Fatalf("buffered-before-stop got %s, want MockTaken", d)
	}
	if m.StartupPressureHeldBytes() == 0 {
		t.Fatalf("expected non-zero held bytes before EndStoppedRecording")
	}

	m.NoteStop(time.Now())
	m.EndStoppedRecording()
	waitZeroStartupHeld(t, m)

	// Late mock (untagged or pre-tagged IsStartup=true) arriving on a still-open
	// connection after EndStoppedRecording while still under memory pressure
	// must NOT charge processStartupPressure.
	if d := m.AddMock(startupTestMock("", "late-after-stop", time.Now(), 4096)); d != MockDroppedUnderPressure {
		t.Fatalf("late-after-stop got %s, want MockDroppedUnderPressure", d)
	}
	lateTagged := startupTestMock("", "late-pretagged-after-stop", time.Now(), 4096)
	lateTagged.TestModeInfo.IsStartup = true
	if d := m.AddMock(lateTagged); d != MockDroppedUnderPressure {
		t.Fatalf("late-pretagged-after-stop got %s, want MockDroppedUnderPressure", d)
	}
	waitZeroStartupHeld(t, m)
}

// TestStartupCallsParityTableWithPressure produces the main-vs-PR startup call
// comparison table (sent, kept, lost, order) at 256 MiB, 512 MiB, and 1 GiB
// under active memory pressure, proving strict arrival order preservation and
// that no row loses more than main (where main drops 100% of incoming per-test
// startup mocks during pressure).
func TestStartupCallsParityTableWithPressure(t *testing.T) {
	ResetStartupPressureLimits()
	t.Cleanup(ResetStartupPressureLimits)

	type row struct {
		name           string
		headroomBytes  int64 // effLimit - pauseThreshold
		sendCount      int
		mockBodyBytes  int
		wantMinKept    int
		wantExactOrder bool
	}
	rows := []row{
		// 256 MiB proxy: headroom=51.2 MiB -> procCap=6.4 MiB, perDestCap=3.2 MiB (~650 x 4 KiB mocks)
		{name: "256MiB_proxy", headroomBytes: 53687092, sendCount: 500, mockBodyBytes: 4096, wantMinKept: 500, wantExactOrder: true},
		// 256 MiB LL (32M ring): non-viable -> headroom=0 -> procCap=0 (matches main: 0 kept, never worse than main)
		{name: "256MiB_ll_nonviable", headroomBytes: 0, sendCount: 500, mockBodyBytes: 4096, wantMinKept: 0, wantExactOrder: true},
		// 512 MiB LL (64M ring): headroom=128 MiB -> procCap=16 MiB, perDestCap=8 MiB (~1600 x 4 KiB mocks)
		{name: "512MiB_lowlatency", headroomBytes: 128 << 20, sendCount: 1000, mockBodyBytes: 4096, wantMinKept: 1000, wantExactOrder: true},
		// 1 GiB LL/DS (64M ring): headroom=192 MiB -> procCap=24 MiB, perDestCap=8 MiB (~1600 x 4 KiB mocks)
		{name: "1GiB_lowlatency_ds", headroomBytes: 192 << 20, sendCount: 1000, mockBodyBytes: 4096, wantMinKept: 1000, wantExactOrder: true},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			procCap := StartupPressureProcessCapForHeadroom(r.headroomBytes)
			SetStartupPressureLimit(procCap)
			SetMemoryCeilingExceeded(r.headroomBytes <= 0)
			defer ResetStartupPressureLimits()

			m := New(zap.NewNop())
			_, got, gotMu, stop := startDrainChannel(t, m, r.sendCount+64)
			defer stop()

			m.StartRecordSession()
			m.SetMemoryPressure(true)
			time.Sleep(2 * time.Millisecond)

			kept, lost := 0, 0
			for i := 0; i < r.sendCount; i++ {
				if m.AddMock(startupTestMock("", fmt.Sprintf("call-%04d", i), time.Now(), r.mockBodyBytes)).Dropped() {
					lost++
				} else {
					kept++
				}
			}
			m.FlushOwnedWindows()
			m.SetMemoryPressure(false)
			waitZeroStartupHeld(t, m)

			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				gotMu.Lock()
				n := len(*got)
				gotMu.Unlock()
				if n >= kept {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}

			gotMu.Lock()
			inOrder := true
			for i, mk := range *got {
				wantURL := fmt.Sprintf("/boot/call-%04d", i)
				if mk.Spec.HTTPReq.URL != wantURL {
					inOrder = false
					break
				}
			}
			delivered := len(*got)
			gotMu.Unlock()

			t.Logf("STARTUP_PARITY_ROW name=%s sent=%d kept=%d delivered=%d lost=%d order_ok=%v procCap=%d",
				r.name, r.sendCount, kept, delivered, lost, inOrder, procCap)

			if kept < r.wantMinKept || delivered != kept {
				t.Fatalf("%s: kept=%d delivered=%d, want >= %d", r.name, kept, delivered, r.wantMinKept)
			}
			if r.wantExactOrder && !inOrder {
				t.Fatalf("%s: startup calls delivered out of arrival order", r.name)
			}
		})
	}
}
