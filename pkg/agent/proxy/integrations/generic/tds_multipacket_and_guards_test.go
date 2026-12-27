package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func mkCand2TDSMultiPacket(pktType byte, payload []byte, maxPktBytes int) []byte {
	allHdr := make([]byte, 22)
	binary.LittleEndian.PutUint32(allHdr[0:4], 22)
	binary.LittleEndian.PutUint32(allHdr[4:8], 18)
	binary.LittleEndian.PutUint16(allHdr[8:10], 2)
	binary.LittleEndian.PutUint32(allHdr[18:22], 1)
	full := append(allHdr, payload...)
	chunkCap := maxPktBytes - 8
	var raw []byte
	pktID := byte(1)
	for off := 0; off < len(full); off += chunkCap {
		end := off + chunkCap
		status := byte(0x00)
		if end >= len(full) {
			end = len(full)
			status = 0x01 // EOM
		}
		chunk := full[off:end]
		hdr := make([]byte, 8)
		hdr[0] = pktType
		hdr[1] = status
		binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(chunk)))
		hdr[6] = pktID
		pktID++
		raw = append(raw, hdr...)
		raw = append(raw, chunk...)
	}
	return raw
}

func mkCand2UTF16LE(s string) []byte {
	out := make([]byte, len(s)*2)
	for i := 0; i < len(s); i++ {
		out[i*2] = s[i]
	}
	return out
}

func mkCand2RPCProcHeader(procID uint16) []byte {
	var b []byte
	b = binary.LittleEndian.AppendUint16(b, 0xFFFF)
	b = binary.LittleEndian.AppendUint16(b, procID)
	b = binary.LittleEndian.AppendUint16(b, 0x0000) // option flags
	return b
}

func mkCand2RPCIntParam(val int32, status byte) []byte {
	var b []byte
	b = append(b, 0x00) // unnamed
	b = append(b, status)
	b = append(b, 0x26, 0x04, 0x04) // INTN(4), len 4
	b = binary.LittleEndian.AppendUint32(b, uint32(val))
	return b
}

func mkCand2RPCNVarCharParam(s string) []byte {
	u := mkCand2UTF16LE(s)
	var b []byte
	b = append(b, 0x00, 0x00) // unnamed, status=0
	b = append(b, 0xE7)       // NVARCHARTYPE
	if len(u) <= 8000 {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(u)))
		b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34) // collation
		b = binary.LittleEndian.AppendUint16(b, uint16(len(u)))
		b = append(b, u...)
		return b
	}
	// PLP nvarchar(max)
	b = binary.LittleEndian.AppendUint16(b, 0xFFFF)
	b = append(b, 0x09, 0x04, 0xD0, 0x00, 0x34)
	b = binary.LittleEndian.AppendUint64(b, uint64(len(u)))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(u)))
	b = append(b, u...)
	b = binary.LittleEndian.AppendUint32(b, 0) // PLP terminator
	return b
}

func mkCand2TDSRespHandle(handle int32) []byte {
	// TDS 7.2+ RETURNVALUE (0xAC) with ordinal=0, empty name, status=1, INTN(4) handle.
	var body []byte
	body = append(body, 0xAC)
	body = binary.LittleEndian.AppendUint16(body, 0) // ordinal 0
	body = append(body, 0)                           // name len 0
	body = append(body, 0x01)                        // output param
	body = binary.LittleEndian.AppendUint32(body, 0) // user type
	body = binary.LittleEndian.AppendUint16(body, 0) // flags
	body = append(body, 0x26, 0x04, 0x04)            // INTN(4), len 4
	body = binary.LittleEndian.AppendUint32(body, uint32(handle))
	hdr := make([]byte, 8)
	hdr[0] = 0x04
	hdr[1] = 0x01
	binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
	hdr[6] = 1
	return append(hdr, body...)
}

