// Package rowscols provides encoding and decoding of MySQL row & column packets.
package rowscols

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/models/mysql"
	kutils "go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

//ref: https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_binary_resultset.html#sect_protocol_binary_resultset_row

func DecodeBinaryRow(_ context.Context, _ *zap.Logger, data []byte, columns []*mysql.ColumnDefinition41) (*mysql.BinaryRow, int, error) {
	// A row cut short (misframed, or a capture hole) is an error, not a
	// panic: a panic kills the recorder for the rest of its connection.
	if len(data) < 5 {
		return nil, 0, fmt.Errorf("binary row packet too short for its header and OK byte: %d bytes", len(data))
	}
	offset := 0
	row := &mysql.BinaryRow{
		Header: mysql.Header{
			PayloadLength: utils.ReadUint24(data[offset : offset+3]),
			SequenceID:    data[offset+3],
		},
	}
	offset += 4

	if data[offset] != 0x00 {
		return nil, offset, errors.New("malformed binary row packet")
	}
	row.OkAfterRow = true
	offset++

	nullBitmapLen := (len(columns) + 7 + 2) / 8
	if len(data) < offset+nullBitmapLen {
		return nil, offset, fmt.Errorf("binary row packet too short for its %d-byte null bitmap: %d bytes after the OK byte", nullBitmapLen, len(data)-offset)
	}
	// A copy: a sub-slice would keep the whole row packet (a large BLOB
	// row's bytes) alive for as long as the decoded row lives, beside the
	// value copied out of it.
	nullBitmap := append([]byte(nil), data[offset:offset+nullBitmapLen]...)
	row.RowNullBuffer = nullBitmap

	offset += nullBitmapLen

	for i, col := range columns {
		if isNull(nullBitmap, i) { // This Null doesn't progress the offset
			row.Values = append(row.Values, mysql.ColumnEntry{
				Type:  mysql.FieldType(col.Type),
				Name:  col.Name,
				Value: nil,
			})
			continue
		}

		// The bitmap says this column has a value, so a byte must remain.
		// ParseBinaryDate/DateTime/Time read an empty slice as "nothing to
		// parse" and return (nil, 0, nil): without this check a row cut off
		// after its bitmap would be recorded with a NULL the server never sent.
		if offset >= len(data) {
			return nil, offset, fmt.Errorf("binary row has %d of its %d values", i, len(columns))
		}

		res, n, err := readBinaryValue(data[offset:], col)
		if err != nil {
			return nil, offset, err
		}

		row.Values = append(row.Values, mysql.ColumnEntry{
			Type:     mysql.FieldType(col.Type),
			Name:     col.Name,
			Value:    res.value,
			Unsigned: res.isUnsigned,
		})
		offset += n
	}
	return row, offset, nil
}

func isNull(nullBitmap []byte, index int) bool {
	bytePos := (index + 2) / 8
	bitPos := (index + 2) % 8
	return nullBitmap[bytePos]&(1<<bitPos) != 0
}

type binaryValueResult struct {
	value      interface{}
	isUnsigned bool
}

