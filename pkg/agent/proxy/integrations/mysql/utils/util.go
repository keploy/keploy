// Package utils provides utility functions for MySQL packets
package utils

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// ReadFirstBuffer reads the first buffer from either clientConn or destConn
func ReadFirstBuffer(ctx context.Context, logger *zap.Logger, clientConn, destConn net.Conn) ([]byte, string, error) {
	// Attempt to read from destConn first
	buf, err := util.ReadBytes(ctx, logger, destConn)
	// If there is data from destConn, return it
	if err == nil {
		return buf, "destination", nil
	}
	// If the error is a timeout, try to read from clientConn
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		buf, err = util.ReadBytes(ctx, logger, clientConn)
		// If there is data from clientConn, return it
		if err == nil {
			return buf, "client", nil
		}
		// Return any error from reading clientConn
		return nil, "", err
	}
	// Return any other error from reading destConn
	return nil, "", err
}

// ReadPacketStream reads packets from the connection and sends them to the bufferChannel
func ReadPacketStream(ctx context.Context, logger *zap.Logger, conn net.Conn, bufferChannel chan []byte, errChannel chan error) {
	for {
		select {
		case <-ctx.Done():
			// errChannel <- ctx.Err()
			return
		default:
			if conn == nil {
				logger.Debug("the conn is nil")
			}
			buffer, err := ReadPacketBuffer(ctx, logger, conn)
			if err != nil {
				if ctx.Err() != nil { // to avoid sending buffer to closed channel if the context is cancelled
					return
				}
				if err != io.EOF {
					utils.LogError(logger, err, "failed to read mysql packet buffer")
				}
				errChannel <- err
				return
			}
			if ctx.Err() != nil { // to avoid sending buffer to closed channel if the context is cancelled
				return
			}
			bufferChannel <- buffer
		}
	}
}

// ReadPacketBuffer reads a MySQL packet (header and payload) from the
// connection into one buffer, grown only as the payload arrives: the header's
// 3-byte length (at most the protocol's 16 MiB - 1) is not allocated up front,
// so a misframed header costs what was read, not what it declares.
func ReadPacketBuffer(ctx context.Context, logger *zap.Logger, conn net.Conn) ([]byte, error) {
	header, err := util.ReadRequiredBytes(ctx, logger, conn, 4)
	if err != nil {
		return nil, err
	}

	payloadLength := GetPayloadLength(header[:3])
	if payloadLength == 0 {
		return header, nil
	}
	packet, err := util.AppendRequiredBytes(ctx, logger, conn, header, int(payloadLength))
	if err != nil {
		if err == io.EOF {
			return nil, err
		}
		return packet[:4], err // the header, as before: a partial payload is not a packet
	}
	return packet, nil
}

// MaxPacketPayload is the largest payload one packet carries (16 MiB - 1). A
// payload of exactly this length continues in the next packet.
const MaxPacketPayload = 1<<24 - 1

// ReadPacketBufferChecked reads one MySQL packet as the protocol frames it: a
// payload of MaxPacketPayload bytes continues in the next packet, and so on to
// one that is shorter, each with the next sequence id. It hands every header
// to check before it reads that header's payload, and returns check's error,
// with nothing read past that header, when check refuses one: a reader that
// knows which sequence id comes next refuses a misframed header before
// waiting for the megabytes a header read out of row data can claim. The
// packet is returned under its first header, with every payload joined.
func ReadPacketBufferChecked(ctx context.Context, logger *zap.Logger, conn net.Conn, check func(header []byte) error) ([]byte, error) {
	var packet []byte
	for {
		header, err := util.ReadRequiredBytes(ctx, logger, conn, 4)
		if err != nil {
			return nil, err
		}
		if check != nil {
			if err := check(header); err != nil {
				return nil, err
			}
		}
		payloadLength := GetPayloadLength(header[:3])
		if packet == nil {
			packet = header
		}
		if payloadLength > 0 {
			packet, err = util.AppendRequiredBytes(ctx, logger, conn, packet, int(payloadLength))
			if err != nil {
				if err == io.EOF {
					return nil, err
				}
				return packet[:4], err // the first header: a partial payload is not a packet
			}
		}
		if payloadLength < MaxPacketPayload {
			return packet, nil
		}
	}
}

