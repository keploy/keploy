package generic_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func seedRecordedAllForTest(mm *proxy.MockManager, mocks []*models.Mock) {
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range mocks {
			mc := m
			if !visit(mc.Name, func() (*models.Mock, error) { return mc, nil }) {
				break
			}
		}
		return nil
	})
}

func TestGeneric_12HexAndNonSafeOpenRead_RefusesOwnDataLeak(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(5 * time.Minute)

	kinds := []struct {
		name     string
		ownKeys  []string
		bgPrefix string
		liveKeys []string
	}{
		{
			name:     "hex_12",
			ownKeys:  []string{"e69a7e6757cc", "b8dddeac3565", "96d228ade36e", "877466ffd21f", "5be46b0ceb52"},
			bgPrefix: "bg",
			liveKeys: []string{"f1e2d3c4b5a6", "a0b1c2d3e4f5", "1a2b3c4d5e6f", "9f8e7d6c5b4a", "4c5d6e7f8a9b", "7e6d5c4b3a29"},
		},
		{
			name:     "order_n",
			ownKeys:  []string{"order-2000001", "order-2000002", "order-2000003", "order-2000004", "order-2000005"},
			bgPrefix: "ord",
			liveKeys: []string{"order-8900101", "order-8900102", "order-8900103", "order-8900104", "order-8900105", "order-8900106"},
		},
		{
			name:     "private_ip",
			ownKeys:  []string{"10.0.1.11", "10.0.1.12", "10.0.1.13", "10.0.1.14", "10.0.1.15"},
			bgPrefix: "ip",
			liveKeys: []string{"10.9.9.1", "10.9.9.2", "10.9.9.3", "10.9.9.4", "10.9.9.5", "10.9.9.6"},
		},
	}

	for _, tc := range kinds {
		t.Run(tc.name, func(t *testing.T) {
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
			own2 := make([]*models.Mock, 0, len(tc.ownKeys))
			for i, k := range tc.ownKeys {
				req := fmt.Sprintf("READ own %s 2026-12-28\n", k)
				resp := fmt.Sprintf("own-%s\n", k)
				own2 = append(own2, mkFinalReviewBinMock(
					fmt.Sprintf("t2-own-%d", i),
					[]byte(req), []byte(resp),
					recTS.Add(35*time.Second+time.Duration(i)*time.Millisecond),
					models.LifetimePerTest,
				))
			}
			bg := make([]*models.Mock, 0, 40)
			for i := 0; i < 40; i++ {
				var k string
				switch tc.name {
				case "hex_12":
					k = fmt.Sprintf("aa11bb22%04x", i+1)
				case "order_n":
					k = fmt.Sprintf("order-%d", 1500000+i)
				case "private_ip":
					k = fmt.Sprintf("10.1.2.%d", i+1)
				}
				req := fmt.Sprintf("READ own %s 2026-12-28\n", k)
				resp := fmt.Sprintf("own-%s\n", k)
				bg = append(bg, mkGenericPauseTextMock(
					fmt.Sprintf("%s-bg-%d", tc.bgPrefix, i),
					req, resp,
					recTS.Add(2*time.Second+time.Duration(i)*time.Millisecond),
					nil,
				))
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			allOwn := append([]*models.Mock{t1Own}, own2...)
			mm.SetMocksWithWindow(allOwn, bg, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactTest("test-2", own2)

			answered := 0
			for _, lk := range tc.liveKeys {
				liveReq := fmt.Sprintf("READ own %s 2026-12-28\n", lk)
				ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(liveReq)}, mm)
				if err == nil && ok {
					answered++
					t.Errorf("%s open read for unseen key %q leaked another call's data: %q", tc.name, lk, decodeGenericRespData(t, resp))
				}
			}
			if answered != 0 {
				t.Fatalf("%s open read MUST refuse all %d unseen callers, got %d answered", tc.name, len(tc.liveKeys), answered)
			}
		})
	}
}

func TestSQLServer_TodayGiantRead_BoundedVisitsAndOldDateRefused(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkTDSRead := func(id int, day string) []byte {
		sqlText := fmt.Sprintf("SELECT id, payload FROM dbo.items WHERE id = %d AND created_day = '%s'", id, day)
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}
	mkTDSRowResp := func(id int) []byte {
		return []byte(fmt.Sprintf("TDS-ROW-own-%d", id))
	}

	bg := make([]*models.Mock, 0, 160)
	// 80 recordings of id=1500001 on 2026-12-27 (giant bucket >= 64).
	for i := 0; i < 80; i++ {
		bg = append(bg, mkFinalReviewBinMock(
			fmt.Sprintf("tds-eq-%03d", i),
			mkTDSRead(1500001, "2026-12-27"),
			mkTDSRowResp(1500001),
			recTS.Add(2*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimeSession,
		))
	}
	// 80 distinct IDs on 2026-12-27.
	for i := 0; i < 80; i++ {
		id := 2000000 + i
		bg = append(bg, mkFinalReviewBinMock(
			fmt.Sprintf("tds-diff-%03d", i),
			mkTDSRead(id, "2026-12-27"),
			mkTDSRowResp(id),
			recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimeSession,
		))
	}
	t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
	t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
	bgNames := make([]string, len(bg))
	for i, m := range bg {
		bgNames[i] = m.Name
	}

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run(state, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
			seedRecordedAllForTest(mm, allMocks)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			if openTest {
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.ServeExactPool("after-test-1", bgNames)
			}

			// Warm up index with one call.
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(1500001, "2026-12-28")}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-ROW-own-1500001" {
				t.Fatalf("%s warmup today call failed: ok=%v resp=%q err=%v", state, ok, decodeGenericRespData(t, resp), err)
			}
			// Measure visits on a warm today call against the 80-rec giant bucket.
			generic.ResetCandidateVisitCounterForTest(true)
			defer generic.ResetCandidateVisitCounterForTest(false)
			ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(1500001, "2026-12-28")}, mm)
			visits := generic.CandidateVisitCountForTest()
			if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-ROW-own-1500001" {
				t.Fatalf("%s warm today call failed: ok=%v resp=%q err=%v", state, ok, decodeGenericRespData(t, resp), err)
			}
			if visits > 8 {
				t.Fatalf("%s warm today giant-bucket read visited %d candidates (want <= 8, O(1) index)", state, visits)
			}

			// Control: old 2019 date MUST STILL refuse.
			if okOld, respOld, errOld := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead(1500001, "2019-01-15")}, mm); errOld == nil && okOld {
				t.Fatalf("%s old 2019 date MUST refuse, got %q", state, decodeGenericRespData(t, respOld))
			}
		})
	}
}

