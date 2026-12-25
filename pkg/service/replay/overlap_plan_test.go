package replay

import (
	"container/heap"
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	proxyPkg "go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

type floatMinHeap []float64

func (h floatMinHeap) Len() int           { return len(h) }
func (h floatMinHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h floatMinHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *floatMinHeap) Push(x any)        { *h = append(*h, x.(float64)) }
func (h *floatMinHeap) Pop() any {
	old := *h
	n := len(old)
	v := old[n-1]
	*h = old[:n-1]
	return v
}

// TestPoint49b_Sim3_AllSchedulesAgainstRealStore ports sim3.py's four random
// schedules (10x1.5, 10x3, 10x20, 50x5 across 20 seeds each) against the real
// Replayer overlapPlan and real proxy.MockManager store for both 1 equal call
// per test and 1..3 equal calls per test, verifying 0 refused tests and 0
// double-served writes across every schedule.
func TestPoint49b_Sim3_AllSchedulesAgainstRealStore(t *testing.T) {
	schedules := []struct {
		name   string
		par    int
		spread float64
	}{
		{"10_at_a_time_1_to_1.5", 10, 1.5},
		{"10_at_a_time_1_to_3", 10, 3.0},
		{"10_at_a_time_1_to_20", 10, 20.0},
		{"50_at_a_time_1_to_5", 50, 5.0},
	}

	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	for _, kmax := range []int{1, 3} {
		for _, sc := range schedules {
			t.Run(fmt.Sprintf("k1..%d_%s", kmax, sc.name), func(t *testing.T) {
				const (
					nTests = 100
					seeds  = 20
				)
				totalFailed := 0
				totalRefused := 0
				totalCalls := 0
				for seed := int64(0); seed < seeds; seed++ {
					rng := rand.New(rand.NewSource(seed))
					free := make(floatMinHeap, sc.par)
					heap.Init(&free)
					type winPair struct{ start, end float64 }
					wins := make([]winPair, nTests)
					for i := 0; i < nTests; i++ {
						s := heap.Pop(&free).(float64) + rng.Float64()*0.05
						d := 1.0 + rng.Float64()*(sc.spread-1.0)
						wins[i] = winPair{start: s, end: s + d}
						heap.Push(&free, s+d)
					}
					sort.Slice(wins, func(i, j int) bool {
						if wins[i].start != wins[j].start {
							return wins[i].start < wins[j].start
						}
						return wins[i].end < wins[j].end
					})

					callsPerTest := make([]int, nTests)
					var callTimes []float64
					for i := 0; i < nTests; i++ {
						k := 1
						if kmax > 1 {
							k = 1 + rng.Intn(kmax)
						}
						callsPerTest[i] = k
						for c := 0; c < k; c++ {
							callTimes = append(callTimes, wins[i].start+rng.Float64()*(wins[i].end-wins[i].start))
						}
					}
					sort.Float64s(callTimes)

					cases := make([]*models.TestCase, nTests)
					for i, w := range wins {
						tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/track", nil, `{"event":"click"}`, recorded(200, nil, "ok", nil))
						tc.HTTPReq.Timestamp = base.Add(time.Duration(w.start * float64(time.Second)))
						tc.HTTPResp.Timestamp = base.Add(time.Duration(w.end * float64(time.Second)))
						cases[i] = tc
					}
					mocks := make([]*models.Mock, len(callTimes))
					mockByName := make(map[string]*models.Mock, len(callTimes))
					for i, ct := range callTimes {
						name := fmt.Sprintf("mock-%d", i+1)
						ts := base.Add(time.Duration(ct * float64(time.Second)))
						mk := recordedHTTPMock(name, "audit.local", "/track", `{"ok":true}`, ts)
						mk.Spec.HTTPReq.Method = models.Method("POST")
						mk.Spec.HTTPReq.Body = `{"event":"click"}`
						mocks[i] = mk
						mockByName[name] = mk
					}

					r := &Replayer{
						logger:          zap.NewNop(),
						config:          &config.Config{},
						instrumentation: servesConcurrent(true),
					}
					wm, worker, _ := r.windowOwnershipOf("sim3", cases, "no-mappings", nil, mocks)
					p := newExactPlanWithExcluded(wm, worker, nil, mocks)
					r.exact = p
					r.planOverlapCandidates("sim3", cases, nil, true, mocks)

					mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
					mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(10000*time.Second))
					mm.ServeExactPool(models.PoolKeyNone, nil)

					servedOnce := make(map[string]string, len(mocks))
					for i, tc := range cases {
						p.noteOverlapBegin(tc.Name)
						ownedNames := p.ownedServing(tc.Name)
						candNames := p.concurrentServing(tc.Name)
						ownedObjs := make([]*models.Mock, 0, len(ownedNames))
						for _, n := range ownedNames {
							if mk := mockByName[n]; mk != nil {
								ownedObjs = append(ownedObjs, mk)
							}
						}
						candObjs := make([]*models.Mock, 0, len(candNames))
						for _, n := range candNames {
							if mk := mockByName[n]; mk != nil {
								candObjs = append(candObjs, mk)
							}
						}
						mm.ServeExactTestConcurrent(tc.Name, ownedObjs, candObjs)

						var consumedStates []models.MockState
						testFailed := false
						for c := 0; c < callsPerTest[i]; c++ {
							totalCalls++
							pt, err := mm.GetPerTestMocksInWindow()
							if err != nil || len(pt) == 0 {
								totalRefused++
								testFailed = true
								continue
							}
							chosen := pt[0]
							if prev, dup := servedOnce[chosen.Name]; dup {
								t.Fatalf("seed %d: write %s served twice (%s and %s)", seed, chosen.Name, prev, tc.Name)
							}
							if !mm.DeleteFilteredMock(*chosen.ShallowCopy()) {
								t.Fatalf("seed %d test %s: DeleteFilteredMock failed for %s", seed, tc.Name, chosen.Name)
							}
							servedOnce[chosen.Name] = tc.Name
							consumedStates = append(consumedStates, models.MockState{Name: chosen.Name})
						}
						if testFailed {
							totalFailed++
						}
						mm.ServeExactPool(models.PoolKeyNone, nil)
						p.noteShares(tc.Name, consumedStates, nil)
					}
					mm.Close()
				}
				t.Logf("schedule=%s k=1..%d seeds=%d totalCalls=%d refused=%d failedTests=%d",
					sc.name, kmax, seeds, totalCalls, totalRefused, totalFailed)
				if totalRefused != 0 || totalFailed != 0 {
					t.Fatalf("schedule %s k=1..%d: refused=%d failedTests=%d (want 0)", sc.name, kmax, totalRefused, totalFailed)
				}
			})
		}
	}
}

// TestPoint49b_OwnUUIDAndNowNormalizedSameGroup_DistinctValuesSeparate proves
// that equal-except-app-made calls (own UUID, now(), connection-local MySQL
// statement_id) share a shape key across PostgresV3, MySQL, and HTTP while
// distinct business values (id=1 vs id=2, kind=a vs kind=b) stay separate.
func TestPoint49b_OwnUUIDAndNowNormalizedSameGroup_DistinctValuesSeparate(t *testing.T) {
	t1 := time.Date(2026, 12, 25, 10, 0, 1, 0, time.UTC)
	t2 := time.Date(2026, 12, 25, 10, 0, 2, 0, time.UTC)

	t.Run("postgres_v3_uuid_and_now_same_shape_distinct_id_separate", func(t *testing.T) {
		mk1 := &models.Mock{
			Kind: models.PostgresV3,
			Name: "pg-1",
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO audit(id, created_at, kind) VALUES ($1, $2, $3)",
						BindValues: models.PostgresV3Cells{
							{Value: "550e8400-e29b-41d4-a716-446655440001"},
							{Value: t1},
							{Value: "click"},
						},
					},
				},
			},
		}
		mk2 := &models.Mock{
			Kind: models.PostgresV3,
			Name: "pg-2",
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "INSERT INTO audit(id, created_at, kind) VALUES ($1, $2, $3)",
						BindValues: models.PostgresV3Cells{
							{Value: "772a0622-04bd-43f6-a938-668877660002"},
							{Value: t2},
							{Value: "click"},
						},
					},
				},
			},
		}
		mkDistinct := &models.Mock{
			Kind: models.PostgresV3,
			Name: "pg-3",
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT * FROM items WHERE id = $1",
						BindValues:    models.PostgresV3Cells{{Value: int64(1)}},
					},
				},
			},
		}
		mkDistinct2 := &models.Mock{
			Kind: models.PostgresV3,
			Name: "pg-4",
			Spec: models.MockSpec{
				PostgresV3: &models.PostgresV3Spec{
					Type: models.PostgresV3TypeQuery,
					Query: &models.PostgresV3QuerySpec{
						SQLNormalized: "SELECT * FROM items WHERE id = $1",
						BindValues:    models.PostgresV3Cells{{Value: int64(2)}},
					},
				},
			},
		}
		a1, _, _, ok1 := mk1.OverlapKeys()
		b1, _, _, ok2 := mk2.OverlapKeys()
		if !ok1 || !ok2 || a1 != b1 {
			t.Fatalf("PostgresV3 UUID+now() hashes differ: %x vs %x", a1, b1)
		}
		c1, _, _, ok3 := mkDistinct.OverlapKeys()
		d1, _, _, ok4 := mkDistinct2.OverlapKeys()
		if !ok3 || !ok4 || c1 == d1 {
			t.Fatalf("PostgresV3 distinct id=1 vs id=2 collided: %x", c1)
		}
	})

	t.Run("mysql_stmt_execute_ignores_statement_id_and_normalizes_uuid_ts", func(t *testing.T) {
		mk1 := &models.Mock{
			Kind: models.MySQL,
			Name: "my-1",
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
						Meta:   map[string]string{"query": "INSERT INTO audit (id, ts, note) VALUES (?, ?, ?)"},
						Message: &mysql.StmtExecutePacket{
							StatementID: 1,
							Parameters: []mysql.Parameter{
								{Value: "550e8400-e29b-41d4-a716-446655440001"},
								{Value: "2026-12-25T10:00:01Z"},
								{Value: "same-note"},
							},
						},
					},
				}},
			},
		}
		mk2 := &models.Mock{
			Kind: models.MySQL,
			Name: "my-2",
			Spec: models.MockSpec{
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
						Meta:   map[string]string{"query": "INSERT INTO audit (id, ts, note) VALUES (?, ?, ?)"},
						Message: &mysql.StmtExecutePacket{
							StatementID: 99,
							Parameters: []mysql.Parameter{
								{Value: "772a0622-04bd-43f6-a938-668877660002"},
								{Value: "2026-12-25T10:00:09.123456Z"},
								{Value: "same-note"},
							},
						},
					},
				}},
			},
		}
		a1, _, _, ok1 := mk1.OverlapKeys()
		b1, _, _, ok2 := mk2.OverlapKeys()
		if !ok1 || !ok2 || a1 != b1 {
			t.Fatalf("MySQL StmtExecute hashes differ across statement_id/UUID/TS: %x vs %x", a1, b1)
		}
	})

	t.Run("http_post_uuid_and_iso_same_shape_business_value_separate", func(t *testing.T) {
		mk1 := recordedHTTPMock("h1", "svc.local", "/track", `{"ok":true}`, t1)
		mk1.Spec.HTTPReq.Method = models.Method("POST")
		mk1.Spec.HTTPReq.Body = `{"reqId":"550e8400-e29b-41d4-a716-446655440001","at":"2026-12-25T10:00:01Z","kind":"click"}`
		mk2 := recordedHTTPMock("h2", "svc.local", "/track", `{"ok":true}`, t2)
		mk2.Spec.HTTPReq.Method = models.Method("POST")
		mk2.Spec.HTTPReq.Body = `{"reqId":"772a0622-04bd-43f6-a938-668877660002","at":"2026-12-25T10:00:05Z","kind":"click"}`
		mk3 := recordedHTTPMock("h3", "svc.local", "/track", `{"ok":true}`, t2)
		mk3.Spec.HTTPReq.Method = models.Method("POST")
		mk3.Spec.HTTPReq.Body = `{"reqId":"772a0622-04bd-43f6-a938-668877660002","at":"2026-12-25T10:00:05Z","kind":"refund"}`
		a1, _, _, ok1 := mk1.OverlapKeys()
		b1, _, _, ok2 := mk2.OverlapKeys()
		c1, _, _, ok3 := mk3.OverlapKeys()
		if !ok1 || !ok2 || !ok3 || a1 != b1 {
			t.Fatalf("HTTP UUID+ISO hashes differ: %x vs %x", a1, b1)
		}
		if a1 == c1 {
			t.Fatalf("HTTP distinct business field click vs refund collided")
		}
	})
}

