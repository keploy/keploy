package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync/atomic"

	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/preparedstmt"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// wireCacheMaxStreamEntry is the largest estimated result set payload that
// WriteEncoded materializes into the shared EncodedPayload cache on its first
// serve. A larger result set streams row by row directly into the caller's
// writer (O(1) extra heap) on its first serve. From its second serve, when its
// payload fits the cache's budget (mysql.WireCacheBudget), it is encoded once
// into a buffer of exactly the size its first serve wrote and cached, and every
// later serve copies the cached bytes, as main does: re-encoding every cell of
// a lookup answer served again and again from a reusable mock took over twice
// as long as the copy. A large answer served once, as most are, never takes a
// whole-answer buffer.
const wireCacheMaxStreamEntry = 512 << 10

// maxEncodedAnswer is the largest encoded answer (1 GiB) whose framed copy
// EncodeToBinary sizes up front. It decides only that: a larger answer, which
// a result set of many packets may legally be, is still served, its copy
// grown by append.
const maxEncodedAnswer = 1 << 30

// resultSetEncodes counts the result sets EncodeToBinary encoded rather than
// served from their cache.
var resultSetEncodes atomic.Uint64

// ResultSetEncodes returns how many result sets EncodeToBinary has encoded
// since the process started, rather than served from their cache. Tests read
// it to prove a recorded answer is encoded once however often it is served,
// while its payload stays cached.
func ResultSetEncodes() uint64 { return resultSetEncodes.Load() }

