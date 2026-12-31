// Package http provides functionality for handling HTTP outgoing calls.
package http

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	pUtil "go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/envrewrite"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/provenswitch"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// debugOn reports whether l writes debug entries. A served call builds a
// debug entry's message or fields only when it does (logger.Check): with debug
// off, the copies of the request and the answer they held, the names of every
// mock in a pool and the boxed values were built on every call and dropped,
// a third of what a served 64 KB call allocated.
func debugOn(l *zap.Logger) bool { return l.Core().Enabled(zapcore.DebugLevel) }

// ErrMockNotMatched is returned by decodeHTTP when no recorded mock
// matches the outgoing HTTP request. It aliases models.ErrNoMockMatched so
// callers can errors.Is against either symbol to distinguish a mock-miss
// from a real proxy error.
var ErrMockNotMatched = models.ErrNoMockMatched

// Decodes the mocks in test mode so that they can be sent to the user application.
//
// The requests are read and answered on a goroutine, and decodeHTTP returns
// only once that goroutine has returned, ctx's end included: then its read or
// write of clientConn is ended (pUtil.InterruptOnDone), and it is waited for
// (pUtil.JoinParser). decodeHTTP used to return ctx's error at once and leave
// the goroutine blocked reading clientConn for the next request; once the
// client closed, it logged its failed read after decodeHTTP had returned (in a
// parser test, through the test's logger after the test had ended: a DATA RACE
// under go test -race).
func (h *HTTP) decodeHTTP(ctx context.Context, reqBuf []byte, clientConn net.Conn, dstCfg *models.ConditionalDstCfg, mockDb integrations.MockMemDb, opts models.OutgoingOptions) error {
	defer pUtil.InterruptOnDone(ctx, clientConn)()
	errCh := make(chan error, 1)
	go func(errCh chan error, reqBuf []byte, opts models.OutgoingOptions) {
		defer close(errCh)
		defer integrations.RecoverIntoCtx(ctx, h.Logger, clientConn, nil, errCh)
		// chain is the once chain this connection began, if any: its next
		// recording answers the connection's next call ahead of any other
		// (chainNext).
		var chain integrations.OnceChainOnConn
		// rest is what the client sent after the request in hand: the start
		// of its next request when it pipelined it (nextRequest).
		var rest []byte
		// The client's bytes are read through client, which gives the
		// bytes a read ended with before its error (heldErrConn).
		client := &heldErrConn{Conn: clientConn}
		// lastAsyncDecision tracks the last async lane decision logged at INFO
		// for this connection so each connection logs its lane decision once
		// (and again if the lane switches between fallthrough and served).
		var lastAsyncDecision string
		// One reusable lazy peer-disconnect watcher per connection: fast calls
		// (<25ms, including half-closed 1-mock fault holds and 16B alloc budget
		// loops) incur zero per-request allocations, while any slow/blocked
		// match cancels promptly via WatchPeerEnd when the client leaves.
		peerWatch := newHTTPPeerWatcher(ctx, clientConn)
		defer peerWatch.close()
		for {
			// The whole header section first: only then is it known whether
			// the client is waiting for a 100 (Continue) before its body.
			if _, _, err := h.readRequestHead(ctx, &reqBuf, client, nil); err != nil {
				if errors.Is(err, pUtil.ErrHTTPHeaderTooLarge) {
					limit := pUtil.MaxHTTPHeaderBytes()
					report := &models.MockMismatchReport{
						At:            time.Now(),
						Protocol:      "HTTP",
						ActualSummary: oversizedRequestSummary(reqBuf),
						Diff:          fmt.Sprintf("HTTP request header section exceeded KEPLOY_HTTP_MAX_HEADER_BYTES (%d bytes)", limit),
						NextSteps:     fmt.Sprintf("Raise KEPLOY_HTTP_MAX_HEADER_BYTES above %d bytes if this application legitimately sends larger HTTP/1 headers.", limit),
					}
					missErr := models.NewMockMismatchError(err, report)
					reported := models.ReportMockMismatch(ctx, missErr)
					const resp431 = "HTTP/1.1 431 Request Header Fields Too Large\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
					if _, werr := clientConn.Write([]byte(resp431)); werr != nil {
						h.Logger.Debug("failed to write 431 response to client", zap.Error(werr))
					}
					switch {
					case reported && provenswitch.On():
						errCh <- nil
					case reported:
						errCh <- models.MismatchReported{Err: missErr}
					default:
						errCh <- missErr
					}
					return
				}
				errCh <- err
				return
			}
			if awaitsContinue(reqBuf) {
				stubName, call, served, closed, herr := h.tryServeExpectContinueRefused(ctx, reqBuf, clientConn, dstCfg, mockDb, opts)
				if herr != nil {
					if ctx.Err() != nil {
						return
					}
					errCh <- herr
					return
				}
				if served {
					follow := chain.Take()
					chain.Answered(mockDb, stubName, follow.For(call), call)
					if closed {
						errCh <- nil
						return
					}
					var nextErr error
					reqBuf, nextErr = nextRequestAfterRefusal(ctx, h.Logger, client, reqBuf)
					if nextErr != nil {
						h.Logger.Debug("client closed connection after refused 100-continue response", zap.Error(nextErr))
						errCh <- nil
						return
					}
					continue
				}
				h.Logger.Debug("the client awaits a 100 Continue before its body; writing it")
				_, err := clientConn.Write([]byte("HTTP/1.1 100 Continue\r\n\r\n"))
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					utils.LogError(h.Logger, err, "failed to write the 100 continue response to the user application")
					errCh <- err
					return
				}
				// HandleChunkedRequests reads the body the client now sends,
				// by its framing.
			}

			h.Logger.Debug("handling the chunked requests to read the complete request")
			err := h.HandleChunkedRequests(ctx, &reqBuf, client, nil)
			if err != nil {
				if !errors.Is(err, io.EOF) {
					utils.LogError(h.Logger, err, "failed to handle chunked requests")
				}
				errCh <- err
				return
			}
			// An HTTP/1.1 client may send its next request before the answer
			// to this one has come (pipelining), as often as not in the same
			// write, so reqBuf can run past this request's end. The request
			// is reqBuf up to its end, framed as the recorder frames it
			// (messageFrame; HandleChunkedRequests read it whole by the same
			// framing), and what follows is the next request's start. Taking
			// all of it as this request answered the first of a pipeline and
			// dropped the rest, and the client waited for their answers.
			end, _, err := (&messageFrame{}).end(reqBuf)
			if err != nil {
				utils.LogError(h.Logger, err, "failed to frame the http request message")
				errCh <- err
				return
			}
			rest = bytes.Clone(reqBuf[end:])
			reqBuf = reqBuf[:end]

			arrived := time.Now()

			//Parse the request buffer
			request, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(reqBuf)))
			if err != nil {
				// The parser's error quotes the request (its request line,
				// a header line): withheld, here and where it is returned.
				err = utils.WithholdInput(err)
				utils.LogError(h.Logger, err, "failed to parse the http request message")
				errCh <- err
				return
			}

			// Set the host header explicitly because the `http.ReadRequest`` trim the host header
			// func ReadRequest(b *bufio.Reader) (*Request, error) {
			// 	req, err := readRequest(b)
			// 	if err != nil {
			// 		return nil, err
			// 	}

			// 	delete(req.Header, "Host")
			// 	return req, err
			// }
			request.Header.Set("Host", request.Host)

			// The recording a once chain this connection began names next
			// (integrations.OnceChainOnConn): this call's to be answered
			// with, ahead of any other, when it is that call and is made
			// in the view the chain was carried on in (chainNext). Taken,
			// the chain ends here unless this call's answer carries it on
			// (chain.Answered, after the match): a call passed through,
			// answered by no recording or by another ends it.
			follow := chain.Take()

			// A bypassRule that names this call (its host, path and port)
			// passes it to its server, and the server's answer back, unmocked.
			// Only port-only rules reach the kernel, so the proxy applies the
			// rest, here in keploy test as the recorder does in keploy record.
			if dstCfg != nil && utils.IsPassThrough(h.Logger, request, dstCfg.Port, opts) {
				h.Logger.Debug("a bypassRule names this call; passing it through to its server", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				ended, perr := passOneCallThrough(ctx, h.Logger, clientConn, dstCfg, reqBuf, request.Method)
				if perr != nil {
					if ctx.Err() != nil {
						return
					}
					utils.LogError(h.Logger, perr, "failed to pass a call a bypassRule names through to its server", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
					errCh <- perr
					return
				}
				if ended || request.Close {
					// The call ended the connection: the client said
					// Connection: close, or the server's answer closes it
					// (or upgraded it, and the upgrade is over). No next
					// call comes on it.
					errCh <- nil
					return
				}
				reqBuf, err = nextRequest(ctx, h.Logger, client, rest)
				if err != nil {
					h.Logger.Debug("bypassRule passthrough: client closed connection", zap.Error(err))
					errCh <- nil
					return
				}
				continue
			}
			// Answered from mocks, not passed through: under the proven
			// switch the connection's local destination is listed mocked
			// (integrations.CallServed).
			integrations.CallServed(ctx)

			reqBody, err := io.ReadAll(request.Body)
			if err != nil {
				utils.LogError(h.Logger, err, "failed to read from request body", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				errCh <- err
				return
			}

			input := &req{
				method:  request.Method,
				url:     request.URL,
				header:  request.Header,
				body:    reqBody,
				raw:     reqBuf,
				client:  clientConn,
				arrived: arrived,
				tls:     isHTTPExchangeTLS(dstCfg, clientConn, opts.TLS, request.URL),
			}

			// Under the proven switch the request's destination is read once,
			// as it comes: a use of its connection's container in the scope
			// open now (containerkey), which every match of it then reads.
			reqCtx := ctx
			if provenswitch.ExactMatching() {
				reqCtx = withLiveDestination(ctx, liveDestination(ctx, input))
			}

			if enc := input.header.Get("Content-Encoding"); enc != "" {
				input.encoded = input.body
				if !pkg.IsSupportedContentEncoding(enc) {
					if utf8.Valid(input.body) {
						h.Logger.Debug("unsupported HTTP Content-Encoding on valid UTF-8 live request; keeping body as text for matching",
							zap.String("encoding", enc),
							zap.Int("raw_bytes", len(input.body)))
					} else {
						h.Logger.Warn("unsupported HTTP Content-Encoding on live request; keeping raw bytes for matching",
							zap.String("encoding", enc),
							zap.Int("raw_bytes", len(input.body)))
					}
				} else {
					decoded, decErr := pkg.DecompressQuiet(h.Logger, enc, input.body, pkg.MaxDecompressedSize)
					if decErr != nil {
						if errors.Is(decErr, pkg.ErrDecompressedTooLarge) {
							utils.LogError(h.Logger, decErr, "failed to decode the http request body", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
							errCh <- decErr
							return
						}
						h.Logger.Warn("failed to decode live HTTP request body; keeping raw bytes for matching",
							zap.String("encoding", enc),
							zap.String("reason", pkg.BodyDecodeErrorReason(decErr)),
							zap.Int("raw_bytes", len(input.body)),
							zap.Any("metadata", utils.GetReqMeta(ctx, request)),
							zap.Error(decErr))
					} else {
						input.body = decoded
					}
				}
			}

			// The request is customer content: its credentials, cookies,
			// query and body never go to the log, only its shape.
			if ce := h.Logger.Check(zap.DebugLevel, "decodeHTTP debug logs for input"); ce != nil {
				ce.Write(zap.String("method", input.method),
					zap.String("path", utils.URLPathShape(input.url)),
					utils.PathTagField(models.URLPathTag(ctx, input.method, input.url)),
					zap.Strings("header names", headerNames(input.header)),
					zap.Int("body bytes", len(input.body)))
			}

			noise := requestNoiseFor(h.Logger, opts)
			headerNoise, bodyNoise, urlNoise := noise.Header, noise.Body, noise.URL
			input.headerValueOnly = noise.HeaderValueOnly
			if noise.HasAbsentHeaderBucket() {
				reqCtx = withAbsentHeaderBucket(reqCtx, noise.absentBucket())
			}

			if ce := h.Logger.Check(zap.DebugLevel, "header noise"); ce != nil {
				ce.Write(zap.Any("header noise", headerNoise))
			}
			if ce := h.Logger.Check(zap.DebugLevel, "body noise"); ce != nil {
				ce.Write(zap.Any("body noise", bodyNoise))
			}
			if ce := h.Logger.Check(zap.DebugLevel, "url noise"); ce != nil {
				ce.Write(zap.Any("url noise", urlNoise))
			}

			// Telemetry / noisy-egress passthrough. Configurable via
			// record.passThroughPorts / passThroughHosts (see models.PassThroughRule),
			// with built-in defaults (models.TelemetryDefaults) as a fallback.
			// These are live, fire-and-forget telemetry the app emits every run, not
			// recorded dependencies — matching them falls through to the HTTP
			// fuzzy-matcher, which reads the large (~150–200 KB) bodies against
			// every recording of the path, for an answer no test reads. We
			// short-circuit BEFORE h.match:
			//   - skip:      synthesize a bare 200 (OTLP/HTTP & Pyroscope treat any
			//                2xx as success); no mock is consulted.
			//   - recordOne: serve ONE recorded response for (method,path)
			//                body-agnostically for every matching call (never
			//                consumed), falling back to a synthetic 200 when nothing
			//                was recorded — so replay never errors and the body is
			//                never fuzzy-matched.
			ptHost := request.Host
			if ptHost == "" && input.url != nil {
				ptHost = input.url.Host
			}
			var ptPort uint32
			if dstCfg != nil {
				ptPort = uint32(dstCfg.Port)
			}
			if rule, matched := passThroughEgressDecision(opts, ptHost, ptPort, input.method, input.url, request.Header); matched {
				mode := rule.Mode
				served := "synthetic-200"
				// Serve a recorded mock when one exists — for recordOne always, and
				// for skip too: an existing test-set may have legitimately recorded
				// this endpoint (before it became a skip default), and synthesizing a
				// 200 over it would change replay behaviour on unchanged test data.
				// Non-consuming; falls back to the synthetic 200 when nothing matches.
				var werr error
				var isWriteErr bool
				logPassthrough := func(int, int64) {
					if ce := h.Logger.Check(zap.DebugLevel, "egress passthrough: serving without mock match"); ce != nil {
						ce.Write(zap.String("mode", string(mode)), zap.String("served", served),
							zap.String("path", utils.URLPathShape(input.url)), zap.Any("metadata", utils.GetReqMeta(ctx, request)))
					}
				}
				if recorded := h.findPassThroughMock(mockDb, input, ptHost, ptPort, rule.QueryKeys); recorded != nil {
					served = "recorded"
					_, isWriteErr, werr = h.writeMockResponseBefore(ctx, clientConn, recorded, logPassthrough)
				} else {
					logPassthrough(http.StatusOK, 0)
					_, werr = clientConn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
					isWriteErr = werr != nil
				}
				if werr != nil {
					if ctx.Err() != nil {
						return
					}
					if !isWriteErr {
						_ = clientConn.Close()
						utils.LogError(h.Logger, werr, "egress passthrough: failed to read or serialize recorded response", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
					} else {
						utils.LogError(h.Logger, werr, "egress passthrough: failed to write response", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
					}
					errCh <- werr
					return
				}
				// Read the next request on this keep-alive connection and loop,
				// mirroring the matched-response path below.
				reqBuf, err = nextRequest(ctx, h.Logger, client, rest)
				if err != nil {
					h.Logger.Debug("egress passthrough: client closed connection", zap.Error(err))
					errCh <- nil
					return
				}
				continue
			}

			// Async serving short-circuit. When this outgoing request routes to
			// a configured async lane, the transport-agnostic engine decides
			// whether an epoch is currently in effect. The lane NEVER fabricates
			// a synthetic response (such as a 204): when no stream or no active
			// epoch exists, Decide returns handled=false (paced by holdThrottle
			// for poll lanes) and decodeHTTP falls through to standard HTTP
			// matching: (a) any recorded mock that answers, (b) the Part 1
			// open_at_stop hold, or (c) the standard 502 miss.
			if h.asyncEngine != nil {
				live := liveReqToMock(input)
				if lane, laneOK := h.asyncEngine.LaneFor(live); laneOK {
					logAsyncDecision := func(streamPresent bool, decision string) {
						decisionKey := lane.Name + ":" + decision
						if decisionKey != lastAsyncDecision {
							lastAsyncDecision = decisionKey
							h.Logger.Info("async lane decision",
								zap.String("lane", lane.Name),
								zap.Any("conn_id", ctx.Value(models.ClientConnectionIDKey)),
								zap.Bool("stream_present", streamPresent),
								zap.String("decision", decision),
							)
						} else if ce := h.Logger.Check(zap.DebugLevel, "async lane decision"); ce != nil {
							ce.Write(
								zap.String("lane", lane.Name),
								zap.Any("conn_id", ctx.Value(models.ClientConnectionIDKey)),
								zap.Bool("stream_present", streamPresent),
								zap.String("decision", decision),
							)
						}
					}
					// If an HTTP async lane matches both answered polls and a
					// distinct open-at-stop watch (no-head or after-head),
					// defer to standard HTTP matching without pacing or
					// flagging the lane so the watch reaches its open-at-stop
					// hold instead of receiving an answered epoch. Identical
					// answered twins still win.
					deferToOpenAtStop := false
					if curMock, hasStream := h.asyncEngine.CurrentEpochMock(lane); hasStream && curMock != nil && h.openAtStopOutranksAsyncEpoch(reqCtx, input, curMock, mockDb, headerNoise) {
						deferToOpenAtStop = true
						logAsyncDecision(true, "fallthrough_open_at_stop")
					}
					if !deferToOpenAtStop {
						// failAsync reports err via errCh unless the context is
						// already cancelled; the caller returns right after.
						failAsync := func(e error, msg string) {
							if ctx.Err() != nil {
								return
							}
							utils.LogError(h.Logger, e, msg, zap.Any("metadata", utils.GetReqMeta(ctx, request)))
							errCh <- e
						}
						recorded, handled, streamPresent, derr := h.asyncEngine.Decide(ctx, lane, live)
						if derr != nil {
							failAsync(derr, "async: engine decide failed")
							return
						}
						decision := "fallthrough_no_stream"
						if handled && recorded != nil {
							decision = "served"
						} else if streamPresent {
							decision = "fallthrough_no_epoch"
						}
						logAsyncDecision(streamPresent, decision)
						if handled && recorded != nil {
							if fault := h.answerFault(ctx, recorded); fault != nil {
								over, ferr := h.serveFault(ctx, mockDb, clientConn, recorded, fault)
								if ferr != nil {
									failAsync(ferr, "async: failed to serve the recorded delivery's fault")
									return
								}
								if over {
									errCh <- nil
									return
								}
							}
							wireTee, writeConn := beginStartupWireTee(mockDb, clientConn, recorded)
							_, werr := h.writeMockResponse(ctx, writeConn, recorded)
							wireTee.finish(werr == nil)
							if werr != nil {
								failAsync(werr, "async: failed to write delivery to client")
								return
							}
							// Read the next poll on this keep-alive connection and loop,
							// mirroring the telemetry short-circuit and matched-response paths.
							reqBuf, err = nextRequest(ctx, h.Logger, client, rest)
							if err != nil {
								h.Logger.Debug("async: client closed connection after delivery", zap.Error(err))
								errCh <- nil
								return
							}
							continue
						}
					}
				}
			}

			var (
				ok    bool
				stub  *models.Mock
				diag  *matchDiag
				lmiss *learnMiss
				// repeat is set where the answer is a recording answered
				// again (AnswerRepeatRead) or served from the session
				// read-through tier: it is written at once, never
				// held for its place (heldAnswerOf).
				repeat bool
				// extra is the full round's own-repeat check (extraCall),
				// asked before its pairing; -1 where it was not asked, or
				// could not be told (the call's view moved), which pairs
				// nothing. A miss reads a told one rather than asking
				// again. extraAt is the earliest of the test's own
				// recordings of it, and extraMatched those the request
				// matches each on its own.
				extra        = -1
				extraAt      time.Time
				extraMatched []*models.Mock
				// call is where the request's first read of the round
				// found it made (integrations.CallRound): a miss's lookup
				// of a recording made elsewhere is asked of that round.
				call integrations.CallRound
				// followed is the recording the connection's once chain
				// named for the call in its view (follow.For), "" for
				// none: the chain goes on only when it answers the call.
				followed string
				// db is the store the request's matcher and its miss read:
				// under the switch held to call's staging
				// (integrations.HoldToRound), so a request is never answered
				// with, nor diagnosed against, a recording of a set the
				// replay staged after its first read. The miss's lookup of a
				// recording made elsewhere (notOwnedRecording) checks the
				// staging last, and says that it moved.
				db = mockDb
				// restaged is the full round's hold's
				// (integrations.HoldToRound): whether a read of it found
				// the staging moved since the call's first read; never
				// elsewhere.
				restaged = func() bool { return false }
				// how records how matchServing answered the call (for
				// reportServedAnother and strict background header excusals).
				how servedAs
				// exactForCall holds the ONE exact-vs-released decision taken
				// once at call start on the held store and handed down across
				// matching, excusals, and mismatch reporting.
				exactForCall           = httpStoreExactMatching(mockDb)
				outsideForCall         bool
				ambiguousRedacted      bool
				cachedMissReport       *models.MockMismatchReport
				refusalCache           *httpRefusalCache
				refusalCacheKey        [32]byte
				refusalCacheArmed      bool
				ranHerdPath            bool
				sharedHerdMissFollower bool
				herdNonShareable       bool
				herdShape              string
			)
			watchArmed := len(rest) == 0 && peerWatch != nil
			if watchArmed {
				reqCtx = peerWatch.begin(reqCtx)
			}
			stopWatch := func() {
				if watchArmed {
					peerWatch.end()
					watchArmed = false
				}
			}
			var whoRefused bool
			switch {
			case provenswitch.ExactMatching() && opts.Learn && !integrations.LearnEnded(mockDb):
				// Record's full round: the learn step decides every request
				// (design v14 §7.2), and its first pass is the request's
				// first read of the round. Once the set's learn step ended
				// (a retry cycle, integrations.LearnEnder) a request is
				// served as a replay serves it, below: nothing is paired,
				// nor learned.
				stub, lmiss, err = h.learnMatchIn(reqCtx, input, mockDb, h.newLearnNoise(opts, bodyNoise, urlNoise).withSources(mockDb), opts, integrations.CallRound{}, &call)
				ok = stub != nil
				if !ok {
					// The call's one hold: the variable pass, the
					// pairing's own-repeat count and repeat note, and the
					// miss read it, held to the round the learn step's
					// first pass read and to the view that pass read in
					// (integrations.CallRound.InStoreView). So a view a
					// test's begin or end installs after that read, before
					// any of them or between two, is a move to all of them
					// (integrations.CallViewMoved), and none of their
					// verdicts joins a read of one view with a read of the
					// next. A call whose view moved after its learn step
					// decided it still reads the shared scopes (the pool,
					// the worker scope, the start-up) in the view in
					// force, but the hold never answers it from another
					// test's own recordings: it misses, plainly.
					db, restaged = integrations.HoldToRound(mockDb, call)
				}
				if !ok && err == nil && (lmiss == nil || !lmiss.moved) {
					// The learn step neither serves nor learns onto a
					// recording that declares variables: a request it
					// answered none for that such a recording fits is
					// decided by the variable pass, as a replay decides it
					// (fullRoundVariables), reading the store as a replay's
					// matcher reads it: the call's hold, with the open
					// test's own-call decision (integrations.OwnRepeatRead),
					// so the background never answers a call one more than
					// the test recorded. A moved miss is of no round, and
					// stays one.
					ownHeld := db
					held := integrations.OwnRepeatRead(db, call, func() bool {
						return h.ownCall(reqCtx, input, ownHeld, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseStrict())
					})
					vstub, vdiag, decided, verr := h.fullRoundVariables(reqCtx, input, held, headerNoise, bodyNoise, urlNoise, !opts.DisableStatefulMocks)
					if decided {
						stub, diag, lmiss, err = vstub, vdiag, nil, verr
						ok = stub != nil
					}
				}
				if !ok && err == nil {
					// Then the pairing, under the background rules: a call
					// that is exactly another test's recording is answered
					// with it, reported for judging, not missed. The
					// own-repeat check comes first, read of the call's hold:
					// a call one more than the test recorded, its own
					// identical recordings spent (extraCall), never claims
					// another test's identical recording. It misses as
					// such below, so judging never moves the other test's
					// recording to the worker scope on its account. A call
					// whose test recorded none of its kind still pairs; one
					// whose view moved (-1) pairs nothing.
					extra, extraAt, extraMatched = h.extraCallOf(reqCtx, input, db, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableMockCorrelation)
					strict := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb)
					if extra == 0 {
						if answer, x := h.pairExactlyFrom(reqCtx, input, mockDb, strict, call); answer != nil {
							// Its repeat note is asked as a miss's is
							// (repeatNoteOf).
							a, repeat := repeatNoteOf(reqCtx, input, db, strict, extra)
							reportPairing(reqCtx, input, x, a, repeat, call)
							stub, ok, lmiss = answer, true, nil
						}
					}
				}
				// Outside every test in a learn round: first the learn step
				// ran above; if it paired nothing (and the call was NOT made
				// inside a test or while tracker was ahead, and its view did
				// not move or restage), fall back to the released selection
				// itself with released flaky header noise.
				if !provenswitch.On() && !integrations.MockReplaySession(db) && !ok && err == nil && (lmiss == nil || !lmiss.moved) && !restaged() && !integrations.CallViewMoved(db) && !call.InTest() && !call.TrackerAhead() && integrations.OutsideTestView(db) {
					exactForCall = false
					reqCtx = withExactMatching(withOutsideTest(reqCtx, true), false)
					noise = requestNoiseForMode(h.Logger, opts, false)
					headerNoise, bodyNoise, urlNoise = noise.Header, noise.Body, noise.URL
					input.headerValueOnly = noise.HeaderValueOnly
					how = servedAs{}
					ok, stub, diag, err = h.matchServing(reqCtx, &how, input, db, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableStatefulMocks, !opts.DisableMockCorrelation)
					reportServedAnother(reqCtx, input, stub, how, call, urlNoise)
					if ok && stub != nil {
						lmiss = nil
					}
				} else {
					reqCtx = withExactMatching(withOutsideTest(reqCtx, false), exactForCall)
				}
				// A miss is diagnosed on the call's hold too: in the round
				// the learn step's first pass read, and in its view
				// (integrations.DiagnoseInCallView, below).
			default:
				// Under the switch a replay first honours what the learn step
				// learned onto the recording; anything else goes on to the
				// matcher as before. Outside every test (OutsideTestView), the
				// released selection itself runs.
				//
				// Mark and hold the call round BEFORE querying OutsideTestView
				// / SequenceView so a test opening concurrently cannot pull a
				// between-tests call into the opening test's view or cursor.
				proven := provenswitch.ExactMatching()
				if proven {
					// The request's first read of the round, before any
					// matcher reads the store: its staging and view, kept
					// in O(1) for a miss to be asked of.
					call = integrations.MarkCallRound(mockDb)
					// Every matcher reads the store held to it: once the
					// replay stages another set, the request finds nothing
					// to be answered with, and misses saying so.
					db, restaged = integrations.HoldToRound(mockDb, call)
				}
				outsideForCall = h.isHTTPOutsideTestWithCache(db, mockDb)
				exactForCall = httpStoreExactMatching(db) && (provenswitch.On() || !outsideForCall)
				reqCtx = withExactMatching(withOutsideTest(reqCtx, outsideForCall), exactForCall)
				if !exactForCall {
					noise = requestNoiseForMode(h.Logger, opts, false)
					headerNoise, bodyNoise, urlNoise = noise.Header, noise.Body, noise.URL
					input.headerValueOnly = noise.HeaderValueOnly
				}
				if !opts.Learn && !opts.OnMiss.PassesThroughOnMiss() && !isDryMatch(reqCtx) && !envrewrite.Active(reqCtx) && !integrations.LearnEnded(db) &&
					(!exactForCall || follow.Next == "") &&
					!h.canUseHTTPStartHerdMiss(reqCtx, input, db, mockDb, follow.Next, opts) {
					if rk, rc, okRC := httpRefusalCacheKeyFor(db, input, liveDestination(reqCtx, input), exactForCall, outsideForCall, opts, headerNoise, bodyNoise, urlNoise); okRC {
						if rep, hit := rc.lookup(rk); hit {
							cachedMissReport = rep
						} else {
							refusalCache, refusalCacheKey, refusalCacheArmed = rc, rk, true
						}
					}
				}
				whoRefused = false
				ssFastNoMatch := false
				if cachedMissReport != nil {
					ok, stub, diag, err = false, nil, nil, nil
				} else {
					if !opts.Learn && !envrewrite.Active(reqCtx) && !opts.NoiseStrict() &&
						!isDryMatch(reqCtx) && !httpCompareBypassFastPaths.Load() &&
						len(urlNoise) == 0 && len(bodyNoise) == 0 && (!exactForCall || follow.Next == "") &&
						isHTTPBeforeFirstTest(mockDb) {
						ssStrict := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(mockDb)
						if ssHit, ssNoMatch, ssServed, ssErr := h.tryHTTPStartServe(reqCtx, input, mockDb, ssStrict, headerNoise, bodyNoise, urlNoise); ssErr != nil {
							ok, stub, err = false, nil, ssErr
						} else if ssHit && ssServed != nil {
							ok, stub, err = true, ssServed, nil
						} else if ssNoMatch {
							ssFastNoMatch = true
						}
					}
					if !ok && err == nil && !ssFastNoMatch && !opts.Learn && !opts.OnMiss.PassesThroughOnMiss() && !envrewrite.Active(reqCtx) &&
						!isDryMatch(reqCtx) && !httpCompareBypassFastPaths.Load() {
						wsOut, wsServed, wsErr := h.tryHTTPWhoServe(reqCtx, input, db, mockDb, exactForCall, h.isHTTPOutsideTestAnyMode(db, mockDb), opts.NoiseStrict(), headerNoise, bodyNoise, urlNoise)
						if wsErr != nil {
							ok, stub, err = false, nil, wsErr
						} else if wsOut == integrations.WhoServeServe && wsServed != nil && (!exactForCall || follow.Next == "") {
							ok, stub, err = true, wsServed, nil
						} else if wsOut == integrations.WhoServeRefuse {
							whoRefused = true
							diag = &matchDiag{phase: models.MatchPhaseStrict, outsidePauseRefused: true}
						}
					}
				}
				if cachedMissReport == nil && !whoRefused && !ssFastNoMatch && !ok && err == nil && exactForCall {
					// On a connection whose once chain is in progress, the
					// chain's next recording answers the call first when the
					// call is that recording, whatever the open test owns of
					// it, and a line says the chain decided it (chainNext).
					// A chain carried on in another view (a test began or
					// ended since its last call) ends here, said: the call
					// is answered as any call is, the open test's own first.
					followed = follow.For(call)
					if follow.Next != "" && followed == "" {
						h.Logger.Info("a once series' chain ended: the replay's view moved since this connection's last call of the series (a test began or ended, or a test set was staged), so the series' next recording does not answer this call ahead of the open test's own; the call is answered as any call is",
							zap.String("series", follow.Series), zap.String("next", follow.Next), zap.String("call", shapeSummary(request)), utils.PathTagField(models.URLPathTag(ctx, request.Method, request.URL)))
					}
					if followed != "" {
						stub, err = h.chainNext(reqCtx, input, db, chainCall{next: followed, series: follow.Series, call: shapeSummary(request), tag: models.URLPathTag(ctx, request.Method, request.URL)},
							h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db), func() bool {
								return h.ownCall(reqCtx, input, db, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseStrict())
							})
						ok = stub != nil
					}
					if !ok && err == nil {
						// A call one of the open test's own recordings is,
						// answered or not (ownCall), is read with the set's
						// background hidden once the background is about to
						// answer it: no pool or worker recording answers a
						// call one more than the test recorded, which then
						// misses as such (extraCall), its background copy left
						// unspent, even when two of them are made at once. A
						// call the test's own recordings answer never asks.
						held := db
						// Distributed lock/lease renewals run continuously on a
						// background timer across pauses and open tests. When an
						// open test's few recorded ticks are consumed, later ticks
						// must remain eligible to claim unspent background/worker
						// renewals instead of being hidden by OwnRepeatRead.
						if !isHTTPLockRenewalCall(input) {
							db = integrations.OwnRepeatRead(db, call, func() bool {
								return h.ownCall(reqCtx, input, held, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseStrict())
							})
						}
						if (opts.Learn || opts.NoiseStrict() || provenswitch.On()) && (h.verifying() || h.mayHaveLearnedMatch(db, mockDb, opts.Learn)) {
							stub, err = h.learnedMatchOf(reqCtx, input, db, mockDb, h.newLearnNoise(opts, bodyNoise, urlNoise).withSources(mockDb), opts)
							ok = stub != nil
						}
					}
				}
				runOutsideFallbackAndMatch := func(pCtx context.Context) error {
					// Under the switch a learned correlation is never switched
					// off; --mock-noise-detection (and legacy
					// --schema-noise-detection) is honored by strict matching
					// for self-generated dynamic fields while still refusing
					// changed business values.
					detect, correlate := opts.NoiseDetection(), !opts.DisableMockCorrelation
					if exactForCall {
						correlate = true
					}
					how = servedAs{}
					ok, stub, diag, err = h.matchServing(pCtx, &how, input, db, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, detect, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate) // calling match function to match mocks
					reportServedAnother(pCtx, input, stub, how, call, urlNoise)
					if exactForCall && !ok && err == nil && (diag == nil || !diag.outsidePauseRefused) && integrations.OwnRepeat(db) {
						ok, stub, diag, err = h.matchOf(pCtx, input, db, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, false, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate)
					}
					// App-start exact disk lookup fallback when staged RAM pools
					// were empty (for example after pruning or for legacy recordings
					// without a stated lifetime kept on disk at startup). Errors
					// mean "unknown" and fall through without closing the conn.
					if !ok && err == nil && (diag == nil || (diag.answered == nil && diag.variable == nil && !diag.outsidePauseRefused)) &&
						!integrations.LearnEnded(db) && !integrations.MockReplaySession(db) &&
						h.isHTTPOutsideTestAnyMode(db, mockDb) {
						if diskHit, diskErr := h.tryFindExactAppStartDiskMock(pCtx, db, input, liveDestination(pCtx, input), headerNoise); diskErr != nil {
							noteHTTPStartHerdNonShareable(pCtx)
							if h.Logger != nil {
								h.Logger.Debug("app-start exact disk lookup fell through on error", zap.Error(diskErr))
							}
						} else if diskHit != nil {
							ok, stub, diag = true, diskHit, nil
						}
					}
					// Rule A (outside every test, after strict refusal under
					// KEPLOY_PROVEN=1): take a non-consuming second look with
					// baseline's selection over visible HTTP recordings without
					// marking any recording used or advancing any cursor.
					// Never override an exhausted cursor walk (diag.answered != nil),
					// a variable mismatch (diag.variable != nil), or a retry cycle
					// of a learn round (integrations.LearnEnded).
					if !provenswitch.On() && (exactForCall || (httpStoreExactMatching(db) && outsideForCall && (!integrations.ExactServing(db) || integrations.RecordedWindowScheduleOf(db) != nil))) && !ok && err == nil && (diag == nil || (diag.answered == nil && diag.variable == nil && !diag.outsidePauseRefused)) && !integrations.LearnEnded(db) && !integrations.MockReplaySession(db) && h.isHTTPOutsideTestAnyMode(db, mockDb) {
						strictN := h.newStrictNoiseFor(pCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
						if picked := h.selectOutsideRuleASecondLookFromStore(pCtx, input, liveDestination(pCtx, input), db, strictN, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic); picked != nil {
							if isOutsideCallInGap(db) {
								if dbUsed := integrations.ServingIn(pCtx, db); dbUsed != nil {
									_ = dbUsed.MarkMockAsUsed(*picked)
								}
							}
							ok, stub, diag = true, picked, nil
						}
					}
					if errors.Is(err, errAmbiguousRedactedURL) {
						ambiguousRedacted = true
						ok, stub, err = false, nil, nil
					}
					if err != nil {
						return err
					}
					if !ok && !whoRefused && !ambiguousRedacted && (diag == nil || !diag.outsidePauseRefused) && exactForCall && !opts.NoiseStrict() && pCtx.Err() == nil && !isReadOnlyHTTPInput(input) {
						if exactPrev := lookupExactLiveBareReceiptWriteRepeat(input, liveDestination(pCtx, input), db); exactPrev != nil {
							stub, ok, diag, lmiss, repeat = exactPrev, true, nil, nil, true
						}
					}
					if !ok && !ambiguousRedacted && (diag == nil || !diag.outsidePauseRefused) {
						if extra < 0 {
							extra, extraAt, extraMatched = h.extraCallOf(pCtx, input, db, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableMockCorrelation)
						}
						if again, yes := integrations.AnswerRepeatRead(db, extraMatched); yes {
							if hydrated, respErr := withResponse(again.Mock); respErr == nil && hydrated != nil && hydrated.Spec.HTTPResp != nil {
								h.Logger.Info("answered a repeated read once more than its test recorded it: the test's mapping names it a read recorded at least twice, every time with one answer",
									zap.String("test", again.Test), zap.String("call", shapeSummary(request)), utils.PathTagField(models.URLPathTag(ctx, request.Method, request.URL)), zap.String("read", again.Mock.TestModeInfo.ReadMark().Name), zap.Int("recorded", again.Recorded), zap.String("mock", again.Mock.Name))
								stub, ok, diag, lmiss, repeat = hydrated, true, nil, nil, true
							}
						}
						if !ok && !provenswitch.On() && extra > 0 && len(extraMatched) > 0 && pCtx.Err() == nil &&
							isReadOnlyHTTPInput(input) {
							repeatNoise := h.newStrictNoiseFor(pCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
							liveDest := liveDestination(pCtx, input)
							for _, requireSameHost := range []bool{true, false} {
								for i := len(extraMatched) - 1; i >= 0; i-- {
									cand := extraMatched[i]
									if cand == nil || cand.Spec.HTTPResp == nil || models.IsMessageDelivery(cand) {
										continue
									}
									sameHost := sameDestination(liveDest, recordedDestination(cand))
									if requireSameHost != sameHost {
										continue
									}
									if !cand.StatesLifetime() && !sameHost {
										continue
									}
									if !hasVariables(cand) && len(strictDiff(pCtx, input, liveDest, cand, repeatNoise)) != 0 {
										continue
									}
									if !httpFinalMayServe(pCtx, db, input, cand, extraMatched) {
										continue
									}
									stub, ok, diag, lmiss, repeat = cand, true, nil, nil, true
									break
								}
								if ok {
									break
								}
							}
						}
						if !ok && !provenswitch.On() && exactForCall && !opts.NoiseStrict() && pCtx.Err() == nil &&
							(input.method == http.MethodGet || input.method == http.MethodHead) {
							liveDest := liveDestination(pCtx, input)
							if exactPrev := lookupExactLiveReadRepeat(input, liveDest, db); exactPrev != nil {
								stub, ok, diag, lmiss, repeat = exactPrev, true, nil, nil, true
							} else if !integrations.MockReplaySession(db) {
								repeatNoise := h.newStrictNoiseFor(pCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
								if appPrev, hit := h.lookupAppMadeLiveReadRepeat(pCtx, input, liveDest, db, repeatNoise); hit && appPrev.answered != nil && (appPrev.rec == nil || httpFinalMayServe(pCtx, db, input, appPrev.rec, nil)) {
									remPool, _ := db.GetPerTestMocksInWindow()
									if h.selectNextUnusedAppMadeRepeatMock(pCtx, appPrev.rec, FilterHTTPMocks(remPool), nil, db, repeatNoise) == nil {
										if hydrated, herr := withResponse(appPrev.answered); herr == nil && hydrated != nil {
											stub, ok, diag, lmiss, repeat = hydrated, true, nil, nil, true
										}
									}
								}
							}
						}
						if !ok && exactForCall && !provenswitch.On() && !integrations.MockReplaySession(db) && !opts.NoiseStrict() && pCtx.Err() == nil &&
							(input.method == http.MethodGet || input.method == http.MethodHead) {
							repeatNoise := h.newStrictNoiseFor(pCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
							if dynStub := h.strictDynamicRepeatRead(pCtx, input, db, repeatNoise); dynStub != nil {
								stub, ok, diag, lmiss, repeat = dynStub, true, nil, nil, true
							}
						}
						if !ok && extra == 0 && !restaged() && integrations.UnheldWhy(db) == "" {
							if rt, hit := h.tryReadThrough(pCtx, input, db, diag, lmiss); hit {
								stub, ok, diag, lmiss, repeat = rt, true, nil, nil, true
							}
						}
						if !ok && exactForCall && !ambiguousRedacted && extra == 0 && !restaged() && integrations.UnheldWhy(db) == "" {
							if cc, hit := h.tryColdCacheRead(pCtx, input, request, db, headerNoise, bodyNoise, urlNoise, diag, lmiss, restaged); hit {
								stub, ok, diag, lmiss, repeat = cc, true, nil, nil, true
							}
						}
						if !ok && (lmiss == nil || !lmiss.moved) && h.hasOpenAtStopHTTPMocks(db) {
							openCtx := context.WithValue(pCtx, openAtStopOnlyKey{}, true)
							oOK, oStub, _, oErr := h.matchOf(openCtx, input, db, nil, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, detect, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate)
							if errors.Is(oErr, errAmbiguousRedactedURL) {
								ambiguousRedacted = true
								oErr = nil
							}
							if oErr != nil {
								return oErr
							}
							if oOK && oStub != nil {
								stub, ok, diag, lmiss = oStub, true, nil, nil
							}
						}
						if !ok && !ambiguousRedacted && lmiss == nil && extra == 0 && !restaged() && integrations.UnheldWhy(db) == "" && canRunAbsentHeaderFallbackCtx(pCtx, diag, db) {
							fbCtx := context.WithValue(pCtx, absentHeaderFallbackOnlyKey{}, true)
							fbHow := servedAs{}
							fbOK, fbStub, _, fbErr := h.matchServing(fbCtx, &fbHow, input, db, mockDb, headerNoise, bodyNoise, urlNoise, false, false, opts.NoiseStrict(), !opts.DisableStatefulMocks, !opts.DisableMockCorrelation)
							if errors.Is(fbErr, errAmbiguousRedactedURL) {
								ambiguousRedacted = true
								fbErr = nil
							}
							if fbErr != nil {
								return fbErr
							}
							if fbOK && fbStub != nil {
								stub, ok, diag, lmiss = fbStub, true, nil, nil
								if len(fbHow.toleratedAbsentKeys) > 0 {
									reportHeaderAbsentTolerated(pCtx, input, stub, fbHow.toleratedAbsentKeys, call)
								}
							}
						}
					}
					return nil
				}

				if !ok && err == nil && cachedMissReport == nil && !whoRefused && !ssFastNoMatch {
					if h.canUseHTTPStartHerdMiss(reqCtx, input, db, mockDb, follow.Next, opts) {
						ranHerdPath = true
						herdShape = buildHTTPStartHerdCallShape(reqCtx, input, db, exactForCall, outsideForCall, headerNoise, bodyNoise, urlNoise, opts)
						var (
							ranProbe  bool
							herdTrack httpStartHerdTrack
						)
						sharedMiss, herdErr := integrations.RunStartHerdMiss(
							reqCtx,
							db,
							integrations.StartHerdMissKey{Kind: models.HTTP, CallShape: herdShape},
							func(pCtx context.Context) (integrations.StartHerdProbeResult, error) {
								ranProbe = true
								httpStartHerdProbeCount.Add(1)
								if pErr := runOutsideFallbackAndMatch(withHTTPStartHerdTrack(pCtx, &herdTrack)); pErr != nil {
									return 0, pErr
								}
								res := classifyHTTPStartHerdResult(ok, stub, ambiguousRedacted, lmiss, diag, extra, restaged, db, &herdTrack)
								if res == integrations.StartHerdNothingThere {
									h.recordHTTPStartHerdMissMeta(herdShape, diag)
								}
								return res, nil
							},
						)
						herdNonShareable = herdTrack.nonShareable.Load()
						if herdErr != nil {
							err = herdErr
						} else if !ok && sharedMiss && !ranProbe {
							sharedHerdMissFollower = true
						}
					} else {
						// Standard (non-herd) match path: primary matching runs here;
						// the shared fallback block below runs identically.
						detect, correlate := opts.NoiseDetection(), !opts.DisableMockCorrelation
						if exactForCall {
							correlate = true
						}
						how = servedAs{}
						ok, stub, diag, err = h.matchServing(reqCtx, &how, input, db, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, detect, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate) // calling match function to match mocks
						reportServedAnother(reqCtx, input, stub, how, call, urlNoise)
						if exactForCall && !ok && err == nil && (diag == nil || !diag.outsidePauseRefused) && integrations.OwnRepeat(db) {
							ok, stub, diag, err = h.matchOf(reqCtx, input, db, mockDb, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, false, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate)
						}
						if !ok && err == nil && (diag == nil || (diag.answered == nil && diag.variable == nil && !diag.outsidePauseRefused)) &&
							!integrations.LearnEnded(db) && !integrations.MockReplaySession(db) &&
							h.isHTTPOutsideTestAnyMode(db, mockDb) {
							if diskHit, diskErr := h.tryFindExactAppStartDiskMock(reqCtx, db, input, liveDestination(reqCtx, input), headerNoise); diskErr != nil {
								if h.Logger != nil {
									h.Logger.Debug("app-start exact disk lookup fell through on error", zap.Error(diskErr))
								}
							} else if diskHit != nil {
								ok, stub, diag = true, diskHit, nil
							}
						}
						if !provenswitch.On() && (exactForCall || (httpStoreExactMatching(db) && outsideForCall && (!integrations.ExactServing(db) || integrations.RecordedWindowScheduleOf(db) != nil))) && !ok && err == nil && (diag == nil || (diag.answered == nil && diag.variable == nil && !diag.outsidePauseRefused)) && !integrations.LearnEnded(db) && !integrations.MockReplaySession(db) && h.isHTTPOutsideTestAnyMode(db, mockDb) {
							strictN := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
							if picked := h.selectOutsideRuleASecondLookFromStore(reqCtx, input, liveDestination(reqCtx, input), db, strictN, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic); picked != nil {
								if isOutsideCallInGap(db) {
									if dbUsed := integrations.ServingIn(reqCtx, db); dbUsed != nil {
										_ = dbUsed.MarkMockAsUsed(*picked)
									}
								}
								ok, stub, diag = true, picked, nil
							}
						}
					}
				}
			}
			if errors.Is(err, errClientGone) || (peerWatch != nil && peerWatch.peerGone.Load()) {
				stopWatch()
				// No one is left to answer, and a match cut short is no
				// miss: the connection ends as if read to its end.
				h.Logger.Debug("the client left while its call was being matched", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				errCh <- io.EOF
				return
			}
			if errors.Is(err, errAmbiguousRedactedURL) {
				ambiguousRedacted = true
				ok, stub, err = false, nil, nil
			}
			if err != nil {
				stopWatch()
				utils.LogError(h.Logger, err, "error while matching http mocks", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				errCh <- err
				return
			}
			// Under exact serving, a call one more than the open test
			// recorded is answered again when it is a repeated read the
			// test's mapping names (integrations.AnswerRepeatRead): the
			// test recorded it at least twice, every time with one answer.
			// It is asked once (the full round asked already where extra
			// is set), and the miss below reads its count. A store that
			// serves no test exactly holds no answered recording: the
			// request then matches none, and nothing changes. A call
			// whose view moved is told neither (-1) and matches none: no
			// recording of a list that may be of another view answers it
			// again.
			if !ok && !whoRefused && !ambiguousRedacted && (diag == nil || !diag.outsidePauseRefused) && exactForCall && !opts.NoiseStrict() && reqCtx.Err() == nil && !isReadOnlyHTTPInput(input) {
				if exactPrev := lookupExactLiveBareReceiptWriteRepeat(input, liveDestination(reqCtx, input), db); exactPrev != nil {
					stub, ok, diag, lmiss, repeat = exactPrev, true, nil, nil, true
				}
			}
			if !ok && !whoRefused && !ambiguousRedacted && cachedMissReport == nil && !ranHerdPath && (diag == nil || !diag.outsidePauseRefused) {
				if extra < 0 {
					extra, extraAt, extraMatched = h.extraCallOf(reqCtx, input, db, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableMockCorrelation)
				}
				if again, yes := integrations.AnswerRepeatRead(db, extraMatched); yes {
					if hydrated, respErr := withResponse(again.Mock); respErr == nil && hydrated != nil && hydrated.Spec.HTTPResp != nil {
						// One line per read a replay answers once more, as it
						// answers it: the test, the read as the replay named
						// it, and how many times the test recorded it.
						h.Logger.Info("answered a repeated read once more than its test recorded it: the test's mapping names it a read recorded at least twice, every time with one answer",
							zap.String("test", again.Test), zap.String("call", shapeSummary(request)), utils.PathTagField(models.URLPathTag(ctx, request.Method, request.URL)), zap.String("read", again.Mock.TestModeInfo.ReadMark().Name), zap.Int("recorded", again.Recorded), zap.String("mock", again.Mock.Name))
						stub, ok, diag, lmiss, repeat = hydrated, true, nil, nil, true
					}
				}
				if !ok && !provenswitch.On() && extra > 0 && len(extraMatched) > 0 && reqCtx.Err() == nil &&
					isReadOnlyHTTPInput(input) {
					// In default strict mode, an identical repeat of a READ
					// (GET/HEAD or proven read-only POST such as GraphQL query,
					// ES _search/_count, or DynamoDB GetItem/Query/Scan) the
					// open test already answered is answered again with its
					// last matching recording (exact equality only, never a
					// write or message delivery such as SQS ReceiveMessage).
					repeatNoise := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
					liveDest := liveDestination(reqCtx, input)
					// Same host always comes first on repeats as well.
					for _, requireSameHost := range []bool{true, false} {
						for i := len(extraMatched) - 1; i >= 0; i-- {
							cand := extraMatched[i]
							if cand == nil || !hasHTTPResponseOrSpilled(cand) || models.IsMessageDelivery(cand) {
								continue
							}
							sameHost := sameDestination(liveDest, recordedDestination(cand))
							if requireSameHost != sameHost {
								continue
							}
							if !cand.StatesLifetime() && !sameHost {
								continue
							}
							if !hasVariables(cand) && len(strictDiff(reqCtx, input, liveDest, cand, repeatNoise)) != 0 {
								continue
							}
							if !httpFinalMayServe(reqCtx, db, input, cand, extraMatched) {
								continue
							}
							hydrated, respErr := withResponse(cand)
							if respErr != nil || hydrated == nil || hydrated.Spec.HTTPResp == nil {
								continue
							}
							stub, ok, diag, lmiss, repeat = hydrated, true, nil, nil, true
							break
						}
						if ok {
							break
						}
					}
				}
				if !ok && !provenswitch.On() && exactForCall && !opts.NoiseStrict() && reqCtx.Err() == nil &&
					(input.method == http.MethodGet || input.method == http.MethodHead) {
					liveDest := liveDestination(reqCtx, input)
					if exactPrev := lookupExactLiveReadRepeat(input, liveDest, db); exactPrev != nil {
						stub, ok, diag, lmiss, repeat = exactPrev, true, nil, nil, true
					} else if !integrations.MockReplaySession(db) {
						repeatNoise := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
						if appPrev, hit := h.lookupAppMadeLiveReadRepeat(reqCtx, input, liveDest, db, repeatNoise); hit && appPrev.answered != nil && (appPrev.rec == nil || httpFinalMayServe(reqCtx, db, input, appPrev.rec, nil)) {
							remPool, _ := db.GetPerTestMocksInWindow()
							if h.selectNextUnusedAppMadeRepeatMock(reqCtx, appPrev.rec, FilterHTTPMocks(remPool), nil, db, repeatNoise) == nil {
								if hydrated, herr := withResponse(appPrev.answered); herr == nil && hydrated != nil {
									stub, ok, diag, lmiss, repeat = hydrated, true, nil, nil, true
								}
							}
						}
					}
				}
				if !ok && exactForCall && reqCtx.Err() == nil && (!requestHasClockDateOrTime(input) || isReadOnlyOrLookupHTTPInput(input)) {
					// An equal read or data-bearing lookup always gets its own
					// recording, even when an earlier look-alike call in the same
					// test already consumed it (extraCallOf skips look-alike
					// claims from extraMatched). Also recovers dated own reads
					// stolen by a new-id lookalike call.
					bindingStore, testStamp, _ := dynamicValBindingsFor(db)
					servedTracker := servedInReplayFor(db)
					if (bindingStore != nil && testStamp != 0) || servedTracker != nil {
						repeatNoise := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
						liveDest := liveDestination(reqCtx, input)
						isStolenLookalike := func(cm *models.Mock) bool {
							if !hasHTTPResponseOrSpilled(cm) || models.IsMessageDelivery(cm) {
								return false
							}
							if !isReadOnlyOrLookupHTTPInput(input) && isHTTPDataFreeWrite(input, cm) {
								return false
							}
							if !liveReadHeadersEqual(input.header, cm.Spec.HTTPReq.Header, repeatNoise) {
								return false
							}
							if bindingStore != nil && testStamp != 0 && bindingStore.wasLookalikeClaim(testStamp, cm.Name) {
								return true
							}
							return servedTracker != nil && servedTracker.wasServedByLookalike(cm.Name)
						}
						var stolen *models.Mock
						if !requestHasClockDateOrTime(input) {
							stolen = h.findConsumedExactMatch(reqCtx, input, liveDest, db, newStrictSieve(input, repeatNoise), repeatNoise, isStolenLookalike)
						} else if consumed, hasConsumed := integrations.ConsumedInCallView(db); hasConsumed {
							nowClock := integrations.AppClockNow(db, time.Now())
							liveDateSig := liveReadDateSignature(input)
							for _, cm := range consumed {
								if cm == nil || cm.Kind != models.HTTP || !isStolenLookalike(cm) {
									continue
								}
								if !integrations.OwnedByOpenTest(db, cm) {
									continue
								}
								if servedTracker != nil && liveDateSig != "" {
									if prevSig, okSig := servedTracker.servedDateSigOf(cm.Name); okSig && prevSig != liveDateSig {
										continue
									}
								}
								if httpMockFitsWithoutMarksClockOK(reqCtx, input, liveDest, cm, repeatNoise, nowClock) {
									stolen = cm
									break
								}
							}
						}
						if stolen != nil && httpFinalMayServe(reqCtx, db, input, stolen, nil) {
							if hydrated, respErr := withResponse(stolen); respErr == nil && hydrated != nil && hydrated.Spec.HTTPResp != nil {
								if !isReadOnlyOrLookupHTTPInput(input) {
									if bindingStore != nil && testStamp != 0 {
										bindingStore.clearLookalikeClaim(testStamp, stolen.Name)
									}
									if servedTracker != nil {
										servedTracker.clearServedByLookalike(stolen.Name)
									}
								}
								stub, ok, diag, lmiss, repeat = hydrated, true, nil, nil, true
							}
						}
					}
				}
				if !ok && exactForCall && !provenswitch.On() && !integrations.MockReplaySession(db) && !opts.NoiseStrict() && reqCtx.Err() == nil &&
					(input.method == http.MethodGet || input.method == http.MethodHead) {
					repeatNoise := h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db)
					if dynStub := h.strictDynamicRepeatRead(reqCtx, input, db, repeatNoise); dynStub != nil {
						stub, ok, diag, lmiss, repeat = dynStub, true, nil, nil, true
					}
				}
				// Deduplicated session read-through exact fallback: runs
				// strictly AFTER primary matching, OwnRepeat, extra-call
				// diagnosis, and AnswerRepeatRead miss, and never masks an
				// extra call, moved/restaged/unheld view, changed call
				// (MatchPhaseStrict or full-round learnMiss), variable
				// mismatch, or exhausted stateful walk.
				if !ok && extra == 0 && !restaged() && integrations.UnheldWhy(db) == "" {
					if rt, hit := h.tryReadThrough(reqCtx, input, db, diag, lmiss); hit {
						stub, ok, diag, lmiss, repeat = rt, true, nil, nil, true
					}
				}
				if !ok && exactForCall && !ambiguousRedacted && extra == 0 && !restaged() && integrations.UnheldWhy(db) == "" {
					if cc, hit := h.tryColdCacheRead(reqCtx, input, request, db, headerNoise, bodyNoise, urlNoise, diag, lmiss, restaged); hit {
						stub, ok, diag, lmiss, repeat = cc, true, nil, nil, true
					}
				}
				// Last-resort fallback for calls recorded as still waiting for
				// their answer (its first byte, or the rest after its head)
				// when the recording stopped (Fault.OpenAtStop). Excluded from every primary pass so an
				// open-at-stop copy can never shadow an answered recording of
				// the same request; matched here under the same noise,
				// provenswitch, and window rules. On a hit, matchOf has
				// already marked/consumed the mock and it flows into the
				// normal matched path (answerFault -> serveFault -> hold).
				if !ok && (lmiss == nil || !lmiss.moved) && h.hasOpenAtStopHTTPMocks(db) {
					detect, correlate := opts.NoiseDetection(), !opts.DisableMockCorrelation
					if exactForCall {
						correlate = true
					}
					openCtx := context.WithValue(reqCtx, openAtStopOnlyKey{}, true)
					oOK, oStub, _, oErr := h.matchOf(openCtx, input, db, nil, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, detect, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate)
					if errors.Is(oErr, errClientGone) || (peerWatch != nil && peerWatch.peerGone.Load()) {
						stopWatch()
						h.Logger.Debug("the client left while its call was being matched", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
						errCh <- io.EOF
						return
					}
					if errors.Is(oErr, errAmbiguousRedactedURL) {
						ambiguousRedacted = true
						oErr = nil
					}
					if oErr != nil {
						stopWatch()
						utils.LogError(h.Logger, oErr, "error while matching open-at-stop http mocks", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
						errCh <- oErr
						return
					}
					if oOK && oStub != nil {
						stub, ok, diag, lmiss = oStub, true, nil, nil
					}
				}
				// Opt-in Pass-1 guarded absent-header-key fallback (OFF by
				// default): runs strictly AFTER every strict pass (primary
				// exact, dynamic-ID, giant coarse, env-rewrite, S12
				// background), AnswerRepeatRead, session tryReadThrough, and
				// open-at-stop (keeping today's order: held open first) have
				// all missed with zero strict schema survivors, and never
				// under KEPLOY_PROVEN=1 or expectContinueRefusedOnly.
				if !ok && !ambiguousRedacted && lmiss == nil && extra == 0 && !restaged() && integrations.UnheldWhy(db) == "" && canRunAbsentHeaderFallbackCtx(reqCtx, diag, db) {
					fbCtx := context.WithValue(reqCtx, absentHeaderFallbackOnlyKey{}, true)
					fbHow := servedAs{}
					fbOK, fbStub, _, fbErr := h.matchServing(fbCtx, &fbHow, input, db, mockDb, headerNoise, bodyNoise, urlNoise, false, false, opts.NoiseStrict(), !opts.DisableStatefulMocks, !opts.DisableMockCorrelation)
					if errors.Is(fbErr, errClientGone) || (peerWatch != nil && peerWatch.peerGone.Load()) {
						stopWatch()
						h.Logger.Debug("the client left while matching absent-header fallback http mocks", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
						errCh <- io.EOF
						return
					}
					if errors.Is(fbErr, errAmbiguousRedactedURL) {
						ambiguousRedacted = true
						fbErr = nil
					}
					if fbErr != nil {
						stopWatch()
						utils.LogError(h.Logger, fbErr, "error while matching absent-header fallback http mocks", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
						errCh <- fbErr
						return
					}
					if fbOK && fbStub != nil {
						stub, ok, diag, lmiss = fbStub, true, nil, nil
						if len(fbHow.toleratedAbsentKeys) > 0 {
							reportHeaderAbsentTolerated(reqCtx, input, stub, fbHow.toleratedAbsentKeys, call)
						}
					}
				}
			}
			stopWatch()
			if peerWatch != nil && peerWatch.peerGone.Load() {
				h.Logger.Debug("the client left while its call was being matched", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				errCh <- io.EOF
				return
			}

			// The recording matched is named, not dumped: its credentials and
			// body are the application's content too, and the test set holds it.
			if ce := h.Logger.Check(zap.DebugLevel, "after matching the http request"); ce != nil {
				ce.Write(zap.Bool("isMatched", ok), zap.String("mock name", mockNameOf(stub)), zap.Error(err))
			}

			if ok {
				bumpHTTPRefusalCacheVersion(db)
			}
			if !ok {
				var (
					report *models.MockMismatchReport
					staged bool
				)
				if cachedMissReport != nil {
					report = cachedMissReport
					integrations.StampMark(report, call)
				} else {
					if sharedHerdMissFollower {
						if integrations.HasCallOutcomeRecorder(db) {
							integrations.RecordCallOutcome(db, integrations.CallOutcomeEvent{
								Kind:    models.HTTP,
								Matched: false,
							})
						}
						meta := h.lookupHTTPStartHerdMissMeta(herdShape)
						diag = &matchDiag{
							phase:      meta.phase,
							candidates: meta.candidates,
							pool:       []*models.Mock{},
						}
						extra = 0
					}
					fastShapeRefused := diag != nil && diag.shapeBucketRefused
					// Build mismatch report for the user (surfaced in the mismatch
					// table, the report yaml and `keploy report`). Every read of
					// it is of the view the call was read in: a full-round call,
					// which serves from the view in force, reads its miss only in
					// the view its learn step read, and nothing once a test's
					// begin or end replaced it, so the miss names no recording of
					// another test's view, or the pool's, as its closest.
					db = integrations.DiagnoseInCallView(db)
					if !sharedHerdMissFollower && !fastShapeRefused && !ambiguousRedacted && lmiss == nil && exactForCall && bytes.IndexByte(input.body, '[') >= 0 {
						// A call that came with an array in another order is
						// unstable_order in every round, not only the full one.
						// input.body is already decompressed per Content-Encoding
						// above (the raw wire bytes stay in input.encoded) -- the
						// exact decoded bytes orderMiss -> liveParts -> learn.DecodeJSON
						// reads. A decoded body without '[' holds no JSON array, so
						// it cannot be unstable_order and needs no learn-scope read.
						lmiss = h.orderMiss(reqCtx, input, db, h.newLearnNoise(opts, bodyNoise, urlNoise).withSources(db))
					}
					if lmiss != nil {
						diag = lmiss.diag()
					}
					// Under exact serving: one call more than the test recorded?
					// Any other miss is diagnosed against the test's answered
					// recordings too (answeredDiag): they are in no read now.
					// Both read the request's destination as it came (reqCtx): a
					// reading now would be a use of its connection's container in
					// the scope open now, the next test's once a test ended.
					// Where the full round was told already (extra) it read
					// this same held store: asking again would repeat that
					// read. A call told neither (-1, its view moved) misses
					// plainly: no extra call, no recording made elsewhere and
					// no repeat note are named for it. Asked again on the
					// call's one hold, it is told neither again: views are
					// installed new and never again, so a hold that saw its
					// view move sees it moved from then on.
					n, nAt := extra, extraAt
					if ambiguousRedacted || sharedHerdMissFollower || fastShapeRefused {
						n = 0
					} else if n < 0 {
						n, nAt = h.extraCall(reqCtx, input, db, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableMockCorrelation)
					}
					if !sharedHerdMissFollower && !fastShapeRefused && !ambiguousRedacted && n == 0 && lmiss == nil {
						// (A learn-step miss names the candidate it refused.)
						diag = h.answeredDiag(reqCtx, input, db, diag, headerNoise, bodyNoise, urlNoise)
					}
					missCtx := withExactMatching(ctx, exactForCall)
					if noise.HasAbsentHeaderBucket() {
						missCtx = withAbsentHeaderBucket(missCtx, noise.absentBucket())
					}
					var diagMocks []*models.Mock
					if sharedHerdMissFollower || fastShapeRefused {
						diagMocks = []*models.Mock{}
					}
					var hint string
					report, hint = h.buildHTTPMismatchReportHinted(missCtx, request, input.body, db, diagMocks, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, diag)
					if sharedHerdMissFollower && report != nil {
						report.NextSteps = "Repeated unrecorded HTTP call (same as an earlier miss in this snapshot); no matching HTTP recording was found."
					} else if hint != "" {
						report.NextSteps = strings.TrimSpace(report.NextSteps + " " + hint)
					}
					if n > 0 && report != nil {
						report.MissKind, report.Recorded = models.MissExtraCall, n
						report.SkippedReads = h.skippedReadsOf(reqCtx, input, db, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableMockCorrelation)
					}
					// The miss was decided where the request first read the
					// round: whether that read found a staging is told from it.
					integrations.StampMark(report, call)
					// A call that is a recording made elsewhere (another test's,
					// or a worker-scope one not reached yet) is named as that
					// recording: it did not change, so no learn-step reason
					// explains it.
					// It is asked of the round the request's first read found it
					// made in (notOwnedRecording): never a recording that read
					// held as its view's own, nor one of a set the replay staged
					// under the request, which the miss then says. A call one
					// more than the test recorded is named only as an earlier
					// test's recording, made before the test's own of it
					// (notOwnedRecordingBefore): the replay passed that test
					// without the call, which moved here (its first use, with
					// that test skipped). It stays an extra call. No later
					// test's recording is named for it, and none when keploy
					// cannot place the test's own (nAt zero).
					var elsewhere *models.Mock
					staged = false
					if !sharedHerdMissFollower && !fastShapeRefused && !ambiguousRedacted && report != nil && exactForCall && (n == 0 || !nAt.IsZero()) {
						elsewhere, staged = notOwnedRecordingBefore(reqCtx, input, db, h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db), call, nAt)
					} else if report != nil {
						// A call no lookup is asked for (its view moved, or
						// keploy cannot place the test's own recording of it)
						// names no recording made elsewhere, but whether the
						// replay staged a set under it is no claim about the
						// test's answered calls: in record's full round its
						// hold tells it, after the report's reads. A staging
						// installs a view, so a call held to the view it was
						// read in is moved by it too.
						staged = restaged()
					}
					// A call identical to one an earlier test made, whose
					// recording already answered: the application asked again
					// where its recording did not (models.RepeatNote). In
					// record's full round the learn step finds no recorded call
					// of the test for it (unmocked_call), which the note keeps
					// as judging's code and explains; a learn reason that names
					// a recorded call of the test the request changed from is
					// kept as it is. A call made elsewhere keeps that reason and
					// its closest and gets the note beside it (markRepeat): at
					// record a test in between refilled the cache with the same
					// call, which this replay, inside the cache's span there,
					// never made, so its recording is what the call matches.
					var earlier integrations.AnsweredCall
					repeated := false
					if !sharedHerdMissFollower && !fastShapeRefused && !ambiguousRedacted && exactForCall && n == 0 && report != nil && (elsewhere != nil || lmiss == nil || lmiss.res.Reason == models.MissUnmockedCall) {
						earlier, repeated = repeatNoteOf(reqCtx, input, db, h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db), n)
					}
					// A call of the test's own that changed (it is no
					// recording made elsewhere, nor one call more than the test
					// recorded) names the latest recording another test made of
					// its method and path before the test's own
					// (earlierRecording): judging reads whether the replay
					// skipped that test, whose write the call's change then
					// likely follows. The miss stays the test's own.
					var earlierRec *models.Mock
					if !sharedHerdMissFollower && !fastShapeRefused && !ambiguousRedacted && elsewhere == nil && !staged && n == 0 && report != nil && exactForCall {
						earlierRec = earlierRecording(reqCtx, input, db, h.newStrictNoiseFor(reqCtx, input, headerNoise, bodyNoise, urlNoise).withSources(db), call)
					}
					// The call's view went after the call was decided: a
					// test's begin or end replaced it before the miss was
					// diagnosed, or while it was, between any two of the
					// reads above. Asked after every one of them, so a move
					// during them is told too, and then the miss carries
					// nothing any of them read (viewless): no closest
					// recording, no diff, no recording made elsewhere, no
					// earlier test's recording of its method and path, no
					// repeat note and no next step of a comparison, whichever
					// view a read was of. Nor does it get its learn step's
					// reason (learnMiss.explain): that code is judging's class
					// of a call compared in its view. It gets view_replaced
					// (models.MissViewReplaced) with the line that says why,
					// so judging counts it as a miss and record's reason for
					// the failed test says why. It keeps its kind, and the
					// count of an extra call, decided before the move. A learn
					// step's moved miss tells the move itself, with no code.
					gone := ""
					if report != nil {
						gone = integrations.CallViewGoneWhy(db)
					}
					if gone != "" {
						viewless(report)
						elsewhere, repeated, earlierRec = nil, false, nil
					}
					if earlierRec != nil {
						report.Earlier = earlierRec.Name
					}
					if elsewhere != nil && integrations.OwnsStartup(db, call, elsewhere.Name) {
						// One of the set's plain startup: recordings, which a
						// call in a test's window is that test's own call of:
						// made outside every test, not elsewhere.
						markOutsideTests(report, elsewhere, hint)
					} else if elsewhere != nil {
						markNotOwned(report, elsewhere)
					} else if lmiss != nil {
						lmiss.explain(report, gone != "")
					}
					if staged {
						report.NextSteps = strings.TrimSpace(report.NextSteps + " " + restagedNote)
					} else if why := integrations.UnheldWhy(db); why != "" && report != nil {
						// The store marked the request's round but could not
						// hold it: its matcher read nothing (HoldToRound).
						report.NextSteps = strings.TrimSpace(report.NextSteps + " " + why)
					}
					if repeated {
						markRepeat(report, earlier, madeOutsideTests(db, earlier), hint)
					}
					if gone != "" && (lmiss == nil || !lmiss.moved) {
						report.Reason = models.MissViewReplaced
						report.NextSteps = strings.TrimSpace(report.NextSteps + " " + gone)
					}
					if refusalCacheArmed && refusalCache != nil && !sharedHerdMissFollower && !herdNonShareable &&
						!staged && gone == "" &&
						reqCtx.Err() == nil && ctx.Err() == nil &&
						!restaged() && integrations.UnheldWhy(db) == "" && !integrations.CallViewMoved(db) &&
						n == 0 && lmiss == nil && !ambiguousRedacted && report != nil &&
						(diag == nil || (diag.answered == nil && diag.variable == nil && (!diag.outsidePauseRefused || (diag.shapeBucketRefused && isReadOnlyHTTPInput(input))))) {
						refusalCache.store(refusalCacheKey, report)
					}
				}
				// One path tag names the call in the lines below, the error
				// and the report the console and the report print: the
				// report's, made as it was built, else the request's.
				missTag := models.URLPathTag(ctx, request.Method, request.URL)
				if report != nil && report.PathTag != "" {
					missTag = report.PathTag
				}
				if report != nil {
					// Per-call HTTP detail at Debug; the canonical, protocol-
					// agnostic mock-mismatch WARN is emitted once in
					// proxy.sendMockNotFoundErrorFrom (where every parser's miss
					// funnels), so this stays Debug to avoid double-logging.
					// The call by its shape and the fields it differs in,
					// never the summary or the diff: they hold what the call
					// sent, for the user's own report.
					h.Logger.Debug("no matching http mock found for outgoing request",
						zap.String("protocol", report.Protocol),
						zap.String("destination", models.HostLogName(ctx, report.Destination)),
						zap.String("call", shapeSummary(request)), utils.PathTagField(missTag),
						zap.String("match_phase", report.MatchPhase),
						zap.Int("candidates", report.CandidateCount),
						zap.String("closest", report.ClosestMock),
						zap.Strings("differs", models.MissLogDiffers(report)),
						zap.Stringer("next_step", models.LazyMissLogNextStep(report)))
				}

				if ambiguousRedacted && report != nil {
					report.Diff = errAmbiguousRedactedURL.Error()
					report.NextSteps = "Multiple equal-tier redacted URL recordings with different URLs and responses matched; refusing to guess."
				}

				// On-miss policy (keploy mock replay --on-miss): passthrough or
				// record dials the real dependency and relays the exchange so an
				// unrecorded call succeeds instead of hard-failing. record also
				// captures it for the CLI to append to the set at end-of-run.
				if !ambiguousRedacted && opts.OnMiss.PassesThroughOnMiss() {
					handled, phErr := h.serveOnMiss(ctx, clientConn, reqBuf, request, input.body, dstCfg, opts)
					if phErr != nil && ctx.Err() != nil {
						// The call's end cut the passthrough short (its
						// dial, the dependency's answer, which
						// pUtil.InterruptOnDone ends then, or the write to
						// the client): no answer is owed, and it is no miss.
						return
					}
					if phErr != nil {
						h.Logger.Debug("on-miss passthrough failed; falling back to hard miss", zap.Error(phErr), zap.Any("metadata", utils.GetReqMeta(ctx, request)))
					} else if handled {
						// Served live — continue the keep-alive loop for the next
						// request on this connection. Not reported as a miss.
						reqBuf, err = nextRequest(ctx, h.Logger, client, rest)
						if err != nil {
							h.Logger.Debug("client closed connection after on-miss passthrough", zap.Error(err))
							errCh <- nil
							return
						}
						continue
					}
				}

				// No mock matched — mark whether the miss is one more run
				// of the application's background work (a worker: or
				// startup: recording of the set the call was marked in,
				// apart from noise, bound values, and reads of the clock),
				// after any on-miss passthrough above so live-served calls
				// pay nothing (background_mark.go).
				// Skip walking all background recordings per caller when the
				// staging-scoped ShapeBucketIndex already proved this request
				// was never recorded in the whole staged set (unless env
				// rewrites or bound values could map the live token onto a
				// recorded background call).
				skipShapeRefusedBg := diag != nil && diag.shapeBucketRefused && !envrewrite.Active(reqCtx) && !httpCallHasBoundValues(mockDb, call)
				if !sharedHerdMissFollower && !ambiguousRedacted && !skipShapeRefusedBg {
					h.markBackground(reqCtx, report, input, db, mockDb, call, staged, headerNoise, bodyNoise, urlNoise)
				}

				// Send a 502 so the application gets a proper HTTP error
				// instead of a silent connection close.
				noMockBody := "keploy: no matching mock found for this HTTP request\n"
				noMock := fmt.Sprintf("HTTP/%d.%d 502 Bad Gateway\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
					request.ProtoMajor, request.ProtoMinor, len(noMockBody), noMockBody)
				// The error names the call by its path's shape
				// (shapeSummary), whatever its report says: the proxy and
				// the parser log the error, and a segment of any look can
				// hold what the call sent (a token, a user's name). The
				// report keeps its summary for the user's own view.
				baseErr := fmt.Errorf("%w for %s", ErrMockNotMatched, models.WithPathTag(shapeSummary(request), missTag))
				missErr := models.NewMockMismatchError(baseErr, report)
				// The miss is queued for the test that made it before the app
				// sees the 502. The replay reads a test's misses once the app
				// has answered it (proxy.GetMockErrors), and the app answers
				// only after it has read the 502, so a test that ends as soon
				// as it reads the 502 still has its miss, and the next test is
				// never charged with it. That holds with the proven switch off
				// as well. Queued after the 502, as it was there, the miss
				// raced the app's answer: an app that answered first had its
				// miss charged to the test after it (enterprise pipeline
				// 11651: get-quote-1's GET /fx filed under get-rates-1, and
				// get-quote-1's difference learned as noise).
				reported := models.ReportMockMismatch(ctx, missErr)
				if _, err := clientConn.Write([]byte(noMock)); err != nil {
					h.Logger.Debug("failed to write 502 response to client", zap.Error(err), zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				}
				switch {
				case reported && provenswitch.On():
					// Reported, it is not returned again.
					errCh <- nil
				case reported:
					// Returned as well, as reported: the connection ends and
					// the miss is logged as they always were with the switch
					// off, and it is not reported a second time.
					errCh <- models.MismatchReported{Err: missErr}
				default:
					errCh <- missErr
				}
				return
			}

			if stub == nil {
				utils.LogError(h.Logger, nil, "matched mock is nil", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				errCh <- errors.New("matched mock is nil")
				return
			}

			// Emit the deterministic excusal audit trail ONCE for the single
			// winning mock (never during candidate evaluation), queued before
			// writing the response to the client so the test's read never races
			// the answer.
			if envrewrite.Active(reqCtx) {
				if hdrExcusals, fieldExcusals := h.collectWinningExcusals(reqCtx, input, stub, headerNoise, bodyNoise, urlNoise, db, exactForCall || how.strictBg); len(hdrExcusals) > 0 || len(fieldExcusals) > 0 {
					reportFieldExcusals(reqCtx, input, stub, hdrExcusals, fieldExcusals, call)
				}
			}

			// A once series' first recording begins its chain on this
			// connection, and the recording the chain named carries it on
			// (integrations.OnceChainOnConn); any other answer, and a call
			// that ended above, leave it ended.
			chain.Answered(mockDb, stub.Name, followed, call)

			// A mock whose call ended in a fault gets the fault, as the
			// upstream gave it (serveFault), not its head as a whole answer.
			if fault := h.answerFault(ctx, stub); fault != nil {
				over, ferr := h.serveFault(ctx, mockDb, clientConn, stub, fault)
				if ferr != nil {
					if ctx.Err() != nil {
						return
					}
					utils.LogError(h.Logger, ferr, "failed to serve the matched mock's fault; the connection is closed with no answer", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
					errCh <- ferr
					return
				}
				if over {
					errCh <- nil
					return
				}
			}

			wireTee, writeConn := beginStartupWireTee(mockDb, clientConn, stub)

			// An answer recorded later than the run's place now is written
			// as the run reaches each part's recorded place (heldAnswerOf,
			// writeHeld): the call was matched and consumed above, in its
			// own test. Whether the call could have been answered with
			// another of its test's recordings is the matcher's dry
			// judgement, as an extra call's is (answeredMatch).
			same := func(twins []*models.Mock) bool {
				return h.answeredMatch(reqCtx, input, db, headerNoise, bodyNoise, urlNoise, !opts.DisableAutoURLDynamic, opts.NoiseDetection(), opts.NoiseStrict(), !opts.DisableMockCorrelation)(twins)
			}
			if held, err := h.heldAnswerOf(stub, request, mockDb, repeat, same); err != nil {
				wireTee.finish(false)
				utils.LogError(h.Logger, err, "failed to serialize matched mock response", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				errCh <- err
				return
			} else if held != nil {
				err := h.writeHeld(ctx, writeConn, held)
				wireTee.finish(err == nil)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					var serErr *heldSerializeError
					if errors.As(err, &serErr) {
						_ = clientConn.Close()
						utils.LogError(h.Logger, serErr.err, "failed to serialize matched mock response", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
						errCh <- serErr.err
						return
					}
					// The application closed its connection while the
					// answer waited for its place: the rest is dropped.
					h.Logger.Info("the application closed the connection of a mock's answer while the answer waited for its recorded place; the rest of the answer is dropped",
						zap.String("mock", stub.Name), zap.Error(err))
					errCh <- nil
					return
				}
				reqBuf, err = nextRequest(ctx, h.Logger, client, rest)
				if err != nil {
					h.Logger.Debug("failed to read the request buffer from the client", zap.Error(err))
					errCh <- nil
					return
				}
				continue
			}

			// Stream the matched mock's response to wire bytes (hydrates a
			// spilled body, recomputes Content-Length, compresses per
			// Content-Encoding, zero-copy writev >= 64 KiB, BodySpill >= T).
			// When debug logging is enabled, log the answer length right before
			// the first wire write so callers reading the response see the log
			// deterministically.
			var beforeWrite func(int, int64)
			if debugOn(h.Logger) {
				beforeWrite = func(statusCode int, n int64) {
					if ce := h.Logger.Check(zap.DebugLevel, "Mock Response sending back to client"); ce != nil {
						ce.Write(zap.String("mock name", stub.Name), zap.Int("status", statusCode),
							zap.Int64("answer bytes", n))
					}
				}
			}
			nWritten, isWriteErr, err := h.writeMockResponseBefore(ctx, writeConn, stub, beforeWrite)
			wireTee.finish(err == nil)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if !isWriteErr {
					_ = clientConn.Close()
					utils.LogError(h.Logger, err, "failed to serialize or read spilled mock response", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				} else {
					utils.LogError(h.Logger, err, "failed to write the mock output to the user application", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
				}
				errCh <- err
				return
			}

			reqBuf, err = nextRequest(ctx, h.Logger, client, rest)
			if err != nil {
				h.Logger.Debug("failed to read the request buffer from the client", zap.Error(err))
				if ce := h.Logger.Check(zap.DebugLevel, "This was the last response from the server"); ce != nil {
					ce.Write(zap.Int64("answer bytes", nWritten))
				}
				errCh <- nil
				return
			}
		}
	}(errCh, reqBuf, opts)

	return pUtil.JoinParser(ctx, errCh)
}

// mockResponseClosesConn reports whether stub's recorded HTTP response directs
// the connection to close (Connection: close on HTTP/1.1, or HTTP/1.0 without
// Connection: keep-alive).
func mockResponseClosesConn(stub *models.Mock) bool {
	resp := httpRespOf(stub)
	if resp == nil {
		return false
	}
	var connVal string
	for k, v := range resp.Header {
		if strings.EqualFold(k, "connection") {
			connVal = v
			break
		}
	}
	if hasToken([]byte(connVal), "close") {
		return true
	}
	if resp.ProtoMajor == 1 && resp.ProtoMinor == 0 && !hasToken([]byte(connVal), "keep-alive") {
		return true
	}
	return false
}

// tryServeExpectContinueRefused checks, before writing "HTTP/1.1 100 Continue",
// whether mockDb holds a recorded Expect: 100-continue refusal (e.g. 413)
// matching the request headers and body framing (Content-Length or chunked).
// On a hit it serves the recorded final response immediately without writing
// 100 Continue and without reading the upload body, returning served=true and
// closed=true if the response or request closes the connection. On a miss it
// writes nothing, reports no miss, and returns served=false so decodeHTTP
// proceeds with 100 Continue and normal post-body matching.
func (h *HTTP) tryServeExpectContinueRefused(
	ctx context.Context,
	reqBuf []byte,
	clientConn net.Conn,
	dstCfg *models.ConditionalDstCfg,
	mockDb integrations.MockMemDb,
	opts models.OutgoingOptions,
) (stubName string, call integrations.CallRound, served bool, closed bool, err error) {
	if !h.hasExpectContinueRefusedHTTPMocks(mockDb) {
		return "", call, false, false, nil
	}
	request, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(reqBuf)))
	if err != nil {
		return "", call, false, false, nil
	}
	request.Header.Set("Host", request.Host)
	if len(request.TransferEncoding) > 0 {
		request.Header.Set("Transfer-Encoding", strings.Join(request.TransferEncoding, ", "))
	}
	if dstCfg != nil && utils.IsPassThrough(h.Logger, request, dstCfg.Port, opts) {
		return "", call, false, false, nil
	}

	input := &req{
		method:  request.Method,
		url:     request.URL,
		header:  request.Header,
		body:    nil,
		raw:     reqBuf,
		client:  clientConn,
		arrived: time.Now(),
		tls:     isHTTPExchangeTLS(dstCfg, clientConn, opts.TLS, request.URL),
	}
	reqCtx := ctx
	if provenswitch.ExactMatching() {
		reqCtx = withLiveDestination(ctx, liveDestination(ctx, input))
	}

	db := mockDb
	if provenswitch.ExactMatching() {
		call = integrations.MarkCallRound(mockDb)
		db, _ = integrations.HoldToRound(mockDb, call)
	}

	outsideForCall := h.isHTTPOutsideTestWithCache(db, mockDb)
	exactForCall := httpStoreExactMatching(db) && !outsideForCall
	reqCtx = withExactMatching(withOutsideTest(reqCtx, outsideForCall), exactForCall)
	noise := requestNoiseForMode(h.Logger, opts, exactForCall)
	headerNoise, bodyNoise, urlNoise := noise.Header, noise.Body, noise.URL
	input.headerValueOnly = noise.HeaderValueOnly
	if noise.HasAbsentHeaderBucket() {
		reqCtx = withAbsentHeaderBucket(reqCtx, noise.absentBucket())
	}

	detect, correlate := opts.NoiseDetection(), !opts.DisableMockCorrelation
	if exactForCall {
		correlate = true
	}
	refusedCtx := context.WithValue(reqCtx, expectContinueRefusedOnlyKey{}, true)
	var refusedHow servedAs
	ok, stub, _, merr := h.matchServing(refusedCtx, &refusedHow, input, db, mockDb, headerNoise, bodyNoise, urlNoise, false, detect, opts.NoiseStrict(), !opts.DisableStatefulMocks, correlate)
	if errors.Is(merr, errClientGone) {
		h.Logger.Debug("the client left while matching refused 100-continue mock", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
		return "", call, false, false, io.EOF
	}
	if merr != nil {
		utils.LogError(h.Logger, merr, "error while matching refused 100-continue http mocks", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
		return "", call, false, false, merr
	}
	if !ok || stub == nil {
		return "", call, false, false, nil
	}

	integrations.CallServed(ctx)
	if envrewrite.Active(reqCtx) {
		if hdrExcusals, fieldExcusals := h.collectWinningExcusals(refusedCtx, input, stub, headerNoise, bodyNoise, urlNoise, db, exactForCall || refusedHow.strictBg); len(hdrExcusals) > 0 || len(fieldExcusals) > 0 {
			reportFieldExcusals(reqCtx, input, stub, hdrExcusals, fieldExcusals, call)
		}
	}

	if fault := h.answerFault(ctx, stub); fault != nil {
		over, ferr := h.serveFault(ctx, mockDb, clientConn, stub, fault)
		if ferr != nil {
			if ctx.Err() != nil {
				return stub.Name, call, true, true, nil
			}
			utils.LogError(h.Logger, ferr, "failed to serve the matched mock's fault; the connection is closed with no answer", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
			return stub.Name, call, false, false, ferr
		}
		if over {
			return stub.Name, call, true, true, nil
		}
	}

	wireTee, writeConn := beginStartupWireTee(mockDb, clientConn, stub)
	_, werr := h.writeMockResponse(ctx, writeConn, stub)
	wireTee.finish(werr == nil)
	if werr != nil {
		if ctx.Err() != nil {
			return stub.Name, call, true, true, nil
		}
		utils.LogError(h.Logger, werr, "failed to write the refused 100-continue mock output to the user application", zap.Any("metadata", utils.GetReqMeta(ctx, request)))
		return stub.Name, call, false, false, werr
	}
	return stub.Name, call, true, request.Close || mockResponseClosesConn(stub), nil
}

// nextRequest returns the start of the client's next request: rest, what it
// sent after the request just answered, when it pipelined its next request
// with it, or else what it sends next, read on a small read
// (pUtil.ReadBytesWaiting). readRequestHead and HandleChunkedRequests read
// the rest of the request on by its framing.
//
// The empty lines in front of it (emptyLinesBefore) are dropped: an old
// client sends a CRLF after a POST body, and a client may send empty lines
// between requests (RFC 9112 §2.2 lets a server ignore them). rest, or a
// read, that holds nothing else is no request start, and the connection is
// read on, as nextRequestV2 takes such a chunk at record. Handed on as one,
// it held readRequestHead waiting for a request head, and a client that
// closed then was logged as an error.
func nextRequest(ctx context.Context, logger *zap.Logger, clientConn net.Conn, rest []byte) ([]byte, error) {
	for {
		if rest = rest[emptyLinesBefore(rest):]; len(rest) > 0 {
			return rest, nil
		}
		var err error
		if rest, err = pUtil.ReadBytesWaiting(ctx, logger, clientConn); err != nil {
			return rest, err
		}
	}
}

// heldErrConn is the client's side of a replayed connection as decodeHTTP
// reads it. A Read that gives bytes with an error gives the bytes alone. An
// error that ends the connection (anything but a timeout) is held, and
// every Read after it gives it again without reading the connection. A
// reader may give the client's last bytes in the same Read as the error:
// crypto/tls gives them with io.EOF when the client's close_notify follows
// them (up to TLS 1.2), and io.Reader lets any reader. nextRequest,
// readRequestHead and the Content-Length body read (contentLengthRequest)
// took the error as the connection's end and dropped the bytes, so the
// client's last request went unanswered; the chunked body read kept them. A
// timeout ends only that read: a body's read deadline, which its reader
// reads on past, so it is given at the next Read as the connection gives
// it.
type heldErrConn struct {
	net.Conn
	err error
}

func (c *heldErrConn) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.Conn.Read(p)
	if err != nil && !isTimeout(err) {
		c.err = err
	}
	if n > 0 {
		return n, nil
	}
	return 0, err
}

// isTimeout reports whether err ends a read at its deadline.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// withResponse returns m with its recorded response in Spec: m itself, or, when
// the agent's disk store kept the response apart from the mock (strict mock
// windows; see Mock.HasSpilledResponse), a copy of m with the response loaded.
// m is a pooled mock that other connections may be matching or copying, and
// HydrateResponse writes the mock it runs on, so it runs on the copy.
func withResponse(m *models.Mock) (*models.Mock, error) {
	if m == nil || !m.HasSpilledResponse() {
		return m, nil
	}
	loaded := m.ShallowCopy()
	if err := loaded.HydrateResponse(); err != nil {
		return nil, fmt.Errorf("http: load the recorded response of mock %q: %w", m.Name, err)
	}
	return loaded, nil
}

// buildMockResponseBytes serializes a recorded HTTP mock's response to raw
// wire bytes (status line + headers + recomputed Content-Length + body,
// compressing the body when Content-Encoding is set; encodeAnswer). It lives
// here (not in async.go) because it is the shared serializer for BOTH the
// ordinary matched-mock path and the async serving branch.
// A response still kept apart from its mock is loaded first (withResponse).
// A response with no body by rule (to a HEAD, a 1xx, 204 or 304) keeps the
// Content-Length it was recorded with: a HEAD's is the size of the body a GET
// gets, which the client takes for that size (an S3 client's Stat).
// An answer served again is written from the bytes built for it before
// (keptAnswers), unless it is served rewritten or read back per serve
// (keepsAnswer). The returned bytes are never to be written to.
func (h *HTTP) buildMockResponseBytes(stub *models.Mock) ([]byte, error) {
	return h.buildAnswer(stub, nil)
}

// buildAnswer is buildMockResponseBytes with rewrite applied to the answer's
// wire headers and body for this serve; nil serves the answer as recorded.
// A rewritten serve never reads or fills keptAnswers: the table's encoder
// (encodeRecordedAnswer) cannot rewrite, so a serve that changes what the
// recording answers builds its bytes for itself, and no serve is given
// another's rewritten answer.
func (h *HTTP) buildAnswer(stub *models.Mock, rewrite answerRewrite) ([]byte, error) {
	if rewrite == nil && keepsAnswer(stub) {
		return keptAnswers.serve(stub, h.encodeRecordedAnswer)
	}
	name := ""
	if stub != nil {
		name = stub.Name
	}
	stub, err := withResponse(stub)
	if err != nil {
		return nil, err
	}
	if stub == nil || stub.Spec.HTTPResp == nil {
		return nil, fmt.Errorf("http: mock %q has no response to serialize", name)
	}
	return h.encodeAnswer(stub, rewrite, nil)
}

// RequestNoise is what of a request may differ from its recording when it is
// matched (decodeHTTP), from the run's options: header noise (the configured
// header noise and, unless --disableAutoHeaderNoise, the headers known to
// change on every call: SigV4's date and signature, an SDK's invocation id,
// a rotating security token), request-body noise (test.globalNoise
// .requestBody) and URL-path noise (test.globalNoise.url). Every parser of
// HTTP calls reads it from here (NewRequestNoise), so none drifts from
// another: the SQS parser's variable pass (VariableMatch) compared every
// header by value, and no signed SDK call fit a recording.
type RequestNoise struct {
	Header map[string][]string
	// HeaderValueOnly holds lowercased header names whose values are ignored
	// when present on both recorded and live requests, while their presence is
	// still enforced (credential/signature/CSRF/idempotency headers from
	// models.FlakyValueOnlyHeaders when auto header noise is enabled and not
	// overridden by user header noise).
	HeaderValueOnly   map[string]bool
	Body              map[string][]string
	URL               []string
	AbsentNames       map[string]struct{}
	AbsentNamesByHost map[string]map[string]struct{}
}

type headerValueOnlyKey struct{}

func withHeaderValueOnly(ctx context.Context, m map[string]bool) context.Context {
	if len(m) == 0 {
		return ctx
	}
	return context.WithValue(ctx, headerValueOnlyKey{}, m)
}

func headerValueOnlyFrom(ctx context.Context) map[string]bool {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(headerValueOnlyKey{}).(map[string]bool)
	return m
}

func headerValueOnlyFor(ctx context.Context, r *req) map[string]bool {
	if r != nil && len(r.headerValueOnly) > 0 {
		return r.headerValueOnly
	}
	return headerValueOnlyFrom(ctx)
}

func (n RequestNoise) absentBucket() models.RequestHeaderAbsentNoise {
	return models.RequestHeaderAbsentNoise{
		AppWide: n.AbsentNames,
		ByHost:  n.AbsentNamesByHost,
	}
}

// HasAbsentHeaderBucket reports whether n carries any entries from the
// "requestheader" bucket (app-wide or host-scoped).
func (n RequestNoise) HasAbsentHeaderBucket() bool {
	return len(n.AbsentNames) > 0 || len(n.AbsentNamesByHost) > 0
}

// ExcusesAbsentHeader reports whether header name is allowed to be absent for
// destination host by the "requestheader" bucket.
func (n RequestNoise) ExcusesAbsentHeader(name, host string) bool {
	return n.absentBucket().Excuses(name, host)
}

type absentHeaderBucketKey struct{}

func withAbsentHeaderBucket(ctx context.Context, b models.RequestHeaderAbsentNoise) context.Context {
	if b.Empty() {
		return ctx
	}
	return context.WithValue(ctx, absentHeaderBucketKey{}, b)
}

func absentHeaderBucketFrom(ctx context.Context) models.RequestHeaderAbsentNoise {
	if ctx == nil {
		return models.RequestHeaderAbsentNoise{}
	}
	b, _ := ctx.Value(absentHeaderBucketKey{}).(models.RequestHeaderAbsentNoise)
	return b
}

// foldNoiseKeys returns a copy of src with its keys lowercased, merging keys
// that differ only in case deterministically in sorted raw-key order: an entry
// with no patterns (full ignore) wins over any pattern list, and two pattern
// lists are unioned without duplicates.
func foldNoiseKeys(src map[string][]string) map[string][]string {
	out := make(map[string][]string, len(src))
	keys := make([]string, 0, len(src))
	for k := range src {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		lk := strings.ToLower(k)
		v := src[k]
		existing, seen := out[lk]
		if !seen {
			if len(v) == 0 {
				out[lk] = []string{}
			} else {
				out[lk] = slices.Clone(v)
			}
			continue
		}
		if len(existing) == 0 || len(v) == 0 {
			out[lk] = []string{}
			continue
		}
		for _, p := range v {
			if !slices.Contains(existing, p) {
				existing = append(existing, p)
			}
		}
		out[lk] = existing
	}
	return out
}

// requestHeaderNoise is the header noise a call is matched with under opts,
// by lowercased name: keploy.yml's header noise, and flaky (the static list:
// flakyHeaderNoise) for each header keploy.yml does not name, unless
// --disableAutoHeaderNoise turns it off. A shallow copy, so injecting the
// static list does not mutate the shared opts.NoiseConfig map, which other
// outgoing requests may read at once. nil when neither names a header.
func requestHeaderNoise(opts models.OutgoingOptions, flaky map[string][]string) map[string][]string {
	// Extract header noise from noise configuration.
	// We make a copy so that injecting default flaky headers
	// below does not mutate the shared opts.NoiseConfig map, which
	// may be accessed concurrently by other outgoing requests.
	// Keys are lowercased during copy because HeadersContainKeys
	// compares against lowercased keys.
	var headerNoise map[string][]string
	if opts.NoiseConfig != nil {
		if hn, ok := opts.NoiseConfig["header"]; ok {
			headerNoise = foldNoiseKeys(hn)
		}
	}

	// Auto-inject known flaky headers (e.g. AWS SigV4) into the
	// per-request copy so they are ignored during mock matching.
	// This prevents mismatches caused by headers whose values or
	// presence change on every request due to timestamps, signatures,
	// or credential rotation (e.g. X-Amz-Security-Token from IRSA).
	// Disable with --disableAutoHeaderNoise for strict matching.
	if !opts.DisableAutoHeaderNoise {
		if headerNoise == nil {
			headerNoise = make(map[string][]string)
		}
		for hdr, noise := range flaky {
			if _, exists := headerNoise[hdr]; !exists {
				headerNoise[hdr] = noise
			}
		}
	}
	return headerNoise
}

// requestHeaderValueOnlyNoise returns the lowercased header names whose values
// are ignored when present on both sides (but whose absence is never
// auto-excused), excluding any header explicitly configured in headerNoise so
// user keploy.yml entries (full ignore or pattern guards) always take
// precedence.
func requestHeaderValueOnlyNoise(opts models.OutgoingOptions, headerNoise, flakyValueOnly map[string][]string) map[string]bool {
	if opts.DisableAutoHeaderNoise || len(flakyValueOnly) == 0 {
		return nil
	}
	var out map[string]bool
	for hdr := range flakyValueOnly {
		if headerNoise != nil {
			if _, exists := headerNoise[hdr]; exists {
				continue
			}
		}
		if out == nil {
			out = make(map[string]bool, len(flakyValueOnly))
		}
		out[hdr] = true
	}
	return out
}

// NewRequestNoise is the request noise of a call under opts.
func NewRequestNoise(logger *zap.Logger, opts models.OutgoingOptions) RequestNoise {
	return newRequestNoiseFor(logger, opts, provenswitch.ExactMatching())
}

func newRequestNoiseFor(logger *zap.Logger, opts models.OutgoingOptions, exact bool) RequestNoise {
	headerNoise := requestHeaderNoise(opts, flakyHeaderNoiseFor(exact))
	headerValueOnly := requestHeaderValueOnlyNoise(opts, headerNoise, flakyValueOnlyHeaderNoiseFor(exact))

	// User request-body noise from test.globalNoise.requestBody
	// (root-relative dotted paths). This is a DEDICATED bucket,
	// distinct from the "body" bucket that governs RESPONSE
	// assertions: request-matching noise and response-assertion noise
	// are separate axes. Reusing the response "body" bucket here would
	// let a field noised only because it is dynamic in the response
	// silently soften request matching too (e.g. excusing a wrong
	// user-id under --schema-noise-strict). Keeping them separate makes
	// strict matching a real guarantee — a path can only weaken request
	// matching if the user puts it under requestBody on purpose.
	//
	// Lowercased copy for the same reason as headerNoise: the matcher's
	// noise index matches lowercased paths. An entry keeps its patterns:
	// it excuses a field only when the recorded and the live value each
	// match one, and an entry with none excuses the field whatever it holds.
	// Keys that differ only in case are merged deterministically so map
	// iteration order never decides which entry wins.
	var bodyNoise map[string][]string
	if opts.NoiseConfig != nil {
		if bn, ok := opts.NoiseConfig["requestbody"]; ok {
			bodyNoise = foldNoiseKeys(bn)
		}
	}

	// User URL-path noise from test.globalNoise.url. The URL path is the
	// one request field matched by EXACT value with no noise hook, so a
	// non-deterministic path segment (id/uuid/timestamp/object key) made
	// the recorded mock unmatchable and produced a "no matching mock -> 502"
	// on replay. Each key here is a regex that wildcards the matching
	// segment in both the mock and request paths (see MatchURLPath). The
	// value slice is unused: the key is the pattern, so an entry is
	// presence-only.
	var urlNoise []string
	if opts.NoiseConfig != nil {
		if un, ok := opts.NoiseConfig["url"]; ok {
			urlNoise = make([]string, 0, len(un))
			for k := range un {
				urlNoise = append(urlNoise, k)
			}
			slices.Sort(urlNoise)
		}
	}
	// Outgoing-only absent request-header names from test.globalNoise.requestHeader.
	// Kept strictly separate from headerNoise so response comparison and strict
	// present-header value comparison never consult it.
	absentBucket := models.ParseRequestHeaderNoise(opts.NoiseConfig)
	return RequestNoise{
		Header:            headerNoise,
		HeaderValueOnly:   headerValueOnly,
		Body:              bodyNoise,
		URL:               urlNoise,
		AbsentNames:       absentBucket.AppWide,
		AbsentNamesByHost: absentBucket.ByHost,
	}
}

// requestNoiseMemo is the request noise requestNoiseFor built last, beside
// what it was built from: a copy of the options' noise configuration, their
// auto-header-noise setting and the proven switch's state (flakyHeaderNoise).
type requestNoiseMemo struct {
	cfg         map[string]map[string][]string
	disableAuto bool
	proven      bool
	policyGen   uint64
	noise       RequestNoise
}

var (
	lastRequestNoise         atomic.Pointer[requestNoiseMemo]
	lastRequestNoiseReleased atomic.Pointer[requestNoiseMemo]
)

// requestNoiseBuilds counts the request noise requestNoiseFor built.
var requestNoiseBuilds atomic.Int64

// requestNoiseFor is NewRequestNoise(logger, opts), built once per options
// value: a call whose options carry the noise configuration, the
// auto-header-noise setting and the proven switch's state the last build was
// made from gets that build. The configuration is compared by content, not by
// the map's identity, so options changed in place get a build of their own.
// The noise is shared by every call it is handed to, so no reader writes it
// (the matchers only read it). Building it on every request was about 15% of
// a served call's CPU.
func requestNoiseFor(logger *zap.Logger, opts models.OutgoingOptions) RequestNoise {
	return requestNoiseForMode(logger, opts, provenswitch.ExactMatching())
}

func requestNoiseForMode(logger *zap.Logger, opts models.OutgoingOptions, exact bool) RequestNoise {
	slot := &lastRequestNoise
	if !exact {
		slot = &lastRequestNoiseReleased
	}
	policyGen := models.AbsentHeaderNamePolicyGeneration()
	if m := slot.Load(); m != nil && m.proven == exact && m.policyGen == policyGen &&
		m.disableAuto == opts.DisableAutoHeaderNoise && sameNoiseConfig(m.cfg, opts.NoiseConfig) {
		return m.noise
	}
	requestNoiseBuilds.Add(1)
	// Built from a copy of its own, so nothing the options' maps share with
	// the noise (a header's patterns) is written through the options later.
	noise := newRequestNoiseFor(logger, models.OutgoingOptions{
		NoiseConfig:            cloneNoiseConfig(opts.NoiseConfig),
		DisableAutoHeaderNoise: opts.DisableAutoHeaderNoise,
	}, exact)
	slot.Store(&requestNoiseMemo{cfg: cloneNoiseConfig(opts.NoiseConfig),
		disableAuto: opts.DisableAutoHeaderNoise, proven: exact, policyGen: policyGen, noise: noise})
	return noise
}

// cloneNoiseConfig copies a noise configuration whole, keeping which maps and
// slices are nil.
func cloneNoiseConfig(cfg map[string]map[string][]string) map[string]map[string][]string {
	if cfg == nil {
		return nil
	}
	out := make(map[string]map[string][]string, len(cfg))
	for bucket, entries := range cfg {
		if entries == nil {
			out[bucket] = nil
			continue
		}
		c := make(map[string][]string, len(entries))
		for k, v := range entries {
			if v != nil {
				v = append(make([]string, 0, len(v)), v...)
			}
			c[k] = v
		}
		out[bucket] = c
	}
	return out
}

// sameNoiseConfig reports whether a and b hold the same noise configuration,
// down to which maps and slices are nil (NewRequestNoise reads a bucket that is
// present and empty unlike one that is absent).
func sameNoiseConfig(a, b map[string]map[string][]string) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for bucket, ae := range a {
		be, ok := b[bucket]
		if !ok || (ae == nil) != (be == nil) || len(ae) != len(be) {
			return false
		}
		for k, av := range ae {
			bv, ok := be[k]
			if !ok || (av == nil) != (bv == nil) || len(av) != len(bv) {
				return false
			}
			for i := range av {
				if av[i] != bv[i] {
					return false
				}
			}
		}
	}
	return true
}

// headerNames are h's header names, sorted, without their values: a live
// request's (http.Header) or a recording's.
func headerNames[V any](h map[string]V) []string {
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// mockNameOf is m's name, or "" for no mock.
func mockNameOf(m *models.Mock) string {
	if m == nil {
		return ""
	}
	return m.Name
}

// passOneCallThrough sends one HTTP call, raw as the client sent it, to its
// server (dstCfg: its address, and its TLS config when the call came over TLS),
// and streams the server's answer to the client. The server's connection is
// closed after the answer. ended is whether the answer ended the client's
// connection too: the server closes after it (Connection: close, or a body
// that runs to the close), or upgraded it (101) and the upgraded connection is
// over, both closed here. Otherwise the client's stays open for its
// next call.
//
// Its error, which its caller logs, names the server's host name (the
// client's SNI, a CONNECT target) by its labels' shape beside its tag in
// ctx's session (models.HostsInError): a dial's error and this function's own
// name it whole.
func passOneCallThrough(ctx context.Context, logger *zap.Logger, clientConn net.Conn, dstCfg *models.ConditionalDstCfg, raw []byte, method string) (ended bool, err error) {
	if dstCfg.Addr == "" {
		return false, errors.New("the call has no destination address to pass it through to")
	}
	defer func() { err = models.HostsInError(ctx, err, dstCfg.Addr, tlsServerName(dstCfg)) }()
	target := pUtil.DialTarget{Addr: dstCfg.Addr, Fabricated: dstCfg.AddrFabricated}
	var conn net.Conn
	if dstCfg.TLSCfg != nil {
		conn, err = pUtil.DialDestinationTLS(ctx, logger, "tcp", target, dstCfg.TLSCfg)
	} else {
		conn, err = pUtil.DialDestination(ctx, logger, "tcp", target)
	}
	if err != nil {
		return false, fmt.Errorf("dial %s: %w", dstCfg.Addr, err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write(raw); err != nil {
		return false, fmt.Errorf("write the call to %s: %w", dstCfg.Addr, err)
	}
	br := bufio.NewReader(conn)
	for {
		resp, err := http.ReadResponse(br, &http.Request{Method: method})
		if err != nil {
			return false, fmt.Errorf("read the answer of %s: %w", dstCfg.Addr, utils.WithholdInput(err))
		}
		switch {
		case resp.StatusCode == http.StatusSwitchingProtocols:
			// An upgrade (a WebSocket): the connection is the server's from
			// here on, both ways, until either side ends it. Then both are
			// closed, as a reverse proxy does, so neither copy outlives the
			// call: a server that neither reads nor writes once the client
			// has gone would otherwise hold it open.
			if err := resp.Write(clientConn); err != nil {
				return false, fmt.Errorf("write the answer of %s to the client: %w", dstCfg.Addr, err)
			}
			copied := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(conn, clientConn); copied <- struct{}{} }()
			go func() { _, _ = io.Copy(clientConn, br); copied <- struct{}{} }()
			<-copied
			_ = conn.Close()
			_ = clientConn.Close()
			<-copied
			return true, nil
		case resp.StatusCode >= 100 && resp.StatusCode < 200:
			// An interim answer (100 Continue): the decode loop has
			// answered the client's Expect itself, so it is not relayed.
			continue
		}
		werr := resp.Write(clientConn)
		_ = resp.Body.Close()
		if werr != nil {
			return false, fmt.Errorf("write the answer of %s to the client: %w", dstCfg.Addr, werr)
		}
		// resp.Close: the server said Connection: close, or its body ran to
		// the close, which resp.Write tells the client as Connection: close.
		return resp.Close, nil
	}
}

// httpPeerWatcher is a connection-scoped lazy peer-disconnect watcher. Fast
// requests (<25ms, including half-closed 1-mock fault serves and hot-path
// allocation budgets) incur zero per-request allocations; slow or blocked
// matches arm pUtil.WatchPeerEnd and cancel reqCtx promptly with errClientGone
// if the client closes its TCP connection.
type httpPeerWatcher struct {
	conn     net.Conn
	parent   context.Context
	timer    *time.Timer
	done     chan struct{}
	stopReq  chan struct{}
	idleAck  chan struct{}
	quit     chan struct{}
	exited   chan struct{}
	inFlight atomic.Bool
	peerGone atomic.Bool

	mu        sync.Mutex
	reqParent context.Context
	err       error
	closed    bool
}

func connHasSyscallSocket(conn net.Conn) bool {
	for conn != nil {
		if _, ok := conn.(syscall.Conn); ok {
			return true
		}
		if u, ok := conn.(interface{ NetConn() net.Conn }); ok {
			next := u.NetConn()
			if next == conn {
				return false
			}
			conn = next
			continue
		}
		return false
	}
	return false
}

func newHTTPPeerWatcher(parent context.Context, conn net.Conn) *httpPeerWatcher {
	if !connHasSyscallSocket(conn) {
		return nil
	}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	pw := &httpPeerWatcher{
		conn:      conn,
		parent:    parent,
		reqParent: parent,
		timer:     timer,
		done:      make(chan struct{}),
		stopReq:   make(chan struct{}),
		idleAck:   make(chan struct{}),
		quit:      make(chan struct{}),
		exited:    make(chan struct{}),
	}
	go pw.loop()
	return pw
}

func (pw *httpPeerWatcher) cancel(err error, gone bool) {
	if gone {
		pw.peerGone.Store(true)
	}
	pw.mu.Lock()
	if !pw.closed {
		pw.closed = true
		if err == nil {
			err = context.Canceled
		}
		pw.err = err
		close(pw.done)
	}
	pw.mu.Unlock()
}

func (pw *httpPeerWatcher) loop() {
	defer close(pw.exited)
	for {
		select {
		case <-pw.quit:
			return
		case <-pw.parent.Done():
			pw.cancel(pw.parent.Err(), false)
			return
		case <-pw.timer.C:
			if !pw.inFlight.Load() {
				select {
				case pw.idleAck <- struct{}{}:
				case <-pw.quit:
					return
				case <-pw.parent.Done():
					pw.cancel(pw.parent.Err(), false)
					return
				}
				continue
			}
			stopFn, _ := pUtil.WatchPeerEnd(pw.conn, func(_ bool) {
				pw.cancel(errClientGone, true)
			})
			select {
			case <-pw.stopReq:
				if stopFn != nil {
					_ = stopFn()
				}
				select {
				case pw.idleAck <- struct{}{}:
				case <-pw.quit:
					return
				}
			case <-pw.quit:
				if stopFn != nil {
					_ = stopFn()
				}
				return
			case <-pw.parent.Done():
				if stopFn != nil {
					_ = stopFn()
				}
				pw.cancel(pw.parent.Err(), false)
				return
			}
		}
	}
}

func (pw *httpPeerWatcher) begin(reqParent context.Context) context.Context {
	pw.mu.Lock()
	pw.reqParent = reqParent
	pw.mu.Unlock()
	pw.inFlight.Store(true)
	pw.timer.Reset(25 * time.Millisecond)
	return pw
}

func (pw *httpPeerWatcher) end() {
	pw.inFlight.Store(false)
	if !pw.timer.Stop() {
		select {
		case pw.stopReq <- struct{}{}:
			select {
			case <-pw.idleAck:
			case <-pw.exited:
			}
		case <-pw.idleAck:
		case <-pw.exited:
		}
	}
}

func (pw *httpPeerWatcher) close() {
	if pw == nil {
		return
	}
	pw.inFlight.Store(false)
	pw.timer.Stop()
	close(pw.quit)
	<-pw.exited
}

func (pw *httpPeerWatcher) Deadline() (time.Time, bool) {
	pw.mu.Lock()
	p := pw.reqParent
	pw.mu.Unlock()
	return p.Deadline()
}

func (pw *httpPeerWatcher) Done() <-chan struct{} {
	return pw.done
}

func (pw *httpPeerWatcher) Err() error {
	pw.mu.Lock()
	err := pw.err
	p := pw.reqParent
	pw.mu.Unlock()
	if err != nil {
		return err
	}
	return p.Err()
}

func (pw *httpPeerWatcher) Value(key any) any {
	pw.mu.Lock()
	p := pw.reqParent
	pw.mu.Unlock()
	return p.Value(key)
}
