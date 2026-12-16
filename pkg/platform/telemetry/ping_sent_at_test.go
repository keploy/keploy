package telemetry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func resetPingGate(t *testing.T) {
	t.Helper()
	pingGateMu.Lock()
	origInterval := pingInterval
	origNow := nowFunc
	lastPingAt = time.Time{}
	pingGateMu.Unlock()
	t.Cleanup(func() {
		pingGateMu.Lock()
		pingInterval = origInterval
		nowFunc = origNow
		lastPingAt = time.Time{}
		pingGateMu.Unlock()
	})
}

func TestPingIsRateLimitedProcessWide(t *testing.T) {
	resetPingGate(t)

	base := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	if !allowPing(base) {
		t.Fatal("first Ping must be allowed")
	}
	if allowPing(base.Add(5 * time.Minute)) {
		t.Fatal("second Ping 5m later must be suppressed under 1h rate limit")
	}
	if allowPing(base.Add(59 * time.Minute)) {
		t.Fatal("Ping at 59m must still be suppressed")
	}
	if !allowPing(base.Add(time.Hour)) {
		t.Fatal("Ping at 1h must be allowed")
	}
}

func TestSendTelemetryIncludesUTCSentAtAndRateLimitsDuplicatePingLoops(t *testing.T) {
	resetPingGate(t)

	var (
		mu       sync.Mutex
		received []models.TeleEvent
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev models.TeleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode TeleEvent: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	fixed := time.Date(2026, 11, 28, 10, 15, 30, 0, time.FixedZone("IST", 5*3600+30*60))
	pingGateMu.Lock()
	nowFunc = func() time.Time { return fixed }
	pingGateMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())

	// Two Telemetry instances in the same process (matching enterprise + OSS
	// GetService) must send at most one Ping within the rate-limit window.
	t1 := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.7.30", InstallationID: "inst-1"})
	t2 := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.7.30", InstallationID: "inst-1"})
	t1.Ping(ctx)
	t2.Ping(ctx)

	// Also emit a tracked event and drain so we deterministically verify sent_at.
	t1.TestRun(3, 0, 1, 5, "pass", nil)
	t1.Shutdown()
	t2.Shutdown()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Give any stray duplicate Ping goroutine a moment to arrive if broken.
	time.Sleep(100 * time.Millisecond)
	cancel()

	mu.Lock()
	defer mu.Unlock()
	pings := 0
	var testRun *models.TeleEvent
	for i := range received {
		ev := &received[i]
		if !strings.HasSuffix(ev.SentAt, "Z") {
			t.Fatalf("event %s sent_at = %q, want UTC RFC3339 ending in Z", ev.EventType, ev.SentAt)
		}
		parsed, err := time.Parse(time.RFC3339, ev.SentAt)
		if err != nil {
			t.Fatalf("event %s sent_at %q invalid RFC3339: %v", ev.EventType, ev.SentAt, err)
		}
		if parsed.Unix() != fixed.UTC().Unix() {
			t.Fatalf("event %s sent_at = %s, want %s", ev.EventType, parsed, fixed.UTC().Format(time.RFC3339))
		}
		if ev.CreatedAt != fixed.UTC().Unix() {
			t.Fatalf("event %s createdAt = %d, want %d", ev.EventType, ev.CreatedAt, fixed.UTC().Unix())
		}
		if ev.EventType == "Ping" {
			pings++
		}
		if ev.EventType == models.TeleEventTestRun {
			testRun = ev
		}
	}
	if pings != 1 {
		t.Fatalf("got %d Ping events from 2 concurrent Telemetry instances, want 1", pings)
	}
	if testRun == nil {
		t.Fatal("expected TestRun event to be received")
	}
}

