package recorder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	// vitesslog must load before any vitess code logs: see that package.
	_ "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/vitesslog"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"vitess.io/vitess/go/vt/sqlparser"
)

// maxOverlapHold caps how many consecutive answered exchanges may stay held
// awaiting capture-order equilibrium before the hold budget is enforced.
// maxOverlapHoldBytes caps the wire payload bytes retained across held
// exchanges; decoded Go result-set structs inside emit closures typically
// occupy 2x-4x their wire size, so a 16 MiB wire cap bounds per-connection
// decoded heap to roughly 32-64 MiB. Reaching either bound fails closed unless
// the connection is positively lossless (a marked forwarding relay with zero
// per-connection capture loss, or a confirmed TCP copied_seq byte-offset stream
// with zero byte gaps and zero per-connection loss), in which case a batch of
// the oldest unconfirmed exchanges is evicted FIFO to keep memory O(1) without
// interrupting healthy sustained pipelining. Unknown-provenance streams and
// any stream with per-connection loss evidence fail closed with zero wrong
// mocks.
const (
	maxOverlapHold          = 128
	overlapEvictTargetCount = maxOverlapHold - maxOverlapHold/4 // 96 (evict 32 per batch)
	maxOverlapHoldBytes     = int64(16 << 20)
	overlapEvictTargetBytes = maxOverlapHoldBytes - maxOverlapHoldBytes/4 // 12 MiB
	heldExchangeOverhead    = int64(256)
)

// closedStop is a pre-closed stop channel for non-blocking FakeConn.PeekOrStop.
var closedStop = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// heldExchange is one exchange held inside overlapHold while capture order
// confirms whether its response was genuinely pipelined or shifted/corrupted
// by a dropped response.
type heldExchange struct {
	id             uint64
	reqTs          time.Time
	respEnd        uint32
	bytes          int64
	emit           func()
	noResp         bool
	pendingPrepare bool
}

// overlapHold buffers exchanges whose responses ended strictly after a
// subsequent client command was already captured, or may have (clientUnknown).
// On genuine client pipelining of depth D, all D commands receive all D
// responses, and a later command that starts at or after maxRespEnd confirms
// and releases every held mock in order. So does the end of ClientStream, or an
// exchange read after them, where clientHasCommandBefore proves that no command
// is missing. An empty stream confirms nothing.
// None of them confirms what is held once bytes are missing that the server sent
// after the first held command (connLossTracker.lostSince): with a whole response
// lost the deficit closes only if a command was lost too.
// When a whole response was dropped (or a truncated packet over-read into the
// next response), the deficit never closes cleanly: when DestStream hits EOF,
// a server disconnect, a framing fault, a malformed no-response command, or
// reaches the hold count/byte bound without positive losslessness, the entire
// unconfirmed chain is discarded fail-closed with zero wrong mocks emitted.
// When the hold budget is reached on a positively lossless connection (a marked
// lossless relay or a confirmed TCP byte-offset stream with zero per-connection
// loss), a batch of the oldest unconfirmed exchanges is evicted FIFO while
// keeping HoldFrom pinned to the earliest remaining held exchange.
type overlapHold struct {
	items         []heldExchange
	answeredCount int
	bufferedBytes int64
	maxRespEnd    uint32
	firstReqTs    time.Time
	nextID        uint64
	discardGen    uint64
}

func (o *overlapHold) active() bool {
	return len(o.items) > 0
}

// exceedsCap reports whether the held chain has reached the count or byte cap.
func (o *overlapHold) exceedsCap() (countExceeded, bytesExceeded bool) {
	return o.answeredCount >= maxOverlapHold, o.bufferedBytes >= maxOverlapHoldBytes
}

// noteFirstReq records the earliest command timestamp held and arms HoldFrom
// so the capture watermark does not advance past held mocks.
func (o *overlapHold) noteFirstReq(sess *supervisor.Session, reqTs time.Time) {
	if o.firstReqTs.IsZero() && !reqTs.IsZero() {
		o.firstReqTs = reqTs
		sess.ClientStream.HoldFrom(reqTs)
	}
}

