package rowscols

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestDecodeBinaryRowKeepsNoPartOfThePacket: a decoded binary row holds its
// NULL bitmap as a copy. A sub-slice of the row packet kept the whole packet
// (a large BLOB row's bytes) alive beside the value copied out of it, so a
// recording held every large binary row twice.
func TestDecodeBinaryRowKeepsNoPartOfThePacket(t *testing.T) {
	cols := []*mysql.ColumnDefinition41{
		{Name: "id", Type: byte(mysql.FieldTypeLong)},
		{Name: "payload", Type: byte(mysql.FieldTypeLongBLOB)},
		{Name: "note", Type: byte(mysql.FieldTypeVarString)},
	}
	blob := strings.Repeat("B", 4<<20)
	build := func() []byte {
		body := []byte{0x00, 0x10} // OK byte; NULL bitmap: column 2 ("note") is NULL
		body = append(body, 7, 0, 0, 0)
		var lenenc bytes.Buffer
		if err := utils.WriteLengthEncodedInteger(&lenenc, uint64(len(blob))); err != nil {
			t.Fatal(err)
		}
		body = append(body, lenenc.Bytes()...)
		body = append(body, blob...)
		hdr := []byte{byte(len(body)), byte(len(body) >> 8), byte(len(body) >> 16), 4}
		return append(hdr, body...)
	}

	// Retained heap of 8 decoded 4 MiB rows once their packets are dropped:
	// about one copy of each row, not two.
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	rows := make([]*mysql.BinaryRow, 8)
	var err error
	for i := range rows {
		if rows[i], _, err = DecodeBinaryRow(context.Background(), zap.NewNop(), build(), cols); err != nil {
			t.Fatalf("DecodeBinaryRow %d: %v", i, err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("8 decoded rows of %d bytes hold %d bytes after their packets were dropped", len(blob), held)
	runtime.KeepAlive(rows)
	if limit := int64(len(rows))*int64(len(blob))*3/2 + 1<<20; held > limit {
		t.Fatalf("8 decoded rows of %d bytes hold %d bytes, want at most %d (one copy each)", len(blob), held, limit)
	}

	pkt := build()
	row, _, err := DecodeBinaryRow(context.Background(), zap.NewNop(), pkt, cols)
	if err != nil {
		t.Fatalf("DecodeBinaryRow: %v", err)
	}
	want := append([]byte(nil), row.RowNullBuffer...)
	for i := range pkt {
		pkt[i] = 0xEE
	}
	if string(row.RowNullBuffer) != string(want) || cap(row.RowNullBuffer) > 64 {
		t.Fatalf("RowNullBuffer aliases the row packet: % x (cap %d) after the packet was overwritten, want % x", row.RowNullBuffer, cap(row.RowNullBuffer), want)
	}
	if row.Values[2].Value != nil || row.Values[1].Value == nil {
		t.Fatalf("decoded values: %#v", row.Values)
	}
}
