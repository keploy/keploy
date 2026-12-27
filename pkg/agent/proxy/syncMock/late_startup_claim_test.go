package manager

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
)

// In proxyless / low-latency mode (SetWindowsOpenLate), a request's window may
// open only after its egress mock has already reached the manager. During the
// startup window, an earlier request's resolve or a flush tick rescues that
// buffered startup mock immediately while no window is open for the next
// request yet. The note must be kept for StaleHorizon so sequential requests
// (the alpha/beta/gamma/delta shape) each still map their own startup mock once
// their windows open and resolve.
func TestLateStartupClaimSequentialRequests(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 32)
	maps := make(chan models.TestMockMapping, 32)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	base := time.Now().Add(-500 * time.Millisecond)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	// beta is open; its own mock and gamma's egress mock are both in the buffer
	// before gamma's window has opened.
	wBeta := mgr.OpenWindow(at(0), nil)
	mBeta := httpMockAt(at(10))
	mGamma := httpMockAt(at(60))
	mgr.AddMock(mBeta)
	mgr.AddMock(mGamma)
	if !mBeta.TestModeInfo.IsStartup || !mGamma.TestModeInfo.IsStartup {
		t.Fatal("fixture: expected startup-tagged mocks")
	}

	// beta resolves and closes its window; m.open is now empty while mGamma was
	// rescued out of the buffer.
	wBeta.Keep()
	mgr.ResolveKept(wBeta, at(0), at(30), "get-kind-beta-1", true)
	wBeta.Close()
	if !hasMock(sentMocks(out), mGamma) {
		t.Fatal("fixture: beta's resolve did not rescue gamma's startup mock")
	}

	// A flush tick between beta closing and gamma opening must not prune mGamma.
	mgr.FlushOwnedWindows()

	// gamma opens late; delta's egress mock lands in the buffer before delta's
	// window opens.
	wGamma := mgr.OpenWindow(at(50), nil)
	mDelta := httpMockAt(at(110))
	mgr.AddMock(mDelta)
	wGamma.Keep()
	mgr.ResolveKept(wGamma, at(50), at(80), "get-kind-gamma-1", true)
	wGamma.Close()
	if !hasMock(sentMocks(out), mDelta) {
		t.Fatal("fixture: gamma's resolve did not rescue delta's startup mock")
	}

	// Another flush tick with m.open empty before delta opens.
	mgr.FlushOwnedWindows()

	wDelta := mgr.OpenWindow(at(100), nil)
	wDelta.Keep()
	mgr.ResolveKept(wDelta, at(100), at(130), "get-kind-delta-1", true)
	wDelta.Close()

	got := allMapped(maps)
	if !got["get-kind-beta-1"][mBeta.Name] || got["get-kind-beta-1"][mGamma.Name] || got["get-kind-beta-1"][mDelta.Name] {
		t.Fatalf("get-kind-beta-1 mapped %v, want only %q", got["get-kind-beta-1"], mBeta.Name)
	}
	if !got["get-kind-gamma-1"][mGamma.Name] || got["get-kind-gamma-1"][mBeta.Name] || got["get-kind-gamma-1"][mDelta.Name] {
		t.Fatalf("get-kind-gamma-1 mapped %v, want only %q", got["get-kind-gamma-1"], mGamma.Name)
	}
	if !got["get-kind-delta-1"][mDelta.Name] || got["get-kind-delta-1"][mBeta.Name] || got["get-kind-delta-1"][mGamma.Name] {
		t.Fatalf("get-kind-delta-1 mapped %v, want only %q", got["get-kind-delta-1"], mDelta.Name)
	}
	mgr.mu.Lock()
	left := len(mgr.sentClaimed)
	mgr.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d sentClaimed notes left after all late windows claimed their mocks, want 0", left)
	}
}

// Whichever pass rescues a recent startup mock before its request's window
// opens (SetWindowsOpenLate) — an earlier resolve, the flush ticker, a
// duplicate cycle's DeleteMocksStrictlyBefore, or a concurrent duplicate's
// ResolveRange — the late-opening request still maps that mock once it resolves.
func TestLateStartupClaimWhicheverPassRescues(t *testing.T) {
	t.Parallel()
	duplicate := func(mgr *SyncMockManager, start time.Time) {
		mgr.ResolveRange(start.Add(-5*time.Millisecond), start.Add(20*time.Millisecond), "test-0", false, true)
	}
	for _, tc := range []struct {
		name          string
		before, after func(mgr *SyncMockManager, start time.Time)
	}{
		{"earlier kept resolve", nil, func(mgr *SyncMockManager, start time.Time) {
			o := start.Add(-100 * time.Millisecond)
			mgr.ResolveRange(o, o.Add(10*time.Millisecond), "test-earlier", true, true)
		}},
		{"flush ticker", nil, func(mgr *SyncMockManager, _ time.Time) {
			mgr.FlushOwnedWindows()
		}},
		{"duplicate DeleteMocksStrictlyBefore", nil, func(mgr *SyncMockManager, start time.Time) {
			mgr.DeleteMocksStrictlyBefore(start.Add(50 * time.Millisecond))
		}},
		{"concurrent duplicate ResolveRange", nil, duplicate},
		{"flush after duplicate ResolveRange", duplicate, func(mgr *SyncMockManager, _ time.Time) {
			mgr.FlushOwnedWindows()
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := lateMockTestManager(out, maps, true)
			mgr.SetWindowsOpenLate()

			start := time.Now().Add(-300 * time.Millisecond)
			if tc.before != nil {
				tc.before(mgr, start)
			}
			call := httpMockAt(start.Add(10 * time.Millisecond))
			mgr.AddMock(call)
			tc.after(mgr, start)
			if !hasMock(sentMocks(out), call) {
				t.Fatal("fixture: rescue pass did not send the startup mock")
			}
			// A flush tick while m.open is still empty must keep the recent note.
			mgr.FlushOwnedWindows()

			w := mgr.OpenWindow(start, nil)
			w.Keep()
			mgr.ResolveKept(w, start, start.Add(30*time.Millisecond), "test-late", true)
			w.Close()
			if !mappedIDs(maps, "test-late")[call.Name] {
				t.Fatalf("test-late did not map its startup mock %q after %s", call.Name, tc.name)
			}
		})
	}
}

