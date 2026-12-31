package whokit

import (
	"fmt"

	"go.keploy.io/server/v3/pkg/models"
)

// runRow31MaskedWHOInboundOrigin enforces the opt-in PII-masked WHO origin
// rule (custmail- and custpat-) through Adapter.ExecuteRealEntry (the parser's
// real MatchType / MockOutgoing entry point) across all five doors:
//
//  1. DoorOpenSmall: open test, small recorded set (writes + reads, the released version
//     and modern opt-in PII masking, e-mail + custom pattern CUST-*, plus
//     constant not-in-inbound support@shop-mail.com staying answered).
//  2. DoorOpenLarge: open test, large recorded set (512+ same-shape mocks).
//  3. DoorPauseBetween: pause between tests (clear C refused; masked without
//     open-test inbound stays unchanged vs Row 14 / Row 30).
//  4. DoorBeforeFirstTest: before the first test (startup own customer wins,
//     clear C never steals A/B).
//  5. DoorClosestFallback: last "closest" fallback door (unrecorded clear C
//     with masked came-in A & B MUST still be refused, never stealing A/B).
func runRow31MaskedWHOInboundOrigin(r testRunner, a Adapter, forms []string) {
	r.Helper()

	type threeCustomerCase struct {
		name         string
		piiStamp     string
		piiKind      string
		withPIINoise bool
		custA        string
		custB        string
		custC        string
		uuidFam      string
	}

	writeCases := []threeCustomerCase{
		{
			name:         "email_v31323_three_customers_c_never_recorded",
			piiStamp:     "v1:e0c3687e6a1c03341f221cfb",
			piiKind:      "email",
			withPIINoise: false,
			custA:        "fndgp.yezjxd@shop-mail.com",
			custB:        "acgwx.scgyk@shop-mail.com",
			custC:        "charlie.never@shop-mail.com",
			uuidFam:      "r31-em-v3",
		},
		{
			name:         "email_modern_piinoise_three_customers_c_never_recorded",
			piiStamp:     "masked",
			piiKind:      "email",
			withPIINoise: true,
			custA:        "fndgp.yezjxd@shop-mail.com",
			custB:        "acgwx.scgyk@shop-mail.com",
			custC:        "charlie.never@shop-mail.com",
			uuidFam:      "r31-em-mod",
		},
		{
			name:         "custom_pattern_v31323_three_customers_c_never_recorded",
			piiStamp:     "v1:cdb1df36e3430f4c36266ef2",
			piiKind:      "custom",
			withPIINoise: false,
			custA:        "CUST-92598",
			custB:        "CUST-63070",
			custC:        "CUST-44444",
			uuidFam:      "r31-pat-v3",
		},
		{
			name:         "custom_pattern_modern_piinoise_three_customers_c_never_recorded",
			piiStamp:     "masked",
			piiKind:      "custom",
			withPIINoise: true,
			custA:        "CUST-92598",
			custB:        "CUST-63070",
			custC:        "CUST-44444",
			uuidFam:      "r31-pat-mod",
		},
	}

	buildMaskedMock := func(form, name, custVal, reqID, respTag string, op OperationKind, placement Placement, lifetime models.Lifetime, piiStamp, piiKind string, withPIINoise bool) MockSpec {
		var meta map[string]string
		var noise []string
		if piiStamp != "" {
			meta = map[string]string{
				"keployPII":       piiStamp,
				"keployPIIFields": piiKind + ": " + a.fieldPath(form, "customer"),
			}
			if withPIINoise {
				meta["keployPIINoise"] = "1"
				noise = []string{custVal}
			}
		}
		return MockSpec{
			Name:        name,
			Op:          op,
			Placement:   placement,
			Lifetime:    lifetime,
			BareReceipt: op == OpWrite,
			ResponseTag: respTag,
			Metadata:    meta,
			MockNoise:   noise,
			Body: map[string]any{
				"request_id": reqID,
				"customer":   custVal,
			},
		}
	}

	// Door 1 (DoorOpenSmall): open test, small recorded set.
	for _, tc := range writeCases {
		cc := tc
		forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/"+cc.name, func(sub testRunner, form string) Outcome {
			specs := []MockSpec{
				buildMaskedMock(form, "m-r31-a1", cc.custA, kitUUID(cc.uuidFam, 1), "rcpt-a1", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
				buildMaskedMock(form, "m-r31-a2", cc.custA, kitUUID(cc.uuidFam, 2), "rcpt-a2", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
				buildMaskedMock(form, "m-r31-b1", cc.custB, kitUUID(cc.uuidFam, 3), "rcpt-b1", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
			}
			built := a.buildMocks(sub, form, specs)
			inbound := []string{cc.custA, cc.custB}

			scC := defaultScenario("row31_"+cc.name+"_c", form, ScopeOpenTest, OpWrite)
			scC.Door = DoorOpenSmall
			scC.Specs = specs
			scC.Mocks = built
			scC.InboundValues = inbound
			scC.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID(cc.uuidFam, 10),
					"customer":   cc.custC,
				},
			}
			outC := a.runRealEntryScenario(sub, scC)
			if outC.Served || !outC.Refused {
				sub.Fatalf("form=%s door=open_small %s: never-recorded customer C (%q) must be refused (never steal A/B receipt): got out=%+v",
					form, cc.name, cc.custC, outC)
			}

			scA := defaultScenario("row31_"+cc.name+"_a", form, ScopeOpenTest, OpWrite)
			scA.Door = DoorOpenSmall
			scA.Specs = specs
			scA.Mocks = built
			scA.InboundValues = inbound
			scA.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID(cc.uuidFam, 11),
					"customer":   cc.custA,
				},
			}
			outA := a.runRealEntryScenario(sub, scA)
			if !outA.Served || outA.Refused {
				sub.Fatalf("form=%s door=open_small %s: recorded customer A (%q) must be served: got out=%+v",
					form, cc.name, cc.custA, outA)
			}
			if outA.ServedMockName != "" && outA.ServedMockName != "m-r31-a1" && outA.ServedMockName != "m-r31-a2" {
				sub.Fatalf("form=%s door=open_small %s: customer A stole wrong mock %q (want m-r31-a1 or m-r31-a2)",
					form, cc.name, outA.ServedMockName)
			}

			scB := defaultScenario("row31_"+cc.name+"_b", form, ScopeOpenTest, OpWrite)
			scB.Door = DoorOpenSmall
			scB.Specs = specs
			scB.Mocks = built
			scB.InboundValues = inbound
			scB.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID(cc.uuidFam, 12),
					"customer":   cc.custB,
				},
			}
			outB := a.runRealEntryScenario(sub, scB)
			if !outB.Served || outB.Refused {
				sub.Fatalf("form=%s door=open_small %s: recorded customer B (%q) must be served: got out=%+v",
					form, cc.name, cc.custB, outB)
			}
			if outB.ServedMockName != "" && outB.ServedMockName != "m-r31-b1" {
				sub.Fatalf("form=%s door=open_small %s: customer B stole wrong mock %q (want m-r31-b1)",
					form, cc.name, outB.ServedMockName)
			}
			return outC
		})
	}

	// Point 2 (DoorOpenSmall): constant masked value NOT in InboundValues stays
	// answered and is never fast-refused.
	forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/constant_masked_not_in_inbound_stays_answered", func(sub testRunner, form string) Outcome {
		specs := []MockSpec{
			buildMaskedMock(form, "m-r31-const", "fake-support@masked.test", kitUUID("r31-const", 1), "rcpt-support", OpWrite, PlacementOwnTest, models.LifetimePerTest, "v1:e0c3687e6a1c03341f221cfb", "email", false),
		}
		built := a.buildMocks(sub, form, specs)
		inbound := []string{"fndgp.yezjxd@shop-mail.com", "acgwx.scgyk@shop-mail.com"}

		baseSc := defaultScenario("row31_const_without", form, ScopeOpenTest, OpWrite)
		baseSc.Door = DoorOpenSmall
		baseSc.DisableWhoServe = true
		baseSc.Specs = specs
		baseSc.Mocks = built
		baseSc.InboundValues = inbound
		baseSc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": kitUUID("r31-const", 2),
				"customer":   "support@shop-mail.com",
			},
		}
		baseOut := a.runRealEntryScenario(sub, baseSc)

		withSc := baseSc
		withSc.Name = "row31_const_with"
		withSc.DisableWhoServe = false
		withOut := a.runRealEntryScenario(sub, withSc)
		if withOut.FastRefused || (withOut.Refused && !withOut.FallbackCalled) {
			sub.Fatalf("form=%s constant masked value not in InboundValues must NOT be fast-refused: got out=%+v", form, withOut)
		}
		if baseOut.Served && !baseOut.Refused && (!withOut.Served || withOut.Refused) {
			sub.Fatalf("form=%s constant masked value served without driver (mock=%q) but lost with driver (out=%+v)",
				form, baseOut.ServedMockName, withOut)
		}
		return withOut
	})

	// Point 4 reads (DoorOpenSmall): reads follow the exact same rule.
	if a.SupportsReadRefusal {
		readCases := []threeCustomerCase{
			writeCases[0],
			writeCases[2],
		}
		for _, rc := range readCases {
			cc := rc
			forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/read_"+cc.piiKind+"_c_never_recorded", func(sub testRunner, form string) Outcome {
				specs := []MockSpec{
					buildMaskedMock(form, "r-r31-a1", cc.custA, kitUUID(cc.uuidFam, 21), "read-a1", OpRead, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
					buildMaskedMock(form, "r-r31-b1", cc.custB, kitUUID(cc.uuidFam, 22), "read-b1", OpRead, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
				}
				built := a.buildMocks(sub, form, specs)
				inbound := []string{cc.custA, cc.custB}

				scC := defaultScenario("row31_read_"+cc.piiKind+"_c", form, ScopeOpenTest, OpRead)
				scC.Door = DoorOpenSmall
				scC.Specs = specs
				scC.Mocks = built
				scC.InboundValues = inbound
				scC.Live = LiveSpec{
					Op: OpRead,
					Body: map[string]any{
						"request_id": kitUUID(cc.uuidFam, 30),
						"customer":   cc.custC,
					},
				}
				outC := a.runRealEntryScenario(sub, scC)
				if outC.Served || !outC.Refused {
					sub.Fatalf("form=%s read %s: never-recorded customer C (%q) must be refused: got out=%+v",
						form, cc.piiKind, cc.custC, outC)
				}

				scA := defaultScenario("row31_read_"+cc.piiKind+"_a", form, ScopeOpenTest, OpRead)
				scA.Door = DoorOpenSmall
				scA.Specs = specs
				scA.Mocks = built
				scA.InboundValues = inbound
				scA.Live = LiveSpec{
					Op: OpRead,
					Body: map[string]any{
						"request_id": kitUUID(cc.uuidFam, 31),
						"customer":   cc.custA,
					},
				}
				outA := a.runRealEntryScenario(sub, scA)
				if !outA.Served || outA.Refused {
					sub.Fatalf("form=%s read %s: recorded customer A (%q) must be served: got out=%+v",
						form, cc.piiKind, cc.custA, outA)
				}
				if outA.ServedMockName != "" && outA.ServedMockName != "r-r31-a1" {
					sub.Fatalf("form=%s read %s: customer A stole wrong mock %q (want r-r31-a1)",
						form, cc.piiKind, outA.ServedMockName)
				}
				return outC
			})
		}
	}

	// Door 2 (DoorOpenLarge): open test, large recorded set (512 same-shape
	// mocks alongside own masked A & B) -- catches parsers that only wire
	// WhoServe on small sets or skip large-set shape-bucket paths.
	const largeSetNoise = 512
	for _, tc := range []threeCustomerCase{writeCases[0], writeCases[2]} {
		cc := tc
		forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_open_large_"+cc.piiKind+"_c_never_recorded", func(sub testRunner, form string) Outcome {
			specs := make([]MockSpec, 0, largeSetNoise+3)
			specs = append(specs,
				buildMaskedMock(form, "m-r31-lg-a1", cc.custA, kitUUID("r31-lg-"+cc.piiKind, 1), "rcpt-lg-a1", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
				buildMaskedMock(form, "m-r31-lg-a2", cc.custA, kitUUID("r31-lg-"+cc.piiKind, 2), "rcpt-lg-a2", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
				buildMaskedMock(form, "m-r31-lg-b1", cc.custB, kitUUID("r31-lg-"+cc.piiKind, 3), "rcpt-lg-b1", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise),
			)
			for i := 0; i < largeSetNoise; i++ {
				var otherCust string
				if cc.piiKind == "email" {
					otherCust = fmt.Sprintf("pool-%04d@shop-mail.com", i+1)
				} else {
					otherCust = fmt.Sprintf("CUST-%05d", 20000+i)
				}
				specs = append(specs, buildMaskedMock(form, fmt.Sprintf("m-r31-lg-p%04d", i+1), otherCust, kitUUID("r31-lg-p-"+cc.piiKind, i+1), fmt.Sprintf("rcpt-lg-p%04d", i+1), OpWrite, PlacementPresentPause, models.LifetimeSession, "", "", false))
			}
			built := a.buildMocks(sub, form, specs)
			inbound := []string{cc.custA, cc.custB}

			scC := defaultScenario("row31_open_large_"+cc.piiKind+"_c", form, ScopeOpenTest, OpWrite)
			scC.Door = DoorOpenLarge
			scC.Specs = specs
			scC.Mocks = built
			scC.InboundValues = inbound
			scC.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-lg-"+cc.piiKind, 900),
					"customer":   cc.custC,
				},
			}
			outC := a.runRealEntryScenario(sub, scC)
			if outC.Served || !outC.Refused {
				sub.Fatalf("form=%s door=open_large %s: never-recorded customer C (%q) must be refused: got out=%+v",
					form, cc.piiKind, cc.custC, outC)
			}

			scB := defaultScenario("row31_open_large_"+cc.piiKind+"_b", form, ScopeOpenTest, OpWrite)
			scB.Door = DoorOpenLarge
			scB.Specs = specs
			scB.Mocks = built
			scB.InboundValues = inbound
			scB.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-lg-"+cc.piiKind, 901),
					"customer":   cc.custB,
				},
			}
			outB := a.runRealEntryScenario(sub, scB)
			if !outB.Served || outB.Refused {
				sub.Fatalf("form=%s door=open_large %s: recorded customer B (%q) must be served: got out=%+v",
					form, cc.piiKind, cc.custB, outB)
			}
			if outB.ServedMockName != "" && outB.ServedMockName != "m-r31-lg-b1" {
				sub.Fatalf("form=%s door=open_large %s: customer B stole wrong mock %q (want m-r31-lg-b1)",
					form, cc.piiKind, outB.ServedMockName)
			}
			return outC
		})
	}

	// Door 3 (DoorPauseBetween): pause between tests.
	// (a) Clear A & B in pause -> never-recorded C MUST be refused (proves
	//     WhoServe is asked at the pause door), A & B served their own mocks.
	for _, tc := range []threeCustomerCase{writeCases[0], writeCases[2]} {
		cc := tc
		forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_pause_between_clear_"+cc.piiKind+"_c_refused", func(sub testRunner, form string) Outcome {
			specs := []MockSpec{
				buildMaskedMock(form, "m-r31-p-a1", cc.custA, kitUUID("r31-p-"+cc.piiKind, 1), "rcpt-p-a1", OpWrite, PlacementPresentPause, models.LifetimeSession, "", "", false),
				buildMaskedMock(form, "m-r31-p-b1", cc.custB, kitUUID("r31-p-"+cc.piiKind, 2), "rcpt-p-b1", OpWrite, PlacementPresentPause, models.LifetimeSession, "", "", false),
			}
			built := a.buildMocks(sub, form, specs)

			scC := defaultScenario("row31_pause_"+cc.piiKind+"_c", form, ScopeBetweenTests, OpWrite)
			scC.Door = DoorPauseBetween
			scC.Specs = specs
			scC.Mocks = built
			scC.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-p-"+cc.piiKind, 10),
					"customer":   cc.custC,
				},
			}
			outC := a.runRealEntryScenario(sub, scC)
			if outC.Served || !outC.Refused {
				sub.Fatalf("form=%s door=pause_between %s: never-recorded customer C (%q) must be refused: got out=%+v",
					form, cc.piiKind, cc.custC, outC)
			}

			scB := defaultScenario("row31_pause_"+cc.piiKind+"_b", form, ScopeBetweenTests, OpWrite)
			scB.Door = DoorPauseBetween
			scB.Specs = specs
			scB.Mocks = built
			scB.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-p-"+cc.piiKind, 11),
					"customer":   cc.custB,
				},
			}
			outB := a.runRealEntryScenario(sub, scB)
			if !outB.Served || outB.Refused {
				sub.Fatalf("form=%s door=pause_between %s: recorded customer B (%q) must be served: got out=%+v",
					form, cc.piiKind, cc.custB, outB)
			}
			if outB.ServedMockName != "" && outB.ServedMockName != "m-r31-p-b1" {
				sub.Fatalf("form=%s door=pause_between %s: customer B stole wrong mock %q (want m-r31-p-b1)",
					form, cc.piiKind, outB.ServedMockName)
			}
			return outC
		})
	}

	// (b) Masked WHO outside an open test (ScopeBetweenTests, no inbound) ->
	//     nothing changes vs Row 14 / Row 30 (no fast-refuse).
	forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/between_tests_unchanged", func(sub testRunner, form string) Outcome {
		specs := []MockSpec{
			buildMaskedMock(form, "m-r31-bt-a", "fndgp.yezjxd@shop-mail.com", kitUUID("r31-bt", 1), "rcpt-bt-a", OpWrite, PlacementPresentPause, models.LifetimeSession, "v1:e0c3687e6a1c03341f221cfb", "email", false),
			buildMaskedMock(form, "m-r31-bt-b", "acgwx.scgyk@shop-mail.com", kitUUID("r31-bt", 2), "rcpt-bt-b", OpWrite, PlacementPresentPause, models.LifetimeSession, "v1:e0c3687e6a1c03341f221cfb", "email", false),
		}
		sc := defaultScenario("row31_between_tests", form, ScopeBetweenTests, OpWrite)
		sc.Door = DoorPauseBetween
		sc.Specs = specs
		sc.Live = LiveSpec{
			Op: OpWrite,
			Body: map[string]any{
				"request_id": kitUUID("r31-bt", 3),
				"customer":   "charlie.never@shop-mail.com",
			},
		}
		out := a.runRealEntryScenario(sub, sc)
		if out.FastRefused || (out.Refused && !out.FallbackCalled) {
			sub.Fatalf("form=%s between-tests masked WHO must remain unchanged (no fast-refuse): got out=%+v", form, out)
		}
		return out
	})

	// Door 4 (DoorBeforeFirstTest): app start before the first test opens.
	// Startup own customer B & A must get their own recordings, and unrecorded
	// clear customer C must NEVER steal A's or B's startup recording.
	for _, tc := range []threeCustomerCase{writeCases[0], writeCases[2]} {
		cc := tc
		forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_before_first_test_"+cc.piiKind+"_never_steals", func(sub testRunner, form string) Outcome {
			specs := []MockSpec{
				buildMaskedMock(form, "m-r31-st-a1", cc.custA, kitUUID("r31-st-"+cc.piiKind, 1), "rcpt-st-a1", OpWrite, PlacementStartup, models.LifetimeSession, "", "", false),
				buildMaskedMock(form, "m-r31-st-b1", cc.custB, kitUUID("r31-st-"+cc.piiKind, 2), "rcpt-st-b1", OpWrite, PlacementStartup, models.LifetimeSession, "", "", false),
			}
			built := a.buildMocks(sub, form, specs)

			scC := defaultScenario("row31_before_first_"+cc.piiKind+"_c", form, ScopeBeforeFirstTest, OpWrite)
			scC.Door = DoorBeforeFirstTest
			scC.Specs = specs
			scC.Mocks = built
			scC.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-st-"+cc.piiKind, 10),
					"customer":   cc.custC,
				},
			}
			outC := a.runRealEntryScenario(sub, scC)
			if outC.Served {
				sub.Fatalf("form=%s door=before_first_test %s: never-recorded customer C (%q) stole startup mock %q: out=%+v",
					form, cc.piiKind, cc.custC, outC.ServedMockName, outC)
			}

			scB := defaultScenario("row31_before_first_"+cc.piiKind+"_b", form, ScopeBeforeFirstTest, OpWrite)
			scB.Door = DoorBeforeFirstTest
			scB.Specs = specs
			scB.Mocks = built
			scB.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-st-"+cc.piiKind, 11),
					"customer":   cc.custB,
				},
			}
			outB := a.runRealEntryScenario(sub, scB)
			if !outB.Served || outB.Refused {
				sub.Fatalf("form=%s door=before_first_test %s: startup customer B (%q) must be served: got out=%+v",
					form, cc.piiKind, cc.custB, outB)
			}
			if outB.ServedMockName != "" && outB.ServedMockName != "m-r31-st-b1" {
				sub.Fatalf("form=%s door=before_first_test %s: startup customer B stole wrong mock %q (want m-r31-st-b1)",
					form, cc.piiKind, outB.ServedMockName)
			}
			return outC
		})
	}

	// Door 5 (DoorClosestFallback): the last "closest" fallback door.
	// Recorded masked A & B (came in with this test) carry a differing non-WHO
	// dynamic field so exact/fast paths fall through to the last fallback door.
	// Unrecorded clear C MUST still be refused (never steal A's or B's receipt).
	for _, tc := range []threeCustomerCase{writeCases[0], writeCases[2]} {
		cc := tc
		forEachForm(r, forms, "Row31_MaskedWHOInboundOriginRefusesUnrecordedCustomer/door_closest_fallback_"+cc.piiKind+"_c_never_recorded", func(sub testRunner, form string) Outcome {
			mA := buildMaskedMock(form, "m-r31-fb-a1", cc.custA, kitUUID("r31-fb-"+cc.piiKind, 1), "rcpt-fb-a1", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise)
			mA.Body["trace_note"] = "rec-fallback-v1"
			mB := buildMaskedMock(form, "m-r31-fb-b1", cc.custB, kitUUID("r31-fb-"+cc.piiKind, 2), "rcpt-fb-b1", OpWrite, PlacementOwnTest, models.LifetimePerTest, cc.piiStamp, cc.piiKind, cc.withPIINoise)
			mB.Body["trace_note"] = "rec-fallback-v1"
			specs := []MockSpec{mA, mB}
			built := a.buildMocks(sub, form, specs)
			inbound := []string{cc.custA, cc.custB}

			scC := defaultScenario("row31_closest_fb_"+cc.piiKind+"_c", form, ScopeOpenTest, OpWrite)
			scC.Door = DoorClosestFallback
			scC.ForceClosestFallback = true
			scC.Specs = specs
			scC.Mocks = built
			scC.InboundValues = inbound
			scC.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": kitUUID("r31-fb-"+cc.piiKind, 10),
					"customer":   cc.custC,
					"trace_note": "live-fallback-v2",
				},
			}
			outC := a.runRealEntryScenario(sub, scC)
			if outC.Served || !outC.Refused {
				sub.Fatalf("form=%s door=closest_fallback %s: never-recorded customer C (%q) must be refused at last fallback door (never steal A/B receipt): got out=%+v",
					form, cc.piiKind, cc.custC, outC)
			}
			return outC
		})
	}
}