// ReadCommandPacket reads a complete client command from conn, reassembling
// any multi-packet command whose packets reach MaxPacketPayload (16 MiB - 1)
// bytes and verifying that packet 0 carries sequence ID 0 and every
// continuation packet increments sequence ID by 1.
//
// When idleTimeout > 0, the read deadline is armed only while waiting for the
// initial 4-byte packet header and cleared immediately once that header arrives
// so a multi-packet (>= 16 MiB) command over a slow or TLS socket never times
// out mid-transfer. Returns the joined packet (first 4-byte header + full
// payload) and nextRespSeq, the sequence ID the server's first response packet
// must carry (lastClientSeq + 1).
func ReadCommandPacket(ctx context.Context, logger *zap.Logger, conn net.Conn, idleTimeout time.Duration) ([]byte, byte, error) {
	if idleTimeout > 0 {
		if err := conn.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
			return nil, 0, err
		}
	}
	var expectedSeq byte
	var packet []byte
	for {
		header, err := util.ReadRequiredBytes(ctx, logger, conn, 4)
		if err != nil {
			return nil, 0, err
		}
		if header[3] != expectedSeq {
			return nil, 0, fmt.Errorf("mysql command packet out of sequence: got seq %d, expected %d", header[3], expectedSeq)
		}
		expectedSeq++
		payloadLength := GetPayloadLength(header[:3])
		if packet == nil {
			if idleTimeout > 0 && payloadLength >= 64<<10 {
				if derr := conn.SetReadDeadline(time.Time{}); derr != nil {
					return nil, 0, derr
				}
			}
			packet = header
		}
		if payloadLength > 0 {
			packet, err = util.AppendRequiredBytes(ctx, logger, conn, packet, int(payloadLength))
			if err != nil {
				return nil, 0, err
			}
		}
		if payloadLength < MaxPacketPayload {
			return packet, expectedSeq, nil
		}
	}
}

// PacketChunkWriter streams one logical MySQL packet payload of known totalLen
// onto w, splitting payloads >= MaxPacketPayload (16 MiB - 1) into consecutive
// MySQL wire packets with incrementing sequence IDs and emitting the mandatory
// trailing 0-byte packet when totalLen is a non-zero exact multiple of
// MaxPacketPayload. Zero intermediate whole-packet buffers are allocated.
type PacketChunkWriter struct {
	w            io.Writer
	bw           io.ByteWriter
	rem          int64
	inChunk      int
	lastChunkLen int
	seq          byte
	wroteAny     bool
	written      int64
	hdr          [4]byte
	one          [1]byte
}

// NewPacketChunkWriter returns a PacketChunkWriter for a logical MySQL packet
// whose payload is exactly totalLen bytes, starting at sequence ID seq.
func NewPacketChunkWriter(w io.Writer, totalLen int64, seq byte) *PacketChunkWriter {
	bw, _ := w.(io.ByteWriter)
	return &PacketChunkWriter{
		w:   w,
		bw:  bw,
		rem: totalLen,
		seq: seq,
	}
}

func (p *PacketChunkWriter) writeHeader(chunkLen int) error {
	if p.bw != nil {
		if err := p.bw.WriteByte(byte(chunkLen)); err != nil {
			return err
		}
		if err := p.bw.WriteByte(byte(chunkLen >> 8)); err != nil {
			p.written++
			return err
		}
		if err := p.bw.WriteByte(byte(chunkLen >> 16)); err != nil {
			p.written += 2
			return err
		}
		if err := p.bw.WriteByte(p.seq); err != nil {
			p.written += 3
			return err
		}
		p.written += 4
		p.seq++
		p.inChunk = chunkLen
		p.lastChunkLen = chunkLen
		p.wroteAny = true
		return nil
	}
	p.hdr[0] = byte(chunkLen)
	p.hdr[1] = byte(chunkLen >> 8)
	p.hdr[2] = byte(chunkLen >> 16)
	p.hdr[3] = p.seq
	n, err := p.w.Write(p.hdr[:])
	p.written += int64(n)
	if err != nil {
		return err
	}
	p.seq++
	p.inChunk = chunkLen
	p.lastChunkLen = chunkLen
	p.wroteAny = true
	return nil
}

