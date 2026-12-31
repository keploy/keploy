package whokit

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"go.keploy.io/server/v3/pkg/models"
)

// runRow32EqualFirstUnusedOwnRecordingAlwaysWins enforces the "equal first"
// invariant through Adapter.ExecuteRealEntry (the parser's real MatchType /
// MockOutgoing entry point) across all five doors:
//
// An unused own recording that equals the live call verbatim (without
// consulting any mask or noise mark) MUST win first, before every other rule.
// Covers three customers (A, B, C) replayed in B-before-A order across
// customer number, e-mail, and phone forms, both clear and under opt-in PII
// masking (including bare "<kind>: <mock_kind>" metadata as in the released version gRPC
// recordings), for both 1 caller and 200 concurrent callers under -race, and
// across DoorOpenSmall, DoorOpenLarge, DoorPauseBetween, DoorBeforeFirstTest,
// and DoorClosestFallback.
func runRow32EqualFirstUnusedOwnRecordingAlwaysWins(r testRunner, a Adapter, forms []string) {
	r.Helper()

	type equalFirstCase struct {
		name     string
		masked   bool
		bareKind bool
		piiStamp string
		piiKind  string
		custA    string
		custB    string
		custC    string
		uuidFam  string
	}

	cases := []equalFirstCase{
		{
			name:    "number_clear_b_before_a",
			masked:  false,
			custA:   "CUST-92598",
			custB:   "CUST-63070",
			custC:   "CUST-18421",
			uuidFam: "r32-num-clr",
		},
		{
			name:     "number_masked_b_before_a",
			masked:   true,
			piiStamp: "v1:cdb1df36e3430f4c36266ef2",
			piiKind:  "custom",
			custA:    "CUST-92598",
			custB:    "CUST-63070",
			custC:    "CUST-18421",
			uuidFam:  "r32-num-msk",
		},
		{
			name:    "email_clear_b_before_a",
			masked:  false,
			custA:   "fndgp.yezjxd@shop-mail.com",
			custB:   "acgwx.scgyk@shop-mail.com",
			custC:   "klmnp.qrsuv@shop-mail.com",
			uuidFam: "r32-em-clr",
		},
		{
			name:     "email_masked_b_before_a",
			masked:   true,
			piiStamp: "v1:e0c3687e6a1c03341f221cfb",
			piiKind:  "email",
			custA:    "fndgp.yezjxd@shop-mail.com",
			custB:    "acgwx.scgyk@shop-mail.com",
			custC:    "klmnp.qrsuv@shop-mail.com",
			uuidFam:  "r32-em-msk",
		},
		{
			name:     "email_masked_bare_kind_b_before_a",
			masked:   true,
			bareKind: true,
			piiStamp: "v1:e0c3687e6a1c03341f221cfb",
			piiKind:  "email",
			custA:    "fndgp.yezjxd@shop-mail.com",
			custB:    "acgwx.scgyk@shop-mail.com",
			custC:    "klmnp.qrsuv@shop-mail.com",
			uuidFam:  "r32-em-bare",
		},
		{
			name:    "phone_clear_b_before_a",
			masked:  false,
			custA:   "+15550192598",
			custB:   "+15550163070",
			custC:   "+15550118421",
			uuidFam: "r32-ph-clr",
		},
		{
			name:     "phone_masked_b_before_a",
			masked:   true,
			piiStamp: "v1:f7825081ac7426df530baa9d",
			piiKind:  "phone",
			custA:    "+15550192598",
			custB:    "+15550163070",
			custC:    "+15550118421",
			uuidFam:  "r32-ph-msk",
		},
	}

	buildSpec := func(form, name, reqID, custVal, respTag string, placement Placement, lifetime models.Lifetime, tc equalFirstCase) MockSpec {
		var meta map[string]string
		if tc.masked {
			target := a.fieldPath(form, "customer")
			if tc.bareKind {
				target = strings.ToLower(strings.TrimSpace(string(a.Kind)))
			}
			meta = map[string]string{
				"keployPII":       tc.piiStamp,
				"keployPIIFields": tc.piiKind + ": " + target,
			}
		}
		return MockSpec{
			Name:        name,
			Op:          OpWrite,
			Placement:   placement,
			Lifetime:    lifetime,
			BareReceipt: true,
			ResponseTag: respTag,
			Metadata:    meta,
			Body: map[string]any{
				"request_id": reqID,
				"customer":   custVal,
			},
		}
	}

	verifyOrderBCA := func(sub testRunner, form, prefix string, door Door, scope Scope, forceClosest bool, specs []MockSpec, built []*models.Mock, inbound []string, reqA, reqB, reqC, custA, custB, custC, nameA, nameB, nameC string) Outcome {
		sub.Helper()
		type callStep struct {
			label    string
			reqID    string
			custVal  string
			wantMock string
		}
		order := []callStep{
			{label: "b_first", reqID: reqB, custVal: custB, wantMock: nameB},
			{label: "c_second", reqID: reqC, custVal: custC, wantMock: nameC},
			{label: "a_third", reqID: reqA, custVal: custA, wantMock: nameA},
		}
		var firstOut Outcome
		for i, step := range order {
			sc := defaultScenario(prefix+"_"+step.label, form, scope, OpWrite)
			sc.Door = door
			sc.ForceClosestFallback = forceClosest
			sc.Specs = specs
			sc.Mocks = built
			sc.InboundValues = inbound
			sc.Live = LiveSpec{
				Op: OpWrite,
				Body: map[string]any{
					"request_id": step.reqID,
					"customer":   step.custVal,
				},
			}
			out := a.runRealEntryScenario(sub, sc)
			if i == 0 {
				firstOut = out
			}
			if !out.Served || out.Refused {
				sub.Fatalf("form=%s door=%s %s (%s): unused equal recording %q must be served: got out=%+v",
					form, door, prefix, step.label, step.wantMock, out)
			}
			if out.ServedMockName != "" && out.ServedMockName != step.wantMock {
				sub.Fatalf("form=%s door=%s %s (%s): equal recording %q must win first (not %q)",
					form, door, prefix, step.label, step.wantMock, out.ServedMockName)
			}
		}
		return firstOut
	}

	// Door 1 (DoorOpenSmall): 1-caller matrix, recorded [A, B, C], replayed [B, C, A].
	for _, tc := range cases {
		cc := tc
		forEachForm(r, forms, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/"+cc.name, func(sub testRunner, form string) Outcome {
			reqA := kitUUID(cc.uuidFam, 1)
			reqB := kitUUID(cc.uuidFam, 2)
			reqC := kitUUID(cc.uuidFam, 3)
			specs := []MockSpec{
				buildSpec(form, "m-r32-a", reqA, cc.custA, "rcpt-a", PlacementOwnTest, models.LifetimePerTest, cc),
				buildSpec(form, "m-r32-b", reqB, cc.custB, "rcpt-b", PlacementOwnTest, models.LifetimePerTest, cc),
				buildSpec(form, "m-r32-c", reqC, cc.custC, "rcpt-c", PlacementOwnTest, models.LifetimePerTest, cc),
			}
			built := a.buildMocks(sub, form, specs)
			inbound := []string{cc.custA, cc.custB, cc.custC}
			return verifyOrderBCA(sub, form, "row32_"+cc.name, DoorOpenSmall, ScopeOpenTest, false, specs, built, inbound, reqA, reqB, reqC, cc.custA, cc.custB, cc.custC, "m-r32-a", "m-r32-b", "m-r32-c")
		})
	}

	// Door 1 (DoorOpenSmall): 200-caller concurrent wave under -race, reversed
	// B-before-A order across number / e-mail / phone, clear + opt-in masked.
	forEachForm(r, forms, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/200_callers_clear_and_masked_b_before_a", func(sub testRunner, form string) Outcome {
		const nCallers = 200
		waveID := "whokit-row32-eqfirst-200-" + form

		specs := make([]MockSpec, nCallers)
		reqIDs := make([]string, nCallers)
		custVals := make([]string, nCallers)
		for i := 0; i < nCallers; i++ {
			reqIDs[i] = kitUUID("r32-200", i+1)
			var (
				custVal  string
				piiKind  string
				piiStamp string
			)
			switch i % 3 {
			case 0:
				custVal = fmt.Sprintf("CUST-%05d", 10000+i)
				piiKind = "custom"
				piiStamp = "v1:cdb1df36e3430f4c36266ef2"
			case 1:
				custVal = fmt.Sprintf("u%03d.eq@shop-mail.com", i)
				piiKind = "email"
				piiStamp = "v1:e0c3687e6a1c03341f221cfb"
			default:
				custVal = fmt.Sprintf("+155502%05d", i)
				piiKind = "phone"
				piiStamp = "v1:f7825081ac7426df530baa9d"
			}
			custVals[i] = custVal

			var meta map[string]string
			if i >= nCallers/2 {
				meta = map[string]string{
					"keployPII":       piiStamp,
					"keployPIIFields": piiKind + ": " + a.fieldPath(form, "customer"),
				}
			}
			specs[i] = MockSpec{
				Name:        fmt.Sprintf("m-r32-200-%03d", i),
				Op:          OpWrite,
				Placement:   PlacementOwnTest,
				Lifetime:    models.LifetimePerTest,
				BareReceipt: true,
				ResponseTag: fmt.Sprintf("rcpt-200-%03d", i),
				Metadata:    meta,
				Body: map[string]any{
					"request_id": reqIDs[i],
					"customer":   custVal,
				},
			}
		}
		built := a.buildMocks(sub, form, specs)

		var (
			rightOK   atomic.Int64
			wrongMock atomic.Int64
			refused   atomic.Int64
		)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(nCallers)
		for g := 0; g < nCallers; g++ {
			go func(slot int) {
				defer wg.Done()
				<-start
				idx := nCallers - 1 - slot
				wantMock := fmt.Sprintf("m-r32-200-%03d", idx)
				sc := defaultScenario(fmt.Sprintf("row32_200_%s_%03d", form, idx), form, ScopeOpenTest, OpWrite)
				sc.Door = DoorOpenSmall
				sc.ColdWaveID = waveID
				sc.ConcurrentCallers = nCallers
				sc.Specs = specs
				sc.Mocks = built
				sc.InboundValues = custVals
				sc.Live = LiveSpec{
					Op: OpWrite,
					Body: map[string]any{
						"request_id": reqIDs[idx],
						"customer":   custVals[idx],
					},
				}
				out := a.runRealEntryScenario(sub, sc)
				if !out.Served || out.Refused {
					refused.Add(1)
					return
				}
				if out.ServedMockName != "" && out.ServedMockName != wantMock {
					wrongMock.Add(1)
					return
				}
				rightOK.Add(1)
			}(g)
		}
		close(start)
		wg.Wait()

		if rightOK.Load() != nCallers || wrongMock.Load() != 0 || refused.Load() != 0 {
			sub.Fatalf("form=%s Row 32 200-caller equal-first wave failed: right=%d/%d wrongMock=%d refused=%d",
				form, rightOK.Load(), nCallers, wrongMock.Load(), refused.Load())
		}
		return Outcome{Served: true, Refused: false}
	})

	// Doors 2-5: verify "equal first" (B before A, masked email + clear number)
	// across DoorOpenLarge (512+ mocks), DoorPauseBetween, DoorBeforeFirstTest,
	// and DoorClosestFallback.
	doorCases := []equalFirstCase{
		cases[3], // email_masked_b_before_a
		cases[0], // number_clear_b_before_a
	}

	// Door 2: DoorOpenLarge
	const largeSetNoise = 512
	for _, tc := range doorCases {
		cc := tc
		forEachForm(r, forms, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/door_open_large_"+cc.name, func(sub testRunner, form string) Outcome {
			reqA := kitUUID("r32-lg-"+cc.uuidFam, 1)
			reqB := kitUUID("r32-lg-"+cc.uuidFam, 2)
			reqC := kitUUID("r32-lg-"+cc.uuidFam, 3)
			specs := make([]MockSpec, 0, largeSetNoise+3)
			specs = append(specs,
				buildSpec(form, "m-r32-lg-a", reqA, cc.custA, "rcpt-lg-a", PlacementOwnTest, models.LifetimePerTest, cc),
				buildSpec(form, "m-r32-lg-b", reqB, cc.custB, "rcpt-lg-b", PlacementOwnTest, models.LifetimePerTest, cc),
				buildSpec(form, "m-r32-lg-c", reqC, cc.custC, "rcpt-lg-c", PlacementOwnTest, models.LifetimePerTest, cc),
			)
			for i := 0; i < largeSetNoise; i++ {
				specs = append(specs, MockSpec{
					Name:        fmt.Sprintf("m-r32-lg-p%04d", i+1),
					Op:          OpWrite,
					Placement:   PlacementPresentPause,
					Lifetime:    models.LifetimeSession,
					BareReceipt: true,
					ResponseTag: fmt.Sprintf("rcpt-lg-p%04d", i+1),
					Body: map[string]any{
						"request_id": kitUUID("r32-lg-p-"+cc.uuidFam, i+1),
						"customer":   fmt.Sprintf("pool32-%04d@shop-mail.com", i+1),
					},
				})
			}
			built := a.buildMocks(sub, form, specs)
			inbound := []string{cc.custA, cc.custB, cc.custC}
			return verifyOrderBCA(sub, form, "row32_open_large_"+cc.name, DoorOpenLarge, ScopeOpenTest, false, specs, built, inbound, reqA, reqB, reqC, cc.custA, cc.custB, cc.custC, "m-r32-lg-a", "m-r32-lg-b", "m-r32-lg-c")
		})
	}

	// Door 3: DoorPauseBetween
	for _, tc := range doorCases {
		cc := tc
		forEachForm(r, forms, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/door_pause_between_"+cc.name, func(sub testRunner, form string) Outcome {
			reqA := kitUUID("r32-bt-"+cc.uuidFam, 1)
			reqB := kitUUID("r32-bt-"+cc.uuidFam, 2)
			reqC := kitUUID("r32-bt-"+cc.uuidFam, 3)
			specs := []MockSpec{
				buildSpec(form, "m-r32-bt-a", reqA, cc.custA, "rcpt-bt-a", PlacementPresentPause, models.LifetimeSession, cc),
				buildSpec(form, "m-r32-bt-b", reqB, cc.custB, "rcpt-bt-b", PlacementPresentPause, models.LifetimeSession, cc),
				buildSpec(form, "m-r32-bt-c", reqC, cc.custC, "rcpt-bt-c", PlacementPresentPause, models.LifetimeSession, cc),
			}
			built := a.buildMocks(sub, form, specs)
			return verifyOrderBCA(sub, form, "row32_pause_"+cc.name, DoorPauseBetween, ScopeBetweenTests, false, specs, built, nil, reqA, reqB, reqC, cc.custA, cc.custB, cc.custC, "m-r32-bt-a", "m-r32-bt-b", "m-r32-bt-c")
		})
	}

	// Door 4: DoorBeforeFirstTest
	for _, tc := range doorCases {
		cc := tc
		forEachForm(r, forms, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/door_before_first_test_"+cc.name, func(sub testRunner, form string) Outcome {
			reqA := kitUUID("r32-st-"+cc.uuidFam, 1)
			reqB := kitUUID("r32-st-"+cc.uuidFam, 2)
			reqC := kitUUID("r32-st-"+cc.uuidFam, 3)
			specs := []MockSpec{
				buildSpec(form, "m-r32-st-a", reqA, cc.custA, "rcpt-st-a", PlacementStartup, models.LifetimeSession, cc),
				buildSpec(form, "m-r32-st-b", reqB, cc.custB, "rcpt-st-b", PlacementStartup, models.LifetimeSession, cc),
				buildSpec(form, "m-r32-st-c", reqC, cc.custC, "rcpt-st-c", PlacementStartup, models.LifetimeSession, cc),
			}
			built := a.buildMocks(sub, form, specs)
			return verifyOrderBCA(sub, form, "row32_before_first_"+cc.name, DoorBeforeFirstTest, ScopeBeforeFirstTest, false, specs, built, nil, reqA, reqB, reqC, cc.custA, cc.custB, cc.custC, "m-r32-st-a", "m-r32-st-b", "m-r32-st-c")
		})
	}

	// Door 5: DoorClosestFallback
	for _, tc := range doorCases {
		cc := tc
		forEachForm(r, forms, "Row32_EqualFirstUnusedOwnRecordingAlwaysWins/door_closest_fallback_"+cc.name, func(sub testRunner, form string) Outcome {
			reqA := kitUUID("r32-fb-"+cc.uuidFam, 1)
			reqB := kitUUID("r32-fb-"+cc.uuidFam, 2)
			reqC := kitUUID("r32-fb-"+cc.uuidFam, 3)
			specs := []MockSpec{
				buildSpec(form, "m-r32-fb-a", reqA, cc.custA, "rcpt-fb-a", PlacementOwnTest, models.LifetimePerTest, cc),
				buildSpec(form, "m-r32-fb-b", reqB, cc.custB, "rcpt-fb-b", PlacementOwnTest, models.LifetimePerTest, cc),
				buildSpec(form, "m-r32-fb-c", reqC, cc.custC, "rcpt-fb-c", PlacementOwnTest, models.LifetimePerTest, cc),
			}
			built := a.buildMocks(sub, form, specs)
			inbound := []string{cc.custA, cc.custB, cc.custC}
			return verifyOrderBCA(sub, form, "row32_closest_fb_"+cc.name, DoorClosestFallback, ScopeOpenTest, true, specs, built, inbound, reqA, reqB, reqC, cc.custA, cc.custB, cc.custC, "m-r32-fb-a", "m-r32-fb-b", "m-r32-fb-c")
		})
	}
}
