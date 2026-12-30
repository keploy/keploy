// Package generic provides functionality for decoding generic dependencies.
package generic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// quietWindow is a request's window: the request is what the parser reads
// within it from its first bytes, with what the socket holds unread once it
// has passed, and a round with no request ends after it.
// The generic protocol has no framing the parser could read a request's end
// from.
const quietWindow = 10 * time.Millisecond

// readOnLimit is the most a request's read-on returns past what the socket
// held at its look, in the bytes its reads return: 64 of the parser's reads
// beyond that total. The read-on ends once the socket has given what it held
// at the look, counted in the socket's bytes, and a sender that puts back
// into the socket what each read takes from it never lets that count fall:
// the request ends here, said in a Warn, and it is never held growing
// without bound.
const readOnLimit = 64 * pUtil.ReadChunkSize

// Package-private hooks overridden only by deterministic framing tests so
// framing can be verified without real-time sleeps.
var (
	nowFn         = time.Now
	unreadBytesFn = pUtil.UnreadBytes
)

// decodeGeneric answers the client's requests from the mocks, on a goroutine,
// and returns only once that goroutine has returned, ctx's end included: then
// its read or write of clientConn is ended (pUtil.InterruptOnDone), and it is
// waited for (pUtil.JoinParser). It used to return ctx's error at once and
// leave the goroutine reading, matching and logging after it had returned.
func decodeGeneric(ctx context.Context, logger *zap.Logger, reqBuf []byte, clientConn net.Conn, dstCfg *models.ConditionalDstCfg, mockDb integrations.MockMemDb, _ models.OutgoingOptions) error {
	defer pUtil.InterruptOnDone(ctx, clientConn)()
	// The first round's request begins with reqBuf, the bytes the proxy
	// read. A parser handed none has no request until it reads one: a round
	// that reads nothing is no request.
	var genericRequests [][]byte
	if len(reqBuf) > 0 {
		genericRequests = [][]byte{reqBuf}
	}
	logger.Debug("Into the generic parser in test mode")
	// The requests it has read are held from the read on: it reads on with
	// a deadline before it matches them, blocked reading while it holds them
	// (integrations.HoldRequest, a test's end count). Released once
	// answered; a miss, returned below, is filed before the connection is
	// let go, which drops the mark.
	release, holding := func() {}, false
	if len(reqBuf) > 0 {
		release, holding = integrations.HoldRequest(ctx), true
	}
	// begun: the first round begins with the request's first bytes.
	begun := len(reqBuf) > 0
	errCh := make(chan error, 1)
	go func(errCh chan error, genericRequests [][]byte) {
		defer close(errCh)
		defer integrations.RecoverIntoCtx(ctx, logger, clientConn, nil, errCh)
		// carry holds bytes cut from the previous round's decision point so
		// the next round begins with them; carryTimes holds their arrival
		// timestamps so the next round's quietWindow is measured from their
		// arrival. connEOF persists once the client connection yields io.EOF
		// so carried rounds never touch SetReadDeadline or ReadBytes again.
		var carry [][]byte
		var carryTimes []time.Time
		connEOF := false
		seenTDSConn := false
		var amqpConfirmed map[uint16]bool
		for {
			start := nowFn()
			var chunkTimes []time.Time
			var first time.Time
			hasCarry := len(carry) > 0
			if hasCarry {
				genericRequests = carry
				chunkTimes = carryTimes
				carry = nil
				carryTimes = nil
				first = chunkTimes[0]
				if !holding {
					release, holding = integrations.HoldRequest(ctx), true
				}
				begun = false
			} else if begun {
				first, begun = start, false
				chunkTimes = []time.Time{start}
			}

			// When connEOF is already true, skip reading clientConn entirely
			// (zero SetReadDeadline / ReadBytes calls after EOF) and process
			// any carried bytes directly at the decision point.
			if !connEOF {
				// Since protocol packets have to be parsed for checking stream end,
				// clientConnection has a deadline for read to determine end of stream.
				// A fresh round waits one window from its start; a carried round
				// measures its window from the carried bytes' arrival (carryAt+quietWindow).
				deadline := start.Add(quietWindow)
				if hasCarry {
					deadline = first.Add(quietWindow)
				}
				err := clientConn.SetReadDeadline(deadline)
				if err != nil {
					utils.LogError(logger, err, "failed to set the read deadline for the client conn")
					return
				}
				// looked: the parser looked, past the request's window, at what
				// the socket under clientConn holds unread; lookTotal is what
				// it held then, and left is what of that the socket has still
				// to give, in the socket's bytes.
				// drained: the socket has given it all, and the parser reads,
				// without waiting, what a layer above the socket still holds.
				// readOn: what the reads past the look returned.
				looked, left, drained, readOn := false, int64(0), false, 0
				var lookTotal int64

				// To read the stream of request packets from the client. The
				// connection's end is its EOF, which ReadBytes returns at the
				// read that gets it.
				for {
					// Past the look, a read is counted at the socket: what it
					// holds unread before the read less what it holds after.
					// Through TLS, or a buffered reader, a read returns bytes in
					// other units than it takes from the socket (a record's
					// plaintext, or what a layer read ahead), so what it returned
					// says nothing of what the socket gave. What arrives as the
					// read takes is not counted as taken, so left can only fall
					// short of what the socket gave: the parser never stops
					// short of what it held at the look.
					var before int64
					if looked {
						before = unreadBytesFn(clientConn)
					}
					buffer, err := pUtil.ReadBytes(ctx, logger, clientConn)
					netErr, isNet := err.(net.Error)
					timeout := isNet && netErr.Timeout()
					atEOF := errors.Is(err, io.EOF) || (err != nil && err.Error() == "EOF")
					if err != nil && !timeout && !atEOF {
						utils.LogError(logger, err, "failed to read the request message in proxy for generic dependency")
						return
					}
					// What a read returned with its deadline's timeout or its EOF
					// is a request: a request as long as the read buffer (or a
					// multiple) comes back with the next read's timeout, and one
					// a close follows at once (a TLS 1.2 close_notify, or a full
					// buffer's next read) with its EOF. Any other error has
					// returned above.
					if len(buffer) > 0 {
						if !holding {
							release, holding = integrations.HoldRequest(ctx), true
						}
						now := nowFn()
						genericRequests = append(genericRequests, buffer)
						chunkTimes = append(chunkTimes, now)
						if first.IsZero() {
							first = now
						}
					}
					if atEOF {
						logger.Debug("the client closed the generic connection")
						connEOF = true
						break
					}
					if !hasCarry && len(buffer) > 0 &&
						(isCompleteTDSFramedRequest(genericRequests) ||
							(seenTDSConn && isTDSAttentionRequest(genericRequests)) ||
							isCompleteSingleLineGenericRequest(genericRequests)) &&
						unreadBytesFn(clientConn) == 0 {
						break
					}
					if looked {
						if readOn += len(buffer); int64(readOn) >= lookTotal+readOnLimit {
							logger.Warn("a generic request's bytes never paused once its window had passed: the client wrote into the connection as fast as the proxy read it, so the request ends here, after the most the proxy reads past its window, and is matched as read",
								zap.Any("client", clientConn.RemoteAddr()),
								zap.Int("bytesReadPastWindow", readOn))
							break
						}
					}
					// Draining reads have a deadline that has passed: each gives
					// what a layer above the socket holds whole (a TLS record,
					// a buffered reader's bytes), and the first that would read
					// the socket times out at once.
					if drained {
						if timeout {
							break
						}
						continue
					}
					if looked {
						if took := before - unreadBytesFn(clientConn); took > 0 {
							left -= took
						}
						// The socket has given what it held at the look. The
						// layers above it may hold some of it (a TLS layer reads
						// ahead of its record): read without waiting.
						if left <= 0 {
							drained = true
							if err := clientConn.SetReadDeadline(time.Unix(1, 0)); err != nil {
								utils.LogError(logger, err, "failed to set the read deadline for the client conn")
								return
							}
							continue
						}
					}
					// A deadline that passed before the request's window did
					// (one window from its first bytes, as the parser read
					// them) is not the request's end: the bytes came late in
					// the round, or the parser was held past the deadline
					// while the rest sat in the socket, and a read whose
					// deadline passed returns its timeout without reading what
					// the socket holds. The parser reads on to the window's
					// end.
					if timeout && !first.IsZero() && deadline.Before(first.Add(quietWindow)) {
						deadline = first.Add(quietWindow)
						if err := clientConn.SetReadDeadline(deadline); err != nil {
							utils.LogError(logger, err, "failed to set the read deadline for the client conn")
							return
						}
						continue
					}
					// Past the window, the bytes the socket holds unread came
					// before the parser looked: a parser held past the window's
					// deadline too, between two reads, would have cut the
					// request there. They are the request's: the parser reads
					// on until the socket has given as many bytes as it held at
					// its first look, each read with a deadline one window from
					// when it is set, so a read held past one reads on while the
					// socket still holds some, and one that finds the socket
					// empty at its deadline ends the request. A read times out
					// only once no layer above the socket holds anything whole
					// to give, so what the socket holds is all there is to read.
					// It looks once, so a request whose bytes never pause still
					// ends: once the socket has given what it held then (less
					// what arrived as each read took), or, for a sender that
					// refills the socket as each read takes, at readOnLimit
					// beyond what the socket held at the look.
					if timeout && !first.IsZero() {
						if unread := unreadBytesFn(clientConn); unread > 0 {
							if !looked {
								looked, left, lookTotal = true, unread, unread
							}
							deadline = nowFn().Add(quietWindow)
							if err := clientConn.SetReadDeadline(deadline); err != nil {
								utils.LogError(logger, err, "failed to set the read deadline for the client conn")
								return
							}
							continue
						}
					}
					if timeout && !first.IsZero() && nowFn().Sub(first) < tdsIncompleteFrameTimeout && isIncompleteTDSFramedRequest(genericRequests) {
						deadline = nowFn().Add(quietWindow)
						if err := clientConn.SetReadDeadline(deadline); err != nil {
							utils.LogError(logger, err, "failed to set the read deadline for the client conn")
							return
						}
						continue
					}
					if timeout {
						logger.Debug("the timeout for the client read in generic")
						break
					}
				}
			}

			if len(genericRequests) == 0 {
				if connEOF {
					logger.Debug("the application closed the generic connection")
					return
				}
				logger.Debug("the generic request buffer is empty")
				continue
			}

			if seenTDSConn && isTDSAttentionRequest(genericRequests) {
				if _, wErr := clientConn.Write(buildTDSAttentionAckPacket()); wErr != nil {
					if ctx.Err() != nil {
						return
					}
					utils.LogError(logger, wErr, "failed to write TDS attention ack to client application")
					return
				}
				if len(carry) == 0 {
					release()
					holding = false
				}
				genericRequests = [][]byte{}
				if connEOF && len(carry) == 0 {
					return
				}
				continue
			}
			if !seenTDSConn && (isCompleteTDSFramedRequest(genericRequests) || isTDSRefusableSQLOrRPC(genericRequests)) {
				seenTDSConn = true
			}

			// The request's first read of the round, before the matcher or
			// decision-point cut reads the store: a miss's lookup of an
			// exchange made elsewhere is asked of it (notOwnedExchange).
			call := integrations.MarkCallRound(mockDb)
			// The decision-point cut, matcher, and miss all read the store
			// held to that read's staging (integrations.HoldToRound): once the
			// replay stages another set, the request sees nothing of it and
			// misses saying so (and an unheld store fails closed).
			db, _ := integrations.HoldToRound(mockDb, call)
			// Freeze the outside-of-test + exact-matching decision ONCE on the
			// held store for this exchange and hand it down to framing,
			// matching, and mismatch reporting.
			mode := resolveGenericCallMode(db)

			// Single decision-point cut rule (evaluated after the read loop so
			// reading adds zero per-chunk overhead relative to origin/main):
			// - Evidence: if a recorded request ended at lastEnd < L and the
			// remaining bytes [lastEnd:L) form an exact complete recording
			// (or chain of exact complete recordings), cut at lastEnd and
			// carry [lastEnd:L) with byte lastEnd's read timestamp.
			// - Otherwise keep all L bytes (identical to origin/main).
			total := totalBytes(genericRequests)
			if b0, ok := chunkByteAt(genericRequests, 0); ok &&
				!isCompleteTDSFramedRequest(genericRequests) &&
				!isCompleteSingleLineGenericRequest(genericRequests) {
				if primary := newPrefixTrackerFromMode(db, mode); primary.hasShorterMatchingFirstByte(total, b0) {
					for _, ch := range genericRequests {
						primary.Feed(ch)
						if primary.fed > 0 && len(primary.live) == 0 {
							break
						}
					}
					if primary.lastEnd > 0 && primary.lastEnd < total &&
						isCompleteChain(genericRequests, primary.lastEnd, total, primary.specs) {
						genericRequests, carry, carryTimes = cutChunks(genericRequests, chunkTimes, primary.lastEnd)
					}
				}
			}
			// Update per-connection AMQP confirm.select / channel.close state
			// AFTER the decision-point cut so a pipelined channel.close in the
			// carried tail (or at the end of this read) never clears
			// confirmation for a publish sent before it.
			mode.amqpConfirmed, amqpConfirmed = advanceAMQP091ConfirmedChannels(genericRequests, amqpConfirmed)
			// An exchange one of the open test's own recordings is, byte for
			// byte (extraCall's reading), answered or not, is read with the
			// set's background hidden once the background is about to answer
			// it for writes/unknown commands; recognized reads (including
			// binary reads) allow equal start-up copies.
			held := db
			isWriteCall := !isGenericReadRequestWithDB(held, genericRequests)
			db = integrations.OwnRepeatCall(db, call, isWriteCall, func() bool {
				if findExactMatch(ownExchanges.Of(held, sentKey(genericRequests)), genericRequests, true) != -1 {
					return true
				}
				return findExactMatch(ownMaskedExchanges.Of(held, 1), genericRequests, true) != -1
			})
			// bestMatchedIndx:= 0
			// fuzzy match gives the index for the best matched generic mock
			matched, genericResponses, err := fuzzyMatchWithMode(ctx, logger, genericRequests, db, mode)
			if err != nil {
				utils.LogError(logger, err, "error while matching generic mocks")
			}

			if !matched {
				// An exchange that missed before the background could answer
				// it asks now whether it is one of the open test's own
				// (integrations.OwnRepeat): one is compared and reported with
				// the background hidden.
				integrations.OwnRepeat(db)
				// Build the universal mismatch report so generic misses show
				// up in the mismatch table / report yaml like HTTP and MySQL
				// misses do, instead of vanishing as a bare error.
				// Under exact serving: one exchange more than the test
				// recorded? Any other miss is compared with the test's
				// answered exchanges too: they are in no read now.
				// One whose view moved (n < 0) is told neither: it misses
				// plainly, compared with no answered exchange, and no
				// exchange made elsewhere is named for it.
				n := extraCall(genericRequests, db)
				var answered []*models.Mock
				if n == 0 {
					answered, _ = answeredExchanges(db)
				}
				report := buildGenericMismatchReportWithMode(ctx, genericRequests, db, answered, mode)
				// The miss was decided where the request first read the
				// round: whether that read found a staging is told from it.
				integrations.StampMark(report, call)
				if n > 0 {
					report.MissKind, report.Recorded = models.MissExtraCall, n
				} else if name, restaged := notOwnedExchange(genericRequests, db, call); name != "" && n == 0 {
					// The call is name, so no diff: the report's own
					// was against the closest exchange it compared,
					// another one.
					report.ClosestMock, report.NotOwned, report.Diff = name, true, ""
					report.NextSteps = notOwnedExchangeNextSteps(name)
				} else if restaged {
					// The lookup checks the staging last: a matcher held to
					// the request's first read that found it moved found
					// nothing (integrations.HoldToRound).
					report.NextSteps = strings.TrimSpace(report.NextSteps + " " + restagedExchangeNote)
				} else if why := integrations.UnheldWhy(db); why != "" {
					// The store marked the request's round but could not
					// hold it: its matcher read nothing (HoldToRound).
					report.NextSteps = strings.TrimSpace(report.NextSteps + " " + why)
				}
				// Per-call generic detail at Debug; the canonical mock-mismatch
				// WARN is emitted once in proxy.sendMockNotFoundErrorFrom (covers
				// every parser), so this stays Debug to avoid double-logging.
				// It prints only what the report prints, and the report
				// carries none of the live bytes: a live buffer at a place a
				// recording redacted (a token the obfuscator took out) is a
				// secret, at any log level.
				logger.Debug("no matching generic mock found for outgoing call",
					zap.String("protocol", report.Protocol),
					zap.Int("requestCount", len(genericRequests)),
					zap.Int("firstRequestBytes", len(genericRequests[0])),
					zap.String("closest", report.ClosestMock),
					zap.String("diff", report.Diff),
					zap.Stringer("next_step", models.LazyMissLogNextStep(report)))
				missErr := models.NewMockMismatchError(fmt.Errorf("generic: %w", models.ErrNoMockMatched), report)
				if isTDSRefusableSQLOrRPC(genericRequests) && models.ReportMockMismatch(ctx, missErr) {
					if _, wErr := clientConn.Write(buildTDSRefusalErrorPacket("keploy: no matching SQL Server mock recorded")); wErr != nil {
						errCh <- models.MismatchReported{Err: missErr}
						return
					}
					if len(carry) == 0 {
						release()
						holding = false
					}
					genericRequests = [][]byte{}
					if connEOF && len(carry) == 0 {
						return
					}
					continue
				}
				errCh <- missErr
				return
			}
			for _, genericResponse := range genericResponses {
				encoded := []byte(genericResponse.Message[0].Data)
				if genericResponse.Message[0].Type != models.String {
					encoded, err = util.DecodeBase64(genericResponse.Message[0].Data)
					if err != nil {
						utils.LogError(logger, err, "failed to decode the base64 response")
						return
					}
				}
				_, err := clientConn.Write(encoded)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					utils.LogError(logger, err, "failed to write the response message to the client application")
					return
				}
			}

			// Answered: release HoldRequest only when no carried bytes remain
			// for the next round, so held never dips to 0 between pipelined
			// requests already read from clientConn.
			if len(carry) == 0 {
				release()
				holding = false
			}
			// Clear the genericRequests buffer for the next dependency call
			genericRequests = [][]byte{}
			if connEOF && len(carry) == 0 {
				return
			}
			logger.Debug("the genericRequests after the iteration", zap.Int("length", len(genericRequests)))
		}
	}(errCh, genericRequests)

	return pUtil.JoinParser(ctx, errCh)
}

