// Package generic provides functionality for decoding generic dependencies.
package generic

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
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

// maxSketchShingles bounds the in-memory shingle sketch used when deciding
// whether a live request can still extend toward a longer recorded Generic
// mock. Up to 512 distinct shingles are tracked exactly so Jaccard matches
// util.JaccardSimilarity bit-for-bit on small payloads; larger payloads stay
// O(K) in memory (~16 KiB) and sub-millisecond even under -race via Bottom-K
// MinHash over all streamed bytes.
const maxSketchShingles = 512

type recordedGenericSpec struct {
	mock   *models.Mock
	length int64
}

func mix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

type shingleSketch struct {
	k    int
	mask uint64
	seen int
	win  uint64
	buf  []uint64
	maxH uint64
	full bool
}

func newShingleSketch(k int) *shingleSketch {
	var mask uint64
	if k >= 8 {
		mask = ^uint64(0)
	} else {
		mask = (uint64(1) << (k * 8)) - 1
	}
	return &shingleSketch{
		k:    k,
		mask: mask,
		buf:  make([]uint64, 0, maxSketchShingles*2),
		maxH: math.MaxUint64,
	}
}

func (s *shingleSketch) reset() {
	s.buf = s.buf[:0]
	s.maxH = math.MaxUint64
	s.full = false
	s.seen = 0
	s.win = 0
}

func (s *shingleSketch) compact() {
	if len(s.buf) <= 1 {
		return
	}
	slices.Sort(s.buf)
	n := 0
	for _, v := range s.buf {
		if n == 0 || v != s.buf[n-1] {
			s.buf[n] = v
			n++
		}
	}
	if n > maxSketchShingles {
		s.full = true
		n = maxSketchShingles
		s.maxH = s.buf[n-1]
	}
	s.buf = s.buf[:n]
}

func (s *shingleSketch) write(p []byte) {
	win := s.win
	seen := s.seen
	k := s.k
	mask := s.mask
	full := s.full
	maxH := s.maxH
	buf := s.buf
	const capLimit = maxSketchShingles * 2
	for _, b := range p {
		win = (win << 8) | uint64(b)
		seen++
		if seen < k {
			continue
		}
		h := mix64(win & mask)
		if full && h >= maxH {
			continue
		}
		buf = append(buf, h)
		if len(buf) == capLimit {
			s.buf = buf
			s.full = full
			s.maxH = maxH
			s.compact()
			buf = s.buf
			full = s.full
			maxH = s.maxH
		}
	}
	s.win = win
	s.seen = seen
	s.buf = buf
	s.full = full
	s.maxH = maxH
}

