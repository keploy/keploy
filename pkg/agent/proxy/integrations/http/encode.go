package http

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	proxyutil "go.keploy.io/server/v3/pkg/agent/proxy/util"

	"golang.org/x/sync/errgroup"

	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// probeHTTPOnce, probeHTTPEnabled mirror the proxy.go probe gate. See
// KEPLOY_PROBE_FANOUT in pkg/agent/proxy/proxy.go. encode.go cannot import
// proxy (would cycle), so the toggle is replicated here.
var (
	probeHTTPOnce    sync.Once
	probeHTTPEnabled atomic.Bool
)

func probeHTTPOn() bool {
	probeHTTPOnce.Do(func() {
		if os.Getenv("KEPLOY_PROBE_FANOUT") == "1" {
			probeHTTPEnabled.Store(true)
		}
	})
	return probeHTTPEnabled.Load()
}

// probeHTTP emits a [PROBE/http] log tagged with the connID pulled from
// the parser context and a phase name. Cheap to call when the probe is
// off (single atomic load + early return).
func probeHTTP(ctx context.Context, logger *zap.Logger, phase string, fields ...zap.Field) {
	if !probeHTTPOn() {
		return
	}
	connID, _ := ctx.Value(models.ClientConnectionIDKey).(string)
	base := []zap.Field{
		zap.String("probe", "http"),
		zap.String("phase", phase),
		zap.String("connID", connID),
		zap.Int64("ts_ns", time.Now().UnixNano()),
	}
	logger.Info("[PROBE/http]", append(base, fields...)...)
}

