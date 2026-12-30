package integrations

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

func TestSelectByLearnedMarkPrecedence_TableAllModesAndPositions(t *testing.T) {
	type recSpec struct {
		name      string
		cust      string
		markCust  bool
		markLast4 bool
	}

	makeRec := func(spec recSpec) *models.Mock {
		var noise map[string][]string
		if spec.markCust || spec.markLast4 {
			noise = make(map[string][]string, 2)
			if spec.markCust {
				noise["body.customer"] = nil
			}
			if spec.markLast4 {
				noise["body.last4"] = nil
			}
		}
		return &models.Mock{
			Name: spec.name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"customer": spec.cust,
					"last4":    "4539",
				},
				ReqBodyNoise: noise,
			},
		}
	}

	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.last4", Value: m.Spec.Metadata["last4"]},
		}
	}

	type position struct {
		name  string
		order [3]string // customer per recorded slot
	}
	positions := []position{
		{"B_first", [3]string{"cust-b", "cust-a", "cust-a"}},
		{"B_middle", [3]string{"cust-a", "cust-b", "cust-a"}},
		{"B_last", [3]string{"cust-a", "cust-a", "cust-b"}},
	}

	// Mark configurations: mark on none, A1 only, B only, A1+B, or all three.
	type markConfig struct {
		name           string
		markCustForIdx func(cust string, aOrdinal int) bool
		markLast4      func(cust string, aOrdinal int) bool
	}
	markConfigs := []markConfig{
		{
			name:           "mark_none",
			markCustForIdx: func(_ string, _ int) bool { return false },
			markLast4:      func(_ string, _ int) bool { return false },
		},
		{
			name:           "mark_one_A_customer",
			markCustForIdx: func(c string, aOrd int) bool { return c == "cust-a" && aOrd == 0 },
			markLast4:      func(c string, aOrd int) bool { return c == "cust-b" || aOrd == 0 },
		},
		{
			name:           "mark_B_customer_and_last4",
			markCustForIdx: func(c string, _ int) bool { return c == "cust-b" },
			markLast4:      func(c string, _ int) bool { return c == "cust-b" },
		},
		{
			name:           "mark_two_A1_and_B",
			markCustForIdx: func(c string, aOrd int) bool { return c == "cust-b" || aOrd == 0 },
			markLast4:      func(c string, aOrd int) bool { return c == "cust-b" || aOrd == 0 },
		},
		{
			name:           "mark_all",
			markCustForIdx: func(_ string, _ int) bool { return true },
			markLast4:      func(_ string, _ int) bool { return true },
		},
		{
			name:           "mark_masked_last4_uneven_only",
			markCustForIdx: func(_ string, _ int) bool { return false },
			markLast4:      func(c string, aOrd int) bool { return c == "cust-b" || aOrd == 0 },
		},
	}

	// All 6 arrival orders of (A1, A2, B).
	sixOrders := [][3]string{
		{"cust-a", "cust-a", "cust-b"},
		{"cust-a", "cust-b", "cust-a"},
		{"cust-b", "cust-a", "cust-a"},
		{"cust-a", "cust-a", "cust-b"},
		{"cust-b", "cust-a", "cust-a"},
		{"cust-a", "cust-b", "cust-a"},
	}

	for _, masked := range []bool{false, true} {
		var fakes *mocknoise.DeliveredFakes
		liveLast4 := "4539"
		if masked {
			fakes = mocknoise.NewDeliveredFakes()
			fakes.AddLiteral("+919202260202")
			liveLast4 = "0202"
		}
		for _, pos := range positions {
			for _, mc := range markConfigs {
				for ordIdx, arrival := range sixOrders {
					tcName := fmt.Sprintf("masked=%v/%s/%s/ord%d", masked, pos.name, mc.name, ordIdx)
					t.Run(tcName, func(t *testing.T) {
						var all []*models.Mock
						aOrd := 0
						ownerOf := make(map[string]string, 3)
						for i, cust := range pos.order {
							ord := -1
							if cust == "cust-a" {
								ord = aOrd
								aOrd++
							}
							nm := fmt.Sprintf("rec-%d-%s", i, cust)
							m := makeRec(recSpec{
								name:      nm,
								cust:      cust,
								markCust:  mc.markCustForIdx(cust, ord),
								markLast4: mc.markLast4(cust, ord),
							})
							all = append(all, m)
							ownerOf[nm] = cust
						}
						unused := append([]*models.Mock(nil), all...)
						removeUnused := func(target *models.Mock) {
							for i, m := range unused {
								if m == target {
									unused = append(unused[:i], unused[i+1:]...)
									return
								}
							}
						}

						// Replay all 3 calls: each caller MUST get its own
						// customer's recording (never B's row for A, never refused).
						for step, wantCust := range arrival {
							live := []ClearIDEntry{
								{Field: "body.customer", Value: wantCust},
								{Field: "body.last4", Value: liveLast4},
							}
							picked, ok := SelectByLearnedMarkPrecedenceWithSet(
								live, unused, all, fakes, extract, nil, nil, nil,
							)
							if !ok || picked == nil {
								t.Fatalf("step %d (%s): expected match, got refusal (unused=%d)", step, wantCust, len(unused))
							}
							if ownerOf[picked.Name] != wantCust {
								t.Fatalf("step %d (%s): swapped! got %s owned by %s", step, wantCust, picked.Name, ownerOf[picked.Name])
							}
							removeUnused(picked)
						}

						// Rule 2 (own recordings of the open test included!):
						// after A's two recordings are used up, an extra 3rd A
						// MUST NEVER steal unused B even when B carries a
						// learned mark on body.customer.
						if mc.markCustForIdx("cust-b", -1) {
							var bMock *models.Mock
							for _, m := range all {
								if ownerOf[m.Name] == "cust-b" {
									bMock = m
									break
								}
							}
							liveExtraA := []ClearIDEntry{
								{Field: "body.customer", Value: "cust-a"},
								{Field: "body.last4", Value: liveLast4},
							}
							if got, ok := SelectByLearnedMarkPrecedenceWithSet(
								liveExtraA, []*models.Mock{bMock}, all, fakes, extract, nil, nil, nil,
							); ok || got != nil {
								t.Fatalf("Rule 2 violation: 3rd extra A stole marked B %v despite spent own A in set", got)
							}
						}
					})
				}
			}
		}
	}

	// Rule 4: a brand-new request ID (recorded nowhere in the set) at a marked
	// place is served as today (anyUnmarkedInSet == false -> mark-only allowed).
	t.Run("rule4_new_request_id_at_marked_place_served", func(t *testing.T) {
		m1 := &models.Mock{
			Name: "req-1",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"customer":   "cust-a",
					"request_id": "11111111-1111-4111-8111-111111111111",
				},
				ReqBodyNoise: map[string][]string{"body.request_id": nil},
			},
		}
		m2 := &models.Mock{
			Name: "req-2",
			Kind: models.HTTP,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"customer":   "cust-b",
					"request_id": "22222222-2222-4222-8222-222222222222",
				},
				ReqBodyNoise: map[string][]string{"body.request_id": nil},
			},
		}
		extractReq := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
				{Field: "body.request_id", Value: m.Spec.Metadata["request_id"]},
			}
		}
		all := []*models.Mock{m1, m2}
		liveNewReqID := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.request_id", Value: "99999999-9999-4999-8999-999999999999"},
		}
		picked, ok := SelectByLearnedMarkPrecedenceWithSet(liveNewReqID, all, all, nil, extractReq, nil, nil, nil)
		if !ok || picked != m1 {
			t.Fatalf("Rule 4: fresh request_id at marked place for cust-a must serve req-1, got (%v, %v)", picked, ok)
		}
	})
}