func readBinaryValue(data []byte, col *mysql.ColumnDefinition41) (*binaryValueResult, int, error) {
	isUnsigned := col.Flags&mysql.UNSIGNED_FLAG != 0
	res := &binaryValueResult{
		isUnsigned: isUnsigned,
	}

	switch mysql.FieldType(col.Type) {
	case mysql.FieldTypeLong, mysql.FieldTypeInt24: // MEDIUMINT is sent as 4 bytes, like INT
		if len(data) < 4 {
			return nil, 0, errors.New("malformed FieldTypeLong value")
		}
		if isUnsigned {
			res.value = uint32(binary.LittleEndian.Uint32(data[:4]))
			return res, 4, nil
		}
		res.value = int32(binary.LittleEndian.Uint32(data[:4]))
		return res, 4, nil

	case mysql.FieldTypeString,
		mysql.FieldTypeVarString,
		mysql.FieldTypeVarChar,
		mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB,
		mysql.FieldTypeJSON,
		mysql.FieldTypeNewDecimal, // NEWDECIMAL (0xF6 / 246) is sent as a length-encoded string in binary rows
		mysql.FieldTypeDecimal,    // legacy DECIMAL (0) — treat same as NEWDECIMAL
		mysql.FieldTypeEnum, mysql.FieldTypeSet,
		mysql.FieldTypeBit, mysql.FieldTypeGeometry, mysql.FieldTypeVector: // bytes, kept as a string like a BLOB's
		value, _, n, err := utils.ReadLengthEncodedString(data)
		res.value = string(value)
		return res, n, err

	case mysql.FieldTypeTiny:
		if len(data) < 1 {
			return nil, 0, errors.New("malformed FieldTypeTiny value")
		}
		if isUnsigned {
			res.value = uint8(data[0])
			return res, 1, nil
		}
		res.value = int8(data[0])
		return res, 1, nil

	case mysql.FieldTypeShort, mysql.FieldTypeYear:
		if len(data) < 2 {
			return nil, 0, errors.New("malformed FieldTypeShort value")
		}
		if isUnsigned {
			res.value = uint16(binary.LittleEndian.Uint16(data[:2]))
			return res, 2, nil
		}
		res.value = int16(binary.LittleEndian.Uint16(data[:2]))
		return res, 2, nil

	case mysql.FieldTypeLongLong:
		if len(data) < 8 {
			return nil, 0, errors.New("malformed FieldTypeLongLong value")
		}
		if isUnsigned {
			res.value = uint64(binary.LittleEndian.Uint64(data[:8]))
			return res, 8, nil
		}
		res.value = int64(binary.LittleEndian.Uint64(data[:8]))
		return res, 8, nil

	case mysql.FieldTypeFloat:
		if len(data) < 4 {
			return nil, 0, errors.New("malformed FieldTypeFloat value")
		}
		// IEEE-754 reinterpret, NOT a numeric cast. Same defect that
		// stmtExecutePacket.go's FieldTypeDouble param carried: the wire
		// bytes ARE the bit pattern, so float32(uint32(...)) reads 9.99
		// out as 1.09154e+09. Result-set columns are the other half of
		// that bug — the bad value lands in mocks.yaml at RECORD time,
		// so it survives re-recording and cannot be fixed at replay.
		res.value = math.Float32frombits(binary.LittleEndian.Uint32(data[:4]))
		return res, 4, nil

	case mysql.FieldTypeDouble:
		if len(data) < 8 {
			return nil, 0, errors.New("malformed FieldTypeDouble value")
		}
		// As above: 9.99 was being recorded as 4.6218134880894373e+18.
		res.value = math.Float64frombits(binary.LittleEndian.Uint64(data[:8]))
		return res, 8, nil

	case mysql.FieldTypeDate, mysql.FieldTypeNewDate:
		value, n, err := utils.ParseBinaryDate(data)
		res.value = value
		return res, n, err

	case mysql.FieldTypeTimestamp, mysql.FieldTypeDateTime:
		value, n, err := utils.ParseBinaryDateTime(data)
		res.value = value
		return res, n, err

	case mysql.FieldTypeTime:
		value, n, err := utils.ParseBinaryTime(data)
		res.value = value
		return res, n, err

	default:
		return nil, 0, fmt.Errorf("unsupported column type: %v", col.Type)
	}
}

func isZeroDateTimeString(s string) bool {
	s = strings.TrimSpace(s)
	return s == utils.ZeroDateString ||
		s == utils.ZeroDateTimeString ||
		s == utils.ZeroDateTimeString+".000000"
}

func isZeroTimeString(s string) bool {
	s = strings.TrimSpace(s)
	return s == utils.ZeroTimeString ||
		s == utils.ZeroTimeString+".000000" ||
		s == "0 00:00:00" ||
		s == "0 00:00:00.000000" ||
		s == "-00:00:00" ||
		s == "-00:00:00.000000"
}

func isZeroDateString(s string) bool {
	return strings.TrimSpace(s) == utils.ZeroDateString
}

// WriteBinaryRow validates row up-front (before writing any bytes to w) and
// streams it using its recorded SequenceID as one or more MySQL wire packets
// (splitting payloads >= 16 MiB - 1 and emitting a trailing 0-byte packet on
// exact boundaries) without allocating an intermediate row buffer.
func WriteBinaryRow(ctx context.Context, logger *zap.Logger, w io.Writer, row *mysql.BinaryRow, columns []*mysql.ColumnDefinition41) (byte, int64, error) {
	return WriteBinaryRowWithSeq(ctx, logger, w, row, columns, row.Header.SequenceID)
}

