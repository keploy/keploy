package manager

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func perTestWriteMockAt(at time.Time, url string) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.HTTP,
		Name:    "mocks",
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": models.HTTPClient},
			HTTPReq:          &models.HTTPReq{Method: "POST", URL: url, Body: `{"id":1}`},
			HTTPResp:         &models.HTTPResp{StatusCode: 201, Body: `{"ok":true}`},
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest, LifetimeDerived: true},
	}
}

func newPrimedDiscardedTestMgr(t *testing.T, now time.Time) (*SyncMockManager, chan *models.Mock, *atomic.Int64) {
	t.Helper()
	m := New(zap.NewNop())
	t.Cleanup(func() { m.endSharedLoss() })
	m.SetWindowsOpenLate()
	m.clock = func() time.Time { return now }
	out := make(chan *models.Mock, 1<<14)
	m.SetOutputChannel(out)
	m.SetFirstRequestSignaled()
	var dropped atomic.Int64
	m.OnDrop(func(*models.Mock) { dropped.Add(1) })
	old := now.Add(-2 * time.Minute)
	for i := 0; i < models.StartupMockTestCaseWindow+1; i++ {
		at := old.Add(time.Duration(i) * time.Millisecond)
		m.ResolveRange(at, at.Add(500*time.Microsecond), fmt.Sprintf("prime-%d", i), true, false)
	}
	drainMockChan(out)
	return m, out, &dropped
}

func drainMockChan(ch chan *models.Mock) map[*models.Mock]bool {
	got := make(map[*models.Mock]bool)
	for {
		select {
		case mk := <-ch:
			got[mk] = true
		default:
			return got
		}
	}
}

func TestNoteDiscardedWindowSuppressesStaleCutoffOnDrop(t *testing.T) {
	base := time.Now().Round(0)
	curNow := base
	m, out, dropped := newPrimedDiscardedTestMgr(t, base)
	m.clock = func() time.Time { return curNow }

	// Nil receiver, zero bounds (including a <=StaleHorizon end after zero
	// start so start.IsZero() is tested independently of the duration cap),
	// and inverted spans are ignored safely.
	var nilMgr *SyncMockManager
	nilMgr.NoteDiscardedWindow(base, base.Add(time.Second))
	m.NoteDiscardedWindow(time.Time{}, base)
	m.NoteDiscardedWindow(time.Time{}, time.Time{}.Add(time.Second))
	m.NoteDiscardedWindow(base, time.Time{})
	m.NoteDiscardedWindow(base.Add(time.Second), base)
	if got := m.discarded.count(); got != 0 {
		t.Fatalf("invalid spans recorded %d entries, want 0", got)
	}

	dStart := base.Add(-20 * time.Second)
	dEnd := dStart.Add(200 * time.Millisecond)
	m.NoteDiscardedWindow(dStart, dEnd)

	// Inclusive endpoints and interior lie inside the discarded span -> no OnDrop.
	mStart := perTestWriteMockAt(dStart, "http://db/start")
	mMid := perTestWriteMockAt(dStart.Add(100*time.Millisecond), "http://db/mid")
	mEnd := perTestWriteMockAt(dEnd, "http://db/end")
	// Strictly outside before/after -> genuine unowned mocks -> OnDrop fires.
	mBefore := perTestWriteMockAt(dStart.Add(-time.Nanosecond), "http://db/before")
	mAfter := perTestWriteMockAt(dEnd.Add(time.Nanosecond), "http://db/after")
	mZero := perTestWriteMockAt(time.Time{}, "http://db/zero")

	for _, mk := range []*models.Mock{mBefore, mStart, mMid, mEnd, mAfter, mZero} {
		m.AddMock(mk)
	}

	// Trigger stale cutoff with a later kept resolve past StaleHorizon.
	curNow = base
	m.ResolveRange(base.Add(-100*time.Millisecond), base, "later-kept", true, false)
	drainMockChan(out)

	if got := dropped.Load(); got != 3 {
		t.Fatalf("OnDrop count = %d, want 3 (only before/after/zero outside discarded span)", got)
	}
}

func TestNoteDiscardedWindowPreservesLateOpeningKeptMock(t *testing.T) {
	base := time.Now().Round(0)
	m, out, dropped := newPrimedDiscardedTestMgr(t, base)

	dReq := base.Add(-2 * time.Second)
	dRes := dReq.Add(300 * time.Millisecond)
	kReq := dReq.Add(50 * time.Millisecond)
	kRes := dRes.Add(200 * time.Millisecond)

	// Kept request's mock arrives before K opens its window; duplicate is noted
	// as discarded first, followed by FlushOwnedWindows and an unrelated kept
	// resolve (all within StaleHorizon).
	kMock := perTestWriteMockAt(kReq.Add(20*time.Millisecond), "http://orders/insert")
	m.AddMock(kMock)
	m.NoteDiscardedWindow(dReq, dRes)

	m.FlushOwnedWindows()
	m.ResolveRange(dRes.Add(10*time.Millisecond), dRes.Add(20*time.Millisecond), "other-kept", true, false)

	// Now K opens late and resolves kept: it must still receive kMock.
	kWin := m.OpenWindow(kReq, nil)
	kWin.Keep()
	m.ResolveKept(kWin, kReq, kRes, "late-kept", false)
	kWin.Close()

	got := drainMockChan(out)
	if !got[kMock] {
		t.Fatalf("late-opening kept window lost its mock inside discarded span (OnDrop=%d)", dropped.Load())
	}
	if dropped.Load() != 0 {
		t.Fatalf("unexpected OnDrop=%d", dropped.Load())
	}
}

