package replay

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func indexOfMock(list []string, target string) int {
	for i, name := range list {
		if name == target {
			return i
		}
	}
	return -1
}

func makePGQueryWithBind(name, class, sqlNorm string, bindVal any, colName string, retVal any, cmdComplete string, reqAt, resAt time.Time) *models.Mock {
	var binds models.PostgresV3Cells
	if bindVal != nil {
		binds = models.PostgresV3Cells{{Value: bindVal}}
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.PostgresV3,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
			PostgresV3: &models.PostgresV3Spec{
				Type: models.PostgresV3TypeQuery,
				Query: &models.PostgresV3QuerySpec{
					Class:         class,
					SQLNormalized: sqlNorm,
					BindValues:    binds,
					Response: &models.PostgresV3Response{
						RowDescription:  []models.PostgresV3ColumnDescriptor{{Name: colName, TypeOID: 25}},
						Rows:            []models.PostgresV3Cells{{{Value: retVal}}},
						CommandComplete: cmdComplete,
					},
				},
			},
		},
	}
}

func makeMongoGetMoreMock(name string, cursorID, nextCursorID int64, batchNum int, reqAt, resAt time.Time) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.Mongo,
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "lifetime": "perTest"},
			ReqTimestampMock: reqAt,
			ResTimestampMock: resAt,
			MongoRequests: []models.MongoRequest{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"getMore":%d,"collection":"orders","$db":"app"} }`, cursorID)},
				},
			}},
			MongoResponses: []models.MongoResponse{{
				Header: &models.MongoHeader{Opcode: 2013},
				Message: &models.MongoOpMessage{
					Sections: []string{fmt.Sprintf(`{ SectionSingle msg: {"cursor":{"id":%d,"nextBatch":[{"n":%d}]},"ok":1} }`, nextCursorID, batchNum)},
				},
			}},
		},
	}
}

func TestOverlapAloneRoute_ExcludedAndCoarseFallback(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	const selectSQL = "SELECT stock FROM items WHERE sku = $1"
	const updateSQL = "UPDATE items SET stock = stock - 1 WHERE sku = $1"

	plan := func(t *testing.T, tsID string, cases []*models.TestCase, mocks []*models.Mock) *exactPlan {
		t.Helper()
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsID, cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts(tsID, cases, nil, true, nil, mocks)
		return p
	}

	t.Run("probe2w_standalone_orders_different_sku", func(t *testing.T) {
		orders := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"sku-1"}`, recorded(200, nil, `{"ok":true}`, nil))
		healthIn := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		ordersAlone := tmplCase(3, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"sku-2"}`, recorded(200, nil, `{"ok":true}`, nil))
		healthAlone := tmplCase(4, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		orders.HTTPReq.Timestamp, orders.HTTPResp.Timestamp = ms(0), ms(100)
		healthIn.HTTPReq.Timestamp, healthIn.HTTPResp.Timestamp = ms(5), ms(25)
		ordersAlone.HTTPReq.Timestamp, ordersAlone.HTTPResp.Timestamp = ms(200), ms(220)
		healthAlone.HTTPReq.Timestamp, healthAlone.HTTPResp.Timestamp = ms(300), ms(310)

		mocks := []*models.Mock{
			makePGQueryWithBind("m1", "read", selectSQL, "sku-1", "stock", "5", "SELECT 1", ms(15), ms(17)),
			makePGQueryWithBind("m-upd", "write", updateSQL, "sku-1", "stock", "1", "UPDATE 1", ms(45), ms(47)),
			makePGQueryWithBind("m2", "read", selectSQL, "sku-1", "stock", "4", "SELECT 1", ms(80), ms(82)),
			makePGQueryWithBind("m3", "read", selectSQL, "sku-2", "stock", "9", "SELECT 1", ms(210), ms(212)),
		}
		p := plan(t, "ts-probe2w-sku2", []*models.TestCase{orders, healthIn, ordersAlone, healthAlone}, mocks)

		p.noteOverlapBegin(orders.Name)
		cands := append(append([]string(nil), p.ownedServing(orders.Name)...), p.concurrentServing(orders.Name)...)
		i1, i2 := indexOfMock(cands, "m1"), indexOfMock(cands, "m2")
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("orders candidates = %v, want m1 before m2", cands)
		}
	})

	t.Run("probe2w_both_routes_excluded_zero_call_orders", func(t *testing.T) {
		orders := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"sku-1"}`, recorded(200, nil, `{"ok":true}`, nil))
		healthIn := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		ordersAlone := tmplCase(3, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"cached"}`, recorded(200, nil, `{"cached":true}`, nil))
		healthAlone := tmplCase(4, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		orders.HTTPReq.Timestamp, orders.HTTPResp.Timestamp = ms(0), ms(100)
		healthIn.HTTPReq.Timestamp, healthIn.HTTPResp.Timestamp = ms(5), ms(25)
		ordersAlone.HTTPReq.Timestamp, ordersAlone.HTTPResp.Timestamp = ms(200), ms(220)
		healthAlone.HTTPReq.Timestamp, healthAlone.HTTPResp.Timestamp = ms(300), ms(310)

		mocks := []*models.Mock{
			makePGQueryWithBind("m1", "read", selectSQL, "sku-1", "stock", "5", "SELECT 1", ms(15), ms(17)),
			makePGQueryWithBind("m-upd", "write", updateSQL, "sku-1", "stock", "1", "UPDATE 1", ms(45), ms(47)),
			makePGQueryWithBind("m2", "read", selectSQL, "sku-1", "stock", "4", "SELECT 1", ms(80), ms(82)),
		}
		p := plan(t, "ts-probe2w-both-excl-200", []*models.TestCase{orders, healthIn, ordersAlone, healthAlone}, mocks)

		p.noteOverlapBegin(orders.Name)
		cands := append(append([]string(nil), p.ownedServing(orders.Name)...), p.concurrentServing(orders.Name)...)
		i1, i2 := indexOfMock(cands, "m1"), indexOfMock(cands, "m2")
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("orders candidates = %v, want m1 before m2 when both routes are excluded", cands)
		}
	})

	t.Run("probe2w_both_routes_excluded_400", func(t *testing.T) {
		orders := tmplCase(1, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"sku-1"}`, recorded(400, nil, `{"err":"out_of_stock"}`, nil))
		healthIn := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		ordersAlone := tmplCase(3, "shop.test", http.MethodPost, "/orders", nil, `{"sku":""}`, recorded(400, nil, `{"err":"bad_sku"}`, nil))
		healthAlone := tmplCase(4, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		orders.HTTPReq.Timestamp, orders.HTTPResp.Timestamp = ms(0), ms(100)
		healthIn.HTTPReq.Timestamp, healthIn.HTTPResp.Timestamp = ms(5), ms(25)
		ordersAlone.HTTPReq.Timestamp, ordersAlone.HTTPResp.Timestamp = ms(200), ms(220)
		healthAlone.HTTPReq.Timestamp, healthAlone.HTTPResp.Timestamp = ms(300), ms(310)

		mocks := []*models.Mock{
			makePGQueryWithBind("m1", "read", selectSQL, "sku-1", "stock", "5", "SELECT 1", ms(15), ms(17)),
			makePGQueryWithBind("m-upd", "write", updateSQL, "sku-1", "stock", "1", "UPDATE 1", ms(45), ms(47)),
			makePGQueryWithBind("m2", "read", selectSQL, "sku-1", "stock", "4", "SELECT 1", ms(80), ms(82)),
		}
		p := plan(t, "ts-probe2w-both-excl-400", []*models.TestCase{orders, healthIn, ordersAlone, healthAlone}, mocks)

		p.noteOverlapBegin(orders.Name)
		cands := append(append([]string(nil), p.ownedServing(orders.Name)...), p.concurrentServing(orders.Name)...)
		i1, i2 := indexOfMock(cands, "m1"), indexOfMock(cands, "m2")
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("orders 400 candidates = %v, want m1 before m2 when both routes are excluded", cands)
		}
	})

	t.Run("auditw_standalone_inner_different_bind_value", func(t *testing.T) {
		exp := tmplCase(1, "shop.test", http.MethodPost, "/auditexp", nil, `{"sku":"sku-1"}`, recorded(200, nil, `{"ok":true}`, nil))
		impIn := tmplCase(2, "shop.test", http.MethodPost, "/auditimp", nil, `{"sku":"sku-1"}`, recorded(200, nil, `{"ok":true}`, nil))
		impAlone := tmplCase(3, "shop.test", http.MethodPost, "/auditimp", nil, `{"sku":"sku-2"}`, recorded(200, nil, `{"ok":true}`, nil))
		exp.HTTPReq.Timestamp, exp.HTTPResp.Timestamp = ms(0), ms(100)
		impIn.HTTPReq.Timestamp, impIn.HTTPResp.Timestamp = ms(20), ms(60)
		impAlone.HTTPReq.Timestamp, impAlone.HTTPResp.Timestamp = ms(200), ms(220)

		mocks := []*models.Mock{
			makePGQueryWithBind("m1", "read", selectSQL, "sku-1", "stock", "5", "SELECT 1", ms(50), ms(52)),
			makePGQueryWithBind("m2", "read", selectSQL, "sku-1", "stock", "4", "SELECT 1", ms(90), ms(92)),
			makePGQueryWithBind("m3", "read", selectSQL, "sku-2", "stock", "9", "SELECT 1", ms(210), ms(212)),
		}
		p := plan(t, "ts-auditw-diff-bind", []*models.TestCase{exp, impIn, impAlone}, mocks)

		p.noteOverlapBegin(exp.Name)
		cands := append(append([]string(nil), p.ownedServing(exp.Name)...), p.concurrentServing(exp.Name)...)
		if len(cands) < 1 || cands[0] != "m2" {
			t.Fatalf("auditw exp offered %v, want m2 first (imp alone window matched coarse shape)", cands)
		}
	})
}

