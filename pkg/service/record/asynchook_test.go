package record

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// laneStub matches any mock whose metadata has type == "lane".
type laneStub struct{}

func (laneStub) MatchesLane(m *models.Mock, _ models.AsyncLane) bool {
	return m != nil && m.Spec.Metadata["kind"] == "lane"
}
func (laneStub) MatchRequestShape(_ context.Context, _, _ *models.Mock, _ models.AsyncLane) (bool, string) {
	return true, ""
}

// ResponseValueKey fingerprints status+body, mirroring the real HTTP parser
// (pkg/agent/proxy/integrations/http/async.go) — a nil guard plus
// status-code+body, so the recorder's diff/collapse tests exercise a real
// value-change signal instead of a constant no-op key.
func (laneStub) ResponseValueKey(m *models.Mock, _ models.AsyncLane) string {
	if m == nil || m.Spec.HTTPResp == nil {
		return ""
	}
	return fmt.Sprintf("%d\n%s", m.Spec.HTTPResp.StatusCode, m.Spec.HTTPResp.Body)
}

func egress(kind string, completedAt time.Time) *models.Mock {
	return &models.Mock{Kind: models.HTTP, Spec: models.MockSpec{
		Metadata:         map[string]string{"kind": kind},
		ResTimestampMock: completedAt, // async COMPLETION time drives the anchor
	}}
}

func newAsyncRec() *AsyncRecorder {
	lane := models.AsyncLane{Name: "L", Type: "http"}
	return NewAsyncRecorder(zap.NewNop(), []models.AsyncLane{lane},
		map[string]async.AsyncParser{"http": laneStub{}})
}

func TestAnchorIsEffectiveTestcaseDuringWindow(t *testing.T) {
	r := newAsyncRec()
	base := time.Unix(1000, 0)
	// T1 starts at base, T2 starts at base+5s (window START = HTTPReq.Timestamp)
	_ = r.AfterTestCaseInsert(context.Background(), &TestCaseContext{
		TestCase: &models.TestCase{Name: "T1", HTTPReq: models.HTTPReq{Timestamp: base}}})
	_ = r.AfterTestCaseInsert(context.Background(), &TestCaseContext{
		TestCase: &models.TestCase{Name: "T2", HTTPReq: models.HTTPReq{Timestamp: base.Add(5 * time.Second)}}})

	// delivery COMPLETES mid-T2 (base+6s): effective testcase = T2, effect from T3.
	m := egress("lane", base.Add(6*time.Second))
	_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})

	a := m.Spec.Async
	if a == nil || a.Lane != "L" {
		t.Fatalf("not stamped async: %+v", a)
	}
	if a.AnchorAfter != "T2" || a.AnchorPos != 2 || a.Seq != 1 {
		t.Fatalf("delivery mid-T2 must anchor to effective testcase T2/pos2: %+v", a)
	}
}

func TestAnchorInGapUsesLastStartedTest(t *testing.T) {
	r := newAsyncRec()
	base := time.Unix(1000, 0)
	_ = r.AfterTestCaseInsert(context.Background(), &TestCaseContext{
		TestCase: &models.TestCase{Name: "T1", HTTPReq: models.HTTPReq{Timestamp: base}}})
	// delivery completes after T1 started, before any later test -> anchor T1/pos1
	m := egress("lane", base.Add(2*time.Second))
	_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})
	if a := m.Spec.Async; a == nil || a.AnchorAfter != "T1" || a.AnchorPos != 1 {
		t.Fatalf("gap delivery must anchor to last started test T1/pos1: %+v", m.Spec.Async)
	}
}

