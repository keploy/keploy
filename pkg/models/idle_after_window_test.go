package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"gopkg.in/yaml.v3"
)

func TestFaultClientClosedAtValidationAndRoundTrip(t *testing.T) {
	closedAt := time.Unix(1_700_000_011, 123_000_000).UTC()
	valid := Fault{
		Kind:           FaultTimeout,
		AppEndedFirst:  true,
		ClientClosedAt: closedAt,
		Observed:       "the application closed the connection with no answer",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid fault rejected: %v", err)
	}

	// YAML round-trip.
	yBytes, err := yaml.Marshal(valid)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if !strings.Contains(string(yBytes), "client_closed_at:") {
		t.Fatalf("yaml missing client_closed_at:\n%s", yBytes)
	}
	var gotYAML Fault
	if err := yaml.Unmarshal(yBytes, &gotYAML); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	if !gotYAML.ClientClosedAt.Equal(closedAt) {
		t.Fatalf("yaml ClientClosedAt = %v, want %v", gotYAML.ClientClosedAt, closedAt)
	}

	// JSON round-trip.
	jBytes, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var gotJSON Fault
	if err := json.Unmarshal(jBytes, &gotJSON); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if !gotJSON.ClientClosedAt.Equal(closedAt) {
		t.Fatalf("json ClientClosedAt = %v, want %v", gotJSON.ClientClosedAt, closedAt)
	}

	// Zero ClientClosedAt must be omitted from JSON/YAML so non-timeout and
	// legacy faults round-trip identically without zero-time fields.
	plain := Fault{Kind: FaultTimeout, AppEndedFirst: true}
	plainJSON, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("json.Marshal plain: %v", err)
	}
	if strings.Contains(string(plainJSON), "client_closed_at") {
		t.Fatalf("plain fault unexpectedly marshaled client_closed_at: %s", plainJSON)
	}
	var gotPlain Fault
	if err := json.Unmarshal(plainJSON, &gotPlain); err != nil || gotPlain != plain {
		t.Fatalf("plain json round-trip = %+v (%v), want %+v", gotPlain, err, plain)
	}

	// BSON round-trip (BSON DateTime has millisecond precision).
	bBytes, err := bson.Marshal(valid)
	if err != nil {
		t.Fatalf("bson.Marshal: %v", err)
	}
	var gotBSON Fault
	if err := bson.Unmarshal(bBytes, &gotBSON); err != nil {
		t.Fatalf("bson.Unmarshal: %v", err)
	}
	if !gotBSON.ClientClosedAt.Equal(closedAt) {
		t.Fatalf("bson ClientClosedAt = %v, want %v", gotBSON.ClientClosedAt, closedAt)
	}

	// Invalid combinations must be rejected.
	for _, tc := range []struct {
		name string
		f    Fault
	}{
		{"timeout_without_AppEndedFirst", Fault{Kind: FaultTimeout, ClientClosedAt: closedAt}},
		{"timeout_after_head", Fault{Kind: FaultTimeout, AppEndedFirst: true, AfterHead: true, ClientClosedAt: closedAt}},
		{"timeout_open_at_stop", Fault{Kind: FaultTimeout, OpenAtStop: true, ClientClosedAt: closedAt}},
		{"stopped_reading", Fault{Kind: FaultStoppedReading, AfterHead: true, AppEndedFirst: true, ClientClosedAt: closedAt}},
		{"reset", Fault{Kind: FaultReset, ClientClosedAt: closedAt}},
		{"delay", Fault{Kind: FaultDelay, Delay: time.Second, ClientClosedAt: closedAt}},
	} {
		if err := tc.f.Validate(); err == nil {
			t.Errorf("%s: Validate() = nil, want error", tc.name)
		}
	}
}

