package replayer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestReplayLarge16MiBCommandAndResultSetRoundTrip proves end-to-end through
// real replayer.Replay that:
//  1. A >= 16 MiB multi-packet client COM_QUERY (seq 0, 1) is reassembled and
//     matched cleanly, answered at seq 2.
//  2. An unmatched >= 16 MiB COM_QUERY is answered by answerMiss with ERR 1644
//     at seq 2 (not seq 1), keeping the connection open and in lockstep.
//  3. A SELECT returning a >= 16 MiB TextResultSet row (split across seq 4, 5)
//     followed by a normal row (seq 6) and EOF (seq 7) streams cleanly to the
//     client with exact sequence IDs and byte-for-byte payload fidelity.
//  4. A subsequent normal query succeeds cleanly on the same connection.
func TestReplayLarge16MiBCommandAndResultSetRoundTrip(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	bigBlob := strings.Repeat("M", 17<<20) // 17 MiB > MaxPacketPayload
	insertSQL := "INSERT INTO blobs VALUES ('" + bigBlob + "')"
	unmatchedSQL := "INSERT INTO blobs VALUES ('" + strings.Repeat("N", 17<<20) + "')"

	insertMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "big-insert", Kind: models.MySQL}
	insertMock.TestModeInfo.Lifetime = models.LifetimePerTest
	insertMock.Spec.MySQLRequests = []mysql.Request{comQueryReq(insertSQL)}
	insertMock.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 2}, Type: "OK"},
			Message: &mysql.OKPacket{
				Header:       mysql.OK,
				AffectedRows: 1,
				StatusFlags:  0x0002,
			},
		},
	}}

	col := &mysql.ColumnDefinition41{
		Header:       mysql.Header{SequenceID: 2},
		Catalog:      "def",
		Name:         "b",
		OrgName:      "b",
		FixedLength:  0x0c,
		CharacterSet: 63,
		ColumnLength: 1 << 30,
		Type:         byte(mysql.FieldTypeLongBLOB),
		Filler:       []byte{0, 0},
	}
	bigRS := &mysql.TextResultSet{
		ColumnCount:     1,
		Columns:         []*mysql.ColumnDefinition41{col},
		EOFAfterColumns: []byte{5, 0, 0, 3, 0xfe, 0, 0, 2, 0},
		Rows: []*mysql.TextRow{
			{Header: mysql.Header{SequenceID: 4}, Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "b", Value: bigBlob}}},
			{Header: mysql.Header{SequenceID: 6}, Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "b", Value: "tail-row"}}},
		},
		FinalResponse: &mysql.GenericResponse{Type: "EOF", Data: []byte{5, 0, 0, 7, 0xfe, 0, 0, 2, 0}},
	}
	selectMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "big-select", Kind: models.MySQL}
	selectMock.TestModeInfo.Lifetime = models.LifetimePerTest
	selectMock.Spec.MySQLRequests = []mysql.Request{comQueryReq("SELECT b FROM blobs")}
	selectMock.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 1}, Type: "TextResultSet"},
			Message: bigRS,
		},
	}}

	db := &fakeMockDb{
		perTest: []*models.Mock{insertMock, selectMock},
		session: []*models.Mock{nativeHandshake(), versionMock()},
	}
	client, done, sink := loggedIn(t, db)
	if err := client.c.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// 1. Send 17 MiB COM_QUERY split across 2 MySQL wire packets (seq 0, seq 1).
	writeMultiPacket := func(payload []byte) {
		t.Helper()
		var framed bytes.Buffer
		if _, _, err := mysqlUtils.WriteFramedPayload(&framed, payload, 0); err != nil {
			t.Fatalf("WriteFramedPayload: %v", err)
		}
		if _, err := client.c.Write(framed.Bytes()); err != nil {
			t.Fatalf("write multi-packet command: %v", err)
		}
	}

	writeMultiPacket(append([]byte{mysql.COM_QUERY}, insertSQL...))
	okPkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, client.c, nil)
	if err != nil {
		t.Fatalf("read OK after 17 MiB INSERT: %v", err)
	}
	if okPkt[3] != 2 || okPkt[4] != mysql.OK {
		t.Fatalf("after 17 MiB INSERT got seq=%d type=0x%02x, want seq=2 OK", okPkt[3], okPkt[4])
	}

	// 2. Send unmatched 17 MiB COM_QUERY -> answerMiss must answer ERR 1644 at seq 2.
	writeMultiPacket(append([]byte{mysql.COM_QUERY}, unmatchedSQL...))
	errPkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, client.c, nil)
	if err != nil {
		t.Fatalf("read ERR after unmatched 17 MiB INSERT: %v", err)
	}
	if errPkt[3] != 2 || errPkt[4] != mysql.ERR {
		t.Fatalf("after unmatched 17 MiB INSERT got seq=%d type=0x%02x, want seq=2 ERR", errPkt[3], errPkt[4])
	}
	if code := binary.LittleEndian.Uint16(errPkt[5:7]); code != missErrCode {
		t.Fatalf("miss ERR code = %d, want %d", code, missErrCode)
	}
	if len(sink.all()) != 1 {
		t.Fatalf("reported %d misses, want 1", len(sink.all()))
	}

	// 3. Send SELECT b FROM blobs -> read column count (seq 1), col def (seq 2),
	//    EOF (seq 3), 17 MiB row 0 (seq 4, 5), normal row 1 (seq 6), EOF (seq 7).
	client.send(0, append([]byte{mysql.COM_QUERY}, "SELECT b FROM blobs"...))
	readPkt := func(wantSeqs ...byte) []byte {
		t.Helper()
		var gotSeqs []byte
		pkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, client.c, func(hdr []byte) error {
			gotSeqs = append(gotSeqs, hdr[3])
			return nil
		})
		if err != nil {
			t.Fatalf("read packet (want seqs %v): %v", wantSeqs, err)
		}
		if !bytes.Equal(gotSeqs, wantSeqs) {
			t.Fatalf("packet seqs = %v, want %v", gotSeqs, wantSeqs)
		}
		return pkt
	}
	_ = readPkt(1) // column count
	_ = readPkt(2) // column definition
	_ = readPkt(3) // EOF after columns
	row0Raw := readPkt(4, 5)
	row0, _, err := rowscols.DecodeTextRow(ctx, logger, row0Raw, []*mysql.ColumnDefinition41{col})
	if err != nil {
		t.Fatalf("DecodeTextRow(row0): %v", err)
	}
	if got, _ := row0.Values[0].Value.(string); got != bigBlob {
		t.Fatalf("row0 payload len=%d, want %d", len(got), len(bigBlob))
	}
	row1Raw := readPkt(6)
	row1, _, err := rowscols.DecodeTextRow(ctx, logger, row1Raw, []*mysql.ColumnDefinition41{col})
	if err != nil {
		t.Fatalf("DecodeTextRow(row1): %v", err)
	}
	if got, _ := row1.Values[0].Value.(string); got != "tail-row" {
		t.Fatalf("row1 payload = %q, want %q", got, "tail-row")
	}
	eofFinal := readPkt(7)
	if !mysqlUtils.IsEOFPacket(eofFinal) {
		t.Fatalf("final packet is not EOF: % x", eofFinal)
	}

	// 4. Send unmocked >= 16 MiB COM_STMT_PREPARE with a '?' parameter (seq 0, 1)
	//    -> synthesized PREPARE_OK must start at seq 2 with paramDef at seq 3 and EOF at seq 4.
	bigPrepSQL := "SELECT ? /* " + bigBlob + " */"
	writeMultiPacket(append([]byte{mysql.COM_STMT_PREPARE}, bigPrepSQL...))
	prepOK := readPkt(2)
	if prepOK[4] != mysql.OK {
		t.Fatalf("17 MiB PREPARE_OK got type=0x%02x, want OK", prepOK[4])
	}
	_ = readPkt(3) // synthesized paramDef at seq 3 (proves match.go NextResponseSeq == 2)
	prepEOF := readPkt(4)
	if !mysqlUtils.IsEOFPacket(prepEOF) {
		t.Fatalf("17 MiB PREPARE param EOF is not EOF: % x", prepEOF)
	}

	// 5. Connection remains healthy for normal follow-up query.
	client.send(0, append([]byte{mysql.COM_QUERY}, "SELECT @@version"...))
	_ = readPkt(1) // col count
	_ = readPkt(2) // col def
	_ = readPkt(3) // EOF
	_ = readPkt(4) // row
	_ = readPkt(5) // EOF

	_ = client.c.Close()
	// net.Pipe returns io.ErrClosedPipe from SetReadDeadline if the client end
	// closes before the server goroutine enters ReadCommandPacket, or io.EOF
	// once Read is active; either is a clean peer close on net.Pipe.
	if err := <-done; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Replay ended with error: %v", err)
	}
}

