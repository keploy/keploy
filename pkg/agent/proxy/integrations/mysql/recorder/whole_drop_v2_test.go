package recorder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	connphase "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire/phase/conn"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestRecordV2_WholeResponseDropped verifies that dropping a whole single-recv
// response (such as an 11-byte OK or a complete SELECT result set) fails closed
// with zero mis-paired mocks instead of silently shifting every later exchange.
func TestRecordV2_WholeResponseDropped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		drop           int
		wantQueryMocks int
	}{
		{"SET-autocommit-0-then-SELECT", 0, 0},
		{"SELECT-then-SELECT-identical-shape", 1, 1},
		{"commit-then-SET-then-SET-then-SELECT", 7, 7},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			xs := kitTraffic(t, []int{7, 8}, false)
			xs[tc.drop].reply = nil
			client, server := onTheWire(xs, 16384)
			rec := recordChunks(t, client, server, true, time.Minute)
			if w := wrongMocks(t, rec.mocks); len(w) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
			}
			requireFramingLost(t, rec)
			if got := queryMocks(rec.mocks); got != tc.wantQueryMocks {
				t.Fatalf("queryMocks = %d, want %d (only the healthy exchanges before drop)", got, tc.wantQueryMocks)
			}
		})
	}
}

// selectOnlyTraffic builds n distinct SELECT exchanges whose replies are
// identical in shape (1 column, 1 row carrying the query index) so no
// protocol-shape heuristic can tell a shifted pairing from a valid one.
func selectOnlyTraffic(t *testing.T, n int) ([]exchange, func([]*models.Mock) []string) {
	t.Helper()
	col := columnPayload(t, &mysql.ColumnDefinition41{
		Catalog: "def", Name: "v", OrgName: "v", FixedLength: 0x0c,
		CharacterSet: 0x2e, ColumnLength: 32, Type: byte(mysql.FieldTypeVarString),
	})
	xs := make([]exchange, n)
	for i := 0; i < n; i++ {
		q := fmt.Sprintf("SELECT %d AS v", i)
		xs[i] = exchange{
			command: cannedCOMQuery(t, 0, q),
			reply:   resultSet(false, [][]byte{col}, [][]byte{textRowPayload(strconv.Itoa(i))}),
		}
	}
	checkWrong := func(mocks []*models.Mock) []string {
		var bad []string
		for _, m := range mocks {
			if m.Name == "config" || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
				continue
			}
			qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
			if !ok {
				continue
			}
			rs, ok := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
			if !ok || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 1 {
				bad = append(bad, fmt.Sprintf("%q recorded non-1-row reply %T", qp.Query, m.Spec.MySQLResponses[0].Message))
				continue
			}
			var want int
			if _, err := fmt.Sscanf(qp.Query, "SELECT %d AS v", &want); err == nil {
				got := fmt.Sprint(rs.Rows[0].Values[0].Value)
				if got != strconv.Itoa(want) {
					bad = append(bad, fmt.Sprintf("%q recorded row %q, want %d", qp.Query, got, want))
				}
			}
		}
		return bad
	}
	return xs, checkWrong
}

// requireWholeDropStopped asserts that RecordV2 failed closed with
// ErrFramingLost, stamped the stop, and left out at least one exchange
// (for fixtures whose queries are not kitTraffic's).
func requireWholeDropStopped(t *testing.T, rec recording) {
	t.Helper()
	if !rec.returned || !errors.Is(rec.err, ErrFramingLost) {
		t.Fatalf("RecordV2 returned=%v err=%v, want ErrFramingLost", rec.returned, rec.err)
	}
	if rec.stops != 1 {
		t.Fatalf("stops = %d, want 1", rec.stops)
	}
	if rec.leftOut.count() < 1 {
		t.Fatalf("leftOut = %d, want >= 1", rec.leftOut.count())
	}
}

// TestRecordV2_WholeResponseDropped_IdenticalShapeSelects proves that even when
// every query and response has an identical shape (SELECT -> 1-row result set),
// capture-order overlap detection catches a dropped whole response at EOF and
// discards every shifted mock.
func TestRecordV2_WholeResponseDropped_IdenticalShapeSelects(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 12)
	xs[2].reply = nil
	client, server := onTheWire(xs, 16384)
	rec := recordChunks(t, client, server, true, time.Minute)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 2 {
		t.Fatalf("queryMocks = %d, want 2 (only the 2 healthy SELECTs before drop)", got)
	}
}

// TestRecordV2_WholeResponseDropped_IdenticalShapeOKs proves that a pure-OK
// write stream (INSERTs returning OK with distinct affected_rows) fails closed
// with zero shifted mocks when one OK is dropped whole.
func TestRecordV2_WholeResponseDropped_IdenticalShapeOKs(t *testing.T) {
	t.Parallel()
	xs := make([]exchange, 10)
	for i := range xs {
		xs[i] = exchange{
			command: cannedCOMQuery(t, 0, fmt.Sprintf("INSERT INTO items VALUES (%d)", i+1)),
			reply:   [][]byte{okResponseWithAffectedRows(1, byte(i+1))},
		}
	}
	xs[3].reply = nil
	client, server := onTheWire(xs, 16384)
	rec := recordChunks(t, client, server, true, time.Minute)
	for _, m := range rec.mocks {
		if m.Name == "config" || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
			continue
		}
		qp, _ := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
		okPkt, _ := m.Spec.MySQLResponses[0].Message.(*mysql.OKPacket)
		if qp == nil || okPkt == nil {
			continue
		}
		var want uint64
		if _, err := fmt.Sscanf(qp.Query, "INSERT INTO items VALUES (%d)", &want); err == nil && okPkt.AffectedRows != want {
			t.Fatalf("wrong mock: %q recorded affectedRows=%d, want %d", qp.Query, okPkt.AffectedRows, want)
		}
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 3 {
		t.Fatalf("queryMocks = %d, want 3 (only healthy INSERTs before drop)", got)
	}
}

// TestRecordV2_WholeResponseDropped_ExceedsPipelineBoundStopsOnOpenConn proves
// that on a long-lived busy connection that never hits EOF and has no shape
// mismatch, a dropped whole response fails closed at maxOverlapHold with
// bounded memory and zero wrong mocks.
func TestRecordV2_WholeResponseDropped_ExceedsPipelineBoundStopsOnOpenConn(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, maxOverlapHold+15)
	xs[2].reply = nil
	client, server := onTheWire(xs, 16384)
	rec := recordChunks(t, client, server, false, 15*time.Second)
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold on an open shifted connection")
	}
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 2 {
		t.Fatalf("queryMocks = %d, want 2", got)
	}
}

// TestRecordV2_WholeResponseDropped_IdleOpenConnNeverEmitsShifted proves that
// when a whole response is dropped and the connection then goes idle (open),
// the shifted exchange stays held (zero wrong mocks) and fails closed on close.
func TestRecordV2_WholeResponseDropped_IdleOpenConnNeverEmitsShifted(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 4)
	xs[1].reply = nil
	client, server := onTheWire(xs, 16384)

	core, _ := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	h := newV2Harness(t)
	h.logger = logger
	h.sess.Logger = logger
	mocksCh := make(chan *models.Mock, 64)
	h.sess.Mocks = mocksCh
	leftOut := &orphanSpans{}
	h.sess.Orphans = leftOut
	h.sess.Mgr = syncMock.New(nil)

	greetingBuf := cannedHandshakeV10(t)
	greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, context.Background(), logger, h.sess) }()

	now := time.Now()
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
	h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}
	for _, c := range client {
		h.clientCh <- c
	}
	for _, s := range server {
		h.destCh <- s
	}

	// Keep the streams open past 4x overlapSettleWindow: the shifted mocks must
	// NEVER be emitted while the connection sits idle.
	time.Sleep(250 * time.Millisecond)
	var got []*models.Mock
	for {
		select {
		case m := <-mocksCh:
			got = append(got, m)
		default:
			goto checkedIdle
		}
	}
checkedIdle:
	if w := checkWrong(got); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s) while idle; first: %s", len(w), w[0])
	}
	if q := queryMocks(got); q != 1 {
		t.Fatalf("while idle: queryMocks = %d, want 1 (only SELECT 0 before drop)", q)
	}

	// Closing the streams must fail closed with ErrFramingLost and still 0 wrong mocks.
	h.closeStreams()
	recErr := <-done
	for {
		select {
		case m := <-mocksCh:
			got = append(got, m)
		default:
			goto drainedIdle
		}
	}
drainedIdle:
	if w := checkWrong(got); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s) after close; first: %s", len(w), w[0])
	}
	if !errors.Is(recErr, ErrFramingLost) {
		t.Fatalf("RecordV2 err = %v, want ErrFramingLost once streams close", recErr)
	}
	if q := queryMocks(got); q != 1 {
		t.Fatalf("after close: queryMocks = %d, want 1", q)
	}
}

// TestRecordV2_WholeResponseDropped_FramingFaultDiscardsHeldShifted proves that
// when COMMIT's OK is dropped, COM_PING gets COMMIT's neighbor OK (held), and
// the next COM_PING reads a SELECT's result set (framing fault while SELECT is
// already captured), the held shifted COMMIT mock is discarded with zero wrong
// mocks.
func TestRecordV2_WholeResponseDropped_FramingFaultDiscardsHeldShifted(t *testing.T) {
	t.Parallel()
	col := columnPayload(t, &mysql.ColumnDefinition41{
		Catalog: "def", Name: "v", OrgName: "v", FixedLength: 0x0c,
		CharacterSet: 0x2e, ColumnLength: 32, Type: byte(mysql.FieldTypeVarString),
	})
	ok1 := okResponseWithAffectedRows(1, 0)
	ok2 := okResponseWithAffectedRows(1, 2)
	xs := []exchange{
		{command: cannedCOMQuery(t, 0, "SELECT 0 AS v"), reply: resultSet(false, [][]byte{col}, [][]byte{textRowPayload("0")})},
		{command: cannedCOMQuery(t, 0, "COMMIT"), reply: nil}, // dropped OK
		{command: wrapPacket([]byte{mysql.COM_PING}, 0), reply: [][]byte{ok2}},
		{command: cannedCOMQuery(t, 0, "SELECT 3 AS v"), reply: resultSet(false, [][]byte{col}, [][]byte{textRowPayload("3")})},
		{command: cannedCOMQuery(t, 0, "COMMIT"), reply: [][]byte{ok1}},
	}
	client, server := onTheWire(xs, 16384)
	rec := recordChunks(t, client, server, true, time.Minute)
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1 (COMMIT shifted with COM_PING OK must be discarded)", got)
	}
}

// TestRecordV2_WholeResponseDropped_WithNoResponseCommands verifies that
// COM_STMT_CLOSE and COM_QUIT interleaved after a dropped whole response never
// prematurely flush shifted mocks.
func TestRecordV2_WholeResponseDropped_WithNoResponseCommands(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 5)
	xs[1].reply = nil
	closeStmt := exchange{command: wrapPacket([]byte{mysql.COM_STMT_CLOSE, 1, 0, 0, 0}, 0)}
	quit := exchange{command: wrapPacket([]byte{mysql.COM_QUIT}, 0)}
	all := []exchange{xs[0], xs[1], closeStmt, xs[2], xs[3], xs[4], quit}
	client, server := onTheWire(all, 16384)
	rec := recordChunks(t, client, server, true, time.Minute)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1", got)
	}
}

// TestRecordV2_WholeResponseDropped_BeforeServerOwnErr verifies that a dropped
// whole response followed by an unasked seq-0 server disconnect ERR discards
// the shifted exchanges instead of treating it as a clean disconnect.
func TestRecordV2_WholeResponseDropped_BeforeServerOwnErr(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 4)
	xs[1].reply = nil
	timeout := wrapPacket(append([]byte{0xff, 0xbf, 0x0f, '#'}, "HY000The client was disconnected by the server because of inactivity."...), 0)
	all := append(xs, exchange{command: wrapPacket([]byte{mysql.COM_PING}, 0), reply: [][]byte{timeout}})
	client, server := onTheWire(all, 16384)
	rec := recordChunks(t, client, server, true, time.Minute)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1", got)
	}
}

// TestRecordV2_WholeResponseDropped_ByteOffsetConnSeq simulates the proxyless
// kernel ConnSeq encoding ((copied_seq << 1) | dir), where healthy exchanges
// have respStart - cmdLast = 2*len(resp) - 1 > 1, verifying both zero false
// positives on healthy idle/closed connections and zero wrong mocks on a drop.
func TestRecordV2_WholeResponseDropped_ByteOffsetConnSeq(t *testing.T) {
	t.Parallel()
	buildProxylessChunks := func(xs []exchange, dropIdx int) (client, server []fakeconn.Chunk) {
		copied := uint32(100) // after handshake
		tick := 0
		at := func() time.Time {
			tick++
			return wireBase.Add(time.Duration(tick) * time.Microsecond)
		}
		for i, x := range xs {
			if len(x.command) > 0 {
				client = append(client, fakeconn.Chunk{
					Dir:     fakeconn.FromClient,
					ConnSeq: (copied << 1) | 1,
					Bytes:   x.command,
					ReadAt:  at(),
				})
			}
			reply := bytes.Join(x.reply, nil)
			if len(reply) > 0 {
				copied += uint32(len(reply))
				if i != dropIdx {
					server = append(server, fakeconn.Chunk{
						Dir:     fakeconn.FromDest,
						ConnSeq: copied << 1,
						Bytes:   reply,
						ReadAt:  at(),
					})
				}
			}
		}
		return client, server
	}

	t.Run("healthy closed", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 6)
		client, server := buildProxylessChunks(xs, -1)
		rec := recordChunks(t, client, server, true, time.Minute)
		if rec.err != nil {
			t.Fatalf("RecordV2 err = %v, want nil", rec.err)
		}
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("wrong mocks: %v", w)
		}
		if got := queryMocks(rec.mocks); got != 6 {
			t.Fatalf("queryMocks = %d, want 6", got)
		}
	})

	t.Run("healthy idle open connection emits promptly", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 3)
		client, server := buildProxylessChunks(xs, -1)
		rec := recordChunks(t, client, server, false, 400*time.Millisecond)
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("wrong mocks: %v", w)
		}
		if got := queryMocks(rec.mocks); got != 3 {
			t.Fatalf("queryMocks = %d, want 3 (idle connection with byte-offset ConnSeq must emit promptly)", got)
		}
	})

	t.Run("dropped whole response fails closed", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 8)
		client, server := buildProxylessChunks(xs, 2)
		rec := recordChunks(t, client, server, true, time.Minute)
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
		}
		requireWholeDropStopped(t, rec)
		if got := queryMocks(rec.mocks); got != 2 {
			t.Fatalf("queryMocks = %d, want 2", got)
		}
	})
}

// TestRecordV2_WholeResponseDropped_UnorderedTLSStream verifies protocol-shape
// defense-in-depth on streams with constant unordered ConnSeq (1), such as
// decrypted TLS uprobes: SET/COMMIT/USE/BEGIN/ROLLBACK receiving a result set
// and a result-returning prepared COM_STMT_EXECUTE receiving an OK fail closed
// immediately with zero wrong mocks.
func TestRecordV2_WholeResponseDropped_UnorderedTLSStream(t *testing.T) {
	t.Parallel()

	t.Run("SET autocommit=0 dropped on unordered ConnSeq=1", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		xs[0].reply = nil
		client, server := onTheWire(xs, 16384)
		for i := range client {
			client[i].ConnSeq = 1
		}
		for i := range server {
			server[i].ConnSeq = 1
		}
		rec := recordChunks(t, client, server, true, time.Minute)
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
		if got := queryMocks(rec.mocks); got != 0 {
			t.Fatalf("queryMocks = %d, want 0", got)
		}
	})

	t.Run("prepared SELECT execute receiving OK fails closed on unordered ConnSeq=1", func(t *testing.T) {
		t.Parallel()
		col := columnPayload(t, &mysql.ColumnDefinition41{
			Catalog: "def", Name: "id", OrgName: "id", FixedLength: 0x0c,
			CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong),
		})
		xs := []exchange{
			{
				command: wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT id FROM t"...), 0),
				reply:   prepareOK(false, nil, [][]byte{col}),
			},
			{
				command: stmtExecuteCommand(0, undecodableStmtID),
				reply:   nil, // dropped binary result set
			},
			{
				command: cannedCOMQuery(t, 0, "COMMIT"),
				reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
			},
		}
		client, server := onTheWire(xs, 16384)
		for i := range client {
			client[i].ConnSeq = 1
		}
		for i := range server {
			server[i].ConnSeq = 1
		}
		rec := recordChunks(t, client, server, true, time.Minute)
		requireWholeDropStopped(t, rec)
		if len(mocksOf(rec.mocks, "COM_STMT_EXECUTE")) != 0 {
			t.Fatalf("recorded a wrong COM_STMT_EXECUTE mock with an OK packet")
		}
	})
}