func TestSelectByLearnedMarkPrecedenceWithRule5_AllCases(t *testing.T) {
	mkHTTP := func(name, cust, reqID, appConst, retry, flag string, noise map[string][]string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://127.0.0.1:8097/sms",
				},
				Metadata: map[string]string{
					"customer":   cust,
					"request_id": reqID,
					"app_const":  appConst,
					"retry":      retry,
					"flag":       flag,
				},
				ReqBodyNoise: noise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.customer", Value: m.Spec.Metadata["customer"]},
			{Field: "body.request_id", Value: m.Spec.Metadata["request_id"]},
			{Field: "body.app_const", Value: m.Spec.Metadata["app_const"]},
			{Field: "body.retry", Value: m.Spec.Metadata["retry"]},
			{Field: "body.flag", Value: m.Spec.Metadata["flag"]},
		}
	}

	allNoise := map[string][]string{
		"body.customer":   nil,
		"body.request_id": nil,
		"body.app_const":  nil,
		"body.retry":      nil,
		"body.flag":       nil,
	}
	all := []*models.Mock{
		mkHTTP("a1", "cust-a", "req-1", "boot-only", "1", "false", allNoise),
		mkHTTP("a2", "cust-a", "req-2", "boot-only", "2", "true", allNoise),
		mkHTTP("b1", "cust-b", "req-3", "boot-only", "1", "false", allNoise),
		mkHTTP("b2", "cust-b", "req-4", "boot-only", "2", "true", allNoise),
	}

	t.Run("rule5c_never_recorded_customer_refused", func(t *testing.T) {
		liveC := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-c"},
			{Field: "body.request_id", Value: "req-live"},
			{Field: "body.app_const", Value: "boot-only"},
			{Field: "body.retry", Value: "1"},
			{Field: "body.flag", Value: "false"},
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, liveC, all, all, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("Rule 5c: never-recorded customer must be refused, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule5a_distinct_request_id_allowed", func(t *testing.T) {
		live := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.request_id", Value: "req-brand-new"},
			{Field: "body.app_const", Value: "boot-only"},
			{Field: "body.retry", Value: "1"},
			{Field: "body.flag", Value: "false"},
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil)
		if !ok || got != all[0] {
			t.Fatalf("Rule 5a: fresh request_id must be allowed on matching customer, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule5b_single_value_app_const_allowed", func(t *testing.T) {
		live := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.request_id", Value: "req-1"},
			{Field: "body.app_const", Value: "boot-next-run"},
			{Field: "body.retry", Value: "1"},
			{Field: "body.flag", Value: "false"},
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil)
		if !ok || got != all[0] {
			t.Fatalf("Rule 5b: single-value app_const must be allowed, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule5_exempt_4digit_and_flag_allowed", func(t *testing.T) {
		live := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.request_id", Value: "req-1"},
			{Field: "body.app_const", Value: "boot-only"},
			{Field: "body.retry", Value: "9999"},
			{Field: "body.flag", Value: "true"},
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, live, all, all, nil, extract, nil, nil, nil)
		if !ok || got != all[0] {
			t.Fatalf("Rule 5 exempt <=4-digit + flag must be allowed, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule5_5digit_repeating_refused", func(t *testing.T) {
		fiveNoise := map[string][]string{"body.acct": nil}
		fiveMocks := []*models.Mock{
			{Name: "f1", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:8097/acct"}, Metadata: map[string]string{"acct": "10001"}, ReqBodyNoise: fiveNoise}},
			{Name: "f2", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:8097/acct"}, Metadata: map[string]string{"acct": "10001"}, ReqBodyNoise: fiveNoise}},
			{Name: "f3", Kind: models.HTTP, Spec: models.MockSpec{HTTPReq: &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:8097/acct"}, Metadata: map[string]string{"acct": "20002"}, ReqBodyNoise: fiveNoise}},
		}
		extAcct := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "body.acct", Value: m.Spec.Metadata["acct"]}}
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(nil, []ClearIDEntry{{Field: "body.acct", Value: "99999"}}, fiveMocks, fiveMocks, nil, extAcct, nil, nil, nil); ok || got != nil {
			t.Fatalf("Rule 5: 5-digit repeating acct must be refused, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule5_incomplete_stats_never_refuses", func(t *testing.T) {
		store := &recordedSetTestStore{setGen: 7, rangeErr: errors.New("simulated incomplete scan"), allMocks: all}
		liveC := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-c"},
			{Field: "body.request_id", Value: "req-1"},
			{Field: "body.app_const", Value: "boot-only"},
			{Field: "body.retry", Value: "1"},
			{Field: "body.flag", Value: "false"},
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(store, liveC, all, all, nil, extract, nil, nil, nil)
		if !ok || got != all[0] {
			t.Fatalf("Rule 5: incomplete statistics must never refuse, got (%v, %v)", got, ok)
		}
	})

	t.Run("rule2_subset_dominance_blocks_extra_A_with_fresh_request_id", func(t *testing.T) {
		// Even with incomplete stats, spent a1/a2 matched cust-a literally and
		// only needed the mark on request_id, whereas free b1 needs marks on
		// BOTH customer and request_id -> strict subset dominance blocks b1.
		store := &recordedSetTestStore{setGen: 8, rangeErr: errors.New("simulated incomplete scan"), allMocks: all}
		liveExtraA := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-a"},
			{Field: "body.request_id", Value: "req-extra-a"},
			{Field: "body.app_const", Value: "boot-only"},
			{Field: "body.retry", Value: "1"},
			{Field: "body.flag", Value: "false"},
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(store, liveExtraA, []*models.Mock{all[2]}, all, nil, extract, nil, nil, nil); ok || got != nil {
			t.Fatalf("Rule 2 subset dominance: extra A with fresh request_id must not steal b1, got (%v, %v)", got, ok)
		}
	})
}

func TestLearnedMark_Rule6_CompoundCustomerAndRequestID(t *testing.T) {
	// Tests 3 and 7 (A, A, B with customer + request ID in ONE learned-marked
	// field, e.g. "cust-a <uuid>" vs "cust-b <uuid>", plus Redis key
	// "cart:cust-a:<uuid>", ULID, and 16..32-char hex ID) across all 3 orders
	// (B first / middle / last), both unmasked and masked.
	type compoundFormat struct {
		name      string
		field     string
		a1Val     string
		a2Val     string
		bVal      string
		liveA1    string
		liveA2    string
		liveA3    string
		liveB     string
		liveC     string
		liveCOnly string // plain rest without ID, proving Rule 5 counted the REST
	}
	formats := []compoundFormat{
		{
			name:      "grpc_text_uuid_tests_3_and_7",
			field:     "body.2",
			a1Val:     "cust-a 23cd92ee-0a16-4961-a529-84516083ddca",
			a2Val:     "cust-a af8a808a-68ad-4f48-866b-d8d0435602c3",
			bVal:      "cust-b 859580e2-b985-4ce1-86da-c838bb2e1133",
			liveA1:    "cust-a c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84",
			liveA2:    "cust-a 7d4e2a91-8c3b-4f16-a2e5-91b7c4d08f32",
			liveA3:    "cust-a 3a8b5c1e-6f94-4d27-b81a-5e2c9f74a306",
			liveB:     "cust-b f2c69e48-1b7a-43d5-8c04-6a9e2b71d53f",
			liveC:     "cust-c 5e1d8a74-9c2f-4b63-91e8-4f7a3c29b6d0",
			liveCOnly: "cust-c",
		},
		{
			name:      "redis_key_colon_uuid",
			field:     "body.key",
			a1Val:     "cart:cust-a:23cd92ee-0a16-4961-a529-84516083ddca",
			a2Val:     "cart:cust-a:af8a808a-68ad-4f48-866b-d8d0435602c3",
			bVal:      "cart:cust-b:859580e2-b985-4ce1-86da-c838bb2e1133",
			liveA1:    "cart:cust-a:c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84",
			liveA2:    "cart:cust-a:7d4e2a91-8c3b-4f16-a2e5-91b7c4d08f32",
			liveA3:    "cart:cust-a:3a8b5c1e-6f94-4d27-b81a-5e2c9f74a306",
			liveB:     "cart:cust-b:f2c69e48-1b7a-43d5-8c04-6a9e2b71d53f",
			liveC:     "cart:cust-c:5e1d8a74-9c2f-4b63-91e8-4f7a3c29b6d0",
			liveCOnly: "cart:cust-c",
		},
		{
			name:      "sql_text_ulid",
			field:     "body.note",
			a1Val:     "cust-a|01ARZ3NDEKTSV4RRFFQ69G5FAV",
			a2Val:     "cust-a|01ARZ3NDEKTSV4RRFFQ69G5FAW",
			bVal:      "cust-b|01ARZ3NDEKTSV4RRFFQ69G5FAX",
			liveA1:    "cust-a|01BX5ZZKBKACTAV9WEVGEMMVRY",
			liveA2:    "cust-a|01BX5ZZKBKACTAV9WEVGEMMVRZ",
			liveA3:    "cust-a|01BX5ZZKBKACTAV9WEVGEMMVS0",
			liveB:     "cust-b|01BX5ZZKBKACTAV9WEVGEMMVS1",
			liveC:     "cust-c|01BX5ZZKBKACTAV9WEVGEMMVS2",
			liveCOnly: "cust-c",
		},
		{
			name:      "queue_msg_long_hex",
			field:     "body.payload",
			a1Val:     "cust-a:deadbeef0123456789abcdef12345678",
			a2Val:     "cust-a:cafebabe89abcdef0123456787654321",
			bVal:      "cust-b:9f8e7d6c5b4a4210a1b2c3d4e5f60718",
			liveA1:    "cust-a:1a2b3c4d5e6f408192a3b4c5d6e7f809",
			liveA2:    "cust-a:2b3c4d5e6f704192a3b4c5d6e7f8091a",
			liveA3:    "cust-a:3c4d5e6f708142a3b4c5d6e7f8091a2b",
			liveB:     "cust-b:4d5e6f70819243b4c5d6e7f8091a2b3c",
			liveC:     "cust-c:5e6f708192a344c5d6e7f8091a2b3c4d",
			liveCOnly: "cust-c",
		},
	}

	orders := []struct {
		name string
		seq  []string
	}{
		{name: "B_first", seq: []string{"B", "A1", "A2"}},
		{name: "B_middle", seq: []string{"A1", "B", "A2"}},
		{name: "B_last", seq: []string{"A1", "A2", "B"}},
	}

	for _, fc := range formats {
		for _, ord := range orders {
			for _, masked := range []bool{false, true} {
				maskName := "unmasked"
				if masked {
					maskName = "masked"
				}
				t.Run(fc.name+"/"+ord.name+"/"+maskName, func(t *testing.T) {
					var fakes *mocknoise.DeliveredFakes
					liveLast4 := "5650"
					if masked {
						fakes = mocknoise.NewDeliveredFakes()
						fakes.AddLiteral("+919965838148")
						liveLast4 = "8148"
					}
					t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
					mk := func(name, val string, ts time.Time, seq string) *models.Mock {
						noise := map[string][]string{fc.field: nil}
						if masked {
							noise["body.1"] = nil
						}
						return &models.Mock{
							Name: name,
							Kind: models.GRPC_EXPORT,
							Spec: models.MockSpec{
								ReqTimestampMock: ts,
								GRPCReq: &models.GrpcReq{
									Headers: models.GrpcHeaders{
										PseudoHeaders:   map[string]string{":path": "/shop.Shop/Sms"},
										OrdinaryHeaders: map[string]string{"x-call-seq": seq},
									},
								},
								Metadata:     map[string]string{"last4": "5650", "msg": val},
								ReqBodyNoise: noise,
							},
						}
					}
					extract := func(m *models.Mock) []ClearIDEntry {
						return []ClearIDEntry{
							{Field: "body.1", Value: m.Spec.Metadata["last4"]},
							{Field: fc.field, Value: m.Spec.Metadata["msg"]},
						}
					}
					earlierA := mk("prev-A", fc.a1Val, t0.Add(-time.Minute), "0")
					var open []*models.Mock
					for idx, id := range ord.seq {
						ts := t0.Add(time.Duration(idx) * time.Second)
						seq := fmt.Sprintf("%d", idx+1)
						switch id {
						case "A1":
							open = append(open, mk("A1", fc.a1Val, ts, seq))
						case "A2":
							open = append(open, mk("A2", fc.a2Val, ts, seq))
						case "B":
							open = append(open, mk("B", fc.bVal, ts, seq))
						}
					}
					all := append([]*models.Mock{earlierA}, open...)
					ownMap := map[string]bool{"A1": true, "A2": true, "B": true}
					store := &recordedSetTestStore{setGen: 42, rangeWhole: true, allMocks: all, owned: open, ownMock: ownMap}
					unused := append([]*models.Mock(nil), open...)
					removeUnused := func(picked *models.Mock) {
						next := make([]*models.Mock, 0, len(unused)-1)
						for _, m := range unused {
							if m != picked {
								next = append(next, m)
							}
						}
						unused = next
					}
					liveOf := func(val string) []ClearIDEntry {
						return []ClearIDEntry{
							{Field: "body.1", Value: liveLast4},
							{Field: fc.field, Value: val},
						}
					}

					// Call 0 (never-recorded C): MUST refuse and consume nothing.
					if got, ok := SelectByLearnedMarkPrecedenceWithRule5(store, liveOf(fc.liveC), unused, all, fakes, extract, nil, nil, nil); ok || got != nil {
						t.Fatalf("Rule 6: live C (%q) must be refused, got (%v, %v)", fc.liveC, got, ok)
					}

					// Call 1 (A): MUST get A1 or A2 (never B, even when B is first!).
					g1, ok1 := SelectByLearnedMarkPrecedenceWithRule5(store, liveOf(fc.liveA1), unused, all, fakes, extract, nil, nil, nil)
					if !ok1 || g1 == nil || (g1.Name != "A1" && g1.Name != "A2") {
						t.Fatalf("Rule 6 call 1 (A): got (%v, %v), want A1 or A2", g1, ok1)
					}
					removeUnused(g1)

					// Call 2 (A): MUST get the other A (never B!).
					g2, ok2 := SelectByLearnedMarkPrecedenceWithRule5(store, liveOf(fc.liveA2), unused, all, fakes, extract, nil, nil, nil)
					if !ok2 || g2 == nil || (g2.Name != "A1" && g2.Name != "A2") || g2.Name == g1.Name {
						t.Fatalf("Rule 6 call 2 (A): got (%v, %v), want other A (got1=%s)", g2, ok2, g1.Name)
					}
					removeUnused(g2)

					// Call 3 (extra A after both As spent): MUST refuse (never steal B!).
					if g3, ok3 := SelectByLearnedMarkPrecedenceWithRule5(store, liveOf(fc.liveA3), unused, all, fakes, extract, nil, nil, nil); ok3 || g3 != nil {
						t.Fatalf("Rule 6 call 3 (extra A): stole %v, want refusal", g3)
					}

					// Call 4 (B): MUST get B!
					gb, okb := SelectByLearnedMarkPrecedenceWithRule5(store, liveOf(fc.liveB), unused, all, fakes, extract, nil, nil, nil)
					if !okb || gb == nil || gb.Name != "B" {
						t.Fatalf("Rule 6 call 4 (B): got (%v, %v), want B", gb, okb)
					}

					// Rule 5 statistic counts the REST: even plain liveCOnly (no ID)
					// against a set containing only ID-bearing values must refuse.
					rule5 := NewLearnedMarkRule5Lookup(store, models.GRPC_EXPORT, all, extract, fakes, nil)
					if !rule5.RefusesField(gb, fc.field, fc.bVal, fc.liveCOnly) {
						t.Fatalf("Rule 6+5: RefusesField(%q -> %q) = false, want true (REST repeats across A1/A2)", fc.bVal, fc.liveCOnly)
					}
					if rule5.RefusesField(g1, fc.field, fc.a1Val, fc.liveA1) {
						t.Fatalf("Rule 6+5: RefusesField(%q -> %q) = true, want false (REST equal)", fc.a1Val, fc.liveA1)
					}
				})
			}
		}
	}

	t.Run("rest_empty_only_id_unchanged_and_no_mark_unchanged", func(t *testing.T) {
		mMarked := &models.Mock{
			Name: "only-id-marked",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata:     map[string]string{"req_id": "23cd92ee-0a16-4961-a529-84516083ddca"},
				ReqBodyNoise: map[string][]string{"body.req_id": nil},
			},
		}
		mUnmarked := &models.Mock{
			Name: "compound-no-mark",
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				Metadata: map[string]string{"msg": "cust-a 23cd92ee-0a16-4961-a529-84516083ddca"},
			},
		}
		// Rest empty (only UUID) on marked field -> LearnedMarkOnlyByMark (as today).
		kOnlyID := ClassifyLearnedMarkMatch(
			[]ClearIDEntry{{Field: "body.req_id", Value: "c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"}},
			[]ClearIDEntry{{Field: "body.req_id", Value: mMarked.Spec.Metadata["req_id"]}},
			mMarked.Spec.ReqBodyNoise, nil, nil,
		)
		if kOnlyID != LearnedMarkOnlyByMark {
			t.Fatalf("rest empty (only UUID) got %v, want LearnedMarkOnlyByMark", kOnlyID)
		}
		// No mark on compound field -> nothing changes (LearnedMarkNoMatch).
		kNoMark := ClassifyLearnedMarkMatch(
			[]ClearIDEntry{{Field: "body.msg", Value: "cust-a c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"}},
			[]ClearIDEntry{{Field: "body.msg", Value: mUnmarked.Spec.Metadata["msg"]}},
			nil, nil, nil,
		)
		if kNoMark != LearnedMarkNoMatch {
			t.Fatalf("no mark on compound field got %v, want LearnedMarkNoMatch", kNoMark)
		}
		// Rest equal on marked compound field -> LearnedMarkUnmarkedMatch (Rule 6 #1).
		kRestEq := ClassifyLearnedMarkMatch(
			[]ClearIDEntry{{Field: "body.msg", Value: "cust-a c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"}},
			[]ClearIDEntry{{Field: "body.msg", Value: mUnmarked.Spec.Metadata["msg"]}},
			map[string][]string{"body.msg": nil}, nil, nil,
		)
		if kRestEq != LearnedMarkUnmarkedMatch {
			t.Fatalf("rest equal on marked compound field got %v, want LearnedMarkUnmarkedMatch", kRestEq)
		}
		// Rest different on marked compound field -> LearnedMarkNoMatch (Rule 6 #1).
		kRestDiff := ClassifyLearnedMarkMatch(
			[]ClearIDEntry{{Field: "body.msg", Value: "cust-a c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84"}},
			[]ClearIDEntry{{Field: "body.msg", Value: "cust-b 859580e2-b985-4ce1-86da-c838bb2e1133"}},
			map[string][]string{"body.msg": nil}, nil, nil,
		)
		if kRestDiff != LearnedMarkNoMatch {
			t.Fatalf("rest different on marked compound field got %v, want LearnedMarkNoMatch", kRestDiff)
		}
	})
}

func TestSelectOwnMaskedShapeFallback_Rule6_BFirstMaskedCompoundNoSwap(t *testing.T) {
	df := mocknoise.NewDeliveredFakes()
	df.AddLiteral("+919104414487")

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mkGRPC := func(name, last4, msg string, ts time.Time, seq string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.GRPC_EXPORT,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				GRPCReq: &models.GrpcReq{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":path": "/shop.Shop/Sms"},
						OrdinaryHeaders: map[string]string{"x-call-seq": seq},
					},
				},
				Metadata: map[string]string{
					"last4": last4,
					"msg":   msg,
				},
				ReqBodyNoise: map[string][]string{"body.1": nil, "body.2": nil},
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{
			{Field: "body.1", Value: m.Spec.Metadata["last4"]},
			{Field: "body.2", Value: m.Spec.Metadata["msg"]},
		}
	}

	orders := []struct {
		name string
		seq  []string
	}{
		{name: "B_first", seq: []string{"B", "A1", "A2"}},
		{name: "B_middle", seq: []string{"A1", "B", "A2"}},
		{name: "B_last", seq: []string{"A1", "A2", "B"}},
	}

	var gen uint64 = 1200
	for _, ord := range orders {
		t.Run(ord.name, func(t *testing.T) {
			gen++
			earlierA := mkGRPC("prev-a", "5650", "cust-a 23cd92ee-0a16-4961-a529-84516083ddca", t0.Add(-time.Minute), "0")
			mA1 := mkGRPC("a1", "5650", "cust-a 23cd92ee-0a16-4961-a529-84516083ddca", t0, "1")
			mA2 := mkGRPC("a2", "5650", "cust-a af8a808a-68ad-4f48-866b-d8d0435602c3", t0.Add(time.Second), "2")
			mB := mkGRPC("b1", "5650", "cust-b 859580e2-b985-4ce1-86da-c838bb2e1133", t0.Add(2*time.Second), "3")
			byTag := map[string]*models.Mock{"A1": mA1, "A2": mA2, "B": mB}
			owner := map[string]string{"a1": "A", "a2": "A", "b1": "B"}

			open := make([]*models.Mock, 0, 3)
			for _, tag := range ord.seq {
				open = append(open, byTag[tag])
			}
			full := append([]*models.Mock{earlierA}, open...)
			db := &recordedSetTestStore{
				fakes:      df,
				setGen:     gen,
				allMocks:   full,
				owned:      open,
				ownMock:    map[string]bool{"a1": true, "a2": true, "b1": true},
				rangeWhole: true,
			}
			// Lookup only sees recorded exact strings (not live fresh UUIDs).
			recordedExact := map[string]bool{
				mA1.Spec.Metadata["msg"]: true,
				mA2.Spec.Metadata["msg"]: true,
				mB.Spec.Metadata["msg"]:  true,
			}
			lookup := func(field, val string) bool {
				return field == "body.2" && recordedExact[val]
			}
			used := map[string]bool{}
			unused := func() []*models.Mock {
				var out []*models.Mock
				for _, m := range open {
					if !used[m.Name] {
						out = append(out, m)
					}
				}
				return out
			}
			live := func(msg string) []ClearIDEntry {
				return []ClearIDEntry{
					{Field: "body.1", Value: "4487"}, // derived from delivered fake phone
					{Field: "body.2", Value: msg},
				}
			}

			// First two A calls must get A1 and A2, NEVER B even in B_first order.
			for i, u := range []string{
				"cust-a c9f1a7b3-4e2d-48a1-9b6c-7f0e3a5d2c84",
				"cust-a 7d4e2a91-8c3b-4f16-a2e5-91b7c4d08f32",
			} {
				got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live(u), unused(), lookup, extract)
				if !ok || got == nil || owner[got.Name] != "A" {
					t.Fatalf("call A#%d (%s): got (%v, %v), want A", i+1, ord.name, got, ok)
				}
				used[got.Name] = true
			}
			// Extra third A must be refused (never steals B).
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live("cust-a 3a8b5c1e-6f94-4d27-b81a-5e2c9f74a306"), unused(), lookup, extract); ok || got != nil {
				t.Fatalf("extra third A (%s): expected refusal, got (%v, %v)", ord.name, got, ok)
			}
			// Never-recorded C must be refused (never steals B).
			if got, ok := SelectOwnMaskedShapeFallbackWithLookup(db, live("cust-c 5e1d8a74-9c2f-4b63-91e8-4f7a3c29b6d0"), unused(), lookup, extract); ok || got != nil {
				t.Fatalf("never-recorded C (%s): expected refusal, got (%v, %v)", ord.name, got, ok)
			}
			// B still gets its own B recording.
			gotB, okB := SelectOwnMaskedShapeFallbackWithLookup(db, live("cust-b f2c69e48-1b7a-43d5-8c04-6a9e2b71d53f"), unused(), lookup, extract)
			if !okB || gotB == nil || owner[gotB.Name] != "B" {
				t.Fatalf("call B (%s): got (%v, %v), want B", ord.name, gotB, okB)
			}
		})
	}
}

func TestLearnedMark_Rule6_K8sPodNames(t *testing.T) {
	noise := map[string][]string{"body.2": nil}
	mkHostMock := func(name, hostVal string, withMark bool) *models.Mock {
		var mNoise map[string][]string
		if withMark {
			mNoise = noise
		}
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				HTTPReq:      &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:8097/event"},
				Metadata:     map[string]string{"host": hostVal},
				ReqBodyNoise: mNoise,
			},
		}
	}
	extract := func(m *models.Mock) []ClearIDEntry {
		return []ClearIDEntry{{Field: "body.2", Value: m.Spec.Metadata["host"]}}
	}

	// Row (b) with Kubernetes Deployment pod names (-HASH-SUFFIX, HASH 8..10
	// chars with at least one letter AND one digit, SUFFIX exact 5 chars, both
	// from alphabet bcdfghjklmnpqrstvwxz2456789): two pods repeat in the set,
	// replay sends a third pod of the same deployment -> ANSWERED.
	t.Run("deployment_pod_names_same_prefix_answered", func(t *testing.T) {
		all := []*models.Mock{
			mkHostMock("pod1-a", "web-7d4b9c8f6d-k9x2m", true),
			mkHostMock("pod1-b", "web-7d4b9c8f6d-k9x2m", true),
			mkHostMock("pod2-a", "web-9f2c4b6d8x-p5q9r", true),
			mkHostMock("pod2-b", "web-9f2c4b6d8x-p5q9r", true),
		}
		// Live sends third pod with 8-char, 9-char, and 10-char hashes
		// (each containing at least one letter and one digit).
		for _, livePod := range []string{
			"web-6b8d2f4g-z7w4n",
			"web-6b8d2f4g9-z7w4n",
			"web-6b8d2f4g9h-z7w4n",
			"web-6b8d2f4g9h-bcdfg", // 5-letter K8s-alphabet suffix with valid letter+digit HASH
		} {
			got, ok := SelectByLearnedMarkPrecedenceWithRule5(
				nil, []ClearIDEntry{{Field: "body.2", Value: livePod}},
				all, all, nil, extract, nil, nil, nil,
			)
			if !ok || got == nil {
				t.Fatalf("live Deployment pod %q must be answered, got (%v, %v)", livePod, got, ok)
			}
		}
		// When the set holds TWO distinct deployments (web- and api-), invalid
		// Deployment HASH/SUFFIX forms or a third deployment prefix MUST be
		// refused:
		// - third deployment prefix
		// - all-letter HASH (no digit)
		// - all-digit HASH (no letter)
		// - HASH too short (7) or too long (11)
		// - SUFFIX too short (4) or too long (6)
		// - vowel or forbidden digit (a, e, 0, 1, 3) in HASH or SUFFIX
		twoDeploys := append(append([]*models.Mock(nil), all...),
			mkHostMock("api1-a", "api-7d4b9c8f6d-k9x2m", true),
			mkHostMock("api1-b", "api-7d4b9c8f6d-k9x2m", true),
		)
		for _, bad := range []string{
			"worker-6b8d2f4g9h-z7w4n",
			"web-bcdfghjk-z7w4n",
			"web-bcdfghjklm-z7w4n",
			"web-24567892-z7w4n",
			"web-2456789245-z7w4n",
			"web-6b8d2f4-z7w4n",
			"web-6b8d2f4g9hk-z7w4n",
			"web-6b8d2f4g9h-z7w4",
			"web-6b8d2f4g9h-z7w4nm",
			"web-6a8d2f4g9h-z7w4n",
			"web-6b8d2f4g9h-a7w4n",
			"web-6b8d2f4g9h-17w4n",
			"web-6b8d2f4g9h-07w4n",
			"web-6b8d2f4g9h-37w4n",
		} {
			if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
				nil, []ClearIDEntry{{Field: "body.2", Value: bad}},
				twoDeploys, twoDeploys, nil, extract, nil, nil, nil,
			); ok || got != nil {
				t.Fatalf("invalid or mismatched pod %q must be refused in 2-deployment set, got (%v, %v)", bad, got, ok)
			}
		}
	})

	// One DaemonSet pod name in the whole set + a new live DaemonSet pod name:
	// answered through Rule 5 (one single value across all recordings = app-made),
	// NOT via single -SUFFIX stripping.
	t.Run("single_daemonset_pod_in_whole_set_answered_via_rule5", func(t *testing.T) {
		all := []*models.Mock{
			mkHostMock("ds1-a", "api-x4k9m", true),
			mkHostMock("ds1-b", "api-x4k9m", true),
			mkHostMock("ds1-c", "api-x4k9m", true),
		}
		got, ok := SelectByLearnedMarkPrecedenceWithRule5(
			nil, []ClearIDEntry{{Field: "body.2", Value: "api-z8w5r"}},
			all, all, nil, extract, nil, nil, nil,
		)
		if !ok || got == nil {
			t.Fatalf("single DaemonSet pod in whole set must be answered via Rule 5, got (%v, %v)", got, ok)
		}
	})

	// Single -SUFFIX form is REMOVED completely: multiple DaemonSet pods in one
	// set, plus customer/request codes matching 5-char K8s alphabet (cust-24567,
	// cust-88888, cust-xk4f7, cust-zz2b9, req-99999), MUST NEVER be excused or
	// swapped across customers.
	t.Run("single_suffix_removed_daemonset_multi_and_customer_codes_refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			a, b string
			live string
		}{
			{name: "two_daemonset_pods_third_live", a: "api-x4k9m", b: "api-p2n7q", live: "api-z8w5r"},
			{name: "cust_24567_88888_never_excused", a: "cust-24567", b: "cust-88888", live: "cust-99999"},
			{name: "cust_xk4f7_zz2b9_never_excused", a: "cust-xk4f7", b: "cust-zz2b9", live: "cust-m4p8q"},
			{name: "req_99999_never_excused", a: "req-99999", b: "req-24567", live: "req-88888"},
			{name: "cust_a_b_c", a: "cust-a", b: "cust-b", live: "cust-c"},
			{name: "plain_worker_hosts", a: "worker-1", b: "worker-2", live: "worker-3"},
			{name: "plain_node_hosts", a: "node-a", b: "node-b", live: "node-c"},
			{name: "customer_domains", a: "cust-a.example.com", b: "cust-b.example.com", live: "cust-c.example.com"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				all := []*models.Mock{
					mkHostMock("a1", tc.a, true),
					mkHostMock("a2", tc.a, true),
					mkHostMock("b1", tc.b, true),
					mkHostMock("b2", tc.b, true),
				}
				// Never-recorded live code must be refused.
				if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
					nil, []ClearIDEntry{{Field: "body.2", Value: tc.live}},
					all, all, nil, extract, nil, nil, nil,
				); ok || got != nil {
					t.Fatalf("%s: live %q must stay refused, got (%v, %v)", tc.name, tc.live, got, ok)
				}
				// Customer B must NEVER steal customer A's row when only A is unused.
				onlyA := all[:2]
				if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
					nil, []ClearIDEntry{{Field: "body.2", Value: tc.b}},
					onlyA, all, nil, extract, nil, nil, nil,
				); ok || got != nil {
					t.Fatalf("%s: live %q must NEVER steal %q's row, got (%v, %v)", tc.name, tc.b, tc.a, got, ok)
				}
			})
		}

		// Direct StripStructuredIDs contract: only -HASH-SUFFIX (HASH 8..10
		// with letter+digit, SUFFIX 5) strips; single -SUFFIX and all-letter/
		// all-digit HASH never strip.
		if rest, ok := dynamicval.StripStructuredIDs("web-7d4b9c8f6d-k9x2m"); !ok || rest != "web" {
			t.Fatalf("StripStructuredIDs(deployment pod) = (%q, %v), want (\"web\", true)", rest, ok)
		}
		for _, noStrip := range []string{
			"api-x4k9m",
			"cust-24567",
			"cust-88888",
			"cust-xk4f7",
			"cust-zz2b9",
			"req-99999",
			"web-bcdfghjklm-k9x2m",
			"web-2456789245-k9x2m",
		} {
			if rest, ok := dynamicval.StripStructuredIDs(noStrip); ok || rest != noStrip {
				t.Fatalf("StripStructuredIDs(%q) = (%q, %v), want (%q, false)", noStrip, rest, ok, noStrip)
			}
		}
	})

	// Unmarked place: K8s pod suffix stripping applies ONLY to learned marks,
	// never to places without a mark.
	t.Run("unmarked_pod_name_not_excused", func(t *testing.T) {
		all := []*models.Mock{
			mkHostMock("pod1", "web-7d4b9c8f6d-k9x2m", false),
			mkHostMock("pod2", "web-9f2c4b6d8x-p5q9r", false),
		}
		if got, ok := SelectByLearnedMarkPrecedenceWithRule5(
			nil, []ClearIDEntry{{Field: "body.2", Value: "web-6b8d2f4g9h-z7w4n"}},
			all, all, nil, extract, nil, nil, nil,
		); ok || got != nil {
			t.Fatalf("unmarked pod name must not match different pod, got (%v, %v)", got, ok)
		}
	})
}

