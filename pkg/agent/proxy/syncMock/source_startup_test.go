package manager

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func podOf(mk *models.Mock) string { return mk.Spec.Metadata["pod"] }

// podMockAt is a per-test HTTP mock requested at at from pod ("" for an unknown one).
func podMockAt(pod string, at time.Time) *models.Mock {
	mk := startupHTTPMock(at)
	if pod != "" {
		mk.Spec.Metadata = map[string]string{"pod": pod}
	}
	return mk
}

// podHandshakeAt is pod's session-lifetime mock (a Mongo handshake) requested at at.
func podHandshakeAt(t *testing.T, pod string, at time.Time) *models.Mock {
	t.Helper()
	mk := &models.Mock{Kind: models.Mongo, Spec: models.MockSpec{
		Metadata:         map[string]string{"type": "config", "pod": pod},
		ReqTimestampMock: at,
		ResTimestampMock: at.Add(time.Millisecond),
	}}
	mk.DeriveLifetime()
	if !ownedByNoWindow(mk) {
		t.Fatalf("fixture: the handshake is a %v mock a window owns", mk.TestModeInfo.Lifetime)
	}
	return mk
}

// podsPastWindow is a manager of pods whose pod A signalled its request and resolved a full start-up window.
func podsPastWindow(t *testing.T) (*SyncMockManager, chan *models.Mock, time.Time) {
	t.Helper()
	return podsPastWindowWith(t, 16, nil)
}

func podsPastWindowWith(t *testing.T, room int, set func(*SyncMockManager)) (*SyncMockManager, chan *models.Mock, time.Time) {
	t.Helper()
	out := make(chan *models.Mock, room)
	m := New(nil)
	m.SetOutputChannel(out)
	m.SetSourceOf(podOf)
	if set != nil {
		set(m)
	}
	now := time.Now()
	m.SetFirstRequestSignaledFrom("A", now.Add(-2*time.Second))
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		at := now.Add(-time.Second + time.Duration(i)*time.Millisecond)
		m.ResolveRange(at, at, fmt.Sprintf("a-%d", i), true, true)
	}
	drainOut(out)
	return m, out, now
}

// lateWithMappings is podsPastWindow for a manager whose windows open late, with its mapping stream.
func lateWithMappings(t *testing.T) (*SyncMockManager, chan *models.Mock, chan models.TestMockMapping, time.Time) {
	t.Helper()
	mappings := make(chan models.TestMockMapping, 64)
	m, out, now := podsPastWindowWith(t, 16, func(m *SyncMockManager) {
		m.SetWindowsOpenLate()
		m.SetMappingChannel(context.Background(), mappings)
	})
	mappedNow(mappings)
	return m, out, mappings, now
}

func withMappings(t *testing.T) (*SyncMockManager, chan *models.Mock, chan models.TestMockMapping, time.Time) {
	t.Helper()
	mappings := make(chan models.TestMockMapping, 64)
	m, out, now := podsPastWindowWith(t, 16, func(m *SyncMockManager) {
		m.SetMappingChannel(context.Background(), mappings)
	})
	mappedNow(mappings)
	return m, out, mappings, now
}

// mappedNow counts the mock IDs each test case's mappings handed on so far list.
func mappedNow(ch chan models.TestMockMapping) map[string]int {
	got := map[string]int{}
	for {
		select {
		case mp := <-ch:
			got[mp.TestName] += len(mp.MockIDs)
		default:
			return got
		}
	}
}

// lateBootOfB is lateWithMappings' manager in which pod B opened a connection (handshake) and ran a boot query on it.
func lateBootOfB(t *testing.T, readThrough bool, set func(*SyncMockManager)) (*SyncMockManager, chan *models.Mock, time.Time, map[*models.Mock]string) {
	t.Helper()
	var through time.Time
	m, out, now := podsPastWindowWith(t, 16, func(m *SyncMockManager) {
		m.SetWindowsOpenLate()
		if set != nil {
			set(m)
		}
		if readThrough {
			m.SetSourcesReadThrough(func(at time.Time) bool { return !at.After(through) })
		}
	})
	through = now
	hs := podHandshakeAt(t, "B", now.Add(-400*time.Millisecond))
	boot := podMockAt("B", now.Add(-300*time.Millisecond))
	m.AddMock(hs)
	m.AddMock(boot)
	return m, out, now, map[*models.Mock]string{hs: "handshake", boot: "bootQuery"}
}

