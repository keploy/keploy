package recorder

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"vitess.io/vitess/go/vt/sqlparser"
)

// maxOverlapHold caps how many consecutive answered exchanges may stay held
// awaiting capture-order equilibrium before the recorder fails closed. A
// dropped whole response on a long-lived connection shifts every later
// exchange by one so the backlog never drains; bounding the hold keeps memory
// O(1) and stops a long-lived shifted connection even without EOF or a
// protocol-shape contradiction. Genuine MySQL client pipelines (and the unit
// harnesses that number all client chunks before server chunks) stay well
// below this cap.
const maxOverlapHold = 128

// overlapSettleWindow bounds how long the recorder waits for a potentially
// already-captured next client chunk when ConnSeq has a gap between a command
// and its response and ClientStream currently has no buffered chunk. On a
// healthy sequential relay or onTheWire connection respStart == connSeqNext(cmdLast)
// so this path is never entered; when a whole response was dropped and the next
// command is still in flight on another goroutine, it wakes in microseconds as
// soon as the chunk arrives; on an idle connection whose producer numbers with
// byte offsets (e.g. TCP copied_seq), it bounds idle emission latency cleanly.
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
	reqTs   time.Time
	respEnd uint32
	emit    func()
	noResp  bool
}

// overlapHold buffers exchanges whose responses ended strictly after a
// subsequent client command was already captured. On genuine client pipelining
// of depth D, all D commands receive all D responses and either a later
// command starts at or after maxRespEnd or ClientStream ends/idles with zero
// unanswered commands — confirming and releasing every held mock in order.
// When a whole response was dropped (or a truncated packet over-read into the
// next response), the deficit never closes cleanly: when DestStream hits EOF,
// a server disconnect, a framing fault, a malformed no-response command, or
// maxOverlapHold, the entire unconfirmed chain is discarded fail-closed with
// zero wrong mocks emitted.
type overlapHold struct {
	items         []heldExchange
	answeredCount int
	maxRespEnd    uint32
	firstReqTs    time.Time
}

func (o *overlapHold) active() bool {
	return len(o.items) > 0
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
func (o *overlapHold) holdAnswered(sess *supervisor.Session, reqTs time.Time, respEnd uint32, emit func()) {
	o.noteFirstReq(sess, reqTs)
	o.items = append(o.items, heldExchange{reqTs: reqTs, respEnd: respEnd, emit: emit})
	o.answeredCount++
	o.maxRespEnd = seqLater(o.maxRespEnd, respEnd)
	clearPending(sess)
}

// reservePrepare reserves a slot in overlapHold for a heldPrepare created
// while overlapHold is active, returning a callback that installs its emit
// function once the PREPARE settles so emission order is preserved.
func (o *overlapHold) reservePrepare(sess *supervisor.Session, reqTs time.Time, respEnd uint32) func(emit func()) {
	o.noteFirstReq(sess, reqTs)
	idx := len(o.items)
	o.items = append(o.items, heldExchange{reqTs: reqTs, respEnd: respEnd})
	o.answeredCount++
	o.maxRespEnd = seqLater(o.maxRespEnd, respEnd)
	clearPending(sess)
	return func(emit func()) {
		if idx < len(o.items) {
			o.items[idx].emit = emit
			return
		}
		if emit != nil {
			emit()
		}
	}
}

// queueNoResp queues a no-response command behind currently held exchanges so
// mocks are emitted in command order once confirmed.
func (o *overlapHold) queueNoResp(sess *supervisor.Session, reqTs time.Time, emit func()) {
	o.noteFirstReq(sess, reqTs)
	o.items = append(o.items, heldExchange{reqTs: reqTs, emit: emit, noResp: true})
	clearPending(sess)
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
	o.maxRespEnd = 0
	o.firstReqTs = time.Time{}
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
// non-blockingly; if no chunk is buffered yet and settle > 0, it waits up to
// settle for an in-flight chunk or stream end.
func clientHasCommandBefore(sess *supervisor.Session, limit uint32, settle time.Duration) bool {
	if limit == 0 {
		return false
	}
	c, err := sess.ClientStream.PeekOrStop(closedStop)
	if err == nil {
		return c.ConnSeq != 0 && c.CapturedBefore(limit)
	}
	if !errors.Is(err, fakeconn.ErrStopped) || settle <= 0 {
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