// Write streams b across as many MaxPacketPayload wire packets as needed.
func (p *PacketChunkWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > p.rem {
		return 0, fmt.Errorf("mysql packet payload overflow: writing %d bytes with %d remaining", len(b), p.rem)
	}
	totalWritten := 0
	for len(b) > 0 {
		if p.inChunk == 0 {
			chunk := int(min(p.rem, int64(MaxPacketPayload)))
			if err := p.writeHeader(chunk); err != nil {
				return totalWritten, err
			}
		}
		take := min(len(b), p.inChunk)
		n, err := p.w.Write(b[:take])
		p.written += int64(n)
		totalWritten += n
		p.inChunk -= n
		p.rem -= int64(n)
		b = b[n:]
		if err != nil {
			return totalWritten, err
		}
	}
	return totalWritten, nil
}

// WriteString streams s without allocating a []byte copy of s.
func (p *PacketChunkWriter) WriteString(s string) (int, error) {
	if int64(len(s)) > p.rem {
		return 0, fmt.Errorf("mysql packet payload overflow: writing %d bytes with %d remaining", len(s), p.rem)
	}
	totalWritten := 0
	for len(s) > 0 {
		if p.inChunk == 0 {
			chunk := int(min(p.rem, int64(MaxPacketPayload)))
			if err := p.writeHeader(chunk); err != nil {
				return totalWritten, err
			}
		}
		take := min(len(s), p.inChunk)
		n, err := io.WriteString(p.w, s[:take])
		p.written += int64(n)
		totalWritten += n
		p.inChunk -= n
		p.rem -= int64(n)
		s = s[n:]
		if err != nil {
			return totalWritten, err
		}
	}
	return totalWritten, nil
}

// WriteByte writes one payload byte without heap allocation.
func (p *PacketChunkWriter) WriteByte(c byte) error {
	p.one[0] = c
	_, err := p.Write(p.one[:])
	return err
}

// Finish verifies that all expected payload bytes were written and emits a
// 0-byte packet when totalLen was 0 or ended on an exact MaxPacketPayload
// boundary. Returns the next sequence ID and total wire bytes written.
func (p *PacketChunkWriter) Finish() (byte, int64, error) {
	if p.rem != 0 {
		return p.seq, p.written, fmt.Errorf("mysql packet framing mismatch: %d payload bytes remaining", p.rem)
	}
	if !p.wroteAny || p.lastChunkLen == MaxPacketPayload {
		if err := p.writeHeader(0); err != nil {
			return p.seq, p.written, err
		}
	}
	return p.seq, p.written, nil
}

// WriteFramedPayload writes payload to w using MySQL multi-packet framing
// starting at seq, returning the next sequence ID and total wire bytes written.
func WriteFramedPayload(w io.Writer, payload []byte, seq byte) (byte, int64, error) {
	pw := NewPacketChunkWriter(w, int64(len(payload)), seq)
	if len(payload) > 0 {
		if _, err := pw.Write(payload); err != nil {
			return pw.seq, pw.written, err
		}
	}
	return pw.Finish()
}

