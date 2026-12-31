package integrations

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/models"
)

// TestClaimRefusedByGate_Shortcut1802SupplementalEdges exercises boundary cases
// of the whole-shape shortcut principle beyond the 5 mirror runs and 500-round
// parity suite:
//   - Truly zero-entry blanked sibling (len(entries)==0) with shapeKeyFn.
//   - Combined >256 special values split across inbound pairs (150) and
//     delivered fakes (110).
//   - Unknown masking metadata key ("keployCustomMask") fails closed, while
//     real enterprise "keployPII: v1:<hmac>" with anchored proof stays wide.
//   - Dashed <-> dashless UUID inbound pair substring matching plus KnownSet
//     EqualFrozen / MergeOutsideFrom / Reset lifecycle.
func TestClaimRefusedByGate_Shortcut1802SupplementalEdges(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.Kind("Memcached")
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})

	t.Run("zero_entry_blanked_sibling_disables_shortcut", func(t *testing.T) {
		m1 := &models.Mock{Kind: kind, Name: "ze-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m2 := &models.Mock{Kind: kind, Name: "ze-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m3 := &models.Mock{Kind: kind, Name: "ze-3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		blank := &models.Mock{Kind: kind, Name: "ze-blank", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + 2*time.Second), Metadata: map[string]string{"keployPII": "blanked"}}}
		mocks := []*models.Mock{m1, m2, m3, blank}

		extract := func(m *models.Mock) []ClearIDEntry {
			c := m.Spec.Metadata["customer"]
			if c == "" {
				return nil
			}
			return []ClearIDEntry{{Field: "customer", Value: c}}
		}
		shapeKeyFn := func(*models.Mock) string { return "shape:zero-entry-blank" }
		live := []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}}

		baseDB := newRAMOnlyEmptyRangerStore(59001, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		allowed, wide := MayServeWithReason(MayServeConfig{
			DB: db, Kind: kind, ShapeMocks: mocks, ShapeKey: shapeKeyFn, Extract: extract,
		}, m1, live)
		if allowed || wide {
			t.Fatalf("zero-entry blanked sibling: got (allowed=%v, shapeWide=%v); want (false, false)", allowed, wide)
		}
	})

	t.Run("combined_inbound_plus_fakes_over_256_disables_shortcut", func(t *testing.T) {
		m1 := &models.Mock{Kind: kind, Name: "comb-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m2 := &models.Mock{Kind: kind, Name: "comb-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a"}}}
		m3 := &models.Mock{Kind: kind, Name: "comb-3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b"}}}
		mocks := []*models.Mock{m1, m2, m3}

		inIdx := dynamicval.NewKnownSet()
		for i := 0; i < 150; i++ {
			inIdx.AddInboundPair(fmt.Sprintf("REC-IN-%04d", i), fmt.Sprintf("LIV-IN-%04d", i))
		}
		inIdx.Freeze()

		fakes := mocknoise.NewDeliveredFakes()
		lits := make([]string, 0, 110)
		for i := 0; i < 110; i++ {
			lits = append(lits, fmt.Sprintf("fakeval-%04d@example.com", i))
		}
		fakes.AddEntry(mocknoise.DeliveredFakeEntry{Literals: lits})

		baseDB := newRAMOnlyEmptyRangerStore(59002, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &shortcutParityPauseStore{
			claimGateTestStore: &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2, inbound: inIdx},
			fakes:              fakes,
		}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "customer", Value: m.Spec.Metadata["customer"]}}
		}
		allowed, wide := MayServeWithReason(MayServeConfig{
			DB: db, Kind: kind, ShapeMocks: mocks,
			ShapeKey: func(*models.Mock) string { return "shape:comb-260" },
			Extract:  extract,
		}, m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}})
		if allowed || wide {
			t.Fatalf("combined 150 inbound + 110 fakes (>256): got (allowed=%v, shapeWide=%v); want (false, false)", allowed, wide)
		}
	})

	t.Run("unknown_mask_key_fails_closed_and_v1_hmac_with_proof_stays_wide", func(t *testing.T) {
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

		// Case 1: unknown metadata key "keployCustomMask" must fail closed.
		m1 := &models.Mock{Kind: kind, Name: "uk-1", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a", "email": "a@x.test"}}}
		m2 := &models.Mock{Kind: kind, Name: "uk-2", Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a", "email": "b@x.test"}}}
		m3 := &models.Mock{Kind: kind, Name: "uk-3", Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b", "email": "c@x.test", "keployCustomMask": "v1"}}}
		mocks1 := []*models.Mock{m1, m2, m3}
		baseDB1 := newRAMOnlyEmptyRangerStore(59003, true, time.Time{})
		baseDB1.restage(nil, nil, mocks1, true, time.Time{}, sched)
		db1 := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB1, reached: 2}
		allowed1, wide1 := MayServeWithReason(MayServeConfig{
			DB: db1, Kind: kind, ShapeMocks: mocks1,
			ShapeKey: func(*models.Mock) string { return "shape:uk-key" },
			Extract:  extract,
		}, m1, live)
		if allowed1 || wide1 {
			t.Fatalf("unknown mask key: got (allowed=%v, shapeWide=%v); want (false, false)", allowed1, wide1)
		}

		// Case 2: real enterprise "keployPII: v1:<hmac>" with anchored proof keeps clear customer wide.
		e1 := &models.Mock{Kind: kind, Name: "ent-1", Noise: []string{`^a@x\.test$`}, Spec: models.MockSpec{ReqTimestampMock: t0.Add(2 * time.Minute), Metadata: map[string]string{"customer": "cust-a", "email": "a@x.test", "keployPII": "v1:deadbeef01", "keployPIINoise": "1", "keployPIIFields": "email: email"}}}
		e2 := &models.Mock{Kind: kind, Name: "ent-2", Noise: []string{`^b@x\.test$`}, Spec: models.MockSpec{ReqTimestampMock: t0.Add(7 * time.Minute), Metadata: map[string]string{"customer": "cust-a", "email": "b@x.test", "keployPII": "v1:deadbeef01", "keployPIINoise": "1", "keployPIIFields": "email: email"}}}
		e3 := &models.Mock{Kind: kind, Name: "ent-3", Noise: []string{`^c@x\.test$`}, Spec: models.MockSpec{ReqTimestampMock: t0.Add(2*time.Minute + time.Second), Metadata: map[string]string{"customer": "cust-b", "email": "c@x.test", "keployPII": "v1:deadbeef01", "keployPIINoise": "1", "keployPIIFields": "email: email"}}}
		mocks2 := []*models.Mock{e1, e2, e3}
		baseDB2 := newRAMOnlyEmptyRangerStore(59004, true, time.Time{})
		baseDB2.restage(nil, nil, mocks2, true, time.Time{}, sched)
		db2 := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB2, reached: 2}
		allowed2, wide2 := MayServeWithReason(MayServeConfig{
			DB: db2, Kind: kind, ShapeMocks: mocks2,
			ShapeKey: func(*models.Mock) string { return "shape:ent-v1-hmac" },
			Extract:  extract,
		}, e1, live)
		if allowed2 || !wide2 {
			t.Fatalf("enterprise v1:<hmac> with anchored proof: got (allowed=%v, shapeWide=%v); want (false, true)", allowed2, wide2)
		}
	})

	t.Run("known_set_inbound_live_uuid_merge_equal_reset", func(t *testing.T) {
		const (
			uRec     = "33333333-3333-3333-3333-333333333333"
			uLive    = "44444444-4444-4444-4444-444444444444"
			uLiveRaw = "44444444444444444444444444444444"
		)
		a := dynamicval.NewKnownSet()
		a.AddInboundPair(uRec, uLive)
		a.AddInboundPair("alice", "bob") // weak pair: exact match only
		if !a.LiveContainsInboundLive("pfx-" + uLiveRaw + "-sfx") {
			t.Fatal("mutable KnownSet missed dashless UUID counterpart")
		}
		if !a.LiveContainsInboundLive("bob") {
			t.Fatal("mutable KnownSet missed exact weak inbound live token")
		}
		if a.LiveContainsInboundLive("pfx-bob-sfx") {
			t.Fatal("mutable KnownSet matched weak inbound live token as substring")
		}
		a.Freeze()

		b := dynamicval.NewKnownSet()
		b.MergeOutsideFrom(a)
		b.Freeze()
		if !b.EqualFrozen(a) {
			t.Fatal("MergeOutsideFrom did not preserve EqualFrozen inbound live state")
		}
		if !b.LiveContainsInboundLive("pfx-" + uLiveRaw + "-sfx") {
			t.Fatal("frozen merged KnownSet missed dashless UUID counterpart")
		}

		c := dynamicval.NewKnownSet()
		c.AddInboundPair(uRec, uLive)
		c.Reset()
		if c.LiveContainsInboundLive(uLive) {
			t.Fatal("Reset did not clear inboundLive entries")
		}
	})
}