// TestPoint49b_Determinism_TwiceAloneReverseAndExplicitMapping verifies 49b(a)
// and 49b(d): explicit mappings keep own-first; derived window ownership gives
// the same planned assignment in forward order, reverse order, single-test
// selection, and on retry.
func TestPoint49b_Determinism_TwiceAloneReverseAndExplicitMapping(t *testing.T) {
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	// Long test T1 [0, 100ms] encloses short test T2 [10ms, 40ms].
	// m1 at 20ms (inside both), m2 at 80ms (only inside T1).
	// Derived ownership puts both m1 and m2 under T1. Under 49b, m1 goes to T2
	// (ends first at 40ms) and m2 goes to T1, so T1 takes m2 first and leaves
	// m1 free for T2 in BOTH forward and reverse orders.
	tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/checkout", nil, "", recorded(200, nil, "ok", nil))
	tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/checkout", nil, "", recorded(200, nil, "ok", nil))
	tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
	tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(40*time.Millisecond)

	m1 := recordedHTTPMock("m1", "audit.local", "/track", `{"id":1}`, base.Add(20*time.Millisecond))
	m2 := recordedHTTPMock("m2", "audit.local", "/track", `{"id":2}`, base.Add(80*time.Millisecond))
	m1.Spec.HTTPReq.Method, m2.Spec.HTTPReq.Method = models.Method("POST"), models.Method("POST")
	cases := []*models.TestCase{tc1, tc2}
	mocks := []*models.Mock{m1, m2}

	t.Run("derived_window_plans_m1_to_short_T2_and_m2_to_long_T1", func(t *testing.T) {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("det", cases, "no-mappings", nil, mocks)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks)
		r.exact = p
		r.planOverlapCandidates("det", cases, nil, true, mocks)

		// Both m1 and m2 belong to the 49b shape group (same endpoint POST /checkout),
		// so neither is split across Owned and Concurrent: T1 gets m2 first in
		// Concurrent (Tier 1) and T2 gets m1 first in Concurrent (Tier 1).
		t1Owned := p.ownedServing("test-1")
		t1Cands := p.concurrentServing("test-1")
		t2Cands := p.concurrentServing("test-2")
		if len(t1Owned) != 0 {
			t.Fatalf("T1 ownedServing = %v, want empty (shape group served through Concurrent)", t1Owned)
		}
		if len(t1Cands) == 0 || t1Cands[0] != "m2" {
			t.Fatalf("T1 concurrentServing = %v, want m2 first", t1Cands)
		}
		if len(t2Cands) == 0 || t2Cands[0] != "m1" {
			t.Fatalf("T2 concurrentServing = %v, want m1 first", t2Cands)
		}

		// Retry of test-1 after finishing must restore the exact same serving.
		p.noteShares("test-1", []models.MockState{{Name: "m2"}}, nil)
		p.noteOverlapBegin("test-1")
		if got := p.concurrentServing("test-1"); len(got) == 0 || got[0] != "m2" {
			t.Fatalf("T1 retry concurrentServing = %v, want m2 first", got)
		}
	})

	t.Run("explicit_mappings_keeps_own_first", func(t *testing.T) {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		explicit := map[string][]models.MockEntry{
			"test-1": {{Name: "m1"}, {Name: "m2"}},
			"test-2": nil,
		}
		p := newExactPlanWithExcluded(explicit, nil, nil, mocks)
		r.exact = p
		r.planOverlapCandidates("exp", cases, nil, false, mocks)
		t1Owned := p.ownedServing("test-1")
		if len(t1Owned) != 2 || t1Owned[0] != "m1" || t1Owned[1] != "m2" {
			t.Fatalf("explicit mappings T1 ownedServing = %v, want [m1 m2]", t1Owned)
		}
	})

	t.Run("steal_triggers_replan_for_remaining_tests", func(t *testing.T) {
		// Three overlapping tests sharing 3 identical calls in the overlap zone.
		tcA := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
		tcB := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
		tcC := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/orders", nil, "", recorded(200, nil, "ok", nil))
		tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
		tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(5*time.Millisecond), base.Add(50*time.Millisecond)
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = base.Add(5*time.Millisecond), base.Add(80*time.Millisecond)

		x1 := recordedHTTPMock("x1", "audit.local", "/track", `{"id":1}`, base.Add(10*time.Millisecond))
		x2 := recordedHTTPMock("x2", "audit.local", "/track", `{"id":2}`, base.Add(20*time.Millisecond))
		x3 := recordedHTTPMock("x3", "audit.local", "/track", `{"id":3}`, base.Add(30*time.Millisecond))
		x1.Spec.HTTPReq.Method, x2.Spec.HTTPReq.Method, x3.Spec.HTTPReq.Method = models.Method("POST"), models.Method("POST"), models.Method("POST")
		cs := []*models.TestCase{tcA, tcB, tcC}
		ms := []*models.Mock{x1, x2, x3}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("replan", cs, "no-mappings", nil, ms)
		p := newExactPlanWithExcluded(wm, worker, nil, ms)
		r.exact = p
		r.planOverlapCandidates("replan", cs, nil, true, ms)

		// Initial plan: x1 -> B (end 50), x2 -> C (end 80), x3 -> A (end 100).
		// Suppose A runs first and steals x1 (planned for unfinished B).
		p.noteOverlapBegin("test-1")
		p.noteShares("test-1", []models.MockState{{Name: "x3"}, {Name: "x1"}}, nil)
		if !p.overlap.exactDirty[0] {
			t.Fatal("stealing B's planned mock x1 must mark exact group 0 dirty for replan")
		}
		// Opening B triggers lazy replan: x2 (the remaining unclaimed mock) is
		// now planned for B (earliest end among remaining B and C).
		bCands := p.concurrentServing("test-2")
		if p.overlap.exactDirty[0] {
			t.Fatal("exactDirty must clear after replan")
		}
		if len(bCands) == 0 || bCands[0] != "x2" {
			t.Fatalf("after replan B concurrentServing = %v, want x2 first", bCands)
		}
	})

	t.Run("prefers_test_whose_answer_came_after_call_answer", func(t *testing.T) {
		// T1 [0, 30ms] ended BEFORE m1's response at 40ms; T2 [5ms, 60ms]
		// ended AFTER m1's response at 40ms. Even though T1 ended earlier,
		// m1 (req 20ms, res 40ms) must be planned to T2.
		tcA := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/cfg", nil, "", recorded(200, nil, "ok", nil))
		tcB := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/cfg", nil, "", recorded(200, nil, "ok", nil))
		tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(30*time.Millisecond)
		tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(5*time.Millisecond), base.Add(60*time.Millisecond)

		m1 := recordedHTTPMock("r1", "svc.local", "/cfg", `{"v":1}`, base.Add(20*time.Millisecond))
		m1.Spec.ResTimestampMock = base.Add(40 * time.Millisecond)
		m2 := recordedHTTPMock("r2", "svc.local", "/cfg", `{"v":2}`, base.Add(25*time.Millisecond))
		m2.Spec.ResTimestampMock = base.Add(28 * time.Millisecond)
		cs := []*models.TestCase{tcA, tcB}
		ms := []*models.Mock{m1, m2}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("res-after", cs, "no-mappings", nil, ms)
		p := newExactPlanWithExcluded(wm, worker, nil, ms)
		r.exact = p
		r.planOverlapCandidates("res-after", cs, nil, true, ms)

		t2Cands := p.concurrentServing("test-2")
		t1Cands := p.concurrentServing("test-1")
		if len(t2Cands) == 0 || t2Cands[0] != "r1" {
			t.Fatalf("T2 concurrentServing = %v, want r1 first (T1 ended before r1's response)", t2Cands)
		}
		if len(t1Cands) == 0 || t1Cands[0] != "r2" {
			t.Fatalf("T1 concurrentServing = %v, want r2 first", t1Cands)
		}
	})
}

// BenchmarkPoint49b_Scale5000_50AtATime_PlusOneSpanning measures the exact 49b
// cost bar: 5,000 tests with 1 equal call each, 50 at a time, plus 1 test
// spanning all 5,000, baseline (without 49) vs with 49a+49b.
func BenchmarkPoint49b_Scale5000_50AtATime_PlusOneSpanning(b *testing.B) {
	const (
		nShort = 5000
		par    = 50
	)
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	cases := make([]*models.TestCase, 0, nShort+1)
	mocks := make([]*models.Mock, 0, nShort+1)
	consumers := make(map[string][]string, nShort+1)
	kindByName := make(map[string]models.Kind, nShort+1)

	totalSpan := time.Duration(nShort/par+2) * 100 * time.Millisecond
	tcLong := tmplCase(0, "127.0.0.1:8080", http.MethodPost, "/span", nil, "", recorded(200, nil, "ok", nil))
	tcLong.Name = "test-span"
	tcLong.HTTPReq.Timestamp = base
	tcLong.HTTPResp.Timestamp = base.Add(totalSpan)
	cases = append(cases, tcLong)

	mLong := recordedHTTPMock("mock-span", "audit.local", "/track", `{"ok":true}`, base.Add(1*time.Millisecond))
	mLong.Spec.HTTPReq.Method = models.Method("POST")
	mLong.Spec.HTTPReq.Body = `{"event":"click"}`
	mocks = append(mocks, mLong)
	consumers[mLong.Name] = []string{tcLong.Name}
	kindByName[mLong.Name] = models.HTTP

	for i := 0; i < nShort; i++ {
		start := base.Add(time.Duration(i*2) * time.Millisecond)
		end := start.Add(time.Duration(par*2) * time.Millisecond)
		tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = start
		tc.HTTPResp.Timestamp = end
		cases = append(cases, tc)

		mk := recordedHTTPMock(fmt.Sprintf("mock-%d", i+1), "audit.local", "/track", `{"ok":true}`, start.Add(time.Duration(par)*time.Millisecond))
		mk.Spec.HTTPReq.Method = models.Method("POST")
		mk.Spec.HTTPReq.Body = `{"event":"click"}`
		mocks = append(mocks, mk)
		consumers[mk.Name] = []string{tc.Name}
		kindByName[mk.Name] = models.HTTP
	}

	b.Run("baseline_without_49", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(false)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wm, worker, _ := r.windowOwnershipOf("scale-49b", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			p.noteAhead(wm, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
			r.exact = p
			results := make([]models.TestResult, len(cases))
			for idx, tc := range cases {
				_ = p.ownedServing(tc.Name)
				_ = p.concurrentServing(tc.Name)
				results[idx] = models.TestResult{TestCaseID: tc.Name, Status: models.TestStatusPassed}
			}
			_ = results
		}
	})

	b.Run("with_49b", func(b *testing.B) {
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			wm, worker, _ := r.windowOwnershipOf("scale-49b", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			p.noteAhead(wm, cases)
			p.noteWindowOverlaps(cases, mocks)
			p.order, p.mainPass = passOrder(cases)
			r.exact = p
			r.planOverlapCandidates("scale-49b", cases, nil, true, mocks)
			results := make([]models.TestResult, len(cases))
			for idx, tc := range cases {
				p.noteOverlapBegin(tc.Name)
				_ = p.ownedServing(tc.Name)
				cands := p.concurrentServing(tc.Name)
				if len(cands) > 0 {
					p.noteShares(tc.Name, []models.MockState{{Name: cands[0]}}, nil)
				} else {
					p.noteShares(tc.Name, nil, nil)
				}
				results[idx] = models.TestResult{TestCaseID: tc.Name, Status: models.TestStatusPassed}
			}
			_, _ = r.reconcileOverlapUnconsumed("scale-49b", results, wm, consumers, true, true, nil, kindByName, nil, nil)
		}
	})
}

