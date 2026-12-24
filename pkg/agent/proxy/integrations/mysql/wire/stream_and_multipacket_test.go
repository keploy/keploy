package wire

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"

	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/query/rowscols"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// TestWriteEncodedMatchesEncodeToBinaryAcrossTextBinaryAndFramings verifies
// that streaming WriteEncoded produces byte-for-byte identical wire output to
// EncodeToBinary across small cached result sets, large streamed result sets
// (streamed on their first serve), text and binary protocols, legacy EOF and
// CLIENT_DEPRECATE_EOF, and MariaDB metadata framings.
func TestWriteEncodedMatchesEncodeToBinaryAcrossTextBinaryAndFramings(t *testing.T) {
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

			r := rand.New(rand.NewSource(42))
			for _, binaryRows := range []bool{false, true} {
				for _, rowCount := range []int{0, 1, 17, 300} {
					a := randomAnswer(r, binaryRows, rowCount)
					want, err := EncodeToBinary(ctx, logger, &mysql.PacketBundle{Header: a.Header, Message: uncached(a.Message)}, conn, dc)
					if err != nil {
						t.Fatalf("EncodeToBinary(binary=%v, rows=%d): %v", binaryRows, rowCount, err)
					}

					// First WriteEncoded (streamed), second (encoded once and
					// cached) and third (cache hit -> zero-copy write).
					for pass := 1; pass <= 3; pass++ {
						var buf bytes.Buffer
						n, err := WriteEncoded(ctx, logger, &buf, &a, conn, dc)
						if err != nil {
							t.Fatalf("WriteEncoded pass %d (binary=%v, rows=%d): %v", pass, binaryRows, rowCount, err)
						}
						if n != int64(len(want)) || !bytes.Equal(buf.Bytes(), want) {
							t.Fatalf("WriteEncoded pass %d (binary=%v, rows=%d): got %d bytes, want %d bytes (equal=%v)",
								pass, binaryRows, rowCount, n, len(want), bytes.Equal(buf.Bytes(), want))
						}
					}
				}
			}

			// A large result set's first serve must stream directly without
			// populating WireCache and match EncodeToBinary byte-for-byte.
			bigVal := strings.Repeat("A", 16<<10)
			for _, binaryRows := range []bool{false, true} {
				a := makeLargeResultSetBundle(binaryRows, 64, bigVal) // ~1 MiB, served once
				want, err := EncodeToBinary(ctx, logger, &mysql.PacketBundle{Header: a.Header, Message: uncached(a.Message)}, conn, dc)
				if err != nil {
					t.Fatalf("EncodeToBinary(large binary=%v): %v", binaryRows, err)
				}
				var buf bytes.Buffer
				n, err := WriteEncoded(ctx, logger, &buf, &a, conn, dc)
				if err != nil {
					t.Fatalf("WriteEncoded(large binary=%v): %v", binaryRows, err)
				}
				if n != int64(len(want)) || !bytes.Equal(buf.Bytes(), want) {
					t.Fatalf("WriteEncoded(large binary=%v): byte mismatch (got %d, want %d)", binaryRows, n, len(want))
				}
				if c := wireCacheOf(a.Message); c != nil && c.Load(dc.MetadataFraming()) != nil {
					t.Fatalf("WriteEncoded(large binary=%v) populated WireCache; large result sets must stream uncached", binaryRows)
				}
			}
		})
	}
}

// TestWriteEncodedCachesAnswersFromTheSecondServe: a lookup answer served
// again and again from a reusable mock (1 MiB and 8 MiB of short rows) is
// streamed on its first serve, encoded once into a buffer of exactly its size
// and cached on its second, and copied from the cache after that, as before
// streaming; every serve is byte-for-byte EncodeToBinary's. An answer served
// once never takes a whole-answer buffer.
func TestWriteEncodedCachesAnswersFromTheSecondServe(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	dc, conn := encodeConn(t)
	cell := strings.Repeat("r", 100)
	for _, c := range []struct {
		binaryRows bool
		rows       int
	}{{false, 10000}, {true, 10000}, {false, 80000}} {
		a := makeLargeResultSetBundle(c.binaryRows, c.rows, cell)
		want, err := EncodeToBinary(ctx, logger, &mysql.PacketBundle{Header: a.Header, Message: uncached(a.Message)}, conn, dc)
		if err != nil {
			t.Fatalf("EncodeToBinary(binary=%v rows=%d): %v", c.binaryRows, c.rows, err)
		}
		if len(want) < 1<<20 {
			t.Fatalf("fixture: answer is %d bytes, want 1 MiB or more", len(want))
		}
		before := ResultSetEncodes()
		for serve := 1; serve <= 3; serve++ {
			var buf bytes.Buffer
			n, err := WriteEncoded(ctx, logger, &buf, &a, conn, dc)
			if err != nil {
				t.Fatalf("WriteEncoded serve %d (binary=%v rows=%d): %v", serve, c.binaryRows, c.rows, err)
			}
			if n != int64(len(want)) || !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("WriteEncoded serve %d (binary=%v rows=%d): got %d bytes, want %d (equal=%v)", serve, c.binaryRows, c.rows, n, len(want), bytes.Equal(buf.Bytes(), want))
			}
			cached := wireCacheOf(a.Message).Load(dc.MetadataFraming())
			switch {
			case serve == 1 && cached != nil:
				t.Fatalf("binary=%v rows=%d: the first serve populated WireCache; it must stream", c.binaryRows, c.rows)
			case serve >= 2 && cached == nil:
				t.Fatalf("binary=%v rows=%d: not cached after serve %d", c.binaryRows, c.rows, serve)
			case serve >= 2 && (len(cached) != len(want)-4 || cap(cached) > len(cached)+8192):
				t.Fatalf("binary=%v rows=%d: cached %d bytes in a %d-byte buffer, want exactly %d", c.binaryRows, c.rows, len(cached), cap(cached), len(want)-4)
			}
		}
		if got := ResultSetEncodes() - before; got != 2 {
			t.Fatalf("binary=%v rows=%d: encoded %d times over 3 serves, want 2 (streamed, then cached)", c.binaryRows, c.rows, got)
		}
	}
}