// TestSimulateCommandPhasePreparedStatementCapAndReset proves that replay's
// command phase frees prepared statements on COM_STMT_CLOSE and clears all
// maps on COM_RESET_CONNECTION.
func TestSimulateCommandPhasePreparedStatementCapAndReset(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()

	resetMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "reset-conn", Kind: models.MySQL}
	resetMock.TestModeInfo.Lifetime = models.LifetimeSession
	resetMock.Spec.Metadata = map[string]string{"type": "config"}
	resetMock.Spec.MySQLRequests = []mysql.Request{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 0}, Type: "COM_RESET_CONNECTION"},
			Message: &mysql.ResetConnectionPacket{Command: mysql.COM_RESET_CONNECTION},
		},
	}}
	resetMock.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
			Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0002},
		},
	}}

	closeMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "close-stmt", Kind: models.MySQL}
	closeMock.TestModeInfo.Lifetime = models.LifetimeSession
	closeMock.Spec.Metadata = map[string]string{"type": "config", mysql.MetaQuery: "SELECT 42"}
	closeMock.Spec.MySQLRequests = []mysql.Request{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 5, SequenceID: 0}, Type: "COM_STMT_CLOSE"},
			Message: &mysql.StmtClosePacket{Status: mysql.COM_STMT_CLOSE, StatementID: 1},
		},
	}}

	db := &fakeMockDb{session: []*models.Mock{resetMock, closeMock}}
	clientEnd, serverEnd := net.Pipe()
	defer func() { _ = clientEnd.Close(); _ = serverEnd.Close() }()
	if err := clientEnd.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}

	decodeCtx := &wire.DecodeContext{
		Mode:               models.MODE_TEST,
		LastOp:             wire.NewLastOpMap(),
		PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
		StmtIDToQuery:      make(map[uint32]string),
		ServerGreetings:    wire.NewGreetings(),
		NextStmtID:         1,
	}
	decodeCtx.ServerGreetings.Store(serverEnd, &mysql.HandshakeV10Packet{CapabilityFlags: mysql.CLIENT_PROTOCOL_41})

	ret := make(chan error, 1)
	go func() {
		ret <- simulateCommandPhase(ctx, logger, serverEnd, testDBAddr, db, decodeCtx, models.OutgoingOptions{})
		_ = serverEnd.Close()
	}()

	sendPkt := func(payload []byte) {
		t.Helper()
		var buf bytes.Buffer
		if _, _, err := mysqlUtils.WriteFramedPayload(&buf, payload, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := clientEnd.Write(buf.Bytes()); err != nil {
			t.Fatal(err)
		}
	}

	// Prepare 10 distinct statements without closing (synthetic PREPARE_OK path).
	for i := 0; i < 10; i++ {
		q := "SELECT " + strings.Repeat("1", i+1)
		sendPkt(append([]byte{mysql.COM_STMT_PREPARE}, q...))
		pkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
		if err != nil {
			t.Fatalf("read PREPARE_OK %d: %v", i, err)
		}
		if pkt[4] != mysql.OK {
			t.Fatalf("PREPARE %d got 0x%02x, want OK", i, pkt[4])
		}
	}

	// Send COM_RESET_CONNECTION -> must clear every prepared statement on the connection.
	sendPkt([]byte{mysql.COM_RESET_CONNECTION})
	okPkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
	if err != nil {
		t.Fatalf("read OK after COM_RESET_CONNECTION: %v", err)
	}
	if okPkt[4] != mysql.OK {
		t.Fatalf("COM_RESET_CONNECTION got 0x%02x, want OK", okPkt[4])
	}

	// Prepare one more statement and close it -> maps must end empty.
	sendPkt(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT 42"...))
	prepOK, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
	if err != nil {
		t.Fatalf("read PREPARE_OK after reset: %v", err)
	}
	stmtID := binary.LittleEndian.Uint32(prepOK[5:9])
	closePayload := make([]byte, 5)
	closePayload[0] = mysql.COM_STMT_CLOSE
	binary.LittleEndian.PutUint32(closePayload[1:], stmtID)
	sendPkt(closePayload)

	// The 10 statements open at the reset stay (stale) until the next reset,
	// so that an EXECUTE or CLOSE the app still sends on one of them finds its
	// recording; a second reset forgets them.
	sendPkt([]byte{mysql.COM_RESET_CONNECTION})
	if okPkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil); err != nil || okPkt[4] != mysql.OK {
		t.Fatalf("second COM_RESET_CONNECTION: err=%v pkt=% x", err, okPkt)
	}

	// Close client cleanly (wait for simulateCommandPhase to exit on EOF or
	// net.Pipe SetReadDeadline ErrClosedPipe so we inspect decodeCtx race-free).
	_ = clientEnd.Close()
	if err := <-ret; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("simulateCommandPhase returned: %v", err)
	}
	if len(decodeCtx.PreparedStatements) != 0 || len(decodeCtx.StmtIDToQuery) != 0 {
		t.Fatalf("maps not empty after reset+close+reset: prep=%d q=%d",
			len(decodeCtx.PreparedStatements), len(decodeCtx.StmtIDToQuery))
	}
}

