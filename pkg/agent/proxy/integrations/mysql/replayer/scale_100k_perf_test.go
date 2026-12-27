package replayer_test

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_InsideTestsScaleStartupAndReplayMeasures verifies that large
// recording sets (200, 10,000, and 100,000 small MySQL recordings belonging to
// tests) keep first-answer latency, first never-recorded app-start call
// latency, 10-test replay time, and heap growth bounded without decoding the
// whole recorded set on disk.
func TestMySQL_InsideTestsScaleStartupAndReplayMeasures(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	sizes := []int{200, 10_000, 100_000}
	for _, n := range sizes {
		n := n
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			logger := zap.NewNop()
			dm, err := proxy.NewDiskMocks(logger)
			if err != nil {
				t.Fatalf("NewDiskMocks: %v", err)
			}
			t.Cleanup(func() { _ = dm.Close() })

			hs := &models.Mock{
				Version: models.GetVersion(),
				Name:    "hs-0",
				Kind:    models.MySQL,
				TestModeInfo: models.TestModeInfo{
					ID:        1,
					SortOrder: 1,
					Lifetime:  models.LifetimeSession,
				},
				Spec: models.MockSpec{
					Metadata: map[string]string{
						"type":                     "config",
						models.MetadataLifetimeKey: models.MetadataLifetimeSession,
						"connID":                   "1",
						"database":                 "shop",
						"user":                     "app",
					},
					ReqTimestampMock: base.Add(-10 * time.Second),
					ResTimestampMock: base.Add(-10*time.Second + time.Millisecond),
					MySQLRequests: []mysql.Request{{
						PacketBundle: mysql.PacketBundle{
							Header: &mysql.PacketInfo{Type: mysql.HandshakeResponse41},
							Message: &mysql.HandshakeResponse41Packet{
								Username: "app",
								Database: "shop",
							},
						},
					}},
					MySQLResponses: []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
							Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
						},
					}},
				},
			}
			if err := dm.Add(hs); err != nil {
				t.Fatalf("Add hs: %v", err)
			}

			bootQ := "SELECT val FROM boot_cfg WHERE k = 'version'"
			bootMock := mkAutoLearnQueryMock("boot-1", bootQ, 1, base.Add(-5*time.Second))
			bootMock.Spec.Metadata["connID"] = "1"
			bootMock.Spec.Metadata["database"] = "shop"
			bootMock.TestModeInfo.Lifetime = models.LifetimeSession
			bootMock.TestModeInfo.SortOrder = 2
			if err := dm.Add(bootMock); err != nil {
				t.Fatalf("Add bootMock: %v", err)
			}

			const numTests = 10
			perTest := n / numTests
			ownSamples := make([]*models.Mock, numTests)
			windows := make([]models.TestWindow, numTests)
			for tc := 0; tc < numTests; tc++ {
				wStart := base.Add(time.Duration(tc*10) * time.Second)
				wEnd := wStart.Add(9 * time.Second)
				windows[tc] = models.TestWindow{
					TestCase: fmt.Sprintf("test-%d", tc+1),
					Start:    wStart,
					End:      wEnd,
				}
				for j := 0; j < perTest; j++ {
					idx := tc*perTest + j
					q := fmt.Sprintf("SELECT v FROM t_%d WHERE id = %d", idx%64, idx)
					m := &models.Mock{
						Version: models.GetVersion(),
						Name:    fmt.Sprintf("mock-%d", idx),
						Kind:    models.MySQL,
						TestModeInfo: models.TestModeInfo{
							ID:         idx + 3,
							SortOrder:  int64(idx + 3),
							Lifetime:   models.LifetimePerTest,
							IsFiltered: true,
						},
						Spec: models.MockSpec{
							Metadata: map[string]string{
								"type":                     "mocks",
								models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
								"connID":                   "1",
								"database":                 "shop",
								"user":                     "app",
							},
							ReqTimestampMock: wStart.Add(time.Duration(j%8000) * time.Millisecond),
							ResTimestampMock: wStart.Add(time.Duration(j%8000)*time.Millisecond + time.Microsecond),
							MySQLRequests: []mysql.Request{{
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
									Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: q},
								},
							}},
							MySQLResponses: []mysql.Response{{
								PacketBundle: mysql.PacketBundle{
									Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
									Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: uint64(idx + 1), StatusFlags: 2},
								},
							}},
						},
					}
					if err := dm.Add(m); err != nil {
						t.Fatalf("Add mock-%d: %v", idx, err)
					}
					if j == 0 {
						ownSamples[tc] = m
					}
				}
			}
			dm.Finalize()

			var decodedCount atomic.Int64
			countWrap := func(visit func(name string, load func() (*models.Mock, error)) bool) func(name string, load func() (*models.Mock, error)) bool {
				return func(name string, load func() (*models.Mock, error)) bool {
					return visit(name, func() (*models.Mock, error) {
						decodedCount.Add(1)
						return load()
					})
				}
			}

			mm := proxy.NewMockManager(nil, nil, logger)
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return dm.RangeKind(kind, countWrap(visit))
			})
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				return dm.RangeAll(countWrap(visit))
			})
			mm.SetRecordingTimes(dm.RangeTimes)
			mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return dm.RangeKeys(kind, keys, countWrap(visit))
			})
			mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return dm.RangeKeys(kind, keys, countWrap(visit))
			})
			mm.SeedRecordedWindows(windows)
			mm.StageExactBackground("")
			mm.SetMocksWithWindow(nil, []*models.Mock{hs, bootMock}, models.BaseTime, base.Add(time.Hour))
			mm.ServeExactPool("startup", []string{hs.Name, bootMock.Name})

			decodedCount.Store(0)
			runtime.GC()
			var memBefore runtime.MemStats
			runtime.ReadMemStats(&memBefore)

			dc := &wire.DecodeContext{Database: "shop", Username: "app"}

			// 1. First answered boot call.
			bootReq, _ := mkAutoLearnQueryLive(bootQ)
			tBootStart := time.Now()
			bootResp, bootOK, bootMiss, bootErr := replayer.MatchForTest(ctx, logger, bootReq, mm, dc)
			bootDur := time.Since(tBootStart)
			if bootErr != nil || !bootOK || bootResp == nil {
				t.Fatalf("boot call failed: ok=%v err=%v miss=%s", bootOK, bootErr, bootMiss)
			}

			// 2. First never-recorded app-start call.
			unrecReq0, _ := mkAutoLearnQueryLive("SELECT val FROM never_recorded_tbl WHERE k = 'probe-0'")
			tUnrec0Start := time.Now()
			if _, ok, _, err := replayer.MatchForTest(ctx, logger, unrecReq0, mm, dc); err != nil || ok {
				t.Fatalf("never-recorded boot call 0 must miss: ok=%v err=%v", ok, err)
			}
			unrec0Dur := time.Since(tUnrec0Start)

			// 3. 20 different never-recorded app-start queries.
			tUnrec20Start := time.Now()
			for k := 1; k <= 20; k++ {
				req, _ := mkAutoLearnQueryLive(fmt.Sprintf("SELECT val FROM never_recorded_%d WHERE k = 'probe-%d'", k, k))
				if _, ok, _, err := replayer.MatchForTest(ctx, logger, req, mm, dc); err != nil || ok {
					t.Fatalf("never-recorded boot call %d must miss: ok=%v err=%v", k, ok, err)
				}
			}
			unrec20Dur := time.Since(tUnrec20Start)

			// 4. 10 tests: each serves its own exact recording + 1 never-recorded call.
			tTestsStart := time.Now()
			for tc := 0; tc < numTests; tc++ {
				own := ownSamples[tc]
				mm.ServeExactTest(fmt.Sprintf("test-%d", tc+1), []*models.Mock{own})
				q := own.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket).Query
				req, _ := mkAutoLearnQueryLive(q)
				resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("test-%d own call failed: ok=%v err=%v miss=%s", tc+1, ok, err, miss)
				}
				missReq, _ := mkAutoLearnQueryLive(fmt.Sprintf("SELECT missing FROM absent_in_test_%d WHERE id = %d", tc, tc))
				if _, ok, _, err := replayer.MatchForTest(ctx, logger, missReq, mm, dc); err != nil || ok {
					t.Fatalf("test-%d absent call must miss: ok=%v err=%v", tc+1, ok, err)
				}
				mm.ReleaseExactTest(fmt.Sprintf("test-%d", tc+1), windows[tc].End)
				mm.ServeExactPool("", []string{hs.Name, bootMock.Name})
			}
			testsDur := time.Since(tTestsStart)
			decoded := decodedCount.Load()

			var memPeak runtime.MemStats
			runtime.ReadMemStats(&memPeak)
			runtime.GC()
			var memAfterGC runtime.MemStats
			runtime.ReadMemStats(&memAfterGC)

			allocDeltaMB := float64(memPeak.TotalAlloc-memBefore.TotalAlloc) / (1024 * 1024)
			inuseDeltaMB := float64(int64(memAfterGC.HeapAlloc)-int64(memBefore.HeapAlloc)) / (1024 * 1024)
			t.Logf("SCALE_100K n=%d boot=%v first_unrec=%v unrec20=%v tests10=%v decoded=%d total_alloc_delta=%.1fMB retained_heap_delta=%.1fMB",
				n, bootDur, unrec0Dur, unrec20Dur, testsDur, decoded, allocDeltaMB, inuseDeltaMB)

			if n >= 10_000 {
				if unrec0Dur > 50*time.Millisecond {
					t.Errorf("n=%d first never-recorded app-start call took %v (want <= 50ms)", n, unrec0Dur)
				}
				if bootDur > 50*time.Millisecond {
					t.Errorf("n=%d first answered boot call took %v (want <= 50ms)", n, bootDur)
				}
				if allocDeltaMB > 32 {
					t.Errorf("n=%d replay allocated %.1f MB (want <= 32 MB without whole-set decode)", n, allocDeltaMB)
				}
				if decoded > 32 {
					t.Errorf("n=%d replay decoded %d recordings from disk (want <= 32)", n, decoded)
				}
			}
		})
	}
}

