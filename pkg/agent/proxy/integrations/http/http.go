package http

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/proxy/fakeconn"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/async"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/mocknoise"
	"go.keploy.io/server/v3/pkg/agent/proxy/supervisor"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/agent/proxy/util"
	"go.keploy.io/server/v3/pkg/bodydigest"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// httpMethodPrefixes are pre-computed to avoid per-call []byte allocations.
var (
	httpResponsePrefix = []byte("HTTP/")
	httpMethodGET      = []byte("GET ")
	httpMethodPOST     = []byte("POST ")
	httpMethodPUT      = []byte("PUT ")
	httpMethodPATCH    = []byte("PATCH ")
	httpMethodDELETE   = []byte("DELETE ")
	httpMethodOPTIONS  = []byte("OPTIONS ")
	httpMethodHEAD     = []byte("HEAD ")
	httpMethodCONNECT  = []byte("CONNECT ")
	httpVersionMarker  = []byte(" HTTP/")
)

// maxRequestLineScan caps how far into the first line we scan for " HTTP/".
const maxRequestLineScan = 8192

func init() {
	integrations.Register(integrations.HTTP, &integrations.Parsers{
		Initializer: New, Priority: 100,
	})
}

var _ integrations.GapResyncCapable = (*HTTP)(nil)

// CanResyncAfterGap reports that the HTTP/1 V2 recorder can recover across a
// response-direction capture hole on a keep-alive connection using ConnSeq
// ordering plus an HTTP/1 status-line check, failing closed when ConnSeq is
// unordered or ambiguous.
func (h *HTTP) CanResyncAfterGap() bool { return true }