func TestSQLServer_UUIDDateTodayAndChanged_AndUnsafeEntityNotGiantServed(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkTDSUUIDRead := func(id, day string) []byte {
		sqlText := fmt.Sprintf("SELECT id, payload FROM dbo.items WHERE id = '%s' AND created_day = '%s'", id, day)
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}
	t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
	t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)

	// 1. UUID + date "today" (recorded UUID with 80 copies) and "changed" (new UUID)
	// MUST both stay O(1) (visits <= 8) in both gap and open states.
	recUUID := "9a452baa-9c13-4a87-a691-34291aeb2bf0"
	newUUID := "e4a1b8c2-7d3f-49a6-8b5e-1c2d3e4f5a60"
	bgUUID := make([]*models.Mock, 0, 140)
	for i := 0; i < 80; i++ {
		bgUUID = append(bgUUID, mkFinalReviewBinMock(
			fmt.Sprintf("tds-u-eq-%03d", i),
			mkTDSUUIDRead(recUUID, "2026-12-27"),
			[]byte("TDS-ROW-own-"+recUUID),
			recTS.Add(2*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimeSession,
		))
	}
	for i := 0; i < 60; i++ {
		u := fmt.Sprintf("216a2216-ae81-4166-ae7f-cc0b9377%04x", i+1)
		bgUUID = append(bgUUID, mkFinalReviewBinMock(
			fmt.Sprintf("tds-u-diff-%03d", i),
			mkTDSUUIDRead(u, "2026-12-27"),
			[]byte("TDS-ROW-own-"+u),
			recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimeSession,
		))
	}
	bgUUIDNames := make([]string, len(bgUUID))
	for i, m := range bgUUID {
		bgUUIDNames[i] = m.Name
	}

	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run("uuid_date/"+state, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			allUUIDMocks := append([]*models.Mock{t1Own, t2Own}, bgUUID...)
			seedRecordedAllForTest(mm, allUUIDMocks)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bgUUID, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			if openTest {
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgUUIDNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.ServeExactPool("after-test-1", bgUUIDNames)
			}

			// Warmup + verify recorded UUID "today" hits its own row in <= 8 visits.
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSUUIDRead(recUUID, "2026-12-28")}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-ROW-own-"+recUUID {
				t.Fatalf("%s warmup uuid today failed: ok=%v resp=%q err=%v", state, ok, decodeGenericRespData(t, resp), err)
			}
			generic.ResetCandidateVisitCounterForTest(true)
			ok, resp, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSUUIDRead(recUUID, "2026-12-28")}, mm)
			todayVisits := generic.CandidateVisitCountForTest()
			generic.ResetCandidateVisitCounterForTest(false)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-ROW-own-"+recUUID {
				t.Fatalf("%s warm uuid today failed: ok=%v resp=%q err=%v", state, ok, decodeGenericRespData(t, resp), err)
			}
			if todayVisits > 8 {
				t.Fatalf("%s warm uuid today visited %d candidates (want <= 8)", state, todayVisits)
			}

			// Warmup + verify new UUID "changed" answers in <= 8 visits.
			ok, _, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSUUIDRead(newUUID, "2026-12-28")}, mm)
			if err != nil || !ok {
				t.Fatalf("%s warmup uuid changed failed: ok=%v err=%v", state, ok, err)
			}
			generic.ResetCandidateVisitCounterForTest(true)
			ok, _, err = generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSUUIDRead(newUUID, "2026-12-28")}, mm)
			chgVisits := generic.CandidateVisitCountForTest()
			generic.ResetCandidateVisitCounterForTest(false)
			if err != nil || !ok {
				t.Fatalf("%s warm uuid changed failed: ok=%v err=%v", state, ok, err)
			}
			if chgVisits > 8 {
				t.Fatalf("%s warm uuid changed visited %d candidates (want <= 8)", state, chgVisits)
			}
		})
	}

	// 2. Giant TDS open read with an Unsafe non-UUID entity code (ORD-1..ORD-50)
	// MUST NOT use ClaimNextOrdered to serve Rec 1 to unrecorded ORD-99.
	t.Run("unsafe_entity_code_ord99_refused_in_open_test", func(t *testing.T) {
		mkTDSCodeUUID := func(code, reqUUID string) []byte {
			sqlText := fmt.Sprintf("SELECT id, payload FROM dbo.orders WHERE code = '%s' AND req_id = '%s'", code, reqUUID)
			utf16 := make([]byte, 0, len(sqlText)*2)
			for _, r := range sqlText {
				utf16 = append(utf16, byte(r), byte(r>>8))
			}
			return mkCand2TDSMultiPacket(0x01, utf16, 4096)
		}
		bgOrd := make([]*models.Mock, 0, 50)
		for i := 1; i <= 50; i++ {
			u := fmt.Sprintf("317b3327-bf92-4277-bf8a-dd1c0488%04x", i)
			bgOrd = append(bgOrd, mkFinalReviewBinMock(
				fmt.Sprintf("tds-ord-%03d", i),
				mkTDSCodeUUID(fmt.Sprintf("ORD-%d", i), u),
				[]byte(fmt.Sprintf("TDS-ORD-ROW-%d", i)),
				recTS.Add(2*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimeSession,
			))
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		allOrdMocks := append([]*models.Mock{t1Own, t2Own}, bgOrd...)
		seedRecordedAllForTest(mm, allOrdMocks)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bgOrd, models.BaseTime, recTS.Add(time.Hour))
		bgOrdNames := make([]string, len(bgOrd))
		for i, m := range bgOrd {
			bgOrdNames[i] = m.Name
		}
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgOrdNames, nil)
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSCodeUUID("ORD-99", newUUID)}, mm); err == nil && ok {
			t.Fatalf("unrecorded ORD-99 with new UUID MUST NOT serve Rec 1, got %q", decodeGenericRespData(t, resp))
		}
	})
}

// TestSQLServerAndGeneric_EqualRecordedRead_200Concurrent_FiveRounds_BothStates
// verifies that 200 concurrent callers making the exact same recorded READ
// answer 200/200 across 5 rounds in both states (between tests & open test) on
// both same-day and next-day clocks without exhausting repeatable reads.
func TestSQLServerAndGeneric_EqualRecordedRead_200Concurrent_FiveRounds_BothStates(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

	mkTDSRead := func(id int, day string) []byte {
		sqlText := fmt.Sprintf("SELECT id, payload FROM dbo.items WHERE id = %d AND created_day = '%s'", id, day)
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}

	protos := []struct {
		name      string
		mkReq     func(id int, day string) []byte
		mkResp    func(id int) []byte
		wantEqual string
	}{
		{
			name:      "generic",
			mkReq:     func(id int, day string) []byte { return []byte(fmt.Sprintf("READ own %d %s\n", id, day)) },
			mkResp:    func(id int) []byte { return []byte(fmt.Sprintf("own-%d\n", id)) },
			wantEqual: "own-1500001\n",
		},
		{
			name:      "sql_server_tds",
			mkReq:     mkTDSRead,
			mkResp:    func(id int) []byte { return []byte(fmt.Sprintf("TDS-ROW-own-%d", id)) },
			wantEqual: "TDS-ROW-own-1500001",
		},
	}

	days := []struct {
		name    string
		liveNow time.Time
		liveDay string
	}{
		{name: "same_day", liveNow: recTS.Add(time.Minute), liveDay: "2026-12-27"},
		{name: "next_day", liveNow: recTS.Add(24 * time.Hour), liveDay: "2026-12-28"},
	}

	for _, proto := range protos {
		for _, day := range days {
			for _, openTest := range []bool{false, true} {
				state := "gap"
				if openTest {
					state = "open"
				}
				t.Run(fmt.Sprintf("%s/%s/%s", proto.name, day.name, state), func(t *testing.T) {
					t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
					t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
					// Only 20 copies of id=1500001 + 40 distinct IDs, queried by
					// 200 concurrent callers across 5 rounds (1,000 total reads).
					bg := make([]*models.Mock, 0, 60)
					for i := 0; i < 20; i++ {
						bg = append(bg, mkFinalReviewBinMock(
							fmt.Sprintf("eq-%02d", i),
							proto.mkReq(1500001, "2026-12-27"),
							proto.mkResp(1500001),
							recTS.Add(2*time.Second+time.Duration(i)*time.Millisecond),
							models.LifetimeSession,
						))
					}
					for i := 0; i < 40; i++ {
						id := 2000000 + i
						bg = append(bg, mkFinalReviewBinMock(
							fmt.Sprintf("diff-%02d", i),
							proto.mkReq(id, "2026-12-27"),
							proto.mkResp(id),
							recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
							models.LifetimeSession,
						))
					}
					bgNames := make([]string, len(bg))
					for i, m := range bg {
						bgNames[i] = m.Name
					}
					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return day.liveNow, true })
					seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
					allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
					seedRecordedAllForTest(mm, allMocks)
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					if openTest {
						mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
						mm.ServeExactTest("test-2", []*models.Mock{t2Own})
					} else {
						mm.ServeExactPool("after-test-1", bgNames)
					}

					liveBytes := proto.mkReq(1500001, day.liveDay)
					for round := 1; round <= 5; round++ {
						var okCount atomic.Int32
						var wg sync.WaitGroup
						for c := 0; c < 200; c++ {
							wg.Add(1)
							go func() {
								defer wg.Done()
								ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveBytes}, mm)
								if err == nil && ok && decodeGenericRespData(t, resp) == proto.wantEqual {
									okCount.Add(1)
								}
							}()
						}
						wg.Wait()
						if got := okCount.Load(); got != 200 {
							t.Fatalf("round %d: equal recorded READ got %d/200 (want 200/200)", round, got)
						}
					}
				})
			}
		}
	}
}

