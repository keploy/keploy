package models

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// encodeCellBy encodes c with PostgresV3Cell.GobEncode, forcing a fresh
// gob.Encoder when byGob is true, and returns the encoded bytes, any error
// text, and the number of gob encoders constructed.
func encodeCellBy(c PostgresV3Cell, byGob bool) ([]byte, string, int64) {
	cellWriteByGob.Store(byGob)
	defer cellWriteByGob.Store(false)
	before := cellGobEncoders.Load()
	data, err := c.GobEncode()
	built := cellGobEncoders.Load() - before
	if err != nil {
		return nil, err.Error(), built
	}
	return data, "", built
}

// referenceGobEncode builds the reference wire bytes directly with a fresh
// stdlib gob.NewEncoder, independent of PostgresV3Cell.GobEncode.
func referenceGobEncode(t *testing.T, tag byte, vals ...any) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteByte(tag)
	enc := gob.NewEncoder(&buf)
	for _, v := range vals {
		if err := enc.Encode(v); err != nil {
			t.Fatalf("reference gob encode tag %d (%T): %v", tag, v, err)
		}
	}
	return buf.Bytes()
}

// gobWriteCells returns cells covering every tag (0..30), typed-nil raw
// pointers, and boundary values for integers, unsigned integers, floats,
// strings, byte slices, timestamps, UUIDs, scalar pgtypes, and composite tags.
func gobWriteCells() []PostgresV3Cell {
	boundaryLens := []int{0, 1, 124, 125, 126, 127, 128, 129, 254, 255, 256, 65532, 65533, 65534, 65535, 65536}
	rawVal := PostgresV3CellRaw{Format: 1, Bytes: []byte{0xde, 0xad, 0xbe, 0xef}}

	vals := []any{
		nil,
		(*PostgresV3CellRaw)(nil),
		&rawVal,
		rawVal,
		PostgresV3CellRaw{},

		// Signed integers: zigzag & multi-byte varint boundaries.
		int64(0), int64(1), int64(-1), int64(63), int64(64), int64(-64), int64(-65),
		int64(127), int64(128), int64(-128), int64(-129), int64(255), int64(256), int64(-256),
		int64(32767), int64(-32768), int64(65535), int64(65536),
		int64(math.MaxInt32), int64(math.MinInt32),
		int64(math.MaxInt64 - 1), int64(math.MaxInt64), int64(math.MinInt64 + 1), int64(math.MinInt64),
		int32(0), int32(1), int32(-1), int32(127), int32(-128), int32(math.MaxInt32), int32(math.MinInt32),
		int16(0), int16(1), int16(-1), int16(127), int16(-128), int16(math.MaxInt16), int16(math.MinInt16),
		int8(0), int8(1), int8(-1), int8(63), int8(-64), int8(math.MaxInt8), int8(math.MinInt8),
		0, 1, -1, 42, math.MaxInt32, math.MinInt32, math.MaxInt, math.MinInt,

		// Unsigned integers: every varint byte-length threshold.
		uint64(0), uint64(1), uint64(0x7f), uint64(0x80), uint64(0xff), uint64(0x100),
		uint64(0xffff), uint64(0x10000), uint64(0xffffff), uint64(0x1000000),
		uint64(math.MaxUint32), uint64(math.MaxUint32) + 1, uint64(math.MaxUint64 - 1), uint64(math.MaxUint64),
		uint32(0), uint32(1), uint32(0x7f), uint32(0x80), uint32(0xff), uint32(0x100), uint32(math.MaxUint16), uint32(math.MaxUint32),
		uint16(0), uint16(1), uint16(0x7f), uint16(0x80), uint16(0xff), uint16(0x100), uint16(math.MaxUint16),

		// Floats: +0, -0, subnormals, infinities, canonical & custom-payload NaNs.
		0.0, math.Copysign(0, -1), 1.0, -1.0, 3.141592653589793,
		math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, -math.SmallestNonzeroFloat64,
		math.Float64frombits(0x000fffffffffffff), // max float64 subnormal
		math.Inf(1), math.Inf(-1), math.NaN(), math.Float64frombits(0x7ff8000000001234),
		float32(0), float32(math.Copysign(0, -1)), float32(1), float32(-1), float32(3.14),
		float32(math.MaxFloat32), float32(-math.MaxFloat32),
		float32(math.SmallestNonzeroFloat32), float32(-math.SmallestNonzeroFloat32),
		float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.NaN()), math.Float32frombits(0x7fc01234),

		// Booleans.
		false, true,

		// Strings: empty, NUL, non-ASCII UTF-8, invalid UTF-8 bytes.
		"", "a", "\x00", "caf\u00e9 \u65e5\u672c\u8a9e \U0001f680", "\xff\xfe\x80",

		// Bytes: nil vs empty non-nil, single high/low bytes.
		[]byte(nil), []byte{}, []byte{0x00}, []byte{0x7f}, []byte{0x80}, []byte{0xff},

		// Timestamps: zero, epoch, UTC, minute zone, seconds zone (V2 binary),
		// monotonic clock reading, year 1, year 9999, BC date.
		time.Time{},
		time.Unix(0, 0).UTC(),
		time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC),
		time.Date(2026, 10, 27, 9, 1, 2, 3, time.FixedZone("IST", 19800)),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("SEC", 3661)),
		time.Now(),
		time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC),
		time.Date(-500, 1, 1, 0, 0, 0, 0, time.UTC),

		// UUIDs ([16]uint8): all-low, all-0x7f, all-0x80, all-0xff, mixed.
		[16]uint8{},
		[16]uint8{0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f, 0x7f},
		[16]uint8{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
		[16]uint8{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		[16]uint8{0, 1, 0x7f, 0x80, 0xff, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xfe, 0x10, 0x20, 0x30, 0x40, 0x50},

		// netip.Prefix & net.HardwareAddr.
		netip.MustParsePrefix("192.168.1.10/32"),
		netip.MustParsePrefix("10.0.0.0/24"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("2001:db8::/64"),
		net.HardwareAddr(nil),
		net.HardwareAddr{},
		net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77},

		// Scalar pgtypes encoded as predefined gob primitive sequences.
		pgtype.Numeric{},
		pgtype.Numeric{Int: big.NewInt(0), Exp: 0, Valid: true},
		pgtype.Numeric{Int: big.NewInt(123456), Exp: -2, Valid: true},
		pgtype.Numeric{Int: big.NewInt(-987654321), Exp: math.MinInt32, Valid: true},
		pgtype.Numeric{Int: new(big.Int).Lsh(big.NewInt(1), 200), Exp: math.MaxInt32, Valid: true},
		pgtype.Numeric{NaN: true, Valid: true},
		pgtype.Numeric{InfinityModifier: pgtype.Infinity, Valid: true},
		pgtype.Numeric{InfinityModifier: pgtype.NegativeInfinity, Valid: true},
		pgtype.Interval{},
		pgtype.Interval{Microseconds: -3600_000_000, Days: -7, Months: -1, Valid: true},
		pgtype.Interval{Microseconds: math.MaxInt64, Days: math.MaxInt32, Months: math.MinInt32, Valid: true},
		pgtype.Time{},
		pgtype.Time{Microseconds: 12345, Valid: true},
		pgtype.Time{Microseconds: math.MinInt64, Valid: false},
		pgtype.Bits{},
		pgtype.Bits{Bytes: []byte{}, Len: 0, Valid: true},
		pgtype.Bits{Bytes: []byte{0xab, 0xcd}, Len: 16, Valid: true},
		pgtype.Bits{Bytes: bytes.Repeat([]byte{0x5a}, 200), Len: 1600, Valid: true},
		pgtype.TID{},
		pgtype.TID{BlockNumber: math.MaxUint32, OffsetNumber: math.MaxUint16, Valid: true},
	}

	for _, n := range boundaryLens {
		vals = append(vals, strings.Repeat("a", n), bytes.Repeat([]byte{0x42}, n))
	}
	vals = append(vals, cellReadCorpus()...)

	cells := make([]PostgresV3Cell, 0, len(vals))
	for _, v := range vals {
		cells = append(cells, PostgresV3Cell{Value: v})
	}
	return cells
}