// WriteBinaryRowWithSeq streams a BinaryRow packet to w starting at seq,
// splitting payloads >= MaxPacketPayload across sequential packets.
func WriteBinaryRowWithSeq(_ context.Context, logger *zap.Logger, w io.Writer, row *mysql.BinaryRow, columns []*mysql.ColumnDefinition41, seq byte) (byte, int64, error) {
	// The binary protocol null bitmap covers `len(columns)` flags plus a
	// 2-bit reserved prefix, packed into ceil((len+2)/8) bytes. Validate
	// up-front so the per-column isNull() lookup below cannot index past
	// the end of a malformed buffer (the recurrent MySQL Fuzzer panic at
	// binaryProtocolRowPacket.go:74).
	wantBitmapLen := (len(columns) + 7 + 2) / 8
	if len(row.RowNullBuffer) < wantBitmapLen {
		return 0, 0, fmt.Errorf("encode: null bitmap too short: have %d bytes, need %d for %d columns", len(row.RowNullBuffer), wantBitmapLen, len(columns))
	}

	// Pass 1: validate every non-null column and compute exact payload length
	// before emitting any wire bytes so malformed rows fail cleanly before
	// partial writes hit the socket.
	totalLen := int64(1 + len(row.RowNullBuffer))
	var encodedDates map[int][]byte
	for i, col := range columns {
		if isNull(row.RowNullBuffer, i) {
			continue
		}
		if i >= len(row.Values) {
			return 0, 0, fmt.Errorf("encode: missing value for column %q (row has %d values, columns has %d)", col.Name, len(row.Values), len(columns))
		}
		ce := row.Values[i]
		if ce.Value == nil {
			return 0, 0, fmt.Errorf("encode: value for %q is nil but NULL bit not set", columns[i].Name)
		}
		switch ce.Type {
		case mysql.FieldTypeLong, mysql.FieldTypeInt24:
			if _, err := coerceToInt64(ce.Value); err != nil {
				return 0, 0, fmt.Errorf("column %q: %w", col.Name, kutils.WithholdInput(err))
			}
			totalLen += 4
		case mysql.FieldTypeString, mysql.FieldTypeVarString, mysql.FieldTypeVarChar,
			mysql.FieldTypeNewDecimal, mysql.FieldTypeDecimal,
			mysql.FieldTypeJSON, mysql.FieldTypeEnum, mysql.FieldTypeSet:
			s, ok := ce.Value.(string)
			if !ok {
				return 0, 0, fmt.Errorf("string-like field %q not a string", col.Name)
			}
			totalLen += int64(utils.LengthEncodedIntegerSize(uint64(len(s)))) + int64(len(s))
		case mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB,
			mysql.FieldTypeBit, mysql.FieldTypeGeometry, mysql.FieldTypeVector:
			switch v := ce.Value.(type) {
			case []byte:
				totalLen += int64(utils.LengthEncodedIntegerSize(uint64(len(v)))) + int64(len(v))
			case string:
				totalLen += int64(utils.LengthEncodedIntegerSize(uint64(len(v)))) + int64(len(v))
			default:
				return 0, 0, fmt.Errorf("blob-like field %q has unsupported type %T", col.Name, ce.Value)
			}
		case mysql.FieldTypeTiny:
			if _, err := coerceToInt64(ce.Value); err != nil {
				return 0, 0, fmt.Errorf("column %q: %w", col.Name, kutils.WithholdInput(err))
			}
			totalLen++
		case mysql.FieldTypeShort, mysql.FieldTypeYear:
			if _, err := coerceToInt64(ce.Value); err != nil {
				return 0, 0, fmt.Errorf("column %q: %w", col.Name, kutils.WithholdInput(err))
			}
			totalLen += 2
		case mysql.FieldTypeLongLong:
			if _, err := coerceToInt64(ce.Value); err != nil {
				return 0, 0, fmt.Errorf("column %q: %w", col.Name, kutils.WithholdInput(err))
			}
			totalLen += 8
		case mysql.FieldTypeFloat:
			if _, err := coerceToFloat64(ce.Value); err != nil {
				return 0, 0, fmt.Errorf("column %q: %w", col.Name, kutils.WithholdInput(err))
			}
			totalLen += 4
		case mysql.FieldTypeDouble:
			if _, err := coerceToFloat64(ce.Value); err != nil {
				return 0, 0, fmt.Errorf("column %q: %w", col.Name, kutils.WithholdInput(err))
			}
			totalLen += 8
		case mysql.FieldTypeDate, mysql.FieldTypeNewDate, mysql.FieldTypeTimestamp, mysql.FieldTypeDateTime, mysql.FieldTypeTime:
			dt, err := encodeBinaryDateTime(ce.Type, ce.Value)
			if err != nil {
				return 0, 0, err
			}
			if encodedDates == nil {
				encodedDates = make(map[int][]byte)
			}
			encodedDates[i] = dt
			totalLen += int64(len(dt))
		default:
			return 0, 0, fmt.Errorf("unsupported column type: %v", ce.Type)
		}
	}

	// Pass 2: stream row directly into PacketChunkWriter.
	pw := utils.NewPacketChunkWriter(w, totalLen, seq)
	if err := pw.WriteByte(0x00); err != nil {
		return 0, 0, fmt.Errorf("failed to write OK byte: %w", err)
	}
	if _, err := pw.Write(row.RowNullBuffer); err != nil {
		return 0, 0, fmt.Errorf("failed to write NULL bitmap: %w", err)
	}

	var numBuf [8]byte
	for i := range columns {
		if isNull(row.RowNullBuffer, i) {
			continue
		}
		ce := row.Values[i]
		switch ce.Type {
		case mysql.FieldTypeLong, mysql.FieldTypeInt24:
			n, _ := coerceToInt64(ce.Value)
			binary.LittleEndian.PutUint32(numBuf[:4], uint32(n))
			if _, err := pw.Write(numBuf[:4]); err != nil {
				return 0, 0, err
			}
		case mysql.FieldTypeString, mysql.FieldTypeVarString, mysql.FieldTypeVarChar,
			mysql.FieldTypeNewDecimal, mysql.FieldTypeDecimal,
			mysql.FieldTypeJSON, mysql.FieldTypeEnum, mysql.FieldTypeSet:
			s := ce.Value.(string)
			if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(len(s))); err != nil {
				return 0, 0, err
			}
			if len(s) > 0 {
				if _, err := pw.WriteString(s); err != nil {
					return 0, 0, err
				}
			}
		case mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB,
			mysql.FieldTypeBit, mysql.FieldTypeGeometry, mysql.FieldTypeVector:
			switch v := ce.Value.(type) {
			case []byte:
				if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(len(v))); err != nil {
					return 0, 0, err
				}
				if len(v) > 0 {
					if _, err := pw.Write(v); err != nil {
						return 0, 0, err
					}
				}
			case string:
				// Write the string's raw bytes directly without base64 decoding
				// and without allocating a []byte(v) copy.
				if err := utils.WriteLengthEncodedIntegerTo(pw, uint64(len(v))); err != nil {
					return 0, 0, err
				}
				if len(v) > 0 {
					if _, err := pw.WriteString(v); err != nil {
						return 0, 0, err
					}
				}
			}
		case mysql.FieldTypeTiny:
			n, _ := coerceToInt64(ce.Value)
			if err := pw.WriteByte(byte(n)); err != nil {
				return 0, 0, err
			}
		case mysql.FieldTypeShort, mysql.FieldTypeYear:
			n, _ := coerceToInt64(ce.Value)
			binary.LittleEndian.PutUint16(numBuf[:2], uint16(n))
			if _, err := pw.Write(numBuf[:2]); err != nil {
				return 0, 0, err
			}
		case mysql.FieldTypeLongLong:
			n, _ := coerceToInt64(ce.Value)
			binary.LittleEndian.PutUint64(numBuf[:8], uint64(n))
			if _, err := pw.Write(numBuf[:8]); err != nil {
				return 0, 0, err
			}
		case mysql.FieldTypeFloat:
			f, _ := coerceToFloat64(ce.Value)
			binary.LittleEndian.PutUint32(numBuf[:4], math.Float32bits(float32(f)))
			if _, err := pw.Write(numBuf[:4]); err != nil {
				return 0, 0, err
			}
		case mysql.FieldTypeDouble:
			f, _ := coerceToFloat64(ce.Value)
			binary.LittleEndian.PutUint64(numBuf[:8], math.Float64bits(f))
			if _, err := pw.Write(numBuf[:8]); err != nil {
				return 0, 0, err
			}
		case mysql.FieldTypeDate, mysql.FieldTypeNewDate, mysql.FieldTypeTimestamp, mysql.FieldTypeDateTime, mysql.FieldTypeTime:
			if _, err := pw.Write(encodedDates[i]); err != nil {
				return 0, 0, err
			}
		}
	}

	return pw.Finish()
}

