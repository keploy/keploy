package recorder

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	mysqlUtils "go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/utils"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mysql/wire"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.uber.org/zap"
)

// ErrFramingLost is what RecordV2 ends with when it can no longer tell where
// one MySQL packet of the connection ends and the next begins.
//
// The V2 recorder pairs each command with the packets that follow it on the
// server stream, so its mocks are only as right as its framing. Framing is
// lost when bytes are missing from either stream (a capture that dropped some),
// or when a packet arrives that this recorder cannot size the response of. A
// recorder that carries on from there reads packet headers out of the middle
// of row data: it waits for megabytes that are never coming (a header read
// from "000" claims 3,158,064 bytes), or it pairs every later command with
// the previous command's response. Every mock after that point is either
// missing or wrong, and nothing says so.
//
// So it does not carry on from there. When it was a response it lost the
// framing of, with the command read whole, it leaves that exchange out and
// re-aligns at the client's next command (realign): every answer a client that
// waits for each answer before its next command gets starts after that
// command, so the rest of the response is skipped, and only the test cases of
// the exchange it could not frame are left out. A pooled connection carries
// the traffic of every request that borrows it: stopping there left out every
// test case recorded for as long as the connection carried traffic, almost the
// whole recording. Otherwise (a client that pipelines its commands, lost
// framing on the client's stream) it stops: the error retires the parser, and
// the supervisor counts what the connection carries from there as not
// recorded. Fewer mocks, none of them wrong.
//
// The recorder logs it once it knows which of the two follows (reportFault,
// warnFramingLost), so the error wraps supervisor.ErrReported: whoever runs
// the parser does not warn of its retirement again for every connection one
// fault stops.
var ErrFramingLost error = reportedError("mysql: the connection's packet framing is lost")

// reportedError is a sentinel error the recorder logs where it happens, which
// says so to the supervisor (supervisor.ErrReported).
type reportedError string

func (e reportedError) Error() string { return string(e) }
func (reportedError) Unwrap() error   { return supervisor.ErrReported }

// framingLost wraps why framing was lost.
func framingLost(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrFramingLost, fmt.Sprintf(format, args...))
}

// responseFault is lost framing found while reading a response, with what was
// found (msg). It is logged where the command loop decides what follows from
// it (reportFault): the exchange left out and the recording going on from the
// next command, or the connection no longer recorded.
type responseFault struct {
	msg string
	err error
}

func (f *responseFault) Error() string { return f.err.Error() }
func (f *responseFault) Unwrap() error { return f.err }

// found is the lost framing err a response showed, msg saying what was found.
func found(msg string, err error) error {
	return &responseFault{msg: msg, err: err}
}

// reportFault logs lost framing a response showed (found), at WARN through its
// limiter, with what follows from it: realigned, the exchange is left out and
// the connection's recording goes on; otherwise the connection is no longer
// recorded. Lost framing not found in a response was logged where it was.
func reportFault(logger *zap.Logger, sess *supervisor.Session, err error, realigned bool) {
	var f *responseFault
	if !errors.As(err, &f) {
		return
	}
	if !realigned {
		warnFramingLost(logger, sess, f.msg+"; the connection is no longer recorded", err)
		return
	}
	warnLimited(logger, sess, f.msg+"; the exchange is left out, and the connection's recording goes on from its next command", err,
		"user traffic is unaffected. The test cases recorded while this exchange ran are left out of the recording rather than saved without its mock; the connection's later queries are recorded")
}

// leftOutAlone is why an exchange left out alone for the lost framing err its
// response showed is counted as a mock left out (leaveOut), beside
// reportFault's line for it: what was found, and that the connection's
// recording goes on, so the count's own line is not read as the connection's
// stop. The framing is the exchange's to lose, not the connection's, so
// ErrFramingLost's own text is left off.
func leftOutAlone(err error) error {
	return fmt.Errorf("its response cannot be framed (%s); it is left out alone, and the connection's recording goes on from its next command",
		strings.TrimPrefix(err.Error(), ErrFramingLost.Error()+": "))
}

// takenUp is the exchange the recording took up after a response it left out
// (handleCommandsV2's fail, realignAnswer): the first command after it that
// the server answers. Its mock is held, not emitted, until the capture's order
// confirms the bytes taken as its answer were its answer.
//
// The re-align takes the server's first chunk captured after the command for
// the start of its answer. That holds for a client that waits for each answer
// before its next command. A client that sent the command before the answer
// left out ended (it pipelined into that answer's tail, though it had not
// pipelined before) has the rest of that answer captured after its command,
// and the re-align took it for the command's answer: a packet in it whose
// sequence id is not 1 does not frame as one, but a packet at 1 (the sequence
// wraps every 256 packets) that parses as one did, and the command was
// recorded with another answer's bytes. So the answer taken up is held until:
//   - (answerStartsAfter) it starts at the server's first chunk captured after
//     the command, every server byte read before it was captured before the
//     command, and (packetWalk.cut) the server's packets show the response
//     left out ended there; its first packet's sequence id is the one the
//     command's answer starts at, or the recording stops (fail): that packet
//     is not the start of an answer, so the cut is not proven. Once it is,
//     the walk has proved the cut, and the answer is the command's: a later
//     fault in it is that answer's own framing, and the exchange is left out
//     alone, as any such, and the recording goes on from the next command,
//     re-aligned as this one was (a command whose answer the recorder cannot
//     frame, found before it reads a byte of it, is too); and
//   - (confirm) the server's next bytes after it were captured after the
//     client's next command that the server answers, sent itself after the
//     answer's last byte (not pipelined). The rest of an answer the re-align
//     cut into comes before the client's next command, which waits for the
//     answer it is reading. The end of a stream confirms nothing: a capture
//     hole ends one as the connection's end does.
//
// Then its mock is emitted, and the mocks of the commands without a response
// sent after it (queued), in the order they were sent. Otherwise it is left
// out, counted, and the recording stops: what the server sent cannot be told
// apart from what it answered.
type takenUp struct {
	reqTs, resTs time.Time
	// first is the sequence id its answer starts at.
	first byte
	// read: its answer has been read whole.
	read bool
	// reanchoring: this exchange was entered at a chunk boundary where
	// packetWalk was mid-packet after a capture hook miss, to prove the
	// re-anchor by full-protocol framing + capture-order confirmation +
	// shadowWalk divergence. It never emits a mock (left out via leaveOut),
	// and any framing fault in it stops the connection closed.
	reanchoring bool
	// checkShadow: confirmation also requires shadowWalk (the un-reanchored
	// walk saved before re-anchoring) to still be mid-packet, providing
	// 2-exchange defense-in-depth against 1- and 2-exchange corrupted-header
	// split tails ending at this cut.
	checkShadow bool
	// emit records its mock (or leaves it out when reanchoring); nil when
	// it records none (already left out, or a PREPARE held for its framing).
	emit   func()
	queued []func()
}

// queue holds the mock emit records behind the exchange taken up, as
// heldPrepare.queue does.
func (t *takenUp) queue(sess *supervisor.Session, emit func()) {
	t.queued = append(t.queued, emit)
	clearPending(sess)
}

// holdPrepare puts h, the PREPARE taken up and held for its framing
// (heldPrepare), under the exchange's hold before it is settled: what settles
// it is read before the exchange is confirmed (confirm), so the mock it
// records then is the exchange's (emit), emitted only once the exchange is
// confirmed, and the mocks queued behind it stay behind it.
func (t *takenUp) holdPrepare(h *heldPrepare) {
	record := h.record
	h.record = func(resTs time.Time) {
		t.emit, t.resTs = func() { record(resTs) }, resTs
	}
	t.queued = append(h.queued, t.queued...)
	h.queued = nil
}

