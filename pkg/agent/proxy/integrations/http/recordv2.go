package http

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// oversizedHeaderWarns rate-limits oversized HTTP/1 header warnings across
// connections so a burst of connections hitting KEPLOY_HTTP_MAX_HEADER_BYTES
// logs one WARN with a held-back count and next step instead of one per
// connection (matching supervisor.ErrReported).
var oversizedHeaderWarns = supervisor.NewWarnLimiters(30 * time.Second)

// warnOversizedHeader reports an oversized HTTP/1 header stop under the
// supervisor.ErrReported contract: Debug while the recording is stopping,
// otherwise rate-limited at WARN across connections with a held-back count
// and next_step (held-back occurrences are logged at Debug).
func warnOversizedHeader(logger *zap.Logger, sess *supervisor.Session, msg string, err error) {
	warnOversizedHeaderWith(logger, sess, oversizedHeaderWarns, msg, err)
}

func warnOversizedHeaderWith(logger *zap.Logger, sess *supervisor.Session, lim *supervisor.WarnLimiters, msg string, err error) {
	if logger == nil {
		return
	}
	limit := pUtil.MaxHTTPHeaderBytes()
	if sess != nil && sess.RecordingStopping() {
		logger.Debug(msg, zap.Error(err), zap.Int("limit_bytes", limit), zap.Bool("recordingStopping", true))
		return
	}
	fields := []zap.Field{zap.Error(err), zap.Int("limit_bytes", limit)}
	if lim != nil {
		ok, held := lim.Allow(msg)
		if !ok {
			logger.Debug(msg, fields...)
			return
		}
		if held > 0 {
			fields = append(fields, zap.Uint64("sameWarningsHeldBack", held))
		}
	}
	fields = append(fields, zap.String("next_step", fmt.Sprintf("live traffic is forwarded unchanged; later HTTP/1 exchanges on this connection are not recorded. Raise KEPLOY_HTTP_MAX_HEADER_BYTES above %d bytes if this application legitimately sends larger HTTP/1 headers.", limit)))
	logger.Warn(msg, fields...)
}

