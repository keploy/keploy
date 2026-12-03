package manager

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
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

	// Nil receiver, zero bounds, and inverted spans are ignored safely.
	var nilMgr *SyncMockManager
	nilMgr.NoteDiscardedWindow(base, base.Add(time.Second))
	m.NoteDiscardedWindow(time.Time{}, base)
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
			dMock := perTestWriteMockAt(dStart.Add(50*time.Millisecond), "http://db/dup-held")
			genuineMock := perTestWriteMockAt(dEnd.Add(500*time.Millisecond), "http://db/genuine-held")

			if noteBeforeHold {
				m.NoteDiscardedWindow(dStart, dEnd)
			}
			m.AddMock(dMock)
			m.AddMock(genuineMock)

			// Trigger stale cutoff while longWin is open -> both mocks move to hold.
			m.ResolveRange(base.Add(-100*time.Millisecond), base, "sweep-kept", true, false)
			drainMockChan(out)
			if dropped.Load() != 0 {
				t.Fatalf("OnDrop fired while mocks were still held: %d", dropped.Load())
			}

			if !noteBeforeHold {
				m.NoteDiscardedWindow(dStart, dEnd)
			}

			// longWin closes without taking either mock -> dropHeldLocked runs:
			// dMock must be classified as droppedDuplicateLeftover (no OnDrop),
			// while genuineMock must still fire OnDrop once.
			longWin.Close()
			if got := dropped.Load(); got != 1 {
				t.Fatalf("OnDrop after hold release = %d, want 1 (only genuineMock outside discarded span)", got)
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

	// Exceed maxDiscardedSpans with strictly disjoint spans spaced 10 ms apart
	// (each 2 ms wide, 8 ms gap between consecutive spans).
	const total = maxDiscardedSpans + 500
	start := base.Add(-200 * time.Second)
	for i := 0; i < total; i++ {
		s := start.Add(time.Duration(i) * 10 * time.Millisecond)
		m.NoteDiscardedWindow(s, s.Add(2*time.Millisecond))
	}
	if got := m.discarded.count(); got == 0 || got > maxDiscardedSpans {
		t.Fatalf("discarded span count = %d, want 1..%d", got, maxDiscardedSpans)
	}

	// Newest spans are retained (no OnDrop) and gaps between them are NEVER
	// bridged (genuine unowned mock in the gap still triggers OnDrop).
	lastSpanStart := start.Add(time.Duration(total-1) * 10 * time.Millisecond)
	prevSpanStart := start.Add(time.Duration(total-2) * 10 * time.Millisecond)
	inNewest := perTestWriteMockAt(lastSpanStart.Add(time.Millisecond), "http://db/in-newest")
	inGap := perTestWriteMockAt(prevSpanStart.Add(5*time.Millisecond), "http://db/in-gap")
	m.AddMock(inNewest)
	m.AddMock(inGap)

	m.ResolveRange(base.Add(-100*time.Millisecond), base, "trigger-cut", true, false)
	drainMockChan(out)

	if got := dropped.Load(); got != 1 {
		t.Fatalf("OnDrop = %d, want 1 (inGap must NOT be hidden by gap-bridging; inNewest must be suppressed)", got)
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
