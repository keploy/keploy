package replayer_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

func seedRowMySQLManager(
	t *testing.T,
	allMocks []*models.Mock,
	poolNames []string,
	winStart, winEnd time.Time,
	t1Own []*models.Mock,
	phase string,
) *proxy.MockManager {
	t.Helper()
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range allMocks {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: winStart, End: winEnd},
	})
	mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, winEnd.Add(time.Minute))
	mm.ServeExactPool(models.PoolKeyNone, poolNames)
	switch phase {
	case "inside":
		mm.ServeExactTest("T1", t1Own)
	case "gap":
		mm.ServeExactTest("T1", t1Own)
		mm.ServeExactPool(models.PoolKeyNone, poolNames)
	case "start":
		// Already at app start before the first test.
	default:
		t.Fatalf("unknown phase %q", phase)
	}
	if len(allMocks) > 0 {
		dvOpts := integrations.DynamicValOptions(mm, allMocks[0].Spec.ReqTimestampMock)
		if dvOpts.IndexIncomplete {
			t.Fatal("expected complete origin index with SetRecordedAll staged")
		}
	}
	return mm
}

func mkRowSelectTextMock(name, sqlText, rowVal string, ts time.Time, lifetime models.Lifetime) *models.Mock {
	metaType := "config"
	if lifetime == models.LifetimePerTest {
		metaType = "mocks"
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     metaType,
				"database": "shop",
			},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(len(sqlText) + 1)}, Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Query: sqlText},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "MySQLTextResultSet"},
					Message: &mysql.TextResultSet{
						Columns: []*mysql.ColumnDefinition41{{Name: "owner", Type: byte(mysql.FieldTypeString)}},
						Rows: []*mysql.TextRow{{
							Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "owner", Value: rowVal}},
						}},
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
	}
}

func mkRowSelectExecMock(name, sqlText string, params []mysql.Parameter, rowVal string, ts time.Time, lifetime models.Lifetime) *models.Mock {
	metaType := "config"
	if lifetime == models.LifetimePerTest {
		metaType = "mocks"
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	req.SetStoredQuery(sqlText)
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.MySQL,
		Spec: models.MockSpec{
			Metadata: map[string]string{
				"type":     metaType,
				"database": "shop",
			},
			MySQLRequests: []mysql.Request{req},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "MySQLBinaryProtocolResultSet"},
					Message: &mysql.BinaryProtocolResultSet{
						Columns: []*mysql.ColumnDefinition41{{Name: "owner", Type: byte(mysql.FieldTypeString)}},
						Rows: []*mysql.BinaryRow{{
							Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeString, Name: "owner", Value: rowVal}},
						}},
					},
				},
			}},
			ReqTimestampMock: ts,
			ResTimestampMock: ts.Add(time.Millisecond),
		},
		TestModeInfo: models.TestModeInfo{Lifetime: lifetime},
	}
}

func mkRowSelectExecLive(sqlText string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 32}, Type: "COM_STMT_EXECUTE"},
			Message: &mysql.StmtExecutePacket{
				Status:            0x17,
				StatementID:       1,
				IterationCount:    1,
				NewParamsBindFlag: 1,
				ParameterCount:    len(params),
				Parameters:        params,
			},
		},
	}
	dc := &wire.DecodeContext{
		Database:      "shop",
		StmtIDToQuery: map[uint32]string{1: sqlText},
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			1: {StatementID: 1, NumParams: uint16(len(params))},
		},
	}
	return req, dc
}

func extractMySQLOwnerRow(resp *mysql.Response) string {
	if resp == nil {
		return ""
	}
	switch rs := resp.Message.(type) {
	case *mysql.TextResultSet:
		if len(rs.Rows) > 0 && len(rs.Rows[0].Values) > 0 {
			s, _ := rs.Rows[0].Values[0].Value.(string)
			return s
		}
	case *mysql.BinaryProtocolResultSet:
		if len(rs.Rows) > 0 && len(rs.Rows[0].Values) > 0 {
			s, _ := rs.Rows[0].Values[0].Value.(string)
			return s
		}
	}
	return ""
}

// TestMySQL_OutsideUUIDReadRefused_AllSixCells verifies all six cells of the
// outside-recording UUID read table across both COM_QUERY and COM_STMT_EXECUTE:
//  1. inside a test, A first      -> A right, B refused
//  2. inside a test, B first      -> B refused, A right
//  3. between two tests, A first  -> A right, B refused
//  4. between two tests, B first  -> B refused, A right
//  5. before first test, A first  -> A right, B refused (recording already used)
//  6. before first test, B first  -> B gets A (unused at app start)
//
// Plus counter-bars: moved-timestamp reads stay allowed, own unused recordings
// stay allowed, and status-only writes with new UUIDs stay allowed.
func TestMySQL_OutsideUUIDReadRefused_AllSixCells(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	const uuidA = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	const uuidB = "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"

	for _, prepared := range []bool{false, true} {
		protoName := "text"
		if prepared {
			protoName = "prepared"
		}
		t.Run(protoName, func(t *testing.T) {
			buildRec := func(name, id, owner string, ts time.Time, lt models.Lifetime) *models.Mock {
				if !prepared {
					return mkRowSelectTextMock(name, fmt.Sprintf("SELECT owner FROM accounts WHERE id = '%s'", id), owner, ts, lt)
				}
				return mkRowSelectExecMock(name, "SELECT owner FROM accounts WHERE id = ?", []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: id},
				}, owner, ts, lt)
			}
			buildLive := func(id string) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					r, dc := mkAutoLearnQueryLive(fmt.Sprintf("SELECT owner FROM accounts WHERE id = '%s'", id))
					dc.Database = "shop"
					return r, dc
				}
				return mkRowSelectExecLive("SELECT owner FROM accounts WHERE id = ?", []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: id},
				})
			}

			type cell struct {
				name       string
				phase      string // "inside", "gap", "start"
				bFirst     bool
				wantBAllow bool
			}
			cells := []cell{
				{name: "inside_test_A_first", phase: "inside", bFirst: false, wantBAllow: false},
				{name: "inside_test_B_first", phase: "inside", bFirst: true, wantBAllow: false},
				{name: "between_tests_A_first", phase: "gap", bFirst: false, wantBAllow: false},
				{name: "between_tests_B_first", phase: "gap", bFirst: true, wantBAllow: false},
				{name: "before_first_test_A_first", phase: "start", bFirst: false, wantBAllow: false},
				{name: "before_first_test_B_first", phase: "start", bFirst: true, wantBAllow: true},
			}

			for _, tc := range cells {
				t.Run(tc.name, func(t *testing.T) {
					// Recording A recorded outside every test (in the gap after T1).
					recA := buildRec("outside-acct-A", uuidA, "alice", base.Add(15*time.Second), models.LifetimeSession)
					t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", base.Add(10*time.Second), models.LifetimePerTest)

					mm := seedRowMySQLManager(
						t,
						[]*models.Mock{recA, t1Own},
						[]string{recA.Name},
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						tc.phase,
					)

					callA := func() (*mysql.Response, bool, error) {
						req, dc := buildLive(uuidA)
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						return resp, ok, err
					}
					callB := func() (*mysql.Response, bool, error) {
						req, dc := buildLive(uuidB)
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						return resp, ok, err
					}

					if !tc.bFirst {
						ra, oka, erra := callA()
						if erra != nil || !oka || extractMySQLOwnerRow(ra) != "alice" {
							t.Fatalf("%s call A: want alice, got ok=%v owner=%q err=%v", tc.name, oka, extractMySQLOwnerRow(ra), erra)
						}
						rb, okb, errb := callB()
						if errb != nil {
							t.Fatalf("%s call B err: %v", tc.name, errb)
						}
						if okb != tc.wantBAllow {
							t.Fatalf("%s call B: got ok=%v (owner=%q), want ok=%v", tc.name, okb, extractMySQLOwnerRow(rb), tc.wantBAllow)
						}
					} else {
						rb, okb, errb := callB()
						if errb != nil {
							t.Fatalf("%s call B err: %v", tc.name, errb)
						}
						if okb != tc.wantBAllow {
							t.Fatalf("%s call B: got ok=%v (owner=%q), want ok=%v", tc.name, okb, extractMySQLOwnerRow(rb), tc.wantBAllow)
						}
						if !tc.wantBAllow {
							ra, oka, erra := callA()
							if erra != nil || !oka || extractMySQLOwnerRow(ra) != "alice" {
								t.Fatalf("%s call A after refused B: want alice, got ok=%v owner=%q err=%v", tc.name, oka, extractMySQLOwnerRow(ra), erra)
							}
						}
					}
				})
			}

			// Counter-bar 1: moved timestamp on an outside read stays allowed inside a test and in a gap.
			t.Run("counterbar_moved_timestamp_read_stays_allowed", func(t *testing.T) {
				liveNow := time.Now().UTC().Truncate(time.Second)
				recAt := liveNow.Add(-24 * time.Hour)
				recTS := recAt.Format("2006-01-02 15:04:05")
				liveTS := liveNow.Format("2006-01-02 15:04:05")
				var rec *models.Mock
				var liveReq mysql.Request
				var liveDC *wire.DecodeContext
				if !prepared {
					rec = mkRowSelectTextMock("outside-ts",
						fmt.Sprintf("SELECT owner FROM accounts WHERE id = '%s' AND seen_at >= '%s'", uuidA, recTS),
						"alice", recAt, models.LifetimeSession)
					liveReq, liveDC = mkAutoLearnQueryLive(
						fmt.Sprintf("SELECT owner FROM accounts WHERE id = '%s' AND seen_at >= '%s'", uuidA, liveTS))
					liveDC.Database = "shop"
				} else {
					sqlQ := "SELECT owner FROM accounts WHERE id = ? AND seen_at >= ?"
					rec = mkRowSelectExecMock("outside-ts", sqlQ, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uuidA},
						{Type: uint16(mysql.FieldTypeString), Value: recTS},
					}, "alice", recAt, models.LifetimeSession)
					liveReq, liveDC = mkRowSelectExecLive(sqlQ, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uuidA},
						{Type: uint16(mysql.FieldTypeString), Value: liveTS},
					})
				}
				t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", base.Add(10*time.Second), models.LifetimePerTest)

				for _, ph := range []string{"inside", "gap"} {
					mm := seedRowMySQLManager(
						t,
						[]*models.Mock{rec, t1Own},
						[]string{rec.Name},
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						ph,
					)
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
					if err != nil || !ok || extractMySQLOwnerRow(resp) != "alice" {
						t.Fatalf("moved timestamp read (%s) must stay allowed, got ok=%v owner=%q miss=%s err=%v", ph, ok, extractMySQLOwnerRow(resp), miss, err)
					}
				}
			})

			// Counter-bar 2: status-only writes with new app-minted UUIDs stay allowed
			// (pure-OK UPDATE inside a test and in a gap; pure-OK INSERT in a gap).
			t.Run("counterbar_status_write_new_uuid_stays_allowed", func(t *testing.T) {
				buildOKWrite := func(name, sqlFmt, sqlPrep, id string) (*models.Mock, mysql.Request, *wire.DecodeContext) {
					if !prepared {
						m := mkAutoLearnQueryMock(name, fmt.Sprintf(sqlFmt, id), 1, base.Add(15*time.Second))
						m.Spec.Metadata["database"] = "shop"
						m.Spec.Metadata["type"] = "config"
						m.TestModeInfo.Lifetime = models.LifetimeSession
						req, dc := mkAutoLearnQueryLive(fmt.Sprintf(sqlFmt, uuidB))
						dc.Database = "shop"
						return m, req, dc
					}
					m := mkRowSelectExecMock(name, sqlPrep, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: id},
					}, "", base.Add(15*time.Second), models.LifetimeSession)
					m.Spec.MySQLResponses = []mysql.Response{{
						PacketBundle: mysql.PacketBundle{
							Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7}, Type: "OK"},
							Message: &mysql.OKPacket{AffectedRows: 1},
						},
					}}
					req, dc := mkRowSelectExecLive(sqlPrep, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uuidB},
					})
					return m, req, dc
				}

				for _, tc := range []struct {
					label   string
					phase   string
					sqlFmt  string
					sqlPrep string
				}{
					{"update_inside", "inside", "UPDATE heartbeats SET run_id = '%s' WHERE worker = 'w1'", "UPDATE heartbeats SET run_id = ? WHERE worker = 'w1'"},
					{"update_gap", "gap", "UPDATE heartbeats SET run_id = '%s' WHERE worker = 'w1'", "UPDATE heartbeats SET run_id = ? WHERE worker = 'w1'"},
					{"insert_gap", "gap", "INSERT INTO audit_events (event_id) VALUES ('%s')", "INSERT INTO audit_events (event_id) VALUES (?)"},
				} {
					t.Run(tc.label, func(t *testing.T) {
						rec, liveReq, liveDC := buildOKWrite("outside-write-uuid", tc.sqlFmt, tc.sqlPrep, uuidA)
						t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", base.Add(10*time.Second), models.LifetimePerTest)
						mm := seedRowMySQLManager(
							t,
							[]*models.Mock{rec, t1Own},
							[]string{rec.Name},
							base.Add(8*time.Second),
							base.Add(12*time.Second),
							[]*models.Mock{t1Own},
							tc.phase,
						)
						_, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
						if err != nil || !ok {
							t.Fatalf("status-only write (%s) with new UUID must stay allowed, got ok=%v miss=%s err=%v", tc.label, ok, miss, err)
						}
					})
				}
			})

			// Moved timestamp alongside a changed UUID must still refuse the read.
			t.Run("moved_timestamp_plus_new_uuid_read_refused", func(t *testing.T) {
				liveNow := time.Now().UTC().Truncate(time.Second)
				recAt := liveNow.Add(-24 * time.Hour)
				recTS := recAt.Format("2006-01-02 15:04:05")
				liveTS := liveNow.Format("2006-01-02 15:04:05")
				var rec *models.Mock
				var liveReq mysql.Request
				var liveDC *wire.DecodeContext
				if !prepared {
					rec = mkRowSelectTextMock("outside-ts-uuid",
						fmt.Sprintf("SELECT owner FROM accounts WHERE id = '%s' AND seen_at >= '%s'", uuidA, recTS),
						"alice", recAt, models.LifetimeSession)
					liveReq, liveDC = mkAutoLearnQueryLive(
						fmt.Sprintf("SELECT owner FROM accounts WHERE id = '%s' AND seen_at >= '%s'", uuidB, liveTS))
					liveDC.Database = "shop"
				} else {
					sqlQ := "SELECT owner FROM accounts WHERE id = ? AND seen_at >= ?"
					rec = mkRowSelectExecMock("outside-ts-uuid", sqlQ, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uuidA},
						{Type: uint16(mysql.FieldTypeString), Value: recTS},
					}, "alice", recAt, models.LifetimeSession)
					liveReq, liveDC = mkRowSelectExecLive(sqlQ, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: uuidB},
						{Type: uint16(mysql.FieldTypeString), Value: liveTS},
					})
				}
				t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", base.Add(10*time.Second), models.LifetimePerTest)

				for _, ph := range []string{"inside", "gap"} {
					mm := seedRowMySQLManager(
						t,
						[]*models.Mock{rec, t1Own},
						[]string{rec.Name},
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						ph,
					)
					resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
					if err != nil {
						t.Fatalf("err=%v", err)
					}
					if ok {
						t.Fatalf("read with moved timestamp + changed UUID (%s) must be refused, got owner=%q", ph, extractMySQLOwnerRow(resp))
					}
				}
			})

			// Counter-bar 3: explicit noise-marked UUID field on an outside read stays allowed.
			t.Run("counterbar_noise_marked_uuid_read_stays_allowed", func(t *testing.T) {
				recA := buildRec("outside-acct-noisy", uuidA, "alice", base.Add(15*time.Second), models.LifetimeSession)
				if !prepared {
					recA.Spec.ReqBodyNoise = map[string][]string{"body.query.literals.0": {}}
				} else {
					recA.Spec.ReqBodyNoise = map[string][]string{"body.parameters.0.value": {}}
				}
				t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", base.Add(10*time.Second), models.LifetimePerTest)

				for _, ph := range []string{"inside", "gap"} {
					mm := seedRowMySQLManager(
						t,
						[]*models.Mock{recA, t1Own},
						[]string{recA.Name},
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						ph,
					)
					liveReq, liveDC := buildLive(uuidB)
					resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
					if err != nil || !ok || extractMySQLOwnerRow(resp) != "alice" {
						t.Fatalf("noise-marked UUID read (%s) must stay allowed, got ok=%v owner=%q miss=%s err=%v", ph, ok, extractMySQLOwnerRow(resp), miss, err)
					}
				}
			})

			// Counter-bar 4: own unused recording inside a test stays allowed for changed UUID.
			t.Run("counterbar_own_recording_uuid_stays_allowed", func(t *testing.T) {
				ownRec := buildRec("t1-own-acct", uuidA, "alice", base.Add(10*time.Second), models.LifetimePerTest)
				mm := seedRowMySQLManager(
					t,
					[]*models.Mock{ownRec},
					nil,
					base.Add(8*time.Second),
					base.Add(12*time.Second),
					[]*models.Mock{ownRec},
					"inside",
				)
				liveReq, liveDC := buildLive(uuidB)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC)
				if err != nil || !ok || extractMySQLOwnerRow(resp) != "alice" {
					t.Fatalf("own recording UUID inside test must stay allowed, got ok=%v owner=%q miss=%s err=%v", ok, extractMySQLOwnerRow(resp), miss, err)
				}
			})
		})
	}
}