func EncodeBinaryRow(ctx context.Context, logger *zap.Logger, row *mysql.BinaryRow, columns []*mysql.ColumnDefinition41) ([]byte, error) {
	var out bytes.Buffer
	if _, _, err := WriteBinaryRow(ctx, logger, &out, row, columns); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// coerceToInt64 / coerceToFloat64 exist because ce.Value is an
// interface{} that has been through a serializer, and no serializer
// preserves Go's numeric types. yaml.v3 resolves an untagged scalar by
// its shape rather than by the column's declared FieldType: `9.99`
// comes back float64 and `10` comes back int, so a FieldTypeFloat
// column yields float64 and an integral FieldTypeDouble yields int.
//
// Type-asserting instead (`ce.Value.(float32)`) panics rather than
// errors, and a panic here is not a failed row — it tears down the
// proxy's connection handler, so the application under replay sees
// "invalid connection" with nothing pointing at the cause.
//
// pkg/models/mysql.coerceValueForFieldType is a different job, not a
// duplicate: it restores the Go type a JSON-recorded value should have
// had (which decides what fmt.Sprint writes for a text-protocol row),
// and it only runs on the JSON mock format. These two run on every
// format and answer the narrower question of what integer or float the
// binary encoder should write.
func coerceToInt64(v interface{}) (int64, error) {
	switch t := v.(type) {
	case int:
		return int64(t), nil
	case int8:
		return int64(t), nil
	case int16:
		return int64(t), nil
	case int32:
		return int64(t), nil
	case int64:
		return t, nil
	case uint:
		return int64(t), nil
	case uint8:
		return int64(t), nil
	case uint16:
		return int64(t), nil
	case uint32:
		return int64(t), nil
	case uint64:
		// Wraps for values above MaxInt64. That is intended: the caller
		// immediately narrows to uint32/uint64 for the unsigned branch,
		// so the bit pattern is what survives, not the sign.
		return int64(t), nil
	case float32:
		return exactInt64(float64(t))
	case float64:
		return exactInt64(t)
	default:
		return 0, fmt.Errorf("cannot coerce %T to integer", v)
	}
}

// exactInt64 converts only when the float names an integer that int64
// can hold. Go leaves an out-of-range float→int conversion
// implementation-defined — on amd64 it saturates to MinInt64, so
// 1e300 and 1.8e19 both land on the same value and a corrupt mock
// replays as a plausible-looking wrong number instead of an error.
// Values above MaxInt64 that are genuinely wanted (BIGINT UNSIGNED)
// reach the unsigned branch as uint64, not as a float.
//
// Erroring here is a deliberate trade and it is not free: the caller
// fails the whole response, which drops the connection rather than the
// row. A mock written by a keploy old enough to have stored the value
// as a float (18446744073709551615 re-marshalled as
// 1.8446744073709552e+19) is above MaxUint64 and unrecoverable — there
// is no original left to encode. Replaying it as a different number
// would be silent, undetectable corruption in a tool whose whole job
// is fidelity, so the error names the column and says what to do. It
// surfaces several frames up, where replayer/conn.go logs it and closes
// the connection — the intermediate wrappers only add context.
func exactInt64(f float64) (int64, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, errors.New("cannot coerce a recorded value to integer: not a whole number; re-record this mock")
	}
	// 2^63 exactly. float64(math.MaxInt64) rounds *up* to this, so the
	// upper bound has to be exclusive against 2^63 rather than
	// inclusive against MaxInt64.
	const twoPow63 = 9223372036854775808.0
	if f < -twoPow63 || f >= twoPow63 {
		return 0, errors.New("cannot coerce a recorded value to integer: out of int64 range, " +
			"the recorded value has already lost precision; re-record this mock")
	}
	return int64(f), nil
}