// release emits the exchange's mock, if it has one, and those queued behind it.
func (t *takenUp) release() {
	if t.emit != nil {
		t.emit()
	}
	t.flush()
}

func (t *takenUp) flush() {
	for _, emit := range t.queued {
		emit()
	}
	t.queued = nil
}

// errReadPastCommand is wrapped by answerStartsAfter when bytes already read
// from the server stream were not all captured before the command taken up.
var errReadPastCommand = errors.New("the server's bytes read before the answer to the command taken up after a response left out were not all captured before that command")

// initialHookLoss returns the connection's starting capture-hook loss
// baseline. When the caller attached a pre-captured baseline via
// supervisor.WithHookLossBaseline (lock-free, in capture order before the
// parser goroutine started), it returns that value without invoking the
// on-demand counter (zero BPF syscalls on healthy connection start);
// otherwise it falls back to reading currentHookLoss once at command-phase
// entry.
func initialHookLoss(ctx context.Context, sess *supervisor.Session) uint64 {
	if v, ok := supervisor.HookLossBaseline(ctx); ok {
		return v
	}
	if sess != nil {
		if v, ok := supervisor.HookLossBaseline(sess.Ctx); ok {
			return v
		}
	}
	return currentHookLoss(ctx, sess)
}

// currentHookLoss reads the capture-hook loss counter from ctx (or sess.Ctx),
// returning 0 when no hook-loss counter is attached.
func currentHookLoss(ctx context.Context, sess *supervisor.Session) uint64 {
	if fn := supervisor.HookLossCountFn(ctx); fn != nil {
		return fn()
	}
	if sess != nil {
		if fn := supervisor.HookLossCountFn(sess.Ctx); fn != nil {
			return fn()
		}
	}
	return 0
}

// clearSkippedCommandState resets decode state invalidated by a command left
// out during hook-loss resync:
//   - LastOp is reset to wire.RESET and the active database is marked unknown
//     (fail-closed if the skipped command was COM_INIT_DB or USE);
//   - COM_STMT_EXECUTE consumes any buffered COM_STMT_SEND_LONG_DATA parameters
//     and may rebind parameter types (new_params_bind_flag=1), so both
//     LongDataParams[stmtID] and StmtParamTypes[stmtID] are dropped (fail
//     closed so a later flag=0 execute is left out rather than decoded with
//     stale types);
//   - COM_STMT_RESET discards buffered long data for stmtID;
//   - COM_RESET_CONNECTION and COM_CHANGE_USER reset all session prepared
//     statements and parameter state.
func clearSkippedCommandState(decodeCtx *wire.DecodeContext, clientKey net.Conn, cmdBuf []byte) {
	if decodeCtx.LastOp != nil && clientKey != nil {
		decodeCtx.LastOp.Store(clientKey, wire.RESET)
	}
	decodeCtx.MarkDatabaseUnknown()
	// The hook that missed bytes may have missed a PREPARE, or an answer with
	// new column definitions.
	defer func() {
		decodeCtx.ForgetLastStatement()
		decodeCtx.ForgetAllColumns()
	}()
	if len(cmdBuf) <= 4 {
		return
	}
	switch cmdBuf[4] {
	case mysql.COM_STMT_EXECUTE:
		if len(cmdBuf) >= 9 {
			stmtID := statementOf(decodeCtx, cmdBuf)
			delete(decodeCtx.LongDataParams, stmtID)
			delete(decodeCtx.StmtParamTypes, stmtID)
		}
	case mysql.COM_STMT_RESET:
		if len(cmdBuf) >= 9 {
			delete(decodeCtx.LongDataParams, statementOf(decodeCtx, cmdBuf))
		}
	case mysql.COM_RESET_CONNECTION, mysql.COM_CHANGE_USER:
		clear(decodeCtx.PreparedStatements)
		clear(decodeCtx.StmtIDToQuery)
		clear(decodeCtx.LongDataParams)
		clear(decodeCtx.StmtParamTypes)
	}
}

// answerStartsAfter makes the cut of a re-align (realignAnswer) for the answer
// to the command taken up, which began in the client's chunk numbered cmdFirst
// and ended in cmdLast, and checks where it leaves the server's stream: every
// server byte read so far was captured before the command, and the next one
// starts a chunk captured after it (takenUp). The cut is the floor's, by
// capture number: the command's floor (Session.NextRequest) drops what is
// left of the server's stream that was captured before the command (the rest
// of the response left out) as the next chunk is waited for, as reading the
// answer would wait for it. Capture times play no part: a clock too coarse to
// tell the command from the answers around it cuts as a fine one does. A fault
// there is lost framing; the end of the stream is returned as it is.
func answerStartsAfter(sess *supervisor.Session, cmdFirst, cmdLast uint32) error {
	if last := sess.DestStream.LastReadConnSeq(); last != 0 && !(fakeconn.Chunk{ConnSeq: last}).CapturedBefore(cmdFirst) {
		return fmt.Errorf("%w: %w", ErrFramingLost, errReadPastCommand)
	}
	next, err := sess.DestStream.Peek()
	if err != nil {
		if streamEnded(err) {
			return err
		}
		return framingLost("the answer to the command taken up after a response left out cannot be found: %v", err)
	}
	if !sess.DestStream.AtChunkBoundary() || !(fakeconn.Chunk{ConnSeq: cmdLast}).CapturedBefore(next.ConnSeq) {
		return framingLost("the server's next bytes after the response left out were not captured after the command taken up, so they cannot be told to be its answer")
	}
	return nil
}

// confirm decides whether the exchange taken up (takenUp) was recorded with its
// own answer, once its answer is read, at the client's next command the server
// answers, which began in the chunk numbered cmdFirst. pipelined: a command
// sent since was captured before the answer's last byte. next is the chunk
// the server's next bytes after that answer start in, or err why there is
// none (Peek's). It returns why it is not, empty when it is; it reads nothing.
//
// Only the server's next bytes, captured after that command, confirm it. The
// end of the server's stream does not: a connection that ends with nothing
// more from the server ends it, but so do a capture hole (a capture that lost
// bytes of the stream ends it there, with the io.EOF the connection's end
// reads) and the recording's stop, and the rest of an answer the re-align cut
// into may be what was lost. So an exchange still held when the client's or
// the server's stream ends is left out. A PREPARE taken up and held for its
// framing has its EOF, when its client frames with EOFs, read before the
// server's next bytes are judged (holdPrepare): it is its own answer's last
// packet.
func (t *takenUp) confirm(cmdFirst uint32, pipelined bool, next fakeconn.Chunk, err error) string {
	if pipelined {
		return "the client sent its next command before the answer taken up ended"
	}
	switch {
	case err == nil && !(fakeconn.Chunk{ConnSeq: cmdFirst}).CapturedBefore(next.ConnSeq):
		return "the server's next bytes after it were captured before the client's next command"
	case err == nil:
		return ""
	case !streamEnded(err):
		return fmt.Sprintf("the server's stream after it cannot be read (%v)", err)
	}
	return fmt.Sprintf("the server's stream ended before its next bytes after it (%v), as a capture hole or the recording's stop ends it too", err)
}

