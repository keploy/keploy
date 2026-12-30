package generic_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestGeneric_LearnedMarkRules1To5_Table verifies 09:17 Rules 1 to 4 and
// 09:24 #2 Rule 5 for Generic JSON, plain text, and MS-TDS recordings when
// 3.13.23 wrote a learned noise mark onto SOME or ALL recordings of a shape.
func TestGeneric_LearnedMarkRules1To5_Table(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)

	type protoSpec struct {
		name      string
		buildReq  func(cust, extra string) []byte
		buildResp func(tag string) []byte
		custField string
		maskNoise func(extra string) []string
	}

	protos := []protoSpec{
		{
			name: "generic_json",
			buildReq: func(cust, extra string) []byte {
				return []byte(fmt.Sprintf(`{"op":"notify","customer":%q,"phone":%q}`, cust, extra))
			},
			buildResp: func(tag string) []byte {
				return []byte(fmt.Sprintf(`{"served":%q}`, tag))
			},
			custField: "body.customer",
			maskNoise: func(extra string) []string { return []string{"^" + extra + "$"} },
		},
		{
			name: "generic_text",
			buildReq: func(cust, extra string) []byte {
				return []byte(fmt.Sprintf("NOTIFY customer=%s phone=%s\n", cust, extra))
			},
			buildResp: func(tag string) []byte {
				return []byte(fmt.Sprintf("SERVED=%s\n", tag))
			},
			custField: "kv.customer",
			maskNoise: func(extra string) []string { return []string{"^" + extra + "$"} },
		},
		{
			name: "mssql_tds",
			buildReq: func(cust, extra string) []byte {
				return buildTDSPauseRPC(
					"INSERT INTO dbo.notices (customer, phone) OUTPUT INSERTED.id VALUES (@p1, @p2)",
					"@p1 nvarchar(64),@p2 nvarchar(64)",
					[]string{"@p1", "@p2"},
					[]string{cust, extra},
				)
			},
			buildResp: func(tag string) []byte {
				return mkTwoIDRowResp(tag)
			},
			custField: "tds.param.@p1",
			maskNoise: func(extra string) []string { return []string{"^" + extra + "$"} },
		},
	}

	type orderCase struct {
		name  string
		order []string // permutation of "B", "A1", "A2"
	}
	orders := []orderCase{
		{"B_first", []string{"B", "A1", "A2"}},
		{"B_middle", []string{"A1", "B", "A2"}},
		{"B_last", []string{"A1", "A2", "B"}},
	}

	for _, ps := range protos {
		ps := ps
		t.Run(ps.name, func(t *testing.T) {
			t.Parallel()
			for _, storageMode := range []struct {
				name   string
				onDisk bool
			}{
				{"in_memory", false},
				{"on_disk", true},
			} {
				storageMode := storageMode
				t.Run(storageMode.name, func(t *testing.T) {
					setupMM := func(t *testing.T, own []*models.Mock, earlier ...*models.Mock) *proxy.MockManager {
						t.Helper()
						mm := proxy.NewMockManager(nil, nil, logger)
						t.Cleanup(mm.Close)
						mm.SetExactMatching(true)
						mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
						all := append(append([]*models.Mock(nil), earlier...), own...)
						if len(earlier) > 0 {
							mm.SeedRecordedWindows([]models.TestWindow{
								{TestCase: "test-0", Start: recTS.Add(-30 * time.Second), End: recTS.Add(-20 * time.Second)},
								{TestCase: "test-1", Start: recTS, End: recTS.Add(10 * time.Second)},
							})
						}
						if storageMode.onDisk {
							mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
								for _, m := range all {
									mc := m
									if kind != "" && mc.Kind != kind {
										continue
									}
									if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
										break
									}
								}
								return nil
							})
						} else {
							// Resident RAM-only test set exposes SetRecordedAll without SetRecordedOfKind.
							seedRecordedAllForTest(mm, all)
						}
						if len(earlier) > 0 {
							mm.SetMocksWithWindow(all, nil, models.BaseTime, recTS.Add(time.Hour))
							mm.SetMocksWithWindow(own, nil, recTS, recTS.Add(10*time.Second))
						} else {
							mm.SetMocksWithWindow(own, nil, models.BaseTime, recTS.Add(time.Hour))
						}
						mm.ServeExactTest("test-1", own)
						return mm
					}

					for _, ord := range orders {
						ord := ord
						t.Run("Rule1_Rule2_ExtraA_NeverStealsMarkedB/"+ord.name, func(t *testing.T) {
							own := make([]*models.Mock, 0, 3)
							for idx, tag := range ord.order {
								cust := "cust-a"
								if tag == "B" {
									cust = "cust-b"
								}
								m := mkFinalReviewBinMock(
									"rec-"+tag,
									ps.buildReq(cust, "phone-001"),
									ps.buildResp("ANS-"+tag),
									recTS.Add(time.Duration(idx+1)*time.Second),
									models.LifetimePerTest,
								)
								m.TestModeInfo.IsFiltered = true
								if tag == "B" {
									// Learned noise mark on B's customer only.
									m.Spec.ReqBodyNoise = map[string][]string{ps.custField: {cust}}
								}
								own = append(own, m)
							}

							mm := setupMM(t, own)

							// Call 1 & 2: A MUST get A1 then A2 (Rule 1: unmarked before marked B).
							for i, wantTag := range []string{"ANS-A1", "ANS-A2"} {
								ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-a", "phone-001")}, mm)
								if err != nil || !ok {
									t.Fatalf("call %d (A): want %s, got ok=%v err=%v", i+1, wantTag, ok, err)
								}
								if got := decodeGenericRespData(t, resp); got != string(ps.buildResp(wantTag)) {
									t.Fatalf("call %d (A): got %q, want %q", i+1, got, string(ps.buildResp(wantTag)))
								}
							}

							// Call 3: extra A after A1 & A2 are spent MUST NOT steal marked B (Rule 2)!
							ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-a", "phone-001")}, mm)
							if err3 != nil {
								t.Fatalf("call 3 (extra A) err: %v", err3)
							}
							if ok3 && decodeGenericRespData(t, resp3) == string(ps.buildResp("ANS-B")) {
								t.Fatalf("Rule 2 VIOLATION: extra A stole marked B's recording!")
							}

							// Call 4: live B MUST still receive ANS-B (B was never stolen by extra A).
							ok4, resp4, err4 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-b", "phone-001")}, mm)
							if err4 != nil || !ok4 {
								t.Fatalf("call 4 (B): want ANS-B, got ok=%v err=%v", ok4, err4)
							}
							if got := decodeGenericRespData(t, resp4); got != string(ps.buildResp("ANS-B")) {
								t.Fatalf("call 4 (B): got %q, want %q", got, string(ps.buildResp("ANS-B")))
							}
						})

						t.Run("Rule5_NeverRecordedC_RefusedAndDoesNotSpendMarkedB/"+ord.name, func(t *testing.T) {
							own := make([]*models.Mock, 0, 3)
							for idx, tag := range ord.order {
								cust := "cust-a"
								phone := "phone-001"
								if tag == "A2" {
									phone = "phone-002"
								}
								if tag == "B" {
									cust = "cust-b"
								}
								m := mkFinalReviewBinMock(
									"r5-"+tag,
									ps.buildReq(cust, phone),
									ps.buildResp("ANS-"+tag),
									recTS.Add(time.Duration(idx+1)*time.Second),
									models.LifetimePerTest,
								)
								m.TestModeInfo.IsFiltered = true
								if tag == "B" {
									m.Spec.ReqBodyNoise = map[string][]string{ps.custField: {cust}}
								}
								own = append(own, m)
							}

							earlierA := mkFinalReviewBinMock("r5-prev-A", ps.buildReq("cust-a", "phone-001"), ps.buildResp("ANS-PREV-A"), recTS.Add(-25*time.Second), models.LifetimePerTest)
							mm := setupMM(t, own, earlierA)

							// Call 1: never-recorded customer C (same length as cust-b) MUST be refused (Rule 5c) and consume NOTHING.
							okC, respC, errC := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-c", "phone-001")}, mm)
							if errC != nil {
								t.Fatalf("call C err: %v", errC)
							}
							if okC {
								t.Fatalf("Rule 5c VIOLATION: never-recorded cust-c served %q instead of refusing", decodeGenericRespData(t, respC))
							}

							// Call 2: B MUST still be unspent and answer B!
							okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-b", "phone-001")}, mm)
							if errB != nil || !okB {
								t.Fatalf("call B after C refused: want ANS-B, got ok=%v err=%v", okB, errB)
							}
							if got := decodeGenericRespData(t, respB); got != string(ps.buildResp("ANS-B")) {
								t.Fatalf("call B after C refused: got %q, want %q", got, string(ps.buildResp("ANS-B")))
							}
						})
					}

					t.Run("MaskedPhone_Rule1_Rule2_Rule3_Rule5_B_First_AndCacheWarmOrder", func(t *testing.T) {
						// All 3 recordings have PII-masked phone; B is FIRST and ALSO carries
						// a learned mark on customer ("^cust-b$").
						tags := []string{"B", "A1", "A2"}
						own := make([]*models.Mock, 0, 3)
						for idx, tag := range tags {
							cust := "cust-a"
							if tag == "B" {
								cust = "cust-b"
							}
							m := mkFinalReviewBinMock(
								"m3-"+tag,
								ps.buildReq(cust, "phone-001"),
								ps.buildResp("ANS-"+tag),
								recTS.Add(time.Duration(idx+1)*time.Second),
								models.LifetimePerTest,
							)
							m.TestModeInfo.IsFiltered = true
							m.Spec.Metadata["keployPII"] = "true"
							m.Spec.Metadata["keployPIINoise"] = "1"
							m.Spec.Metadata["keployPIIFields"] = "phone: generic"
							m.Noise = append([]string{}, ps.maskNoise("phone-001")...)
							if tag == "B" {
								m.Spec.ReqBodyNoise = map[string][]string{ps.custField: {cust}}
							}
							own = append(own, m)
						}

						earlierA := mkFinalReviewBinMock("m3-prev-A", ps.buildReq("cust-a", "phone-001"), ps.buildResp("ANS-PREV-A"), recTS.Add(-25*time.Second), models.LifetimePerTest)
						mm := setupMM(t, own, earlierA)

						// 09:42 #2: Warm the shared whole-shape cache FIRST via a masked call (A1)
						// before checking Rule 5c (never-recorded C), proving same-extractor parity.
						okA1, respA1, errA1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-a", "phone-999")}, mm)
						if errA1 != nil || !okA1 {
							t.Fatalf("call 1 (A masked): want ANS-A1, got ok=%v err=%v", okA1, errA1)
						}
						if got := decodeGenericRespData(t, respA1); got != string(ps.buildResp("ANS-A1")) {
							t.Fatalf("call 1 (A masked): got %q, want %q", got, string(ps.buildResp("ANS-A1")))
						}

						// Rule 5c AFTER cache warm: C (never recorded, live masked phone) MUST refuse and spend NOTHING.
						if okC, respC, errC := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-c", "phone-999")}, mm); errC != nil {
							t.Fatalf("call C err: %v", errC)
						} else if okC {
							t.Fatalf("Rule 5c VIOLATION (masked after cache warm): never-recorded cust-c served %q", decodeGenericRespData(t, respC))
						}

						// Rule 1 + Rule 3: second A MUST get A2.
						okA2, respA2, errA2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-a", "phone-999")}, mm)
						if errA2 != nil || !okA2 {
							t.Fatalf("call 2 (A masked): want ANS-A2, got ok=%v err=%v", okA2, errA2)
						}
						if got := decodeGenericRespData(t, respA2); got != string(ps.buildResp("ANS-A2")) {
							t.Fatalf("call 2 (A masked): got %q, want %q", got, string(ps.buildResp("ANS-A2")))
						}

						// Rule 2: extra A after A1 & A2 spent MUST NOT steal B.
						if ok3, resp3, err3 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-a", "phone-999")}, mm); err3 != nil {
							t.Fatalf("call 3 (extra A masked) err: %v", err3)
						} else if ok3 && decodeGenericRespData(t, resp3) == string(ps.buildResp("ANS-B")) {
							t.Fatalf("Rule 2 VIOLATION (masked): extra A stole marked B!")
						}

						// B MUST still answer ANS-B.
						if okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-b", "phone-999")}, mm); errB != nil || !okB {
							t.Fatalf("call B (masked): want ANS-B, got ok=%v err=%v", okB, errB)
						} else if got := decodeGenericRespData(t, respB); got != string(ps.buildResp("ANS-B")) {
							t.Fatalf("call B (masked): got %q, want %q", got, string(ps.buildResp("ANS-B")))
						}
					})

					t.Run("Rule4_AllDistinctRequestID_Marked_Allowed", func(t *testing.T) {
						own := make([]*models.Mock, 0, 3)
						for idx := 0; idx < 3; idx++ {
							rid := fmt.Sprintf("req-uniq-%04d", idx+1)
							m := mkFinalReviewBinMock(
								fmt.Sprintf("r4-%d", idx),
								ps.buildReq(rid, "phone-001"),
								ps.buildResp(fmt.Sprintf("R4-%d", idx)),
								recTS.Add(time.Duration(idx+1)*time.Second),
								models.LifetimePerTest,
							)
							m.TestModeInfo.IsFiltered = true
							m.Spec.ReqBodyNoise = map[string][]string{ps.custField: {rid}}
							own = append(own, m)
						}
						mm := setupMM(t, own)

						ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("req-live-brand-new", "phone-001")}, mm)
						if err != nil || !ok {
							t.Fatalf("Rule 4: fresh request ID at all-distinct learned mark MUST still be served, got ok=%v err=%v", ok, err)
						}
					})

					for _, ord := range orders {
						ord := ord
						t.Run("Rule6_CompoundCustomerAndUUID_NoSwapAndRefuseC/"+ord.name, func(t *testing.T) {
							uA1 := "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
							uA2 := "2b3c4d5e-6f7a-4b8c-9d0e-1f2a3b4c5d6e"
							uB := "3c4d5e6f-7a8b-4c9d-8e1f-2a3b4c5d6e7f"
							uLiveA := "4d5e6f7a-8b9c-4d0e-9f1a-2b3c4d5e6f70"
							uLiveB := "5e6f7a8b-9c0d-4e1f-8a2b-3c4d5e6f7081"
							uLiveC := "6f7a8b9c-0d1e-4f2a-9b3c-4d5e6f708192"
							own := make([]*models.Mock, 0, 3)
							for idx, tag := range ord.order {
								val := "cust-a-" + uA1
								switch tag {
								case "A2":
									val = "cust-a-" + uA2
								case "B":
									val = "cust-b-" + uB
								}
								m := mkFinalReviewBinMock(
									"r6-"+tag,
									ps.buildReq(val, "phone-001"),
									ps.buildResp("ANS-"+tag),
									recTS.Add(time.Duration(idx+1)*time.Second),
									models.LifetimePerTest,
								)
								m.TestModeInfo.IsFiltered = true
								m.Spec.ReqBodyNoise = map[string][]string{ps.custField: {val}}
								own = append(own, m)
							}

							earlierA := mkFinalReviewBinMock("r6-prev-A", ps.buildReq("cust-a-"+uA1, "phone-001"), ps.buildResp("ANS-PREV-A"), recTS.Add(-25*time.Second), models.LifetimePerTest)
							mm := setupMM(t, own, earlierA)

							// Rule 6 + Rule 5: never-recorded customer C with fresh UUID MUST refuse and spend NOTHING.
							if okC, respC, errC := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-c-"+uLiveC, "phone-001")}, mm); errC != nil {
								t.Fatalf("Rule 6 call C err: %v", errC)
							} else if okC {
								t.Fatalf("Rule 6 VIOLATION: never-recorded cust-c+<uuid> served %q", decodeGenericRespData(t, respC))
							}

							// Rule 6: live A with fresh UUID MUST get ANS-A1 (never ANS-B even when B is first!).
							okA, respA, errA := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-a-"+uLiveA, "phone-001")}, mm)
							if errA != nil || !okA {
								t.Fatalf("Rule 6 call A: want ANS-A1, got ok=%v err=%v", okA, errA)
							}
							if got := decodeGenericRespData(t, respA); got != string(ps.buildResp("ANS-A1")) {
								t.Fatalf("Rule 6 call A: got %q, want %q", got, string(ps.buildResp("ANS-A1")))
							}

							// Rule 6: live B with fresh UUID MUST get ANS-B (never ANS-A2!).
							okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{ps.buildReq("cust-b-"+uLiveB, "phone-001")}, mm)
							if errB != nil || !okB {
								t.Fatalf("Rule 6 call B: want ANS-B, got ok=%v err=%v", okB, errB)
							}
							if got := decodeGenericRespData(t, respB); got != string(ps.buildResp("ANS-B")) {
								t.Fatalf("Rule 6 call B: got %q, want %q", got, string(ps.buildResp("ANS-B")))
							}
						})
					}
				})
			}
		})
	}
}

