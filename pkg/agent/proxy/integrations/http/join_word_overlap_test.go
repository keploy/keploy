package http

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
)

func makeJoinQueryMock(name, note, respBody string, at time.Time) *models.Mock {
	m := httpMock(name, "GET", "http://api.example/join_g?note="+note)
	m.Spec.ReqTimestampMock = at
	m.Spec.ResTimestampMock = at.Add(5 * time.Millisecond)
	m.Spec.HTTPReq.Header = map[string]string{"Host": "api.example"}
	m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: respBody}
	m.Spec.ReqBodyNoise = map[string][]string{"url.query.note": {}}
	return m
}

func makeJoinBodyMock(name, note, respBody string, at time.Time) *models.Mock {
	m := httpMock(name, "POST", "http://api.example/join_w")
	m.Spec.ReqTimestampMock = at
	m.Spec.ResTimestampMock = at.Add(5 * time.Millisecond)
	m.Spec.HTTPReq.Header = map[string]string{
		"Host":         "api.example",
		"Content-Type": "application/json",
	}
	m.Spec.HTTPReq.Body = fmt.Sprintf(`{"note":%q}`, note)
	m.Spec.HTTPResp = &models.HTTPResp{StatusCode: 200, Body: respBody}
	m.Spec.ReqBodyNoise = map[string][]string{"body.note": {}}
	return m
}

func runJoinPairMatch(t *testing.T, proven string, mocks []*models.Mock, calls []*req) []string {
	t.Helper()
	t.Setenv("KEPLOY_PROVEN", proven)
	db := &mockMemDb{
		mocks:                  mocks,
		updateUnFilteredReturn: true,
	}
	h := newHTTP()
	got := make([]string, 0, len(calls))
	for i, in := range calls {
		ok, stub, diag, err := h.match(context.Background(), in, db, models.ProvenFlakyHeaderNoise(), nil, nil, true, false, false, true, true)
		if err != nil {
			t.Fatalf("call %d match error: %v", i, err)
		}
		if !ok || stub == nil {
			t.Fatalf("call %d refused (differs=%v)", i, differs(diag))
		}
		got = append(got, stub.Name)
	}
	return got
}