// TestPostgresV3CellGobEncodeByteIdentical verifies that PostgresV3Cell.GobEncode
// produces output byte-for-byte identical to a fresh gob.NewEncoder for every
// tag (predefined, known scalar, scalar pgtype, and composite), every boundary
// value, and error paths.
func TestPostgresV3CellGobEncodeByteIdentical(t *testing.T) {
	for i, c := range gobWriteCells() {
		want, wantErr, _ := encodeCellBy(c, true)
		got, gotErr, _ := encodeCellBy(c, false)
		if gotErr != wantErr {
			t.Errorf("case %d (%T): err=%q, want %q", i, c.Value, gotErr, wantErr)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("case %d (%T %#v):\n got  (%d B): % x\n want (%d B): % x",
				i, c.Value, c.Value, len(got), got, len(want), want)
		}
	}

	// Error paths must match gob.NewEncoder verbatim: invalid time zone offset
	// (-1 min) and unsupported Value type.
	errCases := []PostgresV3Cell{
		{Value: time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("bad", -60))},
		{Value: struct{ X int }{X: 1}},
	}
	for _, c := range errCases {
		want, wantErr, _ := encodeCellBy(c, true)
		got, gotErr, _ := encodeCellBy(c, false)
		if wantErr == "" {
			t.Fatalf("%T: expected reference gob error, got nil", c.Value)
		}
		if gotErr != wantErr || !bytes.Equal(got, want) {
			t.Errorf("%T: got (%x, %q), want (%x, %q)", c.Value, got, gotErr, want, wantErr)
		}
	}

	// Independent standalone gob.NewEncoder oracle for predefined scalar tags.
	standalone := []struct {
		cell PostgresV3Cell
		want []byte
	}{
		{PostgresV3Cell{Value: nil}, []byte{cellTagNull}},
		{PostgresV3Cell{Value: (*PostgresV3CellRaw)(nil)}, []byte{cellTagNull}},
		{PostgresV3Cell{Value: int64(math.MinInt64)}, referenceGobEncode(t, cellTagInt64, int64(math.MinInt64))},
		{PostgresV3Cell{Value: int32(-1)}, referenceGobEncode(t, cellTagInt32, int32(-1))},
		{PostgresV3Cell{Value: int16(math.MaxInt16)}, referenceGobEncode(t, cellTagInt16, int16(math.MaxInt16))},
		{PostgresV3Cell{Value: int8(math.MinInt8)}, referenceGobEncode(t, cellTagInt8, int8(math.MinInt8))},
		{PostgresV3Cell{Value: -42}, referenceGobEncode(t, cellTagInt, int64(-42))},
		{PostgresV3Cell{Value: uint64(math.MaxUint64)}, referenceGobEncode(t, cellTagUint64, uint64(math.MaxUint64))},
		{PostgresV3Cell{Value: uint32(0x80)}, referenceGobEncode(t, cellTagUint32, uint32(0x80))},
		{PostgresV3Cell{Value: uint16(0xffff)}, referenceGobEncode(t, cellTagUint16, uint16(0xffff))},
		{PostgresV3Cell{Value: math.Copysign(0, -1)}, referenceGobEncode(t, cellTagFloat64, math.Copysign(0, -1))},
		{PostgresV3Cell{Value: float32(math.Copysign(0, -1))}, referenceGobEncode(t, cellTagFloat32, float32(math.Copysign(0, -1)))},
		{PostgresV3Cell{Value: true}, referenceGobEncode(t, cellTagBool, true)},
		{PostgresV3Cell{Value: false}, referenceGobEncode(t, cellTagBool, false)},
		{PostgresV3Cell{Value: "caf\u00e9"}, referenceGobEncode(t, cellTagString, "caf\u00e9")},
		{PostgresV3Cell{Value: []byte(nil)}, referenceGobEncode(t, cellTagBytes, []byte(nil))},
		{PostgresV3Cell{Value: []byte{}}, referenceGobEncode(t, cellTagBytes, []byte{})},
		{PostgresV3Cell{Value: time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)}, referenceGobEncode(t, cellTagTime, time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC))},
		{PostgresV3Cell{Value: [16]uint8{0, 0x7f, 0x80, 0xff}}, referenceGobEncode(t, cellTagUUIDBytes, [16]uint8{0, 0x7f, 0x80, 0xff})},
		{PostgresV3Cell{Value: netip.Prefix{}}, referenceGobEncode(t, cellTagNetipPrefix, "invalid Prefix")},
		{PostgresV3Cell{Value: netip.MustParsePrefix("10.0.0.1/32")}, referenceGobEncode(t, cellTagNetipPrefix, "10.0.0.1/32")},
		{PostgresV3Cell{Value: net.HardwareAddr{0xaa, 0xbb}}, referenceGobEncode(t, cellTagMACAddr, []byte{0xaa, 0xbb})},
		{PostgresV3Cell{Value: pgtype.Interval{Microseconds: 10, Days: 2, Months: 1, Valid: true}}, referenceGobEncode(t, cellTagInterval, int64(10), int32(2), int32(1), true)},
		{PostgresV3Cell{Value: pgtype.Time{Microseconds: 99, Valid: true}}, referenceGobEncode(t, cellTagPgTime, int64(99), true)},
		{PostgresV3Cell{Value: pgtype.Bits{Bytes: []byte{0xab}, Len: 8, Valid: true}}, referenceGobEncode(t, cellTagBits, []byte{0xab}, int32(8), true)},
		{PostgresV3Cell{Value: pgtype.TID{BlockNumber: 7, OffsetNumber: 3, Valid: true}}, referenceGobEncode(t, cellTagTID, uint32(7), uint16(3), true)},
	}
	for _, tc := range standalone {
		got, err := tc.cell.GobEncode()
		if err != nil {
			t.Fatalf("%T: GobEncode error: %v", tc.cell.Value, err)
		}
		if !bytes.Equal(got, tc.want) {
			t.Errorf("%T: got % x, standalone gob want % x", tc.cell.Value, got, tc.want)
		}
	}
}

