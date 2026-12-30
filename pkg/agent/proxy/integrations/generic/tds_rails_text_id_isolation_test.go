package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"testing"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func buildTDSRailsSQLBatch(status byte, sql string) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)
	u := utf16.Encode([]rune(sql))
	sqlBytes := make([]byte, len(u)*2)
	for i, r := range u {
		binary.LittleEndian.PutUint16(sqlBytes[i*2:], r)
	}
	payload := append(allHdr, sqlBytes...)
	hdr := make([]byte, 8)
	hdr[0] = 0x01 // SQL_BATCH
	hdr[1] = status
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(payload)))
	hdr[6] = 1
	return append(hdr, payload...)
}

func buildTDSSpExecuteSQLNamedRPC(status byte, stmt, paramDecl, paramName, paramVal string) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)

	encodeNamedNVarChar := func(name, val string) []byte {
		var b []byte
		nu := utf16.Encode([]rune(name))
		b = append(b, byte(len(nu)))
		for _, r := range nu {
			b = binary.LittleEndian.AppendUint16(b, r)
		}
		b = append(b, 0x00) // status flags
		b = append(b, 0xE7) // NVARCHARTYPE
		vu := utf16.Encode([]rune(val))
		vBytes := make([]byte, len(vu)*2)
		for i, r := range vu {
			binary.LittleEndian.PutUint16(vBytes[i*2:], r)
		}
		b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
		b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34) // collation
		b = binary.LittleEndian.AppendUint16(b, uint16(len(vBytes)))
		b = append(b, vBytes...)
		return b
	}

	var body []byte
	body = append(body, allHdr...)
	body = append(body, mkCand2RPCProcHeader(10)...) // sp_executesql
	body = append(body, encodeNamedNVarChar("", stmt)...)
	body = append(body, encodeNamedNVarChar("", paramDecl)...)
	body = append(body, encodeNamedNVarChar(paramName, paramVal)...)

	hdr := make([]byte, 8)
	hdr[0] = 0x03 // RPC Request
	hdr[1] = status
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
	hdr[6] = 1
	return append(hdr, body...)
}

func makeTDSGenericMock(name string, req, resp []byte, at time.Time, meta map[string]string, lt models.Lifetime) *models.Mock {
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(2 * time.Millisecond),
			GenericRequests: []models.Payload{{
				Origin:  models.FromClient,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
			}},
			GenericResponses: []models.Payload{{
				Origin:  models.FromServer,
				Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}},
			}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: lt == models.LifetimePerTest && meta["type"] != "config",
			Lifetime:   lt,
		},
	}
}