func coerceToFloat64(v interface{}) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case float32:
		return float64(t), nil
	case int:
		return float64(t), nil
	case int8:
		return float64(t), nil
	case int16:
		return float64(t), nil
	case int32:
		return float64(t), nil
	case int64:
		return float64(t), nil
	case uint:
		return float64(t), nil
	case uint8:
		return float64(t), nil
	case uint16:
		return float64(t), nil
	case uint32:
		return float64(t), nil
	case uint64:
		return float64(t), nil
	case string:
		// DECIMAL-typed values recorded before a schema change, and any
		// path that stringified the scalar.
		return strconv.ParseFloat(t, 64)
	default:
		return 0, fmt.Errorf("cannot coerce %T to float", v)
	}
}

// accepts string, []byte, time.Time, or fmt.Stringer; returns a normalized string.
func coerceToString(v interface{}) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case []byte:
		return string(t), nil
	case time.Time:
		// MySQL DATETIME has microsecond precision max; drop to microseconds if needed.
		ts := t.Round(time.Microsecond)
		base := ts.Format("2006-01-02 15:04:05")
		usec := ts.Nanosecond() / 1e3
		if usec == 0 {
			return base, nil
		}
		return fmt.Sprintf("%s.%06d", base, usec), nil
	case fmt.Stringer:
		return t.String(), nil
	default:
		return "", fmt.Errorf("cannot coerce %T to string", v)
	}
}

