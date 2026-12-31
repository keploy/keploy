package generic_test

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestSQLServer_OpenTest30k_RecordedOtherCustomerNeverStealsOwnRow verifies
// that on a 30,000-recording set with an open test holding 5 own rows in the
// same OPENJSON shape, recorded customers from later pauses (beyond 65,536
// UUIDs and >64 MiB origin index cap) always receive their own recorded rows
// and never steal the open test's own recordings.
//
// Proves both 1 caller and 200 concurrent callers with exact response-body
// comparison:
//  1. 200/200 recorded customers receive their own recorded row (0 own rows).
//  2. Brand-new never-recorded UUIDs still receive the open test's 5 own rows
//     in order, each once, and a 6th never-recorded UUID refuses.
func TestSQLServer_OpenTest30k_RecordedOtherCustomerNeverStealsOwnRow(t *testing.T) {
	const (
		totalRecorded = 30000
		numPauses     = 9
		openOwnCount  = 5
		callerCount   = 200
	)
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	day := "2026-12-29"
	logger := zap.NewNop()
	ctx := context.Background()

	// Build 30,000 OPENJSON recordings across 9 pauses, each carrying 3 UUIDs
	// (request_id + 2 customer-list UUIDs = 90,000 distinct UUIDs, exceeding
	// the old 65,536 cap and triggering >64 MiB OriginIndex truncation).
	mkMultiUUIDReq := func(reqUUID, custA, custB string) []byte {
		filter := fmt.Sprintf(`{"request_id":%q,"customer_ids":[%q,%q],"day":%q}`, reqUUID, custA, custB, day)
		return buildTDSPauseRPC(
			`SELECT o.id, o.total FROM dbo.orders o INNER JOIN OPENJSON(@p1, '$.customer_ids') j ON o.customer_id = j.value WHERE o.day = JSON_VALUE(@p1, '$.day')`,
			`@p1 nvarchar(4000)`,
			[]string{"@p1"},
			[]string{filter},
		)
	}

	buildEnv := func(t *testing.T) (*proxy.MockManager, []int, [][]byte) {
		t.Helper()
		perPause := totalRecorded / numPauses
		allBg := make([]*models.Mock, 0, totalRecorded)
		bgNames := make([]string, 0, totalRecorded)
		for i := 0; i < totalRecorded; i++ {
			pauseIdx := i / perPause
			if pauseIdx >= numPauses {
				pauseIdx = numPauses - 1
			}
			custNum := 3000001 + i
			reqUUID := sqlsMakeHighEntropyV4UUID(uint64(10000000 + i))
			custA := sqlsMakeHighEntropyV4UUID(uint64(20000000 + custNum))
			custB := sqlsMakeHighEntropyV4UUID(uint64(30000000 + custNum))
			ts := recTS.Add(time.Duration((pauseIdx+1)*20+2)*time.Second + time.Duration(i%perPause)*time.Microsecond)
			m := mkFinalReviewBinMock(
				fmt.Sprintf("open30k-p%d-%05d", pauseIdx+1, i),
				mkMultiUUIDReq(reqUUID, custA, custB),
				mkSQLSRowU32Resp(uint16(1+(i%60000)), uint32(custNum)),
				ts,
				models.LifetimeSession,
			)
			allBg = append(allBg, m)
			bgNames = append(bgNames, m.Name)
		}

		// Test 1..3 markers + Test 4 with 5 own rows in the exact same OPENJSON shape.
		t1 := mkFinalReviewBinMock("open30k-t1", []byte("T1"), []byte("OK"), recTS.Add(10*time.Second), models.LifetimePerTest)
		t2 := mkFinalReviewBinMock("open30k-t2", []byte("T2"), []byte("OK"), recTS.Add(30*time.Second), models.LifetimePerTest)
		t3 := mkFinalReviewBinMock("open30k-t3", []byte("T3"), []byte("OK"), recTS.Add(50*time.Second), models.LifetimePerTest)
		t4Own := make([]*models.Mock, 0, openOwnCount)
		ownBodies := make([][]byte, 0, openOwnCount)
		for i := 0; i < openOwnCount; i++ {
			ownID := 1000004 + i
			reqUUID := sqlsMakeHighEntropyV4UUID(uint64(40000000 + i))
			custA := sqlsMakeHighEntropyV4UUID(uint64(50000000 + ownID))
			custB := sqlsMakeHighEntropyV4UUID(uint64(60000000 + ownID))
			body := mkSQLSRowU32Resp(uint16(900+i), uint32(ownID))
			ownBodies = append(ownBodies, body)
			t4Own = append(t4Own, mkFinalReviewBinMock(
				fmt.Sprintf("open30k-t4-own-%d", i),
				mkMultiUUIDReq(reqUUID, custA, custB),
				body,
				recTS.Add(70*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimePerTest,
			))
		}
		allOwn := append([]*models.Mock{t1, t2, t3}, t4Own...)

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{
			10 * time.Second, 30 * time.Second, 50 * time.Second, 70 * time.Second,
			90 * time.Second, 110 * time.Second, 130 * time.Second, 150 * time.Second, 170 * time.Second,
		}, 5*time.Second)
		mm.SetMocksWithWindow(allOwn, allBg, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1})
		mm.ServeExactPool("after-test-1", bgNames)
		mm.ServeExactTest("test-2", []*models.Mock{t2})
		mm.ServeExactPool("after-test-2", bgNames)
		mm.ServeExactTest("test-3", []*models.Mock{t3})
		mm.ServeExactPool("after-test-3", bgNames)
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		mm.ServeExactTest("test-4", t4Own)

		// Pick 200 recorded customers spanning pauses 5..9 (past the old 65,536 cap).
		targetIdxs := make([]int, 0, callerCount)
		startIdx := 15000
		step := (totalRecorded - startIdx) / callerCount
		for c := 0; c < callerCount; c++ {
			targetIdxs = append(targetIdxs, startIdx+c*step)
		}
		return mm, targetIdxs, ownBodies
	}

	isOwnBody := func(got []byte, ownBodies [][]byte) bool {
		for _, ob := range ownBodies {
			if bytes.Equal(got, ob) {
				return true
			}
		}
		return false
	}

	for _, callers := range []int{1, callerCount} {
		t.Run(fmt.Sprintf("open_30k_%d_callers", callers), func(t *testing.T) {
			mm, targetIdxs, ownBodies := buildEnv(t)

			var rightCnt atomic.Int64
			var ownStolenCnt atomic.Int64
			var wrongCnt atomic.Int64
			runOne := func(c int) {
				recIdx := targetIdxs[c]
				custNum := 3000001 + recIdx
				liveReq := mkMultiUUIDReq(
					sqlsMakeHighEntropyV4UUID(uint64(90000000+callers*1000+c)),
					sqlsMakeHighEntropyV4UUID(uint64(20000000+custNum)),
					sqlsMakeHighEntropyV4UUID(uint64(30000000+custNum)),
				)
				wantBody := mkSQLSRowU32Resp(uint16(1+(recIdx%60000)), uint32(custNum))
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
				if err != nil || !ok || len(resp) == 0 {
					wrongCnt.Add(1)
					return
				}
				got := []byte(decodeGenericRespData(t, resp))
				if bytes.Equal(got, wantBody) {
					rightCnt.Add(1)
				} else if isOwnBody(got, ownBodies) {
					ownStolenCnt.Add(1)
				} else {
					wrongCnt.Add(1)
				}
			}

			if callers == 1 {
				for c := 0; c < callerCount; c++ {
					runOne(c)
				}
			} else {
				var wg sync.WaitGroup
				for c := 0; c < callerCount; c++ {
					c := c
					wg.Add(1)
					go func() {
						defer wg.Done()
						runOne(c)
					}()
				}
				wg.Wait()
			}
			if rightCnt.Load() != callerCount || ownStolenCnt.Load() != 0 || wrongCnt.Load() != 0 {
				t.Fatalf("open 30k (%d callers): right=%d/%d own_stolen=%d other_wrong=%d",
					callers, rightCnt.Load(), callerCount, ownStolenCnt.Load(), wrongCnt.Load())
			}

			// Verify all 5 own rows of test-4 are still intact and answer
			// brand-new never-recorded UUIDs in order, then a 6th refuses.
			for i := 0; i < openOwnCount; i++ {
				brandNewReq := mkMultiUUIDReq(
					sqlsMakeHighEntropyV4UUID(uint64(95000000+callers*100+i)),
					sqlsMakeHighEntropyV4UUID(uint64(96000000+callers*100+i)),
					sqlsMakeHighEntropyV4UUID(uint64(97000000+callers*100+i)),
				)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{brandNewReq}, mm)
				if err != nil || !ok || len(resp) == 0 {
					t.Fatalf("open 30k (%d callers): brand-new call #%d want own row #%d, got ok=%v err=%v", callers, i, i, ok, err)
				}
				got := []byte(decodeGenericRespData(t, resp))
				if !bytes.Equal(got, ownBodies[i]) {
					t.Fatalf("open 30k (%d callers): brand-new call #%d got wrong own body", callers, i)
				}
			}
			extraBrandNew := mkMultiUUIDReq(
				sqlsMakeHighEntropyV4UUID(uint64(98000000+callers)),
				sqlsMakeHighEntropyV4UUID(uint64(98100000+callers)),
				sqlsMakeHighEntropyV4UUID(uint64(98200000+callers)),
			)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{extraBrandNew}, mm); err == nil && ok && len(resp) > 0 {
				t.Fatalf("open 30k (%d callers): 6th brand-new call after 5 own rows spent must refuse, got len=%d", callers, len(resp))
			}
		})
	}
}