// TestAnchorUsesKindAwareWindowStart pins that an ingress window's start is
// read by the test case's kind (models.TestCaseWindow): a gRPC test case
// (Kind GRPC_EXPORT) starts at its GrpcReq.Timestamp, not at the zero
// HTTPReq.Timestamp, whose UnixNano is a large negative instant that counted
// as started before every async completion.
func TestAnchorUsesKindAwareWindowStart(t *testing.T) {
	base := time.Unix(1000, 0)
	httpTC := func(name string, at time.Time) *TestCaseContext {
		return &TestCaseContext{TestCase: &models.TestCase{Name: name, Kind: models.HTTP, HTTPReq: models.HTTPReq{Timestamp: at}}}
	}
	grpcTC := func(name string, at time.Time) *TestCaseContext {
		return &TestCaseContext{TestCase: &models.TestCase{Name: name, Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{Timestamp: at}}}
	}

	tests := []struct {
		name      string
		tests     []*TestCaseContext
		completed time.Time // async response completion time
		wantID    string
		wantPos   int
	}{
		{
			name:      "grpc only, completes during first",
			tests:     []*TestCaseContext{grpcTC("G1", base), grpcTC("G2", base.Add(5*time.Second))},
			completed: base.Add(3 * time.Second),
			wantID:    "G1",
			wantPos:   1,
		},
		{
			name:      "grpc only, completes during second",
			tests:     []*TestCaseContext{grpcTC("G1", base), grpcTC("G2", base.Add(5*time.Second))},
			completed: base.Add(6 * time.Second),
			wantID:    "G2",
			wantPos:   2,
		},
		{
			name:      "grpc only, completes before first",
			tests:     []*TestCaseContext{grpcTC("G1", base), grpcTC("G2", base.Add(5*time.Second))},
			completed: base.Add(-time.Second),
			wantID:    models.AnchorStartup,
			wantPos:   0,
		},
		{
			name:      "mixed http and grpc, completes during grpc",
			tests:     []*TestCaseContext{httpTC("H1", base), grpcTC("G1", base.Add(2*time.Second)), httpTC("H2", base.Add(4*time.Second))},
			completed: base.Add(3 * time.Second),
			wantID:    "G1",
			wantPos:   2,
		},
		{
			name:      "mixed http and grpc, completes during first http",
			tests:     []*TestCaseContext{httpTC("H1", base), grpcTC("G1", base.Add(2*time.Second)), httpTC("H2", base.Add(4*time.Second))},
			completed: base.Add(time.Second),
			wantID:    "H1",
			wantPos:   1,
		},
		{
			// Insertion order is not start order: a test case that arrives
			// late may have started earlier (rollover routes such a case by
			// its request time), so the anchor must be decided by the
			// recorded windows alone.
			name:      "mixed, inserted out of start order",
			tests:     []*TestCaseContext{grpcTC("G2", base.Add(5*time.Second)), httpTC("H1", base.Add(time.Second)), grpcTC("G1", base.Add(3*time.Second))},
			completed: base.Add(4 * time.Second),
			wantID:    "G1",
			wantPos:   2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newAsyncRec()
			for _, c := range tc.tests {
				if err := r.AfterTestCaseInsert(context.Background(), c); err != nil {
					t.Fatalf("AfterTestCaseInsert(%s): %v", c.TestCase.Name, err)
				}
			}
			m := egress("lane", tc.completed)
			if err := r.BeforeMockInsert(context.Background(), &MockContext{Mock: m}); err != nil {
				t.Fatalf("BeforeMockInsert: %v", err)
			}
			a := m.Spec.Async
			if a == nil {
				t.Fatal("egress mock was not stamped async")
			}
			if a.AnchorAfter != tc.wantID || a.AnchorPos != tc.wantPos {
				t.Fatalf("anchor = (%q, %d), want (%q, %d)", a.AnchorAfter, a.AnchorPos, tc.wantID, tc.wantPos)
			}
		})
	}
}

func TestStartupAnchorBeforeFirstTest(t *testing.T) {
	r := newAsyncRec()
	m := egress("lane", time.Unix(500, 0))
	_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})
	if a := m.Spec.Async; a == nil || a.AnchorAfter != models.AnchorStartup || a.AnchorPos != 0 {
		t.Fatalf("pre-first-test egress must anchor to startup/0: %+v", m.Spec.Async)
	}
}