// Keeping a recent startup mock claimable under SetWindowsOpenLate must never
// attach it to the wrong test: a mock requested strictly between two late
// windows attaches to neither, while each window still maps only the mock
// whose request time falls within its own [start, end].
func TestLateStartupClaimBetweenTwoLateWindowsNeverAttachesToWrongTest(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	base := time.Now().Add(-500 * time.Millisecond)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	inW1 := httpMockAt(at(10))
	between := httpMockAt(at(50))
	inW2 := httpMockAt(at(90))
	mgr.AddMock(inW1)
	mgr.AddMock(between)
	mgr.AddMock(inW2)
	mgr.FlushOwnedWindows()

	if sent := sentMocks(out); !hasMock(sent, inW1) || !hasMock(sent, between) || !hasMock(sent, inW2) {
		t.Fatal("fixture: flush did not send all three startup mocks")
	}

	w1 := mgr.OpenWindow(at(0), nil)
	w1.Keep()
	mgr.ResolveKept(w1, at(0), at(30), "test-1", true)
	w1.Close()

	w2 := mgr.OpenWindow(at(70), nil)
	w2.Keep()
	mgr.ResolveKept(w2, at(70), at(110), "test-2", true)
	w2.Close()

	got := allMapped(maps)
	if !got["test-1"][inW1.Name] || got["test-1"][between.Name] || got["test-1"][inW2.Name] {
		t.Fatalf("test-1 mapped %v, want only %q", got["test-1"], inW1.Name)
	}
	if !got["test-2"][inW2.Name] || got["test-2"][between.Name] || got["test-2"][inW1.Name] {
		t.Fatalf("test-2 mapped %v, want only %q", got["test-2"], inW2.Name)
	}
	mgr.mu.Lock()
	left := len(mgr.sentClaimed)
	var leftName string
	if left == 1 {
		leftName = mgr.sentClaimed[0].name
	}
	mgr.mu.Unlock()
	if left != 1 || leftName != between.Name {
		t.Fatalf("sentClaimed left=%d (%q), want only unclaimed between mock %q", left, leftName, between.Name)
	}
}

// A true boot mock older than StaleHorizon must not linger in sentClaimed even
// when SetWindowsOpenLate is enabled — neither noted initially nor retained
// across pruning once any spanning open window closes.
func TestLateStartupClaimTrueBootMockAgesOut(t *testing.T) {
	t.Parallel()
	t.Run("not noted when already older than StaleHorizon", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := lateMockTestManager(out, maps, true)
		mgr.SetWindowsOpenLate()

		old := time.Now().Add(-StaleHorizon - time.Second)
		boot := httpMockAt(old)
		mgr.AddMock(boot)
		// Rescue via an unrelated resolve (which does not run pruneSentClaimedLocked)
		// so we directly verify startupClaimedLocked itself does not note it.
		other := time.Now().Add(-100 * time.Millisecond)
		mgr.ResolveRange(other, other.Add(10*time.Millisecond), "test-other", true, true)
		if !hasMock(sentMocks(out), boot) {
			t.Fatal("fixture: boot mock was not sent")
		}
		mgr.mu.Lock()
		n := len(mgr.sentClaimed)
		mgr.mu.Unlock()
		if n != 0 {
			t.Fatalf("%d sentClaimed notes kept for a boot mock older than StaleHorizon, want 0", n)
		}
		mgr.ResolveRange(old.Add(-time.Millisecond), old.Add(time.Millisecond), "test-after-boot", true, true)
		if mappedIDs(maps, "test-after-boot")[boot.Name] {
			t.Fatal("boot mock older than StaleHorizon was attached to a later resolve")
		}
	})
	t.Run("pruned once older than StaleHorizon after open window closes", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := lateMockTestManager(out, maps, true)
		mgr.SetWindowsOpenLate()

		old := time.Now().Add(-StaleHorizon - time.Second)
		w := mgr.OpenWindow(old, nil)
		boot := httpMockAt(old.Add(10 * time.Millisecond))
		mgr.AddMock(boot)
		mgr.FlushOwnedWindows()
		mgr.mu.Lock()
		notedCount := len(mgr.sentClaimed)
		mgr.mu.Unlock()
		if notedCount != 1 {
			t.Fatalf("fixture: %d sentClaimed notes while spanning open window exists, want 1", notedCount)
		}
		w.Close()
		mgr.FlushOwnedWindows()
		mgr.mu.Lock()
		afterPrune := len(mgr.sentClaimed)
		mgr.mu.Unlock()
		if afterPrune != 0 {
			t.Fatalf("%d sentClaimed notes left after open window closed and entry is older than StaleHorizon, want 0", afterPrune)
		}
		mgr.ResolveRange(old, old.Add(50*time.Millisecond), "test-after-prune", true, true)
		if mappedIDs(maps, "test-after-prune")[boot.Name] {
			t.Fatal("pruned boot mock was attached to a later resolve")
		}
	})
}

// When SetWindowsOpenLate has NOT been called, startup mocks with no spanning
// open window are neither noted nor retained across pruning, preserving the
// proxy-mode invariant unchanged.
func TestLateStartupClaimUnchangedWhenWindowsDoNotOpenLate(t *testing.T) {
	t.Parallel()
	t.Run("not noted when no window is open", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := lateMockTestManager(out, maps, true)

		start := time.Now().Add(-100 * time.Millisecond)
		call := httpMockAt(start.Add(10 * time.Millisecond))
		mgr.AddMock(call)
		// Rescue via an unrelated resolve (which does not run pruneSentClaimedLocked)
		// so we directly verify startupClaimedLocked itself does not note it.
		other := start.Add(-50 * time.Millisecond)
		mgr.ResolveRange(other, other.Add(10*time.Millisecond), "test-other", true, true)
		if !hasMock(sentMocks(out), call) {
			t.Fatal("fixture: startup mock was not sent")
		}
		mgr.mu.Lock()
		n := len(mgr.sentClaimed)
		mgr.mu.Unlock()
		if n != 0 {
			t.Fatalf("%d sentClaimed notes kept without SetWindowsOpenLate, want 0", n)
		}
		w := mgr.OpenWindow(start, nil)
		w.Keep()
		mgr.ResolveKept(w, start, start.Add(30*time.Millisecond), "test-proxy", true)
		w.Close()
		if mappedIDs(maps, "test-proxy")[call.Name] {
			t.Fatal("proxy-mode resolve mapped a startup mock rescued while no window was open")
		}
	})
	t.Run("pruned immediately once open window closes", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := lateMockTestManager(out, maps, true)

		start := time.Now().Add(-100 * time.Millisecond)
		w := mgr.OpenWindow(start, nil)
		call := httpMockAt(start.Add(10 * time.Millisecond))
		mgr.AddMock(call)
		mgr.FlushOwnedWindows()
		w.Close()
		mgr.FlushOwnedWindows()
		mgr.mu.Lock()
		n := len(mgr.sentClaimed)
		mgr.mu.Unlock()
		if n != 0 {
			t.Fatalf("%d sentClaimed notes left after open window closed without SetWindowsOpenLate, want 0", n)
		}
	})
}

