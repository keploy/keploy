package http

import (
	"errors"
	"time"

	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/models"
)

var (
	// errHTTP1ClientGap is returned when a capture hole (SeqNo discontinuity)
	// arrives on the client request stream. Client-side holes fail closed
	// because framing cannot safely resume inside a truncated request stream.
	errHTTP1ClientGap = errors.New("http/1 capture hole on client request stream")

	// errHTTP1ResponseGap is an internal sentinel returned when a capture hole
	// (SeqNo discontinuity) arrives on the server response stream while reading
	// an exchange. recordV2 voids only the damaged exchange and attempts a
	// ConnSeq-guarded keep-alive re-align on the next client request.
	errHTTP1ResponseGap = errors.New("http/1 capture hole on server response stream")

	// errHTTP1ResyncUnordered is returned when a response-hole re-align cannot
	// prove strict cross-direction order via ConnSeq (for example unordered
	// ConnSeq == 0/1, pipelined requests whose ConnSeq did not advance past the
	// damaged exchange, a second capture hole after DropBefore, or a later
	// request captured before the candidate re-aligned response).
	errHTTP1ResyncUnordered = errors.New("http/1 gap resync failed: unordered or ambiguous ConnSeq")

	// errHTTP1ResyncInvalidStatus is returned when the server bytes after
	// DropBefore(nextReq.ConnSeq) do not begin with a valid HTTP/1 status line.
	errHTTP1ResyncInvalidStatus = errors.New("http/1 gap resync failed: re-aligned response does not start with a valid HTTP/1 status line")
)

const http1ResponseGapReason = "capture hole in response"

// pendingRealignEmit holds a re-aligned exchange until either the next
// exchange's own response proves out (valid HTTP/1 status line, exact
// copied_seq proof, and zero leftover server bytes skipped by DropBefore) or
// ClientStream closes cleanly with zero unread server bytes and no capture
// holes, eliminating off-by-one and pipelined-body mispairing.
type pendingRealignEmit struct {
	mock            *models.Mock
	final           *FinalHTTP
	exchName        string
	reqTs           time.Time
	resTs           time.Time
	respFirstSeq    uint32
	respLastSeq     uint32
	destFloorAtDone uint64
}

// http1GapState tracks per-direction SeqNo continuity and ConnSeq-guarded
// keep-alive re-alignment across response capture holes on one HTTP/1
// connection. Single-goroutine (owned by recordV2).
type http1GapState struct {
	clientLastSeq uint64
	destLastSeq   uint64

	// awaitingRealign is true after a response capture hole voided the damaged
	// exchange and before the next exchange has passed both the ConnSeq guard
	// and the HTTP/1 status-line check.
	awaitingRealign      bool
	damagedReqSeq        uint32
	damagedRespSeq       uint32
	damagedHadRespSeq    bool
	damagedMinNextCopied uint32
	realignPriorFloorSeq uint64

	// respMaxSeq tracks the latest non-zero ConnSeq observed on the current
	// exchange's response chunks before any hole.
	respMaxSeq    uint32
	hasRespMaxSeq bool
}

// resetExchangeResp clears per-exchange response ConnSeq tracking at the start
// of a new exchange's response phase.
func (g *http1GapState) resetExchangeResp() {
	g.respMaxSeq = 0
	g.hasRespMaxSeq = false
}

// checkClientChunk validates SeqNo continuity for a chunk read from
// ClientStream. Client-side gaps always fail closed.
func (g *http1GapState) checkClientChunk(c fakeconn.Chunk) error {
	if isSeqGap(g.clientLastSeq, c.SeqNo) {
		return errHTTP1ClientGap
	}
	if c.SeqNo > g.clientLastSeq {
		g.clientLastSeq = c.SeqNo
	}
	return nil
}

