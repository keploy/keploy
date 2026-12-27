package replayer_test

import (
	"context"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_SkipLockedEmptyPollRepeatsAndOneRowSingleServe pins B1 through the
// real MySQL replayer (replayer.MatchForTest) with perTest recordings matching
// mysql/recorder/lifetime.go:
//   - An empty Solid Queue SKIP LOCKED poll (0 rows, text or prepared) is NOT
//     a message delivery and must keep answering across start-up, pause 1,
//     test 1 (2x), pause 2, and test 2 (2x) in both M0 (exact=false) and M1
//     (exact=true).
//   - A 1-row Solid Queue SKIP LOCKED poll IS a message delivery and must be
//     served once across an omitted test and a pause in either order (M1).
func TestMySQL_SkipLockedEmptyPollRepeatsAndOneRowSingleServe(t *testing.T) {
	ctx := context.Background()
	recBase := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const lockTextSQL = "SELECT id FROM solid_queue_ready_executions ORDER BY id LIMIT 3 FOR UPDATE SKIP LOCKED"
	const lockPrepSQL = "SELECT id FROM solid_queue_ready_executions WHERE queue_name = ? LIMIT 3 FOR UPDATE SKIP LOCKED"

	mkReq := func(prepared bool) mysql.Request {
		if prepared {
			req := mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 40}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						ParameterCount:    1,
						NullBitmap:        []byte{0},
						NewParamsBindFlag: 1,
						Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "default"}},
					},
				},
			}
			req.SetStoredQuery(lockPrepSQL)
			return req
		}
		return mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(lockTextSQL) + 1)}, Type: "COM_QUERY"},
				Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: lockTextSQL},
			},
		}
	}

	mkResp := func(prepared bool, payload string, withRow bool) mysql.Response {
		if prepared {
			rs := &mysql.BinaryProtocolResultSet{
				ColumnCount: 1,
				Columns:     []*mysql.ColumnDefinition41{{Name: "id"}},
			}
			if withRow {
				rs.Rows = []*mysql.BinaryRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}}
			}
			return mysql.Response{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "BinaryProtocolResultSet"},
					Message: rs,
				},
				Payload: payload,
			}
		}
		rs := &mysql.TextResultSet{
			ColumnCount: 1,
			Columns:     []*mysql.ColumnDefinition41{{Name: "id"}},
		}
		if withRow {
			rs.Rows = []*mysql.TextRow{{Values: []mysql.ColumnEntry{{Name: "id", Value: "job-1"}}}}
		}
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 16, SequenceID: 1}, Type: "TextResultSet"},
				Message: rs,
			},
			Payload: payload,
		}
	}

	mkPerTestMock := func(name string, prepared bool, withRow bool, payload string) *models.Mock {
		meta := map[string]string{
			"type":     "mocks",
			"connID":   "c-solid-queue",
			"lifetime": models.MetadataLifetimePerTest,
		}
		if prepared {
			meta["requestOperation"] = "COM_STMT_EXECUTE"
			meta["statementQuery"] = lockPrepSQL
		} else {
			meta["requestOperation"] = "COM_QUERY"
		}
		m := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			TestModeInfo: models.TestModeInfo{
				ID:         1,
				SortOrder:  1,
				IsFiltered: true,
			},
			Spec: models.MockSpec{
				Metadata:         meta,
				ReqTimestampMock: recBase,
				ResTimestampMock: recBase.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{mkReq(prepared)},
				MySQLResponses:   []mysql.Response{mkResp(prepared, payload, withRow)},
			},
		}
		m.DeriveLifetime()
		return m
	}

	modes := []struct {
		name  string
		exact bool
	}{
		{name: "M0_legacy", exact: false},
		{name: "M1_exact", exact: true},
	}

	for _, prepared := range []bool{false, true} {
		protoName := "COM_QUERY"
		var dc *wire.DecodeContext
		if prepared {
			protoName = "COM_STMT_EXECUTE"
			dc = &wire.DecodeContext{StmtIDToQuery: map[uint32]string{1: lockPrepSQL}}
		}

		for _, mode := range modes {
			t.Run("empty_poll_repeats/"+protoName+"/"+mode.name, func(t *testing.T) {
				payload := "empty-" + protoName + "-" + mode.name
				poll := mkPerTestMock("sq-empty-"+protoName+"-"+mode.name, prepared, false, payload)
				if models.IsMessageDelivery(poll) {
					t.Fatalf("empty %s SKIP LOCKED poll must not be classified as IsMessageDelivery", protoName)
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(func() { mm.Close() })
				mm.SetExactMatching(mode.exact)

				winStart := recBase.Add(10 * time.Second)
				winEnd := recBase.Add(20 * time.Second)
				if mode.exact {
					mm.SetMocksWithWindow([]*models.Mock{poll}, nil, models.BaseTime, winStart)
					mm.SeedRecordedWindows([]models.TestWindow{{Start: winStart, End: winEnd}})
					mm.SetPoolNames([]string{poll.Name})
					mm.ServeExactWorker([]string{poll.Name})
					mm.ServeExactPool("startup", []string{poll.Name})
				} else {
					mm.SetMocksWithWindow(nil, []*models.Mock{poll}, models.BaseTime, winStart)
				}

				// 1. Start-up poll (outside test).
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err != nil || !ok || r == nil || r.Payload != payload {
					t.Fatalf("startup poll: ok=%v err=%v miss=%s", ok, err, miss)
				}

				if !mode.exact {
					// In M0 (legacy mockmanager), startup-used non-delivery mocks
					// are saved in startupRestorable and restored automatically on
					// every subsequent test staging (even with empty window mocks).
					// On untouched 248442e8fd, B1 marks empty SKIP LOCKED as a
					// delivery so DeleteFilteredMock skips startupRestorable and
					// every later staging fails with no_mocks.
					for stage := 1; stage <= 3; stage++ {
						sStart := winStart.Add(time.Duration(stage-1) * 15 * time.Second)
						sEnd := sStart.Add(10 * time.Second)
						mm.SetFilteredMocksWithWindow(nil, sStart, sEnd)
						if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err != nil || !ok || r == nil || r.Payload != payload {
							t.Fatalf("M0 stage %d poll: ok=%v err=%v miss=%s", stage, ok, err, miss)
						}
					}
					return
				}

				// 2. Test 1 opens and polls twice (M1 exact serving).
				mm.ServeExactTest("T1", nil)
				for call := 1; call <= 2; call++ {
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err != nil || !ok || r == nil || r.Payload != payload {
						t.Fatalf("T1 poll %d: ok=%v err=%v miss=%s", call, ok, err, miss)
					}
				}

				// 3. Pause 1 between tests.
				mm.ServeExactPool("gap-1", []string{poll.Name})
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err != nil || !ok || r == nil || r.Payload != payload {
					t.Fatalf("gap-1 poll: ok=%v err=%v miss=%s", ok, err, miss)
				}

				// 4. Test 2 opens and polls twice.
				mm.ServeExactTest("T2", nil)
				for call := 1; call <= 2; call++ {
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err != nil || !ok || r == nil || r.Payload != payload {
						t.Fatalf("T2 poll %d: ok=%v err=%v miss=%s", call, ok, err, miss)
					}
				}

				// 5. Pause 2 after test 2.
				mm.ServeExactPool("gap-2", []string{poll.Name})
				if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err != nil || !ok || r == nil || r.Payload != payload {
					t.Fatalf("gap-2 poll: ok=%v err=%v miss=%s", ok, err, miss)
				}
			})
		}

		// 1-row SKIP LOCKED stays single-use through the real MySQL replayer.
		t.Run("one_row_single_serve/"+protoName+"/test_first_then_pause", func(t *testing.T) {
			payload := "job-row-" + protoName
			job := mkPerTestMock("sq-job-tfp-"+protoName, prepared, true, payload)
			if !models.IsMessageDelivery(job) {
				t.Fatalf("1-row %s SKIP LOCKED must satisfy IsMessageDelivery", protoName)
			}
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow([]*models.Mock{job}, nil, models.BaseTime, recBase.Add(10*time.Second))
			mm.SetPoolNames([]string{job.Name})
			mm.ServeExactPool(models.PoolKeyNone, []string{job.Name})

			// Left-out test claims the 1-row job through real MatchForTest.
			mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{job})
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc)
			if err != nil || !ok || r == nil || r.Payload != payload {
				t.Fatalf("omitted-1 claim: ok=%v err=%v miss=%s", ok, err, miss)
			}

			// Subsequent pause must NOT re-serve the claimed job.
			mm.ServeExactPool(models.PoolKeyNone, []string{job.Name})
			if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err2 != nil || ok2 || r2 != nil {
				t.Fatalf("pause after omitted-1 claim must refuse 1-row SKIP LOCKED job, got ok=%v err=%v", ok2, err2)
			}
		})

		t.Run("one_row_single_serve/"+protoName+"/pause_first_then_test", func(t *testing.T) {
			payload := "job-row-pft-" + protoName
			job := mkPerTestMock("sq-job-pft-"+protoName, prepared, true, payload)
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetMocksWithWindow([]*models.Mock{job}, nil, models.BaseTime, recBase.Add(10*time.Second))
			mm.SetPoolNames([]string{job.Name})
			mm.ServeExactPool(models.PoolKeyNone, []string{job.Name})

			// Pause consumes the 1-row job through real MatchForTest.
			r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc)
			if err != nil || !ok || r == nil || r.Payload != payload {
				t.Fatalf("pause claim: ok=%v err=%v miss=%s", ok, err, miss)
			}

			// Subsequent omitted test must NOT re-serve the pause-consumed job.
			mm.ServeExactTestConcurrent("omitted-1", nil, []*models.Mock{job})
			if r2, ok2, _, err2 := replayer.MatchForTest(ctx, zap.NewNop(), mkReq(prepared), mm, dc); err2 != nil || ok2 || r2 != nil {
				t.Fatalf("omitted-1 after pause claim must refuse 1-row SKIP LOCKED job, got ok=%v err=%v", ok2, err2)
			}
		})
	}
}