// TestQueryNeverReturnsResultSet checks exact positive and negative SQL cases
// so valid MySQL and MariaDB statements never false-positive.
func TestQueryNeverReturnsResultSet(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		"SET autocommit=0",
		"SET NAMES utf8mb4",
		"/* comment */ SET SESSION transaction_isolation = 'READ-COMMITTED'",
		"/*!40101 SET NAMES utf8mb4 */",
		"COMMIT",
		"commit",
		"ROLLBACK",
		"ROLLBACK TO SAVEPOINT sp1",
		"BEGIN",
		"START TRANSACTION",
		"USE mydb",
		"SAVEPOINT sp1",
		"RELEASE SAVEPOINT sp1",
	} {
		if got := queryNeverReturnsResultSet(q); got == "" {
			t.Errorf("queryNeverReturnsResultSet(%q) = empty, want non-empty", q)
		}
	}
	for _, q := range []string{
		"SELECT 1",
		"SELECT id FROM t",
		"SELECT id INTO @x FROM t",
		"CALL proc()",
		"SHOW VARIABLES",
		"INSERT INTO t VALUES (1) RETURNING id",
		"SET @a = 1; SELECT @a",
		"SET STATEMENT max_statement_time=1 FOR SELECT 1",
		"UPDATE t SET a = 1",
		"DELETE FROM t WHERE id = 1",
	} {
		if got := queryNeverReturnsResultSet(q); got != "" {
			t.Errorf("queryNeverReturnsResultSet(%q) = %q, want empty", q, got)
		}
	}
}

// TestRecordV2_GenuinePipeliningZeroFalsePositives verifies that all forms of
// valid zero-loss client pipelining record every mock accurately without any
// false positives or hangs.
func TestRecordV2_GenuinePipeliningZeroFalsePositives(t *testing.T) {
	t.Parallel()

	t.Run("2-deep pipeline then sequential", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 5)
		client, server := onTheWire(xs, 16384)
		// Pipeline c0, c1 before r0, r1.
		client[1].ConnSeq, server[0].ConnSeq = server[0].ConnSeq, client[1].ConnSeq
		rec := recordChunks(t, client, server, true, time.Minute)
		if rec.err != nil {
			t.Fatalf("RecordV2 err = %v, want nil", rec.err)
		}
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("wrong mocks: %v", w)
		}
		if got := queryMocks(rec.mocks); got != 5 {
			t.Fatalf("queryMocks = %d, want 5", got)
		}
	})

	t.Run("3-deep pipeline then EOF", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 3)
		seq := uint64(handshakeChunks)
		next := func() uint32 { seq++; return fakeconn.ConnSeqOf(seq) }
		var client, server []fakeconn.Chunk
		for _, x := range xs {
			client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: x.command})
		}
		for _, x := range xs {
			server = append(server, fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(x.reply, nil)})
		}
		rec := recordChunks(t, client, server, true, time.Minute)
		if rec.err != nil {
			t.Fatalf("RecordV2 err = %v, want nil", rec.err)
		}
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("wrong mocks: %v", w)
		}
		if got := queryMocks(rec.mocks); got != 3 {
			t.Fatalf("queryMocks = %d, want 3", got)
		}
	})

	t.Run("2-deep pipeline then idle open connection", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 2)
		seq := uint64(handshakeChunks)
		next := func() uint32 { seq++; return fakeconn.ConnSeqOf(seq) }
		client := []fakeconn.Chunk{
			{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[0].command},
			{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[1].command},
		}
		server := []fakeconn.Chunk{
			{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[0].reply, nil)},
			{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[1].reply, nil)},
		}
		rec := recordChunks(t, client, server, false, 400*time.Millisecond)
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("wrong mocks: %v", w)
		}
		if got := queryMocks(rec.mocks); got != 2 {
			t.Fatalf("queryMocks = %d, want 2 (idle genuine pipeline must flush promptly)", got)
		}
	})

	t.Run("sliding-window 2-deep pipeline", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 4)
		// Wire order: c0, c1, r0, c2, r1, c3, r2, r3
		client := []fakeconn.Chunk{
			{Dir: fakeconn.FromClient, ConnSeq: 4, Bytes: xs[0].command},
			{Dir: fakeconn.FromClient, ConnSeq: 5, Bytes: xs[1].command},
			{Dir: fakeconn.FromClient, ConnSeq: 7, Bytes: xs[2].command},
			{Dir: fakeconn.FromClient, ConnSeq: 9, Bytes: xs[3].command},
		}
		server := []fakeconn.Chunk{
			{Dir: fakeconn.FromDest, ConnSeq: 6, Bytes: bytes.Join(xs[0].reply, nil)},
			{Dir: fakeconn.FromDest, ConnSeq: 8, Bytes: bytes.Join(xs[1].reply, nil)},
			{Dir: fakeconn.FromDest, ConnSeq: 10, Bytes: bytes.Join(xs[2].reply, nil)},
			{Dir: fakeconn.FromDest, ConnSeq: 11, Bytes: bytes.Join(xs[3].reply, nil)},
		}
		rec := recordChunks(t, client, server, true, time.Minute)
		if rec.err != nil {
			t.Fatalf("RecordV2 err = %v, want nil", rec.err)
		}
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("wrong mocks: %v", w)
		}
		if got := queryMocks(rec.mocks); got != 4 {
			t.Fatalf("queryMocks = %d, want 4", got)
		}
	})

	t.Run("single-chunk multi-command pipeline zero-loss vs dropped", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 2)
		combined := append(append([]byte{}, xs[0].command...), xs[1].command...)
		// Zero-loss: both responses arrive after the combined client chunk.
		recOK := recordChunks(t,
			[]fakeconn.Chunk{{Dir: fakeconn.FromClient, ConnSeq: 4, Bytes: combined}},
			[]fakeconn.Chunk{
				{Dir: fakeconn.FromDest, ConnSeq: 5, Bytes: bytes.Join(xs[0].reply, nil)},
				{Dir: fakeconn.FromDest, ConnSeq: 6, Bytes: bytes.Join(xs[1].reply, nil)},
			},
			true, time.Minute)
		if recOK.err != nil || queryMocks(recOK.mocks) != 2 || len(checkWrong(recOK.mocks)) != 0 {
			t.Fatalf("zero-loss single-chunk pipeline: err=%v mocks=%d wrong=%v", recOK.err, queryMocks(recOK.mocks), checkWrong(recOK.mocks))
		}
		// Dropped r0: only r1 arrives after the combined client chunk.
		recDrop := recordChunks(t,
			[]fakeconn.Chunk{{Dir: fakeconn.FromClient, ConnSeq: 4, Bytes: combined}},
			[]fakeconn.Chunk{
				{Dir: fakeconn.FromDest, ConnSeq: 5, Bytes: bytes.Join(xs[1].reply, nil)},
			},
			true, time.Minute)
		if w := checkWrong(recDrop.mocks); len(w) > 0 {
			t.Fatalf("single-chunk pipeline with dropped r0 recorded wrong mock: %v", w)
		}
		requireWholeDropStopped(t, recDrop)
		if got := queryMocks(recDrop.mocks); got != 0 {
			t.Fatalf("queryMocks = %d, want 0", got)
		}
	})

	t.Run("pipelined held PREPARE with COM_STMT_CLOSE preserves exact order", func(t *testing.T) {
		t.Parallel()
		def := columnPayload(t, &mysql.ColumnDefinition41{Catalog: "def", Name: "?", FixedLength: 0x0c, CharacterSet: 0x3f, Type: byte(mysql.FieldTypeVarString)})
		prepare := wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "INSERT INTO t VALUES (?)"...), 0)
		closeStmt := wrapPacket([]byte{mysql.COM_STMT_CLOSE, byte(undecodableStmtID), 0, 0, 0}, 0)
		sel := cannedCOMQuery(t, 0, "SELECT 1")
		j := newJoinedMidStream(t)
		// Pipeline: SELECT 1 (seq 1), PREPARE (seq 2), COM_STMT_CLOSE (seq 3), SELECT 2 (seq 4),
		// then replies: OK (seq 5), PREPARE_OK (seq 6), OK (seq 7).
		j.h.pushClient(sel, j.at())
		j.h.pushClient(prepare, j.at())
		j.h.pushClient(closeStmt, j.at())
		j.h.pushClient(cannedCOMQuery(t, 0, "SELECT 2"), j.at())
		j.h.pushDest(cannedOK(t, 1, j.caps), j.at())
		j.h.pushDest(bytes.Join(prepareOK(true, [][]byte{def}, nil), nil), j.at())
		j.h.pushDest(cannedOK(t, 1, j.caps), j.at())
		mocks, err := j.run(t)
		if err != nil {
			t.Fatalf("RecordV2 err = %v, want nil", err)
		}
		if len(mocks) != 4 {
			t.Fatalf("recorded %d mocks, want 4", len(mocks))
		}
		wantOps := []string{"COM_QUERY", "COM_STMT_PREPARE", "COM_STMT_CLOSE", "COM_QUERY"}
		for i, want := range wantOps {
			if got := mocks[i].Spec.Metadata["requestOperation"]; got != want {
				t.Fatalf("mock[%d] op = %s, want %s", i, got, want)
			}
		}
	})
}

// TestRecordV2_WholeResponseDropped_DelayedClientPusherRace proves that even
// when the server chunk r1 arrives on DestStream before the client goroutine
// delivers c1 to ClientStream, the bounded settle window catches c1 and never
// emits a wrong mock.
func TestRecordV2_WholeResponseDropped_DelayedClientPusherRace(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 4)
	xs[1].reply = nil
	client, server := onTheWire(xs, 16384)

	core, _ := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	h := newV2Harness(t)
	h.logger = logger
	h.sess.Logger = logger
	mocksCh := make(chan *models.Mock, 64)
	h.sess.Mocks = mocksCh
	h.sess.Orphans = &orphanSpans{}
	h.sess.Mgr = syncMock.New(nil)

	greetingBuf := cannedHandshakeV10(t)
	greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, context.Background(), logger, h.sess) }()

	now := time.Now()
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
	h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}

	// Deliver c0, r0, c1, and r2 BEFORE c2 (simulating a delayed client pusher
	// goroutine for c2 by 5ms).
	h.clientCh <- client[0]
	h.destCh <- server[0]
	h.clientCh <- client[1]
	h.destCh <- server[1] // r2 (ConnSeq > c2.ConnSeq)
	time.Sleep(5 * time.Millisecond)
	h.clientCh <- client[2]
	h.destCh <- server[2]
	h.clientCh <- client[3]
	h.closeStreams()

	recErr := <-done
	var got []*models.Mock
	for {
		select {
		case m := <-mocksCh:
			got = append(got, m)
		default:
			goto drained
		}
	}
drained:
	if w := checkWrong(got); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s) under delayed client pusher; first: %s", len(w), w[0])
	}
	if !errors.Is(recErr, ErrFramingLost) {
		t.Fatalf("RecordV2 err = %v, want ErrFramingLost", recErr)
	}
	if n := queryMocks(got); n != 1 {
		t.Fatalf("queryMocks = %d, want 1", n)
	}
}

// TestRecordV2_OverlapHold_HoldFromLifecycle verifies that HoldFrom is armed
// while an exchange is held in overlapHold and cleared on both flush and discard,
// and that FIFO eviction emits oldest mocks before advancing HoldFrom.
func TestRecordV2_OverlapHold_HoldFromLifecycle(t *testing.T) {
	t.Parallel()
	h := newV2Harness(t)
	var o overlapHold
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if got := h.sess.ClientStream.HeldFrom(); !got.IsZero() {
		t.Fatalf("HeldFrom before hold = %v, want zero", got)
	}
	emitted := 0
	o.holdAnswered(h.sess, t0, 6, 1024, func() { emitted++ })
	if got := h.sess.ClientStream.HeldFrom(); !got.Equal(t0) {
		t.Fatalf("HeldFrom while held = %v, want %v", got, t0)
	}
	var heldDuringAfter time.Time
	o.flushThen(h.sess, func() {
		heldDuringAfter = h.sess.ClientStream.HeldFrom()
		emitted++
	})
	if emitted != 2 {
		t.Fatalf("emitted = %d after flushThen, want 2", emitted)
	}
	if !heldDuringAfter.Equal(t0) {
		t.Fatalf("HeldFrom during after callback = %v, want %v (must clear only after emit)", heldDuringAfter, t0)
	}
	if got := h.sess.ClientStream.HeldFrom(); !got.IsZero() {
		t.Fatalf("HeldFrom after flushThen = %v, want zero", got)
	}

	t1 := t0.Add(time.Second)
	o.holdAnswered(h.sess, t1, 10, 1024, func() { emitted++ })
	if got := h.sess.ClientStream.HeldFrom(); !got.Equal(t1) {
		t.Fatalf("HeldFrom before discard = %v, want %v", got, t1)
	}
	stopTs, n := o.discard(h.sess, t1.Add(time.Second))
	if !stopTs.Equal(t1) || n != 1 || emitted != 2 {
		t.Fatalf("discard = (%v, %d) emitted=%d, want (%v, 1) emitted=2", stopTs, n, emitted, t1)
	}
	if got := h.sess.ClientStream.HeldFrom(); !got.IsZero() {
		t.Fatalf("HeldFrom after discard = %v, want zero", got)
	}

	// Verify FIFO eviction keeps HoldFrom pinned to the evicted item during
	// emission and advances HoldFrom to the next remaining item only afterward.
	t2 := t1.Add(time.Second)
	t3 := t2.Add(time.Second)
	var heldDuringEvict time.Time
	o.holdAnswered(h.sess, t2, 12, maxOverlapHoldBytes/2+1, func() {
		heldDuringEvict = h.sess.ClientStream.HeldFrom()
		emitted++
	})
	o.holdAnswered(h.sess, t3, 14, maxOverlapHoldBytes/2+1, func() { emitted++ })
	if _, bytesOver := o.exceedsCap(); !bytesOver {
		t.Fatalf("expected bytesOver=true for bufferedBytes=%d", o.bufferedBytes)
	}
	o.evictToCap(h.sess)
	if !heldDuringEvict.Equal(t2) {
		t.Fatalf("HeldFrom during eviction emit = %v, want %v", heldDuringEvict, t2)
	}
	if got := h.sess.ClientStream.HeldFrom(); !got.Equal(t3) {
		t.Fatalf("HeldFrom after eviction = %v, want %v", got, t3)
	}
	if o.answeredCount != 1 {
		t.Fatalf("answeredCount after eviction = %d, want 1", o.answeredCount)
	}
	o.flush(h.sess)
	if emitted != 4 {
		t.Fatalf("emitted = %d after final flush, want 4", emitted)
	}
}

// TestRecordV2_WholeResponseDropped_AfterHookMissResync reproduces the
// two-loss pooled connection shape where loss 1 is a mid-response tail drop
// (recovered by hook-miss resync) and loss 2 is a whole single-read response
// drop later on the same connection: both flat and stepping hook-loss counters
// must record zero wrong mocks.
func TestRecordV2_WholeResponseDropped_AfterHookMissResync(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{731, 361, 634, 776}, false)
	client, server := onTheWire(xs, 65536)
	loss1 := func(s []fakeconn.Chunk) []fakeconn.Chunk {
		o := append([]fakeconn.Chunk{}, s...)
		o[1].Bytes = o[1].Bytes[:3169]
		return o
	}
	loss2 := func(s []fakeconn.Chunk) []fakeconn.Chunk {
		o := append([]fakeconn.Chunk{}, s[:15]...)
		return append(o, s[16:]...)
	}
	alwaysNew := func() func() uint64 {
		var c atomic.Uint64
		return func() uint64 { return c.Add(1) }
	}
	for _, tc := range []struct {
		name          string
		srv           []fakeconn.Chunk
		expectRecover bool // under stepping counter
	}{
		{"loss1-only", loss1(server), true},
		{"loss2-only-whole-response", loss2(server), false},
		{"loss1-then-loss2-whole-response", loss2(loss1(server)), false},
	} {
		tc := tc
		for _, mode := range []string{"flat", "steps"} {
			mode := mode
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				fn := func() uint64 { return 3 }
				if mode == "steps" {
					fn = alwaysNew()
				}
				rec := recordPushedWithHookLoss(t, client, tc.srv, true, time.Minute, true, fn)
				if w := wrongMocks(t, rec.mocks); len(w) > 0 {
					t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
				}
				if mode == "steps" && tc.expectRecover {
					if rec.err != nil || rec.stops != 0 {
						t.Fatalf("expected recovery on %s/%s: err=%v stops=%d", tc.name, mode, rec.err, rec.stops)
					}
					return
				}
				requireFramingLost(t, rec)
			})
		}
	}
}

// TestRecordV2_HookMissReanchorHeldPrepareSettleFaultStops pins the
// t.reanchoring fail-closed guard on the held-PREPARE settle-fault path: when
// the re-anchor proof exchange is a held COM_STMT_PREPARE whose settle fails
// on a bad-sequence packet, the connection must stop closed with ErrFramingLost
// rather than realigning and recording subsequent exchanges.
func TestRecordV2_HookMissReanchorHeldPrepareSettleFaultStops(t *testing.T) {
	t.Parallel()
	j := newJoinedMidStream(t)
	j.ctx = supervisor.WithHookLossCount(j.ctx, hookLossAfter(0, 1))
	j.h.sess.Ctx = j.ctx

	def := columnPayload(t, &mysql.ColumnDefinition41{
		Catalog: "def", Name: "?", FixedLength: 0x0c,
		CharacterSet: 0x3f, Type: byte(mysql.FieldTypeVarString),
	})
	// Exchange 0: healthy exchange so packetWalk anchors (walk.on == true).
	j.exchange(cannedCOMQuery(t, 0, "SELECT 1"), [][]byte{cannedOK(t, 1, j.caps)})
	// Exchange 1: bad-seq header [05 00 00 06] leaves walk.midPacket()==true
	// (faultMidPacket=true) so exchange 2 enters reanchoring=true.
	j.exchange(cannedCOMQuery(t, 0, "SELECT 2"), [][]byte{{0x01, 0x00, 0x00, 0x01, 0x06, 0x05, 0x00, 0x00, 0x06}})
	// Exchange 2 (re-anchor proof exchange): COM_STMT_PREPARE with 1 param def
	// and assumed framing leaves framing open -> creates heldPrepare while
	// taken.reanchoring == true.
	j.exchange(wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "INSERT INTO t VALUES (?)"...), 0),
		[][]byte{bytes.Join(prepareOK(true, [][]byte{def}, nil), nil)})
	// Exchange 3: a packet at h.eofSeq (3) with payload <= 5 bytes that is NOT
	// an EOF (0x55) triggers settle's framing fault while t.reanchoring==true;
	// a trailing seq-1 packet in the same chunk satisfies walk.cut (first==1,
	// last==1, on boundary) at Exchange 4 if the t.reanchoring stop were
	// missing, so without that guard RecordV2 would realign and record
	// Exchanges 4 and 5 with err==nil.
	badSettle := append([]byte{0x01, 0x00, 0x00, 0x03, 0x55}, cannedOK(t, 1, j.caps)...)
	j.exchange(cannedCOMQuery(t, 0, "SELECT 3"), [][]byte{badSettle})
	// Exchanges 4 and 5: valid exchanges after the settle fault (must NOT be recorded).
	j.exchange(cannedCOMQuery(t, 0, "SELECT 4"), [][]byte{cannedOK(t, 1, j.caps)})
	j.exchange(cannedCOMQuery(t, 0, "SELECT 5"), [][]byte{cannedOK(t, 1, j.caps)})

	mocks, err := j.run(t)
	if !errors.Is(err, ErrFramingLost) {
		t.Fatalf("RecordV2 err = %v, want ErrFramingLost when re-anchor held PREPARE settle faults", err)
	}
	if got := queryMocks(mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1 (only SELECT 1 before fault; must not realign past re-anchor settle fault)", got)
	}
}