func TestPingNeverDropsToZeroAcrossConcurrentPingAndShutdown(t *testing.T) {
	resetPingGate(t)

	var (
		mu          sync.Mutex
		pings       int
		pingInstIDs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev models.TeleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode TeleEvent: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if ev.EventType == "Ping" {
			mu.Lock()
			pings++
			pingInstIDs = append(pingInstIDs, ev.InstallationID)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	fixed := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	pingGateMu.Lock()
	nowFunc = func() time.Time { return fixed }
	pingGateMu.Unlock()

	// Case 1: An already-closed instance calling Ping must NOT send a Ping or
	// consume the process-wide rate-limit window; a live sibling must still send
	// 1 Ping with InstallationID == "inst-live".
	closedInst := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-closed"})
	closedInst.Shutdown()
	closedInst.Ping(context.Background())

	liveInst := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-live"})
	liveInst.Ping(context.Background())
	liveInst.Shutdown()

	mu.Lock()
	gotClosedCase := pings
	gotIDs := append([]string(nil), pingInstIDs...)
	mu.Unlock()
	if gotClosedCase != 1 {
		t.Fatalf("closed instance + live sibling sent %d Ping events, want 1", gotClosedCase)
	}
	if len(gotIDs) != 1 || gotIDs[0] != "inst-live" {
		t.Fatalf("closed instance + live sibling Ping installation IDs = %v, want [inst-live]", gotIDs)
	}

	// Case 2: Repeated concurrent Ping + immediate Shutdown across two
	// instances (the exact race that produced 0 Pings in CI) must deliver
	// exactly 1 Ping in every window — never 0, never 2.
	for iter := 0; iter < 20; iter++ {
		pingGateMu.Lock()
		lastPingAt = time.Time{}
		pingGateMu.Unlock()

		mu.Lock()
		pings = 0
		mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		t1 := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-a"})
		t2 := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-b"})

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			t1.Ping(ctx)
			t1.Shutdown()
		}()
		go func() {
			defer wg.Done()
			t2.Ping(ctx)
			t2.Shutdown()
		}()
		wg.Wait()
		cancel()

		mu.Lock()
		got := pings
		mu.Unlock()
		if got != 1 {
			t.Fatalf("iter %d: got %d Ping events under concurrent Ping+Shutdown, want 1", iter, got)
		}
	}
}

func TestPingPeriodicTickerFiresAndStopsOnShutdown(t *testing.T) {
	resetPingGate(t)

	pingCh := make(chan struct{}, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev models.TeleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode TeleEvent: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if ev.EventType == "Ping" {
			pingCh <- struct{}{}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	pingGateMu.Lock()
	pingInterval = 25 * time.Millisecond
	nowFunc = time.Now
	pingGateMu.Unlock()

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-tick"})
	tel.Ping(context.Background())

	// Wait for initial Ping + at least one periodic ticker Ping.
	for i := 0; i < 2; i++ {
		select {
		case <-pingCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for Ping #%d", i+1)
		}
	}

	// Shutdown must stop the ticker goroutine cleanly even without cancelling ctx.
	tel.Shutdown()
	// Drain any buffered signals and verify no further ticks arrive.
	for len(pingCh) > 0 {
		<-pingCh
	}
	select {
	case <-pingCh:
		t.Fatal("received Ping after Shutdown() returned")
	case <-time.After(80 * time.Millisecond):
	}
}

func TestPingClosedInstanceSendsNothing(t *testing.T) {
	resetPingGate(t)

	var (
		mu     sync.Mutex
		events []models.TeleEvent
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev models.TeleEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	pingGateMu.Lock()
	nowFunc = func() time.Time { return fixed }
	pingGateMu.Unlock()

	closedInst := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-closed-only"})
	closedInst.Shutdown()
	closedInst.Ping(context.Background())
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	closedCount := len(events)
	mu.Unlock()
	if closedCount != 0 {
		t.Fatalf("closed instance sent %d events after Shutdown, want 0", closedCount)
	}

	liveInst := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-live-after-closed"})
	liveInst.Ping(context.Background())
	liveInst.Shutdown()

	mu.Lock()
	defer mu.Unlock()
	livePings := 0
	for _, ev := range events {
		if ev.EventType == "Ping" && ev.InstallationID == "inst-live-after-closed" {
			livePings++
		}
	}
	if livePings != 1 {
		t.Fatalf("live sibling after closed instance sent %d Pings, want 1", livePings)
	}
}

func TestPingDisabledSendsNothing(t *testing.T) {
	resetPingGate(t)

	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	pingGateMu.Lock()
	pingInterval = 10 * time.Millisecond
	nowFunc = time.Now
	pingGateMu.Unlock()

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: false, Version: "3.8.2", InstallationID: "inst-disabled"})
	tel.Ping(context.Background())
	tel.SendTelemetry("Ping")
	time.Sleep(120 * time.Millisecond)
	tel.Shutdown()
	time.Sleep(40 * time.Millisecond)

	if got := count.Load(); got != 0 {
		t.Fatalf("disabled telemetry sent %d events, want 0", got)
	}
	pingGateMu.Lock()
	lp := lastPingAt
	pingGateMu.Unlock()
	if !lp.IsZero() {
		t.Fatalf("disabled telemetry consumed the process-wide Ping window (lastPingAt=%v)", lp)
	}
}

func TestPingCancelledCtxSendsNoPing(t *testing.T) {
	resetPingGate(t)

	var count atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	pingGateMu.Lock()
	nowFunc = func() time.Time { return fixed }
	pingGateMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-cancelled"})
	tel.Ping(ctx)
	tel.Shutdown()

	if got := count.Load(); got != 0 {
		t.Fatalf("Ping with cancelled ctx sent %d events, want 0", got)
	}
}

func TestPingNoGoroutineLeftAfterShutdown(t *testing.T) {
	resetPingGate(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	pingGateMu.Lock()
	pingInterval = time.Millisecond
	nowFunc = time.Now
	pingGateMu.Unlock()

	for i := 0; i < 6; i++ {
		tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-goroutine"})
		tel.Ping(context.Background())
		time.Sleep(3 * time.Millisecond)
		tel.Shutdown()

		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		if strings.Contains(string(buf[:n]), "(*Telemetry).Ping.func") {
			t.Fatalf("iter %d: Ping ticker goroutine still alive after Shutdown returned", i)
		}
	}
}

func TestPingShutdownDrainsSlowSink(t *testing.T) {
	resetPingGate(t)

	var completed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1200 * time.Millisecond)
		completed.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	origURL := teleURL
	teleURL = srv.URL + "/analytics"
	t.Cleanup(func() { teleURL = origURL })

	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	pingGateMu.Lock()
	nowFunc = func() time.Time { return fixed }
	pingGateMu.Unlock()

	tel := NewTelemetry(zap.NewNop(), Options{Enabled: true, Version: "3.8.2", InstallationID: "inst-slow-sink"})
	tel.Ping(context.Background())
	t0 := time.Now()
	tel.Shutdown()
	d := time.Since(t0)

	if got := completed.Load(); got != 1 {
		t.Fatalf("Shutdown returned after %v with %d completed Ping sends, want 1 (accepted Ping not drained)", d, got)
	}
}
