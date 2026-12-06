package recorder

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap/zapcore"
)

// recordWireWithHookLoss runs RecordV2 over xs laid out by onTheWire with a
// hook-loss counter attached to ctx.
func recordWireWithHookLoss(t *testing.T, xs []exchange, n int, closeAtEnd bool, deadline time.Duration, hookLoss func() uint64) recording {
	t.Helper()
	client, server := onTheWire(xs, n)
	return recordPushedWithHookLoss(t, client, server, closeAtEnd, deadline, true, hookLoss)
}

// hookLossAfter returns a counter that stays at start until the first N calls
// (the startup read at command-phase entry), then returns after.
func hookLossAfter(start, after uint64) func() uint64 {
	var calls atomic.Int64
	return func() uint64 {
		if calls.Add(1) == 1 {
			return start
		}
		return after
	}
}

// TestRecordV2_HookMissTailDropResyncsPooledConn verifies recovery from a
// single kernel-skipped tcp_recvmsg that drops the body+tail of a 6-column
// SELECT right after its 4-byte column-count header [01 00 00 01].
//
// The parser pulls byte 0 (0x01) of the next SELECT's reply as the 1-byte
// payload and reads [00 00 01 06] as column definition 0 ("sequence id 6 where
// 2 comes next"), leaving DestStream.LastReadConnSeq() inside the next
// command's answer. With no hook miss the connection stops closed; with a new
// hook miss recorded, only the three affected exchanges around the drop
// (damaged exchange 1, over-read exchange 2, walk-reanchor exchange 3) are
// left out and every remaining exchange on the pooled connection records
// cleanly.
func TestRecordV2_HookMissTailDropResyncsPooledConn(t *testing.T) {
	resetWarnLimiters()

	makeTraffic := func(t *testing.T) []exchange {
		t.Helper()
		xs := kitTraffic(t, []int{7, 8, 9}, false) // 27 exchanges
		r1 := bytes.Join(xs[1].reply, nil)
		if !bytes.Equal(r1[:5], []byte{0x01, 0x00, 0x00, 0x01, 0x06}) {
			t.Fatalf("fixture: exchange 1 reply starts with % x, want 01 00 00 01 06", r1[:5])
		}
		// Keep only the 4-byte header read; drop the rest of exchange 1's reply.
		xs[1].reply = [][]byte{r1[:4]}
		return xs
	}

	t.Run("with new hook miss resyncs cleanly", func(t *testing.T) {
		resetWarnLimiters()
		xs := makeTraffic(t)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
		}
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want clean return after hook-miss resync", rec.returned, rec.err)
		}
		if rec.stops != 0 {
			t.Fatalf("connection stop stamped %d times, want 0", rec.stops)
		}
		if got, want := queryMocks(rec.mocks), len(xs)-3; got != want {
			t.Fatalf("got %d query mocks, want %d (damaged exchange 1, over-read exchange 2, and walk-reanchor exchange 3 left out)", got, want)
		}
		if got := rec.leftOut.count(); got != 3 {
			t.Fatalf("%d orphan spans recorded, want 3 (exchange 1, over-read exchange 2, and walk-reanchor exchange 3)", got)
		}
		if got := rec.mgr.MocksLeftOut(); got != 3 {
			t.Fatalf("%d mocks left out counted, want 3", got)
		}
		if n := rec.logs.FilterMessageSnippet("no longer recorded").Len(); n != 0 {
			t.Fatalf("%d log lines claim the connection is no longer recorded; recording continued", n)
		}
		if n := rec.logs.FilterMessageSnippet("mysql exchange left out while resyncing after a capture hook miss").FilterLevelExact(zapcore.WarnLevel).Len(); n != 1 {
			t.Fatalf("%d WARN lines for skipped over-read exchange, want 1", n)
		}
		if n := rec.logs.FilterMessageSnippet("mysql exchange left out to re-anchor packet walk after a capture hook miss").FilterLevelExact(zapcore.WarnLevel).Len(); n != 1 {
			t.Fatalf("%d WARN lines for walk-reanchor exchange, want 1", n)
		}
		// Verify all three orphan spans are bounded and cover exchanges 1..3,
		// not later exchanges.
		c1 := commandAt(t, xs, 16384, 1)
		c2 := commandAt(t, xs, 16384, 2)
		c3 := commandAt(t, xs, 16384, 3)
		c4 := commandAt(t, xs, 16384, 4)
		rec.leftOut.mu.Lock()
		spans := append([][2]time.Time(nil), rec.leftOut.windows...)
		rec.leftOut.mu.Unlock()
		if len(spans) != 3 {
			t.Fatalf("spans=%v, want 3", spans)
		}
		if spans[0][0].After(c1) || spans[0][1].Before(c1) {
			t.Fatalf("span[0]=%v does not cover exchange 1 (%v)", spans[0], c1)
		}
		if spans[1][0].After(c2) || spans[1][1].Before(c2) {
			t.Fatalf("span[1]=%v does not cover exchange 2 (%v)", spans[1], c2)
		}
		if spans[2][0].After(c3) || spans[2][1].Before(c3) {
			t.Fatalf("span[2]=%v does not cover exchange 3 (%v)", spans[2], c3)
		}
		for i, sp := range spans {
			if !sp[1].Before(c4) {
				t.Fatalf("span[%d]=%v extends into exchange 4 (%v); orphan window must be exchange-scoped", i, sp, c4)
			}
		}
	})

	t.Run("without hook miss stops closed", func(t *testing.T) {
		resetWarnLimiters()
		xs := makeTraffic(t)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, func() uint64 { return 0 })
		requireFramingLost(t, rec)
		if got := queryMocks(rec.mocks); got != 1 {
			t.Fatalf("got %d query mocks, want 1 (before the fault)", got)
		}
	})
}

// TestRecordV2_HookMissMidResponseDropResyncsPooledConn verifies recovery when
// a kernel-skipped tcp_recvmsg drops bytes mid-response so remaining chunks
// still arrive before the next command (answerStartsAfter passes, but
// packetWalk.cut sees the cut fall inside a packet).
func TestRecordV2_HookMissMidResponseDropResyncsPooledConn(t *testing.T) {
	t.Parallel()
	makeTraffic := func(t *testing.T) []exchange {
		t.Helper()
		xs := kitTraffic(t, []int{300, 301}, true) // 19 exchanges, xs[1] is 8209-row SELECT
		big := bytes.Join(xs[1].reply, nil)
		at := func(j int) int { return len(bytes.Join(xs[1].reply[:j], nil)) }
		from := at(1 + 6 + 1 + 6000)
		row := at(1 + 6 + 1 + 6400)
		to := row + 4 + len(lenenc("6400")) + len(lenenc("user-6400")) + len(lenenc("user6400@example.com")) + len(lenenc("ACTIVE")) + 3 + 10
		if !bytes.Equal(big[to:to+4], []byte("0000")) {
			t.Fatalf("fixture: cut does not land on zeros: %q", big[to:to+8])
		}
		xs[1].reply = [][]byte{cut(big, from, to)}
		return xs
	}

	t.Run("with new hook miss resyncs cleanly", func(t *testing.T) {
		t.Parallel()
		xs := makeTraffic(t)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
		}
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
		}
		if rec.stops != 0 {
			t.Fatalf("connection stop stamped %d times, want 0", rec.stops)
		}
		// Exchange 1 (mid-response drop) and exchange 2 (left out to re-anchor
		// packetWalk so exchange 3's cut is proven cleanly) are left out.
		if got, want := queryMocks(rec.mocks), len(xs)-2; got != want {
			t.Fatalf("got %d query mocks, want %d", got, want)
		}
		if got := rec.leftOut.count(); got != 2 {
			t.Fatalf("got %d orphan spans, want 2", got)
		}
		c1 := commandAt(t, xs, 16384, 1)
		c2 := commandAt(t, xs, 16384, 2)
		c3 := commandAt(t, xs, 16384, 3)
		rec.leftOut.mu.Lock()
		spans := append([][2]time.Time(nil), rec.leftOut.windows...)
		rec.leftOut.mu.Unlock()
		if len(spans) != 2 || spans[0][0].After(c1) || spans[0][1].Before(c1) || spans[1][0].After(c2) || spans[1][1].Before(c2) {
			t.Fatalf("spans=%v do not cover c1=%v and c2=%v", spans, c1, c2)
		}
		for i, sp := range spans {
			if !sp[1].Before(c3) {
				t.Fatalf("span[%d]=%v extends into exchange 3 (%v)", i, sp, c3)
			}
		}
	})

	t.Run("without hook miss stops closed", func(t *testing.T) {
		t.Parallel()
		xs := makeTraffic(t)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, func() uint64 { return 0 })
		requireFramingLost(t, rec)
		if !strings.Contains(rec.err.Error(), "it falls inside a packet") {
			t.Fatalf("RecordV2 = %v, want packet-walk stop", rec.err)
		}
	})
}

// TestRecordV2_HookMissOverReadAcrossMultipleAnswersResyncs verifies that if a
// misframed header after a kernel hook miss consumes bytes spanning several
// subsequent responses (here 3), every over-read command is left out and the
// connection resyncs cleanly at the first command captured after LastReadConnSeq.
func TestRecordV2_HookMissOverReadAcrossMultipleAnswersResyncs(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false) // 18 exchanges
	r2 := bytes.Join(xs[2].reply, nil)
	r3 := bytes.Join(xs[3].reply, nil)
	r4 := bytes.Join(xs[4].reply, nil)
	r5 := bytes.Join(xs[5].reply, nil)
	// Build a 1-column SELECT whose row 0 has a corrupted 24-bit packet length
	// spanning r2, r3, r4, and halfway into r5 (with a 0xFC 2-byte lenenc
	// string covering the payload so row 0 decodes), causing row 1 to read a
	// mid-row header from r5 with a wrong sequence id (leaving walk mid-packet).
	col1 := sessionColumns(t, "payload")[0]
	headPkts := bytes.Join([][]byte{
		wrapPacket([]byte{1}, 1),
		wrapPacket(col1, 2),
		wrapPacket(eofPayload, 3),
	}, nil)
	strLen := len(r2) + len(r3) + len(r4) + len(r5)/2
	pktLen := 3 + strLen
	row0Hdr := []byte{
		byte(pktLen), byte(pktLen >> 8), byte(pktLen >> 16), 4,
		0xfc, byte(strLen), byte(strLen >> 8),
	}
	xs[2].reply = [][]byte{bytes.Join([][]byte{headPkts, row0Hdr, r2}, nil)}

	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	if w := wrongMocks(t, rec.mocks); len(w) > 0 {
		t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
	}
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
	}
	if rec.stops != 0 {
		t.Fatalf("stops=%d, want 0", rec.stops)
	}
	// Exchanges 2..5 (damaged + over-read) and 6 (walk-reanchor) are left out;
	// exchanges 0, 1 and 7..17 (13) record cleanly with walk-proven cuts.
	if got, want := queryMocks(rec.mocks), 18-5; got != want {
		t.Fatalf("got %d query mocks, want %d", got, want)
	}
	if got := rec.leftOut.count(); got != 5 {
		t.Fatalf("got %d orphan spans, want 5", got)
	}
}

