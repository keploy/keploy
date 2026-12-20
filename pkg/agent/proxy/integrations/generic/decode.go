// Package generic provides functionality for decoding generic dependencies.
package generic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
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

type recordedGenericSpec struct {
	mock   *models.Mock
	length int64
}

// exactMatchChunksFrom compares a recorded Generic mock's wire bytes against
// chunks starting at startOff (assuming bytes [0, startOff) already matched),
// using O(1) piece/base64 seeking via streamGenericMockBytesFrom so repeated
// prefix checks over an append-only stream remain O(N) total. When exactLen is
// true, the recording must end at totalRead; when false, the recording's first
// totalRead bytes must equal chunks.
func exactMatchChunksFrom(m *models.Mock, chunks [][]byte, startOff, totalRead int64, exactLen bool) bool {
	if startOff < 0 || startOff > totalRead {
		return false
	}
	ci, co := 0, 0
	remSkip := startOff
	for ci < len(chunks) && remSkip > 0 {
		clen := int64(len(chunks[ci]))
		if remSkip >= clen {
			remSkip -= clen
			ci++
			continue
		}
		co = int(remSkip)
		remSkip = 0
	}
	if remSkip > 0 {
		return false
	}
	var matched int64
	ok := true
	limit := int64(-1)
	if !exactLen {
		limit = totalRead - startOff
	}
	streamGenericMockBytesFrom(m, false, startOff, limit, func(rec []byte) bool {
		for len(rec) > 0 {
			for ci < len(chunks) && co >= len(chunks[ci]) {
				ci++
				co = 0
			}
			if ci >= len(chunks) {
				ok = false
				return false
			}
			n := min(len(rec), len(chunks[ci])-co)
			if !bytes.Equal(rec[:n], chunks[ci][co:co+n]) {
				ok = false
				return false
			}
			rec = rec[n:]
			co += n
			matched += int64(n)
		}
		return true
	})
	return ok && startOff+matched == totalRead
}