// deliveredAs names, in order, the mocks of names handed on so far.
func deliveredAs(out chan *models.Mock, names map[*models.Mock]string) []string {
	var got []string
	for len(out) > 0 {
		if n, ok := names[<-out]; ok {
			got = append(got, n)
		}
	}
	return got
}

func drainOut(out chan *models.Mock) {
	for len(out) > 0 {
		<-out
	}
}

func handedOnNow(out chan *models.Mock) *models.Mock {
	select {
	case got := <-out:
		return got
	default:
		return nil
	}
}

func bufferedCount(m *SyncMockManager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.buffer)
}

func undecidedCount(m *SyncMockManager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.undecided)
}

func TestABootingPodsMockGoesOutAtOnceTaggedStartUpWhileAStartedPodsIsBuffered(t *testing.T) {
	m, out, now := podsPastWindow(t)
	b := podMockAt("B", now)
	if d := m.AddMock(b); d != MockTaken {
		t.Fatalf("pod B's boot mock was dropped: %s", d)
	}
	if got := handedOnNow(out); got != b {
		t.Fatalf("pod B's boot mock, with no request of its own, was not sent at once (buffered %d)", bufferedCount(m))
	}
	if !b.TestModeInfo.IsStartup {
		t.Fatal("pod B's boot mock is not tagged start-up")
	}
	a := podMockAt("A", now)
	if d := m.AddMock(a); d != MockTaken {
		t.Fatalf("pod A's mock was dropped: %s", d)
	}
	if got := handedOnNow(out); got != nil {
		t.Fatal("pod A's mock, past its first request and start-up window, was sent at once, not buffered")
	}
	if a.TestModeInfo.IsStartup {
		t.Fatal("pod A's mock past the start-up window is tagged start-up")
	}
	if n := bufferedCount(m); n != 1 {
		t.Fatalf("%d mocks buffered, want pod A's alone", n)
	}
}

func TestAPodsMockIsBufferedOnceItsOwnRequestIsSignalled(t *testing.T) {
	m, out, now := podsPastWindow(t)
	m.AddMock(podMockAt("B", now))
	if handedOnNow(out) == nil {
		t.Fatal("setup: pod B's boot mock was not sent at once")
	}
	m.SetFirstRequestSignaledFrom("B", now)
	b := podMockAt("B", now)
	m.AddMock(b)
	if handedOnNow(out) != nil || bufferedCount(m) != 1 {
		t.Fatal("pod B's mock requested at its own first request was not buffered for its test case")
	}
	if b.TestModeInfo.IsStartup {
		t.Fatal("pod B's mock after its own request is tagged start-up past the window")
	}
}

func TestAMockOfAnUnknownPodIsTakenAsBefore(t *testing.T) {
	m, out, now := podsPastWindow(t)
	mk := podMockAt("", now)
	m.AddMock(mk)
	if handedOnNow(out) != nil || bufferedCount(m) != 1 || mk.TestModeInfo.IsStartup {
		t.Fatal("a mock whose pod is unknown was not buffered untagged, as without per-pod start-up")
	}
}

func TestARequestSignalledWithNoPodEndsPerPodStartUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal func(*SyncMockManager)
	}{
		{"SetFirstRequestSignaled", func(m *SyncMockManager) { m.SetFirstRequestSignaled() }},
		{"SetFirstRequestSignaledFrom empty", func(m *SyncMockManager) { m.SetFirstRequestSignaledFrom("", time.Now()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, out, now := podsPastWindow(t)
			tc.signal(m)
			b := podMockAt("B", now)
			m.AddMock(b)
			if handedOnNow(out) != nil || bufferedCount(m) != 1 || b.TestModeInfo.IsStartup {
				t.Fatal("after a request of an unknown pod, pod B's mock was not taken as before (buffered, untagged)")
			}
		})
	}
}

