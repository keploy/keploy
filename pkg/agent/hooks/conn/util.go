package conn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/agent/memoryguard"
	syncMock "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// Deprecated: GlobalTestCounter is the legacy process-global test-ID
// counter. The per-session path now uses SyncMockManager.NextTestID()
// (resolved via syncMock.FromContextOrGlobal). Retained for the
// enterprise async capture path until it migrates to the per-runtime
// manager (E6). Do not use in new code.
var GlobalTestCounter int64

// resolveTestWindow stamps a synthetic "test-N" name, fires ResolveRange to bin
// buffered mocks into this window, and returns the name as a local string.
// Callers assign the return value directly to testCase.Name rather than reading
// testCase.Name back — this severs any CodeQL taint flow: testCase may carry
// HTTP/gRPC-sourced data so reads from its fields are flagged, but the return
// value here is always a synthetic "test-N" identifier derived only from the
// atomic counter and is safe to forward to ResolveRange's diagnostic logs.
func resolveTestWindow(reqTime, resTime time.Time, mapping bool) string {
	currentID := atomic.AddInt64(&GlobalTestCounter, 1)
	testName := fmt.Sprintf("test-%d", currentID)
	if mgr := syncMock.Get(); mgr != nil {
		mgr.ResolveRange(reqTime, resTime, testName, true, mapping)
	}
	return testName
}

// mapping (last bool before appPort) controls whether the synchronous
// branch tells SyncMockManager.ResolveRange to emit a TestMockMapping
// entry onto the agent's mappingChan. Mirrors !cfg.DisableMapping —
// before this parameter existed the OSS call site hardcoded false, so
// mappings.yaml production during record was silently a no-op (#3905).
type CaptureFunc func(ctx context.Context, logger *zap.Logger, t chan *models.TestCase, req *http.Request, resp *http.Response, reqTimeTest time.Time, resTimeTest time.Time, opts models.IncomingOptions, synchronous bool, mapping bool, appPort uint16)

var CaptureHook CaptureFunc = Capture

// GRPCCaptureHook is called in CaptureGRPC before a test case is built.
// isDuplicate reports whether the pair repeats an already-captured schema and
// should be dropped; schemaKey is the canonical static-dedup fingerprint of
// the pair, stamped onto the kept test case (TestCase.SchemaKey) so the
// control plane can additionally mark duplicates across pods of a recording.
// An empty schemaKey means "no fingerprint" and disables cross-pod judgement
// for this test case. Enterprise sets this when --static-dedup is enabled;
// nil means no dedup.
var GRPCCaptureHook func(req *models.GrpcReq, resp *models.GrpcResp) (isDuplicate bool, schemaKey string)

// GRPCCaptureHookWithContext is the context-aware twin of GRPCCaptureHook for
// multi-app agents (e.g. DaemonSet) where static deduplication is isolated per
// session on ctx. When non-nil it takes precedence over GRPCCaptureHook.
var GRPCCaptureHookWithContext func(ctx context.Context, req *models.GrpcReq, resp *models.GrpcResp) (isDuplicate bool, schemaKey string)

// MaxTestCaseSize is the maximum combined size of HTTP/gRPC request and
// response (5 MiB). An exchange over it is not recorded as a test case, and is
// counted for the recording's summary (NoteOverSizeLimit, TestCaseLimit).
const MaxTestCaseSize = 5 * 1024 * 1024 // 5 MB

// LargeBodyThreshold is the size threshold (1MB) above which response bodies
// are skipped during recording and only body size is stored.
const LargeBodyThreshold = 1 * 1024 * 1024 // 1 MB

// SkipUnderPressure reports whether the memory guard has paused recording, as
// a capture hook decides whether to record an exchange. When it has, it closes
// the exchange's bodies, so the proxied connection's readers do not leak, and
// counts the request as not recorded under pressure on the ingress connection
// ctx names (syncMock NoteNotRecordedUnderPressure, WithIngressConn), so the
// recording says what the pause cost. A capture hook asks it first and returns
// when it says true.
func SkipUnderPressure(ctx context.Context, req *http.Request, resp *http.Response) bool {
	if !memoryguard.IsRecordingPaused() {
		return false
	}
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	syncMock.FromContextOrGlobal(ctx).NoteNotRecordedUnderPressure(syncMock.IngressConn(ctx))
	return true
}

// SkipEndedRecording reports whether no recording takes the exchange a
// capture hook is about to record: the recording of ctx's manager has ended
// (its client ended its streams: syncMock EndRecording) and none has started
// since. When none does, it closes the exchange's bodies, so the proxied
// connection's readers do not leak, and counts the request as not captured
// (syncMock NoteNotCaptured), which the agent says once. A capture hook asks
// it first and returns when it says true: nothing of the exchange is read,
// deduplicated or handed on.
func SkipEndedRecording(ctx context.Context, req *http.Request, resp *http.Response) bool {
	mgr := syncMock.FromContextOrGlobal(ctx)
	if mgr.Recording() {
		return false
	}
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	mgr.NoteNotCaptured()
	return true
}

