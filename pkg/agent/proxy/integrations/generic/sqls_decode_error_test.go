package generic

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestSQLServer_Refusal_EmitsTDSErrorOnOpenConn(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	var reported atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = models.WithMockMismatchReporter(ctx, func(err error) {
		if err != nil {
			reported.Add(1)
		}
	})

	db := newSharedWriteScanKeptMockDB(nil, nil, nil, nil, 0, true)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- decodeGeneric(ctx, zap.NewNop(), nil, server, nil, db, models.OutgoingOptions{})
	}()

	// Send a TDS SQLBatch (0x01) packet that has no matching mock.
	req := mk0937TDSBatch("SELECT value FROM own WHERE id = 'never-recorded'")
	for round := 1; round <= 2; round++ {
		if _, err := client.Write(req); err != nil {
			t.Fatalf("round %d write failed (connection closed prematurely?): %v", round, err)
		}
		_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
		hdr := make([]byte, 8)
		if _, err := io.ReadFull(client, hdr); err != nil {
			t.Fatalf("round %d read TDS error header failed: %v", round, err)
		}
		if hdr[0] != 0x04 || hdr[1] != 0x01 {
			t.Fatalf("round %d want TDS Tabular Result EOM (0x04,0x01), got (%#x,%#x)", round, hdr[0], hdr[1])
		}
		pktLen := int(binary.BigEndian.Uint16(hdr[2:4]))
		if pktLen <= 24 {
			t.Fatalf("round %d short TDS error packet len=%d", round, pktLen)
		}
		body := make([]byte, pktLen-8)
		if _, err := io.ReadFull(client, body); err != nil {
			t.Fatalf("round %d read TDS error body failed: %v", round, err)
		}
		if body[0] != 0xAA {
			t.Fatalf("round %d want TDS ERROR token 0xAA, got %#x", round, body[0])
		}
		errNum := binary.LittleEndian.Uint32(body[3:7])
		errClass := body[8]
		if errNum != 50000 || errClass != 16 {
			t.Fatalf("round %d want TDS error 50000/class 16, got %d/%d", round, errNum, errClass)
		}
		doneOff := len(body) - 13
		if body[doneOff] != 0xFD || binary.LittleEndian.Uint16(body[doneOff+1:doneOff+3]) != 0x0002 {
			t.Fatalf("round %d want trailing DONE_ERROR token (0xFD, 0x0002)", round)
		}
	}
	if got := reported.Load(); got != 2 {
		t.Fatalf("mismatch reporter calls=%d, want 2", got)
	}
	cancel()
	_ = client.Close()
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("decodeGeneric did not exit after cancel")
	}
}

func TestSQLServer_Attention0x06_EmitsDoneAttnAckOnOpenConn(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	var reported atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = models.WithMockMismatchReporter(ctx, func(err error) {
		if err != nil {
			reported.Add(1)
		}
	})

	db := newSharedWriteScanKeptMockDB(nil, nil, nil, nil, 0, true)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- decodeGeneric(ctx, zap.NewNop(), nil, server, nil, db, models.OutgoingOptions{})
	}()

	// First send a TDS SQLBatch so the connection is recognized as TDS.
	req := mk0937TDSBatch("SELECT value FROM own WHERE id = 'never-recorded'")
	if _, err := client.Write(req); err != nil {
		t.Fatalf("write TDS batch failed: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	hdr := make([]byte, 8)
	if _, err := io.ReadFull(client, hdr); err != nil {
		t.Fatalf("read error header failed: %v", err)
	}
	pktLen := int(binary.BigEndian.Uint16(hdr[2:4]))
	body := make([]byte, pktLen-8)
	if _, err := io.ReadFull(client, body); err != nil {
		t.Fatalf("read error body failed: %v", err)
	}

	// Now send a standard 8-byte MS-TDS Attention (0x06, EOM) packet.
	attn := []byte{0x06, 0x01, 0x00, 0x08, 0x00, 0x00, 0x01, 0x00}
	if _, err := client.Write(attn); err != nil {
		t.Fatalf("write TDS Attention failed: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	ack := make([]byte, 21)
	if _, err := io.ReadFull(client, ack); err != nil {
		t.Fatalf("read TDS Attention ACK failed: %v", err)
	}
	if ack[0] != 0x04 || ack[1] != 0x01 || binary.BigEndian.Uint16(ack[2:4]) != 21 {
		t.Fatalf("unexpected Attention ACK header: %x", ack[:8])
	}
	if ack[8] != 0xFD || binary.LittleEndian.Uint16(ack[9:11]) != 0x0020 {
		t.Fatalf("want DONE_ATTN (0xFD, 0x0020), got %x", ack[8:11])
	}
	// Attention ACK must NOT report a mock mismatch (only the 1st query did).
	if got := reported.Load(); got != 1 {
		t.Fatalf("mismatch reporter calls=%d, want 1", got)
	}
	cancel()
	_ = client.Close()
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("decodeGeneric did not exit after cancel")
	}
}