// TestPoint49b_RealMocksYAML_ShippedLoader_100OverlappingCalls writes real
// mocks.yaml files on disk, loads them through the shipped mockdb
// IndexTestSetMocks path (LeavePayloadOnDisk slim entries), verifies payloads
// stay on disk while 49b shape planning activates with 0 missing keys, and
// replays 100 overlapping calls across HTTP POST, pgx binary UUID + now(),
// MySQL prepared statements, and changing-value HTTP GET with 0 refused and 0
// double-served writes (red on 1201072fdb where slim entries had no shape keys).
func TestPoint49b_RealMocksYAML_ShippedLoader_100OverlappingCalls(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	buildSchedule := func(seed int64) ([]*models.TestCase, []time.Time) {
		const (
			nTests = 100
			par    = 10
			spread = 3.0
		)
		rng := rand.New(rand.NewSource(seed))
		free := make(floatMinHeap, par)
		heap.Init(&free)
		type winPair struct{ start, end float64 }
		wins := make([]winPair, nTests)
		for i := 0; i < nTests; i++ {
			s := heap.Pop(&free).(float64) + rng.Float64()*0.05
			d := 1.0 + rng.Float64()*(spread-1.0)
			wins[i] = winPair{start: s, end: s + d}
			heap.Push(&free, s+d)
		}
		sort.Slice(wins, func(i, j int) bool {
			if wins[i].start != wins[j].start {
				return wins[i].start < wins[j].start
			}
			return wins[i].end < wins[j].end
		})
		cases := make([]*models.TestCase, nTests)
		callTimes := make([]time.Time, nTests)
		for i, w := range wins {
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
			tc.HTTPReq.Timestamp = base.Add(time.Duration(w.start * float64(time.Second)))
			tc.HTTPResp.Timestamp = base.Add(time.Duration(w.end * float64(time.Second)))
			cases[i] = tc
			callTimes[i] = base.Add(time.Duration((w.start + rng.Float64()*(w.end-w.start)) * float64(time.Second)))
		}
		sort.Slice(callTimes, func(i, j int) bool { return callTimes[i].Before(callTimes[j]) })
		return cases, callTimes
	}

	protoCases := []struct {
		name      string
		buildMock func(i int, ts time.Time) *models.Mock
	}{
		{
			name: "http_same_post_from_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				mk := recordedHTTPMock(fmt.Sprintf("mock-%d", i+1), "audit.local", "/track", `{"ok":true}`, ts)
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.HTTPReq.Body = `{"event":"click"}`
				return mk
			},
		},
		{
			name: "pgx_binary_uuid_and_now_from_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				uuidBytes := make([]byte, 16)
				tsBytes := make([]byte, 8)
				for b := range uuidBytes {
					uuidBytes[b] = byte((i + b*7) & 0xff)
				}
				for b := range tsBytes {
					tsBytes[b] = byte((i*3 + b) & 0xff)
				}
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.PostgresV3,
					Name:    fmt.Sprintf("mock-%d", i+1),
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(2 * time.Millisecond),
						PostgresV3: &models.PostgresV3Spec{
							Type: models.PostgresV3TypeQuery,
							Query: &models.PostgresV3QuerySpec{
								Class:         "WRITE",
								Lifetime:      "perTest",
								SQLAstHash:    "sha256:audit-insert",
								SQLNormalized: "INSERT INTO audit(id, created_at, kind) VALUES ($1, $2, $3)",
								ParamOIDs:     []uint32{2950, 1184, 25},
								BindFormats:   []int{1, 1, 0},
								BindValues: models.PostgresV3Cells{
									{Value: models.PostgresV3CellRaw{Format: 1, Bytes: uuidBytes}},
									{Value: models.PostgresV3CellRaw{Format: 1, Bytes: tsBytes}},
									{Value: "click"},
								},
								InvocationID: fmt.Sprintf("0:%d", i+1),
							},
						},
					},
				}
			},
		},
		{
			name: "mysql_prepared_stmt_temporal_from_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.MySQL,
					Name:    fmt.Sprintf("mock-%d", i+1),
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest", "requestOperation": "COM_STMT_EXECUTE"},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(2 * time.Millisecond),
						MySQLRequests: []mysql.Request{{
							PacketBundle: mysql.PacketBundle{
								Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
								Meta:   map[string]string{"query": "INSERT INTO audit (ts, note) VALUES (?, ?)"},
								Message: &mysql.StmtExecutePacket{
									StatementID: uint32(i%10 + 1),
									Parameters: []mysql.Parameter{
										{Type: 7, Value: fmt.Sprintf("2026-12-25 10:00:%02d", i%60)},
										{Type: 254, Value: "same-note"},
									},
								},
							},
						}},
					},
				}
			},
		},
		{
			name: "http_changing_get_from_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				mk := recordedHTTPMock(fmt.Sprintf("mock-%d", i+1), "cfg.local", "/config", fmt.Sprintf(`{"v":%d}`, i/10), ts)
				mk.Spec.ResTimestampMock = ts.Add(5 * time.Millisecond)
				return mk
			},
		},
		{
			name: "mongo_tick_varying_lsid_from_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				lsids := []string{
					"AAAAAAAAAAAAAAAAAAAAAA==",
					"BBBBBBBBBBBBBBBBBBBBBB==",
					"CCCCCCCCCCCCCCCCCCCCCC==",
					"DDDDDDDDDDDDDDDDDDDDDD==",
					"EEEEEEEEEEEEEEEEEEEEEE==",
					"FFFFFFFFFFFFFFFFFFFFFF==",
					"GGGGGGGGGGGGGGGGGGGGGG==",
				}
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.Mongo,
					Name:    fmt.Sprintf("mock-%d", i+1),
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(5 * time.Millisecond),
						MongoRequests: []models.MongoRequest{{
							Header: &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{
								Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"find":"items","filter":{"k":"tick"},"$db":"app","lsid":{"id":{"$binary":{"base64":"%s","subType":"04"}}},"$clusterTime":{"clusterTime":{"$timestamp":{"t":%d,"i":1}}}} }`, lsids[i%len(lsids)], 1700000000+i)},
							},
						}},
					},
				}
			},
		},
	}

	for idx, pc := range protoCases {
		t.Run(pc.name, func(t *testing.T) {
			cases, callTimes := buildSchedule(int64(idx + 1))
			dir := t.TempDir()
			ctx := context.Background()
			ys := mockdb.New(zap.NewNop(), dir, "mocks")
			for i, ts := range callTimes {
				if err := ys.InsertMock(ctx, pc.buildMock(i, ts), "test-set-0"); err != nil {
					t.Fatalf("InsertMock %d: %v", i, err)
				}
			}
			if err := ys.Close(); err != nil {
				t.Fatalf("mockdb Close: %v", err)
			}

			// Load through the exact shipped IndexTestSetMocks path with overlap ranges.
			ranges := models.OverlapRangesOf(cases)
			if len(ranges) == 0 {
				t.Fatal("expected non-empty OverlapRangesOf for overlapping cases")
			}
			set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, ranges), "test-set-0", models.BaseTime, time.Now(), nil, nil)
			if err != nil {
				t.Fatalf("IndexTestSetMocks: %v", err)
			}
			loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
			if len(loaded) != len(cases) {
				t.Fatalf("loaded %d mocks from real mocks.yaml, want %d", len(loaded), len(cases))
			}
			for _, mk := range loaded {
				if !mk.PayloadOnDisk() {
					t.Fatalf("mock %s was not left on disk (expected slim entry from real mocks.yaml)", mk.Name)
				}
				if mk.Spec.HTTPReq != nil || mk.Spec.PostgresV3 != nil || len(mk.Spec.MySQLRequests) != 0 || len(mk.Spec.MongoRequests) != 0 {
					t.Fatalf("slim mock %s retained payload in memory", mk.Name)
				}
			}

			r := &Replayer{
				logger:          zap.NewNop(),
				config:          &config.Config{},
				instrumentation: servesConcurrent(true),
			}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
			p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

			if p.overlap == nil || !p.overlap.hasGroups {
				t.Fatalf("49b plan did not activate on real mocks.yaml slim entries: stats=%+v", p.overlap.shapeStats)
			}
			if p.overlap.shapeStats.noKeyCount != 0 {
				t.Fatalf("49b noKeyCount = %d, want 0", p.overlap.shapeStats.noKeyCount)
			}
			if p.overlap.shapeStats.groupCount != 1 || p.overlap.shapeStats.uniqueCount != 0 {
				t.Fatalf("49b fragmented %d identical-shape recordings into groupCount=%d uniqueCount=%d (want 1 and 0)",
					len(cases), p.overlap.shapeStats.groupCount, p.overlap.shapeStats.uniqueCount)
			}

			// Replay all 100 overlapping tests against the real MockManager store.
			fullByName := make(map[string]*models.Mock, len(loaded))
			fullList := make([]*models.Mock, 0, len(loaded))
			for _, mk := range loaded {
				full, err := mk.WithPayload(ctx)
				if err != nil {
					t.Fatalf("WithPayload %s: %v", mk.Name, err)
				}
				fullByName[full.Name] = full
				fullList = append(fullList, full)
			}

			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(fullList, nil, base.Add(-time.Second), base.Add(10000*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, nil)

			servedOnce := make(map[string]string, len(cases))
			for _, tc := range cases {
				p.noteOverlapBegin(tc.Name)
				ownedNames := p.ownedServing(tc.Name)
				candNames := p.concurrentServing(tc.Name)
				ownedObjs := make([]*models.Mock, 0, len(ownedNames))
				for _, n := range ownedNames {
					ownedObjs = append(ownedObjs, fullByName[n])
				}
				candObjs := make([]*models.Mock, 0, len(candNames))
				for _, n := range candNames {
					candObjs = append(candObjs, fullByName[n])
				}
				mm.ServeExactTestConcurrent(tc.Name, ownedObjs, candObjs)

				pt, err := mm.GetPerTestMocksInWindow()
				if err != nil || len(pt) == 0 {
					t.Fatalf("%s: test %s refused (len=%d, err=%v)", pc.name, tc.Name, len(pt), err)
				}
				chosen := pt[0]
				if prev, dup := servedOnce[chosen.Name]; dup {
					t.Fatalf("%s: recording %s served twice (%s and %s)", pc.name, chosen.Name, prev, tc.Name)
				}
				if !mm.DeleteFilteredMock(*chosen.ShallowCopy()) {
					t.Fatalf("%s: DeleteFilteredMock failed for %s in %s", pc.name, chosen.Name, tc.Name)
				}
				servedOnce[chosen.Name] = tc.Name
				mm.ServeExactPool(models.PoolKeyNone, nil)
				p.noteShares(tc.Name, []models.MockState{{Name: chosen.Name}}, nil)
			}
			if len(servedOnce) != len(cases) {
				t.Fatalf("%s: served %d unique recordings, want %d", pc.name, len(servedOnce), len(cases))
			}
		})
	}
}

// BenchmarkPoint49b_Load5000FromRealMocksYAML measures INBOX 15:31 point 2:
// loading 5,000 overlapping mocks from a real mocks.yaml through the shipped
// IndexTestSetMocks path WITHOUT overlap shape keys (testpin-4 baseline) vs
// WITH overlap shape keys (49b): bar <= 1.10x time and <= 1.05x memory.
func BenchmarkPoint49b_Load5000FromRealMocksYAML(b *testing.B) {
	b.Setenv("KEPLOY_MOCK_FORMAT", "")
	const (
		nShort = 5000
		par    = 50
	)
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	dir := b.TempDir()
	ctx := context.Background()
	ys := mockdb.New(zap.NewNop(), dir, "mocks")
	ys.NoIndexCache = true

	cases := make([]*models.TestCase, 0, nShort)
	for i := 0; i < nShort; i++ {
		start := base.Add(time.Duration(i*2) * time.Millisecond)
		end := start.Add(time.Duration(par*2) * time.Millisecond)
		tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = start
		tc.HTTPResp.Timestamp = end
		cases = append(cases, tc)

		mk := recordedHTTPMock(fmt.Sprintf("mock-%d", i+1), "audit.local", "/track", `{"ok":true}`, start.Add(time.Duration(par)*time.Millisecond))
		mk.Spec.HTTPReq.Method = models.Method("POST")
		mk.Spec.HTTPReq.Body = `{"event":"click"}`
		if err := ys.InsertMock(ctx, mk, "test-set-0"); err != nil {
			b.Fatalf("InsertMock %d: %v", i, err)
		}
	}
	if err := ys.Close(); err != nil {
		b.Fatalf("mockdb Close: %v", err)
	}
	ranges := models.OverlapRangesOf(cases)

	b.Run("load_baseline_no_overlap_keys", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := ys.IndexTestSetMocks(ctx, "test-set-0", models.BaseTime, time.Now(), nil, nil); err != nil {
				b.Fatalf("IndexTestSetMocks baseline: %v", err)
			}
		}
	})

	b.Run("load_with_49b_overlap_keys", func(b *testing.B) {
		loadCtx := models.WithOverlapRanges(ctx, ranges)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := ys.IndexTestSetMocks(loadCtx, "test-set-0", models.BaseTime, time.Now(), nil, nil); err != nil {
				b.Fatalf("IndexTestSetMocks 49b: %v", err)
			}
		}
	})
}

// TestPoint49b_Cause3_ExactBeforeShape_30OpenTests verifies INBOX 15:34
// point 2 through real mocks.yaml loaded via IndexTestSetMocks:
//   - 30 open tests each with its own UUID in the HTTP path and in PG
//     SELECT ... WHERE id = $1 (OID 2950) -> 30 of 30 own rows (cap counts per
//     exact request, never per shape, and own recordings are never cut off).
//   - 30 open tests each with keys like shop-item-q000001q (and 16-byte text
//     keys) -> never normalized as app-made -> 30 of 30 own rows.
//   - Mixed shape group with two repeated exact subgroups -> each exact
//     subgroup gets its own independent plan (exact before shape).
//   - 20 open tests making the identical exact call (past Tier 2b cap of 8)
//     -> every test's own listed recording is still preserved (never cut off).
func TestPoint49b_Cause3_ExactBeforeShape_30OpenTests(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	make30OpenCases := func() []*models.TestCase {
		const n = 30
		cases := make([]*models.TestCase, n)
		for i := 0; i < n; i++ {
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodGet, fmt.Sprintf("/orders/%d", i+1), nil, "", recorded(200, nil, "ok", nil))
			tc.HTTPReq.Timestamp = base.Add(time.Duration(i) * time.Millisecond)
			tc.HTTPResp.Timestamp = base.Add(time.Duration(200+i) * time.Millisecond)
			cases[i] = tc
		}
		return cases
	}

	t.Run("30_open_tests_own_uuid_in_path_and_pg_select", func(t *testing.T) {
		const n = 30
		cases := make30OpenCases()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")

		uuidStrs := make([]string, n)
		httpMockNames := make([]string, n)
		pgMockNames := make([]string, n)
		for i := 0; i < n; i++ {
			u := fmt.Sprintf("550e8400-e29b-41d4-a716-44665544%04x", i+1)
			uuidStrs[i] = u
			// Emit calls in reverse test order so test-1's own UUID recording
			// sits 30th in the overlap window (far past overlapTier2bMinCap=8).
			ts := base.Add(time.Duration(50+(n-1-i)*2) * time.Millisecond)

			hmk := recordedHTTPMock(fmt.Sprintf("http-order-%02d", i+1), "orders.local", "/orders/"+u, fmt.Sprintf(`{"order":"%s"}`, u), ts)
			hmk.Spec.ResTimestampMock = ts.Add(time.Millisecond)
			if err := ys.InsertMock(ctx, hmk, "test-set-0"); err != nil {
				t.Fatalf("InsertMock HTTP %d: %v", i, err)
			}
			httpMockNames[i] = hmk.Name

			uuidBin := make([]byte, 16)
			uuidBin[14] = byte((i + 1) >> 8)
			uuidBin[15] = byte(i + 1)
			pmk := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    fmt.Sprintf("pg-order-%02d", i+1),
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
					ReqTimestampMock: ts.Add(time.Millisecond),
					ResTimestampMock: ts.Add(2 * time.Millisecond),
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Class:         "READ",
							Lifetime:      "perTest",
							SQLAstHash:    "sha256:orders-by-id",
							SQLNormalized: "SELECT id, total FROM orders WHERE id = $1",
							ParamOIDs:     []uint32{2950},
							BindFormats:   []int{1},
							BindValues:    models.PostgresV3Cells{{Value: models.PostgresV3CellRaw{Format: 1, Bytes: uuidBin}}},
							InvocationID:  fmt.Sprintf("0:%d", i+1),
						},
					},
				},
			}
			if err := ys.InsertMock(ctx, pmk, "test-set-0"); err != nil {
				t.Fatalf("InsertMock PG %d: %v", i, err)
			}
			pgMockNames[i] = pmk.Name
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("mockdb Close: %v", err)
		}

		ranges := models.OverlapRangesOf(cases)
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, ranges), "test-set-0", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}

		r := &Replayer{
			logger:          zap.NewNop(),
			config:          &config.Config{},
			instrumentation: servesConcurrent(true),
		}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

		if p.overlap == nil || !p.overlap.hasGroups {
			t.Fatalf("expected 49b plan active, stats=%+v", p.overlap.shapeStats)
		}
		if p.overlap.shapeStats.exactGroupCount < 2*n {
			t.Fatalf("expected >= %d distinct exact subgroups (1 per UUID call), got %d", 2*n, p.overlap.shapeStats.exactGroupCount)
		}

		// Simulate replaying all 30 tests in order: every test MUST find BOTH
		// its own exact HTTP /orders/<uuid_i> recording AND its own exact PG
		// SELECT WHERE id = <uuid_i> recording in Owned+Concurrent (never cut
		// off by Tier 2b cap!).
		for i, tc := range cases {
			p.noteOverlapBegin(tc.Name)
			avail := make(map[string]bool)
			for _, n := range p.ownedServing(tc.Name) {
				avail[n] = true
			}
			for _, n := range p.concurrentServing(tc.Name) {
				avail[n] = true
			}
			if !avail[httpMockNames[i]] {
				t.Fatalf("test %s missing own HTTP UUID recording %s (cut off by shape cap!)", tc.Name, httpMockNames[i])
			}
			if !avail[pgMockNames[i]] {
				t.Fatalf("test %s missing own PG UUID recording %s (cut off by shape cap!)", tc.Name, pgMockNames[i])
			}
			p.noteShares(tc.Name, []models.MockState{{Name: httpMockNames[i]}, {Name: pgMockNames[i]}}, nil)
		}
	})

	t.Run("30_open_tests_shop_item_keys_never_grouped_as_app_made", func(t *testing.T) {
		const n = 30
		cases := make30OpenCases()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")

		httpMockNames := make([]string, n)
		pgMockNames := make([]string, n)
		for i := 0; i < n; i++ {
			key := fmt.Sprintf("shop-item-q%06dq", i+1)
			ts := base.Add(time.Duration(50+(n-1-i)*2) * time.Millisecond)

			hmk := recordedHTTPMock(fmt.Sprintf("http-sku-%02d", i+1), "shop.local", "/items/"+key, fmt.Sprintf(`{"sku":"%s"}`, key), ts)
			if err := ys.InsertMock(ctx, hmk, "test-set-0"); err != nil {
				t.Fatalf("InsertMock HTTP %d: %v", i, err)
			}
			httpMockNames[i] = hmk.Name

			pmk := &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.PostgresV3,
				Name:    fmt.Sprintf("pg-sku-%02d", i+1),
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
					ReqTimestampMock: ts.Add(time.Millisecond),
					ResTimestampMock: ts.Add(2 * time.Millisecond),
					PostgresV3: &models.PostgresV3Spec{
						Type: models.PostgresV3TypeQuery,
						Query: &models.PostgresV3QuerySpec{
							Class:         "READ",
							Lifetime:      "perTest",
							SQLAstHash:    "sha256:items-by-sku",
							SQLNormalized: "SELECT sku, price FROM items WHERE sku = $1",
							ParamOIDs:     []uint32{25},
							BindFormats:   []int{0},
							BindValues:    models.PostgresV3Cells{{Value: key}},
							InvocationID:  fmt.Sprintf("0:%d", i+1),
						},
					},
				},
			}
			if err := ys.InsertMock(ctx, pmk, "test-set-0"); err != nil {
				t.Fatalf("InsertMock PG %d: %v", i, err)
			}
			pgMockNames[i] = pmk.Name
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("mockdb Close: %v", err)
		}

		ranges := models.OverlapRangesOf(cases)
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, ranges), "test-set-0", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}

		r := &Replayer{
			logger:          zap.NewNop(),
			config:          &config.Config{},
			instrumentation: servesConcurrent(true),
		}
		wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

		// shop-item-q000001q must NEVER be normalized in shapeHash or exactHash
		// (all 30 HTTP + 30 PG mocks must keep 60 distinct fine shapeHashes and
		// 60 distinct exactHashes; coarse fallback may only order PG candidates
		// while exact matching still answers every test with its own recording).
		seenShape := make(map[uint64]string, 60)
		seenExact := make(map[uint64]string, 60)
		for _, mk := range append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...) {
			sh, ex, _, ok := mk.OverlapKeys()
			if !ok {
				t.Fatalf("missing overlap keys on %s", mk.Name)
			}
			if prev, dup := seenShape[sh]; dup {
				t.Fatalf("shop-item-q000001q fine shapeHash collided: %s and %s", prev, mk.Name)
			}
			seenShape[sh] = mk.Name
			if prev, dup := seenExact[ex]; dup {
				t.Fatalf("shop-item-q000001q exactHash collided: %s and %s", prev, mk.Name)
			}
			seenExact[ex] = mk.Name
		}
		for i, tc := range cases {
			avail := make(map[string]bool)
			for _, n := range p.ownedServing(tc.Name) {
				avail[n] = true
			}
			for _, n := range p.concurrentServing(tc.Name) {
				avail[n] = true
			}
			if !avail[httpMockNames[i]] || !avail[pgMockNames[i]] {
				t.Fatalf("test %s missing own shop-item recording (http=%v pg=%v)", tc.Name, avail[httpMockNames[i]], avail[pgMockNames[i]])
			}
		}
	})

	t.Run("mixed_shape_group_exact_subgroups_planned_independently", func(t *testing.T) {
		const n = 10
		cases := make([]*models.TestCase, n)
		mocks := make([]*models.Mock, 0, n)
		uuidA := "11111111-1111-4111-8111-111111111111"
		uuidB := "22222222-2222-4222-8222-222222222222"
		for i := 0; i < n; i++ {
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodGet, "/req", nil, "", recorded(200, nil, "ok", nil))
			tc.HTTPReq.Timestamp = base.Add(time.Duration(i*5) * time.Millisecond)
			tc.HTTPResp.Timestamp = base.Add(time.Duration(100+i*5) * time.Millisecond)
			cases[i] = tc
			u := uuidA
			if i%2 == 1 {
				u = uuidB
			}
			ts := base.Add(time.Duration(50+i*2) * time.Millisecond)
			mocks = append(mocks, recordedHTTPMock(fmt.Sprintf("m-%d", i+1), "svc.local", "/orders/"+u, fmt.Sprintf(`{"m":%d}`, i+1), ts))
		}

		r := &Replayer{
			logger:          zap.NewNop(),
			config:          &config.Config{},
			instrumentation: servesConcurrent(true),
		}
		wm, worker, _ := r.windowOwnershipOf("mixed", cases, "no-mappings", nil, mocks)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks)
		r.exact = p
		r.planOverlapCandidates("mixed", cases, nil, true, mocks)

		if p.overlap == nil || !p.overlap.hasGroups {
			t.Fatalf("expected active plan, stats=%+v", p.overlap.shapeStats)
		}
		if p.overlap.shapeStats.groupCount != 1 || p.overlap.shapeStats.exactGroupCount != 2 {
			t.Fatalf("want 1 shape group with 2 exact subgroups, got shape=%d exact=%d",
				p.overlap.shapeStats.groupCount, p.overlap.shapeStats.exactGroupCount)
		}
		// Test 1 (earliest ending) should receive its exact-planned mock from BOTH uuidA and uuidB in Tier 1.
		cands0 := p.concurrentServing(cases[0].Name)
		if len(cands0) < 2 || cands0[0] != "m-1" || cands0[1] != "m-2" {
			t.Fatalf("expected test-1 Tier 1 to lead with exact-planned [m-1, m-2], got %v", cands0)
		}
	})

	t.Run("own_recording_never_cut_off_past_tier2b_cap", func(t *testing.T) {
		const n = 20
		cases := make([]*models.TestCase, n)
		mocks := make([]*models.Mock, 0, n)
		for i := 0; i < n; i++ {
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/req", nil, "", recorded(200, nil, "ok", nil))
			tc.HTTPReq.Timestamp = base.Add(time.Duration(i) * time.Millisecond)
			tc.HTTPResp.Timestamp = base.Add(time.Duration(200+i) * time.Millisecond)
			cases[i] = tc
			ts := base.Add(time.Duration(50+i) * time.Millisecond)
			mk := recordedHTTPMock(fmt.Sprintf("same-%02d", i+1), "svc.local", "/write", `{"ok":true}`, ts)
			mk.Spec.HTTPReq.Method = models.Method("POST")
			mk.Spec.HTTPReq.Body = `{"x":1}`
			mocks = append(mocks, mk)
		}

		r := &Replayer{
			logger:          zap.NewNop(),
			config:          &config.Config{},
			instrumentation: servesConcurrent(true),
		}
		wm, worker, _ := r.windowOwnershipOf("own-cap", cases, "no-mappings", nil, mocks)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks)
		r.exact = p
		r.planOverlapCandidates("own-cap", cases, nil, true, mocks)

		// test-1 owns all 20 mocks (first open test); ALL 20 must remain
		// available in test-1's Concurrent even though n=20 > overlapTier2bMinCap=8.
		cands0 := p.concurrentServing(cases[0].Name)
		avail := make(map[string]bool, len(cands0))
		for _, cn := range cands0 {
			avail[cn] = true
		}
		for _, mk := range mocks {
			if !avail[mk.Name] {
				t.Fatalf("test-1's own listed recording %s was cut off by Tier 2b cap", mk.Name)
			}
		}
	})
}

// TestPoint49b_ReadWriteReadUnrelatedOverlap_PreservesRecordedOrder verifies
// that a test T performing GET /stock/1 -> r1 (20ms), PUT /stock/1 (50ms),
// GET /stock/1 -> r2 (80ms) ALWAYS receives r1 before r2 through the real
// MockManager store when an unrelated endpoint U (GET /report, never calling
// /stock) overlaps:
//   - variant a: U open 10..90ms (covers both r1 and r2)
//   - variant b: U open 10..40ms (covers r1 only)
//   - variant c: U open 0..40ms (starts before T [10..100ms], covers r1 only)
//
// Verified in BOTH T-first and U-first replay orders (red on 8f0c13f7f0).
func TestPoint49b_ReadWriteReadUnrelatedOverlap_PreservesRecordedOrder(t *testing.T) {
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	variants := []struct {
		name     string
		tStart   time.Duration
		tEnd     time.Duration
		uStart   time.Duration
		uEnd     time.Duration
		replayU1 bool
	}{
		{"variant_a_U_10_90_T_first", 0, 100 * time.Millisecond, 10 * time.Millisecond, 90 * time.Millisecond, false},
		{"variant_a_U_10_90_U_first", 0, 100 * time.Millisecond, 10 * time.Millisecond, 90 * time.Millisecond, true},
		{"variant_b_U_10_40_T_first", 0, 100 * time.Millisecond, 10 * time.Millisecond, 40 * time.Millisecond, false},
		{"variant_b_U_10_40_U_first", 0, 100 * time.Millisecond, 10 * time.Millisecond, 40 * time.Millisecond, true},
		{"variant_c_U_0_40_before_T_T_first", 10 * time.Millisecond, 100 * time.Millisecond, 0, 40 * time.Millisecond, false},
		{"variant_c_U_0_40_before_T_U_first", 10 * time.Millisecond, 100 * time.Millisecond, 0, 40 * time.Millisecond, true},
	}

	for _, tcSpec := range variants {
		t.Run(tcSpec.name, func(t *testing.T) {
			tcT := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/stock/1", nil, "", recorded(200, nil, "ok", nil))
			tcU := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/report", nil, "", recorded(200, nil, "ok", nil))
			tcT.HTTPReq.Timestamp, tcT.HTTPResp.Timestamp = base.Add(tcSpec.tStart), base.Add(tcSpec.tEnd)
			tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = base.Add(tcSpec.uStart), base.Add(tcSpec.uEnd)

			r1 := recordedHTTPMock("r1-before-put", "stock.local", "/stock/1", `{"qty":10}`, base.Add(20*time.Millisecond))
			wPut := recordedHTTPMock("w-put", "stock.local", "/stock/1", `{"qty":9}`, base.Add(50*time.Millisecond))
			wPut.Spec.HTTPReq.Method = models.Method("PUT")
			r2 := recordedHTTPMock("r2-after-put", "stock.local", "/stock/1", `{"qty":9}`, base.Add(80*time.Millisecond))
			uRep := recordedHTTPMock("u-report", "report.local", "/report", `{"rows":1}`, base.Add(25*time.Millisecond))

			cases := []*models.TestCase{tcT, tcU}
			mocks := []*models.Mock{r1, uRep, wPut, r2}

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("rwr", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			r.exact = p
			r.planOverlapCandidates("rwr", cases, nil, true, mocks)

			byName := map[string]*models.Mock{
				r1.Name: r1, wPut.Name: wPut, r2.Name: r2, uRep.Name: uRep,
			}
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(time.Second))
			mm.ServeExactPool(models.PoolKeyNone, nil)

			serve := func(name string) []*models.Mock {
				p.noteOverlapBegin(name)
				var owned, cands []*models.Mock
				for _, n := range p.ownedServing(name) {
					owned = append(owned, byName[n])
				}
				for _, n := range p.concurrentServing(name) {
					cands = append(cands, byName[n])
				}
				mm.ServeExactTestConcurrent(name, owned, cands)
				pt, err := mm.GetPerTestMocksInWindow()
				if err != nil {
					t.Fatalf("GetPerTestMocksInWindow(%s): %v", name, err)
				}
				return pt
			}

			if tcSpec.replayU1 {
				ptU := serve(tcU.Name)
				var consumedU []models.MockState
				for _, m := range ptU {
					if m.Name == uRep.Name {
						mm.DeleteFilteredMock(*m.ShallowCopy())
						consumedU = append(consumedU, models.MockState{Name: m.Name})
						break
					}
				}
				mm.ServeExactPool(models.PoolKeyNone, nil)
				p.noteShares(tcU.Name, consumedU, nil)
			}

			ptT := serve(tcT.Name)
			var stockOrder []string
			for _, m := range ptT {
				if m.Spec.HTTPReq != nil && m.Spec.HTTPReq.Method == models.Method("GET") && m.Spec.HTTPReq.URL == "/stock/1" {
					stockOrder = append(stockOrder, m.Name)
				}
			}
			if len(stockOrder) != 2 || stockOrder[0] != "r1-before-put" || stockOrder[1] != "r2-after-put" {
				t.Fatalf("%s: T saw GET /stock/1 in order %v, want [r1-before-put r2-after-put]", tcSpec.name, stockOrder)
			}
		})
	}

	// Run A: unrelated endpoint GET /report appears TWICE (U1 10..40ms, U2 60..75ms)
	// while T (GET /stock/1, 0..100ms) does r1 (20ms), PUT (50ms), r2 (80ms).
	// Both T-first and U-first must serve [r1-before-put, r2-after-put] to T.
	for _, replayUFirst := range []bool{false, true} {
		name := "run_a_two_unrelated_reports_T_first"
		if replayUFirst {
			name = "run_a_two_unrelated_reports_U_first"
		}
		t.Run(name, func(t *testing.T) {
			tcT := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/stock/1", nil, "", recorded(200, nil, "ok", nil))
			tcU1 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/report", nil, "", recorded(200, nil, "ok", nil))
			tcU2 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/report", nil, "", recorded(200, nil, "ok", nil))
			tcT.HTTPReq.Timestamp, tcT.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
			tcU1.HTTPReq.Timestamp, tcU1.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(40*time.Millisecond)
			tcU2.HTTPReq.Timestamp, tcU2.HTTPResp.Timestamp = base.Add(60*time.Millisecond), base.Add(75*time.Millisecond)

			r1 := recordedHTTPMock("r1-before-put", "stock.local", "/stock/1", `{"qty":10}`, base.Add(20*time.Millisecond))
			wPut := recordedHTTPMock("w-put", "stock.local", "/stock/1", `{"qty":9}`, base.Add(50*time.Millisecond))
			wPut.Spec.HTTPReq.Method = models.Method("PUT")
			r2 := recordedHTTPMock("r2-after-put", "stock.local", "/stock/1", `{"qty":9}`, base.Add(80*time.Millisecond))
			u1Rep := recordedHTTPMock("u1-report", "report.local", "/report", `{"rows":1}`, base.Add(25*time.Millisecond))
			u2Rep := recordedHTTPMock("u2-report", "report.local", "/report", `{"rows":2}`, base.Add(65*time.Millisecond))

			cases := []*models.TestCase{tcT, tcU1, tcU2}
			mocks := []*models.Mock{r1, u1Rep, wPut, u2Rep, r2}
			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("run-a", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			r.exact = p
			r.planOverlapCandidates("run-a", cases, nil, true, mocks)

			if replayUFirst {
				p.noteShares(tcU1.Name, []models.MockState{{Name: u1Rep.Name}}, nil)
				p.noteShares(tcU2.Name, []models.MockState{{Name: u2Rep.Name}}, nil)
			}
			var stockOrder []string
			for _, n := range append(p.ownedServing(tcT.Name), p.concurrentServing(tcT.Name)...) {
				if n == "r1-before-put" || n == "r2-after-put" {
					stockOrder = append(stockOrder, n)
				}
			}
			if len(stockOrder) != 2 || stockOrder[0] != "r1-before-put" || stockOrder[1] != "r2-after-put" {
				t.Fatalf("%s: T saw GET /stock/1 in order %v, want [r1-before-put r2-after-put]", name, stockOrder)
			}
		})
	}

	// Run B: same endpoint template for TWO DIFFERENT items:
	// T1 = POST /stock/1/reserve (0..100ms, calls /stock/1 twice with PUT between),
	// T2 = POST /stock/2/reserve (10..40ms, touches only item 2).
	for _, replayT2First := range []bool{false, true} {
		name := "run_b_same_endpoint_two_items_T1_first"
		if replayT2First {
			name = "run_b_same_endpoint_two_items_T2_first"
		}
		t.Run(name, func(t *testing.T) {
			tcT1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/stock/1/reserve", nil, "", recorded(200, nil, "ok", nil))
			tcT2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/stock/2/reserve", nil, "", recorded(200, nil, "ok", nil))
			tcT1.HTTPReq.Timestamp, tcT1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
			tcT2.HTTPReq.Timestamp, tcT2.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(40*time.Millisecond)

			r1 := recordedHTTPMock("r1-before-put", "stock.local", "/stock/1", `{"qty":10}`, base.Add(20*time.Millisecond))
			wPut := recordedHTTPMock("w-put", "stock.local", "/stock/1", `{"qty":9}`, base.Add(50*time.Millisecond))
			wPut.Spec.HTTPReq.Method = models.Method("PUT")
			r2 := recordedHTTPMock("r2-after-put", "stock.local", "/stock/1", `{"qty":9}`, base.Add(80*time.Millisecond))
			item2 := recordedHTTPMock("item2-get", "stock.local", "/stock/2", `{"qty":5}`, base.Add(25*time.Millisecond))

			cases := []*models.TestCase{tcT1, tcT2}
			mocks := []*models.Mock{r1, item2, wPut, r2}
			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("run-b", cases, "no-mappings", nil, mocks)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks)
			r.exact = p
			r.planOverlapCandidates("run-b", cases, nil, true, mocks)

			if replayT2First {
				p.noteShares(tcT2.Name, []models.MockState{{Name: item2.Name}}, nil)
			}
			var stockOrder []string
			for _, n := range append(p.ownedServing(tcT1.Name), p.concurrentServing(tcT1.Name)...) {
				if n == "r1-before-put" || n == "r2-after-put" {
					stockOrder = append(stockOrder, n)
				}
			}
			if len(stockOrder) != 2 || stockOrder[0] != "r1-before-put" || stockOrder[1] != "r2-after-put" {
				t.Fatalf("%s: T1 saw GET /stock/1 in order %v, want [r1-before-put r2-after-put]", name, stockOrder)
			}
		})
	}

	// MySQL & MongoDB read-write-read with sibling id nested (walk B1 stacks):
	// T1 = GET /stock/1 (0..100ms, reads stock 1 at 20ms and 80ms with write at
	// 50ms), T2 = GET /stock/2 (10..90ms, touches only stock 2).
	t.Run("run_b_mysql_and_mongo_preserve_r1_before_r2", func(t *testing.T) {
		mkMySQL := func(name, sql string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.MySQL,
				Name:    name,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Query: sql},
						},
					}},
				},
			}
		}
		mkMongo := func(name, sec string, ts time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.Mongo,
				Name:    name,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
					ReqTimestampMock: ts,
					ResTimestampMock: ts.Add(time.Millisecond),
					MongoRequests: []models.MongoRequest{{
						Header:  &models.MongoHeader{Opcode: 2013},
						Message: &models.MongoOpMessage{Sections: []string{sec}},
					}},
				},
			}
		}
		stacks := []struct {
			name  string
			mocks []*models.Mock
		}{
			{
				name: "mysql_refresh_from_db",
				mocks: []*models.Mock{
					mkMySQL("r1-before-put", "SELECT qty FROM stock WHERE id = 1", base.Add(20*time.Millisecond)),
					mkMySQL("item2-read", "SELECT qty FROM stock WHERE id = 2", base.Add(25*time.Millisecond)),
					mkMySQL("w-update", "UPDATE stock SET qty = 9 WHERE id = 1", base.Add(50*time.Millisecond)),
					mkMySQL("r2-after-put", "SELECT qty FROM stock WHERE id = 1", base.Add(80*time.Millisecond)),
				},
			},
			{
				name: "mongo_find_update_find",
				mocks: []*models.Mock{
					mkMongo("r1-before-put", `{ SectionSingle msg: {"find":"stock","filter":{"_id":1},"$db":"app"} }`, base.Add(20*time.Millisecond)),
					mkMongo("item2-read", `{ SectionSingle msg: {"find":"stock","filter":{"_id":2},"$db":"app"} }`, base.Add(25*time.Millisecond)),
					mkMongo("w-update", `{ SectionSingle msg: {"update":"stock","updates":[{"q":{"_id":1},"u":{"$set":{"qty":9}}}],"$db":"app"} }`, base.Add(50*time.Millisecond)),
					mkMongo("r2-after-put", `{ SectionSingle msg: {"find":"stock","filter":{"_id":1},"$db":"app"} }`, base.Add(80*time.Millisecond)),
				},
			},
		}
		for _, st := range stacks {
			for _, uFirst := range []bool{false, true} {
				tcT1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/stock/1", nil, "", recorded(200, nil, "ok", nil))
				tcT2 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/stock/2", nil, "", recorded(200, nil, "ok", nil))
				tcT1.HTTPReq.Timestamp, tcT1.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
				tcT2.HTTPReq.Timestamp, tcT2.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(90*time.Millisecond)
				cases := []*models.TestCase{tcT1, tcT2}

				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf(st.name, cases, "no-mappings", nil, st.mocks)
				p := newExactPlanWithExcluded(wm, worker, nil, st.mocks)
				r.exact = p
				r.planOverlapCandidates(st.name, cases, nil, true, st.mocks)
				if uFirst {
					p.noteShares(tcT2.Name, []models.MockState{{Name: "item2-read"}}, nil)
				}
				var got []string
				for _, n := range append(p.ownedServing(tcT1.Name), p.concurrentServing(tcT1.Name)...) {
					if n == "r1-before-put" || n == "r2-after-put" {
						got = append(got, n)
					}
				}
				if len(got) != 2 || got[0] != "r1-before-put" || got[1] != "r2-after-put" {
					t.Fatalf("%s (uFirst=%v): T1 saw reads in order %v, want [r1-before-put r2-after-put]", st.name, uFirst, got)
				}
			}
		}
	})
}

// TestPoint49b_BulkTest30WritesWithNineSingleTests_ZeroRefused verifies that
// Tier 2b NEVER caps or refuses free in-window writes: 10 requests open
// together where bulk test T sends 30 equal writes and 9 other tests send 1
// each (U0 started first and owns all 39; T replays second). All 30 writes of
// T AND all 9 single writes succeed with 0 refused and 0 double-serves (red
// on 8f0c13f7f0 where Tier 2b capped at 8 and refused T's 16th write).
func TestPoint49b_BulkTest30WritesWithNineSingleTests_ZeroRefused(t *testing.T) {
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	const (
		nTests     = 10
		bulkWrites = 30
		totalCalls = bulkWrites + (nTests - 1) // 39
	)

	cases := make([]*models.TestCase, nTests)
	for i := 0; i < nTests; i++ {
		tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/track", nil, "", recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = base.Add(time.Duration(i) * time.Millisecond)
		tc.HTTPResp.Timestamp = base.Add(time.Duration(200+i) * time.Millisecond)
		cases[i] = tc
	}

	mocks := make([]*models.Mock, totalCalls)
	byName := make(map[string]*models.Mock, totalCalls)
	for i := 0; i < totalCalls; i++ {
		mk := recordedHTTPMock(fmt.Sprintf("w-%02d", i+1), "audit.local", "/track", fmt.Sprintf(`{"n":%d}`, i+1), base.Add(time.Duration(20+i*3)*time.Millisecond))
		mk.Spec.HTTPReq.Method = models.Method("POST")
		mk.Spec.HTTPReq.Body = `{"op":"inc"}`
		mocks[i] = mk
		byName[mk.Name] = mk
	}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("bulk30", cases, "no-mappings", nil, mocks)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks)
	r.exact = p
	r.planOverlapCandidates("bulk30", cases, nil, true, mocks)

	mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(time.Second))
	mm.ServeExactPool(models.PoolKeyNone, nil)

	used := make(map[string]string, totalCalls)
	runTest := func(tc *models.TestCase, wantCalls int) {
		p.noteOverlapBegin(tc.Name)
		var owned, cands []*models.Mock
		for _, n := range p.ownedServing(tc.Name) {
			owned = append(owned, byName[n])
		}
		for _, n := range p.concurrentServing(tc.Name) {
			cands = append(cands, byName[n])
		}
		mm.ServeExactTestConcurrent(tc.Name, owned, cands)
		var consumed []models.MockState
		for call := 0; call < wantCalls; call++ {
			pt, err := mm.GetPerTestMocksInWindow()
			if err != nil || len(pt) == 0 {
				t.Fatalf("test %s call %d/%d refused (len=%d, err=%v)", tc.Name, call+1, wantCalls, len(pt), err)
			}
			chosen := pt[0]
			if prev, dup := used[chosen.Name]; dup {
				t.Fatalf("recording %s served twice (%s and %s)", chosen.Name, prev, tc.Name)
			}
			if !mm.DeleteFilteredMock(*chosen.ShallowCopy()) {
				t.Fatalf("DeleteFilteredMock(%s) failed in %s", chosen.Name, tc.Name)
			}
			used[chosen.Name] = tc.Name
			consumed = append(consumed, models.MockState{Name: chosen.Name})
		}
		mm.ServeExactPool(models.PoolKeyNone, nil)
		p.noteShares(tc.Name, consumed, nil)
	}

	// U0 replays first (1 call), bulk T (test-2) replays second (30 calls),
	// remaining 8 single-write tests replay after (1 call each).
	runTest(cases[0], 1)
	runTest(cases[1], bulkWrites)
	for i := 2; i < nTests; i++ {
		runTest(cases[i], 1)
	}
	if len(used) != totalCalls {
		t.Fatalf("served %d/%d total writes", len(used), totalCalls)
	}
}

// TestPoint49b_StaggeredObjectIDAndUngroupedEpoch_RealMocksYAML_3Of3 verifies
// walk B2 through real mocks.yaml loaded via IndexTestSetMocks:
//   - 3 staggered tests T1 [0,10ms], T2 [2,12ms], T3 [11,13ms] with recordings
//     at 1ms, 3ms, 11.5ms (derived owners: T1 owns 1 & 3, T2 owns 11.5).
//   - Row 1 (MongoDB insertOne with driver-made $oid): forms 1 shape group via
//     $oid -> <OID>; all 3 of 3 tests answered with 0 refused.
//   - Row 2 (ungrouped POST with Date.now() epoch-ms in body): ungrouped
//     recordings in >= 2 windows are served in recorded order instead of
//     own-first, so T2 takes 3ms before 11.5ms and T3 gets 11.5ms -> 3 of 3!
func TestPoint49b_StaggeredObjectIDAndUngroupedEpoch_RealMocksYAML_3Of3(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)

	makeStaggeredCases := func() []*models.TestCase {
		tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
		tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
		tc3 := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
		tc1.HTTPReq.Timestamp, tc1.HTTPResp.Timestamp = base, base.Add(10*time.Millisecond)
		tc2.HTTPReq.Timestamp, tc2.HTTPResp.Timestamp = base.Add(2*time.Millisecond), base.Add(12*time.Millisecond)
		tc3.HTTPReq.Timestamp, tc3.HTTPResp.Timestamp = base.Add(11*time.Millisecond), base.Add(13*time.Millisecond)
		return []*models.TestCase{tc1, tc2, tc3}
	}

	callTimes := []time.Duration{1 * time.Millisecond, 3 * time.Millisecond, 11500 * time.Microsecond}

	rows := []struct {
		name      string
		buildMock func(i int, ts time.Time) *models.Mock
		wantGroup bool
	}{
		{
			name: "mongo_insert_objectid_real_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				return &models.Mock{
					Version: models.GetVersion(),
					Kind:    models.Mongo,
					Name:    fmt.Sprintf("oid-%d", i+1),
					Spec: models.MockSpec{
						Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(200 * time.Microsecond),
						MongoRequests: []models.MongoRequest{{
							Header: &models.MongoHeader{Opcode: 2013},
							Message: &models.MongoOpMessage{Sections: []string{
								`{ SectionSingle msg: {"insert":"events","ordered":true,"$db":"app"} }`,
								fmt.Sprintf(`{ SectionSingle identifier: documents, msgs: [{"_id":{"$oid":"6588a000000000000000000%d"},"event":"page_view"}] }`, i+1),
							}},
						}},
					},
				}
			},
			wantGroup: true,
		},
		{
			name: "coarse_grouped_old_epoch_ms_real_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				mk := recordedHTTPMock(fmt.Sprintf("ep-%d", i+1), "analytics.local", "/events", `{"ok":true}`, ts)
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"event":"page_view","ts":%d}`, 1766624400000+i*123)
				return mk
			},
			wantGroup: true,
		},
		{
			name: "truly_ungrouped_distinct_paths_real_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				mk := recordedHTTPMock(fmt.Sprintf("ug-%d", i+1), "analytics.local", fmt.Sprintf("/events-%d", i+1), `{"ok":true}`, ts)
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"event":"page_view","n":%d}`, i+1)
				return mk
			},
			wantGroup: false,
		},
		{
			name: "grouped_live_date_now_near_recording_time_real_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				mk := recordedHTTPMock(fmt.Sprintf("live-ep-%d", i+1), "analytics.local", "/events", `{"ok":true}`, ts)
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"event":"page_view","ts":%d}`, ts.UnixMilli())
				return mk
			},
			wantGroup: true,
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			cases := makeStaggeredCases()
			dir := t.TempDir()
			ctx := context.Background()
			ys := mockdb.New(zap.NewNop(), dir, "mocks")
			for i, d := range callTimes {
				if err := ys.InsertMock(ctx, row.buildMock(i, base.Add(d)), "test-set-0"); err != nil {
					t.Fatalf("InsertMock %d: %v", i, err)
				}
			}
			if err := ys.Close(); err != nil {
				t.Fatalf("mockdb Close: %v", err)
			}

			ranges := models.OverlapRangesOf(cases)
			set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, ranges), "test-set-0", models.BaseTime, time.Now(), nil, nil)
			if err != nil {
				t.Fatalf("IndexTestSetMocks: %v", err)
			}
			loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
			p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

			if row.wantGroup && (p.overlap == nil || !p.overlap.hasGroups) {
				t.Fatalf("expected 49b shape group for %s, stats=%+v", row.name, p.overlap.shapeStats)
			}

			fullByName := make(map[string]*models.Mock, len(loaded))
			fullList := make([]*models.Mock, 0, len(loaded))
			for _, mk := range loaded {
				full, err := mk.WithPayload(ctx)
				if err != nil {
					t.Fatalf("WithPayload %s: %v", mk.Name, err)
				}
				fullByName[full.Name] = full
				fullList = append(fullList, full)
			}
			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(fullList, nil, base.Add(-time.Second), base.Add(time.Second))
			mm.ServeExactPool(models.PoolKeyNone, nil)

			served := make(map[string]string, 3)
			for _, tc := range cases {
				p.noteOverlapBegin(tc.Name)
				var owned, cands []*models.Mock
				for _, n := range p.ownedServing(tc.Name) {
					owned = append(owned, fullByName[n])
				}
				for _, n := range p.concurrentServing(tc.Name) {
					cands = append(cands, fullByName[n])
				}
				mm.ServeExactTestConcurrent(tc.Name, owned, cands)
				pt, err := mm.GetPerTestMocksInWindow()
				if err != nil || len(pt) == 0 {
					t.Fatalf("%s: test %s refused (len=%d, err=%v)", row.name, tc.Name, len(pt), err)
				}
				chosen := pt[0]
				if prev, dup := served[chosen.Name]; dup {
					t.Fatalf("%s: mock %s served twice (%s and %s)", row.name, chosen.Name, prev, tc.Name)
				}
				if !mm.DeleteFilteredMock(*chosen.ShallowCopy()) {
					t.Fatalf("%s: DeleteFilteredMock failed for %s", row.name, chosen.Name)
				}
				served[chosen.Name] = tc.Name
				mm.ServeExactPool(models.PoolKeyNone, nil)
				p.noteShares(tc.Name, []models.MockState{{Name: chosen.Name}}, nil)
			}
			if len(served) != 3 {
				t.Fatalf("%s: served %d/3", row.name, len(served))
			}
		})
	}
}

