package mock

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func TestCorrelateAndSetScopeMocks_IdleAfterWindow(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	t.Cleanup(models.RegisterIdleAfterWindow(models.HTTP, func(m *models.Mock) bool {
		f := m.FaultOf()
		return f != nil && f.Kind == models.FaultTimeout && f.AppEndedFirst && !f.AfterHead && !f.ClientClosedAt.IsZero()
	}))

	base := time.Unix(1_700_000_000, 0).UTC()
	windows := []models.ScopeWindow{
		{Name: "TestOrderList", Start: base, End: base.Add(113 * time.Millisecond), Instance: 1},
	}

	// Recorder-shaped helper: ResTimestampMock == ReqTimestampMock while
	// Fault.ClientClosedAt holds the application's close instant.
	mkMock := func(name string, reqAt, closedAt time.Time, inst uint32, appEnded bool) capturedMock {
		m := &models.Mock{
			Name:     name,
			Kind:     models.HTTP,
			Instance: inst,
			Spec: models.MockSpec{
				ReqTimestampMock: reqAt,
				ResTimestampMock: reqAt,
				HTTPReq:          &models.HTTPReq{Method: "POST", URL: "http://queue.local/"},
				HTTPResp:         &models.HTTPResp{},
				Fault:            &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: appEnded, ClientClosedAt: closedAt},
			},
		}
		return capturedOf(m)
	}

	postWindow := mkMock("mock-poll-1", base.Add(20*time.Millisecond), base.Add(11*time.Second), 1, true)
	inWindow := mkMock("mock-in-win", base.Add(10*time.Millisecond), base.Add(90*time.Millisecond), 1, true)
	noClose := mkMock("mock-no-close", base.Add(15*time.Millisecond), time.Time{}, 1, true)
	serverTimeout := mkMock("mock-srv-to", base.Add(30*time.Millisecond), base.Add(11*time.Second), 1, false)
	unattribPost := mkMock("mock-bg-unattrib", base.Add(40*time.Millisecond), base.Add(11*time.Second), 0, true)

	all := []capturedMock{postWindow, inWindow, noClose, serverTimeout, unattribPost}
	byTest := correlateScopes(windows, all)
	gotNames := map[string]bool{}
	for _, e := range byTest["TestOrderList"] {
		gotNames[e.Name] = true
	}
	if gotNames["mock-poll-1"] {
		t.Fatal("post-window AppEndedFirst mock-poll-1 must not be assigned to TestOrderList")
	}
	if !gotNames["mock-in-win"] || !gotNames["mock-no-close"] || !gotNames["mock-srv-to"] {
		t.Fatalf("expected in-window / zero-close / server-timeout mocks to stay owned; got %v", gotNames)
	}

	// Unattributed background post-window cancelled poll must not charge capture loss.
	unattrib := chargeUnattributed(windows, []capturedMock{unattribPost})
	if len(unattrib) != 0 {
		t.Fatalf("chargeUnattributed charged post-window idle poll: %+v", unattrib)
	}

	// setScopeMocks places post-window cancelled poll into worker: with Optional=true.
	startup, worker := setScopeMocks(windows, all, nil)
	if len(startup) != 0 {
		t.Fatalf("startup = %+v, want empty", startup)
	}
	workerByName := map[string]models.MockEntry{}
	for _, e := range worker {
		workerByName[e.Name] = e
	}
	if e, ok := workerByName["mock-poll-1"]; !ok || !e.Optional {
		t.Fatalf("worker[mock-poll-1] = %+v (ok=%v), want Optional=true", e, ok)
	}
	if e, ok := workerByName["mock-bg-unattrib"]; !ok || !e.Optional {
		t.Fatalf("worker[mock-bg-unattrib] = %+v (ok=%v), want Optional=true", e, ok)
	}
	if _, ok := workerByName["mock-in-win"]; ok {
		t.Fatal("in-window mock-in-win must not be moved to worker:")
	}

	// Exact boundary ClosedAt == End stays owned and charges unattributed.
	eqEnd := mkMock("mock-eq-end", base.Add(20*time.Millisecond), base.Add(113*time.Millisecond), 1, true)
	byEq := correlateScopes(windows, []capturedMock{eqEnd})
	if len(byEq["TestOrderList"]) != 1 || byEq["TestOrderList"][0].Name != "mock-eq-end" {
		t.Fatalf("ClosedAt == End must stay owned; got %+v", byEq)
	}

	// chargeUnattributed negatives must still charge capture loss.
	unattribInWin := mkMock("ua-in-win", base.Add(20*time.Millisecond), base.Add(80*time.Millisecond), 0, true)
	unattribEqEnd := mkMock("ua-eq-end", base.Add(20*time.Millisecond), base.Add(113*time.Millisecond), 0, true)
	unattribNoClose := mkMock("ua-no-close", base.Add(20*time.Millisecond), time.Time{}, 0, true)
	unattribSrvTo := mkMock("ua-srv-to", base.Add(20*time.Millisecond), base.Add(11*time.Second), 0, false)
	for _, neg := range []capturedMock{unattribInWin, unattribEqEnd, unattribNoClose, unattribSrvTo} {
		wCopy := append([]models.ScopeWindow(nil), windows...)
		if got := chargeUnattributed(wCopy, []capturedMock{neg}); len(got) != 1 {
			t.Fatalf("chargeUnattributed(%s) charged %d, want 1", neg.name, len(got))
		}
	}

	// Multi-worker isolation: Worker 1's post-window poll closing during Worker 2's
	// window is evicted from Worker 1's test AND marked Optional=true in worker:.
	multiWin := []models.ScopeWindow{
		{Name: "TestW1", Start: base, End: base.Add(1 * time.Second), Instance: 1},
		{Name: "TestW2", Start: base.Add(2 * time.Second), End: base.Add(10 * time.Second), Instance: 2},
	}
	w1Poll := mkMock("w1-poll", base.Add(500*time.Millisecond), base.Add(5*time.Second), 1, true)
	byMulti := correlateScopes(multiWin, []capturedMock{w1Poll})
	if len(byMulti["TestW1"]) != 0 || len(byMulti["TestW2"]) != 0 {
		t.Fatalf("multi-worker post-window poll assigned to test: %+v", byMulti)
	}
	_, multiWorker := setScopeMocks(multiWin, []capturedMock{w1Poll}, nil)
	if len(multiWorker) != 1 || multiWorker[0].Name != "w1-poll" || !multiWorker[0].Optional {
		t.Fatalf("multi-worker worker = %+v, want Optional w1-poll", multiWorker)
	}

	// Multi-worker gap mock: started in gap on Worker 1, closed during Worker 2's
	// window (outside Worker 1's windows) -> Optional=true via containingFor.
	w1GapPoll := mkMock("w1-gap-poll", base.Add(1500*time.Millisecond), base.Add(5*time.Second), 1, true)
	_, multiGapWorker := setScopeMocks(multiWin, []capturedMock{w1GapPoll}, nil)
	if len(multiGapWorker) != 1 || multiGapWorker[0].Name != "w1-gap-poll" || !multiGapWorker[0].Optional {
		t.Fatalf("multi-worker gap worker = %+v, want Optional w1-gap-poll", multiGapWorker)
	}

	// Single-worker cross-window: poll started in TestA [0s,1s] and closed at 5s
	// during TestB [2s,10s] on the same worker is evicted from TestA AND Optional=true.
	seqWin := []models.ScopeWindow{
		{Name: "TestA", Start: base, End: base.Add(1 * time.Second), Instance: 1},
		{Name: "TestB", Start: base.Add(2 * time.Second), End: base.Add(10 * time.Second), Instance: 1},
	}
	seqPoll := mkMock("seq-poll", base.Add(500*time.Millisecond), base.Add(5*time.Second), 1, true)
	_, seqWorker := setScopeMocks(seqWin, []capturedMock{seqPoll}, nil)
	if len(seqWorker) != 1 || seqWorker[0].Name != "seq-poll" || !seqWorker[0].Optional {
		t.Fatalf("single-worker cross-window worker = %+v, want Optional seq-poll", seqWorker)
	}

	// boots.go classify: both app-start path (with ref) and no-start path (empty ref)
	// must route post-window IdleAfterWindow polls to boots instead of tests.
	t.Run("boots_classify_routes_post_window_poll_both_with_and_without_start", func(t *testing.T) {
		starts := []models.ScopeWindow{
			{Name: "start-1", Ref: "ref-1", Dir: "/app", Start: base.Add(-2 * time.Second), Ready: base.Add(-1 * time.Second)},
		}
		suites := []models.SuiteSpan{{Dir: "/app", Start: base.Add(-2 * time.Second), End: base.Add(20 * time.Second)}}
		withStart := postWindow
		withStart.name = "mock-boot-with-start"
		withStart.ref = "ref-1"
		withoutStart := postWindow
		withoutStart.name = "mock-boot-no-start"
		withoutStart.ref = ""
		inWinStart := inWindow
		inWinStart.name = "mock-inwin-with-start"
		inWinStart.ref = "ref-1"

		plan := classify(windows, starts, suites, []capturedMock{withStart, withoutStart, inWinStart})
		if len(plan.tests["TestOrderList"]) != 1 || plan.tests["TestOrderList"][0].Name != "mock-inwin-with-start" {
			t.Fatalf("boots classify tests = %+v, want only mock-inwin-with-start", plan.tests)
		}
		if len(plan.boots) < 2 {
			t.Fatalf("boots = %+v, want both start-1 and runner boot", plan.boots)
		}
		if len(plan.boots[0].Mocks) != 1 || plan.boots[0].Mocks[0].Name != "mock-boot-with-start" {
			t.Fatalf("start-1 boot mocks = %+v, want mock-boot-with-start", plan.boots[0].Mocks)
		}
		if len(plan.boots[1].Mocks) != 1 || plan.boots[1].Mocks[0].Name != "mock-boot-no-start" {
			t.Fatalf("runner boot mocks = %+v, want mock-boot-no-start", plan.boots[1].Mocks)
		}
	})

	// KEPLOY_PROVEN unset: capturedOf must NOT set idleAfterWindow.
	t.Run("proven_unset_keeps_legacy_ownership", func(t *testing.T) {
		t.Setenv("KEPLOY_PROVEN", "")
		offPoll := mkMock("mock-proven-off", base.Add(20*time.Millisecond), base.Add(11*time.Second), 1, true)
		if offPoll.idleAfterWindow {
			t.Fatal("idleAfterWindow = true with KEPLOY_PROVEN unset, want false")
		}
		byOff := correlateScopes(windows, []capturedMock{offPoll})
		if len(byOff["TestOrderList"]) != 1 {
			t.Fatalf("with KEPLOY_PROVEN unset, mock must stay owned: %+v", byOff)
		}
	})
}