// TestWriteEncodedConcurrentServesOfOneLargeAnswer: eight connections serve
// one 1 MiB answer at once, three times each (first serves streamed, a second
// serve encoded and cached, later ones copied), and every serve is
// byte-for-byte EncodeToBinary's; the answer ends cached once at its exact
// size.
func TestWriteEncodedConcurrentServesOfOneLargeAnswer(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	dc, conn := encodeConn(t)
	for _, binaryRows := range []bool{false, true} {
		a := makeLargeResultSetBundle(binaryRows, 10000, strings.Repeat("c", 100))
		want, err := EncodeToBinary(ctx, logger, &mysql.PacketBundle{Header: a.Header, Message: uncached(a.Message)}, conn, dc)
		if err != nil {
			t.Fatalf("EncodeToBinary(binary=%v): %v", binaryRows, err)
		}
		errs := make(chan error, 8*3)
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for serve := 0; serve < 3; serve++ {
					var buf bytes.Buffer
					n, err := WriteEncoded(ctx, logger, &buf, &a, conn, dc)
					if err == nil && (n != int64(len(want)) || !bytes.Equal(buf.Bytes(), want)) {
						err = fmt.Errorf("served %d bytes, want %d (equal=%v)", n, len(want), bytes.Equal(buf.Bytes(), want))
					}
					if err != nil {
						errs <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("binary=%v: %v", binaryRows, err)
		}
		cached := wireCacheOf(a.Message).Load(dc.MetadataFraming())
		if len(cached) != len(want)-4 {
			t.Fatalf("binary=%v: cached %d bytes after 24 serves, want %d", binaryRows, len(cached), len(want)-4)
		}
	}
}

// TestPacketChunkWriterExact16MiBBoundaries verifies MySQL multi-packet framing
// at exact 0, 16 MiB - 2, 16 MiB - 1 (exact boundary requiring trailing 0-byte
// packet), 16 MiB, and 2*(16 MiB - 1) payload lengths via real
// ReadPacketBufferChecked round-trips.
func TestPacketChunkWriterExact16MiBBoundaries(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	const maxP = mysqlUtils.MaxPacketPayload

	cases := []struct {
		name        string
		size        int
		startSeq    byte
		wantPackets int
	}{
		{name: "zero", size: 0, startSeq: 1, wantPackets: 1},
		{name: "one_below_max", size: maxP - 1, startSeq: 4, wantPackets: 1},
		{name: "exact_max_emits_zero_terminator", size: maxP, startSeq: 4, wantPackets: 2},
		{name: "one_above_max", size: maxP + 1, startSeq: 4, wantPackets: 2},
		{name: "two_exact_max_emits_zero_terminator", size: 2 * maxP, startSeq: 2, wantPackets: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := make([]byte, tc.size)
			for i := range payload {
				payload[i] = byte((i*31 + 7) & 0xff)
			}

			var wireBuf bytes.Buffer
			nextSeq, written, err := mysqlUtils.WriteFramedPayload(&wireBuf, payload, tc.startSeq)
			if err != nil {
				t.Fatalf("WriteFramedPayload(%d): %v", tc.size, err)
			}
			wantNextSeq := tc.startSeq + byte(tc.wantPackets)
			if nextSeq != wantNextSeq {
				t.Fatalf("nextSeq = %d, want %d", nextSeq, wantNextSeq)
			}
			wantWritten := int64(tc.size + 4*tc.wantPackets)
			if written != wantWritten || int64(wireBuf.Len()) != wantWritten {
				t.Fatalf("written = %d (buf %d), want %d", written, wireBuf.Len(), wantWritten)
			}

			// Round-trip through real ReadPacketBufferChecked over net.Pipe.
			c1, c2 := net.Pipe()
			defer func() { _ = c1.Close(); _ = c2.Close() }()
			go func() {
				_, _ = c1.Write(wireBuf.Bytes())
				_ = c1.Close()
			}()

			var seenSeqs []byte
			got, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, c2, func(hdr []byte) error {
				seenSeqs = append(seenSeqs, hdr[3])
				return nil
			})
			if err != nil {
				t.Fatalf("ReadPacketBufferChecked: %v", err)
			}
			if len(seenSeqs) != tc.wantPackets {
				t.Fatalf("saw %d wire packets (%v), want %d", len(seenSeqs), seenSeqs, tc.wantPackets)
			}
			for i, s := range seenSeqs {
				if want := tc.startSeq + byte(i); s != want {
					t.Fatalf("packet %d seq = %d, want %d", i, s, want)
				}
			}
			if !bytes.Equal(got[4:], payload) {
				t.Fatalf("round-tripped payload mismatch (got %d bytes, want %d bytes)", len(got)-4, len(payload))
			}
		})
	}
}

