package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// refEncodeColumnStandalone is a standalone v3.13.23 (d28ca459b8) encoder for
// ColumnDefinition41 used purely as a non-self-referential test oracle.
func refEncodeColumnStandalone(col *mysql.ColumnDefinition41, framing mysql.MetadataFraming) []byte {
	body := new(bytes.Buffer)
	for _, s := range []string{col.Catalog, col.Schema, col.Table, col.OrgTable, col.Name, col.OrgName} {
		_ = mysqlUtils.WriteLengthEncodedString(body, s)
	}
	if framing.ExtendedMetadata() {
		ext := new(bytes.Buffer)
		for _, e := range col.ExtendedMetadata {
			ext.WriteByte(e.Kind)
			_ = mysqlUtils.WriteLengthEncodedString(ext, e.Value)
		}
		_ = mysqlUtils.WriteLengthEncodedInteger(body, uint64(ext.Len()))
		body.Write(ext.Bytes())
	}
	body.WriteByte(col.FixedLength)
	_ = binary.Write(body, binary.LittleEndian, col.CharacterSet)
	_ = binary.Write(body, binary.LittleEndian, col.ColumnLength)
	body.WriteByte(col.Type)
	_ = binary.Write(body, binary.LittleEndian, col.Flags)
	body.WriteByte(col.Decimals)
	filler := col.Filler
	if len(filler) != 2 {
		filler = []byte{0, 0}
	}
	body.Write(filler)
	if col.DefaultValue != "" {
		_ = mysqlUtils.WriteLengthEncodedString(body, col.DefaultValue)
	}
	out := new(bytes.Buffer)
	_ = mysqlUtils.WriteUint24(out, uint32(body.Len()))
	out.WriteByte(col.Header.SequenceID)
	out.Write(body.Bytes())
	return out.Bytes()
}