// SkipGRPCUnderPressure reports whether a pause of the memory guard costs a
// gRPC call, as CaptureGRPC decides whether to record it: the guard has
// paused recording now, or had as the forwarder read the call's request
// (pausedAtRequest, pkg.HTTP2Stream.RequestPaused). When it does, it counts
// the call as not recorded under pressure on the ingress connection ctx names
// (syncMock NoteNotRecordedUnderPressure, WithIngressConn), so the recording
// says what the pause cost.
//
// The gRPC ingress tees a connection's whole stream through a pause, so its
// calls come here whenever they complete: whether the pause was on as the
// request was read is what puts a call in it, as an HTTP ingress reads the
// pause as a request comes. The request's time cannot: a pause's span ends at
// the instant the pause does, and on a clock as coarse as Windows' the next
// call's request is stamped in that same tick, so the first call after every
// pause was judged to be in it. A call whose request came before a pause that
// has ended by its response is captured, and the recording suppresses it for
// the overlap (WasPressureActiveInWindow), as it does an HTTP exchange's.
func SkipGRPCUnderPressure(ctx context.Context, pausedAtRequest bool) bool {
	paused := pausedAtRequest || memoryguard.IsRecordingPaused()
	if paused {
		syncMock.FromContextOrGlobal(ctx).NoteNotRecordedUnderPressure(syncMock.IngressConn(ctx))
	}
	return paused
}

// HandOn hands testCase, which a capture built, to t, the recording's queue,
// and reports whether it did. A capture runs on its ingress's context (ctx),
// which ends as that ingress stops: its forwarder for the app's port, or the
// agent, is stopping. A test case that ctx's end beats to the queue never
// reaches the recording, though the app served its request: it is counted on
// the manager ctx carries (syncMock NoteNotHandedOn), so the recording says
// how many it lost so. A CaptureFunc that builds its own test cases hands them
// on with it.
func HandOn(ctx context.Context, t chan<- *models.TestCase, testCase *models.TestCase) bool {
	// A capture that began as its recording ended (SkipEndedRecording)
	// hands on nothing: no stream of a recording reads t past its end.
	if mgr := syncMock.FromContextOrGlobal(ctx); !mgr.Recording() {
		mgr.NoteNotCaptured()
		return false
	}
	select {
	case t <- testCase:
		return true
	case <-ctx.Done():
		syncMock.FromContextOrGlobal(ctx).NoteNotHandedOn()
		return false
	}
}

