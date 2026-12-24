package query

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

type RowType int

// Constants for RowType
const (
	Binary RowType = iota
	Text
)

func DecodeResultSetMetadata(ctx context.Context, logger *zap.Logger, data []byte, rowType RowType, framing mysql.MetadataFraming) (interface{}, error) {

	// Decode the column count (No need to get the header as well as it is already decoded by the caller function)
	colCount, err := rowscols.DecodeColumnCount(ctx, logger, data, framing)
	if err != nil {
		return nil, fmt.Errorf("failed to decode column count packet: %w", err)
	}

	switch rowType {
	case Binary:
		return &mysql.BinaryProtocolResultSet{
			ColumnCount: colCount,
		}, nil
	case Text:
		return &mysql.TextResultSet{
			ColumnCount: colCount,
		}, nil
	}
	return nil, nil
}

// ColumnCountPayloadLen is the length of the payload Encode*ResultSet writes
// for a result set's column count packet, the first of its packets, which it
// writes without a header: the length-encoded count, then the
// metadata-follows byte under framing.MetadataFollows.
func ColumnCountPayloadLen(count uint64, framing mysql.MetadataFraming) int {
	n := utils.LengthEncodedIntegerSize(count)
	if framing.MetadataFollows() {
		n++
	}
	return n
}

// writeShiftedPacket writes a raw MySQL packet (4-byte header + payload) to w,
// adding seqDelta (mod 256) to its SequenceID byte without mutating pkt.
func writeShiftedPacket(w io.Writer, pkt []byte, seqDelta byte) (int64, error) {
	if seqDelta == 0 || len(pkt) < 4 {
		n, err := w.Write(pkt)
		return int64(n), err
	}
	var hdr [4]byte
	copy(hdr[:], pkt[:4])
	hdr[3] += seqDelta
	n1, err := w.Write(hdr[:])
	if err != nil {
		return int64(n1), err
	}
	if len(pkt) == 4 {
		return int64(n1), nil
	}
	n2, err := w.Write(pkt[4:])
	return int64(n1 + n2), err
}

// writeTextResultSetBody streams a TextResultSet's wire bytes (without the
// initial 4-byte column-count header) directly to w, row by row, adding
// seqDelta (mod 256) to every packet's sequence ID without mutating resultSet.
func writeTextResultSetBody(ctx context.Context, logger *zap.Logger, w io.Writer, resultSet *mysql.TextResultSet, seqDelta byte, framing mysql.MetadataFraming) (int64, error) {
	var written int64

	// Encode the column count
	if err := utils.WriteLengthEncodedIntegerTo(w, resultSet.ColumnCount); err != nil {
		return written, fmt.Errorf("failed to write column count for text resultset: %w", err)
	}
	written += int64(utils.LengthEncodedIntegerSize(resultSet.ColumnCount))

	// The metadata-follows byte: the definitions always follow here.
	if framing.MetadataFollows() {
		n, err := w.Write([]byte{1})
		written += int64(n)
		if err != nil {
			return written, fmt.Errorf("failed to write metadata-follows byte for text resultset: %w", err)
		}
	}

	// Stream column definition packets
	for _, column := range resultSet.Columns {
		_, n, err := rowscols.WriteColumnWithSeq(ctx, logger, w, column, column.Header.SequenceID+seqDelta, framing)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to encode column for text resultset: %w", err)
		}
	}

	// Write the EOF packet after columns if present
	if len(resultSet.EOFAfterColumns) != 0 {
		n, err := writeShiftedPacket(w, resultSet.EOFAfterColumns, seqDelta)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to write EOF packet after columns for text resultset: %w", err)
		}
	}

	// Stream each row data packet one by one
	for _, row := range resultSet.Rows {
		_, n, err := rowscols.WriteTextRowWithSeq(ctx, logger, w, row, resultSet.Columns, row.Header.SequenceID+seqDelta)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to encode row for text resultset: %w", err)
		}
	}

	// Write the final response (EOF or OK-replacing-EOF) if present
	if resultSet.FinalResponse != nil && (utils.IsEOFPacket(resultSet.FinalResponse.Data) || utils.IsOKReplacingEOF(resultSet.FinalResponse.Data)) {
		n, err := writeShiftedPacket(w, resultSet.FinalResponse.Data, seqDelta)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to write final response packet: %w", err)
		}
	}

	return written, nil
}