// TestAnchorOrderIndependentWithStartupNamedTest proves the anchor tie-break
// no longer relies on models.AnchorStartup as a "no candidate yet" sentinel:
// a testcase literally named "startup" that started LATE must still win over
// an earlier-started "T1", regardless of insertion order.
func TestAnchorOrderIndependentWithStartupNamedTest(t *testing.T) {
	base := time.Unix(1000, 0)
	early := base                          // T1 starts here
	late := base.Add(5 * time.Second)      // "startup"-named window starts here
	delivery := base.Add(10 * time.Second) // completes after both

	insertAndCheck := func(t *testing.T, insertStartupFirst bool) {
		r := newAsyncRec()
		startupWindow := &TestCaseContext{
			TestCase: &models.TestCase{Name: "startup", HTTPReq: models.HTTPReq{Timestamp: late}}}
		t1Window := &TestCaseContext{
			TestCase: &models.TestCase{Name: "T1", HTTPReq: models.HTTPReq{Timestamp: early}}}

		if insertStartupFirst {
			_ = r.AfterTestCaseInsert(context.Background(), startupWindow)
			_ = r.AfterTestCaseInsert(context.Background(), t1Window)
		} else {
			_ = r.AfterTestCaseInsert(context.Background(), t1Window)
			_ = r.AfterTestCaseInsert(context.Background(), startupWindow)
		}

		m := egress("lane", delivery)
		_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})

		a := m.Spec.Async
		if a == nil || a.AnchorAfter != "startup" || a.AnchorPos != 2 {
			t.Fatalf("expected anchor to latest-started window named %q at pos 2, got: %+v",
				"startup", a)
		}
	}

	t.Run("startup inserted first", func(t *testing.T) { insertAndCheck(t, true) })
	t.Run("startup inserted second", func(t *testing.T) { insertAndCheck(t, false) })
}

// A lane declared WITHOUT a name must still stamp a stable, non-empty lane
// key — the deterministic EffectiveName — so the replay engine (which derives
// the same key from the same lane config) can find the stream.
func TestGeneratedLaneNameStampedWhenNameOmitted(t *testing.T) {
	lane := models.AsyncLane{Type: "http", Match: map[string]string{"pathRegex": "^/poll$"}}
	r := NewAsyncRecorder(zap.NewNop(), []models.AsyncLane{lane},
		map[string]async.AsyncParser{"http": laneStub{}})

	m := egress("lane", time.Unix(500, 0))
	_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})

	want := lane.EffectiveName()
	if want == "" {
		t.Fatal("EffectiveName must be non-empty for a nameless lane")
	}
	if m.Spec.Async == nil || m.Spec.Async.Lane != want {
		t.Fatalf("stamped lane = %+v, want generated lane %q", m.Spec.Async, want)
	}
}

func TestNonLaneEgressUntouched(t *testing.T) {
	r := newAsyncRec()
	m := egress("normal", time.Unix(2000, 0))
	_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})
	if m.Spec.Async != nil {
		t.Fatalf("non-lane egress must not be stamped: %+v", m.Spec.Async)
	}
}

// A poll lane (Type ends in "Poll") sets Async.Poll and leaves the mock's base
// kind (Http) unchanged — poll-ness is Async.Poll, not a Kind. This is the
// first (and only) BeforeMockInsert call for the lane on a fresh recorder, so
// it takes the "first value" branch (epoch-0) regardless of timestamps.
func TestPollLaneStampsPollMeta(t *testing.T) {
	lane := models.AsyncLane{Type: "httpPoll", Match: map[string]string{"x": "y"}}
	r := NewAsyncRecorder(zap.NewNop(), []models.AsyncLane{lane},
		map[string]async.AsyncParser{"http": laneStub{}}) // keyed by BaseType

	m := egress("lane", time.Unix(1000, 0))
	m.Kind = models.HTTP
	_ = r.BeforeMockInsert(context.Background(), &MockContext{Mock: m})

	a := m.Spec.Async
	if a == nil || !a.Poll {
		t.Fatalf("poll lane must set Async.Poll: %+v", a)
	}
	if m.Kind != models.HTTP {
		t.Fatalf("poll-lane mock kind = %q want Http (poll-ness is not a kind)", m.Kind)
	}
}