func TestOverlapSoftForced_SameTestEarlierEqualCallNotSwapped(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 30, 0, 0, time.UTC)

	t.Run("pg_nextval_with_unrelated_inner_route", func(t *testing.T) {
		var cases []*models.TestCase
		var mocks []*models.Mock
		type pair struct {
			ord   *models.TestCase
			first string
			sec   string
		}
		var pairs []pair
		for k := 0; k < 3; k++ {
			off := time.Duration(k*300) * time.Millisecond
			at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
			v1, v2 := 1044+2*k, 1045+2*k
			ord := tmplCase(2*k+1, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"1"}`,
				recorded(200, nil, fmt.Sprintf(`{"id":%d}`, v2), nil))
			cart := tmplCase(2*k+2, "shop.test", http.MethodGet, "/cart/count", nil, "",
				recorded(200, nil, `{"count":3}`, nil))
			ord.Name = fmt.Sprintf("post-orders-%d", k+1)
			cart.Name = fmt.Sprintf("get-cart-count-%d", k+1)
			ord.HTTPReq.Timestamp, ord.HTTPResp.Timestamp = at(0), at(100)
			cart.HTTPReq.Timestamp, cart.HTTPResp.Timestamp = at(20), at(60)

			n1 := fmt.Sprintf("seq-%d", 2*k+1)
			n2 := fmt.Sprintf("seq-%d", 2*k+2)
			mocks = append(mocks,
				makePGQueryWithBind(n1, "app", "select nextval('hibernate_sequence')", nil, "nextval", fmt.Sprintf("%d", v1), "SELECT 1", at(50), at(52)),
				makePGQueryWithBind(n2, "app", "select nextval('hibernate_sequence')", nil, "nextval", fmt.Sprintf("%d", v2), "SELECT 1", at(90), at(92)),
			)
			cases = append(cases, ord, cart)
			pairs = append(pairs, pair{ord: ord, first: n1, sec: n2})
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-nextval-order", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-nextval-order", cases, nil, true, nil, mocks)

		for _, pr := range pairs {
			p.noteOverlapBegin(pr.ord.Name)
			cands := append(append([]string(nil), p.ownedServing(pr.ord.Name)...), p.concurrentServing(pr.ord.Name)...)
			i1, i2 := indexOfMock(cands, pr.first), indexOfMock(cands, pr.sec)
			if i1 < 0 || i2 < 0 || i1 >= i2 {
				t.Fatalf("%s offered %v, want [%s %s] in recorded order", pr.ord.Name, cands, pr.first, pr.sec)
			}
			p.noteOverlapDone(pr.ord.Name, []models.MockState{{Name: pr.first}, {Name: pr.sec}})
		}
	})

	t.Run("redis_incr_with_unrelated_inner_route", func(t *testing.T) {
		mkIncr := func(name string, val int, reqT, resT time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Kind:    models.REDIS,
				Name:    name,
				Spec: models.MockSpec{
					Metadata: map[string]string{"destAddr": "127.0.0.1:6379"},
					GenericRequests: []models.Payload{{
						Origin:  models.FromClient,
						Message: []models.OutputBinary{{Type: "string", Data: "*2\r\n$4\r\nINCR\r\n$9\r\norder:seq\r\n"}},
					}},
					GenericResponses: []models.Payload{{
						Origin:  models.FromServer,
						Message: []models.OutputBinary{{Type: "string", Data: fmt.Sprintf(":%d\r\n", val)}},
					}},
					ReqTimestampMock: reqT,
					ResTimestampMock: resT,
				},
			}
		}

		var cases []*models.TestCase
		var mocks []*models.Mock
		type pair struct {
			ord   *models.TestCase
			first string
			sec   string
		}
		var pairs []pair
		for k := 0; k < 3; k++ {
			off := time.Duration(k*300) * time.Millisecond
			at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
			v1, v2 := 2044+2*k, 2045+2*k
			ord := tmplCase(2*k+1, "shop.test", http.MethodPost, "/orders", nil, `{"sku":"1"}`,
				recorded(200, nil, fmt.Sprintf(`{"id":"%d"}`, v2), nil))
			cart := tmplCase(2*k+2, "shop.test", http.MethodGet, "/cart/count", nil, "",
				recorded(200, nil, `{"count":3}`, nil))
			ord.Name = fmt.Sprintf("post-orders-redis-%d", k+1)
			cart.Name = fmt.Sprintf("get-cart-redis-%d", k+1)
			ord.HTTPReq.Timestamp, ord.HTTPResp.Timestamp = at(0), at(100)
			cart.HTTPReq.Timestamp, cart.HTTPResp.Timestamp = at(20), at(60)

			n1 := fmt.Sprintf("incr-%d", 2*k+1)
			n2 := fmt.Sprintf("incr-%d", 2*k+2)
			mocks = append(mocks, mkIncr(n1, v1, at(50), at(52)), mkIncr(n2, v2, at(90), at(92)))
			cases = append(cases, ord, cart)
			pairs = append(pairs, pair{ord: ord, first: n1, sec: n2})
		}

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-redis-incr-order", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-redis-incr-order", cases, nil, true, nil, mocks)

		for _, pr := range pairs {
			p.noteOverlapBegin(pr.ord.Name)
			cands := append(append([]string(nil), p.ownedServing(pr.ord.Name)...), p.concurrentServing(pr.ord.Name)...)
			i1, i2 := indexOfMock(cands, pr.first), indexOfMock(cands, pr.sec)
			if i1 < 0 || i2 < 0 || i1 >= i2 {
				t.Fatalf("%s offered %v, want [%s %s] in recorded order", pr.ord.Name, cands, pr.first, pr.sec)
			}
			p.noteOverlapDone(pr.ord.Name, []models.MockState{{Name: pr.first}, {Name: pr.sec}})
		}
	})

	t.Run("http_post_status_poll_same_route_overlap", func(t *testing.T) {
		mkPoll := func(name, status string, reqT, resT time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: reqT,
					ResTimestampMock: resT,
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://worker.local/jobs/status",
						Body:   `{"job":"alpha"}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       fmt.Sprintf(`{"state":"%s"}`, status),
					},
				},
			}
		}

		var cases []*models.TestCase
		var mocks []*models.Mock
		// Two standalone tests on POST /jobs/wait establish $.state with agree == 2.
		for s := 0; s < 2; s++ {
			off := time.Duration(s*200) * time.Millisecond
			at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
			st := fmt.Sprintf("done-standalone-%d", 601+s)
			tc := tmplCase(100+s, "shop.test", http.MethodPost, "/jobs/wait", nil, `{"job":"alpha"}`,
				recorded(200, nil, fmt.Sprintf(`{"state":"%s"}`, st), nil))
			tc.Name = fmt.Sprintf("post-jobs-alone-%d", s+1)
			tc.HTTPReq.Timestamp, tc.HTTPResp.Timestamp = at(0), at(40)
			cases = append(cases, tc)
			mocks = append(mocks, mkPoll(fmt.Sprintf("poll-alone-%d", s+1), st, at(10), at(12)))
		}

		// Overlapping component where both of outer's polls are covered by
		// same-route inner windows: Step 2a soft-forces only the second poll
		// ("done") to outer while the first poll ("pending") stays open under
		// inner1. Because HTTP POST status polls are OutsideCallUnknown (not
		// OutsideCallWrite), outer must keep [pending, done] order.
		off := 1000 * time.Millisecond
		at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
		outer := tmplCase(1, "shop.test", http.MethodPost, "/jobs/wait", nil, `{"job":"alpha"}`,
			recorded(200, nil, `{"state":"done-301"}`, nil))
		inner1 := tmplCase(2, "shop.test", http.MethodPost, "/jobs/wait", nil, `{"job":"alpha"}`,
			recorded(200, nil, `{"state":"done-401"}`, nil))
		inner2 := tmplCase(3, "shop.test", http.MethodPost, "/jobs/wait", nil, `{"job":"alpha"}`,
			recorded(200, nil, `{"state":"done-501"}`, nil))
		outer.Name = "post-jobs-outer-1"
		inner1.Name = "post-jobs-inner-1"
		inner2.Name = "post-jobs-inner-2"
		outer.HTTPReq.Timestamp, outer.HTTPResp.Timestamp = at(0), at(100)
		inner1.HTTPReq.Timestamp, inner1.HTTPResp.Timestamp = at(20), at(60)
		inner2.HTTPReq.Timestamp, inner2.HTTPResp.Timestamp = at(70), at(95)

		cases = append(cases, outer, inner1, inner2)
		mocks = append(mocks,
			mkPoll("poll-inner-1", "done-401", at(35), at(37)),
			mkPoll("poll-outer-1", "pending-301", at(50), at(52)),
			mkPoll("poll-inner-2", "done-501", at(80), at(82)),
			mkPoll("poll-outer-2", "done-301", at(90), at(92)),
		)

		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf("ts-post-poll-order", cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts("ts-post-poll-order", cases, nil, true, nil, mocks)
		if p.overlap == nil || !p.overlap.hasForced {
			t.Fatalf("expected Step 2a soft-forcing on poll-outer-2")
		}
		p.overlap.ensureWinIndex()
		p.overlap.ensureMockIndex()
		if f1 := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["poll-outer-1"])); f1 != -1 {
			t.Fatalf("expected poll-outer-1 to stay open (-1), got forcedOwner=%d", f1)
		}
		if f2 := p.overlap.forcedOwnerOf(int(p.overlap.mockIdxByName["poll-outer-2"])); f2 != p.overlap.winIdxByTest[outer.Name] {
			t.Fatalf("expected poll-outer-2 soft-forced to %s, got forcedOwner=%d", outer.Name, f2)
		}

		p.noteOverlapBegin(outer.Name)
		cands := append(append([]string(nil), p.ownedServing(outer.Name)...), p.concurrentServing(outer.Name)...)
		i1, i2 := indexOfMock(cands, "poll-outer-1"), indexOfMock(cands, "poll-outer-2")
		if i1 < 0 || i2 < 0 || i1 >= i2 {
			t.Fatalf("%s offered %v, want [poll-outer-1 poll-outer-2] in recorded order", outer.Name, cands)
		}
	})

	t.Run("http_post_stock_same_route_nested_outer_keeps_own_calls", func(t *testing.T) {
		mkMark := func(name, val string, reqT, resT time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					ReqTimestampMock: reqT,
					ResTimestampMock: resT,
					HTTPReq: &models.HTTPReq{
						Method: models.Method("POST"),
						URL:    "http://svc.local/marks",
						Body:   `{"at":0}`,
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Body:       fmt.Sprintf(`{"value":"%s"}`, val),
					},
				},
			}
		}

		type pair struct {
			outer, inner *models.TestCase
			m1, m2, m3   string
		}
		build := func(tsID string) (*exactPlan, []pair) {
			var cases []*models.TestCase
			var mocks []*models.Mock
			var pairs []pair
			for k := 0; k < 3; k++ {
				off := time.Duration(k*300) * time.Millisecond
				at := func(ms int) time.Time { return base.Add(off + time.Duration(ms)*time.Millisecond) }
				v1, v2, v3 := 401+3*k, 402+3*k, 403+3*k
				tOut := tmplCase(2*k+1, "127.0.0.1:8096", http.MethodPost, "/stock/1", nil, `{"qty":1}`,
					recorded(200, nil, fmt.Sprintf(`{"answer":"%d %d","request":"q%06dq"}`, v1, v3, 2*k+1), nil))
				tIn := tmplCase(2*k+2, "127.0.0.1:8096", http.MethodPost, "/stock/1", nil, `{"qty":1}`,
					recorded(200, nil, fmt.Sprintf(`{"answer":"%d","request":"q%06dq"}`, v2, 2*k+2), nil))
				tOut.Name = fmt.Sprintf("post-stock-http-%d", 2*k+1)
				tIn.Name = fmt.Sprintf("post-stock-http-%d", 2*k+2)
				tOut.HTTPReq.Timestamp, tOut.HTTPResp.Timestamp = at(0), at(100)
				tIn.HTTPReq.Timestamp, tIn.HTTPResp.Timestamp = at(30), at(60)

				n1 := fmt.Sprintf("mark-%d", 3*k+1)
				n2 := fmt.Sprintf("mark-%d", 3*k+2)
				n3 := fmt.Sprintf("mark-%d", 3*k+3)
				mocks = append(mocks,
					mkMark(n1, fmt.Sprintf("%d", v1), at(20), at(22)),
					mkMark(n2, fmt.Sprintf("%d", v2), at(45), at(47)),
					mkMark(n3, fmt.Sprintf("%d", v3), at(80), at(82)),
				)
				cases = append(cases, tOut, tIn)
				pairs = append(pairs, pair{outer: tOut, inner: tIn, m1: n1, m2: n2, m3: n3})
			}

			r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
			wm, worker, _ := r.windowOwnershipOf(tsID, cases, "no-mappings", nil, mocks, nil)
			p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
			r.exact = p
			r.planOverlapCandidatesWithCounts(tsID, cases, nil, true, nil, mocks)
			if p.overlap == nil || !p.overlap.hasForced {
				t.Fatalf("%s: expected Step 2a soft-forcing on outer exclusive marks", tsID)
			}
			p.overlap.ensureWinIndex()
			p.overlap.ensureMockIndex()
			for _, pr := range pairs {
				wOut := p.overlap.winIdxByTest[pr.outer.Name]
				wIn := p.overlap.winIdxByTest[pr.inner.Name]
				i1 := int(p.overlap.mockIdxByName[pr.m1])
				i2 := int(p.overlap.mockIdxByName[pr.m2])
				i3 := int(p.overlap.mockIdxByName[pr.m3])
				if f := p.overlap.forcedOwnerOf(i1); f != wOut || !p.overlap.isForcedSoft(i1) {
					t.Fatalf("%s: expected %s soft-forced to %s (%d), got forced=%d soft=%v", tsID, pr.m1, pr.outer.Name, wOut, f, p.overlap.isForcedSoft(i1))
				}
				if f := p.overlap.forcedOwnerOf(i3); f != wOut || !p.overlap.isForcedSoft(i3) {
					t.Fatalf("%s: expected %s soft-forced to %s (%d), got forced=%d soft=%v", tsID, pr.m3, pr.outer.Name, wOut, f, p.overlap.isForcedSoft(i3))
				}
				if f := p.overlap.forcedOwnerOf(i2); f != -1 {
					t.Fatalf("%s: expected %s open (-1), got forced=%d", tsID, pr.m2, f)
				}
				if ro := p.overlap.releasedOwner[i2]; ro != wIn {
					t.Fatalf("%s: expected releasedOwner[%s]=%d (%s), got %d", tsID, pr.m2, wIn, pr.inner.Name, ro)
				}
			}
			return p, pairs
		}

		t.Run("forward_T1_then_T2", func(t *testing.T) {
			p, pairs := build("ts-http-stock-fwd")
			for _, pr := range pairs {
				p.noteOverlapBegin(pr.outer.Name)
				gotOut := append(append([]string(nil), p.ownedServing(pr.outer.Name)...), p.concurrentServing(pr.outer.Name)...)
				if len(gotOut) < 2 || gotOut[0] != pr.m1 || gotOut[1] != pr.m3 {
					t.Fatalf("%s offered %v, want [%s %s] ahead of inner's %s", pr.outer.Name, gotOut, pr.m1, pr.m3, pr.m2)
				}
				p.noteOverlapDone(pr.outer.Name, []models.MockState{{Name: pr.m1}, {Name: pr.m3}})

				p.noteOverlapBegin(pr.inner.Name)
				gotIn := append(append([]string(nil), p.ownedServing(pr.inner.Name)...), p.concurrentServing(pr.inner.Name)...)
				if len(gotIn) < 1 || gotIn[0] != pr.m2 {
					t.Fatalf("%s offered %v, want %s first", pr.inner.Name, gotIn, pr.m2)
				}
				p.noteOverlapDone(pr.inner.Name, []models.MockState{{Name: pr.m2}})
			}
		})

		t.Run("reverse_T2_then_T1", func(t *testing.T) {
			p, pairs := build("ts-http-stock-rev")
			for _, pr := range pairs {
				p.noteOverlapBegin(pr.inner.Name)
				gotIn := append(append([]string(nil), p.ownedServing(pr.inner.Name)...), p.concurrentServing(pr.inner.Name)...)
				if len(gotIn) < 1 || gotIn[0] != pr.m2 {
					t.Fatalf("%s offered %v, want %s first", pr.inner.Name, gotIn, pr.m2)
				}
				p.noteOverlapDone(pr.inner.Name, []models.MockState{{Name: pr.m2}})

				p.noteOverlapBegin(pr.outer.Name)
				gotOut := append(append([]string(nil), p.ownedServing(pr.outer.Name)...), p.concurrentServing(pr.outer.Name)...)
				if len(gotOut) < 2 || gotOut[0] != pr.m1 || gotOut[1] != pr.m3 {
					t.Fatalf("%s offered %v, want [%s %s] in order", pr.outer.Name, gotOut, pr.m1, pr.m3)
				}
				p.noteOverlapDone(pr.outer.Name, []models.MockState{{Name: pr.m1}, {Name: pr.m3}})
			}
		})
	})
}