// TestGeneric_EchoIDWriteWithData_RefusesForeignAnswer_BothStates verifies
// that a Generic WRITE whose recorded answer echoes the request ID
// ("wrote-<id>") refuses a new unrecorded plain number, order-N, 12-hex, or
// private IP in BOTH gap and open-test states (never serving another ID's
// recorded answer).
func TestGeneric_EchoIDWriteWithData_RefusesForeignAnswer_BothStates(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	cases := []struct {
		name    string
		mkID    func(i int) string
		liveID  string
		liveDay string
	}{
		{
			name:    "num",
			mkID:    func(i int) string { return fmt.Sprintf("%d", 1500001+i) },
			liveID:  "8900100",
			liveDay: "2026-12-28",
		},
		{
			name:    "order_n",
			mkID:    func(i int) string { return fmt.Sprintf("order-%d", 1500001+i) },
			liveID:  "order-8900100",
			liveDay: "2026-12-28",
		},
		{
			name:    "hex_12",
			mkID:    func(i int) string { return fmt.Sprintf("a1b2c3%06x", 0x100000+i) },
			liveID:  "f6e5d4c3b2a1",
			liveDay: "2026-12-28",
		},
		{
			name:    "private_ip",
			mkID:    func(i int) string { return fmt.Sprintf("10.0.%d.%d", 1+(i/200), 1+(i%200)) },
			liveID:  "10.99.88.77",
			liveDay: "2026-12-28",
		},
	}

	for _, tc := range cases {
		for _, openTest := range []bool{false, true} {
			state := "gap"
			if openTest {
				state = "open"
			}
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
				t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
				// 96 recordings (>= 64 giant-bucket threshold) whose answers
				// echo the recorded request ID ("wrote-<id>\n").
				bg := make([]*models.Mock, 0, 96)
				for i := 0; i < 96; i++ {
					id := tc.mkID(i)
					ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
					if i >= 48 {
						ts = recTS.Add(22*time.Second + time.Duration(i-48)*time.Millisecond)
					}
					bg = append(bg, mkFinalReviewBinMock(
						fmt.Sprintf("echo-w-%03d", i),
						[]byte(fmt.Sprintf("WRITE item %s 2026-12-27\n", id)),
						[]byte(fmt.Sprintf("wrote-%s\n", id)),
						ts,
						models.LifetimeSession,
					))
				}
				bgNames := make([]string, len(bg))
				for i, m := range bg {
					bgNames[i] = m.Name
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
				seedRecordedAllForTest(mm, allMocks)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				if openTest {
					mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				} else {
					mm.ServeExactPool("after-test-1", bgNames)
				}

				liveReq := []byte(fmt.Sprintf("WRITE item %s %s\n", tc.liveID, tc.liveDay))
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm); err == nil && ok {
					t.Fatalf("%s/%s echo-id write with data MUST refuse new id %q, got foreign answer %q", tc.name, state, tc.liveID, decodeGenericRespData(t, resp))
				}
			})
		}
	}

	// Same-day (NO date, NO UUID) echo-id data-bearing writes in BOTH large
	// (>=64, ShapeBucketIndex path) and small (<16, matchOutsideChangedWritePool
	// / homogeneous-fast path) pools MUST refuse foreign wrote-<other> answers
	// in both between-tests and open-test states.
	for _, tc := range cases {
		for _, poolSize := range []int{4, 96} {
			for _, openTest := range []bool{false, true} {
				state := "gap"
				if openTest {
					state = "open"
				}
				t.Run(fmt.Sprintf("sameday_nodate/%s/n%d/%s", tc.name, poolSize, state), func(t *testing.T) {
					sameNow := recTS.Add(time.Minute)
					t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
					t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
					bg := make([]*models.Mock, 0, poolSize)
					for i := 0; i < poolSize; i++ {
						id := tc.mkID(i)
						ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
						if i >= poolSize/2 {
							ts = recTS.Add(22*time.Second + time.Duration(i-poolSize/2)*time.Millisecond)
						}
						bg = append(bg, mkFinalReviewBinMock(
							fmt.Sprintf("sd-echo-w-%03d", i),
							[]byte(fmt.Sprintf("WRITE item %s\n", id)),
							[]byte(fmt.Sprintf("wrote-%s\n", id)),
							ts,
							models.LifetimeSession,
						))
					}
					bgNames := make([]string, len(bg))
					for i, m := range bg {
						bgNames[i] = m.Name
					}
					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return sameNow, true })
					seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
					allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
					seedRecordedAllForTest(mm, allMocks)
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					if openTest {
						mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
						mm.ServeExactTest("test-2", []*models.Mock{t2Own})
					} else {
						mm.ServeExactPool("after-test-1", bgNames)
					}

					liveReq := []byte(fmt.Sprintf("WRITE item %s\n", tc.liveID))
					if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm); err == nil && ok {
						t.Fatalf("sameday_nodate/%s/n%d/%s MUST refuse foreign answer, got %q", tc.name, poolSize, state, decodeGenericRespData(t, resp))
					}
				})
			}
		}
	}

	// Open-test everyday UUID+today bare-receipt writes MUST answer in O(1)
	// bounded visits, while data-bearing differing-answer UUID writes refuse
	// in O(1) (matching DecideInOpenTestOutsideChangedCall across M0 and M0-hook).
	t.Run("open_test_everyday_uuid_answers_o1", func(t *testing.T) {
		for _, bareReceipt := range []bool{true, false} {
			sub := "bare_receipt_answers"
			if !bareReceipt {
				sub = "data_bearing_refuses"
			}
			t.Run(sub, func(t *testing.T) {
				t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
				t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
				bg := make([]*models.Mock, 0, 96)
				for i := 0; i < 96; i++ {
					uid := fmt.Sprintf("550e8400-e29b-41d4-a716-%012d", i+1)
					ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
					if i >= 48 {
						ts = recTS.Add(22*time.Second + time.Duration(i-48)*time.Millisecond)
					}
					resp := []byte("OK\n")
					if !bareReceipt {
						resp = []byte(fmt.Sprintf("wrote-%s\n", uid))
					}
					bg = append(bg, mkFinalReviewBinMock(
						fmt.Sprintf("uuid-w-%s-%03d", sub, i),
						[]byte(fmt.Sprintf("WRITE order %s 2026-12-27\n", uid)),
						resp,
						ts,
						models.LifetimeSession,
					))
				}
				bgNames := make([]string, len(bg))
				for i, m := range bg {
					bgNames[i] = m.Name
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
				seedRecordedAllForTest(mm, allMocks)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})

				generic.ResetCandidateVisitCounterForTest(true)
				liveReq := []byte("WRITE order 990e8400-e29b-41d4-a716-999999999999 2026-12-28\n")
				ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
				visits := generic.CandidateVisitCountForTest()
				generic.ResetCandidateVisitCounterForTest(false)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok != bareReceipt {
					t.Fatalf("%s: got ok=%v, want %v", sub, ok, bareReceipt)
				}
				if bareReceipt && visits > 12 {
					t.Fatalf("%s walked %d candidates (want <= 12)", sub, visits)
				}
			})
		}
	})

	// SQL Server read with changed unsafe slot (day_of_week 5 -> 6) on a giant
	// bucket MUST refuse in O(1) bounded visits in both gap and open states
	// instead of falling through to a full-pool walk.
	mkTDSSQLBatch := func(sqlText string) []byte {
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}
	for _, openTest := range []bool{false, true} {
		state := "gap"
		if openTest {
			state = "open"
		}
		t.Run("tds_weekday_read_bounded_visits/"+state, func(t *testing.T) {
			t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
			t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
			bg := make([]*models.Mock, 0, 96)
			for i := 0; i < 96; i++ {
				uid := fmt.Sprintf("660e8400-e29b-41d4-a716-%012d", i+1)
				ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
				if i >= 48 {
					ts = recTS.Add(22*time.Second + time.Duration(i-48)*time.Millisecond)
				}
				sqlText := fmt.Sprintf("SELECT id, name FROM items WHERE id = '%s' AND day = '2026-12-27' AND day_of_week = 5", uid)
				bg = append(bg, mkFinalReviewBinMock(
					fmt.Sprintf("tds-dow-%03d", i),
					mkTDSSQLBatch(sqlText),
					[]byte(fmt.Sprintf("TDS-ROW-own-%s", uid)),
					ts,
					models.LifetimeSession,
				))
			}
			bgNames := make([]string, len(bg))
			for i, m := range bg {
				bgNames[i] = m.Name
			}
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
			allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
			seedRecordedAllForTest(mm, allMocks)
			mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			if openTest {
				mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
			} else {
				mm.ServeExactPool("after-test-1", bgNames)
			}

			generic.ResetCandidateVisitCounterForTest(true)
			liveSQL := "SELECT id, name FROM items WHERE id = '990e8400-e29b-41d4-a716-999999999999' AND day = '2026-12-28' AND day_of_week = 6"
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSSQLBatch(liveSQL)}, mm); err == nil && ok {
				generic.ResetCandidateVisitCounterForTest(false)
				t.Fatalf("tds_weekday_read/%s MUST refuse day_of_week 5->6, got %q", state, decodeGenericRespData(t, resp))
			}
			visits := generic.CandidateVisitCountForTest()
			generic.ResetCandidateVisitCounterForTest(false)
			if visits > 68 {
				t.Fatalf("tds_weekday_read/%s walked %d candidates (want <= 68 bounded visits)", state, visits)
			}
		})
	}

	// Big shape (> 256 recordings): changed Generic read and write
	// decide at once without walking all recordings.
	t.Run("big_shape_over_256_zero_walk", func(t *testing.T) {
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
		bg := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
			if i >= 150 {
				ts = recTS.Add(22*time.Second + time.Duration(i-150)*time.Millisecond)
			}
			bg = append(bg, mkFinalReviewBinMock(
				fmt.Sprintf("big-r-%03d", i),
				[]byte(fmt.Sprintf("READ item order-%d 2026-12-27\n", 1500000+i)),
				[]byte(fmt.Sprintf("own-order-%d\n", 1500000+i)),
				ts,
				models.LifetimeSession,
			))
		}
		bgNames := make([]string, len(bg))
		for i, m := range bg {
			bgNames[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
		seedRecordedAllForTest(mm, allMocks)
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})

		// Recorded ID + today -> own row in O(1).
		generic.ResetCandidateVisitCounterForTest(true)
		okHit, respHit, errHit := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("READ item order-1500042 2026-12-28\n")}, mm)
		visitsHit := generic.CandidateVisitCountForTest()
		generic.ResetCandidateVisitCounterForTest(false)
		if errHit != nil || !okHit || decodeGenericRespData(t, respHit) != "own-order-1500042\n" {
			t.Fatalf("big-shape recorded read failed: ok=%v resp=%q err=%v", okHit, decodeGenericRespData(t, respHit), errHit)
		}
		if visitsHit > 4 {
			t.Fatalf("big-shape recorded read visited %d candidates (want <= 4)", visitsHit)
		}

		// Unknown ID -> refused at once with 0 visits.
		generic.ResetCandidateVisitCounterForTest(true)
		if okMiss, respMiss, errMiss := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("READ item order-9999999 2026-12-28\n")}, mm); errMiss == nil && okMiss {
			generic.ResetCandidateVisitCounterForTest(false)
			t.Fatalf("big-shape unknown read MUST refuse, got %q", decodeGenericRespData(t, respMiss))
		}
		visitsMiss := generic.CandidateVisitCountForTest()
		generic.ResetCandidateVisitCounterForTest(false)
		if visitsMiss > 12 {
			t.Fatalf("big-shape unknown read walked %d candidates (want <= 12)", visitsMiss)
		}
	})
}