func TestNoteDiscardedWindowDoesNotEvictKeptWindowRing(t *testing.T) {
	base := time.Now().Round(0)
	m, out, dropped := newPrimedDiscardedTestMgr(t, base)

	kReq := base.Add(-12 * time.Second)
	kRes := kReq.Add(100 * time.Millisecond)
	kWin := m.OpenWindow(kReq, nil)
	kWin.Keep()
	m.ResolveKept(kWin, kReq, kRes, "kept-before-burst", false)
	kWin.Close()
	drainMockChan(out)

	// Record more discarded exchanges than maxRecentWindows (8192).
	const dups = maxRecentWindows + 256
	start := base.Add(-11 * time.Second)
	for i := 0; i < dups; i++ {
		at := start.Add(time.Duration(i) * time.Millisecond)
		m.NoteDiscardedWindow(at, at.Add(500*time.Microsecond))
	}

	// Kept window's late-decoded mock must still retro-bin via recentWindows.
	late := perTestWriteMockAt(kReq.Add(40*time.Millisecond), "http://mongo/aggregate")
	m.AddMock(late)
	m.FlushOwnedWindows()

	got := drainMockChan(out)
	if !got[late] {
		t.Fatalf("kept window evicted from recentWindows ring after %d NoteDiscardedWindow calls (OnDrop=%d)", dups, dropped.Load())
	}
	if dropped.Load() != 0 {
		t.Fatalf("unexpected OnDrop=%d", dropped.Load())
	}
}

func TestNoteDiscardedWindowHeldThenLetGo(t *testing.T) {
	for _, noteBeforeHold := range []bool{true, false} {
		t.Run(fmt.Sprintf("noteBeforeHold=%v", noteBeforeHold), func(t *testing.T) {
			base := time.Now().Round(0)
			curNow := base
			m, out, dropped := newPrimedDiscardedTestMgr(t, base)
			m.clock = func() time.Time { return curNow }

			// A long-running request opens before the duplicate and stays open
			// past StaleHorizon so the stale cutoff holds mocks instead of
			// dropping them immediately.
			longStart := base.Add(-15 * time.Second)
			longWin := m.OpenWindow(longStart, nil)

			dStart := base.Add(-12 * time.Second)
			dEnd := dStart.Add(100 * time.Millisecond)
			// dMock starts inside [dStart, dEnd] with ResTimestampMock outside
			// (past dEnd); outsideReqInsideRes starts before dStart with
			// ResTimestampMock inside [dStart, dEnd]. Both together pin that
			// dropHeldLocked classifies by ReqTimestampMock, never ResTimestampMock.
			dMock := perTestWriteMockAt(dStart.Add(50*time.Millisecond), "http://db/dup-held")
			dMock.Spec.ResTimestampMock = dEnd.Add(500 * time.Millisecond)
			outsideReqInsideRes := perTestWriteMockAt(dStart.Add(-50*time.Millisecond), "http://db/outside-req-inside-res")
			outsideReqInsideRes.Spec.ResTimestampMock = dStart.Add(50 * time.Millisecond)
			genuineMock := perTestWriteMockAt(dEnd.Add(500*time.Millisecond), "http://db/genuine-held")

			if noteBeforeHold {
				m.NoteDiscardedWindow(dStart, dEnd)
			}
			m.AddMock(dMock)
			m.AddMock(outsideReqInsideRes)
			m.AddMock(genuineMock)

			// Trigger stale cutoff while longWin is open -> all three mocks move to hold.
			m.ResolveRange(base.Add(-100*time.Millisecond), base, "sweep-kept", true, false)
			drainMockChan(out)
			if dropped.Load() != 0 {
				t.Fatalf("OnDrop fired while mocks were still held: %d", dropped.Load())
			}

			if !noteBeforeHold {
				m.NoteDiscardedWindow(dStart, dEnd)
			}

			// longWin closes without taking any mock -> dropHeldLocked runs:
			// dMock defers OnDrop (while remaining in cutLost), whereas
			// outsideReqInsideRes and genuineMock both fire OnDrop immediately.
			longWin.Close()
			if got := dropped.Load(); got != 2 {
				t.Fatalf("OnDrop after hold release = %d, want 2 (outsideReqInsideRes + genuineMock outside discarded span)", got)
			}

			// A late kept test case whose window holds dMock must STILL be left
			// out via heldCut -> cutLost AND trigger the deferred OnDrop.
			if sent := m.SendingTestCase("late-held-kept", dStart.Add(25*time.Millisecond), dStart.Add(75*time.Millisecond)); sent {
				t.Fatalf("SendingTestCase returned true for kept test overlapping held-then-cut dMock")
			}
			if got := dropped.Load(); got != 3 {
				t.Fatalf("OnDrop after SendingTestCase hit held-then-cut dMock = %d, want 3", got)
			}
		})
	}
}