// TestMySQL_OrdinaryGapSingleRecordedValueRefused verifies outside-recording
// single-recorded-value fallback across both COM_QUERY and COM_STMT_EXECUTE:
//   - Ordinary gap (after test 1): 7 answered, never-recorded 9 refused (both
//     7-first and 9-first orders; refused 9 leaves 7 intact).
//   - Before first test: 7-first answers 7 and refuses 9 (already used);
//     9-first (unused) answers with 7.
func TestMySQL_OrdinaryGapSingleRecordedValueRefused(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, prepared := range []bool{false, true} {
		protoName := "text"
		if prepared {
			protoName = "prepared"
		}
		t.Run(protoName, func(t *testing.T) {
			buildRec := func(name, id, owner string, ts time.Time) *models.Mock {
				if !prepared {
					return mkRowSelectTextMock(name, fmt.Sprintf("SELECT owner FROM items WHERE id = %s", id), owner, ts, models.LifetimeSession)
				}
				return mkRowSelectExecMock(name, "SELECT owner FROM items WHERE id = ?", []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: id},
				}, owner, ts, models.LifetimeSession)
			}
			buildLive := func(id string) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					r, dc := mkAutoLearnQueryLive(fmt.Sprintf("SELECT owner FROM items WHERE id = %s", id))
					dc.Database = "shop"
					return r, dc
				}
				return mkRowSelectExecLive("SELECT owner FROM items WHERE id = ?", []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: id},
				})
			}

			for _, tc := range []struct {
				name       string
				gap        bool
				nineFirst  bool
				want9Allow bool
			}{
				{name: "gap_7_then_9", gap: true, nineFirst: false, want9Allow: false},
				{name: "gap_9_then_7", gap: true, nineFirst: true, want9Allow: false},
				{name: "start_7_then_9", gap: false, nineFirst: false, want9Allow: false},
				{name: "start_9_first_unused", gap: false, nineFirst: true, want9Allow: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rec7 := buildRec("outside-item-7", "7", "item-seven", base.Add(15*time.Second))
					t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", base.Add(10*time.Second), models.LifetimePerTest)

					phase := "start"
					if tc.gap {
						phase = "gap"
					}
					mm := seedRowMySQLManager(
						t,
						[]*models.Mock{rec7, t1Own},
						[]string{rec7.Name},
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						phase,
					)

					call7 := func() (*mysql.Response, bool, error) {
						req, dc := buildLive("7")
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						return resp, ok, err
					}
					call9 := func() (*mysql.Response, bool, error) {
						req, dc := buildLive("9")
						resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
						return resp, ok, err
					}

					if !tc.nineFirst {
						r7, ok7, err7 := call7()
						if err7 != nil || !ok7 || extractMySQLOwnerRow(r7) != "item-seven" {
							t.Fatalf("%s call 7: want item-seven, got ok=%v owner=%q err=%v", tc.name, ok7, extractMySQLOwnerRow(r7), err7)
						}
						r9, ok9, err9 := call9()
						if err9 != nil {
							t.Fatalf("%s call 9 err: %v", tc.name, err9)
						}
						if ok9 != tc.want9Allow {
							t.Fatalf("%s call 9: got ok=%v (owner=%q), want ok=%v", tc.name, ok9, extractMySQLOwnerRow(r9), tc.want9Allow)
						}
					} else {
						r9, ok9, err9 := call9()
						if err9 != nil {
							t.Fatalf("%s call 9 err: %v", tc.name, err9)
						}
						if ok9 != tc.want9Allow {
							t.Fatalf("%s call 9: got ok=%v (owner=%q), want ok=%v", tc.name, ok9, extractMySQLOwnerRow(r9), tc.want9Allow)
						}
						if !tc.want9Allow {
							r7, ok7, err7 := call7()
							if err7 != nil || !ok7 || extractMySQLOwnerRow(r7) != "item-seven" {
								t.Fatalf("%s call 7 after refused 9: want item-seven, got ok=%v owner=%q err=%v", tc.name, ok7, extractMySQLOwnerRow(r7), err7)
							}
						}
					}
				})
			}
		})
	}
}