// TestClaimRefusedByGate_S1BlankedSiblingNilOrEmptyShapeKey reproduces S-1 from
// design spec (plus L-1 falsy keployPIINoise and
// L-3 oversized liveVal):
//   - ShapeKey: nil with a zero-entry blanked sibling m4 must return
//     (allowed=false, shapeWide=false) on m1 so ClaimNextOrderedDetailed serves
//     m4 in parity with the full scan (never refusing the shape on look 1).
//   - ShapeKey: nil with an omitted-field blanked sibling m4 (extracting only
//     body.other) must likewise return (allowed=false, shapeWide=false) on m1
//     and serve m4.
//   - Non-nil ShapeKey returning "" on blanked sibling m4 must likewise disable
//     shapeWide and serve m4.
func TestClaimRefusedByGate_S1BlankedSiblingNilOrEmptyShapeKey(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	kind := models.HTTP
	sched := models.NewWindowSchedule([]models.TestWindow{
		{TestCase: "test-1", Start: t0, End: t0.Add(time.Minute)},
		{TestCase: "test-2", Start: t0.Add(5 * time.Minute), End: t0.Add(6 * time.Minute)},
	})
	qOpts := ShapeBucketQueryOpts{HasCurPause: true, CurPause: 1, PresentPauseOnly: true}

	makeHTTPMock := func(name string, ts time.Time, meta map[string]string) *models.Mock {
		return &models.Mock{
			Kind: kind,
			Name: name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				Metadata:         meta,
				HTTPReq: &models.HTTPReq{
					Method: models.Method("POST"),
					URL:    "http://svc.local/orders",
				},
			},
		}
	}

	cases := []struct {
		name       string
		m4Meta     map[string]string
		shapeKeyFn func(*models.Mock) string
	}{
		{
			name:       "nil_shape_key_zero_entry_blanked_sibling",
			m4Meta:     map[string]string{"keployPII": "blanked"},
			shapeKeyFn: nil,
		},
		{
			name:       "nil_shape_key_omitted_field_blanked_sibling",
			m4Meta:     map[string]string{"other": "ok", "keployPII": "blanked"},
			shapeKeyFn: nil,
		},
		{
			name: "nil_shape_key_omitted_field_v1_pii_fields_sibling",
			m4Meta: map[string]string{
				"other":           "ok",
				"keployPII":       "v1:deadbeef01",
				"keployPIIFields": "customer: body.customer",
			},
			shapeKeyFn: nil,
		},
		{
			name:   "empty_shape_key_zero_entry_blanked_sibling",
			m4Meta: map[string]string{"keployPII": "blanked"},
			shapeKeyFn: func(m *models.Mock) string {
				if m.Name == "s1-m4" {
					return ""
				}
				return "http:POST:/orders"
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m1 := makeHTTPMock("s1-m1", t0.Add(2*time.Minute), map[string]string{"customer": "cust-a"})
			m2 := makeHTTPMock("s1-m2", t0.Add(7*time.Minute), map[string]string{"customer": "cust-a"})
			m3 := makeHTTPMock("s1-m3", t0.Add(2*time.Minute+time.Second), map[string]string{"customer": "cust-b"})
			m4 := makeHTTPMock("s1-m4", t0.Add(2*time.Minute+2*time.Second), tc.m4Meta)
			mocks := []*models.Mock{m1, m2, m3, m4}

			extract := func(m *models.Mock) []ClearIDEntry {
				var out []ClearIDEntry
				if c := m.Spec.Metadata["customer"]; c != "" {
					out = append(out, ClearIDEntry{Field: "body.customer", Value: c})
				}
				if o := m.Spec.Metadata["other"]; o != "" {
					out = append(out, ClearIDEntry{Field: "body.other", Value: o})
				}
				return out
			}
			live := []ClearIDEntry{{Field: "body.customer", Value: "cust-stranger"}}

			baseDB := newRAMOnlyEmptyRangerStore(uint64(59100+i), true, time.Time{})
			baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
			db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
			cfg := MayServeConfig{
				DB:         db,
				Kind:       kind,
				ShapeMocks: mocks,
				ShapeKey:   tc.shapeKeyFn,
				Extract:    extract,
			}

			// m1 must still be refused (allowed=false), never served to stranger,
			// AND must NOT set shapeWide=true so m4 remains reachable.
			allowed1, wide1 := MayServeWithReason(cfg, m1, live)
			if allowed1 || wide1 {
				t.Fatalf("%s m1: got (allowed=%v, shapeWide=%v); want (false, false)", tc.name, allowed1, wide1)
			}
			if !MayServe(cfg, m4, live) {
				t.Fatalf("%s m4: expected blanked sibling m4 to be allowed by MayServe", tc.name)
			}

			// ClaimNextOrderedDetailed shortcut vs full parity: both must win m4.
			byName := map[string]*models.Mock{m1.Name: m1, m2.Name: m2, m3.Name: m3, m4.Name: m4}
			ix, _, err := GetOrBuildShapeBucketIndex(context.Background(), db, ShapeBucketConfig{
				Kind:    kind,
				IsWrite: true,
				Shape:   "s1-" + tc.name,
				Stream: func(_ context.Context, visit func(*models.Mock) bool) error {
					for _, m := range mocks {
						if !visit(m) {
							break
						}
					}
					return nil
				},
				Extract: func(*models.Mock) ShapeBucketExtracted {
					return ShapeBucketExtracted{Flags: ShapeBucketRecOutside}
				},
			})
			if err != nil || !ix.Complete {
				t.Fatalf("%s build index err=%v complete=%v", tc.name, err, ix != nil && ix.Complete)
			}
			qRes := ix.Query(nil, qOpts)
			res, err := ix.ClaimNextOrderedDetailed(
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
			if err != nil || !res.Won || ix.RecName(res.RecIdx) != m4.Name {
				t.Fatalf("%s ClaimNextOrderedDetailed: err=%v won=%v rec=%q outcome=%d; want win %q",
					tc.name, err, res.Won, ix.RecName(res.RecIdx), res.Outcome, m4.Name)
			}
		})
	}

	t.Run("falsy_keployPIINoise_with_redaction_fails_closed", func(t *testing.T) {
		for idx, val := range []string{"0", "false", "none"} {
			t.Run("val_"+val, func(t *testing.T) {
				m1 := makeHTTPMock("fn-m1", t0.Add(2*time.Minute), map[string]string{"customer": "cust-a", "email": "a@x.test"})
				m2 := makeHTTPMock("fn-m2", t0.Add(7*time.Minute), map[string]string{"customer": "cust-a", "email": "b@x.test"})
				m3 := makeHTTPMock("fn-m3", t0.Add(2*time.Minute+time.Second), map[string]string{
					"customer":        "cust-b",
					"email":           "c@x.test",
					"keployPIINoise":  val,
					"keployRedaction": "v1",
					"keployPIIFields": "email: email",
				})
				m3.Noise = []string{`^c@x\.test$`}
				mocks := []*models.Mock{m1, m2, m3}
				baseDB := newRAMOnlyEmptyRangerStore(uint64(59200+idx), true, time.Time{})
				baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
				db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
				extract := func(m *models.Mock) []ClearIDEntry {
					return []ClearIDEntry{
						{Field: "customer", Value: m.Spec.Metadata["customer"]},
						{Field: "email", Value: m.Spec.Metadata["email"]},
					}
				}
				allowed, wide := MayServeWithReason(MayServeConfig{
					DB: db, Kind: kind, ShapeMocks: mocks,
					ShapeKey: func(*models.Mock) string { return "shape:falsy-piinoise-" + val },
					Extract:  extract,
				}, m1, []ClearIDEntry{{Field: "customer", Value: "cust-stranger"}, {Field: "email", Value: "a@x.test"}})
				if allowed || wide {
					t.Fatalf("keployPIINoise=%q: got (allowed=%v, shapeWide=%v); want (false, false)", val, allowed, wide)
				}
			})
		}
	})

	t.Run("nil_shape_key_never_enables_shortcut_even_on_clean_unmasked_shape", func(t *testing.T) {
		m1 := makeHTTPMock("clean-nil-m1", t0.Add(2*time.Minute), map[string]string{"customer": "cust-a"})
		m2 := makeHTTPMock("clean-nil-m2", t0.Add(7*time.Minute), map[string]string{"customer": "cust-a"})
		m3 := makeHTTPMock("clean-nil-m3", t0.Add(2*time.Minute+time.Second), map[string]string{"customer": "cust-b"})
		mocks := []*models.Mock{m1, m2, m3}
		baseDB := newRAMOnlyEmptyRangerStore(59299, true, time.Time{})
		baseDB.restage(nil, nil, mocks, true, time.Time{}, sched)
		db := &claimGateTestStore{ramOnlyEmptyRangerStore: baseDB, reached: 2}
		extract := func(m *models.Mock) []ClearIDEntry {
			return []ClearIDEntry{{Field: "body.customer", Value: m.Spec.Metadata["customer"]}}
		}
		allowed, wide := MayServeWithReason(MayServeConfig{
			DB:         db,
			Kind:       kind,
			ShapeMocks: mocks,
			ShapeKey:   nil,
			Extract:    extract,
		}, m1, []ClearIDEntry{{Field: "body.customer", Value: "cust-stranger"}})
		if allowed || wide {
			t.Fatalf("clean shape with ShapeKey=nil: got (allowed=%v, shapeWide=%v); want (false, false)", allowed, wide)
		}
	})

	t.Run("oversized_live_value_bails_out_conservatively", func(t *testing.T) {
		big := strings.Repeat("x", dynamicval.MaxJWTLen+16)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundPair("REC-100001", "LIV-200002")
		ks.Freeze()
		if !ks.LiveContainsInboundLive(big) {
			t.Fatal("KnownSet.LiveContainsInboundLive must fail closed for len(liveVal) > MaxJWTLen")
		}
		df := mocknoise.NewDeliveredFakes()
		df.AddEntry(mocknoise.DeliveredFakeEntry{Literals: []string{"fake@example.com"}})
		if !df.MayMatchLiveSubstring(big) {
			t.Fatal("DeliveredFakes.MayMatchLiveSubstring must fail closed for len(liveVal) > 16 KiB")
		}
	})
}