// TestPostgresV3CellGobEncodeEncoderCount pins the exact tag classification:
// predefined/known/scalar-pgtype tags build 0 gob.Encoders, while composite
// tags always build a fresh gob.Encoder (never pooled).
func TestPostgresV3CellGobEncodeEncoderCount(t *testing.T) {
	fastTags := []PostgresV3Cell{
		{Value: nil},
		{Value: (*PostgresV3CellRaw)(nil)},
		{Value: int64(7)},
		{Value: int32(3)},
		{Value: int16(2)},
		{Value: int8(1)},
		{Value: 42},
		{Value: uint64(9)},
		{Value: uint32(8)},
		{Value: uint16(7)},
		{Value: 3.14},
		{Value: float32(2.5)},
		{Value: "hello"},
		{Value: true},
		{Value: []byte{1, 2, 3}},
		{Value: time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)},
		{Value: [16]uint8{1, 2, 3, 0x80, 0xff}},
		{Value: netip.MustParsePrefix("192.168.1.10/32")},
		{Value: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}},
		{Value: pgtype.Numeric{Int: big.NewInt(1999), Exp: -2, Valid: true}},
		{Value: pgtype.Interval{Microseconds: 1000, Days: 1, Months: 2, Valid: true}},
		{Value: pgtype.Time{Microseconds: 500, Valid: true}},
		{Value: pgtype.Bits{Bytes: []byte{0xab}, Len: 8, Valid: true}},
		{Value: pgtype.TID{BlockNumber: 42, OffsetNumber: 7, Valid: true}},
	}
	for _, c := range fastTags {
		_, errStr, built := encodeCellBy(c, false)
		if errStr != "" {
			t.Fatalf("%T: unexpected error %q", c.Value, errStr)
		}
		if built != 0 {
			t.Errorf("%T: built %d gob encoders, want 0", c.Value, built)
		}
	}

	raw := PostgresV3CellRaw{Format: 1, Bytes: []byte{1, 2}}
	compositeTags := []PostgresV3Cell{
		{Value: raw},
		{Value: &raw},
		{Value: []interface{}{"a", int32(1)}},
		{Value: map[string]interface{}{"k": "v"}},
		{Value: pgtype.Point{P: pgtype.Vec2{X: 1, Y: 2}, Valid: true}},
		{Value: pgtype.Line{A: 1, B: -1, C: 0, Valid: true}},
		{Value: pgtype.Lseg{P: [2]pgtype.Vec2{{X: 0, Y: 0}, {X: 1, Y: 1}}, Valid: true}},
		{Value: pgtype.Box{P: [2]pgtype.Vec2{{X: 0, Y: 0}, {X: 1, Y: 1}}, Valid: true}},
		{Value: pgtype.Path{P: []pgtype.Vec2{{X: 0, Y: 0}}, Closed: true, Valid: true}},
		{Value: pgtype.Polygon{P: []pgtype.Vec2{{X: 0, Y: 0}}, Valid: true}},
		{Value: pgtype.Circle{P: pgtype.Vec2{X: 0, Y: 0}, R: 5, Valid: true}},
		{Value: pgtype.TSVector{Lexemes: []pgtype.TSVectorLexeme{{Word: "cat"}}, Valid: true}},
		{Value: pgtype.Hstore{"k": stringPtr("v")}},
		{Value: pgtype.Range[any]{Lower: int32(1), Upper: int32(5), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}},
		{Value: pgtype.Multirange[pgtype.Range[any]]{{Lower: int32(1), Upper: int32(5), Valid: true}}},
	}
	for _, c := range compositeTags {
		_, errStr, built := encodeCellBy(c, false)
		if errStr != "" {
			t.Fatalf("%T: unexpected error %q", c.Value, errStr)
		}
		if built < 1 {
			t.Errorf("%T: built %d gob encoders, want >= 1 (composite tag must keep fresh gob.NewEncoder)", c.Value, built)
		}
	}

	// A full PostgresV3Cells row encoded by an outer gob.Encoder builds 0
	// per-cell gob encoders.
	row := PostgresV3Cells{
		NewValueCell(int64(7)), NewValueCell("ada"), NewValueCell(int32(3)),
		NewValueCell(true), NewValueCell(nil), NewValueCell(3.14),
		NewValueCell(time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)),
		NewValueCell([16]uint8{1, 2, 3, 0xff}),
		NewValueCell(pgtype.Numeric{Int: big.NewInt(1999), Exp: -2, Valid: true}),
	}
	start := cellGobEncoders.Load()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(row); err != nil {
		t.Fatalf("encode row: %v", err)
	}
	if built := cellGobEncoders.Load() - start; built != 0 {
		t.Errorf("encoding row of %d scalar cells built %d per-cell gob encoders, want 0", len(row), built)
	}
}