// TestGeneric_TDSRailsAndRPCTextIDIsolation verifies that an unrecorded text
// account ID (U11) in MS-TDS sp_executesql SELECTs (both Rails 0x01 SQL_BATCH
// with @0 = N'U11' and 0x03 RPC with @p1 = N'U11') never receives a recorded
// U7 row across:
//   - inside another test (with mock-3 mapped to test-1 and metadata.type=config,
//     both unused and already spent, under default and proven modes);
//   - inside a test when mock-3 is an unowned startup/background recording
//     (unused and spent);
//   - in the gap between tests (OutsideTestView / ServeExactPool after test-1,
//     where the outside second-look path also runs),
//
// while exact U7 requests continue to be served in every position.
func TestGeneric_TDSRailsAndRPCTextIDIsolation(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	liveAt := recAt.Add(time.Hour)

	const (
		railsU7SQL  = "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 nvarchar(4000)', @0 = N'U7'"
		railsU11SQL = "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 nvarchar(4000)', @0 = N'U11'"
		rpcStmt     = "SELECT id, owner, balance FROM uaccounts WHERE id = @p1"
	)

	// status=0x09 = EOM | RESETCONNECTION (as emitted by go-mssqldb / TinyTDS).
	forms := []struct {
		name   string
		reqU7  []byte
		reqU11 []byte
	}{
		{
			name:   "rails_0x01_batch_at0",
			reqU7:  buildTDSRailsSQLBatch(0x09, railsU7SQL),
			reqU11: buildTDSRailsSQLBatch(0x09, railsU11SQL),
		},
		{
			name:   "rpc_0x03_sp_executesql_atp1",
			reqU7:  buildTDSSpExecuteSQLNamedRPC(0x09, rpcStmt, "@p1 nvarchar(2)", "@p1", "U7"),
			reqU11: buildTDSSpExecuteSQLNamedRPC(0x09, rpcStmt, "@p1 nvarchar(3)", "@p1", "U11"),
		},
	}

	respU7 := []byte("U7_CUSTOMER_07_700")
	respB64 := base64.StdEncoding.EncodeToString(respU7)

	for _, form := range forms {
		for _, proven := range []string{"", "1"} {
			modeLabel := "default"
			if proven == "1" {
				modeLabel = "proven"
			}

			t.Run(fmt.Sprintf("%s/%s/in_test2_mapped_to_test1_config_perTest", form.name, modeLabel), func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", proven)
				meta := map[string]string{
					"connID":   "0",
					"destAddr": "127.0.0.1:1433",
					"lifetime": "perTest",
					"type":     "config",
				}
				mU7 := makeTDSGenericMock("mock-3", form.reqU7, respU7, recAt, meta, models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
				mm.SetColdCacheOwnersWithSource(map[string]string{mU7.Name: "get-item-by-id-1"}, nil, nil, false, true)
				mm.SetMocksWithWindow(nil, []*models.Mock{mU7}, models.BaseTime, recAt.Add(2*time.Hour))
				mm.ServeExactBackground("", []string{mU7.Name}, nil)
				mm.ServeExactTest("get-item-by-id-2", nil)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				// Unused mock-3: U11 in test-2 must be refused.
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU11}, mm); err == nil && ok {
					t.Fatalf("unused mapped config mock-3: U11 in test-2 got U7 row %+v", resp)
				}
				// Exact U7 must still succeed.
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU7}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != respB64 {
					t.Fatalf("exact U7 must serve: ok=%v err=%v resp=%+v", ok, err, resp)
				}
				// Already-spent mock-3: U11 in test-2 must still be refused.
				if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU11}, mm); err2 == nil && ok2 {
					t.Fatalf("spent mapped config mock-3: U11 in test-2 got U7 row %+v", resp2)
				}
			})

			t.Run(fmt.Sprintf("%s/%s/in_test2_unowned_background", form.name, modeLabel), func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", proven)
				meta := map[string]string{
					"connID":   "0",
					"destAddr": "127.0.0.1:1433",
					"lifetime": "session",
					"type":     "config",
				}
				mU7 := makeTDSGenericMock("mock-bg-u7", form.reqU7, respU7, recAt, meta, models.LifetimeSession)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
				mm.SetMocksWithWindow(nil, []*models.Mock{mU7}, models.BaseTime, recAt.Add(2*time.Hour))
				mm.ServeExactBackground("", []string{mU7.Name}, nil)
				mm.ServeExactTest("get-item-by-id-2", nil)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU11}, mm); err == nil && ok {
					t.Fatalf("unused unowned bg mock: U11 in test-2 got U7 row %+v", resp)
				}
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU7}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != respB64 {
					t.Fatalf("exact U7 must serve: ok=%v err=%v resp=%+v", ok, err, resp)
				}
				if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU11}, mm); err2 == nil && ok2 {
					t.Fatalf("spent unowned bg mock: U11 in test-2 got U7 row %+v", resp2)
				}
			})

			t.Run(fmt.Sprintf("%s/%s/gap_between_tests_after_test1", form.name, modeLabel), func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", proven)
				meta := map[string]string{
					"connID":   "0",
					"destAddr": "127.0.0.1:1433",
					"lifetime": "perTest",
					"type":     "config",
				}
				mU7 := makeTDSGenericMock("mock-3", form.reqU7, respU7, recAt, meta, models.LifetimePerTest)

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					cp := mU7.DeepCopy()
					visit(cp.Name, func() (*models.Mock, error) { return cp, nil })
					return nil
				})
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
				mm.SetColdCacheOwnersWithSource(map[string]string{mU7.Name: "get-item-by-id-1"}, nil, nil, false, true)
				mm.SetMocksWithWindow(nil, []*models.Mock{mU7}, models.BaseTime, recAt.Add(2*time.Hour))
				mm.ServeExactBackground("", []string{mU7.Name}, nil)
				// Run test-1 first so the subsequent ServeExactPool is an
				// ordinary between-test gap (not pre-first-test app start).
				mm.ServeExactTest("get-item-by-id-1", nil)
				mm.ServeExactPool("gap-after-t1", []string{mU7.Name})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				// Unused mock-3 in gap: U11 must be refused (neither dynamicval
				// nor outsideRuleASecondLook may return U7's row).
				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU11}, mm); err == nil && ok {
					t.Fatalf("gap after test-1 (unused): U11 got U7 row %+v", resp)
				}
				// Exact U7 in gap must still succeed.
				ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU7}, mm)
				if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != respB64 {
					t.Fatalf("exact U7 in gap must serve: ok=%v err=%v resp=%+v", ok, err, resp)
				}
				// Spent mock-3 in gap: U11 must still be refused.
				if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{form.reqU11}, mm); err2 == nil && ok2 {
					t.Fatalf("gap after test-1 (spent): U11 got U7 row %+v", resp2)
				}
			})
		}
	}

	t.Run("gap_numeric_id_7_vs_9_refused_and_moved_timestamp_served", func(t *testing.T) {
		for _, proven := range []string{"", "1"} {
			modeLabel := "default"
			if proven == "1" {
				modeLabel = "proven"
			}
			t.Run(modeLabel, func(t *testing.T) {
				t.Setenv("KEPLOY_PROVEN", proven)
				reqNum7 := buildTDSRailsSQLBatch(0x09, "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 int', @0 = 7")
				reqNum8 := buildTDSRailsSQLBatch(0x09, "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 int', @0 = 8")
				reqNum9 := buildTDSRailsSQLBatch(0x09, "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[id] = @0', N'@0 int', @0 = 9")
				reqTSRec := buildTDSRailsSQLBatch(0x09, "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[updated_at] >= @0', N'@0 nvarchar(4000)', @0 = N'2026-12-26T10:00:00Z'")
				reqTSLive := buildTDSRailsSQLBatch(0x09, "EXEC sp_executesql N'SELECT [uaccounts].* FROM [uaccounts] WHERE [uaccounts].[updated_at] >= @0', N'@0 nvarchar(4000)', @0 = N'2026-12-26T11:00:00Z'")

				meta := map[string]string{"connID": "0", "destAddr": "127.0.0.1:1433", "lifetime": "session", "type": "config"}
				mNum7 := makeTDSGenericMock("mock-num-7", reqNum7, []byte("ROW_7"), recAt, meta, models.LifetimeSession)
				mNum8 := makeTDSGenericMock("mock-num-8", reqNum8, []byte("ROW_8"), recAt.Add(time.Second), meta, models.LifetimeSession)
				mTS := makeTDSGenericMock("mock-ts", reqTSRec, []byte("ROW_TS"), recAt, meta, models.LifetimeSession)
				tsRespB64 := base64.StdEncoding.EncodeToString([]byte("ROW_TS"))

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				allRec := []*models.Mock{mNum7, mNum8, mTS}
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, m := range allRec {
						cp := m.DeepCopy()
						if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
							break
						}
					}
					return nil
				})
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveAt, true })
				mm.SetMocksWithWindow(nil, allRec, models.BaseTime, recAt.Add(2*time.Hour))
				mm.ServeExactBackground("", []string{mNum7.Name, mNum8.Name, mTS.Name}, nil)
				mm.ServeExactTest("get-item-by-id-1", nil)
				mm.ServeExactPool("gap-after-t1", []string{mNum7.Name, mNum8.Name, mTS.Name})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)

				if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqNum9}, mm); err == nil && ok {
					t.Fatalf("gap after test-1: numeric id 9 must not receive id 7 row %+v", resp)
				}
				okTS, respTS, errTS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqTSLive}, mm)
				if errTS != nil || !okTS || len(respTS) == 0 || respTS[0].Message[0].Data != tsRespB64 {
					t.Fatalf("gap after test-1: moved timestamp query must still serve: ok=%v err=%v resp=%+v", okTS, errTS, respTS)
				}
			})
		}
	})
}