// WriteLengthEncodedIntegerTo writes num as a MySQL length-encoded integer
// directly to w without heap allocation on buffered writers.
func WriteLengthEncodedIntegerTo(w io.Writer, num uint64) error {
	if bw, ok := w.(io.ByteWriter); ok {
		switch {
		case num <= 250:
			return bw.WriteByte(byte(num))
		case num <= 0xFFFF:
			if err := bw.WriteByte(0xFC); err != nil {
				return err
			}
			if err := bw.WriteByte(byte(num)); err != nil {
				return err
			}
			return bw.WriteByte(byte(num >> 8))
		case num <= 0xFFFFFF:
			if err := bw.WriteByte(0xFD); err != nil {
				return err
			}
			if err := bw.WriteByte(byte(num)); err != nil {
				return err
			}
			if err := bw.WriteByte(byte(num >> 8)); err != nil {
				return err
			}
			return bw.WriteByte(byte(num >> 16))
		default:
			if err := bw.WriteByte(0xFE); err != nil {
				return err
			}
			for i := 0; i < 8; i++ {
				if err := bw.WriteByte(byte(num >> (8 * i))); err != nil {
					return err
				}
			}
			return nil
		}
	}
	var buf [9]byte
	switch {
	case num <= 250:
		buf[0] = byte(num)
		_, err := w.Write(buf[:1])
		return err
	case num <= 0xFFFF:
		buf[0] = 0xFC
		binary.LittleEndian.PutUint16(buf[1:3], uint16(num))
		_, err := w.Write(buf[:3])
		return err
	case num <= 0xFFFFFF:
		buf[0] = 0xFD
		buf[1] = byte(num)
		buf[2] = byte(num >> 8)
		buf[3] = byte(num >> 16)
		_, err := w.Write(buf[:4])
		return err
	default:
		buf[0] = 0xFE
		binary.LittleEndian.PutUint64(buf[1:9], num)
		_, err := w.Write(buf[:9])
		return err
	}
}

// WriteLengthEncodedStringTo writes s as a MySQL length-encoded string to w
// without allocating a []byte copy of s.
func WriteLengthEncodedStringTo(w io.Writer, s string) error {
	if err := WriteLengthEncodedIntegerTo(w, uint64(len(s))); err != nil {
		return err
	}
	if len(s) == 0 {
		return nil
	}
	_, err := io.WriteString(w, s)
	return err
}

// BytesToMySQLPacket converts a byte slice to a MySQL packet
func BytesToMySQLPacket(buffer []byte) (mysql.Packet, error) {
	if len(buffer) < 4 {
		return mysql.Packet{}, errors.New("buffer is nil or too short to be a valid MySQL packet")
	}

	tempBuffer := make([]byte, 4)
	copy(tempBuffer, buffer[:3])
	length := binary.LittleEndian.Uint32(tempBuffer)
	sequenceID := buffer[3]

	payload := buffer[4:]

	return mysql.Packet{
		Header: mysql.Header{
			PayloadLength: length,
			SequenceID:    sequenceID,
		},
		Payload: payload,
	}, nil
}

// GetPayloadLength returns the length of the payload from the first 3 bytes of the packet.
func GetPayloadLength(src []byte) (length uint32) {
	length = uint32(src[0]) | uint32(src[1])<<8 | uint32(src[2])<<16
	return length
}

func ReadLengthEncodedInteger(b []byte) (num uint64, isNull bool, n int) {
	if len(b) == 0 {
		return 0, true, 0
	}

	switch b[0] {
	// 251: NULL
	case 0xfb:
		return 0, true, 1

		// 252: value of following 2
	case 0xfc:
		if len(b) < 3 {
			return 0, true, 0
		}
		return uint64(b[1]) | uint64(b[2])<<8, false, 3

		// 253: value of following 3
	case 0xfd:
		if len(b) < 4 {
			return 0, true, 0
		}
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16, false, 4

		// 254: value of following 8
	case 0xfe:
		if len(b) < 9 {
			return 0, true, 0
		}
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16 |
				uint64(b[4])<<24 | uint64(b[5])<<32 | uint64(b[6])<<40 |
				uint64(b[7])<<48 | uint64(b[8])<<56,
			false, 9
	}

	// 0-250: value of first byte
	return uint64(b[0]), false, 1
}

// IsPublicKeyRequest reports whether packet (header included) is a client's
// caching_sha2_password request for the server's public key: one byte, 0x02.
// After a full authentication is asked for without TLS, a client sends it, or,
// holding the server's key already (go-sql-driver's serverPubKey, mysql
// --server-public-key-path, Connector/J's serverRSAPublicKeyFile), its password
// encrypted with that key at once. Anything else there is that password.
func IsPublicKeyRequest(packet []byte) bool {
	return len(packet) == 5 && packet[0] == 1 && packet[1] == 0 && packet[2] == 0 && packet[4] == byte(mysql.RequestPublicKey)
}