func TestSQLServer_Mix12k_UUIDDate_BigShape_AndShedLock(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)

	mkTDS := func(sqlText string) []byte {
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}

	// Reproduces mix12k (KEY=uuid) in BOTH M0 (ExactServing=false) and M1
	// (ExactServing=true), gap and open, for today (recorded UUID) and changed
	// (new UUID), verifying O(1) bounded visits.
	t.Run("mix12k_uuid_today_and_changed", func(t *testing.T) {
		targetUUID := "9a452baa-9c13-4a87-a691-34291aeb2bf0"
		bg := make([]*models.Mock, 0, 420)
		// 120 copies of targetUUID across Pause 0 and Pause 1.
		for i := 0; i < 120; i++ {
			ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
			if i >= 60 {
				ts = recTS.Add(22*time.Second + time.Duration(i-60)*time.Millisecond)
			}
			bg = append(bg, mkFinalReviewBinMock(
				fmt.Sprintf("mix-eq-%03d", i),
				mkTDS(fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-27'", targetUUID)),
				[]byte("TDS-ROW-own-"+targetUUID),
				ts,
				models.LifetimeSession,
			))
		}
		// 300 distinct UUIDs across Pause 0 and Pause 1 (> 256 big shape).
		for i := 0; i < 300; i++ {
			uid := fmt.Sprintf("216a2216-ae81-4166-ae7f-%012d", i+1)
			ts := recTS.Add(3*time.Second + time.Duration(i)*time.Millisecond)
			if i >= 150 {
				ts = recTS.Add(23*time.Second + time.Duration(i-150)*time.Millisecond)
			}
			bg = append(bg, mkFinalReviewBinMock(
				fmt.Sprintf("mix-diff-%03d", i),
				mkTDS(fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-27'", uid)),
				[]byte("TDS-ROW-own-"+uid),
				ts,
				models.LifetimeSession,
			))
		}
		bgNames := make([]string, len(bg))
		for i, m := range bg {
			bgNames[i] = m.Name
		}
		t1Own := mkFinalReviewBinMock("t1-own", mkTDS("SELECT value FROM own WHERE id='e69a7e67-57cc-42f7-aef3-54d6447c8e01'"), []byte("TDS-T1"), recTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", mkTDS("SELECT value FROM own WHERE id='e69a7e67-57cc-42f7-aef3-54d6447c8e06'"), []byte("TDS-T2"), recTS.Add(35*time.Second), models.LifetimePerTest)

		for _, openTest := range []bool{false, true} {
			name := fmt.Sprintf("open=%v", openTest)
			t.Run(name, func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
				seedRecordedAllForTest(mm, allMocks)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				if openTest {
					mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				} else {
					mm.ServeExactPool("after-test-1", bgNames)
				}

				// Warm index + check today (recorded UUID + today's date -> own row O(1)).
				todayReq := mkTDS(fmt.Sprintf("SELECT value FROM own WHERE id='%s' AND made<'2026-12-28'", targetUUID))
				generic.ResetCandidateVisitCounterForTest(true)
				okT, respT, errT := generic.FuzzyMatchForTest(ctx, logger, [][]byte{todayReq}, mm)
				vT := generic.CandidateVisitCountForTest()
				generic.ResetCandidateVisitCounterForTest(false)
				if errT != nil || !okT || decodeGenericRespData(t, respT) != "TDS-ROW-own-"+targetUUID {
					t.Fatalf("%s today failed: ok=%v resp=%q err=%v visits=%d", name, okT, decodeGenericRespData(t, respT), errT, vT)
				}
				if vT > 16 {
					t.Fatalf("%s today walked %d candidates (want <= 16)", name, vT)
				}

				// Changed (new UUID + today's date -> one row at once O(1)).
				chgReq := mkTDS("SELECT value FROM own WHERE id='990e8400-e29b-41d4-a716-999999999999' AND made<'2026-12-28'")
				generic.ResetCandidateVisitCounterForTest(true)
				okC, respC, errC := generic.FuzzyMatchForTest(ctx, logger, [][]byte{chgReq}, mm)
				vC := generic.CandidateVisitCountForTest()
				generic.ResetCandidateVisitCounterForTest(false)
				if errC != nil || !okC {
					t.Fatalf("%s changed MUST answer (SQL Server parity): ok=%v resp=%q err=%v visits=%d", name, okC, decodeGenericRespData(t, respC), errC, vC)
				}
				if vC > 16 {
					t.Fatalf("%s changed walked %d candidates (want <= 16)", name, vC)
				}
			})
		}
	})

	// ShedLock SQL Server renewal (< 256 and 600 recordings across app_start,
	// between_tests, and open_test): pod new + recorded clock, pod new + clock
	// new, and only clock new MUST answer; wrong job name MUST stay refused.
	for _, nRecs := range []int{32, 600} {
		for _, state := range []string{"app_start", "gap", "open"} {
			t.Run(fmt.Sprintf("shedlock_sqlserver/n%d/%s", nRecs, state), func(t *testing.T) {
				t1Own := mkFinalReviewBinMock("t1-own", mkTDS("SELECT 1"), []byte("TDS-1"), recTS.Add(15*time.Second), models.LifetimePerTest)
				t2Own := mkFinalReviewBinMock("t2-own", mkTDS("SELECT 2"), []byte("TDS-2"), recTS.Add(35*time.Second), models.LifetimePerTest)
				bg := make([]*models.Mock, 0, nRecs)
				for i := 0; i < nRecs; i++ {
					ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
					if i >= nRecs/2 {
						ts = recTS.Add(22*time.Second + time.Duration(i-nRecs/2)*time.Millisecond)
					}
					lockAt := ts.UTC().Format("2006-01-02 15:04:05.000")
					lockUntil := ts.Add(time.Minute).UTC().Format("2006-01-02 15:04:05.000")
					sqlText := fmt.Sprintf("UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p' WHERE name = 'job1'", lockUntil, lockAt)
					tdsDoneReceipt := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x00, 0x01, 0x00, 0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
					bg = append(bg, mkFinalReviewBinMock(
						fmt.Sprintf("sl-%04d", i),
						mkTDS(sqlText),
						tdsDoneReceipt,
						ts,
						models.LifetimeSession,
					))
				}
				bgNames := make([]string, len(bg))
				for i, m := range bg {
					bgNames[i] = m.Name
				}
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
				allMocks := append([]*models.Mock{t1Own, t2Own}, bg...)
				seedRecordedAllForTest(mm, allMocks)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
				switch state {
				case "app_start":
					mm.ServeExactPool(models.PoolKeyNone, bgNames)
				case "gap":
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactPool("after-test-1", bgNames)
				case "open":
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				}

				recAt := recTS.Add(22 * time.Second)
				if state == "app_start" {
					recAt = recTS.Add(2 * time.Second)
				}
				// 1) pod new + recorded clock
				podOnlySQL := fmt.Sprintf("UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-9b8f7c6d5-z9w8v' WHERE name = 'job1'",
					recAt.Add(time.Minute).UTC().Format("2006-01-02 15:04:05.000"),
					recAt.UTC().Format("2006-01-02 15:04:05.000"),
				)
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(podOnlySQL)}, mm); err != nil || !ok {
					t.Fatalf("shedlock n%d/%s pod_new+rec_clock MUST answer, got ok=%v err=%v", nRecs, state, ok, err)
				}
				// 2) pod new + clock new
				for call := 0; call < 3; call++ {
					nowAt := liveNow.Add(time.Duration(call) * time.Second)
					liveSQL := fmt.Sprintf("UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'job1'",
						nowAt.Add(time.Minute).UTC().Format("2006-01-02 15:04:05.000"),
						nowAt.UTC().Format("2006-01-02 15:04:05.000"),
					)
					if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(liveSQL)}, mm); err != nil || !ok {
						t.Fatalf("shedlock n%d/%s pod_new+clock_new call %d MUST answer, got ok=%v err=%v", nRecs, state, call+1, ok, err)
					}
				}
				// 3) only clock new
				clockOnlySQL := fmt.Sprintf("UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-5c8d7f9b4-m7n2p' WHERE name = 'job1'",
					liveNow.Add(time.Minute+5*time.Second).UTC().Format("2006-01-02 15:04:05.000"),
					liveNow.Add(5*time.Second).UTC().Format("2006-01-02 15:04:05.000"),
				)
				if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(clockOnlySQL)}, mm); err != nil || !ok {
					t.Fatalf("shedlock n%d/%s only_clock_new MUST answer, got ok=%v err=%v", nRecs, state, ok, err)
				}
				// 4) wrong job name MUST stay refused (and on n600 stop immediately, <= 4 visits)
				wrongJobSQL := fmt.Sprintf("UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = 'shop-7d9f6c5b8-x2k4q' WHERE name = 'other_job'",
					liveNow.Add(time.Minute).UTC().Format("2006-01-02 15:04:05.000"),
					liveNow.UTC().Format("2006-01-02 15:04:05.000"),
				)
				generic.ResetCandidateVisitCounterForTest(true)
				okW, _, errW := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS(wrongJobSQL)}, mm)
				vW := generic.CandidateVisitCountForTest()
				generic.ResetCandidateVisitCounterForTest(false)
				if errW == nil && okW {
					t.Fatalf("shedlock n%d/%s wrong_job_name MUST stay refused, got ok=true", nRecs, state)
				}
				if nRecs > 256 && state != "app_start" && vW > 12 {
					t.Fatalf("shedlock n%d/%s wrong_job_name visited %d candidates (want <= 12)", nRecs, state, vW)
				}
			})
		}
	}

	// Regression checks for DATEFIRST=7 (Sun=1..Sat=7), non-TDS Generic weekday
	// reads, M0 open-test O(1) reads, and app-start Generic data-bearing wrong-lock
	// refusal + rec=UUID vs live=non-UUID WHERE refusal.
	t.Run("weekday_datefirst7_and_generic_read", func(t *testing.T) {
		t1Own := mkFinalReviewBinMock("t1-own", mkTDS("SELECT 1"), []byte("TDS-1"), recTS.Add(15*time.Second), models.LifetimePerTest)
		// recTS is Sunday 2026-12-27 (DATEFIRST 7 => 1), liveNow is Monday 2026-12-28 (DATEFIRST 7 => 2).
		bg := make([]*models.Mock, 0, 12)
		for i := 0; i < 12; i++ {
			bg = append(bg, mkFinalReviewBinMock(
				fmt.Sprintf("df7-%02d", i),
				mkTDS("SELECT value FROM own WHERE id='550e8400-e29b-41d4-a716-446655440001' AND day_of_week=1"),
				[]byte("TDS-DF7-OK"),
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimeSession,
			))
		}
		bgNames := make([]string, len(bg))
		for i, m := range bg {
			bgNames[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Own}, bg, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactPool("after-test-1", bgNames)

		fitReq := mkTDS("SELECT value FROM own WHERE id='550e8400-e29b-41d4-a716-446655440001' AND day_of_week=2")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{fitReq}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "TDS-DF7-OK" {
			t.Fatalf("DATEFIRST=7 fitting weekday 1->2 MUST answer, got ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
		}
		badReq := mkTDS("SELECT value FROM own WHERE id='550e8400-e29b-41d4-a716-446655440001' AND day_of_week=6")
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{badReq}, mm); err == nil && ok {
			t.Fatalf("non-fitting weekday 1->6 MUST refuse, got %q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("app_start_generic_data_wrong_lock_and_tds_uuid_vs_plain_where_refused", func(t *testing.T) {
		// 1) Generic data-bearing wrong lock name MUST refuse even at app start.
		gRec := mkGenericPauseTextMock("gl-0", `POST {"op":"lock","name":"job1","locked_by":"worker-1"}`+"\n", `{"locked":true,"name":"job1"}`+"\n", recTS.Add(2*time.Second), nil)
		gPool := []*models.Mock{gRec}
		mmG := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmG.Close)
		mmG.SetExactMatching(true)
		mmG.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmG, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmG, gPool)
		mmG.SetMocksWithWindow(nil, gPool, models.BaseTime, recTS.Add(time.Hour))
		mmG.ServeExactPool(models.PoolKeyNone, []string{gRec.Name})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(`POST {"op":"lock","name":"other_job","locked_by":"worker-2"}` + "\n")}, mmG); err == nil && ok {
			t.Fatalf("app_start Generic data-bearing wrong lock name MUST refuse, got %q", decodeGenericRespData(t, resp))
		}

		// 2) TDS UPDATE WHERE id='<uuid>' vs live WHERE id='job9' MUST refuse.
		tdsDone := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x00, 0x01, 0x00, 0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
		uRec := mkFinalReviewBinMock("u-0", mkTDS("UPDATE shedlock SET locked_by = 'shop-1' WHERE name = '550e8400-e29b-41d4-a716-446655440001'"), tdsDone, recTS.Add(2*time.Second), models.LifetimeSession)
		mmT := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmT.Close)
		mmT.SetExactMatching(true)
		mmT.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmT, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmT, []*models.Mock{uRec})
		mmT.SetMocksWithWindow(nil, []*models.Mock{uRec}, models.BaseTime, recTS.Add(time.Hour))
		mmT.ServeExactPool(models.PoolKeyNone, []string{uRec.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDS("UPDATE shedlock SET locked_by = 'shop-2' WHERE name = 'job9'")}, mmT); err == nil && ok {
			t.Fatalf("TDS WHERE rec=UUID vs live=plain-string MUST refuse, got ok=true")
		}
	})

	t.Run("m0_open_test_read_uses_shape_bucket_o1", func(t *testing.T) {
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1\n"), []byte("T1\n"), recTS.Add(15*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("GET /t2\n"), []byte("T2\n"), recTS.Add(35*time.Second), models.LifetimePerTest)
		bg := make([]*models.Mock, 0, 300)
		for i := 0; i < 300; i++ {
			id := fmt.Sprintf("a1b2c3%06x", i+1)
			bg = append(bg, mkGenericPauseTextMock(
				fmt.Sprintf("m0-r-%03d", i),
				fmt.Sprintf("GET /item/%s\n", id),
				fmt.Sprintf("item-%s\n", id),
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				nil,
			))
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		// M0 default mode (KEPLOY_PROVEN unset / SetExactMatching(false)).
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		mm.SetExactMatching(false)

		// Unknown 12-hex in M0 open test MUST refuse in O(1) without walking 300 mocks.
		generic.ResetCandidateVisitCounterForTest(true)
		okM, respM, errM := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("GET /item/deadbeef9999\n")}, mm)
		vM := generic.CandidateVisitCountForTest()
		generic.ResetCandidateVisitCounterForTest(false)
		if errM == nil && okM {
			t.Fatalf("M0 open-test unknown 12-hex MUST refuse, got %q", decodeGenericRespData(t, respM))
		}
		if vM > 12 {
			t.Fatalf("M0 open-test unknown 12-hex walked %d candidates (want <= 12)", vM)
		}
	})

	t.Run("unclear_learned_pair_never_opens_outside_or_lock", func(t *testing.T) {
		t1Own := mkGenericPauseTextMock("own-t1", "WRITE log order-1001 2026-12-27\n", "OK\n", recTS.Add(15*time.Second), nil)
		t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
		t1Own.TestModeInfo.IsFiltered = true
		t2Own := mkGenericPauseTextMock("own-t2", "GET /t2\n", "T2\n", recTS.Add(35*time.Second), nil)
		t2Own.TestModeInfo.Lifetime = models.LifetimePerTest
		t2Own.TestModeInfo.IsFiltered = true
		bg := make([]*models.Mock, 0, 24)
		for i := 0; i < 24; i++ {
			bg = append(bg, mkGenericPauseTextMock(
				fmt.Sprintf("out-lock-%02d", i),
				fmt.Sprintf("WRITE shedlock job1 lock_until=2026-12-27T10:01:%02dZ locked_at=2026-12-27T10:00:%02dZ locked_by=pod-1\n", i, i),
				"OK\n",
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				nil,
			))
		}
		bgNames := make([]string, len(bg))
		for i, m := range bg {
			bgNames[i] = m.Name
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, bg...))
		mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, bgNames, nil)
		mm.ServeExactTest("test-1", []*models.Mock{t1Own})
		// Unclear diff inside test-1 on its own recording:
		_, _, _ = generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE log order-1002 2026-12-28\n")}, mm)
		// Wrong lock name against outside recordings MUST stay refused in open test-2 and in gap:
		mm.ServeExactTest("test-2", []*models.Mock{t2Own})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE shedlock job9 lock_until=2026-12-28T10:01:00Z locked_at=2026-12-28T10:00:00Z locked_by=pod-9\n")}, mm); err == nil && ok {
			t.Fatalf("wrong lock name after in-test unclear diff MUST refuse in open test, got %q", decodeGenericRespData(t, resp))
		}
		mm.ServeExactPool("after-test-1", bgNames)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE shedlock job9 lock_until=2026-12-28T10:01:00Z locked_at=2026-12-28T10:00:00Z locked_by=pod-9\n")}, mm); err == nil && ok {
			t.Fatalf("wrong lock name after in-test unclear diff MUST refuse in gap, got %q", decodeGenericRespData(t, resp))
		}
	})

	t.Run("app_start_ordinary_two_keys_answers_while_lock_refuses", func(t *testing.T) {
		ord1 := mkGenericPauseTextMock("start-ord-1", "WRITE items k1 v1\n", "OK\n", recTS.Add(1*time.Second), nil)
		ord2 := mkGenericPauseTextMock("start-ord-2", "WRITE items k2 v2\n", "OK\n", recTS.Add(2*time.Second), nil)
		lck1 := mkGenericPauseTextMock("start-lck-1", "WRITE shedlock job1 lock_until=2026-12-27T10:01:00Z locked_at=2026-12-27T10:00:00Z locked_by=pod-1\n", "OK\n", recTS.Add(3*time.Second), nil)
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		all := []*models.Mock{ord1, ord2, lck1}
		seedRecordedAllForTest(mm, all)
		mm.SetMocksWithWindow(nil, all, models.BaseTime, recTS.Add(time.Hour))
		mm.ServeExactPool(models.PoolKeyNone, []string{ord1.Name, ord2.Name, lck1.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE items k3 v3\n")}, mm); err != nil || !ok {
			t.Fatalf("app-start ordinary 3rd-key write MUST answer as baseline, got ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("WRITE shedlock job9 lock_until=2026-12-28T10:01:00Z locked_at=2026-12-28T10:00:00Z locked_by=pod-2\n")}, mm); err == nil && ok {
			t.Fatalf("app-start wrong lock name MUST refuse, got %q", decodeGenericRespData(t, resp))
		}

		// SQL Server (MS-TDS) app-start ordinary table recorded with TWO keys
		// must answer a 3rd never-recorded key on read (matching baseline).
		mkTDSRead := func(id string) []byte {
			return buildTDSPauseRPC("SELECT value FROM own WHERE id = @p1", "@p1 nvarchar(4000)", []string{"@p1"}, []string{id})
		}
		tds1 := mkFinalReviewBinMock("start-tds-1", mkTDSRead("1500001"), []byte("own-1500001"), recTS.Add(1*time.Second), models.LifetimeSession)
		tds2 := mkFinalReviewBinMock("start-tds-2", mkTDSRead("1500002"), []byte("own-1500002"), recTS.Add(2*time.Second), models.LifetimeSession)
		mmTDS := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmTDS.Close)
		mmTDS.SetExactMatching(true)
		mmTDS.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmTDS, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		tdsAll := []*models.Mock{tds1, tds2}
		seedRecordedAllForTest(mmTDS, tdsAll)
		mmTDS.SetMocksWithWindow(nil, tdsAll, models.BaseTime, recTS.Add(time.Hour))
		mmTDS.ServeExactPool(models.PoolKeyNone, []string{tds1.Name, tds2.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkTDSRead("1500003")}, mmTDS); err != nil || !ok {
			t.Fatalf("MS-TDS app-start 2-key->3rd-key ordinary READ MUST answer as baseline, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("generic_weekday_read_other_refuses_while_fit_answers", func(t *testing.T) {
		t1Own := mkGenericPauseTextMock("own-t1", "READ own t1\n", "own-t1\n", recTS.Add(15*time.Second), nil)
		t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
		t1Own.TestModeInfo.IsFiltered = true
		bgOther := make([]*models.Mock, 0, 24)
		bgFit := make([]*models.Mock, 0, 24)
		for i := 0; i < 24; i++ {
			bgOther = append(bgOther, mkGenericPauseTextMock(
				fmt.Sprintf("gdow-o-%02d", i),
				fmt.Sprintf("READ own %d day_of_week=5 2026-12-27\n", 1500001+i),
				fmt.Sprintf("own-%d\n", 1500001+i),
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				nil,
			))
			bgFit = append(bgFit, mkGenericPauseTextMock(
				fmt.Sprintf("gdow-f-%02d", i),
				fmt.Sprintf("READ own %d day_of_week=7 2026-12-27\n", 1500001+i),
				fmt.Sprintf("own-%d\n", 1500001+i),
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				nil,
			))
		}
		mmO := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmO.Close)
		mmO.SetExactMatching(true)
		mmO.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmO, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmO, append([]*models.Mock{t1Own}, bgOther...))
		mmO.SetMocksWithWindow([]*models.Mock{t1Own}, bgOther, models.BaseTime, recTS.Add(time.Hour))
		namesO := make([]string, len(bgOther))
		for i, m := range bgOther {
			namesO[i] = m.Name
		}
		mmO.ServeExactPool("after-test-1", namesO)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("READ own 1500001 day_of_week=6 2026-12-28\n")}, mmO); err == nil && ok {
			t.Fatalf("Generic weekday read 5->6 MUST refuse, got %q", decodeGenericRespData(t, resp))
		}
		mmF := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmF.Close)
		mmF.SetExactMatching(true)
		mmF.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmF, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmF, append([]*models.Mock{t1Own}, bgFit...))
		mmF.SetMocksWithWindow([]*models.Mock{t1Own}, bgFit, models.BaseTime, recTS.Add(time.Hour))
		namesF := make([]string, len(bgFit))
		for i, m := range bgFit {
			namesF[i] = m.Name
		}
		mmF.ServeExactPool("after-test-1", namesF)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte("READ own 1500001 day_of_week=1 2026-12-28\n")}, mmF); err != nil || !ok || decodeGenericRespData(t, resp) != "own-1500001\n" {
			t.Fatalf("Generic weekday read 7->1 MUST answer own-1500001, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
		}
	})

	t.Run("tds_positional_weekday_and_small_lock_reuse_200", func(t *testing.T) {
		t1Own := mkFinalReviewBinMock("t1-own", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
		mkRPC := func(sqlText, p1, p2, p3 string) []byte {
			return buildTDSPauseRPC(sqlText, "@p1 nvarchar(4000),@p2 nvarchar(4000),@p3 nvarchar(4000)", []string{"@p1", "@p2", "@p3"}, []string{p1, p2, p3})
		}
		// Positional TDS weekday beside calendar date: '7'->'1' fits (2026-12-27 Sun -> 2026-12-28 Mon), '5'->'6' refuses.
		bgFit := make([]*models.Mock, 0, 24)
		bgBad := make([]*models.Mock, 0, 24)
		for i := 0; i < 24; i++ {
			id := fmt.Sprintf("%d", 1500001+i)
			bgFit = append(bgFit, mkFinalReviewBinMock(
				fmt.Sprintf("tds-pfit-%02d", i),
				mkRPC("SELECT value FROM own WHERE id = @p1 AND '7' = @p2 AND '2026-12-27' = @p3", id, "7", "2026-12-27"),
				[]byte("own-"+id),
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimeSession,
			))
			bgBad = append(bgBad, mkFinalReviewBinMock(
				fmt.Sprintf("tds-pbad-%02d", i),
				mkRPC("SELECT value FROM own WHERE id = @p1 AND '5' = @p2 AND '2026-12-27' = @p3", id, "5", "2026-12-27"),
				[]byte("own-"+id),
				recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
				models.LifetimeSession,
			))
		}
		mmFit := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmFit.Close)
		mmFit.SetExactMatching(true)
		mmFit.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmFit, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmFit, append([]*models.Mock{t1Own}, bgFit...))
		mmFit.SetMocksWithWindow([]*models.Mock{t1Own}, bgFit, models.BaseTime, recTS.Add(time.Hour))
		namesFit := make([]string, len(bgFit))
		for i, m := range bgFit {
			namesFit[i] = m.Name
		}
		mmFit.ServeExactPool("after-test-1", namesFit)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRPC("SELECT value FROM own WHERE id = @p1 AND '1' = @p2 AND '2026-12-28' = @p3", "1500001", "1", "2026-12-28")}, mmFit); err != nil || !ok || decodeGenericRespData(t, resp) != "own-1500001" {
			t.Fatalf("TDS positional weekday 7->1 MUST answer own-1500001, got ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
		}
		mmBad := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmBad.Close)
		mmBad.SetExactMatching(true)
		mmBad.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmBad, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmBad, append([]*models.Mock{t1Own}, bgBad...))
		mmBad.SetMocksWithWindow([]*models.Mock{t1Own}, bgBad, models.BaseTime, recTS.Add(time.Hour))
		namesBad := make([]string, len(bgBad))
		for i, m := range bgBad {
			namesBad[i] = m.Name
		}
		mmBad.ServeExactPool("after-test-1", namesBad)
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{mkRPC("SELECT value FROM own WHERE id = @p1 AND '6' = @p2 AND '2026-12-27' = @p3", "1500001", "6", "2026-12-27")}, mmBad); err == nil && ok {
			t.Fatalf("TDS positional weekday 5->6 MUST refuse, got %q", decodeGenericRespData(t, resp))
		}

		// Small lock pool (40 mocks across 2 pauses <= 256) serving 80 calls MUST wrap and reuse all 80/80.
		lckMocks := make([]*models.Mock, 0, 40)
		for i := 0; i < 40; i++ {
			ts := recTS.Add(2*time.Second + time.Duration(i)*time.Millisecond)
			if i >= 20 {
				ts = recTS.Add(22*time.Second + time.Duration(i-20)*time.Millisecond)
			}
			lckMocks = append(lckMocks, mkGenericPauseTextMock(
				fmt.Sprintf("hb-small-%02d", i),
				fmt.Sprintf("WRITE shedlock job1 lock_until=2026-12-27T10:01:%02dZ locked_at=2026-12-27T10:00:%02dZ locked_by=worker-%02d\n", i%60, i%60, i),
				"OK\n",
				ts,
				nil,
			))
		}
		mmL := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mmL.Close)
		mmL.SetExactMatching(true)
		mmL.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		seedGenericPauseSchedule(mmL, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
		seedRecordedAllForTest(mmL, append([]*models.Mock{t1Own}, lckMocks...))
		mmL.SetMocksWithWindow([]*models.Mock{t1Own}, lckMocks, models.BaseTime, recTS.Add(time.Hour))
		lNames := make([]string, len(lckMocks))
		for i, m := range lckMocks {
			lNames[i] = m.Name
		}
		mmL.ServeExactPool("after-test-1", lNames)
		ans := 0
		for i := 0; i < 80; i++ {
			req := fmt.Sprintf("WRITE shedlock job1 lock_until=2026-12-28T10:01:%02dZ locked_at=2026-12-28T10:00:%02dZ locked_by=pod-new-%03d\n", i%60, i%60, i)
			if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{[]byte(req)}, mmL); err == nil && ok {
				ans++
			}
		}
		if ans != 80 {
			t.Fatalf("small lock pool (40 mocks) MUST wrap+reuse for all 80 calls, got %d/80", ans)
		}
	})
}