// accepts string, []byte, time.Time, or fmt.Stringer; returns a normalized date string (YYYY-MM-DD).
func coerceDateToString(v interface{}) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case []byte:
		return string(t), nil
	case time.Time:
		// For dates, we only need the date part (YYYY-MM-DD)
		return t.Format("2006-01-02"), nil
	case fmt.Stringer:
		return t.String(), nil
	default:
		return "", fmt.Errorf("cannot coerce %T to date string", v)
	}
}

// strip ISO sugar that MySQL DATETIME can't carry (T, trailing Z, trailing ±HH:MM)
var tzSuffixRe = regexp.MustCompile(`([+-]\d{2}:\d{2})$`)

func stripISOStuff(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "T", " ")
	if strings.HasSuffix(s, "Z") {
		s = strings.TrimSuffix(s, "Z")
		s = strings.TrimSpace(s)
	}
	if m := tzSuffixRe.FindStringSubmatch(s); len(m) > 1 {
		s = strings.TrimSuffix(s, m[1])
		s = strings.TrimSpace(s)
	}
	// common textual tails that sometimes appear
	s = strings.TrimSuffix(s, " UTC")
	s = strings.TrimSuffix(s, " GMT")
	return s
}

// normalize fractional seconds to exactly 6 digits (trim or pad right with zeros)
func normFrac6(frac string) string {
	if len(frac) > 6 {
		return frac[:6]
	}
	if len(frac) < 6 {
		return frac + strings.Repeat("0", 6-len(frac))
	}
	return frac
}

func encodeBinaryDateTime(fieldType mysql.FieldType, value interface{}) ([]byte, error) {
	switch fieldType {
	case mysql.FieldTypeDate, mysql.FieldTypeNewDate:
		// Date format: YYYY-MM-DD
		return encodeDate(value)
	case mysql.FieldTypeTimestamp, mysql.FieldTypeDateTime:
		// DateTime format: YYYY-MM-DD HH:MM:SS[.ffffff]
		return encodeDateTime(value)
	case mysql.FieldTypeTime:
		// Time format: [-]HH:MM:SS[.ffffff]
		return encodeTime(value)
	default:
		return nil, fmt.Errorf("unsupported date/time field type: %v", fieldType)
	}
}