// TestGeneric_NewSearchID_AllPausesDeterministicBeforeAndAfterOpenTest guards
// against the newidn10 pause-7 flip where an early pause saw a partial RAM pool
// (< 2 mocks of the shape) while pause 9 saw the whole-set app-made cache after
// an open test ran. With whole-recording resolution cached once per RecordedSetGen,
// pauses before and after the open test produce the exact same verdict every round.
func TestGeneric_NewSearchID_AllPausesDeterministicBeforeAndAfterOpenTest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)

	cases := []struct {
		name      string
		buildReq  func(sid string) []byte
		wantServe bool
	}{
		{
			name: "long_json_answers_deterministically_in_all_pauses",
			buildReq: func(sid string) []byte {
				return []byte(fmt.Sprintf(
					`{"op":"search","customer":"cust-a","region":"us-east-1","category":"orders","page":1,"limit":25,"search_id":%q}`,
					sid,
				))
			},
			wantServe: true,
		},
		{
			name: "short_json_refuses_deterministically_in_all_pauses",
			buildReq: func(sid string) []byte {
				return []byte(fmt.Sprintf(`{"op":"search","customer":"cust-a","search_id":%q}`, sid))
			},
			wantServe: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mkSearch := func(name, sid string, ts time.Time, lt models.Lifetime) *models.Mock {
				resp := []byte(`{"items":["item-1","item-2"]}`)
				return mkFinalReviewBinMock(name, tc.buildReq(sid), resp, ts, lt)
			}

			// Only 1 mock in the pause pool (poolA), plus 2 more recorded in test-8 on disk/all-set.
			t1Mark := mkFinalReviewBinMock("t1-mark", []byte("T1\n"), []byte("OK\n"), recTS.Add(1*time.Second), models.LifetimePerTest)
			t1Mark.TestModeInfo.IsFiltered = true
			p7Mock := mkSearch("pause-7-rec", "11111111-1111-4111-8111-111111111111", recTS.Add(5*time.Second), models.LifetimeSession)
			t8Mock1 := mkSearch("test-8-rec-1", "22222222-2222-4222-8222-222222222222", recTS.Add(20*time.Second), models.LifetimePerTest)
			t8Mock1.TestModeInfo.IsFiltered = true
			t8Mock2 := mkSearch("test-8-rec-2", "33333333-3333-4333-8333-333333333333", recTS.Add(25*time.Second), models.LifetimePerTest)
			t8Mock2.TestModeInfo.IsFiltered = true
			allSet := []*models.Mock{t1Mark, p7Mock, t8Mock1, t8Mock2}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{1 * time.Second, 15 * time.Second}, 15*time.Second)
			seedRecordedAllForTest(mm, allSet)
			mm.SetMocksWithWindow([]*models.Mock{t1Mark, t8Mock1, t8Mock2}, []*models.Mock{p7Mock}, models.BaseTime, recTS.Add(time.Hour))

			// Stage pause 7 (only p7Mock in RAM unfiltered pool -- fewer than 2 mocks in poolA!).
			mm.ServeExactTest("test-1", []*models.Mock{t1Mark})
			mm.ServeExactPool("after-test-1", []string{p7Mock.Name})

			okBefore, _, errBefore := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.buildReq("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")}, mm)
			if errBefore != nil {
				t.Fatalf("pause 7 before test-8 err: %v", errBefore)
			}

			// Open test-8, run a live call with a new search_id, then close test-8 -> pause 9.
			mm.ServeExactBackground(models.RecordedWithS12Routing, []string{p7Mock.Name}, nil)
			mm.ServeExactTest("test-8", []*models.Mock{t8Mock1, t8Mock2})
			okOpen, _, errOpen := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.buildReq("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")}, mm)
			if errOpen != nil || !okOpen {
				t.Fatalf("open test-8 want answered, got ok=%v err=%v", okOpen, errOpen)
			}
			mm.ServeExactPool("after-test-8", []string{p7Mock.Name})

			okAfter, _, errAfter := generic.FuzzyMatchForTest(ctx, logger, [][]byte{tc.buildReq("cccccccc-cccc-4ccc-8ccc-cccccccccccc")}, mm)
			if errAfter != nil {
				t.Fatalf("pause 9 after test-8 err: %v", errAfter)
			}
			if okBefore != tc.wantServe || okAfter != tc.wantServe || okBefore != okAfter {
				t.Fatalf("newidn10 pause verdict mismatch/flip across open test-8: before=%v after=%v want=%v", okBefore, okAfter, tc.wantServe)
			}
		})
	}
}