// WriteEncoded writes the wire bytes of packet directly to w, streaming large
// result sets row-by-row in O(1) extra heap (avoiding whole-resultset buffers
// and WireCache churn) and writing cached small result sets in two zero-copy
// writes without allocating a combined header+payload slice.
func WriteEncoded(ctx context.Context, logger *zap.Logger, w io.Writer, packet *mysql.PacketBundle, clientConn net.Conn, decodeCtx *DecodeContext) (int64, error) {
	if packet == nil {
		return 0, fmt.Errorf("packet is nil")
	}
	if packet.Header == nil {
		return 0, fmt.Errorf("packet header is nil for message type %T", packet.Message)
	}

	serverGreeting, ok := decodeCtx.ServerGreetings.Load(clientConn)
	if !ok {
		return 0, fmt.Errorf("server greeting not found for connection %s", clientConn.RemoteAddr().String())
	}

	var recordedSeq byte
	if packet.Header.Header != nil {
		recordedSeq = packet.Header.Header.SequenceID
	}
	firstSeq := recordedSeq
	if decodeCtx != nil && decodeCtx.HasLastRequestNextSeq {
		firstSeq = decodeCtx.LastRequestNextSeq
	}
	seqDelta := firstSeq - recordedSeq

	switch pkt := packet.Message.(type) {
	case *mysql.TextResultSet:
		framing := decodeCtx.MetadataFraming()
		if seqDelta != 0 {
			n, err := query.WriteTextResultSetWithSeqDelta(ctx, logger, w, pkt, firstSeq, seqDelta, framing)
			if err != nil {
				return n, fmt.Errorf("error encoding TextResultSet: %v", err)
			}
			resultSetEncodes.Add(1)
			logEncodedPacket(logger, packet.Header.Type, n, nil)
			return n, nil
		}
		if data := pkt.WireCache().Load(framing); data != nil {
			n, err := writeHeaderAndPayload(w, query.ColumnCountPayloadLen(pkt.ColumnCount, framing), firstSeq, data)
			logEncodedPacket(logger, packet.Header.Type, n, err)
			return n, err
		}
		if exceedsTextStreamThreshold(pkt, wireCacheMaxStreamEntry) {
			cache := pkt.WireCache()
			if prev, ok := cache.ServedBefore(); ok && cacheable(prev) {
				data, err := query.EncodeTextResultSetSized(ctx, logger, pkt, framing, int(prev-4))
				if err != nil {
					return 0, fmt.Errorf("error encoding TextResultSet: %v", err)
				}
				data = cache.Store(framing, data)
				resultSetEncodes.Add(1)
				n, err := writeHeaderAndPayload(w, query.ColumnCountPayloadLen(pkt.ColumnCount, framing), firstSeq, data)
				logEncodedPacket(logger, packet.Header.Type, n, err)
				return n, err
			}
			n, err := query.WriteTextResultSet(ctx, logger, w, pkt, firstSeq, framing)
			if err != nil {
				return n, fmt.Errorf("error encoding TextResultSet: %v", err)
			}
			cache.NoteServed(n)
			resultSetEncodes.Add(1)
			logEncodedPacket(logger, packet.Header.Type, n, nil)
			return n, nil
		}
		data, err := query.EncodeTextResultSet(ctx, logger, pkt, framing)
		if err != nil {
			return 0, fmt.Errorf("error encoding TextResultSet: %v", err)
		}
		data = pkt.WireCache().Store(framing, data)
		resultSetEncodes.Add(1)
		n, err := writeHeaderAndPayload(w, query.ColumnCountPayloadLen(pkt.ColumnCount, framing), firstSeq, data)
		logEncodedPacket(logger, packet.Header.Type, n, err)
		return n, err

	case *mysql.BinaryProtocolResultSet:
		framing := decodeCtx.MetadataFraming()
		if seqDelta != 0 {
			n, err := query.WriteBinaryResultSetWithSeqDelta(ctx, logger, w, pkt, firstSeq, seqDelta, framing)
			if err != nil {
				return n, fmt.Errorf("error encoding BinaryProtocolResultSet: %v", err)
			}
			resultSetEncodes.Add(1)
			logEncodedPacket(logger, packet.Header.Type, n, nil)
			return n, nil
		}
		if data := pkt.WireCache().Load(framing); data != nil {
			n, err := writeHeaderAndPayload(w, query.ColumnCountPayloadLen(pkt.ColumnCount, framing), firstSeq, data)
			logEncodedPacket(logger, packet.Header.Type, n, err)
			return n, err
		}
		if exceedsBinaryStreamThreshold(pkt, wireCacheMaxStreamEntry) {
			cache := pkt.WireCache()
			if prev, ok := cache.ServedBefore(); ok && cacheable(prev) {
				data, err := query.EncodeBinaryResultSetSized(ctx, logger, pkt, framing, int(prev-4))
				if err != nil {
					return 0, fmt.Errorf("error encoding BinaryProtocolResultSet: %v", err)
				}
				data = cache.Store(framing, data)
				resultSetEncodes.Add(1)
				n, err := writeHeaderAndPayload(w, query.ColumnCountPayloadLen(pkt.ColumnCount, framing), firstSeq, data)
				logEncodedPacket(logger, packet.Header.Type, n, err)
				return n, err
			}
			n, err := query.WriteBinaryResultSet(ctx, logger, w, pkt, firstSeq, framing)
			if err != nil {
				return n, fmt.Errorf("error encoding BinaryProtocolResultSet: %v", err)
			}
			cache.NoteServed(n)
			resultSetEncodes.Add(1)
			logEncodedPacket(logger, packet.Header.Type, n, nil)
			return n, nil
		}
		data, err := query.EncodeBinaryResultSet(ctx, logger, pkt, framing)
		if err != nil {
			return 0, fmt.Errorf("error encoding BinaryProtocolResultSet: %v", err)
		}
		data = pkt.WireCache().Store(framing, data)
		resultSetEncodes.Add(1)
		n, err := writeHeaderAndPayload(w, query.ColumnCountPayloadLen(pkt.ColumnCount, framing), firstSeq, data)
		logEncodedPacket(logger, packet.Header.Type, n, err)
		return n, err
	}

	data, err := encodeNonResultSetPayload(ctx, logger, packet, serverGreeting, clientConn, decodeCtx)
	if err != nil {
		return 0, err
	}
	if isCompositeMessage(packet.Message) {
		payloadLen := len(data)
		if packet.Header.Header != nil {
			payloadLen = int(packet.Header.Header.PayloadLength)
		}
		if seqDelta != 0 && payloadLen > 0 && payloadLen < len(data) {
			shiftTrailingPacketSeqs(data[payloadLen:], seqDelta)
		}
		n, err := writeHeaderAndPayload(w, payloadLen, firstSeq, data)
		logEncodedPacket(logger, packet.Header.Type, n, err)
		return n, err
	}
	_, n, err := mysqlUtils.WriteFramedPayload(w, data, firstSeq)
	logEncodedPacket(logger, packet.Header.Type, n, err)
	return n, err
}

