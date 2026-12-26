package generic_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/generic"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.uber.org/zap"
)

func buildTDSUTF16LE(s string) []byte {
	out := make([]byte, len(s)*2)
	for i := 0; i < len(s); i++ {
		out[i*2] = s[i]
		out[i*2+1] = 0
	}
	return out
}

func buildTDSPacket(pktType, status byte, body []byte) []byte {
	pktLen := 8 + len(body)
	out := make([]byte, pktLen)
	out[0] = pktType
	out[1] = status
	binary.BigEndian.PutUint16(out[2:4], uint16(pktLen))
	copy(out[8:], body)
	return out
}

func appendTDSNVarcharParam(dst []byte, name, val string) []byte {
	nameBytes := buildTDSUTF16LE(name)
	dst = append(dst, byte(len(name)))
	dst = append(dst, nameBytes...)
	dst = append(dst, 0x00) // StatusFlags
	valBytes := buildTDSUTF16LE(val)
	dst = append(dst, 0xe7, 0x40, 0x1f, 0x09, 0x04, 0xd0, 0x00, 0x34) // NVARCHAR(8000) + collation
	dst = append(dst, byte(len(valBytes)), byte(len(valBytes)>>8))
	dst = append(dst, valBytes...)
	return dst
}

func appendTDSInt8Param(dst []byte, name string, val int64) []byte {
	nameBytes := buildTDSUTF16LE(name)
	dst = append(dst, byte(len(name)))
	dst = append(dst, nameBytes...)
	dst = append(dst, 0x00)             // StatusFlags
	dst = append(dst, 0x26, 0x08, 0x08) // INTNTYPE(8), actual len 8
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(val))
	dst = append(dst, buf[:]...)
	return dst
}

func appendTDSInt4Param(dst []byte, name string, status byte, val int32, isNull bool) []byte {
	nameBytes := buildTDSUTF16LE(name)
	dst = append(dst, byte(len(name)))
	dst = append(dst, nameBytes...)
	dst = append(dst, status)
	if isNull {
		dst = append(dst, 0x26, 0x04, 0x00)
		return dst
	}
	dst = append(dst, 0x26, 0x04, 0x04)
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], uint32(val))
	dst = append(dst, buf[:]...)
	return dst
}

func buildJTDSSpPrepare(paramDecl, sql string) []byte {
	// jTDS sends TDS 7.0/7.1 RPC without ALL_HEADERS, ProcID 11 (sp_prepare).
	body := []byte{0xff, 0xff, 0x0b, 0x00, 0x00, 0x00}
	body = appendTDSInt4Param(body, "", 0x01, 0, true) // @handle OUT
	body = appendTDSNVarcharParam(body, "", paramDecl)
	body = appendTDSNVarcharParam(body, "", sql)
	return buildTDSPacket(0x03, 0x01, body)
}

func buildJTDSSpPrepExec(paramDecl, sql, payer string, amount, durationMS int64) []byte {
	body := []byte{0xff, 0xff, 0x0d, 0x00, 0x00, 0x00}
	body = appendTDSInt4Param(body, "", 0x01, 0, true)
	body = appendTDSNVarcharParam(body, "", paramDecl)
	body = appendTDSNVarcharParam(body, "", sql)
	body = appendTDSNVarcharParam(body, "", payer)
	body = appendTDSInt8Param(body, "", amount)
	body = appendTDSInt8Param(body, "", durationMS)
	return buildTDSPacket(0x03, 0x01, body)
}

func buildJTDSSpExecute3(handle int32, payer string, n1, n2 int64) []byte {
	body := []byte{0xff, 0xff, 0x0c, 0x00, 0x00, 0x00}
	body = appendTDSInt4Param(body, "", 0x00, handle, false)
	body = appendTDSNVarcharParam(body, "", payer)
	body = appendTDSInt8Param(body, "", n1)
	body = appendTDSInt8Param(body, "", n2)
	return buildTDSPacket(0x03, 0x01, body)
}

