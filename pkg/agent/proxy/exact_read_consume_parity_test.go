package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func hasMockNamed(mocks []*models.Mock, name string) *models.Mock {
	for _, mk := range mocks {
		if mk != nil && mk.Name == name {
			return mk
		}
	}
	return nil
}

func genericCallTimed(t *testing.T, mm integrations.MockMemDb, req string, timeout time.Duration) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ctx = context.WithValue(ctx, models.ClientConnectionIDKey, "1")
	ctx = context.WithValue(ctx, models.DestConnectionIDKey, "2")
	app, agentEnd := net.Pipe()
	defer func() { _ = app.Close() }()
	done := make(chan error, 1)
	go func() {
		err := generic.New(zap.NewNop()).MockOutgoing(ctx, agentEnd, &models.ConditionalDstCfg{}, mm, models.OutgoingOptions{})
		_ = agentEnd.Close()
		done <- err
	}()
	if _, err := io.WriteString(app, req); err != nil {
		return "", err
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(app, got); err == nil {
		_ = app.Close()
		if mockErr := <-done; mockErr != nil && !errors.Is(mockErr, io.EOF) && !errors.Is(mockErr, io.ErrClosedPipe) {
			return "", mockErr
		}
		return string(got), nil
	}
	err := <-done
	if err == nil {
		err = errors.New("generic mock closed without response")
	}
	return "", err
}