// TestSimulateCommandPhaseExecuteAfterSessionReset: an app that EXECUTEs a
// statement it prepared before a COM_RESET_CONNECTION gets the answer
// recorded for it (the server's ERR 1243), and an EXECUTE of a statement the
// connection never knew is answered with ERR 1243 as the server answers it;
// the connection stays open through both.
func TestSimulateCommandPhaseExecuteAfterSessionReset(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logger := zap.NewNop()

	const q = "SELECT a FROM t WHERE id = 1"
	resetMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "reset-conn", Kind: models.MySQL}
	resetMock.TestModeInfo.Lifetime = models.LifetimeSession
	resetMock.Spec.Metadata = map[string]string{"type": "config"}
	resetMock.Spec.MySQLRequests = []mysql.Request{{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 0}, Type: "COM_RESET_CONNECTION"},
		Message: &mysql.ResetConnectionPacket{Command: mysql.COM_RESET_CONNECTION},
	}}}
	resetMock.Spec.MySQLResponses = []mysql.Response{{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 1}, Type: "OK"},
		Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0002},
	}}}
	staleExec := &models.Mock{Version: models.GetVersion(), Kind: models.MySQL, Name: "exec-after-reset"}
	staleExec.TestModeInfo.Lifetime = models.LifetimeSession
	staleExec.Spec.Metadata = map[string]string{"type": "config", "requestOperation": "COM_STMT_EXECUTE", mysql.MetaQuery: q}
	staleExec.Spec.MySQLRequests = []mysql.Request{{PacketBundle: mysql.PacketBundle{
		Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
		Message: &mysql.StmtExecutePacket{Status: mysql.COM_STMT_EXECUTE, StatementID: 1},
		Meta:    map[string]string{mysql.MetaQuery: q},
	}}}
	staleExec.Spec.MySQLResponses = []mysql.Response{{PacketBundle: mysql.PacketBundle{
		Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "ERR"},
		Message: &mysql.ERRPacket{Header: mysql.ERR, ErrorCode: 1243, SQLStateMarker: "#", SQLState: "HY000",
			ErrorMessage: "Unknown prepared statement handler (1) given to mysqld_stmt_execute"},
	}}}
	db := &fakeMockDb{session: []*models.Mock{nativeHandshake(), versionMock(), resetMock, staleExec}}

	clientEnd, proxyEnd := net.Pipe()
	defer func() { _ = clientEnd.Close(); _ = proxyEnd.Close() }()
	decodeCtx := &wire.DecodeContext{
		Mode:               models.MODE_TEST,
		LastOp:             wire.NewLastOpMap(),
		PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
		StmtIDToQuery:      make(map[uint32]string),
		ServerGreetings:    wire.NewGreetings(),
		// Replay numbers this connection's statements from 7; the recording
		// was made where the statement was 1, so the recorded ERR names (1)
		// and an ERR made up here would name (7).
		NextStmtID: 7,
	}
	decodeCtx.ServerGreetings.Store(proxyEnd, &mysql.HandshakeV10Packet{CapabilityFlags: mysql.CLIENT_PROTOCOL_41})
	ret := make(chan error, 1)
	go func() {
		ret <- simulateCommandPhase(ctx, logger, proxyEnd, testDBAddr, db, decodeCtx, models.OutgoingOptions{})
		_ = proxyEnd.Close()
	}()
	send := func(payload []byte) {
		t.Helper()
		if _, _, err := mysqlUtils.WriteFramedPayload(clientEnd, payload, 0); err != nil {
			t.Fatalf("write command: %v", err)
		}
	}
	read := func(what string) []byte {
		t.Helper()
		pkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
		if err != nil {
			select {
			case rerr := <-ret:
				t.Fatalf("%s: connection ended: %v (read: %v)", what, rerr, err)
			case <-time.After(time.Second):
			}
			t.Fatalf("%s: %v", what, err)
		}
		return pkt
	}
	execPayload := func(id uint32) []byte {
		p := make([]byte, 10)
		p[0] = mysql.COM_STMT_EXECUTE
		binary.LittleEndian.PutUint32(p[1:5], id)
		binary.LittleEndian.PutUint32(p[6:10], 1)
		return p
	}
	errCode := func(pkt []byte) uint16 {
		if len(pkt) < 7 || pkt[4] != mysql.ERR {
			return 0
		}
		return binary.LittleEndian.Uint16(pkt[5:7])
	}

	send(append([]byte{mysql.COM_STMT_PREPARE}, q...))
	prepOK := read("PREPARE")
	stmtID := binary.LittleEndian.Uint32(prepOK[5:9])
	send([]byte{mysql.COM_RESET_CONNECTION})
	if ok := read("COM_RESET_CONNECTION"); ok[4] != mysql.OK {
		t.Fatalf("COM_RESET_CONNECTION got % x", ok[4:])
	}
	send(execPayload(stmtID))
	if pkt := read("EXECUTE of a statement prepared before the reset"); errCode(pkt) != 1243 || !strings.Contains(string(pkt), "(1)") {
		t.Fatalf("EXECUTE of statement %d prepared before the reset got % x, want the RECORDED ERR 1243 naming (1)", stmtID, pkt[4:])
	}
	for _, id := range []uint32{999, 998} {
		send(execPayload(id))
		pkt := read(fmt.Sprintf("EXECUTE of unknown statement %d", id))
		if got := errCode(pkt); got != 1243 || !strings.Contains(string(pkt), fmt.Sprintf("(%d)", id)) {
			t.Fatalf("EXECUTE of unknown statement %d got % x, want ERR 1243 naming it", id, pkt[4:])
		}
	}
	_ = clientEnd.Close()
	if err := <-ret; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("simulateCommandPhase returned: %v", err)
	}
}

