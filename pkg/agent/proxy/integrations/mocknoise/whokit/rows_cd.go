package whokit

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

var (
	uuidRec1  = kitUUID("rec", 1)
	uuidRec2  = kitUUID("rec", 2)
	uuidRec3  = kitUUID("rec", 3)
	uuidLive1 = kitUUID("live", 1)
	uuidLive2 = kitUUID("live", 2)
)

func barePauseMock(name, email, reqID string) MockSpec {
	return MockSpec{
		Name:        name,
		Op:          OpWrite,
		Placement:   PlacementPresentPause,
		Lifetime:    models.LifetimeSession,
		BareReceipt: true,
		ResponseTag: "ok-" + name,
		Body: map[string]any{
			"request_id": reqID,
			"email":      email,
		},
	}
}

// runGroupC executes Canonical Rows 12-18 (Half 1 exact refusal vs admission,
// masking, remasker/delivered fakes, noise wildcards, inbound/dynamic exempt,
// and duplicate JSON keys / high-precision numbers) across every adapter form.
func runGroupC(r testRunner, a Adapter, forms []string) {
	r.Helper()

	// Row 12: NeverRecordedWHORefusedInAllForms
	forEachForm(r, forms, "Row12_NeverRecordedWHORefusedInAllForms/clear_write", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row12_clear_write", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "stranger@unknown.test",
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s never-recorded WHO write must be refused: got served=%v refused=%v mock=%q", form, out.Served, out.Refused, out.ServedMockName)
		}
		return out
	})

	forEachForm(r, forms, "Row12_NeverRecordedWHORefusedInAllForms/over_8_recs_nested_uuid", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row12_over_8", form, ScopeBetweenTests, OpWrite)
		specs := make([]MockSpec, 12)
		for i := range specs {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-rec-%02d", i+1),
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: fmt.Sprintf("ok-%02d", i+1),
				Body: map[string]any{
					"request_id": kitUUID("rec-seq", i+1),
					"user": map[string]any{
						"id":    fmt.Sprintf("cust-%04d", i+1),
						"email": fmt.Sprintf("user-%02d@example.com", i+1),
					},
				},
			}
		}
		sc.Specs = specs
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"user": map[string]any{
					"id":    "cust-9999",
					"email": "never-99@unknown.test",
				},
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s >8 recordings nested WHO write must be refused: got served=%v refused=%v", form, out.Served, out.Refused)
		}
		return out
	})

	forEachForm(r, forms, "Row12_NeverRecordedWHORefusedInAllForms/two_json_fields_who_in_second", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row12_two_json_fields", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{
			{
				Name:        "m-two-json",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: "ok-two-json",
				Body: map[string]any{
					"request_id": uuidRec1,
					"meta":       `{"trace":"t1"}`,
					"data":       `{"contact":{"email":"alice@example.com"}}`,
				},
			},
		}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"meta":       `{"trace":"t2"}`,
				"data":       `{"contact":{"email":"stranger@unknown.test"}}`,
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s never-recorded WHO in second JSON field must be refused: got served=%v refused=%v", form, out.Served, out.Refused)
		}
		return out
	})

	if a.SupportsReadRefusal {
		forEachForm(r, forms, "Row12_NeverRecordedWHORefusedInAllForms/clear_read", func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row12_clear_read", form, ScopeBetweenTests, OpRead)
			sc.Specs = []MockSpec{
				{
					Name:        "r-alice",
					Op:          OpRead,
					Placement:   PlacementPresentPause,
					Lifetime:    models.LifetimeSession,
					ResponseTag: "read-alice",
					Body:        map[string]any{"request_id": uuidRec1, "email": "alice@example.com"},
				},
			}
			sc.Live = LiveSpec{
				Op:   OpRead,
				Body: map[string]any{"request_id": uuidLive1, "email": "stranger-read@unknown.test"},
			}
			out := a.runScenario(sub, sc)
			if out.Served || !out.Refused {
				sub.Fatalf("form=%s never-recorded WHO read must be refused: got served=%v refused=%v", form, out.Served, out.Refused)
			}
			return out
		})
	}

	// Row 13: OwnRecordedCustomerServedAndNeverStolen
	forEachForm(r, forms, "Row13_OwnRecordedCustomerServedAndNeverStolen/swapped_customers", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row13_swapped", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{
			barePauseMock("m-alice", "alice@example.com", uuidRec1),
			barePauseMock("m-bob", "bob@example.com", uuidRec2),
		}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "bob@example.com",
			},
		}
		out := a.runScenario(sub, sc)
		if !out.Served || out.ServedMockName != "m-bob" {
			sub.Fatalf("form=%s recorded customer bob must serve m-bob (never steal m-alice): got served=%v mock=%q refused=%v", form, out.Served, out.ServedMockName, out.Refused)
		}
		return out
	})

	forEachForm(r, forms, "Row13_OwnRecordedCustomerServedAndNeverStolen/no_cross_customer_cursor", func(sub testRunner, form string) Outcome {
		sessID := "row13-cursor-" + form
		specs := []MockSpec{
			{
				Name:        "r-alice-1",
				Op:          OpRead,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "alice-1",
				Body:        map[string]any{"request_id": kitUUID("rec", 11), "email": "alice@example.com"},
			},
			{
				Name:        "r-alice-2",
				Op:          OpRead,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "alice-2",
				Body:        map[string]any{"request_id": kitUUID("rec", 12), "email": "alice@example.com"},
			},
			{
				Name:        "r-bob-1",
				Op:          OpRead,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "bob-1",
				Body:        map[string]any{"request_id": kitUUID("rec", 21), "email": "bob@example.com"},
			},
			{
				Name:        "r-bob-2",
				Op:          OpRead,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				ResponseTag: "bob-2",
				Body:        map[string]any{"request_id": kitUUID("rec", 22), "email": "bob@example.com"},
			},
		}
		sc1 := defaultScenario("row13_cursor_call1", form, ScopeBetweenTests, OpRead)
		sc1.SessionID = sessID
		sc1.StepIndex = 0
		sc1.Specs = specs
		sc1.Live = LiveSpec{Op: OpRead, Body: map[string]any{"request_id": uuidLive1, "email": "alice@example.com"}}
		out1 := a.runScenario(sub, sc1)
		if !out1.Served || out1.ServedMockName != "r-alice-1" {
			sub.Fatalf("form=%s cursor call 1 for alice: got served=%v mock=%q, want r-alice-1", form, out1.Served, out1.ServedMockName)
		}

		sc2 := defaultScenario("row13_cursor_call2", form, ScopeBetweenTests, OpRead)
		sc2.SessionID = sessID
		sc2.StepIndex = 1
		sc2.Specs = specs
		sc2.Live = LiveSpec{Op: OpRead, Body: map[string]any{"request_id": uuidLive2, "email": "bob@example.com"}}
		out2 := a.runScenario(sub, sc2)
		if !out2.Served || out2.ServedMockName != "r-bob-1" {
			sub.Fatalf("form=%s cursor call 2 for bob must serve r-bob-1 (not skip to r-bob-2): got served=%v mock=%q", form, out2.Served, out2.ServedMockName)
		}
		return out2
	})

	// Row 14: ExplicitMaskAndAllowsPerPlaceIndexing
	maskCases := []struct {
		name            string
		specsFn         func(form string) []MockSpec
		liveEmail       string
		ignoreMockNoise bool
	}{
		{
			name: "modern_pii_masked_fake_in_rec_real_in_live",
			specsFn: func(form string) []MockSpec {
				m := barePauseMock("m-pii-mod", "fake-001@masked.test", uuidRec1)
				m.Metadata = map[string]string{
					"keployPII":       "masked",
					"keployPIINoise":  "1",
					"keployPIIFields": "email: " + a.fieldPath(form, "email"),
				}
				m.MockNoise = []string{"fake-001@masked.test"}
				return []MockSpec{m}
			},
			liveEmail: "real-alice@corp.com",
		},
		{
			name: "legacy_unnoised_pii_fails_closed",
			specsFn: func(form string) []MockSpec {
				m := barePauseMock("m-pii-leg", "fake-001@masked.test", uuidRec1)
				m.Metadata = map[string]string{
					"keployPII":       "masked",
					"keployPIIFields": "email: " + a.fieldPath(form, "email"),
				}
				return []MockSpec{m}
			},
			liveEmail: "real-alice@corp.com",
		},
		{
			name: "keploy_redaction_without_pii_meta",
			specsFn: func(_ string) []MockSpec {
				m := barePauseMock("m-red", "fake-001@masked.test", uuidRec1)
				m.Metadata = map[string]string{"keployRedaction": "v1"}
				return []MockSpec{m}
			},
			liveEmail: "real-alice@corp.com",
		},
		{
			name: "keploy_pii_unmasked_dropped_without_pii_meta",
			specsFn: func(_ string) []MockSpec {
				m := barePauseMock("m-drop", "fake-001@masked.test", uuidRec1)
				m.Metadata = map[string]string{"keployPIIUnmasked": "body-too-large-dropped"}
				return []MockSpec{m}
			},
			liveEmail: "real-alice@corp.com",
		},
		{
			name: "spec_variables_fail_closed",
			specsFn: func(_ string) []MockSpec {
				m := barePauseMock("m-var", "alice@example.com", uuidRec1)
				m.Variables = map[string]string{"email": "{{.Email}}"}
				return []MockSpec{m}
			},
			liveEmail: "real-bob@corp.com",
		},
		{
			name: "rpm_cache_no_collision_across_mixed_mask_meta",
			specsFn: func(form string) []MockSpec {
				m1 := barePauseMock("m-rpm-1", "alice@example.com", uuidRec1)
				m1.Metadata = map[string]string{
					"keployPII":       "masked",
					"keployPIINoise":  "1",
					"keployPIIFields": "email: " + a.fieldPath(form, "email"),
				}
				m1.MockNoise = []string{"alice@example.com"}

				m2 := barePauseMock("m-rpm-2", "fake-002@masked.test", uuidRec2)
				m2.Metadata = map[string]string{
					"keployPII":         "masked",
					"keployPIIFields":   "email: " + a.fieldPath(form, "email"),
					"keployPIIUnmasked": "body-too-large-dropped",
				}
				return []MockSpec{m1, m2}
			},
			liveEmail: "real-bob@corp.com",
		},
		{
			name: "authid_redacted_placeholder_never_clear_who",
			specsFn: func(_ string) []MockSpec {
				m := barePauseMock("m-authmask", "REDACTED_SECRET", uuidRec1)
				return []MockSpec{m}
			},
			liveEmail: "real-alice@corp.com",
		},
		{
			name: "ignore_mock_noise_honored",
			specsFn: func(_ string) []MockSpec {
				m := barePauseMock("m-ign", "fake-rot@masked.test", uuidRec1)
				m.Metadata = map[string]string{"keployRedaction": "v1"}
				m.MockNoise = []string{"fake-rot@masked.test"}
				return []MockSpec{m}
			},
			liveEmail:       "real-alice@corp.com",
			ignoreMockNoise: true,
		},
		{
			name: "whole_body_pii_field_honored",
			specsFn: func(_ string) []MockSpec {
				m := barePauseMock("m-whole-pii", "fake-001@masked.test", uuidRec1)
				m.Metadata = map[string]string{
					"keployPII":       "masked",
					"keployPIINoise":  "1",
					"keployPIIFields": "email: body",
				}
				m.MockNoise = []string{"fake-001@masked.test"}
				return []MockSpec{m}
			},
			liveEmail: "real-alice@corp.com",
		},
	}
	for _, mc := range maskCases {
		tc := mc
		forEachForm(r, forms, "Row14_ExplicitMaskAndAllowsPerPlaceIndexing/"+tc.name, func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row14_"+tc.name, form, ScopeBetweenTests, OpWrite)
			sc.Specs = tc.specsFn(form)
			sc.Live = LiveSpec{
				Op:              OpWrite,
				IgnoreMockNoise: tc.ignoreMockNoise,
				Body: map[string]any{
					"request_id": uuidLive1,
					"email":      tc.liveEmail,
				},
			}
			out := a.runScenario(sub, sc)
			if out.FastRefused {
				sub.Fatalf("form=%s %s must NOT fast-refuse masked/unclear recording: got out=%+v", form, tc.name, out)
			}
			if out.Refused && !out.FallbackCalled {
				sub.Fatalf("form=%s %s hard-refused without fallback: got out=%+v", form, tc.name, out)
			}
			return out
		})
	}

	// Row 15: MaskedPlaceRemaskerAndDeliveredFakes
	forEachForm(r, forms, "Row15_MaskedPlaceRemaskerAndDeliveredFakes/delivered_fake_not_refused", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row15_delivered_fake", form, ScopeOpenTest, OpWrite)
		m := barePauseMock("m-own-fake", "rec-fake@masked.test", uuidRec1)
		m.Placement = PlacementOwnTest
		m.Lifetime = models.LifetimePerTest
		sc.Specs = []MockSpec{m}
		sc.DeliveredFakes = []string{"live-fake@masked.test"}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "live-fake@masked.test",
			},
		}
		out := a.runScenario(sub, sc)
		if out.FastRefused || (out.Refused && !out.FallbackCalled) {
			sub.Fatalf("form=%s delivered PII fake must NOT be refused by Half 1: got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row15_MaskedPlaceRemaskerAndDeliveredFakes/clear_sibling_who_still_refused", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row15_clear_sibling", form, ScopeBetweenTests, OpWrite)
		m := MockSpec{
			Name:        "m-sib",
			Op:          OpWrite,
			Placement:   PlacementPresentPause,
			Lifetime:    models.LifetimeSession,
			BareReceipt: true,
			ResponseTag: "ok-sib",
			Metadata: map[string]string{
				"keployPII":       "masked",
				"keployPIINoise":  "1",
				"keployPIIFields": "email: " + a.fieldPath(form, "email"),
			},
			MockNoise: []string{"fake-001@masked.test"},
			Body: map[string]any{
				"request_id":  uuidRec1,
				"email":       "fake-001@masked.test",
				"customer_id": "cust-0001",
			},
		}
		sc.Specs = []MockSpec{m}
		sc.DeliveredFakes = []string{"live-fake@masked.test"}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id":  uuidLive1,
				"email":       "live-fake@masked.test",
				"customer_id": "cust-never-recorded",
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s never-recorded clear sibling customer_id must still be refused: got served=%v refused=%v", form, out.Served, out.Refused)
		}
		return out
	})

	// Row 16: UserBodyNoiseAndReqBodyNoiseWildcards
	noiseCases := []struct {
		name      string
		userNoise func(form string) map[string][]string
		reqNoise  func(form string) map[string][]string
	}{
		{
			name: "user_body_noise_exact_path",
			userNoise: func(form string) map[string][]string {
				return map[string][]string{a.fieldPath(form, "email"): nil}
			},
		},
		{
			name: "user_body_noise_wildcard",
			userNoise: func(_ string) map[string][]string {
				return map[string][]string{"*": nil}
			},
		},
		{
			name: "req_body_noise_nested_json_path",
			reqNoise: func(form string) map[string][]string {
				return map[string][]string{a.fieldPath(form, "email"): nil}
			},
		},
	}
	for _, nc := range noiseCases {
		tc := nc
		forEachForm(r, forms, "Row16_UserBodyNoiseAndReqBodyNoiseWildcards/"+tc.name, func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row16_"+tc.name, form, ScopeBetweenTests, OpWrite)
			m := barePauseMock("m-noise", "alice@example.com", uuidRec1)
			if tc.reqNoise != nil {
				m.ReqBodyNoise = tc.reqNoise(form)
			}
			sc.Specs = []MockSpec{m}
			if tc.userNoise != nil {
				sc.UserBodyNoise = tc.userNoise(form)
			}
			sc.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": uuidLive1,
					"email":      "new-noisy-customer@unknown.test",
				},
			}
			out := a.runScenario(sub, sc)
			if out.FastRefused || (out.Refused && !out.FallbackCalled) {
				sub.Fatalf("form=%s %s must NOT refuse noise-marked WHO field: got out=%+v", form, tc.name, out)
			}
			return out
		})
	}

	// Row 17: InboundOriginAndDynamicAppMintedExempt
	forEachForm(r, forms, "Row17_InboundOriginAndDynamicAppMintedExempt/dynamic_session_uuid_with_pii_meta", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row17_dyn_uuid", form, ScopeBetweenTests, OpWrite)
		m := MockSpec{
			Name:        "m-dyn",
			Op:          OpWrite,
			Placement:   PlacementPresentPause,
			Lifetime:    models.LifetimeSession,
			BareReceipt: true,
			ResponseTag: "ok-dyn",
			Metadata: map[string]string{
				"keployPIIFields": "email: " + a.fieldPath(form, "email"),
			},
			Body: map[string]any{
				"session_id": uuidRec1,
				"email":      "alice@example.com",
			},
		}
		sc.Specs = []MockSpec{m}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"session_id": uuidLive1,
				"email":      "alice@example.com",
			},
		}
		out := a.runScenario(sub, sc)
		if !out.Served || out.Refused {
			sub.Fatalf("form=%s fresh app-minted session_id UUID with keployPIIFields must NOT falsely refuse recorded alice: got out=%+v", form, out)
		}
		return out
	})

	inboundCases := []struct {
		name      string
		configure func(sc *Scenario, m *MockSpec)
		liveEmail string
		liveNote  string
	}{
		{
			// Plain InboundValues (no InboundPairs) in an open test only
			// exempts a non-customer place; a plain inbound value standing at
			// a customer place (email) is refused unless paired.
			name: "inbound_from_outside_value",
			configure: func(sc *Scenario, m *MockSpec) {
				m.Body["note"] = "rec-promo-2025"
				sc.InboundValues = []string{"inbound-promo-2026"}
			},
			liveEmail: "alice@example.com",
			liveNote:  "inbound-promo-2026",
		},
		{
			name: "inbound_pair",
			configure: func(sc *Scenario, _ *MockSpec) {
				sc.InboundPairs = [][2]string{{"alice@example.com", "inbound-customer@corp.com"}}
			},
			liveEmail: "inbound-customer@corp.com",
		},
		{
			name: "inbound_unread_fails_closed",
			configure: func(sc *Scenario, _ *MockSpec) {
				sc.InboundUnread = true
			},
			liveEmail: "inbound-customer@corp.com",
		},
		{
			name: "inbound_truncated_fails_closed",
			configure: func(sc *Scenario, _ *MockSpec) {
				sc.InboundTruncated = true
			},
			liveEmail: "inbound-customer@corp.com",
		},
	}
	for _, ic := range inboundCases {
		tc := ic
		forEachForm(r, forms, "Row17_InboundOriginAndDynamicAppMintedExempt/"+tc.name, func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row17_"+tc.name, form, ScopeOpenTest, OpWrite)
			m := barePauseMock("m-inb", "alice@example.com", uuidRec1)
			m.Placement = PlacementOwnTest
			m.Lifetime = models.LifetimePerTest
			tc.configure(&sc, &m)
			sc.Specs = []MockSpec{m}
			liveBody := map[string]any{
				"request_id": uuidLive1,
				"email":      tc.liveEmail,
			}
			if tc.liveNote != "" {
				liveBody["note"] = tc.liveNote
			}
			sc.Live = LiveSpec{
				Op:   OpWrite,
				Body: liveBody,
			}
			out := a.runScenario(sub, sc)
			if out.FastRefused || (out.Refused && !out.FallbackCalled) {
				sub.Fatalf("form=%s %s must NOT hard-refuse: got out=%+v", form, tc.name, out)
			}
			return out
		})
	}

	// Row 18: DuplicateJSONKeysAndHighPrecisionNumbersNeverCollide
	forEachForm(r, forms, "Row18_DuplicateJSONKeysAndHighPrecisionNumbersNeverCollide/duplicate_json_keys", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row18_dup_keys", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{
			{
				Name:        "m-dup-json",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: "ok-dup",
				RawBody:     []byte(`{"request_id":"` + uuidRec1 + `","customer":"alice","customer":"bob"}`),
			},
		}
		sc.Live = LiveSpec{
			Op:      OpWrite,
			RawBody: []byte(`{"request_id":"` + uuidLive1 + `","customer":"charlie"}`),
		}
		out := a.runScenario(sub, sc)
		if out.Served {
			sub.Fatalf("form=%s duplicate JSON keys recording must NEVER serve wrong customer charlie: got served=%v mock=%q", form, out.Served, out.ServedMockName)
		}
		return out
	})

	forEachForm(r, forms, "Row18_DuplicateJSONKeysAndHighPrecisionNumbersNeverCollide/high_precision_int64", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row18_prec64", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{
			{
				Name:        "m-prec-1",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: "ok-prec-1",
				RawBody:     []byte(`{"request_id":"` + uuidRec1 + `","account_id":9007199254740993}`),
			},
		}
		sc.Live = LiveSpec{
			Op:      OpWrite,
			RawBody: []byte(`{"request_id":"` + uuidLive1 + `","account_id":9007199254740992}`),
		}
		out := a.runScenario(sub, sc)
		if out.Served {
			sub.Fatalf("form=%s >53-bit account_id 9007199254740992 must NEVER collide with 9007199254740993: got served=%v mock=%q", form, out.Served, out.ServedMockName)
		}
		return out
	})
}