// TestExactReadConsumeParityAcrossMidEpochRestaging verifies that any mock
// returned by MockManager's exact-serving read paths after a mid-epoch tree
// replacement (non-BaseTime SetMocksWithWindow, SetFilteredMocks,
// SetUnFilteredMocks) is accepted by the consume doors in the same view,
// while already-spent recordings remain spent and removed recordings are
// refused. Without resolving live staged trees on mid-epoch swaps, reads show
// the newly staged recording while consumeOutside / consumeBetween refuse it
// against the stale snapshot forever, hanging read-then-consume retry loops
// (HBase, generic, pulsar, mysql).
func TestExactReadConsumeParityAcrossMidEpochRestaging(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	win0Start, win0End := base.Add(-time.Second), base.Add(5*time.Second)
	win1Start, win1End := base.Add(9*time.Second), base.Add(15*time.Second)

	mkAt := func(name string, at time.Time, lifetime models.Lifetime, filtered bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("PUT"), URL: "http://deps/orders"},
			},
		}
		m.TestModeInfo.Lifetime = lifetime
		m.TestModeInfo.IsFiltered = filtered
		return m
	}

	t.Run("worker_filtered_mock_staged_in_later_window_is_consumable", func(t *testing.T) {
		f0 := mkAt("f-w0", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-w1", base.Add(11*time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{f0, f1}, []*models.Mock{u0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"f-w0", "f-w1", "u-0"})
		mm.ServeExactTest("tA", nil)

		// First worker-scope consume builds outsideState from win0's trees
		// (where f-w1 was filtered out of m.filtered).
		got0, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow(win0): %v", err)
		}
		m0 := hasMockNamed(got0, "f-w0")
		if m0 == nil {
			t.Fatalf("expected f-w0 in win0 filtered reads, got %v", got0)
		}
		if !mm.MarkMockAsUsed(*m0) {
			t.Fatal("expected first consume of f-w0 to succeed")
		}

		// Mid-epoch SetMocksWithWindow advances to win1 without bumping
		// stagingEpoch; f-w1 now enters m.filtered.
		mm.SetMocksWithWindow([]*models.Mock{f0, f1}, []*models.Mock{u0}, win1Start, win1End)

		got1, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow(win1): %v", err)
		}
		m1 := hasMockNamed(got1, "f-w1")
		if m1 == nil {
			t.Fatalf("expected f-w1 in win1 filtered reads, got %v", got1)
		}
		if !mm.MarkMockAsUsed(*m1) {
			t.Fatalf("read/consume mismatch: GetFilteredMocksInWindow showed %q but MarkMockAsUsed refused it", m1.Name)
		}
		// Once consumed in a test window, f-w1 must drop from subsequent reads.
		gotAfter, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow(after): %v", err)
		}
		if hasMockNamed(gotAfter, "f-w1") != nil {
			t.Fatal("f-w1 remained visible after MarkMockAsUsed consumed it in test window")
		}
	})

	t.Run("worker_unfiltered_mock_added_mid_epoch_consumable_and_prior_spend_preserved", func(t *testing.T) {
		f0 := mkAt("f-0", base.Add(time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{f0}, []*models.Mock{u0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"u-0", "u-1"})
		mm.ServeExactTest("tA", []*models.Mock{f0})

		// Consume u-0 in win0 -> prepares outsideState without u-1 and spends u-0.
		unf0, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetUnFilteredMocksByKind(win0): %v", err)
		}
		mU0 := hasMockNamed(unf0, "u-0")
		if mU0 == nil {
			t.Fatalf("expected u-0 in win0 unfiltered reads, got %v", unf0)
		}
		if !mm.MarkMockAsUsed(*mU0) {
			t.Fatal("expected consume of u-0 to succeed")
		}

		// Mid-epoch SetMocksWithWindow adds u-1 while keeping u-0 in the input slice.
		mm.SetMocksWithWindow([]*models.Mock{f0}, []*models.Mock{u0, u1}, win1Start, win1End)

		unf1, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetUnFilteredMocksByKind(win1): %v", err)
		}
		if hasMockNamed(unf1, "u-0") != nil {
			t.Fatal("already-spent worker mock u-0 resurfaced after mid-epoch SetMocksWithWindow")
		}
		mU1 := hasMockNamed(unf1, "u-1")
		if mU1 == nil {
			t.Fatalf("expected newly staged u-1 in win1 unfiltered reads, got %v", unf1)
		}
		if !mm.MarkMockAsUsed(*mU1) {
			t.Fatalf("read/consume mismatch: GetUnFilteredMocksByKind showed %q but MarkMockAsUsed refused it", mU1.Name)
		}
		if mm.MarkMockAsUsed(*mU1) {
			t.Fatal("second consume of u-1 in the same staging's windows must be refused")
		}
	})

	t.Run("pool_view_and_between_tests_worker_mid_epoch_restage", func(t *testing.T) {
		u0 := mkAt("u-pool-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1 := mkAt("u-pool-1", base.Add(-59*time.Minute), models.LifetimeSession, false)
		w0 := mkAt("u-work-0", base.Add(-58*time.Minute), models.LifetimeSession, false)
		w1 := mkAt("u-work-1", base.Add(-57*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0, w0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"u-work-0", "u-work-1"})
		mm.ServeExactPool("k1", []string{"u-pool-0", "u-pool-1"})

		// Prepare outsideState via both consumeOutside (pool delete) and consumeBetween (worker).
		if !mm.DeleteUnFilteredMock(*u0) {
			t.Fatal("expected initial pool delete of u-pool-0 to succeed")
		}
		if !mm.MarkMockAsUsed(*w0) {
			t.Fatal("expected initial between-tests worker consume of u-work-0 to succeed")
		}

		// Replace unfiltered mid-epoch via SetUnFilteredMocks (no BaseTime staging).
		mm.SetUnFilteredMocks([]*models.Mock{u0, u1, w0, w1})

		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		if hasMockNamed(unf, "u-pool-0") != nil {
			t.Fatal("spent pool mock u-pool-0 resurfaced after SetUnFilteredMocks")
		}
		mU1 := hasMockNamed(unf, "u-pool-1")
		if mU1 == nil {
			t.Fatalf("expected u-pool-1 in pool reads, got %v", unf)
		}
		if !mm.DeleteUnFilteredMock(*mU1) {
			t.Fatalf("read/consume mismatch: pool read showed %q but DeleteUnFilteredMock refused it", mU1.Name)
		}
		mW1 := hasMockNamed(unf, "u-work-1")
		if mW1 == nil {
			t.Fatalf("expected u-work-1 in pool reads, got %v", unf)
		}
		if !mm.MarkMockAsUsed(*mW1) {
			t.Fatalf("read/consume mismatch: pool read showed %q but consumeBetween refused it", mW1.Name)
		}
	})

	t.Run("mid_epoch_replacement_updates_timestamps_and_refuses_removed_mock", func(t *testing.T) {
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1Old := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)
		u1New := mkAt("u-1", base.Add(-30*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0, u1Old}, win0Start, win0End)
		mm.ServeExactWorker([]string{"u-0", "u-1"})
		mm.ServeExactTest("tA", nil)

		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected consume of u-0 to succeed")
		}

		// Mid-epoch replacement updates u-1's timestamps and removes u-0.
		mm.SetMocksWithWindow(nil, []*models.Mock{u1New}, win1Start, win1End)

		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		gotU1 := hasMockNamed(unf, "u-1")
		if gotU1 == nil {
			t.Fatalf("expected updated u-1 in reads, got %v", unf)
		}
		if !mm.MarkMockAsUsed(*gotU1) {
			t.Fatal("read/consume mismatch: updated u-1 was shown by reads but refused on consume")
		}
		// Stale pre-replacement copy of u-1 (old timestamp) must be refused.
		if mm.MarkMockAsUsed(*u1Old) {
			t.Fatal("stale pre-replacement copy of u-1 must be refused")
		}
	})

	t.Run("mid_epoch_removed_unspent_mock_allowed_in_same_epoch_refused_in_new_epoch", func(t *testing.T) {
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0, u1}, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"u-0", "u-1"})
		mm.ServeExactTest("tA", nil)

		// Prepare outsideState containing u-0 and u-1.
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected consume of u-0 to succeed")
		}
		staleU1 := u1.ShallowCopy()

		// Mid-epoch per-test restage removes u-1 from live trees while staying
		// in the same stagingEpoch: reads no longer show u-1, while main's
		// late-commit rule ("a test's call that commits after its end is still
		// the window's") still allows one unguarded commit in the same epoch.
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, win1Start, win1End)

		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		if hasMockNamed(unf, "u-1") != nil {
			t.Fatal("removed u-1 must not appear in reads")
		}
		if !mm.MarkMockAsUsed(*staleU1) {
			t.Fatal("same-epoch late commit of u-1 after mid-epoch restage should succeed under main's rule")
		}
		if mm.MarkMockAsUsed(*staleU1) {
			t.Fatal("second consume of same-epoch u-1 must be refused after late commit spent it")
		}
	})

	t.Run("set_filtered_mocks_mid_epoch_is_consumable", func(t *testing.T) {
		f0 := mkAt("f-0", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-1", base.Add(2*time.Second), models.LifetimePerTest, true)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{f0}, nil, win0Start, win0End)
		mm.ServeExactWorker([]string{"f-0", "f-1"})
		mm.ServeExactTest("tA", nil)

		if !mm.MarkMockAsUsed(*f0) {
			t.Fatal("expected consume of f-0 to succeed")
		}

		mm.SetFilteredMocks([]*models.Mock{f0, f1})
		got, err := mm.GetFilteredMocksInWindow()
		if err != nil {
			t.Fatalf("GetFilteredMocksInWindow: %v", err)
		}
		m1 := hasMockNamed(got, "f-1")
		if m1 == nil {
			t.Fatalf("expected f-1 in reads after SetFilteredMocks, got %v", got)
		}
		if !mm.MarkMockAsUsed(*m1) {
			t.Fatalf("read/consume mismatch after SetFilteredMocks: showed %q but refused consume", m1.Name)
		}
	})

	t.Run("learn_ended_mark_used_after_mid_epoch_set_unfiltered", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, win0Start, win0End)
		mm.SetLearnEnded(true)
		mm.ServeExactWorker([]string{"u-0", "u-1"})
		mm.ServeExactPool("k1", []string{"u-0", "u-1"})

		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected initial consume of u-0 to succeed")
		}
		mm.SetUnFilteredMocks([]*models.Mock{u0, u1})
		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		mU1 := hasMockNamed(unf, "u-1")
		if mU1 == nil {
			t.Fatalf("expected u-1 in reads, got %v", unf)
		}
		if !mm.MarkMockAsUsed(*mU1) {
			t.Fatal("read/consume mismatch with learnEnded=true after SetUnFilteredMocks")
		}
	})

	t.Run("dual_tier_mock_staged_mid_epoch_is_consumable_without_spin", func(t *testing.T) {
		f0 := mkAt("f-0", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-1", base.Add(11*time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{f0}, []*models.Mock{u0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"u-0", "f-1"})
		mm.ServeExactTest("tA", []*models.Mock{f0})

		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected consume of u-0 to succeed")
		}
		// Mid-epoch restage places f-1 in BOTH filtered and unfiltered (dual-tier).
		mm.SetMocksWithWindow([]*models.Mock{f0, f1}, []*models.Mock{u0, f1}, win1Start, win1End)

		// Unbounded read-then-consume retry loop (same shape as HBase findServed):
		// must succeed on the first try and never hang.
		served := false
		for tries := 0; tries < 8; tries++ {
			got, err := mm.GetFilteredMocksInWindow()
			if err != nil {
				t.Fatalf("GetFilteredMocksInWindow: %v", err)
			}
			cand := hasMockNamed(got, "f-1")
			if cand == nil {
				break
			}
			if mm.MarkMockAsUsed(*cand) {
				served = true
				break
			}
		}
		if !served {
			t.Fatal("dual-tier f-1 shown by reads was not consumed without spinning")
		}
	})

	t.Run("concurrent_mid_epoch_restage_and_retry_loops_no_race_no_hang", func(t *testing.T) {
		f0 := mkAt("f-0", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-1", base.Add(11*time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{f0, f1}, []*models.Mock{u0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"f-0", "f-1", "u-0", "u-1"})
		mm.ServeExactTest("tA", nil)

		var stop atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40 && !stop.Load(); i++ {
				if i%2 == 0 {
					mm.SetMocksWithWindow([]*models.Mock{f0, f1}, []*models.Mock{u0, u1}, win1Start, win1End)
				} else {
					mm.SetMocksWithWindow([]*models.Mock{f0, f1}, []*models.Mock{u0}, win0Start, win0End)
				}
				if i%5 == 0 {
					mm.ServeExactTest("tA", nil)
				}
			}
		}()

		errCh := make(chan string, 4)
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				deadline := time.Now().Add(5 * time.Second)
				for iter := 0; iter < 50; iter++ {
					for {
						if time.Now().After(deadline) {
							errCh <- "retry loop hung under concurrent mid-epoch restaging"
							stop.Store(true)
							return
						}
						mocks, err := mm.GetFilteredMocksInWindow()
						if err != nil {
							errCh <- err.Error()
							stop.Store(true)
							return
						}
						if len(mocks) == 0 {
							break
						}
						if mm.MarkMockAsUsed(*mocks[0]) {
							break
						}
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}
	})

	t.Run("message_delivery_spent_via_trail_stays_spent_across_mid_epoch_removal_and_readd", func(t *testing.T) {
		t.Cleanup(models.RegisterMessageDelivery(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Name == "msg-0"
		}))
		// Broker message deliveries carry LifetimePerTest (models.IsMessageDelivery).
		msg0 := mkAt("msg-0", base.Add(-time.Hour), models.LifetimePerTest, false)
		u0 := mkAt("u-0", base.Add(-59*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{msg0, u0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"msg-0", "u-0"})
		mm.ServeExactPool("k1", []string{"msg-0", "u-0"})

		// Between-tests consume of a worker message-delivery mock records ONLY in
		// st.trailUsed (not st.spent or st.inTests).
		if !mm.MarkMockAsUsed(*msg0) {
			t.Fatal("expected initial consume of message-delivery msg-0 to succeed")
		}

		// Mid-epoch removal refreshes outsideStaged without msg-0, then re-adds it.
		// spentOutsideIn must consult st.trailUsed directly rather than depending on
		// lookupStaged + isMessageDelivery.
		mm.SetUnFilteredMocks([]*models.Mock{u0})
		// Force a refresh of outsideStaged while msg-0 is absent.
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected consume of u-0 after mid-epoch removal of msg-0 to succeed")
		}
		mm.SetUnFilteredMocks([]*models.Mock{msg0, u0})

		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		if hasMockNamed(unf, "msg-0") != nil {
			t.Fatal("message-delivery msg-0 spent via trailUsed resurfaced after mid-epoch restage")
		}
		if mm.MarkMockAsUsed(*msg0) {
			t.Fatal("message-delivery msg-0 spent via trailUsed must still be refused after mid-epoch restage")
		}
	})

	t.Run("restore_startup_restorable_mid_epoch_is_consumable", func(t *testing.T) {
		s0 := mkAt("s-0", base.Add(-2*time.Hour), models.LifetimeSession, false)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedStartupCutoff(win0Start)
		mm.SetMocksWithWindowThreeTier(nil, []*models.Mock{u0}, []*models.Mock{s0}, win0Start, win0End)

		// Non-exact DeleteStartupMock of a reusable startup mock removes it from
		// m.startup and parks it in startupRestorable.
		if !mm.DeleteStartupMock(*s0) {
			t.Fatal("expected non-exact DeleteStartupMock(s-0) to succeed")
		}
		startupBefore, err := mm.GetStartupMocks()
		if err != nil {
			t.Fatalf("GetStartupMocks(before): %v", err)
		}
		if hasMockNamed(startupBefore, "s-0") != nil {
			t.Fatal("precondition: s-0 should be absent from m.startup before restore")
		}

		// Turn on exact serving and prepare outsideState while s-0 is absent.
		mm.ServeExactWorker([]string{"s-0", "u-0"})
		mm.ServeExactTest("tA", nil)
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected consume of u-0 to succeed")
		}

		// Verify restoreStartupRestorableLocked re-inserts s-0 into m.startup
		// and consumeOutside immediately sees it from the live startup tree
		// without requiring any snapshot rebuild.
		mm.swapMu.Lock()
		mm.restoreStartupRestorableLocked()
		mm.swapMu.Unlock()
		startupDirect, err := mm.GetStartupMocks()
		if err != nil {
			t.Fatalf("GetStartupMocks(direct): %v", err)
		}
		restoredDirect := hasMockNamed(startupDirect, "s-0")
		if restoredDirect == nil {
			t.Fatal("expected s-0 restored into m.startup by restoreStartupRestorableLocked")
		}
		if !mm.MarkMockAsUsed(*restoredDirect) {
			t.Fatal("read/consume mismatch: s-0 restored by restoreStartupRestorableLocked refused on consume")
		}

		// Also verify the full end-to-end SetMocksWithWindowRetainingStartup path
		// on a fresh MockManager: staging a pre-win0Start mock in filtered sets
		// startupBandCutoff=win0Start and places s-1 into m.startup so win1
		// retains m.startup and calls restoreStartupRestorableLocked().
		s1 := mkAt("s-1", base.Add(-2*time.Hour), models.LifetimeSession, true)
		u1 := mkAt("u-1", base.Add(2*time.Second), models.LifetimeSession, false)
		mm2 := NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		mm2.SeedStartupCutoff(win0Start)
		mm2.SetMocksWithWindow([]*models.Mock{s1}, []*models.Mock{u1}, win0Start, win0End)
		if !mm2.DeleteStartupMock(*s1) {
			t.Fatal("expected non-exact DeleteStartupMock(s-1) to succeed")
		}
		mm2.ServeExactWorker([]string{"s-1", "u-1"})
		mm2.ServeExactTest("tB", nil)
		if !mm2.MarkMockAsUsed(*u1) {
			t.Fatal("expected consume of u-1 in tB to succeed")
		}
		if err := mm2.SetMocksWithWindowRetainingStartup(nil, []*models.Mock{u1}, win1Start, win1End, true); err != nil {
			t.Fatalf("SetMocksWithWindowRetainingStartup: %v", err)
		}
		startupAfter, err := mm2.GetStartupMocks()
		if err != nil {
			t.Fatalf("GetStartupMocks(after): %v", err)
		}
		restored := hasMockNamed(startupAfter, "s-1")
		if restored == nil {
			t.Fatal("expected s-1 restored into m.startup")
		}
		if !mm2.MarkMockAsUsed(*restored) {
			t.Fatal("read/consume mismatch: restored startup mock s-1 shown by reads but refused on consume")
		}
	})

	t.Run("learn_ended_mid_epoch_race_refuses_once_then_succeeds_and_served_as_named_retries", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u0.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)
		u1.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}

		core, logs := observer.New(zapcore.WarnLevel)
		mm := NewMockManager(nil, nil, zap.New(core))
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, win0Start, win0End)
		mm.SetLearnEnded(true)
		mm.ServeExactPool("k1", []string{"u-0", "u-1"})

		// Trigger a mid-epoch tree swap via onConsume right AFTER
		// markMockAsUsed's initial prepareOutside() and right BEFORE
		// markUsedTier resolves u-1: because resolveOutsideStaged reads the
		// live trees directly, u-1 is found immediately with zero warnings.
		var swapped atomic.Bool
		cb := func(name string) {
			if name == "u-1" && swapped.CompareAndSwap(false, true) {
				mm.exact.round.onConsume.Store(nil)
				mm.SetUnFilteredMocks([]*models.Mock{u0, u1})
			}
		}
		mm.exact.round.onConsume.Store(&cb)
		t.Cleanup(func() { mm.exact.round.onConsume.Store(nil) })

		if !mm.MarkMockAsUsed(*u1) {
			t.Fatal("MarkMockAsUsed refused live pool mock u-1 after mid-epoch SetUnFilteredMocks")
		}
		if !swapped.Load() {
			t.Fatal("precondition: expected onConsume mid-epoch restage hook to fire")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warnings after mid-epoch restage consume: %v", logs.All())
		}

		// Verify servedAsNamed resolves u-1 cleanly when a mid-epoch tree swap
		// lands between prepareOutside() and outsideNow() in the same
		// stagingEpoch (must NOT falsely warn that a new staging began).
		mm.exact.outside.onPrepared = func() {
			mm.exact.outside.onPrepared = nil
			mm.SetUnFilteredMocks([]*models.Mock{u0, u1})
		}
		t.Cleanup(func() { mm.exact.outside.onPrepared = nil })
		if mm.learnedAfterEndNamed(u1) {
			t.Fatal("u-1 carrying only its staged noise was falsely flagged learnedAfterEnd after same-epoch tree swap")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warnings after servedAsNamed same-epoch tree swap: %v", logs.All())
		}
	})

	t.Run("unfiltered_window_slide_and_admit_mid_epoch_parity", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		disk, err := NewDiskMocks(zap.NewNop())
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = disk.Close() })
		disk.SetIndexBudget(1 << 20)
		disk.SetSortByReqTime()
		disk.SetWindowKeyExtractor(integrations.ExtractWindowKeys)

		first := base
		for j := 0; j < 60; j++ {
			ts := first.Add(time.Duration(j) * time.Second)
			mk := &models.Mock{
				Version: models.GetVersion(),
				Name:    fmt.Sprintf("uw-%02d", j),
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: fmt.Sprintf("http://api.local/uw/%d", j)},
					HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: strings.Repeat("z", 2048)},
					ReqBodyNoise:     map[string][]string{"body.ts": {}},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
				},
			}
			mk.TestModeInfo.Lifetime = models.LifetimeSession
			if err := disk.Add(mk); err != nil {
				t.Fatalf("disk.Add(%d): %v", j, err)
			}
		}
		disk.Finalize()

		win, err := NewUnfilteredWindow(disk, 32<<10, nil, zap.NewNop())
		if err != nil {
			t.Fatalf("NewUnfilteredWindow: %v", err)
		}
		core, logs := observer.New(zapcore.WarnLevel)
		mm := NewMockManager(NewTreeDb(customComparator), NewTreeDb(customComparator), zap.New(core))
		defer mm.Close()
		mm.SeedStartupCutoff(first)
		mm.SetUnfilteredWindow(win)
		mm.SetMocksWithWindow(nil, nil, models.BaseTime, first.Add(time.Hour))
		mm.SetFilteredMocksWithWindow(nil, first, first.Add(2*time.Second))
		mm.SetLearnEnded(true)

		// Verify uw-00 is resident and uw-59 is initially off-heap.
		unf0, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetUnFilteredMocksByKind(initial): %v", err)
		}
		m0 := hasMockNamed(unf0, "uw-00")
		if m0 == nil {
			t.Fatalf("precondition: uw-00 not resident initially (count=%d)", len(unf0))
		}
		if hasMockNamed(unf0, "uw-59") != nil {
			t.Fatal("precondition: uw-59 unexpectedly resident initially")
		}

		mm.ServeExactWorker([]string{"uw-00", "uw-58", "uw-59"})
		mm.ServeExactTest("tA", nil)

		// Prepare outsideState while uw-00 is resident and uw-59 is off-heap.
		if !mm.MarkMockAsUsed(*m0) {
			t.Fatal("expected consume of uw-00 to succeed")
		}

		// Slide the UnfilteredWindow to the tail of the set -> evicts uw-00
		// and admits uw-59 into m.unfiltered without bumping stagingEpoch.
		if !mm.SetFilteredMocksWithWindow(nil, first.Add(57*time.Second), first.Add(60*time.Second)) {
			t.Fatal("SetFilteredMocksWithWindow(tail) failed")
		}

		unf1, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetUnFilteredMocksByKind(tail): %v", err)
		}
		if hasMockNamed(unf1, "uw-00") != nil {
			t.Fatal("spent uw-00 resurfaced after window slide")
		}
		m59 := hasMockNamed(unf1, "uw-59")
		if m59 == nil {
			t.Fatalf("expected uw-59 resident after window slide (count=%d)", len(unf1))
		}
		if !mm.MarkMockAsUsed(*m59) {
			t.Fatal("read/consume mismatch: uw-59 admitted by UnfilteredWindow.slideForTest was refused on consume")
		}

		// Verify slideForTest admits mid-window mocks that resolve directly
		// from the live unfiltered tree without rebuilding outsideState.
		mm.prepareOutside()
		stBefore := mm.outsideNow()
		if stBefore == nil {
			t.Fatal("precondition: outsideNow() should be non-nil after prepareOutside()")
		}
		mm.swapMu.Lock()
		_, slideErr := win.slideForTest(mm, false, nil, first.Add(28*time.Second), first.Add(32*time.Second), first, mm.setGen.Load(), nil)
		mm.swapMu.Unlock()
		if slideErr != nil {
			t.Fatalf("slideForTest(mid): %v", slideErr)
		}
		if mm.outsideNow() != stBefore {
			t.Fatal("slideForTest unexpectedly invalidated same-epoch outsideState")
		}
		mm.ServeExactWorker([]string{"uw-00", "uw-30", "uw-58", "uw-59"})
		mm.ServeExactTest("tA2", nil)
		unfMid, err := mm.GetUnFilteredMocksByKind(models.HTTP)
		if err != nil {
			t.Fatalf("GetUnFilteredMocksByKind(mid): %v", err)
		}
		m30 := hasMockNamed(unfMid, "uw-30")
		if m30 == nil {
			t.Fatalf("expected uw-30 resident after slideForTest(mid) (count=%d)", len(unfMid))
		}
		if !mm.MarkMockAsUsed(*m30) {
			t.Fatal("read/consume mismatch: uw-30 admitted by slideForTest refused on consume")
		}

		// Verify servedAsIn resolves an off-heap DiskMocks recording via
		// resolveOutsideStaged (giant-cohort stream path before AdmitServedMock)
		// without warning or false learnedAfterEnd, and still does after
		// AdmitServedMock.
		loaded, err := disk.LoadGlobalIdxsWithIdx([]uint32{25})
		if err != nil || len(loaded) != 1 {
			t.Fatalf("LoadGlobalIdxsWithIdx(25): len=%d err=%v", len(loaded), err)
		}
		admitted := loaded[0].Mock
		admitted.TestModeInfo.ID = 25
		if mm.learnedAfterEndNamed(admitted) {
			t.Fatal("off-heap DiskMocks recording uw-25 carrying only staged noise was falsely flagged learnedAfterEnd")
		}
		if err := win.AdmitServedMock(mm, admitted); err != nil {
			t.Fatalf("AdmitServedMock(uw-25): %v", err)
		}
		if mm.learnedAfterEndNamed(admitted) {
			t.Fatal("admitted mock uw-25 carrying only staged noise was falsely flagged learnedAfterEnd")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warnings during UnfilteredWindow parity test: %v", logs.All())
		}
	})

	t.Run("carry_over_mock_staged_mid_epoch_is_consumable", func(t *testing.T) {
		t.Cleanup(models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Name == "carry-1"
		}))
		carry1 := mkAt("carry-1", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-1", base.Add(11*time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t0", Start: win0Start, End: win0End},
			{TestCase: "t1", Start: win1Start, End: win1End},
		})
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"u-0", "carry-1"})
		mm.ServeExactTest("t0", nil)

		// Prepare outsideState BEFORE carry-1 is ever staged, so st.staged has
		// no entry for carry-1.
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected consume of u-0 to succeed")
		}

		// Stage carry-1 mid-epoch in win0, then move to win1 so carry-1 leaves
		// m.filtered and lives ONLY in m.carry (neither in live trees nor in
		// st.staged/st.admitted).
		mm.SetMocksWithWindow([]*models.Mock{carry1}, []*models.Mock{u0}, win0Start, win0End)
		mm.SetMocksWithWindow([]*models.Mock{f1}, []*models.Mock{u0}, win1Start, win1End)

		carried, err := mm.GetCarryOverMocks()
		if err != nil {
			t.Fatalf("GetCarryOverMocks: %v", err)
		}
		mCarry := hasMockNamed(carried, "carry-1")
		if mCarry == nil {
			t.Fatalf("expected carry-1 in GetCarryOverMocks, got %v", carried)
		}
		if !mm.MarkMockAsUsed(*mCarry) {
			t.Fatal("read/consume mismatch: carry-1 shown by GetCarryOverMocks was refused on consume")
		}
	})

	t.Run("generic_worker_mock_added_mid_epoch_between_tests_answers_without_hang", func(t *testing.T) {
		g0 := ownRepeatExchange("g-0", "INIT", "OK00", base.Add(-2*time.Hour))
		g0.TestModeInfo.Lifetime = models.LifetimeSession
		g1 := ownRepeatExchange("g-1", "PING", "PONG", base.Add(-time.Hour))
		g1.TestModeInfo.Lifetime = models.LifetimeSession

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{g0}, win0Start, win0End)
		mm.ServeExactWorker([]string{"g-0", "g-1"})
		mm.ServeExactPool("k1", nil)

		// First generic call prepares outsideState with only g-0.
		got0, err := genericCallTimed(t, mm, "INIT", 5*time.Second)
		if err != nil {
			t.Fatalf("initial generic call failed: %v", err)
		}
		if got0 != "OK00" {
			t.Fatalf("initial generic response = %q, want %q", got0, "OK00")
		}

		// Mid-epoch SetUnFilteredMocks adds g-1 without bumping stagingEpoch;
		// generic's read-then-UpdateUnFilteredMock retry loop must answer
		// cleanly without spinning.
		mm.SetUnFilteredMocks([]*models.Mock{g0, g1})
		got1, err := genericCallTimed(t, mm, "PING", 5*time.Second)
		if err != nil {
			t.Fatalf("generic worker mock added mid-epoch failed/hung: %v", err)
		}
		if got1 != "PONG" {
			t.Fatalf("generic response = %q, want %q", got1, "PONG")
		}
	})

	t.Run("between_series_restart_close_window_spend_by_kind_and_swapmu_ordering", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		f0 := mkAt("f-0", base.Add(time.Second), models.LifetimePerTest, true)
		s1 := mkAt("ser-1", base.Add(-58*time.Minute), models.LifetimeSession, false)
		s2 := mkAt("ser-2", base.Add(-57*time.Minute), models.LifetimeSession, false)
		p0 := mkAt("pool-0", base.Add(-56*time.Minute), models.LifetimeSession, false)
		w0 := mkAt("w-bg-0", base.Add(-55*time.Minute), models.LifetimeSession, false)
		w1 := mkAt("w-bg-1", base.Add(-54*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow([]*models.Mock{f0}, []*models.Mock{s1, p0, w0}, models.BaseTime, win0End)
		mm.SetPoolSeries(map[string][]string{"poll": {"ser-1", "ser-2"}})
		mm.ServeExactBackground(models.RecordedWithS12Routing, []string{"pool-0"}, []string{"w-bg-0", "w-bg-1", "ser-1", "ser-2"})
		mm.ServeExactWorker([]string{"ser-1", "ser-2", "w-bg-0", "w-bg-1"})
		mm.ServeExactPool("k1", []string{"pool-0"})

		// Spend pool-0 and ser-1 between tests (populates spent and between).
		if !mm.DeleteUnFilteredMock(*p0) {
			t.Fatal("expected initial pool delete of pool-0 to succeed")
		}
		if !mm.MarkMockAsUsed(*s1) {
			t.Fatal("expected initial between-tests consume of ser-1 to succeed")
		}

		// Mid-epoch restage adds ser-2 and w-bg-1 while preserving spent & between.
		mm.SetMocksWithWindow([]*models.Mock{f0}, []*models.Mock{s1, s2, p0, w0, w1}, win1Start, win1End)

		// SpendByKind on newly staged w-bg-1 must succeed after mid-epoch restage
		// and record it in SpentBackground (between tests a worker mock uses
		// consumeBetween; inside a test window it spends once via consumeOutside).
		if !mm.SpendByKind(w1) {
			t.Fatal("SpendByKind(w-bg-1) refused after mid-epoch restage")
		}
		if hasMockNamed(mm.SpentBackground(models.HTTP), "w-bg-1") == nil {
			t.Fatal("expected w-bg-1 in SpentBackground after SpendByKind")
		}

		// CloseActiveTestWindow empties m.filtered; stale copy of f-0 must be refused.
		staleF0 := f0.ShallowCopy()
		mm.CloseActiveTestWindow()
		mm.ServeExactTest("tA", nil)
		if mm.MarkMockAsUsed(*staleF0) {
			t.Fatal("stale filtered mock f-0 must be refused after CloseActiveTestWindow")
		}
		// Inside a test window, SpendByKind on w-bg-1 spends once and refuses a second spend.
		if !mm.SpendByKind(w1) {
			t.Fatal("SpendByKind(w-bg-1) inside test window refused")
		}
		if mm.SpendByKind(w1) {
			t.Fatal("SpendByKind(w-bg-1) inside test window allowed double spend")
		}

		// Consume ser-1 and ser-2 inside the test window, then repeat ser-2 once
		// to increment SeriesRepeats; verify mid-epoch restage preserves SeriesRepeats.
		if !mm.MarkMockAsUsed(*s1) {
			t.Fatal("expected test-window consume of ser-1 to succeed")
		}
		if !mm.MarkMockAsUsed(*s2) {
			t.Fatal("expected test-window consume of ser-2 to succeed")
		}
		if !mm.MarkMockAsUsed(*s2) {
			t.Fatal("expected series repeat consume of ser-2 to succeed")
		}
		mm.SetUnFilteredMocks([]*models.Mock{s1, s2, p0, w0, w1})
		if got := mm.SeriesRepeats()["poll"]; got != 1 {
			t.Fatalf("SeriesRepeats[poll] after mid-epoch restage = %d, want 1", got)
		}

		// RestartExactKey still restores pool-0 after mid-epoch restage.
		mm.ServeExactPool("k1", []string{"pool-0"})
		if mm.DeleteUnFilteredMock(*p0) {
			t.Fatal("pool-0 should still be spent before RestartExactKey")
		}
		mm.RestartExactKey("k1", []string{"pool-0"})
		if !mm.DeleteUnFilteredMock(*p0) {
			t.Fatal("pool-0 should be consumable again after RestartExactKey")
		}
	})

	// Pins that dropping a non-delivery recording from a once-series or trail
	// mid-staging (SetPoolSeries / SetPoolTrails) restores worker/pool read and
	// consume parity instead of falsely hiding/refusing it via trailUsed.
	t.Run("once_series_and_trail_drop_restores_read_and_consume_parity", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			setup     func(mm *MockManager)
			dropScope func(mm *MockManager)
		}{
			{
				name: "once_between_drop_series",
				setup: func(mm *MockManager) {
					mm.SetPoolOnce([]string{"s1"})
					mm.SetPoolSeries(map[string][]string{"s1": {"w-0"}})
				},
				dropScope: func(mm *MockManager) {
					mm.SetPoolOnce(nil)
					mm.SetPoolSeries(nil)
				},
			},
			{
				name: "trail_between_drop_trail",
				setup: func(mm *MockManager) {
					mm.SetPoolTrails(map[string]string{"w-0": "t0"})
				},
				dropScope: func(mm *MockManager) {
					mm.SetPoolTrails(nil)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w0 := mkAt("w-0", base.Add(-time.Hour), models.LifetimeSession, false)
				mm := NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				mm.SetMocksWithWindow(nil, []*models.Mock{w0}, models.BaseTime, win0End)
				tc.setup(mm)
				mm.ServeExactWorker([]string{"w-0"})
				mm.ServeExactPool("k1", nil)

				// Consume once while in once-series / trail -> sets trailUsed.
				if !mm.MarkMockAsUsed(*w0) {
					t.Fatal("initial consume while in once-series/trail failed")
				}
				// Second consume while still once-series / trail must be hidden & refused.
				if !mm.MockSpent("w-0") {
					t.Fatal("w-0 must be spent while still in once-series/trail")
				}
				if mm.MarkMockAsUsed(*w0) {
					t.Fatal("second consume while still in once-series/trail must be refused")
				}

				// Drop the once-series / trail mid-staging: non-delivery w-0
				// must show and serve again between tests (matching main).
				tc.dropScope(mm)
				unf, err := mm.GetUnFilteredMocks()
				if err != nil {
					t.Fatalf("GetUnFilteredMocks after drop: %v", err)
				}
				if hasMockNamed(unf, "w-0") == nil {
					t.Fatal("false miss: w-0 hidden on read after leaving once-series/trail")
				}
				if mm.MockSpent("w-0") {
					t.Fatal("false miss: MockSpent(w-0)=true after leaving once-series/trail")
				}
				if !mm.MarkMockAsUsed(*w0) {
					t.Fatal("false miss: w-0 refused on consume after leaving once-series/trail")
				}
			})
		}
	})

	// Pins read/consume parity for a recording spent before becoming an
	// answersOnce member: read hides it, consume refuses it, and the refusal
	// never mutates trailUsed (no spend-on-refusal).
	t.Run("answers_once_after_prior_spend_agrees_on_read_and_never_spends_on_refusal", func(t *testing.T) {
		t.Run("worker_in_tests_then_once_series_single_and_multi", func(t *testing.T) {
			for _, members := range [][]string{{"w-0"}, {"w-0", "w-1"}} {
				w0 := mkAt("w-0", base.Add(-time.Hour), models.LifetimeSession, false)
				w1 := mkAt("w-1", base.Add(-59*time.Minute), models.LifetimeSession, false)
				mm := NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				mm.SetMocksWithWindow(nil, []*models.Mock{w0, w1}, models.BaseTime, win0End)
				mm.ServeExactWorkerSkipped([]string{"w-0", "w-1"}, []string{"w-0"})
				mm.ServeExactTest("tA", nil)

				// Consume skipped-read w-0 in tA's window BEFORE it belongs to
				// a once series: skipped reads still spend into st.inTests.
				if !mm.MarkMockAsUsed(*w0) {
					t.Fatal("initial consume of w-0 in tA failed")
				}

				// Now classify w-0 into a once series and open tB.
				mm.SetPoolOnce([]string{"s-once"})
				mm.SetPoolSeries(map[string][]string{"s-once": members})
				mm.ServeExactTest("tB", nil)

				unf, err := mm.GetUnFilteredMocks()
				if err != nil {
					t.Fatalf("GetUnFilteredMocks(tB): %v", err)
				}
				if hasMockNamed(unf, "w-0") != nil {
					t.Fatalf("members=%v: read showed w-0 in tB even though inTests already spent it", members)
				}
				if !mm.MockSpent("w-0") {
					t.Fatalf("members=%v: MockSpent(w-0) = false before consume, want true", members)
				}
				if mm.MarkMockAsUsed(*w0) {
					t.Fatalf("members=%v: consume served w-0 a second time in tB", members)
				}
				if got := mm.consumeOutside(w0, true); got != exactRefused {
					t.Fatalf("members=%v: direct consumeOutside(w-0, true) = %v, want exactRefused", members, got)
				}
				if !mm.MockSpent("w-0") {
					t.Fatalf("members=%v: MockSpent(w-0) = false after refused consume, want true", members)
				}

				// The refused consume in tB MUST NOT have dirtied trailUsed:
				// between tests while still in the once series, w-0 has never
				// been spent in trailUsed, so if dropped from the once series
				// or checked via trailUsed directly, trailUsed must be absent.
				if st := mm.outsideNow(); st != nil {
					if _, dirty := st.trailUsed.Load("w-0"); dirty {
						t.Fatalf("members=%v: refused consume dirtied st.trailUsed for w-0", members)
					}
				}
				// A fresh member of the same once series (w-1) must still be
				// served once via consumeOutside (kills storing trailUsed before
				// checking outsideSpent).
				if len(members) > 1 {
					if !mm.MarkMockAsUsed(*w1) {
						t.Fatalf("members=%v: fresh once-series member w-1 was refused on first consume", members)
					}
					if mm.MarkMockAsUsed(*w1) {
						t.Fatalf("members=%v: once-series member w-1 was served a second time", members)
					}
				}
				// Verify between tests w-0 is still consumable even while once
				// series is active (was never consumed via trailUsed), and
				// after dropping once series it remains reusable between tests.
				mm.SetPoolOnce(nil)
				mm.SetPoolSeries(nil)
				mm.ServeExactPool("k1", nil)
				if mm.MockSpent("w-0") {
					t.Fatalf("members=%v: w-0 falsely spent between tests after dropping once series", members)
				}
				if !mm.MarkMockAsUsed(*w0) {
					t.Fatalf("members=%v: w-0 refused between tests after dropping once series", members)
				}
			}
		})

		t.Run("pool_spent_then_once_series_refuses_without_dirtying_trail", func(t *testing.T) {
			p0 := mkAt("p-0", base.Add(-time.Hour), models.LifetimeSession, false)
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(nil, []*models.Mock{p0}, models.BaseTime, win0End)
			mm.ServeExactPool("k1", []string{"p-0"})

			if !mm.DeleteUnFilteredMock(*p0) {
				t.Fatal("initial pool delete of p-0 failed")
			}
			mm.SetPoolOnce([]string{"s-once"})
			mm.SetPoolSeries(map[string][]string{"s-once": {"p-0"}})

			unf, err := mm.GetUnFilteredMocks()
			if err != nil {
				t.Fatalf("GetUnFilteredMocks: %v", err)
			}
			if hasMockNamed(unf, "p-0") != nil {
				t.Fatal("read showed already-spent pool mock p-0 after adding to once series")
			}
			if !mm.MockSpent("p-0") {
				t.Fatal("MockSpent(p-0) = false after adding spent pool mock to once series, want true")
			}
			if mm.DeleteUnFilteredMock(*p0) {
				t.Fatal("consume served already-spent pool mock p-0")
			}
			if st := mm.outsideNow(); st != nil {
				if _, dirty := st.trailUsed.Load("p-0"); dirty {
					t.Fatal("refused pool consume dirtied st.trailUsed for p-0")
				}
			}
		})
	})

	// Pins main's late-commit rule (exact.go: "a test's call that commits after
	// its end is still the window's"): a recording staged in the current
	// stagingEpoch that leaves the live trees on a mid-epoch per-test restage
	// is still accepted by an unguarded late commit in the same epoch, whereas
	// a new stagingEpoch (BaseTime) refuses it.
	t.Run("late_commit_across_mid_epoch_restage_served_but_new_epoch_refused", func(t *testing.T) {
		w0 := mkAt("w-late", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-next", base.Add(11*time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		// Initial BaseTime staging includes w-late.
		mm.SetMocksWithWindow([]*models.Mock{w0}, []*models.Mock{u0}, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"w-late", "u-0"})
		mm.ServeExactTest("tA", nil)

		// Read w-late during tA (triggers prepareOutside for this epoch).
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected initial consume of u-0 to succeed")
		}
		// Mid-epoch per-test restage replaces m.filtered with f-next, removing
		// w-late from the live trees while staying in the same stagingEpoch.
		mm.SetMocksWithWindow([]*models.Mock{f1}, []*models.Mock{u0}, win1Start, win1End)

		// Unguarded late commit of w-late in the same epoch still succeeds.
		if !mm.MarkMockAsUsed(*w0) {
			t.Fatal("late commit of same-epoch w-late after mid-epoch restage was refused")
		}

		// A new stagingEpoch (BaseTime) without w-late2 must refuse it.
		wOld := mkAt("w-old-epoch", base.Add(2*time.Second), models.LifetimePerTest, true)
		mm2 := NewMockManager(nil, nil, zap.NewNop())
		defer mm2.Close()
		mm2.SetMocksWithWindow([]*models.Mock{wOld}, []*models.Mock{u0}, models.BaseTime, win0End)
		mm2.ServeExactWorker([]string{"w-old-epoch", "u-0"})
		mm2.ServeExactTest("tA", nil)
		if !mm2.MarkMockAsUsed(*u0) {
			t.Fatal("expected initial consume of u-0 in mm2 to succeed")
		}
		// Start a NEW stagingEpoch (BaseTime) without w-old-epoch.
		mm2.SetMocksWithWindow([]*models.Mock{f1}, []*models.Mock{u0}, models.BaseTime, win1End)
		if mm2.MarkMockAsUsed(*wOld) {
			t.Fatal("mock from a previous stagingEpoch must be refused after BaseTime restage")
		}
	})

	// Pins that when a recording's name is replaced mid-epoch with a different
	// recording (new timestamp), the live tree takes precedence: the stale copy
	// is refused and the fresh live copy is served.
	t.Run("mid_epoch_same_name_replacement_refuses_stale_serves_fresh", func(t *testing.T) {
		oldU := mkAt("u-same", base.Add(-2*time.Hour), models.LifetimeSession, false)
		newU := mkAt("u-same", base.Add(-time.Hour), models.LifetimeSession, false)
		other := mkAt("u-other", base.Add(-30*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{oldU, other}, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"u-same", "u-other"})
		mm.ServeExactTest("tA", nil)

		// Prepare outsideState while oldU is staged.
		if !mm.MarkMockAsUsed(*other) {
			t.Fatal("expected initial consume of u-other to succeed")
		}
		// Replace u-same mid-epoch with newU (different timestamp).
		mm.SetUnFilteredMocks([]*models.Mock{newU, other})

		if mm.MarkMockAsUsed(*oldU) {
			t.Fatal("stale u-same with pre-replacement timestamp must be refused")
		}
		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		live := hasMockNamed(unf, "u-same")
		if live == nil {
			t.Fatal("expected fresh u-same visible on read")
		}
		if !mm.MarkMockAsUsed(*live) {
			t.Fatal("fresh live u-same refused on consume")
		}
	})

	// Pins servedAsIn resolving mid-epoch live recordings when exact
	// serving is OFF (ExactServing()==false) under proven+learnEnded, avoiding
	// false unstaged warnings and false LearnedAfterEnd=true verdict loss.
	t.Run("exact_off_learn_ended_mid_epoch_served_as_in", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u0.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)
		u1.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}

		core, logs := observer.New(zapcore.WarnLevel)
		mm := NewMockManager(nil, nil, zap.New(core))
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, models.BaseTime, win0End)
		mm.SetLearnEnded(true)
		if mm.ExactServing() {
			t.Fatal("precondition: expected ExactServing()==false")
		}

		// Initial consume prepares outsideState with only u-0 staged.
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected initial MarkMockAsUsed(u-0) to succeed")
		}
		// Mid-epoch restage adds u-1 while exact serving remains off.
		mm.SetUnFilteredMocks([]*models.Mock{u0, u1})
		if !mm.MarkMockAsUsed(*u1) {
			t.Fatal("expected MarkMockAsUsed(u-1) to succeed")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected unstaged warnings with exact serving off: %v", logs.All())
		}
		if mm.learnedAfterEndNamed(u1) {
			t.Fatal("u-1 carrying only its staged noise was falsely flagged learnedAfterEnd with exact serving off")
		}
		for _, st := range mm.GetConsumedMocks() {
			if st.Name == "u-1" && st.LearnedAfterEnd {
				t.Fatal("consumed u-1 had LearnedAfterEnd=true with exact serving off")
			}
		}
	})

	// Pins the incrementally maintained TreeDb.byName index
	// across every tree mutation (insert, overwrite, insertBatchIncremental,
	// removeBatchIncremental, delete, deleteMockReturning, deleteByName,
	// swapValue, removeValue, update exact+ID-index, duplicate names,
	// deleteAll, and deleteStartupMockFrom).
	t.Run("incremental_treedb_byname_index_across_all_mutations", func(t *testing.T) {
		db := NewTreeDb(customComparator)
		k1 := models.TestModeInfo{ID: 1, SortOrder: 1}
		k2 := models.TestModeInfo{ID: 2, SortOrder: 2}
		k3 := models.TestModeInfo{ID: 3, SortOrder: 3}
		k4 := models.TestModeInfo{ID: 4, SortOrder: 4}
		k5 := models.TestModeInfo{ID: 5, SortOrder: 5}
		k6 := models.TestModeInfo{ID: 6, SortOrder: 6}

		m1 := mkAt("m-1", base.Add(time.Second), models.LifetimeSession, false)
		m1.TestModeInfo = k1
		m1b := mkAt("m-1b", base.Add(2*time.Second), models.LifetimeSession, false)
		m1b.TestModeInfo = k1
		m2 := mkAt("m-2", base.Add(3*time.Second), models.LifetimeSession, false)
		m2.TestModeInfo = k2
		m3 := mkAt("m-3", base.Add(4*time.Second), models.LifetimeSession, false)
		m3.TestModeInfo = k3
		m4 := mkAt("m-4", base.Add(5*time.Second), models.LifetimeSession, false)
		m4.TestModeInfo = k4
		m5 := mkAt("m-5", base.Add(6*time.Second), models.LifetimeSession, false)
		m5.TestModeInfo = k5
		m6 := mkAt("m-6", base.Add(7*time.Second), models.LifetimeSession, false)
		m6.TestModeInfo = k6

		// Query before insert (miss), insert, then overwrite same key.
		if db.findByName("m-1") != nil {
			t.Fatal("expected nil before insert")
		}
		db.insert(k1, m1)
		if got := db.findByName("m-1"); got != m1 {
			t.Fatalf("after insert: findByName(m-1) = %v, want %v", got, m1)
		}
		db.insert(k1, m1b)
		if db.findByName("m-1") != nil {
			t.Fatal("overwritten name m-1 lingered in byName")
		}
		if got := db.findByName("m-1b"); got != m1b {
			t.Fatalf("after overwrite insert: findByName(m-1b) = %v, want %v", got, m1b)
		}

		// insertBatchIncremental + removeBatchIncremental.
		db.insertBatchIncremental([]treeBatchEntry{{key: k2, mk: m2}, {key: k3, mk: m3}, {key: k4, mk: m4}, {key: k5, mk: m5}, {key: k6, mk: m6}})
		if db.findByName("m-2") != m2 || db.findByName("m-6") != m6 {
			t.Fatal("insertBatchIncremental did not index entries by name")
		}
		if n := db.removeBatchIncremental([]models.TestModeInfo{k2}); n != 1 {
			t.Fatalf("removeBatchIncremental returned %d, want 1", n)
		}
		if db.findByName("m-2") != nil {
			t.Fatal("removeBatchIncremental left m-2 in byName")
		}

		// delete, deleteMockReturning, deleteByName, removeValue.
		if !db.delete(k3) {
			t.Fatal("delete(k3) failed")
		}
		if db.findByName("m-3") != nil {
			t.Fatal("delete left m-3 in byName")
		}
		if ok, _ := db.deleteMockReturning(k4, *m4); !ok {
			t.Fatal("deleteMockReturning(k4) failed")
		}
		if db.findByName("m-4") != nil {
			t.Fatal("deleteMockReturning left m-4 in byName")
		}
		if !db.deleteByName("m-5") {
			t.Fatal("deleteByName(m-5) failed")
		}
		if db.findByName("m-5") != nil {
			t.Fatal("deleteByName left m-5 in byName")
		}
		if !db.removeValue(k6, m6) {
			t.Fatal("removeValue(k6) failed")
		}
		if db.findByName("m-6") != nil {
			t.Fatal("removeValue left m-6 in byName")
		}

		// swapValue replaces pointer in byName.
		m1Swapped := m1b.ShallowCopy()
		if !db.swapValue(k1, m1b, m1Swapped) {
			t.Fatal("swapValue(k1) failed")
		}
		if got := db.findByName("m-1b"); got != m1Swapped {
			t.Fatalf("after swapValue: findByName(m-1b) = %p, want %p", got, m1Swapped)
		}

		// update (exact branch) + update (ID-index fallback branch).
		k1New := models.TestModeInfo{ID: 1, SortOrder: 50}
		m1Upd := m1Swapped.ShallowCopy()
		m1Upd.TestModeInfo = k1New
		if !db.update(k1, k1New, m1Upd, *m1Swapped) {
			t.Fatal("update(exact) failed")
		}
		if got := db.findByName("m-1b"); got != m1Upd {
			t.Fatalf("after exact update: findByName(m-1b) = %p, want %p", got, m1Upd)
		}
		k1Newer := models.TestModeInfo{ID: 1, SortOrder: 99}
		m1Upd2 := m1Upd.ShallowCopy()
		m1Upd2.TestModeInfo = k1Newer
		// Pass stale oldKey k1 (SortOrder 1) to exercise the idIndex fallback branch.
		if !db.update(k1, k1Newer, m1Upd2, *m1Upd) {
			t.Fatal("update(idIndex fallback) failed")
		}
		if got := db.findByName("m-1b"); got != m1Upd2 {
			t.Fatalf("after idIndex update: findByName(m-1b) = %p, want %p", got, m1Upd2)
		}

		// Duplicate mock names: removing primary promotes duplicate; removing
		// secondary keeps primary; removing last deletes map entry.
		dupA := mkAt("dup-x", base.Add(10*time.Second), models.LifetimeSession, false)
		dupB := mkAt("dup-x", base.Add(11*time.Second), models.LifetimeSession, false)
		kDupA := models.TestModeInfo{ID: 20, SortOrder: 20}
		kDupB := models.TestModeInfo{ID: 21, SortOrder: 21}
		dupA.TestModeInfo, dupB.TestModeInfo = kDupA, kDupB
		db.insert(kDupA, dupA)
		db.insert(kDupB, dupB)
		if db.findByName("dup-x") != dupA {
			t.Fatal("expected dupA as primary byName entry")
		}
		if !db.delete(kDupA) {
			t.Fatal("delete(kDupA) failed")
		}
		if db.findByName("dup-x") != dupB {
			t.Fatal("removing primary dupA did not promote dupB in byName")
		}
		db.insert(kDupA, dupA)
		if !db.delete(kDupA) {
			t.Fatal("delete secondary dupA failed")
		}
		if db.findByName("dup-x") != dupB {
			t.Fatal("removing secondary dupA dropped primary dupB from byName")
		}
		if !db.delete(kDupB) {
			t.Fatal("delete last dupB failed")
		}
		if db.findByName("dup-x") != nil {
			t.Fatal("removing last dup-x left entry in byName")
		}

		// Overwriting an existing key via insertBatchIncremental or moving onto
		// an existing distinct newKey via updateReplacingWithKey must evict the
		// replaced mock from byName.
		owOld := mkAt("ow-old", base.Add(12*time.Second), models.LifetimeSession, false)
		owNew := mkAt("ow-new", base.Add(13*time.Second), models.LifetimeSession, false)
		kOw := models.TestModeInfo{ID: 30, SortOrder: 30}
		owOld.TestModeInfo, owNew.TestModeInfo = kOw, kOw
		db.insert(kOw, owOld)
		db.insertBatchIncremental([]treeBatchEntry{{key: kOw, mk: owNew}})
		if db.findByName("ow-old") != nil || db.findByName("ow-new") != owNew {
			t.Fatalf("insertBatchIncremental overwrite left stale byName: old=%v new=%v", db.findByName("ow-old"), db.findByName("ow-new"))
		}
		mvSrc := mkAt("mv-src", base.Add(14*time.Second), models.LifetimeSession, false)
		mvVictim := mkAt("mv-victim", base.Add(15*time.Second), models.LifetimeSession, false)
		kSrc := models.TestModeInfo{ID: 31, SortOrder: 31}
		kVictim := models.TestModeInfo{ID: 32, SortOrder: 32}
		mvSrc.TestModeInfo, mvVictim.TestModeInfo = kSrc, kVictim
		db.insert(kSrc, mvSrc)
		db.insert(kVictim, mvVictim)
		mvMoved := mvSrc.ShallowCopy()
		mvMoved.TestModeInfo = kVictim
		if !db.update(kSrc, kVictim, mvMoved, *mvSrc) {
			t.Fatal("update(kSrc -> existing kVictim) failed")
		}
		if db.findByName("mv-victim") != nil || db.findByName("mv-src") != mvMoved {
			t.Fatalf("update onto existing distinct key left stale byName: victim=%v src=%v", db.findByName("mv-victim"), db.findByName("mv-src"))
		}

		// updateReplacingWithKey via idIndex fallback (stale SortOrder) onto an
		// existing victim key must also evict the victim from byName.
		mvSrcID := mkAt("mv-src-id", base.Add(16*time.Second), models.LifetimeSession, false)
		mvVictimID := mkAt("mv-victim-id", base.Add(17*time.Second), models.LifetimeSession, false)
		kSrcID := models.TestModeInfo{ID: 33, SortOrder: 330}
		kVictimID := models.TestModeInfo{ID: 34, SortOrder: 340}
		mvSrcID.TestModeInfo, mvVictimID.TestModeInfo = kSrcID, kVictimID
		db.insert(kSrcID, mvSrcID)
		db.insert(kVictimID, mvVictimID)
		staleKey := models.TestModeInfo{ID: 33, SortOrder: 1}
		mvMovedID := mvSrcID.ShallowCopy()
		mvMovedID.TestModeInfo = kVictimID
		if !db.update(staleKey, kVictimID, mvMovedID, *mvSrcID) {
			t.Fatal("update(staleKey -> existing kVictimID via idIndex) failed")
		}
		if db.findByName("mv-victim-id") != nil || db.findByName("mv-src-id") != mvMovedID {
			t.Fatalf("idIndex update onto existing distinct key left stale byName: victim=%v src=%v", db.findByName("mv-victim-id"), db.findByName("mv-src-id"))
		}

		// After a delete removes idIndex[ID] for a shared ID, overwriting the
		// remaining distinct SortOrder key must still evict its previous name
		// from byName (pins the hasDeletes guard on insert's fast path).
		hdA := mkAt("hd-old-a", base.Add(17*time.Second), models.LifetimeSession, false)
		hdB := mkAt("hd-old-b", base.Add(18*time.Second), models.LifetimeSession, false)
		kHdA := models.TestModeInfo{ID: 40, SortOrder: 1}
		kHdB := models.TestModeInfo{ID: 40, SortOrder: 2}
		hdA.TestModeInfo, hdB.TestModeInfo = kHdA, kHdB
		db.insert(kHdA, hdA)
		db.insert(kHdB, hdB)
		db.delete(kHdB) // clears idIndex[40] while kHdA remains resident
		hdNew := mkAt("hd-new-a", base.Add(19*time.Second), models.LifetimeSession, false)
		hdNew.TestModeInfo = kHdA
		db.insert(kHdA, hdNew)
		if db.findByName("hd-old-a") != nil || db.findByName("hd-new-a") != hdNew {
			t.Fatalf("post-delete overwrite with shared ID left stale byName: old=%v new=%v", db.findByName("hd-old-a"), db.findByName("hd-new-a"))
		}

		// deleteAll clears both byName and byNameDup.
		dupDel1 := mkAt("dup-delall", base.Add(18*time.Second), models.LifetimeSession, false)
		dupDel2 := mkAt("dup-delall", base.Add(19*time.Second), models.LifetimeSession, false)
		kDup1 := models.TestModeInfo{ID: 35, SortOrder: 35}
		kDup2 := models.TestModeInfo{ID: 36, SortOrder: 36}
		dupDel1.TestModeInfo, dupDel2.TestModeInfo = kDup1, kDup2
		db.insert(kDup1, dupDel1)
		db.insert(kDup2, dupDel2)
		db.deleteAll()
		if db.findByName("m-1b") != nil || db.findByName("dup-delall") != nil {
			t.Fatal("deleteAll left entries in byName")
		}
		// Re-insert and delete one entry under the same duplicate name: if
		// deleteAll failed to clear byNameDup, removal would promote stale dupDel2.
		dupDel3 := mkAt("dup-delall", base.Add(20*time.Second), models.LifetimeSession, false)
		kDup3 := models.TestModeInfo{ID: 37, SortOrder: 37}
		dupDel3.TestModeInfo = kDup3
		db.insert(kDup3, dupDel3)
		db.delete(kDup3)
		if got := db.findByName("dup-delall"); got != nil {
			t.Fatalf("deleteAll left stale byNameDup entry promoted after re-insert+delete: %v", got)
		}

		// End-to-end startup tree deleteStartupMockFrom + verify non-exact
		// stagings leave all trees unindexed until exact serving / outsideState
		// arms tier name indexing, while per-kind trees always stay unindexed.
		f0 := mkAt("f-0", win0Start.Add(time.Second), models.LifetimePerTest, true)
		s0 := mkAt("s-del", base.Add(-2*time.Hour), models.LifetimeSession, false)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedStartupCutoff(win0Start)
		mm.SetMocksWithWindowThreeTier([]*models.Mock{f0}, []*models.Mock{u0}, []*models.Mock{s0}, win0Start, win0End)
		if mm.filtered.trackByName || mm.unfiltered.trackByName || mm.startup.trackByName {
			t.Fatalf("non-exact staging must leave tier root trees unindexed: filtered=%v unfiltered=%v startup=%v",
				mm.filtered.trackByName, mm.unfiltered.trackByName, mm.startup.trackByName)
		}
		if fk := mm.filteredByKind[models.HTTP]; fk == nil || fk.trackByName || fk.byName != nil {
			t.Fatalf("per-kind filtered tree must stay unindexed: %+v", fk)
		}
		if uk := mm.unfilteredByKind[models.HTTP]; uk == nil || uk.trackByName || uk.byName != nil {
			t.Fatalf("per-kind unfiltered tree must stay unindexed: %+v", uk)
		}
		// Arming exact serving upgrades existing tier roots in place while
		// leaving per-kind trees unindexed.
		mm.ServeExactWorker([]string{"f-0", "u-0", "s-del"})
		if !mm.filtered.trackByName || !mm.unfiltered.trackByName || !mm.startup.trackByName {
			t.Fatalf("after ServeExactWorker tier root trees must track byName: filtered=%v unfiltered=%v startup=%v",
				mm.filtered.trackByName, mm.unfiltered.trackByName, mm.startup.trackByName)
		}
		if fk := mm.filteredByKind[models.HTTP]; fk == nil || fk.trackByName || fk.byName != nil {
			t.Fatalf("per-kind filtered tree must remain unindexed after ServeExactWorker: %+v", fk)
		}
		if uk := mm.unfilteredByKind[models.HTTP]; uk == nil || uk.trackByName || uk.byName != nil {
			t.Fatalf("per-kind unfiltered tree must remain unindexed after ServeExactWorker: %+v", uk)
		}
		if mm.startup.findByName("s-del") == nil {
			t.Fatal("expected s-del in startup.byName after ServeExactWorker")
		}
		if !mm.DeleteStartupMock(*s0) {
			t.Fatal("DeleteStartupMock(s-del) failed")
		}
		if mm.startup.findByName("s-del") != nil {
			t.Fatal("deleteStartupMockFrom left s-del in startup.byName")
		}
	})

	// Pins carryOverPool.reset() clearing p.byName both directly on the pool
	// and end-to-end across a set-boundary BaseTime staging so a prior set's
	// carry mock cannot resolve live or be consumed in the new set.
	t.Run("carry_pool_reset_clears_by_name_index_and_set_boundary", func(t *testing.T) {
		p := newCarryOverPool()
		c1 := mkAt("c-reset-a", base.Add(10*time.Second), models.LifetimePerTest, true)
		p.file([]*models.Mock{c1}, nil)
		if p.lookupByName("c-reset-a") != c1 || !p.hasOrTakenName("c-reset-a") {
			t.Fatal("precondition: filed carry mock must be visible via lookupByName and hasOrTakenName")
		}
		p.reset()
		if got := p.lookupByName("c-reset-a"); got != nil {
			t.Fatalf("after carryOverPool.reset(): lookupByName = %v, want nil", got)
		}
		if p.hasOrTakenName("c-reset-a") {
			t.Fatal("after carryOverPool.reset(): hasOrTakenName = true, want false")
		}

		// Manager-level set boundary: file a late carry mock in set 1, stage
		// set 2 with BaseTime, and verify lookupLiveOutsideMock + MarkMockAsUsed
		// do not resolve or consume set 1's carry mock.
		t.Cleanup(models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Name == "c-set1-late"
		}))
		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t0", Start: win0Start, End: win0End},
			{TestCase: "t1", Start: win1Start, End: win1End},
		})
		set1Carry := mkAt("c-set1-late", win0Start.Add(2*time.Second), models.LifetimePerTest, true)
		set1Other := mkAt("f-set1", win0Start.Add(time.Second), models.LifetimePerTest, true)
		set1Unf := mkAt("u-set1", base.Add(-time.Hour), models.LifetimeSession, false)
		mm.SetMocksWithWindow([]*models.Mock{set1Other, set1Carry}, []*models.Mock{set1Unf}, models.BaseTime, win1End)
		mm.ServeExactWorker([]string{"u-set1", "f-set1", "c-set1-late"})
		mm.ServeExactPool("k1", nil)
		mm.SetMocksWithWindow([]*models.Mock{set1Other, set1Carry}, []*models.Mock{set1Unf}, win0Start, win0End)
		// Advance to test 1 window after set1Carry so set1Carry is filed into mm.carry.
		mm.SetMocksWithWindow([]*models.Mock{set1Other}, []*models.Mock{set1Unf}, win1Start, win1End)
		if mm.carry.lookupByName("c-set1-late") == nil {
			t.Fatal("precondition: set1Carry should be filed in carryOver pool")
		}
		// Set 2 starts with BaseTime: resets carryOver pool.
		set2Unf := mkAt("u-set2", base.Add(-30*time.Minute), models.LifetimeSession, false)
		mm.SetMocksWithWindow(nil, []*models.Mock{set2Unf}, models.BaseTime, win1End.Add(30*time.Second))
		mm.ServeExactWorker([]string{"u-set2", "c-set1-late"})
		mm.ServeExactPool("k1", nil)
		if live := mm.lookupLiveOutsideMock(set1Carry); live != nil {
			t.Fatalf("lookupLiveOutsideMock resolved set-1 carry mock %q live after set-2 BaseTime staging", live.Name)
		}
		if mm.MarkMockAsUsed(*set1Carry) {
			t.Fatal("MarkMockAsUsed consumed set-1 carry mock after set-2 BaseTime staging")
		}
	})

	// Pins O(1) carryOverPool.lookupByName on hits, misses, and duplicate names
	// in recorded order both within a single file() call and across separate
	// out-of-order file() calls.
	t.Run("carry_over_pool_byname_duplicate_ordering", func(t *testing.T) {
		for _, separateCalls := range []bool{false, true} {
			p := newCarryOverPool()
			late := mkAt("c-dup", base.Add(20*time.Second), models.LifetimePerTest, true)
			early := mkAt("c-dup", base.Add(10*time.Second), models.LifetimePerTest, true)
			if separateCalls {
				p.file([]*models.Mock{late}, nil)
				p.file([]*models.Mock{early}, nil)
			} else {
				p.file([]*models.Mock{late, early}, nil)
			}
			if got := p.lookupByName("c-dup"); got != early {
				t.Fatalf("separateCalls=%v: lookupByName(c-dup) = %v, want earliest-recorded %v", separateCalls, got, early)
			}
			if _, ok := p.take(*early); !ok {
				t.Fatalf("separateCalls=%v: take(early) failed", separateCalls)
			}
			if got := p.lookupByName("c-dup"); got != late {
				t.Fatalf("separateCalls=%v: after taking early: lookupByName(c-dup) = %v, want %v", separateCalls, got, late)
			}
			if _, ok := p.take(*late); !ok {
				t.Fatalf("separateCalls=%v: take(late) failed", separateCalls)
			}
			if got := p.lookupByName("c-dup"); got != nil {
				t.Fatalf("separateCalls=%v: after taking all: lookupByName(c-dup) = %v, want nil", separateCalls, got)
			}
		}
	})

	// Pins TreeDb.findByKeyOrID's idIndex fallback when a mock has
	// been restamped to a higher SortOrder under the same ID.
	t.Run("find_by_key_or_id_fallback_on_restamped_sort_order", func(t *testing.T) {
		db := NewTreeDb(customComparator)
		kOld := models.TestModeInfo{ID: 7, SortOrder: 1}
		kNew := models.TestModeInfo{ID: 7, SortOrder: 99}
		mk := mkAt("restamped-1", base.Add(time.Second), models.LifetimeSession, false)
		mk.TestModeInfo = kOld
		db.insert(kOld, mk)

		updated := mk.ShallowCopy()
		updated.TestModeInfo = kNew
		if !db.update(kOld, kNew, updated, *mk) {
			t.Fatal("update(kOld -> kNew) failed")
		}
		staleCaller := mk.ShallowCopy()
		staleCaller.TestModeInfo = kOld
		if got := db.findByKeyOrID(staleCaller); got != updated {
			t.Fatalf("findByKeyOrID with stale SortOrder = %v, want %v via idIndex fallback", got, updated)
		}
	})

	// Pins that a mid-epoch addition resolved while live is
	// cached in st.admitted so a subsequent late commit after removal in the
	// same stagingEpoch succeeds, while a mid-epoch addition removed before
	// anything ever resolved it is refused.
	t.Run("admitted_caches_resolved_mid_epoch_mock_for_late_commit", func(t *testing.T) {
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		uMidResolved := mkAt("u-mid-resolved", base.Add(-50*time.Minute), models.LifetimeSession, false)
		uMidUnseen := mkAt("u-mid-unseen", base.Add(-49*time.Minute), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"u-0", "u-mid-resolved", "u-mid-unseen"})
		mm.ServeExactTest("tA", nil)

		// Prepare outsideState with only u-0.
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("initial consume of u-0 failed")
		}
		// Add both mid-epoch; resolve only u-mid-resolved while live.
		mm.SetUnFilteredMocks([]*models.Mock{u0, uMidResolved, uMidUnseen})
		if got := mm.stagedRecording(uMidResolved); got == nil || got.Name != "u-mid-resolved" {
			t.Fatalf("stagedRecording(u-mid-resolved) = %v, want live mock", got)
		}
		// Remove both mid-epoch within the same stagingEpoch.
		mm.SetUnFilteredMocks([]*models.Mock{u0})

		// Previously resolved mid-epoch mock succeeds via st.admitted.
		if !mm.MarkMockAsUsed(*uMidResolved) {
			t.Fatal("late commit of previously resolved mid-epoch mock u-mid-resolved failed")
		}
		// Never-resolved mid-epoch mock is refused (history-dependent late-commit rule).
		if mm.MarkMockAsUsed(*uMidUnseen) {
			t.Fatal("late commit of never-resolved mid-epoch mock u-mid-unseen should be refused")
		}
	})

	// Pins that prepareOutside snapshots m.carry into st.staged so a
	// carry-over mock staged at epoch start still resolves for a late commit
	// even if removed from m.carry.
	t.Run("carry_over_staged_at_epoch_start_survives_late_commit_after_take", func(t *testing.T) {
		t.Cleanup(models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Name == "carry-snap"
		}))
		carrySnap := mkAt("carry-snap", base.Add(time.Second), models.LifetimePerTest, true)
		f1 := mkAt("f-1", base.Add(11*time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "t0", Start: win0Start, End: win0End},
			{TestCase: "t1", Start: win1Start, End: win1End},
		})
		// Move carry-snap into m.carry BEFORE prepareOutside runs: stage in
		// win0 (not BaseTime startup) then advance to win1.
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, models.BaseTime, win0End)
		mm.SetMocksWithWindow([]*models.Mock{carrySnap}, []*models.Mock{u0}, win0Start, win0End)
		mm.SetMocksWithWindow([]*models.Mock{f1}, []*models.Mock{u0}, win1Start, win1End)
		if mm.carry.lookupByName("carry-snap") == nil {
			t.Fatal("precondition: carry-snap not in m.carry before prepareOutside")
		}
		mm.ServeExactWorker([]string{"u-0", "carry-snap"})
		mm.ServeExactTest("t1", nil)

		// prepareOutside snapshots m.carry into st.staged.
		mm.prepareOutside()

		// Remove carry-snap from m.carry (no longer in any live tier).
		if _, taken := mm.carry.take(*carrySnap); !taken {
			t.Fatal("precondition: expected mm.carry.take(carry-snap) to succeed")
		}
		if mm.carry.lookupByName("carry-snap") != nil {
			t.Fatal("precondition: carry-snap still in m.carry after take")
		}
		// Late commit must still resolve carry-snap via st.staged.
		if !mm.MarkMockAsUsed(*carrySnap) {
			t.Fatal("carry-snap snapshotted at prepareOutside was refused after leaving m.carry")
		}
	})

	// Pins that rearmAppStart ranges st.deliveryUsed so a non-series
	// broker message delivery consumed between tests before a boot-epoch-gated
	// rearm is included in evictedBefore and retired instead of re-staged.
	t.Run("rearm_app_start_includes_delivery_used_in_evicted_before", func(t *testing.T) {
		prev := rearmRequiresBootEpoch.Swap(true)
		t.Cleanup(func() { rearmRequiresBootEpoch.Store(prev) })
		t.Cleanup(models.RegisterMessageDelivery(models.HTTP, func(m *models.Mock) bool {
			return m != nil && m.Name == "deliv-boot"
		}))

		bootMulti := mkAt("boot-multi", base.Add(-2*time.Hour), models.LifetimePerTest, true)
		bootMulti.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/multi"}
		bootMulti.Spec.Metadata["keploy.boot_epoch"] = "1"

		delivBoot := mkAt("deliv-boot", base.Add(-30*time.Minute), models.LifetimePerTest, true)
		delivBoot.Spec.HTTPReq = &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/delivery"}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SeedStartupCutoff(win0Start)
		mm.SetMocksWithWindow([]*models.Mock{bootMulti, delivBoot}, nil, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"deliv-boot"})
		mm.ServeExactPool("k1", nil)

		if mm.startup.findByName("deliv-boot") == nil {
			t.Fatal("precondition: deliv-boot not staged in m.startup before rearm")
		}
		if before, err := mm.GetStartupMocks(); err != nil || hasMockNamed(before, "deliv-boot") == nil {
			t.Fatalf("precondition: GetStartupMocks before rearm missing deliv-boot (err=%v)", err)
		}

		// Consume deliv-boot directly via consumeBetween so st.deliveryUsed is
		// the sole spend record (without marking consumedList Deleted, which
		// would mask a missing st.deliveryUsed.Range loop in rearmAppStart).
		mm.prepareOutside()
		if v, _ := mm.consumeBetween(delivBoot); v != exactServed {
			t.Fatalf("consumeBetween(deliv-boot) = %v, want exactServed", v)
		}
		if st := mm.outsideNow(); st != nil {
			if _, ok := st.deliveryUsed.Load("deliv-boot"); !ok {
				t.Fatal("precondition: deliv-boot not recorded in st.deliveryUsed")
			}
			if _, ok := st.spent.Load("deliv-boot"); ok {
				t.Fatal("precondition: deliv-boot unexpectedly in st.spent")
			}
			if _, ok := st.trailUsed.Load("deliv-boot"); ok {
				t.Fatal("precondition: deliv-boot unexpectedly in st.trailUsed")
			}
		}

		if err := mm.RearmAppStart(); err != nil {
			t.Fatalf("RearmAppStart() = %v, want nil", err)
		}
		if mm.startup.findByName("deliv-boot") != nil {
			t.Fatal("consumed delivery deliv-boot was re-staged into m.startup after boot-epoch-gated RearmAppStart")
		}
		got, err := mm.GetStartupMocks()
		if err != nil {
			t.Fatalf("GetStartupMocks after rearm: %v", err)
		}
		if hasMockNamed(got, "deliv-boot") != nil {
			t.Fatal("consumed delivery deliv-boot was returned by GetStartupMocks after boot-epoch-gated RearmAppStart")
		}
	})

	// Pins read/consume parity for a mock spent in st.spent while
	// outside worker scope and later included in worker scope between tests
	// (both read and consume ignore st.spent for !windowed && isWorker).
	t.Run("between_tests_worker_read_and_consume_ignore_prior_pool_spent", func(t *testing.T) {
		w0 := mkAt("w-reclassified", base.Add(-time.Hour), models.LifetimeSession, false)

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{w0}, models.BaseTime, win0End)
		mm.ServeExactPool("k1", []string{"w-reclassified"})

		// Spend w-reclassified as a pool mock -> writes st.spent.
		if !mm.DeleteUnFilteredMock(*w0) {
			t.Fatal("initial pool delete of w-reclassified failed")
		}
		if !mm.MockSpent("w-reclassified") {
			t.Fatal("precondition: w-reclassified should be spent as a pool mock")
		}

		// Reclassify w-reclassified into worker scope between tests.
		mm.ServeExactWorker([]string{"w-reclassified"})
		mm.ServeExactPool("k1", nil)

		unf, err := mm.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks: %v", err)
		}
		if hasMockNamed(unf, "w-reclassified") == nil {
			t.Fatal("between-tests worker read hid w-reclassified due to prior st.spent")
		}
		if mm.MockSpent("w-reclassified") {
			t.Fatal("MockSpent(w-reclassified) = true for between-tests worker, want false")
		}
		if !mm.MarkMockAsUsed(*w0) {
			t.Fatal("between-tests worker consume refused w-reclassified")
		}
	})

	// Pins stagedRecording resolving a mid-epoch live addition
	// instead of falling back to the stale st.staged snapshot.
	t.Run("staged_recording_resolves_mid_epoch_live_mock", func(t *testing.T) {
		u0 := mkAt("u-0", base.Add(-time.Hour), models.LifetimeSession, false)
		u1 := mkAt("u-1", base.Add(-59*time.Minute), models.LifetimeSession, false)
		u1.Spec.ReqBodyNoise = map[string][]string{"body.staged": {}}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(nil, []*models.Mock{u0}, models.BaseTime, win0End)
		mm.ServeExactWorker([]string{"u-0", "u-1"})
		mm.ServeExactPool("k1", nil)

		// Prepare outsideState before u-1 exists.
		mm.prepareOutside()

		// Add u-1 mid-epoch and pass a bare caller copy without staged noise.
		mm.SetUnFilteredMocks([]*models.Mock{u0, u1})
		callerCopy := u1.ShallowCopy()
		callerCopy.Spec.ReqBodyNoise = nil

		got := mm.stagedRecording(callerCopy)
		if got == callerCopy || got.Spec.ReqBodyNoise["body.staged"] == nil {
			t.Fatalf("stagedRecording did not resolve mid-epoch live u-1 (got=%p caller=%p noise=%v)", got, callerCopy, got.Spec.ReqBodyNoise)
		}
	})

	// Pins that prepareOutside arms tier name indexing even when exact serving
	// is never enabled (proven switch on, post-learn path), so key-miss live
	// lookups against the startup tier still resolve by name.
	t.Run("prepare_outside_arms_tier_name_indexes_without_exact_serving", func(t *testing.T) {
		provenswitch.Pin(true)
		t.Cleanup(provenswitch.Unpin)

		f0 := mkAt("f-noexact", win0Start.Add(time.Second), models.LifetimePerTest, true)
		u0 := mkAt("u-noexact", base.Add(-time.Hour), models.LifetimeSession, false)
		s0 := mkAt("s-noexact-0", base.Add(-2*time.Hour), models.LifetimeSession, false)
		s1 := mkAt("s-noexact-1", base.Add(-90*time.Minute), models.LifetimeSession, false)
		s1.Spec.ReqBodyNoise = map[string][]string{"body.id": {}}

		core, logs := observer.New(zapcore.WarnLevel)
		mm := NewMockManager(nil, nil, zap.New(core))
		defer mm.Close()
		mm.SeedStartupCutoff(win0Start)
		mm.SetMocksWithWindowThreeTier([]*models.Mock{f0}, []*models.Mock{u0}, []*models.Mock{s0}, models.BaseTime, win0End)
		mm.SetLearnEnded(true)
		if mm.ExactServing() {
			t.Fatal("precondition: expected ExactServing()==false")
		}
		if mm.filtered.trackByName || mm.unfiltered.trackByName || mm.startup.trackByName {
			t.Fatalf("precondition: expected unarmed tier roots, got filtered=%v unfiltered=%v startup=%v",
				mm.filtered.trackByName, mm.unfiltered.trackByName, mm.startup.trackByName)
		}

		// MarkMockAsUsed calls prepareOutside directly without any
		// ServeExact* call (and learnedAfterEndNamed below enters
		// servedAsNamed -> prepareOutside), which must arm all three roots.
		if !mm.MarkMockAsUsed(*u0) {
			t.Fatal("expected initial MarkMockAsUsed(u-noexact) to succeed")
		}
		if !mm.filtered.trackByName || !mm.unfiltered.trackByName || !mm.startup.trackByName {
			t.Fatalf("prepareOutside did not arm tier roots: filtered=%v unfiltered=%v startup=%v",
				mm.filtered.trackByName, mm.unfiltered.trackByName, mm.startup.trackByName)
		}

		// Stage a mid-epoch startup recording and resolve it with a mismatched
		// tier-local key so lookupLiveOutsideMock must use startup.findByName.
		mm.SetMocksWithWindowThreeTier([]*models.Mock{f0}, []*models.Mock{u0}, []*models.Mock{s0, s1}, win1Start, win1End)
		callerS1 := s1.ShallowCopy()
		callerS1.TestModeInfo.ID = -999
		callerS1.TestModeInfo.SortOrder = -999
		if live := mm.lookupLiveOutsideMock(callerS1); live == nil || live.Name != "s-noexact-1" {
			t.Fatalf("lookupLiveOutsideMock on key miss returned %v, want s-noexact-1", live)
		}
		if !mm.MarkMockAsUsed(*callerS1) {
			t.Fatal("MarkMockAsUsed(callerS1) failed on post-learn non-exact path")
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected unstaged warnings after prepareOutside arming: %v", logs.All())
		}
		if mm.learnedAfterEndNamed(callerS1) {
			t.Fatal("startup mock carrying staged noise was falsely flagged learnedAfterEnd")
		}
	})

	// Pins the publish barriers in publishFiltered, publishUnfiltered, and
	// publishStartupLocked so a tier root built before arming cannot be
	// published unindexed after enableTierNameIndexes returns, and verifies
	// ensureKindTrees keeps per-kind trees unindexed.
	t.Run("publish_barriers_upgrade_pre_arm_tier_roots", func(t *testing.T) {
		t.Run("filtered", func(t *testing.T) {
			f1 := mkAt("f-bar", win0Start.Add(time.Second), models.LifetimePerTest, true)
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			b := mm.buildTier([]*models.Mock{f1}, true)
			if b.tree.trackByName {
				t.Fatal("precondition: buildTier on unarmed manager produced indexed filtered root")
			}
			mm.enableTierNameIndexes()
			mm.publishFiltered(b, false)
			if !mm.filtered.trackByName {
				t.Fatal("publishFiltered published an unindexed root after arming")
			}
			if got := mm.filtered.findByName("f-bar"); got == nil || got.Name != "f-bar" {
				t.Fatalf("mm.filtered.findByName(f-bar) = %v, want f-bar", got)
			}
		})

		t.Run("unfiltered", func(t *testing.T) {
			u1 := mkAt("u-bar", base.Add(-time.Hour), models.LifetimeSession, false)
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			b := mm.buildTier([]*models.Mock{u1}, false)
			if b.tree.trackByName {
				t.Fatal("precondition: buildTier on unarmed manager produced indexed unfiltered root")
			}
			mm.enableTierNameIndexes()
			mm.publishUnfiltered(b, false)
			if !mm.unfiltered.trackByName {
				t.Fatal("publishUnfiltered published an unindexed root after arming")
			}
			if got := mm.unfiltered.findByName("u-bar"); got == nil || got.Name != "u-bar" {
				t.Fatalf("mm.unfiltered.findByName(u-bar) = %v, want u-bar", got)
			}
		})

		t.Run("startup", func(t *testing.T) {
			s1 := mkAt("s-bar", base.Add(-2*time.Hour), models.LifetimeSession, false)
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			newStartup := newTreeDbUnindexedWithCap(customComparator, 1)
			k := models.TestModeInfo{ID: 1, SortOrder: 1}
			s1.TestModeInfo = k
			newStartup.insert(k, s1)
			if newStartup.trackByName {
				t.Fatal("precondition: newStartup should start unindexed")
			}
			mm.enableTierNameIndexes()
			mm.treesMu.Lock()
			mm.publishStartupLocked(newStartup, map[*models.Mock]models.TestModeInfo{s1: k}, map[string]struct{}{"s-bar": {}}, false)
			mm.treesMu.Unlock()
			if !mm.startup.trackByName {
				t.Fatal("publishStartupLocked published an unindexed root after arming")
			}
			if got := mm.startup.findByName("s-bar"); got == nil || got.Name != "s-bar" {
				t.Fatalf("mm.startup.findByName(s-bar) = %v, want s-bar", got)
			}
		})

		t.Run("ensure_kind_trees_unindexed", func(t *testing.T) {
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			fk, uk := mm.ensureKindTrees(models.HTTP)
			if fk == nil || fk.trackByName || fk.byName != nil {
				t.Fatalf("ensureKindTrees created indexed filtered kind tree: nil=%v trackByName=%v hasMap=%v",
					fk == nil, fk != nil && fk.trackByName, fk != nil && fk.byName != nil)
			}
			if uk == nil || uk.trackByName || uk.byName != nil {
				t.Fatalf("ensureKindTrees created indexed unfiltered kind tree: nil=%v trackByName=%v hasMap=%v",
					uk == nil, uk != nil && uk.trackByName, uk != nil && uk.byName != nil)
			}
		})
	})

	// Pins hasDeletes upkeep across every mutator that removes from rbt/idIndex:
	// when two distinct SortOrders share an ID, removing the second clears
	// idIndex[ID] while the first stays resident, so a subsequent overwrite of
	// the first key must still evict its old name from byName.
	t.Run("has_deletes_shared_id_guard_across_all_removal_mutators", func(t *testing.T) {
		kA := models.TestModeInfo{ID: 77, SortOrder: 1}
		kB := models.TestModeInfo{ID: 77, SortOrder: 2}
		kC := models.TestModeInfo{ID: 88, SortOrder: 3}
		staleID77 := models.TestModeInfo{ID: 77, SortOrder: 999}

		cases := []struct {
			name   string
			remove func(t *testing.T, mm *MockManager, db *TreeDb, oldB, movedB *models.Mock)
		}{
			{
				name: "delete",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, _ *models.Mock, _ *models.Mock) {
					if !db.delete(kB) {
						t.Fatal("delete(kB) returned false")
					}
				},
			},
			{
				name: "removeBatchIncremental",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, _ *models.Mock, _ *models.Mock) {
					if n := db.removeBatchIncremental([]models.TestModeInfo{kB}); n != 1 {
						t.Fatalf("removeBatchIncremental(kB) = %d, want 1", n)
					}
				},
			},
			{
				name: "deleteMockReturning",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, oldB *models.Mock, _ *models.Mock) {
					if ok, _ := db.deleteMockReturning(kB, *oldB); !ok {
						t.Fatal("deleteMockReturning(kB) returned false")
					}
				},
			},
			{
				name: "deleteByName",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, oldB *models.Mock, _ *models.Mock) {
					if !db.deleteByName(oldB.Name) {
						t.Fatal("deleteByName(oldB) returned false")
					}
				},
			},
			{
				name: "removeValue",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, oldB *models.Mock, _ *models.Mock) {
					if !db.removeValue(kB, oldB) {
						t.Fatal("removeValue(kB, oldB) returned false")
					}
				},
			},
			{
				name: "updateReplacingWithKey_direct",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, oldB, movedB *models.Mock) {
					if ok, _, _ := db.updateReplacingWithKey(kB, kC, movedB, *oldB); !ok {
						t.Fatal("updateReplacingWithKey direct branch returned false")
					}
				},
			},
			{
				name: "updateReplacingWithKey_id_fallback",
				remove: func(t *testing.T, _ *MockManager, db *TreeDb, oldB, movedB *models.Mock) {
					if ok, _, _ := db.updateReplacingWithKey(staleID77, kC, movedB, *oldB); !ok {
						t.Fatal("updateReplacingWithKey ID-fallback branch returned false")
					}
				},
			},
			{
				name: "deleteStartupMockFrom",
				remove: func(t *testing.T, mm *MockManager, db *TreeDb, oldB *models.Mock, _ *models.Mock) {
					if !mm.deleteStartupMockFrom(db, *oldB) {
						t.Fatal("deleteStartupMockFrom(oldB) returned false")
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				mm := NewMockManager(nil, nil, zap.NewNop())
				defer mm.Close()
				db := newTreeDbIndexed(customComparator, 4)
				oldA := mkAt("old-a", base.Add(time.Second), models.LifetimeSession, false)
				oldA.TestModeInfo = kA
				oldB := mkAt("old-b", base.Add(2*time.Second), models.LifetimeSession, false)
				oldB.TestModeInfo = kB
				movedB := mkAt("moved-b", base.Add(3*time.Second), models.LifetimeSession, false)
				movedB.TestModeInfo = kC
				newA := mkAt("new-a", base.Add(4*time.Second), models.LifetimeSession, false)
				newA.TestModeInfo = kA

				db.insert(kA, oldA)
				db.insert(kB, oldB)
				tc.remove(t, mm, db, oldB, movedB)
				db.insert(kA, newA)

				if got := db.findByName("old-a"); got != nil {
					t.Fatalf("after %s + overwrite(kA): stale old-a remained in byName (%v)", tc.name, got)
				}
				if got := db.findByName("new-a"); got != newA {
					t.Fatalf("after %s + overwrite(kA): findByName(new-a) = %v, want %v", tc.name, got, newA)
				}
			})
		}
	})

	// Randomized property check across every TreeDb mutator (including
	// late enableNameIndex mid-sequence), verifying exact parity between
	// byName/byNameDup and a fresh rebuild from rbt after every operation.
	t.Run("treedb_byname_property_and_late_enable", func(t *testing.T) {
		names := []string{"n0", "n1", "n2", "n3", "n4", "n5"}
		verifyIndex := func(t *testing.T, db *TreeDb, seed int64, step int) {
			t.Helper()
			db.mu.RLock()
			defer db.mu.RUnlock()
			if !db.trackByName {
				if db.byName != nil || db.byNameDup != nil {
					t.Fatalf("seed=%d step=%d: unindexed tree has non-nil name maps", seed, step)
				}
				return
			}
			want := make(map[string]map[*models.Mock]int)
			it := db.rbt.Iterator()
			for it.Next() {
				mk, ok := it.Value().(*models.Mock)
				if !ok || mk == nil || mk.Name == "" {
					continue
				}
				if want[mk.Name] == nil {
					want[mk.Name] = make(map[*models.Mock]int)
				}
				want[mk.Name][mk]++
			}
			got := make(map[string]map[*models.Mock]int)
			for name, primary := range db.byName {
				if primary.mk == nil || primary.mk.Name != name {
					t.Fatalf("seed=%d step=%d: byName[%q] = %v invalid", seed, step, name, primary)
				}
				got[name] = map[*models.Mock]int{primary.mk: 1}
			}
			for name, dups := range db.byNameDup {
				if len(dups) == 0 {
					t.Fatalf("seed=%d step=%d: empty byNameDup[%q]", seed, step, name)
				}
				if got[name] == nil {
					t.Fatalf("seed=%d step=%d: byNameDup[%q] without primary in byName", seed, step, name)
				}
				for _, d := range dups {
					if d.mk == nil || d.mk.Name != name {
						t.Fatalf("seed=%d step=%d: byNameDup[%q] has invalid entry %v", seed, step, name, d)
					}
					got[name][d.mk]++
				}
			}
			if len(got) != len(want) {
				t.Fatalf("seed=%d step=%d: byName keys len=%d, want %d", seed, step, len(got), len(want))
			}
			for name, wantPtrs := range want {
				gotPtrs := got[name]
				if len(gotPtrs) != len(wantPtrs) {
					t.Fatalf("seed=%d step=%d: name %q ptr count=%d, want %d", seed, step, name, len(gotPtrs), len(wantPtrs))
				}
				for ptr, cnt := range wantPtrs {
					if gotPtrs[ptr] != cnt {
						t.Fatalf("seed=%d step=%d: name %q ptr %p count=%d, want %d", seed, step, name, ptr, gotPtrs[ptr], cnt)
					}
				}
			}
		}

		mm := NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()

		const numSeeds = 300
		const opsPerSeed = 200
		for seed := int64(1); seed <= numSeeds; seed++ {
			rng := rand.New(rand.NewSource(seed))
			var db *TreeDb
			enableAt := -1
			if seed%2 == 0 {
				db = newTreeDbUnindexedWithCap(customComparator, rng.Intn(8))
				enableAt = rng.Intn(opsPerSeed)
			} else {
				db = newTreeDbIndexed(customComparator, rng.Intn(8))
			}
			randKey := func() models.TestModeInfo {
				return models.TestModeInfo{ID: rng.Intn(5), SortOrder: int64(rng.Intn(5))}
			}
			randMock := func(k models.TestModeInfo, step int) *models.Mock {
				m := mkAt(names[rng.Intn(len(names))], base.Add(time.Duration(step)*time.Millisecond), models.LifetimeSession, false)
				m.TestModeInfo = k
				return m
			}
			pickExisting := func() (models.TestModeInfo, *models.Mock, bool) {
				snap := db.snapshotKeyedEntries()
				if len(snap) == 0 {
					return models.TestModeInfo{}, nil, false
				}
				e := snap[rng.Intn(len(snap))]
				return e.key, e.mk, true
			}

			for step := 0; step < opsPerSeed; step++ {
				if step == enableAt {
					db.enableNameIndex()
					verifyIndex(t, db, seed, step)
				}
				switch rng.Intn(11) {
				case 0, 1:
					k := randKey()
					db.insert(k, randMock(k, step))
				case 2:
					n := 1 + rng.Intn(3)
					batch := make([]treeBatchEntry, n)
					for i := 0; i < n; i++ {
						k := randKey()
						batch[i] = treeBatchEntry{key: k, mk: randMock(k, step*10+i)}
					}
					db.insertBatchIncremental(batch)
				case 3:
					k := randKey()
					if ek, _, ok := pickExisting(); ok && rng.Intn(2) == 0 {
						k = ek
					}
					db.delete(k)
				case 4:
					n := 1 + rng.Intn(2)
					keys := make([]models.TestModeInfo, n)
					for i := 0; i < n; i++ {
						if ek, _, ok := pickExisting(); ok && rng.Intn(2) == 0 {
							keys[i] = ek
						} else {
							keys[i] = randKey()
						}
					}
					db.removeBatchIncremental(keys)
				case 5:
					if ek, emk, ok := pickExisting(); ok {
						db.deleteMockReturning(ek, *emk)
					}
				case 6:
					db.deleteByName(names[rng.Intn(len(names))])
				case 7:
					if ek, emk, ok := pickExisting(); ok {
						if rng.Intn(2) == 0 {
							db.swapValue(ek, emk, randMock(ek, step))
						} else {
							db.removeValue(ek, emk)
						}
					}
				case 8:
					if ek, emk, ok := pickExisting(); ok {
						oldK := ek
						if rng.Intn(2) == 0 {
							// Exercise ID-index fallback with stale SortOrder.
							oldK = models.TestModeInfo{ID: ek.ID, SortOrder: 99}
						}
						newK := randKey()
						db.updateReplacingWithKey(oldK, newK, randMock(newK, step), *emk)
					}
				case 9:
					if _, emk, ok := pickExisting(); ok {
						mm.deleteStartupMockFrom(db, *emk)
					}
				case 10:
					if rng.Intn(10) == 0 {
						db.deleteAll()
					}
				}
				verifyIndex(t, db, seed, step)
			}
		}
	})
}