// A capacity drop on a startup mock rescued before its request's window opens
// (SetWindowsOpenLate) must still revoke the test that later claims it and omit
// the dropped mock from that test's mapping.
func TestLateStartupClaimCapacityDropRevokesClaimingTest(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock) // no reader: send drops on budget
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()
	stalledOutClock(mgr)

	start := time.Now().Add(-200 * time.Millisecond)
	call := httpMockAt(start.Add(10 * time.Millisecond))
	mgr.AddMock(call)
	mgr.FlushOwnedWindows()
	waitOutQueue(t, mgr)
	if mgr.DropCount() != 1 {
		t.Fatalf("fixture: %d mocks dropped, want 1", mgr.DropCount())
	}

	// An intermediate flush while m.open is still empty must keep the drop note.
	mgr.FlushOwnedWindows()

	w := mgr.OpenWindow(start, nil)
	w.Keep()
	mgr.ResolveKept(w, start, start.Add(30*time.Millisecond), "test-late-dropped", true)
	w.Close()

	if !mgr.WasMockDroppedForTC("test-late-dropped") {
		t.Fatal("test-late-dropped claimed a capacity-dropped startup mock and was not revoked")
	}
	if mappedIDs(maps, "test-late-dropped")[call.Name] {
		t.Fatalf("test-late-dropped mapping names %q, which was dropped", call.Name)
	}
}

func sentClaimCount(mgr *SyncMockManager) int {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return len(mgr.sentClaimed)
}

// A mock well inside StaleHorizon (5.5 s old) must stay claimable across a
// flush tick and be mapped by its late window: pins the size of StaleHorizon
// from below so a tightened bound (e.g. 1 s) fails.
func TestLateStartupClaimHorizonNotTightened(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	mgr.clock = func() time.Time { return now }

	start := now.Add(-StaleHorizon + 1500*time.Millisecond)
	m := httpMockAt(start.Add(10 * time.Millisecond))
	mgr.AddMock(m)
	mgr.FlushOwnedWindows() // rescue + note
	mgr.FlushOwnedWindows() // prune pass with no window open

	w := mgr.OpenWindow(start, nil)
	w.Keep()
	mgr.ResolveKept(w, start, start.Add(30*time.Millisecond), "test-horizon", true)
	w.Close()
	if !mappedIDs(maps, "test-horizon")[m.Name] {
		t.Fatal("a 5.5 s old startup mock was not claimable by its late window")
	}
}

// Many startup mocks rescued with no window open: once they pass StaleHorizon a
// flush tick forgets every note (memory bounded by age, not only maxSentClaimed).
func TestLateStartupClaimNotesAgeOut(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 4096)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	mgr.clock = func() time.Time { return now }

	// All 2000 mocks sit inside StaleHorizon at t=now; advancing the clock by
	// 300 ms moves every one past StaleHorizon without wall-clock sleeps.
	old := now.Add(-StaleHorizon + 200*time.Millisecond)
	for i := 0; i < 2000; i++ {
		mgr.AddMock(httpMockAt(old.Add(time.Duration(i) * time.Microsecond)))
	}
	mgr.FlushOwnedWindows()
	if n := sentClaimCount(mgr); n != 2000 {
		t.Fatalf("fixture: %d notes, want 2000", n)
	}
	now = now.Add(300 * time.Millisecond)
	mgr.FlushOwnedWindows()
	if n := sentClaimCount(mgr); n != 0 {
		t.Fatalf("%d notes left past StaleHorizon, want 0", n)
	}
}

// Boundaries of the [start, end] take in takeSentClaimedLocked: a mock 1 ns
// before start or 1 ns after end is not mapped; one exactly at start or exactly
// at end is mapped.
func TestLateStartupClaimWindowBoundaries(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	start := time.Now().Add(-500 * time.Millisecond)
	end := start.Add(30 * time.Millisecond)
	before := httpMockAt(start.Add(-time.Nanosecond))
	atStart := httpMockAt(start)
	atEnd := httpMockAt(end)
	after := httpMockAt(end.Add(time.Nanosecond))
	for _, m := range []*models.Mock{before, atStart, atEnd, after} {
		mgr.AddMock(m)
	}
	mgr.FlushOwnedWindows()
	mgr.FlushOwnedWindows()

	w := mgr.OpenWindow(start, nil)
	w.Keep()
	mgr.ResolveKept(w, start, end, "test-bounds", true)
	w.Close()

	got := mappedIDs(maps, "test-bounds")
	if got[before.Name] || got[after.Name] {
		t.Fatalf("mapped a mock outside [start,end]: %v", got)
	}
	if !got[atStart.Name] || !got[atEnd.Name] {
		t.Fatalf("did not map the mocks exactly at start/end: %v (start %q end %q)", got, atStart.Name, atEnd.Name)
	}
}

// The late-open StaleHorizon fallback applies only to owner-less notes: an
// owner-bound note (yielded-window return path, owner != nil) is not noted
// through the horizon clause when no other open window spans it.
func TestLateStartupClaimOwnerBoundNotNotedViaHorizon(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	now := time.Now()
	mk := httpMockAt(now.Add(-100 * time.Millisecond))
	mk.Name = "mock-owner-bound"
	owner := &resolvedWindow{start: now.Add(-time.Second), end: now, testName: "test-owner", mapping: true, keep: true}
	mgr.mu.Lock()
	noted := mgr.noteSentClaimedLocked(mk, nil, owner)
	n := len(mgr.sentClaimed)
	mgr.mu.Unlock()
	if noted || n != 0 {
		t.Fatalf("owner-bound mock noted=%v len=%d under SetWindowsOpenLate with no spanning open window, want false/0", noted, n)
	}
}