// runGroupD executes Canonical Rows 19-21 (Half 2 full-list decision S3,
// narrowed match full-way parity & order, and explicit Row 29 two-form matrix).
func runGroupD(r testRunner, a Adapter, forms []string) {
	r.Helper()

	// Row 19: FullListPassedToDecisionNeverNarrowedSlice (S3)
	// Runs in ScopeOpenTest with outside (PlacementPresentPause) non-bare-receipt
	// writes carrying distinct data answers so S3 decides on the full shape list
	// rather than Rule 2 between-tests.
	forEachForm(r, forms, "Row19_FullListPassedToDecisionNeverNarrowedSlice/distinct_data_answers_refused", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row19_s3_distinct_answers", form, ScopeOpenTest, OpWrite)
		sc.Specs = []MockSpec{
			{
				Name:        "m-alice-data",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: false,
				ResponseTag: "data-id-101",
				Body:        map[string]any{"request_id": uuidRec1, "email": "alice@example.com"},
			},
			{
				Name:        "m-bob-data",
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: false,
				ResponseTag: "data-id-202",
				Body:        map[string]any{"request_id": uuidRec2, "email": "bob@example.com"},
			},
		}
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": uuidLive1,
				"email":      "alice@example.com",
			},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s S3 distinct-data-answer write shape must be refused via FULL list (narrowed 1-mock slice falsely serves!): got served=%v refused=%v mock=%q", form, out.Served, out.Refused, out.ServedMockName)
		}
		if out.DecisionCandidateCount > 0 && out.DecisionCandidateCount < 2 {
			sub.Fatalf("form=%s S3 decision received narrowed slice len=%d, want full shape >= 2", form, out.DecisionCandidateCount)
		}
		return out
	})

	// Row 20: NarrowedMatchPreservesFullWayParityAndOrder
	parityNoRefuseCases := []struct {
		name      string
		configure func(sc *Scenario)
	}{
		{"exact_matching_false", func(sc *Scenario) { sc.ExactMatching = false }},
		{"own_repeat_true", func(sc *Scenario) { sc.OwnRepeat = true }},
		{"mock_replay_true", func(sc *Scenario) { sc.MockReplay = true }},
		{"learn_active_true", func(sc *Scenario) { sc.LearnActive = true }},
		{"before_first_test_never_refuses", func(sc *Scenario) { sc.Scope = ScopeBeforeFirstTest; sc.CurPause = 0 }},
		{"drop_hydration_s2_falls_back", func(sc *Scenario) { sc.DropHydration = true }},
	}
	for _, pc := range parityNoRefuseCases {
		tc := pc
		forEachForm(r, forms, "Row20_NarrowedMatchPreservesFullWayParityAndOrder/"+tc.name, func(sub testRunner, form string) Outcome {
			sc := defaultScenario("row20_"+tc.name, form, ScopeBetweenTests, OpWrite)
			sc.Specs = []MockSpec{barePauseMock("m-alice", "alice@example.com", uuidRec1)}
			tc.configure(&sc)
			sc.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": uuidLive1,
					"email":      "stranger@unknown.test",
				},
			}
			if tc.name == "drop_hydration_s2_falls_back" {
				sc.Live.Body["email"] = "alice@example.com"
			}
			out := a.runScenario(sub, sc)
			if out.FastRefused {
				sub.Fatalf("form=%s %s must NOT fast-refuse: got out=%+v", form, tc.name, out)
			}
			if tc.name == "drop_hydration_s2_falls_back" && out.Refused && !out.FallbackCalled {
				sub.Fatalf("form=%s S2 unresolved hydration must fall back (not hard-refuse): got out=%+v", form, out)
			}
			return out
		})
	}

	forEachForm(r, forms, "Row20_NarrowedMatchPreservesFullWayParityAndOrder/hidden_per_test_not_served_in_pause", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row20_hidden_per_test", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{
			{
				Name:        "m-test1-hidden",
				Op:          OpWrite,
				Placement:   PlacementEarlierTest,
				Lifetime:    models.LifetimePerTest,
				BareReceipt: true,
				ResponseTag: "ok-hidden",
				Body:        map[string]any{"request_id": uuidRec1, "email": "alice@example.com"},
			},
		}
		sc.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "alice@example.com"},
		}
		out := a.runScenario(sub, sc)
		if out.Served && out.ServedMockName == "m-test1-hidden" {
			sub.Fatalf("form=%s hidden per-test recording must NEVER be served in an outside pause: got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row20_NarrowedMatchPreservesFullWayParityAndOrder/app_start_hidden_not_served_at_start", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row20_app_start_hidden", form, ScopeBeforeFirstTest, OpRead)
		sc.Specs = []MockSpec{
			{
				Name:           "m-later-pause-hidden",
				Op:             OpRead,
				Placement:      PlacementLaterPause,
				Lifetime:       models.LifetimeSession,
				AppStartHidden: true,
				ResponseTag:    "later-1",
				Body:           map[string]any{"request_id": uuidRec1, "email": "alice@example.com"},
			},
		}
		sc.Live = LiveSpec{
			Op:   OpRead,
			Body: map[string]any{"request_id": uuidLive1, "email": "alice@example.com"},
		}
		out := a.runScenario(sub, sc)
		if out.Served && out.ServedMockName == "m-later-pause-hidden" {
			sub.Fatalf("form=%s AppStartHidden later-pause recording must NEVER be served before first test: got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row20_NarrowedMatchPreservesFullWayParityAndOrder/excluded_and_second_candidate_order", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row20_excluded_second", form, ScopeBetweenTests, OpWrite)
		m1 := barePauseMock("m-alice-1", "alice@example.com", uuidRec1)
		m1.Excluded = true
		m2 := barePauseMock("m-alice-2", "alice@example.com", uuidRec2)
		sc.Specs = []MockSpec{m1, m2}
		sc.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "alice@example.com"},
		}
		out := a.runScenario(sub, sc)
		if out.Served && out.ServedMockName == "m-alice-1" {
			sub.Fatalf("form=%s excluded mock m-alice-1 must NEVER be served: got out=%+v", form, out)
		}
		if !out.Served || out.ServedMockName != "m-alice-2" {
			sub.Fatalf("form=%s Row 7 second candidate m-alice-2 must be served after m-alice-1 is excluded: got out=%+v", form, out)
		}
		return out
	})

	forEachForm(r, forms, "Row20_NarrowedMatchPreservesFullWayParityAndOrder/unclear_option_never_accepted_as_equal", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row20_unclear_opt", form, ScopeBetweenTests, OpWrite)
		sc.Specs = []MockSpec{barePauseMock("m-alice", "alice@example.com", uuidRec1)}
		sc.Live = LiveSpec{
			Op:            OpWrite,
			UnclearOption: true,
			Body:          map[string]any{"request_id": uuidRec1, "email": "alice@example.com"},
		}
		out := a.runScenario(sub, sc)
		if out.Served {
			sub.Fatalf("form=%s live call with UnclearOption must NOT be blindly served as equal: got out=%+v", form, out)
		}
		return out
	})

	// Row 20j (ordspan- regression): write with a new app-minted ID inside an
	// open test after all same-shape recordings in startup/pauses were used up
	// MUST still serve the open test's own unused recording (never refused).
	forEachForm(r, forms, "Row20_NarrowedMatchPreservesFullWayParityAndOrder/open_test_new_id_write_after_pause_writes_used_up", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row20_ordspan_open_after_spent_pauses", form, ScopeOpenTest, OpWrite)
		p1 := barePauseMock("m-start-1", "alice@example.com", kitUUID("rec", 101))
		p1.Placement = PlacementStartup
		p1.Used = true
		p2 := barePauseMock("m-pause-1", "alice@example.com", kitUUID("rec", 102))
		p2.Placement = PlacementPresentPause
		p2.Used = true
		p3 := barePauseMock("m-pause-2", "bob@example.com", kitUUID("rec", 103))
		p3.Placement = PlacementPresentPause
		p3.Used = true
		own := MockSpec{
			Name:        "m-open-own",
			Op:          OpWrite,
			Placement:   PlacementOwnTest,
			Lifetime:    models.LifetimePerTest,
			BareReceipt: true,
			ResponseTag: "ok-open-own",
			Body:        map[string]any{"request_id": uuidRec2, "email": "alice@example.com"},
		}
		sc.Specs = []MockSpec{p1, p2, p3, own}
		sc.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "alice@example.com"},
		}
		out := a.runScenario(sub, sc)
		if !out.Served || out.ServedMockName != "m-open-own" || out.Refused {
			sub.Fatalf("form=%s open-test write with new ID after spent pause writes must serve m-open-own: got out=%+v", form, out)
		}
		return out
	})

	// Row 21: TwoFormParityBothFormsIdenticalOutcome (explicit hybrid/multi-op variant)
	forEachForm(r, forms, "Row21_TwoFormParityBothFormsIdenticalOutcome/hybrid_or_multi_op_refusal", func(sub testRunner, form string) Outcome {
		sc := defaultScenario("row21_hybrid", form, ScopeBetweenTests, OpWrite)
		m1 := barePauseMock("m-hyb-1", "alice@example.com", uuidRec1)
		m1.ShapeVariant = "hybrid_inline_lit"
		m2 := barePauseMock("m-hyb-2", "bob@example.com", uuidRec2)
		m2.ShapeVariant = "hybrid_inline_lit"
		sc.Specs = []MockSpec{m1, m2}
		sc.Live = LiveSpec{
			Op:           OpWrite,
			ShapeVariant: "hybrid_inline_lit",
			Body:         map[string]any{"request_id": uuidLive1, "email": "stranger@unknown.test"},
		}
		out := a.runScenario(sub, sc)
		if out.Served || !out.Refused {
			sub.Fatalf("form=%s hybrid/multi-op never-recorded WHO must be refused identically across forms: got out=%+v", form, out)
		}
		return out
	})

	// Row 22: DriverNeverTakesAwayRightAnswer -- every call runs once WITHOUT
	// WhoServe (DisableWhoServe=true) and once WITH WhoServe (DisableWhoServe=false);
	// any right answer served without the driver MUST stay served with it.
	runRow22NonRegression(r, a, forms)

	// Row 23: Scale200Callers30kRecordings -- 200 concurrent callers against
	// 30,000 recordings: exact 1 index build, <= 1 load per answered call,
	// 0 warm loads for refused calls, and 0 per-caller copies of the 30k list.
	runRow23ScaleCounts(r, a, forms)

	// Row 24: AppMadeValueInThisReplayNeverRefusedByHalf1 -- Half 1 "none" is
	// only allowed when the index is complete AND the differing value was NOT
	// freshly made up by the app during this replay (e.g. 6 concurrent calls
	// sending freshly minted app UUIDs in a WHO-named field).
	runRow24AppMadeNeverRefused(r, a, forms)
}