// BenchmarkExactConsumeCarryAndStartupAfterPerTestRestage measures carry-over
// and startup-tier (key-miss / name-lookup) consumes immediately after real
// per-test SetMocksWithWindow restages at N=1k, 20k, 100k per-test + reusable
// mocks (startup_key_miss exercises O(1) live name lookup with zero O(N)
// rebuilds; carry additionally traverses pre-existing bumpHitCount when the
// carry-over mock is absent from hitIdx).
func BenchmarkExactConsumeCarryAndStartupAfterPerTestRestage(b *testing.B) {
	base := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	win0Start, win0End := base.Add(-time.Second), base.Add(5*time.Second)
	win1Start, win1End := base.Add(9*time.Second), base.Add(15*time.Second)
	mkAt := func(name string, ts time.Time, lifetime models.Lifetime, filtered bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/" + name},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = lifetime
		m.TestModeInfo.IsFiltered = filtered
		return m
	}

	b.Cleanup(models.RegisterCarryOver(models.HTTP, func(m *models.Mock) bool {
		return m != nil && strings.HasPrefix(m.Name, "carry-")
	}))

	for _, n := range []int{1_000, 20_000, 100_000} {
		b.Run(fmt.Sprintf("carry/N=%d", n), func(b *testing.B) {
			filt := make([]*models.Mock, n)
			unf := make([]*models.Mock, n)
			worker := make([]string, 0, n+2)
			for i := 0; i < n; i++ {
				filt[i] = mkAt(fmt.Sprintf("f-%d", i), win1Start.Add(time.Duration(i)*time.Nanosecond), models.LifetimePerTest, true)
				unf[i] = mkAt(fmt.Sprintf("u-%d", i), base.Add(-time.Hour+time.Duration(i)*time.Nanosecond), models.LifetimeSession, false)
				worker = append(worker, unf[i].Name)
			}
			carryMk := mkAt("carry-bench", base.Add(time.Second), models.LifetimePerTest, true)
			worker = append(worker, carryMk.Name)

			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "t0", Start: win0Start, End: win0End},
				{TestCase: "t1", Start: win1Start, End: win1End},
			})
			mm.SetMocksWithWindow(nil, unf, models.BaseTime, win0End)
			mm.ServeExactWorker(worker)
			mm.ServeExactPool("k1", nil)
			mm.prepareOutside()
			// Stage carryMk in win0 so advancing to win1 moves it into m.carry.
			mm.SetMocksWithWindow([]*models.Mock{carryMk}, unf, win0Start, win0End)

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				mm.SetMocksWithWindow(filt, unf, win1Start, win1End)
				if mm.carry.lookupByName(carryMk.Name) == nil {
					b.Fatalf("precondition: %s not in m.carry at iter %d", carryMk.Name, i)
				}
				b.StartTimer()
				if !mm.MarkMockAsUsed(*carryMk) {
					b.Fatalf("MarkMockAsUsed(carry-bench) failed at iter %d", i)
				}
			}
		})

		b.Run(fmt.Sprintf("startup_key_miss/N=%d", n), func(b *testing.B) {
			filt := make([]*models.Mock, n)
			unf := make([]*models.Mock, n)
			worker := make([]string, 0, n+2)
			for i := 0; i < n; i++ {
				filt[i] = mkAt(fmt.Sprintf("f-%d", i), win1Start.Add(time.Duration(i)*time.Nanosecond), models.LifetimePerTest, true)
				unf[i] = mkAt(fmt.Sprintf("u-%d", i), base.Add(-time.Hour+time.Duration(i)*time.Nanosecond), models.LifetimeSession, false)
				worker = append(worker, unf[i].Name)
			}
			startupMk := mkAt("startup-bench", base.Add(-2*time.Hour), models.LifetimeSession, false)
			worker = append(worker, startupMk.Name)

			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SeedStartupCutoff(win0Start)
			mm.SetMocksWithWindowThreeTier(filt, unf, []*models.Mock{startupMk}, models.BaseTime, win0End)
			mm.ServeExactWorker(worker)
			mm.ServeExactPool("k1", nil)
			mm.prepareOutside()

			// Force key-path miss (mismatched tier-local ID) so consume must
			// hit startup.findByName across all three trees.
			caller := startupMk.ShallowCopy()
			caller.TestModeInfo.ID = -999
			caller.TestModeInfo.SortOrder = -999

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				mm.SetMocksWithWindowThreeTier(filt, unf, []*models.Mock{startupMk}, win1Start, win1End)
				b.StartTimer()
				if !mm.MarkMockAsUsed(*caller) {
					b.Fatalf("MarkMockAsUsed(startup-bench) failed at iter %d", i)
				}
			}
		})
	}
}