func TestNoteDiscardedWindowMergesOverlapsAndNeverBridgesGapsPastCap(t *testing.T) {
	base := time.Now().Round(0)
	m, out, dropped := newPrimedDiscardedTestMgr(t, base)

	// Overlapping and touching spans collapse into a single exact span.
	t0 := base.Add(-30 * time.Second)
	m.NoteDiscardedWindow(t0, t0.Add(100*time.Millisecond))
	m.NoteDiscardedWindow(t0.Add(50*time.Millisecond), t0.Add(200*time.Millisecond))
	m.NoteDiscardedWindow(t0.Add(200*time.Millisecond), t0.Add(300*time.Millisecond))
	if got := m.discarded.count(); got != 1 {
		t.Fatalf("overlapping/touching spans count = %d, want 1", got)
	}

	// Exceed maxDiscardedSpans by 1 (1 existing merged span above + maxDiscardedSpans
	// strictly disjoint spans spaced 10 ms apart, each 2 ms wide, 8 ms gap).
	const total = maxDiscardedSpans
	start := base.Add(-200 * time.Second)
	for i := 0; i < total; i++ {
		s := start.Add(time.Duration(i) * 10 * time.Millisecond)
		m.NoteDiscardedWindow(s, s.Add(2*time.Millisecond))
	}
	if got := m.discarded.count(); got != discardedSpansKeep {
		t.Fatalf("discarded span count after cap+1 = %d, want %d", got, discardedSpansKeep)
	}

	// Oldest spans must be evicted (fail-safe toward immediate OnDrop), newest
	// spans must be retained (no OnDrop), and gaps between newest spans must
	// NEVER be bridged (genuine unowned mock in the gap still triggers OnDrop).
	oldestMid := start.Add(time.Millisecond)
	if m.discarded.contains(oldestMid) {
		t.Fatalf("oldest span at %v was NOT evicted past cap", oldestMid)
	}
	lastSpanStart := start.Add(time.Duration(total-1) * 10 * time.Millisecond)
	prevSpanStart := start.Add(time.Duration(total-2) * 10 * time.Millisecond)
	inOldest := perTestWriteMockAt(oldestMid, "http://db/in-oldest-evicted")
	inNewest := perTestWriteMockAt(lastSpanStart.Add(time.Millisecond), "http://db/in-newest")
	inGap := perTestWriteMockAt(prevSpanStart.Add(5*time.Millisecond), "http://db/in-gap")
	m.AddMock(inOldest)
	m.AddMock(inNewest)
	m.AddMock(inGap)

	m.ResolveRange(base.Add(-100*time.Millisecond), base, "trigger-cut", true, false)
	drainMockChan(out)

	if got := dropped.Load(); got != 2 {
		t.Fatalf("OnDrop = %d, want 2 (inOldest evicted + inGap unbridged; inNewest deferred)", got)
	}
}

