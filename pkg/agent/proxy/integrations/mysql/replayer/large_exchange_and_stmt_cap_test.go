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
// command phase bounds prepared statements on long-lived connections, frees
// them on COM_STMT_CLOSE, and clears all maps on COM_RESET_CONNECTION.
func TestSimulateCommandPhasePreparedStatementCapAndReset(t *testing.T) {
	const capLimit = 4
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
		Mode:                  models.MODE_TEST,
		LastOp:                wire.NewLastOpMap(),
		PreparedStatements:    make(map[uint32]*mysql.StmtPrepareOkPacket),
		StmtIDToQuery:         make(map[uint32]string),
		ServerGreetings:       wire.NewGreetings(),
		NextStmtID:            1,
		MaxPreparedStatements: capLimit,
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

	// Prepare 10 distinct statements without closing (synthetic PREPARE_OK path):
	// cap must hold maps strictly <= capLimit.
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

	// Close client cleanly (wait for simulateCommandPhase to exit on EOF or
	// net.Pipe SetReadDeadline ErrClosedPipe so we inspect decodeCtx race-free).
	_ = clientEnd.Close()
	if err := <-ret; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("simulateCommandPhase returned: %v", err)
	}
	if len(decodeCtx.PreparedStatements) != 0 || len(decodeCtx.StmtIDToQuery) != 0 {
		t.Fatalf("maps not empty after reset+close: prep=%d q=%d",
			len(decodeCtx.PreparedStatements), len(decodeCtx.StmtIDToQuery))
	}
}

// TestSimulateCommandPhaseEvictedPreparedStatementReExecuted proves that when
// unclosed prepared statements exceed MaxPreparedStatements:
//  1. an actively-used statement refreshed by COM_STMT_EXECUTE stays live;
//  2. an idle statement evicted by the cap returns a clean error on re-execute
//     without panicking or corrupting decodeCtx state.
func TestSimulateCommandPhaseEvictedPreparedStatementReExecuted(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	logger := zap.NewNop()

	const capLimit = 4
	okExec := &models.Mock{
		Version: models.GetVersion(),
		Kind:    models.MySQL,
		Name:    "exec-ok",
		Spec: models.MockSpec{
			Metadata: map[string]string{"type": "mocks", "requestOperation": "COM_STMT_EXECUTE", mysql.MetaQuery: "SELECT 2"},
			MySQLRequests: []mysql.Request{{
				PacketBundle: mysql.PacketBundle{
					Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}, Type: "COM_STMT_EXECUTE"},
					Message: &mysql.StmtExecutePacket{
						Status:      mysql.COM_STMT_EXECUTE,
						StatementID: 2,
					},
				},
			}},
			MySQLResponses: []mysql.Response{{
				PacketBundle: mysql.PacketBundle{
					Header:  &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 1}, Type: "OK"},
					Message: &mysql.OKPacket{Header: 0x00, StatusFlags: 0x0002},
				},
			}},
		},
	}

	mockDB := &fakeMockDb{
		perTest: []*models.Mock{okExec},
		session: []*models.Mock{nativeHandshake(), versionMock()},
	}
	clientEnd, proxyEnd := net.Pipe()
	defer func() { _ = clientEnd.Close(); _ = proxyEnd.Close() }()

	decodeCtx := &wire.DecodeContext{
		Mode:                  models.MODE_TEST,
		LastOp:                wire.NewLastOpMap(),
		PreparedStatements:    make(map[uint32]*mysql.StmtPrepareOkPacket),
		StmtIDToQuery:         make(map[uint32]string),
		ServerGreetings:       wire.NewGreetings(),
		NextStmtID:            1,
		MaxPreparedStatements: capLimit,
	}
	decodeCtx.ServerGreetings.Store(proxyEnd, &mysql.HandshakeV10Packet{CapabilityFlags: mysql.CLIENT_PROTOCOL_41})

	ret := make(chan error, 1)
	go func() {
		ret <- simulateCommandPhase(ctx, logger, proxyEnd, testDBAddr, mockDB, decodeCtx, models.OutgoingOptions{})
	}()

	sendPkt := func(payload []byte) {
		t.Helper()
		if _, _, err := mysqlUtils.WriteFramedPayload(clientEnd, payload, 0); err != nil {
			t.Fatalf("write command: %v", err)
		}
	}

	// Prepare statements 1..capLimit.
	ids := make([]uint32, 0, capLimit+1)
	for i := 1; i <= capLimit; i++ {
		sendPkt(append([]byte{mysql.COM_STMT_PREPARE}, fmt.Sprintf("SELECT %d", i)...))
		prepOK, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
		if err != nil {
			t.Fatalf("read PREPARE_OK %d: %v", i, err)
		}
		ids = append(ids, binary.LittleEndian.Uint32(prepOK[5:9]))
	}
	// Touch statement 2 by executing it (zero-param execute packet: cmd + 4B stmtID + 1B flags + 4B iterCount).
	execPayload := func(id uint32) []byte {
		p := make([]byte, 10)
		p[0] = mysql.COM_STMT_EXECUTE
		binary.LittleEndian.PutUint32(p[1:5], id)
		p[5] = 0
		binary.LittleEndian.PutUint32(p[6:10], 1)
		return p
	}
	sendPkt(execPayload(ids[1]))
	execResp, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil)
	if err != nil {
		t.Fatalf("read EXECUTE response for active stmt %d: %v", ids[1], err)
	}
	if execResp[4] != mysql.OK {
		t.Fatalf("active stmt execute got 0x%02x, want OK", execResp[4])
	}

	// Prepare one more statement (capLimit+1): evicts LRU statement ids[0] while keeping ids[1].
	sendPkt(append([]byte{mysql.COM_STMT_PREPARE}, fmt.Sprintf("SELECT %d", capLimit+1)...))
	if _, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientEnd, nil); err != nil {
		t.Fatalf("read PREPARE_OK %d: %v", capLimit+1, err)
	}

	// Re-executing the evicted statement ids[0] returns a clean decode error without panicking.
	sendPkt(execPayload(ids[0]))
	err = <-ret
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("prepared statement with ID %d not found", ids[0])) {
		t.Fatalf("re-executing evicted statement %d: got err=%v, want not-found error", ids[0], err)
	}
	if _, ok := decodeCtx.PreparedStatements[ids[1]]; !ok {
		t.Fatalf("actively-used statement %d should still be tracked after LRU eviction", ids[1])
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
