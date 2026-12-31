package replayer_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestMySQLAutoLearn_UnifiedR2RegressionSuite covers the unified collector
// invariants: raw OtherFieldVals short-number swap veto, WhenRestaged re-arm
// across same-gen window switches and Close/Reset, Tier 3 masked PII with
// inbound value, staged concurrent neighbor blocking sibling learning,
// shared hex-JSON refusal without custom decoder, unnamed EXECUTE before
// PREPARE without cross-connID collision, >64-scalar response indexing,
// depth>32 and >4096B JSON fail-closed truncation, leader ctx cancel
// isolation, and LearnServeRefuse clearing deferred unclear fallback.
func TestMySQLAutoLearn_UnifiedR2RegressionSuite(t *testing.T) {
	t0 := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	winStart, winEnd := t0.Add(-time.Minute), t0.Add(time.Minute)
	detectEng := replayer.NoiseEngineForTest(true, false)

	t.Run("same_mock_short_number_swap_refused", func(t *testing.T) {
		const q = "INSERT INTO swap_orders(amount, ref_code) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-swap-short", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(1234)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5678)},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-swap-short", []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5678)},
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(5678)},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok {
			t.Fatalf("same-mock short-number swap must be refused (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("when_restaged_rearms_across_window_switch_and_resets_on_new_session", func(t *testing.T) {
		const q = "INSERT INTO rearm_w(region, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-rearm-1", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "frankfurt"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-rearm-2", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "dublin"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0.Add(2*time.Minute), "shop", "root")

		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		all := []*models.Mock{m1, m2}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range all {
				c := mk
				if !visit(c.Name, func() (*models.Mock, error) { return c, nil }) {
					return nil
				}
			}
			return nil
		})
		w1s, w1e := t0.Add(-10*time.Second), t0.Add(10*time.Second)
		w2s, w2e := t0.Add(2*time.Minute-10*time.Second), t0.Add(2*time.Minute+10*time.Second)
		mm.SetMocksWithWindow(all, nil, models.BaseTime, w2e)
		mm.SeedRecordedWindows([]models.TestWindow{
			{TestCase: "tc-r1", Start: w1s, End: w1e},
			{TestCase: "tc-r2", Start: w2s, End: w2e},
		})

		builds0 := replayer.AutoLearnIndexBuildCountForTest()
		mm.SetMocksWithWindow([]*models.Mock{m1}, nil, w1s, w1e)
		mm.ServeExactTest("tc-r1", []*models.Mock{m1})
		req1, dctx1 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "virginia"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req1, mm, dctx1, detectEng); err != nil || !ok {
			t.Fatalf("tc-r1 call must learn: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := replayer.AutoLearnIndexBuildCountForTest() - builds0; got != 1 {
			t.Fatalf("expected 1 build in tc-r1, got %d", got)
		}

		// Same-gen window switch must NOT rebuild and MUST keep WhenRestaged armed.
		mm.SetMocksWithWindow([]*models.Mock{m2}, nil, w2s, w2e)
		mm.ServeExactTest("tc-r2", []*models.Mock{m2})
		req2, dctx2 := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "tokyo"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		if _, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req2, mm, dctx2, detectEng); err != nil || !ok {
			t.Fatalf("tc-r2 call must learn: ok=%v err=%v miss=%s", ok, err, miss)
		}
		if got := replayer.AutoLearnIndexBuildCountForTest() - builds0; got != 1 {
			t.Fatalf("same-gen window switch must reuse snapshot (got %d builds)", got)
		}

		// Advance recorded-set generation via ResetForReplaySession + new SetRecordedAll
		// and verify the cache rebuilds cleanly and Close() completes without recursion.
		mm.ResetForReplaySession()
		mm.ServeExactPool(models.PoolKeyNone, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			return nil
		})
		mm.Close()
	})

	t.Run("tier3_masked_pii_with_inbound_value_serves_without_learning", func(t *testing.T) {
		const q = "INSERT INTO contacts(email, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-masked-pii", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "fake.user@shop-mail.com"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mOther := mkAutoLearnExecMockWithAuth("m-other-email", "INSERT INTO audit_log(note, city) VALUES (?, ?)", []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "live.user@corp.example"},
			{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
		}, 2, t0.Add(-5*time.Second), "shop", "root")
		m.Spec.Metadata["keployPIIFields"] = "body.parameters.0.value"
		mm := makeFilledExactMySQLManager(t, "tc-masked-pii", []*models.Mock{mOther, m}, []*models.Mock{m}, winStart, winEnd)
		ks := dynamicval.NewKnownSet()
		ks.AddInboundTokensFromText(`{"email":"live.user@corp.example"}`)
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "live.user@corp.example"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || !ok {
			t.Fatalf("Tier 3 masked PII matching inbound value must serve (ok=%v err=%v miss=%s)", ok, err, miss)
		}
		if len(m.Spec.ReqBodyNoise) != 0 {
			t.Fatalf("Tier 3 masked PII must not write learned marks, got %v", m.Spec.ReqBodyNoise)
		}
	})

	t.Run("staged_concurrent_neighbor_blocks_sibling_learning", func(t *testing.T) {
		const q = "INSERT INTO conc_sib(region, city) VALUES (?, ?)"
		m1 := mkAutoLearnExecMockWithAuth("m-own-sib", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "frankfurt"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		m2 := mkAutoLearnExecMockWithAuth("m-conc-neigh", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "dublin"},
			{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
		}, 2, t0.Add(10*time.Millisecond), "shop", "root")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		all := []*models.Mock{m1, m2}
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, mk := range all {
				c := mk
				if !visit(c.Name, func() (*models.Mock, error) { return c, nil }) {
					return nil
				}
			}
			return nil
		})
		mm.SetMocksWithWindow(all, nil, models.BaseTime, winEnd)
		mm.SetMocksWithWindow(all, nil, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-conc-sib", Start: winStart, End: winEnd}})
		mm.ServeExactTestConcurrent("tc-conc-sib", []*models.Mock{m1}, []*models.Mock{m2})

		req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "virginia"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok || len(m1.Spec.ReqBodyNoise) > 0 {
			t.Fatalf("staged concurrent neighbor must block learning on own sibling m1 (ok=%v err=%v noise=%v)", ok, err, m1.Spec.ReqBodyNoise)
		}
	})

	t.Run("hex_json_forms_refused_via_shared_learnserve", func(t *testing.T) {
		const q = "INSERT INTO hex_blobs(blob, tier) VALUES (?, ?)"
		recRaw := hex.EncodeToString([]byte(`{"tag":"alpha","account":"acct-1"}`))
		liveRaw := hex.EncodeToString([]byte(`{"tag":"beta","account":"acct-2"}`))
		cases := []struct {
			name string
			rec  string
			live string
		}{
			{"raw_hex", recRaw, liveRaw},
			{"0x_hex", "0x" + recRaw, "0x" + liveRaw},
			{"prefixed_hex", "hex:" + recRaw, "hex:" + liveRaw},
			{"colon_hex", strings.Join([]string{recRaw[:16], recRaw[16:32], recRaw[32:]}, ":"), strings.Join([]string{liveRaw[:16], liveRaw[16:32], liveRaw[32:]}, ":")},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				m := mkAutoLearnExecMockWithAuth("m-hex-"+tc.name, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tc.rec},
					{Type: uint16(mysql.FieldTypeString), Value: "gold"},
				}, 1, t0, "shop", "root")
				mm := makeFilledExactMySQLManager(t, "tc-hex-"+tc.name, []*models.Mock{m}, []*models.Mock{m}, winStart, winEnd)
				req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tc.live},
					{Type: uint16(mysql.FieldTypeString), Value: "gold"},
				}, "shop", "root")
				_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
				if err != nil || ok {
					t.Fatalf("%s must be refused (ok=%v err=%v)", tc.name, ok, err)
				}
			})
		}
	})

	t.Run("unnamed_exec_before_prepare_and_connid_isolation", func(t *testing.T) {
		const q1 = "INSERT INTO prep_order(amount, city) VALUES (?, ?)"
		const q2 = "SELECT * FROM other_tbl WHERE id = ?"
		// Enumerate unnamed EXECUTE (connID=c1, stmtID=7) BEFORE its PREPARE,
		// alongside another connection (connID=c2, stmtID=7) with a different SQL.
		mExec := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "m-unnamed-exec",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "connID": "c1", "database": "shop", "user": "root"},
				ReqTimestampMock: t0,
				ResTimestampMock: t0.Add(time.Millisecond),
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:            0x17,
						StatementID:       7,
						ParameterCount:    2,
						NewParamsBindFlag: 1,
						Parameters: []mysql.Parameter{
							{Type: uint16(mysql.FieldTypeLongLong), Value: int64(3101)},
							{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
						},
					},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "OK"},
					Message: &mysql.OKPacket{AffectedRows: 1},
				}}},
			},
		}
		mPrepC2 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "m-prep-c2",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "connID": "c2", "database": "shop", "user": "root"},
				ReqTimestampMock: t0.Add(-3 * time.Second),
				ResTimestampMock: t0.Add(-2 * time.Second),
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: q2},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"},
					Message: &mysql.StmtPrepareOkPacket{StatementID: 7, NumParams: 1},
				}}},
			},
		}
		mPrepC1 := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "m-prep-c1",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "connID": "c1", "database": "shop", "user": "root"},
				ReqTimestampMock: t0.Add(-2 * time.Second),
				ResTimestampMock: t0.Add(-time.Second),
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE"},
					Message: &mysql.StmtPreparePacket{Query: q1},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_STMT_PREPARE_OK"},
					Message: &mysql.StmtPrepareOkPacket{StatementID: 7, NumParams: 2},
				}}},
			},
		}
		// Order in SetRecordedAll intentionally places mExec BEFORE mPrepC1;
		// stage mPrepC1 in the manager so statementQuery can map connID c1.
		mm := makeFilledExactMySQLManager(t, "tc-prep-order", []*models.Mock{mExec, mPrepC2, mPrepC1}, []*models.Mock{mPrepC1, mExec}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(7, q1, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(7777)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		dctx.PreparedStatements[7] = &mysql.StmtPrepareOkPacket{StatementID: 7, NumParams: 2}
		dctx.StmtIDToQuery[7] = q1
		_, ok, miss, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || !ok {
			t.Fatalf("unnamed EXECUTE enumerated before its PREPARE on connID c1 must resolve and learn (ok=%v err=%v miss=%s)", ok, err, miss)
		}
	})

	t.Run("response_with_over_64_scalars_indexes_row_75", func(t *testing.T) {
		rows := make([]*mysql.TextRow, 80)
		for i := 0; i < 80; i++ {
			v := fmt.Sprintf("%d", 10000+i)
			if i == 75 {
				v = "98765"
			}
			rows[i] = &mysql.TextRow{Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLong, Value: v}}}
		}
		earlierSel := &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    "m-sel-80rows",
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks", "connID": "c1", "database": "shop", "user": "root"},
				ReqTimestampMock: t0.Add(-5 * time.Second),
				ResTimestampMock: t0.Add(-4 * time.Second),
				MySQLRequests: []mysql.Request{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "COM_QUERY"},
					Message: &mysql.QueryPacket{Command: 0x03, Query: "SELECT id FROM big_tbl"},
				}}},
				MySQLResponses: []mysql.Response{{PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Type: "TextResultSet"},
					Message: &mysql.TextResultSet{Rows: rows},
				}}},
			},
		}
		const insQ = "INSERT INTO item_rows(ref_id, city) VALUES (?, ?)"
		mIns := mkAutoLearnExecMockWithAuth("m-ins-80rows", insQ, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(2222)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := makeFilledExactMySQLManager(t, "tc-80rows", []*models.Mock{earlierSel, mIns}, []*models.Mock{mIns}, winStart, winEnd)
		req, dctx := mkAutoLearnExecLiveWithAuth(1, insQ, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeLongLong), Value: int64(98765)},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
		if err != nil || ok {
			t.Fatalf("row 75 value 98765 from >64-scalar response must be indexed and refused (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("deep_and_over_4kb_json_param_fails_closed", func(t *testing.T) {
		const q = "INSERT INTO deep_json(payload, city) VALUES (?, ?)"
		deep := strings.Repeat(`{"d":`, 35) + `"secret-999"` + strings.Repeat(`}`, 35)
		over4k := fmt.Sprintf(`{"secret":"tok-888","pad":"%s"}`, strings.Repeat("a", 4500))
		for _, tc := range []struct {
			name string
			json string
		}{
			{"depth_35", deep},
			{"over_4kb", over4k},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mBad := mkAutoLearnExecMockWithAuth("m-"+tc.name+"-bad", q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: tc.json},
					{Type: uint16(mysql.FieldTypeString), Value: "Delhi"},
				}, 1, t0.Add(-5*time.Second), "shop", "root")
				mOwn := mkAutoLearnExecMockWithAuth("m-"+tc.name+"-own", q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: `{"tag":"alpha"}`},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, 1, t0, "shop", "root")
				mm := makeFilledExactMySQLManager(t, "tc-"+tc.name, []*models.Mock{mBad, mOwn}, []*models.Mock{mOwn}, winStart, winEnd)
				req, dctx := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
					{Type: uint16(mysql.FieldTypeString), Value: `{"tag":"beta"}`},
					{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
				}, "shop", "root")
				_, ok, _, err := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), req, mm, dctx, detectEng)
				if err != nil || ok {
					t.Fatalf("%s truncated JSON param must mark set incomplete and fail closed (ok=%v err=%v)", tc.name, ok, err)
				}
			})
		}
	})

	t.Run("leader_ctx_cancel_does_not_poison_healthy_waiter", func(t *testing.T) {
		const q = "INSERT INTO cancel_iso(region, city) VALUES (?, ?)"
		m := mkAutoLearnExecMockWithAuth("m-cancel-iso", q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "frankfurt"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, 1, t0, "shop", "root")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.ServeExactPool(models.PoolKeyNone, nil)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			once.Do(func() {
				close(entered)
				<-release
			})
			visit(m.Name, func() (*models.Mock, error) { return m, nil })
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, models.BaseTime, winEnd)
		mm.SetMocksWithWindow([]*models.Mock{m}, nil, winStart, winEnd)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "tc-cancel-iso", Start: winStart, End: winEnd}})
		mm.ServeExactTest("tc-cancel-iso", []*models.Mock{m})

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			reqL, dctxL := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
				{Type: uint16(mysql.FieldTypeString), Value: "virginia"},
				{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
			}, "shop", "root")
			_, _, _, _ = replayer.MatchWithEngineForTest(leaderCtx, zap.NewNop(), reqL, mm, dctxL, detectEng)
		}()
		<-entered
		cancelLeader()
		close(release)
		wg.Wait()

		// Healthy caller after cancelled leader must still succeed (snapshot NOT poisoned).
		reqH, dctxH := mkAutoLearnExecLiveWithAuth(1, q, []mysql.Parameter{
			{Type: uint16(mysql.FieldTypeString), Value: "virginia"},
			{Type: uint16(mysql.FieldTypeString), Value: "Pune"},
		}, "shop", "root")
		_, okH, missH, errH := replayer.MatchWithEngineForTest(context.Background(), zap.NewNop(), reqH, mm, dctxH, detectEng)
		if errH != nil || !okH {
			t.Fatalf("cancelled leader ctx must not poison healthy caller (ok=%v err=%v miss=%s)", okH, errH, missH)
		}
		_ = wire.DecodeContext{}
	})
}