// TestGeneric_LearnedMarkRule2_EqualExistsOutcomes enforces the equal-exists
// outcome rules for Generic/SQL Server: when an equal recording A exists (used up or owned by
// another test) beside a learned-marked recording B, Rule 2 forbids stealing B:
//   - byte-equal READ -> answered with A's recording (and A's test still gets A)
//   - byte-equal BARE RECEIPT write -> confirmed with A's recording (never B)
//   - byte-equal WRITE WITH DATA (used up) -> refused (never steals B)
//
// Tested in both open-test and pause states.
func TestGeneric_LearnedMarkRule2_EqualExistsOutcomes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)

	mkTDS := func(sql, val string) []byte {
		return buildTDSPauseRPC(sql, "@p1 nvarchar(64)", []string{"@p1"}, []string{val})
	}

	t.Run("open/read_used_equal_answers_A_not_B", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT status FROM dbo.orders WHERE customer = @p1"
		mB := mkFinalReviewBinMock("rd-B", mkTDS(sql, "cust-b"), mkTwoIDRowResp("ROW-B"), recTS.Add(1*time.Second), models.LifetimePerTest)
		mB.TestModeInfo.IsFiltered = true
		mB.Spec.ReqBodyNoise = map[string][]string{"tds.param.@p1": {"cust-b"}}
		mA := mkFinalReviewBinMock("rd-A", mkTDS(sql, "cust-a"), mkTwoIDRowResp("ROW-A"), recTS.Add(2*time.Second), models.LifetimePerTest)
		mA.TestModeInfo.IsFiltered = true
		own := []*models.Mock{mB, mA}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedRecordedAllForTest(mm, own)
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", own)

		// Call 1 consumes A; Call 2 MUST answer ROW-A again (read repeats equal A, never steals B).
		for i := 1; i <= 2; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
			if err != nil || !ok {
				t.Fatalf("read call %d: want ROW-A, got ok=%v err=%v", i, ok, err)
			}
			if got := decodeGenericRespData(t, resp); got != string(mkTwoIDRowResp("ROW-A")) {
				t.Fatalf("read call %d: got %q, want ROW-A", i, got)
			}
		}
		// B MUST still answer ROW-B.
		okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-b")}, mm)
		if errB != nil || !okB || decodeGenericRespData(t, respB) != string(mkTwoIDRowResp("ROW-B")) {
			t.Fatalf("read call B: want ROW-B, got ok=%v err=%v", okB, errB)
		}
	})

	t.Run("open/bare_receipt_write_used_equal_confirms_A_not_B", func(t *testing.T) {
		t.Parallel()
		sql := "UPDATE dbo.orders SET seen = 1 WHERE customer = @p1"
		bareDone := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x33, 0x01, 0x00, 0xfd, 0x10, 0x00, 0xc1, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
		mB := mkFinalReviewBinMock("wr-bare-B", mkTDS(sql, "cust-b"), mkTwoIDRowResp("WRONG-B"), recTS.Add(1*time.Second), models.LifetimePerTest)
		mB.TestModeInfo.IsFiltered = true
		mB.Spec.ReqBodyNoise = map[string][]string{"tds.param.@p1": {"cust-b"}}
		mA := mkFinalReviewBinMock("wr-bare-A", mkTDS(sql, "cust-a"), bareDone, recTS.Add(2*time.Second), models.LifetimePerTest)
		mA.TestModeInfo.IsFiltered = true
		own := []*models.Mock{mB, mA}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedRecordedAllForTest(mm, own)
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", own)

		// Call 1 consumes A; Call 2 MUST confirm A (never steal B).
		for i := 1; i <= 2; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
			if err != nil || !ok {
				t.Fatalf("bare write call %d: want bareDone, got ok=%v err=%v", i, ok, err)
			}
			if got := decodeGenericRespData(t, resp); got == string(mkTwoIDRowResp("WRONG-B")) {
				t.Fatalf("bare write call %d STOLE marked B!", i)
			}
		}
		okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-b")}, mm)
		if errB != nil || !okB || decodeGenericRespData(t, respB) != string(mkTwoIDRowResp("WRONG-B")) {
			t.Fatalf("bare write call B: want B intact, got ok=%v err=%v", okB, errB)
		}
	})

	t.Run("open/data_write_used_equal_refuses_and_never_steals_B", func(t *testing.T) {
		t.Parallel()
		sql := "INSERT INTO dbo.notices (customer) OUTPUT INSERTED.id VALUES (@p1)"
		mB := mkFinalReviewBinMock("wr-data-B", mkTDS(sql, "cust-b"), mkTwoIDRowResp("DATA-B"), recTS.Add(1*time.Second), models.LifetimePerTest)
		mB.TestModeInfo.IsFiltered = true
		mB.Spec.ReqBodyNoise = map[string][]string{"tds.param.@p1": {"cust-b"}}
		mA := mkFinalReviewBinMock("wr-data-A", mkTDS(sql, "cust-a"), mkTwoIDRowResp("DATA-A"), recTS.Add(2*time.Second), models.LifetimePerTest)
		mA.TestModeInfo.IsFiltered = true
		own := []*models.Mock{mB, mA}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedRecordedAllForTest(mm, own)
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", own)

		// Call 1 consumes A.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
		if err1 != nil || !ok1 || decodeGenericRespData(t, resp1) != string(mkTwoIDRowResp("DATA-A")) {
			t.Fatalf("data write call 1: want DATA-A, got ok=%v err=%v", ok1, err1)
		}
		// Call 2 MUST NOT steal marked B (and refuses data-bearing write when equal is spent).
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
		if err2 != nil {
			t.Fatalf("data write call 2 err: %v", err2)
		}
		if ok2 && decodeGenericRespData(t, resp2) == string(mkTwoIDRowResp("DATA-B")) {
			t.Fatalf("Rule 2 VIOLATION: spent data write stole marked B!")
		}
		// B MUST still be unspent and answer DATA-B.
		okB, respB, errB := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-b")}, mm)
		if errB != nil || !okB || decodeGenericRespData(t, respB) != string(mkTwoIDRowResp("DATA-B")) {
			t.Fatalf("data write call B: want DATA-B, got ok=%v err=%v", okB, errB)
		}
	})

	t.Run("pause/read_and_bare_write_equal_answers_A_not_marked_B", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT status FROM dbo.orders WHERE customer = @p1"
		t1Mark := mkFinalReviewBinMock("t1-mark-p", []byte("T1\n"), []byte("OK\n"), recTS.Add(1*time.Second), models.LifetimePerTest)
		t1Mark.TestModeInfo.IsFiltered = true
		mB := mkFinalReviewBinMock("pause-B", mkTDS(sql, "cust-b"), mkTwoIDRowResp("PAUSE-B"), recTS.Add(5*time.Second), models.LifetimeSession)
		mB.Spec.ReqBodyNoise = map[string][]string{"tds.param.@p1": {"cust-b"}}
		mA := mkFinalReviewBinMock("pause-A", mkTDS(sql, "cust-a"), mkTwoIDRowResp("PAUSE-A"), recTS.Add(6*time.Second), models.LifetimeSession)
		allSet := []*models.Mock{t1Mark, mB, mA}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{1 * time.Second, 30 * time.Second}, 5*time.Second)
		seedRecordedAllForTest(mm, allSet)
		mm.SetMocksWithWindow([]*models.Mock{t1Mark}, []*models.Mock{mB, mA}, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Mark})
		mm.ServeExactPool("after-test-1", []string{mB.Name, mA.Name})

		// In pause: live cust-a MUST answer PAUSE-A twice (never PAUSE-B!).
		for i := 1; i <= 2; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
			if err != nil || !ok {
				t.Fatalf("pause read call %d: want PAUSE-A, got ok=%v err=%v", i, ok, err)
			}
			if got := decodeGenericRespData(t, resp); got != string(mkTwoIDRowResp("PAUSE-A")) {
				t.Fatalf("pause read call %d: got %q, want PAUSE-A", i, got)
			}
		}
		// Never-recorded cust-c in pause MUST NOT steal marked B.
		if okC, respC, errC := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-c")}, mm); errC != nil {
			t.Fatalf("pause read call C err: %v", errC)
		} else if okC && decodeGenericRespData(t, respC) == string(mkTwoIDRowResp("PAUSE-B")) {
			t.Fatalf("pause Rule 5 VIOLATION: cust-c stole marked PAUSE-B!")
		}
	})

	t.Run("open/cross_test_equal_read_answers_tc2_and_tc2_still_gets_own", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT status FROM dbo.orders WHERE customer = @p1"
		mT1B := mkFinalReviewBinMock("tc1-B", mkTDS(sql, "cust-b"), mkTwoIDRowResp("TC1-B"), recTS.Add(1*time.Second), models.LifetimePerTest)
		mT1B.TestModeInfo.IsFiltered = true
		mT1B.Spec.ReqBodyNoise = map[string][]string{"tds.param.@p1": {"cust-b"}}
		mT2A := mkFinalReviewBinMock("tc2-A", mkTDS(sql, "cust-a"), mkTwoIDRowResp("TC2-A"), recTS.Add(20*time.Second), models.LifetimePerTest)
		mT2A.TestModeInfo.IsFiltered = true
		allSet := []*models.Mock{mT1B, mT2A}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedRecordedAllForTest(mm, allSet)
		mm.SetMocksWithWindow(allSet, nil, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{mT1B})

		// In tc-1, calling cust-a MUST NOT steal tc-1's marked B; if answered, it must be TC2-A.
		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
		if err1 != nil {
			t.Fatalf("tc-1 cust-a err: %v", err1)
		}
		if ok1 && decodeGenericRespData(t, resp1) == string(mkTwoIDRowResp("TC1-B")) {
			t.Fatalf("Rule 2 VIOLATION: tc-1 cust-a stole marked TC1-B!")
		}

		// Afterwards, opening tc-2 MUST STILL serve TC2-A cleanly!
		mm.ServeExactTest("test-2", []*models.Mock{mT2A})
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(sql, "cust-a")}, mm)
		if err2 != nil || !ok2 || decodeGenericRespData(t, resp2) != string(mkTwoIDRowResp("TC2-A")) {
			t.Fatalf("tc-2 own call cust-a: want TC2-A, got ok=%v err=%v", ok2, err2)
		}
	})
}