func TestJoinedWordOverlapQueryAndBodySwap(t *testing.T) {
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, proven := range []string{"0", "1"} {
		t.Run("proven="+proven+"/join_g_swap_and_swapword", func(t *testing.T) {
			cases := []struct {
				name  string
				rec1  string
				rec2  string
				live1 string
				live2 string
			}{
				{
					name:  "swap_tail_number",
					rec1:  "invoice_alice_morning_4711",
					rec2:  "invoice_bob_evening_8821",
					live1: "invoice_bob_evening_9999",
					live2: "invoice_alice_morning_9999",
				},
				{
					name:  "swapword_middle_word",
					rec1:  "invoice_alice_morning_4711",
					rec2:  "invoice_bob_evening_8821",
					live1: "invoice_bob_afternoon_8821",
					live2: "invoice_alice_afternoon_4711",
				},
				{
					name:  "hyphen_swap_tail_number",
					rec1:  "invoice-alice-morning-4711",
					rec2:  "invoice-bob-evening-8821",
					live1: "invoice-bob-evening-9999",
					live2: "invoice-alice-morning-9999",
				},
				{
					name:  "short_customer_hyphen_orders_alice_bob",
					rec1:  "orders-alice-2025",
					rec2:  "orders-bob-2025",
					live1: "orders-bob-2026",
					live2: "orders-alice-2026",
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					mocks := []*models.Mock{
						makeJoinQueryMock("mock-alice", tc.rec1, `{"who":"alice"}`, base),
						makeJoinQueryMock("mock-bob", tc.rec2, `{"who":"bob"}`, base.Add(time.Second)),
					}
					c1 := sent("/join_g?note="+tc.live1, nil, "")
					c1.method = "GET"
					c2 := sent("/join_g?note="+tc.live2, nil, "")
					c2.method = "GET"
					got := runJoinPairMatch(t, proven, mocks, []*req{c1, c2})
					if got[0] != "mock-bob" || got[1] != "mock-alice" {
						t.Fatalf("got %v, want [mock-bob mock-alice]", got)
					}
				})
			}
		})

		t.Run("proven="+proven+"/join_w_swap_and_swapword", func(t *testing.T) {
			cases := []struct {
				name  string
				rec1  string
				rec2  string
				live1 string
				live2 string
			}{
				{
					name:  "swap_tail_number",
					rec1:  "invoice_alice_morning_4711",
					rec2:  "invoice_bob_evening_8821",
					live1: "invoice_bob_evening_9999",
					live2: "invoice_alice_morning_9999",
				},
				{
					name:  "swapword_middle_word",
					rec1:  "invoice_alice_morning_4711",
					rec2:  "invoice_bob_evening_8821",
					live1: "invoice_bob_afternoon_8821",
					live2: "invoice_alice_afternoon_4711",
				},
				{
					name:  "hyphen_swap_tail_number",
					rec1:  "invoice-alice-morning-4711",
					rec2:  "invoice-bob-evening-8821",
					live1: "invoice-bob-evening-9999",
					live2: "invoice-alice-morning-9999",
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					mocks := []*models.Mock{
						makeJoinBodyMock("mock-alice", tc.rec1, `{"who":"alice"}`, base),
						makeJoinBodyMock("mock-bob", tc.rec2, `{"who":"bob"}`, base.Add(time.Second)),
					}
					c1 := sent("/join_w", map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"note":%q}`, tc.live1))
					c2 := sent("/join_w", map[string]string{"Content-Type": "application/json"}, fmt.Sprintf(`{"note":%q}`, tc.live2))
					got := runJoinPairMatch(t, proven, mocks, []*req{c1, c2})
					if got[0] != "mock-bob" || got[1] != "mock-alice" {
						t.Fatalf("got %v, want [mock-bob mock-alice]", got)
					}
				})
			}
		})

		t.Run("proven="+proven+"/large_pool_over_16_mocks_does_not_early_stop", func(t *testing.T) {
			bodyMocks := make([]*models.Mock, 0, 20)
			queryMocks := make([]*models.Mock, 0, 20)
			for i := 0; i < 19; i++ {
				note := fmt.Sprintf("invoice_alpha%d_morning_%d", i, 1000+i)
				bodyMocks = append(bodyMocks, makeJoinBodyMock(fmt.Sprintf("mock-body-%d", i), note, `{"who":"other"}`, base.Add(time.Duration(i)*time.Second)))
				queryMocks = append(queryMocks, makeJoinQueryMock(fmt.Sprintf("mock-query-%d", i), note, `{"who":"other"}`, base.Add(time.Duration(i)*time.Second)))
			}
			bodyMocks = append(bodyMocks, makeJoinBodyMock("mock-body-bob", "invoice_bob_evening_8821", `{"who":"bob"}`, base.Add(20*time.Second)))
			queryMocks = append(queryMocks, makeJoinQueryMock("mock-query-bob", "invoice_bob_evening_8821", `{"who":"bob"}`, base.Add(20*time.Second)))

			bodyCall := sent("/join_w", map[string]string{"Content-Type": "application/json"}, `{"note":"invoice_bob_evening_9999"}`)
			gotBody := runJoinPairMatch(t, proven, bodyMocks, []*req{bodyCall})
			if gotBody[0] != "mock-body-bob" {
				t.Fatalf("20-mock body pool early-stopped on %s, want mock-body-bob", gotBody[0])
			}

			queryCall := sent("/join_g?note=invoice_bob_evening_9999", nil, "")
			queryCall.method = "GET"
			gotQuery := runJoinPairMatch(t, proven, queryMocks, []*req{queryCall})
			if gotQuery[0] != "mock-query-bob" {
				t.Fatalf("20-mock query pool early-stopped on %s, want mock-query-bob", gotQuery[0])
			}
		})
	}

	t.Run("ids_clocks_and_prefixed_tokens_never_split_for_overlap", func(t *testing.T) {
		noSplitPairs := []struct {
			name string
			rec  string
			live string
		}{
			{
				name: "uuid_shared_prefix",
				rec:  "550e8400-e29b-41d4-a716-446655440000",
				live: "550e8400-e29b-41d4-a716-999999999999",
			},
			{
				name: "iso_date_shared_year_month",
				rec:  "2026-12-26",
				live: "2026-12-01",
			},
			{
				name: "rfc3339_shared_date_prefix",
				rec:  "2026-12-26T10:00:00Z",
				live: "2026-12-26T11:30:00Z",
			},
			{
				name: "year_month_shared_year",
				rec:  "2026-12",
				live: "2026-11",
			},
			{
				name: "prefixed_numeric_id",
				rec:  "ord-12345",
				live: "ord-67890",
			},
			{
				name: "prefixed_hex_id",
				rec:  "req_9f8e7d6c5b4a",
				live: "req_1a2b3c4d5e6f",
			},
		}
		for _, tc := range noSplitPairs {
			if got := wordOverlapScore(tc.rec, tc.live); got != 0 {
				t.Errorf("%s: wordOverlapScore(%q, %q) = %d, want 0", tc.name, tc.rec, tc.live, got)
			}
		}
	})

	t.Run("outside_test_keeps_recorded_order_even_for_joined_words", func(t *testing.T) {
		mAlice := makeJoinBodyMock("mock-alice", "invoice_alice_morning_4711", `{"who":"alice"}`, base)
		mBob := makeJoinBodyMock("mock-bob", "invoice_bob_evening_8821", `{"who":"bob"}`, base.Add(time.Second))
		input := sent("/join_w", map[string]string{"Content-Type": "application/json"}, `{"note":"invoice_bob_evening_9999"}`)
		live := destination{host: "api.example:80"}
		outCtx := withOutsideTest(context.Background(), true)
		got := preferHigherTextOverlapInTopTier(outCtx, nil, input, live, []*models.Mock{mAlice, mBob}, nil, strictNoise{})
		if len(got) != 2 || got[0] != mAlice || got[1] != mBob {
			t.Fatalf("outside test reordered joined-word mocks: got %v, want [mock-alice mock-bob]", got)
		}
	})
}
