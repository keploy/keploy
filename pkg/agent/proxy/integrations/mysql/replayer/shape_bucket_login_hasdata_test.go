package replayer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQL_ShapeBucket_S1_DataBearingLoginExactWriteAfterPlainOKPeer_R5Red
// reproduces the per-login data-bearing case where user "app" on
// database "shop" has plain OKPacket recordings on a write shape (setting
// idx.AllAnswersHaveData=false) while user "otherusr" on the same database and
// SQL shape has data-bearing OKPacket.Info recordings ("tier-gold" / "tier-silver"),
// two exact-matching recordings (o0, o1) for "otherusr" in the active pause
// must serve o0 on call 1 and skip spent o0 to serve unspent o1 on call 2
// (matching baseline), rather than dropping o1 and falsely refusing call 2.
// Tested in both COM_STMT_EXECUTE and COM_QUERY forms with real empty-Payload
// OKPacket recordings.
func TestMySQL_ShapeBucket_S1_DataBearingLoginExactWriteAfterPlainOKPeer_R5Red(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop()
	base := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	w1Start := base.Add(10 * time.Minute)
	w1End := w1Start.Add(10 * time.Second)
	w2Start := w1End.Add(10 * time.Minute)
	w2End := w2Start.Add(10 * time.Second)
	gap1TS := w1End.Add(10 * time.Second)
	windows := []models.TestWindow{
		{TestCase: "t1", Start: w1Start, End: w1End},
		{TestCase: "t2", Start: w2Start, End: w2End},
	}

	wireRAMWorkerMM := func(t *testing.T, recs []*models.Mock) *proxy.MockManager {
		t.Helper()
		poolNames := make([]string, 0, len(recs))
		for _, r := range recs {
			poolNames = append(poolNames, r.Name)
		}
		mm := proxy.NewMockManager(nil, nil, logger)
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedStartupCutoff(w1Start)
		mm.SeedRecordedWindows(windows)
		mm.SetMocksWithWindow(recs, nil, models.BaseTime, w2End.Add(time.Hour))
		mm.ServeExactBackground(models.RecordedWithS12Routing, nil, nil)
		mm.ServeExactWorker(poolNames)
		mm.ServeExactTest("t2", nil)
		return mm
	}

	mkRealOKMock := func(name, db, user string, ts time.Time, req mysql.Request, okPkt *mysql.OKPacket) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.MySQL,
			Spec: models.MockSpec{
				Metadata: map[string]string{
					"type":                     "mocks",
					"database":                 db,
					"username":                 user,
					models.MetadataLifetimeKey: models.MetadataLifetimePerTest,
				},
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				MySQLRequests:    []mysql.Request{req},
				MySQLResponses: []mysql.Response{{
					// Real recorder writes empty Payload with typed OKPacket message.
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{
							Header: &mysql.Header{PayloadLength: 16, SequenceID: 1},
							Type:   "OK",
						},
						Message: okPkt,
					},
				}},
			},
			TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimePerTest},
		}
	}

	extractOKInfo := func(t *testing.T, resp *mysql.Response) string {
		t.Helper()
		if resp == nil {
			t.Fatalf("nil mysql response")
		}
		switch pkt := resp.Message.(type) {
		case *mysql.OKPacket:
			return pkt.Info
		case mysql.OKPacket:
			return pkt.Info
		default:
			t.Fatalf("unexpected response message type %T", resp.Message)
			return ""
		}
	}

	t.Run("COM_STMT_EXECUTE_ExactRepeat", func(t *testing.T) {
		// 9-column INSERT (ordinary wide table >8 params) enters the RAM
		// ShapeBucketIndex path (match.go:3462 -> shape_bucket_mysql.go:3214).
		const sqlText = "INSERT INTO audit_same_db (tenant, seen_at, c3, c4, c5, c6, c7, c8, c9) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"
		exactTS := gap1TS.Format(time.RFC3339)
		mkExecReq := func(tenant, seenAt string, bindFlag byte) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 220, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       1,
						IterationCount:    1,
						ParameterCount:    9,
						NullBitmap:        []byte{0, 0},
						NewParamsBindFlag: bindFlag,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: seenAt},
							{Type: uint16(mysql.FieldTypeString), Value: "v3"},
							{Type: uint16(mysql.FieldTypeString), Value: "v4"},
							{Type: uint16(mysql.FieldTypeString), Value: "v5"},
							{Type: uint16(mysql.FieldTypeString), Value: "v6"},
							{Type: uint16(mysql.FieldTypeString), Value: "v7"},
							{Type: uint16(mysql.FieldTypeString), Value: "v8"},
							{Type: uint16(mysql.FieldTypeString), Value: "v9"},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}

		var recs []*models.Mock
		// User "app": 70 recordings returning plain empty-Info OKPacket (hasData=false).
		// app-plain-0 uses NewParamsBindFlag=0 (standard MySQL prepared-stmt reuse),
		// causing executeParamIndex to emit executeParamSkipKey so matching routes
		// through tryMySQLShapeBucketRAM (shape_bucket_mysql.go:3214).
		for i := 0; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(i) * time.Second)
			bindFlag := byte(1)
			if i == 0 {
				bindFlag = 0
			}
			recs = append(recs, mkRealOKMock(
				fmt.Sprintf("app-plain-%d", i), "shop", "app", ts,
				mkExecReq(fmt.Sprintf("appcust-%d", i), ts.Format(time.RFC3339), bindFlag),
				&mysql.OKPacket{AffectedRows: 1},
			))
		}
		// User "otherusr": two exact-matching recordings o0 ("tier-gold") and
		// o1 ("tier-silver") in the active pause, plus 68 distinct peers so
		// the shape enters the ShapeBucketIndex path with LoginAnswerHasData=true.
		recs = append(recs,
			mkRealOKMock("other-o0", "shop", "otherusr", gap1TS.Add(100*time.Second),
				mkExecReq("custA", exactTS, 1), &mysql.OKPacket{AffectedRows: 1, Info: "tier-gold"}),
			mkRealOKMock("other-o1", "shop", "otherusr", gap1TS.Add(101*time.Second),
				mkExecReq("custA", exactTS, 1), &mysql.OKPacket{AffectedRows: 1, Info: "tier-silver"}),
		)
		for i := 2; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(100+i) * time.Second)
			recs = append(recs, mkRealOKMock(
				fmt.Sprintf("other-peer-%d", i), "shop", "otherusr", ts,
				mkExecReq(fmt.Sprintf("othercust-%d", i), ts.Format(time.RFC3339), 1),
				&mysql.OKPacket{AffectedRows: 1, Info: fmt.Sprintf("tier-%d", i)},
			))
		}

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm := wireRAMWorkerMM(t, recs)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return gap1TS.Add(5 * time.Minute), true })
		eng := replayer.NoiseEngineForTest(false, false)
		dcOther := &wire.DecodeContext{
			Database:           "shop",
			Username:           "otherusr",
			StmtIDToQuery:      map[uint32]string{1: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{1: {StatementID: 1, NumParams: 9}},
		}

		// Call 1: consumes o0 ("tier-gold").
		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("custA", exactTS, 1), mm, dcOther, eng)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("COM_STMT_EXECUTE call 1 must serve o0: ok=%v err=%v miss=%+v", ok1, err1, miss1)
		}
		if got := extractOKInfo(t, resp1); got != "tier-gold" {
			t.Fatalf("COM_STMT_EXECUTE call 1 info=%q want tier-gold", got)
		}

		// Call 2: o0 is spent; MUST skip spent o0 and serve unspent o1 ("tier-silver").
		resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("custA", exactTS, 1), mm, dcOther, eng)
		if err2 != nil || !ok2 || resp2 == nil {
			t.Fatalf("COM_STMT_EXECUTE call 2 MUST serve unspent o1 (falsely refused behind spent o0): ok=%v err=%v miss=%+v", ok2, err2, miss2)
		}
		if got := extractOKInfo(t, resp2); got != "tier-silver" {
			t.Fatalf("COM_STMT_EXECUTE call 2 info=%q want tier-silver", got)
		}

		// Call 3: both data-bearing copies are spent -> MUST refuse.
		resp3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("custA", exactTS, 1), mm, dcOther, eng)
		if err3 != nil || ok3 || resp3 != nil {
			t.Fatalf("COM_STMT_EXECUTE call 3 past 2 data-bearing copies MUST refuse: ok=%v resp=%v err=%v", ok3, resp3 != nil, err3)
		}
	})

	t.Run("COM_STMT_EXECUTE_GiantBucket_NoWrapDataBearing", func(t *testing.T) {
		// Same DB+SQL shape: user "app" has 70 plain-OK recordings on tenant "shared",
		// user "otherusr" has 2 data-bearing recordings (o0="tier-gold", o1="tier-silver")
		// on tenant "shared" with varying timestamps (bucket size 72 > 64 -> giant path,
		// shape_bucket_mysql.go:3846). Call 3 past the 2 data-bearing copies MUST refuse
		// instead of wrapping around and re-serving spent o0 as a repeatable bare-OK write.
		const sqlText = "INSERT INTO audit_same_db_giant (tenant, seen_at) VALUES (?, ?)"
		mkExecReq := func(tenant, seenAt string) mysql.Request {
			return mysql.Request{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{
						Header: &mysql.Header{PayloadLength: 96, SequenceID: 0},
						Type:   mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE),
					},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       2,
						IterationCount:    1,
						ParameterCount:    2,
						NullBitmap:        []byte{0},
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeString), Value: tenant},
							{Type: uint16(mysql.FieldTypeString), Value: seenAt},
						},
					},
					Meta: map[string]string{"query": sqlText},
				},
			}
		}

		var recs []*models.Mock
		for i := 0; i < 70; i++ {
			ts := gap1TS.Add(time.Duration(i) * time.Second)
			recs = append(recs, mkRealOKMock(
				fmt.Sprintf("g-app-plain-%d", i), "shop", "app", ts,
				mkExecReq("shared", ts.Format(time.RFC3339)),
				&mysql.OKPacket{AffectedRows: 1},
			))
		}
		recs = append(recs,
			mkRealOKMock("g-other-o0", "shop", "otherusr", gap1TS.Add(100*time.Second),
				mkExecReq("shared", gap1TS.Add(100*time.Second).Format(time.RFC3339)),
				&mysql.OKPacket{AffectedRows: 1, Info: "tier-gold"}),
			mkRealOKMock("g-other-o1", "shop", "otherusr", gap1TS.Add(101*time.Second),
				mkExecReq("shared", gap1TS.Add(101*time.Second).Format(time.RFC3339)),
				&mysql.OKPacket{AffectedRows: 1, Info: "tier-silver"}),
		)

		restore := replayer.SetMySQLNarrowProbeDisabledForTest(true)
		defer restore()
		mm := wireRAMWorkerMM(t, recs)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return gap1TS.Add(5 * time.Minute), true })
		eng := replayer.NoiseEngineForTest(false, false)
		dcOther := &wire.DecodeContext{
			Database:           "shop",
			Username:           "otherusr",
			StmtIDToQuery:      map[uint32]string{2: sqlText},
			PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{2: {StatementID: 2, NumParams: 2}},
		}

		live1 := gap1TS.Add(300 * time.Second).Format(time.RFC3339)
		live2 := gap1TS.Add(301 * time.Second).Format(time.RFC3339)
		live3 := gap1TS.Add(302 * time.Second).Format(time.RFC3339)

		resp1, ok1, miss1, err1 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", live1), mm, dcOther, eng)
		if err1 != nil || !ok1 || resp1 == nil {
			t.Fatalf("giant call 1 must serve o0: ok=%v err=%v miss=%+v", ok1, err1, miss1)
		}
		if got := extractOKInfo(t, resp1); got != "tier-gold" {
			t.Fatalf("giant call 1 info=%q want tier-gold", got)
		}

		resp2, ok2, miss2, err2 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", live2), mm, dcOther, eng)
		if err2 != nil || !ok2 || resp2 == nil {
			t.Fatalf("giant call 2 must serve o1: ok=%v err=%v miss=%+v", ok2, err2, miss2)
		}
		if got := extractOKInfo(t, resp2); got != "tier-silver" {
			t.Fatalf("giant call 2 info=%q want tier-silver", got)
		}

		// Call 3: past 2 recorded data-bearing copies -> MUST refuse (NOT wrap and re-serve o0).
		resp3, ok3, _, err3 := replayer.MatchWithEngineForTest(ctx, logger, mkExecReq("shared", live3), mm, dcOther, eng)
		if err3 != nil || ok3 || resp3 != nil {
			info := ""
			if resp3 != nil {
				info = extractOKInfo(t, resp3)
			}
			t.Fatalf("giant call 3 past 2 data-bearing copies MUST refuse (wrapped & re-served info=%q): ok=%v err=%v", info, ok3, err3)
		}
	})
}