const tdsIncompleteFrameTimeout = 2 * time.Second

func looksLikeAMQP091Frame(raw []byte) bool {
	if len(raw) < 8 {
		return false
	}
	off := 0
	for off < len(raw) {
		if off+8 > len(raw) {
			return false
		}
		ft := raw[off]
		if ft != 1 && ft != 2 && ft != 3 && ft != 8 {
			return false
		}
		sz := int(raw[off+3])<<24 | int(raw[off+4])<<16 | int(raw[off+5])<<8 | int(raw[off+6])
		if sz < 0 || off+7+sz+1 > len(raw) || raw[off+7+sz] != 0xce {
			return false
		}
		off += 7 + sz + 1
	}
	return off == len(raw)
}

// isIncompleteTDSFramedRequest reports whether chunks begin with a valid SQL
// Server TDS client packet header whose declared packet length or EOM marker
// has not yet finished arriving on the socket. When quietWindow (10 ms) fires
// between the 8-byte TDS header write and the body write under CPU scheduling
// jitter, decodeGeneric reads on up to tdsIncompleteFrameTimeout instead of
// cutting the packet at 8 bytes and closing the connection.
func isIncompleteTDSFramedRequest(chunks [][]byte) bool {
	total := totalBytes(chunks)
	if total < 8 || total > maxGenericDynamicValBytes {
		return false
	}
	first := chunks[0][0]
	switch first {
	case 0x01, 0x03, 0x10, 0x11, 0x12:
	default:
		return false
	}
	raw := joinChunksBounded(chunks, total)
	if looksLikeAMQP091Frame(raw) {
		return false
	}
	off := 0
	for off < len(raw) {
		if off+8 > len(raw) {
			return off > 0
		}
		if raw[off] != first {
			return false
		}
		status := raw[off+1]
		if status&^0x1b != 0 {
			return false
		}
		if raw[off+4] != 0 || raw[off+5] != 0 || raw[off+7] != 0 {
			return false
		}
		pktLen := int(raw[off+2])<<8 | int(raw[off+3])
		if pktLen < 8 || pktLen > 32768 {
			return false
		}
		if off+pktLen > len(raw) {
			return true
		}
		if (status & 0x01) != 0 {
			return false
		}
		off += pktLen
		if off == len(raw) {
			return true
		}
	}
	return false
}

