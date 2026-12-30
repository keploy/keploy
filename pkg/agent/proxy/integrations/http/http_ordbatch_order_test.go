package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkOrdBatchMock(name string, seq int, path, body, respBody string, reqBodyNoise map[string][]string, recAt time.Time) *models.Mock {
	m := mkCustHostPostMock(name, seq, body, respBody, reqBodyNoise)
	m.Spec.HTTPReq.URL = "http://127.0.0.1:8097" + path
	m.Spec.ReqTimestampMock = recAt
	m.Spec.ResTimestampMock = recAt.Add(time.Millisecond)
	return m
}

func runOrdBatchMatch(t *testing.T, h *HTTP, db *custHostTestDb, path, body string) (*models.Mock, bool) {
	t.Helper()
	u, err := url.Parse("http://127.0.0.1:8097" + path)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	in := &req{
		method: nethttp.MethodPost,
		url:    u,
		header: nethttp.Header{
			"Host":         []string{"127.0.0.1:8097"},
			"Content-Type": []string{"application/json"},
		},
		body: []byte(body),
	}
	ownFn := func(m *models.Mock) bool { return db.OwnedByOpenTest(m) }
	ctx := context.WithValue(context.Background(), ownedKey{}, ownFn)
	ctx = context.WithValue(ctx, storeKey{}, db)
	var how servedAs
	ok, served, _, matchErr := h.matchServing(ctx, &how, in, db, db, nil, nil, nil, true, false, false, true, true)
	if matchErr != nil {
		t.Fatalf("h.match(%s %s): %v", path, body, matchErr)
	}
	return served, ok
}