// holdAnswered appends an answered exchange (emit may be nil when the exchange
// was framed but left out via errNotRecorded) and updates maxRespEnd.
func (o *overlapHold) holdAnswered(sess *supervisor.Session, reqTs time.Time, respEnd uint32, bytes int64, emit func()) {
	o.noteFirstReq(sess, reqTs)
	if bytes < 0 || emit == nil {
		bytes = 0
	}
	o.nextID++
	o.items = append(o.items, heldExchange{
		id:      o.nextID,
		reqTs:   reqTs,
		respEnd: respEnd,
		bytes:   bytes,
		emit:    emit,
	})
	o.answeredCount++
	o.bufferedBytes += bytes
	o.maxRespEnd = seqLater(o.maxRespEnd, respEnd)
	clearPending(sess)
}

// reservePrepare reserves a slot in overlapHold for a heldPrepare created
// while overlapHold is active, returning a callback that installs its emit
// function once the PREPARE settles so emission order is preserved even if
// earlier zero-loss items are evicted from the front of the hold.
func (o *overlapHold) reservePrepare(sess *supervisor.Session, reqTs time.Time, respEnd uint32, bytes int64) func(emit func()) {
	o.noteFirstReq(sess, reqTs)
	if bytes < 0 {
		bytes = 0
	}
	o.nextID++
	id := o.nextID
	gen := o.discardGen
	o.items = append(o.items, heldExchange{
		id:             id,
		reqTs:          reqTs,
		respEnd:        respEnd,
		bytes:          bytes,
		pendingPrepare: true,
	})
	o.answeredCount++
	o.bufferedBytes += bytes
	o.maxRespEnd = seqLater(o.maxRespEnd, respEnd)
	clearPending(sess)
	return func(emit func()) {
		if o.discardGen != gen {
			return
		}
		for i := range o.items {
			if o.items[i].id == id {
				o.items[i].emit = emit
				o.items[i].pendingPrepare = false
				return
			}
		}
		if emit != nil {
			emit()
		}
	}
}

// queueNoResp queues a no-response command behind currently held exchanges so
// mocks are emitted in command order once confirmed.
func (o *overlapHold) queueNoResp(sess *supervisor.Session, reqTs time.Time, bytes int64, emit func()) {
	o.noteFirstReq(sess, reqTs)
	if bytes < 0 || emit == nil {
		bytes = 0
	}
	o.nextID++
	o.items = append(o.items, heldExchange{
		id:     o.nextID,
		reqTs:  reqTs,
		bytes:  bytes,
		emit:   emit,
		noResp: true,
	})
	o.bufferedBytes += bytes
	clearPending(sess)
}

// evictToCap releases a batch of the oldest unconfirmed exchanges FIFO from
// the front of the hold once either cap is exceeded, evicting down to the
// lower batch targets (overlapEvictTargetCount / overlapEvictTargetBytes) so
// sustained pipelines do not trigger eviction on every single exchange. It
// stops before any unresolved pendingPrepare slot and emits each evicted mock
// before advancing HoldFrom to the earliest remaining held exchange. It stops
// before the first response that ended in the read short of bytes too (short:
// connLossTracker.shortGroup): what it lacks may be a response lost before that
// one, which the next read tells.
func (o *overlapHold) evictToCap(sess *supervisor.Session, short uint32) {
	countOver, bytesOver := o.exceedsCap()
	if !countOver && !bytesOver {
		return
	}
	evicted := 0
	for evicted < len(o.items) && (o.answeredCount > overlapEvictTargetCount || o.bufferedBytes > overlapEvictTargetBytes) {
		it := o.items[evicted]
		if it.pendingPrepare || short != 0 && it.respEnd == short {
			break
		}
		if it.emit != nil {
			it.emit()
		}
		o.bufferedBytes -= it.bytes
		if !it.noResp {
			o.answeredCount--
		}
		evicted++
	}
	if evicted == 0 {
		return
	}
	rem := len(o.items) - evicted
	if rem == 0 {
		clear(o.items)
		o.items = o.items[:0]
		o.answeredCount = 0
		o.bufferedBytes = 0
		o.maxRespEnd = 0
		o.firstReqTs = time.Time{}
		sess.ClientStream.HoldFrom(time.Time{})
		return
	}
	copy(o.items, o.items[evicted:])
	clear(o.items[rem:])
	o.items = o.items[:rem]
	var nextTs time.Time
	for _, it := range o.items {
		if !it.reqTs.IsZero() {
			nextTs = it.reqTs
			break
		}
	}
	o.firstReqTs = nextTs
	sess.ClientStream.HoldFrom(nextTs)
}

