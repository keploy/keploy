// Package generic provides functionality for decoding generic dependencies.
package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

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

const genericPrefixBytes = 16

type recordedGenericEntry struct {
	length    int64
	prefix    [genericPrefixBytes]byte
	prefixLen int
}

func (e recordedGenericEntry) matchesPrefix(live []byte) bool {
	n := min(len(live), e.prefixLen)
	return bytes.Equal(live[:n], e.prefix[:n])
}

// recordedGenericRequestSpecs returns the largest decoded request byte length
// and per-mock length + leading-byte prefixes among Generic mocks currently in
// the session store, without allocating decoded payload buffers. A live request
// stops extending its quiet window once it reaches the largest recorded length,
// matches any recorded Generic request length under default fuzzy serving, or
// (under exact serving) matches a prefix-compatible recorded length or can no
// longer be a prefix of any longer recording.
func recordedGenericRequestSpecs(mockDb integrations.MockMemDb) (int64, []recordedGenericEntry) {
	if mockDb == nil {
		return 0, nil
	}
	mocks, err := mockDb.GetSessionMocks()
	if err != nil {
		return 0, nil
	}
	var maxBytes int64
	var entries []recordedGenericEntry
	for _, m := range mocks {
		if m == nil || m.Kind != models.GENERIC {
			continue
		}
		var total int64
		var entry recordedGenericEntry
		for _, p := range m.Spec.GenericRequests {
			for _, msg := range p.Message {
				if msg.Type == models.String {
					if entry.prefixLen < genericPrefixBytes && len(msg.Data) > 0 {
						entry.prefixLen += copy(entry.prefix[entry.prefixLen:], msg.Data)
					}
					total += int64(len(msg.Data))
					continue
				}
				n := len(msg.Data)
				if entry.prefixLen < genericPrefixBytes && n > 0 {
					// Decode only enough base64 characters to fill the 16-byte
					// prefix on the stack (at most 24 chars -> 18 bytes).
					needBytes := genericPrefixBytes - entry.prefixLen
					take := ((needBytes + 2) / 3) * 4
					if take > n {
						take = n
					}
					var decBuf [24]byte
					enc := base64.StdEncoding
					if take%4 != 0 {
						enc = base64.RawStdEncoding
					}
					if dn, derr := enc.Decode(decBuf[:], []byte(msg.Data[:take])); derr == nil && dn > 0 {
						entry.prefixLen += copy(entry.prefix[entry.prefixLen:], decBuf[:dn])
					}
				}
				dec := (n / 4) * 3
				if rem := n % 4; rem > 1 {
					dec += rem - 1
				}
				if n >= 1 && msg.Data[n-1] == '=' {
					dec--
					if n >= 2 && msg.Data[n-2] == '=' {
						dec--
					}
				}
				if dec > 0 {
					total += int64(dec)
				}
			}
		}
		if total > 0 {
			entry.length = total
			entries = append(entries, entry)
			if total > maxBytes {
				maxBytes = total
			}
		}
	}
	return maxBytes, entries
}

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
		for {
			// Since protocol packets have to be parsed for checking stream end,
			// clientConnection have deadline for read to determine the end of stream.
			// The round waits one window from its start for a request.
			start := time.Now()
			deadline := start.Add(quietWindow)
			err := clientConn.SetReadDeadline(deadline)
			if err != nil {
				utils.LogError(logger, err, "failed to set the read deadline for the client conn")
				return
			}
			// first is when the parser read the request's first bytes: the
			// round's start for a round that begins with them (reqBuf), and
			// zero until they come.
			var first time.Time
			if begun {
				first, begun = start, false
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
			var totalRead int64
			var livePrefix [genericPrefixBytes]byte
			livePrefixLen := 0
			for _, b := range genericRequests {
				if livePrefixLen < genericPrefixBytes && len(b) > 0 {
					livePrefixLen += copy(livePrefix[livePrefixLen:], b)
				}
				totalRead += int64(len(b))
			}
			lastProgress := first
			var maxRecorded int64
			var recordedSpecs []recordedGenericEntry
			recordedLoaded := false
			ensureRecorded := func() (int64, []recordedGenericEntry) {
				if !recordedLoaded {
					maxRecorded, recordedSpecs = recordedGenericRequestSpecs(mockDb)
					recordedLoaded = true
				}
				return maxRecorded, recordedSpecs
			}
			canExtend := func(n int64) bool {
				maxB, specs := ensureRecorded()
				if n >= maxB {
					return false
				}
				exact := integrations.ExactServing(mockDb)
				live := livePrefix[:livePrefixLen]
				hasLongerPrefix := false
				for _, e := range specs {
					if e.length == n && (!exact || e.matchesPrefix(live)) {
						return false
					}
					if exact && e.length > n && e.matchesPrefix(live) {
						hasLongerPrefix = true
					}
				}
				if exact && !hasLongerPrefix {
					return false
				}
				return true
			}

			// To read the stream of request packets from the client. The
			// connection's end is its EOF, which ReadBytes returns at the
			// read that gets it.
			ended := false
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
					before = pUtil.UnreadBytes(clientConn)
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
					genericRequests = append(genericRequests, buffer)
					if livePrefixLen < genericPrefixBytes {
						livePrefixLen += copy(livePrefix[livePrefixLen:], buffer)
					}
					totalRead += int64(len(buffer))
					now := time.Now()
					if first.IsZero() {
						first = now
						lastProgress = now
					} else if !looked && !timeout {
						lastProgress = now
					}
				}
				if atEOF {
					logger.Debug("the client closed the generic connection")
					ended = true
					break
				}
				if looked {
					maxB, _ := ensureRecorded()
					if readOn += len(buffer); int64(readOn) >= lookTotal+readOnLimit && totalRead > maxB {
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
						if canExtend(totalRead) {
							// The socket emptied below the largest recorded
							// request (and not at an exact recorded length,
							// e.g. a mid-transfer CFS pause on a multi-MiB
							// write); resume normal window reading so
							// remaining bytes still in flight are not cut off.
							drained, looked, left, lookTotal, readOn = false, false, 0, 0, 0
							now := time.Now()
							lastProgress = now
							deadline = now.Add(quietWindow)
							if err := clientConn.SetReadDeadline(deadline); err != nil {
								utils.LogError(logger, err, "failed to set the read deadline for the client conn")
								return
							}
							continue
						}
						break
					}
					continue
				}
				if looked {
					if took := before - pUtil.UnreadBytes(clientConn); took > 0 {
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
				// A deadline that passed before the request's quiet window did
				// (one window from its first bytes, or from its latest read
				// progress while totalRead can still extend toward a larger
				// recorded Generic request and has not reached an exact
				// recorded length) is not the request's end: the bytes came
				// late in the round, the request spans more than one window
				// (e.g. multi-MiB write under CPU limits), or the parser was
				// held past the deadline while the rest sat in the socket.
				// Extend to the window's end.
				if timeout && !first.IsZero() {
					wantDeadline := first.Add(quietWindow)
					if canExtend(totalRead) {
						wantDeadline = lastProgress.Add(quietWindow)
					}
					if deadline.Before(wantDeadline) {
						deadline = wantDeadline
						if err := clientConn.SetReadDeadline(deadline); err != nil {
							utils.LogError(logger, err, "failed to set the read deadline for the client conn")
							return
						}
						continue
					}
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
				// beyond what the socket held at the look (once past the
				// session's largest recorded Generic request).
				if timeout && !first.IsZero() {
					if unread := pUtil.UnreadBytes(clientConn); unread > 0 {
						if !looked {
							looked, left, lookTotal = true, unread, unread
						}
						deadline = time.Now().Add(quietWindow)
						if err := clientConn.SetReadDeadline(deadline); err != nil {
							utils.LogError(logger, err, "failed to set the read deadline for the client conn")
							return
						}
						continue
					}
				}
				if timeout {
					logger.Debug("the timeout for the client read in generic")
					break
				}
			}

			if len(genericRequests) == 0 {
				if ended {
					logger.Debug("the application closed the generic connection")
					return
				}
				logger.Debug("the generic request buffer is empty")
				continue
			}

			// The request's first read of the round, before the matcher
			// reads the store: a miss's lookup of an exchange made
			// elsewhere is asked of it (notOwnedExchange).
			call := integrations.MarkCallRound(mockDb)
			// The matcher and the miss read the store held to that read's
			// staging (integrations.HoldToRound): once the replay stages
			// another set, the request finds nothing of it to be answered
			// with, nor compared with, and misses saying so.
			db, _ := integrations.HoldToRound(mockDb, call)
			// An exchange one of the open test's own recordings is, byte for
			// byte (extraCall's reading), answered or not, is read with the
			// set's background hidden once the background is about to answer
			// it: no pool or worker recording answers an exchange one more
			// than the test recorded, which then misses as such, its
			// background copy left unspent, even when two of them are made at
			// once. An exchange the test's own recordings answer never asks.
			held := db
			db = integrations.OwnRepeatRead(db, call, func() bool {
				return findExactMatch(ownExchanges.Of(held, sentKey(genericRequests)), genericRequests, true) != -1
			})
			// bestMatchedIndx := 0
			// fuzzy match gives the index for the best matched generic mock
			matched, genericResponses, err := fuzzyMatch(ctx, logger, genericRequests, db)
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
				report := buildGenericMismatchReport(ctx, genericRequests, db, answered)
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
				errCh <- models.NewMockMismatchError(fmt.Errorf("generic: %w", models.ErrNoMockMatched), report)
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

			// Answered: no request is held until the next one is read.
			release()
			holding = false
			// Clear the genericRequests buffer for the next dependency call
			genericRequests = [][]byte{}
			if ended {
				return
			}
			logger.Debug("the genericRequests after the iteration", zap.Int("length", len(genericRequests)))
		}
	}(errCh, genericRequests)

	return pUtil.JoinParser(ctx, errCh)
}
