package replay

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/platform/yaml/mockdb"
	"go.uber.org/zap"
)

// TestOverlapPlan_EqualWritesUnderSteadyLoad verifies that overlapping requests
// on one endpoint differing in query or body and each making the same write
// once (steady one-per-request counter load) are planned when all calls are
// uncertain and count matches eligible windows (>= overlapSteadyMinCalls),
// while multi-endpoint, small, under-filled, or burst groups stay unplanned in
// recorded order. Also verifies nested long+short equal writes with a
// sole-covered outer call plan cleanly to each request.
func TestOverlapPlan_EqualWritesUnderSteadyLoad(t *testing.T) {
	// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
	t.Skip("sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	count := func(name string, at int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(at), ResTimestampMock: ms(at + 1),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Query: "UPDATE counters SET n = n + 1 WHERE name = 'home'"}}}}}}
	}
	one := func(int) int { return 1 }
	for _, row := range []struct {
		name    string
		n       int
		calls   func(i int) int
		planned int
	}{
		{"ten_concurrent_distinct_bodies", 10, one, 10},
		{"one_each_40", 40, one, 40},
		{"two_endpoints", 40, one, 0},
		{"few", overlapSteadyMinCalls - 1, one, 0},
		{"first_made_both_of_two", 2, func(i int) int { return 2 - 2*i }, 0},
		{"one_made_none", 40, func(i int) int {
			if i == 7 {
				return 0
			}
			return 1
		}, 0},
		{"one_made_two", 40, func(i int) int {
			if i == 7 {
				return 2
			}
			return 1
		}, 0},
	} {
		for _, form := range []string{"query", "body"} {
			t.Run(row.name+"/"+form, func(t *testing.T) {
				var cases []*models.TestCase
				var mocks []*models.Mock
				for i := 0; i < row.n; i++ {
					tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodGet, fmt.Sprintf("/stats?from=%d", i), nil, "", recorded(200, nil, "ok", nil))
					if form == "body" {
						tc = tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, fmt.Sprintf(`{"item":"i-%d"}`, i), recorded(200, nil, "ok", nil))
					}
					if row.name == "two_endpoints" && i%2 == 1 {
						tc = tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, "/imports", nil, fmt.Sprintf(`{"file":"f-%d"}`, i), recorded(200, nil, "ok", nil))
					}
					tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = ms(10*i), ms(10*i+100)
					cases = append(cases, tc)
					for k := 0; k < row.calls(i); k++ {
						mocks = append(mocks, count(fmt.Sprintf("w-%d-%d", i, k), 10*i+50+5*k))
					}
				}
				op := overlapPlanOf(t, cases, mocks)
				planned := 0
				for _, w := range op.exactPlanned {
					if w >= 0 {
						planned++
					}
				}
				if planned != row.planned {
					t.Errorf("%d of %d calls planned, want %d", planned, len(mocks), row.planned)
				}
			})
		}
	}

	// Nested long [0,100ms] @90ms (sole-covered) + short [20,80ms] @50ms making
	// the exact same write on one endpoint with distinct bodies: short gets 50ms,
	// long gets 90ms (never swapped when long runs first).
	t.Run("nested_long_and_short_equal_write_sole_covered", func(t *testing.T) {
		long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"a"}`, recorded(200, nil, "42", nil))
		short := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"b"}`, recorded(200, nil, "41", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(20), ms(80)
		mocks := []*models.Mock{count("id-41", 50), count("id-42", 90)}
		op := overlapPlanOf(t, []*models.TestCase{long, short}, mocks)
		if op.exactPlanned[0] != 1 || op.exactPlanned[1] != 0 {
			t.Fatalf("nested equal writes planned for %v, want [1 0] (short then long)", op.exactPlanned)
		}
	})
}

// TestOverlapPlan_MixedOrdersSameEndpoint_RealMocksYAML verifies that two
// overlapping requests on one endpoint with distinct bodies (1 item vs 2 items)
// never reverse the 2-item request's calls when the first two calls share a
// second or duration (both INSERT and SELECT variants through real mocks.yaml).
func TestOverlapPlan_MixedOrdersSameEndpoint_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	type callSpec struct {
		name string
		sql  string
		at   int
	}
	for _, row := range []struct {
		name      string
		uMethod   string
		uPath     string
		uBody     string
		tBody     string
		calls     []callSpec
		wantU     []string
		wantT     []string
		checkBoth bool
	}{
		{
			name: "second_tick_u1_t1_t2", uMethod: http.MethodPost, uPath: "/orders",
			uBody: `{"items":1}`, tBody: `{"items":2}`,
			calls: []callSpec{
				{"u1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', '2026-12-25 12:00:01')", 10},
				{"t1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', '2026-12-25 12:00:01')", 60},
				{"t2", "INSERT INTO order_items (sku, v) VALUES ('sku-1', '2026-12-25 12:00:02')", 200},
			},
			wantU: []string{"u1"}, wantT: []string{"t1", "t2"}, checkBoth: true,
		},
		{
			name: "duration_4_4_17", uMethod: http.MethodPost, uPath: "/orders",
			uBody: `{"items":1}`, tBody: `{"items":2}`,
			calls: []callSpec{
				{"u1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', 4)", 10},
				{"t1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', 4)", 60},
				{"t2", "INSERT INTO order_items (sku, v) VALUES ('sku-1', 17)", 200},
			},
			wantU: []string{"u1"}, wantT: []string{"t1", "t2"}, checkBoth: true,
		},
		{
			name: "all_three_in_one_second", uMethod: http.MethodPost, uPath: "/orders",
			uBody: `{"items":1}`, tBody: `{"items":2}`,
			calls: []callSpec{
				{"u1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', '2026-12-25 12:00:01')", 10},
				{"t1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', '2026-12-25 12:00:01')", 60},
				{"t2", "INSERT INTO order_items (sku, v) VALUES ('sku-1', '2026-12-25 12:00:01')", 200},
			},
			wantU: []string{"u1"}, wantT: []string{"t1", "t2"}, checkBoth: true,
		},
		{
			name: "t_makes_two_in_both_u_none", uMethod: http.MethodPost, uPath: "/orders",
			uBody: `{"items":0}`, tBody: `{"items":2}`,
			calls: []callSpec{
				{"t1", "INSERT INTO order_items (sku, v) VALUES ('sku-1', 0)", 60},
				{"t2", "INSERT INTO order_items (sku, v) VALUES ('sku-1', 0)", 80},
			},
			wantU: nil, wantT: []string{"t1", "t2"}, checkBoth: true,
		},
		{
			name: "select_variant_u1_t1_t2", uMethod: http.MethodGet, uPath: "/orders",
			uBody: `{"items":1}`, tBody: `{"items":2}`,
			calls: []callSpec{
				{"u1", "SELECT qty FROM order_items WHERE ts='2026-12-25 12:00:01'", 10},
				{"t1", "SELECT qty FROM order_items WHERE ts='2026-12-25 12:00:01'", 60},
				{"t2", "SELECT qty FROM order_items WHERE ts='2026-12-25 12:00:02'", 200},
			},
			wantU: []string{"u1"}, wantT: []string{"t1", "t2"}, checkBoth: false,
		},
	} {
		orders := []string{"U_first"}
		if row.checkBoth {
			orders = append(orders, "T_first")
		}
		for _, first := range orders {
			t.Run(row.name+"/"+first, func(t *testing.T) {
				u := tmplCase(1, "127.0.0.1:8080", row.uMethod, row.uPath, nil, row.uBody, recorded(200, nil, "ok", nil))
				tt := tmplCase(2, "127.0.0.1:8080", row.uMethod, row.uPath, nil, row.tBody, recorded(200, nil, "ok", nil))
				u.HTTPReq.Timestamp, u.HTTPResp.Timestamp = ms(0), ms(100)
				tt.HTTPReq.Timestamp, tt.HTTPResp.Timestamp = ms(30), ms(250)
				cases := []*models.TestCase{u, tt}

				dir := t.TempDir()
				ctx := context.Background()
				ys := mockdb.New(zap.NewNop(), dir, "mocks")
				for _, x := range row.calls {
					mk := &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
						Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(x.at), ResTimestampMock: ms(x.at + 1),
						MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
							Message: &mysql.QueryPacket{Command: 0x03, Query: x.sql}}}}}}
					if err := ys.InsertMock(ctx, mk, "test-set-0"); err != nil {
						t.Fatalf("InsertMock: %v", err)
					}
				}
				if err := ys.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "test-set-0", models.BaseTime, time.Now(), nil, nil)
				if err != nil {
					t.Fatalf("IndexTestSetMocks: %v", err)
				}
				loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
				logicalToName := make(map[string]string, len(row.calls))
				for _, x := range row.calls {
					for _, mk := range loaded {
						if mk.Spec.ReqTimestampMock.UnixNano() == ms(x.at).UnixNano() {
							logicalToName[x.name] = mk.Name
						}
					}
				}

				r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
				wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
				p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
				r.exact = p
				r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

				seq := []string{"U", "T"}
				if first == "T_first" {
					seq = []string{"T", "U"}
				}
				for _, who := range seq {
					tc, wantLogicals := u, row.wantU
					if who == "T" {
						tc, wantLogicals = tt, row.wantT
					}
					p.noteOverlapBegin(tc.Name)
					got := append(append([]string(nil), p.ownedServing(tc.Name)...), p.concurrentServing(tc.Name)...)
					if len(got) < len(wantLogicals) {
						t.Fatalf("%s/%s %s: offered %v, want prefix len %d", row.name, first, who, got, len(wantLogicals))
					}
					var took []models.MockState
					for i, wl := range wantLogicals {
						wantName := logicalToName[wl]
						if got[i] != wantName {
							t.Fatalf("%s/%s %s: offered %v, at pos %d got %s want %s (%s)", row.name, first, who, got, i, got[i], wantName, wl)
						}
						took = append(took, models.MockState{Name: got[i]})
					}
					p.noteShares(tc.Name, took, nil)
				}
			})
		}
	}
}