// TestAsyncPollMockExcludedFromPerTestMapping pins the invariant that an async
// mock — including a held poll delivery (Async.Poll=true, kind still Http) —
// never appears in a testcase's per-test mock mapping. resolveMappingEntries
// excludes purely on the async marker (asyncMockIDs), never on Kind, so this
// must hold. It pins the seam at pkg/service/record/record.go's Mock-loop
// goroutine (`if mock.Spec.Async != nil` stores the tempID into asyncMockIDs)
// feeding resolveMappingEntries. That full wiring lives inside Recorder.Start,
// which requires a live agent connection, so this test reaches
// resolveMappingEntries directly and reconstructs the Mock-loop's asyncMockIDs
// bookkeeping by hand — noted here as the reachability limit.
func TestAsyncPollMockExcludedFromPerTestMapping(t *testing.T) {
	lane := models.AsyncLane{Type: "httpPoll", Match: map[string]string{"x": "y"}}
	rec := NewAsyncRecorder(zap.NewNop(), []models.AsyncLane{lane},
		map[string]async.AsyncParser{"http": laneStub{}})

	pollMock := egress("lane", time.Unix(1000, 0))
	pollMock.Name = "poll-mock-1"
	pollMock.Kind = models.HTTP
	pollMock.Spec.ReqTimestampMock = time.Unix(999, 0)
	_ = rec.BeforeMockInsert(context.Background(), &MockContext{Mock: pollMock})

	if pollMock.Spec.Async == nil || !pollMock.Spec.Async.Poll {
		t.Fatalf("setup: expected poll mock stamped async+poll, got %+v", pollMock.Spec.Async)
	}
	if pollMock.Kind != models.HTTP {
		t.Fatalf("setup: poll mock keeps kind Http (poll-ness is not a kind), got %q", pollMock.Kind)
	}

	// Mirror record.go's Mock-loop bookkeeping: every mock lands in
	// correlationMap, but only async ones (Spec.Async != nil) also land in
	// asyncMockIDs. An ordinary sync mock gets no asyncMockIDs entry.
	var correlationMap, asyncMockIDs sync.Map
	correlationMap.Store(pollMock.Name, models.MockEntry{Name: pollMock.Name, Kind: string(pollMock.Kind)})
	asyncMockIDs.Store(pollMock.Name, struct{}{})

	const syncMockName = "sync-mock-1"
	correlationMap.Store(syncMockName, models.MockEntry{Name: syncMockName, Kind: string(models.HTTP)})

	r := &Recorder{logger: zap.NewNop()}
	mapping := models.TestMockMapping{TestName: "T1", MockIDs: []string{pollMock.Name, syncMockName}}
	got, _, _ := r.resolveMappingEntries(mapping, &correlationMap, &asyncMockIDs, &droppedMockSet{}, nil)

	for _, e := range got {
		if e.Name == pollMock.Name {
			t.Fatalf("poll mock %q must be excluded from per-test mapping, got entries: %+v", pollMock.Name, got)
		}
	}
	if len(got) != 1 || got[0].Name != syncMockName {
		t.Fatalf("expected only the sync mock in the per-test mapping, got: %+v", got)
	}
}

// --- poll value-epoch test helpers -----------------------------------------
//
// pollLane is the single httpPoll lane shared by the tests below. Its
// Match/MatchQuery mirror a realistic config-watch long-poll endpoint; the
// actual matching in this file is still driven by laneStub.MatchesLane
// (Spec.Metadata["kind"] == "lane"), so these fields document intent for
// readers rather than drive test mechanics.
var pollLane = models.AsyncLane{
	Name:       "config-watch",
	Type:       "httpPoll",
	Match:      map[string]string{"pathRegex": "^/v1/buckets/feature_flags$"},
	MatchQuery: map[string]string{"watch": "true"},
}