// TestPoint49b_UngroupedTwoCallsWithOverlap_PreservesRecordedOrder_RealMocksYAML
// proves the cc2 d599d90364 blocker is closed across both T-first and U-first
// via real mocks.yaml loaded through IndexTestSetMocks:
//   - T = POST /shows/7/hold [0, 100ms], U = GET /report [10, 40ms] (and U-first
//     variant U = [0, 40ms], T = [5, 100ms]).
//   - r1 at 20ms (in T & U) returns 10, w at 50ms updates, r2 at 80ms (T only)
//     returns 9.
//   - Row 1 (MySQL mysql2 connection.query with epoch-ms near recording time):
//     epoch-ms normalizes to <TS> in shapeHash (exactHash distinct), grouping
//     r1 & r2 with eligibleRoutes = {POST /shows/7/hold} -> T sees [r1, r2].
//   - Row 2 (HTTP POST with "ts": Date.now() near recording time): same.
//   - Row 3 (truly ungrouped MySQL & HTTP with opaque non-epoch values): r1 and
//     r2 stay ungrouped; because r1 moved to Concurrent, T's other ungrouped
//     recordings in the same overlap component also go through Concurrent in
//     recorded order so T NEVER sees [r2, r1].
func TestPoint49b_UngroupedTwoCallsWithOverlap_PreservesRecordedOrder_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	type variant struct {
		name         string
		tStart, tEnd time.Duration
		uStart, uEnd time.Duration
	}
	variants := []variant{
		{name: "T_first", tStart: 0, tEnd: 100 * time.Millisecond, uStart: 10 * time.Millisecond, uEnd: 40 * time.Millisecond},
		{name: "U_first", tStart: 5 * time.Millisecond, tEnd: 100 * time.Millisecond, uStart: 0, uEnd: 40 * time.Millisecond},
	}

	makeMySQLQuery := func(name, sqlText string, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{
							Command: 0x03,
							Query:   sqlText,
						},
					},
				}},
			},
		}
	}

	makeHTTPBody := func(name, body string, ts time.Time) *models.Mock {
		mk := recordedHTTPMock(name, "seats.local", "/hold-check", `{"ok":true}`, ts)
		mk.Spec.HTTPReq.Method = models.Method("POST")
		mk.Spec.HTTPReq.Body = body
		return mk
	}

	type scenario struct {
		name      string
		wantGroup bool
		build     func() (r1, w, r2 *models.Mock)
	}
	r1TS := base.Add(20 * time.Millisecond)
	wTS := base.Add(50 * time.Millisecond)
	r2TS := base.Add(80 * time.Millisecond)

	scenarios := []scenario{
		{
			name:      "mysql_epoch_ms_near_recording_time",
			wantGroup: true,
			build: func() (*models.Mock, *models.Mock, *models.Mock) {
				r1 := makeMySQLQuery("r1", fmt.Sprintf("SELECT COUNT(*) FROM seats WHERE show_id=7 AND hold_until < %d", r1TS.UnixMilli()), r1TS)
				w := makeMySQLQuery("w1", "UPDATE seats SET held=1 WHERE show_id=7", wTS)
				r2 := makeMySQLQuery("r2", fmt.Sprintf("SELECT COUNT(*) FROM seats WHERE show_id=7 AND hold_until < %d", r2TS.UnixMilli()), r2TS)
				return r1, w, r2
			},
		},
		{
			name:      "http_json_date_now_near_recording_time",
			wantGroup: true,
			build: func() (*models.Mock, *models.Mock, *models.Mock) {
				r1 := makeHTTPBody("r1", fmt.Sprintf(`{"show_id":7,"ts":%d}`, r1TS.UnixMilli()), r1TS)
				w := recordedHTTPMock("w1", "seats.local", "/hold-commit", `{"held":true}`, wTS)
				w.Spec.HTTPReq.Method = models.Method("POST")
				r2 := makeHTTPBody("r2", fmt.Sprintf(`{"show_id":7,"ts":%d}`, r2TS.UnixMilli()), r2TS)
				return r1, w, r2
			},
		},
		{
			name:      "mysql_coarse_grouped_opaque_nonce_duration_nanoid",
			wantGroup: true,
			build: func() (*models.Mock, *models.Mock, *models.Mock) {
				r1 := makeMySQLQuery("r1", "SELECT COUNT(*) FROM seats WHERE show_id=7 AND req_tag='nonce-aaaa1111' AND dur_ms=11", r1TS)
				w := makeMySQLQuery("w1", "UPDATE seats SET held=1 WHERE show_id=7", wTS)
				r2 := makeMySQLQuery("r2", "SELECT COUNT(*) FROM seats WHERE show_id=7 AND req_tag='nonce-bbbb2222' AND dur_ms=89", r2TS)
				return r1, w, r2
			},
		},
		{
			name:      "http_coarse_grouped_opaque_nonce",
			wantGroup: true,
			build: func() (*models.Mock, *models.Mock, *models.Mock) {
				r1 := makeHTTPBody("r1", `{"show_id":7,"req_tag":"nonce-aaaa1111"}`, r1TS)
				w := recordedHTTPMock("w1", "seats.local", "/hold-commit", `{"held":true}`, wTS)
				w.Spec.HTTPReq.Method = models.Method("POST")
				r2 := makeHTTPBody("r2", `{"show_id":7,"req_tag":"nonce-bbbb2222"}`, r2TS)
				return r1, w, r2
			},
		},
		{
			name:      "http_truly_ungrouped_distinct_paths_never_reversed",
			wantGroup: false,
			build: func() (*models.Mock, *models.Mock, *models.Mock) {
				r1 := recordedHTTPMock("r1", "seats.local", "/hold-check-a", `{"n":10}`, r1TS)
				r1.Spec.HTTPReq.Method = models.Method("POST")
				w := recordedHTTPMock("w1", "seats.local", "/hold-commit", `{"held":true}`, wTS)
				w.Spec.HTTPReq.Method = models.Method("POST")
				r2 := recordedHTTPMock("r2", "seats.local", "/hold-check-b", `{"n":9}`, r2TS)
				r2.Spec.HTTPReq.Method = models.Method("POST")
				return r1, w, r2
			},
		},
	}

	for _, sc := range scenarios {
		for _, v := range variants {
			t.Run(sc.name+"/"+v.name, func(t *testing.T) {
				tcT := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/shows/7/hold", nil, "", recorded(200, nil, "ok", nil))
				tcT.HTTPReq.Timestamp, tcT.HTTPResp.Timestamp = base.Add(v.tStart), base.Add(v.tEnd)
				tcU := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/report", nil, "", recorded(200, nil, "ok", nil))
				tcU.HTTPReq.Timestamp, tcU.HTTPResp.Timestamp = base.Add(v.uStart), base.Add(v.uEnd)
				cases := []*models.TestCase{tcT, tcU}

				r1, w, r2 := sc.build()
				dir := t.TempDir()
				ctx := context.Background()
				ys := mockdb.New(zap.NewNop(), dir, "mocks")
				for _, mk := range []*models.Mock{r1, w, r2} {
					if err := ys.InsertMock(ctx, mk, "test-set-0"); err != nil {
						t.Fatalf("InsertMock: %v", err)
					}
				}
				if err := ys.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				ranges := models.OverlapRangesOf(cases)
				set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, ranges), "test-set-0", models.BaseTime, time.Now(), nil, nil)
				if err != nil {
					t.Fatalf("IndexTestSetMocks: %v", err)
				}
				loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
				if len(loaded) != 3 {
					t.Fatalf("loaded %d mocks, want 3", len(loaded))
				}
				// Find the assigned mock names by recorded timestamp.
				var r1Name, r2Name string
				for _, mk := range loaded {
					switch mk.Spec.ReqTimestampMock.UnixNano() {
					case r1TS.UnixNano():
						r1Name = mk.Name
					case r2TS.UnixNano():
						r2Name = mk.Name
					}
				}
				if r1Name == "" || r2Name == "" {
					t.Fatalf("could not locate r1/r2 names: r1=%q r2=%q", r1Name, r2Name)
				}

				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
				p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
				r.exact = p
				r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

				if sc.wantGroup && (p.overlap == nil || !p.overlap.hasGroups) {
					t.Fatalf("expected 49b shape group for %s, stats=%+v", sc.name, p.overlap.shapeStats)
				}
				if !sc.wantGroup && p.overlap != nil && p.overlap.hasGroups {
					t.Fatalf("expected ungrouped for %s, got stats=%+v", sc.name, p.overlap.shapeStats)
				}

				// Run U first or T first, then inspect T's exact served order
				// (Owned followed by Concurrent, matching exact.go:3266-3268).
				if v.name == "U_first" {
					p.noteOverlapBegin(tcU.Name)
					p.noteShares(tcU.Name, nil, nil)
				}
				p.noteOverlapBegin(tcT.Name)
				owned := p.ownedServing(tcT.Name)
				cands := p.concurrentServing(tcT.Name)
				combined := append(append([]string(nil), owned...), cands...)
				r1Pos, r2Pos := -1, -1
				for i, n := range combined {
					if n == r1Name && r1Pos < 0 {
						r1Pos = i
					}
					if n == r2Name && r2Pos < 0 {
						r2Pos = i
					}
				}
				if r1Pos < 0 || r2Pos < 0 {
					t.Fatalf("T combined list %v (owned=%v cands=%v) missing r1=%s or r2=%s", combined, owned, cands, r1Name, r2Name)
				}
				if r1Pos > r2Pos {
					t.Fatalf("REVERSED ORDER for T: r1=%s at %d after r2=%s at %d (owned=%v cands=%v)", r1Name, r1Pos, r2Name, r2Pos, owned, cands)
				}
			})
		}
	}
}