// TestRecordV2_HookMissMarkAdvancesOnConfirm verifies that once a hook-loss
// resync is confirmed, lastHookLoss advances so a later fault without a NEW
// hook miss still stops closed, whereas a second NEW hook miss resyncs again.
func TestRecordV2_HookMissMarkAdvancesOnConfirm(t *testing.T) {
	t.Parallel()
	makeTwoFaults := func(t *testing.T) []exchange {
		t.Helper()
		xs := kitTraffic(t, []int{7, 8, 9}, false) // 27 exchanges
		// Fault 1 at exchange 1 (tail drop into exchange 2).
		r1 := bytes.Join(xs[1].reply, nil)
		xs[1].reply = [][]byte{r1[:4]}
		// Fault 2 at exchange 10 (tail drop into exchange 11).
		r10 := bytes.Join(xs[10].reply, nil)
		xs[10].reply = [][]byte{r10[:4]}
		return xs
	}

	t.Run("no new hook miss on second fault stops closed", func(t *testing.T) {
		t.Parallel()
		xs := makeTwoFaults(t)
		// Counter jumps 0 -> 1 before first fault and stays 1 forever.
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		requireFramingLost(t, rec)
		// Exchanges 0 (1 mock) + 4..9 (6 mocks) = 7 mocks before fault 2 stops at exchange 11.
		if got, want := queryMocks(rec.mocks), 7; got != want {
			t.Fatalf("got %d query mocks, want %d (first fault resynced, second stopped)", got, want)
		}
	})

	t.Run("second new hook miss resyncs again", func(t *testing.T) {
		t.Parallel()
		xs := makeTwoFaults(t)
		// Call 1 (startup): 0; call 2 (fault 1): 1 (lossResync stays armed across
		// errReadPastCommand and retires on walk-reanchor); call 3 (fault 2): 2.
		var calls atomic.Int64
		counter := func() uint64 {
			switch calls.Add(1) {
			case 1:
				return 0
			case 2:
				return 1
			default:
				return 2
			}
		}
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, counter)
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
		}
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
		}
		if rec.stops != 0 {
			t.Fatalf("stops=%d, want 0", rec.stops)
		}
		// Exchanges 1,2,3 and 10,11,12 left out -> 21 of 27 recorded cleanly.
		if got, want := queryMocks(rec.mocks), len(xs)-6; got != want {
			t.Fatalf("got %d query mocks, want %d", got, want)
		}
	})
}

// TestRecordV2_HookMissAlreadyPresentAtConnStartDoesNotBypassCut verifies that
// a pre-existing hook-loss count observed before the connection's command phase
// starts does not relax cuts on this connection.
func TestRecordV2_HookMissAlreadyPresentAtConnStartDoesNotBypassCut(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}
	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, func() uint64 { return 5 })
	requireFramingLost(t, rec)
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("got %d query mocks, want 1", got)
	}
}

// TestRecordV2_HookMissOnPipelinedConnStillStops verifies that a client already
// proven to pipeline is still stopped even if a hook miss occurred.
func TestRecordV2_HookMissOnPipelinedConnStillStops(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	r5 := bytes.Join(xs[5].reply, nil)
	xs[5].reply = [][]byte{r5[:4]}
	client, server := onTheWire(xs, 16384)
	// Make exchange 1 pipelined before the fault at exchange 5.
	client[1].ConnSeq, server[0].ConnSeq = server[0].ConnSeq, client[1].ConnSeq
	rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(0, 1))
	requireFramingLost(t, rec)
	if got := queryMocks(rec.mocks); got != 5 {
		t.Fatalf("got %d query mocks, want 5 (pipelined conn must stop)", got)
	}
}

// TestRecordV2_HookMissSkippedCommandIdleAndClose verifies liveness: when a
// pooled connection goes idle right after skipping an over-read command,
// pending work is cleared (so the hang watchdog does not retire it) and both
// damaged exchanges are left out immediately; closing afterwards exits cleanly.
func TestRecordV2_HookMissSkippedCommandIdleAndClose(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7}, false)[:3] // exchanges 0, 1, 2 only
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}

	t.Run("idle stays open with pending cleared", func(t *testing.T) {
		t.Parallel()
		rec := recordWireWithHookLoss(t, xs, 16384, false, 500*time.Millisecond, hookLossAfter(0, 1))
		if rec.returned {
			t.Fatalf("RecordV2 returned (%v) on an open idle connection; must wait for next command", rec.err)
		}
		if rec.leftOut.count() != 2 {
			t.Fatalf("leftOut=%d, want 2 (exchanges 1 and 2 left out at once)", rec.leftOut.count())
		}
		if n := len(rec.clearedAt); n == 0 || rec.clearedAt[n-1] != rec.clientConsumed {
			t.Fatalf("pending cleared at %v, clientConsumed=%d: skipped command must clear pending work", rec.clearedAt, rec.clientConsumed)
		}
		if got := queryMocks(rec.mocks); got != 1 {
			t.Fatalf("got %d query mocks, want 1", got)
		}
	})

	t.Run("close after skipped command exits cleanly", func(t *testing.T) {
		t.Parallel()
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want clean EOF exit", rec.returned, rec.err)
		}
		if rec.stops != 0 {
			t.Fatalf("stops=%d, want 0 on clean EOF", rec.stops)
		}
		if got := queryMocks(rec.mocks); got != 1 {
			t.Fatalf("got %d query mocks, want 1", got)
		}
	})
}

// TestRecordV2_HookMissFollowedByLoadDataOnSamePooledConn verifies the exact
// mysql-pooled-unframed combined workload: a kernel hook miss drops a SELECT
// tail early in the session, and later a LOAD DATA LOCAL INFILE runs on the
// same pooled connection. Both leave out only their own affected exchanges.
func TestRecordV2_HookMissFollowedByLoadDataOnSamePooledConn(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8, 9}, false) // 27 exchanges
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}
	xs = insert(xs, 12, loadDataLocal(t)...)

	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	if w := wrongMocks(t, rec.mocks); len(w) > 0 {
		t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
	}
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
	}
	if rec.stops != 0 {
		t.Fatalf("stops=%d, want 0", rec.stops)
	}
	// 27 normal queries minus exchanges 1, 2, 3 (hook miss + walk-reanchor);
	// LOAD DATA is left out too.
	if got, want := queryMocks(rec.mocks), 27-3; got != want {
		t.Fatalf("got %d query mocks, want %d", got, want)
	}
	if got := rec.leftOut.count(); got != 4 {
		t.Fatalf("leftOut=%d, want 4 (exchange 1, over-read exchange 2, walk-reanchor exchange 3, and LOAD DATA)", got)
	}
}

// TestRecordV2_HookMissSkippedCommandEdgeShapes covers protocol state hygiene
// when the command skipped under errReadPastCommand is:
//   - a LOAD DATA LOCAL INFILE (in-exchange client upload packets must be skipped),
//   - a COM_STMT_PREPARE (subsequent execute of the unknown stmt_id must not kill conn),
//   - a COM_STMT_EXECUTE after COM_STMT_SEND_LONG_DATA (stale LongDataParams cleared).
func TestRecordV2_HookMissSkippedCommandEdgeShapes(t *testing.T) {
	t.Parallel()

	t.Run("skipped command is LOAD DATA LOCAL INFILE", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false) // 18 exchanges
		r1 := bytes.Join(xs[1].reply, nil)
		xs[1].reply = [][]byte{r1[:4]}
		// Put LOAD DATA at exchange 2 so exchange 1's over-read lands in LOAD DATA's 0xFB reply.
		xs = insert(xs, 2, loadDataLocal(t)...)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
		}
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
		}
		if got, want := queryMocks(rec.mocks), 18-2; got != want {
			t.Fatalf("got %d query mocks, want %d (exchange 1, LOAD DATA, and walk-reanchor exchange 2 left out)", got, want)
		}
	})

	t.Run("skipped command is COM_STMT_PREPARE followed by execute", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false) // 18 exchanges
		r1 := bytes.Join(xs[1].reply, nil)
		xs[1].reply = [][]byte{r1[:4]}
		def := columnPayload(t, &mysql.ColumnDefinition41{
			Catalog: "def", Name: "id", OrgName: "id", FixedLength: 0x0c,
			CharacterSet: 0x3f, ColumnLength: 20, Type: byte(mysql.FieldTypeLongLong),
		})
		prep := exchange{
			command: wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT id FROM sessions WHERE id = ?"...), 0),
			reply:   prepareOK(false, [][]byte{def}, [][]byte{def}),
		}
		// Execute for the stmt_id (undecodableStmtID) whose PREPARE was skipped.
		execPayload := make([]byte, 10)
		execPayload[0] = mysql.COM_STMT_EXECUTE
		binary.LittleEndian.PutUint32(execPayload[1:5], undecodableStmtID)
		execPayload[6] = 1
		exec := exchange{
			command: wrapPacket(execPayload, 0),
			reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
		}
		// Insert an anchor-proving COM_PING between skipped PREPARE and EXEC so
		// EXEC is actually taken up and left out due to the missing PREPARE.
		ping := exchange{
			command: wrapPacket([]byte{mysql.COM_PING}, 0),
			reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
		}
		xs = insert(xs, 2, prep, ping, exec)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
		}
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
		}
		if got, want := queryMocks(rec.mocks), 18-1; got != want {
			t.Fatalf("got %d query mocks, want %d", got, want)
		}
		if got := rec.leftOut.count(); got != 4 {
			t.Fatalf("leftOut=%d, want 4 (exchange 1, skipped PREPARE, walk-reanchor PING, and unknown-stmt EXECUTE)", got)
		}
	})

	t.Run("whole single-chunk COM_PING response dropped stops closed without wrong mocks", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false) // 18 exchanges
		// COM_PING whose entire single-chunk OK reply was dropped by a hook miss
		// produces the same capture order as 2-deep pipelining C2 before A1, so
		// the recorder must fail closed with zero wrong mocks rather than risk
		// shifting a pipelined connection by one.
		ping := exchange{command: wrapPacket([]byte{mysql.COM_PING}, 0)}
		xs = insert(xs, 1, ping)
		rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; the first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})
}