// TestRecordV2_HookMissSkipMarksCutUnproven pins cutUnproven = true on the
// errReadPastCommand hook-loss skip path: when a skipped exchange's remaining
// server bytes return packetWalk to a packet boundary with a first walked
// packet sequence id != start (e.g. 5 != 1), the next cut must be refused as
// unproven and stop closed with ErrFramingLost.
func TestRecordV2_HookMissSkipMarksCutUnproven(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)[:6]
	col := columnPayload(t, &mysql.ColumnDefinition41{
		Catalog: "def", Name: "v", OrgName: "v", FixedLength: 0x0c,
		CharacterSet: 0x2e, ColumnLength: 32, Type: byte(mysql.FieldTypeVarString),
	})
	colPkt := wrapPacket(col, 2)
	split := len(colPkt) / 2

	// Build chunks manually with exact ConnSeq ordering:
	// c0 (4) -> r0 (5): healthy, anchors packetWalk.
	// c1 (6) -> S1a (7, colCount seq 1 + first half of colDef seq 2)
	// c2 (8) -> straddled by colDef seq 2!
	// S1b (9): second half of colDef seq 2 + bad-seq header [03 00 00 06]
	//          (triggers faultMidPacket=true and errReadPastCommand at c2!)
	//          + remaining 3 payload bytes of [03 00 00 06] ("xyz")
	//          + one whole packet at seq 5 ([01 00 00 05 00]), so after c2's
	//            skip calls walk.mark(1) and c3's floor drops S1b's tail,
	//            walk is ON boundary (walk.midPacket()==false) with first==5 != start(1).
	// c3 (10) -> r3 (11), c4 (12) -> r4 (13), c5 (14) -> r5 (15).
	s1a := append([]byte{0x01, 0x00, 0x00, 0x01, 0x06}, colPkt[:split]...)
	s1b := append([]byte{}, colPkt[split:]...)
	s1b = append(s1b, 0x03, 0x00, 0x00, 0x06, 'x', 'y', 'z')
	s1b = append(s1b, 0x01, 0x00, 0x00, 0x05, 0x00)

	tick := 0
	at := func() time.Time {
		tick++
		return wireBase.Add(time.Duration(tick) * time.Microsecond)
	}
	client := []fakeconn.Chunk{
		{Dir: fakeconn.FromClient, ConnSeq: 4, Bytes: xs[0].command, ReadAt: at()},
		{Dir: fakeconn.FromClient, ConnSeq: 6, Bytes: xs[1].command, ReadAt: at()},
		{Dir: fakeconn.FromClient, ConnSeq: 8, Bytes: xs[2].command, ReadAt: at()},
		{Dir: fakeconn.FromClient, ConnSeq: 10, Bytes: xs[3].command, ReadAt: at()},
		{Dir: fakeconn.FromClient, ConnSeq: 12, Bytes: xs[4].command, ReadAt: at()},
		{Dir: fakeconn.FromClient, ConnSeq: 14, Bytes: xs[5].command, ReadAt: at()},
	}
	server := []fakeconn.Chunk{
		{Dir: fakeconn.FromDest, ConnSeq: 5, Bytes: bytes.Join(xs[0].reply, nil), ReadAt: at()},
		{Dir: fakeconn.FromDest, ConnSeq: 7, Bytes: s1a, ReadAt: at()},
		{Dir: fakeconn.FromDest, ConnSeq: 9, Bytes: s1b, ReadAt: at()},
		{Dir: fakeconn.FromDest, ConnSeq: 11, Bytes: bytes.Join(xs[3].reply, nil), ReadAt: at()},
		{Dir: fakeconn.FromDest, ConnSeq: 13, Bytes: bytes.Join(xs[4].reply, nil), ReadAt: at()},
		{Dir: fakeconn.FromDest, ConnSeq: 15, Bytes: bytes.Join(xs[5].reply, nil), ReadAt: at()},
	}

	rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(0, 1))
	requireFramingLost(t, rec)
	if !strings.Contains(rec.err.Error(), "has sequence id 5, not 1 where it starts") {
		t.Fatalf("RecordV2 err = %v, want unproven cut refusal naming sequence id 5 vs 1", rec.err)
	}
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1 (must stop at c3's unproven cut)", got)
	}
}

// TestRecordV2_TruncatedErrOverReadIntoNextResponseStopsClosed reproduces a
// single-packet ERR losing bytes in the middle so readPacket silently pulls
// payload bytes from the next command's response chunk (past c_{k+1}):
// checking respEnd holds the corrupted ERR in overlapHold and discards it
// when c_{k+1} hits a framing fault, recording zero wrong mocks.
func TestRecordV2_TruncatedErrOverReadIntoNextResponseStopsClosed(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 4)
	errPkt := wrapPacket(append([]byte{0xff, 0x7a, 0x04, '#'}, "42S02Table 'testdb.nonexist_5' doesn't exist"...), 1)
	// Drop middle bytes [20, 44) of the ERR packet so its header still claims
	// the full payload length and pulls 24 bytes from xs[2]'s response chunk.
	truncatedErr := append(append([]byte{}, errPkt[:20]...), errPkt[44:]...)
	all := []exchange{
		xs[0],
		{command: cannedCOMQuery(t, 0, "SELECT * FROM testdb.nonexist_5"), reply: [][]byte{truncatedErr}},
		xs[2],
		xs[3],
	}
	client, server := onTheWire(all, 16384)
	rec := recordChunks(t, client, server, true, time.Minute)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1 (corrupted ERR must be discarded, not emitted)", got)
	}
}

// TestRecordV2_WholeResponseDropped_BeforeIdleServerOwnErr verifies that when
// a whole response is dropped and the server later drops the idle connection
// with a seq-0 ERR (e.g. wait_timeout 4031) with no further client command
// after the shifted exchanges, the recorder fails closed and discards every
// shifted exchange instead of flushing them.
func TestRecordV2_WholeResponseDropped_BeforeIdleServerOwnErr(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 4)
	xs[1].reply = nil
	timeout := wrapPacket(append([]byte{0xff, 0xbf, 0x0f, '#'}, "HY000The client was disconnected by the server because of inactivity."...), 0)
	client, server := onTheWire(xs, 16384)
	lastSeq := server[len(server)-1].ConnSeq
	lastAt := server[len(server)-1].ReadAt
	server = append(server, fakeconn.Chunk{
		Dir:     fakeconn.FromDest,
		ConnSeq: connSeqNext(lastSeq),
		Bytes:   timeout,
		ReadAt:  lastAt.Add(time.Millisecond),
	})
	rec := recordChunks(t, client, server, false, 5*time.Second)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1 (only exchange 0 before the drop)", got)
	}
}

// TestRecordV2_WholeResponseDropped_BeforePrepareFramingFault verifies that
// when a whole response is dropped right before a COM_STMT_PREPARE (whose
// PrepareOK starts with 0x00 like an OK packet, causing the preceding command
// to absorb PrepareOK into overlapHold before PREPARE faults on paramDef seq 2),
// the recorder fails closed and discards the held shifted mock instead of
// flushing it.
func TestRecordV2_WholeResponseDropped_BeforePrepareFramingFault(t *testing.T) {
	t.Parallel()
	xs, _ := selectOnlyTraffic(t, 3)
	paramCol := columnPayload(t, &mysql.ColumnDefinition41{
		Catalog: "def", Name: "?", FixedLength: 0x0c, CharacterSet: 0x3f,
		ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong),
	})
	prepareOK := []byte{
		0x00,                   // status OK
		0x01, 0x00, 0x00, 0x00, // stmt_id = 1
		0x00, 0x00, // num_columns = 0
		0x01, 0x00, // num_params = 1
		0x00,       // filler
		0x00, 0x00, // warnings
	}
	prepCmd := wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT ?"...), 0)
	prepReply := frame([][]byte{prepareOK, paramCol, eofPayload})
	pingCmd := wrapPacket([]byte{mysql.COM_PING}, 0)

	cases := []struct {
		name      string
		all       []exchange
		chunkSize int
	}{
		{
			name: "SELECT-before-PREPARE-with-trailing-queries",
			all: []exchange{
				{command: xs[0].command, reply: nil},
				{command: prepCmd, reply: prepReply},
				xs[1],
				xs[2],
			},
			chunkSize: 16384,
		},
		{
			name: "SELECT-before-PREPARE-split-chunks-with-trailing",
			all: []exchange{
				{command: xs[0].command, reply: nil},
				{command: prepCmd, reply: prepReply},
				xs[1],
			},
			chunkSize: len(prepReply[0]),
		},
		{
			name: "COM_PING-before-PREPARE-at-EOF",
			all: []exchange{
				{command: pingCmd, reply: nil},
				{command: prepCmd, reply: prepReply},
			},
			chunkSize: 16384,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, server := onTheWire(tc.all, tc.chunkSize)
			rec := recordChunks(t, client, server, true, 5*time.Second)
			requireWholeDropStopped(t, rec)
			for i, m := range rec.mocks {
				if m.Spec.Metadata["requestOperation"] == "COM_QUERY" || m.Spec.Metadata["requestOperation"] == "COM_PING" {
					t.Fatalf("unexpected shifted mock[%d] (%s -> %T) flushed before stop", i, m.Spec.Metadata["requestOperation"], m.Spec.MySQLResponses[0].Message)
				}
			}
		})
	}
}

// TestRecordV2_WatermarkHeldDuringOverlapSettleWindow verifies that when a
// healthy multi-chunk response enters the overlap settle wait on an idle open
// connection, ClientStream.HeldFrom stays non-zero throughout PeekOrStop and
// until the mock is emitted, so the relay watermark cannot advance past an
// unemitted mock while ClientStream.Waiting() is true.
func TestRecordV2_WatermarkHeldDuringOverlapSettleWindow(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 1)
	client, server := onTheWire(xs, 32)
	if len(server) < 2 {
		t.Fatalf("expected multi-chunk server reply, got %d chunk(s)", len(server))
	}
	core, _ := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	h := newV2Harness(t)
	h.logger = logger
	h.sess.Logger = logger
	mocksCh := make(chan *models.Mock, 64)
	h.sess.Mocks = mocksCh
	h.sess.Orphans = &orphanSpans{}
	h.sess.Mgr = syncMock.New(nil)

	greetingBuf := cannedHandshakeV10(t)
	greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
	h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}

	for _, c := range client {
		h.clientCh <- c
	}
	for _, s := range server {
		h.destCh <- s
	}

	done := make(chan error, 1)
	go func() {
		done <- recordV2NoPanic(t, context.Background(), logger, h.sess)
	}()

	// Poll while ClientStream enters Waiting() during overlapSettleWindow:
	// whenever Waiting() is true before the mock is emitted, HeldFrom() MUST
	// be non-zero (equal to the command's ReadAt).
	deadline := time.Now().Add(2 * time.Second)
	sawWaitingWithHold := false
	var emitted []*models.Mock
	drain := func() {
		for {
			select {
			case m := <-mocksCh:
				emitted = append(emitted, m)
			default:
				return
			}
		}
	}
	for time.Now().Before(deadline) {
		waiting, _ := h.sess.ClientStream.Waiting()
		heldFrom := h.sess.ClientStream.HeldFrom()
		drain()
		hasQueryMock := queryMocks(emitted) > 0
		if waiting && !hasQueryMock {
			if heldFrom.IsZero() {
				h.closeStreams()
				<-done
				t.Fatalf("watermark race: ClientStream.Waiting()=true with HeldFrom=0 before query mock emitted")
			}
			sawWaitingWithHold = true
		}
		if hasQueryMock && heldFrom.IsZero() {
			break
		}
		time.Sleep(time.Millisecond)
	}
	h.closeStreams()
	if err := <-done; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, fakeconn.ErrClosed) {
		t.Fatalf("RecordV2 err = %v", err)
	}
	drain()
	if !sawWaitingWithHold {
		t.Fatal("expected to observe ClientStream.Waiting() with non-zero HeldFrom during overlapSettleWindow")
	}
	if w := checkWrong(emitted); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if got := queryMocks(emitted); got != 1 {
		t.Fatalf("queryMocks = %d, want 1", got)
	}
	if got := h.sess.ClientStream.HeldFrom(); !got.IsZero() {
		t.Fatalf("HeldFrom after return = %v, want zero", got)
	}
}

// TestRecordV2_UnsupportedCommandUnderOverlapStopsOnceWithoutFlushing verifies
// that a secondary response failure path (an unsupported 0x05 command) while
// overlapHold is active discards the held chain and stops cleanly exactly once
// (no double ReportStoppedOn, no flushed shifted mock).
func TestRecordV2_UnsupportedCommandUnderOverlapStopsOnceWithoutFlushing(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 3)
	// Drop xs[0]'s response; xs[1] is SELECT 1 (its reply shifts onto xs[0]),
	// then xs[2] is replaced with unsupported COM_CREATE_DB (0x05).
	all := []exchange{
		{command: xs[0].command, reply: nil},
		xs[1],
		{command: wrapPacket(append([]byte{0x05}, "testdb"...), 0), reply: [][]byte{cannedOK(t, 1, 0)}},
	}
	client, server := onTheWire(all, 16384)
	rec := recordChunks(t, client, server, true, 5*time.Second)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 0 {
		t.Fatalf("queryMocks = %d, want 0", got)
	}
	if got := rec.leftOut.count(); got != 1 {
		t.Fatalf("leftOut = %d, want 1 (must not double-report stop)", got)
	}
	faultWarns := 0
	for _, entry := range rec.logs.FilterLevelExact(zapcore.WarnLevel).All() {
		if strings.HasPrefix(entry.Message, "V2: mysql") {
			faultWarns++
		}
	}
	if faultWarns != 1 {
		t.Fatalf("fault WARN count = %d, want 1 (must not double-log fault)", faultWarns)
	}
}

// TestRecordV2_WholeResponseDropped_BeforeMalformedStmtClose verifies that when
// a whole response is dropped right before a malformed COM_STMT_CLOSE (which
// MySQL 8 answers with ERR 1835), the recorder does not flush the preceding
// command paired with ERR 1835 even when a subsequent healthy SELECT follows.
func TestRecordV2_WholeResponseDropped_BeforeMalformedStmtClose(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 3)
	malformedClose := wrapPacket([]byte{mysql.COM_STMT_CLOSE, 0x01}, 0) // truncated 2-byte stmt close
	err1835 := errReply(1, 1835, "Malformed communication packet")
	all := []exchange{
		xs[0],
		{command: xs[1].command, reply: nil},
		{command: malformedClose, reply: [][]byte{err1835}},
		xs[2],
	}
	client, server := onTheWire(all, 16384)
	rec := recordChunks(t, client, server, true, 5*time.Second)
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("queryMocks = %d, want 1 (only xs[0] before the drop)", got)
	}
}

// TestConnSeqNextAndSeqLater verifies 32-bit wrap-around behavior matching
// fakeconn.ConnSeqOf.
func TestConnSeqNextAndSeqLater(t *testing.T) {
	t.Parallel()
	if got := connSeqNext(math.MaxUint32); got != 1 {
		t.Fatalf("connSeqNext(MaxUint32) = %d, want 1", got)
	}
	if got := connSeqNext(41); got != 42 {
		t.Fatalf("connSeqNext(41) = %d, want 42", got)
	}
	if got := seqLater(math.MaxUint32, 1); got != 1 {
		t.Fatalf("seqLater(MaxUint32, 1) = %d, want 1", got)
	}
	if got := seqLater(1, math.MaxUint32); got != 1 {
		t.Fatalf("seqLater(1, MaxUint32) = %d, want 1", got)
	}
	if got := seqLater(0, 7); got != 7 {
		t.Fatalf("seqLater(0, 7) = %d, want 7", got)
	}
	if got := seqLater(7, 0); got != 7 {
		t.Fatalf("seqLater(7, 0) = %d, want 7", got)
	}
}

