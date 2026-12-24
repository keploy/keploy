package manager

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// The count of requests not recorded under pressure keeps each connection's
// apart up to its bound, and past it counts a new connection's requests in the
// total and in Other, so a load that opens a connection per request cannot
// grow it for as long as a pause lasts; a session reports what it grew by.
func TestNotRecordedUnderPressureCountsByConnectionWithinItsBound(t *testing.T) {
	t.Parallel()
	m := New(zap.NewNop())
	before := m.NotRecordedUnderPressure()
	for i := 0; i < maxPressureSkipConns; i++ {
		m.NoteNotRecordedUnderPressure(fmt.Sprintf("c%d", i))
	}
	m.NoteNotRecordedUnderPressure("c0")
	m.NoteNotRecordedUnderPressure("past the bound")
	m.NoteNotRecordedUnderPressure("past the bound")

	got := m.NotRecordedUnderPressure().Since(before)
	if got.Total != maxPressureSkipConns+3 {
		t.Fatalf("total = %d, want %d", got.Total, maxPressureSkipConns+3)
	}
	if len(got.ByConn) != maxPressureSkipConns || got.ByConn["c0"] != 2 {
		t.Fatalf("kept %d connections apart, c0 has %d: want %d, and c0's two", len(got.ByConn), got.ByConn["c0"], maxPressureSkipConns)
	}
	if got.Other != 2 || got.Connections() != maxPressureSkipConns+1 {
		t.Fatalf("other = %d, connections = %d: want the two past the bound, on one more connection", got.Other, got.Connections())
	}

	mid := m.NotRecordedUnderPressure()
	m.NoteNotRecordedUnderPressure("c1")
	if d := m.NotRecordedUnderPressure().Since(mid); d.Total != 1 || !reflect.DeepEqual(d.ByConn, map[string]uint64{"c1": 1}) || d.Other != 0 {
		t.Fatalf("since the mid read: %+v, want c1's one", d)
	}
}

// Most names the connections with the most requests first, ties by name, and
// says "unnamed" for a connection its caller could not name.
func TestPressureSkipsMostNamesTheBusiestFirst(t *testing.T) {
	t.Parallel()
	p := PressureSkips{Total: 7, ByConn: map[string]uint64{"b": 2, "a": 2, "": 3}}
	if got, want := p.Most(2), []string{"unnamed (3)", "a (2)"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Most(2) = %q, want %q", got, want)
	}
	if got := (PressureSkips{}).Most(8); len(got) != 0 {
		t.Fatalf("Most of nothing = %q", got)
	}
}

// A nil manager counts nothing and reads nothing, and an empty connection name
// leaves the context as it is.
func TestNotRecordedUnderPressureNilSafe(t *testing.T) {
	t.Parallel()
	var m *SyncMockManager
	m.NoteNotRecordedUnderPressure("c")
	if got := m.NotRecordedUnderPressure(); got.Total != 0 || got.ByConn != nil {
		t.Fatalf("nil manager read %+v", got)
	}
	ctx := context.Background()
	if WithIngressConn(ctx, "") != ctx || IngressConn(ctx) != "" {
		t.Fatal("an empty name changed the context")
	}
	if got := IngressConn(WithIngressConn(ctx, "c -> a")); got != "c -> a" {
		t.Fatalf("IngressConn = %q", got)
	}
}

func TestSuppressedUnderPressureCounter(t *testing.T) {
	t.Parallel()
	var nilMgr *SyncMockManager
	nilMgr.NoteSuppressedUnderPressure()
	if got := nilMgr.SuppressedUnderPressure(); got != 0 {
		t.Fatalf("nil manager SuppressedUnderPressure = %d, want 0", got)
	}
	m := New(zap.NewNop())
	if got := m.SuppressedUnderPressure(); got != 0 {
		t.Fatalf("initial SuppressedUnderPressure = %d, want 0", got)
	}
	m.NoteSuppressedUnderPressure()
	m.NoteSuppressedUnderPressure()
	if got := m.SuppressedUnderPressure(); got != 2 {
		t.Fatalf("SuppressedUnderPressure = %d, want 2", got)
	}
	if got := m.NotRecordedUnderPressure().Total; got != 0 {
		t.Fatalf("NotRecordedUnderPressure = %d, want 0 (independent counter)", got)
	}
}