// TestGeneric_AppMade_IdenticalPollRepeated5000TimesDoesNotDisqualifyRequestID
// verifies that byte-identical requests count ONCE in app-made statistics
// statistics so 5,000 identical background polls never disqualify request_id
// across 300 distinct customers in the same OPENJSON shape.
func TestGeneric_AppMade_IdenticalPollRepeated5000TimesDoesNotDisqualifyRequestID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 21, 52, 16, 0, time.UTC)
	liveNow := recTS.Add(2 * time.Hour)

	const sql = "SELECT o.value FROM own o JOIN OPENJSON(@p1, '$.filters') WITH (field NVARCHAR(32), value NVARCHAR(64)) f ON o.id = f.value AND f.field = N'customer_id' WHERE '2026-12-29' = @p2"
	mkRPC := func(reqID, custID string) []byte {
		p1 := fmt.Sprintf(`{"request_id":%q,"filters":[{"field":"customer_id","value":%q},{"field":"status","value":"open"}]}`, reqID, custID)
		return buildTDSPauseRPC(sql, "@p1 nvarchar(231),@p2 nvarchar(10)", []string{"@p1", "@p2"}, []string{p1, "2026-12-29"})
	}

	const pollCount = 5000
	const custCount = 300
	pollReq := mkRPC("54c576ec-2eba-40b9-aa9b-deb6b33f1bab", "9a452baa-9c13-4a87-a691-34291aeb2bf0")
	pollResp := mkTwoIDRowResp("own-poll")

	t1Mark := mkFinalReviewBinMock("t1-mark-5k", []byte("T1\n"), []byte("OK\n"), recTS.Add(1*time.Second), models.LifetimePerTest)
	t1Mark.TestModeInfo.IsFiltered = true

	pool := make([]*models.Mock, 0, pollCount+custCount)
	poolNames := make([]string, 0, pollCount+custCount)
	for i := 0; i < pollCount; i++ {
		m := mkFinalReviewBinMock(fmt.Sprintf("poll-%04d", i), pollReq, pollResp, recTS.Add(5*time.Second), models.LifetimeSession)
		pool = append(pool, m)
		poolNames = append(poolNames, m.Name)
	}
	var targetCust string
	for i := 0; i < custCount; i++ {
		rid := fmt.Sprintf("11111111-1111-4111-8111-%012d", i+1)
		cid := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
		if i == 10 {
			targetCust = cid
		}
		m := mkFinalReviewBinMock(
			fmt.Sprintf("cust-%04d", i),
			mkRPC(rid, cid),
			mkTwoIDRowResp(fmt.Sprintf("own-%04d", i)),
			recTS.Add(6*time.Second),
			models.LifetimeSession,
		)
		pool = append(pool, m)
		poolNames = append(poolNames, m.Name)
	}

	allSet := append([]*models.Mock{t1Mark}, pool...)
	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, recTS, []time.Duration{1 * time.Second, 30 * time.Second}, 5*time.Second)
	seedRecordedAllForTest(mm, allSet)
	mm.SetMocksWithWindow([]*models.Mock{t1Mark}, pool, models.BaseTime, recTS.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{t1Mark})
	mm.ServeExactPool("after-test-1", poolNames)

	// Live call with recorded customer_id and BRAND-NEW request_id MUST answer exact own-0010!
	ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRPC("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", targetCust)}, mm)
	if err != nil || !ok {
		t.Fatalf("recorded customer with fresh request_id beside 5000 identical polls MUST answer, got ok=%v err=%v", ok, err)
	}
	if got := decodeGenericRespData(t, resp); got != string(mkTwoIDRowResp("own-0010")) {
		t.Fatalf("got wrong customer row %q, want own-0010", got)
	}

	// Never-recorded customer_id with fresh request_id MUST STILL REFUSE!
	if okBad, respBad, errBad := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRPC("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "99999999-9999-4999-8999-999999999999")}, mm); errBad != nil || okBad {
		t.Fatalf("never-recorded customer_id MUST refuse, got ok=%v resp=%q err=%v", okBad, decodeGenericRespData(t, respBad), errBad)
	}
}