func Capture(ctx context.Context, logger *zap.Logger, t chan *models.TestCase, req *http.Request, resp *http.Response, reqTimeTest time.Time, resTimeTest time.Time, opts models.IncomingOptions, synchronous bool, mapping bool, appPort uint16) {
	if SkipEndedRecording(ctx, req, resp) {
		return
	}
	if memoryguard.IsRecordingPaused() {
		if IsIngressFiltered(logger, req, opts) {
			if req != nil && req.Body != nil {
				_ = req.Body.Close()
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			logger.Debug("The request is a filtered request")
			return
		}
		if SkipUnderPressure(ctx, req, resp) {
			return
		}
	}

	// Registered before any early return below (e.g. a decompression
	// failure on the request body) so resp.Body never leaks.
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			utils.LogError(logger, err, "failed to close the http response body")
		}
	}()

	if ShouldSkipStaticAsset(logger, req, resp, opts) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		logger.Debug("skipping static asset test case (--ignore-static-assets)")
		return
	}

	// What the decodes below hold reserved with the caller's
	// DecodeReserveFunc, their output buffers: given back once the test case
	// is built from them, before it is handed on, or as the capture returns
	// without one.
	decodes := &decodeRoom{fn: DecodeReserve(ctx)}
	defer decodes.giveBack()

	var reqBody []byte
	var reqBodyUndecoded bool
	// reqWire is the request body as it came, when a Content-Encoding was
	// decoded from it: what a binary body is kept as (below).
	var reqWire []byte
	if req.Body != nil { // Read
		var err error
		reqBody, err = io.ReadAll(req.Body)
		if err != nil {
			// Its size, never its bytes: a request body holds what the
			// application was sent (a login's password, a token).
			logger.Debug("failed to read the http request body", zap.Any("metadata", utils.GetReqMeta(ctx, req)), zap.Int64("of size", int64(len(reqBody))), zap.Error(err))
		}

		if enc := req.Header.Get("Content-Encoding"); enc != "" {
			var undecoded bool
			reqWire = reqBody
			reqBody, undecoded, _, err = pkg.DecodeHTTPBodyReserving(logger, enc, reqBody, MaxTestCaseSize, decodes.reserve())
			if err != nil {
				if errors.Is(err, pkg.ErrDecodeRefused) {
					// The caller's DecodeReserveFunc refused room for the
					// decoded body: it counts what it leaves out.
					return
				}
				if errors.Is(err, pkg.ErrDecompressedTooLarge) {
					// Oversized, not corrupt: same condition as the post-
					// decompression MaxTestCaseSize check further down, hit
					// earlier — log it the same way, not as a decode failure,
					// and count it the same way.
					logger.Error("HTTP test case data exceeds 5MB limit, skipping capture",
						zap.Any("metadata", utils.GetReqMeta(ctx, req)))
					NoteOverSizeLimit(ctx, logger, req, opts, TestCaseLimit)
					return
				}
				utils.LogError(logger, err, "failed to decode the http request body", zap.Any("metadata", utils.GetReqMeta(ctx, req)))
				return
			}
			reqBodyUndecoded = undecoded
		}
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		utils.LogError(logger, err, "failed to read the http response body")
		return
	}

	if IsIngressFiltered(logger, req, opts) {
		logger.Debug("The request is a filtered request")
		return
	}
	// The request body decoded, before it is taken apart below: what
	// BodiesDecoded is told the test case holds of it, at most.
	reqDecoded := len(reqBody)
	var formData []models.FormData
	sent := false // the test case was handed on t
	if !reqBodyUndecoded {
		if contentType := req.Header.Get("Content-Type"); strings.HasPrefix(contentType, "multipart/form-data") {
			parts := strings.Split(contentType, ";")
			if len(parts) > 1 {
				req.Header.Set("Content-Type", strings.TrimSpace(parts[0]))
			}
			formData = ExtractFormData(logger, reqBody, contentType)
			reqBody = []byte{}
			// The files the parts were written to are the test case's: the
			// stream it is sent on deletes them (routes/record.go). One left out
			// below is sent nowhere, and nothing else knows of its files.
			defer func() {
				if !sent {
					RemoveFormFiles(logger, formData)
				}
			}()
		}
	}

	var respBodyUndecoded bool
	if enc := resp.Header.Get("Content-Encoding"); enc != "" {
		var undecoded bool
		respBody, undecoded, _, err = pkg.DecodeHTTPBodyReserving(logger, enc, respBody, MaxTestCaseSize, decodes.reserve())
		if err != nil {
			if errors.Is(err, pkg.ErrDecodeRefused) {
				return // the caller that refused counts it, as above
			}
			if errors.Is(err, pkg.ErrDecompressedTooLarge) {
				logger.Error("HTTP test case data exceeds 5MB limit, skipping capture",
					zap.Any("metadata", utils.GetReqMeta(ctx, req)))
				// The filters were read above, before a multipart body's
				// Content-Type was cut to its media type: not again.
				noteOverSizeLimit(ctx, logger, req, TestCaseLimit)
				return
			}
			utils.LogError(logger, err, "failed to decompress the response body")
			return
		}
		respBodyUndecoded = undecoded
	}

	// Check if combined request and response size exceeds 5MB limit (after decompression)
	totalSize := len(reqBody) + len(respBody)
	if totalSize > MaxTestCaseSize {
		logger.Error("HTTP test case data exceeds 5MB limit, skipping capture",
			zap.Int("totalSize", totalSize),
			zap.Int("reqBodySize", len(reqBody)),
			zap.Int("respBodySize", len(respBody)),
			zap.Any("metadata", utils.GetReqMeta(ctx, req)))
		// Counted for the recording's summary, and told on its console:
		// the app served it, and the recording lacks it. The filters were
		// read above, before a multipart body's Content-Type was cut to its
		// media type: not again.
		noteOverSizeLimit(ctx, logger, req, TestCaseLimit)
		return
	}

	// If response body exceeds 1MB, mark it as skipped and store only the size
	var respBodySkipped bool
	var respBodySize int64
	if len(respBody) > LargeBodyThreshold {
		respBodySkipped = true
		respBodySize = int64(len(respBody))
		logger.Debug("response body exceeds 1MB during recording, storing only body size",
			zap.Int64("body_size_bytes", respBodySize),
			zap.Any("metadata", utils.GetReqMeta(ctx, req)))
		respBody = []byte{} // clear the body — only size is stored
	}

	// The caller that carried a BodiesDecodedFunc weighs the test case by
	// its bodies decoded here, and may leave it out; it counts what it
	// leaves out.
	if !BodiesDecoded(ctx, reqDecoded, len(respBody)) {
		return
	}

	hasBinaryFile := false
	for _, fd := range formData {
		if len(fd.Paths) > 0 {
			hasBinaryFile = true
			logger.Debug("Detected binary file in request form data", zap.String("key", fd.Key), zap.Int("files", len(fd.Paths)))
			break
		}
	}

	// A binary request body is kept as its exact bytes, as one whose
	// Content-Encoding could not be decoded is (pkg.KeepBodyAsBytes): held as
	// text, a gzip upload was replayed as a different, broken body. Kept the
	// same way, too: as it came, still encoded when a Content-Encoding was
	// decoded from it. BodyUndecoded means wire bytes, and the replay sends
	// them as they are, under that header. A multipart body was emptied into
	// its form above, so it is never taken for one. The response is left as
	// it was: see pkg.KeepBodyAsBytes.
	if !reqBodyUndecoded && pkg.KeepBodyAsBytes(req.Header.Get("Content-Type"), reqBody) {
		reqBodyUndecoded = true
		if reqWire != nil {
			reqBody = reqWire
		}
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
		if !respBodySkipped {
			respBodyRaw = models.BinaryBytes(respBody)
		}
	} else {
		respBodyText = string(respBody)
	}

	// Reconcile wall-clock steps backwards against Go's monotonic clock before
	// constructing the test case or checking IsInvertedWindow: a complete
	// exchange proven non-inverted by monotonic order must never be dropped for
	// a wall-clock slew/step between two time.Now() reads.
	resTimeTest = models.ReconcileMonotonicEnd(reqTimeTest, resTimeTest)

	testCase := &models.TestCase{
		Version:       models.GetVersion(),
		Name:          pkg.ToYamlHTTPHeader(req.Header)["Keploy-Test-Name"],
		Kind:          models.HTTP,
		Created:       time.Now().Unix(),
		SourcePod:     SourcePodFromContext(ctx),
		HasBinaryFile: hasBinaryFile,
		HTTPReq: models.HTTPReq{
			Method:        models.Method(req.Method),
			ProtoMajor:    req.ProtoMajor,
			ProtoMinor:    req.ProtoMinor,
			URL:           fmt.Sprintf("http://%s%s", req.Host, req.URL.RequestURI()),
			Form:          formData,
			Header:        pkg.ToYamlHTTPHeader(req.Header),
			Body:          reqBodyText,
			BodyRaw:       reqBodyRaw,
			BodyUndecoded: reqBodyUndecoded,
			URLParams:     pkg.URLParams(req),
			Timestamp:     reqTimeTest,

			// Replay sends this request again: keep what it takes to
			// send a repeated header on its own lines.
			HeaderLineLengths: pkg.ToYamlHTTPHeaderLineLengths(req.Header),

			// Mark exact "application/x-www-form-urlencoded" recordings whose
			// body is kept raw on the wire so PairCase can distinguish them
			// from legacy pre-decoded recordings.
			RawFormBody: !reqBodyUndecoded && req.Header.Get("Content-Type") == "application/x-www-form-urlencoded",
		},
		HTTPResp: models.HTTPResp{
			StatusCode:    resp.StatusCode,
			Header:        pkg.ToYamlHTTPHeader(resp.Header),
			Body:          respBodyText,
			BodyRaw:       respBodyRaw,
			BodyUndecoded: respBodyUndecoded,
			BodySkipped:   respBodySkipped,
			BodySize:      respBodySize,
			Timestamp:     resTimeTest,
			StatusMessage: http.StatusText(resp.StatusCode),
		},
		Noise:      map[string][]string{},
		AppPort:    appPort,
		ClientAddr: ClientAddrFromContext(ctx),
		// Mocks: mocks,
	}
	// The clock its window start is on (proven switch).
	StampOrigin(ctx, testCase)
	// The test case holds its own copies of the bodies: the decoded buffers
	// are the capture's no longer, and their room goes back before the test
	// case waits to be handed on.
	decodes.giveBack()

	// Fail closed when the captured response timestamp precedes the request
	// timestamp: keeping a test case without guaranteed mocks breaks replay.
	if models.IsInvertedWindow(reqTimeTest, resTimeTest) {
		mgr := syncMock.FromContextOrGlobal(ctx)
		syncMock.WindowFromContext(ctx).Close()
		// Name the dropped request by its method and normalized path shape
		// (never the client-supplied Keploy-Test-Name header) to avoid
		// logging raw HTTP-sourced input (see the CodeQL note below).
		invName := req.Method + " " + utils.URLPathShape(req.URL)
		clock := WindowClockFromContext(ctx)
		mgr.NoteInvertedTestCaseWithMeta(invName, reqTimeTest, resTimeTest, syncMock.InvertedMeta{
			Protocol: "http",
			Ingress:  "hooks.Capture",
			Clock:    clock,
		})
		// Still sweep stale mocks and flush reusable session/connection mocks
		// over an empty window so inverted bursts cannot grow m.buffer without
		// bound.
		mgr.SweepStaleMocks()
		logger.Debug("Test case left out fail-closed: response timestamp precedes request timestamp",
			zap.String("test", invName),
			zap.String("method", req.Method),
			zap.String("protocol", "http"),
			zap.String("ingress", "hooks.Capture"),
			zap.String("clock", clock),
			zap.Time("req_ts", reqTimeTest),
			zap.Time("resp_ts", resTimeTest))
		return
	}

	mgr := syncMock.FromContextOrGlobal(ctx)
	buffering := synchronous || mgr.BufferOnFirstRequest()
	if buffering {
		// The request's open window (the ingress opened it at the request's
		// first byte: syncMock.OpenWindow) kept every mock it may own from the
		// reapers while it was in flight. Claim it for this resolve. The
		// manager gives a window up only when a request stays in flight while
		// more traffic is captured than it holds, or when memory pressure lets
		// go of mocks it may own; they are gone then, so its test case is left
		// out, not recorded without them.
		//
		// A left-out request's verdict prunes nothing. It is not a duplicate:
		// it ran for long, and a keep=false resolve over its whole span would
		// drop the mocks of every call that ran beside it and is not decided
		// yet (one whose window was given up holds none). What is left of its
		// window is claimed by whoever's it is, or goes at the stale cutoff.
		//
		// The window is on the manager its ingress opened it on, the one the
		// ctx carries (or the global one): the test-id counter's, and the one
		// resolved here.
		//
		// The window is claimed only once the test case is in the
		// recording's queue (HandOn), not before: a claimed window is never
		// given up, so it pins every mock held from its start on, and the
		// queue stays full for as long as the recording's stream is slow.
		// Claimed while the test case waited, the hold grew with all the
		// traffic captured meanwhile, past its bound. So the window stays
		// open and unclaimed until the test case is queued, and the mocks
		// are resolved to it (ResolveKept) after that:
		//   - given up already: left out, as before, and never handed on;
		//   - not handed on (the ingress stopped first, and HandOn counted
		//     it): nothing is resolved to a test case the recording never
		//     gets; the ingress ends the window, as for a left-out request;
		//   - given up while the test case waited for the queue: it went out
		//     without mocks it may own, and RevokeTestCase leaves it out.
		win := syncMock.WindowFromContext(ctx)
		if win.LeftOut() {
			// The manager warned of it as LeftOut found the window given up;
			// the ingress ends the window.
			logger.Debug("Test case left out: its request's window was given up while it was in flight",
				zap.String("method", req.Method),
				zap.Time("in_flight_since", reqTimeTest))
			return
		}
		var agentName string
		if synchronous {
			// Per-session counter: resolves to the ctx-carried manager for
			// multi-app callers, or the package-global manager otherwise --
			// the latter reproduces the old GlobalTestCounter sequence.
			currentID := mgr.NextTestID()
			testName := fmt.Sprintf("test-%d", currentID)
			testCase.Name = testName
			// Pass testName (the locally-synthesised "test-N" identifier),
			// not testCase.Name. CodeQL flow analysis treats testCase as
			// HTTP-sourced and any read from its fields as potentially
			// sensitive -- even though we just wrote a synthetic ID into
			// .Name a line earlier. Forwarding the local string severs
			// the taint flow and stops the go/clear-text-logging false
			// positives that fire downstream (syncMock.go diag/Info
			// logs include test_name for ResolveRange traceability).
			agentName = testName
		} else {
			if testCase.Name == "" {
				captureID := mgr.NewCaptureID()
				testCase.CaptureID = captureID
				agentName = captureID
			} else {
				agentName = testCase.Name
			}
		}
		if !HandOn(ctx, t, testCase) {
			return
		}
		sent = true
		if !mgr.ResolveKeptIfOpen(win, reqTimeTest, resTimeTest, agentName, mapping && agentName != "") {
			// Given up while the test case waited for the queue: the manager
			// warned of it as ResolveKeptIfOpen found it so, and the test case
			// is left out after all; the ingress ends the window.
			if agentName != "" {
				mgr.RevokeTestCase(agentName)
			} else if !reqTimeTest.IsZero() {
				mgr.RevokeTestCase(models.RevokeNameByRequest(reqTimeTest))
			}
			logger.Debug("Test case left out: its request's window was given up while its test case waited for the recording's queue",
				zap.String("method", req.Method),
				zap.Time("in_flight_since", reqTimeTest))
			return
		}
		return
	}
	if syncMock.WindowFromContext(ctx).LeftAtStop() {
		// Without --sync nothing is resolved here, but a request that was in
		// flight across its recording's stop is left out as Keep leaves it
		// out with --sync: the recording it began in has ended without it,
		// and it is no request of the next one.
		logger.Debug("Test case left out: its request was in flight across its recording's stop",
			zap.String("method", req.Method),
			zap.Time("in_flight_since", reqTimeTest))
		return
	}
	if !HandOn(ctx, t, testCase) {
		return
	}
	sent = true
	// Without --sync no resolve ends the window: it is noted a test case's
	// here, before the ingress ends it (syncMock.TestSpanAt).
	syncMock.WindowFromContext(ctx).Tested(reqTimeTest, resTimeTest)
}