func encodeDate(value interface{}) ([]byte, error) {
	dateStr, err := coerceDateToString(value)
	if err != nil {
		return nil, err
	}
	dateStr = stripISOStuff(dateStr)
	// If a time portion leaked in, keep just the date
	if i := strings.IndexByte(dateStr, ' '); i >= 0 {
		dateStr = dateStr[:i]
	}

	if isZeroDateString(dateStr) {
		return []byte{0x00}, nil
	}

	var year, month, day int
	_, err = fmt.Sscanf(dateStr, "%04d-%02d-%02d", &year, &month, &day)
	if err != nil {
		return nil, fmt.Errorf("failed to parse date string: %w", err)
	}
	buf := new(bytes.Buffer)
	err = buf.WriteByte(byte(4))
	if err != nil {
		return nil, fmt.Errorf("failed to write date length: %w", err)
	}
	err = binary.Write(buf, binary.LittleEndian, uint16(year))
	if err != nil {
		return nil, fmt.Errorf("failed to write year: %w", err)
	}
	err = buf.WriteByte(byte(month))
	if err != nil {
		return nil, fmt.Errorf("failed to write month: %w", err)
	}
	err = buf.WriteByte(byte(day))
	if err != nil {
		return nil, fmt.Errorf("failed to write day: %w", err)
	}
	return buf.Bytes(), nil
}

func encodeDateTime(value interface{}) ([]byte, error) {
	s, err := coerceToString(value)
	if err != nil {
		return nil, err
	}
	s = stripISOStuff(s)

	// Accept both full zero and date-only zero forms.
	if isZeroDateTimeString(s) {
		return []byte{0x00}, nil
	}

	// allow MySQL DATETIME encoded as date-only variant (length=4)
	if !strings.Contains(s, " ") {
		var y, m, d int
		if _, err := fmt.Sscanf(s, "%04d-%02d-%02d", &y, &m, &d); err != nil {
			return nil, fmt.Errorf("failed to parse datetime (date-only) %q: %w", s, err)
		}
		buf := new(bytes.Buffer)
		if err := buf.WriteByte(4); err != nil {
			return nil, fmt.Errorf("failed to write datetime length: %w", err)
		}
		if err := binary.Write(buf, binary.LittleEndian, uint16(y)); err != nil {
			return nil, fmt.Errorf("failed to write year: %w", err)
		}
		if err := buf.WriteByte(byte(m)); err != nil {
			return nil, fmt.Errorf("failed to write month: %w", err)
		}
		if err := buf.WriteByte(byte(d)); err != nil {
			return nil, fmt.Errorf("failed to write day: %w", err)
		}
		return buf.Bytes(), nil
	}

	// has date and time
	var y, m, d, hh, mm, ss, usec int
	hasFrac := strings.Contains(s, ".")
	if hasFrac {
		// normalize to exactly 6 fractional digits before scanning
		// split on last '.' to avoid surprises
		i := strings.LastIndexByte(s, '.')
		if i > 0 && i < len(s)-1 {
			head := s[:i]
			frac := normFrac6(s[i+1:])
			s = head + "." + frac
		}
		if _, err := fmt.Sscanf(s, "%04d-%02d-%02d %02d:%02d:%02d.%06d",
			&y, &m, &d, &hh, &mm, &ss, &usec); err != nil {
			return nil, fmt.Errorf("failed to parse a recorded datetime (%d bytes): %w", len(s), kutils.WithholdInput(err))
		}
	} else {
		if _, err := fmt.Sscanf(s, "%04d-%02d-%02d %02d:%02d:%02d",
			&y, &m, &d, &hh, &mm, &ss); err != nil {
			return nil, fmt.Errorf("failed to parse a recorded datetime (%d bytes): %w", len(s), kutils.WithholdInput(err))
		}
	}

	buf := new(bytes.Buffer)
	// length byte: 7 (no microseconds) or 11 (with microseconds)
	if hasFrac {
		if err := buf.WriteByte(11); err != nil {
			return nil, fmt.Errorf("failed to write datetime length: %w", err)
		}
	} else {
		if err := buf.WriteByte(7); err != nil {
			return nil, fmt.Errorf("failed to write datetime length: %w", err)
		}
	}

	if err := binary.Write(buf, binary.LittleEndian, uint16(y)); err != nil {
		return nil, fmt.Errorf("failed to write year: %w", err)
	}
	if err := buf.WriteByte(byte(m)); err != nil {
		return nil, fmt.Errorf("failed to write month: %w", err)
	}
	if err := buf.WriteByte(byte(d)); err != nil {
		return nil, fmt.Errorf("failed to write day: %w", err)
	}
	if err := buf.WriteByte(byte(hh)); err != nil {
		return nil, fmt.Errorf("failed to write hour: %w", err)
	}
	if err := buf.WriteByte(byte(mm)); err != nil {
		return nil, fmt.Errorf("failed to write minute: %w", err)
	}
	if err := buf.WriteByte(byte(ss)); err != nil {
		return nil, fmt.Errorf("failed to write second: %w", err)
	}
	if hasFrac {
		if err := binary.Write(buf, binary.LittleEndian, uint32(usec)); err != nil {
			return nil, fmt.Errorf("failed to write microseconds: %w", err)
		}
	}
	return buf.Bytes(), nil
}