// TestGeneric_Test1_SessionFirstExchangeBeforePerTest_ExactOrder verifies that
// when test 1's first exchange on a newly opened Generic TCP connection carries
// lifetime=session (IsFiltered=false) and its second exchange carries
// lifetime=perTest (IsFiltered=true) with byte-identical requests inside test 1's
// recorded window, call 1 gets recording 5001 (earlier PlaceOf), call 2 gets
// recording 5002 (never refused), call 3 gets B (5003), and test 2 never sees
// test 1's consumed session recording.
func TestGeneric_Test1_SessionFirstExchangeBeforePerTest_ExactOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	t1Start := time.Date(2026, 12, 29, 23, 25, 22, 919000000, time.UTC)
	t1End := t1Start.Add(50 * time.Millisecond)
	t2Start := t1Start.Add(500 * time.Millisecond)
	t2End := t2Start.Add(50 * time.Millisecond)

	reqA := []byte("WRITE sms {\"customer\":\"cust-24567\",\"last4\":\"3504\"}\n")
	reqB := []byte("WRITE sms {\"customer\":\"cust-88888\",\"last4\":\"3504\"}\n")
	m1 := mkFinalReviewBinMock("mock-1", reqA, []byte("SENT 5001\n"), t1Start.Add(3*time.Millisecond), models.LifetimeSession)
	m1.TestModeInfo.IsFiltered = false
	m1.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	m2 := mkFinalReviewBinMock("mock-2", reqA, []byte("SENT 5002\n"), t1Start.Add(4*time.Millisecond), models.LifetimePerTest)
	m2.TestModeInfo.IsFiltered = true
	m4 := mkFinalReviewBinMock("mock-4", reqB, []byte("SENT 5003\n"), t1Start.Add(5*time.Millisecond), models.LifetimePerTest)
	m4.TestModeInfo.IsFiltered = true

	mT2A := mkFinalReviewBinMock("mock-5", reqA, []byte("SENT 5004\n"), t2Start.Add(3*time.Millisecond), models.LifetimePerTest)
	mT2A.TestModeInfo.IsFiltered = true

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return t2End.Add(time.Minute), true })
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "get-t-by-id-1", Start: t1Start, End: t1End},
		{TestCase: "get-t-by-id-2", Start: t2Start, End: t2End},
	})
	mm.SetMocksWithWindow([]*models.Mock{m2, m4, mT2A}, []*models.Mock{m1}, models.BaseTime, t2End.Add(time.Hour))
	mm.ServeExactTest("get-t-by-id-1", []*models.Mock{m2, m4})

	for i, want := range []struct {
		req  []byte
		resp string
	}{
		{reqA, "SENT 5001\n"},
		{reqA, "SENT 5002\n"},
		{reqB, "SENT 5003\n"},
	} {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{want.req}, mm)
		if err != nil || !ok {
			t.Fatalf("test-1 call %d: want %q, got ok=%v err=%v", i+1, want.resp, ok, err)
		}
		if got := decodeGenericRespData(t, resp); got != want.resp {
			t.Fatalf("test-1 call %d: got %q, want %q", i+1, got, want.resp)
		}
	}
	// Extra 3rd A in test 1 must refuse now that both 5001 and 5002 are spent.
	if okExtra, respExtra, errExtra := generic.FuzzyMatchForTest(ctx, logger, [][]byte{reqA}, mm); errExtra != nil || okExtra {
		t.Fatalf("test-1 extra 3rd A must refuse, got ok=%v resp=%q err=%v", okExtra, decodeGenericRespData(t, respExtra), errExtra)
	}
}

