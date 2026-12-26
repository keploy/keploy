package recorder

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestRecordV2_UndecodableExecuteForgetsStaleParamTypes verifies that when a
// COM_STMT_EXECUTE fails to decode (for example because a parameter changed to
// NEWDECIMAL), the statement's previously remembered parameter types are
// discarded. A subsequent EXECUTE with new_params_bind_flag=0 must then be
// left out rather than misdecoded with the stale parameter types, while a
// later EXECUTE that sends fresh decodable types records normally again.
func TestRecordV2_UndecodableExecuteForgetsStaleParamTypes(t *testing.T) {
	t.Parallel()

	caps := uint32(mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_PLUGIN_AUTH | mysql.CLIENT_SECURE_CONNECTION | mysql.CLIENT_MYSQL | mysql.CLIENT_DEPRECATE_EOF)
	h := newV2Harness(t)
	leftOut := &orphanSpans{}
	h.sess.Orphans = leftOut
	tick := 0
	at := func() time.Time { tick++; return wireBase.Add(time.Duration(tick) * time.Millisecond) }

	greeting, err := connphase.EncodeHandshakeV10(context.Background(), zap.NewNop(), &mysql.HandshakeV10Packet{
		ProtocolVersion: 0x0a,
		ServerVersion:   "8.4.13",
		ConnectionID:    42,
		AuthPluginData:  make([]byte, 20),
		CapabilityFlags: caps,
		CharacterSet:    0x2d,
		StatusFlags:     0x02,
		AuthPluginName:  string(mysql.Native),
	})
	if err != nil {
		t.Fatal(err)
	}
	login, err := connphase.EncodeHandshakeResponse41(context.Background(), zap.NewNop(), &mysql.HandshakeResponse41Packet{
		CapabilityFlags: caps,
		MaxPacketSize:   1 << 24,
		CharacterSet:    0x2d,
		Username:        "app",
		AuthResponse:    make([]byte, 20),
		AuthPluginName:  string(mysql.Native),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.pushDest(wrapPacket(greeting, 0), at())
	h.pushClient(wrapPacket(login, 1), at())
	h.pushDest(cannedOK(t, 2, caps), at())

	col := mariaDBColumn("v", nil, 0x3f, 11, byte(mysql.FieldTypeLong))
	sendAnswer := func(payloads ...[]byte) {
		var out []byte
		for i, p := range payloads {
			out = append(out, wrapPacket(p, byte(1+i))...)
		}
		h.pushDest(out, at())
	}
	execInt := func(flag byte, n int32) []byte {
		p := []byte{mysql.COM_STMT_EXECUTE, 5, 0, 0, 0, 0, 1, 0, 0, 0, 0, flag}
		if flag == 1 {
			p = append(p, byte(mysql.FieldTypeLong), 0)
		}
		return binary.LittleEndian.AppendUint32(p, uint32(n))
	}
	intRow := func(n int32) []byte {
		return binary.LittleEndian.AppendUint32([]byte{0, 0}, uint32(n))
	}

	// PREPARE stmt 5 with 1 param, 1 column.
	h.pushClient(wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT ? AS v"...), 0), at())
	sendAnswer([]byte{0, 5, 0, 0, 0, 1, 0, 1, 0, 0, 0, 0}, col, col)

	// 1. EXECUTE with new_params_bind_flag=1, INT32(7) -> recorded.
	h.pushClient(wrapPacket(execInt(1, 7), 0), at())
	sendAnswer([]byte{1}, col, intRow(7), okEOFPayload)

	// 2. EXECUTE with new_params_bind_flag=1, NEWDECIMAL("1.5") -> fails decode, left out.
	dec1 := []byte{mysql.COM_STMT_EXECUTE, 5, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 246, 0}
	dec1 = append(dec1, lenencStr("1.5")...)
	h.pushClient(wrapPacket(dec1, 0), at())
	sendAnswer([]byte{1}, col, intRow(1), okEOFPayload)

	// 3. EXECUTE with new_params_bind_flag=0, NEWDECIMAL("2.5") -> MUST be left out
	// (never misrecorded as INT32 using stale types from call 1).
	dec2 := []byte{mysql.COM_STMT_EXECUTE, 5, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0}
	dec2 = append(dec2, lenencStr("2.5")...)
	h.pushClient(wrapPacket(dec2, 0), at())
	sendAnswer([]byte{1}, col, intRow(2), okEOFPayload)

	// 4. EXECUTE with new_params_bind_flag=1, INT32(9) -> re-establishes types, recorded.
	h.pushClient(wrapPacket(execInt(1, 9), 0), at())
	sendAnswer([]byte{1}, col, intRow(9), okEOFPayload)

	// 5. EXECUTE with new_params_bind_flag=0, INT32(11) -> reuses fresh INT32 type, recorded.
	h.pushClient(wrapPacket(execInt(0, 11), 0), at())
	sendAnswer([]byte{1}, col, intRow(11), okEOFPayload)

	mocks := recordAll(t, h)
	execs := mocksOf(mocks, "COM_STMT_EXECUTE")
	if len(execs) != 3 {
		for i, m := range execs {
			q := m.Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
			t.Logf("recorded execute[%d]: flag=%d type=%d val=%v", i, q.NewParamsBindFlag, q.Parameters[0].Type, q.Parameters[0].Value)
		}
		t.Fatalf("recorded %d COM_STMT_EXECUTE mocks, want 3 (calls 1, 4, 5)", len(execs))
	}
	wantVals := []int32{7, 9, 11}
	for i, want := range wantVals {
		q := execs[i].Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
		if len(q.Parameters) != 1 || q.Parameters[0].Type != uint16(mysql.FieldTypeLong) || q.Parameters[0].Value != want {
			t.Errorf("execute[%d]: got params=%+v, want INT32(%d)", i, q.Parameters, want)
		}
	}
	if got := leftOut.count(); got != 2 {
		t.Errorf("left out %d exchanges, want 2 (undecodable DECIMAL and its flag=0 follower)", got)
	}
}