func buildJTDSNamedProcPositional(procName, payer string, amount, durationMS int64) []byte {
	nameBytes := buildTDSUTF16LE(procName)
	body := make([]byte, 0, 128)
	var nlen [2]byte
	binary.LittleEndian.PutUint16(nlen[:], uint16(len(procName)))
	body = append(body, nlen[:]...)
	body = append(body, nameBytes...)
	body = append(body, 0x00, 0x00) // OptionFlags
	body = appendTDSNVarcharParam(body, "", payer)
	body = appendTDSInt8Param(body, "", amount)
	body = appendTDSInt8Param(body, "", durationMS)
	return buildTDSPacket(0x03, 0x01, body)
}

func buildJTDSPrepareResp71(handle int32, tag string) []byte {
	// TDS 7.1 RETURNVALUE (2-byte UserType + 2-byte Flags).
	body := []byte{
		0xac,       // RETURNVALUE
		0x00, 0x00, // ParamOrdinal = 0
		0x00,       // ParamNameLen = 0
		0x01,       // Status = OUTPUT
		0x00, 0x00, // UserType (TDS 7.1)
		0x00, 0x00, // Flags
		0x26, 0x04, 0x04, // INTN(4)
	}
	var hbuf [4]byte
	binary.LittleEndian.PutUint32(hbuf[:], uint32(handle))
	body = append(body, hbuf[:]...)
	body = append(body, []byte(tag)...)
	return buildTDSPacket(0x04, 0x01, body)
}

func buildJTDSBinaryMock(name, connID string, req, resp []byte, session bool, at time.Time) *models.Mock {
	lt := models.LifetimePerTest
	meta := map[string]string{models.MetadataLifetimeKey: models.MetadataLifetimePerTest}
	if session {
		lt = models.LifetimeSession
		meta = map[string]string{}
	}
	if connID != "" {
		meta["connID"] = connID
	}
	return &models.Mock{
		Version: models.GetVersion(),
		Name:    name,
		Kind:    models.GENERIC,
		Spec: models.MockSpec{
			Metadata:         meta,
			ReqTimestampMock: at,
			ResTimestampMock: at.Add(time.Millisecond),
			GenericRequests:  []models.Payload{{Origin: models.FromClient, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(req)}}}},
			GenericResponses: []models.Payload{{Origin: models.FromServer, Message: []models.OutputBinary{{Type: "binary", Data: base64.StdEncoding.EncodeToString(resp)}}}},
		},
		TestModeInfo: models.TestModeInfo{
			IsFiltered: !session,
			Lifetime:   lt,
		},
	}
}

func newJTDSExactMM(t *testing.T, testName string, own, session []*models.Mock, base time.Time) *proxy.MockManager {
	t.Helper()
	allMocks := make([]*models.Mock, 0, len(own)+len(session))
	allMocks = append(allMocks, session...)
	allMocks = append(allMocks, own...)
	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	t.Cleanup(mm.Close)
	mm.SetExactMatching(true)
	mm.SetAppClock(func(time.Time) (time.Time, bool) { return base.Add(time.Minute), true })
	mm.SetRecordedAll(func(visit func(name string, load func() (*models.Mock, error)) bool) error {
		for _, m := range allMocks {
			cp := m.DeepCopy()
			if !visit(cp.Name, func() (*models.Mock, error) { return cp, nil }) {
				break
			}
		}
		return nil
	})
	mm.SetMocksWithWindow(own, session, base.Add(-10*time.Second), base.Add(time.Minute))
	mm.ServeExactTest(testName, own)
	return mm
}