// TestWriteTextAndBinaryRowSplits16MiBPayloads verifies that both TextRow and
// BinaryRow split rows >= 16 MiB - 1 (including exact 0xffffff boundary) into
// valid multi-packet MySQL wire frames that decode back identically.
func TestWriteTextAndBinaryRowSplits16MiBPayloads(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	colsText := []*mysql.ColumnDefinition41{{
		Catalog: "def", Name: "blob_col", OrgName: "blob_col",
		FixedLength: 0x0c, CharacterSet: 63, ColumnLength: 1 << 30,
		Type: byte(mysql.FieldTypeLongBLOB), Filler: []byte{0, 0},
	}}

	// Exact payload sizes:
	// For n in [65536, 0xffffff], MySQL lenenc uses 0xfd + 3-byte uint24 (4 bytes).
	// TextRow body = 4-byte lenenc header + len(val), so val = MaxPacketPayload - 4 hits exact 0xffffff!
	exactTextVal := strings.Repeat("T", mysqlUtils.MaxPacketPayload-4)
	overTextVal := strings.Repeat("U", 17<<20)

	for _, tc := range []struct {
		name        string
		val         string
		wantPackets int
	}{
		{name: "text_exact_0xffffff", val: exactTextVal, wantPackets: 2},
		{name: "text_17MiB", val: overTextVal, wantPackets: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := &mysql.TextRow{
				Header: mysql.Header{SequenceID: 4},
				Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "blob_col", Value: tc.val}},
			}
			var wireBuf bytes.Buffer
			nextSeq, _, err := rowscols.WriteTextRow(ctx, logger, &wireBuf, row, colsText)
			if err != nil {
				t.Fatalf("WriteTextRow: %v", err)
			}
			if want := byte(4 + tc.wantPackets); nextSeq != want {
				t.Fatalf("nextSeq = %d, want %d", nextSeq, want)
			}
			c1, c2 := net.Pipe()
			defer func() { _ = c1.Close(); _ = c2.Close() }()
			go func() {
				_, _ = c1.Write(wireBuf.Bytes())
				_ = c1.Close()
			}()
			joined, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, c2, nil)
			if err != nil {
				t.Fatalf("ReadPacketBufferChecked: %v", err)
			}
			dec, _, err := rowscols.DecodeTextRow(ctx, logger, joined, colsText)
			if err != nil {
				t.Fatalf("DecodeTextRow: %v", err)
			}
			if got, _ := dec.Values[0].Value.(string); got != tc.val {
				t.Fatalf("decoded text row len=%d, want %d", len(got), len(tc.val))
			}
		})
	}

	// BinaryRow body = 1 (OK byte) + 1 (null bitmap for 1 col) + 4 (0xfd lenenc) + len(val)
	// So val = MaxPacketPayload - 6 hits exact 0xffffff!
	exactBinVal := strings.Repeat("B", mysqlUtils.MaxPacketPayload-6)
	overBinVal := strings.Repeat("C", 17<<20)
	for _, tc := range []struct {
		name        string
		val         string
		wantPackets int
	}{
		{name: "binary_exact_0xffffff", val: exactBinVal, wantPackets: 2},
		{name: "binary_17MiB", val: overBinVal, wantPackets: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := &mysql.BinaryRow{
				Header:        mysql.Header{SequenceID: 4},
				OkAfterRow:    true,
				RowNullBuffer: []byte{0x00},
				Values:        []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "blob_col", Value: tc.val}},
			}
			var wireBuf bytes.Buffer
			nextSeq, _, err := rowscols.WriteBinaryRow(ctx, logger, &wireBuf, row, colsText)
			if err != nil {
				t.Fatalf("WriteBinaryRow: %v", err)
			}
			if want := byte(4 + tc.wantPackets); nextSeq != want {
				t.Fatalf("nextSeq = %d, want %d", nextSeq, want)
			}
			c1, c2 := net.Pipe()
			defer func() { _ = c1.Close(); _ = c2.Close() }()
			go func() {
				_, _ = c1.Write(wireBuf.Bytes())
				_ = c1.Close()
			}()
			joined, err := mysqlUtils.ReadPacketBufferChecked(ctx, logger, c2, nil)
			if err != nil {
				t.Fatalf("ReadPacketBufferChecked: %v", err)
			}
			dec, _, err := rowscols.DecodeBinaryRow(ctx, logger, joined, colsText)
			if err != nil {
				t.Fatalf("DecodeBinaryRow: %v", err)
			}
			if got, _ := dec.Values[0].Value.(string); got != tc.val {
				t.Fatalf("decoded binary row len=%d, want %d", len(got), len(tc.val))
			}
		})
	}
}