func TestNoteDiscardedWindowKeepsLeaveOutAndFiresDeferredOnDrop(t *testing.T) {
	t.Run("later_SendingTestCase_left_out_and_notifies_OnDrop", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, _ := newPrimedDiscardedTestMgr(t, base)
		var dropMu sync.Mutex
		var droppedMocks []*models.Mock
		m.OnDrop(func(mk *models.Mock) {
			dropMu.Lock()
			droppedMocks = append(droppedMocks, mk)
			dropMu.Unlock()
		})

		dReq := base.Add(-20 * time.Second)
		dRes := dReq.Add(300 * time.Millisecond)
		kReq := dReq.Add(50 * time.Millisecond)
		kRes := dRes.Add(200 * time.Millisecond)
		kMock := perTestWriteMockAt(kReq.Add(20*time.Millisecond), "http://orders/insert")
		kMock.ConnectionID = "conn-k-1"
		kMock.Spec.Metadata["keploy.pod"] = "orders-pod-1"

		m.AddMock(kMock)
		m.NoteDiscardedWindow(dReq, dRes)

		// Unrelated kept resolve triggers stale cutoff: OnDrop is deferred.
		m.ResolveRange(base.Add(-500*time.Millisecond), base.Add(-499*time.Millisecond), "other-kept", true, false)
		drainMockChan(out)
		dropMu.Lock()
		gotBefore := len(droppedMocks)
		dropMu.Unlock()
		if gotBefore != 0 {
			t.Fatalf("OnDrop before kept verdict = %d, want 0", gotBefore)
		}

		// Kept test case K arrives late and asks to send: MUST be left out AND
		// trigger deferred OnDrop with a lightweight stub preserving OnDrop
		// reader fields without retaining request/response bodies.
		if sent := m.SendingTestCase("late-kept-k", kReq, kRes); sent {
			t.Fatalf("SendingTestCase returned true for kept test whose mock was stale-cut inside discarded span")
		}
		dropMu.Lock()
		gotAfter := append([]*models.Mock(nil), droppedMocks...)
		dropMu.Unlock()
		if len(gotAfter) != 1 {
			t.Fatalf("OnDrop after SendingTestCase = len %d, want 1", len(gotAfter))
		}
		stub := gotAfter[0]
		if !stub.Spec.ReqTimestampMock.Equal(kMock.Spec.ReqTimestampMock) ||
			!stub.Spec.ResTimestampMock.Equal(kMock.Spec.ResTimestampMock) ||
			stub.ConnectionID != "conn-k-1" ||
			stub.Spec.Metadata["keploy.pod"] != "orders-pod-1" {
			t.Fatalf("deferred OnDrop stub lost attribution fields: %+v", stub)
		}
		if stub.Spec.HTTPReq != nil || stub.Spec.HTTPResp != nil {
			t.Fatalf("deferred OnDrop stub retained HTTP payloads: req=%v resp=%v", stub.Spec.HTTPReq, stub.Spec.HTTPResp)
		}

		// A second overlapping kept test case is ALSO left out, without double-firing OnDrop.
		if sent := m.SendingTestCase("late-kept-k2", kReq.Add(5*time.Millisecond), kRes); sent {
			t.Fatalf("second overlapping SendingTestCase returned true")
		}
		dropMu.Lock()
		gotAfterSecond := len(droppedMocks)
		dropMu.Unlock()
		if gotAfterSecond != 1 {
			t.Fatalf("OnDrop fired twice for same deferred mock: %d", gotAfterSecond)
		}
	})

	t.Run("later_SendingTestCaseOf_left_out_and_notifies_OnDrop", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		other := New(zap.NewNop())

		dReq := base.Add(-20 * time.Second)
		dRes := dReq.Add(300 * time.Millisecond)
		kReq := dReq.Add(50 * time.Millisecond)
		kRes := dRes.Add(200 * time.Millisecond)
		kMock := perTestWriteMockAt(kReq.Add(20*time.Millisecond), "http://orders/insert-of")

		m.AddMock(kMock)
		m.NoteDiscardedWindow(dReq, dRes)
		m.ResolveRange(base.Add(-500*time.Millisecond), base.Add(-499*time.Millisecond), "other-kept", true, false)
		drainMockChan(out)
		if dropped.Load() != 0 {
			t.Fatalf("OnDrop before SendingTestCaseOf = %d, want 0", dropped.Load())
		}

		if sent := SendingTestCaseOf([]*SyncMockManager{other, m}, "late-kept-of", kReq, kRes); sent {
			t.Fatalf("SendingTestCaseOf returned true for kept test overlapping deferred stale-cut mock")
		}
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop after SendingTestCaseOf = %d, want 1", got)
		}
	})

	for _, revokeCapable := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_sent_TC_revoked_fires_OnDrop_immediately/revokeCapable=%v", revokeCapable), func(t *testing.T) {
			base := time.Now().Round(0)
			m, out, dropped := newPrimedDiscardedTestMgr(t, base)
			m.SetRevokeCapable(revokeCapable)

			dReq := base.Add(-20 * time.Second)
			dRes := dReq.Add(300 * time.Millisecond)
			kReq := dReq.Add(50 * time.Millisecond)
			kRes := dRes.Add(200 * time.Millisecond)

			// K was already sent to the stream before its late-arriving mock hit stale cutoff.
			if sent := m.SendingTestCase("already-sent-k", kReq, kRes); !sent {
				t.Fatalf("expected initial SendingTestCase to succeed")
			}

			kMock := perTestWriteMockAt(kReq.Add(20*time.Millisecond), "http://orders/late-after-send")
			m.AddMock(kMock)
			m.NoteDiscardedWindow(dReq, dRes)

			// Stale cutoff revokes already-sent-k and MUST fire OnDrop immediately.
			m.ResolveRange(base.Add(-500*time.Millisecond), base.Add(-499*time.Millisecond), "other-kept", true, false)
			drainMockChan(out)
			if got := dropped.Load(); got != 1 {
				t.Fatalf("OnDrop after revoking already-sent TC = %d, want 1", got)
			}
			if !m.WasMockDroppedForTC("already-sent-k") {
				t.Fatalf("already-sent-k was not marked dropped/revoked")
			}
		})
	}

	t.Run("deferred_buffer_eviction_still_leaves_out_and_notifies_OnDrop", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)

		// Create more than maxDeferredCutMocks stale-cut mocks inside a single
		// valid (< StaleHorizon) discarded span.
		dReq := base.Add(-20 * time.Second)
		dRes := dReq.Add(5 * time.Second)
		m.NoteDiscardedWindow(dReq, dRes)

		const total = maxDeferredCutMocks + 50
		oldestAt := dReq.Add(time.Microsecond)
		for i := 0; i < total; i++ {
			at := oldestAt.Add(time.Duration(i) * 100 * time.Microsecond)
			m.AddMock(perTestWriteMockAt(at, fmt.Sprintf("http://dup/%d", i)))
		}
		m.ResolveRange(base.Add(-500*time.Millisecond), base.Add(-499*time.Millisecond), "sweep-many", true, false)
		drainMockChan(out)
		if dropped.Load() != 0 {
			t.Fatalf("OnDrop before any kept overlap = %d, want 0", dropped.Load())
		}

		// Even though the oldest pointer was evicted from deferredCutMocks,
		// cutLost + deferredCutSpans must STILL refuse K and fire OnDrop.
		if sent := m.SendingTestCase("evicted-kept", oldestAt.Add(-time.Microsecond), oldestAt.Add(time.Microsecond)); sent {
			t.Fatalf("SendingTestCase returned true after deferred buffer eviction")
		}
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop after evicted deferred overlap = %d, want 1", got)
		}
	})
}