// isCompleteTDSFramedRequest reports whether chunks form one complete
// self-delimited MS-TDS client message ending with EOM (status & 0x01 != 0)
// so decodeGeneric does not sleep quietWindow (10ms) waiting for EOF on a
// framed SQL Server request.
func isCompleteTDSFramedRequest(chunks [][]byte) bool {
	total := totalBytes(chunks)
	if total < 8 || total > maxGenericDynamicValBytes {
		return false
	}
	first := chunks[0][0]
	switch first {
	case 0x01, 0x03, 0x10, 0x11, 0x12:
	default:
		return false
	}
	raw := joinChunksBounded(chunks, total)
	off := 0
	lastEOM := false
	for off < len(raw) {
		if off+8 > len(raw) {
			return false
		}
		if raw[off] != first {
			return false
		}
		status := raw[off+1]
		if status&^0x1b != 0 {
			return false
		}
		pktLen := int(raw[off+2])<<8 | int(raw[off+3])
		if pktLen < 8 || off+pktLen > len(raw) {
			return false
		}
		lastEOM = (status & 0x01) != 0
		off += pktLen
		if lastEOM {
			break
		}
	}
	if !lastEOM || off != len(raw) {
		return false
	}
	if first == 0x01 || first == 0x03 {
		info := buildPreparedTDSInfo(raw)
		return info != nil && info.ok
	}
	return true
}