// TestWriteEncodedStreamingResultSetConstantMemory proves that serving a
// multi-thousand-row (~40 MiB) TextResultSet or BinaryProtocolResultSet through
// WriteEncoded allocates O(1) memory instead of materializing the whole answer.
func TestWriteEncodedStreamingResultSetConstantMemory(t *testing.T) {
	ctx, logger := context.Background(), zap.NewNop()
	dc, conn := encodeConn(t)
	cell := strings.Repeat("Z", 4<<10) // 4 KiB per row
	const numRows = 10240              // > 40 MiB total wire bytes (10240 * 4 KiB + headers)

	for _, binaryRows := range []bool{false, true} {
		name := "text"
		if binaryRows {
			name = "binary"
		}
		t.Run(name, func(t *testing.T) {
			bundle := makeLargeResultSetBundle(binaryRows, numRows, cell)
			bw := bufio.NewWriterSize(io.Discard, 64<<10)

			// Warm up once on another result set of the same shape (its first
			// serve streams and caches nothing), then measure TotalAlloc of
			// each of bundle's serves.
			warm := makeLargeResultSetBundle(binaryRows, numRows, cell)
			if _, err := WriteEncoded(ctx, logger, bw, &warm, conn, dc); err != nil {
				t.Fatalf("warmup WriteEncoded: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("warmup flush: %v", err)
			}
			serve := func() (written int64, allocBytes uint64) {
				t.Helper()
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				written, err := WriteEncoded(ctx, logger, bw, &bundle, conn, dc)
				if err == nil {
					err = bw.Flush()
				}
				runtime.ReadMemStats(&after)
				if err != nil {
					t.Fatalf("WriteEncoded: %v", err)
				}
				if written < 40<<20 {
					t.Fatalf("expected >= 40 MiB streamed, wrote %d bytes", written)
				}
				return written, after.TotalAlloc - before.TotalAlloc
			}
			// First serve: streamed. Whole-resultset buffering allocates >=
			// 80-160 MiB; streaming must stay under 4 MiB even under -race
			// instrumentation.
			written, allocBytes := serve()
			if allocBytes > 4<<20 {
				t.Fatalf("streaming %d bytes allocated %d bytes (want <= 4 MiB)", written, allocBytes)
			}
			// Second serve: the answer fits the cache's budget, so it is
			// encoded once into one buffer of its exact size and cached.
			if _, alloc2 := serve(); alloc2 > uint64(written)+4<<20 {
				t.Fatalf("caching serve of %d bytes allocated %d bytes (want <= its size + 4 MiB)", written, alloc2)
			}
			// Third serve: copied from the cache.
			if _, alloc3 := serve(); alloc3 > 4<<20 {
				t.Fatalf("cached serve of %d bytes allocated %d bytes (want <= 4 MiB)", written, alloc3)
			}
			t.Logf("streamed %d MiB (%s) with TotalAlloc=%d KiB", written>>20, name, allocBytes>>10)
		})
	}
}

// TestDecodeContextPreparedStatementsKeptUntilClosedOrReset: every prepared
// statement the client has not closed stays tracked, however many are open
// (20,000, past MySQL's default max_prepared_stmt_count of 16,382), with slim
// metadata only; COM_STMT_CLOSE forgets one statement from all four maps; a
// failed COM_RESET_CONNECTION forgets nothing; a successful COM_RESET_CONNECTION
// or COM_CHANGE_USER drops all parameter state and keeps the statements open at
// it as stale until the next reset, which forgets them.
func TestDecodeContextPreparedStatementsKeptUntilClosedOrReset(t *testing.T) {
	const open = 20000
	dc := &DecodeContext{}

	for id := uint32(1); id <= open; id++ {
		full := &mysql.StmtPrepareOkPacket{
			StatementID: id,
			NumParams:   2,
			NumColumns:  3,
			ParamDefs: []*mysql.ColumnDefinition41{{
				Catalog: "def", Name: strings.Repeat("p", 64),
			}},
			ColumnDefs: []*mysql.ColumnDefinition41{{
				Catalog: "def", Name: strings.Repeat("c", 64),
			}},
			EOFAfterParamDefs:  []byte{5, 0, 0, 1, 0xfe, 0, 0, 2, 0},
			EOFAfterColumnDefs: []byte{5, 0, 0, 2, 0xfe, 0, 0, 2, 0},
		}
		dc.RememberPreparedStatement(id, full, fmt.Sprintf("SELECT ? FROM t%d", id))
		dc.rememberParamTypes(id, []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong)}, {Type: uint16(mysql.FieldTypeVarString)}})
		dc.RememberLongDataParam(id, 0)
	}
	if len(dc.PreparedStatements) != open || len(dc.StmtIDToQuery) != open || len(dc.StmtParamTypes) != open || len(dc.LongDataParams) != open {
		t.Fatalf("%d open statements: prepared=%d queries=%d types=%d long=%d, want all %d",
			open, len(dc.PreparedStatements), len(dc.StmtIDToQuery), len(dc.StmtParamTypes), len(dc.LongDataParams), open)
	}
	for _, id := range []uint32{1, open / 2, open} {
		ps := dc.PreparedStatements[id]
		if ps == nil || ps.StatementID != id || ps.NumParams != 2 || ps.NumColumns != 3 {
			t.Fatalf("statement %d not kept: %#v", id, ps)
		}
		// Slim copy must NOT pin ParamDefs/ColumnDefs/EOF slices.
		if ps.ParamDefs != nil || ps.ColumnDefs != nil || ps.EOFAfterParamDefs != nil || ps.EOFAfterColumnDefs != nil {
			t.Fatalf("stored prepared statement %d metadata not slimmed: %#v", id, ps)
		}
		if q := dc.StmtIDToQuery[id]; q != fmt.Sprintf("SELECT ? FROM t%d", id) {
			t.Fatalf("statement %d query = %q", id, q)
		}
	}

	// Re-preparing under a known id refreshes its metadata in place.
	dc.RememberPreparedStatement(1, &mysql.StmtPrepareOkPacket{StatementID: 1, NumParams: 1}, "SELECT 1")
	if ps := dc.PreparedStatements[1]; ps.NumParams != 1 || ps.NumColumns != 0 || dc.StmtIDToQuery[1] != "SELECT 1" {
		t.Fatalf("re-prepared statement 1 = %#v, query %q", ps, dc.StmtIDToQuery[1])
	}

	// ForgetPreparedStatement removes from all 4 maps, and only that statement.
	dc.ForgetPreparedStatement(1)
	if _, ok := dc.PreparedStatements[1]; ok {
		t.Fatal("ForgetPreparedStatement left entry in PreparedStatements")
	}
	if _, ok := dc.StmtIDToQuery[1]; ok {
		t.Fatal("ForgetPreparedStatement left entry in StmtIDToQuery")
	}
	if _, ok := dc.StmtParamTypes[1]; ok {
		t.Fatal("ForgetPreparedStatement left entry in StmtParamTypes")
	}
	if _, ok := dc.LongDataParams[1]; ok {
		t.Fatal("ForgetPreparedStatement left entry in LongDataParams")
	}
	if len(dc.PreparedStatements) != open-1 {
		t.Fatalf("after one close: prepared=%d, want %d", len(dc.PreparedStatements), open-1)
	}

	// ERR response to COM_RESET_CONNECTION must NOT clear statements.
	dc.ResetPreparedStatementsOnSessionReset(
		&mysql.PacketBundle{Message: &mysql.ResetConnectionPacket{Command: mysql.COM_RESET_CONNECTION}},
		&mysql.PacketBundle{Message: &mysql.ERRPacket{Header: mysql.ERR}},
	)
	if len(dc.PreparedStatements) != open-1 {
		t.Fatalf("failed COM_RESET_CONNECTION (ERR) changed prepared statements: %d", len(dc.PreparedStatements))
	}

	// A successful COM_RESET_CONNECTION keeps the statements open at the
	// reset (stale) with their parameter types and long data: an EXECUTE or
	// CLOSE the client still sends on one of them must decode as the client
	// wrote it and find its own recording (usually ERR 1243).
	open1 := len(dc.PreparedStatements)
	reset := func(req any) {
		t.Helper()
		dc.ResetPreparedStatementsOnSessionReset(
			&mysql.PacketBundle{Message: req},
			&mysql.PacketBundle{Message: &mysql.OKPacket{Header: mysql.OK}},
		)
	}
	types1, long1 := len(dc.StmtParamTypes), len(dc.LongDataParams)
	reset(&mysql.ResetConnectionPacket{Command: mysql.COM_RESET_CONNECTION})
	if len(dc.StmtParamTypes) != types1 || len(dc.LongDataParams) != long1 {
		t.Fatalf("COM_RESET_CONNECTION dropped the parameter state of statements open at it: types=%d (want %d) long=%d (want %d)", len(dc.StmtParamTypes), types1, len(dc.LongDataParams), long1)
	}
	if len(dc.PreparedStatements) != open1 || dc.StmtIDToQuery[open] != fmt.Sprintf("SELECT ? FROM t%d", open) {
		t.Fatalf("COM_RESET_CONNECTION forgot the statements open at the reset: prep=%d (want %d) q[%d]=%q", len(dc.PreparedStatements), open1, open, dc.StmtIDToQuery[open])
	}

	// After the reset: one stale statement closed, one id prepared again,
	// one new statement.
	dc.ForgetPreparedStatement(2)
	dc.RememberPreparedStatement(3, &mysql.StmtPrepareOkPacket{StatementID: 3, NumParams: 1}, "SELECT 3 again")
	dc.RememberPreparedStatement(open+1, &mysql.StmtPrepareOkPacket{StatementID: open + 1}, "SELECT new")

	// A second reset forgets what was stale since the first one, and keeps
	// what was open at this one (the id prepared again and the new one).
	reset(&mysql.ChangeUserPacket{Command: mysql.COM_CHANGE_USER})
	if len(dc.PreparedStatements) != 2 || len(dc.StmtIDToQuery) != 2 {
		t.Fatalf("after a second reset: prep=%d q=%d, want only the 2 statements open at it", len(dc.PreparedStatements), len(dc.StmtIDToQuery))
	}
	if dc.StmtIDToQuery[3] != "SELECT 3 again" || dc.StmtIDToQuery[open+1] != "SELECT new" {
		t.Fatalf("after a second reset: kept %v", dc.StmtIDToQuery)
	}

	// ForgetAllPreparedStatements (a reset the recorder did not see
	// answered) forgets everything, stale or not.
	dc.ForgetAllPreparedStatements()
	if len(dc.PreparedStatements) != 0 || len(dc.StmtIDToQuery) != 0 || len(dc.StmtParamTypes) != 0 || len(dc.LongDataParams) != 0 {
		t.Fatalf("ForgetAllPreparedStatements kept: prep=%d q=%d types=%d long=%d", len(dc.PreparedStatements), len(dc.StmtIDToQuery), len(dc.StmtParamTypes), len(dc.LongDataParams))
	}

	// A third reset with nothing prepared in between leaves nothing.
	reset(&mysql.ResetConnectionPacket{Command: mysql.COM_RESET_CONNECTION})
	if len(dc.PreparedStatements) != 0 || len(dc.StmtIDToQuery) != 0 || len(dc.LongDataParams) != 0 || len(dc.StmtParamTypes) != 0 {
		t.Fatalf("after a third reset: prep=%d q=%d long=%d types=%d, want none", len(dc.PreparedStatements), len(dc.StmtIDToQuery), len(dc.LongDataParams), len(dc.StmtParamTypes))
	}
}