func IsEOFPacket(data []byte) bool {
	if len(data) < 5 {
		return false // Packet is too short to be valid
	}

	// First payload byte must be 0xFE (EOF marker).
	if data[4] != 0xFE {
		return false
	}

	// Validate the full 3-byte payload length (little-endian) to avoid
	// false positives on larger packets whose LSB happens to be 5 or 1.
	// Legacy EOF payload is 5 bytes (with CLIENT_PROTOCOL_41) or 1 byte.
	payloadLen := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16

	// Also verify the buffer is long enough to contain the claimed payload.
	if uint32(len(data)-4) < payloadLen {
		return false
	}
	return payloadLen == 5 || payloadLen == 1
}

func IsERRPacket(data []byte) bool {
	return len(data) > 9 && data[4] == mysql.ERR
}

func IsOKPacket(data []byte) bool {
	return len(data) > 7 && data[4] == mysql.OK
}

// maxOKReplacingEOFPayload is the maximum reasonable payload size for an
// OK-replacing-EOF terminator packet. An OK terminator for a SELECT carries
// header (1) + affected_rows (1) + last_insert_id (1) + status_flags (2) +
// warnings (2) + optional session state info. Even with large session state,
// this should never exceed 1024 bytes. Text row packets using 0xFE
// length-encoded integers encode values >= 16 MB, so their total payload
// will always exceed this bound — eliminating false positives.
const maxOKReplacingEOFPayload = 1024

// IsOKReplacingEOF detects the OK packet that replaces EOF when
// CLIENT_DEPRECATE_EOF is negotiated. This packet uses the 0xFE header
// byte (same as legacy EOF) but carries OK-packet structure. We validate
// strictly: header 0xFE, consistent payload length, both affected_rows and
// last_insert_id zero (always true for SELECT terminators), and a
// reasonable payload size upper bound to avoid false positives with text
// row packets whose first column uses the 0xFE length-encoded integer
// form (which encodes values >= 16 MB).
// See: https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_basic_ok_packet.html
func IsOKReplacingEOF(data []byte) bool {
	if len(data) < 11 {
		return false
	}

	// Payload length is stored in the first 3 bytes (little-endian).
	payloadLen := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16
	if payloadLen != uint32(len(data)-4) {
		return false
	}

	// The payload starts at data[4]. Header byte must be 0xFE.
	if data[4] != 0xFE {
		return false
	}

	// For a result-set terminator the OK packet carries zero affected rows
	// and zero last-insert-id, both encoded as single-byte lenenc ints.
	if data[5] != 0x00 || data[6] != 0x00 {
		return false
	}

	// Payload must be at least 7 bytes (header + 2 zeroes + status_flags +
	// warnings) and at most maxOKReplacingEOFPayload. The upper bound rules
	// out text rows with 0xFE lenenc integers, which encode values >= 16 MB
	// and thus produce payloads far exceeding this limit.
	return payloadLen >= 7 && payloadLen <= maxOKReplacingEOFPayload
}

// IsResultSetTerminator checks if a packet terminates a result set row
// stream. When deprecateEOF is false, only legacy EOF packets terminate.
// When deprecateEOF is true, the 0xFE-based OK-replacing-EOF also
// terminates. Because row packets can begin with 0xFE (length-encoded
// integer 8-byte form), OK-replacing-EOF is identified by its packet
// structure (header + zero affected_rows + zero last_insert_id).
func IsResultSetTerminator(data []byte, deprecateEOF bool) bool {
	if IsEOFPacket(data) {
		return true
	}
	if deprecateEOF && IsOKReplacingEOF(data) {
		return true
	}
	return false
}

// TerminatorStatus returns the 16-bit server status flags from a result set's
// recorded terminator packet (4-byte header + payload): either a protocol-4.1
// EOF (0xfe, 5-byte payload: 2B warnings, 2B status) or an OK-replacing-EOF
// under CLIENT_DEPRECATE_EOF (0xfe, 0x00, 0x00, 2B status, 2B warnings, ...).
// Both place status flags at data[7:9] little-endian. Returns (0, false) for
// any other packet (including pre-4.1 EOF without status flags).
func TerminatorStatus(data []byte) (uint16, bool) {
	eof41 := IsEOFPacket(data) && len(data) >= 9 && (uint32(data[0])|uint32(data[1])<<8|uint32(data[2])<<16) == 5
	if !eof41 && !IsOKReplacingEOF(data) {
		return 0, false
	}
	return binary.LittleEndian.Uint16(data[7:9]), true
}