// TestIdleAfterWindow_NoMockLostAcrossMixedInstances verifies that for every
// combination of single-worker, multi-worker, and mixed instance-0/worker
// windows, every captured mock is owned by a test, placed in startup/worker,
// or charged as unattributed — never dropped and never placed in both a test
// and a set scope.
func TestIdleAfterWindow_NoMockLostAcrossMixedInstances(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "1")
	base := time.Unix(1_700_000_000, 0).UTC()
	at := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	for _, cfg := range []struct {
		name  string
		insts []uint32
	}{{"one_worker", []uint32{0}}, {"two_workers", []uint32{1, 2}}, {"mixed", []uint32{0, 1, 2}}} {
		for _, idle := range []bool{false, true} {
			for seed := int64(0); seed < 10000; seed++ {
				r := rand.New(rand.NewSource(seed))
				var ws []models.ScopeWindow
				for i := 0; i < 1+r.Intn(4); i++ {
					s := 1 + r.Intn(14)
					ws = append(ws, models.ScopeWindow{Name: fmt.Sprintf("T%d", i), Start: at(s), End: at(s + r.Intn(6)), Instance: cfg.insts[r.Intn(len(cfg.insts))]})
				}
				q := r.Intn(22)
				insts := append([]uint32{0}, cfg.insts...)
				mk := capturedMock{name: "m", ts: at(q), closedAt: at(q + r.Intn(14)), instance: insts[r.Intn(len(insts))], idleAfterWindow: idle}
				in := 0
				for _, es := range correlateScopes(ws, []capturedMock{mk}) {
					in += len(es)
				}
				st, wk := setScopeMocks(ws, []capturedMock{mk}, nil)
				set := len(st) + len(wk)
				ch := len(chargeUnattributed(slices.Clone(ws), []capturedMock{mk}))
				if in+set == 0 && ch == 0 {
					t.Fatalf("%s idle=%v seed=%d: mock lost (inst=%d ts=%d close=%d ws=%+v)",
						cfg.name, idle, seed, mk.instance, mk.ts.Sub(base)/time.Second, mk.closedAt.Sub(base)/time.Second, ws)
				}
				if in+set > 1 {
					t.Fatalf("%s idle=%v seed=%d: mock in both test and set scope (in=%d set=%d)", cfg.name, idle, seed, in, set)
				}
			}
		}
	}
}