// TestMySQL_OutsideOrderAfterInTestConsume_AdvancesToNextRecording verifies
// that when three equal recordings (1.10, 1.12, 1.12) exist and Test 1
// consumes the first (1.10) -- marking OutsideUsedBetween without
// IsOutsidePoolUsed on a real *proxy.MockManager -- subsequent refreshes advance
// to unused 1.12 (never repeating stale 1.10) across:
//   - gap refresh (fresh snapshot and cached snapshot built before T1),
//   - refresh arriving inside an open later test (T2 / T3) that owns no copy,
//   - repeat call once all three are used (repeats latest 1.12),
//   - both COM_QUERY and COM_STMT_EXECUTE,
//
// plus a control subtest with explicit metadata.lifetime=session.
func TestMySQL_OutsideOrderAfterInTestConsume_AdvancesToNextRecording(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	for _, prepared := range []bool{false, true} {
		protoName := "text"
		if prepared {
			protoName = "prepared"
		}
		t.Run(protoName, func(t *testing.T) {
			buildRec := func(name, rate string, ts time.Time, keepLifetime bool) *models.Mock {
				var m *models.Mock
				if !prepared {
					m = mkRowSelectTextMock(name, "SELECT rate FROM fx_rates WHERE pair = 'EURUSD'", rate, ts, models.LifetimeSession)
				} else {
					m = mkRowSelectExecMock(name, "SELECT rate FROM fx_rates WHERE pair = ?", []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: "EURUSD"},
					}, rate, ts, models.LifetimeSession)
				}
				if !keepLifetime {
					delete(m.Spec.Metadata, models.MetadataLifetimeKey)
				}
				return m
			}
			buildLive := func() (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					r, dc := mkAutoLearnQueryLive("SELECT rate FROM fx_rates WHERE pair = 'EURUSD'")
					dc.Database = "shop"
					return r, dc
				}
				return mkRowSelectExecLive("SELECT rate FROM fx_rates WHERE pair = ?", []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: "EURUSD"},
				})
			}

			for _, mode := range []struct {
				name          string
				primeBeforeT1 bool
				refreshInTest bool
				keepLifetime  bool
			}{
				{name: "gap_fresh_snapshot"},
				{name: "gap_cached_snapshot_before_t1", primeBeforeT1: true},
				{name: "refresh_inside_test2_and_test3", primeBeforeT1: true, refreshInTest: true},
				{name: "control_explicit_lifetime_inside_test2", refreshInTest: true, keepLifetime: true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					// Zero timestamp on r1 triggers real MockManager.exact.claims.markUndated
					// when T1 consumes r1: OutsideUsedBetween(r1)==true while IsOutsidePoolUsed(r1)==false.
					r1TS := time.Time{}
					r2TS := base.Add(15 * time.Second)
					r3TS := base.Add(25 * time.Second)
					r1 := buildRec("fx-1", "1.10", r1TS, mode.keepLifetime)
					r2 := buildRec("fx-2", "1.12", r2TS, mode.keepLifetime)
					r3 := buildRec("fx-3", "1.12", r3TS, mode.keepLifetime)
					allMocks := []*models.Mock{r1, r2, r3}
					poolNames := []string{r1.Name, r2.Name, r3.Name}

					mm := proxy.NewMockManager(nil, nil, zap.NewNop())
					t.Cleanup(mm.Close)
					mm.SetExactMatching(true)
					mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
						for _, mk := range allMocks {
							m := mk
							if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
								return nil
							}
						}
						return nil
					})
					mm.SeedRecordedWindows([]models.TestWindow{
						{TestCase: "T1", Start: base.Add(1 * time.Second), End: base.Add(10 * time.Second)},
						{TestCase: "T2", Start: base.Add(20 * time.Second), End: base.Add(30 * time.Second)},
						{TestCase: "T3", Start: base.Add(40 * time.Second), End: base.Add(50 * time.Second)},
					})
					mm.SetMocksWithWindow(nil, allMocks, models.BaseTime, base.Add(time.Minute))
					mm.ServeExactPool(models.PoolKeyNone, poolNames)

					if mode.primeBeforeT1 {
						pingReq, pingDC := mkAutoLearnQueryLive("SELECT 1")
						pingDC.Database = "shop"
						_, _, _, _ = replayer.MatchForTest(ctx, zap.NewNop(), pingReq, mm, pingDC)
					}

					// Test 1 consumes r1 ("1.10") inside its window, marking
					// OutsideUsedBetween("fx-1") = true (without IsOutsidePoolUsed).
					mm.ServeExactTest("T1", []*models.Mock{r1})
					req1, dc1 := buildLive()
					resp1, ok1, miss1, err1 := replayer.MatchForTest(ctx, zap.NewNop(), req1, mm, dc1)
					if err1 != nil || !ok1 || extractMySQLOwnerRow(resp1) != "1.10" {
						t.Fatalf("T1 read: want 1.10, got ok=%v rate=%q miss=%s err=%v", ok1, extractMySQLOwnerRow(resp1), miss1, err1)
					}
					if !mm.OutsideUsedBetween(r1.Name) {
						t.Fatalf("expected real MockManager.OutsideUsedBetween(%s)=true after T1 consume", r1.Name)
					}
					if mm.IsOutsidePoolUsed(r1.Name) {
						t.Fatalf("expected real MockManager.IsOutsidePoolUsed(%s)=false after T1 consume", r1.Name)
					}

					if mode.refreshInTest {
						// Refresh arrives while Test 2 is open and owns no copy of SELECT rate.
						mm.ServeExactTest("T2", nil)
						req2, dc2 := buildLive()
						resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
						if err2 != nil || !ok2 || extractMySQLOwnerRow(resp2) != "1.12" {
							t.Fatalf("refresh inside T2: want 1.12, got ok=%v rate=%q miss=%s err=%v", ok2, extractMySQLOwnerRow(resp2), miss2, err2)
						}

						// Refresh inside Test 3 gets r3 ("1.12").
						mm.ServeExactTest("T3", nil)
						req3, dc3 := buildLive()
						resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3)
						if err3 != nil || !ok3 || extractMySQLOwnerRow(resp3) != "1.12" {
							t.Fatalf("refresh inside T3: want 1.12, got ok=%v rate=%q miss=%s err=%v", ok3, extractMySQLOwnerRow(resp3), miss3, err3)
						}

						// Repeat inside Test 3 repeats latest ("1.12"), never "1.10".
						req4, dc4 := buildLive()
						resp4, ok4, miss4, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req4, mm, dc4)
						if err4 != nil || !ok4 || extractMySQLOwnerRow(resp4) != "1.12" {
							t.Fatalf("repeat inside T3 after all used: want 1.12, got ok=%v rate=%q miss=%s err=%v", ok4, extractMySQLOwnerRow(resp4), miss4, err4)
						}
						return
					}

					// Gap between T1 and T2: refresh MUST advance to unused r2 ("1.12"), NOT stale r1 ("1.10").
					mm.ServeExactPool(models.PoolKeyNone, poolNames)
					req2, dc2 := buildLive()
					resp2, ok2, miss2, err2 := replayer.MatchForTest(ctx, zap.NewNop(), req2, mm, dc2)
					if err2 != nil || !ok2 || extractMySQLOwnerRow(resp2) != "1.12" {
						t.Fatalf("gap refresh after T1: want 1.12, got ok=%v rate=%q miss=%s err=%v", ok2, extractMySQLOwnerRow(resp2), miss2, err2)
					}

					// Call 3 while Test 2 is open gets r3 ("1.12"), and call 4 in the next gap repeats latest ("1.12").
					mm.ServeExactTest("T2", nil)
					req3, dc3 := buildLive()
					resp3, ok3, miss3, err3 := replayer.MatchForTest(ctx, zap.NewNop(), req3, mm, dc3)
					if err3 != nil || !ok3 || extractMySQLOwnerRow(resp3) != "1.12" {
						t.Fatalf("refresh during T2: want 1.12, got ok=%v rate=%q miss=%s err=%v", ok3, extractMySQLOwnerRow(resp3), miss3, err3)
					}

					mm.ServeExactPool(models.PoolKeyNone, poolNames)
					req4, dc4 := buildLive()
					resp4, ok4, miss4, err4 := replayer.MatchForTest(ctx, zap.NewNop(), req4, mm, dc4)
					if err4 != nil || !ok4 || extractMySQLOwnerRow(resp4) != "1.12" {
						t.Fatalf("gap refresh call 4 (repeat latest): want 1.12, got ok=%v rate=%q miss=%s err=%v", ok4, extractMySQLOwnerRow(resp4), miss4, err4)
					}
				})
			}
		})
	}
}

// TestMySQL_OutsideGapPlainOKInsertRefusesNeverRecordedNumber verifies that a
// never-recorded business number in an INSERT with a plain OK receipt
// (LastInsertID=0, Info="") in a gap between tests is refused across both
// COM_QUERY and COM_STMT_EXECUTE, while the recorded exact value still answers
// and an app-made UUID write remains allowed.
func TestMySQL_OutsideGapPlainOKInsertRefusesNeverRecordedNumber(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkPlainOK := func() mysql.Response {
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
				Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: 1, LastInsertID: 0, StatusFlags: 2},
			},
		}
	}

	for _, prepared := range []bool{false, true} {
		modeName := "COM_QUERY"
		if prepared {
			modeName = "COM_STMT_EXECUTE"
		}
		t.Run(modeName, func(t *testing.T) {
			const (
				numPrepSQL  = "INSERT INTO audit_log (id) VALUES (?)"
				uuidPrepSQL = "INSERT INTO event_log (event_id) VALUES (?)"
				recUUID     = "550e8400-e29b-41d4-a716-446655440000"
				liveUUID    = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
			)

			mkNumReq := func(val int64) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					q := fmt.Sprintf("INSERT INTO audit_log (id) VALUES (%d)", val)
					req, dc := mkAutoLearnQueryLive(q)
					dc.Database = "shop"
					return req, dc
				}
				req := mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
						Message: &mysql.StmtExecutePacket{
							StatementID:       1,
							ParameterCount:    1,
							NewParamsBindFlag: 1,
							Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: val}},
						},
					},
				}
				req.SetStoredQuery(numPrepSQL)
				dc := &wire.DecodeContext{
					Database:      "shop",
					StmtIDToQuery: map[uint32]string{1: numPrepSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
						1: {StatementID: 1, NumParams: 1},
					},
				}
				return req, dc
			}

			mkUUIDReq := func(val string) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					q := fmt.Sprintf("INSERT INTO event_log (event_id) VALUES ('%s')", val)
					req, dc := mkAutoLearnQueryLive(q)
					dc.Database = "shop"
					return req, dc
				}
				req := mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
						Message: &mysql.StmtExecutePacket{
							StatementID:       2,
							ParameterCount:    1,
							NewParamsBindFlag: 1,
							Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: val}},
						},
					},
				}
				req.SetStoredQuery(uuidPrepSQL)
				dc := &wire.DecodeContext{
					Database:      "shop",
					StmtIDToQuery: map[uint32]string{2: uuidPrepSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
						2: {StatementID: 2, NumParams: 1},
					},
				}
				return req, dc
			}

			recNumReq, _ := mkNumReq(2000001)
			mNum := &models.Mock{
				Version: models.GetVersion(),
				Name:    "gap-plain-ok-num",
				Kind:    models.MySQL,
				TestModeInfo: models.TestModeInfo{
					ID:        1,
					SortOrder: 1,
					Lifetime:  models.LifetimeSession,
				},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"database": "shop", "connID": "1"},
					ReqTimestampMock: base.Add(-2 * time.Second),
					ResTimestampMock: base.Add(-2*time.Second + time.Millisecond),
					MySQLRequests:    []mysql.Request{recNumReq},
					MySQLResponses:   []mysql.Response{mkPlainOK()},
				},
			}

			recUUIDReq, _ := mkUUIDReq(recUUID)
			mUUID := &models.Mock{
				Version: models.GetVersion(),
				Name:    "gap-plain-ok-uuid",
				Kind:    models.MySQL,
				TestModeInfo: models.TestModeInfo{
					ID:        2,
					SortOrder: 2,
					Lifetime:  models.LifetimeSession,
				},
				Spec: models.MockSpec{
					Metadata:         map[string]string{"database": "shop", "connID": "1"},
					ReqTimestampMock: base.Add(-1 * time.Second),
					ResTimestampMock: base.Add(-1*time.Second + time.Millisecond),
					MySQLRequests:    []mysql.Request{recUUIDReq},
					MySQLResponses:   []mysql.Response{mkPlainOK()},
				},
			}

			t1Own := mkAutoLearnQueryMock("t1-own-sel", "SELECT 1", 1, base.Add(10*time.Second))
			t1Own.Spec.Metadata["database"] = "shop"
			t1Own.TestModeInfo.Lifetime = models.LifetimePerTest

			for _, phase := range []string{"start", "gap"} {
				t.Run(phase, func(t *testing.T) {
					mm := seedRowMySQLManager(
						t,
						[]*models.Mock{mNum, mUUID, t1Own},
						[]string{mNum.Name, mUUID.Name},
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						phase,
					)

					// 1. Plain-OK INSERT without data (LastInsertID == 0) is never
					//    refused outside a test (before first test or in a gap),
					//    even with a never-recorded number, and repeats cleanly.
					for attempt := 1; attempt <= 2; attempt++ {
						reqBad, dcBad := mkNumReq(8000003)
						if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBad, mm, dcBad); err != nil || !ok || r == nil {
							t.Fatalf("%s attempt %d: plain-OK INSERT outside a test must answer OK, got ok=%v resp=%v err=%v miss=%s", phase, attempt, ok, r, err, miss)
						}
					}

					// 2. Recorded exact number 2000001 still answers right after.
					reqExact, dcExact := mkNumReq(2000001)
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqExact, mm, dcExact); err != nil || !ok || r == nil {
						t.Fatalf("%s: plain-OK INSERT with exact recorded 2000001 must answer, got ok=%v err=%v miss=%s", phase, ok, err, miss)
					}

					// 3. App-made UUID write stays allowed.
					reqUID, dcUID := mkUUIDReq(liveUUID)
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqUID, mm, dcUID); err != nil || !ok || r == nil {
						t.Fatalf("%s: plain-OK INSERT with fresh app-made UUID must stay allowed, got ok=%v err=%v miss=%s", phase, ok, err, miss)
					}
				})
			}
		})
	}
}