func runRow22NonRegression(r testRunner, a Adapter, forms []string) {
	r.Helper()

	assertNeverTakesAway := func(sub testRunner, form, label string, baseSc Scenario) Outcome {
		sub.Helper()
		withoutSc := baseSc
		withoutSc.DisableWhoServe = true
		withoutOut := a.runScenario(sub, withoutSc)

		withSc := baseSc
		withSc.DisableWhoServe = false
		withOut := a.runScenario(sub, withSc)

		if withoutOut.Served && !withoutOut.Refused {
			if !withOut.Served || withOut.Refused {
				sub.Fatalf("form=%s %s: WhoServe took away a right answer that served WITHOUT driver (without: served=%v mock=%q; with: served=%v refused=%v mock=%q)",
					form, label, withoutOut.Served, withoutOut.ServedMockName, withOut.Served, withOut.Refused, withOut.ServedMockName)
			}
		}
		return withOut
	}

	// 39-call custuuid- parity burst (13 recorded customer UUIDs x 3 fresh
	// request_id writes each) verified without vs with WhoServe in both forms.
	forEachForm(r, forms, "Row22_DriverNeverTakesAwayRightAnswer/custuuid_39_writes_parity", func(sub testRunner, form string) Outcome {
		const numCust = 13
		specs := make([]MockSpec, numCust)
		for i := 0; i < numCust; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-custuuid-%02d", i+1),
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: fmt.Sprintf("ok-cu-%02d", i+1),
				Body: map[string]any{
					"request_id":  kitUUID("rec-seq", i+1),
					"customer_id": kitUUID("cust-22", i+1),
					"email":       fmt.Sprintf("cust-%02d@shop.test", i+1),
				},
			}
		}
		built := a.buildMocks(sub, form, specs)
		var lastOut Outcome
		for rep := 0; rep < 3; rep++ {
			for i := 0; i < numCust; i++ {
				sc := defaultScenario(fmt.Sprintf("row22_cu_%d_%d", rep, i), form, ScopeBetweenTests, OpWrite)
				sc.Mocks = built
				sc.Specs = specs
				sc.Live = LiveSpec{
					Op: OpWrite,
					Body: map[string]any{
						"request_id":  kitUUID(fmt.Sprintf("live-cu-r%d", rep+1), i+1),
						"customer_id": kitUUID("cust-22", i+1),
						"email":       fmt.Sprintf("cust-%02d@shop.test", i+1),
					},
				}
				lastOut = assertNeverTakesAway(sub, form, fmt.Sprintf("custuuid[%d/%d]", rep, i), sc)
			}
		}
		return lastOut
	})

	// Additional positive/mixed shapes: open-test own write, masked PII fake,
	// and prefixed customer ID -- none may lose a right answer under WhoServe.
	forEachForm(r, forms, "Row22_DriverNeverTakesAwayRightAnswer/open_test_own_and_masked_parity", func(sub testRunner, form string) Outcome {
		scOwn := defaultScenario("row22_own", form, ScopeOpenTest, OpWrite)
		mOwn := barePauseMock("m-own-r22", "alice@example.com", uuidRec1)
		mOwn.Placement = PlacementOwnTest
		mOwn.Lifetime = models.LifetimePerTest
		scOwn.Specs = []MockSpec{mOwn}
		scOwn.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive1, "email": "alice@example.com"},
		}
		outOwn := assertNeverTakesAway(sub, form, "open_test_own", scOwn)

		scMask := defaultScenario("row22_masked", form, ScopeBetweenTests, OpWrite)
		mMask := barePauseMock("m-mask-r22", "fake-001@masked.test", uuidRec1)
		mMask.Metadata = map[string]string{
			"keployPII":       "masked",
			"keployPIINoise":  "1",
			"keployPIIFields": "email: " + a.fieldPath(form, "email"),
		}
		mMask.MockNoise = []string{"fake-001@masked.test"}
		scMask.Specs = []MockSpec{mMask}
		scMask.Live = LiveSpec{
			Op:   OpWrite,
			Body: map[string]any{"request_id": uuidLive2, "email": "real-alice@corp.com"},
		}
		_ = assertNeverTakesAway(sub, form, "masked_pii", scMask)
		return outOwn
	})
}