func IsGenericResponse(data []byte) (string, bool) {
	if IsOKPacket(data) {
		return "OK", true
	}
	if IsERRPacket(data) {
		return "ERR", true
	}
	if IsEOFPacket(data) {
		return "EOF", true
	}
	return "", false
}

func ReadUint24(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}

// ReadLengthEncodedString reads a length-encoded string. Input that ends
// before the string does is io.ErrUnexpectedEOF, never io.EOF: the record
// loops read a bare io.EOF as the connection closing cleanly, so a malformed
// packet would end the recording as if nothing were wrong.
func ReadLengthEncodedString(b []byte) ([]byte, bool, int, error) {
	num, isNull, n := ReadLengthEncodedInteger(b)
	if n == 0 {
		// No length to read: an empty buffer, or a 0xfc/0xfd/0xfe prefix cut
		// short. Not a NULL (0xfb) or an empty string (0x00): both take a byte.
		return nil, false, 0, io.ErrUnexpectedEOF
	}
	if num < 1 {
		return b[n:n], isNull, n, nil
	}
	if num > uint64(len(b)-n) {
		// Checked before the int conversion: a misframed 8-byte length
		// overflows int and would slice with a negative bound.
		return nil, false, n, io.ErrUnexpectedEOF
	}
	end := n + int(num)
	return b[n:end:end], false, end, nil
}

// ReadNullTerminatedString reads a null-terminated string from a byte slice.
// A string with no terminator is io.ErrUnexpectedEOF, for the reason given at
// ReadLengthEncodedString.
func ReadNullTerminatedString(b []byte) ([]byte, int, error) {
	i := bytes.IndexByte(b, 0x00)
	if i == -1 {
		return nil, 0, io.ErrUnexpectedEOF
	}
	return b[:i], i + 1, nil
}

func WriteStream(ctx context.Context, logger *zap.Logger, conn net.Conn, buff [][]byte) error {
	for _, b := range buff {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, err := conn.Write(b)
		if err != nil {
			utils.LogError(logger, err, "failed to write to connection")
			return err
		}
	}
	return nil
}

func WriteLengthEncodedString(buf *bytes.Buffer, s string) error {
	length := len(s)
	if err := WriteLengthEncodedInteger(buf, uint64(length)); err != nil {
		return err
	}
	if _, err := buf.WriteString(s); err != nil {
		return err
	}
	return nil
}

// LengthEncodedIntegerSize is the number of bytes WriteLengthEncodedInteger
// writes for num.
func LengthEncodedIntegerSize(num uint64) int {
	switch {
	case num <= 250:
		return 1
	case num <= 0xFFFF:
		return 3
	case num <= 0xFFFFFF:
		return 4
	default:
		return 9
	}
}

func WriteLengthEncodedInteger(buf *bytes.Buffer, num uint64) error {
	switch {
	case num <= 250:
		if err := buf.WriteByte(byte(num)); err != nil {
			return err
		}
	case num <= 0xFFFF:
		if err := buf.WriteByte(0xFC); err != nil {
			return err
		}
		if err := binary.Write(buf, binary.LittleEndian, uint16(num)); err != nil {
			return err
		}
	case num <= 0xFFFFFF:
		if err := buf.WriteByte(0xFD); err != nil {
			return err
		}
		num24 := []byte{byte(num), byte(num >> 8), byte(num >> 16)}
		if _, err := buf.Write(num24); err != nil {
			return err
		}
	default:
		if err := buf.WriteByte(0xFE); err != nil {
			return err
		}
		if err := binary.Write(buf, binary.LittleEndian, num); err != nil {
			return err
		}
	}
	return nil
}

func WriteUint24(buf *bytes.Buffer, value uint32) error {
	if value > 0xFFFFFF {
		return errors.New("value exceeds 24 bits")
	}
	buf.WriteByte(byte(value))
	buf.WriteByte(byte(value >> 8))
	buf.WriteByte(byte(value >> 16))
	return nil
}