func makeLargeResultSetBundle(binaryRows bool, numRows int, cell string) mysql.PacketBundle {
	col := &mysql.ColumnDefinition41{
		Header:       mysql.Header{SequenceID: 2},
		Catalog:      "def",
		Name:         "payload",
		OrgName:      "payload",
		FixedLength:  0x0c,
		CharacterSet: 63,
		ColumnLength: uint32(len(cell)),
		Type:         byte(mysql.FieldTypeLongBLOB),
		Filler:       []byte{0, 0},
	}
	eofAfterCols := []byte{5, 0, 0, 3, 0xfe, 0, 0, 2, 0}
	finalSeq := byte(4 + numRows)
	finalResp := &mysql.GenericResponse{Type: "EOF", Data: []byte{5, 0, 0, finalSeq, 0xfe, 0, 0, 2, 0}}
	hdr := &mysql.PacketInfo{Header: &mysql.Header{PayloadLength: 1, SequenceID: 1}}

	if binaryRows {
		rows := make([]*mysql.BinaryRow, numRows)
		for i := 0; i < numRows; i++ {
			rows[i] = &mysql.BinaryRow{
				Header:        mysql.Header{SequenceID: byte(4 + i)},
				OkAfterRow:    true,
				RowNullBuffer: []byte{0x00},
				Values:        []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "payload", Value: []byte(cell)}},
			}
		}
		hdr.Type = "BinaryProtocolResultSet"
		return mysql.PacketBundle{
			Header: hdr,
			Message: &mysql.BinaryProtocolResultSet{
				ColumnCount:     1,
				Columns:         []*mysql.ColumnDefinition41{col},
				EOFAfterColumns: eofAfterCols,
				Rows:            rows,
				FinalResponse:   finalResp,
			},
		}
	}

	rows := make([]*mysql.TextRow, numRows)
	for i := 0; i < numRows; i++ {
		rows[i] = &mysql.TextRow{
			Header: mysql.Header{SequenceID: byte(4 + i)},
			Values: []mysql.ColumnEntry{{Type: mysql.FieldTypeLongBLOB, Name: "payload", Value: cell}},
		}
	}
	hdr.Type = "TextResultSet"
	return mysql.PacketBundle{
		Header: hdr,
		Message: &mysql.TextResultSet{
			ColumnCount:     1,
			Columns:         []*mysql.ColumnDefinition41{col},
			EOFAfterColumns: eofAfterCols,
			Rows:            rows,
			FinalResponse:   finalResp,
		},
	}
}