// GrpcFilterRequest is a gRPC call as the ingress filters read an HTTP
// request (IsFiltered): it is one, a POST over HTTP/2 to the method's path,
// with its metadata as headers (User-Agent among them, which the built-in
// probe exclusions match) and :authority as its Host.
func GrpcFilterRequest(req *models.GrpcReq) *http.Request {
	h := http.Header{}
	for k, v := range req.Headers.OrdinaryHeaders {
		h.Set(k, v)
	}
	authority := req.Headers.PseudoHeaders[":authority"]
	if authority != "" {
		h.Set("Host", authority)
	}
	return &http.Request{
		Method: http.MethodPost,
		URL:    &url.URL{Path: req.Headers.PseudoHeaders[":path"]},
		Header: h,
		Host:   authority,
	}
}

// IsGrpcFiltered reports whether the recording's ingress filters leave a gRPC
// call out, as IsFiltered does an HTTP request: a call they exclude is no test
// case, and is not counted by the static deduper either.
func IsGrpcFiltered(logger *zap.Logger, req *models.GrpcReq, opts models.IncomingOptions) bool {
	if req == nil {
		return false
	}
	return IsFiltered(logger, GrpcFilterRequest(req), opts)
}

func IsFiltered(logger *zap.Logger, req *http.Request, opts models.IncomingOptions) bool {
	filtered, _ := evalFilters(logger, req, opts)
	return filtered
}