// TestSimulateCommandPhaseTwentyThousandOpenStatementsStayExecutable: a
// connection that prepares 20,000 statements and closes none (Connector/J with
// useServerPrepStmts=true, cachePrepStmts=true, prepStmtCacheSize=20000
// against a server with a raised max_prepared_stmt_count, or TiDB) can still
// execute the first and the last one, and the connection stays open. A
// statement the client has not closed is never forgotten: its EXECUTE could
// not be decoded and the connection would end.
func TestSimulateCommandPhaseTwentyThousandOpenStatementsStayExecutable(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	logger := zap.NewNop()

	const open = 20000
	query := func(i int) string { return "SELECT col_" + letterName(i) + " FROM t" }
	execMock := func(i int, stmtID uint32, affected uint64) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    fmt.Sprintf("exec-%d", i),
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "requestOperation": "COM_STMT_EXECUTE", mysql.MetaQuery: query(i)},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
						Message: &mysql.StmtExecutePacket{Status: mysql.COM_STMT_EXECUTE, StatementID: stmtID},
						Meta:    map[string]string{mysql.MetaQuery: query(i)},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "OK"},
						Message: &mysql.OKPacket{Header: 0x00, AffectedRows: affected, StatusFlags: 0x0002},
					},
				}},
			},
		}
	}

	mockDB := &fakeMockDb{
		session: []*models.Mock{nativeHandshake(), versionMock(), execMock(1, 1, 11), execMock(open, open, 22)},
	}
	clientEnd, proxyEnd := net.Pipe()
	defer func() { _ = clientEnd.Close(); _ = proxyEnd.Close() }()

	decodeCtx := &wire.DecodeContext{
		Mode:               models.MODE_TEST,
		LastOp:             wire.NewLastOpMap(),
		PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
		StmtIDToQuery:      make(map[uint32]string),
		ServerGreetings:    wire.NewGreetings(),
		NextStmtID:         1,
	}
	decodeCtx.ServerGreetings.Store(proxyEnd, &mysql.HandshakeV10Packet{CapabilityFlags: mysql.CLIENT_PROTOCOL_41})

	ret := make(chan error, 1)
	go func() {
		ret <- simulateCommandPhase(ctx, logger, proxyEnd, testDBAddr, mockDB, decodeCtx, models.OutgoingOptions{})
		_ = proxyEnd.Close()
	}()

	sendPkt := func(payload []byte) {
		t.Helper()
		if _, _, err := mysqlUtils.WriteFramedPayload(clientEnd, payload, 0); err != nil {
			select {
			case rerr := <-ret:
				t.Fatalf("write command: %v (connection ended: %v)", err, rerr)
			default:
			}
			t.Fatalf("write command: %v", err)
		}
	}

	ids := make([]uint32, 0, open)
	for i := 1; i <= open; i++ {
		sendPkt(append([]byte{mysql.COM_STMT_PREPARE}, query(i)...))
		prepOK, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
		if err != nil {
			t.Fatalf("read PREPARE_OK %d: %v", i, err)
		}
		if prepOK[4] != mysql.OK {
			t.Fatalf("PREPARE %d got 0x%02x, want OK", i, prepOK[4])
		}
		ids = append(ids, binary.LittleEndian.Uint32(prepOK[5:9]))
	}

	// Zero-param execute: cmd + 4B stmtID + 1B flags + 4B iteration count.
	execPayload := func(id uint32) []byte {
		p := make([]byte, 10)
		p[0] = mysql.COM_STMT_EXECUTE
		binary.LittleEndian.PutUint32(p[1:5], id)
		binary.LittleEndian.PutUint32(p[6:10], 1)
		return p
	}
	for _, c := range []struct {
		id       uint32
		affected byte
	}{{ids[0], 11}, {ids[open-1], 22}, {ids[0], 11}} {
		sendPkt(execPayload(c.id))
		resp, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
		if err != nil {
			select {
			case rerr := <-ret:
				t.Fatalf("EXECUTE of open statement %d: connection ended: %v (read: %v)", c.id, rerr, err)
			case <-time.After(time.Second):
			}
			t.Fatalf("read EXECUTE response for open statement %d: %v", c.id, err)
		}
		if resp[4] != mysql.OK || resp[5] != c.affected {
			t.Fatalf("EXECUTE of open statement %d got % x, want OK with %d affected rows", c.id, resp[4:], c.affected)
		}
	}
	_ = clientEnd.Close()
	if err := <-ret; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("simulateCommandPhase returned: %v", err)
	}
	if len(decodeCtx.PreparedStatements) != open || len(decodeCtx.StmtIDToQuery) != open {
		t.Fatalf("after %d open PREPAREs the connection tracks prepared=%d queries=%d", open, len(decodeCtx.PreparedStatements), len(decodeCtx.StmtIDToQuery))
	}
}