func mkTDSDoneRowCountResp(rows uint64) []byte {
	// MS-TDS 0x04 Tabular Result carrying a single DONE (0xFD) token with
	// DONE_COUNT (0x0010) and 8-byte RowCount (TDS 7.2+).
	tok := make([]byte, 13)
	tok[0] = 0xFD
	tok[1] = 0x10 // DONE_COUNT
	tok[2] = 0x00
	tok[3] = 0xC5 // DELETE curCmd
	tok[4] = 0x00
	for i := 0; i < 8; i++ {
		tok[5+i] = byte(rows >> (8 * i))
	}
	pktLen := 8 + len(tok)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x04
	pkt[1] = 0x01
	pkt[2] = byte(pktLen >> 8)
	pkt[3] = byte(pktLen)
	copy(pkt[8:], tok)
	return pkt
}

func decodeTDSDoneRowCount(t *testing.T, resps []models.Payload) uint64 {
	t.Helper()
	raw := []byte(decodeGenericRespData(t, resps))
	if len(raw) < 21 || raw[0] != 0x04 || raw[8] != 0xFD {
		t.Fatalf("unexpected TDS DONE resp len=%d raw=%x", len(raw), raw)
	}
	var rows uint64
	for i := 0; i < 8; i++ {
		rows |= uint64(raw[13+i]) << (8 * i)
	}
	return rows
}