func evalFilters(logger *zap.Logger, req *http.Request, opts models.IncomingOptions) (filtered bool, matchedInclude bool) {
	if req == nil {
		return false, false
	}
	dstPort := 0
	var err error
	if req.URL != nil {
		if p := req.URL.Port(); p != "" {
			dstPort, err = strconv.Atoi(p)
			if err != nil {
				utils.LogError(logger, err, "failed to obtain destination port from request")
				return false, false
			}
		}
	}

	hasInclude := false

	type cond struct {
		eligible bool
		match    bool
	}

	for _, filter := range opts.Filters {

		//  1. bypass rule
		bypassEligible := !(filter.BypassRule.Host == "" &&
			filter.BypassRule.Path == "" &&
			filter.BypassRule.Port == 0)

		outgoingOpts := models.OutgoingOptions{Rules: []models.BypassRule{filter.BypassRule}}
		byPassMatch := utils.IsPassThrough(logger, req, uint(dstPort), outgoingOpts)

		//  2. URL-method rule
		urlMethodEligible := len(filter.URLMethods) > 0
		urlMethodMatch := false
		if urlMethodEligible {
			for _, m := range filter.URLMethods {
				if m == req.Method {
					urlMethodMatch = true
					break
				}
			}
		}

		//  3. header rule
		headerEligible := len(filter.Headers) > 0
		headerMatch := false
		if headerEligible {
			for key, vals := range filter.Headers {
				rx, err := regexp.Compile(vals)
				if err != nil {
					utils.LogError(logger, err, "bad header regex")
					continue
				}
				valsList := req.Header.Values(key)
				if len(valsList) == 0 && strings.EqualFold(key, "Host") && req.Host != "" {
					// net/http.ReadRequest strips Host from req.Header into req.Host.
					valsList = []string{req.Host}
				}
				for _, v := range valsList {
					if rx.MatchString(v) {
						headerMatch = true
						break
					}
				}
				if headerMatch {
					break
				}
			}
		}

		conds := []cond{
			{bypassEligible, byPassMatch},
			{urlMethodEligible, urlMethodMatch},
			{headerEligible, headerMatch},
		}

		isMatch := false
		switch filter.MatchType {
		case models.AND:
			pass := true
			seen := false
			for _, c := range conds {
				if !c.eligible {
					continue
				} // ignore ineligible ones
				seen = true
				if !c.match {
					pass = false
					break
				}
			}
			if seen && pass {
				isMatch = true
			}

		case models.OR:
			fallthrough
		default:
			for _, c := range conds {
				if c.eligible && c.match {
					isMatch = true
					break
				}
			}
		}

		if filter.FilterPolicy == models.Include {
			hasInclude = true
			if isMatch {
				matchedInclude = true
			}
		} else { // Exclude (default)
			if isMatch {
				return true, false // Exclude ALWAYS takes priority
			}
		}
	}

	if hasInclude && !matchedInclude {
		return true, false
	}

	return false, matchedInclude
}