// Use constants so encoder can key off them.
const (
	ZeroDateString     = "0000-00-00"
	ZeroDateTimeString = "0000-00-00 00:00:00"
	ZeroTimeString     = "00:00:00" // conventional textual form
)

func ParseBinaryDate(b []byte) (interface{}, int, error) {
	if len(b) == 0 {
		return nil, 0, nil
	}
	length := b[0]
	if length == 0 {
		// Non-NULL zero DATE (length byte present, payload length=0)
		return ZeroDateString, 1, nil
	}
	// MYSQL_TYPE_DATE shares the DATETIME binary encoding, so its valid
	// payload lengths are 0, 4, 7 and 11 - not just 4.
	//
	// A server-sent binary resultset row only ever carries 0 or 4
	// (Protocol_binary::store_date), which is what makes "4" look sufficient.
	// But this function also decodes bytes written by the CLIENT: it is called
	// from preparedstmt/stmtExecutePacket.go for COM_STMT_EXECUTE parameters
	// and from queryPacket.go for query attributes, and several mainstream
	// drivers bind a DATE parameter using the 7-byte form:
	//
	//	MariaDB Connector/J 2.x  DateParameter.writeBinary          -> 7
	//	MariaDB Connector/J 3.x  LocalDateCodec.encodeBinary        -> 7
	//	                         (DateCodec, for java.sql.Date, writes 4)
	//	MySQL Connector/J 5.1.x  storeDateTime413AndNewer (setDate) -> 7
	//	MySQL Connector/J 8.0.x  storeDate, up to and incl. 8.0.22  -> 7
	//	MySQL Connector/J 8.0.29+ StringValueEncoder.encodeAsBinary
	//	                         (setObject(String, MysqlType.DATE)
	//	                          -> writeDateTime)                 -> 7, or 11
	//	                                              with microseconds
	//
	// The server accepts all of them: sql/sql_prepare.cc's MYSQL_TYPE_DATE
	// case takes any len >= 4 and ignores the trailing bytes. Only the date
	// part is read regardless of length, exactly as the server does, and
	// returning int(length)+1 keeps the caller's offset aligned across the
	// bytes that were skipped.
	//
	// Any other length is not trusted: the caller advances its offset by it,
	// so a garbage length byte would misalign (or run past) every later
	// column instead of failing here.
	if length != 4 && length != 7 && length != 11 {
		return nil, 0, fmt.Errorf("invalid DATE length %d (expected 0|4|7|11) - likely misaligned buffer", length)
	}
	if len(b) < 1+int(length) {
		return nil, 0, fmt.Errorf("unexpected end of buffer while reading DATE value, len(b)=%d, expected at least %d", len(b), 1+int(length))
	}
	year := binary.LittleEndian.Uint16(b[1:3])
	month := b[3]
	day := b[4]
	// Three accepted lengths widen the window for a garbage length byte to be
	// trusted, so the fields are checked too (ParseBinaryDateTime guards the
	// same way via validYMDHMS): 07ffff636363... would otherwise decode to
	// "65535-99-99" and land in the mock. Only the upper bounds are checked:
	// a zero year, month or day is a value MySQL stores and sends when
	// NO_ZERO_IN_DATE is off ('2024-01-00', a birthdate with an unknown day;
	// the MySQL 5.6 default, MariaDB's default, any sql_mode=''), and the zero
	// date itself comes with a non-zero length from some drivers.
	if year > 9999 || month > 12 || day > 31 {
		return nil, 0, fmt.Errorf("invalid DATE %04d-%02d-%02d (misaligned?)", year, month, day)
	}
	return fmt.Sprintf("%04d-%02d-%02d", year, month, day), int(length) + 1, nil
}