func TestHTTP_OrdBatch_RecordedOrderPreservedForNewDatedNumbers(t *testing.T) {
	now := time.Now().UTC()
	today := now.Format("20060102")
	recA := "ORD-" + today + "-0001"
	recB := "ORD-" + today + "-0002"
	liveA := "ORD-" + today + "-1001"
	liveB := "ORD-" + today + "-1002"

	// Same route: recorded ORD-1 (5001, 5002), ORD-2 (5003, 5004) with distinct
	// single-use order numbers in a batch; live N1, N1, N2, N2 must get 5001,
	// 5002, 5003, 5004 in recorded order (never swapped via min numeric distance).
	t.Run("same_route_unmarked_all_distinct_orders_in_recorded_order", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m1 := mkOrdBatchMock("ob-1", 1, "/sms", `{"order_no":"ORD-`+today+`-0001"}`, `{"receipt":5001}`, nil, now.Add(-4*time.Second))
		m2 := mkOrdBatchMock("ob-2", 2, "/sms", `{"order_no":"ORD-`+today+`-0002"}`, `{"receipt":5002}`, nil, now.Add(-3*time.Second))
		m3 := mkOrdBatchMock("ob-3", 3, "/sms", `{"order_no":"ORD-`+today+`-0003"}`, `{"receipt":5003}`, nil, now.Add(-2*time.Second))
		m4 := mkOrdBatchMock("ob-4", 4, "/sms", `{"order_no":"ORD-`+today+`-0004"}`, `{"receipt":5004}`, nil, now.Add(-1*time.Second))
		db := newCustHostTestDb([]*models.Mock{m1, m2, m3, m4}, nil)

		liveOrders := []struct {
			orderNo string
			want    string
		}{
			{"ORD-" + today + "-1001", `{"receipt":5001}`},
			{"ORD-" + today + "-1002", `{"receipt":5002}`},
			{"ORD-" + today + "-1003", `{"receipt":5003}`},
			{"ORD-" + today + "-1004", `{"receipt":5004}`},
		}
		for i, step := range liveOrders {
			s, ok := runOrdBatchMatch(t, h, db, "/sms", `{"order_no":"`+step.orderNo+`"}`)
			if !ok || s == nil || s.Spec.HTTPResp.Body != step.want {
				got := "<nil>"
				if s != nil {
					got = s.Name + ":" + s.Spec.HTTPResp.Body
				}
				t.Fatalf("call %d (%s): got (%v, %s), want %s", i+1, step.orderNo, ok, got, step.want)
			}
		}
	})

	// Two different statements per order (POST /orders then POST /order-lines):
	// recorded ORD-1 (6001, 6002), ORD-2 (6003, 6004); live N1 order, N1 line,
	// N2 order, N2 line must receive 6001, 6002, 6003, 6004 in recorded order.
	t.Run("two_statements_order_then_line_in_recorded_order", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m1 := mkOrdBatchMock("ord-1", 1, "/orders", `{"order_no":"`+recA+`"}`, `{"receipt":6001}`, nil, now.Add(-4*time.Second))
		m2 := mkOrdBatchMock("line-1", 2, "/order-lines", `{"order_no":"`+recA+`"}`, `{"receipt":6002}`, nil, now.Add(-3*time.Second))
		m3 := mkOrdBatchMock("ord-2", 3, "/orders", `{"order_no":"`+recB+`"}`, `{"receipt":6003}`, nil, now.Add(-2*time.Second))
		m4 := mkOrdBatchMock("line-2", 4, "/order-lines", `{"order_no":"`+recB+`"}`, `{"receipt":6004}`, nil, now.Add(-1*time.Second))
		db := newCustHostTestDb([]*models.Mock{m1, m2, m3, m4}, nil)

		steps := []struct {
			path    string
			orderNo string
			want    string
		}{
			{"/orders", liveA, `{"receipt":6001}`},
			{"/order-lines", liveA, `{"receipt":6002}`},
			{"/orders", liveB, `{"receipt":6003}`},
			{"/order-lines", liveB, `{"receipt":6004}`},
		}
		for i, st := range steps {
			s, ok := runOrdBatchMatch(t, h, db, st.path, `{"order_no":"`+st.orderNo+`"}`)
			if !ok || s == nil || s.Spec.HTTPResp.Body != st.want {
				got := "<nil>"
				if s != nil {
					got = s.Name + ":" + s.Spec.HTTPResp.Body
				}
				t.Fatalf("step %d (%s %s): got (%v, %s), want %s", i+1, st.path, st.orderNo, ok, got, st.want)
			}
		}
	})

	// Exact same suffix number across a moved calendar date (dist == 0) still
	// beats a candidate with a different suffix number (dist > 0).
	t.Run("moved_date_exact_same_number_dist_zero_still_preferred", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		recDay := now.Add(-48 * time.Hour)
		recDateStr := recDay.Format("20060102")
		m1 := mkOrdBatchMock("job-1", 1, "/jobs", `{"job_id":"job-`+recDateStr+`-0001"}`, `{"receipt":7001}`, nil, recDay)
		m2 := mkOrdBatchMock("job-2", 2, "/jobs", `{"job_id":"job-`+recDateStr+`-0002"}`, `{"receipt":7002}`, nil, recDay.Add(time.Second))
		db := newCustHostTestDb([]*models.Mock{m1, m2}, nil)

		s, ok := runOrdBatchMatch(t, h, db, "/jobs", `{"job_id":"job-`+today+`-0002"}`)
		if !ok || s == nil || s.Spec.HTTPResp.Body != `{"receipt":7002}` {
			got := "<nil>"
			if s != nil {
				got = s.Name + ":" + s.Spec.HTTPResp.Body
			}
			t.Fatalf("moved date dist==0 (job-%s-0002): got (%v, %s), want 7002", today, ok, got)
		}
	})

	// Open-test repeated newly-minted order number: writes the same order
	// number twice (no earlier test recorded it) -> both writes served in order.
	t.Run("ordtwice_same_new_order_written_twice_in_open_test", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		m1 := mkOrdBatchMock("ot-1", 1, "/orders", `{"order_no":"`+recA+`","step":"create"}`, `{"receipt":8001}`, nil, now.Add(-2*time.Second))
		m2 := mkOrdBatchMock("ot-2", 2, "/orders", `{"order_no":"`+recA+`","step":"confirm"}`, `{"receipt":8002}`, nil, now.Add(-1*time.Second))
		db := newCustHostTestDb([]*models.Mock{m1, m2}, nil)

		s1, ok1 := runOrdBatchMatch(t, h, db, "/orders", `{"order_no":"`+liveA+`","step":"create"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8001}` {
			t.Fatalf("ordtwice call 1: got (%v, %v), want 8001", ok1, s1)
		}
		s2, ok2 := runOrdBatchMatch(t, h, db, "/orders", `{"order_no":"`+liveA+`","step":"confirm"}`)
		if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":8002}` {
			t.Fatalf("ordtwice call 2: got (%v, %v), want 8002", ok2, s2)
		}
	})
}