// Two late windows that both span one rescued startup mock: the first kept
// resolve takes it and the second never maps it (no double mapping), in either
// resolve order.
func TestLateStartupClaimOverlappingWindowsMapOnce(t *testing.T) {
	t.Parallel()
	for _, innerFirst := range []bool{true, false} {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := lateMockTestManager(out, maps, true)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-500 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
		m := httpMockAt(at(50))
		mgr.AddMock(m)
		mgr.FlushOwnedWindows()
		mgr.FlushOwnedWindows()

		resolve := func(s, e int, name string) {
			w := mgr.OpenWindow(at(s), nil)
			w.Keep()
			mgr.ResolveKept(w, at(s), at(e), name, true)
			w.Close()
		}
		if innerFirst {
			resolve(40, 60, "inner")
			resolve(0, 100, "outer")
		} else {
			resolve(0, 100, "outer")
			resolve(40, 60, "inner")
		}
		got := allMapped(maps)
		n := 0
		for _, ids := range got {
			if ids[m.Name] {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("innerFirst=%v: mock mapped by %d tests (%v), want exactly 1", innerFirst, n, got)
		}
		if left := sentClaimCount(mgr); left != 0 {
			t.Fatalf("innerFirst=%v: %d notes left, want 0", innerFirst, left)
		}
	}
}

// A static-dedup duplicate's resolve over a rescued note does not take it; the
// kept late window that spans it still does.
func TestLateStartupClaimDuplicateDoesNotTake(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	base := time.Now().Add(-500 * time.Millisecond)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	m := httpMockAt(at(50))
	mgr.AddMock(m)
	mgr.FlushOwnedWindows()
	mgr.ResolveRange(at(40), at(60), "test-0", false, true)
	mgr.FlushOwnedWindows()

	w := mgr.OpenWindow(at(45), nil)
	w.Keep()
	mgr.ResolveKept(w, at(45), at(55), "test-kept", true)
	w.Close()

	got := allMapped(maps)
	if got["test-0"][m.Name] {
		t.Fatal("a duplicate's resolve mapped the note")
	}
	if !got["test-kept"][m.Name] {
		t.Fatalf("the kept late window did not map the note: %v", got)
	}
}

// An untaken owner-less note never holds a stop's or a test's wait: PendingIn
// over its range is false.
func TestLateStartupClaimPendingInIgnoresUntakenNote(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 16)
	maps := make(chan models.TestMockMapping, 16)
	mgr := lateMockTestManager(out, maps, true)
	mgr.SetWindowsOpenLate()

	start := time.Now().Add(-300 * time.Millisecond)
	m := httpMockAt(start.Add(10 * time.Millisecond))
	mgr.AddMock(m)
	mgr.FlushOwnedWindows()
	waitOutQueue(t, mgr)
	if n := sentClaimCount(mgr); n != 1 {
		t.Fatalf("fixture: %d notes, want 1", n)
	}
	if mgr.PendingIn(start, start.Add(30*time.Millisecond)) {
		t.Fatal("PendingIn waits on an untaken owner-less note")
	}
}

func preFirstReqManager(out chan *models.Mock, mapping chan models.TestMockMapping) *SyncMockManager {
	mgr := &SyncMockManager{buffer: make([]*models.Mock, 0, defaultMockBufferCapacity)}
	mgr.SetOutputChannel(out)
	mgr.SetMappingChannel(context.Background(), mapping)
	return mgr
}

// In proxyless / low-latency mode (SetWindowsOpenLate), the very first test
// case's egress call can reach AddMock while firstReqSeen is still false
// (before the newly spawned ingress goroutine finishes parsing headers and
// calls SetFirstRequestSignaled). AddMock sends it immediately, so it must
// still get a correlation Name and a sentClaimed note; otherwise Test #1
// resolves with no mapping entry in mappings.yaml while Tests #2..N map fine.
func TestLateStartupClaimBeforeFirstRequestSignaled(t *testing.T) {
	t.Parallel()
	out := make(chan *models.Mock, 32)
	maps := make(chan models.TestMockMapping, 32)
	mgr := preFirstReqManager(out, maps)
	mgr.SetWindowsOpenLate()

	base := time.Now().Add(-500 * time.Millisecond)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	// Boot call before Test #1 and Test #1's own egress call both arrive while
	// firstReqSeen is still false.
	mBoot := httpMockAt(at(10))
	mFirst := httpMockAt(at(110))
	mgr.AddMock(mBoot)
	mgr.AddMock(mFirst)
	sent := sentMocks(out)
	if !hasMock(sent, mBoot) || !hasMock(sent, mFirst) {
		t.Fatalf("fixture: expected both pre-firstReqSeen mocks sent immediately, got %d", len(sent))
	}

	// Test #1's ingress parser catches up after mFirst already arrived.
	mgr.SetFirstRequestSignaled()
	w1 := mgr.OpenWindow(at(100), nil)
	w1.Keep()
	mgr.ResolveKept(w1, at(100), at(130), "get-count-a-1", true)
	w1.Close()

	got := allMapped(maps)
	if !got["get-count-a-1"][mFirst.Name] {
		t.Fatalf("get-count-a-1 missing pre-firstReqSeen mock %q in mappings: %v", mFirst.Name, got)
	}
	if got["get-count-a-1"][mBoot.Name] {
		t.Fatalf("get-count-a-1 mapped pre-request boot mock %q: %v", mBoot.Name, got)
	}
}