// encodeHTTP records outgoing HTTP traffic. The read/forward/chunked-handling
// logic is identical to the original synchronous implementation. The only
// difference is that parseFinalHTTP (HTTP parsing, body decompression, mock
// creation) is offloaded to a background goroutine so it never blocks the
// forwarding path.
func (h *HTTP) encodeHTTP(ctx context.Context, reqBuf []byte, clientConn, destConn net.Conn, mocks chan<- *models.Mock, opts models.OutgoingOptions, onMockRecorded integrations.PostRecordHook) error {
	remoteAddr := destConn.RemoteAddr().(*net.TCPAddr)
	destPort := uint(remoteAddr.Port)
	// Prefer the resolved destination port from DstCfg when present. In proxyless
	// (observe-only) mode destConn is a SimulatedConn with no real upstream
	// socket, so remoteAddr.Port is 0 — which would break port-keyed matching
	// (telemetry passthrough rules, MySQL/bypass port checks). DstCfg.Port is set
	// authoritatively by the classic proxy AND by the proxyless routeEgressToParser,
	// and equals remoteAddr.Port on the classic path, so this is a no-op there.
	if opts.DstCfg != nil && opts.DstCfg.Port != 0 {
		destPort = opts.DstCfg.Port
	}

	probeHTTP(ctx, h.Logger, "encode-start",
		zap.String("dstAddr", destConn.RemoteAddr().String()),
		zap.Int("reqBufLen", len(reqBuf)))

	// Forward initial request to server.
	reqWriteStart := time.Now()
	_, err := destConn.Write(reqBuf)
	probeHTTP(ctx, h.Logger, "encode-req-written",
		zap.Int64("write_dur_ns", time.Since(reqWriteStart).Nanoseconds()),
		zap.Error(err))
	if err != nil {
		h.Logger.Error("failed to write request message to the destination server", zap.Error(err))
		return err
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Sizes only, here and below: a request holds the application's
	// credentials (its Authorization header, cookies) and its data, and an
	// answer the server's.
	h.Logger.Debug("read the initial request", zap.Int("bytes", len(reqBuf)))
	var finalReq []byte
	errCh := make(chan error, 1)

	finalReq = append(finalReq, reqBuf...)

	// Get the error group from the context.
	g, ok := ctx.Value(models.ErrGroupKey).(*errgroup.Group)
	if !ok {
		return errors.New("failed to get the error group from the context")
	}

	// Async mock recorder: parseFinalHTTP runs here off the forwarding path.
	// The channel is buffered so the forwarding goroutine never blocks on send.
	mockDataCh := make(chan *FinalHTTP, 256)
	rawClientConn, rawDestConn := clientConn, destConn
	recorderDone := make(chan struct{})
	recordCtx := context.WithoutCancel(ctx)
	go func() {
		defer pUtil.Recover(h.Logger, rawClientConn, rawDestConn)
		defer close(recorderDone)
		for m := range mockDataCh {
			err := h.parseFinalHTTP(recordCtx, m, destPort, mocks, opts, onMockRecorded)
			if err != nil {
				utils.LogError(h.Logger, err, "failed to parse the final http request and response")
			}
		}
	}()

	clientIsTLS := pUtil.IsTLSConn(clientConn)

	// enqueueMock sends a paired request/response for async mock creation.
	// Non-blocking: if the recorder can't keep up, the mock is dropped
	// (same pattern as postgres/mongo).
	enqueueMock := func(req, resp []byte, reqTs, resTs time.Time, reqBodyOmitted bool) {
		m := &FinalHTTP{
			Req:              req,
			Resp:             resp,
			ReqTimestampMock: reqTs,
			ResTimestampMock: resTs,
			TLS:              clientIsTLS,
			ReqBodyOmitted:   reqBodyOmitted,
		}
		select {
		case mockDataCh <- m:
		default:
			h.Logger.Debug("HTTP mock channel full, dropping mock")
		}
	}

	// Main forwarding goroutine — logic is identical to the original
	// synchronous implementation. Only parseFinalHTTP calls are replaced
	// with enqueueMock sends.
	g.Go(func() error {
		defer close(errCh)
		defer pUtil.RecoverInto(h.Logger, rawClientConn, rawDestConn, errCh)
		defer func() {
			close(mockDataCh)
			<-recorderDone
		}()

		for {
			if memoryguard.IsRecordingPaused() {
				h.Logger.Debug("memory pressure detected, stopping HTTP recording and falling back to passthrough")
				relayRawPassthrough(clientConn, destConn)
				return nil
			}

			// The whole header section first (relayed as it is read): only
			// then is it known whether the client is waiting for a 100
			// (Continue) before its body.
			if _, _, err := h.readRequestHead(ctx, &finalReq, clientConn, destConn); err != nil {
				if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
					h.Logger.Warn("HTTP request header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during record; forwarding live traffic unchanged without recording",
						zap.Int("buffered_bytes", len(finalReq)),
						zap.Int("limit_bytes", pUtil.MaxHTTPHeaderBytes()))
					relayRawPassthrough(clientConn, destConn)
					return nil
				}
				errCh <- err
				return nil
			}
			// Capture the request timestamp before any 100-continue handshake so
			// refused exchanges carry an accurate ReqTimestampMock.
			reqTimestampMock := models.CapturedReqTime(ctx)

			var (
				reqBodyOmitted    bool
				hasPrefetchedResp bool
				respEOF           bool
				closeDelimited2xx bool
				resp              []byte
				resTimestampMock  time.Time
			)
			if awaitsContinue(finalReq) {
				var continueBuf []byte
				maxHdr := pUtil.MaxHTTPHeaderBytes()
				continueTotal := 0
				continueScan := newSingleSectionHeadScanner()
				for {
					chunk, rerr := pUtil.ReadBytes(ctx, h.Logger, destConn)
					if rerr != nil {
						if rerr == io.EOF && len(chunk) > 0 {
							if _, werr := clientConn.Write(chunk); werr != nil {
								if ctx.Err() != nil {
									return ctx.Err()
								}
								utils.LogError(h.Logger, werr, "failed to write response message to the user client")
								errCh <- werr
								return nil
							}
							continueBuf = append(continueBuf, chunk...)
							for {
								remaining := maxHdr - continueTotal
								if remaining <= 0 {
									h.Logger.Warn("HTTP 100-continue response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during record; forwarding live traffic unchanged without recording",
										zap.Int("buffered_bytes", continueTotal+len(continueBuf)),
										zap.Int("limit_bytes", maxHdr))
									return nil
								}
								_, bodyStart, status, ok, serr := continueScan.advance(continueBuf, remaining)
								if serr != nil {
									h.Logger.Warn("HTTP 100-continue response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during record; forwarding live traffic unchanged without recording",
										zap.Int("buffered_bytes", continueTotal+len(continueBuf)),
										zap.Int("limit_bytes", maxHdr))
									return nil
								}
								if !ok || status < 100 || status >= 200 || status == http.StatusSwitchingProtocols {
									break
								}
								continueTotal += bodyStart
								continueBuf = continueBuf[bodyStart:]
								continueScan = newSingleSectionHeadScanner()
							}
							// Server sent its response and closed before any
							// client body byte arrived (answer-before-body).
							reqBodyOmitted = true
							hasPrefetchedResp = true
							respEOF = true
							resp = continueBuf
							resTimestampMock = models.CapturedRespTime(ctx)
							break
						}
						utils.LogError(h.Logger, rerr, "failed to read the response message from the server after 100-continue request")
						errCh <- rerr
						return nil
					}
					if _, werr := clientConn.Write(chunk); werr != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						utils.LogError(h.Logger, werr, "failed to write response message to the user client")
						errCh <- werr
						return nil
					}
					h.Logger.Debug("read the server's answer to the expect header", zap.Int("bytes", len(chunk)))
					continueBuf = append(continueBuf, chunk...)

					decided := false
					for {
						remaining := maxHdr - continueTotal
						if remaining <= 0 {
							h.Logger.Warn("HTTP 100-continue response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during record; forwarding live traffic unchanged without recording",
								zap.Int("buffered_bytes", continueTotal+len(continueBuf)),
								zap.Int("limit_bytes", maxHdr))
							relayRawPassthrough(clientConn, destConn)
							return nil
						}
						_, end, _, ok, serr := continueScan.advance(continueBuf, remaining)
						if serr != nil {
							h.Logger.Warn("HTTP 100-continue response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during record; forwarding live traffic unchanged without recording",
								zap.Int("buffered_bytes", continueTotal+len(continueBuf)),
								zap.Int("limit_bytes", maxHdr))
							relayRawPassthrough(clientConn, destConn)
							return nil
						}
						if !ok {
							break
						}
						continueTotal += end
						status := responseStatus(continueBuf[:end])
						if status == http.StatusContinue {
							decided = true
							break
						}
						if pUtil.IsInterimStatus(status) {
							continueBuf = continueBuf[end:]
							continueScan = newSingleSectionHeadScanner()
							continue
						}
						// Final status >= 300 is a refusal at HEADERS. For 2xx,
						// only treat it as answer-before-body if the entire 2xx
						// response ends (or destConn hits EOF) before any
						// client body byte arrives; if client body arrives while
						// the 2xx is still open, relay and record the body.
						hasPrefetchedResp = true
						resp = continueBuf
						resTimestampMock = models.CapturedRespTime(ctx)
						if status >= http.StatusMultipleChoices {
							reqBodyOmitted = true
						} else {
							frame := &messageFrame{response: true, reqMethod: requestMethod(finalReq), body: chunkedBody{response: true}}
							_, done, ferr := frame.end(resp)
							if ferr != nil {
								errCh <- ferr
								return nil
							}
							if done {
								reqBodyOmitted = true
							} else {
								if cl, ch, perr := parseHeaders(resp[:end], true); perr == nil && cl < 0 && !ch {
									closeDelimited2xx = true
								}
								var raceErr error
								clientConn, destConn, reqBodyOmitted, respEOF, raceErr = raceOpen2xxOrClientBody(ctx, clientConn, destConn, &finalReq, &resp, frame)
								if raceErr != nil {
									if ctx.Err() != nil {
										return ctx.Err()
									}
									errCh <- raceErr
									return nil
								}
							}
						}
						decided = true
						break
					}
					if decided {
						break
					}
				}
			}

			if !reqBodyOmitted {
				chunkedReqStart := time.Now()
				err := h.HandleChunkedRequests(ctx, &finalReq, clientConn, destConn)
				probeHTTP(ctx, h.Logger, "encode-chunked-req-done",
					zap.Int64("dur_ns", time.Since(chunkedReqStart).Nanoseconds()),
					zap.Int("finalReqLen", len(finalReq)),
					zap.Error(err))
				if err != nil {
					utils.LogError(h.Logger, err, "failed to handle chunked requests")
					errCh <- err
					return nil
				}

				h.Logger.Debug("read the complete request", zap.Int("bytes", len(finalReq)))
			}

			if respEOF {
				enqueueMock(finalReq, resp, reqTimestampMock, resTimestampMock, reqBodyOmitted)
				errCh <- nil
				return nil
			}

			if !hasPrefetchedResp {
				// Read the response from the actual server.
				probeHTTP(ctx, h.Logger, "encode-read-resp-start")
				readRespStart := time.Now()
				var rerr error
				resp, rerr = pUtil.ReadBytes(ctx, h.Logger, destConn)
				probeHTTP(ctx, h.Logger, "encode-read-resp-done",
					zap.Int64("dur_ns", time.Since(readRespStart).Nanoseconds()),
					zap.Int("respLen", len(resp)),
					zap.Error(rerr))
				if rerr != nil {
					if rerr == io.EOF {
						h.Logger.Debug("Response complete, exiting the loop.")
						if len(resp) != 0 {
							resTimestampMock = models.CapturedRespTime(ctx)
							_, werr := clientConn.Write(resp)
							if werr != nil {
								if ctx.Err() != nil {
									return ctx.Err()
								}
								utils.LogError(h.Logger, werr, "failed to write response message to the user client")
								errCh <- werr
								return nil
							}
							enqueueMock(finalReq, resp, reqTimestampMock, resTimestampMock, false)
						}
						break
					}
					reqMethod, reqURI := parseRequestMethodAndURL(finalReq)
					synthResp := synthesizeUpstreamErrorResponse(reqMethod, reqURI, rerr)
					upstreamURL, upstreamTag, upstreamHost := upstreamRequestURL(ctx, finalReq, destConn.RemoteAddr())
					if len(resp) == 0 {
						resTimestampMock = reqTimestampMock
						h.Logger.Info("upstream call errored before any response bytes; synthesized mock persisted so replay stays deterministic",
							zap.String("upstream_url", upstreamURL), utils.PathTagField(upstreamTag), zap.String("host", upstreamHost),
							zap.String("error_class", upstreamErrorClass(rerr)),
							zap.Error(rerr))
						if _, werr := clientConn.Write(synthResp); werr != nil {
							h.Logger.Debug("failed to write synthesized upstream-error response to client; mock already persisted",
								zap.Error(werr))
						}
					} else {
						resTimestampMock = models.CapturedRespTime(ctx)
						h.Logger.Error("upstream errored AFTER partial response bytes were received; discarding truncated bytes and persisting synthesized error mock",
							zap.Int("partial_resp_len", len(resp)),
							zap.String("upstream_url", upstreamURL), utils.PathTagField(upstreamTag), zap.String("host", upstreamHost),
							zap.String("error_class", upstreamErrorClass(rerr)),
							zap.Error(rerr),
							zap.String("next_step", "investigate upstream stability (check connection resets, timeouts, keep-alive settings); recorded synthesized 5xx mock in place of the truncated response"))
					}
					enqueueMock(finalReq, synthResp, reqTimestampMock, resTimestampMock, false)
					errCh <- nil
					return nil
				}

				resTimestampMock = models.CapturedRespTime(ctx)

				// Forward response to client.
				if _, werr := clientConn.Write(resp); werr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					utils.LogError(h.Logger, werr, "failed to write response message to the user client")
					errCh <- werr
					return nil
				}
			}
			var finalResp []byte
			finalResp = append(finalResp, resp...)
			h.Logger.Debug("read the initial response", zap.Int("bytes", len(resp)))

			chunkedRespStart := time.Now()
			err = h.handleChunkedResponses(ctx, &finalResp, clientConn, destConn, resp, requestMethod(finalReq))
			probeHTTP(ctx, h.Logger, "encode-chunked-resp-done",
				zap.Int64("dur_ns", time.Since(chunkedRespStart).Nanoseconds()),
				zap.Int("finalRespLen", len(finalResp)),
				zap.Error(err))
			if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
				h.Logger.Warn("HTTP response header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES during record; forwarding live traffic unchanged without recording",
					zap.Int("buffered_bytes", len(finalResp)),
					zap.Int("limit_bytes", pUtil.MaxHTTPHeaderBytes()))
				relayRawPassthrough(clientConn, destConn)
				return nil
			}
			if startsWithInterimResponse(resp) {
				// The mock is the FINAL response (parseFinalHTTP skips the
				// interim 1xx this first read began with): time it by the
				// final response's bytes, as the V2 record path does, not by
				// a 100 Continue that came long before it.
				resTimestampMock = models.CapturedRespTime(ctx)
			}
			if err == nil && closeDelimited2xx && !reqBodyOmitted {
				// handleChunkedResponses only reads Content-Length or chunked
				// bodies; drain a close-delimited full-duplex 2xx response
				// (including any pendingReadConn read) until server EOF.
				for {
					chunk, derr := pUtil.ReadBytes(ctx, h.Logger, destConn)
					if len(chunk) > 0 {
						if _, werr := clientConn.Write(chunk); werr != nil {
							if ctx.Err() != nil {
								return ctx.Err()
							}
							utils.LogError(h.Logger, werr, "failed to write close-delimited response body to the user client")
							errCh <- werr
							return nil
						}
						finalResp = append(finalResp, chunk...)
					}
					if derr != nil {
						err = derr
						break
					}
				}
			}
			if err != nil {
				if err == io.EOF {
					h.Logger.Debug("conn closed by the server", zap.Error(err))
					enqueueMock(finalReq, finalResp, reqTimestampMock, resTimestampMock, reqBodyOmitted)
					errCh <- nil
					return nil
				}
				// Upstream error while we were already reading the response
				// body (timeout mid-body, peer reset, broken pipe, etc.).
				// We always synthesize a fresh well-formed response here
				// rather than persisting the partial finalResp bytes: a
				// truncated HTTP message is unsafe to replay (downstream
				// parseFinalHTTP would fail and we'd still drop the mock),
				// and the synthesized response already carries the error
				// class marker + original error text so operators can see
				// exactly what went wrong. The important invariant — that
				// we persist SOMETHING instead of dropping — is preserved.
				utils.LogError(h.Logger, err, "failed to handle chunk response; persisting synthesized mock")
				reqMethod, reqURI := parseRequestMethodAndURL(finalReq)
				synthResp := synthesizeUpstreamErrorResponse(reqMethod, reqURI, err)
				enqueueMock(finalReq, synthResp, reqTimestampMock, models.CapturedRespTime(ctx), reqBodyOmitted)
				errCh <- nil
				return nil
			}

			h.Logger.Debug("read the final response", zap.Int("bytes", len(finalResp)))

			// Offload mock creation to async recorder.
			enqueueMock(finalReq, finalResp, reqTimestampMock, resTimestampMock, reqBodyOmitted)

			// Reset for the next request and response.
			finalReq = []byte("")

			// Read the next request from the client.
			h.Logger.Debug("Reading the request from the user client again from the same connection")
			probeHTTP(ctx, h.Logger, "encode-next-req-read-start")
			nextReqStart := time.Now()

			finalReq, err = pUtil.ReadBytesWaiting(ctx, h.Logger, clientConn)
			probeHTTP(ctx, h.Logger, "encode-next-req-read-done",
				zap.Int64("dur_ns", time.Since(nextReqStart).Nanoseconds()),
				zap.Int("reqLen", len(finalReq)),
				zap.Error(err))
			if err != nil {
				if err != io.EOF {
					h.Logger.Debug("failed to read the request message from the user client", zap.Error(err))
					errCh <- nil
					return nil
				}
				errCh <- err
				return nil
			}
			// Forward the next request to server.
			_, err = destConn.Write(finalReq)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				utils.LogError(h.Logger, err, "failed to write request message to the destination server")
				errCh <- err
				return nil
			}
		}
		return nil
	})

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		if err == io.EOF {
			return nil
		}
		return err
	}
}