// TestRecordV2_SustainedPipeliningZeroLoss verifies that a healthy zero-loss
// client sustaining a depth-2 sliding-window pipeline (wire order
// c0 c1 r0 c2 r1 c3 r2 ...) past maxOverlapHold records every mock in order
// with zero wrong mocks and zero stops on both closed and left-open streams
// across both positively-lossless producers (marked relay and proxyless TCP
// byte-offset numbering).
func TestRecordV2_SustainedPipeliningZeroLoss(t *testing.T) {
	t.Parallel()
	for _, producer := range []string{"relay", "byte-offset"} {
		for _, n := range []int{4, 64, 127, 129, 200, 400} {
			for _, closeAtEnd := range []bool{true, false} {
				producer, n, closeAtEnd := producer, n, closeAtEnd
				t.Run(fmt.Sprintf("%s/n=%d/close=%v", producer, n, closeAtEnd), func(t *testing.T) {
					t.Parallel()
					xs, checkWrong := selectOnlyTraffic(t, n)
					client, server := buildSlidingPipelineChunks(xs, 2)
					var configure func(*supervisor.Session)
					if producer == "byte-offset" {
						client, server = renumberByteOffset(client, server, nil)
					} else {
						configure = func(s *supervisor.Session) { s.MarkLosslessRelay() }
					}
					dl := time.Minute
					if !closeAtEnd {
						dl = 2 * time.Second
					}
					rec := recordPushedWithSessionOpt(t, client, server, closeAtEnd, dl, true, nil, nil, "", configure)
					if closeAtEnd && rec.err != nil {
						t.Fatalf("RecordV2 err = %v, want nil", rec.err)
					}
					if w := checkWrong(rec.mocks); len(w) > 0 {
						t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
					}
					if rec.stops != 0 {
						t.Fatalf("stops = %d, want 0 on zero-loss sustained pipeline", rec.stops)
					}
					if got := queryMocks(rec.mocks); got != n {
						t.Fatalf("queryMocks = %d, want %d", got, n)
					}
				})
			}
		}
	}
}

// testStreamOrder models a capture producer implementing supervisor.Session.Order
// (StreamedBefore) for deterministic ordering tests.
type testStreamOrder struct {
	mu      sync.Mutex
	plan    []fakeconn.Chunk
	on      map[uint32]bool
	put     [2]int64
	changed chan struct{}
}

func newTestStreamOrder(plan []fakeconn.Chunk) *testStreamOrder {
	return &testStreamOrder{plan: plan, on: map[uint32]bool{}, changed: make(chan struct{})}
}

func (o *testStreamOrder) StreamedBefore(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if seq == 0 {
		return 0, false, o.changed
	}
	for _, c := range o.plan {
		if c.Dir == dir && c.CapturedBefore(seq) && !o.on[c.ConnSeq] {
			return 0, false, o.changed
		}
	}
	idx := 0
	if dir == fakeconn.FromDest {
		idx = 1
	}
	return o.put[idx], true, nil
}

func (o *testStreamOrder) putOn(ch chan<- fakeconn.Chunk, c fakeconn.Chunk) {
	ch <- c
	o.mu.Lock()
	o.on[c.ConnSeq] = true
	idx := 0
	if c.Dir == fakeconn.FromDest {
		idx = 1
	}
	o.put[idx] += int64(len(c.Bytes))
	close(o.changed)
	o.changed = make(chan struct{})
	o.mu.Unlock()
}

// TestRecordV2_WholeResponseDropped_DelayedClientOrderProducer proves that when
// Session.Order (StreamedBefore) is wired, a client command arriving long after
// overlapSettleWindow (up to 500ms) behind the shifted response is still caught
// deterministically with zero wrong mocks.
func TestRecordV2_WholeResponseDropped_DelayedClientOrderProducer(t *testing.T) {
	t.Parallel()
	for _, d := range []time.Duration{5 * time.Millisecond, 30 * time.Millisecond, 45 * time.Millisecond, 60 * time.Millisecond, 120 * time.Millisecond, 500 * time.Millisecond} {
		d := d
		t.Run(fmt.Sprintf("delay=%v", d), func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := selectOnlyTraffic(t, 4)
			xs[1].reply = nil
			client, server := onTheWire(xs, 16384)

			core, _ := observer.New(zapcore.DebugLevel)
			logger := zap.New(core)
			h := newV2Harness(t)
			h.logger, h.sess.Logger = logger, logger
			mocksCh := make(chan *models.Mock, 64)
			h.sess.Mocks = mocksCh
			h.sess.Orphans = &orphanSpans{}
			h.sess.Mgr = syncMock.New(nil)

			greetingBuf := cannedHandshakeV10(t)
			greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			hs := []fakeconn.Chunk{
				{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now},
				{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)},
				{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)},
			}
			plan := append(append(append([]fakeconn.Chunk{}, hs...), client...), server...)
			ord := newTestStreamOrder(plan)
			h.sess.Order = ord.StreamedBefore

			done := make(chan error, 1)
			go func() { done <- recordV2NoPanic(t, context.Background(), logger, h.sess) }()

			ord.putOn(h.destCh, hs[0])
			ord.putOn(h.clientCh, hs[1])
			ord.putOn(h.destCh, hs[2])
			ord.putOn(h.clientCh, client[0])
			ord.putOn(h.destCh, server[0])
			ord.putOn(h.clientCh, client[1])
			ord.putOn(h.destCh, server[1]) // shifted r2 delivered before c2
			time.Sleep(d)
			ord.putOn(h.clientCh, client[2])
			ord.putOn(h.destCh, server[2])
			ord.putOn(h.clientCh, client[3])
			h.closeStreams()

			recErr := <-done
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			if w := checkWrong(got); len(w) > 0 {
				t.Fatalf("delay=%v: recorded %d wrong mock(s); first: %s", d, len(w), w[0])
			}
			if !errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("delay=%v: RecordV2 err = %v, want ErrFramingLost", d, recErr)
			}
			if n := queryMocks(got); n != 1 {
				t.Fatalf("delay=%v: queryMocks = %d, want 1", d, n)
			}
		})
	}
}

// TestRecordV2_OverlapHold_ByteBound verifies that overlapHold enforces
// maxOverlapHoldBytes well before maxOverlapHold exchanges: under capture-loss
// evidence it stops fail-closed with zero wrong mocks, while under zero-loss
// sustained pipelining it releases oldest mocks FIFO and records every exchange.
func TestRecordV2_OverlapHold_ByteBound(t *testing.T) {
	t.Parallel()
	col := columnPayload(t, &mysql.ColumnDefinition41{
		Catalog: "def", Name: "v", OrgName: "v", FixedLength: 0x0c,
		CharacterSet: 0x2e, ColumnLength: 1 << 22, Type: byte(mysql.FieldTypeVarString),
	})
	pad := strings.Repeat("x", 4<<20) // ~4 MiB per result set -> 9 exchanges exceed 32 MiB
	const total = 12
	makeBigExchanges := func() ([]exchange, func([]*models.Mock) []string) {
		xs := make([]exchange, total)
		for i := 0; i < total; i++ {
			val := fmt.Sprintf("V%04d:%s", i, pad)
			xs[i] = exchange{
				command: cannedCOMQuery(t, 0, fmt.Sprintf("SELECT %d AS v", i)),
				reply:   resultSet(false, [][]byte{col}, [][]byte{textRowPayload(val)}),
			}
		}
		check := func(mocks []*models.Mock) []string {
			var bad []string
			for _, m := range mocks {
				if m.Name == "config" || len(m.Spec.MySQLRequests) == 0 || len(m.Spec.MySQLResponses) == 0 {
					continue
				}
				qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket)
				if !ok {
					continue
				}
				rs, ok := m.Spec.MySQLResponses[0].Message.(*mysql.TextResultSet)
				if !ok || len(rs.Rows) != 1 || len(rs.Rows[0].Values) != 1 {
					bad = append(bad, fmt.Sprintf("%q unexpected response", qp.Query))
					continue
				}
				var want int
				if _, err := fmt.Sscanf(qp.Query, "SELECT %d AS v", &want); err == nil {
					prefix := fmt.Sprintf("V%04d:", want)
					if got := fmt.Sprint(rs.Rows[0].Values[0].Value); !strings.HasPrefix(got, prefix) {
						bad = append(bad, fmt.Sprintf("%q got prefix %.10q want %q", qp.Query, got, prefix))
					}
				}
			}
			return bad
		}
		return xs, check
	}

	t.Run("loss-stops-before-count-cap", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := makeBigExchanges()
		var owner []int
		for k, x := range xs {
			for range chunked(bytes.Join(x.reply, nil), 1<<20) {
				owner = append(owner, k)
			}
		}
		client, server := onTheWire(xs, 1<<20)
		// Drop all server chunks of xs[1] AFTER numbering so the stream carries
		// a genuine per-connection capture hole even with a flat/nil counter.
		var lossyServer []fakeconn.Chunk
		for i, c := range server {
			if owner[i] != 1 {
				lossyServer = append(lossyServer, c)
			}
		}
		rec := recordChunks(t, client, lossyServer, false, 15*time.Second)
		if !rec.returned {
			t.Fatalf("RecordV2 did not stop at maxOverlapHoldBytes on an open shifted connection")
		}
		if w := checkWrong(rec.mocks); len(w) > 0 {
			t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
		}
		requireWholeDropStopped(t, rec)
		if !strings.Contains(rec.err.Error(), "byte bound") {
			t.Fatalf("err = %v, want overlap byte bound diagnostic", rec.err)
		}
		if got := queryMocks(rec.mocks); got != 1 {
			t.Fatalf("queryMocks = %d, want 1", got)
		}
	})

	for _, producer := range []string{"relay", "byte-offset"} {
		producer := producer
		t.Run("zero-loss-sustained-pipeline-evicts-fifo/"+producer, func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := makeBigExchanges()
			client, server := buildSlidingPipelineChunks(xs, 2)
			var configure func(*supervisor.Session)
			if producer == "byte-offset" {
				client, server = renumberByteOffset(client, server, nil)
			} else {
				configure = func(s *supervisor.Session) { s.MarkLosslessRelay() }
			}
			rec := recordPushedWithSessionOpt(t, client, server, true, 15*time.Second, true, nil, nil, "", configure)
			if rec.err != nil {
				t.Fatalf("RecordV2 err = %v, want nil", rec.err)
			}
			if w := checkWrong(rec.mocks); len(w) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
			}
			if rec.stops != 0 {
				t.Fatalf("stops = %d, want 0", rec.stops)
			}
			if got := queryMocks(rec.mocks); got != total {
				t.Fatalf("queryMocks = %d, want %d", got, total)
			}
		})
	}
}

// TestRecordV2_OverlapHold_ContextCancelNotFramingFault verifies that recording
// cancellation or timeout while an overlap chain is held discards the held
// exchanges cleanly without emitting wrong mocks or reporting a framing fault.
func TestRecordV2_OverlapHold_ContextCancelNotFramingFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		wantErr error
		makeCtx func() (context.Context, context.CancelFunc)
	}{
		{
			name:    "context-canceled",
			wantErr: context.Canceled,
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(context.Background())
			},
		},
		{
			name:    "deadline-exceeded",
			wantErr: context.DeadlineExceeded,
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 150*time.Millisecond)
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := selectOnlyTraffic(t, 3)
			xs[1].reply = nil
			client, server := onTheWire(xs, 16384)

			core, logs := observer.New(zapcore.DebugLevel)
			logger := zap.New(core)
			h := newV2Harness(t)
			h.logger, h.sess.Logger = logger, logger
			mocksCh := make(chan *models.Mock, 64)
			h.sess.Mocks = mocksCh
			h.sess.Orphans = &orphanSpans{}
			h.sess.Mgr = syncMock.New(nil)
			var stops atomic.Int64
			h.sess.OnStop = func(time.Time) { stops.Add(1) }

			ctx, cancel := tc.makeCtx()
			defer cancel()
			h.sess.Ctx = ctx

			greetingBuf := cannedHandshakeV10(t)
			greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- recordV2NoPanic(t, ctx, logger, h.sess) }()

			now := time.Now()
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
			h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}
			for _, c := range client {
				h.clientCh <- c
			}
			for _, s := range server {
				h.destCh <- s
			}

			// Wait until the recorder has held the overlapping exchange and is
			// blocked waiting for the missing response on DestStream.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if !h.sess.ClientStream.HeldFrom().IsZero() {
					if w, _ := h.sess.DestStream.Waiting(); w {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
			}
			if tc.wantErr == context.Canceled {
				cancel()
			}
			// Simulate the supervisor cancelling the read via SetReadDeadline
			// or returning ctx error by waiting for ctx.Done and unblocking the
			// stream read cleanly.
			<-ctx.Done()
			_ = h.sess.DestStream.SetReadDeadline(time.Unix(1, 0))
			_ = h.sess.ClientStream.SetReadDeadline(time.Unix(1, 0))

			recErr := <-done
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			if w := checkWrong(got); len(w) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
			}
			if errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("RecordV2 err = %v, must not report ErrFramingLost on cancel/timeout", recErr)
			}
			if stops.Load() != 0 {
				t.Fatalf("stops = %d, want 0 on cancel/timeout", stops.Load())
			}
			for _, entry := range logs.All() {
				if strings.Contains(entry.Message, "whole response missing") || strings.Contains(entry.Message, "framing fault") {
					t.Fatalf("unexpected framing-fault warning on cancel/timeout: %s", entry.Message)
				}
			}
		})
	}
}

// TestRecordV2_GenuinePipelining_HeldAtClientStreamEnd verifies that when a
// genuine pipelined chain (c0, c1, COM_QUIT all captured before r0 and r1) is
// still held in overlapHold when ClientStream reaches EOF, every held mock is
// flushed in order with zero wrong mocks and zero stops.
func TestRecordV2_GenuinePipelining_HeldAtClientStreamEnd(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, 2)
	comQuit := wrapPacket([]byte{mysql.COM_QUIT}, 0)
	seq := uint64(handshakeChunks)
	next := func() uint32 { seq++; return fakeconn.ConnSeqOf(seq) }
	// Capture order: c0, c1, COM_QUIT all before r0 and r1, then client closes.
	client := []fakeconn.Chunk{
		{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[0].command},
		{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[1].command},
		{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: comQuit},
	}
	server := []fakeconn.Chunk{
		{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[0].reply, nil)},
		{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[1].reply, nil)},
	}
	rec := recordChunks(t, client, server, true, 5*time.Second)
	if rec.err != nil {
		t.Fatalf("RecordV2 err = %v, want nil", rec.err)
	}
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	if rec.stops != 0 {
		t.Fatalf("stops = %d, want 0", rec.stops)
	}
	if got := queryMocks(rec.mocks); got != 3 {
		t.Fatalf("queryMocks = %d, want 3 (2 held SELECTs + COM_QUIT flushed at client EOF)", got)
	}
	quitFound := false
	for _, m := range rec.mocks {
		if m.Spec.Metadata["requestOperation"] == mysql.CommandStatusToString(mysql.COM_QUIT) {
			quitFound = true
		}
	}
	if !quitFound {
		t.Fatalf("COM_QUIT mock was not flushed at client EOF")
	}
}

// renumberByteOffset renumbers client/server chunks using kernel TCP
// copied_seq byte-offset numbering ((copied_seq << 1) | dir, dir=1 for client
// requests and dir=0 for server responses), advancing copied_seq even for
// dropped server chunks so a dropped response leaves an exact TCP byte gap.
func renumberByteOffset(client, server []fakeconn.Chunk, dropServer map[int]bool) (c2, s2 []fakeconn.Chunk) {
	type ev struct {
		c   fakeconn.Chunk
		srv bool
		i   int
	}
	var all []ev
	ci, si := 0, 0
	for ci < len(client) || si < len(server) {
		if si >= len(server) || (ci < len(client) && client[ci].CapturedBefore(server[si].ConnSeq)) {
			all = append(all, ev{client[ci], false, ci})
			ci++
		} else {
			all = append(all, ev{server[si], true, si})
			si++
		}
	}
	copied := uint32(1000)
	for _, e := range all {
		c := e.c
		if e.srv {
			copied += uint32(len(c.Bytes))
			c.ConnSeq = copied << 1
			if dropServer[e.i] {
				continue
			}
			s2 = append(s2, c)
		} else {
			c.ConnSeq = copied<<1 | 1
			c2 = append(c2, c)
		}
	}
	return c2, s2
}

type hookLossCounterCase struct {
	name     string
	hookLoss func() uint64
	baseline *uint64
}

func makeHookLossCounterCases() []hookLossCounterCase {
	zero := uint64(0)
	var c atomic.Uint64
	return []hookLossCounterCase{
		{name: "flat"},
		{name: "rose-once", hookLoss: func() uint64 { return 1 }, baseline: &zero},
		{name: "always-new", hookLoss: func() uint64 { return c.Add(1) }},
	}
}

// buildSlidingPipelineChunks builds a zero-loss depth-w sliding-window
// pipeline of n exchanges with sequential ConnSeq numbering.
func buildSlidingPipelineChunks(xs []exchange, w int) (client, server []fakeconn.Chunk) {
	seq := uint64(handshakeChunks)
	next := func() uint32 { seq++; return fakeconn.ConnSeqOf(seq) }
	for i := 0; i < w && i < len(xs); i++ {
		client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[i].command})
	}
	for i := 0; i < len(xs); i++ {
		server = append(server, fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[i].reply, nil)})
		if i+w < len(xs) {
			client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[i+w].command})
		}
	}
	return client, server
}