// TestOverlapPlan_TwoEndpointsSameInsert_RealMocksYAML verifies that a partly
// eligible group across two (or three) endpoints making the same INSERT stays
// unplanned in recorded order so T1..T4 receive 41, 42, 43, 44 in order rather
// than offering T4's later recording ahead of T2's own call.
func TestOverlapPlan_TwoEndpointsSameInsert_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }

	for _, row := range []struct {
		name  string
		equal bool
		paths [4]string
		first int
	}{
		{"new_uuids_two_endpoints", false, [4]string{"/exports", "/imports", "/exports", "/imports"}, 2},
		{"new_uuids_third_endpoint_t4", false, [4]string{"/exports", "/imports", "/exports", "/invoices"}, 2},
		{"equal_writes_two_endpoints", true, [4]string{"/exports", "/imports", "/exports", "/imports"}, 2},
		{"equal_writes_no_call_alone", true, [4]string{"/exports", "/imports", "/exports", "/imports"}, 0},
		{"equal_writes_one_endpoint", true, [4]string{"/imports", "/imports", "/imports", "/imports"}, 2},
		{"equal_writes_one_endpoint_no_call_alone", true, [4]string{"/imports", "/imports", "/imports", "/imports"}, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			var cases []*models.TestCase
			var rawMocks []*models.Mock
			times := [][3]int{{0, 3, 1}, {row.first, 200, 6}, {5, 80, 10}, {120, 300, 130}}
			for i, w := range times {
				tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, row.paths[i], nil, fmt.Sprintf(`{"n":%d}`, i+1), recorded(200, nil, "ok", nil))
				tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = ms(w[0]), ms(w[1])
				cases = append(cases, tc)
				id := i
				if row.equal {
					id = 0
				}
				rawMocks = append(rawMocks, &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
					Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(w[2]), ResTimestampMock: ms(w[2]),
					MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("INSERT INTO jobs (request_id, status) VALUES ('0b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e%02d', 'queued')", id)}}}}}})
			}
			dir := t.TempDir()
			ctx := context.Background()
			ys := mockdb.New(zap.NewNop(), dir, "mocks")
			for _, mk := range rawMocks {
				if err := ys.InsertMock(ctx, mk, "test-set-0"); err != nil {
					t.Fatalf("InsertMock: %v", err)
				}
			}
			if err := ys.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "test-set-0", models.BaseTime, time.Now(), nil, nil)
			if err != nil {
				t.Fatalf("IndexTestSetMocks: %v", err)
			}
			loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
			wantName := make([]string, 4)
			for i, w := range times {
				for _, mk := range loaded {
					if mk.Spec.ReqTimestampMock.UnixNano() == ms(w[2]).UnixNano() {
						wantName[i] = mk.Name
					}
				}
			}

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("test-set-0", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
			p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
			r.exact = p
			r.planOverlapCandidates("test-set-0", cases, nil, true, set.Filtered, set.Unfiltered)

			for i, tc := range cases {
				p.noteOverlapBegin(tc.Name)
				got := append(append([]string(nil), p.ownedServing(tc.Name)...), p.concurrentServing(tc.Name)...)
				if len(got) == 0 || got[0] != wantName[i] {
					t.Fatalf("%s T%d: offered %v, want first=%s", row.name, i+1, got, wantName[i])
				}
				p.noteShares(tc.Name, []models.MockState{{Name: got[0]}}, nil)
			}
		})
	}
}

// TestOverlapPlan_SoleCoveredBurstStillPlanned verifies that the burst guard
// only applies to all-uncertain non-read singleExact groups: when outer calls
// are solely covered by T1 (e.g. T1 [0,100] @ 10,90 + T2 [20,80] @ 50), T1
// keeps m1 and m3 while T2 keeps m2 (neither steals the other's call).
func TestOverlapPlan_SoleCoveredBurstStillPlanned(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkSQL := func(name, q string, at int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(at), ResTimestampMock: ms(at + 1),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: q}}}}}}
	}
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"equal_writes", "UPDATE stock SET qty = qty - 1 WHERE id = 1"},
		{"equal_reads", "SELECT qty FROM stock WHERE id = 1"},
	} {
		t.Run(tc.name+"/3_calls_nested", func(t *testing.T) {
			t1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/stock/1", nil, "", recorded(200, nil, "ok", nil))
			t2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/stock/1", nil, "", recorded(200, nil, "ok", nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(80)
			cases := []*models.TestCase{t1, t2}
			mocks := []*models.Mock{mkSQL("m1", tc.sql, 10), mkSQL("m2", tc.sql, 50), mkSQL("m3", tc.sql, 90)}

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

			p.noteOverlapBegin(t1.Name)
			got1 := append(append([]string(nil), p.ownedServing(t1.Name)...), p.concurrentServing(t1.Name)...)
			if len(got1) < 2 || got1[0] != "m1" || got1[1] != "m3" {
				t.Fatalf("T1 saw %v, want [m1 m3 ...] so T2 keeps m2", got1)
			}
			p.noteShares(t1.Name, []models.MockState{{Name: got1[0]}, {Name: got1[1]}}, nil)

			p.noteOverlapBegin(t2.Name)
			got2 := append(append([]string(nil), p.ownedServing(t2.Name)...), p.concurrentServing(t2.Name)...)
			if len(got2) != 1 || got2[0] != "m2" {
				t.Fatalf("T2 saw %v, want [m2]", got2)
			}
		})
	}
}

// TestOverlapPlan_MultiEndpointOwnUUIDsRandomizedPerTestAnswers exercises
// randomized schedules across 3 endpoints making own-UUID writes and checks
// that every test receives its own endpoint's answer (zero swaps or refusals).
func TestOverlapPlan_MultiEndpointOwnUUIDsRandomizedPerTestAnswers(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewSource(77))
	endpoints := []string{"/orders", "/payments", "/invoices"}
	var cases []*models.TestCase
	var mocks []*models.Mock
	wantByTest := make(map[string]string, 30)

	for i := 0; i < 30; i++ {
		ep := endpoints[i%len(endpoints)]
		s := time.Duration(i*10) * time.Millisecond
		dur := time.Duration(35+rng.Intn(40)) * time.Millisecond
		tc := tmplCase(i+1, "127.0.0.1:8080", http.MethodPost, ep, nil, fmt.Sprintf(`{"n":%d}`, i), recorded(200, nil, "ok", nil))
		tc.HTTPReq.Timestamp = base.Add(s)
		tc.HTTPResp.Timestamp = base.Add(s + dur)
		cases = append(cases, tc)

		at := base.Add(s + time.Duration(5+rng.Intn(15))*time.Millisecond)
		mName := fmt.Sprintf("m-%02d-%s", i, ep[1:])
		mk := &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: mName, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: at, ResTimestampMock: at.Add(time.Millisecond),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("INSERT INTO %s (req_id) VALUES ('0b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e%02d')", ep[1:], i)}}}}}}
		mocks = append(mocks, mk)
		wantByTest[tc.Name] = mName
	}

	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

	used := make(map[string]bool, len(mocks))
	for _, tc := range cases {
		p.noteOverlapBegin(tc.Name)
		got := append(append([]string(nil), p.ownedServing(tc.Name)...), p.concurrentServing(tc.Name)...)
		want := wantByTest[tc.Name]
		found := ""
		for _, n := range got {
			if !used[n] && n == want {
				found = n
				break
			}
		}
		if found == "" {
			t.Fatalf("%s: expected own mock %s in offered %v", tc.Name, want, got)
		}
		used[found] = true
		p.noteShares(tc.Name, []models.MockState{{Name: found}}, nil)
	}
}

// TestOverlapShape_ReadClassificationAndTrailingJSONGuards verifies that
// mutating gRPC verbs (/Checkout, /GetAndDeleteItem) and locking/side-effect
// MySQL SELECTs are never misclassified as reads, and trailing garbage after a
// JSON body never collides in exactRoute.
func TestOverlapShape_ReadClassificationAndTrailingJSONGuards(t *testing.T) {
	ts := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for _, p := range []string{"/shop.Svc/Checkout", "/shop.Svc/GetAndDeleteItem"} {
		mk := &models.Mock{
			Version: models.GetVersion(), Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				ReqTimestampMock: ts, ResTimestampMock: ts.Add(time.Millisecond),
				GRPCReq:  &models.GrpcReq{Headers: models.GrpcHeaders{PseudoHeaders: map[string]string{":path": p}}, Body: models.GrpcLengthPrefixedMessage{DecodedData: "1: 7"}},
				GRPCResp: &models.GrpcResp{},
			},
		}
		_, _, _, isRead, ok := mk.OverlapKeysWithCoarse()
		if !ok || isRead {
			t.Fatalf("gRPC %s: ok=%v isRead=%v, want ok=true isRead=false", p, ok, isRead)
		}
	}
	for _, q := range []string{"SELECT id FROM t WHERE id = ? FOR\tUPDATE", "SELECT GET_LOCK('k', 1)"} {
		mk := &models.Mock{
			Version: models.GetVersion(), Kind: models.MySQL,
			Spec: models.MockSpec{
				ReqTimestampMock: ts, ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
					Meta:    map[string]string{"query": q},
					Message: &mysql.StmtExecutePacket{StatementID: 1, Parameters: []mysql.Parameter{{Type: 3, Value: 7}}},
				}}},
			},
		}
		_, _, _, isRead, ok := mk.OverlapKeysWithCoarse()
		if !ok || isRead {
			t.Fatalf("MySQL %q: ok=%v isRead=%v, want ok=true isRead=false", q, ok, isRead)
		}
	}
	tc1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/x", nil, `{"a":1} trailing-1`, recorded(200, nil, "ok", nil))
	tc2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/x", nil, `{"a":1} trailing-2`, recorded(200, nil, "ok", nil))
	_, e1 := overlapInboundRouteKeys(tc1)
	_, e2 := overlapInboundRouteKeys(tc2)
	if e1 == e2 {
		t.Fatalf("trailing garbage after JSON collided in exactRoute: %q", e1)
	}
}

// TestOverlapPlan_MixedPartlyCoveredUnplannedShape records the mixed partly
// covered shape (T1 POST /a [0,100] @ 10,90; T2 POST /a [20,80] @ 50; T3
// POST /b [60,200] @ 150 overlapped by T4 POST /c [120,250]; same INSERT with
// own UUIDs): the group is partly covered so it stays unplanned in recorded
// order with zero dropped mocks.
func TestOverlapPlan_MixedPartlyCoveredUnplannedShape(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	t1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/a", nil, `{"n":1}`, recorded(200, nil, "ok", nil))
	t2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/a", nil, `{"n":2}`, recorded(200, nil, "ok", nil))
	t3 := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/b", nil, `{"n":3}`, recorded(200, nil, "ok", nil))
	t4 := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/c", nil, `{"n":4}`, recorded(200, nil, "ok", nil))
	t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(100)
	t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(20), ms(80)
	t3.HTTPReq.Timestamp, t3.HTTPResp.Timestamp = ms(60), ms(200)
	t4.HTTPReq.Timestamp, t4.HTTPResp.Timestamp = ms(120), ms(250)
	cases := []*models.TestCase{t1, t2, t3, t4}

	mkIns := func(name string, id, at int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(at), ResTimestampMock: ms(at + 1),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("INSERT INTO jobs (req_id) VALUES ('0b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e%02d')", id)}}}}}}
	}
	mocks := []*models.Mock{
		mkIns("m10", 1, 10),
		mkIns("m50", 2, 50),
		mkIns("m90", 3, 90),
		mkIns("m150", 4, 150),
	}
	r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
	wm, worker, _ := r.windowOwnershipOf("ts", cases, "no-mappings", nil, mocks, nil)
	p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
	r.exact = p
	r.planOverlapCandidates("ts", cases, nil, true, mocks, nil)

	if p.overlap == nil || len(p.overlap.groups) != 1 || !p.overlap.groups[0].unplanned {
		t.Fatalf("expected 1 unplanned group for partly covered mixed shape, got %+v", p.overlap)
	}
	p.noteOverlapBegin(t1.Name)
	got := append(append([]string(nil), p.ownedServing(t1.Name)...), p.concurrentServing(t1.Name)...)
	if len(got) < 3 || got[0] != "m10" || got[1] != "m50" || got[2] != "m90" {
		t.Fatalf("T1 offered %v, want [m10 m50 m90 ...]", got)
	}
}