// relayRawPassthrough is the memory-pressure fallback: nothing is
// captured, bytes are just relayed.
//
// It delegates to proxyutil.RelayRawPassthrough. http and mysql shared
// this verbatim; generic had the same logic with the FIN factored into a
// forwardFIN helper. See that function for the two rules
// it enforces — forward the FIN only on a clean EOF, and give a surviving
// direction a bounded drain when the other breaks rather than waiting for
// it forever or abandoning it at once.

func relayRawPassthrough(clientConn, destConn net.Conn) {
	proxyutil.RelayRawPassthrough(clientConn, destConn)
}

type connReadResult struct {
	data []byte
	err  error
}

// pendingReadConn wraps a net.Conn with an optional in-flight read channel left
// over from racing clientConn against destConn. Its next Read drains that
// pending read (preserving any unread bytes across multiple Read calls) before
// delegating to the underlying net.Conn, avoiding SetReadDeadline cancellation
// (which is a no-op on proxy SafeConn in record mode).
type pendingReadConn struct {
	net.Conn
	pendingCh <-chan connReadResult
	buf       []byte
	err       error
}

func unwrapDrainedPendingRead(conn net.Conn) net.Conn {
	for {
		prc, ok := conn.(*pendingReadConn)
		if !ok || prc.pendingCh != nil || len(prc.buf) > 0 || prc.err != nil {
			return conn
		}
		conn = prc.Conn
	}
}