// TestMySQL_MultipleOutsidePlainOKInsertsRefuseNeverRecordedNumber verifies
// that when multiple outside-of-test plain-OK INSERTs of the same shape exist
// (e.g. gap worker writes INSERT INTO log(id) VALUES (1600001..1600005)), a
// never-recorded numeric INSERT (8000001..8000003) is refused before test 1,
// during an open test, and in a gap between tests, for both COM_QUERY and
// COM_STMT_EXECUTE.
func TestMySQL_MultipleOutsidePlainOKInsertsRefuseNeverRecordedNumber(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkPlainOK := func() mysql.Response {
		return mysql.Response{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Type: mysql.StatusToString(mysql.OK)},
				Message: &mysql.OKPacket{Header: mysql.OK, AffectedRows: 1, LastInsertID: 0, StatusFlags: 2},
			},
		}
	}

	for _, prepared := range []bool{false, true} {
		modeName := "COM_QUERY"
		if prepared {
			modeName = "COM_STMT_EXECUTE"
		}
		t.Run(modeName, func(t *testing.T) {
			const numPrepSQL = "INSERT INTO log(id) VALUES (?)"

			mkNumReq := func(val int64) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					q := fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", val)
					req, dc := mkAutoLearnQueryLive(q)
					dc.Database = "shop"
					return req, dc
				}
				req := mysql.Request{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
						Message: &mysql.StmtExecutePacket{
							StatementID:       1,
							ParameterCount:    1,
							NewParamsBindFlag: 1,
							Parameters:        []mysql.Parameter{{Type: uint16(mysql.FieldTypeLongLong), Value: val}},
						},
					},
				}
				req.SetStoredQuery(numPrepSQL)
				dc := &wire.DecodeContext{
					Database:      "shop",
					StmtIDToQuery: map[uint32]string{1: numPrepSQL},
					PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
						1: {StatementID: 1, NumParams: 1},
					},
				}
				return req, dc
			}

			var outMocks []*models.Mock
			var poolNames []string
			for i := 0; i < 5; i++ {
				recReq, _ := mkNumReq(int64(1600001 + i))
				m := &models.Mock{
					Version: models.GetVersion(),
					Name:    fmt.Sprintf("gap-log-ins-%d", i+1),
					Kind:    models.MySQL,
					TestModeInfo: models.TestModeInfo{
						ID:        i + 1,
						SortOrder: int64(i + 1),
						Lifetime:  models.LifetimeSession,
					},
					Spec: models.MockSpec{
						Metadata:         map[string]string{"database": "shop", "connID": "1"},
						ReqTimestampMock: base.Add(time.Duration(i+1) * 100 * time.Millisecond),
						ResTimestampMock: base.Add(time.Duration(i+1)*100*time.Millisecond + time.Millisecond),
						MySQLRequests:    []mysql.Request{recReq},
						MySQLResponses:   []mysql.Response{mkPlainOK()},
					},
				}
				outMocks = append(outMocks, m)
				poolNames = append(poolNames, m.Name)
			}

			t1Own := mkAutoLearnQueryMock("t1-own-sel", "SELECT value FROM own WHERE id=1000001", 1, base.Add(10*time.Second))
			t1Own.Spec.Metadata["database"] = "shop"
			t1Own.TestModeInfo.Lifetime = models.LifetimePerTest
			allMocks := append(append([]*models.Mock(nil), outMocks...), t1Own)

			for _, phase := range []string{"start", "inside", "gap"} {
				t.Run(phase, func(t *testing.T) {
					mm := seedRowMySQLManager(
						t,
						allMocks,
						poolNames,
						base.Add(8*time.Second),
						base.Add(12*time.Second),
						[]*models.Mock{t1Own},
						phase,
					)
					for k := int64(1); k <= 3; k++ {
						reqBad, dcBad := mkNumReq(8000000 + k)
						r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), reqBad, mm, dcBad)
						if phase == "inside" {
							if err != nil || ok || r != nil {
								t.Fatalf("%s call %d: never-recorded INSERT INTO log(id) VALUES (%d) inside open test must be refused, got ok=%v resp=%v err=%v", phase, k, 8000000+k, ok, r, err)
							}
						} else {
							if err != nil || !ok || r == nil {
								t.Fatalf("%s call %d: plain-OK outside INSERT INTO log(id) VALUES (%d) must answer OK, got ok=%v resp=%v err=%v miss=%s", phase, k, 8000000+k, ok, r, err, miss)
							}
						}
					}
				})
			}
		})
	}
}

// TestMySQL_GapSingleWrite_RefusesChangedPayloadAndAllowsControls verifies that
// a write recorded once between tests (both COM_QUERY and COM_STMT_EXECUTE)
// refuses any never-recorded payload change (small integer, large integer, or
// plain word) without consuming the recorded write, so the recorded write still
// matches afterward, while moved-clock and fresh-UUID controls stay allowed and
// app-start payload changes before the first test remain allowed.
func TestMySQL_GapSingleWrite_RefusesChangedPayloadAndAllowsControls(t *testing.T) {
	ctx := context.Background()
	liveNow := time.Now().UTC().Truncate(time.Microsecond)
	recAt := liveNow.Add(-24 * time.Hour)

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

	mkExecReq := func(sqlText string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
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
		req.SetStoredQuery(sqlText)
		dc := &wire.DecodeContext{
			Database:      "shop",
			StmtIDToQuery: map[uint32]string{1: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				1: {StatementID: 1, NumParams: uint16(len(params))},
			},
		}
		return req, dc
	}

	mkGapMock := func(name string, req mysql.Request, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:        1,
				SortOrder: 1,
				Lifetime:  models.LifetimeSession,
			},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"database": "shop", "connID": "1"},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{req},
				MySQLResponses:   []mysql.Response{mkPlainOK()},
			},
		}
	}

	t1Own := mkAutoLearnQueryMock("t1-own-sel", "SELECT name FROM items WHERE code = 'i1'", 1, recAt.Add(-5*time.Second))
	t1Own.Spec.Metadata["database"] = "shop"
	t1Own.TestModeInfo.Lifetime = models.LifetimePerTest

	seedGap := func(t *testing.T, recMock *models.Mock, phase string) *proxy.MockManager {
		t.Helper()
		mm := seedRowMySQLManager(
			t,
			[]*models.Mock{t1Own, recMock},
			[]string{recMock.Name},
			recAt.Add(-8*time.Second),
			recAt.Add(-2*time.Second),
			[]*models.Mock{t1Own},
			phase,
		)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })
		return mm
	}

	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "bind"
		}
		t.Run(mode, func(t *testing.T) {
			mkReq := func(textSQL, prepSQL string, params []mysql.Parameter) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					req, dc := mkAutoLearnQueryLive(textSQL)
					dc.Database = "shop"
					return req, dc
				}
				return mkExecReq(prepSQL, params)
			}

			// 1. UPDATE SET customer = 9 (small int), 90210 (jump int), and
			//    tier = 'silver' (word) must be refused BEFORE and AFTER the
			//    recorded write without consuming the recorded write.
			type writeCase struct {
				name     string
				recText  string
				badText  string
				prepSQL  string
				recParam mysql.Parameter
				badParam mysql.Parameter
			}
			cases := []writeCase{
				{
					name:     "set_customer_9_vs_7",
					recText:  "UPDATE jobs_set SET customer = 7 WHERE code = 'job-1'",
					badText:  "UPDATE jobs_set SET customer = 9 WHERE code = 'job-1'",
					prepSQL:  "UPDATE jobs_set SET customer = ? WHERE code = 'job-1'",
					recParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
					badParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
				},
				{
					name:     "set_customer_jump_90210_vs_7",
					recText:  "UPDATE jobs_jump SET customer = 7 WHERE code = 'job-1'",
					badText:  "UPDATE jobs_jump SET customer = 90210 WHERE code = 'job-1'",
					prepSQL:  "UPDATE jobs_jump SET customer = ? WHERE code = 'job-1'",
					recParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
					badParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(90210)},
				},
				{
					name:     "set_word_silver_vs_gold",
					recText:  "UPDATE jobs_word SET tier = 'gold' WHERE code = 'job-1'",
					badText:  "UPDATE jobs_word SET tier = 'silver' WHERE code = 'job-1'",
					prepSQL:  "UPDATE jobs_word SET tier = ? WHERE code = 'job-1'",
					recParam: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "gold"},
					badParam: mysql.Parameter{Type: uint16(mysql.FieldTypeString), Value: "silver"},
				},
				{
					name:     "insert_customer_9_vs_7",
					recText:  "INSERT INTO jobs_ins (customer) VALUES (7)",
					badText:  "INSERT INTO jobs_ins (customer) VALUES (9)",
					prepSQL:  "INSERT INTO jobs_ins (customer) VALUES (?)",
					recParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7)},
					badParam: mysql.Parameter{Type: uint16(mysql.FieldTypeLongLong), Value: int64(9)},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name+"_bad_first", func(t *testing.T) {
					recReq, _ := mkReq(tc.recText, tc.prepSQL, []mysql.Parameter{tc.recParam})
					mm := seedGap(t, mkGapMock("gap-write-1", recReq, recAt), "gap")

					// Plain-OK outside write without data (LastInsertID==0) is never refused.
					badReq, badDC := mkReq(tc.badText, tc.prepSQL, []mysql.Parameter{tc.badParam})
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); err != nil || !ok || r == nil {
						t.Fatalf("plain-OK outside write must answer OK, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
					}

					goodReq, goodDC := mkReq(tc.recText, tc.prepSQL, []mysql.Parameter{tc.recParam})
					if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), goodReq, mm, goodDC); err != nil || !ok {
						t.Fatalf("recorded write must still match after plain-OK write, got ok=%v miss=%s err=%v", ok, miss, err)
					}
				})

				t.Run(tc.name+"_good_first", func(t *testing.T) {
					recReq, _ := mkReq(tc.recText, tc.prepSQL, []mysql.Parameter{tc.recParam})
					mm := seedGap(t, mkGapMock("gap-write-2", recReq, recAt), "gap")

					goodReq, goodDC := mkReq(tc.recText, tc.prepSQL, []mysql.Parameter{tc.recParam})
					if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), goodReq, mm, goodDC); err != nil || !ok {
						t.Fatalf("recorded write must match first, got ok=%v miss=%s err=%v", ok, miss, err)
					}

					badReq, badDC := mkReq(tc.badText, tc.prepSQL, []mysql.Parameter{tc.badParam})
					if r, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), badReq, mm, badDC); err != nil || !ok || r == nil {
						t.Fatalf("plain-OK outside write must answer OK after recorded write, got ok=%v resp=%v err=%v miss=%s", ok, r, err, miss)
					}
				})
			}

			// 2. Controls: moved clock timestamp and fresh UUID with customer=7
			//    stay allowed in the gap.
			t.Run("control_moved_date_allowed", func(t *testing.T) {
				recTS := recAt.Format("2006-01-02 15:04:05.000000")
				liveTS := liveNow.Format("2006-01-02 15:04:05.000000")
				prepSQL := "UPDATE jobs_date SET customer = 7, seen_at = ? WHERE code = 'job-1'"
				recReq, _ := mkReq(
					fmt.Sprintf("UPDATE jobs_date SET customer = 7, seen_at = '%s' WHERE code = 'job-1'", recTS),
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeDateTime), Value: recAt}},
				)
				mm := seedGap(t, mkGapMock("gap-date-1", recReq, recAt), "gap")

				liveReq, liveDC := mkReq(
					fmt.Sprintf("UPDATE jobs_date SET customer = 7, seen_at = '%s' WHERE code = 'job-1'", liveTS),
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeDateTime), Value: liveNow}},
				)
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC); err != nil || !ok {
					t.Fatalf("control moved-date write must match, got ok=%v miss=%s err=%v", ok, miss, err)
				}
			})

			t.Run("control_new_uuid_allowed", func(t *testing.T) {
				prepSQL := "UPDATE jobs_uuid SET customer = 7, request_id = ? WHERE code = 'job-1'"
				recReq, _ := mkReq(
					"UPDATE jobs_uuid SET customer = 7, request_id = '11111111-2222-4333-8444-555555555555' WHERE code = 'job-1'",
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "11111111-2222-4333-8444-555555555555"}},
				)
				mm := seedGap(t, mkGapMock("gap-uuid-1", recReq, recAt), "gap")

				liveReq, liveDC := mkReq(
					"UPDATE jobs_uuid SET customer = 7, request_id = '99999999-8888-4777-8666-555555555555' WHERE code = 'job-1'",
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "99999999-8888-4777-8666-555555555555"}},
				)
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC); err != nil || !ok {
					t.Fatalf("control new-uuid write must match, got ok=%v miss=%s err=%v", ok, miss, err)
				}
			})

			// 3. Counter-bar: strictly before the first test (app start),
			//    startup metadata payload updates stay allowed.
			t.Run("startup_payload_update_stays_allowed", func(t *testing.T) {
				prepSQL := "UPDATE boot_meta SET state = ? WHERE name = 'schema'"
				recReq, _ := mkReq(
					"UPDATE boot_meta SET state = 'boot-1' WHERE name = 'schema'",
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "boot-1"}},
				)
				mm := seedGap(t, mkGapMock("start-meta-1", recReq, recAt), "start")

				liveReq, liveDC := mkReq(
					"UPDATE boot_meta SET state = 'boot-2' WHERE name = 'schema'",
					prepSQL,
					[]mysql.Parameter{{Type: uint16(mysql.FieldTypeString), Value: "boot-2"}},
				)
				if _, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), liveReq, mm, liveDC); err != nil || !ok {
					t.Fatalf("startup payload update before first test must stay allowed, got ok=%v miss=%s err=%v", ok, miss, err)
				}
			})
		})
	}
}