func TestGeneric_TDSMultiPacketRPC_64KB_BracketedCols_NegInline_AndOutsideGuards(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	mkBinMock := func(name string, req, resp []byte, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.GENERIC,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"connID": "c-tds-rpc"},
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				GenericRequests: []models.Payload{{
					Origin:  models.FromClient,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}},
				}},
				GenericResponses: []models.Payload{{
					Origin:  models.FromServer,
					Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}},
				}},
			},
			TestModeInfo: models.TestModeInfo{IsFiltered: true, Lifetime: models.LifetimePerTest},
		}
	}
	setupOwn := func(mocks []*models.Mock) *proxy.MockManager {
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(mocks, nil, recAt.Add(-time.Second), recAt.Add(10*time.Second))
		mm.ServeExactTest("T1", mocks)
		return mm
	}

	// Build a >4,096 B @params declaration (120 uniqueidentifier params -> ~2,500 chars -> ~5,000 B UTF-16LE).
	var declParts, phParts []string
	for i := 0; i < 120; i++ {
		declParts = append(declParts, fmt.Sprintf("@P%d uniqueidentifier", i))
		phParts = append(phParts, fmt.Sprintf("@P%d", i))
	}
	bigParamsDecl := strings.Join(declParts, ", ")
	bigSelectStmt := "SELECT id, name, status FROM orders WHERE id IN (" + strings.Join(phParts, ",") + ")"

	t.Run("tds_rpc_multipacket_rpc_0x03_sp_prepexec_select_3x_served", func(t *testing.T) {
		var payload []byte
		payload = append(payload, mkCand2RPCProcHeader(13)...) // sp_prepexec
		payload = append(payload, mkCand2RPCIntParam(0, 0x01)...)
		payload = append(payload, mkCand2RPCNVarCharParam(bigParamsDecl)...)
		payload = append(payload, mkCand2RPCNVarCharParam(bigSelectStmt)...)
		raw := mkCand2TDSMultiPacket(0x03, payload, 4096)
		if len(raw) <= 4096 {
			t.Fatalf("expected multi-packet RPC >4096 B, got %d", len(raw))
		}
		mm := setupOwn([]*models.Mock{mkBinMock("rpc-prepexec-sel", raw, []byte("RPC_SEL_OK"), recAt)})
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{raw}, mm)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("multi-packet RPC sp_prepexec SELECT call %d/3 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("tds_rpc_multipacket_rpc_0x03_sp_prepare_plus_sp_execute_select_2x_served", func(t *testing.T) {
		var prepPayload []byte
		prepPayload = append(prepPayload, mkCand2RPCProcHeader(11)...) // sp_prepare
		prepPayload = append(prepPayload, mkCand2RPCIntParam(0, 0x01)...)
		prepPayload = append(prepPayload, mkCand2RPCNVarCharParam(bigParamsDecl)...)
		prepPayload = append(prepPayload, mkCand2RPCNVarCharParam(bigSelectStmt)...)
		prepRaw := mkCand2TDSMultiPacket(0x03, prepPayload, 4096)

		var execPayload []byte
		execPayload = append(execPayload, mkCand2RPCProcHeader(12)...) // sp_execute
		execPayload = append(execPayload, mkCand2RPCIntParam(7, 0x00)...)
		execRaw := mkCand2TDSMultiPacket(0x03, execPayload, 4096)

		mPrep := mkBinMock("rpc-prep-sel", prepRaw, mkCand2TDSRespHandle(7), recAt)
		mExec := mkBinMock("rpc-exec-sel", execRaw, []byte("EXEC_SEL_OK"), recAt.Add(time.Millisecond))
		mm := setupOwn([]*models.Mock{mPrep, mExec})

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepRaw}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare MUST serve: ok=%v err=%v", ok, err)
		}
		for i := 1; i <= 2; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{execRaw}, mm)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("multi-packet sp_prepare + sp_execute SELECT call %d/2 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("tds_rpc_multipacket_rpc_0x03_sp_executesql_compound_select_insert_2nd_refused", func(t *testing.T) {
		var cols []string
		for i := 0; i < 80; i++ {
			cols = append(cols, fmt.Sprintf("[orders].[col_%02d] AS t0_r%d", i, i))
		}
		compoundStmt := "SELECT " + strings.Join(cols, ", ") + " FROM [orders] WHERE [id] = @P0; INSERT INTO [audit] ([msg]) VALUES (N'hit')"
		var payload []byte
		payload = append(payload, mkCand2RPCProcHeader(10)...) // sp_executesql
		payload = append(payload, mkCand2RPCNVarCharParam(compoundStmt)...)
		payload = append(payload, mkCand2RPCNVarCharParam("@P0 int")...)
		payload = append(payload, mkCand2RPCIntParam(5, 0x00)...)
		raw := mkCand2TDSMultiPacket(0x03, payload, 4096)
		if len(raw) <= 4096 {
			t.Fatalf("expected multi-packet compound RPC >4096 B, got %d", len(raw))
		}
		mm := setupOwn([]*models.Mock{mkBinMock("rpc-compound-write", raw, []byte("COMP_OK"), recAt)})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{raw}, mm); err != nil || !ok {
			t.Fatalf("1st compound RPC MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{raw}, mm); err == nil && ok {
			t.Fatalf("2nd multi-packet compound SELECT;INSERT RPC MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("tds_batch_rails_0x01_over_64kb_select_3x_served_and_compound_refused", func(t *testing.T) {
		// >64 KiB Rails EXEC sp_executesql (~1,100 bigint params -> >70 KiB UTF-16LE).
		var ph, decl, vals []string
		for i := 0; i < 1100; i++ {
			ph = append(ph, fmt.Sprintf("@%d", i))
			decl = append(decl, fmt.Sprintf("@%d bigint", i))
			vals = append(vals, fmt.Sprintf("@%d = %d", i, 100000+i))
		}
		selSQL := "EXEC sp_executesql N'SELECT [items].* FROM [items] WHERE [items].[order_id] IN (" + strings.Join(ph, ",") + ")', N'" + strings.Join(decl, ",") + "', " + strings.Join(vals, ",")
		rawSel := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE(selSQL), 4096)
		if len(rawSel) <= 65536 {
			t.Fatalf("expected >64 KiB Rails SELECT, got %d B", len(rawSel))
		}
		mm := setupOwn([]*models.Mock{mkBinMock("rails-70kb-sel", rawSel, []byte("SEL_70KB_OK"), recAt)})
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{rawSel}, mm)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf(">64 KiB Rails SELECT call %d/3 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}

		compSQL := selSQL + "; INSERT INTO [audit] ([msg]) VALUES (N'hit')"
		rawComp := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE(compSQL), 4096)
		mmC := setupOwn([]*models.Mock{mkBinMock("rails-70kb-comp", rawComp, []byte("COMP_70KB_OK"), recAt)})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{rawComp}, mmC); err != nil || !ok {
			t.Fatalf("1st >64 KiB compound MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{rawComp}, mmC); err == nil && ok {
			t.Fatalf("2nd >64 KiB compound SELECT;INSERT MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("tds_bracketed_write_keyword_column_names_stay_read", func(t *testing.T) {
		selSQL := "SELECT [id], [delete], [update], [create] FROM [permissions] WHERE [id] = 1"
		raw := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE(selSQL), 4096)
		mm := setupOwn([]*models.Mock{mkBinMock("tds-bracket-cols", raw, []byte("PERM_OK"), recAt)})
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{raw}, mm)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("SELECT with bracketed [delete]/[update]/[create] cols call %d/3 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("tds_negative_inline_values_refuse_amount_and_serve_duration", func(t *testing.T) {
		insRec := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("INSERT INTO [payments] ([payer], [amount]) VALUES (N'payer-01', -500)"), 4096)
		insLive := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("INSERT INTO [payments] ([payer], [amount]) VALUES (N'payer-01', -999)"), 4096)
		mmIns := setupOwn([]*models.Mock{mkBinMock("ins-neg-amt", insRec, []byte("INS_NEG_OK"), recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{insLive}, mmIns); err == nil && ok {
			t.Fatalf("inline negative INSERT amount -500->-999 MUST refuse, got resp=%+v", resp)
		}

		updRec := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("UPDATE [payments] SET [amount] = -500 WHERE [id] = 1"), 4096)
		updLive := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("UPDATE [payments] SET [amount] = -999 WHERE [id] = 1"), 4096)
		mmUpd := setupOwn([]*models.Mock{mkBinMock("upd-neg-amt", updRec, []byte("UPD_NEG_OK"), recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{updLive}, mmUpd); err == nil && ok {
			t.Fatalf("inline negative UPDATE amount -500->-999 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("tds_inner_exec_strict_write_refuses_changed_short_code", func(t *testing.T) {
		rec := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("EXEC sp_executesql N'EXEC dbo.Charge @0', N'@0 nvarchar(4)', @0 = N'a1'"), 4096)
		live := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("EXEC sp_executesql N'EXEC dbo.Charge @0', N'@0 nvarchar(4)', @0 = N'b2'"), 4096)
		mm := setupOwn([]*models.Mock{mkBinMock("inner-exec-charge", rec, []byte("CHG_OK"), recAt)})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{live}, mm); err == nil && ok {
			t.Fatalf("EXEC sp_executesql N'EXEC dbo.Charge @0' changed short code a1->b2 MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("outside_only_one_value_strictly_before_first_test_and_unused", func(t *testing.T) {
		mkStr := func(name, req, resp string, at time.Time) *models.Mock {
			return &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: at,
					ResTimestampMock: at.Add(time.Millisecond),
					GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: models.String, Data: req}}}},
					GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: models.String, Data: resp}}}},
				},
				TestModeInfo: models.TestModeInfo{Lifetime: models.LifetimeSession},
			}
		}
		qProd := "SELECT key, val, updated_at FROM settings WHERE env = 'prod' AND service = 'billing-api' AND active = 1"
		qCI := "SELECT key, val, updated_at FROM settings WHERE env = 'ci' AND service = 'billing-api' AND active = 1"
		qQA := "SELECT key, val, updated_at FROM settings WHERE env = 'qa' AND service = 'billing-api' AND active = 1"

		// (a) In the gap AFTER test-1 (BeforeFirstTest == false): changed env='ci' MUST refuse even with 1 recorded value!
		mGap := mkStr("gap-settings-prod", qProd, "SETTINGS_PROD", recAt)
		mmGap := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmGap.Close)
		mmGap.SetExactMatching(true)
		mmGap.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmGap.SetMocksWithWindow(nil, []*models.Mock{mGap}, models.BaseTime, recAt.Add(time.Hour))
		mmGap.ServeExactTest("test-1", nil)
		mmGap.ServeExactPool(models.PoolKeyNone, []string{mGap.Name})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(qCI)}, mmGap); err == nil && ok {
			t.Fatalf("only-one-value exception MUST refuse in gap after test-1, got resp=%+v", resp)
		}

		// (b) Before first test, once mStart is ALREADY USED by exact env='prod', a later changed env='qa' MUST refuse!
		mStart := mkStr("start-settings-prod", qProd, "SETTINGS_PROD", recAt)
		mmStart := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmStart.Close)
		mmStart.SetExactMatching(true)
		mmStart.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmStart.SetMocksWithWindow(nil, []*models.Mock{mStart}, models.BaseTime, recAt.Add(time.Hour))
		mmStart.ServeExactPool(models.PoolKeyNone, []string{mStart.Name})
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(qProd)}, mmStart); err != nil || !ok {
			t.Fatalf("exact startup env='prod' MUST serve first: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{[]byte(qQA)}, mmStart); err == nil && ok {
			t.Fatalf("only-one-value exception MUST refuse once the recording was already used, got resp=%+v", resp)
		}
	})

	t.Run("tds_rpc_select_with_write_word_in_bound_param_value_3x_served", func(t *testing.T) {
		var payload []byte
		payload = append(payload, mkCand2RPCProcHeader(10)...) // sp_executesql
		payload = append(payload, mkCand2RPCNVarCharParam("SELECT [id], [action] FROM [audit] WHERE [action] = @P0")...)
		payload = append(payload, mkCand2RPCNVarCharParam("@P0 nvarchar(16)")...)
		payload = append(payload, mkCand2RPCNVarCharParam("delete")...)
		raw := mkCand2TDSMultiPacket(0x03, payload, 4096)
		mm := setupOwn([]*models.Mock{mkBinMock("rpc-sel-val-delete", raw, []byte("AUDIT_DEL_OK"), recAt)})
		for i := 1; i <= 3; i++ {
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{raw}, mm)
			if err != nil || !ok || len(resp) == 0 {
				t.Fatalf("RPC SELECT with bound param value 'delete' call %d/3 MUST serve: ok=%v err=%v", i, ok, err)
			}
		}
	})

	t.Run("mock_replay_default_mapped_mock_replay_serves_changed_login7_outside_test", func(t *testing.T) {
		mkTDSLogin7 := func(pid uint32, host string) []byte {
			hostU := mkCand2UTF16LE(host)
			userU := mkCand2UTF16LE("sa_app_user")
			appU := mkCand2UTF16LE("go-mssqldb-service-v1")
			srvU := mkCand2UTF16LE("sqlserver-primary.internal:1433")
			libU := mkCand2UTF16LE("go-mssqldb")
			dbU := mkCand2UTF16LE("billing_production")
			fixedLen := 94
			var tail []byte
			off := fixedLen
			setOffLen := func(body []byte, pos int, b []byte, chars int) {
				binary.LittleEndian.PutUint16(body[pos:pos+2], uint16(off))
				binary.LittleEndian.PutUint16(body[pos+2:pos+4], uint16(chars))
				tail = append(tail, b...)
				off += len(b)
			}
			body := make([]byte, fixedLen)
			binary.LittleEndian.PutUint32(body[4:8], 0x74000004) // TDS 7.4
			binary.LittleEndian.PutUint32(body[8:12], 4096)      // packet size
			binary.LittleEndian.PutUint32(body[16:20], pid)      // ClientPID
			setOffLen(body, 36, hostU, len(host))
			setOffLen(body, 40, userU, len("sa_app_user"))
			setOffLen(body, 48, appU, len("go-mssqldb-service-v1"))
			setOffLen(body, 52, srvU, len("sqlserver-primary.internal:1433"))
			setOffLen(body, 60, libU, len("go-mssqldb"))
			setOffLen(body, 68, dbU, len("billing_production"))
			body = append(body, tail...)
			binary.LittleEndian.PutUint32(body[0:4], uint32(len(body)))
			hdr := make([]byte, 8)
			hdr[0] = 0x10 // Login7
			hdr[1] = 0x01 // EOM
			binary.BigEndian.PutUint16(hdr[2:4], uint16(8+len(body)))
			hdr[6] = 1
			return append(hdr, body...)
		}
		recLogin := mkTDSLogin7(1001, "dev-laptop-01")
		liveLogin := mkTDSLogin7(9876, "ci-runner-99")
		mLogin := mkBinMock("tds-login7-start", recLogin, []byte("LOGIN7_ACK"), recAt)
		mLogin.TestModeInfo.IsFiltered = false
		mLogin.TestModeInfo.Lifetime = models.LifetimeSession

		// Default-mode (KEPLOY_PROVEN unset) keploy mock replay with per-test mappings
		// (SetExactMatching(true) + SetMockReplaySession(true) + SetScopedSuite(true)),
		// ExactServing=false, no scope open -> Login7 with new ClientPID/host MUST serve!
		t.Setenv("KEPLOY_PROVEN", "")
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetMockReplaySession(true)
		mm.SetScopedSuite(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mLogin}, models.BaseTime, recAt.Add(time.Hour))

		ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLogin}, mm)
		if err != nil || !ok || len(resp) == 0 {
			t.Fatalf("default-mode mapped mock replay Login7 with changed ClientPID/host MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Contrast: when ExactServing=true (KEPLOY_PROVEN=1) + MockReplaySession=true,
		// changed Login7 stays strictly refused (mockReplayExactOnly holds).
		t.Setenv("KEPLOY_PROVEN", "1")
		mLogin2 := mkBinMock("tds-login7-strict", recLogin, []byte("LOGIN7_ACK"), recAt)
		mLogin2.TestModeInfo.IsFiltered = false
		mLogin2.TestModeInfo.Lifetime = models.LifetimeSession
		mmStrict := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmStrict.Close)
		mmStrict.SetExactMatching(true)
		mmStrict.SetMockReplaySession(true)
		mmStrict.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmStrict.SetMocksWithWindow(nil, []*models.Mock{mLogin2}, models.BaseTime, recAt.Add(time.Hour))
		mmStrict.ServeExactPool(models.PoolKeyNone, []string{mLogin2.Name})
		if ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{liveLogin}, mmStrict); err2 == nil && ok2 {
			t.Fatalf("strict contrast: KEPLOY_PROVEN=1 ExactServing+MockReplaySession MUST still refuse changed Login7, got resp=%+v", resp2)
		}
	})
}