func TestNoteDiscardedWindowRejectsOverLongSpan(t *testing.T) {
	base := time.Now().Round(0)
	m, out, dropped := newPrimedDiscardedTestMgr(t, base)

	// A streaming / long-poll duplicate wider than StaleHorizon must be ignored
	// fail-closed so it cannot suppress OnDrop across minutes.
	longStart := base.Add(-3 * time.Minute)
	longEnd := longStart.Add(2 * time.Minute)
	m.NoteDiscardedWindow(longStart, longEnd)
	if got := m.discarded.count(); got != 0 {
		t.Fatalf("2m span was recorded (count=%d), want 0", got)
	}

	// Just over StaleHorizon is also rejected.
	overStart := base.Add(-40 * time.Second)
	overEnd := overStart.Add(StaleHorizon + time.Nanosecond)
	m.NoteDiscardedWindow(overStart, overEnd)
	if got := m.discarded.count(); got != 0 {
		t.Fatalf("StaleHorizon+1ns span was recorded (count=%d), want 0", got)
	}

	// Exactly StaleHorizon is accepted (inclusive upper bound).
	exactStart := base.Add(-25 * time.Second)
	exactEnd := exactStart.Add(StaleHorizon)
	m.NoteDiscardedWindow(exactStart, exactEnd)
	if got := m.discarded.count(); got != 1 {
		t.Fatalf("exact StaleHorizon span count = %d, want 1", got)
	}

	mInLong := perTestWriteMockAt(longStart.Add(30*time.Second), "http://db/in-long-stream")
	mInOver := perTestWriteMockAt(overStart.Add(time.Second), "http://db/in-over-horizon")
	mInExact := perTestWriteMockAt(exactStart.Add(time.Second), "http://db/in-exact-horizon")
	m.AddMock(mInLong)
	m.AddMock(mInOver)
	m.AddMock(mInExact)

	m.ResolveRange(base.Add(-100*time.Millisecond), base, "sweep-overlong", true, false)
	drainMockChan(out)
	if got := dropped.Load(); got != 2 {
		t.Fatalf("OnDrop = %d, want 2 (long + over-horizon must fire immediately; exact StaleHorizon deferred)", got)
	}
}

func TestNoteDiscardedWindowResetOnStartRecordSession(t *testing.T) {
	base := time.Now().Round(0)
	m, out, dropped := newPrimedDiscardedTestMgr(t, base)

	dStart := base.Add(-20 * time.Second)
	dEnd := dStart.Add(200 * time.Millisecond)
	m.NoteDiscardedWindow(dStart, dEnd)
	if got := m.discarded.count(); got != 1 {
		t.Fatalf("discarded count before reset = %d, want 1", got)
	}

	// Starting a new recording session clears prior discarded spans so a clock
	// step-back cannot let an old recording's span classify new mocks.
	m.StartRecordSession()
	if got := m.discarded.count(); got != 0 {
		t.Fatalf("discarded count after StartRecordSession = %d, want 0", got)
	}

	// Re-prime new session and verify stale-cut mock at dStart+50ms now fires OnDrop.
	m.SetFirstRequestSignaled()
	old := base.Add(-2 * time.Minute)
	for i := 0; i < models.StartupMockTestCaseWindow+1; i++ {
		at := old.Add(time.Duration(i) * time.Millisecond)
		m.ResolveRange(at, at.Add(500*time.Microsecond), fmt.Sprintf("reprime-%d", i), true, false)
	}
	drainMockChan(out)

	m.AddMock(perTestWriteMockAt(dStart.Add(50*time.Millisecond), "http://db/new-session"))
	m.ResolveRange(base.Add(-100*time.Millisecond), base, "sweep-session2", true, false)
	drainMockChan(out)
	if got := dropped.Load(); got != 1 {
		t.Fatalf("OnDrop in session 2 = %d, want 1 (prior session's discarded span leaked)", got)
	}
}

func TestNoteDiscardedWindowConcurrentAccess(t *testing.T) {
	base := time.Now().Round(0)
	m, out, _ := newPrimedDiscardedTestMgr(t, base)

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				at := base.Add(-time.Duration(20+id)*time.Second + time.Duration(i)*time.Millisecond)
				m.NoteDiscardedWindow(at, at.Add(500*time.Microsecond))
				m.AddMock(perTestWriteMockAt(at.Add(250*time.Microsecond), "http://db/conc"))
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			m.ResolveRange(base.Add(-50*time.Millisecond), base, fmt.Sprintf("conc-%d", i), true, false)
			drainMockChan(out)
		}
	}()
	wg.Wait()
}

func TestNoteDiscardedWindowCheckedBeforeSetOutputChannelRace(t *testing.T) {
	base := time.Now().Round(0)
	m, out, _ := newPrimedDiscardedTestMgr(t, base)

	var wg sync.WaitGroup
	// Writer goroutine continuously feeds discarded spans, mocks, and cutoffs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			at := base.Add(-20*time.Second + time.Duration(i)*time.Millisecond)
			m.NoteDiscardedWindow(at, at.Add(500*time.Microsecond))
			m.AddMock(perTestWriteMockAt(at.Add(250*time.Microsecond), "http://db/race"))
			if i%5 == 0 {
				m.ResolveRange(base.Add(-50*time.Millisecond), base, fmt.Sprintf("r-%d", i), true, false)
			}
		}
	}()
	// CheckedBefore goroutine advances the watermark concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m.CheckedBefore(base.Add(-25*time.Second + time.Duration(i)*time.Millisecond))
		}
	}()
	// SetOutputChannel goroutine resets endSharedLoss concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			ch := make(chan *models.Mock, 1024)
			m.SetOutputChannel(ch)
			drainMockChan(out)
			out = ch
		}
	}()
	wg.Wait()
}

