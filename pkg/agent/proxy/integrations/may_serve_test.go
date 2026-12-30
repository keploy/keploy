package integrations

import (
	"errors"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

type mayServeTestStore struct {
	*recordedSetTestStore
	beforeFirstTest bool
}

func (s *mayServeTestStore) WindowSnapshot() models.WindowSnapshot {
	return models.WindowSnapshot{
		Active:         !s.outside,
		FirstTestFired: !s.beforeFirstTest,
	}
}

func makeMayServeMock(name string, ts time.Time, kv map[string]string, meta map[string]string, noise []string) *models.Mock {
	md := map[string]string{"op": "write"}
	for k, v := range meta {
		md[k] = v
	}
	for k, v := range kv {
		md["kv:"+k] = v
	}
	return &models.Mock{
		Kind:  models.HTTP,
		Name:  name,
		Noise: noise,
		Spec: models.MockSpec{
			HTTPReq: &models.HTTPReq{
				Method: models.Method("POST"),
				URL:    "http://svc/write",
			},
			Metadata:         md,
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
	}
}

func extractMayServeTestEntries(m *models.Mock) []ClearIDEntry {
	if m == nil {
		return nil
	}
	var out []ClearIDEntry
	keys := []string{
		"body.customer",
		"body.phone",
		"body.api_key",
		"body.last4",
		"body.date",
		"body.flag",
		"body.qty",
		"body.req_id",
		"body.pod",
		"body.tags[]",
		"path.2",
		"customer",
		"contact",
		"email",
	}
	for _, k := range keys {
		if v, ok := m.Spec.Metadata["kv:"+k]; ok && v != "" {
			if k == "body.tags[]" {
				start := 0
				for i := 0; i <= len(v); i++ {
					if i == len(v) || v[i] == '|' {
						if i > start {
							out = append(out, ClearIDEntry{Field: k, Value: v[start:i]})
						}
						start = i + 1
					}
				}
			} else {
				out = append(out, ClearIDEntry{Field: k, Value: v})
			}
		}
	}
	return out
}

func newMayServeTestStore(
	setGen uint64,
	all, own []*models.Mock,
	openStart, openEnd time.Time,
	fakes *mocknoise.DeliveredFakes,
) *mayServeTestStore {
	ownMap := make(map[string]bool, len(own))
	for _, m := range own {
		if m != nil {
			ownMap[m.Name] = true
		}
	}
	mapped := make(map[string]bool, len(all))
	for _, m := range all {
		if m != nil && !ownMap[m.Name] {
			mapped[m.Name] = true
		}
	}
	return &mayServeTestStore{
		recordedSetTestStore: &recordedSetTestStore{
			fakes:       fakes,
			setGen:      setGen,
			allMocks:    all,
			owned:       own,
			ownMock:     ownMap,
			mapped:      mapped,
			usedMock:    map[string]bool{},
			rangeWhole:  true,
			windowStart: openStart,
			windowEnd:   openEnd,
		},
	}
}

func TestMayServe_Form1_CustUUID_Unmarked_KnownAndUnknownEarlier(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	custA := "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	custB := "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	custC := "cust-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"

	t.Run("known_from_earlier_test_refuses_C_and_serves_AAB", func(t *testing.T) {
		prevA := makeMayServeMock("prev-a", base.Add(1*time.Minute), map[string]string{"body.customer": custA}, nil, nil)
		prevB := makeMayServeMock("prev-b", base.Add(2*time.Minute), map[string]string{"body.customer": custB}, nil, nil)
		ownA1 := makeMayServeMock("own-a1", openStart.Add(1*time.Second), map[string]string{"body.customer": custA}, nil, nil)
		ownA2 := makeMayServeMock("own-a2", openStart.Add(2*time.Second), map[string]string{"body.customer": custA}, nil, nil)
		ownB1 := makeMayServeMock("own-b1", openStart.Add(3*time.Second), map[string]string{"body.customer": custB}, nil, nil)

		db := newMayServeTestStore(101, []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}

		// Stranger C refused on every candidate; RefusesField also refuses directly.
		if MayServe(cfg, ownA1, []ClearIDEntry{{Field: "body.customer", Value: custC}}) {
			t.Fatalf("custuuid- unmarked stranger %s MUST be refused on ownA1", custC)
		}
		if MayServe(cfg, ownB1, []ClearIDEntry{{Field: "body.customer", Value: custC}}) {
			t.Fatalf("custuuid- unmarked stranger %s MUST be refused on ownB1", custC)
		}
		// Live A allowed on ownA1/ownA2, refused on ownB1 (never steals B's receipt).
		if !MayServe(cfg, ownA1, []ClearIDEntry{{Field: "body.customer", Value: custA}}) {
			t.Fatalf("custuuid- recorded %s MUST be allowed on ownA1", custA)
		}
		if MayServe(cfg, ownB1, []ClearIDEntry{{Field: "body.customer", Value: custA}}) {
			t.Fatalf("custuuid- extra %s MUST be refused on ownB1", custA)
		}
		// Live B allowed on ownB1, refused on ownA1.
		if !MayServe(cfg, ownB1, []ClearIDEntry{{Field: "body.customer", Value: custB}}) {
			t.Fatalf("custuuid- recorded %s MUST be allowed on ownB1", custB)
		}
		if MayServe(cfg, ownA1, []ClearIDEntry{{Field: "body.customer", Value: custB}}) {
			t.Fatalf("custuuid- %s MUST be refused on ownA1", custB)
		}

		// Case D (SelectOwnMaskedShapeFallbackWithLookup) with delivered fake
		// also refuses stranger cust-UUID and serves own A, A, B.
		fakes := mocknoise.NewDeliveredFakes()
		fakes.AddLiteral("555-9999")
		dbD := newMayServeTestStore(102, []*models.Mock{prevA, prevB, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, fakes)
		isRec := func(field, val string) bool {
			return field == "body.customer" && (val == custA || val == custB)
		}
		if picked, ok := SelectOwnMaskedShapeFallbackWithLookup(
			dbD,
			[]ClearIDEntry{{Field: "body.customer", Value: custC}},
			[]*models.Mock{ownA1, ownA2, ownB1},
			isRec,
			extractMayServeTestEntries,
		); ok || picked != nil {
			t.Fatalf("Case D custuuid- stranger %s MUST be refused, got (%v, %v)", custC, ok, picked)
		}
	})

	t.Run("not_in_earlier_test_single_test_only_served", func(t *testing.T) {
		ownA1 := makeMayServeMock("own-a1", openStart.Add(1*time.Second), map[string]string{"body.customer": custA}, nil, nil)
		ownA2 := makeMayServeMock("own-a2", openStart.Add(2*time.Second), map[string]string{"body.customer": custA}, nil, nil)
		ownB1 := makeMayServeMock("own-b1", openStart.Add(3*time.Second), map[string]string{"body.customer": custB}, nil, nil)

		db := newMayServeTestStore(103, []*models.Mock{ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		// Step 2 condition (c) is false (neither A nor B appeared in an earlier
		// test/pause): single-test session/job IDs stay served.
		if !MayServe(cfg, ownA1, []ClearIDEntry{{Field: "body.customer", Value: custC}}) {
			t.Fatalf("prefix+UUID absent from earlier tests MUST stay served (Step 2 (c) not met)")
		}
	})
}

func TestMayServe_AllThreeCustomerForms_WithAndWithoutMaskAndList(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	forms := []struct {
		name string
		a    string
		b    string
		c    string
	}{
		{"five_digit", "cust-24567", "cust-88888", "cust-99999"},
		{"date_plus_num", "cust-20261230-00017", "cust-20261230-00018", "cust-20261230-00019"},
		{"prefix_plus_uuid", "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d", "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e", "cust-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"},
	}

	var gen uint64 = 200
	for _, fm := range forms {
		for _, withMask := range []bool{false, true} {
			for _, asList := range []bool{false, true} {
				gen++
				label := fm.name
				if withMask {
					label += "_masked_sibling_and_learned_noise"
				} else {
					label += "_unmasked"
				}
				if asList {
					label += "_list"
				} else {
					label += "_scalar"
				}

				t.Run(label, func(t *testing.T) {
					var meta map[string]string
					var noise []string
					var fakes *mocknoise.DeliveredFakes
					if withMask {
						meta = map[string]string{
							mocknoise.PIIMetadataKey:       "1",
							mocknoise.PIIFieldsMetadataKey: "phone: body.phone",
							mocknoise.PIINoiseMetadataKey:  "1",
						}
						// Learned mark on customer + PII noise on phone:
						// Mock.Noise must NEVER exempt customer from Rule 5.
						noise = []string{"+1-555-0100", fm.a}
						fakes = mocknoise.NewDeliveredFakes()
						fakes.AddLiteral("4111111111118821")
					}
					mkKV := func(cust string) map[string]string {
						kv := map[string]string{}
						if asList {
							kv["body.tags[]"] = "shared-tag|" + cust
						} else {
							kv["body.customer"] = cust
						}
						if withMask {
							kv["body.phone"] = "+1-555-0100"
							kv["body.last4"] = "4539"
						}
						return kv
					}

					prevA := makeMayServeMock("prev-a", base.Add(1*time.Minute), mkKV(fm.a), meta, noise)
					ownA1 := makeMayServeMock("own-a1", openStart.Add(1*time.Second), mkKV(fm.a), meta, noise)
					ownA2 := makeMayServeMock("own-a2", openStart.Add(2*time.Second), mkKV(fm.a), meta, noise)
					ownB1 := makeMayServeMock("own-b1", openStart.Add(3*time.Second), mkKV(fm.b), meta, noise)

					db := newMayServeTestStore(gen, []*models.Mock{prevA, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, fakes)
					cfg := MayServeConfig{
						DB:      db,
						Kind:    models.HTTP,
						Extract: extractMayServeTestEntries,
					}

					buildLive := func(cust string) []ClearIDEntry {
						var live []ClearIDEntry
						if asList {
							live = append(live,
								ClearIDEntry{Field: "body.tags[]", Value: "shared-tag"},
								ClearIDEntry{Field: "body.tags[]", Value: cust},
							)
						} else {
							live = append(live, ClearIDEntry{Field: "body.customer", Value: cust})
						}
						if withMask {
							live = append(live,
								ClearIDEntry{Field: "body.phone", Value: "+1-555-9999"},
								ClearIDEntry{Field: "body.last4", Value: "8821"},
							)
						}
						return live
					}

					// Live C (recorded nowhere) MUST be refused on ownA1 & ownB1.
					liveC := buildLive(fm.c)
					if MayServe(cfg, ownA1, liveC) {
						t.Fatalf("stranger %s MUST be refused on ownA1", fm.c)
					}
					if MayServe(cfg, ownB1, liveC) {
						t.Fatalf("stranger %s MUST be refused on ownB1", fm.c)
					}
					// Nothing consumed on false.
					if len(db.usedMock) != 0 {
						t.Fatalf("MayServe must never consume candidates on false, got %v", db.usedMock)
					}

					// Live A MUST be allowed on ownA1 (even when masked phone &
					// derived last4 differ), and refused on ownB1 so caller skips
					// ownB1 and picks ownA1.
					liveA := buildLive(fm.a)
					if MayServe(cfg, ownB1, liveA) {
						t.Fatalf("live %s MUST be refused on ownB1 (%s)", fm.a, fm.b)
					}
					if !MayServe(cfg, ownA1, liveA) {
						t.Fatalf("recorded customer %s MUST be allowed on ownA1", fm.a)
					}
				})
			}
		}
	}
}

func TestMayServe_ListSupersetRefusedAndReusableLookup(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	prevA := makeMayServeMock("prev-a", base.Add(time.Minute), map[string]string{"body.tags[]": "cust-24567|vip"}, nil, nil)
	ownA1 := makeMayServeMock("own-a1", openStart.Add(time.Second), map[string]string{"body.tags[]": "cust-24567|vip"}, nil, nil)
	ownA2 := makeMayServeMock("own-a2", openStart.Add(2*time.Second), map[string]string{"body.tags[]": "cust-24567|vip"}, nil, nil)
	ownB1 := makeMayServeMock("own-b1", openStart.Add(3*time.Second), map[string]string{"body.tags[]": "cust-88888|vip"}, nil, nil)

	db := newMayServeTestStore(300, []*models.Mock{prevA, ownA1, ownA2, ownB1}, []*models.Mock{ownA1, ownA2, ownB1}, openStart, openEnd, nil)

	r5 := NewLearnedMarkRule5Lookup(db, models.HTTP, nil, extractMayServeTestEntries, nil, nil)
	liveSuperset := []ClearIDEntry{
		{Field: "body.tags[]", Value: "cust-24567"},
		{Field: "body.tags[]", Value: "vip"},
		{Field: "body.tags[]", Value: "cust-99999"},
	}
	if r5.MayServe(ownA1, liveSuperset) {
		t.Fatalf("longer live list [cust-24567, vip, cust-99999] MUST be refused on [cust-24567, vip]")
	}
	liveReordered := []ClearIDEntry{
		{Field: "body.tags[]", Value: "vip"},
		{Field: "body.tags[]", Value: "cust-24567"},
	}
	if !r5.MayServe(ownA1, liveReordered) {
		t.Fatalf("reordered equal list [vip, cust-24567] MUST be allowed on [cust-24567, vip]")
	}
}

func TestMayServe_FivePointsPreservedAndConcurrentSafe(t *testing.T) {
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	openStart := base.Add(10 * time.Minute)
	openEnd := base.Add(20 * time.Minute)

	t.Run("newid_fresh_prefixed_uuid_per_call_served", func(t *testing.T) {
		prev := makeMayServeMock("prev", base.Add(time.Minute), map[string]string{"body.req_id": "req-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"}, nil, nil)
		own1 := makeMayServeMock("own-1", openStart.Add(1*time.Second), map[string]string{"body.req_id": "req-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"}, nil, nil)
		own2 := makeMayServeMock("own-2", openStart.Add(2*time.Second), map[string]string{"body.req_id": "req-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"}, nil, nil)
		db := newMayServeTestStore(401, []*models.Mock{prev, own1, own2}, []*models.Mock{own1, own2}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, own1, []ClearIDEntry{{Field: "body.req_id", Value: "req-d4e5f6a7-b8c9-4d0e-9f1a-3b4c5d6e7f80"}}) {
			t.Fatalf("fresh per-call prefixed UUID MUST stay served")
		}
	})

	t.Run("hostpod2_same_prefix_deployment_pod_served", func(t *testing.T) {
		prev := makeMayServeMock("prev", base.Add(time.Minute), map[string]string{"body.pod": "api-7c8d9f4b2b-x7k9p"}, nil, nil)
		own1 := makeMayServeMock("own-1", openStart.Add(1*time.Second), map[string]string{"body.pod": "api-7c8d9f4b2b-x7k9p"}, nil, nil)
		own2 := makeMayServeMock("own-2", openStart.Add(2*time.Second), map[string]string{"body.pod": "api-7c8d9f4b2b-x7k9p"}, nil, nil)
		own3 := makeMayServeMock("own-3", openStart.Add(3*time.Second), map[string]string{"body.pod": "api-9d4f2b5c6h-m4n2q"}, nil, nil)
		db := newMayServeTestStore(402, []*models.Mock{prev, own1, own2, own3}, []*models.Mock{own1, own2, own3}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, own1, []ClearIDEntry{{Field: "body.pod", Value: "api-1a2b3c4d5e-z9y8x"}}) {
			t.Fatalf("same-prefix K8s Deployment pod rollout MUST stay served")
		}
	})

	t.Run("user_noise_place_stays_exempt", func(t *testing.T) {
		prev := makeMayServeMock("prev", base.Add(time.Minute), map[string]string{"body.customer": "cust-24567"}, nil, nil)
		own1 := makeMayServeMock("own-1", openStart.Add(1*time.Second), map[string]string{"body.customer": "cust-24567"}, nil, nil)
		own2 := makeMayServeMock("own-2", openStart.Add(2*time.Second), map[string]string{"body.customer": "cust-24567"}, nil, nil)
		own3 := makeMayServeMock("own-3", openStart.Add(3*time.Second), map[string]string{"body.customer": "cust-88888"}, nil, nil)
		db := newMayServeTestStore(403, []*models.Mock{prev, own1, own2, own3}, []*models.Mock{own1, own2, own3}, openStart, openEnd, nil)
		cfg := MayServeConfig{
			DB:               db,
			Kind:             models.HTTP,
			Extract:          extractMayServeTestEntries,
			IsUserNoisePlace: func(field string) bool { return field == "body.customer" },
		}
		if !MayServe(cfg, own1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("explicit user noise place MUST stay exempt")
		}
	})

	t.Run("custbeside_masked_phone_with_nil_fakes_allows_A_refuses_C", func(t *testing.T) {
		meta := map[string]string{
			mocknoise.PIIMetadataKey:       "1",
			mocknoise.PIIFieldsMetadataKey: "phone: body.phone",
		}
		prev := makeMayServeMock("cb-prev", base.Add(time.Minute), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, meta, nil)
		own1 := makeMayServeMock("cb-own1", openStart.Add(1*time.Second), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, meta, nil)
		own2 := makeMayServeMock("cb-own2", openStart.Add(2*time.Second), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, meta, nil)
		own3 := makeMayServeMock("cb-own3", openStart.Add(3*time.Second), map[string]string{"body.customer": "cust-88888", "body.phone": "+1-555-0100"}, meta, nil)
		db := newMayServeTestStore(409, []*models.Mock{prev, own1, own2, own3}, []*models.Mock{own1, own2, own3}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, own1, []ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}, {Field: "body.phone", Value: "+1-555-9999"}}) {
			t.Fatalf("custbeside: recorded customer A with masked phone and nil DeliveredFakes MUST be allowed")
		}
		if MayServe(cfg, own1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}, {Field: "body.phone", Value: "+1-555-9999"}}) {
			t.Fatalf("custbeside: unrecorded customer C with masked phone and nil DeliveredFakes MUST be refused")
		}
	})

	t.Run("flags_short_numbers_dates_appstart_pause_incomplete_and_race", func(t *testing.T) {
		prev := makeMayServeMock("prev", base.Add(time.Minute), map[string]string{"body.flag": "true", "body.qty": "12", "body.date": "2026-12-29", "body.customer": "cust-24567"}, nil, nil)
		own1 := makeMayServeMock("own-1", openStart.Add(1*time.Second), map[string]string{"body.flag": "true", "body.qty": "12", "body.date": "2026-12-29", "body.customer": "cust-24567"}, nil, nil)
		own2 := makeMayServeMock("own-2", openStart.Add(2*time.Second), map[string]string{"body.flag": "true", "body.qty": "12", "body.date": "2026-12-29", "body.customer": "cust-24567"}, nil, nil)
		own3 := makeMayServeMock("own-3", openStart.Add(3*time.Second), map[string]string{"body.flag": "false", "body.qty": "99", "body.date": "2026-12-29", "body.customer": "cust-88888"}, nil, nil)
		db := newMayServeTestStore(404, []*models.Mock{prev, own1, own2, own3}, []*models.Mock{own1, own2, own3}, openStart, openEnd, nil)
		db.appNow = time.Date(2026, 12, 30, 10, 10, 0, 0, time.UTC)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, own1, []ClearIDEntry{
			{Field: "body.flag", Value: "false"},
			{Field: "body.qty", Value: "42"},
			{Field: "body.date", Value: "2026-12-30"},
			{Field: "body.customer", Value: "cust-24567"},
		}) {
			t.Fatalf("flag + <=4-digit number + moved date with same customer MUST be served")
		}

		// Before first test: never refuses even for stranger customer.
		beforeDB := newMayServeTestStore(405, []*models.Mock{prev, own1, own2, own3}, nil, time.Time{}, time.Time{}, nil)
		beforeDB.outside = true
		beforeDB.beforeFirstTest = true
		if !MayServe(MayServeConfig{DB: beforeDB, Kind: models.HTTP, Extract: extractMayServeTestEntries}, own1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("before first test (app start) MUST never refuse")
		}

		// Pause between tests: uses pause rule (2+ distinct & 1 in 2+ pauses).
		pauseDB := newMayServeTestStore(406, []*models.Mock{prev, own1, own2, own3}, nil, time.Time{}, time.Time{}, nil)
		pauseDB.outside = true
		pauseDB.sched = models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: base, End: base.Add(5 * time.Minute)},
			{TestCase: "t2", Start: openStart, End: openEnd},
		})
		if MayServe(MayServeConfig{DB: pauseDB, Kind: models.HTTP, Extract: extractMayServeTestEntries}, own1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("pause between tests with customer repeating across 2 tests MUST refuse stranger")
		}

		// Incomplete index: never refuses.
		incDB := newMayServeTestStore(407, []*models.Mock{prev, own1, own2, own3}, []*models.Mock{own1, own2, own3}, openStart, openEnd, nil)
		incDB.rangeWhole = false
		if !MayServe(MayServeConfig{DB: incDB, Kind: models.HTTP, Extract: extractMayServeTestEntries}, own1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("incomplete index MUST never refuse")
		}

		// Concurrent -race safety + WhenRestaged invalidation.
		metaMask := map[string]string{
			mocknoise.PIIMetadataKey:       "1",
			mocknoise.PIIFieldsMetadataKey: "phone: body.phone",
		}
		mP := makeMayServeMock("race-prev", base.Add(time.Minute), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, metaMask, nil)
		m1 := makeMayServeMock("race-a1", openStart.Add(1*time.Second), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, metaMask, nil)
		m2 := makeMayServeMock("race-a2", openStart.Add(2*time.Second), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, metaMask, nil)
		m3 := makeMayServeMock("race-b1", openStart.Add(3*time.Second), map[string]string{"body.customer": "cust-88888", "body.phone": "+1-555-0100"}, metaMask, nil)
		raceDB := newMayServeTestStore(408, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
		raceCfg := MayServeConfig{DB: raceDB, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if MayServe(raceCfg, m1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}, {Field: "body.phone", Value: "+1-555-9999"}}) {
					t.Errorf("concurrent stranger cust-99999 must be refused")
				}
				if !MayServe(raceCfg, m1, []ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}, {Field: "body.phone", Value: "+1-555-9999"}}) {
					t.Errorf("concurrent recorded cust-24567 must be allowed")
				}
			}()
		}
		wg.Wait()
		raceDB.triggerRestage(409, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, raceDB.ownMock, raceDB.mapped)
		if MayServe(raceCfg, m1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}, {Field: "body.phone", Value: "+1-555-9999"}}) {
			t.Fatalf("post-restage stranger cust-99999 must still be refused")
		}
	})

	// Cache keyed by mock Name (no *models.Mock pointers retained) and cleared
	// immediately when the open test window changes.
	t.Run("rpm_cache_keyed_by_name_and_cleared_on_test_change", func(t *testing.T) {
		metaMask := map[string]string{
			mocknoise.PIIMetadataKey:       "1",
			mocknoise.PIIFieldsMetadataKey: "phone: body.phone",
		}
		m1 := makeMayServeMock("cache-m1", openStart.Add(time.Second), map[string]string{"body.customer": "cust-24567", "body.phone": "+1-555-0100"}, metaMask, nil)
		db := newMayServeTestStore(410, []*models.Mock{m1}, []*models.Mock{m1}, openStart, openEnd, nil)
		r5 := NewLearnedMarkRule5Lookup(db, models.HTTP, nil, extractMayServeTestEntries, nil, nil)
		_ = r5.requestPlaceMatcherFor(m1)
		_ = r5.piiOnlyRequestPlaceMatcherFor(m1)

		cache := openOwnShapesCacheFor(db)
		if cache == nil {
			t.Fatal("expected openOwnShapesCache")
		}
		cache.mu.Lock()
		gotRPM, gotPII := len(cache.rpmByName), len(cache.piiOnlyRPMByName)
		cache.mu.Unlock()
		if gotRPM != 1 || gotPII != 1 {
			t.Fatalf("expected 1 cached entry in each name-keyed map, got rpm=%d pii=%d", gotRPM, gotPII)
		}

		// Slide to next test window: both matcher maps must clear before
		// inserting the next test's entry (no cross-test retention).
		nextStart := openEnd.Add(time.Minute)
		db.windowStart = nextStart
		db.windowEnd = nextStart.Add(10 * time.Minute)
		m2 := makeMayServeMock("cache-m2", nextStart.Add(time.Second), map[string]string{"body.customer": "cust-88888", "body.phone": "+1-555-0100"}, metaMask, nil)
		r5Next := NewLearnedMarkRule5Lookup(db, models.HTTP, nil, extractMayServeTestEntries, nil, nil)
		_ = r5Next.requestPlaceMatcherFor(m2)
		cache.mu.Lock()
		_, hasOldRPM := cache.rpmByName["cache-m1"]
		_, hasNewRPM := cache.rpmByName["cache-m2"]
		oldPIILen := len(cache.piiOnlyRPMByName)
		cache.mu.Unlock()
		if hasOldRPM || !hasNewRPM || oldPIILen != 0 {
			t.Fatalf("test-window change must clear prior test matchers: hasOldRPM=%v hasNewRPM=%v oldPIILen=%d", hasOldRPM, hasNewRPM, oldPIILen)
		}
	})

	// Blocker B1: format-preserving secret-redacted recording (keployRedaction
	// + anchored Mock.Noise literal, no keployPIIFields, no KEPLOY_REDACTED)
	// must allow the live secret while refusing an unmasked sibling stranger.
	t.Run("secret_redaction_anchored_literal_served_sibling_stranger_refused", func(t *testing.T) {
		redMeta := map[string]string{mocknoise.RedactionMetadataKey: "1"}
		redNoise := []string{"^sk_live_fake_a$"}
		mP := makeMayServeMock("red-prev", base.Add(time.Minute), map[string]string{"body.api_key": "sk_live_fake_a", "body.customer": "cust-24567"}, redMeta, redNoise)
		m1 := makeMayServeMock("red-open-1", openStart.Add(time.Second), map[string]string{"body.api_key": "sk_live_fake_a", "body.customer": "cust-24567"}, redMeta, redNoise)
		m2 := makeMayServeMock("red-open-2", openStart.Add(2*time.Second), map[string]string{"body.api_key": "sk_live_fake_a", "body.customer": "cust-24567"}, redMeta, redNoise)
		m3 := makeMayServeMock("red-open-3", openStart.Add(3*time.Second), map[string]string{"body.api_key": "sk_live_fake_b", "body.customer": "cust-78901"}, redMeta, []string{"^sk_live_fake_b$"})
		db := newMayServeTestStore(411, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}

		if !MayServe(cfg, m1, []ClearIDEntry{{Field: "body.api_key", Value: "sk_live_real"}, {Field: "body.customer", Value: "cust-24567"}}) {
			t.Fatalf("format-preserving secret-redacted api_key with matching customer MUST be served")
		}
		if MayServe(cfg, m1, []ClearIDEntry{{Field: "body.api_key", Value: "sk_live_real"}, {Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("unmasked sibling stranger cust-99999 alongside secret-redacted api_key MUST be refused")
		}
	})

	// Blocker B1 + 13:39 #3 / 13:41 #3: MayServe with protocol/envelope
	// keployPIIFields (PostgresV3, Pulsar payloadData, SQS MessageBody, Kafka
	// recordBatches) when delivered fakes are nil.
	t.Run("protocol_and_envelope_piifields_in_MayServe_nil_fakes", func(t *testing.T) {
		protoCases := []struct {
			name      string
			kind      models.Kind
			piiFields string
			maskField string
			recMask   string
			liveMask  string
		}{
			{"postgresv3", models.PostgresV3, "phone: postgresv3.contact", "contact", "+1-555-0100", "+1-555-9999"},
			{"pulsar_payloadData", models.Kind("Pulsar"), "phone: pulsar.payloadData.contact", "contact", "+1-555-0100", "+1-555-9999"},
			{"sqs_MessageBody", models.HTTP, "email: request.body.MessageBody.email", "email", "fake@example.com", "real@example.org"},
			{"kafka_recordBatches", models.KAFKA, "email: kafka.topics.0.partitions.0.recordBatches.0.records.0.value.email", "email", "fake@example.com", "real@example.org"},
		}
		for i, pc := range protoCases {
			t.Run(pc.name, func(t *testing.T) {
				meta := map[string]string{
					mocknoise.PIIMetadataKey:       "v1:mac",
					mocknoise.PIIFieldsMetadataKey: pc.piiFields,
				}
				mk := func(name string, ts time.Time, cust, masked string) *models.Mock {
					m := makeMayServeMock(name, ts, map[string]string{"customer": cust, pc.maskField: masked}, meta, nil)
					m.Kind = pc.kind
					return m
				}
				mP := mk("p-"+pc.name, base.Add(time.Minute), "cust-24567", pc.recMask)
				m1 := mk("o1-"+pc.name, openStart.Add(time.Second), "cust-24567", pc.recMask)
				m2 := mk("o2-"+pc.name, openStart.Add(2*time.Second), "cust-24567", pc.recMask)
				m3 := mk("o3-"+pc.name, openStart.Add(3*time.Second), "cust-78901", pc.recMask)
				db := newMayServeTestStore(uint64(420+i), []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
				cfg := MayServeConfig{DB: db, Kind: pc.kind, Extract: extractMayServeTestEntries}

				if !MayServe(cfg, m1, []ClearIDEntry{{Field: "customer", Value: "cust-24567"}, {Field: pc.maskField, Value: pc.liveMask}}) {
					t.Fatalf("%s: matching customer beside masked %s MUST be served with nil fakes", pc.name, pc.maskField)
				}
				if MayServe(cfg, m1, []ClearIDEntry{{Field: "customer", Value: "cust-99999"}, {Field: pc.maskField, Value: pc.liveMask}}) {
					t.Fatalf("%s: stranger customer beside masked %s MUST be refused", pc.name, pc.maskField)
				}
			})
		}
	})

	// Blocker B2: repeating cust-<uuidA> / cust-<uuidB> must ALSO refuse live
	// strangers with a different prefix ("vip-<uuidC>") or no UUID
	// ("cust-99999", "stranger-acct") in both open test and pause, while
	// single-test ownsess- stays allowed.
	t.Run("custuuid_diff_prefix_and_non_uuid_strangers_refused_open_and_pause", func(t *testing.T) {
		const (
			uuidA = "cust-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
			uuidB = "cust-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
			vipC  = "vip-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
		)
		mP := makeMayServeMock("b2-prev", base.Add(time.Minute), map[string]string{"body.customer": uuidA}, nil, nil)
		m1 := makeMayServeMock("b2-open-1", openStart.Add(time.Second), map[string]string{"body.customer": uuidA}, nil, nil)
		m2 := makeMayServeMock("b2-open-2", openStart.Add(2*time.Second), map[string]string{"body.customer": uuidA}, nil, nil)
		m3 := makeMayServeMock("b2-open-3", openStart.Add(3*time.Second), map[string]string{"body.customer": uuidB}, nil, nil)

		dbOpen := newMayServeTestStore(430, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
		cfgOpen := MayServeConfig{DB: dbOpen, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		for _, stranger := range []string{vipC, "cust-99999", "stranger-acct"} {
			if MayServe(cfgOpen, m1, []ClearIDEntry{{Field: "body.customer", Value: stranger}}) {
				t.Fatalf("open test: repeating cust-<uuid> must refuse stranger %q", stranger)
			}
		}

		// Pause across 2 tests/pauses: also refuses diff-prefix and non-UUID strangers.
		dbPause := newMayServeTestStore(431, []*models.Mock{mP, m1, m2, m3}, nil, time.Time{}, time.Time{}, nil)
		dbPause.outside = true
		dbPause.sched = models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: base, End: base.Add(5 * time.Minute)},
			{TestCase: "t2", Start: openStart, End: openEnd},
		})
		cfgPause := MayServeConfig{DB: dbPause, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		for _, stranger := range []string{vipC, "cust-99999", "stranger-acct"} {
			if MayServe(cfgPause, m1, []ClearIDEntry{{Field: "body.customer", Value: stranger}}) {
				t.Fatalf("pause: repeating cust-<uuid> across 2 tests must refuse stranger %q", stranger)
			}
		}

		// Single-test ownsess- (no earlier test): still served.
		dbOwn := newMayServeTestStore(432, []*models.Mock{m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
		cfgOwn := MayServeConfig{DB: dbOwn, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfgOwn, m1, []ClearIDEntry{{Field: "body.customer", Value: vipC}}) {
			t.Fatalf("single-test ownsess- (no earlier test) must remain served")
		}
	})

	// FA1: longer live list where candVals[0] is masked ("KEPLOY_REDACTED")
	// must NOT hide an extra unmasked live stranger in the list.
	t.Run("superset_list_masked_first_item_still_refuses_extra_stranger", func(t *testing.T) {
		mk := func(name string, ts time.Time, joined string) *models.Mock {
			return makeMayServeMock(name, ts, map[string]string{"body.tags[]": joined}, nil, nil)
		}
		mP := mk("fa1-prev", base.Add(time.Minute), "KEPLOY_REDACTED|cust-24567")
		m1 := mk("fa1-o1", openStart.Add(time.Second), "KEPLOY_REDACTED|cust-24567")
		m2 := mk("fa1-o2", openStart.Add(2*time.Second), "KEPLOY_REDACTED|cust-24567")
		m3 := mk("fa1-o3", openStart.Add(3*time.Second), "KEPLOY_REDACTED|cust-78901")
		db := newMayServeTestStore(433, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}

		liveSuperset := []ClearIDEntry{
			{Field: "body.tags[]", Value: "KEPLOY_REDACTED"},
			{Field: "body.tags[]", Value: "cust-24567"},
			{Field: "body.tags[]", Value: "cust-99999"},
		}
		if MayServe(cfg, m1, liveSuperset) {
			t.Fatalf("superset live list with KEPLOY_REDACTED at index 0 must still refuse extra stranger cust-99999")
		}
	})

	// FA2: SetLiveEntries clears stale hashes on a reused lookup when called
	// with empty or filtered entries.
	t.Run("SetLiveEntries_clears_stale_hashes_on_empty_call", func(t *testing.T) {
		m1 := makeMayServeMock("fa2-o1", openStart.Add(time.Second), map[string]string{"body.customer": "cust-24567"}, nil, nil)
		db := newMayServeTestStore(434, []*models.Mock{m1}, []*models.Mock{m1}, openStart, openEnd, nil)
		r5 := NewLearnedMarkRule5Lookup(db, models.HTTP, nil, extractMayServeTestEntries, nil, nil)
		r5.SetLiveEntries([]ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}})
		if len(r5.liveFieldHashes) == 0 {
			t.Fatal("expected populated liveFieldHashes")
		}
		r5.SetLiveEntries(nil)
		if len(r5.liveFieldHashes) != 0 {
			t.Fatalf("expected SetLiveEntries(nil) to clear liveFieldHashes, got %d", len(r5.liveFieldHashes))
		}
		r5.SetLiveEntries([]ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}})
		r5.SetLiveEntries([]ClearIDEntry{{Field: "", Value: "ignored"}})
		if len(r5.liveFieldHashes) != 0 {
			t.Fatalf("expected SetLiveEntries(empty-fields) to clear liveFieldHashes, got %d", len(r5.liveFieldHashes))
		}
	})

	// Lazy whole-set scan: evalStep2OpenTest checks open-test own shapes BEFORE
	// RangeRecordedSet so an open test with <2 distinct values performs 0
	// RangeRecordedSet scans.
	t.Run("lazy_whole_set_scan_skips_RangeRecordedSet_when_open_test_single_value", func(t *testing.T) {
		m1 := makeMayServeMock("lazy-o1", openStart.Add(time.Second), map[string]string{"body.customer": "cust-24567"}, nil, nil)
		db := newMayServeTestStore(436, []*models.Mock{m1}, []*models.Mock{m1}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, m1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("single-value open test must allow")
		}
		if got := db.rangeCalls.Load(); got != 0 {
			t.Fatalf("expected 0 RangeRecordedSet calls when open test has <2 distinct values, got %d", got)
		}

		// GAP #8: pause date-only diff must exit via isExemptBeforeStep1 with 0
		// cold recorded-set scans (never triggering whole-set build).
		mp := makeMayServeMock("lazy-gap-1", base.Add(time.Minute), map[string]string{"body.date": "2026-12-29", "body.customer": "cust-24567"}, nil, nil)
		dbGap := newMayServeTestStore(441, []*models.Mock{mp}, nil, time.Time{}, time.Time{}, nil)
		dbGap.outside = true
		dbGap.appNow = time.Date(2026, 12, 30, 10, 10, 0, 0, time.UTC)
		cfgGap := MayServeConfig{DB: dbGap, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfgGap, mp, []ClearIDEntry{{Field: "body.date", Value: "2026-12-30"}, {Field: "body.customer", Value: "cust-24567"}}) {
			t.Fatalf("pause date-only diff must stay served")
		}
		if got := dbGap.rangeCalls.Load(); got != 0 {
			t.Fatalf("expected 0 RangeRecordedSet calls on pause date-only diff, got %d", got)
		}
	})

	// 6D GAP #7: secret-only recording (anchored Mock.Noise literal without
	// keployPII/keployRedaction metadata, even with Spec.ReqBodyNoise) must
	// serve the live secret while refusing an unmasked sibling stranger.
	t.Run("secret_only_anchored_MockNoise_without_metadata_served_sibling_stranger_refused", func(t *testing.T) {
		mkSec := func(name string, ts time.Time, tok, cust string) *models.Mock {
			m := makeMayServeMock(name, ts, map[string]string{"body.api_key": tok, "body.customer": cust}, nil, []string{"^" + tok + "$"})
			m.Spec.ReqBodyNoise = map[string][]string{"body.api_key": nil, "body.customer": nil}
			return m
		}
		mP := mkSec("sec-prev", base.Add(time.Minute), "MASKED_SECRET_A_0001", "cust-24567")
		m1 := mkSec("sec-o1", openStart.Add(time.Second), "MASKED_SECRET_A_0001", "cust-24567")
		m2 := mkSec("sec-o2", openStart.Add(2*time.Second), "MASKED_SECRET_A_0001", "cust-24567")
		m3 := mkSec("sec-o3", openStart.Add(3*time.Second), "MASKED_SECRET_B_0002", "cust-78901")
		db := newMayServeTestStore(437, []*models.Mock{mP, m1, m2, m3}, []*models.Mock{m1, m2, m3}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}

		if !MayServe(cfg, m1, []ClearIDEntry{{Field: "body.api_key", Value: "real_live_secret_9999"}, {Field: "body.customer", Value: "cust-24567"}}) {
			t.Fatalf("secret-only anchored Mock.Noise without metadata MUST serve matching customer")
		}
		if MayServe(cfg, m1, []ClearIDEntry{{Field: "body.api_key", Value: "real_live_secret_9999"}, {Field: "body.customer", Value: "cust-99999"}}) {
			t.Fatalf("unmasked sibling stranger cust-99999 beside secret-only Mock.Noise MUST be refused")
		}
	})

	// 6D GAP #3 (:1185): a batch recording containing two distinct writes
	// [A(req_id 1), A(req_id 2)] in ONE mock counts per write (count=2 -> repeat),
	// so beside another recording [B] an unrecorded stranger C is refused.
	t.Run("batch_recording_two_writes_counts_per_write_and_refuses_stranger", func(t *testing.T) {
		batchExtract := func(m *models.Mock) []ClearIDEntry {
			if m == nil {
				return nil
			}
			raw := m.Spec.Metadata["batch_writes"]
			if raw == "" {
				return nil
			}
			var out []ClearIDEntry
			start := 0
			for i := 0; i <= len(raw); i++ {
				if i == len(raw) || raw[i] == ';' {
					part := raw[start:i]
					start = i + 1
					if part == "" {
						continue
					}
					for j := 0; j < len(part); j++ {
						if part[j] == ',' {
							out = append(out,
								ClearIDEntry{Field: "body.customer", Value: part[:j]},
								ClearIDEntry{Field: "body.req_id", Value: part[j+1:]},
							)
							break
						}
					}
				}
			}
			return out
		}
		mkBatch := func(name string, ts time.Time, writes string) *models.Mock {
			return makeMayServeMock(name, ts, nil, map[string]string{"batch_writes": writes}, nil)
		}
		mPrev := mkBatch("b-prev", base.Add(time.Minute), "cust-24567,req-0")
		mAA := mkBatch("b-open-aa", openStart.Add(time.Second), "cust-24567,req-1;cust-24567,req-2")
		mB := mkBatch("b-open-b", openStart.Add(2*time.Second), "cust-88888,req-3")
		db := newMayServeTestStore(438, []*models.Mock{mPrev, mAA, mB}, []*models.Mock{mAA, mB}, openStart, openEnd, nil)
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: batchExtract}

		if MayServe(cfg, mB, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}, {Field: "body.req_id", Value: "req-9"}}) {
			t.Fatalf("batch mock with 2 writes for cust-24567 + mock for cust-88888 MUST refuse stranger cust-99999")
		}
		if !MayServe(cfg, mAA, []ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}, {Field: "body.req_id", Value: "req-10"}}) {
			t.Fatalf("recorded cust-24567 with fresh req_id MUST remain served")
		}
	})

	// 6D GAP #4 (:1299): a pause-owned candidate (IsOutsideEveryTestRecording)
	// evaluated while a test is open follows the PAUSE rule (both directions:
	// refuses stranger against 2-pause repeating A/B including bare UUID, even
	// when the open test has 0 or 1 own mock; allows single-pause app-made IDs,
	// single-value heartbeats, and recorded A).
	t.Run("pause_candidate_while_open_test_uses_pause_rule_both_directions", func(t *testing.T) {
		p1 := base.Add(-20 * time.Minute)
		p2 := base.Add(-5 * time.Minute)
		sched := models.NewWindowSchedule([]models.TestWindow{
			{TestCase: "t1", Start: base.Add(-30 * time.Minute), End: base.Add(-25 * time.Minute)},
			{TestCase: "t2", Start: base.Add(-15 * time.Minute), End: base.Add(-10 * time.Minute)},
			{TestCase: "t3", Start: openStart, End: openEnd},
		})

		// Refuse direction (cust-24567/cust-88888 + bare UUIDs repeating across 2 pauses),
		// even with 1 own mock in the open test.
		const (
			bareA = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
			bareB = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
			bareC = "c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"
		)
		mp1 := makeMayServeMock("p-1a", p1.Add(time.Second), map[string]string{"body.customer": "cust-24567", "body.req_id": bareA, "body.pod": "hb-1"}, nil, nil)
		mp2 := makeMayServeMock("p-1b", p1.Add(2*time.Second), map[string]string{"body.customer": "cust-88888", "body.req_id": bareB, "body.pod": "hb-1"}, nil, nil)
		mp3 := makeMayServeMock("p-2a", p2.Add(time.Second), map[string]string{"body.customer": "cust-24567", "body.req_id": bareA, "body.pod": "hb-1"}, nil, nil)
		own1 := makeMayServeMock("open-1", openStart.Add(time.Second), map[string]string{"body.customer": "cust-24567", "body.req_id": bareA, "body.pod": "hb-1"}, nil, nil)

		db := newMayServeTestStore(439, []*models.Mock{mp1, mp2, mp3, own1}, []*models.Mock{own1}, openStart, openEnd, nil)
		db.outsideMock = map[string]bool{mp1.Name: true, mp2.Name: true, mp3.Name: true}
		db.sched = sched
		cfg := MayServeConfig{DB: db, Kind: models.HTTP, Extract: extractMayServeTestEntries}

		if MayServe(cfg, mp1, []ClearIDEntry{{Field: "body.customer", Value: "cust-99999"}, {Field: "body.req_id", Value: bareA}, {Field: "body.pod", Value: "hb-1"}}) {
			t.Fatalf("pause candidate during open test MUST refuse stranger cust-99999 against 2-pause repeating A/B")
		}
		if MayServe(cfg, mp1, []ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}, {Field: "body.req_id", Value: bareC}, {Field: "body.pod", Value: "hb-1"}}) {
			t.Fatalf("pause candidate during open test MUST refuse stranger bare UUID against 2-pause repeating bare UUIDs")
		}
		// Allow direction: single-value heartbeat change and recorded A stay allowed.
		if !MayServe(cfg, mp1, []ClearIDEntry{{Field: "body.customer", Value: "cust-24567"}, {Field: "body.req_id", Value: bareA}, {Field: "body.pod", Value: "hb-2"}}) {
			t.Fatalf("pause candidate during open test MUST allow single-value heartbeat change when customer matches")
		}

		// Allow direction: single-pause fresh IDs (never repeat across 2 pauses) stay served.
		sp1 := makeMayServeMock("sp-1", p1.Add(time.Second), map[string]string{"body.customer": "job-a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"}, nil, nil)
		sp2 := makeMayServeMock("sp-2", p2.Add(time.Second), map[string]string{"body.customer": "job-b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"}, nil, nil)
		dbSingle := newMayServeTestStore(440, []*models.Mock{sp1, sp2}, nil, openStart, openEnd, nil)
		dbSingle.outsideMock = map[string]bool{sp1.Name: true, sp2.Name: true}
		dbSingle.sched = sched
		cfgSingle := MayServeConfig{DB: dbSingle, Kind: models.HTTP, Extract: extractMayServeTestEntries}
		if !MayServe(cfgSingle, sp1, []ClearIDEntry{{Field: "body.customer", Value: "job-c3d4e5f6-a7b8-4c9d-8e0f-2a3b4c5d6e7f"}}) {
			t.Fatalf("pause candidate with per-pause unique IDs MUST remain served during open test")
		}
	})

	// 6D GAP #12 (:1543): a learned mark on a measured value (elapsed_ms: 2->3)
	// or timestamp/date must classify as LearnedMarkUnmarkedMatch (not OnlyByMark)
	// so Rule 2 does not block it behind a consumed recording.
	t.Run("learned_mark_on_measured_or_timestamp_stays_unmarked_match", func(t *testing.T) {
		rec := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-24567"},
			{Field: "body.elapsed_ms", Value: "2"},
		}
		live := []ClearIDEntry{
			{Field: "body.customer", Value: "cust-24567"},
			{Field: "body.elapsed_ms", Value: "3"},
		}
		marks := map[string][]string{"body.elapsed_ms": nil}
		kind, used := ClassifyLearnedMarkMatchDetailed(live, rec, marks, nil, nil, nil)
		if kind != LearnedMarkUnmarkedMatch || len(used) != 0 {
			t.Fatalf("measured diff under learned mark MUST classify as LearnedMarkUnmarkedMatch, got (%v, %v)", kind, used)
		}
	})
}