// TestRecordV2_SustainedPipelining_IndependentOfNodeHookLoss verifies that
// healthy zero-loss sustained pipelining (depths 2/3/8, lengths 129/200/400,
// closed and left-open) records every mock with zero stops under all node-wide
// hook-loss counter behaviors (flat, rose-once, always-new), across both
// positively-lossless shipping producers (marked relay and proxyless TCP
// byte-offset numbering).
func TestRecordV2_SustainedPipelining_IndependentOfNodeHookLoss(t *testing.T) {
	t.Parallel()
	for _, producer := range []string{"relay", "byte-offset"} {
		for _, w := range []int{2, 3, 8} {
			for _, n := range []int{129, 200, 400} {
				for _, closeAtEnd := range []bool{true, false} {
					for _, ctr := range makeHookLossCounterCases() {
						producer, w, n, closeAtEnd, ctr := producer, w, n, closeAtEnd, ctr
						name := fmt.Sprintf("%s/w=%d/n=%d/close=%v/%s", producer, w, n, closeAtEnd, ctr.name)
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							xs, checkWrong := selectOnlyTraffic(t, n)
							client, server := buildSlidingPipelineChunks(xs, w)
							var configure func(*supervisor.Session)
							if producer == "byte-offset" {
								client, server = renumberByteOffset(client, server, nil)
							} else {
								configure = func(s *supervisor.Session) { s.MarkLosslessRelay() }
							}
							dl := time.Minute
							if !closeAtEnd {
								dl = 2 * time.Second
							}
							rec := recordPushedWithSessionOpt(t, client, server, closeAtEnd, dl, true, ctr.hookLoss, ctr.baseline, "", configure)
							if closeAtEnd && rec.err != nil {
								t.Fatalf("RecordV2 err = %v, want nil", rec.err)
							}
							if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
								t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
							}
							if rec.stops != 0 {
								t.Fatalf("stops = %d, want 0 (node-wide hook loss must never stop a healthy pipeline)", rec.stops)
							}
							if got := queryMocks(rec.mocks); got != n {
								t.Fatalf("queryMocks = %d, want %d", got, n)
							}
						})
					}
				}
			}
		}
	}
}

// TestRecordV2_WholeResponseDropped_LongShiftWithByteGapStopsUnderFlatCounter
// verifies that a whole response dropped on a long-lived proxyless TCP
// byte-offset connection past maxOverlapHold stops fail-closed with zero wrong
// mocks under flat, rose-once, and always-new hook-loss counters.
func TestRecordV2_WholeResponseDropped_LongShiftWithByteGapStopsUnderFlatCounter(t *testing.T) {
	t.Parallel()
	for _, n := range []int{maxOverlapHold + 15, 300} {
		for _, closeAtEnd := range []bool{false, true} {
			for _, ctr := range makeHookLossCounterCases() {
				n, closeAtEnd, ctr := n, closeAtEnd, ctr
				t.Run(fmt.Sprintf("n=%d/close=%v/%s", n, closeAtEnd, ctr.name), func(t *testing.T) {
					t.Parallel()
					xs, checkWrong := selectOnlyTraffic(t, n)
					client, server := onTheWire(xs, 16384)
					client, server = renumberByteOffset(client, server, map[int]bool{2: true})
					rec := recordPushedWithHookLossOpt(t, client, server, closeAtEnd, 15*time.Second, true, ctr.hookLoss, ctr.baseline, "")
					if !rec.returned {
						t.Fatalf("RecordV2 did not stop at maxOverlapHold")
					}
					if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
						t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
					}
					requireWholeDropStopped(t, rec)
					if !strings.Contains(rec.err.Error(), "per-connection capture loss") {
						t.Fatalf("err = %v, want per-connection capture loss cause", rec.err)
					}
					if got := queryMocks(rec.mocks); got != 2 {
						t.Fatalf("queryMocks = %d, want 2", got)
					}
				})
			}
		}
	}
}

// TestRecordV2_WholeResponseDropped_LongShiftWithConnSeqHoleStopsUnderFlatCounter
// verifies that a whole response dropped with a sequential ConnSeq hole on a
// long-lived connection past maxOverlapHold stops fail-closed with zero wrong
// mocks under flat, rose-once, and always-new hook-loss counters.
func TestRecordV2_WholeResponseDropped_LongShiftWithConnSeqHoleStopsUnderFlatCounter(t *testing.T) {
	t.Parallel()
	for _, n := range []int{maxOverlapHold + 15, 300} {
		for _, closeAtEnd := range []bool{false, true} {
			for _, ctr := range makeHookLossCounterCases() {
				n, closeAtEnd, ctr := n, closeAtEnd, ctr
				t.Run(fmt.Sprintf("n=%d/close=%v/%s", n, closeAtEnd, ctr.name), func(t *testing.T) {
					t.Parallel()
					xs, checkWrong := selectOnlyTraffic(t, n)
					client, server := onTheWire(xs, 16384)
					server = append(server[:2], server[3:]...)
					rec := recordPushedWithHookLossOpt(t, client, server, closeAtEnd, 15*time.Second, true, ctr.hookLoss, ctr.baseline, "")
					if !rec.returned {
						t.Fatalf("RecordV2 did not stop at maxOverlapHold")
					}
					if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
						t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
					}
					requireWholeDropStopped(t, rec)
					if got := queryMocks(rec.mocks); got != 2 {
						t.Fatalf("queryMocks = %d, want 2", got)
					}
				})
			}
		}
	}
}

// TestRecordV2_UnknownProvenancePipelineFailsClosedAtCap verifies that an
// unmarked, non-byte-offset long-overlapping stream (unknown provenance) fails
// closed at maxOverlapHold rather than evicting unconfirmed exchanges.
func TestRecordV2_UnknownProvenancePipelineFailsClosedAtCap(t *testing.T) {
	t.Parallel()
	xs, checkWrong := selectOnlyTraffic(t, maxOverlapHold+15)
	client, server := buildSlidingPipelineChunks(xs, 2)
	rec := recordChunks(t, client, server, false, 15*time.Second)
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold on unknown-provenance stream")
	}
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if !strings.Contains(rec.err.Error(), "capture could not be proven lossless") {
		t.Fatalf("err = %v, want capture could not be proven lossless cause", rec.err)
	}
	if got := queryMocks(rec.mocks); got != 0 {
		t.Fatalf("queryMocks = %d, want 0", got)
	}
}

// TestRecordV2_TwoConnections_IsolatedLossAndHealthyPipeline verifies that a
// whole-response drop on connection X fails X closed with zero wrong mocks
// without affecting a concurrent healthy pipeline on connection Y (both marked
// relay and proxyless TCP byte-offset producers) sharing the same node-wide
// hook-loss counter.
func TestRecordV2_TwoConnections_IsolatedLossAndHealthyPipeline(t *testing.T) {
	t.Parallel()
	for _, producer := range []string{"relay", "byte-offset"} {
		for _, ctr := range makeHookLossCounterCases() {
			producer, ctr := producer, ctr
			t.Run(fmt.Sprintf("%s/%s", producer, ctr.name), func(t *testing.T) {
				t.Parallel()
				xsX, checkX := selectOnlyTraffic(t, 300)
				var cX, sX []fakeconn.Chunk
				var cfgX, cfgY func(*supervisor.Session)
				if producer == "byte-offset" {
					cX, sX = onTheWire(xsX, 16384)
					cX, sX = renumberByteOffset(cX, sX, map[int]bool{2: true})
				} else {
					xsX[2].reply = nil
					cX, sX = onTheWire(xsX, 16384)
					cfgX = func(s *supervisor.Session) {
						s.MarkLosslessRelay()
						s.MarkCaptureLoss()
					}
					cfgY = func(s *supervisor.Session) { s.MarkLosslessRelay() }
				}
				xsY, checkY := selectOnlyTraffic(t, 200)
				cY, sY := buildSlidingPipelineChunks(xsY, 3)
				if producer == "byte-offset" {
					cY, sY = renumberByteOffset(cY, sY, nil)
				}
				var recX, recY recording
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					recX = recordPushedWithSessionOpt(t, cX, sX, false, 15*time.Second, true, ctr.hookLoss, ctr.baseline, "", cfgX)
				}()
				go func() {
					defer wg.Done()
					recY = recordPushedWithSessionOpt(t, cY, sY, true, time.Minute, true, ctr.hookLoss, ctr.baseline, "", cfgY)
				}()
				wg.Wait()
				if !recX.returned {
					t.Fatalf("conn X did not stop at maxOverlapHold")
				}
				if w := checkX(recX.mocks); len(w) > 0 {
					t.Fatalf("conn X recorded %d wrong mock(s); first: %s", len(w), w[0])
				}
				requireWholeDropStopped(t, recX)
				if !strings.Contains(recX.err.Error(), "per-connection capture loss") {
					t.Fatalf("conn X err = %v, want per-connection capture loss cause", recX.err)
				}
				if got := queryMocks(recX.mocks); got != 2 {
					t.Fatalf("conn X queryMocks = %d, want 2", got)
				}
				if recY.err != nil {
					t.Fatalf("conn Y err = %v, want nil", recY.err)
				}
				if w := checkY(recY.mocks); len(w) > 0 {
					t.Fatalf("conn Y recorded %d wrong mock(s); first: %s", len(w), w[0])
				}
				if recY.stops != 0 {
					t.Fatalf("conn Y stops = %d, want 0", recY.stops)
				}
				if got := queryMocks(recY.mocks); got != 200 {
					t.Fatalf("conn Y queryMocks = %d, want 200", got)
				}
			})
		}
	}
}

// TestRecordV2_LosslessRelayMarker_Behavior verifies that a session marked as
// a lossless relay never stops a healthy sustained pipeline (even with a noisy
// agent-wide counter or sparse ConnSeqs), while an explicit per-connection
// MarkCaptureLoss or DestStream SeqNo hole causes it to stop fail-closed at
// cap with zero wrong mocks.
func TestRecordV2_LosslessRelayMarker_Behavior(t *testing.T) {
	t.Parallel()
	runCase := func(t *testing.T, markLoss, seqNoHole bool) (queryCount int, wrong []string, stops int64, recErr error) {
		t.Helper()
		const n = maxOverlapHold + 20
		xs, checkWrong := selectOnlyTraffic(t, n)
		var client, server []fakeconn.Chunk
		expectStop := markLoss || seqNoHole
		if expectStop {
			xs[2].reply = nil
			client, server = onTheWire(xs, 16384)
			if seqNoHole {
				for i := range server {
					seq := uint64(i + 1)
					if i >= 2 {
						seq++ // skip SeqNo 3 where server[2] was dropped
					}
					server[i].SeqNo = seq
				}
			}
		} else {
			client, server = buildSlidingPipelineChunks(xs, 2)
			// Introduce a synthetic ConnSeq gap (e.g. a non-data numbered event)
			// to prove the lossless relay marker allows sparse ConnSeqs unless
			// MarkCaptureLoss or a DestStream SeqNo hole is observed.
			for i := 4; i < len(client); i++ {
				client[i].ConnSeq += 10
			}
			for i := 4; i < len(server); i++ {
				server[i].ConnSeq += 10
			}
		}
		logger := zap.NewNop()
		h := newV2Harness(t)
		h.logger, h.sess.Logger = logger, logger
		mocksCh := make(chan *models.Mock, n+16)
		h.sess.Mocks = mocksCh
		h.sess.Orphans = &orphanSpans{}
		h.sess.Mgr = syncMock.New(nil)
		var stopCount atomic.Int64
		h.sess.OnStop = func(time.Time) { stopCount.Add(1) }
		h.sess.MarkLosslessRelay()
		if markLoss {
			h.sess.MarkCaptureLoss()
		}
		var noisy atomic.Uint64
		ctx := supervisor.WithHookLossCount(context.Background(), func() uint64 { return noisy.Add(1) })
		h.sess.Ctx = ctx

		greetingBuf := cannedHandshakeV10(t)
		greeting, err := connphase.DecodeHandshakeV10(ctx, logger, greetingBuf[4:])
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- recordV2NoPanic(t, ctx, logger, h.sess) }()

		now := time.Now()
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
		h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}

		stopPush := make(chan struct{})
		var pushWG sync.WaitGroup
		pushWG.Add(2)
		go func() {
			defer pushWG.Done()
			for _, c := range client {
				c.ReadAt = now.Add(time.Millisecond)
				select {
				case h.clientCh <- c:
				case <-stopPush:
					return
				}
			}
			if !expectStop {
				close(h.clientCh)
			}
		}()
		go func() {
			defer pushWG.Done()
			for _, s := range server {
				s.ReadAt = now.Add(time.Millisecond)
				select {
				case h.destCh <- s:
				case <-stopPush:
					return
				}
			}
			if !expectStop {
				close(h.destCh)
			}
		}()
		select {
		case recErr = <-done:
		case <-time.After(10 * time.Second):
			close(stopPush)
			pushWG.Wait()
			if expectStop {
				h.closeStreams()
			}
			recErr = <-done
			close(mocksCh)
			return 0, nil, stopCount.Load(), fmt.Errorf("timed out waiting for RecordV2 (err=%v)", recErr)
		}
		close(stopPush)
		pushWG.Wait()
		if expectStop {
			h.closeStreams()
		}
		close(mocksCh)
		var got []*models.Mock
		for m := range mocksCh {
			got = append(got, m)
		}
		return queryMocks(got), checkWrong(got), stopCount.Load(), recErr
	}

	t.Run("lossless-relay-never-stops", func(t *testing.T) {
		t.Parallel()
		q, w, stops, err := runCase(t, false, false)
		if err != nil || len(w) > 0 || stops != 0 || q != maxOverlapHold+20 {
			t.Fatalf("got q=%d wrong=%v stops=%d err=%v, want q=%d wrong=0 stops=0 err=nil", q, w, stops, err, maxOverlapHold+20)
		}
	})
	t.Run("relay-with-capture-loss-stops-at-cap", func(t *testing.T) {
		t.Parallel()
		q, w, stops, err := runCase(t, true, false)
		if !errors.Is(err, ErrFramingLost) || len(w) > 0 || stops != 1 || q != 2 {
			t.Fatalf("got q=%d wrong=%v stops=%d err=%v, want q=2 wrong=0 stops=1 ErrFramingLost", q, w, stops, err)
		}
	})
	t.Run("relay-with-dest-seqno-hole-stops-at-cap", func(t *testing.T) {
		t.Parallel()
		q, w, stops, err := runCase(t, false, true)
		if !errors.Is(err, ErrFramingLost) || len(w) > 0 || stops != 1 || q != 2 {
			t.Fatalf("got q=%d wrong=%v stops=%d err=%v, want q=2 wrong=0 stops=1 ErrFramingLost", q, w, stops, err)
		}
	})
}

