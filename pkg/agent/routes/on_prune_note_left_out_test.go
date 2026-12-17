package routes

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
)

func resolveBootWindows(mgr *syncmgr.SyncMockManager, base time.Time) {
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		t0 := base.Add(time.Duration(i) * time.Millisecond)
		mgr.ResolveRange(t0, t0.Add(time.Millisecond), fmt.Sprintf("boot-%d", i), true, false)
	}
}

func perTestHTTPMockAt(at time.Time, connID string) *models.Mock {
	return &models.Mock{
		Name:         "mocks",
		Kind:         models.HTTP,
		ConnectionID: connID,
		Spec: models.MockSpec{
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        models.LifetimePerTest,
			LifetimeDerived: true,
		},
	}
}

// TestRecordStreamNoteLeftOutOnPrune verifies that HandleIncoming notifies
// SyncMockManager.NoteLeftOut on both stream-level refusal paths (a leftover
// request from an ended recording's stop, and a test case suppressed for
// pressure/orphan/capacity loss) so any overlapping deferred discarded-span
// stale cut fires OnDrop fail-closed and never OnPrune.
func TestRecordStreamNoteLeftOutOnPrune(t *testing.T) {
	mgr := syncmgr.Get()
	t.Cleanup(func() {
		mgr.OnPrune(nil)
		mgr.OnDrop(nil)
		mgr.SetCanDeferCutDrop(nil)
		mgr.SetWatermark(nil)
		mgr.SetOutputChannel(make(chan *models.Mock))
		mgr.SetOutputChannel(nil)
		mgr.TakeLeftovers()
		time.Sleep(time.Millisecond)
	})

	t.Run("leftover_request_marks_refused_kept", func(t *testing.T) {
		stretch := newStretch()
		ks := stretch.Add(10 * time.Second)
		ke := ks.Add(2 * time.Second)

		// Recording 1 stops with a request in flight; EndStoppedRecording
		// records ks in TakeLeftovers for the next incoming stream.
		mgr.SetWatermark(nil)
		mgr.OnPrune(nil)
		mgr.OnDrop(nil)
		mgr.SetOutputChannel(make(chan *models.Mock, 16))
		mgr.StartRecordSession()
		w := mgr.OpenWindow(ks, nil)
		t.Cleanup(w.Close)
		time.Sleep(time.Millisecond)
		mgr.NoteStop(time.Now())
		mgr.EndStoppedRecording()

		// Recording 2 binds a fresh output lane (resetting refusedKept while
		// retaining TakeLeftovers) and receives the leftover test case on its
		// HandleIncoming stream.
		mgr.SetOutputChannel(make(chan *models.Mock, 16))
		mgr.StartRecordSession()
		mgr.SetFirstRequestSignaled()
		resolveBootWindows(mgr, stretch)
		mgr.SweepStaleMocks()

		var pruned, dropped atomic.Int64
		mgr.OnPrune(func(*models.Mock, syncmgr.PruneReason) { pruned.Add(1) })
		mgr.OnDrop(func(*models.Mock) { dropped.Add(1) })

		tcs := make(chan *models.TestCase, 1)
		resp := openStream(t, tcs)
		tcs <- &models.TestCase{
			Name:     "leftover-from-ended-recording",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Timestamp: ks},
			HTTPResp: models.HTTPResp{Timestamp: ke},
		}
		close(tcs)
		if got := streamedNames(t, resp); len(got) != 0 {
			t.Fatalf("leftover test case was streamed: %v", got)
		}

		// A deferred discarded-span stale cut inside [ks, ke] must fail closed
		// to OnDrop rather than retiring to OnPrune at recording end.
		d1 := ks.Add(400 * time.Millisecond)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mk := perTestHTTPMockAt(ks.Add(500*time.Millisecond), "routes-leftover-mock")
		if got := mgr.AddMock(mk); got != syncmgr.MockTaken {
			t.Fatalf("AddMock = %v, want MockTaken", got)
		}
		mgr.SweepStaleMocks()

		time.Sleep(time.Millisecond)
		mgr.NoteStop(time.Now())
		mgr.EndStoppedRecording()

		if dropped.Load() != 1 || pruned.Load() != 0 {
			t.Fatalf("leftover stream NoteLeftOut: onDrop=%d pruned=%d, want 1/0", dropped.Load(), pruned.Load())
		}
	})

	t.Run("suppressed_request_marks_refused_kept", func(t *testing.T) {
		stretch := newStretch()
		tcReq := stretch.Add(10 * time.Second)
		tcResp := tcReq.Add(2 * time.Second)

		mgr.SetWatermark(nil)
		mgr.OnPrune(nil)
		mgr.OnDrop(nil)
		mgr.SetOutputChannel(make(chan *models.Mock, 16))
		mgr.StartRecordSession()
		mgr.TakeLeftovers()
		mgr.SetFirstRequestSignaled()
		resolveBootWindows(mgr, stretch)
		mgr.SweepStaleMocks()

		var pruned, dropped atomic.Int64
		mgr.OnPrune(func(*models.Mock, syncmgr.PruneReason) { pruned.Add(1) })
		mgr.OnDrop(func(*models.Mock) { dropped.Add(1) })

		if over, n := mgr.WasMockOrphanedInWindow(tcReq, tcResp); over {
			t.Fatalf("setup: %d pre-existing orphan spans cover test window", n)
		}
		mgr.RecordOrphanWindow(tcReq.Add(100*time.Millisecond), tcReq.Add(200*time.Millisecond))

		tcs := make(chan *models.TestCase, 1)
		resp := openStream(t, tcs)
		tcs <- &models.TestCase{
			Name:     "suppressed-by-orphan-span",
			Kind:     models.HTTP,
			HTTPReq:  models.HTTPReq{Timestamp: tcReq},
			HTTPResp: models.HTTPResp{Timestamp: tcResp},
		}
		close(tcs)
		if got := streamedNames(t, resp); len(got) != 0 {
			t.Fatalf("suppressed test case was streamed: %v", got)
		}

		// A deferred discarded-span stale cut inside [tcReq, tcResp] must fail
		// closed to OnDrop rather than retiring to OnPrune at recording end.
		d1 := tcReq.Add(400 * time.Millisecond)
		mgr.NoteDiscardedWindow(d1, d1.Add(200*time.Millisecond))
		mk := perTestHTTPMockAt(tcReq.Add(500*time.Millisecond), "routes-suppressed-mock")
		if got := mgr.AddMock(mk); got != syncmgr.MockTaken {
			t.Fatalf("AddMock = %v, want MockTaken", got)
		}
		mgr.SweepStaleMocks()

		time.Sleep(time.Millisecond)
		mgr.NoteStop(time.Now())
		mgr.EndStoppedRecording()

		if dropped.Load() != 1 || pruned.Load() != 0 {
			t.Fatalf("suppressed stream NoteLeftOut: onDrop=%d pruned=%d, want 1/0", dropped.Load(), pruned.Load())
		}
	})
}
