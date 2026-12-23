package models

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// cellGobEncoders counts the gob encoders PostgresV3Cell.GobEncode built.
var cellGobEncoders atomic.Int64

// cellWriteByGob, set by tests only, forces PostgresV3Cell.GobEncode to encode
// every cell with a fresh gob.Encoder (the pre-fast-path reference) so tests
// can assert byte-for-byte identity against encoding/gob.
var cellWriteByGob atomic.Bool

// Wire-encoded type ids for gob's predefined types (encodeInt(id) = id << 1).
const (
	gobWireIDBool   = gobIDBool << 1   // 0x02
	gobWireIDInt    = gobIDInt << 1    // 0x04
	gobWireIDUint   = gobIDUint << 1   // 0x06
	gobWireIDFloat  = gobIDFloat << 1  // 0x08
	gobWireIDBytes  = gobIDBytes << 1  // 0x0a
	gobWireIDString = gobIDString << 1 // 0x0c

	// gobTooBigWrite matches encoding/gob's tooBig limit (1 GiB on 32-bit,
	// 8 GiB on 64-bit) so oversized payloads fail with the same error.
	gobTooBigWrite = (1 << 30) << (^uint(0) >> 62)

	// gobBoolMsgLen is the fixed wire length of one gob bool message:
	// [msgLen=3, wireID=0x02, delta=0x00, 0x00|0x01].
	gobBoolMsgLen = 4
)

var errGobMessageTooBig = errors.New("gob: encoder: message too big")

// gobUintLen returns the byte length of x in encoding/gob's unsigned integer
// wire format.
func gobUintLen(x uint64) int {
	if x <= 0x7f {
		return 1
	}
	return 1 + (8 - (bits.LeadingZeros64(x) >> 3))
}

// appendGobUint appends x in encoding/gob's unsigned integer wire format.
func appendGobUint(b []byte, x uint64) []byte {
	if x <= 0x7f {
		return append(b, byte(x))
	}
	var tmp [9]byte
	binary.BigEndian.PutUint64(tmp[1:], x)
	bc := bits.LeadingZeros64(x) >> 3
	tmp[bc] = byte(bc - 8)
	return append(b, tmp[bc:]...)
}

// gobIntToUint maps a signed int64 to gob's zigzag unsigned wire representation.
func gobIntToUint(i int64) uint64 {
	if i < 0 {
		return uint64(^i)<<1 | 1
	}
	return uint64(i) << 1
}

// gobFloatToUint maps a float64 to gob's byte-reversed IEEE-754 uint64 bits.
func gobFloatToUint(f float64) uint64 {
	return bits.ReverseBytes64(math.Float64bits(f))
}

func gobUintMsgLen(u uint64) int {
	return 3 + gobUintLen(u)
}

func gobIntMsgLen(i int64) int {
	return 3 + gobUintLen(gobIntToUint(i))
}

// gobSeqMsgLen computes the inner message length and total framed length for a
// gob []byte or string message of payload length n.
func gobSeqMsgLen(n int) (msgLen, totalLen int, err error) {
	lenEnc := gobUintLen(uint64(n))
	if n >= gobTooBigWrite-2-lenEnc {
		return 0, 0, errGobMessageTooBig
	}
	msgLen = 2 + lenEnc + n
	totalLen = gobUintLen(uint64(msgLen)) + msgLen
	return msgLen, totalLen, nil
}

func appendGobBoolMsg(b []byte, v bool) []byte {
	var bv byte
	if v {
		bv = 1
	}
	return append(b, 3, gobWireIDBool, 0, bv)
}

func appendGobIntMsg(b []byte, i int64) []byte {
	u := gobIntToUint(i)
	vl := gobUintLen(u)
	b = append(b, byte(2+vl), gobWireIDInt, 0)
	return appendGobUint(b, u)
}

func appendGobUintMsg(b []byte, u uint64) []byte {
	vl := gobUintLen(u)
	b = append(b, byte(2+vl), gobWireIDUint, 0)
	return appendGobUint(b, u)
}

func appendGobBytesMsg(b []byte, msgLen int, data []byte) []byte {
	b = appendGobUint(b, uint64(msgLen))
	b = append(b, gobWireIDBytes, 0)
	b = appendGobUint(b, uint64(len(data)))
	return append(b, data...)
}

func appendGobStringMsg(b []byte, msgLen int, s string) []byte {
	b = appendGobUint(b, uint64(msgLen))
	b = append(b, gobWireIDString, 0)
	b = appendGobUint(b, uint64(len(s)))
	return append(b, s...)
}

func encodeGobIntCell(tag byte, v int64) []byte {
	u := gobIntToUint(v)
	vl := gobUintLen(u)
	out := make([]byte, 0, 4+vl)
	out = append(out, tag, byte(2+vl), gobWireIDInt, 0)
	return appendGobUint(out, u)
}

func encodeGobUintCell(tag byte, v uint64) []byte {
	vl := gobUintLen(v)
	out := make([]byte, 0, 4+vl)
	out = append(out, tag, byte(2+vl), gobWireIDUint, 0)
	return appendGobUint(out, v)
}