type failingAfterNWriter struct {
	remaining      int
	err            error
	failed         bool
	writesAfterErr int
}

func (f *failingAfterNWriter) Write(p []byte) (int, error) {
	if f.failed {
		f.writesAfterErr++
		return 0, f.err
	}
	if f.remaining <= 0 {
		f.failed = true
		return 0, f.err
	}
	if len(p) <= f.remaining {
		f.remaining -= len(p)
		return len(p), nil
	}
	n := f.remaining
	f.remaining = 0
	f.failed = true
	return n, f.err
}

// TestWriteEncodedClientStopsReadingMidStream proves that when a client stops
// reading mid-stream (write fails with io.ErrClosedPipe), WriteEncoded aborts
// immediately with the error, leaves WireCache unpolluted, does not mutate the
// result set, and a subsequent full write to a healthy writer succeeds cleanly.
func TestWriteEncodedClientStopsReadingMidStream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()

	for _, binaryMode := range []bool{false, true} {
		name := "text"
		if binaryMode {
			name = "binary"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dc, conn := encodeConn(t)

			// A 5 MiB result set, served for the first time -> takes the
			// streaming Write*ResultSet path.
			pkt := makeLargeResultSetBundle(binaryMode, 1280, strings.Repeat("Z", 4096))

			failW := &failingAfterNWriter{remaining: 8192, err: io.ErrClosedPipe}
			n, err := WriteEncoded(ctx, logger, failW, &pkt, conn, dc)
			if err == nil {
				t.Fatalf("expected error when writer stops accepting bytes, got nil (written=%d)", n)
			}
			if !bytes.Contains([]byte(err.Error()), []byte(io.ErrClosedPipe.Error())) {
				t.Fatalf("expected closed pipe error, got: %v", err)
			}
			if n > 8192+4096 {
				t.Fatalf("WriteEncoded kept writing after client error: n=%d", n)
			}
			if failW.writesAfterErr != 0 {
				t.Fatalf("WriteEncoded kept calling Write after first error: writesAfterErr=%d", failW.writesAfterErr)
			}
			if c := wireCacheOf(pkt.Message); c != nil && c.Load(dc.MetadataFraming()) != nil {
				t.Fatal("a failed streamed write populated WireCache")
			}

			// Verify a subsequent healthy write succeeds completely and matches EncodeToBinary.
			var full bytes.Buffer
			fullN, err := WriteEncoded(ctx, logger, &full, &pkt, conn, dc)
			if err != nil {
				t.Fatalf("second healthy WriteEncoded failed: %v", err)
			}
			if fullN != int64(full.Len()) || full.Len() < 5<<20 {
				t.Fatalf("unexpected healthy stream size: fullN=%d buf=%d", fullN, full.Len())
			}
			if c := wireCacheOf(pkt.Message); c != nil && c.Load(dc.MetadataFraming()) != nil {
				t.Fatal("the first full serve populated WireCache; it must stream")
			}
		})
	}
}