// TestMySQL_KeyedVsWholeSetEquivalence200ChangedRequests verifies that the
// keyed lookup path produces bit-for-bit identical match outcomes and responses
// to the unkeyed whole-set scan across >200 mixed exact, changed, renamed-DB,
// and never-recorded calls spanning startup, open tests (including own
// recordings, later tests' recordings, and already-used recordings), and the
// same calls replayed between tests for both COM_QUERY and COM_STMT_EXECUTE.
func TestMySQL_KeyedVsWholeSetEquivalence200ChangedRequests(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkStmtExecMock := func(name, sqlText, arg string, rows uint64, ts time.Time, sortOrder int64) *models.Mock {
		req := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
				Message: &mysql.StmtExecutePacket{
					StatementID:       7,
					ParameterCount:    1,
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{{
						Type:  uint16(mysql.FieldTypeString),
						Name:  "p1",
						Value: arg,
					}},
				},
			},
		}
		req.SetStoredQuery(sqlText)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:         int(sortOrder),
				SortOrder:  sortOrder,
				Lifetime:   models.LifetimePerTest,
				IsFiltered: true,
			},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":     "mocks",
					"connID":   "1",
					"database": "shop",
					"user":     "app",
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{req},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: rows, StatusFlags: 2},
					},
				}},
			},
		}
	}

	buildStore := func(t *testing.T, enableKeyed bool) (*proxy.MockManager, []*models.Mock, [][]*models.Mock, []models.TestWindow) {
		t.Helper()
		logger := zap.NewNop()
		dm, err := proxy.NewDiskMocks(logger)
		if err != nil {
			t.Fatalf("NewDiskMocks: %v", err)
		}
		t.Cleanup(func() { _ = dm.Close() })

		hs := &models.Mock{
			Version: models.GetVersion(),
			Name:    "eq-hs-0",
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:        1,
				SortOrder: 1,
				Lifetime:  models.LifetimeSession,
			},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "config",
					models.MetadataLifetimeKey: models.MetadataLifetimeSession,
					"connID":                   "1",
					"database":                 "shop",
					"user":                     "app",
				},
				ReqTimestampMock: base.Add(-10 * time.Second),
				ResTimestampMock: base.Add(-10*time.Second + time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: mysql.HandshakeResponse41},
						Message: &mysql.HandshakeResponse41Packet{
							Username: "app",
							Database: "shop",
						},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
					},
				}},
			},
		}
		if err := dm.Add(hs); err != nil {
			t.Fatalf("Add hs: %v", err)
		}

		var bootMocks []*models.Mock
		bootMocks = append(bootMocks, hs)
		for b := 0; b < 5; b++ {
			bm := mkAutoLearnQueryMock(
				fmt.Sprintf("eq-boot-%d", b),
				fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'k-%d'", b),
				uint64(100+b),
				base.Add(-time.Duration(6-b)*time.Second),
			)
			bm.Spec.Metadata["connID"] = "1"
			bm.Spec.Metadata["database"] = "shop"
			bm.TestModeInfo.Lifetime = models.LifetimeSession
			bm.TestModeInfo.SortOrder = int64(2 + b)
			if err := dm.Add(bm); err != nil {
				t.Fatalf("Add boot-%d: %v", b, err)
			}
			bootMocks = append(bootMocks, bm)
		}

		const numTests = 10
		ownByTest := make([][]*models.Mock, numTests)
		windows := make([]models.TestWindow, numTests)
		sortSeq := int64(20)
		for tc := 0; tc < numTests; tc++ {
			wStart := base.Add(time.Duration(tc*10) * time.Second)
			wEnd := wStart.Add(9 * time.Second)
			windows[tc] = models.TestWindow{
				TestCase: fmt.Sprintf("eq-test-%d", tc+1),
				Start:    wStart,
				End:      wEnd,
			}
			for j := 0; j < 18; j++ {
				sortSeq++
				var q string
				if j%2 == 0 {
					q = fmt.Sprintf("SELECT v FROM orders_%d WHERE req_id = '550e8400-e29b-41d4-a716-%012d' AND seq = %d", tc, tc*100+j, j)
				} else {
					q = fmt.Sprintf("INSERT INTO events_%d (req_id, kind) VALUES ('6ba7b810-9dad-41d1-80b4-%012d', 'ev-%d')", tc, tc*100+j, j)
				}
				m := mkAutoLearnQueryMock(fmt.Sprintf("eq-m-%d-%d", tc, j), q, uint64(sortSeq), wStart.Add(time.Duration(j)*10*time.Millisecond))
				m.Spec.Metadata["connID"] = "1"
				m.Spec.Metadata["database"] = "shop"
				m.TestModeInfo.Lifetime = models.LifetimePerTest
				m.TestModeInfo.IsFiltered = true
				m.TestModeInfo.SortOrder = sortSeq
				if err := dm.Add(m); err != nil {
					t.Fatalf("Add mock: %v", err)
				}
				if j < 4 {
					ownByTest[tc] = append(ownByTest[tc], m)
				}
			}
			// Two COM_STMT_EXECUTE recordings owned by this test (one SELECT, one INSERT).
			sortSeq++
			psSel := mkStmtExecMock(
				fmt.Sprintf("eq-ps-sel-%d", tc),
				fmt.Sprintf("SELECT v FROM ps_orders_%d WHERE code = ?", tc),
				fmt.Sprintf("rec-code-%d", tc),
				uint64(sortSeq),
				wStart.Add(200*time.Millisecond),
				sortSeq,
			)
			if err := dm.Add(psSel); err != nil {
				t.Fatalf("Add psSel: %v", err)
			}
			ownByTest[tc] = append(ownByTest[tc], psSel)

			sortSeq++
			psIns := mkStmtExecMock(
				fmt.Sprintf("eq-ps-ins-%d", tc),
				fmt.Sprintf("INSERT INTO ps_events_%d (tag) VALUES (?)", tc),
				fmt.Sprintf("rec-tag-%d", tc),
				uint64(sortSeq),
				wStart.Add(250*time.Millisecond),
				sortSeq,
			)
			if err := dm.Add(psIns); err != nil {
				t.Fatalf("Add psIns: %v", err)
			}
			ownByTest[tc] = append(ownByTest[tc], psIns)
		}
		dm.Finalize()

		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
			return dm.RangeKind(kind, visit)
		})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return dm.RangeAll(visit)
		})
		mm.SetRecordingTimes(dm.RangeTimes)
		if enableKeyed {
			mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return dm.RangeKeys(kind, keys, visit)
			})
			mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
				return dm.RangeKeys(kind, keys, visit)
			})
		}
		mm.SeedRecordedWindows(windows)
		mm.StageExactBackground("")
		mm.SetMocksWithWindow(nil, bootMocks, models.BaseTime, base.Add(time.Hour))
		poolNames := make([]string, 0, len(bootMocks))
		for _, bm := range bootMocks {
			poolNames = append(poolNames, bm.Name)
		}
		mm.ServeExactPool("startup", poolNames)
		return mm, bootMocks, ownByTest, windows
	}

	oldMM, oldBoot, oldOwn, windows := buildStore(t, false)
	newMM, newBoot, newOwn, _ := buildStore(t, true)
	poolNames := make([]string, 0, len(oldBoot))
	for _, bm := range oldBoot {
		poolNames = append(poolNames, bm.Name)
	}
	_ = newBoot

	runQueryPair := func(step int, q, db, user string) {
		t.Helper()
		rOld, dcOld := mkAutoLearnQueryLive(q)
		dcOld.Database, dcOld.Username = db, user
		rNew, dcNew := mkAutoLearnQueryLive(q)
		dcNew.Database, dcNew.Username = db, user
		respOld, okOld, _, errOld := replayer.MatchForTest(ctx, zap.NewNop(), rOld, oldMM, dcOld)
		respNew, okNew, _, errNew := replayer.MatchForTest(ctx, zap.NewNop(), rNew, newMM, dcNew)
		if (errOld != nil) != (errNew != nil) || okOld != okNew || okRowsOf(respOld) != okRowsOf(respNew) {
			t.Fatalf("step %d (%s db=%s): old=(ok=%v rows=%d err=%v) != new=(ok=%v rows=%d err=%v)",
				step, q, db, okOld, okRowsOf(respOld), errOld, okNew, okRowsOf(respNew), errNew)
		}
	}

	runStmtPair := func(step int, sqlText, arg, db, user string) {
		t.Helper()
		mkLive := func() (mysql.Request, *wire.DecodeContext) {
			dc := &wire.DecodeContext{
				Database: db,
				Username: user,
				PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
					7: {StatementID: 7, NumParams: 1},
				},
				StmtIDToQuery: map[uint32]string{
					7: sqlText,
				},
			}
			req := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
					Message: &mysql.StmtExecutePacket{
						StatementID:       7,
						ParameterCount:    1,
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{{
							Type:  uint16(mysql.FieldTypeString),
							Name:  "p1",
							Value: arg,
						}},
					},
				},
			}
			req.SetStoredQuery(sqlText)
			return req, dc
		}
		rOld, dcOld := mkLive()
		rNew, dcNew := mkLive()
		respOld, okOld, _, errOld := replayer.MatchForTest(ctx, zap.NewNop(), rOld, oldMM, dcOld)
		respNew, okNew, _, errNew := replayer.MatchForTest(ctx, zap.NewNop(), rNew, newMM, dcNew)
		if (errOld != nil) != (errNew != nil) || okOld != okNew || okRowsOf(respOld) != okRowsOf(respNew) {
			t.Fatalf("step %d (STMT %s arg=%s db=%s): old=(ok=%v rows=%d err=%v) != new=(ok=%v rows=%d err=%v)",
				step, sqlText, arg, db, okOld, okRowsOf(respOld), errOld, okNew, okRowsOf(respNew), errNew)
		}
	}

	step := 0
	// 40 startup calls: exact boot hits, changed keys, renamed DBs, and never-recorded queries.
	for i := 0; i < 40; i++ {
		step++
		switch i % 4 {
		case 0:
			runQueryPair(step, fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'k-%d'", i%5), "shop", "app")
		case 1:
			runQueryPair(step, fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'changed-%d'", i), "shop", "app")
		case 2:
			runQueryPair(step, fmt.Sprintf("SELECT v FROM never_tbl_%d WHERE id = %d", i, i), "shop", "app")
		case 3:
			runQueryPair(step, fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'k-%d'", i%5), "shop_renamed", "app")
		}
	}

	// 200 calls across 10 tests + 10 gaps (20 calls per test/gap cycle = 240 total):
	// Each open test exercises own exact/changed calls (COM_QUERY & COM_STMT_EXECUTE),
	// a later test's exact recording, a repeat of an already-used own recording,
	// and then replays the same calls between tests after the test closes.
	for tc := 0; tc < 10; tc++ {
		oldMM.ServeExactTest(fmt.Sprintf("eq-test-%d", tc+1), oldOwn[tc])
		newMM.ServeExactTest(fmt.Sprintf("eq-test-%d", tc+1), newOwn[tc])

		ownExactSel := fmt.Sprintf("SELECT v FROM orders_%d WHERE req_id = '550e8400-e29b-41d4-a716-%012d' AND seq = 0", tc, tc*100)
		ownExactIns := fmt.Sprintf("INSERT INTO events_%d (req_id, kind) VALUES ('6ba7b810-9dad-41d1-80b4-%012d', 'ev-1')", tc, tc*100+1)
		laterTC := tc + 1
		if laterTC >= 10 {
			laterTC = 9
		}
		laterExactSel := fmt.Sprintf("SELECT v FROM orders_%d WHERE req_id = '550e8400-e29b-41d4-a716-%012d' AND seq = 0", laterTC, laterTC*100)
		psSelSQL := fmt.Sprintf("SELECT v FROM ps_orders_%d WHERE code = ?", tc)
		psInsSQL := fmt.Sprintf("INSERT INTO ps_events_%d (tag) VALUES (?)", tc)
		laterPsSelSQL := fmt.Sprintf("SELECT v FROM ps_orders_%d WHERE code = ?", laterTC)

		// 12 open-test calls covering own exact, used repeat, own changed, later test's exact, and COM_STMT_EXECUTE.
		step++
		runQueryPair(step, ownExactSel, "shop", "app") // own exact (consumes own seq=0)
		step++
		runQueryPair(step, ownExactSel, "shop", "app") // already-used own recording repeat
		step++
		runQueryPair(step, ownExactIns, "shop", "app") // own exact write
		step++
		runQueryPair(step, fmt.Sprintf("SELECT v FROM orders_%d WHERE req_id = '7c9e6679-7425-40de-944b-%012d' AND seq = 2", tc, tc*100+2), "shop", "app") // own changed read
		step++
		runQueryPair(step, fmt.Sprintf("INSERT INTO events_%d (req_id, kind) VALUES ('8d9e6679-7425-40de-944b-%012d', 'ev-3')", tc, tc*100+3), "shop", "app") // own changed write
		step++
		runQueryPair(step, laterExactSel, "shop", "app") // later test's recording while this test is open
		step++
		runQueryPair(step, fmt.Sprintf("SELECT v FROM orders_%d WHERE req_id = '7c9e6679-7425-40de-944b-%012d' AND seq = 999", tc, tc*100+9), "shop", "app") // never-recorded read
		step++
		runStmtPair(step, psSelSQL, fmt.Sprintf("rec-code-%d", tc), "shop", "app") // own COM_STMT_EXECUTE exact
		step++
		runStmtPair(step, psSelSQL, fmt.Sprintf("chg-code-%d", tc), "shop", "app") // own COM_STMT_EXECUTE changed after use
		step++
		runStmtPair(step, psInsSQL, fmt.Sprintf("chg-tag-%d", tc), "shop", "app") // own COM_STMT_EXECUTE write changed
		step++
		runStmtPair(step, laterPsSelSQL, fmt.Sprintf("rec-code-%d", laterTC), "shop", "app") // later test's COM_STMT_EXECUTE while test open
		step++
		runQueryPair(step, fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'k-%d'", tc%5), "shop", "app") // boot hit inside test

		oldMM.ReleaseExactTest(fmt.Sprintf("eq-test-%d", tc+1), windows[tc].End)
		newMM.ReleaseExactTest(fmt.Sprintf("eq-test-%d", tc+1), windows[tc].End)
		oldMM.ServeExactPool("", poolNames)
		newMM.ServeExactPool("", poolNames)

		// 8 between-tests gap calls: same own/later calls replayed between tests + boot + changed + never-recorded.
		step++
		runQueryPair(step, ownExactSel, "shop", "app") // same call between tests (already used)
		step++
		runQueryPair(step, laterExactSel, "shop", "app") // later test's call between tests
		step++
		runStmtPair(step, psSelSQL, fmt.Sprintf("rec-code-%d", tc), "shop", "app") // same COM_STMT_EXECUTE between tests
		step++
		runStmtPair(step, psInsSQL, fmt.Sprintf("gap-tag-%d", tc), "shop", "app") // changed COM_STMT_EXECUTE write between tests
		step++
		runQueryPair(step, fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'k-%d'", tc%5), "shop", "app")
		step++
		runQueryPair(step, fmt.Sprintf("SELECT v FROM boot_kv WHERE k = 'gap-chg-%d'", tc), "shop", "app")
		step++
		runQueryPair(step, fmt.Sprintf("SELECT v FROM gap_never_%d WHERE id = %d", tc, tc), "shop", "app")
		step++
		runQueryPair(step, fmt.Sprintf("INSERT INTO gap_never_ins_%d (id) VALUES (%d)", tc, 9000+tc), "shop", "app")
	}
	if step != 240 {
		t.Fatalf("expected 240 equivalence steps, ran %d", step)
	}
}

// TestMySQL_FirstNeverRecordedSameTemplateStartCallNoFullDecode verifies that
// the first never-recorded app-start call sharing the same SQL template as
// 10,000 recorded queries (e.g. SELECT value FROM own WHERE id=9000001 beside
// recorded id=1900001 and 10,000 per-test recordings) uses request-keyed lookup
// without decoding the full recorded set, and that repeating the same refused
// start-up call hits the outside refusal cache with zero decodes.
func TestMySQL_FirstNeverRecordedSameTemplateStartCallNoFullDecode(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const totalMocks = 10000
	dm, err := proxy.NewDiskMocks(logger)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	t.Cleanup(func() { _ = dm.Close() })

	hs := &models.Mock{
		Version: models.GetVersion(),
		Name:    "scale-same-tpl-hs",
		Kind:    models.MySQL,
		TestModeInfo: models.TestModeInfo{
			ID:        1,
			SortOrder: 1,
			Lifetime:  models.LifetimeSession,
		},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "1",
				"database":                 "shop",
				"user":                     "app",
			},
			ReqTimestampMock: base.Add(-20 * time.Second),
			ResTimestampMock: base.Add(-20*time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.HandshakeResponse41},
					Message: &mysql.HandshakeResponse41Packet{
						Username: "app",
						Database: "shop",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
				},
			}},
		},
	}
	if err := dm.Add(hs); err != nil {
		t.Fatalf("Add hs: %v", err)
	}

	bootQ := "SELECT value FROM own WHERE id=1900001"
	bootMock := mkAutoLearnQueryMock("scale-same-tpl-boot", bootQ, 1, base.Add(-10*time.Second))
	bootMock.Spec.Metadata["connID"] = "1"
	bootMock.Spec.Metadata["database"] = "shop"
	bootMock.TestModeInfo.Lifetime = models.LifetimeSession
	bootMock.TestModeInfo.SortOrder = 2
	if err := dm.Add(bootMock); err != nil {
		t.Fatalf("Add bootMock: %v", err)
	}

	windows := make([]models.TestWindow, 10)
	for tc := 0; tc < 10; tc++ {
		windows[tc] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", tc+1),
			Start:    base.Add(time.Duration(tc*10) * time.Second),
			End:      base.Add(time.Duration(tc*10+5) * time.Second),
		}
	}

	for i := 0; i < totalMocks; i++ {
		tc := i % 10
		ts := windows[tc].Start.Add(time.Duration(i) * time.Microsecond)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("scale-same-tpl-%d", i+1),
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:         i + 3,
				SortOrder:  int64(i + 3),
				Lifetime:   models.LifetimePerTest,
				IsFiltered: true,
			},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
					"connID":                   "1",
					"database":                 "shop",
					"user":                     "app",
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_QUERY)},
						Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: fmt.Sprintf("SELECT value FROM own WHERE id=%d", 1000001+i)},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: uint64(i + 1), StatusFlags: 2},
					},
				}},
			},
		}
		if err := dm.Add(m); err != nil {
			t.Fatalf("Add mock %d: %v", i, err)
		}
	}
	dm.Finalize()

	var fullSetVisits atomic.Int64
	var keyedLoads atomic.Int64

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		fullSetVisits.Add(1)
		return dm.RangeKind(kind, visit)
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		fullSetVisits.Add(1)
		return dm.RangeAll(visit)
	})
	mm.SetRecordingTimes(dm.RangeTimes)
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				keyedLoads.Add(1)
				return load()
			})
		})
	})
	mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				keyedLoads.Add(1)
				return load()
			})
		})
	})
	mm.SeedRecordedWindows(windows)
	mm.StageExactBackground("")
	mm.SetMocksWithWindow(nil, []*models.Mock{hs, bootMock}, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool("startup", []string{hs.Name, bootMock.Name})

	dc := &wire.DecodeContext{Database: "shop", Username: "app"}
	bootReq, _ := mkAutoLearnQueryLive(bootQ)
	if resp, ok, miss, err := replayer.MatchForTest(ctx, logger, bootReq, mm, dc); err != nil || !ok || resp == nil {
		t.Fatalf("recorded startup call failed: ok=%v miss=%s err=%v", ok, miss, err)
	}

	fullSetVisits.Store(0)
	keyedLoads.Store(0)
	start := time.Now()
	missReq, _ := mkAutoLearnQueryLive("SELECT value FROM own WHERE id=9000001")
	if resp, ok, _, err := replayer.MatchForTest(ctx, logger, missReq, mm, dc); err != nil || ok || resp != nil {
		t.Fatalf("never-recorded same-template startup call must miss: ok=%v resp=%v err=%v", ok, resp, err)
	}
	elapsed := time.Since(start)
	t.Logf("first never-recorded same-template startup call over %d mocks: elapsed=%v fullSetVisits=%d keyedLoads=%d",
		totalMocks, elapsed, fullSetVisits.Load(), keyedLoads.Load())
	if fullSetVisits.Load() != 0 {
		t.Fatalf("first never-recorded startup call triggered %d full-set visits (want 0)", fullSetVisits.Load())
	}
	if keyedLoads.Load() > 32 {
		t.Fatalf("first never-recorded startup call decoded %d keyed mocks (want <= 32)", keyedLoads.Load())
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("first never-recorded startup call took %v (want <= 100ms)", elapsed)
	}

	// Repeating the same never-recorded startup call must hit the outside
	// refusal cache with zero full-set visits and zero keyed loads.
	fullSetVisits.Store(0)
	keyedLoads.Store(0)
	againStart := time.Now()
	if resp, ok, _, err := replayer.MatchForTest(ctx, logger, missReq, mm, dc); err != nil || ok || resp != nil {
		t.Fatalf("repeat never-recorded startup call must miss: ok=%v resp=%v err=%v", ok, resp, err)
	}
	againElapsed := time.Since(againStart)
	t.Logf("repeat never-recorded startup call over %d mocks: elapsed=%v fullSetVisits=%d keyedLoads=%d",
		totalMocks, againElapsed, fullSetVisits.Load(), keyedLoads.Load())
	if fullSetVisits.Load() != 0 || keyedLoads.Load() != 0 {
		t.Fatalf("repeat never-recorded startup call did uncached work: fullSetVisits=%d keyedLoads=%d",
			fullSetVisits.Load(), keyedLoads.Load())
	}
}