// TestConnLossTracker_EdgeCases verifies per-connection continuity tracking
// across multi-chunk recv splits, 2 GiB copied_seq wraparound resets, synthetic
// non-byte-offset counters, DestStream SeqNo holes, TCP byte gaps, short groups
// closed by 0/1 resets, and over-long groups.
func TestConnLossTracker_EdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("multi-chunk-split-no-false-positive", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		// Single 70 KiB recv split into 32 KiB + 32 KiB + 6 KiB sharing ConnSeq.
		seq1 := uint32(1000+70000) << 1
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq1, Bytes: make([]byte, 32768)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq1, Bytes: make([]byte, 32768)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq1, Bytes: make([]byte, 4464)})
		// Next recv: 11 bytes.
		seq2 := uint32(1000+70011) << 1
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq2, Bytes: make([]byte, 11)})
		seq3 := uint32(1000+70022) << 1
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq3, Bytes: make([]byte, 11)})
		if !tr.isByteOffsetLossless() || tr.hasConfirmedByteGap() || tr.hasDestSeqNoHole() {
			t.Fatal("multi-chunk recv split triggered false positive")
		}
	})

	t.Run("2GiB-wraparound-and-zero-connseq-reconfirms-cleanly", func(t *testing.T) {
		tr := newConnLossTracker()
		base := uint32(0x7fffffd0)
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: (base << 1) | 1, Bytes: make([]byte, 16)})
		// +32 bytes advances to 0x7ffffff0.
		seq1 := ((base + 32) & 0x7fffffff) << 1
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq1, Bytes: make([]byte, 32)})
		// +16 bytes wraps cleanly to copied_seq=0 -> unorderedConnSeq=1.
		// Must clear byteModeConfirmed until a subsequent anchored group finalizes.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: make([]byte, 16)})
		if tr.isByteOffsetLossless() {
			t.Fatal("byte-offset losslessness must stay false immediately after 0/1 wraparound reset")
		}
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 20 << 1, Bytes: make([]byte, 20)})
		if tr.isByteOffsetLossless() {
			t.Fatal("byte-offset losslessness must stay false before post-reset anchored group finalizes")
		}
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 40 << 1, Bytes: make([]byte, 20)})
		if !tr.isByteOffsetLossless() || tr.hasConfirmedByteGap() {
			t.Fatal("2 GiB wraparound failed to restore positive byte-offset losslessness after anchored group finalized")
		}
	})

	t.Run("synthetic-plus2-counter-not-lossless-and-no-gap", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 2, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 4, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 6, Bytes: make([]byte, 50)})
		if tr.isByteOffsetLossless() {
			t.Fatal("synthetic +2 ConnSeq counter must not report byte-offset losslessness")
		}
		if tr.hasConfirmedByteGap() {
			t.Fatal("synthetic +2 ConnSeq counter falsely reported a confirmed byte gap")
		}
	})

	t.Run("dest-seqno-hole-detected", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, SeqNo: 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, SeqNo: 3, Bytes: make([]byte, 16)})
		if !tr.hasDestSeqNoHole() {
			t.Fatal("expected DestStream SeqNo hole to be detected")
		}
		if tr.isByteOffsetLossless() {
			t.Fatal("DestStream SeqNo hole must not report byte-offset losslessness")
		}
	})

	t.Run("byte-offset-gap-detected", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1050 << 1, Bytes: make([]byte, 50)})
		// 11 bytes dropped between 1050 and 1061; next recv is 50 bytes ending at 1111.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1111 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1161 << 1, Bytes: make([]byte, 50)})
		if !tr.hasConfirmedByteGap() {
			t.Fatal("expected TCP byte-offset gap to be reported")
		}
		if tr.isByteOffsetLossless() {
			t.Fatal("TCP byte-offset gap must not report byte-offset losslessness")
		}
	})

	t.Run("initial-zero-dest-ignores-trailing-client-anchor", func(t *testing.T) {
		tr := newConnLossTracker()
		// Stream starts with an unnumbered dest chunk (sets seenDestChunk=true,
		// leaving hasCopiedAnchor=false). A trailing client chunk must NOT anchor
		// prevCopied after a dest chunk has already been observed.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 100<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 500 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 550 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 600 << 1, Bytes: make([]byte, 50)})
		if tr.hasConfirmedByteGap() {
			t.Fatal("trailing client chunk after initial dest chunk raised false byte gap")
		}
		if !tr.isByteOffsetLossless() {
			t.Fatal("stream failed to confirm byte-offset losslessness after initial unnumbered dest chunk")
		}
	})

	t.Run("mid-pipeline-reset-carries-anchor-and-detects-next-drop", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1050 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1100 << 1, Bytes: make([]byte, 50)})
		if !tr.isByteOffsetLossless() {
			t.Fatal("expected confirmed byte-offset stream before reset")
		}
		// Reset chunk carries 50 bytes -> anchor advances to 1150, confirmed cleared.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: make([]byte, 50)})
		if tr.isByteOffsetLossless() {
			t.Fatal("must not report lossless right after 0/1 reset")
		}
		// 50 bytes dropped between 1150 and 1200; next 30-byte chunk ends at 1230.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1230 << 1, Bytes: make([]byte, 30)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1260 << 1, Bytes: make([]byte, 30)})
		if !tr.hasConfirmedByteGap() {
			t.Fatal("drop immediately after 0/1 reset did not set confirmed byte gap")
		}
		if tr.isByteOffsetLossless() {
			t.Fatal("drop immediately after 0/1 reset still reported lossless")
		}
	})

	t.Run("short-group-closed-by-zero-reset-marks-byte-gap", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1050 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1100 << 1, Bytes: make([]byte, 50)})
		// 50-byte response dropped; next 50-byte chunk opens a short group at 1200.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1200 << 1, Bytes: make([]byte, 50)})
		// Immediately closed by a ConnSeq=1 reset; subsequent chunks match cleanly.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1300 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1350 << 1, Bytes: make([]byte, 50)})
		if !tr.hasConfirmedByteGap() {
			t.Fatal("short dest group closed by 0/1 reset did not mark byte gap")
		}
		if tr.isByteOffsetLossless() {
			t.Fatal("short dest group closed by 0/1 reset still reported lossless")
		}
	})

	t.Run("over-long-group-disables-byte-mode", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1050 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1050<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1100 << 1, Bytes: make([]byte, 50)})
		if !tr.isByteOffsetLossless() {
			t.Fatal("expected byte-offset losslessness after confirmed groups")
		}
		// Over-long dest group: 50 bytes delivered while copied_seq only advanced by 10.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1110 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1160 << 1, Bytes: make([]byte, 50)})
		if tr.isByteOffsetLossless() {
			t.Fatal("over-long dest group must disable positive byte-offset losslessness")
		}
		if tr.hasConfirmedByteGap() {
			t.Fatal("over-long dest group must not report a byte gap")
		}
	})

	t.Run("unconfirmed-byte-gap-not-lossless-or-confirmed", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		// First dest group has bytes < exp (50 < 100), so byteModeConfirmed stays false.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1100 << 1, Bytes: make([]byte, 50)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1200 << 1, Bytes: make([]byte, 50)})
		if tr.hasConfirmedByteGap() {
			t.Fatal("unconfirmed byte gap must not report confirmed byte gap before byte mode confirms")
		}
		if tr.isByteOffsetLossless() {
			t.Fatal("unconfirmed stream must not report byte-offset losslessness")
		}
	})

	t.Run("unconfirmed-single-dest-group-not-lossless", func(t *testing.T) {
		tr := newConnLossTracker()
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1000<<1 | 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1050 << 1, Bytes: make([]byte, 50)})
		if tr.hasConfirmedByteGap() {
			t.Fatal("single unfinalized dest group reported false byte gap")
		}
		if tr.isByteOffsetLossless() {
			t.Fatal("single unfinalized dest group must not report byte-offset losslessness")
		}
	})

	t.Run("consecutive-zero-reset-slices-carry-anchor", func(t *testing.T) {
		tr := newConnLossTracker()
		base := uint32(0x7fffffc0)
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: (base << 1) | 1, Bytes: make([]byte, 16)})
		// +32 bytes advances to 0x7fffffe0 and establishes an anchored dest group.
		seq1 := ((base + 32) & 0x7fffffff) << 1
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seq1, Bytes: make([]byte, 32)})
		// Wraparound recv of 32 bytes split into two consecutive ConnSeq=1 slices
		// (16 + 16 bytes) reaching copied_seq=0. Both slices must advance the anchor.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: make([]byte, 16)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: make([]byte, 16)})
		if tr.isByteOffsetLossless() {
			t.Fatal("byte-offset losslessness must stay false across consecutive 0/1 reset slices")
		}
		// Next anchored dest group (20 bytes) at copied_seq=20, finalized by the
		// following anchored group at copied_seq=40.
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 20 << 1, Bytes: make([]byte, 20)})
		tr.observe(fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 40 << 1, Bytes: make([]byte, 20)})
		if tr.hasConfirmedByteGap() {
			t.Fatal("consecutive 0/1 wraparound reset slices raised false byte gap")
		}
		if !tr.isByteOffsetLossless() {
			t.Fatal("consecutive 0/1 wraparound reset slices failed to carry byte-offset anchor")
		}
	})
}

// TestRecordV2_ByteOffsetPipeline_MidPipelineZeroResetNoFalsePositive verifies
// that a healthy depth-3 proxyless byte-offset pipeline sustaining past
// maxOverlapHold across a mid-pipeline ConnSeq=1 (2 GiB wraparound) dest reset
// with buffered trailing client chunks records every mock with zero stops.
func TestRecordV2_ByteOffsetPipeline_MidPipelineZeroResetNoFalsePositive(t *testing.T) {
	t.Parallel()
	const n = 200
	const w = 3
	for _, closeAtEnd := range []bool{true, false} {
		closeAtEnd := closeAtEnd
		t.Run(fmt.Sprintf("close=%v", closeAtEnd), func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := selectOnlyTraffic(t, n)
			client, server := buildSlidingPipelineChunks(xs, w)
			// Build byte-offset numbering wrapping across 2^31 at server[10],
			// where copied_seq lands on 0 -> ConnSeq=1 (unorderedConnSeq).
			type ev struct {
				c   fakeconn.Chunk
				srv bool
				i   int
			}
			var all []ev
			ci, si := 0, 0
			for ci < len(client) || si < len(server) {
				if si >= len(server) || (ci < len(client) && client[ci].CapturedBefore(server[si].ConnSeq)) {
					all = append(all, ev{client[ci], false, ci})
					ci++
				} else {
					all = append(all, ev{server[si], true, si})
					si++
				}
			}
			var preWrapBytes uint32
			for i := 0; i <= 10; i++ {
				preWrapBytes += uint32(len(server[i].Bytes))
			}
			copied := (uint32(1<<31) - preWrapBytes) & 0x7fffffff
			var c2, s2 []fakeconn.Chunk
			for _, e := range all {
				c := e.c
				if e.srv {
					copied = (copied + uint32(len(c.Bytes))) & 0x7fffffff
					if copied == 0 {
						c.ConnSeq = 1 // exact 2 GiB wraparound -> unorderedConnSeq
					} else {
						c.ConnSeq = copied << 1
					}
					s2 = append(s2, c)
				} else {
					c.ConnSeq = copied<<1 | 1
					c2 = append(c2, c)
				}
			}
			dl := time.Minute
			if !closeAtEnd {
				dl = 2 * time.Second
			}
			rec := recordChunks(t, c2, s2, closeAtEnd, dl)
			if closeAtEnd && rec.err != nil {
				t.Fatalf("RecordV2 err = %v, want nil", rec.err)
			}
			if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
				t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
			}
			if rec.stops != 0 {
				t.Fatalf("stops = %d, want 0 across mid-pipeline wraparound reset", rec.stops)
			}
			if got := queryMocks(rec.mocks); got != n {
				t.Fatalf("queryMocks = %d, want %d", got, n)
			}
		})
	}
}

// TestRecordV2_LosslessRelay_PriorResyncFailsClosedAtCap verifies that once a
// connection has undergone a per-connection framing resync (even on a session
// marked as a lossless relay with zero MarkCaptureLoss and retired lossResync),
// hitting maxOverlapHold fails closed with zero wrong mocks rather than evicting.
func TestRecordV2_LosslessRelay_PriorResyncFailsClosedAtCap(t *testing.T) {
	t.Parallel()
	kit := kitTraffic(t, []int{731, 361}, false)
	tail, checkTail := selectOnlyTraffic(t, maxOverlapHold+15)
	tail[2].reply = nil
	all := make([]exchange, 0, len(kit)+len(tail))
	all = append(all, kit...)
	all = append(all, tail...)
	client, server := onTheWire(all, 65536)
	// Truncate kit's first large SELECT response mid-packet to trigger a
	// per-connection hook-miss resync that completes and retires lossResync
	// well before tail's dropped whole response reaches maxOverlapHold.
	server[1].Bytes = server[1].Bytes[:3169]
	var counter atomic.Uint64
	rec := recordPushedWithSessionOpt(t, client, server, false, 15*time.Second, true,
		func() uint64 { return counter.Add(1) }, nil, "",
		func(s *supervisor.Session) { s.MarkLosslessRelay() })
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold after prior per-connection resync")
	}
	var tailMocks []*models.Mock
	for _, m := range rec.mocks {
		if len(m.Spec.MySQLRequests) == 0 {
			continue
		}
		if qp, ok := m.Spec.MySQLRequests[0].Message.(*mysql.QueryPacket); ok && strings.HasSuffix(qp.Query, " AS v") {
			tailMocks = append(tailMocks, m)
		}
	}
	if w := checkTail(tailMocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong tail mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if !strings.Contains(rec.err.Error(), "without draining to equilibrium") || !strings.Contains(rec.err.Error(), "per-connection capture loss") {
		t.Fatalf("err = %v, want overlap-cap stop with per-connection capture loss after resync completed", rec.err)
	}
	if len(tailMocks) != 2 {
		t.Fatalf("tailMocks = %d, want 2 (only SELECT 0/1 before dropped tail[2])", len(tailMocks))
	}
}

// TestRecordV2_UnconfirmedByteOffsetStreamFailsClosedAtCap verifies that a
// stream whose byte-offset parity has never been confirmed by a finalized dest
// group (byteModeConfirmed=false, pendingByteGap=false) fails closed at
// maxOverlapHold rather than evicting unconfirmed exchanges.
func TestRecordV2_UnconfirmedByteOffsetStreamFailsClosedAtCap(t *testing.T) {
	t.Parallel()
	const n = maxOverlapHold + 15
	xs, checkWrong := selectOnlyTraffic(t, n)
	var client []fakeconn.Chunk
	var combinedReply []byte
	for i, x := range xs {
		client = append(client, fakeconn.Chunk{
			Dir:     fakeconn.FromClient,
			ConnSeq: uint32(1000+i)<<1 | 1,
			Bytes:   x.command,
		})
		combinedReply = append(combinedReply, bytes.Join(x.reply, nil)...)
	}
	// All responses arrive in a single even-ConnSeq dest chunk, so
	// finalizeDestGroup never runs and byteModeConfirmed stays false.
	server := []fakeconn.Chunk{
		{
			Dir:     fakeconn.FromDest,
			ConnSeq: uint32(1000+n+len(combinedReply)) << 1,
			Bytes:   combinedReply,
		},
	}
	rec := recordChunks(t, client, server, false, 15*time.Second)
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold on unconfirmed byte-offset stream")
	}
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if !strings.Contains(rec.err.Error(), "capture could not be proven lossless") {
		t.Fatalf("err = %v, want capture could not be proven lossless cause", rec.err)
	}
	if got := queryMocks(rec.mocks); got != 0 {
		t.Fatalf("queryMocks = %d, want 0", got)
	}
}

// TestRecordV2_ByteOffsetOverLongGroupFailsClosedAtCap verifies that once a
// confirmed byte-offset stream observes an over-long dest group (more bytes
// delivered than copied_seq advanced), byte-offset losslessness is disabled so
// reaching maxOverlapHold fails closed rather than evicting.
func TestRecordV2_ByteOffsetOverLongGroupFailsClosedAtCap(t *testing.T) {
	t.Parallel()
	const prefix = 3
	const pipeN = maxOverlapHold + 15
	xs, checkWrong := selectOnlyTraffic(t, prefix+pipeN)
	var client, server []fakeconn.Chunk
	copied := uint32(1000)
	// Exchanges 0 and 1 confirm byte-offset mode cleanly.
	for i := 0; i < 2; i++ {
		client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: copied<<1 | 1, Bytes: xs[i].command})
		rep := bytes.Join(xs[i].reply, nil)
		copied += uint32(len(rep))
		server = append(server, fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, Bytes: rep})
	}
	// Exchange 2 carries an over-long dest group (copied_seq advances by 10
	// while reply is >50 bytes), disabling byte-offset confirmation.
	client = append(client, fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: copied<<1 | 1, Bytes: xs[2].command})
	rep2 := bytes.Join(xs[2].reply, nil)
	copied += 10
	server = append(server, fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, Bytes: rep2})

	// Follow with a depth-2 overlapping chain with matching byte advances so
	// pendingByteGap stays false and only the over-long disable triggers fail-closed.
	pipeClient, pipeServer := buildSlidingPipelineChunks(xs[prefix:], 2)
	type ev struct {
		c   fakeconn.Chunk
		srv bool
	}
	var all []ev
	ci, si := 0, 0
	for ci < len(pipeClient) || si < len(pipeServer) {
		if si >= len(pipeServer) || (ci < len(pipeClient) && pipeClient[ci].CapturedBefore(pipeServer[si].ConnSeq)) {
			all = append(all, ev{pipeClient[ci], false})
			ci++
		} else {
			all = append(all, ev{pipeServer[si], true})
			si++
		}
	}
	for _, e := range all {
		c := e.c
		if e.srv {
			copied += uint32(len(c.Bytes))
			c.ConnSeq = copied << 1
			server = append(server, c)
		} else {
			c.ConnSeq = copied<<1 | 1
			client = append(client, c)
		}
	}
	rec := recordChunks(t, client, server, false, 15*time.Second)
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold after over-long dest group")
	}
	if w := checkWrong(rec.mocks); len(w) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(w), w[0])
	}
	requireWholeDropStopped(t, rec)
	if !strings.Contains(rec.err.Error(), "capture could not be proven lossless") {
		t.Fatalf("err = %v, want capture could not be proven lossless cause", rec.err)
	}
	if got := queryMocks(rec.mocks); got != prefix {
		t.Fatalf("queryMocks = %d, want %d", got, prefix)
	}
}

// TestRecordV2_ByteOffsetPipeline_ZeroResetThenDropFailsClosed verifies that a
// whole-response drop immediately following a ConnSeq=1 (0/1 wraparound or
// unnumbered) dest chunk on a confirmed byte-offset pipeline fails closed at
// maxOverlapHold with zero wrong mocks rather than evicting shifted mocks.
func TestRecordV2_ByteOffsetPipeline_ZeroResetThenDropFailsClosed(t *testing.T) {
	t.Parallel()
	const n = 300
	for _, w := range []int{2, 8} {
		for _, ctr := range makeHookLossCounterCases() {
			w, ctr := w, ctr
			t.Run(fmt.Sprintf("w=%d/%s", w, ctr.name), func(t *testing.T) {
				t.Parallel()
				xs, checkWrong := selectOnlyTraffic(t, n)
				client, server := buildSlidingPipelineChunks(xs, w)
				c2, s2 := renumberByteOffset(client, server, map[int]bool{41: true})
				// Response 40 (immediately before dropped response 41) carries ConnSeq=1.
				s2[40].ConnSeq = 1
				rec := recordPushedWithHookLossOpt(t, c2, s2, false, 15*time.Second, true, ctr.hookLoss, ctr.baseline, "")
				if !rec.returned {
					t.Fatalf("RecordV2 did not stop at maxOverlapHold after 0/1 reset followed by drop")
				}
				if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
					t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
				}
				requireWholeDropStopped(t, rec)
				if !strings.Contains(rec.err.Error(), "without draining to equilibrium") || !strings.Contains(rec.err.Error(), "per-connection capture loss") {
					t.Fatalf("err = %v, want overlap-cap stop with per-connection capture loss cause", rec.err)
				}
			})
		}
	}
}