// TestRecordV2_HookMissLossResyncRetiredBeforeTakenUpFail verifies that
// lossResync is retired as soon as realignAnswer finishes, so a taken-up
// exchange that enters fail() (such as LOAD DATA LOCAL INFILE) cannot keep
// lossResync armed across a later unrelated cut failure when no new hook miss
// occurred.
func TestRecordV2_HookMissLossResyncRetiredBeforeTakenUpFail(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8, 9}, false) // 27 exchanges
	// Fault 1 at exchange 1 (tail drop into exchange 2).
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}
	// Exchange 4 (first command taken up after exchange 2 is skipped and
	// exchange 3 re-anchors packetWalk) is LOAD DATA LOCAL INFILE, which enters
	// fail() before the next command can confirm a mock.
	xs = insert(xs, 4, loadDataLocal(t)...)
	// Fault 2 later at exchange 13 (second tail drop), with NO new hook miss.
	r13 := bytes.Join(xs[13].reply, nil)
	xs[13].reply = [][]byte{r13[:4]}

	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	requireFramingLost(t, rec)
	// Exchange 0 (1) + exchanges 6..12 (7, after 2-entry loadDataLocal at 4..5) = 8 query mocks before fault 2 stops.
	if got, want := queryMocks(rec.mocks), 8; got != want {
		t.Fatalf("got %d query mocks, want %d (fault 2 without new hook miss must stop closed)", got, want)
	}
}

// TestRecordV2_HookMissSkippedExecuteClearsStmtParamTypes verifies that when a
// COM_STMT_EXECUTE (new_params_bind_flag=1, rebinding parameter types) is
// skipped under errReadPastCommand, cached StmtParamTypes for that statement
// are cleared so a subsequent new_params_bind_flag=0 execute is left out rather
// than silently decoded with stale parameter types.
func TestRecordV2_HookMissSkippedExecuteClearsStmtParamTypes(t *testing.T) {
	t.Parallel()
	// strIntExecuteCommand binds (VAR_STRING, LONG) — opposite order from
	// typedExecuteCommand's (LONG, VAR_STRING).
	strIntExecuteCommand := func(statementID uint32, bound bool, s string, n int32) []byte {
		p := []byte{mysql.COM_STMT_EXECUTE}
		p = binary.LittleEndian.AppendUint32(p, statementID)
		p = append(p, 0x00)
		p = binary.LittleEndian.AppendUint32(p, 1)
		p = append(p, 0x00)
		if bound {
			p = append(p, 0x01, byte(mysql.FieldTypeVarString), 0x00, byte(mysql.FieldTypeLong), 0x00)
		} else {
			p = append(p, 0x00)
		}
		p = append(append(p, byte(len(s))), s...)
		p = binary.LittleEndian.AppendUint32(p, uint32(n))
		return wrapPacket(p, 0)
	}

	param := &mysql.ColumnDefinition41{
		Catalog: "def", Name: "?", FixedLength: 0x0c,
		CharacterSet: 0x3f, Type: byte(mysql.FieldTypeVarString),
	}
	prep := exchange{
		command: wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "INSERT INTO items (a, b) VALUES (?, ?)"...), 0),
		reply:   prepareOK(false, [][]byte{columnPayload(t, param), columnPayload(t, param)}, nil),
	}
	exec1 := exchange{
		command: typedExecuteCommand(undecodableStmtID, true, 1001, "first"),
		reply:   [][]byte{okResponseWithAffectedRows(1, 1)},
	}
	exec2Rebind := exchange{
		command: strIntExecuteCommand(undecodableStmtID, true, "rebound", 2002),
		reply:   [][]byte{okResponseWithAffectedRows(1, 2)},
	}
	// Wire payload for ("abc", int32(3)) is [03 'a' 'b' 'c' 03 00 00 00]
	// (8 bytes), which parses with zero error under stale (LONG, VAR_STRING)
	// as (0x63626103, "\x00\x00\x00") if StmtParamTypes is not cleared.
	exec3Flag0 := exchange{
		command: strIntExecuteCommand(undecodableStmtID, false, "abc", 3),
		reply:   [][]byte{okResponseWithAffectedRows(1, 3)},
	}
	exec4Fresh := exchange{
		command: typedExecuteCommand(undecodableStmtID, true, 1004, "fresh"),
		reply:   [][]byte{okResponseWithAffectedRows(1, 4)},
	}

	xs := kitTraffic(t, []int{7, 8}, false) // 18 SELECT exchanges
	// Put PREPARE + exec1 before faulted SELECT (now at index 3), put
	// exec2Rebind immediately after faulted SELECT so it is skipped under
	// errReadPastCommand, then a COM_PING to re-anchor packetWalk so exec3Flag0
	// is actually taken up and MUST be left out because StmtParamTypes was cleared.
	ping := exchange{
		command: wrapPacket([]byte{mysql.COM_PING}, 0),
		reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
	}
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}
	xs = insert(xs, 1, prep, exec1)
	xs = insert(xs, 4, exec2Rebind, ping, exec3Flag0, exec4Fresh)

	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	if w := wrongMocks(t, mocksOf(rec.mocks, "COM_QUERY")); len(w) > 0 {
		t.Fatalf("%d wrong query mock(s) recorded; the first: %s", len(w), w[0])
	}
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
	}
	if rec.stops != 0 {
		t.Fatalf("stops=%d, want 0", rec.stops)
	}
	if preps := mocksOf(rec.mocks, "COM_STMT_PREPARE"); len(preps) != 1 {
		t.Fatalf("recorded %d COM_STMT_PREPARE mocks, want 1", len(preps))
	}
	execs := mocksOf(rec.mocks, "COM_STMT_EXECUTE")
	if len(execs) != 2 {
		t.Fatalf("recorded %d COM_STMT_EXECUTE mocks, want 2 (exec1 and exec4Fresh; exec2Rebind skipped and exec3Flag0 left out)", len(execs))
	}
	e0 := execs[0].Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	e1 := execs[1].Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	if len(e0.Parameters) != 2 || e0.Parameters[0].Value != int32(1001) || e0.Parameters[1].Value != "first" {
		t.Fatalf("exec1 params = %+v, want [1001, first]", e0.Parameters)
	}
	if len(e1.Parameters) != 2 || e1.Parameters[0].Value != int32(1004) || e1.Parameters[1].Value != "fresh" {
		t.Fatalf("exec4Fresh params = %+v, want [1004, fresh]", e1.Parameters)
	}
	// Faulted SELECT + skipped exec2Rebind + walk-reanchor PING + left-out exec3Flag0 = 4 orphan spans.
	if got := rec.leftOut.count(); got != 4 {
		t.Fatalf("leftOut=%d, want 4 (faulted SELECT, skipped exec2Rebind, walk-reanchor PING, left-out exec3Flag0)", got)
	}
	if got, want := len(mocksOf(rec.mocks, "COM_QUERY")), 18-1; got != want {
		t.Fatalf("got %d COM_QUERY mocks, want %d", got, want)
	}
}

