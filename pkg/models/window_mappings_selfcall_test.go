package models

import (
	"testing"
	"time"
)

func TestDeriveWindowMappings_SelfCallMirrorGoesToWorker(t *testing.T) {
	base := time.Date(2026, 12, 20, 8, 24, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	tc1 := &TestCase{
		Name:    "post-echo-1",
		Kind:    HTTP,
		AppPort: 8096,
		HTTPReq: HTTPReq{Method: Method("POST"), URL: "http://127.0.0.1:8096/echo", Timestamp: at(10)},
		HTTPResp: HTTPResp{
			StatusCode: 200,
			Timestamp:  at(15),
		},
	}
	tc2 := &TestCase{
		Name:    "post-echo-2",
		Kind:    HTTP,
		AppPort: 8097,
		HTTPReq: HTTPReq{Method: Method("POST"), URL: "http://127.0.0.1:8097/echo", Timestamp: at(30)},
		HTTPResp: HTTPResp{
			StatusCode: 200,
			Timestamp:  at(35),
		},
	}
	tc3 := &TestCase{
		Name:    "post-relay-1",
		Kind:    HTTP,
		AppPort: 8095,
		HTTPReq: HTTPReq{Method: Method("POST"), URL: "http://127.0.0.1:8095/relay", Timestamp: at(100)},
		HTTPResp: HTTPResp{
			StatusCode: 200,
			Timestamp:  at(140),
		},
	}

	mk := func(name, url string, reqMS, resMS int) *Mock {
		return &Mock{
			Name: name,
			Kind: HTTP,
			Spec: MockSpec{
				Metadata:         map[string]string{"type": "HTTP_CLIENT"},
				ReqTimestampMock: at(reqMS),
				ResTimestampMock: at(resMS),
				HTTPReq:          &HTTPReq{Method: Method("POST"), URL: url},
				HTTPResp:         &HTTPResp{StatusCode: 200},
			},
		}
	}

	// mock-1: self-check on :8096 (starts before tc1, finishes after tc1).
	// mock-2: self-check on :8097 (starts in gap between tc1 and tc2, finishes after tc2).
	// mock-3: self-check on :8097 with 1ms jitter (starts inside tc2, finishes after tc2).
	// mock-4: real outgoing call from /relay to :8096 (inside tc3).
	mocks := []WindowedMock{
		NewWindowedMock(mk("mock-1", "http://127.0.0.1:8096/echo", 8, 17)),
		NewWindowedMock(mk("mock-2", "http://127.0.0.1:8097/echo", 28, 37)),
		NewWindowedMock(mk("mock-3", "http://127.0.0.1:8097/echo", 31, 38)),
		NewWindowedMock(mk("mock-4", "http://127.0.0.1:8096/echo", 110, 120)),
	}
	wins := []TestWindow{RecordedWindow(tc1), RecordedWindow(tc2), RecordedWindow(tc3)}

	got := DeriveWindowMappingsWith(wins, mocks, DeriveOptions{RouteInFlightWrites: true})

	workerNames := map[string]bool{}
	for _, w := range got.Worker {
		workerNames[w.Name] = true
	}
	for _, want := range []string{"mock-1", "mock-2", "mock-3"} {
		if !workerNames[want] {
			t.Fatalf("expected self-call mirror %s in Worker, got Worker=%+v Tests=%+v", want, got.Worker, got.Tests)
		}
	}
	if workerNames["mock-4"] {
		t.Fatalf("real per-test call mock-4 must stay mapped to post-relay-1, not Worker")
	}
	for _, tc := range got.Tests {
		switch tc.ID {
		case "post-echo-1", "post-echo-2":
			if len(tc.Mocks) != 0 {
				t.Fatalf("%s must not own its own self-call mirror: %+v", tc.ID, tc.Mocks)
			}
		case "post-relay-1":
			if len(tc.Mocks) != 1 || tc.Mocks[0].Name != "mock-4" {
				t.Fatalf("post-relay-1 mocks = %+v, want [mock-4]", tc.Mocks)
			}
		}
	}

	// Verify WindowClassifier.IsWorker matches DeriveWindowMappingsWith even
	// when an earlier-ended nested window precedes the sole still-open window.
	nestedWins := []TestWindow{
		{TestCase: "outer", Start: at(0), End: at(100), HTTPMethod: "POST", HTTPPath: "/echo", HTTPPort: 8097},
		{TestCase: "inner-ended", Start: at(10), End: at(20), HTTPMethod: "GET", HTTPPath: "/health", HTTPPort: 8095},
	}
	nestedMirror := mk("mock-nested", "http://127.0.0.1:8097/echo", 50, 105)
	wc := NewWindowClassifier(nestedWins)
	if !wc.IsWorker(nestedMirror) {
		t.Fatal("WindowClassifier.IsWorker must return true for a self-call mirror of the sole still-open window")
	}
	nestedDerived := DeriveWindowMappingsWith(nestedWins, []WindowedMock{NewWindowedMock(nestedMirror)}, DeriveOptions{RouteInFlightWrites: true})
	if len(nestedDerived.Worker) != 1 || nestedDerived.Worker[0].Name != "mock-nested" {
		t.Fatalf("DeriveWindowMappingsWith Worker = %+v, want [mock-nested]", nestedDerived.Worker)
	}
}