func TestIdleAfterWindowRegistrationAndOnDiskPreservation(t *testing.T) {
	closedAt := time.Unix(1_700_000_011, 0).UTC()
	poll := &Mock{
		Name: "poll-app-ended",
		Kind: HTTP,
		Spec: MockSpec{
			HTTPReq:  &HTTPReq{Method: "POST", URL: "http://queue.local/", Body: `{"WaitTimeSeconds":20}`},
			HTTPResp: &HTTPResp{StatusCode: 0},
			Fault:    &Fault{Kind: FaultTimeout, AppEndedFirst: true, ClientClosedAt: closedAt},
		},
	}
	other := &Mock{
		Name: "other-http",
		Kind: HTTP,
		Spec: MockSpec{
			HTTPReq:  &HTTPReq{Method: "POST", URL: "http://queue.local/", Body: `{}`},
			HTTPResp: &HTTPResp{StatusCode: 200, Body: `{}`},
		},
	}

	if IsIdleAfterWindow(poll) || IsIdleAfterWindow(nil) {
		t.Fatal("IsIdleAfterWindow matched before registration or on nil")
	}

	beforeGen := MockRulesGeneration()
	unregister := RegisterIdleAfterWindow(HTTP, func(m *Mock) bool {
		f := m.FaultOf()
		return f != nil && f.Kind == FaultTimeout && f.AppEndedFirst && !f.AfterHead && !f.ClientClosedAt.IsZero()
	})
	if MockRulesGeneration() == beforeGen {
		t.Fatalf("RegisterIdleAfterWindow did not bump MockRulesGeneration (stayed %d)", beforeGen)
	}

	if !IsIdleAfterWindow(poll) {
		t.Fatal("IsIdleAfterWindow(poll) = false, want true")
	}
	if IsIdleAfterWindow(other) {
		t.Fatal("IsIdleAfterWindow(other) = true, want false")
	}

	// On-disk payload preservation: LeavePayloadOnDisk must preserve both
	// IsIdleAfterWindow and Fault.ClientClosedAt without panicking.
	recorded := map[string]func() *Mock{poll.Name: func() *Mock { return poll }}
	onDisk := &Mock{
		Name: poll.Name,
		Kind: poll.Kind,
		Spec: MockSpec{
			HTTPReq:  &HTTPReq{Method: "POST", URL: "http://queue.local/", Body: `{"WaitTimeSeconds":20}`},
			HTTPResp: &HTTPResp{StatusCode: 0},
			Fault:    &Fault{Kind: FaultTimeout, AppEndedFirst: true, ClientClosedAt: closedAt},
		},
	}
	onDisk.DeriveLifetime()
	onDisk.LeavePayloadOnDisk(&fileSource{recorded: recorded}, PayloadAt{Name: poll.Name})
	if !IsIdleAfterWindow(onDisk) {
		t.Fatal("IsIdleAfterWindow(onDisk) = false after LeavePayloadOnDisk, want true")
	}
	if f := onDisk.FaultOf(); f == nil || !f.ClientClosedAt.Equal(closedAt) {
		t.Fatalf("onDisk.FaultOf().ClientClosedAt = %+v, want %v", f, closedAt)
	}

	regGen := MockRulesGeneration()
	unregister()
	if MockRulesGeneration() == regGen {
		t.Fatalf("unregistering RegisterIdleAfterWindow did not bump MockRulesGeneration (stayed %d)", regGen)
	}
	if IsIdleAfterWindow(poll) {
		t.Fatal("IsIdleAfterWindow(poll) = true after unregister, want false")
	}
}