func mkTDSGUIDParam(name string, guid [16]byte) []byte {
	var b []byte
	u := mkCand2UTF16LE(name)
	b = append(b, byte(len(name)))
	b = append(b, u...)
	b = append(b, 0x00, 0x24, 0x10, 0x10) // status=0, GUIDTYPE(0x24), maxLen=16, actLen=16
	return append(b, guid[:]...)
}

func mkTDSVarBin16Param(name string, raw [16]byte) []byte {
	var b []byte
	u := mkCand2UTF16LE(name)
	b = append(b, byte(len(name)))
	b = append(b, u...)
	b = append(b, 0x00, 0xA5) // status=0, BIGVARBINTYPE(0xA5)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 16)
	return append(b, raw[:]...)
}

func mkTDSDateTime2Param(name string, at time.Time) []byte {
	var b []byte
	u := mkCand2UTF16LE(name)
	b = append(b, byte(len(name)))
	b = append(b, u...)
	b = append(b, 0x00, 0x2A, 0x07, 0x08) // status=0, DATETIME2TYPE(0x2A), scale=7, len=8
	utc := at.UTC()
	dayStart := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	ticks := uint64(utc.Sub(dayStart).Nanoseconds() / 100)
	b = append(b, byte(ticks), byte(ticks>>8), byte(ticks>>16), byte(ticks>>24), byte(ticks>>32))
	epoch0001 := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	days := uint32(dayStart.Sub(epoch0001) / (24 * time.Hour))
	return append(b, byte(days), byte(days>>8), byte(days>>16))
}