// recordV2 is the FakeConn-based record path. The relay owns and writes the
// real sockets; recordV2 only observes the teed chunks via sess.ClientStream
// / sess.DestStream and emits mocks with timestamps derived from the chunks'
// ReadAt / WrittenAt fields (never from time.Now()).
//
// The mock payload (headers, body, metadata, URL, method, status) is
// constructed identically to the legacy path via buildHTTPMock, so
// mock.Spec.HTTPReq / HTTPResp are byte-equivalent between the two paths
// for the same input traffic. Delivery differs: V2 goes through
// sess.EmitMock (which runs the post-record hook chain and respects the
// incomplete-mock gate) rather than the syncMock / mocks channel shim
// the legacy path uses.
//
// recordV2 loops over request/response pairs for HTTP/1.1 keepalive /
// pipelining. Each request starts where Session.NextRequest finds it, so its
// response is what the server sent after the request was captured: server
// bytes captured before it (the answer to a request in flight when the capture
// began or the agent restarted, a 408 the server sent on its own) are never
// paired with it, and NextRequest says which of them it reports: it ends
// with Session.EndExchanges, however it ends, so they are reported though it
// never reads the server's stream past them. It exits
// cleanly on either stream reaching EOF or Close, not on ctx cancellation
// (at the recording's stop it reads on to its streams' end, and records what
// its capture holds whole), or on a malformed-HTTP decode error (the error is
// returned, and the supervisor falls through to passthrough). An exchange
// it stops on and cannot record (a request or response that does not
// decode, a mock that cannot be built) is reported first, as every parser
// reports the exchange it stops on (Session.ReportStoppedOn). A request the
// server's stream ends without answering is not: with no response there is
// no mock to lose.
func (h *HTTP) recordV2(ctx context.Context, sess *supervisor.Session) error {
	if sess == nil {
		return errors.New("recordV2: nil supervisor session")
	}
	ctx = supervisor.InheritBodySpillOpener(ctx, sess.Ctx)
	defer sess.EndExchanges()
	logger := sess.Logger
	if logger == nil {
		logger = h.Logger
	}

	destPort := destPortFromAddr(sess.DestStream)

	// watchdogSuspended latches once this connection's watchdog has been
	// disarmed for a poll lane, so we don't re-parse and re-match every
	// subsequent request on a keep-alive poll-poll-poll connection.
	watchdogSuspended := false
	// exchanges counts the requests read on this connection, so the
	// upstream's end before any answer is recorded on its first one only
	// (noAnswerFault).
	exchanges := 0
	var (
		openAtStopKey     any
		openAtStopPerConn bool
		openAtStopSkipped int
		pendingRefused    *refusedExpectBodyFraming
		activeOpen        *openCallTracker
		activeRespSpill   *respSpillState
		pendingConfirm    *pendingRealignEmit
		gap               http1GapState
	)
	fallbackDest := fallbackDestForSession(sess)
	emitConfirmed := func(p *pendingRealignEmit, notifyResynced bool) {
		if p == nil {
			return
		}
		if p.mock != nil {
			if p.mock.Spec.Fault != nil {
				noteFaultRecorded(logger, p.mock)
			}
			integrations.CallServed(ctx)
			if emitV2(sess, logger, p.mock) {
				p.final.recordOne.giveBack()
			}
		} else {
			sess.MarkMockComplete()
			sess.MockHeld()
		}
		if notifyResynced {
			sess.NotifyResynced()
		}
	}
	confirmPendingOnClientEOF := func(p *pendingRealignEmit) error {
		if p == nil {
			return nil
		}
		if _, ch := sess.EndedAtHole(fakeconn.FromClient); ch {
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: p.reqTs, ResTimestampMock: p.resTs},
			}, p.exchName, errHTTP1ClientGap.Error())
			sess.ReportStoppedOnNamed(models.HTTP, time.Now(), "", "http capture hole: "+errHTTP1ClientGap.Error())
			utils.LogError(logger, errHTTP1ClientGap, "V2 HTTP record: client stream ended at capture hole before re-aligned exchange was confirmed; failing closed")
			return errHTTP1ClientGap
		}
		if destHasUnreadBytes(sess.DestStream) {
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: p.reqTs, ResTimestampMock: p.resTs},
			}, p.exchName, errHTTP1ResyncUnordered.Error())
			sess.ReportStoppedOnNamed(models.HTTP, time.Now(), "", errHTTP1ResyncUnordered.Error())
			utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: leftover unread server bytes at client EOF before re-aligned exchange was confirmed; failing closed")
			return errHTTP1ResyncUnordered
		}
		if _, dh := sess.EndedAtHole(fakeconn.FromDest); dh {
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: p.reqTs, ResTimestampMock: p.resTs},
			}, p.exchName, errHTTP1ResyncUnordered.Error())
			sess.ReportStoppedOnNamed(models.HTTP, time.Now(), "", errHTTP1ResyncUnordered.Error())
			utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: dest stream ended at capture hole before re-aligned exchange was confirmed; failing closed")
			return errHTTP1ResyncUnordered
		}
		emitConfirmed(p, true)
		return nil
	}
	defer func() {
		if activeOpen != nil {
			activeOpen.close()
			activeOpen = nil
		}
		activeRespSpill.close()
		if pendingConfirm != nil {
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
			}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
			pendingConfirm = nil
		}
		h.finishOpenAtStopSession(openAtStopKey, openAtStopPerConn, logger, openAtStopSkipped)
	}()

	// The loop does not end on the context's end. The recording's stop ends
	// it (and the supervisor's abort, which closes the streams), and a
	// parser behind its capture then still holds what the relay captured
	// before the stop: every exchange whole in it is recorded, and the one
	// the stop cut is ended by its stream as anywhere else. The streams end
	// the loop: the relay ends them at its teardown, which the recording's
	// stop begins, once it has handed on what it captured (io.EOF), and the
	// abort closes them (fakeconn.ErrClosed once what they hold is read), so
	// no read waits on the network once the context has ended. A loop that
	// returned on the context's end lost those exchanges with nothing
	// recording, leaving out or reporting them.
	for {
		// If the previous exchange was an Expect: 100-continue refusal, drain
		// any body the client sent anyway (e.g. Apache HttpClient 5
		// terminateRequest or curl --keep-sending-on-error) before reading
		// EOF or the next request head.
		var (
			firstChunk fakeconn.Chunk
			finalReq   []byte
			err        error
		)
		if pendingRefused != nil {
			carry, carriedFirst, hasCarried, derr := drainPendingRefusedBodyV2Gap(sess.ClientStream, *pendingRefused, &gap)
			pendingRefused = nil
			if derr != nil {
				if errors.Is(derr, io.EOF) || errors.Is(derr, fakeconn.ErrClosed) {
					cerr := confirmPendingOnClientEOF(pendingConfirm)
					pendingConfirm = nil
					if cerr != nil {
						return cerr
					}
					logger.Debug("V2 HTTP record: client stream ended after 100-continue refusal", zap.Error(derr))
					return nil
				}
				if errors.Is(derr, errHTTP1ClientGap) {
					if pendingConfirm != nil {
						sess.ReportLeftOutNamed(&models.Mock{
							Kind: models.HTTP,
							Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
						}, pendingConfirm.exchName, errHTTP1ClientGap.Error())
						pendingConfirm = nil
					}
					sess.ReportStoppedOnNamed(models.HTTP, time.Now(), "", "http capture hole: "+derr.Error())
					utils.LogError(logger, derr, "V2 HTTP record: capture hole on client request stream during post-refusal drain; failing closed")
					return derr
				}
				derr = utils.WithholdInput(derr)
				sess.ReportStoppedOnNamed(models.HTTP, time.Now(), "", "http decode error: post-refusal body drain failed: "+derr.Error())
				utils.LogError(logger, derr, "V2 HTTP record: failed to drain post-refusal body")
				return derr
			}
			if hasCarried {
				firstChunk = carriedFirst
				finalReq = carry
				if firstChunk.ConnSeq != 0 {
					sess.FloorAt(firstChunk.ConnSeq)
				}
			} else {
				firstChunk, err = nextRequestV2(sess, &gap)
			}
		} else {
			// --- Request side ---------------------------------------------
			//
			// The ReadAt of the chunk the request starts in is the request
			// arrival timestamp. It is shown, not taken: readRequestV2 takes the
			// request's bytes of it, so a request that starts partway through a
			// chunk, after the request before it, carries that chunk's time.
			firstChunk, err = nextRequestV2(sess, &gap)
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
				cerr := confirmPendingOnClientEOF(pendingConfirm)
				pendingConfirm = nil
				if cerr != nil {
					return cerr
				}
				logger.Debug("V2 HTTP record: client stream ended at start of request", zap.Error(err))
				return nil
			}
			if errors.Is(err, errHTTP1ClientGap) {
				if pendingConfirm != nil {
					sess.ReportLeftOutNamed(&models.Mock{
						Kind: models.HTTP,
						Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
					}, pendingConfirm.exchName, errHTTP1ClientGap.Error())
					pendingConfirm = nil
				}
				sess.ReportStoppedOnNamed(models.HTTP, time.Now(), "", "http capture hole: "+err.Error())
				utils.LogError(logger, err, "V2 HTTP record: capture hole on client request stream; failing closed")
				return err
			}
			utils.LogError(logger, err, "V2 HTTP record: initial request read failed")
			return err
		}
		// Default each new request to recordable before its headers are parsed
		// so any capture hole, decode error, or cut body fails closed and opens
		// an orphan window as normal.
		sess.NoteRecordableCall()
		reqTs, reqClock := firstChunk.ReadAt, firstChunk.ReadClock
		if cgapErr := gap.checkClientChunk(firstChunk); cgapErr != nil {
			if pendingConfirm != nil {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, cgapErr.Error())
				pendingConfirm = nil
			}
			// Never parse untrusted post-hole client bytes as an exchange name.
			sess.ReportStoppedOnNamed(models.HTTP, reqTs, "", "http capture hole: "+cgapErr.Error())
			utils.LogError(logger, cgapErr, "V2 HTTP record: capture hole on client request stream; failing closed")
			return cgapErr
		}
		earlyExchName := sanitizedExchangeNameFromRawReq(firstChunk.Bytes, fallbackDest)
		if pendingConfirm != nil {
			// Force FakeConn's lazy DropBefore(firstChunk.ConnSeq) to drain any
			// buffered server chunks older than this request before checking
			// FloorDroppedSeqNo. Keep pendingConfirm held until this exchange's
			// own response proves out (or DestStream closes cleanly with zero
			// unread bytes); combined with the Content-Length framing bound
			// required to arm re-alignment, this blocks pipelined mispairing.
			_, _ = sess.DestStream.PeekOrStop(closedStopCh)
			if firstChunk.ConnSeq == 0 || (firstChunk.ConnSeq&1) != 1 ||
				int32(firstChunk.ConnSeq-pendingConfirm.respLastSeq) <= 0 ||
				sess.DestStream.FloorDroppedSeqNo() != pendingConfirm.destFloorAtDone {
				// Either the next request was captured at or before the held
				// re-aligned response (whole response dropped in the same hole
				// burst or pipelined overlap), or DropBefore(firstChunk.ConnSeq)
				// discarded leftover server bytes behind the held response
				// (pipelined response mispair). Drop both and fail closed.
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
				pendingConfirm = nil
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, earlyExchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: re-aligned response failed order/residue confirmation against next request; failing closed")
				return errHTTP1ResyncUnordered
			}
		}
		if gap.awaitingRealign {
			if rerr := gap.validateNextRequest(firstChunk); rerr != nil {
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, earlyExchName, rerr.Error())
				utils.LogError(logger, rerr, "V2 HTTP record: cannot safely re-align after response capture hole; failing closed")
				return rerr
			}
		}
		var reqBodyOmitted bool
		var prefetchedResp []byte
		var prefetchedFirst fakeconn.Chunk
		var prefetchedWrites []respWrite
		var prefetchedLastRead time.Time
		var prefetchedLastWritten time.Time
		var hasPrefetchedResp bool

		// Read the request's header section first so we can see whether the
		// client is waiting for 100 Continue before transmitting a body.
		trailingInChunk, err := h.readRequestHeadV2Gap(sess.ClientStream, &finalReq, &gap)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
				logger.Debug("V2 HTTP record: client stream closed mid-request", zap.Error(err))
				return nil
			}
			err = utils.WithholdInput(err)
			exchName := sanitizedExchangeNameFromRawReq(finalReq, fallbackDest)
			if exchName == "" {
				exchName = earlyExchName
			}
			sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: request read failed: "+err.Error())
			if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
				warnOversizedHeader(logger, sess, "V2 HTTP record: request header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES; stopping parser (live traffic forwarded unchanged)", err)
				return fmt.Errorf("%w: %w", supervisor.ErrReported, err)
			}
			utils.LogError(logger, err, "V2 HTTP record: failed to read full request")
			return err
		}
		exchName := sanitizedExchangeNameFromRawReq(finalReq, fallbackDest)
		if exchName == "" {
			exchName = earlyExchName
		}
		// Classify the request right after its header section is complete
		// (before 100-continue or body reads) because pass-through rules depend
		// only on the request head.
		h.noteRequestHeadPassThroughState(ctx, sess, finalReq, destPort)

		// When the client sent Expect: 100-continue with a framed body and no
		// body bytes in the header write, wait for either the server's reply
		// (100 Continue vs early final response like 413) or the client
		// sending its body anyway (eager / ExpectContinueTimeout).
		if !trailingInChunk && awaitsContinue(finalReq) {
			if gap.awaitingRealign || pendingConfirm != nil {
				// Fail closed rather than attempting ConnSeq re-alignment or
				// pending confirmation across an Expect: 100-continue handshake.
				if pendingConfirm != nil {
					sess.ReportLeftOutNamed(&models.Mock{
						Kind: models.HTTP,
						Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
					}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
					pendingConfirm = nil
				}
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: cannot re-align across Expect: 100-continue handshake; failing closed")
				return errHTTP1ResyncUnordered
			}
			ec, ecErr := resolveExpectContinueV2(sess, requestMethod(finalReq), reqTs, &gap)
			if ecErr != nil {
				if errors.Is(ecErr, errHTTP1ResponseGap) {
					reason := http1ResponseGapReason
					if mark, ok := sess.TakeMockIncomplete(); ok && mark != "" {
						reason = mark
					}
					// No provable framed end during 100-continue handshake: fail closed.
					sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, reason)
					utils.LogError(logger, errHTTP1ResponseGap, "V2 HTTP record: capture hole during 100-continue handshake has no framed end; failing closed")
					return errHTTP1ResponseGap
				}
				if errors.Is(ecErr, io.EOF) || errors.Is(ecErr, fakeconn.ErrClosed) {
					logger.Debug("V2 HTTP record: stream closed during 100-continue handshake", zap.Error(ecErr))
					return nil
				}
				ecErr = utils.WithholdInput(ecErr)
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: response read failed: "+ecErr.Error())
				if errors.Is(ecErr, pUtil.ErrHTTPHeaderTooLarge) {
					warnOversizedHeader(logger, sess, "V2 HTTP record: response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during 100-continue handshake; stopping parser (live traffic forwarded unchanged)", ecErr)
					return fmt.Errorf("%w: %w", supervisor.ErrReported, ecErr)
				}
				utils.LogError(logger, ecErr, "V2 HTTP record: failed to read response during 100-continue handshake")
				return ecErr
			}
			reqBodyOmitted = ec.bodyOmitted
			if ec.hasPrefetched {
				prefetchedResp = ec.respHead
				prefetchedFirst = ec.firstChunk
				prefetchedWrites = ec.writes
				prefetchedLastRead = ec.lastRead
				prefetchedLastWritten = ec.lastWritten
				hasPrefetchedResp = true
			}
		}

		if !reqBodyOmitted {
			// Read the request body (if any), and never a byte past its end
			// (readMessageV2), which is the start of the next request of a
			// pipeline when its client sent them in one write.
			if err := h.readRequestV2Gap(sess.ClientStream, &finalReq, &gap); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
					logger.Debug("V2 HTTP record: client stream closed mid-request", zap.Error(err))
					return nil
				}
				// The error can quote what the application sent (a parser's
				// does): withheld wherever it goes.
				err = utils.WithholdInput(err)
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: request read failed: "+err.Error())
				if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
					warnOversizedHeader(logger, sess, "V2 HTTP record: request header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES; stopping parser (live traffic forwarded unchanged)", err)
					return fmt.Errorf("%w: %w", supervisor.ErrReported, err)
				}
				utils.LogError(logger, err, "V2 HTTP record: failed to read full request")
				return err
			}
		}

		exchanges++

		// If this request routes to a long-poll async lane, disarm the
		// supervisor's hang watchdog for this connection before we block on
		// the response: a poll legitimately holds the connection open with no
		// byte progress for far longer than the hang budget, and would
		// otherwise be aborted (falling through to passthrough) before the
		// delivery arrives — so the poll's mock would never be recorded.
		if !watchdogSuspended && sess.SuspendWatchdog != nil && h.isPollLaneRequest(finalReq) {
			logger.Debug("V2 HTTP record: request matched a poll lane; suspending hang watchdog for this connection")
			sess.SuspendWatchdog()
			watchdogSuspended = true
		}

		// --- Response side --------------------------------------------
		//
		// Shown, not taken, as the request's first chunk is: readResponseV2
		// takes the response's bytes of it, and leaves the next response's
		// for the next request.
		//
		// PeekOrStop also wakes on the recording's stop signal (NoteStop) when
		// the application and TCP socket stay alive across the recording's end
		// and the stream's producer reports its capture watermark via
		// SetCapturedPast / NoteCapturedThrough (wired by relay on proxy and
		// sidecar paths; proxyless/DaemonSet producers wire their own capture
		// watermark), so an open long-poll or watch emits its OpenAtStop mock
		// while the drain stream is still open without closing or
		// desynchronising the live connection.
		var firstRespChunk fakeconn.Chunk
		var stopChecked, handledOpenAtStop bool
		emitOpenAtStop := func() error {
			fault := openAtStopOnSignal(sess)
			if fault == nil {
				return nil
			}
			if openAtStopKey == nil {
				openAtStopKey, openAtStopPerConn = openAtStopSessionKey(sess)
			}
			if h.takeOpenAtStopSlot(openAtStopKey) {
				stopAt, _ := sess.RecordingStopAt()
				if stopAt.IsZero() {
					stopAt, _ = streamEndedStopAt(sess)
				}
				// No response body or RespBodySpill is attached here, so
				// recordFault cannot hit a spill write failure; discard leftOut.
				if _, recErr := h.recordFault(ctx, sess, logger, &FinalHTTP{
					Req:              finalReq,
					ReqTimestampMock: reqTs,
					ResTimestampMock: openAtStopResTimestamp(reqTs, reqTs, stopAt),
					ReqClock:         reqClock,
					ReqBodyOmitted:   reqBodyOmitted,
					Fault:            fault,
				}, destPort, reqTs, exchName); recErr != nil {
					return recErr
				}
			} else {
				openAtStopSkipped++
			}
			handledOpenAtStop = true
			return nil
		}
		if hasPrefetchedResp {
			firstRespChunk = prefetchedFirst
			err = nil
		} else {
			for {
				var stopCh <-chan struct{}
				if !stopChecked {
					stopCh = sess.RecordingStop(reqTs)
				}
				firstRespChunk, err = sess.DestStream.PeekOrStop(stopCh)
				if errors.Is(err, fakeconn.ErrStopped) {
					stopChecked = true
					stopAt, hasStopAt := sess.RecordingStopAt()
					if !hasStopAt || stopAt.IsZero() {
						if recErr := emitOpenAtStop(); recErr != nil {
							return recErr
						}
						continue
					}
					// Decide open-at-stop by CAPTURE time (chunk ReadAt vs stopAt),
					// not wake time: a parser running behind its capture (such as
					// DaemonSet) may receive a pre-stop answer after NoteStop wakes
					// it. Wait until a chunk arrives, the stream ends, or the
					// producer's capture watermark proves no pre-stop chunk remains.
					emittedOnWatermark := false
					for {
						past, wakeCh := sess.DestStream.CapturedPast(stopAt)
						if past {
							c, rerr := sess.DestStream.PeekOrStop(closedStopCh)
							if errors.Is(rerr, fakeconn.ErrStopped) {
								if recErr := emitOpenAtStop(); recErr != nil {
									return recErr
								}
								emittedOnWatermark = true
								break
							}
							if rerr != nil {
								firstRespChunk, err = c, rerr
								break
							}
							if !c.ReadAt.IsZero() && !c.ReadAt.After(stopAt) {
								firstRespChunk, err = c, nil
								break
							}
							if recErr := emitOpenAtStop(); recErr != nil {
								return recErr
							}
							firstRespChunk, err = c, nil
							break
						}
						c, rerr := sess.DestStream.PeekOrStop(wakeCh)
						if errors.Is(rerr, fakeconn.ErrStopped) {
							continue
						}
						if rerr != nil {
							firstRespChunk, err = c, rerr
							break
						}
						if !c.ReadAt.IsZero() && !c.ReadAt.After(stopAt) {
							firstRespChunk, err = c, nil
							break
						}
						if recErr := emitOpenAtStop(); recErr != nil {
							return recErr
						}
						firstRespChunk, err = c, nil
						break
					}
					if emittedOnWatermark {
						continue
					}
					break
				}
				break
			}
		}
		if pendingConfirm != nil {
			if sess.DestStream.FloorDroppedSeqNo() != pendingConfirm.destFloorAtDone {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
				pendingConfirm = nil
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: DropBefore discarded leftover server bytes behind unconfirmed re-aligned response; failing closed")
				return errHTTP1ResyncUnordered
			}
			if err != nil {
				if errors.Is(err, io.EOF) && !destHasUnreadBytes(sess.DestStream) {
					if _, dh := sess.EndedAtHole(fakeconn.FromDest); !dh {
						emitConfirmed(pendingConfirm, true)
						pendingConfirm = nil
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
				// The stream ended with nothing of a response. A side of the
				// connection ended it (the relay's read found its FIN or its
				// reset), or the recording's stop cut an open call before any
				// answer byte arrived, and the call is recorded with that
				// fault (noAnswerFault), so replay gives the application what
				// the upstream gave it, or holds the call unanswered until the
				// application closes: the client gave up and closed (a call a
				// Go http.Client timed out ends so, where the relay kept from
				// the parser a late answer the closed client refused:
				// Session.EndedWhereClientStopped), the call was still open
				// when the recording ended (OpenAtStop), or the upstream reset
				// or closed the connection on its first request.
				//
				// Else there is no mock to lose and nothing is reported. The
				// server closed without answering a later request, or after
				// bytes no request asked for (its 408): the keep-alive
				// idle-close race, in which the app's HTTP client retries the
				// request on a new connection, where it is recorded. Or the
				// session closed the stream: the supervisor's abort, whose
				// fallthrough leaves out the rest of the connection, or a
				// client end the hooks cannot judge (EndUnjudged).
				//
				// A mark on the incomplete-mock flag does not make it a loss
				// either. Response bytes the capture lost stopped this
				// connection's capture, as this parser cannot re-align
				// after a hole, and the capture leaves out the test cases
				// the connection carries from the loss on itself (the
				// relay's OnCaptureDesync). A write the relay could not
				// make (write_error) is a request the server never got:
				// the same race, when the app writes its request in more
				// than one piece.
				if !handledOpenAtStop {
					if fault := noAnswerFault(sess, err, exchanges); fault != nil {
						if fault.OpenAtStop {
							if openAtStopKey == nil {
								openAtStopKey, openAtStopPerConn = openAtStopSessionKey(sess)
							}
							if !h.takeOpenAtStopSlot(openAtStopKey) {
								openAtStopSkipped++
								return nil
							}
						}
						resAt := reqTs
						if fault.OpenAtStop {
							stopAt, _ := streamEndedStopAt(sess)
							if stopAt.IsZero() {
								stopAt, _ = sess.RecordingStopAt()
							}
							resAt = openAtStopResTimestamp(reqTs, reqTs, stopAt)
						}
						// No response body or RespBodySpill is attached here, so
						// recordFault cannot hit a spill write failure; discard leftOut.
						_, recErr := h.recordFault(ctx, sess, logger, &FinalHTTP{
							Req:              finalReq,
							ReqTimestampMock: reqTs,
							ResTimestampMock: resAt,
							ReqClock:         reqClock,
							ReqBodyOmitted:   reqBodyOmitted,
							Fault:            fault,
						}, destPort, reqTs, exchName)
						return recErr
					}
				}
				if sess.EndedWhereClientStopped() {
					// Said apart, as the one way this ends that can hide a
					// response the application read: a half-closed client
					// that reset before its acknowledgement went out
					// (relay/client_took.go).
					logger.Debug("V2 HTTP record: the client closed the connection before its stack acknowledged any of the response; "+
						"nothing is recorded for the call", zap.Error(err))
					return nil
				}
				if holeReason, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
					if holeReason == "" {
						holeReason = http1ResponseGapReason
					}
					if mark, ok := sess.TakeMockIncomplete(); ok && mark != "" && mark != holeReason {
						holeReason = mark + ": " + holeReason
					}
					sess.ReportLeftOutNamed(&models.Mock{
						Kind: models.HTTP,
						Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: reqTs},
					}, exchName, holeReason)
					logger.Debug("V2 HTTP record: dest stream ended at capture hole before response", zap.Error(err))
					return nil
				}
				logger.Debug("V2 HTTP record: dest stream ended before response", zap.Error(err))
				return nil
			}
			// The error can quote what the application sent (a parser's
			// does): withheld wherever it goes.
			err = utils.WithholdInput(err)
			sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: initial response read failed: "+err.Error())
			utils.LogError(logger, err, "V2 HTTP record: initial response read failed")
			return err
		}
		var verifyRealignStatus bool
		var justRealigned bool
		var confirmingPending bool
		var realignLastRespSeq uint32
		if gap.awaitingRealign {
			statusDone, rerr := gap.validateRealignedResponseChunk(sess.DestStream, firstChunk.ConnSeq, firstRespChunk)
			if rerr != nil {
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, rerr.Error())
				utils.LogError(logger, rerr, "V2 HTTP record: re-aligned response failed ConnSeq/status-line guard; failing closed")
				return rerr
			}
			verifyRealignStatus = !statusDone
			justRealigned = true
			realignLastRespSeq = firstRespChunk.ConnSeq
		} else if pendingConfirm != nil {
			gap.resetExchangeResp()
			if gap.checkDestGap(sess.DestStream, firstRespChunk) {
				// Capture hole before the confirming exchange's first response
				// byte leaves pendingConfirm unconfirmed; fail closed.
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
				pendingConfirm = nil
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: capture hole before confirming exchange's response; failing closed")
				return errHTTP1ResyncUnordered
			}
			if firstRespChunk.ConnSeq == 0 || (firstRespChunk.ConnSeq&1) != 0 || int32(firstRespChunk.ConnSeq-firstChunk.ConnSeq) <= 0 {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
				pendingConfirm = nil
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: confirming exchange response failed ConnSeq order check; failing closed")
				return errHTTP1ResyncUnordered
			}
			statusDone, valid := validateHTTP1StatusLinePrefix(firstRespChunk.Bytes)
			if !valid {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, errHTTP1ResyncInvalidStatus.Error())
				pendingConfirm = nil
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncInvalidStatus.Error())
				utils.LogError(logger, errHTTP1ResyncInvalidStatus, "V2 HTTP record: confirming exchange response did not start with a valid HTTP/1 status line; failing closed")
				return errHTTP1ResyncInvalidStatus
			}
			confirmingPending = true
			verifyRealignStatus = !statusDone
			realignLastRespSeq = firstRespChunk.ConnSeq
			gap.commitDestChunk(firstRespChunk)
		} else if !hasPrefetchedResp {
			gap.resetExchangeResp()
			if gap.checkDestGap(sess.DestStream, firstRespChunk) {
				// Capture hole occurred before the first response byte of this
				// exchange: without an intact pre-hole Content-Length header,
				// there is no provable framed end, so fail closed and name the loss.
				reason := http1ResponseGapReason
				if mark, ok := sess.TakeMockIncomplete(); ok && mark != "" {
					reason = mark
				}
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, reason)
				utils.LogError(logger, errHTTP1ResponseGap, "V2 HTTP record: capture hole before first response byte has no framed end; failing closed")
				return errHTTP1ResponseGap
			}
			gap.commitDestChunk(firstRespChunk)
		}
		var finalResp []byte
		resTs := firstRespChunk.WrittenAt
		// readResponseWrites notes each write it takes bytes of, the first too.
		var respWrites []respWrite
		lastRead := firstRespChunk.ReadAt
		if hasPrefetchedResp {
			finalResp = prefetchedResp
			respWrites = prefetchedWrites
			if !prefetchedLastWritten.IsZero() {
				resTs = prefetchedLastWritten
			}
			if !prefetchedLastRead.IsZero() {
				lastRead = prefetchedLastRead
			}
		}

		// The rest of the response. A long-poll (a config watch or event
		// stream) whose upstream sent the head (and possibly part of the body)
		// and holds the rest until something changes is still unfinished when
		// the recording stops, and its connection can stay open across the stop
		// (the application is not stopped): the read wakes on the stop signal,
		// as the wait for the first byte does, and the call is recorded open at
		// the stop after its head (openAtStopAfterHead).
		frame := &messageFrame{response: true, reqMethod: requestMethod(finalReq), body: chunkedBody{response: true}, onHeadDone: sess.MockHeld}
		var bodyStop <-chan struct{}
		if !handledOpenAtStop {
			bodyStop = sess.RecordingStop(reqTs)
		}
		activeRespSpill.close()
		activeRespSpill = &respSpillState{}
		respBytesRead := func() int64 {
			return int64(len(finalResp)) + activeRespSpill.bodyRead
		}
		onDestChunk := func(c fakeconn.Chunk) error {
			if gap.checkDestGap(sess.DestStream, c) {
				return errHTTP1ResponseGap
			}
			if justRealigned || confirmingPending {
				if c.ConnSeq == 0 || (c.ConnSeq&1) != 0 {
					return errHTTP1ResyncUnordered
				}
				if c.ConnSeq != realignLastRespSeq {
					if berr := validateRealignedEventBoundary(firstChunk.ConnSeq, realignLastRespSeq, c.ConnSeq, respBytesRead()); berr != nil {
						return berr
					}
					realignLastRespSeq = c.ConnSeq
				}
			}
			if verifyRealignStatus {
				preview := append(append([]byte(nil), finalResp...), c.Bytes...)
				done, valid := validateHTTP1StatusLinePrefix(preview)
				if !valid {
					return errHTTP1ResyncInvalidStatus
				}
				if done {
					verifyRealignStatus = false
				}
			}
			gap.commitDestChunk(c)
			return nil
		}
		// lastRead is when the upstream last sent anything for the call, by
		// capture time (ReadAt), the clock the stop's decisions read.
		if activeOpen != nil {
			activeOpen.close()
			activeOpen = nil
		}
		if obs := h.openCallObserverFor(sess); obs != nil {
			activeOpen = newOpenCallTracker(obs, sess, h, finalReq, reqTs, resTs, lastRead, destPort)
		}
		gotLastWritten, err := readResponseV2OrStopWithOpenTracker(ctx, sess.DestStream, &finalResp, activeRespSpill, frame, &respWrites, bodyStop, &lastRead, handledOpenAtStop, onDestChunk, activeOpen)
		for errors.Is(err, fakeconn.ErrStopped) {
			stopAt, held, herr := bodyHeldAtStop(sess)
			var lw time.Time
			switch {
			case herr != nil:
				// The stream ended or failed while the capture caught up
				// with the stop: judged below, as any end.
				err = herr
				continue
			case !held:
				// Bytes captured before the stop are still to come: read on
				// to the stop's mark.
				lw, err = readResponseV2OrStopWithOpenTracker(ctx, sess.DestStream, &finalResp, activeRespSpill, frame, &respWrites, closedStopCh, &lastRead, handledOpenAtStop, onDestChunk, activeOpen)
			default:
				if justRealigned || confirmingPending {
					if rerr := validateRealignedResponseEnd(sess.DestStream, firstChunk.ConnSeq, realignLastRespSeq, respBytesRead()); rerr != nil {
						if pendingConfirm != nil {
							sess.ReportLeftOutNamed(&models.Mock{
								Kind: models.HTTP,
								Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
							}, pendingConfirm.exchName, rerr.Error())
							pendingConfirm = nil
						}
						sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, rerr.Error())
						utils.LogError(logger, rerr, "V2 HTTP record: re-aligned open-at-stop response failed copied_seq proof; failing closed")
						return rerr
					}
					if confirmingPending && pendingConfirm != nil {
						if sess.DestStream.FloorDroppedSeqNo() != pendingConfirm.destFloorAtDone {
							sess.ReportLeftOutNamed(&models.Mock{
								Kind: models.HTTP,
								Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
							}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
							pendingConfirm = nil
							sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
							return errHTTP1ResyncUnordered
						}
						emitConfirmed(pendingConfirm, true)
						pendingConfirm = nil
					}
				}
				if activeRespSpill.spillErr == nil {
					if fault := openAtStopAfterHeadWithSpill(sess, finalReq, finalResp, activeRespSpill.bodyRead, lastRead, stopAt); fault != nil {
						if openAtStopKey == nil {
							openAtStopKey, openAtStopPerConn = openAtStopSessionKey(sess)
						}
						if h.takeOpenAtStopSlot(openAtStopKey) {
							resAt := resTs
							if !gotLastWritten.IsZero() {
								resAt = gotLastWritten
							}
							resAt = openAtStopResTimestamp(reqTs, resAt, stopAt)
							if leftOut, recErr := h.recordFault(ctx, sess, logger, &FinalHTTP{
								Req:                finalReq,
								Resp:               append([]byte(nil), finalResp...),
								RespBodySpill:      activeRespSpill.spill,
								RespSpillInTrailer: activeRespSpill.chunkFramer.inTrailer(),
								ReqTimestampMock:   reqTs,
								ResTimestampMock:   resAt,
								ReqClock:           reqClock,
								ReqBodyOmitted:     reqBodyOmitted,
								RespWrites:         append([]respWrite(nil), respWrites...),
								Fault:              fault,
							}, destPort, reqTs, exchName); recErr != nil {
								return recErr
							} else if leftOut {
								h.releaseOpenAtStopSlot(openAtStopKey)
							}
						} else {
							openAtStopSkipped++
						}
						handledOpenAtStop = true
						activeRespSpill.close()
						activeRespSpill.discard = true
					}
				}
				// The rest, if it ever comes, is read for the connection's
				// framing only once the call is recorded open at the stop
				// (handledOpenAtStop, below), and as before when it is not.
				lw, err = readResponseV2OrStopWithOpenTracker(ctx, sess.DestStream, &finalResp, activeRespSpill, frame, &respWrites, nil, &lastRead, handledOpenAtStop, onDestChunk, activeOpen)
			}
			if !lw.IsZero() {
				gotLastWritten = lw
			}
		}
		if activeOpen != nil {
			activeOpen.close()
			activeOpen = nil
		}
		if errors.Is(err, errHTTP1ResponseGap) {
			// A capture hole arrived mid-response. The post-gap chunk was left
			// unconsumed on DestStream. If this exchange was confirming a prior
			// re-aligned exchange, confirm it only if this exchange already
			// proved a complete HTTP/1 status line and exact copied_seq prefix
			// with no dropped server bytes ahead of it; otherwise fail closed.
			preHoleBytes := respBytesRead()
			if confirmingPending && pendingConfirm != nil {
				if !verifyRealignStatus &&
					realignCopiedSeqMatches(firstChunk.ConnSeq, realignLastRespSeq, preHoleBytes) &&
					sess.DestStream.FloorDroppedSeqNo() == pendingConfirm.destFloorAtDone {
					// Emit the confirmed exchange without calling NotifyResynced:
					// hole #2 is now active, so the connection's unrecorded span
					// must stay open until re-alignment is confirmed after hole #2.
					emitConfirmed(pendingConfirm, false)
					pendingConfirm = nil
				} else {
					activeRespSpill.close()
					sess.ReportLeftOutNamed(&models.Mock{
						Kind: models.HTTP,
						Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
					}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
					pendingConfirm = nil
					sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
					utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: capture hole interrupted confirming exchange before status/copied_seq proof; failing closed")
					return errHTTP1ResyncUnordered
				}
			}
			activeRespSpill.close()
			if !gotLastWritten.IsZero() {
				resTs = gotLastWritten
			}
			reason := http1ResponseGapReason
			if mark, ok := sess.TakeMockIncomplete(); ok && mark != "" {
				reason = mark
			}
			var minNext uint32
			var hasMinNext bool
			if !hasPrefetchedResp && gap.hasRespMaxSeq {
				minNext, hasMinNext = damagedResponseMinNextCopiedSeq(firstChunk.ConnSeq, gap.respMaxSeq, finalResp, preHoleBytes, requestMethod(finalReq))
			}
			if !hasMinNext {
				// Re-align only when the damaged response has a provable
				// Content-Length framed end; chunked, head-cut, or unbounded
				// responses fail closed for the rest of the connection so
				// back-to-back embedded messages can never produce wrong mocks.
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, reason)
				utils.LogError(logger, errHTTP1ResponseGap, "V2 HTTP record: response capture hole has no provable Content-Length framed end; failing closed")
				return errHTTP1ResponseGap
			}
			// Void only this damaged exchange (report it by sanitized name) and
			// re-align on the next keep-alive request via DropBefore + status check.
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
			}, exchName, reason)
			gap.beginRealign(sess.DestStream, firstChunk.ConnSeq, minNext)
			continue
		}
		if errors.Is(err, errHTTP1ResyncUnordered) {
			if pendingConfirm != nil {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, err.Error())
				pendingConfirm = nil
			}
			sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, err.Error())
			utils.LogError(logger, err, "V2 HTTP record: re-aligned response failed kernel copied_seq alignment proof; failing closed")
			return err
		}
		if errors.Is(err, errHTTP1ResyncInvalidStatus) || (verifyRealignStatus && err != nil) {
			rerr := errHTTP1ResyncInvalidStatus
			if pendingConfirm != nil {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, rerr.Error())
				pendingConfirm = nil
			}
			sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, rerr.Error())
			utils.LogError(logger, rerr, "V2 HTTP record: re-aligned response failed HTTP/1 status-line check; failing closed")
			return rerr
		}
		confirmingValidated := false
		if (justRealigned || confirmingPending) && (err == nil || (errors.Is(err, io.EOF) && !func() bool { _, dh := sess.EndedAtHole(fakeconn.FromDest); return dh }())) {
			if rerr := validateRealignedResponseEnd(sess.DestStream, firstChunk.ConnSeq, realignLastRespSeq, respBytesRead()); rerr != nil {
				if pendingConfirm != nil {
					sess.ReportLeftOutNamed(&models.Mock{
						Kind: models.HTTP,
						Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
					}, pendingConfirm.exchName, rerr.Error())
					pendingConfirm = nil
				}
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, rerr.Error())
				utils.LogError(logger, rerr, "V2 HTTP record: re-aligned response failed kernel copied_seq end-offset proof; failing closed")
				return rerr
			}
			if confirmingPending && pendingConfirm != nil && sess.DestStream.FloorDroppedSeqNo() != pendingConfirm.destFloorAtDone {
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: pendingConfirm.reqTs, ResTimestampMock: pendingConfirm.resTs},
				}, pendingConfirm.exchName, errHTTP1ResyncUnordered.Error())
				pendingConfirm = nil
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: DropBefore discarded leftover server bytes during confirming exchange; failing closed")
				return errHTTP1ResyncUnordered
			}
			confirmingValidated = confirmingPending
		}
		// A 101 (Switching Protocols) is the connection's last HTTP message:
		// the protocol it switched to carries the rest (passUpgradeThrough).
		_, _, status, _ := messageHead(finalResp, true)
		upgraded := status == http.StatusSwitchingProtocols
		if handledOpenAtStop {
			// This exchange was already recorded as OpenAtStop (or skipped by
			// the per-session OpenAtStop cap) when the recording stopped. The
			// late response was read solely to keep HTTP/1 keep-alive framing
			// synchronized for any subsequent post-stop requests on this
			// connection; emit nothing for this exchange.
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
					logger.Debug("V2 HTTP record: dest stream ended while draining late response after open-at-stop", zap.Error(err))
					return nil
				}
				err = utils.WithholdInput(err)
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: response read failed: "+err.Error())
				if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
					warnOversizedHeader(logger, sess, "V2 HTTP record: late response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES after open-at-stop; stopping parser (live traffic forwarded unchanged)", err)
					return fmt.Errorf("%w: %w", supervisor.ErrReported, err)
				}
				utils.LogError(logger, err, "V2 HTTP record: failed to read full response")
				return err
			}
			if confirmingPending && pendingConfirm != nil {
				emitConfirmed(pendingConfirm, true)
				pendingConfirm = nil
			}
			sess.MarkMockComplete()
			sess.MockHeld()
			exchanges++
			if upgraded {
				passUpgradeThrough(sess)
				return nil
			}
			if tunnelFollows(requestMethod(finalReq), status) {
				sess.ReportTunnel(requestTarget(finalReq))
				return nil
			}
			continue
		}
		if activeRespSpill.spillErr != nil && (err == nil || errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed)) {
			// A spill write failed mid-body; the rest of the body was drained in
			// discard mode to preserve HTTP/1 framing. Leave only this exchange
			// out with a named spill-failure reason and keep recording later
			// exchanges on the connection.
			activeRespSpill.close()
			if !gotLastWritten.IsZero() {
				resTs = gotLastWritten
			}
			reason := supervisor.LeftOutBodySpillFailed + ": " + activeRespSpill.spillErr.Error()
			if mark, ok := sess.TakeMockIncomplete(); ok {
				reason = mark + ": " + reason
			}
			logger.Warn("V2 HTTP record: response body spill failed; exchange left out and connection kept",
				zap.Error(activeRespSpill.spillErr))
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
			}, exchName, reason)
			if confirmingValidated && pendingConfirm != nil {
				emitConfirmed(pendingConfirm, true)
				pendingConfirm = nil
			}
			if err != nil {
				return nil
			}
			if upgraded {
				passUpgradeThrough(sess)
				return nil
			}
			if reqBodyOmitted {
				if f, ok := parseRefusedExpectBodyFraming(finalReq); ok {
					pendingRefused = &f
				}
			}
			if tunnelFollows(requestMethod(finalReq), status) {
				sess.ReportTunnel(requestTarget(finalReq))
				return nil
			}
			continue
		}
		// The stream ended before readResponseV2 found the response's end.
		// Where keploy relays the connection it has read all the server sent,
		// so that is the server's doing (its reset or its close), unless the
		// client ended the call: it closed its socket partway through the
		// response, and read no more of it. The stream then holds the response
		// as far as the client read it, whether the server sent nothing more
		// before the client's close (the client closed first:
		// Session.FirstPeerEnded) or went on sending what the client refused
		// (the relay ended the stream where the client stopped taking it:
		// Session.EndedWhereClientStopped). The two are one call, as the app
		// saw it, and one mock (partAnswerFault): the response as far as the
		// app read it, with the fault models.FaultStoppedReading, which
		// replay serves without its end and holds until the app closes the
		// connection, as it did here. An app that had all it wanted (the
		// JSON it decoded, before the last chunk came) closes again; one that
		// gave up on the rest (a stream it abandoned, its own timeout) waits
		// on it again. Whether the server wrote after the client's close is
		// the server's timing, never the app's: it does not decide the mock.
		// The exchange is left out, and said so (LeftOutClientClosedPartway),
		// where what the client read is no response: it closed before the
		// whole head came. It is left out too, with that end's reason, where
		// the client's own end records no fault (partAnswerLeftOut: the
		// recording's stop, its process's own exit, or an end the hooks
		// cannot judge): that close is not the app's stopping reading. The
		// client's own end is asked (clientEndJudges), never the first end
		// the relay read: the server's own close, once its last bytes are
		// sent or with nothing sent after the client's FIN, can be read
		// before the client's FIN that came first. An
		// observe-only capture carries only what the client read, so when its
		// stream ended with the connection (EndedWithConnection) it is the
		// client that stopped reading and closed, and the response is
		// recorded as the client had it (FinalHTTP.RespReadInPart).
		streamEnded, readClosed := false, false
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, fakeconn.ErrClosed) {
				// Legacy encodeHTTP treats EOF after some bytes as
				// end-of-response. Respect that shape: emit what we have.
				// Only a stream that ran out (io.EOF) ended where its capture
				// did: ErrClosed is its reader being closed while the capture
				// could still send. A capture that dropped chunks before it
				// ended the stream (its tee gave up on a consumer) marked the
				// mock incomplete for them.
				streamEnded = errors.Is(err, io.EOF)
				readClosed = !streamEnded
				if !gotLastWritten.IsZero() {
					resTs = gotLastWritten
				}
			} else {
				// The error can quote what the application sent (a parser's
				// does): withheld wherever it goes.
				err = utils.WithholdInput(err)
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: response read failed: "+err.Error())
				if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
					warnOversizedHeader(logger, sess, "V2 HTTP record: response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES; stopping parser (live traffic forwarded unchanged)", err)
					return fmt.Errorf("%w: %w", supervisor.ErrReported, err)
				}
				utils.LogError(logger, err, "V2 HTTP record: failed to read full response")
				return err
			}
		} else if !gotLastWritten.IsZero() {
			resTs = gotLastWritten
		}
		// Build and emit the mock. Identical shape to the legacy path.
		var fault *models.Fault
		if streamEnded && !upgraded {
			// The recording's stop or the application's process exit ended the
			// stream of a long-poll whose upstream sent the head and held the
			// rest (the application was stopped, its process exited, or the
			// relay ended the stream at its teardown): recorded open at the
			// stop after its head, as above, where it was left out.
			// Judged against the stop's capture instant (NoteStop, or the
			// capture instant of the client's EndAtExit/EndAtStop when the
			// process exited before NoteStop), never the time this parser,
			// behind its capture, reads the stream's end: with none noted,
			// nothing gives an instant to measure the quiet against, and the
			// exchange is left as before. The end must be one the stop or
			// process exit caused (streamEndedByStop), and openAtStopAfterHead
			// refuses an end a side gave before it (openAtStopOnSignal).
			stopAt, stopped := streamEndedStopAt(sess)
			// An observe-only capture whose stream ended with its connection
			// holds what the client read (RespReadInPart), recorded as such.
			readInPart := sess.Opts.SkipTLSMITM && sess.EndedWithConnection(fakeconn.FromDest)
			var f *models.Fault
			if stopped && !readInPart {
				f = openAtStopAfterHeadWithSpill(sess, finalReq, finalResp, activeRespSpill.bodyRead, lastRead, stopAt)
			}
			if f != nil {
				if openAtStopKey == nil {
					openAtStopKey, openAtStopPerConn = openAtStopSessionKey(sess)
				}
				if !h.takeOpenAtStopSlot(openAtStopKey) {
					openAtStopSkipped++
					return nil
				}
				if !gotLastWritten.IsZero() {
					resTs = gotLastWritten
				}
				resTs = openAtStopResTimestamp(reqTs, resTs, stopAt)
				fault = f
			}
		}
		if streamEnded && fault == nil {
			if reason, ok := partAnswerLeftOut(sess); ok {
				// The client's own end, partway through the response, records
				// no fault: the response is not known to be
				// whole, and no fault is known to record it with. Recorded
				// as far as it came, a call cut short would be served a
				// complete-looking shorter response at replay.
				if mark, ok := sess.TakeMockIncomplete(); ok {
					reason = mark + ": " + reason
				}
				logger.Debug("V2 HTTP record: the client's end came partway through the response, and records no fault; the exchange is left out")
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
				}, exchName, reason)
				return nil
			}
			fault = partAnswerFault(sess)
		}
		if streamEnded && (sess.EndedWhereClientStopped() || fault != nil && fault.Kind == models.FaultStoppedReading) {
			if _, _, _, headWhole := messageHead(finalResp, true); fault == nil || !headWhole || sess.IsMockIncomplete() {
				// The client closed the connection before the response's
				// head came whole: no response to record. Or a capture hole,
				// or the recording's stop read on the server's side with the
				// client's end never read (a client's end at the stop is left
				// out above), ended the stream where the client stopped
				// taking it (partAnswerFault). Its stream has
				// ended, and so has every answer after it. A mark on the
				// incomplete-mock flag is a chunk the capture lost, the
				// likelier cause, so the exchange is reported under it:
				// what the stream holds is then not what the client read.
				reason := supervisor.LeftOutClientClosedPartway
				if mark, ok := sess.TakeMockIncomplete(); ok {
					reason = mark + ": " + reason
				}
				logger.Debug("V2 HTTP record: the client closed the connection partway through the response; the exchange is left out")
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
				}, exchName, reason)
				return nil
			}
			if fault.OpenAtStop {
				logger.Debug("V2 HTTP record: the recording's stop ended a call whose upstream sent the head and held the body; it is recorded open at the stop after its head")
			} else {
				logger.Debug("V2 HTTP record: the client stopped reading the response partway; it is recorded as far as the client read it")
			}
		}
		method := requestMethod(finalReq)
		if streamEnded && fault == nil && !bodyEndsAtClose(finalResp, method) {
			if holeReason, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
				if holeReason == "" {
					holeReason = http1ResponseGapReason
				}
				if mark, ok := sess.TakeMockIncomplete(); ok && mark != "" && mark != holeReason {
					holeReason = mark + ": " + holeReason
				}
				logger.Debug("V2 HTTP record: dest stream ended at a capture hole mid-response; the exchange is left out")
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
				}, exchName, holeReason)
				return nil
			}
		}
		if fault == nil && bodyEndsAtClose(finalResp, method) && !closeEnded(sess, streamEnded) {
			_, _, status, _ := messageHead(finalResp, true)
			if h.recordsNothing(ctx, finalReq, status, destPort, sess.Opts) {
				// keploy records nothing of this call (a bypass rule's, a
				// skip pass-through's, or a recordOne rule's duplicate of
				// its endpoint's representative): there is no mock to
				// leave out, and no test case over it is left out for it.
				// Its read ended, so nothing more of the connection is
				// read.
				sess.MarkMockComplete()
				sess.MockHeld()
				return nil
			}
			// The body ends at the upstream's close, and its read did not
			// end there (closeEnded): it is not known to be whole, and no
			// fault is known to record it with. Recorded as far as it
			// came, the call would be served a complete-looking shorter
			// response at replay.
			reason := supervisor.LeftOutCloseNotRead
			if mark, ok := sess.TakeMockIncomplete(); ok {
				reason = mark + ": " + reason
			}
			logger.Debug("V2 HTTP record: the response's body ends at the upstream's close, which its read did not reach; the exchange is left out")
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
			}, exchName, reason)
			return nil
		}
		final := &FinalHTTP{
			Req:                finalReq,
			Resp:               finalResp,
			RespBodySpill:      activeRespSpill.spill,
			RespSpillInTrailer: activeRespSpill.chunkFramer.inTrailer(),
			ReqTimestampMock:   reqTs,
			ResTimestampMock:   resTs,
			ReqClock:           reqClock,
			ReqBodyOmitted:     reqBodyOmitted,
			RespReadInPart:     streamEnded && sess.Opts.SkipTLSMITM && sess.EndedWithConnection(fakeconn.FromDest),
			RespWrites:         respWrites,
			Fault:              fault,
		}
		finalResp = nil
		mock, err := h.buildHTTPMock(ctx, final, destPort, sess.ClientConnID, sess.Opts)
		activeRespSpill.close()
		if err != nil && readClosed {
			// The session closed the response's stream under its read (the
			// supervisor's abort, once the parser's context has ended or the
			// parser is retired) before the response's end came, as its
			// Content-Length, its chunked framing or its head's end sets it:
			// what was read of it does not parse whole because the read was
			// cut there, which is no decode error. It is not known to be
			// whole, and no fault is known to record it with. The streams are
			// closed: nothing more of the connection can be read.
			reason := supervisor.LeftOutReadAborted
			if mark, ok := sess.TakeMockIncomplete(); ok {
				reason = mark + ": " + reason
			}
			// The error can quote what the application sent: withheld.
			logger.Debug("V2 HTTP record: the response's read was closed before its end; the exchange is left out", zap.Error(utils.WithholdInput(err)))
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
			}, exchName, reason)
			return nil
		}
		var scratchSpillErr *respSpillWriteError
		if errors.As(err, &scratchSpillErr) {
			if fault != nil && fault.OpenAtStop {
				h.releaseOpenAtStopSlot(openAtStopKey)
			}
			reason := supervisor.LeftOutBodySpillFailed + ": " + scratchSpillErr.Error()
			if mark, ok := sess.TakeMockIncomplete(); ok {
				reason = mark + ": " + reason
			}
			logger.Warn("V2 HTTP record: response body scratch spill failed; exchange left out and connection kept",
				zap.Error(scratchSpillErr))
			sess.ReportLeftOutNamed(&models.Mock{
				Kind: models.HTTP,
				Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
			}, exchName, reason)
			if confirmingValidated && pendingConfirm != nil {
				emitConfirmed(pendingConfirm, true)
				pendingConfirm = nil
			}
			if streamEnded || readClosed {
				return nil
			}
			if upgraded {
				passUpgradeThrough(sess)
				return nil
			}
			if reqBodyOmitted && fault == nil {
				if f, ok := parseRefusedExpectBodyFraming(finalReq); ok {
					pendingRefused = &f
				}
			}
			if tunnelFollows(method, status) {
				sess.ReportTunnel(requestTarget(finalReq))
				return nil
			}
			continue
		}
		if err != nil {
			// The error can quote what the application sent (a parser's
			// does): withheld wherever it goes.
			err = utils.WithholdInput(err)
			sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: "+err.Error())
			utils.LogError(logger, err, "V2 HTTP record: failed to build mock")
			return err
		}
		if justRealigned {
			eof, ambiguous := clientChunkCapturedAtOrBeforeResp(sess.ClientStream, realignLastRespSeq)
			if ambiguous {
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: re-aligned response overlapped next client request; failing closed")
				return errHTTP1ResyncUnordered
			}
			candidate := &pendingRealignEmit{
				mock:            mock,
				final:           final,
				exchName:        exchName,
				reqTs:           reqTs,
				resTs:           resTs,
				respFirstSeq:    firstRespChunk.ConnSeq,
				respLastSeq:     realignLastRespSeq,
				destFloorAtDone: sess.DestStream.FloorDroppedSeqNo(),
			}
			if eof {
				if cerr := confirmPendingOnClientEOF(candidate); cerr != nil {
					return cerr
				}
			} else if upgraded || tunnelFollows(method, status) {
				// Cannot defer confirmation across a protocol switch/tunnel.
				sess.ReportLeftOutNamed(&models.Mock{
					Kind: models.HTTP,
					Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: resTs},
				}, exchName, errHTTP1ResyncUnordered.Error())
				sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, errHTTP1ResyncUnordered.Error())
				utils.LogError(logger, errHTTP1ResyncUnordered, "V2 HTTP record: cannot confirm re-aligned upgrade/tunnel; failing closed")
				return errHTTP1ResyncUnordered
			} else {
				// Hold every re-aligned exchange until ClientStream either
				// closes cleanly (with no client hole and no leftover server
				// bytes) or the next exchange's own response proves out with
				// zero leftover server bytes skipped by DropBefore.
				pendingConfirm = candidate
			}
		} else {
			if confirmingPending && pendingConfirm != nil {
				emitConfirmed(pendingConfirm, true)
				pendingConfirm = nil
			}
			if mock != nil && mock.Spec.Fault != nil {
				noteFaultRecorded(logger, mock)
			}
			if mock != nil {
				// Recorded, not passed through: under the proven switch the
				// connection's local destination is listed mocked
				// (integrations.CallServed).
				integrations.CallServed(ctx)
				// EmitMock takes the incomplete-mock flag itself. Clearing it
				// again here would wipe a mark set while EmitMock delivered
				// (on another goroutine, meanwhile): that mark is the
				// next exchange's, whose mock would then be recorded with
				// nothing reporting it.
				if emitV2(sess, logger, mock) {
					final.recordOne.giveBack()
				}
			} else {
				// Nothing recorded for this exchange (a passthrough), so a mark
				// set during it must not leave out the next exchange's mock,
				// and pending work must be cleared so an idle connection is not
				// retired by the hang watchdog.
				sess.MarkMockComplete()
				sess.MockHeld()
			}
		}
		if upgraded {
			passUpgradeThrough(sess)
			return nil
		}
		if reqBodyOmitted && fault == nil {
			if f, ok := parseRefusedExpectBodyFraming(finalReq); ok {
				pendingRefused = &f
			}
		}
		if tunnelFollows(method, status) {
			// The connection is a tunnel from here (RFC 9110 9.3.6), whose
			// bytes are no HTTP/1 exchange: there is nothing more of it for
			// this parser to record, and that is said (ReportTunnel).
			sess.ReportTunnel(requestTarget(finalReq))
			return nil
		}
	}
}