func encodeGobFloatCell(tag byte, v float64) []byte {
	u := gobFloatToUint(v)
	vl := gobUintLen(u)
	out := make([]byte, 0, 4+vl)
	out = append(out, tag, byte(2+vl), gobWireIDFloat, 0)
	return appendGobUint(out, u)
}

func encodeGobBoolCell(tag byte, v bool) []byte {
	var bv byte
	if v {
		bv = 1
	}
	return []byte{tag, 3, gobWireIDBool, 0, bv}
}

func encodeGobBytesCell(tag byte, data []byte) ([]byte, error) {
	msgLen, totalLen, err := gobSeqMsgLen(len(data))
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+totalLen)
	out = append(out, tag)
	return appendGobBytesMsg(out, msgLen, data), nil
}

func encodeGobStringCell(tag byte, s string) ([]byte, error) {
	msgLen, totalLen, err := gobSeqMsgLen(len(s))
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+totalLen)
	out = append(out, tag)
	return appendGobStringMsg(out, msgLen, s), nil
}

func encodeCellWithGob(tag byte, v any) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte(tag)
	cellGobEncoders.Add(1)
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodeGobTimeCell writes a cellTagTime cell using this process's cached
// time.Time gob type definition (cellKnownTypes) and time.Time.AppendBinary,
// producing bytes identical to gob.NewEncoder(&buf).Encode(v) with one alloc.
func encodeGobTimeCell(v time.Time) ([]byte, error) {
	k := cellKnownTypes().time
	if len(k.defs) == 0 || k.id <= 0 {
		return encodeCellWithGob(cellTagTime, v)
	}
	// time.Time.GobEncode delegates to MarshalBinary (AppendBinary into a
	// 16-byte buffer); using a stack array avoids an intermediate heap alloc.
	var rawBuf [16]byte
	raw, err := v.AppendBinary(rawBuf[:0])
	if err != nil {
		return nil, err
	}
	idEnc := uint64(k.id) << 1
	idLen := gobUintLen(idEnc)
	rawLenEnc := gobUintLen(uint64(len(raw)))
	if len(raw) >= gobTooBigWrite-idLen-1-rawLenEnc {
		return nil, errGobMessageTooBig
	}
	msgLen := idLen + 1 + rawLenEnc + len(raw)
	msgLenEnc := gobUintLen(uint64(msgLen))
	out := make([]byte, 0, 1+len(k.defs)+msgLenEnc+msgLen)
	out = append(out, cellTagTime)
	out = append(out, k.defs...)
	out = appendGobUint(out, uint64(msgLen))
	out = appendGobUint(out, idEnc)
	out = append(out, 0)
	out = appendGobUint(out, uint64(len(raw)))
	out = append(out, raw...)
	return out, nil
}

// encodeGobUUIDCell writes a cellTagUUIDBytes cell using this process's cached
// [16]uint8 gob type definition (cellKnownTypes), producing bytes identical to
// gob.NewEncoder(&buf).Encode(v) with one alloc.
func encodeGobUUIDCell(v [16]uint8) ([]byte, error) {
	k := cellKnownTypes().uuid
	if len(k.defs) == 0 || k.id <= 0 {
		return encodeCellWithGob(cellTagUUIDBytes, v)
	}
	idEnc := uint64(k.id) << 1
	idLen := gobUintLen(idEnc)
	elemsLen := len(v)
	for _, b := range v {
		if b > 0x7f {
			elemsLen++
		}
	}
	// body = [gobInt(k.id)] [delta=0x00] [arrayLen=16] [16 elements as gobUint]
	msgLen := idLen + 2 + elemsLen
	msgLenEnc := gobUintLen(uint64(msgLen))
	out := make([]byte, 0, 1+len(k.defs)+msgLenEnc+msgLen)
	out = append(out, cellTagUUIDBytes)
	out = append(out, k.defs...)
	out = appendGobUint(out, uint64(msgLen))
	out = appendGobUint(out, idEnc)
	out = append(out, 0, byte(len(v)))
	for _, b := range v {
		if b <= 0x7f {
			out = append(out, b)
		} else {
			out = append(out, 0xff, b)
		}
	}
	return out, nil
}

func encodeGobNumericCell(v pgtype.Numeric) ([]byte, error) {
	hasInt := v.Int != nil
	var intBytes []byte
	var intMsgLen, intTotal int
	if hasInt {
		var err error
		intBytes, err = v.Int.GobEncode()
		if err != nil {
			return nil, fmt.Errorf("PostgresV3Cell.GobEncode numeric Int: %w", err)
		}
		intMsgLen, intTotal, err = gobSeqMsgLen(len(intBytes))
		if err != nil {
			return nil, err
		}
	}
	exp := int64(v.Exp)
	infMod := int64(int8(v.InfinityModifier))
	total := 1 + gobBoolMsgLen + intTotal + gobIntMsgLen(exp) + gobIntMsgLen(infMod) + gobBoolMsgLen + gobBoolMsgLen
	out := make([]byte, 0, total)
	out = append(out, cellTagNumeric)
	out = appendGobBoolMsg(out, hasInt)
	if hasInt {
		out = appendGobBytesMsg(out, intMsgLen, intBytes)
	}
	out = appendGobIntMsg(out, exp)
	out = appendGobIntMsg(out, infMod)
	out = appendGobBoolMsg(out, v.NaN)
	out = appendGobBoolMsg(out, v.Valid)
	return out, nil
}