// outcome is what AddMock did with a mock: sent at once, tagged start-up, and the buffer's length after.
type outcome struct {
	sent, startup bool
	buffered      int
}

func TestOnePodWithAPodNamerTakesMocksAsAManagerWithout(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%v", late), func(t *testing.T) {
			run := func(perPod bool) []outcome {
				out := make(chan *models.Mock, 16)
				m := New(nil)
				m.SetOutputChannel(out)
				if late {
					m.SetWindowsOpenLate()
				}
				if perPod {
					m.SetSourceOf(podOf)
				}
				now := time.Now()
				var got []outcome
				add := func(at time.Time) {
					drainOut(out)
					mk := podMockAt("A", at)
					m.AddMock(mk)
					got = append(got, outcome{sent: handedOnNow(out) != nil, startup: mk.TestModeInfo.IsStartup, buffered: bufferedCount(m)})
				}
				add(now.Add(-2 * time.Second))
				if perPod {
					m.SetFirstRequestSignaledFrom("A", now.Add(-1600*time.Millisecond))
				} else {
					m.SetFirstRequestSignaled()
				}
				add(now.Add(-1500 * time.Millisecond))
				for i := 0; i < models.StartupMockTestCaseWindow; i++ {
					at := now.Add(-time.Second + time.Duration(i)*time.Millisecond)
					m.ResolveRange(at, at, fmt.Sprintf("a-%d", i), true, false)
				}
				add(now)
				return got
			}
			without, with := run(false), run(true)
			if fmt.Sprint(without) != fmt.Sprint(with) {
				t.Fatalf("one pod with a pod namer took its mocks as %v, without as %v", with, without)
			}
			if !without[0].sent || without[1].sent || without[2].sent {
				t.Fatalf("unexpected baseline %v: the boot mock goes out at once, later ones are buffered", without)
			}
		})
	}
}

func TestABootingPodsMockIsNotTakenByAnotherPodsWindow(t *testing.T) {
	m, out, mappings, now := withMappings(t)
	start := now.Add(100 * time.Millisecond)
	b := podMockAt("B", start.Add(10*time.Millisecond))
	m.AddMock(b)
	m.ResolveRange(start, start.Add(50*time.Millisecond), "a-in-flight", true, true)
	switch got := handedOnNow(out); {
	case got == nil:
		t.Fatalf("pod B's boot mock was not sent at all (buffered %d)", bufferedCount(m))
	case got != b:
		t.Fatalf("handed on %s, not pod B's boot mock", got.Name)
	case got.Name != "mocks":
		t.Fatalf("pod B's boot mock was taken by pod A's window as its test's (renamed %s)", got.Name)
	}
	if n := mappedNow(mappings)["a-in-flight"]; n != 0 {
		t.Fatalf("pod A's test case maps %d mocks, pod B's boot mock among them", n)
	}
}

func TestPerPodStartUpWithAPodPerDestinationKeepsThePodsWindowTag(t *testing.T) {
	m, out, now := podsPastWindowWith(t, 16, func(m *SyncMockManager) {
		m.SetDestinationOf(podOf, func() string { return "A" })
	})
	m.AddMock(podMockAt("B", now))
	if handedOnNow(out) == nil {
		t.Fatal("pod B's boot mock was not sent at once")
	}
	m.SetFirstRequestSignaledFrom("B", now)
	b := podMockAt("B", now)
	m.AddMock(b)
	if handedOnNow(out) != nil || !b.TestModeInfo.IsStartup {
		t.Fatal("pod B's mock after its request was not buffered tagged start-up by its own destination's window")
	}
}

func TestStartRecordSessionAndForgetSourceMakeAPodBootAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*SyncMockManager, time.Time)
	}{
		{"StartRecordSession", func(m *SyncMockManager, now time.Time) {
			m.SetFirstRequestSignaled()
			m.StartRecordSession()
			m.SetFirstRequestSignaledFrom("A", now)
		}},
		{"ForgetSource", func(m *SyncMockManager, _ time.Time) { m.ForgetSource("B") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, out, now := podsPastWindow(t)
			m.SetFirstRequestSignaledFrom("B", now.Add(-time.Second))
			tc.reset(m, now)
			m.AddMock(podMockAt("B", now))
			if handedOnNow(out) == nil {
				t.Fatal("pod B's mock was not sent at once as a booting pod's")
			}
		})
	}
}