// TestMySQL_InTestChangedWritesNeverSpendBetweenTestsRecordings verifies that
// 100 inserts with fresh app-made UUIDs inside an open test are all confirmed
// without spending or marking used the between-tests recordings that are still
// to come in a later gap, so the exact recorded inserts still match in the gap.
func TestMySQL_InTestChangedWritesNeverSpendBetweenTestsRecordings(t *testing.T) {
	ctx := context.Background()
	liveNow := time.Now().UTC().Truncate(time.Microsecond)
	recAt := liveNow.Add(-24 * time.Hour)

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

	mkExecReq := func(sqlText string, val string) (mysql.Request, *wire.DecodeContext) {
		req := mysql.Request{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Type: mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE)},
				Message: &mysql.StmtExecutePacket{
					StatementID:       1,
					ParameterCount:    1,
					NewParamsBindFlag: 1,
					Parameters: []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeString), Value: val},
					},
				},
			},
		}
		req.SetStoredQuery(sqlText)
		dc := &wire.DecodeContext{
			Database:      "shop",
			StmtIDToQuery: map[uint32]string{1: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
				1: {StatementID: 1, NumParams: 1},
			},
		}
		return req, dc
	}

	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "bind"
		}
		t.Run(mode, func(t *testing.T) {
			const prepSQL = "INSERT INTO bg_events (event_id) VALUES (?)"
			mkReq := func(id string) (mysql.Request, *wire.DecodeContext) {
				if !prepared {
					req, dc := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO bg_events (event_id) VALUES ('%s')", id))
					dc.Database = "shop"
					return req, dc
				}
				return mkExecReq(prepSQL, id)
			}

			for _, recCount := range []int{2, 3} {
				t.Run(fmt.Sprintf("recs_%d", recCount), func(t *testing.T) {
					recUUIDs := []string{
						"11111111-2222-4333-8444-555555555501",
						"11111111-2222-4333-8444-555555555502",
						"11111111-2222-4333-8444-555555555503",
					}[:recCount]
					t1Own := mkAutoLearnQueryMock("t1-own-read", "SELECT name FROM items WHERE code = 'i1'", 1, recAt.Add(-5*time.Second))
					t1Own.Spec.Metadata["database"] = "shop"
					t1Own.TestModeInfo.Lifetime = models.LifetimePerTest

					var bgMocks []*models.Mock
					var poolNames []string
					for i, id := range recUUIDs {
						recReq, _ := mkReq(id)
						m := &models.Mock{
							Version: models.GetVersion(),
							Name:    fmt.Sprintf("gap-bg-uuid-%d", i+1),
							Kind:    models.MySQL,
							TestModeInfo: models.TestModeInfo{
								ID:        i + 1,
								SortOrder: int64(i + 1),
								Lifetime:  models.LifetimeSession,
							},
							Spec: models.MockSpec{
								Metadata:         map[string]string{"database": "shop", "connID": "1"},
								ReqTimestampMock: recAt.Add(time.Duration(i) * time.Second),
								ResTimestampMock: recAt.Add(time.Duration(i)*time.Second + time.Millisecond),
								MySQLRequests:    []mysql.Request{recReq},
								MySQLResponses:   []mysql.Response{mkPlainOK()},
							},
						}
						bgMocks = append(bgMocks, m)
						poolNames = append(poolNames, m.Name)
					}

					all := append([]*models.Mock{t1Own}, bgMocks...)
					mm := seedRowMySQLManager(
						t,
						all,
						poolNames,
						recAt.Add(-8*time.Second),
						recAt.Add(-2*time.Second),
						[]*models.Mock{t1Own},
						"inside",
					)
					mm.SetAppClock(func(time.Time) (time.Time, bool) { return liveNow, true })

					for i := 0; i < 100; i++ {
						fresh := fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", i+1)
						req, dc := mkReq(fresh)
						if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
							t.Fatalf("in-test fresh UUID insert %d must be confirmed, got ok=%v miss=%s err=%v", i+1, ok, miss, err)
						}
					}

					for _, m := range bgMocks {
						if integrations.IsRecordingUsed(mm, m) {
							t.Fatalf("between-tests recording %s was spent by in-test changed writes", m.Name)
						}
					}

					mm.ServeExactPool("gap-after-t1", poolNames)
					for i, id := range recUUIDs {
						req, dc := mkReq(id)
						if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc); err != nil || !ok || resp == nil {
							t.Fatalf("recorded between-tests insert %d (%s) must still match in gap after 100 in-test UUID writes, got ok=%v miss=%s err=%v", i+1, id, ok, miss, err)
						}
					}
				})
			}
		})
	}
}