// TestSimulateCommandPhaseClientClosesMidLargeResultSet proves that when a
// client closes its connection mid-way through a streaming >1 MiB result set,
// simulateCommandPhase exits promptly with a write error and a subsequent
// connection can still replay the exact same mock cleanly.
func TestSimulateCommandPhaseClientClosesMidLargeResultSet(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	logger := zap.NewNop()

	const numRows = 256
	const cellSize = 4096 // > 1 MiB total -> streaming path
	cell := strings.Repeat("Z", cellSize)
	col := &mysql.ColumnDefinition41{
		Header:       mysql.Header{SequenceID: 2},
		Catalog:      "def",
		Schema:       "db",
		Table:        "t",
		OrgTable:     "t",
		Name:         "payload",
		OrgName:      "payload",
		FixedLength:  0x0c,
		CharacterSet: 0x21,
		ColumnLength: cellSize,
		Type:         byte(mysql.FieldTypeLongBLOB),
	}
	rows := make([]*mysql.TextRow, numRows)
	for i := 0; i < numRows; i++ {
		rows[i] = &mysql.TextRow{
			Header: mysql.Header{SequenceID: byte(4 + i)},
			Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "payload", Value: cell}},
		}
	}
	eofAfterCols := []byte{0x05, 0x00, 0x00, 0x03, 0xfe, 0x00, 0x00, 0x02, 0x00}
	finalSeq := byte((4 + numRows) & 0xff)
	finalEOF := []byte{0x05, 0x00, 0x00, finalSeq, 0xfe, 0x00, 0x00, 0x02, 0x00}
	makeMock := func(name string) *models.Mock {
		return &models.Mock{
			Version: models.GetVersion(),
			Kind:    models.MySQL,
			Name:    name,
			Spec: models.MockSpec{
				Metadata: map[string]string{"type": "mocks", "requestOperation": "COM_QUERY"},
				MySQLRequests: []mysql.Request{{
					PacketBundle: mysql.PacketBundle{
						Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_QUERY"},
						Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: "SELECT payload FROM big_stream"},
					},
				}},
				MySQLResponses: []mysql.Response{{
					PacketBundle: mysql.PacketBundle{
						Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "TextResultSet"},
						Message: &mysql.TextResultSet{
							ColumnCount:     1,
							Columns:         []*mysql.ColumnDefinition41{col},
							EOFAfterColumns: eofAfterCols,
							Rows:            rows,
							FinalResponse:   &mysql.GenericResponse{Data: finalEOF, Type: "EOF"},
						},
					},
				}},
			},
		}
	}

	mockDB := &fakeMockDb{
		perTest: []*models.Mock{makeMock("big-1"), makeMock("big-2")},
		session: []*models.Mock{nativeHandshake(), versionMock()},
	}

	newTestDecodeCtx := func(conn net.Conn) *wire.DecodeContext {
		dc := &wire.DecodeContext{
			Mode:               models.MODE_TEST,
			LastOp:             wire.NewLastOpMap(),
			PreparedStatements: make(map[uint32]*mysql.StmtPrepareOkPacket),
			StmtIDToQuery:      make(map[uint32]string),
			ServerGreetings:    wire.NewGreetings(),
			NextStmtID:         1,
		}
		dc.ServerGreetings.Store(conn, &mysql.HandshakeV10Packet{CapabilityFlags: mysql.CLIENT_PROTOCOL_41})
		return dc
	}

	// Conn 1: read only first 4 KiB then close client socket mid-stream.
	c1, p1 := net.Pipe()
	dctx1 := newTestDecodeCtx(p1)
	ret1 := make(chan error, 1)
	go func() {
		ret1 <- simulateCommandPhase(ctx, logger, p1, testDBAddr, mockDB, dctx1, models.OutgoingOptions{})
	}()
	if _, _, err := mysqlUtils.WriteFramedPayload(c1, append([]byte{mysql.COM_QUERY}, "SELECT payload FROM big_stream"...), 0); err != nil {
		t.Fatalf("conn1 write query: %v", err)
	}
	buf := make([]byte, 4096)
	if _, err := io.ReadFull(c1, buf); err != nil {
		t.Fatalf("conn1 partial read: %v", err)
	}
	_ = c1.Close()
	if err := <-ret1; err == nil {
		t.Fatal("conn1: expected write error after client closed mid-stream, got nil")
	}
	_ = p1.Close()

	// Conn 2: full healthy read of the second mock succeeds completely.
	c2, p2 := net.Pipe()
	defer func() { _ = c2.Close(); _ = p2.Close() }()
	dctx2 := newTestDecodeCtx(p2)
	ret2 := make(chan error, 1)
	go func() {
		ret2 <- simulateCommandPhase(ctx, logger, p2, testDBAddr, mockDB, dctx2, models.OutgoingOptions{})
	}()
	if _, _, err := mysqlUtils.WriteFramedPayload(c2, append([]byte{mysql.COM_QUERY}, "SELECT payload FROM big_stream"...), 0); err != nil {
		t.Fatalf("conn2 write query: %v", err)
	}
	// Read colcount + 1 col + eof + numRows rows + finalEOF.
	totalPkts := 1 + 1 + 1 + numRows + 1
	var lastPkt []byte
	for i := 0; i < totalPkts; i++ {
		pkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, c2, nil)
		if err != nil {
			t.Fatalf("conn2 read packet %d/%d: %v", i+1, totalPkts, err)
		}
		lastPkt = pkt
	}
	if !mysqlUtils.IsEOFPacket(lastPkt) {
		t.Fatalf("conn2 last packet (of %d) is not EOF: len=%d head=% x", totalPkts, len(lastPkt), lastPkt[:min(len(lastPkt), 16)])
	}
	_ = c2.Close()
	if err := <-ret2; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("conn2 simulateCommandPhase returned: %v", err)
	}
}

