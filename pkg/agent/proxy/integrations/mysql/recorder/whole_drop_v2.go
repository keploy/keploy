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

// overlapSettleWindow bounds how long the recorder waits for a potentially
// already-captured next client chunk when ConnSeq has a gap between a command
// and its response, ClientStream currently has no buffered chunk, and the
// producer does not supply Session.Order. When Session.Order is set (proxy
// relay and ordered capture producers), StreamedBefore settles ordering
// deterministically without a fixed timer.
var overlapSettleWindow = 50 * time.Millisecond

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
// subsequent client command was already captured. On genuine client pipelining
// of depth D, all D commands receive all D responses and either a later
// command starts at or after maxRespEnd or ClientStream ends/idles with zero
// unanswered commands — confirming and releasing every held mock in order.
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
// before advancing HoldFrom to the earliest remaining held exchange.
func (o *overlapHold) evictToCap(sess *supervisor.Session) {
	countOver, bytesOver := o.exceedsCap()
	if !countOver && !bytesOver {
		return
	}
	evicted := 0
	for evicted < len(o.items) && (o.answeredCount > overlapEvictTargetCount || o.bufferedBytes > overlapEvictTargetBytes) {
		it := o.items[evicted]
		if it.pendingPrepare {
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

// clientHasCommandBefore reports whether ClientStream's next unread chunk was
// captured strictly before limit (Chunk.CapturedBefore). It first peeks
// non-blockingly; if no chunk is buffered yet, it asks the producer via
// Session.StreamedBefore whether any client chunk captured before limit can
// still arrive, waiting deterministically until either that chunk arrives or
// the producer confirms none remains. When the producer does not supply
// Session.Order (e.g. synthetic tests or unordered capture), it falls back to
// waiting up to settle for an in-flight chunk or stream end.
func clientHasCommandBefore(sess *supervisor.Session, limit uint32, settle time.Duration) bool {
	if limit == 0 {
		return false
	}
	c, err := sess.ClientStream.PeekOrStop(closedStop)
	if err == nil {
		return c.ConnSeq != 0 && c.CapturedBefore(limit)
	}
	if !errors.Is(err, fakeconn.ErrStopped) {
		return false
	}
	if sess.Order != nil {
		for {
			end, ok, changed := sess.StreamedBefore(fakeconn.FromClient, limit)
			if ok {
				if sess.ClientStream.Consumed() >= end {
					return false
				}
				c, err := sess.ClientStream.PeekOrStop(nil)
				if err != nil {
					return false
				}
				return c.ConnSeq != 0 && c.CapturedBefore(limit)
			}
			if changed == nil {
				break
			}
			c, err := sess.ClientStream.PeekOrStop(changed)
			if err == nil {
				return c.ConnSeq != 0 && c.CapturedBefore(limit)
			}
			if !errors.Is(err, fakeconn.ErrStopped) {
				return false
			}
		}
	}
	if settle <= 0 {
		return false
	}
	stop := make(chan struct{})
	timer := time.AfterFunc(settle, func() { close(stop) })
	defer timer.Stop()
	c, err = sess.ClientStream.PeekOrStop(stop)
	if err != nil {
		return false
	}
	return c.ConnSeq != 0 && c.CapturedBefore(limit)
}

// shouldHoldForOverlap reports whether an exchange whose command ended in
// chunk cmdLast and whose response ended in chunk respEnd overlaps a
// subsequent client command captured before respEnd. Checking respEnd (rather
// than only respStart) catches both whole-response drops and truncated single-
// packet OK/ERR responses that silently pull bytes from the next command's
// response to satisfy their claimed payload length.
func shouldHoldForOverlap(sess *supervisor.Session, cmdLast, respEnd uint32) bool {
	if cmdLast == 0 || respEnd == 0 {
		return false
	}
	// Unordered streams (e.g. constant ConnSeq 1) cannot order the two
	// directions; cmdLast is not captured before respEnd there.
	if !(fakeconn.Chunk{ConnSeq: cmdLast}).CapturedBefore(respEnd) {
		return false
	}
	// Fast path: when ClientStream is at a chunk boundary and respEnd is
	// the immediately next capture sequence after cmdLast, no client chunk
	// can exist with cmdLast < c < respEnd.
	if sess.ClientStream.AtChunkBoundary() && respEnd == connSeqNext(cmdLast) {
		return false
	}
	return clientHasCommandBefore(sess, respEnd, overlapSettleWindow)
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

// connSeqDistance returns the forward serial distance from earlier to later
// in fakeconn.ConnSeqOf's 1..MaxUint32 ring (skipping 0).
func connSeqDistance(later, earlier uint32) uint32 {
	if later == earlier {
		return 0
	}
	if later > earlier {
		return later - earlier
	}
	return (math.MaxUint32 - earlier) + later
}

// connLossTracker observes chunks arriving on this connection's ClientStream
// and DestStream to detect per-connection capture loss directly from the
// connection's own streams, without consulting any agent-wide counter:
//   - DestStream SeqNo discontinuities (missing per-direction sequence numbers).
//   - Proxyless TCP byte-offset ConnSeq gaps: in (copied_seq << 1) | dir mode,
//     client chunks are odd, dest chunks are even, and consecutive dest groups
//     advance (ConnSeq >> 1) mod 2^31 by the exact byte length of the new group
//     (accumulating multiple chunks that share a single ConnSeq from a large
//     recv). Any completed dest group with received bytes < expected advance
//     proves lost TCP bytes on this connection's DestStream.
//   - Sequential +1 ConnSeq capture holes (when the stream is proven not to be
//     byte-offset numbered): once both ClientStream and DestStream have moved
//     strictly past connSeqNext(frontier), that missing integer can never arrive
//     on either stream and proves a dropped chunk on this connection.
//
// All methods are called on the single handleCommandsV2 parser goroutine.
type connLossTracker struct {
	// Per-direction DestStream SeqNo check.
	lastDestSeqNo uint64
	destSeqNoHole bool

	// Byte-offset (copied_seq << 1 | dir) continuity state.
	byteParityOK      bool
	byteModeConfirmed bool
	everByteConfirmed bool
	everLostByteMode  bool
	seenDestChunk     bool
	pendingByteGap    bool
	hasCopiedAnchor   bool
	prevCopied        uint32
	inDestGroup       bool
	curGroupSeq       uint32
	curGroupExpected  uint32
	curGroupBytes     uint64
	curGroupHasAnchor bool

	// Sequential +1 ConnSeq hole tracker (skipped once byte mode is confirmed).
	hasFrontier     bool
	frontier        uint32
	maxClientSeq    uint32
	maxDestSeq      uint32
	adjacentSeen    int
	seen            map[uint32]struct{}
	seqHoleDetected bool
}

const (
	connLossMinByteOffsetGroup = 5 // minimum MySQL packet size (4-byte header + >=1 byte payload)
	connLossMaxSeqWindow       = 512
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
	t.observeSequential(c)
}

func (t *connLossTracker) disableByteMode() {
	t.byteParityOK = false
	t.byteModeConfirmed = false
	t.everLostByteMode = true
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
		// Anchor from a client chunk only before any dest chunk has been seen
		// (so the very first post-handshake response is checked). Once a dest
		// chunk has been observed, never re-anchor on a client chunk after a
		// mid-pipeline 0/1 wraparound reset because a buffered client chunk
		// can carry an older copied_seq that trails the next dest group.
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
		// completed dest group before resetting the active anchor cleanly.
		t.finalizeDestGroup()
		t.inDestGroup = false
		t.hasCopiedAnchor = false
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

func (t *connLossTracker) finalizeDestGroup() {
	if !t.inDestGroup || !t.curGroupHasAnchor {
		return
	}
	exp := uint64(t.curGroupExpected)
	if t.curGroupBytes == exp && t.curGroupBytes >= connLossMinByteOffsetGroup {
		t.byteModeConfirmed = true
		if !t.everByteConfirmed {
			t.everByteConfirmed = true
			// Clear any sequential-tracker state collected before byte mode
			// confirmed so disabling byte mode later never surfaces a false
			// sequential ConnSeq hole from client = dest + 1 parity pairs.
			t.seqHoleDetected = false
			t.seen = nil
		}
	} else if t.curGroupBytes < exp && exp < (1<<30) {
		t.pendingByteGap = true
	} else if t.curGroupBytes > exp {
		// A real TCP recv never delivers more bytes than copied_seq advanced;
		// disable byte-offset continuity confirmation.
		t.disableByteMode()
	}
}

func (t *connLossTracker) observeSequential(c fakeconn.Chunk) {
	if t.everByteConfirmed || c.ConnSeq <= 1 {
		return
	}
	if c.Dir == fakeconn.FromClient {
		t.maxClientSeq = seqLater(t.maxClientSeq, c.ConnSeq)
	} else {
		t.maxDestSeq = seqLater(t.maxDestSeq, c.ConnSeq)
	}
	if !t.hasFrontier {
		t.hasFrontier = true
		t.frontier = c.ConnSeq
		return
	}
	if c.ConnSeq == t.frontier || c.CapturedBefore(t.frontier) {
		return
	}
	if c.ConnSeq == connSeqNext(t.frontier) {
		t.frontier = c.ConnSeq
		t.adjacentSeen++
		for len(t.seen) > 0 {
			next := connSeqNext(t.frontier)
			if _, ok := t.seen[next]; !ok {
				break
			}
			delete(t.seen, next)
			t.frontier = next
			t.adjacentSeen++
		}
	} else if dist := connSeqDistance(c.ConnSeq, t.frontier); dist <= connLossMaxSeqWindow {
		if t.seen == nil {
			t.seen = make(map[uint32]struct{}, 16)
		}
		if _, dup := t.seen[c.ConnSeq]; !dup {
			if _, ok := t.seen[connSeqNext(c.ConnSeq)]; ok {
				t.adjacentSeen++
			}
			prev := c.ConnSeq - 1
			if prev == 0 {
				prev = math.MaxUint32
			}
			if _, ok := t.seen[prev]; ok {
				t.adjacentSeen++
			}
			t.seen[c.ConnSeq] = struct{}{}
		}
	}
	t.checkSeqHole()
}

func (t *connLossTracker) checkSeqHole() {
	if t.everByteConfirmed || t.seqHoleDetected || !t.hasFrontier || t.adjacentSeen == 0 || t.maxClientSeq == 0 || t.maxDestSeq == 0 {
		return
	}
	missing := fakeconn.Chunk{ConnSeq: connSeqNext(t.frontier)}
	if missing.CapturedBefore(t.maxClientSeq) && missing.CapturedBefore(t.maxDestSeq) {
		t.seqHoleDetected = true
	}
}

func (t *connLossTracker) hasDestSeqNoHole() bool {
	return t != nil && t.destSeqNoHole
}

// isByteOffsetLossless reports whether this connection has positively proven
// TCP copied_seq byte-offset continuity with zero byte gaps, zero SeqNo holes,
// and no loss of byte-offset mode.
func (t *connLossTracker) isByteOffsetLossless() bool {
	if t == nil {
		return false
	}
	return t.byteParityOK && t.byteModeConfirmed && !t.pendingByteGap && !t.everLostByteMode && !t.destSeqNoHole
}

func (t *connLossTracker) detected() bool {
	if t == nil {
		return false
	}
	if t.destSeqNoHole {
		return true
	}
	if t.byteParityOK {
		return t.byteModeConfirmed && t.pendingByteGap
	}
	if t.everByteConfirmed {
		return t.pendingByteGap
	}
	t.checkSeqHole()
	return t.seqHoleDetected
}