func writeHeaderAndPayload(w io.Writer, firstLen int, seq byte, data []byte) (int64, error) {
	// Fast path for buffered writers (such as *bufio.Writer and *bytes.Buffer):
	// WriteByte avoids escaping a 4-byte stack header slice across io.Writer.
	if bw, ok := w.(io.ByteWriter); ok {
		if err := bw.WriteByte(byte(firstLen)); err != nil {
			return 0, err
		}
		if err := bw.WriteByte(byte(firstLen >> 8)); err != nil {
			return 1, err
		}
		if err := bw.WriteByte(byte(firstLen >> 16)); err != nil {
			return 2, err
		}
		if err := bw.WriteByte(seq); err != nil {
			return 3, err
		}
		n2, err := w.Write(data)
		return int64(4 + n2), err
	}
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(firstLen))
	hdr[3] = seq
	n1, err := w.Write(hdr[:])
	if err != nil {
		return int64(n1), err
	}
	n2, err := w.Write(data)
	return int64(n1 + n2), err
}

func logEncodedPacket(logger *zap.Logger, pktType string, written int64, err error) {
	if err != nil || logger == nil {
		return
	}
	if ce := logger.Check(zap.DebugLevel, "Encoded Packet"); ce != nil {
		ce.Write(zap.String("packet", pktType), zap.Int64("bytes", written))
	}
}

// cacheable reports whether an answer whose serve wrote n bytes (its first
// packet's 4-byte header included) fits the encode cache's budget.
func cacheable(n int64) bool {
	return n > 4 && n-4+mysql.WireEntryCost <= mysql.WireCacheBudget
}

func exceedsTextStreamThreshold(rs *mysql.TextResultSet, limit int64) bool {
	var est int64
	for _, col := range rs.Columns {
		est += int64(len(col.Catalog)+len(col.Schema)+len(col.Table)+len(col.OrgTable)+len(col.Name)+len(col.OrgName)) + 24
		if est > limit {
			return true
		}
	}
	for _, row := range rs.Rows {
		est += 4
		for _, cell := range row.Values {
			switch v := cell.Value.(type) {
			case nil:
				est++
			case string:
				est += int64(len(v)) + 4
			case []byte:
				est += int64(len(v)) + 4
			default:
				est += 16
			}
		}
		if est > limit {
			return true
		}
	}
	return est > limit
}

func exceedsBinaryStreamThreshold(rs *mysql.BinaryProtocolResultSet, limit int64) bool {
	var est int64
	for _, col := range rs.Columns {
		est += int64(len(col.Catalog)+len(col.Schema)+len(col.Table)+len(col.OrgTable)+len(col.Name)+len(col.OrgName)) + 24
		if est > limit {
			return true
		}
	}
	for _, row := range rs.Rows {
		est += int64(5 + len(row.RowNullBuffer))
		for _, cell := range row.Values {
			switch v := cell.Value.(type) {
			case nil:
			case string:
				est += int64(len(v)) + 4
			case []byte:
				est += int64(len(v)) + 4
			default:
				est += 12
			}
		}
		if est > limit {
			return true
		}
	}
	return est > limit
}