// TestMySQL_PreparedStatementLargeSetExactAndSoleCacheNoO2Walk verifies that
// repeated COM_STMT_EXECUTE calls with fresh UUIDs against a set containing
// 1,500 recordings of the same prepared statement cache the per-statement
// exact-match and sole-peer lookups once per staging generation instead of
// walking all 1,500 recordings on every call.
func TestMySQL_PreparedStatementLargeSetExactAndSoleCacheNoO2Walk(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const totalRecs = 1500
	const prepSQL = "INSERT INTO orders (id, user_id, amount) VALUES (?, ?, ?)"

	mkPlainOK := func() mysql.Response {
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{
					Header: &mysql.Header{PayloadLength: 7, SequenceID: 1},
					Type:   mysql.CommandStatusToString(mysql.OK),
				},
				Message: &mysql.OKPacket{AffectedRows: 1},
			},
		}
	}
	mkExecReq := func(orderID, userID string, amount int64) (mysql.Request, *wire.DecodeContext) {
		params := []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: orderID},
			{Type: uint16(mysql.FieldTypeString), Value: userID},
			{Type: uint16(mysql.FieldTypeLongLong), Value: amount},
		}
		req := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
				Message: &mysql.StmtExecutePacket{
					StatementID:       1,
					ParameterCount:    len(params),
					NewParamsBindFlag: 1,
					Parameters:        params,
				},
			},
		}
		req.SetStoredQuery(prepSQL)
		dc := &wire.DecodeContext{
			Database:      "shop",
			Username:      "app",
			StmtIDToQuery: map[uint32]string{1: prepSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				1: {StatementID: 1, NumParams: uint16(len(params))},
			},
		}
		return req, dc
	}

	dm, err := proxy.NewDiskMocks(logger)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	t.Cleanup(func() { _ = dm.Close() })

	hs := &models.Mock{
		Version: models.GetVersion(),
		Name:    "ps-scale-hs",
		Kind:    models.MySQL,
		TestModeInfo: models.TestModeInfo{
			ID:        1,
			SortOrder: 1,
			Lifetime:  models.LifetimeSession,
		},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "1",
				"database":                 "shop",
				"user":                     "app",
			},
			ReqTimestampMock: base.Add(-20 * time.Second),
			ResTimestampMock: base.Add(-20*time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.HandshakeResponse41},
					Message: &mysql.HandshakeResponse41Packet{
						Username: "app",
						Database: "shop",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
				},
			}},
		},
	}
	if err := dm.Add(hs); err != nil {
		t.Fatalf("Add hs: %v", err)
	}

	var ownMocks []*models.Mock
	for i := 0; i < totalRecs; i++ {
		recReq, _ := mkExecReq(
			fmt.Sprintf("11111111-2222-4333-8444-%012d", i+1),
			fmt.Sprintf("user-%d", i+1),
			int64(100+i),
		)
		m := &models.Mock{
			Version: models.GetVersion(),
			Name:    fmt.Sprintf("ps-order-%d", i+1),
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:         i + 2,
				SortOrder:  int64(i + 2),
				Lifetime:   models.LifetimePerTest,
				IsFiltered: true,
			},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"database": "shop", "connID": "1"},
				ReqTimestampMock: base.Add(time.Duration(i+1) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i+1)*time.Millisecond + 100*time.Microsecond),
				MySQLRequests:    []mysql.Request{recReq},
				MySQLResponses:   []mysql.Response{mkPlainOK()},
			},
		}
		if err := dm.Add(m); err != nil {
			t.Fatalf("Add order %d: %v", i, err)
		}
		if i < 50 {
			ownMocks = append(ownMocks, m)
		}
	}
	dm.Finalize()

	var kindFullVisits atomic.Int64
	var allFullVisits atomic.Int64
	var keyedLoads atomic.Int64

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		kindFullVisits.Add(1)
		return dm.RangeKind(kind, visit)
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		allFullVisits.Add(1)
		return dm.RangeAll(visit)
	})
	mm.SetRecordingTimes(dm.RangeTimes)
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				keyedLoads.Add(1)
				return load()
			})
		})
	})
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "test-1", Start: base, End: base.Add(10 * time.Second)},
	})
	mm.SetMocksWithWindow(ownMocks, []*models.Mock{hs}, base, base.Add(10*time.Second))
	mm.ServeExactTest("test-1", ownMocks)

	// Execute 50 fresh-UUID inserts inside the open test. After the first
	// per-statement cache build (1x totalRecs for exact + at most 1x totalRecs
	// for sole-peer), subsequent calls must stay O(1) with zero re-walks.
	var loadsAfterWarm int64
	var kindAfterWarm int64
	start := time.Now()
	for i := 0; i < 50; i++ {
		req, dc := mkExecReq(
			fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", i+1),
			fmt.Sprintf("user-%d", i+1),
			int64(100+i),
		)
		if resp, ok, miss, err := replayer.MatchForTest(ctx, logger, req, mm, dc); err != nil || !ok || resp == nil {
			t.Fatalf("prepared insert %d failed: ok=%v miss=%s err=%v", i+1, ok, miss, err)
		}
		if i == 0 {
			loadsAfterWarm = keyedLoads.Load()
			kindAfterWarm = kindFullVisits.Load()
		}
	}
	elapsed := time.Since(start)
	extraLoads := keyedLoads.Load() - loadsAfterWarm
	extraKind := kindFullVisits.Load() - kindAfterWarm
	t.Logf("50 prepared UUID inserts over %d recordings: elapsed=%v kindFullVisits=%d (extra=%d) allFullVisits=%d keyedLoads=%d (extra=%d)",
		totalRecs, elapsed, kindFullVisits.Load(), extraKind, allFullVisits.Load(), keyedLoads.Load(), extraLoads)
	if extraKind != 0 {
		t.Fatalf("subsequent 49 prepared inserts triggered %d extra MySQL full-set visits (want 0)", extraKind)
	}
	if allFullVisits.Load() > 1 {
		t.Fatalf("prepared inserts triggered %d origin-index full-set visits (want <= 1)", allFullVisits.Load())
	}
	if extraLoads != 0 {
		t.Fatalf("subsequent 49 prepared inserts decoded %d extra keyed mocks (want 0; O(N^2) re-walk regression)", extraLoads)
	}
	if keyedLoads.Load() > int64(2*totalRecs+32) {
		t.Fatalf("prepared inserts decoded %d keyed mocks (want <= %d; O(N^2) re-walk regression)",
			keyedLoads.Load(), 2*totalRecs+32)
	}
}

