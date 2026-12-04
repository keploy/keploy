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
	recorderDone := make(chan struct{})
	recordCtx := context.WithoutCancel(ctx)
	go func() {
		defer pUtil.Recover(h.Logger, clientConn, destConn)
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
		defer pUtil.RecoverInto(h.Logger, clientConn, destConn, errCh)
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
				errCh <- err
				return nil
			}
			// Capture the request timestamp before any 100-continue handshake so
			// refused exchanges carry an accurate ReqTimestampMock.
			reqTimestampMock := models.CapturedReqTime(ctx)

			var (
				reqBodyOmitted   bool
				resp             []byte
				resTimestampMock time.Time
			)
			if awaitsContinue(finalReq) {
				var continueBuf []byte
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
							reqBodyOmitted = true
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
						end := headerSectionEnd(continueBuf)
						if end < 0 {
							break
						}
						status := responseStatus(continueBuf[:end])
						if status == http.StatusContinue {
							decided = true
							break
						}
						if pUtil.IsInterimStatus(status) {
							continueBuf = continueBuf[end:]
							continue
						}
						// Server answered with a final response (e.g. 413) instead
						// of 100 Continue: skip reading the unsent request body
						// and complete & record this response below.
						reqBodyOmitted = true
						resp = continueBuf
						resTimestampMock = models.CapturedRespTime(ctx)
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
			if startsWithInterimResponse(resp) {
				// The mock is the FINAL response (parseFinalHTTP skips the
				// interim 1xx this first read began with): time it by the
				// final response's bytes, as the V2 record path does, not by
				// a 100 Continue that came long before it.
				resTimestampMock = models.CapturedRespTime(ctx)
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