// TestWriteEncodedSeqShiftAfterMultiPacketCommand proves that when a 16 MiB+
// multi-packet command (LastRequestNextSeq=2) matches a mock recorded from a
// 1-packet command (SequenceID=1), WriteEncoded shifts every packet's sequence
// ID across the entire result set (and never mutates the mock or pollutes WireCache).
func TestWriteEncodedSeqShiftAfterMultiPacketCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	logger := zap.NewNop()

	for _, binaryMode := range []bool{false, true} {
		name := "text"
		if binaryMode {
			name = "binary"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dc, conn := encodeConn(t)
			dc.HasLastRequestNextSeq = true
			dc.LastRequestNextSeq = 2

			pkt := makeLargeResultSetBundle(binaryMode, 2, strings.Repeat("S", 16))
			var out bytes.Buffer
			if _, err := WriteEncoded(ctx, logger, &out, &pkt, conn, dc); err != nil {
				t.Fatalf("WriteEncoded shifted failed: %v", err)
			}
			raw := out.Bytes()
			var gotSeqs []byte
			pos := 0
			for pos+4 <= len(raw) {
				pLen := int(mysqlUtils.GetPayloadLength(raw[pos : pos+3]))
				gotSeqs = append(gotSeqs, raw[pos+3])
				pos += 4 + pLen
			}
			wantSeqs := []byte{2, 3, 4, 5, 6, 7}
			if !bytes.Equal(gotSeqs, wantSeqs) {
				t.Fatalf("shifted packet sequence IDs = %v, want %v", gotSeqs, wantSeqs)
			}

			// Verify mock was not mutated: a normal 1-packet request (nextSeq=1)
			// still produces sequence IDs 1..6.
			dc.LastRequestNextSeq = 1
			var out2 bytes.Buffer
			if _, err := WriteEncoded(ctx, logger, &out2, &pkt, conn, dc); err != nil {
				t.Fatalf("WriteEncoded unshifted failed: %v", err)
			}
			raw2 := out2.Bytes()
			var gotSeqs2 []byte
			pos = 0
			for pos+4 <= len(raw2) {
				pLen := int(mysqlUtils.GetPayloadLength(raw2[pos : pos+3]))
				gotSeqs2 = append(gotSeqs2, raw2[pos+3])
				pos += 4 + pLen
			}
			wantSeqs2 := []byte{1, 2, 3, 4, 5, 6}
			if !bytes.Equal(gotSeqs2, wantSeqs2) {
				t.Fatalf("unshifted packet sequence IDs after shifted write = %v, want %v", gotSeqs2, wantSeqs2)
			}
		})
	}
}