func TestNoteDiscardedWindowDeferredDropsBoundedByStubBudgetAndPressure(t *testing.T) {
	t.Run("large_bodies_not_retained_and_memory_pressure_releases_stubs", func(t *testing.T) {
		const dups, bodySize = 8000, 64 << 10
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		pool := newHoldPool(MaxHeldBytes)
		m.pool = pool

		readHeap := func() int64 {
			runtime.GC()
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			return int64(ms.HeapAlloc)
		}
		before := readHeap()
		from := base.Add(-5 * time.Minute)
		for i := 0; i < dups; i++ {
			at := from.Add(time.Duration(i) * 10 * time.Millisecond)
			mk := perTestWriteMockAt(at.Add(time.Millisecond), fmt.Sprintf("http://dep/%d", i))
			mk.Spec.HTTPResp.Body = strings.Repeat("x", bodySize)
			m.AddMock(mk)
			m.NoteDiscardedWindow(at, at.Add(5*time.Millisecond))
			if i%200 == 199 {
				m.ResolveRange(base.Add(-time.Millisecond), base, fmt.Sprintf("kept-%d", i), true, false)
				drainMockChan(out)
			}
		}
		m.ResolveRange(base.Add(-time.Millisecond), base, "kept-last", true, false)
		drainMockChan(out)

		after := readHeap() - before
		if after > 32<<20 {
			t.Fatalf("retained heap after 8000 x 64KiB discarded leftovers = %.1f MiB, want <= 32 MiB", float64(after)/(1<<20))
		}
		if got := pool.total.Load(); got <= 0 || got > MaxHeldBytes {
			t.Fatalf("shared hold pool total for deferred stubs = %d, want in (0, %d]", got, MaxHeldBytes)
		}

		// Memory pressure must release deferred stubs and refund pool bytes,
		// while keeping deferredCutSpans fail-closed if a kept test overlaps.
		m.SetMemoryPressure(true)
		m.SetMemoryPressure(false)
		m.sharedLossMu.Lock()
		nStubs, stubBytes, evicted := len(m.deferredCutMocks), m.deferredCutBytes, m.deferredCutEvicted
		m.sharedLossMu.Unlock()
		if nStubs != 0 || stubBytes != 0 || !evicted {
			t.Fatalf("after memory pressure: stubs=%d bytes=%d evicted=%v, want (0, 0, true)", nStubs, stubBytes, evicted)
		}
		if got := pool.total.Load(); got != 0 {
			t.Fatalf("hold pool total after memory pressure = %d, want 0", got)
		}
		if sent := m.SendingTestCase("overlap-after-pressure", from, from.Add(20*time.Millisecond)); sent {
			t.Fatal("kept test overlapping pressure-cleared deferred cut was not left out")
		}
		if dropped.Load() == 0 {
			t.Fatal("OnDrop did not fire fail-closed after memory pressure cleared deferred stubs")
		}
	})

	t.Run("nil_onDrop_skips_deferred_list", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, _ := newPrimedDiscardedTestMgr(t, base)
		pool := newHoldPool(MaxHeldBytes)
		m.pool = pool
		m.OnDrop(nil)

		dReq := base.Add(-20 * time.Second)
		m.AddMock(perTestWriteMockAt(dReq.Add(50*time.Millisecond), "http://dep/nil-ondrop"))
		m.NoteDiscardedWindow(dReq, dReq.Add(200*time.Millisecond))
		m.ResolveRange(base.Add(-time.Millisecond), base, "kept", true, false)
		drainMockChan(out)

		m.sharedLossMu.Lock()
		nStubs, stubBytes := len(m.deferredCutMocks), m.deferredCutBytes
		m.sharedLossMu.Unlock()
		if nStubs != 0 || stubBytes != 0 || pool.total.Load() != 0 {
			t.Fatalf("with nil OnDrop: stubs=%d bytes=%d pool=%d, want (0, 0, 0)", nStubs, stubBytes, pool.total.Load())
		}
	})

	t.Run("tight_hold_pool_budget_evicts_and_stays_fail_closed", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		pool := newHoldPool(2048)
		m.pool = pool

		d0 := base.Add(-40 * time.Second)
		for i := 0; i < 40; i++ {
			at := d0.Add(time.Duration(i) * 100 * time.Millisecond)
			m.AddMock(perTestWriteMockAt(at.Add(10*time.Millisecond), fmt.Sprintf("http://dep/b/%d", i)))
			m.NoteDiscardedWindow(at, at.Add(50*time.Millisecond))
		}
		m.ResolveRange(base.Add(-time.Millisecond), base, "kept", true, false)
		drainMockChan(out)

		if got := pool.total.Load(); got > 2048 {
			t.Fatalf("pool total = %d, exceeds tight budget 2048", got)
		}
		m.sharedLossMu.Lock()
		evicted := m.deferredCutEvicted
		m.sharedLossMu.Unlock()
		if !evicted {
			t.Fatal("expected tight budget to evict older stubs")
		}
		if sent := m.SendingTestCase("overlap-evicted", d0, d0.Add(60*time.Millisecond)); sent {
			t.Fatal("kept test overlapping budget-evicted stub was not left out")
		}
		if dropped.Load() == 0 {
			t.Fatal("OnDrop did not fire fail-closed for budget-evicted stub")
		}
	})
}