// TestGenericAndTDS_OpenTest_MaskedEmailOutsideRecordedNeverStealsOwnRow covers
// request-masked sets (masked email + clear customer_id) for both SQL Server
// TDS RPC and Generic JSON with 1 and 200 callers: recorded masked customers
// must receive their own recorded rows (0 open-test own rows stolen), while
// brand-new never-recorded customers still receive the open test's own rows.
func TestGenericAndTDS_OpenTest_MaskedEmailOutsideRecordedNeverStealsOwnRow(t *testing.T) {
	const (
		totalRecorded = 400
		openOwnCount  = 5
		callerCount   = 200
	)
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	day := "2026-12-29"
	logger := zap.NewNop()
	ctx := context.Background()

	mkReq := func(isTDS bool, reqUUID, custID, email string) []byte {
		if isTDS {
			return buildTDSPauseRPC(
				`SELECT o.id, o.total FROM dbo.masked_orders o WHERE o.customer_id = @p1 AND o.email = @p2 AND o.req_id = @p3 AND o.day = @p4`,
				`@p1 nvarchar(64),@p2 nvarchar(128),@p3 nvarchar(64),@p4 nvarchar(16)`,
				[]string{"@p1", "@p2", "@p3", "@p4"},
				[]string{custID, email, reqUUID, day},
			)
		}
		return []byte(fmt.Sprintf(`READ masked_orders {"request_id":%q,"customer_id":%q,"email":%q,"day":%q}`+"\n", reqUUID, custID, email, day))
	}
	mkResp := func(isTDS bool, id uint32) []byte {
		if isTDS {
			return mkSQLSRowU32Resp(uint16(1+(id%60000)), id)
		}
		return []byte(fmt.Sprintf("row-%d\n", id))
	}
	applyMask := func(m *models.Mock, email string) {
		m.Noise = []string{email}
		if m.Spec.Metadata == nil {
			m.Spec.Metadata = map[string]string{}
		}
		m.Spec.Metadata["keployPII"] = "true"
		m.Spec.Metadata["keployPIINoise"] = "email"
	}

	for _, isTDS := range []bool{true, false} {
		proto := "generic_json"
		if isTDS {
			proto = "mssql_tds"
		}
		for _, callers := range []int{1, callerCount} {
			t.Run(fmt.Sprintf("%s_%dc", proto, callers), func(t *testing.T) {
				allBg := make([]*models.Mock, 0, totalRecorded)
				bgNames := make([]string, 0, totalRecorded)
				for i := 0; i < totalRecorded; i++ {
					custNum := 3100001 + i
					custID := fmt.Sprintf("cust-%d", custNum)
					email := fmt.Sprintf("rec-user-%d@example.test", custNum)
					reqUUID := sqlsMakeHighEntropyV4UUID(uint64(70000000 + i))
					m := mkFinalReviewBinMock(
						fmt.Sprintf("masked-bg-%d", i),
						mkReq(isTDS, reqUUID, custID, email),
						mkResp(isTDS, uint32(custNum)),
						recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimeSession,
					)
					applyMask(m, email)
					allBg = append(allBg, m)
					bgNames = append(bgNames, m.Name)
				}
				t1 := mkFinalReviewBinMock("masked-t1", []byte("T1"), []byte("OK"), recTS.Add(10*time.Second), models.LifetimePerTest)
				t2Own := make([]*models.Mock, 0, openOwnCount)
				ownBodies := make([][]byte, 0, openOwnCount)
				for i := 0; i < openOwnCount; i++ {
					ownID := 1200001 + i
					custID := fmt.Sprintf("cust-own-%d", ownID)
					email := fmt.Sprintf("own-user-%d@example.test", ownID)
					reqUUID := sqlsMakeHighEntropyV4UUID(uint64(71000000 + i))
					body := mkResp(isTDS, uint32(ownID))
					ownBodies = append(ownBodies, body)
					m := mkFinalReviewBinMock(
						fmt.Sprintf("masked-t2-own-%d", i),
						mkReq(isTDS, reqUUID, custID, email),
						body,
						recTS.Add(30*time.Second+time.Duration(i)*time.Millisecond),
						models.LifetimePerTest,
					)
					applyMask(m, email)
					t2Own = append(t2Own, m)
				}
				allOwn := append([]*models.Mock{t1}, t2Own...)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 5*time.Second)
				allRecs := make([]*models.Mock, 0, len(allOwn)+len(allBg))
				allRecs = append(allRecs, allOwn...)
				allRecs = append(allRecs, allBg...)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, rec := range allRecs {
						r := rec
						if !visit(r.Name, func() (*models.Mock, error) { return r, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(allOwn, allBg, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1})
				mm.ServeExactPool("after-test-1", bgNames)
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", t2Own)

				isOwn := func(got []byte) bool {
					for _, ob := range ownBodies {
						if bytes.Equal(got, ob) {
							return true
						}
					}
					return false
				}

				var rightCnt, ownStolenCnt, otherWrongCnt atomic.Int64
				runOne := func(c int) {
					recIdx := totalRecorded - callerCount + c
					custNum := 3100001 + recIdx
					liveReq := mkReq(
						isTDS,
						sqlsMakeHighEntropyV4UUID(uint64(72000000+callers*1000+c)),
						fmt.Sprintf("cust-%d", custNum),
						fmt.Sprintf("live-secret-%d@masked.test", c),
					)
					wantBody := mkResp(isTDS, uint32(custNum))
					ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
					if err != nil || !ok || len(resp) == 0 {
						otherWrongCnt.Add(1)
						return
					}
					got := []byte(decodeGenericRespData(t, resp))
					if bytes.Equal(got, wantBody) {
						rightCnt.Add(1)
					} else if isOwn(got) {
						ownStolenCnt.Add(1)
					} else {
						otherWrongCnt.Add(1)
					}
				}
				if callers == 1 {
					for c := 0; c < callerCount; c++ {
						runOne(c)
					}
				} else {
					var wg sync.WaitGroup
					for c := 0; c < callerCount; c++ {
						c := c
						wg.Add(1)
						go func() {
							defer wg.Done()
							runOne(c)
						}()
					}
					wg.Wait()
				}
				if rightCnt.Load() != callerCount || ownStolenCnt.Load() != 0 || otherWrongCnt.Load() != 0 {
					t.Fatalf("%s (%dc) masked open: right=%d/%d own_stolen=%d other_wrong=%d",
						proto, callers, rightCnt.Load(), callerCount, ownStolenCnt.Load(), otherWrongCnt.Load())
				}
			})
		}
	}
}

// TestGenericAndTDS_OpenTest_NoPauseSchedule_OtherTestRecordedNeverStealsOwnRow
// verifies that on a back-to-back multi-test set with zero background pool
// (bgPool == nil) and NO pause schedule, a customer recorded in test-1 can
// never steal test-2's own recording while test-2 is open.
func TestGenericAndTDS_OpenTest_NoPauseSchedule_OtherTestRecordedNeverStealsOwnRow(t *testing.T) {
	recTS := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	day := "2026-12-29"
	logger := zap.NewNop()
	ctx := context.Background()

	mkReq := func(reqUUID, custUUID string) []byte {
		filter := fmt.Sprintf(`{"request_id":%q,"customer_ids":[%q],"day":%q}`, reqUUID, custUUID, day)
		return buildTDSPauseRPC(
			`SELECT o.id, o.total FROM dbo.orders o INNER JOIN OPENJSON(@p1, '$.customer_ids') j ON o.customer_id = j.value WHERE o.day = JSON_VALUE(@p1, '$.day')`,
			`@p1 nvarchar(4000)`,
			[]string{"@p1"},
			[]string{filter},
		)
	}

	custT1 := sqlsMakeHighEntropyV4UUID(81000001)
	custT2 := sqlsMakeHighEntropyV4UUID(82000002)
	t1Own := mkFinalReviewBinMock(
		"nopause-t1-own",
		mkReq(sqlsMakeHighEntropyV4UUID(81000011), custT1),
		mkSQLSRowU32Resp(101, 1000001),
		recTS.Add(10*time.Second),
		models.LifetimePerTest,
	)
	t2OwnBody := mkSQLSRowU32Resp(202, 2000002)
	t2Own := mkFinalReviewBinMock(
		"nopause-t2-own",
		mkReq(sqlsMakeHighEntropyV4UUID(82000022), custT2),
		t2OwnBody,
		recTS.Add(20*time.Second),
		models.LifetimePerTest,
	)

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	// Deliberately NO pause schedule and NO background pool (unfiltered = nil).
	seedRecordedAllForTest(mm, []*models.Mock{t1Own, t2Own})
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, nil, models.BaseTime, recTS.Add(time.Hour))
	mm.ServeExactTest("test-1", []*models.Mock{t1Own})
	mm.ServeExactTest("test-2", []*models.Mock{t2Own})

	// Asking for test-1's recorded customer while test-2 is open MUST NOT steal test-2's own row.
	liveT1 := mkReq(sqlsMakeHighEntropyV4UUID(83000033), custT1)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveT1}, mm); err == nil && ok && len(resp) > 0 {
		got := []byte(decodeGenericRespData(t, resp))
		if bytes.Equal(got, t2OwnBody) {
			t.Fatalf("no-pause 2-test set: test-1 customer stole test-2's own row")
		}
	}

	// Brand-new never-recorded UUID still gets test-2's own row.
	liveNew := mkReq(sqlsMakeHighEntropyV4UUID(84000044), sqlsMakeHighEntropyV4UUID(85000055))
	ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveNew}, mm)
	if err != nil || !ok || len(resp) == 0 || !bytes.Equal([]byte(decodeGenericRespData(t, resp)), t2OwnBody) {
		t.Fatalf("no-pause 2-test set: brand-new UUID want test-2 own row, got ok=%v err=%v", ok, err)
	}
}