// TestGeneric_TDSSelect_NeverRecordedUUIDRefusedInOwnUnusedTest proves that a
// SQL Server (MS-TDS) SELECT looking up a never-recorded 16-byte UUID inside
// an open test refuses an own unused recording instead of returning another
// customer's row, while the recorded UUID afterwards still gets its own row
// and INSERT / INSERT-then-SELECT-same-UUID / moved-timestamp SELECT still serve.
func TestGeneric_TDSSelect_NeverRecordedUUIDRefusedInOwnUnusedTest(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	// MS-TDS stores d3 (bytes 6..7) little-endian, so version 4 sits in byte 7.
	guidA := [16]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x47, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0x01}
	guidB := [16]byte{0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x43, 0x92, 0x11, 0xfe, 0xdc, 0xba, 0x98, 0x76, 0x02}
	guidC := [16]byte{0xde, 0xad, 0xbe, 0xef, 0x12, 0x34, 0x67, 0x45, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x03}

	mkBinMock := func(name string, req, resp []byte, at time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: at,
				ResTimestampMock: at.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "config", "connID": "tds-guid-conn"},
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
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}

	setupInTestWithOther := func(t *testing.T, testName string, own, other []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		all := append(append([]*models.Mock(nil), own...), other...)
		if len(other) > 0 {
			mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
				for _, m := range all {
					cp := m.DeepCopy()
					if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
						break
					}
				}
				return nil
			})
		}
		mm.SetMocksWithWindow(all, nil, recAt.Add(-time.Second), recAt.Add(time.Hour))
		mm.ServeExactTest(testName, own)
		return mm
	}
	setupInTest := func(t *testing.T, testName string, own []*models.Mock) *proxy.MockManager {
		return setupInTestWithOther(t, testName, own, nil)
	}

	mkSelectGUID := func(guid [16]byte) []byte {
		body := mkCand2RPCProcHeader(10) // sp_executesql
		body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM customers WHERE id = @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		body = append(body, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}

	mkSelectVarBin16 := func(raw [16]byte) []byte {
		body := mkCand2RPCProcHeader(10) // sp_executesql
		body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM customers WHERE id = @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 varbinary(16)")...)
		body = append(body, mkTDSVarBin16Param("@p1", raw)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}

	mkInsertGUID := func(guid [16]byte) []byte {
		body := mkCand2RPCProcHeader(10) // sp_executesql
		body = append(body, mkCand2RPCNVarCharParam("INSERT INTO orders (id, status) VALUES (@p1, N'NEW')")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		body = append(body, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}

	t.Run("sp_executesql_0x24_guid_select_refuses_foreign_recorded_then_serves_exact", func(t *testing.T) {
		mOwn := mkBinMock("tds-sel-guid-a", mkSelectGUID(guidA), []byte("ROW-CUST-A"), recAt)
		mOther := mkBinMock("tds-sel-guid-b-other", mkSelectGUID(guidB), []byte("ROW-CUST-B"), recAt.Add(10*time.Second))
		mm := setupInTestWithOther(t, "test-1", []*models.Mock{mOwn}, []*models.Mock{mOther})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidB)}, mm); err == nil && ok {
			t.Fatalf("SELECT by another recording's 0x24 GUID MUST refuse own unused recording, got resp=%+v", resp)
		}
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidA)}, mm)
		if errA != nil || !okA || len(respA) == 0 || respA[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-CUST-A")) {
			t.Fatalf("recorded 0x24 GUID A afterwards MUST still serve own row: ok=%v resp=%+v err=%v", okA, respA, errA)
		}
	})

	t.Run("sp_executesql_0xa5_varbinary16_select_refuses_foreign_recorded_then_serves_exact", func(t *testing.T) {
		mOwn := mkBinMock("tds-sel-bin16-a", mkSelectVarBin16(guidA), []byte("ROW-BIN-A"), recAt)
		mOther := mkBinMock("tds-sel-bin16-b-other", mkSelectVarBin16(guidB), []byte("ROW-BIN-B"), recAt.Add(10*time.Second))
		mm := setupInTestWithOther(t, "test-1", []*models.Mock{mOwn}, []*models.Mock{mOther})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectVarBin16(guidB)}, mm); err == nil && ok {
			t.Fatalf("SELECT by another recording's 0xA5 varbinary(16) UUID MUST refuse own unused recording, got resp=%+v", resp)
		}
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectVarBin16(guidA)}, mm)
		if errA != nil || !okA || len(respA) == 0 || respA[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-BIN-A")) {
			t.Fatalf("recorded 0xA5 varbinary(16) UUID A afterwards MUST serve: ok=%v resp=%+v err=%v", okA, respA, errA)
		}
	})

	t.Run("sql_batch_0x01_uuid_select_refuses_foreign_recorded_then_serves_exact", func(t *testing.T) {
		uA := "11111111-2222-4333-8444-555555555551"
		uB := "99999999-8888-4777-8666-555555555552"
		reqA := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("SELECT id, name FROM customers WHERE id = '"+uA+"'"), 4096)
		reqB := mkCand2TDSMultiPacket(0x01, mkCand2UTF16LE("SELECT id, name FROM customers WHERE id = '"+uB+"'"), 4096)
		mOwn := mkBinMock("tds-batch-uuid-a", reqA, []byte("ROW-BATCH-A"), recAt)
		mOther := mkBinMock("tds-batch-uuid-b-other", reqB, []byte("ROW-BATCH-B"), recAt.Add(10*time.Second))
		mm := setupInTestWithOther(t, "test-1", []*models.Mock{mOwn}, []*models.Mock{mOther})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqB}, mm); err == nil && ok {
			t.Fatalf("SQL batch SELECT by another recording's UUID MUST refuse own unused recording, got resp=%+v", resp)
		}
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{reqA}, mm)
		if errA != nil || !okA || len(respA) == 0 || respA[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-BATCH-A")) {
			t.Fatalf("SQL batch SELECT recorded UUID A afterwards MUST serve: ok=%v resp=%+v err=%v", okA, respA, errA)
		}
	})

	t.Run("sp_executesql_nvarchar_uuid_select_refuses_foreign_recorded_then_serves_exact", func(t *testing.T) {
		uA := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
		uB := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
		mkSelText := func(u string) []byte {
			body := mkCand2RPCProcHeader(10) // sp_executesql
			body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM customers WHERE id = @p1")...)
			body = append(body, mkCand2RPCNVarCharParam("@p1 nvarchar(36)")...)
			body = append(body, mkCand2RPCNVarCharParam(u)...)
			return mkCand2TDSMultiPacket(0x03, body, 4096)
		}
		mOwn := mkBinMock("tds-sel-nvc-uuid-a", mkSelText(uA), []byte("ROW-NVC-A"), recAt)
		mOther := mkBinMock("tds-sel-nvc-uuid-b-other", mkSelText(uB), []byte("ROW-NVC-B"), recAt.Add(10*time.Second))
		mm := setupInTestWithOther(t, "test-1", []*models.Mock{mOwn}, []*models.Mock{mOther})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelText(uB)}, mm); err == nil && ok {
			t.Fatalf("sp_executesql nvarchar UUID SELECT by another recording's UUID MUST refuse, got resp=%+v", resp)
		}
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelText(uA)}, mm)
		if errA != nil || !okA || len(respA) == 0 || respA[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-NVC-A")) {
			t.Fatalf("sp_executesql nvarchar UUID SELECT recorded A afterwards MUST serve: ok=%v resp=%+v err=%v", okA, respA, errA)
		}
	})

	t.Run("sp_execute_prepared_select_0x24_guid_refuses_foreign_recorded_then_serves_exact", func(t *testing.T) {
		prepBody := mkCand2RPCProcHeader(11) // sp_prepare
		prepBody = append(prepBody, mkCand2RPCIntParam(0, 0x01)...)
		prepBody = append(prepBody, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		prepBody = append(prepBody, mkCand2RPCNVarCharParam("SELECT id, name FROM customers WHERE id = @p1")...)
		prepReq := mkCand2TDSMultiPacket(0x03, prepBody, 4096)

		mkExec := func(guid [16]byte) []byte {
			b := mkCand2RPCProcHeader(12) // sp_execute
			b = append(b, mkCand2RPCIntParam(7, 0x00)...)
			b = append(b, mkTDSGUIDParam("@p1", guid)...)
			return mkCand2TDSMultiPacket(0x03, b, 4096)
		}
		mPrep := mkBinMock("tds-prep-sel-guid", prepReq, mkCand2TDSRespHandle(7), recAt)
		mExec := mkBinMock("tds-exec-sel-guid-a", mkExec(guidA), []byte("ROW-PREP-A"), recAt.Add(time.Millisecond))
		mOther := mkBinMock("tds-exec-sel-guid-b-other", mkExec(guidB), []byte("ROW-PREP-B"), recAt.Add(10*time.Second))
		mm := setupInTestWithOther(t, "test-1", []*models.Mock{mPrep, mExec}, []*models.Mock{mOther})

		okP, _, errP := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepReq}, mm)
		if errP != nil || !okP {
			t.Fatalf("sp_prepare MUST serve: ok=%v err=%v", okP, errP)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExec(guidB)}, mm); err == nil && ok {
			t.Fatalf("sp_execute prepared SELECT by another recording's 0x24 GUID MUST refuse, got resp=%+v", resp)
		}
		okA, respA, errA := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExec(guidA)}, mm)
		if errA != nil || !okA || len(respA) == 0 || respA[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("ROW-PREP-A")) {
			t.Fatalf("sp_execute prepared SELECT recorded 0x24 GUID A afterwards MUST serve: ok=%v resp=%+v err=%v", okA, respA, errA)
		}
	})

	t.Run("controls_insert_uuid_and_insert_then_select_bound_and_moved_timestamp", func(t *testing.T) {
		// Control 1: never-recorded INSERT with new 16-byte GUID inside test 2 serves.
		mInsOnly := mkBinMock("tds-ins-guid-a", mkInsertGUID(guidA), []byte("INS-OK"), recAt)
		mmIns := setupInTest(t, "test-2", []*models.Mock{mInsOnly})
		okI, respI, errI := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsertGUID(guidB)}, mmIns)
		if errI != nil || !okI || len(respI) == 0 {
			t.Fatalf("INSERT with new 0x24 GUID inside test 2 MUST serve: ok=%v resp=%+v err=%v", okI, respI, errI)
		}

		// Control 2: INSERT mints guidB (bound to guidA) -> SELECT with SAME guidB serves;
		// SELECT with a DIFFERENT never-recorded guidC still refuses.
		t.Setenv("KEPLOY_PROVEN", "1")
		mIns := mkBinMock("tds-ins-bind", mkInsertGUID(guidA), []byte("INS-OK"), recAt)
		mSel1 := mkBinMock("tds-sel-bind-1", mkSelectGUID(guidA), []byte("ROW-BOUND"), recAt.Add(time.Millisecond))
		mSel2 := mkBinMock("tds-sel-bind-2", mkSelectGUID(guidA), []byte("ROW-OTHER"), recAt.Add(2*time.Millisecond))
		mmBind := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mmBind.Close)
		mmBind.SetExactMatching(true)
		mmBind.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-3", Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)}})
		mmBind.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mIns, mSel1, mSel2} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmBind.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mmBind.SetMocksWithWindow([]*models.Mock{mIns, mSel1, mSel2}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmBind.ServeExactTest("test-3", []*models.Mock{mIns, mSel1, mSel2})
		ksBind := dynamicval.NewKnownSet()
		ksBind.Freeze()
		mmBind.SetInboundOrigin(ksBind, false)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsertGUID(guidB)}, mmBind); err != nil || !ok {
			t.Fatalf("INSERT minting guidB MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidB)}, mmBind); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("SELECT using same bound guidB created by INSERT in same test MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidC)}, mmBind); err == nil && ok {
			t.Fatalf("SELECT using different unbound guidC MUST still refuse, got resp=%+v", resp)
		}

		// Control 3: SELECT with SAME guidA + moved datetime2 timestamp still serves.
		mkSelectGUIDAndTime := func(guid [16]byte, ts time.Time) []byte {
			body := mkCand2RPCProcHeader(10)
			body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM customers WHERE id = @p1 AND updated_at >= @p2")...)
			body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier,@p2 datetime2")...)
			body = append(body, mkTDSGUIDParam("@p1", guid)...)
			body = append(body, mkTDSDateTime2Param("@p2", ts)...)
			return mkCand2TDSMultiPacket(0x03, body, 4096)
		}
		mTS := mkBinMock("tds-sel-ts", mkSelectGUIDAndTime(guidA, recAt), []byte("ROW-TS-OK"), recAt)
		mmTS := setupInTest(t, "test-4", []*models.Mock{mTS})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUIDAndTime(guidA, recAt.Add(time.Minute))}, mmTS); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("SELECT with same GUID + moved datetime2 timestamp MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})
}