// flush emits every held mock in order and clears the hold.
func (o *overlapHold) flush(sess *supervisor.Session) {
	if len(o.items) == 0 {
		return
	}
	o.flushThen(sess, nil)
}

// flushThen emits every held mock in order, runs after (if non-nil), and only
// then clears HoldFrom on ClientStream so the capture watermark cannot advance
// past any exchange before its mock is emitted.
func (o *overlapHold) flushThen(sess *supervisor.Session, after func()) {
	items := o.items
	o.items = nil
	o.answeredCount = 0
	o.bufferedBytes = 0
	o.maxRespEnd = 0
	o.firstReqTs = time.Time{}
	for _, it := range items {
		if it.emit != nil {
			it.emit()
		}
	}
	if after != nil {
		after()
	}
	sess.ClientStream.HoldFrom(time.Time{})
}

// discard drops every held mock without emitting it, clears HoldFrom, and
// returns the earliest command timestamp covered by the discarded chain
// (falling back to fallbackTs when zero).
func (o *overlapHold) discard(sess *supervisor.Session, fallbackTs time.Time) (stopTs time.Time, discardedAnswered int) {
	stopTs = fallbackTs
	if !o.firstReqTs.IsZero() && (stopTs.IsZero() || o.firstReqTs.Before(stopTs)) {
		stopTs = o.firstReqTs
	}
	discardedAnswered = o.answeredCount
	o.items = nil
	o.answeredCount = 0
	o.bufferedBytes = 0
	o.maxRespEnd = 0
	o.firstReqTs = time.Time{}
	o.discardGen++
	sess.ClientStream.HoldFrom(time.Time{})
	return stopTs, discardedAnswered
}

// connSeqNext returns the capture sequence immediately following seq,
// matching fakeconn.ConnSeqOf's wrap past 0 (MaxUint32 -> 1).
func connSeqNext(seq uint32) uint32 {
	if seq == math.MaxUint32 {
		return 1
	}
	return seq + 1
}

// seqLater returns the capture sequence that occurred later (or the non-zero
// one when the other is 0).
func seqLater(a, b uint32) uint32 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	if (fakeconn.Chunk{ConnSeq: a}).CapturedBefore(b) {
		return b
	}
	return a
}

// clientOrder says whether a client chunk captured before a server chunk is
// still to be read. clientUnknown, the zero value, is not a "no": an exchange
// recorded on it may hold the answer to another command, so its caller holds
// the exchange.
type clientOrder uint8

const (
	clientUnknown clientOrder = iota // nothing says either way
	clientNone                       // every such chunk was read
	clientBefore                     // one is still to be read
)

// errLostBytes is why an exchange stays unproven when the capture was found to
// have lost bytes of the connection while it was in hand: a command sent before
// its response may be among them.
var errLostBytes = errors.New("the capture lost bytes of the connection")