type HTTP struct {
	Logger *zap.Logger
	//opts  globalOptions //other global options set by the proxy
	asyncEngine *async.Engine
	// ptRecorder de-duplicates recordOne telemetry-passthrough captures to one
	// representative exchange per endpoint (see passthrough_egress.go).
	ptRecorder *ptRecorder
	// ptLoadWarned holds the names of the recorded pass-through mocks whose
	// response could not be loaded, each warned about once for the agent's
	// life. Mock names repeat across test sets (mock-0, mock-1, ...), so a
	// later set's mock of a name already warned about is not warned again.
	ptLoadWarned sync.Map
	// placeWarned holds the recordings (placeWarning) whose unreadable
	// variable place the learn step warned of.
	placeWarned sync.Map
	// oneLoginFallback holds per-store oneLoginCITracker instances only for
	// MockMemDb implementations that do not support integrations.Keep.
	oneLoginFallback sync.Map
	// learnIx is the learn step's unified index of the last staging generation,
	// shared part of an open test's reads, and open test's owned recordings
	// (shared by both replay's learnedMatchOf and record's learnMatchIn).
	learnIx learnIndexes
	// strictIx is the strict pass's index of the last staging generation, or
	// shared part of an open test's reads, a strict call read (strictIndex).
	strictIx strictIndexes
	// dynPoolIx caches per-(method, path) buckets and forward-only cursors for
	// dynamic, binary, and masked-path strict matching on the current pool.
	dynPoolIx dynamicPoolIndexCache
	// uniformKeyed caches uniform plain session buckets per (store, key,
	// sessionRev) for keyedStrictReadAdmit so large homogeneous startup pools
	// avoid O(N) range/fit/rank walks per call.
	uniformKeyed uniformKeyedSessionCache
	// shrinkingStrict caches per-route buckets and monotonic cursors for
	// non-exact-view DeleteFilteredMock pools keyed by
	// (store, outsideRev, stagingEpoch, recordedSetGen, sessionRev, urlNoise),
	// avoiding O(N) full-tree reads per write call.
	shrinkingStrict shrinkingStrictCache
	// outsidePoolIx caches the outside-of-test HTTP pool keyed by
	// integrations.OutsidePoolRevision(models.HTTP), ordered by recordedBefore,
	// so start-up and gap calls do not scan the whole pool on every call.
	outsidePoolIx outsidePoolCache
	// giantExact caches lazy-loaded off-heap giant-cohort chunks and monotonic
	// non-colliding exact-pick cursors outside of a test so 200 concurrent
	// callers decode at most one copy per recording instead of one per caller.
	giantExact giantExactCache
	// keyedExactInFlight tracks mock names currently being claimed by
	// tryFastKeyedExactEarlyStop so concurrent callers on large legacy
	// (!ExactServing) buckets pick distinct recordings without colliding on
	// h.claim or scanning all N recordings in SchemaMatch.
	keyedExactMu       sync.Mutex
	keyedExactInFlight map[string]struct{}
	// uniformExactOutside caches singleflight-built uniform legacy session
	// buckets (including ConsumeCursorSaturate from DeriveLifetime rule #5)
	// keyed by (store, requestKey, SessionStructuralRevisionByKind) so 200
	// concurrent outsideold callers pick in O(1) with zero per-call copies.
	uniformExactOutside uniformExactOutsideCache
	// ownBodies is each recording's request body as sameCallBodies read it.
	ownBodies ownBodies
	// personCache caches RequestPersonIdentity per recorded mock so repeated
	// outside-write and strict-ranking scans avoid re-parsing candidate bodies.
	personCache mockPersonCache
	// outsideFallbackOnce emits at most one Info notice when mockDb does not
	// implement integrations.HeaderPreferencePairStore (when it does, the per-set
	// flag lives on models.HeaderPreferencePairs and resets on ResetForReplaySession).
	outsideFallbackOnce atomic.Bool
	// routeFieldIx caches hashed per-route scalar and prose word indexes used
	// by --mock-noise-detection learning so large routes (5,000+ recordings) do
	// not rebuild O(N) on every request.
	routeFieldIx sameRouteFieldIndexCache
	// Fallback per-handler notice deduplicators when mockDb does not implement
	// integrations.HeaderPreferencePairStore.
	skippedBodyLearnOnce  atomic.Bool
	inboundTruncLearnOnce atomic.Bool
	giantCohortLearnOnce  atomic.Bool
	// verify is the exact view's verify mode of this handler's own reads
	// (verifying): nil follows the process's (integrations.ExactViewVerify),
	// what every handler the proxy makes does; a row gives a handler its
	// own, so handlers in different modes run at once.
	verify *atomic.Bool
	// answerFaultHook is the fault hook replay asks before it serves a
	// mock's answer (SetAnswerFault, answerFault); nil when none is set.
	answerFaultHook atomic.Pointer[AnswerFault]
	// held is, for each recording, the newest answer served from it that
	// replay holds (heldAnswers), so a recording served again ends the hold
	// past the FIN of the answer before.
	held heldAnswers
	// openAtStop caps open-at-stop mocks emitted per recording session across
	// concurrent V2 HTTP recorder goroutines.
	openAtStop openAtStopBudget
	// openAtStopBody is the fallback partial-body once-tracker used only when
	// serveFault runs without a mockDb (direct EnactFault callers); decodeHTTP
	// delegates to mockDb.ClaimOnce so claims reset with each replay pass.
	openAtStopBody openAtStopBodyOnce
	// startHerdMu guards startHerdMissMeta, a small bounded map (<=256 entries,
	// keyed only by SHA-256 of CallShape) remembering the leader's mismatch
	// phase and candidate count so coalesced followers report accurate user
	// diagnostics instead of false MatchPhaseNoMocks.
	startHerdMu       sync.Mutex
	startHerdMissMeta map[[32]byte]httpStartHerdMissMeta
	// disableStartHerd is a test-only switch (via start_herd_wiring_export_test.go)
	// used to compare the shared start-herd path against the full path on
	// identical seeded request sequences.
	disableStartHerd atomic.Bool
}

// verifying is whether h's reads run in the exact view's verify mode: each
// kept read (an index, a sieve's pass) is computed again the way it was
// before it was kept, and a difference panics.
func (h *HTTP) verifying() bool {
	if h.verify != nil {
		return h.verify.Load()
	}
	return integrations.ExactViewVerify.Load()
}

func New(logger *zap.Logger) integrations.Integrations {
	return &HTTP{
		Logger:     logger,
		ptRecorder: &ptRecorder{logger: logger},
	}
}

// MockNoise returns HTTP's field-level request-body mock-noise adapter, wiring
// the parser into the shared mocknoise engine (auto-replay learns
// req_body_noise). Satisfies integrations.Integrations.
func (h *HTTP) MockNoise() mocknoise.Adapter { return httpNoiseAdapter{} }