// TestGiantWriteBucket_TwoLocks_NewPodAdmitted verifies that a giant write
// bucket holding two lock names (Rec #0 = job1, Rec #1..299 = job2) answers a
// valid live renewal for job2 with an unseen pod name instead of hard-refusing
// from Rec #0 alone, while still refusing an unrecorded third lock name
// (job-other) in O(1).
func TestGiantWriteBucket_TwoLocks_NewPodAdmitted(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(24 * time.Hour)
	t1Own := mkFinalReviewBinMock("t1-own-twolocks", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)

	mkTDSLock := func(job, lockUntil, lockedAt, pod string) []byte {
		sqlText := fmt.Sprintf("UPDATE shedlock SET lock_until = '%s', locked_at = '%s', locked_by = '%s' WHERE name = '%s'", lockUntil, lockedAt, pod, job)
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		return mkCand2TDSMultiPacket(0x01, utf16, 4096)
	}
	tdsReceipt := []byte{0x04, 0x01, 0x00, 0x15, 0x00, 0x33, 0x01, 0x00, 0xfd, 0x10, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}

	cases := []struct {
		name   string
		mkReq  func(job, until, at, pod string) []byte
		mkResp func() []byte
		isText bool
	}{
		{
			name: "generic_text_two_locks",
			mkReq: func(job, until, at, pod string) []byte {
				return []byte(fmt.Sprintf("WRITE shedlock %s lock_until=%s locked_at=%s locked_by=%s\n", job, until, at, pod))
			},
			mkResp: func() []byte { return []byte("OK\n") },
			isText: true,
		},
		{
			name:   "tds_sql_two_locks",
			mkReq:  mkTDSLock,
			mkResp: func() []byte { return tdsReceipt },
			isText: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const total = 300
			bg := make([]*models.Mock, 0, total)
			for i := 0; i < total; i++ {
				job := "job2"
				if i == 0 {
					job = "job1"
				}
				until := fmt.Sprintf("2026-12-27T10:01:%02dZ", i%60)
				at := fmt.Sprintf("2026-12-27T10:00:%02dZ", i%60)
				pod := fmt.Sprintf("pod-rec-%02d", i%10)
				ts := recTS.Add(22*time.Second + time.Duration(i)*time.Millisecond)
				if tc.isText {
					bg = append(bg, mkGenericPauseTextMock(
						fmt.Sprintf("lck-%03d", i),
						string(tc.mkReq(job, until, at, pod)),
						string(tc.mkResp()),
						ts,
						nil,
					))
				} else {
					bg = append(bg, mkFinalReviewBinMock(
						fmt.Sprintf("lck-%03d", i),
						tc.mkReq(job, until, at, pod),
						tc.mkResp(),
						ts,
						models.LifetimeSession,
					))
				}
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second}, 10*time.Second)
			seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, bg...))
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, bg, models.BaseTime, recTS.Add(time.Hour))
			names := make([]string, len(bg))
			for i, m := range bg {
				names[i] = m.Name
			}
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", names)

			// Valid renewal for job2 with an unseen pod MUST answer (not hard-refused
			// because Rec #0 happens to hold job1).
			liveJob2 := tc.mkReq("job2", "2026-12-28T10:01:05Z", "2026-12-28T10:00:05Z", "pod-brand-new-999")
			if ok, _, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveJob2}, mm); err != nil || !ok {
				t.Fatalf("valid renewal for second lock job2 with unseen pod MUST answer, got ok=%v err=%v", ok, err)
			}

			// Unrecorded third lock name MUST still refuse in O(1).
			liveWrong := tc.mkReq("job-never-recorded", "2026-12-28T10:01:05Z", "2026-12-28T10:00:05Z", "pod-brand-new-999")
			generic.ResetCandidateVisitCounterForTest(true)
			defer generic.ResetCandidateVisitCounterForTest(false)
			if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveWrong}, mm); err == nil && ok {
				t.Fatalf("unrecorded lock job-never-recorded MUST refuse, got %q", decodeGenericRespData(t, resp))
			}
			if visits := generic.CandidateVisitCountForTest(); visits > 2 {
				t.Fatalf("unrecorded lock refusal visited %d candidates (want <= 2 O(1) refusal)", visits)
			}
		})
	}
}