func wrapPendingRead(conn net.Conn, ch <-chan connReadResult) net.Conn {
	if ch == nil {
		return conn
	}
	return &pendingReadConn{Conn: conn, pendingCh: ch}
}

func (c *pendingReadConn) Read(p []byte) (int, error) {
	if c.pendingCh != nil {
		res := <-c.pendingCh
		c.pendingCh = nil
		c.buf = res.data
		c.err = res.err
	}
	if len(c.buf) > 0 {
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		if len(c.buf) == 0 && c.err != nil {
			err := c.err
			c.err = nil
			return n, err
		}
		return n, nil
	}
	if c.err != nil {
		err := c.err
		c.err = nil
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *pendingReadConn) CloseWrite() error {
	return pUtil.CloseWriteIfPossible(c.Conn)
}

// raceOpen2xxOrClientBody resolves an open 2xx response to an
// Expect: 100-continue request by relaying destConn toward frame.end (or EOF)
// while watching clientConn for the first request body byte.
//
// Neither reader relies on SetReadDeadline for cancellation (SafeConn ignores
// deadlines in record mode); whichever side still has an in-flight read when
// the race decides is returned wrapped in pendingReadConn so the caller's next
// Read receives those bytes seamlessly without loss or deadlock.
func raceOpen2xxOrClientBody(ctx context.Context, clientConn, destConn net.Conn, finalReq, resp *[]byte, frame *messageFrame) (newClient, newDest net.Conn, reqBodyOmitted, respEOF bool, err error) {
	// Unwrap any already-drained pendingReadConn wrappers on this goroutine
	// before spawning readers so wrappers never stack across keep-alive
	// requests and no reader goroutine shares mutable pendingReadConn state.
	clientConn = unwrapDrainedPendingRead(clientConn)
	destConn = unwrapDrainedPendingRead(destConn)

	clientCh := make(chan connReadResult, 1)
	go func() {
		buf := make([]byte, 32*1024)
		n, rerr := clientConn.Read(buf)
		clientCh <- connReadResult{data: buf[:n], err: rerr}
	}()
	clientActive := true
	pendingClientCh := func() <-chan connReadResult {
		if !clientActive {
			return nil
		}
		return clientCh
	}

	for {
		destCh := make(chan connReadResult, 1)
		go func() {
			buf := make([]byte, 32*1024)
			n, rerr := destConn.Read(buf)
			destCh <- connReadResult{data: buf[:n], err: rerr}
		}()

		watchClient := pendingClientCh()

		select {
		case <-ctx.Done():
			return wrapPendingRead(clientConn, watchClient), wrapPendingRead(destConn, destCh), false, false, ctx.Err()

		case cr := <-watchClient:
			clientActive = false
			if len(cr.data) > 0 {
				if _, werr := destConn.Write(cr.data); werr != nil {
					return clientConn, wrapPendingRead(destConn, destCh), false, false, werr
				}
				*finalReq = append(*finalReq, cr.data...)
				return clientConn, wrapPendingRead(destConn, destCh), false, false, nil
			}
			// Client closed or errored without sending any body bytes: finish
			// waiting for the server's 2xx response.
			var dr connReadResult
			select {
			case <-ctx.Done():
				return clientConn, wrapPendingRead(destConn, destCh), false, false, ctx.Err()
			case dr = <-destCh:
			}
			if len(dr.data) > 0 {
				if _, werr := clientConn.Write(dr.data); werr != nil {
					return clientConn, destConn, false, false, werr
				}
				*resp = append(*resp, dr.data...)
				_, doneNow, ferr := frame.end(*resp)
				if ferr != nil {
					return clientConn, destConn, false, false, ferr
				}
				if doneNow {
					return clientConn, destConn, true, false, nil
				}
			}
			if dr.err != nil {
				if errors.Is(dr.err, io.EOF) {
					return clientConn, destConn, true, true, nil
				}
				return clientConn, destConn, false, false, dr.err
			}

		case dr := <-destCh:
			if len(dr.data) > 0 {
				*resp = append(*resp, dr.data...)
				_, doneNow, ferr := frame.end(*resp)
				if ferr != nil {
					return wrapPendingRead(clientConn, pendingClientCh()), destConn, false, false, ferr
				}
				if doneNow {
					// Check whether client body bytes already arrived before
					// delivering the final response chunk; otherwise keep the
					// pending client reader attached for any keep-alive next
					// request (or EOF).
					if clientActive {
						select {
						case cr := <-clientCh:
							clientActive = false
							if _, werr := clientConn.Write(dr.data); werr != nil {
								return clientConn, destConn, false, false, werr
							}
							if len(cr.data) > 0 {
								if _, werr := destConn.Write(cr.data); werr != nil {
									return clientConn, destConn, false, false, werr
								}
								*finalReq = append(*finalReq, cr.data...)
								return clientConn, destConn, false, false, nil
							}
							return clientConn, destConn, true, false, nil
						default:
						}
					}
					if _, werr := clientConn.Write(dr.data); werr != nil {
						return wrapPendingRead(clientConn, pendingClientCh()), destConn, false, false, werr
					}
					return wrapPendingRead(clientConn, pendingClientCh()), destConn, true, false, nil
				}
				if _, werr := clientConn.Write(dr.data); werr != nil {
					return wrapPendingRead(clientConn, pendingClientCh()), destConn, false, false, werr
				}
			}
			if dr.err != nil {
				if errors.Is(dr.err, io.EOF) {
					return wrapPendingRead(clientConn, pendingClientCh()), destConn, true, true, nil
				}
				return wrapPendingRead(clientConn, pendingClientCh()), destConn, false, false, dr.err
			}
		}
	}
}