// clientHasCommandBefore says whether a client chunk captured before the chunk
// numbered limit (Chunk.CapturedBefore) is still to be read. The next chunk on
// the client's stream answers it. With none there, the producer does
// (Session.StreamedBefore), and this waits for as long as the producer says one
// may still come. When the producer cannot say, the answer is clientUnknown at
// once: the stream of an idle client and one whose next chunk is late are both
// empty, and no wait, however long, tells them apart.
//
// A stream that ended hands on nothing more, so what the producer says then is
// final. With no producer to ask, io.EOF is taken for "no such chunk": it is how
// a producer that delivered everything ends a stream. A reader closed while its
// producer could still send (fakeconn.ErrClosed) may have missed one.
//
// "All handed on" is no proof if the producer lost the chunk. One that finds so
// says it on the session before it answers (Session.Order), with the loss flag,
// which stays set for the connection's life, and an incomplete mark, which the
// next mock takes. Both are read after the answer:
//   - Made since this was called, a mark on a flagged connection ends the wait
//     with errLostBytes: nothing read later settles it. So does the flag alone,
//     unless count, the recorder's own count of the server's bytes, tells what is
//     missing (connLossTracker.tells).
//   - A mark from before, on a flagged connection, leaves it unknown. It may be
//     for a chunk captured long after limit (a relay marks a chunk as it drops
//     it, a full queue ahead of the parser), so the client's next chunk settles
//     it, and the end of the stream does not.
//   - The flag alone, from before, says nothing: it may be for bytes of the
//     server, or for a loss the recording has got past.
//
// A producer that numbers chunks by the count of the server's bytes refuses to
// say what came before the one that ends where the count wraps, every 2 GiB
// (number 1). The client's next command settles that. If the client closes
// instead, nothing does, and what is held by then is left out though nothing was
// lost: the last exchange, and of a pipelining client every one held before it.
//
// An error comes with clientUnknown only, and says that nothing read later can
// settle it.
func clientHasCommandBefore(sess *supervisor.Session, count *connLossTracker, limit uint32) (clientOrder, error) {
	if limit == 0 {
		return clientNone, nil
	}
	flagged := sess.HasCaptureLoss
	marked := func() bool { return flagged() && sess.IsMockIncomplete() }
	hadFlag, hadMark := flagged(), marked()
	stop := closedStop
	for {
		c, err := sess.ClientStream.PeekOrStop(stop)
		if err == nil {
			switch {
			case c.ConnSeq == 0:
				return clientUnknown, fakeconn.ErrUnnumbered
			case c.CapturedBefore(limit):
				return clientBefore, nil
			}
			return clientNone, nil
		}
		ended := !errors.Is(err, fakeconn.ErrStopped)
		end, ok, changed := sess.StreamedBefore(fakeconn.FromClient, limit)
		allRead := ok && sess.ClientStream.Consumed() >= end ||
			sess.Order == nil && errors.Is(err, io.EOF)
		lost := marked()
		switch {
		case lost && !hadMark, flagged() && !hadFlag && !count.tells():
			return clientUnknown, errLostBytes
		case allRead && !lost:
			return clientNone, nil
		case ended:
			return clientUnknown, err
		case ok && !allRead:
			stop = nil // the chunk is on its way to the stream: wait for it
		case allRead, changed == nil:
			return clientUnknown, nil
		default:
			stop = changed
		}
	}
}

// shouldHoldForOverlap reports whether an exchange whose command ended in
// chunk cmdLast and whose response ended in chunk respEnd overlaps a
// subsequent client command captured before respEnd. Checking respEnd (rather
// than only respStart) catches both whole-response drops and truncated single-
// packet OK/ERR responses that silently pull bytes from the next command's
// response to satisfy their claimed payload length. It also holds an exchange
// when nothing says whether there is such a command: the next command's own
// number settles that, or the end of the client's stream. The error is
// clientHasCommandBefore's.
func shouldHoldForOverlap(sess *supervisor.Session, count *connLossTracker, cmdLast, respEnd uint32) (bool, error) {
	if cmdLast == 0 || respEnd == 0 {
		return false, nil
	}
	// Unordered streams (e.g. constant ConnSeq 1) cannot order the two
	// directions; cmdLast is not captured before respEnd there.
	if !(fakeconn.Chunk{ConnSeq: cmdLast}).CapturedBefore(respEnd) {
		return false, nil
	}
	// Fast path: when ClientStream is at a chunk boundary and respEnd is
	// the immediately next capture sequence after cmdLast, no client chunk
	// can exist with cmdLast < c < respEnd.
	if sess.ClientStream.AtChunkBoundary() && respEnd == connSeqNext(cmdLast) {
		return false, nil
	}
	order, err := clientHasCommandBefore(sess, count, respEnd)
	return order != clientNone, err
}