func TestNoteSuppressedUnderPressureForTC_AtomicSingleCount(t *testing.T) {
	t.Parallel()
	var nilMgr *SyncMockManager
	if nilMgr.NoteSuppressedUnderPressureForTC("tc-1") {
		t.Fatal("nil manager should return false")
	}

	m := New(zap.NewNop())
	// Empty name always counts.
	if !m.NoteSuppressedUnderPressureForTC("") {
		t.Fatal("first empty name should increment")
	}
	if !m.NoteSuppressedUnderPressureForTC("") {
		t.Fatal("second empty name should increment")
	}
	if got := m.SuppressedUnderPressure(); got != 2 {
		t.Fatalf("SuppressedUnderPressure after 2 empty names = %d, want 2", got)
	}

	// Same name claimed concurrently across goroutines counts exactly once.
	const workers = 16
	start := make(chan struct{})
	done := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			done <- m.NoteSuppressedUnderPressureForTC("cap:race-tc")
		}()
	}
	close(start)
	won := 0
	for i := 0; i < workers; i++ {
		if <-done {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("concurrent winners = %d, want 1", won)
	}
	if got := m.SuppressedUnderPressure(); got != 3 {
		t.Fatalf("SuppressedUnderPressure after concurrent race-tc = %d, want 3", got)
	}

	// A new output-channel epoch allows the same name to be counted again once.
	m.SetOutputChannel(make(chan *models.Mock, 1))
	if !m.NoteSuppressedUnderPressureForTC("cap:race-tc") {
		t.Fatal("expected claim to succeed in new recording epoch")
	}
	if m.NoteSuppressedUnderPressureForTC("cap:race-tc") {
		t.Fatal("expected duplicate claim in new epoch to be rejected")
	}
	if got := m.SuppressedUnderPressure(); got != 4 {
		t.Fatalf("SuppressedUnderPressure after new epoch = %d, want 4", got)
	}
}

func TestResolveKeptIfOpen_InvertedWindowPressureNoDoubleCount(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"resolve_before_stream", "stream_before_resolve"} {
		order := order
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			m := New(zap.NewNop())
			w := m.OpenWindow(time.Now(), nil)
			// Force window into givenUp with LostToMemoryPressure.
			m.mu.Lock()
			w.givenUp = true
			w.cause = LostToMemoryPressure
			m.mu.Unlock()

			const tcName = "cap:inverted-pressure-tc"
			// Inverted range: start > end triggers the inverted-window branch in resolveRangeWithOpts.
			now := time.Now()
			start := now.Add(time.Second)
			end := now

			if order == "resolve_before_stream" {
				if kept := m.ResolveKeptIfOpen(w, start, end, tcName, true); kept {
					t.Fatal("expected inverted given-up window to return false")
				}
				if m.NoteSuppressedUnderPressureForTC(tcName) {
					t.Fatal("stream backstop must not double-count after inverted ResolveKeptIfOpen")
				}
			} else {
				if !m.NoteSuppressedUnderPressureForTC(tcName) {
					t.Fatal("expected stream backstop to claim first")
				}
				if kept := m.ResolveKeptIfOpen(w, start, end, tcName, true); kept {
					t.Fatal("expected inverted given-up window to return false")
				}
			}
			if got := m.SuppressedUnderPressure(); got != 1 {
				t.Fatalf("%s: SuppressedUnderPressure = %d, want 1", order, got)
			}
		})
	}
}

func TestNoteSuppressedUnderPressureForTC_BoundedMapGrowth(t *testing.T) {
	t.Parallel()
	m := New(zap.NewNop())
	total := maxDroppedTCNames + 64
	for i := 0; i < total; i++ {
		name := "cap:bounded-" + time.Duration(i).String()
		if !m.NoteSuppressedUnderPressureForTC(name) {
			t.Fatalf("expected unique name %d to count", i)
		}
	}
	m.droppedMu.Lock()
	mapLen := len(m.pressureCountedTCNames)
	orderLen := len(m.pressureCountedTCOrder)
	m.droppedMu.Unlock()
	if mapLen > maxDroppedTCNames || orderLen > maxDroppedTCNames {
		t.Fatalf("pressureCountedTC map/order grew past bound: map=%d order=%d cap=%d", mapLen, orderLen, maxDroppedTCNames)
	}
}