func TestOverlapCursorPages_PreserveRecordedOrder(t *testing.T) {
	base := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)
	ms := func(v int64) time.Time { return base.Add(time.Duration(v) * time.Millisecond) }

	plan := func(t *testing.T, tsID string, cases []*models.TestCase, mocks []*models.Mock) *exactPlan {
		t.Helper()
		r := &Replayer{logger: zap.NewNop(), config: &config.Config{}, instrumentation: servesConcurrent(true)}
		wm, worker, _ := r.windowOwnershipOf(tsID, cases, "no-mappings", nil, mocks, nil)
		p := newExactPlanWithExcluded(wm, worker, nil, mocks, nil)
		r.exact = p
		r.planOverlapCandidatesWithCounts(tsID, cases, nil, true, nil, mocks)
		return p
	}

	t.Run("mongo_two_overlapping_exports_same_route", func(t *testing.T) {
		expA := tmplCase(1, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":300}`, nil))
		expB := tmplCase(2, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":300}`, nil))
		expA.HTTPReq.Timestamp, expA.HTTPResp.Timestamp = ms(0), ms(300)
		expB.HTTPReq.Timestamp, expB.HTTPResp.Timestamp = ms(50), ms(250)

		mocks := []*models.Mock{
			makeMongoGetMoreMock("a-p1", 9001, 9001, 1, ms(40), ms(42)),
			makeMongoGetMoreMock("b-p1", 9002, 9002, 1, ms(80), ms(82)),
			makeMongoGetMoreMock("a-p2", 9001, 9001, 2, ms(100), ms(102)),
			makeMongoGetMoreMock("b-p2", 9002, 9002, 2, ms(140), ms(142)),
			makeMongoGetMoreMock("b-p3", 9002, 0, 3, ms(220), ms(222)),
			makeMongoGetMoreMock("a-p3", 9001, 0, 3, ms(280), ms(282)),
		}
		p := plan(t, "ts-mongo-2exports", []*models.TestCase{expA, expB}, mocks)

		p.noteOverlapBegin(expA.Name)
		cands := append(append([]string(nil), p.ownedServing(expA.Name)...), p.concurrentServing(expA.Name)...)
		i1, i2, i3 := indexOfMock(cands, "a-p1"), indexOfMock(cands, "a-p2"), indexOfMock(cands, "a-p3")
		if i1 < 0 || i2 < 0 || i3 < 0 || i1 >= i2 || i2 >= i3 {
			t.Fatalf("expA candidates = %v, want a-p1 < a-p2 < a-p3 in recorded page order", cands)
		}
	})

	t.Run("mongo_export_with_healthz_over_page1_never_alone", func(t *testing.T) {
		expA := tmplCase(1, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":300}`, nil))
		health := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		expA.HTTPReq.Timestamp, expA.HTTPResp.Timestamp = ms(0), ms(300)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(20), ms(60)

		mocks := []*models.Mock{
			makeMongoGetMoreMock("a-p1", 9001, 9001, 1, ms(40), ms(42)),
			makeMongoGetMoreMock("a-p2", 9001, 9001, 2, ms(100), ms(102)),
			makeMongoGetMoreMock("a-p3", 9001, 0, 3, ms(280), ms(282)),
		}
		p := plan(t, "ts-mongo-healthz", []*models.TestCase{expA, health}, mocks)

		p.noteOverlapBegin(expA.Name)
		cands := append(append([]string(nil), p.ownedServing(expA.Name)...), p.concurrentServing(expA.Name)...)
		i1, i2, i3 := indexOfMock(cands, "a-p1"), indexOfMock(cands, "a-p2"), indexOfMock(cands, "a-p3")
		if i1 < 0 || i2 < 0 || i3 < 0 || i1 >= i2 || i2 >= i3 {
			t.Fatalf("expA with healthz candidates = %v, want a-p1 < a-p2 < a-p3 in recorded page order", cands)
		}
	})

	t.Run("pg_fetch_overlapping_exports_same_route", func(t *testing.T) {
		expA := tmplCase(1, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":300}`, nil))
		expB := tmplCase(2, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":100}`, nil))
		expA.HTTPReq.Timestamp, expA.HTTPResp.Timestamp = ms(0), ms(300)
		expB.HTTPReq.Timestamp, expB.HTTPResp.Timestamp = ms(50), ms(250)

		mocks := []*models.Mock{
			makePGQueryWithBind("a-f1", "read", "FETCH 100 FROM c1", nil, "row", "p1", "FETCH 100", ms(40), ms(42)),
			makePGQueryWithBind("a-f2", "read", "FETCH 100 FROM c1", nil, "row", "p2", "FETCH 100", ms(100), ms(102)),
			makePGQueryWithBind("a-f3", "read", "FETCH 100 FROM c1", nil, "row", "p3", "FETCH 42", ms(280), ms(282)),
		}
		p := plan(t, "ts-pg-fetch", []*models.TestCase{expA, expB}, mocks)

		p.noteOverlapBegin(expA.Name)
		cands := append(append([]string(nil), p.ownedServing(expA.Name)...), p.concurrentServing(expA.Name)...)
		i1, i2, i3 := indexOfMock(cands, "a-f1"), indexOfMock(cands, "a-f2"), indexOfMock(cands, "a-f3")
		if i1 < 0 || i2 < 0 || i3 < 0 || i1 >= i2 || i2 >= i3 {
			t.Fatalf("expA PG FETCH candidates = %v, want a-f1 < a-f2 < a-f3 in recorded page order", cands)
		}
	})

	t.Run("pg_portal_suspended_overlapping_exports_same_route", func(t *testing.T) {
		expA := tmplCase(1, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":300}`, nil))
		expB := tmplCase(2, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":150}`, nil))
		expA.HTTPReq.Timestamp, expA.HTTPResp.Timestamp = ms(0), ms(300)
		expB.HTTPReq.Timestamp, expB.HTTPResp.Timestamp = ms(50), ms(250)

		const exportSQL = "SELECT id, name FROM big_table"
		addRow := func(mk *models.Mock, extra string) *models.Mock {
			mk.Spec.PostgresV3.Query.Response.Rows = append(
				mk.Spec.PostgresV3.Query.Response.Rows,
				models.PostgresV3Cells{{Value: extra}},
			)
			return mk
		}
		mocks := []*models.Mock{
			addRow(makePGQueryWithBind("a-p1", "read", exportSQL, nil, "id", "1", "PORTAL_SUSPENDED", ms(40), ms(42)), "2"),
			addRow(makePGQueryWithBind("b-p1", "read", exportSQL, nil, "id", "10", "PORTAL_SUSPENDED", ms(80), ms(82)), "11"),
			addRow(makePGQueryWithBind("a-p2", "read", exportSQL, nil, "id", "2", "PORTAL_SUSPENDED", ms(100), ms(102)), "3"),
			makePGQueryWithBind("b-p2", "read", exportSQL, nil, "id", "20", "SELECT 15", ms(240), ms(242)),
			makePGQueryWithBind("a-p3", "read", exportSQL, nil, "id", "3", "SELECT 42", ms(280), ms(282)),
		}
		p := plan(t, "ts-pg-portal", []*models.TestCase{expA, expB}, mocks)

		p.noteOverlapBegin(expA.Name)
		cands := append(append([]string(nil), p.ownedServing(expA.Name)...), p.concurrentServing(expA.Name)...)
		i1, i2, i3 := indexOfMock(cands, "a-p1"), indexOfMock(cands, "a-p2"), indexOfMock(cands, "a-p3")
		if i1 < 0 || i2 < 0 || i3 < 0 || i1 >= i2 || i2 >= i3 {
			t.Fatalf("expA PG PORTAL_SUSPENDED candidates = %v, want a-p1 < a-p2 < a-p3 in recorded page order", cands)
		}
	})

	t.Run("cursor_alone_window_on_disk_does_not_poison_route", func(t *testing.T) {
		exp := tmplCase(1, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":100}`, nil))
		health := tmplCase(2, "shop.test", http.MethodGet, "/healthz", nil, "", recorded(200, nil, `{"ok":true}`, nil))
		expAlone := tmplCase(3, "shop.test", http.MethodGet, "/exports", nil, "", recorded(200, nil, `{"rows":100}`, nil))
		exp.HTTPReq.Timestamp, exp.HTTPResp.Timestamp = ms(0), ms(100)
		health.HTTPReq.Timestamp, health.HTTPResp.Timestamp = ms(20), ms(60)
		expAlone.HTTPReq.Timestamp, expAlone.HTTPResp.Timestamp = ms(200), ms(250)
		cases := []*models.TestCase{exp, health, expAlone}

		m1 := makeMongoGetMoreMock("m1", 9001, 9001, 1, ms(30), ms(32))
		m2 := makeMongoGetMoreMock("m2", 9001, 0, 2, ms(80), ms(82))
		mAlone := makeMongoGetMoreMock("m-alone", 9003, 0, 1, ms(220), ms(222))
		rawMocks := []*models.Mock{m1, m2, mAlone}

		ranges := overlapRangesWithAloneRoutes(cases)
		src := &countingBatchSource{payloads: make(map[string]*models.Mock, len(rawMocks))}
		diskMocks := make([]*models.Mock, len(rawMocks))
		for i, m := range rawMocks {
			src.payloads[m.Name] = m.ShallowCopy()
			stub := m.ShallowCopy()
			needShape := models.InOverlapRanges(ranges, m.Spec.ReqTimestampMock)
			stub.LeavePayloadOnDiskForOverlap(src, models.PayloadAt{Name: m.Name, Offset: int64(i), Length: 128}, needShape)
			diskMocks[i] = stub
		}

		p := plan(t, "ts-cursor-disk-alone", cases, diskMocks)
		if p.overlap == nil {
			t.Fatalf("expected non-nil overlap plan")
		}
		rha, _, _ := p.overlap.computeAloneRouteShapes(diskMocks, p.overlap.compWinStart, p.overlap.compWinEnd, p.overlap.compSize)
		if !rha["GET /exports"] {
			t.Fatalf("alone-window cursor mock on disk must not poison routeHasAlone for GET /exports")
		}
	})
}