// TestLearnedMarkRule5AndMaskedClockCheck_NeverMutatesClockZonePin verifies
// that speculative candidate evaluation in isMaskedClockOrMeasuredDiff,
// IsLearnedMarkRule5Exempt, isExemptBeforeStep1, isRule6RestExempt,
// isUnmarkedDynamicValAccepted, and LearnedMarkRule5Lookup.RefusesField uses a
// read-only clone of ClockZonePin, never mutates an unpinned (or
// already-pinned) per-set ClockZonePin, and still treats both separated and
// compact 14-digit cross-zone date-times (e.g. India -> UTC) as date-exempt.
func TestLearnedMarkRule5AndMaskedClockCheck_NeverMutatesClockZonePin(t *testing.T) {
	recAt := time.Date(2026, 12, 24, 10, 17, 2, 0, time.UTC)
	now := time.Date(2026, 12, 26, 10, 17, 4, 0, time.UTC)
	cases := []struct {
		name    string
		field   string
		recVal  string
		liveVal string
	}{
		{
			name:    "separated_cross_zone_naive_datetime",
			field:   "created_at",
			recVal:  "2026-12-24 09:17:02",
			liveVal: "2026-12-26 10:17:04",
		},
		{
			name:    "compact_14digit_india_to_utc_datetime",
			field:   "txnDateTime",
			recVal:  "20261224154702", // 2026-12-24 15:47:02 IST (+05:30) == 10:17:02 UTC
			liveVal: "20261226101704", // 2026-12-26 10:17:04 UTC
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pin := dynamicval.NewClockZonePin()
			if !isMaskedClockOrMeasuredDiff(tc.field, tc.recVal, tc.liveVal, recAt, now, false, pin) {
				t.Fatalf("isMaskedClockOrMeasuredDiff(%q, %q -> %q) = false, want true", tc.field, tc.recVal, tc.liveVal)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("isMaskedClockOrMeasuredDiff must not mutate unpinned ClockZonePin, got (%d, %d)", z1, z2)
			}

			if !IsLearnedMarkRule5Exempt(tc.field, tc.recVal, tc.liveVal, nil, nil, recAt, now, false, pin) {
				t.Fatalf("IsLearnedMarkRule5Exempt(%q, %q -> %q) = false, want true", tc.field, tc.recVal, tc.liveVal)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("IsLearnedMarkRule5Exempt must not mutate unpinned ClockZonePin, got (%d, %d)", z1, z2)
			}

			if !isExemptBeforeStep1(tc.field, tc.recVal, tc.liveVal, recAt, now, false, pin) {
				t.Fatalf("isExemptBeforeStep1(%q, %q -> %q) = false, want true", tc.field, tc.recVal, tc.liveVal)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("isExemptBeforeStep1 must not mutate unpinned ClockZonePin, got (%d, %d)", z1, z2)
			}

			if !isRule6RestExempt(tc.field, tc.recVal, tc.liveVal, nil, nil, recAt, now, false, pin) {
				t.Fatalf("isRule6RestExempt(%q, %q -> %q) = false, want true", tc.field, tc.recVal, tc.liveVal)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("isRule6RestExempt must not mutate unpinned ClockZonePin, got (%d, %d)", z1, z2)
			}

			dvOpts := dynamicval.Options{
				RecordedAt:           recAt,
				Now:                  now,
				ClockZonePin:         pin.Clone(),
				ClockZonePinReadOnly: true,
			}
			if !isUnmarkedDynamicValAccepted(tc.field, tc.recVal, tc.liveVal, dvOpts) {
				t.Fatalf("isUnmarkedDynamicValAccepted(%q, %q -> %q) = false, want true", tc.field, tc.recVal, tc.liveVal)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("isUnmarkedDynamicValAccepted must not mutate unpinned ClockZonePin, got (%d, %d)", z1, z2)
			}

			cand := &models.Mock{
				Name: "clock-cand-1",
				Kind: models.MySQL,
				Spec: models.MockSpec{
					ReqTimestampMock: recAt,
				},
			}
			l := &LearnedMarkRule5Lookup{
				kind:     models.MySQL,
				now:      now,
				clockPin: pin.Clone(),
				openTest: true,
			}
			if l.RefusesField(cand, tc.field, tc.recVal, tc.liveVal) {
				t.Fatalf("RefusesField(%q, %q -> %q) = true, want false (exempt date/time)", tc.field, tc.recVal, tc.liveVal)
			}
			if z1, z2, pinned := pin.Pair(); pinned {
				t.Fatalf("RefusesField must not mutate unpinned ClockZonePin, got (%d, %d)", z1, z2)
			}
		})
	}

	// An already-pinned ClockZonePin must remain honored and unmodified.
	pinnedOnly := dynamicval.NewClockZonePin()
	if !pinnedOnly.TryPin(-4, 0) {
		t.Fatalf("failed to seed ClockZonePin(-4, 0)")
	}
	if !isMaskedClockOrMeasuredDiff("created_at", "2026-12-24 09:17:02", "2026-12-26 10:17:04", recAt, now, false, pinnedOnly) {
		t.Fatalf("expected pinned ClockZonePin(-4, 0) to still match shifted naive timestamp")
	}
	if z1, z2, pinned := pinnedOnly.Pair(); !pinned || z1 != -4 || z2 != 0 {
		t.Fatalf("already-pinned ClockZonePin must stay (-4, 0), got (%d, %d, pinned=%v)", z1, z2, pinned)
	}
}