type FinalHTTP struct {
	Req              []byte
	Resp             []byte
	ReqTimestampMock time.Time
	ResTimestampMock time.Time
	// ReqClock is the clock ReqTimestampMock is on: the request's first
	// chunk's (fakeconn.Chunk.ReadClock), as the producer that took the
	// stamp named it; fakeconn.ClockUnset for a stamp it did not take, which
	// names none. Under the proven switch buildHTTPMock writes its id on the
	// mock (models.Origin.Clock).
	ReqClock fakeconn.Clock
	// RespReadInPart: Resp may be only the part of the response its client
	// read. An observe-only capture (a DaemonSet's, OutgoingOptions.SkipTLSMITM)
	// carries the bytes the client read and nothing else, so a client that
	// closes the connection before the end of the response (it wanted the
	// status line, or the headers, or the start of the body) leaves the
	// response cut short where it stopped. buildHTTPMock then records the
	// response as the client had it (responseAsRead). Set only when the
	// response's stream ended with its connection
	// (supervisor.Session.EndedWithConnection): a stream that ended at a
	// capture hole, or because the recording stopped, lost the rest of the
	// response rather than leaving it unread. What the capture cannot tell
	// apart is a server that closed the connection partway through its
	// response: the client read all there was, and it is recorded as that.
	RespReadInPart bool
	// RespWrites is where in Resp each write the relay made of the response
	// to the client ended, and when, in order (readResponseWrites): what the
	// answer's marks are worked out from (answerMarks). Nil where nothing
	// noted them.
	RespWrites []respWrite
	// Fault is how the call ended, when the upstream did not give its whole
	// answer (recordV2's noAnswerFault and partAnswerFault): with no answer,
	// the mock is built with no response and this fault. With part of one
	// (Fault.SendsHead), the mock carries the fault only when the response
	// is in fact unfinished: its body cut short of its framing, or a
	// close-delimited body the upstream reset or the client gave up on.
	Fault *models.Fault
	// TLS records that the client connection unwrapped to a *tls.Conn even when
	// OutgoingOptions.DstCfg was omitted.
	TLS bool
	// ReqBodyOmitted is true when the client sent Expect: 100-continue and the
	// server answered with a final response (e.g. 413) without sending
	// 100 Continue, so Req holds headers only and no request body was ever
	// transmitted on the wire.
	ReqBodyOmitted bool
	// RespBodySpill, when non-nil, holds the wire response body bytes past the
	// header block in Resp so multi-MiB responses stream to disk instead of
	// accumulating in RAM.
	RespBodySpill supervisor.BodySpill
	// RespSpillInTrailer is true when a spilled chunked response already
	// received its terminating 0-length chunk before the stream ended.
	RespSpillInTrailer bool
	// recordOne is the recordOne mark buildHTTPMock took for the mock it
	// built (ptRecorder.take), or nil: given back if the recording loses the
	// mock as it is handed over (emitV2).
	recordOne *ptMark
}

// MatchType determines if the outgoing network call is HTTP by checking for
// a well-formed HTTP request line (METHOD path HTTP/version) or a response
// status prefix (HTTP/version). For requests, it verifies " HTTP/" appears in
// the first line to prevent false positives from binary protocols that start
// with method-like ASCII bytes. Response detection only checks the prefix.
func (h *HTTP) MatchType(_ context.Context, buf []byte) bool {
	isResponse := bytes.HasPrefix(buf, httpResponsePrefix)
	isRequest := bytes.HasPrefix(buf, httpMethodGET) ||
		bytes.HasPrefix(buf, httpMethodPOST) ||
		bytes.HasPrefix(buf, httpMethodPUT) ||
		bytes.HasPrefix(buf, httpMethodPATCH) ||
		bytes.HasPrefix(buf, httpMethodDELETE) ||
		bytes.HasPrefix(buf, httpMethodOPTIONS) ||
		bytes.HasPrefix(buf, httpMethodHEAD) ||
		bytes.HasPrefix(buf, httpMethodCONNECT)

	if !isRequest && !isResponse {
		h.Logger.Debug("determined the protocol is not HTTP", zap.Bool("isHTTP", false))
		return false
	}

	// For requests, verify the first line contains " HTTP/" to confirm it's a
	// valid HTTP request line and not a binary protocol that coincidentally
	// starts with method-like ASCII bytes.
	if isRequest {
		// Cap the search range first to bound the scan cost on large non-HTTP payloads.
		scanBuf := buf
		maxScan := maxRequestLineScan + len(httpVersionMarker)
		if len(scanBuf) > maxScan {
			scanBuf = scanBuf[:maxScan]
		}
		end := bytes.IndexByte(scanBuf, '\n')
		if end == -1 {
			end = len(scanBuf)
		}
		if !bytes.Contains(scanBuf[:end], httpVersionMarker) {
			h.Logger.Debug("HTTP method prefix found but no HTTP version in request line", zap.Bool("isHTTP", false))
			return false
		}
	}

	h.Logger.Debug("determined whether the protocol is HTTP", zap.Bool("isHTTP", true))
	return true
}