// checkDestGap reports whether c.SeqNo jumps across a capture hole relative to
// g.destLastSeq (accounting for any chunks intentionally discarded by
// FakeConn.DropBefore), without mutating g.destLastSeq so the caller can leave
// c unconsumed on DestStream for DropBefore(nextReq.ConnSeq).
func (g *http1GapState) checkDestGap(stream *fakeconn.FakeConn, c fakeconn.Chunk) bool {
	last := g.destLastSeq
	if stream != nil {
		if dropped := stream.FloorDroppedSeqNo(); dropped > last {
			last = dropped
		}
	}
	return isSeqGap(last, c.SeqNo)
}

// commitDestChunk records c as consumed on DestStream, advancing destLastSeq
// and tracking the exchange's response ConnSeq watermark.
func (g *http1GapState) commitDestChunk(c fakeconn.Chunk) {
	if c.SeqNo > g.destLastSeq {
		g.destLastSeq = c.SeqNo
	}
	if c.ConnSeq != 0 {
		if !g.hasRespMaxSeq || int32(c.ConnSeq-g.respMaxSeq) > 0 {
			g.respMaxSeq = c.ConnSeq
			g.hasRespMaxSeq = true
		}
	}
}

// beginRealign arms ConnSeq-guarded keep-alive re-alignment after voiding a
// damaged exchange whose response had a provable Content-Length framed end
// (minNextCopied). Re-alignment is never armed without a provable framed end.
func (g *http1GapState) beginRealign(stream *fakeconn.FakeConn, reqSeq, minNextCopied uint32) {
	g.awaitingRealign = true
	g.damagedReqSeq = reqSeq
	g.damagedRespSeq = g.respMaxSeq
	g.damagedHadRespSeq = g.hasRespMaxSeq
	g.damagedMinNextCopied = minNextCopied
	if stream != nil {
		g.realignPriorFloorSeq = stream.FloorDroppedSeqNo()
	} else {
		g.realignPriorFloorSeq = 0
	}
	g.resetExchangeResp()
}

// damagedResponseMinNextCopiedSeq computes the earliest copied_seq (mod 2^31)
// at which a non-pipelined next request can be sent after a damaged response
// whose header section was received intact before the hole and declares an
// exact Content-Length. preHoleHead holds at least the response header section
// (under streaming body spill it holds only the head), while preHoleBytes is
// the total response bytes (head + body) received before the hole. Returns
// (0, false) unless preHoleBytes provably began at reqSeq>>1 and has a bounded
// Content-Length exceeding preHoleBytes.
func damagedResponseMinNextCopiedSeq(reqSeq, lastRespSeq uint32, preHoleHead []byte, preHoleBytes int64, reqMethod string) (uint32, bool) {
	if !realignCopiedSeqMatches(reqSeq, lastRespSeq, preHoleBytes) {
		return 0, false
	}
	head, bodyStart, status, ok := messageHead(preHoleHead, true)
	if !ok {
		return 0, false
	}
	cl, chunked, err := parseHeaders(head, true)
	if err != nil || chunked || cl < 0 || framedHeadOnly(reqMethod, status) || tunnelFollows(reqMethod, status) {
		return 0, false
	}
	total := int64(bodyStart) + int64(cl)
	if total <= preHoleBytes || total >= (1<<31) {
		return 0, false
	}
	const mask31 = uint32(0x7fffffff)
	return ((reqSeq >> 1) + uint32(total)) & mask31, true
}

// validateNextRequest checks that nextReq (the first chunk of the next client
// request after a response hole) carries a strictly advancing kernel TCP
// request ConnSeq ((copied_seq<<1)|1). Unordered streams (ConnSeq == 0/1),
// non-kernel counters, and pipelined requests (sent at the same ConnSeq,
// before the damaged response's pre-hole chunks, or before its known
// Content-Length end) fail closed here.
func (g *http1GapState) validateNextRequest(nextReq fakeconn.Chunk) error {
	if g.damagedReqSeq == 0 || nextReq.ConnSeq == 0 {
		return errHTTP1ResyncUnordered
	}
	if (g.damagedReqSeq&1) != 1 || (nextReq.ConnSeq&1) != 1 {
		return errHTTP1ResyncUnordered
	}
	if int32(nextReq.ConnSeq-g.damagedReqSeq) <= 0 {
		return errHTTP1ResyncUnordered
	}
	if g.damagedHadRespSeq && int32(nextReq.ConnSeq-g.damagedRespSeq) <= 0 {
		return errHTTP1ResyncUnordered
	}
	const mask31 = uint32(0x7fffffff)
	reqDelta := ((nextReq.ConnSeq >> 1) - (g.damagedReqSeq >> 1)) & mask31
	minDelta := (g.damagedMinNextCopied - (g.damagedReqSeq >> 1)) & mask31
	if reqDelta < minDelta {
		return errHTTP1ResyncUnordered
	}
	return nil
}