// BenchmarkExactConsumeAfterPerTestRestage measures the first worker/pool
// consume immediately after a per-test SetMocksWithWindow restage with N
// per-test mocks and N reusable mocks (verifies O(log N) key lookup with no
// per-test snapshot rebuild).
func BenchmarkExactConsumeAfterPerTestRestage(b *testing.B) {
	base := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	mkAt := func(name string, ts time.Time, lifetime models.Lifetime, filtered bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/" + name},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: "ok"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = lifetime
		m.TestModeInfo.IsFiltered = filtered
		return m
	}

	for _, n := range []int{1_000, 20_000, 100_000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			filt := make([]*models.Mock, n)
			unf := make([]*models.Mock, n)
			worker := make([]string, n)
			for i := 0; i < n; i++ {
				filt[i] = mkAt(fmt.Sprintf("f-%d", i), base.Add(time.Duration(i)*time.Microsecond), models.LifetimePerTest, true)
				unf[i] = mkAt(fmt.Sprintf("u-%d", i), base.Add(-time.Hour+time.Duration(i)*time.Microsecond), models.LifetimeSession, false)
				worker[i] = unf[i].Name
			}
			mm := NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(filt, unf, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactWorker(worker)
			mm.ServeExactPool("k1", nil)
			mm.prepareOutside()

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				winStart := base.Add(time.Duration(i%100) * time.Second)
				mm.SetFilteredMocksWithWindow(filt[:1], winStart, winStart.Add(time.Second))
				target := unf[i%n]
				b.StartTimer()
				if !mm.MarkMockAsUsed(*target) {
					b.Fatalf("MarkMockAsUsed(%s) failed at iter %d", target.Name, i)
				}
			}
		})
	}
}