// TestRecordV2_ByteOffsetPipeline_ZeroResetUnconfirmedAtCapFailsClosed verifies
// that once a confirmed byte-offset stream receives a ConnSeq=1 dest chunk
// (exact 2 GiB wraparound), positive byte-offset losslessness stays cleared
// until a subsequent anchored even-ConnSeq dest group finalizes cleanly:
// hitting maxOverlapHold before that re-confirmation fails closed with
// "capture could not be proven lossless".
func TestRecordV2_ByteOffsetPipeline_ZeroResetUnconfirmedAtCapFailsClosed(t *testing.T) {
	t.Parallel()
	const n = maxOverlapHold + 15
	xs, checkWrong := selectOnlyTraffic(t, n)
	client, server := buildSlidingPipelineChunks(xs, 2)
	// Split the maxOverlapHold-th server response into two halves and align
	// copied_seq so the first half lands on exact 2 GiB wraparound (copied=0
	// -> ConnSeq=1) and the second half starts the next (still unfinalized)
	// even-ConnSeq group right as overlapHold reaches maxOverlapHold.
	idx := maxOverlapHold - 1
	mid := len(server[idx].Bytes) / 2
	var preWrapBytes uint32
	for i := 0; i < idx; i++ {
		preWrapBytes += uint32(len(server[i].Bytes))
	}
	preWrapBytes += uint32(mid)

	type ev struct {
		c   fakeconn.Chunk
		srv bool
		i   int
	}
	var all []ev
	ci, si := 0, 0
	for ci < len(client) || si < len(server) {
		if si >= len(server) || (ci < len(client) && client[ci].CapturedBefore(server[si].ConnSeq)) {
			all = append(all, ev{client[ci], false, ci})
			ci++
		} else {
			all = append(all, ev{server[si], true, si})
			si++
		}
	}
	copied := (uint32(1<<31) - preWrapBytes) & 0x7fffffff
	var c2, s2 []fakeconn.Chunk
	for _, e := range all {
		c := e.c
		if e.srv {
			if e.i == idx {
				copied = (copied + uint32(mid)) & 0x7fffffff
				p1 := fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: c.Bytes[:mid]}
				copied = (copied + uint32(len(c.Bytes)-mid)) & 0x7fffffff
				p2 := fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: copied << 1, Bytes: c.Bytes[mid:]}
				s2 = append(s2, p1, p2)
				continue
			}
			copied = (copied + uint32(len(c.Bytes))) & 0x7fffffff
			if copied == 0 {
				c.ConnSeq = 1
			} else {
				c.ConnSeq = copied << 1
			}
			s2 = append(s2, c)
		} else {
			c.ConnSeq = copied<<1 | 1
			c2 = append(c2, c)
		}
	}
	rec := recordChunks(t, c2, s2, false, 15*time.Second)
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold while byte-offset mode was unconfirmed after 0/1 reset")
	}
	if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
	}
	requireWholeDropStopped(t, rec)
	if !strings.Contains(rec.err.Error(), "capture could not be proven lossless") {
		t.Fatalf("err = %v, want capture could not be proven lossless cause", rec.err)
	}
}

// TestRecordV2_ByteOffsetPipeline_ShortGroupClosedByZeroResetFailsClosed
// verifies that when a dropped response leaves the immediately preceding dest
// group short and the next dest chunk carries ConnSeq=1 (0/1 wraparound reset),
// the open short group is finalized before the reset so reaching maxOverlapHold
// fails closed with zero wrong mocks even when all later groups match cleanly.
func TestRecordV2_ByteOffsetPipeline_ShortGroupClosedByZeroResetFailsClosed(t *testing.T) {
	t.Parallel()
	const n = 200
	xs, checkWrong := selectOnlyTraffic(t, n)
	client, server := buildSlidingPipelineChunks(xs, 2)
	// Drop response 38: response 39 (index 38 in s2) opens a short dest group;
	// response 40 (index 39 in s2) carries ConnSeq=1 to close that short group
	// via the 0/1 reset path while responses 41..199 continue with exact byte
	// advances.
	c2, s2 := renumberByteOffset(client, server, map[int]bool{38: true})
	s2[39].ConnSeq = 1
	rec := recordChunks(t, c2, s2, false, 15*time.Second)
	if !rec.returned {
		t.Fatalf("RecordV2 did not stop at maxOverlapHold when short group was closed by 0/1 reset")
	}
	if wErr := checkWrong(rec.mocks); len(wErr) > 0 {
		t.Fatalf("recorded %d wrong mock(s); first: %s", len(wErr), wErr[0])
	}
	requireWholeDropStopped(t, rec)
	if !strings.Contains(rec.err.Error(), "without draining to equilibrium") || !strings.Contains(rec.err.Error(), "per-connection capture loss") {
		t.Fatalf("err = %v, want overlap-cap stop with per-connection capture loss cause", rec.err)
	}
}

// TestOverlapHold_BatchEviction verifies that evictToCap releases a batch down
// to overlapEvictTargetCount / overlapEvictTargetBytes instead of 1-by-1.
func TestOverlapHold_BatchEviction(t *testing.T) {
	t.Parallel()
	h := newV2Harness(t)
	var o overlapHold
	emitted := 0
	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	for i := 0; i < maxOverlapHold; i++ {
		o.holdAnswered(h.sess, t0.Add(time.Duration(i)*time.Millisecond), uint32(10+i), 1024, func() { emitted++ })
	}
	o.evictToCap(h.sess)
	wantEvicted := maxOverlapHold - overlapEvictTargetCount
	if emitted != wantEvicted || o.answeredCount != overlapEvictTargetCount {
		t.Fatalf("after batch evict: emitted=%d remaining=%d, want %d/%d", emitted, o.answeredCount, wantEvicted, overlapEvictTargetCount)
	}
	wantHold := t0.Add(time.Duration(wantEvicted) * time.Millisecond)
	if got := h.sess.ClientStream.HeldFrom(); !got.Equal(wantHold) {
		t.Fatalf("HeldFrom after batch evict = %v, want %v", got, wantHold)
	}
}

// TestOverlapHold_EvictStopsAtPendingPrepare verifies that evictToCap never
// evicts past an unresolved pendingPrepare slot and keeps HoldFrom pinned to it.
func TestOverlapHold_EvictStopsAtPendingPrepare(t *testing.T) {
	t.Parallel()
	h := newV2Harness(t)
	var o overlapHold
	var order []string
	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	tPrep := t0.Add(time.Millisecond)
	o.holdAnswered(h.sess, t0, 10, 1024, func() { order = append(order, "first") })
	installPrep := o.reservePrepare(h.sess, tPrep, 12, 1024)
	for i := 0; i < maxOverlapHold; i++ {
		idx := i
		o.holdAnswered(h.sess, tPrep.Add(time.Duration(i+1)*time.Millisecond), uint32(14+i), 1024, func() {
			order = append(order, fmt.Sprintf("after-%d", idx))
		})
	}
	o.evictToCap(h.sess)
	// Only "first" may have been evicted; the pendingPrepare slot must stop eviction.
	if len(order) != 1 || order[0] != "first" {
		t.Fatalf("evicted order = %v, want only [first] before pendingPrepare", order)
	}
	if len(o.items) == 0 || !o.items[0].pendingPrepare {
		t.Fatalf("expected unresolved pendingPrepare to remain at items[0], got %+v", o.items)
	}
	if got := h.sess.ClientStream.HeldFrom(); !got.Equal(tPrep) {
		t.Fatalf("HeldFrom = %v, want %v (pinned at pendingPrepare)", got, tPrep)
	}
	// Installing the PREPARE callback must populate the reserved slot in place
	// rather than emitting immediately out of order.
	installPrep(func() { order = append(order, "prepare") })
	if len(order) != 1 {
		t.Fatalf("installing prepare emitted early: order=%v", order)
	}
	o.flush(h.sess)
	if len(order) < 3 || order[1] != "prepare" || order[2] != "after-0" {
		t.Fatalf("final emission order = %v, want [first prepare after-0 ...]", order)
	}
}

// TestOverlapHold_ReservedPrepareDiscardedNeverEmits verifies that once
// overlapHold.discard drops a chain, a previously reserved PREPARE callback
// sees the incremented discardGen and never emits its mock.
func TestOverlapHold_ReservedPrepareDiscardedNeverEmits(t *testing.T) {
	t.Parallel()
	h := newV2Harness(t)
	var o overlapHold
	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	installPrep := o.reservePrepare(h.sess, t0, 10, 1024)
	o.discard(h.sess, t0)
	emitted := 0
	installPrep(func() { emitted++ })
	if emitted != 0 {
		t.Fatalf("discarded reserved PREPARE emitted %d mock(s), want 0", emitted)
	}
}

// TestClientHasCommandBefore_OrderDeliveredBetweenPeekAndCheck verifies that
// when ClientStream is empty on the initial non-blocking peek and Session.Order
// reports streamed=true with Consumed() < end (because the chunk arrived right
// between the peek and the Order query), clientHasCommandBefore re-peeks and
// observes the chunk captured before limit.
func TestClientHasCommandBefore_OrderDeliveredBetweenPeekAndCheck(t *testing.T) {
	t.Parallel()
	h := newV2Harness(t)
	payload := []byte("cmd")
	var delivered atomic.Bool
	h.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
		if dir != fakeconn.FromClient {
			return 0, true, nil
		}
		if delivered.CompareAndSwap(false, true) {
			// Simulate the chunk landing on ClientStream between the initial
			// non-blocking PeekOrStop(closedStop) and Session.Order returning ok.
			h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 10, Bytes: payload}
		}
		return int64(len(payload)), true, nil
	}
	// Pass settle=0 so only the Session.Order re-peek path can observe the chunk.
	got, err := clientHasCommandBefore(context.Background(), h.sess, 20, 0)
	if err != nil {
		t.Fatalf("clientHasCommandBefore returned unexpected err: %v", err)
	}
	if !got {
		t.Fatal("clientHasCommandBefore returned false when chunk landed between initial peek and Order ok")
	}
}

// TestRecordV2_OverlapHold_ClientDeadlineDoesNotFlushHeldChain verifies that
// when ClientStream fails with a read deadline / cancellation while an overlap
// chain is held, the held chain is discarded rather than flushed (only clean
// io.EOF / fakeconn.ErrClosed may flush held exchanges at client stream end).
func TestRecordV2_OverlapHold_ClientDeadlineDoesNotFlushHeldChain(t *testing.T) {
	t.Parallel()
	xs, _ := selectOnlyTraffic(t, 2)
	stmtClose := wrapPacket([]byte{mysql.COM_STMT_CLOSE, 1, 0, 0, 0}, 0)
	seq := uint64(handshakeChunks)
	next := func() uint32 { seq++; return fakeconn.ConnSeqOf(seq) }
	// c0, c1, stmtClose all captured before r0 and r1: after processing c0/r0,
	// c1/r1, and stmtClose (no-response), the recorder loops back to read the
	// next command on ClientStream while overlapHold is active.
	client := []fakeconn.Chunk{
		{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[0].command},
		{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: xs[1].command},
		{Dir: fakeconn.FromClient, ConnSeq: next(), Bytes: stmtClose},
	}
	server := []fakeconn.Chunk{
		{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[0].reply, nil)},
		{Dir: fakeconn.FromDest, ConnSeq: next(), Bytes: bytes.Join(xs[1].reply, nil)},
	}

	logger := zap.NewNop()
	h := newV2Harness(t)
	h.logger, h.sess.Logger = logger, logger
	mocksCh := make(chan *models.Mock, 32)
	h.sess.Mocks = mocksCh
	h.sess.Orphans = &orphanSpans{}
	h.sess.Mgr = syncMock.New(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.sess.Ctx = ctx

	greetingBuf := cannedHandshakeV10(t)
	greeting, err := connphase.DecodeHandshakeV10(ctx, logger, greetingBuf[4:])
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- recordV2NoPanic(t, ctx, logger, h.sess) }()

	now := time.Now()
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
	h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
	h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}
	for _, c := range client {
		c.ReadAt = now.Add(time.Millisecond)
		h.clientCh <- c
	}
	for _, s := range server {
		s.ReadAt = now.Add(time.Millisecond)
		h.destCh <- s
	}

	// Wait until overlapHold is active and the recorder is blocked waiting for
	// the next command on ClientStream.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !h.sess.ClientStream.HeldFrom().IsZero() {
			if w, _ := h.sess.ClientStream.Waiting(); w {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.sess.ClientStream.HeldFrom().IsZero() {
		t.Fatal("expected overlapHold to remain active before ClientStream deadline")
	}

	// Cancel context and close ClientStream (as supervisor abort does):
	// ClientStream returns fakeconn.ErrClosed while ctx is cancelled, which
	// must NOT flush the held overlap chain.
	cancel()
	_ = h.sess.ClientStream.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		h.closeStreams()
		<-done
		t.Fatal("RecordV2 did not exit after cancelled ClientStream close")
	}
	h.closeStreams()
	close(mocksCh)
	var got []*models.Mock
	for m := range mocksCh {
		got = append(got, m)
	}
	if q := queryMocks(got); q != 0 {
		t.Fatalf("queryMocks = %d after cancelled ClientStream close, want 0 (cancelled client end must not flush held overlap chain)", q)
	}
}