// A boot mock its parser hands over after its pod's first request was signalled is a boot one by its request time.
func TestABootMockHandedOverAfterItsPodsSignalIsStartUpNotAnotherPodsTestsMock(t *testing.T) {
	m, out, mappings, now := withMappings(t)
	w0 := now.Add(-500 * time.Millisecond)
	m.ResolveRange(w0, w0.Add(100*time.Millisecond), "a-holds", true, true)
	m.SetFirstRequestSignaledFrom("B", now)
	boot := podMockAt("B", w0.Add(50*time.Millisecond))
	m.AddMock(boot)
	got := handedOnNow(out)
	m.FlushOwnedWindows()
	if n := mappedNow(mappings)["a-holds"]; n != 0 {
		t.Fatalf("pod B's boot mock, handed over after B's first request, was mapped to pod A's test case (%d)", n)
	}
	if got != boot || !boot.TestModeInfo.IsStartup {
		t.Fatalf("pod B's boot mock was not sent at once tagged start-up (sent %v, start-up %v)", got == boot, boot.TestModeInfo.IsStartup)
	}
}

func TestABootMockHandedOverAfterItsPodsSignalIsNotLostToTheStaleCutoff(t *testing.T) {
	m, out, now := podsPastWindow(t)
	m.SetFirstRequestSignaledFrom("B", now)
	boot := podMockAt("B", now.Add(-20*time.Second))
	m.AddMock(boot)
	got := handedOnNow(out)
	m.ResolveRange(now, now.Add(10*time.Millisecond), "b-1", true, false)
	if n := m.cutDrops.Load(); n != 0 {
		t.Fatalf("pod B's boot mock was dropped by the stale cutoff (%d)", n)
	}
	if got != boot || !boot.TestModeInfo.IsStartup {
		t.Fatal("pod B's boot mock was not sent at once tagged start-up")
	}
}

// In a manager whose windows open late, a pod's first request's call can come before that request is signalled.
func TestALateWindowPodsFirstRequestMockBeforeItsSignalIsMappedToItsTestCase(t *testing.T) {
	m, out, mappings, now := lateWithMappings(t)
	start := now.Add(100 * time.Millisecond)
	b := podMockAt("B", start.Add(10*time.Millisecond))
	m.AddMock(b)
	if handedOnNow(out) != nil {
		t.Fatal("pod B's call, which may be its first request's, was sent at once with no owner")
	}
	m.SetFirstRequestSignaledFrom("B", start)
	m.ResolveRange(start, start.Add(50*time.Millisecond), "b-1", true, true)
	if n := mappedNow(mappings)["b-1"]; n != 1 {
		t.Fatalf("pod B's first test case maps %d mocks, want its call", n)
	}
	if b.TestModeInfo.IsStartup {
		t.Fatal("pod B's first request's call is tagged start-up past the window")
	}
}

func TestALateWindowPodsHandshakeBeforeItsFirstRequestGoesOutBeforeThatRequestsCall(t *testing.T) {
	m, out, _, now := lateWithMappings(t)
	start := now.Add(100 * time.Millisecond)
	hs := podHandshakeAt(t, "B", start.Add(-50*time.Millisecond))
	op := podMockAt("B", start.Add(10*time.Millisecond))
	m.AddMock(hs)
	m.AddMock(op)
	m.SetFirstRequestSignaledFrom("B", start)
	m.ResolveRange(start, start.Add(50*time.Millisecond), "b-1", true, true)
	m.clock = func() time.Time { return now.Add(StaleHorizon + time.Second) }
	m.FlushOwnedWindows()
	var got []string
	for len(out) > 0 {
		switch <-out {
		case hs:
			got = append(got, "handshake")
		case op:
			got = append(got, "op")
		}
	}
	if fmt.Sprint(got) != "[handshake op]" {
		t.Fatalf("pod B's mocks went out as %v, want its handshake before its first request's op", got)
	}
}