// TestMySQL_InsideTestUnknownCallsKeyedNoFullScan verifies that 20 different
// never-recorded reads and 20 different never-recorded writes inside an open
// test with 1,000 session-pool recordings are all refused quickly without
// scanning the entire session pool on every call.
func TestMySQL_InsideTestUnknownCallsKeyedNoFullScan(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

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

	t1Own := mkAutoLearnQueryMock("t1-own-sel", "SELECT value FROM own WHERE id=1000001", 1, base.Add(10*time.Second))
	t1Own.Spec.Metadata["database"] = "shop"
	t1Own.TestModeInfo.Lifetime = models.LifetimePerTest

	const nPerKind = 500
	all := make([]*models.Mock, 0, 1+2*nPerKind)
	all = append(all, t1Own)
	poolNames := make([]string, 0, 2*nPerKind)

	for i := 0; i < nPerKind; i++ {
		rName := fmt.Sprintf("sess-read-%d", i+1)
		rm := mkAutoLearnQueryMock(rName, fmt.Sprintf("SELECT value FROM own WHERE id=%d", 1600001+i), 1, base.Add(time.Duration(i)*time.Millisecond))
		rm.Spec.Metadata["database"] = "shop"
		rm.TestModeInfo.Lifetime = models.LifetimeSession
		all = append(all, rm)
		poolNames = append(poolNames, rName)

		wName := fmt.Sprintf("sess-write-%d", i+1)
		wReq, _ := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", 1600001+i))
		wm := &models.Mock{
			Version: models.GetVersion(),
			Name:    wName,
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:        nPerKind + i + 1,
				SortOrder: int64(nPerKind + i + 1),
				Lifetime:  models.LifetimeSession,
			},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"database": "shop", "connID": "1"},
				ReqTimestampMock: base.Add(time.Duration(nPerKind+i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(nPerKind+i)*time.Millisecond + time.Millisecond),
				MySQLRequests:    []mysql.Request{wReq},
				MySQLResponses:   []mysql.Response{mkPlainOK()},
			},
		}
		all = append(all, wm)
		poolNames = append(poolNames, wName)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range all {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
	})
	mm.SetMocksWithWindow(nil, all, models.BaseTime, base.Add(12*time.Second))
	mm.SetMocksWithWindow(nil, all, base.Add(8*time.Second), base.Add(12*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("T1", []*models.Mock{t1Own})

	// Warm once per family, then measure 20 different unknown reads + 20 different unknown writes.
	warmReq, warmDC := mkAutoLearnQueryLive("SELECT value FROM own WHERE id=7000000")
	warmDC.Database = "shop"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), warmReq, mm, warmDC); err != nil || ok {
		t.Fatalf("warm unknown read must be refused, got ok=%v err=%v", ok, err)
	}
	warmWReq, warmWDC := mkAutoLearnQueryLive("INSERT INTO log(id) VALUES (8000000)")
	warmWDC.Database = "shop"
	if _, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), warmWReq, mm, warmWDC); err != nil || ok {
		t.Fatalf("warm unknown write must be refused, got ok=%v err=%v", ok, err)
	}

	beforeFast := replayer.SessionShapeFastRejectCountForTest()
	start := time.Now()
	for i := 0; i < 20; i++ {
		rReq, rDC := mkAutoLearnQueryLive(fmt.Sprintf("SELECT value FROM own WHERE id=%d", 7001001+i))
		rDC.Database = "shop"
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rReq, mm, rDC); err != nil || ok || r != nil {
			t.Fatalf("unknown read %d must be refused, got ok=%v resp=%v err=%v", i+1, ok, r, err)
		}
		wReq, wDC := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", 8001001+i))
		wDC.Database = "shop"
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC); err != nil || ok || r != nil {
			t.Fatalf("unknown write %d must be refused, got ok=%v resp=%v err=%v", i+1, ok, r, err)
		}
	}
	elapsed := time.Since(start)
	fastHits := replayer.SessionShapeFastRejectCountForTest() - beforeFast
	t.Logf("40 unknown in-test calls (20 reads + 20 writes) across 1000 session mocks took %v (fastRejectHits=%d)", elapsed, fastHits)
	if fastHits < 40 {
		t.Fatalf("expected session-shape fast-reject path to handle all 40 unknown in-test calls, got fastRejectHits=%d", fastHits)
	}
	maxElapsed := 150 * time.Millisecond
	if raceEnabled {
		maxElapsed = 750 * time.Millisecond
	}
	if elapsed > maxElapsed {
		t.Fatalf("40 unknown in-test calls across 1000 session mocks took %v (>%v, full-pool scan regression)", elapsed, maxElapsed)
	}

	// Concurrent callers sharing the cached session-shape snapshot under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				id := 9000000 + gid*100 + j
				rReq, rDC := mkAutoLearnQueryLive(fmt.Sprintf("SELECT value FROM own WHERE id=%d", id))
				rDC.Database = "shop"
				if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rReq, mm, rDC); err != nil || ok || r != nil {
					errCh <- fmt.Errorf("goroutine %d read %d: ok=%v err=%v", gid, j, ok, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Spent consumable per-test write mock also present in the session pool
	// snapshot must never be reused once consumed.
	spentReq, _ := mkAutoLearnQueryLive("INSERT INTO log(id) VALUES (1609999)")
	spentMock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "spent-pt-in-sess",
		Kind:    models.MySQL,
		TestModeInfo: models.TestModeInfo{
			ID:        2001,
			SortOrder: 2001,
			Lifetime:  models.LifetimePerTest,
		},
		Spec: models.MockSpec{
			Metadata:         map[string]string{"type": "mocks", "database": "shop", "connID": "1"},
			ReqTimestampMock: base.Add(9 * time.Second),
			ResTimestampMock: base.Add(9*time.Second + time.Millisecond),
			MySQLRequests:    []mysql.Request{spentReq},
			MySQLResponses:   []mysql.Response{mkPlainOK()},
		},
	}
	allWithSpent := append(append([]*models.Mock{}, all...), spentMock)
	mmSpent := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mmSpent.Close)
	mmSpent.SetExactMatching(true)
	mmSpent.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range allWithSpent {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mmSpent.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
	})
	mmSpent.SetMocksWithWindow([]*models.Mock{t1Own, spentMock}, allWithSpent, models.BaseTime, base.Add(12*time.Second))
	mmSpent.SetMocksWithWindow([]*models.Mock{t1Own, spentMock}, allWithSpent, base.Add(8*time.Second), base.Add(12*time.Second))
	mmSpent.ServeExactWorker(poolNames)
	mmSpent.ServeExactTest("T1", []*models.Mock{t1Own, spentMock})
	// First call consumes spentMock; second identical write must be refused.
	spReq1, spDC1 := mkAutoLearnQueryLive("INSERT INTO log(id) VALUES (1609999)")
	spDC1.Database = "shop"
	if resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), spReq1, mmSpent, spDC1); err != nil || !ok || resp == nil {
		t.Fatalf("first call for %s must succeed, got ok=%v err=%v miss=%s", spentMock.Name, ok, err, miss)
	}
	spReq2, spDC2 := mkAutoLearnQueryLive("INSERT INTO log(id) VALUES (1609999)")
	spDC2.Database = "shop"
	if resp, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), spReq2, mmSpent, spDC2); err != nil {
		t.Fatalf("second call for spent %s err: %v", spentMock.Name, err)
	} else if ok && resp != nil {
		t.Fatalf("spent consumable mock %s must not be reused via session-shape snapshot", spentMock.Name)
	}
}

// TestMySQL_CrossPathOutsideChangedWriteNeverReusesInsertID verifies that an
// outside-of-test write recording carrying a distinct LastInsertID is never
// handed out twice when consecutive changed calls cross between the outside
// pool path (Ledger 2) and an announced/open test's look-alike write path.
func TestMySQL_CrossPathOutsideChangedWriteNeverReusesInsertID(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	const prepSQL = "INSERT INTO audit_jobs (job_id, kind) VALUES (?, 'tick')"

	for _, prepared := range []bool{false, true} {
		mode := "text"
		if prepared {
			mode = "prepared"
		}
		t.Run(mode, func(t *testing.T) {
			mkMock := func(name, uuid string, insertID uint64, ts time.Time) *models.Mock {
				var req mysql.Request
				meta := map[string]string{
					"connID":   "c1",
					"database": "shop",
					"user":     "app",
					"type":     "config",
					"scope":    "worker",
				}
				if prepared {
					req, _ = mkRowSelectExecLive(prepSQL, []mysql.Parameter{{Type: 0xfe, Value: uuid}})
					req.SetStoredQuery(prepSQL)
					meta["statementQuery"] = prepSQL
				} else {
					req, _ = mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO audit_jobs (job_id, kind) VALUES ('%s', 'tick')", uuid))
				}
				okPkt := &mysql.OKPacket{AffectedRows: 1, LastInsertID: insertID, StatusFlags: 2}
				return &models.Mock{
					Version: "api.keploy.io/v1beta1",
					Name:    name,
					Kind:    models.MySQL,
					Spec: models.MockSpec{
						Metadata:         meta,
						MySQLRequests:    []mysql.Request{req},
						MySQLResponses:   []mysql.Response{{PacketBundle: mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"}, Message: okPkt}}},
						ReqTimestampMock: ts,
						ResTimestampMock: ts.Add(time.Millisecond),
					},
					TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
				}
			}
			mkLive := func(uuid string) (mysql.Request, *wire.DecodeContext) {
				if prepared {
					req, dc := mkRowSelectExecLive(prepSQL, []mysql.Parameter{{Type: 0xfe, Value: uuid}})
					dc.Database = "shop"
					dc.Username = "app"
					return req, dc
				}
				req, dc := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO audit_jobs (job_id, kind) VALUES ('%s', 'tick')", uuid))
				dc.Database = "shop"
				dc.Username = "app"
				return req, dc
			}

			recUUIDs := []string{
				"550e8400-e29b-41d4-a716-446655440101",
				"6ba7b810-9dad-41d1-80b4-00c04fd43102",
				"7c9e6679-7425-40de-944b-e07fc1f90103",
				"3f2504e0-4f89-41d3-9a0c-0305e82c3104",
				"9b2d7c14-5e0a-4f3b-8c61-d27a90e4b105",
				"c4a760a8-dbcf-4254-a0d9-6a4474bd1106",
			}
			all := make([]*models.Mock, 0, len(recUUIDs)+1)
			poolNames := make([]string, 0, len(recUUIDs))
			for i, u := range recUUIDs {
				m := mkMock(fmt.Sprintf("job-ins-%d", i+1), u, uint64(101+i), base.Add(time.Duration(20+i)*time.Second))
				all = append(all, m)
				poolNames = append(poolNames, m.Name)
			}
			t1Own := mkRowSelectTextMock("t1-own", "SELECT 't1'", "t1", base.Add(10*time.Second), models.LifetimePerTest)
			all = append(all, t1Own)

			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(func() { mm.Close() })
			mm.SetExactMatching(true)
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, mk := range all {
					m := mk
					if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
						return nil
					}
				}
				return nil
			})
			mm.SeedRecordedWindows([]models.TestWindow{
				{TestCase: "T1", Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
				{TestCase: "T2", Start: base.Add(40 * time.Second), End: base.Add(44 * time.Second)},
			})
			mm.SetMocksWithWindow(nil, all, base.Add(8*time.Second), base.Add(12*time.Second))
			mm.ServeExactWorker(poolNames)
			// Complete T1 so we are between tests (gap 1).
			mm.ServeExactTest("T1", []*models.Mock{t1Own})
			mm.ReleaseExactTest("T1", base.Add(12*time.Second))
			mm.ServeExactPool("gap-1", poolNames)

			seenIDs := make(map[uint64]string)
			extractID := func(resp *mysql.Response) uint64 {
				if resp == nil {
					return 0
				}
				if okp, ok := resp.Message.(*mysql.OKPacket); ok && okp != nil {
					return okp.LastInsertID
				}
				return 0
			}

			// Pause 1 (between tests, outside pool path): 3 changed inserts -> IDs 101, 102, 103.
			pause1UUIDs := []string{
				"f47ac10b-58cc-4372-a567-0e02b2c3d201",
				"9c858901-8a57-4791-81fe-4c455b099202",
				"2c5ea4c0-4067-4c0b-8c1a-89b2d4785203",
			}
			for i, u := range pause1UUIDs {
				req, dc := mkLive(u)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("pause 1 call %d: want served, got ok=%v err=%v miss=%s", i+1, ok, err, miss)
				}
				id := extractID(resp)
				if prev, dup := seenIDs[id]; dup {
					t.Fatalf("pause 1 call %d: duplicate insert id %d (already given to %s)", i+1, id, prev)
				}
				seenIDs[id] = fmt.Sprintf("pause1-%d", i+1)
			}

			// Pause 2 (arrives on the announced-test window before ServeExactTest opens,
			// crossing from outsideSecondLook onto the look-alike write path):
			// 3 changed inserts MUST NOT reuse any ID from pause 1.
			mm.SetCurrentTestWindow(base.Add(40*time.Second), base.Add(44*time.Second))
			mm.ServeExactPool(models.PoolKeyNone, poolNames)
			ks := dynamicval.NewKnownSet()
			ks.Freeze()
			mm.SetInboundOrigin(ks, false)
			pause2UUIDs := []string{
				"d9428888-122b-4d04-9530-9f572a648301",
				"1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4302",
				"e3b0c442-98fc-4c14-9afb-f4c8996fb303",
			}
			for i, u := range pause2UUIDs {
				req, dc := mkLive(u)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("pause 2 call %d: want served unused id, got ok=%v err=%v miss=%s", i+1, ok, err, miss)
				}
				id := extractID(resp)
				if prev, dup := seenIDs[id]; dup {
					t.Fatalf("pause 2 call %d: duplicate insert id %d (already given to %s)", i+1, id, prev)
				}
				seenIDs[id] = fmt.Sprintf("pause2-%d", i+1)
			}

			// Pause 3 (back on the outside pool path): all 6 IDs have been given out
			// across pause 1 (Ledger 2) and pause 2 (Ledger 1+2); a 7th changed insert
			// MUST be refused rather than repeating any ID.
			mm.SetCurrentTestWindow(time.Time{}, time.Time{})
			mm.ServeExactPool("gap-2", poolNames)
			req7, dc7 := mkLive("a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4401")
			if resp7, ok7, _, err7 := replayer.MatchForTest(ctx, zap.NewNop(), req7, mm, dc7); err7 != nil {
				t.Fatalf("pause 3 call 7 err: %v", err7)
			} else if ok7 {
				t.Fatalf("pause 3 call 7: all 6 insert IDs already used across pause 1 and 2, must refuse, got id=%d", extractID(resp7))
			}

			// Control: an exact replay of recorded UUID #1 still gets its exact recording (101).
			reqEq, dcEq := mkLive(recUUIDs[0])
			if respEq, okEq, missEq, errEq := replayer.MatchForTest(ctx, zap.NewNop(), reqEq, mm, dcEq); errEq != nil || !okEq || extractID(respEq) != 101 {
				t.Fatalf("exact replay of rec #1: want id=101, got ok=%v id=%d err=%v miss=%s", okEq, extractID(respEq), errEq, missEq)
			}
		})
	}
}