// answered reports whether the server answers a command (the command's first
// byte): all but COM_QUIT, COM_STMT_CLOSE and COM_STMT_SEND_LONG_DATA
// (wire.IsNoResponseCommand).
func answered(command byte) bool {
	return command != mysql.COM_QUIT && command != mysql.COM_STMT_CLOSE && command != mysql.COM_STMT_SEND_LONG_DATA
}

// answers reports whether the server answers the command packet cmd (its
// header included): one answered names, or an empty one, which the server
// takes for COM_SLEEP and answers with an ERR (MySQL and MariaDB alike).
func answers(cmd []byte) bool {
	return len(cmd) <= 4 || answered(cmd[4])
}

// answeredIfMalformed reports whether the server answers a command without an
// answer (answered) when its packet does not parse: MySQL 5.7 and later answer
// a COM_STMT_CLOSE or COM_STMT_SEND_LONG_DATA that does not with an ERR, a
// malformed packet (isMalformedPacketErr); MariaDB and MySQL 5.6 send
// nothing. COM_QUIT is answered by none.
func answeredIfMalformed(command byte) bool {
	return command == mysql.COM_STMT_CLOSE || command == mysql.COM_STMT_SEND_LONG_DATA
}

// errMalformedPacket is MySQL's ER_MALFORMED_PACKET.
const errMalformedPacket = 1835

// isMalformedPacketErr reports whether the packet buf (its header included)
// is the ERR a server answers a command with that it could not parse: an ERR
// with errMalformedPacket.
func isMalformedPacketErr(buf []byte) bool {
	return len(buf) >= 7 && buf[4] == 0xff && binary.LittleEndian.Uint16(buf[5:7]) == errMalformedPacket
}

// takeMalformedAnswers reads, at the client's next command the server answers
// (what: that command; it began in the chunk numbered cmdFirst, and its answer
// starts at sequence id respFirst), the ERRs the server sent to the commands
// without an answer before it that did not decode (pending: the chunks they
// began in, in the order sent; answeredIfMalformed). A server answers each of
// those with an ERR 1835 or none of them, so its next packet is the first
// one's ERR or the command's own answer. The capture's order is judged before
// a packet is read. A packet that starts in a chunk captured before the
// client's command at cmdFirst was sent before that command, so it is no
// answer to it (Session.NextRequest's rule): it is read whole, and an ERR 1835
// is the answer to the first of them still unanswered where it was captured
// after that command, and answers nothing sent since. The packet after it
// tells for the next. Any other packet there answers no command sent after it
// (an ERR a server sends unasked, at shutdown or wait_timeout): the server
// answered none of those left, and the packet is dropped. Then the floor is set
// at cmdFirst (Session.FloorAt), which drops what else the server sent before
// that command. While one is still unanswered, the server's next packet,
// captured after that command, is read as the first packet of an answer is
// (firstResponsePacket) and handed on as the response's (carry), as
// heldPrepare.settle hands one on. took is how many were answered.
//
// An ERR 1835 captured after the client's command at cmdFirst cannot be told
// apart from that command's own answer, which may be one too, and one
// captured before the command it would answer is no answer to it: why says
// so, and the recording stops there (fail closed), with no command paired with
// another's answer. at is the chunk the packet in carry, if any, began in;
// err is a fault of the stream's bytes, or its end, as read.
func takeMalformedAnswers(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, pending []uint32, cmdFirst uint32, respFirst byte, what string, at fakeconn.Chunk, carry *[]byte) (took int, why string, err error) {
	const notBetween = "the server sent an ERR 1835 (a malformed packet) that was not captured between a command without an answer that does not decode and the client's next command the server answers, so it cannot be told to answer the one or the other"
	for ; took < len(pending); took++ {
		if *carry == nil {
			if at, err = sess.DestStream.Peek(); err != nil {
				return took, "", err
			}
		}
		if !at.CapturedBefore(cmdFirst) {
			break
		}
		buf := *carry
		*carry = nil
		if buf == nil {
			if buf, err = readPacketChecked(logger, sess.DestStream, nil); err != nil {
				return took, "", err
			}
		}
		if !isMalformedPacketErr(buf) {
			logger.Debug("V2: dropped a server packet captured before the client's next command, after a command without an answer that does not decode: it answers no command sent after it",
				zap.String("connID", sess.ClientConnID), zap.Uint32("firstConnSeq", at.ConnSeq), zap.Int("bytes", len(buf)))
			break
		}
		if at.CapturedBefore(pending[took]) {
			return took, notBetween, nil
		}
	}
	sess.FloorAt(cmdFirst)
	if took == len(pending) {
		return took, "", nil
	}
	seq := responseSeq(what, respFirst)
	buf, err := firstResponsePacket(ctx, logger, sess, &seq, carry)
	if err != nil {
		return took, "", err
	}
	if isMalformedPacketErr(buf) {
		return took, notBetween, nil
	}
	*carry = buf
	return took, "", nil
}

// comSleep is COM_SLEEP, the command the server takes an empty command packet
// for (answers).
const comSleep = 0x00

// commandByte is the command packet cmd's command: its first payload byte, or
// COM_SLEEP for an empty one, as the server takes it (answers).
func commandByte(cmd []byte) byte {
	if len(cmd) <= 4 {
		return comSleep
	}
	return cmd[4]
}

// nextCommandAfterFault reads the client's next command after a response left
// out (realign), and returns it as the command loop reads one: its packet, the
// sequence id its answer starts at, and whether it continued over several
// packets. It passes over the client packets still part of the exchange left
// out: a command starts a new sequence, at 0, and what a client sends inside
// an exchange (a LOCAL INFILE upload, an auth switch response) is numbered on
// from it. An upload of more than 254 packets numbers on past 255 to 0: a
// packet at 0 right after one at 255 that carried data is more of it. (The
// upload ends with an empty packet; a command after that starts at 0 again.)
// Each packet passed over is input consumed: its bytes armed the supervisor's
// pending work, which a connection that then sits idle must not leave armed
// (clearPending). Each is told to walk (packetWalk.passed): the server's next
// packet in the exchange is numbered on from the client's.
//
// Every packet is read from where Session.NextRequest finds it, as the command
// loop reads every command: the chunk it starts in is numbered
// (fakeconn.ErrUnnumbered otherwise), and the server stream's floor is set at
// it. Only the client is read here, so a floor set at a packet passed over is
// replaced at the next packet before the server's stream is read again, and
// the one in force is the returned command's.
//
// A client that waits for each answer before its next command sends that
// command on its own, so it starts a chunk of the capture
// (fakeconn.FakeConn.AtChunkBoundary: no chunk read in part; the chunk
// NextRequest found and has not taken is whole). One that does not (in the
// middle of a chunk) is not where the client's stream can be taken up again:
// lost framing.
func nextCommandAfterFault(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, walk *packetWalk) (cmdBuf []byte, respFirst byte, joined bool, first fakeconn.Chunk, err error) {
	// prevSeq and prevData: the last packet passed over ended at sequence id
	// prevSeq, and carried data (one has been passed over: passed).
	var prevSeq byte
	prevData, passed := false, false
	for {
		if first, err = sess.NextRequest(models.MySQL, false); err != nil {
			return nil, 0, false, first, err
		}
		atChunk := sess.ClientStream.AtChunkBoundary()
		var cs commandSeq
		inExchange := false
		var lastSeq byte
		buf, err := readPacketChecked(logger, sess.ClientStream, func(header []byte) error {
			if !cs.started && !inExchange && (header[3] != 0 || passed && prevSeq == 255 && prevData) {
				inExchange = true
			}
			lastSeq = header[3]
			if inExchange {
				return nil
			}
			return cs.take(header)
		})
		if err != nil {
			return nil, 0, false, first, err
		}
		if inExchange {
			prevSeq, prevData, passed = lastSeq, len(buf) > 4, true
			walk.passed(lastSeq)
			clearPending(sess)
			continue
		}
		if !atChunk {
			return nil, 0, false, first, framingLost("the command after a response left out does not start a chunk of the capture: the client did not send it on its own")
		}
		return buf, cs.next, cs.joined, first, nil
	}
}