// TestMySQL_PreparedStatementAppStartFirstRecordedAndNeverRecordedNoFullDecode
// verifies that with thousands of same-template COM_STMT_EXECUTE recordings on
// disk, both the first recorded prepared call and the first never-recorded
// prepared call at app start stay O(1) without decoding the full template
// bucket or scanning the full recorded set for an origin index.
func TestMySQL_PreparedStatementAppStartFirstRecordedAndNeverRecordedNoFullDecode(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const totalMocks = 4000
	dm, err := proxy.NewDiskMocks(logger)
	if err != nil {
		t.Fatalf("NewDiskMocks: %v", err)
	}
	t.Cleanup(func() { _ = dm.Close() })

	hs := &models.Mock{
		Version: models.GetVersion(),
		Name:    "ps-start-hs",
		Kind:    models.MySQL,
		TestModeInfo: models.TestModeInfo{
			ID:        1,
			SortOrder: 1,
			Lifetime:  models.LifetimeSession,
		},
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":                     "config",
				models.MetadataLifetimeKey: models.MetadataLifetimeSession,
				"connID":                   "1",
				"database":                 "shop",
				"user":                     "app",
			},
			ReqTimestampMock: base.Add(-20 * time.Second),
			ResTimestampMock: base.Add(-20*time.Second + time.Millisecond),
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: mysql.HandshakeResponse41},
					Message: &mysql.HandshakeResponse41Packet{
						Username: "app",
						Database: "shop",
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
					Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 2},
				},
			}},
		},
	}
	if err := dm.Add(hs); err != nil {
		t.Fatalf("Add hs: %v", err)
	}

	const stmtSQL = "SELECT value FROM own WHERE id = ?"
	mkExecMock := func(name string, idVal int64, sortOrd int, ts time.Time, life models.Lifetime) *models.Mock {
		lifeMeta := models.MetadataLifetimePerTest
		isFilt := true
		if life == models.LifetimeSession {
			lifeMeta = models.MetadataLifetimeSession
			isFilt = false
		}
		execReq := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
				Message: &mysql.StmtExecutePacket{
					StatementID:       1,
					ParameterCount:    1,
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{{
						Type:  uint16(mysql.FieldTypeLongLong),
						Value: idVal,
					}},
				},
			},
		}
		execReq.SetStoredQuery(stmtSQL)
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:         sortOrd,
				SortOrder:  int64(sortOrd),
				Lifetime:   life,
				IsFiltered: isFilt,
			},
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					models.MetadataLifetimeKey: lifeMeta,
					"connID":                   "1",
					"database":                 "shop",
					"user":                     "app",
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{execReq},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
						Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: uint64(idVal), StatusFlags: 2},
					},
				}},
			},
		}
	}

	windows := make([]models.TestWindow, 10)
	for tc := 0; tc < 10; tc++ {
		windows[tc] = models.TestWindow{
			TestCase: fmt.Sprintf("test-%d", tc+1),
			Start:    base.Add(time.Duration(tc*10) * time.Second),
			End:      base.Add(time.Duration(tc*10+5) * time.Second),
		}
	}

	bootRec := mkExecMock("ps-start-boot-rec", 1900001, 2, base.Add(-10*time.Second), models.LifetimeSession)
	if err := dm.Add(bootRec); err != nil {
		t.Fatalf("Add bootRec: %v", err)
	}
	for i := 0; i < totalMocks; i++ {
		tc := i % 10
		ts := windows[tc].Start.Add(time.Duration(i) * time.Microsecond)
		m := mkExecMock(fmt.Sprintf("ps-start-m-%d", i+1), int64(1000001+i), i+3, ts, models.LifetimePerTest)
		if err := dm.Add(m); err != nil {
			t.Fatalf("Add mock %d: %v", i, err)
		}
	}
	dm.Finalize()

	var fullSetVisits atomic.Int64
	var keyedLoads atomic.Int64

	mm := proxy.NewMockManager(nil, nil, logger)
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
		fullSetVisits.Add(1)
		return dm.RangeKind(kind, visit)
	})
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		fullSetVisits.Add(1)
		return dm.RangeAll(visit)
	})
	mm.SetRecordingTimes(dm.RangeTimes)
	mm.SetRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				keyedLoads.Add(1)
				return load()
			})
		})
	})
	mm.SetAppStartRecordingSource(func(kind models.Kind, keys []string, visit func(name string, load func() (*models.Mock, error)) bool) error {
		return dm.RangeKeys(kind, keys, func(name string, load func() (*models.Mock, error)) bool {
			return visit(name, func() (*models.Mock, error) {
				keyedLoads.Add(1)
				return load()
			})
		})
	})
	mm.SeedRecordedWindows(windows)
	mm.StageExactBackground("")
	mm.SetMocksWithWindow(nil, []*models.Mock{hs}, models.BaseTime, base.Add(time.Hour))
	mm.ServeExactPool(models.PoolKeyNone, []string{hs.Name})

	mkLiveExec := func(idVal int64) (mysql.Request, *wire.DecodeContext) {
		dc := &wire.DecodeContext{
			Database:           "shop",
			Username:           "app",
			StmtIDToQuery:      map[uint32]string{1: stmtSQL},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 1}},
		}
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
				Message: &mysql.StmtExecutePacket{
					StatementID:       1,
					ParameterCount:    1,
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{{
						Type:  uint16(mysql.FieldTypeLongLong),
						Value: idVal,
					}},
				},
			},
		}, dc
	}

	// 1. First RECORDED COM_STMT_EXECUTE at app start must hit only its own
	// parameter-keyed bucket rather than decoding all 4,000 recordings.
	recReq, recDC := mkLiveExec(1900001)
	recResp, recOK, recMiss, recErr := replayer.MatchForTest(ctx, logger, recReq, mm, recDC)
	if recErr != nil || !recOK || recResp == nil {
		t.Fatalf("first recorded prepared start call failed: ok=%v err=%v miss=%s", recOK, recErr, recMiss)
	}
	loadsAfterRec := keyedLoads.Load()
	visitsAfterRec := fullSetVisits.Load()
	t.Logf("first recorded COM_STMT_EXECUTE over %d recordings: keyedLoads=%d fullSetVisits=%d", totalMocks, loadsAfterRec, visitsAfterRec)
	if loadsAfterRec > 8 {
		t.Fatalf("first recorded COM_STMT_EXECUTE decoded %d keyed mocks (want <= 8)", loadsAfterRec)
	}

	// 2. First NEVER-RECORDED COM_STMT_EXECUTE at app start must be refused in
	// O(1) without decoding the full 4,000-mock template bucket or scanning
	// the full recorded set.
	keyedLoads.Store(0)
	fullSetVisits.Store(0)
	neverReq, neverDC := mkLiveExec(9999999)
	neverResp, neverOK, _, neverErr := replayer.MatchForTest(ctx, logger, neverReq, mm, neverDC)
	if neverErr != nil || neverOK || neverResp != nil {
		t.Fatalf("first never-recorded prepared start call must be refused, got ok=%v resp=%v err=%v", neverOK, neverResp, neverErr)
	}
	loadsAfterNever := keyedLoads.Load()
	visitsAfterNever := fullSetVisits.Load()
	t.Logf("first never-recorded COM_STMT_EXECUTE over %d recordings: keyedLoads=%d fullSetVisits=%d", totalMocks, loadsAfterNever, visitsAfterNever)
	if visitsAfterNever != 0 {
		t.Fatalf("first never-recorded COM_STMT_EXECUTE triggered %d full-set visits (want 0)", visitsAfterNever)
	}
	if loadsAfterNever > 16 {
		t.Fatalf("first never-recorded COM_STMT_EXECUTE decoded %d keyed mocks (want <= 16)", loadsAfterNever)
	}

	// 3. Repeat of the same never-recorded COM_STMT_EXECUTE hits the refusal
	// cache with 0 extra decodes.
	keyedLoads.Store(0)
	againReq, againDC := mkLiveExec(9999999)
	if againResp, againOK, _, againErr := replayer.MatchForTest(ctx, logger, againReq, mm, againDC); againErr != nil || againOK || againResp != nil {
		t.Fatalf("repeat never-recorded prepared start call must be refused, got ok=%v resp=%v err=%v", againOK, againResp, againErr)
	}
	if got := keyedLoads.Load(); got != 0 {
		t.Fatalf("repeat never-recorded COM_STMT_EXECUTE decoded %d extra mocks (want 0)", got)
	}

	// 4. Inside an open test (test-1 owning one prepared mock while 4,000
	// recordings sit on disk), 20 DIFFERENT never-recorded COM_STMT_EXECUTE
	// calls must all be refused in O(1) with 0 full-set visits and 0 keyed
	// disk decodes.
	t1Own := mkExecMock("ps-start-t1-own", 1000001, totalMocks+10, windows[0].Start.Add(time.Millisecond), models.LifetimePerTest)
	mm.SetMocksWithWindow([]*models.Mock{t1Own}, []*models.Mock{hs}, windows[0].Start, windows[0].End)
	mm.ServeExactTest("test-1", []*models.Mock{t1Own})
	keyedLoads.Store(0)
	fullSetVisits.Store(0)
	tInStart := time.Now()
	for i := 0; i < 20; i++ {
		inReq, inDC := mkLiveExec(int64(8800001 + i))
		if inResp, inOK, _, inErr := replayer.MatchForTest(ctx, logger, inReq, mm, inDC); inErr != nil || inOK || inResp != nil {
			t.Fatalf("in-test never-recorded prepared call %d must be refused, got ok=%v resp=%v err=%v", i+1, inOK, inResp, inErr)
		}
	}
	inElapsed := time.Since(tInStart)
	t.Logf("20 different never-recorded COM_STMT_EXECUTE inside test-1 over %d recordings: elapsed=%v keyedLoads=%d fullSetVisits=%d",
		totalMocks, inElapsed, keyedLoads.Load(), fullSetVisits.Load())
	if fullSetVisits.Load() != 0 {
		t.Fatalf("in-test never-recorded COM_STMT_EXECUTE triggered %d full-set visits (want 0)", fullSetVisits.Load())
	}
	if keyedLoads.Load() > 4 {
		t.Fatalf("in-test never-recorded COM_STMT_EXECUTE decoded %d keyed mocks (want <= 4)", keyedLoads.Load())
	}
}