// WriteTextResultSet streams a complete TextResultSet (including its initial
// 4-byte column-count packet header) directly to w, row by row.
func WriteTextResultSet(ctx context.Context, logger *zap.Logger, w io.Writer, resultSet *mysql.TextResultSet, firstSeq byte, framing mysql.MetadataFraming) (int64, error) {
	return WriteTextResultSetWithSeqDelta(ctx, logger, w, resultSet, firstSeq, 0, framing)
}

// WriteTextResultSetWithSeqDelta streams a complete TextResultSet starting at
// firstSeq and shifting every subsequent packet's sequence ID by seqDelta.
func WriteTextResultSetWithSeqDelta(ctx context.Context, logger *zap.Logger, w io.Writer, resultSet *mysql.TextResultSet, firstSeq, seqDelta byte, framing mysql.MetadataFraming) (int64, error) {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(ColumnCountPayloadLen(resultSet.ColumnCount, framing)))
	hdr[3] = firstSeq
	n, err := w.Write(hdr[:])
	if err != nil {
		return int64(n), err
	}
	bodyN, err := writeTextResultSetBody(ctx, logger, w, resultSet, seqDelta, framing)
	return int64(n) + bodyN, err
}

// EncodeTextResultSet encodes resultSet framed as the connection it is sent on
// negotiated (see mysql.MetadataFraming).
func EncodeTextResultSet(ctx context.Context, logger *zap.Logger, resultSet *mysql.TextResultSet, framing mysql.MetadataFraming) ([]byte, error) {
	return EncodeTextResultSetSized(ctx, logger, resultSet, framing, 0)
}

// EncodeTextResultSetSized is EncodeTextResultSet into a buffer of sizeHint
// bytes to start with (the encoded size, when the caller knows it from an
// earlier serve), so a large answer is encoded into one buffer of its size
// instead of growing one again and again.
func EncodeTextResultSetSized(ctx context.Context, logger *zap.Logger, resultSet *mysql.TextResultSet, framing mysql.MetadataFraming, sizeHint int) ([]byte, error) {
	// With a size, one allocation of exactly sizeHint bytes (bytes.Buffer.Grow
	// may allocate twice that in builds without its append optimization, such
	// as -race). Without one, the zero Buffer, which starts at 64 bytes.
	buf := new(bytes.Buffer)
	if sizeHint > 0 {
		buf = bytes.NewBuffer(make([]byte, 0, sizeHint))
	}
	if _, err := writeTextResultSetBody(ctx, logger, buf, resultSet, 0, framing); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeBinaryResultSetBody streams a BinaryProtocolResultSet's wire bytes
// (without the initial 4-byte column-count header) directly to w, row by row,
// adding seqDelta (mod 256) to every packet's sequence ID without mutating resultSet.
func writeBinaryResultSetBody(ctx context.Context, logger *zap.Logger, w io.Writer, resultSet *mysql.BinaryProtocolResultSet, seqDelta byte, framing mysql.MetadataFraming) (int64, error) {
	var written int64

	// Encode the column count
	if err := utils.WriteLengthEncodedIntegerTo(w, resultSet.ColumnCount); err != nil {
		return written, fmt.Errorf("failed to write column count: %w", err)
	}
	written += int64(utils.LengthEncodedIntegerSize(resultSet.ColumnCount))

	// The metadata-follows byte: the definitions always follow here.
	if framing.MetadataFollows() {
		n, err := w.Write([]byte{1})
		written += int64(n)
		if err != nil {
			return written, fmt.Errorf("failed to write metadata-follows byte: %w", err)
		}
	}

	// Stream column definition packets
	for _, column := range resultSet.Columns {
		_, n, err := rowscols.WriteColumnWithSeq(ctx, logger, w, column, column.Header.SequenceID+seqDelta, framing)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to encode column: %w", err)
		}
	}

	// Write the EOF packet after columns if present
	if len(resultSet.EOFAfterColumns) != 0 {
		n, err := writeShiftedPacket(w, resultSet.EOFAfterColumns, seqDelta)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to write EOF packet after columns: %w", err)
		}
	}

	// Stream each row data packet one by one
	for _, row := range resultSet.Rows {
		_, n, err := rowscols.WriteBinaryRowWithSeq(ctx, logger, w, row, resultSet.Columns, row.Header.SequenceID+seqDelta)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to encode row: %w", err)
		}
	}

	// Write the final response (EOF or OK-replacing-EOF) if present
	if resultSet.FinalResponse != nil && (utils.IsEOFPacket(resultSet.FinalResponse.Data) || utils.IsOKReplacingEOF(resultSet.FinalResponse.Data)) {
		if logger != nil && logger.Core().Enabled(zap.DebugLevel) {
			logger.Debug("Writing final response packet for BinaryProtocolResultSet",
				zap.Int("final_response_length", len(resultSet.FinalResponse.Data)),
				zap.Bool("is_ok_replacing_eof", utils.IsOKReplacingEOF(resultSet.FinalResponse.Data)))
		}
		n, err := writeShiftedPacket(w, resultSet.FinalResponse.Data, seqDelta)
		written += n
		if err != nil {
			return written, fmt.Errorf("failed to write final response packet: %w", err)
		}
	}

	return written, nil
}