// packetSeq checks the sequence id of every packet of one exchange.
//
// A command is packet 0 of a new sequence, and every packet of its response
// is numbered on from it (1, 2, ... wrapping at 256). Clients reject a packet
// out of sequence ("packets out of order"), so a server never sends one; a
// recorder that reads one has not read the packet the server sent. Checking
// it costs a byte compare per packet and catches a misframed header with
// probability 255/256: a header read out of row data, of a column definition
// or of the next response.
type packetSeq struct {
	next byte
	// what names the exchange in the error.
	what string
	// oversized is set once a packet of the response continued over several
	// (a payload of 16 MiB or more): see oversizedNotRecorded.
	oversized bool
	// straddleFirst and straddleLast hold the capture-sequence span
	// [first, last] of the most recent single response packet read whose bytes
	// crossed from an earlier chunk into a later chunk (first < last).
	straddleFirst uint32
	straddleLast  uint32
}

func (s *packetSeq) recordStraddle(first, last uint32) {
	if first != 0 && last != 0 && (fakeconn.Chunk{ConnSeq: first}).CapturedBefore(last) {
		s.straddleFirst, s.straddleLast = first, last
	}
}

// responseSeq is the sequence of the response to a command whose last packet
// had sequence id first-1: 1 after a command of one packet, more after a
// command of 16 MiB or more, which continues over several.
func responseSeq(command string, first byte) packetSeq {
	return packetSeq{next: first, what: command}
}

// take checks buf's sequence id (buf is a whole packet, header included) and
// advances the sequence.
func (s *packetSeq) take(buf []byte, part string) error {
	if len(buf) < 4 {
		return framingLost("the %s of the %s response is %d bytes, shorter than a packet header", part, s.what, len(buf))
	}
	if got := buf[3]; got != s.next {
		// The header's bytes say what the reader was on: a row's bytes, the
		// payload of an OK, a header read one byte early.
		return framingLost("the %s of the %s response has sequence id %d where %d comes next (header % x)", part, s.what, got, s.next, buf[:4])
	}
	s.next++
	if continues(buf) {
		s.oversized = true
	}
	return nil
}

// continues reports whether a packet's header (buf[:4]) says its payload
// continues in the next packet: a payload of MaxPacketPayload bytes does.
func continues(buf []byte) bool {
	return mysqlUtils.GetPayloadLength(buf[:3]) == mysqlUtils.MaxPacketPayload
}

// oversizedNotRecorded is why an exchange with a packet of 16 MiB or more is
// left out (errNotRecorded) once it is framed. The recorder joins such a
// packet, so the connection's framing goes on past it, but the replayer can
// serve neither: it reads a command one packet at a time, and its encoders
// write a row's length in the 3 bytes of one header. A mock with one would
// fail its test case on replay.
func oversizedNotRecorded(command, what string) error {
	return notRecorded("the %s exchange has a %s of 16 MiB or more, which the replayer cannot serve", command, what)
}

// framingWarnEvery is how often each of these warnings may be logged.
const framingWarnEvery = 10 * time.Second

// framingWarns lets each of the recorder's warnings of an exchange left out
// (warnLimited) through once per framingWarnEvery, keyed by its message, so
// one held back is counted under its own message, never under another
// cause's. None of them may be silent: each one held back is logged at DEBUG,
// and the next one let through says how many it stands for. A node recording
// hundreds of exchanges through one fault must not log hundreds of WARN lines.
// A connection whose recording stops is not limited (warnFramingLost). The
// exchanges the recorder leaves out are counted and reported as every mock
// left out is, apart from these (leaveOut, leaveOutInFlight).
var framingWarns = supervisor.NewWarnLimiters(framingWarnEvery)

// connectionsStopped counts the connections whose recording the recorder
// stopped while the recording ran (warnFramingLost), in this process.
var connectionsStopped atomic.Uint64

// warnFramingLost logs that a connection's recording stopped at err, at WARN,
// once for each connection, with how many connections' recordings the
// recorder has stopped so far: what the connection carries from here is not
// recorded, and an operator has to be able to find out why, and on how many
// connections. A limit per message held all but one of them back: a recording
// whose pooled connections stopped one after another, dozens of them, said so
// once every framingWarnEvery, and read as one connection lost. The errors
// that stop a connection wrap supervisor.ErrReported, so the dispatcher does
// not warn of each again.
//
// It is called where the recorder decides that the connection's recording
// stops, and only there, once (the recorder returns on it), so it stamps the
// stop (Session.StoppedAt) first, before it logs: the span of what the
// connection carries from here opens there (Session.OnStop), and the exchange
// the recording stops in is spanned up to it (leaveOutInFlight). A response
// that cannot be framed does not decide it: its exchange is left out alone
// when the recording can go on from the next command (handleCommandsV2's
// fail, reportFault), and a stop stamped for it would leave out every test
// case the connection carries after it.
//
// The WARN takes the place of the dispatcher's "parser retired" one (the
// error wraps supervisor.ErrReported), so it follows the same rule
// (Session.RecordingStopping), read after the stamp, as the dispatcher reads
// it: as the recording itself stops, the connection is torn down with it, no
// span opens, and nothing it would carry is left out, so the loss is logged
// at DEBUG, and is not counted. The recorder runs behind the traffic, so it
// can find the loss after the recording stopped, in bytes the connection
// carried before. The exchange it was in is reported all the same
// (leaveOutInFlight): its bytes were captured, and it is not recorded.
func warnFramingLost(logger *zap.Logger, sess *supervisor.Session, msg string, err error) {
	sess.StoppedAt()
	if logger != nil && sess.RecordingStopping() {
		logger.Debug(msg, append(warnFields(sess, err), zap.Bool("recordingStopping", true))...)
		return
	}
	stopped := connectionsStopped.Add(1)
	if logger == nil {
		return
	}
	logger.Warn(msg, append(warnFields(sess, err),
		zap.Uint64("connectionsStopped", stopped),
		zap.String("next_step", "user traffic is unaffected: the relay keeps forwarding raw bytes. This connection's later queries are not recorded rather than paired with the wrong responses, and every test case recorded while it carries traffic is left out of the recording rather than saved without its mocks. connectionsStopped counts the connections whose recording stopped so far. If this repeats, set KEPLOY_DISABLE_PARSING=1 to disable record parsing entirely (raw passthrough)"))...)
}

// warnLimited logs msg at WARN through its limiter, with err, the connection,
// how many of the same warning were held back since the last one logged, and
// what follows from it. One held back is logged at DEBUG.
func warnLimited(logger *zap.Logger, sess *supervisor.Session, msg string, err error, nextStep string) {
	if logger == nil {
		return
	}
	fields := warnFields(sess, err)
	ok, held := framingWarns.Allow(msg)
	if !ok {
		logger.Debug(msg, fields...)
		return
	}
	if held > 0 {
		fields = append(fields, zap.Uint64("sameWarningsHeldBack", held))
	}
	fields = append(fields, zap.String("next_step", nextStep))
	logger.Warn(msg, fields...)
}