// passUpgradeThrough reads what sess's streams carry after a 101 (Switching
// Protocols) to their ends, and records none of it: from the 101's head on,
// the connection carries the protocol it switched to (a WebSocket's frames),
// both ways, and no HTTP message. The relay forwards those bytes as it
// forwards every byte. Read here, the client's are no request the parser left
// unread, so no test case is left out over them, and the capture holds none
// of them for no one. keploy read the server's as the 101's body, to the
// connection's close, and only then recorded the 101: at the recording's
// stop, partway through that "body", the exchange was left out.
func passUpgradeThrough(sess *supervisor.Session) {
	dest := make(chan struct{})
	go func() {
		defer close(dest)
		for {
			if _, err := sess.DestStream.ReadChunk(); err != nil {
				return
			}
		}
	}()
	for {
		if _, err := sess.ClientStream.ReadChunk(); err != nil {
			break
		}
		sess.MockHeld()
	}
	<-dest
}

// maxOpenAtStopMocksPerSession bounds the number of open-at-stop mocks emitted
// per recording session so a busy stop with many concurrent in-flight calls
// cannot flood the recording with unbounded hold mocks.
const maxOpenAtStopMocksPerSession = 64

const maxTrackedOpenAtStopSessions = 128

// openAtStopBudget tracks open-at-stop mock counts per recording session across
// concurrent recordV2 goroutines sharing one HTTP parser instance.
type openAtStopBudget struct {
	mu       sync.Mutex
	sessions map[any]*openAtStopCounts
	order    []any
}