// TestRecordV2_HookMissClearSkippedCommandState pins clearSkippedCommandState
// directly so skipped commands reset LastOp, mark active database unknown, and
// invalidate exactly the stale per-statement state they affect.
func TestRecordV2_HookMissClearSkippedCommandState(t *testing.T) {
	t.Parallel()
	clientKey, peer := net.Pipe()
	defer func() {
		_ = clientKey.Close()
		_ = peer.Close()
	}()
	decodeCtx := &wire.DecodeContext{
		LastOp:   wire.NewLastOpMap(),
		Database: "tenant_a",
		PreparedStatements: map[uint32]*mysql.StmtPrepareOkPacket{
			7: {StatementID: 7},
			8: {StatementID: 8},
		},
		StmtIDToQuery: map[uint32]string{
			7: "SELECT ?",
			8: "SELECT ?",
		},
		LongDataParams: map[uint32]map[uint16]bool{
			7: {0: true},
			8: {1: true},
		},
		StmtParamTypes: map[uint32][]mysql.Parameter{
			7: {{Type: uint16(mysql.FieldTypeLong)}},
			8: {{Type: uint16(mysql.FieldTypeVarString)}},
		},
	}
	decodeCtx.LastOp.Store(clientKey, mysql.COM_QUERY)

	// Skipped COM_STMT_EXECUTE resets LastOp, marks database unknown, and clears
	// LongDataParams and StmtParamTypes for stmt 7 only.
	execCmd := make([]byte, 9)
	execCmd[4] = mysql.COM_STMT_EXECUTE
	binary.LittleEndian.PutUint32(execCmd[5:9], 7)
	clearSkippedCommandState(decodeCtx, clientKey, execCmd)
	if op, ok := decodeCtx.LastOp.Load(clientKey); !ok || op != wire.RESET {
		t.Fatalf("LastOp = (%#x, %v), want (wire.RESET, true)", op, ok)
	}
	if !decodeCtx.DatabaseUnknown || decodeCtx.Database != "" {
		t.Fatalf("Database = (%q, unknown=%v), want (\"\", unknown=true)", decodeCtx.Database, decodeCtx.DatabaseUnknown)
	}
	if _, ok := decodeCtx.LongDataParams[7]; ok {
		t.Fatal("LongDataParams[7] was not cleared for skipped COM_STMT_EXECUTE")
	}
	if _, ok := decodeCtx.StmtParamTypes[7]; ok {
		t.Fatal("StmtParamTypes[7] was not cleared for skipped COM_STMT_EXECUTE")
	}
	if _, ok := decodeCtx.PreparedStatements[7]; !ok {
		t.Fatal("PreparedStatements[7] was wrongly cleared by COM_STMT_EXECUTE")
	}
	if _, ok := decodeCtx.LongDataParams[8]; !ok {
		t.Fatal("LongDataParams[8] was wrongly cleared")
	}
	if _, ok := decodeCtx.StmtParamTypes[8]; !ok {
		t.Fatal("StmtParamTypes[8] was wrongly cleared")
	}

	// Skipped COM_STMT_RESET clears LongDataParams[8] without dropping StmtParamTypes[8].
	resetStmtCmd := make([]byte, 9)
	resetStmtCmd[4] = mysql.COM_STMT_RESET
	binary.LittleEndian.PutUint32(resetStmtCmd[5:9], 8)
	clearSkippedCommandState(decodeCtx, clientKey, resetStmtCmd)
	if _, ok := decodeCtx.LongDataParams[8]; ok {
		t.Fatal("LongDataParams[8] was not cleared for skipped COM_STMT_RESET")
	}
	if _, ok := decodeCtx.StmtParamTypes[8]; !ok {
		t.Fatal("StmtParamTypes[8] was wrongly cleared by COM_STMT_RESET")
	}

	// Non-mutating or short commands must keep statement maps intact while
	// still resetting LastOp and marking database unknown.
	decodeCtx.Database = "tenant_b"
	decodeCtx.DatabaseUnknown = false
	decodeCtx.LastOp.Store(clientKey, mysql.COM_STMT_CLOSE)
	clearSkippedCommandState(decodeCtx, clientKey, []byte{0, 0, 0, 0, mysql.COM_QUERY, 8, 0, 0, 0})
	if op, _ := decodeCtx.LastOp.Load(clientKey); op != wire.RESET {
		t.Fatalf("LastOp after COM_QUERY skip = %#x, want wire.RESET", op)
	}
	if !decodeCtx.DatabaseUnknown || decodeCtx.Database != "" {
		t.Fatalf("Database after COM_QUERY skip = (%q, unknown=%v), want unknown", decodeCtx.Database, decodeCtx.DatabaseUnknown)
	}
	clearSkippedCommandState(decodeCtx, clientKey, []byte{0, 0, 0})
	if _, ok := decodeCtx.StmtParamTypes[8]; !ok {
		t.Fatal("StmtParamTypes[8] was wrongly cleared by COM_QUERY")
	}

	// Skipped COM_RESET_CONNECTION clears all four statement maps.
	decodeCtx.LongDataParams[8] = map[uint16]bool{0: true}
	clearSkippedCommandState(decodeCtx, clientKey, []byte{1, 0, 0, 0, mysql.COM_RESET_CONNECTION})
	if len(decodeCtx.PreparedStatements) != 0 || len(decodeCtx.StmtIDToQuery) != 0 ||
		len(decodeCtx.LongDataParams) != 0 || len(decodeCtx.StmtParamTypes) != 0 {
		t.Fatalf("COM_RESET_CONNECTION did not clear all statement maps: prep=%d query=%d long=%d types=%d",
			len(decodeCtx.PreparedStatements), len(decodeCtx.StmtIDToQuery),
			len(decodeCtx.LongDataParams), len(decodeCtx.StmtParamTypes))
	}

	// Skipped COM_CHANGE_USER also clears all four statement maps.
	decodeCtx.PreparedStatements[9] = &mysql.StmtPrepareOkPacket{StatementID: 9}
	decodeCtx.StmtIDToQuery[9] = "SELECT ?"
	decodeCtx.LongDataParams[9] = map[uint16]bool{0: true}
	decodeCtx.StmtParamTypes[9] = []mysql.Parameter{{Type: uint16(mysql.FieldTypeLong)}}
	clearSkippedCommandState(decodeCtx, clientKey, []byte{6, 0, 0, 0, mysql.COM_CHANGE_USER, 'u', 's', 'e', 'r', 0})
	if len(decodeCtx.PreparedStatements) != 0 || len(decodeCtx.StmtIDToQuery) != 0 ||
		len(decodeCtx.LongDataParams) != 0 || len(decodeCtx.StmtParamTypes) != 0 {
		t.Fatalf("COM_CHANGE_USER did not clear all statement maps: prep=%d query=%d long=%d types=%d",
			len(decodeCtx.PreparedStatements), len(decodeCtx.StmtIDToQuery),
			len(decodeCtx.LongDataParams), len(decodeCtx.StmtParamTypes))
	}
}

// TestRecordV2_HookMissSkippedChangeUserClearsStatementState verifies that
// when a COM_CHANGE_USER command is skipped under errReadPastCommand after a
// hook miss, stale LongDataParams and StmtParamTypes from the prior session do
// not survive into a reused stmt_id prepared after the user change.
func TestRecordV2_HookMissSkippedChangeUserClearsStatementState(t *testing.T) {
	t.Parallel()
	param := &mysql.ColumnDefinition41{
		Catalog: "def", Name: "?", FixedLength: 0x0c,
		CharacterSet: 0x3f, Type: byte(mysql.FieldTypeVarString),
	}
	prep := exchange{
		command: wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "INSERT INTO items (n, s) VALUES (?, ?)"...), 0),
		reply:   prepareOK(false, [][]byte{columnPayload(t, param), columnPayload(t, param)}, nil),
	}
	// Buffer COM_STMT_SEND_LONG_DATA for param 0 on undecodableStmtID (no server reply).
	longDataPayload := []byte{mysql.COM_STMT_SEND_LONG_DATA}
	longDataPayload = binary.LittleEndian.AppendUint32(longDataPayload, undecodableStmtID)
	longDataPayload = binary.LittleEndian.AppendUint16(longDataPayload, 0)
	longDataPayload = append(longDataPayload, "old-long-data"...)
	sendLong := exchange{
		command: wrapPacket(longDataPayload, 0),
	}
	// COM_CHANGE_USER resets all session statements and buffered long data.
	changeUserPayload := append([]byte{mysql.COM_CHANGE_USER}, "appuser\x00\x00testdb\x00"...)
	changeUser := exchange{
		command: wrapPacket(changeUserPayload, 0),
		reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
	}
	ping := exchange{
		command: wrapPacket([]byte{mysql.COM_PING}, 0),
		reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
	}
	// Fresh PREPARE reuses undecodableStmtID; EXECUTE sends both params inline.
	execFresh := exchange{
		command: typedExecuteCommand(undecodableStmtID, true, 4242, "fresh-after-change-user"),
		reply:   [][]byte{okResponseWithAffectedRows(1, 1)},
	}

	xs := kitTraffic(t, []int{7, 8}, false) // 18 SELECT exchanges
	// Put PREPARE + SEND_LONG_DATA before the faulted SELECT (index 3),
	// COM_CHANGE_USER immediately after it so it is skipped under
	// errReadPastCommand, then a COM_PING to re-anchor packetWalk, then fresh
	// PREPARE + EXECUTE reusing the same stmt_id.
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}
	xs = insert(xs, 1, prep, sendLong)
	xs = insert(xs, 4, changeUser, ping, prep, execFresh)

	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	if w := wrongMocks(t, mocksOf(rec.mocks, "COM_QUERY")); len(w) > 0 {
		t.Fatalf("%d wrong query mock(s) recorded; the first: %s", len(w), w[0])
	}
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
	}
	if rec.stops != 0 {
		t.Fatalf("stops=%d, want 0", rec.stops)
	}
	execs := mocksOf(rec.mocks, "COM_STMT_EXECUTE")
	if len(execs) != 1 {
		t.Fatalf("recorded %d COM_STMT_EXECUTE mocks, want 1 (stale LongDataParams must not survive skipped COM_CHANGE_USER)", len(execs))
	}
	e0 := execs[0].Spec.MySQLRequests[0].Message.(*mysql.StmtExecutePacket)
	if len(e0.Parameters) != 2 || e0.Parameters[0].Value != int32(4242) || e0.Parameters[1].Value != "fresh-after-change-user" {
		t.Fatalf("execFresh params = %+v, want [4242, fresh-after-change-user]", e0.Parameters)
	}
	if got, want := len(mocksOf(rec.mocks, "COM_QUERY")), 18-1; got != want {
		t.Fatalf("got %d COM_QUERY mocks, want %d", got, want)
	}
}

// TestRecordV2_HookMissGlobalCounterDoesNotBypassWalkGuard verifies that a
// node-wide hook-loss counter stepping from an unrelated connection (7 -> 8)
// never lets realignAnswer override packetWalk.cut to take up an exchange and
// record a mis-paired mock across all five two-deep pipelining regression rows.
func TestRecordV2_HookMissGlobalCounterDoesNotBypassWalkGuard(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	ok := frame([][]byte{{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}})[0]
	at := func(p []byte, id byte) []byte {
		p = append([]byte{}, p...)
		p[3] = id
		return p
	}
	var wrapped [][]byte
	for id := 1; id <= 258; id++ {
		switch id {
		case 1:
			wrapped = append(wrapped, wrapPacket(nil, 1))
		case 257:
			wrapped = append(wrapped, at(ok, 1))
		default:
			wrapped = append(wrapped, wrapPacket([]byte("row"), byte(id)))
		}
	}
	notWrapped := append([][]byte{{0x00, 0x00, 0x00, 0x01}}, xs[2].reply...)
	split := append(append(append([][]byte{}, notWrapped[:13]...), notWrapped[13][:6], notWrapped[13][6:]), notWrapped[14:]...)
	fieldList := wrapPacket(append([]byte{0x04}, "sessions\x00"...), 0)
	errAnswer := frame([][]byte{append([]byte{0xff, 0x7a, 0x04, '#'}, "42S02no such table"...)})
	query, upload, uploadOK := loadDataUpload(t, 254, '9')

	type pipeCase struct {
		name    string
		command []byte
		answer  [][]byte
		client  [][]byte
		c2, c3  int
		// wantOnBoundary, when non-empty, pins that an on-boundary walk refusal
		// stops immediately at C2 with the exact walk reason even when the
		// global hook-loss counter steps elsewhere.
		wantOnBoundary string
	}
	cases := []pipeCase{
		{name: "wrap-OK-at-1", command: xs[2].command, answer: wrapped, c2: 255, c3: 256,
			wantOnBoundary: "the last packet before it has sequence id 0, so a packet at 1"},
		{name: "cut-in-run", command: xs[2].command, answer: notWrapped, c2: 12, c3: 13},
		{name: "cut-inside-packet", command: xs[2].command, answer: split, c2: 13, c3: 14,
			wantOnBoundary: "it falls inside a packet"},
		{name: "answer-all-after-cut", command: fieldList, answer: errAnswer, c2: -1, c3: 0,
			wantOnBoundary: "no packet of the response left out came before it"},
		{name: "upload-last-at-0", command: query.command, answer: append(append([][]byte{}, query.reply...), uploadOK), client: upload, c2: 0, c3: 1,
			wantOnBoundary: "the client sent a packet at sequence id 0"},
	}
	lay := func(c pipeCase) []exchange {
		laid := append([]exchange{}, xs[:2]...)
		laid = append(laid, exchange{command: c.command})
		for _, p := range c.client {
			laid = append(laid, exchange{command: p})
		}
		if c.c2 < 0 {
			laid = append(laid, exchange{command: xs[3].command})
		}
		for j, p := range c.answer {
			laid = append(laid, exchange{reply: [][]byte{p}})
			switch j {
			case c.c2:
				laid = append(laid, exchange{command: xs[3].command})
			case c.c3:
				laid = append(laid, exchange{command: xs[4].command})
			}
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[3].reply, nil)}}, exchange{reply: [][]byte{bytes.Join(xs[4].reply, nil)}})
		laid = append(laid, xs[5:]...)
		return laid
	}

	for _, c := range cases {
		for _, mode := range []string{"no-counter", "counter-flat", "counter-steps-elsewhere"} {
			c, mode := c, mode
			t.Run(c.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				var fn func() uint64
				switch mode {
				case "counter-flat":
					fn = func() uint64 { return 7 }
				case "counter-steps-elsewhere":
					fn = hookLossAfter(7, 8)
				}
				client, server := onTheWire(lay(c), 1<<20)
				rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, fn)
				if w := wrongMocks(t, rec.mocks); len(w) > 0 {
					t.Fatalf("WRONG MOCK case=%s mode=%s: %d wrong mock(s); first: %s", c.name, mode, len(w), w[0])
				}
				requireFramingLost(t, rec)
				if c.wantOnBoundary != "" && !strings.Contains(rec.err.Error(), c.wantOnBoundary) {
					t.Fatalf("case=%s mode=%s RecordV2 = %v, want stop naming %q", c.name, mode, rec.err, c.wantOnBoundary)
				}
			})
		}
	}
}