// warnFields are the fields each of the recorder's own warnings carries: err,
// and the connection it is on. Its destination (a CONNECT target's host:port,
// through an HTTP proxy) by its host's shape beside its tag in the
// connection's session, an address whole (models.HostLogName), in the field
// and in err.
func warnFields(sess *supervisor.Session, err error) []zap.Field {
	dest := ""
	if sess.Opts.DstCfg != nil {
		dest = sess.Opts.DstCfg.Addr
	}
	fields := []zap.Field{zap.Error(models.HostsInError(sess.Ctx, err, dest)), zap.String("connID", sess.ClientConnID)}
	if dest != "" {
		fields = append(fields, zap.String("dest", models.HostLogName(sess.Ctx, dest)))
	}
	return fields
}

// errNotRecorded is what collecting a response ends with when the recorder
// framed the whole response, so the connection's recording can go on, but
// cannot record the exchange as a mock that replays what the server answered.
// The caller leaves the exchange out (leaveOut).
var errNotRecorded = errors.New("mysql: the exchange is framed but cannot be recorded")

func notRecorded(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errNotRecorded, fmt.Sprintf(format, args...))
}

// leaveOut leaves the exchange [reqTs, resTs] out, for err: one the recorder
// framed and cannot record. It reports it as every parser reports a mock it
// leaves out (Session.ReportLeftOut): its span, so the test cases recorded
// over it that are not saved yet are left out of the recording; a count, for
// the recording's summary (mocks_left_out); the pending work
// cleared; and a WARN, rate-limited, with why (each one held back at DEBUG).
// The recorder gets to the exchange behind the traffic, so a test case saved
// before then lacks the mock and fails replay; the WARN says so. The logger is
// the session's (Session.Logger).
func leaveOut(sess *supervisor.Session, reqTs, resTs time.Time, err error) {
	m := &models.Mock{Kind: models.MySQL}
	m.Spec.ReqTimestampMock, m.Spec.ResTimestampMock = reqTs, resTs
	sess.ReportLeftOut(m, leftOutReason(err))
}

// leftOutReason is the reason leaveOut and leaveOutInFlight report an exchange
// left out for err: one cause for every MySQL exchange left out (the text
// before the first colon, which keys the WARN's limit), then err's text.
// errNotRecorded's own text is left off: the cause says it already.
func leftOutReason(err error) string {
	const cause = "mysql exchange not recorded"
	if err == nil {
		return cause
	}
	return cause + ": " + strings.TrimPrefix(err.Error(), errNotRecorded.Error()+": ")
}

// clearPending tells the supervisor the input read so far is consumed, as an
// emitted mock does (Session.EmitMock): its client bytes armed pending work,
// and work left pending through the next idle spell is taken for a hung
// parser, which retires a connection whose recording was going on.
func clearPending(sess *supervisor.Session) {
	if sess.OnPendingCleared != nil {
		sess.OnPendingCleared()
	}
}

// leaveOutInFlight reports the exchange a recording stops in, whose command
// reached the recorder at reqTs, for err, and returns err. It is reported as
// every parser reports the exchange it stops on (Session.ReportStoppedOn):
// counted in the recording's summary (mocks_left_out), said at WARN,
// rate-limited, and spanned from its command to the stop, under the relay's
// mark when one is set. What the connection carries from the stop on is left
// out apart from it, from the stop's instant (Session.StoppedAt), which opens
// that span there and then. It is stamped where the stop is decided: by
// warnFramingLost for lost framing, by this call otherwise, unless a capture
// hole came first. The exchange it stopped in began before that, and its test
// case, saved without the mock, would replay without it. The stop itself is
// logged where it is decided (warnFramingLost) for lost framing, and by the
// dispatcher otherwise.
//
// A stream that ended (EOF, closed) or a recording that ended (ctx) stops in
// no exchange of its own. io.ErrUnexpectedEOF is not a stream end here: the
// stream readers end with io.EOF, and io.ErrUnexpectedEOF is a decoder's
// "input cut short", which stops the recording inside its exchange.
func leaveOutInFlight(sess *supervisor.Session, reqTs time.Time, err error) error {
	if err == nil || streamEnded(err) {
		return err
	}
	sess.ReportStoppedOn(models.MySQL, reqTs, leftOutReason(err))
	return err
}