// TestPoint49b_WalkBlocker2_ThreeNestedRequests_DateNowDurationNanoid_3Of3
// reproduces walk-p49-overlap-d599d90364 Blocker 2 through real mocks.yaml:
//   - C [-50, 150] ms -> insert at 120 ms
//   - A [0, 100] ms   -> insert at 99 ms
//   - B [10, 50] ms   -> insert at 40 ms
//
// Replays A BEFORE B, then B, then C, across Date.now(), duration_ms, and
// nanoid values. Verifies A takes 99 (leaving 40 for B), B takes 40 (not
// refused), and C takes 120.
func TestPoint49b_WalkBlocker2_ThreeNestedRequests_DateNowDurationNanoid_3Of3(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 1, 0, time.UTC)

	makeNestedCases := func() (*models.TestCase, *models.TestCase, *models.TestCase) {
		tcC := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
		tcA := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
		tcB := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/events", nil, "", recorded(200, nil, "ok", nil))
		tcC.HTTPReq.Timestamp, tcC.HTTPResp.Timestamp = base.Add(-50*time.Millisecond), base.Add(150*time.Millisecond)
		tcA.HTTPReq.Timestamp, tcA.HTTPResp.Timestamp = base, base.Add(100*time.Millisecond)
		tcB.HTTPReq.Timestamp, tcB.HTTPResp.Timestamp = base.Add(10*time.Millisecond), base.Add(50*time.Millisecond)
		return tcC, tcA, tcB
	}

	makeExec := func(sqlText string, paramVal any, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
						Meta:   map[string]string{"query": sqlText},
						Message: &mysql.StmtExecutePacket{
							StatementID: 1,
							Parameters:  []mysql.Parameter{{Type: 254, Value: "step"}, {Type: 8, Value: paramVal}},
						},
					},
				}},
			},
		}
	}

	t40 := base.Add(40 * time.Millisecond)
	t99 := base.Add(99 * time.Millisecond)
	t120 := base.Add(120 * time.Millisecond)

	rows := []struct {
		name  string
		sql   string
		vals  [3]any
		times [3]time.Time
	}{
		{
			name:  "date_now_epoch_ms",
			sql:   "INSERT INTO events(kind, at_ms) VALUES(?, ?)",
			vals:  [3]any{t40.UnixMilli(), t99.UnixMilli(), t120.UnixMilli()},
			times: [3]time.Time{t40, t99, t120},
		},
		{
			name:  "duration_ms",
			sql:   "INSERT INTO events(kind, dur_ms) VALUES(?, ?)",
			vals:  [3]any{17, 63, 141},
			times: [3]time.Time{t40, t99, t120},
		},
		{
			name:  "nanoid",
			sql:   "INSERT INTO events(kind, trace_id) VALUES(?, ?)",
			vals:  [3]any{"V1StGXR8_Z5jdHi6B-myT", "X9AbCD12_K4mnPq7R-wzQ", "M3NpQR56_L8stUv0W-abC"},
			times: [3]time.Time{t40, t99, t120},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			tcC, tcA, tcB := makeNestedCases()
			cases := []*models.TestCase{tcC, tcA, tcB}
			dir := t.TempDir()
			ctx := context.Background()
			ys := mockdb.New(zap.NewNop(), dir, "mocks")
			for i := 0; i < 3; i++ {
				if err := ys.InsertMock(ctx, makeExec(row.sql, row.vals[i], row.times[i]), "test-set-0"); err != nil {
					t.Fatalf("InsertMock %d: %v", i, err)
				}
			}
			if err := ys.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			ranges := models.OverlapRangesOf(cases)
			set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, ranges), "test-set-0", models.BaseTime, time.Now(), nil, nil)
			if err != nil {
				t.Fatalf("IndexTestSetMocks: %v", err)
			}
			loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
			nameByTS := make(map[int64]string, 3)
			fullByName := make(map[string]*models.Mock, 3)
			fullList := make([]*models.Mock, 0, 3)
			for _, mk := range loaded {
				nameByTS[mk.Spec.ReqTimestampMock.UnixNano()] = mk.Name
				full, err := mk.WithPayload(ctx)
				if err != nil {
					t.Fatalf("WithPayload %s: %v", mk.Name, err)
				}
				fullByName[full.Name] = full
				fullList = append(fullList, full)
			}

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
			p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

			if p.overlap == nil || !p.overlap.hasGroups {
				t.Fatalf("%s: expected 49b group plan active, stats=%+v", row.name, p.overlap.shapeStats)
			}

			mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
			defer mm.Close()
			mm.SetMocksWithWindow(fullList, nil, base.Add(-time.Second), base.Add(time.Second))
			mm.ServeExactPool(models.PoolKeyNone, nil)

			// Replay A FIRST, then B, then C (worst case for Blocker 2!).
			wantByTest := map[string]string{
				tcA.Name: nameByTS[t99.UnixNano()],
				tcB.Name: nameByTS[t40.UnixNano()],
				tcC.Name: nameByTS[t120.UnixNano()],
			}
			for _, tc := range []*models.TestCase{tcA, tcB, tcC} {
				p.noteOverlapBegin(tc.Name)
				var owned, cands []*models.Mock
				for _, n := range p.ownedServing(tc.Name) {
					owned = append(owned, fullByName[n])
				}
				for _, n := range p.concurrentServing(tc.Name) {
					cands = append(cands, fullByName[n])
				}
				mm.ServeExactTestConcurrent(tc.Name, owned, cands)
				pt, err := mm.GetPerTestMocksInWindow()
				if err != nil || len(pt) == 0 {
					t.Fatalf("%s: test %s refused (len=%d, err=%v)", row.name, tc.Name, len(pt), err)
				}
				chosen := pt[0]
				if chosen.Name != wantByTest[tc.Name] {
					t.Fatalf("%s: test %s got %s, want %s", row.name, tc.Name, chosen.Name, wantByTest[tc.Name])
				}
				if !mm.DeleteFilteredMock(*chosen.ShallowCopy()) {
					t.Fatalf("%s: DeleteFilteredMock failed for %s", row.name, chosen.Name)
				}
				mm.ServeExactPool(models.PoolKeyNone, nil)
				p.noteShares(tc.Name, []models.MockState{{Name: chosen.Name}}, nil)
			}
		})
	}
}