// TestRecordV2_HookMissSkipClearsMalformedPending pins the malformed = nil
// reset in skipUnderHookLoss: a malformed no-answer command seen while
// serverRealign is active must not linger after a skipped command and cause a
// later legitimate ERR 1835 response to stop the connection.
func TestRecordV2_HookMissSkipClearsMalformedPending(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false) // 18 SELECT exchanges
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}

	// Truncated COM_STMT_CLOSE fails decode and appends to malformed while
	// serverRealign is true (before exchange 2 is skipped under errReadPastCommand).
	malformedClose := exchange{
		command: wrapPacket([]byte{mysql.COM_STMT_CLOSE, 0x01}, 0),
	}
	// After resync, a legitimate query whose server response is ERR 1835
	// (malformed communication packet) must record cleanly instead of being
	// misattributed to the cleared pre-skip malformed command.
	err1835Payload := append([]byte{0xff, byte(errMalformedPacket & 0xff), byte(errMalformedPacket >> 8), '#'}, "HY000Malformed communication packet"...)
	queryErr1835 := exchange{
		command: wrapPacket(append([]byte{mysql.COM_QUERY}, "SELECT 'err1835'"...), 0),
		reply:   [][]byte{wrapPacket(err1835Payload, 1)},
	}
	// Index 4 is the first command after exchange 3 (errReadPastCommand) is
	// skipped and exits serverRealign into re-anchor framing, so if malformed
	// was not cleared by skipUnderHookLoss, takeMalformedAnswers runs on
	// queryErr1835 immediately and stops the connection closed.
	xs = insert(xs, 2, malformedClose)
	xs = insert(xs, 4, queryErr1835)

	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%v, want nil (malformed pending must be cleared on skip)", rec.returned, rec.err)
	}
	if rec.stops != 0 {
		t.Fatalf("stops=%d, want 0", rec.stops)
	}
	// Exchange 1 (tail drop), exchange 3 (errReadPastCommand), and exchange 4
	// (queryErr1835 framed to re-anchor packetWalk) are left out; exchange 2 is
	// malformedClose (no reply); all remaining SELECTs record cleanly.
	if got, want := queryMocks(rec.mocks), len(xs)-4; got != want {
		t.Fatalf("got %d query mocks, want %d", got, want)
	}
}

// TestRecordV2_HookMissSkippedInitDBMarksDatabaseUnknown verifies end-to-end
// that when a COM_INIT_DB / USE command is skipped during hook-loss resync,
// subsequent mocks do not inherit the stale pre-fault database and fail closed
// with databaseUnknown=true until a later explicit database switch restores it.
func TestRecordV2_HookMissSkippedInitDBMarksDatabaseUnknown(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}

	initB := exchange{
		command: cannedCOMInitDB(0, "tenant_b"),
		reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
	}
	ping := exchange{
		command: wrapPacket([]byte{mysql.COM_PING}, 0),
		reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
	}
	initC := exchange{
		command: cannedCOMInitDB(0, "tenant_c"),
		reply:   [][]byte{okResponseWithAffectedRows(1, 0)},
	}
	xs = insert(xs, 2, initB, ping)
	xs = insert(xs, 7, initC)

	client, server := onTheWire(xs, 16384)
	rec := recordPushedWithHookLossOpt(t, client, server, true, time.Minute, true, hookLossAfter(0, 1), nil, "tenant_a")
	if !rec.returned || rec.err != nil {
		t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
	}
	if rec.stops != 0 {
		t.Fatalf("stops=%d, want 0", rec.stops)
	}
	queries := mocksOf(rec.mocks, "COM_QUERY")
	if len(queries) < 6 {
		t.Fatalf("recorded %d COM_QUERY mocks, want at least 6", len(queries))
	}
	// Query 0 (before fault) inherits handshake database "tenant_a".
	if got := queries[0].Spec.Metadata["database"]; got != "tenant_a" {
		t.Fatalf("pre-fault query database = %q, want tenant_a", got)
	}
	// Query immediately after resync (before COM_INIT_DB tenant_c) must fail
	// closed with databaseUnknown=true and empty database.
	if gotDB, gotUnk := queries[1].Spec.Metadata["database"], queries[1].Spec.Metadata["databaseUnknown"]; gotDB != "" || gotUnk != "true" {
		t.Fatalf("post-skip query metadata = (db=%q, unknown=%q), want (\"\", \"true\")", gotDB, gotUnk)
	}
	// Queries after COM_INIT_DB tenant_c restore database="tenant_c".
	lastQ := queries[len(queries)-1]
	if gotDB, gotUnk := lastQ.Spec.Metadata["database"], lastQ.Spec.Metadata["databaseUnknown"]; gotDB != "tenant_c" || gotUnk != "" {
		t.Fatalf("post-initC query metadata = (db=%q, unknown=%q), want (\"tenant_c\", \"\")", gotDB, gotUnk)
	}
}

// TestRecordV2_HookMissSkipAdvancesLastEndForClientFault pins the
// lastEnd = later(lastEnd, reqTs) update in skipUnderHookLoss: if a client
// framing fault happens immediately after a skipped command, the terminal
// in-flight orphan window must start at the skipped command's timestamp rather
// than reaching back to the earlier faulted exchange.
func TestRecordV2_HookMissSkipAdvancesLastEndForClientFault(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7}, false)[:4]
	r1 := bytes.Join(xs[1].reply, nil)
	xs[1].reply = [][]byte{r1[:4]}

	client, server := onTheWire(xs, 16384)
	// Give exchange 2's command a timestamp clearly after exchange 1's command,
	// and merge exchange 3's command into exchange 2's chunk (not at chunk
	// boundary -> nextCommandAfterFault returns ErrFramingLost -> leaveOutInFlight(lastEnd)).
	base := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	for i := range client {
		client[i].ReadAt = base.Add(time.Duration(i+1) * time.Second)
	}
	for i := range server {
		server[i].ReadAt = base.Add(time.Duration(i+1) * time.Second)
	}
	c1At := client[1].ReadAt
	c2At := client[2].ReadAt
	// Append exchange 3's command bytes into exchange 2's chunk so exchange 3
	// starts mid-chunk (atChunk == false -> ErrFramingLost).
	client[2].Bytes = append(append([]byte(nil), client[2].Bytes...), client[3].Bytes...)
	client = client[:3]

	rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(0, 1))
	requireFramingLost(t, rec)
	lastWin, ok := rec.leftOut.last()
	if !ok {
		t.Fatal("expected terminal in-flight orphan span")
	}
	if lastWin[0].Before(c2At) {
		t.Fatalf("terminal in-flight orphan span starts at %v (c1=%v, c2=%v); lastEnd must advance to skipped command's reqTs", lastWin[0], c1At, c2At)
	}
}

// TestRecordV2_HookMissBaselineZeroStartupCallsAndEarlyMiss verifies that
// attaching a pre-captured baseline via supervisor.WithHookLossBaseline:
//   - makes zero calls to the on-demand hook-loss counter on healthy
//     connections (zero startup syscall cost);
//   - detects an early hook miss that already incremented the counter before
//     the parser entered the command phase.
func TestRecordV2_HookMissBaselineZeroStartupCallsAndEarlyMiss(t *testing.T) {
	t.Parallel()

	t.Run("healthy connection makes zero counter calls", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7}, false)
		client, server := onTheWire(xs, 16384)
		var calls atomic.Int64
		baseline := uint64(5)
		rec := recordPushedWithHookLossOpt(t, client, server, true, time.Minute, true, func() uint64 {
			calls.Add(1)
			return 5
		}, &baseline, "")
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want nil", rec.returned, rec.err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("hook-loss counter called %d times on healthy connection, want 0", got)
		}
	})

	t.Run("early hook miss before command phase still resyncs", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		r1 := bytes.Join(xs[1].reply, nil)
		xs[1].reply = [][]byte{r1[:4]}
		client, server := onTheWire(xs, 16384)
		baseline := uint64(5)
		// Counter is ALREADY 6 before command-phase entry (simulating an early
		// hook miss whose periodic tick already ran while the parser was behind).
		rec := recordPushedWithHookLossOpt(t, client, server, true, time.Minute, true, func() uint64 {
			return 6
		}, &baseline, "")
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s) recorded; first: %s", len(w), w[0])
		}
		if !rec.returned || rec.err != nil {
			t.Fatalf("RecordV2 returned=%v err=%v, want nil (early miss must resync)", rec.returned, rec.err)
		}
		if rec.stops != 0 {
			t.Fatalf("stops=%d, want 0", rec.stops)
		}
		if got, want := queryMocks(rec.mocks), len(xs)-3; got != want {
			t.Fatalf("got %d query mocks, want %d", got, want)
		}
	})
}