// closedStopCh is an already-closed channel used for non-blocking PeekOrStop
// probes after CapturedPast confirms no pre-stop chunk remains in flight.
var closedStopCh = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

type openAtStopCounts struct {
	emitted int
	skipped int
}

func openAtStopSessionKey(sess *supervisor.Session) (key any, perConn bool) {
	if stopCh := sess.RecordingStop(time.Time{}); stopCh != nil {
		return stopCh, false
	}
	return sess, true
}

func (h *HTTP) takeOpenAtStopSlot(key any) bool {
	h.openAtStop.mu.Lock()
	defer h.openAtStop.mu.Unlock()
	if h.openAtStop.sessions == nil {
		h.openAtStop.sessions = make(map[any]*openAtStopCounts)
	}
	c, ok := h.openAtStop.sessions[key]
	if !ok {
		if len(h.openAtStop.order) >= maxTrackedOpenAtStopSessions {
			delete(h.openAtStop.sessions, h.openAtStop.order[0])
			h.openAtStop.order = h.openAtStop.order[1:]
		}
		c = &openAtStopCounts{}
		h.openAtStop.sessions[key] = c
		h.openAtStop.order = append(h.openAtStop.order, key)
	}
	if c.emitted < maxOpenAtStopMocksPerSession {
		c.emitted++
		return true
	}
	c.skipped++
	return false
}

func (h *HTTP) releaseOpenAtStopSlot(key any) {
	if key == nil {
		return
	}
	h.openAtStop.mu.Lock()
	defer h.openAtStop.mu.Unlock()
	if c, ok := h.openAtStop.sessions[key]; ok && c.emitted > 0 {
		c.emitted--
	}
}

func (h *HTTP) finishOpenAtStopSession(key any, perConn bool, logger *zap.Logger, localSkipped int) {
	if key == nil || (localSkipped == 0 && !perConn) {
		return
	}
	var sessionSkipped int
	h.openAtStop.mu.Lock()
	if c, ok := h.openAtStop.sessions[key]; ok {
		sessionSkipped = c.skipped
		if perConn {
			delete(h.openAtStop.sessions, key)
			for i, k := range h.openAtStop.order {
				if k == key {
					h.openAtStop.order = append(h.openAtStop.order[:i], h.openAtStop.order[i+1:]...)
					break
				}
			}
		}
	}
	h.openAtStop.mu.Unlock()
	if localSkipped > 0 && logger != nil {
		logger.Warn("V2 HTTP record: per-session open-at-stop mock cap reached; excess open-at-stop exchanges skipped",
			zap.Int("cap", maxOpenAtStopMocksPerSession),
			zap.Int("skipped_on_conn", localSkipped),
			zap.Int("session_skipped", sessionSkipped))
	}
}

// openAtStopFault is the fault of a call still waiting for its first answer
// byte when the recording ended (the stop, the relay's teardown at the stop,
// or the application's own exit): replay holds the call unanswered until the
// application closes or the run ends, matching it only as a last resort when
// no answered recording matches. AppEndedFirst stays false: the application
// did not give up, so its FIN ends the hold at replay.
func openAtStopFault() *models.Fault {
	return &models.Fault{Kind: models.FaultTimeout, OpenAtStop: true, Observed: "no answer by the recording's end"}
}

// openAtStopOnSignal returns openAtStopFault when a recording's stop signal
// woke PeekOrStop while the connection was still open with no response bytes,
// unless a capture hole, an unasked server message, or a pre-stop peer end
// already owns the exchange (which noAnswerFault judges when EOF arrives).
func openAtStopOnSignal(sess *supervisor.Session) *models.Fault {
	if _, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
		return nil
	}
	if sess.ServerSpokeUnasked() {
		return nil
	}
	if clientEndJudges(sess) {
		switch sess.ClientEndNoFault() {
		case supervisor.EndAtStop, supervisor.EndAtExit:
			return openAtStopFault()
		}
		return nil
	}
	if _, ok := sess.FirstPeerEnded(); !ok || sess.EndFollowedStop() {
		return openAtStopFault()
	}
	return nil
}

// openAtStopAfterHeadQuiet is how long the upstream must have sent nothing,
// by capture time, before the recording's stop for openAtStopAfterHead to
// record its answer as held: a long-poll's upstream sent its head when the
// call came and holds the rest until something changes, so its body had
// stopped flowing well before the stop, even for a watch re-armed seconds
// before it; an answer still arriving at the stop (a download) has chunks
// captured right up to it, and is not one the upstream holds. A variable for
// the tests.
var openAtStopAfterHeadQuiet = 2 * time.Second

// openAtStopAfterHead is the fault of a call whose upstream had sent the
// answer's head (and possibly part of its body) and was holding the rest when
// the recording ended: a long-poll that answers its head at once (a config
// watch) or an event stream between events. Recorded as a timeout open at the
// stop after the head (buildFaultAfterHead keeps the head and raw body bytes as
// sent), replay sends the head and delivers any recorded body bytes once to the
// first caller that falls back to the mock, then holds the connection until the
// application closes it or the run ends (serveFault, holdAnswer); subsequent
// fallbacks receive the head only and are held so initial events are never
// replayed twice. Matched, as every open-at-stop recording, only when no
// answered recording matches. Left as nothing records it otherwise, before
// (partAnswerLeftOut: the exchange left out), a replay of the same call had no
// mock and failed at once (a 502) where the upstream held it.
//
// nil unless the head is whole and frames a body (a Content-Length or chunked:
// a body the upstream's close ends is not known to be cut by the stop), no
// chunk of the call was lost (Session.IsMockIncomplete), the stop or the
// application's exit, not a side's giving up, ended the call
// (openAtStopOnSignal), a stop or client-end instant is noted (stopAt), and
// the upstream had sent nothing for openAtStopAfterHeadQuiet by that instant:
// lastHeard is the capture time (ReadAt) of the last chunk of the answer, and
// stopAt the stop's or client-end's capture instant (bodyHeldAtStop,
// streamEndedStopAt).
func openAtStopAfterHead(sess *supervisor.Session, req, resp []byte, lastHeard, stopAt time.Time) *models.Fault {
	return openAtStopAfterHeadWithSpill(sess, req, resp, 0, lastHeard, stopAt)
}

func openAtStopAfterHeadWithSpill(sess *supervisor.Session, req, resp []byte, spilledBodyBytes int64, lastHeard, stopAt time.Time) *models.Fault {
	_, bodyStart, status, headWhole := messageHead(resp, true)
	if !headWhole || status == http.StatusSwitchingProtocols {
		return nil
	}
	method := requestMethod(req)
	if framedHeadOnly(method, status) || tunnelFollows(method, status) || bodyEndsAtClose(resp, method) {
		return nil
	}
	if sess.IsMockIncomplete() || openAtStopOnSignal(sess) == nil {
		return nil
	}
	if lastHeard.IsZero() || stopAt.IsZero() || stopAt.Sub(lastHeard) < openAtStopAfterHeadQuiet {
		return nil
	}
	f := openAtStopFault()
	f.AfterHead = true
	if len(resp) > bodyStart || spilledBodyBytes > 0 {
		f.Observed = "the head and part of the body, then no more of the answer by the recording's end"
	} else {
		f.Observed = "the head, then no more of the answer by the recording's end"
	}
	return f
}

// streamEndedByStop reports whether the recording's stop or the application's
// exit is known to have ended a response stream that ended partway: an end
// was read as the stop's or the exit's: the client's own (ClientEndNoFault
// EndAtStop or EndAtExit), or the upstream's, read first, which records no
// fault only at the stop (EndFollowedStop); or no side's end was read and the
// recording's context is done (Session.RecordingStopping): the relay's
// teardown, which only the recording's stop begins (as noAnswerFault takes
// it). A stream that ended with no such sign is not taken for one the stop
// held open.
func streamEndedByStop(sess *supervisor.Session) bool {
	switch sess.ClientEndNoFault() {
	case supervisor.EndAtStop, supervisor.EndAtExit:
		return true
	}
	first, ended := sess.FirstPeerEnded()
	if !ended {
		return sess.RecordingStopping()
	}
	return first == fakeconn.FromDest && sess.EndFollowedStop()
}

// openAtStopResTimestamp returns the response timestamp for an OpenAtStop mock.
// Because the exchange was still open when the recording stopped, its response
// had not ended before stopAt (or before the last response write or the
// request). Keeping ResTimestampMock >= max(lastResTs, stopAt, reqTs) reflects
// the true open span and prevents Res < Req inversions (which
// pkg.LeaveOutAnsweredBeforeAsked drops at replay) if the request timestamp is
// clamped forward by supervisor.Session.enforceReqMonotonic.
func openAtStopResTimestamp(reqTs, lastResTs, stopAt time.Time) time.Time {
	res := lastResTs
	if res.IsZero() || (!reqTs.IsZero() && res.Before(reqTs)) {
		res = reqTs
	}
	if !stopAt.IsZero() && (res.IsZero() || res.Before(stopAt)) {
		res = stopAt
	}
	return res
}

// streamEndedStopAt reports whether a response stream that ended partway is
// known to have been ended by the recording's stop or the application's exit
// (streamEndedByStop), together with the capture-time instant at which
// openAtStopAfterHead judges the upstream's quiet. When NoteStop recorded a
// stop instant, that instant is used; otherwise any producer-noted stop
// instant (Session.StopBegunInstant, such as during a DaemonSet stop drain
// before NoteStop fires) is used; when the client's end was EndAtExit or
// EndAtStop with no earlier NoteStop instant (for example, an application that
// exited on its own before NotifyGracefulShutdown), the capture instant of the
// client's end (Session.ClientEndAt) is used — never the parser's wall clock.
func streamEndedStopAt(sess *supervisor.Session) (time.Time, bool) {
	if !streamEndedByStop(sess) {
		return time.Time{}, false
	}
	stopAt, hasStop := sess.RecordingStopAt()
	if !hasStop {
		stopAt, _ = sess.StopBegunInstant()
	}
	switch sess.ClientEndNoFault() {
	case supervisor.EndAtStop, supervisor.EndAtExit:
		if endAt := sess.ClientEndAt(); !endAt.IsZero() && (stopAt.IsZero() || endAt.Before(stopAt)) {
			stopAt = endAt
		}
	}
	return stopAt, !stopAt.IsZero()
}

// bodyHeldAtStop decides, once the recording's stop woke the read of a
// response's body, whether the upstream was holding the rest at the stop:
// held is true once the stream's capture is past the stop's instant
// (fakeconn.FakeConn.CapturedPast) with no chunk captured before it left to
// read, and false while one is (it is read on first). The decision goes by
// capture time, as the first byte's does: a parser behind its capture can be
// woken before a body chunk captured before the stop reaches it. err is the
// stream's end or failure met while waiting. With no stop instant noted, stopAt
// is zero, and openAtStopAfterHead records nothing: the wake time is not the
// stop's instant, so no quiet before the stop can be measured.
func bodyHeldAtStop(sess *supervisor.Session) (stopAt time.Time, held bool, err error) {
	stopAt, ok := sess.RecordingStopAt()
	if !ok || stopAt.IsZero() {
		return time.Time{}, true, nil
	}
	for {
		past, wakeCh := sess.DestStream.CapturedPast(stopAt)
		stop := wakeCh
		if past {
			stop = closedStopCh
		}
		c, perr := sess.DestStream.PeekOrStop(stop)
		if errors.Is(perr, fakeconn.ErrStopped) {
			if past {
				return stopAt, true, nil
			}
			continue
		}
		if perr != nil {
			return stopAt, false, perr
		}
		return stopAt, c.ReadAt.IsZero() || c.ReadAt.After(stopAt), nil
	}
}

// noAnswerFault is the fault a call ended in that got no byte of an answer, as
// the relay saw the connection end (Session.FirstPeerEnded), or nil when the
// call is recorded as nothing:
//   - the session closed the stream (err is not io.EOF: the supervisor's
//     abort), or the capture lost part of it (Session.EndedAtHole): nothing
//     is recorded;
//   - the server sent bytes no request asked for before this request
//     (Session.ServerSpokeUnasked: its 408 on a keep-alive connection that
//     idled out as the client sent it): the end that follows is its idle
//     close, which the application's HTTP client meets by retrying the
//     request on a new connection, where it is recorded;
//   - the client's own end judges it (clientEndJudges: it came before the
//     destination's end reached the client, whichever end the relay read
//     first):
//   - EndMayBeFault: the application gave up on the call (its client's
//     timeout) and closed, with no answer (FaultTimeout, AppEndedFirst), on
//     any request of the connection;
//   - EndAtStop or EndAtExit: the recording's stop closed the application
//     or its process exited while the call (such as a long-poll watch) was
//     still waiting for its first answer byte: recorded with OpenAtStop so
//     replay holds it open instead of failing with a 502 (one whose head had
//     come is openAtStopAfterHead's);
//   - EndUnjudged (the macOS and Windows hooks, where nothing distinguishes
//     the client's giving up from its exit): nothing is recorded;
//   - neither side ended it (the relay ended the stream at its teardown when
//     the recording stopped) or the first end followed the stop
//     (Session.EndFollowedStop): recorded with OpenAtStop for the same reason;
//   - the destination's side ended first before any stop: it reset the
//     connection (FaultReset) or closed it (FaultEOF), on the connection's
//     first request only. On a later one that is the keep-alive idle-close
//     race (the server's close met the request), and the client retries as
//     above; and a capture that joined the connection partway
//     (Session.JoinedMidConnection) does not know its first request.
//
// A call cut partway through its answer at the stop is left out instead
// (partAnswerLeftOut).
func noAnswerFault(sess *supervisor.Session, err error, exchanges int) *models.Fault {
	if !errors.Is(err, io.EOF) {
		return nil
	}
	if _, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
		return nil
	}
	if sess.ServerSpokeUnasked() {
		return nil
	}
	if clientEndJudges(sess) {
		switch sess.ClientEndNoFault() {
		case supervisor.EndMayBeFault:
			return &models.Fault{Kind: models.FaultTimeout, AppEndedFirst: true, Observed: "the application closed the connection with no answer"}
		case supervisor.EndAtStop, supervisor.EndAtExit:
			return openAtStopFault()
		}
		return nil
	}
	if _, ok := sess.FirstPeerEnded(); !ok || sess.EndFollowedStop() {
		return openAtStopFault()
	}
	if exchanges != 1 || sess.JoinedMidConnection {
		return nil
	}
	if sess.PeerEnded(fakeconn.FromDest) == supervisor.PeerReset {
		return &models.Fault{Kind: models.FaultReset, Observed: "the upstream reset the connection with no answer"}
	}
	return &models.Fault{Kind: models.FaultEOF, Observed: "the upstream closed the connection with no answer"}
}