// recordedGenericRequestSpecs returns the largest decoded request byte length
// and per-mock byte lengths among Generic mocks currently in the session store,
// reusing recordedPieceLen without allocating decoded payload buffers.
func recordedGenericRequestSpecs(mockDb integrations.MockMemDb) (int64, []recordedGenericSpec) {
	if mockDb == nil {
		return 0, nil
	}
	//nolint:staticcheck // SA1019: the generic parser reads its pool through GetSessionMocks, matching match.go.
	mocks, err := mockDb.GetSessionMocks()
	if err != nil {
		return 0, nil
	}
	var maxBytes int64
	var specs []recordedGenericSpec
	for _, m := range mocks {
		if m == nil || m.Kind != models.GENERIC {
			continue
		}
		if total, ok := recordedRequestLen(m); ok {
			specs = append(specs, recordedGenericSpec{mock: m, length: total})
			if total > maxBytes {
				maxBytes = total
			}
		}
	}
	return maxBytes, specs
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
			extended := false
			pastInitialWindow := false
			lastReadFull := false
			sawFullRead := false
			var socketProgressLeft int64
			socketProgressCapped := false
			var justifiedMocks *allowedMockSet
			var lookTotal int64
			var totalRead int64
			for _, b := range genericRequests {
				totalRead += int64(len(b))
				if len(b) == pUtil.ReadChunkSize {
					sawFullRead = true
				}
			}
			lastProgress := first
			var maxRecorded int64
			var recordedSpecs []recordedGenericSpec
			recordedLoaded := false
			ensureRecorded := func() (int64, []recordedGenericSpec) {
				if !recordedLoaded {
					maxRecorded, recordedSpecs = recordedGenericRequestSpecs(mockDb)
					recordedLoaded = true
				}
				return maxRecorded, recordedSpecs
			}
			var exactPrefixOff map[*models.Mock]int64
			matchExact := func(m *models.Mock, exactLen bool) bool {
				if exactPrefixOff == nil {
					exactPrefixOff = make(map[*models.Mock]int64)
				}
				verified := exactPrefixOff[m]
				if verified < 0 {
					return false
				}
				if !exactLen && verified >= totalRead {
					return true
				}
				if exactMatchChunksFrom(m, genericRequests, verified, totalRead, exactLen) {
					exactPrefixOff[m] = totalRead
					return true
				}
				if !exactLen {
					exactPrefixOff[m] = -1
				}
				return false
			}
			hasExactFullMatch := func() bool {
				_, specs := ensureRecorded()
				for _, s := range specs {
					if s.length == totalRead && matchExact(s.mock, true) {
						return true
					}
				}
				return false
			}
			hasExactPrefixCovering := func(targetLen int64) bool {
				_, specs := ensureRecorded()
				for _, s := range specs {
					if s.length >= targetLen && matchExact(s.mock, false) {
						return true
					}
				}
				return false
			}
			hasExactTargetLen := func(targetLen int64) bool {
				_, specs := ensureRecorded()
				for _, s := range specs {
					if s.length == targetLen && matchExact(s.mock, false) {
						return true
					}
				}
				return false
			}
			recordJustifying := func(just []*models.Mock) bool {
				if len(just) == 0 {
					return false
				}
				if justifiedMocks == nil {
					justifiedMocks = newAllowedMockSet(just)
					return true
				}
				return justifiedMocks.intersect(just)
			}
			nextExtendedReadCap := func() int64 {
				if !extended {
					return 0
				}
				_, specs := ensureRecorded()
				var minNeed int64
				for _, s := range specs {
					if s.length <= totalRead {
						continue
					}
					if justifiedMocks != nil && !justifiedMocks.contains(s.mock) {
						continue
					}
					need := s.length - totalRead
					if minNeed == 0 || need < minNeed {
						minNeed = need
					}
				}
				if minNeed > 0 && minNeed < pUtil.ReadChunkSize {
					return minNeed
				}
				return 0
			}
			var unreadBeforeSketch int64
			var sampledUnreadBeforeSketch bool
			canExtend := func() (bool, []*models.Mock) {
				maxB, specs := ensureRecorded()
				if totalRead >= maxB {
					return false, nil
				}
				if integrations.ExactServing(mockDb) {
					var justifying []*models.Mock
					for _, s := range specs {
						if s.length == totalRead && matchExact(s.mock, true) {
							return false, nil
						}
						if s.length > totalRead && matchExact(s.mock, false) {
							justifying = append(justifying, s.mock)
						}
					}
					return len(justifying) > 0, justifying
				}
				// Default fuzzy serving: a whole match (exact equal-length OR
				// findBinaryMatch plain-Jaccard whole match at
				// binaryMatchThreshold(mock), 0.9 filtered / 0.4 unfiltered,
				// zero length weighting) ALWAYS stops before any prefix
				// extension. Only recordings whose prefix justifies extending
				// are returned so an extended request can never be answered by
				// an unrelated pipelined recording.
				var exactLonger []*models.Mock
				var exactLongerSet map[*models.Mock]bool
				hasAnyBinary := false
				for _, s := range specs {
					if s.length == totalRead && matchExact(s.mock, true) {
						return false, nil
					}
					if s.length > totalRead && matchExact(s.mock, false) {
						exactLonger = append(exactLonger, s.mock)
						if exactLongerSet == nil {
							exactLongerSet = make(map[*models.Mock]bool)
						}
						exactLongerSet[s.mock] = true
					}
					if !hasAnyBinary && mockHasBinaryRequest(s.mock) {
						hasAnyBinary = true
					}
				}
				if totalRead < 3 || !hasAnyBinary {
					if len(exactLonger) > 0 {
						return true, exactLonger
					}
					return false, nil
				}
				// Evaluate binary mocks in ascending |s.length - totalRead|
				// order so matching-size mocks short-circuit before distant
				// huge mocks, without any length-ratio gate or heuristic.
				order := make([]int, 0, len(specs))
				for i, s := range specs {
					if mockHasBinaryRequest(s.mock) {
						order = append(order, i)
					}
				}
				slices.SortFunc(order, func(a, b int) int {
					da := specs[a].length - totalRead
					if da < 0 {
						da = -da
					}
					db := specs[b].length - totalRead
					if db < 0 {
						db = -db
					}
					if da < db {
						return -1
					}
					if da > db {
						return 1
					}
					return a - b
				})
				k := util.AdaptiveK(int(totalRead), 3, 8, 5)
				liveSketch := newShingleSketch(k)
				for _, chunk := range genericRequests {
					liveSketch.write(chunk)
				}
				liveSketch.compact()
				mSketch := newShingleSketch(k)
				bestWhole := 0.0
				bestLongerPrefix := 0.0
				var prefixJustifying []*models.Mock
				for _, idx := range order {
					s := specs[idx]
					if (pastInitialWindow || (sawFullRead && totalRead-s.length >= pUtil.ReadChunkSize)) && s.length < totalRead {
						// Past the initial quiet window, or during a bulk
						// stream (at least one full 32 KiB read) already at
						// least one full read chunk past s.length, recordings
						// shorter than totalRead must not trigger a false
						// whole-match stop ahead of a matching longer
						// recording.
						continue
					}
					if exactLongerSet[s.mock] && sawFullRead && s.length-totalRead >= pUtil.ReadChunkSize {
						// An exact byte-for-byte prefix of a longer recording
						// during a bulk stream that is still missing at least
						// one full read chunk must not self-stop via orderless
						// shingle Jaccard (e.g. periodic payloads).
						continue
					}
					needPrefix := s.length > totalRead
					matchedWhole, wholeSim, prefixSim := evaluateBinaryMatchWholeAndPrefix(s.mock, liveSketch, mSketch, totalRead, needPrefix)
					if matchedWhole {
						return false, nil
					}
					if wholeSim > bestWhole {
						bestWhole = wholeSim
					}
					if needPrefix && prefixSim > binaryMatchThreshold(s.mock) {
						prefixJustifying = append(prefixJustifying, s.mock)
						if prefixSim > bestLongerPrefix {
							bestLongerPrefix = prefixSim
						}
					}
				}
				if len(exactLonger) > 0 {
					return true, exactLonger
				}
				if bestLongerPrefix > bestWhole {
					return true, prefixJustifying
				}
				return false, nil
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
				var reader io.Reader = clientConn
				var capBytes int64
				if socketProgressCapped && socketProgressLeft > 0 && socketProgressLeft < pUtil.ReadChunkSize {
					capBytes = socketProgressLeft
				}
				if extCap := nextExtendedReadCap(); extCap > 0 && (capBytes == 0 || extCap < capBytes) {
					capBytes = extCap
				}
				if capBytes > 0 {
					reader = io.LimitReader(clientConn, capBytes)
				}
				buffer, err := pUtil.ReadBytes(ctx, logger, reader)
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
					now := time.Now()
					if !holding {
						release, holding = integrations.HoldRequest(ctx), true
					}
					genericRequests = append(genericRequests, buffer)
					totalRead += int64(len(buffer))
					lastReadFull = len(buffer) == pUtil.ReadChunkSize
					if lastReadFull {
						sawFullRead = true
					}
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
				// Once extended or draining socket progress, stop immediately
				// on the read that reaches an exact recorded request length so
				// a pipelined next request arriving shortly after is never
				// merged into this request.
				if len(buffer) > 0 && (extended || socketProgressLeft > 0) && hasExactFullMatch() {
					break
				}
				if len(buffer) > 0 && socketProgressLeft > 0 {
					socketProgressLeft -= int64(len(buffer))
					if socketProgressLeft > 0 && len(buffer) < pUtil.ReadChunkSize {
						// Short read (e.g. TLS record or final TCP tail): cap
						// socketProgressLeft down to what remains unread on the
						// socket so TLS record framing overhead never stalls on
						// an empty socket and never expands into a newly arrived
						// pipelined request.
						socketProgressCapped = true
						if unread := pUtil.UnreadBytes(clientConn); unread < socketProgressLeft {
							socketProgressLeft = unread
						}
					}
					if socketProgressLeft <= 0 {
						socketProgressLeft = 0
						socketProgressCapped = false
						maxB, _ := ensureRecorded()
						if totalRead >= maxB || hasExactFullMatch() {
							break
						}
						if unread := pUtil.UnreadBytes(clientConn); unread > 0 && (lastReadFull || hasExactPrefixCovering(totalRead+unread)) {
							socketProgressLeft = unread
							socketProgressCapped = unread < pUtil.ReadChunkSize
							now := time.Now()
							lastProgress = now
							deadline = now.Add(quietWindow)
							if err := clientConn.SetReadDeadline(deadline); err != nil {
								utils.LogError(logger, err, "failed to set the read deadline for the client conn")
								return
							}
						} else {
							if ok, just := canExtend(); ok && recordJustifying(just) {
								extended = true
								now := time.Now()
								lastProgress = now
								deadline = now.Add(quietWindow)
								if err := clientConn.SetReadDeadline(deadline); err != nil {
									utils.LogError(logger, err, "failed to set the read deadline for the client conn")
									return
								}
							} else {
								// The socket holds nothing unread now and
								// content does not justify extending; drain
								// any bytes held in layers above the socket
								// (TLS / buffered reader) without waiting,
								// then stop on drained timeout.
								drained = true
								if err := clientConn.SetReadDeadline(time.Unix(1, 0)); err != nil {
									utils.LogError(logger, err, "failed to set the read deadline for the client conn")
									return
								}
							}
						}
					}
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
						maxB, _ := ensureRecorded()
						if totalRead < maxB && !hasExactFullMatch() {
							if ok, just := canExtend(); ok && recordJustifying(just) {
								extended = true
								pastInitialWindow = true
								if unread := pUtil.UnreadBytes(clientConn); unread > 0 && (lastReadFull || hasExactPrefixCovering(totalRead+unread)) {
									// Sender refilled the socket while we drained
									// left and the bytes read so far still justify
									// a longer recording (not a whole match): keep
									// draining what is already queued on the socket.
									drained, looked, left = false, true, unread
									deadline = time.Now().Add(quietWindow)
									if err := clientConn.SetReadDeadline(deadline); err != nil {
										utils.LogError(logger, err, "failed to set the read deadline for the client conn")
										return
									}
									continue
								}
								// The socket emptied (or holds non-exact unread bytes
								// after a short read) while all bytes read so far
								// still match a longer recording's prefix without
								// matching any recording whole (e.g. a mid-transfer
								// pause on a multi-MiB write); resume normal window
								// reading bounded to the justifying recordings.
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
				// progress while the socket still has unread bytes or live
				// bytes justify a longer recording's prefix without matching
				// any recording whole) is not the request's end.
				if timeout && !first.IsZero() {
					if !looked {
						if wantDeadline := first.Add(quietWindow); deadline.Before(wantDeadline) {
							deadline = wantDeadline
							if err := clientConn.SetReadDeadline(deadline); err != nil {
								utils.LogError(logger, err, "failed to set the read deadline for the client conn")
								return
							}
							continue
						}
						unreadBeforeSketch, sampledUnreadBeforeSketch = 0, false
						if deadline.Before(lastProgress.Add(quietWindow)) {
							maxB, _ := ensureRecorded()
							if extended && totalRead < maxB && !hasExactFullMatch() {
								// Already extending toward a justified longer
								// recording and bytes arrived less than
								// quietWindow ago: wait out the remaining
								// quietWindow from lastProgress so a paced
								// stream is not cut off mid-flight while still
								// stopping after one full quietWindow of
								// silence.
								deadline = lastProgress.Add(quietWindow)
								if err := clientConn.SetReadDeadline(deadline); err != nil {
									utils.LogError(logger, err, "failed to set the read deadline for the client conn")
									return
								}
								continue
							}
							if lastReadFull && totalRead < maxB && !hasExactFullMatch() {
								// Active bulk stream saturating full read
								// chunks: if bytes are already queued on the
								// socket right now, continue draining on
								// socket progress without entering look mode
								// or content-based cutoffs.
								if unread := pUtil.UnreadBytes(clientConn); unread > 0 {
									socketProgressLeft = unread
									socketProgressCapped = unread < pUtil.ReadChunkSize
									pastInitialWindow = true
									deadline = time.Now().Add(quietWindow)
									if err := clientConn.SetReadDeadline(deadline); err != nil {
										utils.LogError(logger, err, "failed to set the read deadline for the client conn")
										return
									}
									continue
								}
								// Socket is empty now; pin unreadBeforeSketch=0
								// so pipelined bytes arriving while canExtend
								// sketches are never mistaken for pre-existing
								// socket backlog.
								unreadBeforeSketch, sampledUnreadBeforeSketch = 0, true
							}
							if !sampledUnreadBeforeSketch {
								unreadBeforeSketch, sampledUnreadBeforeSketch = pUtil.UnreadBytes(clientConn), true
							}
							if ok, just := canExtend(); ok && recordJustifying(just) {
								extended = true
								deadline = time.Now().Add(quietWindow)
								pastInitialWindow = true
								if err := clientConn.SetReadDeadline(deadline); err != nil {
									utils.LogError(logger, err, "failed to set the read deadline for the client conn")
									return
								}
								continue
							}
							if !lastReadFull && (totalRead < maxB || hasExactFullMatch()) {
								// Short/discrete reads whose content either
								// already matches a recorded request whole or
								// does not match any longer recording's prefix:
								// only fall through to look mode if the bytes
								// already unread before sketching finish an
								// exact recorded request length (e.g. a parser
								// held past its window at N-1 bytes); otherwise
								// stop here rather than merging a pipelined
								// next request.
								if hasExactFullMatch() || unreadBeforeSketch <= 0 || !hasExactTargetLen(totalRead+unreadBeforeSketch) {
									break
								}
							}
						}
						unread := unreadBeforeSketch
						if !sampledUnreadBeforeSketch || unreadBeforeSketch > 0 {
							unread = pUtil.UnreadBytes(clientConn)
						}
						if unread > 0 {
							looked, left, lookTotal = true, unread, unread
							socketProgressLeft = 0
							socketProgressCapped = false
							deadline = time.Now().Add(quietWindow)
							if err := clientConn.SetReadDeadline(deadline); err != nil {
								utils.LogError(logger, err, "failed to set the read deadline for the client conn")
								return
							}
							continue
						}
					} else if unread := pUtil.UnreadBytes(clientConn); unread > 0 {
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
			// fuzzy match gives the index for the best matched generic mock.
			// Once the quiet window was extended, restrict matching to the
			// prefix-justifying mocks and allow fuzzy matching ONLY for
			// recordings whose length was not exceeded (past a recording's
			// length, only an exact match may answer; otherwise miss honestly).
			allowedForMatch := justifiedMocks
			if extended {
				if allowedForMatch == nil {
					allowedForMatch = &allowedMockSet{}
				}
				allowedForMatch.fuzzyWithinLen = true
			}
			matched, genericResponses, err := fuzzyMatchAllowed(ctx, logger, genericRequests, db, allowedForMatch)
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