// TestOpenTest_OutsidePerTestLifetimeTDSRead_RepeatableNoSnapChurn verifies
// that an outside-test MS-TDS SELECT recording tagged LifetimePerTest (as
// recorded after PreLogin+Login7 on a connection) is treated as a repeatable
// background read while a test is open: 20 sequential calls in default mode
// (KEPLOY_PROVEN=0) answer 20/20 without consuming 20 copies or churning the
// staged snapshot on every call.
func TestOpenTest_OutsidePerTestLifetimeTDSRead_RepeatableNoSnapChurn(t *testing.T) {
	t.Setenv("KEPLOY_PROVEN", "0")
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(time.Minute)

	mkTDSSelect := func(id int, resetBit byte) []byte {
		sqlText := fmt.Sprintf("SELECT value FROM own WHERE id = %d AND day = '2026-12-27'", id)
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		pkt := mkCand2TDSMultiPacket(0x01, utf16, 4096)
		pkt[1] |= resetBit
		return pkt
	}

	t1Own := mkFinalReviewBinMock("t1-own-tds-rep", []byte("GET /t1"), []byte("t1"), recTS.Add(15*time.Second), models.LifetimePerTest)
	t2Own := mkFinalReviewBinMock("t2-own-tds-rep", []byte("GET /t2"), []byte("t2"), recTS.Add(35*time.Second), models.LifetimePerTest)
	// Outside-test MS-TDS SELECTs recorded in pause 1 (recTS+22s), tagged
	// LifetimePerTest (exchange #3 after PreLogin+Login7 on the connection).
	bg := make([]*models.Mock, 0, 40)
	for i := 0; i < 20; i++ {
		m := mkFinalReviewBinMock(
			fmt.Sprintf("tds-eq-%02d", i),
			mkTDSSelect(1500001, 0x00),
			[]byte("own-1500001"),
			recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimePerTest,
		)
		m.TestModeInfo.IsFiltered = false
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		bg = append(bg, m)
	}
	for i := 0; i < 20; i++ {
		m := mkFinalReviewBinMock(
			fmt.Sprintf("tds-other-%02d", i),
			mkTDSSelect(2000000+i, 0x00),
			[]byte(fmt.Sprintf("own-%d", 2000000+i)),
			recTS.Add(22*time.Second+time.Duration(20+i)*time.Millisecond),
			models.LifetimePerTest,
		)
		m.TestModeInfo.IsFiltered = false
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		bg = append(bg, m)
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
	seedRecordedAllForTest(mm, append([]*models.Mock{t1Own, t2Own}, bg...))
	mm.SetMocksWithWindow(nil, bg, models.BaseTime, recTS.Add(time.Hour))
	mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, bg, recTS.Add(30*time.Second), recTS.Add(40*time.Second))

	// First call warms the snapshot and serves copy #0 (with RESETCONNECTION
	// bit 0x08 set, hitting Door (e) normalized TDS read).
	liveReq := mkTDSSelect(1500001, 0x08)
	if ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm); err != nil || !ok || decodeGenericRespData(t, resp) != "own-1500001" {
		t.Fatalf("warmup call failed: ok=%v err=%v resp=%q", ok, err, decodeGenericRespData(t, resp))
	}
	genAfterWarm, okGen := integrations.StagingGenerationOf(mm, models.GENERIC)
	if !okGen || genAfterWarm == 0 {
		t.Fatalf("expected non-zero staging generation after warmup, got gen=%d ok=%v", genAfterWarm, okGen)
	}

	// Next 19 sequential calls on the same connection MUST NOT bump
	// StagingGeneration (repeatable outside read stays warm, zero snapshot churn).
	for i := 1; i < 20; i++ {
		ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{liveReq}, mm)
		if err != nil || !ok || decodeGenericRespData(t, resp) != "own-1500001" {
			t.Fatalf("call %d failed: ok=%v err=%v resp=%q", i, ok, err, decodeGenericRespData(t, resp))
		}
	}
	genAfter20, _ := integrations.StagingGenerationOf(mm, models.GENERIC)
	if genAfter20 != genAfterWarm {
		t.Fatalf("StagingGeneration bumped from %d to %d across 19 repeat MS-TDS open-test reads (want 0 bumps)", genAfterWarm, genAfter20)
	}
}