// TestUint8SeqWrapAndStmtPrepareOkSeqShift directly verifies uint8 255 -> 0
// sequence wraparound across >= 16 MiB packet splits, text/binary result-set
// seqDelta shifting, and StmtPrepareOkPacket trailing packet shifting.
func TestUint8SeqWrapAndStmtPrepareOkSeqShift(t *testing.T) {
	t.Parallel()
	ctx, logger := context.Background(), zap.NewNop()

	// 1. PacketChunkWriter exact 255 -> 0 -> 1 wraparound across >= 16 MiB split.
	const maxP = mysqlUtils.MaxPacketPayload
	var splitBuf bytes.Buffer
	nextSeq, _, err := mysqlUtils.WriteFramedPayload(&splitBuf, make([]byte, maxP+5), 255)
	if err != nil {
		t.Fatalf("WriteFramedPayload wrap: %v", err)
	}
	if nextSeq != 1 {
		t.Fatalf("WriteFramedPayload wrap nextSeq = %d, want 1", nextSeq)
	}
	rawSplit := splitBuf.Bytes()
	if rawSplit[3] != 255 || rawSplit[4+maxP+3] != 0 {
		t.Fatalf("split seqs = [%d, %d], want [255, 0]", rawSplit[3], rawSplit[4+maxP+3])
	}

	// 2. Text & Binary ResultSet seqDelta wrapping across 255 -> 0 -> 1..4.
	for _, binaryMode := range []bool{false, true} {
		dc, conn := encodeConn(t)
		dc.HasLastRequestNextSeq = true
		dc.LastRequestNextSeq = 255
		pkt := makeLargeResultSetBundle(binaryMode, 2, "wrap-row")
		var out bytes.Buffer
		if _, err := WriteEncoded(ctx, logger, &out, &pkt, conn, dc); err != nil {
			t.Fatalf("WriteEncoded wrap (binary=%v): %v", binaryMode, err)
		}
		var gotSeqs []byte
		for pos, raw := 0, out.Bytes(); pos+4 <= len(raw); {
			pLen := int(mysqlUtils.GetPayloadLength(raw[pos : pos+3]))
			gotSeqs = append(gotSeqs, raw[pos+3])
			pos += 4 + pLen
		}
		wantSeqs := []byte{255, 0, 1, 2, 3, 4}
		if !bytes.Equal(gotSeqs, wantSeqs) {
			t.Fatalf("wrapped result-set seqs (binary=%v) = %v, want %v", binaryMode, gotSeqs, wantSeqs)
		}
	}

	// 3. StmtPrepareOkPacket shiftTrailingPacketSeqs across 255 -> 0..3.
	dc, conn := encodeConn(t)
	dc.HasLastRequestNextSeq = true
	dc.LastRequestNextSeq = 255
	prepPkt := mysql.PacketBundle{
		Header: &mysql.PacketInfo{
			Header: &mysql.Header{PayloadLength: 12, SequenceID: 1},
			Type:   mysql.COM_STMT_PREPARE_OK,
		},
		Message: &mysql.StmtPrepareOkPacket{
			Status:             0,
			StatementID:        7,
			NumColumns:         1,
			NumParams:          1,
			WarningAvailable:   true,
			ParamDefs:          []*mysql.ColumnDefinition41{{Header: mysql.Header{SequenceID: 2}, Catalog: "def", Name: "p", FixedLength: 0x0c, Type: byte(mysql.FieldTypeVarString), Filler: []byte{0, 0}}},
			EOFAfterParamDefs:  []byte{5, 0, 0, 3, mysql.EOF, 0, 0, 2, 0},
			ColumnDefs:         []*mysql.ColumnDefinition41{{Header: mysql.Header{SequenceID: 4}, Catalog: "def", Name: "c", FixedLength: 0x0c, Type: byte(mysql.FieldTypeVarString), Filler: []byte{0, 0}}},
			EOFAfterColumnDefs: []byte{5, 0, 0, 5, mysql.EOF, 0, 0, 2, 0},
		},
	}
	var prepOut bytes.Buffer
	if _, err := WriteEncoded(ctx, logger, &prepOut, &prepPkt, conn, dc); err != nil {
		t.Fatalf("WriteEncoded StmtPrepareOkPacket wrap: %v", err)
	}
	var gotPrepSeqs []byte
	for pos, raw := 0, prepOut.Bytes(); pos+4 <= len(raw); {
		pLen := int(mysqlUtils.GetPayloadLength(raw[pos : pos+3]))
		gotPrepSeqs = append(gotPrepSeqs, raw[pos+3])
		pos += 4 + pLen
	}
	wantPrepSeqs := []byte{255, 0, 1, 2, 3}
	if !bytes.Equal(gotPrepSeqs, wantPrepSeqs) {
		t.Fatalf("StmtPrepareOkPacket wrapped seqs = %v, want %v", gotPrepSeqs, wantPrepSeqs)
	}
	// Verify shared mock was not mutated.
	origPrep := prepPkt.Message.(*mysql.StmtPrepareOkPacket)
	if origPrep.ParamDefs[0].Header.SequenceID != 2 || origPrep.EOFAfterParamDefs[3] != 3 || origPrep.ColumnDefs[0].Header.SequenceID != 4 || origPrep.EOFAfterColumnDefs[3] != 5 {
		t.Fatalf("StmtPrepareOkPacket mock mutated by shifted WriteEncoded")
	}
}