// validateRealignedResponseChunk verifies that the first response chunk seen
// after DropBefore(nextReqSeq) carries a kernel TCP response ConnSeq
// ((copied_seq<<1)|0) strictly after nextReqSeq, starts with a valid HTTP/1
// status line (or a valid prefix when split across small TCP segments), and
// has no second capture hole after any DropBefore residue chunks.
//
// Every re-aligned exchange is held by recordV2 in pendingConfirm until either
// the next exchange's own response proves out (or ClientStream closes cleanly
// with zero unread server bytes and no capture holes).
func (g *http1GapState) validateRealignedResponseChunk(stream *fakeconn.FakeConn, nextReqSeq uint32, firstResp fakeconn.Chunk) (statusComplete bool, err error) {
	if nextReqSeq == 0 || firstResp.ConnSeq == 0 {
		return false, errHTTP1ResyncUnordered
	}
	if (nextReqSeq&1) != 1 || (firstResp.ConnSeq&1) != 0 {
		return false, errHTTP1ResyncUnordered
	}
	if int32(firstResp.ConnSeq-nextReqSeq) <= 0 {
		return false, errHTTP1ResyncUnordered
	}
	var droppedSeq uint64
	if stream != nil {
		droppedSeq = stream.FloorDroppedSeqNo()
	}
	if droppedSeq > g.realignPriorFloorSeq {
		// DropBefore skipped post-hole residue of the damaged response.
		// Require zero SeqNo gap between that residue and firstResp so a
		// second capture hole that swallowed this exchange's response fails closed.
		if isSeqGap(droppedSeq, firstResp.SeqNo) {
			return false, errHTTP1ResyncUnordered
		}
	}
	complete, valid := validateHTTP1StatusLinePrefix(firstResp.Bytes)
	if !valid {
		return false, errHTTP1ResyncInvalidStatus
	}
	if firstResp.SeqNo > 0 {
		g.destLastSeq = firstResp.SeqNo
	}
	g.awaitingRealign = false
	g.resetExchangeResp()
	g.commitDestChunk(firstResp)
	return complete, nil
}

// realignCopiedSeqMatches verifies the kernel TCP copied_seq byte-offset proof
// for a non-pipelined HTTP/1 re-aligned response. Kernel plaintext TCP capture
// stamps requests with (copied_seq<<1)|1 and responses with (copied_seq<<1)|0,
// where copied_seq is the socket's cumulative received byte count. An honest
// re-aligned response starting at reqSeq>>1 and ending at a tcp_recvmsg event
// boundary advances copied_seq by exactly respLen bytes (mod 2^31).
func realignCopiedSeqMatches(reqSeq, respSeq uint32, respLen int64) bool {
	if reqSeq == 0 || respSeq == 0 || (reqSeq&1) != 1 || (respSeq&1) != 0 {
		return false
	}
	if respLen <= 0 || uint64(respLen) >= (1<<31) {
		return false
	}
	const mask31 = uint32(0x7fffffff)
	return (((respSeq >> 1) - (reqSeq >> 1)) & mask31) == uint32(respLen)
}