// TestMatchCommandPrepareOKUsesDecodeCtxNextResponseSeq directly asserts that
// matchCommand's synthesized COM_STMT_PREPARE_OK response sets its header,
// parameter definitions, and trailing EOF sequence IDs from
// decodeCtx.NextResponseSeq BEFORE wire.WriteEncoded runs.
func TestMatchCommandPrepareOKUsesDecodeCtxNextResponseSeq(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	dctx := &wire.DecodeContext{
		Mode:                  models.MODE_TEST,
		LastOp:                wire.NewLastOpMap(),
		PreparedStatements:    make(map[uint32]*mysql.StmtPrepareOkPacket),
		StmtIDToQuery:         make(map[uint32]string),
		ServerGreetings:       wire.NewGreetings(),
		NextStmtID:            1,
		HasLastRequestNextSeq: true,
		LastRequestNextSeq:    2,
	}
	req := mysql.Request{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{
				Header: &mysql.Header{PayloadLength: 10, SequenceID: 0},
				Type:   mysql.CommandStatusToString(mysql.COM_STMT_PREPARE),
			},
			Message: &mysql.StmtPreparePacket{Query: "SELECT ?"},
		},
	}
	resp, matched, _, err := matchCommand(ctx, logger, req, &fakeMockDb{}, dctx, nil, nil)
	if err != nil {
		t.Fatalf("matchCommand: %v", err)
	}
	if !matched || resp == nil {
		t.Fatalf("expected synthetic PREPARE_OK response, got matched=%v resp=%v", matched, resp)
	}
	if resp.Header == nil || resp.Header.Header == nil || resp.Header.Header.SequenceID != 2 {
		t.Fatalf("PREPARE_OK header SequenceID = %+v, want 2", resp.Header)
	}
	okPkt, ok := resp.Message.(*mysql.StmtPrepareOkPacket)
	if !ok || len(okPkt.ParamDefs) != 1 {
		t.Fatalf("expected StmtPrepareOkPacket with 1 ParamDef, got %T (%+v)", resp.Message, resp.Message)
	}
	if okPkt.ParamDefs[0].Header.SequenceID != 3 {
		t.Fatalf("ParamDefs[0].Header.SequenceID = %d, want 3", okPkt.ParamDefs[0].Header.SequenceID)
	}
	if len(okPkt.EOFAfterParamDefs) < 4 || okPkt.EOFAfterParamDefs[3] != 4 {
		t.Fatalf("EOFAfterParamDefs seq = % x, want seq byte 4", okPkt.EOFAfterParamDefs)
	}
}

// letterName spells i in base-26 letters (0 -> "a", 26 -> "ba"), so the
// queries of different statements differ in more than a literal number, which
// the matcher's statement identity reads as the same statement.
func letterName(i int) string {
	b := []byte{byte('a' + i%26)}
	for i /= 26; i > 0; i /= 26 {
		b = append([]byte{byte('a' + i%26)}, b...)
	}
	return string(b)
}