// TestPostgresV3CellGobEncodeCrossCompatRoundTrip verifies cross-compatibility
// in all directions:
//   - fast GobEncode -> fast GobDecode (cellStream)
//   - fast GobEncode -> stdlib gob.NewDecoder
//   - stdlib gob.NewEncoder -> fast GobDecode (cellStream)
//   - outer gob.NewEncoder/gob.NewDecoder over PostgresV3Cells
func TestPostgresV3CellGobEncodeCrossCompatRoundTrip(t *testing.T) {
	for i, c := range gobWriteCells() {
		fastEnc, fastErr, _ := encodeCellBy(c, false)
		refEnc, refErr, _ := encodeCellBy(c, true)
		if fastErr != "" || refErr != "" {
			t.Fatalf("case %d (%T): encode err fast=%q ref=%q", i, c.Value, fastErr, refErr)
		}

		// fast encode -> fast decode & stdlib gob decode
		gotFast, errFast, _ := readCellBy(fastEnc, false)
		gotStd, errStd, _ := readCellBy(fastEnc, true)
		// stdlib gob encode -> fast decode
		gotFromRef, errFromRef, _ := readCellBy(refEnc, false)

		if errFast != "" || errStd != "" || errFromRef != "" {
			t.Errorf("case %d (%T): decode errors fast=%q std=%q fromRef=%q", i, c.Value, errFast, errStd, errFromRef)
			continue
		}
		if !sameCell(gotFast, gotStd) || !sameCell(gotFast, gotFromRef) {
			t.Errorf("case %d (%T): round-trip mismatch fast=%#v std=%#v fromRef=%#v",
				i, c.Value, gotFast.Value, gotStd.Value, gotFromRef.Value)
		}
	}

	// Verify -0.0 preserves its sign bit distinctly from +0.0 across round-trip.
	negZero64 := math.Copysign(0, -1)
	b64, err := NewValueCell(negZero64).GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	for _, byGob := range []bool{false, true} {
		dec, errStr, _ := readCellBy(b64, byGob)
		if errStr != "" {
			t.Fatalf("float64(-0.0) decode (byGob=%v): %s", byGob, errStr)
		}
		if f, ok := dec.Value.(float64); !ok || f != 0 || !math.Signbit(f) {
			t.Errorf("float64(-0.0) decode (byGob=%v): got %#v (signbit=%v), want -0.0", byGob, dec.Value, math.Signbit(f))
		}
	}

	negZero32 := float32(math.Copysign(0, -1))
	b32, err := NewValueCell(negZero32).GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	for _, byGob := range []bool{false, true} {
		dec, errStr, _ := readCellBy(b32, byGob)
		if errStr != "" {
			t.Fatalf("float32(-0.0) decode (byGob=%v): %s", byGob, errStr)
		}
		if f, ok := dec.Value.(float32); !ok || f != 0 || !math.Signbit(float64(f)) {
			t.Errorf("float32(-0.0) decode (byGob=%v): got %#v, want float32(-0.0)", byGob, dec.Value)
		}
	}

	// Outer gob.Encoder -> gob.Decoder over a mixed row of predefined + composite cells.
	row := PostgresV3Cells{
		NewValueCell(nil),
		NewValueCell(int64(math.MinInt64)),
		NewValueCell(uint64(math.MaxUint64)),
		NewValueCell("caf\u00e9"),
		NewValueCell([]byte{0x01, 0x02}),
		NewValueCell(true),
		NewValueCell(time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)),
		NewValueCell([16]uint8{0, 0x7f, 0x80, 0xff}),
		NewValueCell(pgtype.Numeric{Int: big.NewInt(12345), Exp: -2, Valid: true}),
		NewValueCell([]interface{}{"vip", int32(42), nil}),
		NewValueCell(map[string]interface{}{"a": int32(1), "b": []interface{}{true, "x"}}),
		NewValueCell(PostgresV3CellRaw{Format: 1, Bytes: []byte{0xaa, 0xbb}}),
	}
	var wire bytes.Buffer
	if err := gob.NewEncoder(&wire).Encode(row); err != nil {
		t.Fatalf("outer gob encode row: %v", err)
	}
	var gotRow PostgresV3Cells
	if err := gob.NewDecoder(&wire).Decode(&gotRow); err != nil {
		t.Fatalf("outer gob decode row: %v", err)
	}
	if !reflect.DeepEqual(gotRow, row) {
		t.Errorf("outer row round-trip mismatch:\n got  %#v\n want %#v", gotRow, row)
	}
}