func TestTDS_PreparedHandleColumnNames_AmountRefusedDurationServed(t *testing.T) {
	t.Setenv(provenswitch.Env, "1")
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	decl := "@P0 nvarchar(4000),@P1 bigint,@P2 bigint"
	insertSQL := "INSERT INTO runs (payer, amount, duration_ms) VALUES ( @P0 , @P1 , @P2 )"
	insertOutputSQL := "INSERT INTO runs (payer, amount, duration_ms) OUTPUT INSERTED.id VALUES ( @P0 , @P1 , @P2 )"
	insertSwappedSQL := "INSERT INTO runs (payer, duration_ms, amount) VALUES ( @P0 , @P1 , @P2 )"
	okResp := buildTDSPacket(0x04, 0x01, []byte("ROW-OK-1"))

	t.Run("sp_prepare_and_sp_execute_insert_named_columns", func(t *testing.T) {
		prepReq := buildJTDSSpPrepare(decl, insertSQL)
		prepResp := buildJTDSPrepareResp71(1, "prep-h1")
		execRec := buildJTDSSpExecute3(1, "alice", 250, 42)
		execDurChanged := buildJTDSSpExecute3(1, "alice", 250, 99)
		execAmtChanged := buildJTDSSpExecute3(1, "alice", 999, 42)

		// duration_ms changed (42 -> 99) MUST serve.
		{
			mPrep := buildJTDSBinaryMock("prep-1", "conn-1", prepReq, prepResp, false, base)
			mExec := buildJTDSBinaryMock("exec-1", "conn-1", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t1", []*models.Mock{mPrep, mExec}, nil, base)

			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{prepReq}, mm)
			if err != nil || !ok {
				t.Fatalf("sp_prepare must serve: ok=%v err=%v", ok, err)
			}
			ok, _, err = generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execDurChanged}, mm)
			if err != nil || !ok {
				t.Fatalf("sp_execute with changed duration_ms (42->99) MUST serve: ok=%v err=%v", ok, err)
			}
		}

		// amount changed (250 -> 999) MUST refuse.
		{
			mPrep := buildJTDSBinaryMock("prep-1", "conn-1", prepReq, prepResp, false, base)
			mExec := buildJTDSBinaryMock("exec-1", "conn-1", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t1", []*models.Mock{mPrep, mExec}, nil, base)

			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{prepReq}, mm)
			if err != nil || !ok {
				t.Fatalf("sp_prepare must serve: ok=%v err=%v", ok, err)
			}
			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execAmtChanged}, mm)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("sp_execute with changed amount (250->999) MUST refuse, got resp=%+v", resp)
			}
		}
	})

	t.Run("sp_prepare_and_sp_execute_insert_output_inserted_id", func(t *testing.T) {
		prepReq := buildJTDSSpPrepare(decl, insertOutputSQL)
		prepResp := buildJTDSPrepareResp71(2, "prep-h2")
		execRec := buildJTDSSpExecute3(2, "alice", 100, 42)
		execDurChanged := buildJTDSSpExecute3(2, "alice", 100, 99)
		execAmtChanged := buildJTDSSpExecute3(2, "alice", 999, 42)

		{
			mPrep := buildJTDSBinaryMock("prep-out", "conn-1", prepReq, prepResp, false, base)
			mExec := buildJTDSBinaryMock("exec-out", "conn-1", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t1", []*models.Mock{mPrep, mExec}, nil, base)

			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{prepReq}, mm)
			if err != nil || !ok {
				t.Fatalf("sp_prepare must serve: ok=%v err=%v", ok, err)
			}
			ok, _, err = generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execDurChanged}, mm)
			if err != nil || !ok {
				t.Fatalf("OUTPUT INSERTED.id sp_execute with changed duration_ms MUST serve: ok=%v err=%v", ok, err)
			}
		}

		{
			mPrep := buildJTDSBinaryMock("prep-out", "conn-1", prepReq, prepResp, false, base)
			mExec := buildJTDSBinaryMock("exec-out", "conn-1", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t1", []*models.Mock{mPrep, mExec}, nil, base)

			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{prepReq}, mm)
			if err != nil || !ok {
				t.Fatalf("sp_prepare must serve: ok=%v err=%v", ok, err)
			}
			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execAmtChanged}, mm)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("OUTPUT INSERTED.id sp_execute with changed amount (100->999) MUST refuse, got resp=%+v", resp)
			}
		}
	})

	t.Run("sp_prepexec_unnamed_wire_params", func(t *testing.T) {
		rec := buildJTDSSpPrepExec(decl, insertOutputSQL, "alice", 250, 42)
		durChanged := buildJTDSSpPrepExec(decl, insertOutputSQL, "alice", 250, 99)
		amtChanged := buildJTDSSpPrepExec(decl, insertOutputSQL, "alice", 999, 42)
		prepResp := buildJTDSPrepareResp71(3, "prepexec-h3")

		{
			m := buildJTDSBinaryMock("pe-1", "conn-1", rec, prepResp, false, base)
			mm := newJTDSExactMM(t, "t1", []*models.Mock{m}, nil, base)
			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{durChanged}, mm)
			if err != nil || !ok {
				t.Fatalf("sp_prepexec with changed duration_ms MUST serve: ok=%v err=%v", ok, err)
			}
		}
		{
			m := buildJTDSBinaryMock("pe-1", "conn-1", rec, prepResp, false, base)
			mm := newJTDSExactMM(t, "t1", []*models.Mock{m}, nil, base)
			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{amtChanged}, mm)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("sp_prepexec with changed amount (250->999) MUST refuse, got resp=%+v", resp)
			}
		}
	})

	t.Run("positional_stored_proc_refuses_changed_number", func(t *testing.T) {
		rec := buildJTDSNamedProcPositional("log_run", "alice", 100, 42)
		amtChanged := buildJTDSNamedProcPositional("log_run", "alice", 999, 42)

		m := buildJTDSBinaryMock("proc-1", "conn-1", rec, okResp, false, base)
		mm := newJTDSExactMM(t, "t1", []*models.Mock{m}, nil, base)

		ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{amtChanged}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("positional stored procedure log_run with changed number (100->999) MUST refuse, got resp=%+v", resp)
		}
	})

	t.Run("sp_execute_without_sp_prepare_refuses_changed_number", func(t *testing.T) {
		execRec := buildJTDSSpExecute3(7, "alice", 100, 42)
		execChanged := buildJTDSSpExecute3(7, "alice", 999, 42)

		mExec := buildJTDSBinaryMock("exec-orphan", "conn-1", execRec, okResp, false, base)
		mm := newJTDSExactMM(t, "t1", []*models.Mock{mExec}, nil, base)

		ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execChanged}, mm)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ok {
			t.Fatalf("sp_execute without known sp_prepare MUST refuse changed number (100->999), got resp=%+v", resp)
		}
	})

	t.Run("startup_sp_prepare_resolves_sp_execute_in_later_test", func(t *testing.T) {
		prepReq := buildJTDSSpPrepare(decl, insertSQL)
		prepResp := buildJTDSPrepareResp71(4, "prep-startup")
		execRec := buildJTDSSpExecute3(4, "alice", 250, 42)
		execDurChanged := buildJTDSSpExecute3(4, "alice", 250, 99)
		execAmtChanged := buildJTDSSpExecute3(4, "alice", 999, 42)

		{
			mPrep := buildJTDSBinaryMock("prep-startup", "conn-1", prepReq, prepResp, true, base.Add(-5*time.Second))
			mExec := buildJTDSBinaryMock("exec-t2", "conn-1", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t2", []*models.Mock{mExec}, []*models.Mock{mPrep}, base)

			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execDurChanged}, mm)
			if err != nil || !ok {
				t.Fatalf("startup-prepared sp_execute with changed duration_ms MUST serve in T2: ok=%v err=%v", ok, err)
			}
		}
		{
			mPrep := buildJTDSBinaryMock("prep-startup", "conn-1", prepReq, prepResp, true, base.Add(-5*time.Second))
			mExec := buildJTDSBinaryMock("exec-t2", "conn-1", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t2", []*models.Mock{mExec}, []*models.Mock{mPrep}, base)

			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execAmtChanged}, mm)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("startup-prepared sp_execute with changed amount MUST refuse in T2, got resp=%+v", resp)
			}
		}
	})

	t.Run("same_handle_different_conns_isolated_by_connID", func(t *testing.T) {
		prep1 := buildJTDSSpPrepare(decl, insertSQL)
		prep2 := buildJTDSSpPrepare(decl, insertSwappedSQL)
		resp1 := buildJTDSPrepareResp71(1, "c1-h1")
		resp2 := buildJTDSPrepareResp71(1, "c2-h1")
		execRec := buildJTDSSpExecute3(1, "alice", 250, 42)
		execParam1Changed := buildJTDSSpExecute3(1, "alice", 999, 42) // amount on conn-1, duration_ms on conn-2
		execParam2Changed := buildJTDSSpExecute3(1, "alice", 250, 99) // duration_ms on conn-1, amount on conn-2

		{
			mP1 := buildJTDSBinaryMock("p-c1", "conn-1", prep1, resp1, true, base.Add(-5*time.Second))
			mP2 := buildJTDSBinaryMock("p-c2", "conn-2", prep2, resp2, true, base.Add(-4*time.Second))
			mE2 := buildJTDSBinaryMock("e-c2", "conn-2", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t-c2", []*models.Mock{mE2}, []*models.Mock{mP1, mP2}, base)

			ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execParam1Changed}, mm)
			if err != nil || !ok {
				t.Fatalf("conn-2 handle 1 param1=duration_ms MUST serve despite conn-1 handle 1 having amount: ok=%v err=%v", ok, err)
			}
		}
		{
			mP1 := buildJTDSBinaryMock("p-c1", "conn-1", prep1, resp1, true, base.Add(-5*time.Second))
			mP2 := buildJTDSBinaryMock("p-c2", "conn-2", prep2, resp2, true, base.Add(-4*time.Second))
			mE2 := buildJTDSBinaryMock("e-c2", "conn-2", execRec, okResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "t-c2", []*models.Mock{mE2}, []*models.Mock{mP1, mP2}, base)

			ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{execParam2Changed}, mm)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ok {
				t.Fatalf("conn-2 handle 1 param2=amount MUST refuse despite conn-1 handle 1 having duration_ms, got resp=%+v", resp)
			}
		}
	})

	t.Run("real_jtds_tds71_returnvalue_token_length_wire_bytes", func(t *testing.T) {
		// Exact captured TDS 7.1 jTDS wire bytes where RETURNVALUE (0xAC) puts
		// TokenLength (0x000d = 13) rather than ParamOrdinal (0x0000) in bytes [1:3].
		realPrepReq := []byte{
			0x03, 0x01, 0x01, 0x18, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0x0b, 0x00, 0x00, 0x00, 0x00, 0x01,
			0x26, 0x04, 0x00, 0x00, 0x00, 0xe7, 0x40, 0x1f, 0x09, 0x04, 0xd0, 0x00, 0x34, 0x50, 0x00, 0x40,
			0x00, 0x50, 0x00, 0x30, 0x00, 0x20, 0x00, 0x6e, 0x00, 0x76, 0x00, 0x61, 0x00, 0x72, 0x00, 0x63,
			0x00, 0x68, 0x00, 0x61, 0x00, 0x72, 0x00, 0x28, 0x00, 0x34, 0x00, 0x30, 0x00, 0x30, 0x00, 0x30,
			0x00, 0x29, 0x00, 0x2c, 0x00, 0x40, 0x00, 0x50, 0x00, 0x31, 0x00, 0x20, 0x00, 0x62, 0x00, 0x69,
			0x00, 0x67, 0x00, 0x69, 0x00, 0x6e, 0x00, 0x74, 0x00, 0x2c, 0x00, 0x40, 0x00, 0x50, 0x00, 0x32,
			0x00, 0x20, 0x00, 0x62, 0x00, 0x69, 0x00, 0x67, 0x00, 0x69, 0x00, 0x6e, 0x00, 0x74, 0x00, 0x00,
			0x00, 0xe7, 0x40, 0x1f, 0x09, 0x04, 0xd0, 0x00, 0x34, 0x94, 0x00, 0x49, 0x00, 0x4e, 0x00, 0x53,
			0x00, 0x45, 0x00, 0x52, 0x00, 0x54, 0x00, 0x20, 0x00, 0x49, 0x00, 0x4e, 0x00, 0x54, 0x00, 0x4f,
			0x00, 0x20, 0x00, 0x72, 0x00, 0x75, 0x00, 0x6e, 0x00, 0x73, 0x00, 0x20, 0x00, 0x28, 0x00, 0x70,
			0x00, 0x61, 0x00, 0x79, 0x00, 0x65, 0x00, 0x72, 0x00, 0x2c, 0x00, 0x20, 0x00, 0x61, 0x00, 0x6d,
			0x00, 0x6f, 0x00, 0x75, 0x00, 0x6e, 0x00, 0x74, 0x00, 0x2c, 0x00, 0x20, 0x00, 0x64, 0x00, 0x75,
			0x00, 0x72, 0x00, 0x61, 0x00, 0x74, 0x00, 0x69, 0x00, 0x6f, 0x00, 0x6e, 0x00, 0x5f, 0x00, 0x6d,
			0x00, 0x73, 0x00, 0x29, 0x00, 0x20, 0x00, 0x56, 0x00, 0x41, 0x00, 0x4c, 0x00, 0x55, 0x00, 0x45,
			0x00, 0x53, 0x00, 0x20, 0x00, 0x28, 0x00, 0x20, 0x00, 0x40, 0x00, 0x50, 0x00, 0x30, 0x00, 0x20,
			0x00, 0x2c, 0x00, 0x20, 0x00, 0x20, 0x00, 0x40, 0x00, 0x50, 0x00, 0x31, 0x00, 0x20, 0x00, 0x2c,
			0x00, 0x20, 0x00, 0x20, 0x00, 0x40, 0x00, 0x50, 0x00, 0x32, 0x00, 0x20, 0x00, 0x29, 0x00, 0x00,
			0x00, 0x26, 0x04, 0x04, 0x01, 0x00, 0x00, 0x00,
		}
		realPrepResp := []byte{
			0x04, 0x01, 0x00, 0x2f, 0x00, 0x37, 0x01, 0x00, 0xff, 0x11, 0x00, 0xc3, 0x00, 0x00, 0x00, 0x00,
			0x00, 0x79, 0x00, 0x00, 0x00, 0x00, 0xac, 0x0d, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x26,
			0x04, 0x04, 0x01, 0x00, 0x00, 0x00, 0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
		realExecReq := []byte{
			0x03, 0x01, 0x00, 0x4d, 0x00, 0x00, 0x01, 0x00, 0xff, 0xff, 0x0c, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x26, 0x04, 0x04, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0xe7, 0x40, 0x1f, 0x09, 0x04, 0xd0, 0x00,
			0x34, 0x10, 0x00, 0x70, 0x00, 0x61, 0x00, 0x79, 0x00, 0x65, 0x00, 0x72, 0x00, 0x2d, 0x00, 0x37,
			0x00, 0x31, 0x00, 0x00, 0x00, 0x26, 0x08, 0x08, 0xfa, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x26, 0x08, 0x08, 0x2a, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		}
		realExecResp := []byte{
			0x04, 0x01, 0x00, 0x1f, 0x00, 0x37, 0x01, 0x00, 0xff, 0x11, 0x00, 0xc3, 0x00, 0x01, 0x00, 0x00,
			0x00, 0x79, 0x00, 0x00, 0x00, 0x00, 0xfe, 0x00, 0x00, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00,
		}

		// Live exec with duration_ms changed 42 -> 99 (offset 69..76).
		liveDur := append([]byte(nil), realExecReq...)
		binary.LittleEndian.PutUint64(liveDur[69:77], 99)

		// Live exec with amount changed 250 -> 999 (offset 56..63).
		liveAmt := append([]byte(nil), realExecReq...)
		binary.LittleEndian.PutUint64(liveAmt[56:64], 999)

		// 1. duration_ms 42 -> 99 MUST serve on real TDS 7.1 jTDS wire bytes.
		{
			mPrep := buildJTDSBinaryMock("real-prep-2", "conn-1", realPrepReq, realPrepResp, false, base)
			mExec := buildJTDSBinaryMock("real-exec-3", "conn-1", realExecReq, realExecResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "real-jtds-dur", []*models.Mock{mPrep, mExec}, nil, base)
			if ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{realPrepReq}, mm); err != nil || !ok {
				t.Fatalf("real jTDS sp_prepare MUST serve: ok=%v err=%v", ok, err)
			}
			if ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{liveDur}, mm); err != nil || !ok {
				t.Fatalf("real jTDS sp_execute duration_ms 42->99 MUST serve: ok=%v err=%v", ok, err)
			}
		}
		// 2. amount 250 -> 999 MUST refuse on real TDS 7.1 jTDS wire bytes.
		{
			mPrep := buildJTDSBinaryMock("real-prep-2", "conn-1", realPrepReq, realPrepResp, false, base)
			mExec := buildJTDSBinaryMock("real-exec-3", "conn-1", realExecReq, realExecResp, false, base.Add(10*time.Millisecond))
			mm := newJTDSExactMM(t, "real-jtds-amt", []*models.Mock{mPrep, mExec}, nil, base)
			if ok, _, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{realPrepReq}, mm); err != nil || !ok {
				t.Fatalf("real jTDS sp_prepare MUST serve: ok=%v err=%v", ok, err)
			}
			if ok, resp, err := generic.FuzzyMatchForTest(context.Background(), zap.NewNop(), [][]byte{liveAmt}, mm); err == nil && ok {
				t.Fatalf("real jTDS sp_execute amount 250->999 MUST refuse, got resp=%+v", resp)
			}
		}
	})
}