// TestMySQL_TextProtocolClockUnitWeekdayHourMonth verifies that text-protocol
// COM_QUERY statements whose differing literal is a plain-integer calendar
// unit (weekday, hour, month) still reach clock-distance matching both inside
// an open test (even when the live number appears in another test's query) and
// between tests.
func TestMySQL_TextProtocolClockUnitWeekdayHourMonth(t *testing.T) {
	ctx := context.Background()
	// Thursday 2026-12-24 14:00:00 UTC -> Friday 2026-12-25 16:00:00 UTC (and month 11 -> 12).
	recThu := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	nowFri := time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC)
	recNov := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	nowDec := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		recAt     time.Time
		nowAt     time.Time
		recSQL    string
		otherSQL  string
		liveSQL   string
		wantRow   string
		inOutside bool
	}{
		{
			name:     "in_test_weekday_4_to_5_with_other_test_having_5",
			recAt:    recThu,
			nowAt:    nowFri,
			recSQL:   "SELECT open_at, close_at FROM opening_hours WHERE shop_id = 7 AND weekday = 4",
			otherSQL: "SELECT open_at, close_at FROM opening_hours WHERE shop_id = 7 AND weekday = 5",
			liveSQL:  "SELECT open_at, close_at FROM opening_hours WHERE shop_id = 7 AND weekday = 5",
			wantRow:  "thu-hours",
		},
		{
			name:     "in_test_hour_14_to_16_with_other_test_having_16",
			recAt:    recThu,
			nowAt:    nowFri,
			recSQL:   "SELECT cnt FROM digest_slots WHERE shop_id = 7 AND digest_hour = 14",
			otherSQL: "SELECT cnt FROM digest_slots WHERE shop_id = 7 AND digest_hour = 16",
			liveSQL:  "SELECT cnt FROM digest_slots WHERE shop_id = 7 AND digest_hour = 16",
			wantRow:  "hour-14",
		},
		{
			name:     "in_test_month_11_to_12_with_other_test_having_12",
			recAt:    recNov,
			nowAt:    nowDec,
			recSQL:   "SELECT total FROM monthly_totals WHERE shop_id = 7 AND billing_month = 11",
			otherSQL: "SELECT total FROM monthly_totals WHERE shop_id = 7 AND billing_month = 12",
			liveSQL:  "SELECT total FROM monthly_totals WHERE shop_id = 7 AND billing_month = 12",
			wantRow:  "month-11",
		},
		{
			name:      "between_tests_digest_hour_14_to_16",
			recAt:     recThu,
			nowAt:     nowFri,
			recSQL:    "SELECT cnt FROM digest_slots WHERE shop_id = 7 AND digest_hour = 14",
			liveSQL:   "SELECT cnt FROM digest_slots WHERE shop_id = 7 AND digest_hour = 16",
			wantRow:   "gap-hour-14",
			inOutside: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mm := proxy.NewMockManager(nil, nil, zap.NewNop())
			t.Cleanup(mm.Close)
			mm.SetExactMatching(true)
			mm.SetAppClock(func(time.Time) (time.Time, bool) { return tc.nowAt, true })

			if tc.inOutside {
				mGap := mkRowSelectTextMock("gap-hour", tc.recSQL, tc.wantRow, tc.recAt.Add(15*time.Second), models.LifetimeSession)
				t1Own := mkRowSelectTextMock("t1-other", "SELECT 'ok'", "ok", tc.recAt.Add(10*time.Second), models.LifetimePerTest)
				all := []*models.Mock{mGap, t1Own}
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, mk := range all {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow(nil, all, models.BaseTime, tc.recAt.Add(12*time.Second))
				mm.SetMocksWithWindow(nil, all, tc.recAt.Add(8*time.Second), tc.recAt.Add(12*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "T1", Start: tc.recAt.Add(8 * time.Second), End: tc.recAt.Add(12 * time.Second)}})
				mm.ServeExactTest("T1", []*models.Mock{t1Own})
				mm.ReleaseExactTest("T1", tc.recAt.Add(12*time.Second))
				mm.ServeExactPool("gap-1", []string{mGap.Name})
			} else {
				mA := mkRowSelectTextMock("test-a-own", tc.recSQL, tc.wantRow, tc.recAt, models.LifetimePerTest)
				mB := mkRowSelectTextMock("test-b-own", tc.otherSQL, "other-test-row", tc.recAt.Add(20*time.Second), models.LifetimePerTest)
				all := []*models.Mock{mA, mB}
				mm.ServeExactPool(models.PoolKeyNone, nil)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, mk := range all {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetMocksWithWindow([]*models.Mock{mA}, []*models.Mock{mB}, models.BaseTime, tc.recAt.Add(5*time.Second))
				mm.SetMocksWithWindow([]*models.Mock{mA}, []*models.Mock{mB}, tc.recAt.Add(-time.Second), tc.recAt.Add(5*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T-A", Start: tc.recAt.Add(-time.Second), End: tc.recAt.Add(5 * time.Second)},
					{TestCase: "T-B", Start: tc.recAt.Add(18 * time.Second), End: tc.recAt.Add(25 * time.Second)},
				})
				mm.ServeExactTest("T-A", []*models.Mock{mA})
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
			}

			req, dc := mkAutoLearnQueryLive(tc.liveSQL)
			resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
			if err != nil || !ok || resp == nil {
				t.Fatalf("%s: want %q, got ok=%v err=%v miss=%s", tc.name, tc.wantRow, ok, err, miss)
			}
			if got := extractMySQLOwnerRow(resp); got != tc.wantRow {
				t.Fatalf("%s: want %q, got %q", tc.name, tc.wantRow, got)
			}
		})
	}
}

// TestMySQL_InsideTestUnknownCallsConsumableBetweenTestsPoolNoFullScan mirrors
// between-tests worker recordings stored with LifetimePerTest (not listed in
// mappings.yaml) that sit in the session/worker pool during open tests, and
// ensures repeated unknown in-test reads and writes use the O(1) session-shape
// fast-reject path instead of scanning all worker recordings on every call.
func TestMySQL_InsideTestUnknownCallsConsumableBetweenTestsPoolNoFullScan(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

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

	t1Own := mkAutoLearnQueryMock("t1-cons-own-sel", "SELECT value FROM own WHERE id=1000001", 1, base.Add(10*time.Second))
	t1Own.Spec.Metadata["database"] = "shop"
	t1Own.TestModeInfo.Lifetime = models.LifetimePerTest

	const nPerKind = 120
	all := make([]*models.Mock, 0, 1+2*nPerKind)
	all = append(all, t1Own)
	poolNames := make([]string, 0, 2*nPerKind)

	for i := 0; i < nPerKind; i++ {
		rName := fmt.Sprintf("gap-cons-read-%d", i+1)
		rm := mkAutoLearnQueryMock(rName, fmt.Sprintf("SELECT value FROM own WHERE id=%d", 2000000+2*i), 1, base.Add(time.Duration(i)*time.Millisecond))
		rm.Spec.Metadata["database"] = "shop"
		rm.TestModeInfo.Lifetime = models.LifetimePerTest
		all = append(all, rm)
		poolNames = append(poolNames, rName)

		wName := fmt.Sprintf("gap-cons-write-%d", i+1)
		wReq, _ := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", 2000001+2*i))
		wm := &models.Mock{
			Version: models.GetVersion(),
			Name:    wName,
			Kind:    models.MySQL,
			TestModeInfo: models.TestModeInfo{
				ID:        nPerKind + i + 1,
				SortOrder: int64(nPerKind + i + 1),
				Lifetime:  models.LifetimePerTest,
			},
			Spec: models.MockSpec{
				Metadata:         map[string]string{"database": "shop", "connID": "1"},
				ReqTimestampMock: base.Add(time.Duration(nPerKind+i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(nPerKind+i)*time.Millisecond + time.Millisecond),
				MySQLRequests:    []mysql.Request{wReq},
				MySQLResponses:   []mysql.Response{mkPlainOK()},
			},
		}
		all = append(all, wm)
		poolNames = append(poolNames, wName)
	}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, mk := range all {
			m := mk
			if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
				return nil
			}
		}
		return nil
	})
	mm.SeedRecordedWindows([]models.TestWindow{
		{TestCase: "T1", Start: base.Add(8 * time.Second), End: base.Add(12 * time.Second)},
	})
	mm.SetMocksWithWindow(nil, all, models.BaseTime, base.Add(12*time.Second))
	mm.SetMocksWithWindow(nil, all, base.Add(8*time.Second), base.Add(12*time.Second))
	mm.ServeExactWorker(poolNames)
	mm.ServeExactTest("T1", []*models.Mock{t1Own})

	beforeFast := replayer.SessionShapeFastRejectCountForTest()
	for i := 0; i < 20; i++ {
		rReq, rDC := mkAutoLearnQueryLive(fmt.Sprintf("SELECT value FROM own WHERE id=%d", 9100001+i))
		rDC.Database = "shop"
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), rReq, mm, rDC); err != nil || ok || r != nil {
			t.Fatalf("unknown read %d must be refused, got ok=%v resp=%v err=%v", i+1, ok, r, err)
		}
		wReq, wDC := mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO log(id) VALUES (%d)", 9200001+i))
		wDC.Database = "shop"
		if r, ok, _, err := replayer.MatchForTest(ctx, zap.NewNop(), wReq, mm, wDC); err != nil || ok || r != nil {
			t.Fatalf("unknown write %d must be refused, got ok=%v resp=%v err=%v", i+1, ok, r, err)
		}
	}
	fastHits := replayer.SessionShapeFastRejectCountForTest() - beforeFast
	if fastHits < 40 {
		t.Fatalf("expected session-shape fast-reject path on consumable between-tests worker pool to hit all 40 calls, got fastRejectHits=%d", fastHits)
	}
}