// clientEndJudges reports whether a call whose response stream ended before
// the response did is judged by the client's own end
// (Session.ClientEndNoFault), as the relay read it: the client's end came
// before the destination's end reached it, and the relay has read the
// client's end. The relay says so by events, never by which of the two ends
// it read first: the relay ended the stream where the client stopped taking
// what the destination still sent (Session.EndedWhereClientStopped), or its
// look at the client's socket as it read the destination's end found the
// client's side ended (Session.ClientEndedBeforeDest), or it read the
// client's end first. Which end the relay read first is the scheduler's,
// never the app's: an upstream that closes once its last bytes are sent
// (keep-alives off), or that closes on its own with nothing after the
// client's FIN, closes as the client does, and its forwarder can read that
// close first. A client that closed only once it had the destination's end
// (its read of a cut answer ended) is judged by the destination's end. A
// client's end the relay never read (it ended the read itself) leaves the
// call to the end it did read, as before. A client that only half-closed
// (shutdown(SHUT_WR)) is judged by its FIN too, though it may read on: its
// later close of a socket whose FIN is out sends nothing, and the hooks keep
// no record of that release, so nothing tells one that read to the
// destination's end from one that gave up partway, unless the destination
// sent bytes after that close. Its call is recorded as far as it read
// (stopped_reading), or as a timeout, marked as one whose client ended its
// side first (models.Fault.AppEndedFirst), which replay holds past any FIN
// the app sends (holdUntilClosed), before the answer or after it: one that
// read on waits there until its own timeout, never served an end it may not
// have had.
func clientEndJudges(sess *supervisor.Session) bool {
	if sess.PeerEnded(fakeconn.FromClient) == supervisor.PeerOpen {
		return false
	}
	if sess.EndedWhereClientStopped() || sess.ClientEndedBeforeDest() {
		return true
	}
	first, _ := sess.FirstPeerEnded()
	return first == fakeconn.FromClient
}

// partAnswerLeftOut reports the reason an exchange is left out for whose
// response stream ended before the response did (recordV2's streamEnded), when
// the client's own end judges it (clientEndJudges) and records no fault
// (Session.ClientEndNoFault): the recording's stop, the client's process's own
// exit, or an end the hooks cannot judge. Its response is not known to be
// whole: its framing had not ended, or its body is framed by the upstream's
// close, which had not come. And no fault is known to record it with. ok is
// false for any other end, and for a stream that ended at a capture hole
// (Session.EndedAtHole), as in partAnswerFault.
func partAnswerLeftOut(sess *supervisor.Session) (reason string, ok bool) {
	if _, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
		return "", false
	}
	if !clientEndJudges(sess) {
		return "", false
	}
	switch sess.ClientEndNoFault() {
	case supervisor.EndAtStop:
		return supervisor.LeftOutPartwayAtStop, true
	case supervisor.EndAtExit:
		return supervisor.LeftOutPartwayAtExit, true
	case supervisor.EndUnjudged:
		return supervisor.LeftOutPartwayUnjudged, true
	}
	return "", false
}

// partAnswerFault is the fault a call ends in whose response stream ended
// before the response did, as the relay saw the connection end, or nil: the
// destination reset the connection (FaultReset after the head) or closed it
// (FaultTruncate), or the client stopped reading the rest and closed
// (FaultStoppedReading): it closed first, or the relay ended the stream where
// it stopped taking what the destination still sent
// (Session.EndedWhereClientStopped). Those two are one fault, with one
// Observed: what the destination did once the client had closed, the client
// never saw. The client's own end judges it (clientEndJudges): one that
// records no fault records none here, whichever end the relay read first
// (recordV2 leaves the exchange out before this is asked: partAnswerLeftOut).
// Otherwise an end that was the application's stop (Session.EndFollowedStop),
// or a stream that ended at a capture hole, records no fault, as in
// noAnswerFault. buildHTTPMock records the fault only when the response is in
// fact unfinished (FinalHTTP.Fault).
func partAnswerFault(sess *supervisor.Session) *models.Fault {
	if _, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
		return nil
	}
	if clientEndJudges(sess) {
		if sess.ClientEndNoFault() != supervisor.EndMayBeFault {
			return nil
		}
		return stoppedReadingFault()
	}
	if sess.EndFollowedStop() {
		return nil
	}
	if sess.EndedWhereClientStopped() {
		return stoppedReadingFault()
	}
	if _, ok := sess.FirstPeerEnded(); !ok {
		return nil
	}
	if sess.PeerEnded(fakeconn.FromDest) == supervisor.PeerReset {
		return &models.Fault{Kind: models.FaultReset, AfterHead: true, Observed: "the upstream reset the connection partway through the answer"}
	}
	return &models.Fault{Kind: models.FaultTruncate, Observed: "the upstream closed the connection partway through the answer"}
}

// stoppedReadingFault is the fault of a call whose client stopped reading the
// answer partway and closed (partAnswerFault). Its client's end came before
// the destination's (AppEndedFirst): it judged the call (clientEndJudges),
// or the relay found its FIN in before the chunk it did not take
// (Session.EndedWhereClientStopped).
func stoppedReadingFault() *models.Fault {
	return &models.Fault{Kind: models.FaultStoppedReading, AfterHead: true, AppEndedFirst: true, Observed: "the application stopped reading partway through the answer and closed the connection"}
}

// bodyEndsAtClose reports whether resp, a response as readResponseV2 read it to
// the request of method, has a body framed by the upstream's close: its final
// head has come whole (messageHead), it has a body (not framedHeadOnly, nor a
// CONNECT's 2xx, which ends at its head: what follows is the tunnel), and the
// head names neither a Content-Length nor a chunked Transfer-Encoding, as
// readResponseV2 frames it (parseHeaders).
func bodyEndsAtClose(resp []byte, method string) bool {
	head, _, status, ok := messageHead(resp, true)
	if !ok || framedHeadOnly(method, status) || tunnelFollows(method, status) {
		return false
	}
	contentLength, chunked, err := parseHeaders(head, true)
	return err == nil && contentLength < 0 && !chunked
}

// tunnelFollows reports whether a response of status to a request of method
// opens a tunnel: a CONNECT's 2xx, after whose head the connection carries
// the tunnel's bytes (RFC 9110 9.3.6), not its body (RFC 9112 6.3).
func tunnelFollows(method string, status int) bool {
	return method == http.MethodConnect && status/100 == 2
}

// requestTarget is req's request-target, between its request line's first
// and second space: a CONNECT's is the tunnel's host and port (RFC 9112
// 3.2.3).
func requestTarget(req []byte) string {
	line, _, _ := bytes.Cut(req[emptyLinesBefore(req):], []byte("\n"))
	_, rest, _ := strings.Cut(strings.TrimSpace(string(line)), " ")
	target, _, _ := strings.Cut(rest, " ")
	return target
}

// closeEnded reports whether a response's read, which ended at the stream's
// end where streamEnded (io.EOF) and else at its reader's close, ended at the
// upstream's close, the one end of a body framed by it (bodyEndsAtClose): the
// stream ran out, not at a capture hole (Session.EndedAtHole), and the
// upstream's side had ended with its FIN (Session.PeerEnded), which the relay
// marks before it ends the stream; not with its reset, nor with no end of its
// own, as where the relay ends the stream at the recording's stop or when its
// read of a side fails otherwise. An observe-only capture (Opts.SkipTLSMITM),
// with no relay to mark it, says instead that the stream ended because its
// connection did (Session.EndedWithConnection): the client read the body to
// that end.
func closeEnded(sess *supervisor.Session, streamEnded bool) bool {
	if !streamEnded {
		return false
	}
	if _, hole := sess.EndedAtHole(fakeconn.FromDest); hole {
		return false
	}
	if sess.Opts.SkipTLSMITM {
		return sess.EndedWithConnection(fakeconn.FromDest)
	}
	return sess.PeerEnded(fakeconn.FromDest) == supervisor.PeerClosed
}

// recordFault builds and emits the mock of a call that got no answer, with the
// fault it ended in, and ends the connection's recording: its stream has
// ended. The returned bool is true when the exchange was left out due to a
// body spill write failure (with err == nil) so callers that reserved an
// open-at-stop slot can release it.
func (h *HTTP) recordFault(ctx context.Context, sess *supervisor.Session, logger *zap.Logger, m *FinalHTTP, destPort uint, reqTs time.Time, exchName string) (bool, error) {
	mock, err := h.buildHTTPMock(ctx, m, destPort, sess.ClientConnID, sess.Opts)
	var spillErr *respSpillWriteError
	if errors.As(err, &spillErr) {
		reason := supervisor.LeftOutBodySpillFailed + ": " + spillErr.Error()
		if mark, ok := sess.TakeMockIncomplete(); ok {
			reason = mark + ": " + reason
		}
		logger.Warn("V2 HTTP record: response body scratch spill failed on fault mock; exchange left out and connection kept",
			zap.Error(spillErr))
		if exchName == "" {
			exchName = sanitizedExchangeNameFromRawReq(m.Req, fallbackDestForSession(sess))
		}
		sess.ReportLeftOutNamed(&models.Mock{
			Kind: models.HTTP,
			Spec: models.MockSpec{ReqTimestampMock: reqTs, ResTimestampMock: m.ResTimestampMock},
		}, exchName, reason)
		return true, nil
	}
	if err != nil {
		// The error can quote what the application sent (a parser's
		// does): withheld wherever it goes.
		err = utils.WithholdInput(err)
		if exchName == "" {
			exchName = sanitizedExchangeNameFromRawReq(m.Req, fallbackDestForSession(sess))
		}
		sess.ReportStoppedOnNamed(models.HTTP, reqTs, exchName, "http decode error: "+err.Error())
		utils.LogError(logger, err, "V2 HTTP record: failed to build the mock of a call that ended in a fault")
		return false, err
	}
	if mock == nil {
		sess.MarkMockComplete()
		sess.MockHeld()
		return false, nil
	}
	noteFaultRecorded(logger, mock)
	integrations.CallServed(ctx)
	if emitV2(sess, logger, mock) {
		m.recordOne.giveBack()
	}
	return false, nil
}

// leftOutRefusedAtStop is the reason the session leaves out a mock it refused
// as its context ended (supervisor.LeftOutRefusedAtStop).
const leftOutRefusedAtStop = supervisor.LeftOutRefusedAtStop

// emitV2 hands the session m, the mock of an exchange recordV2 read whole,
// whether or not the session's context (Session.Ctx) has ended. Through the
// sync-mock manager, as the agent records (RouteMocksViaSyncMock), it is
// always EmitMockOnShutdown: there it differs from EmitMock only in skipping
// EmitMock's look at the context, which comes after the post-record hooks, so
// a recording's stop that came while the hooks ran would refuse a mock
// captured before the stop, which the supervisor's stop waits for the parser
// to record. Straight to the session's channel: EmitMock while the context
// lasts, EmitMockOnShutdown once it has ended, as at the recording's stop,
// where EmitMock refuses every mock. A mock EmitMock refuses all the same, as
// the context ends between the check and its own, is left out and said so by
// EmitMockOutcome itself (supervisor.LeftOutRefusedAtStop), not dropped:
// EmitMock refuses a mock only for its context's end, after which the
// recording goes on with EmitMockOnShutdown. It returns whether m was lost:
// left out by the session, or dropped by the session's manager as it was
// handed over (EmitMockOutcome), which counted it. A recordOne representative
// lost so is not one: its caller gives its mark back (ptMark.giveBack).
func emitV2(sess *supervisor.Session, logger *zap.Logger, m *models.Mock) (lost bool) {
	if err := m.ValidateSpec(); err != nil {
		if logger != nil {
			logger.Warn("V2 HTTP record: refusing to emit malformed mock",
				zap.String("warningCode", models.CaptureWarningMalformedMock),
				zap.Error(err))
		}
		sess.ReportLeftOut(m, "malformed HTTP mock: "+err.Error())
		return true
	}
	if c := sess.Ctx; sess.RouteMocksViaSyncMock || (c != nil && c.Err() != nil) {
		lost, _ = sess.EmitMockOutcome(m, true)
		return lost
	}
	lost, err := sess.EmitMockOutcome(m, false)
	if err != nil {
		logger.Debug("V2 HTTP record: the session refused a mock as its context ended", zap.Error(err))
		return true
	}
	return lost
}

// faultNoted makes noteFaultRecorded's note once per process.
var faultNoted sync.Once

// noteFaultRecorded says, once per process, at the first call recorded with a
// fault, that keploy records an upstream's fault as itself: a recording made
// before holds what was made of it instead (nothing, or a 504/502 marked
// Keploy-Recorded-Upstream-Error), and replays as before.
func noteFaultRecorded(logger *zap.Logger, mock *models.Mock) {
	faultNoted.Do(func() {
		logger.Warn("keploy now records a call that ended in a fault with the fault itself (a reset, a close, a cut-short "+
			"answer, or the application giving up), and replay gives the application the same fault; recordings made "+
			"before keep what they hold and replay as before",
			zap.String("fault", mock.Spec.Fault.String()))
	})
}

// nextRequestV2 starts the next exchange (Session.NextRequest) and returns the
// chunk its request starts in, not taken (readRequestV2 takes it): what is
// left of a chunk the request before it ended in, when the client pipelined
// them, or the client's next chunk. A chunk with no request bytes, nothing but
// empty lines (emptyLinesBefore), is no part of a request, so it is taken
// first, and the request starts at the client's next chunk: its response is
// what the server sent after that one was captured, and it is the connection's
// first request when the capture began after the CRLF of a request it does not
// have. The request's first chunk therefore always holds request bytes.
func nextRequestV2(sess *supervisor.Session, gap *http1GapState) (fakeconn.Chunk, error) {
	for {
		c, err := sess.ClientStream.Peek()
		if err != nil {
			return fakeconn.Chunk{}, err
		}
		if emptyLinesBefore(c.Bytes) < len(c.Bytes) {
			break
		}
		if gap != nil {
			if gerr := gap.checkClientChunk(c); gerr != nil {
				return fakeconn.Chunk{}, gerr
			}
		}
		if _, err := sess.ClientStream.ReadChunk(); err != nil {
			return fakeconn.Chunk{}, err
		}
	}
	return sess.NextRequest(models.HTTP, false)
}

// readRequestHeadV2Gap reads only the request's header section (up to the blank
// line ending it) onto *finalReq, leaving any body bytes or pipelined next
// request untouched on stream, while checking ClientStream SeqNo continuity
// when gap is non-nil. trailingInChunk is true when the chunk that completed
// the header section already carried bytes past the header end (meaning the
// client transmitted body bytes in the same write without waiting for 100
// Continue).
func (h *HTTP) readRequestHeadV2Gap(stream *fakeconn.FakeConn, finalReq *[]byte, gap *http1GapState) (trailingInChunk bool, err error) {
	maxHdr := pUtil.MaxHTTPHeaderBytes()
	scan := newRequestHeadScanner()
	for {
		if _, bodyStart, _, ok, serr := scan.advance(*finalReq, maxHdr); serr != nil {
			return false, serr
		} else if ok {
			*finalReq = (*finalReq)[:bodyStart]
			dropEmptyLinesBeforeRequest(finalReq)
			return false, nil
		}
		c, perr := stream.Peek()
		if perr != nil {
			return false, perr
		}
		if gap != nil {
			if gerr := gap.checkClientChunk(c); gerr != nil {
				return false, gerr
			}
		}
		from := len(*finalReq)
		*finalReq = append(*finalReq, c.Bytes...)
		_, bodyStart, _, ok, serr := scan.advance(*finalReq, maxHdr)
		if serr != nil {
			_, _ = stream.ReadChunk()
			return false, serr
		}
		if ok {
			trailingInChunk = len(*finalReq) > bodyStart
			*finalReq = (*finalReq)[:bodyStart]
		}
		if len(*finalReq)-from < len(c.Bytes) {
			_, _ = stream.Read((*finalReq)[from:])
		} else {
			_, _ = stream.ReadChunk()
		}
		if ok {
			dropEmptyLinesBeforeRequest(finalReq)
			return trailingInChunk, nil
		}
	}
}

type expectContinueOutcome struct {
	bodyOmitted   bool
	hasPrefetched bool
	respHead      []byte
	firstChunk    fakeconn.Chunk
	writes        []respWrite
	lastRead      time.Time
	lastWritten   time.Time
}

// chunkBefore orders chunks across the two directions of a connection using
// ConnSeq when available, falling back to ReadAt, and breaking ties in favor
// of DestStream so a server refusal is checked before treating queued client
// bytes on a keep-alive connection as a request body.
func chunkBefore(a, b fakeconn.Chunk) bool {
	if a.ConnSeq != 0 && b.ConnSeq != 0 && a.ConnSeq != b.ConnSeq {
		return a.CapturedBefore(b.ConnSeq)
	}
	if !a.ReadAt.IsZero() && !b.ReadAt.IsZero() && !a.ReadAt.Equal(b.ReadAt) {
		return a.ReadAt.Before(b.ReadAt)
	}
	return a.Dir == fakeconn.FromDest
}

// peekEitherStream inspects DestStream and ClientStream without consuming
// bytes, racing both when neither stream currently holds a buffered chunk.
func peekEitherStream(sess *supervisor.Session, stopCh <-chan struct{}) (dChunk fakeconn.Chunk, dErr error, cChunk fakeconn.Chunk, cErr error) {
	dChunk, dErr = sess.DestStream.PeekOrStop(closedStopCh)
	cChunk, cErr = sess.ClientStream.PeekOrStop(closedStopCh)
	if !errors.Is(dErr, fakeconn.ErrStopped) || !errors.Is(cErr, fakeconn.ErrStopped) {
		return dChunk, dErr, cChunk, cErr
	}
	type peekRes struct {
		chunk fakeconn.Chunk
		err   error
	}
	stopRace := make(chan struct{})
	var closeOnce sync.Once
	cancelRace := func() { closeOnce.Do(func() { close(stopRace) }) }

	dCh := make(chan peekRes, 1)
	cCh := make(chan peekRes, 1)
	go func() {
		c, err := sess.DestStream.PeekOrStop(stopRace)
		dCh <- peekRes{chunk: c, err: err}
		cancelRace()
	}()
	go func() {
		c, err := sess.ClientStream.PeekOrStop(stopRace)
		cCh <- peekRes{chunk: c, err: err}
		cancelRace()
	}()

	select {
	case res := <-dCh:
		dChunk, dErr = res.chunk, res.err
		cancelRace()
		cres := <-cCh
		cChunk, cErr = cres.chunk, cres.err
	case res := <-cCh:
		cChunk, cErr = res.chunk, res.err
		cancelRace()
		dres := <-dCh
		dChunk, dErr = dres.chunk, dres.err
	case <-stopCh:
		cancelRace()
		dres := <-dCh
		cres := <-cCh
		dChunk, dErr = dres.chunk, dres.err
		cChunk, cErr = cres.chunk, cres.err
	}
	return dChunk, dErr, cChunk, cErr
}