func TestPreFirstRequestSignaled_Guardrails(t *testing.T) {
	t.Run("classic_mode_without_SetWindowsOpenLate_does_not_rename_or_note", func(t *testing.T) {
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := preFirstReqManager(out, maps)

		now := time.Now().Add(-100 * time.Millisecond)
		// Even with an open window (classic async HTTP/gRPC opens windows while
		// firstReqSeen stays false), classic mode must not rename or note mocks.
		w := mgr.OpenWindow(now.Add(-10*time.Millisecond), nil)
		defer w.Close()

		m := httpMockAt(now)
		origName := m.Name
		mgr.AddMock(m)
		waitOutQueue(t, mgr)
		if m.Name != origName {
			t.Fatalf("classic pre-firstReqSeen mock should keep original Name %q, got %q", origName, m.Name)
		}
		if n := sentClaimCount(mgr); n != 0 {
			t.Fatalf("classic pre-firstReqSeen should leave 0 sentClaimed notes, got %d", n)
		}
	})

	t.Run("windowsOpenLate_skips_reusable_and_undelivered_mocks", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			t.Run(provenswitch.Env+"="+proven, func(t *testing.T) {
				t.Setenv(provenswitch.Env, proven)
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := preFirstReqManager(out, maps)
				mgr.SetWindowsOpenLate()

				now := time.Now().Add(-100 * time.Millisecond)
				mConn := httpMockAt(now)
				mConn.TestModeInfo.Lifetime = models.LifetimeConnection
				mConn.Spec.Metadata = map[string]string{"type": "config"}
				mUndelivered := httpMockAt(now.Add(5 * time.Millisecond))
				mUndelivered.TestModeInfo.Lifetime = models.LifetimePerTest
				mUndelivered.MarkUndelivered()
				mReusable := httpMockAt(now.Add(10 * time.Millisecond))
				mReusable.TestModeInfo.Lifetime = models.LifetimeSession
				mReusable.Spec.Metadata = map[string]string{"type": "config"}
				mSessionData := httpMockAt(now.Add(15 * time.Millisecond))
				mSessionData.TestModeInfo.Lifetime = models.LifetimeSession

				origConn, origUndel, origReusable, origSessionData := mConn.Name, mUndelivered.Name, mReusable.Name, mSessionData.Name
				mgr.AddMock(mConn)
				mgr.AddMock(mUndelivered)
				mgr.AddMock(mReusable)
				mgr.AddMock(mSessionData)
				waitOutQueue(t, mgr)
				if mConn.Name != origConn || mUndelivered.Name != origUndel || mReusable.Name != origReusable {
					t.Fatalf("proven=%q: connection/undelivered/config-session mocks should not be renamed: %q %q %q", proven, mConn.Name, mUndelivered.Name, mReusable.Name)
				}
				if proven == "1" {
					if mSessionData.Name == origSessionData {
						t.Fatalf("proven=%q: data-plane session-tier mock should be renamed, kept %q", proven, mSessionData.Name)
					}
					if n := sentClaimCount(mgr); n != 1 {
						t.Fatalf("proven=%q: data-plane session-tier mock should leave 1 sentClaimed note, got %d", proven, n)
					}
				} else {
					if mSessionData.Name != origSessionData {
						t.Fatalf("proven=%q: data-plane session-tier mock should not be renamed, got %q", proven, mSessionData.Name)
					}
					if n := sentClaimCount(mgr); n != 0 {
						t.Fatalf("proven=%q: connection/undelivered/session mocks should leave 0 sentClaimed notes, got %d", proven, n)
					}
				}
			})
		}
	})

	t.Run("capacity_drop_before_firstReqSeen_revokes_first_test_instead_of_mapping_missing_mock", func(t *testing.T) {
		out := make(chan *models.Mock) // no reader: send drops on stalledOutClock budget
		maps := make(chan models.TestMockMapping, 16)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()
		stalledOutClock(mgr)

		base := time.Now().Add(-200 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

		mDropped := httpMockAt(at(110))
		mgr.AddMock(mDropped)
		waitOutQueue(t, mgr)
		if mgr.DropCount() != 1 {
			t.Fatalf("fixture: %d mocks dropped, want 1", mgr.DropCount())
		}

		mgr.SetFirstRequestSignaled()
		w1 := mgr.OpenWindow(at(100), nil)
		w1.Keep()
		mgr.ResolveKept(w1, at(100), at(130), "get-count-a-1", true)
		w1.Close()

		if !mgr.WasMockDroppedForTC("get-count-a-1") {
			t.Fatal("expected WasMockDroppedForTC(get-count-a-1) == true after pre-firstReqSeen capacity drop")
		}
		if mappedIDs(maps, "get-count-a-1")[mDropped.Name] {
			t.Fatalf("dropped pre-firstReqSeen mock %q must not appear in mappings", mDropped.Name)
		}
	})
}