func sketchJaccard(a, b *shingleSketch) float64 {
	a.compact()
	b.compact()
	if len(a.buf) == 0 || len(b.buf) == 0 {
		return 0
	}
	limit := min(a.maxH, b.maxH)
	sa, sb := a.buf, b.buf
	i, j := 0, 0
	inter, union := 0, 0
	for i < len(sa) && sa[i] <= limit && j < len(sb) && sb[j] <= limit {
		if sa[i] == sb[j] {
			inter++
			union++
			i++
			j++
		} else if sa[i] < sb[j] {
			union++
			i++
		} else {
			union++
			j++
		}
	}
	for i < len(sa) && sa[i] <= limit {
		union++
		i++
	}
	for j < len(sb) && sb[j] <= limit {
		union++
		j++
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// streamRecordedBytes streams a recorded Generic mock's decoded request bytes
// in stack-sized chunks without allocating a full decoded payload buffer. If
// limit >= 0, streaming stops once limit bytes have been emitted. Returning
// false from fn stops streaming early.
func streamRecordedBytes(m *models.Mock, skipNoisy bool, limit int64, fn func(chunk []byte) bool) {
	var nc *util.NoiseChecker
	if skipNoisy && len(m.Noise) > 0 {
		nc = util.NewNoiseChecker(m.Noise)
	}
	var strBuf [4096]byte
	var b64In [4096]byte
	var decBuf [3072]byte
	var emitted int64
	emit := func(b []byte) bool {
		if len(b) == 0 {
			return true
		}
		if limit >= 0 {
			rem := limit - emitted
			if rem <= 0 {
				return false
			}
			if int64(len(b)) > rem {
				b = b[:rem]
			}
		}
		emitted += int64(len(b))
		return fn(b)
	}
	for _, p := range m.Spec.GenericRequests {
		for _, msg := range p.Message {
			if nc != nil && nc.IsNoisy(msg.Data) {
				continue
			}
			if msg.Type == models.String {
				for off := 0; off < len(msg.Data); {
					n := copy(strBuf[:], msg.Data[off:])
					off += n
					if !emit(strBuf[:n]) {
						return
					}
					if limit >= 0 && emitted >= limit {
						return
					}
				}
				continue
			}
			data := msg.Data
			for off := 0; off < len(data); {
				take := min(len(b64In), len(data)-off)
				if take < len(data)-off {
					take -= take % 4
				}
				if take == 0 {
					break
				}
				copy(b64In[:take], data[off:off+take])
				off += take
				enc := base64.StdEncoding
				if take%4 != 0 {
					enc = base64.RawStdEncoding
				}
				dn, err := enc.Decode(decBuf[:], b64In[:take])
				if err != nil {
					return
				}
				if !emit(decBuf[:dn]) {
					return
				}
				if limit >= 0 && emitted >= limit {
					return
				}
			}
		}
	}
}

// exactMatchChunks compares a recorded Generic mock's wire bytes against chunks
// streaming without allocating decoded buffers. When exactLen is true, the
// recording must end at totalRead; when false, the recording's first totalRead
// bytes must equal chunks.
func exactMatchChunks(m *models.Mock, chunks [][]byte, totalRead int64, exactLen bool) bool {
	ci, co := 0, 0
	var matched int64
	ok := true
	limit := int64(-1)
	if !exactLen {
		limit = totalRead
	}
	streamRecordedBytes(m, false, limit, func(rec []byte) bool {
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
	return ok && matched == totalRead
}

// recordedGenericRequestSpecs returns the largest decoded request byte length
// and per-mock byte lengths among Generic mocks currently in the session store,
// without allocating decoded payload buffers.
func recordedGenericRequestSpecs(mockDb integrations.MockMemDb) (int64, []recordedGenericSpec) {
	if mockDb == nil {
		return 0, nil
	}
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
		var total int64
		for _, p := range m.Spec.GenericRequests {
			for _, msg := range p.Message {
				if msg.Type == models.String {
					total += int64(len(msg.Data))
					continue
				}
				n := len(msg.Data)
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
			var lookTotal int64
			var totalRead int64
			for _, b := range genericRequests {
				totalRead += int64(len(b))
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
			var unreadBeforeSketch int64
			var sampledUnreadBeforeSketch bool
			canExtend := func(sampleUnread bool) bool {
				maxB, specs := ensureRecorded()
				if totalRead >= maxB {
					return false
				}
				if integrations.ExactServing(mockDb) {
					hasLongerExact := false
					for _, s := range specs {
						if s.length == totalRead && exactMatchChunks(s.mock, genericRequests, totalRead, true) {
							return false
						}
						if s.length > totalRead && exactMatchChunks(s.mock, genericRequests, totalRead, false) {
							hasLongerExact = true
						}
					}
					return hasLongerExact
				}
				// Default fuzzy serving: extend only while all bytes read so
				// far look more like a longer recording's prefix than like any
				// recording whole (reusing the generic matcher's k-shingle
				// Jaccard similarity, compared streaming without allocating
				// decoded payload buffers). Once a recording already matches
				// whole under the matcher's filtered threshold, do not treat
				// that same recording as still incomplete.
				if totalRead < 3 {
					hasLonger := false
					for _, s := range specs {
						if s.length == totalRead && exactMatchChunks(s.mock, genericRequests, totalRead, true) {
							return false
						}
						if s.length > totalRead && exactMatchChunks(s.mock, genericRequests, totalRead, false) {
							hasLonger = true
						}
					}
					return hasLonger
				}
				// Fast exact paths: if an equal-length recording already
				// matches live byte-for-byte, stop immediately; if no
				// recording has length close enough to match live whole
				// (> filteredBinaryMatchThreshold) and a longer recording's
				// prefix matches live byte-for-byte (simPrefix == 1.0 > any
				// possible wholeScore <= 0.9), extend without building
				// shingle sketches.
				hasNearLength := false
				for _, s := range specs {
					if s.length == totalRead && exactMatchChunks(s.mock, genericRequests, totalRead, true) {
						return false
					}
					if float64(min(totalRead, s.length))/float64(max(totalRead, s.length)) > filteredBinaryMatchThreshold {
						hasNearLength = true
					}
				}
				if !hasNearLength {
					for _, s := range specs {
						if s.length > totalRead && exactMatchChunks(s.mock, genericRequests, totalRead, false) {
							return true
						}
					}
				}
				// Snapshot socket backlog before running the streaming shingle
				// sketch so a pipelined next request arriving during sketch
				// computation is never folded into this request if canExtend
				// returns false.
				if sampleUnread {
					unreadBeforeSketch = pUtil.UnreadBytes(clientConn)
					sampledUnreadBeforeSketch = true
				}
				// Check near-length recordings first so a live request that
				// already matches some recording whole short-circuits in O(1)
				// mocks regardless of mock order in the session store.
				k := util.AdaptiveK(int(totalRead), 3, 8, 5)
				liveSketch := newShingleSketch(k)
				for _, chunk := range genericRequests {
					liveSketch.write(chunk)
				}
				mSketch := newShingleSketch(k)
				bestWhole := 0.0
				bestLongerPrefix := 0.0
				if hasNearLength {
					for _, s := range specs {
						ratio := float64(min(totalRead, s.length)) / float64(max(totalRead, s.length))
						if ratio <= filteredBinaryMatchThreshold {
							continue
						}
						mSketch.reset()
						var streamed int64
						var simPrefix float64
						prefixChecked := false
						streamRecordedBytes(s.mock, true, -1, func(chunk []byte) bool {
							if s.length > totalRead && !prefixChecked && streamed+int64(len(chunk)) >= totalRead {
								need := int(totalRead - streamed)
								if need > 0 {
									mSketch.write(chunk[:need])
								}
								simPrefix = sketchJaccard(liveSketch, mSketch)
								prefixChecked = true
								if need < len(chunk) {
									mSketch.write(chunk[need:])
								}
							} else {
								mSketch.write(chunk)
							}
							streamed += int64(len(chunk))
							return true
						})
						wholeScore := sketchJaccard(liveSketch, mSketch) * ratio
						if wholeScore > filteredBinaryMatchThreshold {
							return false
						}
						if wholeScore > bestWhole {
							bestWhole = wholeScore
						}
						if prefixChecked && simPrefix > bestLongerPrefix {
							bestLongerPrefix = simPrefix
						}
					}
				}
				for _, s := range specs {
					ratio := float64(min(totalRead, s.length)) / float64(max(totalRead, s.length))
					if ratio > filteredBinaryMatchThreshold {
						continue
					}
					if s.length <= totalRead {
						if ratio <= bestWhole {
							continue
						}
						mSketch.reset()
						streamRecordedBytes(s.mock, true, -1, func(chunk []byte) bool {
							mSketch.write(chunk)
							return true
						})
						wholeScore := sketchJaccard(liveSketch, mSketch) * ratio
						if wholeScore > bestWhole {
							bestWhole = wholeScore
						}
						continue
					}
					// Strict O(totalRead) bound: when ratio <= 0.9, wholeScore
					// cannot exceed ratio (<= 0.9), so only the first totalRead
					// bytes are ever streamed for prefix similarity — never the
					// remaining tail of a multi-MiB unrelated mock.
					mSketch.reset()
					var streamed int64
					streamRecordedBytes(s.mock, true, totalRead, func(chunk []byte) bool {
						mSketch.write(chunk)
						streamed += int64(len(chunk))
						return true
					})
					if streamed >= totalRead {
						if simPrefix := sketchJaccard(liveSketch, mSketch); simPrefix > bestLongerPrefix {
							bestLongerPrefix = simPrefix
						}
					}
				}
				return bestLongerPrefix > bestWhole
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
						if canExtend(false) {
							// The socket emptied while all bytes read so far
							// still match a longer recording's prefix better
							// than any recording whole (e.g. a mid-transfer
							// CFS pause on a multi-MiB write); resume normal
							// window reading so remaining bytes still in flight
							// are not cut off.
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
							checkStart := time.Now()
							if canExtend(true) {
								deadline = lastProgress.Add(quietWindow + time.Since(checkStart))
								if err := clientConn.SetReadDeadline(deadline); err != nil {
									utils.LogError(logger, err, "failed to set the read deadline for the client conn")
									return
								}
								continue
							}
						}
						unread := unreadBeforeSketch
						if !sampledUnreadBeforeSketch || unreadBeforeSketch > 0 {
							unread = pUtil.UnreadBytes(clientConn)
						}
						if unread > 0 {
							looked, left, lookTotal = true, unread, unread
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