// newPollRecorderForTest builds an AsyncRecorder wired to the single
// pollLane above, backed by laneStub — mirroring the recorder construction
// used by TestAsyncPollMockExcludedFromPerTestMapping.
func newPollRecorderForTest(t *testing.T) *AsyncRecorder {
	t.Helper()
	return NewAsyncRecorder(zap.NewNop(), []models.AsyncLane{pollLane},
		map[string]async.AsyncParser{"http": laneStub{}})
}

// pollRespMock builds a poll-lane egress mock whose Spec.HTTPReq matches the
// lane (path /v1/buckets/feature_flags, query watch=true) and whose
// Spec.HTTPResp carries the given status/body — the VALUE laneStub's
// ResponseValueKey fingerprints for change detection.
func pollRespMock(t *testing.T, status int, body string) *models.Mock {
	t.Helper()
	return pollRespMockAt(t, status, body, 0)
}

// pollRespMockAt is pollRespMock plus an explicit Spec.ResTimestampMock (unix
// seconds), letting a test place a response's completion time relative to
// recorded testcase windows (see anchorLocked).
func pollRespMockAt(t *testing.T, status int, body string, resTsUnixSec int64) *models.Mock {
	t.Helper()
	return &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"kind": "lane"},
			HTTPReq: &models.HTTPReq{
				Method:    "GET",
				URL:       "http://svc/v1/buckets/feature_flags?watch=true",
				URLParams: map[string]string{"watch": "true"},
			},
			HTTPResp:         &models.HTTPResp{StatusCode: status, Body: body},
			ResTimestampMock: time.Unix(resTsUnixSec, 0),
		},
	}
}

// testCtxAt builds a TestCaseContext whose TestCase.HTTPReq.Timestamp is set
// to the given unix-seconds value, for feeding AfterTestCaseInsert so
// anchorLocked can resolve a position against it.
func testCtxAt(t *testing.T, name string, tsUnixSec int64) *TestCaseContext {
	t.Helper()
	return &TestCaseContext{
		TestCase: &models.TestCase{Name: name, HTTPReq: models.HTTPReq{Timestamp: time.Unix(tsUnixSec, 0)}},
	}
}

// The first poll response ever seen for a lane is never collapsed: it seeds
// the epoch timeline at AnchorPos=0 (effective from boot), regardless of any
// testcase windows recorded so far.
func TestPollFirstResponseIsEpochZero(t *testing.T) {
	rec := newPollRecorderForTest(t)
	m := pollRespMock(t, 200, `{"type":"NOT_MODIFIED"}`)
	info := &MockContext{Mock: m}
	_ = rec.BeforeMockInsert(context.Background(), info)
	if info.Skip {
		t.Fatal("first poll response must not be skipped")
	}
	if a := m.Spec.Async; a == nil || a.AnchorPos != 0 || !a.Poll {
		t.Fatalf("first response: want epoch-0 poll, got %+v", a)
	}
}

// A poll cycle whose response VALUE is unchanged from the last emitted one
// must be collapsed (Skip=true) rather than stamped as a new epoch.
func TestPollUnchangedIsCollapsed(t *testing.T) {
	rec := newPollRecorderForTest(t)
	first := pollRespMock(t, 200, `{"type":"NOT_MODIFIED"}`)
	_ = rec.BeforeMockInsert(context.Background(), &MockContext{Mock: first})
	dup := pollRespMock(t, 200, `{"type":"NOT_MODIFIED"}`)
	info := &MockContext{Mock: dup}
	_ = rec.BeforeMockInsert(context.Background(), info)
	if !info.Skip {
		t.Fatal("unchanged poll cycle must be collapsed (Skip=true)")
	}
}