// RemoveFormFiles deletes the files ExtractFormData wrote the file parts of a
// form to. They belong to the test case whose Form carries them: whoever ends
// up with it deletes them, once it has streamed them or left it out.
func RemoveFormFiles(logger *zap.Logger, forms []models.FormData) {
	for _, form := range forms {
		for _, path := range form.Paths {
			if path == "" {
				continue
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				utils.LogError(logger, models.FormFilePathsInError(err, path), "failed to remove the file a form's file part was written to", zap.String("path", models.FormFilePathLogText(path)))
			}
		}
	}
}

func ExtractFormData(logger *zap.Logger, body []byte, contentType string) []models.FormData {
	boundary := ""
	if strings.HasPrefix(contentType, "multipart/form-data") {
		parts := strings.Split(contentType, "boundary=")
		if len(parts) > 1 {
			boundary = strings.TrimSpace(parts[1])
		} else {
			utils.LogError(logger, nil, "Invalid multipart/form-data content type")
			return nil
		}
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var formData []models.FormData

	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			utils.LogError(logger, err, "Error reading part")
			continue
		}
		key := part.FormName()
		if key == "" {
			continue
		}

		fileName := part.FileName()
		var fileNames []string
		var values []string
		var paths []string

		if fileName != "" {
			file, err := os.CreateTemp("", "keploy-multipart-*.bin")
			if err != nil {
				utils.LogError(logger, err, "Error creating temp file")
				continue
			}
			tempPath := file.Name()
			_, err = io.Copy(file, part)
			if err != nil {
				utils.LogError(logger, err, "Error copying part to temp file")
				if cerr := file.Close(); cerr != nil {
					utils.LogError(logger, cerr, "Error closing temp file")
				}
				if rerr := os.Remove(tempPath); rerr != nil {
					utils.LogError(logger, rerr, "Error removing temp file", zap.String("path", tempPath))
				}
				continue
			}
			if err := file.Close(); err != nil {
				utils.LogError(logger, err, "Error closing temp file")
				if rerr := os.Remove(tempPath); rerr != nil {
					utils.LogError(logger, rerr, "Error removing temp file", zap.String("path", tempPath))
				}
				continue
			}

			paths = append(paths, tempPath)
			fileNames = append(fileNames, fileName)
		} else {

			value, err := io.ReadAll(part)
			if err != nil {
				utils.LogError(logger, err, "Error reading part value")
				continue
			}
			values = append(values, string(value))
		}

		formData = append(formData, models.FormData{
			Key:       key,
			Values:    values,
			FileNames: fileNames,
			Paths:     paths,
		})
	}

	return formData
}

// InlineFormFiles moves the file parts ExtractFormData left in local temp files
// into tc itself (FormData.FileContents), for a test case persisted by another
// process than this one: the DaemonSet agent streams its test cases to
// k8s-proxy's control plane, which cannot read this pod's temp files. Each temp
// file is removed once read and its path cleared, so the persister writes the
// asset from the bytes. A file that cannot be read loses its path too: the path
// names a file of this process only, which the persister cannot read, and a test
// store refuses an absolute path it was given no contents for. So the part goes
// with neither, and the persister keeps the test case without that part's file.
func InlineFormFiles(logger *zap.Logger, tc *models.TestCase) {
	for i := range tc.HTTPReq.Form {
		form := &tc.HTTPReq.Form[i]
		for j, path := range form.Paths {
			if path == "" {
				continue
			}
			content, err := os.ReadFile(path)
			if err != nil {
				utils.LogError(logger, models.FormFilePathsInError(err, path), "Error reading multipart temp file: the part goes without its file", zap.String("path", models.FormFilePathLogText(path)))
				form.Paths[j] = ""
				continue
			}
			if len(form.FileContents) < len(form.Paths) {
				form.FileContents = append(form.FileContents, make([][]byte, len(form.Paths)-len(form.FileContents))...)
			}
			form.FileContents[j] = content
			form.Paths[j] = ""
			if err := os.Remove(path); err != nil {
				utils.LogError(logger, models.FormFilePathsInError(err, path), "Error removing temp file", zap.String("path", models.FormFilePathLogText(path)))
			}
		}
	}
}