func TestGeneric_TDSSelect_SelfCreatedAndTemplatedIDs(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 3, 30, 0, 0, time.UTC)

	// MS-TDS 16-byte GUIDs and their exact canonical UUID strings (formatTDSGUID:
	// d1 LE, d2 LE, d3 LE, d4 BE).
	guidA := [16]byte{0x0b, 0xc1, 0x7a, 0xf4, 0xcc, 0x58, 0x72, 0x43, 0xa5, 0x67, 0x0e, 0x02, 0xb2, 0xc3, 0xd4, 0x79}
	uA := "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	guidB := [16]byte{0x4d, 0xeb, 0x1d, 0x9b, 0x7d, 0x3b, 0xad, 0x4b, 0x9b, 0xdd, 0x2b, 0x0d, 0x7b, 0x3d, 0xcb, 0x6d}
	uB := "9b1deb4d-3b7d-4bad-9bdd-2b0d7b3dcb6d"
	guidC := [16]byte{0x55, 0x44, 0x33, 0x22, 0x77, 0x66, 0x99, 0x48, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11}
	uC := "22334455-6677-4899-aabb-ccddeeff0011"

	mkBinMock := func(name string, req, resp []byte, ts time.Time, lt models.Lifetime) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "config", "connID": "tds-guid-conn"},
				GenericRequests: []models.Payload{
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}},
				},
				GenericResponses: []models.Payload{
					{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}},
				},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: lt == models.LifetimePerTest,
				Lifetime:   lt,
			},
		}
	}

	setupInTest := func(t *testing.T, testName string, own []*models.Mock, ks *dynamicval.KnownSet) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testName, Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest(testName, own)
		if ks == nil {
			ks = dynamicval.NewKnownSet()
		}
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	mkSelectGUID := func(guid [16]byte) []byte {
		body := mkCand2RPCProcHeader(10)
		body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM orders WHERE id = @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		body = append(body, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}
	mkInsertGUID := func(guid [16]byte) []byte {
		body := mkCand2RPCProcHeader(10)
		body = append(body, mkCand2RPCNVarCharParam("INSERT INTO orders (id, status) VALUES (@p1, N'NEW')")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		body = append(body, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}
	mkUpdateGUID := func(guid [16]byte) []byte {
		body := mkCand2RPCProcHeader(10)
		body = append(body, mkCand2RPCNVarCharParam("UPDATE orders SET status = N'PAID' WHERE id = @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		body = append(body, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}
	mkSelectVarBin16 := func(raw [16]byte) []byte {
		body := mkCand2RPCProcHeader(10)
		body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM orders WHERE id = @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 varbinary(16)")...)
		body = append(body, mkTDSVarBin16Param("@p1", raw)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}
	mkSelectNVarChar := func(val string) []byte {
		body := mkCand2RPCProcHeader(10)
		body = append(body, mkCand2RPCNVarCharParam("SELECT id, name FROM orders WHERE id = @p1")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 nvarchar(36)")...)
		body = append(body, mkCand2RPCNVarCharParam(val)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}
	mkInsertNVarChar := func(val string) []byte {
		body := mkCand2RPCProcHeader(10)
		body = append(body, mkCand2RPCNVarCharParam("INSERT INTO orders (id, status) VALUES (@p1, N'NEW')")...)
		body = append(body, mkCand2RPCNVarCharParam("@p1 nvarchar(36)")...)
		body = append(body, mkCand2RPCNVarCharParam(val)...)
		return mkCand2TDSMultiPacket(0x03, body, 4096)
	}

	t.Run("b1_select_then_insert_0x24_guid", func(t *testing.T) {
		mSel := mkBinMock("jpa-sel-0x24", mkSelectGUID(guidA), []byte("EMPTY-0-ROWS"), recAt, models.LifetimePerTest)
		mIns := mkBinMock("jpa-ins-0x24", mkInsertGUID(guidA), []byte("INS-1-ROW"), recAt.Add(time.Millisecond), models.LifetimePerTest)
		mm := setupInTest(t, "test-jpa-0x24", []*models.Mock{mSel, mIns}, nil)

		okS, respS, errS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidB)}, mm)
		if errS != nil || !okS || len(respS) == 0 {
			t.Fatalf("SELECT before INSERT with fresh 0x24 GUID MUST serve: ok=%v resp=%+v err=%v", okS, respS, errS)
		}
		okI, respI, errI := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsertGUID(guidB)}, mm)
		if errI != nil || !okI || len(respI) == 0 {
			t.Fatalf("subsequent INSERT with bound 0x24 GUID MUST serve: ok=%v resp=%+v err=%v", okI, respI, errI)
		}
	})

	t.Run("b1_select_then_insert_nvarchar36", func(t *testing.T) {
		mSel := mkBinMock("jpa-sel-nvc", mkSelectNVarChar(uA), []byte("EMPTY-0-ROWS"), recAt, models.LifetimePerTest)
		mIns := mkBinMock("jpa-ins-nvc", mkInsertNVarChar(uA), []byte("INS-1-ROW"), recAt.Add(time.Millisecond), models.LifetimePerTest)
		mm := setupInTest(t, "test-jpa-nvc", []*models.Mock{mSel, mIns}, nil)

		okS, respS, errS := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectNVarChar(uB)}, mm)
		if errS != nil || !okS || len(respS) == 0 {
			t.Fatalf("SELECT before INSERT with fresh nvarchar(36) UUID MUST serve: ok=%v resp=%+v err=%v", okS, respS, errS)
		}
		okI, respI, errI := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsertNVarChar(uB)}, mm)
		if errI != nil || !okI || len(respI) == 0 {
			t.Fatalf("subsequent INSERT with bound nvarchar(36) UUID MUST serve: ok=%v resp=%+v err=%v", okI, respI, errI)
		}
	})

	t.Run("b1_select_then_insert_sp_execute", func(t *testing.T) {
		prepSelBody := mkCand2RPCProcHeader(11)
		prepSelBody = append(prepSelBody, mkCand2RPCIntParam(0, 0x01)...)
		prepSelBody = append(prepSelBody, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		prepSelBody = append(prepSelBody, mkCand2RPCNVarCharParam("SELECT id, name FROM orders WHERE id = @p1")...)
		prepSelReq := mkCand2TDSMultiPacket(0x03, prepSelBody, 4096)

		prepInsBody := mkCand2RPCProcHeader(11)
		prepInsBody = append(prepInsBody, mkCand2RPCIntParam(0, 0x01)...)
		prepInsBody = append(prepInsBody, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		prepInsBody = append(prepInsBody, mkCand2RPCNVarCharParam("INSERT INTO orders (id) VALUES (@p1)")...)
		prepInsReq := mkCand2TDSMultiPacket(0x03, prepInsBody, 4096)

		mkExec := func(handle int32, guid [16]byte) []byte {
			b := mkCand2RPCProcHeader(12)
			b = append(b, mkCand2RPCIntParam(handle, 0x00)...)
			b = append(b, mkTDSGUIDParam("@p1", guid)...)
			return mkCand2TDSMultiPacket(0x03, b, 4096)
		}

		mPrepSel := mkBinMock("jpa-prep-sel", prepSelReq, mkCand2TDSRespHandle(11), recAt, models.LifetimePerTest)
		mPrepIns := mkBinMock("jpa-prep-ins", prepInsReq, mkCand2TDSRespHandle(12), recAt.Add(time.Millisecond), models.LifetimePerTest)
		mExecSel := mkBinMock("jpa-exec-sel", mkExec(11, guidA), []byte("EMPTY-0-ROWS"), recAt.Add(2*time.Millisecond), models.LifetimePerTest)
		mExecIns := mkBinMock("jpa-exec-ins", mkExec(12, guidA), []byte("INS-1-ROW"), recAt.Add(3*time.Millisecond), models.LifetimePerTest)
		mm := setupInTest(t, "test-jpa-exec", []*models.Mock{mPrepSel, mPrepIns, mExecSel, mExecIns}, nil)

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSelReq}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare SELECT MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepInsReq}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare INSERT MUST serve: ok=%v err=%v", ok, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExec(11, guidB)}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("sp_execute SELECT before INSERT with fresh 0x24 GUID MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkExec(12, guidB)}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("sp_execute INSERT with bound 0x24 GUID MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("b1_control_existing_row_in_select_response_refuses_foreign", func(t *testing.T) {
		// SELECT returns existing row carrying guidA, followed by UPDATE guidA;
		// another recording in the set carries guidB -> real conflict MUST refuse.
		respWithRow := append([]byte("ROW-EXISTING-"), guidA[:]...)
		mSel := mkBinMock("upd-sel-0x24", mkSelectGUID(guidA), respWithRow, recAt, models.LifetimePerTest)
		mUpd := mkBinMock("upd-upd-0x24", mkUpdateGUID(guidA), []byte("UPD-1-ROW"), recAt.Add(time.Millisecond), models.LifetimePerTest)
		mOther := mkBinMock("upd-other-cust-b", mkSelectGUID(guidB), []byte("ROW-OTHER-B"), recAt.Add(10*time.Second), models.LifetimePerTest)
		mm := setupInTest(t, "test-upd-ctrl", []*models.Mock{mSel, mUpd}, nil)
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mSel, mUpd, mOther} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetMocksWithWindow([]*models.Mock{mSel, mUpd}, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest("test-upd-ctrl", []*models.Mock{mSel, mUpd})

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidB)}, mm); err == nil && ok {
			t.Fatalf("foreign SELECT with another recording's UUID before UPDATE MUST refuse, got resp=%+v", resp)
		}
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidA)}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("exact recorded SELECT A afterwards MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}
	})

	t.Run("b1_control_inbound_known_id_without_pair_refuses_foreign", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		ks.AddInbound(uA)
		mSel := mkBinMock("inb-sel-nvc", mkSelectNVarChar(uA), []byte("EMPTY-0-ROWS"), recAt, models.LifetimePerTest)
		mIns := mkBinMock("inb-ins-nvc", mkInsertNVarChar(uA), []byte("INS-1-ROW"), recAt.Add(time.Millisecond), models.LifetimePerTest)
		mm := setupInTest(t, "test-inb-ctrl", []*models.Mock{mSel, mIns}, ks)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectNVarChar(uB)}, mm); err == nil && ok {
			t.Fatalf("foreign SELECT when recorded UUID came from inbound request MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("b2_templated_inbound_text_nvarchar36", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		ks.AddInbound(uA)
		ks.AddInboundPair(uA, uB)
		mSel := mkBinMock("tpl-sel-nvc", mkSelectNVarChar(uA), []byte("ROW-ORDER-A"), recAt, models.LifetimePerTest)
		mm := setupInTest(t, "test-tpl-nvc", []*models.Mock{mSel}, ks)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectNVarChar(uC)}, mm); err == nil && ok {
			t.Fatalf("unrelated foreign UUID C MUST still refuse, got resp=%+v", resp)
		}
		okB, respB, errB := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectNVarChar(uB)}, mm)
		if errB != nil || !okB || len(respB) == 0 {
			t.Fatalf("templated inbound nvarchar(36) UUID pair (uA->uB) MUST serve: ok=%v resp=%+v err=%v", okB, respB, errB)
		}
	})

	t.Run("b2_templated_inbound_0x24_guid", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		ks.AddInbound(uA)
		ks.AddInboundPair(uA, uB)
		mSel := mkBinMock("tpl-sel-0x24", mkSelectGUID(guidA), []byte("ROW-ORDER-A"), recAt, models.LifetimePerTest)
		mm := setupInTest(t, "test-tpl-0x24", []*models.Mock{mSel}, ks)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidC)}, mm); err == nil && ok {
			t.Fatalf("unrelated foreign 0x24 GUID C MUST still refuse, got resp=%+v", resp)
		}
		okB, respB, errB := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidB)}, mm)
		if errB != nil || !okB || len(respB) == 0 {
			t.Fatalf("templated inbound 0x24 GUID pair (uA->uB) MUST serve: ok=%v resp=%+v err=%v", okB, respB, errB)
		}
	})

	t.Run("b2_templated_inbound_0xa5_varbinary16", func(t *testing.T) {
		ks := dynamicval.NewKnownSet()
		ks.AddInbound(uA)
		ks.AddInboundPair(uA, uB)
		mSel := mkBinMock("tpl-sel-0xa5", mkSelectVarBin16(guidA), []byte("ROW-ORDER-A"), recAt, models.LifetimePerTest)
		mm := setupInTest(t, "test-tpl-0xa5", []*models.Mock{mSel}, ks)

		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectVarBin16(guidC)}, mm); err == nil && ok {
			t.Fatalf("unrelated foreign 0xA5 varbinary(16) C MUST still refuse, got resp=%+v", resp)
		}
		okB, respB, errB := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectVarBin16(guidB)}, mm)
		if errB != nil || !okB || len(respB) == 0 {
			t.Fatalf("templated inbound 0xA5 varbinary(16) pair (uA->uB) MUST serve: ok=%v resp=%+v err=%v", okB, respB, errB)
		}
	})

	t.Run("check153_non_uuid_app_made_short_token_select_allowed", func(t *testing.T) {
		mkSelTok := func(tok string) []byte {
			body := mkCand2RPCProcHeader(10)
			body = append(body, mkCand2RPCNVarCharParam("SELECT id FROM tokens WHERE nonce = @p1")...)
			body = append(body, mkCand2RPCNVarCharParam("@p1 nvarchar(64)")...)
			body = append(body, mkCand2RPCNVarCharParam(tok)...)
			return mkCand2TDSMultiPacket(0x03, body, 4096)
		}
		mSel := mkBinMock("tok-sel-1", mkSelTok("tok_a1b2c3d4e5f6a7b8c9d0e1f2"), []byte("EMPTY-0-ROWS"), recAt, models.LifetimePerTest)
		mm := setupInTest(t, "test-tok-153", []*models.Mock{mSel}, nil)

		okT, respT, errT := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelTok("tok_9f8e7d6c5b4a392817061524")}, mm)
		if errT != nil || !okT || len(respT) == 0 {
			t.Fatalf("SELECT with non-UUID app-made token MUST serve (scoped to UUIDs only): ok=%v resp=%+v err=%v", okT, respT, errT)
		}
	})

	t.Run("startup_select_before_first_test_new_server_uuid_allowed", func(t *testing.T) {
		// Hangfire/Quartz style startup SELECT with a fresh server UUID strictly
		// before the first test begins (outside every test recording).
		mBoot0x24 := mkBinMock("boot-sel-0x24", mkSelectGUID(guidA), []byte("BOOT-ROW-24"), recAt.Add(-2*time.Minute), models.LifetimeSession)
		mBootNVC := mkBinMock("boot-sel-nvc", mkSelectNVarChar(uA), []byte("BOOT-ROW-NVC"), recAt.Add(-time.Minute), models.LifetimeSession)
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: "test-1", Start: recAt, End: recAt.Add(time.Hour)}})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(nil, []*models.Mock{mBoot0x24, mBootNVC}, models.BaseTime, recAt.Add(-10*time.Second))

		ok1, resp1, err1 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(guidB)}, mm)
		if err1 != nil || !ok1 || len(resp1) == 0 {
			t.Fatalf("startup SELECT (0x24) before first test with new server UUID MUST serve: ok=%v resp=%+v err=%v", ok1, resp1, err1)
		}
		ok2, resp2, err2 := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectNVarChar(uB)}, mm)
		if err2 != nil || !ok2 || len(resp2) == 0 {
			t.Fatalf("startup SELECT (nvarchar) before first test with new server UUID MUST serve: ok=%v resp=%+v err=%v", ok2, resp2, err2)
		}
	})
}