// In proxyless / low-latency mode without --sync (SetWindowsOpenLate, with
// firstReqSeen staying false), ingress ResolveKept can finish before the
// concurrent egress parser calls AddMock for the same call's dependency mock.
// AddMock must retroactively map that mock to its already-resolved kept window
// instead of leaving an unclaimed sentClaimed note and omitting the test from
// mappings.yaml.
func TestPreFirstRequestSignaled_LateMockAfterResolvedWindow(t *testing.T) {
	t.Parallel()

	t.Run("single_late_mock_after_resolved_window", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 32)
		maps := make(chan models.TestMockMapping, 32)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-500 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

		// Ingress resolves the test before the egress parser delivers its mock.
		w := mgr.OpenWindow(at(100), nil)
		w.Keep()
		mgr.ResolveKept(w, at(100), at(130), "grpc-tokenservice-nexttoken-4", true)
		w.Close()

		// Egress arrives after ResolveKept while firstReqSeen is still false.
		mLate := httpMockAt(at(115))
		if drop := mgr.AddMock(mLate); drop != MockTaken {
			t.Fatalf("AddMock returned %v, want MockTaken", drop)
		}
		waitOutQueue(t, mgr)

		if mgr.GetFirstReqSeen() {
			t.Fatal("firstReqSeen must remain false in non-sync mode")
		}
		if mLate.Name == "" {
			t.Fatal("late mock was not stamped with a correlation Name")
		}
		if !hasMock(sentMocks(out), mLate) {
			t.Fatal("late mock was not forwarded to output channel")
		}
		got := allMapped(maps)
		if !got["grpc-tokenservice-nexttoken-4"][mLate.Name] {
			t.Fatalf("grpc-tokenservice-nexttoken-4 missing late mock %q in mappings: %v", mLate.Name, got)
		}
		if left := sentClaimCount(mgr); left != 0 {
			t.Fatalf("expected 0 orphan sentClaimed notes, got %d", left)
		}
	})

	t.Run("twelve_rapid_grpc_tests_mixed_arrival_order", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 64)
		maps := make(chan models.TestMockMapping, 64)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-1 * time.Second)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

		want := make(map[string]*models.Mock, 12)
		for i := 0; i < 12; i++ {
			name := "grpc-test-" + string(rune('a'+i))
			s := at(i * 20)
			e := at(i*20 + 10)
			mk := httpMockAt(at(i*20 + 5))
			want[name] = mk

			w := mgr.OpenWindow(s, nil)
			if i%2 == 0 {
				// Egress wins the race: AddMock before ResolveKept.
				mgr.AddMock(mk)
				w.Keep()
				mgr.ResolveKept(w, s, e, name, true)
			} else {
				// Ingress wins the race: ResolveKept before AddMock.
				w.Keep()
				mgr.ResolveKept(w, s, e, name, true)
				mgr.AddMock(mk)
			}
			w.Close()
		}
		waitOutQueue(t, mgr)

		got := allMapped(maps)
		if len(got) != 12 {
			t.Fatalf("mapped %d tests, want all 12: %v", len(got), got)
		}
		for name, mk := range want {
			if len(got[name]) != 1 || !got[name][mk.Name] {
				t.Fatalf("test %s mapped %v, want only %q", name, got[name], mk.Name)
			}
		}
		if left := sentClaimCount(mgr); left != 0 {
			t.Fatalf("expected 0 orphan sentClaimed notes, got %d", left)
		}
	})

	t.Run("capacity_drop_on_late_mock_revokes_resolved_test", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock) // stalled: send drops on budget
		maps := make(chan models.TestMockMapping, 16)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()
		stalledOutClock(mgr)

		base := time.Now().Add(-300 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

		w := mgr.OpenWindow(at(100), nil)
		w.Keep()
		mgr.ResolveKept(w, at(100), at(130), "grpc-seedtokens-1", true)
		w.Close()

		mDropped := httpMockAt(at(115))
		mgr.AddMock(mDropped)
		waitOutQueue(t, mgr)

		if !mgr.WasMockDroppedForTC("grpc-seedtokens-1") {
			t.Fatal("expected WasMockDroppedForTC(grpc-seedtokens-1) == true after late-mock capacity drop")
		}
	})

	t.Run("duplicate_resolved_window_still_allows_later_kept_window_to_claim", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-500 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

		// Duplicate resolves [40, 60] first.
		mgr.ResolveRange(at(40), at(60), "dup-0", false, true)
		// Mock arrives at 50 while firstReqSeen is false.
		m := httpMockAt(at(50))
		mgr.AddMock(m)
		waitOutQueue(t, mgr)

		// Later kept window [45, 55] opens and resolves.
		w := mgr.OpenWindow(at(45), nil)
		w.Keep()
		mgr.ResolveKept(w, at(45), at(55), "kept-1", true)
		w.Close()

		got := allMapped(maps)
		if got["dup-0"][m.Name] {
			t.Fatal("duplicate window must not map the mock")
		}
		if !got["kept-1"][m.Name] {
			t.Fatalf("kept-1 did not claim mock %q after duplicate resolve: %v", m.Name, got)
		}
	})

	t.Run("yielded_window_with_open_claim_hands_to_open_or_returns_to_yielded", func(t *testing.T) {
		t.Parallel()
		for _, openKept := range []bool{true, false} {
			name := "open_kept"
			if !openKept {
				name = "open_unkept_returns_to_yielded"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				out := make(chan *models.Mock, 16)
				maps := make(chan models.TestMockMapping, 16)
				mgr := preFirstReqManager(out, maps)
				mgr.SetWindowsOpenLate()

				base := time.Now().Add(-500 * time.Millisecond)
				at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

				// w1 yields at 50 and resolves [0, 100] while w2 [60, ...] is open.
				w1 := mgr.OpenWindow(at(0), nil)
				w1.Yield(at(50))
				w2 := mgr.OpenWindow(at(60), nil)
				w1.Keep()
				mgr.ResolveKept(w1, at(0), at(100), "yielded-1", true)
				w1.Close()

				// Late mock at 70 arrives while w2 is still open and firstReqSeen is false.
				m := httpMockAt(at(70))
				mgr.AddMock(m)
				waitOutQueue(t, mgr)

				if openKept {
					w2.Keep()
					mgr.ResolveKept(w2, at(60), at(120), "claimer-2", true)
					w2.Close()
					got := allMapped(maps)
					if got["yielded-1"][m.Name] {
						t.Fatalf("yielded-1 should not steal mock %q claimed by open w2: %v", m.Name, got)
					}
					if !got["claimer-2"][m.Name] {
						t.Fatalf("claimer-2 did not claim mock %q: %v", m.Name, got)
					}
				} else {
					// w2 closes without keeping -> FlushOwnedWindows hands m back to yielded-1.
					w2.Close()
					mgr.FlushOwnedWindows()
					got := allMapped(maps)
					if !got["yielded-1"][m.Name] {
						t.Fatalf("yielded-1 did not reclaim mock %q after unkept w2 closed: %v", m.Name, got)
					}
				}
			})
		}
	})

	t.Run("mapping_false_and_classic_mode_guardrails", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 16)
		maps := make(chan models.TestMockMapping, 16)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-300 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

		// Resolved with mapping=false -> must not emit a mapping.
		w := mgr.OpenWindow(at(10), nil)
		w.Keep()
		mgr.ResolveKept(w, at(10), at(30), "no-map-test", false)
		w.Close()

		m := httpMockAt(at(20))
		mgr.AddMock(m)
		waitOutQueue(t, mgr)
		if got := allMapped(maps); len(got) != 0 {
			t.Fatalf("expected 0 mappings when owner resolved with mapping=false, got %v", got)
		}

		// Classic mode (without SetWindowsOpenLate) must not rename or map
		// a late pre-firstReqSeen mock even when a kept window covers it.
		outClassic := make(chan *models.Mock, 16)
		mapsClassic := make(chan models.TestMockMapping, 16)
		mgrClassic := preFirstReqManager(outClassic, mapsClassic)

		wc := mgrClassic.OpenWindow(at(10), nil)
		wc.Keep()
		mgrClassic.ResolveKept(wc, at(10), at(30), "classic-test", true)
		wc.Close()

		mc := httpMockAt(at(20))
		origName := mc.Name
		mgrClassic.AddMock(mc)
		waitOutQueue(t, mgrClassic)
		if mc.Name != origName {
			t.Fatalf("classic mode without SetWindowsOpenLate renamed late mock from %q to %q", origName, mc.Name)
		}
		if got := allMapped(mapsClassic); len(got) != 0 {
			t.Fatalf("classic mode without SetWindowsOpenLate emitted mapping %v", got)
		}
	})

	t.Run("overlapping_without_yield_open_window_defers_closed_owner", func(t *testing.T) {
		t.Parallel()
		newMock := func(reqAt, resAt time.Time) *models.Mock {
			mk := httpMockAt(reqAt)
			mk.Spec.ResTimestampMock = resAt
			return mk
		}

		// Order 1: A [0..100] closes first while B [50..150] is open (no Yield).
		// Both an in-A response (res=90) and a past-A response (res=110) must
		// stay deferred while B covers req=70; B kept takes both.
		t.Run("two_overlapping_A_closes_first_B_kept", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wA.Keep()
			wB := mgr.OpenWindow(at(50), nil)
			wB.Keep()

			mgr.ResolveKept(wA, at(0), at(100), "test-A", true)
			wA.Close()

			mEarlyRes := newMock(at(70), at(90))
			mLateRes := newMock(at(75), at(110))
			mgr.AddMock(mEarlyRes)
			mgr.AddMock(mLateRes)
			waitOutQueue(t, mgr)

			mgr.ResolveKept(wB, at(50), at(150), "test-B", true)
			wB.Close()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if len(got["test-A"]) != 0 {
				t.Fatalf("closed test-A stole mocks while test-B was open: %v", got)
			}
			if !got["test-B"][mEarlyRes.Name] || !got["test-B"][mLateRes.Name] {
				t.Fatalf("open test-B missing mocks (%q, %q): %v", mEarlyRes.Name, mLateRes.Name, got)
			}
		})

		t.Run("two_overlapping_A_closes_first_B_unkept_returns_to_A", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wA.Keep()
			wB := mgr.OpenWindow(at(50), nil)

			mgr.ResolveKept(wA, at(0), at(100), "test-A", true)
			wA.Close()

			m := newMock(at(70), at(110))
			mgr.AddMock(m)
			waitOutQueue(t, mgr)

			wB.Close()
			mgr.FlushOwnedWindows()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if !got["test-A"][m.Name] {
				t.Fatalf("expected mock %q returned to test-A after test-B closed unkept: %v", m.Name, got)
			}
		})

		// Order 2 (reverse closing order): B [50..100] closes first while
		// earlier-started A [0..150] is still open (no Yield).
		t.Run("two_overlapping_B_closes_first_A_kept", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wA.Keep()
			wB := mgr.OpenWindow(at(50), nil)
			wB.Keep()

			mgr.ResolveKept(wB, at(50), at(100), "test-B", true)
			wB.Close()

			m := newMock(at(70), at(110))
			mgr.AddMock(m)
			waitOutQueue(t, mgr)

			mgr.ResolveKept(wA, at(0), at(150), "test-A", true)
			wA.Close()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if len(got["test-B"]) != 0 {
				t.Fatalf("closed test-B stole mock %q while test-A was still open: %v", m.Name, got)
			}
			if !got["test-A"][m.Name] {
				t.Fatalf("open test-A missing mock %q: %v", m.Name, got)
			}
		})

		t.Run("two_overlapping_B_closes_first_A_unkept_returns_to_B", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wB := mgr.OpenWindow(at(50), nil)
			wB.Keep()

			mgr.ResolveKept(wB, at(50), at(100), "test-B", true)
			wB.Close()

			m := newMock(at(70), at(110))
			mgr.AddMock(m)
			waitOutQueue(t, mgr)

			wA.Close()
			mgr.FlushOwnedWindows()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if !got["test-B"][m.Name] {
				t.Fatalf("expected mock %q returned to test-B after test-A closed unkept: %v", m.Name, got)
			}
		})

		// Three overlapping open tests (no Yield): A [0..100], B [20..120], C [40..160].
		t.Run("three_overlapping_A_closed_B_unkept_C_kept", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wA.Keep()
			wB := mgr.OpenWindow(at(20), nil)
			wC := mgr.OpenWindow(at(40), nil)
			wC.Keep()

			mgr.ResolveKept(wA, at(0), at(100), "test-A", true)
			wA.Close()

			m := newMock(at(60), at(115))
			mgr.AddMock(m)
			waitOutQueue(t, mgr)

			// B closes unkept while C is still open -> A must NOT reclaim yet.
			wB.Close()
			mgr.FlushOwnedWindows()
			waitOutQueue(t, mgr)
			if premature := allMapped(maps); len(premature) != 0 {
				t.Fatalf("test-A reclaimed mock %q while test-C was still open: %v", m.Name, premature)
			}

			// C resolves kept -> C gets m.
			mgr.ResolveKept(wC, at(40), at(160), "test-C", true)
			wC.Close()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if len(got["test-A"]) != 0 {
				t.Fatalf("test-A wrongly mapped %q: %v", m.Name, got)
			}
			if !got["test-C"][m.Name] {
				t.Fatalf("test-C missing mock %q: %v", m.Name, got)
			}
		})

		t.Run("three_overlapping_all_open_unkept_returns_to_A", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wA.Keep()
			wB := mgr.OpenWindow(at(20), nil)
			wC := mgr.OpenWindow(at(40), nil)

			mgr.ResolveKept(wA, at(0), at(100), "test-A", true)
			wA.Close()

			m := newMock(at(60), at(115))
			mgr.AddMock(m)
			waitOutQueue(t, mgr)

			wB.Close()
			mgr.FlushOwnedWindows()
			if premature := allMapped(maps); len(premature) != 0 {
				t.Fatalf("test-A reclaimed mock %q while test-C was still open: %v", m.Name, premature)
			}

			wC.Close()
			mgr.FlushOwnedWindows()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if !got["test-A"][m.Name] {
				t.Fatalf("test-A did not reclaim mock %q once all open windows closed: %v", m.Name, got)
			}
		})

		t.Run("three_overlapping_B_resolves_kept_while_C_open", func(t *testing.T) {
			t.Parallel()
			out := make(chan *models.Mock, 16)
			maps := make(chan models.TestMockMapping, 16)
			mgr := preFirstReqManager(out, maps)
			mgr.SetWindowsOpenLate()

			base := time.Now().Add(-400 * time.Millisecond)
			at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

			wA := mgr.OpenWindow(at(0), nil)
			wA.Keep()
			wB := mgr.OpenWindow(at(20), nil)
			wB.Keep()
			wC := mgr.OpenWindow(at(40), nil)
			wC.Keep()

			mgr.ResolveKept(wA, at(0), at(100), "test-A", true)
			wA.Close()

			m := newMock(at(60), at(90))
			mgr.AddMock(m)
			waitOutQueue(t, mgr)

			mgr.ResolveKept(wB, at(20), at(120), "test-B", true)
			wB.Close()
			mgr.ResolveKept(wC, at(40), at(160), "test-C", true)
			wC.Close()
			waitOutQueue(t, mgr)

			got := allMapped(maps)
			if len(got["test-A"]) != 0 {
				t.Fatalf("closed test-A stole mock %q: %v", m.Name, got)
			}
			if !got["test-B"][m.Name] {
				t.Fatalf("first resolving open test-B missing mock %q: %v", m.Name, got)
			}
			if got["test-C"][m.Name] {
				t.Fatalf("test-C duplicated mock %q already claimed by test-B: %v", m.Name, got)
			}
		})

		t.Run("dropped_send_revokes_owner_that_took_call", func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name     string
				three    bool
				keepB    bool
				keepC    bool
				wantRevA bool
				wantRevB bool
				wantRevC bool
			}{
				{name: "two_B_kept_revokes_B", keepB: true, wantRevA: false, wantRevB: true},
				{name: "two_B_unkept_revokes_A", keepB: false, wantRevA: true, wantRevB: false},
				{name: "three_B_unkept_C_kept_revokes_C", three: true, keepB: false, keepC: true, wantRevA: false, wantRevB: false, wantRevC: true},
				{name: "three_all_open_unkept_revokes_A", three: true, keepB: false, keepC: false, wantRevA: true, wantRevB: false, wantRevC: false},
			} {
				tc := tc
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					out := make(chan *models.Mock) // stalled: forces budget drop
					maps := make(chan models.TestMockMapping, 16)
					mgr := preFirstReqManager(out, maps)
					mgr.SetWindowsOpenLate()
					stalledOutClock(mgr)

					base := time.Now().Add(-400 * time.Millisecond)
					at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

					wA := mgr.OpenWindow(at(0), nil)
					wA.Keep()
					wB := mgr.OpenWindow(at(20), nil)
					var wC *Window
					if tc.three {
						wC = mgr.OpenWindow(at(40), nil)
					}

					mgr.ResolveKept(wA, at(0), at(100), "test-A", true)
					wA.Close()

					mgr.AddMock(newMock(at(60), at(90)))
					waitOutQueue(t, mgr)

					if tc.keepB {
						wB.Keep()
						mgr.ResolveKept(wB, at(20), at(120), "test-B", true)
						wB.Close()
					} else {
						wB.Close()
						mgr.FlushOwnedWindows()
					}
					if wC != nil {
						if tc.keepC {
							wC.Keep()
							mgr.ResolveKept(wC, at(40), at(160), "test-C", true)
							wC.Close()
						} else {
							wC.Close()
							mgr.FlushOwnedWindows()
						}
					}
					waitOutQueue(t, mgr)

					if got := mgr.WasMockDroppedForTC("test-A"); got != tc.wantRevA {
						t.Fatalf("WasMockDroppedForTC(test-A) = %v, want %v", got, tc.wantRevA)
					}
					if got := mgr.WasMockDroppedForTC("test-B"); got != tc.wantRevB {
						t.Fatalf("WasMockDroppedForTC(test-B) = %v, want %v", got, tc.wantRevB)
					}
					if wC != nil {
						if got := mgr.WasMockDroppedForTC("test-C"); got != tc.wantRevC {
							t.Fatalf("WasMockDroppedForTC(test-C) = %v, want %v", got, tc.wantRevC)
						}
					}
				})
			}
		})
	})

	t.Run("call_after_test_end_never_gets_test", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 32)
		maps := make(chan models.TestMockMapping, 32)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-500 * time.Millisecond)
		at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
		start, end := at(100), at(130)

		w := mgr.OpenWindow(start, nil)
		w.Keep()
		mgr.ResolveKept(w, start, end, "test-bounded", true)
		w.Close()

		// Calls strictly before start or strictly after end must NEVER attach to test-bounded.
		mBefore := httpMockAt(start.Add(-time.Nanosecond))
		mAfter1ns := httpMockAt(end.Add(time.Nanosecond))
		mAfter5ms := httpMockAt(end.Add(5 * time.Millisecond))
		// Exact end boundary is inclusive (matching ResolveRange !mockTime.After(end)).
		mAtEnd := httpMockAt(end)

		mgr.AddMock(mBefore)
		mgr.AddMock(mAfter1ns)
		mgr.AddMock(mAfter5ms)
		mgr.AddMock(mAtEnd)
		waitOutQueue(t, mgr)

		got := allMapped(maps)
		if got["test-bounded"][mBefore.Name] {
			t.Fatalf("mock strictly before start mapped to test-bounded: %v", got)
		}
		if got["test-bounded"][mAfter1ns.Name] {
			t.Fatalf("mock 1ns after end mapped to test-bounded: %v", got)
		}
		if got["test-bounded"][mAfter5ms.Name] {
			t.Fatalf("mock 5ms after end mapped to test-bounded: %v", got)
		}
		if len(got["test-bounded"]) != 1 || !got["test-bounded"][mAtEnd.Name] {
			t.Fatalf("expected only exact-end mock %q mapped to test-bounded, got %v", mAtEnd.Name, got)
		}
	})

	t.Run("concurrent_addmock_and_resolve_race", func(t *testing.T) {
		t.Parallel()
		out := make(chan *models.Mock, 256)
		maps := make(chan models.TestMockMapping, 256)
		mgr := preFirstReqManager(out, maps)
		mgr.SetWindowsOpenLate()

		base := time.Now().Add(-1 * time.Second)
		const n = 24
		done := make(chan struct{}, 2)
		want := make([]*models.Mock, n)
		for i := 0; i < n; i++ {
			want[i] = httpMockAt(base.Add(time.Duration(i*10+5) * time.Millisecond))
		}
		// Concurrent ingress resolves and egress AddMocks under -race.
		go func() {
			for i := 0; i < n; i++ {
				s := base.Add(time.Duration(i*10) * time.Millisecond)
				e := base.Add(time.Duration(i*10+8) * time.Millisecond)
				w := mgr.OpenWindow(s, nil)
				w.Keep()
				mgr.ResolveKept(w, s, e, "conc-"+string(rune('A'+i)), true)
				w.Close()
			}
			done <- struct{}{}
		}()
		go func() {
			for i := 0; i < n; i++ {
				mgr.AddMock(want[i])
			}
			done <- struct{}{}
		}()
		<-done
		<-done
		waitOutQueue(t, mgr)

		got := allMapped(maps)
		if len(got) != n {
			t.Fatalf("concurrent race mapped %d of %d tests: %v", len(got), n, got)
		}
		for i := 0; i < n; i++ {
			tn := "conc-" + string(rune('A'+i))
			if len(got[tn]) != 1 || !got[tn][want[i].Name] {
				t.Fatalf("test %s mapped %v, want only %q", tn, got[tn], want[i].Name)
			}
		}
	})
}