// A poll response whose value CHANGED from the last emitted one must be
// emitted (never collapsed) as a new epoch anchored where it was received.
func TestPollChangeIsNewEpochAtResponsePos(t *testing.T) {
	rec := newPollRecorderForTest(t)
	// record two test windows so anchorLocked can resolve a position.
	_ = rec.AfterTestCaseInsert(context.Background(), testCtxAt(t, "test-1", 100))
	_ = rec.AfterTestCaseInsert(context.Background(), testCtxAt(t, "test-2", 200))
	first := pollRespMock(t, 200, `{"type":"NOT_MODIFIED"}`)
	_ = rec.BeforeMockInsert(context.Background(), &MockContext{Mock: first})
	changed := pollRespMockAt(t, 200, `{"version":39}`, 250) // resTs after both windows
	info := &MockContext{Mock: changed}
	_ = rec.BeforeMockInsert(context.Background(), info)
	if info.Skip {
		t.Fatal("a changed poll response must be emitted, not collapsed")
	}
	if a := changed.Spec.Async; a == nil || a.AnchorPos != 2 {
		t.Fatalf("change received after test-2: want AnchorPos=2, got %+v", a)
	}
}

// openAtStopPollMock builds a poll-lane mock whose call was still waiting for
// its first answer byte when the recording stopped (no HTTPResp, timeout fault
// with OpenAtStop).
func openAtStopPollMock(t *testing.T, tsUnixSec int64) *models.Mock {
	t.Helper()
	return &models.Mock{
		Kind: models.HTTP,
		Spec: models.MockSpec{
			Metadata: map[string]string{"kind": "lane"},
			HTTPReq: &models.HTTPReq{
				Method:    "GET",
				URL:       "http://svc/v1/buckets/feature_flags?watch=true",
				URLParams: map[string]string{"watch": "true"},
			},
			Fault:            &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"},
			ReqTimestampMock: time.Unix(tsUnixSec, 0),
			ResTimestampMock: time.Unix(tsUnixSec, 0),
		},
	}
}

// An OpenAtStop mock matching a poll lane must be left unstamped (no Spec.Async
// and no Skip) and must not mutate the lane's value/epoch state — neither when
// it is the only mock for the lane nor when a value epoch was recorded before it.
func TestPollOpenAtStopMockLeftUnstamped(t *testing.T) {
	t.Run("no prior epoch", func(t *testing.T) {
		rec := newPollRecorderForTest(t)
		open := openAtStopPollMock(t, 100)
		info := &MockContext{Mock: open}
		if err := rec.BeforeMockInsert(context.Background(), info); err != nil {
			t.Fatalf("BeforeMockInsert: %v", err)
		}
		if info.Skip {
			t.Fatal("OpenAtStop mock must not be skipped")
		}
		if open.Spec.Async != nil {
			t.Fatalf("OpenAtStop mock must be left unstamped, got Spec.Async=%+v", open.Spec.Async)
		}

		// A real response arriving afterwards must still become epoch-0 (seq 1),
		// proving the OpenAtStop mock did not seed lastKey or advance seq.
		first := pollRespMockAt(t, 200, `{"version":1}`, 150)
		firstInfo := &MockContext{Mock: first}
		if err := rec.BeforeMockInsert(context.Background(), firstInfo); err != nil {
			t.Fatalf("BeforeMockInsert(first): %v", err)
		}
		if firstInfo.Skip {
			t.Fatal("first real response must not be skipped")
		}
		if a := first.Spec.Async; a == nil || a.AnchorPos != 0 || a.Seq != 1 || !a.Poll {
			t.Fatalf("first real response: want epoch-0 seq=1 poll, got %+v", a)
		}
	})

	t.Run("after an existing value epoch", func(t *testing.T) {
		rec := newPollRecorderForTest(t)
		_ = rec.AfterTestCaseInsert(context.Background(), testCtxAt(t, "test-1", 100))

		first := pollRespMockAt(t, 200, `{"version":1}`, 50)
		firstInfo := &MockContext{Mock: first}
		if err := rec.BeforeMockInsert(context.Background(), firstInfo); err != nil {
			t.Fatalf("BeforeMockInsert(first): %v", err)
		}
		wantFirst := *first.Spec.Async

		open := openAtStopPollMock(t, 120)
		openInfo := &MockContext{Mock: open}
		if err := rec.BeforeMockInsert(context.Background(), openInfo); err != nil {
			t.Fatalf("BeforeMockInsert(open): %v", err)
		}
		if openInfo.Skip {
			t.Fatal("OpenAtStop mock must not be skipped")
		}
		if open.Spec.Async != nil {
			t.Fatalf("OpenAtStop mock must be left unstamped, got Spec.Async=%+v", open.Spec.Async)
		}
		if first.Spec.Async == nil || *first.Spec.Async != wantFirst {
			t.Fatalf("prior value epoch mutated: got %+v, want %+v", first.Spec.Async, wantFirst)
		}

		// A duplicate of the prior value is still collapsed (lastKey stayed {"version":1}).
		dup := pollRespMockAt(t, 200, `{"version":1}`, 130)
		dupInfo := &MockContext{Mock: dup}
		if err := rec.BeforeMockInsert(context.Background(), dupInfo); err != nil {
			t.Fatalf("BeforeMockInsert(dup): %v", err)
		}
		if !dupInfo.Skip {
			t.Fatal("duplicate of prior value after OpenAtStop must still be collapsed")
		}

		// A genuinely new value gets seq=2 (seq was not incremented by OpenAtStop).
		changed := pollRespMockAt(t, 200, `{"version":2}`, 140)
		changedInfo := &MockContext{Mock: changed}
		if err := rec.BeforeMockInsert(context.Background(), changedInfo); err != nil {
			t.Fatalf("BeforeMockInsert(changed): %v", err)
		}
		if changedInfo.Skip {
			t.Fatal("changed response must not be skipped")
		}
		if a := changed.Spec.Async; a == nil || a.Seq != 2 || a.AnchorPos != 1 || !a.Poll {
			t.Fatalf("changed response after OpenAtStop: want seq=2 AnchorPos=1 poll, got %+v", a)
		}
	})

	t.Run("non-poll lane", func(t *testing.T) {
		rec := newAsyncRec()
		open := egress("lane", time.Unix(100, 0))
		open.Spec.Fault = &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true}
		info := &MockContext{Mock: open}
		if err := rec.BeforeMockInsert(context.Background(), info); err != nil {
			t.Fatalf("BeforeMockInsert(non-poll): %v", err)
		}
		if info.Skip || open.Spec.Async != nil {
			t.Fatalf("non-poll OpenAtStop mock must stay unstamped and unskipped: skip=%v async=%+v", info.Skip, open.Spec.Async)
		}
	})
}