func TestDeriveWindowMappings_IdleAfterWindow(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	t.Cleanup(RegisterIdleAfterWindow(HTTP, func(m *Mock) bool {
		f := m.FaultOf()
		return f != nil && f.Kind == FaultTimeout && f.AppEndedFirst && !f.AfterHead && !f.ClientClosedAt.IsZero()
	}))

	// Recorder-shaped helper: ResTimestampMock == ReqTimestampMock, while
	// Fault.ClientClosedAt carries the relay's close instant.
	mkPoll := func(name string, reqAt, closedAt time.Time, appEnded bool) (*Mock, WindowedMock) {
		m := &Mock{
			Name: name,
			Kind: HTTP,
			Spec: MockSpec{
				ReqTimestampMock: reqAt,
				ResTimestampMock: reqAt,
				HTTPReq:          &HTTPReq{Method: "POST", URL: "http://queue.local/"},
				HTTPResp:         &HTTPResp{},
				Fault:            &Fault{Kind: FaultTimeout, AppEndedFirst: appEnded, ClientClosedAt: closedAt},
			},
		}
		return m, NewWindowedMock(m)
	}

	t.Run("closed strictly after owning test window routes to optional worker", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-order-list", Start: base, End: base.Add(113 * time.Millisecond)}}
		_, poll := mkPoll("mock-poll-1", base.Add(20*time.Millisecond), base.Add(11*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 0 {
			t.Fatalf("test-order-list mocks = %+v, want empty", got.Tests[0].Mocks)
		}
		if len(got.Worker) != 1 || got.Worker[0].Name != "mock-poll-1" || !got.Worker[0].Optional {
			t.Fatalf("worker = %+v, want single Optional entry mock-poll-1", got.Worker)
		}
	})

	t.Run("closed inside owning test window stays owned and required", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)}}
		_, poll := mkPoll("mock-in-window", base.Add(1*time.Second), base.Add(4*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 1 || got.Tests[0].Mocks[0].Name != "mock-in-window" {
			t.Fatalf("test-1 mocks = %+v, want mock-in-window owned", got.Tests[0].Mocks)
		}
		if len(got.Worker) != 0 {
			t.Fatalf("worker = %+v, want empty", got.Worker)
		}
	})

	t.Run("zero ClientClosedAt fails closed and stays owned", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: base, End: base.Add(5 * time.Second)}}
		_, poll := mkPoll("mock-no-close", base.Add(1*time.Second), time.Time{}, true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 1 || got.Tests[0].Mocks[0].Name != "mock-no-close" {
			t.Fatalf("test-1 mocks = %+v, want mock-no-close owned", got.Tests[0].Mocks)
		}
	})

	t.Run("concurrent window still open at close stays owned", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: base, End: base.Add(2 * time.Second)},
			{TestCase: "test-2", Start: base.Add(500 * time.Millisecond), End: base.Add(10 * time.Second)},
		}
		_, poll := mkPoll("mock-during-t2", base.Add(1*time.Second), base.Add(6*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 1 || got.Tests[0].Mocks[0].Name != "mock-during-t2" {
			t.Fatalf("test-1 mocks = %+v, want mock-during-t2 owned while concurrent test-2 is still open", got.Tests[0].Mocks)
		}
	})

	t.Run("closed after all concurrent windows routes to optional worker", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: base, End: base.Add(2 * time.Second)},
			{TestCase: "test-2", Start: base.Add(500 * time.Millisecond), End: base.Add(5 * time.Second)},
		}
		_, poll := mkPoll("mock-after-both", base.Add(1*time.Second), base.Add(12*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 0 || len(got.Tests[1].Mocks) != 0 {
			t.Fatalf("tests mocks = %+v, want empty", got.Tests)
		}
		if len(got.Worker) != 1 || got.Worker[0].Name != "mock-after-both" || !got.Worker[0].Optional {
			t.Fatalf("worker = %+v, want optional mock-after-both", got.Worker)
		}
	})

	t.Run("non-AppEndedFirst timeout stays owned even after window", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)}}
		_, poll := mkPoll("mock-server-timeout", base.Add(100*time.Millisecond), base.Add(10*time.Second), false)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 1 || got.Tests[0].Mocks[0].Name != "mock-server-timeout" {
			t.Fatalf("test-1 mocks = %+v, want mock-server-timeout owned", got.Tests[0].Mocks)
		}
	})

	t.Run("started after last test and closed later is optional in worker", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)}}
		_, poll := mkPoll("mock-post-suite", base.Add(2*time.Second), base.Add(12*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Worker) != 1 || got.Worker[0].Name != "mock-post-suite" || !got.Worker[0].Optional {
			t.Fatalf("worker = %+v, want optional mock-post-suite", got.Worker)
		}
	})

	t.Run("exact boundary ClosedAt == End stays owned", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)}}
		m, poll := mkPoll("mock-eq-end", base.Add(100*time.Millisecond), base.Add(1*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 1 || got.Tests[0].Mocks[0].Name != "mock-eq-end" {
			t.Fatalf("ClosedAt == End must stay owned; tests=%+v worker=%+v", got.Tests[0].Mocks, got.Worker)
		}
		if NewWindowClassifier(ws).IsWorker(m) {
			t.Fatal("WindowClassifier.IsWorker = true for ClosedAt == End, want false")
		}
	})

	t.Run("inverted ClosedAt before At fails closed and stays owned", func(t *testing.T) {
		ws := []TestWindow{{TestCase: "test-1", Start: base, End: base.Add(2 * time.Second)}}
		_, poll := mkPoll("mock-inverted", base.Add(1*time.Second), base.Add(500*time.Millisecond), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Tests[0].Mocks) != 1 || got.Tests[0].Mocks[0].Name != "mock-inverted" {
			t.Fatalf("inverted ClosedAt < At must stay owned; tests=%+v worker=%+v", got.Tests[0].Mocks, got.Worker)
		}
		_, gapPoll := mkPoll("mock-gap-inverted", base.Add(3*time.Second), base.Add(2500*time.Millisecond), true)
		gotGap := DeriveWindowMappings(ws, []WindowedMock{gapPoll})
		if len(gotGap.Worker) != 1 || gotGap.Worker[0].Optional {
			t.Fatalf("gap inverted ClosedAt < At must not be Optional: %+v", gotGap.Worker)
		}
	})

	t.Run("in-flight into next window closed after next window routes to optional worker in both Derive and IsWorker", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)},
			{TestCase: "test-2", Start: base.Add(2 * time.Second), End: base.Add(4 * time.Second)},
		}
		mkInFlight := func(name string, reqAt, resAt, closedAt time.Time) (*Mock, WindowedMock) {
			m := &Mock{
				Name: name,
				Kind: HTTP,
				Spec: MockSpec{
					Metadata:         map[string]string{MetadataLifetimeKey: MetadataLifetimePerTest},
					ReqTimestampMock: reqAt,
					ResTimestampMock: resAt,
					HTTPReq:          &HTTPReq{Method: "POST", URL: "http://queue.local/"},
					HTTPResp:         &HTTPResp{},
					Fault:            &Fault{Kind: FaultTimeout, AppEndedFirst: true, ClientClosedAt: closedAt},
				},
			}
			return m, NewWindowedMock(m)
		}
		cls := NewWindowClassifier(ws)
		mAfter, afterT2 := mkInFlight("mock-if-after", base.Add(1500*time.Millisecond), base.Add(3*time.Second), base.Add(6*time.Second))
		gotAfter := DeriveWindowMappings(ws, []WindowedMock{afterT2})
		if len(gotAfter.Tests[1].Mocks) != 0 {
			t.Fatalf("in-flight closed after test-2 owned by test-2: %+v", gotAfter.Tests[1].Mocks)
		}
		if len(gotAfter.Worker) != 1 || gotAfter.Worker[0].Name != "mock-if-after" || !gotAfter.Worker[0].Optional {
			t.Fatalf("in-flight closed after test-2 worker = %+v, want Optional mock-if-after", gotAfter.Worker)
		}
		if !cls.IsWorker(mAfter) {
			t.Fatal("WindowClassifier.IsWorker = false for in-flight poll closed after test-2, want true")
		}

		// Exact boundary ClosedAt == test-2.End stays owned by test-2 in both.
		mEq, eqT2 := mkInFlight("mock-if-eq", base.Add(1500*time.Millisecond), base.Add(3*time.Second), base.Add(4*time.Second))
		gotEq := DeriveWindowMappings(ws, []WindowedMock{eqT2})
		if len(gotEq.Tests[1].Mocks) != 1 || gotEq.Tests[1].Mocks[0].Name != "mock-if-eq" {
			t.Fatalf("in-flight ClosedAt == test-2.End must stay owned by test-2; tests=%+v worker=%+v", gotEq.Tests[1].Mocks, gotEq.Worker)
		}
		if cls.IsWorker(mEq) {
			t.Fatal("WindowClassifier.IsWorker = true for in-flight ClosedAt == test-2.End, want false")
		}
	})

	t.Run("gap non-inflight mock whose ClosedAt falls inside next window is not Optional", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)},
			{TestCase: "test-2", Start: base.Add(2 * time.Second), End: base.Add(6 * time.Second)},
		}
		_, poll := mkPoll("mock-gap-close-in-t2", base.Add(1500*time.Millisecond), base.Add(4*time.Second), true)
		got := DeriveWindowMappings(ws, []WindowedMock{poll})
		if len(got.Worker) != 1 || got.Worker[0].Optional {
			t.Fatalf("gap mock closing inside test-2 must not be Optional: %+v", got.Worker)
		}
	})

	t.Run("WindowClassifier.IsWorker matches DeriveWindowMappings for IdleAfterWindow", func(t *testing.T) {
		ws := []TestWindow{
			{TestCase: "test-1", Start: base, End: base.Add(1 * time.Second)},
			{TestCase: "test-2", Start: base.Add(500 * time.Millisecond), End: base.Add(3 * time.Second)},
		}
		cls := NewWindowClassifier(ws)
		for _, tc := range []struct {
			name     string
			req      time.Time
			closedAt time.Time
			want     bool
		}{
			{"after_all_open_windows", base.Add(600 * time.Millisecond), base.Add(5 * time.Second), true},
			{"during_overlapping_window", base.Add(600 * time.Millisecond), base.Add(2 * time.Second), false},
			{"at_exact_max_end", base.Add(600 * time.Millisecond), base.Add(3 * time.Second), false},
			{"zero_close", base.Add(600 * time.Millisecond), time.Time{}, false},
			{"inverted_close", base.Add(600 * time.Millisecond), base.Add(500 * time.Millisecond), false},
		} {
			m, wm := mkPoll(tc.name, tc.req, tc.closedAt, true)
			derived := DeriveWindowMappings(ws, []WindowedMock{wm})
			derivedWorker := len(derived.Worker) == 1
			got := cls.IsWorker(m)
			if got != tc.want || got != derivedWorker {
				t.Errorf("%s: IsWorker=%v derivedWorker=%v want=%v", tc.name, got, derivedWorker, tc.want)
			}
		}
	})
}