// TestRecordV2_HookMissPipelinedErrReadPastCommandStopsClosed verifies that a
// 2-deep pipelined connection (with zero bytes lost on this connection and a
// node-wide hook-loss counter stepping elsewhere) cannot bypass
// errReadPastCommand to pair C3 with C2's answer A2 and shift the connection.
func TestRecordV2_HookMissPipelinedErrReadPastCommandStopsClosed(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	a1Cases := []struct {
		name  string
		reply [][]byte
	}{
		{
			name:  "a1-unframed-0xfb",
			reply: [][]byte{wrapPacket([]byte{0xfb, 'x'}, 1)},
		},
		{
			name: "a1-bad-seq-2pkt",
			reply: [][]byte{
				append(
					[]byte{0x01, 0x00, 0x00, 0x01, 0x06},
					[]byte{0x01, 0x00, 0x00, 0x06, 0x00}...,
				),
			},
		},
	}
	lay := func(a1 [][]byte) []exchange {
		var laid []exchange
		laid = append(laid, xs[0])
		laid = append(laid, exchange{command: xs[1].command})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: a1})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		return laid
	}

	for _, ac := range a1Cases {
		for _, mode := range []string{"no-counter", "counter-flat", "counter-steps-elsewhere"} {
			ac, mode := ac, mode
			t.Run(ac.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				var fn func() uint64
				switch mode {
				case "counter-flat":
					fn = func() uint64 { return 7 }
				case "counter-steps-elsewhere":
					fn = hookLossAfter(7, 8)
				}
				client, server := onTheWire(lay(ac.reply), 1<<20)
				rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, fn)
				if w := wrongMocks(t, rec.mocks); len(w) > 0 {
					t.Fatalf("WRONG MOCK case=%s mode=%s: %d wrong mock(s); first: %s", ac.name, mode, len(w), w[0])
				}
				requireFramingLost(t, rec)
				if got := queryMocks(rec.mocks); got != 1 {
					t.Fatalf("case=%s mode=%s recorded %d query mocks, want 1 (must stop at C2)", ac.name, mode, got)
				}
			})
		}
	}
}

// TestRecordV2_HookMissThreeDeepSplitPacketWalkAnchorStopsClosed verifies that
// pipelining C2 into the middle of a split server packet whose trailing bytes
// resemble a MySQL packet header ([00 00 00 01]) never triggers walk.anchor()
// under a stepping global hook-loss counter and stops closed at C2 with zero
// wrong mocks.
func TestRecordV2_HookMissThreeDeepSplitPacketWalkAnchorStopsClosed(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	ok := frame([][]byte{{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}})[0]
	at := func(p []byte, id byte) []byte {
		p = append([]byte{}, p...)
		p[3] = id
		return p
	}
	var laid []exchange
	laid = append(laid, xs[:2]...)
	laid = append(laid, exchange{command: xs[2].command})
	for id := 1; id <= 255; id++ {
		if id == 1 {
			laid = append(laid, exchange{reply: [][]byte{wrapPacket(nil, 1)}})
		} else {
			laid = append(laid, exchange{reply: [][]byte{wrapPacket([]byte("row"), byte(id))}})
		}
	}
	p256 := wrapPacket([]byte{'r', 'o', 'w', 0x00, 0x00, 0x00, 0x01}, 0)
	laid = append(laid, exchange{reply: [][]byte{p256[:7]}})
	laid = append(laid, exchange{command: xs[3].command})
	laid = append(laid, exchange{reply: [][]byte{p256[7:]}})
	laid = append(laid, exchange{command: xs[4].command})
	laid = append(laid, exchange{reply: [][]byte{at(ok, 1)}})
	laid = append(laid, exchange{command: xs[5].command})
	laid = append(laid, exchange{reply: [][]byte{wrapPacket([]byte("row"), 2)}})
	laid = append(laid,
		exchange{reply: [][]byte{bytes.Join(xs[3].reply, nil)}},
		exchange{reply: [][]byte{bytes.Join(xs[4].reply, nil)}},
		exchange{reply: [][]byte{bytes.Join(xs[5].reply, nil)}},
	)
	laid = append(laid, xs[6:]...)

	for _, mode := range []string{"no-counter", "counter-flat", "counter-steps-elsewhere"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var fn func() uint64
			switch mode {
			case "counter-flat":
				fn = func() uint64 { return 7 }
			case "counter-steps-elsewhere":
				fn = hookLossAfter(7, 8)
			}
			client, server := onTheWire(laid, 1<<20)
			rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, fn)
			if w := wrongMocks(t, rec.mocks); len(w) > 0 {
				t.Fatalf("WRONG MOCK mode=%s: %d wrong mock(s); first: %s", mode, len(w), w[0])
			}
			requireFramingLost(t, rec)
			if !strings.Contains(rec.err.Error(), "it falls inside a packet") {
				t.Fatalf("mode=%s RecordV2 = %v, want stop at C2 naming split packet", mode, rec.err)
			}
			if got := queryMocks(rec.mocks); got != 2 {
				t.Fatalf("mode=%s recorded %d query mocks, want 2 (must stop at C2)", mode, got)
			}
		})
	}
}

// TestRecordV2_HookMissPipelinedMidA1ErrReadPastCommandStopsClosed verifies
// that pipelining C2 between A1's first packet and A1's faulting second packet
// (zero straddling packet across C2) stops closed at C2 under a stepping
// global hook-loss counter rather than skipping C2 and shifting the connection.
func TestRecordV2_HookMissPipelinedMidA1ErrReadPastCommandStopsClosed(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	var laid []exchange
	laid = append(laid, xs[0])
	laid = append(laid, exchange{command: xs[1].command})
	laid = append(laid, exchange{reply: [][]byte{{0x01, 0x00, 0x00, 0x01, 0x06}}})
	laid = append(laid, exchange{command: xs[2].command})
	laid = append(laid, exchange{reply: [][]byte{{0x01, 0x00, 0x00, 0x06, 0x00}}})
	laid = append(laid, exchange{reply: [][]byte{{0x01, 0x00, 0x00, 0x01, 0x00}}})
	for i := 3; i < len(xs); i++ {
		laid = append(laid, exchange{command: xs[i].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
	}
	laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})

	for _, mode := range []string{"no-counter", "counter-flat", "counter-steps-elsewhere"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var fn func() uint64
			switch mode {
			case "counter-flat":
				fn = func() uint64 { return 7 }
			case "counter-steps-elsewhere":
				fn = hookLossAfter(7, 8)
			}
			client, server := onTheWire(laid, 1<<20)
			rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, fn)
			if w := wrongMocks(t, rec.mocks); len(w) > 0 {
				t.Fatalf("WRONG MOCK mode=%s: %d wrong mock(s); first: %s", mode, len(w), w[0])
			}
			requireFramingLost(t, rec)
			if got := queryMocks(rec.mocks); got != 1 {
				t.Fatalf("mode=%s recorded %d query mocks, want 1 (must stop at C2)", mode, got)
			}
		})
	}
}

// TestRecordV2_HookMissPipelinedMidA1SplitPacketWalkAnchorStopsClosed verifies
// that pipelining C2 mid-A1 followed by a split packet p3 across C3 (no
// straddling packet across C2) stops closed at C2 under a stepping global
// hook-loss counter with zero wrong mocks.
func TestRecordV2_HookMissPipelinedMidA1SplitPacketWalkAnchorStopsClosed(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	p3 := wrapPacket([]byte{'r', 'o', 'w', 0x00, 0x00, 0x00, 0x01}, 2)
	var laid []exchange
	laid = append(laid, xs[0])
	laid = append(laid, exchange{command: xs[1].command})
	laid = append(laid, exchange{reply: [][]byte{{0x01, 0x00, 0x00, 0x01, 0x06}}})
	laid = append(laid, exchange{command: xs[2].command})
	laid = append(laid, exchange{reply: [][]byte{{0x01, 0x00, 0x00, 0x06, 0x00}}})
	laid = append(laid, exchange{reply: [][]byte{p3[:7]}})
	laid = append(laid, exchange{command: xs[3].command})
	laid = append(laid, exchange{reply: [][]byte{p3[7:]}})
	for i := 4; i < len(xs); i++ {
		laid = append(laid, exchange{command: xs[i].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-2].reply, nil)}})
	}
	laid = append(laid,
		exchange{reply: [][]byte{bytes.Join(xs[len(xs)-2].reply, nil)}},
		exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}},
	)

	for _, mode := range []string{"no-counter", "counter-flat", "counter-steps-elsewhere"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var fn func() uint64
			switch mode {
			case "counter-flat":
				fn = func() uint64 { return 7 }
			case "counter-steps-elsewhere":
				fn = hookLossAfter(7, 8)
			}
			client, server := onTheWire(laid, 1<<20)
			rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, fn)
			if w := wrongMocks(t, rec.mocks); len(w) > 0 {
				t.Fatalf("WRONG MOCK mode=%s: %d wrong mock(s); first: %s", mode, len(w), w[0])
			}
			requireFramingLost(t, rec)
			if got := queryMocks(rec.mocks); got != 1 {
				t.Fatalf("mode=%s recorded %d query mocks, want 1 (must stop at C2)", mode, got)
			}
		})
	}
}