func runRow23ScaleCounts(r testRunner, a Adapter, forms []string) {
	r.Helper()

	const (
		scaleRecordings = 30000
		scaleCallers    = 200
		warmProbeCalls  = 40
		maxWarmAllocPer = 200 * 1024 // < 200 KiB/call catches a 30k-element slice/map copy (>=240 KiB)
	)

	forEachForm(r, forms, "Row23_Scale200Callers30kRecordings_CountsAndNoPerCallerCopy", func(sub testRunner, form string) Outcome {
		waveID := "whokit-scale-30k-" + form
		scaleMeta := map[string]string{
			"keployPIIFields": "email: " + a.fieldPath(form, "email"),
		}
		specs := make([]MockSpec, scaleRecordings)
		for i := 0; i < scaleRecordings; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-s30k-%05d", i+1),
				Op:          OpWrite,
				Placement:   PlacementPresentPause,
				Lifetime:    models.LifetimeSession,
				BareReceipt: true,
				ResponseTag: fmt.Sprintf("ok-%05d", i+1),
				Metadata:    scaleMeta,
				Body: map[string]any{
					"request_id": kitUUID("rec-seq", i+1),
					"email":      fmt.Sprintf("rec-%05d@scale.test", i+1),
				},
			}
		}
		built := a.buildMocks(sub, form, specs)

		var (
			answeredOK  atomic.Int64
			refusedOK   atomic.Int64
			wrongServe  atomic.Int64
			maxBuilds   atomic.Int64
			totalLoads  atomic.Int64
			totalCopies atomic.Int64
		)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(scaleCallers)
		for i := 0; i < scaleCallers; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				isRecorded := idx < scaleCallers/2
				sc := defaultScenario(fmt.Sprintf("row23_%s_%d", form, idx), form, ScopeBetweenTests, OpWrite)
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = scaleCallers
				sc.ScaleRecordings = scaleRecordings
				sc.Mocks = built
				if isRecorded {
					recNum := idx + 1
					sc.Live = LiveSpec{
						Op: OpWrite,
						Body: map[string]any{
							"request_id": kitUUID("live-rec-seq", recNum),
							"email":      fmt.Sprintf("rec-%05d@scale.test", recNum),
						},
					}
				} else {
					sc.Live = LiveSpec{
						Op: OpWrite,
						Body: map[string]any{
							"request_id": kitUUID("live-seq", idx+1),
							"email":      fmt.Sprintf("stranger-%05d@unknown.test", idx+1),
						},
					}
				}
				out := a.runScenario(sub, sc)
				if out.Builds > 0 {
					for {
						cur := maxBuilds.Load()
						if out.Builds <= cur || maxBuilds.CompareAndSwap(cur, out.Builds) {
							break
						}
					}
				}
				totalLoads.Add(out.WarmDiskLoads)
				totalCopies.Add(out.PerCallerListCopies)
				if isRecorded {
					wantMock := fmt.Sprintf("m-s30k-%05d", idx+1)
					if out.Served && !out.Refused && (out.ServedMockName == "" || out.ServedMockName == wantMock) {
						answeredOK.Add(1)
					} else {
						wrongServe.Add(1)
					}
				} else {
					if !out.Served && out.Refused {
						refusedOK.Add(1)
					} else {
						wrongServe.Add(1)
					}
				}
			}(i)
		}
		close(start)
		wg.Wait()

		wantHalf := int64(scaleCallers / 2)
		if answeredOK.Load() != wantHalf || refusedOK.Load() != wantHalf || wrongServe.Load() != 0 {
			sub.Fatalf("form=%s 200c x 30k wave correctness failed: answered=%d/%d refused=%d/%d wrong=%d",
				form, answeredOK.Load(), wantHalf, refusedOK.Load(), wantHalf, wrongServe.Load())
		}

		builds := maxBuilds.Load()
		warmLoads := totalLoads.Load()
		listCopies := totalCopies.Load()
		if a.ScaleWaveStats != nil {
			builds, warmLoads, listCopies = a.ScaleWaveStats(waveID)
		} else if a.ColdWaveStats != nil {
			builds, warmLoads = a.ColdWaveStats(waveID)
		}
		if builds > 1 {
			sub.Fatalf("form=%s 200c x 30k wave triggered %d index builds, want <= 1", form, builds)
		}
		if warmLoads > answeredOK.Load() {
			sub.Fatalf("form=%s 200c x 30k wave triggered %d warm loads for %d answered calls, want <= 1 load per answered call (0 for refused)",
				form, warmLoads, answeredOK.Load())
		}
		if listCopies > 0 {
			sub.Fatalf("form=%s 200c x 30k wave copied the 30k list %d times per caller, want 0", form, listCopies)
		}

		// Warm per-caller allocation check: catch O(30,000) slice/map copies
		// per caller even if the adapter does not wire PerCallerListCopies.
		var msBefore, msAfter runtime.MemStats
		runtime.ReadMemStats(&msBefore)
		for i := 0; i < warmProbeCalls; i++ {
			sc := defaultScenario(fmt.Sprintf("row23_warm_%s_%d", form, i), form, ScopeBetweenTests, OpWrite)
			sc.ColdWaveID = waveID
			sc.ScaleRecordings = scaleRecordings
			sc.Mocks = built
			sc.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("rec-other", i+1),
					"email":      fmt.Sprintf("warm-stranger-%05d@unknown.test", i+1),
				},
			}
			out := a.runScenario(sub, sc)
			if out.Served || !out.Refused {
				sub.Fatalf("form=%s warm probe %d must be refused: got out=%+v", form, i, out)
			}
		}
		runtime.ReadMemStats(&msAfter)
		if msAfter.TotalAlloc > msBefore.TotalAlloc {
			perCall := (msAfter.TotalAlloc - msBefore.TotalAlloc) / uint64(warmProbeCalls)
			if perCall > maxWarmAllocPer {
				sub.Fatalf("form=%s warm call over 30k recordings allocated %d bytes/call (limit %d bytes/call): likely copying the 30k list per caller",
					form, perCall, maxWarmAllocPer)
			}
		}

		return Outcome{Served: true, Refused: false, Builds: builds, WarmDiskLoads: warmLoads}
	})
}