type unreadInboundTestStore struct {
	MockMemDb
	inbound *dynamicval.KnownSet
	unread  bool
}

func (s *unreadInboundTestStore) InboundOrigin() (*dynamicval.KnownSet, bool) {
	return s.inbound, s.unread
}

func (s *unreadInboundTestStore) IsOutsideTest() bool { return false }

func TestCommit6C_ExportedClassifyNoMarksAndIncompleteGuards(t *testing.T) {
	// 1. MongoDB findAndModify with 1 recording and a marked 13-digit epoch-ms field:
	// exported ClassifyLearnedMarkMatchDetailed without marks (Rule 2 search) MUST
	// return LearnedMarkNoMatch (never self-block), while with marks it returns LearnedMarkOnlyByMark.
	t.Run("mongo_findAndModify_marked_epoch_ms_no_marks_search_does_not_self_block", func(t *testing.T) {
		recEntries := []ClearIDEntry{
			{Field: "_id", Value: "item-1"},
			{Field: "updatedAt", Value: "1766571422000"},
		}
		liveEntries := []ClearIDEntry{
			{Field: "_id", Value: "item-1"},
			{Field: "updatedAt", Value: "1766744224000"},
		}
		if kind, _ := ClassifyLearnedMarkMatchDetailed(liveEntries, recEntries, nil, nil, nil, nil); kind != LearnedMarkNoMatch {
			t.Fatalf("exported ClassifyLearnedMarkMatchDetailed without marks on changed epoch-ms = %v, want LearnedMarkNoMatch", kind)
		}
		marks := map[string][]string{"updatedAt": {}}
		kind, used := ClassifyLearnedMarkMatchDetailed(liveEntries, recEntries, marks, nil, nil, nil)
		if kind != LearnedMarkOnlyByMark || len(used) != 1 || used[0] != "updatedAt" {
			t.Fatalf("exported ClassifyLearnedMarkMatchDetailed with updatedAt mark = (%v, %v), want (LearnedMarkOnlyByMark, [updatedAt])", kind, used)
		}
	})

	// 2. Repeated MongoDB find with marked epoch-ms and two different answers ([] then [doc]):
	// Rule 2 no-marks search returns LearnedMarkNoMatch so call 1 consumes [] and call 2 consumes [doc].
	t.Run("mongo_repeated_find_two_answers_marked_epoch_ms_serves_second_answer_second", func(t *testing.T) {
		type pollRec struct {
			name    string
			entries []ClearIDEntry
			marks   map[string][]string
			answer  string
			used    bool
		}
		recs := []*pollRec{
			{
				name:    "poll-1",
				entries: []ClearIDEntry{{Field: "status", Value: "pending"}, {Field: "updatedAt", Value: "1766571422000"}},
				marks:   map[string][]string{"updatedAt": {}},
				answer:  "[]",
			},
			{
				name:    "poll-2",
				entries: []ClearIDEntry{{Field: "status", Value: "pending"}, {Field: "updatedAt", Value: "1766571423000"}},
				marks:   map[string][]string{"updatedAt": {}},
				answer:  "[doc]",
			},
		}
		serveOne := func(live []ClearIDEntry) string {
			// Rule 2 search (without marks) across all recordings must NOT falsely match changed epoch-ms.
			for _, r := range recs {
				if ClassifyLearnedMarkMatch(live, r.entries, nil, nil, nil) == LearnedMarkUnmarkedMatch {
					t.Fatalf("Rule 2 no-marks search falsely matched %s on changed epoch-ms", r.name)
				}
			}
			for _, r := range recs {
				if r.used {
					continue
				}
				if kind, _ := ClassifyLearnedMarkMatchDetailed(live, r.entries, r.marks, nil, nil, nil); kind == LearnedMarkOnlyByMark {
					r.used = true
					return r.answer
				}
			}
			t.Fatalf("no unused poll recording matched live=%v", live)
			return ""
		}
		ans1 := serveOne([]ClearIDEntry{{Field: "status", Value: "pending"}, {Field: "updatedAt", Value: "1766744224000"}})
		ans2 := serveOne([]ClearIDEntry{{Field: "status", Value: "pending"}, {Field: "updatedAt", Value: "1766744225000"}})
		if ans1 != "[]" || ans2 != "[doc]" {
			t.Fatalf("repeated poll answers = (%q, %q), want (\"[]\", \"[doc]\")", ans1, ans2)
		}
	})

	// 3. Step 1 origin and Case D must NOT decide/refuse when inbound request was unread (incomplete).
	t.Run("step1_index_incomplete_never_refuses", func(t *testing.T) {
		inIdx := dynamicval.NewKnownSet()
		inIdx.AddInbound("cust-a")
		inIdx.Freeze()
		db := &unreadInboundTestStore{
			inbound: inIdx,
			unread:  true,
		}
		cand := &models.Mock{Name: "inc-1", Kind: models.HTTP}
		ext := func(*models.Mock) []ClearIDEntry { return []ClearIDEntry{{Field: "customer", Value: "cust-a"}} }
		l := NewLearnedMarkRule5Lookup(db, models.HTTP, []*models.Mock{cand}, ext, nil, nil)
		if refuses, decided := l.evalStep1Origin("customer", "cust-a", "cust-z", false, "", "", time.Time{}); refuses || decided {
			t.Fatalf("evalStep1Origin with unread inbound = (%v, %v), want (false, false)", refuses, decided)
		}
		if l.RefusesField(cand, "customer", "cust-a", "cust-z") {
			t.Fatalf("RefusesField with unread inbound must not refuse")
		}
		if v, decided := caseDOrdinaryJudgeVerdict(l, nil, cand, "customer", "own-m", "fresh-m"); decided || v != dynamicval.VerdictUnclear {
			t.Fatalf("caseDOrdinaryJudgeVerdict with unread inbound = (%v, %v), want (VerdictUnclear, false)", v, decided)
		}
	})

	// 4. DeliveredFakeEntry.Incomplete is preserved on DeliveredFakes (incl. Merge) and never refuses.
	t.Run("delivered_fakes_incomplete_entry_never_refuses", func(t *testing.T) {
		df := mocknoise.NewDeliveredFakes()
		if !df.AddEntry(mocknoise.DeliveredFakeEntry{Literals: []string{"fake@a.test"}, Incomplete: true}) {
			t.Fatalf("AddEntry with Incomplete=true returned false")
		}
		if !df.HasIncomplete() {
			t.Fatalf("expected DeliveredFakes.HasIncomplete() == true")
		}
		merged := mocknoise.NewDeliveredFakes()
		merged.Merge(df)
		if !merged.HasIncomplete() {
			t.Fatalf("expected Merge to preserve DeliveredFakes.HasIncomplete() == true")
		}
		cand := &models.Mock{Name: "df-inc-1", Kind: models.HTTP}
		l := &LearnedMarkRule5Lookup{
			fakes:          merged,
			openTest:       true,
			step1OptsBuilt: true,
			step1BaseOpts: dynamicval.Options{
				IsKnownValue: func(v string) bool { return v == "cust-a" },
			},
		}
		if l.RefusesField(cand, "customer", "cust-a", "cust-z") {
			t.Fatalf("RefusesField must not refuse when DeliveredFakes.HasIncomplete() is true")
		}
		if v, decided := caseDOrdinaryJudgeVerdict(l, merged, cand, "customer", "own-m", "fresh-m"); decided || v != dynamicval.VerdictUnclear {
			t.Fatalf("caseDOrdinaryJudgeVerdict with incomplete DeliveredFakes = (%v, %v), want (VerdictUnclear, false)", v, decided)
		}
	})
}