// responseImpossibleForCommand checks protocol-level response-shape invariants
// that are guaranteed by the MySQL wire protocol regardless of ConnSeq
// ordering (so they also catch whole-response drops on unordered streams such
// as TLS uprobes). It returns a diagnostic reason when respBundle cannot
// legitimately answer cmdPkt, and "" otherwise.
func responseImpossibleForCommand(decodeCtx *wire.DecodeContext, cmdPkt, respBundle *mysql.PacketBundle) string {
	if cmdPkt == nil || respBundle == nil {
		return ""
	}
	switch req := cmdPkt.Message.(type) {
	case *mysql.QueryPacket:
		if _, isRS := respBundle.Message.(*mysql.TextResultSet); isRS {
			if stmtKind := queryNeverReturnsResultSet(req.Query); stmtKind != "" {
				return fmt.Sprintf("a %s query was answered with a result set", stmtKind)
			}
		}
	case *mysql.StmtExecutePacket:
		if _, isOK := respBundle.Message.(*mysql.OKPacket); isOK && decodeCtx != nil {
			if sp := decodeCtx.PreparedStatements[req.StatementID]; sp != nil && sp.NumColumns > 0 {
				return fmt.Sprintf("a COM_STMT_EXECUTE for a prepared statement with %d result column(s) was answered with an OK packet", sp.NumColumns)
			}
		}
	}
	return ""
}

// queryNeverReturnsResultSet reports a short statement label when query is a
// single MySQL statement that by specification can only answer with OK or ERR
// and never a text result set (SET, USE, BEGIN, START TRANSACTION, COMMIT,
// ROLLBACK, SAVEPOINT, RELEASE SAVEPOINT). It uses the same leading-keyword
// filter and vitess sqlparser AST as lifetime.go so comments, multi-statement
// queries, and MariaDB SET STATEMENT ... FOR SELECT ... never false-positive.
func queryNeverReturnsResultSet(query string) string {
	if len(query) > maxSessionStateQuery {
		return ""
	}
	rest := skipSQLComments(query)
	end := 0
	for end < len(rest) && (rest[end] >= 'a' && rest[end] <= 'z' || rest[end] >= 'A' && rest[end] <= 'Z') {
		end++
	}
	switch strings.ToUpper(rest[:end]) {
	case "SET", "USE", "BEGIN", "START", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE":
	default:
		return ""
	}
	stateParserOnce.Do(func() {
		p, err := sqlparser.New(sqlparser.Options{})
		if err == nil {
			stateParser = p
		}
	})
	if stateParser == nil {
		return ""
	}
	stmt, err := stateParser.Parse(query)
	if err != nil {
		return ""
	}
	switch stmt.(type) {
	case *sqlparser.Set:
		return "SET"
	case *sqlparser.Use:
		return "USE"
	case *sqlparser.Begin:
		return "BEGIN/START TRANSACTION"
	case *sqlparser.Commit:
		return "COMMIT"
	case *sqlparser.Rollback, *sqlparser.SRollback:
		return "ROLLBACK"
	case *sqlparser.Savepoint:
		return "SAVEPOINT"
	case *sqlparser.Release:
		return "RELEASE SAVEPOINT"
	}
	return ""
}

// streamEndedNotServerDrop reports whether err is a stream end (io.EOF or
// fakeconn.ErrClosed) other than errServerDropped.
func streamEndedNotServerDrop(err error) bool {
	return err != nil && !errors.Is(err, errServerDropped) && (errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed))
}

