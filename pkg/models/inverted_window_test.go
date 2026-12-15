package models

import (
	"testing"
	"time"
	"unsafe"
)

func TestIsInvertedWindow(t *testing.T) {
	t0 := time.Unix(1000, 0)
	cases := []struct {
		name       string
		start, end time.Time
		want       bool
	}{
		{"in order", t0, t0.Add(time.Second), false},
		{"equal timestamps", t0, t0, false},
		{"zero start", time.Time{}, t0, false},
		{"zero end", t0, time.Time{}, false},
		{"both zero", time.Time{}, time.Time{}, false},
		{"end before start by 1ns", t0, t0.Add(-time.Nanosecond), true},
		{"end before start by 1s", t0.Add(time.Second), t0, true},
	}
	for _, c := range cases {
		if got := IsInvertedWindow(c.start, c.end); got != c.want {
			t.Errorf("%s: IsInvertedWindow(%v, %v) = %v, want %v", c.name, c.start, c.end, got, c.want)
		}
	}
	// Monotonic readings are stripped so wall-clock order governs consistently
	// with timestamps serialized over the stream or persisted to YAML.
	now := time.Now()
	if IsInvertedWindow(now, now.Round(0)) {
		t.Fatal("equal wall-clock time with and without monotonic reading must not be inverted")
	}
	if !IsInvertedWindow(now, now.Add(-time.Millisecond).Round(0)) {
		t.Fatal("earlier wall-clock end without monotonic reading must be inverted")
	}
}

func TestTestCaseWindow(t *testing.T) {
	t0 := time.Unix(1000, 0)
	if s, e := TestCaseWindow(nil); !s.IsZero() || !e.IsZero() {
		t.Fatalf("TestCaseWindow(nil) = [%v, %v], want zeros", s, e)
	}
	httpTC := &TestCase{Kind: HTTP, HTTPReq: HTTPReq{Timestamp: t0}, HTTPResp: HTTPResp{Timestamp: t0.Add(time.Second)}}
	if s, e := TestCaseWindow(httpTC); !s.Equal(t0) || !e.Equal(t0.Add(time.Second)) {
		t.Fatalf("HTTP TestCaseWindow = [%v, %v]", s, e)
	}
	grpcTC := &TestCase{Kind: GRPC_EXPORT, GrpcReq: GrpcReq{Timestamp: t0.Add(2 * time.Second)}, GrpcResp: GrpcResp{Timestamp: t0}}
	if s, e := TestCaseWindow(grpcTC); !s.Equal(t0.Add(2*time.Second)) || !e.Equal(t0) {
		t.Fatalf("gRPC TestCaseWindow = [%v, %v]", s, e)
	}
	if !IsInvertedWindow(TestCaseWindow(grpcTC)) {
		t.Fatal("IsInvertedWindow(TestCaseWindow(grpcTC)) = false, want true")
	}
}

func TestReconcileMonotonicEnd(t *testing.T) {
	type goTimeLayout struct {
		wall uint64
		ext  int64
		loc  *time.Location
	}
	const hasMonotonic = 1 << 63
	const wallSecShift = 30

	stepWallBack := func(base time.Time, monoDelta time.Duration) time.Time {
		t.Helper()
		res := base.Add(monoDelta)
		rp := (*goTimeLayout)(unsafe.Pointer(&res))
		if rp.wall&hasMonotonic == 0 {
			t.Fatalf("base %v lacks monotonic reading", base)
		}
		rp.wall -= 1 << wallSecShift
		if res.Before(base) || !IsInvertedWindow(base, res) {
			t.Fatalf("setup invalid: before=%v inv=%v", res.Before(base), IsInvertedWindow(base, res))
		}
		return res
	}

	now := time.Now()
	for _, delta := range []time.Duration{0, 15 * time.Millisecond} {
		end := stepWallBack(now, delta)
		got := ReconcileMonotonicEnd(now, end)
		if IsInvertedWindow(now, got) {
			t.Fatalf("delta=%v: reconciled window still inverted: start=%v got=%v", delta, now, got)
		}
		if got.Sub(now) != delta {
			t.Fatalf("delta=%v: got.Sub(now) = %v, want %v", delta, got.Sub(now), delta)
		}
		if !got.Equal(end) {
			t.Fatalf("delta=%v: monotonic instant changed: got=%v want=%v", delta, got, end)
		}
	}

	// Genuine monotonic inversion must NOT be reconciled away.
	realInv := now.Add(-10 * time.Millisecond)
	if got := ReconcileMonotonicEnd(now, realInv); !IsInvertedWindow(now, got) {
		t.Fatalf("genuine monotonic inversion was reconciled: start=%v got=%v", now, got)
	}

	// Wall-only (no monotonic reading) inversion must NOT be reconciled away.
	wallInv := now.Add(-10 * time.Millisecond).Round(0)
	if got := ReconcileMonotonicEnd(now, wallInv); !IsInvertedWindow(now, got) {
		t.Fatalf("wall-only inversion was reconciled: start=%v got=%v", now, got)
	}

	// In-order and zero inputs pass through unchanged.
	inOrder := now.Add(5 * time.Millisecond)
	if got := ReconcileMonotonicEnd(now, inOrder); !got.Equal(inOrder) {
		t.Fatalf("in-order changed: got=%v want=%v", got, inOrder)
	}
	if got := ReconcileMonotonicEnd(time.Time{}, now); !got.Equal(now) {
		t.Fatalf("zero start changed end: got=%v want=%v", got, now)
	}

	// ReconcileTestCaseWindow updates HTTP and gRPC test cases in place.
	if s, e := ReconcileTestCaseWindow(nil); !s.IsZero() || !e.IsZero() {
		t.Fatalf("nil TC = [%v, %v], want zeros", s, e)
	}
	httpTC := &TestCase{
		Kind:     HTTP,
		HTTPReq:  HTTPReq{Timestamp: now},
		HTTPResp: HTTPResp{Timestamp: stepWallBack(now, 9*time.Millisecond)},
	}
	s, e := ReconcileTestCaseWindow(httpTC)
	if IsInvertedWindow(s, e) || IsInvertedWindow(httpTC.HTTPReq.Timestamp, httpTC.HTTPResp.Timestamp) || e.Sub(s) != 9*time.Millisecond {
		t.Fatalf("HTTP ReconcileTestCaseWindow failed: s=%v e=%v tcResp=%v", s, e, httpTC.HTTPResp.Timestamp)
	}
	grpcTC := &TestCase{
		Kind:     GRPC_EXPORT,
		GrpcReq:  GrpcReq{Timestamp: now},
		GrpcResp: GrpcResp{Timestamp: stepWallBack(now, 11*time.Millisecond)},
	}
	s, e = ReconcileTestCaseWindow(grpcTC)
	if IsInvertedWindow(s, e) || IsInvertedWindow(grpcTC.GrpcReq.Timestamp, grpcTC.GrpcResp.Timestamp) || e.Sub(s) != 11*time.Millisecond {
		t.Fatalf("gRPC ReconcileTestCaseWindow failed: s=%v e=%v tcResp=%v", s, e, grpcTC.GrpcResp.Timestamp)
	}
}