// TestPostgresV3CellGobEncodeMutationKillers pins exact wire bytes for subtle
// encoding boundaries (zigzag negatives, -0.0 vs +0.0, varint thresholds where
// payload length is 1 byte while message length crosses into 2 bytes, nil vs
// empty bytes, tooBig guard, and caller-mutation isolation).
func TestPostgresV3CellGobEncodeMutationKillers(t *testing.T) {
	exactCases := []struct {
		name string
		cell PostgresV3Cell
		want []byte
	}{
		{"null", PostgresV3Cell{Value: nil}, []byte{cellTagNull}},
		{"typed_nil_raw", PostgresV3Cell{Value: (*PostgresV3CellRaw)(nil)}, []byte{cellTagNull}},
		{"bool_false", PostgresV3Cell{Value: false}, []byte{cellTagBool, 0x03, 0x02, 0x00, 0x00}},
		{"bool_true", PostgresV3Cell{Value: true}, []byte{cellTagBool, 0x03, 0x02, 0x00, 0x01}},
		{"int64_0", PostgresV3Cell{Value: int64(0)}, []byte{cellTagInt64, 0x03, 0x04, 0x00, 0x00}},
		{"int64_-1", PostgresV3Cell{Value: int64(-1)}, []byte{cellTagInt64, 0x03, 0x04, 0x00, 0x01}},
		{"int64_5", PostgresV3Cell{Value: int64(5)}, []byte{cellTagInt64, 0x03, 0x04, 0x00, 0x0a}},
		{"int64_min", PostgresV3Cell{Value: int64(math.MinInt64)}, []byte{cellTagInt64, 0x0b, 0x04, 0x00, 0xf8, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"int64_max", PostgresV3Cell{Value: int64(math.MaxInt64)}, []byte{cellTagInt64, 0x0b, 0x04, 0x00, 0xf8, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xfe}},
		{"uint64_0x7f", PostgresV3Cell{Value: uint64(0x7f)}, []byte{cellTagUint64, 0x03, 0x06, 0x00, 0x7f}},
		{"uint64_0x80", PostgresV3Cell{Value: uint64(0x80)}, []byte{cellTagUint64, 0x04, 0x06, 0x00, 0xff, 0x80}},
		{"uint64_max", PostgresV3Cell{Value: uint64(math.MaxUint64)}, []byte{cellTagUint64, 0x0b, 0x06, 0x00, 0xf8, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"float64_pos_zero", PostgresV3Cell{Value: 0.0}, []byte{cellTagFloat64, 0x03, 0x08, 0x00, 0x00}},
		{"float64_neg_zero", PostgresV3Cell{Value: math.Copysign(0, -1)}, []byte{cellTagFloat64, 0x04, 0x08, 0x00, 0xff, 0x80}},
		{"string_empty", PostgresV3Cell{Value: ""}, []byte{cellTagString, 0x03, 0x0c, 0x00, 0x00}},
		{"bytes_nil", PostgresV3Cell{Value: []byte(nil)}, []byte{cellTagBytes, 0x03, 0x0a, 0x00, 0x00}},
		{"bytes_empty", PostgresV3Cell{Value: []byte{}}, []byte{cellTagBytes, 0x03, 0x0a, 0x00, 0x00}},
		// Length 125: string len (125 = 0x7d) fits in 1 byte, while msgLen (2+1+125 = 128 = 0x80) takes 2 bytes (0xff, 0x80).
		{"string_len_125", PostgresV3Cell{Value: strings.Repeat("a", 125)}, append([]byte{cellTagString, 0xff, 0x80, 0x0c, 0x00, 0x7d}, bytes.Repeat([]byte{'a'}, 125)...)},
		// Length 128: both string len (0xff, 0x80) and msgLen (2+2+128 = 132 -> 0xff, 0x84) take 2 bytes.
		{"string_len_128", PostgresV3Cell{Value: strings.Repeat("b", 128)}, append([]byte{cellTagString, 0xff, 0x84, 0x0c, 0x00, 0xff, 0x80}, bytes.Repeat([]byte{'b'}, 128)...)},
	}
	for _, tc := range exactCases {
		got, err := tc.cell.GobEncode()
		if err != nil {
			t.Fatalf("%s: GobEncode error: %v", tc.name, err)
		}
		if !bytes.Equal(got, tc.want) {
			t.Errorf("%s:\n got  % x\n want % x", tc.name, got, tc.want)
		}
		// Double-check our hand-pinned bytes against stdlib gob too.
		wantRef, wantErr, _ := encodeCellBy(tc.cell, true)
		if wantErr != "" || !bytes.Equal(tc.want, wantRef) {
			t.Errorf("%s: pinned bytes % x disagree with stdlib gob % x (%q)", tc.name, tc.want, wantRef, wantErr)
		}
	}

	// Verify gobSeqMsgLen enforces encoding/gob's exact tooBig boundary.
	limitLen := gobTooBigWrite - 2 - gobUintLen(uint64(gobTooBigWrite))
	if _, _, err := gobSeqMsgLen(limitLen); !errors.Is(err, errGobMessageTooBig) {
		t.Errorf("gobSeqMsgLen(%d) err=%v, want %v", limitLen, err, errGobMessageTooBig)
	}
	if _, _, err := gobSeqMsgLen(limitLen - 1); err != nil {
		t.Errorf("gobSeqMsgLen(%d) unexpected err=%v", limitLen-1, err)
	}
	if _, _, err := gobSeqMsgLen(1 << 20); err != nil {
		t.Errorf("gobSeqMsgLen(1MiB) unexpected err=%v", err)
	}

	// Caller-mutation isolation: mutating returned slices must never corrupt
	// cached definitions or subsequent encodings.
	isoCells := []PostgresV3Cell{
		{Value: nil},
		{Value: true},
		{Value: false},
		{Value: int64(42)},
		{Value: time.Date(2026, 4, 24, 14, 25, 37, 0, time.UTC)},
		{Value: [16]uint8{1, 2, 3, 0x80, 0xff}},
	}
	for _, c := range isoCells {
		first, err := c.GobEncode()
		if err != nil {
			t.Fatalf("%T: first encode: %v", c.Value, err)
		}
		snapshot := append([]byte(nil), first...)
		for i := range first {
			first[i] ^= 0xff
		}
		second, err := c.GobEncode()
		if err != nil {
			t.Fatalf("%T: second encode: %v", c.Value, err)
		}
		if !bytes.Equal(second, snapshot) {
			t.Errorf("%T: mutating first output corrupted second output: got % x, want % x", c.Value, second, snapshot)
		}
	}
}

// TestPostgresV3CellGobEncodeConcurrentCompositeIsolation exercises predefined
// and composite tags concurrently under -race, verifying zero shared encoder
// state and clean standalone decoding across goroutines.
func TestPostgresV3CellGobEncodeConcurrentCompositeIsolation(t *testing.T) {
	cells := []PostgresV3Cell{
		{Value: nil},
		{Value: int64(-123456789)},
		{Value: "concurrent-pg-cell"},
		{Value: true},
		{Value: time.Date(2026, 10, 27, 9, 1, 2, 3, time.UTC)},
		{Value: [16]uint8{0, 1, 0x7f, 0x80, 0xff}},
		{Value: pgtype.Numeric{Int: big.NewInt(9999), Exp: -2, Valid: true}},
		{Value: PostgresV3CellRaw{Format: 1, Bytes: []byte{0x01, 0x02, 0x03}}},
		{Value: pgtype.Line{A: 1.5, B: -2.5, C: 3.5, Valid: true}},
		{Value: []interface{}{"a", int32(42), PostgresV3CellRaw{Format: 0, Bytes: []byte("raw")}}},
		{Value: map[string]interface{}{"k1": "v1", "k2": []interface{}{int64(7), true}}},
		{Value: pgtype.Hstore{"a": stringPtr("1"), "b": nil}},
		{Value: pgtype.TSVector{Lexemes: []pgtype.TSVectorLexeme{{Word: "dog", Positions: []pgtype.TSVectorPosition{{Position: 1, Weight: pgtype.TSVectorWeightA}}}}, Valid: true}},
		{Value: pgtype.Range[any]{Lower: int32(1), Upper: int32(10), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}},
		{Value: pgtype.Multirange[pgtype.Range[any]]{{Lower: int32(1), Upper: int32(5), LowerType: pgtype.Inclusive, UpperType: pgtype.Exclusive, Valid: true}}},
	}

	// Capture reference bytes serially before launching goroutines.
	refs := make([][]byte, len(cells))
	for i, c := range cells {
		b, errStr, _ := encodeCellBy(c, true)
		if errStr != "" {
			t.Fatalf("ref encode %d (%T): %s", i, c.Value, errStr)
		}
		refs[i] = b
	}

	const goroutines = 16
	const iters = 200
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; n < iters; n++ {
				idx := (id + n) % len(cells)
				c := cells[idx]
				got, err := c.GobEncode()
				if err != nil {
					errCh <- fmt.Errorf("g%d iter%d (%T): GobEncode: %w", id, n, c.Value, err)
					return
				}
				if !bytes.Equal(got, refs[idx]) {
					errCh <- fmt.Errorf("g%d iter%d (%T): byte mismatch got=%x want=%x", id, n, c.Value, got, refs[idx])
					return
				}
				var dec PostgresV3Cell
				if err := dec.GobDecode(got); err != nil {
					errCh <- fmt.Errorf("g%d iter%d (%T): GobDecode: %w", id, n, c.Value, err)
					return
				}
				if !sameCell(dec, c) {
					errCh <- fmt.Errorf("g%d iter%d (%T): decoded %#v != %#v", id, n, c.Value, dec.Value, c.Value)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// FuzzPostgresV3CellGobEncodeByteIdentical fuzzes random payloads across all
// predefined, known-type, scalar-pgtype, and composite tags, asserting exact
// byte-for-byte identity with gob.NewEncoder and clean GobDecode round-trips.
func FuzzPostgresV3CellGobEncodeByteIdentical(f *testing.F) {
	f.Add(uint8(0), int64(0), uint64(0), 0.0, "", []byte(nil), false)
	f.Add(uint8(1), int64(math.MinInt64), uint64(math.MaxUint64), math.Copysign(0, -1), "caf\u00e9", []byte{}, true)
	f.Add(uint8(2), int64(math.MaxInt64), uint64(0x80), math.NaN(), strings.Repeat("x", 125), []byte{0x7f, 0x80, 0xff}, true)
	f.Add(uint8(3), int64(-1), uint64(0x7f), math.Inf(-1), strings.Repeat("y", 128), bytes.Repeat([]byte{0xab}, 256), false)

	f.Fuzz(func(t *testing.T, tagSel uint8, i64 int64, u64 uint64, f64 float64, s string, raw []byte, b bool) {
		var val any
		switch tagSel % 26 {
		case 0:
			val = nil
		case 1:
			val = i64
		case 2:
			val = int32(i64)
		case 3:
			val = int16(i64)
		case 4:
			val = int8(i64)
		case 5:
			val = int(i64)
		case 6:
			val = u64
		case 7:
			val = uint32(u64)
		case 8:
			val = uint16(u64)
		case 9:
			val = f64
		case 10:
			val = float32(f64)
		case 11:
			val = s
		case 12:
			val = b
		case 13:
			val = raw
		case 14:
			// Exercises both V1 (minute-aligned) and V2 (non-zero seconds)
			// time.Time binary encodings, plus error parity when offset/60 == -1.
			offset := int(i64%32760)*60 + int(u64%60)
			val = time.Unix(i64%(1<<34), int64(u64%1_000_000_000)).In(time.FixedZone("FZ", offset))
		case 15:
			var uuid [16]uint8
			for i := range uuid {
				if i < len(raw) {
					uuid[i] = raw[i]
				} else {
					uuid[i] = byte(u64 >> (uint(i%8) * 8))
				}
			}
			val = uuid
		case 16:
			ip := netip.AddrFrom4([4]byte{byte(u64), byte(u64 >> 8), byte(u64 >> 16), byte(u64 >> 24)})
			val = netip.PrefixFrom(ip, int(u64%33))
		case 17:
			val = net.HardwareAddr(raw)
		case 18:
			var bi *big.Int
			if b {
				bi = big.NewInt(i64)
			}
			val = pgtype.Numeric{Int: bi, Exp: int32(i64), InfinityModifier: pgtype.InfinityModifier(int8(u64%3) - 1), NaN: !b && u64&1 == 1, Valid: true}
		case 19:
			val = pgtype.Interval{Microseconds: i64, Days: int32(u64), Months: int32(u64 >> 32), Valid: b}
		case 20:
			val = pgtype.Time{Microseconds: i64, Valid: b}
		case 21:
			val = pgtype.Bits{Bytes: raw, Len: int32(len(raw) * 8), Valid: b}
		case 22:
			val = pgtype.TID{BlockNumber: uint32(u64), OffsetNumber: uint16(u64 >> 32), Valid: b}
		case 23:
			val = PostgresV3CellRaw{Format: int16(i64), Bytes: raw}
		case 24:
			val = []interface{}{i64, s, b, raw, nil}
		case 25:
			val = map[string]interface{}{"s": s, "n": i64, "b": b}
		}

		c := PostgresV3Cell{Value: val}
		want, wantErr, _ := encodeCellBy(c, true)
		got, gotErr, _ := encodeCellBy(c, false)
		if gotErr != wantErr {
			t.Fatalf("tagSel=%d (%T): err=%q, want %q", tagSel, val, gotErr, wantErr)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("tagSel=%d (%T): byte mismatch\n got  % x\n want % x", tagSel, val, got, want)
		}
		if gotErr == "" {
			decFast, errFast, _ := readCellBy(got, false)
			decStd, errStd, _ := readCellBy(got, true)
			if errFast != "" || errStd != "" {
				t.Fatalf("tagSel=%d (%T): decode err fast=%q std=%q", tagSel, val, errFast, errStd)
			}
			if !sameCell(decFast, decStd) {
				t.Fatalf("tagSel=%d (%T): fast decode %#v != std decode %#v", tagSel, val, decFast.Value, decStd.Value)
			}
		}
	})
}

// benchmarkMixedCells returns a realistic 10-column PostgresV3 row of
// predefined / scalar cells matching typical OLTP mock traffic.
func benchmarkMixedCells() []PostgresV3Cell {
	return []PostgresV3Cell{
		{Value: int64(246)},
		{Value: int32(42)},
		{Value: int16(7)},
		{Value: uint32(23)},
		{Value: 3.14159},
		{Value: "priority-i23-333b"},
		{Value: true},
		{Value: nil},
		{Value: []byte("hello-pg-v3")},
		{Value: time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)},
	}
}

// TestPostgresV3CellGobEncodeAllocBudget enforces the per-cell allocation
// target (<= 56 B/cell, down from ~884 B/cell) and logs projected
// allocation totals at 0.2M, 0.8M, and 3.2M cells.
func TestPostgresV3CellGobEncodeAllocBudget(t *testing.T) {
	row := benchmarkMixedCells()
	// Warm up cellKnownTypes once before measuring steady-state per-cell allocs.
	for _, c := range row {
		if _, err := c.GobEncode(); err != nil {
			t.Fatal(err)
		}
	}

	measure := func(byGob bool) (bPerCell float64, allocsPerCell float64) {
		cellWriteByGob.Store(byGob)
		defer cellWriteByGob.Store(false)
		res := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				for _, c := range row {
					out, err := c.GobEncode()
					if err != nil {
						b.Fatal(err)
					}
					gobBenchSink = out
				}
			}
		})
		n := float64(len(row))
		return float64(res.AllocedBytesPerOp()) / n, float64(res.AllocsPerOp()) / n
	}

	fastB, fastAllocs := measure(false)
	refB, refAllocs := measure(true)
	t.Logf("GobEncode mixed row (%d cells): fast=%.1f B/cell (%.2f allocs/cell) vs gob_ref=%.1f B/cell (%.2f allocs/cell)",
		len(row), fastB, fastAllocs, refB, refAllocs)
	t.Logf("Projected total allocs: 0.2M=%.1f MB (ref %.1f MB), 0.8M=%.1f MB (ref %.1f MB), 3.2M=%.1f MB (ref %.1f MB)",
		fastB*0.2e6/(1<<20), refB*0.2e6/(1<<20),
		fastB*0.8e6/(1<<20), refB*0.8e6/(1<<20),
		fastB*3.2e6/(1<<20), refB*3.2e6/(1<<20))

	const maxBytesPerCell = 56.0
	if fastB > maxBytesPerCell {
		t.Errorf("fast GobEncode allocated %.1f B/cell, exceeds budget %.1f B/cell", fastB, maxBytesPerCell)
	}
	if fastB*10 >= refB {
		t.Errorf("fast GobEncode %.1f B/cell did not achieve >=10x reduction vs gob_ref %.1f B/cell", fastB, refB)
	}
}

var gobBenchSink []byte

// BenchmarkPostgresV3CellGobEncode_Predefined compares fast hand-written gob
// encoding against fresh gob.NewEncoder across predefined tags and a mixed row.
func BenchmarkPostgresV3CellGobEncode_Predefined(b *testing.B) {
	cases := []struct {
		name  string
		cells []PostgresV3Cell
	}{
		{"Nil", []PostgresV3Cell{{Value: nil}}},
		{"Int64", []PostgresV3Cell{{Value: int64(246)}}},
		{"Int32", []PostgresV3Cell{{Value: int32(42)}}},
		{"Uint32", []PostgresV3Cell{{Value: uint32(23)}}},
		{"Float64", []PostgresV3Cell{{Value: 3.14159}}},
		{"Bool", []PostgresV3Cell{{Value: true}}},
		{"String", []PostgresV3Cell{{Value: "priority-i23-333b"}}},
		{"Bytes", []PostgresV3Cell{{Value: []byte("hello-pg-v3")}}},
		{"Time", []PostgresV3Cell{{Value: time.Date(2026, 4, 24, 14, 25, 37, 580669000, time.UTC)}}},
		{"UUID", []PostgresV3Cell{{Value: [16]uint8{0x11, 0x22, 0x33, 0x44, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 1, 2, 3, 4}}}},
		{"Numeric", []PostgresV3Cell{{Value: pgtype.Numeric{Int: big.NewInt(123456), Exp: -2, Valid: true}}}},
		{"MixedRow", benchmarkMixedCells()},
	}
	for _, tc := range cases {
		for _, byGob := range []bool{false, true} {
			mode := "fast"
			if byGob {
				mode = "gob_ref"
			}
			b.Run(tc.name+"/"+mode, func(b *testing.B) {
				cellWriteByGob.Store(byGob)
				defer cellWriteByGob.Store(false)
				// Warm up cellKnownTypes outside the timed loop.
				for _, c := range tc.cells {
					if _, err := c.GobEncode(); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for _, c := range tc.cells {
						out, err := c.GobEncode()
						if err != nil {
							b.Fatal(err)
						}
						gobBenchSink = out
					}
				}
				if len(tc.cells) > 1 {
					b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(tc.cells)), "ns/cell")
				}
			})
		}
	}
}

// BenchmarkPostgresV3CellGobEncode_0_2M_0_8M_3_2M measures total allocations
// and throughput at 0.2M, 0.8M, and 3.2M cells.
func BenchmarkPostgresV3CellGobEncode_0_2M_0_8M_3_2M(b *testing.B) {
	row := benchmarkMixedCells()
	for _, c := range row {
		if _, err := c.GobEncode(); err != nil {
			b.Fatal(err)
		}
	}
	scales := []struct {
		name  string
		cells int
	}{
		{"0.2M", 200_000},
		{"0.8M", 800_000},
		{"3.2M", 3_200_000},
	}
	for _, sc := range scales {
		for _, byGob := range []bool{false, true} {
			mode := "fast"
			if byGob {
				mode = "gob_ref"
			}
			b.Run(sc.name+"/"+mode, func(b *testing.B) {
				cellWriteByGob.Store(byGob)
				defer cellWriteByGob.Store(false)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					for c := 0; c < sc.cells; c++ {
						out, err := row[c%len(row)].GobEncode()
						if err != nil {
							b.Fatal(err)
						}
						gobBenchSink = out
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*sc.cells), "ns/cell")
			})
		}
	}
}