// IsV2 declares that the HTTP parser is migrated to the supervisor + relay
// + FakeConn architecture (pkg/agent/proxy/proxy_v2.go). The dispatcher
// type-asserts the matchedParser against integrations.IntegrationsV2 and
// routes to recordViaSupervisor only when IsV2() returns true.
//
// Returning true is unconditional — the HTTP parser has no per-instance
// configuration that could force it back to the legacy path, and there is no
// longer an env knob that can: the KEPLOY_NEW_RELAY rollback switch is gone.
func (h *HTTP) IsV2() bool { return true }

// RecordOutgoing dispatches to the V2 path when the supervisor has
// attached a session via RecordSession.V2, and to the legacy path
// otherwise. In practice the dispatcher always attaches V2 for this parser
// now that the KEPLOY_NEW_RELAY rollback knob is gone; the legacy branch
// remains only for callers that construct a session without one.
func (h *HTTP) RecordOutgoing(ctx context.Context, session *integrations.RecordSession) error {
	if session != nil && session.V2 != nil {
		return h.recordV2(ctx, session.V2)
	}
	return h.recordLegacy(ctx, session)
}

// recordLegacy is the original RecordOutgoing body preserved unchanged.
// It consumes the legacy RecordSession fields (Ingress / Egress / Mocks)
// and forwards bytes between the real sockets itself. The V2 path in
// recordV2 relies on the supervisor's relay to do the forwarding and
// only observes teed chunks via FakeConn streams.
func (h *HTTP) recordLegacy(ctx context.Context, session *integrations.RecordSession) error {
	logger := session.Logger

	h.Logger.Debug("Recording the outgoing http call in record mode")

	reqBuf, err := util.ReadInitialBuf(ctx, logger, session.Ingress)
	if err != nil {
		utils.LogError(logger, err, "failed to read the initial http message")
		return err
	}
	err = h.encodeHTTP(ctx, reqBuf, session.Ingress, session.Egress, session.Mocks, session.Opts, session.OnMockRecorded)
	if err != nil {
		utils.LogError(logger, err, "failed to encode the http message into the yaml")
		return err
	}
	return nil
}

func (h *HTTP) MockOutgoing(ctx context.Context, src net.Conn, dstCfg *models.ConditionalDstCfg, mockDb integrations.MockMemDb, opts models.OutgoingOptions) error {
	// h.Logger = h.Logger.With(zap.Any("Client ConnectionID", ctx.Value(models.ClientConnectionIDKey).(string)), zap.Any("Destination ConnectionID", ctx.Value(models.DestConnectionIDKey).(string)), zap.Any("Client IP Address", src.RemoteAddr().String()))
	h.Logger.Debug("Mocking the outgoing http call in test mode")

	reqBuf, err := util.ReadInitialBuf(ctx, h.Logger, src)
	if err != nil {
		utils.LogError(h.Logger, err, "failed to read the initial http message")
		return err
	}

	err = h.decodeHTTP(ctx, reqBuf, src, dstCfg, mockDb, opts)
	if err != nil {
		if errors.Is(err, ErrMockNotMatched) {
			h.Logger.Debug("mock miss — 502 already sent to client", zap.Error(err))
			return err
		}
		if errors.Is(err, util.ErrHTTPHeaderTooLarge) {
			h.Logger.Debug("oversized HTTP request header — 431 already sent to client", zap.Error(err))
			return err
		}
		utils.LogError(h.Logger, err, "failed to decode the http message from the yaml")
		return err
	}
	return nil
}

// isHTTPExchangeTLS reports whether an HTTP/1.1 exchange ran over TLS. Shared
// by recording (buildHTTPMock, parseFinalHTTP) and replay (decodeHTTP,
// tryReadThrough) so origin-form recorded HTTPS/1.1 mocks and live HTTPS replay
// requests never drift on meta["tls"] = "true". Supports MITM (DstCfg.TLSCfg,
// *tls.Conn) and observe-only / proxyless capture (OutgoingOptions.TLS).
func isHTTPExchangeTLS(dstCfg *models.ConditionalDstCfg, clientConn net.Conn, explicitTLS bool, reqURL *url.URL) bool {
	if explicitTLS {
		return true
	}
	if dstCfg != nil && dstCfg.TLSCfg != nil {
		return true
	}
	if util.IsTLSConn(clientConn) {
		return true
	}
	return reqURL != nil && strings.EqualFold(reqURL.Scheme, "https")
}

