package rowscols

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// refEncodeColumnV31323 is a verbatim reference copy of v3.13.23 (d28ca459b8)
// EncodeColumn so differential tests never share code with WriteColumnWithSeq.
func refEncodeColumnV31323(packet *mysql.ColumnDefinition41, framing mysql.MetadataFraming) ([]byte, error) {
	body := new(bytes.Buffer)
	for _, s := range []string{packet.Catalog, packet.Schema, packet.Table, packet.OrgTable, packet.Name, packet.OrgName} {
		if err := utils.WriteLengthEncodedString(body, s); err != nil {
			return nil, err
		}
	}
	if framing.ExtendedMetadata() {
		ext := new(bytes.Buffer)
		for _, e := range packet.ExtendedMetadata {
			ext.WriteByte(e.Kind)
			if err := utils.WriteLengthEncodedString(ext, e.Value); err != nil {
				return nil, err
			}
		}
		if err := utils.WriteLengthEncodedInteger(body, uint64(ext.Len())); err != nil {
			return nil, err
		}
		body.Write(ext.Bytes())
	}
	body.WriteByte(packet.FixedLength)
	_ = binary.Write(body, binary.LittleEndian, packet.CharacterSet)
	_ = binary.Write(body, binary.LittleEndian, packet.ColumnLength)
	body.WriteByte(packet.Type)
	_ = binary.Write(body, binary.LittleEndian, packet.Flags)
	body.WriteByte(packet.Decimals)
	filler := packet.Filler
	if len(filler) != 2 {
		filler = []byte{0x00, 0x00}
	}
	body.Write(filler)
	if packet.DefaultValue != "" {
		if err := utils.WriteLengthEncodedString(body, packet.DefaultValue); err != nil {
			return nil, err
		}
	}
	out := new(bytes.Buffer)
	_ = utils.WriteUint24(out, uint32(body.Len()))
	out.WriteByte(packet.Header.SequenceID)
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

// refEncodeTextRowV31323 is a verbatim reference copy of v3.13.23 (d28ca459b8)
// EncodeTextRow.
func refEncodeTextRowV31323(row *mysql.TextRow, columns []*mysql.ColumnDefinition41) ([]byte, error) {
	body := new(bytes.Buffer)
	for i := range columns {
		var v interface{}
		if i < len(row.Values) {
			v = row.Values[i].Value
		}
		switch x := v.(type) {
		case nil:
			body.WriteByte(0xfb)
		case string:
			_ = utils.WriteLengthEncodedString(body, x)
		case []byte:
			_ = utils.WriteLengthEncodedInteger(body, uint64(len(x)))
			body.Write(x)
		default:
			_ = utils.WriteLengthEncodedString(body, fmt.Sprint(x))
		}
	}
	out := new(bytes.Buffer)
	_ = utils.WriteUint24(out, uint32(body.Len()))
	out.WriteByte(row.Header.SequenceID)
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

// refEncodeBinaryRowV31323 is a verbatim reference copy of v3.13.23 (d28ca459b8)
// EncodeBinaryRow.
func refEncodeBinaryRowV31323(row *mysql.BinaryRow, columns []*mysql.ColumnDefinition41) ([]byte, error) {
	body := new(bytes.Buffer)
	wantBitmapLen := (len(columns) + 7 + 2) / 8
	if len(row.RowNullBuffer) < wantBitmapLen {
		return nil, fmt.Errorf("short bitmap")
	}
	body.WriteByte(0x00)
	body.Write(row.RowNullBuffer)
	for i := range columns {
		if isNull(row.RowNullBuffer, i) {
			continue
		}
		ce := row.Values[i]
		switch ce.Type {
		case mysql.FieldTypeLong, mysql.FieldTypeInt24:
			n, err := coerceToInt64(ce.Value)
			if err != nil {
				return nil, err
			}
			if ce.Unsigned {
				_ = binary.Write(body, binary.LittleEndian, uint32(n))
			} else {
				_ = binary.Write(body, binary.LittleEndian, int32(n))
			}
		case mysql.FieldTypeString, mysql.FieldTypeVarString, mysql.FieldTypeVarChar,
			mysql.FieldTypeNewDecimal, mysql.FieldTypeDecimal,
			mysql.FieldTypeJSON, mysql.FieldTypeEnum, mysql.FieldTypeSet:
			_ = utils.WriteLengthEncodedString(body, ce.Value.(string))
		case mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB,
			mysql.FieldTypeBit, mysql.FieldTypeGeometry, mysql.FieldTypeVector:
			switch v := ce.Value.(type) {
			case []byte:
				_ = utils.WriteLengthEncodedInteger(body, uint64(len(v)))
				body.Write(v)
			case string:
				_ = utils.WriteLengthEncodedInteger(body, uint64(len(v)))
				body.WriteString(v)
			default:
				return nil, fmt.Errorf("unsupported blob %T", ce.Value)
			}
		case mysql.FieldTypeTiny:
			n, _ := coerceToInt64(ce.Value)
			if ce.Unsigned {
				body.WriteByte(uint8(n))
			} else {
				body.WriteByte(byte(int8(n)))
			}
		case mysql.FieldTypeShort, mysql.FieldTypeYear:
			n, _ := coerceToInt64(ce.Value)
			if ce.Unsigned {
				_ = binary.Write(body, binary.LittleEndian, uint16(n))
			} else {
				_ = binary.Write(body, binary.LittleEndian, int16(n))
			}
		case mysql.FieldTypeLongLong:
			n, _ := coerceToInt64(ce.Value)
			if ce.Unsigned {
				_ = binary.Write(body, binary.LittleEndian, uint64(n))
			} else {
				_ = binary.Write(body, binary.LittleEndian, n)
			}
		case mysql.FieldTypeFloat:
			f, _ := coerceToFloat64(ce.Value)
			_ = binary.Write(body, binary.LittleEndian, math.Float32bits(float32(f)))
		case mysql.FieldTypeDouble:
			f, _ := coerceToFloat64(ce.Value)
			_ = binary.Write(body, binary.LittleEndian, math.Float64bits(f))
		case mysql.FieldTypeDate, mysql.FieldTypeNewDate:
			b, err := encodeDate(ce.Value)
			if err != nil {
				return nil, err
			}
			body.Write(b)
		case mysql.FieldTypeTimestamp, mysql.FieldTypeDateTime:
			b, err := encodeDateTime(ce.Value)
			if err != nil {
				return nil, err
			}
			body.Write(b)
		case mysql.FieldTypeTime:
			b, err := encodeTime(ce.Value)
			if err != nil {
				return nil, err
			}
			body.Write(b)
		default:
			return nil, fmt.Errorf("unsupported type %v", ce.Type)
		}
	}
	out := new(bytes.Buffer)
	_ = utils.WriteUint24(out, uint32(body.Len()))
	out.WriteByte(row.Header.SequenceID)
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

// TestStreamingRowAndColumnEncodersMatchV31323ReferenceOracle compares the
// streaming WriteColumn/WriteTextRow/WriteBinaryRow implementations byte-for-byte
// against a verbatim copy of v3.13.23 (d28ca459b8) across every supported field
// type, MariaDB extended metadata, DefaultValue, NULL bitmap bits, and >512 KiB
// payloads.
func TestStreamingRowAndColumnEncodersMatchV31323ReferenceOracle(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()

	cols := []*mysql.ColumnDefinition41{
		{Header: mysql.Header{SequenceID: 2}, Catalog: "def", Schema: "app", Table: "t", OrgTable: "t", Name: "c_tiny_s", OrgName: "c_tiny_s", FixedLength: 0x0c, CharacterSet: 63, ColumnLength: 4, Type: byte(mysql.FieldTypeTiny), Filler: []byte{0, 0}, ExtendedMetadata: []mysql.ColumnExtendedMetadata{{Kind: 0, Value: "json"}}},
		{Header: mysql.Header{SequenceID: 3}, Catalog: "def", Name: "c_tiny_u", FixedLength: 0x0c, Type: byte(mysql.FieldTypeTiny), Flags: 0x20, DefaultValue: "7"},
		{Header: mysql.Header{SequenceID: 4}, Catalog: "def", Name: "c_short", FixedLength: 0x0c, Type: byte(mysql.FieldTypeShort)},
		{Header: mysql.Header{SequenceID: 5}, Catalog: "def", Name: "c_long", FixedLength: 0x0c, Type: byte(mysql.FieldTypeLong)},
		{Header: mysql.Header{SequenceID: 6}, Catalog: "def", Name: "c_ll_u", FixedLength: 0x0c, Type: byte(mysql.FieldTypeLongLong), Flags: 0x20},
		{Header: mysql.Header{SequenceID: 7}, Catalog: "def", Name: "c_float", FixedLength: 0x0c, Type: byte(mysql.FieldTypeFloat)},
		{Header: mysql.Header{SequenceID: 8}, Catalog: "def", Name: "c_double", FixedLength: 0x0c, Type: byte(mysql.FieldTypeDouble)},
		{Header: mysql.Header{SequenceID: 9}, Catalog: "def", Name: "c_str", FixedLength: 0x0c, Type: byte(mysql.FieldTypeVarString)},
		{Header: mysql.Header{SequenceID: 10}, Catalog: "def", Name: "c_blob_b", FixedLength: 0x0c, Type: byte(mysql.FieldTypeLongBLOB)},
		{Header: mysql.Header{SequenceID: 11}, Catalog: "def", Name: "c_blob_s", FixedLength: 0x0c, Type: byte(mysql.FieldTypeBLOB)},
		{Header: mysql.Header{SequenceID: 12}, Catalog: "def", Name: "c_date", FixedLength: 0x0c, Type: byte(mysql.FieldTypeDate)},
		{Header: mysql.Header{SequenceID: 13}, Catalog: "def", Name: "c_dt", FixedLength: 0x0c, Type: byte(mysql.FieldTypeDateTime)},
		{Header: mysql.Header{SequenceID: 14}, Catalog: "def", Name: "c_time", FixedLength: 0x0c, Type: byte(mysql.FieldTypeTime)},
		{Header: mysql.Header{SequenceID: 15}, Catalog: "def", Name: "c_null", FixedLength: 0x0c, Type: byte(mysql.FieldTypeVarString)},
	}

	for _, framing := range []mysql.MetadataFraming{
		0,
		mysql.FramingExtendedMetadata,
		mysql.FramingExtendedMetadata | mysql.FramingMetadataFollows,
	} {
		for _, col := range cols {
			want, err := refEncodeColumnV31323(col, framing)
			if err != nil {
				t.Fatalf("refEncodeColumnV31323(%s): %v", col.Name, err)
			}
			var got bytes.Buffer
			nextSeq, n, err := WriteColumn(ctx, logger, &got, col, framing)
			if err != nil {
				t.Fatalf("WriteColumn(%s): %v", col.Name, err)
			}
			if nextSeq != col.Header.SequenceID+1 || n != int64(len(want)) || !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("WriteColumn(%s, framing=%v) mismatch: got len=%d nextSeq=%d, want len=%d", col.Name, framing, n, nextSeq, len(want))
			}
		}
	}

	bigStr := strings.Repeat("Z", 600<<10)
	textRow := &mysql.TextRow{
		Header: mysql.Header{SequenceID: 17},
		Values: []mysql.ColumnEntry{
			{Value: int64(-42)},
			{Value: "7"},
			{Value: int64(1234)},
			{Value: "987654"},
			{Value: "18446744073709551615"},
			{Value: "3.25"},
			{Value: "9.99"},
			{Value: bigStr},
			{Value: []byte{0x00, 0xff, 0x10, 0x20}},
			{Value: "high"},
			{Value: "2026-12-24"},
			{Value: "2026-12-24 23:15:01.123456"},
			{Value: "-2 03:04:05.000789"},
			{Value: nil},
		},
	}
	wantText, err := refEncodeTextRowV31323(textRow, cols)
	if err != nil {
		t.Fatalf("refEncodeTextRowV31323: %v", err)
	}
	var gotText bytes.Buffer
	nextSeq, n, err := WriteTextRow(ctx, logger, &gotText, textRow, cols)
	if err != nil {
		t.Fatalf("WriteTextRow: %v", err)
	}
	if nextSeq != 18 || n != int64(len(wantText)) || !bytes.Equal(gotText.Bytes(), wantText) {
		t.Fatalf("WriteTextRow mismatch against v3.13.23 oracle: got len=%d nextSeq=%d, want len=%d", n, nextSeq, len(wantText))
	}

	// Null bitmap: column index 13 (bit 13+2 = 15 -> byte 1, bit 7 = 0x80) is NULL.
	nullBitmap := []byte{0x00, 0x80}
	binRow := &mysql.BinaryRow{
		Header:        mysql.Header{SequenceID: 19},
		RowNullBuffer: nullBitmap,
		Values: []mysql.ColumnEntry{
			{Type: mysql.FieldTypeTiny, Value: int64(-42)},
			{Type: mysql.FieldTypeTiny, Unsigned: true, Value: uint64(250)},
			{Type: mysql.FieldTypeShort, Value: int64(-32000)},
			{Type: mysql.FieldTypeLong, Value: int64(1048576)},
			{Type: mysql.FieldTypeLongLong, Unsigned: true, Value: uint64(1 << 62)},
			{Type: mysql.FieldTypeFloat, Value: float32(3.25)},
			{Type: mysql.FieldTypeDouble, Value: float64(9.99)},
			{Type: mysql.FieldTypeVarString, Value: bigStr},
			{Type: mysql.FieldTypeLongBLOB, Value: []byte{0x00, 0xff, 0x10, 0x20}},
			{Type: mysql.FieldTypeBLOB, Value: "high"},
			{Type: mysql.FieldTypeDate, Value: "2026-12-24"},
			{Type: mysql.FieldTypeDateTime, Value: "2026-12-24 23:15:01.123456"},
			{Type: mysql.FieldTypeTime, Value: "-2 03:04:05.000789"},
			{Type: mysql.FieldTypeVarString, Value: nil},
		},
	}
	wantBin, err := refEncodeBinaryRowV31323(binRow, cols)
	if err != nil {
		t.Fatalf("refEncodeBinaryRowV31323: %v", err)
	}
	var gotBin bytes.Buffer
	nextSeq, n, err = WriteBinaryRow(ctx, logger, &gotBin, binRow, cols)
	if err != nil {
		t.Fatalf("WriteBinaryRow: %v", err)
	}
	if nextSeq != 20 || n != int64(len(wantBin)) || !bytes.Equal(gotBin.Bytes(), wantBin) {
		t.Fatalf("WriteBinaryRow mismatch against v3.13.23 oracle: got len=%d nextSeq=%d, want len=%d", n, nextSeq, len(wantBin))
	}
}