// CaptureGRPC captures a gRPC request/response pair and sends it to the test case channel.
// It decides the call's window, which ctx carries (syncMock.WindowFromContext:
// the gRPC ingress opened it before the app could read the call's request), as
// Capture decides an HTTP request's; its ingress ends the window once it has
// returned, on every path:
//   - a call the recording's ingress filters exclude (IsGrpcFiltered: a
//     health probe, a user's exclude rule) is left out before pressure
//     counting and before the static deduper sees it, as an HTTP request is;
//   - a non-filtered call a pause of the memory guard costs
//     (SkipGRPCUnderPressure) is left out and counted before any of the rest;
//   - GRPCCaptureHook is invoked before any resolve. With --sync every call,
//     duplicate or not, takes a name of the manager's (test-N): concurrent
//     duplicates would otherwise share one in the manager's window map;
//   - a duplicate ends its window BEFORE its prune (a keep=false resolve,
//     with --sync), so the window does not hold its own debris, and is not
//     handed on;
//   - a call over the 5 MB cap is not recorded, and nothing is resolved to it:
//     it is counted for the recording's summary (NoteGRPCOverSizeLimit);
//   - with --sync a window given up while the call was in flight (the hold's
//     bound, memory pressure, its recording's stop) leaves it out; else its
//     test case is handed on with the window still unclaimed, then claimed
//     (Keep): given up meanwhile, the test case is revoked; kept, ResolveKept
//     takes what was held and ends the window;
//   - without --sync a call in flight across its recording's stop is left
//     out, and a test case handed on notes its span (Window.Tested).
func CaptureGRPC(ctx context.Context, logger *zap.Logger, t chan *models.TestCase, http2Stream *pkg.HTTP2Stream, appPort uint16, synchronous bool, mapping bool, opts models.IncomingOptions) {
	if http2Stream == nil {
		logger.Error("Stream is nil")
		return
	}

	if http2Stream.GRPCReq == nil || http2Stream.GRPCResp == nil {
		logger.Error("gRPC request or response is nil")
		return
	}

	if SkipEndedRecording(ctx, nil, nil) {
		return
	}

	if IsGrpcFiltered(logger, http2Stream.GRPCReq, opts) {
		logger.Debug("The gRPC call is a filtered request")
		return
	}

	if SkipGRPCUnderPressure(ctx, http2Stream.RequestPaused) {
		return
	}

	reqTime, resTime := http2Stream.GRPCReq.Timestamp, http2Stream.GRPCResp.Timestamp
	// Reconcile wall-clock steps backwards against Go's monotonic clock before
	// checking IsInvertedWindow so a complete monotonically-ordered gRPC call
	// is never dropped for a wall-clock slew/step.
	resTime = models.ReconcileMonotonicEnd(reqTime, resTime)
	// The call's manager: the one its context carries, as Capture's, so an
	// HTTP request's and a gRPC call's names never share one, and the call's
	// mocks resolve on the manager its window is on.
	mgr := syncMock.FromContextOrGlobal(ctx)
	win := syncMock.WindowFromContext(ctx)

	// Fail closed BEFORE GRPCCaptureHook (static dedup) and NextTestID so an
	// inverted first call never marks a schema as seen or burns a test ID.
	if models.IsInvertedWindow(reqTime, resTime) {
		win.Close()
		u := &url.URL{Path: http2Stream.GRPCReq.Headers.PseudoHeaders[":path"]}
		invName := utils.URLPathShape(u)
		if invName == "" {
			invName = "grpc"
		}
		clock := WindowClockFromContext(ctx)
		mgr.NoteInvertedTestCaseWithMeta(invName, reqTime, resTime, syncMock.InvertedMeta{
			Protocol: "grpc",
			Ingress:  "hooks.CaptureGRPC",
			Clock:    clock,
		})
		mgr.SweepStaleMocks()
		logger.Debug("gRPC test case left out fail-closed: response timestamp precedes request timestamp",
			zap.String("test", invName),
			zap.String("protocol", "grpc"),
			zap.String("ingress", "hooks.CaptureGRPC"),
			zap.String("clock", clock),
			zap.Time("req_ts", reqTime),
			zap.Time("resp_ts", resTime))
		return
	}

	// Before the static deduper, as an HTTP exchange over the limit is left
	// out before it: shown to it, a call that is never recorded made every
	// later call of its shape a duplicate.
	// Reuse the same 5 MB cap as HTTP. DecodedData is the protoscope text
	// representation of the binary payload — large protobuf messages can
	// easily exceed this threshold.
	// Every message and header block of each side counts, a stream's as a unary
	// call's: counting Body alone let repeated headers or multi-message streams
	// through at any size.
	totalSize := grpcHeadersSize(http2Stream.GRPCReq.Headers) +
		grpcHeadersSize(http2Stream.GRPCResp.Headers)
	// A Trailers-Only response copies its single header block into both
	// GRPCResp.Headers and GRPCResp.Trailers; count that block once.
	if !grpcRespIsTrailersOnly(*http2Stream.GRPCResp) {
		totalSize += grpcHeadersSize(http2Stream.GRPCResp.Trailers)
	}
	for _, m := range http2Stream.GRPCReq.AllMessages() {
		totalSize += len(m.DecodedData)
	}
	for _, m := range http2Stream.GRPCResp.AllMessages() {
		totalSize += len(m.DecodedData)
	}
	buffering := synchronous || mgr.BufferOnFirstRequest()
	if totalSize > MaxTestCaseSize {
		// The method by its path's shape and per-session tag, as an HTTP call
		// over the limit is named by its request's: the path is the app's.
		u := &url.URL{Path: http2Stream.GRPCReq.Headers.PseudoHeaders[":path"]}
		logger.Error("gRPC test case data exceeds 5MB limit, skipping capture",
			zap.Int("totalSize", totalSize),
			zap.String("path", utils.URLPathShape(u)),
			utils.PathTagField(models.URLPathTag(ctx, http.MethodPost, u)))
		// Counted and told as an HTTP call over the limit is (Capture).
		NoteGRPCOverSizeLimit(ctx, logger, u.Path, TestCaseLimit)
		if buffering {
			win.Close()
			mgr.SweepStaleMocks()
		}
		return
	}

	// Read whatever its case: a real call sends it lowercase, as HTTP/2 does
	// every header name (GrpcHeaders.Ordinary).
	testName := http2Stream.GRPCReq.Headers.Ordinary("Keploy-Test-Name")
	var isDuplicate bool
	var schemaKey string
	if GRPCCaptureHookWithContext != nil {
		isDuplicate, schemaKey = GRPCCaptureHookWithContext(ctx, http2Stream.GRPCReq, http2Stream.GRPCResp)
	} else if GRPCCaptureHook != nil {
		isDuplicate, schemaKey = GRPCCaptureHook(http2Stream.GRPCReq, http2Stream.GRPCResp)
	}

	if isDuplicate {
		win.Close()
		if buffering {
			dupName := ""
			if synchronous {
				dupName = fmt.Sprintf("test-%d", mgr.NextTestID())
			}
			mgr.ResolveRange(reqTime, resTime, dupName, false, mapping)
		}
		return
	}

	var captureID string
	if synchronous {
		// The name its mocks are mapped to and its test case's (below), as an
		// HTTP request's is (Capture): the recording joins a mapping to its
		// test case by it.
		testName = fmt.Sprintf("test-%d", mgr.NextTestID())
	} else if buffering && testName == "" {
		captureID = mgr.NewCaptureID()
	}
	agentName := testName
	if captureID != "" {
		agentName = captureID
	}

	testCase := &models.TestCase{
		Version:    models.GetVersion(),
		Name:       testName,
		CaptureID:  captureID,
		Kind:       models.GRPC_EXPORT,
		Created:    time.Now().Unix(),
		SourcePod:  SourcePodFromContext(ctx),
		SchemaKey:  schemaKey,
		GrpcReq:    *http2Stream.GRPCReq,
		GrpcResp:   *http2Stream.GRPCResp,
		Noise:      map[string][]string{},
		AppPort:    appPort,
		ClientAddr: ClientAddrFromContext(ctx),
	}
	testCase.GrpcResp.Timestamp = resTime
	// The clock its window start is on (proven switch).
	StampOrigin(ctx, testCase)

	if buffering {
		// As Capture: the window is claimed only once the test case is in
		// the recording's queue, as a claimed window pins the hold.
		if win.LeftOut() {
			logger.Debug("gRPC test case left out: its call's window was given up while it was in flight",
				zap.Time("in_flight_since", reqTime))
			return
		}
		if !HandOn(ctx, t, testCase) {
			return
		}
		if !mgr.ResolveKeptIfOpen(win, reqTime, resTime, agentName, mapping && agentName != "") {
			if agentName != "" {
				mgr.RevokeTestCase(agentName)
			} else if !reqTime.IsZero() {
				mgr.RevokeTestCase(models.RevokeNameByRequest(reqTime))
			}
			logger.Debug("gRPC test case left out: its call's window was given up while its test case waited for the recording's queue",
				zap.Time("in_flight_since", reqTime))
			return
		}
		return
	}
	if win.LeftAtStop() {
		logger.Debug("gRPC test case left out: its call was in flight across its recording's stop",
			zap.Time("in_flight_since", reqTime))
		return
	}
	if !HandOn(ctx, t, testCase) {
		return
	}
	win.Tested(reqTime, resTime)
}

func grpcHeadersSize(h models.GrpcHeaders) int {
	n := 0
	for k, v := range h.PseudoHeaders {
		n += len(k) + len(v)
	}
	for k, v := range h.OrdinaryHeaders {
		n += len(k) + len(v)
	}
	return n
}

func grpcRespIsTrailersOnly(resp models.GrpcResp) bool {
	return resp.Trailers.PseudoHeaders[":status"] != "" &&
		maps.Equal(resp.Headers.PseudoHeaders, resp.Trailers.PseudoHeaders) &&
		maps.Equal(resp.Headers.OrdinaryHeaders, resp.Trailers.OrdinaryHeaders)
}