// TestInitWatchAnsweredAtOnceRecordedAsBootEpoch verifies that an init watch
// answered immediately during record (before any test case) is stamped as an
// epoch-0 poll mock (AnchorPos=0, Seq=1, Poll=true) and served immediately at
// boot on replay with its real 200 response (never a 204).
func TestInitWatchAnsweredAtOnceRecordedAsBootEpoch(t *testing.T) {
	rec := newPollRecorderForTest(t)
	initWatch := pollRespMockAt(t, 200, `{"init":"ok"}`, 10)
	info := &MockContext{Mock: initWatch}
	if err := rec.BeforeMockInsert(context.Background(), info); err != nil {
		t.Fatalf("BeforeMockInsert: %v", err)
	}
	if info.Skip {
		t.Fatal("init watch answered at once must not be skipped")
	}
	if a := initWatch.Spec.Async; a == nil || a.Lane != "config-watch" || a.AnchorPos != 0 || a.Seq != 1 || !a.Poll {
		t.Fatalf("init watch Spec.Async = %+v, want lane=config-watch AnchorPos=0 Seq=1 Poll=true", a)
	}

	lane := models.AsyncLane{Name: "config-watch", Type: "httpPoll", ThrottleMs: 10}
	eng := async.NewEngine(zap.NewNop(), []models.AsyncLane{lane}, map[string]async.AsyncParser{"http": laneStub{}})
	eng.Load([]*models.Mock{initWatch})
	got, handled, streamPresent, err := eng.Decide(context.Background(), lane, &models.Mock{})
	if err != nil || !handled || !streamPresent || got == nil || got.Spec.HTTPResp == nil || got.Spec.HTTPResp.Body != `{"init":"ok"}` {
		t.Fatalf("boot Decide = (rec=%v, handled=%v, streamPresent=%v, err=%v), want init watch body served at boot", got, handled, streamPresent, err)
	}
}