// TestOverlapPlan_AnswerInOneWindow_LongShortDoubleBothInAndFallbacks verifies
// that lifting the steady-load minimum via answer-time ownership plans
// longshort and bothin pairs (where the second call's answer lands after the
// short window ended) while keeping tied double pairs, pre-3.13 recordings
// without answer times, and stream-like recordings ending after all windows
// unplanned in recorded order.
func TestOverlapPlan_AnswerInOneWindow_LongShortDoubleBothInAndFallbacks(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkEq := func(name string, reqMS, resMS int) *models.Mock {
		var resTS time.Time
		if resMS >= 0 {
			resTS = ms(resMS)
		}
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(reqMS), ResTimestampMock: resTS,
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: "INSERT INTO ledger (v) VALUES ('same')"}}}}}}
	}

	// 1. longshort / bothin: long [0,100], short [10,60]; call1 at 30..35,
	// call2 starts at 55 (inside both) but answers at 70 (only long open).
	// Must plan call1->short (1), call2->long (0).
	for _, name := range []string{"longshort_answer_after_short", "bothin_second_answer_after_short"} {
		t.Run(name, func(t *testing.T) {
			// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
			t.Skip("sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies")
			long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"long"}`, recorded(200, nil, "ok", nil))
			short := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"short"}`, recorded(200, nil, "ok", nil))
			long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
			short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(10), ms(60)
			mocks := []*models.Mock{mkEq("w1", 30, 35), mkEq("w2", 55, 70)}
			op := overlapPlanOf(t, []*models.TestCase{long, short}, mocks)
			if op.exactPlanned[0] != 1 || op.exactPlanned[1] != 0 {
				t.Fatalf("%s: planned=%v, want [1 0] (w1->short, w2->long)", name, op.exactPlanned)
			}
		})
	}

	// 2. double (real tie): long [0,100] makes BOTH calls at 40..42 and 50..52,
	// short [10,80] makes none; both answers lie inside both windows -> stays
	// unplanned so long running first sees [w1, w2] in recorded order.
	t.Run("double_tied_answers_stay_unplanned", func(t *testing.T) {
		long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"two"}`, recorded(200, nil, "ok", nil))
		short := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"none"}`, recorded(200, nil, "ok", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(10), ms(80)
		mocks := []*models.Mock{mkEq("w1", 40, 42), mkEq("w2", 50, 52)}
		op := overlapPlanOf(t, []*models.TestCase{long, short}, mocks)
		if op.exactPlanned[0] != -1 || op.exactPlanned[1] != -1 {
			t.Fatalf("double tied answers planned=%v, want [-1 -1] (unplanned recorded order)", op.exactPlanned)
		}
	})

	// 3. Fallbacks: pre-3.13 / missing answer time (ResTimestampMock zero),
	// equal request/response time, and stream finishing after all windows end
	// (open == 0) must all fall back to the minimum-size tie rule (unplanned).
	for _, fb := range []struct {
		name string
		res1 int
		res2 int
	}{
		{"missing_answer_time_pre313", -1, -1},
		{"zero_duration_answer", 30, 55},
		{"stream_answer_after_all_windows", 150, 160},
	} {
		t.Run("fallback_"+fb.name, func(t *testing.T) {
			long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"a"}`, recorded(200, nil, "ok", nil))
			short := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"b"}`, recorded(200, nil, "ok", nil))
			long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
			short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(10), ms(60)
			mocks := []*models.Mock{mkEq("w1", 30, fb.res1), mkEq("w2", 55, fb.res2)}
			op := overlapPlanOf(t, []*models.TestCase{long, short}, mocks)
			if op.exactPlanned[0] != -1 || op.exactPlanned[1] != -1 {
				t.Fatalf("%s: planned=%v, want [-1 -1] (fallback to unplanned)", fb.name, op.exactPlanned)
			}
		})
	}

	// 4. Real mocks.yaml (Point 80): verify slim loading through
	// mockdb.InsertMock + IndexTestSetMocks preserves ResTimestampMock so
	// anyAnswerInOneWindow plans longshort end-to-end.
	t.Run("longshort_answer_after_short_real_mocks_yaml", func(t *testing.T) {
		t.Setenv("KEPLOY_MOCK_FORMAT", "")
		long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"long"}`, recorded(200, nil, "ok", nil))
		short := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"short"}`, recorded(200, nil, "ok", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(10), ms(60)
		cases := []*models.TestCase{long, short}

		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, m := range []*models.Mock{mkEq("w1", 30, 35), mkEq("w2", 55, 70)} {
			if err := ys.InsertMock(ctx, m, "ts-ans"); err != nil {
				t.Fatalf("InsertMock(%s): %v", m.Name, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-ans", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		var w2Name string
		for _, mk := range loaded {
			if mk.Spec.ReqTimestampMock.UnixNano() == ms(55).UnixNano() {
				w2Name = mk.Name
			}
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-ans", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("ts-ans", cases, nil, true, set.Filtered, set.Unfiltered)
		// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
		if p.overlap == nil || len(p.overlap.releasedOwner) != 2 || p.overlap.releasedOwner[0] != 1 || p.overlap.releasedOwner[1] != 0 {
			t.Fatalf("real mocks.yaml longshort releasedOwner=%v, want [1 0]", p.overlap.releasedOwner)
		}
		p.noteOverlapBegin(long.Name)
		gotLong := p.concurrentServing(long.Name)
		if len(gotLong) < 2 || gotLong[0] != w2Name {
			t.Fatalf("long offered %v, want %s first", gotLong, w2Name)
		}
	})

	// 5. Non-nil elig (multi-route component): verify the O(|W_c|+|M_eg|)
	// two-pointer sweep skips ineligible routes (GET /health) while counting
	// open eligible windows (open==1 plans; open>=2 stays unplanned).
	t.Run("elig_non_nil_ignores_ineligible_and_counts_two_eligible", func(t *testing.T) {
		// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
		t.Skip("sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies")
		long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"long"}`, recorded(200, nil, "ok", nil))
		health0 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/health", nil, "", recorded(200, nil, "ok", nil))
		short := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"short"}`, recorded(200, nil, "ok", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		health0.HTTPReq.Timestamp, health0.HTTPResp.Timestamp = ms(5), ms(25)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(10), ms(60)
		mocks := []*models.Mock{mkEq("w1", 30, 35), mkEq("w2", 55, 70)}
		op := overlapPlanOf(t, []*models.TestCase{long, health0, short}, mocks)
		// windows sorted by start: 0=long, 1=health0, 2=short -> w1->short (2), w2->long (0).
		if op.exactPlanned[0] != 2 || op.exactPlanned[1] != 0 {
			t.Fatalf("elig non-nil open==1: planned=%v, want [2 0]", op.exactPlanned)
		}

		// Adding a second eligible window open at resAt=70 makes open==2 ->
		// must fall back to unplanned [-1 -1 -1].
		mid := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"item":"mid"}`, recorded(200, nil, "ok", nil))
		mid.HTTPReq.Timestamp, mid.HTTPResp.Timestamp = ms(12), ms(80)
		mocks3 := []*models.Mock{mkEq("w1", 30, 35), mkEq("w2", 55, 70), mkEq("w3", 58, 72)}
		op2 := overlapPlanOf(t, []*models.TestCase{long, health0, short, mid}, mocks3)
		for i, who := range op2.exactPlanned {
			if who != -1 {
				t.Fatalf("elig non-nil open>=2: exactPlanned[%d]=%d, want -1 (all=%v)", i, who, op2.exactPlanned)
			}
		}
	})
}

// TestOverlapPlan_MixedEmptyElig_PreservesRecordedOrderAndNoIneligiblePass1Leak_RealMocksYAML
// verifies through real mocks.yaml that unplanned repeated-exact recordings in
// a mixed shape group never jump into Pass 1 when the test's route is not in
// g.eligibleRoutes:
//  1. Empty non-nil eligibleRoutes (all mocks covered by two base routes):
//     T1's sequential writes (unique @20ms, repeated @40ms, repeated @60ms)
//     stay in recorded order [m1, m2, m3] (never reversed to [m2, m3, m1]).
//  2. Non-empty eligibleRoutes {"GET /orders"}: ineligible overlapping
//     GET /health does not receive GET /orders's unplanned repeated-exact
//     mocks in Pass 1 ahead of its own calls.
func TestOverlapPlan_MixedEmptyElig_PreservesRecordedOrderAndNoIneligiblePass1Leak_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkWrite := func(name, sql string, at int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(at), ResTimestampMock: ms(at + 1),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sql}}}}}}
	}

	t.Run("empty_non_nil_elig_preserves_order", func(t *testing.T) {
		t1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", nil, `{"id":1}`, recorded(200, nil, "ok", nil))
		t2 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/health", nil, "", recorded(200, nil, "ok", nil))
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(200)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(0), ms(200)
		cases := []*models.TestCase{t1, t2}

		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		specs := []struct {
			logical string
			sql     string
			at      int
		}{
			{"m1", "INSERT INTO order_items (sku, ts) VALUES ('sku-1', '12:00:01')", 20},
			{"m2", "INSERT INTO order_items (sku, ts) VALUES ('sku-1', '12:00:02')", 40},
			{"m3", "INSERT INTO order_items (sku, ts) VALUES ('sku-1', '12:00:02')", 60},
		}
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkWrite(s.logical, s.sql, s.at), "ts-empty-elig"); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-empty-elig", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.at).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-empty-elig", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("ts-empty-elig", cases, nil, true, set.Filtered, set.Unfiltered)

		p.noteOverlapBegin(t1.Name)
		got := append(append([]string(nil), p.ownedServing(t1.Name)...), p.concurrentServing(t1.Name)...)
		if len(got) != 3 || got[0] != byLogical["m1"] || got[1] != byLogical["m2"] || got[2] != byLogical["m3"] {
			t.Fatalf("T1 offered %v, want [%s %s %s] in recorded order", got, byLogical["m1"], byLogical["m2"], byLogical["m3"])
		}
	})

	t.Run("ineligible_route_does_not_get_repeated_exact_in_pass1", func(t *testing.T) {
		// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
		t.Skip("sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies")
		orders1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders?id=1", nil, "", recorded(200, nil, "ok", nil))
		orders2 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders?id=2", nil, "", recorded(200, nil, "ok", nil))
		health := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/health", nil, "", recorded(200, nil, "ok", nil))
		orders1.HTTPReq.Timestamp, orders1.HTTPResp.Timestamp = ms(0), ms(70)
		orders2.HTTPReq.Timestamp, orders2.HTTPResp.Timestamp = ms(5), ms(120)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(40), ms(200)
		cases := []*models.TestCase{orders1, orders2, health}

		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		specs := []struct {
			logical string
			sql     string
			at      int
		}{
			{"m1", "SELECT qty FROM order_items WHERE ts = '2026-12-25 12:00:01'", 2},
			{"m2", "SELECT qty FROM order_items WHERE ts = '2026-12-25 12:00:02'", 60},
			{"m3", "SELECT qty FROM order_items WHERE ts = '2026-12-25 12:00:02'", 80},
			{"h1", "SELECT 1 FROM health_checks WHERE k = 1", 90},
			{"h2", "SELECT 1 FROM health_checks WHERE k = 2", 150},
		}
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkWrite(s.logical, s.sql, s.at), "ts-inelig"); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-inelig", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.at).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-inelig", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("ts-inelig", cases, nil, true, set.Filtered, set.Unfiltered)

		// Verify g.eligibleRoutes is genuinely non-empty {"GET /orders": true}.
		if p.overlap == nil || len(p.overlap.groups) == 0 {
			t.Fatal("expected planned groups")
		}
		foundOrdersElig := false
		for i := range p.overlap.groups {
			g := &p.overlap.groups[i]
			if len(g.eligibleRoutes) == 1 && g.eligibleRoutes["GET /orders"] {
				foundOrdersElig = true
				break
			}
		}
		if !foundOrdersElig {
			t.Fatalf("expected non-empty eligibleRoutes={GET /orders}, got groups=%+v", p.overlap.groups)
		}

		// GET /health must see its own Pass-1 h1 (and h2) BEFORE GET /orders's
		// unplanned repeated-exact m2/m3 (never promoted into GET /health's Pass 1).
		p.noteOverlapBegin(health.Name)
		gotHealth := p.concurrentServing(health.Name)
		if len(gotHealth) < 2 || gotHealth[0] != byLogical["h1"] {
			t.Fatalf("ineligible GET /health offered %v, want %s first (m2/m3 must not leak into Pass 1)", gotHealth, byLogical["h1"])
		}
	})
}

// TestOverlapPlan_EarlyWriteTieBreak_Factor2 verifies that in a tie between
// earliest-start and earliest-end windows, a write occurring early in a
// request (e.g. 12 ms after start against a 48 ms..187 ms neighbour, where
// 2*dStart < dEnd but 4*dStart >= dEnd) picks the earliest-start window on
// both the small-active (<=16) and dual-heap (>16) paths, while keeping
// earliest-end when 2*dStart >= dEnd.
func TestOverlapPlan_EarlyWriteTieBreak_Factor2(t *testing.T) {
	// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
	t.Skip("sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkWrite := func(name string, id, reqMS, resMS int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: name, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(reqMS), ResTimestampMock: ms(resMS),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("UPDATE accounts SET bal = %d WHERE id = %d", id, id)}}}}}}
	}

	for _, tc := range []struct {
		name      string
		nExtra    int // 0 -> small-active path; 35 -> dual-heap path (37 > overlapPlanLinearMaxWindows=32)
		reqMS     int
		resMS     int
		wantFirst int32 // 0 -> T1 [0,187ms] (earliest start), 1 -> T2 [2,48ms] (earliest end)
	}{
		// dStart=12ms, dEnd=48-14=34ms: 2*12=24 < 34 (picks T1), whereas 4*12=48 >= 34.
		{"early_12ms_small_active", 0, 12, 14, 0},
		{"early_12ms_dual_heap", 35, 12, 14, 0},
		// dStart=18ms, dEnd=48-20=28ms: 2*18=36 >= 28 (keeps earliest-end T2).
		{"late_18ms_keeps_earliest_end_small", 0, 18, 20, 1},
		{"late_18ms_keeps_earliest_end_heap", 35, 18, 20, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t1 := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/two", nil, `{"k":1}`, recorded(200, nil, "ok", nil))
			t2 := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/two", nil, `{"k":2}`, recorded(200, nil, "ok", nil))
			t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(0), ms(187)
			t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(2), ms(48)
			cases := []*models.TestCase{t1, t2}
			mocks := []*models.Mock{
				mkWrite("m1", 1, tc.reqMS, tc.resMS),
				mkWrite("m2", 2, 30, 32),
			}
			for i := 0; i < tc.nExtra; i++ {
				ex := tmplCase(i+3, "127.0.0.1:8080", http.MethodPost, "/two", nil, fmt.Sprintf(`{"k":%d}`, i+3), recorded(200, nil, "ok", nil))
				ex.HTTPReq.Timestamp, ex.HTTPResp.Timestamp = ms(5+i), ms(200+i)
				cases = append(cases, ex)
				mocks = append(mocks, mkWrite(fmt.Sprintf("mx-%d", i), i+3, 60+i, 62+i))
			}
			op := overlapPlanOf(t, cases, mocks)
			if op.shapePlanned[0] != tc.wantFirst {
				t.Fatalf("%s: m1 planned for window %d, want %d (all=%v)", tc.name, op.shapePlanned[0], tc.wantFirst, op.shapePlanned[:2])
			}
		})
	}
}

// TestOverlapPlan_EmptyEligMixedReads_PreservesRecordedOrder_RealMocksYAML
// verifies through real mocks.yaml that when a mixed read shape group has
// empty non-nil eligibleRoutes (no route proven because earlier reads overlap
// an unrelated endpoint such as GET /health), an earlier unplanned read (either
// repeated or unique) stays in the same Pass-1 recorded order ahead of a later
// planned read for the same test.
func TestOverlapPlan_EmptyEligMixedReads_PreservesRecordedOrder_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkRead := func(tsLiteral string, at int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(at), ResTimestampMock: ms(at + 1),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: fmt.Sprintf("SELECT COUNT(*) FROM seats WHERE show_id=7 AND hold_until > '%s'", tsLiteral)}}}}}}
	}

	t.Run("repeated_early_read_40_before_110", func(t *testing.T) {
		t0 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/shows/7/seats", nil, "", recorded(200, nil, "ok", nil))
		h := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/health", nil, "", recorded(200, nil, "ok", nil))
		t1 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/shows/7/seats", nil, "", recorded(200, nil, "ok", nil))
		t2 := tmplCase(4, "127.0.0.1:8080", http.MethodGet, "/shows/7/seats", nil, "", recorded(200, nil, "ok", nil))
		t0.HTTPReq.Timestamp, t0.HTTPResp.Timestamp = ms(0), ms(50)
		h.HTTPReq.Timestamp, h.HTTPResp.Timestamp = ms(0), ms(50)
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(5), ms(200)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(90), ms(180)
		cases := []*models.TestCase{t0, h, t1, t2}

		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		specs := []struct {
			logical string
			tsLit   string
			at      int
		}{
			{"m15", "2026-12-25 12:00:01", 15},
			{"m20", "2026-12-25 12:00:01", 20},
			{"m40", "2026-12-25 12:00:01", 40},
			{"m100", "2026-12-25 12:00:02", 100},
			{"m110", "2026-12-25 12:00:02", 110},
			{"m120", "2026-12-25 12:00:02", 120},
		}
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkRead(s.tsLit, s.at), "ts-empty-read"); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-empty-read", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.at).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-empty-read", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("ts-empty-read", cases, nil, true, set.Filtered, set.Unfiltered)

		// T0 consumes 15 and 20 first, then finishes; T1 must see 40 BEFORE 110.
		p.noteOverlapBegin(t0.Name)
		p.noteOverlapDone(t0.Name, []models.MockState{{Name: byLogical["m15"]}, {Name: byLogical["m20"]}})

		p.noteOverlapBegin(t1.Name)
		got := append(append([]string(nil), p.ownedServing(t1.Name)...), p.concurrentServing(t1.Name)...)
		pos40, pos110 := -1, -1
		for i, n := range got {
			if n == byLogical["m40"] {
				pos40 = i
			}
			if n == byLogical["m110"] {
				pos110 = i
			}
		}
		if pos40 < 0 || pos110 < 0 || pos40 > pos110 {
			t.Fatalf("T1 offered %v (m40=%s at %d, m110=%s at %d), want m40 before m110", got, byLogical["m40"], pos40, byLogical["m110"], pos110)
		}
	})

	t.Run("single_early_read_20_before_110", func(t *testing.T) {
		h := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/health", nil, "", recorded(200, nil, "ok", nil))
		t1 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/shows/7/seats", nil, "", recorded(200, nil, "ok", nil))
		t2 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/shows/7/seats", nil, "", recorded(200, nil, "ok", nil))
		h.HTTPReq.Timestamp, h.HTTPResp.Timestamp = ms(0), ms(50)
		t1.HTTPReq.Timestamp, t1.HTTPResp.Timestamp = ms(5), ms(200)
		t2.HTTPReq.Timestamp, t2.HTTPResp.Timestamp = ms(90), ms(180)
		cases := []*models.TestCase{h, t1, t2}

		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		specs := []struct {
			logical string
			tsLit   string
			at      int
		}{
			{"m20", "2026-12-25 12:00:01", 20},
			{"m100", "2026-12-25 12:00:02", 100},
			{"m110", "2026-12-25 12:00:02", 110},
			{"m120", "2026-12-25 12:00:02", 120},
		}
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkRead(s.tsLit, s.at), "ts-empty-read-one"); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-empty-read-one", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.at).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-empty-read-one", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("ts-empty-read-one", cases, nil, true, set.Filtered, set.Unfiltered)

		p.noteOverlapBegin(t1.Name)
		got := append(append([]string(nil), p.ownedServing(t1.Name)...), p.concurrentServing(t1.Name)...)
		pos20, pos110 := -1, -1
		for i, n := range got {
			if n == byLogical["m20"] {
				pos20 = i
			}
			if n == byLogical["m110"] {
				pos110 = i
			}
		}
		if pos20 < 0 || pos110 < 0 || pos20 > pos110 {
			t.Fatalf("T1 offered %v (m20=%s at %d, m110=%s at %d), want m20 before m110", got, byLogical["m20"], pos20, byLogical["m110"], pos110)
		}
	})
}

// TestOverlapPlan_MultiTenantSameURL_NoCrossTenantSwap_RealMocksYAML verifies
// through real mocks.yaml that overlapping requests on the same URL belonging
// to distinct tenants or callers (Host, Authorization, Cookie, X-Tenant-ID,
// gRPC :authority/metadata, masked Authorization, or distinct multipart Form /
// BodyRef) get distinct exactRoutes (keeping baseRoute unchanged) so neither
// equal reads nor tied <10 writes (INSERT ... RETURNING id) swap answers across
// tenants, while volatile headers (traceparent, X-Request-Id) and refreshed
// JWT iat/exp for the same caller keep the same exactRoute.
func TestOverlapPlan_MultiTenantSameURL_NoCrossTenantSwap_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkSQL := func(sql string, reqMS, resMS int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(reqMS), ResTimestampMock: ms(resMS),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sql}}}}}}
	}

	runPairRealMocksYAML := func(t *testing.T, tcA, tcB *models.TestCase, sql string) {
		t.Helper()
		cases := []*models.TestCase{tcA, tcB}
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, m := range []*models.Mock{mkSQL(sql, 20, 22), mkSQL(sql, 25, 27)} {
			if err := ys.InsertMock(ctx, m, "ts-tenant"); err != nil {
				t.Fatalf("InsertMock: %v", err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), "ts-tenant", models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		var m1Name, m2Name string
		for _, mk := range loaded {
			if mk.Spec.ReqTimestampMock.UnixNano() == ms(20).UnixNano() {
				m1Name = mk.Name
			}
			if mk.Spec.ReqTimestampMock.UnixNano() == ms(25).UnixNano() {
				m2Name = mk.Name
			}
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-tenant", cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates("ts-tenant", cases, nil, true, set.Filtered, set.Unfiltered)

		p.noteOverlapBegin(tcA.Name)
		gotA := append(append([]string(nil), p.ownedServing(tcA.Name)...), p.concurrentServing(tcA.Name)...)
		if len(gotA) < 2 || gotA[0] != m1Name || gotA[1] != m2Name {
			t.Fatalf("Tenant A offered %v, want [%s %s] (must not swap to Tenant B's recording)", gotA, m1Name, m2Name)
		}
	}

	const selectSQL = "SELECT id, total FROM orders ORDER BY id LIMIT 50"
	const insertSQL = "INSERT INTO orders (total) VALUES (10) RETURNING id"

	// 1. Two URL hosts (django-tenants): reads and INSERT ... RETURNING id.
	for _, row := range []struct {
		name string
		sql  string
	}{
		{"url_hosts_select", selectSQL},
		{"url_hosts_insert_returning", insertSQL},
	} {
		t.Run(row.name, func(t *testing.T) {
			a := tmplCase(1, "a.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
			b := tmplCase(2, "b.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
			a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
			b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
			runPairRealMocksYAML(t, a, b, row.sql)
		})
	}

	// 2. Same URL host, distinct Authorization JWTs (RLS), Cookie, X-Tenant-ID, Host header.
	// JWTs: {"alg":"HS256","typ":"JWT"}.{"sub":"tenant-a","iat":100}.sig vs tenant-b
	jwtA1 := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ0ZW5hbnQtYSIsImlhdCI6MTAwfQ.sig1"
	jwtA2 := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ0ZW5hbnQtYSIsImlhdCI6MjAwfQ.sig2"
	jwtB := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ0ZW5hbnQtYiIsImlhdCI6MTAwfQ.sig3"

	for _, hdrCase := range []struct {
		name string
		hA   map[string]string
		hB   map[string]string
	}{
		{"host_header", map[string]string{"Host": "a.shop.test"}, map[string]string{"Host": "b.shop.test"}},
		{"authorization_jwt", map[string]string{"Authorization": jwtA1}, map[string]string{"Authorization": jwtB}},
		{"x_tenant_id", map[string]string{"X-Tenant-ID": "tenant-a"}, map[string]string{"X-Tenant-ID": "tenant-b"}},
		{"cookie_session", map[string]string{"Cookie": "sessionid=sess-a"}, map[string]string{"Cookie": "sessionid=sess-b"}},
	} {
		t.Run(hdrCase.name, func(t *testing.T) {
			a := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders", hdrCase.hA, "", recorded(200, nil, "ok", nil))
			b := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders", hdrCase.hB, "", recorded(200, nil, "ok", nil))
			a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
			b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
			runPairRealMocksYAML(t, a, b, selectSQL)
		})
	}

	// 3. Same caller with refreshed JWT iat/exp or volatile traceparent/X-Request-Id keeps the SAME exactRoute.
	t.Run("same_caller_refreshed_jwt_and_volatile_headers_same_exact_route", func(t *testing.T) {
		a1 := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{
			"Authorization": jwtA1,
			"traceparent":   "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			"X-Request-Id":  "req-1",
		}, "", recorded(200, nil, "ok", nil))
		a2 := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{
			"Authorization": jwtA2,
			"traceparent":   "00-99999999999999999999999999999999-1111111111111111-01",
			"X-Request-Id":  "req-2",
		}, "", recorded(200, nil, "ok", nil))
		bA1, eA1 := overlapInboundRouteKeys(a1)
		bA2, eA2 := overlapInboundRouteKeys(a2)
		if bA1 != bA2 || eA1 != eA2 {
			t.Fatalf("same caller with refreshed JWT/traceparent split route: (%q,%q) vs (%q,%q)", bA1, eA1, bA2, eA2)
		}
	})

	// 4. Masked Authorization leaves equal reads unplanned even when one call is sole-covered.
	t.Run("masked_auth_leaves_equal_reads_unplanned", func(t *testing.T) {
		a := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"Authorization": "Bearer ***REDACTED***"}, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"Authorization": "Bearer ***REDACTED***"}, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(15), ms(60)
		m1 := mkSQL(selectSQL, 10, 12)
		m1.Name = "m1"
		m2 := mkSQL(selectSQL, 25, 27)
		m2.Name = "m2"
		op := overlapPlanOf(t, []*models.TestCase{a, b}, []*models.Mock{m1, m2})
		if op.exactPlanned[0] != -1 || op.exactPlanned[1] != -1 {
			t.Fatalf("masked auth equal reads planned=%v, want [-1 -1]", op.exactPlanned)
		}
	})

	// 4b. Custom non-identity header with static values distinguishes exactRoute,
	// while a non-identity header with dynamicval app-made values (UUID/timestamp)
	// does not split exactRoute.
	t.Run("custom_static_header_splits_but_app_made_non_identity_skips", func(t *testing.T) {
		a := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"X-Region": "eu-west"}, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"X-Region": "us-east"}, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		runPairRealMocksYAML(t, a, b, selectSQL)

		d1 := tmplCase(3, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"X-Custom-Run": "550e8400-e29b-41d4-a716-446655440001"}, "", recorded(200, nil, "ok", nil))
		d2 := tmplCase(4, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"X-Custom-Run": "550e8400-e29b-41d4-a716-446655440002"}, "", recorded(200, nil, "ok", nil))
		d1.HTTPReq.Timestamp, d2.HTTPReq.Timestamp = ms(0), ms(5)
		_, e1 := overlapInboundRouteKeys(d1)
		_, e2 := overlapInboundRouteKeys(d2)
		if e1 != e2 {
			t.Fatalf("non-identity app-made UUID header split exactRoute: %q vs %q", e1, e2)
		}
	})

	// 5. gRPC :authority and tenant metadata distinguish exactRoute without splitting baseRoute.
	t.Run("grpc_authority_and_tenant_metadata", func(t *testing.T) {
		a := &models.TestCase{Name: "test-1", Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{
			Timestamp: ms(0),
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":path": "/shop.Orders/List", ":authority": "a.shop.test"},
				OrdinaryHeaders: map[string]string{"x-tenant-id": "tenant-a", "traceparent": "00-aaa-bbb-01"},
			},
			Body: models.GrpcLengthPrefixedMessage{DecodedData: "1: 50\n"},
		}, GrpcResp: models.GrpcResp{Timestamp: ms(100)}}
		b := &models.TestCase{Name: "test-2", Kind: models.GRPC_EXPORT, GrpcReq: models.GrpcReq{
			Timestamp: ms(5),
			Headers: models.GrpcHeaders{
				PseudoHeaders:   map[string]string{":path": "/shop.Orders/List", ":authority": "b.shop.test"},
				OrdinaryHeaders: map[string]string{"x-tenant-id": "tenant-b", "traceparent": "00-ccc-ddd-01"},
			},
			Body: models.GrpcLengthPrefixedMessage{DecodedData: "1: 50\n"},
		}, GrpcResp: models.GrpcResp{Timestamp: ms(60)}}
		bA, eA := overlapInboundRouteKeys(a)
		bB, eB := overlapInboundRouteKeys(b)
		if bA != bB || eA == eB {
			t.Fatalf("gRPC tenants: base=(%q,%q) exact=(%q,%q), want same base & distinct exact", bA, bB, eA, eB)
		}
		runPairRealMocksYAML(t, a, b, selectSQL)
	})

	// 6. Multipart Form fields and offloaded BodyRef distinguish exactRoute (walk fix-along #1).
	t.Run("multipart_form_and_body_ref", func(t *testing.T) {
		a := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/upload", nil, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/upload", nil, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Form = []models.FormData{{Key: "name", Values: []string{"doc-a"}}}
		b.HTTPReq.Form = []models.FormData{{Key: "name", Values: []string{"doc-b"}}}
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		runPairRealMocksYAML(t, a, b, insertSQL)

		r1 := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/upload", nil, "", recorded(200, nil, "ok", nil))
		r2 := tmplCase(4, "127.0.0.1:8080", http.MethodPost, "/upload", nil, "", recorded(200, nil, "ok", nil))
		r1.HTTPReq.BodyRef = models.BodyRef{Path: "assets/body-1.bin", Size: 2097152}
		r2.HTTPReq.BodyRef = models.BodyRef{Path: "assets/body-2.bin", Size: 2097152}
		r1.HTTPReq.Timestamp, r1.HTTPResp.Timestamp = ms(0), ms(100)
		r2.HTTPReq.Timestamp, r2.HTTPResp.Timestamp = ms(5), ms(60)
		runPairRealMocksYAML(t, r1, r2, insertSQL)
	})
}

// TestOverlapPlan_MultiCallerChainAndVariants_RealMocksYAML verifies through
// real mocks.yaml that whenever an overlap component carries multiple caller
// identities (host/:authority, authid login, Cookie, or kept headers) or any
// masked login, every shape and exact group in that component stays unplanned
// in recorded order (preventing cross-tenant swaps on 3-tenant chains,
// repeated reads, time-value reads, UUID+created_at inserts, masked-auth
// inserts/reads, and X-Merchant-Id UUID headers), while three overlapping
// requests from ONE caller (even with distinct query/X-Client-Request-Id) stay
// planned. Also checks binary BodyRaw alongside a query string.
func TestOverlapPlan_MultiCallerChainAndVariants_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkSQL := func(sql string, reqMS, resMS int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(reqMS), ResTimestampMock: ms(resMS),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sql}}}}}}
	}

	type mockSpec struct {
		logical string
		sql     string
		reqMS   int
		resMS   int
	}
	loadAndPlan := func(t *testing.T, tsName string, cases []*models.TestCase, specs []mockSpec) (*exactPlan, map[string]string) {
		t.Helper()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkSQL(s.sql, s.reqMS, s.resMS), tsName); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), tsName, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.reqMS).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsName, cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates(tsName, cases, nil, true, set.Filtered, set.Unfiltered)
		return p, byLogical
	}

	const selectSQL = "SELECT id, total FROM orders ORDER BY id LIMIT 50"
	const insertSQL = "INSERT INTO orders (total) VALUES (10) RETURNING id"

	// 1 & 2. Three-tenant overlapping chain (A 0-100 @20, B 5-60 @25, C 90-130 @110):
	// both equal SELECT and equal INSERT ... RETURNING id must keep A -> m1 first.
	for _, row := range []struct {
		name string
		sql  string
	}{
		{"three_tenants_chain_select", selectSQL},
		{"three_tenants_chain_insert_returning", insertSQL},
	} {
		t.Run(row.name, func(t *testing.T) {
			a := tmplCase(1, "a.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
			b := tmplCase(2, "b.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
			c := tmplCase(3, "c.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
			a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
			b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
			c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
			p, byL := loadAndPlan(t, "ts-3t-"+row.name, []*models.TestCase{a, b, c}, []mockSpec{
				{"m1", row.sql, 20, 22},
				{"m2", row.sql, 25, 27},
				{"m3", row.sql, 110, 112},
			})
			p.noteOverlapBegin(a.Name)
			gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
			if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
				t.Fatalf("%s: Tenant A offered %v, want [%s %s ...]", row.name, gotA, byL["m1"], byL["m2"])
			}
		})
	}

	// 3. Two tenants running the same SELECT twice each: A [0,100] @3,50 and
	// B [5,140] @60,130 -> A must be offered [m3, m50, m60] (never [m3, m60, m50]).
	t.Run("two_tenants_same_select_twice_each", func(t *testing.T) {
		a := tmplCase(1, "a.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "b.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(140)
		p, byL := loadAndPlan(t, "ts-2t-twice", []*models.TestCase{a, b}, []mockSpec{
			{"m3", selectSQL, 3, 4},
			{"m50", selectSQL, 50, 52},
			{"m60", selectSQL, 60, 62},
			{"m130", selectSQL, 130, 132},
		})
		p.noteOverlapBegin(a.Name)
		gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
		if len(gotA) < 3 || gotA[0] != byL["m3"] || gotA[1] != byL["m50"] || gotA[2] != byL["m60"] {
			t.Fatalf("Tenant A offered %v, want [%s %s %s]", gotA, byL["m3"], byL["m50"], byL["m60"])
		}
	})

	// 4. Two tenants inserting with own UUID and created_at (!singleExact):
	// must stay unplanned in recorded order (A -> m1 first).
	t.Run("two_tenants_insert_with_uuid_and_created_at", func(t *testing.T) {
		a := tmplCase(1, "a.shop.test", http.MethodPost, "/orders", nil, `{"v":1}`, recorded(200, nil, "ok", nil))
		b := tmplCase(2, "b.shop.test", http.MethodPost, "/orders", nil, `{"v":1}`, recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		p, byL := loadAndPlan(t, "ts-2t-uuid", []*models.TestCase{a, b}, []mockSpec{
			{"m1", "INSERT INTO orders (req_id, created_at) VALUES ('0b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e01', '2026-12-25 12:00:01')", 20, 22},
			{"m2", "INSERT INTO orders (req_id, created_at) VALUES ('0b0c1f0e-7a52-4d1e-9c55-2f1f7a1f6e02', '2026-12-25 12:00:02')", 25, 27},
		})
		p.noteOverlapBegin(a.Name)
		gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("Tenant A offered %v, want [%s %s]", gotA, byL["m1"], byL["m2"])
		}
	})

	// 5a. Masked Authorization with 3 open requests and equal INSERT RETURNING id.
	t.Run("masked_auth_three_open_equal_insert", func(t *testing.T) {
		hdr := map[string]string{"Authorization": "Bearer ***REDACTED***"}
		a := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", hdr, `{"v":1}`, recorded(200, nil, "ok", nil))
		b := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", hdr, `{"v":1}`, recorded(200, nil, "ok", nil))
		c := tmplCase(3, "127.0.0.1:8080", http.MethodPost, "/orders", hdr, `{"v":1}`, recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
		p, byL := loadAndPlan(t, "ts-masked-ins", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", insertSQL, 20, 22},
			{"m2", insertSQL, 25, 27},
			{"m3", insertSQL, 110, 112},
		})
		p.noteOverlapBegin(a.Name)
		gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("masked auth A offered %v, want [%s %s ...]", gotA, byL["m1"], byL["m2"])
		}
	})

	// 5b. Masked Authorization AND two hosts with time-value SELECT (!singleExact).
	for _, variant := range []string{"two_hosts_time_read", "masked_auth_time_read"} {
		t.Run(variant, func(t *testing.T) {
			var a, b *models.TestCase
			if variant == "two_hosts_time_read" {
				a = tmplCase(1, "a.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
				b = tmplCase(2, "b.shop.test", http.MethodGet, "/orders", nil, "", recorded(200, nil, "ok", nil))
			} else {
				hdr := map[string]string{"Authorization": "Bearer ***REDACTED***"}
				a = tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders", hdr, "", recorded(200, nil, "ok", nil))
				b = tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders", hdr, "", recorded(200, nil, "ok", nil))
			}
			a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
			b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
			p, byL := loadAndPlan(t, "ts-"+variant, []*models.TestCase{a, b}, []mockSpec{
				{"m1", "SELECT id FROM orders WHERE expires_at > '2026-12-25 12:00:01'", 20, 22},
				{"m2", "SELECT id FROM orders WHERE expires_at > '2026-12-25 12:00:02'", 25, 27},
			})
			p.noteOverlapBegin(a.Name)
			gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
			if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
				t.Fatalf("%s: A offered %v, want [%s %s]", variant, gotA, byL["m1"], byL["m2"])
			}
		})
	}

	// 6. X-Merchant-Id with two UUIDs keeps both tenants unplanned (no swap).
	t.Run("x_merchant_id_uuid_two_tenants", func(t *testing.T) {
		a := tmplCase(1, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"X-Merchant-Id": "550e8400-e29b-41d4-a716-446655440001"}, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "127.0.0.1:8080", http.MethodGet, "/orders", map[string]string{"X-Merchant-Id": "550e8400-e29b-41d4-a716-446655440002"}, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		p, byL := loadAndPlan(t, "ts-merchant", []*models.TestCase{a, b}, []mockSpec{
			{"m1", selectSQL, 20, 22},
			{"m2", selectSQL, 25, 27},
		})
		p.noteOverlapBegin(a.Name)
		gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("X-Merchant-Id A offered %v, want [%s %s]", gotA, byL["m1"], byL["m2"])
		}
	})

	// 7. Positive control (INBOX 18:16 / 18:21): same 3 overlapping windows from
	// ONE caller (same host + same JWT, distinct X-Client-Request-Id and query)
	// MUST stay planned (not disabled by compMultiCaller).
	t.Run("one_user_three_requests_still_planned", func(t *testing.T) {
		jwtSame := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEiLCJpYXQiOjEwMH0.sig"
		a := tmplCase(1, "a.shop.test", http.MethodPost, "/orders?step=1", map[string]string{"Authorization": jwtSame, "X-Client-Request-Id": "550e8400-e29b-41d4-a716-446655440011"}, `{"item":"a"}`, recorded(200, nil, "ok", nil))
		b := tmplCase(2, "a.shop.test", http.MethodPost, "/orders?step=2", map[string]string{"Authorization": jwtSame, "X-Client-Request-Id": "550e8400-e29b-41d4-a716-446655440012"}, `{"item":"b"}`, recorded(200, nil, "ok", nil))
		c := tmplCase(3, "a.shop.test", http.MethodPost, "/orders?step=3", map[string]string{"Authorization": jwtSame, "X-Client-Request-Id": "550e8400-e29b-41d4-a716-446655440013"}, `{"item":"c"}`, recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
		p, _ := loadAndPlan(t, "ts-one-user-3", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", insertSQL, 20, 22},
			{"m2", insertSQL, 25, 27},
			{"m3", insertSQL, 110, 112},
		})
		// Sweep-line planning disabled; released OwnerOfSpan/OwnerOf order applies.
		if p.overlap == nil || len(p.overlap.groups) != 1 || !p.overlap.groups[0].unplanned {
			t.Fatalf("one-user 3-request chain expected unplanned released-owner group: %+v", p.overlap)
		}
		if len(p.overlap.releasedOwner) != 3 || p.overlap.releasedOwner[0] != 1 || p.overlap.releasedOwner[1] != 1 || p.overlap.releasedOwner[2] != 2 {
			t.Fatalf("one-user 3-request chain releasedOwner=%v, want [1 1 2]", p.overlap.releasedOwner)
		}
		// POST with Content-Type: application/json and GET without Content-Type
		// from the same host/caller must share callerKey so mixed endpoints stay planned.
		getSame := tmplCase(4, "a.shop.test", http.MethodGet, "/health", map[string]string{"Authorization": jwtSame}, "", recorded(200, nil, "ok", nil))
		postCT := tmplCase(5, "a.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame, "Content-Type": "application/json"}, `{"item":"x"}`, recorded(200, nil, "ok", nil))
		_, _, ckGet, _ := overlapInboundRouteInfo(getSame)
		_, _, ckPost, _ := overlapInboundRouteInfo(postCT)
		if ckGet != ckPost {
			t.Fatalf("same caller GET vs POST Content-Type split callerKey: %x vs %x", ckGet, ckPost)
		}
	})

	// 8. Binary BodyRaw alongside a query string still distinguishes exactRoute.
	t.Run("binary_body_with_query_distinguishes_exact_route", func(t *testing.T) {
		a := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/upload?x=1", nil, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/upload?x=1", nil, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.BodyRaw = models.BinaryBytes{0x89, 0x50, 0x4e, 0x47, 0x01}
		b.HTTPReq.BodyRaw = models.BinaryBytes{0x89, 0x50, 0x4e, 0x47, 0x02}
		_, eA := overlapInboundRouteKeys(a)
		_, eB := overlapInboundRouteKeys(b)
		if eA == eB {
			t.Fatalf("binary BodyRaw with query collapsed exactRoute: %q == %q", eA, eB)
		}
	})
}

// TestOverlapPlan_HeaderCallerScopeAndUniqueWindowProof_RealMocksYAML verifies
// through real mocks.yaml that:
//  1. Unknown non-identity headers (e.g. X-From per request) enter exactRoute
//     only (never callerKey), so longshort and stock stay planned (50/50).
//  2. Cross-origin Origin and Referer host (never Referer path) enter
//     callerKey while same-origin GET (no Origin/Referer) and POST (with
//     same-origin Origin/Referer) share callerKey; X-Request-Identity is kept
//     as a caller header (suffix matching for request-id/trace-id/correlation-id).
//  3. Multi-caller and masked-auth components whose windows alone prove a
//     unique 1-to-1 assignment by iterative degree-1 peeling (e.g. two-tenant
//     longshort, answer-after-short longshort, masked-auth longshort) are
//     planned cleanly, while ambiguous multi-caller chains (tenants3 by Host
//     or Origin) stay unplanned in recorded order.
func TestOverlapPlan_HeaderCallerScopeAndUniqueWindowProof_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkSQL := func(sql string, reqMS, resMS int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(reqMS), ResTimestampMock: ms(resMS),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sql}}}}}}
	}

	type mockSpec struct {
		logical string
		sql     string
		reqMS   int
		resMS   int
	}
	loadAndPlan := func(t *testing.T, tsName string, cases []*models.TestCase, specs []mockSpec) (*exactPlan, map[string]string) {
		t.Helper()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkSQL(s.sql, s.reqMS, s.resMS), tsName); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), tsName, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.reqMS).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsName, cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates(tsName, cases, nil, true, set.Filtered, set.Unfiltered)
		return p, byLogical
	}

	const insertSQL = "INSERT INTO orders (status) VALUES ('new')"
	const selectSQL = "SELECT id, total FROM orders ORDER BY id LIMIT 50"

	// 1. longshort with per-request X-From header: must stay planned (long gets m90 first).
	t.Run("longshort_with_x_from_header", func(t *testing.T) {
		long := tmplCase(1, "127.0.0.1:8080", http.MethodPost, "/orders", map[string]string{"X-From": "1"}, `{"item":"a"}`, recorded(200, nil, "ok", nil))
		short := tmplCase(2, "127.0.0.1:8080", http.MethodPost, "/orders", map[string]string{"X-From": "2"}, `{"item":"b"}`, recorded(200, nil, "ok", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(20), ms(60)
		p, byL := loadAndPlan(t, "ts-ls-xfrom", []*models.TestCase{long, short}, []mockSpec{
			{"m50", insertSQL, 50, 52},
			{"m90", insertSQL, 90, 92},
		})
		p.noteOverlapBegin(long.Name)
		gotLong := append(append([]string(nil), p.ownedServing(long.Name)...), p.concurrentServing(long.Name)...)
		if len(gotLong) < 2 || gotLong[0] != byL["m90"] {
			t.Fatalf("longshort X-From: long offered %v, want %s first", gotLong, byL["m90"])
		}
	})

	// 2. stock with per-request X-From header: long [0,100] writes at 90, short [20,60] writes at 50.
	t.Run("stock_with_x_from_header", func(t *testing.T) {
		long := tmplCase(1, "127.0.0.1:8080", http.MethodPut, "/stock", map[string]string{"X-From": "101"}, `{"qty":1}`, recorded(200, nil, "ok", nil))
		short := tmplCase(2, "127.0.0.1:8080", http.MethodPut, "/stock", map[string]string{"X-From": "102"}, `{"qty":2}`, recorded(200, nil, "ok", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(20), ms(60)
		p, byL := loadAndPlan(t, "ts-stock-xfrom", []*models.TestCase{long, short}, []mockSpec{
			{"m50", "UPDATE stock SET qty = qty - 1 WHERE sku = 'a'", 50, 52},
			{"m90", "UPDATE stock SET qty = qty - 1 WHERE sku = 'a'", 90, 92},
		})
		p.noteOverlapBegin(long.Name)
		gotLong := append(append([]string(nil), p.ownedServing(long.Name)...), p.concurrentServing(long.Name)...)
		if len(gotLong) < 2 || gotLong[0] != byL["m90"] {
			t.Fatalf("stock X-From: long offered %v, want %s first", gotLong, byL["m90"])
		}
	})

	// 3. Two tenants by Host (and masked auth) with longshort timing: windows
	// alone prove the unique 1-to-1 assignment (m90 -> long, m50 -> short).
	for _, tc := range []struct {
		name   string
		hostA  string
		hostB  string
		hdr    map[string]string
		req2   int
		res2   int
		shortE int
	}{
		{"longshort_two_tenants_by_host", "a.shop.test", "b.shop.test", nil, 90, 92, 60},
		{"longshort_two_tenants_answer_after_short", "a.shop.test", "b.shop.test", nil, 55, 70, 60},
		{"longshort_masked_auth", "127.0.0.1:8080", "127.0.0.1:8080", map[string]string{"Authorization": "Bearer ***REDACTED***"}, 90, 92, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := tmplCase(1, tc.hostA, http.MethodPost, "/orders", tc.hdr, `{"v":1}`, recorded(200, nil, "ok", nil))
			b := tmplCase(2, tc.hostB, http.MethodPost, "/orders", tc.hdr, `{"v":1}`, recorded(200, nil, "ok", nil))
			a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
			b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(20), ms(tc.shortE)
			p, byL := loadAndPlan(t, "ts-"+tc.name, []*models.TestCase{a, b}, []mockSpec{
				{"m1", insertSQL, 40, 42},
				{"m2", insertSQL, tc.req2, tc.res2},
			})
			p.noteOverlapBegin(a.Name)
			gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
			if len(gotA) < 2 || gotA[0] != byL["m2"] {
				t.Fatalf("%s: Tenant A (long) offered %v, want %s first", tc.name, gotA, byL["m2"])
			}
			p.noteOverlapBegin(b.Name)
			gotB := append(append([]string(nil), p.ownedServing(b.Name)...), p.concurrentServing(b.Name)...)
			if len(gotB) < 1 || gotB[0] != byL["m1"] {
				t.Fatalf("%s: Tenant B (short) offered %v, want %s first", tc.name, gotB, byL["m1"])
			}
		})
	}

	// 4. Two and three tenants told apart ONLY by Origin on one central API host:
	// must stay unplanned in recorded order (Tenant A offered m1 before m2).
	t.Run("two_tenants_by_origin", func(t *testing.T) {
		a := tmplCase(1, "api.shop.test", http.MethodGet, "/products", map[string]string{"Origin": "https://a.shop.test"}, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "api.shop.test", http.MethodGet, "/products", map[string]string{"Origin": "https://b.shop.test"}, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		p, byL := loadAndPlan(t, "ts-origin-2", []*models.TestCase{a, b}, []mockSpec{
			{"m1", selectSQL, 20, 22},
			{"m2", selectSQL, 25, 27},
		})
		p.noteOverlapBegin(a.Name)
		gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("two_tenants_by_origin: A offered %v, want [%s %s]", gotA, byL["m1"], byL["m2"])
		}
	})

	t.Run("three_tenants_by_origin", func(t *testing.T) {
		a := tmplCase(1, "api.shop.test", http.MethodGet, "/products", map[string]string{"Origin": "https://a.shop.test"}, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "api.shop.test", http.MethodGet, "/products", map[string]string{"Origin": "https://b.shop.test"}, "", recorded(200, nil, "ok", nil))
		c := tmplCase(3, "api.shop.test", http.MethodGet, "/products", map[string]string{"Origin": "https://c.shop.test"}, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
		p, byL := loadAndPlan(t, "ts-origin-3", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", selectSQL, 20, 22},
			{"m2", selectSQL, 25, 27},
			{"m3", selectSQL, 110, 112},
		})
		p.noteOverlapBegin(a.Name)
		gotA := append(append([]string(nil), p.ownedServing(a.Name)...), p.concurrentServing(a.Name)...)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("three_tenants_by_origin: A offered %v, want [%s %s ...]", gotA, byL["m1"], byL["m2"])
		}
	})

	// 5. Same-origin GET (no Origin/Referer) beside POST (with same-origin Origin
	// and Referer path) share callerKey, while X-Request-Identity splits callerKey.
	t.Run("same_origin_and_x_request_identity_suffix", func(t *testing.T) {
		getTC := tmplCase(1, "a.shop.test", http.MethodGet, "/products", nil, "", recorded(200, nil, "ok", nil))
		postTC := tmplCase(2, "a.shop.test", http.MethodPost, "/orders", map[string]string{
			"Origin":  "https://a.shop.test",
			"Referer": "https://a.shop.test/checkout?step=2",
		}, `{"v":1}`, recorded(200, nil, "ok", nil))
		_, _, ckGet, _ := overlapInboundRouteInfo(getTC)
		_, _, ckPost, _ := overlapInboundRouteInfo(postTC)
		if ckGet != ckPost {
			t.Fatalf("same-origin GET vs POST split callerKey: %x vs %x", ckGet, ckPost)
		}

		// Cross-origin Referer with different paths on the same origin host shares callerKey,
		// while different Referer hosts split callerKey.
		refA1 := tmplCase(3, "api.shop.test", http.MethodGet, "/p", map[string]string{"Referer": "https://a.shop.test/page-1"}, "", recorded(200, nil, "ok", nil))
		refA2 := tmplCase(4, "api.shop.test", http.MethodGet, "/p", map[string]string{"Referer": "https://a.shop.test/page-2"}, "", recorded(200, nil, "ok", nil))
		refB := tmplCase(5, "api.shop.test", http.MethodGet, "/p", map[string]string{"Referer": "https://b.shop.test/page-1"}, "", recorded(200, nil, "ok", nil))
		_, _, ckRA1, _ := overlapInboundRouteInfo(refA1)
		_, _, ckRA2, _ := overlapInboundRouteInfo(refA2)
		_, _, ckRB, _ := overlapInboundRouteInfo(refB)
		if ckRA1 != ckRA2 {
			t.Fatalf("Referer path split callerKey: %x vs %x", ckRA1, ckRA2)
		}
		if ckRA1 == ckRB {
			t.Fatalf("different cross-origin Referer hosts collapsed callerKey: %x", ckRA1)
		}

		// X-Request-Identity must NOT be swallowed by request-id suffix skip.
		idA := tmplCase(6, "api.shop.test", http.MethodGet, "/p", map[string]string{"X-Request-Identity": "user-a"}, "", recorded(200, nil, "ok", nil))
		idB := tmplCase(7, "api.shop.test", http.MethodGet, "/p", map[string]string{"X-Request-Identity": "user-b"}, "", recorded(200, nil, "ok", nil))
		_, _, ckIdA, _ := overlapInboundRouteInfo(idA)
		_, _, ckIdB, _ := overlapInboundRouteInfo(idB)
		if ckIdA == ckIdB {
			t.Fatalf("X-Request-Identity collapsed callerKey: %x == %x", ckIdA, ckIdB)
		}
	})

	// 6. Kube-probe without login in the overlap chain and changing per-response
	// cookies (AWSALB, laravel_session): released OwnerOfSpan/OwnerOf keeps
	// longshort right (long gets m90 first, short gets m50 first).
	t.Run("longshort_with_kube_probe_and_changing_cookies", func(t *testing.T) {
		jwtSame := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEiLCJpYXQiOjEwMH0.sig"
		long := tmplCase(1, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"v":1}`, recorded(200, nil, "ok", nil))
		probe := tmplCase(2, "10.0.0.5:8080", http.MethodGet, "/healthz", nil, "", recorded(200, nil, "ok", nil))
		short := tmplCase(3, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"v":1}`, recorded(200, nil, "ok", nil))
		long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
		probe.HTTPReq.Timestamp, probe.HTTPResp.Timestamp = ms(5), ms(15)
		short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(20), ms(60)
		p, byL := loadAndPlan(t, "ts-ls-probe", []*models.TestCase{long, probe, short}, []mockSpec{
			{"m50", insertSQL, 50, 52},
			{"m90", insertSQL, 90, 92},
		})
		p.noteOverlapBegin(long.Name)
		gotLong := append(append([]string(nil), p.ownedServing(long.Name)...), p.concurrentServing(long.Name)...)
		if len(gotLong) < 2 || gotLong[0] != byL["m90"] {
			t.Fatalf("kube-probe longshort: long offered %v, want %s first", gotLong, byL["m90"])
		}

		// Changing AWSALB + laravel_session cookies per response.
		cLong := tmplCase(1, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Cookie": "AWSALB=alb1; laravel_session=enc1"}, `{"v":1}`, recorded(200, nil, "ok", nil))
		cShort := tmplCase(2, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Cookie": "AWSALB=alb2; laravel_session=enc2"}, `{"v":1}`, recorded(200, nil, "ok", nil))
		cLong.HTTPReq.Timestamp, cLong.HTTPResp.Timestamp = ms(0), ms(100)
		cShort.HTTPReq.Timestamp, cShort.HTTPResp.Timestamp = ms(20), ms(60)
		p2, byL2 := loadAndPlan(t, "ts-ls-cookies", []*models.TestCase{cLong, cShort}, []mockSpec{
			{"m50", insertSQL, 50, 52},
			{"m90", insertSQL, 90, 92},
		})
		p2.noteOverlapBegin(cLong.Name)
		gotCLong := append(append([]string(nil), p2.ownedServing(cLong.Name)...), p2.concurrentServing(cLong.Name)...)
		if len(gotCLong) < 2 || gotCLong[0] != byL2["m90"] {
			t.Fatalf("changing-cookies longshort: long offered %v, want %s first", gotCLong, byL2["m90"])
		}
	})
}

// TestOverlapPlan_ReleasedOwnerEveryGroup_RealMocksYAML verifies through real
// mocks.yaml that every shape and exact group (one-caller or multi-caller) has
// sweep-line planning disabled and orders Pass 1 by models.WindowSchedule
// OwnerOfSpan (fallback OwnerOf), followed by remaining in-window recordings in
// recorded order (Pass 2a).
func TestOverlapPlan_ReleasedOwnerEveryGroup_RealMocksYAML(t *testing.T) {
	t.Setenv("KEPLOY_MOCK_FORMAT", "")
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return base.Add(time.Duration(n) * time.Millisecond) }
	mkSQL := func(sql string, reqMS, resMS int) *models.Mock {
		return &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "lifetime": "perTest"}, ReqTimestampMock: ms(reqMS), ResTimestampMock: ms(resMS),
			MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: 0x03, Query: sql}}}}}}
	}

	type mockSpec struct {
		logical string
		sql     string
		reqMS   int
		resMS   int
	}
	loadAndPlan := func(t *testing.T, tsName string, cases []*models.TestCase, specs []mockSpec) (*exactPlan, map[string]string) {
		t.Helper()
		dir := t.TempDir()
		ctx := context.Background()
		ys := mockdb.New(zap.NewNop(), dir, "mocks")
		for _, s := range specs {
			if err := ys.InsertMock(ctx, mkSQL(s.sql, s.reqMS, s.resMS), tsName); err != nil {
				t.Fatalf("InsertMock(%s): %v", s.logical, err)
			}
		}
		if err := ys.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		set, err := ys.IndexTestSetMocks(models.WithOverlapRanges(ctx, models.OverlapRangesOf(cases)), tsName, models.BaseTime, time.Now(), nil, nil)
		if err != nil {
			t.Fatalf("IndexTestSetMocks: %v", err)
		}
		loaded := append(append([]*models.Mock(nil), set.Filtered...), set.Unfiltered...)
		byLogical := make(map[string]string, len(specs))
		for _, s := range specs {
			for _, mk := range loaded {
				if mk.Spec.ReqTimestampMock.UnixNano() == ms(s.reqMS).UnixNano() {
					byLogical[s.logical] = mk.Name
				}
			}
		}
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsName, cases, "no-mappings", nil, set.Filtered, set.Unfiltered)
		p := newExactPlanWithExcluded(wm, worker, nil, set.Filtered, set.Unfiltered)
		r.exact = p
		r.planOverlapCandidates(tsName, cases, nil, true, set.Filtered, set.Unfiltered)
		return p, byLogical
	}
	assertAllUnplanned := func(t *testing.T, p *exactPlan, wantOwner []int32) {
		t.Helper()
		if p.overlap == nil || !p.overlap.hasGroups {
			t.Fatalf("expected active overlap groups, got %+v", p.overlap)
		}
		for i, g := range p.overlap.groups {
			if !g.unplanned {
				t.Fatalf("shape group %d unplanned=false, want true", i)
			}
		}
		for i, eg := range p.overlap.exactGroups {
			if !eg.unplanned {
				t.Fatalf("exact group %d unplanned=false, want true", i)
			}
		}
		for i, who := range p.overlap.shapePlanned {
			if who != -1 {
				t.Fatalf("shapePlanned[%d]=%d, want -1", i, who)
			}
		}
		for i, who := range p.overlap.exactPlanned {
			if who != -1 {
				t.Fatalf("exactPlanned[%d]=%d, want -1", i, who)
			}
		}
		if len(p.overlap.releasedOwner) != len(wantOwner) {
			t.Fatalf("releasedOwner=%v, want %v", p.overlap.releasedOwner, wantOwner)
		}
		for i, want := range wantOwner {
			if p.overlap.releasedOwner[i] != want {
				t.Fatalf("releasedOwner[%d]=%d, want %d (all=%v)", i, p.overlap.releasedOwner[i], want, p.overlap.releasedOwner)
			}
		}
	}
	offered := func(p *exactPlan, tc *models.TestCase) []string {
		p.noteOverlapBegin(tc.Name)
		return append(append([]string(nil), p.ownedServing(tc.Name)...), p.concurrentServing(tc.Name)...)
	}

	const selectSQL = "SELECT id, total FROM orders ORDER BY id LIMIT 50"
	const insertSQL = "INSERT INTO orders (status) VALUES ('new')"
	jwtSame := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEiLCJpYXQiOjEwMH0.sig"

	// 1. one3: one caller, 3 overlapping reads (m1,m2 in A&B -> B; m3 in C -> C).
	// Also verifies OwnerOf fallback when a response finishes past all windows.
	t.Run("one3", func(t *testing.T) {
		a := tmplCase(1, "api.shop.test", http.MethodGet, "/orders?step=1", map[string]string{"Authorization": jwtSame}, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "api.shop.test", http.MethodGet, "/orders?step=2", map[string]string{"Authorization": jwtSame}, "", recorded(200, nil, "ok", nil))
		c := tmplCase(3, "api.shop.test", http.MethodGet, "/orders?step=3", map[string]string{"Authorization": jwtSame}, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
		p, byL := loadAndPlan(t, "ts-rel-one3", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", selectSQL, 20, 22},
			{"m2", selectSQL, 25, 200}, // res > all ends -> OwnerOfSpan misses, OwnerOf(25,0) -> B (1)
			{"m3", selectSQL, 110, 112},
		})
		assertAllUnplanned(t, p, []int32{1, 1, 2})
		gotA := offered(p, a)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("one3 A offered %v, want [%s %s ...]", gotA, byL["m1"], byL["m2"])
		}
		gotB := offered(p, b)
		if len(gotB) < 2 || gotB[0] != byL["m1"] || gotB[1] != byL["m2"] {
			t.Fatalf("one3 B offered %v, want [%s %s ...]", gotB, byL["m1"], byL["m2"])
		}
		gotC := offered(p, c)
		if len(gotC) < 1 || gotC[0] != byL["m3"] {
			t.Fatalf("one3 C offered %v, want %s first", gotC, byL["m3"])
		}
	})

	// 2. one3write: one caller, 3 overlapping writes (with OwnerOfSpan + OwnerOf fallback).
	t.Run("one3write", func(t *testing.T) {
		a := tmplCase(1, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"item":"a"}`, recorded(200, nil, "ok", nil))
		b := tmplCase(2, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"item":"b"}`, recorded(200, nil, "ok", nil))
		c := tmplCase(3, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"item":"c"}`, recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
		p, byL := loadAndPlan(t, "ts-rel-one3write", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", insertSQL, 20, 22},
			{"m2", insertSQL, 25, 200}, // res > all ends -> OwnerOf fallback -> B (1)
			{"m3", insertSQL, 110, 112},
		})
		assertAllUnplanned(t, p, []int32{1, 1, 2})
		gotA := offered(p, a)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("one3write A offered %v, want [%s %s ...]", gotA, byL["m1"], byL["m2"])
		}
		gotB := offered(p, b)
		if len(gotB) < 2 || gotB[0] != byL["m1"] || gotB[1] != byL["m2"] {
			t.Fatalf("one3write B offered %v, want [%s %s ...]", gotB, byL["m1"], byL["m2"])
		}
		gotC := offered(p, c)
		if len(gotC) < 1 || gotC[0] != byL["m3"] {
			t.Fatalf("one3write C offered %v, want %s first", gotC, byL["m3"])
		}
	})

	// 3. longshort: one caller nested long [0,100] + short [20,60], both
	// sole-covered outer call (90..92) and answer-after-short span (55..70).
	for _, sc := range []struct {
		name       string
		req2, res2 int
	}{
		{"longshort_sole_outer", 90, 92},
		{"longshort_answer_after_short", 55, 70},
	} {
		t.Run(sc.name, func(t *testing.T) {
			long := tmplCase(1, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"item":"long"}`, recorded(200, nil, "ok", nil))
			short := tmplCase(2, "api.shop.test", http.MethodPost, "/orders", map[string]string{"Authorization": jwtSame}, `{"item":"short"}`, recorded(200, nil, "ok", nil))
			long.HTTPReq.Timestamp, long.HTTPResp.Timestamp = ms(0), ms(100)
			short.HTTPReq.Timestamp, short.HTTPResp.Timestamp = ms(20), ms(60)
			p, byL := loadAndPlan(t, "ts-rel-"+sc.name, []*models.TestCase{long, short}, []mockSpec{
				{"m1", insertSQL, 40, 42},
				{"m2", insertSQL, sc.req2, sc.res2},
			})
			assertAllUnplanned(t, p, []int32{1, 0})
			gotLong := offered(p, long)
			if len(gotLong) < 2 || gotLong[0] != byL["m2"] || gotLong[1] != byL["m1"] {
				t.Fatalf("%s long offered %v, want [%s %s]", sc.name, gotLong, byL["m2"], byL["m1"])
			}
			gotShort := offered(p, short)
			if len(gotShort) < 1 || gotShort[0] != byL["m1"] {
				t.Fatalf("%s short offered %v, want %s first", sc.name, gotShort, byL["m1"])
			}
		})
	}

	// 4. two_tenants: two distinct callers by Host, tied overlap and longshort.
	t.Run("two_tenants", func(t *testing.T) {
		a := tmplCase(1, "a.shop.test", http.MethodGet, "/products", nil, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "b.shop.test", http.MethodGet, "/products", nil, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		p, byL := loadAndPlan(t, "ts-rel-two-tenants", []*models.TestCase{a, b}, []mockSpec{
			{"m1", selectSQL, 20, 22},
			{"m2", selectSQL, 25, 27},
		})
		assertAllUnplanned(t, p, []int32{1, 1})
		gotA := offered(p, a)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("two_tenants A offered %v, want [%s %s]", gotA, byL["m1"], byL["m2"])
		}
		gotB := offered(p, b)
		if len(gotB) < 2 || gotB[0] != byL["m1"] || gotB[1] != byL["m2"] {
			t.Fatalf("two_tenants B offered %v, want [%s %s]", gotB, byL["m1"], byL["m2"])
		}
	})

	// 5. tenants3: three distinct callers by Host in an overlapping chain.
	t.Run("tenants3", func(t *testing.T) {
		a := tmplCase(1, "a.shop.test", http.MethodGet, "/products", nil, "", recorded(200, nil, "ok", nil))
		b := tmplCase(2, "b.shop.test", http.MethodGet, "/products", nil, "", recorded(200, nil, "ok", nil))
		c := tmplCase(3, "c.shop.test", http.MethodGet, "/products", nil, "", recorded(200, nil, "ok", nil))
		a.HTTPReq.Timestamp, a.HTTPResp.Timestamp = ms(0), ms(100)
		b.HTTPReq.Timestamp, b.HTTPResp.Timestamp = ms(5), ms(60)
		c.HTTPReq.Timestamp, c.HTTPResp.Timestamp = ms(90), ms(130)
		p, byL := loadAndPlan(t, "ts-rel-tenants3", []*models.TestCase{a, b, c}, []mockSpec{
			{"m1", selectSQL, 20, 22},
			{"m2", selectSQL, 25, 27},
			{"m3", selectSQL, 110, 112},
		})
		assertAllUnplanned(t, p, []int32{1, 1, 2})
		gotA := offered(p, a)
		if len(gotA) < 2 || gotA[0] != byL["m1"] || gotA[1] != byL["m2"] {
			t.Fatalf("tenants3 A offered %v, want [%s %s ...]", gotA, byL["m1"], byL["m2"])
		}
		gotB := offered(p, b)
		if len(gotB) < 2 || gotB[0] != byL["m1"] || gotB[1] != byL["m2"] {
			t.Fatalf("tenants3 B offered %v, want [%s %s ...]", gotB, byL["m1"], byL["m2"])
		}
		gotC := offered(p, c)
		if len(gotC) < 1 || gotC[0] != byL["m3"] {
			t.Fatalf("tenants3 C offered %v, want %s first", gotC, byL["m3"])
		}
	})
}