// isContextCancelled reports whether err represents recording stop or context
// cancellation/timeout rather than a wire framing fault.
func isContextCancelled(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return ctx != nil && ctx.Err() != nil && (errors.Is(err, fakeconn.ErrClosed) || errors.Is(err, fakeconn.ErrDeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded))
}

// streamEndedCleanly reports whether err is a normal stream end (io.EOF or
// fakeconn.ErrClosed while ctx is not cancelled) as opposed to context
// cancellation, read deadline, or a framing error.
func streamEndedCleanly(ctx context.Context, err error) bool {
	if isContextCancelled(ctx, err) {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed)
}

// connLossTracker observes chunks arriving on this connection's ClientStream
// and DestStream to verify per-connection capture continuity directly from the
// connection's own streams, without consulting any agent-wide counter:
//   - DestStream SeqNo discontinuities (missing per-direction sequence numbers).
//   - Proxyless TCP byte-offset ConnSeq continuity: in (copied_seq << 1) | dir
//     mode, client chunks are odd, dest chunks are even, and consecutive dest
//     groups advance (ConnSeq >> 1) mod 2^31 by the exact byte length of the
//     new group (accumulating multiple chunks that share a single ConnSeq from
//     a large recv). Any completed dest group with received bytes < expected
//     advance proves lost TCP bytes on this connection's DestStream.
//
// All methods are called on the single RecordV2 parser goroutine.
type connLossTracker struct {
	// Per-direction DestStream SeqNo check.
	lastDestSeqNo uint64
	destSeqNoHole bool

	// Byte-offset (copied_seq << 1 | dir) continuity state.
	byteParityOK      bool
	byteModeConfirmed bool
	hadByteMode       bool
	seenDestChunk     bool
	pendingByteGap    bool
	hasCopiedAnchor   bool
	prevCopied        uint32
	inDestGroup       bool
	curGroupSeq       uint32
	curGroupExpected  uint32
	curGroupBytes     uint64
	curGroupHasAnchor bool

	// since is the command follow was given, and lost whether a group finalized
	// after it lacks bytes the server sent after it.
	since uint32
	lost  bool
}

const (
	connLossMinByteOffsetGroup = 5 // minimum MySQL packet size (4-byte header + >=1 byte payload)
	// connLossFIN is what the end of the server's stream adds to the count of its
	// bytes. A FIN takes one sequence number, so a read that takes it with the
	// server's last bytes is numbered one past them. Nothing follows a FIN, so a
	// group with another after it has none, and one byte is never a lost answer:
	// a packet has connLossMinByteOffsetGroup at least.
	connLossFIN = 1
)

func newConnLossTracker() *connLossTracker {
	return &connLossTracker{
		byteParityOK: true,
	}
}

func (t *connLossTracker) observe(c fakeconn.Chunk) {
	if t == nil {
		return
	}
	if c.Dir == fakeconn.FromDest && c.SeqNo != 0 {
		if t.lastDestSeqNo != 0 && c.SeqNo != t.lastDestSeqNo+1 {
			t.destSeqNoHole = true
		}
		t.lastDestSeqNo = c.SeqNo
	}
	t.observeByteOffset(c)
}

func (t *connLossTracker) disableByteMode() {
	t.byteParityOK = false
	t.byteModeConfirmed = false
}