func TestGeneric_TDSSelect_BatchedInsertAndBindingConflictAndScale(t *testing.T) {
	ctx := context.Background()
	recAt := time.Date(2026, 12, 27, 4, 10, 0, 0, time.UTC)

	mkGUID := func(seed byte, tag byte) [16]byte {
		return [16]byte{
			seed, tag, 0x33, 0x44,
			0x55, 0x66, 0x77, 0x48,
			0x9a, 0xbc, 0xde, 0xf0,
			seed ^ 0x5a, tag ^ 0xa5, 0x12, 0x34,
		}
	}
	fmtUUID := func(b [16]byte) string {
		d1 := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
		d2 := uint16(b[4]) | uint16(b[5])<<8
		d3 := uint16(b[6]) | uint16(b[7])<<8
		d4 := uint16(b[8])<<8 | uint16(b[9])
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%02x%02x%02x%02x%02x%02x",
			d1, d2, d3, d4, b[10], b[11], b[12], b[13], b[14], b[15])
	}

	mkBinMock := func(name string, req, resp []byte, ts time.Time) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.GENERIC,
			Name:    name,
			Spec: models.MockSpec{
				ReqTimestampMock: ts,
				ResTimestampMock: ts.Add(time.Millisecond),
				Metadata:         map[string]string{"type": "config", "connID": "tds-batch-conn"},
				GenericRequests: []models.Payload{
					{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}},
				},
				GenericResponses: []models.Payload{
					{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}},
				},
			},
			TestModeInfo: models.TestModeInfo{
				IsFiltered: true,
				Lifetime:   models.LifetimePerTest,
			},
		}
	}

	setupInTest := func(t *testing.T, testName string, own []*models.Mock) *proxy.MockManager {
		t.Helper()
		mm := proxy.NewMockManager(nil, nil, zap.NewNop())
		t.Cleanup(mm.Close)
		mm.SetExactMatching(true)
		mm.SeedRecordedWindows([]models.TestWindow{{TestCase: testName, Start: recAt.Add(-time.Second), End: recAt.Add(time.Hour)}})
		mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range own {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mm.SetAppClock(func(time.Time) (time.Time, bool) { return recAt.Add(time.Minute), true })
		mm.SetMocksWithWindow(own, nil, models.BaseTime, recAt.Add(time.Hour))
		mm.ServeExactTest(testName, own)
		ks := dynamicval.NewKnownSet()
		ks.Freeze()
		mm.SetInboundOrigin(ks, false)
		return mm
	}

	mkPrep := func(paramDecl, sql string) []byte {
		b := mkCand2RPCProcHeader(11)
		b = append(b, mkCand2RPCIntParam(0, 0x01)...)
		b = append(b, mkCand2RPCNVarCharParam(paramDecl)...)
		b = append(b, mkCand2RPCNVarCharParam(sql)...)
		return mkCand2TDSMultiPacket(0x03, b, 4096)
	}
	mkExecGUIDBody := func(handle int32, guid [16]byte) []byte {
		b := mkCand2RPCProcHeader(12)
		b = append(b, mkCand2RPCIntParam(handle, 0x00)...)
		b = append(b, mkTDSGUIDParam("@p1", guid)...)
		return b
	}
	mkExecNVCBody := func(handle int32, u string) []byte {
		b := mkCand2RPCProcHeader(12)
		b = append(b, mkCand2RPCIntParam(handle, 0x00)...)
		b = append(b, mkCand2RPCNVarCharParam(u)...)
		return b
	}
	mkSelectGUID := func(guid [16]byte) []byte {
		b := mkCand2RPCProcHeader(10)
		b = append(b, mkCand2RPCNVarCharParam("SELECT id, name FROM orders WHERE id = @p1")...)
		b = append(b, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		b = append(b, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, b, 4096)
	}
	mkInsertGUID := func(guid [16]byte) []byte {
		b := mkCand2RPCProcHeader(10)
		b = append(b, mkCand2RPCNVarCharParam("INSERT INTO orders (id, status) VALUES (@p1, N'NEW')")...)
		b = append(b, mkCand2RPCNVarCharParam("@p1 uniqueidentifier")...)
		b = append(b, mkTDSGUIDParam("@p1", guid)...)
		return mkCand2TDSMultiPacket(0x03, b, 4096)
	}

	t.Run("b1_batch_insert_0xff_sp_execute_0x24", func(t *testing.T) {
		prepSel := mkPrep("@p1 uniqueidentifier", "SELECT id, name FROM orders WHERE id = @p1")
		prepIns := mkPrep("@p1 uniqueidentifier", "INSERT INTO orders (id) VALUES (@p1)")
		var recIDs, liveIDs [4][16]byte
		for i := 0; i < 4; i++ {
			recIDs[i] = mkGUID(byte(i+1), 0x11)
			liveIDs[i] = mkGUID(byte(i+1), 0x22)
		}
		// mssql-jdbc packs call 3 and call 4 into one 0x03 RPC separated by 0xFF.
		batchedBody := append([]byte(nil), mkExecGUIDBody(12, recIDs[2])...)
		batchedBody = append(batchedBody, 0xFF)
		batchedBody = append(batchedBody, mkExecGUIDBody(12, recIDs[3])...)
		batchedIns := mkCand2TDSMultiPacket(0x03, batchedBody, 4096)

		own := []*models.Mock{
			mkBinMock("b-prep-sel", prepSel, mkCand2TDSRespHandle(11), recAt),
			mkBinMock("b-prep-ins", prepIns, mkCand2TDSRespHandle(12), recAt.Add(time.Millisecond)),
			mkBinMock("b-sel-1", mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(11, recIDs[0]), 4096), []byte("EMPTY-0"), recAt.Add(2*time.Millisecond)),
			mkBinMock("b-sel-2", mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(11, recIDs[1]), 4096), []byte("EMPTY-0"), recAt.Add(3*time.Millisecond)),
			mkBinMock("b-sel-3", mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(11, recIDs[2]), 4096), []byte("EMPTY-0"), recAt.Add(4*time.Millisecond)),
			mkBinMock("b-sel-4", mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(11, recIDs[3]), 4096), []byte("EMPTY-0"), recAt.Add(5*time.Millisecond)),
			mkBinMock("b-ins-1", mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(12, recIDs[0]), 4096), []byte("INS-1"), recAt.Add(6*time.Millisecond)),
			mkBinMock("b-ins-2", mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(12, recIDs[1]), 4096), []byte("INS-1"), recAt.Add(7*time.Millisecond)),
			mkBinMock("b-ins-34-batch", batchedIns, []byte("INS-2-BATCH"), recAt.Add(8*time.Millisecond)),
		}
		mm := setupInTest(t, "test-batch-0x24", own)

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSel}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare SELECT failed: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepIns}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare INSERT failed: ok=%v err=%v", ok, err)
		}
		for i := 0; i < 4; i++ {
			req := mkCand2TDSMultiPacket(0x03, mkExecGUIDBody(11, liveIDs[i]), 4096)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("EMPTY-0")) {
				t.Fatalf("SELECT #%d (0x24) before batched INSERT MUST serve EMPTY-0: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
	})

	t.Run("b1_batch_insert_0xff_sp_execute_nvarchar36", func(t *testing.T) {
		prepSel := mkPrep("@p1 nvarchar(36)", "SELECT id, name FROM orders WHERE id = @p1")
		prepIns := mkPrep("@p1 nvarchar(36)", "INSERT INTO orders (id) VALUES (@p1)")
		var recU, liveU [4]string
		for i := 0; i < 4; i++ {
			recU[i] = fmtUUID(mkGUID(byte(i+10), 0x33))
			liveU[i] = fmtUUID(mkGUID(byte(i+10), 0x44))
		}
		batchedBody := append([]byte(nil), mkExecNVCBody(22, recU[2])...)
		batchedBody = append(batchedBody, 0xFF)
		batchedBody = append(batchedBody, mkExecNVCBody(22, recU[3])...)
		batchedIns := mkCand2TDSMultiPacket(0x03, batchedBody, 4096)

		own := []*models.Mock{
			mkBinMock("bn-prep-sel", prepSel, mkCand2TDSRespHandle(21), recAt),
			mkBinMock("bn-prep-ins", prepIns, mkCand2TDSRespHandle(22), recAt.Add(time.Millisecond)),
			mkBinMock("bn-sel-1", mkCand2TDSMultiPacket(0x03, mkExecNVCBody(21, recU[0]), 4096), []byte("EMPTY-0"), recAt.Add(2*time.Millisecond)),
			mkBinMock("bn-sel-2", mkCand2TDSMultiPacket(0x03, mkExecNVCBody(21, recU[1]), 4096), []byte("EMPTY-0"), recAt.Add(3*time.Millisecond)),
			mkBinMock("bn-sel-3", mkCand2TDSMultiPacket(0x03, mkExecNVCBody(21, recU[2]), 4096), []byte("EMPTY-0"), recAt.Add(4*time.Millisecond)),
			mkBinMock("bn-sel-4", mkCand2TDSMultiPacket(0x03, mkExecNVCBody(21, recU[3]), 4096), []byte("EMPTY-0"), recAt.Add(5*time.Millisecond)),
			mkBinMock("bn-ins-1", mkCand2TDSMultiPacket(0x03, mkExecNVCBody(22, recU[0]), 4096), []byte("INS-1"), recAt.Add(6*time.Millisecond)),
			mkBinMock("bn-ins-2", mkCand2TDSMultiPacket(0x03, mkExecNVCBody(22, recU[1]), 4096), []byte("INS-1"), recAt.Add(7*time.Millisecond)),
			mkBinMock("bn-ins-34-batch", batchedIns, []byte("INS-2-BATCH"), recAt.Add(8*time.Millisecond)),
		}
		mm := setupInTest(t, "test-batch-nvc", own)

		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepSel}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare SELECT failed: ok=%v err=%v", ok, err)
		}
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{prepIns}, mm); err != nil || !ok {
			t.Fatalf("sp_prepare INSERT failed: ok=%v err=%v", ok, err)
		}
		for i := 0; i < 4; i++ {
			req := mkCand2TDSMultiPacket(0x03, mkExecNVCBody(21, liveU[i]), 4096)
			ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{req}, mm)
			if err != nil || !ok || len(resp) == 0 || resp[0].Message[0].Data != base64.StdEncoding.EncodeToString([]byte("EMPTY-0")) {
				t.Fatalf("SELECT #%d (nvarchar36) before batched INSERT MUST serve EMPTY-0: ok=%v resp=%+v err=%v", i+1, ok, resp, err)
			}
		}
	})

	t.Run("b1_unparseable_rpc_tvp_insert_allowed_and_unparseable_select_refused", func(t *testing.T) {
		idA := mkGUID(0x71, 0x11)
		idB := mkGUID(0x71, 0x22)

		// Unparseable 0x03 INSERT (carries XML/TVP type 0xF3 after GUID).
		insBody := mkCand2RPCProcHeader(10)
		insBody = append(insBody, mkCand2RPCNVarCharParam("INSERT INTO orders (id, doc) VALUES (@p1, @p2)")...)
		insBody = append(insBody, mkCand2RPCNVarCharParam("@p1 uniqueidentifier,@p2 xml")...)
		insBody = append(insBody, mkTDSGUIDParam("@p1", idA)...)
		insBody = append(insBody, 0x00, 0x00, 0xF3, 0x01, 0x02, 0x03) // unknown TVP/XML type
		mSel := mkBinMock("tvp-sel", mkSelectGUID(idA), []byte("EMPTY-0"), recAt)
		mIns := mkBinMock("tvp-ins", mkCand2TDSMultiPacket(0x03, insBody, 4096), []byte("INS-TVP"), recAt.Add(time.Millisecond))
		mm := setupInTest(t, "test-tvp-ins", []*models.Mock{mSel, mIns})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(idB)}, mm); err != nil || !ok || len(resp) == 0 {
			t.Fatalf("SELECT before unparseable TVP/XML INSERT MUST serve: ok=%v resp=%+v err=%v", ok, resp, err)
		}

		// Control: when idB belongs to another recording in the set, SELECT MUST
		// still refuse own recording mSel1 (real cross-record conflict).
		sel2Body := mkCand2RPCProcHeader(10)
		sel2Body = append(sel2Body, mkCand2RPCNVarCharParam("SELECT id, doc FROM orders WHERE id = @p1 AND doc = @p2")...)
		sel2Body = append(sel2Body, mkCand2RPCNVarCharParam("@p1 uniqueidentifier,@p2 xml")...)
		sel2Body = append(sel2Body, mkTDSGUIDParam("@p1", idA)...)
		sel2Body = append(sel2Body, 0x00, 0x00, 0xF3, 0x01, 0x02, 0x03)
		mSel1 := mkBinMock("tvp-sel-ctrl-1", mkSelectGUID(idA), []byte("EMPTY-0"), recAt)
		mSel2 := mkBinMock("tvp-sel-ctrl-2", mkCand2TDSMultiPacket(0x03, sel2Body, 4096), []byte("ROW-2"), recAt.Add(time.Millisecond))
		mOther := mkBinMock("tvp-sel-other-b", mkSelectGUID(idB), []byte("ROW-B"), recAt.Add(10*time.Second))
		mmCtrl := setupInTest(t, "test-tvp-sel-ctrl", []*models.Mock{mSel1, mSel2})
		mmCtrl.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
			for _, m := range []*models.Mock{mSel1, mSel2, mOther} {
				cp := m.DeepCopy()
				if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
					break
				}
			}
			return nil
		})
		mmCtrl.SetMocksWithWindow([]*models.Mock{mSel1, mSel2}, nil, models.BaseTime, recAt.Add(time.Hour))
		mmCtrl.ServeExactTest("test-tvp-sel-ctrl", []*models.Mock{mSel1, mSel2})
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(idB)}, mmCtrl); err == nil && ok {
			t.Fatalf("SELECT with another recording's UUID MUST still refuse mSel1, got resp=%+v", resp)
		}
	})

	t.Run("fixalong3_16byte_binding_conflict_refuses_second_unused_select", func(t *testing.T) {
		a1, a2 := mkGUID(0x81, 0x11), mkGUID(0x82, 0x11)
		b1 := mkGUID(0x81, 0x22)
		own := []*models.Mock{
			mkBinMock("bc-ins-1", mkInsertGUID(a1), []byte("INS-1"), recAt),
			mkBinMock("bc-sel-2", mkSelectGUID(a2), []byte("EMPTY-2"), recAt.Add(time.Millisecond)),
			mkBinMock("bc-ins-2", mkInsertGUID(a2), []byte("INS-2"), recAt.Add(2*time.Millisecond)),
		}
		mm := setupInTest(t, "test-16b-conflict", own)
		if ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsertGUID(b1)}, mm); err != nil || !ok {
			t.Fatalf("INSERT b1 MUST serve bc-ins-1 and bind (a1->b1): ok=%v err=%v", ok, err)
		}
		// SELECT with already-bound b1 must NOT match bc-sel-2 (whose a2 conflicts with a1->b1).
		if ok, resp, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(b1)}, mm); err == nil && ok {
			t.Fatalf("SELECT with already-bound b1 MUST NOT consume bc-sel-2 (bindingConflict), got resp=%+v", resp)
		}
	})

	t.Run("fixalong2_scale_n50_n100_n200_select_then_insert_timing", func(t *testing.T) {
		for _, n := range []int{50, 100, 200} {
			own := make([]*models.Mock, 0, 2*n)
			liveIDs := make([][16]byte, n)
			for i := 0; i < n; i++ {
				recID := mkGUID(byte(i+1), byte((i/250)+1))
				liveIDs[i] = mkGUID(byte(i+1), byte((i/250)+0x81))
				own = append(own, mkBinMock(fmt.Sprintf("sc-%d-sel-%d", n, i), mkSelectGUID(recID), []byte("EMPTY-0"), recAt.Add(time.Duration(i)*time.Millisecond)))
			}
			for i := 0; i < n; i++ {
				recID := mkGUID(byte(i+1), byte((i/250)+1))
				own = append(own, mkBinMock(fmt.Sprintf("sc-%d-ins-%d", n, i), mkInsertGUID(recID), []byte("INS-1"), recAt.Add(time.Duration(n+i)*time.Millisecond)))
			}
			mm := setupInTest(t, fmt.Sprintf("test-scale-%d", n), own)
			start := time.Now()
			for i := 0; i < n; i++ {
				ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkSelectGUID(liveIDs[i])}, mm)
				if err != nil || !ok {
					t.Fatalf("scale n=%d SELECT %d failed: ok=%v err=%v", n, i, ok, err)
				}
			}
			selectDur := time.Since(start)
			insStart := time.Now()
			for i := 0; i < n; i++ {
				ok, _, err := generic.FuzzyMatchForTest(ctx, zap.NewNop(), [][]byte{mkInsertGUID(liveIDs[i])}, mm)
				if err != nil || !ok {
					t.Fatalf("scale n=%d INSERT %d failed: ok=%v err=%v", n, i, ok, err)
				}
			}
			insDur := time.Since(insStart)
			elapsed := time.Since(start)
			t.Logf("SCALE_TDS_SELECT_THEN_INSERT n=%d total_ms=%d select_ms=%d insert_ms=%d", n, elapsed.Milliseconds(), selectDur.Milliseconds(), insDur.Milliseconds())
			if elapsed > 15*time.Second {
				t.Fatalf("scale n=%d took %v (want <= 15s)", n, elapsed)
			}
		}
	})
}