// inspectDestContinueV2 reads response header sections from dest until it sees
// either 100 Continue (bodyOmitted=false, discarding the interim 100 header so
// the caller reads the client body and then the final response) or a non-1xx
// response. Non-100 1xx interims (e.g. 103) are skipped before deciding.
//
// Refusal boundary (matching HTTP/2 Expect: 100-continue semantics):
//   - Final status >= 300 without 100 Continue is a refusal at the response
//     HEADERS boundary (bodyOmitted=true, final header preserved in respHead).
//   - Final 2xx (200..299) is measured at the response END boundary
//     (Content-Length satisfied, terminating chunk, or head-only response):
//     if the client sends body bytes while the 2xx response is still open
//     (e.g. a full-duplex headers-first 200 upload), it is ordinary
//     (bodyOmitted=false, prefetched headers/partial body preserved in
//     respHead so recordV2 reads the client body and finishes the response);
//     if the 2xx response ends completely before any client body byte arrives
//     (answer-before-body), bodyOmitted=true.
func inspectDestContinueV2(sess *supervisor.Session, reqMethod string, stopCh <-chan struct{}, gap *http1GapState) (expectContinueOutcome, error) {
	dest := sess.DestStream
	maxHdr := pUtil.MaxHTTPHeaderBytes()
	totalHdrBytes := 0
	for {
		var headBuf []byte
		var first fakeconn.Chunk
		var firstSet bool
		var writes []respWrite
		var lastRead time.Time
		var lastWritten time.Time
		scan := newSingleSectionHeadScanner()
		for {
			c, err := dest.PeekOrStop(stopCh)
			if err != nil {
				if errors.Is(err, fakeconn.ErrStopped) {
					return expectContinueOutcome{
						bodyOmitted:   true,
						hasPrefetched: firstSet,
						respHead:      headBuf,
						firstChunk:    first,
						writes:        writes,
						lastRead:      lastRead,
						lastWritten:   lastWritten,
					}, nil
				}
				return expectContinueOutcome{}, err
			}
			if gap != nil && gap.checkDestGap(dest, c) {
				return expectContinueOutcome{}, errHTTP1ResponseGap
			}
			if !firstSet {
				first = c
				firstSet = true
			}
			if gap != nil {
				gap.commitDestChunk(c)
			}
			from := len(headBuf)
			headBuf = append(headBuf, c.Bytes...)
			remaining := maxHdr - totalHdrBytes
			if remaining <= 0 {
				_, _ = dest.ReadChunk()
				return expectContinueOutcome{}, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", pUtil.ErrHTTPHeaderTooLarge, maxHdr)
			}
			_, end, _, ok, serr := scan.advance(headBuf, remaining)
			if serr != nil {
				_, _ = dest.ReadChunk()
				return expectContinueOutcome{}, fmt.Errorf("%w (%d bytes; set KEPLOY_HTTP_MAX_HEADER_BYTES to raise)", pUtil.ErrHTTPHeaderTooLarge, maxHdr)
			}
			if ok {
				headBuf = headBuf[:end]
			}
			if len(headBuf)-from < len(c.Bytes) {
				_, _ = dest.Read(headBuf[from:])
			} else {
				_, _ = dest.ReadChunk()
			}
			if !c.ReadAt.IsZero() {
				lastRead = c.ReadAt
			}
			if !c.WrittenAt.IsZero() {
				lastWritten = c.WrittenAt
			}
			noteWrite(&writes, len(headBuf), c.WrittenAt)
			if ok {
				totalHdrBytes += len(headBuf)
				break
			}
		}
		status := responseStatus(headBuf)
		if status == http.StatusContinue {
			return expectContinueOutcome{bodyOmitted: false}, nil
		}
		if pUtil.IsInterimStatus(status) {
			// After a non-100 interim (e.g. 103 Early Hints), the client may
			// time out waiting for 100 Continue and transmit its body before
			// the next response headers arrive.
			dChunk, dErr, cChunk, cErr := peekEitherStream(sess, stopCh)
			if cErr == nil && (dErr != nil || !chunkBefore(dChunk, cChunk)) {
				return expectContinueOutcome{bodyOmitted: false}, nil
			}
			continue
		}
		if status >= http.StatusMultipleChoices {
			return expectContinueOutcome{
				bodyOmitted:   true,
				hasPrefetched: true,
				respHead:      headBuf,
				firstChunk:    first,
				writes:        writes,
				lastRead:      lastRead,
				lastWritten:   lastWritten,
			}, nil
		}

		// Non-refusal 2xx (or 101): check whether the response ends before any
		// client body byte arrives, keeping any prefetched bytes in respBuf.
		respBuf := headBuf
		frame := &messageFrame{response: true, reqMethod: reqMethod, body: chunkedBody{response: true}}
		for {
			_, done, ferr := frame.end(respBuf)
			if ferr != nil {
				return expectContinueOutcome{}, ferr
			}
			if done {
				return expectContinueOutcome{
					bodyOmitted:   true,
					hasPrefetched: true,
					respHead:      respBuf,
					firstChunk:    first,
					writes:        writes,
					lastRead:      lastRead,
					lastWritten:   lastWritten,
				}, nil
			}

			dChunk, dErr, cChunk, cErr := peekEitherStream(sess, stopCh)
			if cErr == nil && (dErr != nil || !chunkBefore(dChunk, cChunk)) {
				// Client transmitted body bytes while the 2xx response is still
				// open (full-duplex headers-first upload): keep the request body
				// and the prefetched response prefix.
				return expectContinueOutcome{
					bodyOmitted:   false,
					hasPrefetched: true,
					respHead:      respBuf,
					firstChunk:    first,
					writes:        writes,
					lastRead:      lastRead,
					lastWritten:   lastWritten,
				}, nil
			}
			if dErr != nil && !errors.Is(cErr, fakeconn.ErrStopped) && errors.Is(dErr, fakeconn.ErrStopped) {
				// Client hit EOF/Close without sending any body bytes while the
				// server is still finishing the 2xx response: wait for DestStream.
				dChunk, dErr = dest.PeekOrStop(stopCh)
			}
			if dErr != nil {
				if errors.Is(dErr, io.EOF) || errors.Is(dErr, fakeconn.ErrClosed) || errors.Is(dErr, fakeconn.ErrStopped) {
					return expectContinueOutcome{
						bodyOmitted:   true,
						hasPrefetched: true,
						respHead:      respBuf,
						firstChunk:    first,
						writes:        writes,
						lastRead:      lastRead,
						lastWritten:   lastWritten,
					}, nil
				}
				return expectContinueOutcome{}, dErr
			}
			if gap != nil && gap.checkDestGap(dest, dChunk) {
				return expectContinueOutcome{}, errHTTP1ResponseGap
			}
			if gap != nil {
				gap.commitDestChunk(dChunk)
			}

			from := len(respBuf)
			respBuf = append(respBuf, dChunk.Bytes...)
			endPos, doneNow, ferr := frame.end(respBuf)
			if ferr != nil {
				_, _ = dest.ReadChunk()
				return expectContinueOutcome{}, ferr
			}
			if doneNow && endPos < len(respBuf) {
				respBuf = respBuf[:endPos]
			}
			if len(respBuf)-from < len(dChunk.Bytes) {
				_, _ = dest.Read(respBuf[from:])
			} else {
				_, _ = dest.ReadChunk()
			}
			if !dChunk.ReadAt.IsZero() {
				lastRead = dChunk.ReadAt
			}
			if !dChunk.WrittenAt.IsZero() {
				lastWritten = dChunk.WrittenAt
			}
			noteWrite(&writes, len(respBuf), dChunk.WrittenAt)
		}
	}
}

// resolveExpectContinueV2 resolves an Expect: 100-continue handshake on V2
// streams by observing both DestStream and ClientStream without blocking on
// an unsent body when the server refuses with a final response (e.g. 413).
func resolveExpectContinueV2(sess *supervisor.Session, reqMethod string, reqTs time.Time, gap *http1GapState) (expectContinueOutcome, error) {
	stopCh := sess.RecordingStop(reqTs)
	dChunk, dErr, cChunk, cErr := peekEitherStream(sess, stopCh)

	// If both streams already hold chunks, compare capture order: a server
	// response captured before the next client chunk resolves 100 vs refusal
	// (crucial on keep-alive connections where the next request is already
	// queued in ClientStream).
	if dErr == nil && cErr == nil {
		if chunkBefore(dChunk, cChunk) {
			return inspectDestContinueV2(sess, reqMethod, stopCh, gap)
		}
		// Client transmitted body bytes before the server answered (eager or
		// ExpectContinueTimeout).
		return expectContinueOutcome{bodyOmitted: false}, nil
	}
	if dErr == nil {
		return inspectDestContinueV2(sess, reqMethod, stopCh, gap)
	}
	if cErr == nil {
		return expectContinueOutcome{bodyOmitted: false}, nil
	}
	// Client reached EOF/Close before any response chunk was buffered yet:
	// wait for DestStream so a 413 arriving after the client closed is still
	// captured instead of silently dropped.
	if !errors.Is(cErr, fakeconn.ErrStopped) && errors.Is(dErr, fakeconn.ErrStopped) {
		_, waitErr := sess.DestStream.PeekOrStop(stopCh)
		if waitErr == nil {
			return inspectDestContinueV2(sess, reqMethod, stopCh, gap)
		}
		if errors.Is(waitErr, fakeconn.ErrStopped) || errors.Is(waitErr, io.EOF) || errors.Is(waitErr, fakeconn.ErrClosed) {
			return expectContinueOutcome{bodyOmitted: true}, nil
		}
		return expectContinueOutcome{}, waitErr
	}
	// Server closed or recording stopped before any answer arrived: let the
	// response-side noAnswerFault / OpenAtStop path handle it without reading
	// an unsent body.
	if errors.Is(dErr, io.EOF) || errors.Is(dErr, fakeconn.ErrClosed) || errors.Is(dErr, fakeconn.ErrStopped) {
		return expectContinueOutcome{bodyOmitted: true}, nil
	}
	return expectContinueOutcome{}, dErr
}

// readRequestV2 is the V2 counterpart of HandleChunkedRequests. It reads the
// rest of an HTTP/1 request from stream onto *finalReq, which holds what of it
// was read before, and no byte past its end (readMessageV2): the bytes after it
// are the next request's, when the client pipelined them. The empty lines
// before its request line are dropped (dropEmptyLinesBeforeRequest).
//
// Returns io.EOF if stream closes before the body is fully consumed.
// Returns a decode error for malformed Content-Length / body framing.
func (h *HTTP) readRequestV2(stream *fakeconn.FakeConn, finalReq *[]byte) error {
	return h.readRequestV2Gap(stream, finalReq, nil)
}

func (h *HTTP) readRequestV2Gap(stream *fakeconn.FakeConn, finalReq *[]byte, gap *http1GapState) error {
	var onChunk func(fakeconn.Chunk) error
	if gap != nil {
		onChunk = gap.checkClientChunk
	}
	if _, err := readMessageV2OrStopWithHook(stream, finalReq, &messageFrame{}, nil, nil, nil, onChunk); err != nil {
		return err
	}
	dropEmptyLinesBeforeRequest(finalReq)
	return nil
}

// readResponseV2 is the V2 counterpart of handleChunkedResponses. It reads the
// rest of an HTTP/1 response from stream onto *finalResp, as readRequestV2
// reads a request (messageFrame frames it: past any interim 1xx, by its
// Content-Length, its chunked framing, or to the stream's end), and returns
// the WrittenAt of the last chunk it took bytes of. It does NOT write to any
// client connection — the relay owns forwarding on the V2 path.
//
// Returns (lastWrittenAt, err). err may be io.EOF for the legitimate
// "server closed after sending a full response" case; the caller
// decides whether to emit a mock.
func (h *HTTP) readResponseV2(stream *fakeconn.FakeConn, finalResp *[]byte, reqMethod string) (time.Time, error) {
	var writes []respWrite
	return h.readResponseWrites(stream, finalResp, reqMethod, &writes)
}

// readResponseWrites is readResponseV2 that also notes, in writes, where in
// *finalResp each chunk it took bytes of ended and when the relay wrote it to
// the client (respWrite): the answer's marks (answerMarks). The answer to a
// HEAD, a 204, a 304 and a 101 is its head alone whatever its headers say
// (framedHeadOnly), and so is a CONNECT's 2xx (tunnelFollows): what came after
// the head in its read is no part of it (a 101's: the switched-to protocol's;
// a CONNECT's 2xx: the tunnel's), and stays on the stream.
func (h *HTTP) readResponseWrites(stream *fakeconn.FakeConn, finalResp *[]byte, reqMethod string, writes *[]respWrite) (time.Time, error) {
	return readMessageV2(stream, finalResp, &messageFrame{response: true, reqMethod: reqMethod, body: chunkedBody{response: true}}, writes)
}

// readMessageV2 takes the rest of one HTTP/1 message off stream onto *msg,
// which holds what of it was taken before, chunk by chunk, and no byte past
// the message's end, which frame finds. A client that pipelines its requests
// (HTTP/1.1: it sends the next before the answer to the one before comes)
// writes them in one write as often as not, and a server writes its answers
// back to back, so a chunk can hold the end of one message and the start of
// the next: what follows the end stays on the stream, with its chunk's times,
// for the next message's read. Taking whole chunks recorded only the first
// message of such a chunk, and the rest of the pipeline was lost.
//
// When writes is not nil, it notes where in *msg each chunk it took bytes of
// ended, and that chunk's WrittenAt (noteWrite). It returns the WrittenAt of
// the last chunk it took bytes of (zero when none carried one), and frame's
// error or the stream's, the message unfinished.
func readMessageV2(stream *fakeconn.FakeConn, msg *[]byte, frame *messageFrame, writes *[]respWrite) (time.Time, error) {
	return readMessageV2OrStop(stream, msg, frame, writes, nil, nil)
}

// readMessageV2OrStop is readMessageV2 that returns fakeconn.ErrStopped, with
// the message unfinished and nothing of it lost, once stop is closed while no
// chunk is pending on the stream (fakeconn.FakeConn.PeekOrStop): a call that
// read on there resumes with the same frame and msg. A nil stop never stops.
// When lastRead is not nil, it is set to the capture time (ReadAt) of each
// chunk taken that carries one.
func readMessageV2OrStop(stream *fakeconn.FakeConn, msg *[]byte, frame *messageFrame, writes *[]respWrite, stop <-chan struct{}, lastRead *time.Time) (time.Time, error) {
	return readMessageV2OrStopWithHook(stream, msg, frame, writes, stop, lastRead, nil)
}

func readMessageV2OrStopWithHook(stream *fakeconn.FakeConn, msg *[]byte, frame *messageFrame, writes *[]respWrite, stop <-chan struct{}, lastRead *time.Time, onChunk func(fakeconn.Chunk) error) (time.Time, error) {
	return readMessageV2OrStopWithOpenTracker(stream, msg, frame, writes, stop, lastRead, onChunk, nil)
}

func readMessageV2OrStopWithOpenTracker(stream *fakeconn.FakeConn, msg *[]byte, frame *messageFrame, writes *[]respWrite, stop <-chan struct{}, lastRead *time.Time, onChunk func(fakeconn.Chunk) error, openTrack *openCallTracker) (time.Time, error) {
	var lastWr time.Time
	_, done, err := frame.end(*msg)
	if openTrack != nil && !done && err == nil && len(*msg) > 0 {
		var initRead time.Time
		if lastRead != nil {
			initRead = *lastRead
		}
		openTrack.onInitialBuffer(frame, *msg, initRead)
	}
	for !done && err == nil {
		// The chunk is looked at before it is taken: only the end of the
		// message, framed with it, says how much of it is the message's.
		c, perr := stream.PeekOrStop(stop)
		if perr != nil {
			return lastWr, perr
		}
		if onChunk != nil {
			if herr := onChunk(c); herr != nil {
				return lastWr, herr
			}
		}
		from := len(*msg)
		*msg = append(*msg, c.Bytes...)
		var end int
		if end, done, err = frame.end(*msg); done {
			*msg = (*msg)[:end]
		}
		// Take what msg holds of the chunk off the stream: a Read takes it
		// from the chunk Peek showed (the same bytes, into the same place),
		// and leaves the rest of the chunk for the next read. The whole of
		// it is taken as a chunk, one with no bytes too, which a Read never
		// takes. Neither fails: the chunk Peek showed is in hand, and only
		// the reader moves the stream (fakeconn.FakeConn).
		if len(*msg)-from < len(c.Bytes) {
			_, _ = stream.Read((*msg)[from:])
		} else {
			_, _ = stream.ReadChunk()
		}
		if !c.WrittenAt.IsZero() {
			lastWr = c.WrittenAt
		}
		if lastRead != nil && !c.ReadAt.IsZero() {
			*lastRead = c.ReadAt
		}
		if writes != nil {
			noteWrite(writes, len(*msg), c.WrittenAt)
		}
		if openTrack != nil && !done && err == nil {
			openTrack.onInMemoryProgress(frame, *msg, from, c.ReadAt)
		}
	}
	return lastWr, err
}

// messageFrame finds where one HTTP/1 message ends as its bytes arrive. The
// header section that governs its body (a response's final one, past any
// interim 1xx: messageHead) says how the body is framed: none (the answer to a
// HEAD, a 204, a 304 or a 101: framedHeadOnly; a CONNECT's 2xx, whose head
// opens a tunnel: tunnelFollows; a request with neither field below), a
// Content-Length, chunked framing (chunkedBody), or, for a response with
// neither, the stream's end.
type messageFrame struct {
	response      bool
	reqMethod     string      // a response's request's method
	body          chunkedBody // frames a chunked body as it arrives
	onHeadDone    func()      // optional hook called once when final headers finish
	headInit      bool
	maxHdr        int
	headScan      headScanner
	headDone      bool
	headErr       error
	headStart     int
	bodyStart     int
	status        int
	contentLength int
	chunked       bool
}