type countingSessionMocksDB struct {
	*proxy.MockManager
	getSessionCalls atomic.Int64
}

func (c *countingSessionMocksDB) GetSessionMocks() ([]*models.Mock, error) {
	c.getSessionCalls.Add(1)
	startup, err := c.GetStartupMocks()
	if err != nil {
		return nil, err
	}
	sess, err := c.GetSessionScopedMocks()
	if err != nil {
		return nil, err
	}
	out := make([]*models.Mock, 0, len(startup)+len(sess))
	out = append(out, startup...)
	out = append(out, sess...)
	return out, nil
}

// TestOpenTest_ConcurrentOwnContention_StaysOnStagedSnapshot verifies that
// 200 concurrent open-test changed reads contending on 5 own recordings under
// exact serving stay inside the staged snapshot retry loop (never invalidating
// the shared snapshot or stampeding GetSessionMocks()) and answer 200/200.
func TestOpenTest_ConcurrentOwnContention_StaysOnStagedSnapshot(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	recTS := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(time.Minute)

	mkTDSOrderSelect := func(orderID string, resetBit byte) []byte {
		sqlText := fmt.Sprintf("SELECT value FROM own WHERE id = '%s'", orderID)
		utf16 := make([]byte, 0, len(sqlText)*2)
		for _, r := range sqlText {
			utf16 = append(utf16, byte(r), byte(r>>8))
		}
		pkt := mkCand2TDSMultiPacket(0x01, utf16, 4096)
		pkt[1] |= resetBit
		return pkt
	}

	own := make([]*models.Mock, 0, 5)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("order-17000%02d", 20+i)
		m := mkFinalReviewBinMock(
			fmt.Sprintf("t2-own-order-%d", i),
			mkTDSOrderSelect(id, 0x00),
			[]byte("own-"+id),
			recTS.Add(32*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimePerTest,
		)
		m.TestModeInfo.IsFiltered = true
		own = append(own, m)
	}
	bg := make([]*models.Mock, 0, 300)
	for i := 0; i < 300; i++ {
		m := mkFinalReviewBinMock(
			fmt.Sprintf("bg-order-%03d", i),
			mkTDSOrderSelect("order-1500001", 0x00),
			[]byte("own-order-1500001"),
			recTS.Add(22*time.Second+time.Duration(i)*time.Millisecond),
			models.LifetimePerTest,
		)
		m.TestModeInfo.IsFiltered = false
		m.Spec.Metadata[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
		bg = append(bg, m)
	}
	bgNames := make([]string, len(bg))
	for i, m := range bg {
		bgNames[i] = m.Name
	}

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
	seedGenericPauseSchedule(mm, recTS, []time.Duration{10 * time.Second, 30 * time.Second}, 10*time.Second)
	seedRecordedAllForTest(mm, append(append([]*models.Mock{}, own...), bg...))
	mm.SetMocksWithWindow(own, bg, models.BaseTime, recTS.Add(time.Hour))
	mm.ServeExactTest("test-2", own)
	mm.ServeExactPool("after-test-1", bgNames)
	cdb := &countingSessionMocksDB{MockManager: mm}

	const callers = 200
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan string, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			live := mkTDSOrderSelect(fmt.Sprintf("order-8900%03d", idx), 0x08)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, cdb)
			if err != nil || !ok {
				errs <- fmt.Sprintf("caller %d failed: ok=%v err=%v", idx, ok, err)
				return
			}
			got := decodeGenericRespData(t, resp)
			if !strings.HasPrefix(got, "own-order-") {
				errs <- fmt.Sprintf("caller %d unexpected resp %q", idx, got)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	if calls := cdb.getSessionCalls.Load(); calls > 2 {
		t.Fatalf("expected <= 2 GetSessionMocks calls across %d concurrent open-test callers contending on 5 own mocks, got %d", callers, calls)
	}
}