// TestRecordV2_HookMissMidConnJoinUnanchoredWalkAnchorStopsClosed verifies
// that on a mid-connection join where packetWalk is not yet anchored (walk.on
// == false), a stepping global hook-loss counter does not treat !walk.on as
// mid-packet framing loss or trigger walk.anchor() on a split packet.
func TestRecordV2_HookMissMidConnJoinUnanchoredWalkAnchorStopsClosed(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	ok := frame([][]byte{{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}})[0]
	at := func(p []byte, id byte) []byte {
		p = append([]byte{}, p...)
		p[3] = id
		return p
	}
	var prefix []byte
	for id := 1; id <= 255; id++ {
		if id == 1 {
			prefix = append(prefix, wrapPacket(nil, 1)...)
		} else {
			prefix = append(prefix, wrapPacket([]byte("row"), byte(id))...)
		}
	}
	p256 := wrapPacket([]byte{'r', 'o', 'w', 0x00, 0x00, 0x00, 0x01}, 0)

	for _, mode := range []string{"no-counter", "counter-flat", "counter-steps-elsewhere"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			j := newJoinedMidStream(t)
			j.ownLeg(t, j.caps)
			var fn func() uint64
			switch mode {
			case "counter-flat":
				fn = func() uint64 { return 7 }
			case "counter-steps-elsewhere":
				fn = hookLossAfter(7, 8)
			}
			if fn != nil {
				j.ctx = supervisor.WithHookLossCount(j.ctx, fn)
				j.h.sess.Ctx = j.ctx
			}
			j.h.pushClient(xs[2].command, j.at())
			j.h.pushDest(prefix, j.at())
			j.h.pushDest(p256[:7], j.at())
			j.h.pushClient(xs[3].command, j.at())
			j.h.pushDest(p256[7:], j.at())
			j.h.pushClient(xs[4].command, j.at())
			j.h.pushDest(at(ok, 1), j.at())
			j.h.pushClient(xs[5].command, j.at())
			j.h.pushDest(wrapPacket([]byte("row"), 2), j.at())
			j.h.pushDest(bytes.Join(xs[3].reply, nil), j.at())
			j.h.pushDest(bytes.Join(xs[4].reply, nil), j.at())
			j.h.pushDest(bytes.Join(xs[5].reply, nil), j.at())
			for _, ex := range xs[6:10] {
				j.exchange(ex.command, [][]byte{bytes.Join(ex.reply, nil)})
			}
			mocks, err := j.run(t)
			if w := wrongMocks(t, mocks); len(w) > 0 {
				t.Fatalf("WRONG MOCK mode=%s: %d wrong mock(s); first: %s", mode, len(w), w[0])
			}
			if err == nil || !strings.Contains(err.Error(), "were not followed from a packet boundary") {
				t.Fatalf("mode=%s err = %v, want stop naming unanchored packet walk", mode, err)
			}
			if got := queryMocks(mocks); got != 0 {
				t.Fatalf("mode=%s recorded %d query mocks, want 0", mode, got)
			}
		})
	}
}

// TestRecordV2_HookMissOnBoundarySeq0AfterMidPacketFaultStopsClosed pins the
// walk.midPacket() guard in realignAnswer when faultMidPacket is true: if the
// walk returns to a packet boundary before the cut and refuses on-boundary
// (last packet sequence id == 0), realignAnswer must stop closed instead of
// re-anchoring.
func TestRecordV2_HookMissOnBoundarySeq0AfterMidPacketFaultStopsClosed(t *testing.T) {
	t.Parallel()
	xs := kitTraffic(t, []int{7, 8}, false)
	// Exchange 1 faults on bad seq 6 header [01 00 00 06] leaving walk.rest=1
	// (faultMidPacket=true), then its 1-byte payload 0x00 and a whole seq-0
	// packet [01 00 00 00 00] arrive before C2 so walk is ON boundary at C2
	// (walk.midPacket()==false) with walk.last==0.
	xs[1].reply = [][]byte{
		append([]byte{0x01, 0x00, 0x00, 0x01, 0x06, 0x01, 0x00, 0x00, 0x06, 0x00},
			[]byte{0x01, 0x00, 0x00, 0x00, 0x00}...),
	}
	rec := recordWireWithHookLoss(t, xs, 16384, true, time.Minute, hookLossAfter(0, 1))
	requireFramingLost(t, rec)
	if !strings.Contains(rec.err.Error(), "the last packet before it has sequence id 0") {
		t.Fatalf("RecordV2 = %v, want on-boundary seq-0 stop", rec.err)
	}
	if got := queryMocks(rec.mocks); got != 1 {
		t.Fatalf("recorded %d query mocks, want 1 (must stop at C2)", got)
	}
}