func runRow24AppMadeNeverRefused(r testRunner, a Adapter, forms []string) {
	r.Helper()

	const concurrentN = 6

	forEachForm(r, forms, "Row24_AppMadeValueInThisReplayNeverRefusedByHalf1/six_concurrent_app_made_uuids", func(sub testRunner, form string) Outcome {
		specs := make([]MockSpec, concurrentN)
		for i := 0; i < concurrentN; i++ {
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-appmade-%02d", i+1),
				Op:          OpWrite,
				Placement:   PlacementOwnTest,
				Lifetime:    models.LifetimePerTest,
				BareReceipt: true,
				ResponseTag: fmt.Sprintf("ok-am-%02d", i+1),
				Body: map[string]any{
					"request_id":  kitUUID("rec-seq", i+1),
					"customer_id": kitUUID("cust-24", i+1),
				},
			}
		}
		built := a.buildMocks(sub, form, specs)

		// First confirm what the parser serves WITHOUT WhoServe on call 0.
		baseSc := defaultScenario("row24_baseline", form, ScopeOpenTest, OpWrite)
		baseSc.DisableWhoServe = true
		baseSc.Mocks = built
		baseSc.Specs = specs
		baseSc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id":  uuidLive1,
				"customer_id": kitUUID("cust-live", 1),
			},
		}
		baseOut := a.runScenario(sub, baseSc)

		// Now fire 6 concurrent calls with freshly minted app UUIDs in
		// customer_id under a COMPLETE index: Half 1 MUST NEVER fast-refuse.
		var (
			fastRefusedCnt atomic.Int64
			lostRightCnt   atomic.Int64
		)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(concurrentN)
		for i := 0; i < concurrentN; i++ {
			go func(idx int) {
				defer wg.Done()
				<-start
				sc := defaultScenario(fmt.Sprintf("row24_conc_%d", idx), form, ScopeOpenTest, OpWrite)
				sc.ColdWaveID = "whokit-row24-appmade-" + form
				sc.ConcurrentCallers = concurrentN
				sc.Mocks = built
				sc.Specs = specs
				sc.Live = LiveSpec{
					Op: OpWrite,
					Body: map[string]any{
						"request_id":  kitUUID("live-seq", idx+1),
						"customer_id": kitUUID("cust-live", idx+1),
					},
				}
				out := a.runScenario(sub, sc)
				if out.FastRefused || (out.Refused && !out.FallbackCalled) {
					fastRefusedCnt.Add(1)
				}
				if baseOut.Served && !baseOut.Refused && (!out.Served || out.Refused) {
					lostRightCnt.Add(1)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if fastRefusedCnt.Load() > 0 {
			sub.Fatalf("form=%s Half 1 fast-refused %d/%d concurrent app-made UUID calls (must only refuse non-app-made values)",
				form, fastRefusedCnt.Load(), concurrentN)
		}
		if lostRightCnt.Load() > 0 {
			sub.Fatalf("form=%s WhoServe took away %d/%d right answers for concurrent app-made UUID calls that served without driver",
				form, lostRightCnt.Load(), concurrentN)
		}
		return Outcome{Served: baseOut.Served, Refused: false}
	})
}
