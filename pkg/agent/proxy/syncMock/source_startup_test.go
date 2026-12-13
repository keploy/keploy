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
	m.SetFirstRequestSignaledFrom("A")
	for i := 0; i < models.StartupMockTestCaseWindow; i++ {
		at := now.Add(-time.Second + time.Duration(i)*time.Millisecond)
		m.ResolveRange(at, at, fmt.Sprintf("a-%d", i), true, false)
	}
	return m, out, now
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
	m.SetFirstRequestSignaledFrom("B")
	b := podMockAt("B", now)
	m.AddMock(b)
	if handedOnNow(out) != nil || bufferedCount(m) != 1 {
		t.Fatal("pod B's mock after its own request was not buffered for its test case")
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
		{"SetFirstRequestSignaledFrom empty", func(m *SyncMockManager) { m.SetFirstRequestSignaledFrom("") }},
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
	run := func(perPod bool) []outcome {
		out := make(chan *models.Mock, 16)
		m := New(nil)
		m.SetOutputChannel(out)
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
			m.SetFirstRequestSignaledFrom("A")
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
}

func TestABootingPodsMockIsNotTakenByAnotherPodsWindow(t *testing.T) {
	m, out, now := podsPastWindow(t)
	mappings := make(chan models.TestMockMapping, 16)
	m.SetMappingChannel(context.Background(), mappings)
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
	for {
		select {
		case mp := <-mappings:
			if len(mp.MockIDs) != 0 {
				t.Fatalf("pod A's test case %s maps pod B's boot mock: %v", mp.TestName, mp.MockIDs)
			}
		default:
			return
		}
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
	m.SetFirstRequestSignaledFrom("B")
	b := podMockAt("B", now)
	m.AddMock(b)
	if handedOnNow(out) != nil || !b.TestModeInfo.IsStartup {
		t.Fatal("pod B's mock after its request was not buffered tagged start-up by its own destination's window")
	}
}

func TestStartRecordSessionAndForgetSourceMakeAPodBootAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*SyncMockManager)
	}{
		{"StartRecordSession", func(m *SyncMockManager) {
			m.SetFirstRequestSignaled()
			m.StartRecordSession()
			m.SetFirstRequestSignaledFrom("A")
		}},
		{"ForgetSource", func(m *SyncMockManager) { m.ForgetSource("B") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, out, now := podsPastWindow(t)
			m.SetFirstRequestSignaledFrom("B")
			tc.reset(m)
			m.AddMock(podMockAt("B", now))
			if handedOnNow(out) == nil {
				t.Fatal("pod B's mock was not sent at once as a booting pod's")
			}
		})
	}
}

func TestPerPodStartUpUnderConcurrentSignals(t *testing.T) {
	const n = 200
	m, out, now := podsPastWindowWith(t, n, nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			if d := m.AddMock(podMockAt("B", now)); d != MockTaken {
				t.Errorf("mock %d dropped: %s", i, d)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n/10; i++ {
			m.SetFirstRequestSignaledFrom("B")
			m.ForgetSource("B")
		}
	}()
	wg.Wait()
	sent := len(out)
	if got := sent + bufferedCount(m); got != n {
		t.Fatalf("%d mocks sent or buffered, want %d", got, n)
	}
}