// TestRecordV2_HookMissZeroLossSplitPipeliningStopsClosed verifies that all
// zero-byte-loss split-packet pipelining shapes (0xFB split + wrapped tail,
// 0xFB split + mid-row anchor, 256-packet undecodable row split, spec-compliant
// mid-connection join legacy-EOF + split row, and bad-seq split with empty
// spoofed packets) stop closed with zero wrong mocks under a stepping global
// hook-loss counter.
func TestRecordV2_HookMissZeroLossSplitPipeliningStopsClosed(t *testing.T) {
	t.Parallel()

	t.Run("0xFB_split_wrapped_coalesce", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		fb := wrapPacket([]byte{0xfb, 'x'}, 1)
		tail1 := wrapPacket([]byte{0x00}, 1)
		tail2 := wrapPacket([]byte{0x00}, 2)
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{fb[:4]}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{fb[4:], tail1, tail2}, nil)}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("0xFB_split_mid_row_anchor", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		fb := wrapPacket([]byte{0xfb, 'x'}, 1)
		p2 := wrapPacket([]byte{'r', 'o', 'w', 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x02}, 2)
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{fb[:4]}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{fb[4:], p2[:7]}, nil)}})
		laid = append(laid, exchange{command: xs[3].command})
		laid = append(laid, exchange{reply: [][]byte{p2[7:]}})
		for i := 4; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-2].reply, nil)}})
		}
		laid = append(laid,
			exchange{reply: [][]byte{bytes.Join(xs[len(xs)-2].reply, nil)}},
			exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}},
		)
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("256pkt_undecodable_row_split", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		cols := sessionColumns(t, "payload")
		var pkts [][]byte
		pkts = append(pkts, wrapPacket([]byte{byte(len(cols))}, 1))
		for i, c := range cols {
			pkts = append(pkts, wrapPacket(c, byte(2+i)))
		}
		pkts = append(pkts, wrapPacket(eofPayload, 8))
		for seq := 9; seq <= 255; seq++ {
			pkts = append(pkts, wrapPacket(sessionRow(seq, 1), byte(seq)))
		}
		badRow := wrapPacket([]byte{0x50, 'a'}, 0)
		pkt257 := wrapPacket(sessionRow(257, 1), 1)
		pkt258 := wrapPacket(eofPayload, 2)
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(append(pkts, badRow[:4]), nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{badRow[4:], pkt257, pkt258}, nil)}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("midconn_legal_legacy_eof_split", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		cols := sessionColumns(t, "payload")[:1]
		pkt1 := wrapPacket([]byte{1}, 1)
		pkt2 := wrapPacket(cols[0], 2)
		legacyEOF := wrapPacket(eofPayload, 3)
		rowPayload := append([]byte{0x0b, 'r', 'o', 'w'}, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x02)
		rowPkt := wrapPacket(rowPayload, 4)
		finalEOF := wrapPacket(eofPayload, 5)

		var okReplies [][][]byte
		for _, ex := range xs {
			if len(ex.reply) == 1 {
				okReplies = append(okReplies, ex.reply)
				continue
			}
			var newPayloads [][]byte
			for idx, p := range ex.reply {
				if idx == 7 {
					continue
				}
				if idx == len(ex.reply)-1 {
					newPayloads = append(newPayloads, okEOFPayload)
				} else {
					newPayloads = append(newPayloads, p[4:])
				}
			}
			okReplies = append(okReplies, frame(newPayloads))
		}

		j := newJoinedMidStream(t)
		j.ownLeg(t, j.caps)
		j.ctx = supervisor.WithHookLossCount(j.ctx, hookLossAfter(7, 8))
		j.h.sess.Ctx = j.ctx
		j.exchange(xs[0].command, okReplies[0])
		j.h.pushClient(xs[1].command, j.at())
		j.h.pushDest(bytes.Join([][]byte{pkt1, pkt2, legacyEOF[:4]}, nil), j.at())
		j.h.pushClient(xs[2].command, j.at())
		j.h.pushDest(bytes.Join([][]byte{legacyEOF[4:], rowPkt[:8]}, nil), j.at())
		j.h.pushClient(xs[3].command, j.at())
		j.h.pushDest(bytes.Join([][]byte{rowPkt[8:], finalEOF}, nil), j.at())
		for i := 4; i < 10; i++ {
			j.h.pushClient(xs[i].command, j.at())
			j.h.pushDest(bytes.Join(okReplies[i-2], nil), j.at())
		}
		j.h.pushDest(bytes.Join(okReplies[8], nil), j.at())
		j.h.pushDest(bytes.Join(okReplies[9], nil), j.at())
		mocks, err := j.run(t)
		if w := wrongMocks(t, mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		if err == nil {
			t.Fatal("expected framing stop on mid-conn legacy EOF split pipeline, got nil")
		}
	})

	t.Run("bad_seq_split_empty_packet_spoof", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		var badHdr [4]byte
		binary.LittleEndian.PutUint32(badHdr[:], 11)
		badHdr[3] = 6
		badPayload1 := []byte("row")
		badPayload2 := []byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x02}
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{
			{0x01, 0x00, 0x00, 0x01, 0x06},
			badHdr[:],
			badPayload1,
		}, nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{badPayload2}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("malformed_close_then_2pkt_query_split_row", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		cols := sessionColumns(t, "payload")[:1]

		malformedClose := wrapPacket([]byte{mysql.COM_STMT_CLOSE}, 0)
		bigPkt0 := make([]byte, 4+mysqlUtils.MaxPacketPayload)
		bigPkt0[0], bigPkt0[1], bigPkt0[2], bigPkt0[3] = 0xff, 0xff, 0xff, 0x00
		bigPkt0[4] = mysql.COM_QUERY
		copy(bigPkt0[5:], "SELECT /*")
		for i := 14; i < len(bigPkt0)-2; i++ {
			bigPkt0[i] = 'a'
		}
		bigPkt0[len(bigPkt0)-2] = '*'
		bigPkt0[len(bigPkt0)-1] = '/'
		bigPkt1 := wrapPacket([]byte(" 1"), 1)
		bigQuery := append(bigPkt0, bigPkt1...)

		err1835Payload := append([]byte{0xff, 0x2b, 0x07, '#', 'H', 'Y', '0', '0', '0'}, "Malformed communication packet"...)
		err1835Pkt := wrapPacket(err1835Payload, 1)

		a1ColCount := wrapPacket([]byte{1}, 2)
		a1ColDef := wrapPacket(cols[0], 3)
		a1MidEOF := wrapPacket(eofPayload, 4)
		rowData := []byte{'r', 'o', 'w', 0x01, 0x00, 0x00, 0x01, 0xaa}
		a1Row := wrapPacket(append([]byte{byte(len(rowData))}, rowData...), 5)
		a1FinalEOF := wrapPacket(eofPayload, 6)

		s1 := bytes.Join([][]byte{err1835Pkt, a1ColCount, a1ColDef, a1MidEOF, a1Row[:len(a1Row)-5]}, nil)
		s2 := bytes.Join([][]byte{a1Row[len(a1Row)-5:], a1FinalEOF}, nil)

		var laid []exchange
		laid = append(laid, xs[0], exchange{command: malformedClose}, exchange{command: bigQuery})
		laid = append(laid, exchange{reply: [][]byte{s1}}, exchange{command: xs[2].command}, exchange{reply: [][]byte{s2}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})

		client, server := onTheWire(laid, 32<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
		if !strings.Contains(rec.err.Error(), "the server's packets do not show") {
			t.Fatalf("expected immediate walk.cut refusal without entering re-anchor, got: %v", rec.err)
		}
	})

	t.Run("held_prepare_malformed_close_split_row", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		cols := sessionColumns(t, "payload")[:1]
		var okReplies [][][]byte
		for _, ex := range xs {
			if len(ex.reply) == 1 {
				okReplies = append(okReplies, ex.reply)
				continue
			}
			var newPayloads [][]byte
			for idx, p := range ex.reply {
				if idx == 7 {
					continue
				}
				if idx == len(ex.reply)-1 {
					newPayloads = append(newPayloads, okEOFPayload)
				} else {
					newPayloads = append(newPayloads, p[4:])
				}
			}
			okReplies = append(okReplies, frame(newPayloads))
		}

		def := columnPayload(t, &mysql.ColumnDefinition41{
			Catalog: "def", Name: "?", OrgName: "?",
			FixedLength: 0x0c, CharacterSet: 0x3f, ColumnLength: 20,
			Type: byte(mysql.FieldTypeLongLong),
		})
		prepareCmd := wrapPacket(append([]byte{mysql.COM_STMT_PREPARE}, "SELECT ?"...), 0)
		prepareResp := prepareOK(true, [][]byte{def}, nil)
		malformedClose := wrapPacket([]byte{mysql.COM_STMT_CLOSE}, 0)

		bigPkt0 := make([]byte, 4+mysqlUtils.MaxPacketPayload)
		bigPkt0[0], bigPkt0[1], bigPkt0[2], bigPkt0[3] = 0xff, 0xff, 0xff, 0x00
		bigPkt0[4] = mysql.COM_QUERY
		copy(bigPkt0[5:], "SELECT /*")
		for i := 14; i < len(bigPkt0)-2; i++ {
			bigPkt0[i] = 'a'
		}
		bigPkt0[len(bigPkt0)-2] = '*'
		bigPkt0[len(bigPkt0)-1] = '/'
		bigPkt1 := wrapPacket([]byte(" 1"), 1)
		bigQuery := append(bigPkt0, bigPkt1...)

		err1835Payload := append([]byte{0xff, 0x2b, 0x07, '#', 'H', 'Y', '0', '0', '0'}, "Malformed communication packet"...)
		err1835Pkt := wrapPacket(err1835Payload, 1)
		a1ColCount := wrapPacket([]byte{1}, 2)
		a1ColDef := wrapPacket(cols[0], 3)
		rowData := []byte{'r', 'o', 'w', 0x01, 0x00, 0x00, 0x01, 0xaa}
		a1Row := wrapPacket(append([]byte{byte(len(rowData))}, rowData...), 4)
		a1FinalOK := wrapPacket(okEOFPayload, 5)

		s1 := bytes.Join([][]byte{err1835Pkt, a1ColCount, a1ColDef, a1Row[:len(a1Row)-5]}, nil)
		s2 := bytes.Join([][]byte{a1Row[len(a1Row)-5:], a1FinalOK}, nil)

		j := newJoinedMidStream(t)
		j.ctx = supervisor.WithHookLossCount(j.ctx, hookLossAfter(7, 8))
		j.h.sess.Ctx = j.ctx
		j.exchange(xs[0].command, okReplies[0])
		j.exchange(prepareCmd, [][]byte{bytes.Join(prepareResp, nil)})
		j.h.pushClient(malformedClose, j.at())
		j.h.pushClient(bigQuery, j.at())
		j.h.pushDest(s1, j.at())
		j.h.pushClient(xs[2].command, j.at())
		j.h.pushDest(s2, j.at())
		for i := 3; i < 10; i++ {
			j.h.pushClient(xs[i].command, j.at())
			j.h.pushDest(bytes.Join(okReplies[i-1], nil), j.at())
		}
		j.h.pushDest(bytes.Join(okReplies[9], nil), j.at())

		mocks, err := j.run(t)
		if w := wrongMocks(t, mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		if err == nil {
			t.Fatal("expected framing stop on held PREPARE + malformed close split row, got nil")
		}
	})

	t.Run("bad_seq_split_nonempty_payload_spoof", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		var badHdr [4]byte
		binary.LittleEndian.PutUint32(badHdr[:], 14)
		badHdr[3] = 6
		badPayload1 := []byte("row")
		badPayload2 := []byte{
			0x01, 0x00, 0x00, 0x01, 0xaa,
			0x02, 0x00, 0x00, 0x02, 0xbb, 0xcc,
		}
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{
			{0x01, 0x00, 0x00, 0x01, 0x06},
			badHdr[:],
			badPayload1,
		}, nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{badPayload2}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("bad_seq_split_crafted_valid_ok_shadow_walk", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		fakeOK := okResponseWithAffectedRows(1, 0) // 11-byte valid OK packet at seq=1
		var badHdr [4]byte
		binary.LittleEndian.PutUint32(badHdr[:], uint32(3+len(fakeOK)))
		badHdr[3] = 6
		badPayload1 := []byte("row")

		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{
			{0x01, 0x00, 0x00, 0x01, 0x06},
			badHdr[:],
			badPayload1,
		}, nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{fakeOK}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("bad_seq_split_double_crafted_ok_shadow_walk", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		fakeOK := okResponseWithAffectedRows(1, 0) // 11-byte valid OK packet at seq=1
		var badHdr [4]byte
		binary.LittleEndian.PutUint32(badHdr[:], uint32(3+2*len(fakeOK)))
		badHdr[3] = 6
		badPayload1 := []byte("row")

		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{
			{0x01, 0x00, 0x00, 0x01, 0x06},
			badHdr[:],
			badPayload1,
		}, nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{fakeOK}})
		laid = append(laid, exchange{command: xs[3].command})
		laid = append(laid, exchange{reply: [][]byte{fakeOK}})
		for i := 4; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-2].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-2].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("bad_seq_split_0xfb_reanchor_fail", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		// S1 has badHdr (len=9, seq=6) + 3 bytes "row", leaving walk.rest=6.
		// S2 starts with a 6-byte 0xFB LOCAL INFILE packet at seq=1 (exhausting
		// walk.rest to 0 so walk.seen stays false on C2's fail) followed by
		// spoofed seq=1 + seq=2 packets so a second realign would approve C3->A2.
		// Because C2 is a re-anchor proof exchange (t.reanchoring=true), fail()
		// must stop closed immediately instead of realigning a second time.
		var badHdr [4]byte
		binary.LittleEndian.PutUint32(badHdr[:], 9)
		badHdr[3] = 6
		badPayload1 := []byte("row")
		s2 := []byte{
			0x02, 0x00, 0x00, 0x01, 0xfb, 'x',
			0x01, 0x00, 0x00, 0x01, 'a',
			0x01, 0x00, 0x00, 0x02, 'b',
		}

		var laid []exchange
		laid = append(laid, xs[0], exchange{command: xs[1].command})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{
			{0x01, 0x00, 0x00, 0x01, 0x06},
			badHdr[:],
			badPayload1,
		}, nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{s2}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})

		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("change_user_split_auth_switch", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		fakeOK := okResponseWithAffectedRows(1, 0)
		changeUser := wrapPacket(append([]byte{mysql.COM_CHANGE_USER}, "root\x00\x00test\x00"...), 0)
		authSwitch := wrapPacket(append([]byte{0xfe}, "mysql_native_password\x0001234567890123456789\x00"...), 1)
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: changeUser})
		laid = append(laid, exchange{reply: [][]byte{authSwitch[:10]}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{append(append([]byte{}, authSwitch[10:]...), fakeOK...)}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})

	t.Run("stmt_fetch_unexpected_packet_split", func(t *testing.T) {
		t.Parallel()
		xs := kitTraffic(t, []int{7, 8}, false)
		fakeOK := okResponseWithAffectedRows(1, 0)
		fetchPayload := make([]byte, 9)
		fetchPayload[0] = comStmtFetch
		binary.LittleEndian.PutUint32(fetchPayload[1:5], 1)
		binary.LittleEndian.PutUint32(fetchPayload[5:9], 10)
		fetchCmd := wrapPacket(fetchPayload, 0)
		row1 := wrapPacket([]byte{0x00, 0x00, 0x01}, 1)
		badFetchPkt := wrapPacket(append([]byte{0x05, 'r', 'o', 'w'}, fakeOK...), 2)
		var laid []exchange
		laid = append(laid, xs[0], exchange{command: fetchCmd})
		laid = append(laid, exchange{reply: [][]byte{bytes.Join([][]byte{row1, badFetchPkt[:8]}, nil)}})
		laid = append(laid, exchange{command: xs[2].command})
		laid = append(laid, exchange{reply: [][]byte{badFetchPkt[8:]}})
		for i := 3; i < len(xs); i++ {
			laid = append(laid, exchange{command: xs[i].command})
			laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[i-1].reply, nil)}})
		}
		laid = append(laid, exchange{reply: [][]byte{bytes.Join(xs[len(xs)-1].reply, nil)}})
		client, server := onTheWire(laid, 1<<20)
		rec := recordPushedWithHookLoss(t, client, server, true, time.Minute, true, hookLossAfter(7, 8))
		if w := wrongMocks(t, rec.mocks); len(w) > 0 {
			t.Fatalf("%d wrong mock(s); first: %s", len(w), w[0])
		}
		requireFramingLost(t, rec)
	})
}