// validateRealignedEventBoundary checks that when a re-aligned HTTP/1 response
// advances from one kernel tcp_recvmsg event (prevRespSeq) to the next
// (nextRespSeq), the bytes consumed so far equal the exact copied_seq delta
// from reqSeq (mod 2^31) and nextRespSeq strictly advances with DIR_RESPONSE=0.
func validateRealignedEventBoundary(reqSeq, prevRespSeq, nextRespSeq uint32, bytesSoFar int64) error {
	if nextRespSeq == 0 || (nextRespSeq&1) != 0 {
		return errHTTP1ResyncUnordered
	}
	if int32(nextRespSeq-prevRespSeq) <= 0 {
		return errHTTP1ResyncUnordered
	}
	if !realignCopiedSeqMatches(reqSeq, prevRespSeq, bytesSoFar) {
		return errHTTP1ResyncUnordered
	}
	return nil
}

// validateRealignedResponseEnd proves that a re-aligned HTTP/1 response
// started at reqSeq's copied_seq (reqSeq>>1) and ended at a tcp_recvmsg event
// boundary whose copied_seq equals (reqSeq>>1) + respLen (mod 2^31). An
// embedded HTTP status line inside a truncated response body (with or without
// trailing residue) fails this check and fails closed.
func validateRealignedResponseEnd(destStream *fakeconn.FakeConn, reqSeq, lastRespSeq uint32, respLen int64) error {
	if destStream != nil && !destStream.AtChunkBoundary() {
		return errHTTP1ResyncUnordered
	}
	if !realignCopiedSeqMatches(reqSeq, lastRespSeq, respLen) {
		return errHTTP1ResyncUnordered
	}
	if destStream != nil {
		if nextC, perr := destStream.PeekOrStop(closedStopCh); perr == nil && nextC.ConnSeq == lastRespSeq {
			return errHTTP1ResyncUnordered
		}
	}
	return nil
}

// clientChunkCapturedAtOrBeforeResp reports whether ClientStream already holds
// a buffered chunk captured at or before respFirstSeq (proving respFirstSeq
// could belong to that later request rather than the current one).
func clientChunkCapturedAtOrBeforeResp(clientStream *fakeconn.FakeConn, respFirstSeq uint32) (eof, ambiguous bool) {
	if clientStream == nil || respFirstSeq == 0 {
		return false, false
	}
	c, err := clientStream.PeekOrStop(closedStopCh)
	if err != nil {
		if errors.Is(err, fakeconn.ErrStopped) {
			return false, false
		}
		return true, false
	}
	if c.ConnSeq == 0 {
		return false, true
	}
	if int32(respFirstSeq-c.ConnSeq) >= 0 {
		return false, true
	}
	return false, false
}

// destHasUnreadBytes reports (non-blocking) whether DestStream currently holds
// an unread server chunk without consuming it. Used before confirming a
// zero-residue re-aligned exchange at clean ClientStream EOF: leftover server
// bytes indicate a pipelined or earlier response and must fail closed.
func destHasUnreadBytes(destStream *fakeconn.FakeConn) bool {
	if destStream == nil {
		return false
	}
	_, err := destStream.PeekOrStop(closedStopCh)
	return err == nil
}

// isSeqGap reports whether seq indicates at least one missing chunk relative
// to lastSeq. SeqNo == 0 means the producer does not stamp SeqNo.
func isSeqGap(lastSeq, seq uint64) bool {
	if seq == 0 {
		return false
	}
	if lastSeq == 0 {
		return seq > 1
	}
	return seq > lastSeq+1
}

// validateHTTP1StatusLinePrefix checks whether b begins with a valid HTTP/1.0
// or HTTP/1.1 status line prefix ("HTTP/1.[01] [1-5][0-9][0-9]( |\r|\n)").
func validateHTTP1StatusLinePrefix(b []byte) (complete, valid bool) {
	const prefix = "HTTP/1."
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case i < len(prefix):
			if c != prefix[i] {
				return false, false
			}
		case i == 7:
			if c != '0' && c != '1' {
				return false, false
			}
		case i == 8:
			if c != ' ' {
				return false, false
			}
		case i == 9:
			if c < '1' || c > '5' {
				return false, false
			}
		case i == 10 || i == 11:
			if c < '0' || c > '9' {
				return false, false
			}
		case i == 12:
			if c != ' ' && c != '\r' && c != '\n' {
				return false, false
			}
			return true, true
		}
	}
	return false, true
}