func encodeTime(value interface{}) ([]byte, error) {
	s, err := coerceToString(value)
	if err != nil {
		return nil, err
	}
	s = strings.TrimSpace(s)

	if isZeroTimeString(s) {
		return []byte{0x00}, nil
	}

	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}

	days, hh, mm, ss, usec := 0, 0, 0, 0, 0
	hasFrac := strings.Contains(s, ".")

	switch strings.Count(s, " ") {
	case 0:
		if hasFrac {
			// normalize fractional part to 6 digits
			i := strings.LastIndexByte(s, '.')
			if i > 0 && i < len(s)-1 {
				head := s[:i]
				frac := normFrac6(s[i+1:])
				s = head + "." + frac
			}
			if _, err := fmt.Sscanf(s, "%02d:%02d:%02d.%06d", &hh, &mm, &ss, &usec); err != nil {
				return nil, fmt.Errorf("failed to parse a recorded time (%d bytes): %w", len(s), kutils.WithholdInput(err))
			}
		} else {
			if _, err := fmt.Sscanf(s, "%02d:%02d:%02d", &hh, &mm, &ss); err != nil {
				return nil, fmt.Errorf("failed to parse a recorded time (%d bytes): %w", len(s), kutils.WithholdInput(err))
			}
		}
	default: // "D HH:MM:SS[.uuuuuu]"
		if hasFrac {
			i := strings.LastIndexByte(s, '.')
			if i > 0 && i < len(s)-1 {
				head := s[:i]
				frac := normFrac6(s[i+1:])
				s = head + "." + frac
			}
			if _, err := fmt.Sscanf(s, "%d %02d:%02d:%02d.%06d", &days, &hh, &mm, &ss, &usec); err != nil {
				return nil, fmt.Errorf("failed to parse a recorded time (%d bytes): %w", len(s), kutils.WithholdInput(err))
			}
		} else {
			if _, err := fmt.Sscanf(s, "%d %02d:%02d:%02d", &days, &hh, &mm, &ss); err != nil {
				return nil, fmt.Errorf("failed to parse a recorded time (%d bytes): %w", len(s), kutils.WithholdInput(err))
			}
		}
	}

	buf := new(bytes.Buffer)
	if hasFrac {
		if err := buf.WriteByte(12); err != nil {
			return nil, fmt.Errorf("failed to write time length: %w", err)
		}
	} else {
		if err := buf.WriteByte(8); err != nil {
			return nil, fmt.Errorf("failed to write time length: %w", err)
		}
	}

	if neg {
		if err := buf.WriteByte(1); err != nil {
			return nil, fmt.Errorf("failed to write sign: %w", err)
		}
	} else {
		if err := buf.WriteByte(0); err != nil {
			return nil, fmt.Errorf("failed to write sign: %w", err)
		}
	}

	if err := binary.Write(buf, binary.LittleEndian, uint32(days)); err != nil {
		return nil, fmt.Errorf("failed to write days: %w", err)
	}
	if err := buf.WriteByte(byte(hh)); err != nil {
		return nil, fmt.Errorf("failed to write hours: %w", err)
	}
	if err := buf.WriteByte(byte(mm)); err != nil {
		return nil, fmt.Errorf("failed to write minutes: %w", err)
	}
	if err := buf.WriteByte(byte(ss)); err != nil {
		return nil, fmt.Errorf("failed to write seconds: %w", err)
	}
	if hasFrac {
		if err := binary.Write(buf, binary.LittleEndian, uint32(usec)); err != nil {
			return nil, fmt.Errorf("failed to write microseconds: %w", err)
		}
	}
	return buf.Bytes(), nil
}