func ParseBinaryDateTime(b []byte) (interface{}, int, error) {
	if len(b) == 0 {
		return nil, 0, nil
	}
	l := int(b[0])
	if l == 0 {
		// Non-NULL zero DATETIME/TIMESTAMP
		return ZeroDateTimeString, 1, nil
	}
	// DATETIME valid lengths in MySQL binary row: 4, 7, 11
	if l != 4 && l != 7 && l != 11 {
		return nil, 0, fmt.Errorf("invalid DATETIME length %d (expected 0|4|7|11) - likely misaligned buffer", l)
	}
	if len(b) < 1+l {
		return nil, 0, fmt.Errorf("unexpected end of buffer while reading DATETIME value , len(b)=%d, expected at least %d", len(b), 1+l)
	}

	p := b[1:] // start of payload after length
	year := int(binary.LittleEndian.Uint16(p[0:2]))
	month := int(p[2])
	day := int(p[3])

	switch l {
	case 4:
		// YYYY-MM-DD. The same guard as the longer forms (validYMDHMS):
		// 04ffffff63 would otherwise decode to "65535-99-99".
		if !validYMDHMS(int(year), int(month), int(day), 0, 0, 0) {
			return nil, 0, fmt.Errorf("invalid DATETIME %04d-%02d-%02d (misaligned?)", year, month, day)
		}
		return fmt.Sprintf("%04d-%02d-%02d", year, month, day), 1 + l, nil
	case 7:
		hour := int(p[4])
		minute := int(p[5])
		second := int(p[6])
		// Basic sanity guard helps catch misalignment early
		if !validYMDHMS(year, month, day, hour, minute, second) {
			return nil, 0, fmt.Errorf("invalid DATETIME %04d-%02d-%02d %02d:%02d:%02d (misaligned?)",
				year, month, day, hour, minute, second)
		}
		return fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d",
			year, month, day, hour, minute, second), 1 + l, nil
	case 11:
		hour := int(p[4])
		minute := int(p[5])
		second := int(p[6])
		us := binary.LittleEndian.Uint32(p[7:11])
		if !validYMDHMS(year, month, day, hour, minute, second) {
			return nil, 0, fmt.Errorf("invalid DATETIME %04d-%02d-%02d %02d:%02d:%02d.%06d (misaligned?)",
				year, month, day, hour, minute, second, us)
		}
		return fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d.%06d",
			year, month, day, hour, minute, second, us), 1 + l, nil
	}
	panic(fmt.Sprintf("unreachable code reached in ParseBinaryDateTime: unexpected length l=%d", l))
}

// validYMDHMS guards a decoded DATETIME/TIMESTAMP against a misaligned or
// garbage length byte. A zero year, month or day is valid: MySQL stores and
// sends them when NO_ZERO_IN_DATE / NO_ZERO_DATE are off ('0000-00-00
// 00:00:00', '2024-01-00 10:00:00'), so only the upper bounds are checked.
func validYMDHMS(y, m, d, hh, mm, ss int) bool {
	return y >= 0 && y <= 9999 &&
		m >= 0 && m <= 12 &&
		d >= 0 && d <= 31 &&
		hh >= 0 && hh <= 23 &&
		mm >= 0 && mm <= 59 &&
		ss >= 0 && ss <= 59
}

func ParseBinaryTime(b []byte) (interface{}, int, error) {
	if len(b) == 0 {
		return nil, 0, nil
	}
	length := b[0]
	if length == 0 {
		// Non-NULL zero TIME
		return ZeroTimeString, 1, nil
	}
	// TIME's valid payload lengths are 8 (no microseconds) and 12 (with
	// them). Anything else is not trusted as the bytes-consumed count the
	// caller advances its offset by, and a payload shorter than its length
	// is an error, not an index past the end of b.
	if length != 8 && length != 12 {
		return nil, 0, fmt.Errorf("invalid TIME length %d (expected 0|8|12) - likely misaligned buffer", length)
	}
	if len(b) < 1+int(length) {
		return nil, 0, fmt.Errorf("unexpected end of buffer while reading TIME value, len(b)=%d, expected at least %d", len(b), 1+int(length))
	}
	isNegative := b[1] == 1
	days := binary.LittleEndian.Uint32(b[2:6])
	hours := b[6]
	minutes := b[7]
	seconds := b[8]
	var microseconds uint32
	if length > 8 {
		microseconds = binary.LittleEndian.Uint32(b[9:13])
	}
	timeString := fmt.Sprintf("%d %02d:%02d:%02d.%06d", days, hours, minutes, seconds, microseconds)
	if isNegative {
		timeString = "-" + timeString
	}
	return timeString, int(length) + 1, nil
}