// encodeCellFast hand-encodes PostgresV3Cell values whose gob stream consists
// solely of gob predefined primitive types (bool, int, uint, float, []byte,
// string) or the process-constant scalar types cached in cellKnownTypes
// (time.Time, [16]uint8). Output is byte-for-byte identical to gob.NewEncoder.
//
// Composite tags (PostgresV3CellRaw, []interface{}, map[string]interface{},
// geometric union, TSVector, Hstore, Range, Multirange) return handled=false
// so GobEncode keeps a fresh gob.NewEncoder with zero shared encoder state.
func encodeCellFast(v any) (data []byte, handled bool, err error) {
	switch v := v.(type) {
	case nil:
		return []byte{cellTagNull}, true, nil
	case *PostgresV3CellRaw:
		if v == nil {
			return []byte{cellTagNull}, true, nil
		}
		return nil, false, nil
	case int64:
		return encodeGobIntCell(cellTagInt64, v), true, nil
	case int32:
		return encodeGobIntCell(cellTagInt32, int64(v)), true, nil
	case int16:
		return encodeGobIntCell(cellTagInt16, int64(v)), true, nil
	case int8:
		return encodeGobIntCell(cellTagInt8, int64(v)), true, nil
	case int:
		return encodeGobIntCell(cellTagInt, int64(v)), true, nil
	case uint64:
		return encodeGobUintCell(cellTagUint64, v), true, nil
	case uint32:
		return encodeGobUintCell(cellTagUint32, uint64(v)), true, nil
	case uint16:
		return encodeGobUintCell(cellTagUint16, uint64(v)), true, nil
	case float64:
		return encodeGobFloatCell(cellTagFloat64, v), true, nil
	case float32:
		return encodeGobFloatCell(cellTagFloat32, float64(v)), true, nil
	case string:
		b, err := encodeGobStringCell(cellTagString, v)
		return b, true, err
	case bool:
		return encodeGobBoolCell(cellTagBool, v), true, nil
	case []byte:
		b, err := encodeGobBytesCell(cellTagBytes, v)
		return b, true, err
	case time.Time:
		b, err := encodeGobTimeCell(v)
		return b, true, err
	case [16]uint8:
		b, err := encodeGobUUIDCell(v)
		return b, true, err
	case netip.Prefix:
		b, err := encodeGobStringCell(cellTagNetipPrefix, v.String())
		return b, true, err
	case net.HardwareAddr:
		b, err := encodeGobBytesCell(cellTagMACAddr, []byte(v))
		return b, true, err
	case pgtype.Numeric:
		b, err := encodeGobNumericCell(v)
		return b, true, err
	case pgtype.Interval:
		out := make([]byte, 0, 1+gobIntMsgLen(v.Microseconds)+gobIntMsgLen(int64(v.Days))+gobIntMsgLen(int64(v.Months))+gobBoolMsgLen)
		out = append(out, cellTagInterval)
		out = appendGobIntMsg(out, v.Microseconds)
		out = appendGobIntMsg(out, int64(v.Days))
		out = appendGobIntMsg(out, int64(v.Months))
		out = appendGobBoolMsg(out, v.Valid)
		return out, true, nil
	case pgtype.Time:
		out := make([]byte, 0, 1+gobIntMsgLen(v.Microseconds)+gobBoolMsgLen)
		out = append(out, cellTagPgTime)
		out = appendGobIntMsg(out, v.Microseconds)
		out = appendGobBoolMsg(out, v.Valid)
		return out, true, nil
	case pgtype.Bits:
		msgLen, bytesTotal, err := gobSeqMsgLen(len(v.Bytes))
		if err != nil {
			return nil, true, err
		}
		out := make([]byte, 0, 1+bytesTotal+gobIntMsgLen(int64(v.Len))+gobBoolMsgLen)
		out = append(out, cellTagBits)
		out = appendGobBytesMsg(out, msgLen, v.Bytes)
		out = appendGobIntMsg(out, int64(v.Len))
		out = appendGobBoolMsg(out, v.Valid)
		return out, true, nil
	case pgtype.TID:
		out := make([]byte, 0, 1+gobUintMsgLen(uint64(v.BlockNumber))+gobUintMsgLen(uint64(v.OffsetNumber))+gobBoolMsgLen)
		out = append(out, cellTagTID)
		out = appendGobUintMsg(out, uint64(v.BlockNumber))
		out = appendGobUintMsg(out, uint64(v.OffsetNumber))
		out = appendGobBoolMsg(out, v.Valid)
		return out, true, nil
	default:
		return nil, false, nil
	}
}