// refEncodeResultSetBundleV31323 builds the exact wire bytes that v3.13.23
// (d28ca459b8) EncodeToBinary produced for TextResultSet / BinaryProtocolResultSet
// without calling any streaming Write* or Encode* production code.
func refEncodeResultSetBundleV31323(t *testing.T, pkt *mysql.PacketBundle, framing mysql.MetadataFraming) []byte {
	t.Helper()
	payload := new(bytes.Buffer)
	var colCount uint64
	switch rs := pkt.Message.(type) {
	case *mysql.TextResultSet:
		colCount = rs.ColumnCount
		_ = mysqlUtils.WriteLengthEncodedInteger(payload, rs.ColumnCount)
		if framing.MetadataFollows() {
			payload.WriteByte(1)
		}
		for _, c := range rs.Columns {
			payload.Write(refEncodeColumnStandalone(c, framing))
		}
		payload.Write(rs.EOFAfterColumns)
		for _, row := range rs.Rows {
			rbody := new(bytes.Buffer)
			for i := range rs.Columns {
				var v interface{}
				if i < len(row.Values) {
					v = row.Values[i].Value
				}
				switch x := v.(type) {
				case nil:
					rbody.WriteByte(0xfb)
				case string:
					_ = mysqlUtils.WriteLengthEncodedString(rbody, x)
				case []byte:
					_ = mysqlUtils.WriteLengthEncodedInteger(rbody, uint64(len(x)))
					rbody.Write(x)
				default:
					_ = mysqlUtils.WriteLengthEncodedString(rbody, fmt.Sprint(x))
				}
			}
			_ = mysqlUtils.WriteUint24(payload, uint32(rbody.Len()))
			payload.WriteByte(row.Header.SequenceID)
			payload.Write(rbody.Bytes())
		}
		if rs.FinalResponse != nil && (mysqlUtils.IsEOFPacket(rs.FinalResponse.Data) || mysqlUtils.IsOKReplacingEOF(rs.FinalResponse.Data)) {
			payload.Write(rs.FinalResponse.Data)
		}
	case *mysql.BinaryProtocolResultSet:
		colCount = rs.ColumnCount
		_ = mysqlUtils.WriteLengthEncodedInteger(payload, rs.ColumnCount)
		if framing.MetadataFollows() {
			payload.WriteByte(1)
		}
		for _, c := range rs.Columns {
			payload.Write(refEncodeColumnStandalone(c, framing))
		}
		payload.Write(rs.EOFAfterColumns)
		for _, row := range rs.Rows {
			rbody := new(bytes.Buffer)
			rbody.WriteByte(0x00)
			rbody.Write(row.RowNullBuffer)
			for i := range rs.Columns {
				bit := i + 2
				if (row.RowNullBuffer[bit/8] & (1 << uint(bit%8))) != 0 {
					continue
				}
				ce := row.Values[i]
				switch ce.Type {
				case mysql.FieldTypeLongLong:
					switch iv := ce.Value.(type) {
					case int64:
						_ = binary.Write(rbody, binary.LittleEndian, iv)
					case uint64:
						_ = binary.Write(rbody, binary.LittleEndian, iv)
					case int:
						_ = binary.Write(rbody, binary.LittleEndian, int64(iv))
					default:
						t.Fatalf("unexpected int64 value type %T", ce.Value)
					}
				case mysql.FieldTypeLong, mysql.FieldTypeInt24:
					switch iv := ce.Value.(type) {
					case int32:
						_ = binary.Write(rbody, binary.LittleEndian, iv)
					case int64:
						_ = binary.Write(rbody, binary.LittleEndian, int32(iv))
					case int:
						_ = binary.Write(rbody, binary.LittleEndian, int32(iv))
					default:
						t.Fatalf("unexpected int value type %T", ce.Value)
					}
				case mysql.FieldTypeDouble:
					switch fv := ce.Value.(type) {
					case float64:
						_ = binary.Write(rbody, binary.LittleEndian, fv)
					default:
						t.Fatalf("unexpected double value type %T", ce.Value)
					}
				case mysql.FieldTypeString, mysql.FieldTypeVarString, mysql.FieldTypeVarChar,
					mysql.FieldTypeNewDecimal, mysql.FieldTypeDecimal,
					mysql.FieldTypeJSON, mysql.FieldTypeEnum, mysql.FieldTypeSet:
					_ = mysqlUtils.WriteLengthEncodedString(rbody, ce.Value.(string))
				case mysql.FieldTypeBLOB, mysql.FieldTypeTinyBLOB, mysql.FieldTypeMediumBLOB, mysql.FieldTypeLongBLOB:
					switch v := ce.Value.(type) {
					case []byte:
						_ = mysqlUtils.WriteLengthEncodedInteger(rbody, uint64(len(v)))
						rbody.Write(v)
					case string:
						_ = mysqlUtils.WriteLengthEncodedInteger(rbody, uint64(len(v)))
						rbody.WriteString(v)
					default:
						t.Fatalf("unexpected blob type %T", v)
					}
				default:
					t.Fatalf("unexpected binary oracle column type %v", ce.Type)
				}
			}
			_ = mysqlUtils.WriteUint24(payload, uint32(rbody.Len()))
			payload.WriteByte(row.Header.SequenceID)
			payload.Write(rbody.Bytes())
		}
		if rs.FinalResponse != nil && (mysqlUtils.IsEOFPacket(rs.FinalResponse.Data) || mysqlUtils.IsOKReplacingEOF(rs.FinalResponse.Data)) {
			payload.Write(rs.FinalResponse.Data)
		}
	default:
		t.Fatalf("unexpected message type %T", pkt.Message)
	}

	firstLen := mysqlUtils.LengthEncodedIntegerSize(colCount)
	if framing.MetadataFollows() {
		firstLen++
	}
	var hdr [4]byte
	hdr[0] = byte(firstLen)
	hdr[1] = byte(firstLen >> 8)
	hdr[2] = byte(firstLen >> 16)
	hdr[3] = pkt.Header.Header.SequenceID
	out := make([]byte, 0, 4+payload.Len())
	out = append(out, hdr[:]...)
	out = append(out, payload.Bytes()...)
	return out
}