func TestAHeldBootQueryGoesOutAfterItsConnectionsBufferedHandshake(t *testing.T) {
	for _, tc := range []struct {
		name        string
		readThrough bool
		run         func(*SyncMockManager)
	}{
		{"tick with read-through", true, (*SyncMockManager).FlushOwnedWindows},
		{"EndRecording", false, (*SyncMockManager).EndRecording},
		{"CloseOutChan", false, (*SyncMockManager).CloseOutChan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, out, _, names := lateBootOfB(t, tc.readThrough, nil)
			tc.run(m)
			if got := deliveredAs(out, names); fmt.Sprint(got) != "[handshake bootQuery]" {
				t.Fatalf("pod B's mocks went out as %v, want its handshake before the boot query run on its connection", got)
			}
		})
	}
}

func TestAPerPodDestinationsHeldBootQueryGoesOutBetweenItsHandshakeAndFirstOp(t *testing.T) {
	m, out, now, names := lateBootOfB(t, true, func(m *SyncMockManager) {
		m.SetDestinationOf(podOf, func() string { return "A" })
	})
	m.FlushOwnedWindows()
	got := deliveredAs(out, names)
	start := now.Add(100 * time.Millisecond)
	op := podMockAt("B", start.Add(10*time.Millisecond))
	names[op] = "op"
	m.AddMock(op)
	m.SetFirstRequestSignaledFrom("B", start)
	m.ResolveRange(start, start.Add(50*time.Millisecond), "b-1", true, true)
	got = append(got, deliveredAs(out, names)...)
	if fmt.Sprint(got) != "[handshake bootQuery op]" {
		t.Fatalf("pod B's mocks went out as %v, want its handshake, its boot query, then its first request's op", got)
	}
}

func TestALateWindowBootMockIsHeldFromOtherPodsWindowsAndSentAtTheHorizon(t *testing.T) {
	m, out, mappings, now := lateWithMappings(t)
	boot := podMockAt("B", now.Add(10*time.Millisecond))
	m.AddMock(boot)
	m.ResolveRange(now, now.Add(50*time.Millisecond), "a-over", true, true)
	m.FlushOwnedWindows()
	if n := mappedNow(mappings)["a-over"]; n != 0 {
		t.Fatalf("pod A's window took pod B's held mock (%d)", n)
	}
	if handedOnNow(out) != nil || undecidedCount(m) != 1 {
		t.Fatal("pod B's mock was not held while B's first request may be unread")
	}
	if _, _, _, n := m.GetDropStats(); n != 1 {
		t.Fatalf("buffer size %d does not count the held mock", n)
	}
	m.clock = func() time.Time { return now.Add(StaleHorizon + time.Second) }
	m.FlushOwnedWindows()
	if got := handedOnNow(out); got != boot || !boot.TestModeInfo.IsStartup {
		t.Fatal("pod B's held mock, no request of B's having come by the horizon, was not sent tagged start-up")
	}
	if undecidedCount(m) != 0 {
		t.Fatal("the decided mock is still held")
	}
}

func TestALateWindowBootMockHandedOverAfterItsPodsSignalIsSentAtTheHorizon(t *testing.T) {
	m, out, mappings, now := lateWithMappings(t)
	w0 := now.Add(-500 * time.Millisecond)
	m.SetFirstRequestSignaledFrom("B", now)
	boot := podMockAt("B", w0.Add(50*time.Millisecond))
	m.AddMock(boot)
	m.ResolveRange(w0, w0.Add(100*time.Millisecond), "a-holds", true, true)
	m.clock = func() time.Time { return now.Add(StaleHorizon) }
	m.FlushOwnedWindows()
	if n := mappedNow(mappings)["a-holds"]; n != 0 {
		t.Fatalf("pod B's boot mock was mapped to pod A's test case (%d)", n)
	}
	if got := handedOnNow(out); got != boot || !boot.TestModeInfo.IsStartup {
		t.Fatal("pod B's boot mock, requested before B's first request, was not sent tagged start-up")
	}
}