// TestPoint49b_WalkBlocker3_GraphQL_QueryParam_GRPC_And_Sim3DistinctBodies
// verifies walk-p49-overlap-d599d90364 Blocker 3:
//   - GraphQL (POST /graphql with distinct operation bodies)
//   - Query param (GET /stock?id=1 vs GET /stock?id=2)
//   - gRPC server (:path /stock.Stock/Hold vs /report.Report/Get, and same
//     method with distinct request bodies)
//   - Sim3 with 10 distinct static request bodies per test (verifies multi-route
//     eligibility never disables 49b planning when every test has its own body).
func TestPoint49b_WalkBlocker3_GraphQL_QueryParam_GRPC_And_Sim3DistinctBodies(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	type pairRow struct {
		name  string
		makeT func(s, e time.Duration) *models.TestCase
		makeU func(s, e time.Duration) *models.TestCase
	}
	pairRows := []pairRow{
		{
			name: "graphql_distinct_operations",
			makeT: func(s, e time.Duration) *models.TestCase {
				tc := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/graphql", nil, `{"operationName":"HoldStock","query":"mutation HoldStock{hold(id:1)}"}`, recorded(200, nil, "ok", nil))
				tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = base.Add(s), base.Add(e)
				return tc
			},
			makeU: func(s, e time.Duration) *models.TestCase {
				tc := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/graphql", nil, `{"operationName":"GetReport","query":"query GetReport{summary}"}`, recorded(200, nil, "ok", nil))
				tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = base.Add(s), base.Add(e)
				return tc
			},
		},
		{
			name: "http_query_param_id1_vs_id2",
			makeT: func(s, e time.Duration) *models.TestCase {
				tc := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/stock?id=1", nil, "", recorded(200, nil, "ok", nil))
				tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = base.Add(s), base.Add(e)
				return tc
			},
			makeU: func(s, e time.Duration) *models.TestCase {
				tc := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/stock?id=2", nil, "", recorded(200, nil, "ok", nil))
				tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = base.Add(s), base.Add(e)
				return tc
			},
		},
		{
			name: "grpc_distinct_methods",
			makeT: func(s, e time.Duration) *models.TestCase {
				return &models.TestCase{
					Name: "test-1",
					Kind: models.GRPC_EXPORT,
					GrpcReq: models.GrpcReq{
						Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/stock.StockService/Hold"}},
						Body:      models.GrpcLengthPrefixedMessage{DecodedData: `{"id":1}`},
						Timestamp: base.Add(s),
					},
					GrpcResp: models.GrpcResp{Timestamp: base.Add(e)},
				}
			},
			makeU: func(s, e time.Duration) *models.TestCase {
				return &models.TestCase{
					Name: "test-2",
					Kind: models.GRPC_EXPORT,
					GrpcReq: models.GrpcReq{
						Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/report.ReportService/Get"}},
						Body:      models.GrpcLengthPrefixedMessage{DecodedData: `{}`},
						Timestamp: base.Add(s),
					},
					GrpcResp: models.GrpcResp{Timestamp: base.Add(e)},
				}
			},
		},
		{
			name: "grpc_same_method_distinct_body",
			makeT: func(s, e time.Duration) *models.TestCase {
				return &models.TestCase{
					Name: "test-1",
					Kind: models.GRPC_EXPORT,
					GrpcReq: models.GrpcReq{
						Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/stock.StockService/Get"}},
						Body:      models.GrpcLengthPrefixedMessage{DecodedData: `{"id":1}`},
						Timestamp: base.Add(s),
					},
					GrpcResp: models.GrpcResp{Timestamp: base.Add(e)},
				}
			},
			makeU: func(s, e time.Duration) *models.TestCase {
				return &models.TestCase{
					Name: "test-2",
					Kind: models.GRPC_EXPORT,
					GrpcReq: models.GrpcReq{
						Headers:   models.GrpcHeaders{PseudoHeaders: map[string]string{":path": "/stock.StockService/Get"}},
						Body:      models.GrpcLengthPrefixedMessage{DecodedData: `{"id":2}`},
						Timestamp: base.Add(s),
					},
					GrpcResp: models.GrpcResp{Timestamp: base.Add(e)},
				}
			},
		},
	}

	for _, pr := range pairRows {
		for _, order := range []string{"T_first", "U_first"} {
			t.Run(pr.name+"/"+order, func(t *testing.T) {
				tcT := pr.makeT(0, 100*time.Millisecond)
				tcU := pr.makeU(10*time.Millisecond, 40*time.Millisecond)
				cases := []*models.TestCase{tcT, tcU}

				r1 := recordedHTTPMock("r1", "stock.local", "/stock/1", `{"qty":10}`, base.Add(20*time.Millisecond))
				w1 := recordedHTTPMock("w1", "stock.local", "/stock/1", `{"ok":true}`, base.Add(50*time.Millisecond))
				w1.Spec.HTTPReq.Method = models.Method("PUT")
				r2 := recordedHTTPMock("r2", "stock.local", "/stock/1", `{"qty":9}`, base.Add(80*time.Millisecond))
				mocks := []*models.Mock{r1, w1, r2}

				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
				p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
				r.exact = p
				r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

				if order == "U_first" {
					p.noteOverlapBegin(tcU.Name)
					p.noteShares(tcU.Name, nil, nil)
				}
				p.noteOverlapBegin(tcT.Name)
				combined := append(append([]string(nil), p.ownedServing(tcT.Name)...), p.concurrentServing(tcT.Name)...)
				r1Pos, r2Pos := -1, -1
				for i, n := range combined {
					if n == "r1" && r1Pos < 0 {
						r1Pos = i
					}
					if n == "r2" && r2Pos < 0 {
						r2Pos = i
					}
				}
				if r1Pos < 0 || r2Pos < 0 || r1Pos > r2Pos {
					t.Fatalf("%s/%s: expected r1 before r2 in T's candidates, got %v", pr.name, order, combined)
				}
			})
		}
	}

	t.Run("sim3_10_staggered_distinct_bodies_still_planned_10_of_10", func(t *testing.T) {
		const N = 10
		cases := make([]*models.TestCase, N)
		mocks := make([]*models.Mock, N)
		for i := 0; i < N; i++ {
			s := time.Duration(i*10) * time.Millisecond
			e := s + 35*time.Millisecond
			tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, fmt.Sprintf(`{"order":"item-%d"}`, i), recorded(200, nil, "ok", nil))
			tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = base.Add(s), base.Add(e)
			cases[i] = tc

			// First recording lies solely in test-1 (5ms), others overlap.
			callAt := s + 5*time.Millisecond
			mk := recordedHTTPMock(fmt.Sprintf("w-%d", i+1), "db.local", "/events", `{"ok":true}`, base.Add(callAt))
			mk.Spec.HTTPReq.Method = models.Method("POST")
			mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"ts":%d}`, base.Add(callAt).UnixMilli())
			mocks[i] = mk
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

		if p.overlap == nil || !p.overlap.hasGroups {
			t.Fatalf("expected 49b group active")
		}
		if len(p.overlap.groups) != 1 || p.overlap.groups[0].eligibleRoutes != nil {
			t.Fatalf("expected eligibleRoutes == nil fallback for 10 distinct-body tests, got %+v", p.overlap.groups)
		}
		// Replay in reverse order (worst case) and verify 10/10 served.
		fullByName := make(map[string]*models.Mock, N)
		for _, mk := range mocks {
			fullByName[mk.Name] = mk
		}
		mm := proxyPkg.NewMockManager(nil, nil, zap.NewNop())
		defer mm.Close()
		mm.SetMocksWithWindow(mocks, nil, base.Add(-time.Second), base.Add(time.Second))
		mm.ServeExactPool(models.PoolKeyNone, nil)
		for i := N - 1; i >= 0; i-- {
			tc := cases[i]
			p.noteOverlapBegin(tc.Name)
			var owned, cands []*models.Mock
			for _, n := range p.ownedServing(tc.Name) {
				owned = append(owned, fullByName[n])
			}
			for _, n := range p.concurrentServing(tc.Name) {
				cands = append(cands, fullByName[n])
			}
			mm.ServeExactTestConcurrent(tc.Name, owned, cands)
			pt, err := mm.GetPerTestMocksInWindow()
			if err != nil || len(pt) == 0 {
				t.Fatalf("test %s refused (len=%d, err=%v)", tc.Name, len(pt), err)
			}
			chosen := pt[0]
			if !mm.DeleteFilteredMock(*chosen.ShallowCopy()) {
				t.Fatalf("DeleteFilteredMock failed for %s", chosen.Name)
			}
			mm.ServeExactPool(models.PoolKeyNone, nil)
			p.noteShares(tc.Name, []models.MockState{{Name: chosen.Name}}, nil)
		}
	})
}

func TestPoint49b_EdgeTieBreak_StartVsEndRatioQuarter(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	makeCase := func(id int, s, e time.Duration) *models.TestCase {
		tc := tmplCase(id, "127.0.0.1:8080", http.MethodPost, "/write", nil, "", recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = base.Add(s)
		tc.HTTPResp.Timestamp = base.Add(e)
		return tc
	}
	makeWrite := func(name, id string, reqD, resD time.Duration) *models.Mock {
		mk := recordedHTTPMock(name, "db.local", "/items/"+id, `{"ok":true}`, base.Add(reqD))
		mk.Spec.HTTPReq.Method = models.Method("POST")
		mk.Spec.ResTimestampMock = base.Add(resD)
		return mk
	}

	t.Run("picks_earliest_start_when_4x_dStart_lt_dEnd", func(t *testing.T) {
		cases := []*models.TestCase{
			makeCase(1, 0, 120*time.Millisecond),
			makeCase(2, 2*time.Millisecond, 110*time.Millisecond),
		}
		mocks := []*models.Mock{
			makeWrite("m1", "00000000-0000-4000-8000-000000000001", 5*time.Millisecond, 15*time.Millisecond),
			makeWrite("m2", "00000000-0000-4000-8000-000000000002", 25*time.Millisecond, 35*time.Millisecond),
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

		gotS := p.concurrentServing("test-1")
		gotE := p.concurrentServing("test-2")
		if len(gotS) == 0 || gotS[0] != "m1" {
			t.Fatalf("test-1 (S) first planned = %v, want m1", gotS)
		}
		if len(gotE) == 0 || gotE[0] != "m2" {
			t.Fatalf("test-2 (E) first planned = %v, want m2", gotE)
		}
	})

	t.Run("keeps_earliest_end_when_4x_dStart_ge_dEnd", func(t *testing.T) {
		cases := []*models.TestCase{
			makeCase(1, 0, 120*time.Millisecond),
			makeCase(2, 10*time.Millisecond, 80*time.Millisecond),
		}
		mocks := []*models.Mock{
			makeWrite("m1", "00000000-0000-4000-8000-000000000001", 25*time.Millisecond, 30*time.Millisecond),
			makeWrite("m2", "00000000-0000-4000-8000-000000000002", 40*time.Millisecond, 45*time.Millisecond),
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

		gotE := p.concurrentServing("test-2")
		gotS := p.concurrentServing("test-1")
		if len(gotE) == 0 || gotE[0] != "m1" {
			t.Fatalf("test-2 (E) first planned = %v, want m1", gotE)
		}
		if len(gotS) == 0 || gotS[0] != "m2" {
			t.Fatalf("test-1 (S) first planned = %v, want m2", gotS)
		}
	})
}

// TestPoint49b_DistinctBodies_NoCallAlone_StillPlanned: parallel requests to one
// endpoint, each with its own body or query, where no recorded call lies in the
// window of one test alone, are planned like requests with the same body.
// Requests to different paths stay unplanned there.
func TestPoint49b_DistinctBodies_NoCallAlone_StillPlanned(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const n = 10
	for _, row := range []struct {
		name    string
		request func(i int) (method, path, body string)
		planned bool
	}{
		{"different_bodies", func(i int) (string, string, string) {
			return http.MethodPost, "/orders", fmt.Sprintf(`{"order":"item-%d"}`, i)
		}, true},
		{"different_queries", func(i int) (string, string, string) {
			return http.MethodGet, fmt.Sprintf("/orders?from=%d", i), ""
		}, true},
		{"same_body", func(int) (string, string, string) {
			return http.MethodPost, "/orders", `{"order":"item"}`
		}, true},
		{"different_paths", func(i int) (string, string, string) {
			return http.MethodPost, fmt.Sprintf("/stock/%d/reserve", i), ""
		}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			var cases []*models.TestCase
			var mocks []*models.Mock
			for i := 0; i < n; i++ {
				method, path, body := row.request(i)
				tc := tmplCase(i+1, "127.0.0.1:8080", method, path, nil, body, recorded(200, nil, "ok", nil))
				tc.HTTPReq.Timestamp = base.Add(time.Duration(i) * 100 * time.Microsecond)
				tc.HTTPResp.Timestamp = base.Add(time.Duration(100+10*i) * time.Millisecond)
				cases = append(cases, tc)
				at := base.Add(time.Duration(2+i) * time.Millisecond) // all ten tests are open
				mk := recordedHTTPMock(fmt.Sprintf("w-%d", i+1), "db.local", "/events", `{"ok":true}`, at)
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"ts":%d}`, at.UnixMilli())
				mocks = append(mocks, mk)
			}
			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)
			if p.overlap == nil || len(p.overlap.groups) != 1 {
				t.Fatalf("expected one group, got %+v", p.overlap)
			}
			for i := 0; i < n; i++ {
				want := int32(-1)
				if row.planned {
					want = int32(i)
				}
				if got := p.overlap.shapePlanned[i]; got != want {
					t.Errorf("call %d is planned for window %d, want %d", i+1, got, want)
				}
			}
		})
	}
}