func (t *connLossTracker) observeByteOffset(c fakeconn.Chunk) {
	if !t.byteParityOK {
		return
	}
	if c.Dir == fakeconn.FromClient {
		if c.ConnSeq == 0 || c.ConnSeq == 1 {
			// Unordered or exact 2 GiB client wraparound chunk: ignore without
			// disturbing an in-progress dest group or anchoring on 0/1.
			return
		}
		if c.ConnSeq&1 == 0 {
			// In proxyless TCP byte-offset numbering, client sends always set bit 0.
			t.disableByteMode()
			return
		}
		// Anchor from a client chunk only before any dest chunk has been seen:
		// at the first command, where the handshake gave no anchor
		// (startCommands), so that its response is checked. Once a dest
		// chunk has been observed, never anchor on a client chunk because a
		// buffered pipelined client chunk can carry an older copied_seq that
		// trails the next dest group.
		if !t.seenDestChunk && !t.hasCopiedAnchor && !t.inDestGroup {
			t.hasCopiedAnchor = true
			t.prevCopied = (c.ConnSeq >> 1) & 0x7fffffff
		}
		return
	}
	// FromDest chunk.
	t.seenDestChunk = true
	if c.ConnSeq == 0 || c.ConnSeq == 1 {
		// Unordered stream or exact 2 GiB copied_seq wraparound: finalize any
		// completed dest group first, carry the byte-offset anchor forward by
		// this chunk's length so a drop immediately after the reset is still
		// caught, and clear byteModeConfirmed until a subsequent anchored dest
		// group finalizes cleanly.
		t.finalizeDestGroup()
		if !t.byteParityOK {
			return
		}
		if t.inDestGroup {
			t.prevCopied = (((t.curGroupSeq >> 1) & 0x7fffffff) + uint32(len(c.Bytes))) & 0x7fffffff
			t.hasCopiedAnchor = true
			t.inDestGroup = false
		} else if t.hasCopiedAnchor {
			t.prevCopied = (t.prevCopied + uint32(len(c.Bytes))) & 0x7fffffff
		}
		t.byteModeConfirmed = false
		return
	}
	if c.ConnSeq&1 == 1 {
		// In proxyless TCP byte-offset numbering, server receives always clear bit 0.
		t.disableByteMode()
		return
	}
	if !t.inDestGroup {
		t.inDestGroup = true
		t.curGroupSeq = c.ConnSeq
		t.curGroupBytes = uint64(len(c.Bytes))
		if t.hasCopiedAnchor {
			t.curGroupHasAnchor = true
			t.curGroupExpected = ((c.ConnSeq >> 1) - t.prevCopied) & 0x7fffffff
		} else {
			t.curGroupHasAnchor = false
		}
		return
	}
	if c.ConnSeq == t.curGroupSeq {
		// Additional slice of the same tcp_recvmsg call (multi-chunk BPF or 32 KiB split).
		t.curGroupBytes += uint64(len(c.Bytes))
		return
	}
	t.finalizeDestGroup()
	if !t.byteParityOK {
		return
	}
	t.hasCopiedAnchor = true
	t.prevCopied = (t.curGroupSeq >> 1) & 0x7fffffff
	t.curGroupSeq = c.ConnSeq
	t.curGroupBytes = uint64(len(c.Bytes))
	t.curGroupHasAnchor = true
	t.curGroupExpected = ((c.ConnSeq >> 1) - t.prevCopied) & 0x7fffffff
}

// counted reports whether the group being read has exactly the bytes its number
// says, which shows that the connection is numbered by the count of its bytes. A
// group with nothing to count from has none.
func (t *connLossTracker) counted() bool {
	return t.curGroupBytes == uint64(t.curGroupExpected) && t.curGroupBytes >= connLossMinByteOffsetGroup
}

// startCommands starts the count anew for the command phase, from the
// handshake's last read if that one was counted. A gap before the first command
// then shows, and the answer to a first command that was lost is not taken for
// bytes too many.
//
// Any other handshake proves nothing about the numbers after it, and the count
// starts at the first command (observeByteOffset). That is so where chunks are
// numbered one by one or not at all, and where a handshake was put in front of a
// connection joined mid-stream. The last read comes after an upgrade to TLS, so
// numbers that changed there are not taken for a count either.
//
// Where nothing of the server's was read yet, what was read is the first command
// of a connection joined mid-stream, and the count has started at it.
func (t *connLossTracker) startCommands() {
	if !t.seenDestChunk {
		return
	}
	next := newConnLossTracker()
	if t.byteParityOK && t.inDestGroup && t.counted() {
		next.hasCopiedAnchor, next.prevCopied = true, t.curGroupSeq>>1
		next.byteModeConfirmed, next.hadByteMode = true, true
	}
	*t = *next
}