// isCompleteSingleLineGenericRequest reports whether chunks form one complete
// LF-terminated single-line ASCII command (e.g. "READ own 1500001 2026-12-27\n")
// so decodeGeneric avoids sleeping quietWindow (10ms) on single-line text
// protocols while leaving CRLF (HTTP/RESP/Memcached) and multi-line frames
// (STOMP/headers) untouched.
func isCompleteSingleLineGenericRequest(chunks [][]byte) bool {
	total := totalBytes(chunks)
	if total < 4 || total > 4096 {
		return false
	}
	lastChunk := chunks[len(chunks)-1]
	if len(lastChunk) == 0 || lastChunk[len(lastChunk)-1] != '\n' {
		return false
	}
	raw := joinChunksBounded(chunks, total)
	if len(raw) < 4 || raw[len(raw)-1] != '\n' || raw[len(raw)-2] == '\r' {
		return false
	}
	c0 := raw[0]
	if (c0 < 'A' || c0 > 'Z') && (c0 < 'a' || c0 > 'z') {
		return false
	}
	spaceIdx := -1
	for i := 0; i < len(raw)-1; i++ {
		b := raw[i]
		if b == '\n' || b == '\r' || b == 0 || b < 0x20 || b > 0x7e {
			return false
		}
		if b == ' ' && spaceIdx < 0 {
			spaceIdx = i
		}
	}
	if spaceIdx <= 0 {
		// Reject single-word commands (e.g. STOMP "CONNECT\n", "SEND\n") that
		// may be followed by headers/body in a subsequent write.
		return false
	}
	verb := raw[:spaceIdx]
	switch string(verb) {
	case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS",
		"CONNECT", "STOMP", "SEND", "SUBSCRIBE", "UNSUBSCRIBE",
		"BEGIN", "COMMIT", "ABORT", "ACK", "NACK", "DISCONNECT",
		"set", "add", "replace", "append", "prepend", "cas":
		return false
	}
	return true
}