// ensureHead incrementally scans and parses msg's governing header section
// once, caching both the parsed framing fields and any terminal error so
// callers such as large-response spill detection and end share one O(N)
// header scan and enforce KEPLOY_HTTP_MAX_HEADER_BYTES uniformly.
func (f *messageFrame) ensureHead(msg []byte) (head []byte, bodyStart, status int, ok bool, err error) {
	if f.headErr != nil {
		return nil, 0, 0, false, f.headErr
	}
	if f.headDone {
		return msg[f.headStart:f.bodyStart], f.bodyStart, f.status, true, nil
	}
	if !f.headInit {
		if f.response {
			f.headScan = newResponseHeadScanner()
		} else {
			f.headScan = newRequestHeadScanner()
		}
		f.maxHdr = pUtil.MaxHTTPHeaderBytes()
		f.headInit = true
	}
	head, bodyStart, status, ok, serr := f.headScan.advance(msg, f.maxHdr)
	if serr != nil {
		f.headErr = serr
		return nil, 0, 0, false, serr
	}
	if !ok {
		return nil, 0, 0, false, nil
	}
	contentLength, chunked, perr := parseHeaders(head, f.response)
	if perr != nil {
		f.headErr = perr
		return nil, 0, 0, false, perr
	}
	f.headDone = true
	f.headStart = bodyStart - len(head)
	f.bodyStart = bodyStart
	f.status = status
	f.contentLength = contentLength
	f.chunked = chunked
	if f.onHeadDone != nil {
		f.onHeadDone()
	}
	return head, bodyStart, status, true, nil
}

// end reports the length of the message msg starts with, and true, once all
// of it is in msg (bytes after it are the next message's), or false while it
// is not. A body that runs to the stream's end never ends here. msg must only
// grow between calls. A header section net/http's reader refuses
// (parseHeaders: a Content-Length that is not one length, a negative one
// among them), a header section exceeding KEPLOY_HTTP_MAX_HEADER_BYTES, and a
// malformed chunked body are errors. A head-only answer's framing fields are
// read too, as net/http reads them.
func (f *messageFrame) end(msg []byte) (int, bool, error) {
	if !f.headDone {
		_, _, _, ok, err := f.ensureHead(msg)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, nil
		}
	}
	bodyStart := f.bodyStart
	status := f.status
	contentLength := f.contentLength
	chunked := f.chunked
	if f.response && (framedHeadOnly(f.reqMethod, status) || tunnelFollows(f.reqMethod, status)) {
		// What follows the head is no part of the response (a 101's: the
		// switched-to protocol's; a CONNECT's 2xx: the tunnel's).
		return bodyStart, true, nil
	}
	if contentLength >= 0 {
		if len(msg)-bodyStart < contentLength {
			return 0, false, nil
		}
		return bodyStart + contentLength, true, nil
	}
	if chunked {
		done, err := f.body.feed(msg[bodyStart:])
		return bodyStart + f.body.end, done, err
	}
	// Neither field: a request has no body, and a response's runs until the
	// server closes (RFC 9112 §6.3: HTTP/1.0 and "Connection: close").
	return bodyStart, !f.response, nil
}

// errFramingRefused is returned for a message whose header section net/http's
// reader refuses, or frames otherwise than keploy would: keploy does not frame
// it, and it is passed through whole. It names the fields only, not their
// values, which are the app's bytes (see contentLengthValue).
var errFramingRefused = errors.New("the message's header section is one net/http refuses or frames otherwise")

// parseHeaders reads the body framing of the HTTP message whose header section
// is head, as messageHead returns it: a start line (a status line when
// response is true, a request line when not), field lines read as
// headerFields reads them, and the empty line that ends it. contentLength is
// the length its Content-Length gives, or -1 when it has none; chunked is
// whether a "Transfer-Encoding: chunked" frames it, which overrides a
// Content-Length sent with it (RFC 9112 §6.3), so contentLength is -1 then.
// With an error it gives no framing: -1 and false. It reads the framing
// fields of an answer that has no body (a HEAD's, a 1xx, 204 or 304) too, as
// net/http's reader does before it looks at the status: the caller drops that
// framing, and passes through one parseHeaders refuses.
//
// It frames a message only as net/http's reader (ReadRequest, ReadResponse)
// frames it, and refuses (errFramingRefused, or errBadContentLength for a
// value that is no length) one it refuses, so the caller passes it through
// whole rather than end it where its peer does not:
//   - a start line (startLine) or a header section (headerFields) it refuses;
//   - a Content-Length that is not decimal digits below 2^63 ("+5", "-5",
//     "5, 5", "", "9223372036854775808"), or two that differ ("5" and "6",
//     or "5" and "05"); two that are the same are one length;
//   - on HTTP/1.1 and later (HTTP/0.0 is read as HTTP/1.1), a
//     Transfer-Encoding that is not the one coding chunked ("gzip, chunked",
//     or two Transfer-Encoding fields), and a chunked message whose Trailer
//     names Content-Length, Transfer-Encoding or Trailer;
//   - a request with two Host fields.
//
// It also refuses two messages it could frame as net/http does, where that
// framing is not one every peer shares:
//   - a Content-Length or a Transfer-Encoding written with a space before its
//     colon: net/http's server refuses the request, and its client reads the
//     field as another one;
//   - a Transfer-Encoding on a message below HTTP/1.1, which net/http ignores
//     and RFC 9112 §6.1 has a recipient treat as faulty framing.
func parseHeaders(head []byte, response bool) (contentLength int, chunked bool, err error) {
	major, minor, _, ok := startLine(head, response)
	if !ok {
		return -1, false, fmt.Errorf("%w: a start line net/http's reader refuses", errFramingRefused)
	}
	if major == 0 && minor == 0 {
		major, minor = 1, 1 // net/http's reader frames HTTP/0.0 as HTTP/1.1
	}
	contentLength = -1
	var length, coding []byte
	var trailers [][]byte
	lengths, codings, hosts := 0, 0, 0
	var fieldErr error
	// The names are compared in place (token bytes: ASCII), with no copy: a
	// replay frames every request it serves twice (HandleChunkedRequests,
	// then messageFrame), and a recording frames each chunk it reads.
	err = headerFields(head, func(name, value []byte) {
		if field := bytes.TrimRight(name, " "); len(field) != len(name) {
			// A name no other field has, to net/http's reader.
			for _, framing := range []string{"content-length", "transfer-encoding"} {
				if asciiEqualFold(field, framing) {
					fieldErr = fmt.Errorf("%w: a space before a %s field's colon", errFramingRefused, framing)
				}
			}
			return
		}
		switch {
		case asciiEqualFold(name, "host"):
			hosts++
		case asciiEqualFold(name, "trailer"):
			trailers = append(trailers, value)
		case asciiEqualFold(name, "transfer-encoding"):
			coding = value
			codings++
		case asciiEqualFold(name, "content-length"):
			value = trimWhiteSpace(value) // a value's end, which a fold can leave
			n, valueErr := contentLengthValue(string(value))
			switch {
			case valueErr != nil:
				fieldErr = valueErr
			case lengths > 0 && !bytes.Equal(value, length):
				fieldErr = fmt.Errorf("%w: two Content-Length fields that differ", errFramingRefused)
			default:
				contentLength, length = n, value
				lengths++
			}
		}
	})
	if err == nil {
		err = fieldErr
	}
	if err == nil && !response && hosts > 1 {
		err = fmt.Errorf("%w: a request with two Host fields", errFramingRefused)
	}
	if err != nil {
		return -1, false, err
	}
	if codings == 0 {
		return contentLength, false, nil
	}
	if major < 1 || major == 1 && minor < 1 {
		return -1, false, fmt.Errorf("%w: a Transfer-Encoding below HTTP/1.1", errFramingRefused)
	}
	if codings > 1 || !asciiEqualFold(coding, "chunked") {
		return -1, false, fmt.Errorf("%w: a Transfer-Encoding other than the one coding chunked", errFramingRefused)
	}
	for _, names := range trailers {
		if trailerNamesFraming(names) {
			return -1, false, fmt.Errorf("%w: a Trailer that names a framing field", errFramingRefused)
		}
	}
	return -1, true, nil
}

// trailerNamesFraming reports whether names, a Trailer field's value (a list
// of field names), names Content-Length, Transfer-Encoding or Trailer, which
// net/http's reader refuses in a chunked message: a trailer section cannot
// frame the message it ends.
func trailerNamesFraming(names []byte) bool {
	for _, name := range bytes.Split(names, []byte(",")) {
		name = trimWhiteSpace(name)
		if asciiEqualFold(name, "content-length") || asciiEqualFold(name, "transfer-encoding") || asciiEqualFold(name, "trailer") {
			return true
		}
	}
	return false
}

// destPortFromAddr extracts the destination TCP port from a FakeConn's
// RemoteAddr, falling back to 0 if the address is not a TCP address
// (e.g. a net.Pipe under tests). Port is only used for passthrough
// rule matching — 0 reliably matches no rule so tests without real
// sockets still exercise the non-passthrough path.
func destPortFromAddr(conn net.Conn) uint {
	if conn == nil {
		return 0
	}
	addr := conn.RemoteAddr()
	if addr == nil {
		return 0
	}
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return uint(tcp.Port)
	}
	return 0
}

// isPollLaneRequest reports whether the raw HTTP request routes to a
// configured async lane whose type is a poll variant (lane.IsPoll()).
// Matching is by request shape only (host/path/query, via the engine's
// LaneFor), so it is valid at record time before any mock is emitted.
// recordV2 uses it to disarm the supervisor's hang watchdog for long-poll
// connections. Returns false when no async engine is configured or the
// request is malformed.
func (h *HTTP) isPollLaneRequest(rawReq []byte) bool {
	if h.asyncEngine == nil || !h.asyncEngine.HasPollLanes() {
		return false
	}
	parsed, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(rawReq)))
	if err != nil {
		return false
	}
	// Reuse liveReqToMock (the same request→mock shaping the replay LaneFor
	// path uses in decode.go) so record- and replay-time lane matching stay
	// consistent — in particular it leaves URLParams unset so queryOf does the
	// full multi-value query parse rather than a truncated first-value view.
	lane, ok := h.asyncEngine.LaneFor(liveReqToMock(&req{
		method: parsed.Method,
		url:    parsed.URL,
		header: parsed.Header,
	}))
	return ok && lane.IsPoll()
}

// parseFinalResponse parses the response m records: the final one, past any
// interim 1xx responses in front of it (net/http does not skip them), which are
// read off the same reader one after another, so their line endings do not
// matter. One net/http will not read that way (an interim with a malformed
// header line) is framed by its blank lines instead (finalResponse), as it was
// before the interims were read. A response its client read only in part
// (m.RespReadInPart) that does not parse whole is parsed as the client had it
// (responseAsRead, from where the final response begins), and cut reports so.
// What parses as it stands is never read that way: a bare-LF header section,
// which responseAsRead cannot frame, still parses whole.
//
// An interim response is never recorded as the answer: one whose final
// response never arrived (the stream ended after it, in its head, or in the
// final one's status line) is an error wrapping io.ErrUnexpectedEOF, as a
// response cut short is.
func parseFinalResponse(m *FinalHTTP, req *http.Request) (resp *http.Response, cut bool, err error) {
	defer func() {
		// net/http reads a CONNECT's 2xx as a response whose body ends at
		// the close: what follows its head is the tunnel's bytes.
		if err == nil && tunnelFollows(req.Method, resp.StatusCode) {
			resp.Body, resp.ContentLength = http.NoBody, 0
		}
	}()
	rd := bytes.NewReader(m.Resp)
	br := bufio.NewReader(rd)
	interim, final := 0, 0 // final: where the response after the interims begins
	for {
		resp, err = http.ReadResponse(br, req)
		if err != nil || !pUtil.IsInterimStatus(resp.StatusCode) {
			break
		}
		interim = resp.StatusCode // no body: the next response follows it
		final = len(m.Resp) - rd.Len() - br.Buffered()
	}
	if err == nil {
		return resp, false, nil
	}
	if framed, ferr := http.ReadResponse(bufio.NewReader(bytes.NewReader(finalResponse(m.Resp))), req); ferr == nil && !pUtil.IsInterimStatus(framed.StatusCode) {
		return framed, false, nil
	}
	if m.RespReadInPart {
		asRead, rerr := http.ReadResponse(bufio.NewReader(bytes.NewReader(responseAsRead(m.Resp[final:]))), req)
		if rerr == nil && !pUtil.IsInterimStatus(asRead.StatusCode) {
			return asRead, true, nil
		}
	}
	if interim != 0 && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
		return nil, false, fmt.Errorf("parse response: the final response after a %d never arrived whole: %w",
			interim, io.ErrUnexpectedEOF)
	}
	return nil, false, fmt.Errorf("parse response: %w", err)
}

// decompressReadInPart is pkg.Decompress for a body its client read only in
// part: what decodes before the cut, which is as much as the client could
// decode. A body cut before any of it decodes (in the gzip/zstd header, or none
// of it read) decodes to nothing. The cut is expected here, so it is not logged
// as a failure. When decoding fails (corrupt stream, zstd window > 8 MiB) or
// the encoding is unsupported and the bytes are not valid UTF-8, undecoded is
// true and the exact raw bytes are returned so callers store them as binary
// rather than text. Valid UTF-8 bodies under an unsupported encoding stay text
// (undecoded=false). Over-limit bombs still return pkg.ErrDecompressedTooLarge.
func decompressReadInPart(encoding string, data []byte, limit int64) ([]byte, bool, string, error) {
	var r io.Reader
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip":
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return []byte{}, false, "", nil // cut in its header
		}
		if err != nil {
			return data, true, pkg.BodyDecodeErrorReason(err), nil
		}
		defer zr.Close()
		r = zr
	case "br":
		r = brotli.NewReader(bytes.NewReader(data))
	case "zstd":
		zr, err := pkg.NewZstdHTTPReader(bytes.NewReader(data))
		if err != nil {
			return data, true, pkg.BodyDecodeErrorReason(err), nil
		}
		defer zr.Close()
		r = zr
	case "", "identity":
		return data, false, "", nil
	default:
		if utf8.Valid(data) {
			return data, false, "", nil
		}
		return data, true, "unsupported_encoding", nil
	}
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(out)) > limit {
		return nil, false, "", fmt.Errorf("%w of %d bytes (possible decompression bomb)", pkg.ErrDecompressedTooLarge, limit)
	}
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return data, true, pkg.BodyDecodeErrorReason(err), nil
	}
	return out, false, "", nil
}

// recordedDestPort is the destination port a call is recorded and its
// pass-through decided with: the resolved one, opts.DstCfg.Port, where it is
// set. The V2 recorder derives destPort from the DestStream FakeConn, which in
// proxyless (observe-only) capture has no real remote port (0) — breaking
// port-keyed telemetry-passthrough matching. routeEgressToParser sets
// DstCfg.Port authoritatively; equal to the FakeConn port on the proxy path,
// so this is a no-op there.
func recordedDestPort(destPort uint, opts models.OutgoingOptions) uint {
	if opts.DstCfg != nil && opts.DstCfg.Port != 0 {
		return opts.DstCfg.Port
	}
	return destPort
}

// passThroughHost is the host a pass-through rule is matched against: req's
// Host, else its URL's.
func passThroughHost(req *http.Request) string {
	if req.Host == "" && req.URL != nil {
		return req.URL.Host
	}
	return req.Host
}

// passThrough is buildHTTPMock's pass-through decision for req to destPort
// (recordedDestPort): skip where keploy records nothing of the call, as a
// bypass rule (utils.IsPassThrough) or an egress pass-through rule in skip
// mode says; else rule, where an egress pass-through rule matched it
// (matched), which keeps one representative exchange (recordOne).
func (h *HTTP) passThrough(ctx context.Context, req *http.Request, destPort uint, opts models.OutgoingOptions) (skip bool, rule models.PassThroughRule, matched bool) {
	if utils.IsPassThrough(h.Logger, req, destPort, opts) {
		h.Logger.Debug("V2: request is a passThrough, skipping mock emit",
			zap.Any("metadata", utils.GetReqMeta(ctx, req)))
		return true, rule, false
	}
	rule, matched = passThroughRecordDecision(opts, passThroughHost(req), uint32(destPort), req.Method, req.URL, req.Header)
	if matched && rule.Mode == models.PassThroughSkip {
		h.Logger.Debug("egress passthrough: skip mode, not recording", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
		return true, rule, matched
	}
	return false, rule, matched
}

// noteRequestHeadPassThroughState records on sess whether the request whose
// header section is reqHeadBytes is skipped by pass-through rules (or is
// recordable) right after the header section is read. If the parser retires
// while blocked on a skipped call, OnStop uses StopFromNextBytes so the hung
// skipped call suppresses nothing while later traffic on a pooled connection
// still opens an orphan window.
func (h *HTTP) noteRequestHeadPassThroughState(ctx context.Context, sess *supervisor.Session, reqHeadBytes []byte, destPort uint) {
	if sess == nil {
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(reqHeadBytes)))
	if err != nil {
		sess.ClearPassThroughSkip()
		return
	}
	req.Header.Set("Host", req.Host)
	destPort = recordedDestPort(destPort, sess.Opts)
	skip, _, _ := h.passThrough(ctx, req, destPort, sess.Opts)
	if skip {
		sess.NoteCurrentCallSkipped()
	} else {
		sess.ClearPassThroughSkip()
	}
}

// recordsNothing reports whether keploy records nothing of the call whose
// request is reqBytes, to destPort, answered with status, as buildHTTPMock
// decides it: a pass-through (passThrough), or a recordOne rule's call that
// its ptRecorder drops as a duplicate of the representative its endpoint
// has kept (ptRecorder.dropsDuplicate), which it asks without taking: the
// call is not recorded here, so it is no representative. A request that
// does not parse is not known to record nothing.
func (h *HTTP) recordsNothing(ctx context.Context, reqBytes []byte, status int, destPort uint, opts models.OutgoingOptions) bool {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(reqBytes)))
	if err != nil {
		return false
	}
	req.Header.Set("Host", req.Host)
	destPort = recordedDestPort(destPort, opts)
	skip, rule, matched := h.passThrough(ctx, req, destPort, opts)
	return skip || matched && h.ptRecorder.dropsDuplicate(ptRecordKeyOf(opts, req, destPort, rule), status)
}

// ptRecordKeyOf is the endpoint key a recordOne rule's call to destPort
// (recordedDestPort) is deduplicated by (ptRecordKey).
func ptRecordKeyOf(opts models.OutgoingOptions, req *http.Request, destPort uint, rule models.PassThroughRule) string {
	return ptRecordKey(opts.PassThroughScope, req.Method, passThroughHost(req), uint32(destPort), req.URL.Path, rule.QueryKeys, req.URL.Query())
}

