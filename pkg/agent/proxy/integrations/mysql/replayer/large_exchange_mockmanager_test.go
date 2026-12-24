package replayer_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/replayer"
	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestReplayWithRealMockManagerStreamsLargeAnd17MiBResultSet exercises the
// full production proxy.MockManager (with ServeExactTest enabled) through
// replayer.Replay on both a >512 KiB streamed result set and a >=16 MiB
// multi-packet command/response exchange.
func TestReplayWithRealMockManagerStreamsLargeAnd17MiBResultSet(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()

	// Session handshake mock (minimal mysql_native_password handshake + OK).
	hsMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "hs", Kind: models.MySQL}
	hsMock.TestModeInfo.Lifetime = models.LifetimeSession
	hsMock.Spec.Metadata = map[string]string{"type": "config"}
	hsMock.Spec.MySQLRequests = []mysql.Request{{
		PacketBundle: mysql.PacketBundle{
			Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 10, SequenceID: 1}, Type: "HandshakeResponse41"},
			Message: &mysql.HandshakeResponse41Packet{
				CapabilityFlags: mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_PLUGIN_AUTH,
				MaxPacketSize:   1 << 24,
				CharacterSet:    45,
				Username:        "root",
				AuthPluginName:  "mysql_native_password",
			},
		},
	}}
	hsMock.Spec.MySQLResponses = []mysql.Response{
		{
			PacketBundle: mysql.PacketBundle{
				Header: &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 74, SequenceID: 0}, Type: "HandshakeV10"},
				Message: &mysql.HandshakeV10Packet{
					ProtocolVersion: 10,
					ServerVersion:   "8.0.36",
					ConnectionID:    1,
					AuthPluginData:  []byte("12345678901234567890"),
					CapabilityFlags: mysql.CLIENT_PROTOCOL_41 | mysql.CLIENT_PLUGIN_AUTH,
					CharacterSet:    45,
					StatusFlags:     0x0002,
					AuthPluginName:  "mysql_native_password",
				},
			},
		},
		{
			PacketBundle: mysql.PacketBundle{
				Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 7, SequenceID: 2}, Type: "OK"},
				Message: &mysql.OKPacket{Header: mysql.OK, StatusFlags: 0x0002},
			},
		},
	}

	col := &mysql.ColumnDefinition41{
		Header:       mysql.Header{SequenceID: 2},
		Catalog:      "def",
		Name:         "payload",
		OrgName:      "payload",
		FixedLength:  0x0c,
		CharacterSet: 63,
		ColumnLength: 1 << 30,
		Type:         byte(mysql.FieldTypeLongBLOB),
		Filler:       []byte{0, 0},
	}

	// 1. >512 KiB result set (40 x 16 KiB = 640 KiB, streams uncached).
	midVal := strings.Repeat("S", 16<<10)
	midRows := make([]*mysql.TextRow, 40)
	for i := range midRows {
		midRows[i] = &mysql.TextRow{
			Header: mysql.Header{SequenceID: byte(4 + i)},
			Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "payload", Value: midVal}},
		}
	}
	midRS := &mysql.TextResultSet{
		ColumnCount:     1,
		Columns:         []*mysql.ColumnDefinition41{col},
		EOFAfterColumns: []byte{5, 0, 0, 3, 0xfe, 0, 0, 2, 0},
		Rows:            midRows,
		FinalResponse:   &mysql.GenericResponse{Type: "EOF", Data: []byte{5, 0, 0, byte(4 + len(midRows)), 0xfe, 0, 0, 2, 0}},
	}
	midSQL := "SELECT payload FROM streamed_640k"
	midMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "mid-stream", Kind: models.MySQL}
	midMock.TestModeInfo.Lifetime = models.LifetimePerTest
	midMock.Spec.Metadata = map[string]string{mysql.MetaQuery: midSQL}
	midMock.Spec.MySQLRequests = []mysql.Request{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: uint32(1 + len(midSQL)), SequenceID: 0}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: midSQL},
		},
	}}
	midMock.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 1}, Type: "TextResultSet"},
			Message: midRS,
		},
	}}

	// 2. 17 MiB multi-packet command + 17 MiB multi-packet result set.
	bigBlob := strings.Repeat("M", 17<<20)
	bigSQL := "SELECT '" + bigBlob + "'"
	bigRS := &mysql.TextResultSet{
		ColumnCount:     1,
		Columns:         []*mysql.ColumnDefinition41{col},
		EOFAfterColumns: []byte{5, 0, 0, 3, 0xfe, 0, 0, 2, 0},
		Rows: []*mysql.TextRow{
			{Header: mysql.Header{SequenceID: 4}, Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "payload", Value: bigBlob}}},
		},
		FinalResponse: &mysql.GenericResponse{Type: "EOF", Data: []byte{5, 0, 0, 6, 0xfe, 0, 0, 2, 0}},
	}
	bigMock := &models.Mock{Version: "api.keploy.io/v1beta1", Name: "big-17m", Kind: models.MySQL}
	bigMock.TestModeInfo.Lifetime = models.LifetimePerTest
	bigMock.Spec.Metadata = map[string]string{mysql.MetaQuery: bigSQL}
	bigMock.Spec.MySQLRequests = []mysql.Request{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: mysqlUtils.MaxPacketPayload, SequenceID: 0}, Type: "COM_QUERY"},
			Message: &mysql.QueryPacket{Command: mysql.COM_QUERY, Query: bigSQL},
		},
	}}
	bigMock.Spec.MySQLResponses = []mysql.Response{{
		PacketBundle: mysql.PacketBundle{
			Header:  &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 1}, Type: "TextResultSet"},
			Message: bigRS,
		},
	}}

	mm := proxy.NewMockManager(nil, nil, zap.NewNop())
	defer mm.Close()
	mm.SetMocksWithWindow([]*models.Mock{hsMock}, []*models.Mock{midMock, bigMock}, models.BaseTime, time.Now().Add(time.Hour))
	mm.ServeExactTest("T1", []*models.Mock{midMock, bigMock})

	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close(); _ = serverConn.Close() }()
	if err := clientConn.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- replayer.Replay(ctx, logger, serverConn, &models.ConditionalDstCfg{Addr: "127.0.0.1:3306"}, mm, models.OutgoingOptions{})
	}()

	// Complete MySQL handshake over net.Pipe.
	if _, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil); err != nil {
		t.Fatalf("read HandshakeV10: %v", err)
	}
	var hsBody bytes.Buffer
	_ = binary.Write(&hsBody, binary.LittleEndian, uint32(mysql.CLIENT_PROTOCOL_41|mysql.CLIENT_PLUGIN_AUTH))
	_ = binary.Write(&hsBody, binary.LittleEndian, uint32(1<<24))
	hsBody.WriteByte(45)
	hsBody.Write(make([]byte, 23))
	hsBody.WriteString("root\x00\x00mysql_native_password\x00")
	if _, _, err := mysqlUtils.WriteFramedPayload(clientConn, hsBody.Bytes(), 1); err != nil {
		t.Fatalf("write HandshakeResponse41: %v", err)
	}
	if okPkt, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil); err != nil || okPkt[4] != mysql.OK {
		t.Fatalf("read login OK: err=%v pkt=% x", err, okPkt)
	}

	// Query 1: 640 KiB streamed result set.
	if _, _, err := mysqlUtils.WriteFramedPayload(clientConn, append([]byte{mysql.COM_QUERY}, midSQL...), 0); err != nil {
		t.Fatalf("write midSQL: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil); err != nil {
			t.Fatalf("midSQL header %d: %v", i, err)
		}
	}
	for i := 0; i < len(midRows); i++ {
		raw, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil)
		if err != nil {
			t.Fatalf("midSQL row %d: %v", i, err)
		}
		row, _, err := rowscols.DecodeTextRow(ctx, logger, raw, []*mysql.ColumnDefinition41{col})
		if err != nil || row.Values[0].Value != midVal {
			t.Fatalf("midSQL row %d decode mismatch: err=%v", i, err)
		}
	}
	if eof, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil); err != nil || !mysqlUtils.IsEOFPacket(eof) {
		t.Fatalf("midSQL final EOF: err=%v", err)
	}
	if midRS.WireCache().Load(0) != nil {
		t.Fatal("640 KiB result set populated WireCache; must stream uncached")
	}

	// Query 2: 17 MiB multi-packet command -> 17 MiB multi-packet response shifted to seq 2..7.
	if _, _, err := mysqlUtils.WriteFramedPayload(clientConn, append([]byte{mysql.COM_QUERY}, bigSQL...), 0); err != nil {
		t.Fatalf("write bigSQL: %v", err)
	}
	for _, wantSeq := range []byte{2, 3, 4} {
		p, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil)
		if err != nil || p[3] != wantSeq {
			t.Fatalf("bigSQL header seq=%v want=%d err=%v", p[3], wantSeq, err)
		}
	}
	// ReadPacketBufferChecked reassembles multi-packet rows (>= 16 MiB) into
	// one buffer whose header carries the first packet's seq (5) and payload
	// length 0xffffff followed by the continuation payload bytes (seq 6).
	rowJoined, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil)
	if err != nil || rowJoined[3] != 5 || mysqlUtils.GetPayloadLength(rowJoined[:3]) != mysqlUtils.MaxPacketPayload {
		t.Fatalf("bigSQL joined 17 MiB row: err=%v len=%d", err, len(rowJoined))
	}
	row, _, err := rowscols.DecodeTextRow(ctx, logger, rowJoined, []*mysql.ColumnDefinition41{col})
	if err != nil || row.Values[0].Value != bigBlob {
		t.Fatalf("bigSQL 17 MiB row mismatch: err=%v", err)
	}
	if eof, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, clientConn, nil); err != nil || eof[3] != 7 || !mysqlUtils.IsEOFPacket(eof) {
		t.Fatalf("bigSQL final EOF: err=%v", err)
	}

	_ = clientConn.Close()
	if err := <-done; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Replay ended with error: %v", err)
	}
}