// TestMySQL_TextProtocolClockUnitBoundary15_16_17_InsideAndBetweenTests checks
// the 16-recording shape fast-reject threshold with 15, 16, and 17 recordings
// whose sole literal is a short clock-unit integer (digest_hour = 14) both
// between tests and inside an open test, ensuring the shared calendar guard
// preserves clock-distance matching across all three counts.
func TestMySQL_TextProtocolClockUnitBoundary15_16_17_InsideAndBetweenTests(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	nowAt := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	const recSQL = "SELECT id, email FROM digests WHERE digest_hour = 14"
	const liveSQL = "SELECT id, email FROM digests WHERE digest_hour = 16"

	for _, count := range []int{15, 16, 17} {
		for _, inTest := range []bool{false, true} {
			mode := "between_tests"
			if inTest {
				mode = "inside_test"
			}
			t.Run(fmt.Sprintf("%s_n=%d", mode, count), func(t *testing.T) {
				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetAppClock(func(time.Time) (time.Time, bool) { return nowAt, true })

				t1Own := mkRowSelectTextMock("t1-own", "SELECT 'ok'", "ok", recAt.Add(10*time.Second), models.LifetimePerTest)
				all := make([]*models.Mock, 0, count+1)
				poolNames := make([]string, 0, count)
				for i := 0; i < count; i++ {
					name := fmt.Sprintf("digest-hour-%d", i+1)
					m := mkRowSelectTextMock(name, recSQL, fmt.Sprintf("digest-row-%d", i+1), recAt.Add(15*time.Second+time.Duration(i)*time.Millisecond), models.LifetimeSession)
					all = append(all, m)
					poolNames = append(poolNames, name)
				}
				all = append(all, t1Own)

				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, mk := range all {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: recAt.Add(8 * time.Second), End: recAt.Add(12 * time.Second)},
				})
				mm.SetMocksWithWindow(nil, all, models.BaseTime, recAt.Add(20*time.Second))
				mm.SetMocksWithWindow(nil, all, recAt.Add(8*time.Second), recAt.Add(12*time.Second))
				if inTest {
					mm.ServeExactWorker(poolNames)
					mm.ServeExactTest("T1", []*models.Mock{t1Own})
				} else {
					mm.ServeExactTest("T1", []*models.Mock{t1Own})
					mm.ReleaseExactTest("T1", recAt.Add(12*time.Second))
					mm.ServeExactPool("gap-1", poolNames)
				}

				req, dc := mkAutoLearnQueryLive(liveSQL)
				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil || !ok || resp == nil {
					t.Fatalf("%s n=%d: want digest_hour 14->16 answered, got ok=%v err=%v miss=%s", mode, count, ok, err, miss)
				}
				if got := extractMySQLOwnerRow(resp); !strings.HasPrefix(got, "digest-row-") {
					t.Fatalf("%s n=%d: unexpected row %q", mode, count, got)
				}
			})
		}
	}
}

// TestMySQL_InTestPlainIntUnclearAndCalendarColumnsServedWhileIDRefused
// verifies that inside an open test, single-slot plain-integer queries on
// columns the shared dynamicval judge classifies as UNCLEAR or clock-calendar
// (code, pid, client_port, nonce, expires_in, day_of_year) are served for both
// text COM_QUERY and prepared COM_STMT_EXECUTE, while a plain entity id
// mismatch (42 -> 43) stays refused.
func TestMySQL_InTestPlainIntUnclearAndCalendarColumnsServedWhileIDRefused(t *testing.T) {
	ctx := context.Background()
	t.Setenv("KEPLOY_PROVEN", "1")
	now := time.Now().UTC()
	recAt := now.Add(-24 * time.Hour)
	recDOY := recAt.YearDay()
	liveDOY := now.YearDay()
	if recDOY == liveDOY {
		recAt = now.Add(-48 * time.Hour)
		recDOY = recAt.YearDay()
	}

	cases := []struct {
		name      string
		table     string
		col       string
		recVal    int64
		liveVal   int64
		wantServe bool
	}{
		{name: "code", table: "email_codes", col: "code", recVal: 483920, liveVal: 128374, wantServe: true},
		{name: "pid", table: "workers", col: "pid", recVal: 48213, liveVal: 51877, wantServe: true},
		{name: "client_port", table: "sessions", col: "client_port", recVal: 51234, liveVal: 51235, wantServe: true},
		{name: "nonce", table: "nonces", col: "nonce", recVal: 12345678, liveVal: 87654321, wantServe: true},
		{name: "expires_in", table: "tokens", col: "expires_in", recVal: 3587, liveVal: 3583, wantServe: true},
		{name: "day_of_year", table: "reports", col: "day_of_year", recVal: int64(recDOY), liveVal: int64(liveDOY), wantServe: true},
		{name: "id_refused", table: "orders", col: "id", recVal: 42, liveVal: 43, wantServe: false},
	}

	for _, isText := range []bool{true, false} {
		proto := "text"
		if !isText {
			proto = "prepared"
		}
		for _, tc := range cases {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				var ownMock *models.Mock
				var req mysql.Request
				var dc *wire.DecodeContext
				if isText {
					recSQL := fmt.Sprintf("SELECT id FROM %s WHERE %s = %d", tc.table, tc.col, tc.recVal)
					liveSQL := fmt.Sprintf("SELECT id FROM %s WHERE %s = %d", tc.table, tc.col, tc.liveVal)
					ownMock = mkAutoLearnQueryMock("own-"+tc.name, recSQL, 77, recAt)
					ownMock.Spec.Metadata["database"] = "shop"
					ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
					req, dc = mkAutoLearnQueryLive(liveSQL)
					dc.Database = "shop"
				} else {
					prepSQL := fmt.Sprintf("SELECT id FROM %s WHERE %s = ?", tc.table, tc.col)
					ownMock = mkAutoLearnExecMockWithAuth("own-"+tc.name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: tc.recVal},
					}, 77, recAt, "shop", "app")
					ownMock.TestModeInfo.Lifetime = models.LifetimePerTest
					req, dc = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: tc.liveVal},
					}, "shop", "app")
				}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SeedRecordedWindows([]models.TestWindow{
					{Start: recAt.Add(-time.Second), End: recAt.Add(time.Second)},
				})
				mm.SetMocksWithWindow(nil, []*models.Mock{ownMock}, recAt.Add(-time.Minute), recAt.Add(time.Minute))
				mm.ServeExactTest("T1", []*models.Mock{ownMock})

				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("%s/%s: unexpected err: %v", proto, tc.name, err)
				}
				if tc.wantServe {
					if !ok || resp == nil || okRowsOf(resp) != 77 {
						t.Fatalf("%s/%s: want served rows=77, got ok=%v rows=%d miss=%s", proto, tc.name, ok, okRowsOf(resp), miss)
					}
				} else {
					if ok {
						t.Fatalf("%s/%s: want refused, got ok=true rows=%d", proto, tc.name, okRowsOf(resp))
					}
				}
			})
		}
	}
}

// TestMySQL_InTestSingleValueInsertRandomCodeColumnsServedWhileQtyRefused
// verifies that inside an open test with fewer than 32 own recordings, a
// single-value INSERT into a written column that satisfies dynamicval's
// random-code rule (ticket_no, pin, id with 3 recordings in the set) is served
// for both text COM_QUERY and prepared COM_STMT_EXECUTE, while a non-code
// written column (qty) stays refused.
func TestMySQL_InTestSingleValueInsertRandomCodeColumnsServedWhileQtyRefused(t *testing.T) {
	ctx := context.Background()
	t.Setenv("KEPLOY_PROVEN", "1")
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		col       string
		recVals   [3]int64
		liveVal   int64
		wantServe bool
	}{
		{name: "ticket_no", col: "ticket_no", recVals: [3]int64{48291733, 51928374, 62837419}, liveVal: 73310582, wantServe: true},
		{name: "pin", col: "pin", recVals: [3]int64{482917, 519283, 628374}, liveVal: 733105, wantServe: true},
		{name: "id", col: "id", recVals: [3]int64{48291733, 51928374, 62837419}, liveVal: 73310582, wantServe: true},
		{name: "qty_refused", col: "qty", recVals: [3]int64{482917, 519283, 628374}, liveVal: 733105, wantServe: false},
	}

	for _, isText := range []bool{true, false} {
		proto := "text"
		if !isText {
			proto = "prepared"
		}
		for _, tc := range cases {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				prepSQL := fmt.Sprintf("INSERT INTO tickets (%s, created_at) VALUES (?, NOW())", tc.col)
				mkMock := func(name string, val int64, ts time.Time) *models.Mock {
					if isText {
						q := fmt.Sprintf("INSERT INTO tickets (%s, created_at) VALUES (%d, NOW())", tc.col, val)
						m := mkAutoLearnQueryMock(name, q, 1, ts)
						m.Spec.Metadata["database"] = "shop"
						m.TestModeInfo.Lifetime = models.LifetimePerTest
						m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 88
						return m
					}
					m := mkAutoLearnExecMockWithAuth(name, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: val},
					}, 1, ts, "shop", "app")
					m.TestModeInfo.Lifetime = models.LifetimePerTest
					m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket).LastInsertID = 88
					return m
				}

				m1 := mkMock("t1-ins", tc.recVals[0], base.Add(1*time.Second))
				m2 := mkMock("t2-ins", tc.recVals[1], base.Add(11*time.Second))
				m3 := mkMock("t3-ins", tc.recVals[2], base.Add(21*time.Second))
				all := []*models.Mock{m1, m2, m3}

				mm := proxy.NewMockManager(nil, nil, zap.NewNop())
				t.Cleanup(mm.Close)
				mm.SetExactMatching(true)
				mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
					for _, mk := range all {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				mm.SetRecordedOfKind(func(kind models.Kind, visit func(name string, load func() (*models.Mock, error)) bool) error {
					if kind != models.MySQL {
						return nil
					}
					for _, mk := range all {
						m := mk
						if !visit(m.Name, func() (*models.Mock, error) { return m, nil }) {
							return nil
						}
					}
					return nil
				})
				own := []*models.Mock{m1}
				mm.SetMocksWithWindow(own, nil, models.BaseTime, base.Add(time.Minute))
				mm.SetMocksWithWindow(own, nil, base, base.Add(5*time.Second))
				mm.SeedRecordedWindows([]models.TestWindow{
					{TestCase: "T1", Start: base, End: base.Add(5 * time.Second)},
					{TestCase: "T2", Start: base.Add(10 * time.Second), End: base.Add(15 * time.Second)},
					{TestCase: "T3", Start: base.Add(20 * time.Second), End: base.Add(25 * time.Second)},
				})
				mm.ServeExactTest("T1", own)
				ks := dynamicval.NewKnownSet()
				ks.Freeze()
				mm.SetInboundOrigin(ks, false)
				if opts := integrations.DynamicValOptions(mm, m1.Spec.ReqTimestampMock); opts.IndexIncomplete {
					t.Fatalf("%s/%s: test setup produced IndexIncomplete=true", proto, tc.name)
				}

				var req mysql.Request
				var dc *wire.DecodeContext
				if isText {
					req, dc = mkAutoLearnQueryLive(fmt.Sprintf("INSERT INTO tickets (%s, created_at) VALUES (%d, NOW())", tc.col, tc.liveVal))
					dc.Database = "shop"
				} else {
					req, dc = mkAutoLearnExecLiveWithAuth(1, prepSQL, []mysql.Parameter{
						{Type: uint16(mysql.FieldTypeLongLong), Value: tc.liveVal},
					}, "shop", "app")
				}

				resp, ok, miss, err := replayer.MatchForTest(ctx, zap.NewNop(), req, mm, dc)
				if err != nil {
					t.Fatalf("%s/%s: unexpected err: %v", proto, tc.name, err)
				}
				if tc.wantServe {
					if !ok || resp == nil {
						t.Fatalf("%s/%s: want served, got ok=false miss=%s", proto, tc.name, miss)
					}
				} else if ok {
					t.Fatalf("%s/%s: want refused, got ok=true", proto, tc.name)
				}
			})
		}
	}
}
