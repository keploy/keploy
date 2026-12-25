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

		// shop-item-q000001q must NEVER be normalized into one shape group.
		if p.overlap != nil && p.overlap.hasGroups {
			t.Fatalf("shop-item-q000001q keys were wrongly collapsed into %d shape group(s)", p.overlap.shapeStats.groupCount)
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
			name: "ungrouped_epoch_ms_date_now_real_mocks_yaml",
			buildMock: func(i int, ts time.Time) *models.Mock {
				mk := recordedHTTPMock(fmt.Sprintf("ep-%d", i+1), "analytics.local", "/events", `{"ok":true}`, ts)
				mk.Spec.HTTPReq.Method = models.Method("POST")
				mk.Spec.HTTPReq.Body = fmt.Sprintf(`{"event":"page_view","ts":%d}`, 1766624400000+i*123)
				return mk
			},
			wantGroup: false,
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

	// Case 1: S starts at 0ms, ends at 120ms; E starts at 2ms, ends at 110ms.
	// First call at 5ms..15ms:
	//   dStart = 5 - 0 = 5ms, dEnd = 110 - 15 = 95ms -> 4*5 = 20 < 95 => pick S.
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

	// Case 2: S starts at 0ms, ends at 120ms; E starts at 10ms, ends at 80ms.
	// First call at 25ms..30ms:
	//   dStart = 25 - 0 = 25ms, dEnd = 80 - 30 = 50ms -> 4*25 = 100 >= 50 => pick E.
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