func TestSetSourcesReadThroughDecidesAHeldBootMockBeforeTheHorizon(t *testing.T) {
	m, out, _, now := lateWithMappings(t)
	read := false
	m.SetSourcesReadThrough(func(at time.Time) bool { return read && !at.After(now.Add(time.Second)) })
	boot := podMockAt("B", now)
	m.AddMock(boot)
	m.FlushOwnedWindows()
	if handedOnNow(out) != nil {
		t.Fatal("the held mock was sent before every request begun by it was read")
	}
	read = true
	m.FlushOwnedWindows()
	if got := handedOnNow(out); got != boot || !boot.TestModeInfo.IsStartup {
		t.Fatal("the held mock was not sent tagged start-up once every request begun by it was read")
	}
}

func TestALateWindowSignalOfAnEarlierRequestReleasesItsHeldMock(t *testing.T) {
	m, out, mappings, now := lateWithMappings(t)
	f1, f2 := now.Add(100*time.Millisecond), now.Add(300*time.Millisecond)
	m.SetFirstRequestSignaledFrom("B", f2)
	b := podMockAt("B", f1.Add(10*time.Millisecond))
	m.AddMock(b)
	if handedOnNow(out) != nil || undecidedCount(m) != 1 {
		t.Fatal("pod B's call before its first signalled request was not held")
	}
	m.SetFirstRequestSignaledFrom("B", f1)
	m.ResolveRange(f1, f1.Add(50*time.Millisecond), "b-1", true, true)
	if n := mappedNow(mappings)["b-1"]; n != 1 {
		t.Fatalf("pod B's earlier request maps %d mocks, want its call", n)
	}
}

func TestALateWindowHeldMockGoesTheOldWayOnAnUnattributedSignal(t *testing.T) {
	m, out, _, now := lateWithMappings(t)
	m.AddMock(podMockAt("B", now))
	m.SetFirstRequestSignaled()
	if handedOnNow(out) != nil || undecidedCount(m) != 0 || bufferedCount(m) != 1 {
		t.Fatal("the held mock was not buffered as without per-pod start-up")
	}
}

func TestALateWindowHeldMockIsSentAtClose(t *testing.T) {
	m, out, _, now := lateWithMappings(t)
	boot := podMockAt("B", now)
	m.AddMock(boot)
	m.CloseOutChan()
	var got *models.Mock
	for len(out) > 0 {
		if mk := <-out; mk == boot {
			got = mk
		}
	}
	if got == nil || !boot.TestModeInfo.IsStartup {
		t.Fatal("the held mock was not sent tagged start-up before the output closed")
	}
}

func TestALateWindowManagerHoldsNoMorePastItsBound(t *testing.T) {
	old := maxUndecided
	maxUndecided = 1
	defer func() { maxUndecided = old }()
	m, out, _, now := lateWithMappings(t)
	m.AddMock(podMockAt("B", now))
	m.AddMock(podMockAt("B", now))
	if handedOnNow(out) != nil || undecidedCount(m) != 1 || bufferedCount(m) != 1 {
		t.Fatal("past the bound, pod B's mock did not go the old way")
	}
}

func TestPerPodStartUpUnderConcurrentSignals(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%v", late), func(t *testing.T) {
			const n = 200
			m, out, now := podsPastWindowWith(t, n, func(m *SyncMockManager) {
				if late {
					m.SetWindowsOpenLate()
				}
			})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				for i := 0; i < n; i++ {
					if d := m.AddMock(podMockAt("B", now.Add(time.Duration(i)*time.Millisecond))); d != MockTaken {
						t.Errorf("mock %d dropped: %s", i, d)
					}
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < n/10; i++ {
					m.SetFirstRequestSignaledFrom("B", now.Add(time.Duration(i*10)*time.Millisecond))
					m.ForgetSource("B")
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < n/10; i++ {
					m.FlushOwnedWindows()
				}
			}()
			wg.Wait()
			if got := len(out) + bufferedCount(m) + undecidedCount(m); got != n {
				t.Fatalf("%d mocks sent, buffered or held, want %d", got, n)
			}
		})
	}
}