func (t *connLossTracker) finalizeDestGroup() {
	if !t.inDestGroup || !t.curGroupHasAnchor {
		return
	}
	exp := uint64(t.curGroupExpected)
	if t.counted() {
		t.byteModeConfirmed = true
		t.hadByteMode = true
	} else if t.curGroupBytes < exp && exp < (1<<30) {
		t.pendingByteGap = true
		t.lost = t.lost || t.missingSince() > 0
	} else if t.curGroupBytes > exp {
		// A real TCP recv never delivers more bytes than copied_seq advanced;
		// disable byte-offset continuity confirmation.
		t.disableByteMode()
	}
}

func (t *connLossTracker) hasDestSeqNoHole() bool {
	return t != nil && t.destSeqNoHole
}

// follow has lostSince look at what the server sent after the command that ended
// in chunk cmd.
func (t *connLossTracker) follow(cmd uint32) { t.since, t.lost = cmd, false }

// lacks returns how many bytes the group being read is short of what its count
// says.
func (t *connLossTracker) lacks() uint32 {
	exp := uint64(t.curGroupExpected)
	if !t.byteParityOK || !t.inDestGroup || !t.curGroupHasAnchor || t.curGroupBytes >= exp || exp >= 1<<30 {
		return 0
	}
	return uint32(exp - t.curGroupBytes)
}

// missingSince returns how many of the bytes that group lacks the server sent
// after the command given to follow. What a group lacks comes before what it has:
// a chunk lost between them would be a hole in its stream.
func (t *connLossTracker) missingSince() uint32 {
	if t.since == 0 {
		return 0
	}
	after := (t.curGroupSeq>>1 - uint32(t.curGroupBytes) - t.since>>1) & 0x7fffffff
	if after >= 1<<30 { // the command was sent after them
		return 0
	}
	return min(t.lacks(), after)
}

// lostSince reports whether bytes the server sent after the command given to
// follow were lost, on a connection numbered by the count of its bytes. The rest
// of the group being read may still come, so a yes is proof only where every
// response the server sent by the group's end was read.
func (t *connLossTracker) lostSince() bool {
	return t.hadByteMode && (t.lost || t.missingSince() > connLossFIN)
}

// lostBefore is lostSince for the answers read before the client's next command,
// which starts in chunk next (0: none was read). A group that ends after that
// command has only been looked at (Peek): what it lacks may still come, and was
// sent after the last of those answers, so it says nothing of them.
func (t *connLossTracker) lostBefore(next uint32) bool {
	if next != 0 && t.inDestGroup && (fakeconn.Chunk{ConnSeq: next}).CapturedBefore(t.curGroupSeq) {
		return t.hadByteMode && t.lost
	}
	return t.lostSince()
}

// tells reports whether this count can be asked what a loss flag set with no mark
// is for. A producer that numbers chunks by byte count sets one for bytes of the
// server only (for the client's it marks the session too:
// supervisor.Session.Order), and can take the server's FIN for one of them. The
// count can be asked once a read has confirmed it, as it then shows any gap
// before what was read (lostSince), and until then if the FIN is all it lacks.
func (t *connLossTracker) tells() bool {
	return t.byteParityOK && (t.hadByteMode || t.lacks() == connLossFIN)
}

// shortGroup is the number of the group being read while it lacks bytes, which
// may be lost or still to come, and 0 otherwise.
func (t *connLossTracker) shortGroup() uint32 {
	if !t.hadByteMode || t.lacks() == 0 {
		return 0
	}
	return t.curGroupSeq
}

func (t *connLossTracker) hasConfirmedByteGap() bool {
	return t != nil && t.hadByteMode && t.pendingByteGap
}

// isByteOffsetLossless reports whether this connection has positively proven
// TCP copied_seq byte-offset continuity with zero byte gaps and zero SeqNo
// holes.
func (t *connLossTracker) isByteOffsetLossless() bool {
	if t == nil {
		return false
	}
	return t.byteParityOK && t.byteModeConfirmed && !t.pendingByteGap && !t.destSeqNoHole
}