func TestNoteDiscardedWindowUnboundCutAndOwnershipPredicate(t *testing.T) {
	t.Run("closed_output_channel_fires_OnDrop_immediately", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		dReq := base.Add(-20 * time.Second)
		m.AddMock(perTestWriteMockAt(dReq.Add(50*time.Millisecond), "http://dep/unbound"))
		m.NoteDiscardedWindow(dReq, dReq.Add(300*time.Millisecond))

		m.outChanMu.Lock()
		m.outChanClosed = true
		m.outChanMu.Unlock()

		m.ResolveRange(base.Add(-time.Millisecond), base, "other", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop on unbound cut = %d, want 1", got)
		}
	})

	t.Run("SetCanDeferCutDrop_false_fires_OnDrop_immediately_true_defers", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		m.SetCanDeferCutDrop(func(mk *models.Mock) bool {
			return mk != nil && mk.ConnectionID == "own-conn"
		})

		dReq := base.Add(-20 * time.Second)
		ownMock := perTestWriteMockAt(dReq.Add(20*time.Millisecond), "http://dep/own")
		ownMock.ConnectionID = "own-conn"
		foreignMock := perTestWriteMockAt(dReq.Add(40*time.Millisecond), "http://dep/foreign")
		foreignMock.ConnectionID = "other-runtime-conn"
		m.AddMock(ownMock)
		m.AddMock(foreignMock)
		m.NoteDiscardedWindow(dReq, dReq.Add(200*time.Millisecond))

		m.ResolveRange(base.Add(-time.Millisecond), base, "other", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop after cut with one foreign and one own mock = %d, want 1", got)
		}
	})
}

