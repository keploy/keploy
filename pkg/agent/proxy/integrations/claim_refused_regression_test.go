package integrations

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

// TestClaimRefusedByGate verifies that MayServeWithReason and
// ClaimNextOrderedDetailed never return a false shape-wide refusal when another
// sibling in the shape may still serve the live call via:
//   - B1: non-literal Mock.Noise regexes or escaped trailing dollar ("^secret-.*$", "^fake-cust-b\\$")
//     that are dropped by mocknoise.NewRequestPlaceMatcherWithOptions(IgnoreMockNoise: true)
//     and therefore must NOT clear fallback masking proof checks.
//   - B2: prefix-only keployPIIFields entries (e.g. "email: body.", "email: request.body.")
//     that mocknoise marks piiTruncated=true.
//   - B3: masked/blanked siblings where the recorded field value is empty ("") or omitted
//     under whole-request unclear masking ("keployPII: blanked").
//   - B4: Step 1 composite inbound pairs delimited by '-', '_', '.', or '@'
//     (handled by dynamicval.isInboundCompositeDelim).
func TestClaimRefusedByGate(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	kind := models.Kind("Memcached")

	buildPauseClaim := func(
		t *testing.T,
		shape string,
		mocks []*models.Mock,
		inIdx *dynamicval.KnownSet,
		extract func(*models.Mock) []ClearIDEntry,
		live []ClearIDEntry,
	) (MayServeConfig, *ShapeBucketIndex, ShapeBucketQueryResult, ShapeBucketQueryOpts, map[string]*models.Mock) {
		t.Helper()
		byName := make(map[string]*models.Mock, len(mocks))
		for _, m := range mocks {
			byName[m.Name] = m
		}
		baseDB := newRAMOnlyEmptyRangerStore(70001, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx}
		idx, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
			Kind:    kind,
			IsWrite: true,
			Shape:   shape,
			Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
				for _, m := range mocks {
					if !visit(m) {
						break
					}
				}
				return nil
			},
			Extract: func(_ *models.Mock) ShapeBucketExtracted {
				return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
			},
		})
		if err != nil || !idx.Complete {
			t.Fatalf("%s: build index: err=%v complete=%v", shape, err, idx.Complete)
		}
		qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}
		qRes := idx.Query(nil, qOpts)
		cfg := MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   func(*models.Mock) string { return shape },
			Extract:    extract,
		}
		return cfg, idx, qRes, qOpts, byName
	}

	t.Run("B1_non_literal_noise_regex_and_escaped_dollar_do_not_clear_mask_proof", func(t *testing.T) {
		cases := []struct {
			name  string
			noise []string
		}{
			{"wildcard_regex", []string{"^secret-.*$"}},
			{"capture_group_regex", []string{"^(.*)$"}},
			{"escaped_trailing_dollar", []string{`^fake-cust-b\$`}},
		}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "customer", Value: m.Spec.Metadata["customer"]},
				{Field: "email", Value: m.Spec.Metadata["email"]},
			}
		}
		live := []ClearIDEntry{
			{Field: "customer", Value: "cust-stranger"},
			{Field: "email", Value: "a@x.test"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{
					Kind: kind, Name: "b1-m1-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a", "email": "a@x.test"},
					},
				}
				m2 := &models.Mock{
					Kind: kind, Name: "b1-m2-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(7 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a", "email": "b@x.test"},
					},
				}
				m3 := &models.Mock{
					Kind: kind, Name: "b1-m3-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
						Metadata: map[string]string{
							"customer":        "fake-cust-b",
							"email":           "c@x.test",
							"keployPIINoise":  "1",
							"keployRedaction": "v1",
							"keployPIIFields": "email: email, and more",
						},
					},
					Noise: tc.noise,
				}
				mocks := []*models.Mock{m1, m2, m3}
				cfg, _, _, _, _ := buildPauseClaim(t, "shape:b1:"+tc.name, mocks, nil, extract, live)
				allowed, shapeWide := MayServeWithReason(cfg, m1, live)
				if allowed || shapeWide {
					t.Fatalf("B1 (%s): MayServeWithReason(m1) got (allowed=%v, shapeWide=%v); want (false, false)", tc.name, allowed, shapeWide)
				}
			})
		}
	})

	t.Run("B2_prefix_only_truncated_pii_fields_disables_shape_wide", func(t *testing.T) {
		cases := []struct {
			name      string
			piiFields string
		}{
			{"body_dot", "email: body."},
			{"request_body_dot", "email: request.body."},
		}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{
				{Field: "customer", Value: m.Spec.Metadata["customer"]},
				{Field: "email", Value: m.Spec.Metadata["email"]},
			}
		}
		live := []ClearIDEntry{
			{Field: "customer", Value: "cust-stranger"},
			{Field: "email", Value: "a@x.test"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{
					Kind: kind, Name: "b2-m1-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a", "email": "a@x.test"},
					},
				}
				m2 := &models.Mock{
					Kind: kind, Name: "b2-m2-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(7 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a", "email": "b@x.test"},
					},
				}
				m3 := &models.Mock{
					Kind: kind, Name: "b2-m3-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
						Metadata: map[string]string{
							"customer":        "cust-b",
							"email":           "c@x.test",
							"keployPII":       "v1",
							"keployPIIFields": tc.piiFields,
						},
					},
				}
				mocks := []*models.Mock{m1, m2, m3}
				cfg, _, _, _, _ := buildPauseClaim(t, "shape:b2:"+tc.name, mocks, nil, extract, live)
				allowed, shapeWide := MayServeWithReason(cfg, m1, live)
				if allowed || shapeWide {
					t.Fatalf("B2 (%s): MayServeWithReason(m1) got (allowed=%v, shapeWide=%v); want (false, false)", tc.name, allowed, shapeWide)
				}
			})
		}
	})

	t.Run("B3_empty_or_omitted_masked_field_does_not_stop_claim_before_masked_sibling", func(t *testing.T) {
		cases := []struct {
			name     string
			m3Meta   map[string]string
			omitCust bool
		}{
			{
				name: "empty_value_explicit_pii_field",
				m3Meta: map[string]string{
					"customer":        "",
					"email":           "c@x.test",
					"keployPII":       "v1",
					"keployPIIFields": "pii: customer",
				},
			},
			{
				name: "empty_value_whole_req_blanked",
				m3Meta: map[string]string{
					"customer":  "",
					"email":     "c@x.test",
					"keployPII": "blanked",
				},
			},
			{
				name: "omitted_field_whole_req_blanked",
				m3Meta: map[string]string{
					"email":     "c@x.test",
					"keployPII": "blanked",
				},
				omitCust: true,
			},
		}
		live := []ClearIDEntry{
			{Field: "customer", Value: "cust-stranger"},
			{Field: "email", Value: "c@x.test"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				extract := func(m *models.Mock) []ClearIDEntry {
					out := make([]ClearIDEntry, 0, 2)
					if v, ok := m.Spec.Metadata["customer"]; ok || !tc.omitCust {
						out = append(out, ClearIDEntry{Field: "customer", Value: v})
					}
					if v, ok := m.Spec.Metadata["email"]; ok {
						out = append(out, ClearIDEntry{Field: "email", Value: v})
					}
					return out
				}
				m1 := &models.Mock{
					Kind: kind, Name: "b3-m1-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a", "email": "a@x.test"},
					},
				}
				m2 := &models.Mock{
					Kind: kind, Name: "b3-m2-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(7 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a", "email": "b@x.test"},
					},
				}
				m3 := &models.Mock{
					Kind: kind, Name: "b3-m3-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
						Metadata:         tc.m3Meta,
					},
				}
				m4 := &models.Mock{
					Kind: kind, Name: "b3-m4-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2*time.Minute + 2*time.Second),
						Metadata:         map[string]string{"customer": "cust-b", "email": "d@x.test"},
					},
				}
				mocks := []*models.Mock{m1, m2, m3, m4}
				cfg, idx, qRes, qOpts, byName := buildPauseClaim(t, "shape:b3:"+tc.name, mocks, nil, extract, live)

				if !MayServe(cfg, m3, live) {
					t.Fatalf("B3 (%s): precondition failed: MayServe(m3) = false; want true", tc.name)
				}
				allowed1, wide1 := MayServeWithReason(cfg, m1, live)
				if allowed1 || wide1 {
					t.Fatalf("B3 (%s): MayServeWithReason(m1) got (allowed=%v, shapeWide=%v); want (false, false)", tc.name, allowed1, wide1)
				}
				res, err := idx.ClaimNextOrderedDetailed(
					context.Background(), qRes.BucketSig, nil, qOpts,
					ShapeBucketClaimOpts{MaxLooks: 64}, nil,
					func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						ok, wide := MayServeWithReason(cfg, byName[name], live)
						if !ok {
							if wide {
								return ShapeBucketClaimRefusedByGate, nil
							}
							return ShapeBucketClaimSkipCaller, nil
						}
						return ShapeBucketClaimWon, nil
					},
				)
				if err != nil || !res.Won || idx.RecName(res.RecIdx) != m3.Name {
					t.Fatalf("B3 (%s): ClaimNextOrderedDetailed got err=%v won=%v rec=%q outcome=%d; want win %q",
						tc.name, err, res.Won, idx.RecName(res.RecIdx), res.Outcome, m3.Name)
				}
			})
		}
	})

	t.Run("B4_inbound_composite_delimiters_do_not_stop_claim_before_step1_sibling", func(t *testing.T) {
		cases := []struct {
			name    string
			recVal  string
			liveVal string
		}{
			{"dash", "order-A10001", "order-B20002"},
			{"underscore", "user_A10001", "user_B20002"},
			{"dot", "item.A10001", "item.B20002"},
			{"at_sign", "A10001@example.com", "B20002@example.com"},
		}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m1 := &models.Mock{
					Kind: kind, Name: "b4-m1-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a"},
					},
				}
				m2 := &models.Mock{
					Kind: kind, Name: "b4-m2-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(7 * time.Minute),
						Metadata:         map[string]string{"customer": "cust-a"},
					},
				}
				m3 := &models.Mock{
					Kind: kind, Name: "b4-m3-" + tc.name,
					Spec: models.MockSpec{
						ReqTimestampMock: t0.Add(2*time.Minute + time.Second),
						Metadata:         map[string]string{"customer": tc.recVal},
					},
				}
				mocks := []*models.Mock{m1, m2, m3}
				inIdx := dynamicval.NewKnownSet()
				inIdx.AddInbound(tc.recVal)
				inIdx.AddInboundPair("A10001", "B20002")
				inIdx.Freeze()
				live := []ClearIDEntry{{Field: "customer", Value: tc.liveVal}}
				cfg, idx, qRes, qOpts, byName := buildPauseClaim(t, "shape:b4:"+tc.name, mocks, inIdx, extract, live)

				if !MayServe(cfg, m3, live) {
					t.Fatalf("B4 (%s): precondition failed: MayServe(m3) = false; want true", tc.name)
				}
				allowed1, wide1 := MayServeWithReason(cfg, m1, live)
				if allowed1 || wide1 {
					t.Fatalf("B4 (%s): MayServeWithReason(m1) got (allowed=%v, shapeWide=%v); want (false, false)", tc.name, allowed1, wide1)
				}
				res, err := idx.ClaimNextOrderedDetailed(
					context.Background(), qRes.BucketSig, nil, qOpts,
					ShapeBucketClaimOpts{MaxLooks: 64}, nil,
					func(_ uint32, name string, _ ShapeBucketRecMeta) (ShapeBucketClaimStatus, error) {
						ok, wide := MayServeWithReason(cfg, byName[name], live)
						if !ok {
							if wide {
								return ShapeBucketClaimRefusedByGate, nil
							}
							return ShapeBucketClaimSkipCaller, nil
						}
						return ShapeBucketClaimWon, nil
					},
				)
				if err != nil || !res.Won || idx.RecName(res.RecIdx) != m3.Name {
					t.Fatalf("B4 (%s): ClaimNextOrderedDetailed got err=%v won=%v rec=%q outcome=%d; want win %q",
						tc.name, err, res.Won, idx.RecName(res.RecIdx), res.Outcome, m3.Name)
				}
			})
		}
	})
}
