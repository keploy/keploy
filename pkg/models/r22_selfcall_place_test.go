package models

import (
	"testing"
	"time"
)

func TestDeriveWindowMappings_ConsecutiveBootSelfCallsKeepEmptyPlace(t *testing.T) {
	base := time.Date(2026, 12, 22, 13, 35, 0, 0, time.UTC)
	ws := []TestWindow{
		{TestCase: "post-echo-1", Start: base.Add(10 * time.Millisecond), End: base.Add(20 * time.Millisecond), HTTPMethod: "POST", HTTPPath: "/echo", HTTPPort: 8096},
		{TestCase: "post-echo-2", Start: base.Add(30 * time.Millisecond), End: base.Add(40 * time.Millisecond), HTTPMethod: "POST", HTTPPath: "/echo", HTTPPort: 8097},
		{TestCase: "post-relay-1", Start: base.Add(100 * time.Millisecond), End: base.Add(120 * time.Millisecond), HTTPMethod: "POST", HTTPPath: "/relay", HTTPPort: 8095},
	}
	ms := []WindowedMock{
		{Name: "mock-0", Kind: HTTP, TestMock: true, At: base.Add(5 * time.Millisecond), Res: base.Add(21 * time.Millisecond), HTTPMethod: "POST", HTTPPath: "/echo", HTTPPort: 8096, InFlight: true},
		{Name: "mock-1", Kind: HTTP, TestMock: true, At: base.Add(25 * time.Millisecond), Res: base.Add(41 * time.Millisecond), HTTPMethod: "POST", HTTPPath: "/echo", HTTPPort: 8097, InFlight: true},
		{Name: "mock-after", Kind: HTTP, TestMock: true, At: base.Add(150 * time.Millisecond), Res: base.Add(160 * time.Millisecond), HTTPMethod: "GET", HTTPPath: "/bg", HTTPPort: 9000},
	}

	got := DeriveWindowMappings(ws, ms)
	if len(got.Worker) != 3 {
		t.Fatalf("len(got.Worker) = %d, want 3: %+v", len(got.Worker), got.Worker)
	}
	places := map[string]string{}
	for _, e := range got.Worker {
		places[e.Name] = e.Place
	}
	if places["mock-0"] != "" {
		t.Fatalf("mock-0 place = %q, want empty", places["mock-0"])
	}
	if places["mock-1"] != "" {
		t.Fatalf("mock-1 place = %q, want empty (self-call mirror post-echo-1 must not gate boot self_check)", places["mock-1"])
	}
	if places["mock-after"] != "post-relay-1" {
		t.Fatalf("mock-after place = %q, want post-relay-1", places["mock-after"])
	}
}