type partialVisitedRangerStore struct {
	*mayServeTestStore
}

func (s *partialVisitedRangerStore) RangeRecordedSetRequestsOnly(_ MockMemDb, _ models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) (bool, error) {
	if len(s.allMocks) > 0 {
		m := s.allMocks[0]
		_ = visit(m.Name, func() (*models.Mock, error) { return m, nil })
	}
	return false, nil
}

func TestMayServe_EmptyRangerFallsBackToInMemShapeMocks(t *testing.T) {
	base := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	p1 := base.Add(-20 * time.Minute)
	p2 := base.Add(-5 * time.Minute)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "t1", Start: base.Add(-30 * time.Minute), End: base.Add(-25 * time.Minute)},
		{TestCase: "t2", Start: base.Add(-15 * time.Minute), End: base.Add(-10 * time.Minute)},
	})

	m1 := makeMayServeMock("p1-w1", p1.Add(time.Second), map[string]string{"body.customer": "worker-1", "body.req_id": "giant-diff-00001"}, nil, nil)
	m2 := makeMayServeMock("p1-w2", p1.Add(2*time.Second), map[string]string{"body.customer": "worker-2", "body.req_id": "giant-diff-00002"}, nil, nil)
	m3 := makeMayServeMock("p2-w1", p2.Add(time.Second), map[string]string{"body.customer": "worker-1", "body.req_id": "giant-diff-00003"}, nil, nil)
	all := []*models.Mock{m1, m2, m3}
	liveWrong := []ClearIDEntry{{Field: "body.customer", Value: "worker-2"}, {Field: "body.req_id", Value: "giant-diff-00010"}}

	t.Run("empty_ranger_no_source_falls_back_to_shapeMocks_and_matches_disk_parity", func(t *testing.T) {
		// Disk arm: rangeWhole=true
		diskDB := newMayServeTestStore(501, all, nil, time.Time{}, time.Time{}, nil)
		diskDB.outside = true
		diskDB.sched = sched
		diskCfg := MayServeConfig{DB: diskDB, Kind: models.HTTP, ShapeMocks: all, Extract: extractMayServeTestEntries}
		if MayServe(diskCfg, m1, liveWrong) {
			t.Fatalf("disk arm: wrong worker-2 against worker-1 candidate MUST be refused")
		}

		// Mem arm: implements RecordedSetRequestsOnlyRanger (like RAM-only
		// MockManager without SetRecordedOfKind/SetRecordedAll) returning
		// (false, nil) with 0 visits -> MUST fall back to ShapeMocks.
		memDB := newMayServeTestStore(502, all, nil, time.Time{}, time.Time{}, nil)
		memDB.outside = true
		memDB.sched = sched
		memDB.rangeWhole = false
		memCfg := MayServeConfig{DB: memDB, Kind: models.HTTP, ShapeMocks: all, Extract: extractMayServeTestEntries}
		if MayServe(memCfg, m1, liveWrong) {
			t.Fatalf("mem arm with empty ranger (no source): MUST fall back to ShapeMocks and refuse wrong worker-2")
		}
		if !MayServe(memCfg, m1, []ClearIDEntry{{Field: "body.customer", Value: "worker-1"}, {Field: "body.req_id", Value: "giant-diff-00010"}}) {
			t.Fatalf("mem arm with empty ranger: matching worker-1 MUST be served")
		}
	})

	t.Run("genuine_ranger_error_remains_incomplete_and_never_refuses", func(t *testing.T) {
		errDB := newMayServeTestStore(503, all, nil, time.Time{}, time.Time{}, nil)
		errDB.outside = true
		errDB.sched = sched
		errDB.rangeErr = errors.New("simulated disk read error")
		cfg := MayServeConfig{DB: errDB, Kind: models.HTTP, ShapeMocks: all, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, m1, liveWrong) {
			t.Fatalf("genuine ranger error MUST remain incomplete and never refuse")
		}
	})

	t.Run("partial_visited_ranger_remains_incomplete_and_never_refuses", func(t *testing.T) {
		baseDB := newMayServeTestStore(504, all, nil, time.Time{}, time.Time{}, nil)
		baseDB.outside = true
		baseDB.sched = sched
		baseDB.rangeWhole = false
		partialDB := &partialVisitedRangerStore{mayServeTestStore: baseDB}
		cfg := MayServeConfig{DB: partialDB, Kind: models.HTTP, ShapeMocks: all, Extract: extractMayServeTestEntries}
		if !MayServe(cfg, m1, liveWrong) {
			t.Fatalf("partial scan (visited >0 then whole=false) MUST remain incomplete and never refuse")
		}
	})
}