// streamEnded reports whether err is the end of a stream or of the recording,
// not a fault of the connection's bytes.
func streamEnded(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// firstResponsePacket is the first packet of a response: the one read to
// settle a held PREPARE (carry, see heldPrepare.settle), checked against the
// response's sequence, or the next one off the stream. The server's own ERR (see
// mayBeServersOwnErr) ends the recording as the end of the stream does
// (errServerDropped): it answers no command, and the server closes after it.
func firstResponsePacket(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, seq *packetSeq, carry *[]byte) ([]byte, error) {
	if buf := *carry; buf != nil {
		*carry = nil
		if err := seq.take(buf, "first packet"); err != nil {
			return nil, found("V2: mysql response packet out of sequence", err)
		}
		return buf, nil
	}
	var pktStart uint32
	if p, perr := sess.DestStream.Peek(); perr == nil {
		pktStart = p.ConnSeq
	}
	ownErr := false
	buf, err := readPacketChecked(logger, sess.DestStream, func(header []byte) error {
		if seq.next != 0 && mayBeServersOwnErr(header) {
			ownErr = true
			return nil
		}
		return seq.take(header, "first packet")
	})
	seq.recordStraddle(pktStart, sess.DestStream.LastReadConnSeq())
	if err != nil {
		if errors.Is(err, ErrFramingLost) {
			err = found("V2: mysql response packet out of sequence", err)
		}
		return nil, err
	}
	if ownErr {
		if !isServersOwnErr(buf) {
			return nil, framingLostAt(logger, sess, "the first packet of the %s response has sequence id 0 and is not an ERR", seq.what)
		}
		logger.Debug("V2: the server dropped the connection with an error of its own; its recording ends here",
			zap.String("connID", sess.ClientConnID), zap.Uint16("code", errCode(buf)), zap.ByteString("sql_state", buf[4+4:4+errSQLStateEnd]))
		return nil, errServerDropped
	}
	return buf, nil
}

// errServerDropped is the end of a connection the server dropped with an ERR
// of its own (isServersOwnErr). It wraps io.EOF: it ends the recording as the
// end of the stream does, with no exchange in flight (the command it reached
// is answered by nothing), and no framing lost.
var errServerDropped = fmt.Errorf("mysql: the server dropped the connection with an error of its own: %w", io.EOF)

// mayBeServersOwnErr reports whether a packet header can be the server's own
// ERR: one a server sends unasked as it drops a connection (MySQL 8's 4031
// at wait_timeout, an ERR at shutdown), at sequence id 0, since it answers no
// command. It is no larger than an ERR. Any response's packet has another
// sequence id: an answer starts at 1 (or later, after a command of 16 MiB or
// more).
func mayBeServersOwnErr(header []byte) bool {
	return header[3] == 0 && mysqlUtils.GetPayloadLength(header[:3]) <= maxErrPayload
}

// isServersOwnErr reports whether a whole packet is the server's own ERR: at
// sequence id 0, in the shape every ERR of the 4.1 protocol has (0xFF, a
// 2-byte code, '#' and a SQL state of five digits or capital letters, then the
// message). The sequence id and the 0xFF are a byte each, and row bytes a hole
// put the reader on can carry both; the shape they cannot carry by chance.
func isServersOwnErr(buf []byte) bool {
	if len(buf) < 4+errSQLStateEnd || buf[3] != 0 || buf[4] != mysql.ERR || buf[4+3] != '#' {
		return false
	}
	for _, c := range buf[4+4 : 4+errSQLStateEnd] {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// errSQLStateEnd is where an ERR payload's SQL state ends: after 0xFF (1), the
// code (2), '#' (1) and the state itself (5).
const errSQLStateEnd = 9

// errCode is the error code of the ERR packet buf (isServersOwnErr). A log
// line names an ERR by its code and SQL state, never by its message: the
// server's message quotes what it refused (a duplicate key's value, the
// statement near a syntax error, a user's name).
func errCode(buf []byte) uint16 {
	return uint16(buf[5]) | uint16(buf[6])<<8
}

// rowIsAnError reports whether a packet where a row may come is an ERR. No row
// starts with 0xFF (a text row's first column is a length-encoded string, which
// 0xFF does not start; a binary row starts with 0x00), so an error ends the
// response there: a query killed, or out of time, partway through its rows.
func rowIsAnError(buf []byte) bool {
	return len(buf) > 4 && buf[4] == mysql.ERR
}

// serverMoreResultsExists is SERVER_MORE_RESULTS_EXISTS in a packet's status
// flags: another result of the same command follows (a CALL, a multi-statement
// query).
const serverMoreResultsExists = 0x0008

// serverStatusCursorExists is SERVER_STATUS_CURSOR_EXISTS in a packet's status
// flags: the rows of the result are held in a cursor on the server, for the
// client to ask for with COM_STMT_FETCH.
const serverStatusCursorExists = 0x0040

// opensCursor reports whether the EOF after a COM_STMT_EXECUTE's column
// definitions says the server opened a cursor (the execute asked for one,
// CURSOR_TYPE_READ_ONLY): the response ends there, with no rows. Under
// CLIENT_DEPRECATE_EOF the same status comes in the OK that replaces the
// EOF, which ends the response as a result of no rows does.
func opensCursor(eof []byte) bool {
	return mysqlUtils.IsEOFPacket(eof) && len(eof) >= 4+5 &&
		binary.LittleEndian.Uint16(eof[7:9])&serverStatusCursorExists != 0
}

// comStmtFetch is COM_STMT_FETCH, which asks a cursor for rows. The decoder
// has none for it.
const comStmtFetch = 0x1c

// comStmtBulkExecute is MariaDB's COM_STMT_BULK_EXECUTE: one statement executed
// for many rows of parameters. The decoder has none for it. It is answered as a
// COM_STMT_EXECUTE is.
const comStmtBulkExecute = 0xfa

// frameFetchReply reads the reply to a COM_STMT_FETCH to its end, checking
// each packet's sequence id: binary rows of the cursor, each starting 0x00,
// then the EOF that ends them (the OK that replaces it, under
// CLIENT_DEPRECATE_EOF), or an ERR in place of a row. No binary row starts
// with 0xFE or 0xFF, so the reply frames itself.
//
// On a framing that is only assumed (a connection joined mid-stream), the
// packet that ends the rows settles it: a 5-byte EOF means the client never
// negotiated CLIENT_DEPRECATE_EOF, and the OK that replaces it means it did.
func frameFetchReply(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, seq *packetSeq, carry *[]byte) error {
	buf, err := firstResponsePacket(ctx, logger, sess, seq, carry)
	for {
		if err != nil {
			return err
		}
		if len(buf) < 5 {
			return framingLostAt(logger, sess, "an empty packet in the %s response", seq.what)
		}
		switch {
		case buf[4] == mysql.ERR:
			return nil
		case buf[4] == 0x00: // a row
		case fetchEnd(decodeCtx, buf):
			return nil
		default:
			return framingLostAt(logger, sess, "a %#x packet in the %s response, neither a row, its end nor an ERR", buf[4], seq.what)
		}
		buf, err = readResponsePacket(ctx, logger, sess, seq, "row")
	}
}

// fetchEnd reports whether buf ends a COM_STMT_FETCH's rows on this
// connection's framing, and settles an assumed framing on it.
func fetchEnd(decodeCtx *wire.DecodeContext, buf []byte) bool {
	eof, okEOF := mysqlUtils.IsEOFPacket(buf), mysqlUtils.IsOKReplacingEOF(buf)
	if decodeCtx.FramingAssumed && (eof || okEOF) {
		decodeCtx.FramingAssumed = false
		if eof {
			decodeCtx.ClientCaps &^= wire.CLIENT_DEPRECATE_EOF
			decodeCtx.ClientCapabilities &^= wire.CLIENT_DEPRECATE_EOF
		}
		return true
	}
	if decodeCtx.DeprecateEOF() {
		return okEOF
	}
	return eof
}

// terminatorMoreResults reports whether a result set's terminator says another
// result follows. A legacy EOF (0xFE, warnings, status) and the OK that
// replaces it under CLIENT_DEPRECATE_EOF (0xFE, 0x00 affected rows, 0x00 last
// insert id, status) both carry the status flags at payload bytes 3-4.
func terminatorMoreResults(buf []byte) bool {
	if len(buf) < 4+5 {
		return false
	}
	return binary.LittleEndian.Uint16(buf[7:9])&serverMoreResultsExists != 0
}

// okMoreResults reports whether an OK packet (header included) says another
// result follows. One too short to carry status flags (a client that did not
// negotiate CLIENT_PROTOCOL_41 or CLIENT_TRANSACTIONS) says nothing follows.
func okMoreResults(buf []byte) bool {
	if len(buf) < 5 {
		return false
	}
	p := buf[5:]
	for i := 0; i < 2; i++ { // affected rows, last insert id
		_, _, n := mysqlUtils.ReadLengthEncodedInteger(p)
		if n == 0 || n > len(p) {
			return false
		}
		p = p[n:]
	}
	return len(p) >= 2 && binary.LittleEndian.Uint16(p)&serverMoreResultsExists != 0
}

// singlePacketReply holds the commands this recorder has no decoder for whose
// reply is one packet, and what that packet may start with: the recorder can
// frame the reply and go on, leaving the exchange out. Any other undecoded
// command's reply cannot be framed, and ends the recording.
var singlePacketReply = map[byte]func(first byte) bool{
	0x05: okOrErr,  // COM_CREATE_DB
	0x06: okOrErr,  // COM_DROP_DB
	0x07: okOrErr,  // COM_REFRESH
	0x09: anyFirst, // COM_STATISTICS, a string (pkg/models/mysql numbers it 0x08)
	0x0c: okOrErr,  // COM_PROCESS_KILL
	0x1b: eofOrErr, // COM_SET_OPTION
}

func okOrErr(first byte) bool  { return first == mysql.OK || first == mysql.ERR }
func eofOrErr(first byte) bool { return first == mysql.EOF || first == mysql.ERR }
func anyFirst(byte) bool       { return true }

// packetChain checks the headers of one client packet: a payload of 16 MiB or
// more continues over packets numbered on from its first. next is then the
// sequence id after its last packet, the one a response to it starts at, and
// joined says it continued.
type packetChain struct {
	next    byte
	started bool
	joined  bool
}

func (c *packetChain) take(header []byte) error {
	if c.started {
		if header[3] != c.next {
			return framingLost("a continuation of a client packet has sequence id %d where %d comes next", header[3], c.next)
		}
		c.joined = true
	}
	c.started, c.next = true, header[3]+1
	return nil
}

// commandSeq checks the headers of one command: its first packet starts a
// new sequence (commandHeader), and a command of 16 MiB or more continues
// over packets numbered on from it (packetChain).
type commandSeq struct {
	packetChain
}

func (c *commandSeq) take(header []byte) error {
	if !c.started {
		if err := commandHeader(header); err != nil {
			return err
		}
	}
	return c.packetChain.take(header)
}

// commandHeader checks that a client packet starts a command: a command is
// packet 0 of a new sequence. Any other sequence id is a header read from
// where no packet starts (client bytes the capture lost), or a client packet
// the command loop does not expect (a LOCAL INFILE upload, the auth exchange
// inside COM_CHANGE_USER).
func commandHeader(header []byte) error {
	if len(header) < 4 {
		return framingLost("a client packet of %d bytes, shorter than a packet header", len(header))
	}
	if header[3] != 0 {
		return framingLost("a client packet with sequence id %d where a command (sequence id 0) must start", header[3])
	}
	return nil
}

// later is the later of two times.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// maxErrPayload bounds the payload of an ERR packet: a code, a SQL state and
// a message of at most 512 bytes (MYSQL_ERRMSG_SIZE), with room to spare.
const maxErrPayload = 4096

// ownClientCaps is the capability flags of a connection joined mid-stream when
// the SSLRequest stored for it is provably its own (greetingOwn: pushed by its
// own raw leg). A client sends the same flags in its HandshakeResponse41. An
// SSLRequest borrowed from the cache (greetingCached) is another connection's,
// whose client may frame otherwise (a second driver in the same app): framed
// by it, a connection the recorder could settle would stop instead, so for it
// the framing is assumed and settled (DecodeContext.FramingAssumed).
func ownClientCaps(source preTLSGreetingSource, sslReq *mysql.PacketBundle) (caps, mariaDBCaps uint32, ok bool) {
	if source != greetingOwn || sslReq == nil {
		return 0, 0, false
	}
	req, ok := sslReq.Message.(*mysql.SSLRequestPacket)
	if !ok {
		return 0, 0, false
	}
	return req.CapabilityFlags, req.MariaDBCapabilities(), true
}

// leavesFramingOpen reports whether a PREPARE's response, read on a framing
// that is only assumed, leaves it open: with one run of definitions, the
// packet after the run is its EOF (the client never negotiated
// CLIENT_DEPRECATE_EOF) or the answer to the client's next command (it did).
// See heldPrepare.
func leavesFramingOpen(decodeCtx *wire.DecodeContext, sp *mysql.StmtPrepareOkPacket) bool {
	return decodeCtx.FramingAssumed && decodeCtx.DeprecateEOF() && (sp.NumParams > 0) != (sp.NumColumns > 0)
}

// maxEOFPayload is the payload of a legacy EOF packet: 0xFE, warnings, status.
const maxEOFPayload = 5

// answerNeverAnEOF holds the commands whose answer never starts with a packet
// shaped like an EOF (0xFE, a payload of 5 bytes or 1): it is an OK, an ERR, a
// result's column count (one that starts 0xFE is 9 bytes), a PREPARE's OK, or
// a LOCAL INFILE request (0xFB). An empty command packet, which the server
// takes for COM_SLEEP (commandByte), is answered with an ERR: MySQL's and
// MariaDB's unknown-command error. Any other command's answer may:
// COM_SET_OPTION and COM_DEBUG are answered with an EOF, a cursor's
// COM_STMT_FETCH with one once its rows ran out, COM_FIELD_LIST with one alone
// when no column matches, and COM_CHANGE_USER with an auth switch that, in its
// old form, is one 0xFE byte.
var answerNeverAnEOF = map[byte]bool{
	mysql.COM_QUERY:            true,
	mysql.COM_STMT_EXECUTE:     true,
	mysql.COM_STMT_PREPARE:     true,
	mysql.COM_PING:             true,
	mysql.COM_INIT_DB:          true,
	mysql.COM_STMT_RESET:       true,
	mysql.COM_RESET_CONNECTION: true,
	0x05:                       true, // COM_CREATE_DB: OK or ERR
	0x06:                       true, // COM_DROP_DB: OK or ERR
	0x07:                       true, // COM_REFRESH: OK or ERR
	0x0c:                       true, // COM_PROCESS_KILL: OK or ERR
	comSleep:                   true, // an empty command packet: ERR
}

// heldPrepare is a PREPARE read whole on a framing that is only assumed (a
// connection joined mid-stream), whose response has one run of definitions
// (leavesFramingOpen). Without CLIENT_DEPRECATE_EOF an EOF ends the run, and
// under it nothing does, so the server's next packet is the PREPARE's EOF or
// the answer to the client's next command. The two differ in sequence id: the
// EOF continues the PREPARE's sequence (eofSeq), and an answer starts its own.
//
// That packet comes only once the client sends a command with a response, so
// the recorder does not wait for it: a client that sends COM_STMT_CLOSE or
// COM_STMT_SEND_LONG_DATA next, or nothing for a while, would be left unread,
// its bytes pending work, and the connection retired as hung once it sat idle.
// It holds the PREPARE's mock instead and goes on reading the client. The
// first packet of the next response settles the framing (settle), or, when
// the client's stream ends first, what the server sent after the definitions
// does (end). The mocks of the commands without a response sent meanwhile are
// recorded behind the PREPARE's (queued), so mocks are emitted in the order
// their commands were sent. At the recording's stop the client's stream ends
// as it does at any other end, once the relay has handed on what it captured
// before the stop, so what the server sent after the definitions settles the
// PREPARE there too (end). A recorder that stops reading while a PREPARE is
// held leaves it out, reported as every exchange the recorder leaves out is
// (heldPrepare.leaveOut).
type heldPrepare struct {
	what string
	sp   *mysql.StmtPrepareOkPacket
	// eofSeq is the sequence id of the EOF after the definitions, if one came.
	eofSeq       byte
	reqTs, resTs time.Time
	// record emits the PREPARE's mock, its response ending at resTs.
	record func(resTs time.Time)
	// queued emits, in order, the mocks of the commands without a response
	// the client sent after the PREPARE.
	queued []func()
}

// queue holds the mock emit records behind the PREPARE's. The command's bytes
// are consumed, so they are no longer pending work.
func (h *heldPrepare) queue(sess *supervisor.Session, emit func()) {
	h.queued = append(h.queued, emit)
	clearPending(sess)
}

// release settles the framing, records the PREPARE with eof after its
// definitions when one came (the client framed with EOFs from then on), and
// then the mocks queued behind it.
func (h *heldPrepare) release(decodeCtx *wire.DecodeContext, eof []byte, at time.Time) {
	decodeCtx.FramingAssumed = false
	resTs := h.resTs
	if eof != nil {
		decodeCtx.ClientCaps &^= wire.CLIENT_DEPRECATE_EOF
		decodeCtx.ClientCapabilities &^= wire.CLIENT_DEPRECATE_EOF
		if h.sp.NumParams > 0 {
			h.sp.EOFAfterParamDefs = eof
		} else {
			h.sp.EOFAfterColumnDefs = eof
		}
		resTs = later(resTs, at)
	}
	h.record(resTs)
	h.flush()
}

// leaveOut leaves the PREPARE's exchange out, reported for why as every
// exchange the recorder leaves out is (leaveOut), lost framing included: its
// mock is left out all the same, and what follows from lost framing (the
// exchange after it left out alone, or the connection's stop) is reported
// apart from it, where it is decided (handleCommandsV2's fail). It then
// records the mocks queued behind it, which do not depend on its framing. The
// statement it prepared is forgotten (forgetPrepared).
func (h *heldPrepare) leaveOut(sess *supervisor.Session, decodeCtx *wire.DecodeContext, why error) {
	forgetPrepared(decodeCtx, h.sp)
	leaveOut(sess, h.reqTs, h.resTs, why)
	h.flush()
}

func (h *heldPrepare) flush() {
	for _, emit := range h.queued {
		emit()
	}
	h.queued = nil
}

// settle reads the first packet of the response to cmd, whose sequence starts
// at respFirst, and settles the framing with it:
//   - an EOF that continues the PREPARE's sequence is the PREPARE's: the
//     client framed with EOFs. It is recorded with the PREPARE, and the
//     response is read from the packet after it (nil, nil). When the EOF's
//     sequence id is the one the answer starts at too (a run of 255
//     definitions, mod 256), it is the PREPARE's only when cmd's answer never
//     starts with an EOF (answerNeverAnEOF); otherwise either is possible, and
//     the recording stops.
//   - a packet that starts the answer: the client negotiated
//     CLIENT_DEPRECATE_EOF. It is returned as the response's first packet.
//   - the server's own ERR, at sequence id 0, as it drops the connection: no
//     EOF came, so the client negotiated CLIENT_DEPRECATE_EOF. It answers no
//     command (errServerDropped).
//
// A header with any other sequence id, or one at the EOF's that claims more
// than an EOF holds, is not where a packet starts, and is refused before the
// payload it claims is waited for. The PREPARE is recorded or left out by the
// time settle returns.
func (h *heldPrepare) settle(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, cmd, respFirst byte) ([]byte, error) {
	buf, err := readPacketChecked(logger, sess.DestStream, func(header []byte) error {
		switch {
		case header[3] == respFirst && continues(header):
			// No response starts with a packet of 16 MiB or more (an OK, an
			// ERR, a column count, a PREPARE's OK, the server's own ERR).
			return framingLost("the first packet of the response after the %s response claims 16 MiB or more", h.what)
		case header[3] == respFirst:
		case header[3] == h.eofSeq && mysqlUtils.GetPayloadLength(header[:3]) <= maxEOFPayload:
		case respFirst != 0 && mayBeServersOwnErr(header):
		default:
			return framingLost("the packet after the definitions of the %s response has sequence id %d, neither %d (its EOF), %d (the next answer) nor 0 (an ERR of the server's own)", h.what, header[3], h.eofSeq, respFirst)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrFramingLost) {
			err = found("V2: mysql response packet out of sequence", err)
			h.leaveOut(sess, decodeCtx, err)
			return nil, err
		}
		h.leaveOut(sess, decodeCtx, notRecorded("the recording stopped before a packet settled the %s response's framing: %v", h.what, err))
		return nil, err
	}
	switch {
	case buf[3] == h.eofSeq && mysqlUtils.IsEOFPacket(buf):
		if h.eofSeq == respFirst && !answerNeverAnEOF[cmd] {
			err := framingLostAt(logger, sess, "the packet after the definitions of the %s response is an EOF that may be its own or the answer to the next command", h.what)
			h.leaveOut(sess, decodeCtx, err)
			return nil, err
		}
		h.release(decodeCtx, buf, sess.DestStream.LastReadTime())
		return nil, nil
	case buf[3] == respFirst:
		h.release(decodeCtx, nil, time.Time{})
		return buf, nil
	case buf[3] == 0 && isServersOwnErr(buf):
		h.release(decodeCtx, nil, time.Time{})
		logger.Debug("V2: the server dropped the connection with an error of its own; its recording ends here",
			zap.String("connID", sess.ClientConnID), zap.Uint16("code", errCode(buf)), zap.ByteString("sql_state", buf[4+4:4+errSQLStateEnd]))
		return nil, errServerDropped
	default:
		err := framingLostAt(logger, sess, "the packet after the definitions of the %s response has sequence id %d and is neither its EOF, the next answer nor an ERR of the server's own", h.what, buf[3])
		h.leaveOut(sess, decodeCtx, err)
		return nil, err
	}
}

// end settles the framing once the client's stream ended with the PREPARE
// still held: no command with a response followed it, so all the server sent
// after the definitions is on its stream. An EOF that continues the
// PREPARE's sequence is its EOF; the server's own ERR means none came. A
// stream that ends with nothing more leaves the PREPARE out: no EOF arrived,
// but a capture that lost one cannot be told from a client that was never
// sent one. While commands without an answer that did not decode are
// unanswered (malformed: the chunks they began in, in the order sent), an
// ERR 1835 at sequence id 1 captured after the first of them is that one's
// answer (takeMalformedAnswers), so no EOF came before it either. Any other
// packet is lost framing, which it returns.
func (h *heldPrepare) end(ctx context.Context, logger *zap.Logger, sess *supervisor.Session, decodeCtx *wire.DecodeContext, malformed []uint32) error {
	var at fakeconn.Chunk
	if len(malformed) > 0 {
		// An end of the stream is read again below.
		at, _ = sess.DestStream.Peek()
	}
	buf, err := readPacketChecked(logger, sess.DestStream, func(header []byte) error {
		if header[3] == h.eofSeq && mysqlUtils.GetPayloadLength(header[:3]) <= maxEOFPayload || mayBeServersOwnErr(header) || len(malformed) > 0 && header[3] == 1 {
			return nil
		}
		return framingLost("the packet after the definitions of the %s response has sequence id %d, neither %d (its EOF) nor 0 (an ERR of the server's own)", h.what, header[3], h.eofSeq)
	})
	switch {
	case errors.Is(err, ErrFramingLost):
		err = found("V2: mysql response packet out of sequence", err)
		h.leaveOut(sess, decodeCtx, err)
		return err
	case err != nil:
		h.leaveOut(sess, decodeCtx, notRecorded("the connection ended before a packet settled the %s response's framing: %v", h.what, err))
		return nil
	case buf[3] == h.eofSeq && mysqlUtils.IsEOFPacket(buf):
		h.release(decodeCtx, buf, sess.DestStream.LastReadTime())
		return nil
	case buf[3] == 0 && isServersOwnErr(buf):
		h.release(decodeCtx, nil, time.Time{})
		return nil
	case len(malformed) > 0 && buf[3] == 1 && isMalformedPacketErr(buf) && !at.CapturedBefore(malformed[0]):
		logger.Debug("V2: the server answered a command without an answer that did not decode after a PREPARE held for its framing; the PREPARE's client framed without EOFs",
			zap.String("connID", sess.ClientConnID), zap.Uint32("firstConnSeq", at.ConnSeq))
		h.release(decodeCtx, nil, time.Time{})
		return nil
	default:
		err := framingLostAt(logger, sess, "the packet after the definitions of the %s response has sequence id %d and is neither its EOF nor an ERR of the server's own", h.what, buf[3])
		h.leaveOut(sess, decodeCtx, err)
		return err
	}
}