// buildHTTPMock constructs a *models.Mock with the same shape the legacy
// parseFinalHTTP produces. Returns (nil, nil) when the request is a
// pass-through (IsPassThrough true) so the caller skips emission.
// Returns a decode error only for malformed HTTP; timestamps are carried
// through unchanged from `m`.
//
// The construction must stay byte-equivalent to parseFinalHTTP. If the
// legacy helper gains a new field, mirror it here. A parity test in
// recordv2_test.go asserts field-by-field equivalence on identical
// input bytes (modulo timestamps, which are allowed to differ because
// legacy uses time.Now() and V2 uses chunk timestamps).
func (h *HTTP) buildHTTPMock(ctx context.Context, m *FinalHTTP, destPort uint, connID string, opts models.OutgoingOptions) (*models.Mock, error) {
	destPort = recordedDestPort(destPort, opts)
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(m.Req)))
	if err != nil {
		// The parser's error quotes the request: withheld, as the error
		// is logged and reported.
		return nil, fmt.Errorf("parse request: %w", utils.WithholdInput(err))
	}
	req.Header.Set("Host", req.Host)
	if m.ReqBodyOmitted && len(req.TransferEncoding) > 0 {
		req.Header.Set("Transfer-Encoding", strings.Join(req.TransferEncoding, ", "))
	}

	var reqBody []byte
	var reqBodyUndecoded bool
	var bodyDecodeErr string
	if req.Body != nil && !m.ReqBodyOmitted {
		reqBody, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, fmt.Errorf("read request body: %w", err)
		}
		if enc := req.Header.Get("Content-Encoding"); enc != "" {
			var undecoded bool
			var reason string
			reqBody, undecoded, reason, err = pkg.DecodeHTTPBody(h.Logger, enc, reqBody, pkg.MaxDecompressedSize)
			if err != nil {
				return nil, fmt.Errorf("decompress request body: %w", err)
			}
			if undecoded {
				reqBodyUndecoded = true
				bodyDecodeErr = reason
			}
		}
	}

	// fault is the fault the mock is recorded with (FinalHTTP.Fault): one
	// before any answer always, one after the head only once the response
	// is known to be unfinished.
	var fault *models.Fault
	var respParsed *http.Response
	var cut bool
	spilled := m.RespBodySpill != nil
	if m.Fault != nil && !m.Fault.SendsHead() {
		// No answer: nothing to parse, and no response to record.
		fault = m.Fault
		respParsed = &http.Response{Header: http.Header{}}
	} else if spilled {
		if respParsed, cut, err = parseSpilledResponse(m, req); err != nil {
			return nil, err
		}
	} else if respParsed, cut, err = parseFinalResponse(m, req); err != nil {
		return nil, err
	}

	var respBody []byte
	var respBodyUndecoded bool
	// wire is the body as the server sent it, encoded (respBody once decoded):
	// what a digest over the encoded bytes was computed over.
	var wire []byte
	if respParsed.Body != nil {
		enc := respParsed.Header.Get("Content-Encoding")
		streamDecoded := false
		if spilled && enc != "" && m.Fault == nil && !m.RespReadInPart && !responseHasNoBody(req.Method, respParsed.StatusCode) {
			var decErr error
			respBody, streamDecoded, decErr = decodeSpilledHTTPBody(ctx, respParsed, enc, pkg.MaxDecompressedSize)
			if decErr != nil {
				return nil, fmt.Errorf("decompress response body: %w", decErr)
			}
			if !streamDecoded {
				// Re-open the spilled response cleanly for the raw/fallback decode path.
				if respParsed, cut, err = parseSpilledResponse(m, req); err != nil {
					return nil, err
				}
			}
		}
		if !streamDecoded {
			var availBodyBytes int64
			if spilled {
				availBodyBytes = m.RespBodySpill.Size()
			} else {
				availBodyBytes = int64(len(m.Resp))
			}
			respBody, err = readResponseBodyExact(ctx, respParsed, req.Method, spilled, availBodyBytes)
			var spillErr *respSpillWriteError
			if errors.As(err, &spillErr) {
				return nil, spillErr
			}
			if m.Fault != nil && m.Fault.Kind == models.FaultStoppedReading {
				// The app stopped reading partway (partAnswerFault): its body is
				// recorded as far as it read it, decoded, under a whole answer's
				// head (the Content-Length set below), with the fault, which
				// keeps the upstream's framing of the body, and replay sends it
				// so, without the end (serveFault). Cut short of its
				// framing, or after its last chunk (in the trailer section, which
				// net/http reads to its own error: it has all of its content), or
				// close-delimited (a close is its end, which the app never saw),
				// it is unfinished. A response that came whole before the app
				// closed (one with no body by rule, past which the upstream sent
				// bytes the app did not take) has no fault.
				inTrailer := m.RespSpillInTrailer
				if !spilled {
					inTrailer = lastChunkRead(m.Resp)
				}
				if errors.Is(err, io.ErrUnexpectedEOF) || err != nil && inTrailer ||
					err == nil && closeDelimited(respParsed, req.Method) {
					f := *m.Fault
					f.ContentLength, f.Chunked = max(respParsed.ContentLength, 0), len(respParsed.TransferEncoding) > 0
					fault, cut, err = &f, true, nil
				}
			} else if m.Fault != nil && (errors.Is(err, io.ErrUnexpectedEOF) ||
				err == nil && m.Fault.Kind != models.FaultTruncate && closeDelimited(respParsed, req.Method)) {
				// The answer ended unfinished, in a fault: its body was cut short
				// of its framing, or it is close-delimited and the upstream reset
				// it (a close is its end). Recorded as the upstream sent it, its
				// head as it came (Content-Length and Transfer-Encoding as sent)
				// and its body as the bytes on the wire, undecoded, so replay
				// sends the same bytes and then the fault.
				return h.buildFaultAfterHead(ctx, m, req, respParsed, destPort, connID, opts)
			}
			// A body its client read in part is recorded as far as it read it:
			// ReadAll returns what it read before the cut. Replay serves it with
			// its own length (the Content-Length set below).
			if err != nil {
				if !m.RespReadInPart || !errors.Is(err, io.ErrUnexpectedEOF) {
					return nil, fmt.Errorf("read response body: %w", err)
				}
				cut = true
			}
			wire = respBody
			if enc != "" {
				// Read in part, a body with no length of its own (close-delimited)
				// cannot be known to be whole either: it decodes as far as it goes.
				// A whole one decodes the same either way.
				//
				// Not a response with no body by rule (to a HEAD, a 204, a 304):
				// its encoding describes a body it does not carry, and it is
				// recorded, or not, as a whole one is.
				var undecoded bool
				var reason string
				if (cut || m.RespReadInPart) && !responseHasNoBody(req.Method, respParsed.StatusCode) {
					respBody, undecoded, reason, err = decompressReadInPart(enc, respBody, pkg.MaxDecompressedSize)
					if undecoded {
						h.Logger.Warn("failed to decode partial HTTP response body; storing raw bytes as binary",
							zap.String("encoding", enc),
							zap.String("reason", reason),
							zap.Int("raw_bytes", len(respBody)))
					}
				} else {
					respBody, undecoded, reason, err = pkg.DecodeHTTPBody(h.Logger, enc, respBody, pkg.MaxDecompressedSize)
				}
				if err != nil {
					return nil, fmt.Errorf("decompress response body: %w", err)
				}
				if undecoded {
					respBodyUndecoded = true
					bodyDecodeErr = reason
				}
			}
		} else {
			wire = respBody
		}
		// A response with no body by rule (to a HEAD, a 1xx, 204 or 304)
		// keeps the Content-Length it was sent with: a HEAD's is the size of
		// the body a GET gets (an S3 client's Stat), not its own 0.
		// Nor is one set on a CONNECT's 2xx, whose head opens a tunnel
		// (RFC 9110 9.3.6: it carries no Content-Length).
		if !responseHasNoBody(req.Method, respParsed.StatusCode) && !tunnelFollows(req.Method, respParsed.StatusCode) {
			respParsed.Header.Set("Content-Length", strconv.Itoa(len(respBody)))
		}
		// http.ReadResponse strips "Connection: close" from respParsed.Header
		// into respParsed.Close. For refused Expect: 100-continue responses
		// (e.g. 413), preserving Connection: close on the recorded mock is
		// essential so replay closes the socket and HTTP/1.1 clients (like
		// Go's net/http Transport) abort the unsent upload instead of reading
		// the request body to keep the connection reusable.
		if m.ReqBodyOmitted && respParsed.Close {
			if existing := respParsed.Header.Get("Connection"); existing == "" {
				respParsed.Header.Set("Connection", "close")
			} else if !hasToken([]byte(existing), "close") {
				respParsed.Header.Set("Connection", existing+", close")
			}
		}
		// The app read the head and this much of the body (decoded), the
		// bytes replay sends before it holds the connection. A fault set by
		// now is the stopped_reading one above: one before the head has no
		// body to read.
		if fault != nil {
			fault.BodyBytes = int64(len(respBody))
		}
	}
	// When each part of the answer reached the client: replay writes each
	// part at its place. A whole answer the upstream ended in a fault after
	// it is recorded with
	// no fault, and is placed as any whole answer; one its client read in
	// part (the only answer cut short that is recorded) has no place for the
	// rest it did not read.
	var marks *models.HTTPAnswerMarks
	if fault == nil && !m.RespReadInPart && !respBodyUndecoded {
		if spilled {
			marks = answerMarksSpilled(m.Resp, m.RespBodySpill, m.RespWrites, respParsed.Header.Get("Content-Encoding"), len(respBody))
		} else {
			marks = answerMarks(m.Resp, m.RespWrites, respParsed.Header.Get("Content-Encoding"), len(respBody))
		}
	}
	// Release large raw response buffers before finalizing the mock so
	// multi-MiB non-spilled responses do not keep both m.Resp and respBody
	// alive simultaneously. Small caller-owned m.Resp slices are preserved.
	if int64(len(m.Resp)) >= largeRespSpillThreshold {
		m.Resp = nil
	}

	meta := map[string]string{
		"name":      "Http",
		"type":      models.HTTPClient,
		"operation": req.Method,
		"connID":    connID,
	}
	if reqBodyUndecoded || respBodyUndecoded {
		meta[models.MetadataBodyUndecoded] = "true"
		if bodyDecodeErr != "" {
			meta[models.MetadataBodyDecodeError] = bodyDecodeErr
		}
	}
	if isHTTPExchangeTLS(opts.DstCfg, nil, opts.TLS || m.TLS, req.URL) {
		meta["tls"] = "true"
	}
	if m.ReqBodyOmitted && (fault == nil || !fault.OpenAtStop) {
		meta[models.MetadataExpectContinueRefused] = "true"
	}
	skip, rule, matched := h.passThrough(ctx, req, destPort, opts)
	if skip {
		return nil, nil
	}

	// Telemetry / noisy-egress passthrough (config-driven via
	// opts.PassThroughPorts/Hosts, with built-in defaults as "skip"):
	//   - skip:      do not record (live telemetry, not a dependency).
	//   - recordOne: keep ONE representative exchange per (method,host,port,path),
	//                preferring the first 2xx, tagged type:config so it becomes a
	//                session-lifetime mock served body-agnostically on replay.
	var ptRecordOne bool
	var ptKey string
	{
		if matched {
			// recordOne: defer the dedup decision to emit time (below) so a later
			// drop can't burn the one representative and leave zero mocks.
			ptRecordOne = true
			ptKey = ptRecordKeyOf(opts, req, destPort, rule)
			meta["type"] = "config"
			meta["passthrough"] = string(models.PassThroughRecordOne)
		}
	}
	// A CORS preflight the server allowed, under the proven switch, is a
	// phase of the call it guards (corsPreflightPhase): protocol-phase, served
	// to any test as often as asked, owned by none.
	preflight := corsPreflightPhase(req, respParsed.StatusCode)
	if preflight {
		meta["type"] = "config"
	}

	// The digest headers the body matched as the server sent it, which a
	// replay recomputes over the body it sends (models.MetadataBodyDigestsKey),
	// once the exchange is known to be recorded: passthrough traffic is not.
	// Not of a body its client read only in part: no digest is of a part.
	if !cut && !m.RespReadInPart && !respBodyUndecoded {
		if note := bodydigest.Note(pkg.ToYamlHTTPHeader(respParsed.Header), respBody, wire); note != "" {
			meta[models.MetadataBodyDigestsKey] = note
		}
	}

	// The lifetime the mock is stated (models.MetadataLifetimeKey), beside the
	// type tag older replayers read: an exchange is the data of the test it
	// was made in, a recordOne representative and an allowed CORS preflight
	// (corsPreflightPhase) are served to every test.
	ptLifetime := models.LifetimePerTest
	meta[models.MetadataLifetimeKey] = models.MetadataLifetimePerTest
	if ptRecordOne || preflight {
		ptLifetime = models.LifetimeSession
		meta[models.MetadataLifetimeKey] = models.MetadataLifetimeSession
	}
	var reqBodyText string
	var reqBodyRaw models.BinaryBytes
	if reqBodyUndecoded {
		reqBodyRaw = models.BinaryBytes(reqBody)
	} else {
		reqBodyText = string(reqBody)
	}
	var respBodyText string
	var respBodyRaw models.BinaryBytes
	if respBodyUndecoded {
		respBodyRaw = models.BinaryBytes(respBody)
	} else {
		respBodyText = bytesToStringOwned(respBody)
	}
	mock := &models.Mock{
		Version: models.GetVersion(),
		Name:    "mocks",
		Kind:    models.HTTP,
		Spec: models.MockSpec{
			Metadata: meta,
			HTTPReq: &models.HTTPReq{
				Method:        models.Method(req.Method),
				ProtoMajor:    req.ProtoMajor,
				ProtoMinor:    req.ProtoMinor,
				URL:           req.URL.String(),
				Header:        pkg.ToYamlHTTPHeader(req.Header),
				Body:          reqBodyText,
				BodyRaw:       reqBodyRaw,
				BodyUndecoded: reqBodyUndecoded,
				URLParams:     pkg.URLParams(req),
			},
			HTTPResp: &models.HTTPResp{
				StatusCode:    respParsed.StatusCode,
				StatusMessage: customReason(respParsed),
				Header:        pkg.ToYamlHTTPHeader(respParsed.Header),
				Body:          respBodyText,
				BodyRaw:       respBodyRaw,
				BodyUndecoded: respBodyUndecoded,

				// Replay serves this response: keep what it takes to serve a
				// repeated header (Set-Cookie) on its own lines.
				HeaderLineLengths: pkg.ToYamlHTTPHeaderLineLengths(respParsed.Header),
				Marks:             marks,
			},
			Fault:            fault,
			Created:          time.Now().Unix(),
			ReqTimestampMock: m.ReqTimestampMock,
			ResTimestampMock: m.ResTimestampMock,
		},
		TestModeInfo: models.TestModeInfo{
			Lifetime:        ptLifetime,
			LifetimeDerived: true,
		},
	}
	// Under the proven switch, the clock the request's stamp is on
	// (FinalHTTP.ReqClock), as keploy/integrations' Mongo v2 recorder names
	// its own: so a set that holds recordings of two record runs (a partial
	// record keeps the tests it did not record anew) orders this call only
	// against its own run's recordings (the replay's teardown bound). A
	// stamp the producer did not take names none, and the mock gets no
	// clock: an untrusted stamp never routes. Without the switch nothing is
	// written. The origin is the mock's own: the agent adds the process that
	// made the call to it, keeping its clock (starts.Registry.StampOrigin).
	if provenswitch.On() {
		if id := fakeconn.ClockID(m.ReqClock); id != "" {
			mock.Origin = &models.Origin{Clock: id}
		}
	}
	// recordOne dedup, committed only now that a mock is actually being emitted.
	// It is m's (FinalHTTP.recordOne), given back if the recording loses the
	// mock as it is handed over.
	if ptRecordOne && h.ptRecorder != nil {
		if m.recordOne = h.ptRecorder.take(ptKey, respParsed.StatusCode); m.recordOne == nil {
			h.Logger.Debug("egress passthrough: recordOne, dropping duplicate telemetry mock", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
			return nil, nil
		}
	}
	return mock, nil
}

// buildFaultAfterHead builds the mock of a call whose answer the upstream cut
// short after its head (FinalHTTP.Fault, Fault.SendsHead): the response's head
// as it came, Content-Length and Transfer-Encoding as sent, its body as the
// bytes the upstream sent on the wire, undecoded, and the fault, with
// BodyBytes their count. Replay sends the head and those bytes, then enacts the
// fault. It is buildHTTPMock again with no answer to read, so the mock is
// what buildHTTPMock makes of the call (or nothing, for a passthrough), with
// the cut-short answer put on it.
func (h *HTTP) buildFaultAfterHead(ctx context.Context, m *FinalHTTP, req *http.Request, resp *http.Response, destPort uint, connID string, opts models.OutgoingOptions) (*models.Mock, error) {
	_, bodyStart, _, ok := messageHead(m.Resp, true)
	if !ok {
		return nil, fmt.Errorf("parse response: the head of an answer cut short did not arrive whole: %w", io.ErrUnexpectedEOF)
	}
	var raw []byte
	if m.RespBodySpill != nil {
		if sz := m.RespBodySpill.Size(); sz > 0 {
			raw = make([]byte, sz)
			n, _ := io.ReadFull(newSpillReader(m.RespBodySpill), raw)
			raw = raw[:n]
		}
	} else {
		raw = m.Resp[bodyStart:]
	}
	fault := *m.Fault
	fault.BodyBytes = int64(len(raw))
	noAnswer := &FinalHTTP{
		Req:              m.Req,
		ReqTimestampMock: m.ReqTimestampMock,
		ResTimestampMock: m.ResTimestampMock,
		ReqClock:         m.ReqClock,
		ReqBodyOmitted:   m.ReqBodyOmitted,
		Fault:            &models.Fault{Kind: models.FaultEOF, OpenAtStop: m.Fault.OpenAtStop},
		TLS:              m.TLS,
	}
	mock, err := h.buildHTTPMock(ctx, noAnswer, destPort, connID, opts)
	m.recordOne = noAnswer.recordOne
	if mock == nil || err != nil {
		return mock, err
	}
	header := resp.Header.Clone()
	if len(resp.TransferEncoding) > 0 {
		header.Set("Transfer-Encoding", strings.Join(resp.TransferEncoding, ", "))
	}
	var rawText string
	if m.RespBodySpill != nil {
		rawText = bytesToStringOwned(raw)
	} else {
		rawText = string(raw)
	}
	mock.Spec.HTTPResp = &models.HTTPResp{
		StatusCode:        resp.StatusCode,
		StatusMessage:     customReason(resp),
		Header:            pkg.ToYamlHTTPHeader(header),
		Body:              rawText,
		HeaderLineLengths: pkg.ToYamlHTTPHeaderLineLengths(header),
	}
	mock.Spec.Fault = &fault
	return mock, nil
}

// closeDelimited reports whether resp's body is framed by the connection's
// close (neither a Content-Length nor chunked), for a response that has a body.
func closeDelimited(resp *http.Response, method string) bool {
	return resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 && !responseHasNoBody(method, resp.StatusCode)
}

// customReason is resp's reason phrase when it is not the standard one for its
// status code ("402 Card Declined"), for HTTPResp.StatusMessage, which replay
// serves: "" for the standard phrase, so a recording of one stays as before.
func customReason(resp *http.Response) string {
	reason := strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))
	reason = strings.TrimPrefix(reason, " ")
	if reason == http.StatusText(resp.StatusCode) {
		return ""
	}
	return reason
}
