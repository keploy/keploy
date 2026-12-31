package generic_test

import (
	"context"
	"fmt"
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

func buildSQLSMaskedOrderInsertRPC(reqID, email, line1, line2, day string) []byte {
	body := fmt.Sprintf(
		`{"request_id":%q,"email":%q,"lines":[{"warehouse":"eu","line_id":%q},{"warehouse":"us","line_id":%q}]}`,
		reqID, email, line1, line2,
	)
	return buildTDSPauseRPC(
		fmt.Sprintf("INSERT INTO orders(body) OUTPUT INSERTED.no SELECT @p1 WHERE '%s' = @p2", day),
		"@p1 nvarchar(4000),@p2 nvarchar(16)",
		[]string{"@p1", "@p2"},
		[]string{body, day},
	)
}

func buildGenericMaskedOrderInsert(reqID, email, line1, line2, day string) []byte {
	return []byte(fmt.Sprintf(
		"WRITE log {\"day\":%q,\"request_id\":%q,\"email\":%q,\"lines\":[{\"warehouse\":\"eu\",\"line_id\":%q},{\"warehouse\":\"us\",\"line_id\":%q}]}\n",
		day, reqID, email, line1, line2,
	))
}

func mkMaskedOrderMock(name string, req, resp []byte, ts time.Time, email string, lifetime models.Lifetime) *models.Mock {
	m := mkFinalReviewBinMock(name, req, resp, ts, lifetime)
	m.Noise = []string{"^" + email + "$"}
	if m.Spec.Metadata == nil {
		m.Spec.Metadata = map[string]string{}
	}
	m.Spec.Metadata[models.PIIFieldsMetadataKey] = "email: generic.p1.email"
	m.Spec.Metadata["keployPII"] = "v1:test-masked"
	return m
}

func TestUnfinishedSearchAndForeignOrderListWriteRefusal(t *testing.T) {
	recTS := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	liveNow := recTS.Add(10 * time.Minute)
	day := "2026-12-30"
	logger := zap.NewNop()

	t.Run("SQLServer_NeverRecordedOutputInsertedListWrite_NeverReturnsForeignOrderNo", func(t *testing.T) {
		const nRecs = 300
		pool := make([]*models.Mock, 0, nRecs)
		names := make([]string, 0, nRecs)
		for i := 1; i <= nRecs; i++ {
			pauseOff := time.Duration(15)*time.Second + time.Duration(i)*time.Millisecond
			if i > nRecs/2 {
				pauseOff = time.Duration(35)*time.Second + time.Duration(i)*time.Millisecond
			}
			email := fmt.Sprintf("mask-%04d@shop-mail.com", i)
			req := buildSQLSMaskedOrderInsertRPC(
				sqlsMakeUUID("60000001", i),
				email,
				sqlsMakeUUID("20000001", i),
				sqlsMakeUUID("20000002", i),
				day,
			)
			resp := mkSQLSRowU32Resp(uint16(i), uint32(2000000+i))
			m := mkMaskedOrderMock(fmt.Sprintf("sqls-ord-%04d", i), req, resp, recTS.Add(pauseOff), email, models.LifetimeSession)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		t1Own := mkFinalReviewBinMock("t1-own", []byte("SQLS-T1"), []byte("OK"), recTS.Add(5*time.Second), models.LifetimePerTest)
		t2Own := mkFinalReviewBinMock("t2-own", []byte("SQLS-T2"), []byte("OK"), recTS.Add(25*time.Second), models.LifetimePerTest)
		allRec := append([]*models.Mock{t1Own, t2Own}, pool...)

		for _, openTest := range []bool{false, true} {
			mode := "gap"
			if openTest {
				mode = "open"
			}
			t.Run(mode, func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				seedRecordedAllForTest(mm, allRec)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)
				if openTest {
					mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				} else {
					mm.ServeExactTest("test-2", []*models.Mock{t2Own})
					mm.ServeExactPool("after-test-2", names)
				}

				live := buildSQLSMaskedOrderInsertRPC(
					sqlsMakeUUID("99000001", 1),
					"brand-new-customer@shop-mail.com",
					sqlsMakeUUID("99000002", 1),
					sqlsMakeUUID("99000003", 1),
					day,
				)
				ok, resp, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if ok && len(resp) > 0 {
					t.Fatalf("SQL Server %s: never-recorded INSERT OUTPUT INSERTED.no answered with foreign customer's order response (len=%d)", mode, len(resp))
				}
			})
		}
	})

	t.Run("LimitHit_NeverServesPartialOrFallsThroughToRuleA", func(t *testing.T) {
		for _, proto := range []string{"sqlserver", "generic"} {
			proto := proto
			t.Run(proto, func(t *testing.T) {
				prevSB := generic.SetShapeBucketBypassForTest(true)
				t.Cleanup(func() { generic.SetShapeBucketBypassForTest(prevSB) })
				restoreLim := generic.SetGenericDynamicTotalNodesLimitForTest(5)
				t.Cleanup(restoreLim)

				const nRecs = 40
				pool := make([]*models.Mock, 0, nRecs)
				names := make([]string, 0, nRecs)
				for i := 1; i <= nRecs; i++ {
					email := fmt.Sprintf("lim-%04d@shop-mail.com", i)
					var req, resp []byte
					if proto == "sqlserver" {
						req = buildSQLSMaskedOrderInsertRPC(
							sqlsMakeUUID("61000001", i), email,
							sqlsMakeUUID("21000001", i), sqlsMakeUUID("21000002", i), day,
						)
						resp = mkSQLSRowU32Resp(uint16(i), uint32(2100000+i))
					} else {
						req = buildGenericMaskedOrderInsert(
							sqlsMakeUUID("61000001", i), email,
							sqlsMakeUUID("21000001", i), sqlsMakeUUID("21000002", i), day,
						)
						resp = []byte(fmt.Sprintf("OK order=%d\n", 2100000+i))
					}
					m := mkMaskedOrderMock(fmt.Sprintf("lim-%s-%04d", proto, i), req, resp, recTS.Add(15*time.Second+time.Duration(i)*time.Millisecond), email, models.LifetimeSession)
					pool = append(pool, m)
					names = append(names, m.Name)
				}
				t1Own := mkFinalReviewBinMock("lim-t1", []byte("LIM-T1"), []byte("OK"), recTS.Add(5*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)

				var live []byte
				if proto == "sqlserver" {
					live = buildSQLSMaskedOrderInsertRPC(
						sqlsMakeUUID("99100001", 1), "stranger@shop-mail.com",
						sqlsMakeUUID("99100002", 1), sqlsMakeUUID("99100003", 1), day,
					)
				} else {
					live = buildGenericMaskedOrderInsert(
						sqlsMakeUUID("99100001", 1), "stranger@shop-mail.com",
						sqlsMakeUUID("99100002", 1), sqlsMakeUUID("99100003", 1), day,
					)
				}
				ok, resp, _ := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
				if ok && len(resp) > 0 {
					t.Fatalf("%s limitHit: unfinished search answered/fell through to Rule A (resp len=%d)", proto, len(resp))
				}
			})
		}
	})

	t.Run("MidSearchDeadline_NeverAnswersOrConfirms", func(t *testing.T) {
		for _, proto := range []string{"sqlserver", "generic"} {
			proto := proto
			t.Run(proto, func(t *testing.T) {
				// At app start (before test-1) with empty staged pool, Rule A
				// streams RangeRecordedSetForAppStart. Mock #1 matches with
				// high similarity; mock #5 trips a mid-search deadline/cancel.
				// An unfinished search is "not loaded" and MUST answer nothing
				// (RED on unmodified base, where outsideRuleAStreamRecordedSetFallback
				// returned partial bestUnfMock on ctx cancel / range error).
				const nRecs = 12
				allRec := make([]*models.Mock, 0, nRecs)
				for i := 1; i <= nRecs; i++ {
					var req, resp []byte
					if proto == "sqlserver" {
						req = buildTDSPauseRPC(
							fmt.Sprintf("SELECT body FROM orders WHERE tag = @p1 AND '%s' = @p2", day),
							"@p1 nvarchar(64),@p2 nvarchar(16)",
							[]string{"@p1", "@p2"},
							[]string{fmt.Sprintf("item-%04d", i), day},
						)
						resp = mkSQLSRowU32Resp(uint16(i), uint32(2200000+i))
					} else {
						req = []byte(fmt.Sprintf("FETCH order day=%s tag=item-%04d\n", day, i))
						resp = []byte(fmt.Sprintf("ROW order=%d\n", 2200000+i))
					}
					m := mkFinalReviewBinMock(fmt.Sprintf("dl-%s-%04d", proto, i), req, resp, recTS.Add(time.Duration(i)*time.Millisecond), models.LifetimeSession)
					allRec = append(allRec, m)
				}
				t1Own := mkFinalReviewBinMock("dl-t1", []byte("DL-T1"), []byte("OK"), recTS.Add(5*time.Second), models.LifetimePerTest)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var visited atomic.Int64

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second}, 5*time.Second)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range allRec {
						if visited.Add(1) == 5 {
							cancel()
							return context.DeadlineExceeded
						}
						mc := m
						if !visit(mc.Name, func() (*models.Mock, error) { return mc.DeepCopy(), nil }) {
							break
						}
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{t1Own}, nil, models.BaseTime, recTS.Add(time.Hour))

				var live []byte
				if proto == "sqlserver" {
					live = buildTDSPauseRPC(
						fmt.Sprintf("SELECT body FROM orders WHERE tag = @p1 AND '%s' = @p2", day),
						"@p1 nvarchar(64),@p2 nvarchar(16)",
						[]string{"@p1", "@p2"},
						[]string{"item-0001", day},
					)
				} else {
					live = []byte(fmt.Sprintf("FETCH order day=%s tag=item-0001\n", day))
				}
				ok, resp, _ := generic.FuzzyMatchForTest(ctx, logger, [][]byte{live}, mm)
				if ok && len(resp) > 0 {
					t.Fatalf("%s mid-search deadline: aborted search answered/confirmed a recording (resp len=%d)", proto, len(resp))
				}
			})
		}
	})

	t.Run("BatchedFallback_NonFittingBigPool_NeverCollapsesAllShapeToOne", func(t *testing.T) {
		for _, proto := range []string{"sqlserver", "generic"} {
			proto := proto
			t.Run(proto, func(t *testing.T) {
				prevSB := generic.SetShapeBucketBypassForTest(true)
				t.Cleanup(func() { generic.SetShapeBucketBypassForTest(prevSB) })

				const nRecs = 300
				pool := make([]*models.Mock, 0, nRecs)
				names := make([]string, 0, nRecs)
				for i := 1; i <= nRecs; i++ {
					var req, resp []byte
					if proto == "sqlserver" {
						body := fmt.Sprintf(`{"tenant":"cust-%04d","sku":"item-%04d","qty":%d}`, i, i, i)
						req = buildTDSPauseRPC(
							fmt.Sprintf("INSERT INTO batch_items(body) OUTPUT INSERTED.no SELECT @p1 WHERE '%s' = @p2", day),
							"@p1 nvarchar(4000),@p2 nvarchar(16)",
							[]string{"@p1", "@p2"},
							[]string{body, day},
						)
						resp = mkSQLSRowU32Resp(uint16(i), uint32(2300000+i))
					} else {
						req = []byte(fmt.Sprintf("WRITE batch {\"day\":%q,\"tenant\":\"cust-%04d\",\"sku\":\"item-%04d\",\"qty\":%d}\n", day, i, i, i))
						resp = []byte(fmt.Sprintf("OK item_no=%d\n", 2300000+i))
					}
					pauseOff := 15*time.Second + time.Duration(i)*time.Millisecond
					if i > nRecs/2 {
						pauseOff = 35*time.Second + time.Duration(i)*time.Millisecond
					}
					m := mkFinalReviewBinMock(fmt.Sprintf("bf-%s-%04d", proto, i), req, resp, recTS.Add(pauseOff), models.LifetimeSession)
					pool = append(pool, m)
					names = append(names, m.Name)
				}
				t1Own := mkFinalReviewBinMock("bf-t1", []byte("BF-T1"), []byte("OK"), recTS.Add(5*time.Second), models.LifetimePerTest)
				t2Own := mkFinalReviewBinMock("bf-t2", []byte("BF-T2"), []byte("OK"), recTS.Add(25*time.Second), models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, logger)
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
				seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
				mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, recTS.Add(time.Hour))
				mm.ServeExactTest("test-1", []*models.Mock{t1Own})
				mm.ServeExactPool("after-test-1", names)
				mm.ServeExactTest("test-2", []*models.Mock{t2Own})
				mm.ServeExactPool("after-test-2", names)

				var live []byte
				if proto == "sqlserver" {
					body := `{"tenant":"cust-9999","sku":"item-9999","qty":9999}`
					live = buildTDSPauseRPC(
						fmt.Sprintf("INSERT INTO batch_items(body) OUTPUT INSERTED.no SELECT @p1 WHERE '%s' = @p2", day),
						"@p1 nvarchar(4000),@p2 nvarchar(16)",
						[]string{"@p1", "@p2"},
						[]string{body, day},
					)
				} else {
					live = []byte(fmt.Sprintf("WRITE batch {\"day\":%q,\"tenant\":\"cust-9999\",\"sku\":\"item-9999\",\"qty\":9999}\n", day))
				}
				ok, resp, _ := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
				if ok && len(resp) > 0 {
					t.Fatalf("%s batched non-fitting big pool: collapsed allShape to 1 and served foreign recording (resp len=%d)", proto, len(resp))
				}
			})
		}
	})

	t.Run("VRefuse_200Callers_MaskedListWrites_SingleBuildZeroAnswers", func(t *testing.T) {
		for _, proto := range []string{"sqlserver", "generic"} {
			proto := proto
			for _, openTest := range []bool{false, true} {
				openTest := openTest
				mode := "gap"
				if openTest {
					mode = "open"
				}
				t.Run(proto+"_"+mode, func(t *testing.T) {
					const nRecs = 3000
					const callers = 200
					pool := make([]*models.Mock, 0, nRecs)
					names := make([]string, 0, nRecs)
					for i := 1; i <= nRecs; i++ {
						pauseOff := 15*time.Second + time.Duration(i)*time.Millisecond
						if i > nRecs/2 {
							pauseOff = 35*time.Second + time.Duration(i)*time.Millisecond
						}
						email := fmt.Sprintf("vr-%05d@shop-mail.com", i)
						var req, resp []byte
						if proto == "sqlserver" {
							req = buildSQLSMaskedOrderInsertRPC(
								sqlsMakeUUID("63000001", i), email,
								sqlsMakeUUID("23000001", i), sqlsMakeUUID("23000002", i), day,
							)
							resp = mkSQLSRowU32Resp(uint16(i), uint32(2500000+i))
						} else {
							req = buildGenericMaskedOrderInsert(
								sqlsMakeUUID("63000001", i), email,
								sqlsMakeUUID("23000001", i), sqlsMakeUUID("23000002", i), day,
							)
							resp = []byte(fmt.Sprintf("OK order=%d\n", 2500000+i))
						}
						m := mkMaskedOrderMock(fmt.Sprintf("vr-%s-%05d", proto, i), req, resp, recTS.Add(pauseOff), email, models.LifetimeSession)
						pool = append(pool, m)
						names = append(names, m.Name)
					}
					t1Own := mkFinalReviewBinMock("vr-t1", []byte("GET /t1\n"), []byte("OK"), recTS.Add(5*time.Second), models.LifetimePerTest)
					t2Own := mkFinalReviewBinMock("vr-t2", []byte("GET /t2\n"), []byte("OK"), recTS.Add(25*time.Second), models.LifetimePerTest)

					mm := proxy.NewMockManager(nil, nil, logger)
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
					seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second, 25 * time.Second}, 5*time.Second)
					mm.SetMocksWithWindow([]*models.Mock{t1Own, t2Own}, pool, models.BaseTime, recTS.Add(time.Hour))
					mm.ServeExactTest("test-1", []*models.Mock{t1Own})
					mm.ServeExactPool("after-test-1", names)
					if openTest {
						mm.ServeExactBackground(models.RecordedWithS12Routing, names, nil)
						mm.ServeExactTest("test-2", []*models.Mock{t2Own})
					} else {
						mm.ServeExactTest("test-2", []*models.Mock{t2Own})
						mm.ServeExactPool("after-test-2", names)
					}

					integrations.ResetShapeRefusalStatsForTest()
					start := make(chan struct{})
					var answered atomic.Int64
					var wg sync.WaitGroup
					for c := 1; c <= callers; c++ {
						c := c
						wg.Add(1)
						go func() {
							defer wg.Done()
							var live []byte
							if proto == "sqlserver" {
								live = buildSQLSMaskedOrderInsertRPC(
									sqlsMakeUUID("99300001", c), fmt.Sprintf("new-cust-%04d@shop-mail.com", c),
									sqlsMakeUUID("99300002", c), sqlsMakeUUID("99300003", c), day,
								)
							} else {
								live = buildGenericMaskedOrderInsert(
									sqlsMakeUUID("99300001", c), fmt.Sprintf("new-cust-%04d@shop-mail.com", c),
									sqlsMakeUUID("99300002", c), sqlsMakeUUID("99300003", c), day,
								)
							}
							<-start
							ok, resp, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
							if err == nil && ok && len(resp) > 0 {
								if answered.Add(1) == 1 {
									t.Logf("%s %s: caller %d unexpectedly answered: %q", proto, mode, c, decodeGenericRespData(t, resp))
								}
							}
						}()
					}
					close(start)
					wg.Wait()

					builds, hits := integrations.ShapeRefusalStatsForTest()
					if got := answered.Load(); got != 0 {
						var consumed []string
						for _, cm := range mm.GetConsumedMocks() {
							consumed = append(consumed, cm.Name)
						}
						t.Fatalf("%s %s: %d of %d never-recorded masked list writes answered (want 0; consumed=%v)", proto, mode, got, callers, consumed)
					}
					if builds != 1 {
						t.Fatalf("%s %s: expected 1 shared ShapeRefusalIndex build across %d concurrent callers, got builds=%d hits=%d", proto, mode, callers, builds, hits)
					}
					if hits < callers-1 {
						t.Fatalf("%s %s: expected >=%d ShapeRefusalIndex hits across %d callers, got builds=%d hits=%d", proto, mode, callers-1, callers, builds, hits)
					}
				})
			}
		}
	})

	t.Run("ShapeRefusalIndex_NeverFalseRefusesRecordedOrBareReceiptOrMarkedList", func(t *testing.T) {
		const nRecs = 40
		pool := make([]*models.Mock, 0, nRecs)
		names := make([]string, 0, nRecs)
		for i := 1; i <= nRecs; i++ {
			email := fmt.Sprintf("keep-%04d@shop-mail.com", i)
			req := buildGenericMaskedOrderInsert(
				sqlsMakeUUID("64000001", i), email,
				sqlsMakeUUID("24000001", i), sqlsMakeUUID("24000002", i), day,
			)
			resp := []byte(fmt.Sprintf("OK order=%d\n", 2600000+i))
			m := mkMaskedOrderMock(fmt.Sprintf("keep-gen-%04d", i), req, resp, recTS.Add(15*time.Second+time.Duration(i)*time.Millisecond), email, models.LifetimeSession)
			pool = append(pool, m)
			names = append(names, m.Name)
		}
		t1Own := mkFinalReviewBinMock("keep-t1", []byte("GET /t1\n"), []byte("OK"), recTS.Add(5*time.Second), models.LifetimePerTest)

		// 1. Recorded customer's list UUIDs with fresh request_id MUST still be served.
		t.Run("recorded_list_uuids_with_fresh_request_id_still_served", func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second}, 5*time.Second)
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, pool, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", names)

			live := buildGenericMaskedOrderInsert(
				sqlsMakeUUID("99400001", 1), "keep-0007@shop-mail.com",
				sqlsMakeUUID("24000001", 7), sqlsMakeUUID("24000002", 7), day,
			)
			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "OK order=2600007\n" {
				t.Fatalf("recorded customer list write was false-refused: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
			}
		})

		// 2. Bare-receipt list writes with a fresh app-made request_id MUST
		// still confirm (ShapeRefusalIndex builds once, sees HasBareReceipt ==
		// true, and never false-refuses).
		t.Run("bare_receipt_list_writes_still_confirmed", func(t *testing.T) {
			mkHighEntropyUUID := func(seed uint64) string {
				a := seed*0x9e3779b97f4a7c15 + 0xbf58476d1ce4e5b9
				b := (a ^ (a >> 30)) * 0xbf58476d1ce4e5b9
				c := (b ^ (b >> 27)) * 0x94d049bb133111eb
				hi := a ^ (a >> 31)
				lo := c ^ (c >> 31)
				return fmt.Sprintf("%08x-%04x-4%03x-9%03x-%012x",
					uint32(hi>>32), uint16(hi>>16), uint16(hi)&0x0fff, uint16(lo>>48)&0x0fff, lo&0xffffffffffff)
			}
			mkBareReceiptJSON := func(reqID, email, line1, line2 string) []byte {
				return []byte(fmt.Sprintf(
					`{"op":"insert","table":"audit","day":%q,"request_id":%q,"email":%q,"lines":[{"warehouse":"eu","line_id":%q},{"warehouse":"us","line_id":%q}]}`,
					day, reqID, email, line1, line2,
				))
			}
			brPool := make([]*models.Mock, 0, nRecs)
			brNames := make([]string, 0, nRecs)
			for i := 1; i <= nRecs; i++ {
				email := fmt.Sprintf("brkeep-%04d@shop-mail.com", i)
				req := mkBareReceiptJSON(
					mkHighEntropyUUID(uint64(i)*3+1), email,
					mkHighEntropyUUID(uint64(i)*3+2), mkHighEntropyUUID(uint64(i)*3+3),
				)
				m := mkMaskedOrderMock(fmt.Sprintf("br-gen-%04d", i), req, []byte("OK\n"), recTS.Add(15*time.Second+time.Duration(i)*time.Millisecond), email, models.LifetimeSession)
				brPool = append(brPool, m)
				brNames = append(brNames, m.Name)
			}
			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
			seedGenericPauseSchedule(mm, recTS, []time.Duration{5 * time.Second}, 5*time.Second)
			seedRecordedAllForTest(mm, append([]*models.Mock{t1Own}, brPool...))
			mm.SetMocksWithWindow([]*models.Mock{t1Own}, brPool, models.BaseTime, recTS.Add(time.Hour))
			mm.ServeExactTest("test-1", []*models.Mock{t1Own})
			mm.ServeExactPool("after-test-1", brNames)

			live := mkBareReceiptJSON(
				mkHighEntropyUUID(99991), "brkeep-0007@shop-mail.com",
				mkHighEntropyUUID(7*3+2), mkHighEntropyUUID(7*3+3),
			)
			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), logger, [][]byte{live}, mm)
			if err != nil || !ok || decodeGenericRespData(t, resp) != "OK\n" {
				t.Fatalf("bare-receipt list write was false-refused: ok=%v resp=%q err=%v", ok, decodeGenericRespData(t, resp), err)
			}
		})
	})
}