// WriteBinaryResultSet streams a complete BinaryProtocolResultSet (including
// its initial 4-byte column-count packet header) directly to w, row by row.
func WriteBinaryResultSet(ctx context.Context, logger *zap.Logger, w io.Writer, resultSet *mysql.BinaryProtocolResultSet, firstSeq byte, framing mysql.MetadataFraming) (int64, error) {
	return WriteBinaryResultSetWithSeqDelta(ctx, logger, w, resultSet, firstSeq, 0, framing)
}

// WriteBinaryResultSetWithSeqDelta streams a complete BinaryProtocolResultSet
// starting at firstSeq and shifting every subsequent packet's sequence ID by seqDelta.
func WriteBinaryResultSetWithSeqDelta(ctx context.Context, logger *zap.Logger, w io.Writer, resultSet *mysql.BinaryProtocolResultSet, firstSeq, seqDelta byte, framing mysql.MetadataFraming) (int64, error) {
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], uint32(ColumnCountPayloadLen(resultSet.ColumnCount, framing)))
	hdr[3] = firstSeq
	n, err := w.Write(hdr[:])
	if err != nil {
		return int64(n), err
	}
	bodyN, err := writeBinaryResultSetBody(ctx, logger, w, resultSet, seqDelta, framing)
	return int64(n) + bodyN, err
}

// EncodeBinaryResultSet encodes resultSet framed as the connection it is sent on
// negotiated (see mysql.MetadataFraming).
func EncodeBinaryResultSet(ctx context.Context, logger *zap.Logger, resultSet *mysql.BinaryProtocolResultSet, framing mysql.MetadataFraming) ([]byte, error) {
	return EncodeBinaryResultSetSized(ctx, logger, resultSet, framing, 0)
}

// EncodeBinaryResultSetSized is EncodeBinaryResultSet into a buffer of
// sizeHint bytes to start with (see EncodeTextResultSetSized).
func EncodeBinaryResultSetSized(ctx context.Context, logger *zap.Logger, resultSet *mysql.BinaryProtocolResultSet, framing mysql.MetadataFraming, sizeHint int) ([]byte, error) {
	// With a size, one allocation of exactly sizeHint bytes (bytes.Buffer.Grow
	// may allocate twice that in builds without its append optimization, such
	// as -race). Without one, the zero Buffer, which starts at 64 bytes.
	buf := new(bytes.Buffer)
	if sizeHint > 0 {
		buf = bytes.NewBuffer(make([]byte, 0, sizeHint))
	}
	if _, err := writeBinaryResultSetBody(ctx, logger, buf, resultSet, 0, framing); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