// isTDSRefusableSQLOrRPC reports whether reqBuff is a valid MS-TDS SQLBatch
// (0x01) or RPC (0x03) statement frame that can be answered with an in-band
// TDS ERROR+DONE packet on an open connection instead of closing the socket.
func isTDSRefusableSQLOrRPC(reqBuff [][]byte) bool {
	if len(reqBuff) == 0 {
		return false
	}
	raw := reqBuff[0]
	if len(reqBuff) > 1 {
		total := 0
		for _, p := range reqBuff {
			total += len(p)
		}
		raw = make([]byte, 0, total)
		for _, p := range reqBuff {
			raw = append(raw, p...)
		}
	}
	_, _, ok := reassembleTDSPacket(raw)
	return ok
}

// buildTDSRefusalErrorPacket constructs a valid MS-TDS 7.2+ Tabular Result
// (0x04, EOM) packet containing an ERROR (0xAA, number 50000, state 1,
// class 16) token followed by a DONE (0xFD, DONE_ERROR) token so SQL Server
// clients receive a statement error on an open connection without EOF.
func buildTDSRefusalErrorPacket(msg string) []byte {
	u16 := utf16.Encode([]rune(msg))
	errBodyLen := 4 + 1 + 1 + 2 + len(u16)*2 + 1 + 1 + 4
	totalLen := 8 + 1 + 2 + errBodyLen + 13
	pkt := make([]byte, totalLen)
	pkt[0] = 0x04 // Tabular Result
	pkt[1] = 0x01 // EOM
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[6] = 0x01 // PacketID
	off := 8
	pkt[off] = 0xAA // ERROR token
	off++
	binary.LittleEndian.PutUint16(pkt[off:off+2], uint16(errBodyLen))
	off += 2
	binary.LittleEndian.PutUint32(pkt[off:off+4], 50000) // Number
	off += 4
	pkt[off] = 1    // State
	pkt[off+1] = 16 // Class (user-level statement error; connection stays open)
	off += 2
	binary.LittleEndian.PutUint16(pkt[off:off+2], uint16(len(u16)))
	off += 2
	for _, r := range u16 {
		binary.LittleEndian.PutUint16(pkt[off:off+2], r)
		off += 2
	}
	pkt[off] = 0 // ServerName len
	off++
	pkt[off] = 0 // ProcName len
	off++
	binary.LittleEndian.PutUint32(pkt[off:off+4], 1) // LineNo
	off += 4
	pkt[off] = 0xFD // DONE token
	off++
	binary.LittleEndian.PutUint16(pkt[off:off+2], 0x0002) // DONE_ERROR
	return pkt
}