// ParseFinalHTTP is used to parse the final http request and response and save it in a yaml file
func (h *HTTP) parseFinalHTTP(ctx context.Context, mock *FinalHTTP, destPort uint, mocks chan<- *models.Mock, opts models.OutgoingOptions, onMockRecorded integrations.PostRecordHook) error {
	var req *http.Request
	// converts the request message buffer to http request
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(mock.Req)))
	if err != nil {
		err = utils.WithholdInput(err)
		utils.LogError(h.Logger, err, "failed to parse the http request message")
		return err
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
	req.Header.Set("Host", req.Host)
	if mock.ReqBodyOmitted && len(req.TransferEncoding) > 0 {
		req.Header.Set("Transfer-Encoding", strings.Join(req.TransferEncoding, ", "))
	}

	var reqBody []byte
	var reqBodyUndecoded bool
	var bodyDecodeErr string
	if req.Body != nil && !mock.ReqBodyOmitted { // Read
		var err error
		reqBody, err = io.ReadAll(req.Body)
		if err != nil {
			// TODO right way to log errors
			utils.LogError(h.Logger, err, "failed to read the http request body", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
			return err
		}

		if enc := req.Header.Get("Content-Encoding"); enc != "" {
			var undecoded bool
			var reason string
			reqBody, undecoded, reason, err = pkg.DecodeHTTPBody(h.Logger, enc, reqBody, pkg.MaxDecompressedSize)
			if err != nil {
				utils.LogError(h.Logger, err, "failed to decode the http request body", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
				return err
			}
			if undecoded {
				reqBodyUndecoded = true
				bodyDecodeErr = reason
			}
		}
	}

	// converts the response message buffer to http response: the final one,
	// never an interim 1xx (parseFinalResponse, as the V2 recorder parses it)
	respParsed, _, err := parseFinalResponse(mock, req)
	if err != nil {
		// The parser's error quotes the status line it refused: on a
		// connection read mid-stream, a body's line.
		err = utils.WithholdInput(err)
		utils.LogError(h.Logger, err, "failed to parse the http response message", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
		return err
	}

	//Add the content length to the headers.
	var respBody []byte
	var respBodyUndecoded bool
	// wire is the body as the server sent it, encoded (respBody once decoded).
	var wire []byte
	//Checking if the body of the response is empty or does not exist.
	if respParsed.Body != nil { // Read
		respBody, err = io.ReadAll(respParsed.Body)
		if err != nil {
			utils.LogError(h.Logger, err, "failed to read the the http response body", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
			return err
		}
		wire = respBody

		if enc := respParsed.Header.Get("Content-Encoding"); enc != "" {
			var undecoded bool
			var reason string
			respBody, undecoded, reason, err = pkg.DecodeHTTPBody(h.Logger, enc, respBody, pkg.MaxDecompressedSize)
			if err != nil {
				utils.LogError(h.Logger, err, "failed to decode the http response body", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
				return err
			}
			if undecoded {
				respBodyUndecoded = true
				bodyDecodeErr = reason
			}
		}

		h.Logger.Debug("read the response body", zap.Int("bytes", len(respBody)))
		//Set the content length to the headers, except on a response with no
		//body by rule (to a HEAD, a 1xx, 204 or 304), which keeps its own, and
		//on a CONNECT's 2xx, whose head opens a tunnel and carries none (as
		//buildHTTPMock does).
		if !responseHasNoBody(req.Method, respParsed.StatusCode) && !tunnelFollows(req.Method, respParsed.StatusCode) {
			respParsed.Header.Set("Content-Length", strconv.Itoa(len(respBody)))
		}
		if mock.ReqBodyOmitted && respParsed.Close {
			if existing := respParsed.Header.Get("Connection"); existing == "" {
				respParsed.Header.Set("Connection", "close")
			} else if !hasToken([]byte(existing), "close") {
				respParsed.Header.Set("Connection", existing+", close")
			}
		}
	}

	// store the request and responses as mocks
	meta := map[string]string{
		"name":      "Http",
		"type":      models.HTTPClient,
		"operation": req.Method,
		"connID":    ctx.Value(models.ClientConnectionIDKey).(string),
	}
	if reqBodyUndecoded || respBodyUndecoded {
		meta[models.MetadataBodyUndecoded] = "true"
		if bodyDecodeErr != "" {
			meta[models.MetadataBodyDecodeError] = bodyDecodeErr
		}
	}
	if isHTTPExchangeTLS(opts.DstCfg, nil, opts.TLS || mock.TLS, req.URL) {
		meta["tls"] = "true"
	}
	if mock.ReqBodyOmitted {
		meta[models.MetadataExpectContinueRefused] = "true"
	}
	// Check if the request is a passThrough request
	if utils.IsPassThrough(h.Logger, req, destPort, opts) {
		h.Logger.Debug("The request is a passThrough request", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
		return nil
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
		ptHost := req.Host
		if ptHost == "" && req.URL != nil {
			ptHost = req.URL.Host
		}
		if rule, matched := passThroughRecordDecision(opts, ptHost, uint32(destPort), req.Method, req.URL, req.Header); matched {
			if rule.Mode == models.PassThroughSkip {
				h.Logger.Debug("egress passthrough: skip mode, not recording", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
				return nil
			}
			// recordOne: defer the dedup decision to emit time (below). Marking here
			// would burn the one allowed representative even if the mock is never
			// actually emitted, leaving the endpoint with zero mocks on replay.
			ptRecordOne = true
			ptKey = ptRecordKey(opts.PassThroughScope, req.Method, ptHost, uint32(destPort), req.URL.Path, rule.QueryKeys, req.URL.Query())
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
	if !respBodyUndecoded {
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
		respBodyText = string(respBody)
	}
	newMock := &models.Mock{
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
				Header:        pkg.ToYamlHTTPHeader(respParsed.Header),
				Body:          respBodyText,
				BodyRaw:       respBodyRaw,
				BodyUndecoded: respBodyUndecoded,

				// Replay serves this response: keep what it takes to serve a
				// repeated header (Set-Cookie) on its own lines.
				HeaderLineLengths: pkg.ToYamlHTTPHeaderLineLengths(respParsed.Header),
			},
			Created: time.Now().Unix(),

			ReqTimestampMock: mock.ReqTimestampMock,
			ResTimestampMock: mock.ResTimestampMock,
		},
		// HTTP is a request-response protocol — an ordinary exchange is per-test.
		// A recordOne telemetry-passthrough mock (meta type:config) is the
		// exception: it must be session-lifetime so it lives in the session pool
		// and is served body-agnostically for every matching call (never
		// window-filtered). Stamp the lifetime authoritatively here and mark
		// LifetimeDerived so DeriveLifetime is a no-op at ingest (its config-tag
		// branch is short-circuited by LifetimeDerived, so the in-process value
		// must already be correct — hence keying it off ptRecordOne and preflight,
		// not the tag). An allowed CORS preflight under the proven switch is
		// session-lifetime too (corsPreflightPhase).
		TestModeInfo: models.TestModeInfo{
			Lifetime:        ptLifetime,
			LifetimeDerived: true,
		},
	}

	// recordOne dedup, committed only now that a mock is actually being emitted:
	// keep the first 2xx per (scope,method,host,port,path,queryKeys), drop the rest.
	var recordOne *ptMark
	if ptRecordOne && h.ptRecorder != nil {
		if recordOne = h.ptRecorder.take(ptKey, respParsed.StatusCode); recordOne == nil {
			h.Logger.Debug("egress passthrough: recordOne, dropping duplicate telemetry mock", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
			return nil
		}
	}

	// Recorded, not passed through: under the proven switch the connection's
	// local destination is listed mocked (integrations.CallServed).
	integrations.CallServed(ctx)
	if onMockRecorded != nil {
		onMockRecorded(newMock)
	}

	// Tag the source worker PID (per-PID record attribution, Design A). Transient
	// hint consumed by the recorder to bucket this mock to the worker that made
	// the call; never persisted. 0 when unavailable ⇒ recorder falls back to the
	// scope time window.
	newMock.SourcePID = opts.SrcPid

	if mgr := syncMock.FromContextOrGlobal(ctx); mgr != nil {
		// Route HTTP mocks through the sync manager. The manager uses its
		// internal first-request state to decide whether to buffer or forward
		// mocks for correct time-window based association.
		// A representative the manager drops is not one (ptMark.giveBack).
		if mgr.AddMock(newMock).Dropped() {
			recordOne.giveBack()
		}
		return nil
	}

	// Fallback: syncMock manager unavailable, send to mocks channel directly.
	// Use select with ctx so we don't block forever during shutdown.
	select {
	case <-ctx.Done():
		select {
		case mocks <- newMock:
		default:
		}
	case mocks <- newMock:
	}
	return nil
}