func TestOpenOwnShapesCache_ReusedAcrossCallsAndClearedOnRestage(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	mk := func(name, cust string, at time.Time) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.HTTP,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				HTTPReq:          &models.HTTPReq{Method: models.Method("POST"), URL: "http://127.0.0.1:8097/orders", Body: cust},
			},
		}
	}
	e1 := mk("e-1", "cust-a", t0)
	own := make([]*models.Mock, 0, 20)
	ownMap := make(map[string]bool, 20)
	for i := 0; i < 19; i++ {
		m := mk(fmt.Sprintf("o-%02d", i), "cust-a", t0.Add(time.Duration(10+i)*time.Second))
		own = append(own, m)
		ownMap[m.Name] = true
	}
	oLast := mk("o-19", "cust-b", t0.Add(30*time.Second))
	own = append(own, oLast)
	ownMap[oLast.Name] = true
	o1 := own[0]
	all := append([]*models.Mock{e1}, own...)

	var extracts int
	ext := func(m *models.Mock) []ClearIDEntry {
		extracts++
		return []ClearIDEntry{{Field: "body.customer", Value: m.Spec.HTTPReq.Body}}
	}

	db := &recordedSetTestStore{
		setGen:      901,
		allMocks:    all,
		owned:       own,
		ownMock:     ownMap,
		usedMock:    map[string]bool{},
		rangeWhole:  true,
		windowStart: t0.Add(9 * time.Second),
	}

	// Warm whole-set cache and open-own-shapes cache on call 1.
	r1 := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, nil, nil)
	if !r1.RefusesField(o1, "body.customer", "cust-a", "cust-z") {
		t.Fatalf("call 1 expected Step 2 refusal for cust-z")
	}
	afterCall1 := extracts

	// 100 more calls in the same open test MUST reuse openOwnShapesCache + shapeKeyByM:
	// at most 1 probe extract per call (O(1)), NEVER O(len(own)) = 2000 extracts!
	for i := 0; i < 100; i++ {
		r := NewLearnedMarkRule5Lookup(db, models.HTTP, own, ext, nil, nil)
		if !r.RefusesField(o1, "body.customer", "cust-a", "cust-z") {
			t.Fatalf("call %d expected Step 2 refusal for cust-z", i+2)
		}
	}
	if delta := extracts - afterCall1; delta > 100 {
		t.Fatalf("100 calls in same open test over %d own mocks made %d extract calls, want <=100 (O(1) probe only)", len(own), delta)
	}

	// Trigger WhenRestaged and switch own recordings to a single-customer test:
	// cache MUST clear so cust-z is no longer refused.
	oSingle := mk("o-single", "cust-a", t0.Add(20*time.Second))
	db.owned = []*models.Mock{oSingle}
	db.ownMock = map[string]bool{oSingle.Name: true}
	db.windowStart = t0.Add(19 * time.Second)
	for _, cb := range db.restagedCBs {
		cb()
	}
	rAfter := NewLearnedMarkRule5Lookup(db, models.HTTP, []*models.Mock{oSingle}, ext, nil, nil)
	if rAfter.RefusesField(oSingle, "body.customer", "cust-a", "cust-z") {
		t.Fatalf("after restage to single-customer test, cust-z must NOT be refused")
	}
}