func TestNoteDiscardedWindowImmediateOnDropSafetyGuardsAndLifecycle(t *testing.T) {
	t.Run("unnamed_sent_TC_reaching_cut_fires_OnDrop_immediately", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		// Send one earliest wide test case [base-40s, base-10s] that reaches
		// dReq (base-20s), then overflow sentTCs with short test cases ending
		// at base-34s so the wide test case is evicted into unnamedThrough
		// while zero remaining named test cases overlap dReq (revoked == 0).
		if !m.SendingTestCase("wide-early", base.Add(-40*time.Second), base.Add(-10*time.Second)) {
			t.Fatal("wide-early unexpectedly left out")
		}
		shortStart := base.Add(-35 * time.Second)
		for i := 0; i < maxSentTCs+5; i++ {
			st := shortStart.Add(time.Duration(i) * time.Microsecond)
			_ = m.SendingTestCase(fmt.Sprintf("short-%d", i), st, base.Add(-34*time.Second))
		}
		dReq := base.Add(-20 * time.Second)
		m.AddMock(perTestWriteMockAt(dReq.Add(50*time.Millisecond), "http://dep/unnamed"))
		m.NoteDiscardedWindow(dReq, dReq.Add(200*time.Millisecond))

		m.ResolveRange(base.Add(-time.Millisecond), base, "kept", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop when unnamed sent TC reaches discarded-span cut = %d, want 1", got)
		}
	})

	t.Run("startup_reread_fires_OnDrop_immediately", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		// First sent TC at [base-30s, base-29s]: dReq (base-20s) is after
		// firstSent and revokes nothing (revoked == 0, unnamedThrough == 0),
		// while startupLost at base-35s (< firstSent) triggers reread != nil.
		if !m.SendingTestCase("first-sent", base.Add(-30*time.Second), base.Add(-29*time.Second)) {
			t.Fatal("first-sent unexpectedly left out")
		}
		startupMk := perTestWriteMockAt(base.Add(-35*time.Second), "http://dep/startup")
		startupMk.TestModeInfo.IsStartup = true
		m.sharedLossMu.Lock()
		m.startupLost = map[string]lostStartup{"": {req: startupMk.Spec.ReqTimestampMock, fields: lostFields(startupMk, "test")}}
		m.sharedLossMu.Unlock()

		dReq := base.Add(-20 * time.Second)
		m.AddMock(perTestWriteMockAt(dReq.Add(50*time.Millisecond), "http://dep/after-reread"))
		m.NoteDiscardedWindow(dReq, dReq.Add(200*time.Millisecond))

		m.ResolveRange(base.Add(-time.Millisecond), base, "kept", true, false)
		drainMockChan(out)
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop when startup reread fires during discarded-span cut = %d, want 1", got)
		}
	})

	t.Run("duplicate_leftovers_counter_credited_on_deferred_cut", func(t *testing.T) {
		base := time.Now().Round(0)
		core, logs := observer.New(zapcore.DebugLevel)
		m, out, _ := newPrimedDiscardedTestMgr(t, base)
		m.logger = zap.New(core)

		dReq := base.Add(-20 * time.Second)
		m.AddMock(perTestWriteMockAt(dReq.Add(50*time.Millisecond), "http://dep/dup-tally"))
		m.NoteDiscardedWindow(dReq, dReq.Add(200*time.Millisecond))
		m.ResolveRange(base.Add(-time.Millisecond), base, "kept", true, false)
		drainMockChan(out)

		var dupCount, outCount int64
		var found bool
		for _, e := range logs.All() {
			cm := e.ContextMap()
			if v, ok := cm["dropped_duplicate_leftovers"]; ok {
				if n, ok := v.(int64); ok && n > 0 {
					dupCount += n
					if o, ok := cm["dropped_outside_any_window"].(int64); ok {
						outCount += o
					}
					found = true
				}
			}
		}
		if !found || dupCount != 1 || outCount != 0 {
			t.Fatalf("deferred cut tally: found=%v dropped_duplicate_leftovers=%d dropped_outside_any_window=%d, want (true, 1, 0)", found, dupCount, outCount)
		}
	})

	t.Run("shared_mock_before_first_sent_TC_fires_OnDrop_immediately", func(t *testing.T) {
		base := time.Now().Round(0)
		m, _, dropped := newPrimedDiscardedTestMgr(t, base)
		// A mock any test may need (servedToAnyTest: e.g. LifetimeSession)
		// must NEVER defer OnDrop even when cutDroppedItems receives
		// deferred=true.
		sharedMk := perTestWriteMockAt(base.Add(-20*time.Second), "http://dep/shared-session")
		sharedMk.TestModeInfo.Lifetime = models.LifetimeSession
		epoch := m.revokeEpoch.Load()
		m.cutDroppedItems([]cutItem{{mock: sharedMk, deferred: true}}, epoch, true, "test", false)
		if got := dropped.Load(); got != 1 {
			t.Fatalf("OnDrop for mock any test may need = %d, want 1", got)
		}
	})

	t.Run("SetOutputChannel_and_CheckedBefore_and_exact_boundaries", func(t *testing.T) {
		base := time.Now().Round(0)
		m, out, dropped := newPrimedDiscardedTestMgr(t, base)
		pool := newHoldPool(MaxHeldBytes)
		m.pool = pool

		// Exact window start and end boundary checks.
		d1 := base.Add(-30 * time.Second)
		at1 := d1.Add(50 * time.Millisecond)
		d2 := base.Add(-25 * time.Second)
		at2 := d2.Add(50 * time.Millisecond)
		d3 := base.Add(-20 * time.Second)
		at3 := d3.Add(50 * time.Millisecond)
		for _, pair := range [][2]time.Time{{d1, at1}, {d2, at2}, {d3, at3}} {
			m.AddMock(perTestWriteMockAt(pair[1], "http://dep/bound"))
			m.NoteDiscardedWindow(pair[0], pair[0].Add(200*time.Millisecond))
		}
		m.ResolveRange(base.Add(-time.Millisecond), base, "kept", true, false)
		drainMockChan(out)
		if dropped.Load() != 0 {
			t.Fatalf("expected all 3 deferred, got OnDrop=%d", dropped.Load())
		}

		// CheckedBefore(d2) prunes d1 (< d2) and keeps d2 and d3 (>= d2).
		m.CheckedBefore(d2)
		m.sharedLossMu.Lock()
		remaining := len(m.deferredCutMocks)
		m.sharedLossMu.Unlock()
		if remaining != 2 {
			t.Fatalf("CheckedBefore remaining deferred stubs = %d, want 2", remaining)
		}

		// Exact start boundary: from == at2.
		if sent := m.SendingTestCase("exact-start", at2, at2.Add(10*time.Millisecond)); sent {
			t.Fatal("exact start boundary was not left out")
		}
		if dropped.Load() != 1 {
			t.Fatalf("exact start boundary OnDrop = %d, want 1", dropped.Load())
		}
		// Exact end boundary: to == at3.
		if sent := m.SendingTestCase("exact-end", at3.Add(-10*time.Millisecond), at3); sent {
			t.Fatal("exact end boundary was not left out")
		}
		if dropped.Load() != 2 {
			t.Fatalf("exact end boundary OnDrop = %d, want 2", dropped.Load())
		}

		// New recording via SetOutputChannel clears deferred stubs and refunds pool.
		d4 := base.Add(-15 * time.Second)
		m.AddMock(perTestWriteMockAt(d4.Add(50*time.Millisecond), "http://dep/next-rec"))
		m.NoteDiscardedWindow(d4, d4.Add(200*time.Millisecond))
		m.ResolveRange(base.Add(-time.Millisecond), base, "kept-2", true, false)
		drainMockChan(out)
		if pool.total.Load() == 0 {
			t.Fatal("expected deferred stub bytes in hold pool before SetOutputChannel")
		}
		m.SetOutputChannel(make(chan *models.Mock, 16))
		m.sharedLossMu.Lock()
		afterReset := len(m.deferredCutMocks)
		m.sharedLossMu.Unlock()
		if afterReset != 0 || pool.total.Load() != 0 {
			t.Fatalf("after SetOutputChannel: stubs=%d pool=%d, want (0, 0)", afterReset, pool.total.Load())
		}
	})

	t.Run("cap_eviction_keeps_newest_stubs_and_evicts_oldest", func(t *testing.T) {
		base := time.Now().Round(0)
		m, _, _ := newPrimedDiscardedTestMgr(t, base)
		pool := newHoldPool(MaxHeldBytes)
		m.pool = pool

		m.sharedLossMu.Lock()
		for i := 0; i < maxDeferredCutMocks+10; i++ {
			at := base.Add(-time.Hour).Add(time.Duration(i) * time.Millisecond)
			mk := perTestWriteMockAt(at, "http://dep/cap")
			mk.ConnectionID = fmt.Sprintf("conn-%d", i)
			m.recordDeferredCutDropLocked(at, mk)
		}
		kept := len(m.deferredCutMocks)
		newest := m.deferredCutMocks[kept-1].mock.ConnectionID
		oldest := m.deferredCutMocks[0].mock.ConnectionID
		m.sharedLossMu.Unlock()

		wantNewest := fmt.Sprintf("conn-%d", maxDeferredCutMocks+9)
		if newest != wantNewest {
			t.Fatalf("newest kept stub = %q, want %q (cap eviction dropped newest instead of oldest)", newest, wantNewest)
		}
		if oldest == "conn-0" {
			t.Fatalf("oldest kept stub = %q, expected conn-0 to be evicted", oldest)
		}
	})
}