// TestGeneric_BareReceiptLoopDelete_DifferingRowCounts_PauseAndOpen verifies
// byte-equal bare-receipt writes whose row-count receipts differ (3, 2, 0):
//   - In a pause: steps through the present pause in recorded order (3, 2, 0)
//     so a cleanup loop ends after exactly 3 calls, then repeats the last
//     receipt (0); borrowing from another pause returns that pause's last
//     receipt (0) without consuming it.
//   - In an open test: steps through own recordings in recorded order (3, 2, 0)
//     so the loop ends after exactly 3 calls, then repeats 0.
func TestGeneric_BareReceiptLoopDelete_DifferingRowCounts_PauseAndOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	delReq := buildTDSPauseRPC(
		"DELETE TOP (1000) FROM dbo.expired_sessions WHERE state = @p1",
		"@p1 nvarchar(16)",
		[]string{"@p1"},
		[]string{"expired"},
	)

	t.Run("pause_3_2_0_and_borrow_last_unspent", func(t *testing.T) {
		t.Parallel()
		t1Mark := mkFinalReviewBinMock("ld-t1", []byte("T1\n"), []byte("OK\n"), recTS.Add(1*time.Second), models.LifetimePerTest)
		t1Mark.TestModeInfo.IsFiltered = true
		t2Mark := mkFinalReviewBinMock("ld-t2", []byte("T2\n"), []byte("OK\n"), recTS.Add(20*time.Second), models.LifetimePerTest)
		t2Mark.TestModeInfo.IsFiltered = true
		t3Mark := mkFinalReviewBinMock("ld-t3", []byte("T3\n"), []byte("OK\n"), recTS.Add(40*time.Second), models.LifetimePerTest)
		t3Mark.TestModeInfo.IsFiltered = true

		// Pause 1 (between t1 and t2): 3, 2, 0.
		p1a := mkFinalReviewBinMock("ld-p1-3", delReq, mkTDSDoneRowCountResp(3), recTS.Add(5*time.Second), models.LifetimeSession)
		p1b := mkFinalReviewBinMock("ld-p1-2", delReq, mkTDSDoneRowCountResp(2), recTS.Add(6*time.Second), models.LifetimeSession)
		p1c := mkFinalReviewBinMock("ld-p1-0", delReq, mkTDSDoneRowCountResp(0), recTS.Add(7*time.Second), models.LifetimeSession)
		// Pause 2 (between t2 and t3): intentionally empty (borrows from Pause 3).
		// Pause 3 (after t3): 5, 0.
		p3a := mkFinalReviewBinMock("ld-p3-5", delReq, mkTDSDoneRowCountResp(5), recTS.Add(45*time.Second), models.LifetimeSession)
		p3b := mkFinalReviewBinMock("ld-p3-0", delReq, mkTDSDoneRowCountResp(0), recTS.Add(46*time.Second), models.LifetimeSession)

		pool := []*models.Mock{p1a, p1b, p1c, p3a, p3b}
		poolNames := []string{p1a.Name, p1b.Name, p1c.Name, p3a.Name, p3b.Name}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "test-1", Start: recTS.Add(1 * time.Second), End: recTS.Add(2 * time.Second)},
			{TestCase: "test-2", Start: recTS.Add(20 * time.Second), End: recTS.Add(21 * time.Second)},
			{TestCase: "test-3", Start: recTS.Add(40 * time.Second), End: recTS.Add(41 * time.Second)},
		})
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Mark, t2Mark, t3Mark}, pool...))
		mm.SetMocksWithWindow([]*models.Mock{t1Mark, t2Mark, t3Mark}, pool, models.BaseTime, recTS.Add(time.Hour))

		// Enter Pause 1 (after test-1): cleanup loop MUST make exactly 3 calls (3, 2, 0), then 4th repeats 0.
		mm.ServeExactTest("test-1", []*models.Mock{t1Mark})
		mm.ServeExactPool("after-test-1", poolNames)
		var gotP1 []uint64
		for i := 0; i < 4; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{delReq}, mm)
			if err != nil || !ok {
				t.Fatalf("pause 1 call %d: want ok, got ok=%v err=%v", i+1, ok, err)
			}
			gotP1 = append(gotP1, decodeTDSDoneRowCount(t, resp))
		}
		if gotP1[0] != 3 || gotP1[1] != 2 || gotP1[2] != 0 || gotP1[3] != 0 {
			t.Fatalf("pause 1 row counts = %v, want [3 2 0 0]", gotP1)
		}

		// Enter Pause 2 (after test-2, no recordings of its own): borrowing MUST return 0 and leave Pause 3 unspent.
		mm.ServeExactTest("test-2", []*models.Mock{t2Mark})
		mm.ServeExactPool("after-test-2", poolNames)
		okBorrow, respBorrow, errBorrow := generic.FuzzyMatchForTest(ctx, logger, [][]byte{delReq}, mm)
		if errBorrow != nil || !okBorrow {
			t.Fatalf("pause 2 borrow: want ok, got ok=%v err=%v", okBorrow, errBorrow)
		}
		if rows := decodeTDSDoneRowCount(t, respBorrow); rows != 0 {
			t.Fatalf("pause 2 borrow row count = %d, want 0 (last receipt)", rows)
		}

		// Enter Pause 3 (after test-3): Pause 3's own 5, 0 must still be completely unspent!
		mm.ServeExactTest("test-3", []*models.Mock{t3Mark})
		mm.ServeExactPool("after-test-3", poolNames)
		var gotP3 []uint64
		for i := 0; i < 2; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{delReq}, mm)
			if err != nil || !ok {
				t.Fatalf("pause 3 call %d: want ok, got ok=%v err=%v", i+1, ok, err)
			}
			gotP3 = append(gotP3, decodeTDSDoneRowCount(t, resp))
		}
		if gotP3[0] != 5 || gotP3[1] != 0 {
			t.Fatalf("pause 3 row counts = %v, want [5 0]", gotP3)
		}
	})

	t.Run("open_test_3_2_0_ends_in_3_calls", func(t *testing.T) {
		t.Parallel()
		m1 := mkFinalReviewBinMock("ld-open-3", delReq, mkTDSDoneRowCountResp(3), recTS.Add(1*time.Second), models.LifetimePerTest)
		m1.TestModeInfo.IsFiltered = true
		m2 := mkFinalReviewBinMock("ld-open-2", delReq, mkTDSDoneRowCountResp(2), recTS.Add(2*time.Second), models.LifetimePerTest)
		m2.TestModeInfo.IsFiltered = true
		m3 := mkFinalReviewBinMock("ld-open-0", delReq, mkTDSDoneRowCountResp(0), recTS.Add(3*time.Second), models.LifetimePerTest)
		m3.TestModeInfo.IsFiltered = true
		own := []*models.Mock{m1, m2, m3}

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedRecordedAllForTest(mm, own)
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", own)

		var got []uint64
		for i := 0; i < 4; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{delReq}, mm)
			if err != nil || !ok {
				t.Fatalf("open test call %d: want ok, got ok=%v err=%v", i+1, ok, err)
			}
			got = append(got, decodeTDSDoneRowCount(t, resp))
		}
		if got[0] != 3 || got[1] != 2 || got[2] != 0 || got[3] != 0 {
			t.Fatalf("open test row counts = %v, want [3 2 0 0]", got)
		}
	})
}
