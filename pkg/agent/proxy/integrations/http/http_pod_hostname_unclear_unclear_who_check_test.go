package http

import (
	"context"
	nethttp "net/http"
	"net/url"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestHTTP_CustPod2_UnmarkedUnclearAsksRule5WithoutFieldNameList(t *testing.T) {
	t.Run("custpod2_test13_body_customer_cust_m7r2d_refused_own_a_and_b_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("cp2-a1", 1, `{"customer":"cust-xk4f7"}`, `{"receipt":8101}`, nil)
		mA2 := mkCustHostPostMock("cp2-a2", 2, `{"customer":"cust-xk4f7"}`, `{"receipt":8102}`, nil)
		mB1 := mkCustHostPostMock("cp2-b1", 3, `{"customer":"cust-zz2b9"}`, `{"receipt":8103}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"customer":"cust-m7r2d"}`); okC || sC != nil {
			t.Fatalf("custpod2 test13 stranger cust-m7r2d: got (%v, %v), want refused (false, nil)", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused stranger cust-m7r2d must use up nothing, used=%v", db.used)
		}

		s1, ok1 := runCustHostMatch(t, h, db, `{"customer":"cust-xk4f7"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8101}` {
			t.Fatalf("call 1 (cust-xk4f7): got (%v, %v), want 8101", ok1, s1)
		}
		s2, ok2 := runCustHostMatch(t, h, db, `{"customer":"cust-xk4f7"}`)
		if !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":8102}` {
			t.Fatalf("call 2 (cust-xk4f7): got (%v, %v), want 8102", ok2, s2)
		}
		s3, ok3 := runCustHostMatch(t, h, db, `{"customer":"cust-zz2b9"}`)
		if !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"receipt":8103}` {
			t.Fatalf("call 3 (cust-zz2b9): got (%v, %v), want 8103", ok3, s3)
		}
	})

	t.Run("custpod2_test13_with_learned_reqid_mark_and_learned_customer_mark", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		reqNoise := map[string][]string{"body.request_id": nil, "body.customer": nil}
		mA1 := mkCustHostPostMock("cp2m-a1", 1, `{"customer":"cust-xk4f7","request_id":"11111111-1111-4111-8111-111111111111"}`, `{"receipt":8201}`, reqNoise)
		mA2 := mkCustHostPostMock("cp2m-a2", 2, `{"customer":"cust-xk4f7","request_id":"22222222-2222-4222-8222-222222222222"}`, `{"receipt":8202}`, reqNoise)
		mB1 := mkCustHostPostMock("cp2m-b1", 3, `{"customer":"cust-zz2b9","request_id":"33333333-3333-4333-8333-333333333333"}`, `{"receipt":8203}`, reqNoise)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"customer":"cust-m7r2d","request_id":"44444444-4444-4444-8444-444444444444"}`); okC || sC != nil {
			t.Fatalf("custpod2+marks stranger cust-m7r2d: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused stranger must use up nothing, used=%v", db.used)
		}
		s1, ok1 := runCustHostMatch(t, h, db, `{"customer":"cust-xk4f7","request_id":"55555555-5555-4555-8555-555555555555"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8201}` {
			t.Fatalf("custpod2+marks A1: got (%v, %v), want 8201", ok1, s1)
		}
	})

	t.Run("custpod1_all_digit_body_customer_cust_99999_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("cp1-a1", 1, `{"customer":"cust-24567"}`, `{"receipt":8301}`, nil)
		mA2 := mkCustHostPostMock("cp1-a2", 2, `{"customer":"cust-24567"}`, `{"receipt":8302}`, nil)
		mB1 := mkCustHostPostMock("cp1-b1", 3, `{"customer":"cust-88888"}`, `{"receipt":8303}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"customer":"cust-99999"}`); okC || sC != nil {
			t.Fatalf("custpod1 stranger cust-99999: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused cust-99999 must use up nothing, used=%v", db.used)
		}
	})

	t.Run("date_plus_running_number_cust_20261230_00017_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("dt-a1", 1, `{"customer":"cust-20261230-00017"}`, `{"receipt":8351}`, nil)
		mA2 := mkCustHostPostMock("dt-a2", 2, `{"customer":"cust-20261230-00017"}`, `{"receipt":8352}`, nil)
		mB1 := mkCustHostPostMock("dt-b1", 3, `{"customer":"cust-20261230-00018"}`, `{"receipt":8353}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"customer":"cust-20261230-00019"}`); okC || sC != nil {
			t.Fatalf("date+running-num stranger cust-20261230-00019: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused cust-20261230-00019 must use up nothing, used=%v", db.used)
		}
		s1, ok1 := runCustHostMatch(t, h, db, `{"customer":"cust-20261230-00017"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8351}` {
			t.Fatalf("own cust-20261230-00017: got (%v, %v), want 8351", ok1, s1)
		}
	})

	t.Run("plain_cust_a_b_c_refused_and_app_made_uuid_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("abc-a1", 1, `{"customer":"cust-a","request_id":"11111111-1111-4111-8111-111111111111"}`, `{"receipt":8371}`, nil)
		mA2 := mkCustHostPostMock("abc-a2", 2, `{"customer":"cust-a","request_id":"22222222-2222-4222-8222-222222222222"}`, `{"receipt":8372}`, nil)
		mB1 := mkCustHostPostMock("abc-b1", 3, `{"customer":"cust-b","request_id":"33333333-3333-4333-8333-333333333333"}`, `{"receipt":8373}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"customer":"cust-c","request_id":"44444444-4444-4444-8444-444444444444"}`); okC || sC != nil {
			t.Fatalf("plain stranger cust-c: got (%v, %v), want refused", okC, sC)
		}
		if len(db.used) != 0 {
			t.Fatalf("refused cust-c must use up nothing, used=%v", db.used)
		}
		s1, ok1 := runCustHostMatch(t, h, db, `{"customer":"cust-a","request_id":"55555555-5555-4555-8555-555555555555"}`)
		if !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8371}` {
			t.Fatalf("own cust-a with fresh app-made UUID: got (%v, %v), want 8371", ok1, s1)
		}
	})

	t.Run("arbitrary_field_name_repeating_customer_codes_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		mA1 := mkCustHostPostMock("acct-a1", 1, `{"account":"acct-xk4f7"}`, `{"receipt":8401}`, nil)
		mA2 := mkCustHostPostMock("acct-a2", 2, `{"account":"acct-xk4f7"}`, `{"receipt":8402}`, nil)
		mB1 := mkCustHostPostMock("acct-b1", 3, `{"account":"acct-zz2b9"}`, `{"receipt":8403}`, nil)
		db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

		if sC, okC := runCustHostMatch(t, h, db, `{"account":"acct-m7r2d"}`); okC || sC != nil {
			t.Fatalf("body.account stranger acct-m7r2d: got (%v, %v), want refused", okC, sC)
		}
	})

	t.Run("controls_single_value_all_distinct_and_masked_place_stay_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}

		// Single value across all recordings + new value live -> answered via Rule 5 (distinct == 1).
		mOne1 := mkCustHostPostMock("ctrl-one-1", 1, `{"tag":"rel-xk4f7"}`, `{"receipt":8501}`, nil)
		mOne2 := mkCustHostPostMock("ctrl-one-2", 2, `{"tag":"rel-xk4f7"}`, `{"receipt":8502}`, nil)
		dbOne := newCustHostTestDb([]*models.Mock{mOne1, mOne2}, nil)
		if s1, ok1 := runCustHostMatch(t, h, dbOne, `{"tag":"rel-m7r2d"}`); !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8501}` {
			t.Fatalf("single value in set + new live value: got (%v, %v), want 8501", ok1, s1)
		}

		// Every recording distinct + new value live -> answered via Rule 5 (repeats == 0).
		mU1 := mkCustHostPostMock("ctrl-u1", 1, `{"tag":"tok-xk4f7"}`, `{"receipt":8511}`, nil)
		mU2 := mkCustHostPostMock("ctrl-u2", 2, `{"tag":"tok-zz2b9"}`, `{"receipt":8512}`, nil)
		mU3 := mkCustHostPostMock("ctrl-u3", 3, `{"tag":"tok-p3n8q"}`, `{"receipt":8513}`, nil)
		dbU := newCustHostTestDb([]*models.Mock{mU1, mU2, mU3}, nil)
		if sU, okU := runCustHostMatch(t, h, dbU, `{"tag":"tok-m7r2d"}`); !okU || sU == nil || sU.Spec.HTTPResp.Body != `{"receipt":8511}` {
			t.Fatalf("all-distinct values + new live value: got (%v, %v), want 8511", okU, sU)
		}

		// Masked PII place repeating in body.email -> stays answered (never refused by Rule 5).
		mM1 := mkCustHostPostMock("ctrl-m1", 1, `{"email":"masked.a@example.com"}`, `{"receipt":8521}`, nil)
		mM1.Spec.Metadata[piiMetadataKey] = "v1:test"
		mM1.Spec.Metadata[piiFieldsMetadataKey] = "email: body.email"
		mM1.Noise = []string{`^masked\.a@example\.com$`}
		mM2 := mkCustHostPostMock("ctrl-m2", 2, `{"email":"masked.a@example.com"}`, `{"receipt":8522}`, nil)
		mM2.Spec.Metadata[piiMetadataKey] = "v1:test"
		mM2.Spec.Metadata[piiFieldsMetadataKey] = "email: body.email"
		mM2.Noise = []string{`^masked\.a@example\.com$`}
		mM3 := mkCustHostPostMock("ctrl-m3", 3, `{"email":"masked.b@example.com"}`, `{"receipt":8523}`, nil)
		mM3.Spec.Metadata[piiMetadataKey] = "v1:test"
		mM3.Spec.Metadata[piiFieldsMetadataKey] = "email: body.email"
		mM3.Noise = []string{`^masked\.b@example\.com$`}
		dbM := newCustHostTestDb([]*models.Mock{mM1, mM2, mM3}, nil)
		if sM, okM := runCustHostMatch(t, h, dbM, `{"email":"live.new@example.com"}`); !okM || sM == nil || sM.Spec.HTTPResp.Body != `{"receipt":8521}` {
			t.Fatalf("masked PII email place: got (%v, %v), want 8521", okM, sM)
		}
	})

	t.Run("ord_date_nnnn_all_distinct_same_day_and_next_day_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Same day: every recording carries a distinct ORD-DATE-NNNN -> live new one answered.
		mS1 := mkCustHostPostMock("ord-s1", 1, `{"order_no":"ORD-20261230-0001"}`, `{"receipt":8601}`, nil)
		mS2 := mkCustHostPostMock("ord-s2", 2, `{"order_no":"ORD-20261230-0002"}`, `{"receipt":8602}`, nil)
		mS3 := mkCustHostPostMock("ord-s3", 3, `{"order_no":"ORD-20261230-0003"}`, `{"receipt":8603}`, nil)
		dbSame := newCustHostTestDb([]*models.Mock{mS1, mS2, mS3}, nil)
		if s1, ok1 := runCustHostMatch(t, h, dbSame, `{"order_no":"ORD-20261230-0004"}`); !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8601}` {
			t.Fatalf("ORD-DATE-NNNN same day must serve in recorded order: got (%v, %v), want 8601", ok1, s1)
		}

		// Next day: recorded yesterday, live today -> answered as baseline in recorded order.
		mN1 := mkCustHostPostMock("ord-n1", 1, `{"order_no":"ORD-20261229-0001"}`, `{"receipt":8611}`, nil)
		mN2 := mkCustHostPostMock("ord-n2", 2, `{"order_no":"ORD-20261229-0002"}`, `{"receipt":8612}`, nil)
		mN3 := mkCustHostPostMock("ord-n3", 3, `{"order_no":"ORD-20261229-0003"}`, `{"receipt":8613}`, nil)
		dbNext := newCustHostTestDb([]*models.Mock{mN1, mN2, mN3}, nil)
		if s2, ok2 := runCustHostMatch(t, h, dbNext, `{"order_no":"ORD-20261230-0001"}`); !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":8611}` {
			t.Fatalf("ORD-DATE-NNNN next day must serve in recorded order: got (%v, %v), want 8611", ok2, s2)
		}
	})

	t.Run("ordbatch_recorded_order_preserved_for_higher_live_numbers", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Recorded: two orders with two lines each (ORD-1, ORD-1, ORD-2, ORD-2).
		// Live sends higher running numbers (N1, N1, N2, N2) -> MUST serve answers 1, 2, 3, 4 in recorded order.
		m1 := mkCustHostPostMock("ob-1", 1, `{"order_no":"ORD-20261230-0001","line":1}`, `{"answer":1}`, nil)
		m2 := mkCustHostPostMock("ob-2", 2, `{"order_no":"ORD-20261230-0001","line":2}`, `{"answer":2}`, nil)
		m3 := mkCustHostPostMock("ob-3", 3, `{"order_no":"ORD-20261230-0002","line":1}`, `{"answer":3}`, nil)
		m4 := mkCustHostPostMock("ob-4", 4, `{"order_no":"ORD-20261230-0002","line":2}`, `{"answer":4}`, nil)
		// Same-shape lines (no differentiating line field): answers 1, 2, 3, 4 in recorded order.
		ms1 := mkCustHostPostMock("obs-1", 1, `{"order_no":"ORD-20261230-0001"}`, `{"answer":1}`, nil)
		ms2 := mkCustHostPostMock("obs-2", 2, `{"order_no":"ORD-20261230-0001"}`, `{"answer":2}`, nil)
		ms3 := mkCustHostPostMock("obs-3", 3, `{"order_no":"ORD-20261230-0002"}`, `{"answer":3}`, nil)
		ms4 := mkCustHostPostMock("obs-4", 4, `{"order_no":"ORD-20261230-0002"}`, `{"answer":4}`, nil)
		dbSameShape := newCustHostTestDb([]*models.Mock{ms1, ms2, ms3, ms4}, nil)
		for i, tc := range []struct {
			body string
			want string
		}{
			{`{"order_no":"ORD-20261230-0003"}`, `{"answer":1}`},
			{`{"order_no":"ORD-20261230-0003"}`, `{"answer":2}`},
			{`{"order_no":"ORD-20261230-0004"}`, `{"answer":3}`},
			{`{"order_no":"ORD-20261230-0004"}`, `{"answer":4}`},
		} {
			s, ok := runCustHostMatch(t, h, dbSameShape, tc.body)
			if !ok || s == nil || s.Spec.HTTPResp.Body != tc.want {
				t.Fatalf("ordbatch same-shape call %d: got (%v, %v), want %s", i+1, ok, s, tc.want)
			}
		}
		dbDiff := newCustHostTestDb([]*models.Mock{m1, m2, m3, m4}, nil)
		for i, tc := range []struct {
			body string
			want string
		}{
			{`{"order_no":"ORD-20261230-0003","line":1}`, `{"answer":1}`},
			{`{"order_no":"ORD-20261230-0003","line":2}`, `{"answer":2}`},
			{`{"order_no":"ORD-20261230-0004","line":1}`, `{"answer":3}`},
			{`{"order_no":"ORD-20261230-0004","line":2}`, `{"answer":4}`},
		} {
			s, ok := runCustHostMatch(t, h, dbDiff, tc.body)
			if !ok || s == nil || s.Spec.HTTPResp.Body != tc.want {
				t.Fatalf("ordbatch diff-line call %d: got (%v, %v), want %s", i+1, ok, s, tc.want)
			}
		}

		// Two distinct statements per order (create order, then add line) in recorded order.
		mkStmt := func(name string, seq int, path, body, resp string) *models.Mock {
			m := mkCustHostPostMock(name, seq, body, resp, nil)
			m.Spec.HTTPReq.URL = "http://127.0.0.1:8097" + path
			return m
		}
		d1 := mkStmt("st-1", 1, "/v1/orders", `{"order_no":"ORD-20261230-0001"}`, `{"answer":1}`)
		d2 := mkStmt("st-2", 2, "/v1/order-lines", `{"order_no":"ORD-20261230-0001"}`, `{"answer":2}`)
		d3 := mkStmt("st-3", 3, "/v1/orders", `{"order_no":"ORD-20261230-0002"}`, `{"answer":3}`)
		d4 := mkStmt("st-4", 4, "/v1/order-lines", `{"order_no":"ORD-20261230-0002"}`, `{"answer":4}`)
		dbStmt := newCustHostTestDb([]*models.Mock{d1, d2, d3, d4}, nil)
		runPostPath := func(path, body string) (*models.Mock, bool) {
			u, _ := url.Parse("http://127.0.0.1:8097" + path)
			r := &req{
				method: nethttp.MethodPost,
				url:    u,
				header: nethttp.Header{"Host": {"127.0.0.1:8097"}, "Content-Type": {"application/json"}},
				body:   []byte(body),
			}
			ok, stub, _, err := h.match(context.Background(), r, dbStmt, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("stmt POST %s error: %v", path, err)
			}
			return stub, ok
		}
		for i, tc := range []struct {
			path string
			body string
			want string
		}{
			{"/v1/orders", `{"order_no":"ORD-20261230-0003"}`, `{"answer":1}`},
			{"/v1/order-lines", `{"order_no":"ORD-20261230-0003"}`, `{"answer":2}`},
			{"/v1/orders", `{"order_no":"ORD-20261230-0004"}`, `{"answer":3}`},
			{"/v1/order-lines", `{"order_no":"ORD-20261230-0004"}`, `{"answer":4}`},
		} {
			s, ok := runPostPath(tc.path, tc.body)
			if !ok || s == nil || s.Spec.HTTPResp.Body != tc.want {
				t.Fatalf("ordbatch two-stmt call %d (%s): got (%v, %v), want %s", i+1, tc.path, ok, s, tc.want)
			}
		}
	})

	t.Run("single_value_node_in_set_live_other_host_answered", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Exactly one value across whole set -> live other container id answered via Rule 5.
		mP1 := mkCustHostPostMock("onenode-1", 1, `{"node":"web-rpl-ab12cd"}`, `{"receipt":8701}`, nil)
		mP2 := mkCustHostPostMock("onenode-2", 2, `{"node":"web-rpl-ab12cd"}`, `{"receipt":8702}`, nil)
		dbNode := newCustHostTestDb([]*models.Mock{mP1, mP2}, nil)
		if s1, ok1 := runCustHostMatch(t, h, dbNode, `{"node":"ci-7-xy98zw"}`); !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8701}` {
			t.Fatalf("single node -> other container id: got (%v, %v), want 8701", ok1, s1)
		}
	})

	t.Run("masked_and_marked_three_customer_forms_never_cross_serve", func(t *testing.T) {
		forms := []struct {
			name string
			a    string
			b    string
			c    string
		}{
			{name: "plain_words", a: "cust-a", b: "cust-b", c: "cust-c"},
			{name: "five_digit_codes", a: "cust-24567", b: "cust-88888", c: "cust-99999"},
			{name: "date_running_number", a: "cust-20261230-00017", b: "cust-20261230-00018", c: "cust-20261230-00019"},
		}
		for _, f := range forms {
			t.Run("masked_"+f.name, func(t *testing.T) {
				h := &HTTP{Logger: zap.NewNop()}
				mkMasked := func(name string, seq int, cust, email, resp string) *models.Mock {
					m := mkCustHostPostMock(name, seq, `{"customer":"`+cust+`","email":"`+email+`"}`, resp, nil)
					m.Spec.Metadata[piiMetadataKey] = "v1:test"
					m.Spec.Metadata[piiFieldsMetadataKey] = "email: body.email"
					m.Noise = []string{`^` + email + `$`}
					return m
				}
				mA1 := mkMasked("m3-a1", 1, f.a, "m1@example.com", `{"receipt":8801}`)
				mA2 := mkMasked("m3-a2", 2, f.a, "m2@example.com", `{"receipt":8802}`)
				mB1 := mkMasked("m3-b1", 3, f.b, "m3@example.com", `{"receipt":8803}`)
				db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

				if sC, okC := runCustHostMatch(t, h, db, `{"customer":"`+f.c+`","email":"live.c@example.com"}`); okC || sC != nil {
					t.Fatalf("masked %s stranger %s: got (%v, %v), want refused", f.name, f.c, okC, sC)
				}
				if len(db.used) != 0 {
					t.Fatalf("refused masked %s must use nothing, used=%v", f.c, db.used)
				}
				if s1, ok1 := runCustHostMatch(t, h, db, `{"customer":"`+f.a+`","email":"live.a1@example.com"}`); !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8801}` {
					t.Fatalf("masked %s A1: got (%v, %v), want 8801", f.name, ok1, s1)
				}
				if s2, ok2 := runCustHostMatch(t, h, db, `{"customer":"`+f.a+`","email":"live.a2@example.com"}`); !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"receipt":8802}` {
					t.Fatalf("masked %s A2: got (%v, %v), want 8802", f.name, ok2, s2)
				}
				if s3, ok3 := runCustHostMatch(t, h, db, `{"customer":"`+f.a+`","email":"live.a3@example.com"}`); ok3 || s3 != nil {
					t.Fatalf("masked %s 3rd A must not steal B: got (%v, %v), want refused", f.name, ok3, s3)
				}
				if sB, okB := runCustHostMatch(t, h, db, `{"customer":"`+f.b+`","email":"live.b1@example.com"}`); !okB || sB == nil || sB.Spec.HTTPResp.Body != `{"receipt":8803}` {
					t.Fatalf("masked %s B1: got (%v, %v), want 8803", f.name, okB, sB)
				}
			})

			t.Run("marked_"+f.name, func(t *testing.T) {
				h := &HTTP{Logger: zap.NewNop()}
				reqNoise := map[string][]string{"body.customer": nil, "body.request_id": nil}
				mA1 := mkCustHostPostMock("lm3-a1", 1, `{"customer":"`+f.a+`","request_id":"11111111-1111-4111-8111-111111111111"}`, `{"receipt":8851}`, reqNoise)
				mA2 := mkCustHostPostMock("lm3-a2", 2, `{"customer":"`+f.a+`","request_id":"22222222-2222-4222-8222-222222222222"}`, `{"receipt":8852}`, reqNoise)
				mB1 := mkCustHostPostMock("lm3-b1", 3, `{"customer":"`+f.b+`","request_id":"33333333-3333-4333-8333-333333333333"}`, `{"receipt":8853}`, reqNoise)
				db := newCustHostTestDbWithEarlier([]*models.Mock{mA1, mA2, mB1})

				if sC, okC := runCustHostMatch(t, h, db, `{"customer":"`+f.c+`","request_id":"44444444-4444-4444-8444-444444444444"}`); okC || sC != nil {
					t.Fatalf("marked %s stranger %s: got (%v, %v), want refused", f.name, f.c, okC, sC)
				}
				if len(db.used) != 0 {
					t.Fatalf("refused marked %s must use nothing, used=%v", f.c, db.used)
				}
				if s1, ok1 := runCustHostMatch(t, h, db, `{"customer":"`+f.a+`","request_id":"55555555-5555-4555-8555-555555555555"}`); !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"receipt":8851}` {
					t.Fatalf("marked %s A1: got (%v, %v), want 8851", f.name, ok1, s1)
				}
			})
		}
	})

	t.Run("own_recording_random_session_id_never_refused_by_repeat_stat", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// Test 1 has 1 write with random v4 UUID sessionId S1; Test 2 has 2 writes with S2 (repeats).
		// Live sends brand-new random v4 UUID sessionIds in both -> own unused recordings served in order.
		mT1 := mkCustHostPostMock("sess-t1-1", 1, `{"key":"session::1001","sessionId":"550e8400-e29b-41d4-a716-446655440000"}`, `{"ok":"t1-1"}`, nil)
		mT2a := mkCustHostPostMock("sess-t2-1", 2, `{"key":"session::1002","sessionId":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`, `{"ok":"t2-1"}`, nil)
		mT2b := mkCustHostPostMock("sess-t2-2", 3, `{"key":"session::1002","sessionId":"7c9e6679-7425-40de-944b-e07fc1f90ae7"}`, `{"ok":"t2-2"}`, nil)
		db := newCustHostTestDb([]*models.Mock{mT1, mT2a, mT2b}, nil)

		if s1, ok1 := runCustHostMatch(t, h, db, `{"key":"session::1001","sessionId":"9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"}`); !ok1 || s1 == nil || s1.Spec.HTTPResp.Body != `{"ok":"t1-1"}` {
			t.Fatalf("own single write with new UUID sessionId: got (%v, %v), want t1-1", ok1, s1)
		}
		if s2, ok2 := runCustHostMatch(t, h, db, `{"key":"session::1002","sessionId":"3f2504e0-4f89-41d3-9a0c-0305e82c3301"}`); !ok2 || s2 == nil || s2.Spec.HTTPResp.Body != `{"ok":"t2-1"}` {
			t.Fatalf("own write 1/2 with new UUID sessionId: got (%v, %v), want t2-1", ok2, s2)
		}
		if s3, ok3 := runCustHostMatch(t, h, db, `{"key":"session::1002","sessionId":"d8a9c4b1-6e2f-4c7a-9b3d-1e5f7a8c2d4e"}`); !ok3 || s3 == nil || s3.Spec.HTTPResp.Body != `{"ok":"t2-2"}` {
			t.Fatalf("own write 2/2 with new UUID sessionId: got (%v, %v), want t2-2", ok3, s3)
		}
	})

	t.Run("json_array_leaf_and_url_path_segment_repeating_customer_codes_refused", func(t *testing.T) {
		h := &HTTP{Logger: zap.NewNop()}
		// JSON array leaf: body.items[0].customer must normalize to body.items[].customer for Rule 5.
		mArr1 := mkCustHostPostMock("arr-a1", 1, `{"items":[{"customer":"cust-24567"}]}`, `{"receipt":8901}`, nil)
		mArr2 := mkCustHostPostMock("arr-a2", 2, `{"items":[{"customer":"cust-24567"}]}`, `{"receipt":8902}`, nil)
		mArr3 := mkCustHostPostMock("arr-b1", 3, `{"items":[{"customer":"cust-88888"}]}`, `{"receipt":8903}`, nil)
		dbArr := newCustHostTestDbWithEarlier([]*models.Mock{mArr1, mArr2, mArr3})
		if sC, okC := runCustHostMatch(t, h, dbArr, `{"items":[{"customer":"cust-99999"}]}`); okC || sC != nil {
			t.Fatalf("JSON array leaf stranger cust-99999: got (%v, %v), want refused", okC, sC)
		}
		if len(dbArr.used) != 0 {
			t.Fatalf("refused JSON array stranger must use nothing, used=%v", dbArr.used)
		}
		if sA, okA := runCustHostMatch(t, h, dbArr, `{"items":[{"customer":"cust-24567"}]}`); !okA || sA == nil || sA.Spec.HTTPResp.Body != `{"receipt":8901}` {
			t.Fatalf("JSON array leaf own cust-24567: got (%v, %v), want 8901", okA, sA)
		}

		// URL path segment: /customers/cust-24567 must look up path.1 (not body.path) for Rule 5.
		mkPathGet := func(name string, seq int, cust, resp string) *models.Mock {
			m := mkCustHostPostMock(name, seq, "", resp, nil)
			m.Spec.HTTPReq.Method = models.Method(nethttp.MethodGet)
			m.Spec.HTTPReq.URL = "http://127.0.0.1:8097/customers/" + cust
			m.Spec.HTTPReq.Header = map[string]string{"Host": "127.0.0.1:8097"}
			m.Spec.Metadata["operation"] = nethttp.MethodGet
			return m
		}
		mP1 := mkPathGet("path-a1", 1, "cust-24567", `{"receipt":8911}`)
		mP2 := mkPathGet("path-a2", 2, "cust-24567", `{"receipt":8912}`)
		mP3 := mkPathGet("path-b1", 3, "cust-88888", `{"receipt":8913}`)
		dbPath := newCustHostTestDbWithEarlier([]*models.Mock{mP1, mP2, mP3})
		runGet := func(cust string) (*models.Mock, bool) {
			u, _ := url.Parse("http://127.0.0.1:8097/customers/" + cust)
			r := &req{
				method: nethttp.MethodGet,
				url:    u,
				header: nethttp.Header{"Host": {"127.0.0.1:8097"}},
			}
			ok, stub, _, err := h.match(context.Background(), r, dbPath, nil, nil, nil, false, false, false, false, false)
			if err != nil {
				t.Fatalf("path GET %s error: %v", cust, err)
			}
			return stub, ok
		}
		if sC, okC := runGet("cust-99999"); okC || sC != nil {
			t.Fatalf("URL path segment stranger cust-99999: got (%v, %v), want refused", okC, sC)
		}
		if len(dbPath.used) != 0 {
			t.Fatalf("refused URL path stranger must use nothing, used=%v", dbPath.used)
		}
		if sA, okA := runGet("cust-24567"); !okA || sA == nil || sA.Spec.HTTPResp.Body != `{"receipt":8911}` {
			t.Fatalf("URL path segment own cust-24567: got (%v, %v), want 8911", okA, sA)
		}
	})

	t.Run("shared_pod_rule_rejects_customer_and_date_codes", func(t *testing.T) {
		if !httpValueHasSharedStructuredIDOrInternalHost("api-7c8d9f4b2b-x7k9p") {
			t.Fatalf("shared pod rule must accept Kubernetes Deployment pod name")
		}
		if !httpValueHasSharedStructuredIDOrInternalHost("host1-550e8400-e29b-41d4-a716-446655440000") {
			t.Fatalf("shared pod rule must accept host-UUID value")
		}
		for _, nonPod := range []string{
			"inv-20261230-00017",
			"cust-20261230-00017",
			"cust-xk4f7",
			"cust-24567",
			"api-x7k9p",
		} {
			if httpValueHasSharedStructuredIDOrInternalHost(nonPod) {
				t.Fatalf("httpValueHasSharedStructuredIDOrInternalHost(%q) = true, want false", nonPod)
			}
		}
		if httpValuesMatchAfterStrippingSharedIDs("tenant-acme-7c8d9f4b2b-x7k9p", "tenant-globex-9d4f2b5c6h-m4n2q") {
			t.Fatalf("different tenant pod prefixes must not match")
		}
		if !httpValuesMatchAfterStrippingSharedIDs("api-7c8d9f4b2b-x7k9p", "api-9d4f2b5c6h-m4n2q") {
			t.Fatalf("same deployment pod prefixes must match")
		}
	})
}