func encodeNonResultSetPayload(ctx context.Context, logger *zap.Logger, packet *mysql.PacketBundle, serverGreeting *mysql.HandshakeV10Packet, clientConn net.Conn, decodeCtx *DecodeContext) ([]byte, error) {
	switch pkt := packet.Message.(type) {
	case *mysql.EOFPacket:
		data, err := phase.EncodeEOF(ctx, pkt, serverGreeting.CapabilityFlags)
		if err != nil {
			return nil, fmt.Errorf("error encoding EOF packet: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.EOF)
		return data, nil
	case *mysql.ERRPacket:
		data, err := phase.EncodeErr(ctx, pkt, serverGreeting.CapabilityFlags)
		if err != nil {
			return nil, fmt.Errorf("error encoding ERR packet: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.ERR)
		return data, nil
	case *mysql.OKPacket:
		data, err := phase.EncodeOk(ctx, pkt, serverGreeting.CapabilityFlags)
		if err != nil {
			return nil, fmt.Errorf("error encoding OK packet: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.OK)
		return data, nil
	case *mysql.AuthMoreDataPacket:
		data, err := conn.EncodeAuthMoreData(ctx, pkt)
		if err != nil {
			return nil, fmt.Errorf("error encoding AuthMoreData packet: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.AuthMoreData)
		return data, nil
	case *mysql.AuthSwitchRequestPacket:
		data, err := conn.EncodeAuthSwitchRequest(ctx, pkt)
		if err != nil {
			return nil, fmt.Errorf("error encoding AuthSwitchRequest packet: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.AuthSwitchRequest)
		return data, nil
	case *mysql.HandshakeV10Packet:
		data, err := conn.EncodeHandshakeV10(ctx, logger, pkt)
		if err != nil {
			return nil, fmt.Errorf("error encoding HandshakeV10 packet: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.HandshakeV10)
		return data, nil
	case *mysql.StmtPrepareOkPacket:
		data, err := preparedstmt.EncodePrepareOk(ctx, logger, pkt, serverGreeting.CapabilityFlags, decodeCtx.MetadataFraming())
		if err != nil {
			return nil, fmt.Errorf("error encoding StmtPrepareOkPacket: %v", err)
		}
		decodeCtx.LastOp.Store(clientConn, mysql.COM_STMT_PREPARE)
		return data, nil
	default:
		return nil, fmt.Errorf("unhandled mysql message type %T for encoding", packet.Message)
	}
}

// EncodeToBinary returns the wire bytes of packet. A text or binary result set
// is encoded on its first serve: its payload is cached on the result set
// (mysql.EncodedPayload) and every later serve copies it after a fresh header.
// The cache keeps at most 64 MiB of payloads in the process; a serve of an
// answer it evicted encodes it again, to the same bytes.
func EncodeToBinary(ctx context.Context, logger *zap.Logger, packet *mysql.PacketBundle, clientConn net.Conn, decodeCtx *DecodeContext) ([]byte, error) {

	if packet == nil {
		return nil, fmt.Errorf("packet is nil")
	}

	var data []byte
	var err error
	// firstLen, when set, is the payload length of a composite message's
	// first packet, as encoded here (see the header below).
	firstLen := -1

	//Get the server greeting from the decode context
	serverGreeting, ok := decodeCtx.ServerGreetings.Load(clientConn)
	if !ok {
		return nil, fmt.Errorf("server greeting not found for connection %s", clientConn.RemoteAddr().String())
	}

	switch packet.Message.(type) {
	case *mysql.TextResultSet:
		pkt, ok := packet.Message.(*mysql.TextResultSet)
		if !ok {
			return nil, fmt.Errorf("expected TextResultSet, got %T", packet.Message)
		}

		framing := decodeCtx.MetadataFraming()
		if data = pkt.WireCache().Load(framing); data == nil {
			data, err = query.EncodeTextResultSet(ctx, logger, pkt, framing)
			if err != nil {
				return nil, fmt.Errorf("error encoding TextResultSet: %v", err)
			}
			data = pkt.WireCache().Store(framing, data)
			resultSetEncodes.Add(1)
		}
		firstLen = query.ColumnCountPayloadLen(pkt.ColumnCount, framing)

	case *mysql.BinaryProtocolResultSet:
		pkt, ok := packet.Message.(*mysql.BinaryProtocolResultSet)
		if !ok {
			return nil, fmt.Errorf("expected BinaryProtocolResultSet, got %T", packet.Message)
		}

		framing := decodeCtx.MetadataFraming()
		if data = pkt.WireCache().Load(framing); data == nil {
			data, err = query.EncodeBinaryResultSet(ctx, logger, pkt, framing)
			if err != nil {
				return nil, fmt.Errorf("error encoding BinaryProtocolResultSet: %v", err)
			}
			data = pkt.WireCache().Store(framing, data)
			resultSetEncodes.Add(1)
		}
		firstLen = query.ColumnCountPayloadLen(pkt.ColumnCount, framing)

	default:
		data, err = encodeNonResultSetPayload(ctx, logger, packet, serverGreeting, clientConn, decodeCtx)
		if err != nil {
			return nil, err
		}
	}

	if packet.Header == nil {
		return nil, fmt.Errorf("packet header is nil for message type %T", packet.Message)
	}

	// Single-packet payloads of MaxPacketPayload or more must split across
	// consecutive sequence IDs (with a trailing 0-byte packet on exact
	// multiples of MaxPacketPayload).
	if !isCompositeMessage(packet.Message) && len(data) >= mysqlUtils.MaxPacketPayload {
		var seq byte
		if packet.Header.Header != nil {
			seq = packet.Header.Header.SequenceID
		}
		var out bytes.Buffer
		if _, _, err := mysqlUtils.WriteFramedPayload(&out, data, seq); err != nil {
			return nil, err
		}
		res := out.Bytes()
		logEncodedPacket(logger, packet.Header.Type, int64(len(res)), nil)
		return res, nil
	}

	// Encode the header for the packet. data may be a result set's cached
	// payload, shared by every serve of that answer: it is only read here,
	// into a new slice that holds the header and then the payload.
	// The slice is sized for the header and the payload only when the
	// payload is at most maxEncodedAnswer, so 4+len(data) cannot overflow
	// even where int is 32 bits. The guard compares len(data) itself, the
	// bound static analysis accepts for the size. A larger payload gets a
	// 4-byte header that append grows. The bytes are the same either way,
	// and no answer is refused.
	var header []byte
	if len(data) <= maxEncodedAnswer {
		header = make([]byte, 4, 4+len(data))
	} else {
		header = make([]byte, 4)
	}
	// IMPORTANT:
	// For composite (multi-packet) messages, `data` contains multiple packets where
	// only the FIRST sub-packet lacks its 4-byte header. The recorded header's
	// PayloadLength corresponds to that first payload only (e.g., column-count = 1).
	// For single-packet messages, we can safely use len(data).
	payloadLen := len(data)
	if isCompositeMessage(packet.Message) && packet.Header.Header != nil {
		payloadLen = int(packet.Header.Header.PayloadLength)
	}
	// A result set's column count packet is as long as it is encoded for
	// this connection: under MariaDB's metadata cache it carries one more
	// byte than on a connection without it, whatever the recording's was.
	if firstLen >= 0 {
		payloadLen = firstLen
	}
	binary.LittleEndian.PutUint32(header, uint32(payloadLen))
	if packet.Header.Header != nil {
		header[3] = packet.Header.Header.SequenceID
	}
	data = append(header, data...)

	logEncodedPacket(logger, packet.Header.Type, int64(len(data)), nil)

	return data, nil
}

// shiftTrailingPacketSeqs adds seqDelta (mod 256) to the SequenceID byte of
// each MySQL packet framed in trailing (e.g. StmtPrepareOkPacket param/column
// definitions and trailing EOFs when the request spanned multiple 16 MiB chunks).
func shiftTrailingPacketSeqs(trailing []byte, seqDelta byte) {
	pos := 0
	for pos+4 <= len(trailing) {
		pLen := int(mysqlUtils.GetPayloadLength(trailing[pos : pos+3]))
		trailing[pos+3] += seqDelta
		pos += 4 + pLen
	}
}

// isCompositeMessage tells whether the encoded `data` contains multiple packets,
// where only the first packet should use the header we write here.
func isCompositeMessage(msg interface{}) bool {
	switch msg.(type) {
	case *mysql.TextResultSet,
		*mysql.BinaryProtocolResultSet,
		*mysql.StmtPrepareOkPacket:
		return true
	default:
		return false
	}
}