// TestWriteEncodedMatchesV31323StandaloneOracle verifies that WriteEncoded
// matches a standalone v3.13.23 (d28ca459b8) wire encoder byte-for-byte across
// small cached (miss + hit) and large streamed (> 512 KiB) text & binary
// result sets under all MySQL and MariaDB metadata framings.
func TestWriteEncodedMatchesV31323StandaloneOracle(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	framings := []struct {
		name              string
		serverCaps        uint32
		clientCaps        uint32
		serverMariaDBCaps uint32
		clientMariaDBCaps uint32
	}{
		{name: "mysql-legacy", serverCaps: mysql.CLIENT_MYSQL, clientCaps: mysql.CLIENT_MYSQL},
		{name: "mysql-deprecate-eof", serverCaps: mysql.CLIENT_MYSQL | CLIENT_DEPRECATE_EOF, clientCaps: mysql.CLIENT_MYSQL | CLIENT_DEPRECATE_EOF},
		{
			name:              "mariadb-extended-and-cache-metadata",
			serverCaps:        CLIENT_DEPRECATE_EOF,
			clientCaps:        CLIENT_DEPRECATE_EOF,
			serverMariaDBCaps: mysql.MARIADB_CLIENT_EXTENDED_METADATA | mysql.MARIADB_CLIENT_CACHE_METADATA,
			clientMariaDBCaps: mysql.MARIADB_CLIENT_EXTENDED_METADATA | mysql.MARIADB_CLIENT_CACHE_METADATA,
		},
	}

	for _, fr := range framings {
		t.Run(fr.name, func(t *testing.T) {
			dc, conn := encodeConn(t)
			dc.ServerCaps = fr.serverCaps
			dc.ClientCaps = fr.clientCaps
			dc.ServerMariaDBCaps = fr.serverMariaDBCaps
			dc.ClientMariaDBCaps = fr.clientMariaDBCaps

			r := rand.New(rand.NewSource(99))
			for _, binaryRows := range []bool{false, true} {
				for _, rowCount := range []int{0, 1, 17, 300} {
					a := randomAnswer(r, binaryRows, rowCount)
					want := refEncodeResultSetBundleV31323(t, &a, dc.MetadataFraming())
					for pass := 1; pass <= 2; pass++ {
						var buf bytes.Buffer
						n, err := WriteEncoded(ctx, logger, &buf, &a, conn, dc)
						if err != nil {
							t.Fatalf("WriteEncoded pass=%d binary=%v rows=%d: %v", pass, binaryRows, rowCount, err)
						}
						if n != int64(len(want)) || !bytes.Equal(buf.Bytes(), want) {
							t.Fatalf("WriteEncoded pass=%d binary=%v rows=%d mismatch vs v3.13.23 oracle (got %d, want %d)", pass, binaryRows, rowCount, n, len(want))
						}
					}
				}
				// A large (5 MiB) answer must also match v3.13.23 byte-for-byte:
				// streamed on its first serve (the cache stays empty), cached
				// from its second.
				large := makeLargeResultSetBundle(binaryRows, 320, strings.Repeat("Q", 16<<10))
				wantLarge := refEncodeResultSetBundleV31323(t, &large, dc.MetadataFraming())
				for pass := 1; pass <= 2; pass++ {
					var buf bytes.Buffer
					n, err := WriteEncoded(ctx, logger, &buf, &large, conn, dc)
					if err != nil {
						t.Fatalf("WriteEncoded large pass=%d binary=%v: %v", pass, binaryRows, err)
					}
					if n != int64(len(wantLarge)) || !bytes.Equal(buf.Bytes(), wantLarge) {
						t.Fatalf("WriteEncoded large pass=%d binary=%v mismatch vs v3.13.23 oracle (got %d, want %d)", pass, binaryRows, n, len(wantLarge))
					}
					if cached := wireCacheOf(large.Message).Load(dc.MetadataFraming()); (pass == 1) != (cached == nil) {
						t.Fatalf("WriteEncoded large pass=%d binary=%v: cached=%v, want streamed uncached on the first serve and cached from the second", pass, binaryRows, cached != nil)
					}
				}
			}
		})
	}
}

// TestDecodeContextNextResponseSeq directly verifies NextResponseSeq across
// single-packet commands (HasLastRequestNextSeq=false), multi-packet commands
// (LastRequestNextSeq=2), and uint8 sequence wraparound (LastRequestNextSeq=0).
func TestDecodeContextNextResponseSeq(t *testing.T) {
	req := &mysql.PacketBundle{Header: &mysql.PacketInfo{Header: &mysql.Header{SequenceID: 0}}}

	var nilCtx *DecodeContext
	if got := nilCtx.NextResponseSeq(req); got != 1 {
		t.Fatalf("nil DecodeContext.NextResponseSeq = %d, want 1", got)
	}

	dc := &DecodeContext{LastRequestNextSeq: 7, HasLastRequestNextSeq: false}
	if got := dc.NextResponseSeq(req); got != 1 {
		t.Fatalf("HasLastRequestNextSeq=false NextResponseSeq = %d, want 1", got)
	}

	dc.HasLastRequestNextSeq = true
	dc.LastRequestNextSeq = 2
	if got := dc.NextResponseSeq(req); got != 2 {
		t.Fatalf("multi-packet LastRequestNextSeq=2 NextResponseSeq = %d, want 2", got)
	}

	dc.LastRequestNextSeq = 0 // wraparound after 255 packets
	if got := dc.NextResponseSeq(req); got != 0 {
		t.Fatalf("wraparound LastRequestNextSeq=0 NextResponseSeq = %d, want 0", got)
	}
}