// isTDSAttentionRequest reports whether chunks form an exact 8-byte MS-TDS
// Attention (0x06, EOM) signal (header-only packet, length 8, SPID 0, window 0).
func isTDSAttentionRequest(chunks [][]byte) bool {
	if totalBytes(chunks) != 8 {
		return false
	}
	raw := joinChunksBounded(chunks, 8)
	return len(raw) == 8 &&
		raw[0] == 0x06 &&
		(raw[1]&0x01) != 0 &&
		(raw[1]&^0x09) == 0 &&
		raw[2] == 0x00 && raw[3] == 0x08 &&
		raw[4] == 0x00 && raw[5] == 0x00 &&
		raw[7] == 0x00
}

// buildTDSAttentionAckPacket constructs a MS-TDS 7.2+ Tabular Result (0x04, EOM)
// packet with a single DONE (0xFD) token carrying DONE_ATTN (0x0020) so
// go-mssqldb's Rows.Close() cancel-confirmation succeeds and keeps the conn open.
func buildTDSAttentionAckPacket() []byte {
	return []byte{
		0x04, 0x01, 0x00, 0x15, 0x00, 0x00, 0x01, 0x00, // Tabular Result, EOM, len=21
		0xFD,       // DONE token
		0x20, 0x00, // Status = DONE_ATTN (0x0020)
		0x00, 0x00, // CurCmd = 0
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // DoneRowCount = 0 (TDS 7.2+)
	}
}