// TestOverlapOrderCheckFailsClosedOnInterruption verifies that when a whole
// response is dropped, the next client command is still in flight (so
// ClientStream has a ConnSeq gap before the next response), and the overlap
// order check is interrupted (ClientStream closed with fakeconn.ErrClosed,
// clean io.EOF with Consumed() < end, Session.Order refusing with changed=nil,
// or Session.Order flagging a new capture loss), the recorder fails closed
// with zero mis-paired mocks and records a named loss rather than returning
// false from clientHasCommandBefore and pairing q1 with r2.
func TestOverlapOrderCheckFailsClosedOnInterruption(t *testing.T) {
	t.Parallel()

	runScenario := func(t *testing.T, mode string) {
		t.Helper()
		xs, checkWrong := selectOnlyTraffic(t, 3)
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		h := newV2Harness(t)
		h.logger, h.sess.Logger = logger, logger
		mocksCh := make(chan *models.Mock, 32)
		h.sess.Mocks = mocksCh
		orphans := &orphanSpans{}
		h.sess.Orphans = orphans
		h.sess.Mgr = syncMock.New(nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.sess.Ctx = ctx

		greetingBuf := cannedHandshakeV10(t)
		greeting, err := connphase.DecodeHandshakeV10(ctx, logger, greetingBuf[4:])
		if err != nil {
			t.Fatal(err)
		}

		// Seq layout:
		//   1: greeting, 2: handshake resp, 3: ok
		//   4: q0, 5: r0 (healthy exchange)
		//   6: q1, (r1 dropped whole!), 7: q2 in-flight (never lands), 8: r2
		const (
			seqGreeting = 1
			seqHSResp   = 2
			seqOK       = 3
			seqQ0       = 4
			seqR0       = 5
			seqQ1       = 6
			seqR2       = 8 // gap past seqQ1 (simulating dropped r1 + in-flight q2 at seq 7)
		)

		orderWaiting := make(chan struct{})
		orderChanged := make(chan struct{})
		var waitingOnce sync.Once
		var orderCalls atomic.Int32
		h.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
			if dir != fakeconn.FromClient {
				return 0, true, nil
			}
			if seq < seqR2 {
				return h.sess.ClientStream.Consumed(), true, nil
			}
			switch mode {
			case "clean_eof_order_flags_loss":
				// Mirrors onClosedTarget / Order observing a CloseInFlight
				// tombstone after ClientStream already reached io.EOF.
				h.sess.MarkCaptureLoss()
				return h.sess.ClientStream.Consumed(), true, nil
			case "clean_eof_consumed_less_than_end":
				// Order confirms an in-flight chunk was captured before seqR2
				// (end > Consumed()), so clean io.EOF before end is incomplete.
				return h.sess.ClientStream.Consumed() + int64(len(xs[2].command)), true, nil
			case "order_refuses_with_nil_changed":
				// Order cannot confirm and supplies no wake channel.
				return 0, false, nil
			case "order_flags_loss_mid_wait":
				if orderCalls.Add(1) > 1 {
					h.sess.MarkCaptureLoss()
					return h.sess.ClientStream.Consumed(), true, nil
				}
			}
			waitingOnce.Do(func() { close(orderWaiting) })
			return 0, false, orderChanged
		}

		done := make(chan error, 1)
		go func() { done <- recordV2NoPanic(t, ctx, logger, h.sess) }()

		now := time.Now()
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqGreeting, Bytes: greetingBuf, ReadAt: now}
		h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqHSResp, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqOK, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}

		// Exchange 0: q0 -> r0 (healthy, must be recorded).
		h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqQ0, Bytes: xs[0].command, ReadAt: now.Add(time.Millisecond)}
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR0, Bytes: bytes.Join(xs[0].reply, nil), ReadAt: now.Add(2 * time.Millisecond)}

		// Exchange 1: q1 sent, r1 dropped whole, q2 in-flight, r2 arrives at seqR2.
		h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqQ1, Bytes: xs[1].command, ReadAt: now.Add(3 * time.Millisecond)}
		clientClosed := false
		switch mode {
		case "client_closed_without_ctx_cancel":
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR2, Bytes: bytes.Join(xs[2].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
			select {
			case <-orderWaiting:
			case <-time.After(3 * time.Second):
				t.Fatal("recorder never entered Session.Order wait for seqR2")
			}
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if w, _ := h.sess.ClientStream.Waiting(); w {
					break
				}
				time.Sleep(time.Millisecond)
			}
			// Close ClientStream without cancelling ctx (non-EOF stream error).
			_ = h.sess.ClientStream.Close()
		case "clean_eof_order_flags_loss", "clean_eof_consumed_less_than_end":
			q1Consumed := int64(len(cannedHandshakeResponse41(t, 1, false)) + len(xs[0].command) + len(xs[1].command))
			dl := time.Now().Add(3 * time.Second)
			for h.sess.ClientStream.Consumed() < q1Consumed && time.Now().Before(dl) {
				time.Sleep(time.Millisecond)
			}
			if h.sess.ClientStream.Consumed() < q1Consumed {
				t.Fatalf("q1 not consumed before timeout: consumed=%d want>=%d", h.sess.ClientStream.Consumed(), q1Consumed)
			}
			close(h.clientCh)
			clientClosed = true
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR2, Bytes: bytes.Join(xs[2].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
		case "order_refuses_with_nil_changed":
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR2, Bytes: bytes.Join(xs[2].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
		case "client_closed_before_peek":
			// Wait until q1 has been consumed, then cancel+close ClientStream
			// before delivering r2 so the initial non-blocking PeekOrStop hits ErrClosed.
			q1Consumed := int64(len(cannedHandshakeResponse41(t, 1, false)) + len(xs[0].command) + len(xs[1].command))
			dl := time.Now().Add(3 * time.Second)
			for h.sess.ClientStream.Consumed() < q1Consumed && time.Now().Before(dl) {
				time.Sleep(time.Millisecond)
			}
			if h.sess.ClientStream.Consumed() < q1Consumed {
				t.Fatalf("q1 not consumed before timeout: consumed=%d want>=%d", h.sess.ClientStream.Consumed(), q1Consumed)
			}
			cancel()
			_ = h.sess.ClientStream.Close()
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR2, Bytes: bytes.Join(xs[2].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
		case "order_flags_loss_mid_wait":
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR2, Bytes: bytes.Join(xs[2].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
			select {
			case <-orderWaiting:
			case <-time.After(3 * time.Second):
				t.Fatal("recorder never entered Session.Order wait for seqR2")
			}
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if w, _ := h.sess.ClientStream.Waiting(); w {
					break
				}
				time.Sleep(time.Millisecond)
			}
			close(orderChanged)
		default:
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR2, Bytes: bytes.Join(xs[2].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
			select {
			case <-orderWaiting:
			case <-time.After(3 * time.Second):
				t.Fatal("recorder never entered Session.Order wait for seqR2")
			}
			// Let clientHasCommandBefore enter PeekOrStop(orderChanged).
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if w, _ := h.sess.ClientStream.Waiting(); w {
					break
				}
				time.Sleep(time.Millisecond)
			}
			// Close ClientStream while waiting on orderChanged (ErrClosed).
			cancel()
			_ = h.sess.ClientStream.Close()
		}

		var recErr error
		select {
		case recErr = <-done:
		case <-time.After(5 * time.Second):
			if clientClosed {
				close(h.destCh)
			} else {
				h.closeStreams()
			}
			err := <-done
			t.Fatalf("RecordV2 did not exit after interruption (err=%v)", err)
		}
		if clientClosed {
			close(h.destCh)
		} else {
			h.closeStreams()
		}
		close(mocksCh)

		var got []*models.Mock
		for m := range mocksCh {
			got = append(got, m)
		}
		if bad := checkWrong(got); len(bad) > 0 {
			t.Fatalf("emitted %d wrong mock(s) (%v); first: %s", len(bad), mode, bad[0])
		}
		if q := queryMocks(got); q != 1 {
			t.Fatalf("queryMocks = %d, want 1 (only healthy q0->r0 before drop)", q)
		}
		switch mode {
		case "client_closed_without_ctx_cancel", "clean_eof_order_flags_loss",
			"clean_eof_consumed_less_than_end", "order_refuses_with_nil_changed",
			"order_flags_loss_mid_wait":
			if !errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("RecordV2 err = %v, want wrapping ErrFramingLost when ctx is still active", recErr)
			}
		default:
			if recErr != nil && !errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("RecordV2 err = %v, want nil (ctx cancelled) or ErrFramingLost", recErr)
			}
		}
		if !h.sess.HasCaptureLoss() {
			t.Fatal("expected sess.HasCaptureLoss() == true on interrupted overlap order check")
		}
		if orphans.count() == 0 {
			t.Fatal("expected named left-out orphan window recorded via ReportStoppedOn")
		}
		sawIncompleteMark := false
		for _, entry := range logs.All() {
			for _, f := range entry.Context {
				if f.Key == "reason" && strings.Contains(f.String, "mysql_overlap_order_interrupted") {
					sawIncompleteMark = true
				}
			}
		}
		if !sawIncompleteMark {
			t.Fatalf("expected ReportLeftOut reason carrying MarkMockIncomplete(\"mysql_overlap_order_interrupted\"); logs=%v", logs.All())
		}
	}

	for _, mode := range []string{
		"ctx_cancel_client_close_while_order_waits",
		"client_closed_before_peek",
		"client_closed_without_ctx_cancel",
		"clean_eof_order_flags_loss",
		"clean_eof_consumed_less_than_end",
		"order_refuses_with_nil_changed",
		"order_flags_loss_mid_wait",
	} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			runScenario(t, mode)
		})
	}

	// Unordered settle path (Session.Order == nil): cancelled-ctx ErrClosed,
	// read deadline, and ErrUnnumbered during settle must return non-nil errors
	// instead of being swallowed as clean stream ends.
	t.Run("unordered_settle_errors_fail_closed", func(t *testing.T) {
		t.Parallel()
		t.Run("cancelled_ctx_close", func(t *testing.T) {
			t.Parallel()
			h := newV2Harness(t)
			h.sess.Order = nil
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := clientHasCommandBefore(ctx, h.sess, 10, 2*time.Second)
				done <- err
			}()
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if w, _ := h.sess.ClientStream.Waiting(); w {
					break
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			_ = h.sess.ClientStream.Close()
			if err := <-done; err == nil {
				t.Fatal("clientHasCommandBefore swallowed cancelled-ctx ErrClosed during settle wait, want error")
			}
		})
		t.Run("read_deadline", func(t *testing.T) {
			t.Parallel()
			h := newV2Harness(t)
			h.sess.Order = nil
			_ = h.sess.ClientStream.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			_, err := clientHasCommandBefore(context.Background(), h.sess, 10, 2*time.Second)
			if err == nil {
				t.Fatal("clientHasCommandBefore swallowed read deadline during settle wait, want error")
			}
		})
		t.Run("live_ctx_close_stays_clean", func(t *testing.T) {
			t.Parallel()
			h := newV2Harness(t)
			h.sess.Order = nil
			done := make(chan error, 1)
			go func() {
				_, err := clientHasCommandBefore(context.Background(), h.sess, 10, 2*time.Second)
				done <- err
			}()
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if w, _ := h.sess.ClientStream.Waiting(); w {
					break
				}
				time.Sleep(time.Millisecond)
			}
			_ = h.sess.ClientStream.Close()
			if err := <-done; err != nil {
				t.Fatalf("live-ctx ErrClosed with Order==nil returned %v, want nil", err)
			}
		})
	})

	// Control: a healthy single exchange whose response spans two server chunks
	// (creating a ConnSeq gap between cmdLast and respEnd) followed by a clean
	// client io.EOF with an active context must still record cleanly with zero loss.
	t.Run("healthy_multi_chunk_response_clean_eof", func(t *testing.T) {
		t.Parallel()
		xs, checkWrong := selectOnlyTraffic(t, 1)
		h := newV2Harness(t)
		mocksCh := make(chan *models.Mock, 16)
		h.sess.Mocks = mocksCh
		h.sess.Orphans = &orphanSpans{}
		h.sess.Mgr = syncMock.New(nil)
		ctx := context.Background()
		h.sess.Ctx = ctx
		h.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
			return h.sess.ClientStream.Consumed(), true, nil
		}

		greetingBuf := cannedHandshakeV10(t)
		greeting, err := connphase.DecodeHandshakeV10(ctx, zap.NewNop(), greetingBuf[4:])
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- recordV2NoPanic(t, ctx, zap.NewNop(), h.sess) }()

		now := time.Now()
		r0Raw := bytes.Join(xs[0].reply, nil)
		mid := len(r0Raw) / 2
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 1, Bytes: greetingBuf, ReadAt: now}
		h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 2, Bytes: cannedHandshakeResponse41(t, 1, false), ReadAt: now.Add(time.Microsecond)}
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}
		h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 4, Bytes: xs[0].command, ReadAt: now.Add(time.Millisecond)}
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 5, Bytes: r0Raw[:mid], ReadAt: now.Add(2 * time.Millisecond)}
		h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 6, Bytes: r0Raw[mid:], ReadAt: now.Add(3 * time.Millisecond)}
		h.closeStreams()

		recErr := <-done
		close(mocksCh)
		var got []*models.Mock
		for m := range mocksCh {
			got = append(got, m)
		}
		if recErr != nil && !errors.Is(recErr, io.EOF) {
			t.Fatalf("healthy multi-chunk exchange returned unexpected err: %v", recErr)
		}
		if bad := checkWrong(got); len(bad) > 0 {
			t.Fatalf("wrong mocks on healthy exchange: %v", bad)
		}
		if q := queryMocks(got); q != 1 {
			t.Fatalf("queryMocks = %d, want 1", q)
		}
		if h.sess.HasCaptureLoss() {
			t.Fatal("unexpected HasCaptureLoss on healthy multi-chunk response with clean EOF")
		}
	})

	// Second call site (record_v2.go StmtPrepareOkPacket with leavesFramingOpen
	// == true via mid-stream join): an interrupted overlap order check on a held
	// PREPARE must also fail closed without emitting a mis-paired PREPARE mock.
	t.Run("prepare_order_interrupted_on_ctx_cancel", func(t *testing.T) {
		t.Parallel()
		def := columnPayload(t, &mysql.ColumnDefinition41{
			Catalog: "def", Name: "?", OrgName: "?", FixedLength: 0x0c,
			CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong),
		})
		prepCmd := wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT id FROM t WHERE a = ?"...), 0)
		prepReply := prepareOK(false, [][]byte{def}, nil) // PREPARE_OK + param def + EOF

		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)
		j := newJoinedMidStream(t)
		j.h.logger, j.h.sess.Logger = logger, logger
		j.h.sess.Mgr = syncMock.New(nil)
		orphans := &orphanSpans{}
		j.h.sess.Orphans = orphans
		ctx, cancel := context.WithCancel(j.ctx)
		defer cancel()
		j.ctx = ctx
		j.h.sess.Ctx = ctx

		orderWaiting := make(chan struct{})
		orderChanged := make(chan struct{})
		var waitingOnce sync.Once
		j.h.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
			if dir != fakeconn.FromClient || seq < 3 {
				return j.h.sess.ClientStream.Consumed(), true, nil
			}
			waitingOnce.Do(func() { close(orderWaiting) })
			return 0, false, orderChanged
		}

		done := make(chan error, 1)
		go func() { done <- recordV2NoPanic(t, ctx, logger, j.h.sess) }()

		now := time.Now()
		j.h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: 1, Bytes: prepCmd, ReadAt: now}
		// Deliver PREPARE_OK + param def as ConnSeq 3 (leaving a gap past 1
		// before the held-PREPARE overlap check).
		j.h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: 3, Bytes: bytes.Join(prepReply[:len(prepReply)-1], nil), ReadAt: now.Add(time.Millisecond)}

		select {
		case <-orderWaiting:
		case <-time.After(3 * time.Second):
			j.h.closeStreams()
			err := <-done
			t.Fatalf("recorder never entered Session.Order wait for held PREPARE (err=%v)", err)
		}
		dl := time.Now().Add(2 * time.Second)
		for time.Now().Before(dl) {
			if w, _ := j.h.sess.ClientStream.Waiting(); w {
				break
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		_ = j.h.sess.ClientStream.Close()

		select {
		case recErr := <-done:
			if recErr != nil && !errors.Is(recErr, ErrFramingLost) {
				t.Fatalf("RecordV2 err = %v, want nil (ctx cancelled) or ErrFramingLost", recErr)
			}
		case <-time.After(5 * time.Second):
			j.h.closeStreams()
			err := <-done
			t.Fatalf("RecordV2 did not exit after cancelled PREPARE order wait (err=%v)", err)
		}
		j.h.closeStreams()
		for len(j.h.mocks) > 0 {
			m := <-j.h.mocks
			if m != nil && m.Name != "config" {
				t.Fatalf("unexpected non-config mock emitted after interrupted PREPARE order check: %s", m.Name)
			}
		}
		sawPrepIncomplete := false
		for _, entry := range logs.All() {
			for _, f := range entry.Context {
				if f.Key == "reason" && strings.Contains(f.String, "mysql_overlap_order_interrupted") {
					sawPrepIncomplete = true
				}
			}
		}
		if !sawPrepIncomplete {
			t.Fatalf("expected ReportLeftOut reason carrying MarkMockIncomplete(\"mysql_overlap_order_interrupted\") on interrupted PREPARE; logs=%v", logs.All())
		}
		if !j.h.sess.HasCaptureLoss() || orphans.count() == 0 || logs.Len() == 0 {
			t.Fatalf("expected named loss on interrupted PREPARE: loss=%v orphans=%d logs=%d",
				j.h.sess.HasCaptureLoss(), orphans.count(), logs.Len())
		}
	})
}

// TestNormalStopPipelinedInFlightRecordsWithZeroLoss verifies that a normal
// recording stop (ctx cancel) while a pipelined client command is still in the
// relay forwarder's hand records every exchange with zero false loss once
// Session.Order wakes changed and delivers the chunk before clean io.EOF.
func TestNormalStopPipelinedInFlightRecordsWithZeroLoss(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no_stop", "stop_during_wait", "stopped_before_start"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			xs, checkWrong := selectOnlyTraffic(t, 2)
			h := newV2Harness(t)
			h.logger, h.sess.Logger = zap.NewNop(), zap.NewNop()
			mocksCh := make(chan *models.Mock, 32)
			h.sess.Mocks = mocksCh
			orphans := &orphanSpans{}
			h.sess.Orphans = orphans
			mgr := syncMock.New(nil)
			h.sess.Mgr = mgr
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "stopped_before_start" {
				cancel()
			}
			h.sess.Ctx = ctx
			h.sess.RecordingDone = ctx.Done()

			greetingBuf := cannedHandshakeV10(t)
			greeting, err := connphase.DecodeHandshakeV10(context.Background(), zap.NewNop(), greetingBuf[4:])
			if err != nil {
				t.Fatal(err)
			}
			hsResp := cannedHandshakeResponse41(t, 1, false)
			const (
				seqGreeting = 1
				seqHSResp   = 2
				seqOK       = 3
				seqQ0       = 4
				seqQ1       = 5 // pipelined: numbered before r0 ends
				seqR0       = 6
				seqR1       = 7
			)
			throughQ0 := int64(len(hsResp) + len(xs[0].command))
			throughQ1 := throughQ0 + int64(len(xs[1].command))

			var queued atomic.Bool
			changed := make(chan struct{})
			waiting := make(chan struct{})
			var waitOnce sync.Once
			h.sess.Order = func(dir fakeconn.Direction, seq uint32) (int64, bool, <-chan struct{}) {
				if dir != fakeconn.FromClient {
					return 0, true, nil
				}
				if seq <= seqQ1 {
					return h.sess.ClientStream.Consumed(), true, nil
				}
				if !queued.Load() {
					waitOnce.Do(func() { close(waiting) })
					return 0, false, changed
				}
				return throughQ1, true, nil
			}

			done := make(chan error, 1)
			go func() { done <- recordV2NoPanic(t, ctx, zap.NewNop(), h.sess) }()

			now := time.Now()
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqGreeting, Bytes: greetingBuf, ReadAt: now}
			h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqHSResp, Bytes: hsResp, ReadAt: now.Add(time.Microsecond)}
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqOK, Bytes: cannedOK(t, 2, greeting.CapabilityFlags), ReadAt: now.Add(2 * time.Microsecond)}
			h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqQ0, Bytes: xs[0].command, ReadAt: now.Add(time.Millisecond)}
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR0, Bytes: bytes.Join(xs[0].reply, nil), ReadAt: now.Add(3 * time.Millisecond)}

			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				h.closeStreams()
				err := <-done
				t.Fatalf("recorder never waited on Session.Order for the in-hand pipelined q1 (err=%v)", err)
			}
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if w, _ := h.sess.ClientStream.Waiting(); w {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if mode == "stop_during_wait" {
				cancel()
				time.Sleep(10 * time.Millisecond)
			}
			// Forwarder queues q1: StreamedBefore turns ok and wakes changed;
			// drain hands q1 to ClientStream shortly afterward.
			queued.Store(true)
			close(changed)
			time.Sleep(20 * time.Millisecond)
			h.clientCh <- fakeconn.Chunk{Dir: fakeconn.FromClient, ConnSeq: seqQ1, Bytes: xs[1].command, ReadAt: now.Add(2 * time.Millisecond)}
			h.destCh <- fakeconn.Chunk{Dir: fakeconn.FromDest, ConnSeq: seqR1, Bytes: bytes.Join(xs[1].reply, nil), ReadAt: now.Add(4 * time.Millisecond)}
			h.closeStreams()

			var recErr error
			select {
			case recErr = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("RecordV2 did not return after the streams ended")
			}
			close(mocksCh)
			var got []*models.Mock
			for m := range mocksCh {
				got = append(got, m)
			}
			if bad := checkWrong(got); len(bad) > 0 {
				t.Fatalf("wrong mocks: %v", bad)
			}
			if q := queryMocks(got); q != 2 {
				t.Errorf("queryMocks = %d, want 2 (both exchanges captured whole) err=%v", q, recErr)
			}
			if h.sess.HasCaptureLoss() {
				t.Errorf("HasCaptureLoss = true on a normal stop with every byte captured (err=%v)", recErr)
			}
			if n := orphans.count(); n != 0 {
				t.Errorf("orphan windows = %d, want 0 (err=%v)", n, recErr)
			}
			if n := mgr.MocksLeftOut(); n != 0 {
				t.Errorf("mocks left out = %d, want 0", n)
			}
		})
	}
}