// TestSetFilteredAndUnFilteredMocks_AdvanceRecordedSetGenWithoutBumpingStagingEpoch
// verifies that mid-epoch SetFilteredMocks and SetUnFilteredMocks invalidate
// the dynamicval origin index via RecordedSetGen without advancing
// StagingEpoch or wiping mid-epoch outside-pool / worker spend state.
func TestSetFilteredAndUnFilteredMocks_AdvanceRecordedSetGenWithoutBumpingStagingEpoch(t *testing.T) {
	recAt := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	mkResp := func(name, token string, lt models.Lifetime, filtered bool) *models.Mock {
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				HTTPReq:          &models.HTTPReq{Method: models.Method("GET"), URL: "http://api.local/" + name},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: `{"id":"` + token + `"}`},
				ReqTimestampMock: recAt,
				ResTimestampMock: recAt.Add(time.Millisecond),
			},
		}
		m.TestModeInfo.Lifetime = lt
		m.TestModeInfo.IsFiltered = filtered
		return m
	}

	tok1 := "550e8400-e29b-41d4-a716-446655440101"
	tok2 := "550e8400-e29b-41d4-a716-446655440202"
	tok3 := "550e8400-e29b-41d4-a716-446655440303"

	u1 := mkResp("u-1", tok1, models.LifetimeSession, false)
	u2 := mkResp("u-2", tok2, models.LifetimeSession, false)
	f1 := mkResp("f-1", tok3, models.LifetimePerTest, true)

	var recordedMu sync.Mutex
	recorded := []*models.Mock{u1}
	var builds atomic.Int64

	mm := NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		builds.Add(1)
		recordedMu.Lock()
		snap := append([]*models.Mock(nil), recorded...)
		recordedMu.Unlock()
		for _, m := range snap {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(nil, []*models.Mock{u1}, models.BaseTime, recAt.Add(time.Hour))
	mm.ServeExactPool("k1", []string{"u-1", "u-2"})

	epoch0 := mm.StagingEpoch()
	gen0 := mm.RecordedSetGen()

	if !mm.DeleteUnFilteredMock(*u1) {
		t.Fatal("initial pool delete of u-1 failed")
	}
	opts0 := integrations.DynamicValOptions(mm, recAt)
	if opts0.IndexIncomplete || opts0.IsKnownValue == nil || !opts0.IsKnownValue(tok1) {
		t.Fatalf("origin index did not see initial u-1 response token (incomplete=%v)", opts0.IndexIncomplete)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("initial origin index builds = %d; want 1", got)
	}

	// Mid-epoch SetUnFilteredMocks must bump RecordedSetGen (invalidating
	// origin index) without advancing StagingEpoch or dropping u-1's spend.
	recordedMu.Lock()
	recorded = []*models.Mock{u1, u2}
	recordedMu.Unlock()
	mm.SetUnFilteredMocks([]*models.Mock{u1, u2})
	if got := mm.StagingEpoch(); got != epoch0 {
		t.Fatalf("SetUnFilteredMocks bumped StagingEpoch %d -> %d; want unchanged", epoch0, got)
	}
	gen1 := mm.RecordedSetGen()
	if gen1 <= gen0 {
		t.Fatalf("SetUnFilteredMocks did not advance RecordedSetGen: %d -> %d", gen0, gen1)
	}
	opts1 := integrations.DynamicValOptions(mm, recAt)
	if opts1.IndexIncomplete || opts1.IsKnownValue == nil || !opts1.IsKnownValue(tok2) {
		t.Fatalf("origin index did not rebuild after SetUnFilteredMocks to see u-2 token (incomplete=%v)", opts1.IndexIncomplete)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("origin index builds after SetUnFilteredMocks = %d; want 2", got)
	}
	unf, err := mm.GetUnFilteredMocks()
	if err != nil {
		t.Fatalf("GetUnFilteredMocks: %v", err)
	}
	if hasMockNamed(unf, "u-1") != nil {
		t.Fatal("spent pool mock u-1 resurfaced after mid-epoch SetUnFilteredMocks")
	}

	// Mid-epoch SetFilteredMocks must likewise bump RecordedSetGen (invalidating
	// origin index) without advancing StagingEpoch.
	recordedMu.Lock()
	recorded = []*models.Mock{u1, u2, f1}
	recordedMu.Unlock()
	mm.SetFilteredMocks([]*models.Mock{f1})
	if got := mm.StagingEpoch(); got != epoch0 {
		t.Fatalf("SetFilteredMocks bumped StagingEpoch %d -> %d; want unchanged", epoch0, got)
	}
	gen2 := mm.RecordedSetGen()
	if gen2 <= gen1 {
		t.Fatalf("SetFilteredMocks did not advance RecordedSetGen: %d -> %d", gen1, gen2)
	}
	opts2 := integrations.DynamicValOptions(mm, recAt)
	if opts2.IndexIncomplete || opts2.IsKnownValue == nil || !opts2.IsKnownValue(tok3) {
		t.Fatalf("origin index did not rebuild after SetFilteredMocks to see f-1 token (incomplete=%v)", opts2.IndexIncomplete)
	}
	if got := builds.Load(); got != 3 {
		t.Fatalf("origin index builds after SetFilteredMocks = %d; want 3", got)
	}

	// Switching from gap 1 to gap 2 must mark OutsidePoolRevision non-cacheable
	// (RestagedGeneration) mid-swap and advance it strictly before beforeBump
	// so no concurrent reader can cache a torn view/revision pair.
	revGap1 := mm.OutsidePoolRevision(models.HTTP)
	var revMidSwap uint64
	var revInsideBeforeBump uint64
	mm.exact.onMidOutsideSwap = func() {
		revMidSwap = mm.OutsidePoolRevision(models.HTTP)
	}
	mm.exact.beforeBump = func(*exactView) {
		revInsideBeforeBump = mm.OutsidePoolRevision(models.HTTP)
	}
	mm.ServeExactPool("k2", []string{"u-2"})
	mm.exact.onMidOutsideSwap = nil
	mm.exact.beforeBump = nil
	if revMidSwap != integrations.RestagedGeneration || integrations.KeptGeneration(revMidSwap) {
		t.Fatalf("OutsidePoolRevision mid-swap = %d; want non-keepable RestagedGeneration (%d)", revMidSwap, integrations.RestagedGeneration)
	}
	if revInsideBeforeBump <= revGap1 || !integrations.KeptGeneration(revInsideBeforeBump) {
		t.Fatalf("OutsidePoolRevision inside beforeBump = %d, prev gap = %d; want keepable strictly greater at view swap", revInsideBeforeBump, revGap1)
	}
	// Pre- and post-swap bumps advance the kept revision by at least 2 so even
	// if a reader observed an unguarded intermediate bump it could never match
	// either endpoint.
	if revInsideBeforeBump < revGap1+2 {
		t.Fatalf("OutsidePoolRevision delta across gap swap = %d; want >= 2 (pre+post swap bumps)", revInsideBeforeBump-revGap1)
	}

	// Cold SetUnFilteredMocks must initialize StagingEpoch (0 -> 1) and
	// advance RecordedSetGen.
	t.Run("cold_set_unfiltered_initializes_staging_epoch", func(t *testing.T) {
		mmCold := NewMockManager(nil, nil, zap.NewNop())
		defer mmCold.Close()
		if mmCold.StagingEpoch() != 0 {
			t.Fatalf("initial StagingEpoch = %d; want 0", mmCold.StagingEpoch())
		}
		mmCold.SetUnFilteredMocks([]*models.Mock{u1.DeepCopy()})
		if mmCold.StagingEpoch() != 1 {
			t.Fatalf("cold SetUnFilteredMocks StagingEpoch = %d; want 1", mmCold.StagingEpoch())
		}
		if mmCold.RecordedSetGen() == 0 {
			t.Fatal("cold SetUnFilteredMocks did not advance RecordedSetGen")
		}
	})

	// Cold ResetForReplaySession -> SetFilteredMocks must still initialize
	// StagingEpoch (0 -> 1) even though ResetForReplaySession already advanced
	// RecordedSetGen.
	t.Run("cold_reset_then_set_filtered_initializes_staging_epoch", func(t *testing.T) {
		mmCold := NewMockManager(nil, nil, zap.NewNop())
		defer mmCold.Close()
		mmCold.ResetForReplaySession()
		if mmCold.StagingEpoch() != 0 {
			t.Fatalf("StagingEpoch after cold ResetForReplaySession = %d; want 0", mmCold.StagingEpoch())
		}
		mmCold.SetFilteredMocks([]*models.Mock{f1.DeepCopy()})
		if mmCold.StagingEpoch() != 1 {
			t.Fatalf("SetFilteredMocks after cold ResetForReplaySession StagingEpoch = %d; want 1", mmCold.StagingEpoch())
		}
	})

	// Set 1 -> ResetForReplaySession -> Set 2 via Proxy.SetMocks pattern
	// (SetFilteredMocks then SetUnFilteredMocks): Set 2 must bump StagingEpoch
	// once and clear Set 1's outsideState spend so u-1 is unspent in Set 2.
	t.Run("reset_boundary_clears_previous_set_outside_state_on_set_mocks", func(t *testing.T) {
		mmSet := NewMockManager(nil, nil, zap.NewNop())
		defer mmSet.Close()
		s1u1 := mkResp("u-1", tok1, models.LifetimeSession, false)
		mmSet.SetMocksWithWindow(nil, []*models.Mock{s1u1}, models.BaseTime, recAt.Add(time.Hour))
		mmSet.ServeExactPool("set1-gap", []string{"u-1"})
		if !mmSet.DeleteUnFilteredMock(*s1u1) {
			t.Fatal("set 1 pool delete of u-1 failed")
		}
		ep1 := mmSet.StagingEpoch()

		// Cross test-set boundary via ResetForReplaySession, then stage Set 2
		// with direct SetFilteredMocks + SetUnFilteredMocks (as Proxy.SetMocks
		// does).
		mmSet.ResetForReplaySession()
		s2f1 := mkResp("f-1", tok3, models.LifetimePerTest, true)
		s2u1 := mkResp("u-1", tok1, models.LifetimeSession, false)
		mmSet.SetFilteredMocks([]*models.Mock{s2f1})
		ep2AfterFilt := mmSet.StagingEpoch()
		if ep2AfterFilt <= ep1 {
			t.Fatalf("SetFilteredMocks after ResetForReplaySession did not bump StagingEpoch: %d -> %d", ep1, ep2AfterFilt)
		}
		mmSet.SetUnFilteredMocks([]*models.Mock{s2u1})
		if got := mmSet.StagingEpoch(); got != ep2AfterFilt {
			t.Fatalf("second setter after cleared boundary bumped StagingEpoch again: %d -> %d", ep2AfterFilt, got)
		}
		mmSet.ServeExactPool("set2-gap", []string{"u-1"})
		unf2, err := mmSet.GetUnFilteredMocks()
		if err != nil {
			t.Fatalf("GetUnFilteredMocks(set2): %v", err)
		}
		if hasMockNamed(unf2, "u-1") == nil {
			t.Fatal("set 1 outsideState spend leaked across ResetForReplaySession into set 2")
		}
		// Direct SetFilteredMocks/SetUnFilteredMocks must NOT clear
		// m.boundaryPending: RearmAppStart must still return ErrNoSetStart
		// (never re-staging Set 1's mocks), CanRetainUnfiltered must stay
		// false, and a subsequent windowed BaseTime staging must still commit
		// the pending boundary (e.g. installing parked SeedStartupCutoff).
		if err := mmSet.RearmAppStart(); !errors.Is(err, ErrNoSetStart) {
			t.Fatalf("RearmAppStart after ResetForReplaySession+SetMocks = %v; want ErrNoSetStart", err)
		}
		if mmSet.CanRetainUnfiltered() {
			t.Fatal("CanRetainUnfiltered became true after ResetForReplaySession+SetMocks before windowed staging")
		}
		cutoff := recAt.Add(2 * time.Minute)
		mmSet.SeedStartupCutoff(cutoff)
		mmSet.SetMocksWithWindow(nil, []*models.Mock{s2u1.DeepCopy()}, models.BaseTime, recAt.Add(time.Hour))
		if got := mmSet.StartupCutoff(); !got.Equal(cutoff) {
			t.Fatalf("subsequent SetMocksWithWindow(BaseTime) StartupCutoff = %v; want %v (boundaryPending was lost)", got, cutoff)
		}
	})

	// Cold manager with an exact view already installed (stagingEpoch == 0 &&
	// exact.view != nil) must NOT bump StagingEpoch on SetUnFilteredMocks.
	t.Run("cold_with_exact_view_keeps_staging_epoch_on_set_unfiltered", func(t *testing.T) {
		mmView := NewMockManager(nil, nil, zap.NewNop())
		defer mmView.Close()
		mmView.ServeExactPool("cold-gap", []string{"u-1"})
		if mmView.StagingEpoch() != 0 {
			t.Fatalf("StagingEpoch after ServeExactPool on cold manager = %d; want 0", mmView.StagingEpoch())
		}
		mmView.SetUnFilteredMocks([]*models.Mock{u1.DeepCopy()})
		if mmView.StagingEpoch() != 0 {
			t.Fatalf("SetUnFilteredMocks with active exact view bumped StagingEpoch = %d; want 0", mmView.StagingEpoch())
		}
		if mmView.RecordedSetGen() == 0 {
			t.Fatal("SetUnFilteredMocks with active exact view did not bump RecordedSetGen")
		}
	})

	// Concurrent gap swaps and double-sampled OutsidePoolRevision reads must
	// never observe a keepable equal revision bracketing a torn pool view.
	t.Run("concurrent_gap_swaps_never_cache_torn_view", func(t *testing.T) {
		mmConc := NewMockManager(nil, nil, zap.NewNop())
		defer mmConc.Close()
		g1 := mkResp("gap-a", tok1, models.LifetimeSession, false)
		g2 := mkResp("gap-b", tok2, models.LifetimeSession, false)
		mmConc.SetUnFilteredMocks([]*models.Mock{g1, g2})
		// Fire one test so subsequent ServeExactPool calls are between-test
		// gaps (atAppStart=false) with disjoint pools ["gap-a"] vs ["gap-b"].
		mmConc.ServeExactTest("t0", nil)
		mmConc.ServeExactPool("ga", []string{"gap-a"})

		var stop atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 400 && !stop.Load(); i++ {
				if i%2 == 0 {
					mmConc.ServeExactPool("gb", []string{"gap-b"})
				} else {
					mmConc.ServeExactPool("ga", []string{"gap-a"})
				}
			}
		}()
		errCh := make(chan string, 4)
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var lastRev uint64
				var lastName string
				for i := 0; i < 600 && !stop.Load(); i++ {
					rev1 := mmConc.OutsidePoolRevision(models.HTTP)
					pool, _, ok := mmConc.OutsideTestPool(models.HTTP)
					rev2 := mmConc.OutsidePoolRevision(models.HTTP)
					if !ok || rev1 != rev2 || !integrations.KeptGeneration(rev1) {
						continue
					}
					if len(pool) != 1 {
						errCh <- fmt.Sprintf("kept rev %d observed %d pool mocks", rev1, len(pool))
						stop.Store(true)
						return
					}
					name := pool[0].Name
					if lastRev == rev1 && lastName != name {
						errCh <- fmt.Sprintf("torn cache at kept rev %d: saw both %q and %q", rev1, lastName, name)
						stop.Store(true)
						return
					}
					lastRev, lastName = rev1, name
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}
	})
}
